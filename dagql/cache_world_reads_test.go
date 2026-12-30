package dagql

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"gotest.tools/v3/assert"
)

// worldReadsTest makes calls of fields that read the world, under runs whose
// reads the test asks for.
type worldReadsTest struct {
	t   *testing.T
	ctx context.Context
	c   *Cache
	srv *Server

	mu  sync.Mutex
	ran map[string]int64
}

// runs is how many times the resolver of the field ran.
func (s *worldReadsTest) runs(field string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ran[field]
}

func (s *worldReadsTest) noteRun(field string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ran[field]++
}

type worldReadsTestArgs struct {
	Live Boolean `default:"false"`
}

func newWorldReadsTest(t *testing.T) *worldReadsTest {
	t.Helper()
	ctx, c, srv := persistedListTestCache(t, filepath.Join(t.TempDir(), "cache.db"))
	s := &worldReadsTest{t: t, ctx: currentEntryTestSession(ctx, c, "session-1"), c: c, srv: srv, ran: map[string]int64{}}

	field := func(name string, work func(context.Context) error) Field[*persistCodecRoot] {
		return Func(name, func(ctx context.Context, _ *persistCodecRoot, _ struct{}) (String, error) {
			s.noteRun(name)
			if work != nil {
				if err := work(ctx); err != nil {
					return "", err
				}
			}
			return String(name), nil
		})
	}
	readsBranch := func(ctx context.Context) error { return s.sel(ctx, "branch") }
	Fields[*persistCodecRoot]{
		// a field like those of a Git repository, which reads the remote
		Func("branch", func(context.Context, *persistCodecRoot, worldReadsTestArgs) (String, error) {
			s.noteRun("branch")
			return "commit", nil
		}).WithInput(PerCallWhen("live", PerClientInput)).World(WorldExternal),
		field("missingBranch", func(context.Context) error { return errors.New("no such branch") }).
			WithInput(PerClientInput).World(WorldExternal),
		field("uncachedConfig", nil).DoNotCache("read on every call").World(WorldExternal),
		field("ownContent", nil).World(WorldExternal),
		field("hostFile", nil).WithInput(PerClientInput).World(WorldUnverifiable),
		field("time", nil).DoNotCache("another answer each time").World(WorldUnverifiable),
		field("everySession", func(ctx context.Context) error { return s.sel(ctx, "time") }).
			WithInput(PerSessionInput).World(WorldUnverifiable),
		field("handle", nil).WithInput(PerCallInput).AmbientHandle(),

		// fields that say nothing
		field("plain", nil),
		field("keyed", nil).WithInput(PerSessionInput),
		field("uncached", nil).DoNotCache("some reason"),
		field("getter", nil).DoNotCacheRead("only reads its receiver"),

		// fields whose resolver calls one that reads the world
		field("wrapper", readsBranch),
		field("inherits", readsBranch).WithInput(PerSessionInput).World(WorldInherited),
		field("inheritsAlone", func(ctx context.Context) error { return s.sel(ctx, "alone") }).
			WithInput(PerSessionInput).World(WorldInherited),
		field("inheritsUncached", readsBranch).DoNotCache("routing").World(WorldInherited),
		field("runsFunctions", readsBranch).DoNotCache("reads the latest").PinCaller(),
		field("login", readsBranch).WithInput(PerSessionInput).World(WorldNeutral),
		field("publish", readsBranch).DoNotCache("a side effect").World(WorldNeutral),
		field("asks", func(ctx context.Context) error { return s.sel(ctx, "alone") }).
			DoNotCache("a side effect").World(WorldNeutral),
		field("direct", func(ctx context.Context) error {
			MarkExternalRead(ctx)
			return nil
		}),
		field("alone", func(ctx context.Context) error {
			DeclineReuse(ctx)
			return nil
		}),
		FuncWithDynamicInputs("prepared", func(ctx context.Context, _ *persistCodecRoot, _ struct{}) (String, error) {
			assert.Check(t, runFactsFrom(ctx).worldReads() == 0, "what its planning read is not the run's")
			return "prepared", nil
		}, func(ctx context.Context, _ ObjectResult[*persistCodecRoot], _ struct{}, _ *CallRequest) error {
			return s.sel(ctx, "branch")
		}),
	}.Install(srv)
	return s
}

