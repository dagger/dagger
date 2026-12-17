package core

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
)

// A row that borrows a module object from its list depends on the results the
// object reports as held, and the list owns the results the object's attach
// hook returned. The two must name the same results, so a row never names a
// result it doesn't depend on. The reports are read after the hook, as the
// cache reads them.

// resultValues is the set of the values results hold. Two results of one row
// hold one value.
func resultValues(results []dagql.AnyResult) map[dagql.Typed]bool {
	values := make(map[dagql.Typed]bool, len(results))
	for _, res := range results {
		values[res.Unwrap()] = true
	}
	return values
}

func requireHeldResultsAreWhatTheHookReturned(t *testing.T, obj *ModuleObject, self dagql.AnyResult, attach func(dagql.AnyResult) (dagql.AnyResult, error), want int) {
	t.Helper()
	owned, err := obj.AttachDependencyResults(t.Context(), self, attach)
	require.NoError(t, err)
	require.Equal(t, resultValues(owned), resultValues(obj.HeldResults()))
	require.Len(t, resultValues(owned), want, "the object holds the results the test gave it")
}

// requireFixtureHeldResults does so for an object of the fixture's module.
func requireFixtureHeldResults(t *testing.T, fx *heldItemFixture, obj *ModuleObject, want int) {
	t.Helper()
	fx.handles++
	self, err := dagql.NewObjectResultForCall(obj, fx.f.dag, moduleObjectTestSyntheticCall(fmt.Sprintf("owner-%d", fx.handles), obj))
	require.NoError(t, err)
	owned, err := obj.AttachDependencyResults(fx.ctx, self, fx.attach)
	require.NoError(t, err)
	require.Equal(t, resultValues(owned), resultValues(obj.HeldResults()))
	require.Len(t, resultValues(owned), want, "the object holds the results the test gave it")
}

func TestModuleObjectHeldResultsAreWhatItsHookReturns(t *testing.T) {
	t.Parallel()
	fx := newHeldItemFixture(t)
	id := func() string { return fx.handleID(fx.handle()) }
	for _, tc := range []struct {
		name   string
		fields func() map[string]any
		// want is the number of results the object holds: its module and
		// the results its fields hold.
		want int
	}{
		{
			name:   "no field holds a result",
			fields: func() map[string]any { return map[string]any{"message": "none", "maybe": nil} },
			want:   1,
		},
		{
			name:   "a handle",
			fields: func() map[string]any { return map[string]any{"peer": id()} },
			want:   2,
		},
		{
			name:   "a present optional handle",
			fields: func() map[string]any { return map[string]any{"maybe": id()} },
			want:   2,
		},
		{
			name: "a list of handles and inline objects",
			fields: func() map[string]any {
				return map[string]any{"peers": []any{id(), map[string]any{"message": "inline", "peer": id()}, id()}}
			},
			want: 4,
		},
		{
			name: "inline objects inside inline objects",
			fields: func() map[string]any {
				return map[string]any{"inline": map[string]any{"message": "outer", "inline": map[string]any{"message": "inner", "peers": []any{id()}}}}
			},
			want: 2,
		},
		{
			name: "a private field",
			fields: func() map[string]any {
				return map[string]any{"message": "private", "secret": id(), "secrets": []any{id(), "a string"}}
			},
			want: 3,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := &ModuleObject{Module: fx.mod, TypeDef: fx.itemDef, Fields: tc.fields()}
			requireFixtureHeldResults(t, fx, obj, tc.want)
		})
	}
}

// A view's sources and a collection's base are held too, and so are the
// results in a collection's stored list.
func TestModuleObjectHeldResultsOfAViewAndACollection(t *testing.T) {
	t.Parallel()
	fx := newHeldItemFixture(t)
	t.Run("a view", func(t *testing.T) {
		source, ok := fx.handle().(dagql.AnyObjectResult)
		require.True(t, ok)
		obj := &ModuleObject{
			Module:       fx.mod,
			TypeDef:      fx.itemDef,
			Fields:       map[string]any{"peer": fx.handleID(fx.handle())},
			ArtifactView: &ArtifactView{sources: []dagql.AnyObjectResult{source}},
		}
		requireFixtureHeldResults(t, fx, obj, 3)
	})
	t.Run("a collection with another collection as its base, and a stored list", func(t *testing.T) {
		original, _ := collectionTestObject(t, TypeDefKindString, []any{"a", "b", "c"})
		key, err := collectionKeyFromInput(dagql.String("b"))
		require.NoError(t, err)
		subset, err := original.collectionSubset(t.Context(), []collectionKey{key})
		require.NoError(t, err)
		require.NotNil(t, subset.CollectionBase)
		require.True(t, subset.CollectionBase.Unwrap() != dagql.Typed(subset), "the subset has another collection as its base")
		subset.Fields["entries"] = []any{
			map[string]any{"message": "one", "peer": fx.handle()},
			map[string]any{"message": "two", "peers": []any{fx.handle()}},
		}
		// The collection and its base are not results of the fixture's server.
		self, err := dagql.NewResultForCall(subset, moduleObjectTestSyntheticCall("subset", subset))
		require.NoError(t, err)
		requireHeldResultsAreWhatTheHookReturned(t, subset, self, func(res dagql.AnyResult) (dagql.AnyResult, error) { return res, nil }, 3)
	})
}
