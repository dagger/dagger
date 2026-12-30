package dagql

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/snapshots/config"
	"github.com/dagger/dagger/internal/testutil/cachetest"
)

// losePart takes res's snapshot away, so that no source of res's value has it.
func (w *adoptTest) losePart(res AnyResult) {
	w.t.Helper()
	made, ok := UnwrapAs[*adoptTestValue](res)
	require.True(w.t, ok)
	made.mu.Lock()
	defer made.mu.Unlock()
	made.Parts["snapshot"] = partTestState{}
	made.links = nil
	made.rev.Add(1)
}

// made is what lazy made over the input field, as the session of ctx is served
// it.
func (w *adoptTest) made(ctx context.Context, field string) AnyResult {
	w.t.Helper()
	return w.selectIn(ctx, w.selectIn(ctx, nil, field), "lazy")
}

// snapshotIn is the snapshot the session of ctx gets of res.
func (w *adoptTest) snapshotIn(ctx context.Context, res AnyResult) string {
	w.t.Helper()
	require.NoError(w.t, w.c.Evaluate(ctx, res))
	require.NoError(w.t, w.c.Evaluate(ctx, res))
	for _, link := range partTestAppliedLinks(res) {
		if link.Role == "snapshot" {
			return link.RefKey
		}
	}
	w.t.Fatal("no snapshot")
	return ""
}

func (w *adoptTest) keeps(res AnyResult) bool {
	w.c.egraphMu.RLock()
	defer w.c.egraphMu.RUnlock()
	_, found := w.c.persistedEdgesByResult[w.id(res)]
	return found
}

// newClosedTest is an adoptTest whose entry u, made over the input y, has been
// closed for a mixed run. The sessions of w.ctx and second hold it, and so are
// tainted.
func newClosedTest(t *testing.T) (w *adoptTest, second context.Context, u AnyResult) {
	t.Helper()
	w = newAdoptTest(t, "")
	second = w.session("second")
	a := w.made(w.ctx, "x")
	u = w.made(w.ctx, "y")
	w.made(second, "y")
	w.evaluate(a)
	w.equate()
	w.losePart(a)
	require.Equal(t, "run-2", w.evaluate(u))
	return w, second, u
}

// arg is a call argument that names res.
func (w *adoptTest) arg(res AnyResult) *ResultCallRef {
	w.t.Helper()
	ref, err := resultCallRefFromResult(w.ctx, res)
	require.NoError(w.t, err)
	return ref
}

// Two sessions hold an entry, and one takes a lost part of it from a new run of
// its call. Both go on. No other session is served the entry, or what was
// computed from it, and what a holder computes over it from then on is its own.
func TestCachePartFromAnotherRunClosesTheEntry(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	second := w.session("second")
	a, u := w.made(w.ctx, "x"), w.made(w.ctx, "y")
	require.Equal(t, w.id(u), w.id(w.made(second, "y")))
	w.evaluate(a)
	w.equate()
	// Computed from the value u holds, before u has any file.
	before := w.sel(u, "step")
	require.True(t, w.keeps(u))
	require.True(t, w.keeps(before))

	w.losePart(a)
	require.Equal(t, "run-2", w.evaluate(u))
	assert.False(t, w.keeps(u))
	assert.False(t, w.keeps(before))
	// Neither goes to another cache.
	err := w.c.WithExportedValues(w.ctx, ValueSelection{Roots: []AnyResult{u, before}}, config.RefConfig{}, func(context.Context, *ExportedValues) error { return nil })
	assert.ErrorContains(t, err, "closed for a mixed run")
	// Nor is what was computed from it offered as a row the recipient has.
	known := NewKnownRows()
	held := before.cacheSharedResult()
	known.Merged(ExportedRows{Full: map[uint64]RowRevision{uint64(held.id): {
		Replacements: held.replacements,
		Transfer:     held.transferRevision,
		Dependencies: held.dependencyOwnershipRevision,
	}}})
	err = w.c.WithExportedValues(w.ctx, ValueSelection{Roots: []AnyResult{before}, Known: known}, config.RefConfig{}, func(context.Context, *ExportedValues) error { return nil })
	assert.ErrorContains(t, err, "closed for a mixed run")

	// Both sessions go on.
	require.Equal(t, "run-2", w.snapshotIn(second, u))
	require.Equal(t, w.id(u), w.id(w.made(second, "y")))
	require.Equal(t, w.id(before), w.id(w.selectIn(second, u, "step")))

	// What a holder computes now is its own, and it keeps it.
	mine := w.selectIn(second, u, "lazy")
	require.NotEqual(t, w.id(mine), w.id(w.sel(u, "lazy")))
	require.Equal(t, w.id(mine), w.id(w.selectIn(second, u, "lazy")))
	require.False(t, w.keeps(mine))

	// A new session is served the new run, whole, and computes from it.
	third := w.session("third")
	served := w.made(third, "y")
	require.NotEqual(t, w.id(u), w.id(served))
	require.Equal(t, "run-2", w.snapshotIn(third, served))
	require.NotEqual(t, w.id(before), w.id(w.selectIn(third, served, "step")))
	require.EqualValues(t, 2, w.steps.runs.Load())
}

