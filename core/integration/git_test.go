package core

// These tests cover the GitRepository API for public or otherwise
// auth-independent repositories. They verify cloning, refs, commits, trees, and
// fetched file contents.
//
// See also:
// - gitcredential_test.go: credential forwarding for Git sources.
// - ref_test.go: module reference resolution for Git-shaped paths.

import (
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"dagger.io/dagger/core"
	"dagger.io/dagger/core/githttpauth"
	"dagger.io/dagger/engineconn/streams"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/dagger/dagger/core/schema"
	"github.com/dagger/dagger/dagql/dagui"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	"dagger.io/dagger"
	gitsession "github.com/dagger/dagger/engine/session/git"
	"github.com/dagger/dagger/internal/testutil"
	"github.com/dagger/dagger/util/gitutil"
	"github.com/dagger/testctx"
)

type GitSuite struct{}

func TestGit(t *testing.T) {
	testctx.New(t, Middleware()...).RunTests(GitSuite{})
}

// verify directory is a git checkout with specified clean/dirty status
func requireDirIsGitCheckout(ctx context.Context, t *testctx.T, checkout *core.Directory, clean bool, c *dagger.Client) {
	out, err := core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		WithWorkdir("/src").
		WithMountedDirectory(".", checkout).
		WithExec([]string{"git", "status", "--porcelain"}).
		Stdout(ctx)
	require.NoError(t, err)
	if clean {
		require.Empty(t, out)
	} else {
		require.NotEmpty(t, out)
	}
}

// verify string is a valid commit SHA
func requireIsCommitSHA(ctx context.Context, t *testctx.T, actual string) {
	actual = strings.TrimSpace(actual)
	require.True(t, gitutil.IsCommitSHA(actual), actual+"should be a valid git commit SHA")
}

// verify git ref has expected commit hash
func requireGitRefCommitEqual(ctx context.Context, t *testctx.T, expectedCommit string, ref *core.GitRef) {
	commit, err := ref.CommitSHA(ctx)
	require.NoError(t, err)
	if expectedCommit != "" {
		require.Equal(t, expectedCommit, commit)
	}
}

// verify all git refs have the same commit hash
func requireGitRefCommitsEqual(ctx context.Context, t *testctx.T, refs ...*core.GitRef) {
	var first string
	for i, ref := range refs {
		if i == 0 {
			commit, err := ref.CommitSHA(ctx)
			require.NoError(t, err)
			first = commit
			continue
		}
		requireGitRefCommitEqual(ctx, t, first, ref)
	}
}

// verify git ref has expected name
func requireGitRefNameEqual(ctx context.Context, t *testctx.T, expected string, ref *core.GitRef) {
	name, err := ref.Name(ctx)
	require.NoError(t, err)
	require.Equal(t, expected, name)
}

// verify git ref name matches pattern
func requireGitRefNameRegexp(ctx context.Context, t *testctx.T, pattern string, ref *core.GitRef) {
	name, err := ref.Name(ctx)
	require.NoError(t, err)
	require.Regexp(t, pattern, name)
}

// verify file contains expected string
func requireFileContains(ctx context.Context, t *testctx.T, expected string, file *core.File) {
	contents, err := file.Contents(ctx)
	require.NoError(t, err)
	require.Contains(t, contents, expected)
}

// verify file contents pass validation function
func requireFileIsValid(ctx context.Context, t *testctx.T, validate func(context.Context, *testctx.T, string), file *core.File) {
	contents, err := file.Contents(ctx)
	require.NoError(t, err)
	validate(ctx, t, contents)
}

// verify git ref is a tag with expected name pattern and commit
func requireGitRefIsTag(ctx context.Context, t *testctx.T, c *dagger.Client, namePattern, expectedCommit string, ref *core.GitRef) {
	requireGitRefCommitEqual(ctx, t, expectedCommit, ref)
	requireGitRefNameRegexp(ctx, t, namePattern, ref)
	tree := ref.Tree()
	requireDirIsGitCheckout(ctx, t, tree, true, c)
	head := tree.File(".git/HEAD")
	switch expectedCommit {
	case "":
		requireFileIsValid(ctx, t, requireIsCommitSHA, head)
	default:
		requireFileContains(ctx, t, expectedCommit, head)
	}
}

// verify git ref is a commit with expected hash
func requireGitRefIsCommit(ctx context.Context, t *testctx.T, expectedCommit string, ref *core.GitRef, c *dagger.Client) {
	requireGitRefCommitEqual(ctx, t, expectedCommit, ref)
	requireGitRefNameEqual(ctx, t, expectedCommit, ref)
	tree := ref.Tree()
	requireDirIsGitCheckout(ctx, t, tree, true, c)
	head := tree.File(".git/HEAD")
	switch expectedCommit {
	case "":
		requireFileIsValid(ctx, t, requireIsCommitSHA, head)
	default:
		requireFileContains(ctx, t, expectedCommit, head)
	}
}

// verify git ref is a branch with expected name and commit
func requireGitRefIsBranch(ctx context.Context, t *testctx.T, expectedName, expectedCommit string, ref *core.GitRef, c *dagger.Client) {
	requireGitRefCommitEqual(ctx, t, expectedCommit, ref)
	requireGitRefNameEqual(ctx, t, expectedName, ref)
	tree := ref.Tree()
	requireDirIsGitCheckout(ctx, t, tree, true, c)
	requireFileContains(ctx, t, "ref: "+expectedName, tree.File(".git/HEAD"))
}

// verify directory is a sample checkout with clean status and contains "Dagger" in README.md
func requireSampleGitRootDir(ctx context.Context, t *testctx.T, c *dagger.Client, dir *core.Directory) {
	requireDirIsGitCheckout(ctx, t, dir, true, c)
	requireFileContains(ctx, t, "Dagger", dir.File("README.md"))
}

func requireSampleGitSubDir(ctx context.Context, t *testctx.T, _ *dagger.Client, dir *core.Directory) {
	requireFileContains(ctx, t, "package main", dir.File("main.go"))
}

func requireSampleGitFile(ctx context.Context, t *testctx.T, _ *dagger.Client, file *core.File) {
	requireFileContains(ctx, t, "package main", file)
}

// verify ref is the sample main branch with expected commit
func requireSampleGitBranch(ctx context.Context, t *testctx.T, c *dagger.Client, ref *core.GitRef) {
	requireSampleGitRootDir(ctx, t, c, ref.Tree())
	requireGitRefIsBranch(ctx, t, `refs/heads/main`, "", ref, c)
}

// verify ref is the sample v0.9.5 tag
func requireSampleGitTag(ctx context.Context, t *testctx.T, c *dagger.Client, ref *core.GitRef) {
	requireSampleGitRootDir(ctx, t, c, ref.Tree())
	requireGitRefIsTag(ctx, t, c, `^refs/tags/v0.9.5$`, "9ea5ea7c848fef2a2c47cce0716d5fcb8d6bedeb", ref)
}

// verify ref is the sample v0.6.1 annotated tag
func requireGitRefIsSampleAnnotatedTag(ctx context.Context, t *testctx.T, c *dagger.Client, ref *core.GitRef) {
	requireSampleGitRootDir(ctx, t, c, ref.Tree())
	requireGitRefIsTag(ctx, t, c, `^refs/tags/v0.6.1$`, "6ed6264f1c4efbf84d310a104b57ef1bc57d57b0", ref)
}

// verify ref is the sample commit
func requireSampleGitCommit(ctx context.Context, t *testctx.T, c *dagger.Client, ref *core.GitRef) {
	requireSampleGitRootDir(ctx, t, c, ref.Tree())
	requireGitRefIsCommit(ctx, t, "c80ac2c13df7d573a069938e01ca13f7a81f0345", ref, c)
}

// verify ref is the sample hidden commit (from pull request)
func requireSampleGitHiddenCommit(ctx context.Context, t *testctx.T, c *dagger.Client, ref *core.GitRef) {
	requireSampleGitRootDir(ctx, t, c, ref.Tree())
	requireGitRefIsCommit(ctx, t, "318970484f692d7a76cfa533c5d47458631c9654", ref, c)
}

func requireStrictCommit(ctx context.Context, t *testctx.T, repo *core.GitRepository, refStr string) {
	ref := repo.Commit(refStr)
	_, err := ref.SHA(ctx)
	require.Error(t, err)
	requireErrOut(t, err, "invalid commit SHA")
}

func requireStrictTag(ctx context.Context, t *testctx.T, repo *core.GitRepository, refStr string) {
	ref := repo.Tag(refStr)
	_, err := ref.CommitSHA(ctx)
	require.Error(t, err)
	requireErrOut(t, err, "repository does not contain")
	requireErrOut(t, err, "refs/tags/")
	requireErrOut(t, err, refStr)
}

func requireStrictBranch(ctx context.Context, t *testctx.T, repo *core.GitRepository, refStr string) {
	ref := repo.Branch(refStr)
	_, err := ref.CommitSHA(ctx)
	require.Error(t, err)
	requireErrOut(t, err, "repository does not contain")
	requireErrOut(t, err, "refs/heads/")
	requireErrOut(t, err, refStr)
}

// verify repository has expected branches, tags, and commits
func requireSampleGitRepo(ctx context.Context, t *testctx.T, c *dagger.Client, repo *core.GitRepository) {
	// 1. TEST BRANCH REFS
	mainBranches := []*core.GitRef{repo.Head(), repo.Branch("main"), repo.Branch("refs/heads/main")}
	for _, branch := range mainBranches {
		requireSampleGitBranch(ctx, t, c, branch)
	}
	requireGitRefCommitsEqual(ctx, t, mainBranches...)

	// 2. TEST COMMIT REFS
	// sample commit
	requireSampleGitCommit(ctx, t, c, repo.Ref("c80ac2c13df7d573a069938e01ca13f7a81f0345"))
	// sample hidden commit
	// $ git ls-remote https://github.com/dagger/dagger.git | grep pull/8735
	// 318970484f692d7a76cfa533c5d47458631c9654	refs/pull/8735/head
	requireSampleGitHiddenCommit(ctx, t, c, repo.Ref("318970484f692d7a76cfa533c5d47458631c9654"))

	// 3. TEST TAG REFS
	// listing tags
	tags, err := repo.Tags(ctx)
	require.NoError(t, err)
	require.Subset(t, tags, []string{
		// tags
		"v0.14.0", "v0.15.0",
		// annotated tags
		"v0.6.1",
	})
	require.NotSubset(t, tags, []string{
		// annotated tags
		"v0.6.1^{}",
	})
	// latest tag
	latestTag := repo.Latest()
	requireSampleGitRootDir(ctx, t, c, latestTag.Tree())
	requireGitRefIsTag(ctx, t, c, `^refs/tags/v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$`, "", latestTag)
	// sample tag
	requireSampleGitTag(ctx, t, c, repo.Tag("v0.9.5"))
	// sample annotated tag
	requireGitRefIsSampleAnnotatedTag(ctx, t, c, repo.Tag("v0.6.1"))

	// attempting to use lax refs should fail (see TestLegacyGitLaxRefs)
	requireStrictCommit(ctx, t, repo, "main")
	requireStrictTag(ctx, t, repo, "main")
	requireStrictTag(ctx, t, repo, "refs/heads/main")
	requireStrictBranch(ctx, t, repo, "v0.9.5")
	requireStrictBranch(ctx, t, repo, "refs/tags/v0.9.5")
}

// A local repository's checkout has the modes a remote clone's has, and not
// those the engine's own umask of 0 would leave.
func (GitSuite) TestLocalCheckoutModes(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	head := core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		WithWorkdir("/repo").
		WithExec([]string{"sh", "-ec", `
			git init -q && mkdir sub && echo one >sub/file && echo two >tool && chmod +x tool
			git add . && git -c user.name=test -c user.email=test@localhost commit -qm one`}).
		Directory("/repo").AsGit().Head()
	for name, tree := range map[string]*core.Directory{
		"with .git":    head.Tree(),
		"without .git": head.Tree(core.GitRefTreeOpts{DiscardGitDir: true}),
	} {
		out, err := core.NewQuery(c).Container().From(alpineImage).
			WithDirectory("/tree", tree).
			WithExec([]string{"stat", "-c", "%a %n", "/tree/sub", "/tree/sub/file", "/tree/tool"}).
			Stdout(ctx)
		require.NoError(t, err, name)
		require.Equal(t, "755 /tree/sub\n644 /tree/sub/file\n755 /tree/tool\n", out, name)
	}
}

func (GitSuite) TestGitCommit(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	repo := core.NewQuery(c).Git("https://github.com/dagger/dagger")
	sha := "c80ac2c13df7d573a069938e01ca13f7a81f0345"

	commit := repo.Commit(sha)
	gotSHA, err := commit.SHA(ctx)
	require.NoError(t, err)
	require.Equal(t, sha, gotSHA)

	shortSHA, err := commit.ShortSHA(ctx)
	require.NoError(t, err)
	require.Equal(t, sha[:len(shortSHA)], shortSHA)

	headline, err := commit.MessageHeadline(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, headline)

	authoredDate, err := commit.AuthoredDate(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, authoredDate)

	parents, err := commit.ParentSHAs(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, parents)

	refCommitSHA, err := repo.Ref(sha).TargetCommit().SHA(ctx)
	require.NoError(t, err)
	require.Equal(t, sha, refCommitSHA)

	requireSampleGitRootDir(ctx, t, c, commit.Tree())
}

func (GitSuite) TestGitCommitChanges(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	fixture := core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		WithWorkdir("/repo").
		WithExec([]string{"sh", "-ec", `
git init -b main
git config user.name Test
git config user.email test@example.com
printf 'original\n' > edited
printf 'delete me\n' > deleted
printf '#!/bin/sh\n' > executable
git add . && git commit -m root && git tag root
printf 'updated\n' > edited
rm deleted
chmod +x executable
printf 'added\n' > added
ln -s edited link
git add . && git commit -m ordinary && git tag ordinary
git checkout -b topic
printf 'topic\n' > topic
git add . && git commit -m topic
git checkout main
printf 'main\n' > main
git add . && git commit -m main
git merge --no-ff topic -m merge
git tag merge
mkdir -p tree/deep becomes-file
printf 'deep\n' > tree/deep/file
printf 'top\n' > tree/top
printf 'file\n' > becomes-dir
printf 'child\n' > becomes-file/child
git add . && git commit -m dirs && git tag dirs
rm -r tree/deep becomes-dir becomes-file
mkdir becomes-dir
printf 'child\n' > becomes-dir/child
printf 'file\n' > becomes-file
rm edited && ln -s main edited
git add -A && git commit -m types && git tag types
chmod +x main
git add . && git commit -m mode && git tag mode
git revert --no-edit HEAD && git tag reverted
for tag in root ordinary types mode reverted; do
  echo "$tag $(git rev-parse "$tag^{tree}")"
done > /trees
git checkout --orphan unrelated
git rm -rf .
printf 'unrelated\n' > unrelated
git add . && git commit -m unrelated
`})
	trees, err := fixture.File("/trees").Contents(ctx)
	require.NoError(t, err)
	gitTrees := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(trees), "\n") {
		tag, tree, ok := strings.Cut(line, " ")
		require.True(t, ok)
		gitTrees[tag] = tree
	}
	other := core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).WithWorkdir("/other").
		WithExec([]string{"sh", "-ec", `
git init
git config user.name Other
git config user.email other@example.com
printf 'other\n' > other
git add . && git commit -m other
`}).Directory("/other").AsGit().Head().TargetCommit()

	assertPaths := func(t *testctx.T, changes *core.Changeset, added, modified, removed []string) {
		t.Helper()
		got, err := changes.AddedPaths(ctx)
		require.NoError(t, err)
		require.ElementsMatch(t, added, got)
		got, err = changes.ModifiedPaths(ctx)
		require.NoError(t, err)
		require.ElementsMatch(t, modified, got)
		got, err = changes.RemovedPaths(ctx)
		require.NoError(t, err)
		require.ElementsMatch(t, removed, got)
		empty, err := changes.IsEmpty(ctx)
		require.NoError(t, err)
		require.Equal(t, len(added)+len(modified)+len(removed) == 0, empty)
		for _, tree := range []*core.Directory{changes.Before(), changes.After()} {
			entries, err := tree.Entries(ctx)
			require.NoError(t, err)
			require.NotContains(t, entries, ".git/")
			require.NotContains(t, entries, ".git")
		}
	}

	gitDaemon, repoURL := gitService(ctx, t, c, fixture.Directory("/repo"))
	for _, tc := range []struct {
		name string
		repo *core.GitRepository
	}{
		{"local", fixture.Directory("/repo").AsGit()},
		{"remote", core.NewQuery(c).Git(repoURL, core.GitOpts{ExperimentalServiceHost: gitDaemon})},
	} {
		repo := tc.repo
		root := repo.Tag("root").TargetCommit()
		ordinary := repo.Tag("ordinary").TargetCommit()
		merge := repo.Tag("merge").TargetCommit()
		dirs := repo.Tag("dirs").TargetCommit()
		types := repo.Tag("types").TargetCommit()
		mode := repo.Tag("mode").TargetCommit()
		reverted := repo.Tag("reverted").TargetCommit()

		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			t.Run("tree SHA", func(ctx context.Context, t *testctx.T) {
				for tag, commit := range map[string]*core.GitCommit{
					"root": root, "ordinary": ordinary, "types": types, "mode": mode, "reverted": reverted,
				} {
					got, err := commit.TreeSHA(ctx)
					require.NoError(t, err)
					require.Equal(t, gitTrees[tag], got, tag)
				}
				// Identical trees of different commits share their ID; a
				// mode-only change does not.
				require.Equal(t, gitTrees["types"], gitTrees["reverted"])
				require.NotEqual(t, gitTrees["types"], gitTrees["mode"])
				require.NotEqual(t, gitTrees["root"], gitTrees["ordinary"])
			})
			t.Run("root", func(ctx context.Context, t *testctx.T) {
				changes := root.Changes()
				assertPaths(t, changes, []string{"deleted", "edited", "executable"}, nil, nil)
				entries, err := changes.Before().Entries(ctx)
				require.NoError(t, err)
				require.Empty(t, entries)
			})
			t.Run("ordinary deletion and modes", func(ctx context.Context, t *testctx.T) {
				changes := ordinary.Changes()
				assertPaths(t, changes, []string{"added", "link"}, []string{"edited", "executable"}, []string{"deleted"})
				// Applying the structured delta preserves deletion, executable bits and symlinks.
				out, err := core.NewQuery(c).Container().From(alpineImage).
					WithDirectory("/tree", changes.Before().WithChanges(changes)).
					WithWorkdir("/tree").
					WithExec([]string{"sh", "-ec", "test ! -e deleted; test -x executable; test -L link; readlink link; cat edited"}).Stdout(ctx)
				require.NoError(t, err)
				require.Equal(t, "edited\nupdated\n", out)
			})
			t.Run("directories", func(ctx context.Context, t *testctx.T) {
				assertPaths(t, dirs.Changes(),
					[]string{"becomes-dir", "becomes-file/", "becomes-file/child", "tree/", "tree/deep/", "tree/deep/file", "tree/top"}, nil, nil)
			})
			t.Run("type changes", func(ctx context.Context, t *testctx.T) {
				changes := types.Changes()
				assertPaths(t, changes,
					[]string{"becomes-dir/", "becomes-dir/child", "becomes-file"},
					[]string{"edited"},
					[]string{"becomes-dir", "becomes-file/", "tree/deep/"})
				// The content still comes from the trees.
				applied := changes.Before().WithChanges(changes)
				same, err := applied.Changes(types.Tree(core.GitCommitTreeOpts{DiscardGitDir: true})).IsEmpty(ctx)
				require.NoError(t, err)
				require.True(t, same)
			})
			t.Run("mode only", func(ctx context.Context, t *testctx.T) {
				changes := mode.Changes()
				assertPaths(t, changes, nil, []string{"main"}, nil)
				patch, err := changes.AsPatch().Contents(ctx)
				require.NoError(t, err)
				require.Contains(t, patch, "old mode 100644\nnew mode 100755")
			})
			t.Run("identical trees", func(ctx context.Context, t *testctx.T) {
				assertPaths(t, reverted.Changes(core.GitCommitChangesOpts{Against: types}), nil, nil, nil)
				assertPaths(t, reverted.Changes(), nil, []string{"main"}, nil)
				patch, err := reverted.Changes(core.GitCommitChangesOpts{Against: types}).AsPatch().Contents(ctx)
				require.NoError(t, err)
				require.Empty(t, patch)
			})
			t.Run("merge first parent", func(ctx context.Context, t *testctx.T) {
				assertPaths(t, merge.Changes(), []string{"topic"}, nil, nil)
				parents, err := merge.ParentSHAs(ctx)
				require.NoError(t, err)
				require.Len(t, parents, 2)
				assertPaths(t, merge.Changes(core.GitCommitChangesOpts{Against: repo.Commit(parents[1])}), []string{"main"}, nil, nil)
			})
			t.Run("explicit comparison", func(ctx context.Context, t *testctx.T) {
				assertPaths(t, merge.Changes(core.GitCommitChangesOpts{Against: root}),
					[]string{"added", "link", "main", "topic"}, []string{"edited", "executable"}, []string{"deleted"})
				// An explicit comparison overrides even the root commit's empty base.
				assertPaths(t, root.Changes(core.GitCommitChangesOpts{Against: ordinary}),
					[]string{"deleted"}, []string{"edited", "executable"}, []string{"added", "link"})
			})
			t.Run("self comparison", func(ctx context.Context, t *testctx.T) {
				assertPaths(t, ordinary.Changes(core.GitCommitChangesOpts{Against: ordinary}), nil, nil, nil)
			})
			t.Run("unrelated history", func(ctx context.Context, t *testctx.T) {
				assertPaths(t, root.Changes(core.GitCommitChangesOpts{Against: repo.Head().TargetCommit()}),
					[]string{"deleted", "edited", "executable"}, nil, []string{"unrelated"})
			})
			t.Run("different repository", func(ctx context.Context, t *testctx.T) {
				// Git can't diff these in one repository: the trees are walked.
				assertPaths(t, root.Changes(core.GitCommitChangesOpts{Against: other}),
					[]string{"deleted", "edited", "executable"}, nil, []string{"other"})
			})
			t.Run("stable recipe", func(ctx context.Context, t *testctx.T) {
				first, err := ordinary.Changes().ID(ctx)
				require.NoError(t, err)
				sha, err := ordinary.SHA(ctx)
				require.NoError(t, err)
				second, err := repo.Commit(sha).Changes().ID(ctx)
				require.NoError(t, err)
				require.Equal(t, first, second)
			})
		})
	}
}

