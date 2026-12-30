package dagql

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// scopedTest is a cache whose calls run in the world their context names, with
// fields that read one: a branch that the test moves, and what the world is.
type scopedTest struct {
	t   *testing.T
	ctx context.Context
	c   *Cache
	srv *Server

	branch atomic.Int64
	mu     sync.Mutex
	ran    map[string]int
}

func newScopedTest(t *testing.T) *scopedTest {
	t.Helper()
	s := &scopedTest{t: t, ran: map[string]int{}}
	s.ctx, s.c, s.srv = persistedListTestCache(t, "", WithExecutionWorld(func(ctx context.Context) string {
		world, _ := ctx.Value(cacheTestWorldKey{}).(string)
		return world
	}))
	s.branch.Store(1)

	type branchArgs struct {
		Live Boolean `default:"false"`
	}
	type depthArgs struct{ N Int }
	head := func(ctx context.Context, live bool) (Int, error) {
		var out Int
		err := s.srv.Select(ctx, s.srv.Root(), &out, Selector{Field: "branch", Args: []NamedInput{{Name: "live", Value: NewBoolean(live)}}})
		return out, err
	}
	build := func(name string, live bool) Field[*persistCodecRoot] {
		return Func(name, func(ctx context.Context, _ *persistCodecRoot, _ struct{}) (Int, error) {
			s.noteRun(name)
			return head(ctx, live)
		}).IsPersistable()
	}
	pulls := func(name string) Field[*persistCodecRoot] {
		return Func(name, func(ctx context.Context, _ *persistCodecRoot, _ struct{}) (String, error) {
			s.noteRun(name)
			var out String
			err := s.srv.Select(ctx, s.srv.Root(), &out, Selector{Field: "image"})
			return out, err
		}).WithInput(PerSessionInput)
	}
	s.srv.InstallObject(NewClass(s.srv, ClassOpts[*persistCodecObj]{}))
	Fields[*persistCodecRoot]{
		Func("branch", func(context.Context, *persistCodecRoot, branchArgs) (Int, error) {
			s.noteRun("branch")
			return NewInt(s.branch.Load()), nil
		}).WithInput(PerCallWhen("live", PerClientInput)).World(WorldExternal),
		build("build", false),
		build("buildLive", true),
		// one that runs a function, and a function that runs in every session, which
		// both read the branch as it is now
		build("runLive", true).WithInput(PerSessionInput).World(WorldInherited),
		build("everySession", false).WithInput(PerSessionInput).World(WorldByPolicy),
		build("everySessionLive", true).WithInput(PerSessionInput).World(WorldByPolicy),
		Func("everySessionBound", func(ctx context.Context, _ *persistCodecRoot, _ struct{}) (Int, error) {
			s.noteRun("everySessionBound")
			MarkBindingRead(ctx)
			MarkExternalRead(ctx)
			return NewInt(s.branch.Load()), nil
		}).WithInput(PerSessionInput).World(WorldByPolicy),
		// a file on the client's host, which what the session exports there is a new read
		// of, and a function that runs in every session and reads it
		Func("hostFile", func(context.Context, *persistCodecRoot, struct{}) (Int, error) {
			s.noteRun("hostFile")
			return NewInt(s.branch.Load()), nil
		}).WithInput(ImplicitInput{Name: PerClientInput.Name, Resolver: func(ctx context.Context, _ map[string]Input) (Input, error) {
			world, _ := ctx.Value(cacheTestWorldKey{}).(string)
			return NewString("client:" + world), nil
		}}).World(WorldExternal),
		Func("everySessionHost", func(ctx context.Context, _ *persistCodecRoot, _ struct{}) (Int, error) {
			s.noteRun("everySessionHost")
			var out Int
			err := s.srv.Select(ctx, s.srv.Root(), &out, Selector{Field: "hostFile"})
			return out, err
		}).WithInput(PerSessionInput).World(WorldByPolicy),
		// an image that the lock of the client's workspace pins, and two functions that run in
		// every session and look it up: one as its author said, one as its module's do by default
		Func("image", func(ctx context.Context, _ *persistCodecRoot, _ struct{}) (String, error) {
			s.noteRun("image")
			MarkWorkspaceLockRead(ctx)
			world, _ := ctx.Value(cacheTestWorldKey{}).(string)
			return String("pinned by " + world), nil
		}).WithInput(ImplicitInput{Name: PerClientInput.Name, Resolver: func(ctx context.Context, _ map[string]Input) (Input, error) {
			world, _ := ctx.Value(cacheTestWorldKey{}).(string)
			return NewString("client:" + world), nil
		}}).World(WorldNeutral),
		pulls("everySessionImage").World(WorldByPolicy),
		pulls("defaultSessionImage").World(WorldInherited),
		// one that is keyed to its client, and leaves the reading to the call it makes
		Func("everyClientHost", func(ctx context.Context, _ *persistCodecRoot, _ struct{}) (Int, error) {
			s.noteRun("everyClientHost")
			var out Int
			err := s.srv.Select(ctx, s.srv.Root(), &out, Selector{Field: "hostFile"})
			return out, err
		}).WithInput(PerClientInput).World(WorldInherited),
		FuncWithDynamicInputs("buildDaily", func(ctx context.Context, _ *persistCodecRoot, _ struct{}) (Int, error) {
			s.noteRun("buildDaily")
			return head(ctx, false)
		}, func(_ context.Context, _ ObjectResult[*persistCodecRoot], _ struct{}, req *CallRequest) error {
			req.TTL = 3600
			return nil
		}).IsPersistable(),
		Func("over", func(ctx context.Context, _ *persistCodecRoot, args depthArgs) (Int, error) {
			s.noteRun("over")
			if args.N == 0 {
				var out Int
				err := s.srv.Select(ctx, s.srv.Root(), &out, Selector{Field: "build"})
				return out, err
			}
			var out Int
			err := s.srv.Select(ctx, s.srv.Root(), &out, Selector{Field: "over", Args: []NamedInput{{Name: "n", Value: args.N - 1}}})
			return out, err
		}),
		Func("declines", func(ctx context.Context, _ *persistCodecRoot, _ struct{}) (Int, error) {
			s.noteRun("declines")
			DeclineReuse(ctx)
			return NewInt(s.branch.Load()), nil
		}),
		Func("overDeclines", func(ctx context.Context, _ *persistCodecRoot, _ struct{}) (Int, error) {
			s.noteRun("overDeclines")
			var out Int
			err := s.srv.Select(ctx, s.srv.Root(), &out, Selector{Field: "declines"})
			return out, err
		}).IsPersistable(),
		// a check whose body says nothing of the workspace it is run for
		Func("check", func(ctx context.Context, _ *persistCodecRoot, _ struct{}) (String, error) {
			s.noteRun("check")
			MarkBindingRead(ctx)
			world, _ := ctx.Value(cacheTestWorldKey{}).(string)
			if world == "broken" {
				return "", errors.New("the check failed")
			}
			return String(world), nil
		}),
		// a tree of the branch, whose content says what it is
		NodeFunc("tree", func(ctx context.Context, _ ObjectResult[*persistCodecRoot], _ struct{}) (Result[*persistCodecObj], error) {
			s.noteRun("tree")
			at, err := head(ctx, false)
			if err != nil {
				return Result[*persistCodecObj]{}, err
			}
			res, err := NewResultForCurrentCall(ctx, &persistCodecObj{Name: fmt.Sprint(at)})
			if err != nil {
				return res, err
			}
			return res.WithContentDigest(ctx, digest.FromString(fmt.Sprint("tree:", at)))
		}),
	}.Install(s.srv)
	Fields[*persistCodecObj]{
		Func("test", func(_ context.Context, self *persistCodecObj, _ struct{}) (String, error) {
			s.noteRun("test")
			return String("tested " + self.Name), nil
		}),
	}.Install(s.srv)
	return s
}

