package dagql

import (
	"context"
	"testing"
	"time"

	"go.opentelemetry.io/otel/trace"
	"gotest.tools/v3/assert"
)

// ownerScopeTest drives one cache through claims made under owner scopes.
type ownerScopeTest struct {
	t *testing.T
	c *Cache
}

func newOwnerScopeTest(t *testing.T) *ownerScopeTest {
	t.Helper()
	c, err := NewCache(t.Context(), "", nil, nil)
	assert.NilError(t, err)
	return &ownerScopeTest{t: t, c: c}
}

// call obtains the result of the call named field for the session under
// scope, running it if no result exists.
func (s *ownerScopeTest) call(ctx context.Context, sessionID, scope, field string, persistable bool) AnyResult {
	s.t.Helper()
	frame := cacheTestIntCall(field)
	res, err := s.c.GetOrInitCall(WithOwnerScope(ctx, scope), sessionID, noopTypeResolver{}, &CallRequest{ResultCall: frame, IsPersistable: persistable}, func(context.Context) (AnyResult, error) {
		return cacheTestIntResult(frame, 1), nil
	})
	assert.NilError(s.t, err)
	return res
}

func (s *ownerScopeTest) id(res AnyResult) sharedResultID {
	return res.cacheSharedResult().id
}

func (s *ownerScopeTest) registered(res AnyResult) bool {
	s.c.egraphMu.RLock()
	defer s.c.egraphMu.RUnlock()
	_, found := s.c.resultsByID[s.id(res)]
	return found
}

// held reports whether the session's owner scope has an edge to res.
func (s *ownerScopeTest) held(sessionID, scope string, res AnyResult) bool {
	s.c.sessionMu.Lock()
	defer s.c.sessionMu.Unlock()
	if scope == "" {
		_, found := s.c.sessionResultIDsBySession[sessionID][s.id(res)]
		return found
	}
	_, found := s.c.sessionScopedResultIDs[sessionID][scope][s.id(res)]
	return found
}

func (s *ownerScopeTest) count(res AnyResult) int64 {
	return res.cacheSharedResult().incomingOwnershipCount.Load()
}

func TestOwnerScopeEdgesAreRecordedPerScope(t *testing.T) {
	s := newOwnerScopeTest(t)
	ctx := t.Context()
	const session = "edges"

	onlyA := s.call(ctx, session, "a", "only-a", false)
	onlyB := s.call(ctx, session, "b", "only-b", false)
	sessionOwn := s.call(ctx, session, "", "session-own", false)
	shared := s.call(ctx, session, "a", "shared", false)
	sharedAgain := s.call(ctx, session, "b", "shared", false)
	assert.Equal(t, s.id(shared), s.id(sharedAgain))
	// A second claim under the same scope adds nothing.
	s.call(ctx, session, "a", "shared", false)

	assert.Assert(t, s.held(session, "a", onlyA))
	assert.Assert(t, !s.held(session, "b", onlyA))
	assert.Assert(t, !s.held(session, "", onlyA))
	assert.Assert(t, s.held(session, "b", onlyB))
	assert.Assert(t, s.held(session, "", sessionOwn))
	assert.Assert(t, !s.held(session, "a", sessionOwn))
	assert.Assert(t, s.held(session, "a", shared))
	assert.Assert(t, s.held(session, "b", shared))

	// Each scope's edge is an ownership unit of its own.
	assert.Equal(t, s.count(onlyA), int64(1))
	assert.Equal(t, s.count(shared), int64(2))
	assertCacheOwnershipExact(t, s.c)

	ownership := s.c.DebugOwnership()
	assert.Equal(t, len(ownership.Sessions), 1)
	assert.Equal(t, ownership.Sessions[0].Results, 4)
	assert.Equal(t, ownership.Sessions[0].SessionEdges, 1)
	assert.Equal(t, ownership.Sessions[0].OwnerScopes, 2)
	assert.Equal(t, ownership.Sessions[0].ScopedEdges, 4)
}

