package dagql

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/dagql/egraph"
	"github.com/dagger/dagger/util/hashutil"
	"github.com/opencontainers/go-digest"
)

// egraphInputProvenanceKind is whether a term's input slot was result-backed
// or digest-only when the term was observed: one byte a slot, as a term's
// provenance is held for each of its inputs. Persistence and debug output
// name it as String does.
type egraphInputProvenanceKind uint8

const (
	egraphInputProvenanceKindResult egraphInputProvenanceKind = iota + 1
	egraphInputProvenanceKindDigest
)

// String is the kind's name as persistence stores it: "result" or
// "digest".
func (k egraphInputProvenanceKind) String() string {
	switch k {
	case egraphInputProvenanceKindResult:
		return "result"
	case egraphInputProvenanceKindDigest:
		return "digest"
	default:
		return fmt.Sprintf("provenance(%d)", uint8(k))
	}
}

// parseEgraphInputProvenanceKind is the kind String names name, and
// whether it names one.
func parseEgraphInputProvenanceKind(name string) (egraphInputProvenanceKind, bool) {
	switch name {
	case "result":
		return egraphInputProvenanceKindResult, true
	case "digest":
		return egraphInputProvenanceKindDigest, true
	default:
		return 0, false
	}
}

func touchSharedResultLastUsed(res *sharedResult, nowUnixNano int64) {
	if res == nil {
		return
	}
	res.payloadMu.Lock()
	if nowUnixNano > res.lastUsedAtUnixNano {
		res.lastUsedAtUnixNano = nowUnixNano
	}
	// The last use is the results row's, not the saved record's.
	res.payloadMu.unlockUncounted()
}

// calcEgraphTermDigest is the digest of a term: a self digest over the classes of
// its inputs, which are equal for calls that are.
func calcEgraphTermDigest(selfDigest digest.Digest, inputEqIDs []eqClassID) string {
	h := hashutil.NewHasher().WithString(selfDigest.String())
	for _, in := range inputEqIDs {
		h = h.WithDelim().
			WithUint64(uint64(in))
	}
	return h.DigestAndClose()
}

func compareSharedResultID(a, b sharedResultID) int {
	return cmp.Compare(a, b)
}

func (c *Cache) inputProvenanceForRefs(inputRefs []ResultCallStructuralInputRef) ([]egraphInputProvenanceKind, error) {
	inputProvenance := make([]egraphInputProvenanceKind, 0, len(inputRefs))
	for _, ref := range inputRefs {
		if err := ref.Validate(); err != nil {
			return nil, err
		}
		switch {
		case ref.Result != nil:
			inputProvenance = append(inputProvenance, egraphInputProvenanceKindResult)
		case ref.Digest != "":
			inputProvenance = append(inputProvenance, egraphInputProvenanceKindDigest)
		default:
			return nil, fmt.Errorf("structural input ref has neither ID nor digest")
		}
	}
	return inputProvenance, nil
}

func (c *Cache) resultExpiredAtLocked(res *sharedResult, nowUnix int64) bool {
	return res != nil && expiredAt(res.expiresAtUnix, nowUnix)
}

// expiredAt reports whether what stands until the Unix time expiresAtUnix (0: for
// good) has expired.
func expiredAt(expiresAtUnix, nowUnix int64) bool {
	return expiresAtUnix != 0 && nowUnix >= expiresAtUnix
}

// lookupMatch is what a lookup found for a call.
type lookupMatch struct {
	selfDigest            digest.Digest
	inputDigests          []digest.Digest
	primaryLookupPossible bool
	missingInputIndex     int
	// hit is the result it returns, or nil, and passed are those that it found
	// before, and that the session may not have.
	hit    *sharedResult
	passed []*sharedResult
	// hitRecipeDigest says that hit is posted under the request's recipe digest,
	// and isn't only equal to it, which the request has yet to be taught for.
	hitRecipeDigest bool
	// hitOwnKey is set when the call's key over own names found the match
	// (lookupMatchByOwnKeyLocked).
	hitOwnKey bool
	// route records what found hit — the cache-evidence hit provenance
	// (CacheHitRouteRecipe/Digest/Structural).
	route CacheHitRoute
	// binding is the record that binds the call to hit, if one found it
	// (bindCallLocked), and unbound says that each that binds the call has expired.
	binding *ReadTerm
	unbound bool
	// expired records what expiry dropped during the lookup (cache-evidence
	// miss facts).
	expired expirySeen
}

// lookupPick is the choice of the result that a session is given, of those that a
// lookup finds in one way: the first it may have, or one bound to the session
// (BindToSession) when there is one: that value is the session's own outcome,
// which an entry another session made doesn't stand for. A bound result the
// session may use is bound to that session, since only it holds the handle.
type lookupPick struct {
	c         *Cache
	sessionID string
	nowUnix   int64
	// place is the place in the order of what is offered next. Of the results
	// in one place, the one with the lowest number is the first.
	place int

	best *sharedResult
	// bestPlace is the place that best was offered in.
	bestPlace int
	// passed are the results the session may not have, as far as there was no
	// better one before.
	passed  []*sharedResult
	expired expirySeen
}

// offerLocked offers a result, in the place of the last one or in a later one.
// Requires egraphMu.
func (p *lookupPick) offerLocked(id sharedResultID) {
	res := p.c.servableCandidateLocked(id, p.nowUnix, &p.expired)
	if res == nil {
		return
	}
	if p.best != nil {
		bound, had := res.boundSession != "", p.best.boundSession != ""
		if had && !bound || had == bound && (p.place != p.bestPlace || p.best.id <= res.id) {
			return
		}
	}
	if !p.c.sessionSatisfiesResourceRequirementsLocked(p.sessionID, res) || !p.c.servableLocked(res) {
		p.passed = append(p.passed, res)
		return
	}
	p.best, p.bestPlace = res, p.place
}

// takeLocked has the match return what a pick chose, and reports whether it chose
// any.
func (m *lookupMatch) takeLocked(p *lookupPick, route CacheHitRoute) bool {
	m.expired.any = m.expired.any || p.expired.any
	m.expired.remote = m.expired.remote || p.expired.remote
	if p.best == nil {
		m.passed = append(m.passed, p.passed...)
		return false
	}
	m.hit, m.route = p.best, route
	return true
}

// expirySeen records that expiry dropped at least one otherwise-matching
// result during candidate accumulation, and whether one of them was a value a
// Cloud merge installed. Cache-evidence miss facts only: candidate gathering
// is unchanged.
type expirySeen struct {
	any    bool
	remote bool
}

// foundByDigestsLocked returns the results with a value to serve that digests
// find, each once, by number: those posted under one and those equal to one.
// Requires egraphMu.
func (c *Cache) foundByDigestsLocked(nowUnix int64, digests ...digest.Digest) (found []*sharedResult) {
	for _, dig := range digests {
		for id := range c.graph.Lookup(dig, nowUnix) {
			if res := c.servableCandidateLocked(sharedResultID(id), nowUnix, nil); res != nil {
				found = append(found, res)
			}
		}
	}
	slices.SortFunc(found, compareSharedResults)
	return slices.Compact(found)
}

