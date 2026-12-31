package dangv2

import (
	"maps"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vito/dang/v2/pkg/dang"
)

// The check for sources reads syntax alone, where the program knows its types.
// The two must agree, or the engine runs an entrypoint with the other contract.
func TestDeclaresEntrypointSourcesInExtension(t *testing.T) {
	ctx := dang.ContextWithImportConfigs(t.Context(), dang.ImportConfig{
		Name: "Dagger", Client: failingClient{}, Schema: contractTestSchema(), AutoImport: true,
	})
	const other = "type Other {\n  pub n: Int! = 1\n}\n"
	extend := func(header, member string) string {
		return "extend type " + header + " {\n" + member + "}\n"
	}
	generic := func(params, member string) string {
		return "type Entrypoint[" + params + "] implements ModuleEntrypoint {\n" + goSDKMethods + member + "}\n"
	}
	for _, tc := range []struct {
		name            string
		main, extension string
		declared        bool
	}{
		{"public", entrypointSource(goSDKMethods), extend("Entrypoint", sourcesMember), true},
		{"private", entrypointSource(goSDKMethods), extend("Entrypoint", "  let sources: String! { \"x\" }\n"), false},
		{"of a type that is not the entrypoint", entrypointSource(goSDKMethods) + other, extend("Other", sourcesMember), false},
		{"of another type, beside an extension of the entrypoint", entrypointSource(goSDKMethods) + other,
			extend("Other", sourcesMember) + extend("Entrypoint", "  let label: String! { \"x\" }\n"), false},
		{"comment and string mentions", entrypointSource(goSDKMethods),
			"# extend type Entrypoint { pub sources: String! }\n" + extend("Entrypoint", "  # pub sources\n  let label: String! { \"sources\" }\n"), false},
		{"named in the type's file too", "# sources are in the other file\n" + entrypointSource(goSDKMethods), extend("Entrypoint", sourcesMember), true},
		{"inline, beside an extension", entrypointSource(sourcesMember, goSDKMethods), extend("Entrypoint", "  let label: String! { \"x\" }\n"), true},
		{"beside the type", entrypointSource(goSDKMethods) + extend("Entrypoint", sourcesMember), "", true},

		// An extension that asks more of a generic type's parameters than the
		// type does adds nothing to the type itself.
		{"of every instance", generic("a", ""), extend("Entrypoint[a]", sourcesMember), true},
		{"of every instance, asking what the type asks", generic("+a: Ordered & Numeric!", "  let of(x: a): Int! { 1 }\n"), extend("Entrypoint[a: Numeric]", sourcesMember), true},
		{"of non-null instances", generic("a", ""), extend("Entrypoint[a!]", sourcesMember), false},
		{"of ordered instances", generic("a", ""), extend("Entrypoint[a: Ordered]", sourcesMember), false},
		{"of one instance", generic("a", ""), extend("Entrypoint[Int!]", sourcesMember), false},
	} {
		for order, extensionFile := range extensionOrders {
			t.Run(tc.name+", "+order, func(t *testing.T) {
				dir := writeDangFiles(t, map[string]string{"main.dang": tc.main, extensionFile: tc.extension})
				declared, err := DeclaresEntrypointSources(ctx, dir, "")
				require.NoError(t, err)

				env, err := runEntrypointDir(ctx, dir, "", tc.declared)
				require.NoError(t, err)
				name, err := findModuleEntrypoint(env)
				require.NoError(t, err)
				has, err := entrypointDeclares(ctx, env, name, EntrypointSourcesMember)
				require.NoError(t, err)
				require.Equal(t, tc.declared, has, "what the program declares")
				require.Equal(t, has, declared, "what the check finds")
			})
		}
	}
}

// A file the check can't parse declares nothing, whichever one it is: the
// error is the run's to report.
func TestDeclaresEntrypointSourcesInExtensionSyntaxErrors(t *testing.T) {
	const broken = "let broken = \"unterminated\n"
	extension := "extend type Entrypoint {\n" + sourcesMember + "}\n"
	for name, files := range map[string]map[string]string{
		"type's file":      {"main.dang": entrypointSource(goSDKMethods) + broken, "more.dang": extension},
		"extension's file": {"main.dang": entrypointSource(goSDKMethods), "more.dang": extension + broken},
	} {
		t.Run(name, func(t *testing.T) {
			declared, err := DeclaresEntrypointSources(t.Context(), writeDangFiles(t, files), "")
			require.NoError(t, err)
			require.False(t, declared)
		})
	}
}

// Looking for the type an extension adds sources to parses no file that can't
// settle it, and an entrypoint without extensions costs what it did.
func TestDeclaresEntrypointSourcesParsesWhatItNeeds(t *testing.T) {
	const unrelated = "let unrelated = 1\n"
	for _, tc := range []struct {
		name   string
		files  map[string]string
		parses int
	}{
		{"no mention", map[string]string{"main.dang": entrypointSource(goSDKMethods), "other.dang": unrelated}, 0},
		{"inline", map[string]string{"main.dang": entrypointSource(sourcesMember, goSDKMethods), "other.dang": unrelated}, 1},
		{"extension", map[string]string{
			"main.dang": entrypointSource(goSDKMethods), "more.dang": "extend type Entrypoint {\n" + sourcesMember + "}\n", "other.dang": unrelated,
		}, 2},
		{"mention only", map[string]string{"main.dang": entrypointSource(goSDKMethods), "more.dang": "# sources\n"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parses := countDangParses(t)
			files := maps.Clone(tc.files)
			files["other.dang"] = "# " + t.Name() + "\n" + files["other.dang"]
			_, err := DeclaresEntrypointSources(t.Context(), writeDangFiles(t, files), "")
			require.NoError(t, err)
			require.Equal(t, tc.parses, *parses)
		})
	}
}
