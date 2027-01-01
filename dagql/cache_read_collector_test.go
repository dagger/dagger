package dagql

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
)

// collectorTest is a cache whose functions record what they read. A function
// is a call of a field that declares a hook; the calls its body makes with
// the context it is given are the calls the function reads by. A result of
// the cache stands for a value of the commit when the hook names it a slot.
type collectorTest struct {
	t   *testing.T
	ctx context.Context
	c   *Cache
	srv *Server
}

func newCollectorTest(t *testing.T) *collectorTest {
	t.Helper()
	ctx, c := bareTestCache(t)
	return &collectorTest{t: t, ctx: ContextWithCache(ctx, c), c: c, srv: cacheTestServer(t)}
}

// readHook is the hook of the functions a test runs: it names slots and the
// base the plans are kept under, and says whatever a test makes it say.
type readHook struct {
	base    digest.Digest
	slots   []AnyResult
	nonRev  []ReadPlanInput
	prepare func(*CallRequest) (*ReadPlanCall, error)
	// prepareWith is prepare for a hook that makes calls as it plans.
	prepareWith func(context.Context, *CallRequest) (*ReadPlanCall, error)
	returned    func(AnyResult, func(AnyResult) bool) (bool, error)
	// returnedWith is returned for a hook that rebuilds the value, and rebind
	// is what it makes it with.
	returnedWith func(AnyResult, func(AnyResult) bool, func(AnyResult) (ReadStepRef, bool)) (ReadReturn, error)
	rebind       func(*ReadPlanCall, ReadReturn, AnyResult, func(ReadStepRef) (AnyResult, error)) (AnyResult, error)
	prepared     atomic.Int32
}

func newReadHook(base string, slots ...AnyResult) *readHook {
	return &readHook{base: digest.FromString(base), slots: slots}
}

func (h *readHook) Prepare(ctx context.Context, req *CallRequest) (*ReadPlanCall, error) {
	h.prepared.Add(1)
	if h.prepareWith != nil {
		return h.prepareWith(ctx, req)
	}
	if h.prepare != nil {
		return h.prepare(req)
	}
	return &ReadPlanCall{BaseSelfDigest: h.base, Slots: h.slots, NonRevInputs: h.nonRev}, nil
}

func (h *readHook) Returned(_ context.Context, res AnyResult, holdsCommit func(AnyResult) bool, place func(AnyResult) (ReadStepRef, bool)) (ReadReturn, error) {
	if h.returnedWith != nil {
		return h.returnedWith(res, holdsCommit, place)
	}
	if h.returned != nil {
		reusable, err := h.returned(res, holdsCommit)
		return ReadReturn{Reusable: reusable}, err
	}
	return ReadReturn{Reusable: true}, nil
}

func (h *readHook) Rebind(_ context.Context, call *ReadPlanCall, ret ReadReturn, target AnyResult, at func(ReadStepRef) (AnyResult, error)) (AnyResult, error) {
	if h.rebind == nil {
		return nil, errors.New("the hook rebuilds nothing")
	}
	return h.rebind(call, ret, target, at)
}

func strArg(name, value string) *ResultCallArg {
	return &ResultCallArg{Name: name, Value: &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: value}}
}

func (h *collectorTest) refLiteral(res AnyResult) *ResultCallLiteral {
	h.t.Helper()
	ref, err := resultCallRefFromResult(h.ctx, res)
	require.NoError(h.t, err)
	return &ResultCallLiteral{Kind: ResultCallLiteralKindResultRef, ResultRef: ref}
}

func (h *collectorTest) refArg(name string, res AnyResult) *ResultCallArg {
	return &ResultCallArg{Name: name, Value: h.refLiteral(res)}
}

// request is a call of field on receiver, with the arguments the caller gave.
func (h *collectorTest) request(field string, receiver AnyResult, args ...*ResultCallArg) *CallRequest {
	h.t.Helper()
	frame := cacheTestIntCall(field)
	if receiver != nil {
		ref, err := resultCallRefFromResult(h.ctx, receiver)
		require.NoError(h.t, err)
		frame.Receiver = ref
	}
	frame.Args = slices.Clone(args)
	return &CallRequest{ResultCall: frame, AuthoredArgs: slices.Clone(args)}
}

// object makes the call one whose result is an object.
func object(req *CallRequest) *CallRequest {
	req.Type = NewResultCallType((&cacheTestObject{}).Type())
	return req
}

func handle(req *CallRequest) *CallRequest {
	req.ReadMetadata.PassthroughHandle = true
	return req
}

func sessionKeyed(req *CallRequest) *CallRequest {
	req.ImplicitInputs = append(req.ImplicitInputs, strArg(PerSessionInput.Name, "session"))
	return req
}

func (h *collectorTest) callWith(ctx context.Context, req *CallRequest, fn func(context.Context) (AnyResult, error)) (AnyResult, error) {
	return h.c.GetOrInitCall(ctx, "test-session", h.srv, req, fn)
}

// call makes the call, whose resolver returns v.
func (h *collectorTest) call(ctx context.Context, req *CallRequest, v int) AnyResult {
	h.t.Helper()
	res, err := h.callWith(ctx, req, func(context.Context) (AnyResult, error) {
		return cacheTestIntResult(req.ResultCall, v), nil
	})
	require.NoError(h.t, err)
	return res
}

// callObject makes the call, whose resolver returns an object of value v.
func (h *collectorTest) callObject(ctx context.Context, req *CallRequest, v int) AnyResult {
	h.t.Helper()
	object(req)
	res, err := h.callWith(ctx, req, func(context.Context) (AnyResult, error) {
		return cacheTestObjectResult(h.t, h.srv, req.ResultCall, v, nil), nil
	})
	require.NoError(h.t, err)
	return res
}

// callClassed makes the call, whose resolver returns a result that joins the
// class of the content: another call of the same content makes a result of its
// own, in the same class.
func (h *collectorTest) callClassed(ctx context.Context, req *CallRequest, v int, content string) AnyResult {
	h.t.Helper()
	res, err := h.callWith(ctx, req, func(context.Context) (AnyResult, error) {
		frame := req.ResultCall.clone()
		frame.ExtraDigests = append(frame.ExtraDigests, call.ExtraDigest{
			Label:  call.ExtraDigestLabelContent,
			Digest: digest.FromString(content),
		})
		return cacheTestIntResult(frame, v), nil
	})
	require.NoError(h.t, err)
	return res
}

// callObjectClassed is callClassed for a call whose result is an object.
func (h *collectorTest) callObjectClassed(ctx context.Context, req *CallRequest, v int, content string) AnyResult {
	h.t.Helper()
	object(req)
	res, err := h.callWith(ctx, req, func(context.Context) (AnyResult, error) {
		frame := req.ResultCall.clone()
		frame.ExtraDigests = append(frame.ExtraDigests, call.ExtraDigest{
			Label:  call.ExtraDigestLabelContent,
			Digest: digest.FromString(content),
		})
		return cacheTestObjectResult(h.t, h.srv, frame, v, nil), nil
	})
	require.NoError(h.t, err)
	return res
}

// byID is a reference to the result as a function's process names it: by an
// ID, which the cache resolves to the result it names, or, where that one
// can't be served, to one standing in for it.
func (h *collectorTest) byID(res AnyResult) *ResultCallRef {
	h.t.Helper()
	ref, err := h.c.resultCallRefByResultID(h.ctx, "test-session", uint64(resultID(res)))
	require.NoError(h.t, err)
	return ref
}

func refLiteralArg(name string, ref *ResultCallRef) *ResultCallArg {
	return &ResultCallArg{Name: name, Value: &ResultCallLiteral{Kind: ResultCallLiteralKindResultRef, ResultRef: ref}}
}

// published is a result of the cache that no function made.
func (h *collectorTest) published(field string, v int) AnyResult {
	h.t.Helper()
	return h.call(h.ctx, h.request(field, nil), v)
}

// function runs the function of hook, whose body makes the calls it reads by
// and returns what the function returns: a result of its own when it returns
// nil.
func (h *collectorTest) function(hook *readHook, field string, body func(ctx context.Context) AnyResult, args ...*ResultCallArg) AnyResult {
	h.t.Helper()
	res, _ := h.functionDecided(hook, field, body, args...)
	return res
}

// functionDecided is function, with the decision the cache reported for its
// call.
func (h *collectorTest) functionDecided(hook *readHook, field string, body func(ctx context.Context) AnyResult, args ...*ResultCallArg) (AnyResult, *CacheDecision) {
	h.t.Helper()
	req := h.request(field, nil, args...)
	req.ReadMetadata.PlanHook = hook
	req.CacheEvidence = NewCacheDecision()
	res, err := h.callWith(h.ctx, req, func(ctx context.Context) (AnyResult, error) {
		if out := body(ctx); out != nil {
			return out, nil
		}
		return cacheTestIntResult(req.ResultCall, 1), nil
	})
	require.NoError(h.t, err)
	return res, req.CacheEvidence
}

func resultID(res AnyResult) sharedResultID { return res.cacheSharedResult().id }

// answer is the digest of the class a value is the answer of a read as.
func (h *collectorTest) answer(v int) string {
	h.t.Helper()
	dig, err := h.c.readAnswer(h.ctx, cacheTestIntResult(cacheTestIntCall("answer"), v))
	require.NoError(h.t, err)
	return dig
}

// plans are the plans the base keeps, the one used last first, with how many
// terms each has for whatever inputs: a plan that calls with other inputs read
// by is one plan, held in a slot for each set of inputs.
func (h *collectorTest) plans(base digest.Digest) (plans []*ReadPlan, terms []int) {
	h.c.egraphMu.RLock()
	defer h.c.egraphMu.RUnlock()
	var kept []*readPlanSlot
	for _, members := range h.c.reads.plansByBucket {
		for _, slot := range members {
			if slot.base == base {
				kept = append(kept, slot)
			}
		}
	}
	at := map[digest.Digest]int{}
	for _, slot := range readPlanBucket.list(kept, nil, nil) {
		i, seen := at[slot.plan.Digest]
		if !seen {
			i = len(plans)
			at[slot.plan.Digest] = i
			plans = append(plans, slot.plan)
			terms = append(terms, 0)
		}
		terms[i] += h.c.reads.termsBySlot.Size(slot)
	}
	return plans, terms
}

// find is the results whose terms of the plan have these answers.
func (h *collectorTest) find(base digest.Digest, plan *ReadPlan, answers ...string) []sharedResultID {
	h.c.egraphMu.RLock()
	defer h.c.egraphMu.RUnlock()
	var classes []eqClassID
	for _, answer := range answers {
		classes = append(classes, h.c.classOfDigestLocked(answer))
	}
	var found []sharedResultID
	for _, term := range h.c.readTermsLocked(base, plan.Digest, nil, classes) {
		found = append(found, term.targetID)
	}
	return found
}

// findWith is the results whose terms of the plan have these inputs and
// answers.
func (h *collectorTest) findWith(base digest.Digest, plan *ReadPlan, nonRev []string, answers ...string) []sharedResultID {
	h.c.egraphMu.RLock()
	defer h.c.egraphMu.RUnlock()
	classes := func(digests []string) []eqClassID {
		var ids []eqClassID
		for _, dig := range digests {
			ids = append(ids, h.c.classOfDigestLocked(dig))
		}
		return ids
	}
	var found []sharedResultID
	for _, term := range h.c.readTermsLocked(base, plan.Digest, classes(nonRev), classes(answers)) {
		found = append(found, term.targetID)
	}
	return found
}

func (h *collectorTest) onlyPlan(hook *readHook) *ReadPlan {
	h.t.Helper()
	plans, _ := h.plans(hook.base)
	require.Len(h.t, plans, 1)
	return plans[0]
}

// A function that reads through a handle has a record of the calls that take
// what carries the commit, in the order it made them. The derivation of a
// handle is a step with no answer, and the read that goes through it has the
// answer a call at another commit must return. A call that takes nothing of
// the commit is no part of what it read, and nor is a handle nothing was read
// through.
func TestACollectorRecordsWhatAFunctionReadsThroughAHandle(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	other := h.published("other", 2)
	hook := newReadHook("fn", ws)

	res, decided := h.functionDecided(hook, "fn", func(ctx context.Context) AnyResult {
		dir := h.call(ctx, handle(h.request("directory", ws, strArg("path", "src"))), 11)
		h.call(ctx, handle(h.request("unused", ws)), 12)
		h.call(ctx, h.request("plain", other, strArg("path", "x")), 3)
		h.call(ctx, h.request("contents", dir, strArg("path", "a.txt")), 7)
		return nil
	})

	require.Equal(t, CacheOutcomeExecuted, decided.Outcome)
	require.Empty(t, decided.ReadUnrecorded, "a call that kept a record reports no reason for having none")
	require.Empty(t, decided.ReadUnrecordedCall)
	plan := h.onlyPlan(hook)
	require.Len(t, plan.Steps, 2)
	derive, read := plan.Steps[0], plan.Steps[1]
	require.Equal(t, "directory", derive.Field)
	require.False(t, derive.Frontier, "a handle derivation has no answer")
	require.Equal(t, ReadStepRef{Kind: ReadRefSlot, Index: 0}, derive.Receiver, "it reads through the function's own input")
	require.Equal(t, "path", derive.Args[0].Name)
	require.Equal(t, ReadRefLiteral, derive.Args[0].Value.Kind)
	require.Equal(t, "src", derive.Args[0].Value.Lit.StringValue)
	require.Equal(t, "contents", read.Field)
	require.True(t, read.Frontier)
	require.Equal(t, ReadStepRef{Kind: ReadRefStep, Index: 0}, read.Receiver, "it reads through what the first step returned")

	require.Equal(t, []sharedResultID{resultID(res)}, h.find(hook.base, plan, h.answer(7)), "the record answers a call whose read returns what this one read")
	require.Empty(t, h.find(hook.base, plan, h.answer(8)), "and no call whose read returns anything else")
}

// A function that read nothing of the commit has a record of nothing, as a
// function of its inputs alone has one.
func TestAFunctionThatReadsNothingOfTheCommitHasAnEmptyRecord(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	other := h.published("other", 2)
	hook := newReadHook("fn", ws)

	res := h.function(hook, "fn", func(ctx context.Context) AnyResult {
		h.call(ctx, h.request("plain", other), 3)
		return nil
	})

	plan := h.onlyPlan(hook)
	require.Empty(t, plan.Steps)
	require.Equal(t, []sharedResultID{resultID(res)}, h.find(hook.base, plan))
}

