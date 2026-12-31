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
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/dagger/cmd/codegen/introspection"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

// span is what the engine reported of a call of a module function: what its
// cache decided.
type span struct {
	SpanID   string            `json:"spanID"`
	Name     string            `json:"name"`
	Attrs    map[string]string `json:"attrs"`
	Internal bool              `json:"internal"`
}

// moduleReadReuse is a repository of the fixture modules at several commits, a
// dev engine that reports what its cache decided for each call, and a client of
// the engine that makes calls at a commit and says what the cache decided.
type moduleReadReuse struct {
	// fixture is a fixture module's directory.
	fixture func(name string) *core.Directory
	repoDir *core.Directory
	// repo is the address of the repository, and sha the commit of each tag.
	repo string
	sha  map[string]string
	// image is an image by digest, which no read of the workspace's lock
	// resolves.
	image  string
	client *core.Container
	// target is a repository whose tag t the lock of the workspace pins at
	// commits g and i, and targetSHA the commit of each of its tags (p1, t, u
	// and p3), when the test asked for a lock (withWorkspaceLock).
	target    string
	targetSHA map[string]string

	callAt func(ctr *core.Container, workspace, label, object string, path []string, function string, args ...string) (string, map[string]span)
	callOn func(object string, path []string, tag, function string, args ...string) (string, map[string]span)
	call   func(tag, function string, args ...string) (string, map[string]span)
	// checkOn runs the checks of the workspace at a tag's commit that match the
	// pattern, and says what the cache decided for the calls it made, of the
	// function of the object that the pattern names.
	checkOn func(tag, pattern, object, field string) map[string]span
	// inside is how many calls of a field the engine made for the last
	// command, with the outcome the cache decided for them and the route that
	// answered them: the calls a module loads and a workspace reads, which are
	// counted and not listed. The route is "" for a call that ran.
	inside func(field, outcome, route string) int
	// insideAny is how many calls of a field the engine made, of any outcome.
	insideAny func(field string) int
	// restart stops the engine, which saves its cache, and starts another over
	// the same state, as a restart of its process does, and binds the client to
	// it. Only a test that asked for it (withEngineRestart) may call it.
	restart func()

	// settle marks the spans the engine has reported so far as read, once it has
	// reported all of what the last command made, so that the spans a call of
	// checkOn, callOn or callAt decides on are its own.
	settle func()
	// incomplete is how many execs the engine has reported, in the commands so
	// far, as observed incompletely (incompleteObservationRecord). The engine
	// keeps no record of such an exec, whatever the test expects of it.
	incomplete func() int

	answeredByRecord         func(t *testctx.T, s span, steps string)
	answeredByReplayedRecord func(t *testctx.T, s span)
	ranKept                  func(t *testctx.T, s span)
	ranUnrecorded            func(t *testctx.T, s span, reason, by string)
}

type moduleReadReuseOptions struct{ lock, python, restart, runtime, runtimeReads, observed, beside bool }

type moduleReadReuseOption func(*moduleReadReuseOptions)

// withWorkspaceLock adds a repository whose tags the workspace's lock pins, and
// commits g to m of the workspace that hold the lock: commit g pins the tag t
// at one commit of the repository, h changes a file that is not the lock, i
// pins t at another commit, j has no lock, k changes a file again, and l and m
// have the locks of g and of i again.
func withWorkspaceLock(o *moduleReadReuseOptions) { o.lock = true }

// withPythonProbe makes the repository a workspace of one module written in
// Python, with the commits p1 to p3: p1 adds the module and a file under sub, p2
// edits a file that is not under sub, and p3 edits the file under sub. It has no
// Go module, so a call loads only the Python one.
func withPythonProbe(o *moduleReadReuseOptions) { o.python = true }

// withEngineRestart makes the engine one that keeps its cache across a restart
// (moduleReadReuse.restart).
func withEngineRestart(o *moduleReadReuseOptions) { o.restart = true }

// withEntrypointRuntime makes the repository a workspace of one module whose
// entrypoint declares a runtime member (runtimeEntrypoint), with the commits r1
// to r4: r1 adds the module and a lock that pins the tag alpine:latest at the
// image of alpine:3.19, r2 edits a file that is not the lock, r3 edits only the
// lock, which pins the tag at the image of alpine:3.20, and r4 edits a file that
// is not the lock again. The runtime pulls the tag, and the module's function
// returns the release of the image it got, and a random string of its call.
func withEntrypointRuntime(o *moduleReadReuseOptions) { o.runtime = true }

// withRuntimeReads makes the repository hold two modules whose entrypoints
// declare a runtime member, with the commits s1 and s2, which has the lock of
// withEntrypointRuntime's r1: s1 adds the modules, and s2 edits a file that is
// not the lock. The workspace loads pyshape, whose runtime reads of its module
// only what its files fix, and pulls the tag the lock
// pins. Stamp is loaded from the repository by an address, and its runtime reads
// the commit it is served at. Each module's function returns what its runtime
// holds and a random string of its call.
func withRuntimeReads(o *moduleReadReuseOptions) { o.runtimeReads = true }

// withObservedChecks makes the repository a workspace of one module whose check
// reads a file of an observed directory in an exec, with the commits o1 to o4: o1
// adds the module and the files input/read and input/unread, o2 edits a file
// outside input, o3 edits input/read, and o4 edits input/unread. Each time the
// check's body runs it records the line its exec printed, which is new each time
// the exec runs (observedChecksModule).
func withObservedChecks(o *moduleReadReuseOptions) { o.observed = true }

// withChecksBeside makes the repository a workspace of one module with five
// checks that read a file of an observed directory in an exec: probe, and four
// that first read something else: served serves a module of the module's tree that
// the workspace does not install, and ref and refAgain read the commit of the
// module's Git ref, which lie beside the module in the tree it is loaded from and
// which a commit decides, and context lists the module's context directory, which
// holds the module's own files.
// It has the commits v1 and v2: v1 adds the module, the served module and the
// files input/read and input/unread, and v2 edits input/unread and the served
// module (observedBesideChecksModule).
func withChecksBeside(o *moduleReadReuseOptions) { o.beside = true }

// runtimeCallArgs are the arguments, after fnArgs, that the entrypoint of a
// fixture with a runtime takes: the runtime, and a callDigest that it sets on no
// exec, as the generated entrypoints do for the exec of their module process. An
// entrypoint that declares none takes every exec it starts for its module
// process, the execs its runtime starts too, which a function's call that reads
// the commit has not covered.
const runtimeCallArgs = ", runtime: Container, callDigest: String"

// gitRefVersion is the first API version that serves CurrentModule.gitRef.
const gitRefVersion = "v1.0.0-beta.29"

// readReuseGCThresholdBytes is a size the engine's cache never reaches, so
// that nothing it saves is pruned before the test restarts it.
const readReuseGCThresholdBytes = "1000000000000000"

