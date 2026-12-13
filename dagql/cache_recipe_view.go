package dagql

import (
	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/dagql/call"
)

// ResultView is what the cache knows about one result, read without loading,
// claiming or evaluating it.
type ResultView struct {
	// Call is the call that made the result. It belongs to the cache: callers
	// must not change it.
	Call *ResultCall
	// Content is the content digest the cache holds for the result: the one
	// its equivalence classes carry, which can be one the call did not have
	// when it was made. It is empty for a result not identified by content.
	Content digest.Digest
	// Pending reports that the result still has deferred work, so that reading
	// what it holds could run the calls that make it. A result whose value this
	// engine does not hold is pending too, and so is one that is only stored
	// and not decoded here, unless a snapshot is known to be attached to it: its
	// stored form can hold an operation that has not run.
	Pending bool
	// Value is the value of the result, if this engine holds it decoded. It is
	// never loaded, decoded or evaluated for the caller, so it is nil for a
	// result that is only stored. It belongs to the cache: callers must not
	// change it.
	Value Typed
}

// ResultView returns what the cache knows about the result with the given ID,
// or false when the cache has no such result. It does not make the caller's
// session own the result.
func (c *Cache) ResultView(resultID uint64) (ResultView, bool) {
	if c == nil || resultID == 0 {
		return ResultView{}, false
	}
	read := c.readGraphAs(workOther)
	res := c.resultsByID[sharedResultID(resultID)]
	if res == nil {
		read.Unlock()
		return ResultView{}, false
	}
	view := ResultView{Call: res.loadResultCall()}
	noValue := res.noValueLocked()
	stored := res.storedWithoutSnapshot()
	for class := range c.outputEqClassRootsLocked(res.id) {
		for _, extra := range c.eqClassExtraDigests[class] {
			if extra.Label != call.ExtraDigestLabelContent || extra.Digest == "" {
				continue
			}
			// Several classes of one result can hold different content
			// digests. Pick one that does not depend on map order.
			if view.Content == "" || extra.Digest < view.Content {
				view.Content = extra.Digest
			}
		}
	}
	read.Unlock()
	if view.Call == nil {
		return ResultView{}, false
	}
	view.Pending = noValue || stored || HasPendingLazyComputation(Result[Typed]{shared: res})
	view.Value = res.loadSelf()
	return view, true
}

// storedWithoutSnapshot reports a result that this engine holds only as a
// stored envelope, with no snapshot known to be attached to it. Nothing of it
// is decoded, so nothing says whether the operation it stores has run.
func (res *sharedResult) storedWithoutSnapshot() bool {
	res.payloadMu.RLock()
	defer res.payloadMu.RUnlock()
	ownerLinks, _ := res.snapshotLinksLocked()
	return !res.hasValue && res.persistedEnvelope != nil && len(ownerLinks) == 0
}

// EquivalentResults reports whether the cache holds the two results to be
// interchangeable: they are one result, or they share an equivalence class.
func (c *Cache) EquivalentResults(a, b uint64) bool {
	if a == 0 || b == 0 {
		return false
	}
	if a == b {
		return true
	}
	read := c.readGraphAs(workOther)
	defer read.Unlock()
	classesA := c.outputEqClassRootsLocked(sharedResultID(a))
	if len(classesA) == 0 {
		return false
	}
	for class := range c.outputEqClassRootsLocked(sharedResultID(b)) {
		if _, ok := classesA[class]; ok {
			return true
		}
	}
	return false
}

// EquivalentCalls reports whether the cache holds the results of the two calls
// to be interchangeable: their recipes are the same, or their recipe digests
// share an equivalence class. It is for calls with no result of their own.
func (c *Cache) EquivalentCalls(a, b *ResultCall) bool {
	if a == nil || b == nil {
		return false
	}
	if a == b {
		return true
	}
	da, err := a.deriveRecipeDigest(c)
	if err != nil {
		return false
	}
	db, err := b.deriveRecipeDigest(c)
	if err != nil {
		return false
	}
	return c.EquivalentDigests(da, db)
}

// EquivalentDigests reports whether two digests are the same or are in one
// equivalence class.
func (c *Cache) EquivalentDigests(a, b digest.Digest) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	read := c.readGraphAs(workOther)
	defer read.Unlock()
	classA, ok := c.egraphDigestToClass[a.String()]
	if !ok {
		return false
	}
	classB, ok := c.egraphDigestToClass[b.String()]
	if !ok {
		return false
	}
	return c.eqClassRootLocked(classA) == c.eqClassRootLocked(classB)
}
