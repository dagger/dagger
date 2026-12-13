package core

// These tests cover a module function's call answered by what the function
// returned at another commit of the Git workspace its module is loaded from,
// when what it read there is the same. Each function of the fixture modules
// returns a random value, so two calls return the same one only when the
// second was answered without running the function. The engine reports what
// the cache decided for each call, which tells such an answer from a call
// that ran.

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"strings"
	"time"

	"dagger.io/dagger/core"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

// A function that reads nothing of its commit is answered at another commit
// by the record of its call, as long as nothing its module runs from has
// changed. A function that reads what the commit decides is not, and nor is
// one given the workspace, since the workspace is its commit. A module that
// runs its functions in a process its entrypoint cannot tell apart from the
// entrypoint's other execs is not answered either.
func (ModuleSuite) TestGitModuleCallAnsweredAtAnotherCommit(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	fixture := func(name string) *core.Directory {
		return core.NewQuery(c).Host().Directory(testDataPath(t, "modules", "go", name))
	}
	// Commit a is the modules and a note. Commit b edits the note only, commit
	// c adds a file to the probe, and commit d adds one to its dependency.
	repoDir := core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		With(gitUserConfig).
		WithWorkdir("/work").
		WithNewFile("dagger.toml", "[modules.probe]\nsource = \".dagger/modules/probe\"\nmain = true\n\n[modules.marked]\nsource = \".dagger/modules/marked\"\n\n[modules.unmarked]\nsource = \".dagger/modules/unmarked\"\n").
		WithDirectory(".dagger/modules/probe", fixture("module-read-reuse")).
		WithDirectory(".dagger/modules/dep", fixture("module-read-reuse-dep")).
		WithDirectory(".dagger/modules/ctor", fixture("module-read-reuse-ctor")).
		// the modules are this test's own, so what they return is not shared
		// with another test's
		WithNewFile(".dagger/modules/probe/nonce.go", "package main\n\nconst nonce = \""+rand.Text()+"\"\n").
		WithNewFile(".dagger/modules/dep/nonce.go", "package main\n\nconst nonce = \""+rand.Text()+"\"\n").
		WithNewFile(".dagger/modules/ctor/nonce.go", "package main\n\nconst nonce = \""+rand.Text()+"\"\n").
		// modules that run their functions in a process their entrypoint
		// starts, one whose entrypoint declares a callDigest and one whose
		// does not
		WithNewFile(".dagger/modules/marked/dagger-module.toml", "name = \"marked\"\n\n[entrypoint]\nkind = \"dang\"\nsource = \"./entrypoint\"\n\n[[dependencies]]\nname = \"dep\"\nsource = \"../dep\"\n").
		WithDirectory(".dagger/modules/marked/entrypoint", core.NewQuery(c).Host().Directory(testDataPath(t, "modules", "dang", "module-read-reuse-marked"))).
		WithNewFile(".dagger/modules/unmarked/dagger-module.toml", "name = \"unmarked\"\n\n[entrypoint]\nkind = \"dang\"\nsource = \"./entrypoint\"\n").
		WithDirectory(".dagger/modules/unmarked/entrypoint", core.NewQuery(c).Host().Directory(testDataPath(t, "modules", "dang", "module-read-reuse-unmarked"))).
		WithNewFile("notes/unrelated.md", "a\n").
		WithExec([]string{"sh", "-c", "git init -q -b main && git add -A && git commit -qm a && git tag a"}).
		WithNewFile("notes/unrelated.md", "b\n").
		WithExec([]string{"sh", "-c", "git add -A && git commit -qm b && git tag b"}).
		WithNewFile(".dagger/modules/probe/edited.go", "package main\n\n// edited at c\n").
		WithExec([]string{"sh", "-c", "git add -A && git commit -qm c && git tag c"}).
		WithNewFile(".dagger/modules/dep/edited.go", "package main\n\n// edited at d\n").
		WithExec([]string{"sh", "-c", "git add -A && git commit -qm d && git tag d"}).
		Directory("/work")
	repo := workspaceSelectionRemoteRepo(ctx, t, c, makeGitDir(c, repoDir, "main"))
	sha := map[string]string{}
	for _, tag := range []string{"a", "b", "c", "d"} {
		var err error
		sha[tag], err = core.NewQuery(c).Git(repo).Ref(tag).CommitSHA(ctx)
		require.NoError(t, err)
	}
	// An image by digest, which no read of the workspace's lock resolves.
	image, err := core.NewQuery(c).Container().From(alpineImage).ImageRef(ctx)
	require.NoError(t, err)
	require.Contains(t, image, "@sha256:")

	cloud := newTelemetrySplitCloud(t, c)
	engine, err := devEngineContainerAsService(telemetrySplitEngineWithoutCloud(c, devEngineContainer(c))).Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = engine.Stop(ctx) })
	client := telemetrySplitClient(ctx, t, c, daggerCliFile(t, c), engine, cloud)

	type span struct {
		SpanID string            `json:"spanID"`
		Name   string            `json:"name"`
		Attrs  map[string]string `json:"attrs"`
	}
	seen := map[string]bool{}
	// readSpans reads the calls of the test's own modules that the engine
	// reported. The file holds every span it reports, thousands of them, which
	// the log of this test would repeat at each read.
	readSpans := func() []span {
		t.Helper()
		raw, err := cloud.reader.
			WithEnvVariable("CACHEBUSTER", rand.Text()).
			WithExec([]string{"sh", "-c", `grep -E '"name":"(Probe|Dep|Ctor|Marked|Unmarked)\.' /events/` + cloud.eventsID + `/v1/traces.json.spans | grep dagger.io/cache.outcome || true`}).
			Stdout(ctx)
		require.NoError(t, err)
		var spans []span
		for line := range strings.SplitSeq(strings.TrimSpace(raw), "\n") {
			if line == "" {
				continue
			}
			var s span
			require.NoError(t, json.Unmarshal([]byte(line), &s))
			spans = append(spans, s)
		}
		return spans
	}
	// callOn runs a function of an object of a module at a tag's commit, in a
	// session of its own, and returns what it returned and what the cache
	// decided for the calls it made, by span name. The path is what the command
	// selects before the function, if the module is not the workspace's main.
	callOn := func(object string, path []string, tag, function string, args ...string) (string, map[string]span) {
		t.Helper()
		field := function
		if before, after, ok := strings.Cut(function, "-"); ok {
			field = before + strings.ToUpper(after[:1]) + after[1:]
		}
		command := append([]string{"/bin/dagger", "call", "-W", repo + "@" + sha[tag]}, path...)
		run := client.
			WithEnvVariable("CACHEBUSTER", rand.Text()).
			WithExec(append(append(command, function), args...), core.ContainerWithExecOpts{
				DisableDaggerInDagger: true,
				Expect:                core.ReturnTypeAny,
			})
		code, err := run.ExitCode(ctx)
		require.NoError(t, err)
		if code != 0 {
			stderr, _ := run.Stderr(ctx)
			require.FailNow(t, "dagger call failed", "%s at %s exited %d: %s", function, tag, code, stderr)
		}
		out, err := run.Stdout(ctx)
		require.NoError(t, err)

		// A span may be exported when it starts and again when it ends; the
		// last export with an outcome is the call's.
		decided := map[string]span{}
		require.Eventually(t, func() bool {
			decided = map[string]span{}
			for _, s := range readSpans() {
				if !seen[s.SpanID] && s.Attrs["dagger.io/cache.outcome"] != "" {
					decided[s.Name] = s
				}
			}
			_, ok := decided[object+"."+field]
			return ok
		}, time.Minute, time.Second, "no span of %s at %s reported what the cache decided", function, tag)
		for name, s := range decided {
			seen[s.SpanID] = true
			t.Logf("%s at %s: %s: outcome %s, route %q, plans checked %q, steps checked %q", function, tag, name,
				s.Attrs["dagger.io/cache.outcome"], s.Attrs["dagger.io/cache.hit.route"],
				s.Attrs["dagger.io/cache.read.plans_checked"], s.Attrs["dagger.io/cache.read.steps_checked"])
		}
		return strings.TrimSpace(out), decided
	}
	call := func(tag, function string, args ...string) (string, map[string]span) {
		t.Helper()
		return callOn("Probe", nil, tag, function, args...)
	}
	// answeredByRecord is a call answered by the one record of the function,
	// which made again the steps of the reads it recorded.
	answeredByRecord := func(t *testctx.T, s span, steps string) {
		t.Helper()
		require.Equal(t, "hit", s.Attrs["dagger.io/cache.outcome"], s.Name)
		require.Equal(t, "read-record", s.Attrs["dagger.io/cache.hit.route"], s.Name)
		require.Equal(t, "1", s.Attrs["dagger.io/cache.read.plans_checked"], s.Name)
		require.Equal(t, steps, s.Attrs["dagger.io/cache.read.steps_checked"], s.Name)
	}
	ran := func(t *testctx.T, s span) {
		t.Helper()
		require.Equal(t, "executed", s.Attrs["dagger.io/cache.outcome"], s.Name)
		require.Empty(t, s.Attrs["dagger.io/cache.hit.route"], s.Name)
	}

	// a function that reads nothing
	atA, spans := call("a", "pure")
	ran(t, spans["Probe.pure"])
	atB, spans := call("b", "pure")
	answeredByRecord(t, spans["Probe.pure"], "0")
	require.Equal(t, atA, atB, "the note changed, which the function did not read")
	atC, spans := call("c", "pure")
	ran(t, spans["Probe.pure"])
	require.NotEqual(t, atA, atC, "the module itself changed")

	// a function given a value
	x, _ := call("a", "echo", "--tag=x")
	xAtB, spans := call("b", "echo", "--tag=x")
	answeredByRecord(t, spans["Probe.echo"], "0")
	require.Equal(t, x, xAtB)
	y, spans := call("b", "echo", "--tag=y")
	ran(t, spans["Probe.echo"])
	require.NotEqual(t, x, y, "another value is another call")

	// a function that runs a container, and one that mounts a cache volume,
	// which no read of the commit decides
	for _, function := range []string{"run", "volume"} {
		first, spans := call("a", function, "--image="+image)
		ran(t, spans["Probe."+function])
		second, spans := call("b", function, "--image="+image)
		answeredByRecord(t, spans["Probe."+function], "0")
		require.Equal(t, first, second, function)
	}

	// a function that calls a function of a module it depends on
	nestedA, spans := call("a", "nested")
	ran(t, spans["Probe.nested"])
	nestedB, spans := call("b", "nested")
	// The record holds the handle to the dependency's module and the call of
	// its function, which was made again at b, where the dependency's call
	// was answered by its own record.
	answeredByRecord(t, spans["Probe.nested"], "2")
	answeredByRecord(t, spans["Dep.pure"], "0")
	require.Equal(t, nestedA, nestedB, "the note changed, which neither function read")
	// The function itself changed, so it runs. The dependency did not, so
	// its call is answered by its own record, and returns what it did.
	nestedC, spans := call("c", "nested")
	ran(t, spans["Probe.nested"])
	answeredByRecord(t, spans["Dep.pure"], "0")
	require.Equal(t, nestedA, nestedC)
	// The dependency changed, so both run.
	nestedD, spans := call("d", "nested")
	ran(t, spans["Probe.nested"])
	ran(t, spans["Dep.pure"])
	require.NotEqual(t, nestedC, nestedD)

	// a function that reads a workspace file it was not given
	note, spans := call("a", "note")
	ran(t, spans["Probe.note"])
	require.True(t, strings.HasSuffix(note, ":a"), note)
	note, spans = call("b", "note")
	require.True(t, strings.HasSuffix(note, ":b"), "the note changed, which the function read: %s", note)
	ran(t, spans["Probe.note"])

	// a function given the workspace
	head, spans := call("a", "head")
	ran(t, spans["Probe.head"])
	require.True(t, strings.HasSuffix(head, ":"+sha["a"]), head)
	head, spans = call("b", "head")
	ran(t, spans["Probe.head"])
	require.True(t, strings.HasSuffix(head, ":"+sha["b"]), "the function ran at the second commit: %s", head)

	// a function of a module whose constructor takes a directory of the
	// repository outside the module, which the commit decides
	read, spans := call("a", "constructed")
	ran(t, spans["Probe.constructed"])
	require.True(t, strings.HasSuffix(read, ":a"), read)
	read, spans = call("b", "constructed")
	ran(t, spans["Probe.constructed"])
	require.True(t, strings.HasSuffix(read, ":b"), "the note changed, which the constructor read: %s", read)

	// what the module is made of is the same at two commits where its files
	// are, and is not at one where they are not, as the functions of a module
	// read it
	statics := func(tag string) []string {
		t.Helper()
		out, spans := call(tag, "statics")
		ran(t, spans["Probe.statics"])
		digests := strings.Fields(out)
		require.Len(t, digests, 3, out)
		return digests
	}
	staticsA, staticsB, staticsC := statics("a"), statics("b"), statics("c")
	for i, what := range []string{"source", "context directory", "generated context directory"} {
		require.Equal(t, staticsA[i], staticsB[i], "the %s of a module whose files did not change", what)
	}
	require.NotEqual(t, staticsA[0], staticsC[0], "the source of a module that has a file more")

	// A module whose entrypoint declares a callDigest runs its function in the
	// one exec the entrypoint marks, so the engine knows which calls are the
	// function's own: a function that reads nothing of the commit is answered
	// at another commit, and what it reads from its process is what its record
	// holds.
	marked := func(tag, function string) (string, span) {
		t.Helper()
		out, spans := callOn("Marked", []string{"marked"}, tag, function)
		return out, spans["Marked."+function]
	}
	markedA, markedSpan := marked("a", "pure")
	ran(t, markedSpan)
	markedB, markedSpan := marked("b", "pure")
	answeredByRecord(t, markedSpan, "0")
	require.Equal(t, markedA, markedB, "the note changed, which the function did not read")
	// The process reads a file of the workspace.
	note, markedSpan = marked("a", "note")
	ran(t, markedSpan)
	require.True(t, strings.HasSuffix(note, ":a"), note)
	note, markedSpan = marked("b", "note")
	ran(t, markedSpan)
	require.True(t, strings.HasSuffix(note, ":b"), "the note changed, which the process read: %s", note)

	// The entrypoint's own code calls a function of a module in the manifest's
	// dependencies, which a manifest with an entrypoint and no SDK lists for
	// the entrypoint alone: the plan is made again from the modules the
	// entrypoint is served, not from those the module's process is.
	markedNestedA, markedSpans := callOn("Marked", []string{"marked"}, "a", "nested")
	ran(t, markedSpans["Marked.nested"])
	markedNestedB, markedSpans := callOn("Marked", []string{"marked"}, "b", "nested")
	answeredByRecord(t, markedSpans["Marked.nested"], "2")
	require.Equal(t, markedNestedA, markedNestedB, "the note changed, which neither function read")
	markedNestedD, markedSpans := callOn("Marked", []string{"marked"}, "d", "nested")
	ran(t, markedSpans["Marked.nested"])
	require.NotEqual(t, markedNestedB, markedNestedD, "the dependency changed")

	// A module whose entrypoint declares no callDigest cannot tell its
	// function's process apart from the other execs the entrypoint starts. An
	// exec the cache answers does not run the process, so what the process
	// reads is not what a record of the call would hold: the call has none.
	unmarked := func(tag string) span {
		t.Helper()
		_, spans := callOn("Unmarked", []string{"unmarked"}, tag, "pure")
		return spans["Unmarked.pure"]
	}
	ran(t, unmarked("a"))
	ran(t, unmarked("b"))
}
