package idtui_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/koron-go/prefixw"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"
	"gotest.tools/v3/golden"

	telemetry "github.com/dagger/otel-go"

	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/dagql/idtui"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/internal/testutil"
	"github.com/dagger/dagger/util/scrub"
	"github.com/dagger/otel-go/oteltestctx"
	"github.com/dagger/testctx"
)

func TestMain(m *testing.M) {
	// The frontend adjusts its output when driven by an AI coding agent
	// (RunningInAgent): plain "== X ==" headings, the report on stdout, ANSI
	// stripped. The tests and goldens assert the human form, and the golden
	// suite passes os.Environ() to the CLIs it spawns -- so running the suite
	// from inside an agent session would silently flip the output under test.
	// Scrub the detection variables up front for the whole test binary.
	for _, name := range idtui.AgentEnvVars {
		os.Unsetenv(name)
	}
	os.Exit(oteltestctx.Main(m))
}

func Middleware() []testctx.Middleware[*testing.T] {
	return []testctx.Middleware[*testing.T]{
		oteltestctx.WithTracing(
			oteltestctx.TraceConfig[*testing.T]{
				StartOptions: testutil.SpanOpts[*testing.T],
			},
		),
	}
}

type TelemetrySuite struct {
	Home string
}

func TestTelemetry(t *testing.T) {
	testctx.New(t, Middleware()...).RunTests(TelemetrySuite{
		Home: t.TempDir(),
	})
}

func TestNormalizeTelemetryNativePlatform(t *testing.T) {
	for _, tc := range []struct {
		name      string
		native    string
		nonNative string
	}{
		{name: "amd64", native: "linux/amd64", nonNative: "linux/arm64"},
		{name: "arm64", native: "linux/arm64", nonNative: "linux/amd64"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := fmt.Sprintf(`
$ container(platform: %q): Container!
$ .dockerBuild(platform: %q): Container!
$ container(platform: %q): Container!
$ .dockerBuild(platform: %q): Container!
$ other(platform: %q): Other!
`, tc.native, tc.native, tc.nonNative, tc.nonNative, tc.native)
			expected := fmt.Sprintf(`
$ container(platform: "linux/ARCH"): Container!
$ .dockerBuild(platform: "linux/ARCH"): Container!
$ container(platform: %q): Container!
$ .dockerBuild(platform: %q): Container!
$ other(platform: %q): Other!
`, tc.nonNative, tc.nonNative, tc.native)

			require.Equal(t, expected, normalizeTelemetryNativePlatform(input, tc.native))
		})
	}
}

func normalizeTelemetryNativePlatform(out, nativePlatform string) string {
	if nativePlatform == "" {
		return out
	}

	// Dynamic argument canonicalization makes the engine's resolved platform
	// visible for these two calls. Normalize only their exact native value so
	// the rendering goldens stay architecture-independent while explicit
	// non-native platforms and other platform-bearing calls remain meaningful.
	return strings.NewReplacer(
		fmt.Sprintf(`container(platform: %q)`, nativePlatform), `container(platform: "linux/ARCH")`,
		fmt.Sprintf(`dockerBuild(platform: %q)`, nativePlatform), `dockerBuild(platform: "linux/ARCH")`,
	).Replace(out)
}