// A function whose run lost the race for its entry leaves no record: what it
// read says nothing of the value the entry holds, which another run made.
func TestAFunctionThatLosesTheRaceForItsEntryLeavesNoRecord(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	hook := newReadHook("fn", h.published("ws", 1))

	sctx, source, ssrv := transferTestCache(t)
	frame := cacheTestIntCall("fn")
	sent, err := source.GetOrInitCall(sctx, "test-session", ssrv, &CallRequest{ResultCall: frame, IsPersistable: true}, func(context.Context) (AnyResult, error) {
		return cacheTestIntResult(frame, 2), nil
	})
	require.NoError(t, err)
	bundle := exportTestBundle(t, sctx, source, sent)

	var mergeErr error
	res, ev := h.functionDecided(hook, "fn", func(context.Context) AnyResult {
		// The other run's record lands while this one runs, reading nothing.
		_, mergeErr = h.c.MergeValues(h.ctx, cloudCacheID, bundle)
		return nil
	})

	require.NoError(t, mergeErr)
	require.True(t, ev.Adopted)
	require.Equal(t, Int(2), res.Unwrap())
	require.Equal(t, ReadUnrecordedAdopted, ev.ReadUnrecorded)
	plans, _ := h.plans(hook.base)
	require.Empty(t, plans, "no record says the other run's value takes no read")
}

// A plan is what the function read, and not what it was read at or what it
// returned: two calls that read the same make one plan whether their reads
// ran or the cache answered them, and each is a term of it, answering the
// calls that read what it did.
func TestCallsThatReadTheSameShareOnePlanWhetherTheirReadsRanOrHit(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	hook := newReadHook("fn", ws)
	body := func(ctx context.Context) AnyResult {
		dir := h.call(ctx, handle(h.request("directory", ws, strArg("path", "src"))), 11)
		h.call(ctx, h.request("contents", dir, strArg("path", "a.txt")), 7)
		return nil
	}

	first := h.function(hook, "fn", body, strArg("at", "first"))
	second := h.function(hook, "fn", body, strArg("at", "second"))

	require.NotEqual(t, resultID(first), resultID(second))
	plans, terms := h.plans(hook.base)
	require.Len(t, plans, 1, "the reads that hit the cache are the reads that ran")
	require.Equal(t, []int{2}, terms)
	require.ElementsMatch(t, []sharedResultID{resultID(first), resultID(second)}, h.find(hook.base, plans[0], h.answer(7)))
}

// A call made twice is one step, and two reads of it that differ are a read
// that cannot be made again.
func TestACallMadeTwiceIsOneStep(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	hook := newReadHook("fn", ws)

	h.function(hook, "fn", func(ctx context.Context) AnyResult {
		for range 3 {
			h.call(ctx, h.request("contents", ws, strArg("path", "a.txt")), 7)
		}
		return nil
	})

	require.Len(t, h.onlyPlan(hook).Steps, 1)
}

// A function that calls another records the call, with the answer it got, and
// not what the other read: the other has its own record, and a call that
// hits it is answered without a second look at what it read.
func TestAFunctionRecordsTheCallOfAnotherAsOneStep(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	parent := newReadHook("parent", ws)
	child := newReadHook("child", ws)

	h.function(parent, "parent", func(ctx context.Context) AnyResult {
		req := h.request("child", nil, h.refArg("ws", ws))
		req.ReadMetadata.PlanHook = child
		_, err := h.callWith(ctx, req, func(ctx context.Context) (AnyResult, error) {
			h.call(ctx, h.request("contents", ws, strArg("path", "inner")), 5)
			return cacheTestIntResult(req.ResultCall, 9), nil
		})
		require.NoError(t, err)
		return nil
	})

	parentPlan := h.onlyPlan(parent)
	require.Len(t, parentPlan.Steps, 1)
	step := parentPlan.Steps[0]
	require.Equal(t, "child", step.Field)
	require.Equal(t, ReadStepRef{Kind: ReadRefRoot}, step.Receiver, "a field of the root has no receiver")
	require.Equal(t, ReadStepRef{Kind: ReadRefSlot, Index: 0}, step.Args[0].Value, "the workspace is the function's own input")
	require.True(t, step.Frontier)

	childPlan := h.onlyPlan(child)
	require.Len(t, childPlan.Steps, 1)
	require.Equal(t, "contents", childPlan.Steps[0].Field)
}

// A function calls an untainted module function too, as the module's code may
// read the commit: the call is a step with the answer it got.
func TestACallOfAModuleFunctionIsAStepWhateverItTakes(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	parent := newReadHook("parent", ws)
	child := newReadHook("child")

	h.function(parent, "parent", func(ctx context.Context) AnyResult {
		req := h.request("child", nil)
		req.ReadMetadata.PlanHook = child
		h.call(ctx, req, 9)
		return nil
	})

	plan := h.onlyPlan(parent)
	require.Len(t, plan.Steps, 1)
	require.Equal(t, "child", plan.Steps[0].Field)
	require.True(t, plan.Steps[0].Frontier)
}

// The calls the resolver of a cached call makes are no reads of the function
// that made its call: the call stands for them, and runs only when the cache
// misses.
func TestOnlyTheFunctionsOwnCallsAreItsReads(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	other := h.published("other", 2)
	hook := newReadHook("fn", ws)

	h.function(hook, "fn", func(ctx context.Context) AnyResult {
		h.call(ctx, h.request("contents", ws, strArg("path", "direct")), 4)

		cached := h.request("cached", other)
		_, err := h.callWith(ctx, cached, func(ctx context.Context) (AnyResult, error) {
			h.call(ctx, h.request("contents", ws, strArg("path", "under-cached")), 5)
			return cacheTestIntResult(cached.ResultCall, 4), nil
		})
		require.NoError(t, err)
		return nil
	})

	plan := h.onlyPlan(hook)
	require.Len(t, plan.Steps, 1)
	require.Equal(t, "direct", plan.Steps[0].Args[0].Value.Lit.StringValue)
}

// The resolver of a call that is not cached runs whenever the function does,
// but from a context of its own, which a plan could not make its calls again
// from: they are no steps. A call it makes that takes the commit, or runs a
// module function, leaves the function with no record. One that takes nothing
// of the commit leaves it as it is.
func TestTheResolverOfAnUncachedCallIsNoStepButPinsWhatItReads(t *testing.T) {
	t.Parallel()
	uncached := func(h *collectorTest, ctx context.Context, inner func(ctx context.Context)) {
		req := h.request("uncached", nil)
		req.DoNotCache = true
		_, err := h.callWith(ctx, req, func(ctx context.Context) (AnyResult, error) {
			inner(ctx)
			return cacheTestIntResult(req.ResultCall, 4), nil
		})
		require.NoError(t, err)
	}
	for _, tc := range []struct {
		name   string
		inner  func(h *collectorTest, ctx context.Context, ws, other AnyResult)
		record bool
	}{
		{
			name: "a call that takes the commit",
			inner: func(h *collectorTest, ctx context.Context, ws, other AnyResult) {
				h.call(ctx, h.request("contents", ws, strArg("path", "under-uncached")), 6)
			},
		},
		{
			name: "a call that takes the commit through a handle",
			inner: func(h *collectorTest, ctx context.Context, ws, other AnyResult) {
				h.call(ctx, handle(h.request("directory", ws)), 6)
			},
		},
		{
			name: "a module function",
			inner: func(h *collectorTest, ctx context.Context, ws, other AnyResult) {
				req := h.request("child", nil)
				req.ReadMetadata.PlanHook = newReadHook("child")
				h.call(ctx, req, 6)
			},
		},
		{
			name: "a call that takes nothing of the commit",
			inner: func(h *collectorTest, ctx context.Context, ws, other AnyResult) {
				h.call(ctx, h.request("plain", other, strArg("path", "x")), 6)
			},
			record: true,
		},
		{
			name:   "no call",
			inner:  func(h *collectorTest, ctx context.Context, ws, other AnyResult) {},
			record: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newCollectorTest(t)
			ws := h.published("ws", 1)
			other := h.published("other", 2)
			hook := newReadHook("fn", ws)

			h.function(hook, "fn", func(ctx context.Context) AnyResult {
				h.call(ctx, h.request("contents", ws, strArg("path", "direct")), 4)
				uncached(h, ctx, func(ctx context.Context) { tc.inner(h, ctx, ws, other) })
				return nil
			})

			plans, _ := h.plans(hook.base)
			if !tc.record {
				require.Empty(t, plans, "the function has no record")
				return
			}
			require.Len(t, plans, 1)
			require.Len(t, plans[0].Steps, 1, "the call under the uncached call is no step")
			require.Equal(t, "direct", plans[0].Steps[0].Args[0].Value.Lit.StringValue)
		})
	}
}

// What a call reads of the commit from outside its inputs reaches the function
// through the resolvers between them that are not cached or are keyed to their
// session, as it does when the call is the function's own: the function has no
// record. The resolver of a cached call that is keyed to its session keeps it
// on its result, so a function that hits that result has it too.
func TestWhatTheCallsInsideAResolverReadReachesTheFunction(t *testing.T) {
	t.Parallel()
	outerKinds := map[string]func(h *collectorTest, ctx context.Context, req *CallRequest) *CallRequest{
		"a call keyed to its session": func(h *collectorTest, ctx context.Context, req *CallRequest) *CallRequest {
			return sessionKeyed(req)
		},
		"a call that is not cached": func(h *collectorTest, ctx context.Context, req *CallRequest) *CallRequest {
			req.DoNotCache = true
			_, req.readMarks = planningReadMarks(ctx)
			return req
		},
	}
	innerKinds := map[string]func(h *collectorTest, ctx context.Context, other AnyResult) error{
		"a call keyed to its session that read the commit": func(h *collectorTest, ctx context.Context, other AnyResult) error {
			inner := sessionKeyed(h.request("inner-keyed", other))
			_, err := h.callWith(ctx, inner, func(ctx context.Context) (AnyResult, error) {
				MarkAmbientRevision(ctx)
				return cacheTestIntResult(inner.ResultCall, 1), nil
			})
			return err
		},
		"a call that is not cached and read the commit": func(h *collectorTest, ctx context.Context, other AnyResult) error {
			inner := h.request("inner-uncached", other)
			inner.DoNotCache = true
			_, err := h.callWith(ctx, inner, func(ctx context.Context) (AnyResult, error) {
				MarkAmbientRevision(ctx)
				return cacheTestIntResult(inner.ResultCall, 1), nil
			})
			return err
		},
		// what a declaration covers is a call the function makes itself: made
		// by a resolver, a call that is covered is still a read of the commit
		// by the call above it
		"a handle to the commit that is keyed to its session": func(h *collectorTest, ctx context.Context, other AnyResult) error {
			inner := sessionKeyed(h.request("inner-ambient", other))
			inner.ReadMetadata = ReadMetadata{AmbientHandle: true, PassthroughHandle: true}
			_, err := h.callWith(ctx, inner, func(context.Context) (AnyResult, error) {
				return cacheTestIntResult(inner.ResultCall, 1), nil
			})
			return err
		},
		"a field the implementation fixes, keyed to its session, that read the commit": func(h *collectorTest, ctx context.Context, other AnyResult) error {
			inner := sessionKeyed(h.request("inner-static", other))
			inner.ReadMetadata.StaticImplementationField = true
			_, err := h.callWith(ctx, inner, func(ctx context.Context) (AnyResult, error) {
				MarkAmbientRevision(ctx)
				return cacheTestIntResult(inner.ResultCall, 1), nil
			})
			return err
		},
		"a call that says what its key fixes, keyed to its session, that read the commit": func(h *collectorTest, ctx context.Context, other AnyResult) error {
			inner := sessionKeyed(h.request("inner-key", other))
			inner.ReadMetadata.CallIdentity = true
			_, err := h.callWith(ctx, inner, func(ctx context.Context) (AnyResult, error) {
				MarkAmbientRevision(ctx)
				return cacheTestIntResult(inner.ResultCall, 1), nil
			})
			return err
		},
		"a call that hands a handle through, not cached, that read the commit": func(h *collectorTest, ctx context.Context, other AnyResult) error {
			inner := h.request("inner-id", other)
			inner.DoNotCache = true
			inner.ReadMetadata.HandleIdentity = true
			_, err := h.callWith(ctx, inner, func(ctx context.Context) (AnyResult, error) {
				MarkAmbientRevision(ctx)
				return cacheTestIntResult(inner.ResultCall, 1), nil
			})
			return err
		},
		"a field that runs module functions": func(h *collectorTest, ctx context.Context, other AnyResult) error {
			inner := h.request("inner-check", other)
			inner.ReadMetadata.PinCaller = true
			_, err := h.callWith(ctx, inner, func(context.Context) (AnyResult, error) {
				return cacheTestIntResult(inner.ResultCall, 1), nil
			})
			return err
		},
		"a module function": func(h *collectorTest, ctx context.Context, other AnyResult) error {
			inner := h.request("inner-function", nil)
			inner.ReadMetadata.PlanHook = newReadHook("inner-function")
			_, err := h.callWith(ctx, inner, func(context.Context) (AnyResult, error) {
				return cacheTestIntResult(inner.ResultCall, 1), nil
			})
			return err
		},
	}
	for outerName, outerKind := range outerKinds {
		for innerName, innerKind := range innerKinds {
			t.Run(outerName+" that makes "+innerName, func(t *testing.T) {
				t.Parallel()
				h := newCollectorTest(t)
				ws := h.published("ws", 1)
				other := h.published("other", 2)
				hook := newReadHook("fn", ws)
				body := func(ctx context.Context) AnyResult {
					h.call(ctx, h.request("contents", ws, strArg("path", "ok")), 7)
					outer := outerKind(h, ctx, h.request("outer", other))
					_, err := h.callWith(ctx, outer, func(ctx context.Context) (AnyResult, error) {
						require.NoError(t, innerKind(h, ctx, other))
						return cacheTestIntResult(outer.ResultCall, 1), nil
					})
					require.NoError(t, err)
					return nil
				}

				h.function(hook, "fn", body, strArg("at", "first"))
				plans, _ := h.plans(hook.base)
				require.Empty(t, plans, "the function has no record")

				// the second function's call hits the first's, and has no
				// record either
				h.function(hook, "fn", body, strArg("at", "second"))
				plans, _ = h.plans(hook.base)
				require.Empty(t, plans, "nor does a function that hits it")
			})
		}
	}
}

