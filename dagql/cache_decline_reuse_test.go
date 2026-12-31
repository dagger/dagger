package dagql

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql/call"
)

// declineReuseTest makes the calls a prompting function's results are made by:
// the resolver answers with how many times it has run, and declines reuse.
type declineReuseTest struct {
	t   *testing.T
	ctx context.Context
	c   *Cache
	srv *Server
}

func newDeclineReuseTest(t *testing.T) *declineReuseTest {
	ctx, c, srv := persistedListTestCache(t, filepath.Join(t.TempDir(), "cache.db"))
	return &declineReuseTest{t: t, ctx: ctx, c: c, srv: srv}
}

func (s *declineReuseTest) session(name string) context.Context {
	return currentEntryTestSession(s.ctx, s.c, name)
}

func (s *declineReuseTest) frame(field string) *ResultCall {
	return &ResultCall{Kind: ResultCallKindField, Field: field, Type: NewResultCallType(String("").Type())}
}

func (s *declineReuseTest) get(ctx context.Context, session string, req *CallRequest, fn func(context.Context) (AnyResult, error)) AnyResult {
	s.t.Helper()
	res, err := s.c.GetOrInitCall(ctx, session, s.srv, req, fn)
	require.NoError(s.t, err)
	return res
}

// ask makes the call of field that declines reuse, as a function that prompts
// does once the user answers. The report is the call's.
func (s *declineReuseTest) ask(ctx context.Context, session, field string, runs *atomic.Int64) (AnyResult, *CallReport) {
	s.t.Helper()
	frame := s.frame(field)
	req := &CallRequest{ResultCall: frame, IsPersistable: true}
	report := NewCallReport()
	res := s.get(ContextWithCallReport(ctx, report), session, req, func(ctx context.Context) (AnyResult, error) {
		DeclineReuse(ctx)
		return NewResultForCall(String(fmt.Sprintf("answer %d", runs.Add(1))), frame)
	})
	return res, report
}

// plain makes the call of field that doesn't decline reuse, with the TTL. The
// report is the call's.
func (s *declineReuseTest) plain(ctx context.Context, session, field string, ttl int64, runs *atomic.Int64) (AnyResult, *CallReport) {
	s.t.Helper()
	frame := s.frame(field)
	req := &CallRequest{ResultCall: frame, IsPersistable: true, TTL: ttl}
	report := NewCallReport()
	res := s.get(ContextWithCallReport(ctx, report), session, req, func(context.Context) (AnyResult, error) {
		return NewResultForCall(String(fmt.Sprintf("plain %d", runs.Add(1))), frame)
	})
	return res, report
}

func (s *declineReuseTest) recipe(res AnyResult) digest.Digest {
	s.t.Helper()
	dig, err := res.cacheSharedResult().loadResultCall().deriveRecipeDigest(s.c)
	require.NoError(s.t, err)
	return dig
}

// indexedUnder returns the entry the recipe index names for recipe.
func (s *declineReuseTest) indexedUnder(recipe digest.Digest) sharedResultID {
	s.c.egraphMu.RLock()
	defer s.c.egraphMu.RUnlock()
	return sharedResultID(s.c.graph.Current(recipe))
}

func (s *declineReuseTest) expiresAt(res AnyResult) int64 {
	s.c.egraphMu.RLock()
	defer s.c.egraphMu.RUnlock()
	return res.cacheSharedResult().expiresAtUnix
}

func (s *declineReuseTest) child(ctx context.Context, session string, parent AnyResult, runs *atomic.Int64) AnyResult {
	s.t.Helper()
	shared := parent.cacheSharedResult()
	frame := s.frame("child")
	frame.Receiver = &ResultCallRef{ResultID: uint64(shared.id), shared: shared}
	return s.get(ctx, session, &CallRequest{ResultCall: frame, IsPersistable: true}, func(context.Context) (AnyResult, error) {
		runs.Add(1)
		return NewResultForCall(String("child"), frame)
	})
}

