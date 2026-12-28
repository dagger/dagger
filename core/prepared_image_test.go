package core

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
)

// Two runs of one call that a session holds each have their own prepared
// image: the manifest and layers of one are never read for the other.
func TestPreparedImageKeyPerRun(t *testing.T) {
	t.Parallel()
	env := newPersistedFamiliesTestEnv(t, "prepared-image")
	ctx, cache, srv := env.open(t)

	// The first run takes a resource the second session lacks, so the second
	// session runs the call again.
	platform := Platform{OS: "linux", Architecture: "amd64"}
	handle := dagql.SessionResourceHandle("secret:sha256:prepared-image")
	first := env.attachWithResourceHandle(t, ctx, cache, srv, "container", NewContainer(platform), handle).(dagql.ObjectResult[*Container])
	env.session = "prepared-image-other"
	second := env.attach(t, ctx, cache, srv, "container", NewContainer(platform)).(dagql.ObjectResult[*Container])

	firstRecipe, err := first.RecipeDigest(ctx)
	require.NoError(t, err)
	secondRecipe, err := second.RecipeDigest(ctx)
	require.NoError(t, err)
	require.Equal(t, firstRecipe, secondRecipe, "two runs of one call")

	key := func(ctr dagql.AnyResult) string {
		k, err := preparedImageKey(ctx, "session", ctr, "", "")
		require.NoError(t, err)
		return k
	}
	require.Equal(t, key(first), key(first))
	require.NotEqual(t, key(first), key(second))
}
