package dagql

import (
	"context"
	"fmt"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

// What a run says of its lookups goes with its requests, to whatever they start in turn, until
// what starts a function takes it back.
func TestLiveLookupsGoWithTheRunContext(t *testing.T) {
	t.Parallel()
	scopeOf := func(ctx context.Context) string {
		t.Helper()
		scope, err := CacheScopeInput.Resolver(ctx, nil)
		require.NoError(t, err)
		return scope.(String).String()
	}
	pinned := WithNamedPerClientCacheScope(t.Context(), "another lock")
	require.False(t, LiveLookups(pinned))
	require.Equal(t, pinned, WithoutLiveLookups(pinned))

	live := WithLiveLookups(pinned, "run")
	require.True(t, LiveLookups(live))
	require.Equal(t, "run", scopeOf(live))

	// An exec that the work made can run once the work is over.
	kept := CurrentRunContext(live).WithoutWork()
	request := ContextWithRunContext(t.Context(), kept)
	require.True(t, LiveLookups(request))
	require.Equal(t, "run", scopeOf(request))
	require.True(t, LiveLookups(ContextWithRunContext(request, RunContext{})), "what a run context doesn't have stays")

	// The process of a function makes the lookups of the function, and not those of what
	// started it.
	function := CurrentRunContext(live)
	started := CurrentRunContext(WithoutLiveLookups(live))
	require.False(t, LiveLookups(ContextWithRunContext(t.Context(), started)))
	require.True(t, LiveLookups(ContextWithRunContext(t.Context(), started.WithReadsOf(function))))
	require.False(t, LiveLookups(ContextWithRunContext(t.Context(), function.WithReadsOf(started))))

	keyed := WithWorkspaceLockKeyed(live)
	require.True(t, LiveLookups(keyed), "the key of a call names the lock where the lookups are not live")
	require.Equal(t, "run", scopeOf(keyed))
}

// A call that runs code is not answered with what was found live where the lock pins the lookups
// of the code, nor the other way around, whichever run was first, and also where the code's
// lookups are those of a call with a TTL, which tells nothing of them.
func TestKeyByLiveLookups(t *testing.T) {
	t.Parallel()
	for _, liveFirst := range []bool{false, true} {
		s := newScopedTest(t)
		over := func(ctx context.Context, name string) (String, error) {
			s.noteRun(name)
			var out String
			err := s.srv.Select(ctx, s.srv.Root(), &out, Selector{Field: "daily"})
			return out, err
		}
		Fields[*persistCodecRoot]{
			FuncWithDynamicInputs("daily", func(ctx context.Context, _ *persistCodecRoot, _ struct{}) (String, error) {
				s.noteRun("daily")
				if scope := liveLookupsScope(ctx); scope != "" {
					return NewString("found by " + scope), nil
				}
				return "pinned", nil
			}, func(ctx context.Context, _ ObjectResult[*persistCodecRoot], _ struct{}, req *CallRequest) error {
				req.TTL = 3600
				return KeyByLiveLookups(ctx, req)
			}).IsPersistable(),
			FuncWithDynamicInputs("overDaily", func(ctx context.Context, _ *persistCodecRoot, _ struct{}) (String, error) {
				return over(ctx, "overDaily")
			}, func(ctx context.Context, _ ObjectResult[*persistCodecRoot], _ struct{}, req *CallRequest) error {
				return KeyByLiveLookups(ctx, req)
			}).IsPersistable(),
			// one that runs no code itself, and has the same key wherever it is made
			Func("runsDaily", func(ctx context.Context, _ *persistCodecRoot, _ struct{}) (String, error) {
				return over(ctx, "runsDaily")
			}).IsPersistable(),
		}.Install(s.srv)

		pinned := func() {
			for _, session := range []string{"a", "b"} {
				for _, field := range []string{"overDaily", "daily", "runsDaily"} {
					require.Equal(t, "pinned", s.value(s.in(session, ""), field))
				}
			}
		}
		if !liveFirst {
			pinned()
		}
		for _, scope := range []string{"one", "two", "one"} {
			ctx := WithLiveLookups(s.in("a", ""), scope)
			require.Equal(t, "found by "+scope, s.value(ctx, "overDaily"))
			require.Equal(t, "found by "+scope, s.value(ctx, "daily"))
		}
		if liveFirst {
			require.Equal(t, "found by one", s.value(WithLiveLookups(s.in("a", ""), "one"), "runsDaily"))
		}
		pinned()
		require.Equal(t, 3, s.runs("daily"), "the calls of one scope share a run")
		require.Equal(t, 3, s.runs("overDaily"))
	}
}

// A function that looks up itself what the workspace's lock pins, and not by a call that it
// makes, has a step for the lookup: it is answered where the lock pins the same, and nowhere
// else.
func TestAFunctionHasAStepForItsOwnLookup(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.addFunctions(map[string]func(context.Context, ObjectResult[*cacheTestObject]) (int, error){
		"looksUp": func(ctx context.Context, _ ObjectResult[*cacheTestObject]) (int, error) {
			w.mu.Lock()
			pin := w.pinsAt[1]["own"]
			w.mu.Unlock()
			MarkWorkspaceLookup(ctx, "own", strconv.Itoa(pin), true)
			return pin, nil
		},
	})
	for i, tc := range []struct {
		name string
		pins map[string]int
		want int
		hit  bool
	}{
		{"the first session", map[string]int{"own": 5}, 1005, false},
		{"the same lock", map[string]int{"own": 5}, 1005, true},
		{"another lock with the same pin", map[string]int{"own": 5, "else": 1}, 1005, true},
		{"another pin", map[string]int{"own": 6}, 2006, false},
		{"no pin", nil, 3000, false},
		{"the first pin is back", map[string]int{"own": 5}, 1005, true},
	} {
		w.setLock(1, fmt.Sprint("lock ", i), tc.pins)
		got, res := w.valueIn(w.session(fmt.Sprint("session-", i), false), 1, "looksUp", "t")
		require.Equal(t, tc.want, got, tc.name)
		require.Equal(t, tc.hit, res.HitCache(), tc.name)
	}
}
