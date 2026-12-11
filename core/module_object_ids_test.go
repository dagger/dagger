package core

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
)

// An SDK that reads module objects in the engine is passed the IDs of its own
// module's objects, and reads the fields, private ones included, of those only.
func TestModuleObjectIDs(t *testing.T) {
	f := newModuleOwnershipTest(t)
	// Modules of one name are told apart by their sources' digests.
	f.dag.InstallObject(dagql.NewClass(f.dag, dagql.ClassOpts[*Directory]{Typed: &Directory{}}))
	dagql.Fields[*Directory]{
		dagql.Func("digest", func(_ context.Context, dir *Directory, _ struct{}) (dagql.String, error) {
			return dagql.String(dir.filesDigest), nil
		}),
	}.Install(f.dag)
	ctx := f.session("reader")
	mine := f.module(ctx, "mine", moduleOwnershipModuleOpts{variant: "mine", revision: "one", explicitConstructor: true})
	other := f.module(ctx, "other", moduleOwnershipModuleOpts{variant: "other", explicitConstructor: true})
	mineDef := f.install(ctx, f.dag, mine)
	f.install(ctx, f.dag, other)

	var own, foreign dagql.ObjectResult[*ModuleObject]
	require.NoError(t, f.dag.Select(ctx, f.dag.Root(), &own, dagql.Selector{Field: "mine"}))
	require.NoError(t, f.dag.Select(ctx, f.dag.Root(), &foreign, dagql.Selector{Field: "other"}))

	// A function's arguments are inputs holding IDs, here in a list of
	// optional objects.
	ownID, err := own.ID()
	require.NoError(t, err)
	listType := &ListType{Underlying: &NullableType{Inner: &ModuleObjectType{mod: mine, typeDef: mineDef}}}
	optional := dagql.DynamicOptional{Elem: dagql.AnyID{}, Value: dagql.NewAnyID(ownID), Valid: true}
	converted, err := sdkInputWithObjectIDs(ctx, mine, listType, dagql.DynamicArrayInput{
		Elem:   optional,
		Values: []dagql.Input{optional},
	})
	require.NoError(t, err)
	items, ok := converted.([]any)
	require.True(t, ok, "%T", converted)
	require.Len(t, items, 1)
	id, ok := items[0].(string)
	require.True(t, ok, "an object of the module's own is passed as its ID, got %T", items[0])

	fields, err := ModuleObjectSDKFields(ctx, mine, mineDef.OriginalName, id)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"message": "from runtime"}, fields)

	// The module loaded another way is the same module: its functions are passed
	// the object's ID and read its fields.
	again := f.module(ctx, "mine", moduleOwnershipModuleOpts{variant: "again", revision: "one", explicitConstructor: true})
	passed, err := sdkInputWithObjectIDs(ctx, again, &ModuleObjectType{mod: again, typeDef: mineDef},
		dagql.NewAnyID(ownID))
	require.NoError(t, err)
	require.IsType(t, "", passed)
	fields, err = ModuleObjectSDKFields(ctx, again, mineDef.OriginalName, id)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"message": "from runtime"}, fields)

	// Another module's object, one source installed under another name, the
	// module at a changed revision of its source, and an object of another of
	// the module's types are passed as their fields, as to any SDK, and are not
	// read by their IDs.
	asFields := func(to dagql.ObjectResult[*Module], def *ObjectTypeDef, value dagql.AnyID) {
		t.Helper()
		passed, err := sdkInputWithObjectIDs(ctx, to, &ModuleObjectType{mod: to, typeDef: def}, value)
		require.NoError(t, err)
		require.Equal(t, map[string]any{"message": "from runtime"}, passed)
	}
	foreignID, err := foreign.ID()
	require.NoError(t, err)
	asFields(mine, mineDef, dagql.NewAnyID(foreignID))
	encoded, err := foreignID.Encode()
	require.NoError(t, err)
	_, err = ModuleObjectSDKFields(ctx, mine, mineDef.OriginalName, encoded)
	require.ErrorContains(t, err, `is not an object of module "mine"`)
	require.ErrorIs(t, err, ErrNotOwnObject)

	alias := f.module(ctx, "mine", moduleOwnershipModuleOpts{variant: "alias", installedAs: "msrv", revision: "one", explicitConstructor: true})
	asFields(alias, mineDef, dagql.NewAnyID(ownID))
	_, err = ModuleObjectSDKFields(ctx, alias, mineDef.OriginalName, id)
	require.ErrorContains(t, err, `is not an object of module "msrv"`)
	require.ErrorIs(t, err, ErrNotOwnObject)

	changed := f.module(ctx, "mine", moduleOwnershipModuleOpts{variant: "changed", revision: "two", explicitConstructor: true})
	asFields(changed, mineDef, dagql.NewAnyID(ownID))
	_, err = ModuleObjectSDKFields(ctx, changed, mineDef.OriginalName, id)
	require.ErrorIs(t, err, ErrNotOwnObject)

	otherType := mineDef.Clone()
	otherType.Name, otherType.OriginalName = "MineSecond", "Second"
	asFields(mine, otherType, dagql.NewAnyID(ownID))
	_, err = ModuleObjectSDKFields(ctx, mine, "Second", id)
	require.ErrorContains(t, err, `is not a Second of module "mine"`)
	require.NotErrorIs(t, err, ErrNotOwnObject)
}

