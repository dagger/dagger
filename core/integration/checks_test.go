package core

// These tests cover `dagger check`, which discovers and runs module check
// functions. They verify listing and running checks from SDK modules, legacy
// compat blueprints, and workspace-installed modules, plus checks called via
// `dagger api call`.
//
// See also:
// - generators_test.go: generator discovery and execution.
// - workspace_modules_test.go: installing modules into workspaces.

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"dagger.io/dagger/core"

	"dagger.io/dagger"
	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/engine/telemetryattrs"
	telemetry "github.com/dagger/otel-go"
	"github.com/dagger/testctx"
	"github.com/iancoleman/strcase"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
)

type ChecksSuite struct{}

func TestChecks(t *testing.T) {
	testctx.New(t, Middleware()...).RunTests(ChecksSuite{})
}

func (ChecksSuite) TestCollectionItemMetadata(ctx context.Context, t *testctx.T) {
	c, sink := connectWithTrace(ctx, t)
	fixture := artifactViewWorkspace(t, c, `type View {
  lint: Void @check { null }
  cases: Cases! { Cases(names: ["first", "second", "third"]) }
}
type Cases @collection {
  names: [String!]! @keys
  item(name: String!): TestCase! @get { TestCase(name: name) }
}
type TestCase {
  let name: String!
  check: Void @check { null }
}`)
	for run := range 2 {
		// Cached checks must still report each run's collection identity.
		_, err := fixture.WithEnvVariable("METADATA_RUN", fmt.Sprint(run)).
			With(daggerExec("check", "cases/check", "lint", "--generated=false")).CombinedOutput(ctx)
		require.NoError(t, err)

		var checks []*dagui.Span
		require.Eventually(t, func() bool {
			sink.read(func(db *dagui.DB) {
				checks = checks[:0]
				for _, span := range db.Spans.Order {
					if span.CheckName != "" && !span.IsRunning() {
						checks = append(checks, span)
					}
				}
			})
			return len(checks) == (run+1)*5
		}, time.Minute, 20*time.Millisecond)

		sink.read(func(_ *dagui.DB) {
			var items, ordinary, groups int
			for _, span := range checks {
				require.True(t, span.CheckPassed)
				item, _ := span.ExtraAttributes.Get(telemetryattrs.CheckCollectionItemAttr)
				switch {
				case span.CheckCollectionGroup:
					groups++
					require.Equal(t, "dag://#ViewTestCase.check", span.CheckName)
					require.Equal(t, "ViewTestCase.check", span.Name)
				case string(item) == "true":
					items++
					parent := span.ParentSpan
					for parent != nil && parent.CheckName == "" {
						parent = parent.ParentSpan
					}
					require.NotNil(t, parent, "collection item must be under its summary")
					require.Equal(t, "dag://#ViewTestCase.check", parent.CheckName)
					require.Regexp(t, "^view-test-case=(first|second|third)$", span.Name)
				default:
					ordinary++
					require.Equal(t, "false", string(item))
					require.Contains(t, span.CheckName, "lint")
				}
			}
			require.Equal(t, 3*(run+1), items)
			require.Equal(t, run+1, ordinary)
			require.Equal(t, run+1, groups)
		})
	}
}

// TestCheckRunSpanIsPassthrough covers the hidden field a check's body runs
// through. A failed span shows even when it's internal, so unless frontends
// show its children in its place, a failed check shows a cryptic
// View.__check_failing row above its own work. The function itself, called
// directly, keeps its span.
func (ChecksSuite) TestCheckRunSpanIsPassthrough(ctx context.Context, t *testctx.T) {
	c, sink := connectWithTrace(ctx, t)
	fixture := artifactViewWorkspace(t, c, `type View {
  failing: Void @check { raise "check body failed" }
}`).WithEnvVariable("CACHEBUSTER", rand.Text())

	_, err := fixture.With(daggerExecFail("check", "failing", "--generated=false")).Sync(ctx)
	require.NoError(t, err)
	_, err = fixture.WithExec([]string{"dagger", "api", "call", "view", "failing"}, core.ContainerWithExecOpts{
		Expect: core.ReturnTypeAny,
	}).Sync(ctx)
	require.NoError(t, err)

	// The engine's call spans, not the module process's "view:View.<field>"
	// span beneath them, which is passthrough either way.
	spansOf := func(db *dagui.DB, field string) []*dagui.Span {
		var spans []*dagui.Span
		for _, span := range db.Spans.Order {
			if call := span.Call(); call != nil && call.Field == field && span.Name == "View."+field && !span.IsRunning() {
				spans = append(spans, span)
			}
		}
		return spans
	}
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		sink.read(func(db *dagui.DB) {
			runs := spansOf(db, "__check_failing")
			if assert.NotEmpty(ct, runs, "the check's run span") {
				for _, run := range runs {
					assert.True(ct, run.IsFailed(), "the check's run span fails with the check")
					assert.True(ct, run.Passthrough, "the check's run span shows its children in its place")
				}
			}
			fns := spansOf(db, "failing")
			if assert.NotEmpty(ct, fns, "the function's own span") {
				for _, fn := range fns {
					assert.False(ct, fn.Passthrough, "the function's own span is not passthrough")
				}
			}

			// The check's cached run, Check.__run, reports its cache decision
			// to the remote cache on a span no view shows. The span is a leaf:
			// the check's body, and its own spans, hang where they would if it
			// reported nothing, which the frontend would change if the span
			// were above them (it drops the subtree of an internal call that
			// didn't fail). The engine's profiling span of the call's
			// execution has the same name and does parent the body's work,
			// as every executed call's does, so the report is the span that
			// carries the recipe of the entry the call returned.
			isReport := func(span *dagui.Span) bool {
				_, ok := span.ExtraAttributes.Get(telemetryattrs.CacheRecipeAttr)
				return ok && span.Name == "Check.__run"
			}
			var reports []*dagui.Span
			for _, span := range db.Spans.Order {
				if isReport(span) && !span.IsRunning() {
					reports = append(reports, span)
				}
			}
			if assert.NotEmpty(ct, reports, "the check's cached run reports a span") {
				for _, span := range reports {
					assert.True(ct, span.Internal, "the report of the check's run is internal")
					assert.True(ct, span.Passthrough, "the report of the check's run is passthrough: never a row")
					assert.NotEmpty(ct, span.CallDigest, "the report of the check's run names its call")
					assert.Zero(ct, span.ChildSpans.Len(), "the report of the check's run parents no span")
					if assert.NotNil(ct, span.ParentSpan) {
						assert.NotEmpty(ct, span.ParentSpan.CheckName, "the report of the check's run hangs from the check's span")
					}
				}
			}
			for _, run := range spansOf(db, "__check_failing") {
				for p := run.ParentSpan; p != nil; p = p.ParentSpan {
					assert.False(ct, isReport(p), "the check's body hangs from the check's span, not from the report of its run")
				}
			}
		})
	}, time.Minute, 100*time.Millisecond)
}

func checksTestEnv(t *testctx.T, c *dagger.Client) (*core.Container, error) {
	return specificTestEnv(t, c, "checks")
}

func specificTestEnv(t *testctx.T, c *dagger.Client, subfolder string) (*core.Container, error) {
	// java SDK is not embedded in the engine, so we mount the java sdk to be able
	// to test non released features
	javaSdkSrc, err := filepath.Abs("../../sdk/java")
	if err != nil {
		return nil, err
	}
	return core.NewQuery(c).Container().
		From(alpineImage).
		// init git in a directory containing both the modules and the java SDK
		// that way dagger sees this directory as the root
		WithWorkdir("/work").
		WithExec([]string{"apk", "add", "git"}).
		WithExec([]string{"git", "init"}).
		WithWorkdir("/work/modules/").
		WithMountedFile(testCLIBinPath, daggerCliFile(t, c)).
		WithDirectory(".", core.NewQuery(c).Host().Directory("./testdata/"+subfolder)).
		WithMountedDirectory("/work/sdk/java", core.NewQuery(c).Host().Directory(javaSdkSrc)).
		WithDirectory("app", core.NewQuery(c).Directory()), nil
}