// dropPortNotReadyWarnings removes the warnings a service logs when its first
// health check dials before the service listens. Whether that happens depends
// on how fast the service starts, so the goldens leave them out.
func dropPortNotReadyWarnings(out string) string {
	lines := strings.SplitAfter(out, "\n")
	kept := lines[:0]
	for _, line := range lines {
		if !strings.Contains(line, " WRN port not ready ") {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "")
}

const daggerBinEnv = "_EXPERIMENTAL_DAGGER_CLI_BIN"

var daggerBin = os.Getenv(daggerBinEnv)

func (s TelemetrySuite) TestGolden(ctx context.Context, t *testctx.T) {
	if daggerBin == "" {
		t.Log(daggerBinEnv + "not set - skipping")
		t.Log()
		t.Logf(`NOTE: this test is explicitly opt-in because it takes quite a long
time to run. It's more intended as a CI gate to catch regressions across
the whole stack TUI/Telemetry stack, not for typical local iteration,
so in most cases you should just let it skip.`)
		t.SkipNow()
		return
	}

	// setup a git repo so function call tests can pick up the right metadata

	// Remove test-owned workspace files if they exist now too, since Cleanup
	// doesn't always run, e.g. after a ctrl-C.
	exec.Command("rm", "-rf", ".git", ".dagger", "dagger.lock").Run()
	removeBrokenSDKFixtures()
	removeFixtureWorkspaceLocks()

	cmd := exec.Command("sh", "-c", "git init && git remote add origin git@github.com:dagger/dagger")
	if co, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("failed to initialize viztest git repo: %v: (%s)", err, co)
	}

	// These goldens cover progress rendering, not legacy workspace compat.
	// Register viztest in a native workspace so local module calls and check
	// discovery exercise this fixture without falling back to the repository-level
	// dagger.json and printing migration warnings.
	if err := os.WriteFile("dagger.toml", []byte(`# Dagger workspace configuration

[modules.viztest]
source = "./viztest"
main = true
`), 0o644); err != nil {
		t.Fatalf("failed to initialize viztest workspace config: %v", err)
	}

	t.Cleanup(func() {
		// dagger.lock pins the images the fixtures pull, e.g. the SDK
		// fixtures' alpine.
		exec.Command("rm", "-rf", ".git", ".dagger", "dagger.toml", "dagger.lock").Run()
		removeFixtureWorkspaceLocks()
	})

	listDir := t.TempDir()
	os.Create(filepath.Join(listDir, "test.txt"))
	os.Create(filepath.Join(listDir, "test2.txt"))
	os.Create(filepath.Join(listDir, "test3.txt"))

	testSummaryDB := func(t *testctx.T, db *dagui.DB) {
		view := db.TestView()
		require.Equal(t, dagui.TestCounts{Failing: 1, Passing: 2, Skipped: 2}, view.Counts)
		var parent *dagui.TestNode
		var fullName string
		for _, name := range []string{"TestProvision", "TestEngineGC", "docker", "cleanup"} {
			fullName = strings.TrimPrefix(fullName+"/"+name, "/")
			node := view.FindCaseByName(fullName)
			require.NotNil(t, node, "the root report must include %s, not just its ancestors", fullName)
			require.True(t, node.Span.Boundary)
			require.Equal(t, codes.Unset, node.Span.Status.Code, "setup must not carry the continuation's failure")
			require.Equal(t, dagui.TestStatusUnset, node.Span.TestStatus)
			require.True(t, node.Span.IsFailedOrCausedFailure(), "linked continuation failure must reach %s", fullName)
			require.Equal(t, dagui.TestCategoryFailing, node.Category)
			if parent != nil {
				require.Same(t, parent, node.Parent)
			}
			parent = node
		}
		require.Empty(t, parent.Children, "cleanup must be a failing leaf")
	}
	testSummaryOutput := func(t *testctx.T, out string) {
		_, tests, found := strings.Cut(out, "TESTS\n")
		require.True(t, found, "the initial root report must include its test summary")
		require.Contains(t, tests, "viztest › TestProvision › TestEngineGC › docker › cleanup FAIL")
		require.Contains(t, tests, "cleanup: unable to garbage collect engine")
		require.Contains(t, tests, "1 failed")
		require.Contains(t, tests, "2 passed")
		require.Contains(t, tests, "2 skipped")
	}

	for _, ex := range append([]Example{
		// implementations of these functions can be found in viztest/main.go
		{Function: "hello-world"},
		{Function: "fail-log", Fail: true},
		{Function: "fail-effect", Fail: true},
		{Function: "fail-log-native", Fail: true},
		{Function: "encapsulate"},
		{Function: "fail-encapsulated", Fail: true},
		{Function: "pending", Fail: true, RevealNoisySpans: true, KeepWaited: true},
		{Function: "list", Args: []string{"--dir", listDir}},
		{Function: "object-lists"},
		{Function: "nested-calls"},
		{Function: "path-args", Args: []string{"--file", "golden_test.go", "--dir", listDir}},
		{
			Function: "custom-span",
			Env: []string{
				"OTEL_RESOURCE_ATTRIBUTES=foo=bar,fizz=buzz",
			},
			DBTest: func(t *testctx.T, db *dagui.DB) {
				require.NotEmpty(t, db.Spans.Order)
				resource := db.FindResource(semconv.ServiceName("dagger-cli"))
				require.NotNil(t, resource)
				// The CLI's resource has the SDK detectors' schema; another
				// one would conflict with theirs and warn on every command.
				require.Equal(t, semconv.SchemaURL, resource.SchemaURL())
				attrs := resource.Attributes()
				require.Contains(t, attrs, attribute.String("foo", "bar"))
				require.Contains(t, attrs, attribute.String("fizz", "buzz"))
			},
		},
		// Its module's own container() shows its line, though loading the
		// Go SDK makes the same call hidden (goSDKContainer, dagql.WithSkip).
		{Function: "use-exec-service", DBTest: assertHiddenCallsShowNoRow},
		{Function: "service-error-attribution", Fail: true},
		{Function: "use-no-exec-service"},
		{Function: "docker-build", Args: []string{
			"with-exec", "--args", "echo,hey",
			"stdout",
		}},
		{Function: "docker-build-fail", Args: []string{
			"with-exec", "--args", "echo,hey",
			"stdout",
		}, Fail: true},
		{Function: "module-type-return-fail", Args: []string{"container", "sync"}, Fail: true, FuzzyTest: func(t *testctx.T, out string) {
			// The module API span owns the returned object's whole construction
			// closure, so the inner container failure must attribute to it.
			require.Contains(t, out, "✘ .moduleTypeReturnFail")
			require.Contains(t, out, "module type container failing")
			require.Contains(t, out, "✘ withExec sh -c 'echo module type container failing; exit 1'")
			// Chained calls downstream of the failure never ran; they must stay
			// pending rather than rendering the cascaded error.
			require.Contains(t, out, "○ withEnvVariable AFTER=should stay pending")
		}},
		{Function: "revealed-spans"},
		{Function: "partial-progress"},

		// a generator whose changeset fails lazily during `dagger generate`'s
		// merge must surface the underlying exec error -- the failed command and
		// its stderr -- not a bare "exit code: N" (dagger/dagger#13606).
		{Name: "generate-fail", Function: "generate-fail", Generate: true, Fail: true},
		// Rerun the suggested address as an agent, which can't answer the apply prompt.
		{Name: "generate-fail-agent", Function: "dag://#Viztest.generateFail", Generate: true, Fail: true, Env: []string{"AGENT=1"}},

		// a failing staleness check must show the changes its generator would
		// make, as a patch typed for diff highlighting, on the check's own span.
		{
			Name:     "generate-stale-check",
			Function: "generate-stale/stale",
			Check:    true,
			Fail:     true,
			OutputTest: func(t *testctx.T, out string) {
				require.Contains(t, out, "diff --git a/greeting.txt b/greeting.txt")
				require.Contains(t, out, "+stale world")
				require.Contains(t, out, "+brand new")
				require.Contains(t, out, "generated files are not up to date")
				require.Contains(t, out, `dagger generate 'dag://#Viztest.generateStale'`)
			},
			LogTest: assertStalePatchLogged,
		},

		// a staleness check whose generator itself fails isn't stale: running
		// the generator would only repeat the failure, so the report must not
		// suggest it. Fuzzy, since the exec error's rendering isn't the point.
		{
			Name:     "generate-fail-check",
			Function: "generate-fail/stale",
			Check:    true,
			Fail:     true,
			FuzzyTest: func(t *testctx.T, out string) {
				require.Contains(t, out, "dag://#Viztest.generateFail.stale")
				require.Contains(t, out, "boom")
				require.NotContains(t, out, "generated files are not up to date")
				require.NotContains(t, out, "REGENERATE")
				require.NotContains(t, out, "dagger generate")
			},
			DBTest: assertFailedGeneratorNotSuggested,
		},

		{Function: "git-readme", Args: []string{
			"--remote", "https://github.com/dagger/dagger",
			"--version", "v0.18.6",
		}},
		{Function: "httpreadme", Args: []string{
			"--remote", "https://github.com/dagger/dagger",
			"--version", "v0.18.6",
		}},

		// test that directly using a broken module surfaces the error
		{Module: "./viztest/broken-dep/broken", Function: "broken", Fail: true},
		// test that a module with a broken dependency surfaces the error
		{Module: "./viztest/broken-dep", Function: "use-broken", Fail: true},
		// the same, as a user sees them by default
		{Name: "broken-default", Module: "./viztest/broken-dep/broken", Function: "broken", Fail: true, NoExpand: true, Quiet: true},
		{Name: "broken-dep-use-broken-default", Module: "./viztest/broken-dep", Function: "use-broken", Fail: true, NoExpand: true, Quiet: true},
		// and as CI logs show them, in plain progress, whose step numbers and
		// interleaving depend on timing, so only what matters is asserted
		{Name: "broken-plain", Module: "./viztest/broken-dep/broken", Function: "broken", Fail: true, NoExpand: true, Quiet: true, Plain: true, FuzzyTest: brokenGoModulePlainOutput},
		{Name: "broken-dep-use-broken-plain", Module: "./viztest/broken-dep", Function: "use-broken", Fail: true, NoExpand: true, Quiet: true, Plain: true, FuzzyTest: brokenGoModulePlainOutput},
		// test that a module with an unloadable dependency surfaces the error
		{Module: "./viztest/broken-dep-sdk", Function: "use-invalid", Fail: true},
		{Name: "broken-dep-sdk-use-invalid-default", Module: "./viztest/broken-dep-sdk", Function: "use-invalid", Fail: true, NoExpand: true, Quiet: true},

		// test that module function call errors are properly stamped with their origin
		{Function: "call-failing-dep", Fail: true},
		{Function: "call-bubbling-dep", Fail: true},
		{Function: "fail-multi", Fail: true},
		{Name: "fail-multi-noexpand", Function: "fail-multi", Fail: true, NoExpand: true},
		{Name: "test-summary-check", Function: "test-summary", Check: true, NoExpand: true, Fail: true, DBTest: testSummaryDB, OutputTest: testSummaryOutput},
		{Name: "test-summary-call", Function: "test-summary", NoExpand: true, Fail: true, DBTest: testSummaryDB, OutputTest: testSummaryOutput},

		// Used to be marked as flaky
		{Function: "cached-execs", KeepWaited: true},
		{Function: "use-cached-exec-service", KeepWaited: true},

		// Python SDK tests
		{Module: "./viztest/python", Function: "pending", Fail: true, RevealNoisySpans: true, KeepWaited: true},
		{Module: "./viztest/python", Function: "custom-span"},

		// TypeScript SDK tests
		{Module: "./viztest/typescript", Function: "pending", Fail: true, RevealNoisySpans: true, KeepWaited: true},
		{Module: "./viztest/typescript", Function: "custom-span"},
		{Module: "./viztest/typescript", Function: "fail-log", Fail: true},
		{Module: "./viztest/typescript", Function: "fail-effect", Fail: true},
		{Module: "./viztest/typescript", Function: "fail-log-native", Fail: true},
		// local module calls local module fn
		{
			Function: "trace-function-calls",
			DBTest: func(t *testctx.T, db *dagui.DB) {
				require.NotEmpty(t, db.Spans.Order)
				var depCalled, rootCalled bool
				for _, s := range db.Spans.Order {
					switch s.Name {
					case "Dep.getFiles":
						require.Equal(t, "Viztest.TraceFunctionCalls", strAttr(t, s, telemetry.ModuleCallerFunctionCallNameAttr))
						require.Equal(t, "github.com/dagger/dagger/viztest", strings.Split(strAttr(t, s, telemetry.ModuleCallerRefAttr), "@")[0])
						require.Equal(t, "Dep.getFiles", strAttr(t, s, telemetry.ModuleFunctionCallNameAttr))
						require.Equal(t, "github.com/dagger/dagger/viztest/dep", strings.Split(strAttr(t, s, telemetry.ModuleRefAttr), "@")[0])
						depCalled = true
					case "Viztest.traceFunctionCalls":
						require.Equal(t, "", strAttr(t, s, telemetry.ModuleCallerFunctionCallNameAttr))
						require.Equal(t, "", strAttr(t, s, telemetry.ModuleCallerRefAttr))
						require.Equal(t, "Viztest.traceFunctionCalls", strAttr(t, s, telemetry.ModuleFunctionCallNameAttr))
						require.Equal(t, "github.com/dagger/dagger/viztest",
							strings.Split(strAttr(t, s, telemetry.ModuleRefAttr), "@")[0])
						rootCalled = true
					}
				}
				require.True(t, rootCalled)
				require.True(t, depCalled)
			},
		},
		// local module calls remote module fn
		{
			Function: "trace-remote-function-calls",
			DBTest: func(t *testctx.T, db *dagui.DB) {
				require.NotEmpty(t, db.Spans.Order)
				var depCalled, rootCalled bool
				for _, s := range db.Spans.Order {
					switch s.Name {
					case "Versioned.hello":
						require.Equal(t, "Viztest.TraceRemoteFunctionCalls", strAttr(t, s, telemetry.ModuleCallerFunctionCallNameAttr))
						require.Equal(t, "github.com/dagger/dagger/viztest", strings.Split(strAttr(t, s, telemetry.ModuleCallerRefAttr), "@")[0])
						require.Equal(t, "Versioned.hello", strAttr(t, s, telemetry.ModuleFunctionCallNameAttr))
						require.Equal(t, "github.com/dagger/dagger-test-modules/versioned@73670b0338c02cdd190f56b34c6e25066c7c8875", strAttr(t, s, telemetry.ModuleRefAttr))
						depCalled = true
					case "Viztest.traceRemoteFunctionCalls":
						require.Equal(t, "", strAttr(t, s, telemetry.ModuleCallerFunctionCallNameAttr))
						require.Equal(t, "", strAttr(t, s, telemetry.ModuleCallerRefAttr))
						require.Equal(t, "Viztest.traceRemoteFunctionCalls", strAttr(t, s, telemetry.ModuleFunctionCallNameAttr))
						require.Equal(t, "github.com/dagger/dagger/viztest", strings.Split(strAttr(t, s, telemetry.ModuleRefAttr), "@")[0])
						rootCalled = true
					}
				}
				require.True(t, rootCalled)
				require.True(t, depCalled)
			},
		},
		// remote module calls local module fn
		{
			Module:   "github.com/dagger/dagger-test-modules@73670b0338c02cdd190f56b34c6e25066c7c8875",
			Function: "fn",
			DBTest: func(t *testctx.T, db *dagui.DB) {
				require.NotEmpty(t, db.Spans.Order)
				var depCalled, rootCalled bool
				for _, s := range db.Spans.Order {
					switch s.Name {
					case "DepAlias.fn":
						require.Equal(t, "RootMod.Fn", strAttr(t, s, telemetry.ModuleCallerFunctionCallNameAttr))
						require.Equal(t, "github.com/dagger/dagger-test-modules@73670b0338c02cdd190f56b34c6e25066c7c8875", strAttr(t, s, telemetry.ModuleCallerRefAttr))
						require.Equal(t, "DepAlias.fn", strAttr(t, s, telemetry.ModuleFunctionCallNameAttr))
						require.Equal(t, "github.com/dagger/dagger-test-modules/dep@73670b0338c02cdd190f56b34c6e25066c7c8875", strAttr(t, s, telemetry.ModuleRefAttr))
						depCalled = true
					case "RootMod.fn":
						require.Equal(t, "", strAttr(t, s, telemetry.ModuleCallerFunctionCallNameAttr))
						require.Equal(t, "", strAttr(t, s, telemetry.ModuleCallerRefAttr))
						require.Equal(t, "RootMod.fn", strAttr(t, s, telemetry.ModuleFunctionCallNameAttr))
						require.Equal(t, "github.com/dagger/dagger-test-modules@73670b0338c02cdd190f56b34c6e25066c7c8875", strAttr(t, s, telemetry.ModuleRefAttr))
						rootCalled = true
					}
				}
				require.True(t, rootCalled)
				require.True(t, depCalled)
			},
		},
	}, slices.Concat(sdkExamples(), sdkCheckExamples(), sdkCommandExamples())...) {
		testName := ex.Name
		goldFile := ex.Name
		if ex.Golden != "" {
			goldFile = ex.Golden
		}
		if testName == "" {
			testName = ex.Function
			goldFile = ex.Function
			if ex.Module != "" {
				// don't use `/` in testName; it confuses testctx output in dagger telemetry
				testName = strings.Join([]string{path.Base(ex.Module), ex.Function}, "-")
				goldFile = path.Join(path.Base(ex.Module), ex.Function)
			}
		}
		t.Run(testName, func(ctx context.Context, t *testctx.T) {
			goldFile := `TestTelemetry/TestGolden/` + goldFile
			if ex.Setup != nil {
				ex.Setup(t)
			}
			out, db, logs := ex.Run(ctx, t, s)
			if ex.OutputTest != nil {
				ex.OutputTest(t, out)
			}
			switch {
			case ex.Flaky != "":
				cmp := golden.String(out, goldFile)()
				if !cmp.Success() {
					t.Log(cmp.(interface{ FailureMessage() string }).FailureMessage())
					t.Skip("Flaky: " + ex.Flaky)
				}
			case ex.FuzzyTest != nil:
				ex.FuzzyTest(t, out)
			default:
				golden.Assert(t, out, goldFile)
			}
			if ex.DBTest != nil {
				ex.DBTest(t, db)
			}
			if ex.LogTest != nil {
				ex.LogTest(t, db, logs.Records())
			}
		})
	}
}