func (GitSuite) TestGitRefs(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	t.Run("remote repo", func(ctx context.Context, t *testctx.T) {
		requireSampleGitRepo(ctx, t, c, core.NewQuery(c).Git("https://github.com/dagger/dagger"))
	})

	clone := func(opts ...string) *core.Directory {
		return core.NewQuery(c).Container().
			From(alpineImage).
			WithExec([]string{"apk", "add", "git"}).
			WithDirectory("/src", core.NewQuery(c).Directory()).
			WithWorkdir("/src").
			WithExec(append([]string{"git", "clone", "https://github.com/dagger/dagger", "."}, opts...)).
			WithExec([]string{"git", "fetch", "origin", "318970484f692d7a76cfa533c5d47458631c9654"}).
			Directory(".")
	}
	t.Run("local worktree", func(ctx context.Context, t *testctx.T) {
		requireSampleGitRepo(ctx, t, c, clone().AsGit())
	})

	t.Run("local git", func(ctx context.Context, t *testctx.T) {
		requireSampleGitRepo(ctx, t, c, clone().Directory(".git").AsGit())
	})
	t.Run("local bare", func(ctx context.Context, t *testctx.T) {
		requireSampleGitRepo(ctx, t, c, clone("--bare").AsGit())
	})
	t.Run("local empty", func(ctx context.Context, t *testctx.T) {
		repo := core.NewQuery(c).Directory().AsGit()
		_, err := repo.Head().CommitSHA(ctx)
		require.ErrorContains(t, err, "not a git repository")
		_, err = repo.Tags(ctx)
		require.ErrorContains(t, err, "not a git repository")
	})
}

func (GitSuite) TestGitURL(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	input := "https://github.com/dagger/dagger.git"
	url, err := core.NewQuery(c).Git(input).URL(ctx)
	require.NoError(t, err)
	require.Equal(t, input, url)

	input = "github.com/dagger/dagger.git"
	url, err = core.NewQuery(c).Git(input).URL(ctx)
	require.NoError(t, err)
	require.Equal(t, "https://"+input, url)

	input = "https://github.com/dagger/dagger.git"
	url, err = core.NewQuery(c).Git(input).Head().Tree().AsGit().URL(ctx)
	require.NoError(t, err)
	require.Equal(t, "", url)
}

func (GitSuite) TestDiscardGitDir(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	t.Run("git dir is present", func(ctx context.Context, t *testctx.T) {
		dir := core.NewQuery(c).Git("https://github.com/dagger/dagger").Branch("main").Tree()
		ent, err := dir.Entries(ctx)
		require.NoError(t, err)
		require.Contains(t, ent, ".git/")
	})

	t.Run("git dir is not present", func(ctx context.Context, t *testctx.T) {
		dir := core.NewQuery(c).Git("https://github.com/dagger/dagger").Branch("main").Tree(core.GitRefTreeOpts{DiscardGitDir: true})
		ent, err := dir.Entries(ctx)
		require.NoError(t, err)
		require.NotContains(t, ent, ".git/")
	})
}

// Every checked-out file gets a time that follows from its Git object ID:
// 1980-01-02T00:00:00Z plus the first 4 bytes of the ID, as a big-endian
// unsigned integer, modulo 2^30 seconds. ZIP cannot store a time before
// 1980-01-02 in every time zone, and tools such as Python's zipfile refuse to
// archive files with such times.
func (GitSuite) TestGitTreeNormalizesTimestamps(ctx context.Context, t *testctx.T) {
	t.Run("remote", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		commit := core.NewQuery(c).Git("https://github.com/dagger/dagger").
			Commit("7bed576fbc61fff0015f5bf9c85f17c43102a4a3")
		for _, discard := range []bool{true, false} {
			file := commit.Tree(core.GitCommitTreeOpts{DiscardGitDir: discard}).File("README.md")
			contents, err := file.Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, gitBlobTime(contents), getFileTimestamp(ctx, t, c, file), "discardGitDir=%v", discard)
		}
	})

	t.Run("local", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		repo := core.NewQuery(c).Container().From(alpineImage).
			WithExec([]string{"apk", "add", "git"}).With(gitUserConfig).
			WithWorkdir("/repo").WithExec([]string{"git", "init"}).
			WithNewFile("file", "content").WithExec([]string{"git", "add", "."}).
			WithExec([]string{"git", "commit", "-m", "init"}).
			Directory(".").AsGit()
		file := repo.Head().Tree().File("file")
		require.Equal(t, gitBlobTime("content"), getFileTimestamp(ctx, t, c, file))
	})
}

// gitBlobTime is the time of a checked-out file with these contents, and no
// attributes that change them: 1980-01-02T00:00:00Z plus the first 4 bytes of
// the SHA-1 object ID of its blob, as a big-endian unsigned integer, modulo
// 2^30 seconds.
func gitBlobTime(contents string) int {
	sum := sha1.Sum(fmt.Appendf(nil, "blob %d\x00%s", len(contents), contents))
	const fixedTime = 315619200
	return fixedTime + int(binary.BigEndian.Uint32(sum[:4])%(1<<30))
}

// A file's time changes exactly when its content does: between two commits, the
// file one of them changed has another time, and a file neither changed has the
// same time, with or without .git. Tools that keep their state in a cache
// volume, and judge a file by its time, rely on it.
func (GitSuite) TestGitTreeTimesFollowContent(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	repo := core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).With(gitUserConfig).
		WithWorkdir("/repo").WithExec([]string{"git", "init"}).
		WithNewFile("changed.txt", "first\n").
		WithNewFile("unchanged.txt", "the same in both commits\n").
		WithNewFile("dir/deep.txt", "also unchanged\n").
		WithExec([]string{"git", "add", "."}).
		WithExec([]string{"git", "commit", "-m", "first"}).
		WithExec([]string{"git", "tag", "first"}).
		// The same size, so that a tool that compares sizes as well cannot tell.
		WithNewFile("changed.txt", "FIRST\n").
		WithExec([]string{"git", "add", "."}).
		WithExec([]string{"git", "commit", "-m", "second"}).
		WithExec([]string{"git", "tag", "second"}).
		Directory(".").AsGit()

	for _, discard := range []bool{true, false} {
		first := repo.Tag("first").Tree(core.GitRefTreeOpts{DiscardGitDir: discard})
		second := repo.Tag("second").Tree(core.GitRefTreeOpts{DiscardGitDir: discard})
		timeOf := func(dir *core.Directory, path string) int {
			return getFileTimestamp(ctx, t, c, dir.File(path))
		}

		require.NotEqual(t, timeOf(first, "changed.txt"), timeOf(second, "changed.txt"), "discardGitDir=%v: a changed file's time changes", discard)
		for _, path := range []string{"unchanged.txt", "dir/deep.txt"} {
			require.Equal(t, timeOf(first, path), timeOf(second, path), "discardGitDir=%v: the time of %s, which neither commit changed", discard, path)
		}
		require.Equal(t, gitBlobTime("first\n"), timeOf(first, "changed.txt"))
		require.Equal(t, gitBlobTime("FIRST\n"), timeOf(second, "changed.txt"))
		require.Equal(t, gitBlobTime("the same in both commits\n"), timeOf(second, "unchanged.txt"))
		require.Equal(t, gitBlobTime("also unchanged\n"), timeOf(second, "dir/deep.txt"))
	}
}

func (GitSuite) TestKeepGitDir(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	t.Run("git dir is present", func(ctx context.Context, t *testctx.T) {
		dir := core.NewQuery(c).Git("https://github.com/dagger/dagger", core.GitOpts{KeepGitDir: true}).Branch("main").Tree()
		ent, err := dir.Entries(ctx)
		require.NoError(t, err)
		require.Contains(t, ent, ".git/")
	})

	t.Run("git dir is not present", func(ctx context.Context, t *testctx.T) {
		dir := core.NewQuery(c).Git("https://github.com/dagger/dagger", core.GitOpts{KeepGitDir: true}).Branch("main").Tree(core.GitRefTreeOpts{DiscardGitDir: true})
		ent, err := dir.Entries(ctx)
		require.NoError(t, err)
		require.NotContains(t, ent, ".git/")
	})
}

func (GitSuite) TestCheckoutOrigin(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	getOrigin := func(ctx context.Context, t *testctx.T, checkout *core.Directory) string {
		out, err := core.NewQuery(c).Container().From(alpineImage).
			WithExec([]string{"apk", "add", "git"}).
			WithWorkdir("/src").
			WithMountedDirectory(".", checkout).
			WithExec([]string{"git", "remote", "get-url", "origin"}, core.ContainerWithExecOpts{Expect: core.ReturnTypeAny}).
			Stdout(ctx)
		require.NoError(t, err)
		return strings.TrimSpace(out)
	}

	t.Run("remote", func(ctx context.Context, t *testctx.T) {
		checkout := core.NewQuery(c).Git("https://github.com/dagger/dagger").Head().Tree()
		require.Equal(t, "https://github.com/dagger/dagger", getOrigin(ctx, t, checkout))
	})

	t.Run("local", func(ctx context.Context, t *testctx.T) {
		clone := core.NewQuery(c).Container().From(alpineImage).
			WithExec([]string{"apk", "add", "git"}).
			WithWorkdir("/src").
			WithExec([]string{"git", "clone", "https://github.com/dagger/dagger", ".", "--depth=1"}).
			Directory(".")
		checkout := clone.AsGit().Head().Tree()
		// The source repository's own origin carries over; the ephemeral
		// engine-local clone path never does.
		require.Equal(t, "https://github.com/dagger/dagger", getOrigin(ctx, t, checkout))
	})

	t.Run("local without origin", func(ctx context.Context, t *testctx.T) {
		repo := core.NewQuery(c).Container().From(alpineImage).
			WithExec([]string{"apk", "add", "git"}).
			WithWorkdir("/src").
			WithExec([]string{"git", "init"}).
			WithNewFile("base.txt", "base").
			WithExec([]string{"git", "add", "."}).
			WithExec([]string{"git", "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "initial"}).
			Directory(".")
		checkout := repo.AsGit().Head().Tree()
		require.Equal(t, "", getOrigin(ctx, t, checkout))
	})
}

func (GitSuite) TestWithRemote(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	gitDaemon, repoURL := gitService(ctx, t, c, core.NewQuery(c).Directory().WithNewFile("base.txt", "base"))
	serviceID, err := gitDaemon.ID(ctx)
	require.NoError(t, err)

	remoteURLs := func(ctx context.Context, t *testctx.T, checkout *core.Directory, args ...string) string {
		out, err := core.NewQuery(c).Container().From(alpineImage).
			WithExec([]string{"apk", "add", "git"}).
			WithWorkdir("/src").
			WithMountedDirectory(".", checkout).
			WithExec(append([]string{"git", "remote", "get-url"}, args...)).
			Stdout(ctx)
		require.NoError(t, err)
		return strings.TrimSpace(out)
	}
	// Prime the checkout cache without any registered remotes. A later tree
	// of the same ref must include its own .git/config, not reuse this one.
	repo := core.NewQuery(c).Git(repoURL, core.GitOpts{ExperimentalServiceHost: gitDaemon})
	require.Equal(t, repoURL, remoteURLs(ctx, t, repo.Head().Tree(), "origin"))
	require.Equal(t, repoURL, remoteURLs(ctx, t, repo.Head().TargetCommit().Tree(), "origin"))

	const upstreamURL = "https://example.com/upstream/repo.git"
	const upstreamPushURL = "ssh://git@example.com/upstream/repo.git"
	var result struct {
		Git struct {
			WithRemote struct {
				Head struct {
					Tree struct{ ID core.ID }
				}
			}
		}
	}
	require.NoError(t, c.Do(ctx, &dagger.Request{
		Query: `query($url: String!, $service: ID!, $upstream: String!, $push: String!) {
			git(url: $url, experimentalServiceHost: $service) {
				withRemote(name: "upstream", url: $upstream, pushUrl: $push) {
					head { tree { id } }
				}
			}
		}`,
		Variables: map[string]any{
			"url": repoURL, "service": serviceID,
			"upstream": upstreamURL, "push": upstreamPushURL,
		},
	}, &dagger.Response{Data: &result}))
	checkout := core.Ref[*core.Directory](core.NewQuery(c), result.Git.WithRemote.Head.Tree.ID)

	// The registered remote lands in the materialized checkout beside the
	// clone URL's origin.
	require.Equal(t, repoURL, remoteURLs(ctx, t, checkout, "origin"))
	require.Equal(t, upstreamURL, remoteURLs(ctx, t, checkout, "upstream"))
	require.Equal(t, upstreamPushURL, remoteURLs(ctx, t, checkout, "--push", "upstream"))

	// Both tree APIs must distinguish changes to either URL, even when the
	// repository, commit, and remote name remain the same.
	for _, urls := range [][2]string{
		{upstreamURL, upstreamPushURL},
		{"https://example.com/other/repo.git", upstreamPushURL},
		{"https://example.com/other/repo.git", "ssh://git@example.com/other/repo.git"},
	} {
		configured := repo.WithRemote("upstream", urls[0], core.GitRepositoryWithRemoteOpts{PushURL: urls[1]})
		for _, tree := range []*core.Directory{configured.Head().Tree(), configured.Head().TargetCommit().Tree()} {
			require.Equal(t, urls[0], remoteURLs(ctx, t, tree, "upstream"))
			require.Equal(t, urls[1], remoteURLs(ctx, t, tree, "--push", "upstream"))
		}
	}

	// Rebuilding the repository engine-side keeps the whole remote
	// configuration, not just origin.
	rebuilt := checkout.AsGit().Head().Tree()
	require.Equal(t, repoURL, remoteURLs(ctx, t, rebuilt, "origin"))
	require.Equal(t, upstreamURL, remoteURLs(ctx, t, rebuilt, "upstream"))
	require.Equal(t, upstreamPushURL, remoteURLs(ctx, t, rebuilt, "--push", "upstream"))

	// Bundle imports reconstruct a bare repository too; keep local remote
	// routing through that path, including named remotes and push URLs.
	local := checkout.AsGit()
	head, err := local.Head().CommitSHA(ctx)
	require.NoError(t, err)
	imported := local.WithBundle(local.Bundle([]string{"HEAD"})).Ref(head).Tree()
	require.Equal(t, repoURL, remoteURLs(ctx, t, imported, "origin"))
	require.Equal(t, upstreamURL, remoteURLs(ctx, t, imported, "upstream"))
	require.Equal(t, upstreamPushURL, remoteURLs(ctx, t, imported, "--push", "upstream"))

	// Registration validates its inputs: no passwords in recorded URLs, and
	// no option-injection through names.
	for name, variables := range map[string]map[string]any{
		"password URL": {"name": "origin", "remoteUrl": "https://user:secret@example.com/repo.git"},
		"option name":  {"name": "--mirror", "remoteUrl": upstreamURL},
	} {
		t.Run(name, func(ctx context.Context, t *testctx.T) {
			var rejected any
			err := c.Do(ctx, &dagger.Request{
				Query: `query($url: String!, $service: ID!, $name: String!, $remoteUrl: String!) {
					git(url: $url, experimentalServiceHost: $service) {
						withRemote(name: $name, url: $remoteUrl) { id }
					}
				}`,
				Variables: map[string]any{
					"url": repoURL, "service": serviceID,
					"name": variables["name"], "remoteUrl": variables["remoteUrl"],
				},
			}, &dagger.Response{Data: &rejected})
			require.Error(t, err)
			require.NotContains(t, err.Error(), "secret")
		})
	}
}

func (GitSuite) TestGitDepth(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	const commitCount = 30
	repoDir := core.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		With(gitUserConfig).
		WithWorkdir("/src").
		WithExec([]string{"sh", "-lc", fmt.Sprintf(`
set -e
git init
for i in $(seq 1 %[1]d); do
  printf 'commit %%s\n' "$i" > history.txt
  git add history.txt
  git commit -m "commit $i"
done
`, commitCount)}).
		Directory(".")
	gitSvc, repoURL := gitService(ctx, t, c, repoDir)
	repo := core.NewQuery(c).Git(repoURL, core.GitOpts{ExperimentalServiceHost: gitSvc})

	log := func(ctx context.Context, dir *core.Directory) []string {
		res, err := core.NewQuery(c).Container().From(alpineImage).
			WithExec([]string{"apk", "add", "git"}).
			WithWorkdir("/src").
			WithMountedDirectory(".", dir).
			WithExec([]string{"git", "log", "--oneline"}).
			Stdout(ctx)
		require.NoError(t, err)
		return strings.Split(strings.TrimSpace(res), "\n")
	}

	// default depth = 1
	dir := repo.Branch("main").Tree()
	lines := log(ctx, dir)
	require.Len(t, lines, 1)

	// depth = 5
	dir = repo.Branch("main").Tree(core.GitRefTreeOpts{Depth: 5})
	lines = log(ctx, dir)
	require.Len(t, lines, 5)

	// depth greater than the full history
	dir = repo.Branch("main").Tree(core.GitRefTreeOpts{Depth: 1000})
	lines = log(ctx, dir)
	require.Len(t, lines, commitCount)
	require.Contains(t, lines[len(lines)-1], "commit 1")

	// depth = 20 (back down)
	dir = repo.Branch("main").Tree(core.GitRefTreeOpts{Depth: 20})
	lines = log(ctx, dir)
	require.Len(t, lines, 20)

	// depth = -1 (max depth)
	dir = repo.Branch("main").Tree(core.GitRefTreeOpts{Depth: -1})
	lines = log(ctx, dir)
	require.Len(t, lines, commitCount)
	require.Contains(t, lines[len(lines)-1], "commit 1")
}

// TestMirrorLockTelemetry checks that the work done while holding a remote's
// mirror lock is traced inside the hold span, rather than beside it: the
// mirror fetch and the checkout's object copy are its descendants. The hold
// span is passthrough, not internal, so the fetch span (which carries clone
// progress) is not pruned from the default view along with it.
func (GitSuite) TestMirrorLockTelemetry(ctx context.Context, t *testctx.T) {
	sink := newAgentTraceSink(t)
	c := connect(ctx, t, sink.clientOpts()...)

	// Unique content: a fresh remote, so the mirror has to fetch.
	content := core.NewQuery(c).Directory().WithNewFile("README.md", rand.Text())
	daemon, url := gitService(ctx, t, c, content)
	_, err := core.NewQuery(c).Git(url, core.GitOpts{ExperimentalServiceHost: daemon}).
		Branch("main").
		Tree().
		Entries(ctx)
	require.NoError(t, err)

	holdName := "holding git mirror lock: " + url
	underHold := func(span *dagui.Span) *dagui.Span {
		for p := span.ParentSpan; p != nil; p = p.ParentSpan {
			if p.Name == holdName {
				return p
			}
		}
		return nil
	}
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		sink.read(func(db *dagui.DB) {
			var fetching, copying *dagui.Span
			for _, span := range db.Spans.Order {
				switch span.Name {
				case "fetching " + url:
					fetching = span
				case "copying git objects: checkout":
					if underHold(span) != nil {
						copying = span
					}
				}
			}
			if !assert.NotNil(ct, fetching, "mirror fetch span") {
				return
			}
			hold := fetching.ParentSpan
			if assert.NotNil(ct, hold) {
				assert.Equal(ct, holdName, hold.Name, "the mirror fetch runs under the hold span")
				assert.True(ct, hold.Passthrough, "the hold span renders its children in its place")
				assert.False(ct, hold.Internal, "an internal hold span would prune the fetch span's progress")
				assert.True(ct, dagui.FrontendOpts{}.ShouldShow(db, hold), "the hold span must not hide its subtree")
			}
			assert.NotNil(ct, copying, "the checkout's object copy runs under the hold span")
		})
	}, time.Minute, 100*time.Millisecond)
}

