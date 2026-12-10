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

const (
	actionStateStore       = "mac-action-states-v2"
	legacyActionStateStore = "mac-action-states-v1"
)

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
		return actionRootDenied()
	}
	if r.CaptureMachine {
		if len(r.Secrets) != 0 {
			return status.Error(codes.InvalidArgument, "a Mac action that saves VM state cannot use secrets")
		}
		if !m.supportsActionCapture(p.host) {
			return status.Error(codes.FailedPrecondition, "saving a Mac action requires a VM provider with persistent VM state")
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
	if (r.PrivateMachine || r.Root || r.CaptureMachine) && !g.config.sharedContainer {
		header.Set(PrivateMachineHeader, "1")
	}
	if r.CaptureMachine {
		header.Set(CaptureMachineHeader, "1")
	}
	if allowsLiveOutput(r) {
		header.Set(LiveOutputHeader, "1")
		header.Set(LiveCPUHeader, "1")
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
		return status.Error(codes.InvalidArgument, "invalid Mac VM state commit")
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
	g.config.actionStateRoot = g.config.actionStateRoot || request.Root
	var snapshot *State
	if g.cuaAllocation != nil {
		snapshot, err = captureCuaActionState(ctx, g, request.Environment)
	} else {
		if err := g.shutdown(ctx); err != nil {
			return fmt.Errorf("stop Mac VM before saving its state: %w", err)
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

func actionStateCatalogPath(provider, store string) (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	if provider == "cua" {
		return filepath.Abs(filepath.Join(cache, "dagger", cuaStateDirectory, store))
	}
	key, err := lumeStoreKey()
	if err != nil {
		return "", err
	}
	if store == legacyActionStateStore {
		return filepath.Abs(filepath.Join(cache, "dagger", store, key))
	}
	return filepath.Abs(filepath.Join(cache, "dagger", store, key, actionStateHash(os.Getenv("LUME_HOME"))))
}

func openActionStateCatalog(provider string) (_ snapshotCatalog, rerr error) {
	if provider == "cua" {
		defer sanitizeMacVMError(&rerr)
	}
	dir, err := actionStateCatalogPath(provider, actionStateStore)
	if err != nil {
		return "", err
	}
	if err := makePrivateCuaDir(dir); err != nil {
		return "", err
	}
	if err := checkCuaStateParents(dir); err != nil {
		return "", err
	}
	return snapshotCatalog(dir), nil
}

func actionStateUnavailable() error {
	return status.Error(codes.NotFound, "saved Mac action VM state expired or is unavailable")
}

func readCapturedActionState(c snapshotCatalog, m machine, environment, id string) (durableState, error) {
	record, err := c.read(id)
	if errors.Is(err, fs.ErrNotExist) || err == nil && (!record.Ready || record.Environment != environment || record.ID != id) {
		return durableState{}, actionStateUnavailable()
	}
	if err == nil && record.RequiresRoot && !m.allowsPrivateRoot() {
		return durableState{}, actionRootDenied()
	}
	return record, err
}

func findCapturedActionState(m machine, environment, id string) (_ actionStateRef, _ durableState, rerr error) {
	if m.Provider == "cua" {
		defer sanitizeMacVMError(&rerr)
	}
	suffix, valid := strings.CutPrefix(id, durableVMNamePrefix)
	if !valid || !affinityID.MatchString(strings.ToUpper(suffix)) {
		return actionStateRef{}, durableState{}, actionStateUnavailable()
	}
	for _, store := range []string{actionStateStore, legacyActionStateStore} {
		dir, err := actionStateCatalogPath(m.Provider, store)
		if err != nil {
			return actionStateRef{}, durableState{}, err
		}
		info, err := os.Lstat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return actionStateRef{}, durableState{}, err
		}
		if err := checkPrivateActionCatalog(dir, info); err != nil {
			return actionStateRef{}, durableState{}, err
		}
		ref := actionStateRef{snapshotCatalog(dir), store == legacyActionStateStore}
		record, err := readCapturedActionState(ref.catalog, m, environment, id)
		if err == nil && ref.legacy && m.allowsPrivateRoot() {
			// The legacy environment ID includes the root policy. Preserve that
			// policy when capturing a descendant without a recorded root flag.
			record.RequiresRoot = true
		}
		if status.Code(err) != codes.NotFound {
			return ref, record, err
		}
	}
	return actionStateRef{}, durableState{}, actionStateUnavailable()
}

func checkPrivateActionCatalog(dir string, info fs.FileInfo) error {
	uid, known := defaultMacOwner(info)
	if !known || uid != os.Geteuid() || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return errors.New("use a private user-owned Mac action state catalog")
	}
	return checkCuaStateParents(dir)
}

type actionStateRef struct {
	catalog snapshotCatalog
	legacy  bool
}

func (ref actionStateRef) lock(id string) *flock.Flock {
	if ref.legacy {
		return ref.catalog.lock(id)
	}
	return flock.New(ref.catalog.path(id) + ".lock")
}

func (ref actionStateRef) closeAfterCapture(lock *flock.Flock, id string) {
	if _, err := os.Lstat(ref.catalog.path(id)); errors.Is(err, fs.ErrNotExist) {
		_ = os.Remove(lock.Path())
	}
	_ = lock.Close()
}

func lockCapturedActionState(ctx context.Context, m machine, environment, id string, forPin bool) (_ actionStateRef, _ *flock.Flock, rerr error) {
	if m.Provider == "cua" {
		defer sanitizeMacVMError(&rerr)
	}
	ref, _, err := findCapturedActionState(m, environment, id)
	if err != nil {
		return ref, nil, err
	}
	if forPin && ref.legacy {
		return ref, nil, actionStateUnavailable()
	}
	lock := ref.lock(id)
	if err := lockSnapshot(ctx, lock, true); err != nil {
		return ref, nil, errors.Join(err, lock.Close())
	}
	_, err = readCapturedActionState(ref.catalog, m, environment, id)
	if err == nil && !ref.legacy {
		err = checkActionCheckpoint(ctx, m, ref.catalog, id)
	}
	if err != nil {
		_ = lock.Close()
		return ref, nil, err
	}
	now := time.Now()
	if err := os.Chtimes(ref.catalog.path(id), now, now); err != nil {
		return ref, nil, errors.Join(err, lock.Close())
	}
	return ref, lock, nil
}

func checkActionCheckpoint(ctx context.Context, m machine, c snapshotCatalog, id string) error {
	var err error
	if m.Provider == "cua" {
		err = checkCuaActionCheckpoint(c, id)
	} else {
		err = requireStoppedVM(ctx, id)
	}
	if errors.Is(err, fs.ErrNotExist) || status.Code(err) == codes.FailedPrecondition {
		return actionStateUnavailable()
	}
	return err
}

type deleteActionSnapshot func(context.Context, string) error

// Collect only this provider's unused action states. The deadline bounds the
// time an opportunistic collection can add to another build.
func (ref actionStateRef) collectActionStates(parent context.Context, now time.Time, remove deleteActionSnapshot) {
	c := ref.catalog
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
		ref.collectActionState(ctx, id, now, remove)
	}
}

func (ref actionStateRef) collectActionState(ctx context.Context, id string, now time.Time, remove deleteActionSnapshot) {
	c := ref.catalog
	lock := ref.lock(id)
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
		if err := os.Remove(c.path(id)); err == nil && !ref.legacy {
			// Readers recheck the manifest under this lock. An ID is never reused.
			_ = os.Remove(lock.Path())
		}
	}
}

func collectActionStates(ctx context.Context, provider string, c snapshotCatalog, remove deleteActionSnapshot) {
	now := time.Now()
	(actionStateRef{catalog: c}).collectActionStates(ctx, now, remove)
	if dir, err := actionStateCatalogPath(provider, legacyActionStateStore); err == nil {
		if info, err := os.Lstat(dir); err == nil && checkPrivateActionCatalog(dir, info) == nil {
			(actionStateRef{catalog: snapshotCatalog(dir), legacy: true}).collectActionStates(ctx, now, remove)
		}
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
	collectActionStates(ctx, "lume", c, deleteLumeActionState)
	state := durableState{ID: durableVMNamePrefix + rand.Text(), Environment: environment, RequiresRoot: g.config.actionStateRoot}
	ref := actionStateRef{catalog: c}
	lock := ref.lock(state.ID)
	if err := lockSnapshot(ctx, lock, false); err != nil {
		return nil, errors.Join(err, lock.Close())
	}
	defer ref.closeAfterCapture(lock, state.ID)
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

func discardActionState(parent context.Context, g *guest, id string) (rerr error) {
	if g.config.Provider == "cua" {
		defer sanitizeMacVMError(&rerr)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), time.Minute)
	defer cancel()
	c, err := openActionStateCatalog(g.config.Provider)
	if err != nil {
		return err
	}
	ref := actionStateRef{catalog: c}
	lock := ref.lock(id)
	if err := lockSnapshot(ctx, lock, false); err != nil {
		return errors.Join(err, lock.Close())
	}
	defer ref.closeAfterCapture(lock, id)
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