// servableCandidateLocked returns the result lookup may serve for resID, or
// nil. An expired one is noted in expired, if it isn't nil.
func (c *Cache) servableCandidateLocked(resID sharedResultID, nowUnix int64, expired *expirySeen) *sharedResult {
	if c.testServableVisited != nil {
		c.testServableVisited(resID)
	}
	res := c.resultsByID[resID]
	if res == nil {
		return nil
	}
	if res.attachmentState() == resultAttachmentFailed {
		return nil
	}
	if c.resultExpiredAtLocked(res, nowUnix) {
		if expired != nil {
			expired.any = true
			expired.remote = expired.remote || res.imported
		}
		return nil
	}
	return res
}

func (c *Cache) sessionSatisfiesResourceRequirementsLocked(sessionID string, res *sharedResult) bool {
	if res == nil {
		return true
	}
	return c.sessionHoldsAll(sessionID, res.requiredSessionResources)
}

// sessionStillSatisfiesResourceRequirements re-runs the lookup filter after
// a serve path left the selection critical section. The stored required set
// can grow after selection: an attached dep may carry requirements while
// the result's attachment is in flight, and an explicit retention edge
// (AddExplicitDependency) may land a requirement-carrying dep after the
// result settled. Every change to the stored set bumps the result's
// requirement generation inside the same egraphMu write critical section,
// so a serve whose selection-time capture still matches the current
// generation is serving the exact set the selection check validated and
// skips the locked re-check; on a mismatch the full locked subset check
// decides.
func (c *Cache) sessionStillSatisfiesResourceRequirements(ctx context.Context, sessionID string, res *sharedResult, requiredGenAtSelection uint64) bool {
	if res == nil {
		return true
	}
	if res.requiredSessionResourcesGen.Load() == requiredGenAtSelection {
		return true
	}
	read := c.lookupReadLockGraph(ctx)
	defer read.Unlock()
	return c.sessionSatisfiesResourceRequirementsLocked(sessionID, res)
}

// selectValueCandidateLocked returns the result an ID that names value is
// loaded as for the session: the entry made with that V, or else one that holds
// it, or else one its class holds equal to it. It returns nil for no value, and
// where this cache has none it may serve, as of an entry that was pruned, or a
// value another engine named.
func (c *Cache) selectValueCandidateLocked(sessionID string, value digest.Digest, nowUnix int64) *sharedResult {
	if value == "" {
		return nil
	}
	equal := lookupPick{c: c, sessionID: sessionID, nowUnix: nowUnix}
	held, made := equal, equal
	for id := range c.entriesOfClassLocked(c.graph.Find(value)) {
		res := c.resultsByID[id]
		// A record refused at its first use stays in its class while anything
		// holds it, and has no value to give.
		if res == nil || res.refusedPayloadLocked() {
			continue
		}
		equal.offerLocked(id)
		if res.storedValue() == value {
			held.offerLocked(id)
		}
		if res.ownName() == value {
			made.offerLocked(id)
		}
	}
	return cmp.Or(made.best, held.best, equal.best)
}

// holdValue has the session hold the result a lookup of value by it would find
// (selectValueCandidateLocked), and returns its number, or none where there is
// no such result.
//
// With a resolver, it loads the result's value first, for a call that gets it by
// handle, which can't miss. A merged record refused at that first use
// (errMergedPayloadRefused) is taken back, as a lookup takes it back, and the
// next result is tried.
func (c *Cache) holdValue(ctx context.Context, sessionID string, resolver TypeResolver, value digest.Digest) (sharedResultID, error) {
	for {
		res, err := c.acquireValueCandidate(ctx, sessionID, value)
		if err != nil || res == nil {
			return 0, err
		}
		if resolver == nil {
			return res.id, nil
		}
		_, err = c.ensurePersistedHitValueLoaded(ctx, resolver, Result[Typed]{shared: res, hitCache: true})
		switch {
		case err == nil:
			return res.id, nil
		case errors.Is(err, errMergedPayloadRefused):
			c.takeBackRefused(ctx, res, err)
		case errors.Is(err, errAttachRefusedByProducerRelease):
			// As a lookup does (lookupCacheForRequest).
			return 0, nil
		default:
			return 0, err
		}
	}
}

// acquireValueCandidate has the session hold the result selectValueCandidateLocked
// picks for value, and returns it, or nil.
func (c *Cache) acquireValueCandidate(ctx context.Context, sessionID string, value digest.Digest) (*sharedResult, error) {
	c.lookupLockGraph(ctx)
	defer c.egraphMu.Unlock()
	res := c.selectValueCandidateLocked(sessionID, value, c.clockNow().Unix())
	if res == nil {
		return nil, nil
	}
	if _, _, err := c.acquireSessionResultLocked(ctx, sessionID, res); err != nil {
		return nil, err
	}
	return res, nil
}

// takesByValue reports how this cache takes a call, for the session, whose
// recipe ID names values (call.ExtraDigestLabelValue). It takes it by them
// where it holds every one, in one class, so that any stands for the others.
// Where it holds none, they name nothing here, and it takes the call by its
// recipe. It holds a value where a lookup by it would find a result
// (selectValueCandidateLocked). Anything else is an error: the uses of the call
// are of different values, which this cache can't give each.
func (c *Cache) takesByValue(sessionID string, values []digest.Digest) (bool, error) {
	if len(values) == 0 {
		return false, nil
	}
	read := c.readGraphAs(workLookup)
	defer read.Unlock()
	nowUnix := c.clockNow().Unix()
	held := 0
	classes := make(map[eqClassID]struct{}, 1)
	for _, value := range values {
		if c.selectValueCandidateLocked(sessionID, value, nowUnix) == nil {
			continue
		}
		held++
		classes[c.graph.Find(value)] = struct{}{}
	}
	switch {
	case held == 0:
		return false, nil
	case held == len(values) && len(classes) == 1:
		return true, nil
	}
	return false, fmt.Errorf("the ID holds %d values of this call, and can't say which each of its uses takes", len(values))
}

// servableLocked reports whether a lookup may return res: not while it awaits
// the files of a run (awaitingFiles), nor while a part of it is lost. Requires
// egraphMu.
func (c *Cache) servableLocked(res *sharedResult) bool {
	_, awaiting := c.awaitingFiles[res.id]
	return !awaiting && !lostPartLocked(res)
}

// lostPartLocked reports whether a part of res that a demand found no source for
// is still incomplete. A local entry always has its parts or the operation that
// makes them; this one has neither until its call runs again. Requires egraphMu.
func lostPartLocked(res *sharedResult) bool {
	if len(res.unavailableParts) == 0 {
		return false
	}
	complete := completePartKeysLocked(res)
	for key := range res.unavailableParts {
		if !slices.Contains(complete, key) {
			return true
		}
	}
	return false
}