func TestOwnerScopeReleaseCollectsOnlyWhatTheScopeHeldAlone(t *testing.T) {
	s := newOwnerScopeTest(t)
	ctx := t.Context()
	const session = "release"

	onlyA := s.call(ctx, session, "a", "only-a", false)
	onlyB := s.call(ctx, session, "b", "only-b", false)
	sessionOwn := s.call(ctx, session, "", "session-own", false)
	sharedAB := s.call(ctx, session, "a", "shared-ab", false)
	s.call(ctx, session, "b", "shared-ab", false)
	sharedSession := s.call(ctx, session, "a", "shared-session", false)
	s.call(ctx, session, "", "shared-session", false)
	persisted := s.call(ctx, session, "a", "persisted", true)
	otherSession := s.call(ctx, session, "a", "other-session", false)
	s.call(ctx, "another", "", "other-session", false)

	assert.NilError(t, s.c.ReleaseOwnerScope(ctx, session, "a"))

	assert.Assert(t, !s.registered(onlyA), "what only the scope held is collected")
	assert.Assert(t, s.registered(onlyB))
	assert.Assert(t, s.registered(sessionOwn))
	assert.Assert(t, s.registered(sharedAB), "a result another scope holds survives")
	assert.Equal(t, s.count(sharedAB), int64(1))
	assert.Assert(t, s.registered(sharedSession), "a result the session itself holds survives")
	assert.Assert(t, s.registered(persisted), "a persisted edge keeps its result")
	assert.Assert(t, s.registered(otherSession), "another session's edge keeps its result")
	assert.Assert(t, !s.held(session, "a", sharedAB))
	assertCacheOwnershipExact(t, s.c)

	s.c.sessionMu.Lock()
	_, scopeRecorded := s.c.sessionScopedResultIDs[session]["a"]
	s.c.sessionMu.Unlock()
	assert.Assert(t, !scopeRecorded)

	// The other scope's release collects what the two shared.
	assert.NilError(t, s.c.ReleaseOwnerScope(ctx, session, "b"))
	assert.Assert(t, !s.registered(sharedAB))
	assert.Assert(t, !s.registered(onlyB))
	assert.Assert(t, s.registered(sessionOwn))
	assertCacheOwnershipExact(t, s.c)

	// A released scope can be claimed under again, and released again.
	again := s.call(ctx, session, "a", "only-a", false)
	assert.Assert(t, s.registered(again))
	assert.NilError(t, s.c.ReleaseOwnerScope(ctx, session, "a"))
	assert.Assert(t, !s.registered(again))

	assert.NilError(t, s.c.ReleaseSession(ctx, session))
	assert.Assert(t, !s.registered(sessionOwn))
	assert.Assert(t, !s.registered(sharedSession))
	assert.Assert(t, s.registered(persisted))
	assert.Assert(t, s.registered(otherSession))
	assertCacheOwnershipExact(t, s.c)
}

func TestOwnerScopeReleaseKeepsDependenciesOfHeldResults(t *testing.T) {
	s := newOwnerScopeTest(t)
	ctx := t.Context()
	const session = "deps"

	// A scope builds a value and what it depends on, and hands the value to
	// the session: the value's dependency edge keeps what the scope alone
	// claimed.
	dep := s.call(ctx, session, "tool", "dep", false)
	returned := s.call(ctx, session, "tool", "returned", false)
	exhaust := s.call(ctx, session, "tool", "exhaust", false)
	assert.NilError(t, s.c.AddExplicitDependency(WithOwnerScope(ctx, "tool"), returned, dep, "test"))
	assert.NilError(t, s.c.HoldSessionResult(ctx, session, returned))
	assert.Assert(t, s.held(session, "", returned))

	assert.NilError(t, s.c.ReleaseOwnerScope(ctx, session, "tool"))
	assert.Assert(t, s.registered(returned))
	assert.Assert(t, s.registered(dep), "a held result's dependency survives its scope")
	assert.Assert(t, !s.registered(exhaust))
	assertCacheOwnershipExact(t, s.c)

	// The value still loads by its ID, as the session would load it.
	loaded, err := s.c.loadResultByResultID(ctx, session, nil, uint64(s.id(dep)))
	assert.NilError(t, err)
	assert.Equal(t, s.id(loaded), s.id(dep))

	assert.NilError(t, s.c.ReleaseSession(ctx, session))
	assert.Assert(t, !s.registered(returned))
	assert.Assert(t, !s.registered(dep))
}

func TestOwnerScopeHoldByID(t *testing.T) {
	s := newOwnerScopeTest(t)
	ctx := t.Context()
	const session = "hold-id"

	returned := s.call(ctx, session, "tool", "returned", false)
	held, err := s.c.HoldSessionResultID(WithOwnerScope(ctx, "caller"), session, uint64(s.id(returned)))
	assert.NilError(t, err)
	assert.Assert(t, held)
	assert.Assert(t, s.held(session, "caller", returned))

	assert.NilError(t, s.c.ReleaseOwnerScope(ctx, session, "tool"))
	assert.Assert(t, s.registered(returned))

	assert.NilError(t, s.c.ReleaseOwnerScope(ctx, session, "caller"))
	assert.Assert(t, !s.registered(returned))
	held, err = s.c.HoldSessionResultID(WithOwnerScope(ctx, "caller"), session, uint64(s.id(returned)))
	assert.NilError(t, err)
	assert.Assert(t, !held, "a collected result is not held")
}

