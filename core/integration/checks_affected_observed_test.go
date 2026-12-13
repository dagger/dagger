package core

// What a check's run leaves out of its identity, --uncommitted and its kin
// leave out too: what a run didn't read of an observed directory, and @batch
// arguments.

import (
	"context"
	"strings"
	"testing"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// observedReaderWorkspace is affectedWorkspace with two committed checks over
// the observed directory data. verify reads data/read and lists data/listed.
// rescued has a complete record of what it read of the observed directory other,
// and none of what it read of data. data is a filtered copy of the workspace's
// root, so that a synced one and the engine's own of the same files are one.
func observedReaderWorkspace(t testing.TB, c *dagger.Client) *core.Container {
	t.Helper()
	return affectedWorkspace(t, c).
		WithNewFile("dagger.toml", `[modules.reader]
source = "./reader-module"
`).
		WithNewFile("reader-module/dagger-module.toml", "name = \"reader\"\nengineVersion = \"v1.0.0-beta.34\"\n[runtime]\nsource = \"dang\"\n").
		WithNewFile("reader-module/main.dang", `type Reader {
  let data: ObservedDirectory!
  let other: ObservedDirectory!
  new(ws: Workspace!) {
    self.data = ws.directory(".", include: ["data/**"]).observed
    self.other = ws.directory("other").observed
    self
  }
  """The run that reads one file of the data, which its caller has made."""
  pub reading: Container! {
    container.from("`+alpineImage+`").
      withMountedObservedDirectory("/src", data).
      withExec(["sh", "-c", "cat /src/data/read >/out; echo /src/data/listed/* >>/out"])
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
  """Passes though its run failed, which may have read anything."""
  pub rescued: Void @check {
    container.from("`+alpineImage+`").
      withMountedObservedDirectory("/other", other).
      withExec(["cat", "/other/read"]).
      sync
    let failure: String = {
      container.from("`+alpineImage+`").
        withMountedObservedDirectory("/src", data).
        withExec(["false"]).
        sync
      ""
    } rescue { err: Error! => err.message }
    null
  }
}`).
		WithNewFile("data/read", "one").
		WithNewFile("data/unread", "one").
		WithNewFile("data/listed/entry", "one").
		WithNewFile("other/read", "one").
		WithExec([]string{"git", "add", "."}).
		WithExec([]string{"git", "commit", "-m", "reader"})
}

// A check over an observed directory is affected only by what a run of it read.
// The run is `dagger check` of the synced checkout, and --uncommitted compares
// two checkouts the engine makes.
func (ChecksAffectedSuite) TestObservedReads(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	ran := observedReaderWorkspace(t, c).With(daggerNonNestedExec("check"))
	row := func(out, description string) string {
		for line := range strings.Lines(out) {
			if strings.Contains(line, description) {
				return line
			}
		}
		return ""
	}
	const verify = "Reads one file of the data."

	// Neither check is affected by a file that none of its runs read, where the
	// run that read other saw all it read.
	_, info := affectedList(ctx, t, ran.WithNewFile("other/unread", "two"), "--uncommitted")
	assert.Contains(t, info, "0 of 2 checks are affected")
	// Only the check that may have read anything is affected by a file the
	// other didn't read, and says which file that is.
	out, info := affectedList(ctx, t, ran.WithNewFile("data/unread", "two"), "--uncommitted")
	require.Contains(t, info, "1 of 2 checks are affected")
	require.Empty(t, row(out, verify))
	assert.Contains(t, out, "depends on `data/unread`")
	// The reason names what the run read, and not what else changed.
	out, info = affectedList(ctx, t, ran.WithNewFile("data/read", "two").WithNewFile("data/unread", "two"), "--uncommitted")
	require.Contains(t, info, "2 of 2 checks are affected")
	require.Contains(t, row(out, verify), "depends on `data/read`")
	require.NotContains(t, row(out, verify), "unread")
	// A listing sees an entry's type, and names the entry that changed it.
	linked := ran.WithExec([]string{"ln", "-sfn", "../read", "data/listed/entry"})
	out, info = affectedList(ctx, t, linked, "--uncommitted")
	require.Contains(t, info, "2 of 2 checks are affected")
	require.Contains(t, row(out, verify), "depends on `data/listed/entry`")
	// Where no recorded run could be used for the files before the change, what the
	// check reads is not known, and the reason says so instead of naming the file.
	committed := ran.WithNewFile("data/read", "base").WithExec([]string{"git", "commit", "-am", "base"})
	out, info = affectedList(ctx, t, committed.WithNewFile("data/read", "two"), "--uncommitted")
	require.Contains(t, info, "2 of 2 checks are affected")
	require.Contains(t, row(out, verify), "no recorded reads are available for this comparison")
	require.NotContains(t, row(out, verify), "depends on")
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