// lookupMatchForDigestsLocked looks a call up by its digests. It returns the
// first that the session may have (lookupPick)
//
//   - of the results posted under its recipe digest, in the order they were;
//   - of the others equal to the recipe digest, by number;
//   - of those that the calls with the recipe digest are bound to for a time
//     (bindCallLocked), the last of them to be bound first;
//   - of those that its extra digests find, by number.
//
// Requires egraphMu.
func (c *Cache) lookupMatchForDigestsLocked(sessionID string, recipeDigest digest.Digest, extraDigests []call.ExtraDigest, nowUnix int64) lookupMatch {
	match := lookupMatch{
		primaryLookupPossible: true,
		missingInputIndex:     -1,
	}
	if recipeDigest == "" {
		return match
	}

	// What is equal is read only if nothing posted will do: a class can have
	// thousands of entries, and a digest has few posted under it.
	pick := lookupPick{c: c, sessionID: sessionID, nowUnix: nowUnix}
	equal := false
	for id, posted := range c.graph.Lookup(recipeDigest, nowUnix) {
		if !posted && !equal {
			if pick.best != nil {
				break
			}
			equal = true
		}
		if posted {
			pick.place++
		}
		pick.offerLocked(sharedResultID(id))
	}
	if match.takeLocked(&pick, CacheHitRouteRecipe) {
		match.hitRecipeDigest = !equal
		return match
	}
	if c.takeBindingLocked(&match, sessionID, recipeDigest, nowUnix) {
		return match
	}
	pick = lookupPick{c: c, sessionID: sessionID, nowUnix: nowUnix}
	for _, extra := range extraDigests {
		for id := range c.graph.Lookup(extra.Digest, nowUnix) {
			pick.offerLocked(sharedResultID(id))
		}
	}
	match.takeLocked(&pick, CacheHitRouteDigest)
	return match
}

// lookupMatchByOwnKeyLocked is the match of a call by its key over the names
// its inputs were made with (callKeys), where it has one and it finds a result
// the session may be served. It comes before every other match. It only reads
// the e-graph.
func (c *Cache) lookupMatchByOwnKeyLocked(sessionID string, ownKey digest.Digest, nowUnix int64) (lookupMatch, bool) {
	match := c.lookupMatchForDigestsLocked(sessionID, ownKey, nil, nowUnix)
	match.hitOwnKey = match.hit != nil
	return match, match.hitOwnKey
}

// lookupMatchForCallLocked looks a call up by its digests, and then by its term:
// it returns the first that the session may have, by number, of the results equal
// to what calls with equal inputs gave. It only reads the e-graph: the caller
// holds egraphMu for reading or writing.
func (c *Cache) lookupMatchForCallLocked(
	sessionID string,
	frame *ResultCall,
	recipeDigest digest.Digest,
	selfDigest digest.Digest,
	inputDigests []digest.Digest,
	nowUnix int64,
) lookupMatch {
	if frame == nil {
		return lookupMatch{primaryLookupPossible: true, missingInputIndex: -1}
	}
	match := c.lookupMatchForDigestsLocked(sessionID, recipeDigest, frame.ExtraDigests, nowUnix)
	if match.hit != nil {
		return match
	}

	match.selfDigest = selfDigest
	match.inputDigests = inputDigests
	pick := lookupPick{c: c, sessionID: sessionID, nowUnix: nowUnix}
	classes, missing := c.graph.Term(selfDigest, inputDigests, nowUnix)
	lost := c.lostClassesLocked(match.passed)
	for i, class := range classes {
		if slices.Contains(lost, class) {
			continue
		}
		// The class that the call gave first answers first: a call that returned a
		// result is answered with it again, and not with an older one that the call
		// was taught equal to since.
		pick.place = i
		for id := range c.entriesOfClassLocked(class) {
			pick.offerLocked(id)
		}
	}
	if match.takeLocked(&pick, CacheHitRouteStructural) || len(match.passed) > 0 {
		// The lookup missed for what it passed by, and not for an input.
		return match
	}
	match.missingInputIndex = missing
	match.primaryLookupPossible = missing < 0
	return match
}

// lookupMatchForRequestLocked looks a call up by its key over own names, and then as
// lookupMatchForCallLocked does.
//
// Where the call was bound to an entry for a time that is over, only its keys find it
// another. Its other digests and its term can find the same entry, or one as old, which
// was good for longer than what the call was made from or than the call's TTL: the call
// runs.
func (c *Cache) lookupMatchForRequestLocked(
	sessionID string,
	frame *ResultCall,
	requestKey digest.Digest,
	ownKey digest.Digest,
	requestSelf digest.Digest,
	requestInputs []digest.Digest,
	nowUnix int64,
) lookupMatch {
	own, byOwnKey := c.lookupMatchByOwnKeyLocked(sessionID, ownKey, nowUnix)
	if byOwnKey {
		return own
	}
	match := c.lookupMatchForCallLocked(sessionID, frame, requestKey, requestSelf, requestInputs, nowUnix)
	if (own.unbound || match.unbound) && match.route != CacheHitRouteRecipe {
		match.hit, match.route = nil, ""
		match.expired.any = true
	}
	return match
}

// lostClassesLocked are the classes of the results that a lookup passed by for a
// part that no source supplies (lostPartLocked). An entry that holds such a
// result's value has no file of the part either, or it would have been a source,
// so a call over equal inputs isn't answered with one: the call runs, and the
// run that it makes is whole. Requires egraphMu.
func (c *Cache) lostClassesLocked(passed []*sharedResult) (lost []eqClassID) {
	for _, res := range passed {
		if lostPartLocked(res) {
			lost = append(lost, c.classOfEntryLocked(res.id))
		}
	}
	return lost
}

// freshInputsLocked returns the indices of the input classes that are the
// input of no term: no term can match while one of them is, so they are the
// inputs new to the cache. nil when there are none. Requires egraphMu.
func (c *Cache) freshInputsLocked(inputEqIDs []eqClassID) []int {
	var fresh []int
	for i, id := range inputEqIDs {
		taken := false
		for range c.graph.InputOf(id) {
			taken = true
			break
		}
		if !taken {
			fresh = append(fresh, i)
		}
	}
	return fresh
}

