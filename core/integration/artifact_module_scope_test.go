package core

import (
	"context"
	"slices"
	"strings"

	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

func (ArtifactsSuite) TestCommandModuleLoadScope(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := workspaceFixture(t, c, "generators-broken")
	listing := base.WithNewFile("/work/.dagger/modules/good/dagger-module.toml", `name = "good"
engineVersion = "v1.0.0-beta.20"
[runtime]
source = "dang"
`).WithNewFile("/work/.dagger/modules/good/main.dang", `type Good {
  pub verify: Void @check { null }
  pub generate(source: Directory! @defaultPath(path: ".")): Changeset! @generate { source.changes(source) }
  pub web: Service! { container.from("nginx:alpine").asService }
  pub base: Container! { container.from("alpine") }
  pub assistant(base: LLM!): LLM! @agent { base }
}`)
	for _, command := range [][]string{{"check"}, {"start"}, {"shell"}, {"agent"}, {"generate", "--require-load"}} {
		t.Run(strings.Join(command, " "), func(ctx context.Context, t *testctx.T) {
			for _, selector := range []string{"--good", "--module=good", "dag://?module=good", "Good", "Good.*"} {
				args := append(slices.Clone(command), "-l", "-f=link", selector)
				out, err := listing.With(daggerExec(args...)).Stdout(ctx)
				require.NoError(t, err, strings.Join(args, " "))
				paths := listedItemPaths(ctx, t, listing.Directory("/work").AsWorkspace(), out)
				require.NotEmpty(t, paths)
				for _, path := range paths {
					require.True(t, strings.HasPrefix(path, "good/"), path)
				}
			}
			if command[0] == "check" {
				out, err := listing.With(daggerExec("check", "-l", "--generated=false")).Stdout(ctx)
				require.NoError(t, err)
				require.Regexp(t, `(?m)^Good\.verify +1\b`, out)
				require.Regexp(t, `(?m)^bad +load:`, out)
			} else {
				args := append(slices.Clone(command), "-l", "--module=bad")
				out, err := listing.With(daggerExecFail(args...)).CombinedOutput(ctx)
				require.NoError(t, err, out)
				require.Contains(t, out, "workspace modules could not be loaded")
				require.Contains(t, out, "bad")
			}
		})
	}
	t.Run("complete only matching checks", func(ctx context.Context, t *testctx.T) {
		out, err := listing.With(daggerExec("__complete", "check", "--generated=false", "Good.")).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "Good.verify\n:4\n", out)
	})
	t.Run("check execution preserves selected load failures", func(ctx context.Context, t *testctx.T) {
		out, err := base.With(daggerExec("check", "--good", "--generated=false")).CombinedOutput(ctx)
		require.NoError(t, err, out)
		out, err = base.With(daggerExecFail("check", "--module=bad", "--generated=false", "--progress=report")).CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "bad/load")
	})
	t.Run("a type filter does not hide a selected load failure", func(ctx context.Context, t *testctx.T) {
		out, err := base.With(daggerExecFail("start", "-l", "dag+service://?module=bad")).CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "workspace modules could not be loaded")
	})
	for _, selector := range [][]string{
		{"dag://?module=good"},
		{"--module=good"},

		{"--good"},
		{"--good", "--check=verify"},
		{"--module=good", "--check=verify"},
		{"--good", "-l", "-f=link"},
		{"--good", "--check=verify", "-l", "--all", "-f=link"},
	} {
		t.Run(strings.Join(selector, " ")+" excludes unrelated module failures", func(ctx context.Context, t *testctx.T) {
			args := append([]string{"check"}, selector...)
			args = append(args, "--generated=false", "--progress=report", "-vv")
			out, err := base.With(daggerExec(args...)).CombinedOutput(ctx)
			require.NoError(t, err, out)
			require.Contains(t, out, "Good.verify")
			require.NotContains(t, out, "intentionally invalid")
			require.NotContains(t, out, "modules/bad")
		})
	}
}