// An entry that took a run shares its V with the entry that ran. What it takes
// from another run isn't lent to the others of its class, and no new session is
// served it, or what was computed from the run before.
func TestCachePartFromAnotherRunStaysOutOfTheClass(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	other := w.session("other")
	a := w.made(other, "x")
	require.NoError(t, w.c.Evaluate(other, a))
	// Two entries take a's run, and neither has a file of its own yet.
	u, v := w.made(w.ctx, "y"), w.made(w.ctx, "z")
	w.equate("x", "y", "z")
	before := w.sel(u, "step")
	aID := w.id(a)
	// The evaluation of a's step ends its operation on the session after it
	// answers Evaluate, and a release that finds an operation active leaves the
	// session's cleanup to it. So wait for the cleanup, or the session may still
	// hold a when only the keeps are to.
	cachetest.ReleaseSessionAndWait(t, other, w.c, "other")
	_, removed, err := w.c.removePersistedEdge(w.ctx, aID)
	require.NoError(t, err)
	require.True(t, removed)
	require.True(t, w.cached(aID), "those that took its run keep it")
	// A restart restores neither keep, and nothing else holds the entry.
	w.c.egraphMu.Lock()
	queue, err := w.c.dropRowHoldsLocked(w.ctx, u.cacheSharedResult(), nil)
	require.NoError(t, err)
	queue, err = w.c.dropRowHoldsLocked(w.ctx, v.cacheSharedResult(), queue)
	require.NoError(t, err)
	releases, err := w.c.collectUnownedResultsLocked(w.ctx, queue)
	w.c.egraphMu.Unlock()
	require.NoError(t, err)
	require.NoError(t, runOnReleaseFuncs(w.ctx, releases))
	require.False(t, w.cached(aID), "the entry that ran is gone")

	require.Equal(t, "run-2", w.evaluate(u))
	// v, of u's V, isn't lent what u took.
	w.evaluate(v)
	// Nor is it told what a call over u returned, though the two share a key.
	overU := w.sel(u, "pass")
	require.NotEqual(t, w.id(overU), w.id(w.sel(v, "pass")))

	for _, field := range []string{"x", "y", "z"} {
		session := w.session("new-" + field)
		served := w.made(session, field)
		require.NotEqual(t, w.id(u), w.id(served), field)
		require.NotEqual(t, w.id(v), w.id(served), field)
		require.NotEqual(t, w.id(before), w.id(w.selectIn(session, served, "step")), field)
	}
}

// A closed entry comes back closed after a restart, though something still
// keeps it.
func TestCachePartFromAnotherRunIsSavedClosed(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "cache.db")
	w := newAdoptTest(t, path)
	a, u := w.made(w.ctx, "x"), w.made(w.ctx, "y")
	w.evaluate(a)
	w.equate()
	w.losePart(a)
	w.evaluate(u)
	id := w.id(u)
	// As what keeps it whatever else happens.
	w.c.egraphMu.Lock()
	w.c.upsertPersistedEdgeLocked(w.ctx, u.cacheSharedResult(), 0, true)
	w.c.egraphMu.Unlock()
	cacheTestReleaseSession(t, w.c, w.ctx)
	require.NoError(t, w.c.Close(context.Background()))

	w = newAdoptTest(t, path)
	restored := w.c.resultsByID[id]
	require.NotNil(t, restored)
	require.False(t, w.c.sessionSatisfiesResourceRequirementsLocked("test-session", restored))
	require.NotEqual(t, id, w.id(w.made(w.ctx, "y")))
}