func (GitSuite) TestSSHAuthSock(ctx context.Context, t *testctx.T) {
	c, sink := connectWithTrace(ctx, t)

	gitSSH := core.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"apk", "add", "git", "openssh", "openssl"})

	hostKeyGen := gitSSH.
		WithExec([]string{
			"ssh-keygen", "-t", "rsa", "-b", "4096", "-f", "/root/.ssh/host_key", "-N", "",
		}).
		WithExec([]string{
			"ssh-keygen", "-t", "rsa", "-b", "4096", "-f", "/root/.ssh/id_rsa", "-N", "",
		}).
		WithExec([]string{
			"cp", "/root/.ssh/id_rsa.pub", "/root/.ssh/authorized_keys",
		})

	hostPubKey, err := hostKeyGen.File("/root/.ssh/host_key.pub").Contents(ctx)
	require.NoError(t, err)

	userPrivateKey, err := hostKeyGen.File("/root/.ssh/id_rsa").Contents(ctx)
	require.NoError(t, err)

	setupScript := core.NewQuery(c).Directory().
		WithNewFile("setup.sh", `#!/bin/sh

set -e -u -x

cd /root
mkdir repo

cd repo
git init
git branch -m main
echo test >> README.md
git add README.md
git config --global user.email "root@localhost"
git config --global user.name "Test User"
git commit -m "init"

chmod 0600 ~/.ssh/host_key
$(which sshd) -h ~/.ssh/host_key -p 2222

sleep infinity
`).
		File("setup.sh")

	key, err := ssh.ParseRawPrivateKey([]byte(userPrivateKey))
	require.NoError(t, err)

	sshAgent := agent.NewKeyring()
	err = sshAgent.Add(agent.AddedKey{
		PrivateKey: key,
	})
	require.NoError(t, err)

	tmp := t.TempDir()
	sock := filepath.Join(tmp, "agent.sock")
	l, err := net.Listen("unix", sock)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, l.Close()) })

	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				if !errors.Is(err, net.ErrClosed) {
					t.Logf("accept: %s", err)
					panic(err)
				}
				break
			}

			t.Log("agent serving")

			err = agent.ServeAgent(sshAgent, c)
			if err != nil && !errors.Is(err, io.EOF) {
				t.Logf("serve agent: %s", err)
				panic(err)
			}
		}
	}()

	sshPort := 2222
	// Keep one sshd running until every subtest finishes: start.sh creates
	// the repository's commits on startup, so a restarted service would
	// advertise a different main than the checkout cloned below.
	sshSvc, err := hostKeyGen.
		WithMountedFile("/root/start.sh", setupScript).
		WithExposedPort(sshPort).
		WithDefaultArgs([]string{"sh", "/root/start.sh"}).
		AsService().
		Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := sshSvc.Stop(ctx)
		require.NoError(t, err)
	})

	sshHost, err := sshSvc.Hostname(ctx)
	require.NoError(t, err)

	repoURL := fmt.Sprintf("ssh://root@%s:%d/root/repo", sshHost, sshPort)
	repo := core.NewQuery(c).Git(repoURL, core.GitOpts{
		ExperimentalServiceHost: sshSvc,
		SSHKnownHosts:           fmt.Sprintf("[%s]:%d %s", sshHost, sshPort, strings.TrimSpace(hostPubKey)),
		SSHAuthSocket:           core.NewQuery(c).Host().UnixSocket(sock),
	})
	entries, err := repo.Branch("main").
		Tree(core.GitRefTreeOpts{
			DiscardGitDir: true,
		}).
		Entries(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"README.md"}, entries)
	committed := repo.Branch("main").AsWorkspace().WithNewFile("pushed.txt", "SSH push").With(func(ws *core.Workspace) *core.Workspace {
		return ws.WithCommit(ws.Git().Uncommitted(), "SSH push", workspaceCommitDate)
	})
	t.Run("branch filtering snapshot", func(ctx context.Context, t *testctx.T) {
		frozen := committed.Snapshot()
		remote, err := frozen.Git().Head().AsRepository().DefaultRemote(ctx)
		require.NoError(t, err)
		require.NotNil(t, remote)
		head := remote.Repository().Head(core.GitRepositoryHeadOpts{NoLock: true})
		contains, err := head.Contains(ctx, repo.Branch("main"))
		require.NoError(t, err)
		require.True(t, contains)
		contains, err = head.Contains(ctx, frozen.Git().Head())
		require.NoError(t, err)
		require.False(t, contains)
	})
	result, err := pushGitRef(ctx, c, committed.Git().Head(), repo, "ssh-push", nil)
	require.NoError(t, err)
	require.Equal(t, "CREATED", result.Disposition)

	// A fresh CLI with an identity file but no SSH_AUTH_SOCK can push without
	// receiving a checkout or an explicit socket capability. The source history
	// is already frozen in the engine; only agent signing requests reach the CLI.
	sourceID, err := committed.Git().Head().ID(ctx)
	require.NoError(t, err)
	destinationID, err := core.NewQuery(c).Git(repoURL, core.GitOpts{
		ExperimentalServiceHost: sshSvc,
		SSHKnownHosts:           fmt.Sprintf("[%s]:%d %s", sshHost, sshPort, strings.TrimSpace(hostPubKey)),
	}).ID(ctx)
	require.NoError(t, err)
	cli := daggerCliBase(t, c).
		WithExec([]string{"apk", "add", "openssh-client"}).
		WithEnvVariable("SSH_AUTH_SOCK", "").
		WithNewFile("/root/.ssh/id_rsa", userPrivateKey, core.ContainerWithNewFileOpts{Permissions: 0600})
	out, err := cli.With(daggerQuery(`{ node(id: %q) { ... on GitRef { push(to: %q, branch: "auto-agent-push") { disposition sha } } } }`, sourceID, destinationID)).Stdout(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "CREATED")
	// Starting an ordinary read must not auto-load the identity file.
	serviceID, err := sshSvc.ID(ctx)
	require.NoError(t, err)
	_, err = cli.With(daggerQuery(`{ git(url: %q, experimentalServiceHost: %q) { head { commitSha } } }`, repoURL, serviceID)).Sync(ctx)
	require.Error(t, err)
	requireErrOut(t, err, "SSH URLs are not supported without an SSH socket")

	// Capture must reconstruct the remote baseline while the checkout's client
	// still owns its SSH credentials. Use the service hostname in origin (not
	// just the container's binding alias), since the engine fetches it too.
	checkout := cli.
		WithExec([]string{"apk", "add", "git"}).
		With(gitUserConfig).
		WithServiceBinding("snapshot-ssh", sshSvc).
		WithNewFile("/root/.ssh/known_hosts", fmt.Sprintf("[%s]:%d %s\n", sshHost, sshPort, strings.TrimSpace(hostPubKey))).
		WithExec([]string{"git", "clone", repoURL, "/checkout"}).
		WithWorkdir("/checkout").
		WithNewFile("local.txt", "local commit\n").
		WithExec([]string{"git", "add", "local.txt"}).
		WithExec([]string{"git", "commit", "-m", "unpushed local commit"}).
		WithNewFile("README.md", "test\ndirty tracked file\n")
	localSHA, err := checkout.WithExec([]string{"git", "rev-parse", "HEAD"}).Stdout(ctx)
	require.NoError(t, err)
	remoteSHA, err := repo.Branch("main").CommitSHA(ctx)
	require.NoError(t, err)
	require.NotEqual(t, remoteSHA, strings.TrimSpace(localSHA))
	// A capture carries only its checkpoint refs, so the snapshot's own storage
	// can resolve another branch only through the SSH remote it came from.
	// (Read it from the clone: this session's listing predates the push.)
	remoteOnlySHA, err := checkout.WithExec([]string{"git", "rev-parse", "origin/ssh-push"}).Stdout(ctx)
	require.NoError(t, err)
	remoteOnlySHA = strings.TrimSpace(remoteOnlySHA)

	for _, existingAgent := range []bool{false, true} {
		name := "snapshot with identity file"
		if existingAgent {
			name = "snapshot with existing agent"
		}
		t.Run(name, func(ctx context.Context, t *testctx.T) {
			client := checkout
			if existingAgent {
				client = client.
					WithoutFile("/root/.ssh/id_rsa").
					WithUnixSocket("/tmp/snapshot-agent.sock", core.NewQuery(c).Host().UnixSocket(sock)).
					WithEnvVariable("SSH_AUTH_SOCK", "/tmp/snapshot-agent.sock")
			}
			out, err := client.With(daggerQuery(`{
				currentWorkspace {
					snapshot {
						id
						tracked: file(path: "README.md") { contents }
						local: file(path: "local.txt") { contents }
						git {
							head {
								commitSha
								asRepository {
									ref(name: "ssh-push") {
										commitSha
										tree(discardGitDir: true) { entries }
									}
								}
							}
							uncommitted { modifiedPaths }
						}
					}
				}
			}`)).Stdout(ctx)
			require.NoError(t, err)
			var response struct {
				CurrentWorkspace struct {
					Snapshot struct{ ID string }
				}
			}
			require.NoError(t, json.Unmarshal([]byte(out), &response))
			id := response.CurrentWorkspace.Snapshot.ID
			require.NotEmpty(t, id)
			// A failed client-side remote probe silently falls back to copying
			// local Git data; that must not mask missing reconstruction auth.
			// The query's id is an engine-local handle, so read the recipe off
			// the trace instead.
			recipe, err := sink.captureShellRecipe(ctx, t, client, `llm | with-workspace --workspace $(current-workspace | snapshot)`)
			require.NoError(t, err)
			require.NotContains(t, workspaceRecipeFields(t, recipe), "__gitDir")
			require.JSONEq(t, fmt.Sprintf(`{
				"currentWorkspace": {
					"snapshot": {
						"id": %q,
						"tracked": {"contents": "test\ndirty tracked file\n"},
						"local": {"contents": "local commit\n"},
						"git": {
							"head": {
								"commitSha": %q,
								"asRepository": {
									"ref": {
										"commitSha": %q,
										"tree": {"entries": ["README.md", "pushed.txt"]}
									}
								}
							},
							"uncommitted": {"modifiedPaths": ["README.md"]}
						}
					}
				}
			}`, id, strings.TrimSpace(localSHA), remoteOnlySHA), out)

			// Agent tools are module code, which is never offered the owner's
			// credentials implicitly: git(url) cannot read this remote there.
			// The snapshot handed to the module still resolves it, through the
			// remote it was captured from.
			resolver := client.
				WithNewFile("/resolver/dagger.json", `{"name":"resolver","engineVersion":"latest","sdk":{"source":"dang"}}`).
				WithNewFile("/resolver/main.dang", `type Resolver {
  resolve(ws: Workspace!, name: String!): String! { ws.git.head.asRepository.ref(name: name).commitSha }
  direct(url: String!, name: String!): String! { git(url).ref(name: name).commitSha }
}`)
			script := func(script string) (string, string, int) {
				ran := resolver.WithExec([]string{"dagger", "script", "-m", "/resolver"}, core.ContainerWithExecOpts{
					Stdin:  script,
					Expect: core.ReturnTypeAny,
				})
				code, err := ran.ExitCode(ctx)
				require.NoError(t, err)
				stdout, err := ran.Stdout(ctx)
				require.NoError(t, err)
				stderr, err := ran.Stderr(ctx)
				require.NoError(t, err)
				return stdout, stderr, code
			}
			stdout, stderr, code := script(`resolve --ws $(current-workspace | snapshot) ssh-push`)
			require.Zero(t, code, stderr)
			require.Equal(t, remoteOnlySHA, strings.TrimSpace(stdout))
			_, stderr, code = script(fmt.Sprintf(`direct %q ssh-push`, repoURL))
			require.NotZero(t, code)
			require.Contains(t, stderr, "SSH URLs are not supported without an SSH socket")
		})
	}

	// Saving commits back to the checkout (ctrl+s in `dagger agent`) captures
	// the checkout again as the export destination and reconstructs it from
	// the same SSH origin, so that capture must prepare an agent from the
	// identity file too.
	t.Run("export with identity file", func(ctx context.Context, t *testctx.T) {
		exported := checkout.
			WithExec([]string{"git", "checkout", "--", "README.md"}).
			With(daggerShellNoMod(`ws=$(current-workspace | snapshot | with-new-file exported.txt exported)
$ws | with-commit --changes $($ws | git | uncommitted) --message "export over SSH" --date 2026-09-05T12:00:00Z | export
`))
		subject, err := exported.WithExec([]string{"git", "log", "-1", "--format=%s"}).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "export over SSH", strings.TrimSpace(subject))
		parent, err := exported.WithExec([]string{"git", "rev-parse", "HEAD~1"}).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, strings.TrimSpace(localSHA), strings.TrimSpace(parent))
		contents, err := exported.File("/checkout/exported.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "exported", contents)
	})
}

// TestSSHAuthSockResumeFromCheckout resumes a session, as `dagger agent
// --resume` does, from the checkout of a private SSH repository it started in,
// with no SSH agent running either time. Capturing the checkout prepared an
// agent from its identity file; the resuming CLI, in a session of its own,
// prepares one for its checkout's origin to replay the snapshot's recipe.
func (GitSuite) TestSSHAuthSockResumeFromCheckout(ctx context.Context, t *testctx.T) {
	c, sink := connectWithTrace(ctx, t)
	// Addressed by IP, which a separate session can still reach.
	remote := privateGitSSHRemote(ctx, t, c)
	checkout := func(c *dagger.Client) *core.Container {
		return daggerCliBase(t, c).
			With(remote.cli).
			WithExec([]string{"apk", "add", "git"}).
			WithEnvVariable("GIT_SSH_COMMAND", "ssh -o StrictHostKeyChecking=no").
			WithExec([]string{"git", "clone", remote.url, "/checkout"}).
			WithWorkdir("/checkout").
			WithNewFile("README", "dirty tracked file\n")
	}

	recipe, err := sink.captureShellRecipe(ctx, t, checkout(c), `llm | with-workspace --workspace $(current-workspace | snapshot)`)
	require.NoError(t, err)
	fields := workspaceRecipeFields(t, recipe)
	require.Contains(t, fields, "_sshAuthSocket", "the snapshot reconstructs from the SSH remote")
	require.NotContains(t, fields, "__gitDir")

	// A fresh session caches nothing the capture produced, so replaying the
	// recipe scopes an SSH agent again, and none is running.
	resumed := "resumed-" + rand.Text()
	_, err = checkout(connect(ctx, t)).
		With(daggerQuery(`{ node(id: %q) { ... on LLM {
			spawn(handle: %q, name: %q, state: IDLE, error: "", parentHandle: "")
		} } }`, recipe, resumed, resumed)).
		Sync(ctx)
	require.NoError(t, err)
}

func (GitSuite) TestGitTags(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	testTags := func(t *testctx.T, repo *core.GitRepository) {
		t.Run("all tags", func(ctx context.Context, t *testctx.T) {
			tags, err := repo.Tags(ctx)
			require.NoError(t, err)
			require.Contains(t, tags, "v0.9.3")
			require.Contains(t, tags, "sdk/go/v0.9.3")
		})

		t.Run("tag pattern", func(ctx context.Context, t *testctx.T) {
			tags, err := repo.Tags(ctx, core.GitRepositoryTagsOpts{
				Patterns: []string{"v*"},
			})
			require.NoError(t, err)
			require.Contains(t, tags, "v0.9.3")
			require.Contains(t, tags, "sdk/go/v0.9.3")
		})

		t.Run("ref-qualified tag pattern", func(ctx context.Context, t *testctx.T) {
			tags, err := repo.Tags(ctx, core.GitRepositoryTagsOpts{
				Patterns: []string{"refs/tags/v*"},
			})
			require.NoError(t, err)
			require.Contains(t, tags, "v0.9.3")
			require.NotContains(t, tags, "sdk/go/v0.9.3")
		})

		t.Run("prefix-qualified tag pattern", func(ctx context.Context, t *testctx.T) {
			tags, err := repo.Tags(ctx, core.GitRepositoryTagsOpts{
				Patterns: []string{"sdk/go/v*"},
			})
			require.NoError(t, err)
			require.NotContains(t, tags, "v0.9.3")
			require.Contains(t, tags, "sdk/go/v0.9.3")
		})
	}

	testBranches := func(t *testctx.T, repo *core.GitRepository) {
		t.Run("all branches", func(ctx context.Context, t *testctx.T) {
			branches, err := repo.Branches(ctx)
			require.NoError(t, err)
			require.Contains(t, branches, "main")
		})

		t.Run("branches pattern", func(ctx context.Context, t *testctx.T) {
			branches, err := repo.Branches(ctx, core.GitRepositoryBranchesOpts{
				Patterns: []string{"ma*"},
			})
			require.NoError(t, err)
			require.Contains(t, branches, "main")
		})
	}

	t.Run("remote", func(ctx context.Context, t *testctx.T) {
		git := core.NewQuery(c).Git("https://github.com/dagger/dagger.git")
		testTags(t, git)
		testBranches(t, git)
	})
	t.Run("remote (short)", func(ctx context.Context, t *testctx.T) {
		git := core.NewQuery(c).Git("github.com/dagger/dagger")
		testTags(t, git)
		testBranches(t, git)
	})

	localClone := core.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		WithWorkdir("/src").
		WithExec([]string{"git", "clone", "https://github.com/dagger/dagger", "."}).
		Directory(".")
	t.Run("local worktree", func(ctx context.Context, t *testctx.T) {
		git := localClone.AsGit()
		testTags(t, git)
		testBranches(t, git)
	})
	t.Run("local git", func(ctx context.Context, t *testctx.T) {
		git := localClone.Directory(".git").AsGit()
		testTags(t, git)
		testBranches(t, git)
	})
}

