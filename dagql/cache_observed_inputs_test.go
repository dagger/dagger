package dagql

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

func observedTestRequest(frame *ResultCall, identity string) *CallRequest {
	return &CallRequest{
		ResultCall:     frame,
		ConcurrencyKey: "shared",
		ResolveObservedInputs: func(_ context.Context, selectors []string) ([]string, error) {
			if !slices.Equal(selectors, []string{"machine"}) {
				return nil, fmt.Errorf("unexpected selectors %v", selectors)
			}
			return []string{identity}, nil
		},
	}
}

func TestCacheObservedInputsUseActualIdentity(t *testing.T) {
	t.Parallel()
	ctx := cacheTestContext(t.Context())
	c, err := NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = ContextWithCache(ctx, c)
	frame := cacheTestIntCall("observed-actual-identity")
	_, err = c.GetOrInitCall(ctx, "legacy", noopTypeResolver{}, &CallRequest{ResultCall: frame}, ValueFunc(cacheTestIntResult(frame, 99)))
	require.NoError(t, err)

	var runs int
	check := func(session, predicted, actual string, value Int, hit bool) {
		t.Helper()
		req := observedTestRequest(frame, predicted)
		req.CacheEvidence = NewCacheDecision()
		var recorded []ObservedInput
		req.OnObservedInputs = func(_ context.Context, inputs []ObservedInput) error {
			recorded = inputs
			return nil
		}
		res, err := c.GetOrInitCall(ctx, session, noopTypeResolver{}, req, func(ctx context.Context) (AnyResult, error) {
			runs++
			RecordObservedInputs(ctx, ObservedInput{Selector: "machine", Identity: actual})
			return cacheTestIntResult(frame, int(value)), nil
		})
		require.NoError(t, err)
		require.Equal(t, hit, res.HitCache())
		require.Equal(t, value, res.Unwrap())
		if hit {
			actual = predicted
		}
		require.Equal(t, []ObservedInput{{Selector: "machine", Identity: actual}}, req.ObservedInputs)
		require.Equal(t, req.ObservedInputs, recorded)
		identity, usable := observedIdentity(recorded)
		require.True(t, usable)
		want := observedFrame(frame, identity)
		require.Equal(t, cacheTestCallDigest(want), cacheTestCallDigest(req.EffectiveResultCall))
		self, _, err := want.selfDigestAndInputRefs(c)
		require.NoError(t, err)
		require.Equal(t, self, req.CacheEvidence.SelfDigest)
	}
	check("a", "a", "a", 1, false)
	check("c", "b", "c", 3, false)
	check("b", "b", "b", 2, false)
	check("a2", "a", "", 1, true)
	check("b2", "b", "", 2, true)
	check("c2", "c", "", 3, true)
	require.Equal(t, 3, runs)

	req := observedTestRequest(frame, "failed")
	req.OnObservedInputs = func(_ context.Context, inputs []ObservedInput) error {
		require.Equal(t, []ObservedInput{{Selector: "machine"}}, inputs)
		return fmt.Errorf("recording failure")
	}
	_, err = c.GetOrInitCall(ctx, "failed", noopTypeResolver{}, req, func(ctx context.Context) (AnyResult, error) {
		RecordObservedInputs(ctx, ObservedInput{Selector: "machine"})
		return nil, fmt.Errorf("resolver failure")
	})
	require.ErrorContains(t, err, "resolver failure")
	require.Equal(t, []ObservedInput{{Selector: "machine"}}, req.ObservedInputs)
}

func TestCacheObservedInputsPreserveAttachedAliases(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "cache.db")
	ctx, c, srv := persistedListTestCache(t, path)
	frame := cacheTestIntCall("observed-alias")
	var artifactIDs []uint64
	for i, identity := range []string{"a", "b"} {
		artifactFrame := cacheTestIntCall("artifact-" + identity)
		artifact, err := c.GetOrInitCall(ctx, identity, srv, &CallRequest{ResultCall: artifactFrame}, ValueFunc(cacheTestIntResult(artifactFrame, i+1)))
		require.NoError(t, err)
		id, err := c.PersistedResultID(artifact)
		require.NoError(t, err)
		artifactIDs = append(artifactIDs, id)
		req := observedTestRequest(frame, identity)
		req.IsPersistable = true
		res, err := c.GetOrInitCall(ctx, identity, srv, req, func(ctx context.Context) (AnyResult, error) {
			RecordObservedInputs(ctx, ObservedInput{Selector: "machine", Identity: identity})
			return artifact, nil
		})
		require.NoError(t, err)
		require.Same(t, artifact.cacheSharedResult(), res.cacheSharedResult())
		require.Equal(t, cacheTestCallDigest(artifactFrame), cacheTestMustRecipeID(t, ctx, res).Digest())
		require.NoError(t, c.ReleaseSession(ctx, identity))
	}
	check := func() {
		t.Helper()
		for i, identity := range []string{"a", "b"} {
			req := observedTestRequest(frame, identity)
			res, err := c.GetOrInitCall(ctx, "warm", srv, req, func(context.Context) (AnyResult, error) {
				return nil, fmt.Errorf("qualified alias missed")
			})
			require.NoError(t, err)
			require.Equal(t, Int(i+1), res.Unwrap())
			id, err := c.PersistedResultID(res)
			require.NoError(t, err)
			require.Equal(t, artifactIDs[i], id)
			require.Equal(t, []ObservedInput{{Selector: "machine", Identity: identity}}, req.ObservedInputs)
		}
		_, hit, err := c.lookupCallRequest(ctx, "unqualified", srv, &CallRequest{ResultCall: frame})
		require.NoError(t, err)
		require.False(t, hit)
	}
	check()
	require.NoError(t, c.ReleaseSession(ctx, "warm"))
	require.NoError(t, c.Close(ctx))
	ctx, c, srv = persistedListTestCache(t, path)
	check()
}