func (s *scopedTest) noteRun(field string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ran[field]++
}

func (s *scopedTest) runs(field string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ran[field]
}

// in is the context of a call that the session makes in the world.
func (s *scopedTest) in(session, world string) context.Context {
	return context.WithValue(currentEntryTestSession(s.ctx, s.c, session), cacheTestWorldKey{}, world)
}

func (s *scopedTest) selectIn(ctx context.Context, path ...Selector) (string, error) {
	var out AnyResult
	if err := s.srv.Select(ctx, s.srv.Root(), &out, path...); err != nil {
		return "", err
	}
	return fmt.Sprint(out.Unwrap()), nil
}

func (s *scopedTest) value(ctx context.Context, path ...string) string {
	s.t.Helper()
	sels := make([]Selector, len(path))
	for i, field := range path {
		sels[i] = Selector{Field: field}
	}
	out, err := s.selectIn(ctx, sels...)
	require.NoError(s.t, err)
	return out
}

// retained is how many entries the cache keeps for later sessions.
func (s *scopedTest) retained() int {
	s.c.egraphMu.RLock()
	defer s.c.egraphMu.RUnlock()
	return len(s.c.persistedEdgesByResult)
}

// answers is how many results the sessions keep for calls that no key finds.
func (s *scopedTest) answers() (n int) {
	s.c.callsMu.Lock()
	defer s.c.callsMu.Unlock()
	for _, ofSession := range s.c.scopedAnswers {
		for _, answers := range ofSession {
			n += len(answers)
		}
	}
	return n
}

