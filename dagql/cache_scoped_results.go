package dagql

import (
	"context"
	"crypto/rand"
	"slices"
	"strings"

	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/slog"
)

// Results that a call's key does not find.
//
// The key of a call finds its result for every call that has the key, in every
// session. That is right only if the key names all that the run read. A run that
// read its world (runFacts.observe) has a result for that world alone, so
// publication says nothing of the key to the result (initCompletedResult). The
// session keeps the result under the key for the scope that the run was made in
// (scopedAnswer), so a call that is made again in that scope is answered with it,
// and one of another session or world runs.
//
// The result itself is an entry like any other, that its caller has and builds on.
// It is stored under a recipe of its own (scopedResultFrame), since the recipe of
// its call can make another result the next time. What it is, by its content
// digest, it still says.

// scopedAnswer is the result that a call's key has in one world of a session,
// with what the calls it answers are told of it.
type scopedAnswer struct {
	world string
	// result is an entry that the session claimed, so it is there for as long as
	// the session is.
	result *sharedResult
	// reads and marks are what the run read of its world, and of the commit it ran
	// at.
	reads worldReads
	marks commitReads
	// answeredBy is the entry whose value the run was given, where a record answered it.
	answeredBy *sharedResult
	// expiresAtUnix is when the scope stops being answered with it (0: never),
	// which can be before the entry expires.
	expiresAtUnix int64
}

// scopedInputName is the implicit input that tells the results of two runs of one
// call apart.
const scopedInputName = "cacheRun"

// scopedResultFrame is the frame that the result of a run that read its world is
// stored under: frame with an input of the run's own, so that its recipe is not
// that of the call. Of the digests that find the result without its recipe, only
// one that says what the result is stays (JoinableContentDigest): any other is of
// the call, and would answer it. The frame is a copy.
func scopedResultFrame(frame *ResultCall) *ResultCall {
	content := frame.JoinableContentDigest()
	stamped := unstampedFrame(frame)
	stamped.ImplicitInputs = append(stamped.ImplicitInputs, &ResultCallArg{
		Name:  scopedInputName,
		Value: &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: rand.Text()},
	})
	slices.SortFunc(stamped.ImplicitInputs, func(a, b *ResultCallArg) int {
		return strings.Compare(a.Name, b.Name)
	})
	stamped.ExtraDigests = slices.DeleteFunc(stamped.ExtraDigests, func(extra call.ExtraDigest) bool {
		return content == "" || extra.Digest != content || extra.Label != call.ExtraDigestLabelContent
	})
	// The value was computed for the frame the copy comes from.
	stamped.ContentPreferred = nil
	stamped.sealBytes()
	return stamped
}

// unstampedFrame is a copy of frame without what scopedResultFrame gave it.
func unstampedFrame(frame *ResultCall) *ResultCall {
	of := frame.cloneDetached()
	of.ImplicitInputs = slices.DeleteFunc(of.ImplicitInputs, func(input *ResultCallArg) bool {
		return input == nil || input.Name == scopedInputName
	})
	return of
}

// isOfCall reports whether res is what a run of the call with the recipe digest returned,
// whichever scope the run was made in.
func (c *Cache) isOfCall(res *sharedResult, recipe digest.Digest) bool {
	frame := res.loadResultCall()
	if frame == nil {
		return false
	}
	of, err := unstampedFrame(frame).deriveRecipeDigest(c)
	return err == nil && of == recipe
}

// keptToScope reports whether the result of a call is good only in the scope that
// its run was made in, given what the run read of its world: whether the call's key
// leaves some of it out.
//
// A call with a TTL is good for as long as its author said, whatever it read, and
// one that is keyed to itself is no other call's. The key of a call that is keyed to
// its session answers it nowhere else, so it names what was read of the outside, but
// not which workspace was bound in the session, nor what is another at each call. Nor
// does it name what the session exported to a host, unless the call's field says itself
// that it reads the client that the call is keyed to: such a key is made for what it
// reads there. One that only has the client's name in its key, and makes calls that
// read the host, names none of it. A lookup that a workspace's lock can pin has a key
// that says which lock that is, and a client has one workspace, but the clients of a
// session can have several, so a key that names the session alone leaves the lock out.
func (req *CallRequest) keptToScope(reads worldReads) bool {
	reads &^= readStandsAlone
	switch {
	case reads == 0 || req.TTL > 0 || req.keyedToItself():
		return false
	case req.SessionBound():
		return reads&(readBinding|readPerCall) != 0 || reads&^req.worldReads&readHost != 0 ||
			reads&readLock != 0 && req.keyedToSessionAlone()
	default:
		return true
	}
}

// keyedToItself reports whether the call is keyed per call (PerCallInput).
func (req *CallRequest) keyedToItself() bool {
	return slices.ContainsFunc(req.ImplicitInputs, func(input *ResultCallArg) bool {
		return input != nil && input.Name == PerCallInput.Name
	})
}

// keyedToSessionAlone reports whether the call is keyed to its session (PerSessionInput)
// and to nothing in it, as a function that runs in every session is.
func (req *CallRequest) keyedToSessionAlone() bool {
	return sessionBoundInputs(req.ImplicitInputs) && !sessionBoundInputs(slices.DeleteFunc(slices.Clone(req.ImplicitInputs), func(input *ResultCallArg) bool {
		return input != nil && input.Name == PerSessionInput.Name
	}))
}

