package core

// What a check's run leaves out of its identity, --uncommitted and its kin
// leave out too: what a run didn't read of an observed directory, and @batch
// arguments.

import (
	"context"

	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

// A check over an observed directory is affected only by what a run of it read.
func (ChecksAffectedSuite) TestObservedReads(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	ran := affectedWorkspace(t, c).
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
		WithExec([]string{"git", "commit", "-m", "reader"}).
		// --uncommitted reads both sides from checkouts the engine makes of the
		// repository, whose files everyone can write. The run whose record both
		// sides are held to has to see the same modes.
		WithExec([]string{"chmod", "-R", "a+rwX", "."}).
		With(daggerNonNestedExec("check"))

	_, info := affectedList(ctx, t, ran.WithNewFile("data/unread", "two"), "--uncommitted")
	require.Contains(t, info, "0 of 1 check is affected")
	_, info = affectedList(ctx, t, ran.WithNewFile("data/read", "two"), "--uncommitted")
	require.Contains(t, info, "1 of 1 check is affected")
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