// assertStalePatchLogged checks the generate-stale-check example's exported
// logs: the failing staleness check logs its patch on its own span, once,
// typed for diff highlighting. The golden alone can't show where it landed.
func assertStalePatchLogged(t *testctx.T, db *dagui.DB, logs []sdklog.Record) {
	// Only the check's own output matters here: the internal `git diff`
	// that renders the patch logs it verbosely on its own span too.
	var patches int
	for _, rec := range logs {
		body, _ := dagui.LogBodyString(rec)
		if !strings.Contains(body, "diff --git a/greeting.txt") {
			continue
		}
		span := db.Spans.Map[db.LogTargetSpanID(rec)]
		if span == nil || span.CheckName != "dag://#Viztest.generateStale.stale" {
			continue
		}
		patches++
		var contentType string
		rec.WalkAttributes(func(kv attribute.KeyValue) bool {
			if kv.Key == telemetry.ContentTypeAttr {
				contentType, _ = dagui.LogValueString(kv.Value)
			}
			return true
		})
		require.Equal(t, "text/x-diff", contentType, "the patch must be typed for diff highlighting")
	}
	require.Equal(t, 1, patches, "the failing staleness check must log its patch on its own span, once")
}

// assertFailedGeneratorNotSuggested checks the generate-fail-check example:
// a staleness check whose generator failed isn't tagged with the generator,
// so the report doesn't suggest running it.
func assertFailedGeneratorNotSuggested(t *testctx.T, db *dagui.DB) {
	var checks int
	for _, span := range db.Spans.Order {
		if span.CheckName != "dag://#Viztest.generateFail.stale" {
			continue
		}
		checks++
		require.Empty(t, span.CheckGenerator, "a failed generator must not be suggested as the fix")
	}
	require.NotZero(t, checks, "the staleness check must have a span")
}

