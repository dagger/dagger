package dagql

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// effect is a call of a field that changes what the client is served, as
// Query.serveModule does: it is not cached, its resolver reads the commit the
// function runs at and reports what it did, and it returns no result of the
// cache.
func (h *collectorTest) effect(ctx context.Context, name, answer string, resolve func(context.Context)) {
	h.t.Helper()
	req := h.request("serve", nil, strArg("name", name))
	req.ReadMetadata = ReadMetadata{ClientEffect: true}
	req.DoNotCache = true
	_, err := h.callWith(ctx, req, func(ctx context.Context) (AnyResult, error) {
		MarkAmbientRevision(ctx)
		if resolve != nil {
			resolve(ctx)
		}
		NoteReadAnswer(ctx, answer)
		return cacheTestIntResult(req.ResultCall, 0), nil
	})
	require.NoError(h.t, err)
}

// A call that changes what the client is served is made again after the reads that the
// function made before it, which can be why it was made, whatever it read itself, and
// before the calls that followed. One of those can be of what it served, and takes no
// result of its that would have the plan make it later.
func TestAClientEffectIsMadeAgainWhereTheFunctionMadeIt(t *testing.T) {
	t.Parallel()
	for name, reads := range map[string]func(context.Context){
		"it read the commit": nil,
		"it read the lock":   MarkWorkspaceLockRead,
		"it read the world": func(ctx context.Context) {
			MarkExternalRead(ctx)
			MarkWorkspaceLockRead(ctx)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newCollectorTest(t)
			ws := h.published("ws", 1)
			var asked atomic.Int32
			hook := lockHook("fn", ws, &asked, func(context.Context) (string, error) { return "lock", nil })
			_, decided := h.functionDecided(hook, "fn", func(ctx context.Context) AnyResult {
				for i := range 5 {
					h.call(ctx, h.request("before", ws, strArg("name", fmt.Sprint(i))), 2+i)
				}
				h.effect(ctx, "a", digest.FromString("served:a").String(), reads)
				for i := range 5 {
					h.call(ctx, h.request("ofWhatIsServed", ws, strArg("name", fmt.Sprint(i))), 8+i)
				}
				return nil
			})
			require.Empty(t, decided.ReadUnrecorded, decided.ReadUnrecordedCall)
			var fields []string
			for _, step := range h.onlyPlan(hook).Steps {
				if step.Kind == ReadStepCall {
					fields = append(fields, step.Field)
				}
			}
			want := slices.Concat(slices.Repeat([]string{"before"}, 5), []string{"serve"}, slices.Repeat([]string{"ofWhatIsServed"}, 5))
			require.Equal(t, want, fields)
		})
	}
}

// A call that was made before one that changes what the client is served, and returned
// after that one was made, can be of what it served: the plan makes it again later.
func TestACallThatHadNotReturnedIsMadeAgainAfterTheClientEffect(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	hook := newReadHook("fn", ws)
	h.function(hook, "fn", func(ctx context.Context) AnyResult {
		started, finish := make(chan struct{}), make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			req := h.request("read", ws)
			_, err := h.callWith(ctx, req, func(context.Context) (AnyResult, error) {
				close(started)
				<-finish
				return cacheTestIntResult(req.ResultCall, 7), nil
			})
			assert.NoError(t, err)
		})
		<-started
		h.effect(ctx, "a", digest.FromString("served:a").String(), func(context.Context) {
			close(finish)
			wg.Wait()
		})
		return nil
	})
	steps := h.onlyPlan(hook).Steps
	require.Len(t, steps, 2)
	require.Equal(t, "serve", steps[0].Field)
	require.Equal(t, "read", steps[1].Field)
}