// A call over a closed entry can return a result that other calls are answered
// with. Nothing says that it answers this one, and no call is told what a
// resolver found by computing over the closed entry.
func TestCacheReturnedResultOverAClosedEntryIsNotTaught(t *testing.T) {
	t.Parallel()

	w, second, u := newClosedTest(t)
	found := w.selectIn(second, nil, "p3")
	require.NoError(t, w.c.TeachCallEquivalentToResult(second, "second", &ResultCall{
		Kind:     ResultCallKindField,
		Type:     NewResultCallType((&cacheTestObject{}).Type()),
		Field:    "pass",
		Receiver: w.arg(u),
	}, found))

	// pass answers each call of it with a result another call made.
	mine := w.selectIn(second, u, "pass")
	require.NotEqual(t, w.id(found), w.id(mine))
	require.NotEqual(t, w.id(mine), w.id(w.sel(u, "pass")))
	require.False(t, w.keeps(mine))
}

// The content digest of a result over a mixed run says of no other entry that
// it answers the result's call, whether it comes with the result or is taught
// later: once the session is gone, another runs the call.
func TestCacheContentOfAResultOverAMixedRunNamesNoOtherEntry(t *testing.T) {
	t.Parallel()

	for _, later := range []bool{false, true} {
		t.Run(fmt.Sprintf("taught later=%t", later), func(t *testing.T) {
			t.Parallel()

			w := newAdoptTest(t, "")
			second, early := w.session("second"), w.session("early")
			content := digest.FromString("what both hold")
			kept := cacheTestIntCall("kept")
			shared, err := w.c.GetOrInitCall(early, "early", w.srv, &CallRequest{ResultCall: kept.clone()}, func(context.Context) (AnyResult, error) {
				return NewResultForCall(NewInt(1), kept.clone())
			})
			require.NoError(t, err)
			require.NoError(t, w.c.TeachContentDigest(early, shared, content))

			frame := cacheTestIntCall("over")
			made := frame.clone()
			if !later {
				made.ExtraDigests = []call.ExtraDigest{{Label: call.ExtraDigestLabelContent, Digest: content}}
			}
			mine, err := w.c.GetOrInitCall(second, "second", w.srv, &CallRequest{ResultCall: frame.clone()}, func(ctx context.Context) (AnyResult, error) {
				NoteOverMixedRun(ctx)
				return NewResultForCall(NewInt(1), made)
			})
			require.NoError(t, err)
			if later {
				require.NoError(t, w.c.TeachContentDigest(second, mine, content))
			}
			id := w.id(mine)
			cacheTestReleaseSession(t, w.c, second)
			require.Nil(t, w.c.resultsByID[id], "the session's result is gone")

			ran := false
			_, err = w.c.GetOrInitCall(w.session("third"), "third", w.srv, &CallRequest{ResultCall: frame.clone()}, func(context.Context) (AnyResult, error) {
				ran = true
				return NewResultForCall(NewInt(2), frame.clone())
			})
			require.NoError(t, err)
			assert.True(t, ran, "the call is not answered with the other entry")
		})
	}
}