// failedCheckStatuses returns the status message of each failed check span
// under the CLI command span named command, by the entry of checks that ends
// the check's name. It waits until every entry has a failed span.
//
// The report of `dagger check` cannot say why a check failed. It prints a failed
// exec's stderr only the first time that exec runs on an engine, and a later
// `dagger query` is another client, which can succeed where the command failed.
// The check's span, which Check.sync ends with the check's error, is the
// command's own record of it.
func failedCheckStatuses(ctx context.Context, t *testctx.T, sink *agentTraceSink, command string, checks ...string) map[string][]string {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for {
		sink.mu.Lock()
		spans := map[string]*tracepb.Span{}
		for _, req := range sink.traces {
			for _, resource := range req.ResourceSpans {
				for _, scope := range resource.ScopeSpans {
					for _, span := range scope.Spans {
						key := string(span.TraceId) + string(span.SpanId)
						if previous := spans[key]; previous == nil || span.EndTimeUnixNano >= previous.EndTimeUnixNano {
							spans[key] = span
						}
					}
				}
			}
		}
		statuses := map[string][]string{}
		for _, span := range spans {
			if span.EndTimeUnixNano <= span.StartTimeUnixNano || span.GetStatus().GetCode() != tracepb.Status_STATUS_CODE_ERROR {
				continue
			}
			name := ""
			for _, attr := range span.Attributes {
				if attr.Key == telemetry.CheckNameAttr {
					name = attr.GetValue().GetStringValue()
				}
			}
			underCommand := false
			for parent := span; parent != nil; parent = spans[string(parent.TraceId)+string(parent.ParentSpanId)] {
				if parent.Name == command {
					underCommand = true
					break
				}
			}
			if name == "" || !underCommand {
				continue
			}
			for _, check := range checks {
				if strings.HasSuffix(name, check) {
					statuses[check] = append(statuses[check], span.GetStatus().GetMessage())
				}
			}
		}
		changed := sink.changed
		sink.mu.Unlock()
		if len(statuses) == len(checks) {
			return statuses
		}
		select {
		case <-ctx.Done():
			require.NoError(t, ctx.Err(), "no failed span for every check of %q, got %v", command, statuses)
		case <-changed:
		}
	}
}

// requireExecFailures asserts that each check failed because its exec exited
// with 1, as its fixture's command does, and not for another reason, such as
// the engine refusing to run it.
func requireExecFailures(t *testctx.T, statuses map[string][]string) {
	t.Helper()
	for check, messages := range statuses {
		for _, message := range messages {
			require.Regexp(t, `^exit code: 1\b`, message, "check %s", check)
		}
	}
}

func (ChecksSuite) TestChecksDirectSDK(ctx context.Context, t *testctx.T) {
	for _, tc := range []struct {
		name string
		path string
	}{
		{"go", "hello-with-checks"},
		{"typescript", "hello-with-checks-ts"},
		{"python", "hello-with-checks-py"},
		{"java", "hello-with-checks-java"},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			c, sink := connectWithTrace(ctx, t)
			modGen, err := checksTestEnv(t, c)
			require.NoError(t, err)
			modGen = modGen.
				WithWorkdir(tc.path)
			typ := strcase.ToCamel(tc.path)
			// list checks
			out, err := modGen.
				With(daggerExec("check", "-l", "-f=link")).
				CombinedOutput(ctx)
			require.NoError(t, err)
			require.Contains(t, out, "passingCheck")
			require.Contains(t, out, "failingCheck")
			require.Contains(t, out, "passingContainer")
			require.Contains(t, out, "failingContainer")
			require.Contains(t, out, "test.lint")
			require.Contains(t, out, "test.unit")
			// run a specific passing check
			out, err = modGen.
				With(daggerExec("--progress=report", "check", "passing-*")).
				CombinedOutput(ctx)
			require.NoError(t, err)
			require.Regexp(t, typ+`\.passingCheck .*OK`, out)
			require.Regexp(t, typ+`\.passingContainer .*OK`, out)
			// A failing command exits 1, which is a result the engine caches, so a
			// repeat of the test on one engine would not run it, and its spans
			// would never arrive.
			failing := modGen.WithEnvVariable("CACHEBUSTER", rand.Text())
			// run a specific failing check
			out, err = failing.
				With(daggerExecFail("--progress=report", "check", "failing-*")).
				CombinedOutput(ctx)
			require.Regexp(t, typ+`\.failingCheck .*ERROR`, out)
			require.Regexp(t, typ+`\.failingContainer .*ERROR`, out)
			require.NotContains(t, out, "workspace owner client")
			require.NoError(t, err)
			requireExecFailures(t, failedCheckStatuses(ctx, t, sink,
				"dagger --progress=report check failing-*", typ+".failingCheck", typ+".failingContainer"))
			// run all checks
			out, err = failing.
				With(daggerExecFail("--progress=report", "check")).
				CombinedOutput(ctx)
			require.Regexp(t, typ+`\.passingCheck .*OK`, out)
			require.Regexp(t, typ+`\.passingContainer .*OK`, out)
			require.Regexp(t, typ+`\.failingCheck .*ERROR`, out)
			require.Regexp(t, typ+`\.failingContainer .*ERROR`, out)
			require.NotContains(t, out, "workspace owner client")
			require.NoError(t, err)
			requireExecFailures(t, failedCheckStatuses(ctx, t, sink,
				"dagger --progress=report check", typ+".failingCheck", typ+".failingContainer"))
		})
	}
}

func (ChecksSuite) TestChecksAPICall(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base, err := checksTestEnv(t, c)
	require.NoError(t, err)
	base = base.WithNewFile("dagger.toml", `[modules.hello-with-checks]
source = "hello-with-checks"
`)

	for _, tc := range []struct {
		name string
		fail bool
	}{
		{name: "passing-check"},
		{name: "failing-check", fail: true},
		{name: "passing-container"},
		{name: "failing-container", fail: true},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			ctr := base.WithExec([]string{"dagger", "api", "call", "hello-with-checks", tc.name}, core.ContainerWithExecOpts{
				Expect: core.ReturnTypeAny,
			})
			exitCode, err := ctr.ExitCode(ctx)
			require.NoError(t, err)
			if tc.fail {
				require.NotZero(t, exitCode, "a failing check must make dagger api call fail")
				out, err := ctr.CombinedOutput(ctx)
				require.NoError(t, err)
				require.Contains(t, out, "ERROR")
			} else {
				require.Zero(t, exitCode, "a passing check must make dagger api call succeed")
			}
		})
	}
}

func (ChecksSuite) TestChecksNoMatch(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	modGen, err := checksTestEnv(t, c)
	require.NoError(t, err)

	out, err := modGen.
		WithWorkdir("hello-with-checks").
		With(daggerExecFail("--progress=report", "check", "missing-check")).
		CombinedOutput(ctx)
	require.NoError(t, err)
	require.Contains(t, out, `no checks matched pattern "missing-check"`)
}

