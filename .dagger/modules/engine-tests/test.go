package main

import (
	"context"
	"errors"
	"fmt"
	"path"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"dagger/engine-tests/internal/dagger"
)

// testSourceExclude filters a repository down to the source the engine's tests
// run in: the engine's source with its tests (engine-dev's
// engineSourceExclude), the SDKs that tests mount, the repository's
// dagger.toml, which tests parse, and the modules TestCachePersistence builds
// the engine through: engine-dev and the modules beside it that its generated
// clients serve.
//
// The test functions take that source as an argument rather than EngineTests
// holding it, so that only what runs tests is a different check after an edit
// to one.
var testSourceExclude = []string{
	"*",
	"!go.mod",
	"!go.sum",
	"!dagger.toml",
	"!core",
	"!engine",
	"!util",
	"!network",
	"!dagql",
	"!analytics",
	"!auth",
	"!cmd",
	"!internal",
	"!sdk/go",
	"!sdk/python",
	"!sdk/typescript",
	"!sdk/elixir",
	"!sdk/java",
	"!sdk/php",
	"!.dagger/modules/cli-dev",
	"!.dagger/modules/cni-plugins",
	"!.dagger/modules/engine-dev",
	"!.dagger/modules/python-client-payload",
	"!.dagger/modules/qemu",
	"!.dagger/modules/sshfs",
	"!.dagger/modules/tini",
	"sdk/**/examples",
}

// The source the engine's tests run in, read from a workspace. A caller whose
// result should depend on the tests passes it to test, test-profile or
// test-telemetry.
func (t *EngineTests) TestSource(ws *dagger.Workspace) *dagger.Directory {
	return ws.Directory("/", dagger.WorkspaceDirectoryOpts{Exclude: testSourceExclude})
}

// filterTestSource is source filtered as TestSource filters a workspace: a
// default testSource holds more than the tests run in.
func filterTestSource(source *dagger.Directory) *dagger.Directory {
	return source.Filter(dagger.DirectoryFilterOpts{Exclude: testSourceExclude})
}

// List the tests of a source: the name of each top-level test function, one
// per line
func (t *EngineTests) Tests(
	ctx context.Context,
	// The source whose tests are listed. The workspace's when unset.
	// +defaultPath="/"
	// +ignore=["*", "!go.mod", "!go.sum", "!dagger.toml", "!core", "!engine", "!util", "!network", "!dagql", "!analytics", "!auth", "!cmd", "!internal", "!sdk", "!.dagger/modules"]
	testSource *dagger.Directory,
) (string, error) {
	build := testBuild{source: filterTestSource(testSource), goVersion: t.GolangVersion}
	tests, err := build.tests(ctx)
	if err != nil {
		return "", err
	}
	var names []string
	for _, pkgTests := range tests {
		for _, name := range pkgTests {
			if strings.HasPrefix(name, "Test") {
				names = append(names, name)
			}
		}
	}
	slices.Sort(names)
	return strings.Join(names, "\n") + "\n", nil
}