// What a resolver borrowed through is read by its run: a new result of the run
// is its session's own, and one the cache already held is left to its calls.
func TestCacheResultBorrowedThroughAClosedEntryIsTheSessionsOwn(t *testing.T) {
	t.Parallel()

	w, second, u := newClosedTest(t)
	var runs atomic.Int32
	borrow := func(ctx context.Context) error { return RequireSessionResourcesOf(ctx, u) }
	Fields[cacheTestQuery]{
		NodeFunc("derived", func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ struct{}) (ObjectResult[*cacheTestObject], error) {
			if err := borrow(ctx); err != nil {
				return ObjectResult[*cacheTestObject]{}, err
			}
			return NewObjectResultForCurrentCall(ctx, w.srv, &cacheTestObject{Value: int(runs.Add(1))})
		}).IsPersistable(),
		NodeFunc("chosen", func(ctx context.Context, self ObjectResult[cacheTestQuery], _ struct{}) (ObjectResult[*cacheTestObject], error) {
			var chosen ObjectResult[*cacheTestObject]
			if err := borrow(ctx); err != nil {
				return chosen, err
			}
			runs.Add(1)
			err := w.srv.Select(ctx, self, &chosen, Selector{Field: "p1"})
			return chosen, err
		}).IsPersistable(),
	}.Install(w.srv)
	third := w.session("third")

	mine := w.selectIn(second, nil, "derived")
	require.False(t, w.keeps(mine))
	require.NotEqual(t, w.id(mine), w.id(w.selectIn(third, nil, "derived")))

	runs.Store(0)
	shared := w.selectIn(third, nil, "p1")
	require.Equal(t, w.id(shared), w.id(w.selectIn(second, nil, "chosen")))
	require.False(t, w.keeps(shared))
	w.selectIn(third, nil, "chosen")
	require.EqualValues(t, 2, runs.Load(), "a new session runs the step itself")
	require.Equal(t, w.id(shared), w.id(w.selectIn(w.session("fourth"), nil, "p1")), "p1 is still everyone's")
}

// A new result can come to hold a closed entry only as it attaches what it
// holds. It is its session's own all the same.
func TestCacheResultHoldingAClosedEntryIsTheSessionsOwn(t *testing.T) {
	t.Parallel()

	w, second, u := newClosedTest(t)
	Fields[cacheTestQuery]{
		NodeFunc("holds", func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ struct{}) (ObjectResult[*cacheTestObject], error) {
			return NewObjectResultForCurrentCall(ctx, w.srv, &cacheTestObject{dependencyResults: []AnyResult{u}})
		}).IsPersistable(),
	}.Install(w.srv)

	mine := w.selectIn(w.ctx, nil, "holds")
	require.False(t, w.keeps(mine))
	require.NotEqual(t, w.id(mine), w.id(w.selectIn(second, nil, "holds")))
}

// The content digest that a new result comes with says that other entries answer
// its call, but not where attaching the result shows that it holds a closed entry.
func TestCacheContentOfAResultHoldingAClosedEntryNamesNoOtherEntry(t *testing.T) {
	t.Parallel()

	for _, holds := range []bool{false, true} {
		t.Run(fmt.Sprintf("holds=%t", holds), func(t *testing.T) {
			t.Parallel()

			w, second, u := newClosedTest(t)
			early, maker := w.session("early"), w.session("maker")
			content := digest.FromString("what both hold")
			frameOf := func(field string) *ResultCall {
				return &ResultCall{Kind: ResultCallKindField, Type: NewResultCallType((&cacheTestObject{}).Type()), Field: field, FollowsFromInputs: true}
			}
			withContent := func(frame *ResultCall) *ResultCall {
				frame.ExtraDigests = []call.ExtraDigest{{Label: call.ExtraDigestLabelContent, Digest: content}}
				return frame
			}
			_, err := w.c.GetOrInitCall(early, "early", w.srv, &CallRequest{ResultCall: frameOf("kept")}, func(context.Context) (AnyResult, error) {
				return NewResultForCall(&cacheTestObject{Value: 1}, withContent(frameOf("kept")))
			})
			require.NoError(t, err)

			value := &cacheTestObject{Value: 1}
			by, session := maker, "maker"
			if holds {
				value.dependencyResults, by, session = []AnyResult{u}, second, "second"
				// This session was tainted by the closing. What the result
				// holds has to bind it without that.
				state, found := w.c.sessionLifecycles.Load("second")
				require.True(t, found)
				state.(*cacheSessionLifecycle).tainted.Store(false)
			}
			made, err := w.c.GetOrInitCall(by, session, w.srv, &CallRequest{ResultCall: frameOf("made")}, func(context.Context) (AnyResult, error) {
				return NewResultForCall(value, withContent(frameOf("made")))
			})
			require.NoError(t, err)
			id := w.id(made)
			cacheTestReleaseSession(t, w.c, by)
			require.False(t, w.cached(id))

			ran := false
			_, err = w.c.GetOrInitCall(w.session("third"), "third", w.srv, &CallRequest{ResultCall: frameOf("made")}, func(context.Context) (AnyResult, error) {
				ran = true
				return NewResultForCall(&cacheTestObject{Value: 2}, frameOf("made"))
			})
			require.NoError(t, err)
			assert.Equal(t, holds, ran)
		})
	}
}

