package core

// What a check's identity leaves out, such as what a run did not read of an
// observed directory, is sound only if an edit of what the check did not read
// changes nothing the check says. This test asks that without knowing which
// route a read takes: for each edit of a workspace, the checks of a run that
// reuses what it can must say what a run on an engine that has never seen the
// workspace says, and the listing must name every check whose verdict the edit
// changes.

import (
	"context"
	"crypto/rand"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

// diffChecks are the checks the edits are judged by, as `dagger check` names
// them in its report and as it selects them.
var diffChecks = []string{"Probe.chkRead", "Probe.chkList", "Probe.chkMode", "Probe.chkLink", "Probe.chkCtl", "Probe.chkMany", "App.verifyApp"}

// diffPins are the two checks that share a cache volume. The first fills it
// from a file the second does not read, so the second is run after the first.
var diffPins = []string{"Probe.pinFill", "Probe.pinUse"}

// diffCounted are the checks whose runs the module's log counts.
var diffCounted = []string{"Probe.chkRead", "Probe.chkList", "Probe.chkMode", "Probe.chkLink", "Probe.chkCtl", "Probe.chkMany", "Probe.pinFill", "Probe.pinUse"}

// diffKnown are the checks that an exec of the test can run under.
var diffKnown = append(slices.Clone(diffChecks), diffPins...)

var diffSelect = []string{"dag://#Probe.chkRead", "dag://#Probe.chkList", "dag://#Probe.chkMode", "dag://#Probe.chkLink", "dag://#Probe.chkCtl", "dag://#Probe.chkMany", "dag://#App.verifyApp"}

// diffAlways is the check whose exec the engine always observes incompletely, so
// that it never has a record of what the exec read. Any change of what the
// exec's mount holds runs it again, and the listing names it.
const diffAlways = "Probe.chkMany"

// diffEdit is one edit of the base workspace, and what it must do to the checks.
type diffEdit struct {
	name  string
	apply func(*core.Container) *core.Container
	// affects are the checks whose runs the edit changes: they are listed, and
	// they run again. No other check is listed, and no other of the probe
	// module's, whose runs the test counts, runs again, unless the engine has
	// reported an exec of it as observed incompletely: no record says what such
	// an exec read, so any change of its mount runs it again. diffAlways is one
	// whatever the kernel does, so every edit of the data affects it. The body of
	// App.verifyApp is judged by its verdict and the listing only.
	affects []string
	// flips are the checks whose verdict the edit changes.
	flips []string
	// limits are the checks that keep their verdict though a fresh run's
	// differs, where a documented limit of withMountedObservedDirectory says
	// they may: a cache volume holds what was made of a file the check did not
	// read.
	limits []string
}

// diffProbeModule has one check for each way a run reads an observed
// directory, each of which fails when what it reads is no longer what the base
// holds. chkCtl reads a directory no edit touches. chkMany reads a file after
// it looks up more names than one observation records, so the engine has no
// record of it (diffAlways). Each check records its run in a cache volume of the
// test's own, so a rerun shows.
func diffProbeModule(nonce string) string {
	exec := `container.from("` + alpineImage + `").withMountedObservedDirectory(`
	runs := `container.from("` + alpineImage + `").withMountedCache("/runs", cacheVolume("differential-` + nonce + `"))`
	return "# " + nonce + `
type Probe {
  let data: ObservedDirectory!
  let other: ObservedDirectory!

  new(ws: Workspace!) {
    self.data = ws.directory(".", include: ["data/**"]).observed
    self.other = ws.directory("other").observed
    self
  }

  """Reads a file."""
  pub chkRead: Void @check {
    record("chkRead")
    run("cat /src/data/read | grep -qx one").sync
    null
  }

  """Lists a directory."""
  pub chkList: Void @check {
    record("chkList")
    run("ls /src/data/listed | tr -d '[:space:]' | grep -qx entry").sync
    null
  }

  """Reads a file's mode."""
  pub chkMode: Void @check {
    record("chkMode")
    run("stat -c %a /src/data/script | grep -qx 644").sync
    null
  }

  """Reads where a symlink points."""
  pub chkLink: Void @check {
    record("chkLink")
    run("readlink /src/data/ln | grep -qx read").sync
    null
  }

  """Reads a directory that no edit touches."""
  pub chkCtl: Void @check {
    record("chkCtl")
    ` + exec + `"/other", other).withExec(["sh", "-c", "cat /other/read | grep -qx one"]).sync
    null
  }

  """Looks up more names than one observation records, then reads a file."""
  pub chkMany: Void @check {
    record("chkMany")
    run(": ` + nonce + `; ` + manyLookups("/src/data") + `; cat /src/data/read | grep -qx one").sync
    null
  }

  """Fills a cache volume from a file that nothing else reads."""
  pub pinFill: Void @check {
    record("pinFill")
    ` + exec + `"/src", data).withMountedCache("/v", cacheVolume("differential-pin-` + nonce + `")).withExec(["sh", "-c", "cp /src/data/unread /v/seen"]).sync
    null
  }

  """Reads a file, and what the cache volume holds."""
  pub pinUse: Void @check {
    record("pinUse")
    ` + exec + `"/src", data).withMountedCache("/v", cacheVolume("differential-pin-` + nonce + `")).withExec(["sh", "-c", "cat /src/data/read >/dev/null && cat /v/seen | grep -qx one"]).sync
    null
  }

  """Lists the checks that ran, one line each time."""
  pub runs(at: String!): String! {
    ` + runs + `.withEnvVariable("AT", at).withExec(["sh", "-c", "cat /runs/log"]).stdout
  }

  let run(script: String!): Container! {
    ` + exec + `"/src", data).withExec(["sh", "-c", script])
  }

  let record(name: String!): Void {
    ` + runs + `.withEnvVariable("AT", currentTimestamp).withExec(["sh", "-c", "echo " + name + " >> /runs/log"]).sync
    null
  }
}
`
}

// diffWorkspace is a committed Git repository of the probe module, and of a
// module whose check reads src through its own +defaultPath. engine says which
// engine its client talks to.
func diffWorkspace(t testing.TB, c *dagger.Client, nonce string, engine func(*core.Container) *core.Container) *core.Container {
	t.Helper()
	appToml, appSource := affectedModule("App", "verifyApp", "src", "a.txt", "  pub greeting: String! = \"hello\"\n")
	return gitRepoBase(t, c).
		WithEnvVariable("_EXPERIMENTAL_DAGGER_CLI_BIN", testCLIBinPath).
		With(engine).
		WithNewFile(".gitignore", "*.log\n").
		WithNewFile("dagger.toml", `[modules.app]
source = "./app"
settings.greeting = "hello"

[modules.probe]
source = "./probe-module"
`).
		WithNewFile("app/dagger-module.toml", appToml).
		WithNewFile("app/main.dang", appSource).
		WithNewFile("probe-module/dagger-module.toml", "name = \"probe\"\nengineVersion = \"v1.0.2\"\n[runtime]\nsource = \"dang\"\n").
		WithNewFile("probe-module/main.dang", diffProbeModule(nonce)).
		WithNewFile("src/a.txt", "a").
		WithNewFile("src/b.txt", "b").
		WithNewFile("README.md", "readme").
		WithNewFile("data/read", "one").
		WithNewFile("data/unread", "one").
		WithNewFile("data/listed/entry", "one").
		WithNewFile("data/script", "one").
		WithNewFile("other/read", "one").
		WithExec([]string{"ln", "-s", "read", "data/ln"}).
		WithExec([]string{"git", "branch", "-M", "main"}).
		WithExec([]string{"git", "add", "."}).
		WithExec([]string{"git", "commit", "-m", "base"})
}

// diffCLI runs the dagger CLI, once for each container, and expects it to exit
// as expect says. The checks under test may fail, so their runs take any exit;
// a listing and a read of the log must succeed. A sink, where there is one,
// receives the telemetry of the run, which says which execs the engine observed
// incompletely.
func diffCLI(sink *observationSink, expect core.ReturnType, args ...string) core.WithContainerFunc {
	return func(ctr *core.Container) *core.Container {
		ctr = ctr.WithEnvVariable("CACHE_BUST", rand.Text())
		if sink != nil {
			return ctr.With(sink.cli(expect, append([]string{"--progress=report"}, args...)...))
		}
		return ctr.
			WithEnvVariable("XDG_STATE_HOME", "/tmp").
			WithMountedTemp("/tmp").
			WithExec(append([]string{"dagger", "--progress=report"}, args...), core.ContainerWithExecOpts{
				DisableDaggerInDagger: true,
				Expect:                expect,
			})
	}
}

var (
	// A check's row starts the line. The calls under a failed check are
	// indented, so they are not taken for checks.
	diffVerdictRow = regexp.MustCompile(`(?m)^(✔|✘) ([A-Z]\w*\.[a-z]\w*)\b`)
	diffListedRow  = regexp.MustCompile(`dag://#([A-Z]\w*\.[a-z]\w*)`)
	diffColor      = regexp.MustCompile(`\x1b\[[0-9;]*m`)
)

// diffVerdicts reads which checks passed (true) and failed (false) from the
// report of `dagger check`.
func diffVerdicts(out string) map[string]bool {
	verdicts := map[string]bool{}
	for _, m := range diffVerdictRow.FindAllStringSubmatch(diffColor.ReplaceAllString(out, ""), -1) {
		verdicts[m[2]] = m[1] == "✔"
	}
	return verdicts
}

// diffRuns counts, for each check, the runs of its body that the module's log
// holds.
func diffRuns(ctx context.Context, ctr *core.Container) (map[string]int, error) {
	out, err := ctr.With(diffCLI(nil, core.ReturnTypeSuccess, "call", "probe", "runs", "--at="+rand.Text())).Stdout(ctx)
	if err != nil {
		return nil, err
	}
	runs := map[string]int{}
	for _, name := range strings.Fields(out) {
		runs["Probe."+name]++
	}
	return runs, nil
}

// diffRun runs the checks of ctr on its engine: the checks that read an
// observed directory, then the two that share a cache volume, one after the
// other. It returns their verdicts, the container after the last run, and what
// the runs said. The sink, if any, receives their telemetry.
func diffRun(ctx context.Context, ctr *core.Container, sink *observationSink) (map[string]bool, *core.Container, string, error) {
	verdicts := map[string]bool{}
	var said strings.Builder
	for _, run := range []struct{ selected, reported []string }{
		{diffSelect, diffChecks},
		{[]string{"dag://#Probe.pinFill"}, []string{"Probe.pinFill"}},
		{[]string{"dag://#Probe.pinUse"}, []string{"Probe.pinUse"}},
	} {
		ctr = ctr.With(diffCLI(sink, core.ReturnTypeAny, append([]string{"check"}, run.selected...)...))
		out, err := ctr.CombinedOutput(ctx)
		if err != nil {
			return nil, nil, "", err
		}
		said.WriteString(out)
		got := diffVerdicts(out)
		// A check that is missing from the report has no verdict, and must not
		// count as a failed one.
		if !slices.Equal(slices.Sorted(maps.Keys(got)), slices.Sorted(slices.Values(run.reported))) {
			return nil, nil, "", fmt.Errorf("dagger check %v reported %v, want %v:\n%s",
				run.selected, slices.Sorted(maps.Keys(got)), slices.Sorted(slices.Values(run.reported)), out)
		}
		maps.Copy(verdicts, got)
	}
	return verdicts, ctr, said.String(), nil
}

// diffFresh gives the verdicts of the checks on an engine that has not seen the
// workspace.
func diffFresh(ctx context.Context, t testing.TB, c *dagger.Client, nonce string, edit diffEdit) (map[string]bool, error) {
	svc := devEngineContainerAsService(devEngineContainer(c))
	endpoint, err := serviceEndpointURL(ctx, svc, 1234, "tcp")
	if err != nil {
		return nil, err
	}
	ctr := diffWorkspace(t, c, nonce, func(ctr *core.Container) *core.Container {
		return ctr.
			WithServiceBinding("dev-engine", svc).
			WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", endpoint)
	})
	// An engine that has not seen the workspace has no records to take, so
	// which of its execs it observed incompletely is no matter.
	verdicts, _, _, err := diffRun(ctx, edit.apply(ctr), nil)
	return verdicts, err
}

// Each edit is applied to a workspace whose checks read it in different ways:
// a file, a directory's entries, a file's mode, where a symlink points, and a
// directory a module takes by its own +defaultPath. The workspace the checks
// are given, and the filtered read of it that holds their observed directory,
// are the module's Workspace argument. The runs that reuse what they can are on
// one engine, which has run the base. The oracle is a run on an engine of its
// own for each edit, side by side. Besides what a run must agree with, the test
// pins a documented limit of withMountedObservedDirectory: a cache volume that
// one check filled from a file another does not read.
//
// The engine can observe an exec incompletely (see observed_incomplete_test.go),
// and it keeps no record of what such an exec read. The runs on that engine send
// their telemetry to a sink, which tells which checks' execs were reported. An
// edit may list, and run again, a check that it does not affect only if the
// engine has reported an exec of that check as observed incompletely before. So
// an over-selection of any other check still fails the test. chkMany is one
// whatever the kernel does, which also shows that the reports arrive.
func (ChecksAffectedSuite) TestAffectedAgreesWithAFreshRun(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	nonce := rand.Text()
	edits := []diffEdit{
		{
			name:    "a file a check reads changes",
			apply:   func(ctr *core.Container) *core.Container { return ctr.WithNewFile("data/read", "two") },
			affects: []string{"Probe.chkRead", "Probe.pinUse", diffAlways},
			flips:   []string{"Probe.chkRead", diffAlways},
		},
		{
			name:    "a file appears in a directory a check lists",
			apply:   func(ctr *core.Container) *core.Container { return ctr.WithNewFile("data/listed/two", "two") },
			affects: []string{"Probe.chkList", diffAlways},
			flips:   []string{"Probe.chkList"},
		},
		{
			name: "a file a check reads the mode of becomes executable",
			apply: func(ctr *core.Container) *core.Container {
				return ctr.WithExec([]string{"chmod", "755", "data/script"})
			},
			affects: []string{"Probe.chkMode", diffAlways},
			flips:   []string{"Probe.chkMode"},
		},
		{
			name: "a symlink a check reads points elsewhere",
			apply: func(ctr *core.Container) *core.Container {
				return ctr.WithExec([]string{"ln", "-sfn", "unread", "data/ln"})
			},
			affects: []string{"Probe.chkLink", diffAlways},
			flips:   []string{"Probe.chkLink"},
		},
		{
			name:    "a file of a check's own +defaultPath is removed",
			apply:   func(ctr *core.Container) *core.Container { return ctr.WithoutFile("src/a.txt") },
			affects: []string{"App.verifyApp"},
			flips:   []string{"App.verifyApp"},
		},
		{
			// pinFill reads data/unread, and writes it to a cache volume that
			// pinUse reads without reading data/unread: a documented limit.
			name:    "a file that fills a cache volume is edited",
			apply:   func(ctr *core.Container) *core.Container { return ctr.WithNewFile("data/unread", "two") },
			affects: []string{"Probe.pinFill", diffAlways},
			limits:  []string{"Probe.pinUse"},
		},
		{
			name:  "a file no check reads is edited",
			apply: func(ctr *core.Container) *core.Container { return ctr.WithNewFile("README.md", "two") },
		},
	}

	// The oracle, on an engine of its own for each edit, side by side.
	fresh := make([]map[string]bool, len(edits))
	freshErr := make([]error, len(edits))
	freshCtx, stop := context.WithCancel(ctx)
	var wg sync.WaitGroup
	// A failure below ends the test before the workers do, and they use the
	// client and the test, so they are stopped and joined first.
	defer func() {
		stop()
		wg.Wait()
	}()
	for i, edit := range edits {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fresh[i], freshErr[i] = diffFresh(freshCtx, t, c, nonce, edit)
		}()
	}

	// The run that reuses what it can: one engine, which has run the base. The
	// engine reports the execs of the checks that it observes incompletely,
	// which no record then says what they read of, to the sink.
	sink := newObservationSink(ctx, t, c)
	reported := map[string]bool{}
	// excuse notes the checks whose execs the engine has reported since the last
	// call, and returns them. A report that no check of the test explains fails
	// the test, as no listing could be taken for its effect.
	excuse := func(label string) []string {
		var fresh []string
		for _, exec := range sink.newIncomplete(diffKnown) {
			require.NotEmpty(t, exec.check, "%s: the engine reported an exec that no check of the test ran as observed incompletely: span %s", label, exec.span)
			reported[exec.check] = true
			fresh = append(fresh, exec.check)
		}
		return fresh
	}
	base, ran, baseOut, err := diffRun(ctx, diffWorkspace(t, c, nonce, nonNestedDevEngine(c)), sink)
	require.NoError(t, err)
	t.Logf("base\n%s", baseOut)
	for _, name := range append(slices.Clone(diffChecks), diffPins...) {
		require.True(t, base[name], "the base passes %s", name)
	}
	before, err := diffRuns(ctx, ran)
	require.NoError(t, err)
	for _, name := range diffCounted {
		require.Equal(t, 1, before[name], "the base runs %s once", name)
	}
	// The channel works: the one exec that is always observed incompletely is
	// reported, so that a run which reports nothing means the engine saw nothing
	// wrong.
	t.Logf("base: the engine reported as observed incompletely: %v", excuse("base"))
	require.True(t, reported[diffAlways], "the engine reports the exec of %s, which looks up more names than one observation records, as observed incompletely", diffAlways)

	type incremental struct {
		listed   map[string]bool
		verdicts map[string]bool
		// ran is how many more times each counted check's body ran.
		ran map[string]int
		// excused are the checks that the engine had reported as observed
		// incompletely before the edit was listed. No record says what they read,
		// so the edit runs them again, whatever it changed of their mounts.
		excused map[string]bool
	}
	got := make([]incremental, len(edits))
	for i, edit := range edits {
		got[i].excused = maps.Clone(reported)
		// diffAlways is judged exactly, as the edits' affects say: it is listed
		// when the edit changes what its mount holds, and by no other edit.
		delete(got[i].excused, diffAlways)
		edited := edit.apply(ran)
		listing, err := edited.With(diffCLI(nil, core.ReturnTypeSuccess, "check", "-l", "--uncommitted")).Stdout(ctx)
		require.NoError(t, err, edit.name)
		verdicts, checked, out, err := diffRun(ctx, edited, sink)
		require.NoError(t, err, edit.name)
		t.Logf("%s\n%s\n%s", edit.name, listing, out)
		after, err := diffRuns(ctx, checked)
		require.NoError(t, err, edit.name)
		t.Logf("%s: the engine reported as observed incompletely: %v", edit.name, excuse(edit.name))

		got[i].listed = map[string]bool{}
		for _, m := range diffListedRow.FindAllStringSubmatch(diffColor.ReplaceAllString(listing, ""), -1) {
			got[i].listed[m[1]] = true
		}
		got[i].verdicts = verdicts
		got[i].ran = map[string]int{}
		for _, name := range diffCounted {
			got[i].ran[name] = after[name] - before[name]
		}
		before = after
	}
	wg.Wait()

	for i, edit := range edits {
		t.Run(edit.name, func(ctx context.Context, t *testctx.T) {
			require.NoError(t, freshErr[i])
			require.NotEmpty(t, fresh[i], "the oracle reports verdicts")
			for name := range got[i].listed {
				require.Contains(t, diffKnown, name, "the listing names only the checks of the test")
			}
			for _, name := range append(slices.Clone(diffChecks), diffPins...) {
				if slices.Contains(edit.limits, name) && !got[i].listed[name] {
					// The documented limit: a pass from before the edit, where a fresh
					// run fails. If this stops being so, the limit is gone, and the
					// doc of withMountedObservedDirectory with it. A check that the
					// edit ran again, as it does one that the engine has no record of,
					// says what a fresh run says, which the other branch judges.
					require.True(t, got[i].verdicts[name], "%s passes from its record: the documented limit", name)
					require.False(t, fresh[i][name], "%s fails on a fresh engine", name)
				} else {
					require.Equal(t, fresh[i][name], got[i].verdicts[name],
						"%s says what a run on an engine that has not seen the workspace says", name)
					if fresh[i][name] != base[name] {
						require.True(t, got[i].listed[name], "%s changes its verdict, so the listing names it", name)
					}
				}
				// The listing names the checks the edit affects, and no others but
				// those whose execs the engine reported as observed incompletely.
				require.Empty(t, listingMismatch(name, slices.Contains(edit.affects, name), got[i].listed[name], got[i].excused[name]))
				if slices.Contains(diffCounted, name) {
					// A listed check runs once more, and one that is not listed does not.
					wantRuns := 0
					if got[i].listed[name] {
						wantRuns = 1
					}
					require.Equal(t, wantRuns, got[i].ran[name], "%s runs again %d times", name, wantRuns)
				}
			}
			for _, name := range edit.flips {
				require.NotEqual(t, base[name], fresh[i][name], "the edit changes the verdict of %s", name)
			}
		})
	}
}