// Two calls of one field that declined reuse run twice, in one session and in
// another, and answer with results of their own, found under a recipe of their
// own: no recipe the call's request names finds one, so no call is answered by
// another's result. A call that doesn't decline is answered by the first's, as
// before.
func TestDeclineReuseKeepsEveryCallApart(t *testing.T) {
	s := newDeclineReuseTest(t)
	var runs atomic.Int64
	s1, s2 := s.session("session-1"), s.session("session-2")
	// A session that is answered as it was before (PreferAnswers) is no
	// different.
	s.c.PreferAnswers("session-1")

	first, firstReport := s.ask(s1, "session-1", "ask", &runs)
	second, secondReport := s.ask(s1, "session-1", "ask", &runs)
	third, _ := s.ask(s2, "session-2", "ask", &runs)

	require.EqualValues(t, 3, runs.Load(), "every call runs its resolver")
	results := []AnyResult{first, second, third}
	recipes := map[digest.Digest]bool{}
	ids := map[sharedResultID]bool{}
	for i, res := range results {
		require.False(t, res.HitCache(), "call %d is no hit", i+1)
		require.Equal(t, String(fmt.Sprintf("answer %d", i+1)), res.Unwrap())
		recipes[s.recipe(res)] = true
		ids[res.cacheSharedResult().id] = true
		require.Equal(t, res.cacheSharedResult().id, s.indexedUnder(s.recipe(res)), "result %d is found under its own recipe", i+1)
		require.Zero(t, s.expiresAt(res), "a result that declined reuse stays alive: it doesn't expire")
		require.True(t, res.cacheSharedResult().persistDeclined, "a result that declined reuse isn't persisted")
		var stamped bool
		for _, input := range res.cacheSharedResult().loadResultCall().ImplicitInputs {
			stamped = stamped || input.Name == PerCallInput.Name
		}
		require.True(t, stamped, "the result's frame carries the input that makes its recipe its own")
	}
	require.Len(t, recipes, 3, "each result has a recipe of its own")
	require.Len(t, ids, 3, "each call has a result of its own")
	require.True(t, firstReport.ReuseDeclined())
	require.True(t, secondReport.ReuseDeclined())

	requestRecipe, err := s.frame("ask").deriveRecipeDigest(s.c)
	require.NoError(t, err)
	require.Zero(t, s.indexedUnder(requestRecipe), "the request's own recipe names no result")

	var plainRuns atomic.Int64
	plain1, plainReport := s.plain(s1, "session-1", "plain", 0, &plainRuns)
	plain2, _ := s.plain(s1, "session-1", "plain", 0, &plainRuns)
	require.EqualValues(t, 1, plainRuns.Load(), "a call that doesn't decline reuse is answered by the first's")
	require.True(t, plain2.HitCache())
	require.Equal(t, plain1.cacheSharedResult().id, plain2.cacheSharedResult().id)
	require.False(t, plainReport.ReuseDeclined())
}

// The calls made on a result that declined reuse are cached as any call is:
// they name the result by its own recipe, so a second call on it is a hit, and
// a call on another call's result is not.
func TestDeclineReuseResultsCacheTheCallsMadeOnThem(t *testing.T) {
	s := newDeclineReuseTest(t)
	var asks, childRuns atomic.Int64
	s1 := s.session("session-1")
	first, _ := s.ask(s1, "session-1", "ask", &asks)
	second, _ := s.ask(s1, "session-1", "ask", &asks)

	one := s.child(s1, "session-1", first, &childRuns)
	again := s.child(s1, "session-1", first, &childRuns)
	require.EqualValues(t, 1, childRuns.Load())
	require.True(t, again.HitCache(), "a second call on the same result is a hit")
	require.Equal(t, one.cacheSharedResult().id, again.cacheSharedResult().id)

	other := s.child(s1, "session-1", second, &childRuns)
	require.EqualValues(t, 2, childRuns.Load(), "a call on the other result runs")
	require.False(t, other.HitCache())
	require.NotEqual(t, one.cacheSharedResult().id, other.cacheSharedResult().id)
}

