package dagql

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/slog"
	"github.com/opencontainers/go-digest"
)

// Serving a call from the record of a call at another commit.
//
// A call of a module function that misses the cache by its own key (its
// inputs that carry the commit differ from every call made before) may still
// be one a call made at another commit answers, if the function read the same
// there. Before the call runs, the cache makes again the reads the function
// recorded (ReadPlan) at the commit of this call, and compares what they
// return with what the record has (the answers): if they are the same the
// function would return what it did, whatever else it does. The steps are
// made on the server of the call's own module (ReadPlanCall.Server), by the
// calls the function made, as the function made them.
//
// This is the cache's own lookup, run inside the call's shared work, after the
// call has joined the singleflight and before its callback runs: the calls
// that join it share one such check, and the graph lock is held only for the
// brief look at what the index holds, never while a step runs.
//
// A plan is checked a step at a time. After each step that returns an answer,
// the cache asks the index whether any term has these answers so far, and
// the plan is dropped at the first that has none, before the rest of its steps
// are made. A step runs as the function ran it only when it takes what the
// commit changes: a handle, or a read, whose result is compared or taken by
// a later step. A step that takes nothing of the commit but results the plan
// has already matched (a value derived from a read's result or from an input
// of the call) has the same recipe at this commit as at the other, so it is
// asked to be answered from the cache alone (Selector.ReadVerifyNoExec), and
// so is a step that is a module function's call, which may be answered by a
// record of its own. When either is not answered, the plan is dropped and
// nothing ran for it. A step that no later step takes and that reads files by
// a manifest digest is answered by the digest when no result holds it, as the
// class of the digest is what the record compares (replayReadPlan).
//
// A term answers the call when its target can be served: it has not expired,
// the call's session has the resources it requires, and its value can be given
// to the call, as it is for an object (the hook says it can, when it is
// recorded) or as a copy that is the call's own, for a value, so that the call
// does not keep the other commit's inputs alive. A target that cannot be
// served is passed over, and when no plan has a term that can the function
// runs.

// ErrReadVerifyMiss is what a call asked to be answered from the cache alone
// (CallRequest.ReadVerifyNoExec) returns when it is not. No work failed: the
// call is a question, and the answer is no, so what reports calls does not
// report it as a failure.
var ErrReadVerifyMiss = errors.New("the call is not answered by what the cache holds")

// readVerifyMiss is the miss of a call that named its result by a manifest
// digest (call.ExtraDigestLabelManifest), and says which. It is
// ErrReadVerifyMiss to errors.Is, and a plan that is made again reads the
// digest off it (replayReadPlan).
type readVerifyMiss struct {
	manifest digest.Digest
}

func (*readVerifyMiss) Error() string { return ErrReadVerifyMiss.Error() }
func (*readVerifyMiss) Unwrap() error { return ErrReadVerifyMiss }

// readVerifyMissFor is the miss of a call that is answered by nothing the cache
// holds: one that names its result by a manifest digest says which.
func readVerifyMissFor(req *CallRequest) error {
	for _, extra := range req.ExtraDigests {
		if extra.Label == call.ExtraDigestLabelManifest && extra.Digest != "" {
			return &readVerifyMiss{manifest: extra.Digest}
		}
	}
	return ErrReadVerifyMiss
}

// readServed is the record a call was answered by: what the call at its
// commit read, and got. The call is indexed as that record, so a call at a
// third commit finds it too.
type readServed struct {
	// val is what the call is given, and copied whether that is a value of the
	// call's own, made from the target's, and not the target.
	val     AnyResult
	copied  bool
	plan    *ReadPlan
	answers []string
	// ret is how the call's value was made, which the call is indexed with.
	ret ReadReturn
	// origin is where the target it was answered with came from, for the
	// call's cache evidence.
	origin hitOrigin
}

// hitOrigin is what a cache hit says of the entry it returned: whether a
// Cloud merge installed it, and what merge.
type hitOrigin struct {
	remote   bool
	mergedAt int64
	route    MergeRoute
	merge    uint64
	file     string
	firstUse bool
	hasMerge bool
}

