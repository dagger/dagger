package mac

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type guestUse int

const (
	guestBatch guestUse = iota
	guestSecret
	guestInteractive
)

var affinityID = regexp.MustCompile(`^[A-Z2-7]{26,64}$`)

type guestAffinity struct {
	environment, state string
	replay             []*Command
	ctx                context.Context
	cancel             context.CancelFunc
	ready              chan struct{}
	guest              *guest
	err                error

	// Provider.mu guards admission. Closing prevents further Add calls.
	closed      bool
	secrets     bool
	interactive bool
	operations  sync.WaitGroup
	closeOnce   sync.Once
	closeErr    error
}

// acquireGuest borrows the retained machine, if any, for one operation. Each
// operation gets its own workspace and connection token on that machine.
func (p *Provider) acquireGuest(ctx context.Context, environment, state string, replay []*Command, exclusive bool, affinity string, use guestUse) (context.Context, *guest, func() error, error) {
	if affinity == "" {
		g, err := p.allocate(ctx, environment, state, replay, exclusive)
		if err != nil {
			return nil, nil, nil, err
		}
		return ctx, g, func() error { return g.release(ctx) }, nil
	}
	if !exclusive || !affinityID.MatchString(affinity) {
		return nil, nil, nil, status.Error(codes.InvalidArgument, "invalid exclusive Mac tenant lease ID")
	}

	p.mu.Lock()
	a, found := p.affinities[affinity]
	if !found {
		life, cancel := context.WithCancel(p.root)
		a = &guestAffinity{
			environment: environment, state: state, replay: replay,
			ctx: life, cancel: cancel, ready: make(chan struct{}),
		}
		p.affinities[affinity] = a
	}
	closed := a.closed
	p.mu.Unlock()
	if closed {
		return nil, nil, nil, status.Error(codes.FailedPrecondition, "this Mac tenant lease was released")
	}
	if found && !a.matches(environment, state, replay) {
		return nil, nil, nil, status.Error(codes.FailedPrecondition, "this Mac tenant lease requires its original machine state")
	}
	if !found {
		a.acquire(ctx, p)
		if a.err != nil {
			p.mu.Lock()
			if !a.closed {
				delete(p.affinities, affinity)
				a.cancel()
			}
			p.mu.Unlock()
		}
	} else {
		select {
		case <-ctx.Done():
			return nil, nil, nil, ctx.Err()
		case <-a.ready:
		}
	}

	if err := p.admitAffinityOperation(a, use); err != nil {
		return nil, nil, nil, err
	}
	opCtx, cancel := bindAffinityContext(ctx, a.ctx)
	g := newGuest(a.guest.config)
	g.parent = a.guest
	g.endpoint = a.guest.endpoint
	g.dir = a.guest.dir + "/" + g.id
	return opCtx, g, func() error {
		defer a.operations.Done()
		defer cancel()
		return g.release(opCtx)
	}, nil
}

func (a *guestAffinity) matches(environment, state string, replay []*Command) bool {
	return a.environment == environment && a.state == state && slices.EqualFunc(a.replay, replay, func(x, y *Command) bool {
		return x.GetRoot() == y.GetRoot() && x.GetCacheKey() == y.GetCacheKey() &&
			x.GetFileDigest() == y.GetFileDigest() && x.GetFileHome() == y.GetFileHome() &&
			slices.Equal(x.GetArgs(), y.GetArgs())
	})
}

func (a *guestAffinity) acquire(ctx context.Context, p *Provider) {
	defer close(a.ready)
	ctx, cancel := bindAffinityContext(ctx, a.ctx)
	defer cancel()
	a.guest, a.err = p.allocate(ctx, a.environment, a.state, a.replay, true)
	if a.err != nil {
		return
	}
	if _, err := a.guest.runOnLease(ctx, "umask 077 && mkdir "+quote(a.guest.dir), nil); err != nil {
		a.err = errors.Join(err, a.guest.release(ctx))
		a.guest = nil
	}
}

func (p *Provider) admitAffinityOperation(a *guestAffinity, use guestUse) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if a.closed {
		return status.Error(codes.FailedPrecondition, "this Mac tenant lease was released")
	}
	if a.err != nil {
		return a.err
	}
	if use == guestSecret && a.interactive || use == guestInteractive && a.secrets {
		return status.Error(codes.FailedPrecondition, "Mac tenant leases cannot combine secret-bearing actions and interactive access")
	}
	a.secrets = a.secrets || use == guestSecret
	a.interactive = a.interactive || use == guestInteractive
	a.operations.Add(1)
	return nil
}

func bindAffinityContext(ctx, life context.Context) (context.Context, func()) {
	op, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(life, cancel)
	return op, func() {
		stop()
		cancel()
	}
}

// ReleaseAffinity also closes a tenant that has not acquired capacity. Retain
// the closed record until the session ends, so a stale ID cannot reopen it.
func (p *Provider) ReleaseAffinity(ctx context.Context, request *AffinityRequest) (*AffinityReleased, error) {
	ctx, done, err := p.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	if !affinityID.MatchString(request.GetAffinity()) {
		return nil, status.Error(codes.InvalidArgument, "invalid exclusive Mac tenant lease ID")
	}
	if err := p.releaseAffinity(ctx, request.Affinity); err != nil {
		return nil, err
	}
	return &AffinityReleased{}, nil
}

func (p *Provider) releaseAffinity(ctx context.Context, affinity string) error {
	p.mu.Lock()
	a := p.affinities[affinity]
	if a == nil {
		p.affinities[affinity] = &guestAffinity{closed: true}
		p.mu.Unlock()
		return nil
	}
	a.closed = true
	p.mu.Unlock()
	if a.ready == nil {
		return nil
	}
	a.closeOnce.Do(func() {
		a.cancel()
		<-a.ready
		a.operations.Wait()
		if a.guest != nil {
			a.closeErr = a.guest.release(ctx)
		}
	})
	return a.closeErr
}

// Stop the Buildbarn processes owned by this operation. The worker's PID can
// have been reused after it exits, so also check its operation path.
func (g *guest) cleanupOperation(parent context.Context) error {
	const script = `
set -eu
dir=$1
shared=$2
if [ ! -d "$dir" ]; then
  [ "$shared" != true ]
  exit
fi
signal_workers() {
  [ -f "$dir/pids" ] || return 0
  while IFS= read -r pid; do
    case "$pid" in ''|*[!0-9]*) continue ;; esac
    [ "$pid" -gt 1 ] || continue
    command=$(/bin/ps -ww -p "$pid" -o command=) || continue
    case "$command" in
      *" $dir/"*.jsonnet)
        if [ "$1" = check ]; then return 1; fi
        kill "-$1" "$pid" 2>/dev/null || true
        ;;
    esac
  done < "$dir/pids"
}
signal_workers TERM
sleep 0.1
signal_workers KILL
if [ "$shared" = true ]; then
  [ "$(wc -l < "$dir/pids" | tr -d ' ')" = 4 ]
  for _ in $(seq 1 20); do
    if signal_workers check; then break; fi
    sleep 0.1
  done
  signal_workers check
fi
rm -rf -- "$dir"
`
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 30*time.Second)
	defer cancel()
	_, err := g.runOnLease(ctx, argv([]string{"/bin/sh", "-s", "--", g.dir, strconv.FormatBool(g.shared)}), strings.NewReader(script))
	return err
}