func (s *worldReadsTest) sel(ctx context.Context, field string, args ...NamedInput) error {
	var out String
	return s.srv.Select(ctx, s.srv.Root(), &out, Selector{Field: field, Args: args})
}

// readsOf is what a cached call reads of the world when its resolver does work.
func (s *worldReadsTest) readsOf(name string, ttl int64, work func(context.Context) error) worldReads {
	s.t.Helper()
	frame := &ResultCall{Kind: ResultCallKindField, Field: name, Type: NewResultCallType(String("").Type())}
	var run *runFacts
	_, err := s.c.GetOrInitCall(s.ctx, "session-1", s.srv, &CallRequest{ResultCall: frame, TTL: ttl}, func(ctx context.Context) (AnyResult, error) {
		run = runFactsFrom(ctx)
		if err := work(ctx); err != nil {
			return nil, err
		}
		return NewResultForCall(String(name), frame)
	})
	require.NoError(s.t, err)
	require.NotNil(s.t, run, "the call of %s ran", name)
	return run.worldReads()
}

// A run learns what each call it makes read of the world: what the call's field
// says of a call that is keyed to its session or not cached, and what the call's
// own resolver read.
func TestARunLearnsWhatItsCallsReadOfTheWorld(t *testing.T) {
	t.Parallel()
	s := newWorldReadsTest(t)

	const fresh = readExternal | readUnverifiable | readPerCall
	for _, tc := range []struct {
		name  string
		field string
		args  []NamedInput
		want  worldReads
	}{
		{"a field that reads the world", "branch", nil, readExternal},
		{"the same, asked for a live answer", "branch", []NamedInput{{Name: "live", Value: Boolean(true)}}, fresh},
		{"the same, not cached", "uncachedConfig", nil, readExternal | readUnverifiable},
		{"the same, where its inputs decide what it returns", "ownContent", nil, 0},
		{"a field that nothing can compare", "hostFile", nil, readExternal | readUnverifiable},
		{"a field with another answer each time", "time", nil, fresh},
		{"a field that speaks for what it calls", "everySession", nil, readExternal | readUnverifiable},
		{"a handle that the context gives", "handle", nil, readBinding},

		{"a field that says nothing, whose inputs decide what it returns", "plain", nil, 0},
		{"a field that says nothing, keyed to its session", "keyed", nil, readExternal | readUnverifiable},
		{"a field that says nothing, not cached", "uncached", nil, fresh},
		{"a field that only reads its receiver", "getter", nil, 0},

		{"a cached field that calls one that reads the world", "wrapper", nil, readExternal},
		{"a field that inherits what it calls reads", "inherits", nil, readExternal},
		{"the same, not cached", "inheritsUncached", nil, readExternal},
		{"a field that runs module functions", "runsFunctions", nil, readExternal},
		{"a field that is nothing to its caller", "login", nil, 0},
		{"the same, not cached", "publish", nil, 0},
		{"a field whose own resolver reads the world", "direct", nil, readExternal},
		{"a field that declines reuse", "alone", nil, readStandsAlone},
		{"a field that speaks for one that declines reuse", "asks", nil, readStandsAlone},
		{"a field whose planning reads the world", "prepared", nil, readExternal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := s.readsOf(t.Name(), 0, func(ctx context.Context) error { return s.sel(ctx, tc.field, tc.args...) })
			assert.Equal(t, tc.want, got, "read %q, want %q", got, tc.want)
		})
	}

	// A call that the cache answers reads what its field says all the same, and one
	// that is keyed to its session what the run of its session read.
	for _, tc := range []struct {
		field string
		want  worldReads
	}{
		{"branch", readExternal},
		{"inherits", readExternal},
		{"inheritsAlone", readStandsAlone},
		{"login", 0},
	} {
		t.Run("a hit of "+tc.field, func(t *testing.T) {
			call := func(ctx context.Context) error { return s.sel(ctx, tc.field) }
			got := s.readsOf(t.Name()+" first", 0, call)
			assert.Equal(t, tc.want, got, "read %q, want %q", got, tc.want)
			ran := s.runs(tc.field)
			got = s.readsOf(t.Name()+" again", 0, call)
			assert.Equal(t, tc.want, got, "read %q, want %q", got, tc.want)
			require.Equal(t, ran, s.runs(tc.field), "the second call is answered with the result of the first")
		})
	}
}

