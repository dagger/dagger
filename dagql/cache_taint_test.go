package dagql

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/snapshots/config"
)

// export exports res, as to another cache.
func (w *adoptTest) export(res AnyResult) error {
	return w.c.WithExportedValues(w.ctx, ValueSelection{Roots: []AnyResult{res}}, config.RefConfig{}, func(context.Context, *ExportedValues) error { return nil })
}

// taint closes u, an entry that the sessions of w.ctx and of others hold, for a
// mixed run that w.ctx's demand makes, which taints them all.
func (w *adoptTest) taint(others ...context.Context) {
	w.t.Helper()
	a := w.made(w.ctx, "x")
	u := w.made(w.ctx, "y")
	for _, other := range others {
		w.made(other, "y")
	}
	w.evaluate(a)
	w.equate()
	w.losePart(a)
	require.Equal(w.t, "run-2", w.evaluate(u))
}

// A mixed run taints every session given the handle of an entry it closed, and
// no other.
func TestCacheMixedRunTaints(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	second := w.session("second")
	other := w.session("other")
	w.made(other, "z")
	w.taint(second)
	assert.True(t, w.c.sessionTainted("test-session"))
	assert.True(t, w.c.sessionTainted("second"))
	assert.False(t, w.c.sessionTainted("other"))
}

// What a tainted session computes is its own, a run that was going on as it was
// tainted included: no other session is served it, and it is not kept or
// exported.
func TestCacheTaintedSessionsResultIsItsOwn(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	second := w.session("second")
	over := w.selectIn(second, nil, "z")
	running, finish := make(chan struct{}), make(chan struct{})
	w.during = func() {
		close(running)
		<-finish
	}
	ran := make(chan AnyResult, 1)
	go func() {
		res, err := over.(AnyObjectResult).Select(second, w.srv, Selector{Field: "lazy"})
		assert.NoError(t, err)
		ran <- res
	}()
	<-running
	w.taint(second)
	close(finish)
	made := <-ran

	assert.False(t, w.keeps(made))
	assert.ErrorContains(t, w.export(made), "bound to its session")
	require.Equal(t, w.id(made), w.id(w.selectIn(second, over, "lazy")), "its session has it")
	require.NotEqual(t, w.id(made), w.id(w.made(w.session("third"), "z")), "no other has")
	require.NoError(t, w.c.Evaluate(second, made))
	assert.Empty(t, made.cacheSharedResult().ownMixedHandle(), "its step closes nothing: no other session can be served it")

	// And so is what a tainted session computes from then on.
	after := w.selectIn(w.ctx, nil, "p1")
	assert.ErrorContains(t, w.export(after), "bound to its session")
	require.NotEqual(t, w.id(after), w.id(w.selectIn(w.session("fourth"), nil, "p1")))
}

// attachHookValue calls hook as its result attaches, which is after the result
// is indexed.
type attachHookValue struct {
	Int
	hook func(self AnyResult)
}

func (v *attachHookValue) AttachDependencyResults(_ context.Context, self AnyResult, _ func(AnyResult) (AnyResult, error)) ([]AnyResult, error) {
	v.hook(self)
	return nil, nil
}

// So is a result whose session is tainted while the result attaches.
func TestCacheResultAttachingAsItsSessionIsTaintedIsItsOwn(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	second, early := w.session("second"), w.session("early")
	// Nor does its content say that another entry answers the call.
	content := digest.FromString("what both hold")
	kept := cacheTestIntCall("kept")
	held, err := w.c.GetOrInitCall(early, "early", w.srv, &CallRequest{ResultCall: kept.clone()}, func(context.Context) (AnyResult, error) {
		return NewResultForCall(NewInt(1), kept.clone())
	})
	require.NoError(t, err)
	require.NoError(t, w.c.TeachContentDigest(early, held, content))
	frame := cacheTestIntCall("tainted-while-attaching")
	request := func() *CallRequest { return &CallRequest{ResultCall: frame.clone(), IsPersistable: true} }
	made, err := w.c.GetOrInitCall(second, "second", w.srv, request(), func(context.Context) (AnyResult, error) {
		returned := frame.clone()
		returned.ExtraDigests = []call.ExtraDigest{{Label: call.ExtraDigestLabelContent, Digest: content}}
		return NewResultForCall(&attachHookValue{Int: NewInt(1), hook: func(AnyResult) { w.taint(second) }}, returned)
	})
	require.NoError(t, err)

	assert.False(t, w.keeps(made))
	assert.ErrorContains(t, w.export(made), "bound to its session")
	ran := false
	_, err = w.c.GetOrInitCall(w.session("third"), "third", w.srv, request(), func(context.Context) (AnyResult, error) {
		ran = true
		return NewResultForCall(NewInt(2), frame.clone())
	})
	require.NoError(t, err)
	assert.True(t, ran, "no other session has it")
}