// A call that declines reuse and returns a result the cache already holds
// leaves that result as it is for every other caller: it keeps its expiry,
// though the declining call has a shorter TTL, its recipe stays the one it
// had, and it isn't taught the call's request, so the call runs again.
func TestDeclineReuseLeavesAHeldResultAlone(t *testing.T) {
	s := newDeclineReuseTest(t)
	s1 := s.session("session-1")
	s.c.PreferAnswers("session-1")
	var heldRuns, asks atomic.Int64
	held, _ := s.plain(s1, "session-1", "held", 3600, &heldRuns)
	expiry := s.expiresAt(held)
	require.NotZero(t, expiry)
	heldRecipe := s.recipe(held)

	ask := func() (AnyResult, *CallReport) {
		frame := s.frame("ask")
		req := &CallRequest{ResultCall: frame, IsPersistable: true, TTL: 1}
		report := NewCallReport()
		res := s.get(ContextWithCallReport(s1, report), "session-1", req, func(ctx context.Context) (AnyResult, error) {
			asks.Add(1)
			DeclineReuse(ctx)
			res, _ := s.plain(ctx, "session-1", "held", 3600, &heldRuns)
			return res, nil
		})
		return res, report
	}
	first, firstReport := ask()
	require.Equal(t, held.cacheSharedResult().id, first.cacheSharedResult().id, "the call returns the held result")
	require.True(t, firstReport.ReuseDeclined(), "the call declined reuse, whatever it returned")
	require.Equal(t, expiry, s.expiresAt(held), "the declining call's TTL doesn't shorten the held result's expiry")
	require.Equal(t, heldRecipe, s.recipe(held), "the held result keeps its recipe")
	require.Equal(t, held.cacheSharedResult().id, s.indexedUnder(heldRecipe))
	require.False(t, held.cacheSharedResult().persistDeclined, "the held result isn't declined for the others")

	ask()
	require.EqualValues(t, 2, asks.Load(), "the held result wasn't taught the call: it runs again")
	require.EqualValues(t, 1, heldRuns.Load())
}

// A call under CallScopes reports that a call it made declined reuse, so the
// resolver that stands for such calls declines reuse too: it runs for every
// call. A resolver over calls that didn't decline is reused as before.
func TestDeclineReuseReachesTheCallsThatStandForTheCall(t *testing.T) {
	s := newDeclineReuseTest(t)
	s1 := s.session("session-1")

	var asks, wrapperRuns atomic.Int64
	wrapper := func(ctx context.Context, field string, decline bool) (AnyResult, *CallReport) {
		frame := s.frame(field)
		req := &CallRequest{ResultCall: frame, IsPersistable: true}
		report := NewCallReport()
		res := s.get(ContextWithCallReport(ctx, report), "session-1", req, func(ctx context.Context) (AnyResult, error) {
			wrapperRuns.Add(1)
			scoped, scopes := WithCallScopes(ctx)
			if decline {
				s.ask(scoped, "session-1", "ask", &asks)
			} else {
				s.plain(scoped, "session-1", "plain", 0, &asks)
			}
			if scopes.ReuseDeclined() {
				DeclineReuse(ctx)
			}
			return NewResultForCall(String(field), frame)
		})
		return res, report
	}

	outer, scopes := WithCallScopes(s1)
	wrapper(outer, "over-asks", true)
	require.True(t, scopes.ReuseDeclined(), "the caller learns that the call it made declined reuse")
	second, secondReport := wrapper(s1, "over-asks", true)
	require.EqualValues(t, 2, wrapperRuns.Load(), "a resolver over a call that declined reuse runs for every call")
	require.False(t, second.HitCache())
	require.True(t, secondReport.ReuseDeclined())

	wrapperRuns.Store(0)
	outer, scopes = WithCallScopes(s1)
	wrapper(outer, "over-plain", false)
	require.False(t, scopes.ReuseDeclined())
	again, againReport := wrapper(s1, "over-plain", false)
	require.EqualValues(t, 1, wrapperRuns.Load(), "a resolver over calls that didn't decline is reused")
	require.True(t, again.HitCache())
	require.False(t, againReport.ReuseDeclined())
}

