package schema

import (
	"context"
	"fmt"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
)

const workspaceLockingVersion = "v1.0.0-beta.10"

type workspaceLookupLock struct {
	ctx   context.Context
	query *core.Query
	// lock is nil if the workspace has none.
	lock    *workspace.Lock
	refresh bool
	// readOnly marks a lock with nowhere to write back to, such as the
	// committed lock of a remote Git workspace: its pins apply, but a lookup
	// it has no entry for resolves live without recording one.
	readOnly bool
	// override marks a lock that the caller gave its lookups in place of that of the
	// client's workspace, so that they read nothing of the client's.
	override bool
}

// note notes on the work under ctx that it looked up what the client's lock can pin, and
// found value, or "" for nothing yet.
func (l *workspaceLookupLock) note(ctx context.Context, operation string, inputs []any, value string) {
	if l == nil || l.override || l.refresh {
		return
	}
	core.NoteWorkspaceLookup(ctx, l.lock, operation, inputs, value)
}

// refuseReplay fails, for the reason why, a step of a read plan that is made again
// (core.ActiveModuleCall), and does nothing outside of one. A resolver calls it before
// it does more than read, as a plan may not be what the function does this time. No
// other call that waits for the step's gets the error: it makes the call itself.
func refuseReplay(ctx context.Context, why string) error {
	if _, replaying := core.ActiveModuleCallFromContext(ctx); !replaying {
		return nil
	}
	dagql.DeclineReuse(ctx)
	return fmt.Errorf("a read plan is not made again: %s", why)
}

type workspaceLookupLockOverrideKey struct{}
type workspaceLookupLockDisabledKey struct{}
type workspaceLookupLockRefreshKey struct{}

// withoutWorkspaceLookupLock resolves lookups made with ctx live: without
// reading or writing the workspace lock, and without reusing the session's
// listing of a git remote.
func withoutWorkspaceLookupLock(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, workspaceLookupLockDisabledKey{}, true)
	ctx = core.ContextWithLiveGitRemote(ctx)
	return dagql.WithPerClientCacheScope(ctx)
}

func workspaceLookupLockDisabled(ctx context.Context) bool {
	disabled, _ := ctx.Value(workspaceLookupLockDisabledKey{}).(bool)
	return disabled
}

func withWorkspaceLookupLockRefresh(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, workspaceLookupLockRefreshKey{}, true)
	return dagql.WithPerClientCacheScope(ctx)
}

func workspaceLookupLockRefresh(ctx context.Context) bool {
	refresh, _ := ctx.Value(workspaceLookupLockRefreshKey{}).(bool)
	return refresh
}

func withWorkspaceLookupLockOverride(ctx context.Context, lock *workspace.Lock) context.Context {
	ctx = context.WithValue(ctx, workspaceLookupLockOverrideKey{}, lock)
	ctx = core.ContextWithVanityURLLookupLock(ctx, lock)
	return dagql.WithPerClientCacheScope(ctx)
}

func loadWorkspaceLookupLock(ctx context.Context, query *core.Query) (*workspaceLookupLock, error) {
	if lock, ok := ctx.Value(workspaceLookupLockOverrideKey{}).(*workspace.Lock); ok && lock != nil {
		return &workspaceLookupLock{
			lock:     lock,
			refresh:  workspaceLookupLockRefresh(ctx),
			override: true,
		}, nil
	}

	lock, ok, err := query.CurrentWorkspaceLock(ctx, true)
	if err != nil {
		return nil, err
	}
	if ok {
		return &workspaceLookupLock{
			ctx:     ctx,
			query:   query,
			lock:    lock,
			refresh: workspaceLookupLockRefresh(ctx),
		}, nil
	}

	// Without a writable binding, a remote workspace's committed lock still
	// pins its lookups.
	lock, ok, err = query.CurrentWorkspaceLock(ctx, false)
	if err != nil {
		return nil, err
	}
	if !ok {
		lock = nil
	}
	return &workspaceLookupLock{
		lock:     lock,
		refresh:  workspaceLookupLockRefresh(ctx),
		readOnly: true,
	}, nil
}

func (l *workspaceLookupLock) SetLookup(namespace, operation string, inputs []any, value string) error {
	if l == nil {
		return fmt.Errorf("workspace lock is required")
	}
	if l.readOnly {
		return fmt.Errorf("workspace lock is read-only")
	}
	if l.query != nil {
		if err := l.query.SetCurrentWorkspaceLookup(l.ctx, namespace, operation, inputs, value); err != nil {
			return err
		}
	}
	if err := l.lock.SetLookup(namespace, operation, inputs, value); err != nil {
		return err
	}
	return nil
}

// lookupLockForAPI enables pinned locking only for API views that support it. It is nil for
// the others, whose lookups are live whatever a lock says.
func lookupLockForAPI(
	ctx context.Context,
	query *core.Query,
	operation string,
) (*workspaceLookupLock, error) {
	if !core.Supports(ctx, workspaceLockingVersion) || workspaceLookupLockDisabled(ctx) {
		return nil, nil
	}

	lookupLock, err := loadWorkspaceLookupLock(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("%s lockfile: %w", operation, err)
	}
	return lookupLock, nil
}

type lookupLockResolution struct {
	Pin         string
	ShouldWrite bool
}

// recordResolvedLookup records in the lock what a lookup that it had no pin for was
// resolved to, if it is one that lookups are recorded in. A read plan that is made again
// records nothing: it looks up what an earlier run did, which this one may not.
func recordResolvedLookup(
	ctx context.Context,
	lookupLock *workspaceLookupLock,
	resolution lookupLockResolution,
	operation string,
	inputs []any,
	value string,
) error {
	lookupLock.note(ctx, operation, inputs, value)
	if !resolution.ShouldWrite || lookupLock == nil {
		return nil
	}
	if _, replaying := core.ActiveModuleCallFromContext(ctx); replaying {
		return nil
	}
	if err := lookupLock.SetLookup(workspace.CoreLockNamespace, operation, inputs, value); err != nil {
		return fmt.Errorf("set lock entry for %s: %w", operation, err)
	}
	return nil
}

// resolveLookupFromLoadedLock is what the lock says of a lookup. A lookup that has
// no pin there yet is recorded once it is resolved (recordResolvedLookup). A read plan that
// is made again doesn't look up an image that has none: the session's clients share what
// a tag was resolved to, so the function would find that and record nothing either.
func resolveLookupFromLoadedLock(
	ctx context.Context,
	lookupLock *workspaceLookupLock,
	operation string,
	inputs []any,
) (lookupLockResolution, error) {
	resolution := lookupLockResolution{}
	if lookupLock == nil {
		return resolution, nil
	}
	if lookupLock.refresh {
		// The caller reads the lock and writes it as a whole.
		if !lookupLock.override {
			dagql.MarkWorkspaceLockRead(ctx)
		}
		return resolution, nil
	}

	lockValue, ok := lookupLock.lock.GetLookup(workspace.CoreLockNamespace, operation, inputs)
	lookupLock.note(ctx, operation, inputs, lockValue)
	if !ok {
		if lookupLock.readOnly {
			return resolution, nil
		}
		resolution.ShouldWrite = true
		switch operation {
		case workspace.LockOperationOCISHA, workspace.LockOperationOCILatest:
			return resolution, refuseReplay(ctx, operation+" would record a pin in the workspace lock")
		}
		return resolution, nil
	}

	resolution.Pin = lockValue
	return resolution, nil
}
