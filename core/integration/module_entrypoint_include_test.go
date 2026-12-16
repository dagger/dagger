package core

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"dagger.io/dagger/core"

	"dagger.io/dagger"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

// ignoredIncludeSourcesMember returns the shared files except skip.txt, and
// the module's own directory. Nothing outside the shared directory is
// returned, so other/unlisted.txt is part of the module only when a manifest's
// include loads it.
const ignoredIncludeSourcesMember = `  pub sources(workspace: Workspace!): Directory! {
    directory
      .withDirectory("shared", workspace.directory("/shared", include: ["*.txt"], exclude: ["skip.txt"], gitignore: true))
      .withDirectory(workspace.cwd, workspace.directory(".", gitignore: true))
  }`

// ignoredIncludeFixture is a module whose manifest declares include, which
// names a file that the entrypoint's sources member does not return, so the
// module's context shows whether the engine loaded the include list or ran
// sources.
func ignoredIncludeFixture(c *dagger.Client, include string) *core.Directory {
	return core.NewQuery(c).Directory().
		WithNewFile("shared/value.txt", "from the shared sibling\n").
		WithNewFile("shared/skip.txt", "excluded\n").
		WithNewFile("other/unlisted.txt", "unlisted\n").
		WithNewFile("m/dagger-module.toml", "name = \"m\"\ninclude = "+include+"\n\n[entrypoint]\nkind = \"dang\"\nsource = \"./entrypoint\"\n").
		WithNewFile("m/data/local.txt", "module data\n").
		WithNewFile("m/entrypoint/main.dang", fmt.Sprintf(sourcesProbeEntrypoint, ignoredIncludeSourcesMember))
}

// TestModuleEntrypointIncludeIgnored covers a version 2 manifest that still
// has an include list, which an earlier engine read in place of the
// entrypoint's sources member. The engine accepts the key and ignores it: it
// runs sources, and the module builds from what sources returns.
func (ModuleSuite) TestModuleEntrypointIncludeIgnored(ctx context.Context, t *testctx.T) {
	const include = `["../other/*.txt"]`

	call := func(ctx context.Context, t *testctx.T, ctr *core.Container, ref, fn string) string {
		t.Helper()
		out, err := ctr.With(daggerCallAt(ref, fn)).Stdout(ctx)
		require.NoError(t, err)
		return strings.TrimSpace(out)
	}
	// The context holds what sources returned and the module's own files, and
	// not what the include list names.
	requireSourcesRan := func(t *testctx.T, files []string) {
		t.Helper()
		require.Contains(t, files, "m/dagger-module.toml")
		require.Contains(t, files, "m/entrypoint/main.dang")
		require.Contains(t, files, "m/data/local.txt")
		require.Contains(t, files, "shared/value.txt")
		require.NotContains(t, files, "shared/skip.txt")
		require.NotContains(t, files, "other/unlisted.txt", "the include list was loaded")
		requireNoGitMetadata(t, files)
	}

	t.Run("local module runs sources", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		ctr := goGitBase(t, c).WithDirectory(".", ignoredIncludeFixture(c, include))

		files, err := moduleSourceContextFiles(ctx, ctr, "./m")
		require.NoError(t, err)
		requireSourcesRan(t, files)
		requireSourcesRan(t, strings.Fields(call(ctx, t, ctr, "./m", "context-files")))
		require.Equal(t, "from the shared sibling", call(ctx, t, ctr, "./m", "shared"))
	})

	t.Run("git module runs sources", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		gitDaemon, repoURL := gitService(ctx, t, c, ignoredIncludeFixture(c, include))
		gitHost, err := gitDaemon.Hostname(ctx)
		require.NoError(t, err)
		ctr := goGitBase(t, c).
			WithServiceBinding(gitHost, gitDaemon).
			WithNewFile("shared/value.txt", "the caller's copy\n")

		files, err := moduleSourceContextFiles(ctx, ctr, repoURL+"#main:m")
		require.NoError(t, err)
		requireSourcesRan(t, files)
		require.Equal(t, "from the shared sibling", call(ctx, t, ctr, repoURL+"#main:m", "shared"))
	})

	t.Run("directory module runs sources", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		ctr := goGitBase(t, c).WithDirectory(".", ignoredIncludeFixture(c, include))

		out, err := ctr.With(daggerQuery(`{host{directory(path:"."){asModuleSource(sourceRootPath:"m"){contextDirectory{glob(pattern:"**")}}}}}`)).Stdout(ctx)
		require.NoError(t, err)
		var res struct {
			Host struct {
				Directory struct {
					AsModuleSource struct {
						ContextDirectory struct {
							Glob []string
						}
					}
				}
			}
		}
		require.NoError(t, json.Unmarshal([]byte(out), &res))
		requireSourcesRan(t, res.Host.Directory.AsModuleSource.ContextDirectory.Glob)
	})

	// An empty list is ignored like any other: sources still runs.
	t.Run("an empty include runs sources", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		ctr := goGitBase(t, c).WithDirectory(".", ignoredIncludeFixture(c, "[]"))

		requireSourcesRan(t, strings.Fields(call(ctx, t, ctr, "./m", "context-files")))
		require.Equal(t, "from the shared sibling", call(ctx, t, ctr, "./m", "shared"))
	})

	// A cached result answers again only while the files sources returns are
	// the same: changing one makes the call run again, and changing a file
	// that the include list names, which sources doesn't return, doesn't.
	t.Run("results follow the files sources returns", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		ctr := goGitBase(t, c).WithDirectory(".", ignoredIncludeFixture(c, include))

		first := call(ctx, t, ctr, "./m", "nonce")
		require.True(t, strings.HasPrefix(first, "from the shared sibling@"), first)
		require.Equal(t, first, call(ctx, t, ctr, "./m", "nonce"))

		named := ctr.WithNewFile("other/unlisted.txt", "changed\n")
		require.Equal(t, first, call(ctx, t, named, "./m", "nonce"), "a file only the include list names changed the result")

		changed := ctr.WithNewFile("shared/value.txt", "changed\n")
		after := call(ctx, t, changed, "./m", "nonce")
		require.True(t, strings.HasPrefix(after, "changed@"), after)

		// A file that sources excludes is not part of the module.
		skipped := ctr.WithNewFile("shared/skip.txt", "changed too\n")
		require.Equal(t, first, call(ctx, t, skipped, "./m", "nonce"))
	})
}