func (ChecksSuite) TestChecksViaLegacyBlueprintConfig(ctx context.Context, t *testctx.T) {
	for _, tc := range []struct {
		name string
		path string
	}{
		{"go", "hello-with-checks"},
		{"typescript", "hello-with-checks-ts"},
		{"python", "hello-with-checks-py"},
		{"java", "hello-with-checks-java"},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			c, sink := connectWithTrace(ctx, t)
			modGen, err := checksTestEnv(t, c)
			require.NoError(t, err)
			modGen = modGen.WithWorkdir("app").
				WithNewFile("dagger.json", `{"name":"app","blueprint":{"name":"blueprint","source":"../`+tc.path+`"}}`)
			// list checks
			out, err := modGen.
				With(daggerExec("check", "-l")).
				CombinedOutput(ctx)
			require.NoError(t, err)
			require.Contains(t, out, "passingCheck")
			require.Contains(t, out, "failingCheck")
			// run a specific passing check
			out, err = modGen.
				With(daggerExec("--progress=report", "check", "passing-check")).
				CombinedOutput(ctx)
			require.NoError(t, err)
			require.Regexp(t, `Blueprint\.passingCheck .*OK`, out)
			// A failing command exits 1, which is a result the engine caches, so a
			// repeat of the test on one engine would not run it, and its spans
			// would never arrive.
			failing := modGen.WithEnvVariable("CACHEBUSTER", rand.Text())
			// run a specific failing check
			out, err = failing.
				With(daggerExecFail("--progress=report", "check", "failing-check")).
				CombinedOutput(ctx)
			require.Regexp(t, `Blueprint\.failingCheck .*ERROR`, out)
			require.NotContains(t, out, "workspace owner client")
			require.NoError(t, err)
			requireExecFailures(t, failedCheckStatuses(ctx, t, sink,
				"dagger --progress=report check failing-check", "Blueprint.failingCheck"))
			// run all checks
			out, err = failing.
				With(daggerExecFail("--progress=report", "check")).
				CombinedOutput(ctx)
			require.Regexp(t, `Blueprint\.passingCheck .*OK`, out)
			require.Regexp(t, `Blueprint\.failingCheck .*ERROR`, out)
			require.NotContains(t, out, "workspace owner client")
			require.NoError(t, err)
			requireExecFailures(t, failedCheckStatuses(ctx, t, sink,
				"dagger --progress=report check", "Blueprint.failingCheck", "Blueprint.failingContainer"))
		})
	}
}

func (ChecksSuite) TestChecksGenerateAsCheck(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	modGen, err := checksTestEnv(t, c)
	require.NoError(t, err)
	modGen = modGen.WithWorkdir("hello-with-generate-checks")

	t.Run("list includes generator checks inline", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.
			With(daggerExec("check", "-l")).
			Stdout(ctx)
		require.NoError(t, err)
		require.Regexp(t, `HelloWithGenerateChecks\.passingCheck +1\b`, out)
		require.Regexp(t, `HelloWithGenerateChecks\.emptyGenerate\.stale +1\b`, out)
		require.Regexp(t, `HelloWithGenerateChecks\.nonEmptyGenerate\.stale +1\b`, out)
		require.NotContains(t, out, "Generators")
	})

	t.Run("list with generated=false excludes generators", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.
			With(daggerExec("check", "-l", "--generated=false")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		// Should only list regular checks, no Generators section
		require.Regexp(t, `HelloWithGenerateChecks\.passingCheck +1\b`, out)
		require.NotContains(t, out, "Generators")
		require.NotContains(t, out, "emptyGenerate")
		require.NotContains(t, out, "nonEmptyGenerate")
	})

	t.Run("list with generated=true includes all checks", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.
			With(daggerExec("check", "-l", "--generated=true")).
			Stdout(ctx)
		require.NoError(t, err)
		// Generated and regular checks are both included.
		require.Regexp(t, `HelloWithGenerateChecks\.emptyGenerate\.stale +1\b`, out)
		require.Regexp(t, `HelloWithGenerateChecks\.nonEmptyGenerate\.stale +1\b`, out)
		require.Contains(t, out, "passingCheck")
	})

	t.Run("run empty generator passes", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.
			With(daggerExec("--progress=report", "check", "empty-generate")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		// The run report has to name the check as the list does.
		require.Regexp(t, `HelloWithGenerateChecks\.emptyGenerate\.stale .*OK`, out)
	})

	t.Run("run non-empty generator fails", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.
			With(daggerExecFail("--progress=report", "check", "non-empty-generate")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Regexp(t, `HelloWithGenerateChecks\.nonEmptyGenerate\.stale .*ERROR`, out)
		require.Contains(t, out, "generated files are not up to date")
	})

	t.Run("the listed name selects the check", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.
			With(daggerExec("--progress=report", "check", "empty-generate/stale")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Regexp(t, `HelloWithGenerateChecks\.emptyGenerate\.stale .*OK`, out)
		require.NotContains(t, out, "HelloWithGenerateChecks.passingCheck")

		out, err = modGen.
			With(daggerExecFail("--progress=report", "check", "non-empty-generate/stale")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Regexp(t, `HelloWithGenerateChecks\.nonEmptyGenerate\.stale .*ERROR`, out)
	})

	t.Run("the artifact API resolves the address it reports", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.With(daggerQuery(`{currentWorkspace{artifacts{filterUri(uri:"**/stale"){items{uri path}}}}}`)).Stdout(ctx)
		require.NoError(t, err)
		listed := gjson.Get(out, "currentWorkspace.artifacts.filterUri.items").Array()
		require.Len(t, listed, 2)
		for _, check := range listed {
			uri := check.Get("uri").String()
			require.Contains(t, []string{"dag://#HelloWithGenerateChecks.emptyGenerate.stale", "dag://#HelloWithGenerateChecks.nonEmptyGenerate.stale"}, uri)
			out, err := modGen.With(daggerQuery(`{currentWorkspace{artifacts{filterUri(uri:%q){one{uri}}}}}`, uri)).Stdout(ctx)
			require.NoError(t, err)
			require.Equal(t, uri, gjson.Get(out, "currentWorkspace.artifacts.filterUri.one.uri").String())
		}
	})

	t.Run("a wildcard matching the generator still selects the check", func(ctx context.Context, t *testctx.T) {
		// "*" spans one segment, so this matches the generator and not the
		// longer check name; matching the generator selects its staleness check.
		out, err := modGen.
			With(daggerExec("check", "-l", "-f=link", "empty-*")).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "dag://#HelloWithGenerateChecks.emptyGenerate.stale\n", out)
		require.NotContains(t, out, "passingCheck")
	})

	t.Run("run all includes generators", func(ctx context.Context, t *testctx.T) {
		// Should fail because non-empty-generate produces changes
		out, err := modGen.
			With(daggerExecFail("--progress=report", "check")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Regexp(t, `HelloWithGenerateChecks\.passingCheck .*OK`, out)
		require.Regexp(t, `HelloWithGenerateChecks\.emptyGenerate\.stale .*OK`, out)
		require.Regexp(t, `HelloWithGenerateChecks\.nonEmptyGenerate\.stale .*ERROR`, out)
	})

	t.Run("run with generated=false skips generators", func(ctx context.Context, t *testctx.T) {
		// Should pass because only passing-check runs
		out, err := modGen.
			With(daggerExec("--progress=report", "check", "--generated=false")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Regexp(t, `HelloWithGenerateChecks\.passingCheck .*OK`, out)
		require.NotContains(t, out, "HelloWithGenerateChecks.emptyGenerate.stale")
		require.NotContains(t, out, "HelloWithGenerateChecks.nonEmptyGenerate.stale")
	})

	t.Run("run with generated=true includes all checks", func(ctx context.Context, t *testctx.T) {
		// Should fail because non-empty-generate produces changes
		out, err := modGen.
			With(daggerExecFail("--progress=report", "check", "--generated=true")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Regexp(t, `HelloWithGenerateChecks\.emptyGenerate\.stale .*OK`, out)
		require.Regexp(t, `HelloWithGenerateChecks\.nonEmptyGenerate\.stale .*ERROR`, out)
		require.Contains(t, out, "HelloWithGenerateChecks.passingCheck")
	})

	t.Run("generated requires a boolean", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.
			With(daggerExecFail("check", "--generated=maybe")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, `invalid argument "maybe" for "--generated" flag`)
	})
}

func (ChecksSuite) TestChecksSkipFlag(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	modGen, err := checksTestEnv(t, c)
	require.NoError(t, err)
	modGen = modGen.WithWorkdir("hello-with-checks")

	t.Run("list with skip excludes matching checks", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.
			With(daggerExec("check", "-l", "-f=link", "--skip", "failing-*")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "passingCheck")
		require.Contains(t, out, "passingContainer")
		require.Contains(t, out, "test.lint")
		require.Contains(t, out, "test.unit")
		require.NotContains(t, out, "failingCheck")
		require.NotContains(t, out, "failingContainer")
	})

	t.Run("list with glob skip pattern", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.
			With(daggerExec("check", "-l", "-f=link", "--skip", "**:unit")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "test.lint")
		require.NotContains(t, out, "test.unit")
	})

	t.Run("list with prefix skip pattern", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.
			With(daggerExec("check", "-l", "-f=link", "--skip", "test")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "passingCheck")
		require.NotContains(t, out, "test.lint")
		require.NotContains(t, out, "test.unit")
	})

	t.Run("list with include and skip combined", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.
			With(daggerExec("check", "-l", "-f=link", "test", "--skip", "**:unit")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "test.lint")
		require.NotContains(t, out, "test.unit")
		require.NotContains(t, out, "passingCheck")
	})

	t.Run("run with skip excludes matching checks", func(ctx context.Context, t *testctx.T) {
		// Should pass because the failing checks are skipped
		out, err := modGen.
			With(daggerExec("--progress=report", "check", "--skip", "failing-*")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Regexp(t, `HelloWithChecks\.passingCheck .*OK`, out)
		require.Regexp(t, `HelloWithChecks\.passingContainer .*OK`, out)
		require.NotContains(t, out, "HelloWithChecks.failingCheck")
		require.NotContains(t, out, "HelloWithChecks.failingContainer")
	})
}

