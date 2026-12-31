package dangv2_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vito/dang/v2/pkg/dang"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/core/schema"
	dangv2 "github.com/dagger/dagger/core/sdk/dang/v2"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
)

// A file's imports are its own, so what a directive's argument names is told by
// the file its member is written in, which for a member an extension adds need
// not be the file declaring the type. The engine gives a module no import but
// Dagger, which every file has, so the imports here are the test's.
func TestExtensionDirectivesReadTheirFile(t *testing.T) {
	ctx := engine.ContextWithClientMetadata(t.Context(), &engine.ClientMetadata{ClientID: "extend-test", SessionID: "extend-test"})
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = dagql.ContextWithCache(ctx, cache)
	base, err := schema.NewCoreSchemaBase(ctx, nil)
	require.NoError(t, err)
	srv, err := base.Fork(ctx, &core.Query{}, call.View(engine.Version))
	require.NoError(t, err)

	lib := func(ttl, path string) string {
		return dangv2.WriteDangFiles(t, map[string]string{
			"lib.dang": "pub ttl: String! = \"" + ttl + "\"\npub path: String! = \"" + path + "\"\n",
		})
	}
	ctx = dang.ContextWithImportConfigs(ctx,
		dang.ImportConfig{Name: "Dagger", Schema: dangv2.ContractTestSchema(), AutoImport: true},
		dang.ImportConfig{Name: "Lib", DangModuleDir: lib("20s", "/lib")},
		dang.ImportConfig{Name: "Other", DangModuleDir: lib("30s", "/other")},
	)

	// member is a method whose directives read ttl and path.
	member := func(name, ttl, path string) string {
		return "  " + name + "(dir: Directory! @defaultPath(path: " + path + ")): String! @cache(ttl: " + ttl + ") { \"\" }\n"
	}
	const directives = `
directive @cache(ttl: String!) on FIELD_DEFINITION
directive @defaultPath(path: String!) on ARGUMENT_DEFINITION
`
	type registered struct {
		ttl  int
		path string
	}
	for _, tc := range []struct {
		name            string
		base, extension string
		want            map[string]registered
	}{
		{
			name:      "an import only the extension's file has",
			base:      "type Mod {\n" + member("hello", `"10s"`, `"/base"`) + "}\n",
			extension: "import Lib\n\nextend type Mod {\n" + member("greeting", "Lib.ttl", "Lib.path") + "}\n",
			want:      map[string]registered{"hello": {10, "/base"}, "greeting": {20, "/lib"}},
		},
		{
			name:      "an import only the type's file has",
			base:      "import Lib\n\ntype Mod {\n" + member("hello", "Lib.ttl", "Lib.path") + "}\n",
			extension: "extend type Mod {\n" + member("greeting", `"10s"`, `"/extension"`) + "}\n",
			want:      map[string]registered{"hello": {20, "/lib"}, "greeting": {10, "/extension"}},
		},
		{
			name:      "a name each file imports from elsewhere",
			base:      "import Lib\n\ntype Mod {\n" + member("hello", "ttl", "path") + "}\n",
			extension: "import Other\n\nextend type Mod {\n" + member("greeting", "ttl", "path") + "}\n",
			want:      map[string]registered{"hello": {20, "/lib"}, "greeting": {30, "/other"}},
		},
	} {
		// The files are read in the order of their names.
		for order, extensionFile := range map[string]string{"extension first": "a.dang", "type first": "z.dang"} {
			t.Run(tc.name+", "+order, func(t *testing.T) {
				dir := dangv2.WriteDangFiles(t, map[string]string{
					"main.dang":   directives + tc.base,
					extensionFile: tc.extension,
				})
				env, err := dangv2.RunDangDirForModuleTypes(ctx, dir)
				require.NoError(t, err)
				mod, err := dangv2.InitDangModule(ctx, srv, env, engine.Version)
				require.NoError(t, err)

				require.Len(t, mod.Self().ObjectDefs, 1)
				got := map[string]registered{}
				for _, fn := range mod.Self().ObjectDefs[0].Self().AsObject.Value.Self().Functions {
					require.Len(t, fn.Self().Args, 1)
					got[fn.Self().Name] = registered{
						ttl:  int(fn.Self().CacheTTLSeconds.Value),
						path: fn.Self().Args[0].Self().DefaultPath,
					}
				}
				require.Equal(t, tc.want, got)
			})
		}
	}
}