// Run the tests of the engine's source in the test container, against the
// test engine
// +cache="session"
func (t *EngineTests) Test(
	ctx context.Context,
	// Only run the tests that match this regular expression, as go test -run
	// does
	// +optional
	run string,
	// Skip the tests that match this regular expression, as go test -skip
	// does
	// +optional
	skip string,
	// The packages to test: package patterns as go test takes them,
	// separated by spaces. A pattern that starts with "!" removes the
	// packages it selects
	// +optional
	// +default="./..."
	pkg string,
	// Stop a package's tests at its first failure, and start no other
	// package's tests after it
	// +optional
	failFast bool,
	// How many tests of a package to run in parallel. Default: the number of
	// CPUs
	// +optional
	parallel int,
	// How long a package's tests can run, as a Go duration. Default: 20m
	// +optional
	timeout string,
	// Build the tests with the race detector
	// +optional
	race bool,
	// How many times to run each test
	// +default=1
	// +optional
	count int,
	// A .env file for the tests that use one, such as the tests of the LLM
	// integration. The test container has it at /dagger.env
	// +optional
	envFile *dagger.Secret,
	// Enable verbose output
	// +optional
	testVerbose bool,
	// Update golden files: run the tests with -update. Every package tested
	// must have that flag
	// +optional
	update bool,
	// Enable the given eBPF programs in the test engine
	// +optional
	ebpfProgs []string,
	// Enable privileged eBPF tests (Linux 6.15 or newer)
	// +optional
	ebpf bool,
	// Elapsed times after the test runner starts at which to dump the test
	// engine's goroutines, as Go durations
	// +optional
	dumpAfter []string,
	// The source whose tests run, and which they run in. The workspace's when
	// unset, whatever source the test engine is built from.
	// +defaultPath="/"
	// +ignore=["*", "!go.mod", "!go.sum", "!dagger.toml", "!core", "!engine", "!util", "!network", "!dagql", "!analytics", "!auth", "!cmd", "!internal", "!sdk", "!.dagger/modules"]
	testSource *dagger.Directory,
) error {
	dumpTimes := make([]time.Duration, len(dumpAfter))
	for i, after := range dumpAfter {
		duration, err := time.ParseDuration(after)
		if err != nil || duration <= 0 {
			return fmt.Errorf("dumpAfter must contain positive durations: %q", after)
		}
		dumpTimes[i] = duration
	}
	env, err := t.newTestEnv(ctx, t.engine(), filterTestSource(testSource), ebpfProgs, false)
	if err != nil {
		return err
	}
	_, err = env.test(ctx, env.container, &testOpts{
		runTestRegex:  run,
		skipTestRegex: skip,
		pkg:           pkg,
		failFast:      failFast,
		parallel:      parallel,
		timeout:       timeout,
		race:          race,
		count:         count,
		ebpf:          ebpf,
		envs:          envFile,
		testVerbose:   testVerbose,
		update:        update,
		dumpAfter:     dumpTimes,
	})
	return err
}

// Run the tests of another Go module, such as the Go client library's, in the
// caller's container, as Test runs the engine's: each package's test binary
// is built by dagger/go's per-package build and run with otelgotest from its
// package's directory, several packages at once.
// +cache="session"
func (t *EngineTests) TestModule(
	ctx context.Context,
	// The container to run the tests in, with source at /app
	container *dagger.Container,
	// The source the container holds at /app
	source *dagger.Directory,
	// The module's directory in source, such as sdk/go
	module string,
	// Only run the tests that match this regular expression, as go test -run
	// does
	// +optional
	run string,
	// Skip the tests that match this regular expression, as go test -skip
	// does
	// +optional
	skip string,
	// The packages to test: package patterns relative to the module,
	// separated by spaces. A pattern that starts with "!" removes the
	// packages it selects
	// +optional
	// +default="./..."
	pkg string,
	// Enable verbose output
	// +optional
	testVerbose bool,
) error {
	settings := t.buildSettings()
	runner, err := otelgotest(ctx, t.source(), settings)
	if err != nil {
		return err
	}
	module = path.Clean(module)
	// Another module is built from its own directory, so its builds are keyed
	// by its content alone.
	env := &testEnv{
		build:     testBuild{source: source.Directory(module), goVersion: settings.GolangVersion},
		moduleDir: path.Join(testSourcePath, module),
	}
	_, err = env.test(ctx, container.WithFile(otelgotestPath, runner), &testOpts{
		runTestRegex:  run,
		skipTestRegex: skip,
		pkg:           pkg,
		count:         1,
		testVerbose:   testVerbose,
	})
	return err
}

// The result of a profiled test run: the test engine's wcprof recording, and
// how the tests went.
type TestProfileResult struct {
	// The test engine's wcprof dump (engine/wcprof), covering every
	// session the tests opened
	Dump *dagger.File
	// The exit status of the tests: 0, or that of the first package whose
	// tests failed
	ExitCode int
	// The tail of the test output (stdout and stderr)
	Output string
}

// How many trailing lines of test output a TestProfileResult keeps.
const testProfileOutputLines = 200

