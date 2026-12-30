package dagql

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// lockHook is a hook whose calls tell the workspace lock apart as identity
// does, counting how often they are asked.
func lockHook(base string, slot AnyResult, asked *atomic.Int32, identity func(context.Context) (string, error)) *readHook {
	hook := newReadHook(base, slot)
	hook.prepare = func(*CallRequest) (*ReadPlanCall, error) {
		call := &ReadPlanCall{BaseSelfDigest: hook.base, Slots: hook.slots}
		if identity != nil {
			call.WorkspaceLockIdentity = func(ctx context.Context) (string, error) {
				asked.Add(1)
				return identity(ctx)
			}
		}
		return call, nil
	}
	return hook
}

// lockLookup is a lookup that the workspace lock pins: a call keyed to its
// session, with no input that carries the commit, whose resolver reads the lock.
func (h *collectorTest) lockLookup(ctx context.Context, name string, other AnyResult, also ...func(context.Context)) {
	h.t.Helper()
	req := sessionKeyed(h.request(name, other))
	_, err := h.callWith(ctx, req, func(ctx context.Context) (AnyResult, error) {
		MarkWorkspaceLockRead(ctx)
		for _, mark := range also {
			mark(ctx)
		}
		return cacheTestIntResult(req.ResultCall, 1), nil
	})
	require.NoError(h.t, err)
}

// A function that read the workspace lock has one step that reads it, whatever
// the number of lookups the lock pinned, and whatever else it read: the step's
// answer is the identity of the lock after the last of them, which can have added
// its pin, and the term the function's result has is that lock's.
func TestAFunctionThatReadTheWorkspaceLockHasOneStepThatReadsIt(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	other := h.published("other", 2)
	var asked atomic.Int32
	lock := digest.FromString("lock").String()
	hook := lockHook("fn", ws, &asked, func(context.Context) (string, error) { return lock, nil })

	res, decided := h.functionDecided(hook, "fn", func(ctx context.Context) AnyResult {
		h.call(ctx, h.request("contents", ws, strArg("path", "ok")), 7)
		h.lockLookup(ctx, "first", other)
		h.lockLookup(ctx, "second", other, func(context.Context) {
			lock = digest.FromString("lock-a").String()
		})
		return nil
	})

	require.Empty(t, decided.ReadUnrecorded)
	require.EqualValues(t, 2, asked.Load(), "each lookup told the lock as it left it")
	plan := h.onlyPlan(hook)
	require.Len(t, plan.Steps, 2, "the file and the lock")
	// the answers of the steps, in the order the plan has them, for a lock
	answersFor := func(lock string) []string {
		var answers []string
		for _, step := range plan.Steps {
			require.True(t, step.Frontier)
			switch step.Kind {
			case ReadStepWorkspaceLock:
				require.Empty(t, step.Field)
				require.Empty(t, step.Args)
				require.Equal(t, ReadStepRef{}, step.Receiver)
				answers = append(answers, lock)
			case ReadStepCall:
				require.Equal(t, "contents", step.Field)
				answers = append(answers, h.answer(7))
			default:
				t.Fatalf("unexpected step kind %d", step.Kind)
			}
		}
		return answers
	}
	require.Equal(t, []sharedResultID{resultID(res)}, h.find(hook.base, plan, answersFor(lock)...))
	require.Empty(t, h.find(hook.base, plan, answersFor(digest.FromString("lock-b").String())...), "another lock is no term of the plan")
}

// A function that read the lock where nothing can tell it apart has no record.
// What it read that the plan cannot check, and what ends the function's chance
// of a record, outranks the step: the lock is not even asked for.
func TestAFunctionThatReadAWorkspaceLockThatCannotBeToldApartHasNoRecord(t *testing.T) {
	t.Parallel()
	identity := func(lock string) func(context.Context) (string, error) {
		return func(context.Context) (string, error) { return lock, nil }
	}
	for _, tc := range []struct {
		name string
		// identity is what the hook tells the lock by, none for a hook that
		// has no way to
		identity func(context.Context) (string, error)
		also     []func(context.Context)
		// pinCaller is for a field that runs module functions in its resolver
		pinCaller bool
		code      string
		asked     int32
	}{
		{
			name:  "a hook that has no way to tell it",
			code:  ReadUnrecordedAmbientRevision,
			asked: 0,
		},
		{
			name:     "a lock the hook fails to tell",
			identity: func(context.Context) (string, error) { return "", errors.New("the lists are not held") },
			code:     ReadUnrecordedUncheckableRead,
			asked:    1,
		},
		{
			name:     "a lock the hook tells as nothing",
			identity: identity(""),
			code:     ReadUnrecordedUncheckableRead,
			asked:    1,
		},
		{
			name:     "a lock read by what also reads what no plan can check",
			identity: identity(digest.FromString("lock").String()),
			also:     []func(context.Context){MarkUncheckableRead},
			code:     ReadUnrecordedUncheckableRead,
			asked:    0,
		},
		{
			name:     "a lock read by what also reads the commit from outside its inputs",
			identity: identity(digest.FromString("lock").String()),
			also:     []func(context.Context){MarkAmbientRevision},
			code:     ReadUnrecordedAmbientRevision,
			asked:    0,
		},
		{
			name:      "a lock read by a field that runs module functions",
			identity:  identity(digest.FromString("lock").String()),
			pinCaller: true,
			code:      ReadUnrecordedPinCaller,
			asked:     0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newCollectorTest(t)
			ws := h.published("ws", 1)
			other := h.published("other", 2)
			var asked atomic.Int32
			hook := lockHook("fn", ws, &asked, tc.identity)

			res, decided := h.functionDecided(hook, "fn", func(ctx context.Context) AnyResult {
				h.call(ctx, h.request("contents", ws, strArg("path", "ok")), 7)
				if tc.pinCaller {
					req := sessionKeyed(h.request("lookup", other))
					req.ReadMetadata.PinCaller = true
					_, err := h.callWith(ctx, req, func(ctx context.Context) (AnyResult, error) {
						MarkWorkspaceLockRead(ctx)
						return cacheTestIntResult(req.ResultCall, 1), nil
					})
					require.NoError(t, err)
					return nil
				}
				h.lockLookup(ctx, "lookup", other, tc.also...)
				return nil
			})

			plans, _ := h.plans(hook.base)
			require.Empty(t, plans, "the function has no record")
			require.Equal(t, CacheOutcomeExecuted, decided.Outcome)
			require.Equal(t, tc.code, decided.ReadUnrecorded)
			require.Equal(t, "lookup", decided.ReadUnrecordedCall)
			require.Equal(t, tc.asked, asked.Load(), "how often the lock was asked for")
			require.NotNil(t, res, "the function still returned")
		})
	}
}

