package core

import (
	"context"
	"fmt"
	"strings"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

// gitTagsRepoScript makes two commits on main and one on side. The first has two
// annotated tags, a tag of one of them and a lightweight one.
const gitTagsRepoScript = `
	echo one > file && git add file && git commit -m one &&
	git tag -a -m v1 v1 && git tag -a -m again v1-again && git tag -a -m nested nested v1 && git tag light &&
	git checkout -b side && echo side > side && git add side && git commit -m side && git tag -a -m side on-side &&
	git checkout main &&
	echo two > file && git commit -am two && git tag -a -m v2 v2
`

// gitTagsRepo is the repository that serveGitDaemon serves for the same setup.
func gitTagsRepo(c *dagger.Client, setup string) *core.Container {
	return core.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		With(gitUserConfig).
		WithEnvVariable("GIT_AUTHOR_DATE", "2020-01-01T00:00:00Z").
		WithEnvVariable("GIT_COMMITTER_DATE", "2020-01-01T00:00:00Z").
		WithWorkdir("/src").
		WithExec([]string{"sh", "-c", "git init && " + setup})
}

// gitDirTags lists the tags of a .git directory, which must have every object
// that they lead to, by name with what each points at.
func gitDirTags(ctx context.Context, t *testctx.T, c *dagger.Client, gitDir *core.Directory) map[string]string {
	t.Helper()
	ctr := core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		WithMountedDirectory("/repo.git", gitDir).
		WithWorkdir("/repo.git").
		WithEnvVariable("GIT_DIR", "/repo.git")
	out, err := ctr.
		WithExec([]string{"git", "fsck", "--connectivity-only", "--no-dangling"}).
		WithExec([]string{"git", "for-each-ref", "--format=%(refname:lstrip=2) %(objectname)", "refs/tags"}).
		Stdout(ctx)
	require.NoError(t, err)
	tags := map[string]string{}
	for line := range strings.Lines(out) {
		name, object, ok := strings.Cut(strings.TrimSpace(line), " ")
		require.True(t, ok, line)
		tags[name] = object
	}
	return tags
}

// A tree with .git has the tags that point into the history it has, as the
// repository has them: a remote's when it asks for tags, and a local
// repository's always. A remote's tree of a tag that doesn't ask has that tag
// alone, and one of a branch or a commit none.
func (GitSuite) TestGitTreeTags(ctx context.Context, t *testctx.T) {
	const hostname = "git-tree-tags"
	c := connect(ctx, t)
	serveGitDaemon(ctx, t, c, hostname, gitTagsRepoScript)
	remote := core.NewQuery(c).Git("git://" + hostname + "/repo.git")
	source := gitTagsRepo(c, gitTagsRepoScript)
	local := source.Directory(".").AsGit()

	listed := gitDirTags(ctx, t, c, source.Directory(".git"))
	require.Len(t, listed, 6)
	revParse := func(name string) string {
		out, err := source.WithExec([]string{"git", "rev-parse", name}).Stdout(ctx)
		require.NoError(t, err)
		return strings.TrimSpace(out)
	}
	one, two := revParse("v1^{commit}"), revParse("main")
	require.NotEqual(t, one, listed["v1"], "an annotated tag points at its tag object")
	tagged := func(names ...string) map[string]string {
		tags := map[string]string{}
		for _, name := range names {
			tags[name] = listed[name]
		}
		return tags
	}
	atOne := tagged("light", "nested", "v1", "v1-again")
	all := tagged("light", "nested", "v1", "v1-again", "v2")
	none := map[string]string{}
	// The one tag that a tree is of points at the commit, whatever it is.
	alone := func(name string) map[string]string { return map[string]string{name: one} }

	for _, tc := range []struct {
		name string
		of   func(*core.GitRepository) (typ string, id func(context.Context) (core.ID, error))
		args string
		// remote and local are what the trees of the two repositories have.
		remote, local map[string]string
	}{
		{"tag", gitTagsRef((*core.GitRepository).Tag, "v1"), "depth: 1", alone("v1"), atOne},
		{"other tag of the commit", gitTagsRef((*core.GitRepository).Tag, "v1-again"), "depth: 1", alone("v1-again"), atOne},
		{"tag with full history", gitTagsRef((*core.GitRepository).Tag, "v1"), "depth: 0", alone("v1"), atOne},
		{"other tag with full history", gitTagsRef((*core.GitRepository).Tag, "v1-again"), "depth: 0", alone("v1-again"), atOne},
		{"tag with tags", gitTagsRef((*core.GitRepository).Tag, "v1"), "depth: 1, includeTags: true", atOne, atOne},
		{"tag with tags and full history", gitTagsRef((*core.GitRepository).Tag, "v1"), "depth: 0, includeTags: true", atOne, atOne},
		{"branch", gitTagsRef((*core.GitRepository).Branch, "main"), "depth: 1", none, tagged("v2")},
		{"branch with full history", gitTagsRef((*core.GitRepository).Branch, "main"), "depth: 0", none, all},
		{"branch with tags", gitTagsRef((*core.GitRepository).Branch, "main"), "depth: 1, includeTags: true", tagged("v2"), tagged("v2")},
		{"branch with tags and two commits", gitTagsRef((*core.GitRepository).Branch, "main"), "depth: 2, includeTags: true", all, all},
		{"branch with tags and full history", gitTagsRef((*core.GitRepository).Branch, "main"), "depth: 0, includeTags: true", all, all},
		{"commit", gitTagsCommit(two), "depth: 1", none, tagged("v2")},
		{"commit with full history", gitTagsCommit(two), "depth: 0", none, all},
		{"commit with tags", gitTagsCommit(one), "depth: 1, includeTags: true", atOne, atOne},
		{"commit with tags and full history", gitTagsCommit(two), "depth: 0, includeTags: true", all, all},
		// A ref that a lock file pins stays at its commit when its name goes
		// elsewhere. The tags of the repository are still the ones it lists.
		{"deleted tag", gitTagsPinned(c, "gone", one), "depth: 1", alone("gone"), atOne},
		{"deleted tag with tags", gitTagsPinned(c, "gone", one), "depth: 1, includeTags: true", atOne, atOne},
		{"moved tag with tags and full history", gitTagsPinned(c, "v2", one), "depth: 0, includeTags: true", atOne, atOne},
		{"tag replaced by one that takes its place, with tags", gitTagsPinned(c, "v1/old", one), "depth: 0, includeTags: true", atOne, atOne},
	} {
		for _, kind := range []struct {
			name string
			repo *core.GitRepository
			want map[string]string
		}{{"remote", remote, tc.remote}, {"local", local, tc.local}} {
			t.Run(tc.name+"/"+kind.name, func(ctx context.Context, t *testctx.T) {
				typ, id := tc.of(kind.repo)
				tree := gitTagsTree(ctx, t, c, typ, id, tc.args)
				require.Equal(t, kind.want, gitDirTags(ctx, t, c, tree.Directory(".git")))
			})
		}
	}

	t.Run("describe", func(ctx context.Context, t *testctx.T) {
		for _, name := range []string{"v1", "v1-again"} {
			out, err := core.NewQuery(c).Container().From(alpineImage).
				WithExec([]string{"apk", "add", "git"}).
				WithMountedDirectory("/src", remote.Tag(name).Tree()).WithWorkdir("/src").
				WithExec([]string{"git", "describe", "--tags", "--exact-match"}).Stdout(ctx)
			require.NoError(t, err)
			require.Equal(t, name, strings.TrimSpace(out), "a tree of a tag knows which it is of")
		}
	})

	t.Run("workspace of a tag", func(ctx context.Context, t *testctx.T) {
		ws := remote.Tag("v1").AsWorkspace()
		require.Equal(t, atOne, gitDirTags(ctx, t, c, ws.Git().Directory()))
		after, err := ws.Git().Head().AsRepository().Uncommitted().After().Entries(ctx)
		require.NoError(t, err)
		require.NotContains(t, after, "side")
	})
}

func gitTagsRef[Opts any](
	field func(*core.GitRepository, string, ...Opts) *core.GitRef,
	name string,
) func(*core.GitRepository) (string, func(context.Context) (core.ID, error)) {
	return func(repo *core.GitRepository) (string, func(context.Context) (core.ID, error)) {
		return "GitRef", field(repo, name).ID
	}
}

func gitTagsCommit(sha string) func(*core.GitRepository) (string, func(context.Context) (core.ID, error)) {
	return func(repo *core.GitRepository) (string, func(context.Context) (core.ID, error)) {
		return "GitCommit", repo.Commit(sha).ID
	}
}

// gitTagsPinned is a tag as a lock file pins it: at sha, whatever has its name.
func gitTagsPinned(c *dagger.Client, name, sha string) func(*core.GitRepository) (string, func(context.Context) (core.ID, error)) {
	return func(repo *core.GitRepository) (string, func(context.Context) (core.ID, error)) {
		return "GitRef", func(ctx context.Context) (core.ID, error) {
			of, err := repo.ID(ctx)
			if err != nil {
				return "", err
			}
			var res struct {
				Node struct {
					Ref struct{ ID core.ID } `json:"__resolvedRef"`
				}
			}
			err = c.Do(ctx, &dagger.Request{
				Query:     `query($id: ID!, $name: String!, $sha: String!) { node(id: $id) { ... on GitRepository { __resolvedRef(name: $name, commit: $sha) { id } } } }`,
				Variables: map[string]any{"id": of, "name": "refs/tags/" + name, "sha": sha},
			}, &dagger.Response{Data: &res})
			return res.Node.Ref.ID, err
		}
	}
}

// gitTagsTree selects tree with args of a GitRef or GitCommit. The Go SDK leaves
// out a depth of zero, which asks for the full history.
func gitTagsTree(ctx context.Context, t *testctx.T, c *dagger.Client, typ string, id func(context.Context) (core.ID, error), args string) *core.Directory {
	t.Helper()
	of, err := id(ctx)
	require.NoError(t, err)
	var res struct {
		Node struct {
			Tree struct{ ID core.ID }
		}
	}
	require.NoError(t, c.Do(ctx, &dagger.Request{
		Query:     fmt.Sprintf(`query($id: ID!) { node(id: $id) { ... on %s { tree(%s) { id } } } }`, typ, args),
		Variables: map[string]any{"id": of},
	}, &dagger.Response{Data: &res}))
	return core.Ref[*core.Directory](core.NewQuery(c), res.Node.Tree.ID)
}

// The commit stays while its tags come and go, so each session has the tags that
// the remote has then, on a checkout that the engine already made.
func (GitSuite) TestGitTreeTagsFreshness(ctx context.Context, t *testctx.T) {
	const hostname = "git-tree-tags-freshness"
	const commit = "echo content > file && git add file && git commit -m init"
	var digests []string
	for _, setup := range []string{
		commit + " && git tag v1",
		commit + " && git tag v1 && git tag -a -m first v2",
		commit + " && git tag v1 && git tag -a -m second v2",
		commit + " && git tag -a -m second v2",
		commit,
	} {
		c := connect(ctx, t)
		serveGitDaemon(ctx, t, c, hostname, setup)
		main := core.NewQuery(c).Git("git://" + hostname + "/repo.git").Branch("main")
		want := gitDirTags(ctx, t, c, gitTagsRepo(c, setup).Directory(".git"))
		for _, args := range []string{"depth: 1, includeTags: true", "depth: 0, includeTags: true"} {
			tree := gitTagsTree(ctx, t, c, "GitRef", main.ID, args)
			require.Equal(t, want, gitDirTags(ctx, t, c, tree.Directory(".git")), "%s: %s", setup, args)
		}
		digest, err := main.Tree(core.GitRefTreeOpts{Depth: -1, IncludeTags: true}).Digest(ctx)
		require.NoError(t, err)
		require.NotContains(t, digests, digest, setup)
		digests = append(digests, digest)
		require.NoError(t, c.Close())
	}
}
