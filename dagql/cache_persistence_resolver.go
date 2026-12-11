package dagql

import (
	"context"
	"fmt"

	"github.com/dagger/dagger/dagql/call"
)

type sharedResultLookupMode uint8

const (
	sharedResultLookupExact sharedResultLookupMode = iota
	sharedResultLookupCanonicalEquivalent
	// sharedResultLookupCanonicalEquivalentForSession additionally refuses to
	// serve a result whose required session resources the session has not
	// bound. Value loads use it: without the check, an exact-ID load served
	// the result whenever no canonical candidate passed the session filter,
	// omitting the resource checks that request and digest lookups enforce.
	sharedResultLookupCanonicalEquivalentForSession
	// sharedResultLookupExactForSession returns the result of that number
	// itself, never one standing in for it, and only if the session has bound the
	// session resources the result requires, as
	// sharedResultLookupCanonicalEquivalentForSession checks.
	sharedResultLookupExactForSession
)

func (c *Cache) PersistedSnapshotLinksByResultID(ctx context.Context, resultID uint64) ([]PersistedSnapshotRefLink, error) {
	// Startup/import paths intentionally inspect persisted entries without adding
	// session ownership. These results are retained by persisted edges directly
	// or by dependency closure from another persisted result.
	lookup, err := c.sharedResultByResultID(ctx, "", sharedResultID(resultID), sharedResultLookupExact)
	if err != nil {
		return nil, err
	}

	return lookup.res.loadSnapshotOwnerLinks(), nil
}

func (c *Cache) PersistedResultID(res AnyResult) (uint64, error) {
	if res == nil {
		return 0, fmt.Errorf("persisted result ID: nil result")
	}
	if c == nil {
		return 0, fmt.Errorf("persisted result ID for %T: nil cache", res)
	}
	shared := res.cacheSharedResult()
	if shared == nil {
		return 0, fmt.Errorf("persisted result ID for %T: result is not cache-backed", res)
	}
	if shared.id == 0 {
		return 0, fmt.Errorf("persisted result ID for %T: zero shared result ID", res)
	}
	return uint64(shared.id), nil
}

// sharedResultLookup is the outcome of sharedResultByResultID: the resolved
// result plus the bookkeeping the serve paths need. requiredGenAtCheck is
// the result's requirement generation, captured inside the same egraphMu
// critical section that ran the session-resource pre-check for the
// requirement-checked mode; serve paths compare it at serve time to detect
// growth of the stored required set after the pre-check.
type sharedResultLookup struct {
	res                *sharedResult
	requiredGenAtCheck uint64
	alreadyTracked     bool
	trackedCount       int
}