// lookupCacheForRequestLocked checks if the given call ID has an equivalent result in the cache.
// It first attempts direct digest lookup using the request recipe/extra digests. If that misses,
// it falls back to the canonical term lookup using (self, input eq-classes).
//
// With readOnly set the caller holds only the egraphMu read lock. A miss and a
// plain recipe-digest hit change nothing in the e-graph and are answered as
// usual; any other hit would teach the e-graph the request's identity, so it
// changes nothing and reports needsWrite, and the caller retries the lookup
// under the write lock. Without readOnly the caller holds the write lock.
func (c *Cache) lookupCacheForRequestLocked(
	ctx context.Context,
	sessionID string,
	req *CallRequest,
	requestKey digest.Digest,
	ownKey digest.Digest,
	requestSelf digest.Digest,
	requestInputs []digest.Digest,
	requestInputRefs []ResultCallStructuralInputRef,
	readOnly bool,
) (_ AnyResult, hit bool, expiry hitExpiry, needsWrite bool, _ error) {
	if req == nil || req.ResultCall == nil {
		return nil, false, hitExpiry{}, false, nil
	}
	// The evidence's time and the hit's use are wall time; the entry's expiry
	// is judged and counted by the cache's clock.
	now := time.Now()
	nowUnix := c.clockNow().Unix()
	expiry.callAtUnix = candidateSharedResultExpiryUnix(nowUnix, req.TTL)
	match := c.lookupMatchForRequestLocked(sessionID, req.ResultCall, requestKey, ownKey, requestSelf, requestInputs, nowUnix)
	c.traceLookupAttempt(ctx, requestKey.String(), match.selfDigest.String(), match.inputDigests, req.IsPersistable)
	hitRes := match.hit
	c.noteLookupLocked(req.CacheEvidence, sessionID, &match, hitRes, now)
	if hitRes == nil {
		c.traceLookupMissNoMatch(ctx, requestKey.String(), match.primaryLookupPossible, match.missingInputIndex)
		return nil, false, hitExpiry{}, false, nil
	}
	if match.binding != nil {
		// The call is bound to the entry for a time, and so is this one: it takes the
		// entry as it is.
		match.binding.slot.touch(now.UnixNano())
		touchSharedResultLastUsed(hitRes, now.UnixNano())
		c.traceLookupHit(ctx, requestKey.String(), hitRes)
		expiry = hitExpiry{callAtUnix: match.binding.expiresAtUnix, bound: true}
		if req.CacheEvidence != nil {
			expiry.report = c.bindingReportLocked(match.binding, requestKey, hitRes, nowUnix)
		}
		return Result[Typed]{shared: hitRes, hitCache: true}, true, expiry, false, nil
	}

	// A digest finds an entry only if a call with that key was answered with it,
	// so a hit found by the key over own names teaches that one and not K. Any
	// other hit posts that key too (unposted), and the next identical request
	// finds the same entry by it.
	taughtKey, unposted := requestKey, ownKey
	if match.hitOwnKey {
		taughtKey, unposted = ownKey, ""
	}

	// fast-path: if we got a very simple recipe-digest hit we can skip trying to teach the egraph anything new
	if requestKey != "" && len(req.ResultCall.ExtraDigests) == 0 && req.TTL == 0 && !req.IsPersistable && match.hitRecipeDigest && unposted == "" {
		touchSharedResultLastUsed(hitRes, now.UnixNano())
		retRes := Result[Typed]{
			shared:   hitRes,
			hitCache: true,
		}
		c.traceLookupHit(ctx, requestKey.String(), hitRes)
		return retRes, true, hitExpiry{}, false, nil
	}
	// A call with a TTL can be answered with the entry of another call, which stands
	// for longer. The first answer is good for the TTL from now.
	//
	// The call is bound to such an entry, as one that returned it is (bindCallLocked):
	// the entry's expiry is every other call's too. The caller of one that nothing is
	// kept of has the same time, and learns that the call's key doesn't name the entry.
	expiry.bound = mergeSharedResultExpiryUnix(hitRes.expiresAtUnix, expiry.callAtUnix) != hitRes.expiresAtUnix
	// A hit that only a digest that only finds results reaches answers the
	// call and says nothing of what the call would have made, so it teaches
	// no identity of it, and binds it to nothing.
	foundOnly := match.route == CacheHitRouteDigest && c.foundOnlyLocked(hitRes, req.ResultCall, requestKey, nowUnix)
	if ev := req.CacheEvidence; ev != nil {
		ev.HitFoundOnly = foundOnly
	}
	// Nor does a tainted session's hit (cache_mixed_run.go), or a hit on an
	// entry still attaching: until it has attached, it can turn out to be over a
	// mixed run, and what is taught of it stays.
	unsettled := c.sessionTainted(sessionID) || hitRes.attachmentState() != resultAttachmentClean
	keeps := !unsettled && !foundOnly
	binds, teaches := keeps && expiry.bound, keeps && !expiry.bound
	// A repeat hit usually finds its identity already taught: then there is nothing to
	// write, and the hit is answered under the read lock too.
	if teaches && unposted == "" && c.hitTeachesNothingLocked(hitRes, req, taughtKey, requestSelf, requestInputs, requestInputRefs) {
		teaches = false
	}
	switch {
	case readOnly && (binds || teaches):
		return nil, false, hitExpiry{}, true, nil
	case binds:
		binding := c.bindCallLocked(hitRes, expiry.callAtUnix, taughtKey, unposted)
		if req.CacheEvidence != nil {
			expiry.report = c.bindingReportLocked(binding, requestKey, hitRes, nowUnix)
		}
	case teaches:
		// Teach this request identity onto the existing shared result so any raw ID we
		// hand back is itself resolvable by the cache later.
		if err := c.teachResultIdentityLocked(ctx, hitRes, req.ResultCall, taughtKey, requestSelf, requestInputs, requestInputRefs); err != nil {
			return nil, false, hitExpiry{}, false, err
		}
		c.postKeyLocked(ctx, hitRes, unposted)
	}
	touchSharedResultLastUsed(hitRes, now.UnixNano())
	c.traceLookupHit(ctx, requestKey.String(), hitRes)
	return Result[Typed]{shared: hitRes, hitCache: true}, true, expiry, false, nil
}

// noteLookupLocked fills the request's cache-evidence carrier, when it has one, with
// the facts that exist only where a lookup is decided: what found hit, or why nothing
// did. It changes nothing about the lookup itself. Requires egraphMu.
func (c *Cache) noteLookupLocked(ev *CacheDecision, sessionID string, match *lookupMatch, hit *sharedResult, now time.Time) {
	if ev == nil {
		return
	}
	ev.LookupAtUnixNano = now.UnixNano()
	if hit != nil {
		ev.HitRoute = match.route
		ev.HitRemote = hit.imported
		if origin := hit.merged; origin != nil {
			ev.HitMergedAtUnixNano = origin.committedAt
			ev.HitMergedRoute, ev.HitMerge, ev.HitMergedFile = origin.route, origin.number, origin.file
			ev.HitFirstUse = hit.holdsUnpreparedPayload()
		}
		return
	}
	ev.MissSawExpired = match.expired.any
	ev.MissExpiredRemote = match.expired.remote
	// Each result a miss passed by failed the session-resource filter, or isn't
	// servable for want of a part.
	for _, res := range match.passed {
		if !c.sessionSatisfiesResourceRequirementsLocked(sessionID, res) {
			ev.MissIncompatibleCandidates = true
			ev.MissIncompatibleRemote = ev.MissIncompatibleRemote || res.imported
		} else {
			ev.MissUnavailableParts = true
		}
	}
	if !match.primaryLookupPossible {
		ev.MissUnknownInputIndex = match.missingInputIndex
	} else if len(match.passed) == 0 {
		classes, _ := c.termInputClassesLocked(match.inputDigests)
		ev.MissFreshInputs = c.freshInputsLocked(classes)
	}
}

// foundOnlyLocked reports whether, of the digests of frame's call of key
// requestKey, only ones that only find a result (findsOnly) reach res: neither
// its key nor a digest that names a value does. It only reads. Requires
// egraphMu.
func (c *Cache) foundOnlyLocked(res *sharedResult, frame *ResultCall, requestKey digest.Digest, nowUnix int64) bool {
	finds := func(extra call.ExtraDigest) bool { return findsOnly(frame.ExtraDigests, extra.Digest) }
	if !slices.ContainsFunc(frame.ExtraDigests, finds) || c.digestFindsLocked(requestKey, res.id, nowUnix) {
		return false
	}
	return !slices.ContainsFunc(frame.ExtraDigests, func(extra call.ExtraDigest) bool {
		return !finds(extra) && c.digestFindsLocked(extra.Digest, res.id, nowUnix)
	})
}