func strAttr(t testing.TB, s *dagui.Span, name string) string {
	raw, _ := s.ExtraAttributes.Get(name)
	return unmarshalAs[string](t, raw)
}

func unmarshalAs[T any](t testing.TB, data json.RawMessage) T {
	var result T
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("failed to unmarshal JSON: %v", err)
	}
	return result
}

type Example struct {
	Name     string // a custom name for the example
	Golden   string // the golden file, when not derived from Name
	Module   string
	Function string
	Args     []string
	Check    bool
	Generate bool
	// verbosities 3 and higher do not work well with golden, they're not very deterministic atm
	Verbosity int
	Fail      bool
	// used for tests that need to see through errors (e.g. 'pending')
	RevealNoisySpans bool
	// by default, tests show the full expanded tree, unless this is set
	NoExpand bool
	// run without -v, as a user does by default
	Quiet bool
	// run with plain progress, as CI logs show a run, instead of the report
	Plain bool
	// if a reason is given for Flaky, ignore failures, but log the failure and the provided explanation.
	// ineffectual if FuzzyTest is in use.
	Flaky  string
	Env    []string
	DBTest func(*testctx.T, *dagui.DB)
	// Assertions on the log records the CLI exported, e.g. their attributes.
	LogTest func(*testctx.T, *dagui.DB, []sdklog.Record)
	// Additional output assertions that must hold even when updating goldens.
	OutputTest func(*testctx.T, string)
	// Using fuzzytest will eschew golden assertions and testdata and allow string assertions instead
	FuzzyTest func(*testctx.T, string)
	// Runs before the example, e.g. to write a fixture it needs.
	Setup func(*testctx.T)
	// Runs after the warm-ups, before the run the golden records, e.g. to
	// undo what a warm-up wrote to the workspace.
	AfterWarmup func(*testctx.T)
	// Normalize output that renders an SDK's internals, such as its build for
	// the default platform; see normalizeSDKOutput.
	NormalizeSDK bool
	// Keep the "⋯ waited X.Xs on …" that a row's duration gets once it spent a
	// second or more blocked on other work. Run drops it from every other
	// example, because the fixtures' work takes well under a second, and so
	// whether a row waited a second or more depends only on how busy the
	// engine is. An example sets KeepWaited when its fixture waits on purpose,
	// such as on a sleep, and its golden shows the suffix.
	KeepWaited bool
}