func (ChecksSuite) TestWorkspaceCheckSkip(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	modGen, err := checksTestEnv(t, c)
	require.NoError(t, err)

	ctr := modGen.WithNewFile("dagger.toml", `[modules.hello-with-checks]
source = "hello-with-checks"
check.skip = ["failing-check", "failing-container"]
`)

	out, err := ctr.With(daggerExec("check", "-l", "-f=link")).CombinedOutput(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "passingCheck")
	require.Contains(t, out, "passingContainer")
	require.NotContains(t, out, "failingCheck")
	require.NotContains(t, out, "failingContainer")
}

func (ChecksSuite) TestWorkspaceCheckGeneratedSetting(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	modGen, err := checksTestEnv(t, c)
	require.NoError(t, err)

	// check-generated = false skips generate-as-checks by default.
	base := modGen.WithNewFile("dagger.toml", `check-generated = false

[modules.hello-with-generate-checks]
source = "hello-with-generate-checks"
`)

	t.Run("list excludes generators by default", func(ctx context.Context, t *testctx.T) {
		out, err := base.With(daggerExec("check", "-l", "-f=link")).CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.Contains(t, out, "passingCheck")
		require.NotContains(t, out, "emptyGenerate")
		require.NotContains(t, out, "nonEmptyGenerate")
	})

	t.Run("run passes by default despite stale generator", func(ctx context.Context, t *testctx.T) {
		out, err := base.With(daggerExec("--progress=report", "check")).CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.Regexp(t, `HelloWithGenerateChecks\.passingCheck .*OK`, out)
		require.NotContains(t, out, "HelloWithGenerateChecks.nonEmptyGenerate.stale")
	})

	t.Run("--generated=true flag overrides the config", func(ctx context.Context, t *testctx.T) {
		out, err := base.With(daggerExec("check", "-l", "-f=cli", "--generated=true")).Stdout(ctx)
		require.NoError(t, err, out)
		lines := strings.Split(strings.TrimSpace(out), "\n")
		require.Len(t, lines, 3)
		for i, tc := range []struct{ field, description string }{
			{"emptyGenerate.stale", "staleness check:"},
			{"nonEmptyGenerate.stale", "staleness check:"},
			{"passingCheck", "A regular passing check"},
		} {
			require.Equal(t, []string{"dag://#HelloWithGenerateChecks." + tc.field, "--generated=true"}, collectionCLIFields(t, lines[i]+"\n", "dagger check"))
			require.Contains(t, lines[i], "# "+tc.description)
		}
	})

	t.Run("--generated=false flag matches the config default", func(ctx context.Context, t *testctx.T) {
		out, err := base.With(daggerExec("check", "-l", "-f=link", "--generated=false")).CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.Contains(t, out, "passingCheck")
		require.NotContains(t, out, "emptyGenerate")
	})
}

func (ChecksSuite) TestWorkspaceCheckSkipRemote(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	remoteRef := workspaceSelectionRemoteRef(ctx, t, c, core.NewQuery(c).Directory().
		WithNewFile("dagger.toml", `[modules.hello-with-checks]
source = ".dagger/modules/hello-with-checks"
check.skip = ["failing-check", "failing-container"]
`).
		WithDirectory(".dagger/modules/hello-with-checks", core.NewQuery(c).Host().Directory(testDataPath(t, "checks", "hello-with-checks"))))

	out, err := core.NewQuery(c).Container().From(alpineImage).
		WithMountedFile(testCLIBinPath, daggerCliFile(t, c)).
		WithWorkdir("/empty").
		With(workspaceSelectionDaggerExec("-W", remoteRef, "check", "-l", "-f=link")).
		CombinedOutput(ctx)
	require.NoError(t, err, out)
	require.Contains(t, out, "passingCheck")
	require.Contains(t, out, "passingContainer")
	require.NotContains(t, out, "failingCheck")
	require.NotContains(t, out, "failingContainer")
}

// TestWorkspaceCheckRemoteDottedModulePath covers a workspace loaded from a git
// ref whose module source has a dot past its first path segment. It is a path
// inside the workspace, not a git host, so it must load from the repository
// rather than from the caller's host.
func (ChecksSuite) TestWorkspaceCheckRemoteDottedModulePath(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	remoteRef := workspaceSelectionRemoteRef(ctx, t, c, core.NewQuery(c).Directory().
		WithNewFile("dagger.toml", `[modules.hello-with-checks]
source = "ci/.dagger/hello-with-checks"
`).
		WithDirectory("ci/.dagger/hello-with-checks", core.NewQuery(c).Host().Directory(testDataPath(t, "checks", "hello-with-checks"))))

	out, err := core.NewQuery(c).Container().From(alpineImage).
		WithMountedFile(testCLIBinPath, daggerCliFile(t, c)).
		WithWorkdir("/empty").
		With(workspaceSelectionDaggerExec("-W", remoteRef, "check", "-l", "-f=link")).
		CombinedOutput(ctx)
	require.NoError(t, err, out)
	require.Contains(t, out, "passingCheck")
	require.NotContains(t, out, "does not exist")
}