// An entry closed while a call over it is still being answered isn't kept when
// the call's last caller leaves.
func TestCacheEntryClosedBeforeItsCallerLeavesIsNotKept(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	a, u := w.made(w.ctx, "x"), w.made(w.ctx, "y")
	w.evaluate(a)
	w.equate()
	w.c.testBeforeWaiterLeave = func() {
		w.c.testBeforeWaiterLeave = nil
		w.losePart(a)
		require.Equal(t, "run-2", w.evaluate(u))
	}
	before := w.sel(u, "step")
	require.Nil(t, w.c.testBeforeWaiterLeave, "the entry was closed as the call was answered")
	require.False(t, w.keeps(before))
}

// What a module function computed over a closed entry is no record for a call
// at another commit.
func TestCacheCallOverAClosedEntryLeavesNoReadRecord(t *testing.T) {
	t.Parallel()

	h := newCollectorTest(t)
	input, shared := h.published("input", 1), h.published("shared", 2)
	h.c.egraphMu.Lock()
	h.c.closeMixedLocked(input.cacheSharedResult(), "test-session", mixedByPart)
	h.c.egraphMu.Unlock()
	ref, err := resultCallRefFromResult(h.ctx, input)
	require.NoError(t, err)

	hook := newReadHook("fn")
	_, decided := h.functionDecided(hook, "fn", func(context.Context) AnyResult { return shared }, &ResultCallArg{
		Name:  "in",
		Value: &ResultCallLiteral{Kind: ResultCallLiteralKindResultRef, ResultRef: ref},
	})
	require.Equal(t, ReadUnrecordedBoundToSession, decided.ReadUnrecorded)
	plans, _ := h.plans(hook.base)
	require.Empty(t, plans)
}

// A call over a closed entry can end with an entry the cache already held by
// its value's key, which publication adopts. Nothing says that the entry
// answers the call.
func TestCacheAdoptedResultOverAClosedEntryIsNotTaught(t *testing.T) {
	t.Parallel()

	w, second, u := newClosedTest(t)
	shared := w.selectIn(w.session("third"), nil, "p1")
	frame := &ResultCall{
		Kind:     ResultCallKindField,
		Type:     NewResultCallType((&cacheTestObject{}).Type()),
		Field:    "found",
		Receiver: w.arg(u),
	}
	var runs atomic.Int32
	call := func(ctx context.Context, session string) AnyResult {
		t.Helper()
		res, err := w.c.GetOrInitCall(ctx, session, w.srv, &CallRequest{ResultCall: frame.clone()}, func(ctx context.Context) (AnyResult, error) {
			runs.Add(1)
			// The value of another call, which the run found.
			return NewObjectResultForCall(&cacheTestObject{Value: 1}, w.srv, shared.cacheSharedResult().loadResultCall().clone())
		})
		require.NoError(t, err)
		return res
	}
	require.Equal(t, w.id(shared), w.id(call(second, "second")))
	call(w.ctx, "test-session")
	require.EqualValues(t, 2, runs.Load(), "the other holder runs the call itself")
}

