package core

import (
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	bkcache "github.com/dagger/dagger/engine/snapshots"
)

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

	stop := make(chan struct{})
	var readers sync.WaitGroup
	for range 3 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				cache.UsageEntriesAll(ctx)
			}
		}()
	}
	defer func() {
		close(stop)
		readers.Wait()
	}()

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
