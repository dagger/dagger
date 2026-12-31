package schema

import (
	"context"
	"fmt"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
)

const workspaceLockingVersion = "v1.0.0-beta.10"

// lookupLockForAPI enables pinned locking only for API views that support it. It is nil for
// the others, whose lookups are live whatever a lock says, and where the work that makes the
// lookup has it made live.
func lookupLockForAPI(
	ctx context.Context,
	query *core.Query,
	operation string,
) (*core.WorkspaceLookupLock, error) {
	if !core.Supports(ctx, workspaceLockingVersion) || core.WorkspaceLookupLockDisabled(ctx) {
		return nil, nil
	}
	if dagql.LiveLookups(ctx) {
		// A function that is called for such work can be called for other work too, which
		// finds in the lock what the function looks up.
		dagql.MarkWorkspaceLockRead(ctx)
		return nil, nil
	}

	lookupLock, err := core.LoadWorkspaceLookupLock(ctx, query)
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
	lookupLock *core.WorkspaceLookupLock,
	resolution lookupLockResolution,
	operation string,
	inputs []any,
	value string,
) error {
	lookupLock.Note(ctx, operation, inputs, value)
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
// is made again looks up a Git ref that has none only where no call that must record the
// pin finds the result, and no image: the session's clients share what a tag was
// resolved to.
func resolveLookupFromLoadedLock(
	ctx context.Context,
	lookupLock *core.WorkspaceLookupLock,
	operation string,
	inputs []any,
) (lookupLockResolution, error) {
	resolution := lookupLockResolution{}
	if lookupLock == nil {
		return resolution, nil
	}
	if lookupLock.Refresh {
		// The caller reads the lock and writes it as a whole.
		if !lookupLock.Override {
			dagql.MarkWorkspaceLockRead(ctx)
		}
		return resolution, nil
	}

	lockValue, ok := lookupLock.Lock.GetLookup(workspace.CoreLockNamespace, operation, inputs)
	lookupLock.Note(ctx, operation, inputs, lockValue)
	if !ok {
		if lookupLock.ReadOnly {
			return resolution, nil
		}
		resolution.ShouldWrite = true
		switch operation {
		case workspace.LockOperationOCISHA, workspace.LockOperationOCILatest:
			return resolution, core.RefuseReplay(ctx, operation+" would record a pin in the workspace lock")
		}
		return resolution, core.RefuseUnpinnedReplay(ctx, operation)
	}

	resolution.Pin = lockValue
	return resolution, nil
}
