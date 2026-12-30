package dagql

import (
	"context"
	"fmt"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/engine"
)

// lookupsOf runs a function that makes a call for each lookup, whose resolver makes it, as
// one that is keyed to its session does.
func lookupsOf(h *collectorTest, hook *readHook, field string, looked ...func(context.Context)) (*CacheDecision, AnyResult) {
	h.t.Helper()
	other := h.published("other", 2)
	res, decided := h.functionDecided(hook, field, func(ctx context.Context) AnyResult {
		for i, lookup := range looked {
			req := sessionKeyed(h.request(fmt.Sprint(field, "-lookup-", i), other))
			_, err := h.callWith(ctx, req, func(ctx context.Context) (AnyResult, error) {
				lookup(ctx)
				return cacheTestIntResult(req.ResultCall, 1), nil
			})
			require.NoError(h.t, err)
		}
		return nil
	})
	return decided, res
}

// A function has a step for each lookup that the workspace's lock can pin, and none for the
// lock as a whole. It has one record for the calls that find in the lock what its lookups
// returned, and one more, if the lock pinned some of them not, for those that find no more
// there than it did.
func TestAFunctionHasAStepForEachLookup(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	var asked atomic.Int32
	hook := lockHook("fn", h.published("ws", 1), &asked, func(context.Context) (string, error) { return "lock", nil })
	look := func(name, value string, pinned bool) func(context.Context) {
		return func(ctx context.Context) { MarkWorkspaceLookup(ctx, name, value, pinned) }
	}
	decided, res := lookupsOf(h, hook, "fn",
		look("pinned", "1", true),
		look("not pinned", "2", false),
		look("nothing", "", false),
		// the session has the pin of the first call that made the lookup, which the lock
		// didn't have
		look("not pinned", "2", false),
	)
	require.Empty(t, decided.ReadUnrecorded, decided.ReadUnrecordedCall)
	require.Zero(t, asked.Load(), "nothing read all of the lock")

	plan := h.onlyPlan(hook)
	require.Len(t, plan.Steps, 3)
	require.False(t, plan.lock)
	// found is what a call is answered with that finds these pins in its lock
	found := func(pins map[string]string) []sharedResultID {
		call := &ReadPlanCall{
			WorkspaceLockIdentity: func(context.Context) (string, error) { return "another lock", nil },
			WorkspaceLockPin: func(_ context.Context, name string) (string, bool, error) {
				pin, ok := pins[name]
				return pin, ok, nil
			},
		}
		var answers []string
		for _, step := range plan.Steps {
			require.Equal(t, ReadStepWorkspaceLock, step.Kind)
			answer, err := call.lockAnswer(h.ctx, step)
			require.NoError(t, err)
			answers = append(answers, answer)
		}
		return h.find(hook.base, plan, answers...)
	}
	for _, tc := range []struct {
		name string
		pins map[string]string
		hit  bool
	}{
		{"the lock as it was", map[string]string{"pinned": "1"}, true},
		{"with what the function looked up", map[string]string{"pinned": "1", "not pinned": "2"}, true},
		{"with a pin of something else", map[string]string{"pinned": "1", "not pinned": "2", "else": "3"}, true},
		{"with another pin", map[string]string{"pinned": "3", "not pinned": "2"}, false},
		{"with another than what the function looked up", map[string]string{"pinned": "1", "not pinned": "3"}, false},
		{"without the pin that the function had", map[string]string{"not pinned": "2"}, false},
		{"with none", nil, false},
		{"with a pin where the function found nothing", map[string]string{"pinned": "1", "nothing": "4"}, false},
	} {
		if tc.hit {
			require.Equal(t, []sharedResultID{resultID(res)}, found(tc.pins), tc.name)
		} else {
			require.Empty(t, found(tc.pins), tc.name)
		}
	}
}

// A function whose lookups were all pinned has one record, and one that looked nothing up
// for a pin to say has one as well.
func TestAFunctionWhoseLockSaidAllHasOneRecord(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		value   string
		pinned  bool
		records int
	}{
		"pinned":     {"1", true, 1},
		"nothing":    {"", false, 1},
		"not pinned": {"1", false, 2},
	} {
		h := newCollectorTest(t)
		var asked atomic.Int32
		hook := lockHook("fn", h.published("ws", 1), &asked, func(context.Context) (string, error) { return "lock", nil })
		lookupsOf(h, hook, "fn", func(ctx context.Context) { MarkWorkspaceLookup(ctx, "image", tc.value, tc.pinned) })
		_, terms := h.plans(hook.base)
		require.Equal(t, []int{tc.records}, terms, name)
	}
}

// What a lookup found in the lock of its session is what the function of that session read,
// though the result is an entry that a session with another lock was answered with too.
func TestALookupIsOfTheSessionThatMadeIt(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	image := h.published("image", 5)
	lookup := func(ctx context.Context, session string, pinned bool) {
		req := h.request("lookup", nil)
		req.ImplicitInputs = append(req.ImplicitInputs, strArg(PerSessionInput.Name, session))
		res, err := h.c.GetOrInitCall(ctx, session, h.srv, req, func(ctx context.Context) (AnyResult, error) {
			MarkWorkspaceLookup(ctx, "image", "1", pinned)
			return image, nil
		})
		require.NoError(t, err)
		require.Equal(t, resultID(image), resultID(res))
	}
	lookup(engine.ContextWithClientMetadata(h.ctx, &engine.ClientMetadata{ClientID: "other-client", SessionID: "other-session"}), "other-session", false)

	var asked atomic.Int32
	hook := lockHook("fn", h.published("ws", 1), &asked, func(context.Context) (string, error) { return "lock", nil })
	_, decided := h.functionDecided(hook, "fn", func(ctx context.Context) AnyResult {
		lookup(ctx, "test-session", true)
		lookup(ctx, "test-session", true)
		return nil
	})
	require.Empty(t, decided.ReadUnrecorded, decided.ReadUnrecordedCall)
	_, terms := h.plans(hook.base)
	require.Equal(t, []int{1}, terms, "the lock pinned it")
}

