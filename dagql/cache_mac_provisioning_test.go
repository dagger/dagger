package dagql

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/snapshots/config"
	"github.com/stretchr/testify/require"
)

func TestCacheLateMacProvisioningAuthority(t *testing.T) {
	for _, mode := range []string{"whole result", "parts", "failed parts"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cache := newPartsTestCache(t, nil)
				owner := macProvisioningTestContext(t, ctx, "outer", "owner", "mac-owner")
				foreign := macProvisioningTestContext(t, ctx, "outer", "foreign", "mac-foreign")
				sibling := macProvisioningTestContext(t, ctx, "nested", "sibling", "mac-owner")
				withoutProvider := macProvisioningTestContext(t, ctx, "restricted", "no-provider", "")
				srv := cacheTestServer(t)
				parts := mode != "whole result"
				if parts {
					srv = cacheTestPartsServer(t)
				}

				marker := macProvisioningTestMarker(t, owner, cache, srv)

				started, finish := make(chan struct{}), make(chan struct{})
				release := sync.OnceFunc(func() { close(finish) })
				defer release()
				privateError := errors.New("Mac-dependent process output")
				var result AnyResult
				body := func(ctx context.Context) error {
					close(started)
					<-finish
					if err := cache.AddExplicitDependency(ctx, result, marker, "late_mac_provisioning"); err != nil {
						return err
					}
					if mode == "failed parts" {
						return privateError
					}
					return nil
				}
				get := func(ctx context.Context, value int, body LazyEvalFunc) AnyResult {
					t.Helper()
					typ := NewResultCallType((&cacheTestObject{}).Type())
					if parts {
						typ = NewResultCallType((&cacheTestPartsObject{}).Type())
					}
					frame := &ResultCall{Kind: ResultCallKindField, Field: "nested-exec-output", Type: typ}
					out, err := cache.GetOrInitCall(ctx, cacheTestSessionID(t, ctx), srv, &CallRequest{ResultCall: frame}, func(context.Context) (AnyResult, error) {
						if parts {
							return NewObjectResultForCall(&cacheTestPartsObject{
								Value:     value,
								resolveFn: partsTestDirectResolve,
								groupEval: map[LazyGroupKey]LazyEvalFunc{partsTestGroupOut: body},
							}, srv, frame)
						}
						return NewObjectResultForCall(&cacheTestObject{Value: value, lazyEval: body}, srv, frame)
					})
					require.NoError(t, err)
					return out
				}
				group := LazyGroupWhole
				evaluate := func(ctx context.Context, result AnyResult) error { return cache.Evaluate(ctx, result) }
				if parts {
					group = partsTestGroupOut
					evaluate = func(ctx context.Context, result AnyResult) error {
						return cache.EvaluateParts(ctx, result, partsTestPartFS)
					}
				}

				result = get(owner, 1, body)
				foreignResult := get(foreign, 2, nil)
				row := result.cacheSharedResult()
				require.Same(t, row, foreignResult.cacheSharedResult(), "both callers can select the row before the lazy body adds its guard")
				ownerDone, foreignDone := make(chan error, 1), make(chan error, 1)
				go func() { ownerDone <- evaluate(owner, result) }()
				waitLazyRetrySignal(t, started, "Mac-dependent lazy body")
				go func() { foreignDone <- evaluate(foreign, foreignResult) }()
				waitForCondition(t, func() bool {
					lazy := row.lazyState()
					lazy.mu.Lock()
					defer lazy.mu.Unlock()
					attempt := lazy.groupStateLocked(group).attempt
					return attempt != nil && attempt.waiters == 2
				}, "foreign caller to join the lazy body")
				release()
				ownerErr := waitLazyRetryError(t, ownerDone, "owner output")
				foreignErr := waitLazyRetryError(t, foreignDone, "foreign output")
				if mode == "failed parts" {
					require.ErrorIs(t, ownerErr, privateError)
					require.NotContains(t, foreignErr.Error(), privateError.Error())
				} else {
					require.NoError(t, ownerErr)
				}
				require.ErrorContains(t, foreignErr, "Mac provisioning authority")
				require.ErrorContains(t, evaluate(foreign, foreignResult), "Mac provisioning authority", "a previously held result still requires the guard")
				_, err := cache.LoadResultByResultID(foreign, "outer", srv, uint64(row.id))
				require.Error(t, err, "a client in the same session cannot load the guarded ID")
				_, err = cache.LoadResultByResultID(withoutProvider, "restricted", srv, uint64(row.id))
				require.Error(t, err, "a client without a provider cannot load the guarded ID")
				require.ErrorContains(t, evaluate(withoutProvider, result), "Mac provisioning authority")

				replayed := get(foreign, 2, nil)
				require.NotSame(t, row, replayed.cacheSharedResult(), "a different authority rebuilds the equivalent recipe")
				require.NoError(t, evaluate(foreign, replayed))
				require.Same(t, replayed.cacheSharedResult(), get(foreign, 4, nil).cacheSharedResult())
				if mode == "failed parts" {
					return
				}

				var observed bool
				sibling = WithMacProvisioningAccess(sibling, func(context.Context) error {
					observed = true
					return nil
				})
				loaded, err := cache.LoadResultByResultID(sibling, "nested", srv, uint64(row.id))
				require.NoError(t, err)
				require.Same(t, row, loaded.cacheSharedResult())
				require.True(t, observed, "loading a cached result ID records Mac dependence")
				observed = false
				reused := get(sibling, 3, nil)
				require.Same(t, row, reused.cacheSharedResult(), "a new session with the same authority can reuse the result")
				require.True(t, observed, "a cache hit records Mac dependence")
				observed = false
				require.NoError(t, evaluate(sibling, reused))
				require.True(t, observed, "evaluation of cached output records Mac dependence")
			})
		})
	}
}