func (GitSuite) TestGitCheckedTags(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	requireGitTagsExist := func(ctx context.Context, t *testctx.T, git *core.GitRef) {
		ctr := core.NewQuery(c).Container().
			From("alpine").
			WithExec([]string{"apk", "add", "git"}).
			WithWorkdir("/src").
			WithMountedDirectory(".", git.Tree(core.GitRefTreeOpts{Depth: -1, IncludeTags: true}))

			// check tag existence
		out, err := ctr.WithExec([]string{"git", "tag", "-l"}).Stdout(ctx)
		require.NoError(t, err)
		lines := strings.Split(strings.TrimSpace(out), "\n")
		require.Contains(t, lines, "v0.11.8", "v0.11.8 was tagged on main")
		require.NotContains(t, lines, "v0.11.9", "v0.11.9 was tagged off a branch, so shouldn't appear")

		// make sure no dangling tmp refs exist
		// (internal impl detail, but good to check they don't leak out)
		out, err = ctr.WithExec([]string{"git", "ls-remote", "file:///src"}).Stdout(ctx)
		require.NoError(t, err)
		require.NotContains(t, out, "dagger.tmp")
	}

	runCheckedTags := func(t *testctx.T, git *core.GitRepository) {
		t.Run("branch", func(ctx context.Context, t *testctx.T) {
			requireGitTagsExist(ctx, t, git.Branch("main"))
		})

		t.Run("tag", func(ctx context.Context, t *testctx.T) {
			requireGitTagsExist(ctx, t, git.Tag("v0.12.0"))
		})

		t.Run("commit", func(ctx context.Context, t *testctx.T) {
			// v0.12.0 => 133917c6f9ce36d8cfdc595d9b7bd2c14cbc2c20
			requireGitTagsExist(ctx, t, git.Ref("133917c6f9ce36d8cfdc595d9b7bd2c14cbc2c20"))
		})

		t.Run("head", func(ctx context.Context, t *testctx.T) {
			requireGitTagsExist(ctx, t, git.Head())
		})
	}

	t.Run("remote default excludes tags", func(ctx context.Context, t *testctx.T) {
		// Use .git URL form so this assertion runs against an isolated shared bare remote cache key.
		ctr := core.NewQuery(c).Container().
			From("alpine").
			WithExec([]string{"apk", "add", "git"}).
			WithWorkdir("/src").
			WithMountedDirectory(".", core.NewQuery(c).Git("https://github.com/dagger/dagger.git").Branch("main").Tree(core.GitRefTreeOpts{Depth: -1}))

		out, err := ctr.WithExec([]string{"git", "tag", "-l"}).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "", strings.TrimSpace(out), "default tree checkout should not populate tag refs in .git")
	})

	t.Run("remote", func(ctx context.Context, t *testctx.T) {
		runCheckedTags(t, core.NewQuery(c).Git("https://github.com/dagger/dagger"))
	})
	t.Run("local", func(ctx context.Context, t *testctx.T) {
		localClone := core.NewQuery(c).Container().
			From(alpineImage).
			WithExec([]string{"apk", "add", "git"}).
			WithWorkdir("/src").
			WithExec([]string{"git", "clone", "https://github.com/dagger/dagger", "."}).
			Directory(".")
		runCheckedTags(t, localClone.AsGit())
	})
}

func (GitSuite) TestGitTagsSSH(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	repoURL := "git@gitlab.com:dagger-modules/private/test/more/dagger-test-modules-private.git"

	// Test fetching tags with SSH authentication
	t.Run("with SSH auth", func(ctx context.Context, t *testctx.T) {
		sockPath, cleanup := setupPrivateRepoSSHAgent(t)
		defer cleanup()

		tags, err := core.NewQuery(c).Git(repoURL, core.GitOpts{
			SSHAuthSocket: core.NewQuery(c).Host().UnixSocket(sockPath),
		}).Tags(ctx)
		require.NoError(t, err)
		require.Subset(t, tags, []string{"cool-sdk/v0.1", "v0.1.1"})
	})

	t.Run("without SSH auth", func(ctx context.Context, t *testctx.T) {
		_, err := core.NewQuery(c).Git(repoURL).Tags(ctx)
		require.Error(t, err)
		requireErrOut(t, err, "SSH URLs are not supported without an SSH socket")
	})
}

func (GitSuite) TestAuthProviders(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	// Test authentication for major Git providers using read-only PATs
	t.Run("GitHub auth", func(ctx context.Context, t *testctx.T) {
		// Base64-encoded read-only PAT for test repo
		pat := "Z2l0aHViX3BhdF8xMUFIUlpENFEwMEtMbWswNkJCV2RIX2MyM1psUWU2MzVTVFJ6YkhGdUg4QXNoR2hXN3hCZnFYSDA0YmllejhRZXdFNlpCVFRSUnBlRjdQRDI5Cg=="
		token, err := decodeAndTrimPAT(pat)
		require.NoError(t, err)

		_, err = core.NewQuery(c).Git("https://github.com/grouville/daggerverse-private.git", core.GitOpts{
			HTTPAuthToken: core.NewQuery(c).SetSecret("github_pat", token),
		}).
			Branch("main").
			Tree().
			File("LICENSE").
			Contents(ctx)
		require.NoError(t, err)
	})

	// t.Run("BitBucket auth", func(ctx context.Context, t *testctx.T) {
	// 	// Base64-encoded read-only PAT for test repo
	// 	pat := "QVRDVFQzeEZmR04wTHhxdWRtNVpjNFFIOE0xc3V0WWxHS2dfcjVTdVJxN0gwOVRrT0ZuUUViUDN4OURodldFQ3V1N1dzaTU5NkdBR2pIWTlhbVMzTEo5VE9OaFVFYlotUW5ZXzFmNnN3alRYRXJhUEJrcnI1NlpMLTdCeG4xMjdPYXpJRlFOMUF3VndLaWJDeW8wMm50U0JtYVA5MlRyUkMtUFN5a2sxQk4weXg1LUhjVXRqNmNVPTIwOEY2RThFCg=="
	// 	token, err := decodeAndTrimPAT(pat)
	// 	require.NoError(t, err)

	// 	_, err = core.NewQuery(c).Git("https://bitbucket.org/dagger-modules/private-modules-test.git", core.GitOpts{
	// 		HTTPAuthToken: core.NewQuery(c).SetSecret("bitbucket_pat", token),
	// 	}).
	// 		Branch("main").
	// 		Tree().
	// 		File("README.md").
	// 		Contents(ctx)
	// 	require.NoError(t, err)
	// })

	t.Run("GitLab auth", func(ctx context.Context, t *testctx.T) {
		tc := getVCSTestCase(t, "https://gitlab.com/dagger-modules/private/test/more/dagger-test-modules-private.git")

		_, err := core.NewQuery(c).Git(tc.gitTestRepoRef, core.GitOpts{
			HTTPAuthUsername: tc.httpAuthUsername,
			HTTPAuthToken:    core.NewQuery(c).SetSecret("gitlab_deploy_token", tc.token()),
		}).
			Branch("main").
			Tree().
			File("README.md").
			Contents(ctx)
		require.NoError(t, err)
	})

	// TODO: Implement Azure DevOps auth when PAT expiration is configurable
	// t.Run("Azure auth", func(ctx context.Context, t *testctx.T) {
	// 	_, err = core.NewQuery(c).Git("https://dev.azure.com/daggere2e/private/_git/dagger-test-modules").
	// 		Branch("main").
	// 		Tree().
	// 		File("README.md").
	// 		Contents(ctx)
	// 	require.NoError(t, err)
	// })

	t.Run("authentication error", func(ctx context.Context, t *testctx.T) {
		skipBitbucketWorkspaceDeactivated(t, "https://bitbucket.org/dagger-modules/private-modules-test.git")
		_, err := core.NewQuery(c).Git("https://bitbucket.org/dagger-modules/private-modules-test.git").
			Branch("main").
			Tree().
			File("README.md").
			Contents(ctx)
		require.Error(t, err)
		requireErrOut(t, err, "git error")
		requireErrOut(t, err, "authentication failed")
	})
}

// An ordinary gRPC server has no SDK listener or Dagger session.
type gitCredentialService struct {
	streams.UnimplementedGitHTTPAuthServer
	remote string
}

func (s gitCredentialService) GetGitCredential(_ context.Context, req *streams.GitCredentialRequest) (*streams.GitCredential, error) {
	if req.Url != s.remote {
		return nil, status.Error(codes.PermissionDenied, "unknown repository")
	}
	return &streams.GitCredential{Username: "app", Password: "foobar"}, nil
}

func (GitSuite) TestHTTPAuthProvider(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	dag := core.NewQuery(c)
	daemon, remote := gitServiceHTTPWithBranch(ctx, t, c, "", dag.Directory().WithNewFile("README.md", "private"), "main", "app", dag.SetSecret("target", "foobar"))
	serve := func(deny bool) *core.GitHTTPAuthProvider {
		listener, err := dag.SocketListener(ctx)
		require.NoError(t, err)
		srv, err := githttpauth.Serve(ctx, listener, func(_ context.Context, url string) (string, string, error) {
			if deny || url != remote {
				return "", "", errors.New("sensitive failure")
			}
			return "app", "foobar", nil
		}, githttpauth.WithClient(c))
		require.NoError(t, err)
		t.Cleanup(func() { srv.Close() })
		return dag.GitHTTPAuthProvider(listener.Socket())
	}
	opts := core.GitOpts{ExperimentalServiceHost: daemon, HTTPAuthProvider: serve(false)}
	contents, err := dag.Git(remote, opts).Branch("main").Tree().File("README.md").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "private", contents)
	path := filepath.Join(t.TempDir(), "auth.sock")
	ln, err := net.Listen("unix", path)
	require.NoError(t, err)
	server := grpc.NewServer()
	streams.RegisterGitHTTPAuthServer(server, gitCredentialService{remote: remote})
	defer server.Stop()
	go func() { _ = server.Serve(ln) }()
	opts.HTTPAuthProvider = dag.GitHTTPAuthProvider(dag.Host().UnixSocket(path))
	_, err = dag.Git(remote, opts).Branch("main").CommitSHA(ctx)
	require.NoError(t, err)

	opts.HTTPAuthProvider = serve(true)
	_, err = dag.Git(remote, opts).Branch("main").CommitSHA(ctx)
	require.ErrorContains(t, err, "credential lookup failed")
	require.NotContains(t, err.Error(), "sensitive failure")
	opts.HTTPAuthToken = dag.SetSecret("token", "foobar")
	_, err = dag.Git(remote, opts).ID(ctx)
	require.ErrorContains(t, err, "cannot be combined")
}

func (GitSuite) TestAuth(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	gitDaemon, repoURL := gitServiceHTTPWithBranch(ctx, t, c, "", core.NewQuery(c).Directory().WithNewFile("README.md", "Hello, world!"), "main", "", core.NewQuery(c).SetSecret("target", "foobar"))

	t.Run("no auth", func(ctx context.Context, t *testctx.T) {
		_, err := core.NewQuery(c).Git(repoURL, core.GitOpts{ExperimentalServiceHost: gitDaemon}).
			Branch("main").
			Tree().
			File("README.md").
			Contents(ctx)
		requireErrOut(t, err, "git error")
		requireErrOut(t, err, "authentication failed")
	})

	t.Run("incorrect auth", func(ctx context.Context, t *testctx.T) {
		_, err := core.NewQuery(c).Git(repoURL, core.GitOpts{
			ExperimentalServiceHost: gitDaemon,
			HTTPAuthToken:           core.NewQuery(c).SetSecret("token-wrong", "wrong"),
		}).
			Branch("main").
			Tree().
			File("README.md").
			Contents(ctx)
		requireErrOut(t, err, "git error")
		requireErrOut(t, err, "authentication failed")
	})

	t.Run("token auth", func(ctx context.Context, t *testctx.T) {
		dt, err := core.NewQuery(c).Git(repoURL, core.GitOpts{
			ExperimentalServiceHost: gitDaemon,
			HTTPAuthToken:           core.NewQuery(c).SetSecret("token", "foobar"),
		}).
			Branch("main").
			Tree().
			File("README.md").
			Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "Hello, world!", dt)
	})

	t.Run("header auth", func(ctx context.Context, t *testctx.T) {
		dt, err := core.NewQuery(c).Git(repoURL, core.GitOpts{
			ExperimentalServiceHost: gitDaemon,
			HTTPAuthHeader:          core.NewQuery(c).SetSecret("header", "basic "+base64.StdEncoding.EncodeToString([]byte("x-access-token:foobar"))),
		}).
			Branch("main").
			Tree().
			File("README.md").
			Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "Hello, world!", dt)
	})
}

func (GitSuite) TestAuthUsername(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	gitDaemonCustom, repoURLCustom := gitServiceHTTPWithBranch(ctx, t, c, "", core.NewQuery(c).Directory().WithNewFile("README.md", "Hello, custom user!"), "main",
		"customuser", core.NewQuery(c).SetSecret("custom-pass", "secretpass"))

	t.Run("custom username with token", func(ctx context.Context, t *testctx.T) {
		git := core.NewQuery(c).Git(repoURLCustom, core.GitOpts{
			ExperimentalServiceHost: gitDaemonCustom,
			HTTPAuthToken:           core.NewQuery(c).SetSecret("custom-token", "secretpass"),
			HTTPAuthUsername:        "customuser",
		})

		dt, err := git.
			Branch("main").
			Tree().
			File("README.md").
			Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "Hello, custom user!", dt)
	})

	t.Run("wrong username with correct token", func(ctx context.Context, t *testctx.T) {
		_, err := core.NewQuery(c).Git(repoURLCustom, core.GitOpts{
			ExperimentalServiceHost: gitDaemonCustom,
			HTTPAuthToken:           core.NewQuery(c).SetSecret("wrong-token", "secretpass"),
			HTTPAuthUsername:        "wronguser",
		}).
			Branch("main").
			Tree().
			File("README.md").
			Contents(ctx)
		requireErrOut(t, err, "git error")
		requireErrOut(t, err, "authentication failed")
	})

	gitDaemonDefault, repoURLDefault := gitServiceHTTPWithBranch(ctx, t, c, "", core.NewQuery(c).Directory().WithNewFile("README.md", "Hello, default user!"), "main",
		"", core.NewQuery(c).SetSecret("default-pass", "foobar"))

	t.Run("default username (x-access-token)", func(ctx context.Context, t *testctx.T) {
		dt, err := core.NewQuery(c).Git(repoURLDefault, core.GitOpts{
			ExperimentalServiceHost: gitDaemonDefault,
			HTTPAuthToken:           core.NewQuery(c).SetSecret("default-token", "foobar"),
			// No HTTPAuthUsername specified - should use default
		}).
			Branch("main").
			Tree().
			File("README.md").
			Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "Hello, default user!", dt)
	})
}

func (GitSuite) TestAuthClient(ctx context.Context, t *testctx.T) {
	username := "git"
	password := "secretpass"

	t.Run("loads username and password from client", func(ctx context.Context, t *testctx.T) {
		hostname := "my-git-repo" + rand.Text()

		gitConfigPath := path.Join(t.TempDir(), "git-config")
		err := os.WriteFile(gitConfigPath, []byte(makeGitCredentials("http://"+hostname, username, password)), 0o600)
		require.NoError(t, err)

		c := connect(ctx, t, dagger.WithEnvironmentVariable("GIT_CONFIG_GLOBAL", gitConfigPath))

		gitService, gitServiceURL := gitServiceHTTPWithBranch(ctx, t, c, hostname, core.NewQuery(c).Directory().WithNewFile("README.md", "Hello, user!"), "main",
			username, core.NewQuery(c).SetSecret("secret"+rand.Text(), password),
		)

		dt, err := core.NewQuery(c).Git(gitServiceURL, core.GitOpts{
			ExperimentalServiceHost: gitService,
		}).
			Branch("main").
			Tree().
			File("README.md").
			Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "Hello, user!", dt)
	})

	t.Run("incorrect username fails", func(ctx context.Context, t *testctx.T) {
		hostname := "my-git-repo" + rand.Text()

		gitConfigPath := path.Join(t.TempDir(), "git-config")
		err := os.WriteFile(gitConfigPath, []byte(makeGitCredentials("http://"+hostname, username, password)), 0o600)
		require.NoError(t, err)

		c := connect(ctx, t, dagger.WithEnvironmentVariable("GIT_CONFIG_GLOBAL", gitConfigPath))

		gitService, gitServiceURL := gitServiceHTTPWithBranch(ctx, t, c, hostname, core.NewQuery(c).Directory().WithNewFile("README.md", "Hello, bad username!"), "main",
			username+"XXX", core.NewQuery(c).SetSecret("secret"+rand.Text(), password),
		)

		_, err = core.NewQuery(c).Git(gitServiceURL, core.GitOpts{
			ExperimentalServiceHost: gitService,
		}).
			Branch("main").
			Tree().
			File("README.md").
			Contents(ctx)
		requireErrOut(t, err, "git error")
		requireErrOut(t, err, "authentication failed")
	})

	t.Run("incorrect password fails", func(ctx context.Context, t *testctx.T) {
		hostname := "my-git-repo" + rand.Text()

		gitConfigPath := path.Join(t.TempDir(), "git-config")
		err := os.WriteFile(gitConfigPath, []byte(makeGitCredentials("http://"+hostname, username, password)), 0o600)
		require.NoError(t, err)

		c := connect(ctx, t, dagger.WithEnvironmentVariable("GIT_CONFIG_GLOBAL", gitConfigPath))

		gitService, gitServiceURL := gitServiceHTTPWithBranch(ctx, t, c, hostname, core.NewQuery(c).Directory().WithNewFile("README.md", "Hello, bad password!"), "main",
			username, core.NewQuery(c).SetSecret("secret"+rand.Text(), password+"XXX"),
		)

		_, err = core.NewQuery(c).Git(gitServiceURL, core.GitOpts{
			ExperimentalServiceHost: gitService,
		}).
			Branch("main").
			Tree().
			File("README.md").
			Contents(ctx)
		requireErrOut(t, err, "git error")
		requireErrOut(t, err, "authentication failed")
	})
}