func TestOwnerScopeReleaseRunsCleanupOfCollectedResults(t *testing.T) {
	s := newOwnerScopeTest(t)
	ctx := t.Context()
	const session = "cleanup"

	released := map[string]int{}
	make := func(scope, field string) AnyResult {
		frame := cacheTestIntCall(field)
		res, err := s.c.GetOrInitCall(WithOwnerScope(ctx, scope), session, noopTypeResolver{}, &CallRequest{ResultCall: frame}, func(context.Context) (AnyResult, error) {
			return cacheTestIntResultWithOnRelease(frame, 1, func(context.Context) error {
				released[field]++
				return nil
			}), nil
		})
		assert.NilError(t, err)
		return res
	}
	make("tool", "exhaust")
	make("tool", "kept")
	make("", "kept")

	assert.NilError(t, s.c.ReleaseOwnerScope(ctx, session, "tool"))
	assert.Equal(t, released["exhaust"], 1)
	assert.Equal(t, released["kept"], 0)

	assert.NilError(t, s.c.ReleaseSession(ctx, session))
	assert.Equal(t, released["exhaust"], 1)
	assert.Equal(t, released["kept"], 1)
}

func TestOwnerScopeReleasePurgesSessionRecords(t *testing.T) {
	s := newOwnerScopeTest(t)
	ctx := t.Context()
	const session = "records"
	spanned := func(scope string, id byte) context.Context {
		sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{9}, SpanID: trace.SpanID{id}})
		return trace.ContextWithSpanContext(WithOwnerScope(ctx, scope), sc)
	}
	installs := func(scope string, res AnyResult) int {
		s.c.sessionMu.Lock()
		defer s.c.sessionMu.Unlock()
		recorded := s.c.sessionResultInstallSpans[session][scope][s.id(res)]
		if recorded == nil {
			return 0
		}
		n := 0
		for range recorded.all {
			n++
		}
		return n
	}
	lazySpan := func(res AnyResult) bool {
		_, ok := s.c.sessionLazySpanContext(ctx, session, s.id(res))
		return ok
	}
	anchor := func(res AnyResult) bool {
		s.c.sessionMu.Lock()
		defer s.c.sessionMu.Unlock()
		_, ok := s.c.sessionLazyAnchors[session][s.id(res)]
		return ok
	}

	// The scope's calls run under their own spans, as a tool call's do; a
	// result every one of them returns records the latest of them as its
	// installs (sessionResultInstalls).
	exhaust := s.call(spanned("tool", 1), session, "tool", "exhaust", false)
	dep := s.call(spanned("tool", 2), session, "tool", "dep", false)
	returned := s.call(spanned("tool", 3), session, "tool", "returned", false)
	base := s.call(spanned("", 4), session, "", "base", false)
	persisted := s.call(spanned("tool", 6), session, "tool", "persisted", true)
	persistedDep := s.call(spanned("tool", 7), session, "tool", "persisted-dep", false)
	assert.NilError(t, s.c.AddExplicitDependency(WithOwnerScope(ctx, "tool"), persisted, persistedDep, "test"))
	for id := byte(10); id < 30; id++ {
		s.call(spanned("tool", id), session, "tool", "base", false)
	}
	assert.NilError(t, s.c.AddExplicitDependency(WithOwnerScope(ctx, "tool"), returned, dep, "test"))
	assert.NilError(t, s.c.HoldSessionResult(spanned("", 5), session, returned))
	for _, res := range []AnyResult{exhaust, dep, returned, base} {
		s.c.recordSessionLazyAnchor(ctx, session, s.id(res), trace.SpanContext{}, trace.SpanContext{}, nil)
	}

	assert.Equal(t, installs("tool", exhaust), 1)
	assert.Equal(t, installs("tool", base), 1+maxFewInstallSpans)
	assert.Equal(t, installs("", base), 1)
	for _, res := range []AnyResult{exhaust, dep, returned, base} {
		assert.Assert(t, lazySpan(res))
		assert.Assert(t, anchor(res))
	}
	assert.Assert(t, lazySpan(persisted))
	assert.Assert(t, lazySpan(persistedDep))
	before := s.c.DebugOwnership().Sessions[0]
	assert.Equal(t, before.InstallSpans, 6+1+maxFewInstallSpans)

	assert.NilError(t, s.c.ReleaseOwnerScope(ctx, session, "tool"))

	// The scope's installs are gone, on what it held alone and on what the
	// session still holds; the session's own stay.
	assert.Equal(t, installs("tool", exhaust), 0)
	assert.Equal(t, installs("tool", base), 0)
	assert.Equal(t, installs("", base), 1)
	s.c.sessionMu.Lock()
	_, scopeInstalls := s.c.sessionResultInstallSpans[session]["tool"]
	s.c.sessionMu.Unlock()
	assert.Assert(t, !scopeInstalls)
	after := s.c.DebugOwnership().Sessions[0]
	assert.Equal(t, after.InstallSpans, 1)
	assert.Equal(t, after.OwnerScopes, 0)
	assert.Equal(t, after.Results, 2)

	// The collected result's lazy records are gone. Those of the results
	// the session still holds, or reaches through one it holds, stay.
	assert.Assert(t, !lazySpan(exhaust))
	assert.Assert(t, !anchor(exhaust))
	// So are those of the results that outlive the scope out of the
	// session's reach, a persisted result and what it depends on: the
	// session reaches them again only by a claim that records them anew.
	assert.Assert(t, s.registered(persisted))
	assert.Assert(t, s.registered(persistedDep))
	assert.Assert(t, !lazySpan(persisted))
	assert.Assert(t, !lazySpan(persistedDep))
	for _, res := range []AnyResult{dep, returned, base} {
		assert.Assert(t, lazySpan(res))
		assert.Assert(t, anchor(res))
	}
	assert.Equal(t, len(s.c.ResultInstallSpans(ctx, session, base)), 1)
}