// A run knows some of the reads it makes to say nothing of its result, as a
// listing that only checks access does. The use of a result that stands alone is
// none of them.
func TestARunLeavesOutReadsThatSayNothingOfItsResult(t *testing.T) {
	t.Parallel()
	s := newWorldReadsTest(t)
	without := func(work func(context.Context) error) func(context.Context) error {
		return func(ctx context.Context) error { return work(WithoutWorldReads(ctx)) }
	}
	field := func(name string) func(context.Context) error {
		return func(ctx context.Context) error { return s.sel(ctx, name) }
	}
	mark := func(marks ...func(context.Context)) func(context.Context) error {
		return func(ctx context.Context) error {
			for _, mark := range marks {
				mark(ctx)
			}
			return nil
		}
	}
	for _, tc := range []struct {
		name string
		work func(context.Context) error
		want worldReads
	}{
		{"an unverifiable read", mark(MarkUnverifiableRead), readExternal | readUnverifiable},
		{"a live read", mark(MarkLiveRead), readExternal | readUnverifiable | readPerCall},
		{"marks left out", without(mark(MarkExternalRead, MarkUnverifiableRead, MarkLiveRead, MarkBindingRead)), 0},
		{"a call left out", without(field("branch")), 0},
		{"a cached call left out", without(field("wrapper")), 0},
		{"a call that is not cached left out", without(field("inheritsUncached")), 0},
		{"a result that stands alone", without(field("alone")), readStandsAlone},
		{"a read beside what is left out", func(ctx context.Context) error {
			return errors.Join(without(field("time"))(ctx), s.sel(ctx, "branch"))
		}, readExternal},
	} {
		got := s.readsOf(tc.name, 0, tc.work)
		assert.Equal(t, tc.want, got, "%s: read %q, want %q", tc.name, got, tc.want)
	}

	// The commit's reads count all the same, for the plan of a function.
	marks := &readMarks{}
	ctx := withReadState(s.ctx, readState{marks: marks, world: worldNotes{run: &runFacts{}}})
	MarkBindingRead(WithoutWorldReads(ctx))
	assert.Equal(t, readMarkAmbientRevision, marks.load())
}

// A call with a TTL says how long its result stands, so what it read is nothing
// to its caller. That its result is no other call's is not its author's to say.
func TestACallWithATTLHidesWhatItReadOfTheWorld(t *testing.T) {
	t.Parallel()
	s := newWorldReadsTest(t)
	for field, want := range map[string]struct{ own, caller worldReads }{
		"branch": {readExternal, 0},
		"alone":  {readStandsAlone, readStandsAlone},
	} {
		var own worldReads
		caller := s.readsOf("caller of "+field, 0, func(ctx context.Context) error {
			frame := &ResultCall{Kind: ResultCallKindField, Field: "ttl " + field, Type: NewResultCallType(String("").Type())}
			var run *runFacts
			_, err := s.c.GetOrInitCall(ctx, "session-1", s.srv, &CallRequest{ResultCall: frame, TTL: 3600}, func(ctx context.Context) (AnyResult, error) {
				run = runFactsFrom(ctx)
				if err := s.sel(ctx, field); err != nil {
					return nil, err
				}
				return NewResultForCall(String(field), frame)
			})
			own = run.worldReads()
			return err
		})
		assert.Equal(t, want.own, own, field)
		assert.Equal(t, want.caller, caller, field)
	}

	// Nothing keeps a failure, whatever the TTL.
	caught := s.readsOf("caller of a failure", 0, func(ctx context.Context) error {
		frame := &ResultCall{Kind: ResultCallKindField, Field: "ttl failure", Type: NewResultCallType(String("").Type())}
		_, err := s.c.GetOrInitCall(ctx, "session-1", s.srv, &CallRequest{ResultCall: frame, TTL: 3600}, func(ctx context.Context) (AnyResult, error) {
			return nil, errors.Join(s.sel(ctx, "branch"), errors.New("not what it wants"))
		})
		if err == nil {
			return errors.New("the call did not fail")
		}
		return nil
	})
	assert.Equal(t, readExternal|readUnverifiable, caught)
}