// A call that read a branch has the branch's result in its session, however often
// it is made there, and in another session it reads the branch again. So does a
// call above it that reads nothing itself.
func TestAResultThatReadTheWorldIsForItsSessionAlone(t *testing.T) {
	t.Parallel()
	s := newScopedTest(t)
	depth := Selector{Field: "over", Args: []NamedInput{{Name: "n", Value: NewInt(1)}}}
	over := func(session string) string {
		out, err := s.selectIn(s.in(session, ""), depth)
		require.NoError(t, err)
		return out
	}

	require.Equal(t, "1", over("a"))
	s.branch.Store(2)
	require.Equal(t, "1", over("a"), "the session has seen the branch")
	require.Equal(t, "1", s.value(s.in("a", ""), "build"))
	require.Equal(t, 2, s.runs("over"))
	require.Equal(t, 1, s.runs("build"))

	require.Equal(t, "2", over("b"), "another session sees where the branch is")
	require.Equal(t, 2, s.runs("build"))
	require.Equal(t, 4, s.runs("over"))
	require.Equal(t, "1", over("a"), "which changes nothing for the first")
	require.Equal(t, 4, s.runs("over"))
	require.Zero(t, s.retained(), "no later session can be answered with either")

	require.Equal(t, 6, s.answers(), "each session keeps those of the branch's callers, and none of the branch itself")
	require.NoError(t, s.c.ReleaseSession(s.in("a", ""), "a"))
	require.Equal(t, 3, s.answers(), "they go with the session")
}

// A call that asked for the branch as it is now is made again each time, in its own
// session too.
func TestAResultOfALiveReadAnswersNoOtherCall(t *testing.T) {
	t.Parallel()
	s := newScopedTest(t)
	require.Equal(t, "1", s.value(s.in("a", ""), "buildLive"))
	s.branch.Store(2)
	require.Equal(t, "2", s.value(s.in("a", ""), "buildLive"))
	require.Zero(t, s.answers())
	require.Zero(t, s.retained())
}

// Being keyed to the session says nothing of a read that has another answer at each
// call, so what made it is made again, though its author asked for one run in each
// session. What reads the outside alone does run once in each, and once for each
// workspace there if it read which one.
func TestACallKeyedToItsSessionRunsAgainForALiveRead(t *testing.T) {
	t.Parallel()
	s := newScopedTest(t)
	at := func(branch int64, session, world, field string) string {
		s.branch.Store(branch)
		return s.value(s.in(session, world), field)
	}
	for _, field := range []string{"runLive", "everySessionLive"} {
		require.Equal(t, "1", at(1, "a", "one", field))
		require.Equal(t, "2", at(2, "a", "one", field))
	}

	require.Equal(t, "3", at(3, "a", "one", "everySession"))
	require.Equal(t, "3", at(4, "a", "one", "everySession"))
	require.Equal(t, "3", at(4, "a", "two", "everySession"), "it read nothing of the workspace")
	require.Equal(t, "5", at(5, "b", "one", "everySession"))

	require.Equal(t, "6", at(6, "a", "one", "everySessionBound"))
	require.Equal(t, "7", at(7, "a", "two", "everySessionBound"))
	require.Equal(t, "6", at(8, "a", "one", "everySessionBound"))
	require.Equal(t, "7", at(8, "a", "two", "everySessionBound"))
}