// TestChecksReportUnloadableModules covers `dagger check`'s handling of a
// workspace module that cannot be loaded: the modules that do load still run,
// and the one that does not is reported as a check that fails. check stays a
// gate -- the run exits non-zero even when every check that ran passed -- but
// the report still covers every loadable module, and listing succeeds.
func (ChecksSuite) TestChecksReportUnloadableModules(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	base := workspaceFixture(t, c, "generators-broken")

	t.Run("generated=true retains load failures", func(ctx context.Context, t *testctx.T) {
		out, err := base.With(daggerExec("check", "-l", "-f=link", "--generated=true")).Stdout(ctx)
		require.NoError(t, err)
		paths := listedItemPaths(ctx, t, base.Directory("/work").AsWorkspace(), out)
		require.Contains(t, paths, "bad/load")
		require.Contains(t, paths, "good/verify")
		out, err = base.With(daggerExecFail("check", "--generated=true", "--progress=report")).CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.Regexp(t, `bad/load.*ERROR`, out)
	})

	t.Run("listing succeeds and names the module that could not be loaded", func(ctx context.Context, t *testctx.T) {
		out, err := base.
			With(daggerExec("check", "-l")).
			Stdout(ctx)
		require.NoError(t, err, out)
		require.Regexp(t, `(?m)^Good\.verify +1\b`, out)
		require.Regexp(t, `(?m)^bad +load`, out)
		require.Contains(t, out, "this workspace module could not be loaded")
	})

	t.Run("running reports the load failure as a failed check and still runs the rest", func(ctx context.Context, t *testctx.T) {
		// good/verify passes, so the non-zero exit can only come from the
		// module that could not be loaded.
		out, err := base.
			With(daggerExecFail("check", "--generated=false", "--progress=report")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Regexp(t, `Good\.verify .*OK`, out)
		require.Regexp(t, `bad/load.*ERROR`, out)
		require.Contains(t, out, `loading module "/work/.dagger/modules/bad"`)
	})

	t.Run("scoping to the broken module reports its load failure", func(ctx context.Context, t *testctx.T) {
		out, err := base.
			With(daggerExecFail("check", "bad", "--generated=false", "--progress=report")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Regexp(t, `bad/load.*ERROR`, out)
	})

	t.Run("scoping to the healthy module passes and never mentions the broken one", func(ctx context.Context, t *testctx.T) {
		out, err := base.
			With(daggerExec("check", "good", "--generated=false", "--progress=report")).
			CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.Regexp(t, `Good\.verify .*OK`, out)
		require.NotContains(t, out, "modules/bad")
	})

	t.Run("a module that cannot load does not suppress an SDK's derived check", func(ctx context.Context, t *testctx.T) {
		// The two reach allChecks from different places: the derived check is
		// built from workspace config (so it survives a module that cannot
		// load), the load-failure check from the load failures themselves.
		fixture := workspaceFixture(t, c, "sdk-generate-check").
			WithNewFile("dagger.toml", `[modules.alpha-sdk]
source = ".dagger/modules/alpha-sdk"

[sdks.alpha]
module = "alpha-sdk"

[sdks.alpha.scopes."alpha"]
is-module = true
name = "alpha"

[modules.bad]
source = ".dagger/modules/bad"
`).
			WithNewFile(".dagger/modules/bad/dagger-module.toml", `name = "bad"
engineVersion = "v0.21.9"

[runtime]
  source = "dang"
`).
			WithNewFile(".dagger/modules/bad/main.dang", "this is intentionally invalid dang source")
		out, err := fixture.
			With(daggerExec("check", "-l", "-f=link")).
			Stdout(ctx)
		require.NoError(t, err, out)
		require.ElementsMatch(t, []string{"alpha-sdk/generate/stale", "bad/load"}, listedItemPaths(ctx, t, fixture.Directory("/work").AsWorkspace(), out))
	})

	t.Run("a module missing its generated files is still told to generate", func(ctx context.Context, t *testctx.T) {
		// The reason best-effort loading cannot reuse generate's phrasing:
		// generate drops the "run `dagger generate`" advice because that is
		// what is running, and for check it is the fix (see ModuleLoadMode).
		out, err := workspaceFixture(t, c, "generate-load-failures").
			With(daggerExecFail("check", "ungenerated", "--progress=report")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "run `dagger generate`")
	})
}

func (ChecksSuite) TestChecksFailFast(ctx context.Context, t *testctx.T) {
	c, sink := connectWithTrace(ctx, t)
	modGen, err := checksTestEnv(t, c)
	require.NoError(t, err)
	modGen = modGen.WithWorkdir("hello-with-checks")
	// run all checks with --fail-fast; should fail because there are failing checks
	out, err := modGen.
		WithEnvVariable("CACHEBUSTER", rand.Text()).
		With(daggerExecFail("--progress=report", "check", "--fail-fast")).
		CombinedOutput(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "ERROR")

	// The report may show a failed descendant instead of the check's cancellation.
	// Observe the returned check outcome before cleanup can cancel any work.
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for {
		sink.mu.Lock()
		spans := map[string]*tracepb.Span{}
		for _, req := range sink.traces {
			for _, resource := range req.ResourceSpans {
				for _, scope := range resource.ScopeSpans {
					for _, span := range scope.Spans {
						key := string(span.TraceId) + string(span.SpanId)
						if previous := spans[key]; previous == nil || span.EndTimeUnixNano >= previous.EndTimeUnixNano {
							spans[key] = span
						}
					}
				}
			}
		}
		canceled := false
		for _, span := range spans {
			if span.EndTimeUnixNano <= span.StartTimeUnixNano || span.GetStatus().GetCode() != tracepb.Status_STATUS_CODE_ERROR || !strings.Contains(span.GetStatus().GetMessage(), "context canceled") {
				continue
			}
			for _, attr := range span.Attributes {
				if attr.Key != telemetry.CheckNameAttr || attr.GetValue().GetStringValue() == "" {
					continue
				}
				for parent := span; parent != nil; parent = spans[string(parent.TraceId)+string(parent.ParentSpanId)] {
					if parent.Name == "dagger --progress=report check --fail-fast" {
						canceled = true
						break
					}
				}
			}
		}
		changed := sink.changed
		sink.mu.Unlock()
		if canceled {
			break
		}
		select {
		case <-ctx.Done():
			require.NoError(t, ctx.Err(), "no canceled check outcome received from dagger check --fail-fast")
		case <-changed:
		}
	}
}

func (ChecksSuite) TestChecksParallel(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	// Each of the fixture's four checks fails when more than two of them run
	// at once. bust.txt keys the run, so no result is cached between runs.
	fixture := func() *core.Container {
		return workspaceFixture(t, c, "parallel-checks").
			WithNewFile("bust.txt", rand.Text())
	}

	t.Run("the limit bounds concurrent checks", func(ctx context.Context, t *testctx.T) {
		out, err := fixture().
			With(daggerExec("--progress=report", "check", "--parallel", "2")).
			CombinedOutput(ctx)
		require.NoError(t, err, out)
	})

	t.Run("-j is an alias", func(ctx context.Context, t *testctx.T) {
		out, err := fixture().
			With(daggerExec("--progress=report", "check", "-j", "1")).
			CombinedOutput(ctx)
		require.NoError(t, err, out)
	})

	t.Run("the environment sets the default", func(ctx context.Context, t *testctx.T) {
		out, err := fixture().
			WithEnvVariable("DAGGER_CHECK_PARALLEL", "2").
			With(daggerExec("--progress=report", "check")).
			CombinedOutput(ctx)
		require.NoError(t, err, out)
	})

	t.Run("the flag overrides the environment", func(ctx context.Context, t *testctx.T) {
		out, err := fixture().
			WithEnvVariable("DAGGER_CHECK_PARALLEL", "0").
			With(daggerExec("--progress=report", "check", "--parallel", "2")).
			CombinedOutput(ctx)
		require.NoError(t, err, out)
	})

	t.Run("without a limit all checks run at once", func(ctx context.Context, t *testctx.T) {
		out, err := fixture().
			With(daggerExecFail("--progress=report", "check")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "checks ran at once")
	})

	t.Run("a negative limit is rejected", func(ctx context.Context, t *testctx.T) {
		out, err := fixture().
			With(daggerExecFail("check", "--parallel=-1")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "must not be negative")
	})

	t.Run("an invalid environment value is rejected", func(ctx context.Context, t *testctx.T) {
		out, err := fixture().
			WithEnvVariable("DAGGER_CHECK_PARALLEL", "many").
			With(daggerExecFail("check")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "DAGGER_CHECK_PARALLEL")
	})
}

// TestChecksStartAcrossTheTree covers the order checks start in: round-robin
// over their address tree, when fewer than all of them run at once. The 120
// items of a collection all wait on one shared exec, which ends only once a
// sibling check of the collection, listed after it, has started. asChecks
// runs 100 at once, dagql's bound, and dagger check runs 10 at once with
// --parallel 10. In list order, the collection's items would take every
// slot, and the shared exec would wait out its 60 seconds and fail; so
// would dagger check with slots given out in no fixed order, nearly every
// time at 10. In tree order, the sibling starts in the first round.
func (ChecksSuite) TestChecksStartAcrossTheTree(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	fixture := func() *core.Container {
		// A fresh cache volume per run, so no run sees another's marker.
		volume := "check-order-" + rand.Text()
		names := make([]string, 120)
		for i := range names {
			names[i] = fmt.Sprintf("%q", fmt.Sprintf("case%03d", i))
		}
		return artifactViewWorkspace(t, c, fmt.Sprintf(`type View {
  cases: Cases! { Cases(names: [%s]) }
  sibling: Void @check {
    container.from("alpine:3.20")
      .withMountedCache("/sync", cacheVolume(%[2]q))
      .withExec(["touch", "/sync/started"])
      .sync
    null
  }
}
type Cases @collection {
  names: [String!]! @keys
  item(name: String!): Case! @get { Case(name: name) }
}
type Case {
  let name: String!
  check: Void @check {
    container.from("alpine:3.20")
      .withMountedCache("/sync", cacheVolume(%[2]q))
      .withExec(["sh", "-c", "i=0; until [ -e /sync/started ]; do i=$((i+1)); if [ $i -gt 600 ]; then echo 'the sibling check never started' >&2; exit 1; fi; sleep 0.1; done"])
      .sync
    null
  }
}`, strings.Join(names, ", "), volume))
	}

	t.Run("asChecks", func(ctx context.Context, t *testctx.T) {
		out, err := fixture().
			With(daggerQuery(`{ currentWorkspace { artifacts { filterTypes(types: ["Check"]) { asChecks { sync { pass error { message } } } } } } }`)).
			Stdout(ctx)
		require.NoError(t, err, out)
		var res struct {
			CurrentWorkspace struct {
				Artifacts struct {
					FilterTypes struct {
						AsChecks []struct {
							Sync struct {
								Pass  bool
								Error *struct{ Message string }
							}
						}
					}
				}
			}
		}
		require.NoError(t, json.Unmarshal([]byte(out), &res), out)
		checks := res.CurrentWorkspace.Artifacts.FilterTypes.AsChecks
		require.Len(t, checks, 121)
		for _, check := range checks {
			require.True(t, check.Sync.Pass, "%+v", check.Sync.Error)
		}
	})

	t.Run("dagger check", func(ctx context.Context, t *testctx.T) {
		out, err := fixture().
			With(daggerExec("--progress=report", "check", "--generated=false", "--parallel", "10")).
			CombinedOutput(ctx)
		require.NoError(t, err, out)
	})

	t.Run("items keep collection order", func(ctx context.Context, t *testctx.T) {
		out, err := fixture().
			With(daggerQuery(`{ currentWorkspace { artifacts { filterTypes(types: ["Check"]) { items { path dimensionKeys { key } } } } } }`)).
			Stdout(ctx)
		require.NoError(t, err, out)
		var res struct {
			CurrentWorkspace struct {
				Artifacts struct {
					FilterTypes struct {
						Items []struct {
							Path          []string
							DimensionKeys []struct{ Key string }
						}
					}
				}
			}
		}
		require.NoError(t, json.Unmarshal([]byte(out), &res), out)
		items := res.CurrentWorkspace.Artifacts.FilterTypes.Items
		require.Len(t, items, 121)
		for i, item := range items[:120] {
			require.Equal(t, []string{"cases", "check"}, item.Path)
			require.Len(t, item.DimensionKeys, 1)
			require.Equal(t, fmt.Sprintf("case%03d", i), item.DimensionKeys[0].Key)
		}
		require.Equal(t, []string{"sibling"}, items[120].Path)
	})
}

func (ChecksSuite) TestChecksAsToolchain(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	for _, tc := range []struct {
		name string
		path string
	}{
		{"go", "hello-with-checks"},
		{"typescript", "hello-with-checks-ts"},
		{"python", "hello-with-checks-py"},
		{"java", "hello-with-checks-java"},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			// Install hello-with-checks into the current workspace.
			modGen, err := checksTestEnv(t, c)
			require.NoError(t, err)
			modGen = modGen.
				WithWorkdir("app").
				WithNewFile("dagger.toml", fmt.Sprintf(`[modules.%s]
source = "../%s"
`, tc.path, tc.path))
			// Each SDK exposes the same check names.
			out, err := modGen.With(daggerExec("check", "-l", "-f=link")).Stdout(ctx)
			require.NoError(t, err)
			for _, name := range []string{"passingCheck", "failingCheck", "test.lint", "test.unit"} {
				require.Contains(t, out, "dag://#"+strcase.ToCamel(tc.path)+"."+name+"\n")
			}
			// run a specific passing check
			_, err = modGen.
				With(daggerExec("--progress=report", "check", tc.path+":passing-check")).
				CombinedOutput(ctx)
			require.NoError(t, err)
			// run a specific failing check
			_, err = modGen.
				With(daggerExecFail("--progress=report", "check", tc.path+":failing-check")).
				CombinedOutput(ctx)
			require.NoError(t, err)
			// run all checks
			_, err = modGen.
				With(daggerExecFail("--progress=report", "check")).
				CombinedOutput(ctx)
			require.NoError(t, err)
		})
	}
}