// A call that changes what the client is served is a step with the answer its
// resolver reported, whatever it read of the commit and although it is not
// cached and returns no result of the cache. A call that reports no answer has
// nothing a plan can compare, so the function has no record.
func TestAClientEffectIsAStepWithTheAnswerItsResolverReported(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	served := digest.FromString("served:a").String()

	hook := newReadHook("fn", ws)
	res, decided := h.functionDecided(hook, "fn", func(ctx context.Context) AnyResult {
		h.effect(ctx, "a", served, nil)
		h.call(ctx, h.request("read", ws, strArg("path", "p")), 7)
		return nil
	})
	require.Empty(t, decided.ReadUnrecorded, "what the call read of the commit is covered by the step")
	plan := h.onlyPlan(hook)
	require.Len(t, plan.Steps, 2)
	effect, read := plan.Steps[0], plan.Steps[1]
	require.Equal(t, "serve", effect.Field)
	require.True(t, effect.Frontier)
	require.Equal(t, ReadStepRef{Kind: ReadRefRoot}, effect.Receiver)
	require.Equal(t, "read", read.Field)
	require.Equal(t, []sharedResultID{resultID(res)}, h.find(hook.base, plan, served, h.answer(7)), "the record holds the answer the resolver reported")

	// no answer is no record
	silent := newReadHook("silent", ws)
	_, decided = h.functionDecided(silent, "silent", func(ctx context.Context) AnyResult {
		h.effect(ctx, "a", "", nil)
		return nil
	})
	require.Equal(t, ReadUnrecordedUnkeepableAnswer, decided.ReadUnrecorded)
	require.Equal(t, "serve", decided.ReadUnrecordedCall)
	plans, _ := h.plans(silent.base)
	require.Empty(t, plans)

	// what no step can make again is not covered by the declaration
	uncheckable := newReadHook("uncheckable", ws)
	_, decided = h.functionDecided(uncheckable, "uncheckable", func(ctx context.Context) AnyResult {
		h.effect(ctx, "a", served, MarkUncheckableRead)
		return nil
	})
	require.Equal(t, ReadUnrecordedUncheckableRead, decided.ReadUnrecorded)
	require.Equal(t, "serve", decided.ReadUnrecordedCall)

	// the same call of a field that declares nothing is a read of the commit
	// that nothing covers
	undeclared := newReadHook("undeclared", ws)
	_, decided = h.functionDecided(undeclared, "undeclared", func(ctx context.Context) AnyResult {
		req := h.request("serve", nil, strArg("name", "a"))
		req.DoNotCache = true
		_, err := h.callWith(ctx, req, func(ctx context.Context) (AnyResult, error) {
			MarkAmbientRevision(ctx)
			NoteReadAnswer(ctx, served)
			return cacheTestIntResult(req.ResultCall, 0), nil
		})
		require.NoError(t, err)
		return nil
	})
	require.Equal(t, ReadUnrecordedAmbientRevision, decided.ReadUnrecorded)
}

// The calls the resolver of such a call makes are the resolver's own work, and
// no step of the function's plan: one that takes a result that carries the
// commit does not pin the function as a call made by an uncached resolver does.
func TestTheCallsAClientEffectMakesAreNoStepsAndPinNothing(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	served := digest.FromString("served:a").String()

	hook := newReadHook("fn", ws)
	_, decided := h.functionDecided(hook, "fn", func(ctx context.Context) AnyResult {
		h.effect(ctx, "a", served, func(ctx context.Context) {
			h.call(ctx, handle(h.request("source", ws, strArg("path", "x"))), 3)
		})
		h.call(ctx, h.request("read", ws, strArg("path", "p")), 7)
		return nil
	})
	require.Empty(t, decided.ReadUnrecorded)
	plan := h.onlyPlan(hook)
	var fields []string
	for _, step := range plan.Steps {
		fields = append(fields, step.Field)
	}
	require.Equal(t, []string{"serve", "read"}, fields, "what the resolver selected is no step")

	// a call of the field that a resolver which is not cached makes is no
	// step of the function: what it read of the commit is a read nothing
	// covers
	hook = newReadHook("nested", ws)
	_, decided = h.functionDecided(hook, "nested", func(ctx context.Context) AnyResult {
		req := h.request("outer", nil)
		req.DoNotCache = true
		_, err := h.callWith(ctx, req, func(ctx context.Context) (AnyResult, error) {
			h.effect(ctx, "a", served, nil)
			return cacheTestIntResult(req.ResultCall, 0), nil
		})
		require.NoError(t, err)
		return nil
	})
	require.Equal(t, ReadUnrecordedAmbientRevision, decided.ReadUnrecorded)
	require.Equal(t, "serve", decided.ReadUnrecordedCall)
}