// hitTeachesNothingLocked reports whether teachResultIdentityLocked would leave
// everything as it is for a hit. It only reads, so the caller holds egraphMu for
// reading or writing.
func (c *Cache) hitTeachesNothingLocked(
	res *sharedResult,
	req *CallRequest,
	requestKey digest.Digest,
	requestSelf digest.Digest,
	requestInputs []digest.Digest,
	requestInputRefs []ResultCallStructuralInputRef,
) bool {
	if res == nil || res.id == 0 || req.ResultCall == nil {
		return false
	}
	// An error here fails the write path too; leave it to report it.
	taught, err := c.frameGraphCall(req.ResultCall, requestKey, requestSelf, requestInputs, requestInputRefs, callCanDifferLocked(req.ResultCall, res, nil))
	return err == nil && c.graph.Knows(egraph.EntryID(res.id), taught, c.clockNow().Unix())
}

// claimLookupHitLocked records the session's ownership of a selected hit and
// captures its requirement generation. The caller holds egraphMu for reading
// or writing, in the same critical section that selected the hit.
func (c *Cache) claimLookupHitLocked(ctx context.Context, sessionID string, retRes AnyResult) (*sharedResult, int, uint64, error) {
	hitShared := retRes.cacheSharedResult()
	if hitShared == nil || hitShared.id == 0 {
		return nil, 0, 0, fmt.Errorf("lookup cache for request: hit missing shared result ID")
	}
	trackedCount, err := c.acquireAttachmentClaimLocked(ctx, sessionID, hitShared)
	if err != nil {
		return nil, 0, 0, err
	}
	// Capture the requirement generation inside the same critical section
	// that ran the selection-time subset check. Captured after the unlock, a
	// concurrent growth's bump could already be reflected in the captured
	// value, the serve-time comparison would see equality, and the stale
	// serve would go through.
	return hitShared, trackedCount, hitShared.requiredSessionResourcesGen.Load(), nil
}

// hitExpiry is when a call that a lookup answered stops being answered with the
// entry.
type hitExpiry struct {
	// callAtUnix is when the call does, whatever the entry's own expiry is: when the
	// binding that found the entry expires, or a TTL from now for a call that has
	// one (0: never).
	callAtUnix int64
	// bound is whether a binding found the entry (bindCallLocked), and report that
	// binding, for the call's evidence.
	bound  bool
	report *callReadReport
}

// claimedHit is a cache hit chosen for one session whose ownership of the hit
// is recorded. finishHit completes it into a served result.
type claimedHit struct {
	res    AnyResult
	shared *sharedResult
	// trackedCount is the session's tracked-result count after the claim.
	trackedCount int
	// requiredGen is the hit's requirement generation, captured in the same
	// critical section that selected it.
	requiredGen uint64
	// expiry is what the lookup said of the call, and expiresAtUnix when the call
	// or the entry expires, whichever is first, as of the lookup (0: never).
	expiry        hitExpiry
	expiresAtUnix int64
}

// lookupCacheForRequest looks a call up. missInputs, when not nil, takes the
// inputs of a missed call's term as a remote lookup names them
// (missInputDigestsLocked), in the hold of the graph that found the miss; a
// hit that turns into a miss after it leaves it as it was. cr, when not nil, takes
// what the call that a hit answers learns of it.
func (c *Cache) lookupCacheForRequest(
	ctx context.Context,
	sessionID string,
	resolver TypeResolver,
	req *CallRequest,
	requestKey digest.Digest,
	ownKey digest.Digest,
	requestSelf digest.Digest,
	requestInputs []digest.Digest,
	requestInputRefs []ResultCallStructuralInputRef,
	missInputs *[][]digest.Digest,
	cr *callReads,
) (AnyResult, bool, error) {
	if sessionID == "" {
		return nil, false, errors.New("lookup cache for request: empty session ID")
	}
	if resolver == nil {
		return nil, false, errors.New("lookup cache for request: type resolver is nil")
	}
	hit, found, err := c.selectAndClaim(ctx, sessionID, req, requestKey, ownKey, requestSelf, requestInputs, requestInputRefs, missInputs)
	if err != nil || !found {
		return nil, false, err
	}
	return c.finishHit(ctx, sessionID, resolver, req, hit, cr)
}

// selectAndClaim looks the request up for the session and, on a hit, records
// the session's ownership of the chosen result. A miss returns no hit and no
// error. The hit still has to be loaded and checked, which finishHit does. The
// hit is returned by value, so an ordinary hit allocates nothing for it.
func (c *Cache) selectAndClaim(
	ctx context.Context,
	sessionID string,
	req *CallRequest,
	requestKey digest.Digest,
	ownKey digest.Digest,
	requestSelf digest.Digest,
	requestInputs []digest.Digest,
	requestInputRefs []ResultCallStructuralInputRef,
	missInputs *[][]digest.Digest,
) (claimedHit, bool, error) {
	if sessionID == "" {
		return claimedHit{}, false, errors.New("lookup cache for request: empty session ID")
	}
	if req == nil || req.ResultCall == nil {
		return claimedHit{}, false, nil
	}

	// Most lookups are a miss or a plain recipe-digest hit. Neither changes
	// the e-graph, and the hit's session claim changes only state with its
	// own synchronization, so they run under the read lock and concurrent
	// lookups do not queue behind each other.
	readHold := c.lookupReadLockGraph(ctx)
	retRes, hit, expiry, needsWrite, err := c.lookupCacheForRequestLocked(ctx, sessionID, req, requestKey, ownKey, requestSelf, requestInputs, requestInputRefs, true)
	if err != nil || (!hit && !needsWrite) {
		// A lookup that failed asks no miss, so its names go unread.
		c.nameMissLocked(req, requestInputs, missInputs)
		readHold.Unlock()
		return claimedHit{}, false, err
	}
	var (
		hitShared              *sharedResult
		trackedCount           int
		requiredGenAtSelection uint64
		expiresAtUnix          int64
	)
	if hit {
		expiresAtUnix = mergeSharedResultExpiryUnix(expiry.callAtUnix, retRes.cacheSharedResult().expiresAtUnix)
		hitShared, trackedCount, requiredGenAtSelection, err = c.claimLookupHitLocked(ctx, sessionID, retRes)
		readHold.Unlock()
	} else {
		// The hit teaches the e-graph: look it up again under the write lock.
		readHold.Unlock()
		c.lookupLockGraph(ctx)
		retRes, hit, expiry, _, err = c.lookupCacheForRequestLocked(ctx, sessionID, req, requestKey, ownKey, requestSelf, requestInputs, requestInputRefs, false)
		if err == nil && hit {
			expiresAtUnix = mergeSharedResultExpiryUnix(expiry.callAtUnix, retRes.cacheSharedResult().expiresAtUnix)
			hitShared, trackedCount, requiredGenAtSelection, err = c.claimLookupHitLocked(ctx, sessionID, retRes)
		}
		if err == nil && !hit {
			c.nameMissLocked(req, requestInputs, missInputs)
			c.egraphMu.Unlock()
			return claimedHit{}, false, nil
		}
		c.egraphMu.Unlock()
	}
	if err != nil {
		return claimedHit{}, false, err
	}
	return claimedHit{
		res:           retRes,
		shared:        hitShared,
		trackedCount:  trackedCount,
		requiredGen:   requiredGenAtSelection,
		expiry:        expiry,
		expiresAtUnix: expiresAtUnix,
	}, true, nil
}