// findable reports whether a call of a later session can be answered with the result
// of the run, so that keeping it for one is of use: by its key, or where that says
// nothing of the result, by the record of what the run read, or of what the call that
// answered it had read.
func (oc *ongoingCall) findable() bool {
	return !oc.scoped || oc.readServed != nil || oc.hasReadRecord()
}

// claimScopedAnswer gives the session of the run its claim on the run's result, and
// reports whether the session can answer the calls of the run's scope with it. It
// can't when what the run read has another answer for each call, or when the session
// is gone. The caller holds neither the graph lock nor callsMu.
func (c *Cache) claimScopedAnswer(ctx context.Context, oc *ongoingCall) bool {
	if oc.initCompletedResultErr != nil || !oc.scoped || oc.facts.alone.Load() || oc.reads&readPerCall != 0 {
		return false
	}
	if err := c.trackSessionResult(ctx, oc.producerSession, Result[Typed]{shared: oc.res}, false); err != nil {
		slog.Debug("a result is not kept for its scope", "field", readCallName(oc.producerReq), "err", err)
		return false
	}
	return true
}

// keepScopedAnswerLocked keeps the result of the run for the calls of its scope, in
// place of what the scope had for the key. It is called in the hold that ends the
// run's life in ongoingCalls, so that a call of the scope finds one or the other.
// Requires callsMu, and the session's claim (claimScopedAnswer).
func (c *Cache) keepScopedAnswerLocked(oc *ongoingCall) {
	if c.scopedAnswers == nil {
		c.scopedAnswers = make(map[string]map[string][]scopedAnswer)
	}
	ofSession := c.scopedAnswers[oc.producerSession]
	if ofSession == nil {
		ofSession = make(map[string][]scopedAnswer)
		c.scopedAnswers[oc.producerSession] = ofSession
	}
	key := oc.callConcurrencyKeys.callKey
	ofSession[key] = append(slices.DeleteFunc(ofSession[key], func(had scopedAnswer) bool {
		return had.world == oc.producerWorld
	}), scopedAnswer{
		world:         oc.producerWorld,
		result:        oc.res,
		reads:         oc.reads,
		marks:         oc.facts.marks.load(),
		answeredBy:    oc.answeredBy(),
		expiresAtUnix: oc.expiresAtUnix,
	})
}

// scopedAnswerLocked is the result that the key has in the scope. Requires callsMu.
func (c *Cache) scopedAnswerLocked(scope executionScope, key string) (scopedAnswer, bool) {
	for _, answer := range c.scopedAnswers[scope.session][key] {
		if answer.world == scope.world {
			return answer, true
		}
	}
	return scopedAnswer{}, false
}

// dropScopedAnswer takes back an answer that can't be served, unless the scope has
// another one by now.
func (c *Cache) dropScopedAnswer(scope executionScope, key string, answer scopedAnswer) {
	c.callsMu.Lock()
	defer c.callsMu.Unlock()
	ofSession := c.scopedAnswers[scope.session]
	kept := slices.DeleteFunc(ofSession[key], func(had scopedAnswer) bool {
		return had.world == answer.world && had.result == answer.result
	})
	if len(kept) == 0 {
		delete(ofSession, key)
	} else {
		ofSession[key] = kept
	}
}

// serveScopedAnswer answers the call of req with the result its scope has. It
// reports a miss, with no error, when the result can't be served any more, as one
// that expired can't.
func (c *Cache) serveScopedAnswer(ctx context.Context, sessionID string, resolver TypeResolver, req *CallRequest, answer scopedAnswer, cr *callReads) (AnyResult, bool, error) {
	hold := c.lookupReadLockGraph(ctx)
	nowUnix := c.clockNow().Unix()
	candidate := c.servableCandidateLocked(answer.result.id, nowUnix, nil)
	if expiredAt(answer.expiresAtUnix, nowUnix) || candidate != answer.result || !c.sessionSatisfiesResourceRequirementsLocked(sessionID, candidate) || !c.servableLocked(candidate) {
		hold.Unlock()
		return nil, false, nil
	}
	found := Result[Typed]{shared: candidate, hitCache: true}
	shared, trackedCount, requiredGen, err := c.claimLookupHitLocked(ctx, sessionID, found)
	expiresAtUnix := mergeSharedResultExpiryUnix(answer.expiresAtUnix, candidate.expiresAtUnix)
	hold.Unlock()
	if err != nil {
		return nil, false, err
	}
	// The hit keeps the result no longer than the session: no other finds it.
	own := *req
	own.IsPersistable = false
	res, ok, err := c.finishHit(ctx, sessionID, resolver, &own, claimedHit{
		res:           found,
		shared:        shared,
		trackedCount:  trackedCount,
		requiredGen:   requiredGen,
		expiresAtUnix: expiresAtUnix,
	}, cr)
	if err != nil || !ok {
		return nil, false, err
	}
	cr.world |= answer.reads
	cr.resolver = cr.resolver.and(answer.marks)
	cr.scoped, cr.answeredBy = true, answer.answeredBy
	if ev := req.CacheEvidence; ev != nil {
		ev.HitRoute = CacheHitRouteScope
	}
	return res, true, nil
}
