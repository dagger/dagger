package core

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dagger/dagger/core/dagaddress"
	"github.com/dagger/dagger/dagql"
	"github.com/stretchr/testify/require"
)

func collectionArtifactFixture(t *testing.T) *Artifacts {
	t.Helper()
	// Filtered expansion records the owning module and schema path. These
	// detached values supply metadata only; every item key below is bound.
	module, err := dagql.NewResultForCall(&Module{NameField: "app"}, moduleObjectTestSyntheticCall("fixtureModule", &Module{}))
	require.NoError(t, err)
	typ, err := dagql.NewResultForCall((&TypeDef{}).WithKind(TypeDefKindString), moduleObjectTestSyntheticCall("fixtureType", &TypeDef{}))
	require.NoError(t, err)
	artifacts := &Artifacts{}
	for _, field := range []string{"items", "other"} {
		dim := &ArtifactDimension{Identifier: "app/" + field, CollectionType: "app/" + field, ItemType: "Item", Name: "item", QualifiedName: "app-" + field}
		collection := &ModTreeNode{Name: field, Module: dagql.ObjectResult[*Module]{Result: module}, Type: dagql.ObjectResult[*TypeDef]{Result: typ}}
		artifacts.Entries = append(artifacts.Entries, &Artifact{Path: []string{field}, Node: collection, TypeName: "Items"})
		for _, key := range []string{"b", "a"} {
			artifacts.Entries = append(artifacts.Entries, &Artifact{
				Path: []string{field}, TypeName: "Item",
				Node: &ModTreeNode{Parent: collection, Name: "get", CollectionDimension: dim, CollectionKey: &key},
			})
		}
	}
	artifacts.AllDimensions = artifacts.DimensionDefinitions()
	return artifacts
}

// parallelCollectionFixture exercises both independent templates and multiple
// receivers produced by a single template's outer collection.
func parallelCollectionFixture(nested bool) (*Artifacts, artifactCollectionKeyFunc) {
	all := &Artifacts{}
	outer := &ArtifactDimension{Identifier: "Modules", CollectionType: "Modules", ItemType: "Module", Name: "module"}
	inner := &ArtifactDimension{Identifier: "Tests", CollectionType: "Tests", ItemType: "Test", Name: "test"}
	if nested {
		root := &ModTreeNode{Name: "modules"}
		module := &ModTreeNode{Name: "get", Parent: root, CollectionDimension: outer}
		tests := &ModTreeNode{Name: "tests", Parent: module}
		item := &ModTreeNode{Name: "get", Parent: tests, CollectionDimension: inner}
		all.Entries = append(all.Entries, &Artifact{Path: []string{"modules", "tests", "check"}, Node: &ModTreeNode{Name: "check", Parent: item}})
	} else {
		for _, name := range []string{"b", "a"} {
			root := &ModTreeNode{Name: name}
			item := &ModTreeNode{Name: "get", Parent: root, CollectionDimension: inner, CollectionRoute: []string{name}}
			all.Entries = append(all.Entries, &Artifact{Path: []string{name, "check"}, Node: &ModTreeNode{Name: "check", Parent: item}})
		}
	}
	all.AllDimensions = all.DimensionDefinitions()
	return all, func(_ context.Context, receiver *Artifact) ([]collectionKey, error) {
		if nested && receiver.Node.Name == "modules" {
			return []collectionKey{{text: "b"}, {text: "a"}}, nil
		}
		return nil, fmt.Errorf("unexpected collection receiver %q (leaf must remain deferred)", receiver.Node.Name)
	}
}

func parallelCollectionReceiver(nested bool, receiver *Artifact) string {
	if nested && receiver.Node.Name == "tests" {
		return *receiver.Node.Parent.CollectionKey
	}
	return receiver.Node.Name
}