// The environment variable that opts benchmark-style integration tests in.
// They are skipped unless it is set, which keeps them out of CI.
const benchTestsEnv = "_DAGGER_BENCH"

// Run the tests of the engine's source against a test engine that records a
// wcprof wall-clock profile, and return the recording.
//
// The test engine records every session from startup (its --wcprof flag). The
// dump is fetched from its debug endpoint after the tests exit, whether or
// not they passed, so a failing run still yields a profile. Benchmark
// tests gated on _DAGGER_BENCH are opted in, since profiling is what they are
// for: select them with `run` like any other test.
// +cache="session"
func (t *EngineTests) TestProfile(
	ctx context.Context,
	// Only run the tests that match this regular expression, as go test -run
	// does
	// +optional
	run string,
	// Skip the tests that match this regular expression, as go test -skip
	// does
	// +optional
	skip string,
	// The packages to test: package patterns as go test takes them,
	// separated by spaces. A pattern that starts with "!" removes the
	// packages it selects
	// +optional
	// +default="./..."
	pkg string,
	// Stop a package's tests at its first failure, and start no other
	// package's tests after it
	// +optional
	failFast bool,
	// How many tests of a package to run in parallel. Default: the number of
	// CPUs
	// +optional
	parallel int,
	// How long a package's tests can run, as a Go duration. Default: 20m
	// +optional
	timeout string,
	// Build the tests with the race detector
	// +optional
	race bool,
	// How many times to run each test
	// +default=1
	// +optional
	count int,
	// A .env file for the tests that use one, such as the tests of the LLM
	// integration. The test container has it at /dagger.env
	// +optional
	envFile *dagger.Secret,
	// Enable verbose output
	// +optional
	testVerbose bool,
	// Enable the given eBPF programs in the test engine
	// +optional
	ebpfProgs []string,
	// The source whose tests run, and which they run in. The workspace's when
	// unset, whatever source the test engine is built from.
	// +defaultPath="/"
	// +ignore=["*", "!go.mod", "!go.sum", "!dagger.toml", "!core", "!engine", "!util", "!network", "!dagql", "!analytics", "!auth", "!cmd", "!internal", "!sdk", "!.dagger/modules"]
	testSource *dagger.Directory,
) (*TestProfileResult, error) {
	env, err := t.newTestEnv(ctx, t.engine(), filterTestSource(testSource), ebpfProgs, true)
	if err != nil {
		return nil, err
	}
	ran, err := env.test(ctx, env.container.WithEnvVariable(benchTestsEnv, "1"), &testOpts{
		runTestRegex:  run,
		skipTestRegex: skip,
		pkg:           pkg,
		failFast:      failFast,
		parallel:      parallel,
		timeout:       timeout,
		race:          race,
		count:         count,
		envs:          envFile,
		testVerbose:   testVerbose,
		expectAny:     true,
	})
	if err != nil {
		return nil, err
	}
	// The run's exit code is the first package's that failed, and its output
	// every package's, in order.
	var exitCode int
	var outputs []string
	for _, pkgRan := range ran {
		code, err := pkgRan.ExitCode(ctx)
		if err != nil {
			return nil, err
		}
		if exitCode == 0 {
			exitCode = code
		}
		output, err := pkgRan.CombinedOutput(ctx)
		if err != nil {
			return nil, err
		}
		outputs = append(outputs, output)
	}
	output := strings.Join(outputs, "")
	// The engine service was started explicitly by testContainer, so it is
	// still the same engine (and recording) after the tests exit.
	dump := ran[0].
		WithExec([]string{
			"curl", "--fail", "--silent", "--show-error", "--max-time", "300",
			"-o", "/tmp/wcprof.dump", wcprofDumpURL,
		}).
		File("/tmp/wcprof.dump")
	dump, err = dump.Sync(ctx)
	if err != nil {
		return nil, fmt.Errorf("fetch wcprof dump (tests exited %d):\n%s: %w", exitCode, tailLines(output, 40), err)
	}
	return &TestProfileResult{
		Dump:     dump,
		ExitCode: exitCode,
		Output:   tailLines(output, testProfileOutputLines),
	}, nil
}

