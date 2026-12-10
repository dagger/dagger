package dagql

import (
	"context"
	"errors"
	"fmt"

	set "github.com/hashicorp/go-set/v3"
)

// DetachReceiver makes res stop depending on its receiver, and reports
// whether it did.
//
// A result depends on every input its call frame names, so that its recipe
// can be rebuilt and what its value reads of them stays in the cache. A
// result whose value was made from its receiver's by copying reads nothing
// of the receiver once it is complete: `x.withFoo(1)` holds everything of x
// it has a use for. Its edge to the receiver then keeps the receiver, and
// through it the whole chain of calls the value came by, only for the
// recipe's sake. The caller vouches that res is such a result, and gives up
// the recipe.
//
// res keeps its identity. Its frame names the receiver by recipe digest
// alone (ResultCallKindRecipe) in place of the result, so its own recipe
// digest, the digests derived from it and the recipe digests of the calls
// made on it afterwards are what they were. It keeps requiring the session
// resources the receiver required. What changes is that a recipe ID of res,
// or of anything made from it, can no longer be rebuilt in this engine
// (ErrDetachedInput), nor the payloads of the calls below it sent again: a
// client that holds those calls' payloads still has the recipe, and loading
// it evaluates whichever of its calls the cache no longer holds.
//
// The receiver is collected if nothing else holds it, with what only it
// depended on. An edge that res's value declared to the same result
// (HasDependencyResults) is this edge, and goes with it.
//
// Not every result can be detached, and DetachReceiver then leaves res as it
// is: one with no receiver or already detached from it, one whose arguments
// name the receiver too, one with an evaluation still pending, which may
// read its receiver, one a persisted edge holds, whose stored frame must
// name results stored with it, and one that borrows a snapshot from a
// dependency instead of holding it.
func (c *Cache) DetachReceiver(ctx context.Context, res AnyResult) (bool, error) {
	if c == nil || res == nil {
		return false, nil
	}
	shared := res.cacheSharedResult()
	if shared == nil || shared.id == 0 {
		return false, nil
	}
	frame := shared.loadResultCall()
	if frame == nil || frame.Receiver == nil || frame.Receiver.ResultID == 0 {
		return false, nil
	}
	if !shared.lazyComplete() && !freshValueMade(res) {
		// An evaluation of it is still pending.
		return false, nil
	}
	receiverID := sharedResultID(frame.Receiver.ResultID)
	receiverFrame, err := frame.receiverCall(c)
	if err != nil {
		return false, fmt.Errorf("detach receiver: %w", err)
	}

	// Derived before the graph lock is taken: a digest's derivation reads
	// the frames of inputs known by result ID under it.
	recipe, err := frame.deriveRecipeDigest(c)
	if err != nil {
		return false, fmt.Errorf("detach receiver: recipe digest: %w", err)
	}
	receiverRecipe, err := receiverFrame.deriveRecipeDigest(c)
	if err != nil {
		return false, fmt.Errorf("detach receiver: receiver recipe digest: %w", err)
	}
	stub := &ResultCall{
		Kind:   ResultCallKindRecipe,
		Type:   receiverFrame.Type.clone(),
		Recipe: receiverRecipe,
	}
	// The content-preferred digests are functions of the inputs' frames
	// too. Both frames carry the values computed with the receiver in
	// reach, so they don't change either.
	if contentPreferred, err := receiverFrame.deriveContentPreferredDigest(c); err == nil {
		stub.ContentPreferred = &ResultCallContentPreferred{Recipe: receiverRecipe, Digest: contentPreferred}
	}
	_, _ = frame.deriveContentPreferredDigest(c)

	detached := frame.clone()
	detached.Receiver = &ResultCallRef{Call: stub}
	if resultCallNamesResult(detached, receiverID, map[*ResultCall]struct{}{}) {
		return false, nil
	}
	detached.knowRecipeDigest(recipe)

	ctx = context.WithoutCancel(ctx)
	step := c.lockGraphAs(ctx, "dagql.detachReceiver")
	receiver := c.resultsByID[receiverID]
	switch {
	case c.resultsByID[shared.id] != shared, receiver == nil:
		// Collected meanwhile.
	case shared.loadResultCall() != frame:
		// Replaced meanwhile: the next commit of the caller's detaches it.
	case !shared.deps.has(receiverID):
	case shared.persistedEnvelope != nil || shared.stored != nil:
	case c.hasPersistedEdgeLocked(shared.id):
	case borrowsSnapshot(shared):
	default:
		collected, onReleases, err := c.detachDependencyLocked(ctx, shared, receiver, detached)
		c.unlockGraphAs(step)
		c.partReads.forgetResults(collected)
		return true, errors.Join(err, runOnReleaseFuncs(ctx, onReleases))
	}
	c.unlockGraphAs(step)
	return false, nil
}