func (ex Example) Run(ctx context.Context, t *testctx.T, s TelemetrySuite) (string, *dagui.DB, *logRecorder) {
	// Each CLI must establish its own session rooted at the fixture's working
	// directory, not reuse the test runner's nested session and workspace.
	// Keep the runner host so the new session still uses the test engine.
	testEnv := slices.DeleteFunc(os.Environ(), func(env string) bool {
		return strings.HasPrefix(env, "DAGGER_SESSION_PORT=") || strings.HasPrefix(env, "DAGGER_SESSION_TOKEN=")
	})
	db, logs, otlpL := testDB(t)

	if ex.Module == "" {
		ex.Module = "./viztest"
	}

	var daggerArgs []string
	switch {
	case ex.Check:
		daggerArgs = []string{"--progress=report", "-v", "--workdir", ex.Module, "check"}
		if ex.Function != "" {
			daggerArgs = append(daggerArgs, ex.Function)
		}
	case ex.Generate:
		daggerArgs = []string{"--progress=report", "-v", "--workdir", ex.Module, "generate", "-y"}
		if ex.Function != "" {
			daggerArgs = append(daggerArgs, ex.Function)
		}
	default:
		daggerArgs = []string{"--progress=report", "-v", "call", "-m", ex.Module, ex.Function}
		if ex.Quiet {
			daggerArgs = []string{"--progress=report", "call", "-m", ex.Module, ex.Function}
		}
	}
	daggerArgs = append(daggerArgs, ex.Args...)
	if ex.Plain {
		daggerArgs[0] = "--progress=plain"
	}

	if ex.Verbosity > 0 {
		daggerArgs = append(daggerArgs, "-"+strings.Repeat("v", ex.Verbosity))
	}

	// For most of these tests we need to see what actually happened at least
	// within the example.
	if !ex.NoExpand {
		ex.Env = append(ex.Env, "DAGGER_EXPAND_COMPLETED=1")
	}

	if ex.RevealNoisySpans {
		ex.Env = append(ex.Env, "DAGGER_REVEAL=1")
	}

	// Compare final reports without timer-dependent heartbeat lines in either run.
	ex.Env = append(ex.Env, "DAGGER_REPORT_HEARTBEAT=0")

	realHome, _ := os.UserHomeDir()

	// NOTE: we care about CACHED states for these tests, so we need some way for
	// them to not be flaky (cache hit/miss), but still produce the same golden
	// output every time. So, we run everything twice. The first run will cache
	// the things that should be cacheable, and the second run will be the final
	// result. Each test is responsible for busting its own caches.
	//
	// A warm-up that adds to the workspace's lockfile, such as the first to
	// pull an image, changes the workspace the final run uploads, so that run
	// would miss what the warm-up cached: warm up again until the lockfile
	// holds still.
	lockFiles := ex.workspaceLocks()
	for warmups := 1; ; warmups++ {
		before := readWorkspaceLocks(lockFiles)
		warmupOnce(ctx, t, ex, daggerArgs, testEnv, s.Home, realHome)
		if readWorkspaceLocks(lockFiles) == before {
			break
		}
		if warmups == maxWarmups {
			t.Fatalf("dagger.lock still changed after %d warm-ups", maxWarmups)
		}
		t.Log("warm-up changed dagger.lock; warming up again")
	}
	if ex.AfterWarmup != nil {
		ex.AfterWarmup(t)
	}

	cmd := exec.Command(daggerBin, daggerArgs...)
	cmd.Env = append(
		slices.Clone(testEnv),
		fmt.Sprintf("HOME=%s", s.Home), // ignore any local Dagger Cloud auth
		"NO_COLOR=1",
		"OTEL_EXPORTER_OTLP_TRACES_LIVE=1",
		fmt.Sprintf("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=http://%s/v1/traces", otlpL.Addr().String()),
		fmt.Sprintf("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT=http://%s/v1/logs", otlpL.Addr().String()),
	)
	cmd.Env = append(cmd.Env, telemetry.PropagationEnv(ctx)...)
	cmd.Env = append(cmd.Env, ex.Env...)

	// still try use docker credentials even though we overrode HOME, lest we get rate limited
	if realHome != "" {
		cmd.Env = append(cmd.Env, fmt.Sprintf("DOCKER_CONFIG=%s/.docker", realHome))
	}

	errBuf := new(bytes.Buffer)
	outBuf := new(bytes.Buffer)
	cmd.Stderr = io.MultiWriter(errBuf, prefixw.New(testutil.NewTWriter(t), "stderr: "))
	cmd.Stdout = io.MultiWriter(outBuf, prefixw.New(testutil.NewTWriter(t), "stdout: "))

	err := cmd.Run()
	if ex.Fail {
		require.Error(t, err)
	} else {
		require.NoError(t, err)
	}

	// NOTE: stdout/stderr are in practice interleaved based on timing, but we
	// need a stable representation, so we just keep them separate.
	var expected string
	if outBuf.Len() > 0 {
		expected += "Expected stdout:\n\n" + outBuf.String() + "\n\n"
	}
	if errBuf.Len() > 0 {
		expected += "Expected stderr:\n\n" + errBuf.String()
	}

	nativePlatform := os.Getenv("_DAGGER_TESTS_ENGINE_PLATFORM")
	out := normalizeTelemetryNativePlatform(
		scrub.Stabilize(dropPortNotReadyWarnings(expected)),
		nativePlatform,
	)
	out = ex.normalizeWaited(out)
	if ex.NormalizeSDK {
		out = normalizeSDKOutput(out, nativePlatform, !ex.NoExpand)
	}
	return out, db, logs
}