// newModuleReadReuse makes the repository, starts the engine and connects the
// client. A test makes its own, so that what one test's modules return is not
// shared with another's.
func newModuleReadReuse(ctx context.Context, t *testctx.T, c *dagger.Client, opts ...moduleReadReuseOption) *moduleReadReuse {
	var options moduleReadReuseOptions
	for _, opt := range opts {
		opt(&options)
	}
	fixture := func(name string) *core.Directory {
		return core.NewQuery(c).Host().Directory(testDataPath(t, "modules", "go", name))
	}
	work, tags, target, targetSHA := newModuleReadReuseRepo(ctx, t, c, fixture, options)
	repoDir := work.Directory("/work")
	repo := workspaceSelectionRemoteRepo(ctx, t, c, makeGitDir(c, repoDir, "main"))
	sha := map[string]string{}
	for _, tag := range tags {
		var err error
		sha[tag], err = core.NewQuery(c).Git(repo).Ref(tag).CommitSHA(ctx)
		require.NoError(t, err)
	}
	// An image by digest, which no read of the workspace's lock resolves.
	image, err := core.NewQuery(c).Container().From(alpineImage).ImageRef(ctx)
	require.NoError(t, err)
	require.Contains(t, image, "@sha256:")

	cloud := newTelemetrySplitCloud(t, c)
	var engineOpts []func(*core.Container) *core.Container
	if options.restart {
		engineOpts = append(engineOpts, engineWithConfig(ctx, t,
			engineConfigWithEnabled(true),
			engineConfigWithGC(readReuseGCThresholdBytes, "0", readReuseGCThresholdBytes, "0"),
		))
	}
	engineCtr := telemetrySplitEngineWithoutCloud(c, devEngineContainer(c, engineOpts...))
	engine, err := devEngineContainerAsService(engineCtr).Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = engine.Stop(ctx) })
	cli := daggerCliFile(t, c)
	client := telemetrySplitClient(ctx, t, c, cli, engine, cloud)

	seen := map[string]bool{}
	// readSpans reads the calls of the test's own modules that the engine
	// reported. The file holds every span it reports, thousands of them, which
	// the log of this test would repeat at each read.
	readSpans := func() []span {
		t.Helper()
		raw, err := cloud.reader.
			WithEnvVariable("CACHEBUSTER", rand.Text()).
			WithExec([]string{"sh", "-c", `grep -E '"name":"((Probe|Dep|Ctor|Marked|Unmarked|Test|Holder|ProbeBuilder|Pyprobe|Shared|Pyshape|Stamp|Observed)\.|(Container\.withExec|ModuleSource\.asModule|Workspace\.(file|directory|glob|findUp|findRoots))"|Query\.(test|holder|ctor|observed)")' /events/` + cloud.eventsID + `/v1/traces.json.spans | grep dagger.io/cache.outcome || true`}).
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
	// insideCounts are the calls of the last command that readSpans counts.
	var insideCounts map[string]int
	// runAt runs a command of the client container and returns what it printed
	// and what the cache decided for the calls it made, by span name. The label
	// says where the workspace is, and want is the span of the call it makes
	// that the command is for.
	runAt := func(ctr *core.Container, command []string, label, want string) (string, map[string]span) {
		t.Helper()
		run := ctr.
			WithEnvVariable("CACHEBUSTER", rand.Text()).
			WithExec(command, core.ContainerWithExecOpts{
				DisableDaggerInDagger: true,
				Expect:                core.ReturnTypeAny,
			})
		code, err := run.ExitCode(ctx)
		require.NoError(t, err)
		if code != 0 {
			stderr, _ := run.Stderr(ctx)
			require.FailNow(t, "dagger failed", "%s at %s exited %d: %s", strings.Join(command[1:], " "), label, code, stderr)
		}
		out, err := run.Stdout(ctx)
		require.NoError(t, err)

		// A span may be exported when it starts and again when it ends; the
		// last export with an outcome is the call's. A function's plan asks the
		// cache alone for the calls of the steps it makes again, and an answered
		// question has a span of its own, which the view does not show. When the
		// function runs after that, the call it makes is another span of the same
		// name, which the cache answered by the result the question found. The
		// question's is the span that says which record answered, so the call's
		// does not replace it.
		decided := map[string]span{}
		var fresh []span
		require.Eventually(t, func() bool {
			decided = map[string]span{}
			fresh = nil
			for _, s := range readSpans() {
				if seen[s.SpanID] || s.Attrs["dagger.io/cache.outcome"] == "" {
					continue
				}
				fresh = append(fresh, s)
				if prev, ok := decided[s.Name]; ok && prev.Internal && !s.Internal {
					continue
				}
				decided[s.Name] = s
			}
			_, ok := decided[want]
			return ok
		}, time.Minute, time.Second, "no span of %s at %s reported what the cache decided", want, label)
		// The calls the engine makes for the function, which a module loads and a
		// workspace reads, are counted and not listed: there are many.
		counted := func(name string) bool {
			return name == "ModuleSource.asModule" || name == "Container.withExec" || strings.HasPrefix(name, "Workspace.")
		}
		inside := map[string]int{}
		insideCounts = map[string]int{}
		for _, s := range fresh {
			seen[s.SpanID] = true
			if counted(s.Name) {
				inside[s.Name+": outcome "+s.Attrs["dagger.io/cache.outcome"]+", route "+strconv.Quote(s.Attrs["dagger.io/cache.hit.route"])]++
				insideCounts[s.Name+"/"+s.Attrs["dagger.io/cache.outcome"]+"/"+s.Attrs["dagger.io/cache.hit.route"]]++
			}
		}
		for name, s := range decided {
			if counted(name) {
				continue
			}
			t.Logf("%s at %s: %s: internal %t, outcome %s, route %q, plans checked %q, steps checked %q, unrecorded %q by %q", want, label, name,
				s.Internal, s.Attrs["dagger.io/cache.outcome"], s.Attrs["dagger.io/cache.hit.route"],
				s.Attrs["dagger.io/cache.read.plans_checked"], s.Attrs["dagger.io/cache.read.steps_checked"],
				s.Attrs["dagger.io/cache.read.unrecorded"], s.Attrs["dagger.io/cache.read.unrecorded_call"])
		}
		for what, n := range inside {
			t.Logf("%s at %s: %d x %s", want, label, n, what)
		}
		delete(decided, "ModuleSource.asModule")
		for name := range decided {
			if strings.HasPrefix(name, "Workspace.") {
				delete(decided, name)
			}
		}
		return strings.TrimSpace(out), decided
	}
	// callAt runs a function of an object of a module from a client container,
	// in the workspace, in a session of its own, and returns what it returned
	// and what the cache decided for the calls it made, by span name. The path
	// is what the command takes before the function, if the module is not the
	// workspace's main: its name, or the flag that loads it. The label says
	// where the workspace is.
	callAt := func(ctr *core.Container, workspace, label, object string, path []string, function string, args ...string) (string, map[string]span) {
		t.Helper()
		words := strings.Split(function, "-")
		field := words[0]
		for _, word := range words[1:] {
			field += strings.ToUpper(word[:1]) + word[1:]
		}
		command := append([]string{"/bin/dagger", "call", "-W", workspace}, path...)
		return runAt(ctr, append(append(command, function), args...), label, object+"."+field)
	}
	// callOn is callAt for the workspace at a tag's commit of the repository.
	callOn := func(object string, path []string, tag, function string, args ...string) (string, map[string]span) {
		t.Helper()
		return callAt(client, repo+"@"+sha[tag], tag, object, path, function, args...)
	}
	call := func(tag, function string, args ...string) (string, map[string]span) {
		t.Helper()
		return callOn("Probe", nil, tag, function, args...)
	}
	// checkOn runs the checks of the workspace at a tag's commit that match the
	// patterns, which are the words of its second argument, in one session.
	checkOn := func(tag, patterns, object, field string) map[string]span {
		t.Helper()
		command := append([]string{"/bin/dagger", "check", "-W", repo + "@" + sha[tag]}, strings.Fields(patterns)...)
		_, spans := runAt(client, command, tag, object+"."+field)
		return spans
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
	// answeredByReplayedRecord is answeredByRecord for a function whose plan is
	// made of steps that its generator decides, so that a test of this
	// repository does not know how many there are: it checks that some were
	// made again, which tells a replay from an empty plan.
	answeredByReplayedRecord := func(t *testctx.T, s span) {
		t.Helper()
		require.Equal(t, "hit", s.Attrs["dagger.io/cache.outcome"], s.Name)
		require.Equal(t, "read-record", s.Attrs["dagger.io/cache.hit.route"], s.Name)
		require.Equal(t, "1", s.Attrs["dagger.io/cache.read.plans_checked"], s.Name)
		steps, err := strconv.Atoi(s.Attrs["dagger.io/cache.read.steps_checked"])
		require.NoError(t, err, s.Name)
		require.Positive(t, steps, s.Name)
	}
	ran := func(t *testctx.T, s span) {
		t.Helper()
		require.Equal(t, "executed", s.Attrs["dagger.io/cache.outcome"], s.Name)
		require.Empty(t, s.Attrs["dagger.io/cache.hit.route"], s.Name)
	}
	// ranKept is a call that ran and kept a record of what its function read,
	// so its span reports no reason for having none, and the result it made.
	// A span that says the call ran and names no result is not the call's: it
	// is a question that the cache was asked, and was answered no.
	ranKept := func(t *testctx.T, s span) {
		t.Helper()
		ran(t, s)
		require.NotEmpty(t, s.Attrs["dagger.io/cache.result.id"], s.Name)
		require.Empty(t, s.Attrs["dagger.io/cache.read.unrecorded"], s.Name)
		require.Empty(t, s.Attrs["dagger.io/cache.read.unrecorded_call"], s.Name)
	}
	// ranUnrecorded is a call that ran and kept no record: its span says why,
	// and which call its function made ended its chance of one, when one did.
	ranUnrecorded := func(t *testctx.T, s span, reason, by string) {
		t.Helper()
		ran(t, s)
		require.Equal(t, reason, s.Attrs["dagger.io/cache.read.unrecorded"], s.Name)
		if by == "" {
			require.NotContains(t, s.Attrs, "dagger.io/cache.read.unrecorded_call", s.Name)
		} else {
			require.Equal(t, by, s.Attrs["dagger.io/cache.read.unrecorded_call"], s.Name)
		}
	}

	h := &moduleReadReuse{
		fixture: fixture, repoDir: repoDir, repo: repo, sha: sha, image: image, client: client,
		target: target, targetSHA: targetSHA,
		callAt: callAt, callOn: callOn, call: call, checkOn: checkOn,
		answeredByRecord: answeredByRecord, answeredByReplayedRecord: answeredByReplayedRecord,
		ranKept: ranKept, ranUnrecorded: ranUnrecorded,
		inside: func(field, outcome, route string) int { return insideCounts[field+"/"+outcome+"/"+route] },
		insideAny: func(field string) int {
			n := 0
			for key, count := range insideCounts {
				if strings.HasPrefix(key, field+"/") {
					n += count
				}
			}
			return n
		},
	}
	h.settle = func() {
		t.Helper()
		// A command's spans may be reported after it ends: read until a read finds
		// nothing new.
		for quiet := 0; quiet < 2; {
			fresh := 0
			for _, s := range readSpans() {
				if !seen[s.SpanID] {
					seen[s.SpanID] = true
					fresh++
				}
			}
			if fresh == 0 {
				quiet++
			} else {
				quiet = 0
			}
			time.Sleep(time.Second)
		}
	}
	h.incomplete = func() int {
		t.Helper()
		return incompleteObservations(ctx, t, cloud)
	}
	h.restart = func() {
		t.Helper()
		_, err := engine.Stop(ctx)
		require.NoError(t, err, "stop the engine, which saves its cache")
		// A service of another identity is another process, over the same state
		// volume.
		engine, err = devEngineContainerAsService(engineCtr.WithEnvVariable("ENGINE_RESTART", rand.Text())).Start(ctx)
		require.NoError(t, err)
		client = telemetrySplitClient(ctx, t, c, cli, engine, cloud)
		h.client = client
	}
	return h
}

// incompleteObservations is how many log records of the cloud report an exec as
// observed incompletely (incompleteObservationRecord).
func incompleteObservations(ctx context.Context, t *testctx.T, cloud telemetrySplitCloud) int {
	t.Helper()
	count := func() int {
		out, err := cloud.reader.
			WithEnvVariable("CACHEBUSTER", rand.Text()).
			WithExec([]string{"sh", "-c", `grep -cF '` + incompleteObservationRecord + `' /events/` + cloud.eventsID + `/v1/logs.json.records 2>/dev/null || true`}).
			Stdout(ctx)
		require.NoError(t, err)
		out = strings.TrimSpace(out)
		if out == "" {
			return 0
		}
		n, err := strconv.Atoi(out)
		require.NoError(t, err)
		return n
	}
	// The logs of a command may be reported after it ends: read until two reads
	// agree.
	n := count()
	for {
		time.Sleep(time.Second)
		next := count()
		if next == n {
			return n
		}
		n = next
	}
}

// newModuleReadReuseRepo builds the repository container and commit tags for
// newModuleReadReuse, plus any lock-target repository when options.lock is set.
func newModuleReadReuseRepo(
	ctx context.Context,
	t *testctx.T,
	c *dagger.Client,
	fixture func(string) *core.Directory,
	options moduleReadReuseOptions,
) (work *core.Container, tags []string, target string, targetSHA map[string]string) {
	// The repository whose tags the workspace's lock pins, if the test has a
	// lock: tag t is the live commit, and p1 and p3 are the commits the lock
	// pins it at. The probe's code names it.
	targetSHA = map[string]string{}
	if options.lock {
		targetDir := core.NewQuery(c).Container().From(alpineImage).
			WithExec([]string{"apk", "add", "git"}).
			With(gitUserConfig).
			WithWorkdir("/work").
			WithNewFile("README.md", "1\n").
			WithExec([]string{"sh", "-c", "git init -q -b main && git add -A && git commit -qm c1 && git tag p1"}).
			WithNewFile("README.md", "2\n").
			WithExec([]string{"sh", "-c", "git add -A && git commit -qm c2 && git tag t && git tag u"}).
			WithNewFile("README.md", "3\n").
			WithExec([]string{"sh", "-c", "git add -A && git commit -qm c3 && git tag p3"}).
			Directory("/work")
		target = workspaceSelectionRemoteRepo(ctx, t, c, makeGitDir(c, targetDir, "main"))
		for _, tag := range []string{"p1", "t", "u", "p3"} {
			var err error
			targetSHA[tag], err = core.NewQuery(c).Git(target).Tag(tag).CommitSHA(ctx)
			require.NoError(t, err)
		}
	}
	lockPinning := func(commit string) string {
		lock := workspace.NewLock()
		require.NoError(t, lock.SetLookup(workspace.CoreLockNamespace, workspace.LockOperationGitSHA, []any{target, "refs/tags/t"}, commit))
		data, err := lock.Marshal()
		require.NoError(t, err)
		return string(data)
	}
	// Commit a is the modules and a note. Commit a2 adds notes/other.md beside
	// the note, a file that no module reads, commit b edits the note, commit c adds a
	// file to the probe, commit d adds one to its dependency, commit e adds a
	// file to the repository that no module reads, and commit f edits two modules
	// of the tree that the probe serves.
	work = core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		With(gitUserConfig).
		WithWorkdir("/work").
		WithNewFile("dagger.toml", "[modules.probe]\nsource = \".dagger/modules/probe\"\nmain = true\n\n[modules.marked]\nsource = \".dagger/modules/marked\"\n\n[modules.unmarked]\nsource = \".dagger/modules/unmarked\"\n\n[modules.test]\nsource = \".dagger/modules/cache-random\"\n\n[modules.holder]\nsource = \".dagger/modules/holder\"\n").
		WithDirectory(".dagger/modules/probe", fixture("module-read-reuse")).
		WithDirectory(".dagger/modules/dep", fixture("module-read-reuse-dep")).
		WithDirectory(".dagger/modules/ctor", fixture("module-read-reuse-ctor")).
		WithDirectory(".dagger/modules/holder", fixture("module-read-reuse-holder")).
		// the modules are this test's own, so what they return is not shared
		// with another test's
		WithNewFile(".dagger/modules/probe/nonce.go", "package main\n\nconst nonce = \""+rand.Text()+"\"\n").
		WithNewFile(".dagger/modules/dep/nonce.go", "package main\n\nconst nonce = \""+rand.Text()+"\"\n").
		WithNewFile(".dagger/modules/ctor/nonce.go", "package main\n\nconst nonce = \""+rand.Text()+"\"\n").
		WithNewFile(".dagger/modules/holder/nonce.go", "package main\n\nconst nonce = \""+rand.Text()+"\"\n").
		WithNewFile(".dagger/modules/probe/target.go", "package main\n\nconst lockTarget = \""+target+"\"\n\nconst lockImage = \""+alpineImage+"\"\n").
		// a module with the entrypoint the engine generates for a Go module,
		// as the modules of dagger/dagger have, and so a module the Go module
		// it depends on builds
		WithDirectory(".dagger/modules/cache-random", fixture("cache-random").WithoutFile("dagger.toml")).
		WithNewFile(".dagger/modules/cache-random/nonce.go", "package main\n\nconst nonce = \""+rand.Text()+"\"\n").
		// modules that run their functions in a process their entrypoint
		// starts, one whose entrypoint declares a callDigest and one whose
		// does not
		WithNewFile(".dagger/modules/marked/dagger-module.toml", "name = \"marked\"\n\n[entrypoint]\nkind = \"dang\"\nsource = \"./entrypoint\"\n\n[[dependencies]]\nname = \"dep\"\nsource = \"../dep\"\n").
		WithDirectory(".dagger/modules/marked/entrypoint", core.NewQuery(c).Host().Directory(testDataPath(t, "modules", "dang", "module-read-reuse-marked"))).
		WithNewFile(".dagger/modules/unmarked/dagger-module.toml", "name = \"unmarked\"\n\n[entrypoint]\nkind = \"dang\"\nsource = \"./entrypoint\"\n").
		WithDirectory(".dagger/modules/unmarked/entrypoint", core.NewQuery(c).Host().Directory(testDataPath(t, "modules", "dang", "module-read-reuse-unmarked"))).
		// a module of the tree that the workspace does not load, which a function
		// serves, so that no client of the workspace is served it
		WithExec([]string{"sh", "-c", "cp -r .dagger/modules/unmarked .dagger/modules/aux && grep -rl -i unmarked .dagger/modules/aux | xargs sed -i 's/Unmarked/Aux/g; s/unmarked/aux/g'"}).
		WithNewFile("notes/unrelated.md", "a\n").
		WithExec([]string{"sh", "-c", "git init -q -b main && git add -A && git commit -qm a && git tag a"}).
		WithNewFile("notes/other.md", "x\n").
		WithExec([]string{"sh", "-c", "git add -A && git commit -qm a2 && git tag a2"}).
		WithNewFile("notes/unrelated.md", "b\n").
		WithExec([]string{"sh", "-c", "git add -A && git commit -qm b && git tag b"}).
		WithNewFile(".dagger/modules/probe/edited.go", "package main\n\n// edited at c\n").
		WithExec([]string{"sh", "-c", "git add -A && git commit -qm c && git tag c"}).
		WithNewFile(".dagger/modules/dep/edited.go", "package main\n\n// edited at d\n").
		WithExec([]string{"sh", "-c", "git add -A && git commit -qm d && git tag d"}).
		WithNewFile("README.md", "e\n").
		WithExec([]string{"sh", "-c", "git add -A && git commit -qm e && git tag e"}).
		WithExec([]string{"sh", "-c", "for m in marked aux; do echo '# edited at f' >> .dagger/modules/$m/entrypoint/main.dang; done && git add -A && git commit -qm f && git tag f"})
	tags = []string{"a", "a2", "b", "c", "d", "e", "f"}
	if options.lock {
		work = work.
			WithNewFile("dagger.lock", lockPinning(targetSHA["p1"])).
			WithExec([]string{"sh", "-c", "git add -A && git commit -qm g && git tag g"}).
			WithNewFile("notes/unrelated.md", "h\n").
			WithExec([]string{"sh", "-c", "git add -A && git commit -qm h && git tag h"}).
			WithNewFile("dagger.lock", lockPinning(targetSHA["p3"])).
			WithExec([]string{"sh", "-c", "git add -A && git commit -qm i && git tag i"}).
			WithExec([]string{"sh", "-c", "git rm -q dagger.lock && git commit -qm j && git tag j"}).
			WithNewFile("notes/unrelated.md", "k\n").
			WithExec([]string{"sh", "-c", "git add -A && git commit -qm k && git tag k"}).
			WithNewFile("dagger.lock", lockPinning(targetSHA["p1"])).
			WithExec([]string{"sh", "-c", "git add -A && git commit -qm l && git tag l"}).
			WithNewFile("dagger.lock", lockPinning(targetSHA["p3"])).
			WithExec([]string{"sh", "-c", "git add -A && git commit -qm m && git tag m"})
		tags = append(tags, "g", "h", "i", "j", "k", "l", "m")
	}
	if options.python {
		// The Go modules above are not built: the container is a plan that
		// nothing evaluates.
		work = core.NewQuery(c).Container().From(alpineImage).
			WithExec([]string{"apk", "add", "git"}).
			With(gitUserConfig).
			WithWorkdir("/work").
			WithNewFile("dagger.toml", "[modules.pyprobe]\nsource = \".dagger/modules/pyprobe\"\nmain = true\n").
			WithDirectory(".dagger/modules/pyprobe", core.NewQuery(c).Host().Directory(testDataPath(t, "modules", "python", "module-read-reuse-python"))).
			// the module is this test's own, so what it returns is not shared
			// with another test's
			WithNewFile(".dagger/modules/pyprobe/src/pyprobe/nonce.py", "NONCE = \""+rand.Text()+"\"\n").
			WithNewFile("sub/x.txt", "one\n").
			WithNewFile("notes/unrelated.md", "p1\n").
			WithExec([]string{"sh", "-c", "git init -q -b main && git add -A && git commit -qm p1 && git tag p1"}).
			WithNewFile("notes/unrelated.md", "p2\n").
			WithExec([]string{"sh", "-c", "git add -A && git commit -qm p2 && git tag p2"}).
			WithNewFile("sub/x.txt", "three\n").
			WithExec([]string{"sh", "-c", "git add -A && git commit -qm p3 && git tag p3"})
		tags = []string{"p1", "p2", "p3"}
	}
	// The lock that pins the tag alpine:latest at the image of an address.
	imagePinning := func(address string) string {
		imageRef, err := core.NewQuery(c).Container().From(address).ImageRef(ctx)
		require.NoError(t, err)
		_, digest, found := strings.Cut(imageRef, "@")
		require.True(t, found, imageRef)
		return mustMarshalOCISHALock(t, digest)
	}
	if options.runtime {
		entrypoint := fmt.Sprintf(runtimeEntrypoint,
			`container
      .from("alpine:latest")
      .withExec(["sh", "-c", "tr -d '\\n' < /etc/alpine-release > /built"])`,
			runtimeCallArgs,
			`(if (runtime == null) { "no runtime" } else { runtime.file("/built").contents })`)
		commit := func(tag string) []string {
			return []string{"sh", "-c", "git add -A && git commit -qm " + tag + " && git tag " + tag}
		}
		work = core.NewQuery(c).Container().From(alpineImage).
			WithExec([]string{"apk", "add", "git"}).
			With(gitUserConfig).
			WithWorkdir("/work").
			WithNewFile("dagger.toml", "[modules.shared]\nsource = \".dagger/modules/shared\"\nmain = true\n").
			WithNewFile(".dagger/modules/shared/dagger-module.toml", runtimeModuleManifest).
			WithNewFile(".dagger/modules/shared/entrypoint/main.dang", entrypoint).
			// the module is this test's own, so what it returns is not shared
			// with another test's
			WithNewFile(".dagger/modules/shared/nonce", rand.Text()).
			WithNewFile(workspace.LockFileName, imagePinning("alpine:3.19")).
			WithNewFile("notes/unrelated.md", "r1\n").
			WithExec([]string{"sh", "-c", "git init -q -b main"}).
			WithExec(commit("r1")).
			WithNewFile("notes/unrelated.md", "r2\n").
			WithExec(commit("r2")).
			WithNewFile(workspace.LockFileName, imagePinning("alpine:3.20")).
			WithExec(commit("r3")).
			WithNewFile("notes/unrelated.md", "r4\n").
			WithExec(commit("r4"))
		tags = []string{"r1", "r2", "r3", "r4"}
	}
	if options.runtimeReads {
		// The module of each name has an object of its own, which its
		// entrypoint's types name.
		module := func(ctr *core.Container, name, api, runtime string) *core.Container {
			object := strings.ToUpper(name[:1]) + name[1:]
			entrypoint := strings.ReplaceAll(fmt.Sprintf(runtimeEntrypoint, runtime, runtimeCallArgs,
				`(if (runtime == null) { "no runtime" } else { runtime.file("/built").contents })`), "Shared", object)
			dir := ".dagger/modules/" + name
			return ctr.
				WithNewFile(dir+"/dagger-module.toml", strings.Replace(runtimeModuleManifest, `name = "shared"`, "name = "+strconv.Quote(name), 1)).
				WithNewFile(dir+"/entrypoint/main.dang", entrypoint).
				WithNewFile(dir+"/entrypoint/dang.toml", runtimeModuleDangToml("2.1", api)).
				// the module is this test's own, so what it returns is not shared
				// with another test's
				WithNewFile(dir+"/nonce", rand.Text())
		}
		work = core.NewQuery(c).Container().From(alpineImage).
			WithExec([]string{"apk", "add", "git"}).
			With(gitUserConfig).
			WithWorkdir("/work").
			WithNewFile("dagger.toml", "[modules.pyshape]\nsource = \".dagger/modules/pyshape\"\nmain = true\n").
			// a runtime that reads only static fields of its module, built on the
			// image its tag pins
			With(func(ctr *core.Container) *core.Container {
				return module(ctr, "pyshape", namingCut, `container
      .from("alpine:latest")
      .withMountedDirectory("/context", currentModule.contextDirectory)
      .withMountedDirectory("/source", currentModule.source)
      .withNewFile("/subpath", currentModule.sourceSubpath)
      .withNewFile("/names", currentModule.naming.typeNames(names: ["Thing"]).join(","))
      .withNewFile("/built", Random.string)`)
			}).
			// the commit its module is served at, which is in what it builds: a
			// module loaded from the repository by an address, which a call
			// names with the commit
			With(func(ctr *core.Container) *core.Container {
				return module(ctr, "stamp", gitRefVersion, `container.withNewFile("/built", currentModule.gitRef!.commitSha + "-" + Random.string)`)
			}).
			WithNewFile(workspace.LockFileName, imagePinning("alpine:3.19")).
			WithNewFile("notes/unrelated.md", "s1\n").
			WithExec([]string{"sh", "-c", "git init -q -b main && git add -A && git commit -qm s1 && git tag s1"}).
			WithNewFile("notes/unrelated.md", "s2\n").
			WithExec([]string{"sh", "-c", "git add -A && git commit -qm s2 && git tag s2"})
		tags = []string{"s1", "s2"}
	}
	if options.observed {
		commit := func(tag string) []string {
			return []string{"sh", "-c", "git add -A && git commit -qm " + tag + " && git tag " + tag}
		}
		work = core.NewQuery(c).Container().From(alpineImage).
			WithExec([]string{"apk", "add", "git"}).
			With(gitUserConfig).
			WithWorkdir("/work").
			WithNewFile("dagger.toml", "[modules.observed]\nsource = \".dagger/modules/observed\"\nmain = true\n").
			WithNewFile(".dagger/modules/observed/dagger-module.toml", "name = \"observed\"\nengineVersion = \"v1.0.2\"\n[runtime]\nsource = \"dang\"\n").
			WithNewFile(".dagger/modules/observed/main.dang", observedChecksModule(rand.Text())).
			WithNewFile("input/read", "one").
			WithNewFile("input/unread", "a").
			WithNewFile("notes/unrelated.md", "o1\n").
			WithExec([]string{"sh", "-c", "git init -q -b main"}).
			WithExec(commit("o1")).
			WithNewFile("notes/unrelated.md", "o2\n").
			WithExec(commit("o2")).
			WithNewFile("input/read", "two").
			WithExec(commit("o3")).
			WithNewFile("input/unread", "b").
			WithExec(commit("o4"))
		tags = []string{"o1", "o2", "o3", "o4"}
	}
	if options.beside {
		commit := func(tag string) []string {
			return []string{"sh", "-c", "git add -A && git commit -qm " + tag + " && git tag " + tag}
		}
		// The served module is not installed in dagger.toml, so nothing but the
		// check's body serves it.
		sibling := func(message string) string {
			return strings.ReplaceAll(serveModuleHelloSource, "hi from hello", message)
		}
		work = core.NewQuery(c).Container().From(alpineImage).
			WithExec([]string{"apk", "add", "git"}).
			With(gitUserConfig).
			WithWorkdir("/work").
			WithNewFile("dagger.toml", "[modules.observed]\nsource = \".dagger/modules/observed\"\nmain = true\n").
			WithNewFile(".dagger/modules/observed/dagger-module.toml", "name = \"observed\"\nengineVersion = \"v1.0.2\"\n[runtime]\nsource = \"dang\"\n").
			WithNewFile(".dagger/modules/observed/main.dang", observedBesideChecksModule(rand.Text())).
			WithNewFile(".dagger/modules/sibling/dagger-module.toml", serveModuleHelloManifest).
			WithNewFile(".dagger/modules/sibling/main.dang", sibling("hi from v1")).
			WithNewFile("input/read", "one").
			WithNewFile("input/unread", "a").
			WithExec([]string{"sh", "-c", "git init -q -b main"}).
			WithExec(commit("v1")).
			WithNewFile(".dagger/modules/sibling/main.dang", sibling("hi from v2")).
			WithNewFile("input/unread", "b").
			WithExec(commit("v2"))
		tags = []string{"v1", "v2"}
	}
	return work, tags, target, targetSHA
}

// observedChecksModule is a Dang module whose check reads input/read of its
// workspace through an observed directory, in an exec that prints the file and
// a number that is new each time the exec runs. The check's body records what
// the exec printed, so the log of runs says each time the body ran, and whether
// its exec ran or was answered with the output of an earlier run.
func observedChecksModule(nonce string) string {
	runs := `container.from("` + alpineImage + `").withMountedCache("/runs", cacheVolume("observed-` + nonce + `"))`
	return "# " + nonce + `
type Observed {
  let data: ObservedDirectory!

  new(ws: Workspace!) {
    self.data = ws.directory("input").observed
    self
  }

  """Reads input/read in an exec, and records what it printed."""
  pub probe: Void @check {
    let printed = container.from("` + alpineImage + `").
      withEnvVariable("NONCE", "` + nonce + `").
      withMountedObservedDirectory("/src", data).
      withExec(["sh", "-c", "printf '%s %s' $(cat /src/read) $(od -An -tx1 -N6 /dev/urandom | tr -d ' \n')"]).
      stdout
    record(printed)
    null
  }

  """Lists what the check recorded, one line each time its body ran."""
  pub runs(at: String!): String! {
    ` + runs + `.withEnvVariable("AT", at).withExec(["sh", "-c", "cat /runs/log"]).stdout
  }

  let record(line: String!): Void {
    ` + runs + `.withEnvVariable("AT", currentTimestamp).withExec(["sh", "-c", "echo " + line + " >> /runs/log"]).sync
    null
  }
}
`
}

// observedBesideChecksModule is observedChecksModule with five checks: probe, and
// four that read something else before they do what probe does: served serves the
// module in .dagger/modules/sibling of its workspace, context lists the module's
// context directory, and ref and refAgain read the commit of the module's Git ref.
// Each check records its name, what the exec printed, and what it read.
func observedBesideChecksModule(nonce string) string {
	runs := `container.from("` + alpineImage + `").withMountedCache("/runs", cacheVolume("observed-` + nonce + `"))`
	// before is what the body does first, and read the Dang expression of what it
	// read there, which the body records beside what the exec printed.
	check := func(name, doc, before, read string) string {
		if read != "" {
			read = " + \" \" + " + read
		}
		return `
  """` + doc + `"""
  pub ` + name + `: Void @check {
` + before + `    let printed = container.from("` + alpineImage + `").
      withEnvVariable("NONCE", "` + nonce + `").
      withMountedObservedDirectory("/src", data).
      withExec(["sh", "-c", "printf '%s %s' $(cat /src/read) $(od -An -tx1 -N6 /dev/urandom | tr -d ' \n')"]).
      stdout
    record("` + name + ` " + printed` + read + `)
    null
  }
`
	}
	return "# " + nonce + `
type Observed {
  let data: ObservedDirectory!

  new(ws: Workspace!) {
    self.data = ws.directory("input").observed
    self
  }
` + check("probe", "Reads input/read in an exec, and records what it printed.", "", "") +
		check("served", "Serves a module of its workspace, then does what probe does.", `    serveModule("/.dagger/modules/sibling")
`, "") +
		check("context", "Reads a file of its module's context directory, then does what probe does.", `    let beside = currentModule.contextDirectory.entries.join(",")
`, "beside") +
		check("ref", "Reads the commit of its module's Git ref, then does what probe does.", `    let commit = currentModule.gitRef!.commitSha
`, "commit") +
		check("refAgain", "Does what ref does, after ref did, so that the ref is the cache's.", `    let commit = currentModule.gitRef!.commitSha
`, "commit") + `
  """Lists what the checks recorded, one line each time a body ran."""
  pub runs(at: String!): String! {
    ` + runs + `.withEnvVariable("AT", at).withExec(["sh", "-c", "cat /runs/log"]).stdout
  }

  let record(line: String!): Void {
    ` + runs + `.withEnvVariable("AT", currentTimestamp).withExec(["sh", "-c", "echo " + line + " >> /runs/log"]).sync
    null
  }
}
`
}

// A function that reads nothing of its commit is answered at another commit
// by the record of its call, as long as nothing its module runs from has
// changed. So is one that reads only what its module is made of, which the
// commit decides through the module's files alone, and one of a module whose
// entrypoint is generated, as the modules of dagger/dagger have. A function
// that reads what the commit decides is not, whether it reads through the
// workspace of its session or through one it is given: a workspace of a Git
// tree is the commit, and what the function reads of it is what a record
// compares. A module that runs its functions in a process its entrypoint
// cannot tell apart from the entrypoint's other execs is not answered either.
func (ModuleSuite) TestGitModuleCallAnsweredAtAnotherCommit(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	h := newModuleReadReuse(ctx, t, c)
	repoDir, repo, sha, image, client := h.repoDir, h.repo, h.sha, h.image, h.client
	callAt, callOn, call := h.callAt, h.callOn, h.call
	answeredByRecord, answeredByReplayedRecord := h.answeredByRecord, h.answeredByReplayedRecord
	ranKept, ranUnrecorded := h.ranKept, h.ranUnrecorded

	// a function that reads nothing
	atA, spans := call("a", "pure")
	ranKept(t, spans["Probe.pure"])
	atB, spans := call("b", "pure")
	answeredByRecord(t, spans["Probe.pure"], "0")
	require.Equal(t, atA, atB, "the note changed, which the function did not read")
	atC, spans := call("c", "pure")
	ranKept(t, spans["Probe.pure"])
	require.NotEqual(t, atA, atC, "the module itself changed")

	// a function given a value
	x, _ := call("a", "echo", "--tag=x")
	xAtB, spans := call("b", "echo", "--tag=x")
	answeredByRecord(t, spans["Probe.echo"], "0")
	require.Equal(t, x, xAtB)
	y, spans := call("b", "echo", "--tag=y")
	ranKept(t, spans["Probe.echo"])
	require.NotEqual(t, x, y, "another value is another call")

	// a function that runs a container, and one that mounts a cache volume,
	// which no read of the commit decides
	for _, function := range []string{"run", "volume"} {
		first, spans := call("a", function, "--image="+image)
		ranKept(t, spans["Probe."+function])
		second, spans := call("b", function, "--image="+image)
		answeredByRecord(t, spans["Probe."+function], "0")
		require.Equal(t, first, second, function)
	}

	// a function that calls a function of a module it depends on
	nestedA, spans := call("a", "nested")
	ranKept(t, spans["Probe.nested"])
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
	ranKept(t, spans["Probe.nested"])
	answeredByRecord(t, spans["Dep.pure"], "0")
	require.Equal(t, nestedA, nestedC)
	// The dependency changed, so both run.
	nestedD, spans := call("d", "nested")
	ranKept(t, spans["Probe.nested"])
	ranKept(t, spans["Dep.pure"])
	require.NotEqual(t, nestedC, nestedD)

	// A function that gives a dependency the source of its own module, which
	// the commit decides only through what the module's files are. It is given
	// no workspace, so the engine makes the source again at the other commit
	// to see that it is the same one.
	sourcedA, spans := call("a", "sourced")
	ranKept(t, spans["Probe.sourced"])
	ranKept(t, spans["Dep.fingerprint"])
	sourcedB, spans := call("b", "sourced")
	// The record holds the handle to the dependency's module, the current
	// module and its source, and the call of the dependency's function, made
	// again at b, where the dependency's call was answered by its own record.
	answeredByRecord(t, spans["Probe.sourced"], "4")
	answeredByRecord(t, spans["Dep.fingerprint"], "0")
	require.Equal(t, sourcedA, sourcedB, "the note changed, which neither the function nor its module's source holds")
	// The module itself changed, so the source is another one.
	sourcedC, spans := call("c", "sourced")
	ranKept(t, spans["Probe.sourced"])
	ranKept(t, spans["Dep.fingerprint"])
	require.NotEqual(t, sourcedA, sourcedC, "the source of the module changed")

	// A module whose constructor keeps an object of a module it depends on, as
	// a private field. The object is the same content at another commit when
	// its module's code is, and a function that calls it makes the call again
	// on the object the module holds at that commit.
	holder := func(tag, function string) (string, map[string]span) {
		t.Helper()
		return callOn("Holder", []string{"holder"}, tag, function)
	}
	holderPureA, spans := holder("a", "pure")
	ranKept(t, spans["Holder.pure"])
	ranKept(t, spans["Query.holder"])
	holderCallA, spans := holder("a", "call")
	ranKept(t, spans["Holder.call"])
	holderPureB, spans := holder("b", "pure")
	answeredByRecord(t, spans["Holder.pure"], "0")
	// the constructor is answered by a copy of its object, which holds the dep
	// object of b
	answeredByReplayedRecord(t, spans["Query.holder"])
	require.Equal(t, holderPureA, holderPureB, "the note changed, which the function did not read")
	holderCallB, spans := holder("b", "call")
	answeredByReplayedRecord(t, spans["Holder.call"])
	require.Equal(t, holderCallA, holderCallB, "the note changed, which neither the function nor the object it holds read")
	// The step of the record that calls Dep.pure is made on the object the
	// module holds at b, where the call of Probe.nested at b made the same call
	// on the dependency before: a hit by its recipe. The object held at a, as
	// the plan would name it without a place for the object, is a call that
	// nobody made at b, which the function's own record answers (read-record).
	require.Equal(t, "hit", spans["Dep.pure"].Attrs["dagger.io/cache.outcome"])
	require.Equal(t, "recipe", spans["Dep.pure"].Attrs["dagger.io/cache.hit.route"], "the call of the object the module holds at b")
	// A function that calls a function of the held object that reads the note
	// of the workspace the call is made in: at a commit where the note is the
	// same it is answered, and where the note changed it runs.
	holderNoteA, spans := holder("a", "call-note")
	ranKept(t, spans["Holder.callNote"])
	require.True(t, strings.HasSuffix(holderNoteA, ":a"), holderNoteA)
	holderNoteA2, spans := holder("a2", "call-note")
	answeredByReplayedRecord(t, spans["Holder.callNote"])
	require.Equal(t, holderNoteA, holderNoteA2, "the note did not change")
	holderNoteB, spans := holder("b", "call-note")
	ranKept(t, spans["Holder.callNote"])
	require.True(t, strings.HasSuffix(holderNoteB, ":b"), "the note changed, which the held object read: %s", holderNoteB)
	// A method that returns an object of the module, called in a chain: it holds
	// the object the module holds, which a call at another commit is given
	// the object held at its own commit.
	holderChainA, spans := callOn("Holder", []string{"holder"}, "a", "with-dep", "pure")
	ranKept(t, spans["Holder.withDep"])
	holderChainB, spans := callOn("Holder", []string{"holder"}, "b", "with-dep", "pure")
	answeredByRecord(t, spans["Holder.withDep"], "0")
	require.Equal(t, holderChainA, holderChainB, "the note changed, which neither function read")
	// A function that calls a function of the object a method of the held object
	// returns, which holds the commit its module is served from as the held
	// object does.
	holderChainCallA, spans := holder("a", "call-chain")
	ranKept(t, spans["Holder.callChain"])
	holderChainCallB, spans := holder("b", "call-chain")
	answeredByReplayedRecord(t, spans["Holder.callChain"])
	require.Equal(t, holderChainCallA, holderChainCallB, "the note changed, which none of the functions read")
	// A function of the held object returns an object that keeps the workspace
	// the call is made in, and a function that calls it reads a file through
	// the object. The workspace the object keeps is the one the function was
	// answered with, which the plan has a place for. At another commit the
	// object keeps that commit's workspace, and not the one of the commit the
	// record was made at.
	keptA, spans := holder("a", "call-kept")
	require.True(t, strings.HasSuffix(keptA, ":a"), keptA)
	ranKept(t, spans["Dep.kept"])
	keptB, spans := holder("b", "call-kept")
	require.True(t, strings.HasSuffix(keptB, ":b"), "the note changed, which the object the function made keeps: %s", keptB)
	answeredByRecord(t, spans["Dep.kept"], "1")
	// An object that keeps the ID of the workspace in a field that is a string,
	// which the function did not load. The ID names the result the function was
	// answered with, so this is the same: the plan has a place for it, and the
	// object of another commit keeps that commit's workspace.
	rawA, spans := holder("a", "call-kept-raw")
	require.True(t, strings.HasSuffix(rawA, ":a"), rawA)
	ranKept(t, spans["Dep.keptRaw"])
	rawB, spans := holder("b", "call-kept-raw")
	require.True(t, strings.HasSuffix(rawB, ":b"), "the note changed, which the object the function made keeps: %s", rawB)
	answeredByRecord(t, spans["Dep.keptRaw"], "1")
	// The object's module changed, so the object is another one.
	holderPureD, spans := holder("d", "pure")
	ranKept(t, spans["Holder.pure"])
	require.NotEqual(t, holderPureA, holderPureD, "the module of the held object changed")
	holderCallD, spans := holder("d", "call")
	ranKept(t, spans["Holder.call"])
	require.NotEqual(t, holderCallA, holderCallD, "the module of the held object changed")

	// a function that reads a workspace file it was not given
	note, spans := call("a", "note")
	ranKept(t, spans["Probe.note"])
	require.True(t, strings.HasSuffix(note, ":a"), note)
	// It is answered at a commit where the file is the one it read, whatever
	// else of the repository changed: the record makes the workspace and its
	// file again at the other commit, and the file is the same.
	noteA2, spans := call("a2", "note")
	answeredByRecord(t, spans["Probe.note"], "2")
	require.Equal(t, note, noteA2, "the file it read did not change")
	note, spans = call("b", "note")
	require.True(t, strings.HasSuffix(note, ":b"), "the note changed, which the function read: %s", note)
	ranKept(t, spans["Probe.note"])

	// A function that reads the commit itself through the workspace of the
	// session, without being given the workspace, runs at another commit and
	// returns that commit's: what the plan compares is what its reads return,
	// and the commit is not among them.
	stamp, spans := call("a", "stamp")
	ranKept(t, spans["Probe.stamp"])
	require.True(t, strings.HasSuffix(stamp, ":"+sha["a"]), stamp)
	stamp, spans = call("a2", "stamp")
	ranKept(t, spans["Probe.stamp"])
	require.True(t, strings.HasSuffix(stamp, ":"+sha["a2"]), "the function ran at the second commit: %s", stamp)

	// A function given the workspace of a Git tree, which is the commit: what
	// it reads through the workspace is what a plan compares, and the commit is
	// among it when the function reads that.
	head, spans := call("a", "head")
	ranKept(t, spans["Probe.head"])
	require.True(t, strings.HasSuffix(head, ":"+sha["a"]), head)
	head, spans = call("b", "head")
	ranKept(t, spans["Probe.head"])
	require.True(t, strings.HasSuffix(head, ":"+sha["b"]), "the function ran at the second commit: %s", head)
	// A function that reads a file of the workspace it is given is answered at
	// a commit where the file is the one it read, as a function that reads it
	// through the workspace of its session is, and runs where it is not.
	noteOf, spans := call("a", "note-of")
	ranKept(t, spans["Probe.noteOf"])
	require.True(t, strings.HasSuffix(noteOf, ":a"), noteOf)
	noteOfA2, spans := call("a2", "note-of")
	answeredByRecord(t, spans["Probe.noteOf"], "1")
	require.Equal(t, noteOf, noteOfA2, "the file it read did not change")
	noteOfB, spans := call("b", "note-of")
	ranKept(t, spans["Probe.noteOf"])
	require.True(t, strings.HasSuffix(noteOfB, ":b"), "the note changed, which the function read: %s", noteOfB)
	// A function that keeps the workspace it is given in the object it returns
	// is answered at another commit with the object holding that commit's
	// workspace, which the call that follows reads a file of: the object is not
	// the one the record holds, whose workspace is the commit it was made at.
	builder := func(tag string) (string, map[string]span) {
		t.Helper()
		return callOn("Probe", nil, tag, "builder", "with-workspace", "note")
	}
	builderA, spans := builder("a")
	ranKept(t, spans["ProbeBuilder.withWorkspace"])
	require.True(t, strings.HasSuffix(builderA, ":a"), builderA)
	builderB, spans := builder("b")
	answeredByRecord(t, spans["ProbeBuilder.withWorkspace"], "0")
	require.True(t, strings.HasSuffix(builderB, ":b"), "the note changed, which the builder's workspace holds: %s", builderB)
	// The workspace the builder keeps is the commit itself, a place of the plan as
	// the receiver is: the call that follows is answered at a commit where the
	// note is the one it read, whatever else of the repository changed.
	builderA2, spans := builder("a2")
	answeredByRecord(t, spans["ProbeBuilder.withWorkspace"], "0")
	require.Equal(t, builderA, builderA2, "the file it read did not change")
	answeredByRecord(t, spans["ProbeBuilder.note"], "1")
	// A function that returns the ID of the workspace it is given, as a string.
	// The ID names the commit as the workspace is, so a call at another commit
	// is not answered with the ID of the first, which a function that loads it
	// would read the first commit through.
	idA, spans := call("a", "id-of")
	idB, spansB := call("b", "id-of")
	noteOfIDB, _ := call("b", "note-of-id", "--id="+idB)
	require.Equal(t, "b", noteOfIDB, "the workspace the function returned at b is the workspace of a")
	require.NotEqual(t, idA, idB, "the ID of the workspace at another commit")
	ranUnrecorded(t, spans["Probe.idOf"], "returned_value_holds_commit", "")
	ranUnrecorded(t, spansB["Probe.idOf"], "returned_value_holds_commit", "")
	// The same function that declares the scalar of an ID as its return type,
	// which the engine does not hold as a string.
	handleA, spans := call("a", "handle-of")
	handleB, spansB := call("b", "handle-of")
	noteOfHandleB, _ := call("b", "note-of-id", "--id="+handleB)
	require.Equal(t, "b", noteOfHandleB, "the workspace the function returned at b is the workspace of a")
	require.NotEqual(t, handleA, handleB, "the ID of the workspace at another commit")
	ranUnrecorded(t, spans["Probe.handleOf"], "returned_value_holds_commit", "")
	ranUnrecorded(t, spansB["Probe.handleOf"], "returned_value_holds_commit", "")

	// a function of a module whose constructor takes a directory of the
	// repository outside the module, which the commit decides
	read, spans := call("a", "constructed")
	ranKept(t, spans["Probe.constructed"])
	require.True(t, strings.HasSuffix(read, ":a"), read)
	read, spans = call("b", "constructed")
	ranKept(t, spans["Probe.constructed"])
	require.True(t, strings.HasSuffix(read, ":b"), "the note changed, which the constructor read: %s", read)
	// At a commit where the module's files and the directory its constructor
	// takes are what they were at the commit before, the function is answered,
	// and so is the constructor it calls: by a copy of its object.
	readD, spans := call("d", "constructed")
	ranKept(t, spans["Probe.constructed"])
	require.True(t, strings.HasSuffix(readD, ":b"), readD)
	readE, spans := call("e", "constructed")
	answeredByReplayedRecord(t, spans["Probe.constructed"])
	require.Equal(t, readD, readE, "the directory the constructor takes did not change")
	// A function that reads through a field of the object the constructor
	// returns: the read is made at the other commit, on the object the
	// constructor returned there.
	noteD, spans := call("d", "constructed-note")
	ranKept(t, spans["Probe.constructedNote"])
	require.True(t, strings.HasSuffix(noteD, ":b"), noteD)
	noteE, spans := call("e", "constructed-note")
	answeredByReplayedRecord(t, spans["Probe.constructedNote"])
	require.Equal(t, noteD, noteE, "the directory the constructor takes did not change")

	// what the module is made of is the same at two commits where its files
	// are, and is not at one where they are not, as the functions of a module
	// read it
	statics := func(tag string) []string {
		t.Helper()
		out, spans := call(tag, "statics")
		ranUnrecorded(t, spans["Probe.statics"], "keyed_to_session", "")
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
	ranKept(t, markedSpan)
	markedB, markedSpan := marked("b", "pure")
	answeredByRecord(t, markedSpan, "0")
	require.Equal(t, markedA, markedB, "the note changed, which the function did not read")
	// The process reads a file of the workspace.
	note, markedSpan = marked("a", "note")
	ranKept(t, markedSpan)
	require.True(t, strings.HasSuffix(note, ":a"), note)
	markedNoteA2, markedSpan := marked("a2", "note")
	answeredByRecord(t, markedSpan, "2")
	require.Equal(t, note, markedNoteA2, "the file the process read did not change")
	note, markedSpan = marked("b", "note")
	ranKept(t, markedSpan)
	require.True(t, strings.HasSuffix(note, ":b"), "the note changed, which the process read: %s", note)

	// The process is started where the generated entrypoints start it: in the
	// context directory of the module, at the directory of its source. The
	// engine keys both to what the module is made of, so what the function
	// reads of them is not a read of the commit.
	mountedA, markedSpan := marked("a", "mounted")
	ranKept(t, markedSpan)
	mountedB, markedSpan := marked("b", "mounted")
	answeredByRecord(t, markedSpan, "0")
	require.Equal(t, mountedA, mountedB, "the note changed, which the function did not read")

	// The entrypoint's code gives a function of its dependency a directory of
	// its own module, which makes it load the dependency's object by its ID
	// first, as the entrypoints generated for dagger/dagger's modules do. The
	// directory is made again from the module as it is at the other commit.
	markedSourcedA, markedSpan := marked("a", "sourced")
	ranKept(t, markedSpan)
	markedSourcedB, markedSpan := marked("b", "sourced")
	answeredByRecord(t, markedSpan, "4")
	require.Equal(t, markedSourcedA, markedSourcedB, "the note changed, which neither the function nor its module's source holds")

	// The entrypoint's own code calls a function of a module in the manifest's
	// dependencies, which a manifest with an entrypoint and no SDK lists for
	// the entrypoint alone: the plan is made again from the modules the
	// entrypoint is served, not from those the module's process is.
	markedNestedA, markedSpans := callOn("Marked", []string{"marked"}, "a", "nested")
	ranKept(t, markedSpans["Marked.nested"])
	markedNestedB, markedSpans := callOn("Marked", []string{"marked"}, "b", "nested")
	answeredByRecord(t, markedSpans["Marked.nested"], "2")
	require.Equal(t, markedNestedA, markedNestedB, "the note changed, which neither function read")
	markedNestedD, markedSpans := callOn("Marked", []string{"marked"}, "d", "nested")
	ranKept(t, markedSpans["Marked.nested"])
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
	ranUnrecorded(t, unmarked("a"), "ambient_revision", "Container.withExec")
	ranUnrecorded(t, unmarked("b"), "ambient_revision", "Container.withExec")

	// A module with a generated entrypoint, which builds the module's binary
	// from its context directory on each call and runs it, the shape of the
	// modules in dagger/dagger. The build is the same at the other commit, so
	// the function is answered without running its binary again.
	generatedA, spans := callOn("Test", []string{"test"}, "a", "test-always-cache")
	ranKept(t, spans["Test.testAlwaysCache"])
	ranKept(t, spans["Query.test"])
	generatedB, spans := callOn("Test", []string{"test"}, "b", "test-always-cache")
	answeredByReplayedRecord(t, spans["Test.testAlwaysCache"])
	// the module's constructor is answered too, by a copy of its object that is
	// the module's at b, after the steps its generator decides were made again
	answeredByReplayedRecord(t, spans["Query.test"])
	require.Equal(t, generatedA, generatedB, "the note changed, which the function did not read")

	// A function of a module loaded from the checkout on the client's own disk
	// has no commit to read: its hook has no plan for its call, and a local
	// checkout keeps the exact keys of its calls.
	checkout := client.WithDirectory("/checkout", repoDir)
	hostNote, spans := callAt(checkout, "/checkout", "a checkout on the client's disk", "Probe", nil, "note")
	ranUnrecorded(t, spans["Probe.note"], "hook_declined", "")
	require.True(t, strings.HasSuffix(hostNote, ":b"), "the file of the checkout: %s", hostNote)

	// A function of a module loaded from Git, called in such a checkout, reads
	// a file where no plan made again at another commit can check what it
	// read: the file is the client's, and not the commit's. The function has no
	// record, and its span says which call of the function ended its chance of
	// one.
	hostNote, spans = callAt(checkout, "/checkout", "a checkout on the client's disk, with a module from Git", "Probe",
		[]string{"-m", repo + "/.dagger/modules/probe@" + sha["a"]}, "note")
	ranUnrecorded(t, spans["Probe.note"], "uncheckable_read", "Query.currentWorkspace")
	require.True(t, strings.HasSuffix(hostNote, ":b"), "the file of the checkout, which the module read, and not the file of the commit: %s", hostNote)
}

// A call whose receiver, arguments and dependencies share the workspace of a
// Git tree is answered at another commit as one that shares none: each result
// that is the workspace is one place of the call's plan, whoever holds it.
// This is a receiver that keeps the workspace its function is given, a
// function that gives it to a dependency's function, and a module that is
// loaded from the client's own disk.
func (ModuleSuite) TestGitModuleCallsThatShareAWorkspace(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	h := newModuleReadReuse(ctx, t, c)
	fixture, repo, sha, client := h.fixture, h.repo, h.sha, h.client
	callAt, callOn, call := h.callAt, h.callOn, h.call
	answeredByRecord := h.answeredByRecord
	ranKept, ranUnrecorded := h.ranKept, h.ranUnrecorded

	// A function that is given the workspace of the session, called on a builder
	// that keeps the same workspace, as it is on the command line. The command
	// line asks for the workspace once for each of the two calls, which gives two
	// equal results, so the plan has a place for each and reads the file through
	// both.
	compare := func(tag string) (string, map[string]span) {
		t.Helper()
		return callOn("Probe", nil, tag, "builder", "with-workspace", "compare")
	}
	compareA, spans := compare("a")
	ranKept(t, spans["ProbeBuilder.compare"])
	compareA2, spans := compare("a2")
	require.Equal(t, compareA, compareA2, "the file it read did not change")
	answeredByRecord(t, spans["ProbeBuilder.compare"], "2")
	compareB, spans := compare("b")
	require.True(t, strings.HasSuffix(compareB, ":b:b"), "the note changed, which the function read: %s", compareB)
	ranKept(t, spans["ProbeBuilder.compare"])
	// A function that gives the workspace it is given to a function of a module it
	// depends on: both are answered at a commit where the note is the one they
	// read, and run where it is not.
	throughA, spans := call("a", "through")
	ranKept(t, spans["Probe.through"])
	ranKept(t, spans["Dep.noteOf"])
	require.True(t, strings.HasSuffix(throughA, ":a"), throughA)
	throughA2, spans := call("a2", "through")
	require.Equal(t, throughA, throughA2, "the file it read did not change")
	answeredByRecord(t, spans["Probe.through"], "2")
	answeredByRecord(t, spans["Dep.noteOf"], "1")
	throughB, spans := call("b", "through")
	require.True(t, strings.HasSuffix(throughB, ":b"), "the note changed, which the dependency read: %s", throughB)
	ranKept(t, spans["Probe.through"])
	ranKept(t, spans["Dep.noteOf"])

	// A module loaded from a directory of the client's disk carries no revision,
	// and a client that is given the workspace of a Git tree can still have it
	// read a commit: a call on an object that keeps the workspace is answered at
	// a commit where the file it reads is the one it read, as it is for a module
	// loaded from Git, and runs where it is not.
	local := client.
		WithDirectory("/mods/probe", fixture("module-read-reuse-local")).
		WithNewFile("/mods/probe/nonce.go", "package main\n\nconst nonce = \""+rand.Text()+"\"\n")
	localBuilder := func(tag string) (string, map[string]span) {
		t.Helper()
		return callAt(local, repo+"@"+sha[tag], "a module on the client's disk, at "+tag, "Probe",
			[]string{"-m", "/mods/probe"}, "builder", "with-workspace", "note")
	}
	localA, spansA := localBuilder("a")
	localA2, spansA2 := localBuilder("a2")
	localB, spansB := localBuilder("b")
	require.True(t, strings.HasSuffix(localA, ":a"), localA)
	require.True(t, strings.HasSuffix(localB, ":b"), "the note changed, which the builder's workspace holds: %s", localB)
	require.Equal(t, localA, localA2, "the file it read did not change")
	ranKept(t, spansA["ProbeBuilder.note"])
	answeredByRecord(t, spansA2["ProbeBuilder.note"], "1")
	ranKept(t, spansB["ProbeBuilder.note"])

	// A receiver that keeps a workspace whose files are on the client's disk,
	// which no commit decides, is no record's, as a call that is given one is not.
	checkout := client.WithDirectory("/checkout", h.repoDir)
	_, spans = callAt(checkout, "/checkout", "a checkout on the client's disk, with a module from Git", "Probe",
		[]string{"-m", repo + "/.dagger/modules/probe@" + sha["a"]}, "builder", "with-workspace", "note")
	ranUnrecorded(t, spans["ProbeBuilder.withWorkspace"], "hook_declined", "")
	ranUnrecorded(t, spans["ProbeBuilder.note"], "hook_declined", "")

	// A function that lists the modules artifact discovery finds depends on the
	// modules its client loads, which the commit does not decide, whether it
	// reads the workspace of its session or is given one. Artifact discovery
	// marks the call that reads it as ambient, so neither function keeps a
	// record that a call at another commit, or from a client that loads other
	// modules, could be answered by: each call runs.
	for _, tag := range []string{"a", "a2"} {
		_, spans = call(tag, "modules")
		ranUnrecorded(t, spans["Probe.modules"], "ambient_revision", "Workspace.artifacts")
		_, spans = call(tag, "modules-of")
		ranUnrecorded(t, spans["Probe.modulesOf"], "ambient_revision", "Workspace.artifacts")
	}
}

// A function that reads a file of its workspace, a directory it filters or one
// it doesn't, is answered at a commit that holds the same files. The calls its
// plan makes again find what they read by the files' manifest, which names a
// read by the files it selects, so none of them reads the commit: they are hits
// by the route "digest". Where the files differ the function runs, and the only
// read that runs is its own. A function that lists paths of its workspace, with
// a glob, a search up the tree or a search for roots, is answered the same
// way where the paths are the same, and its plan checks the list by making the
// read again, which runs it.
func (ModuleSuite) TestGitModuleCallsThatReadFilesOfAWorkspace(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	h := newModuleReadReuse(ctx, t, c)
	call, inside := h.call, h.inside
	answeredByReplayedRecord, ranKept := h.answeredByReplayedRecord, h.ranKept

	// A list of paths is checked by running its read, as the files of a read
	// are found by their manifest.
	listing := func(field string) bool {
		return field == "Workspace.glob" || field == "Workspace.findUp" || field == "Workspace.findRoots"
	}

	for _, tc := range []struct {
		name     string
		function string
		// field is the workspace read the function makes
		field string
		// answered are the commits that hold the files the function read at a,
		// and differs the first that does not, if there is one
		answered []string
		differs  string
	}{
		{"a file", "note", "Workspace.file", []string{"a2"}, "b"},
		{"a copy", "copy-note", "Workspace.directory", []string{"a2"}, "b"},
		{"a view of files no commit changes", "ctor-files", "Workspace.directory", []string{"a2", "b"}, ""},
		{"a view of files a commit changes", "notes-files", "Workspace.directory", nil, "a2"},
		{"a glob of files no commit changes", "glob-config", "Workspace.glob", []string{"a2", "b"}, ""},
		{"a glob of files a commit changes", "glob-notes", "Workspace.glob", nil, "a2"},
		{"a search up the tree", "find-config", "Workspace.findUp", []string{"a2", "b"}, ""},
		{"a search for roots", "roots-of-config", "Workspace.findRoots", []string{"a2", "b"}, ""},
	} {
		// one call after the other: the harness reads what the cache decided for
		// the last command, which another running at the same time would mix
		words := strings.Split(tc.function, "-")
		field := words[0]
		for _, word := range words[1:] {
			field += strings.ToUpper(word[:1]) + word[1:]
		}
		object := "Probe." + field
		first, spans := call("a", tc.function)
		ranKept(t, spans[object])
		for _, tag := range tc.answered {
			again, spans := call(tag, tc.function)
			require.Equal(t, first, again, "%s: the files it read did not change at %s", tc.name, tag)
			answeredByReplayedRecord(t, spans[object])
			if listing(tc.field) {
				require.Equal(t, 1, inside(tc.field, "executed", ""), "%s: the plan's read at %s ran, as a list of paths is checked, and the function did not", tc.name, tag)
				continue
			}
			require.Positive(t, inside(tc.field, "hit", "digest"), "%s: the plan's read at %s found its files by their manifest", tc.name, tag)
			require.Zero(t, inside(tc.field, "executed", ""), "%s: no read ran at %s", tc.name, tag)
		}
		if tc.differs == "" {
			continue
		}
		other, spans := call(tc.differs, tc.function)
		require.NotEqual(t, first, other, "%s: the files it read differ at %s", tc.name, tc.differs)
		ranKept(t, spans[object])
		require.Equal(t, 1, inside(tc.field, "executed", ""), "%s: at %s the one read that ran is the function's own, or the plan's for a list of paths", tc.name, tc.differs)
	}
}

// A call is answered by the record of a call at another commit after the
// engine restarted: the engine saves what its functions read when it stops, and
// the record is back when it starts, found by what the plan's reads return
// there, and with the same result. A function that read a file the next commit
// changes still runs.
func (ModuleSuite) TestGitModuleCallAnsweredAfterAnEngineRestart(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	h := newModuleReadReuse(ctx, t, c, withEngineRestart)
	call, inside := h.call, h.inside
	answeredByReplayedRecord, ranKept := h.answeredByReplayedRecord, h.ranKept

	// a function that reads a directory no commit changes, and one that reads a
	// file the commit b changes
	files, spans := call("a", "ctor-files")
	ranKept(t, spans["Probe.ctorFiles"])
	note, spans := call("a", "note")
	ranKept(t, spans["Probe.note"])
	require.True(t, strings.HasSuffix(note, ":a"), note)

	h.restart()

	again, spans := call("b", "ctor-files")
	require.Equal(t, files, again, "the record the first engine saved answered, with its result")
	answeredByReplayedRecord(t, spans["Probe.ctorFiles"])
	require.Positive(t, inside("Workspace.directory", "hit", "digest"), "the plan's read found its files by their manifest")
	// The modules of the workspace load at once, and each reads the whole tree.
	// One of these calls has the span, and another one can run the read.
	require.LessOrEqual(t, inside("Workspace.directory", "executed", ""), 1, "no read ran but that of the unfiltered tree the modules are loaded from")

	again, spans = call("a2", "note")
	require.Equal(t, note, again, "the notes did not change at a2")
	answeredByReplayedRecord(t, spans["Probe.note"])
	require.Positive(t, inside("Workspace.file", "hit", "digest"), "the plan's read found its file by its manifest")
	require.Zero(t, inside("Workspace.file", "executed", ""), "no read of a file ran")

	changed, spans := call("b", "note")
	ranKept(t, spans["Probe.note"])
	require.True(t, strings.HasSuffix(changed, ":b"), changed)
}

// A function that serves a module of its own tree, as a module's generated
// client does, keeps a record: serving the module is a step of its plan, which
// a plan made again at another commit makes again, and answers where the
// module it serves is made of the same. The function runs where it is not. A
// call that serves what no commit decides keeps no record.
func (ModuleSuite) TestGitModuleCallsThatServeAModule(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	h := newModuleReadReuse(ctx, t, c)
	fixture, repo, sha, client := h.fixture, h.repo, h.sha, h.client
	callAt, callOn, call := h.callAt, h.callOn, h.call
	answeredByRecord := h.answeredByRecord
	ranKept, ranUnrecorded := h.ranKept, h.ranUnrecorded

	// A function that serves a module, before or after it reads a file of the
	// workspace of its session, is answered at a commit where the module and the
	// note are the ones it read, and runs where the note is not.
	for _, fn := range []struct{ function, span string }{
		{"serve-then-read", "Probe.serveThenRead"},
		{"read-then-serve", "Probe.readThenServe"},
	} {
		first, spans := call("a", fn.function)
		ranKept(t, spans[fn.span])
		require.True(t, strings.HasSuffix(first, ":a"), first)
		second, spans := call("a2", fn.function)
		require.Equal(t, first, second, "%s: the module and the file it read did not change", fn.function)
		answeredByRecord(t, spans[fn.span], "3")
		third, spans := call("b", fn.function)
		require.True(t, strings.HasSuffix(third, ":b"), "%s: the note changed, which the function read: %s", fn.function, third)
		ranKept(t, spans[fn.span])
	}

	// What the function serves is what its step compares, whatever else it reads.
	// The dependency of the probe is edited at d, so what the function did at a and
	// b is no record of it at e, where it runs again. Commit f edits only a module
	// that the function serves, which no client of the workspace is served: the
	// note is the one it read at e, and the module is not the one it served, so the
	// plan is made again, and the function runs.
	atE, spans := call("e", "serve-then-read")
	require.True(t, strings.HasSuffix(atE, ":b"), atE)
	ranKept(t, spans["Probe.serveThenRead"])
	atF, spans := call("f", "serve-then-read")
	require.True(t, strings.HasSuffix(atF, ":b"), atF)
	require.Equal(t, "1", spans["Probe.serveThenRead"].Attrs["dagger.io/cache.read.plans_checked"], "the plan of the run at e is made again")
	ranKept(t, spans["Probe.serveThenRead"])

	// A function that serves a module and calls a function of it is answered at a
	// commit where the module is made of the same, with the call of the module
	// answered inside the replay, and runs at e and at f, where the module differs
	// from the one it served at e. Serving this module reads the workspace's
	// lock, so the plan has the step that reads it besides the three that serve
	// the module and call it.
	siblingA, spans := call("a", "call-sibling")
	ranKept(t, spans["Probe.callSibling"])
	siblingA2, spans := call("a2", "call-sibling")
	require.Equal(t, siblingA, siblingA2, "the module did not change")
	answeredByRecord(t, spans["Probe.callSibling"], "4")
	answeredByRecord(t, spans["Marked.pure"], "0")
	siblingE, spans := call("e", "call-sibling")
	ranKept(t, spans["Probe.callSibling"])
	siblingF, spans := call("f", "call-sibling")
	require.NotEqual(t, siblingE, siblingF, "the module changed")
	require.Equal(t, "1", spans["Probe.callSibling"].Attrs["dagger.io/cache.read.plans_checked"], "the plan of the run at e is made again")
	ranKept(t, spans["Probe.callSibling"])

	// A check does the same, run by the checks of the workspace.
	spans = h.checkOn("a", "sibling-check", "Probe", "__check_siblingCheck")
	ranKept(t, spans["Probe.__check_siblingCheck"])
	spans = h.checkOn("a2", "sibling-check", "Probe", "__check_siblingCheck")
	// the plan has the step that reads the lock too
	answeredByRecord(t, spans["Probe.__check_siblingCheck"], "4")

	// A function whose module serves another, which serves a third and calls it,
	// is answered at a commit where all are made of the same, at both levels, and
	// runs at both where the innermost is not.
	viaA, spans := call("a", "via-holder")
	ranKept(t, spans["Probe.viaHolder"])
	ranKept(t, spans["Holder.serveMarked"])
	viaA2, spans := call("a2", "via-holder")
	require.Equal(t, viaA, viaA2, "none of the modules changed")
	// both plans have the step that reads the lock
	answeredByRecord(t, spans["Probe.viaHolder"], "4")
	answeredByRecord(t, spans["Holder.serveMarked"], "4")
	viaE, spans := call("e", "via-holder")
	ranKept(t, spans["Probe.viaHolder"])
	ranKept(t, spans["Holder.serveMarked"])
	viaF, spans := call("f", "via-holder")
	require.NotEqual(t, viaE, viaF, "the module the second serves changed")
	require.Equal(t, "1", spans["Probe.viaHolder"].Attrs["dagger.io/cache.read.plans_checked"], "the plan of the run at e is made again")
	ranKept(t, spans["Probe.viaHolder"])
	require.Equal(t, "1", spans["Holder.serveMarked"].Attrs["dagger.io/cache.read.plans_checked"], "the plan of the run at e is made again")
	ranKept(t, spans["Holder.serveMarked"])

	// A module that is served from an address no commit of the workspace decides
	// is read by a call that no plan can make again: the function keeps no record,
	// and its span says which call ended its chance of one.
	_, spans = call("a", "serve-address", "--address", repo+"/.dagger/modules/unmarked@"+sha["a"])
	ranUnrecorded(t, spans["Probe.serveAddress"], "uncheckable_read", "Query.serveModule")

	// So is a module that is served from the directory of a module on the client's
	// disk, though the workspace is a Git tree: that tree is the client's.
	local := client.
		WithDirectory("/mods/probe", fixture("module-read-reuse-local")).
		WithNewFile("/mods/probe/nonce.go", "package main\n\nconst nonce = \""+rand.Text()+"\"\n").
		WithDirectory("/mods/probe/sibling", fixture("module-read-reuse-dep")).
		WithNewFile("/mods/probe/sibling/nonce.go", "package main\n\nconst nonce = \""+rand.Text()+"\"\n")
	_, spans = callAt(local, repo+"@"+sha["a"], "a module on the client's disk", "Probe",
		[]string{"-m", "/mods/probe"}, "serve-sibling")
	ranUnrecorded(t, spans["Probe.serveSibling"], "uncheckable_read", "Query.serveModule")

	// A module that is loaded from a checkout on the client's disk has no commit,
	// whatever it serves.
	checkout := client.WithDirectory("/checkout", h.repoDir)
	_, spans = callAt(checkout, "/checkout", "a checkout on the client's disk", "Probe", nil, "serve-then-read")
	ranUnrecorded(t, spans["Probe.serveThenRead"], "hook_declined", "")

	// A function of a module the probe depends on, called by a function that
	// served a module before, is answered as it is where nothing was served: the
	// module the function serves is not what the call reads. The record the
	// holder made at a answers it at a2, and at b, where the note is not the one
	// it read, the call runs.
	noteA, spans := callOn("Holder", []string{"holder"}, "a", "call-note")
	ranKept(t, spans["Holder.callNote"])
	ranKept(t, spans["Dep.note"])
	require.True(t, strings.HasSuffix(noteA, ":a"), noteA)
	serveAddressThenNote := func(tag string) (string, map[string]span) {
		t.Helper()
		return call(tag, "serve-address-then-dep-note", "--address", repo+"/.dagger/modules/unmarked@"+sha["a"])
	}
	noteA2, spans := serveAddressThenNote("a2")
	ranUnrecorded(t, spans["Probe.serveAddressThenDepNote"], "uncheckable_read", "Query.serveModule")
	answeredByRecord(t, spans["Dep.note"], "2")
	require.Equal(t, noteA, noteA2, "the note did not change")
	noteB, spans := serveAddressThenNote("b")
	require.True(t, strings.HasSuffix(noteB, ":b"), "the note changed, which the call read: %s", noteB)
	ranKept(t, spans["Dep.note"])
}

// A function whose lookups the workspace's lock pins has read the lock, and is
// answered at another commit that has the same lock and runs at one that has
// another, whatever else the commit changed. A commit with no lock has the lock
// that pins nothing, and is answered by a record of another commit with none.
// The lock of a workspace that is a checkout on the client's disk is a file no
// commit decides, so a function that reads it keeps no record.
func (ModuleSuite) TestGitModuleCallsThatReadTheWorkspaceLock(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	h := newModuleReadReuse(ctx, t, c, withWorkspaceLock)
	repo, sha, client := h.repo, h.sha, h.client
	callAt, call := h.callAt, h.call
	answeredByRecord := h.answeredByRecord
	ranKept, ranUnrecorded := h.ranKept, h.ranUnrecorded
	// pinned is the commit a call returned: the part of its value after the
	// random one.
	pinned := func(out string) string {
		t.Helper()
		_, commit, ok := strings.Cut(out, ":")
		require.True(t, ok, out)
		return commit
	}

	// The lock of commit g pins the tag t at the first commit of the
	// repository, where the tag itself is at the second: the lookup returns the
	// pin.
	atG, spans := call("g", "locked")
	ranKept(t, spans["Probe.locked"])
	require.Equal(t, h.targetSHA["p1"], pinned(atG), "the lock's pin applies, not the tag's own commit")

	// Commit h changed a file that is not the lock, so its lock is the one the
	// function read.
	atH, spans := call("h", "locked")
	answeredByRecord(t, spans["Probe.locked"], "1")
	require.Equal(t, atG, atH)

	// Commit i pins the tag at another commit: the function runs.
	atI, spans := call("i", "locked")
	ranKept(t, spans["Probe.locked"])
	require.Equal(t, h.targetSHA["p3"], pinned(atI), "the lock of the commit applies")
	require.NotEqual(t, atG, atI)

	// Commit j has no lock, which no record holds: the function runs, and the
	// lookup resolves the tag live. Commit k, which changed a file again, has no
	// lock either.
	atJ, spans := call("j", "locked")
	ranKept(t, spans["Probe.locked"])
	require.Equal(t, h.targetSHA["t"], pinned(atJ), "no lock pins the tag")
	atK, spans := call("k", "locked")
	answeredByRecord(t, spans["Probe.locked"], "1")
	require.Equal(t, atJ, atK)

	// The record of each lock answers the later commits that have it: commits l
	// and m have the locks of g and of i again.
	atL, spans := call("l", "locked")
	answeredByRecord(t, spans["Probe.locked"], "1")
	require.Equal(t, atG, atL)
	atM, spans := call("m", "locked")
	answeredByRecord(t, spans["Probe.locked"], "1")
	require.Equal(t, atI, atM)

	// Checks run in one session, which reads the lock of the workspace once: the
	// check that looks up the tag after another has read it is not answered by
	// the record of a commit with another lock. Each of them reads the lock.
	const checks = "locked-check-t locked-check-u"
	for _, tc := range []struct {
		tag      string
		answered bool
	}{{"g", false}, {"h", true}, {"i", false}, {"j", false}, {"k", true}, {"l", true}, {"m", true}} {
		spans = h.checkOn(tc.tag, checks, "Probe", "__check_lockedCheckT")
		for _, name := range []string{"Probe.__check_lockedCheckT", "Probe.__check_lockedCheckU"} {
			if tc.answered {
				answeredByRecord(t, spans[name], "1")
			} else {
				ranKept(t, spans[name])
			}
		}
	}

	// An image pulled by its tag is looked up in the lock too, by a call whose key
	// names the session and the lock, and is found by a call made later in the
	// session. The function that pulls it is answered as one that looks up a
	// Git ref is, and so are the two checks that pull it, the second of which
	// finds the lookup the first made.
	runG, spans := call("g", "run", "--image="+alpineImage)
	ranKept(t, spans["Probe.run"])
	runH, spans := call("h", "run", "--image="+alpineImage)
	answeredByRecord(t, spans["Probe.run"], "1")
	require.Equal(t, runG, runH)
	_, spans = call("i", "run", "--image="+alpineImage)
	ranKept(t, spans["Probe.run"])
	for _, tc := range []struct {
		tag      string
		answered bool
	}{{"g", false}, {"h", true}, {"i", false}, {"l", true}} {
		spans = h.checkOn(tc.tag, "from-check-a from-check-b", "Probe", "__check_fromCheckA")
		for _, name := range []string{"Probe.__check_fromCheckA", "Probe.__check_fromCheckB"} {
			if tc.answered {
				answeredByRecord(t, spans[name], "1")
			} else {
				ranKept(t, spans[name])
			}
		}
	}

	// A module loaded from Git and called in a checkout on the client's disk
	// reads a lock that is the client's file, and not the commit's: the
	// function has no record, and its span says which call ended its chance of
	// one.
	checkout := client.WithDirectory("/checkout", h.repoDir)
	_, spans = callAt(checkout, "/checkout", "a checkout on the client's disk, with a module from Git", "Probe",
		[]string{"-m", repo + "/.dagger/modules/probe@" + sha["g"]}, "locked")
	ranUnrecorded(t, spans["Probe.locked"], "uncheckable_read", "GitRepository.tag")
}

// A function of a module whose entrypoint declares a runtime has read the
// workspace's lock, because the runtime is built from the lock that pins the
// tag it pulls: the function is answered at another commit that has the same
// lock, and runs at one that has another, as one whose lookups the lock pins.
func (ModuleSuite) TestGitModuleCallsWhoseRuntimeReadsTheWorkspaceLock(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	h := newModuleReadReuse(ctx, t, c, withEntrypointRuntime)
	call := func(tag string) (release, out string, s span) {
		t.Helper()
		out, spans := h.callOn("Shared", nil, tag, "built", "--tag", "x")
		release, _, ok := strings.Cut(out, "@")
		require.True(t, ok, out)
		return release, out, spans["Shared.built"]
	}
	// answered is a call answered by the record of the function's call at
	// another commit. It leaves out how many steps the record made again, so a
	// record that holds no step for the lock fails the test at the commit that
	// changes only the lock, by the release the call returned.
	answered := func(s span) {
		t.Helper()
		require.Equal(t, "hit", s.Attrs["dagger.io/cache.outcome"], s.Name)
		require.Equal(t, "read-record", s.Attrs["dagger.io/cache.hit.route"], s.Name)
	}

	// The lock of commit r1 pins the tag at the image of alpine:3.19.
	release1, out1, s1 := call("r1")
	h.ranKept(t, s1)
	require.Regexp(t, `^3\.19\.`, release1)

	// Commit r2 edited a file that is not the lock, so the lock is the one the
	// function read, and so is the runtime it got.
	release2, out2, s2 := call("r2")
	answered(s2)
	require.Equal(t, out1, out2, "the call was answered, not run again")
	require.Equal(t, release1, release2)

	// Commit r3 edited only the lock, which pins the tag at the image of
	// alpine:3.20: the function runs, with a runtime of that image.
	release3, out3, s3 := call("r3")
	require.Regexp(t, `^3\.20\.`, release3, "the lock of the commit applies, not that of the record's commit")
	h.ranKept(t, s3)
	require.NotEqual(t, out1, out3)

	// Commit r4 edited a file that is not the lock again: the record of r3, which
	// the function made, answers it.
	release4, out4, s4 := call("r4")
	answered(s4)
	require.Equal(t, out3, out4)
	require.Equal(t, release3, release4)
}

// The runtime of a module's entrypoint is built once for the module at a
// commit, and given to each call of it. Its container is kept, and the calls of
// the module at another commit are answered by the record of a call at the
// first, only if the runtime read nothing of the commit but what the module's
// own files fix and the workspace's lock. A runtime that read more is built for
// each call, and a call that is given it has no record, as its container is
// what a call at another commit has no way to check.
func (ModuleSuite) TestGitModuleRuntimeReadsOfTheCommit(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	h := newModuleReadReuse(ctx, t, c, withRuntimeReads)

	// built is the function of a module at a commit, with a tag that its call
	// takes, and returns what its runtime holds and the random string of the
	// call.
	built := func(object string, path []string, commit, tag string) (runtime, random string, s span) {
		t.Helper()
		out, spans := h.callOn(object, path, commit, "built", "--tag", tag)
		runtime, random, ok := strings.Cut(out, "@")
		require.True(t, ok, out)
		return runtime, random, spans[object+".built"]
	}

	// A runtime that reads what its module's files fix. The two parts share the
	// engine and the harness's account of the spans, so they run one after the
	// other.
	func() {
		call := func(commit, tag string) (string, string, span) {
			return built("Pyshape", nil, commit, tag)
		}

		// Two calls at one commit, which differ in the tag they take, both run.
		// The second is given the container the first's runtime built: the
		// engine kept it, as it keeps a runtime of a module that is not served
		// from Git.
		runtimeOne, callOne, spanOne := call("s1", "one")
		h.ranKept(t, spanOne)
		runtimeTwo, callTwo, spanTwo := call("s1", "two")
		h.ranKept(t, spanTwo)
		require.NotEqual(t, callOne, callTwo, "both calls ran")
		require.Equal(t, runtimeOne, runtimeTwo, "the calls were given one runtime")

		// A commit that edited a file that is not the lock answers the call
		// that ran at the first, by the one step that reads the lock.
		runtimeAt2, callAt2, spanAt2 := call("s2", "one")
		h.answeredByRecord(t, spanAt2, "1")
		require.Equal(t, runtimeOne, runtimeAt2)
		require.Equal(t, callOne, callAt2, "the call was answered, not run again")
	}()

	// A runtime that reads the commit. The module is loaded from the repository
	// by an address that names the commit, as CurrentModule.gitRef is null for a
	// module of a workspace.
	func() {
		call := func(commit, tag string) (sha, runtime string, s span) {
			runtime, _, s = built("Stamp", []string{"-m", h.repo + "/.dagger/modules/stamp@" + h.sha[commit]}, commit, tag)
			sha, _, ok := strings.Cut(runtime, "-")
			require.True(t, ok, runtime)
			return sha, runtime, s
		}

		// The runtime is built at the commit of the call that is given it. A
		// call at the next commit that the record of the first answered would
		// be given the first's.
		shaOne, runtimeOne, spanOne := call("s1", "one")
		require.Equal(t, h.sha["s1"], shaOne)
		shaAt2, _, spanAt2 := call("s2", "one")
		require.Equal(t, h.sha["s2"], shaAt2, "the runtime was built at the commit of the call, not at an earlier one")
		_, runtimeTwo, spanTwo := call("s1", "two")

		// Its container is no one else's: each call built it, and the calls
		// that were given it have no record, the call of the runtime having
		// declined reuse.
		require.NotEqual(t, runtimeOne, runtimeTwo, "each call built its runtime")
		for _, s := range []span{spanOne, spanAt2, spanTwo} {
			h.ranUnrecorded(t, s, "reuse_declined", "Query._moduleEntrypointRuntime")
		}
	}()
}

// A module written in Python is answered at another commit as a Go one is: its
// function and its check read a file under a directory of the workspace they are
// given, and are answered at a commit that edits a file elsewhere, and run at
// the one that edits the file they read. What the Python SDK does in the process
// it starts for a function is not among what the plan holds, so a call answered
// by a record has the one step of its own read, and that read finds its
// directory by the files it selects. The function returns a random value ahead
// of what it read, so that a call answered by a record is told from one that ran.
func (ModuleSuite) TestGitModuleCheckOfAPythonModule(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	h := newModuleReadReuse(ctx, t, c, withPythonProbe)

	// at the commit that adds the module: the function and the check run, and
	// keep a record of what they read
	first, spans := h.callOn("Pyprobe", nil, "p1", "sub")
	h.ranKept(t, spans["Pyprobe.sub"])
	require.True(t, strings.HasSuffix(first, ":one"), first)
	spans = h.checkOn("p1", "sub-check", "Pyprobe", "__check_subCheck")
	h.ranKept(t, spans["Pyprobe.__check_subCheck"])

	// at a commit that edits a file outside the directory they read, the record
	// of each answers, after the one read of its plan was made again, and the
	// function returns what it returned at the first commit. The read of the
	// plan found its directory by its files, and the one read that ran in the
	// session is the load of the module's source, which the command makes of
	// the whole tree.
	second, spans := h.callOn("Pyprobe", nil, "p2", "sub")
	h.answeredByRecord(t, spans["Pyprobe.sub"], "1")
	require.Equal(t, first, second, "the function did not run at the second commit")
	require.Equal(t, 1, h.inside("Workspace.directory", "executed", ""), "the only directory read that ran is the load of the module's source")
	require.Positive(t, h.inside("Workspace.directory", "hit", "digest"), "the plan's read found its directory by its files")
	spans = h.checkOn("p2", "sub-check", "Pyprobe", "__check_subCheck")
	h.answeredByRecord(t, spans["Pyprobe.__check_subCheck"], "1")

	// at the commit that edits the file they read, the plan does not hold, so
	// they run, and the function returns what the file holds there
	third, spans := h.callOn("Pyprobe", nil, "p3", "sub")
	h.ranKept(t, spans["Pyprobe.sub"])
	require.True(t, strings.HasSuffix(third, ":three"), third)
	require.NotEqual(t, first, third)
	spans = h.checkOn("p3", "sub-check", "Pyprobe", "__check_subCheck")
	h.ranKept(t, spans["Pyprobe.__check_subCheck"])
}

// What a function did that a plan cannot make again at another commit, or that
// runs module functions in a resolver, leaves it without a record, and the span of
// its call says which. What the function did besides is still answered: a
// function that catches the error of a read of the commit has no record, while
// the functions it calls that did not fail are answered where their own reads are
// the same, as the functions that a check or a generator it runs are. An error
// of a call that no commit decides is no read of it, and the function that
// catches one has a record. The type definitions of a module are the module's and
// are read for nothing, while the link of a source map names the commit. Changes
// are answered like any other value: where nothing of the commit made them, or
// where the directory that made them is found by its files, and where the whole
// tree is the same if it is the root of the workspace, which has nothing to find
// it by.
func (ModuleSuite) TestGitModuleCallsThatCatchErrorsReturnChangesetsOrPin(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	h := newModuleReadReuse(ctx, t, c)
	sha, image := h.sha, h.image
	call := h.call
	answeredByRecord := h.answeredByRecord
	ranKept, ranUnrecorded := h.ranKept, h.ranUnrecorded

	// the type definitions of the module are the module's, which no commit
	// decides, and the link of a source map names the commit
	typesA, spans := call("a", "type-names")
	ranKept(t, spans["Probe.typeNames"])
	require.Contains(t, typesA, "Probe")
	typesB, spans := call("b", "type-names")
	answeredByRecord(t, spans["Probe.typeNames"], "0")
	require.Equal(t, typesA, typesB, "the type definitions are the same at the second commit")
	linkA, spans := call("a", "source-link")
	ranUnrecorded(t, spans["Probe.sourceLink"], "ambient_revision", "SourceMap.url")
	linkB, spans := call("b", "source-link")
	ranUnrecorded(t, spans["Probe.sourceLink"], "ambient_revision", "SourceMap.url")
	require.Contains(t, linkA, sha["a"])
	require.Contains(t, linkB, sha["b"])
	require.NotContains(t, linkB, sha["a"])

	// an error of a call that takes the commit is caught by the function, which
	// keeps no record, and the call it makes of its dependency is answered
	_, spans = call("a", "catches-missing")
	ranUnrecorded(t, spans["Probe.catchesMissing"], "call_failed", "Workspace.file")
	ranKept(t, spans["Dep.pure"])
	missingB, spans := call("b", "catches-missing")
	ranUnrecorded(t, spans["Probe.catchesMissing"], "call_failed", "Workspace.file")
	answeredByRecord(t, spans["Dep.pure"], "0")
	require.Contains(t, missingB, ":missing:")

	// an error that no commit decides is no read of it
	failedA, spans := call("a", "catches-untainted")
	ranKept(t, spans["Probe.catchesUntainted"])
	require.Contains(t, failedA, ":true")
	failedB, spans := call("b", "catches-untainted")
	answeredByRecord(t, spans["Probe.catchesUntainted"], "0")
	require.Equal(t, failedA, failedB)

	// changes that nothing of the commit makes are answered. Changes that make a
	// directory of the workspace are answered where its files are the same, as
	// the directory is found by them, and changes that make the root of the
	// workspace only where the whole tree is the same, which no two commits of
	// the repository have, as the root has nothing to find it by.
	_, spans = call("a", "changes-untainted", "is-empty")
	ranKept(t, spans["Probe.changesUntainted"])
	_, spans = call("b", "changes-untainted", "is-empty")
	answeredByRecord(t, spans["Probe.changesUntainted"], "0")
	// (the module is the same at d and e, where only the readme differs)
	_, spans = call("d", "changes-of-notes", "is-empty")
	ranKept(t, spans["Probe.changesOfNotes"])
	_, spans = call("e", "changes-of-notes", "is-empty")
	answeredByRecord(t, spans["Probe.changesOfNotes"], "1")
	_, spans = call("d", "changes-of-root", "is-empty")
	ranKept(t, spans["Probe.changesOfRoot"])
	_, spans = call("e", "changes-of-root", "is-empty")
	ranKept(t, spans["Probe.changesOfRoot"])

	// a secret is the session's
	_, spans = call("a", "secret")
	ranUnrecorded(t, spans["Probe.secret"], "ambient_revision", "Query.setSecret")
	_, spans = call("b", "secret")
	ranUnrecorded(t, spans["Probe.secret"], "ambient_revision", "Query.setSecret")

	// a function that runs a check or a generator of its dependency keeps no
	// record, and the function of the dependency that is the check, or the
	// generator, is answered where its own reads are the same
	_, spans = call("a", "pass-of")
	ranUnrecorded(t, spans["Probe.passOf"], "pin_caller", "Check.__run")
	ranKept(t, spans["Dep.__check_verified"])
	_, spans = call("b", "pass-of")
	ranUnrecorded(t, spans["Probe.passOf"], "pin_caller", "Check.__run")
	answeredByRecord(t, spans["Dep.__check_verified"], "0")
	_, spans = call("a", "changes-of-generator")
	ranUnrecorded(t, spans["Probe.changesOfGenerator"], "resolver_not_cached", "Dep.generated")
	ranKept(t, spans["Dep.generated"])
	_, spans = call("b", "changes-of-generator")
	ranUnrecorded(t, spans["Probe.changesOfGenerator"], "resolver_not_cached", "Dep.generated")
	answeredByRecord(t, spans["Dep.generated"], "0")

	// a function that waits for a process runs the container's deferred work
	// under its own call, and that work is the container's: it is no read of the
	// commit by the function, which has a record that is answered at another
	// commit, whether the process succeeds or fails, and whether the container
	// was given a directory of the workspace or not
	//
	// a process that succeeds
	runA, spans := call("a", "sync-run", "--image="+image)
	ranKept(t, spans["Probe.syncRun"])
	runB, spans := call("b", "sync-run", "--image="+image)
	answeredByRecord(t, spans["Probe.syncRun"], "0")
	require.Equal(t, runA, runB)
	// a process that fails
	failedRunA, spans := call("a", "catches-failed-run", "--image="+image)
	ranKept(t, spans["Probe.catchesFailedRun"])
	require.True(t, strings.HasSuffix(failedRunA, ":true"), failedRunA)
	failedRunB, spans := call("b", "catches-failed-run", "--image="+image)
	answeredByRecord(t, spans["Probe.catchesFailedRun"], "0")
	require.Equal(t, failedRunA, failedRunB)
	// a process that reads a directory of the workspace: where the directory is
	// the same, the function's one read is the directory, found by its files, and
	// no process was made or asked for (the module is the same at d and e, where
	// only the readme differs, and at a and b, where the file the process reads
	// does)
	syncA, spans := call("a", "sync-notes", "--image="+image)
	ranKept(t, spans["Probe.syncNotes"])
	require.True(t, strings.HasSuffix(syncA, ":a"), syncA)
	syncB, spans := call("b", "sync-notes", "--image="+image)
	ranKept(t, spans["Probe.syncNotes"])
	require.True(t, strings.HasSuffix(syncB, ":b"), syncB)
	syncD, spans := call("d", "sync-notes", "--image="+image)
	ranKept(t, spans["Probe.syncNotes"])
	require.True(t, strings.HasSuffix(syncD, ":b"), syncD)
	require.Equal(t, 1, h.insideAny("Container.withExec"), "the function's own process ran at d, and no other")
	syncE, spans := call("e", "sync-notes", "--image="+image)
	answeredByRecord(t, spans["Probe.syncNotes"], "1")
	require.Equal(t, syncD, syncE)
	require.Zero(t, h.insideAny("Container.withExec"), "a process was made or asked for")
	// a container that holds a directory of the workspace, which the function
	// returns and its caller runs
	builtA, spans := call("a", "built", "--image="+image, "stdout")
	ranKept(t, spans["Probe.built"])
	require.True(t, strings.HasSuffix(builtA, ":a"), builtA)
	builtB, spans := call("b", "built", "--image="+image, "stdout")
	ranKept(t, spans["Probe.built"])
	require.True(t, strings.HasSuffix(builtB, ":b"), builtB)
	builtD, spans := call("d", "built", "--image="+image, "stdout")
	ranKept(t, spans["Probe.built"])
	require.True(t, strings.HasSuffix(builtD, ":b"), builtD)
	builtE, spans := call("e", "built", "--image="+image, "stdout")
	answeredByRecord(t, spans["Probe.built"], "1")
	require.Equal(t, builtD, builtE)

	// a read through the root of the workspace, which has no filter, is a read
	// of the whole tree: it is answered only where the whole tree is the same
	rootA, spans := call("a", "root-note")
	ranKept(t, spans["Probe.rootNote"])
	require.True(t, strings.HasSuffix(rootA, ":a"), rootA)
	rootA2, spans := call("a2", "root-note")
	ranKept(t, spans["Probe.rootNote"])
	require.True(t, strings.HasSuffix(rootA2, ":a"), "the file did not change at the second commit: %s", rootA2)
	rootB, spans := call("b", "root-note")
	ranKept(t, spans["Probe.rootNote"])
	require.True(t, strings.HasSuffix(rootB, ":b"), rootB)
}

// The schema files that a client and an SDK are given point the types of a
// module loaded from Git to its files, at the commit it is loaded from, though
// the module's types and the schema the module's own functions run against name
// no commit, which is what lets a call be answered at another one. The files are
// the one for a client, the one for a module, and the one for the code that is
// generated for a module that depends on it. One session asks for the files of
// the probe at two commits, so that a file made for one commit and served for
// the other shows.
func (ModuleSuite) TestGitModuleSchemaFilesLinkTheCommit(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	h := newModuleReadReuse(ctx, t, c)
	repo, sha, client := h.repo, h.sha, h.client

	t.Run("schema files", func(ctx context.Context, t *testctx.T) {
		// The urls of the @sourceMap directives in each file of the source at a
		// commit: the client's schema holds the probe, whose own types link to its
		// files, and the schema of the module's source holds its dependencies.
		query := fmt.Sprintf(`{
			a: moduleSource(refString: %q) { ...files }
			b: moduleSource(refString: %q) { ...files }
		}
		fragment files on ModuleSource {
			client: clientSchemaIntrospectionJson { contents }
			source: introspectionSchemaJson { contents }
			module: asModule { introspectionSchemaJson { contents } }
		}`, repo+"/.dagger/modules/probe@"+sha["a"], repo+"/.dagger/modules/probe@"+sha["b"])
		out, err := client.
			WithEnvVariable("CACHEBUSTER", rand.Text()).
			WithExec([]string{"/bin/dagger", "query"}, core.ContainerWithExecOpts{
				Stdin:                 query,
				DisableDaggerInDagger: true,
			}).
			Stdout(ctx)
		require.NoError(t, err)
		var response map[string]struct {
			Client, Source struct{ Contents string }
			Module         struct {
				IntrospectionSchemaJSON struct{ Contents string } `json:"introspectionSchemaJson"`
			}
		}
		require.NoError(t, json.Unmarshal([]byte(out), &response), out)
		type schemaFiles struct{ Client, Source, Module sourceMapLinks }
		files := map[string]schemaFiles{}
		for tag, source := range response {
			files[tag] = schemaFiles{
				Client: sourceMapLinksOf(t, source.Client.Contents),
				Source: sourceMapLinksOf(t, source.Source.Contents),
				Module: sourceMapLinksOf(t, source.Module.IntrospectionSchemaJSON.Contents),
			}
		}

		for tag, other := range map[string]string{"a": "b", "b": "a"} {
			// Every link names the commit the source is loaded at, and the probe's
			// and its dependency's files are the ones the commit has. Every
			// source map that names a file has one, on types, fields and
			// arguments.
			for name, file := range map[string]sourceMapLinks{
				"the client's schema":      files[tag].Client,
				"the schema of the source": files[tag].Source,
				"the schema of the module": files[tag].Module,
			} {
				require.NotEmpty(t, file.URLs, "%s at %s has no link", name, tag)
				for _, url := range file.URLs {
					require.Contains(t, url, sha[tag], "%s at %s", name, tag)
					require.NotContains(t, url, sha[other], "%s at %s names the other commit", name, tag)
				}
				require.Zero(t, file.Unlinked, "%s at %s has source maps of files that have no link", name, tag)
				require.Positive(t, file.OnArgs, "%s at %s has no link on an argument", name, tag)
			}
			require.True(t, slices.ContainsFunc(files[tag].Client.URLs, func(url string) bool { return strings.Contains(url, "/.dagger/modules/probe/") }),
				"the client's schema at %s links to the probe's files: %v", tag, files[tag].Client.URLs)
			require.True(t, slices.ContainsFunc(files[tag].Source.URLs, func(url string) bool { return strings.Contains(url, "/.dagger/modules/dep/") }),
				"the schema of the source at %s links to its dependency's files: %v", tag, files[tag].Source.URLs)
			require.Equal(t, files[tag].Source, files[tag].Module, "the module and its source are described alike at %s", tag)
		}
	})

	t.Run("generated code", func(ctx context.Context, t *testctx.T) {
		// The code that the engine generates for a module on the client's disk
		// that depends on a module in Git points the dependency's types to its
		// files at the commit it is pinned at.
		generated := client.
			WithWorkdir("/app").
			WithNewFile("dagger.json", fmt.Sprintf(`{"name": "app", "engineVersion": "latest", "sdk": {"source": "go"}, "dependencies": [{"name": "dep", "source": %q}]}`,
				repo+"/.dagger/modules/dep@"+sha["a"])).
			WithNewFile("main.go", "package main\n\ntype App struct{}\n\nfunc (a *App) Hello() string { return \"hello\" }\n").
			WithEnvVariable("CACHEBUSTER", rand.Text()).
			WithExec([]string{"/bin/dagger", "query"}, core.ContainerWithExecOpts{
				Stdin:                 `{ moduleSource(refString: "/app") { generatedContextDirectory { export(path: "/generated") } } }`,
				DisableDaggerInDagger: true,
			}).
			Directory("/generated")
		paths, err := generated.Glob(ctx, "**/*.go")
		require.NoError(t, err)
		require.NotEmpty(t, paths, "no Go file was generated")
		var links []string
		for _, path := range paths {
			contents, err := generated.File(path).Contents(ctx)
			require.NoError(t, err)
			for line := range strings.SplitSeq(contents, "\n") {
				if strings.Contains(line, "// dep (") {
					links = append(links, strings.TrimSpace(line))
				}
			}
		}
		require.NotEmpty(t, links, "no generated code describes the dependency's types, in %v", paths)
		for _, link := range links {
			require.Contains(t, link, "/.dagger/modules/dep/", "the generated code has no link to the dependency's files")
			require.Contains(t, link, sha["a"], "the link does not name the commit the dependency is pinned at")
		}
	})
}

// sourceMapLinks is what a schema file says of its @sourceMap directives: the
// urls they hold, how many name a file and have none, and how many are on an
// argument.
type sourceMapLinks struct {
	URLs     []string
	Unlinked int
	OnArgs   int
}

// sourceMapLinksOf reads the @sourceMap directives of the types, fields,
// arguments, input fields and enum values of a schema JSON file.
func sourceMapLinksOf(t *testctx.T, contents string) sourceMapLinks {
	t.Helper()
	var response introspection.Response
	require.NoError(t, json.Unmarshal([]byte(contents), &response))
	require.NotNil(t, response.Schema, "no schema in %.200s", contents)
	var links sourceMapLinks
	visit := func(directives introspection.Directives, onArg bool) {
		sourceMap := directives.SourceMap()
		if sourceMap == nil {
			return
		}
		if sourceMap.URL == "" {
			if sourceMap.Filename != "" {
				links.Unlinked++
			}
			return
		}
		if onArg {
			links.OnArgs++
		}
		links.URLs = append(links.URLs, sourceMap.URL)
	}
	for _, typ := range response.Schema.Types {
		visit(typ.Directives, false)
		for _, field := range typ.Fields {
			visit(field.Directives, false)
			for _, arg := range field.Args {
				visit(arg.Directives, true)
			}
		}
		for _, field := range typ.InputFields {
			visit(field.Directives, false)
		}
		for _, value := range typ.EnumValues {
			visit(value.Directives, false)
		}
	}
	slices.Sort(links.URLs)
	links.URLs = slices.Compact(links.URLs)
	return links
}
