package core

import (
	"context"

	"dagger.io/dagger/core"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

// Git commands on a Directory run in a view of the Directory: the program that
// its repository's configuration names has nothing to start it with, and
// the commands still do the work they are for.
func (GitSuite) TestGitCommandsOnADirectoryStayInIt(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	// repo is a repository with one commit, whose configuration names a
	// program once it is made. Each program creates a marker file by a relative
	// path, which Git's commands run with the worktree as their working
	// directory. The marker is excluded from the repository, so a marker in
	// the Directory the engine cleans shows as a path that Uncommitted removes.
	repo := func(configure ...string) *core.Directory {
		ctr := core.NewQuery(c).Container().
			From(alpineImage).
			WithExec([]string{"apk", "add", "git"}).
			With(gitUserConfig).
			WithWorkdir("/src").
			WithExec([]string{"git", "init"}).
			WithExec([]string{"sh", "-c", `echo "Initial content" > mod.txt && echo "*.txt filter=mark" > .gitattributes && git add mod.txt .gitattributes && git commit -m "Initial commit"`}).
			WithExec([]string{"sh", "-c", `printf 'ran\n' >> .git/info/exclude`})
		for i := 0; i+1 < len(configure); i += 2 {
			ctr = ctr.WithExec([]string{"git", "config", configure[i], configure[i+1]})
		}
		return ctr.Directory(".")
	}

	uncommitted := func(ctx context.Context, t *testctx.T, dir *core.Directory) (added, modified, removed []string) {
		changes := dir.AsGit().Uncommitted()
		var err error
		added, err = changes.AddedPaths(ctx)
		require.NoError(t, err)
		modified, err = changes.ModifiedPaths(ctx)
		require.NoError(t, err)
		removed, err = changes.RemovedPaths(ctx)
		require.NoError(t, err)
		return added, modified, removed
	}

	t.Run("uncommitted changes of a repository", func(ctx context.Context, t *testctx.T) {
		dir := repo().
			WithNewFile("mod.txt", "Changed content\n").
			WithNewFile("new.txt", "New content\n")
		added, modified, removed := uncommitted(ctx, t, dir)
		require.Equal(t, []string{"new.txt"}, added)
		require.Equal(t, []string{"mod.txt"}, modified)
		require.Empty(t, removed)
	})

	t.Run("files of another owner", func(ctx context.Context, t *testctx.T) {
		// Root has no permission bit for these files: the owner is another
		// user, and the mode leaves nothing to others.
		dir := core.NewQuery(c).Container().
			From(alpineImage).
			WithMountedDirectory("/work", repo().
				WithNewFile("mod.txt", "Changed content\n").
				WithNewFile("new.txt", "New content\n")).
			WithExec([]string{"sh", "-c", "cd /work && chown 123:456 mod.txt new.txt && chmod 0600 mod.txt && chmod 0000 new.txt"}).
			Directory("/work")
		added, modified, removed := uncommitted(ctx, t, dir)
		require.Equal(t, []string{"new.txt"}, added)
		require.Equal(t, []string{"mod.txt"}, modified)
		require.Empty(t, removed)
	})

	for _, tc := range []struct {
		name      string
		configure []string
	}{
		{
			// Git runs core.fsmonitor for every command that reads the index.
			name:      "core.fsmonitor",
			configure: []string{"core.fsmonitor", `echo ran >> ran; printf '0\0'; :`},
		},
		{
			// Git runs a clean filter on a file that .gitattributes selects it for.
			name:      "filter clean",
			configure: []string{"filter.mark.clean", `echo ran >> ran; cat`},
		},
		{
			// A smudge filter runs when Git writes a file of the worktree.
			name:      "filter smudge",
			configure: []string{"filter.mark.smudge", `echo ran >> ran; cat`},
		},
	} {
		t.Run(tc.name+" names a program", func(ctx context.Context, t *testctx.T) {
			added, modified, removed := uncommitted(ctx, t, repo(tc.configure...).WithNewFile("mod.txt", "Changed content\n"))
			require.Empty(t, removed, "a program that the repository names ran")
			require.Empty(t, added)
			require.Equal(t, []string{"mod.txt"}, modified)
		})
	}
}