// finishHit loads a claimed hit, rechecks that the session still satisfies
// its requirements and refreshes its persisted edge. It reports a miss, with
// no error, when the hit cannot be served and the call has to run instead. cr, when
// not nil, takes what the call learns of the hit.
func (c *Cache) finishHit(
	ctx context.Context,
	sessionID string,
	resolver TypeResolver,
	req *CallRequest,
	hit claimedHit,
	cr *callReads,
) (AnyResult, bool, error) {
	hitShared := hit.shared

	// From here on the hit's own work gathers what it waits for and what
	// its load decodes, for its span (CacheDecision.HitLoad).
	ev := req.CacheEvidence
	if ev != nil {
		ev.hitLoad = &hitLoad{}
		ctx = withHitLoad(ctx, ev.hitLoad)
	}
	loadedHit, err := c.ensurePersistedHitValueLoaded(ctx, resolver, hit.res)
	if ev != nil && err == nil {
		ev.HitLoadedAtUnixNano = time.Now().UnixNano()
	}
	if err != nil {
		if errors.Is(err, errAttachRefusedByProducerRelease) {
			// The hit's attachment failed only because the producing
			// session was released before its attachment-time claim ran.
			// This reader is innocent and a fresh execution would succeed,
			// so fall through to the singleflight instead of surfacing the
			// producer's release as this caller's failure. The recorded
			// session edge stays until session release, exactly as the
			// requirement re-validation's miss conversion below keeps it.
			if ev != nil {
				ev.MissProducerReleased = true
			}
			return nil, false, nil
		}
		if errors.Is(err, errMergedPayloadRefused) {
			// The hit's record, merged from the Cloud, failed its check at
			// its first use, or one it depends on did: they are taken back
			// (takeBackRefused), and the call runs instead, as it would
			// have had the record never arrived.
			c.takeBackRefused(ctx, hitShared, err)
			return nil, false, nil
		}
		return nil, false, err
	}
	if c.testBeforeServeRequirementRecheck != nil {
		c.testBeforeServeRequirementRecheck(hitShared)
	}
	if !c.sessionStillSatisfiesResourceRequirements(ctx, sessionID, hitShared, hit.requiredGen) {
		// The required set grew after this hit was selected (an attached or
		// late explicit dep carried requirements), so serving would hand
		// the session a result it no longer satisfies. Fall through to the
		// singleflight instead. The recorded session edge stays until
		// session release; over-retaining one result is cheaper than a
		// dedicated decrement-and-collect path here.
		if ev != nil {
			ev.MissRequirementsGrew = true
		}
		return nil, false, nil
	}
	if req.IsPersistable {
		// Only persistable hits pay this second graph-lock acquisition, and
		// only for writing when the upsert would change the edge. Keep the
		// expiry captured at hit selection even if the barrier wait took long
		// enough to cross a wall-clock second. A value its call declined to
		// persist stays unpersisted.
		readHold := c.lookupReadLockGraph(ctx)
		retain := mayRetainLocked(hitShared)
		unchanged := !retain || c.persistedEdgeUpsertUnchangedLocked(hitShared, hit.expiry.callAtUnix)
		readHold.Unlock()
		if ev != nil {
			ev.Persisted = retain
		}
		if !unchanged {
			c.lookupLockGraph(ctx)
			if mayRetainLocked(hitShared) {
				c.upsertPersistedEdgeLocked(ctx, hitShared, hit.expiry.callAtUnix, false)
			}
			c.egraphMu.Unlock()
		}
	}

	if c.traceEnabled() {
		c.traceSessionResultTracked(ctx, sessionID, loadedHit, true, hit.trackedCount)
	}
	if cr != nil {
		cr.bound, cr.expiresAtUnix = hit.expiry.bound, hit.expiresAtUnix
	}
	if ev != nil && hit.expiry.report != nil && !ev.ReuseRecorded {
		c.noteReadReport(ev, hit.expiry.report)
		ev.ReuseRecorded = ev.CallReads != ""
	}
	return loadedHit, true, nil
}

func (c *Cache) TeachCallEquivalentToResult(ctx context.Context, sessionID string, frame *ResultCall, res AnyResult) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if sessionID != "" && c.sessionLifecycle(sessionID).lifecycle.Load()&cacheSessionReleasedBit != 0 {
		return fmt.Errorf("%w: %q", ErrCacheSessionReleased, sessionID)
	}
	if frame == nil {
		return fmt.Errorf("teach call equivalence: nil call")
	}
	if res == nil {
		return fmt.Errorf("teach call equivalence: nil result")
	}

	shared := res.cacheSharedResult()
	if shared == nil || shared.id == 0 {
		if sessionID == "" {
			return fmt.Errorf("teach call equivalence: empty session ID for detached result")
		}
		attached, err := c.AttachResult(ctx, sessionID, CurrentDagqlServer(ctx), res)
		if err != nil {
			return fmt.Errorf("teach call equivalence: attach result: %w", err)
		}
		res = attached
		shared = res.cacheSharedResult()
	}
	if shared == nil || shared.id == 0 {
		return fmt.Errorf("teach call equivalence: target result missing shared result ID")
	}

	term, err := c.frameTermOf(frame)
	if err != nil {
		return fmt.Errorf("teach call equivalence: %w", err)
	}

	c.lockGraphFor(ctx, workTeach)
	defer c.egraphMu.Unlock()
	// Digest derivation above is outside egraphMu, so release can collect
	// the result in that gap. Numeric result IDs are engine-lifetime unique,
	// so registration under the ID means it is still this exact result.
	if _, found := c.resultsByID[shared.id]; !found {
		return fmt.Errorf("teach call equivalence: result %d was already collected", shared.id)
	}
	// What a resolver found by computing over a mixed run answers no one
	// else's call (cache_mixed_run.go).
	resolver, _ := ctx.Value(borrowedResultsKey{}).(*borrowedResults)
	if resolver.sawMixed() || c.sessionTainted(sessionID) || c.computedOverMixedLocked(term.inputRefs, nil, nil) {
		return nil
	}
	if err := c.teachResultIdentityLocked(ctx, shared, frame, term.key, term.self, term.inputs, term.inputRefs); err != nil {
		return err
	}
	c.postKeyLocked(ctx, shared, term.ownKey)
	return nil
}

// frameTerm is a call frame's keys (callKeys), and its term: its self digest and
// the digests of its inputs.
type frameTerm struct {
	key, ownKey digest.Digest
	self        digest.Digest
	inputs      []digest.Digest
	inputRefs   []ResultCallStructuralInputRef
}

// frameTermOf derives frame's term. Resolving the frame's inputs may take egraphMu,
// so a caller that takes it for writing derives the term before.
func (c *Cache) frameTermOf(frame *ResultCall) (term frameTerm, err error) {
	if term.key, term.ownKey, err = c.callKeys(frame); err != nil {
		return term, fmt.Errorf("derive request key: %w", err)
	}
	if term.self, term.inputRefs, err = frame.selfDigestAndInputRefs(c); err != nil {
		return term, fmt.Errorf("derive request term digests: %w", err)
	}
	term.inputs = make([]digest.Digest, 0, len(term.inputRefs))
	for _, ref := range term.inputRefs {
		dig, err := ref.inputValue(c)
		if err != nil {
			return term, fmt.Errorf("derive request term input digest: %w", err)
		}
		term.inputs = append(term.inputs, dig)
	}
	return term, nil
}

func (c *Cache) TeachContentDigest(ctx context.Context, res AnyResult, contentDigest digest.Digest, additionalLabels ...string) error {
	return c.teachContentDigest(ctx, res, contentDigest, contentDigestMarks{labels: additionalLabels})
}