func TestCacheObservedInputsIsolateConcurrentDiscovery(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(cacheTestContext(t.Context()), 5*time.Second)
	defer cancel()
	c, err := NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = ContextWithCache(ctx, c)
	frame := cacheTestIntCall("observed-concurrent")
	started := make(chan string, 3)
	release := make(chan struct{})
	done := make(chan error, 3)
	for i, session := range []string{"same", "same", "other"} {
		go func() {
			identity := fmt.Sprint(i)
			ctx := engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{SessionID: session, ClientID: identity})
			req := observedTestRequest(frame, identity)
			res, err := c.GetOrInitCall(ctx, session, noopTypeResolver{}, req, func(ctx context.Context) (AnyResult, error) {
				started <- ObservedCallNonce(ctx)
				select {
				case <-release:
				case <-ctx.Done():
					return nil, context.Cause(ctx)
				}
				RecordObservedInputs(ctx, ObservedInput{Selector: "machine", Identity: identity})
				return cacheTestIntResult(frame, i), nil
			})
			if err == nil && res.Unwrap() != Int(i) {
				err = fmt.Errorf("execution %d received %v", i, res.Unwrap())
			}
			done <- err
		}()
	}
	nonces := map[string]bool{}
	for range 3 {
		select {
		case nonce := <-started:
			require.NotEmpty(t, nonce)
			require.False(t, nonces[nonce])
			nonces[nonce] = true
		case <-ctx.Done():
			t.Fatal("discovery calls did not start independently")
		}
	}
	close(release)
	for range 3 {
		require.NoError(t, <-done)
	}
}

func TestCacheObservedInputsSharePureFlight(t *testing.T) {
	testCacheObservedInputsJoined(t, false)
}

func TestCacheObservedInputsDoNotSharePrivateFlight(t *testing.T) {
	testCacheObservedInputsJoined(t, true)
}

func TestCacheObservedInputsRetryPureFailedExec(t *testing.T) {
	t.Parallel()
	ctx := cacheTestContext(t.Context())
	c, err := NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = ContextWithCache(ctx, c)
	try := func(ctx context.Context, frame *ResultCall, private bool) string {
		t.Helper()
		var scope string
		_, err := c.GetOrInitCall(ctx, "test-session", noopTypeResolver{}, observedTestRequest(frame, ""), func(ctx context.Context) (AnyResult, error) {
			scope = ObservedCallNonce(ctx)
			if private {
				RecordObservedInputs(ctx, ObservedInput{Selector: "machine"})
			}
			return nil, fmt.Errorf("failed exec")
		})
		require.ErrorContains(t, err, "failed exec")
		require.NotEmpty(t, scope)
		return scope
	}
	pure := cacheTestIntCall("pure-failure")
	first := try(ctx, pure, false)
	require.Equal(t, first, try(ctx, pure, false))
	other := engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{SessionID: "test-session", ClientID: "other-client"})
	require.NotEqual(t, first, try(other, pure, false))
	private := cacheTestIntCall("private-failure")
	require.NotEqual(t, try(ctx, private, true), try(ctx, private, true))
}

func testCacheObservedInputsJoined(t *testing.T, private bool) {
	t.Helper()
	t.Parallel()
	ctx, cancel := context.WithTimeout(cacheTestContext(t.Context()), 5*time.Second)
	defer cancel()
	c, err := NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = ContextWithCache(ctx, c)
	frame := cacheTestIntCall("observed-pure-flight")
	started, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 2)
	go func() {
		_, err := c.GetOrInitCall(ctx, "test-session", noopTypeResolver{}, observedTestRequest(frame, ""), func(ctx context.Context) (AnyResult, error) {
			close(started)
			select {
			case <-release:
				if private {
					RecordObservedInputs(ctx, ObservedInput{Selector: "machine"})
				}
				return cacheTestIntResult(frame, 7), nil
			case <-ctx.Done():
				return nil, context.Cause(ctx)
			}
		})
		done <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("first call did not start")
	}
	go func() {
		res, err := c.GetOrInitCall(ctx, "test-session", noopTypeResolver{}, observedTestRequest(frame, ""), func(ctx context.Context) (AnyResult, error) {
			if private {
				RecordObservedInputs(ctx, ObservedInput{Selector: "machine"})
				return cacheTestIntResult(frame, 8), nil
			}
			return nil, fmt.Errorf("pure call did not join")
		})
		if err == nil && private && res.Unwrap() != Int(8) {
			err = fmt.Errorf("joined call reused private result %v", res.Unwrap())
		}
		done <- err
	}()
	require.Eventually(t, func() bool {
		c.callsMu.Lock()
		defer c.callsMu.Unlock()
		for _, ongoing := range c.ongoingCalls {
			if ongoing.waiters == 2 {
				return true
			}
		}
		return false
	}, time.Second, time.Millisecond)
	close(release)
	require.NoError(t, <-done)
	require.NoError(t, <-done)
}

func TestCacheObservedInputsReplayAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache.db")
	var runs int
	identity := "original"
	open := func() (context.Context, *Cache, *Server) {
		ctx, cache, srv := persistedListTestCache(t, path)
		enable := func(_ context.Context, _ ObjectResult[*persistCodecRoot], _ struct{}, req *CallRequest) error {
			req.ResolveObservedInputs = func(context.Context, []string) ([]string, error) {
				return []string{identity}, nil
			}
			return nil
		}
		Fields[*persistCodecRoot]{
			FuncWithDynamicInputs("observed", func(ctx context.Context, _ *persistCodecRoot, _ struct{}) (String, error) {
				runs++
				RecordObservedInputs(ctx, ObservedInput{Selector: "machine", Identity: identity})
				return String(identity), nil
			}, enable).IsPersistable(),
			FuncWithDynamicInputs("pure", func(context.Context, *persistCodecRoot, struct{}) (String, error) {
				runs++
				return String("constant"), nil
			}, enable).IsPersistable(),
		}.Install(srv)
		return ctx, cache, srv
	}
	ctx, cache, srv := open()
	var ids []*call.ID
	for _, field := range []string{"observed", "pure"} {
		res, err := srv.Root().Select(ctx, srv, Selector{Field: field})
		require.NoError(t, err)
		ids = append(ids, cacheTestMustRecipeID(t, ctx, res))
	}
	require.NoError(t, cache.ReleaseSession(ctx, "test-session"))
	require.NoError(t, cache.Close(ctx))
	ctx, _, srv = open()
	for i, original := range []String{"original", "constant"} {
		restored, err := srv.LoadType(ctx, ids[i])
		require.NoError(t, err)
		require.Equal(t, original, restored.Unwrap())
		require.True(t, restored.HitCache())
	}
	identity = "changed"
	res, err := srv.LoadType(ctx, ids[0])
	require.NoError(t, err)
	require.Equal(t, String("changed"), res.Unwrap())
	require.False(t, res.HitCache())
	require.Equal(t, 3, runs)
}

func TestCacheObservedInputsRestoreStructuralHints(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache.db")
	ctx, c, srv := persistedListTestCache(t, path)
	const session = "test-session"
	common := call.ExtraDigest{Label: call.ExtraDigestLabelContent, Digest: digest.FromString("equivalent receiver")}
	var frames []*ResultCall
	for _, name := range []string{"input-a", "input-b"} {
		input := cacheTestIntCall(name)
		value := cacheTestIntCall(name, common)
		res, err := c.GetOrInitCall(ctx, session, srv, &CallRequest{ResultCall: input, IsPersistable: true}, ValueFunc(cacheTestIntResult(value, 1)))
		require.NoError(t, err)
		id, err := c.PersistedResultID(res)
		require.NoError(t, err)
		frame := cacheTestIntCall("observed-structural")
		frame.Receiver = &ResultCallRef{ResultID: id}
		frames = append(frames, frame)
	}
	a, err := frames[0].deriveRecipeDigest(c)
	require.NoError(t, err)
	b, err := frames[1].deriveRecipeDigest(c)
	require.NoError(t, err)
	require.NotEqual(t, a, b)
	firstReq := observedTestRequest(frames[0], "machine-a")
	firstReq.IsPersistable = true
	_, err = c.GetOrInitCall(ctx, session, srv, firstReq, func(ctx context.Context) (AnyResult, error) {
		RecordObservedInputs(ctx, ObservedInput{Selector: "machine", Identity: "machine-a"})
		return cacheTestIntResult(frames[0], 7), nil
	})
	require.NoError(t, err)
	require.NoError(t, c.ReleaseSession(ctx, session))
	require.NoError(t, c.Close(ctx))
	ctx, c, srv = persistedListTestCache(t, path)
	secondReq := observedTestRequest(frames[1], "machine-a")
	res, err := c.GetOrInitCall(ctx, session, srv, secondReq, func(context.Context) (AnyResult, error) {
		return nil, fmt.Errorf("structurally equivalent call missed")
	})
	require.NoError(t, err)
	require.True(t, res.HitCache())
	require.Equal(t, Int(7), res.Unwrap())
}