func TestCacheSharedCallHidesMacProvisioningArgumentError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cache := newPartsTestCache(t, nil)
		owner := macProvisioningTestContext(t, ctx, "outer", "owner", "mac-owner")
		foreign := macProvisioningTestContext(t, ctx, "outer", "foreign", "mac-foreign")
		srv := cacheTestPartsServer(t)
		marker := macProvisioningTestMarker(t, owner, cache, srv)
		started, finish := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(finish) })
		defer release()
		privateError := errors.New("Mac-dependent argument's process output")
		var source ObjectResult[*cacheTestPartsObject]
		source = newPartsTestResult(t, cache, owner, &cacheTestPartsObject{
			resolveFn: partsTestDirectResolve,
			groupEval: map[LazyGroupKey]LazyEvalFunc{
				partsTestGroupOut: func(ctx context.Context) error {
					close(started)
					<-finish
					if err := cache.AddExplicitDependency(ctx, source, marker, "late_mac_provisioning"); err != nil {
						return err
					}
					return privateError
				},
			},
		})
		frame := cacheTestIntCall("resolver-materializes-argument")
		frame.Args = []*ResultCallArg{{Name: "sources", Value: &ResultCallLiteral{
			Kind: ResultCallLiteralKindList,
			ListItems: []*ResultCallLiteral{{
				Kind:      ResultCallLiteralKindResultRef,
				ResultRef: &ResultCallRef{ResultID: rowNumber(source)},
			}},
		}}}
		call := func(ctx context.Context) error {
			request := &CallRequest{ResultCall: frame.fork(), ConcurrencyKey: "shared"}
			_, err := cache.GetOrInitCall(ctx, "outer", srv, request, func(ctx context.Context) (AnyResult, error) {
				return nil, cache.EvaluateParts(ctx, source, partsTestPartFS)
			})
			return err
		}
		ownerDone, foreignDone := make(chan error, 1), make(chan error, 1)
		go func() { ownerDone <- call(owner) }()
		waitLazyRetrySignal(t, started, "argument materialization")
		go func() { foreignDone <- call(foreign) }()
		waitForCondition(t, func() bool {
			cache.callsMu.Lock()
			defer cache.callsMu.Unlock()
			for _, ongoing := range cache.ongoingCalls {
				if ongoing.waiters == 2 {
					return true
				}
			}
			return false
		}, "foreign caller to join the shared resolver")
		release()
		require.ErrorIs(t, waitLazyRetryError(t, ownerDone, "owner's argument error"), privateError)
		foreignErr := waitLazyRetryError(t, foreignDone, "foreign argument error")
		require.ErrorContains(t, foreignErr, "Mac provisioning authority")
		require.NotContains(t, foreignErr.Error(), privateError.Error())
	})
}

