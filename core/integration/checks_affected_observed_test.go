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
  """The run that reads one file of the data, which its caller has made."""
  pub reading: Container! {
    container.from("`+alpineImage+`").
      withMountedObservedDirectory("/src", data).
      withExec(["sh", "-c", "cat /src/read >/out"])
  }
  """What that run wrote, copied by a container that mounts no data."""
  pub report: Directory! {
    container.from("`+alpineImage+`").
      withFile("/out", reading.file("/out")).
      withExec(["sh", "-c", "mkdir /report && cp /out /report/"]).
      directory("/report")
  }
  """Reads one file of the data."""
  pub verify: Void @check {
    report.file("out").contents
    null
  }
}`).
		WithNewFile("data/read", "one").
		WithNewFile("data/unread", "one").
		WithExec([]string{"git", "add", "."}).
		WithExec([]string{"git", "commit", "-m", "reader"})
}

// A check over an observed directory is affected only by what a run of it read.
// The run is `dagger check` of the synced checkout, and --uncommitted compares
// two checkouts the engine makes.
func (ChecksAffectedSuite) TestObservedReads(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	ran := observedReaderWorkspace(t, c).With(daggerNonNestedExec("check"))

	_, info := affectedList(ctx, t, ran.WithNewFile("data/unread", "two"), "--uncommitted")
	require.Contains(t, info, "0 of 1 check is affected")
	// The reason names what the run read, and not what else changed.
	out, info := affectedList(ctx, t, ran.WithNewFile("data/read", "two").WithNewFile("data/unread", "two"), "--uncommitted")
	require.Contains(t, info, "1 of 1 check is affected")
	require.Contains(t, out, "depends on `data/read`")
	require.NotContains(t, out, "unread")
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