// A session can be released while its result over a closed entry is still
// attaching. The other holder, waiting for the attachment, is not given it.
func TestCacheReleasedSessionsResultOverAClosedEntryIsNobodys(t *testing.T) {
	t.Parallel()

	w, second, u := newClosedTest(t)
	frame := &ResultCall{
		Kind:     ResultCallKindField,
		Type:     NewResultCallType((&cacheTestBlockingAttachObj{}).Type()),
		Field:    "attaching",
		Receiver: w.arg(u),
	}
	open := make(chan struct{})
	close(open)
	attaching := &cacheTestBlockingAttachObj{attachStarted: make(chan struct{}), attachRelease: make(chan struct{})}
	producer := make(chan error, 1)
	go func() {
		_, err := w.c.GetOrInitCall(w.ctx, "test-session", w.srv, &CallRequest{ResultCall: frame.clone()}, func(context.Context) (AnyResult, error) {
			return NewResultForCall(attaching, frame.clone())
		})
		producer <- err
	}()
	<-attaching.attachStarted
	published := sharedResultID(attaching.selfID)

	var runs atomic.Int32
	type outcome struct {
		res AnyResult
		err error
	}
	reader := make(chan outcome, 1)
	go func() {
		res, err := w.c.GetOrInitCall(second, "second", w.srv, &CallRequest{ResultCall: frame.clone()}, func(context.Context) (AnyResult, error) {
			runs.Add(1)
			return NewResultForCall(&cacheTestBlockingAttachObj{attachStarted: make(chan struct{}), attachRelease: open}, frame.clone())
		})
		reader <- outcome{res: res, err: err}
	}()
	require.Eventually(t, func() bool {
		w.c.sessionMu.Lock()
		defer w.c.sessionMu.Unlock()
		_, selected := w.c.sessionResultIDsBySession["second"][published]
		return selected
	}, 10*time.Second, time.Millisecond, "the other holder selects the attaching result")
	require.NoError(t, w.c.ReleaseSession(w.ctx, "test-session"))
	close(attaching.attachRelease)

	require.ErrorIs(t, <-producer, ErrCacheSessionReleased)
	got := <-reader
	require.NoError(t, got.err)
	require.EqualValues(t, 1, runs.Load())
	require.NotEqual(t, published, w.id(got.res))
}

// beforeItsClaim runs ask, and runs meanwhile once the run that ask starts has
// published its result and before ask's caller claims it. It returns what ask
// is answered with.
func (w *adoptTest) beforeItsClaim(ask func() (AnyResult, error), meanwhile func()) AnyResult {
	w.t.Helper()
	published, claim := make(chan struct{}), make(chan struct{})
	w.c.testAfterForeignDecisions = func(*ongoingCall) {
		w.c.testAfterForeignDecisions = nil
		close(published)
		<-claim
	}
	var (
		res AnyResult
		err error
	)
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		res, err = ask()
	}()
	select {
	case <-published:
	case <-answered:
		require.FailNow(w.t, "answered with no publication", "%v", err)
	}
	func() {
		defer close(claim)
		meanwhile()
	}()
	<-answered
	require.NoError(w.t, err)
	return res
}

// A session is given the handle of an entry that another closed between the
// publication of its call's run and its claim, so it can load the entry by its
// ID, and it is tainted as a holder is. A session that was answered with nothing
// is still not served the entry.
func TestCacheEntryClosedBeforeItsCallerClaimsIt(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	second, third := w.session("second"), w.session("third")
	y := w.sel(nil, "y")
	// What lazy makes has run its step, which a loss makes it run again.
	w.ran = true
	u := w.beforeItsClaim(func() (AnyResult, error) {
		return y.(AnyObjectResult).Select(w.ctx, w.srv, Selector{Field: "lazy"})
	}, func() {
		held := w.made(second, "y")
		w.losePart(held)
		require.Equal(t, "run-2", w.snapshotIn(second, held))
	})

	loaded, err := w.c.LoadResultByResultID(w.ctx, "test-session", w.srv, uint64(w.id(u)))
	require.NoError(t, err)
	require.Equal(t, w.id(u), w.id(loaded))
	require.True(t, w.c.sessionTainted("test-session"))

	// To load the entry's call frame claims it, and gives no handle.
	_, err = w.c.ResultCallByResultID(third, "third", uint64(w.id(u)))
	require.NoError(t, err)
	_, err = w.c.LoadResultByResultID(third, "third", w.srv, uint64(w.id(u)))
	require.ErrorContains(t, err, "has not bound the session resources this result requires")
	require.False(t, w.c.sessionTainted("third"))
	require.NotEqual(t, w.id(u), w.id(w.made(third, "y")))
}