// sharedCall makes the call of frame for session, as one that joins a run of
// another session and takes callers of others.
func (w *adoptTest) sharedCall(ctx context.Context, session string, frame *ResultCall, fn func(context.Context) (AnyResult, error)) <-chan cacheTestCallOutcome {
	out := make(chan cacheTestCallOutcome, 1)
	go func() {
		res, err := w.c.GetOrInitCall(ctx, session, w.srv, &CallRequest{ResultCall: frame.clone(), ConcurrencyKey: session, CrossSessionJoin: true}, fn)
		out <- cacheTestCallOutcome{res: res, err: err}
	}()
	return out
}

// No session waits on the run of a session that is tainted by then, before the
// run started or while it goes on: it makes the call itself at once, and takes
// the callers that come after it.
func TestCacheATaintedSessionsRunTakesNoOtherSession(t *testing.T) {
	t.Parallel()

	for _, when := range []string{"before it starts", "while it goes on"} {
		t.Run(when, func(t *testing.T) {
			t.Parallel()

			w := newAdoptTest(t, "")
			producer := w.session("producer")
			if when == "before it starts" {
				w.taint(producer)
			}
			frame := cacheTestIntCall("run-by-a-tainted-session")
			// call has session make the call, in a run that goes on until finish.
			call := func(session string, value int) (out <-chan cacheTestCallOutcome, running chan struct{}, finish func()) {
				running, held := make(chan struct{}), make(chan struct{})
				out = w.sharedCall(w.session(session), session, frame, func(context.Context) (AnyResult, error) {
					close(running)
					<-held
					return NewResultForCall(NewInt(value), frame.clone())
				})
				return out, running, func() { close(held) }
			}
			produced, running, finish := call("producer", 1)
			<-running
			if when == "while it goes on" {
				w.taint(producer)
			}
			other, otherRuns, finishOther := call("other", 2)
			select {
			case <-otherRuns:
			case <-time.After(10 * time.Second):
				t.Fatal("the other session waits on the tainted session's run")
			}
			third, _, _ := call("third", 3)
			require.Eventually(t, func() bool {
				w.c.callsMu.Lock()
				defer w.c.callsMu.Unlock()
				for _, oc := range w.c.ongoingCalls {
					if oc.producerSession == "other" && oc.foreignActive.Load() > 0 {
						return true
					}
				}
				return false
			}, 10*time.Second, time.Millisecond, "a third session joins the other's run")
			finishOther()
			a, b := <-other, <-third
			require.NoError(t, a.err)
			require.NoError(t, b.err)
			assert.Equal(t, a.res.cacheSharedResult().id, b.res.cacheSharedResult().id)
			finish()
			require.NoError(t, (<-produced).err)
		})
	}
}

// A session that waits on a tainted session's run makes the call itself.
func TestCacheTaintedSessionsRunIsNotJoined(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	producer := w.session("producer")
	frame := cacheTestIntCall("tainted-joined")
	running, finish := make(chan struct{}), make(chan struct{})
	produced := w.sharedCall(producer, "producer", frame, func(context.Context) (AnyResult, error) {
		close(running)
		<-finish
		return NewResultForCall(NewInt(1), frame.clone())
	})
	<-running
	var own atomic.Int32
	joined := w.sharedCall(w.session("joiner"), "joiner", frame, func(context.Context) (AnyResult, error) {
		own.Add(1)
		return NewResultForCall(NewInt(2), frame.clone())
	})
	require.Eventually(t, func() bool {
		w.c.callsMu.Lock()
		defer w.c.callsMu.Unlock()
		for _, oc := range w.c.ongoingCalls {
			if oc.foreignActive.Load() > 0 {
				return true
			}
		}
		return false
	}, 10*time.Second, time.Millisecond, "the second session joins the run")
	w.taint(producer)
	close(finish)

	a, b := <-produced, <-joined
	require.NoError(t, a.err)
	require.NoError(t, b.err)
	assert.EqualValues(t, 1, own.Load())
	assert.NotEqual(t, a.res.cacheSharedResult().id, b.res.cacheSharedResult().id)
}