// hitOriginOf is the origin of res. Requires egraphMu.
func hitOriginOf(res *sharedResult) hitOrigin {
	origin := hitOrigin{remote: res.imported}
	if merged := res.merged; merged != nil {
		origin.hasMerge = true
		origin.mergedAt = merged.committedAt
		origin.route, origin.merge, origin.file = merged.route, merged.number, merged.file
		origin.firstUse = res.holdsUnpreparedPayload()
	}
	return origin
}

// setHitOrigin records on the evidence where the entry a hit returned came
// from.
func (ev *CacheDecision) setHitOrigin(origin hitOrigin) {
	ev.HitRemote = origin.remote
	if origin.hasMerge {
		ev.HitMergedAtUnixNano = origin.mergedAt
		ev.HitMergedRoute, ev.HitMerge, ev.HitMergedFile = origin.route, origin.merge, origin.file
		ev.HitFirstUse = origin.firstUse
	}
}

// readTermsForDigestsLocked is readTermsLocked for classes known by their
// digests: the non-revision inputs and the answers so far of a call being
// checked. A digest of no class has no term, and a term that has expired answers
// nothing. Requires egraphMu, for reading or writing.
func (c *Cache) readTermsForDigestsLocked(base, plan digest.Digest, nonRev, answers []string) []*ReadTerm {
	nowUnix := c.clockNow().Unix()
	terms := c.readTermsLocked(base, plan, c.classesOfDigestsLocked(nonRev), c.classesOfDigestsLocked(answers))
	return slices.DeleteFunc(terms, func(term *ReadTerm) bool { return expiredAt(term.expiresAtUnix, nowUnix) })
}

// readPlansForDigestsLocked is readPlansLocked for the non-revision inputs of a
// call being checked, known by their digests. A digest of no class has no
// plans. Requires egraphMu, for reading or writing.
func (c *Cache) readPlansForDigestsLocked(base digest.Digest, nonRev []string) []*readPlanSlot {
	return c.readPlansLocked(base, c.classesOfDigestsLocked(nonRev))
}

// classesOfDigestsLocked are the classes the digests name: 0 for a digest of
// none. Requires egraphMu, for reading or writing.
func (c *Cache) classesOfDigestsLocked(digests []string) []eqClassID {
	ids := make([]eqClassID, len(digests))
	for i, dig := range digests {
		ids[i] = c.classOfDigestLocked(dig)
	}
	return ids
}

// readPrefixHeld reports whether any term of the plan has these inputs and
// begins with these answers.
func (c *Cache) readPrefixHeld(ctx context.Context, base digest.Digest, plan *ReadPlan, nonRev, answers []string) bool {
	hold := c.lookupReadLockGraph(ctx)
	defer hold.Unlock()
	return len(c.readTermsForDigestsLocked(base, plan.Digest, nonRev, answers)) > 0
}

// stripReadPlanScopes returns ctx, the shared work of a call, as the plan of
// the call is asked for and made again under it. The steps of a plan are no
// reads of a function that runs, so none is collected. Nor are they the
// call's own work: what a step declines to persist, binds to its session, or
// requires of the session is a fact of that step, and the call has declared,
// bound and required nothing, so a plan is made without the call's scopes.
// What stays is what names the work as the call's, such as its place in the
// wait graph.
func stripReadPlanScopes(ctx context.Context) context.Context {
	ctx = withReadState(ctx, readState{})
	ctx = withRunFacts(ctx, nil)
	return context.WithValue(ctx, borrowedResultsKey{}, (*borrowedResults)(nil))
}