// tailLines keeps the last n lines of s.
func tailLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) <= n {
		return strings.Join(lines, "\n")
	}
	return fmt.Sprintf("… (%d earlier lines omitted) …\n", len(lines)-n) + strings.Join(lines[len(lines)-n:], "\n")
}

// Run the telemetry tests, the tests of ./dagql/idtui, and return the changes
// they make to the source: with update, the golden files
// +cache="session"
func (t *EngineTests) TestTelemetry(
	ctx context.Context,
	// Only run the tests that match this regular expression, as go test -run
	// does
	// +optional
	run string,
	// Skip the tests that match this regular expression, as go test -skip
	// does
	// +optional
	skip string,
	// Update golden files
	// +optional
	update bool,
	// Stop the tests at the first failure
	// +optional
	failFast bool,
	// How many tests to run in parallel. Default: the number of CPUs
	// +optional
	parallel int,
	// How long the tests can run, as a Go duration. Default: 20m
	// +optional
	timeout string,
	// Build the tests with the race detector
	// +optional
	race bool,
	// How many times to run each test
	// +default=1
	count int,
	// A .env file for the tests that use one. The test container has it at
	// /dagger.env
	// +optional
	envFile *dagger.Secret,
	// Enable verbose output
	// +optional
	testVerbose bool,
	// Enable the given eBPF programs in the test engine
	// +optional
	ebpfProgs []string,
	// The source whose tests run, and which they run in. The workspace's when
	// unset, whatever source the test engine is built from.
	// +defaultPath="/"
	// +ignore=["*", "!go.mod", "!go.sum", "!dagger.toml", "!core", "!engine", "!util", "!network", "!dagql", "!analytics", "!auth", "!cmd", "!internal", "!sdk", "!.dagger/modules"]
	testSource *dagger.Directory,
) (*dagger.Changeset, error) {
	// Goldens compare a warmed cache with the following CLI invocation.
	// Keep warmup results available after its session closes.
	engine := t.engine().WithEngineConfig("worker.oci", "gc = false")
	env, err := t.newTestEnv(ctx, engine, filterTestSource(testSource), ebpfProgs, false)
	if err != nil {
		return nil, err
	}
	ran, err := env.test(ctx, env.container, &testOpts{
		runTestRegex:  run,
		skipTestRegex: skip,
		pkg:           "./dagql/idtui/",
		failFast:      failFast,
		parallel:      parallel,
		timeout:       timeout,
		race:          race,
		count:         count,
		update:        update,
		envs:          envFile,
		testVerbose:   testVerbose,
	})
	if err != nil {
		return nil, err
	}
	return ran[0].Directory(testSourcePath).Changes(env.container.Directory(testSourcePath)), nil
}

// testOpts are the options of a test run (testEnv.test).
type testOpts struct {
	ebpf          bool
	runTestRegex  string
	skipTestRegex string
	pkg           string
	failFast      bool
	parallel      int
	timeout       string
	race          bool
	count         int
	update        bool
	envs          *dagger.Secret
	testVerbose   bool
	dumpAfter     []time.Duration
	// Don't fail the exec when the tests fail, so the caller can inspect
	// the exit code and still use the container afterwards
	expectAny bool
}