func TestCacheExportExcludesMacProvisioningResults(t *testing.T) {
	ctx, cache, srv := transferTestCache(t)
	owner := macProvisioningTestContext(t, ctx, "outer", "owner", "mac-owner")
	marker := macProvisioningTestMarker(t, owner, cache, srv)
	private := persistedListTestResult(t, owner, cache, srv, "private", String("caller data"))
	public := persistedListTestResult(t, owner, cache, srv, "public", String("public data"))
	require.NoError(t, cache.AddExplicitDependency(owner, private, marker, "late_mac_provisioning"))
	roots := []AnyResult{private, public}
	var captured *ExportedValues
	capture := func(_ context.Context, values *ExportedValues) error {
		captured = values
		return nil
	}
	require.NoError(t, cache.WithExportedValues(ctx, ValueSelection{
		Roots:                         roots,
		ExcludeMacProvisioningResults: true,
	}, config.RefConfig{}, capture))
	require.Len(t, captured.LeftOut, 1)
	require.ErrorContains(t, captured.LeftOut[0].Err, "Mac provisioning output is private")
	require.Equal(t, map[uint64]bool{rowNumber(public): true}, senderNumbers(captured.Bundle))

	require.NoError(t, cache.WithExportedValues(owner, ValueSelection{Roots: roots}, config.RefConfig{}, capture))
	require.Empty(t, captured.LeftOut)
	require.Equal(t, map[uint64]bool{rowNumber(marker): true, rowNumber(private): true, rowNumber(public): true}, senderNumbers(captured.Bundle))

	late := persistedListTestResult(t, owner, cache, srv, "late", String("becomes private while copying"))
	cache.testTransferCopied = func(id uint64) {
		if id == rowNumber(late) {
			require.NoError(t, cache.AddExplicitDependency(owner, late, marker, "late_mac_provisioning"))
		}
	}
	require.NoError(t, cache.WithExportedValues(ctx, ValueSelection{
		Roots:                         []AnyResult{late, public},
		ExcludeMacProvisioningResults: true,
	}, config.RefConfig{}, capture))
	require.Len(t, captured.LeftOut, 1)
	require.Equal(t, map[uint64]bool{rowNumber(public): true}, senderNumbers(captured.Bundle))
}

func macProvisioningTestMarker(t *testing.T, ctx context.Context, cache *Cache, srv *Server) AnyResult {
	t.Helper()
	frame := &ResultCall{Kind: ResultCallKindField, Type: NewResultCallType(Boolean(true).Type()), Field: "mac-provisioning-marker"}
	handle, err := MacProvisioningResourceHandle(ctx)
	require.NoError(t, err)
	marker, err := cache.GetOrInitCall(ctx, cacheTestSessionID(t, ctx), srv, &CallRequest{ResultCall: frame}, func(ctx context.Context) (AnyResult, error) {
		marker, err := NewResultForCall(Boolean(true), frame)
		if err != nil {
			return nil, err
		}
		return marker.WithSessionResourceHandle(ctx, handle)
	})
	require.NoError(t, err)
	return marker
}

func macProvisioningTestContext(t *testing.T, ctx context.Context, session, client, authority string) context.Context {
	t.Helper()
	ctx = lazySessionScope(t, ctx, session, new(atomic.Int32), new(atomic.Int32))
	current, ok := engine.ClientScopeFromContext(ctx)
	require.True(t, ok)
	scope, err := engine.NewClientScope(&engine.ClientMetadata{SessionID: session, ClientID: client}, current.Lease())
	require.NoError(t, err)
	ctx, err = engine.ContextWithClientScope(ctx, scope.WithMacProvisioningAuthority(authority))
	require.NoError(t, err)
	return ctx
}