// serveFromReads answers the call of oc from the record of a call at another
// commit, if a plan the base has makes the same reads there and gets the
// answers of a term whose target the call can be given. It runs in the call's
// shared work, in place of the callback, and returns what the callback would:
// the result, and whether there is one. It fails nothing: whatever goes wrong,
// the callback runs.
func (c *Cache) serveFromReads(oc *ongoingCall, sessionID string, resolver TypeResolver) (AnyResult, bool) {
	rc := oc.readCollector
	if rc == nil || rc.call == nil || rc.call.Server == nil {
		return nil, false
	}
	// What a step declares is what the replay runs without (stripReadPlanScopes).
	// What the call's own work declares is that of the target that answers it
	// (claimReadTerm).
	ctx := stripReadPlanScopes(oc.sharedWorkCtx)
	hold := c.lookupReadLockGraph(ctx)
	slots := c.readPlansForDigestsLocked(rc.base, rc.nonRev)
	hold.Unlock()
	for _, slot := range slots {
		if err := ctx.Err(); err != nil {
			return nil, false
		}
		// Each plan is made again as the module of the call sees it as it
		// starts: a step may change what the client is served, which the next
		// plan must not find.
		planCtx := ctx
		if rc.call.Context != nil {
			planCtx = rc.call.Context(ctx)
		}
		oc.readPlansChecked++
		// Only the plan that answers the call says what the call read of the world, and
		// how long what its steps returned stands.
		var world runFacts
		answers, results, ok := c.replayReadPlan(planCtx, sessionID, rc, slot.plan, &world, &oc.readStepsChecked, &oc.readStepsByManifest)
		if !ok {
			continue
		}
		served, ok := c.claimReadTerm(planCtx, oc, sessionID, resolver, rc, slot, answers, results)
		if !ok {
			continue
		}
		oc.facts.observe(world.worldReads())
		oc.facts.callsExpireAt.lower(world.callsExpireAt.at.Load())
		oc.readHit = true
		oc.readServed = served
		return served.val, true
	}
	return nil, false
}

// replayReadPlan makes the steps of the plan again at the commit of the call
// and returns the answers they got, one for each frontier step, and the
// results of the steps, or false if no term of the plan can have them: a step
// that cannot be made again, or answers that no term has.
//
// A step that is a leaf of the plan (ReadPlan.isLeaf) and names its result by
// a manifest digest, which nothing the cache holds can give it, is answered by
// that digest: the cache holds the class of the digest, since it is found by
// it, and a call that carries a digest returns a result of its class whether it
// hits or runs (indexWaitResultInEgraphLocked). The step has no result, which
// nothing needs: a record that names it as a place of what the function
// returned is not served (replayReadRef). stepsChecked counts the steps made,
// and byManifest those of them that a manifest digest answered. What the steps read
// of the world is noted on world.
func (c *Cache) replayReadPlan(ctx context.Context, sessionID string, rc *ReadCollector, plan *ReadPlan, world *runFacts, stepsChecked, byManifest *int) ([]string, []AnyResult, bool) {
	if !c.readPrefixHeld(ctx, rc.base, plan, rc.nonRev, nil) {
		return nil, nil, false
	}
	results := make([]AnyResult, len(plan.Steps))
	// tainted is for each step whether its result carries what the commit
	// changes: the call's own slots do, and what a step takes from them does
	// until a read of it is compared with its answer.
	tainted := make([]bool, len(plan.Steps))
	answers := make([]string, 0, plan.frontier)
	for i, step := range plan.Steps {
		// A step that reads the commit from outside its inputs reads what
		// the plan cannot have compared (MarkAmbientRevision): the plan is
		// no answer for the call. A field that says it reads the commit
		// through its own step (readsCovered) leaves no such mark.
		marks := &readMarks{}
		stepCtx := withReadState(ctx, readState{marks: marks, replaying: true, world: worldNotes{run: world}})
		*stepsChecked++
		if step.Kind == ReadStepWorkspaceLock {
			// The lock the client is served at this commit is the answer, which
			// the plan compares as it does the answer of any read.
			answer, err := c.replayWorkspaceLock(WithoutWorldReads(stepCtx), rc.call)
			if err != nil {
				slog.Debug("a read plan is not made again", "field", rc.field, "step", i, "err", err)
				return nil, nil, false
			}
			answers = append(answers, answer)
			if !c.readPrefixHeld(ctx, rc.base, plan, rc.nonRev, answers) {
				return nil, nil, false
			}
			continue
		}
		res, resultTainted, noted, err := c.replayReadStep(stepCtx, sessionID, rc.call, step, results, step.takesTainted(tainted))
		var manifest *readVerifyMiss
		answeredByManifest := err != nil && plan.isLeaf(i) && errors.As(err, &manifest)
		if answeredByManifest {
			// What the step read is checked as that of any other: its marks
			// are below.
			noted, err = manifest.manifest.String(), nil
		}
		// What a step reads of the workspace lock is what the plan's step that
		// reads it compares, so a plan that has one takes no mark for it.
		read := marks.load()
		if plan.lock {
			read &^= readMarkWorkspaceLock
		}
		if err == nil && read != 0 {
			err = errors.New("the step read the commit from outside its inputs")
		}
		if err != nil {
			slog.Debug("a read plan is not made again", "field", rc.field, "step", i, "err", err)
			return nil, nil, false
		}
		results[i], tainted[i] = res, resultTainted
		if !step.Frontier {
			continue
		}
		// what the plan compares is matched from here on
		tainted[i] = false
		answer := noted
		if answer == "" {
			var err error
			if answer, err = c.readAnswer(ctx, res); err != nil {
				slog.Debug("a read plan's answer cannot be told", "field", rc.field, "step", i, "err", err)
				return nil, nil, false
			}
		}
		answers = append(answers, answer)
		if !c.readPrefixHeld(ctx, rc.base, plan, rc.nonRev, answers) {
			return nil, nil, false
		}
		if answeredByManifest {
			*byManifest++
		}
	}
	return answers, results, true
}

