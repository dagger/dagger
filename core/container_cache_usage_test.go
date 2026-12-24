package core

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	bkcache "github.com/dagger/dagger/engine/snapshots"
)

// While one of a container's groups runs, its usage reads fail instead of
// reading what the group is filling, and a usage pass over the cache neither
// waits for the group nor reads the container's fields. Once the group is
// done, the reads answer.
func TestContainerCacheUsageReadsFailWhileAGroupRuns(t *testing.T) {
	ctx, cache, srv, sessionID := newContainerPartsTestCtx(t)

	mounted := &cacheVolumeTestImmutableRef{id: "usage-mounted-ref", snapshotID: "usage-mounted", size: 7}
	entered := make(chan struct{})
	release := make(chan struct{})
	baseOp := &containerPartsTestBaseOp{
		LazyState:      NewLazyState(),
		mountTargets:   []string{"/old"},
		mountSnapshots: map[string]bkcache.ImmutableRef{"/old": mounted},
		mountBodyHook: func(string) {
			close(entered)
			<-release
		},
	}
	base := &Container{
		FS:           new(LazyAccessor[*Directory, *Container]),
		MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
		Mounts: ContainerMounts{
			{Target: "/old", Readonly: true, DirectorySource: new(LazyAccessor[*Directory, *Container])},
		},
		Lazy: baseOp,
	}
	baseRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, "usage-reads-base", base)
	require.NoError(t, cache.EvaluateParts(ctx, baseRes, ContainerPartMetadata))
	require.NoError(t, cache.EvaluateParts(ctx, baseRes, ContainerPartFS))
	require.NoError(t, cache.EvaluateParts(ctx, baseRes, ContainerPartExecMeta))

	evaluated := make(chan error, 1)
	go func() { evaluated <- cache.EvaluateParts(ctx, baseRes, ContainerPartMount("/old")) }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		close(release)
		t.Fatal("the mount group never started")
	}

	_, err := base.CacheUsageIdentitiesChecked()
	require.ErrorIs(t, err, dagql.ErrPersistStateNotReady)
	size, known, err := base.CacheUsageSize(ctx, nil, "usage-mounted")
	require.NoError(t, err, "a busy container's size is unknown, not an error")
	require.False(t, known)
	require.Zero(t, size)

	passed := make(chan struct{})
	go func() {
		cache.UsageEntriesAll(ctx)
		close(passed)
	}()
	select {
	case <-passed:
	case <-time.After(10 * time.Second):
		close(release)
		t.Fatal("a usage pass waited for a container's running group")
	}

	close(release)
	require.NoError(t, <-evaluated)

	identities, err := base.CacheUsageIdentitiesChecked()
	require.NoError(t, err)
	require.Equal(t, []string{"usage-mounted"}, identities)
	size, known, err = base.CacheUsageSize(ctx, nil, "usage-mounted")
	require.NoError(t, err)
	require.True(t, known)
	require.EqualValues(t, 7, size)
	_, known, err = base.CacheUsageSize(ctx, nil, "other")
	require.NoError(t, err)
	require.False(t, known, "an identity the container does not hold has no size here")
}