// contentDigestMarks are what a frame records of a content digest that it gets.
type contentDigestMarks struct {
	// name is the content name of the result (ResultCall.contentName), or nil
	// where the digest counts no run.
	name *ResultCallContentPreferred
	// alone says that the digest is made of what the result holds alone
	// (ResultCall.ContentAlone).
	alone bool
	// labels are further labels of the digest.
	labels []string
}

// teachContentDigest is TeachContentDigest for a digest with marks.
func (c *Cache) teachContentDigest(ctx context.Context, res AnyResult, contentDigest digest.Digest, marks contentDigestMarks) error {
	if res == nil {
		return fmt.Errorf("teach content digest: nil result")
	}
	if contentDigest == "" {
		return fmt.Errorf("teach content digest: empty digest")
	}
	shared := res.cacheSharedResult()
	if shared == nil || shared.id == 0 {
		return fmt.Errorf("teach content digest: result %T is not an attached result in this cache", res)
	}
	// Nothing a tainted session says of an entry is taught (cache_mixed_run.go).
	if sessionID, err := partSession(ctx); err == nil && c.sessionTainted(sessionID) {
		return nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		baseFrame := shared.loadResultCall()
		if baseFrame == nil {
			return fmt.Errorf("teach content digest: result %d has no call frame", shared.id)
		}
		oldContentDigest := baseFrame.ContentDigest()
		frame := frameWithContentDigest(baseFrame, contentDigest, marks)
		c.countFork(frame)

		term, err := c.frameTermOf(frame)
		if err != nil {
			return fmt.Errorf("teach content digest: %w", err)
		}
		// The entry's own call may have another K by now than the one it was
		// answered under, which is another entry's to answer.
		key := cmp.Or(term.ownKey, term.key)

		c.lockGraphFor(ctx, workTeach)
		// Numeric result IDs are engine-lifetime unique, so a registered ID
		// still names the caller's result across retries.
		if _, found := c.resultsByID[shared.id]; !found {
			c.egraphMu.Unlock()
			return fmt.Errorf("teach content digest: result %d was already collected", shared.id)
		}
		if shared.loadResultCall() != baseFrame {
			c.egraphMu.Unlock()
			continue
		}
		c.traceTeachContentDigest(ctx, shared, oldContentDigest.String(), contentDigest.String(), key.String(), term.self.String(), term.inputs, frame)
		// The content of an entry over a mixed run names no other entry
		// (cache_mixed_run.go): it keeps the digest in its frame alone.
		if !mixedBeyond(shared, nil) {
			if err := c.teachResultIdentityLocked(ctx, shared, frame, key, term.self, term.inputs, term.inputRefs); err != nil {
				c.egraphMu.Unlock()
				return err
			}
		}
		c.storeResultCallLocked(shared, frame)
		c.traceResultCallFrameUpdated(ctx, shared, "teach_content_digest", baseFrame, frame)
		c.egraphMu.Unlock()
		return nil
	}
}

// countFork gives a fork of a frame the memory it takes for itself, when the
// cache counts its frames: the fork points at the nodes the base frame has,
// whoever holds it, and counts its spine and the digests it added.
func (c *Cache) countFork(frame *ResultCall) {
	if c.countsFrames {
		frame.ownBytes.Store(frame.forkBytes())
	}
}

// frameWithContentDigest returns a fork of baseFrame whose content digest is
// contentDigest, with its marks: a content digest it replaces still names the
// result, so it stays on the frame as replaced-content and travels with the result
// to other engines.
func frameWithContentDigest(baseFrame *ResultCall, contentDigest digest.Digest, marks contentDigestMarks) *ResultCall {
	frame := baseFrame.fork()
	frame.ContentAlone = marks.alone || frame.ContentAlone && frame.ContentDigest() == contentDigest

	replaced := false
	var replacedDigest digest.Digest
	for i, extra := range frame.ExtraDigests {
		if extra.Label != call.ExtraDigestLabelContent {
			continue
		}
		if extra.Digest != contentDigest {
			replacedDigest = extra.Digest
		}
		frame.ExtraDigests[i].Digest = contentDigest
		replaced = true
		break
	}
	if !replaced {
		frame.ExtraDigests = append(frame.ExtraDigests, call.ExtraDigest{
			Label:  call.ExtraDigestLabelContent,
			Digest: contentDigest,
		})
	}
	frame.ContentPreferred = cmp.Or(marks.name, frame.contentName())
	if replacedDigest != "" {
		kept := call.ExtraDigest{Digest: replacedDigest, Label: call.ExtraDigestLabelReplacedContent}
		if !slices.Contains(frame.ExtraDigests, kept) {
			frame.ExtraDigests = append(frame.ExtraDigests, kept)
		}
	}

	for _, label := range marks.labels {
		extra := call.ExtraDigest{Digest: contentDigest, Label: label}
		if !slices.Contains(frame.ExtraDigests, extra) {
			frame.ExtraDigests = append(frame.ExtraDigests, extra)
		}
	}
	return frame
}

// resultIDForCall finds the attached result for frame that sessionID would be
// served for it, as a lookup of the call by the session would choose it: a
// call whose key doesn't name its session can have a result for each
// session, built on resources only that session has bound, and what is made
// from a result requires what it requires. The lookup only reads the
// e-graph, so it holds egraphMu for reading, as a cache-hit lookup does.
func (c *Cache) resultIDForCall(ctx context.Context, sessionID string, frame *ResultCall) (sharedResultID, error) {
	if frame == nil {
		return 0, fmt.Errorf("resolve result ID for call: nil call")
	}

	term, err := c.frameTermOf(frame)
	if err != nil {
		return 0, fmt.Errorf("resolve result ID for call: %w", err)
	}

	read := c.readGraph(ctx, workLookup)
	defer read.Unlock()
	nowUnix := c.clockNow().Unix()
	match := c.lookupMatchForRequestLocked(sessionID, frame, term.key, term.ownKey, term.self, term.inputs, nowUnix)
	if match.hit != nil {
		return match.hit.id, nil
	}
	return 0, fmt.Errorf("resolve result ID for call: no attached result for %s", term.key)
}

// frameGraphCall is the call of a frame as the e-graph is told it, with the
// key and the term it was derived to have, and whether it differs (graphCall).
func (c *Cache) frameGraphCall(frame *ResultCall, key, self digest.Digest, inputs []digest.Digest, inputRefs []ResultCallStructuralInputRef, differs bool) (*egraph.Call, error) {
	provenance, err := c.inputProvenanceForRefs(inputRefs)
	if err != nil {
		return nil, err
	}
	return graphCall(key, frame.ExtraDigests, self, inputs, provenance, differs), nil
}

// teachResultIdentityLocked tells the e-graph of a call that returned res, and
// that didn't make its value. Requires egraphMu for writing.
func (c *Cache) teachResultIdentityLocked(
	ctx context.Context,
	res *sharedResult,
	requestFrame *ResultCall,
	requestKey digest.Digest,
	requestSelf digest.Digest,
	requestInputs []digest.Digest,
	requestInputRefs []ResultCallStructuralInputRef,
) error {
	if res == nil || res.id == 0 || requestFrame == nil {
		return nil
	}
	taught, err := c.frameGraphCall(requestFrame, requestKey, requestSelf, requestInputs, requestInputRefs, callCanDifferLocked(requestFrame, res, nil))
	if err != nil {
		return err
	}
	c.traceTeachResultIdentity(ctx, res, requestFrame, taught)
	c.teachGraphLocked(ctx, res, taught)
	return nil
}