// The report of a call is its own: no call made under the call writes it. A call
// that its resolver makes, with no report of its own, writes none, and nor does
// one that ends once the caller that owns the report has returned, which
// happens when another caller joined the call and keeps it running.
func TestDeclineReuseReportIsOfItsOwnCall(t *testing.T) {
	t.Run("a call of the resolver that has no report", func(t *testing.T) {
		s := newDeclineReuseTest(t)
		s1 := s.session("session-1")
		for _, outerDeclines := range []bool{false, true} {
			report := NewCallReport()
			frame := s.frame(fmt.Sprintf("outer-%t", outerDeclines))
			s.get(ContextWithCallReport(s1, report), "session-1", &CallRequest{ResultCall: frame, IsPersistable: true}, func(ctx context.Context) (AnyResult, error) {
				if outerDeclines {
					DeclineReuse(ctx)
				}
				// a call of the resolver that gives no report to the call, and
				// declines reuse of its own result
				inner := s.frame("inner")
				s.get(ctx, "session-1", &CallRequest{ResultCall: inner, IsPersistable: true}, func(ctx context.Context) (AnyResult, error) {
					DeclineReuse(ctx)
					return NewResultForCall(String("inner"), inner)
				})
				return NewResultForCall(String("outer"), frame)
			})
			require.Equal(t, outerDeclines, report.ReuseDeclined(), "outerDeclines=%t: the call above reports its own decision", outerDeclines)
		}
	})

	t.Run("a call of the resolver that ends after the caller that owns the report returned", func(t *testing.T) {
		s := newDeclineReuseTest(t)
		s1 := s.session("session-1")
		outer := s.frame("outer")
		// a call joins another that runs when it has the same concurrency key
		newOuter := func() *CallRequest {
			return &CallRequest{ResultCall: s.frame("outer"), IsPersistable: true, ConcurrencyKey: "outer"}
		}

		var (
			runs        atomic.Int32
			started     = make(chan struct{})
			release     = make(chan struct{})
			releaseOnce sync.Once
		)
		releaseResolver := func() { releaseOnce.Do(func() { close(release) }) }
		t.Cleanup(releaseResolver)

		// The resolver is the shared work of the call that the first caller
		// started. It waits until it is released, and then makes a call that
		// declines reuse and has no report.
		first, firstDone := NewCallReport(), make(chan error, 1)
		firstCtx, leaves := context.WithCancel(ContextWithCallReport(s1, first))
		defer leaves()
		go func() {
			_, err := s.c.GetOrInitCall(firstCtx, "session-1", s.srv, newOuter(), func(ctx context.Context) (AnyResult, error) {
				runs.Add(1)
				close(started)
				<-release
				inner := s.frame("inner")
				if _, err := s.c.GetOrInitCall(ctx, "session-1", s.srv, &CallRequest{ResultCall: inner, IsPersistable: true}, func(ctx context.Context) (AnyResult, error) {
					DeclineReuse(ctx)
					return NewResultForCall(String("inner"), inner)
				}); err != nil {
					return nil, err
				}
				return NewResultForCall(String("outer"), outer)
			})
			firstDone <- err
		}()
		select {
		case <-started:
		case <-time.After(20 * time.Second):
			t.Fatal("the first call didn't start")
		}

		// The second caller joins the call, and the first leaves.
		secondDone := make(chan error, 1)
		go func() {
			_, err := s.c.GetOrInitCall(s1, "session-1", s.srv, newOuter(), func(context.Context) (AnyResult, error) {
				return nil, errors.New("the caller that joined ran the resolver")
			})
			secondDone <- err
		}()
		require.Eventually(t, func() bool {
			s.c.callsMu.Lock()
			defer s.c.callsMu.Unlock()
			for _, oc := range s.c.ongoingCalls {
				if oc.waiters >= 2 {
					return true
				}
			}
			return false
		}, 20*time.Second, time.Millisecond, "the second caller joined the call")
		leaves()
		select {
		case err := <-firstDone:
			require.ErrorIs(t, err, context.Canceled, "the first caller left")
		case <-time.After(20 * time.Second):
			t.Fatal("the first caller didn't return")
		}
		require.False(t, first.ReuseDeclined())

		releaseResolver()
		select {
		case err := <-secondDone:
			require.NoError(t, err, "the caller that joined has the result")
		case <-time.After(20 * time.Second):
			t.Fatal("the second caller didn't return")
		}
		require.EqualValues(t, 1, runs.Load(), "the resolver ran once, for both")
		require.False(t, first.ReuseDeclined(), "the call that ended after the first caller returned wrote no report of it")
	})
}