// The steps that change what the client is served, where the function made them together,
// and those that follow them, are each made again in an order that doesn't depend on that
// of the function's calls, so that one set of reads is one plan.
func TestClientEffectsMadeTogetherAreMadeAgainInAnOrderThatDoesNotDependOnTheCalls(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	answer := func(name string) string { return digest.FromString("served:" + name).String() }

	const reads = 12
	hook := newReadHook("fn", ws)
	run := func(tag, first, second string, order func(i int) int) {
		h.function(hook, "fn", func(ctx context.Context) AnyResult {
			h.effect(ctx, first, answer(first), func(context.Context) {
				h.effect(ctx, second, answer(second), nil)
			})
			for i := range reads {
				h.call(ctx, h.request(fmt.Sprintf("r%d", order(i)), ws), order(i))
			}
			return nil
		}, strArg("tag", tag))
	}
	run("one", "a", "b", func(i int) int { return i })
	run("two", "b", "a", func(i int) int { return reads - 1 - i })

	plans, terms := h.plans(hook.base)
	require.Len(t, plans, 1, "the same reads, whatever order the calls were made in")
	require.Equal(t, []int{2}, terms)
	steps := plans[0].Steps
	require.Len(t, steps, 2+reads)
	for i, step := range steps {
		require.Equal(t, i < 2, step.Field == "serve", "step %d is %s", i, step.Field)
		require.Equal(t, i > 2, step.WithPrevious, "step %d is %s: each that serves is made by itself", i, step.Field)
	}
}

// A call that changes what the client is served, made after another had returned, is made
// again after it: the function makes no other call where the first one fails.
func TestClientEffectsMadeInTurnAreMadeAgainInTurn(t *testing.T) {
	t.Parallel()
	for _, names := range [][]string{{"a", "b", "c"}, {"c", "b", "a"}, {"b", "c", "a"}} {
		h := newCollectorTest(t)
		hook := newReadHook("fn", h.published("ws", 1))
		h.function(hook, "fn", func(ctx context.Context) AnyResult {
			for _, name := range names {
				h.effect(ctx, name, digest.FromString("served:"+name).String(), nil)
			}
			return nil
		})
		var served []string
		for _, step := range h.onlyPlan(hook).Steps {
			require.Len(t, step.Args, 1)
			served = append(served, step.Args[0].Value.Lit.StringValue)
		}
		require.Equal(t, names, served)
	}
}

// A call that changes what the client is served, made inside the resolver of a
// call that is not cached or is keyed to its session, is a read of the commit
// of that resolver's call, as a handle to the commit is.
func TestAClientEffectInsideAResolverMarksTheCallThatMadeIt(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	answer := digest.FromString("served:a").String()
	for _, declared := range []bool{false, true} {
		marks := &readMarks{}
		ctx := withReadState(h.ctx, readState{marks: marks})
		req := h.request("serve", nil, strArg("name", "a"))
		req.ReadMetadata = ReadMetadata{ClientEffect: declared}
		req.DoNotCache = true
		_, err := h.callWith(ctx, req, func(ctx context.Context) (AnyResult, error) {
			NoteReadAnswer(ctx, answer)
			return cacheTestIntResult(req.ResultCall, 0), nil
		})
		require.NoError(t, err)
		require.Equal(t, declared, marks.load().bits&readMarkAmbientRevision != 0, "declared: %v", declared)
	}
}