// replayWorkspaceLock is the answer of the step that reads the workspace lock
// at the commit of the call: which lock applies to the client the function
// runs in, as the hook tells it.
func (c *Cache) replayWorkspaceLock(ctx context.Context, call *ReadPlanCall) (string, error) {
	if call.WorkspaceLockIdentity == nil {
		return "", errors.New("the call has no way to tell the workspace lock")
	}
	answer, err := call.WorkspaceLockIdentity(ctx)
	switch {
	case err != nil:
		return "", fmt.Errorf("the workspace lock cannot be told apart: %w", err)
	case answer == "":
		return "", errors.New("the workspace lock has no identity")
	}
	return answer, nil
}

// replayReadStep makes a step again: the call of its field on its receiver,
// with the arguments the caller wrote, taking each result it names from the
// place of the plan.
//
// takes is whether the step takes what the commit changes. It returns whether
// the result does: a field of a handle that the implementation fixes returns
// one that carries nothing of it, and a field that is a handle to the commit
// the function runs at (ReadMetadata.AmbientHandle) returns one that does. It
// returns the answer the call reported when its field changes what the client
// is served (ReadMetadata.ClientEffect), which the plan compares in place of
// the result.
func (c *Cache) replayReadStep(ctx context.Context, sessionID string, call *ReadPlanCall, step ReadStep, results []AnyResult, takes bool) (AnyResult, bool, string, error) {
	if step.Kind != ReadStepCall || step.Nth != 0 {
		return nil, false, "", errors.New("not a call that can be made again")
	}
	receiver, err := c.replayReadRef(ctx, sessionID, call, step.Receiver, results)
	if err != nil {
		return nil, false, "", fmt.Errorf("receiver: %w", err)
	}
	object, ok := receiver.(AnyObjectResult)
	if !ok {
		return nil, false, "", fmt.Errorf("receiver is a %T, not an object", receiver)
	}
	frame := &ResultCall{Kind: ResultCallKindField, Field: step.Field, View: step.View}
	for _, arg := range step.Args {
		lit, err := c.replayReadArg(ctx, sessionID, call, arg.Value, results)
		if err != nil {
			return nil, false, "", fmt.Errorf("argument %q: %w", arg.Name, err)
		}
		frame.Args = append(frame.Args, &ResultCallArg{Name: arg.Name, Value: lit})
	}
	sel, err := selectorFromLoadedCall(ctx, frame, object, nil, nil)
	if err != nil {
		return nil, false, "", err
	}
	srv, err := call.Server(ctx)
	if err != nil {
		return nil, false, "", fmt.Errorf("the server of the step: %w", err)
	}
	// Only a step that takes what the commit changes runs, unless it is a
	// module function's call: that is answered from the cache, or by a record
	// of its own, as any call of its kind is.
	var meta ReadMetadata
	if spec, ok := object.ObjectType().FieldSpec(step.Field, step.View); ok {
		meta = spec.ReadMetadata
	}
	takes = takes || meta.AmbientHandle || meta.ClientEffect
	sel.ReadVerifyNoExec = !takes || meta.PlanHook != nil
	// A step whose field gave it a manifest digest is answered from the cache
	// alone, even where it takes what the commit changes. One that finds no
	// result does not read the files itself. The miss says the digest, for the
	// plan to answer a leaf step with it (replayReadPlan), and the plan is not
	// made again unless a record has that answer (readPrefixHeld): files that
	// no read the cache knows has are not one, and the function reads them
	// itself if it needs them.
	sel.ReadVerifyManifest = true
	if meta.readsCovered() {
		// What the field reads of the commit from outside its inputs is what
		// it declares, which the plan holds as its step. It leaves no mark,
		// as the call of it that was recorded left none (recordRead covers
		// the same fields). What it reads that no declaration covers, as the
		// host's workspace is, is a mark of the plan's step all the same.
		st := readStateFrom(ctx)
		caller, covered := st.marks, &readMarks{}
		st.marks = covered
		ctx = withReadState(ctx, st)
		res, err := object.Select(ctx, srv, sel)
		caller.add(covered.load() &^ readMarkAmbientRevision)
		var noted string
		if meta.ClientEffect && err == nil {
			// The call did what the plan compares, which only its resolver
			// can say: one that said nothing cannot be compared.
			if noted = covered.answer(); noted == "" {
				err = errors.New("the call that changes what the client is served reported no answer")
			}
		}
		return res, takes && !meta.StaticImplementationField, noted, err
	}
	res, err := object.Select(ctx, srv, sel)
	return res, takes && !meta.StaticImplementationField, "", err
}