// A call that fails to be planned never reaches the cache, so the function's
// collector does not see it, and nothing says what it would have read: the
// function has no record that answers a call at another commit. With no function
// collecting there is nothing to tell.
func TestACallThatFailsToBePlannedPinsTheFunction(t *testing.T) {
	t.Parallel()
	ctx := cacheTestContext(t.Context())
	cache, err := NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.CloseDiscardingPersistence()) })
	ctx = ContextWithCache(ctx, cache)
	srv := cacheTestObjectResolverServer(t, 1)
	fail := errors.New("planning failed")
	Fields[*cacheTestObject]{
		NodeFuncWithDynamicInputs("ambientThenFails", func(context.Context, ObjectResult[*cacheTestObject], struct{}) (Int, error) {
			return NewInt(1), nil
		}, func(ctx context.Context, _ ObjectResult[*cacheTestObject], _ struct{}, _ *CallRequest) error {
			MarkAmbientRevision(ctx)
			return fail
		}),
		NodeFuncWithDynamicInputs("fails", func(context.Context, ObjectResult[*cacheTestObject], struct{}) (Int, error) {
			return NewInt(1), nil
		}, func(context.Context, ObjectResult[*cacheTestObject], struct{}, *CallRequest) error {
			return fail
		}),
	}.Install(srv)

	var obj ObjectResult[*cacheTestObject]
	require.NoError(t, srv.Select(ctx, srv.Root(), &obj, Selector{Field: "obj"}))

	for _, field := range []string{"ambientThenFails", "fails"} {
		rc := newReadCollector(&CallRequest{ResultCall: &ResultCall{Field: "fn"}}, "", &ReadPlanCall{BaseSelfDigest: digest.FromString("fn")}, nil, nil, nil)
		var out Int
		require.ErrorIs(t, srv.Select(ContextWithReadCollector(ctx, rc), obj, &out, Selector{Field: field}), fail)
		require.Equal(t, ReadUnrecordedPlanFailed, rc.narrowed.code, field)
		require.Equal(t, "CacheTestObject."+field, rc.narrowed.call, "the call that failed is the one named")
		require.Empty(t, rc.pinned, "%s: it read nothing of the world", field)
	}

	var out Int
	require.ErrorIs(t, srv.Select(ctx, obj, &out, Selector{Field: "fails"}), fail, "with no function collecting, it only fails")
}

// A result a frontier read returned that a later call takes is taken from the
// step that returned it, at the commit the plan is made again for, and not as
// the result of the commit it was recorded at. The calls on it that take
// nothing of the commit are no steps.
func TestAResultOfAFrontierReadIsTakenFromItsStep(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	parent := newReadHook("parent", ws)
	child := newReadHook("child")

	h.function(parent, "parent", func(ctx context.Context) AnyResult {
		dir := h.call(ctx, h.request("directory", ws, strArg("path", "sub")), 11)
		h.call(ctx, h.request("entries", dir), 3)
		req := h.request("lint", nil, h.refArg("dir", dir))
		req.ReadMetadata.PlanHook = child
		h.call(ctx, req, 9)
		return nil
	})

	plan := h.onlyPlan(parent)
	require.Len(t, plan.Steps, 2, "the call on the result is no step")
	require.Equal(t, "directory", plan.Steps[0].Field)
	require.Equal(t, "lint", plan.Steps[1].Field)
	require.Equal(t, ReadStepRef{Kind: ReadRefStep, Index: 0}, plan.Steps[1].Args[0].Value)
}

// A module function that takes the commit only by what its hooks add to the
// call has a step with nothing of the commit in it: the server of the commit
// makes the call, and its hooks supply the rest.
func TestAModuleFunctionNeedsNoPlaceOfThePlanInItsStep(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	parent := newReadHook("parent", ws)
	child := newReadHook("child")

	h.function(parent, "parent", func(ctx context.Context) AnyResult {
		req := h.request("hooked", nil)
		req.ReadMetadata.PlanHook = child
		req.Args = []*ResultCallArg{h.refArg("ws", ws)}
		h.call(ctx, req, 9)
		return nil
	})

	plan := h.onlyPlan(parent)
	require.Len(t, plan.Steps, 1)
	require.Empty(t, plan.Steps[0].Args)
}

// Two frontier reads may return one result: each answer is checked, and they
// are the same class.
func TestTwoFrontierReadsMayReturnOneResult(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	hook := newReadHook("fn", ws)

	h.function(hook, "fn", func(ctx context.Context) AnyResult {
		first := h.call(ctx, h.request("first", ws), 5)
		_, err := h.callWith(ctx, h.request("second", ws), func(context.Context) (AnyResult, error) { return first, nil })
		require.NoError(t, err)
		return nil
	})

	require.Len(t, h.onlyPlan(hook).Steps, 2)
}

// What a function read cannot be made again for a call that is not cached
// under its own key, one that failed, one that reads the commit from outside
// its inputs, one the caller of module functions made, a value the plan has
// no place for, and a result that carries the commit or that the hook says
// cannot be given again. The function still runs, still returns what it did
// and is still cached: it has no record.
func TestWhatCannotBeMadeAgainLeavesNoRecord(t *testing.T) {
	t.Parallel()
	failing := func(h *collectorTest, ctx context.Context, req *CallRequest) {
		_, err := h.callWith(ctx, req, func(context.Context) (AnyResult, error) { return nil, errors.New("boom") })
		require.Error(t, err)
	}
	ambientPlanning := func(h *collectorTest, ctx context.Context, req *CallRequest) {
		planning, marks := planningReadMarks(ctx)
		MarkAmbientRevision(planning)
		req.readMarks = marks
		h.call(ctx, req, 1)
	}
	for _, tc := range []struct {
		name string
		body func(h *collectorTest, ctx context.Context, ws, other AnyResult)
		hook func(*readHook)
		// code is why the function has no record, as the call's span reports
		// it, and call the call of the function that ended its chance of one,
		// which is "" when none did
		code string
		call string
	}{
		{
			name: "a field that runs module functions in its resolver",
			code: ReadUnrecordedPinCaller,
			call: "check",
			body: func(h *collectorTest, ctx context.Context, ws, other AnyResult) {
				req := h.request("check", other)
				req.ReadMetadata.PinCaller = true
				h.call(ctx, req, 1)
			},
		},
		{
			name: "a hook that read the commit",
			code: ReadUnrecordedAmbientRevision,
			call: "ambient",
			body: func(h *collectorTest, ctx context.Context, ws, other AnyResult) {
				ambientPlanning(h, ctx, h.request("ambient", other))
			},
		},
		{
			name: "a resolver that read the commit and is not cached",
			code: ReadUnrecordedAmbientRevision,
			call: "ambient",
			body: func(h *collectorTest, ctx context.Context, ws, other AnyResult) {
				req := h.request("ambient", other)
				req.DoNotCache = true
				_, req.readMarks = planningReadMarks(ctx)
				_, err := h.callWith(ctx, req, func(ctx context.Context) (AnyResult, error) {
					MarkAmbientRevision(ctx)
					return cacheTestIntResult(req.ResultCall, 1), nil
				})
				require.NoError(t, err)
			},
		},
		{
			name: "a resolver that read the commit and is keyed to its session",
			code: ReadUnrecordedAmbientRevision,
			call: "ambient",
			body: func(h *collectorTest, ctx context.Context, ws, other AnyResult) {
				req := sessionKeyed(h.request("ambient", other))
				_, err := h.callWith(ctx, req, func(ctx context.Context) (AnyResult, error) {
					MarkAmbientRevision(ctx)
					return cacheTestIntResult(req.ResultCall, 1), nil
				})
				require.NoError(t, err)
			},
		},
		{
			name: "a call that takes the commit and is not cached",
			code: ReadUnrecordedNotCachedUnderOwnKey,
			call: "uncached",
			body: func(h *collectorTest, ctx context.Context, ws, other AnyResult) {
				req := h.request("uncached", ws)
				req.DoNotCache = true
				h.call(ctx, req, 1)
			},
		},
		{
			name: "a call that takes the commit and is keyed to its session",
			code: ReadUnrecordedNotCachedUnderOwnKey,
			call: "keyed",
			body: func(h *collectorTest, ctx context.Context, ws, other AnyResult) {
				h.call(ctx, sessionKeyed(h.request("keyed", ws)), 1)
			},
		},
		{
			name: "a module function that is keyed to its session",
			code: ReadUnrecordedNotCachedUnderOwnKey,
			call: "child",
			body: func(h *collectorTest, ctx context.Context, ws, other AnyResult) {
				req := sessionKeyed(h.request("child", nil))
				req.ReadMetadata.PlanHook = newReadHook("child")
				h.call(ctx, req, 1)
			},
		},
		{
			name: "an explicit constructor that is keyed to its session",
			code: ReadUnrecordedNotCachedUnderOwnKey,
			call: "ctor",
			body: func(h *collectorTest, ctx context.Context, ws, other AnyResult) {
				req := sessionKeyed(h.ambientHandle(ctx, "ctor", true))
				req.ReadMetadata.PlanHook = newReadHook("ctor")
				h.callWith2(ctx, req)
			},
		},
		{
			name: "a call that takes the commit and fails",
			code: ReadUnrecordedCallFailed,
			call: "fails",
			body: func(h *collectorTest, ctx context.Context, ws, other AnyResult) {
				failing(h, ctx, h.request("fails", ws))
			},
		},
		{
			name: "a module function that fails",
			code: ReadUnrecordedCallFailed,
			call: "child",
			body: func(h *collectorTest, ctx context.Context, ws, other AnyResult) {
				req := h.request("child", nil)
				req.ReadMetadata.PlanHook = newReadHook("child")
				failing(h, ctx, req)
			},
		},
		{
			name: "a call that selects an item of a list of the commit",
			code: ReadUnrecordedListItem,
			call: "item",
			body: func(h *collectorTest, ctx context.Context, ws, other AnyResult) {
				req := h.request("item", ws)
				req.ListItem = true
				h.call(ctx, req, 1)
			},
		},
		{
			name: "a call given the commit inside a list",
			code: ReadUnrecordedStepNotExpressible,
			call: "listed",
			body: func(h *collectorTest, ctx context.Context, ws, other AnyResult) {
				list := &ResultCallLiteral{Kind: ResultCallLiteralKindList, ListItems: []*ResultCallLiteral{h.refLiteral(ws)}}
				h.call(ctx, h.request("listed", other, &ResultCallArg{Name: "all", Value: list}), 1)
			},
		},
		{
			name: "a call given the commit inside an object",
			code: ReadUnrecordedStepNotExpressible,
			call: "wrapped",
			body: func(h *collectorTest, ctx context.Context, ws, other AnyResult) {
				obj := &ResultCallLiteral{Kind: ResultCallLiteralKindObject, ObjectFields: []*ResultCallArg{h.refArg("ws", ws)}}
				h.call(ctx, h.request("wrapped", other, &ResultCallArg{Name: "all", Value: obj}), 1)
			},
		},
		{
			name: "a call given the commit and a sensitive argument",
			code: ReadUnrecordedSensitiveArgument,
			call: "secret",
			body: func(h *collectorTest, ctx context.Context, ws, other AnyResult) {
				secret := strArg("token", "hunter2")
				secret.IsSensitive = true
				h.call(ctx, h.request("secret", ws, secret), 1)
			},
		},
		{
			name: "a call given a value made from the plan's by a call that cannot be made again",
			code: ReadUnrecordedUnrecipeableInput,
			call: "build",
			body: func(h *collectorTest, ctx context.Context, ws, other AnyResult) {
				src := h.call(ctx, h.request("directory", ws, strArg("path", "src")), 11)
				derived := h.request("derived", src)
				derived.DoNotCache = true
				filtered := h.call(ctx, derived, 12)
				req := h.request("build", nil, h.refArg("source", filtered))
				req.ReadMetadata.PlanHook = newReadHook("child")
				h.call(ctx, req, 9)
			},
		},
		{
			name: "a call that read the commit from a resolver keyed to its session and failed",
			code: ReadUnrecordedAmbientRevision,
			call: "keyed",
			body: func(h *collectorTest, ctx context.Context, ws, other AnyResult) {
				req := sessionKeyed(h.request("keyed", other))
				_, err := h.callWith(ctx, req, func(ctx context.Context) (AnyResult, error) {
					MarkAmbientRevision(ctx)
					return nil, errors.New("boom")
				})
				require.Error(t, err)
			},
		},
		{
			name: "a call inside one keyed to its session that read the commit and failed",
			code: ReadUnrecordedAmbientRevision,
			call: "outer",
			body: func(h *collectorTest, ctx context.Context, ws, other AnyResult) {
				outer := sessionKeyed(h.request("outer", other))
				_, err := h.callWith(ctx, outer, func(ctx context.Context) (AnyResult, error) {
					inner := sessionKeyed(h.request("inner", other))
					_, err := h.callWith(ctx, inner, func(ctx context.Context) (AnyResult, error) {
						MarkAmbientRevision(ctx)
						return nil, errors.New("boom")
					})
					require.Error(t, err)
					return cacheTestIntResult(outer.ResultCall, 1), nil
				})
				require.NoError(t, err)
			},
		},
		{
			name: "a call given the commit and a sensitive field of an object",
			code: ReadUnrecordedSensitiveArgument,
			call: "secret",
			body: func(h *collectorTest, ctx context.Context, ws, other AnyResult) {
				token := &ResultCallArg{Name: "token", IsSensitive: true, Value: &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: "hunter2"}}
				obj := &ResultCallLiteral{Kind: ResultCallLiteralKindObject, ObjectFields: []*ResultCallArg{token}}
				h.call(ctx, h.request("secret", ws, &ResultCallArg{Name: "opts", Value: obj}), 1)
			},
		},
		{
			name: "a call given a value whose recipe has a sensitive argument",
			code: ReadUnrecordedUnrecipeableInput,
			call: "lint",
			body: func(h *collectorTest, ctx context.Context, ws, other AnyResult) {
				secret := strArg("token", "hunter2")
				secret.IsSensitive = true
				built := h.call(ctx, h.request("built", other, secret), 3)
				h.call(ctx, h.request("lint", ws, h.refArg("also", built)), 1)
			},
		},
		{
			name: "a call given a value whose recipe has a call that is not a field's",
			code: ReadUnrecordedUnrecipeableInput,
			call: "lint",
			body: func(h *collectorTest, ctx context.Context, ws, other AnyResult) {
				synthetic := &CallRequest{ResultCall: &ResultCall{
					Kind:        ResultCallKindSynthetic,
					Type:        NewResultCallType(NewString("").Type()),
					SyntheticOp: "test.synthetic",
				}}
				built, err := h.callWith(ctx, synthetic, func(context.Context) (AnyResult, error) {
					return NewResultForCall(NewString("x"), synthetic.ResultCall)
				})
				require.NoError(t, err)
				h.call(ctx, h.request("lint", ws, h.refArg("also", built)), 1)
			},
		},
		{
			name: "a call given a result that has no recipe",
			code: ReadUnrecordedUnrecipeableInput,
			call: "lint",
			body: func(h *collectorTest, ctx context.Context, ws, other AnyResult) {
				req := h.request("lint", ws)
				// the cache never looks at what only the caller wrote
				req.AuthoredArgs = append(req.AuthoredArgs, &ResultCallArg{Name: "gone", Value: &ResultCallLiteral{
					Kind:      ResultCallLiteralKindResultRef,
					ResultRef: &ResultCallRef{ResultID: 1 << 40},
				}})
				h.call(ctx, req, 1)
			},
		},
		{
			name: "a call that takes the commit only by what its hooks add",
			code: ReadUnrecordedStepNotExpressible,
			call: "hooked",
			body: func(h *collectorTest, ctx context.Context, ws, other AnyResult) {
				req := h.request("hooked", other)
				req.Args = []*ResultCallArg{h.refArg("ws", ws)}
				h.call(ctx, req, 1)
			},
		},
		{
			name: "a handle that a frontier read returned too",
			code: ReadUnrecordedTwoReadsOneResult,
			call: "second",
			body: func(h *collectorTest, ctx context.Context, ws, other AnyResult) {
				same := h.call(ctx, h.request("first", ws), 5)
				_, err := h.callWith(ctx, handle(h.request("second", ws)), func(context.Context) (AnyResult, error) { return same, nil })
				require.NoError(t, err)
			},
		},
		{
			name: "two reads that return one result",
			code: ReadUnrecordedTwoReadsOneResult,
			call: "second",
			body: func(h *collectorTest, ctx context.Context, ws, other AnyResult) {
				same := h.call(ctx, handle(h.request("first", ws)), 5)
				_, err := h.callWith(ctx, handle(h.request("second", ws)), func(context.Context) (AnyResult, error) { return same, nil })
				require.NoError(t, err)
			},
		},
		{
			name: "more reads than a plan has steps",
			code: ReadUnrecordedPlanTooLarge,
			call: "",
			body: func(h *collectorTest, ctx context.Context, ws, other AnyResult) {
				for i := range maxStepsPerPlan + 1 {
					h.call(ctx, h.request("contents", ws, strArg("path", fmt.Sprint("file-", i))), i)
				}
			},
		},
		{
			name: "a hook that says the result cannot be given again",
			code: ReadUnrecordedReturnedHoldsCommit,
			call: "",
			body: func(h *collectorTest, ctx context.Context, ws, other AnyResult) {},
			hook: func(hook *readHook) {
				hook.returned = func(AnyResult, func(AnyResult) bool) (bool, error) { return false, nil }
			},
		},
		{
			name: "a hook that names a step the plan does not have",
			code: ReadUnrecordedHookCannotReturn,
			call: "",
			body: func(h *collectorTest, ctx context.Context, ws, other AnyResult) {},
			hook: func(hook *readHook) {
				hook.returnedWith = func(AnyResult, func(AnyResult) bool, func(AnyResult) (ReadStepRef, bool)) (ReadReturn, error) {
					return ReadReturn{Reusable: true, Rebind: true, Refs: []ReadStepRef{{Kind: ReadRefStep, Index: 40}}, Binding: []byte("x")}, nil
				}
			},
		},
		{
			name: "a hook that cannot say",
			code: ReadUnrecordedHookCannotReturn,
			call: "",
			body: func(h *collectorTest, ctx context.Context, ws, other AnyResult) {},
			hook: func(hook *readHook) {
				hook.returned = func(AnyResult, func(AnyResult) bool) (bool, error) { return true, errors.New("cannot say") }
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newCollectorTest(t)
			ws := h.published("ws", 1)
			other := h.published("other", 2)
			hook := newReadHook("fn", ws)
			if tc.hook != nil {
				tc.hook(hook)
			}
			res, decided := h.functionDecided(hook, "fn", func(ctx context.Context) AnyResult {
				// a read the function could be answered by, but for the call
				// that follows it
				h.call(ctx, h.request("contents", ws, strArg("path", "ok")), 7)
				tc.body(h, ctx, ws, other)
				return nil
			})
			plans, _ := h.plans(hook.base)
			require.Empty(t, plans, "the function has no record")
			require.Equal(t, CacheOutcomeExecuted, decided.Outcome)
			require.Equal(t, tc.code, decided.ReadUnrecorded, "why the call reports it has no record")
			require.Equal(t, tc.call, decided.ReadUnrecordedCall, "the call it reports ended its chance of one")

			again := h.function(hook, "fn", func(context.Context) AnyResult {
				t.Error("a function that has no record is cached still")
				return nil
			})
			require.Equal(t, resultID(res), resultID(again))
		})
	}
}

