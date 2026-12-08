//go:build darwin

package mac

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

func (g *sharedWorkerGate) open(ctx context.Context, id string) (string, error) {
	user := "dgl-" + strings.ToLower(id)
	readID := func(flag string) (int, error) {
		data, err := exec.CommandContext(ctx, "/usr/bin/id", flag, user).Output()
		if err != nil {
			return 0, err
		}
		return strconv.Atoi(strings.TrimSpace(string(data)))
	}
	uid, err := readID("-u")
	if err != nil || uid < 100000 {
		return "", errors.New("invalid shared Mac runner account")
	}
	gid, err := readID("-g")
	if err != nil || gid <= 0 {
		return "", errors.New("invalid shared Mac runner primary group")
	}
	g.mu.Lock()
	// The provider removes this key before asking the gate to drain.
	// Checking it while reserving a slot also covers a disconnected
	// control client whose open request is still being processed.
	key, err := os.Lstat(filepath.Join("/private/var/db/dagger-mac-ssh", user))
	if err != nil || !key.Mode().IsRegular() || key.Sys().(*syscall.Stat_t).Uid != 0 {
		g.mu.Unlock()
		return "", errors.New("shared Mac runner lease access has been revoked")
	}
	first := -1
	for i, l := range g.slots {
		switch {
		case l == nil && first < 0:
			first = i
		case l != nil && (l.id == id || l.uid == uid):
			g.mu.Unlock()
			return "", errors.New("shared Mac runner lease already exists")
		}
	}
	if first < 0 {
		g.mu.Unlock()
		return "", errors.New("all shared Mac runner slots are occupied")
	}
	slot := strconv.Itoa(first)
	leaseCtx, cancel := context.WithCancel(ctx)
	l := &sharedWorkerLease{
		gate: g, id: id, user: user, dir: filepath.Join(g.root, "clients", id),
		slot: slot, uid: uid, gid: gid, ctx: leaseCtx, cancel: cancel,
		backend: filepath.Join(g.root, "clients", id, "run", "r"),
	}
	l.controlMu.Lock()
	g.slots[first] = l
	g.mu.Unlock()

	err = l.start()
	l.controlMu.Unlock()
	if err != nil {
		// The provider drains and releases this reservation during account cleanup.
		return "", err
	}
	return slot, nil
}

func (l *sharedWorkerLease) drain() error {
	l.mu.Lock()
	l.closing = true
	l.mu.Unlock()
	l.cancel()
	if l.runner == nil {
		return nil
	}
	if err := l.runner.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	<-l.runnerDone
	return nil
}

func (l *sharedWorkerLease) release(ctx context.Context) error {
	l.mu.Lock()
	closing, actionDir := l.closing, l.actionDir
	l.mu.Unlock()
	if !closing {
		return errors.New("cannot release an active shared Mac runner slot")
	}
	if actionDir != "" {
		// Only bb_worker removes its build directory. Wait for it to finish
		// uploading outputs or discarding the interrupted action.
		for {
			_, err := os.Lstat(actionDir)
			if errors.Is(err, os.ErrNotExist) {
				break
			}
			if err != nil {
				return err
			}
			select {
			case <-ctx.Done():
				return fmt.Errorf("wait for shared Mac action cleanup: %w", ctx.Err())
			case <-time.After(25 * time.Millisecond):
			}
		}
	}
	if l.grantedSearch {
		if out, err := exec.CommandContext(ctx, "/bin/chmod", "-N", l.buildDir()).CombinedOutput(); err != nil {
			return fmt.Errorf("revoke shared Mac action access: %w: %s", err, out)
		}
	}
	if err := os.RemoveAll(l.dir); err != nil {
		return err
	}
	l.released = true
	return nil
}

func (g *sharedWorkerGate) ready(ctx context.Context) error {
	for i := range g.slots {
		slot := strconv.Itoa(i)
		platform := &repb.Platform{Properties: []*repb.Platform_Property{
			{Name: SharedWorkerSlotProperty, Value: slot}, {Name: "dagger.mac.state", Value: g.state},
		}}
		data, err := proto.Marshal(platform)
		if err != nil {
			return err
		}
		// ListWorkersRequest.filter.all.platform_queue_name.platform.
		queue := sharedAppendField(nil, 1, sharedAppendField(nil, 2, data))
		filter := sharedAppendField(nil, 1, queue)
		req := sharedAppendField(nil, 1, filter)
		req = protowire.AppendVarint(protowire.AppendTag(req, 3, protowire.VarintType), 1)
		var response []byte
		if err := g.scheduler.Invoke(ctx, "/buildbarn.buildqueuestate.BuildQueueState/ListWorkers", &req, &response); err != nil {
			return fmt.Errorf("check shared Mac worker slot %s: %w", slot, err)
		}
		workers, err := sharedBytesField(response, 1)
		if err != nil {
			return err
		}
		if len(workers) != 1 {
			return fmt.Errorf("shared Mac worker slot %s has no registered worker", slot)
		}
	}
	return nil
}

func (g *sharedWorkerGate) control(ctx context.Context, request sharedWorkerControl) (string, error) {
	if request.Action == "ready" {
		readyCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		for {
			err := g.ready(readyCtx)
			if err == nil {
				return "", nil
			}
			select {
			case <-readyCtx.Done():
				return "", err
			case <-time.After(50 * time.Millisecond):
			}
		}
	}
	if !affinityID.MatchString(request.ID) {
		return "", errors.New("invalid shared Mac runner lease ID")
	}
	if request.Action == "open" {
		return g.open(ctx, request.ID)
	}
	if request.Action != "drain" && request.Action != "release" {
		return "", errors.New("unknown shared Mac runner control action")
	}

	g.mu.Lock()
	var lease *sharedWorkerLease
	index := 0
	for i, l := range g.slots {
		if l != nil && l.id == request.ID {
			lease, index = l, i
			break
		}
	}
	g.mu.Unlock()
	if lease == nil {
		return "", nil
	}

	lease.controlMu.Lock()
	defer lease.controlMu.Unlock()
	if lease.released {
		return "", nil
	}
	if request.Action == "drain" {
		return "", lease.drain()
	}
	releaseCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := lease.release(releaseCtx); err != nil {
		return "", err
	}
	g.mu.Lock()
	g.slots[index] = nil
	g.mu.Unlock()
	return "", nil
}