func (GitSuite) TestSubmoduleAuth(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	t.Cleanup(func() { _ = c.Close() })

	password := "test-token-" + rand.Text()
	authToken := core.NewQuery(c).SetSecret("submodule-test-token", password)

	submoduleContent := core.NewQuery(c).Directory().WithNewFile("submodule.txt", "This is the submodule content")
	parentContent := core.NewQuery(c).Directory().WithNewFile("parent.txt", "This is the parent content")

	// Create bare parent + submodule repos in /srv
	// Git dance below is necessary: https://github.com/dagger/dagger/pull/10855#discussion_r2264174757
	gitReposCtr := core.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		With(gitUserConfig).
		WithExec([]string{"sh", "-lc", "mkdir -p /srv && git init --bare /srv/submodule.git && git init --bare /srv/parent.git"}).
		WithDirectory("/tmp/sub", submoduleContent).
		WithExec([]string{"sh", "-lc", `
set -eux
cd /tmp/sub
git init
git add .
git commit -m 'Initial submodule commit'
git remote add origin file:///srv/submodule.git
git push -u origin main
`}).
		WithDirectory("/tmp/parent", parentContent).
		WithExec([]string{"sh", "-lc", `
set -eux
cd /tmp/parent
git init
git add .
git commit -m 'Initial parent commit'
git -c protocol.file.allow=always submodule add file:///srv/submodule.git sub
git commit -m 'Add submodule (absolute url to fetch)'
git config -f .gitmodules submodule.sub.url ../submodule.git
git add .gitmodules
git commit -m 'Make submodule URL relative'
git remote add origin file:///srv/parent.git
git push -u origin main
# dumb HTTP needs server-info
git --git-dir=/srv/submodule.git update-server-info
git --git-dir=/srv/parent.git    update-server-info
`})

	gitReposDir := gitReposCtr.Directory("/srv")

	t.Run("smart-http", func(ctx context.Context, t *testctx.T) {
		gitSrv, base := gitSmartHTTPServiceDirAuth(ctx, t, c, "", gitReposDir, "", authToken)
		parentURL := base + "/parent.git"
		t.Run("provider checks the submodule URL", func(ctx context.Context, t *testctx.T) {
			q := core.NewQuery(c)
			listener, err := q.SocketListener(ctx)
			require.NoError(t, err)
			requested := make(chan struct{}, 1)
			server, err := githttpauth.Serve(ctx, listener, func(_ context.Context, remote string) (string, string, error) {
				switch remote {
				case parentURL:
				case base + "/submodule.git":
					select {
					case requested <- struct{}{}:
					default:
					}
				default:
					return "", "", errors.New("unknown repository")
				}
				return "x-access-token", password, nil
			}, githttpauth.WithClient(c))
			require.NoError(t, err)
			defer server.Close()
			tree := q.Git(parentURL, core.GitOpts{ExperimentalServiceHost: gitSrv, HTTPAuthProvider: q.GitHTTPAuthProvider(listener.Socket())}).Branch("main").Tree()
			contents, err := tree.File("sub/submodule.txt").Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, "This is the submodule content", contents)
			require.NotEmpty(t, requested)
		})

		t.Run("with auth", func(ctx context.Context, t *testctx.T) {
			tree := core.NewQuery(c).Git(parentURL, core.GitOpts{
				ExperimentalServiceHost: gitSrv,
				HTTPAuthToken:           authToken,
			}).Branch("main").Tree()

			txt, err := tree.File("parent.txt").Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, "This is the parent content", txt)

			sub, err := tree.File("sub/submodule.txt").Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, "This is the submodule content", sub)
		})

		t.Run("without auth fails", func(ctx context.Context, t *testctx.T) {
			_, err := core.NewQuery(c).Git(parentURL, core.GitOpts{
				ExperimentalServiceHost: gitSrv,
			}).Branch("main").Tree().File("parent.txt").Contents(ctx)
			require.Error(t, err)
			requireErrOut(t, err, "git error")
			requireErrOut(t, err, "authentication failed")
		})
	})

	t.Run("dumb-http", func(ctx context.Context, t *testctx.T) {
		httpSrv, base := httpServiceDirAuth(ctx, t, c, "", gitReposDir, "x-access-token", authToken)
		parentURL := base + "/parent.git"

		t.Run("with auth fallback", func(ctx context.Context, t *testctx.T) {
			tree := core.NewQuery(c).Git(parentURL, core.GitOpts{
				ExperimentalServiceHost: httpSrv,
				HTTPAuthToken:           authToken,
			}).Branch("main").Tree()

			txt, err := tree.File("parent.txt").Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, "This is the parent content", txt)

			sub, err := tree.File("sub/submodule.txt").Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, "This is the submodule content", sub)
		})

		t.Run("without auth fails", func(ctx context.Context, t *testctx.T) {
			_, err := core.NewQuery(c).Git(parentURL, core.GitOpts{
				ExperimentalServiceHost: httpSrv,
			}).Branch("main").Tree().File("parent.txt").Contents(ctx)
			require.Error(t, err)
			requireErrOut(t, err, "git error")
			requireErrOut(t, err, "authentication failed")
		})
	})
}

func (GitSuite) TestRemoteUpdates(ctx context.Context, t *testctx.T) {
	// test case for dagger/dagger#9405, where upstream changes between fetches

	c := connect(ctx, t)

	svc, url := gitService(ctx, t, c, core.NewQuery(c).Directory().WithNewFile("README.md", "Hello "+rand.Text()))

	svc, err := svc.Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := svc.Stop(ctx)
		require.NoError(t, err)
	})

	ctr := core.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		With(gitUserConfig).
		WithWorkdir("/src").
		WithExec([]string{"git", "clone", url, "."}).
		WithExec([]string{"sh", "-c", `touch xyz && git add xyz && git commit -m "xyz" && git tag v1.0 && git push origin main && git push origin v1.0`})
	commit, err := ctr.WithExec([]string{"git", "rev-parse", "HEAD"}).Stdout(ctx)
	require.NoError(t, err)
	commit = strings.TrimSpace(commit)

	ref := core.NewQuery(c).Git(url).Commit(commit)
	entries, err := ref.Tree().Entries(ctx)
	require.NoError(t, err)
	require.Contains(t, entries, "xyz")

	ctr = ctr.
		WithExec([]string{"sh", "-c", `touch abc && git add abc && git commit -m "abc" && git tag -d v1.0 && git tag v1.0 && git push origin main && git push -f origin v1.0`})
	commit, err = ctr.WithExec([]string{"git", "rev-parse", "HEAD"}).Stdout(ctx)
	require.NoError(t, err)
	commit = strings.TrimSpace(commit)

	// in the original case, this failed, because we failed to update our tags
	ref = core.NewQuery(c).Git(url).Commit(commit)
	entries, err = ref.Tree().Entries(ctx)
	require.NoError(t, err)
	require.Contains(t, entries, "abc")
}

func (GitSuite) TestRemoteUpdatesFrozenTag(ctx context.Context, t *testctx.T) {
	// similar to above, upstream changes between fetches, but we check that
	// the tag gets *resolved* and doesn't get updated

	c := connect(ctx, t)

	svc, url := gitService(ctx, t, c, core.NewQuery(c).Directory().WithNewFile("README.md", "Hello "+rand.Text()))

	svc, err := svc.Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := svc.Stop(ctx)
		require.NoError(t, err)
	})

	ctr := core.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		With(gitUserConfig).
		WithWorkdir("/src").
		WithExec([]string{"git", "clone", url, "."}).
		WithExec([]string{"sh", "-c", `touch xyz && git add xyz && git commit -m "xyz" && git tag v1.0 && git push origin main && git push origin v1.0`})
	commit, err := ctr.WithExec([]string{"git", "rev-parse", "HEAD"}).Stdout(ctx)
	require.NoError(t, err)
	commit = strings.TrimSpace(commit)

	// resolve the commit now (by syncing it), but don't clone it
	ref := core.NewQuery(c).Git(url).Tag("v1.0")
	result, err := ref.CommitSHA(ctx)
	require.NoError(t, err)
	require.Equal(t, commit, result)

	// modify the upstream
	ctr = ctr.WithExec([]string{"sh", "-c", `touch abc && git add abc && git commit -m "abc" && git tag -d v1.0 && git tag v1.0 && git push origin main && git push -f origin v1.0`})
	_, err = ctr.Sync(ctx)
	require.NoError(t, err)

	// now check that the checkout is for the original commit
	entries, err := ref.Tree().Entries(ctx)
	require.NoError(t, err)
	require.Contains(t, entries, "xyz")
	require.NotContains(t, entries, "abc")

	head, err := ref.Tree().File(".git/HEAD").Contents(ctx)
	require.NoError(t, err)
	require.Contains(t, commit, strings.TrimSpace(head))
}

// noLock asks a lookup to resolve the ref live, so a remote that moves
// mid-session is seen by the next noLock lookup, rather than answered from
// the session's first resolution. Lookups without noLock keep today's
// behavior: a lookup the client already made returns its earlier result.
func (GitSuite) TestRemoteUpdatesNoLock(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	svc, url := gitService(ctx, t, c, core.NewQuery(c).Directory().WithNewFile("README.md", "Hello "+rand.Text()))
	svc, err := svc.Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := svc.Stop(ctx)
		require.NoError(t, err)
	})

	ctr := core.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		With(gitUserConfig).
		WithWorkdir("/src").
		WithExec([]string{"git", "clone", url, "."})
	revParse := func(ctr *core.Container) string {
		t.Helper()
		out, err := ctr.WithExec([]string{"git", "rev-parse", "HEAD"}).Stdout(ctx)
		require.NoError(t, err)
		return strings.TrimSpace(out)
	}
	push := func(name string) string {
		t.Helper()
		ctr = ctr.WithExec([]string{"sh", "-c", "touch " + name + " && git add " + name + ` && git commit -m "` + name + `" && git push origin main`})
		return revParse(ctr)
	}
	commitOf := func(ref *core.GitRef) string {
		t.Helper()
		sha, err := ref.CommitSHA(ctx)
		require.NoError(t, err)
		return sha
	}
	repo := func() *core.GitRepository { return core.NewQuery(c).Git(url) }
	liveRef := func() string {
		return commitOf(repo().Ref("main", core.GitRepositoryRefOpts{NoLock: true}))
	}
	liveAddress := func() string {
		return commitOf(core.NewQuery(c).Address(url + "#main").GitRef(core.AddressGitRefOpts{NoLock: true}))
	}

	initial := revParse(ctr)
	require.Equal(t, initial, liveRef())
	require.Equal(t, initial, liveAddress())
	// A plain lookup in the same session agrees with the live one.
	require.Equal(t, initial, commitOf(repo().Ref("main")))

	second := push("second")
	require.NotEqual(t, initial, second)
	require.Equal(t, second, liveRef(), "a noLock ref lookup must list the remote again")
	require.Equal(t, second, liveAddress(), "a noLock address lookup must list the remote again")

	// A plain lookup the client already made is answered from its cache, as
	// before: plain lookups are stable for the session.
	require.Equal(t, initial, commitOf(repo().Ref("main")))
	// A plain lookup the client has not made yet resolves from the session's
	// listing, which the live lookup refreshed.
	require.Equal(t, second, commitOf(repo().Branch("main")))

	third := push("third")
	require.Equal(t, third, liveAddress())
	require.Equal(t, third, liveRef())
	require.Equal(t, initial, commitOf(repo().Ref("main")))
	require.Equal(t, second, commitOf(repo().Branch("main")))
}

func (GitSuite) TestServiceStableDigest(ctx context.Context, t *testctx.T) {
	content := rand.Text()
	hostname := func(c *dagger.Client) string {
		svc, url := gitService(ctx, t, c, core.NewQuery(c).Directory().WithNewFile("content", content))

		hn, err := core.NewQuery(c).Container().
			From(alpineImage).
			WithMountedDirectory("/repo", core.NewQuery(c).Git(url, core.GitOpts{
				ExperimentalServiceHost: svc,
			}).Branch("main").Tree()).
			WithDefaultArgs([]string{"sleep"}).
			AsService().
			Hostname(ctx)
		require.NoError(t, err)
		return hn
	}

	c1 := connect(ctx, t)
	c2 := connect(ctx, t)
	require.Equal(t, hostname(c1), hostname(c2))
}

func (GitSuite) TestShortSHAResolution(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	t.Run("local repository", func(ctx context.Context, t *testctx.T) {
		ctr := core.NewQuery(c).Container().
			From(alpineImage).
			WithExec([]string{"apk", "add", "git"}).
			With(gitUserConfig).
			WithWorkdir("/src").
			WithExec([]string{"git", "init"}).
			WithExec([]string{"sh", "-c", `echo one > file && git add file && git commit -m "one" && echo two > file && git commit -am "two"`})

		// an older commit: not the tip of any ref, so only object-database
		// resolution can find it
		oldCommit, err := ctr.WithExec([]string{"git", "rev-parse", "HEAD~"}).Stdout(ctx)
		require.NoError(t, err)
		oldCommit = strings.TrimSpace(oldCommit)

		git := ctr.Directory(".").AsGit()

		// ref() expands an abbreviated SHA to the full commit
		resolved, err := git.Ref(oldCommit[:7]).CommitSHA(ctx)
		require.NoError(t, err)
		require.Equal(t, oldCommit, resolved)

		// commit() accepts an abbreviated SHA too
		sha, err := git.Commit(oldCommit[:7]).SHA(ctx)
		require.NoError(t, err)
		require.Equal(t, oldCommit, sha)

		// a ref whose name looks like a hex prefix wins over prefix expansion
		branchCtr := ctr.WithExec([]string{"git", "branch", oldCommit[:7]})
		headCommit, err := branchCtr.WithExec([]string{"git", "rev-parse", "HEAD"}).Stdout(ctx)
		require.NoError(t, err)
		headCommit = strings.TrimSpace(headCommit)
		resolved, err = branchCtr.Directory(".").AsGit().Ref(oldCommit[:7]).CommitSHA(ctx)
		require.NoError(t, err)
		require.Equal(t, headCommit, resolved)

		// a prefix that matches nothing errors
		_, err = git.Ref("deadbeefdead").CommitSHA(ctx)
		require.Error(t, err)
	})

	t.Run("remote repository", func(ctx context.Context, t *testctx.T) {
		// main: root - a - b; tag v1 and a pull request head reach commits
		// no branch does; a deleted branch leaves one no ref reaches.
		served := core.NewQuery(c).Container().
			From(alpineImage).
			WithExec([]string{"apk", "add", "git", "git-daemon"}).
			With(gitUserConfig).
			WithWorkdir("/work").
			WithExec([]string{"sh", "-c", `set -e
git init -q -b main
echo ` + rand.Text() + ` > f && git add f && git commit -qm root
echo a > f && git commit -qam a
echo b > f && git commit -qam b
git checkout -q --orphan tagged && echo t > f && git add f && git commit -qm tagged && git tag v1
git checkout -q --orphan pull && echo p > f && git add f && git commit -qm pull
git checkout -q --orphan gone && echo g > f && git add f && git commit -qm gone
git checkout -q main
for r in main~1 v1 pull gone; do git rev-parse "$r"; done > /shas
git clone -q --bare . /srv/repo.git
git -C /srv/repo.git update-ref refs/pull/1/head pull
git -C /srv/repo.git branch -D tagged pull gone
`})
		shas, err := served.File("/shas").Contents(ctx)
		require.NoError(t, err)
		var mainCommit, tagged, pull, gone string
		_, err = fmt.Sscan(shas, &mainCommit, &tagged, &pull, &gone)
		require.NoError(t, err)

		svc := served.
			WithExposedPort(9418).
			WithDefaultArgs([]string{"git", "daemon", "--export-all", "--base-path=/srv"}).
			AsService()
		host, err := svc.Hostname(ctx)
		require.NoError(t, err)
		repo := core.NewQuery(c).Git("git://"+host+"/repo.git", core.GitOpts{ExperimentalServiceHost: svc})

		// Nothing is fetched yet, and the commit is no ref's tip: the
		// remote's branches are fetched to expand the prefix.
		resolved, err := repo.Ref(mainCommit[:7]).CommitSHA(ctx)
		require.NoError(t, err)
		require.Equal(t, mainCommit, resolved)

		// tags are fetched along with branches
		sha, err := repo.Commit(tagged[:8]).SHA(ctx)
		require.NoError(t, err)
		require.Equal(t, tagged, sha)

		// then every other ref the remote advertises
		resolved, err = repo.Ref(pull[:7]).CommitSHA(ctx)
		require.NoError(t, err)
		require.Equal(t, pull, resolved)

		// a commit no advertised ref reaches cannot be found by prefix
		_, err = repo.Ref(gone[:10]).CommitSHA(ctx)
		requireErrOut(t, err, "no commit matches short SHA")
	})
}

func (GitSuite) TestRefRevisionSuffixes(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	// root - a - b ------ merge - head   (main)
	//         \          /
	//          side1 - side2              (side)
	ctr := core.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		With(gitUserConfig).
		WithWorkdir("/src").
		WithExec([]string{"sh", "-c", `set -e
git init -q -b main
echo ` + rand.Text() + ` > f && git add f && git commit -qm root
echo a > f && git commit -qam a
git checkout -qb side
echo 1 > s && git add s && git commit -qm side1
echo 2 > s && git commit -qam side2
git checkout -q main
echo b > f && git commit -qam b
git merge -q --no-ff -m merge side
echo head > f && git commit -qam head
`})

	exprs := []string{
		"HEAD~0", "HEAD^0", "HEAD~", "HEAD~1", "HEAD~3", "HEAD~4",
		"HEAD^", "HEAD^^", "HEAD^^2", "HEAD~1^2~1",
		"main~2", "side~2", "refs/heads/side^",
	}
	out, err := ctr.WithExec(append([]string{"git", "rev-parse"}, exprs...)).Stdout(ctx)
	require.NoError(t, err)
	want := strings.Fields(out)
	require.Len(t, want, len(exprs))
	short, err := ctr.WithExec([]string{"git", "rev-parse", "--short=7", "HEAD"}).Stdout(ctx)
	require.NoError(t, err)
	short = strings.TrimSpace(short)
	shortWant, err := ctr.WithExec([]string{"git", "rev-parse", "HEAD~2"}).Stdout(ctx)
	require.NoError(t, err)
	shortWant = strings.TrimSpace(shortWant)

	check := func(ctx context.Context, t *testctx.T, repo *core.GitRepository) {
		for i, expr := range exprs {
			ref := repo.Ref(expr)
			sha, err := ref.CommitSHA(ctx)
			require.NoError(t, err, expr)
			require.Equal(t, want[i], sha, expr)
			name, err := ref.Name(ctx)
			require.NoError(t, err, expr)
			require.Equal(t, sha, name, "%s resolves to a detached ref", expr)
		}

		// an abbreviated SHA base, expanded like ref(name: <prefix>)
		sha, err := repo.Ref(short + "~2").CommitSHA(ctx)
		require.NoError(t, err)
		require.Equal(t, shortWant, sha)

		// the walked commit checks out like any other
		contents, err := repo.Ref("HEAD~1^2").Tree().File("s").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "2\n", contents)

		_, err = repo.Ref("HEAD~5").CommitSHA(ctx)
		requireErrOut(t, err, `resolve "HEAD~5": HEAD~4`)
		requireErrOut(t, err, "is a root commit")

		_, err = repo.Ref("HEAD^2").CommitSHA(ctx)
		requireErrOut(t, err, `resolve "HEAD^2": HEAD`)
		requireErrOut(t, err, "has 1 parent(s), cannot select parent 2")

		_, err = repo.Ref("HEAD~x").CommitSHA(ctx)
		requireErrOut(t, err, `invalid revision "HEAD~x"`)

		_, err = repo.Ref("HEAD^{tree}").CommitSHA(ctx)
		requireErrOut(t, err, "^{...} peeling is not supported")
		requireErrOut(t, err, "supported forms are")
	}

	t.Run("local repository", func(ctx context.Context, t *testctx.T) {
		check(ctx, t, ctr.Directory(".").AsGit())
	})

	t.Run("remote repository", func(ctx context.Context, t *testctx.T) {
		svc, url := gitService(ctx, t, c, ctr.Directory("."))
		check(ctx, t, core.NewQuery(c).Git(url, core.GitOpts{ExperimentalServiceHost: svc}))
	})
}

func (GitSuite) TestGitLatest(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	ctr := core.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		With(gitUserConfig).
		WithWorkdir("/src").
		WithExec([]string{"git", "init"}).
		WithExec([]string{"sh", "-c", `touch xyz && git add xyz && git commit -m "xyz" && git tag 2.0 && touch abc && git add abc && git commit -m "abc" && git tag v1.0`})
	latestCommit, err := ctr.WithExec([]string{"git", "rev-parse", "HEAD~"}).Stdout(ctx)
	require.NoError(t, err)
	latestCommit = strings.TrimSpace(latestCommit)

	git := ctr.Directory(".").AsGit()

	latest := git.Latest()
	ref, err := latest.Name(ctx)
	require.NoError(t, err)
	require.Equal(t, "refs/tags/2.0", ref)
	commit, err := latest.CommitSHA(ctx)
	require.NoError(t, err)
	require.Equal(t, latestCommit, commit)
}

func (GitSuite) TestGitLatestFallsBackToHead(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	ctr := core.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		With(gitUserConfig).
		WithWorkdir("/src").
		WithExec([]string{"git", "init"}).
		WithExec([]string{"sh", "-c", `touch file && git add file && git commit -m "initial"`})

	headRef, err := ctr.WithExec([]string{"git", "symbolic-ref", "HEAD"}).Stdout(ctx)
	require.NoError(t, err)
	headRef = strings.TrimSpace(headRef)

	headCommit, err := ctr.WithExec([]string{"git", "rev-parse", "HEAD"}).Stdout(ctx)
	require.NoError(t, err)
	headCommit = strings.TrimSpace(headCommit)

	latest := ctr.Directory(".").AsGit().Latest()
	ref, err := latest.Name(ctx)
	require.NoError(t, err)
	require.Equal(t, headRef, ref)

	commit, err := latest.CommitSHA(ctx)
	require.NoError(t, err)
	require.Equal(t, headCommit, commit)
}