// A function that returns a nullable result that holds what carries the commit
// has no record either: the result of its own call is the nullable's.
func TestAFunctionThatReturnsANullableOfTheCommitHasNoRecord(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	hook := newReadHook("fn", ws)
	wsTyped, ok := ws.(Result[Typed])
	require.True(t, ok, "%T", ws)

	_, decided := h.functionDecided(hook, "fn", func(ctx context.Context) AnyResult {
		return cacheTestDetachedResult(cacheTestIntCall("nullable"), NonNull(wsTyped))
	})

	plans, _ := h.plans(hook.base)
	require.Empty(t, plans)
	require.Equal(t, ReadUnrecordedReturnedHoldsCommit, decided.ReadUnrecorded)
	require.Empty(t, decided.ReadUnrecordedCall, "no call ended it: the function's own result did")
}

// A function that returns the workspace it was given has no record: a call at
// another commit would be given this commit's.
func TestAFunctionThatReturnsTheCommitHasNoRecord(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	hook := newReadHook("fn", ws)

	res, decided := h.functionDecided(hook, "fn", func(ctx context.Context) AnyResult { return ws })

	require.Equal(t, resultID(ws), resultID(res))
	plans, _ := h.plans(hook.base)
	require.Empty(t, plans)
	require.Equal(t, ReadUnrecordedReturnedCommitValue, decided.ReadUnrecorded)
	require.Empty(t, decided.ReadUnrecordedCall, "no call ended it: the function's own result did")
}

// The hook is told which results carry the commit, and says whether the
// function's result can be given again as it is.
func TestTheHookIsToldWhichResultsCarryTheCommit(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	other := h.published("other", 2)
	hook := newReadHook("fn", ws)
	var (
		derived AnyResult
		holds   = map[string]bool{}
	)
	hook.returned = func(_ AnyResult, holdsCommit func(AnyResult) bool) (bool, error) {
		holds["slot"] = holdsCommit(ws)
		holds["handle"] = holdsCommit(derived)
		holds["other"] = holdsCommit(other)
		holds["nil"] = holdsCommit(nil)
		return true, nil
	}

	h.function(hook, "fn", func(ctx context.Context) AnyResult {
		derived = h.call(ctx, handle(h.request("directory", ws)), 3)
		return nil
	})

	require.Equal(t, map[string]bool{"slot": true, "handle": true, "other": false, "nil": false}, holds)
}

// A hook that has nothing to say of a call, or fails, leaves the call without
// a record and fails nothing.
func TestAHookThatCannotPrepareFailsNothing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		prepare func(*CallRequest) (*ReadPlanCall, error)
		// code is why the call reports it has no record
		code string
	}{
		{
			name:    "an error",
			prepare: func(*CallRequest) (*ReadPlanCall, error) { return nil, errors.New("not now") },
			code:    ReadUnrecordedHookFailed,
		},
		{
			name:    "nothing",
			prepare: func(*CallRequest) (*ReadPlanCall, error) { return nil, nil },
			code:    ReadUnrecordedHookDeclined,
		},
		{
			name:    "no base",
			prepare: func(*CallRequest) (*ReadPlanCall, error) { return &ReadPlanCall{}, nil },
			code:    ReadUnrecordedHookDeclined,
		},
		{
			name: "a slot that has no entry",
			prepare: func(*CallRequest) (*ReadPlanCall, error) {
				detached := cacheTestIntResult(cacheTestIntCall("detached"), 1)
				return &ReadPlanCall{BaseSelfDigest: digest.FromString("fn"), Slots: []AnyResult{detached}}, nil
			},
			code: ReadUnrecordedInputsNotKeyable,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newCollectorTest(t)
			ws := h.published("ws", 1)
			hook := newReadHook("fn", ws)
			hook.prepare = tc.prepare

			var calls atomic.Int32
			_, decided := h.functionDecided(hook, "fn", func(ctx context.Context) AnyResult {
				calls.Add(1)
				require.Nil(t, CurrentReadCollector(ctx), "nothing is collected for the function")
				h.call(ctx, h.request("contents", ws, strArg("path", "a")), 7)
				return nil
			})

			require.Equal(t, int32(1), calls.Load())
			plans, _ := h.plans(hook.base)
			require.Empty(t, plans)
			require.Equal(t, tc.code, decided.ReadUnrecorded)
			require.Empty(t, decided.ReadUnrecordedCall, "the hook ended it, and no call did")
		})
	}
}

// What a call keyed to its session read of the commit is kept on its result,
// so that a function that makes the same call later in the session, and is
// answered by the result, has read it too.
func TestWhatASessionKeyedCallReadIsReplayedWhenItHits(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	other := h.published("other", 2)
	hook := newReadHook("fn", ws)
	keyed := func(ctx context.Context, ambient bool) {
		req := sessionKeyed(h.request("keyed", other))
		_, err := h.callWith(ctx, req, func(ctx context.Context) (AnyResult, error) {
			if ambient {
				MarkAmbientRevision(ctx)
			}
			return cacheTestIntResult(req.ResultCall, 1), nil
		})
		require.NoError(t, err)
	}

	h.function(hook, "fn", func(ctx context.Context) AnyResult { keyed(ctx, true); return nil }, strArg("at", "first"))
	var ran atomic.Bool
	h.function(hook, "fn", func(ctx context.Context) AnyResult {
		ran.Store(true)
		// the resolver is not run for this call: the first one's result answers it
		keyed(ctx, false)
		return nil
	}, strArg("at", "second"))

	require.True(t, ran.Load())
	plans, _ := h.plans(hook.base)
	require.Empty(t, plans, "the second function made a call whose result read the commit")

	// a call that read nothing of it, in its own function, is not pinned
	h.function(newReadHook("fn2", ws), "fn2", func(ctx context.Context) AnyResult {
		req := sessionKeyed(h.request("keyed-quietly", other))
		h.call(ctx, req, 1)
		return nil
	})
	plans, _ = h.plans(digest.FromString("fn2"))
	require.Len(t, plans, 1)
}

// What the resolver of a cached call reads of the commit is its key's to hold,
// and no mark of it counts: its result answers every call with the key.
func TestWhatTheResolverOfACachedCallReadsIsNoMark(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	other := h.published("other", 2)
	hook := newReadHook("fn", ws)

	h.function(hook, "fn", func(ctx context.Context) AnyResult {
		req := h.request("cached", other)
		_, err := h.callWith(ctx, req, func(ctx context.Context) (AnyResult, error) {
			MarkAmbientRevision(ctx)
			return cacheTestIntResult(req.ResultCall, 1), nil
		})
		require.NoError(t, err)
		return nil
	})

	plans, _ := h.plans(hook.base)
	require.Len(t, plans, 1)
}

// A call that forces a value's deferred work, as the sync of a container does,
// runs the work under the context of its caller. The work is the value's, which
// an earlier call made, and the same whichever function forces it, so what it
// reads of the commit and the calls it makes are no reads of the function that
// happens to wait for it: the function keeps its record, with the steps of its
// own calls, whether the work reads the commit, makes a call that takes it, or
// fails.
func TestTheDeferredWorkOfAValueIsNoReadOfTheFunctionThatForcesIt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		work func(h *collectorTest, ctx context.Context, ws AnyResult) error
		// fails is whether the call that forces the work fails with its error
		fails bool
	}{
		{
			name: "work that reads the commit from outside its inputs",
			work: func(h *collectorTest, ctx context.Context, ws AnyResult) error {
				MarkAmbientRevision(ctx)
				return nil
			},
		},
		{
			name: "work that makes a call that takes the commit",
			work: func(h *collectorTest, ctx context.Context, ws AnyResult) error {
				h.call(ctx, h.request("contents", ws, strArg("path", "under-deferred")), 6)
				return nil
			},
		},
		{
			name: "work that fails after reading the commit",
			work: func(h *collectorTest, ctx context.Context, ws AnyResult) error {
				MarkAmbientRevision(ctx)
				return errors.New("boom")
			},
			fails: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newCollectorTest(t)
			ws := h.published("ws", 1)
			other := h.published("other", 2)
			hook := newReadHook("fn", ws)

			_, decided := h.functionDecided(hook, "fn", func(ctx context.Context) AnyResult {
				h.call(ctx, h.request("contents", ws, strArg("path", "direct")), 4)
				// a value made by a call of the function, with work deferred
				made := object(h.request("deferred", other))
				deferred, err := h.callWith(ctx, made, func(context.Context) (AnyResult, error) {
					return cacheTestObjectResultWithValue(t, h.srv, made.ResultCall, &cacheTestObject{
						Value:    1,
						lazyEval: func(ctx context.Context) error { return tc.work(h, ctx, ws) },
					}), nil
				})
				require.NoError(t, err)
				// the call that forces it is not cached, as the sync of a
				// container is
				force := h.request("force", deferred)
				force.DoNotCache = true
				_, err = h.callWith(ctx, force, func(ctx context.Context) (AnyResult, error) {
					if err := h.c.Evaluate(ctx, deferred); err != nil {
						return nil, err
					}
					return cacheTestIntResult(force.ResultCall, 1), nil
				})
				if tc.fails {
					require.ErrorContains(t, err, "boom")
				} else {
					require.NoError(t, err)
				}
				return nil
			})

			require.Empty(t, decided.ReadUnrecorded, "the work of the value is no read of the function that forces it")
			plans, _ := h.plans(hook.base)
			require.Len(t, plans, 1)
			require.Len(t, plans[0].Steps, 1, "the calls of the work are no steps of the function")
			require.Equal(t, "direct", plans[0].Steps[0].Args[0].Value.Lit.StringValue)
		})
	}
}