// The answer a resolver reports is kept on the marks of the call it runs under,
// which an enclosing call's are not, and a resolver under no call that wants
// it can tell.
func TestTheAnswerAResolverReportsIsNotTheEnclosingCalls(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	require.False(t, WantsReadAnswer(ctx))
	NoteReadAnswer(ctx, "ignored")

	outer, inner := &readMarks{}, &readMarks{}
	withOuter := withReadState(ctx, readState{marks: outer})
	require.True(t, WantsReadAnswer(withOuter))
	NoteReadAnswer(withInner(withOuter, inner), "inner")
	require.Equal(t, "inner", inner.answer())
	require.Empty(t, outer.answer())

	NoteReadAnswer(withOuter, "")
	require.Empty(t, outer.answer(), "an empty answer is none")
	NoteReadAnswer(withOuter, "one")
	NoteReadAnswer(withOuter, "two")
	require.Equal(t, "two", outer.answer(), "the last answer is the call's")
}

func withInner(ctx context.Context, marks *readMarks) context.Context {
	return withReadState(ctx, readState{marks: marks})
}

// servedModules is what the steps of one plan have served, as the modules a
// client is served: a plan that is made again starts with none.
type servedModules struct {
	mu    sync.Mutex
	names map[string]bool
}

type servedKey struct{}

func (s *servedModules) add(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.names == nil {
		s.names = map[string]bool{}
	}
	s.names[name] = true
}

func (s *servedModules) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.names)
}

// effectWorld is the serve world with a field that serves a module, a function
// of the served module that only the schema a client has once it is served
// holds, and a function that serves it and calls it. What a module serves is a
// version of it that each commit has.
type effectWorld struct {
	*serveWorld
	// served is the schema once the module is served.
	served *Server

	mu       sync.Mutex
	versions map[int]int

	// serves and siblings are how many times a module was served and the
	// function of the served module ran, and contexts how many plans were
	// made again.
	serves, siblings, contexts atomic.Int32
	// silent is whether the call that serves reports no answer.
	silent atomic.Bool
}

// effectHook is the hook of the functions of an effectWorld. A plan that is
// made again starts with no module served, and is served the schema that holds
// what its steps have served.
type effectHook struct {
	w     *effectWorld
	inner *serveHook
	base  digest.Digest
}

func (h *effectHook) Prepare(ctx context.Context, req *CallRequest) (*ReadPlanCall, error) {
	call := &ReadPlanCall{BaseSelfDigest: h.base}
	if h.inner != nil {
		var err error
		if call, err = h.inner.Prepare(ctx, req); err != nil {
			return nil, err
		}
	}
	inner := call.Context
	call.Context = func(ctx context.Context) context.Context {
		h.w.contexts.Add(1)
		if inner != nil {
			ctx = inner(ctx)
		}
		return context.WithValue(ctx, servedKey{}, &servedModules{})
	}
	call.Server = func(ctx context.Context) (*Server, error) {
		if set, ok := ctx.Value(servedKey{}).(*servedModules); ok && set.count() > 0 {
			return h.w.served, nil
		}
		return h.w.srv, nil
	}
	return call, nil
}

func (h *effectHook) Returned(context.Context, AnyResult, func(AnyResult) bool, func(AnyResult) (ReadStepRef, bool)) (ReadReturn, error) {
	return ReadReturn{Reusable: true}, nil
}

func (h *effectHook) Rebind(context.Context, *ReadPlanCall, ReadReturn, AnyResult, func(ReadStepRef) (AnyResult, error)) (AnyResult, error) {
	return nil, fmt.Errorf("the hook rebuilds nothing")
}

func (w *effectWorld) version(commit int) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	if v, ok := w.versions[commit]; ok {
		return v
	}
	return 1
}

func (w *effectWorld) setVersion(commit, version int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.versions[commit] = version
}