// So is a session whose call's run adopted an entry computed from one that
// closed before the claim.
func TestCacheAdoptedEntryClosedBeforeItsCallerClaimsIt(t *testing.T) {
	t.Parallel()

	w := newAdoptTest(t, "")
	second := w.session("second")
	w.ran = true
	held := w.made(second, "y")
	over := w.selectIn(second, held, "step")
	frame := &ResultCall{Kind: ResultCallKindField, Type: NewResultCallType((&cacheTestObject{}).Type()), Field: "found"}
	u := w.beforeItsClaim(func() (AnyResult, error) {
		return w.c.GetOrInitCall(w.ctx, "test-session", w.srv, &CallRequest{ResultCall: frame}, func(context.Context) (AnyResult, error) {
			// The value of the other session's call, which the run found.
			return NewObjectResultForCall(&cacheTestObject{Value: 1}, w.srv, over.cacheSharedResult().loadResultCall().clone())
		})
	}, func() {
		w.losePart(held)
		require.Equal(t, "run-2", w.snapshotIn(second, held))
	})
	require.Equal(t, w.id(over), w.id(u))

	loaded, err := w.c.LoadResultByResultID(w.ctx, "test-session", w.srv, uint64(w.id(u)))
	require.NoError(t, err)
	require.Equal(t, w.id(u), w.id(loaded))
	require.True(t, w.c.sessionTainted("test-session"))
}

// callerTest is a closedTest whose fields are functions of a module, or calls
// of core whose resolvers make calls.
type callerTest struct {
	*adoptTest
	second context.Context
	// module has a field's code call as a function's code does: as a client of
	// its own, whose calls carry nothing of the resolver that runs it.
	module bool
	runs   map[string]int
}

// functionCallKey carries, under the calls a module function's code makes,
// what the engine keeps of them on the function call.
type functionCallKey struct{}

func newCallerTest(t *testing.T, w *adoptTest, second context.Context, module bool) *callerTest {
	t.Helper()
	WithOverMixedRunHook(func(ctx context.Context) error {
		if saw, ok := ctx.Value(functionCallKey{}).(*atomic.Bool); ok {
			saw.Store(true)
		}
		return nil
	})(w.c)
	Fields[*adoptTestValue]{
		// snapshot reads the value's part, as a file's contents does.
		NodeFunc("snapshot", func(ctx context.Context, self ObjectResult[*adoptTestValue], _ struct{}) (String, error) {
			for range 2 {
				if err := w.c.Evaluate(ctx, self); err != nil {
					return "", err
				}
			}
			for _, link := range partTestAppliedLinks(self) {
				if link.Role == "snapshot" {
					return NewString(link.RefKey), nil
				}
			}
			return "", errors.New("no snapshot")
		}).IsPersistable(),
	}.Install(w.srv)
	return &callerTest{adoptTest: w, second: second, module: module, runs: map[string]int{}}
}

// function installs name, which returns the string its code makes.
func (f *callerTest) function(name string, code func(context.Context) (string, error)) {
	Fields[cacheTestQuery]{
		NodeFunc(name, func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ struct{}) (String, error) {
			f.runs[name]++
			codeCtx, saw := ctx, &atomic.Bool{}
			if f.module {
				client, err := engine.ClientMetadataFromContext(ctx)
				if err != nil {
					return "", err
				}
				codeCtx = context.WithValue(f.session(client.SessionID), functionCallKey{}, saw)
			}
			value, err := code(codeCtx)
			if saw.Load() {
				NoteOverMixedRun(ctx)
			}
			return NewString(value), err
		}).IsPersistable(),
	}.Install(f.srv)
}

// read selects the fields after self, as a function's code does, and returns
// what the last one is.
func (f *callerTest) read(ctx context.Context, self AnyResult, fields ...string) (AnyResult, error) {
	for _, field := range fields {
		parent := f.srv.Root()
		if self != nil {
			parent = self.(AnyObjectResult)
		}
		res, err := parent.Select(ctx, f.srv, Selector{Field: field})
		if err != nil {
			return nil, err
		}
		self = res
	}
	return self, nil
}

// text is what the function name returns to the session of ctx.
func (f *callerTest) text(ctx context.Context, name string) string {
	f.t.Helper()
	res := f.selectIn(ctx, nil, name)
	value, ok := UnwrapAs[String](res)
	require.True(f.t, ok)
	return string(value)
}

var callerBoundaries = map[string]bool{"core calls": false, "module functions": true}

