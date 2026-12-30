package dagql

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/slog"
	"github.com/opencontainers/go-digest"
	"golang.org/x/sync/errgroup"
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
// nothing ran for it. A step that reads the world, as a lookup of a Git ref does,
// runs whatever it takes, and so does one that only leads to such a step
// (ReadMetadata.Repeatable), by a client of the replay's own
// (ReadPlanCall.Client). A step that no later step takes and that reads files by
// a manifest digest is answered by the digest when no result holds it, as the
// class of the digest is what the record compares (planReplay.plan).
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
// digest off it (planReplay.plan).
type readVerifyMiss struct {
	manifest digest.Digest
}

func (*readVerifyMiss) Error() string { return ErrReadVerifyMiss.Error() }
func (*readVerifyMiss) Unwrap() error { return ErrReadVerifyMiss }

// readVerifyMissFor is the miss of a call that is answered by nothing the cache
// holds: one that names its result by a manifest digest says which.
func readVerifyMissFor(req *CallRequest) error {
	if manifest := req.manifest(); manifest != "" {
		return &readVerifyMiss{manifest: manifest}
	}
	return ErrReadVerifyMiss
}

// manifest is the manifest digest that the call names its result by, or "" for none.
func (req *CallRequest) manifest() digest.Digest {
	for _, extra := range req.ExtraDigests {
		if extra.Label == call.ExtraDigestLabelManifest && extra.Digest != "" {
			return extra.Digest
		}
	}
	return ""
}