// normalizeWaited drops the "⋯ waited" suffix of a duration from out, unless
// the example keeps it.
func (ex Example) normalizeWaited(out string) string {
	if ex.KeepWaited {
		return out
	}
	return dropWaited(out)
}

// maxWarmups bounds the warm-ups of an example whose lockfile keeps changing.
const maxWarmups = 3

// workspaceLocks returns the lockfiles the workspace an example runs in can
// write: the suite's, and for a `dagger check` or `dagger generate` in a
// fixture workspace of its own (a Module directory with a dagger.toml, such
// as viztest/sdks/checks/python), that workspace's, which it writes when the
// suite's doesn't exist yet.
func (ex Example) workspaceLocks() []string {
	locks := []string{"dagger.lock"}
	if (ex.Check || ex.Generate) && ex.Module != "" {
		if _, err := os.Stat(filepath.Join(ex.Module, "dagger.toml")); err == nil {
			locks = append(locks, filepath.Join(ex.Module, "dagger.lock"))
		}
	}
	return locks
}

// readWorkspaceLocks returns the contents of lockfiles, "" for one that
// doesn't exist.
func readWorkspaceLocks(paths []string) string {
	var contents []string
	for _, path := range paths {
		data, _ := os.ReadFile(path)
		contents = append(contents, string(data))
	}
	return strings.Join(contents, "\x00")
}