// A result that declined reuse joins no other result by its content: a call
// that names the content digest isn't answered by it, and two such results
// with one content digest stay in classes of their own. A result of a call
// that returned nothing is no one's answer either.
func TestDeclineReuseJoinsNoResultByContentOrNull(t *testing.T) {
	ctx := cacheTestContext(t.Context())
	newCache := func(t *testing.T) *Cache {
		t.Helper()
		c, err := NewCache(ctx, "", nil, nil)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, c.CloseDiscardingPersistence()) })
		return c
	}
	shared := call.ExtraDigest{Digest: digest.FromString("workspace content"), Label: call.ExtraDigestLabelContent}

	// content publishes a result with the content digest, then makes a call
	// that names the digest and has other arguments.
	content := func(t *testing.T, decline bool) (published, byContent AnyResult, byContentRuns int) {
		t.Helper()
		c := newCache(t)
		source := cacheTestIntCall("workspace", shared)
		published, err := c.GetOrInitCall(ctx, "content", noopTypeResolver{}, &CallRequest{ResultCall: source, IsPersistable: true}, func(ctx context.Context) (AnyResult, error) {
			if decline {
				DeclineReuse(ctx)
			}
			return cacheTestIntResult(source, 71), nil
		})
		require.NoError(t, err)
		request := cacheTestIntCall("workspace", shared)
		request.Args = []*ResultCallArg{{Name: "variant", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindInt, IntValue: 1}}}
		byContent, err = c.GetOrInitCall(ctx, "content", noopTypeResolver{}, &CallRequest{ResultCall: request, IsPersistable: true}, func(context.Context) (AnyResult, error) {
			byContentRuns++
			return cacheTestIntResult(request, 999), nil
		})
		require.NoError(t, err)
		return published, byContent, byContentRuns
	}

	t.Run("a call that names the content digest is answered by a result that didn't decline", func(t *testing.T) {
		published, byContent, runs := content(t, false)
		require.Zero(t, runs)
		require.True(t, byContent.HitCache())
		require.Equal(t, published.cacheSharedResult().id, byContent.cacheSharedResult().id)
	})
	t.Run("a call that names the content digest runs when the result declined reuse", func(t *testing.T) {
		published, byContent, runs := content(t, true)
		require.Equal(t, 1, runs)
		require.False(t, byContent.HitCache())
		require.NotEqual(t, published.cacheSharedResult().id, byContent.cacheSharedResult().id)
		require.Equal(t, 999, cacheTestUnwrapInt(t, byContent))
		for _, extra := range published.cacheSharedResult().loadResultCall().ExtraDigests {
			require.NotEqual(t, shared.Digest, extra.Digest, "the stored frame keeps no content digest")
		}
	})
	t.Run("two calls that returned nothing each run when they declined reuse", func(t *testing.T) {
		c := newCache(t)
		nothing := func(runs *atomic.Int64, decline bool) AnyResult {
			frame := cacheTestIntCall("nothing")
			res, err := c.GetOrInitCall(ctx, "nothing", noopTypeResolver{}, &CallRequest{ResultCall: frame, IsPersistable: true}, func(ctx context.Context) (AnyResult, error) {
				runs.Add(1)
				if decline {
					DeclineReuse(ctx)
				}
				return nil, nil
			})
			require.NoError(t, err)
			require.Nil(t, res.Unwrap())
			return res
		}
		var runs atomic.Int64
		first, second := nothing(&runs, true), nothing(&runs, true)
		require.EqualValues(t, 2, runs.Load(), "a call that returned nothing and declined reuse runs again")
		require.False(t, second.HitCache())
		require.NotEqual(t, first.cacheSharedResult().id, second.cacheSharedResult().id)
	})
	t.Run("a call that returned nothing and didn't decline reuse is reused", func(t *testing.T) {
		c := newCache(t)
		var runs atomic.Int64
		nothing := func() AnyResult {
			frame := cacheTestIntCall("nothing")
			res, err := c.GetOrInitCall(ctx, "nothing", noopTypeResolver{}, &CallRequest{ResultCall: frame, IsPersistable: true}, func(context.Context) (AnyResult, error) {
				runs.Add(1)
				return nil, nil
			})
			require.NoError(t, err)
			return res
		}
		first, second := nothing(), nothing()
		require.EqualValues(t, 1, runs.Load())
		require.Equal(t, first.cacheSharedResult().id, second.cacheSharedResult().id)
	})
}