// test runs the module's tests in container, and returns the containers that
// ran, one for each package, in order.
func (env *testEnv) test(
	ctx context.Context,
	// The container to run the tests in
	container *dagger.Container,
	// Various test options
	// FIXME merge this into chainable functions instead
	opts *testOpts,
) ([]*dagger.Container, error) {
	if opts.ebpf {
		container = container.WithEnvVariable("DAGGER_TEST_EBPF", "1")
	}
	if opts.envs != nil {
		container = container.WithMountedSecret("/dagger.env", opts.envs)
	}

	// The test binaries are built by dagger/go's per-package build, as go
	// test -c builds them, and run as go test runs them: each from its
	// package's directory, several packages at once.
	tests, err := env.build.tests(ctx)
	if err != nil {
		return nil, err
	}
	dirs, err := testPackages(tests, strings.Fields(opts.pkg))
	if err != nil {
		return nil, err
	}
	cgoEnabledEnv := "0"
	if opts.race {
		cgoEnabledEnv = "1"
	}

	// The test binaries' own flags, as go test passes them
	var flags []string

	// allow verbose
	if opts.testVerbose {
		flags = append(flags, "-test.v=true")
	}

	if opts.failFast {
		flags = append(flags, "-test.failfast")
	}

	// Go will default parallel to number of CPUs, so only pass if set
	if opts.parallel != 0 {
		flags = append(flags, fmt.Sprintf("-test.parallel=%d", opts.parallel))
	}

	// Default timeout to 20m: Cloud cancels a job at thirty minutes, so a
	// package must time out first to leave a goroutine dump behind.
	if opts.timeout == "" {
		opts.timeout = "20m"
	}
	flags = append(flags, fmt.Sprintf("-test.timeout=%s", opts.timeout))

	// Disable test caching, since these are integration tests
	flags = append(flags, fmt.Sprintf("-test.count=%d", opts.count))
	if opts.runTestRegex != "" {
		flags = append(flags, "-test.run="+opts.runTestRegex)
	}

	if opts.skipTestRegex != "" {
		flags = append(flags, "-test.skip="+opts.skipTestRegex)
	}

	if opts.update {
		flags = append(flags, "-update")
	}

	execOpts := dagger.ContainerWithExecOpts{
		// The test itself loads BPF and creates cgroups. Privileging only
		// the separate test engine service does not grant it those rights.
		InsecureRootCapabilities: opts.ebpf,
	}
	if opts.expectAny {
		execOpts.Expect = dagger.ReturnTypeAny
	}
	binaries := make([]*dagger.File, len(dirs))
	runs := make([]*dagger.Container, len(dirs))
	for i, dir := range dirs {
		args := append([]string{"otelgotest", testBinaryPath}, flags...)
		if len(opts.dumpAfter) > 0 {
			watchArgs := []string{"sh", "-c", engineDumpWatchdog, "engine-dump-watchdog"}
			for _, after := range opts.dumpAfter {
				watchArgs = append(watchArgs, fmt.Sprintf("%.9f", after.Seconds()), after.String())
			}
			watchArgs = append(watchArgs, "--")
			args = append(watchArgs, args...)
		}
		binaries[i] = env.build.binary(dir, dirs, opts.race)
		runs[i] = container.
			WithMountedFile(testBinaryPath, binaries[i]).
			WithWorkdir(path.Join(env.moduleDir, dir)).
			WithEnvVariable("CGO_ENABLED", cgoEnabledEnv).
			WithExec(withoutOuterSession(args...), execOpts)
	}
	return runTestPackages(ctx, binaries, runs, opts.failFast, opts.expectAny)
}

// withoutOuterSession wraps a command whose Dagger client must reach the
// test engine, as engine-dev's InstallClient configures it. On the v1.0 API,
// execs get a session to the engine running them (DAGGER_SESSION_PORT/TOKEN),
// and Dagger clients prefer that session over
// _EXPERIMENTAL_DAGGER_RUNNER_HOST. The engine sets those variables when the
// process starts, so WithoutEnvVariable cannot remove them; unset them at the
// process boundary instead. This works whether or not the outer engine nests
// by default.
func withoutOuterSession(args ...string) []string {
	return append([]string{"env", "-u", "DAGGER_SESSION_PORT", "-u", "DAGGER_SESSION_TOKEN"}, args...)
}

