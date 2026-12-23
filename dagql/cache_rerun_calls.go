package dagql

import "slices"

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

// rerunEntryLocked returns the entry a row's call may be kept on: the
// lowest-numbered unexpired entry with a value in the class of the row's
// recipe, when the call made an entry of its own, or nil. A call at its first
// run has its recipe in no such class. So it is read before the row is taught,
// which puts the recipe in the class of the row's content. Requires egraphMu.
func (c *Cache) rerunEntryLocked(desc RemoteHolding, kept *keptCall) *sharedResult {
	if kept == nil || desc.Request != desc.Recipe {
		return nil
	}
	root := c.eqClassRootLocked(c.egraphDigestToClass[desc.Recipe.String()])
	if root == 0 {
		return nil
	}
	nowUnix := c.clockNow().Unix()
	for id := range c.outputEqClassResults.Items(root) {
		res := c.resultsByID[id]
		if res != nil && !res.noValueLocked() && !c.resultExpiredAtLocked(res, nowUnix) {
			return res
		}
	}
	return nil
}

// keepRerunCallLocked keeps kept on stored, which rerunEntryLocked returned
// for the row, when the row reports a new run of the call, and returns the
// entry that keeps the call, or 0, and whether a save of the cache writes
// something new. entry is the row's own: if it has a value, its record teaches
// the recipe, and nothing is kept. A row of a run already reported keeps
// nothing, and still returns the entry that keeps the call. Requires egraphMu
// for writing.
func (c *Cache) keepRerunCallLocked(entry, stored *sharedResult, kept *keptCall, newRun bool) (keptOn uint64, saved bool) {
	if stored == nil || !entry.noValueLocked() {
		return 0, false
	}
	call := stored.keptCallsLocked()[kept.id.recipe]
	changed := false
	if call == nil {
		if !newRun {
			return 0, false
		}
		call, changed = c.keepTermCallLocked(stored, kept)
	}
	c.reportedLocked(stored, &call.reported)
	return uint64(stored.id), changed && stored.persistedEnvelope != nil
}