// A function whose calls are made from several goroutines has the record of
// all of them, and one step for the calls made twice. The calls return in an
// order of their own each time, and the plan is the same: it is what the
// function read, and not the order it was told.
func TestACollectorTakesCallsFromManyGoroutines(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	hook := newReadHook("fn", ws)

	for run := range 3 {
		h.function(hook, "fn", func(ctx context.Context) AnyResult {
			var wg sync.WaitGroup
			for range 8 {
				for i := range 4 {
					wg.Add(1)
					go func() {
						defer wg.Done()
						req := h.request("contents", ws, strArg("path", fmt.Sprint("file-", i)))
						_, err := h.callWith(ctx, req, func(context.Context) (AnyResult, error) {
							return cacheTestIntResult(req.ResultCall, i), nil
						})
						assert.NoError(t, err)
					}()
				}
			}
			wg.Wait()
			return nil
		}, strArg("run", fmt.Sprint(run)))
	}

	plans, terms := h.plans(hook.base)
	require.Len(t, plans, 1, "the same reads are one plan, whatever order the calls returned in")
	require.Equal(t, []int{3}, terms)
	var paths []string
	for _, step := range plans[0].Steps {
		paths = append(paths, step.Args[0].Value.Lit.StringValue)
	}
	require.ElementsMatch(t, []string{"file-0", "file-1", "file-2", "file-3"}, paths)
}

// The same reads are one plan whatever order they were made in, handle chains
// included, and a record's answers are in the order of the plan's steps.
func TestTheSameReadsMadeInAnyOrderAreOnePlan(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	hook := newReadHook("fn", ws)
	value := map[string]int{"x": 7, "y": 8, "z": 9}
	dirs := map[string]AnyResult{}
	derive := func(ctx context.Context, name string) AnyResult {
		if dir, ok := dirs[name]; ok {
			return dir
		}
		dirs[name] = h.call(ctx, handle(h.request("directory", ws, strArg("path", name))), 20+len(dirs))
		return dirs[name]
	}
	// a handle derived from another: one more step to wait for
	deeper := func(ctx context.Context, name string) AnyResult {
		if dir, ok := dirs[name+"/sub"]; ok {
			return dir
		}
		dirs[name+"/sub"] = h.call(ctx, handle(h.request("directory", derive(ctx, name), strArg("path", "sub"))), 40+len(dirs))
		return dirs[name+"/sub"]
	}
	read := func(ctx context.Context, from AnyResult, path string) {
		h.call(ctx, h.request("contents", from, strArg("path", path)), value[path])
	}

	first := h.function(hook, "fn", func(ctx context.Context) AnyResult {
		read(ctx, deeper(ctx, "a"), "x")
		read(ctx, derive(ctx, "b"), "y")
		read(ctx, ws, "z")
		return nil
	}, strArg("order", "first"))
	clear(dirs)
	second := h.function(hook, "fn", func(ctx context.Context) AnyResult {
		read(ctx, ws, "z")
		read(ctx, derive(ctx, "b"), "y")
		read(ctx, deeper(ctx, "a"), "x")
		return nil
	}, strArg("order", "second"))

	plans, terms := h.plans(hook.base)
	require.Len(t, plans, 1)
	require.Equal(t, []int{2}, terms)
	plan := plans[0]
	var answers []string
	for _, step := range plan.Steps {
		if step.Frontier {
			answers = append(answers, h.answer(value[step.Args[0].Value.Lit.StringValue]))
		}
	}
	require.Len(t, answers, 3)
	require.ElementsMatch(t, []sharedResultID{resultID(first), resultID(second)}, h.find(hook.base, plan, answers...),
		"both records have their answers in the order of the plan")
	for at, step := range plan.Steps {
		for _, ref := range append([]ReadStepRef{step.Receiver}, argRefs(step)...) {
			if ref.Kind == ReadRefStep {
				require.Less(t, int(ref.Index), at, "a step takes the results of the steps before it")
			}
		}
	}
}

func argRefs(step ReadStep) []ReadStepRef {
	var refs []ReadStepRef
	for _, arg := range step.Args {
		refs = append(refs, arg.Value)
	}
	return refs
}

// An input of the call that is a result of the cache is taken by its place:
// the step does not name the recipe of the input at the commit the plan was
// recorded at, which differs at each commit, so the plan is the same for the
// calls given other inputs, and each is a term keyed by its inputs' answers.
func TestAnInputOfTheCallIsTakenFromItsPlace(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	hook := newReadHook("fn", ws)
	child := newReadHook("child")
	flag := digest.FromString("flag")
	var results []AnyResult
	for _, v := range []int{5, 6} {
		src := h.published(fmt.Sprint("src-", v), v)
		hook.nonRev = []ReadPlanInput{{Result: src}, {Digest: flag}}
		results = append(results, h.function(hook, "fn", func(ctx context.Context) AnyResult {
			req := h.request("build", nil, h.refArg("source", src), strArg("mode", "fast"))
			req.ReadMetadata.PlanHook = child
			h.call(ctx, req, 9)
			return nil
		}, strArg("input", fmt.Sprint(v))))
	}

	plans, terms := h.plans(hook.base)
	require.Len(t, plans, 1, "the plan does not name the recipe of an input")
	require.Equal(t, []int{2}, terms)
	step := plans[0].Steps[0]
	require.Equal(t, "build", step.Field)
	require.Equal(t, ReadStepRef{Kind: ReadRefInput, Index: 0}, step.Args[0].Value)
	require.Equal(t, ReadRefLiteral, step.Args[1].Value.Kind, "a value is as the caller wrote it")

	answer := func(v int) string {
		dig, err := h.c.readAnswer(h.ctx, h.published(fmt.Sprint("src-", v), v))
		require.NoError(t, err)
		return dig
	}
	reply := h.answer(9)
	require.Equal(t, []sharedResultID{resultID(results[0])}, h.findWith(hook.base, plans[0], []string{answer(5), flag.String()}, reply))
	require.Equal(t, []sharedResultID{resultID(results[1])}, h.findWith(hook.base, plans[0], []string{answer(6), flag.String()}, reply))
	require.Empty(t, h.findWith(hook.base, plans[0], []string{answer(5), digest.FromString("other").String()}, reply), "an input of another value")

	// one that the hook says the key of has its place all the same
	keyed := digest.FromString("what it is")
	src := h.published("src-7", 7)
	hook.nonRev = []ReadPlanInput{{Result: src, Digest: keyed}, {Digest: flag}}
	third := h.function(hook, "fn", func(ctx context.Context) AnyResult {
		req := h.request("build", nil, h.refArg("source", src), strArg("mode", "fast"))
		req.ReadMetadata.PlanHook = child
		h.call(ctx, req, 9)
		return nil
	}, strArg("input", "7"))
	require.Equal(t, []sharedResultID{resultID(third)}, h.findWith(hook.base, plans[0], []string{keyed.String(), flag.String()}, reply))
	require.Empty(t, h.findWith(hook.base, plans[0], []string{answer(7), flag.String()}, reply))
}

// An input that is not what a plan can place is no record: it has neither a
// result nor a digest, or has an answer that cannot be told.
func TestAnInputThatIsNeitherAResultNorADigestLeavesNoRecord(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	hook := newReadHook("fn", ws)
	hook.nonRev = []ReadPlanInput{{}}

	var ran atomic.Bool
	_, decided := h.functionDecided(hook, "fn", func(ctx context.Context) AnyResult {
		ran.Store(true)
		require.Nil(t, CurrentReadCollector(ctx))
		return nil
	})
	require.True(t, ran.Load())
	plans, _ := h.plans(hook.base)
	require.Empty(t, plans)
	require.Equal(t, ReadUnrecordedInputsNotKeyable, decided.ReadUnrecorded)
}

// A call that takes a result that has a place in the plan, one a frontier read
// returned or an input of the call, derives a value from it: a step with no
// answer, which the plan checks by what it takes, and whose result has a place
// of its own. A later call that takes the value takes it from that step, so that
// the plan does not name the recipe of the value at the commit it was recorded
// at, which names the commit's own.
func TestAValueDerivedFromAResultOfThePlanIsTakenFromItsStep(t *testing.T) {
	t.Parallel()
	// each case has a cache of its own: they would find each other's
	// functions otherwise
	setup := func(t *testing.T) (*collectorTest, AnyResult, func(context.Context, AnyResult)) {
		h := newCollectorTest(t)
		child := newReadHook("child")
		return h, h.published("ws", 1), func(ctx context.Context, source AnyResult) {
			req := h.request("build", nil, h.refArg("source", source))
			req.ReadMetadata.PlanHook = child
			h.call(ctx, req, 9)
		}
	}

	t.Run("a frontier read's", func(t *testing.T) {
		t.Parallel()
		h, ws, build := setup(t)
		hook := newReadHook("fn", ws)
		res := h.function(hook, "fn", func(ctx context.Context) AnyResult {
			src := h.call(ctx, h.request("directory", ws, strArg("path", "src")), 11)
			build(ctx, h.callObject(ctx, h.request("withoutDirectory", src, strArg("path", "node_modules")), 12))
			return nil
		})

		plan := h.onlyPlan(hook)
		require.Len(t, plan.Steps, 3)
		directory, derived, built := plan.Steps[0], plan.Steps[1], plan.Steps[2]
		require.True(t, directory.Frontier)
		require.Equal(t, "withoutDirectory", derived.Field)
		require.False(t, derived.Frontier, "a derivation has no answer")
		require.Equal(t, ReadStepRef{Kind: ReadRefStep, Index: 0}, derived.Receiver)
		require.Equal(t, "build", built.Field)
		require.Equal(t, ReadStepRef{Kind: ReadRefStep, Index: 1}, built.Args[0].Value)
		require.Equal(t, []sharedResultID{resultID(res)}, h.find(hook.base, plan, h.answer(11), h.answer(9)),
			"the answers are those of the frontier steps")
	})

	t.Run("an input of the call", func(t *testing.T) {
		t.Parallel()
		h, ws, build := setup(t)
		hook := newReadHook("fn", ws)
		for _, v := range []int{5, 6} {
			src := h.published(fmt.Sprint("input-", v), v)
			hook.nonRev = []ReadPlanInput{{Result: src}}
			h.function(hook, "fn", func(ctx context.Context) AnyResult {
				build(ctx, h.callObject(ctx, h.request("directory", src, strArg("path", "cmd")), 20+v))
				return nil
			}, strArg("input", fmt.Sprint(v)))
		}

		plans, terms := h.plans(hook.base)
		require.Len(t, plans, 1, "the plan names no recipe of an input, or of what was made from it")
		require.Equal(t, []int{2}, terms)
		require.Len(t, plans[0].Steps, 2)
		require.Equal(t, ReadStepRef{Kind: ReadRefInput, Index: 0}, plans[0].Steps[0].Receiver)
		require.Equal(t, ReadStepRef{Kind: ReadRefStep, Index: 0}, plans[0].Steps[1].Args[0].Value)
	})

	t.Run("one that cannot be made again is no step", func(t *testing.T) {
		t.Parallel()
		h, ws, _ := setup(t)
		hook := newReadHook("fn", ws)
		h.function(hook, "fn", func(ctx context.Context) AnyResult {
			src := h.call(ctx, h.request("directory", ws, strArg("path", "src")), 11)
			for _, derive := range []func(*CallRequest){
				func(req *CallRequest) { req.DoNotCache = true },
				func(req *CallRequest) { sessionKeyed(req) },
				func(req *CallRequest) { req.ListItem = true },
			} {
				req := object(h.request("derived", src, strArg("how", "x")))
				derive(req)
				_, _ = h.callWith(ctx, req, func(context.Context) (AnyResult, error) {
					return cacheTestObjectResult(t, h.srv, req.ResultCall, 1, nil), nil
				})
			}
			failing := h.request("failing", src)
			_, err := h.callWith(ctx, failing, func(context.Context) (AnyResult, error) { return nil, errors.New("boom") })
			require.Error(t, err)
			return nil
		})

		plan := h.onlyPlan(hook)
		require.Len(t, plan.Steps, 1, "nothing but the read the function made")
		require.Equal(t, "directory", plan.Steps[0].Field)
	})

	// A field that declares a handle derives one from what the commit changes.
	// From a result that carries nothing of it, it derives a value like any
	// other: returning it, or passing it on, taints nothing.
	t.Run("one whose field declares a handle", func(t *testing.T) {
		t.Parallel()
		h, ws, build := setup(t)
		hook := newReadHook("fn", ws)
		var sub AnyResult
		res := h.function(hook, "fn", func(ctx context.Context) AnyResult {
			src := h.call(ctx, h.request("directory", ws, strArg("path", "src")), 11)
			sub = h.callObject(ctx, handle(h.request("directory", src, strArg("path", "cmd"))), 12)
			build(ctx, sub)
			return sub
		})

		plan := h.onlyPlan(hook)
		require.Len(t, plan.Steps, 3, "returning the value pins nothing")
		require.False(t, plan.Steps[1].Frontier)
		require.Equal(t, ReadStepRef{Kind: ReadRefStep, Index: 1}, plan.Steps[2].Args[0].Value, "it is taken from the step that derived it")
		require.Equal(t, resultID(sub), resultID(res))
		require.Equal(t, []sharedResultID{resultID(res)}, h.find(hook.base, plan, h.answer(11), h.answer(9)))
	})

	t.Run("steps nothing needs are not counted", func(t *testing.T) {
		t.Parallel()
		h, ws, _ := setup(t)
		hook := newReadHook("fn", ws)
		h.function(hook, "fn", func(ctx context.Context) AnyResult {
			src := h.call(ctx, h.request("directory", ws, strArg("path", "src")), 11)
			for i := range maxStepsPerPlan + 100 {
				h.callObject(ctx, h.request("withFile", src, strArg("path", fmt.Sprint("file-", i))), i)
			}
			return nil
		})

		plan := h.onlyPlan(hook)
		require.Len(t, plan.Steps, 1, "the derivations nothing takes are pruned, and are no reason for the function to have no record")
	})
}

// A call the plan does not make may be answered by the entry of an equal call
// made before, with another result of the same class, whose frame names what
// that call was given, and not what this one was. What a value was made from
// is what the calls of the function say it was: a function that passes on a
// value made from a result of the plan by a call that leaves no step has no
// record, whether or not the cache answered that call.
func TestAValueTheCacheAnsweredFromAnEarlierCallIsStillMadeFromThePlan(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)

	// two results of one class, as the same file is at two commits
	content := digest.FromString("one file")
	file := func(name string) AnyResult {
		res, err := h.published(name, 2).WithContentDigestAny(h.ctx, content)
		require.NoError(t, err)
		return res
	}
	first, second := file("file-at-first"), file("file-at-second")
	require.NotEqual(t, resultID(first), resultID(second))

	withFiles := func(files AnyResult) *CallRequest {
		list := &ResultCallLiteral{Kind: ResultCallLiteralKindList, ListItems: []*ResultCallLiteral{h.refLiteral(files)}}
		return h.request("withFiles", nil, &ResultCallArg{Name: "files", Value: list})
	}
	earlier := h.call(h.ctx, withFiles(first), 7)

	child := newReadHook("child")
	hook := newReadHook("fn", ws)
	hook.nonRev = []ReadPlanInput{{Result: second}}
	h.function(hook, "fn", func(ctx context.Context) AnyResult {
		derived := h.call(ctx, withFiles(second), 7)
		require.True(t, derived.HitCache(), "the cache answered it")
		require.Equal(t, resultID(earlier), resultID(derived), "with the entry of the earlier call, which names the first file")

		lint := h.request("lint", nil, h.refArg("source", derived))
		lint.ReadMetadata.PlanHook = child
		h.call(ctx, lint, 9)
		return nil
	})
	plans, _ := h.plans(hook.base)
	require.Empty(t, plans, "its recipe would name the first file, at another commit")
}

