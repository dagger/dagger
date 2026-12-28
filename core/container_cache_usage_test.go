package core

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	bkcache "github.com/dagger/dagger/engine/snapshots"
)

// While a group of a container runs some of its step, its usage reads fail
// instead of reading what the group is filling, and a usage pass over the cache
// neither waits for the group nor reads the container's fields. A group that
// only copies a part excludes no read (containerGroupCopies): the reads answer
// with what the container holds by then. Once every group is done, they answer
// with all of it.
func TestContainerCacheUsageReadsWhileAGroupRuns(t *testing.T) {
	for _, tc := range []struct {
		name string
		// open is the part whose group stays open, and before are those evaluated
		// before it.
		open   dagql.PartKey
		before []dagql.PartKey
		copies bool
	}{
		{name: "a group that runs the step", open: ContainerPartMetadata},
		{name: "a group that copies a part", open: ContainerPartMount("/old"), before: []dagql.PartKey{ContainerPartMetadata, ContainerPartFS, ContainerPartExecMeta}, copies: true},
	} {
		t.Run(tc.name, func(t *testing.T) { testContainerCacheUsageReadsWhileAGroupRuns(t, tc.open, tc.before, tc.copies) })
	}
}

func testContainerCacheUsageReadsWhileAGroupRuns(t *testing.T, open dagql.PartKey, before []dagql.PartKey, copies bool) {
	ctx, cache, srv, sessionID := newContainerPartsTestCtx(t)

	mounted := &cacheVolumeTestImmutableRef{id: "usage-mounted-ref", snapshotID: "usage-mounted", size: 7}
	entered := make(chan struct{})
	release := make(chan struct{})
	stayOpen := func() {
		close(entered)
		<-release
	}
	baseOp := &containerPartsTestBaseOp{
		LazyState:      NewLazyState(),
		mountTargets:   []string{"/old"},
		mountSnapshots: map[string]bkcache.ImmutableRef{"/old": mounted},
	}
	if copies {
		baseOp.mountBodyHook = func(string) { stayOpen() }
	} else {
		baseOp.metaBodyHook = stayOpen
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
	for _, part := range before {
		require.NoError(t, cache.EvaluateParts(ctx, baseRes, part))
	}

	// The group's body stays open until the test ends, whichever way it ends.
	var releaseOnce sync.Once
	releaseGroup := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseGroup()

	evaluated := make(chan error, 1)
	go func() { evaluated <- cache.EvaluateParts(ctx, baseRes, open) }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the group never started")
	}

	// Both reads and the pass run on another goroutine, under one bounded
	// wait, so that a read that waits for the group fails the test instead of
	// blocking it. The assertions run on the test's goroutine.
	var (
		identities    []string
		identitiesErr error
		size          int64
		known         bool
		sizeErr       error
	)
	read := make(chan struct{})
	go func() {
		defer close(read)
		identities, identitiesErr = base.CacheUsageIdentitiesChecked()
		size, known, sizeErr = base.CacheUsageSize(ctx, nil, "usage-mounted")
		cache.UsageEntriesAll(ctx)
	}()
	select {
	case <-read:
	case <-time.After(10 * time.Second):
		t.Fatal("a usage read or pass waited for a container's running group")
	}
	if copies {
		require.NoError(t, identitiesErr)
		require.Equal(t, []string{"usage-mounted"}, identities, "the body has set its part, and stays open")
		require.NoError(t, sizeErr)
		require.True(t, known)
		require.EqualValues(t, 7, size)
	} else {
		require.ErrorIs(t, identitiesErr, dagql.ErrPersistStateNotReady)
		require.NoError(t, sizeErr, "a busy container's size is unknown, not an error")
		require.False(t, known)
		require.Zero(t, size)
	}

	releaseGroup()
	require.NoError(t, <-evaluated)
	require.NoError(t, cache.EvaluateParts(ctx, baseRes, ContainerPartMount("/old")))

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
