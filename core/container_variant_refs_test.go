package core

import (
	"context"
	"testing"

	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/stretchr/testify/require"
)

// variantRefsTestContainer is a container whose metadata and rootfs are
// already settled, with a rootfs snapshot named by id.
func variantRefsTestContainer(platform Platform, id string) *Container {
	dir := &Directory{
		Platform: platform,
		Dir:      new(LazyAccessor[string, *Directory]),
		Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *Directory]),
	}
	dir.Snapshot.SetValue(&cacheVolumeTestImmutableRef{id: id, snapshotID: id})
	ctr := &Container{
		Platform: platform,
		FS:       new(LazyAccessor[*Directory, *Container]),
	}
	ctr.FS.SetValue(dir)
	return ctr
}

var variantRefsTestPlatforms = []Platform{
	{OS: "linux", Architecture: "amd64"},
	{OS: "linux", Architecture: "arm64"},
	{OS: "linux", Architecture: "arm", Variant: "v7"},
	{OS: "linux", Architecture: "arm", Variant: "v6"},
	{OS: "linux", Architecture: "386"},
	{OS: "linux", Architecture: "ppc64le"},
	{OS: "linux", Architecture: "s390x"},
	{OS: "linux", Architecture: "riscv64"},
}

// Each variant's goroutine writes the result map while the loop that starts
// them goes on, so the loop must not read that map. Run under the race
// detector this fails when it does, and without it a read that overlaps a
// write ends the process with "concurrent map read and map write".
func TestGetVariantRefsReturnsEveryPlatform(t *testing.T) {
	for range 200 {
		variants := make([]*Container, 0, len(variantRefsTestPlatforms))
		for _, platform := range variantRefsTestPlatforms {
			variants = append(variants, variantRefsTestContainer(platform, platform.Format()))
		}

		refs, err := getVariantRefs(context.Background(), variants)
		require.NoError(t, err)
		require.Len(t, refs, len(variantRefsTestPlatforms))
		for _, platform := range variantRefsTestPlatforms {
			export, ok := refs[platform.Format()]
			require.True(t, ok, platform.Format())
			require.Equal(t, platform.Format(), export.Ref.ID())
		}
	}
}

// A platform is a duplicate whether or not the variant that has it first has
// finished: the check is on the variants, not on what their goroutines have
// written so far.
func TestGetVariantRefsRejectsDuplicatePlatform(t *testing.T) {
	amd64 := Platform{OS: "linux", Architecture: "amd64"}
	for range 200 {
		variants := []*Container{
			variantRefsTestContainer(amd64, "first"),
			variantRefsTestContainer(amd64, "second"),
		}
		_, err := getVariantRefs(context.Background(), variants)
		require.ErrorContains(t, err, `duplicate platform "linux/amd64"`)
	}
}