// A module function keyed to its session is made again in every session, so
// no record of it answers a call at another commit: its hook is not asked, and
// no collector runs. What its own resolver reads of the commit is kept on its
// result, as for any call keyed to its session.
func TestAModuleFunctionKeyedToItsSessionLeavesNoRecordAndKeepsItsMarks(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	hook := newReadHook("fn", ws)

	req := sessionKeyed(h.request("fn", nil))
	req.ReadMetadata.PlanHook = hook
	req.CacheEvidence = NewCacheDecision()
	res, err := h.callWith(h.ctx, req, func(ctx context.Context) (AnyResult, error) {
		require.Nil(t, CurrentReadCollector(ctx), "nothing is collected for it")
		MarkAmbientRevision(ctx)
		return cacheTestIntResult(req.ResultCall, 1), nil
	})
	require.NoError(t, err)

	require.Zero(t, hook.prepared.Load(), "its hook is not asked")
	require.Equal(t, CacheOutcomeExecuted, req.CacheEvidence.Outcome)
	require.Equal(t, ReadUnrecordedKeyedToSession, req.CacheEvidence.ReadUnrecorded, "its span says why it has no record")
	require.Empty(t, req.CacheEvidence.ReadUnrecordedCall, "no call it made ended it")
	plans, _ := h.plans(hook.base)
	require.Empty(t, plans)
	require.NotZero(t, h.c.readMarksOf(h.ctx, res.cacheSharedResult()), "its result has what its resolver read")
}

// A value bound to its session is that session's own outcome, which no call of
// another session is given: it leaves no record.
func TestAFunctionThatBindsItsResultToItsSessionLeavesNoRecord(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	hook := newReadHook("fn", ws)

	_, decided := h.functionDecided(hook, "fn", func(ctx context.Context) AnyResult {
		BindToSession(ctx)
		return nil
	})

	plans, _ := h.plans(hook.base)
	require.Empty(t, plans)
	require.Equal(t, ReadUnrecordedBoundToSession, decided.ReadUnrecorded)
	require.Empty(t, decided.ReadUnrecordedCall, "its own result ended it")
}

// A plan holds the recipe of a result it names, and no entry of the cache: an
// entry the cache dropped would stay in memory with its value for as long as the
// plan, and a plan could not make it again in a later session.
func TestAPlanHoldsNoEntryOfTheCache(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	base := h.published("base", 2)
	hook := newReadHook("fn", ws)
	child := newReadHook("child")

	h.function(hook, "fn", func(ctx context.Context) AnyResult {
		built := h.call(ctx, h.request("built", base, strArg("tag", "latest")), 3)
		req := h.request("lint", built, h.refArg("also", base))
		req.ReadMetadata.PlanHook = child
		h.call(ctx, req, 9)
		return nil
	})

	plan := h.onlyPlan(hook)
	require.Len(t, plan.Steps, 1)
	step := plan.Steps[0]
	var holds func(ref *ResultCallRef) bool
	var holdsFrame func(frame *ResultCall) bool
	holds = func(ref *ResultCallRef) bool {
		if ref == nil {
			return false
		}
		return ref.ResultID != 0 || ref.shared != nil || holdsFrame(ref.Call)
	}
	holdsFrame = func(frame *ResultCall) bool {
		if frame == nil {
			return false
		}
		if holds(frame.Receiver) {
			return true
		}
		for _, arg := range frame.Args {
			if arg.Value.ResultRef != nil && holds(arg.Value.ResultRef) {
				return true
			}
		}
		return false
	}
	require.Equal(t, ReadRefLiteral, step.Receiver.Kind)
	require.NotNil(t, step.Receiver.Lit.ResultRef.Call, "the receiver is a recipe")
	require.Equal(t, "built", step.Receiver.Lit.ResultRef.Call.Field)
	require.False(t, holds(step.Receiver.Lit.ResultRef), "and a recipe of recipes")
	require.NotNil(t, step.Args[0].Value.Lit.ResultRef.Call)
	require.False(t, holds(step.Args[0].Value.Lit.ResultRef))
	require.Greater(t, readLiteralBytes(step.Receiver.Lit), cacheMetadataReadLiteralEstimatedBytes+cacheMetadataReadFrameEstimatedBytes,
		"the recipe's calls are counted in the plan's size")
}

// An object is the answer of a read as the class of its content, which a call
// at another commit must return too.
func TestAnObjectIsTheAnswerOfAReadByItsClass(t *testing.T) {
	t.Parallel()
	ctx := cacheTestContext(t.Context())
	cache, err := NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.CloseDiscardingPersistence()) })
	ctx = ContextWithCache(ctx, cache)
	srv := cacheTestServer(t)

	frame := &ResultCall{
		Kind:  ResultCallKindField,
		Type:  NewResultCallType((&cacheTestObject{}).Type()),
		Field: "object",
	}
	res, err := cache.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: frame}, func(context.Context) (AnyResult, error) {
		return cacheTestObjectResult(t, srv, frame, 5, nil), nil
	})
	require.NoError(t, err)

	answer, err := cache.readAnswer(ctx, res)
	require.NoError(t, err)
	want, err := ValueDigest(ctx, res)
	require.NoError(t, err)
	require.Equal(t, want.String(), answer, "an object is named by the V of its entry")
	recipe, err := recipeDigestForCachedResult(cache, resultID(res), map[sharedResultID]struct{}{})
	require.NoError(t, err)
	require.NotEqual(t, recipe.String(), answer, "which names the run, as the recipe digest doesn't")

	none, err := cache.readAnswer(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, readNullAnswer, none)

	// a call that returned a null that has no type, as a function that returns
	// no value of an object it declares does, is a null as well
	empty, err := cache.readAnswer(ctx, cacheTestPlainResult[Typed](nil))
	require.NoError(t, err)
	require.Equal(t, readNullAnswer, empty)
}

// A value is the answer of a read by what it is: the same value is the same
// answer, whichever call returned it, and a value of another type or content is
// another.
func TestAValueIsTheAnswerOfAReadByWhatItIs(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	require.Equal(t, h.answer(7), h.answer(7))
	require.NotEqual(t, h.answer(7), h.answer(8))

	str, err := h.c.readAnswer(h.ctx, cacheTestDetachedResult(cacheTestIntCall("answer"), NewString("7")))
	require.NoError(t, err)
	require.NotEqual(t, h.answer(7), str)

	list, err := h.c.readAnswer(h.ctx, cacheTestDetachedResult(cacheTestIntCall("answer"), NewStringArray("a", "b")))
	require.NoError(t, err)
	same, err := h.c.readAnswer(h.ctx, cacheTestDetachedResult(cacheTestIntCall("answer"), NewStringArray("a", "b")))
	require.NoError(t, err)
	require.Equal(t, list, same, "a list is the answer its elements make")
	other, err := h.c.readAnswer(h.ctx, cacheTestDetachedResult(cacheTestIntCall("answer"), NewStringArray("a", "c")))
	require.NoError(t, err)
	require.NotEqual(t, list, other)
	require.NotEqual(t, list, str)

	// a value that is neither a scalar nor a list of them has no answer
	_, err = h.c.readAnswer(h.ctx, cacheTestDetachedResult(cacheTestIntCall("answer"), &cacheTestObject{}))
	require.ErrorContains(t, err, "not a value that can be compared")
}

// What the hooks of a call read of the commit, when a function is collecting,
// is the call's own read: a selection through a server marks its request, and
// a function that selects such a field has no record that answers a call at another commit.
func TestWhatTheHooksOfASelectionReadIsItsOwn(t *testing.T) {
	t.Parallel()
	ctx := cacheTestContext(t.Context())
	cache, err := NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.CloseDiscardingPersistence()) })
	ctx = ContextWithCache(ctx, cache)
	srv := cacheTestServer(t)
	Fields[cacheTestQuery]{
		NodeFuncWithDynamicInputs("ambient", func(context.Context, ObjectResult[cacheTestQuery], struct{}) (Int, error) {
			return NewInt(1), nil
		}, func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ struct{}, _ *CallRequest) error {
			MarkAmbientRevision(ctx)
			return nil
		}),
		NodeFuncWithDynamicInputs("quiet", func(context.Context, ObjectResult[cacheTestQuery], struct{}) (Int, error) {
			return NewInt(2), nil
		}, func(context.Context, ObjectResult[cacheTestQuery], struct{}, *CallRequest) error {
			return nil
		}),
	}.Install(srv)

	collecting := func(field string) *ReadCollector {
		rc := newReadCollector(&CallRequest{ResultCall: &ResultCall{Field: "fn"}}, "", &ReadPlanCall{BaseSelfDigest: digest.FromString("fn")}, nil, nil, nil)
		var out Int
		require.NoError(t, srv.Select(ContextWithReadCollector(ctx, rc), srv.Root(), &out, Selector{Field: field}))
		return rc
	}
	require.Empty(t, collecting("quiet").narrowed)
	ambient := collecting("ambient")
	require.Equal(t, ReadUnrecordedAmbientRevision, ambient.narrowed.code)
	require.Equal(t, "Query.ambient", ambient.narrowed.call, "the call that read the commit is the one named")
	require.Empty(t, ambient.pinned)

	// with no function collecting, nothing is marked: there is no call to mark
	var out Int
	require.NoError(t, srv.Select(ctx, srv.Root(), &out, Selector{Field: "ambient"}))
	planning, marks := planningReadMarks(ctx)
	require.Nil(t, marks)
	require.True(t, planning == ctx)
}

// ambientHandle is a call of a field that returns a handle to the commit the
// function runs at, whose hook read that commit.
func (h *collectorTest) ambientHandle(ctx context.Context, field string, declared bool) *CallRequest {
	req := object(h.request(field, nil))
	if declared {
		req.ReadMetadata = ReadMetadata{AmbientHandle: true, PassthroughHandle: true}
	}
	planning, marks := planningReadMarks(ctx)
	MarkAmbientRevision(planning)
	req.readMarks = marks
	return req
}

// A field that returns a handle to the commit the function runs at takes no
// input that carries it: it is a handle step on the root, and what it read of
// the commit is covered by the plan's making the call again where it is
// replayed. A field that declares nothing, which read the commit from outside
// its inputs, leaves no record.
func TestAHandleToTheCommitTheFunctionRunsAtIsAHandleStep(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)

	hook := newReadHook("fn", ws)
	res := h.function(hook, "fn", func(ctx context.Context) AnyResult {
		cur := h.callWith2(ctx, h.ambientHandle(ctx, "current", true))
		h.call(ctx, h.request("read", cur, strArg("path", "p")), 7)
		return nil
	})
	plan := h.onlyPlan(hook)
	require.Len(t, plan.Steps, 2)
	current, read := plan.Steps[0], plan.Steps[1]
	require.Equal(t, "current", current.Field)
	require.False(t, current.Frontier, "a handle has no answer")
	require.Equal(t, ReadStepRef{Kind: ReadRefRoot}, current.Receiver)
	require.Equal(t, ReadStepRef{Kind: ReadRefStep, Index: 0}, read.Receiver, "the read goes through it")
	require.True(t, read.Frontier)
	require.Equal(t, []sharedResultID{resultID(res)}, h.find(hook.base, plan, h.answer(7)))

	// the same field, not declared, has a hook that read the commit
	undeclared := newReadHook("undeclared", ws)
	h.function(undeclared, "undeclared", func(ctx context.Context) AnyResult {
		h.callWith2(ctx, h.ambientHandle(ctx, "current-undeclared", false))
		return nil
	})
	plans, _ := h.plans(undeclared.base)
	require.Empty(t, plans, "a read of the commit that nothing covers")

	// a handle the function made and did not read through is no step
	unused := newReadHook("unused", ws)
	h.function(unused, "unused", func(ctx context.Context) AnyResult {
		h.callWith2(ctx, h.ambientHandle(ctx, "current-unused", true))
		return nil
	})
	require.Empty(t, h.onlyPlan(unused).Steps)
}

// A call of a module function that is a handle to the commit is a step whether
// or not a later step takes its result: the function can fail at the commit a
// plan is made again for, and a call answered by the plan must not. A handle
// of any other field that nothing takes is no step.
func TestAModuleFunctionThatIsAHandleIsAStepWhetherOrNotItsResultIsTaken(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)

	hook := newReadHook("fn", ws)
	h.function(hook, "fn", func(ctx context.Context) AnyResult {
		req := h.ambientHandle(ctx, "ctor", true)
		req.ReadMetadata.PlanHook = newReadHook("ctor")
		h.callWith2(ctx, req)
		return nil
	})
	plan := h.onlyPlan(hook)
	require.Len(t, plan.Steps, 1)
	require.Equal(t, "ctor", plan.Steps[0].Field)
	require.False(t, plan.Steps[0].Frontier, "a handle has no answer")
	require.Equal(t, ReadStepRef{Kind: ReadRefRoot}, plan.Steps[0].Receiver)
}

// callWith2 is a call of an object, whose resolver returns an object that
// holds nothing.
func (h *collectorTest) callWith2(ctx context.Context, req *CallRequest) AnyResult {
	h.t.Helper()
	res, err := h.callWith(ctx, req, func(context.Context) (AnyResult, error) {
		return cacheTestObjectResult(h.t, h.srv, req.ResultCall, 5, nil), nil
	})
	require.NoError(h.t, err)
	return res
}

