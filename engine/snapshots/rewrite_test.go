package snapshots_test

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/leases"
	cerrdefs "github.com/containerd/errdefs"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	digest "github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

type layerRewrite = func(context.Context) (*ocispecs.Descriptor, error)

// rewriting returns a rewrite of source that writes data as the new blob, and
// counts its calls.
func rewriting(store *testutil.Store, source ocispecs.Descriptor, data string, calls *atomic.Int64) layerRewrite {
	return func(ctx context.Context) (*ocispecs.Descriptor, error) {
		calls.Add(1)
		desc := source
		desc.Digest = digest.FromString(data)
		desc.Size = int64(len(data))
		desc.Annotations = map[string]string{"test/rewritten": data}
		if err := content.WriteBlob(ctx, store.Content, data, strings.NewReader(data), desc); err != nil {
			return nil, err
		}
		return &desc, nil
	}
}

// exportedTop is the blob an export of ref has for its top layer.
func exportedTop(t *testing.T, ref bkcache.ImmutableRef) ocispecs.Descriptor {
	t.Helper()
	ctx := context.Background()
	chain, err := ref.ExportChain(ctx, transferConfig)
	require.NoError(t, err)
	require.NoError(t, chain.Release(ctx))
	return chain.Layers[len(chain.Layers)-1].Descriptor
}

// rewriteTop exports ref, rewrites its top layer and releases the export.
func rewriteTop(t *testing.T, ref bkcache.ImmutableRef, variant string, rewrite layerRewrite) (ocispecs.Descriptor, bool) {
	t.Helper()
	ctx := context.Background()
	chain, err := ref.ExportChain(ctx, transferConfig)
	require.NoError(t, err)
	defer func() { require.NoError(t, chain.Release(ctx)) }()
	desc, reused, err := chain.RewrittenLayer(ctx, len(chain.Layers)-1, variant, rewrite)
	require.NoError(t, err)
	return *desc, reused
}

func hasBlob(t *testing.T, store *testutil.Store, dgst digest.Digest) bool {
	t.Helper()
	_, err := store.Content.Info(context.Background(), dgst)
	if cerrdefs.IsNotFound(err) {
		return false
	}
	require.NoError(t, err)
	return true
}

func TestRewrittenLayerIsKeptWithItsSnapshot(t *testing.T) {
	ctx := context.Background()
	store := testutil.NewStore(t)
	ref, owner := store.Build(t, nil, "a.txt", "source bytes")
	snapshotID := ref.SnapshotID()
	source := exportedTop(t, ref)
	sizeBefore, err := store.Manager.SnapshotSize(ctx, snapshotID)
	require.NoError(t, err)

	var calls atomic.Int64
	rewrite := rewriting(store, source, "rewritten", &calls)
	first, reused := rewriteTop(t, ref, "v1", rewrite)
	require.False(t, reused)
	second, reused := rewriteTop(t, ref, "v1", rewrite)
	require.True(t, reused)
	require.Equal(t, first, second)
	require.EqualValues(t, 1, calls.Load())

	other, reused := rewriteTop(t, ref, "v2", rewriting(store, source, "rewritten otherwise", &calls))
	require.False(t, reused, "another variant is another rewrite")
	require.NotEqual(t, first.Digest, other.Digest)
	require.Equal(t, source.Digest, exportedTop(t, ref).Digest, "an export is not given a rewrite of its layer")

	size, err := store.Manager.SnapshotSize(ctx, snapshotID)
	require.NoError(t, err)
	require.Equal(t, sizeBefore+first.Size+other.Size, size)
	store.GC(t)
	require.True(t, hasBlob(t, store, first.Digest))

	// An owner added after a restart keeps the rewrite, which is still reused.
	store.Reload(t)
	reloaded, err := store.Manager.GetBySnapshotID(ctx, snapshotID)
	require.NoError(t, err)
	later, err := store.Leases.Create(ctx, leases.WithRandomID())
	require.NoError(t, err)
	require.NoError(t, store.Manager.AttachLease(ctx, later.ID, snapshotID))
	require.NoError(t, store.Manager.RemoveLease(ctx, owner))
	store.GC(t)
	third, reused := rewriteTop(t, reloaded, "v1", rewrite)
	require.True(t, reused)
	require.Equal(t, first, third)
	require.EqualValues(t, 2, calls.Load())

	require.NoError(t, reloaded.Release(ctx))
	require.NoError(t, store.Manager.RemoveLease(ctx, later.ID))
	store.GC(t)
	require.False(t, hasBlob(t, store, source.Digest))
	require.False(t, hasBlob(t, store, first.Digest), "a rewrite lasts no longer than its layer")
}