// takesTainted is whether the step takes a slot of the call or the result of
// an earlier step that is tainted.
func (step ReadStep) takesTainted(tainted []bool) bool {
	takes := func(ref ReadStepRef) bool {
		switch ref.Kind {
		case ReadRefSlot:
			return true
		case ReadRefStep:
			return int(ref.Index) < len(tainted) && tainted[ref.Index]
		default:
			return false
		}
	}
	if takes(step.Receiver) {
		return true
	}
	for _, arg := range step.Args {
		if takes(arg.Value) {
			return true
		}
	}
	return false
}

// replayReadRef is the result a reference of a step names, at the commit of
// the call: its slot or input, the result of an earlier step, the root of the
// schema, or a result that carries nothing of the commit, which must be in the
// cache already (a literal is not made again).
func (c *Cache) replayReadRef(ctx context.Context, sessionID string, call *ReadPlanCall, ref ReadStepRef, results []AnyResult) (AnyResult, error) {
	switch ref.Kind {
	case ReadRefSlot:
		if int(ref.Index) >= len(call.Slots) {
			return nil, fmt.Errorf("the call has no slot %d", ref.Index)
		}
		return call.Slots[ref.Index], nil
	case ReadRefInput:
		if int(ref.Index) >= len(call.NonRevInputs) || call.NonRevInputs[ref.Index].Result == nil {
			return nil, fmt.Errorf("the call has no input %d that is a result", ref.Index)
		}
		return call.NonRevInputs[ref.Index].Result, nil
	case ReadRefStep:
		if int(ref.Index) >= len(results) || results[ref.Index] == nil {
			return nil, fmt.Errorf("step %d has no result", ref.Index)
		}
		return results[ref.Index], nil
	case ReadRefRoot:
		srv, err := call.Server(ctx)
		if err != nil {
			return nil, fmt.Errorf("the server of the step: %w", err)
		}
		return srv.Root(), nil
	case ReadRefLiteral:
		if ref.Lit == nil || ref.Lit.Kind != ResultCallLiteralKindResultRef {
			return nil, errors.New("a literal is not a result")
		}
		id, err := c.cachedResultIDForRef(ctx, sessionID, ref.Lit.ResultRef)
		if err != nil {
			return nil, err
		}
		srv, err := call.Server(ctx)
		if err != nil {
			return nil, fmt.Errorf("the server of the step: %w", err)
		}
		return c.loadResultByResultID(ctx, sessionID, srv, uint64(id))
	default:
		return nil, fmt.Errorf("unknown reference kind %d", ref.Kind)
	}
}