// A release of a scope that work still runs under waits for that work: what
// the work obtained under the scope is not collected from under it.
func TestOwnerScopeReleaseWaitsForPinnedWork(t *testing.T) {
	t.Run("an explicit pin", func(t *testing.T) {
		s := newOwnerScopeTest(t)
		ctx := t.Context()
		const session = "pinned"
		stepCtx := WithOwnerScope(ctx, "step")
		res := s.call(ctx, session, "step", "made", false)

		unpinFirst := s.c.PinOwnerScope(stepCtx, session)
		unpinSecond := s.c.PinOwnerScope(stepCtx, session)
		assert.NilError(t, s.c.ReleaseOwnerScope(ctx, session, "step"))
		assert.Assert(t, s.registered(res), "the release waits for the pins")
		assert.Assert(t, s.held(session, "step", res))

		unpinFirst()
		unpinFirst()
		assert.Assert(t, s.registered(res), "unpinning twice counts once")
		unpinSecond()
		assert.Assert(t, !s.registered(res), "the release happens with the last pin")
		assertCacheOwnershipExact(t, s.c)

		// Without a release asked for, a pin leaves the scope as it was.
		res = s.call(ctx, session, "step", "made", false)
		s.c.PinOwnerScope(stepCtx, session)()
		assert.Assert(t, s.registered(res))
		// The session's own scope takes no pin.
		s.c.PinOwnerScope(ctx, session)()
		s.c.sessionMu.Lock()
		pins := len(s.c.sessionScopePins)
		s.c.sessionMu.Unlock()
		assert.Equal(t, pins, 0)
	})

	t.Run("a shared call another caller joined", func(t *testing.T) {
		s := newOwnerScopeTest(t)
		ctx := t.Context()
		const session = "joined"
		outer := cacheTestIntCall("outer")
		started, proceed := make(chan struct{}), make(chan struct{})
		var inner AnyResult
		work := func(ctx context.Context) (AnyResult, error) { //nolint:unparam // GetOrInitCall callback signature
			close(started)
			<-proceed
			// The work goes on under the scope of the caller that started it.
			inner = s.call(ctx, session, CurrentOwnerScope(ctx), "inner", false)
			return cacheTestIntResult(outer, 1), nil
		}
		call := func(ctx context.Context) (AnyResult, error) {
			return s.c.GetOrInitCall(ctx, session, noopTypeResolver{}, &CallRequest{ResultCall: outer, ConcurrencyKey: "shared"}, work)
		}

		starterCtx, cancelStarter := context.WithCancel(WithOwnerScope(ctx, "step"))
		starterDone := make(chan error, 1)
		go func() {
			_, err := call(starterCtx)
			starterDone <- err
		}()
		<-started
		type outcome struct {
			res AnyResult
			err error
		}
		joinerDone := make(chan outcome, 1)
		go func() {
			res, err := call(ctx)
			joinerDone <- outcome{res, err}
		}()
		// Wait for the joiner, so the starter leaving doesn't cancel the work.
		assert.Assert(t, func() bool {
			for range 2000 {
				s.c.callsMu.Lock()
				joined := false
				for _, oc := range s.c.ongoingCalls {
					joined = joined || oc.waiters == 2
				}
				s.c.callsMu.Unlock()
				if joined {
					return true
				}
				time.Sleep(time.Millisecond)
			}
			return false
		}(), "the second caller never joined")

		// The starter gives up and its scope is released, as a step's is.
		cancelStarter()
		assert.ErrorIs(t, <-starterDone, context.Canceled)
		assert.NilError(t, s.c.ReleaseOwnerScope(ctx, session, "step"))

		close(proceed)
		joined := <-joinerDone
		assert.NilError(t, joined.err)
		assert.Assert(t, s.registered(joined.res), "the joiner holds the call's result")
		assert.Assert(t, s.held(session, "", joined.res))
		// What the work obtained under the starter's scope went once it was
		// done, and no sooner.
		assert.Assert(t, inner != nil)
		assert.Assert(t, !s.registered(inner))
		s.c.sessionMu.Lock()
		_, scopeLeft := s.c.sessionScopedResultIDs[session]["step"]
		_, pinLeft := s.c.sessionScopePins[session]["step"]
		s.c.sessionMu.Unlock()
		assert.Assert(t, !scopeLeft)
		assert.Assert(t, !pinLeft)
		assertCacheOwnershipExact(t, s.c)
	})
}

