package dagql

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// detachedRetainedTestCall is the call of field on receiver (nil: on the
// root), counted in ran when it runs instead of hitting the cache.
func detachedRetainedTestCall(t *testing.T, ctx context.Context, c *Cache, srv *Server, session string, receiver AnyResult, field string, ran map[string]int) AnyResult {
	t.Helper()
	frame := &ResultCall{Kind: ResultCallKindField, Field: field, Type: NewResultCallType(String("").Type())}
	if receiver != nil {
		frame.Receiver = &ResultCallRef{ResultID: uint64(receiver.cacheSharedResult().id)}
	}
	res, err := c.GetOrInitCall(ctx, session, srv, &CallRequest{ResultCall: frame}, func(context.Context) (AnyResult, error) {
		ran[field]++
		return NewResultForCall(String(field), frame)
	})
	require.NoError(t, err)
	return res
}

// The last value of a chain is detached from its receiver and then retained,
// as a caller that keeps only the newest value of a chain does. What is saved
// for it, while the engine runs and when it stops, is the value alone: a
// start restores one entry, which is still the result of its recipe, so the
// call that made it is a hit for whoever makes the chain's calls again.
func TestCacheDetachedRetainedResultIsSavedOnItsOwn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		stop func(t *testing.T, ctx context.Context, c *Cache)
	}{
		{"killed", func(t *testing.T, ctx context.Context, c *Cache) {
			require.NoError(t, c.saveRetained(ctx))
			killTestCache(t, c)
		}},
		{"stopped", func(t *testing.T, ctx context.Context, c *Cache) {
			require.NoError(t, c.Close(ctx))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "cache.db")
			ctx, c, srv := retainedStoreTestCache(t, path, "boot-1")
			s := currentEntryTestSession(ctx, c, "source")

			ran := map[string]int{}
			root := detachedRetainedTestCall(t, s, c, srv, "source", nil, "root", ran)
			mid := detachedRetainedTestCall(t, s, c, srv, "source", root, "mid", ran)
			leaf := detachedRetainedTestCall(t, s, c, srv, "source", mid, "leaf", ran)
			leafID := leaf.cacheSharedResult().id
			recipe, err := leaf.cacheSharedResult().loadResultCall().clone().deriveRecipeDigest(c)
			require.NoError(t, err)

			detached, err := c.DetachReceiver(s, leaf)
			require.NoError(t, err)
			require.True(t, detached)
			_, err = c.RetainResult(s, leaf)
			require.NoError(t, err)
			require.NoError(t, c.ReleaseSession(s, "source"))
			require.NoError(t, c.WaitSessionRelease(s, "source"))
			require.Equal(t, 1, c.Size(), "the retained value keeps nothing of the chain")

			tc.stop(t, ctx, c)

			ctx, c, srv = retainedStoreTestCache(t, path, "boot-1")
			s = currentEntryTestSession(ctx, c, "resumed")
			require.Equal(t, CachePersistenceResetNone, c.PersistenceResetReason())
			c.egraphMu.RLock()
			restored := c.resultsByID[leafID]
			entries := len(c.resultsByID)
			c.egraphMu.RUnlock()
			require.NotNil(t, restored, "the detached value is restored")
			require.Equal(t, 1, entries, "and nothing else")
			require.True(t, hasDetachedReceiver(Result[Typed]{shared: restored}))
			restoredRecipe, err := restored.loadResultCall().clone().deriveRecipeDigest(c)
			require.NoError(t, err)
			require.Equal(t, recipe, restoredRecipe, "it is still the result of its recipe")

			// Found by its recipe digest alone, as a loader of the recipe asks.
			hit, ok, err := c.lookupCacheForDigests(s, "resumed", srv, recipe, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, leafID, hit.cacheSharedResult().id)

			// And by the call, once its receiver is there again.
			clear(ran)
			root = detachedRetainedTestCall(t, s, c, srv, "resumed", nil, "root", ran)
			mid = detachedRetainedTestCall(t, s, c, srv, "resumed", root, "mid", ran)
			again := detachedRetainedTestCall(t, s, c, srv, "resumed", mid, "leaf", ran)
			require.Equal(t, map[string]int{"root": 1, "mid": 1}, ran)
			require.Equal(t, leafID, again.cacheSharedResult().id)
		})
	}
}