// A run that catches the failure of a read of the world came to its result by an
// answer that nothing can compare. The failure of a call that read nothing of the
// world is what its inputs decide.
func TestACaughtFailureToReadTheWorldIsUnverifiable(t *testing.T) {
	t.Parallel()
	s := newWorldReadsTest(t)
	catch := func(field string) func(context.Context) error {
		return func(ctx context.Context) error {
			if s.sel(ctx, field) == nil {
				return errors.New("the call did not fail")
			}
			return nil
		}
	}
	Fields[*persistCodecRoot]{
		Func("failsAfterReading", func(ctx context.Context, _ *persistCodecRoot, _ struct{}) (String, error) {
			return "", errors.Join(s.sel(ctx, "branch"), errors.New("the branch is not what it wants"))
		}),
		Func("failsAfterReadingUncached", func(ctx context.Context, _ *persistCodecRoot, _ struct{}) (String, error) {
			return "", s.sel(ctx, "missingBranch")
		}).DoNotCache("routing").World(WorldInherited),
		Func("fails", func(context.Context, *persistCodecRoot, struct{}) (String, error) {
			return "", errors.New("bad input")
		}),
	}.Install(s.srv)

	assert.Equal(t, readExternal|readUnverifiable, s.readsOf("a", 0, catch("missingBranch")))
	assert.Equal(t, readExternal|readUnverifiable, s.readsOf("b", 0, catch("failsAfterReading")))
	assert.Equal(t, readExternal|readUnverifiable, s.readsOf("c", 0, catch("failsAfterReadingUncached")))
	assert.Equal(t, worldReads(0), s.readsOf("d", 0, catch("fails")))
}

// The work of a run can go through a client of its own, whose requests carry the
// run's context. What they read is the run's, if they are the run's own code, and
// not if they are those of something that outlives it.
func TestWorldReadsOfTheRequestsARunMakes(t *testing.T) {
	t.Parallel()
	s := newWorldReadsTest(t)
	through := func(of func(RunContext) RunContext) func(context.Context) error {
		return func(ctx context.Context) error {
			return s.sel(ContextWithRunContext(s.ctx, of(CurrentRunContext(ctx))), "branch")
		}
	}
	assert.Equal(t, readExternal, s.readsOf("own requests", 0, through(func(rc RunContext) RunContext { return rc })))
	assert.Equal(t, readExternal, s.readsOf("own code in an exec", 0, through(func(rc RunContext) RunContext {
		return rc.WithoutWork().WithReadsOf(rc)
	})))
	assert.Equal(t, worldReads(0), s.readsOf("an exec", 0, through(RunContext.WithoutWork)))
	assert.Equal(t, worldReads(0), s.readsOf("bookkeeping", 0, func(ctx context.Context) error {
		return s.sel(WithoutReadState(ctx), "branch")
	}))
}

