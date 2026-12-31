package core

// What a check's run leaves out of its identity, --uncommitted and its kin
// leave out too: what a run didn't read of an observed directory, and @batch
// arguments.

import (
	"context"
	"crypto/rand"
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
// The nonce is in the recipe of each exec, so that the engine runs them for this
// workspace, and observes them again, instead of taking the results of another.
func observedReaderWorkspace(t testing.TB, c *dagger.Client, nonce string) *core.Container {
	t.Helper()
	return affectedWorkspace(t, c).
		WithNewFile("dagger.toml", `[modules.reader]
source = "./reader-module"
`).
		WithNewFile("reader-module/dagger-module.toml", "name = \"reader\"\nengineVersion = \"v1.0.2\"\n[runtime]\nsource = \"dang\"\n").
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
      withEnvVariable("NONCE", "`+nonce+`").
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
      withEnvVariable("NONCE", "`+nonce+`").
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
// two checkouts the engine makes. The test needs a record of every exec of the
// run, so it makes the run again where the engine reports one as observed
// incompletely (see observationSink.settle).
func (ChecksAffectedSuite) TestObservedReads(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	sink := newObservationSink(ctx, t, c)
	var ran *core.Container
	sink.settle(ctx, t, func(a *observationAttempt) bool {
		ran = observedReaderWorkspace(t, c, a.nonce).With(sink.cli(core.ReturnTypeSuccess, "check"))
		_, err := ran.Sync(ctx)
		require.NoError(t, err)
		return a.complete()
	})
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
	base := shelvesWorkspace(t, c, "v1.0.2", "(books: Books! @batch)")

	// Book a changes, and with it the collection that book b's check takes.
	_, info := affectedList(ctx, t, base.WithNewFile("books/a/page.md", "edited"), "--uncommitted")
	require.Contains(t, info, "1 of 4 checks are affected")
}

// A check that read what a module's context holds, through a call of its own, is
// affected when the observed directory it was given differs in a file it did not
// read, though an earlier run's record says that file is not read: the record
// is no account of what the check's dependency read.
//
// The dependency reads config.txt with a +defaultPath argument. A check that
// reads only the observed directory is the control, and is not affected. An edit
// of config.txt alone changes no call of either check, so no listing sees it, as
// before records. The test needs a record of every exec of the run, so it makes
// the run again where the engine reports one as observed incompletely (see
// observationSink.settle).
func (ChecksAffectedSuite) TestObservedReadsOfDependencyContext(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	sink := newObservationSink(ctx, t, c)
	toml := func(name string) string {
		return "name = \"" + name + "\"\nengineVersion = \"v1.0.2\"\n[runtime]\nsource = \"dang\"\n"
	}
	const (
		viaDefault = "Reads data and a default path."
		plain      = "Reads data alone."
	)
	var ran *core.Container
	sink.settle(ctx, t, func(a *observationAttempt) bool {
		ran = affectedWorkspace(t, c).
			WithNewFile("dagger.toml", "[modules.reader]\nsource = \"./reader-module\"\n").
			WithNewFile("stamp-module/dagger-module.toml", toml("stamp")).
			WithNewFile("stamp-module/main.dang", `type Stamp {
  pub read(config: File! @defaultPath(path: "/config.txt")): String! { config.contents }
}`).
			WithNewFile("reader-module/dagger-module.toml", toml("reader")+"[[dependencies]]\nname = \"stamp\"\nsource = \"../stamp-module\"\n").
			WithNewFile("reader-module/main.dang", `type Reader {
  let data: ObservedDirectory!
  new(ws: Workspace!) {
    self.data = ws.directory("data").observed
    self
  }
  """`+viaDefault+`"""
  pub viaDefault: Void @check {
    container.from("`+alpineImage+`").
      withEnvVariable("NONCE", "`+a.nonce+`").
      withMountedObservedDirectory("/src", data).
      withExec(["cat", "/src/read"]).
      withExec(["test", stamp.read, "=", "live"]).
      sync
    null
  }
  """`+plain+`"""
  pub plain: Void @check {
    container.from("`+alpineImage+`").
      withEnvVariable("NONCE", "`+a.nonce+`").
      withMountedObservedDirectory("/src", data).
      withExec(["cat", "/src/read"]).
      sync
    null
  }
}`).
			WithNewFile("data/read", "one").
			WithNewFile("data/unread", "one").
			WithNewFile("config.txt", "live").
			WithExec([]string{"git", "add", "."}).
			WithExec([]string{"git", "commit", "-m", "reader"}).
			With(sink.cli(core.ReturnTypeSuccess, "check"))
		_, err := ran.Sync(ctx)
		require.NoError(t, err)
		return a.complete()
	})
	row := func(out, description string) string {
		for line := range strings.Lines(out) {
			if strings.Contains(line, description) {
				return line
			}
		}
		return ""
	}

	// The observed directory differs in a file no run read, and so does the file
	// that only the dependency reads. The record of the check that reads the
	// directory alone holds, and the record of the other does not.
	out, info := affectedList(ctx, t, ran.WithNewFile("config.txt", "edited").WithNewFile("data/unread", "two"), "--uncommitted")
	require.Contains(t, info, "1 of 2 checks are affected")
	require.NotEmpty(t, row(out, viaDefault), "the check that reads the file through a default path is affected")
	require.Empty(t, row(out, plain))

	// An edit of the file of the directory that no run read alone affects the
	// check that read context, and not the control.
	out, info = affectedList(ctx, t, ran.WithNewFile("data/unread", "two"), "--uncommitted")
	require.Contains(t, info, "1 of 2 checks are affected")
	require.NotEmpty(t, row(out, viaDefault))
	require.Empty(t, row(out, plain))
}

// rawWorkspaceModule is a Go module whose check reads one file of its observed
// directory, and then the file flag.txt of the workspace by asking the engine for
// the workspace with a raw query, as module code can with any query. The module
// has no other way to tell which file it reads: no argument of the check says.
const rawWorkspaceModule = `package main

import (
	"context"
	"encoding/json"
	"fmt"

	"dagger/probe/internal/dagger"
	"github.com/Khan/genqlient/graphql"
)

type Probe struct {
	Data *dagger.ObservedDirectory
}

func New(ws *dagger.Workspace) *Probe {
	return &Probe{Data: ws.Directory(".", dagger.WorkspaceDirectoryOpts{Include: []string{"data/**"}}).Observed()}
}

// Reads one file of the observed directory and the flag.
// +check
func (m *Probe) Verify(ctx context.Context) error {
	if _, err := dag.Container().From("` + alpineImage + `").
		WithMountedObservedDirectory("/src", m.Data).
		WithExec([]string{"cat", "/src/data/read"}).
		Sync(ctx); err != nil {
		return err
	}
	var data json.RawMessage
	if err := dag.GraphQLClient().MakeRequest(ctx,
		&graphql.Request{Query: "{currentWorkspace{file(path:\"flag.txt\"){contents}}}"},
		&graphql.Response{Data: &data}); err != nil {
		return err
	}
	var out struct {
		CurrentWorkspace struct{ File struct{ Contents string } }
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return err
	}
	if out.CurrentWorkspace.File.Contents != "one" {
		return fmt.Errorf("the flag is %q", out.CurrentWorkspace.File.Contents)
	}
	return nil
}
`

// A check that passed does not give its pass to a run after the file it read
// with a raw query for the workspace changed, though the observed directory it
// was given differs only in a file it did not read.
func (ChecksAffectedSuite) TestObservedPassRawWorkspaceQueryChangesNoRun(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := gitRepoBase(t, c).
		WithEnvVariable("_EXPERIMENTAL_DAGGER_CLI_BIN", testCLIBinPath).
		With(nonNestedDevEngine(c)).
		// The module's source is in a directory of its own: a module at the root
		// of the repository holds every file in its implementation.
		WithNewFile("dagger.json", `{"name":"probe","engineVersion":"latest","sdk":{"source":"go"},"source":"probe-module"}`).
		// A module no earlier run has seen, so that nothing of it is reused.
		WithNewFile("probe-module/main.go", "// "+rand.Text()+"\n"+rawWorkspaceModule).
		WithNewFile("flag.txt", "one").
		WithNewFile("data/read", "one").
		WithNewFile("data/unread", "one").
		WithExec([]string{"git", "add", "."}).
		WithExec([]string{"git", "commit", "-m", "probe"})
	verify := func(ctr *core.Container) *core.Container {
		return ctr.
			WithEnvVariable("XDG_STATE_HOME", "/tmp").
			WithMountedTemp("/tmp").
			WithExec([]string{"dagger", "--progress=report", "check", "verify"}, core.ContainerWithExecOpts{
				DisableDaggerInDagger: true,
				Expect:                core.ReturnTypeAny,
			})
	}
	exit := func(ctr *core.Container) (int, string) {
		t.Helper()
		code, err := ctr.ExitCode(ctx)
		require.NoError(t, err)
		out, err := ctr.CombinedOutput(ctx)
		require.NoError(t, err)
		t.Logf("dagger check verify: exit %d\n%s", code, out)
		return code, out
	}

	ran := base.With(verify)
	code, out := exit(ran)
	require.Zero(t, code, "the check passes while the flag is one: %s", out)
	edited := ran.WithNewFile("flag.txt", "two").WithNewFile("data/unread", "two").
		// Another session, which asks again.
		WithEnvVariable("ASKED_AGAIN", rand.Text())
	code, out = exit(edited.With(verify))
	require.NotZero(t, code, "the check fails once the flag is two, and does not take the earlier pass")
	// The check read the edited file and reported it, so the failure is not
	// another one, such as an error of the query for the workspace.
	require.Contains(t, out, `the flag is "two"`)
}