func TestOwnerScopeDefaultIsTheSession(t *testing.T) {
	s := newOwnerScopeTest(t)
	ctx := t.Context()
	const session = "default"

	res := s.call(ctx, session, "", "one", false)
	other := s.call(WithSessionOwnerScope(WithOwnerScope(ctx, "tool")), session, "", "two", false)
	assert.Equal(t, CurrentOwnerScope(ctx), "")
	assert.Equal(t, CurrentOwnerScope(WithOwnerScope(ctx, "tool")), "tool")
	assert.Equal(t, CurrentOwnerScope(WithSessionOwnerScope(WithOwnerScope(ctx, "tool"))), "")

	s.c.sessionMu.Lock()
	scoped := len(s.c.sessionScopedResultIDs)
	own := len(s.c.sessionResultIDsBySession[session])
	s.c.sessionMu.Unlock()
	assert.Equal(t, scoped, 0, "a context naming no scope claims under the session")
	assert.Equal(t, own, 2)

	assert.ErrorContains(t, s.c.ReleaseOwnerScope(ctx, session, ""), "released with the session")
	// Releasing a scope nothing was claimed under changes nothing.
	assert.NilError(t, s.c.ReleaseOwnerScope(ctx, session, "never-used"))
	assert.Assert(t, s.registered(res))
	assert.Assert(t, s.registered(other))
	assertCacheOwnershipExact(t, s.c)

	assert.NilError(t, s.c.ReleaseSession(ctx, session))
	assert.Assert(t, !s.registered(res))
}

func TestOwnerScopeSessionReleaseCoversUnreleasedScopes(t *testing.T) {
	s := newOwnerScopeTest(t)
	ctx := t.Context()
	const session = "session-release"

	onlyA := s.call(ctx, session, "a", "only-a", false)
	shared := s.call(ctx, session, "a", "shared", false)
	s.call(ctx, session, "b", "shared", false)
	s.call(ctx, session, "", "shared", false)
	witness := s.call(ctx, session, "a", "witness", false)
	s.call(ctx, "another", "", "witness", false)
	assert.Equal(t, s.count(shared), int64(3))

	assert.NilError(t, s.c.ReleaseSession(ctx, session))
	assert.NilError(t, s.c.WaitSessionRelease(ctx, session))
	assert.Assert(t, !s.registered(onlyA))
	assert.Assert(t, !s.registered(shared))
	assert.Assert(t, s.registered(witness))
	assert.Equal(t, s.count(witness), int64(1), "each edge is released exactly once")
	assertCacheOwnershipExact(t, s.c)

	s.c.sessionMu.Lock()
	_, scopes := s.c.sessionScopedResultIDs[session]
	s.c.sessionMu.Unlock()
	assert.Assert(t, !scopes)

	// A scope release that loses the race with its session's is a no-op.
	assert.NilError(t, s.c.ReleaseOwnerScope(ctx, session, "a"))
	assert.Equal(t, s.count(witness), int64(1))
	assertCacheOwnershipExact(t, s.c)

	// The released session refuses a new claim under a scope, as it does
	// under the session.
	_, err := s.c.HoldSessionResultID(WithOwnerScope(ctx, "a"), session, uint64(s.id(witness)))
	assert.ErrorIs(t, err, ErrCacheSessionReleased)
}