// Work that a run gives its workspace reads nothing of the run's world when it
// reads the binding. Whatever else it reads of the world it does.
func TestTheRunThatBindsAWorkspaceCoversIt(t *testing.T) {
	t.Parallel()
	s := newWorldReadsTest(t)
	read := func(ctx context.Context) error {
		MarkBindingRead(ctx)
		return s.sel(ctx, "handle")
	}
	assert.Equal(t, readBinding, s.readsOf("no binding", 0, read))
	assert.Equal(t, worldReads(0), s.readsOf("bound", 0, func(ctx context.Context) error {
		return read(WithWorkspaceBound(ctx, true))
	}))
	assert.Equal(t, readBinding, s.readsOf("bound and unbound", 0, func(ctx context.Context) error {
		return read(WithWorkspaceBound(WithWorkspaceBound(ctx, true), false))
	}))
	assert.Equal(t, readExternal, s.readsOf("a branch read under a binding", 0, func(ctx context.Context) error {
		return s.sel(WithWorkspaceBound(ctx, true), "branch")
	}))

	// A call made under the binding didn't bind it: its result is not good for
	// another binding, which its caller covers.
	Fields[*persistCodecRoot]{
		Func("readsBinding", func(ctx context.Context, _ *persistCodecRoot, _ struct{}) (String, error) {
			if err := read(ctx); err != nil {
				return "", err
			}
			assert.Check(t, runFactsFrom(ctx).worldReads() == readBinding)
			return "read", nil
		}),
	}.Install(s.srv)
	assert.Equal(t, worldReads(0), s.readsOf("a call under a binding", 0, func(ctx context.Context) error {
		return s.sel(WithWorkspaceBound(ctx, true), "readsBinding")
	}))
}

// A call that joined a run learns what the run read, as the call that started it
// does.
func TestACallThatJoinedARunLearnsWhatItRead(t *testing.T) {
	t.Parallel()

	f := newCacheTestShare(t, "world-joined")
	gate := newCacheTestGate(t)
	var runs [2]*runFacts
	outer := func(i int, name string, fn func(context.Context) (AnyResult, error)) <-chan cacheTestCallOutcome {
		req := f.callNamed("a", name)
		return f.call(f.ctx("a"), "a", req, func(ctx context.Context) (AnyResult, error) {
			runs[i] = runFactsFrom(ctx)
			if _, err := f.cache.GetOrInitCall(ctx, "a", noopTypeResolver{}, f.request("a"), fn); err != nil {
				return nil, err
			}
			return f.value(req, i), nil
		})
	}
	shared := f.request("a")
	first := outer(0, "first", func(ctx context.Context) (AnyResult, error) {
		MarkExternalRead(ctx)
		return f.gated(gate, shared, 7, nil)(ctx)
	})
	gate.awaitStarted(t)
	second := outer(1, "second", f.mustNotRun)
	f.awaitWaiters(f.ctx("a"), "a", 2)
	gate.release()
	assert.NilError(t, f.receive(first, "the call that ran it").err)
	assert.NilError(t, f.receive(second, "the call that joined it").err)
	assert.Equal(t, readExternal, runs[0].worldReads())
	assert.Equal(t, readExternal, runs[1].worldReads())
	f.releaseSessions("a")
}

// A run releases the callers of other worlds as soon as its resolver calls a
// field that reads the world, and not when that call returns.
func TestARunIsKeptToItsScopeAsItCallsAFieldThatReadsTheWorld(t *testing.T) {
	t.Parallel()

	f := newCacheTestWorlds(t, "world-early")
	before, reading := newCacheTestGate(t), newCacheTestGate(t)
	req, other, read := f.request("a"), f.request("a"), f.callNamed("a", "branch")
	read.worldReads = readExternal
	runDone := f.call(f.world("a", "one"), "a", req, func(ctx context.Context) (AnyResult, error) {
		close(before.started)
		<-before.proceed
		if _, err := f.cache.GetOrInitCall(ctx, "a", noopTypeResolver{}, read, f.gated(reading, read, 1, nil)); err != nil {
			return nil, err
		}
		return f.value(req, 1), nil
	})
	before.awaitStarted(t)
	otherDone := f.call(f.world("a", "two"), "a", other, f.immediate(other, 2))
	f.awaitWaiters(f.world("a", "one"), "a", 2)
	before.release()
	reading.awaitStarted(t)

	got := f.receive(otherDone, "the call of the other world, while the branch is read")
	assert.NilError(t, got.err)
	assert.Equal(t, 2, cacheTestShareInt(t, got.res))
	notDone(t, runDone, "the run's own call")
	reading.release()
	assert.NilError(t, f.receive(runDone, "the run's own call").err)
	f.releaseSessions("a")
}