// An entry published before the taint, whose step a tainted session then runs,
// is that session's own from then on: by the value's own body, by its saved
// operation, and when the taint arrives while the body runs.
func TestCacheStepATaintedSessionRunsClosesItsEntry(t *testing.T) {
	t.Parallel()

	for _, how := range []string{"body", "saved operation", "taint while the body runs"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()

			w := newAdoptTest(t, "")
			second := w.session("second")
			w.saved = how == "saved operation"
			z := w.made(second, "z")
			w.saved = false
			holder := w.session("holder")
			w.made(holder, "z")
			require.True(t, w.keeps(z))
			switch how {
			case "body":
				w.taint(second)
				value, ok := UnwrapAs[*adoptTestValue](z)
				require.True(t, ok)
				var closedAsItRan bool
				value.makes = func(context.Context) (string, error) {
					w.c.egraphMu.RLock()
					defer w.c.egraphMu.RUnlock()
					closedAsItRan = z.cacheSharedResult().ownMixedHandle() != ""
					return "held", nil
				}
				require.NoError(t, w.c.Evaluate(second, z))
				assert.True(t, closedAsItRan, "the entry is closed before its step runs")
			case "saved operation":
				cell := z.cacheSharedResult().partGateCell()
				cell.loadOrCreate().managed = true
				cell.active.Store(true)
				w.taint(second)
				require.NoError(t, w.c.Evaluate(second, z))
			default:
				value, ok := UnwrapAs[*adoptTestValue](z)
				require.True(t, ok)
				running, finish := make(chan struct{}), make(chan struct{})
				value.makes = func(context.Context) (string, error) {
					close(running)
					<-finish
					return "held", nil
				}
				done := make(chan error, 1)
				go func() { done <- w.c.Evaluate(second, z) }()
				<-running
				w.taint(second)
				close(finish)
				require.NoError(t, <-done)
			}

			assert.False(t, w.keeps(z))
			assert.ErrorContains(t, w.export(z), "closed for a mixed run")
			require.Equal(t, w.id(z), w.id(w.made(second, "z")), "its session has it")
			require.Equal(t, w.id(z), w.id(w.made(holder, "z")), "one that held it has")
			require.False(t, w.c.sessionTainted("holder"), "the entry's files are of one run")
			require.NotEqual(t, w.id(z), w.id(w.made(w.session("third"), "z")), "no other has")
		})
	}
}

// Nothing a tainted session says of an entry that others can be served is
// taught: not that it answers another call, not its content digest, and not
// that it answers a tainted call that returned it.
func TestCacheTaintedSessionTeachesNothing(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	second := w.session("second")
	early := w.session("early")
	p1 := w.selectIn(early, nil, "p1")
	z := w.made(early, "z")
	w.taint(second)

	taught := cacheTestIntCall("taught-by-a-tainted-session")
	require.NoError(t, w.c.TeachCallEquivalentToResult(second, "second", taught, p1))
	ran := false
	res, err := w.c.GetOrInitCall(w.session("third"), "third", w.srv, &CallRequest{ResultCall: taught.clone()}, func(context.Context) (AnyResult, error) {
		ran = true
		return NewResultForCall(NewInt(2), taught.clone())
	})
	require.NoError(t, err)
	assert.True(t, ran, "the call is not answered with what was taught")
	assert.NotEqual(t, w.id(p1), w.id(res))

	content := digest.FromString("what a tainted session computed")
	require.NoError(t, w.c.TeachContentDigest(second, p1, content))
	assert.NotEqual(t, content, p1.cacheSharedResult().loadResultCall().ContentDigest())
	require.NoError(t, w.c.TeachContentDigest(early, p1, content))
	assert.Equal(t, content, p1.cacheSharedResult().loadResultCall().ContentDigest())

	// A hit of the tainted session's by p1's content teaches nothing of the
	// call it made.
	number := cacheTestIntCall("found-by-content")
	found, err := w.c.GetOrInitCall(early, "early", w.srv, &CallRequest{ResultCall: number.clone()}, func(context.Context) (AnyResult, error) {
		return NewResultForCall(NewInt(1), number.clone())
	})
	require.NoError(t, err)
	its := digest.FromString("the number's content")
	require.NoError(t, w.c.TeachContentDigest(early, found, its))
	byContent := cacheTestIntCall("asks-by-content")
	byContent.ExtraDigests = []call.ExtraDigest{{Label: call.ExtraDigestLabelContent, Digest: its}}
	hit, err := w.c.GetOrInitCall(second, "second", w.srv, &CallRequest{ResultCall: byContent}, func(context.Context) (AnyResult, error) {
		t.Error("the content finds the entry")
		return NewResultForCall(NewInt(2), byContent.clone())
	})
	require.NoError(t, err)
	require.Equal(t, w.id(found), w.id(hit))
	ran = false
	plain := cacheTestIntCall("asks-by-content")
	_, err = w.c.GetOrInitCall(w.session("fifth"), "fifth", w.srv, &CallRequest{ResultCall: plain.clone()}, func(context.Context) (AnyResult, error) {
		ran = true
		return NewResultForCall(NewInt(3), plain.clone())
	})
	require.NoError(t, err)
	assert.True(t, ran, "the call is not answered with what the tainted hit saw")

	// Nor does its span say that a record answers a call with an entry, as it does for a
	// call that is only bound to the entry it returns.
	for _, session := range []string{"early", "second"} {
		bound, ev := cacheTestIntCall("bound in "+session), NewCacheDecision()
		res, err := w.c.GetOrInitCall(w.session(session), session, w.srv, &CallRequest{ResultCall: bound, TTL: 3600, CacheEvidence: ev}, func(context.Context) (AnyResult, error) {
			return found, nil
		})
		require.NoError(t, err)
		require.Equal(t, w.id(found), w.id(res))
		assert.Equal(t, session == "early", ev.CallReads != "", session)
		assert.Equal(t, session == "early", ev.ReuseRecorded, session)
	}

	// The tainted call returns p1, which another call made: a session that
	// asks the same runs it itself.
	require.Equal(t, w.id(p1), w.id(w.selectIn(second, z, "pass")))
	require.NotEqual(t, w.id(p1), w.id(w.selectIn(w.session("fourth"), z, "pass")))
}