// indexWaitResultInEgraphLocked registers res, the result of a call that ran,
// and tells the e-graph what gave it: the request, and the result's own call. A
// result without a request frame is indexed as its own call alone (DeclineReuse):
// no request finds it. entryKey is the K of the frame that res holds, or takes
// here for a call answered with nothing, and newValue says that res has the value
// that the call made, and didn't have one the cache held. Of a new value the calls
// say here that they find res, and no more (callAlone): what they say of other
// entries is returned, to be taught once the value has attached and is known to
// come of no mixed run (cache_mixed_run.go). Requires egraphMu for writing.
func (c *Cache) indexWaitResultInEgraphLocked(
	ctx context.Context,
	requestFrame *ResultCall,
	responseFrame *ResultCall,
	requestKey digest.Digest,
	requestSelf digest.Digest,
	requestInputs []digest.Digest,
	requestInputRefs []ResultCallStructuralInputRef,
	resultTermSelf digest.Digest,
	resultTermInputs []digest.Digest,
	resultTermInputRefs []ResultCallStructuralInputRef,
	hasResultTerm bool,
	res *sharedResult,
	entryKey digest.Digest,
	newValue bool,
) (withheld []*egraph.Call, _ error) {
	c.initEgraphLocked()

	// A result that carries an ID but is no longer registered was collected
	// after its last owner released it: its OnRelease already ran, so its
	// payload may reference released resources. Refuse to resurrect it rather
	// than re-publish a dead payload into the cache.
	if res.id != 0 {
		if _, found := c.resultsByID[res.id]; !found {
			return nil, fmt.Errorf("index result %d: result was already collected", res.id)
		}
	}

	// own is the frame of the call that made what res holds.
	own := responseFrame
	if own == nil {
		own = requestFrame
	}
	if own == nil {
		return nil, nil
	}
	var calls []*egraph.Call
	if requestFrame != nil {
		call, err := c.frameGraphCall(requestFrame, requestKey, requestSelf, requestInputs, requestInputRefs, callCanDifferLocked(requestFrame, res, own))
		if err != nil {
			return nil, fmt.Errorf("index request: %w", err)
		}
		calls = append(calls, call)
	}
	if !hasResultTerm {
		resultTermSelf, resultTermInputs, resultTermInputRefs = "", nil, nil
	}
	if responseFrame != nil {
		differs := responseFrame.canDiffer()
		if requestFrame != nil && requestSelf == resultTermSelf && slices.Equal(requestInputs, resultTermInputs) {
			// One term for both: it is shared only if neither can differ.
			differs = calls[0].Differs
		}
		call, err := c.frameGraphCall(responseFrame, "", resultTermSelf, resultTermInputs, resultTermInputRefs, differs)
		if err != nil {
			return nil, fmt.Errorf("index response: %w", err)
		}
		calls = append(calls, call)
	}

	if res.id == 0 {
		res.id = c.takeResultIDs(1)
	}
	newRun := newValue && own.canDiffer()
	if newRun {
		// A new value of a call that can differ is a run's own: its V names the
		// run, which the entry's number is part of.
		res.setValue(c.runValue(res))
	}
	if newValue {
		value, err := indexedValue(res, own)
		if err != nil {
			return nil, fmt.Errorf("index response: %w", err)
		}
		// Every call is of the value, and the last made it: the response's,
		// where it isn't the request's.
		for _, call := range calls {
			call.Value = value
		}
		made := calls[len(calls)-1]
		made.Own = true
		if responseFrame != nil {
			made.Key = entryKey
		}
	} else if responseFrame != nil && !responseFrame.canDiffer() {
		// The call of a step that follows from its inputs is found by its V,
		// which is its K.
		value, err := indexedValue(res, responseFrame)
		if err != nil {
			return nil, fmt.Errorf("index response: %w", err)
		}
		calls[len(calls)-1].Key = value
	}
	c.putResultLocked(res)
	// An entry with a frame keeps it: a call that returned it teaches it
	// identity, not a frame.
	if requestFrame != nil && res.loadResultCall() == nil {
		c.storeResultCallLocked(res, requestFrame.cloneDetached())
		c.traceResultCallFrameUpdated(ctx, res, "index_wait_result_request_frame", nil, res.loadResultCall())
	}
	c.traceResultCreated(ctx, res)
	if newValue && !newRun {
		// Only a run of a call that can differ is taken or given
		// (cache_run_adoption.go). A fresh entry was not yet visible before
		// this lock section, and an in-place replacement already bumped
		// open.changes in replaceResultValueInPlaceLocked.
		res.runState = entryRunNone
		c.forgetLackingLocked(res)
	}
	for _, call := range calls {
		if newValue {
			if taught := callAlone(call, calls[len(calls)-1]); taught != nil {
				withheld = append(withheld, call)
				call = taught
			}
		}
		c.teachGraphLocked(ctx, res, call)
	}
	return withheld, nil
}

// callAlone is what call says of the entry it gave alone, whose value the call
// made is of: that it finds that entry. It is nil where call says no more. A
// content digest finds other entries of equal content too, and a call that
// returned another call's value is answered with any entry of that value.
func callAlone(call, made *egraph.Call) *egraph.Call {
	other := call != made && call.Key != made.Key
	if !other && len(call.Equal) == 0 && len(call.Finds) == 0 {
		return nil
	}
	alone := *call
	alone.Equal, alone.Finds = nil, nil
	if other {
		// Posted under its key alone, as a call that can differ is, with no
		// term.
		alone.Differs, alone.Self, alone.Inputs = true, "", nil
	}
	return &alone
}

// indexedValue is the V of res, which holds frame. The frame's recipe digest is
// derived before egraphMu is taken, for deriving one resolves its inputs under it.
func indexedValue(res *sharedResult, frame *ResultCall) (digest.Digest, error) {
	if value := res.storedValue(); value != "" {
		return value, nil
	}
	recipe, derived, err := frame.derivedRecipeDigest()
	if !derived {
		return "", fmt.Errorf("frame %s indexed before its recipe digest was derived", frame.Field)
	}
	return recipe, err
}

func (c *Cache) removeResultFromEgraphLocked(ctx context.Context, res *sharedResult) {
	if res == nil {
		return
	}
	c.unindexRecipesLocked(res)
	// The calls this result answered are not answered by it any more.
	c.removeReadTermsOfResultLocked(res.id)
	c.detachResultFromEgraphLocked(ctx, res, func() { c.leaveGraphLocked(res) })
	c.maybeResetEgraphLocked()
}

// detachResultFromEgraphLocked unregisters res, and takes it out of the e-graph
// with leave. Requires egraphMu for writing.
func (c *Cache) detachResultFromEgraphLocked(ctx context.Context, res *sharedResult, leave func()) {
	c.noteSavedEntryLocked(res.id)
	leave()
	oldFrame := res.loadResultCall()
	depCount := len(res.deps)
	if c.resultsByID[res.id] == res {
		c.releaseFrameLocked(oldFrame)
	}
	res.dropResultCall()
	c.deleteResultLocked(res)
	c.traceResultRemoved(ctx, res, oldFrame, depCount)
}