// replayReadArg is the literal that gives a step's argument at the commit of
// the call.
func (c *Cache) replayReadArg(ctx context.Context, sessionID string, call *ReadPlanCall, ref ReadStepRef, results []AnyResult) (*ResultCallLiteral, error) {
	if ref.Kind == ReadRefLiteral {
		return c.cachedLiteral(ctx, sessionID, ref.Lit)
	}
	res, err := c.replayReadRef(ctx, sessionID, call, ref, results)
	if err != nil {
		return nil, err
	}
	resRef, err := resultCallRefFromResult(ctx, res)
	if err != nil {
		return nil, err
	}
	return &ResultCallLiteral{Kind: ResultCallLiteralKindResultRef, ResultRef: resRef}, nil
}

// cachedResultIDForRef is the result of the cache that a recipe a plan holds
// names, for the session. It names none that is not there: making the recipe
// again here could run what it names, which no one asked for, and which
// is no part of checking a plan.
func (c *Cache) cachedResultIDForRef(ctx context.Context, sessionID string, ref *ResultCallRef) (sharedResultID, error) {
	if ref == nil || ref.Call == nil {
		return 0, errors.New("a literal is not a recipe")
	}
	return c.resultIDForCall(ctx, sessionID, ref.Call)
}

// cachedLiteral is the literal with each recipe in it a result of the cache,
// by its number.
func (c *Cache) cachedLiteral(ctx context.Context, sessionID string, lit *ResultCallLiteral) (*ResultCallLiteral, error) {
	if lit == nil {
		return nil, nil
	}
	out := *lit
	if lit.Kind == ResultCallLiteralKindResultRef {
		id, err := c.cachedResultIDForRef(ctx, sessionID, lit.ResultRef)
		if err != nil {
			return nil, err
		}
		out.ResultRef = &ResultCallRef{ResultID: uint64(id)}
	}
	if lit.ListItems != nil {
		out.ListItems = make([]*ResultCallLiteral, len(lit.ListItems))
		for i, item := range lit.ListItems {
			var err error
			if out.ListItems[i], err = c.cachedLiteral(ctx, sessionID, item); err != nil {
				return nil, err
			}
		}
	}
	if lit.ObjectFields != nil {
		out.ObjectFields = make([]*ResultCallArg, len(lit.ObjectFields))
		for i, field := range lit.ObjectFields {
			if field == nil {
				continue
			}
			value, err := c.cachedLiteral(ctx, sessionID, field.Value)
			if err != nil {
				return nil, err
			}
			named := *field
			named.Value = value
			out.ObjectFields[i] = &named
		}
	}
	return &out, nil
}

// claimReadTerm gives the call the target of a term of the plan that has the
// answers, if there is one it can be given, with what the call's callback
// returns for it: the target itself for an object or any value made
// of results, which a call at another commit is given as it is, and a copy of
// the value that is the call's own for a scalar or a list of scalars, so that
// it keeps nothing of the call it was made by, and no value for a null. Terms
// are tried the newest first, and a target that fails to be given leaves the
// next. The call's session owns the target before the graph lock is let go, as
// it does for a hit, and the call expires when the target or the term does.
func (c *Cache) claimReadTerm(ctx context.Context, oc *ongoingCall, sessionID string, resolver TypeResolver, rc *ReadCollector, slot *readPlanSlot, answers []string, results []AnyResult) (*readServed, bool) {
	hold := c.lookupReadLockGraph(ctx)
	terms := c.readTermsForDigestsLocked(rc.base, slot.plan.Digest, rc.nonRev, answers)
	// the target indexed last is the one the cache has had the longest use of
	slices.SortFunc(terms, func(a, b *ReadTerm) int { return cmp.Compare(b.id, a.id) })
	claims := make([]readClaim, len(terms))
	for i, term := range terms {
		claims[i] = readClaim{term: term.id, target: term.targetID, rebuild: term.rebuild}
	}
	hold.Unlock()

	for _, claim := range claims {
		if ctx.Err() != nil {
			break
		}
		if served, ok := c.claimReadTarget(ctx, oc, sessionID, resolver, rc, slot, claim, results); ok {
			served.plan, served.answers = slot.plan, answers
			if claim.rebuild != nil {
				served.ret = *claim.rebuild
			}
			return served, true
		}
	}
	return nil, false
}