// IsModuleObjectOfAsLoaded tells a module's own object by how the modules were
// loaded, reading no source. It never says an object is a module's own where
// isModuleObjectOf, which reads the sources of modules that were loaded two
// ways, does not.
func TestModuleObjectOfAsLoaded(t *testing.T) {
	f := newModuleOwnershipTest(t)
	f.dag.InstallObject(dagql.NewClass(f.dag, dagql.ClassOpts[*Directory]{Typed: &Directory{}}))
	dagql.Fields[*Directory]{
		dagql.Func("digest", func(_ context.Context, dir *Directory, _ struct{}) (dagql.String, error) {
			return dagql.String(dir.filesDigest), nil
		}),
	}.Install(f.dag)
	ctx := f.session("reader")
	mine := f.module(ctx, "mine", moduleOwnershipModuleOpts{variant: "mine", revision: "one", explicitConstructor: true})
	other := f.module(ctx, "other", moduleOwnershipModuleOpts{variant: "other", explicitConstructor: true})
	f.install(ctx, f.dag, mine)
	f.install(ctx, f.dag, other)

	var own, foreign dagql.ObjectResult[*ModuleObject]
	require.NoError(t, f.dag.Select(ctx, f.dag.Root(), &own, dagql.Selector{Field: "mine"}))
	require.NoError(t, f.dag.Select(ctx, f.dag.Root(), &foreign, dagql.Selector{Field: "other"}))

	require.True(t, IsModuleObjectOfAsLoaded(own.Self(), mine), "the module the object was made by")
	require.False(t, IsModuleObjectOfAsLoaded(foreign.Self(), mine), "another module's object")
	require.False(t, IsModuleObjectOfAsLoaded(nil, mine))
	require.False(t, IsModuleObjectOfAsLoaded(own.Self(), dagql.ObjectResult[*Module]{}))

	for name, opts := range map[string]moduleOwnershipModuleOpts{
		// The same module loaded another way.
		"again": {variant: "again", revision: "one", explicitConstructor: true},
		// One source installed under another name.
		"alias": {variant: "alias", installedAs: "msrv", revision: "one", explicitConstructor: true},
		// The module at a changed revision of its source.
		"changed": {variant: "changed", revision: "two", explicitConstructor: true},
	} {
		loaded := f.module(ctx, "mine", opts)
		full, err := isModuleObjectOf(ctx, own.Self(), loaded)
		require.NoError(t, err, name)
		if IsModuleObjectOfAsLoaded(own.Self(), loaded) {
			require.True(t, full, "%s: an object that is not the module's own by its source is not by its load", name)
		}
		if name != "again" {
			require.False(t, full, name)
			require.False(t, IsModuleObjectOfAsLoaded(own.Self(), loaded), name)
		}
	}
}