func TestRewrittenLayerCollectedBeforeItsReuse(t *testing.T) {
	ctx := context.Background()
	store := testutil.NewStore(t)
	// Two snapshots with one layer blob: the record is on the blob, and a
	// rewrite is kept only with the snapshot it was made for.
	one, ownerOne := store.Build(t, nil, "a.txt", "source bytes")
	two, _ := store.Build(t, nil, "a.txt", "source bytes")
	source := exportedTop(t, one)
	require.Equal(t, source.Digest, exportedTop(t, two).Digest)
	var calls atomic.Int64
	rewrite := rewriting(store, source, "rewritten", &calls)
	first, _ := rewriteTop(t, one, "v1", rewrite)
	require.NoError(t, one.Release(ctx))
	require.NoError(t, store.Manager.RemoveLease(ctx, ownerOne))
	require.True(t, hasBlob(t, store, first.Digest))

	// The collector runs after the next export finds the record, as it is
	// about to hold the blob.
	var collected atomic.Bool
	store.BeforeAdd = func(_ context.Context, _ leases.Lease, resource leases.Resource) error {
		if resource.ID == first.Digest.String() && collected.CompareAndSwap(false, true) {
			store.GC(t)
		}
		return nil
	}
	second, reused := rewriteTop(t, two, "v1", rewrite)
	require.True(t, collected.Load())
	require.False(t, reused)
	require.Equal(t, first, second)
	require.EqualValues(t, 2, calls.Load())
	store.GC(t)
	require.True(t, hasBlob(t, store, second.Digest))
}

func TestRewrittenLayerUnreadableRecord(t *testing.T) {
	ctx := context.Background()
	store := testutil.NewStore(t)
	ref, _ := store.Build(t, nil, "a.txt", "source bytes")
	source := exportedTop(t, ref)
	var calls atomic.Int64
	rewrite := rewriting(store, source, "rewritten", &calls)
	first, _ := rewriteTop(t, ref, "v1", rewrite)

	info, err := store.Content.Info(ctx, source.Digest)
	require.NoError(t, err)
	var records []string
	for label := range info.Labels {
		if strings.HasPrefix(label, "buildkit.io/blob/rewrite.") {
			records = append(records, label)
		}
	}
	require.Len(t, records, 1)
	info.Labels[records[0]] = "{"
	_, err = store.Content.Update(ctx, info, "labels."+records[0])
	require.NoError(t, err)

	second, reused := rewriteTop(t, ref, "v1", rewrite)
	require.False(t, reused)
	require.Equal(t, first, second)
	_, reused = rewriteTop(t, ref, "v1", rewrite)
	require.True(t, reused, "rewriting again repairs the record")
	require.EqualValues(t, 2, calls.Load())
}

func TestRewrittenLayerConcurrentCalls(t *testing.T) {
	for name, cancelFirst := range map[string]bool{"rewrite once": false, "first canceled": true} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			store := testutil.NewStore(t)
			ref, _ := store.Build(t, nil, "a.txt", "source bytes")
			chains := []*bkcache.ExportChain{exportChain(t, ref), exportChain(t, ref)}
			source := chains[0].Layers[0].Descriptor
			var calls atomic.Int64
			rewrite := rewriting(store, source, "rewritten", &calls)

			started, finish := make(chan struct{}), make(chan struct{})
			blocked := func(ctx context.Context) (*ocispecs.Descriptor, error) {
				close(started)
				select {
				case <-finish:
					return rewrite(ctx)
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			type result struct {
				reused bool
				err    error
			}
			call := func(ctx context.Context, chain *bkcache.ExportChain, rewrite layerRewrite) <-chan result {
				done := make(chan result, 1)
				go func() {
					_, reused, err := chain.RewrittenLayer(ctx, 0, "v1", rewrite)
					done <- result{reused, err}
				}()
				return done
			}

			firstCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			first := call(firstCtx, chains[0], blocked)
			<-started
			second := call(ctx, chains[1], rewrite)
			require.Eventually(t, func() bool {
				return bkcache.RewriteCallers(store.Manager, source.Digest, "v1") == 2
			}, time.Minute, time.Millisecond)

			if cancelFirst {
				cancel()
				require.ErrorIs(t, (<-first).err, context.Canceled)
				require.Equal(t, result{}, <-second, "the waiting call rewrites in its turn")
			} else {
				close(finish)
				require.Equal(t, result{}, <-first)
				require.Equal(t, result{reused: true}, <-second)
			}
			require.EqualValues(t, 1, calls.Load())
		})
	}
}