func newEffectWorld(t *testing.T) *effectWorld {
	t.Helper()
	w := &effectWorld{serveWorld: newServeWorld(t), served: cacheTestServer(t), versions: map[int]int{}}
	type tagged struct{ Tag string }
	type serveArgs struct{ Name string }

	// serve serves the module, as Query.serveModule does: it is a read of the
	// commit the function runs at, and says what it served.
	serve := NodeFunc("serve", func(ctx context.Context, _ ObjectResult[cacheTestQuery], args serveArgs) (Nullable[Int], error) {
		w.serves.Add(1)
		MarkAmbientRevision(ctx)
		commit, ok := ctx.Value(activeCommit{}).(int)
		if !ok {
			return Nullable[Int]{}, fmt.Errorf("no commit is active")
		}
		set, ok := ctx.Value(servedKey{}).(*servedModules)
		if !ok {
			return Nullable[Int]{}, fmt.Errorf("no client is served")
		}
		set.add(args.Name)
		if !w.silent.Load() {
			NoteReadAnswer(ctx, digest.FromString(fmt.Sprintf("serve:%s:%d", args.Name, w.version(commit))).String())
		}
		return Null[Int](), nil
	}).ClientEffect()
	serve.Spec.DoNotCache = "serving a module changes the client"
	Fields[cacheTestQuery]{serve}.Install(w.srv)

	// sibling is a function of the module that is served: no schema but the
	// served one has it
	sibling := NodeFunc("sibling", func(context.Context, ObjectResult[cacheTestQuery], tagged) (Int, error) {
		return NewInt(int(w.siblings.Add(1)) * 10), nil
	})
	sibling.Spec.ReadMetadata.PlanHook = &effectHook{w: w, base: digest.FromString("sibling")}
	Fields[cacheTestQuery]{sibling}.Install(w.served)

	// fnServes serves the module and calls its function when the file mode is
	// 1, and reads the file a
	fnServes := NodeFunc("fnServes", func(ctx context.Context, self ObjectResult[*cacheTestObject], args tagged) (Int, error) {
		run := int(w.fns.Add(1))
		ctx = context.WithValue(ctx, activeCommit{}, self.Self().Value)
		ctx = context.WithValue(ctx, servedKey{}, &servedModules{})
		mode, err := w.readInt(ctx, self, "mode")
		if err != nil {
			return 0, err
		}
		if mode == 1 {
			if _, err := w.srv.Root().Select(ctx, w.srv, Selector{Field: "serve", Args: []NamedInput{{Name: "name", Value: NewString("m")}}}); err != nil {
				return 0, err
			}
			if _, err := w.served.Root().Select(ctx, w.served, Selector{Field: "sibling", Args: []NamedInput{{Name: "tag", Value: NewString(args.Tag)}}}); err != nil {
				return 0, err
			}
		}
		a, err := w.readInt(ctx, self, "a")
		if err != nil {
			return 0, err
		}
		return NewInt(run*1000 + a), nil
	})
	fnServes.Spec.ReadMetadata.PlanHook = &effectHook{w: w, inner: &serveHook{w: w.serveWorld, base: digest.FromString("fnServes")}, base: digest.FromString("fnServes")}
	Fields[*cacheTestObject]{fnServes}.Install(w.srv)
	return w
}