// What a call keyed to its session read of the lock is kept on its result, as
// what it read of the commit is: a function that makes the same lookup later in
// the session, and is answered by the result, has read the lock too.
func TestWhatASessionKeyedCallReadOfTheWorkspaceLockIsReadAgainWhenItHits(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	other := h.published("other", 2)
	var asked atomic.Int32
	lock := digest.FromString("lock-a").String()
	identity := func(context.Context) (string, error) { return lock, nil }

	var resolved atomic.Int32
	lookup := func(ctx context.Context) {
		req := sessionKeyed(h.request("lookup", other))
		_, err := h.callWith(ctx, req, func(ctx context.Context) (AnyResult, error) {
			resolved.Add(1)
			MarkWorkspaceLockRead(ctx)
			return cacheTestIntResult(req.ResultCall, 1), nil
		})
		require.NoError(t, err)
	}
	first := lockHook("first", ws, &asked, identity)
	second := lockHook("second", ws, &asked, identity)

	h.function(first, "first", func(ctx context.Context) AnyResult { lookup(ctx); return nil })
	h.function(second, "second", func(ctx context.Context) AnyResult { lookup(ctx); return nil })

	require.EqualValues(t, 1, resolved.Load(), "the second function found the lookup the first made")
	for _, hook := range []*readHook{first, second} {
		plan := h.onlyPlan(hook)
		require.Len(t, plan.Steps, 1, hook.base.String())
		require.Equal(t, ReadStepWorkspaceLock, plan.Steps[0].Kind)
	}
	require.EqualValues(t, 2, asked.Load(), "each function told the lock it read")
}

// A call that says its own key fixes what it reads of the commit covers the
// commit, and no more: it does not cover the lock, which the plan has a step
// for.
func TestACallThatCoversItsReadOfTheCommitStillReadTheWorkspaceLock(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	other := h.published("other", 2)
	var asked atomic.Int32
	lock := digest.FromString("lock-a").String()
	hook := lockHook("fn", ws, &asked, func(context.Context) (string, error) { return lock, nil })

	_, decided := h.functionDecided(hook, "fn", func(ctx context.Context) AnyResult {
		req := h.request("covered", other)
		req.ReadMetadata = ReadMetadata{CallIdentity: true}
		planning, marks := planningReadMarks(ctx)
		MarkAmbientRevision(planning)
		MarkWorkspaceLockRead(planning)
		req.readMarks = marks
		h.call(ctx, req, 1)
		return nil
	})

	require.Empty(t, decided.ReadUnrecorded)
	plan := h.onlyPlan(hook)
	require.Len(t, plan.Steps, 1)
	require.Equal(t, ReadStepWorkspaceLock, plan.Steps[0].Kind)
}

// A lookup that is not cached, whose resolver reads the lock, is no step: it is
// the function that reads the lock, and has the step for it all the same.
func TestAnUncachedCallThatReadTheWorkspaceLockGivesTheFunctionTheStep(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	other := h.published("other", 2)
	var asked atomic.Int32
	lock := digest.FromString("lock-a").String()
	hook := lockHook("fn", ws, &asked, func(context.Context) (string, error) { return lock, nil })

	_, decided := h.functionDecided(hook, "fn", func(ctx context.Context) AnyResult {
		req := h.request("lookup", other)
		req.DoNotCache = true
		_, req.readMarks = planningReadMarks(ctx)
		_, err := h.callWith(ctx, req, func(ctx context.Context) (AnyResult, error) {
			MarkWorkspaceLockRead(ctx)
			return cacheTestIntResult(req.ResultCall, 1), nil
		})
		require.NoError(t, err)
		return nil
	})

	require.Empty(t, decided.ReadUnrecorded)
	plan := h.onlyPlan(hook)
	require.Len(t, plan.Steps, 1)
	require.Equal(t, ReadStepWorkspaceLock, plan.Steps[0].Kind)
	require.EqualValues(t, 1, asked.Load())
}