// hasDetachedReceiver reports whether res names its receiver by recipe
// digest alone (DetachReceiver).
func hasDetachedReceiver(res AnyResult) bool {
	if res == nil {
		return false
	}
	frame := res.cacheSharedResult().loadResultCall()
	return frame != nil && frame.Receiver != nil && frame.Receiver.Call != nil && frame.Receiver.Call.Kind == ResultCallKindRecipe
}

// reattachReceiver undoes DetachReceiver for a result whose receiver is in
// the cache again: res depends on receiver as it did, its frame names
// receiver's result, and its recipe can be rebuilt. A loader of res's recipe
// does this once it has loaded the receiver, which evaluated what the cache
// no longer held of it: the loader's client is then told res's whole recipe,
// like any recipe it loads, and not only the part res still knew. It does
// nothing unless receiver is the call res's frame names.
func (c *Cache) reattachReceiver(ctx context.Context, res, receiver AnyResult) error {
	if c == nil || !hasDetachedReceiver(res) || receiver == nil {
		return nil
	}
	shared, receiverShared := res.cacheSharedResult(), receiver.cacheSharedResult()
	if receiverShared == nil || receiverShared.id == 0 || receiverShared.id == shared.id {
		return nil
	}
	frame := shared.loadResultCall()
	receiverFrame := receiverShared.loadResultCall()
	if frame == nil || receiverFrame == nil {
		return nil
	}
	receiverRecipe, err := receiverFrame.deriveRecipeDigest(c)
	if err != nil {
		return fmt.Errorf("reattach receiver: receiver recipe digest: %w", err)
	}
	if !hasDetachedReceiver(res) || frame.Receiver.Call.Recipe != receiverRecipe {
		return nil
	}
	recipe, err := frame.deriveRecipeDigest(c)
	if err != nil {
		return fmt.Errorf("reattach receiver: recipe digest: %w", err)
	}
	_, _ = frame.deriveContentPreferredDigest(c)
	attached := frame.clone()
	attached.Receiver = &ResultCallRef{ResultID: uint64(receiverShared.id), shared: receiverShared}
	attached.knowRecipeDigest(recipe)

	step := c.lockGraphAs(ctx, "dagql.reattachReceiver")
	defer c.unlockGraphAs(step)
	if c.resultsByID[shared.id] != shared || c.resultsByID[receiverShared.id] != receiverShared || shared.loadResultCall() != frame {
		return nil
	}
	if err := c.addExplicitDependencyLocked(ctx, shared, receiverShared, "receiver_reattached"); err != nil {
		return err
	}
	shared.storeResultCall(attached)
	c.traceResultCallFrameUpdated(ctx, shared, "receiver_reattached", nil, attached)
	return nil
}

