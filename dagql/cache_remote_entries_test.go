package dagql

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// EntryRecipe names an entry by the recipe digest of its call. It reports false for a
// number that the cache has no entry for.
func TestEntryRecipeIsTheRecipeOfItsCall(t *testing.T) {
	t.Parallel()
	ctx, c, srv := transferTestCache(t)
	res := persistedListTestResult(t, ctx, c, srv, "named", &transferTestValue{Text: "named"})
	want, err := res.cacheSharedResult().loadResultCall().deriveRecipeDigest(c)
	require.NoError(t, err)
	number := uint64(res.cacheSharedResult().id)
	recipe, ok := c.EntryRecipe(number)
	require.True(t, ok)
	require.Equal(t, want, recipe)
	require.Equal(t, []uint64{number}, c.EquivalentEntries(recipe.String()), "the recipe finds the entry")

	_, ok = c.EntryRecipe(1 << 40)
	require.False(t, ok, "no entry, no recipe")
}