// Two lookups of one name that returned two things are no reads of one lock. One that came
// to nothing, as one that failed, says nothing against another.
func TestWhatLookupsOfOneNameReturnedIsKeptOnce(t *testing.T) {
	t.Parallel()
	look := func(value string, pinned bool) commitReads {
		return commitReads{lookups: map[string]lockLookup{"image": {value: value, pinned: pinned}}}
	}
	for _, tc := range []struct {
		name       string
		a, b, want commitReads
	}{
		{"none", commitReads{}, look("1", false), look("1", false)},
		{"the same", look("1", false), look("1", false), look("1", false)},
		{"nothing first", look("", false), look("1", false), look("1", false)},
		{"nothing then", look("1", true), look("", false), look("1", true)},
	} {
		require.Equal(t, tc.want, tc.a.and(tc.b), tc.name)
	}
	for _, other := range []commitReads{look("2", false), look("1", true)} {
		first := look("1", false)
		require.NotZero(t, first.and(other).bits&readMarkUncheckable)
		require.Equal(t, look("1", false), first, "what is added to is not changed")
	}
	// So it is for a call whose key names all else that it reads of the commit.
	marks := &readMarks{lockOnly: true}
	for _, reads := range []commitReads{{bits: readMarkAmbientRevision}, look("1", false), look("1", false)} {
		marks.add(reads)
	}
	require.Equal(t, look("1", false), marks.load())
	marks.add(look("2", false))
	require.Equal(t, readMarkUncheckable, marks.load().bits)
	both := look("1", false).and(commitReads{lookups: map[string]lockLookup{"ref": {value: "2"}}})
	require.Len(t, both.lookups, 2)
	require.False(t, both.none())
	require.True(t, both.without(readMarkWorkspaceLock).none())
}

// A function that looked up what the workspace's lock pins is answered in a later session
// that finds the same: the pin that it had, what it looked up itself where it had none, or,
// where it had none, no pin still, as a tag is not looked up again for a function that is
// cached. It runs where the lock pins another thing, and one that had the pin runs where the
// lock has none.
func TestAFunctionIsAnsweredWhereItsLookupsFindTheSame(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	var live atomic.Int32
	Fields[cacheTestQuery]{
		NodeFunc("image", func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ struct{}) (Int, error) {
			w.mu.Lock()
			defer w.mu.Unlock()
			found, pinned := w.pinsAt[1]["image"]
			if !pinned {
				found = int(live.Load())
			}
			MarkWorkspaceLookup(ctx, "image", strconv.Itoa(found), pinned)
			return NewInt(found), nil
		}).WithInput(PerSessionInput).World(WorldNeutral),
	}.Install(w.srv)
	pulls := NodeFunc("pulls", func(ctx context.Context, _ ObjectResult[*cacheTestObject], _ struct{ Tag string }) (Int, error) {
		run := int(w.fns.Add(1))
		var out Int
		err := w.srv.Select(context.WithValue(ctx, activeCommit{}, 1), w.srv.Root(), &out, Selector{Field: "image"})
		return NewInt(run*1000 + int(out)), err
	})
	pulls.Spec.ReadMetadata.PlanHook = &serveHook{w: w, base: digest.FromString("pulls")}
	Fields[*cacheTestObject]{pulls}.Install(w.srv)

	for i, tc := range []struct {
		name string
		tag  string
		pins map[string]int
		live int
		want int
		hit  bool
	}{
		{"nothing is pinned", "t", nil, 5, 1005, false},
		{"nothing is pinned, and the tag moved", "t", nil, 6, 1005, true},
		{"what it looked up is pinned", "t", map[string]int{"image": 5}, 6, 1005, true},
		{"beside another", "t", map[string]int{"image": 5, "else": 1}, 6, 1005, true},
		{"another image is pinned", "t", map[string]int{"image": 7}, 6, 2007, false},
		{"it still is", "t", map[string]int{"image": 7, "else": 1}, 6, 2007, true},
		{"a function that had a pin", "u", map[string]int{"image": 5}, 6, 3005, false},
		{"and has it no more", "u", nil, 6, 4006, false},
		{"it has looked it up now", "u", nil, 8, 4006, true},
		{"the first pin is back", "u", map[string]int{"image": 5}, 8, 3005, true},
	} {
		w.setLock(1, fmt.Sprint("lock ", i), tc.pins)
		live.Store(int32(tc.live))
		got, res := w.valueIn(w.session(fmt.Sprint("session-", i), false), 1, "pulls", tc.tag)
		require.Equal(t, tc.want, got, tc.name)
		require.Equal(t, tc.hit, res.HitCache(), tc.name)
	}
}