func TestArtifactCollectionParallelExpansion(t *testing.T) {
	for _, nested := range []bool{false, true} {
		t.Run(fmt.Sprintf("nested=%t", nested), func(t *testing.T) {
			all, fallback := parallelCollectionFixture(nested)
			// The deadline only guards against deadlocks in a serial regression;
			// overlap is proved by both receivers reaching the barrier.
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var arrived atomic.Int32
			ready := make(chan struct{})
			secondReturned := make(chan struct{})
			keys := func(ctx context.Context, receiver *Artifact) ([]collectionKey, error) {
				name := parallelCollectionReceiver(nested, receiver)
				if name != "b" && name != "a" {
					return fallback(ctx, receiver)
				}
				if arrived.Add(1) == 2 {
					close(ready)
				}
				select {
				case <-ready:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				if name == "b" {
					select {
					case <-secondReturned:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				} else {
					close(secondReturned)
				}
				return []collectionKey{{text: "z"}, {text: "x"}}, nil
			}
			expanded, err := all.expand(ctx, keys)
			require.NoError(t, err)
			require.EqualValues(t, 2, arrived.Load())
			var uris []string
			for _, item := range expanded.Entries {
				uri, err := item.URI(false)
				require.NoError(t, err)
				uris = append(uris, uri)
			}
			if nested {
				require.Equal(t, []string{
					"dag://#Test.check&module=b&test=z", "dag://#Test.check&module=b&test=x",
					"dag://#Test.check&module=a&test=z", "dag://#Test.check&module=a&test=x",
				}, uris)
			} else {
				require.Equal(t, []string{
					"dag://#Test.check&test=b.z", "dag://#Test.check&test=b.x", "dag://#Test.check&test=a.z", "dag://#Test.check&test=a.x",
				}, uris)
			}
			for _, template := range all.Entries {
				require.Nil(t, template.Node.Parent.CollectionKey, "templates must not be mutated")
			}
		})
	}
}

func TestArtifactCollectionParallelCancellation(t *testing.T) {
	for _, nested := range []bool{false, true} {
		for _, external := range []bool{false, true} {
			t.Run(fmt.Sprintf("nested=%t/external=%t", nested, external), func(t *testing.T) {
				all, fallback := parallelCollectionFixture(nested)
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				siblingStarted := make(chan struct{})
				siblingStopped := make(chan struct{})
				failure := errors.New("enumeration failed")
				keys := func(ctx context.Context, receiver *Artifact) ([]collectionKey, error) {
					switch parallelCollectionReceiver(nested, receiver) {
					case "b":
						select {
						case <-siblingStarted:
						case <-ctx.Done():
							return nil, ctx.Err()
						}
						if external {
							cancel()
							return nil, ctx.Err()
						}
						return nil, failure
					case "a":
						close(siblingStarted)
						<-ctx.Done()
						close(siblingStopped)
						return nil, ctx.Err()
					default:
						return fallback(ctx, receiver)
					}
				}
				expanded, err := all.expand(ctx, keys)
				if external {
					require.ErrorIs(t, err, context.Canceled)
				} else {
					require.ErrorIs(t, err, failure)
				}
				require.Nil(t, expanded, "do not expose partial expansion")
				select {
				case <-siblingStopped:
				default:
					t.Fatal("expansion must wait for canceled workers")
				}
			})
		}
	}
}

func TestArtifactCollectionExpansionPrunesParents(t *testing.T) {
	all, fallback := parallelCollectionFixture(true)
	for i, selected := range []*Artifacts{
		all.FilterDimensionKeys("module", []string{"a"}).FilterDimensionKeys("test", []string{"x"}),
		all.FilterDimensionKeys("module", []string{}),
	} {
		var calls atomic.Int32
		expanded, err := selected.expand(t.Context(), func(ctx context.Context, receiver *Artifact) ([]collectionKey, error) {
			if receiver.Node.Name == "tests" {
				if *receiver.Node.Parent.CollectionKey != "a" {
					return nil, errors.New("filtered parent was evaluated")
				}
				calls.Add(1)
				return []collectionKey{{text: "z"}, {text: "x"}}, nil
			}
			return fallback(ctx, receiver)
		})
		require.NoError(t, err)
		require.EqualValues(t, 1-i, calls.Load())
		require.Len(t, expanded.Entries, int(calls.Load()))
		if calls.Load() != 0 {
			require.Equal(t, []*ArtifactDimensionKey{{Dimension: "Modules", Key: "a"}, {Dimension: "Tests", Key: "x"}}, expanded.Entries[0].DimensionKeys)
		}
	}
}

func TestArtifactCollectionDimensionBinding(t *testing.T) {
	all := collectionArtifactFixture(t)
	// A path filter does not narrow name resolution.
	for _, selected := range []*Artifacts{all, all.FilterPath([]string{"items"})} {
		_, err := selected.FilterDimensionKeys("item", []string{"a"}).BindDimensions()
		require.ErrorContains(t, err, "ambiguous dimension")
	}
	for _, selected := range []*Artifacts{
		all.FilterPath([]string{"items"}).FilterDimensionKeys("app-items", []string{"a"}),
		all.FilterPath([]string{"items"}).FilterDimensionKeys("app/items", []string{"a"}),
	} {
		expanded, err := selected.Expand(context.Background())
		require.NoError(t, err)
		require.Len(t, expanded.Entries, 1)
		require.NotNil(t, expanded.Entries[0].View, "a key filter gives its entries the view that keeps those keys")
		require.Equal(t, []*ArtifactDimensionKey{{Dimension: "app/items", Key: "a"}, {Dimension: "type:Item", Key: "items"}}, expanded.Entries[0].DimensionKeys)
		uri, err := expanded.Entries[0].URI(false)
		require.NoError(t, err)
		require.Equal(t, "dag://#Item&app-items=a", uri)
		for _, printed := range []string{uri, mustSelectionURI(t, expanded)} {
			addr, err := dagaddress.Parse(printed)
			require.NoError(t, err)
			roundTrip, err := all.FilterURI(addr)
			require.NoError(t, err)
			roundTrip, err = roundTrip.Expand(context.Background())
			require.NoError(t, err)
			require.Len(t, roundTrip.Entries, 1)
			require.Equal(t, expanded.Entries[0].DimensionKeys, roundTrip.Entries[0].DimensionKeys)
		}
	}
	require.Empty(t, all.Selector.Dimensions)
}

func TestArtifactCollectionDimensionAlternatives(t *testing.T) {
	all := collectionArtifactFixture(t)
	selected := all.FilterDimensions([]string{"app-items", "app-other"})
	expanded, err := selected.Expand(context.Background())
	require.NoError(t, err)
	require.Len(t, expanded.Entries, 4)
	narrowed, err := selected.FilterPath([]string{"items"}).FilterDimensionKeys("app-items", []string{"a"}).Expand(context.Background())
	require.NoError(t, err)
	require.Len(t, narrowed.Entries, 1)
	for _, names := range [][]string{nil, {}, {"missing"}} {
		empty, err := all.FilterDimensions(names).Expand(context.Background())
		require.NoError(t, err)
		require.Empty(t, empty.Entries)
	}
}

func TestArtifactCollectionExactEndpoints(t *testing.T) {
	all := collectionArtifactFixture(t)
	collection, err := all.FilterPath([]string{"items"}).Expand(context.Background())
	require.NoError(t, err)
	require.Len(t, collection.Entries, 1)
	require.Equal(t, "Items", collection.Entries[0].TypeName)
	wildcard, err := all.FilterPattern("item*")
	require.NoError(t, err)
	wildcard, err = wildcard.FilterPattern("*s")
	require.NoError(t, err)
	items, err := wildcard.Expand(context.Background())
	require.NoError(t, err)
	require.Len(t, items.Entries, 3)
	addr, err := dagaddress.Parse(mustSelectionURI(t, wildcard))
	require.NoError(t, err)
	roundTrip, err := all.FilterURI(addr)
	require.NoError(t, err)
	roundTrip, err = roundTrip.Expand(context.Background())
	require.NoError(t, err)
	require.Len(t, roundTrip.Entries, 3)
}

func TestArtifactCollectionExclusions(t *testing.T) {
	all, err := collectionArtifactFixture(t).FilterPattern("items*")
	require.NoError(t, err)
	exclusion, err := dagaddress.Parse("items?app-items=a")
	require.NoError(t, err)
	selected, err := all.WithoutURI(exclusion)
	require.NoError(t, err)
	require.Empty(t, all.Selector.ExcludedURIs)
	expanded, err := selected.Expand(t.Context())
	require.NoError(t, err)
	require.Len(t, expanded.Entries, 2)
	require.Equal(t, []*ArtifactDimensionKey{{Dimension: "type:Items", Key: "items"}}, expanded.Entries[0].DimensionKeys)
	require.Equal(t, []*ArtifactDimensionKey{{Dimension: "app/items", Key: "b"}, {Dimension: "type:Item", Key: "items"}}, expanded.Entries[1].DimensionKeys)
	for _, key := range []string{"a", "b"} {
		narrowed := all.FilterDimensionKeys("app-items", []string{key})
		narrowed, err = narrowed.WithoutURI(exclusion)
		require.NoError(t, err)
		expanded, err := narrowed.Expand(t.Context())
		require.NoError(t, err)
		if key == "a" {
			require.Empty(t, expanded.Entries)
		} else {
			require.Len(t, expanded.Entries, 1)
			require.Equal(t, []*ArtifactDimensionKey{{Dimension: "app/items", Key: "b"}, {Dimension: "type:Item", Key: "items"}}, expanded.Entries[0].DimensionKeys)
		}
	}
}

// A collection type owns its item type when its own module defines both and no
// other collection type of that module has the same item type. Only then is the
// collection labelled by its item type, so the label never depends on which
// other modules a session loads.
func TestArtifactCollectionOwnsItem(t *testing.T) {
	newCollection := func(t *testing.T, collectionModule, itemModule string) (*ObjectTypeDef, *ObjectTypeDef, *dagql.Server) {
		t.Helper()
		collection, srv := collectionTestObject(t, TypeDefKindString, []any{"one"})
		collection.TypeDef.SourceModuleName = collectionModule
		members, err := collection.TypeDef.CollectionMembers()
		require.NoError(t, err)
		item := members.Get.ReturnType.Self().AsObject.Value.Self()
		item.SourceModuleName = itemModule
		return collection.TypeDef, item, srv
	}
	// node holds the given collection types as its module and dependencies' types.
	node := func(t *testing.T, srv *dagql.Server, defs ...*ObjectTypeDef) *ModTreeNode {
		t.Helper()
		types := map[string]dagql.ObjectResult[*TypeDef]{}
		for _, def := range defs {
			obj := newTypeDefDetachedResult(t, srv, "owner-object-"+def.Name, def)
			types[def.Name] = newTypeDefDetachedResult(t, srv, "owner-type-"+def.Name, (&TypeDef{}).WithObjectTypeDef(obj))
		}
		return &ModTreeNode{types: types}
	}
	renamed := func(def *ObjectTypeDef, name, module string) *ObjectTypeDef {
		sibling := *def
		sibling.Name = name
		sibling.SourceModuleName = module
		return &sibling
	}

	t.Run("one module defines the collection and its item type", func(t *testing.T) {
		collection, item, srv := newCollection(t, "app", "app")
		require.True(t, node(t, srv, collection).ownsCollectionItem(collection, item))
	})
	t.Run("another module defines the item type", func(t *testing.T) {
		collection, item, srv := newCollection(t, "app", "lib")
		require.False(t, node(t, srv, collection).ownsCollectionItem(collection, item))
	})
	t.Run("a type of no module", func(t *testing.T) {
		collection, item, srv := newCollection(t, "", "")
		require.False(t, node(t, srv, collection).ownsCollectionItem(collection, item))
	})
	t.Run("a second collection type of the module with the same item type", func(t *testing.T) {
		collection, item, srv := newCollection(t, "app", "app")
		sibling := renamed(collection, "MoreItems", "app")
		n := node(t, srv, collection, sibling)
		require.False(t, n.ownsCollectionItem(collection, item))
		require.False(t, n.ownsCollectionItem(sibling, item))
	})
	t.Run("a collection type of another module with the same item type", func(t *testing.T) {
		collection, item, srv := newCollection(t, "app", "app")
		sibling := renamed(collection, "MoreItems", "lib")
		require.True(t, node(t, srv, collection, sibling).ownsCollectionItem(collection, item))
	})
	t.Run("a second collection type of the module with another item type", func(t *testing.T) {
		collection, item, srv := newCollection(t, "app", "app")
		other, otherItem, _ := newCollection(t, "app", "app")
		otherItem.Name = "OtherItem"
		sibling := renamed(other, "OtherItems", "app")
		n := node(t, srv, collection, sibling)
		require.True(t, n.ownsCollectionItem(collection, item))
	})
}