// runTestPackages runs each package's tests, runs, as soon as its test binary
// is built, up to one package per CPU at a time, as go test runs packages.
// With failFast, as with go test -failfast, no package starts after one has
// failed. With expectAny, a package's tests failing is its nonzero exit code,
// not an error. It returns the containers that ran, in order, and every error.
func runTestPackages(ctx context.Context, binaries []*dagger.File, runs []*dagger.Container, failFast, expectAny bool) ([]*dagger.Container, error) {
	slots := make(chan struct{}, runtime.NumCPU())
	var failed atomic.Bool
	ran := make([]*dagger.Container, len(runs))
	errs := make([]error, len(runs))
	var wg sync.WaitGroup
	for i := range runs {
		wg.Go(func() {
			if _, err := binaries[i].Sync(ctx); err != nil {
				errs[i] = err
				failed.Store(true)
				return
			}
			slots <- struct{}{}
			defer func() { <-slots }()
			if failFast && failed.Load() {
				return
			}
			ctr, err := runs[i].Sync(ctx)
			if err != nil {
				errs[i] = err
				failed.Store(true)
				return
			}
			ran[i] = ctr
			if expectAny {
				code, err := ctr.ExitCode(ctx)
				if err != nil {
					errs[i] = err
				}
				if err != nil || code != 0 {
					failed.Store(true)
				}
			}
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(ran, func(ctr *dagger.Container) bool { return ctr == nil }), nil
}

// testPackages are the directories of the source's root Go module whose tests
// patterns select, in order. tests are the test names of every package that
// has any, by directory. A pattern is a package or package pattern as go test
// takes it, relative ("./dir", "./dir/...", "./.../dir") or by import path;
// a pattern starting with "!" removes what it selects. A package that a
// wildcard selects but that has no tests is left out, as go test leaves it
// out; one named exactly must have tests.
func testPackages(tests map[string][]string, patterns []string) ([]string, error) {
	all := make([]string, 0, len(tests))
	for dir := range tests {
		all = append(all, dir)
	}
	slices.Sort(all)
	match := func(pattern string) ([]string, error) {
		pattern = modulePattern(pattern)
		if !strings.Contains(pattern, "...") {
			if _, ok := tests[pattern]; !ok {
				return nil, fmt.Errorf("package %s has no tests", pattern)
			}
			return []string{pattern}, nil
		}
		matches := goPatternMatcher(pattern)
		var dirs []string
		for _, dir := range all {
			if matches(dir) {
				dirs = append(dirs, dir)
			}
		}
		return dirs, nil
	}
	var selected []string
	for _, pattern := range patterns {
		if strings.HasPrefix(pattern, "!") {
			continue
		}
		dirs, err := match(pattern)
		if err != nil {
			return nil, err
		}
		for _, dir := range dirs {
			if !slices.Contains(selected, dir) {
				selected = append(selected, dir)
			}
		}
	}
	for _, pattern := range patterns {
		if excluded, ok := strings.CutPrefix(pattern, "!"); ok {
			dirs, err := match(excluded)
			if err != nil {
				return nil, err
			}
			selected = slices.DeleteFunc(selected, func(dir string) bool { return slices.Contains(dirs, dir) })
		}
	}
	if len(selected) == 0 {
		return nil, fmt.Errorf("no tests in %s", strings.Join(patterns, " "))
	}
	return selected, nil
}

// modulePattern is a package pattern made relative to the root of the
// source's root Go module, github.com/dagger/dagger: "." for the module's
// root package, "dir" for a package below it.
func modulePattern(pattern string) string {
	const modulePath = "github.com/dagger/dagger"
	if rest, ok := strings.CutPrefix(pattern, modulePath); ok && (rest == "" || strings.HasPrefix(rest, "/")) {
		pattern = "." + rest
	}
	pattern = path.Clean(pattern)
	if pattern != "." {
		pattern = strings.TrimPrefix(pattern, "./")
	}
	return pattern
}

// goPatternMatcher reports whether a directory matches a package pattern as
// the go command matches one (cmd/go's search.MatchPattern): "..." matches
// any string, and a pattern ending in "/..." also matches the directory
// before it.
func goPatternMatcher(pattern string) func(string) bool {
	re := regexp.QuoteMeta(pattern)
	re = strings.ReplaceAll(re, `\.\.\.`, `.*`)
	if prefix, ok := strings.CutSuffix(re, `/.*`); ok {
		re = prefix + `(/.*)?`
	}
	return regexp.MustCompile(`^` + re + `$`).MatchString
}
