package dangv2

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vito/dang/v2/pkg/dang"
	"golang.org/x/sync/errgroup"

	"github.com/dagger/dagger/core"
)

// extensionOrders are names for a file extending a type of main.dang. Dang reads
// a module's files in the order of their names.
var extensionOrders = map[string]string{"extension first": "a.dang", "type first": "z.dang"}

// A member an extension adds is called as any other, on a receiver rebuilt from
// its fields, and keeps the imports of its own file.
func TestCallExtensionMember(t *testing.T) {
	lib := writeDangFiles(t, map[string]string{"lib.dang": "pub greet(name: String!): String! { \"Hi, \" + name }\n"})
	ctx := dang.ContextWithImportConfigs(t.Context(), dang.ImportConfig{Name: "Lib", DangModuleDir: lib})
	for order, extensionFile := range extensionOrders {
		t.Run(order, func(t *testing.T) {
			env, err := dang.RunDir(ctx, writeDangFiles(t, map[string]string{
				"main.dang": `type Mod {
  let name: String!
  hello: String! { greeting + "!" }
}
`,
				extensionFile: `import Lib

extend type Mod {
  greeting: String! { Lib.greet(name) + mark }
  repeat(times: Int!, sep: String! = ","): String! { [hello].map { h => h + sep + toString(times) }.join("") }
  let mark: String! { "." }
}
`,
			}), false)
			require.NoError(t, err)
			for _, tc := range []struct {
				method string
				args   []*core.FunctionCallArgValue
				want   string
			}{
				{"hello", nil, "Hi, Ann.!"},
				{"greeting", nil, "Hi, Ann."},
				{"repeat", []*core.FunctionCallArgValue{{Name: "times", Value: core.JSON("2")}}, "Hi, Ann.!,2"},
			} {
				got, err := callDangFunction(ctx, env, &core.FunctionCall{
					Name: tc.method, ParentName: "Mod", Parent: core.JSON(`{"name": "Ann"}`), InputArgs: tc.args,
				}, dangModule{name: "mod", originalName: "mod"}, nil)
				require.NoError(t, err)
				require.Equal(t, dang.StringValue{Val: tc.want}, got, tc.method)
			}
		})
	}
}

// An extension's methods are declarations: a module that has them still shares
// one evaluation among its calls, unless something else in it runs.
func TestExtensionSharedEvaluation(t *testing.T) {
	ctx := schemaCacheContext(t)
	share := func(t *testing.T, files map[string]string) (dang.ValueScope, *builtObjects, bool) {
		dir := writeDangFiles(t, files)
		build, err := cachedPreparedDangBuild(ctx, "extended-module", dir, func(ctx context.Context) (*dang.PreparedDirectory, error) {
			return dang.PrepareDir(ctx, dir)
		})
		require.NoError(t, err)
		env, built, shared, err := build.share(ctx, dir)
		require.NoError(t, err)
		again, _, _, err := build.share(ctx, dir)
		require.NoError(t, err)
		if shared {
			require.Same(t, env.(*dang.Object), again.(*dang.Object))
		}
		return env, built, shared
	}
	const (
		mod       = "type Mod {\n  let name: String!\n  hello: String! { greeting + \"!\" }\n  rename(to: String!): Mod! { self.name = to; self }\n}\n"
		extension = "extend type Mod {\n  greeting: String! { \"Hi, \" + who(\"\") }\n  let who(suffix: String!): String! { name + suffix }\n}\n"
	)

	for order, extensionFile := range extensionOrders {
		t.Run(order, func(t *testing.T) {
			env, built, shared := share(t, map[string]string{"main.dang": mod, extensionFile: extension})
			require.True(t, shared)
			require.NotNil(t, built)

			// Calls of one evaluation, at once and each with an object of its
			// own, don't see each other's.
			var calls errgroup.Group
			for i := range 32 {
				calls.Go(func() error {
					name := fmt.Sprintf("caller %d", i)
					for method, want := range map[string]string{"greeting": "Hi, " + name, "hello": "Hi, " + name + "!"} {
						got, err := callDangFunction(ctx, env, &core.FunctionCall{
							Name: method, ParentName: "Mod", Parent: core.JSON(`{"name": "` + name + `"}`),
						}, dangModule{name: "mod", originalName: "mod"}, nil)
						if err != nil {
							return err
						}
						if got != dang.Value(dang.StringValue{Val: want}) {
							return fmt.Errorf("%s: got %s, want %q", method, got, want)
						}
					}
					return nil
				})
			}
			require.NoError(t, calls.Wait())
		})
	}

	for name, more := range map[string]string{
		"value":                 "let started: String! = \"now\"\n",
		"statement":             "assert { 1 == 1 }\n",
		"statement in the type": "type Other {\n  assert { 1 == 1 }\n}\n",
	} {
		t.Run(name, func(t *testing.T) {
			for _, file := range []string{"main.dang", "more.dang"} {
				files := map[string]string{"main.dang": mod, "more.dang": extension}
				files[file] += more
				_, built, shared := share(t, files)
				require.False(t, shared, file)
				require.Nil(t, built, file)
			}
		})
	}
}

// Dang refuses an extension that declares anything but methods. The check
// doesn't count on that.
func TestExtensionDeclarationsOnly(t *testing.T) {
	for _, tc := range []struct {
		name, member string
		want         bool
	}{
		{"computed field", "n: Int! { 1 }", true},
		{"method", "n(x: Int!): Int! { x }", true},
		{"private method", "let n(x: Int!): Int! { x }", true},
		{"nothing", "", true},
		{"value", "n: Int! = 1", false},
		{"required field", "n: Int!", false},
		{"block field", "&n(x: Int!): Int! = { x => x }", false},
		{"statement", "assert { 1 == 1 }", false},
		{"statement beside a method", "n: Int! { 1 }\n  assert { 1 == 1 }", false},
		{"constructor", "new() { self }", false},
		{"statics", "self {\n    n: Int! = 1\n  }", false},
		{"type", "type Inner {}", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeDangFiles(t, map[string]string{
				"main.dang": "type Mod {}\n",
				"more.dang": "extend type Mod {\n  " + tc.member + "\n}\n",
			})
			_, err := parseDangSource(t.Context(), filepath.Join(dir, "more.dang"))
			require.NoError(t, err)
			require.Equal(t, tc.want, dangDeclarationsOnly(t.Context(), dir))
		})
	}
}
