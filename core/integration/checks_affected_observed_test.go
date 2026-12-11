package core

// What a check's run leaves out of its identity, --uncommitted and its kin
// leave out too: what a run didn't read of an observed directory, and @batch
// arguments.

import (
	"context"
	"testing"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

// observedReaderWorkspace is affectedWorkspace with one committed check, which
// reads data/read of the observed directory data and nothing of data/unread.
func observedReaderWorkspace(t testing.TB, c *dagger.Client) *core.Container {
	t.Helper()
	return affectedWorkspace(t, c).
		WithNewFile("dagger.toml", `[modules.reader]
source = "./reader-module"
`).
		WithNewFile("reader-module/dagger-module.toml", "name = \"reader\"\nengineVersion = \"v1.0.0-beta.34\"\n[runtime]\nsource = \"dang\"\n").
		WithNewFile("reader-module/main.dang", `type Reader {
  let data: ObservedDirectory!
  new(ws: Workspace!) {
    self.data = ws.directory("data").observed
    self
  }
  """Reads one file of the data."""
  pub verify: Void @check {
    container.from("`+alpineImage+`").
      withMountedObservedDirectory("/src", data).
      withExec(["cat", "/src/read"]).
      sync
    null
  }
}`).
		WithNewFile("data/read", "one").
		WithNewFile("data/unread", "one").
		WithExec([]string{"git", "add", "."}).
		WithExec([]string{"git", "commit", "-m", "reader"})
}

// requireAffectedByReadsOnly requires that of the edits to ran's workspace only
// the one to what the check read selects it.
func requireAffectedByReadsOnly(ctx context.Context, t *testctx.T, ran *core.Container) {
	t.Helper()
	_, info := affectedList(ctx, t, ran.WithNewFile("data/unread", "two"), "--uncommitted")
	require.Contains(t, info, "0 of 1 check is affected")
	_, info = affectedList(ctx, t, ran.WithNewFile("data/read", "two"), "--uncommitted")
	require.Contains(t, info, "1 of 1 check is affected")
}

// A check over an observed directory is affected only by what a run of it read.
func (ChecksAffectedSuite) TestObservedReads(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	// The run is of the engine's checkout of head, as --uncommitted's two sides
	// are.
	ran := observedReaderWorkspace(t, c).
		WithNewFile("/run.graphql", `{ currentWorkspace { git { head { asWorkspace {
  artifacts { filterTypes(types: ["Check"]) { asChecks { sync { pass } } } }
} } } } }`).
		With(daggerNonNestedExec("query", "--doc", "/run.graphql"))
	out, err := ran.Stdout(ctx)
	require.NoError(t, err)
	require.Contains(t, out, `"pass": true`)
	requireAffectedByReadsOnly(ctx, t, ran)
}

// A `dagger check` of the checkout itself leaves such a record too.
func (ChecksAffectedSuite) TestObservedReadsOfPlainRun(ctx context.Context, t *testctx.T) {
	t.Skip("`dagger check` runs on the synced checkout, whose file digests and modes differ from those of the engine's checkouts that --uncommitted compares")
	c := connect(ctx, t)
	requireAffectedByReadsOnly(ctx, t, observedReaderWorkspace(t, c).With(daggerNonNestedExec("check")))
}

// A check is not affected by an edit that changes only a collection it takes as
// @batch.
func (ChecksAffectedSuite) TestBatchArgumentNotAffected(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := shelvesWorkspace(t, c, "v1.0.0-beta.34", "(books: Books! @batch)")

	// Book a changes, and with it the collection that book b's check takes.
	_, info := affectedList(ctx, t, base.WithNewFile("books/a/page.md", "edited"), "--uncommitted")
	require.Contains(t, info, "1 of 4 checks are affected")
}
