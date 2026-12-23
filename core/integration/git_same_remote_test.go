package core

import (
	"context"
	"crypto/rand"
	"strings"
	"time"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sameRemoteRepo is a repository whose main, feature and other branches diverge
// from its first commit, which release points at. marker keeps its commits, and
// so every result read from them, apart from any other test's.
func sameRemoteRepo(c *dagger.Client, marker string) *core.Directory {
	return core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		With(gitUserConfig).
		WithWorkdir("/src").
		WithNewFile("marker", marker).
		WithExec([]string{"sh", "-ec", `
			git init -q -b main
			echo one > a.txt; git add .; git commit -qm one
			git branch release
			git checkout -qb other
			echo other > d.txt; git add .; git commit -qm other
			git checkout -q main
			git checkout -qb feature
			echo feature > a.txt; echo new > b.txt; git add .; git commit -qm feature
			git checkout -q main
			echo two > c.txt; git add .; git commit -qm two
		`}).
		Directory("/src")
}

// gitComparisonSpans counts what a session's trace shows of how refs were
// compared: repositories joined into a private one, and tree diffs made by Git
// or given up on in favor of walking the trees.
type gitComparisonSpans struct {
	joins, diffs, ancestors, checkouts int
	fallbacks                          []string
}

func readGitComparisonSpans(db *dagui.DB) (found gitComparisonSpans) {
	for _, span := range db.Spans.Order {
		if strings.HasPrefix(span.Name, "git checkout ") {
			found.checkouts++
		}
		switch span.Name {
		case "GitRef.commonAncestor":
			found.ancestors++
		case "copying git objects: join":
			found.joins++
		case "diff git trees":
			found.diffs++
			if reason, ok := span.ExtraAttributes.Get("dagger.changeset.paths.git.fallback"); ok {
				found.fallbacks = append(found.fallbacks, string(reason))
			}
		}
	}
	return found
}

// A repository and the one a ref of it reports (head.asRepository) are one
// remote, so history and tree comparisons between their refs read its one
// mirror rather than joining two or walking both trees. This is how a `check
// --since` by Git URL compares its revisions. Different credentials still keep
// repositories apart.
func (GitSuite) TestGitSameRemoteComparisons(ctx context.Context, t *testctx.T) {
	t.Run("a ref's repository", func(ctx context.Context, t *testctx.T) {
		sink := newAgentTraceSink(t)
		c := connect(ctx, t, sink.clientOpts()...)

		svc, url := gitService(ctx, t, c, sameRemoteRepo(c, rand.Text()))
		head := core.NewQuery(c).Git(url, core.GitOpts{ExperimentalServiceHost: svc}).Branch("feature")
		base := head.AsRepository().Branch("main")

		baseSHA, err := base.CommitSHA(ctx)
		require.NoError(t, err)
		ancestor, err := head.CommonAncestor(base).CommitSHA(ctx)
		require.NoError(t, err)
		require.NotEqual(t, baseSHA, ancestor)

		changes := head.TargetCommit().Changes(core.GitCommitChangesOpts{Against: base.TargetCommit()})
		added, err := changes.AddedPaths(ctx)
		require.NoError(t, err)
		modified, err := changes.ModifiedPaths(ctx)
		require.NoError(t, err)
		removed, err := changes.RemovedPaths(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"b.txt"}, added)
		require.Equal(t, []string{"a.txt"}, modified)
		require.Equal(t, []string{"c.txt"}, removed)

		// Closing the session flushes its telemetry.
		require.NoError(t, c.Close())
		var spans gitComparisonSpans
		require.EventuallyWithT(t, func(ct *assert.CollectT) {
			sink.read(func(db *dagui.DB) { spans = readGitComparisonSpans(db) })
			assert.NotZero(ct, spans.diffs, "the session's trace shows no Git tree diff")
		}, time.Minute, 100*time.Millisecond)
		require.Zero(t, spans.joins, "the refs of one remote were joined")
		require.Empty(t, spans.fallbacks)
	})

	t.Run("different credentials", func(ctx context.Context, t *testctx.T) {
		sink := newAgentTraceSink(t)
		c := connect(ctx, t, sink.clientOpts()...)

		password := "password-" + rand.Text()
		repo := makeGitDir(c, sameRemoteRepo(c, rand.Text()), "main")
		svc, url := gitSmartHTTPServiceDirAuth(ctx, t, c, "", repo, "",
			core.NewQuery(c).SetSecret("server-password", password))
		url += "/repo.git"

		ref := func(secret, branch string) *core.GitRef {
			return core.NewQuery(c).Git(url, core.GitOpts{
				ExperimentalServiceHost: svc,
				HTTPAuthToken:           core.NewQuery(c).SetSecret(secret, password),
			}).Branch(branch)
		}
		_, err := ref("first", "feature").CommonAncestor(ref("second", "main")).CommitSHA(ctx)
		require.NoError(t, err)

		require.NoError(t, c.Close())
		var spans gitComparisonSpans
		require.EventuallyWithT(t, func(ct *assert.CollectT) {
			sink.read(func(db *dagui.DB) { spans = readGitComparisonSpans(db) })
			assert.NotZero(ct, spans.joins, "refs with different credentials skipped refJoin")
		}, time.Minute, 100*time.Millisecond)
	})

	// The common ancestor found for a later head is the ref found for an
	// earlier one, so what was read of it, such as its checkout, isn't read
	// again: what a second `check --since` does for its base.
	t.Run("a common ancestor's tree", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		password := rand.Text()
		svc, _ := gitSmartHTTPServiceDirAuth(ctx, t, c, "",
			makeGitDir(c, sameRemoteRepo(c, rand.Text()), "main"), "",
			core.NewQuery(c).SetSecret("server-password", password))
		url := "http://" + startedServiceIP(ctx, t, c, svc) + "/repo.git"

		// Each session brings the credential itself.
		repo := func(c *dagger.Client, authenticated bool) *core.GitRepository {
			var opts core.GitOpts
			if authenticated {
				opts.HTTPAuthToken = core.NewQuery(c).SetSecret("token", password)
			}
			return core.NewQuery(c).Git(url, opts)
		}
		ancestorTree := func(c *dagger.Client, branch string, authenticated bool) *core.Directory {
			git := repo(c, authenticated)
			return git.Branch(branch).CommonAncestor(git.Branch("main")).Tree()
		}
		spansOf := func(branch string) gitComparisonSpans {
			sink := newAgentTraceSink(t)
			c := connect(ctx, t, sink.clientOpts()...)
			entries, err := ancestorTree(c, branch, true).Entries(ctx)
			require.NoError(t, err)
			require.Contains(t, entries, ".git/")
			require.NoError(t, c.Close())
			var spans gitComparisonSpans
			require.EventuallyWithT(t, func(ct *assert.CollectT) {
				sink.read(func(db *dagui.DB) { spans = readGitComparisonSpans(db) })
				assert.NotZero(ct, spans.ancestors, "the session's trace shows no commonAncestor")
			}, time.Minute, 100*time.Millisecond)
			return spans
		}

		require.NotZero(t, spansOf("feature").checkouts, "the trace shows no checkout of the ancestor")
		require.Zero(t, spansOf("other").checkouts, "the same ancestor was checked out again")

		// A caller still needs credentials of its own for it.
		_, err := ancestorTree(connect(ctx, t), "other", false).Entries(ctx)
		requireErrOut(t, err, "git authentication failed")

		// A branch at the same commit is still checked out as that branch.
		c2 := connect(ctx, t)
		out, err := core.NewQuery(c2).Container().From(alpineImage).
			WithExec([]string{"apk", "add", "git"}).
			WithMountedDirectory("/src", repo(c2, true).Branch("release").Tree()).
			WithWorkdir("/src").
			WithExec([]string{"sh", "-ec", "git symbolic-ref HEAD; git remote get-url origin"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "refs/heads/release\n"+url+"\n", out)
	})

	// A ref is identified without the service it is reached through, so the
	// ancestor found through one caller's service must not stand in for the one
	// another caller finds through its own.
	t.Run("a common ancestor through another service", func(ctx context.Context, t *testctx.T) {
		const hostname = "git-ancestor-service"
		// Fixed dates give both repositories the same commits.
		setup := "echo " + rand.Text() + " > a && git add -A && git commit -qm a && " +
			"git checkout -qb x && echo x > x && git add -A && git commit -qm x && " +
			"git checkout -qb y main && echo y > y && git add -A && git commit -qm y"

		// session opens a session with a service of its own, holding setup and
		// the tags, and lists the tags of the repository of the common ancestor
		// of the branches, found in the order given.
		session := func(first, second string, tags ...string) []string {
			c := connect(ctx, t)
			repoDir := core.NewQuery(c).Container().From(alpineImage).
				WithExec([]string{"apk", "add", "git", "git-daemon"}).
				With(gitUserConfig).
				WithEnvVariable("GIT_AUTHOR_DATE", "2020-01-01T00:00:00Z").
				WithEnvVariable("GIT_COMMITTER_DATE", "2020-01-01T00:00:00Z").
				WithWorkdir("/src").
				WithExec([]string{"sh", "-ec", "git init -q -b main && " + setup})
			for _, tag := range tags {
				repoDir = repoDir.WithExec([]string{"git", "tag", tag, "main"})
			}
			shas, err := repoDir.WithExec([]string{"git", "rev-parse", first, second}).Stdout(ctx)
			require.NoError(t, err)
			sha := strings.Fields(shas)
			require.Len(t, sha, 2)
			svc := repoDir.
				WithExec([]string{"git", "clone", "-q", "--bare", "/src", "/root/srv/repo.git"}).
				WithExposedPort(9418).
				WithDefaultArgs([]string{"git", "daemon", "--verbose", "--export-all", "--base-path=/root/srv"}).
				AsService().
				WithHostname(hostname)
			repo := core.NewQuery(c).Git("git://"+hostname+"/repo.git", core.GitOpts{ExperimentalServiceHost: svc})
			got, err := repo.Ref(sha[0]).CommonAncestor(repo.Ref(sha[1])).AsRepository().Tags(ctx)
			require.NoError(t, err)
			return got
		}

		require.Equal(t, []string{"v1"}, session("x", "y", "v1"))
		// The first session is still open, holding what it found.
		require.Equal(t, []string{"v1", "v2"}, session("y", "x", "v1", "v2"))
	})
}