// sharedResultByResultID resolves resultID for sessionID under the given
// lookup mode.
func (c *Cache) sharedResultByResultID(ctx context.Context, sessionID string, resultID sharedResultID, mode sharedResultLookupMode) (sharedResultLookup, error) {
	if c == nil {
		return sharedResultLookup{}, fmt.Errorf("resolve result %d: nil cache", resultID)
	}
	if resultID == 0 {
		return sharedResultLookup{}, fmt.Errorf("resolve result: zero result ID")
	}
	if mode != sharedResultLookupExact && sessionID == "" {
		return sharedResultLookup{}, fmt.Errorf("resolve result %d: canonical equivalent lookup requires session ID", resultID)
	}
	if sessionID == "" {
		// A decode under a load that read its graph (graphReads) finds the
		// entries its payloads name there.
		if row := graphReadsOf(ctx).row(resultID); row != nil {
			return sharedResultLookup{res: row.res, requiredGenAtCheck: row.res.requiredSessionResourcesGen.Load()}, nil
		}
		readHold := c.readLockGraphGathered(ctx, workOther)
		res := c.resultsByID[resultID]
		var requiredGenAtCheck uint64
		if res != nil {
			requiredGenAtCheck = res.requiredSessionResourcesGen.Load()
		}
		readHold.Unlock()
		if res == nil {
			return sharedResultLookup{}, fmt.Errorf("resolve result %d: missing shared result", resultID)
		}
		return sharedResultLookup{res: res, requiredGenAtCheck: requiredGenAtCheck}, nil
	}

	// The canonical pick and the session claim only read the e-graph, so
	// concurrent ID loads share the lock (see acquireSessionResultLocked).
	// The deferred unlock matters on panic: resolvePath recovers a panic
	// raised in this section, and a lock left held would block every later
	// cache operation in the engine.
	readHold := c.readLockGraphGathered(ctx, workOther)
	defer readHold.Unlock()
	res := c.resultsByID[resultID]
	if res == nil {
		return sharedResultLookup{}, fmt.Errorf("resolve result %d: missing shared result", resultID)
	}
	if c.testInResultIDLookup != nil {
		c.testInResultIDLookup(res)
	}
	if mode == sharedResultLookupCanonicalEquivalent || mode == sharedResultLookupCanonicalEquivalentForSession {
		// Require clean attachment, as publication adoption does: without it
		// an entry standing in could be one whose attachment is still open or
		// has failed, and the load would inherit its barrier wait or
		// attachment error.
		res = c.canonicalEquivalentSharedResultLocked(sessionID, res, c.clockNow().Unix(), true, true)
	}
	if (mode == sharedResultLookupCanonicalEquivalentForSession || mode == sharedResultLookupExactForSession) &&
		!c.sessionSatisfiesResourceRequirementsLocked(sessionID, res) {
		return sharedResultLookup{}, fmt.Errorf("resolve result %d: session %q has not bound the session resources this result requires", resultID, sessionID)
	}
	// Captured inside the same critical section as the requirement pre-check
	// above, for the same reason lookupCacheForRequest captures before its
	// unlock.
	requiredGenAtCheck := res.requiredSessionResourcesGen.Load()

	alreadyTracked, trackedCount, err := c.acquireSessionResultLocked(ctx, sessionID, res)
	if err != nil {
		return sharedResultLookup{}, err
	}

	return sharedResultLookup{
		res:                res,
		requiredGenAtCheck: requiredGenAtCheck,
		alreadyTracked:     alreadyTracked,
		trackedCount:       trackedCount,
	}, nil
}

func (c *Cache) loadResultByResultID(ctx context.Context, sessionID string, dag *Server, resultID uint64) (AnyResult, error) {
	mode := sharedResultLookupExact
	if sessionID != "" {
		mode = sharedResultLookupCanonicalEquivalentForSession
	}

	lookup, err := c.sharedResultByResultID(ctx, sessionID, sharedResultID(resultID), mode)
	if err != nil {
		return nil, err
	}

	return c.loadSelectedResultByResultID(ctx, sessionID, dag, resultID, lookup)
}

// Both ordinary loads and schema selection retain the same decode, resource
// generation and session-release checks after acquiring session ownership.
func (c *Cache) loadSelectedResultByResultID(ctx context.Context, sessionID string, dag *Server, resultID uint64, lookup sharedResultLookup) (AnyResult, error) {
	wrapped := Result[Typed]{
		shared:   lookup.res,
		hitCache: true,
	}
	loaded, err := c.ensurePersistedHitValueLoaded(ctx, dag, wrapped)
	if err != nil {
		return nil, err
	}
	if sessionID != "" {
		if c.testBeforeServeRequirementRecheck != nil {
			c.testBeforeServeRequirementRecheck(lookup.res)
		}
		if !c.sessionStillSatisfiesResourceRequirements(ctx, sessionID, lookup.res, lookup.requiredGenAtCheck) {
			// The required set grew after the requirement pre-check in
			// sharedResultByResultID; refuse rather than serve. The session
			// edge recorded there stays until session release.
			return nil, fmt.Errorf("resolve result %d: session %q has not bound the session resources this result requires", resultID, sessionID)
		}
	}
	if sessionID != "" && c.traceEnabled() {
		c.traceSessionResultTracked(ctx, sessionID, loaded, lookup.alreadyTracked, lookup.trackedCount)
	}
	return loaded, nil
}

