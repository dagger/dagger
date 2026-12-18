package mac

import (
	"context"
	"errors"
	"path"
	"regexp"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var containerRootPattern = regexp.MustCompile("^/private/tmp/dagger-mac-container-[0-9a-f]{32}/container$")

// ValidContainerRoot reports whether root is a directory reserved for a Mac container.
func ValidContainerRoot(root string) bool {
	return containerRootPattern.MatchString(root)
}

func (g *guest) cleanupInteractiveWorkspace(parent context.Context, root string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 30*time.Second)
	defer cancel()
	dir := path.Dir(root)
	// Only remove the directory opened by this lease.
	marker := quote(path.Join(dir, ".lease-"+g.id))
	_, err := g.runOnLease(ctx, "if [ ! -L "+quote(dir)+" ] && [ -f "+marker+" ]; then "+
		"/bin/rm -rf "+quote(root)+" && /bin/rm -f "+marker+" && { /bin/rmdir "+quote(dir)+" 2>/dev/null || :; }; fi", nil)
	return err
}

func (p *Provider) acquireInteractiveGuest(ctx context.Context, environment, state string, replay []*Command, affinity string, private bool) (context.Context, *guest, func() error, error) {
	if !private {
		return p.acquireGuest(ctx, environment, state, replay, true, affinity, guestInteractive)
	}
	if affinity != "" {
		return ctx, nil, nil, status.Error(codes.InvalidArgument, "a private Mac workspace cannot use a retained tenant lease")
	}
	g, err := p.allocateMachine(ctx, environment, state, replay, true, true)
	if err != nil {
		return ctx, nil, nil, err
	}
	release := func() error { return g.release(ctx) }
	if g.config.usesScopedCuaRoot() {
		if err := g.configureActionRoot(ctx, false); err != nil {
			return ctx, nil, nil, errors.Join(err, release())
		}
	}
	return ctx, g, release, nil
}