// The matrices of the workspace's SDKs, WorkspaceSDK.generate and its stale
// check, are built from the [sdks.*] configuration, and no module supplies
// them: a module's collection of WorkspaceSDK items contributes the items and
// nothing under them. A discovery of one of them loads no module, and lists the
// rows, with the paths, that the whole workspace lists for it. It loads the
// modules of a contextual SDK provider and of the install that skips its
// generator, which the provider inherits the skip from.
func (ChecksSuite) TestChecksSyntheticSDKGenerateMatrixLoadsNoModule(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	const sdks = `
[sdks.alpha]
module = "alpha-sdk"

[sdks.alpha.scopes."alpha"]
is-module = true
name = "alpha"
`
	const beta = `
[modules.beta-sdk]
source = ".dagger/modules/beta-sdk"

[sdks.beta]
module = "beta-sdk"

[sdks.beta.scopes."beta"]
clients = ["./alpha"]
`
	const alphaSource = `source = ".dagger/modules/alpha-sdk"`
	install := func(extra string) string {
		return "[modules.alpha-sdk]\n" + alphaSource + "\n" + extra + sdks
	}
	// discover lists the paths of the rows of a query's artifacts, by address,
	// and the plain progress of the session, in a session of its own.
	discover := func(ctx context.Context, t *testctx.T, config, artifacts string) (paths map[string]string, progress string) {
		t.Helper()
		ran := workspaceFixture(t, c, "sdk-generate-check").
			WithNewFile("dagger.toml", config).
			WithEnvVariable("NO_COLOR", "1").
			WithExec([]string{"dagger", "--progress=plain", "-vvv", "query", "-m", "core"}, core.ContainerWithExecOpts{
				Stdin: `{ currentWorkspace { artifacts` + artifacts + ` { items { uri path } } } }`,
			})
		out, err := ran.Stdout(ctx)
		require.NoError(t, err)
		progress, err = ran.Stderr(ctx)
		require.NoError(t, err)
		var decoded struct {
			CurrentWorkspace struct {
				Artifacts struct {
					Items []struct {
						URI  string
						Path []string
					}
				}
			}
		}
		require.NoError(t, json.Unmarshal([]byte(out), &decoded), out)
		paths = map[string]string{}
		for _, item := range decoded.CurrentWorkspace.Artifacts.Items {
			paths[item.URI] = strings.Join(item.Path, "/")
		}
		return paths, progress
	}
	const stale = "dag://#WorkspaceSDK.generate.stale"
	rows := func(matrix string) []string {
		return []string{matrix + "&module=alpha-sdk", matrix + "&module=beta-sdk"}
	}

	for _, matrix := range []string{stale, "dag://#WorkspaceSDK.generate"} {
		t.Run(matrix, func(ctx context.Context, t *testctx.T) {
			paths, progress := discover(ctx, t, install("")+beta, `(include: ["`+matrix+`"])`)
			require.Empty(t, loadedModules(progress, "alpha-sdk", "beta-sdk"), progress)
			require.ElementsMatch(t, rows(matrix), slices.Collect(maps.Keys(paths)))
		})
	}
	t.Run("the whole workspace loads the SDKs' modules and lists the same rows", func(ctx context.Context, t *testctx.T) {
		matrix, _ := discover(ctx, t, install("")+beta, `(include: ["`+stale+`"])`)
		whole, progress := discover(ctx, t, install("")+beta, ``)
		require.Equal(t, []string{"alpha-sdk", "beta-sdk"}, loadedModules(progress, "alpha-sdk", "beta-sdk"), progress)
		for uri, path := range matrix {
			require.Equal(t, path, whole[uri], uri)
		}
	})
	t.Run("a workspace main provider drops the module prefix", func(ctx context.Context, t *testctx.T) {
		// Each session is fresh: the provider is not served when the matrix's
		// discovery reads which module is main.
		config := install("main = true\n")
		matrix, progress := discover(ctx, t, config, `(include: ["`+stale+`"])`)
		require.Empty(t, loadedModules(progress, "alpha-sdk"), progress)
		whole, _ := discover(ctx, t, config, ``)
		// One SDK has no module key in its address.
		require.Equal(t, "generate/stale", whole[stale], "the whole workspace")
		require.Equal(t, map[string]string{stale: "generate/stale"}, matrix, "the matrix")
	})
	t.Run("a contextual provider inherits the skip of another install", func(ctx context.Context, t *testctx.T) {
		const raw = `
[modules.raw]
` + alphaSource + `
generate.skip = ["generate"]
`
		config := install("legacy-default-path = true\n") + raw
		matrix, progress := discover(ctx, t, config, `(include: ["`+stale+`"])`)
		whole, _ := discover(ctx, t, config, ``)
		require.Contains(t, loadedModules(progress, "alpha-sdk", "raw"), "alpha-sdk", progress)
		require.NotContains(t, whole, stale, "the whole workspace skips the check")
		require.Empty(t, matrix, "so does the matrix")
	})
	t.Run("the install that skips can provide an SDK too", func(ctx context.Context, t *testctx.T) {
		// raw skips its own generator, and alpha-sdk inherits the skip from it.
		config := install("legacy-default-path = true\n") + `
[modules.raw]
` + alphaSource + `
generate.skip = ["generate"]

[sdks.second]
module = "raw"
`
		matrix, progress := discover(ctx, t, config, `(include: ["`+stale+`"])`)
		whole, _ := discover(ctx, t, config, ``)
		require.Contains(t, loadedModules(progress, "alpha-sdk", "raw"), "alpha-sdk", progress)
		// With two SDKs the rows carry their module key.
		for uri := range whole {
			require.False(t, strings.HasPrefix(uri, stale), "the whole workspace skips both checks: %s", uri)
		}
		require.Empty(t, matrix, "so does the matrix")
	})
	// dagger check prints a row with its module key, which names the provider of
	// the SDK, and a replay of it selects that row of the matrix, loading no
	// module. A built-in provider (go) is no module the engine can load.
	cli := func(ctx context.Context, t *testctx.T, config, row string) (rows []string, progress string) {
		t.Helper()
		ran := workspaceFixture(t, c, "sdk-generate-check").
			WithNewFile("dagger.toml", config).
			WithEnvVariable("NO_COLOR", "1").
			WithExec([]string{"dagger", "--progress=plain", "-vvv", "check", "-l", "--all", "-f=link", row})
		out, err := ran.Stdout(ctx)
		require.NoError(t, err)
		progress, err = ran.Stderr(ctx)
		require.NoError(t, err)
		return strings.Fields(out), progress
	}
	t.Run("the command line replays a row with its module key", func(ctx context.Context, t *testctx.T) {
		row := stale + "&module=alpha-sdk"
		rows, progress := cli(ctx, t, install("")+beta, row)
		require.Empty(t, loadedModules(progress, "alpha-sdk", "beta-sdk"), progress)
		require.Equal(t, []string{row}, rows)
	})
	t.Run("the command line replays a row of a built-in provider", func(ctx context.Context, t *testctx.T) {
		row := stale + "&module=go"
		rows, progress := cli(ctx, t, install("")+beta+`
[modules.go]
source = "go"

[sdks.go]
module = "go"

[sdks.go.scopes."gox"]
is-module = true
name = "gox"
`, row)
		require.Empty(t, loadedModules(progress, "alpha-sdk", "beta-sdk"), progress)
		require.Equal(t, []string{row}, rows)
	})
}