// A plan that serves a module and calls a function of it is made again at
// another commit: the serving is made again, the call is made on the
// schema that holds what was served, and the call is answered from the record
// when the served module is the same one. A module that is another at that
// commit, or a call that says nothing of what it served, leaves the function to
// run.
func TestAPlanThatServesAModuleIsMadeAgainOnTheSchemaThatHoldsIt(t *testing.T) {
	t.Parallel()
	w := newEffectWorld(t)
	for commit := 1; commit <= 4; commit++ {
		w.set(commit, map[string]int{"a": 5, "mode": 1})
	}
	w.setVersion(3, 2)

	first, res := w.value(1, "fnServes", "t")
	require.Equal(t, 1005, first)
	require.False(t, res.HitCache())
	require.EqualValues(t, 1, w.serves.Load())
	require.EqualValues(t, 1, w.siblings.Load())

	// the same module at another commit: the call is answered, the serving was
	// made again, and so was the call of the module's function, on the schema
	// that has it
	second, res := w.value(2, "fnServes", "t")
	require.Equal(t, first, second)
	require.True(t, res.HitCache())
	require.EqualValues(t, 1, w.fns.Load(), "the function did not run")
	require.EqualValues(t, 2, w.serves.Load(), "the serving was made again")
	require.EqualValues(t, 1, w.siblings.Load(), "the function of the served module is answered by the cache")

	// another module at that commit: what it served is not what the plan
	// recorded
	third, res := w.value(3, "fnServes", "t")
	require.Equal(t, 2005, third)
	require.False(t, res.HitCache())
	require.EqualValues(t, 2, w.fns.Load())

	// the file that the function read first says to serve nothing: nothing is
	// served to find out
	w.set(5, map[string]int{"a": 5, "mode": 2})
	serves := w.serves.Load()
	unserved, res := w.value(5, "fnServes", "t")
	require.Equal(t, 3005, unserved)
	require.False(t, res.HitCache())
	require.Equal(t, serves, w.serves.Load(), "the plan was made again up to the read before the serving")

	// a call that reports nothing of what it did cannot be compared
	w.silent.Store(true)
	fourth, res := w.value(4, "fnServes", "t")
	require.Equal(t, 4005, fourth)
	require.False(t, res.HitCache())
	require.EqualValues(t, 4, w.fns.Load())
}

// Each plan of a call is made again as the module of the call sees it as it
// starts: what the steps of one plan served is not served to the next.
func TestEachPlanIsMadeAgainWithNothingServedByThePlansBeforeIt(t *testing.T) {
	t.Parallel()
	w := newEffectWorld(t)
	w.set(1, map[string]int{"a": 5, "mode": 1})
	w.set(2, map[string]int{"a": 5, "mode": 2})
	w.set(3, map[string]int{"a": 5, "mode": 1})

	// two plans: one that serves, and one that does not
	w.value(1, "fnServes", "t")
	w.value(2, "fnServes", "t")
	plans, _ := w.plans(digest.FromString("fnServes"))
	require.Len(t, plans, 2)

	before := w.contexts.Load()
	_, res := w.value(3, "fnServes", "t")
	require.True(t, res.HitCache(), "the plan that serves answers the call")
	require.EqualValues(t, 2, w.contexts.Load()-before, "the plan checked before it was made again with a context of its own")
}

// A step that changes what the client is served is made again with the answer
// its call reports, and a call that reports none is no step that can be made
// again, whatever the answer of its result would be.
func TestAClientEffectStepIsMadeAgainWithTheAnswerItReports(t *testing.T) {
	t.Parallel()
	w := newEffectWorld(t)
	w.set(1, map[string]int{"a": 5, "mode": 1})
	w.value(1, "fnServes", "t")
	plan := w.onlyPlan(&readHook{base: digest.FromString("fnServes")})
	at := slices.IndexFunc(plan.Steps, func(step ReadStep) bool { return step.Field == "serve" })
	require.GreaterOrEqual(t, at, 0)
	step := plan.Steps[at]

	call := &ReadPlanCall{
		Server: func(context.Context) (*Server, error) { return w.srv, nil },
		Context: func(ctx context.Context) context.Context {
			ctx = context.WithValue(ctx, activeCommit{}, 2)
			return context.WithValue(ctx, servedKey{}, &servedModules{})
		},
	}
	results := make([]AnyResult, len(plan.Steps))
	_, tainted, noted, err := w.replay(call).step(call.Context(w.ctx), step, results, false)
	require.NoError(t, err)
	require.False(t, tainted, "the plan compares what the call served")
	require.Equal(t, digest.FromString("serve:m:1").String(), noted)

	w.silent.Store(true)
	_, _, _, err = w.replay(call).step(call.Context(w.ctx), step, results, false) //nolint:dogsled // only the refusal is checked
	require.ErrorContains(t, err, "reported no answer")
}