// A field of a handle that the implementation fixes is read as a value derived
// from the handle: the plan makes the call again at the other commit and
// compares nothing of what it returns, and the value carries nothing of the
// commit, so a function that returns it has a record. What it read of the
// commit from outside its inputs is covered.
func TestAFieldTheImplementationFixesIsADerivationFromAHandle(t *testing.T) {
	t.Parallel()
	static := func(h *collectorTest, ctx context.Context, cur AnyResult) AnyResult {
		req := object(h.request("source", cur))
		req.ReadMetadata.StaticImplementationField = true
		planning, marks := planningReadMarks(ctx)
		MarkAmbientRevision(planning)
		req.readMarks = marks
		return h.callWith2(ctx, req)
	}

	t.Run("a call that takes it is a step that takes its step", func(t *testing.T) {
		t.Parallel()
		h := newCollectorTest(t)
		ws := h.published("ws", 1)
		hook := newReadHook("fn", ws)
		child := newReadHook("child")
		h.function(hook, "fn", func(ctx context.Context) AnyResult {
			cur := h.callWith2(ctx, h.ambientHandle(ctx, "current", true))
			src := static(h, ctx, cur)
			req := h.request("build", nil, h.refArg("source", src))
			req.ReadMetadata.PlanHook = child
			h.call(ctx, req, 9)
			return nil
		})
		plan := h.onlyPlan(hook)
		require.Len(t, plan.Steps, 3)
		require.Equal(t, "current", plan.Steps[0].Field)
		source := plan.Steps[1]
		require.Equal(t, "source", source.Field)
		require.False(t, source.Frontier, "it has no answer")
		require.Equal(t, ReadStepRef{Kind: ReadRefStep, Index: 0}, source.Receiver)
		require.Equal(t, "build", plan.Steps[2].Field)
		require.Equal(t, ReadStepRef{Kind: ReadRefStep, Index: 1}, plan.Steps[2].Args[0].Value, "what takes the value takes its step")
	})

	t.Run("a function that returns it has a record", func(t *testing.T) {
		t.Parallel()
		h := newCollectorTest(t)
		ws := h.published("ws", 1)
		hook := newReadHook("fn", ws)
		h.function(hook, "fn", func(ctx context.Context) AnyResult {
			return static(h, ctx, h.callWith2(ctx, h.ambientHandle(ctx, "current", true)))
		})
		plans, _ := h.plans(hook.base)
		require.Len(t, plans, 1)
		require.Empty(t, plans[0].Steps, "nothing takes the value but the function's caller")
	})
}

// A call that hands a handle through, or says what its own key fixes, is no
// step, and what it took of the commit sets no pin, though it is not cached and
// takes a result that carries it. What a call that says what its own key fixes
// reads of the commit from outside its inputs is covered by that key.
func TestACallThatHandsAHandleThroughIsNoStepAndNoPin(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	hook := newReadHook("fn", ws)
	res := h.function(hook, "fn", func(ctx context.Context) AnyResult {
		req := h.request("id", ws)
		req.DoNotCache = true
		req.ReadMetadata.HandleIdentity = true
		h.call(ctx, req, 9)

		key := sessionKeyed(h.request("currentCall", nil))
		key.ReadMetadata.CallIdentity = true
		planning, marks := planningReadMarks(ctx)
		MarkAmbientRevision(planning)
		key.readMarks = marks
		h.call(ctx, key, 3)

		dir := h.callObject(ctx, handle(h.request("directory", ws, strArg("path", "src"))), 11)
		h.call(ctx, h.request("contents", dir, strArg("path", "a.txt")), 7)
		return nil
	})
	plan := h.onlyPlan(hook)
	require.Len(t, plan.Steps, 2, "the handle, and the read through it")
	require.Equal(t, []sharedResultID{resultID(res)}, h.find(hook.base, plan, h.answer(7)))
}

// What a call that hands a handle through reads of the commit from outside its
// inputs is not covered, and a call that is covered sets a pin when it failed or
// is made by a resolver that is not cached: a declaration is for a call the
// function makes itself, and that returned.
func TestADeclarationCoversOnlyTheCallTheFunctionMakesItself(t *testing.T) {
	t.Parallel()
	read := func(ctx context.Context) { MarkAmbientRevision(ctx) }
	failing := errors.New("the call failed")
	for _, tc := range []struct {
		name string
		call func(h *collectorTest, ctx context.Context, ws AnyResult) error
	}{
		{
			name: "a call that hands a handle through and read the commit",
			call: func(h *collectorTest, ctx context.Context, ws AnyResult) error {
				req := h.request("id", ws)
				req.DoNotCache = true
				req.ReadMetadata.HandleIdentity = true
				_, err := h.callWith(ctx, req, func(ctx context.Context) (AnyResult, error) {
					read(ctx)
					return cacheTestIntResult(req.ResultCall, 9), nil
				})
				return err
			},
		},
		{
			name: "a call that hands a handle through and failed",
			call: func(h *collectorTest, ctx context.Context, ws AnyResult) error {
				req := h.request("id", ws)
				req.DoNotCache = true
				req.ReadMetadata.HandleIdentity = true
				_, err := h.callWith(ctx, req, func(context.Context) (AnyResult, error) { return nil, failing })
				return err
			},
		},
		{
			name: "a call that says what its key fixes, read the commit and failed",
			call: func(h *collectorTest, ctx context.Context, ws AnyResult) error {
				req := sessionKeyed(h.request("currentCall", nil))
				req.ReadMetadata.CallIdentity = true
				_, err := h.callWith(ctx, req, func(ctx context.Context) (AnyResult, error) {
					read(ctx)
					return nil, failing
				})
				return err
			},
		},
		{
			name: "a handle to the commit that failed",
			call: func(h *collectorTest, ctx context.Context, ws AnyResult) error {
				req := object(h.request("current", nil))
				req.ReadMetadata = ReadMetadata{AmbientHandle: true, PassthroughHandle: true}
				_, err := h.callWith(ctx, req, func(context.Context) (AnyResult, error) { return nil, failing })
				return err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newCollectorTest(t)
			ws := h.published("ws", 1)
			hook := newReadHook("fn", ws)
			h.function(hook, "fn", func(ctx context.Context) AnyResult {
				h.call(ctx, h.request("contents", ws, strArg("path", "ok")), 7)
				if err := tc.call(h, ctx, ws); err != nil {
					require.ErrorIs(t, err, failing)
				}
				return nil
			})
			plans, _ := h.plans(hook.base)
			require.Empty(t, plans, "the function has no record")
		})
	}
}

// An ID that names a recipe is not a handle: the recipe of a result of the
// commit names the commit it was made at, which a plan cannot make again. A call
// that hands a handle through and takes or returns one leaves the function no
// record, and one that takes or returns a handle does not.
func TestACallThatTakesOrReturnsARecipeIDLeavesNoRecord(t *testing.T) {
	t.Parallel()
	typ := call.NewType(AnyID{}.Type())
	handleID := call.NewEngineResultID(1, typ)
	recipeID := call.New().Append(AnyID{}.Type(), "somewhere")
	require.True(t, handleID.IsHandle())
	require.False(t, recipeID.IsHandle())

	returning := func(id *call.ID) func(h *collectorTest, ctx context.Context, ws AnyResult) {
		return func(h *collectorTest, ctx context.Context, ws AnyResult) {
			req := h.request("id", ws)
			req.Type = NewResultCallType(AnyID{}.Type())
			req.DoNotCache = true
			req.ReadMetadata.HandleIdentity = true
			res, err := h.callWith(ctx, req, func(context.Context) (AnyResult, error) {
				return NewResultForCall(NewAnyID(id), req.ResultCall)
			})
			require.NoError(h.t, err)
			require.NotNil(h.t, res)
		}
	}
	taking := func(arg func(h *collectorTest, ws AnyResult) *ResultCallArg) func(h *collectorTest, ctx context.Context, ws AnyResult) {
		return func(h *collectorTest, ctx context.Context, ws AnyResult) {
			req := h.request("load", nil, arg(h, ws))
			req.ReadMetadata.HandleIdentity = true
			h.callObject(ctx, req, 5)
		}
	}
	for _, tc := range []struct {
		name   string
		call   func(h *collectorTest, ctx context.Context, ws AnyResult)
		record bool
	}{
		{name: "a handle's ID returned", call: returning(handleID), record: true},
		{name: "a recipe's ID returned", call: returning(recipeID)},
		{
			name:   "a load from the ID of a handle",
			call:   taking(func(h *collectorTest, ws AnyResult) *ResultCallArg { return h.refArg("id", ws) }),
			record: true,
		},
		{
			name: "a load from the ID of a recipe",
			call: taking(func(*collectorTest, AnyResult) *ResultCallArg {
				return &ResultCallArg{Name: "id", Value: &ResultCallLiteral{
					Kind:      ResultCallLiteralKindResultRef,
					ResultRef: &ResultCallRef{Call: cacheTestIntCall("somewhere")},
				}}
			}),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newCollectorTest(t)
			ws := h.published("ws", 1)
			hook := newReadHook("fn", ws)
			h.function(hook, "fn", func(ctx context.Context) AnyResult {
				tc.call(h, ctx, ws)
				return nil
			})
			plans, _ := h.plans(hook.base)
			if !tc.record {
				require.Empty(t, plans, "the function has no record")
				return
			}
			require.Len(t, plans, 1)
			require.Empty(t, plans[0].Steps, "the call is no step")
		})
	}
}

// The ID of an object is a call that hands a handle through, whatever result of
// the function it is called on, and names a recipe when it is asked for one, as
// the client of a function that is given recipe IDs by default does.
func TestTheIDOfAnObjectIsAHandleThroughWhichItsRecipeIsNone(t *testing.T) {
	t.Parallel()
	ctx := cacheTestContext(t.Context())
	cache, err := NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.CloseDiscardingPersistence()) })
	ctx = ContextWithCache(ctx, cache)
	srv := cacheTestObjectResolverServer(t, 1)
	var obj ObjectResult[*cacheTestObject]
	require.NoError(t, srv.Select(ctx, srv.Root(), &obj, Selector{Field: "obj"}))

	byDefault := engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{
		ClientID:              "dagql-test-client",
		SessionID:             "test-session",
		UseRecipeIDsByDefault: true,
	})
	recipe := func(v bool) []NamedInput { return []NamedInput{{Name: "recipe", Value: Boolean(v)}} }
	for _, tc := range []struct {
		name string
		ctx  context.Context
		args []NamedInput
		pins bool
	}{
		{name: "its handle", ctx: ctx},
		{name: "its handle, asked for", ctx: ctx, args: recipe(false)},
		{name: "its recipe, asked for", ctx: ctx, args: recipe(true), pins: true},
		{name: "its recipe, by default", ctx: byDefault, pins: true},
		{name: "its handle, asked for by a client given recipes by default", ctx: byDefault, args: recipe(false)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rc := newReadCollector(&CallRequest{ResultCall: &ResultCall{Field: "fn"}}, "", &ReadPlanCall{BaseSelfDigest: digest.FromString("fn")}, []sharedResultID{resultID(obj)}, nil, nil)
			var id AnyID
			require.NoError(t, srv.Select(ContextWithReadCollector(tc.ctx, rc), obj, &id, Selector{Field: "id", Args: tc.args}))
			require.Empty(t, rc.steps, "the call is no step")
			require.Empty(t, rc.pinned)
			if tc.pins {
				require.Equal(t, ReadUnrecordedRecipeID, rc.narrowed.code)
				require.Equal(t, "CacheTestObject.id", rc.narrowed.call)
			} else {
				require.Empty(t, rc.narrowed, "its handle names the result it is the ID of, which the plan takes from its place")
			}
		})
	}
}

// A result of a frontier read that the function names by an ID is taken from
// the step that returned it, though the cache has an older result of its class
// that no step returned.
func TestAResultNamedByIDIsTakenFromTheStepThatReturnedIt(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	older := h.callClassed(h.ctx, h.request("seeded", nil), 11, "src")
	parent := newReadHook("parent", ws)
	child := newReadHook("child")

	h.function(parent, "parent", func(ctx context.Context) AnyResult {
		dir := h.callClassed(ctx, h.request("directory", ws, strArg("path", "src")), 11, "src")
		require.NotEqual(t, resultID(older), resultID(dir), "the read made a result of its own")
		ref := h.byID(dir)
		require.Equal(t, resultID(dir), resultCallRefID(ref), "its ID is resolved to it, not to the older result of its class")
		req := h.request("lint", nil, refLiteralArg("dir", ref))
		req.ReadMetadata.PlanHook = child
		h.call(ctx, req, 9)
		return nil
	})

	plan := h.onlyPlan(parent)
	require.Len(t, plan.Steps, 2)
	require.Equal(t, "lint", plan.Steps[1].Field)
	require.Equal(t, ReadStepRef{Kind: ReadRefStep, Index: 0}, plan.Steps[1].Args[0].Value)
}

// A call that loads a result from an ID gives the result it returns the place
// in the plan of the result the ID named. If the plan has another place for
// that result already, the function has no record.
func TestACallThatLoadsAResultKeepsThePlaceOfTheResultItsIDNamed(t *testing.T) {
	t.Parallel()
	load := func(h *collectorTest, ctx context.Context, named, returned AnyResult) {
		req := object(h.request("load", nil, refLiteralArg("id", h.byID(named))))
		req.ReadMetadata.HandleIdentity = true
		_, err := h.callWith(ctx, req, func(context.Context) (AnyResult, error) { return returned, nil })
		require.NoError(h.t, err)
	}

	t.Run("a result of the plan is read through what the load returned", func(t *testing.T) {
		t.Parallel()
		h := newCollectorTest(t)
		older := h.callObjectClassed(h.ctx, h.request("seeded", nil), 3, "one class")
		ws := h.callObjectClassed(h.ctx, h.request("ws", nil), 3, "one class")
		require.NotEqual(t, resultID(older), resultID(ws))
		hook := newReadHook("fn", ws)
		h.function(hook, "fn", func(ctx context.Context) AnyResult {
			load(h, ctx, ws, older)
			h.call(ctx, h.request("contents", older, strArg("path", "a")), 7)
			return nil
		})
		plan := h.onlyPlan(hook)
		require.Len(t, plan.Steps, 1)
		require.Equal(t, ReadStepRef{Kind: ReadRefSlot, Index: 0}, plan.Steps[0].Receiver)
	})

	t.Run("a result that has another place", func(t *testing.T) {
		t.Parallel()
		h := newCollectorTest(t)
		older := h.callObjectClassed(h.ctx, h.request("seeded", nil), 3, "one class")
		ws := h.callObjectClassed(h.ctx, h.request("ws", nil), 3, "one class")
		hook := newReadHook("fn", ws)
		h.function(hook, "fn", func(ctx context.Context) AnyResult {
			// a read that returned the older result
			req := h.request("directory", ws, strArg("path", "src"))
			_, err := h.callWith(ctx, req, func(context.Context) (AnyResult, error) { return older, nil })
			require.NoError(t, err)
			load(h, ctx, ws, older)
			return nil
		})
		plans, _ := h.plans(hook.base)
		require.Empty(t, plans, "the function has no record")
	})
}