// A call that a plan makes again covers what it read of the lock, so it gives the function
// no step for it. It can have added its pin there, though, which a later session starts
// with: where another lookup gave the function the step, its answer has that pin too.
func TestACallThatIsMadeAgainBringsTheLockUpToDate(t *testing.T) {
	t.Parallel()
	for _, other := range []bool{false, true} {
		t.Run(fmt.Sprintf("another lookup %t", other), func(t *testing.T) {
			t.Parallel()
			h := newCollectorTest(t)
			ws := h.published("ws", 1)
			recv := h.published("other", 2)
			var asked atomic.Int32
			lock := digest.FromString("one pin").String()
			hook := lockHook("fn", ws, &asked, func(context.Context) (string, error) { return lock, nil })

			res, decided := h.functionDecided(hook, "fn", func(ctx context.Context) AnyResult {
				if other {
					h.lockLookup(ctx, "image", recv)
				}
				req := sessionKeyed(h.request("ref", recv))
				req.ReadMetadata.Repeatable = true
				_, err := h.callWith(ctx, req, func(ctx context.Context) (AnyResult, error) {
					MarkExternalRead(ctx)
					MarkWorkspaceLockRead(ctx)
					lock = digest.FromString("two pins").String()
					return cacheTestIntResult(req.ResultCall, 3), nil
				})
				require.NoError(t, err)
				return nil
			})

			require.Empty(t, decided.ReadUnrecorded, decided.ReadUnrecordedCall)
			plan := h.onlyPlan(hook)
			require.Equal(t, other, plan.lock)
			if !other {
				require.Len(t, plan.Steps, 1)
				require.Zero(t, asked.Load())
				return
			}
			require.Len(t, plan.Steps, 2)
			var answers []string
			for _, step := range plan.Steps {
				if step.Kind == ReadStepWorkspaceLock {
					answers = append(answers, lock)
				} else {
					answers = append(answers, h.answer(3))
				}
			}
			require.Equal(t, []sharedResultID{resultID(res)}, h.find(hook.base, plan, answers...))
		})
	}
}

// What a workspace's lock pins is nothing the key of a function names, so a function that
// looked something up in one runs in a workspace whose lock is another, and is answered by
// what it returned under each. That holds whether the lookup says that what it finds is
// nothing of the world, as one of an image's tag does, or is made by a call that the
// function makes and that every session shares.
func TestAFunctionIsNotAnsweredByItsKeyUnderAnotherLock(t *testing.T) {
	t.Parallel()
	for _, lookup := range []string{"image", "base"} {
		t.Run(lookup, func(t *testing.T) {
			t.Parallel()
			w := newServeWorld(t)
			var bases atomic.Int32
			Fields[cacheTestQuery]{
				NodeFunc("image", func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ struct{}) (Int, error) {
					MarkWorkspaceLockRead(ctx)
					w.mu.Lock()
					defer w.mu.Unlock()
					return NewInt(w.pinsAt[1]["image"]), nil
				}).WithInput(PerSessionInput).World(WorldNeutral),
				NodeFunc("base", func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ struct{}) (Int, error) {
					bases.Add(1)
					var out Int
					err := w.srv.Select(ctx, w.srv.Root(), &out, Selector{Field: "image"})
					return out, err
				}),
			}.Install(w.srv)
			pulls := NodeFunc("pulls", func(ctx context.Context, _ ObjectResult[*cacheTestObject], _ struct{ Tag string }) (Int, error) {
				run := int(w.fns.Add(1))
				var out Int
				err := w.srv.Select(context.WithValue(ctx, activeCommit{}, 1), w.srv.Root(), &out, Selector{Field: lookup})
				return NewInt(run*1000 + int(out)), err
			})
			pulls.Spec.ReadMetadata.PlanHook = &serveHook{w: w, base: digest.FromString("pulls")}
			Fields[*cacheTestObject]{pulls}.Install(w.srv)

			for i, tc := range []struct {
				lock      string
				pin, want int
				hit       bool
			}{
				{"one", 5, 1005, false},
				{"one", 5, 1005, true},
				{"two", 6, 2006, false},
				{"two", 6, 2006, true},
				{"one", 5, 1005, true},
			} {
				w.setLock(1, tc.lock, map[string]int{"image": tc.pin})
				got, res := w.valueIn(w.session(fmt.Sprint("session-", i), false), 1, "pulls", "t")
				require.Equal(t, tc.want, got, i)
				require.Equal(t, tc.hit, res.HitCache(), i)
			}
			if lookup == "base" {
				require.EqualValues(t, 2, bases.Load(), "the call that the function makes is not found by its key either")
			}
		})
	}
}
