package core

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	bkcache "github.com/dagger/dagger/engine/snapshots"
)

// loopUsagePasses runs whole usage passes, as cache GC does, in n goroutines
// until the function it returns is called, which waits for them.
func loopUsagePasses(ctx context.Context, cache *dagql.Cache, n int) (stop func()) {
	done := make(chan struct{})
	var readers sync.WaitGroup
	for range n {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-done:
					return
				default:
				}
				cache.UsageEntriesAll(ctx)
			}
		}()
	}
	return func() {
		close(done)
		readers.Wait()
	}
}

// The cache holds a container from the moment its call returns, and the call's
// evaluation then mutates that same container in place. A usage pass that runs
// meanwhile, as cache GC does, must not read the container's mounts while an
// evaluation rewrites them. Without the guard, the pass indexes past the end
// of a mount list that a withoutMount evaluation has just shortened
// (index out of range [1] with length 1), and the race detector reports the
// unsynchronized reads of the mount list.
//
// The test needs no ordering between the pass and the evaluations. Readers
// loop through whole usage passes while each container's metadata group runs
// once, copying the parent's two mounts and then removing one.
func TestCacheUsagePassWhileContainersEvaluateMountRemoval(t *testing.T) {
	ctx, cache, srv, sessionID := newContainerPartsTestCtx(t)
	defer loopUsagePasses(ctx, cache, 3)()

	for i := range 150 {
		name := fmt.Sprintf("usage-removal-%d", i)
		baseOp := &containerPartsTestBaseOp{LazyState: NewLazyState()}
		base := &Container{
			FS:           new(LazyAccessor[*Directory, *Container]),
			MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
			Mounts: ContainerMounts{
				{Target: "/old", Readonly: true, DirectorySource: new(LazyAccessor[*Directory, *Container])},
				{Target: "/keep", Readonly: true, DirectorySource: new(LazyAccessor[*Directory, *Container])},
			},
			Lazy: baseOp,
		}
		baseRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, name+"-base", base)

		// The child as its call left it in the cache, with the mount already
		// removed. Its metadata evaluation copies the parent's mounts again
		// and removes the mount a second time, so the mount list grows to two
		// and shrinks to one while the usage pass reads the child.
		clonedMounts, err := CloneContainerMounts(ctx, base.Mounts)
		require.NoError(t, err)
		child := &Container{
			FS:           new(LazyAccessor[*Directory, *Container]),
			MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
			Mounts:       clonedMounts,
		}
		_, err = child.WithoutMount(ctx, "/old")
		require.NoError(t, err)
		child.Lazy = &ContainerWithoutMountLazy{LazyState: NewLazyState(), Parent: baseRes, Target: "/old"}
		childRes := attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, name+"-child", child)

		require.NoError(t, cache.EvaluateParts(ctx, childRes, ContainerPartMetadata))
		require.Nil(t, child.mountAt("/old"))
		require.NotNil(t, child.mountAt("/keep"))
	}
}

// The cache can see a container as soon as its call returns, before the cache
// has attached the container's dependencies, and attaching rewrites the
// FilesSource and filesShared of every mount that has a files source. A usage
// pass that runs meanwhile must not copy those mounts.
func TestCacheUsagePassWhileContainersAttachFilesMounts(t *testing.T) {
	ctx, cache, srv, sessionID := newContainerPartsTestCtx(t)
	defer loopUsagePasses(ctx, cache, 3)()

	for i := range 150 {
		mounts := make(ContainerMounts, 0, 8)
		for j := range 8 {
			mounts = append(mounts, ContainerMount{
				Target:      fmt.Sprintf("/files-%d", j),
				Readonly:    true,
				FilesSource: &FilesMountSource{},
				filesShared: filesNamesShared,
			})
		}
		attachContainerPartsTestResult(t, ctx, cache, srv, sessionID, fmt.Sprintf("usage-attach-%d", i), &Container{
			FS:           new(LazyAccessor[*Directory, *Container]),
			MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container]),
			Mounts:       mounts,
		})
	}
}