// removeFixtureWorkspaceLocks removes the lockfiles of viztest's fixture
// workspaces and any generated file left behind by an interrupted run.
// The suite keeps the lockfiles until it ends so the examples share pins.
func removeFixtureWorkspaceLocks() {
	locks, _ := filepath.Glob("viztest/sdks/checks/*/dagger.lock")
	for _, path := range append(locks, "viztest/sdks/checks/dang/generated.txt") {
		os.Remove(path)
	}
	// The subdirectory sdks-dang-generate-file-subdir runs from.
	os.Remove("viztest/sdks/checks/dang/sub/generated.txt")
	os.Remove("viztest/sdks/checks/dang/sub")
}

// warmupOnce runs an example's command once, to cache what it caches, without
// recording its output.
func warmupOnce(ctx context.Context, t *testctx.T, ex Example, daggerArgs, testEnv []string, home, realHome string) {
	ctx, span := otel.Tracer("dagger.io/golden").Start(ctx, "warmup")
	defer span.End()
	warmup := exec.Command(daggerBin, daggerArgs...)
	warmup.Env = append(
		slices.Clone(testEnv),
		fmt.Sprintf("HOME=%s", home), // ignore any local Dagger Cloud auth
	)
	warmup.Env = append(warmup.Env, telemetry.PropagationEnv(ctx)...)
	warmup.Env = append(warmup.Env, ex.Env...)

	// still try use docker credentials even though we overrode HOME, lest we get rate limited
	if realHome != "" {
		warmup.Env = append(warmup.Env, fmt.Sprintf("DOCKER_CONFIG=%s/.docker", realHome))
	}

	warmupBuf := new(bytes.Buffer)
	defer func() {
		if t.Failed() {
			t.Logf("warmup failed! output:\n%s", warmupBuf.String())
		}
	}()
	warmup.Stderr = warmupBuf
	warmup.Stdout = warmupBuf
	err := warmup.Run()
	if ex.Fail {
		require.Error(t, err)
	} else {
		require.NoError(t, err)
	}
}

func testDB(t *testctx.T) (*dagui.DB, *logRecorder, net.Listener) {
	db := dagui.NewDB()
	logs := &logRecorder{next: db.LogExporter()}
	l, err := net.Listen("tcp", ":0")
	require.NoError(t, err)

	srv := &http.Server{
		Handler: newReceiver(t, db, logs),
	}
	go srv.Serve(l)

	t.Cleanup(func() { srv.Close() })

	return db, logs, l
}

// logRecorder keeps every exported log record, with its attributes, for
// assertions the DB does not retain, then forwards it.
type logRecorder struct {
	next    sdklog.Exporter
	mu      sync.Mutex
	records []sdklog.Record
}

func (r *logRecorder) Export(ctx context.Context, logs []sdklog.Record) error {
	r.mu.Lock()
	for _, rec := range logs {
		r.records = append(r.records, rec.Clone())
	}
	r.mu.Unlock()
	return r.next.Export(ctx, logs)
}

func (r *logRecorder) Shutdown(ctx context.Context) error { return r.next.Shutdown(ctx) }

func (r *logRecorder) ForceFlush(ctx context.Context) error { return r.next.ForceFlush(ctx) }