// detachDependencyLocked drops res's dependency on dep and stores frame,
// which no longer names dep, as res's frame. It returns the results the
// drop left unowned, which it collected, and what they release. Requires
// egraphMu for writing.
func (c *Cache) detachDependencyLocked(ctx context.Context, res, dep *sharedResult, frame *ResultCall) ([]sharedResultID, []OnReleaseFunc, error) {
	c.noteSavedEntryLocked(res.id)
	res.deps.remove(dep.id)
	res.dependencyOwnershipRevision++
	c.forgetDependencyEdgeLocked(res.id, dep.id)
	c.traceDependencyRemoved(ctx, res.id, dep.id, "receiver_detached")
	// The stored set already holds what dep required: only a later
	// recomputation would lose it (recomputeRequiredSessionResourcesLocked).
	if dep.requiredSessionResources != nil && !dep.requiredSessionResources.Empty() {
		if c.detachedSessionResources == nil {
			c.detachedSessionResources = make(map[sharedResultID]*set.TreeSet[SessionResourceHandle])
		}
		if kept := c.detachedSessionResources[res.id]; kept == nil {
			c.detachedSessionResources[res.id] = dep.requiredSessionResources.Copy()
		} else {
			c.detachedSessionResources[res.id] = kept.Union(dep.requiredSessionResources).(*set.TreeSet[SessionResourceHandle])
		}
	}
	c.storeResultCallLocked(res, frame)
	c.traceResultCallFrameUpdated(ctx, res, "receiver_detached", nil, frame)

	queue, err := c.decrementIncomingOwnershipLocked(ctx, dep, nil)
	var collected []sharedResultID
	onReleases, collectErr := c.collectUnownedResultsIntoLocked(ctx, queue, &collected)
	if len(collected) > 0 {
		// No session reaches a collected result again: its records of it
		// go, as they do when a release collects it (ReleaseOwnerScope).
		c.sessionMu.Lock()
		for _, resultID := range collected {
			for _, spans := range c.sessionLazySpansBySession {
				delete(spans, resultID)
			}
			for _, provisional := range c.sessionLazySpansProvisional {
				delete(provisional, resultID)
			}
			for _, anchors := range c.sessionLazyAnchors {
				delete(anchors, resultID)
			}
		}
		c.sessionMu.Unlock()
	}
	return collected, onReleases, errors.Join(err, collectErr)
}

// hasPersistedEdgeLocked reports whether a persisted edge holds the result.
// Requires egraphMu.
func (c *Cache) hasPersistedEdgeLocked(resultID sharedResultID) bool {
	_, persisted := c.persistedEdgesByResult[resultID]
	return persisted
}

// borrowsSnapshot reports whether res holds a snapshot through a
// dependency's hold of it instead of its own.
func borrowsSnapshot(res *sharedResult) bool {
	for _, link := range res.loadSnapshotOwnerLinks() {
		if link.Borrowed {
			return true
		}
	}
	return false
}

// resultCallNamesResult reports whether frame, or a call inlined in it,
// names the result numbered id as an input.
func resultCallNamesResult(frame *ResultCall, id sharedResultID, seen map[*ResultCall]struct{}) bool {
	if frame == nil {
		return false
	}
	if _, ok := seen[frame]; ok {
		return false
	}
	seen[frame] = struct{}{}
	ref := func(ref *ResultCallRef) bool {
		if ref == nil {
			return false
		}
		return sharedResultID(ref.ResultID) == id || resultCallNamesResult(ref.Call, id, seen)
	}
	var literal func(*ResultCallLiteral) bool
	literal = func(lit *ResultCallLiteral) bool {
		if lit == nil {
			return false
		}
		switch lit.Kind {
		case ResultCallLiteralKindResultRef:
			return ref(lit.ResultRef)
		case ResultCallLiteralKindList:
			for _, item := range lit.ListItems {
				if literal(item) {
					return true
				}
			}
		case ResultCallLiteralKindObject:
			for _, field := range lit.ObjectFields {
				if field != nil && literal(field.Value) {
					return true
				}
			}
		}
		return false
	}
	if ref(frame.Receiver) || frame.Module != nil && ref(frame.Module.ResultRef) {
		return true
	}
	for _, args := range [][]*ResultCallArg{frame.Args, frame.ImplicitInputs} {
		for _, arg := range args {
			if arg != nil && literal(arg.Value) {
				return true
			}
		}
	}
	return false
}