// A call can read a closed entry and return an entry that every call is
// answered with, chosen by what it read. Its caller, which sees nothing of the
// closed entry in what it was given, has computed over it all the same, and so
// has whatever took that caller's answer.
func TestCacheCallerOfACallOverAClosedEntryIsItsSessions(t *testing.T) {
	t.Parallel()

	for name, module := range callerBoundaries {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			closed, second, _ := newClosedTest(t)
			f := newCallerTest(t, closed, second, module)
			Fields[cacheTestQuery]{
				// chosen reads what lazy made over y, and returns p1, which it
				// would have chosen by what it read.
				NodeFunc("chosen", func(ctx context.Context, self ObjectResult[cacheTestQuery], _ struct{}) (ObjectResult[*cacheTestObject], error) {
					var chosen ObjectResult[*cacheTestObject]
					f.runs["chosen"]++
					codeCtx, saw := ctx, &atomic.Bool{}
					if f.module {
						client, err := engine.ClientMetadataFromContext(ctx)
						if err != nil {
							return chosen, err
						}
						codeCtx = context.WithValue(f.session(client.SessionID), functionCallKey{}, saw)
					}
					if _, err := f.read(codeCtx, nil, "y", "lazy", "step"); err != nil {
						return chosen, err
					}
					err := f.srv.Select(codeCtx, self, &chosen, Selector{Field: "p1"})
					if saw.Load() {
						NoteOverMixedRun(ctx)
					}
					return chosen, err
				}).IsPersistable(),
			}.Install(f.srv)
			// inner makes a string from chosen's choice alone, which outer and
			// other each take.
			f.function("inner", func(ctx context.Context) (string, error) {
				res, err := f.read(ctx, nil, "chosen")
				if err != nil {
					return "", err
				}
				return fmt.Sprint(res.Unwrap().(*cacheTestObject).Value), nil
			})
			for _, outer := range []string{"outer", "other"} {
				f.function(outer, func(ctx context.Context) (string, error) {
					res, err := f.read(ctx, nil, "inner")
					if err != nil {
						return "", err
					}
					value, _ := UnwrapAs[String](res)
					return outer + " " + string(value), nil
				})
			}
			third := f.session("third")
			f.selectIn(third, nil, "p1")

			// A holder's calls are its own, and the second of its callers takes
			// the string it already has, which still says what it is.
			require.Equal(t, "outer 1", f.text(f.second, "outer"))
			require.Equal(t, "other 1", f.text(f.second, "other"))
			require.Equal(t, map[string]int{"chosen": 1, "inner": 1, "outer": 1, "other": 1}, f.runs)

			require.Equal(t, "other 1", f.text(third, "other"))
			require.Equal(t, map[string]int{"chosen": 2, "inner": 2, "outer": 1, "other": 2}, f.runs, "nothing of the holder's answers a new session")
			// What the new session made is everyone's.
			require.Equal(t, "other 1", f.text(f.session("fourth"), "other"))
			require.Equal(t, 2, f.runs["other"])
		})
	}
}

// A function reads a step's answer, then a part of it that is lost, which the
// step's new run makes. What it returns is made of both runs.
func TestCacheFunctionOverAPartItLostRunsAgainForOthers(t *testing.T) {
	t.Parallel()

	for name, module := range callerBoundaries {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			w := newAdoptTest(t, "")
			second := w.session("second")
			a := w.made(w.ctx, "x")
			w.made(w.ctx, "y")
			w.evaluate(a)
			w.equate()
			f := newCallerTest(t, w, second, module)
			lose := func() { f.losePart(a) }
			f.function("fn", func(ctx context.Context) (string, error) {
				made, err := f.read(ctx, nil, "y", "lazy")
				if err != nil {
					return "", err
				}
				answer, err := f.read(ctx, made, "step")
				if err != nil {
					return "", err
				}
				if lose != nil {
					lose()
					lose = nil
				}
				part, err := f.read(ctx, made, "snapshot")
				if err != nil {
					return "", err
				}
				snapshot, _ := UnwrapAs[String](part)
				return fmt.Sprintf("%d %s", answer.Unwrap().(*cacheTestObject).Value, snapshot), nil
			})

			first := f.text(f.second, "fn")
			require.Equal(t, "1 run-2", first)
			require.Equal(t, first, f.text(f.second, "fn"))
			third := f.session("third")
			require.Equal(t, "2 run-2", f.text(third, "fn"), "the new run's answer and its part")
			require.Equal(t, 2, f.runs["fn"])
		})
	}
}