// readServed is the record a call was answered by: what the call at its
// commit read, and got. The call is indexed as that record, so a call at a
// third commit finds it too.
type readServed struct {
	// key is what the record is kept by.
	key readKey
	// val is what the call is given: the target, or a value of the call's own that is
	// made from the target's.
	val     AnyResult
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

// readPrefixHeld reports whether any term of the plan has the key's inputs and
// begins with these answers.
func (c *Cache) readPrefixHeld(ctx context.Context, key readKey, plan *ReadPlan, answers []string) bool {
	hold := c.lookupReadLockGraph(ctx)
	defer hold.Unlock()
	return len(c.readTermsForDigestsLocked(key.base, plan.Digest, key.inputs, answers)) > 0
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

// maxRepeatedSteps is how many steps that run (ReadMetadata.Repeatable) the plans of
// one call may come to in all, since each can ask something outside the engine.
const maxRepeatedSteps = 256

// maxStepsAtOnce is how many steps of a plan are made at the same time
// (ReadStep.WithPrevious). Most of those there are many of ask something outside the
// engine, and wait for it.
const maxStepsAtOnce = 32

// planReplay is the work of making the plans of one call again.
type planReplay struct {
	c         *Cache
	sessionID string
	call      *ReadPlanCall
	// ctx is the context of the plan that is made again, which outlives that of its steps.
	ctx context.Context

	// mu guards what follows, for steps that are made at the same time.
	mu sync.Mutex
	// as is ctx for a step that runs by the replay's own client, and done closes the
	// client. Both are nil until a plan comes to such a step (ReadPlanCall.Client).
	as   func(context.Context) (context.Context, error)
	done func() error
	// repeated is how many steps have run, and over whether no plan is made again after
	// this one: too many have, or one failed. The answers before a step fix that the
	// function made its call next, so where the call fails now no other plan with the
	// same answers can be the function's.
	repeated int
	over     bool
}

// close ends the replay, whose steps have all ended.
func (r *planReplay) close() {
	if r.done == nil {
		return
	}
	if err := r.done(); err != nil {
		slog.Warn("the client that a read plan was made again by is not closed", "err", err)
	}
}

// isOver is whether no plan is made again after this one.
func (r *planReplay) isOver() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.over
}

// failed notes that a step which runs under ctx failed with err. One that was stopped
// because another failed says nothing of what the function would read.
func (r *planReplay) failed(ctx context.Context, err error) {
	if errors.Is(err, ErrReadVerifyMiss) || ctx.Err() != nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.over = true
}

// repeat is ctx for a step that runs, whatever it takes.
func (r *planReplay) repeat(ctx context.Context) (context.Context, error) {
	as, err := r.client()
	if err != nil {
		return nil, err
	}
	if as == nil {
		return ctx, nil
	}
	req, err := as(ctx)
	if err != nil {
		err = fmt.Errorf("the client that the step is made by: %w", err)
		r.failed(ctx, err)
		return nil, err
	}
	return requestOfStep(req, ctx), nil
}

// client counts a step that runs, and returns what gives it the replay's own client, or
// nil if the call has none for its plans.
func (r *planReplay) client() (func(context.Context) (context.Context, error), error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.repeated++; r.repeated > maxRepeatedSteps {
		r.over = true
		return nil, fmt.Errorf("the plans of a call have more than %d steps that run", maxRepeatedSteps)
	}
	if r.as == nil && r.call.Client != nil {
		as, done, err := r.call.Client(r.ctx)
		if err != nil {
			r.over = true
			return nil, fmt.Errorf("the client that the step is made by: %w", err)
		}
		r.as, r.done = as, done
	}
	return r.as, nil
}

// requestOfStep is req, the context of a request of another client, for a step that is
// made under ctx: with the work that the step is of, what is noted of its reads, and
// how it shows in telemetry.
func requestOfStep(req, ctx context.Context) context.Context {
	req = ContextWithRunContext(req, CurrentRunContext(ctx))
	for _, key := range []any{readStateKey{}, resultScopeKey{}, srvCtx{}, internalKey{}, skipKey{}, telemetrySuppressedKey{}, seenKeysCtxKey{}} {
		if value := ctx.Value(key); value != nil {
			req = context.WithValue(req, key, value)
		}
	}
	return req
}

// serveFromReads answers the call of oc from the record of a call at another
// commit, or of the same call in another session, if a plan kept for either makes
// the same reads there and gets the answers of a term whose target the call can be
// given. It runs in the call's shared work, in place of the callback, and returns
// what the callback would: the result, and whether there is one. It fails nothing:
// whatever goes wrong, the callback runs.
func (c *Cache) serveFromReads(oc *ongoingCall, sessionID string, resolver TypeResolver) (AnyResult, bool) {
	rc := oc.readCollector
	if rc == nil || rc.call == nil || rc.call.Server == nil {
		return nil, false
	}
	// What a step declares is what the replay runs without (stripReadPlanScopes).
	// What the call's own work declares is that of the target that answers it
	// (planReplay.claimTerm).
	ctx := stripReadPlanScopes(oc.sharedWorkCtx)
	type keptPlan struct {
		key  readKey
		slot *readPlanSlot
	}
	var plans []keptPlan
	hold := c.lookupReadLockGraph(ctx)
	for _, key := range []readKey{rc.key, rc.sameKey} {
		for _, slot := range c.readPlansForDigestsLocked(key.base, key.inputs) {
			plans = append(plans, keptPlan{key: key, slot: slot})
		}
	}
	hold.Unlock()
	replay := &planReplay{c: c, sessionID: sessionID, call: rc.call}
	defer replay.close()
	for _, kept := range plans {
		if ctx.Err() != nil || replay.isOver() {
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
		answers, results, ok := replay.plan(planCtx, rc, kept.key, kept.slot.plan, &world, &oc.readStepsChecked, &oc.readStepsByManifest)
		if !ok {
			continue
		}
		served, ok := replay.claimTerm(planCtx, oc, resolver, rc, kept.key, kept.slot, answers, results)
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

// plan makes the steps of the plan again at the commit of the call
// and returns the answers they got, one for each frontier step, and the
// results of the steps, or false if no term of the plan can have them: a step
// that cannot be made again, or answers that no term has.
//
// Steps that go together (ReadStep.WithPrevious) are made at the same time, and what they
// return is taken in the order of the plan. The first that can't be made again stops the
// others.
//
// stepsChecked counts the steps made, and byManifest those of them that a manifest digest
// answered. What the steps read of the world is noted on world.
func (r *planReplay) plan(ctx context.Context, rc *ReadCollector, key readKey, plan *ReadPlan, world *runFacts, stepsChecked, byManifest *int) ([]string, []AnyResult, bool) {
	c := r.c
	r.ctx = ctx
	if !c.readPrefixHeld(ctx, key, plan, nil) {
		return nil, nil, false
	}
	results := make([]AnyResult, len(plan.Steps))
	// tainted is for each step whether its result carries what the commit
	// changes: the call's own slots do, and what a step takes from them does
	// until a read of it is compared with its answer.
	tainted := make([]bool, len(plan.Steps))
	answers := make([]string, 0, plan.frontier)
	for first, next := 0, 0; first < len(plan.Steps); first = next {
		for next = first + 1; next < len(plan.Steps) && plan.Steps[next].WithPrevious; {
			next++
		}
		made := make([]replayedStep, next-first)
		*stepsChecked += len(made)
		makeStep := func(ctx context.Context, i int) error {
			var err error
			if made[i-first], err = r.makeStep(ctx, rc, plan, i, results, tainted, world); err != nil && context.Cause(ctx) == nil {
				slog.Debug("a read plan is not made again", "field", rc.field, "step", i, "err", err)
			}
			return err
		}
		var err error
		if len(made) == 1 {
			err = makeStep(ctx, first)
		} else {
			eg, stepCtx := errgroup.WithContext(ctx)
			eg.SetLimit(maxStepsAtOnce)
			for i := first; i < next; i++ {
				eg.Go(func() error {
					if err := context.Cause(stepCtx); err != nil {
						return err
					}
					return makeStep(stepCtx, i)
				})
			}
			err = eg.Wait()
		}
		if err != nil {
			return nil, nil, false
		}
		compared, manifests := false, 0
		for i, step := range made {
			results[first+i], tainted[first+i] = step.res, step.tainted
			if plan.Steps[first+i].Frontier {
				answers, compared = append(answers, step.answer), true
			}
			if step.byManifest {
				manifests++
			}
		}
		if compared && !c.readPrefixHeld(ctx, key, plan, answers) {
			return nil, nil, false
		}
		*byManifest += manifests
	}
	return answers, results, true
}

// replayedStep is what a step of a plan came to when it was made again.
type replayedStep struct {
	res AnyResult
	// tainted is whether res carries what the commit changes.
	tainted bool
	// answer is what the plan compares, for a frontier step, and byManifest whether that
	// is a manifest digest that no result was found for.
	answer     string
	byManifest bool
}

// makeStep makes step i of the plan again, with the results of those before it. It fails
// if the step can't be made again.
//
// A step that is a leaf of the plan (ReadPlan.isLeaf) and names its result by
// a manifest digest, which nothing the cache holds can give it, is answered by
// that digest: the cache holds the class of the digest, since it is found by
// it, and a call that carries a digest returns a result of its class whether it
// hits or runs (indexWaitResultInEgraphLocked). The step has no result, which
// nothing needs: a record that names it as a place of what the function
// returned is not served (planReplay.ref).
func (r *planReplay) makeStep(ctx context.Context, rc *ReadCollector, plan *ReadPlan, i int, results []AnyResult, tainted []bool, world *runFacts) (made replayedStep, _ error) {
	step := plan.Steps[i]
	// A step that reads the commit from outside its inputs reads what
	// the plan cannot have compared (MarkAmbientRevision): the plan is
	// no answer for the call. A field that says it reads the commit
	// through its own step (readsCovered) leaves no such mark.
	marks := &readMarks{}
	stepCtx := withReadState(ctx, readState{marks: marks, replaying: true, world: worldNotes{run: world}})
	if step.Kind == ReadStepWorkspaceLock {
		// What the lock the client is served at this commit says is the answer, which
		// the plan compares as it does the answer of any read.
		answer, err := rc.call.lockAnswer(WithoutWorldReads(stepCtx), step)
		if err != nil {
			return made, err
		}
		worldNotes{run: world}.observe(ctx, readLock, false, rc.field)
		made.answer = answer
		return made, nil
	}
	res, resultTainted, noted, err := r.step(stepCtx, step, results, step.takesTainted(tainted))
	var manifest *readVerifyMiss
	if err != nil && plan.isLeaf(i) && errors.As(err, &manifest) {
		// What the step read is checked as that of any other: its marks
		// are below.
		noted, made.byManifest, err = manifest.manifest.String(), true, nil
	}
	// What a step reads of the workspace lock is what the plan's steps that
	// read it compare, so a plan that has them takes no mark for it.
	if read := plan.uncompared(marks.load()); err == nil && !read.none() {
		err = errors.New("the step read the commit from outside its inputs")
	}
	if err != nil {
		return made, err
	}
	made.res, made.tainted = res, resultTainted
	if !step.Frontier {
		return made, nil
	}
	if made.answer = noted; made.answer == "" {
		if made.answer, err = r.c.readAnswer(ctx, res); err != nil {
			return made, fmt.Errorf("its answer can't be told: %w", err)
		}
	}
	return made, nil
}

// step makes a step again: the call of its field on its receiver,
// with the arguments the caller wrote, taking each result it names from the
// place of the plan.
//
// takes is whether the step takes what the commit changes. It returns whether
// the result does: a field of a handle that the implementation fixes returns
// one that carries nothing of it, and a field that is a handle to the commit
// the function runs at (ReadMetadata.AmbientHandle) returns one that does. A result
// that the plan compares carries nothing of it either, as it is matched from there on.
//
// It returns an answer where the plan compares something else than the whole of the
// result: what the call reported that it did, for a field that changes what the client
// is served (ReadMetadata.ClientEffect), or the part of the result that the field
// says (ReadMetadata.ReadAnswer), which carries the commit still.
func (r *planReplay) step(ctx context.Context, step ReadStep, results []AnyResult, takes bool) (_ AnyResult, _ bool, _ string, rerr error) {
	object, sel, err := r.selection(ctx, step, results)
	if err != nil {
		return nil, false, "", err
	}
	srv, err := r.call.Server(ctx)
	if err != nil {
		return nil, false, "", fmt.Errorf("the server of the step: %w", err)
	}
	// Only a step that takes what the commit changes runs, or one that is declared to
	// (ReadMetadata.Repeatable), unless it is a module function's call: that is
	// answered from the cache, or by a record of its own, as any call of its kind is.
	var meta ReadMetadata
	if spec, ok := object.ObjectType().FieldSpec(step.Field, step.View); ok {
		meta = spec.ReadMetadata
	}
	takes = takes || meta.AmbientHandle || meta.ClientEffect
	sel.ReadVerifyNoExec = (!takes && !meta.Repeatable) || meta.PlanHook != nil
	// A step whose field gave it a manifest digest is answered from the cache
	// alone, even where it takes what the commit changes. One that finds no
	// result does not read the files itself. The miss says the digest, for the
	// plan to answer a leaf step with it (planReplay.plan), and the plan is not
	// made again unless a record has that answer (readPrefixHeld): files that
	// no read the cache knows has are not one, and the function reads them
	// itself if it needs them.
	sel.ReadVerifyManifest = true
	observes := (meta.Repeatable || meta.PlannedReads) && step.Frontier
	if observes || meta.PlannedReads || meta.Repeatable && !takes {
		// A handle that is only derived from the commit reads nothing. A field's hook reads
		// what it does (ReadMetadata.PlannedReads) whether or not the plan compares it.
		if ctx, err = r.repeat(ctx); err != nil {
			return nil, false, "", err
		}
		defer func() {
			if rerr != nil {
				r.failed(ctx, rerr)
			}
		}()
	}
	// What the field reads of the commit from outside its inputs is what it
	// declares, which the plan holds as its step. It leaves no mark, as the call of
	// it that was recorded left none (recordRead covers the same fields). What it
	// reads that no declaration covers is a mark of the plan's step all the same. A
	// step that makes a read of the world or a module's function again covers what the
	// workspace's lock pins there, as it did when it was recorded.
	var covers uint32
	if meta.readsCovered(step.Frontier) {
		covers |= readMarkAmbientRevision
	}
	if observes || meta.PlanHook != nil && step.Frontier {
		covers |= readMarkWorkspaceLock
	}
	st := readStateFrom(ctx)
	caller, own := st.marks, &readMarks{}
	st.marks = own
	res, err := object.Select(withReadState(ctx, st), srv, sel)
	caller.add(own.load().without(covers))
	switch {
	case err != nil:
		return nil, false, "", err
	case meta.ClientEffect:
		// The call did what the plan compares, which only its resolver can say:
		// one that said nothing cannot be compared.
		answer := own.answer()
		if answer == "" {
			err = errors.New("the call that changes what the client is served reported no answer")
		}
		return res, false, answer, err
	case step.Frontier:
		answer, part := meta.readAnswer(res)
		return res, part, answer, nil
	default:
		return res, takes && !meta.StaticImplementationField, "", nil
	}
}

// selection is the object that a step's call is made on, and the selector of the call.
func (r *planReplay) selection(ctx context.Context, step ReadStep, results []AnyResult) (AnyObjectResult, Selector, error) {
	if step.Kind != ReadStepCall || step.Nth != 0 {
		return nil, Selector{}, errors.New("not a call that can be made again")
	}
	receiver, err := r.ref(ctx, step.Receiver, results)
	if err != nil {
		return nil, Selector{}, fmt.Errorf("receiver: %w", err)
	}
	object, ok := receiver.(AnyObjectResult)
	if !ok {
		return nil, Selector{}, fmt.Errorf("receiver is a %T, not an object", receiver)
	}
	frame := &ResultCall{Kind: ResultCallKindField, Field: step.Field, View: step.View}
	for _, arg := range step.Args {
		lit, err := r.arg(ctx, arg.Value, results)
		if err != nil {
			return nil, Selector{}, fmt.Errorf("argument %q: %w", arg.Name, err)
		}
		frame.Args = append(frame.Args, &ResultCallArg{Name: arg.Name, Value: lit})
	}
	sel, err := selectorFromLoadedCall(ctx, frame, object, nil, nil)
	return object, sel, err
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

// ref is the result a reference of a step names, at the commit of
// the call: its slot or input, the result of an earlier step, the root of the
// schema, or a result that carries nothing of the commit (literalResult).
func (r *planReplay) ref(ctx context.Context, ref ReadStepRef, results []AnyResult) (AnyResult, error) {
	call := r.call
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
		return r.literalResult(ctx, ref.Lit.ResultRef)
	default:
		return nil, fmt.Errorf("unknown reference kind %d", ref.Kind)
	}
}

// arg is the literal that gives a step's argument at the commit of
// the call.
func (r *planReplay) arg(ctx context.Context, ref ReadStepRef, results []AnyResult) (*ResultCallLiteral, error) {
	if ref.Kind == ReadRefLiteral {
		return r.literal(ctx, ref.Lit)
	}
	res, err := r.ref(ctx, ref, results)
	if err != nil {
		return nil, err
	}
	resRef, err := resultCallRefFromResult(ctx, res)
	if err != nil {
		return nil, err
	}
	return &ResultCallLiteral{Kind: ResultCallLiteralKindResultRef, ResultRef: resRef}, nil
}

// literalResult is the result that a recipe a plan holds names, for the session. It is
// the one the cache has. One that the cache doesn't have is made again if every call
// of its recipe is of a field that a plan may call (ReadMetadata.Repeatable), as the
// calls are that make a Git repository from its URL. Making any other again here could
// run what it names, which no one asked for, and which is no part of checking a plan.
func (r *planReplay) literalResult(ctx context.Context, ref *ResultCallRef) (AnyResult, error) {
	if ref == nil || ref.Call == nil {
		return nil, errors.New("a literal is not a recipe")
	}
	srv, err := r.call.Server(ctx)
	if err != nil {
		return nil, fmt.Errorf("the server of the step: %w", err)
	}
	id, missing := r.c.resultIDForCall(ctx, r.sessionID, ref.Call)
	if missing == nil {
		return r.c.loadResultByResultID(ctx, r.sessionID, srv, uint64(id))
	}
	frame := ref.Call
	if frame.Kind != ResultCallKindField || frame.Nth != 0 || frame.Module != nil || frame.SessionBound() {
		return nil, missing
	}
	step := ReadStep{Kind: ReadStepCall, Field: frame.Field, View: frame.View, Receiver: ReadStepRef{Kind: ReadRefRoot}}
	receiver := AnyResult(srv.Root())
	if frame.Receiver != nil {
		if receiver, err = r.literalResult(ctx, frame.Receiver); err != nil {
			return nil, err
		}
		step.Receiver = ReadStepRef{Kind: ReadRefStep}
	}
	object, ok := receiver.(AnyObjectResult)
	if !ok {
		return nil, missing
	}
	if spec, ok := object.ObjectType().FieldSpec(frame.Field, frame.View); !ok || !spec.ReadMetadata.Repeatable {
		return nil, missing
	}
	for _, arg := range frame.Args {
		if arg != nil {
			step.Args = append(step.Args, ReadStepArg{Name: arg.Name, Value: ReadStepRef{Kind: ReadRefLiteral, Lit: arg.Value}})
		}
	}
	res, _, _, err := r.step(ctx, step, []AnyResult{receiver}, false)
	return res, err
}

// literal is the literal with each recipe in it a result of the cache, by its number
// (literalResult).
func (r *planReplay) literal(ctx context.Context, lit *ResultCallLiteral) (*ResultCallLiteral, error) {
	if lit == nil {
		return nil, nil
	}
	out := *lit
	if lit.Kind == ResultCallLiteralKindResultRef {
		res, err := r.literalResult(ctx, lit.ResultRef)
		if err != nil {
			return nil, err
		}
		if out.ResultRef, err = resultCallRefFromResult(ctx, res); err != nil {
			return nil, err
		}
	}
	if lit.ListItems != nil {
		out.ListItems = make([]*ResultCallLiteral, len(lit.ListItems))
		for i, item := range lit.ListItems {
			var err error
			if out.ListItems[i], err = r.literal(ctx, item); err != nil {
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
			value, err := r.literal(ctx, field.Value)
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

// claimTerm gives the call the target of a term of the plan that has the
// answers, if there is one it can be given, with what the call's callback
// returns for it: the target itself for an object or any value made
// of results, which a call at another commit is given as it is, and a copy of
// the value that is the call's own for a scalar or a list of scalars, so that
// it keeps nothing of the call it was made by, and no value for a null. The term
// whose target was made for the same call is tried first, so that the call has no
// copy more, and then the newest, and a target that fails to be given leaves the
// next. The call's session owns the target before the graph lock is let go, as
// it does for a hit, and the call expires when the target or the term does.
func (r *planReplay) claimTerm(ctx context.Context, oc *ongoingCall, resolver TypeResolver, rc *ReadCollector, key readKey, slot *readPlanSlot, answers []string, results []AnyResult) (*readServed, bool) {
	c := r.c
	hold := c.lookupReadLockGraph(ctx)
	terms := c.readTermsForDigestsLocked(key.base, slot.plan.Digest, key.inputs, answers)
	// the target indexed last is the one the cache has had the longest use of
	slices.SortFunc(terms, func(a, b *ReadTerm) int { return cmp.Compare(b.id, a.id) })
	madeFor := hashOfCall(rc.request)
	if at := slices.IndexFunc(terms, func(term *ReadTerm) bool { return term.madeFor == madeFor }); at > 0 {
		own := terms[at]
		copy(terms[1:], terms[:at])
		terms[0] = own
	}
	claims := make([]readClaim, len(terms))
	for i, term := range terms {
		claims[i] = readClaim{term: term.id, target: term.targetID, rebuild: term.rebuild}
	}
	hold.Unlock()

	for _, claim := range claims {
		if ctx.Err() != nil {
			break
		}
		if served, ok := r.claimTarget(ctx, oc, resolver, rc, slot, claim, results); ok {
			served.key, served.plan, served.answers = key, slot.plan, answers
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

// claimTarget gives the call the target of a term, as claimTerm does,
// if it can.
func (r *planReplay) claimTarget(ctx context.Context, oc *ongoingCall, resolver TypeResolver, rc *ReadCollector, slot *readPlanSlot, claim readClaim, results []AnyResult) (*readServed, bool) {
	c, sessionID := r.c, r.sessionID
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
	// What the same call returned, in another session say, is what the call is given, as
	// a lookup by its key would be, unless it holds what the function was given beside the
	// key, as the workspace that was bound then.
	same := c.isOfCall(target, rc.request)
	if claim.rebuild != nil && (!same || len(claim.rebuild.Refs) > 0) {
		// The call is given a value of its own, made again from the places of
		// the call, and the target stands only for what the function returned.
		// The hook makes it as the function's own call would have, in the
		// context of the caller and not of the replay.
		val, err = rc.hook.Rebind(WithoutReadState(oc.sharedWorkCtx), rc.call, *claim.rebuild, loaded, func(ref ReadStepRef) (AnyResult, error) {
			return r.ref(ctx, ref, results)
		})
		if err == nil && val == nil {
			err = errors.New("the hook rebuilt no value")
		}
		copied = err == nil && val.cacheSharedResult() != target
	} else {
		val, copied, err = c.readServedValue(ctx, target, loaded, same)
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
	return &readServed{val: val, origin: origin}, true
}

// readServedValue is what a call is given for target, whose value is loaded,
// and whether the call's result is its own and not the target. An object, and
// any value that holds results (a list of objects, a nullable object), is the
// target itself, as a hit on it is: the cache publishes it as it does a result
// that a resolver returns from the cache, and the hook has said it holds
// nothing of the commit it was made at. A scalar and a list of scalars are
// copied, as values of the call's own, so that the call does not keep the
// other commit's inputs alive: the copy is the value the call's own resolver
// would have returned (copyReadServedValue). same is whether the target is what the
// same call returned, whose inputs are the call's own. A null is no value at all, as a
// resolver that returned none returns it.
func (c *Cache) readServedValue(ctx context.Context, target *sharedResult, loaded AnyResult, same bool) (AnyResult, bool, error) {
	if target.isObject {
		return loaded, false, nil
	}
	deref, ok := loaded.DerefValue()
	if !ok || deref == nil || deref.Unwrap() == nil {
		return nil, true, nil
	}
	if same {
		return loaded, false, nil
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