func (GitSuite) TestGitCommitReleaseTags(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	ctr := core.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		With(gitUserConfig).
		WithWorkdir("/src").
		WithExec([]string{"git", "init"}).
		WithExec([]string{"sh", "-c", `
			echo base > file && git add file && git commit -m base && git tag v1.0.0 &&
			echo stable > file && git add file && git commit -m stable && git tag v2.0.0 &&
			echo rc > file && git add file && git commit -m rc && git tag v2.1.0-rc.1 &&
			echo next > file && git add file && git commit -m next
		`})

	stableSHA, err := ctr.WithExec([]string{"git", "rev-parse", "v2.0.0^{commit}"}).Stdout(ctx)
	require.NoError(t, err)
	stableSHA = strings.TrimSpace(stableSHA)
	rcSHA, err := ctr.WithExec([]string{"git", "rev-parse", "v2.1.0-rc.1^{commit}"}).Stdout(ctx)
	require.NoError(t, err)
	rcSHA = strings.TrimSpace(rcSHA)

	git := ctr.Directory(".").AsGit()

	untaggedRef, err := git.Head().TargetCommit().ReleaseTag(ctx)
	require.NoError(t, err)
	require.Nil(t, untaggedRef)

	ancestorStableRef, err := git.Head().TargetCommit().AncestorReleaseTag(ctx)
	require.NoError(t, err)
	require.NotNil(t, ancestorStableRef)
	ancestorStable, err := ancestorStableRef.Name(ctx)
	require.NoError(t, err)
	require.Equal(t, "refs/tags/v2.0.0", ancestorStable)

	ancestorPreReleaseRef, err := git.Head().TargetCommit().AncestorReleaseTag(ctx,
		core.GitCommitAncestorReleaseTagOpts{IncludePreRelease: true})
	require.NoError(t, err)
	require.NotNil(t, ancestorPreReleaseRef)
	ancestorPreRelease, err := ancestorPreReleaseRef.Name(ctx)
	require.NoError(t, err)
	require.Equal(t, "refs/tags/v2.1.0-rc.1", ancestorPreRelease)

	directStableRef, err := git.Commit(stableSHA).ReleaseTag(ctx)
	require.NoError(t, err)
	require.NotNil(t, directStableRef)
	directStable, err := directStableRef.Name(ctx)
	require.NoError(t, err)
	require.Equal(t, "refs/tags/v2.0.0", directStable)

	directPreReleaseRef, err := git.Commit(rcSHA).ReleaseTag(ctx,
		core.GitCommitReleaseTagOpts{IncludePreRelease: true})
	require.NoError(t, err)
	require.NotNil(t, directPreReleaseRef)
	directPreRelease, err := directPreReleaseRef.Name(ctx)
	require.NoError(t, err)
	require.Equal(t, "refs/tags/v2.1.0-rc.1", directPreRelease)

	// an unreachable fetch remote must not break the lookup; local tags
	// still answer it
	unreachable := ctr.
		WithExec([]string{"git", "remote", "add", "origin", "https://invalid.invalid/repo.git"}).
		Directory(".").AsGit()
	offlineStableRef, err := unreachable.Head().TargetCommit().AncestorReleaseTag(ctx)
	require.NoError(t, err)
	require.NotNil(t, offlineStableRef)
	offlineStable, err := offlineStableRef.Name(ctx)
	require.NoError(t, err)
	require.Equal(t, "refs/tags/v2.0.0", offlineStable)
}

func (GitSuite) TestGitCommitReleaseTagFreshness(ctx context.Context, t *testctx.T) {
	// A commit is immutable, but its tags aren't, so a later session must not
	// be answered from an earlier session's cached tag lookup.
	const hostname = "git-release-tag-freshness"
	repoURL := "git://" + hostname + "/repo.git"

	// serves the same repo, at the same URL, with the given tags added
	serve := func(ctx context.Context, t *testctx.T, c *dagger.Client, tags ...string) {
		t.Helper()
		serveGitDaemon(ctx, t, c, hostname, taggedRepoScript(tags...))
	}

	lookup := func(ctx context.Context, t *testctx.T, c *dagger.Client) (sha string, advertised []string, tag string) {
		t.Helper()

		repo := core.NewQuery(c).Git(repoURL)
		advertised, err := repo.Tags(ctx)
		require.NoError(t, err)
		commit := repo.Head().TargetCommit()
		sha, err = commit.SHA(ctx)
		require.NoError(t, err)
		tagRef, err := commit.ReleaseTag(ctx)
		require.NoError(t, err)
		require.NotNil(t, tagRef)
		tag, err = tagRef.Name(ctx)
		require.NoError(t, err)
		return sha, advertised, tag
	}

	c1 := connect(ctx, t)
	serve(ctx, t, c1, "v1.0.0")
	sha1, advertised1, tag1 := lookup(ctx, t, c1)
	require.Equal(t, []string{"v1.0.0"}, advertised1)
	require.Equal(t, "refs/tags/v1.0.0", tag1)
	require.NoError(t, c1.Close())

	// same URL, same commit, but the remote now advertises a newer tag
	c2 := connect(ctx, t)
	serve(ctx, t, c2, "v1.0.0", "v2.0.0")
	sha2, advertised2, tag2 := lookup(ctx, t, c2)
	require.Equal(t, sha1, sha2, "both sessions must resolve the same commit")
	require.Equal(t, []string{"v1.0.0", "v2.0.0"}, advertised2)
	require.Equal(t, "refs/tags/v2.0.0", tag2)
}

// serveGitDaemon starts a git daemon at hostname serving /root/srv/repo.git,
// built by running setup inside a fresh `git init` at /src. Dates are pinned
// so serving the same script again yields the same commit SHAs, whether or not
// the setup exec is a cache hit.
func serveGitDaemon(ctx context.Context, t *testctx.T, c *dagger.Client, hostname, setup string) {
	t.Helper()
	_, err := core.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"apk", "add", "git", "git-daemon"}).
		With(gitUserConfig).
		WithEnvVariable("GIT_AUTHOR_DATE", "2020-01-01T00:00:00Z").
		WithEnvVariable("GIT_COMMITTER_DATE", "2020-01-01T00:00:00Z").
		WithWorkdir("/src").
		WithExec([]string{"sh", "-c", "git init && " + setup}).
		WithExec([]string{"git", "clone", "--bare", "/src", "/root/srv/repo.git"}).
		WithExposedPort(9418).
		WithDefaultArgs([]string{"git", "daemon", "--verbose", "--export-all", "--base-path=/root/srv"}).
		AsService().
		WithHostname(hostname).
		Start(ctx)
	require.NoError(t, err)
}

// taggedRepoScript makes one commit on main and tags it with each tag.
func taggedRepoScript(tags ...string) string {
	script := "echo content > README.md && git add -A && git commit -m init"
	for _, tag := range tags {
		script += " && git tag " + tag + " main"
	}
	return script
}

// The repository result behind Query.git is shared across sessions, and
// results stay alive while any session holds them. A session that is still
// open must not pin what a later session sees: tags and branches are listed
// once per session, against that session's remote.
func (GitSuite) TestGitTagsFreshnessWithOpenSession(ctx context.Context, t *testctx.T) {
	const hostname = "git-tags-open-session"
	repoURL := "git://" + hostname + "/repo.git"

	c1 := connect(ctx, t)
	serveGitDaemon(ctx, t, c1, hostname, taggedRepoScript("v1.0.0"))
	tags1, err := core.NewQuery(c1).Git(repoURL).Tags(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"v1.0.0"}, tags1)
	branches1, err := core.NewQuery(c1).Git(repoURL).Branches(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"main"}, branches1)

	// c1 stays open, still holding its results, while a second session asks
	// the same URL, which now advertises more refs.
	c2 := connect(ctx, t)
	serveGitDaemon(ctx, t, c2, hostname, taggedRepoScript("v1.0.0", "v2.0.0")+" && git branch feature")
	tags2, err := core.NewQuery(c2).Git(repoURL).Tags(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"v1.0.0", "v2.0.0"}, tags2)
	branches2, err := core.NewQuery(c2).Git(repoURL).Branches(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"feature", "main"}, branches2)

	// The first session keeps the answer it already resolved.
	tags1Again, err := core.NewQuery(c1).Git(repoURL).Tags(ctx)
	require.NoError(t, err)
	require.Equal(t, tags1, tags1Again)
}

// A bundle is persisted and its repository is shared across sessions, so a
// bundle of a ref name must be keyed by where that ref points now, or a later
// session would receive the bundle built when the ref pointed elsewhere.
func (GitSuite) TestGitBundleRefFreshness(ctx context.Context, t *testctx.T) {
	const hostname = "git-bundle-ref-freshness"
	repoURL := "git://" + hostname + "/repo.git"
	const first = "echo a > file && git add -A && git commit -m a"

	bundleMain := func(ctx context.Context, t *testctx.T, c *dagger.Client) (sha string) {
		t.Helper()
		refs, err := core.NewQuery(c).Git(repoURL).Bundle([]string{"main"}).Refs(ctx)
		require.NoError(t, err)
		require.Len(t, refs, 1)
		name, err := refs[0].Name(ctx)
		require.NoError(t, err)
		require.Equal(t, "refs/heads/main", name)
		sha, err = refs[0].SHA(ctx)
		require.NoError(t, err)
		head, err := core.NewQuery(c).Git(repoURL).Branch("main").CommitSHA(ctx)
		require.NoError(t, err)
		require.Equal(t, head, sha, "bundle must carry the branch as this session resolves it")
		return sha
	}

	c1 := connect(ctx, t)
	serveGitDaemon(ctx, t, c1, hostname, first)
	sha1 := bundleMain(ctx, t, c1)
	require.NoError(t, c1.Close())

	// same URL, but main has advanced
	c2 := connect(ctx, t)
	serveGitDaemon(ctx, t, c2, hostname, first+" && echo b > file && git commit -am b")
	sha2 := bundleMain(ctx, t, c2)
	require.NotEqual(t, sha1, sha2)
}

func (GitSuite) TestGitLog(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	// main:    A -> B -> C
	// feature:            \-> D -> E
	//
	// B and E touch sub/, the rest only touch file.txt.
	ctr := core.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		With(gitUserConfig).
		WithWorkdir("/src").
		WithExec([]string{"git", "init"}).
		WithExec([]string{"sh", "-c", `
			echo A > file.txt && git add -A && git commit -m A &&
			mkdir sub && echo B > sub/nested.txt && git add -A && git commit -m B &&
			echo C >> file.txt && git add -A && git commit -m C &&
			git checkout -b feature &&
			echo D >> file.txt && git add -A && git commit -m D &&
			echo E >> sub/nested.txt && git add -A && git commit -m E &&
			git checkout main
		`})

	revParse := func(rev string) string {
		t.Helper()
		out, err := ctr.WithExec([]string{"git", "rev-parse", rev}).Stdout(ctx)
		require.NoError(t, err)
		return strings.TrimSpace(out)
	}
	shaA := revParse("main~2")
	shaB := revParse("main~1")
	shaC := revParse("main")
	shaD := revParse("feature~1")
	shaE := revParse("feature")

	shas := func(commits []core.GitCommit) []string {
		t.Helper()
		out := make([]string, 0, len(commits))
		for _, commit := range commits {
			sha, err := commit.SHA(ctx)
			require.NoError(t, err)
			out = append(out, sha)
		}
		return out
	}

	git := ctr.Directory(".").AsGit()

	t.Run("newest first, starting with the ref's own commit", func(ctx context.Context, t *testctx.T) {
		log, err := git.Branch("main").Log(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{shaC, shaB, shaA}, shas(log))
	})

	t.Run("commit metadata", func(ctx context.Context, t *testctx.T) {
		log, err := git.Branch("main").Log(ctx)
		require.NoError(t, err)
		require.Len(t, log, 3)

		message, err := log[0].Message(ctx)
		require.NoError(t, err)
		require.Equal(t, "C", message)

		authorName, err := log[0].AuthorName(ctx)
		require.NoError(t, err)
		require.Equal(t, "Test User", authorName)

		authorEmail, err := log[0].AuthorEmail(ctx)
		require.NoError(t, err)
		require.Equal(t, "test@dagger.io", authorEmail)

		authoredDate, err := log[0].AuthoredDate(ctx)
		require.NoError(t, err)
		require.NotEmpty(t, authoredDate)

		parents, err := log[0].ParentSHAs(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{shaB}, parents)

		// the oldest commit is a root commit
		parents, err = log[2].ParentSHAs(ctx)
		require.NoError(t, err)
		require.Empty(t, parents)
	})

	t.Run("limit", func(ctx context.Context, t *testctx.T) {
		log, err := git.Branch("main").Log(ctx, core.GitRefLogOpts{Limit: 2})
		require.NoError(t, err)
		require.Equal(t, []string{shaC, shaB}, shas(log))

		_, err = git.Branch("main").Log(ctx, core.GitRefLogOpts{Limit: -1})
		require.ErrorContains(t, err, "limit must be at least 1")
	})

	t.Run("paths", func(ctx context.Context, t *testctx.T) {
		log, err := git.Branch("main").Log(ctx, core.GitRefLogOpts{Paths: []string{"sub"}})
		require.NoError(t, err)
		require.Equal(t, []string{shaB}, shas(log))

		log, err = git.Branch("feature").Log(ctx, core.GitRefLogOpts{Paths: []string{"sub"}})
		require.NoError(t, err)
		require.Equal(t, []string{shaE, shaB}, shas(log))
	})

	t.Run("base", func(ctx context.Context, t *testctx.T) {
		log, err := git.Branch("feature").Log(ctx, core.GitRefLogOpts{Base: git.Branch("main")})
		require.NoError(t, err)
		require.Equal(t, []string{shaE, shaD}, shas(log))

		log, err = git.Branch("main").Log(ctx, core.GitRefLogOpts{Base: git.Branch("main")})
		require.NoError(t, err)
		require.Empty(t, log)
	})

	t.Run("base from another repository", func(ctx context.Context, t *testctx.T) {
		// a distinct repository, so the refs have to be joined to be compared
		other := ctr.
			WithExec([]string{"git", "checkout", "-b", "unrelated"}).
			WithExec([]string{"sh", "-c", `echo F >> file.txt && git add -A && git commit -m F`}).
			Directory(".").AsGit()

		log, err := git.Branch("feature").Log(ctx, core.GitRefLogOpts{Base: other.Branch("main")})
		require.NoError(t, err)
		require.Equal(t, []string{shaE, shaD}, shas(log))
	})

	t.Run("remote repository", func(ctx context.Context, t *testctx.T) {
		// a small repo: unlike a tree checkout, a log fetches the full history
		sha := vcsTestCaseCommit
		log, err := core.NewQuery(c).Git("https://github.com/dagger/dagger-test-modules").Ref(sha).
			Log(ctx, core.GitRefLogOpts{Limit: 3})
		require.NoError(t, err)
		require.Len(t, log, 3)

		logSHAs := shas(log)
		require.Equal(t, sha, logSHAs[0])

		// every commit but the first is reached through one listed before it;
		// merges mean that isn't always the immediately preceding one
		reachable := map[string]bool{}
		for i, commit := range log {
			if i > 0 {
				require.True(t, reachable[logSHAs[i]],
					"%s is not a parent of any commit listed before it", logSHAs[i])
			}
			parents, err := commit.ParentSHAs(ctx)
			require.NoError(t, err)
			require.NotEmpty(t, parents)
			for _, parent := range parents {
				reachable[parent] = true
			}
		}

		headline, err := log[1].MessageHeadline(ctx)
		require.NoError(t, err)
		require.NotEmpty(t, headline)

		// log entries are ordinary commits, re-loadable in another session
		id, err := log[1].ID(ctx)
		require.NoError(t, err)

		c2 := connect(ctx, t)
		reloadedSHA, err := core.Ref[*core.GitCommit](core.NewQuery(c2), id).SHA(ctx)
		require.NoError(t, err)
		require.Equal(t, logSHAs[1], reloadedSHA)
	})
}

func (GitSuite) TestGitLogBoundedRemoteHistory(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	ctr := core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"apk", "add", "git", "git-daemon"}).
		With(gitUserConfig).
		WithWorkdir("/repos/log").
		WithExec([]string{"sh", "-ec", `
			git init
			echo old > old.txt
			git add . && git commit -m root
			for i in $(seq 1 10); do git commit --allow-empty -m "commit$i"; done
			git branch base HEAD~5
			cp -a /repos/log /repos/base
		`})
	root, err := ctr.WithExec([]string{"git", "rev-parse", "HEAD~10"}).Stdout(ctx)
	require.NoError(t, err)
	root = strings.TrimSpace(root)
	svc := ctr.WithExposedPort(9418).
		WithDefaultArgs([]string{"git", "daemon", "--export-all", "--base-path=/repos"}).AsService()
	host, err := svc.Hostname(ctx)
	require.NoError(t, err)
	_, err = svc.Start(ctx)
	require.NoError(t, err)
	defer svc.Stop(ctx)
	repo := core.NewQuery(c).Git("git://"+host+"/log", core.GitOpts{ExperimentalServiceHost: svc})

	commits, err := repo.Head().Log(ctx, core.GitRefLogOpts{Limit: 3})
	require.NoError(t, err)
	require.Len(t, commits, 3)
	for i, commit := range commits {
		message, err := commit.Message(ctx)
		require.NoError(t, err)
		require.Equal(t, fmt.Sprintf("commit%d", 10-i), message)
	}
	// Filtering must deepen past the bounded log: only the root touched this
	// path. Returning an empty list from the shallow mirror would be wrong.
	commits, err = repo.Head().Log(ctx, core.GitRefLogOpts{Limit: 3, Paths: []string{"old.txt"}})
	require.NoError(t, err)
	require.Len(t, commits, 1)
	sha, err := commits[0].SHA(ctx)
	require.NoError(t, err)
	require.Equal(t, root, sha)

	// A separate cold mirror exercises base exclusions without relying on the
	// filtered call's full fetch. The excluded ref is five generations ahead:
	// depth-three fetches would miss their ancestry and return extra commits.
	baseRepo := core.NewQuery(c).Git("git://"+host+"/base", core.GitOpts{ExperimentalServiceHost: svc})
	commits, err = baseRepo.Branch("base").Log(ctx, core.GitRefLogOpts{Limit: 3, Base: baseRepo.Head()})
	require.NoError(t, err)
	require.Empty(t, commits)

	commits, err = baseRepo.Head().Log(ctx, core.GitRefLogOpts{Limit: 20, Base: baseRepo.Branch("base")})
	require.NoError(t, err)
	require.Len(t, commits, 5)
	message, err := commits[4].Message(ctx)
	require.NoError(t, err)
	require.Equal(t, "commit6", message)
}

