package mac

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"github.com/gogo/protobuf/proto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const actionStateStore = "mac-action-states-v1"

func (m machine) supportsActionCapture(host string) bool {
	return m.Provider == "cua" || m.Provider == "lume" && m.stableRevision(host)
}

func (p *Provider) checkPrivateLease(r *LeaseRequest) error {
	m, _, err := p.lookup(r.Environment, r.State)
	if err != nil {
		return err
	}
	if m.Provider != "cua" && m.Provider != "lume" {
		return status.Error(codes.FailedPrecondition, "a private Mac action requires a VM provider")
	}
	if r.Affinity != "" {
		return status.Error(codes.InvalidArgument, "a private Mac action cannot use a retained tenant lease")
	}
	if r.Root && !m.allowsPrivateRoot() {
		return status.Error(codes.PermissionDenied, "enable allowRoot in the trusted Mac configuration to run this action as root")
	}
	if r.CaptureMachine {
		if len(r.Secrets) != 0 {
			return status.Error(codes.InvalidArgument, "a Mac action that saves a machine cannot use secrets")
		}
		if !m.supportsActionCapture(p.host) {
			return status.Error(codes.FailedPrecondition, "saving a Mac action requires a VM provider with persistent machine states")
		}
	}
	return nil
}

func advertisePrivateLease(ctx context.Context, stream Machines_LeaseServer, g *guest, r *LeaseRequest) error {
	header := metadata.MD{}
	if r.Root {
		if _, err := g.runOnLease(ctx, "/usr/bin/sudo -n -- /usr/bin/true", nil); err != nil {
			return fmt.Errorf("verify noninteractive sudo on the private Mac: %w", err)
		}
		header.Set(RootLeaseHeader, "1")
	}
	if r.PrivateMachine || r.Root || r.CaptureMachine {
		header.Set(PrivateMachineHeader, "1")
	}
	if r.CaptureMachine {
		header.Set(CaptureMachineHeader, "1")
	}
	if allowsLiveOutput(r) {
		header.Set(LiveOutputHeader, "1")
	}
	if len(header) != 0 {
		return stream.SetHeader(header)
	}
	return nil
}

func (p *Provider) commitMachineState(ctx context.Context, stream Machines_LeaseServer, g *guest, request *LeaseRequest, release func() error) error {
	commit, err := receive(ctx, stream.Recv)
	if errors.Is(err, io.EOF) {
		// A failed action closes the stream without sending a commit.
		return nil
	}
	if err != nil {
		return err
	}
	if !proto.Equal(commit, &LeaseRequest{CaptureMachine: true}) {
		return status.Error(codes.InvalidArgument, "invalid Mac machine state commit")
	}
	if err := waitForRelease(ctx, stream.Recv); err != nil {
		return err
	}
	p.mu.Lock()
	socket := p.connections[g.id]
	if socket.debug != nil && socket.debug.done != nil {
		p.mu.Unlock()
		return status.Error(codes.FailedPrecondition, "cannot capture a Mac after opening its failure shell")
	}
	delete(p.connections, g.id)
	p.mu.Unlock()
	if socket.services != nil {
		if err := socket.services.stop(); err != nil {
			return err
		}
	}
	if request.NestedSessionToken != "" {
		if err := g.stopNestedSession(ctx, request.Root); err != nil {
			return err
		}
	}
	if len(request.ServiceEndpoints) != 0 {
		if err := g.removeServiceBindings(ctx, request.ServiceEndpoints, request.Root); err != nil {
			return err
		}
	}
	if g.tunnel != nil {
		_ = g.tunnel.Process.Kill()
		<-g.tunnelDone
		g.tunnel = nil
	}
	if err := g.cleanupOperation(ctx); err != nil {
		return fmt.Errorf("remove temporary Mac action files: %w", err)
	}
	if request.Root && g.config.usesScopedCuaRoot() {
		if err := g.revokeActionRoot(ctx); err != nil {
			return err
		}
	}
	if err := g.verify(ctx); err != nil {
		return err
	}
	var snapshot *State
	if g.cuaAllocation != nil {
		snapshot, err = captureCuaActionState(ctx, g, request.Environment)
	} else {
		if err := g.shutdown(ctx); err != nil {
			return fmt.Errorf("stop Mac before saving its machine state: %w", err)
		}
		snapshot, err = captureLumeActionState(ctx, g, request.Environment)
	}
	if err != nil {
		return err
	}
	return completeMachineCommit(release,
		func() error { return send(ctx, func() error { return stream.Send(&LeaseResponse{State: snapshot}) }) },
		func() error { return discardActionState(ctx, g, snapshot.Id) },
	)
}

func completeMachineCommit(release, report, rollback func() error) error {
	if err := release(); err != nil {
		return errors.Join(err, rollback())
	}
	if err := report(); err != nil {
		return errors.Join(err, rollback())
	}
	return nil
}

func openActionStateCatalog(provider string) (snapshotCatalog, error) {
	if provider == "cua" {
		cache, err := os.UserCacheDir()
		if err != nil {
			return "", err
		}
		dir := filepath.Join(cache, "dagger", cuaStateDirectory, actionStateStore)
		if err := makePrivateCuaDir(dir); err != nil {
			return "", err
		}
		if err := checkCuaStateParents(dir); err != nil {
			return "", err
		}
		return snapshotCatalog(dir), nil
	}
	dir, err := openLumeStoreDirectory(actionStateStore)
	return snapshotCatalog(dir), err
}