// loadResultByHandle loads the result a client names by its handle: the work
// it is made for, if any, got the result from where its own calls don't say.
func (c *Cache) loadResultByHandle(ctx context.Context, sessionID string, dag *Server, resultID uint64) (AnyResult, error) {
	res, err := c.loadResultByResultID(ctx, sessionID, dag, resultID)
	if err == nil && sessionID != "" {
		observedCollectorFrom(ctx).loadedByHandle(res)
	}
	return res, err
}

func (c *Cache) LoadResultByResultID(ctx context.Context, sessionID string, dag *Server, resultID uint64) (AnyResult, error) {
	op, err := c.beginSessionOperation(sessionID)
	if err != nil {
		return nil, fmt.Errorf("load result %d: %w", resultID, err)
	}
	res, loadErr := c.loadResultByHandle(ctx, sessionID, dag, resultID)
	if op.finish(loadErr == nil && res != nil) {
		return nil, fmt.Errorf("load result %d: %w: %q", resultID, ErrCacheSessionReleased, sessionID)
	}
	return res, loadErr
}

func (c *Cache) ResultCallByResultID(ctx context.Context, sessionID string, resultID uint64) (*ResultCall, error) {
	op, err := c.beginSessionOperation(sessionID)
	if err != nil {
		return nil, fmt.Errorf("resolve result %d call frame: %w", resultID, err)
	}
	frame, callErr := c.loadResultCallByResultID(ctx, sessionID, resultID)
	if op.finish(callErr == nil && frame != nil) {
		return nil, fmt.Errorf("resolve result %d call frame: %w: %q", resultID, ErrCacheSessionReleased, sessionID)
	}
	return frame, callErr
}

// RecipeIDByResultID is Result.RecipeID of the result a handle names, without
// loading its value.
func (c *Cache) RecipeIDByResultID(ctx context.Context, sessionID string, resultID uint64) (*call.ID, error) {
	op, err := c.beginSessionOperation(sessionID)
	if err != nil {
		return nil, fmt.Errorf("resolve result %d recipe ID: %w", resultID, err)
	}
	id, idErr := c.loadRecipeIDByResultID(ctx, sessionID, resultID)
	if op.finish(idErr == nil && id != nil) {
		return nil, fmt.Errorf("resolve result %d recipe ID: %w: %q", resultID, ErrCacheSessionReleased, sessionID)
	}
	return id, idErr
}

func (c *Cache) loadRecipeIDByResultID(ctx context.Context, sessionID string, resultID uint64) (*call.ID, error) {
	mode := sharedResultLookupExact
	if sessionID != "" {
		mode = sharedResultLookupCanonicalEquivalent
	}

	lookup, err := c.sharedResultByResultID(ctx, sessionID, sharedResultID(resultID), mode)
	if err != nil {
		return nil, err
	}
	frame := lookup.res.loadResultCall()
	if frame == nil {
		return nil, fmt.Errorf("resolve result %d recipe ID: missing result call frame", resultID)
	}
	return lookup.res.recipeID(ctx, c, frame)
}

func (c *Cache) loadResultCallByResultID(ctx context.Context, sessionID string, resultID uint64) (*ResultCall, error) {
	mode := sharedResultLookupExact
	if sessionID != "" {
		mode = sharedResultLookupCanonicalEquivalent
	}

	lookup, err := c.sharedResultByResultID(ctx, sessionID, sharedResultID(resultID), mode)
	if err != nil {
		return nil, err
	}
	frame := lookup.res.loadResultCall()
	if frame == nil {
		return nil, fmt.Errorf("resolve result %d call frame: missing result call frame", resultID)
	}
	return frame.clone(), nil
}