// readClaim is what a term answers a call with, copied under the graph lock.
type readClaim struct {
	term    readTermID
	target  sharedResultID
	rebuild *ReadReturn
}

// claimableLocked is the target of the claim and when the term expires, or nil if the
// term is gone or has expired since the claim was copied. The number of a target can be
// another value's by then (replaceResultValueInPlaceLocked), whose terms are its own.
// Requires egraphMu.
func (c *Cache) claimableLocked(claim readClaim, nowUnix int64) (*sharedResult, int64) {
	term := c.reads.terms[claim.term]
	if term == nil || expiredAt(term.expiresAtUnix, nowUnix) {
		return nil, 0
	}
	// what a lookup passes by is not an answer: not an entry the session may
	// not use, nor one with a part that no source can supply
	return c.servableCandidateLocked(claim.target, nowUnix, nil), term.expiresAtUnix
}

// claimReadTarget gives the call the target of a term, as claimReadTerm does,
// if it can.
func (c *Cache) claimReadTarget(ctx context.Context, oc *ongoingCall, sessionID string, resolver TypeResolver, rc *ReadCollector, slot *readPlanSlot, claim readClaim, results []AnyResult) (*readServed, bool) {
	hold := c.lookupReadLockGraph(ctx)
	now, nowUnix := time.Now(), c.clockNow().Unix()
	candidate, termExpiresAtUnix := c.claimableLocked(claim, nowUnix)
	if candidate == nil || !c.sessionSatisfiesResourceRequirementsLocked(sessionID, candidate) || !c.servableLocked(candidate) {
		hold.Unlock()
		return nil, false
	}
	target, _, requiredGenAtSelection, err := c.claimLookupHitLocked(ctx, sessionID, Result[Typed]{shared: candidate, hitCache: true})
	if err != nil {
		hold.Unlock()
		slog.Debug("a read term's target is not claimed", "field", rc.field, "err", err)
		return nil, false
	}
	expiresAtUnix := mergeSharedResultExpiryUnix(termExpiresAtUnix, target.expiresAtUnix)
	persistDeclined, origin := target.persistDeclined, hitOriginOf(target)
	hold.Unlock()

	loaded, err := c.ensurePersistedHitValueLoaded(ctx, resolver, Result[Typed]{shared: target, hitCache: true})
	if err != nil {
		if errors.Is(err, errMergedPayloadRefused) {
			c.takeBackRefused(ctx, target, err)
		}
		slog.Debug("a read term's target is not loaded", "field", rc.field, "err", err)
		return nil, false
	}
	if !c.sessionStillSatisfiesResourceRequirements(ctx, sessionID, target, requiredGenAtSelection) {
		return nil, false
	}
	var (
		val    AnyResult
		copied bool
	)
	if claim.rebuild != nil {
		// The call is given a value of its own, made again from the places of
		// the call, and the target stands only for what the function returned.
		// The hook makes it as the function's own call would have, in the
		// context of the caller and not of the replay.
		copied = true
		val, err = rc.hook.Rebind(WithoutReadState(oc.sharedWorkCtx), rc.call, *claim.rebuild, loaded, func(ref ReadStepRef) (AnyResult, error) {
			return c.replayReadRef(ctx, sessionID, rc.call, ref, results)
		})
		if err == nil && val == nil {
			err = errors.New("the hook rebuilt no value")
		}
	} else {
		val, copied, err = c.readServedValue(ctx, target, loaded)
	}
	if err != nil {
		slog.Debug("a read term's target is not given", "field", rc.field, "err", err)
		return nil, false
	}
	// The call is as old as the oldest of what it was answered by.
	ExpireBy(oc.sharedWorkCtx, expiresAtUnix)
	if copied {
		// A copy is a result of its own, which keeps nothing of the call that
		// made the target, but is as bound as it was: what that call required
		// of the session's resources, and whether it declined to persist.
		if err := RequireSessionResourcesOf(oc.sharedWorkCtx, loaded); err != nil {
			slog.Debug("a read term's target is not given", "field", rc.field, "err", err)
			return nil, false
		}
		if persistDeclined {
			DeclinePersistence(oc.sharedWorkCtx)
		}
	}
	touchSharedResultLastUsed(target, now.UnixNano())
	slot.touch(now.UnixNano())
	return &readServed{val: val, copied: copied, origin: origin}, true
}