// What a session exports to a host is seen by the calls that read files there through
// another, whether their keys name the session or the client.
func TestAnExportEndsTheAnswersThatReadTheHostThroughACall(t *testing.T) {
	t.Parallel()
	for _, field := range []string{"everySessionHost", "everyClientHost"} {
		t.Run(field, func(t *testing.T) {
			t.Parallel()
			s := newScopedTest(t)
			before, after := s.in("a", "one"), s.in("a", "one exports=1")
			s.branch.Store(9)
			require.Equal(t, "9", s.value(before, field))
			s.branch.Store(10)
			require.Equal(t, "9", s.value(before, field))
			require.Equal(t, "10", s.value(after, field))
			require.Equal(t, 2, s.runs(field))
			require.Equal(t, 2, s.runs("hostFile"))
			require.Equal(t, "10", s.value(after, "hostFile"), "the key of the read itself says what the host is at")
			require.Equal(t, 2, s.runs("hostFile"))
		})
	}
}

// A call with a TTL has its result for that long, whatever it read.
func TestACallWithATTLIsAnsweredInEverySessionWhateverItRead(t *testing.T) {
	t.Parallel()
	s := newScopedTest(t)
	require.Equal(t, "1", s.value(s.in("a", ""), "buildDaily"))
	s.branch.Store(2)
	require.Equal(t, "1", s.value(s.in("b", ""), "buildDaily"))
	require.Equal(t, 1, s.runs("buildDaily"))
	require.Zero(t, s.answers())
	require.Equal(t, 1, s.retained())
}

// The key of a function that runs in every session names the session, and not the workspace
// of the client that calls it, whether its author said so or it is the default of its
// module. Two clients whose locks pin different images each run it, once.
func TestAFunctionOfASessionRunsForEachLock(t *testing.T) {
	t.Parallel()
	for _, field := range []string{"everySessionImage", "defaultSessionImage"} {
		s := newScopedTest(t)
		for range 2 {
			for _, world := range []string{"one", "two"} {
				require.Equal(t, "pinned by "+world, s.value(s.in("a", world), field), field)
			}
		}
		require.Equal(t, 2, s.runs(field), field)
	}
}

// Calls of one session with one key in two worlds each have the result of their
// own, whether they are made one after the other or together, and whichever of them
// fails.
func TestEachWorldOfASessionHasItsOwnResult(t *testing.T) {
	t.Parallel()
	s := newScopedTest(t)
	for range 2 {
		require.Equal(t, "one", s.value(s.in("a", "one"), "check"))
		require.Equal(t, "two", s.value(s.in("a", "two"), "check"))
		_, err := s.selectIn(s.in("a", "broken"), Selector{Field: "check"})
		require.ErrorContains(t, err, "the check failed")
	}
	require.Equal(t, 4, s.runs("check"), "a failure is no result")

	s = newScopedTest(t)
	var wg sync.WaitGroup
	for i := range 30 {
		world := []string{"one", "two", "broken"}[i%3]
		wg.Go(func() {
			out, err := s.selectIn(s.in("a", world), Selector{Field: "check"})
			if world == "broken" {
				if err == nil {
					t.Errorf("the check passed in the world it fails in: %q", out)
				}
				return
			}
			if err != nil || out != world {
				t.Errorf("the check in %q: %q, %v", world, out, err)
			}
		})
	}
	wg.Wait()
}

// What uses a result that no other call may be answered with is no other call's
// either.
func TestAResultMadeOfOneThatStandsAloneStandsAlone(t *testing.T) {
	t.Parallel()
	s := newScopedTest(t)
	require.Equal(t, "1", s.value(s.in("a", ""), "overDeclines"))
	s.branch.Store(2)
	require.Equal(t, "2", s.value(s.in("a", ""), "overDeclines"))
	require.Zero(t, s.answers())
	require.Zero(t, s.retained())
}

