package dagql

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"time"

	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/engine/slog"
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
// step, by the call's self digest and the classes of its inputs, as its term is in
// the graph, and that expires when the call does. A lookup that finds nothing by
// the call's key or its term takes the entry of an unexpired binding. The record is
// kept, saved and dropped with the entry, as the others of it are.

// bindingPlan is the plan of the records that bind a call to an entry: nothing is
// read again before the entry answers the call.
var bindingPlan = sync.OnceValue(func() *ReadPlan {
	plan, err := NewReadPlan(nil, nil)
	if err != nil {
		panic(err) // no step to refuse
	}
	return plan
})

// bindCallLocked has the calls with the self digest and inputs equal to these be
// answered with res until expiresAtUnix. A binding that can't be kept is left out
// with a log: the next call runs. Requires egraphMu for writing.
func (c *Cache) bindCallLocked(ctx context.Context, self digest.Digest, inputs []digest.Digest, res *sharedResult, expiresAtUnix int64) {
	names := make([]string, len(inputs))
	for i, input := range inputs {
		names[i] = input.String()
	}
	pin := c.pinDigestsLocked(ctx, names)
	defer c.unpinLocked(pin)
	if _, _, err := c.indexReadRecordLocked(ReadRecord{
		BaseSelfDigest:   self,
		Plan:             bindingPlan(),
		NonRevInputEqIDs: c.graph.Pinned(pin, nil),
		ExpiresAtUnix:    expiresAtUnix,
	}, res, time.Now().UnixNano()); err != nil {
		slog.Warn("a call is not bound to the entry it returned", "entry", res.id, "err", err)
	}
}

// takeBindingLocked has the match return the entry that its call is bound to, if
// the session may have it: the one that the last of the calls bound returned. An
// expired binding is noted in the match. It only reads. Requires egraphMu.
func (c *Cache) takeBindingLocked(match *lookupMatch, sessionID string, nowUnix int64) {
	if len(c.reads.terms) == 0 {
		return
	}
	classes := make([]eqClassID, len(match.inputDigests))
	for i, input := range match.inputDigests {
		classes[i] = c.graph.Find(input)
	}
	terms := c.readTermsLocked(match.selfDigest, bindingPlan().Digest, classes, nil)
	slices.SortFunc(terms, func(a, b *ReadTerm) int { return cmp.Compare(b.id, a.id) })
	pick := lookupPick{c: c, sessionID: sessionID, nowUnix: nowUnix}
	for _, term := range terms {
		if expiredAt(term.expiresAtUnix, nowUnix) {
			match.expired.any = true
			continue
		}
		pick.place++
		pick.offerLocked(term.targetID)
	}
	if !match.takeLocked(&pick, CacheHitRouteStructural) {
		return
	}
	for _, term := range terms {
		if term.targetID == match.hit.id && !expiredAt(term.expiresAtUnix, nowUnix) {
			match.binding = term
		}
	}
}
