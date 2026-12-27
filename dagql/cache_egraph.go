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
	if res == nil || res.expiresAtUnix == 0 {
		return false
	}
	return nowUnix >= res.expiresAtUnix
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
	// route records what found hit — the cache-evidence hit provenance
	// (CacheHitRouteRecipe/Digest/Structural).
	route CacheHitRoute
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
	// inOrder says that the first is the one offered first, and not the one
	// with the lowest number.
	inOrder bool

	best *sharedResult
	// passed are the results the session may not have, as far as there was no
	// better one before.
	passed  []*sharedResult
	expired expirySeen
}

// offerLocked offers a result. Requires egraphMu.
func (p *lookupPick) offerLocked(id sharedResultID) {
	res := p.c.servableCandidateLocked(id, p.nowUnix, &p.expired)
	if res == nil {
		return
	}
	if p.best != nil {
		bound, had := res.boundSession != "", p.best.boundSession != ""
		if had && !bound || had == bound && (p.inOrder || p.best.id <= res.id) {
			return
		}
	}
	if !p.c.sessionSatisfiesResourceRequirementsLocked(p.sessionID, res) || !servableLocked(res) {
		p.passed = append(p.passed, res)
		return
	}
	p.best = res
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

// servableLocked reports whether a lookup may return res: not while a part of
// its value that a demand found no source for is still incomplete. A local
// entry always has its parts or the operation that makes them; this one has
// neither until its call runs again. Requires egraphMu.
func servableLocked(res *sharedResult) bool {
	if len(res.unavailableParts) == 0 {
		return true
	}
	complete := completePartKeysLocked(res)
	for key := range res.unavailableParts {
		if !slices.Contains(complete, key) {
			return false
		}
	}
	return true
}

// lookupMatchForDigestsLocked looks a call up by its digests. It returns the
// first that the session may have (lookupPick)
//
//   - of the results posted under its recipe digest, in the order they were;
//   - of the others equal to the recipe digest, by number;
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
	pick := lookupPick{c: c, sessionID: sessionID, nowUnix: nowUnix, inOrder: true}
	equal := false
	for id, posted := range c.graph.Lookup(recipeDigest, nowUnix) {
		if !posted && !equal {
			if pick.best != nil {
				break
			}
			equal, pick.inOrder = true, false
		}
		pick.offerLocked(sharedResultID(id))
	}
	if match.takeLocked(&pick, CacheHitRouteRecipe) {
		match.hitRecipeDigest = !equal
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
	for _, class := range classes {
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
	requestDigest digest.Digest,
	requestSelf digest.Digest,
	requestInputs []digest.Digest,
	requestInputRefs []ResultCallStructuralInputRef,
	readOnly bool,
) (_ AnyResult, hit bool, persistedEdgeExpiresAtUnix int64, needsWrite bool, _ error) {
	if req == nil || req.ResultCall == nil {
		return nil, false, 0, false, nil
	}
	// The evidence's time and the hit's use are wall time; the entry's expiry
	// is judged and counted by the cache's clock.
	now := time.Now()
	nowUnix := c.clockNow().Unix()
	persistedEdgeExpiresAtUnix = candidateSharedResultExpiryUnix(nowUnix, req.TTL)
	var match lookupMatch
	if req.ListItem {
		match = c.lookupMatchForListItemLocked(sessionID, req, nowUnix)
	} else {
		match = c.lookupMatchForCallLocked(sessionID, req.ResultCall, requestDigest, requestSelf, requestInputs, nowUnix)
	}
	c.traceLookupAttempt(ctx, requestDigest.String(), match.selfDigest.String(), match.inputDigests, req.IsPersistable)
	hitRes := match.hit

	// Fill the request's cache-evidence carrier (when armed) with the facts
	// that exist only at this decision point; plain field writes of values
	// already in hand, changing nothing about the lookup itself.
	if ev := req.CacheEvidence; ev != nil {
		ev.LookupAtUnixNano = now.UnixNano()
		if hitRes != nil {
			ev.HitRoute = match.route
			ev.HitRemote = hitRes.imported
			if origin := hitRes.merged; origin != nil {
				ev.HitMergedAtUnixNano = origin.committedAt
				ev.HitMergedRoute, ev.HitMerge, ev.HitMergedFile = origin.route, origin.number, origin.file
				ev.HitFirstUse = hitRes.holdsUnpreparedPayload()
			}
		} else {
			ev.MissSawExpired = match.expired.any
			ev.MissExpiredRemote = match.expired.remote
			// Each result a miss passed by failed the session-resource
			// filter, or has a part no source could supply.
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
	}

	if hitRes == nil {
		c.traceLookupMissNoMatch(ctx, requestDigest.String(), match.primaryLookupPossible, match.missingInputIndex)
		return nil, false, 0, false, nil
	}

	// fast-path: if we got a very simple recipe-digest hit we can skip trying to teach the egraph anything new
	if requestDigest != "" && len(req.ResultCall.ExtraDigests) == 0 && req.TTL == 0 && !req.IsPersistable && match.hitRecipeDigest {
		touchSharedResultLastUsed(hitRes, now.UnixNano())
		retRes := Result[Typed]{
			shared:   hitRes,
			hitCache: true,
		}
		c.traceLookupHit(ctx, requestDigest.String(), hitRes)
		return retRes, true, 0, false, nil
	}
	if readOnly {
		// A repeat hit usually finds its identity already taught: then the
		// write path below would change nothing, and the hit is answered
		// under the read lock too.
		if !c.hitTeachesNothingLocked(hitRes, req, requestSelf, requestInputs, requestInputRefs, persistedEdgeExpiresAtUnix) {
			return nil, false, 0, true, nil
		}
		touchSharedResultLastUsed(hitRes, now.UnixNano())
		retRes := Result[Typed]{
			shared:   hitRes,
			hitCache: true,
		}
		c.traceLookupHit(ctx, requestDigest.String(), hitRes)
		return retRes, true, persistedEdgeExpiresAtUnix, false, nil
	}

	// We have a cache hit. Teach this request identity onto the existing shared
	// result so any raw ID we hand back is itself resolvable by the cache later.
	res := hitRes
	// A TTL-bearing call can alias an existing result on lookup; apply the same
	// conservative expiry merge policy here so TTL remains effective on hits.
	res.expiresAtUnix = mergeSharedResultExpiryUnix(
		res.expiresAtUnix,
		persistedEdgeExpiresAtUnix,
	)
	c.noteSavedEntryLocked(res.id)
	touchSharedResultLastUsed(res, now.UnixNano())
	if err := c.teachResultIdentityLocked(ctx, res, req.ResultCall, requestSelf, requestInputs, requestInputRefs); err != nil {
		return nil, false, 0, false, err
	}
	retRes := Result[Typed]{
		shared:   res,
		hitCache: true,
	}
	c.traceLookupHit(ctx, requestDigest.String(), res)
	return retRes, true, persistedEdgeExpiresAtUnix, false, nil
}

// hitTeachesNothingLocked reports whether the write path of a hit (the expiry
// merge and teachResultIdentityLocked) would leave everything as it is. It only
// reads, so the caller holds egraphMu for reading or writing; the request's
// recipe digest is derived before the lookup, so deriving it here reads the
// memoized value without taking the lock again.
func (c *Cache) hitTeachesNothingLocked(
	res *sharedResult,
	req *CallRequest,
	requestSelf digest.Digest,
	requestInputs []digest.Digest,
	requestInputRefs []ResultCallStructuralInputRef,
	expiresAtUnix int64,
) bool {
	if res == nil || res.id == 0 || req.ResultCall == nil {
		return false
	}
	if mergeSharedResultExpiryUnix(res.expiresAtUnix, expiresAtUnix) != res.expiresAtUnix {
		return false
	}
	// An error here fails the write path too; leave it to report it.
	taught, err := c.frameGraphCall(req.ResultCall, requestSelf, requestInputs, requestInputRefs)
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
	// persistedEdgeExpiresAtUnix is the expiry the hit's persisted edge takes.
	persistedEdgeExpiresAtUnix int64
}

// lookupCacheForRequest looks a call up. missInputs, when not nil, takes the
// inputs of a missed call's term as a remote lookup names them
// (missInputDigestsLocked), in the hold of the graph that found the miss; a
// hit that turns into a miss after it leaves it as it was.
func (c *Cache) lookupCacheForRequest(
	ctx context.Context,
	sessionID string,
	resolver TypeResolver,
	req *CallRequest,
	requestDigest digest.Digest,
	requestSelf digest.Digest,
	requestInputs []digest.Digest,
	requestInputRefs []ResultCallStructuralInputRef,
	missInputs *[][]digest.Digest,
) (AnyResult, bool, error) {
	if sessionID == "" {
		return nil, false, errors.New("lookup cache for request: empty session ID")
	}
	if resolver == nil {
		return nil, false, errors.New("lookup cache for request: type resolver is nil")
	}
	hit, found, err := c.selectAndClaim(ctx, sessionID, req, requestDigest, requestSelf, requestInputs, requestInputRefs, missInputs)
	if err != nil || !found {
		return nil, false, err
	}
	return c.finishHit(ctx, sessionID, resolver, req, hit)
}

// selectAndClaim looks the request up for the session and, on a hit, records
// the session's ownership of the chosen result. A miss returns no hit and no
// error. The hit still has to be loaded and checked, which finishHit does. The
// hit is returned by value, so an ordinary hit allocates nothing for it.
func (c *Cache) selectAndClaim(
	ctx context.Context,
	sessionID string,
	req *CallRequest,
	requestDigest digest.Digest,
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
	retRes, hit, persistedEdgeExpiresAtUnix, needsWrite, err := c.lookupCacheForRequestLocked(ctx, sessionID, req, requestDigest, requestSelf, requestInputs, requestInputRefs, true)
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
	)
	if hit {
		hitShared, trackedCount, requiredGenAtSelection, err = c.claimLookupHitLocked(ctx, sessionID, retRes)
		readHold.Unlock()
	} else {
		// The hit teaches the e-graph: look it up again under the write lock.
		readHold.Unlock()
		c.lookupLockGraph(ctx)
		retRes, hit, persistedEdgeExpiresAtUnix, _, err = c.lookupCacheForRequestLocked(ctx, sessionID, req, requestDigest, requestSelf, requestInputs, requestInputRefs, false)
		if err == nil && hit {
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
		res:                        retRes,
		shared:                     hitShared,
		trackedCount:               trackedCount,
		requiredGen:                requiredGenAtSelection,
		persistedEdgeExpiresAtUnix: persistedEdgeExpiresAtUnix,
	}, true, nil
}

// finishHit loads a claimed hit, rechecks that the session still satisfies
// its requirements and refreshes its persisted edge. It reports a miss, with
// no error, when the hit cannot be served and the call has to run instead.
func (c *Cache) finishHit(
	ctx context.Context,
	sessionID string,
	resolver TypeResolver,
	req *CallRequest,
	hit claimedHit,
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
		if ev != nil {
			ev.Persisted = !hitShared.persistDeclined
		}
		readHold := c.lookupReadLockGraph(ctx)
		unchanged := hitShared.persistDeclined || c.persistedEdgeUpsertUnchangedLocked(hitShared, hit.persistedEdgeExpiresAtUnix)
		readHold.Unlock()
		if !unchanged {
			c.lookupLockGraph(ctx)
			if !hitShared.persistDeclined {
				c.upsertPersistedEdgeLocked(ctx, hitShared, hit.persistedEdgeExpiresAtUnix, false)
			}
			c.egraphMu.Unlock()
		}
	}

	if c.traceEnabled() {
		c.traceSessionResultTracked(ctx, sessionID, loadedHit, true, hit.trackedCount)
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
	return c.teachResultIdentityLocked(ctx, shared, frame, term.self, term.inputs, term.inputRefs)
}

// frameTerm is a call frame's recipe digest, and its term: its self digest and the
// digests of its inputs.
type frameTerm struct {
	recipe, self digest.Digest
	inputs       []digest.Digest
	inputRefs    []ResultCallStructuralInputRef
}

// frameTermOf derives frame's term. Resolving the frame's inputs may take egraphMu,
// so a caller that takes it for writing derives the term before.
func (c *Cache) frameTermOf(frame *ResultCall) (term frameTerm, err error) {
	if term.recipe, err = frame.deriveRecipeDigest(c); err != nil {
		return term, fmt.Errorf("derive request digest: %w", err)
	}
	if term.self, term.inputRefs, err = frame.selfDigestAndInputRefs(c); err != nil {
		return term, fmt.Errorf("derive request term digests: %w", err)
	}
	term.inputs = make([]digest.Digest, 0, len(term.inputRefs))
	for _, ref := range term.inputRefs {
		dig, err := ref.inputDigest(c)
		if err != nil {
			return term, fmt.Errorf("derive request term input digest: %w", err)
		}
		term.inputs = append(term.inputs, dig)
	}
	return term, nil
}

func (c *Cache) TeachContentDigest(ctx context.Context, res AnyResult, contentDigest digest.Digest, additionalLabels ...string) error {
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
	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		baseFrame := shared.loadResultCall()
		if baseFrame == nil {
			return fmt.Errorf("teach content digest: result %d has no call frame", shared.id)
		}
		oldContentDigest := baseFrame.ContentDigest()
		frame := frameWithContentDigest(baseFrame, contentDigest, additionalLabels)
		c.countFork(frame)

		term, err := c.frameTermOf(frame)
		if err != nil {
			return fmt.Errorf("teach content digest: %w", err)
		}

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
		c.traceTeachContentDigest(ctx, shared, oldContentDigest.String(), contentDigest.String(), term.recipe.String(), term.self.String(), term.inputs, frame)
		if err := c.teachResultIdentityLocked(ctx, shared, frame, term.self, term.inputs, term.inputRefs); err != nil {
			c.egraphMu.Unlock()
			return err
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
// contentDigest, with each additional label for it: a content digest it
// replaces still names the result, so it stays on the frame as
// replaced-content and travels with the result to other engines.
func frameWithContentDigest(baseFrame *ResultCall, contentDigest digest.Digest, additionalLabels []string) *ResultCall {
	frame := baseFrame.fork()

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
	if replacedDigest != "" {
		kept := call.ExtraDigest{Digest: replacedDigest, Label: call.ExtraDigestLabelReplacedContent}
		if !slices.Contains(frame.ExtraDigests, kept) {
			frame.ExtraDigests = append(frame.ExtraDigests, kept)
		}
	}

	for _, label := range additionalLabels {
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
	match := c.lookupMatchForCallLocked(sessionID, frame, term.recipe, term.self, term.inputs, c.clockNow().Unix())
	if match.hit != nil {
		return match.hit.id, nil
	}
	return 0, fmt.Errorf("resolve result ID for call: no attached result for %s", term.recipe)
}

// frameGraphCall is the call of a frame as the e-graph is told it, with the
// term it was derived to have.
func (c *Cache) frameGraphCall(frame *ResultCall, self digest.Digest, inputs []digest.Digest, inputRefs []ResultCallStructuralInputRef) (*egraph.Call, error) {
	provenance, err := c.inputProvenanceForRefs(inputRefs)
	if err != nil {
		return nil, err
	}
	recipe, err := frame.deriveRecipeDigest(c)
	if err != nil {
		return nil, err
	}
	return graphCall(recipe, frame.ExtraDigests, self, inputs, provenance), nil
}

// teachResultIdentityLocked tells the e-graph of a call that returned res. The
// frame's recipe digest is derived before egraphMu is taken, for deriving one
// resolves its inputs under it. Requires egraphMu for writing.
func (c *Cache) teachResultIdentityLocked(
	ctx context.Context,
	res *sharedResult,
	requestFrame *ResultCall,
	requestSelf digest.Digest,
	requestInputs []digest.Digest,
	requestInputRefs []ResultCallStructuralInputRef,
) error {
	if res == nil || res.id == 0 || requestFrame == nil {
		return nil
	}
	taught, err := c.frameGraphCall(requestFrame, requestSelf, requestInputs, requestInputRefs)
	if err != nil {
		return err
	}
	c.traceTeachResultIdentity(ctx, res, requestFrame, taught)
	c.teachGraphLocked(res, taught)
	return nil
}

// indexWaitResultInEgraphLocked registers res, the result of a call that ran,
// and tells the e-graph what gave it: the request, and the result's own call. A
// result without a request frame is indexed as its own call alone (DeclineReuse):
// no request finds it. Requires egraphMu for writing.
func (c *Cache) indexWaitResultInEgraphLocked(
	ctx context.Context,
	requestFrame *ResultCall,
	responseFrame *ResultCall,
	requestSelf digest.Digest,
	requestInputs []digest.Digest,
	requestInputRefs []ResultCallStructuralInputRef,
	resultTermSelf digest.Digest,
	resultTermInputs []digest.Digest,
	resultTermInputRefs []ResultCallStructuralInputRef,
	hasResultTerm bool,
	res *sharedResult,
) error {
	c.initEgraphLocked()

	// A result that carries an ID but is no longer registered was collected
	// after its last owner released it: its OnRelease already ran, so its
	// payload may reference released resources. Refuse to resurrect it rather
	// than re-publish a dead payload into the cache.
	if res.id != 0 {
		if _, found := c.resultsByID[res.id]; !found {
			return fmt.Errorf("index result %d: result was already collected", res.id)
		}
	}

	var calls []*egraph.Call
	addCall := func(of string, frame *ResultCall, self digest.Digest, inputs []digest.Digest, inputRefs []ResultCallStructuralInputRef) error {
		// The frames' recipe digests are derived before egraphMu is taken:
		// deriving one resolves its inputs under egraphMu.
		if _, derived, err := frame.derivedRecipeDigest(); !derived {
			return fmt.Errorf("index %s: frame %s indexed before its recipe digest was derived", of, frame.Field)
		} else if err != nil {
			return fmt.Errorf("index %s: %w", of, err)
		}
		call, err := c.frameGraphCall(frame, self, inputs, inputRefs)
		if err != nil {
			return fmt.Errorf("index %s: %w", of, err)
		}
		calls = append(calls, call)
		return nil
	}
	if requestFrame != nil {
		if err := addCall("request", requestFrame, requestSelf, requestInputs, requestInputRefs); err != nil {
			return err
		}
	}
	if !hasResultTerm {
		resultTermSelf, resultTermInputs, resultTermInputRefs = "", nil, nil
	}
	if responseFrame != nil {
		if err := addCall("response", responseFrame, resultTermSelf, resultTermInputs, resultTermInputRefs); err != nil {
			return err
		}
	}
	if len(calls) == 0 {
		return nil
	}

	if res.id == 0 {
		res.id = c.takeResultIDs(1)
	}
	c.putResultLocked(res)
	// An entry with a frame keeps it: a call that returned it teaches it
	// identity, not a frame.
	if requestFrame != nil && res.loadResultCall() == nil {
		c.storeResultCallLocked(res, requestFrame.cloneDetached())
		c.traceResultCallFrameUpdated(ctx, res, "index_wait_result_request_frame", nil, res.loadResultCall())
	}
	c.traceResultCreated(ctx, res)
	for _, call := range calls {
		c.teachGraphLocked(res, call)
	}
	return nil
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
