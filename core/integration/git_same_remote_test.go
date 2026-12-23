package core

import (
	"context"
	"crypto/rand"
	"time"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sameRemoteRepo is a repository whose main and feature branches diverge from
// its first commit. marker keeps its commits, and so every result read from
// them, apart from any other test's.
func sameRemoteRepo(c *dagger.Client, marker string) *core.Directory {
	return core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		With(gitUserConfig).
		WithWorkdir("/src").
		WithNewFile("marker", marker).
		WithExec([]string{"sh", "-ec", `
			git init -q -b main
			echo one > a.txt; git add .; git commit -qm one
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
	joins, diffs int
	fallbacks    []string
}

func readGitComparisonSpans(db *dagui.DB) (found gitComparisonSpans) {
	for _, span := range db.Spans.Order {
		switch span.Name {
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
}