// TestChecksSyntheticSDKGenerateAsCheck covers the check `dagger check`
// derives from an engine-injected SDK generator. A module-declared +generate
// function has always produced such a check; a workspace that moved to its
// SDK's built-in generate mechanism must keep it.
func (ChecksSuite) TestChecksSyntheticSDKGenerateAsCheck(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	const alphaOnly = `[modules.alpha-sdk]
source = ".dagger/modules/alpha-sdk"

[sdks.alpha]
module = "alpha-sdk"

[sdks.alpha.scopes."alpha"]
is-module = true
name = "alpha"
`
	// beta's scope generates a client for alpha's module scope, so beta's
	// generation depends on alpha's.
	const bothSDKs = alphaOnly + `
[modules.beta-sdk]
source = ".dagger/modules/beta-sdk"

[sdks.beta]
module = "beta-sdk"

[sdks.beta.scopes."beta"]
clients = ["./alpha"]
`

	// beta owns its own module scope here, so the two SDKs share no dependency
	// edge and one stale scope can only fail its owner's check.
	const independentSDKs = alphaOnly + `
[modules.beta-sdk]
source = ".dagger/modules/beta-sdk"

[sdks.beta]
module = "beta-sdk"

[sdks.beta.scopes."beta"]
is-module = true
name = "beta"
`

	const alphaMarker = "/work/alpha/generated/alpha.txt"

	// generated returns the fixture with config applied and every SDK scope
	// already generated, which is the state a derived check passes in.
	generated := func(ctx context.Context, t *testctx.T, config string) *core.Container {
		t.Helper()
		ctr := workspaceFixture(t, c, "sdk-generate-check").
			WithNewFile("dagger.toml", config).
			WithEnvVariable("_EXPERIMENTAL_DAGGER_CLI_BIN", testCLIBinPath).
			With(nonNestedDevEngine(c)).
			With(daggerNonNestedExec("generate", "-y"))
		// Evaluate here so a setup failure reports what generate printed
		// instead of surfacing as a bare exit code from a later assertion.
		out, err := ctr.CombinedOutput(ctx)
		require.NoError(t, err, out)
		return ctr
	}

	t.Run("generating twice changes nothing", func(ctx context.Context, t *testctx.T) {
		// The derived check is only meaningful if regenerating an already
		// generated scope is a no-op, so assert that before anything else.
		out, err := generated(ctx, t, alphaOnly).
			With(daggerNonNestedExec("generate", "-y")).
			CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.Contains(t, out, "no changes to apply")
	})

	t.Run("list includes the derived check", func(ctx context.Context, t *testctx.T) {
		out, err := generated(ctx, t, alphaOnly).
			With(daggerNonNestedExec("check", "-l", "-f=cli")).
			Stdout(ctx)
		require.NoError(t, err, out)
		// Generator exposes its stale check at a child address.
		require.Equal(t, []string{"dag://#WorkspaceSDK.generate.stale"}, collectionCLIFields(t, out, "dagger check"))
		require.Contains(t, out, "# staleness check:")
	})

	t.Run("the generator keeps the un-suffixed name", func(ctx context.Context, t *testctx.T) {
		// The up-to-date leaf exists so the two lists never show the same name.
		out, err := generated(ctx, t, alphaOnly).
			With(daggerNonNestedExec("generate", "-l", "-f=cli")).
			Stdout(ctx)
		require.NoError(t, err, out)
		require.Equal(t, []string{"dag://#WorkspaceSDK.generate"}, collectionCLIFields(t, out, "dagger generate"))
	})

	t.Run("generated=false excludes the derived check", func(ctx context.Context, t *testctx.T) {
		out, err := generated(ctx, t, alphaOnly).
			With(daggerNonNestedExec("check", "-l", "-f=link", "--generated=false")).
			Stdout(ctx)
		require.NoError(t, err, out)
		require.Empty(t, out)
	})

	t.Run("generated=true includes the derived check", func(ctx context.Context, t *testctx.T) {
		out, err := generated(ctx, t, alphaOnly).
			With(daggerNonNestedExec("check", "-l", "-f=link", "--generated=true")).
			Stdout(ctx)
		require.NoError(t, err, out)
		require.Equal(t, []string{"alpha-sdk/generate/stale"}, listedItemPaths(ctx, t, generated(ctx, t, alphaOnly).Directory("/work").AsWorkspace(), out))
	})

	t.Run("check-generated false excludes the derived check", func(ctx context.Context, t *testctx.T) {
		out, err := generated(ctx, t, "check-generated = false\n\n"+alphaOnly).
			With(daggerNonNestedExec("check", "-l", "-f=link")).
			Stdout(ctx)
		require.NoError(t, err, out)
		require.Empty(t, out)
	})

	t.Run("skip excludes the derived check", func(ctx context.Context, t *testctx.T) {
		out, err := generated(ctx, t, alphaOnly).
			With(daggerNonNestedExec("check", "-l", "-f=link", "--skip", "alpha-sdk/generate")).
			Stdout(ctx)
		require.NoError(t, err, out)
		require.Empty(t, out)
	})

	t.Run("a configured module skip excludes the derived check", func(ctx context.Context, t *testctx.T) {
		config := alphaOnly + `
[modules.alpha-sdk.check]
skip = ["generate"]
`
		out, err := generated(ctx, t, config).
			With(daggerNonNestedExec("check", "-l", "-f=link")).
			Stdout(ctx)
		require.NoError(t, err, out)
		require.Empty(t, out)
	})

	t.Run("a workspace main provider drops the module prefix", func(ctx context.Context, t *testctx.T) {
		config := strings.Replace(alphaOnly,
			`source = ".dagger/modules/alpha-sdk"`,
			`source = ".dagger/modules/alpha-sdk"
main = true`, 1)
		out, err := generated(ctx, t, config).
			With(daggerNonNestedExec("check", "-l", "-f=link")).
			Stdout(ctx)
		require.NoError(t, err, out)
		require.Equal(t, []string{"generate/stale"}, listedItemPaths(ctx, t, generated(ctx, t, config).Directory("/work").AsWorkspace(), out))
	})

	t.Run("the derived check passes when the scope is generated", func(ctx context.Context, t *testctx.T) {
		out, err := generated(ctx, t, alphaOnly).
			With(daggerNonNestedExec("--progress=report", "check", "alpha-sdk/generate")).
			CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.Regexp(t, `WorkspaceSDK\.generate\.stale .*OK`, out)
	})

	t.Run("the listed name selects the derived check", func(ctx context.Context, t *testctx.T) {
		// The printed command must select only this SDK.
		base := generated(ctx, t, bothSDKs)
		out, err := base.
			With(daggerNonNestedExec("check", "-l", "-f=cli", "alpha-sdk/generate/stale")).
			Stdout(ctx)
		require.NoError(t, err, out)
		require.Equal(t, []string{"dag://#WorkspaceSDK.generate.stale&module=alpha-sdk"}, collectionCLIFields(t, out, "dagger check"))
		require.NotContains(t, out, "beta-sdk")

		command := collectionCLIFields(t, out, "dagger")
		args := append([]string{"--progress=report"}, command...)
		out, err = base.
			With(daggerNonNestedExec(args...)).
			CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.Regexp(t, `module=alpha-sdk .*OK`, out)

		// Running it is what makes a stale scope fail under that name.
		out, err = base.
			WithoutFile(alphaMarker).
			With(daggerNonNestedExecFail(args...)).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Regexp(t, `module=alpha-sdk .*ERROR`, out)
	})

	t.Run("skipping the listed name excludes the derived check", func(ctx context.Context, t *testctx.T) {
		out, err := generated(ctx, t, alphaOnly).
			With(daggerNonNestedExec("check", "-l", "-f=link", "--skip", "alpha-sdk/generate/stale")).
			CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.NotContains(t, out, "dag://#WorkspaceSDK.generate.stale")
	})

	t.Run("the derived check fails when the scope is stale", func(ctx context.Context, t *testctx.T) {
		out, err := generated(ctx, t, alphaOnly).
			WithoutFile(alphaMarker).
			With(daggerNonNestedExecFail("--progress=report", "check", "alpha-sdk/generate")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Regexp(t, `WorkspaceSDK\.generate\.stale .*ERROR`, out)
		require.Contains(t, out, "generated files are not up to date")
	})

	t.Run("an explicit check cannot share the generator address", func(ctx context.Context, t *testctx.T) {
		config := strings.Replace(alphaOnly,
			`.dagger/modules/alpha-sdk"`,
			`.dagger/modules/alpha-sdk-checked"`, 1)
		base := workspaceFixture(t, c, "sdk-generate-check").
			WithNewFile("dagger.toml", config).
			WithEnvVariable("_EXPERIMENTAL_DAGGER_CLI_BIN", testCLIBinPath).
			With(nonNestedDevEngine(c))
		out, err := base.
			With(daggerNonNestedExecFail("check", "-l")).
			CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.Contains(t, out, `ambiguous artifact path "alpha-sdk/generate"`)
	})

	t.Run("each SDK gets its own check", func(ctx context.Context, t *testctx.T) {
		out, err := generated(ctx, t, bothSDKs).
			With(daggerNonNestedExec("check", "-l", "--all", "-f=link")).
			CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.Equal(t, "dag://#WorkspaceSDK.generate.stale&module=alpha-sdk\ndag://#WorkspaceSDK.generate.stale&module=beta-sdk\n", out)
	})

	t.Run("each SDK check covers its own generated files", func(ctx context.Context, t *testctx.T) {
		// Dependency generation prepares inputs; each changeset contains only its own SDK output.
		out, err := generated(ctx, t, bothSDKs).
			WithoutFile(alphaMarker).
			With(daggerNonNestedExecFail("--progress=report", "check")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Regexp(t, `module=alpha-sdk .*ERROR`, out)
		require.Regexp(t, `module=beta-sdk .*OK`, out)
	})

	t.Run("an independent SDK's check is unaffected", func(ctx context.Context, t *testctx.T) {
		out, err := generated(ctx, t, independentSDKs).
			WithoutFile(alphaMarker).
			With(daggerNonNestedExecFail("--progress=report", "check")).
			CombinedOutput(ctx)
		require.NoError(t, err)
		require.Regexp(t, `module=alpha-sdk .*ERROR`, out)
		require.Regexp(t, `module=beta-sdk .*OK`, out)
	})
}