func capturedActionState(provider, environment, id string) (bool, error) {
	suffix, valid := strings.CutPrefix(id, durableVMNamePrefix)
	if !valid || !affinityID.MatchString(strings.ToUpper(suffix)) {
		return false, nil
	}
	c, err := openActionStateCatalog(provider)
	if err != nil {
		return false, err
	}
	record, err := c.read(id)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return record.Ready && record.ID == id && record.Environment == environment, nil
}

func lockCapturedActionState(ctx context.Context, provider, environment, id string) (*flock.Flock, error) {
	c, err := openActionStateCatalog(provider)
	if err != nil {
		return nil, err
	}
	lock := c.lock(id)
	if err := lockSnapshot(ctx, lock, true); err != nil {
		return nil, errors.Join(err, lock.Close())
	}
	record, err := c.read(id)
	if errors.Is(err, fs.ErrNotExist) || err == nil && (!record.Ready || record.Environment != environment || record.ID != id) {
		err = status.Error(codes.NotFound, "saved Mac action machine state expired or is unavailable")
	}
	if err == nil {
		now := time.Now()
		err = os.Chtimes(c.path(id), now, now)
	}
	if err != nil {
		return nil, errors.Join(err, lock.Close())
	}
	return lock, nil
}

type deleteActionSnapshot func(context.Context, string) error

// Collect only this provider's unused action states. The deadline bounds the
// time an opportunistic collection can add to another build.
func (c snapshotCatalog) collectActionStates(parent context.Context, now time.Time, remove deleteActionSnapshot) {
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	entries, err := os.ReadDir(string(c))
	if err != nil {
		return
	}
	for _, entry := range entries {
		if ctx.Err() != nil {
			return
		}
		id, manifest := strings.CutSuffix(entry.Name(), ".json")
		suffix, valid := strings.CutPrefix(id, durableVMNamePrefix)
		if !manifest || !valid || !entry.Type().IsRegular() || !affinityID.MatchString(strings.ToUpper(suffix)) {
			continue
		}
		info, err := entry.Info()
		if err != nil || now.Sub(info.ModTime()) < unsettledLumeCloneAge {
			continue
		}
		c.collectActionState(ctx, id, now, remove)
	}
}

func (c snapshotCatalog) collectActionState(ctx context.Context, id string, now time.Time, remove deleteActionSnapshot) {
	lock := c.lock(id)
	defer lock.Close()
	if ok, err := lock.TryLock(); err != nil || !ok {
		return
	}
	info, err := os.Stat(c.path(id))
	if err != nil {
		return
	}
	record, err := c.read(id)
	if err != nil || record.ID != id {
		return
	}
	maxAge := unsettledLumeCloneAge
	if record.Ready {
		maxAge = durableStateIdleTime
	}
	if now.Sub(info.ModTime()) < maxAge {
		return
	}
	if err := remove(ctx, id); err == nil {
		_ = os.RemoveAll(filepath.Join(string(c), id))
		_ = os.Remove(c.path(id))
	}
}

func deleteLumeActionState(ctx context.Context, id string) error {
	if _, err := run(ctx, nil, "lume", "delete", id, "--force"); err != nil {
		exists, checkErr := vmExists(ctx, id)
		if exists || checkErr != nil {
			return errors.Join(err, checkErr)
		}
	}
	return nil
}

func captureLumeActionState(ctx context.Context, g *guest, environment string) (_ *State, rerr error) {
	c, err := openActionStateCatalog("lume")
	if err != nil {
		return nil, err
	}
	c.collectActionStates(ctx, time.Now(), deleteLumeActionState)
	state := durableState{ID: durableVMNamePrefix + rand.Text(), Environment: environment}
	lock := c.lock(state.ID)
	if err := lockSnapshot(ctx, lock, false); err != nil {
		return nil, errors.Join(err, lock.Close())
	}
	defer lock.Close()
	exists, err := vmExists(ctx, state.ID)
	if err != nil {
		return nil, err
	}
	if exists {
		return nil, errors.New("generated Mac action state name already exists")
	}
	if err := c.write(state.ID, state); err != nil {
		return nil, err
	}
	defer func() {
		if rerr != nil {
			rerr = errors.Join(rerr, c.removeState(context.WithoutCancel(ctx), state.ID, state))
		}
	}()
	if err := (&guest{vm: state.ID}).clone(ctx, g.vm); err != nil {
		return nil, err
	}
	if err := requireStoppedVM(ctx, state.ID); err != nil {
		return nil, err
	}
	state.Ready = true
	if err := c.write(state.ID, state); err != nil {
		return nil, err
	}
	return &State{Id: state.ID, Persistent: true}, nil
}

func discardActionState(parent context.Context, g *guest, id string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), time.Minute)
	defer cancel()
	c, err := openActionStateCatalog(g.config.Provider)
	if err != nil {
		return err
	}
	lock := c.lock(id)
	if err := lockSnapshot(ctx, lock, false); err != nil {
		return errors.Join(err, lock.Close())
	}
	defer lock.Close()
	// Fence the checkpoint before deletion so a cleanup failure cannot
	// leave an aborted action visible as a usable result.
	if err := c.write(id, durableState{ID: id}); err != nil {
		return err
	}
	if a := g.cuaAllocation; a != nil {
		if err := a.api.deleteActionCheckpoint(ctx, id); err != nil {
			return err
		}
		return errors.Join(os.Remove(c.path(id)), os.RemoveAll(filepath.Join(string(c), id)))
	}
	return c.removeState(ctx, id, durableState{ID: id})
}
