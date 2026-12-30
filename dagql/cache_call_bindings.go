package dagql

import (
	"cmp"
	"slices"
	"sync"
	"time"

	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/util/hashutil"
)

// Calls that are bound to an entry for a time.
//
// A call that returns an entry the cache already held, as a module function that
// returns a directory does, teaches the entry its key, and every later call with
// the key is answered with the entry for as long as it is there. A call that stands
// for a shorter time than the entry, because of its TTL or because what it was made
// from expires, can't teach it that: the graph keeps no time for a key. Nor can it
// lower the entry's expiry, which is that of every other call that returned it.
//
// Such a call is bound to the entry. It leaves a read record (ReadTerm) that has no
// step, under each of its keys (callKeys), and that expires when the call does. A
// lookup that a key finds no entry by takes the entry of an unexpired binding of the
// key. Once the last has expired, the call runs, whatever else would answer it
// (lookupMatchForRequestLocked). The record is kept, saved and dropped with the entry,
// as the others of it are.
//
// The records are by key and not by the call's term, as those of the graph are: two
// calls whose inputs are found to be equal later have one term, and each still has
// what it returned itself. So a call over equal inputs that was made with other names
// for them runs once, and is bound by its own keys then.

// bindingPlan is the plan of the records that bind a call to an entry: nothing is
// read again before the entry answers the call.
var bindingPlan = sync.OnceValue(func() *ReadPlan {
	plan, err := NewReadPlan(nil, nil)
	if err != nil {
		panic(err) // no step to refuse
	}
	return plan
})

// bindingBase is the base of the records that bind the calls with the key. It is no
// base that a hook gives (ReadPlanCall.BaseSelfDigest), so no call takes one for a plan
// of its function.
func bindingBase(key digest.Digest) digest.Digest {
	return digest.Digest(hashutil.NewHasher().WithString("CallBinding").WithString(key.String()).DigestAndClose())
}

// bindCallLocked has the calls with one of the keys be answered with res until
// expiresAtUnix. An empty key is none. A binding that can't be kept is left out with a
// log: the next call runs. It returns the binding of the first key that has one, or nil.
// Requires egraphMu for writing.
func (c *Cache) bindCallLocked(res *sharedResult, expiresAtUnix int64, keys ...digest.Digest) (bound *ReadTerm) {
	for _, key := range keys {
		if key == "" {
			continue
		}
		term, _, err := c.indexReadRecordLocked(ReadRecord{
			BaseSelfDigest: bindingBase(key),
			Plan:           bindingPlan(),
			ExpiresAtUnix:  expiresAtUnix,
		}, res, time.Now().UnixNano())
		if err != nil {
			slog.Warn("a call is not bound to the entry it returned", "entry", res.id, "err", err)
		}
		bound = cmp.Or(bound, term)
	}
	return bound
}

// bindingReportLocked is the binding of the call with the key request to res, or nil for
// none, as the call reports it: the remote cache keeps it on the entry, as it does the
// record of what a call read, and an engine that gets the entry answers the call with it
// until the same time. Requires egraphMu.
func (c *Cache) bindingReportLocked(binding *ReadTerm, request digest.Digest, res *sharedResult, nowUnix int64) *callReadReport {
	if binding == nil {
		return nil
	}
	return &callReadReport{read: c.captureReadTermLocked(binding, nowUnix), request: request, entry: res.loadResultCall()}
}

// takeBindingLocked has the match return the entry that the calls with the key are
// bound to, if the session may have it: the one that the last of them to be bound
// returned. The match says if they were bound to one and no longer are. It only reads.
// Requires egraphMu.
func (c *Cache) takeBindingLocked(match *lookupMatch, sessionID string, key digest.Digest, nowUnix int64) bool {
	if key == "" || c.reads.plans[bindingPlan().Digest] == nil {
		return false
	}
	terms := c.readTermsLocked(bindingBase(key), bindingPlan().Digest, nil, nil)
	slices.SortFunc(terms, func(a, b *ReadTerm) int { return cmp.Compare(b.id, a.id) })
	pick := lookupPick{c: c, sessionID: sessionID, nowUnix: nowUnix}
	for _, term := range terms {
		if expiredAt(term.expiresAtUnix, nowUnix) {
			match.unbound, match.expired.any = true, true
			continue
		}
		pick.place++
		pick.offerLocked(term.targetID)
	}
	if !match.takeLocked(&pick, CacheHitRouteRecipe) {
		return false
	}
	// A key has one record for an entry (indexReadTermLocked).
	at := slices.IndexFunc(terms, func(term *ReadTerm) bool { return term.targetID == match.hit.id })
	match.binding, match.unbound = terms[at], false
	return true
}
