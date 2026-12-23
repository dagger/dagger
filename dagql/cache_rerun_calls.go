package dagql

import (
	"cmp"
	"slices"
)

// A folded call is one that ran and made an entry of its own, with the content
// of an entry the Cloud stores. No engine uploads a record of the call's own
// entry, so a bundle teaches a fresh engine nothing that answers the call, and
// the engine runs it again. A local cache keeps the call's recipe and term in
// the class after the entry goes, and hits.
//
// Most such calls are never made again, so the Cloud doesn't keep one at its
// first run. It keeps the call when it runs again: its recipe is then in the
// class of a stored entry before the row is taught. The call is kept on that
// entry, as a call that returned it is.

// newRerunCall returns the call to keep of a row whose call made an entry of
// its own, or nil for one that is never kept. Such a row carries no encoded
// call: its request is the call's recipe, and its term is the call's, which is
// what the Cloud keeps of a call it decodes.
//
// A row names none of the extra digests of the call's request, so the kept
// call has none. The call is still found by its recipe, and the stored entry
// has its content digest. A digest of another kind is lost: a Git workspace's
// read of a file also names its result by a manifest digest
// (call.ExtraDigestLabelManifest), and when a commit changes that and not the
// content, later commits with the new manifest don't find the read by it, and
// run it on a fresh engine.
//
// Only a call whose result follows from its inputs is kept. That leaves out a
// module function's call, whose record of what it read a span reports only when
// it returned another call's entry, so the call would be taught without it.
//
// A call with an expiry is left out: a local cache keeps the stored entry's own
// expiry when a folded call has one, while keeping the call on the stored entry
// would cut the entry's to the call's (keepCallLocked), and a kept call that
// didn't would be answered past its expiry.
func newRerunCall(desc RemoteHolding) (*keptCall, error) {
	if !desc.Executed || !desc.FollowsFromInputs || desc.ContentDigest == "" || desc.ExpiresAtUnix != 0 ||
		desc.Term == nil || desc.Term.Self == "" {
		return nil, nil
	}
	return newIdentifiedCall(callIdentity{field: desc.Field, recipe: desc.Request, self: desc.Term.Self, inputs: slices.Clone(desc.Term.Inputs)})
}

// rerunEntryLocked returns, for a row whose call made an entry of its own,
// the entry of the class of its recipe that keeps the call, or may: the one
// that keeps it already, or else one with a value, the lowest-numbered of
// either, unexpired. It returns nil when the call is never kept, when the
// row's entry has a value, whose record teaches the recipe, and when the class
// has no such entry, as at a call's first run. So it is read before the row is
// taught, which puts the recipe in the class of the row's content. It also
// reports whether looking changed what a save writes (rowCallLocked). Requires
// egraphMu for writing.
func (c *Cache) rerunEntryLocked(entry *sharedResult, desc RemoteHolding) (on *sharedResult, saved bool) {
	if desc.Request != desc.Recipe || !desc.FollowsFromInputs || desc.ContentDigest == "" || !entry.noValueLocked() {
		return nil, false
	}
	root := c.eqClassRootLocked(c.egraphDigestToClass[desc.Recipe.String()])
	if root == 0 {
		return nil, false
	}
	nowUnix := c.clockNow().Unix()
	var stored, keeper *sharedResult
	// All, and not Items, which sorts a large class before its first member.
	for id := range c.outputEqClassResults.All(root) {
		res := c.resultsByID[id]
		if res == nil || res.noValueLocked() || c.resultExpiredAtLocked(res, nowUnix) {
			continue
		}
		if stored == nil || res.id < stored.id {
			stored = res
		}
		call, changed := c.rowCallLocked(res, desc)
		saved = saved || changed && res.persistedEnvelope != nil
		if call != nil && (keeper == nil || res.id < keeper.id) {
			keeper = res
		}
	}
	return cmp.Or(keeper, stored), saved
}

// keepRerunCallLocked keeps kept on stored, which rerunEntryLocked returned
// for the row, when the row reports a new run of the call, and returns the
// entry that keeps the call, or 0, and whether a save of the cache writes
// something new. Any other row of the call, as of a later hit on its own
// entry, keeps nothing, and is told the entry that keeps it all the same: the
// caller goes on counting that entry as the call's. Requires egraphMu for
// writing.
func (c *Cache) keepRerunCallLocked(stored *sharedResult, desc RemoteHolding, kept *keptCall, newRun bool) (keptOn uint64, saved bool) {
	if stored == nil {
		return 0, false
	}
	call, changed := c.rowCallLocked(stored, desc)
	if call == nil {
		if kept == nil || !newRun {
			return 0, false
		}
		call, changed = c.keepTermCallLocked(stored, kept)
	}
	c.reportedLocked(stored, &call.reported)
	return uint64(stored.id), changed && stored.persistedEnvelope != nil
}
