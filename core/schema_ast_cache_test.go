package core

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSchemaASTCacheScopes(t *testing.T) {
	f := newModuleOwnershipTest(t)
	ctx := f.session("schema-ast-memo")
	module := f.module(ctx, "fixture", moduleOwnershipModuleOpts{})
	mods := []modInstall{{mod: NewUserMod(module)}}
	first := schemaASTCache(mods)
	require.NotNil(t, first)
	require.Same(t, first, schemaASTCache(mods), "sessions installing the same modules share their description")
	require.Same(t, first, schemaASTCache([]modInstall{{mod: NewUserMod(module)}}))
	require.NotSame(t, first, schemaASTCache([]modInstall{{mod: NewUserMod(module), opts: InstallOpts{Main: true}}}))
	other := f.module(ctx, "fixture", moduleOwnershipModuleOpts{variant: "other"})
	require.NotSame(t, first, schemaASTCache([]modInstall{{mod: NewUserMod(other)}}))
	require.Nil(t, schemaASTCache([]modInstall{{mod: &memoTestMod{name: "dynamic"}}}))

	// Only metadata is shared across roots; the builder still owns a separate
	// registry for every root, as TestSchemaBuilderMemo also requires.
	memo := NewSchemaBuilderMemo()
	a := memo.Get(NewSchemaBuilder(&Query{}, []Mod{NewUserMod(module)}))
	b := memo.Get(NewSchemaBuilder(&Query{}, []Mod{NewUserMod(module)}))
	require.NotSame(t, a, b)

	// .env defaults are expanded against the building client's host when
	// installing, so they may differ between callers of the same operational
	// module result.
	require.NoError(t, module.Self().GetSource().SetUserDefaults(ctx, NewEnvFile(true).WithVariable("LABEL", "from-env-file")))
	require.Nil(t, schemaASTCache(mods))
}