func (GitSuite) TestGitLogDuringCheckout(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	// Block only the submodule's pack transfer, after the main checkout has
	// copied its objects out of the mirror. History reads must not wait for
	// this unrelated worktree operation to finish.
	svc := core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"apk", "add", "git", "git-daemon", "python3"}).
		With(gitUserConfig).
		WithWorkdir("/repos").
		WithExec([]string{"sh", "-ec", `
			git init sub
			cd sub
			echo sub > file.txt
			git add . && git commit -m sub
			sha=$(git rev-parse HEAD)
			git config --system uploadpack.packObjectsHook /gate.sh
			cd ..
			git init main
			cd main
			printf '[submodule "sub"]\n path = sub\n url = ../sub\n' > .gitmodules
			git add .gitmodules
			git update-index --add --cacheinfo 160000,$sha,sub
			git commit -m main
		`}).
		WithNewFile("/gate.sh", `#!/bin/sh
set -eu
case "$PWD" in
    */sub/.git)
        touch /started
        while ! test -e /released; do sleep 0.1; done
        ;;
esac
exec "$@"
`, core.ContainerWithNewFileOpts{Permissions: 0755}).
		WithNewFile("/gate.py", `from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/release":
            Path("/released").touch()
        self.send_response(200 if self.path == "/release" or Path("/started").exists() else 404)
        self.end_headers()
HTTPServer(("0.0.0.0", 8080), Handler).serve_forever()
`).
		WithExposedPort(9418).
		WithExposedPort(8080).
		WithDefaultArgs([]string{"sh", "-ec", "git daemon --export-all --base-path=/repos & exec python3 /gate.py"}).
		AsService()
	host, err := svc.Hostname(ctx)
	require.NoError(t, err)
	_, err = svc.Start(ctx)
	require.NoError(t, err)
	defer svc.Stop(ctx)
	repo := core.NewQuery(c).Git("git://"+host+"/main", core.GitOpts{ExperimentalServiceHost: svc})

	checkoutCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	checkoutDone := make(chan error, 1)
	go func() {
		_, err := repo.Head().Tree().Sync(checkoutCtx)
		checkoutDone <- err
	}()

	gate := core.NewQuery(c).Container().From(alpineImage).WithServiceBinding("git", svc)
	_, err = gate.WithExec([]string{"sh", "-ec", "until wget -q -O /dev/null http://git:8080/started; do sleep 0.1; done"}).Sync(checkoutCtx)
	require.NoError(t, err)

	logCtx, cancelLog := context.WithTimeout(ctx, 10*time.Second)
	defer cancelLog()
	commits, logErr := repo.Head().Log(logCtx, core.GitRefLogOpts{Limit: 3})
	// Always unblock the checkout, including when a lock regression times out.
	_, err = gate.WithExec([]string{"wget", "-q", "-O", "/dev/null", "http://git:8080/release"}).Sync(ctx)
	require.NoError(t, err)
	require.NoError(t, <-checkoutDone)
	require.NoError(t, logErr, "log must not wait for submodule checkout")
	require.Len(t, commits, 1)
	message, err := commits[0].Message(ctx)
	require.NoError(t, err)
	require.Equal(t, "main", message)
}

func (GitSuite) TestGitCommonAncestor(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	ctr := core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		WithWorkdir("/src").
		WithExec([]string{"git", "init"}).
		With(gitUserConfig).
		WithExec([]string{"sh", "-c", `echo "A" > file.txt && git add file.txt && git commit -m "A"`}).
		WithExec([]string{"git", "checkout", "-b", "branch1"}).
		WithExec([]string{"sh", "-c", `echo "B" >> file.txt && git add file.txt && git commit -m "B"`}).
		WithExec([]string{"git", "checkout", "master"}).
		WithExec([]string{"git", "checkout", "-b", "branch2"}).
		WithExec([]string{"sh", "-c", `echo "C" >> file.txt && git add file.txt && git commit -m "C"`}).
		WithExec([]string{"git", "checkout", "master"})
	git := ctr.Directory(".").AsGit()

	base, err := ctr.WithExec([]string{"git", "rev-parse", "master"}).Stdout(ctx)
	require.NoError(t, err)
	base = strings.TrimSpace(base)

	// test the common ancestor between two branches
	mergeBase := git.Branch("branch1").CommonAncestor(git.Branch("branch2"))
	commit, err := mergeBase.CommitSHA(ctx)
	require.NoError(t, err)
	require.Equal(t, base, commit)
	ref, err := mergeBase.Name(ctx)
	require.NoError(t, err)
	require.Equal(t, base, ref)

	ctr = ctr.
		WithExec([]string{"git", "checkout", "-b", "branch3"}).
		WithExec([]string{"sh", "-c", `echo "D" >> file.txt && git add file.txt && git commit -m "D"`})
	git2 := ctr.Directory(".").AsGit()

	// test the common ancestor between two branches from different refs
	mergeBase = git.Branch("branch1").CommonAncestor(git2.Branch("branch3"))
	commit, err = mergeBase.CommitSHA(ctx)
	require.NoError(t, err)
	require.Equal(t, base, commit)
	ref, err = mergeBase.Name(ctx)
	require.NoError(t, err)
	require.Equal(t, base, ref)
}

// Refs of different remotes that share history (a fork and its upstream) are
// joined into one private repository, each copying only what the refs before
// it lack. The answer must not depend on which ref is joined first.
func (GitSuite) TestGitCommonAncestorForkAndUpstream(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	svc := core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"apk", "add", "git", "git-daemon"}).
		With(gitUserConfig).
		WithWorkdir("/repos").
		WithExec([]string{"sh", "-ec", `
			git init -b main upstream
			cd upstream
			for i in 1 2 3; do echo $i > file.txt; git add .; git commit -m "upstream $i"; done
			git tag two HEAD~1
			cd ..
			git clone -q upstream fork
			cd fork
			git checkout -b feature two
			echo feature > feature.txt
			git add . && git commit -m feature
		`}).
		WithExposedPort(9418).
		WithDefaultArgs([]string{"git", "daemon", "--export-all", "--base-path=/repos", "--reuseaddr"}).
		AsService()
	host, err := svc.Hostname(ctx)
	require.NoError(t, err)

	upstream := core.NewQuery(c).Git("git://"+host+"/upstream", core.GitOpts{ExperimentalServiceHost: svc})
	fork := core.NewQuery(c).Git("git://"+host+"/fork", core.GitOpts{ExperimentalServiceHost: svc})
	upstreamMain := upstream.Branch("main")
	forkFeature := fork.Branch("feature")
	// The fork branched from upstream's second commit.
	base, err := upstream.Tag("two").CommitSHA(ctx)
	require.NoError(t, err)

	for name, pair := range map[string][2]*core.GitRef{
		"upstream first": {upstreamMain, forkFeature},
		"fork first":     {forkFeature, upstreamMain},
	} {
		t.Run(name, func(ctx context.Context, t *testctx.T) {
			commit, err := pair[0].CommonAncestor(pair[1]).CommitSHA(ctx)
			require.NoError(t, err)
			require.Equal(t, base, commit)
		})
	}
}

func (GitSuite) TestGitSchemeless(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	checkAccess := func(ctx context.Context, repo *core.GitRepository) error {
		_, err := repo.
			Branch("main").
			Tree().
			File("LICENSE").
			Contents(ctx)
		return err
	}

	t.Run("public https", func(ctx context.Context, t *testctx.T) {
		repo := core.NewQuery(c).Git("github.com/dagger/dagger")
		require.NoError(t, checkAccess(ctx, repo))

		url, err := repo.URL(ctx)
		require.NoError(t, err)
		require.Equal(t, "https://github.com/dagger/dagger", url)
	})

	t.Run("private https", func(ctx context.Context, t *testctx.T) {
		pat := "Z2l0aHViX3BhdF8xMUFIUlpENFEwMEtMbWswNkJCV2RIX2MyM1psUWU2MzVTVFJ6YkhGdUg4QXNoR2hXN3hCZnFYSDA0YmllejhRZXdFNlpCVFRSUnBlRjdQRDI5Cg=="
		token, err := decodeAndTrimPAT(pat)
		require.NoError(t, err)

		repo := core.NewQuery(c).Git("github.com/grouville/daggerverse-private.git", core.GitOpts{
			HTTPAuthToken: core.NewQuery(c).SetSecret("github_pat", token),
		})
		require.NoError(t, checkAccess(ctx, repo))

		url, err := repo.URL(ctx)
		require.NoError(t, err)
		require.Equal(t, "https://github.com/grouville/daggerverse-private.git", url)
	})

	t.Run("private ssh", func(ctx context.Context, t *testctx.T) {
		sockPath, cleanup := setupPrivateRepoSSHAgent(t)
		defer cleanup()

		repo := core.NewQuery(c).Git("gitlab.com/dagger-modules/private/test/more/dagger-test-modules-private.git", core.GitOpts{
			SSHAuthSocket: core.NewQuery(c).Host().UnixSocket(sockPath),
		})
		require.NoError(t, checkAccess(ctx, repo))

		url, err := repo.URL(ctx)
		require.NoError(t, err)
		require.Equal(t, "ssh://git@gitlab.com/dagger-modules/private/test/more/dagger-test-modules-private.git", url)
	})

	t.Run("private no auth fails", func(ctx context.Context, t *testctx.T) {
		repo := core.NewQuery(c).Git("github.com/grouville/daggerverse-private.git")
		err := checkAccess(ctx, repo)
		require.Error(t, err)
		requireErrOut(t, err, "cannot access Git repository")
		requireErrOut(t, err, "git authentication failed")

		_, err = repo.URL(ctx)
		require.Error(t, err)
		requireErrOut(t, err, "cannot access Git repository")
		requireErrOut(t, err, "git authentication failed")
	})
}

// Helper to decode base64-encoded PATs and trim whitespace
func decodeAndTrimPAT(encoded string) (string, error) {
	decodedPAT, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", fmt.Errorf("failed to decode PAT: %w", err)
	}
	return strings.TrimSpace(string(decodedPAT)), nil
}

// Ensure IsRemotePublic correctly detects repo visibility (see dagger/dagger#11112)
func (GitSuite) TestIsRemotePublic(ctx context.Context, t *testctx.T) {
	vc := append([]vcsTestCase{
		{
			name:                "Azure DevOps private",
			expectedBaseHTMLURL: "dev.azure.com/daggere2e/private/_git/dagger-test-modules.git",
			isPrivateRepo:       true,
		},
	}, vcsTestCases...)

	for _, v := range vc {
		t.Run(v.name, func(ctx context.Context, t *testctx.T) {
			skipBitbucketWorkspaceDeactivated(t, v.expectedBaseHTMLURL)
			remoteURL := v.expectedBaseHTMLURL
			if !strings.Contains(remoteURL, "://") {
				remoteURL = "https://" + remoteURL
			}

			remote, err := gitutil.ParseURL(remoteURL)
			require.NoError(t, err)

			isRemotePublic, err := schema.IsRemotePublic(ctx, remote)
			require.NoError(t, err)

			require.Equalf(t, !v.isPrivateRepo, isRemotePublic, "Expected public=%v for repo %q", !v.isPrivateRepo, v.name)
		})
	}
}

func (GitSuite) TestGitLsRemoteSessionCache(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	defer func() {
		require.NoError(t, c.Close())
	}()

	const repoURL = "https://github.com/dagger/dagger-test-modules"
	repo := core.NewQuery(c).Git(repoURL)

	commit, err := repo.Head().CommitSHA(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, commit)

	branchCommit, err := repo.Branch("main").CommitSHA(ctx)
	require.NoError(t, err)
	require.Equal(t, commit, branchCommit, "both selections should resolve the same commit in a single session")

	// Resolve the same ref through a fresh Git node so the second call exercises the
	// per-session ls-remote cache (the first one warmed it).
	repo2 := core.NewQuery(c).Git(repoURL, core.GitOpts{KeepGitDir: true})
	commit2, err := repo2.Head().CommitSHA(ctx)
	require.NoError(t, err)
	require.Equal(t, commit, commit2)
}

func (GitSuite) TestGitUncommittedRemote(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	git := core.NewQuery(c).Git("https://github.com/dagger/dagger")
	changes := git.Uncommitted()
	empty, err := changes.IsEmpty(ctx)
	require.NoError(t, err)
	require.True(t, empty)
}

func (GitSuite) TestGitUncommittedLocal(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	ctr := core.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		With(gitUserConfig).
		WithWorkdir("/src").
		WithExec([]string{"git", "init"}).
		WithExec([]string{"sh", "-c", `echo "Initial content" > mod.txt && cp mod.txt rem.txt && git add mod.txt rem.txt && git commit -m "Initial commit"`})

	// No changes yet
	git := ctr.Directory(".").AsGit()
	changes := git.Uncommitted()
	empty, err := changes.IsEmpty(ctx)
	require.NoError(t, err)
	require.True(t, empty)

	// No changes if we just select the git directory
	git = ctr.Directory(".git").AsGit()
	changes = git.Uncommitted()
	empty, err = changes.IsEmpty(ctx)
	require.NoError(t, err)
	require.True(t, empty)

	// Make some changes
	ctr = ctr.WithExec([]string{"sh", "-c", `echo "Modified content" >> mod.txt && echo "New file content" > new.txt && rm rem.txt`})
	git = ctr.Directory(".").AsGit()
	changes = git.Uncommitted()
	empty, err = changes.IsEmpty(ctx)
	require.NoError(t, err)
	require.False(t, empty)

	added, err := changes.AddedPaths(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"new.txt"}, added)

	modified, err := changes.ModifiedPaths(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"mod.txt"}, modified)

	removed, err := changes.RemovedPaths(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"rem.txt"}, removed)

	// Still no changes if we just select the .git directory
	git = ctr.Directory(".git").AsGit()
	changes = git.Uncommitted()
	empty, err = changes.IsEmpty(ctx)
	require.NoError(t, err)
	require.True(t, empty)

	// Stage all changes (we should still see changes)
	ctr = ctr.WithExec([]string{"git", "add", "."})
	git = ctr.Directory(".").AsGit()
	changes = git.Uncommitted()
	empty, err = changes.IsEmpty(ctx)
	require.NoError(t, err)
	require.False(t, empty)

	added, err = changes.AddedPaths(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"new.txt"}, added)

	modified, err = changes.ModifiedPaths(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"mod.txt"}, modified)

	removed, err = changes.RemovedPaths(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"rem.txt"}, removed)

	// Again, no changes if we just select the .git directory
	git = ctr.Directory(".git").AsGit()
	changes = git.Uncommitted()
	empty, err = changes.IsEmpty(ctx)
	require.NoError(t, err)
	require.True(t, empty)
}

func gitUserConfig(ctr *core.Container) *core.Container {
	return ctr.
		WithExec([]string{"git", "config", "--global", "user.email", "test@dagger.io"}).
		WithExec([]string{"git", "config", "--global", "user.name", "Test User"}).
		WithExec([]string{"git", "config", "--global", "init.defaultBranch", "main"})
}

// Credentials for a private remote rotate: CI systems fetch with tokens that
// expire within the hour, so two sessions can each get a different one. What
// a session fetches with its token must still be served to a session that
// holds another one, or every session misses the cache for everything
// downstream of the checkout.
func (GitSuite) TestGitImplicitCredentialsRotate(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	content := core.NewQuery(c).Directory().WithNewFile("README", "private")
	svc := gitHTTPServiceAnyToken(c, makeGitDir(c, content, "main"))
	remote := "http://" + startedServiceIP(ctx, t, c, svc) + "/repo.git"

	// Each run is a session of its own, as two CI checks are: a nested
	// client would join this test's session, which binds both tokens.
	run := func(token string) string {
		t.Helper()
		out, err := goGitBase(t, c).
			With(nonNestedDevEngine(c)).
			WithExec([]string{"git", "config", "--global", "credential.helper",
				"!f() { echo username=x-access-token; echo password=" + token + "; }; f"}).
			WithEnvVariable("CACHEBUSTER", rand.Text()).
			With(daggerNonNestedExec("-M", "-c", fmt.Sprintf(
				`container | from %s | with-directory /src $(git %s | branch main | tree) | with-exec -- sh -c "head -c 16 /dev/urandom | base64" | stdout`,
				alpineImage, remote,
			))).
			Stdout(ctx)
		require.NoError(t, err)
		return out
	}
	first := run("token-a")
	require.Equal(t, first, run("token-b"), "a session with another token re-ran the exec")
}

// Each private remote gets the token its client gave for it, even when a
// session uses two remotes with different tokens.
func (GitSuite) TestGitImplicitCredentialsPerRemote(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	var hosts []string
	for _, name := range []string{"one", "two"} {
		content := core.NewQuery(c).Directory().WithNewFile("README", name)
		svc, _ := gitSmartHTTPServiceDirAuth(ctx, t, c, "", makeGitDir(c, content, "main"), "",
			core.NewQuery(c).SetSecret("token-"+name, "token-"+name))
		hosts = append(hosts, startedServiceIP(ctx, t, c, svc))
	}
	helper := fmt.Sprintf(`#!/bin/sh
while IFS= read -r line && [ -n "$line" ]; do
	case "$line" in host=*) host="${line#host=}" ;; esac
done
echo username=x-access-token
case "$host" in
	%s) echo password=token-one ;;
	%s) echo password=token-two ;;
esac
`, hosts[0], hosts[1])

	out, err := goGitBase(t, c).
		WithNewFile("/usr/local/bin/git-credential-per-remote", helper, core.ContainerWithNewFileOpts{Permissions: 0o755}).
		WithExec([]string{"git", "config", "--global", "credential.helper", "per-remote"}).
		With(daggerShellNoMod(fmt.Sprintf(
			`container | from %s | with-directory /one $(git http://%s/repo.git | branch main | tree) | with-directory /two $(git http://%s/repo.git | branch main | tree) | with-exec -- cat /one/README /two/README | stdout`,
			alpineImage, hosts[0], hosts[1],
		))).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "onetwo", out)
}

// A session whose token the remote refuses must not get what a session with a
// valid token read from the remote, even though both read it with implicit
// credentials.
func (GitSuite) TestGitImplicitCredentialsRefused(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	token := "token-" + rand.Text()
	content := core.NewQuery(c).Directory().WithNewFile("README", "private")
	svc, _ := gitSmartHTTPServiceDirAuth(ctx, t, c, "", makeGitDir(c, content, "main"), "",
		core.NewQuery(c).SetSecret("refused-"+rand.Text(), token))
	remote := "http://" + startedServiceIP(ctx, t, c, svc) + "/repo.git"
	commit, err := core.NewQuery(c).
		Git(remote, core.GitOpts{HTTPAuthToken: core.NewQuery(c).SetSecret("refused-read-"+rand.Text(), token)}).
		Branch("main").
		CommitSHA(ctx)
	require.NoError(t, err)

	// Each read is a session of its own, as two CI checks are: a nested
	// client would join this test's session.
	session := func(token string) *core.Container {
		return goGitBase(t, c).
			With(nonNestedDevEngine(c)).
			WithExec([]string{"git", "config", "--global", "credential.helper",
				"!f() { echo username=x-access-token; echo password=" + token + "; }; f"}).
			WithEnvVariable("CACHEBUSTER", rand.Text())
	}
	readWorkspace := func(token string) (string, error) {
		return session(token).
			WithEnvVariable("XDG_STATE_HOME", "/tmp").
			WithMountedTemp("/tmp").
			WithExec([]string{"dagger", "query", "-W", remote + "@" + commit}, core.ContainerWithExecOpts{
				Stdin:                 `{currentWorkspace{directory(path: "."){entries}}}`,
				DisableDaggerInDagger: true,
			}).
			Stdout(ctx)
	}
	execOverTree := func(token string) (string, error) {
		return session(token).
			With(daggerNonNestedExec("-M", "-c", fmt.Sprintf(
				`container | from %s | with-directory /src $(git %s | ref %s | tree) | with-exec -- sh -c "head -c 16 /dev/urandom | base64" | stdout`,
				alpineImage, remote, commit,
			))).
			Stdout(ctx)
	}

	entries, err := readWorkspace(token)
	require.NoError(t, err)
	require.Contains(t, entries, "README")
	out, err := execOverTree(token)
	require.NoError(t, err)

	_, err = readWorkspace(token + "-wrong")
	requireErrOut(t, err, "authentication failed")
	// The engine's Git mirror can still give the pinned commit to a refused
	// token, but the exec must not be the valid session's cached result.
	refusedOut, err := execOverTree(token + "-wrong")
	if err == nil {
		require.NotEqual(t, out, refusedOut, "a refused token got the cached result of a session with a valid token")
	}
}