// A tainted call can make a new result of another call. No other session's
// result of that call then answers the first one, though the session has its own
// for both.
func TestCacheTaintedSessionsNewResultAnswersNoOtherCall(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	second := w.session("second")
	w.taint(second)
	asked, gave := cacheTestIntCall("asked"), cacheTestIntCall("gave")
	// run makes the call of frame for session, and reports whether it ran, to
	// return a result of made.
	run := func(ctx context.Context, session string, frame, made *ResultCall) (res AnyResult, ran bool) {
		t.Helper()
		res, err := w.c.GetOrInitCall(ctx, session, w.srv, &CallRequest{ResultCall: frame.clone()}, func(context.Context) (AnyResult, error) {
			ran = true
			return NewResultForCall(NewInt(1), made.clone())
		})
		require.NoError(t, err)
		return res, ran
	}
	mine, _ := run(second, "second", asked, gave)
	clean := w.session("clean")
	its, ran := run(clean, "clean", gave, gave)
	require.True(t, ran)
	require.NotEqual(t, w.id(mine), w.id(its))

	_, ran = run(clean, "clean", asked, asked)
	assert.True(t, ran, "the call is not answered with what the tainted one gave")
	for _, frame := range []*ResultCall{asked, gave} {
		again, ran := run(second, "second", frame, frame)
		assert.False(t, ran)
		assert.Equal(t, w.id(mine), w.id(again))
	}
}

// Nor does it after another session has found the first call's entry while the
// entry attached, and then wasn't served it.
func TestCacheHitOnAnAttachingEntryTeachesNothing(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	second, clean := w.session("second"), w.session("clean")
	w.taint(second)
	asked, gave := cacheTestIntCall("asked"), cacheTestIntCall("gave")
	// call makes the call of frame for session, whose run returns what fn does. A
	// call that asks for its result to be kept teaches the graph as it finds one.
	call := func(ctx context.Context, session string, frame *ResultCall, fn func() (AnyResult, error)) error {
		_, err := w.c.GetOrInitCall(ctx, session, w.srv, &CallRequest{ResultCall: frame.clone(), IsPersistable: true}, func(context.Context) (AnyResult, error) { return fn() })
		return err
	}
	attaching, attach := make(chan AnyResult, 1), make(chan struct{})
	produced, waited := make(chan error, 1), make(chan error, 1)
	go func() {
		produced <- call(second, "second", asked, func() (AnyResult, error) {
			return NewResultForCall(&attachHookValue{Int: NewInt(1), hook: func(self AnyResult) {
				attaching <- self
				<-attach
			}}, gave.clone())
		})
	}()
	entry := (<-attaching).cacheSharedResult()
	owners := entry.incomingOwnershipCount.Load()
	ownRun := errors.New("the call runs itself")
	go func() {
		waited <- call(clean, "clean", asked, func() (AnyResult, error) { return nil, ownRun })
	}()
	require.Eventually(t, func() bool { return entry.incomingOwnershipCount.Load() > owners }, 10*time.Second, time.Millisecond, "the clean session finds the entry")
	close(attach)
	require.NoError(t, <-produced)
	require.ErrorIs(t, <-waited, ownRun)

	require.NoError(t, call(clean, "clean", gave, func() (AnyResult, error) { return NewResultForCall(NewInt(2), gave.clone()) }))
	require.ErrorIs(t, call(clean, "clean", asked, func() (AnyResult, error) { return nil, ownRun }), ownRun,
		"the call is not answered with what the clean session has of the other")
}