// An item read of a list is found by the next read of the position, unless its
// call declined reuse.
func TestDeclineReuseItemReadIsNotFoundByTheNext(t *testing.T) {
	s := newDeclineReuseTest(t)
	child := persistedListTestResult(t, s.ctx, s.c, s.srv, "scalar", String("saved"))
	list := persistedListTestResult(t, s.ctx, s.c, s.srv, "list", DynamicResultArrayOutput{Elem: String(""), Values: []AnyResult{child}})
	listShared := list.cacheSharedResult()

	runs := 0
	read := func(nth int64, decline bool) sharedResultID {
		t.Helper()
		itemFrame := listShared.loadResultCall().fork()
		itemFrame.Type = itemFrame.Type.Elem.clone()
		itemFrame.Receiver = &ResultCallRef{ResultID: uint64(listShared.id), shared: listShared}
		itemFrame.Nth = nth
		req := &CallRequest{ResultCall: itemFrame, ListItem: true}
		return s.get(s.ctx, "test-session", req, func(ctx context.Context) (AnyResult, error) {
			runs++
			if decline {
				DeclineReuse(ctx)
			}
			return NewResultForCall(String(fmt.Sprintf("item %d", nth)), itemFrame)
		}).cacheSharedResult().id
	}

	require.Equal(t, read(1, false), read(1, false), "an item read is found by the next")
	require.Equal(t, 1, runs)
	require.NotEqual(t, read(2, true), read(2, false), "an item whose call declined reuse is not")
	require.Equal(t, 3, runs)
}

// A call that declined reuse and then failed, as a prompt that was cancelled
// does, is still one that stands alone: its caller learns it, and so do the
// scopes that record it, which a resolver that catches the error and keeps a
// fallback reads.
func TestDeclineReuseOfAFailedCallIsKnownToItsCaller(t *testing.T) {
	s := newDeclineReuseTest(t)
	s1 := s.session("session-1")
	ctx, scopes := WithCallScopes(s1)

	frame := s.frame("ask")
	req := &CallRequest{ResultCall: frame, ConcurrencyKey: "session-1", IsPersistable: true}
	report := NewCallReport()
	_, err := s.c.GetOrInitCall(ContextWithCallReport(ctx, report), "session-1", s.srv, req, func(ctx context.Context) (AnyResult, error) {
		DeclineReuse(ctx)
		return nil, errors.New("the prompt was cancelled")
	})
	require.ErrorContains(t, err, "the prompt was cancelled")
	require.True(t, report.ReuseDeclined(), "the caller learns the call declined reuse")
	require.True(t, scopes.ReuseDeclined(), "the scopes that record the call learn it")

	// A call that failed without declining reuse says nothing.
	ctx, scopes = WithCallScopes(s1)
	plain := &CallRequest{ResultCall: s.frame("plain"), ConcurrencyKey: "session-1", IsPersistable: true}
	plainReport := NewCallReport()
	_, err = s.c.GetOrInitCall(ContextWithCallReport(ctx, plainReport), "session-1", s.srv, plain, func(context.Context) (AnyResult, error) {
		return nil, errors.New("the call failed")
	})
	require.Error(t, err)
	require.False(t, plainReport.ReuseDeclined())
	require.False(t, scopes.ReuseDeclined())
}