// Two inputs of the call that carry the commit must not be one entry of the
// cache, nor must a slot be an input that carries nothing of it: a read
// through one would be recorded as a read through the other, and answer for a
// call that has two.
func TestCallsWhoseInputsAreOneEntryLeaveNoRecord(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		hook func(ws AnyResult) *readHook
	}{
		{
			name: "two slots",
			hook: func(ws AnyResult) *readHook { return newReadHook("fn", ws, ws) },
		},
		{
			name: "a slot that is an input",
			hook: func(ws AnyResult) *readHook {
				hook := newReadHook("fn", ws)
				hook.nonRev = []ReadPlanInput{{Result: ws}}
				return hook
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newCollectorTest(t)
			ws := h.published("ws", 1)
			hook := tc.hook(ws)
			h.function(hook, "fn", func(ctx context.Context) AnyResult {
				h.call(ctx, h.request("contents", ws, strArg("path", "a")), 7)
				return nil
			})
			plans, _ := h.plans(hook.base)
			require.Empty(t, plans, "the function has no record")
		})
	}

	t.Run("two inputs that are not slots", func(t *testing.T) {
		t.Parallel()
		h := newCollectorTest(t)
		ws := h.published("ws", 1)
		other := h.published("other", 2)
		hook := newReadHook("fn", ws)
		hook.nonRev = []ReadPlanInput{{Result: other}, {Result: other}}
		h.function(hook, "fn", func(ctx context.Context) AnyResult {
			h.call(ctx, h.request("contents", ws, strArg("path", "a")), 7)
			return nil
		})
		require.Len(t, h.onlyPlan(hook).Steps, 1, "inputs are compared by what they are, so one entry for two is no hazard")
	})
}

// A function is given each input of its call by the ID the caller wrote, which
// the cache resolved to a result when the call was made and may resolve to
// another when the function passes the ID back, as what can be served changes.
// The number the ID named stands for the slot the call's reference resolved
// to, so the function's reads are found by it either way.
func TestTheNumberAnIDNamedStandsForTheSlotOfTheCallItWasResolvedTo(t *testing.T) {
	t.Parallel()
	// again is a result of the class of the one the ID resolved to, which an
	// ID of the named result resolves to when the function passes it back
	passedBack := func(named, again AnyResult) *ResultCallRef {
		return &ResultCallRef{ResultID: uint64(resultID(again)), shared: again.cacheSharedResult(), named: resultID(named)}
	}

	t.Run("a slot", func(t *testing.T) {
		t.Parallel()
		h := newCollectorTest(t)
		older := h.callObjectClassed(h.ctx, h.request("seeded", nil), 3, "one class")
		ws := h.callObjectClassed(h.ctx, h.request("ws", nil), 3, "one class")
		again := h.callObjectClassed(h.ctx, h.request("again", nil), 3, "one class")
		require.NotEqual(t, resultID(older), resultID(ws))

		hook := newReadHook("fn", older)
		// the session can't be served ws, so the call's own reference resolved
		// its ID to older
		requireSessionResource(h.c, ws, "a resource the session lacks")
		h.function(hook, "fn", func(ctx context.Context) AnyResult {
			req := h.request("contents", again, strArg("path", "a"))
			req.Receiver = passedBack(ws, again)
			h.call(ctx, req, 7)
			return nil
		}, refLiteralArg("in", h.byID(ws)))
		plan := h.onlyPlan(hook)
		require.Len(t, plan.Steps, 1, "the read through what the ID named")
		require.Equal(t, ReadStepRef{Kind: ReadRefSlot, Index: 0}, plan.Steps[0].Receiver)
	})

	t.Run("a number that is another slot", func(t *testing.T) {
		t.Parallel()
		h := newCollectorTest(t)
		a := h.published("a", 1)
		b := h.published("b", 2)
		req := h.request("fn", nil)
		call := &ReadPlanCall{BaseSelfDigest: digest.FromString("fn")}
		rc := newReadCollector(req, "", call, []sharedResultID{resultID(a), resultID(b)}, nil, nil)
		require.NotNil(t, rc)
		require.False(t, rc.nameAs(resultID(b), resultID(a)), "a number that is a slot already stands for no other")
		require.True(t, rc.nameAs(resultID(a), resultID(a)), "a result is named by itself")
		require.True(t, rc.nameAs(sharedResultID(1<<40), resultID(a)))
		require.Equal(t, rc.refs[resultID(a)], rc.refs[sharedResultID(1<<40)])
	})
}

// A hook that gives the inputs of a call as slots and inputs takes the result
// each reference names, and never one standing in for its number: a later load
// can differ from the one the reference was made with, and the collector finds
// a slot by the number of that reference.
func TestAHookTakesTheResultAReferenceNamesAndNotThePickOfItsClass(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	older := h.callObjectClassed(h.ctx, h.request("seeded", nil), 3, "one class")
	newer := h.callObjectClassed(h.ctx, h.request("newer", nil), 3, "one class")
	require.NotEqual(t, resultID(older), resultID(newer))
	require.Equal(t, resultID(newer), resultCallRefID(h.byID(newer)), "an ID of a result resolves to it")

	ref, err := resultCallRefFromResult(h.ctx, newer)
	require.NoError(t, err)
	got, err := ResultOfRef(cacheTestContext(h.ctx), h.srv, ref)
	require.NoError(t, err)
	require.Equal(t, resultID(newer), resultID(got), "the result the reference names")

	// Where the session can't be served the named result, a load takes one of
	// its class, and the hook's takes none.
	requireSessionResource(h.c, newer, "a resource the session lacks")
	require.Equal(t, resultID(older), resultCallRefID(h.byID(newer)))
	_, err = ResultOfRef(cacheTestContext(h.ctx), h.srv, ref)
	require.ErrorContains(t, err, "has not bound the session resources")

	_, err = ResultOfRef(cacheTestContext(h.ctx), h.srv, &ResultCallRef{Call: cacheTestIntCall("inline")})
	require.Error(t, err, "a reference that names no result of the cache")
}

// What the hook of a module function selects to plan its call is the cache's
// own work, and no read of the function that makes the call: the calls it
// makes while planning are not steps of that function's plan.
func TestWhatTheHookOfACallSelectsIsNoReadOfTheFunctionAboveIt(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	parent := newReadHook("parent", ws)
	child := newReadHook("child")
	child.prepareWith = func(ctx context.Context, _ *CallRequest) (*ReadPlanCall, error) {
		h.call(ctx, h.request("hook-read", ws, strArg("path", "x")), 5)
		return &ReadPlanCall{BaseSelfDigest: child.base}, nil
	}
	h.function(parent, "parent", func(ctx context.Context) AnyResult {
		req := h.request("child", nil)
		req.ReadMetadata.PlanHook = child
		h.call(ctx, req, 9)
		return nil
	})
	plan := h.onlyPlan(parent)
	require.Len(t, plan.Steps, 1, "the function's call of the child, and nothing the hook selected")
	require.Equal(t, "child", plan.Steps[0].Field)
}

// What work reads of the commit when no function's record covers it is checked
// by a collector of its own, which accepts a read of what the implementation
// fixes and of the workspace lock, and nothing else of the commit.
func TestAStaticReadCheckAcceptsOnlyWhatTheImplementationFixesAndTheWorkspaceLock(t *testing.T) {
	t.Parallel()
	// current is the handle to the commit the work runs at, and source a field
	// of it that the implementation fixes.
	current := func(h *collectorTest, ctx context.Context) AnyResult {
		return h.callWith2(ctx, h.ambientHandle(ctx, "current", true))
	}
	source := func(h *collectorTest, ctx context.Context, cur AnyResult) AnyResult {
		req := object(h.request("source", cur))
		req.ReadMetadata.StaticImplementationField = true
		planning, marks := planningReadMarks(ctx)
		MarkAmbientRevision(planning)
		req.readMarks = marks
		return h.callWith2(ctx, req)
	}
	// built is what the work returns, made from results it took.
	built := func(h *collectorTest, ctx context.Context, from AnyResult) AnyResult {
		return h.callObject(ctx, h.request("build", nil, h.refArg("from", from)), 3)
	}

	for _, tc := range []struct {
		name string
		// work makes the calls the work makes, and returns its result.
		work func(h *collectorTest, ctx context.Context, other AnyResult) AnyResult
		want bool
	}{
		{
			name: "nothing of the commit",
			work: func(h *collectorTest, ctx context.Context, _ AnyResult) AnyResult {
				return h.callObject(ctx, h.request("build", nil), 3)
			},
			want: true,
		},
		{
			name: "a field the implementation fixes",
			work: func(h *collectorTest, ctx context.Context, _ AnyResult) AnyResult {
				return built(h, ctx, source(h, ctx, current(h, ctx)))
			},
			want: true,
		},
		{
			name: "a field the implementation fixes and the workspace lock",
			work: func(h *collectorTest, ctx context.Context, other AnyResult) AnyResult {
				src := source(h, ctx, current(h, ctx))
				h.lockLookup(ctx, "from", other)
				h.lockLookup(ctx, "again", other)
				return built(h, ctx, src)
			},
			want: true,
		},
		{
			name: "what the engine reads for itself, without read state",
			work: func(h *collectorTest, ctx context.Context, _ AnyResult) AnyResult {
				cur := current(h, ctx)
				// the call a read of the member's would be, made by the engine
				h.callObject(WithoutReadState(ctx), h.request("gitRef", cur), 4)
				return built(h, ctx, source(h, ctx, cur))
			},
			want: true,
		},
		{
			name: "a field the implementation does not fix",
			work: func(h *collectorTest, ctx context.Context, _ AnyResult) AnyResult {
				cur := current(h, ctx)
				ref := h.callObject(ctx, h.request("gitRef", cur), 4)
				return built(h, ctx, ref)
			},
		},
		{
			name: "a result that carries the commit",
			work: func(h *collectorTest, ctx context.Context, _ AnyResult) AnyResult {
				return current(h, ctx)
			},
		},
		{
			name: "a call of a module function",
			work: func(h *collectorTest, ctx context.Context, _ AnyResult) AnyResult {
				req := h.request("child", nil)
				req.ReadMetadata.PlanHook = newReadHook("child")
				h.call(ctx, req, 9)
				return h.callObject(ctx, h.request("build", nil), 3)
			},
		},
		{
			name: "a call that changes what the client is served",
			work: func(h *collectorTest, ctx context.Context, _ AnyResult) AnyResult {
				h.effect(ctx, "a", digest.FromString("served:a").String(), nil)
				return h.callObject(ctx, h.request("build", nil), 3)
			},
		},
		{
			name: "a read of the commit from outside a call's inputs",
			work: func(h *collectorTest, ctx context.Context, other AnyResult) AnyResult {
				h.lockLookup(ctx, "from", other, MarkAmbientRevision)
				return h.callObject(ctx, h.request("build", nil), 3)
			},
		},
		{
			name: "a read that no plan can check",
			work: func(h *collectorTest, ctx context.Context, other AnyResult) AnyResult {
				h.lockLookup(ctx, "from", other, MarkUncheckableRead)
				return h.callObject(ctx, h.request("build", nil), 3)
			},
		},
		{
			name: "a call that declined reuse of its result",
			work: func(h *collectorTest, ctx context.Context, _ AnyResult) AnyResult {
				req := h.request("asks", nil)
				_, err := h.callWith(ctx, req, func(ctx context.Context) (AnyResult, error) {
					DeclineReuse(ctx)
					return cacheTestIntResult(req.ResultCall, 1), nil
				})
				require.NoError(h.t, err)
				return h.callObject(ctx, h.request("build", nil), 3)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newCollectorTest(t)
			other := h.published("other", 2)
			ctx, check := WithStaticReadCheck(h.ctx, "Query._moduleEntrypointRuntime")
			returned := tc.work(h, ctx, other)
			require.Equal(t, tc.want, check.OnlyStaticAndWorkspaceLock(returned))
		})
	}
}

// A plan reads the world again only where it makes a call again: by one that is declared to
// be (ReadMetadata.Repeatable), and by a handle to the commit, which reads where its client is.
// A function that read the world by another call has no record, though the call is a step
// of its plan: a derivation from an input that no commit changes, or a call that takes the
// commit. Where the call was made already, the plan would be answered with what the first
// read.
func TestAReadOfTheWorldThatNoStepMakesAgainLeavesNoRecord(t *testing.T) {
	t.Parallel()
	const fromInput, fromCommit, fromNothing = "input", "commit", ""
	for name, tc := range map[string]struct {
		receiver string
		meta     ReadMetadata
		read     func(context.Context)
		recorded bool
	}{
		"a derivation":                       {fromInput, ReadMetadata{}, MarkExternalRead, false},
		"a derivation that reads nothing":    {fromInput, ReadMetadata{}, func(context.Context) {}, true},
		"a read that is made again":          {fromInput, ReadMetadata{Repeatable: true}, MarkExternalRead, true},
		"a call that takes the commit":       {fromCommit, ReadMetadata{}, MarkExternalRead, false},
		"one that is made again":             {fromCommit, ReadMetadata{Repeatable: true}, MarkExternalRead, true},
		"a handle through the commit":        {fromCommit, ReadMetadata{PassthroughHandle: true}, MarkExternalRead, false},
		"a handle that is made again":        {fromCommit, ReadMetadata{PassthroughHandle: true, Repeatable: true}, MarkExternalRead, true},
		"a handle to the client's workspace": {fromNothing, ReadMetadata{AmbientHandle: true}, MarkBindingRead, true},
		"one that reads more than where that is": {fromNothing, ReadMetadata{AmbientHandle: true}, func(ctx context.Context) {
			MarkBindingRead(ctx)
			MarkExternalRead(ctx)
		}, false},
	} {
		for _, times := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s, %d times", name, times), func(t *testing.T) {
				t.Parallel()
				h := newCollectorTest(t)
				receivers := map[string]AnyResult{fromCommit: h.published("ws", 1), fromInput: h.published("input", 2), fromNothing: nil}
				hook := newReadHook("fn", receivers[fromCommit])
				hook.nonRev = []ReadPlanInput{{Result: receivers[fromInput]}}

				_, decided := h.functionDecided(hook, "fn", func(ctx context.Context) AnyResult {
					for range times {
						req := h.request("tree", receivers[tc.receiver])
						object(req)
						req.ReadMetadata = tc.meta
						tree, err := h.callWith(ctx, req, func(ctx context.Context) (AnyResult, error) {
							tc.read(ctx)
							return cacheTestObjectResult(t, h.srv, req.ResultCall, 3, nil), nil
						})
						require.NoError(t, err)
						h.call(ctx, h.request("contents", tree), 7)
					}
					return nil
				})
				if tc.recorded {
					require.Empty(t, decided.ReadUnrecorded, decided.ReadUnrecordedCall)
					h.onlyPlan(hook)
					return
				}
				require.Equal(t, ReadUnrecordedWorldRead, decided.ReadUnrecorded)
				require.Contains(t, decided.ReadUnrecordedCall, "tree")
			})
		}
	}
}