// The result of a run that read the world says by its content what it is, so a
// call on it is answered in the sessions whose runs came to the same, and made
// again where they came to another.
func TestACallOnAResultThatReadTheWorldFollowsItsContent(t *testing.T) {
	t.Parallel()
	s := newScopedTest(t)
	require.Equal(t, "tested 1", s.value(s.in("a", ""), "tree", "test"))
	require.Equal(t, "tested 1", s.value(s.in("b", ""), "tree", "test"))
	require.Equal(t, 2, s.runs("tree"), "each session looks at the branch")
	require.Equal(t, 1, s.runs("test"), "and tests nothing it has tested")

	s.branch.Store(2)
	require.Equal(t, "tested 2", s.value(s.in("c", ""), "tree", "test"))
	require.Equal(t, "tested 1", s.value(s.in("a", ""), "tree", "test"))
	require.Equal(t, 2, s.runs("test"))
}

// A call answered with what its scope has says so.
func TestACallAnsweredInItsScopeSaysSo(t *testing.T) {
	t.Parallel()
	s := newScopedTest(t)
	frame := cacheTestIntCall("scoped-evidence")
	call := func(session string) *CacheDecision {
		req := &CallRequest{ResultCall: frame.clone(), ConcurrencyKey: session, CacheEvidence: NewCacheDecision()}
		report := &CallReport{}
		_, err := s.c.GetOrInitCall(ContextWithCallReport(s.in(session, ""), report), session, s.srv, req, func(ctx context.Context) (AnyResult, error) {
			MarkExternalRead(ctx)
			return NewResultForCall(NewInt(1), frame.clone())
		})
		require.NoError(t, err)
		require.True(t, report.ReuseDeclined(), "nothing that the service keeps by the call's key")
		return req.CacheEvidence
	}
	require.Equal(t, CacheOutcomeExecuted, call("a").Outcome)
	again := call("a")
	require.Equal(t, CacheOutcomeHit, again.Outcome)
	require.Equal(t, CacheHitRouteScope, again.HitRoute)
	require.Equal(t, CacheOutcomeExecuted, call("b").Outcome)
}

// A function that read the workspace of its session is not found by the key of its
// call in another session, which can have another workspace. The plan of what it
// read finds it, once the other session's workspace has read the same. The value it
// is given there is kept by its session alone: the record it was found by has its
// target.
func TestAFunctionThatReadItsWorkspaceIsAnsweredInAnotherSessionByItsRecord(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	records := func() (n int) {
		w.c.egraphMu.RLock()
		defer w.c.egraphMu.RUnlock()
		return len(w.c.reads.terms)
	}

	a, b := w.session("a", false), w.session("b", false)
	first, _ := w.valueIn(a, 1, "viaWorkspace", "t")
	require.Equal(t, 1005, first)
	require.EqualValues(t, 1, w.workspaces.Load())
	require.Equal(t, 1, records())

	again, res := w.valueIn(a, 1, "viaWorkspace", "t")
	require.Equal(t, first, again)
	require.True(t, res.HitCache())
	require.EqualValues(t, 1, w.workspaces.Load(), "its own session has the result, and looks at nothing")

	for range 2 {
		other, res := w.valueIn(b, 1, "viaWorkspace", "t")
		require.Equal(t, first, other)
		require.True(t, res.HitCache())
		require.EqualValues(t, 2, w.workspaces.Load(), "the other session looked at its workspace, once")
	}
	require.EqualValues(t, 1, w.fns.Load(), "the function ran once")
	require.Equal(t, 1, records())
}

// A function that read what no call of its plan reads again has no record: a plan
// that answers another call without the read would answer it whatever is there now.
func TestAFunctionThatReadTheWorldOutsideItsPlanLeavesNoRecord(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.branch.Store(1)

	a, b := w.session("a", false), w.session("b", false)
	w.evidence = NewCacheDecision()
	first, _ := w.valueIn(a, 1, "overBranch", "t")
	require.Equal(t, 1005001, first)
	require.Equal(t, ReadUnrecordedWorldRead, w.evidence.ReadUnrecorded)
	require.Contains(t, w.evidence.ReadUnrecordedCall, "branch")

	w.branch.Store(2)
	again, _ := w.valueIn(a, 1, "overBranch", "t")
	require.Equal(t, first, again)
	other, res := w.valueIn(b, 1, "overBranch", "t")
	require.Equal(t, 2005002, other)
	require.False(t, res.HitCache())
}