func (c *Cache) resultCallRefByResultID(ctx context.Context, sessionID string, resultID uint64) (*ResultCallRef, error) {
	op, err := c.beginSessionOperation(sessionID)
	if err != nil {
		return nil, fmt.Errorf("resolve result %d call ref: %w", resultID, err)
	}
	lookup, lookupErr := c.sharedResultByResultID(
		ctx,
		sessionID,
		sharedResultID(resultID),
		sharedResultLookupCanonicalEquivalent,
	)
	var ref *ResultCallRef
	if lookupErr == nil {
		frame := lookup.res.loadResultCall()
		if frame == nil {
			lookupErr = fmt.Errorf("resolve result %d call ref: missing result call frame", resultID)
		} else if frame.Type == nil || frame.Type.NamedType != "Query" {
			ref = &ResultCallRef{ResultID: uint64(lookup.res.id), shared: lookup.res}
			if lookup.res.id != sharedResultID(resultID) {
				ref.named = sharedResultID(resultID)
			}
		}
	}
	if op.finish(lookupErr == nil && ref != nil) {
		return nil, fmt.Errorf("resolve result %d call ref: %w: %q", resultID, ErrCacheSessionReleased, sessionID)
	}
	if lookupErr != nil {
		return nil, lookupErr
	}
	return ref, nil
}

func (c *Cache) WalkResultCall(rootCall *ResultCall, visit func(*ResultCallRef, *ResultCall) error) error {
	if rootCall == nil {
		return nil
	}
	seenCalls := map[*ResultCall]struct{}{}
	seenResultIDs := map[uint64]struct{}{}

	var walkLiteral func(*ResultCallLiteral) error
	var walkRef func(*ResultCallRef) error
	var walkCall func(*ResultCall) error

	walkLiteral = func(lit *ResultCallLiteral) error {
		if lit == nil {
			return nil
		}
		switch lit.Kind {
		case ResultCallLiteralKindResultRef:
			return walkRef(lit.ResultRef)
		case ResultCallLiteralKindList:
			for _, item := range lit.ListItems {
				if err := walkLiteral(item); err != nil {
					return err
				}
			}
		case ResultCallLiteralKindObject:
			for _, field := range lit.ObjectFields {
				if field == nil {
					continue
				}
				if err := walkLiteral(field.Value); err != nil {
					return fmt.Errorf("field %q: %w", field.Name, err)
				}
			}
		}
		return nil
	}

	walkRef = func(ref *ResultCallRef) error {
		if ref == nil {
			return nil
		}
		frame := ref.Call
		if frame == nil {
			if ref.ResultID == 0 {
				return nil
			}
			if _, seen := seenResultIDs[ref.ResultID]; seen {
				return nil
			}
			seenResultIDs[ref.ResultID] = struct{}{}
			frame = c.resultCallByResultID(sharedResultID(ref.ResultID))
			if frame == nil {
				return fmt.Errorf("missing result call frame for result %d", ref.ResultID)
			}
		}
		if visit != nil {
			if err := visit(ref, frame); err != nil {
				return err
			}
		}
		return walkCall(frame)
	}

	walkCall = func(call *ResultCall) error {
		if call == nil {
			return nil
		}
		if _, seen := seenCalls[call]; seen {
			return nil
		}
		seenCalls[call] = struct{}{}

		if call.Module != nil {
			if err := walkRef(call.Module.ResultRef); err != nil {
				return fmt.Errorf("module %q: %w", call.Module.Name, err)
			}
		}
		if err := walkRef(call.Receiver); err != nil {
			return fmt.Errorf("receiver: %w", err)
		}
		for _, arg := range call.Args {
			if arg == nil {
				continue
			}
			if err := walkLiteral(arg.Value); err != nil {
				return fmt.Errorf("arg %q: %w", arg.Name, err)
			}
		}
		for _, input := range call.ImplicitInputs {
			if input == nil {
				continue
			}
			if err := walkLiteral(input.Value); err != nil {
				return fmt.Errorf("implicit input %q: %w", input.Name, err)
			}
		}
		return nil
	}

	return walkCall(rootCall)
}

func (c *Cache) LoadPersistedObjectByResultID(ctx context.Context, dag *Server, resultID uint64) (AnyObjectResult, error) {
	// Startup/import paths intentionally reload persisted objects without adding
	// session ownership. These results are retained by persisted edges directly
	// or by dependency closure from another persisted result.
	res, err := c.loadResultByResultID(ctx, "", dag, resultID)
	if err != nil {
		return nil, err
	}
	obj, ok := res.(AnyObjectResult)
	if !ok {
		return nil, fmt.Errorf("load persisted object by result ID %d: result is %T", resultID, res)
	}
	return obj, nil
}