// readServedValue is what a call is given for target, whose value is loaded,
// and whether the call's result is its own and not the target. An object, and
// any value that holds results (a list of objects, a nullable object), is the
// target itself, as a hit on it is: the cache publishes it as it does a result
// that a resolver returns from the cache, and the hook has said it holds
// nothing of the commit it was made at. A scalar and a list of scalars are
// copied, as values of the call's own, so that the call does not keep the
// other commit's inputs alive: the copy is the value the call's own resolver
// would have returned (copyReadServedValue). A null is no value at all, as a
// resolver that returned none returns it.
func (c *Cache) readServedValue(ctx context.Context, target *sharedResult, loaded AnyResult) (AnyResult, bool, error) {
	if target.isObject {
		return loaded, false, nil
	}
	deref, ok := loaded.DerefValue()
	if !ok || deref == nil || deref.Unwrap() == nil {
		return nil, true, nil
	}
	val := deref.Unwrap()
	if _, err := readAnswerLiteral(ctx, val); err != nil {
		// not a value the cache can compare, so one made of results
		return loaded, false, nil //nolint:nilerr // such a value is the target itself, which the caller gives
	}
	copied, err := copyReadServedValue(val, CurrentCall(ctx))
	if err != nil {
		return nil, false, err
	}
	copied.hitCache = true
	return copied, true, nil
}

// copyReadServedValue is a result of call for a scalar, or a list of scalars,
// that another call returned, made as the resolver of call would have made it.
// val is the value without the nullable view a decoded row presents it
// through, which a resolver's result never has: the view hides a list from the
// cache, which then attaches nothing of it, and a record of the list names its
// items all the same. A list is made again, one result of its own for each
// item (a nested list the same). A missing item stays missing.
//
// The items stay inline in the copy, as they do in the list a module's
// ListType.ConvertFromSDKResult makes: none has a row, and none has a call of
// its own, so every result of the copy is framed by call. Publishing the list
// attaches nothing of them. A client that reads an item as a result
// (Result.NthValue) gives it a row, named by the row of the list that holds it
// and its place in it, at every depth. A call for each item would name only its
// place in its innermost list, and the first items of two lists would be one.
// The copy shares no result with the list it was made from, so a read of the
// copy never writes to the other call's list.
func copyReadServedValue(val Typed, call *ResultCall) (Result[Typed], error) {
	if call == nil {
		return Result[Typed]{}, errors.New("a copy of a served value needs the frame of its call")
	}
	list, ok := val.(DynamicResultArrayOutput)
	if !ok {
		return NewResultForCall(val, call)
	}
	items := make([]AnyResult, len(list.Values))
	for i, item := range list.Values {
		if item == nil || item.Unwrap() == nil {
			continue
		}
		own, err := copyReadServedValue(item.Unwrap(), call)
		if err != nil {
			return Result[Typed]{}, fmt.Errorf("item %d: %w", i+1, err)
		}
		items[i] = own
	}
	return NewResultForCall[Typed](DynamicResultArrayOutput{Elem: list.Elem, Values: items}, call)
}