// gitHTTPServiceAnyToken serves the repositories of dir over smart HTTP to any
// client that sends credentials, whatever the token, and asks anonymous
// clients for them, as a private remote does.
func gitHTTPServiceAnyToken(c *dagger.Client, dir *core.Directory) *core.Service {
	return core.NewQuery(c).Container().
		From("nginx").
		WithExec([]string{"sh", "-lc", `
set -eux
apt-get update
apt-get install -y --no-install-recommends git fcgiwrap spawn-fcgi
rm -rf /var/lib/apt/lists/*
`}).
		WithNewFile("/etc/nginx/conf.d/default.conf", `
server {
	listen 80;
	location ~ ^/(?<git_path>.*)$ {
		if ($http_authorization = "") {
			add_header WWW-Authenticate 'Basic realm="Git"' always;
			return 401;
		}
		include               /etc/nginx/fastcgi_params;
		fastcgi_param         GIT_HTTP_EXPORT_ALL "";
		fastcgi_param         GIT_PROJECT_ROOT    /var/www;
		fastcgi_param         PATH_INFO           /$git_path;
		fastcgi_param         SCRIPT_FILENAME     /usr/lib/git-core/git-http-backend;
		fastcgi_pass          unix:/var/run/fcgiwrap.socket;
	}
}
`).
		WithMountedDirectory("/var/www", dir).
		WithExposedPort(80).
		WithEntrypoint([]string{"sh", "-lc",
			"spawn-fcgi -s /var/run/fcgiwrap.socket -M 766 /usr/sbin/fcgiwrap && exec nginx -g 'daemon off;'"}).
		AsService(core.ContainerAsServiceOpts{UseEntrypoint: true})
}

// High-level test strategy:
// 1. Use Dagger to create isolated container environments for testing
// 2. Mount gitcredential implementation + generated proto inside container as the session package
// 3. Run tests and collect output through container stdout
func (GitSuite) TestGitCredentialProto(ctx context.Context, t *testctx.T) {
	tests := []struct {
		name             string
		setup            func(*core.Container) *core.Container
		request          *gitsession.GitCredentialRequest
		expectedError    gitsession.ErrorInfo_ErrorType
		expectedReason   string
		expectedResponse *gitsession.CredentialInfo
	}{
		// Test case 1: Happy path - credential helper returns valid credentials
		// Verifies that when a credential helper returns properly formatted credentials,
		// they are correctly parsed and returned
		{
			name: "VALID_CREDENTIALS",
			setup: func(c *core.Container) *core.Container {
				return c.WithNewFile("/usr/local/bin/git-credential-valid", `#!/bin/sh
echo "protocol=https"
echo "host=github.com"
echo "username=testuser"
echo "password=testpass"
`).
					WithExec([]string{"chmod", "+x", "/usr/local/bin/git-credential-valid"}).
					WithExec([]string{"git", "config", "--global", "credential.helper", "valid"})
			},
			request: &gitsession.GitCredentialRequest{
				Protocol: "https",
				Host:     "github.com",
			},
			expectedResponse: &gitsession.CredentialInfo{
				Protocol: "https",
				Host:     "github.com",
				Username: "testuser",
				Password: "testpass",
			},
		},
		{
			// Test case 2: Input validation - empty required fields
			// Verifies that the service properly validates input before attempting
			// to query Git
			name: "INVALID_REQUEST",
			request: &gitsession.GitCredentialRequest{
				Protocol: "",
				Host:     "",
			},
			expectedError:  gitsession.INVALID_REQUEST,
			expectedReason: "Host and protocol are required",
		},
		{
			// Test case 3: Environment check - Git not available
			// Verifies that the service properly handles cases where Git is not
			// installed or not in PATH
			name: "NOT_FOUND",
			setup: func(c *core.Container) *core.Container {
				return c.WithExec([]string{"mv", "/usr/bin/git", "/usr/bin/git_temp"})
			},
			request: &gitsession.GitCredentialRequest{
				Protocol: "https",
				Host:     "github.com",
			},
			expectedError:  gitsession.NOT_FOUND,
			expectedReason: "Git is not installed or not in PATH",
		},
		{
			// Test case 4: Malformed helper output
			// Verifies that invalid output format from credential helper
			// is properly handled as a credential retrieval failure
			name: "INVALID_FORMAT_FROM_HELPER",
			setup: func(c *core.Container) *core.Container {
				return c.WithNewFile("/usr/local/bin/git-credential-invalid", `#!/bin/sh
while read line; do
    case "$line" in
        "") break ;;
    esac
done
echo "this is not a key value pair"
exit 1
`).
					WithExec([]string{"chmod", "+x", "/usr/local/bin/git-credential-invalid"}).
					WithExec([]string{"git", "config", "--global", "credential.helper", "invalid"}).
					// Prevent Git from falling back to interactive prompts in no-tty environment
					WithEnvVariable("GIT_ASKPASS", "")
			},
			request: &gitsession.GitCredentialRequest{
				Protocol: "https",
				Host:     "github.com",
			},
			expectedError:  gitsession.CREDENTIAL_RETRIEVAL_FAILED,
			expectedReason: "Failed to retrieve credentials: warning: invalid credential line: this is not a key value pair\nfatal: could not read Username for 'https://github.com': terminal prompts disabled\n, exit status 128",
		},
		{
			// Test case 5: No credentials found
			// Verifies that when Git can't find credentials, it's handled as
			// a credential retrieval failure (Git's standard behavior)
			name: "MISSING_CREDENTIALS",
			setup: func(c *core.Container) *core.Container {
				return c.WithNewFile("/usr/local/bin/git-credential-missing", `#!/bin/sh
# Read input silently
while read line; do
    case "$line" in
        "") break ;;
    esac
done
# Exit with status 128 to indicate no credentials found
# This is Git's expected behavior when no credentials are found
exit 128
`).
					WithExec([]string{"chmod", "+x", "/usr/local/bin/git-credential-missing"}).
					WithExec([]string{"git", "config", "--global", "credential.helper", "missing"}).
					WithEnvVariable("GIT_ASKPASS", "").
					WithEnvVariable("GIT_TERMINAL_PROMPT", "0")
			},
			request: &gitsession.GitCredentialRequest{
				Protocol: "https",
				Host:     "github.com",
			},
			expectedError:  gitsession.CREDENTIAL_RETRIEVAL_FAILED,
			expectedReason: "Failed to retrieve credentials: fatal: could not read Username for 'https://github.com': terminal prompts disabled\n, exit status 128",
		},
		{
			// Test case 6: Timeout handling
			// Verifies that the service properly handles credential helpers
			// that take too long to respond
			name: "TIMEOUT",
			setup: func(c *core.Container) *core.Container {
				return c.WithNewFile("/usr/local/bin/git-credential-slow", `#!/bin/sh
# Read all input first
while read line; do
    case "$line" in
        "") break ;;
    esac
done
# Sleep longer than the 30s timeout
sleep 31
`).
					WithExec([]string{"chmod", "+x", "/usr/local/bin/git-credential-slow"}).
					WithExec([]string{"git", "config", "--global", "credential.helper", "slow"})
			},
			request: &gitsession.GitCredentialRequest{
				Protocol: "https",
				Host:     "github.com",
			},
			expectedError:  gitsession.TIMEOUT,
			expectedReason: "Git credential command timed out",
		},
		{
			name: "netrc",
			setup: func(c *core.Container) *core.Container {
				return c.WithNewFile("/root/.netrc", `
machine github.com
login netrcuser
password netrcpass
`)
			},
			request: &gitsession.GitCredentialRequest{
				Protocol: "https",
				Host:     "github.com",
			},
			expectedResponse: &gitsession.CredentialInfo{
				Protocol: "https",
				Host:     "github.com",
				Username: "netrcuser",
				Password: "netrcpass",
			},
		},
		{
			// Test case: GIT_ASKPASS is ignored
			// Verifies that even when GIT_ASKPASS is set in the environment (e.g., by VS Code),
			// credentials are retrieved from the credential helper without triggering askpass.
			// This prevents unwanted GUI prompts in IDE environments.
			// See: https://git-scm.com/docs/gitcredentials
			name: "GIT_ASKPASS_IGNORED",
			setup: func(c *core.Container) *core.Container {
				return c.
					WithNewFile("/usr/local/bin/git-credential-valid", `#!/bin/sh
echo "protocol=https"
echo "host=github.com"
echo "username=helperuser"
echo "password=helperpass"
`).
					WithExec([]string{"chmod", "+x", "/usr/local/bin/git-credential-valid"}).
					WithExec([]string{"git", "config", "--global", "credential.helper", "valid"}).
					WithNewFile("/usr/local/bin/fake-askpass", `#!/bin/sh
# This script should never be called - if it is, the test fails
echo "ASKPASS_WAS_CALLED" >&2
exit 1
`).
					WithExec([]string{"chmod", "+x", "/usr/local/bin/fake-askpass"}).
					WithEnvVariable("GIT_ASKPASS", "/usr/local/bin/fake-askpass")
			},
			request: &gitsession.GitCredentialRequest{
				Protocol: "https",
				Host:     "github.com",
			},
			expectedResponse: &gitsession.CredentialInfo{
				Protocol: "https",
				Host:     "github.com",
				Username: "helperuser",
				Password: "helperpass",
			},
		},
	}

	// setup dagger
	client := connect(ctx, t)

	wd, err := os.Getwd()
	require.NoError(t, err)

	// Build against the real module graph, including local replacements. A
	// partial source copy and a synthetic go.mod drift as Git gains imports.
	baseContainer := core.NewQuery(client).Container().
		From(golangImage).
		With(goCache(client)).
		WithExec([]string{"apk", "add", "--no-cache", "git"}).
		WithMountedDirectory("/app", core.NewQuery(client).Host().Directory(filepath.Join(wd, "../.."), core.HostDirectoryOpts{
			Exclude: []string{".git"},
		})).
		WithWorkdir("/app").

		// Create test harness that:
		// 1. Reads request from JSON file
		// 2. Calls our implementation
		// 3. Outputs response as JSON
		WithNewFile("/app/test.go", `
package main

import (
    "context"
    "encoding/json"
    "fmt"
    "io/ioutil"

    "github.com/dagger/dagger/engine/session/git"
)

func main() {
    data, err := ioutil.ReadFile("/request.json")
    if err != nil {
        panic(err)
    }

        var request git.GitCredentialRequest
    if err := json.Unmarshal(data, &request); err != nil {
        panic(err)
    }

    s := git.NewGitAttachable(context.Background())
    response, err := s.GetCredential(context.Background(), &request)
    if err != nil {
        panic(err)
    }

    responseJSON, err := json.Marshal(response)
    if err != nil {
        panic(err)
    }
    fmt.Println(string(responseJSON))
}
`).
		WithNewFile("/request.json", "{}").
		WithExec([]string{"go", "build", "-mod=readonly", "-o", "/usr/local/bin/test-git-credentials", "test.go"})

	for _, tt := range tests {
		t.Run(tt.name, func(ctx context.Context, t *testctx.T) {
			// Start from the base container
			container := baseContainer

			// Apply test-specific setup
			if tt.setup != nil {
				container = tt.setup(container)
			}

			// Create a file with the request
			requestJSON, err := json.Marshal(tt.request)
			require.NoError(t, err)

			container = container.
				WithNewFile("/request.json", string(requestJSON)).
				WithExec([]string{"test-git-credentials"})

			// assert response
			output, err := container.Stdout(ctx)
			require.NoError(t, err)

			t.Logf("Raw output: %s", output)

			var wrapper struct {
				Result struct {
					Error struct {
						Type    gitsession.ErrorInfo_ErrorType `json:"type"`
						Message string                         `json:"message"`
					} `json:"error"`
				} `json:"Result"`
			}

			err = json.Unmarshal([]byte(output), &wrapper)
			require.NoError(t, err)

			// Check error response
			require.Equal(t, tt.expectedError, wrapper.Result.Error.Type)
			require.Equal(t, tt.expectedReason, wrapper.Result.Error.Message)
		})
	}
}

func (GitSuite) TestCaching(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	t.Run("same commit should cache", func(ctx context.Context, t *testctx.T) {
		dir1 := core.NewQuery(c).Git("https://github.com/dagger/dagger").Commit("7bed576fbc61fff0015f5bf9c85f17c43102a4a3").Tree()
		s1, err := core.NewQuery(c).Container().
			From(alpineImage).
			WithDirectory("/src", dir1).
			WithExec([]string{"sh", "-c", "head -c 102 /dev/urandom | base64 -w0"}).
			Stdout(ctx)
		require.NoError(t, err)

		dir2 := core.NewQuery(c).Git("https://github.com/dagger/dagger").Commit("7bed576fbc61fff0015f5bf9c85f17c43102a4a3").Tree()
		s2, err := core.NewQuery(c).Container().
			From(alpineImage).
			WithDirectory("/src", dir2).
			WithExec([]string{"sh", "-c", "head -c 102 /dev/urandom | base64 -w0"}).
			Stdout(ctx)
		require.NoError(t, err)

		require.Equal(t, s1, s2)
	})

	t.Run("different commit should bust", func(ctx context.Context, t *testctx.T) {
		dir1 := core.NewQuery(c).Git("https://github.com/dagger/dagger").Commit("7bed576fbc61fff0015f5bf9c85f17c43102a4a3").Tree()
		s1, err := core.NewQuery(c).Container().
			From(alpineImage).
			WithDirectory("/src", dir1).
			WithExec([]string{"sh", "-c", "head -c 102 /dev/urandom | base64 -w0"}).
			Stdout(ctx)
		require.NoError(t, err)

		dir2 := core.NewQuery(c).Git("https://github.com/dagger/dagger").Commit("36a3929f291bc03e2f48fd2687e5538a063c63ea").Tree()
		s2, err := core.NewQuery(c).Container().
			From(alpineImage).
			WithDirectory("/src", dir2).
			WithExec([]string{"sh", "-c", "head -c 102 /dev/urandom | base64 -w0"}).
			Stdout(ctx)
		require.NoError(t, err)

		require.NotEqual(t, s1, s2)
	})
}

// A remote commit's tree without .git is made from its tree with .git, with
// .git removed, so that a workspace and a module loaded from one commit share
// one checkout (TestRemoteWorkspaceAndItsModuleShareCheckout). It must come
// out identical to a tree checked out without .git on its own, which is the
// same checkout, normalized the same way, with .git removed: every file,
// mode, symlink and time of the tree with .git but its .git. (A container
// shows a mounted or copied tree's root with a time of its own, so the root's
// time isn't compared here; the tree's is restored after .git goes, as a
// checkout's is.)
func (GitSuite) TestRemoteTreeWithoutGitDirMatchesTreeWithGitDir(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	content := core.NewQuery(c).Directory().
		WithNewFile("README.md", "hello\n").
		WithNewFile("bin/run.sh", "#!/bin/sh\necho run\n", core.DirectoryWithNewFileOpts{Permissions: 0o755}).
		WithNewFile("nonce.txt", rand.Text()).
		WithSymlink("README.md", "link-to-readme")
	served := makeGitDir(c, content, "main")

	const gitHost = "gittree.test"
	repoURL := "http://" + gitHost + "/repo.git"
	gitSrv, _ := gitSmartHTTPServiceDirAuth(ctx, t, c, "", served, "", nil)
	devEngine := devEngineContainer(c, func(ctr *core.Container) *core.Container {
		return ctr.WithServiceBinding(gitHost, gitSrv)
	})
	engineSvc, endpoint, err := startTunnelURL(ctx, core.NewQuery(c), devEngineContainerAsService(devEngine), 0, "tcp")
	require.NoError(t, err)
	t.Cleanup(func() { _ = engineSvc.Stop(ctx) })
	client, err := dagger.Connect(ctx, dagger.WithRunnerHost(endpoint), dagger.WithLogOutput(testutil.ClientLogOutput(t)))
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })
	q := core.NewQuery(client)

	sha, err := q.Git(repoURL).Branch("main").CommitSHA(ctx)
	require.NoError(t, err)
	ref := q.Git(repoURL).Ref(sha)
	withGitDir := ref.Tree()
	withoutGitDir := ref.Tree(core.GitRefTreeOpts{DiscardGitDir: true})
	_, err = withoutGitDir.Sync(ctx)
	require.NoError(t, err)
	_, err = withGitDir.Sync(ctx)
	require.NoError(t, err)

	// Each path's type, mode, modification time, size and symlink target,
	// and each file's contents, below the tree's root. The root itself is
	// left out: copied into a container, it takes the copy's own time.
	listing := func(dir *core.Directory) string {
		t.Helper()
		out, err := q.Container().From(alpineImage).
			WithDirectory("/tree", dir).
			WithWorkdir("/tree").
			WithExec([]string{"sh", "-c", `set -eo pipefail
find . -mindepth 1 -path ./.git -prune -o -print | sort | while read -r p; do stat -c '%n %F %a %Y %s %N' "$p"; done
find . -path ./.git -prune -o -type f -print | sort | xargs sha256sum`}).
			Stdout(ctx)
		require.NoError(t, err)
		return out
	}
	require.Equal(t, listing(withGitDir), listing(withoutGitDir),
		"the tree without .git is the tree with .git but its .git")
	entries, err := withoutGitDir.Entries(ctx)
	require.NoError(t, err)
	require.NotContains(t, entries, ".git")
}

// A workspace selected by a commit of a remote repository and the module in
// it at the same commit share one checkout. Modules named by commit pin their
// git calls to it; the workspace's are pinned the same way, so the two trees,
// with and without .git, are one ref's: before, the workspace's unpinned
// calls made another ref, and the commit was checked out twice.
func (GitSuite) TestRemoteWorkspaceAndItsModuleShareCheckout(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	// The function reads a file outside the module, from the workspace's
	// root, so the call needs the commit's whole tree and not only the files
	// loading the module reads.
	nonce := rand.Text()
	content := core.NewQuery(c).Directory().
		WithNewFile("dagger.toml", "[modules.greeter]\nsource = '.dagger/modules/greeter'\nmain = true\n").
		WithNewFile(".dagger/modules/greeter/dagger-module.toml", "name = \"greeter\"\n\n[runtime]\nsource = \"dang\"\n").
		WithNewFile(".dagger/modules/greeter/main.dang", "type Greeter {\n  pub nonce(root: Directory! @defaultPath(path: \"/\")): String! {\n    root.file(\"nonce.txt\").contents\n  }\n}\n").
		WithNewFile("nonce.txt", nonce)
	served := makeGitDir(c, content, "main")

	const gitHost = "gitworkspace.test"
	repoURL := "http://" + gitHost + "/repo.git"
	gitSrv, _ := gitSmartHTTPServiceDirAuth(ctx, t, c, "", served, "", nil)
	devEngine := devEngineContainer(c, func(ctr *core.Container) *core.Container {
		return ctr.WithServiceBinding(gitHost, gitSrv)
	})
	engineSvc, endpoint, err := startTunnelURL(ctx, core.NewQuery(c), devEngineContainerAsService(devEngine), 0, "tcp")
	require.NoError(t, err)
	t.Cleanup(func() { _ = engineSvc.Stop(ctx) })

	plain, err := dagger.Connect(ctx, dagger.WithRunnerHost(endpoint), dagger.WithLogOutput(testutil.ClientLogOutput(t)))
	require.NoError(t, err)
	t.Cleanup(func() { plain.Close() })
	sha, err := core.NewQuery(plain).Git(repoURL).Branch("main").CommitSHA(ctx)
	require.NoError(t, err)

	// As native CI runs a check: the CLI, with the workspace selected by its
	// commit.
	cmd := hostDaggerCommand(ctx, t, t.TempDir(), "-W", repoURL+"@"+sha, "call", "nonce")
	cmd.Env = append(cmd.Env, "_EXPERIMENTAL_DAGGER_RUNNER_HOST="+endpoint)
	out, err := cmd.Output()
	require.NoError(t, err)
	require.Equal(t, nonce, strings.TrimSpace(string(out)))

	ents, err := core.NewQuery(plain).Engine().LocalCache().EntrySet().Entries(ctx)
	require.NoError(t, err)
	var checkouts []string
	for _, ent := range ents {
		recordTypes, err := ent.RecordTypes(ctx)
		require.NoError(t, err)
		if !slices.Contains(recordTypes, "source.git.checkout") {
			continue
		}
		// Each full checkout of a ref is a GitRef.tree entry. The
		// repository's mirrors, which checkouts fetch from, are checkout
		// entries of their own, and so is any tree holding only some files.
		call, err := ent.DagqlCall(ctx)
		require.NoError(t, err)
		if call != "GitRef.tree" {
			continue
		}
		desc, err := ent.Description(ctx)
		require.NoError(t, err)
		checkouts = append(checkouts, desc)
	}
	require.Len(t, checkouts, 1, "the workspace and its module share one checkout: %v", checkouts)
}