// Every call of a tainted session reports that it declined reuse, which is what
// keeps the service from recording it.
func TestCacheTaintedSessionsCallsReportDeclinedReuse(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	second := w.session("second")
	w.selectIn(w.session("early"), nil, "p1")
	declined := func(ctx context.Context) bool {
		report := NewCallReport()
		w.selectIn(ContextWithCallReport(ctx, report), nil, "p1")
		return report.ReuseDeclined()
	}
	require.False(t, declined(second))
	w.taint(second)
	assert.True(t, declined(second), "a hit")
	assert.False(t, declined(w.session("third")))
}

// An argument that declares its call to follow from its inputs says nothing of
// them. A declared step that took another's part, and then has to run, closes
// nothing and taints no session, where the same step left undeclared closes its
// entry. Over an input that can differ, the input's second run closes the
// declared step with it, and taints the sessions that hold it.
func TestTaintDeclaringArgument(t *testing.T) {
	t.Parallel()

	reproducible := NamedInput{Name: "reproducible", Value: Boolean(true)}
	setup := func(t *testing.T) (*adoptTest, func(context.Context, AnyResult, ...NamedInput) AnyResult) {
		t.Helper()
		w := newAdoptTest(t, "")
		Fields[*adoptTestValue]{
			NodeFunc("declarable", func(ctx context.Context, _ ObjectResult[*adoptTestValue], _ struct {
				Reproducible bool `default:"false"`
			}) (ObjectResult[*adoptTestValue], error) {
				return NewObjectResultForCurrentCall(ctx, w.srv, &adoptTestValue{
					partTestValue: partTestValue{Name: "value", Parts: map[string]partTestState{"snapshot": {}}},
					steps:         w.steps,
				})
			}).IsPersistable().Args(Arg("reproducible").DeclaresFollowsFromInputs()),
		}.Install(w.srv)
		return w, func(ctx context.Context, input AnyResult, args ...NamedInput) AnyResult {
			t.Helper()
			res, err := input.(AnyObjectResult).Select(ctx, w.srv, Selector{Field: "declarable", Args: args})
			require.NoError(t, err)
			return res
		}
	}
	// open reports whether a session holding nothing of res may be given it.
	open := func(w *adoptTest, res AnyResult) bool {
		w.c.egraphMu.RLock()
		defer w.c.egraphMu.RUnlock()
		return w.c.sessionSatisfiesResourceRequirementsLocked("holds-nothing", res.cacheSharedResult())
	}

	for _, tc := range []struct {
		name   string
		args   []NamedInput
		closes bool
	}{
		{name: "declared", args: []NamedInput{reproducible}},
		{name: "left undeclared", closes: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w, step := setup(t)
			other := w.session("other")
			a := step(other, w.selectIn(other, nil, "x"), tc.args...)
			u := step(w.ctx, w.sel(nil, "y"), tc.args...)
			require.NotEqual(t, w.id(a), w.id(u))
			w.snapshotIn(other, a)
			w.equate()
			w.lose(a)
			require.Equal(t, "run-2", w.evaluate(u))
			assert.Equal(t, tc.closes, w.c.sessionTainted("test-session"))
			assert.Equal(t, !tc.closes, open(w, u))
		})
	}

	t.Run("over an input that can differ", func(t *testing.T) {
		t.Parallel()
		w, step := setup(t)
		other := w.session("other")
		a := w.made(other, "x")
		u := w.made(w.ctx, "y")
		over := step(w.ctx, u, reproducible)
		w.snapshotIn(other, a)
		w.equate()
		w.lose(a)
		require.False(t, w.c.sessionTainted("test-session"))
		require.Equal(t, "run-2", w.evaluate(u))
		assert.True(t, w.c.sessionTainted("test-session"))
		assert.False(t, open(w, over))
	})
}