func (r *logRecorder) Records() []sdklog.Record {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.records)
}

func newReceiver(t *testctx.T, traces sdktrace.SpanExporter, logs sdklog.Exporter) http.Handler {
	mux := http.NewServeMux()
	ps := &otlpReceiver{
		t:      t,
		traces: traces,
		logs:   logs,
	}
	mux.HandleFunc("POST /v1/traces", ps.TracesHandler)
	mux.HandleFunc("POST /v1/logs", ps.LogsHandler)
	mux.HandleFunc("POST /v1/metrics", ps.MetricsHandler)
	return mux
}

type otlpReceiver struct {
	t      *testctx.T
	traces sdktrace.SpanExporter
	logs   sdklog.Exporter
	mu     sync.Mutex
}

func (o *otlpReceiver) TracesHandler(w http.ResponseWriter, r *http.Request) {
	o.mu.Lock()
	defer o.mu.Unlock()

	body, err := io.ReadAll(r.Body)
	if err != nil {
		slog.Warn("error reading body", "err", err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	var req coltracepb.ExportTraceServiceRequest
	if err := proto.Unmarshal(body, &req); err != nil {
		slog.Error("error unmarshalling trace request", "payload", string(body), "error", err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	spans := telemetry.SpansFromPB(req.ResourceSpans)
	if err := o.traces.ExportSpans(r.Context(), spans); err != nil {
		slog.Error("error exporting spans", "error", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// Forward to the original telemetry so we can see it there too
	if len(telemetry.SpanProcessors) > 0 {
		telemetry.SpanForwarder{
			Processors: telemetry.SpanProcessors,
		}.ExportSpans(r.Context(), spans)
	}

	w.WriteHeader(http.StatusCreated)
}

func (o *otlpReceiver) LogsHandler(w http.ResponseWriter, r *http.Request) {
	o.mu.Lock()
	defer o.mu.Unlock()

	body, err := io.ReadAll(r.Body)
	if err != nil {
		slog.Warn("error reading body", "err", err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	var req collogspb.ExportLogsServiceRequest
	if err := proto.Unmarshal(body, &req); err != nil {
		slog.Error("error unmarshalling logs request", "payload", string(body), "error", err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if err := telemetry.ReexportLogsFromPB(r.Context(), o.logs, req.GetResourceLogs()); err != nil {
		slog.Error("error exporting spans", "error", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// Forward to the original telemetry so we can see it there too
	if len(telemetry.LogProcessors) > 0 {
		if err := telemetry.ReexportLogsFromPB(r.Context(), telemetry.LogForwarder{
			Processors: telemetry.LogProcessors,
		}, req.GetResourceLogs()); err != nil {
			slog.Warn("error forwarding logs", "error", err)
		}
	}

	w.WriteHeader(http.StatusCreated)
}

func (o *otlpReceiver) MetricsHandler(w http.ResponseWriter, r *http.Request) {
	// TODO
}

// brokenGoModulePlainOutput checks the plain progress of a Go module that
// fails to compile: the failed compile, titled with its package, and the
// compiler's error, with none of the Go SDK's or dagger/go's own steps, such
// as each package's build, around it.
func brokenGoModulePlainOutput(t *testctx.T, out string) {
	require.Contains(t, out, "sh /gobuild/build.sh dagger/broken")
	require.Contains(t, out, "./main.go:6:6: undefined: ctx")
	for _, internal := range []string{"GoSdk.moduleRuntime", "GoPackage.binary", "Gobuild.binary", "dispatch engine-call", "dagger-function-error", "/gobuild/gohdr"} {
		require.NotContains(t, out, internal)
	}
	// About 40 lines; it was over 10,000, with each package's build.
	require.Less(t, strings.Count(out, "\n"), 100, "plain progress runs on:\n%s", out)
}

// assertHiddenCallsShowNoRow checks the spans of the calls a session makes
// hidden (dagql.WithSkip), such as the Go SDK's container: they report their
// cache decision, and no view shows them as a row, not the terminal's default
// nor Cloud's trace view, which renders at dagui.ShowInternalVerbosity.
func assertHiddenCallsShowNoRow(t *testctx.T, db *dagui.DB) {
	hidden := map[dagui.SpanID]bool{}
	var sdkCall bool
	for _, span := range db.Spans.Order {
		if span.Internal && span.Passthrough && span.CallDigest != "" {
			hidden[span.ID] = true
			// The Go SDK's container sets GOTOOLCHAIN (goSDKContainer).
			if call := span.Call(); call != nil && call.Field == "withEnvVariable" && strings.Contains(span.Name, "withEnvVariable") {
				sdkCall = true
			}
		}
	}
	require.True(t, sdkCall, "loading the Go SDK reports its hidden calls")
	for _, verbosity := range []int{dagui.ShowCompletedVerbosity, dagui.ShowInternalVerbosity, dagui.ShowSpammyVerbosity} {
		opts := dagui.FrontendOpts{Verbosity: verbosity}
		for _, row := range db.RowsView(opts).Rows(opts).Order {
			require.False(t, hidden[row.Span.ID], "a hidden call's span is a row at verbosity %d: %s", verbosity, row.Span.Name)
		}
	}
}
