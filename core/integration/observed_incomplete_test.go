package core

// The tracer that records what an exec reads of an observed mount can miss
// reads. On a kernel that preempts tasks inside kernel code, its probes skip
// some events, and an exec that looks up more than the tracer's cap of paths
// overflows it. The engine then keeps no record of the exec. That is safe: the
// next change to the mount runs the exec again, and a listing names its check.
// A test that expects an exact listing, or expects an exec to be reused, would
// fail on such an exec, though the engine is right, so it must know which execs
// the engine observed incompletely.
//
// The engine says so in a log of the exec's span (observeMount in
// engine/engineutil/executor_observe.go), which no progress report of the CLI
// prints. The telemetry that a CLI exports does hold it, so the tests send that
// to a sink of their own and read the record there.

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
)

// incompleteObservationRecord is the part of the engine's log that does not
// depend on why the reads could not all be recorded: the tracer's skipped
// events and its cap on the paths of one observation both end in it.
const incompleteObservationRecord = "were not all recorded"

const (
	// observationSinkPort is where a container reaches the sink.
	observationSinkPort = 4318
	// observationAttempts is how many times a test whose premise is a complete
	// record makes its observation before it fails.
	observationAttempts = 3
	// observationBarrierWait is how long a test waits for the telemetry of a
	// session to catch up with an exec it ran.
	observationBarrierWait = 30 * time.Second
)

// manyLookups is a shell loop that looks up more names under dir than the
// tracer records for one observation (maxPaths in
// engine/ebpf/readtracer/tracer_linux.go), so the observation of an exec that
// runs it is always incomplete, whatever the kernel does.
func manyLookups(dir string) string {
	return fmt.Sprintf("i=0; while [ $i -lt 10100 ]; do test -e %s/missing$i; i=$((i+1)); done", dir)
}

// incompleteExec is an exec that the engine reported as observed incompletely.
type incompleteExec struct {
	// span is the id of the exec's span, in hex.
	span string
	// check is the check whose run the exec belongs to, or "" if it belongs to
	// none that the caller named.
	check string
}

// reportedIncompleteExecs returns the execs that the exports report as observed
// incompletely, each once, in the order of their span ids.
//
// It names the check of an exec by the span the exec ran under: the nearest
// ancestor of the exec's span whose name is one of known, which is how `dagger
// check` names a check ("Probe.chkRead"). An exec that two checks share has one
// span, so it is reported under the check that ran it first. A test then fails
// on the other check, which is the safe direction: it takes no listing of that
// check for the effect of an incomplete observation.
func reportedIncompleteExecs(traces []*coltracepb.ExportTraceServiceRequest, logs []*collogspb.ExportLogsServiceRequest, known []string) []incompleteExec {
	names := map[string]string{}
	parents := map[string]string{}
	for _, export := range traces {
		for _, resource := range export.ResourceSpans {
			for _, scope := range resource.ScopeSpans {
				for _, span := range scope.Spans {
					id := fmt.Sprintf("%x", span.SpanId)
					names[id] = span.Name
					parents[id] = fmt.Sprintf("%x", span.ParentSpanId)
				}
			}
		}
	}
	execs := map[string]incompleteExec{}
	for _, export := range logs {
		for _, resource := range export.ResourceLogs {
			for _, scope := range resource.ScopeLogs {
				for _, record := range scope.LogRecords {
					if !strings.Contains(record.Body.GetStringValue(), incompleteObservationRecord) {
						continue
					}
					exec := incompleteExec{span: fmt.Sprintf("%x", record.SpanId)}
					// The bound only keeps an export whose spans loop from looping here.
					for id, depth := exec.span, 0; id != "" && depth < 100; id, depth = parents[id], depth+1 {
						if slices.Contains(known, names[id]) {
							exec.check = names[id]
							break
						}
					}
					execs[exec.span] = exec
				}
			}
		}
	}
	reported := make([]incompleteExec, 0, len(execs))
	for _, exec := range execs {
		reported = append(reported, exec)
	}
	slices.SortFunc(reported, func(a, b incompleteExec) int { return strings.Compare(a.span, b.span) })
	return reported
}

// observationSink reads which execs the engine reported as observed
// incompletely, from the telemetry of the sessions that send to it.
type observationSink struct {
	sink *agentTraceSink
	// service is the sink as a container reaches it. It is nil for the sink of
	// a client made by connectWithTrace.
	service *core.Service
	// client is the client whose session sends to the sink, when the test reads
	// the sink while the session is open. It is nil when the sessions that
	// send have all ended before the test reads, as a CLI that a container ran
	// has: it exports what it holds before it exits.
	client *dagger.Client
	// seen are the execs that newIncomplete has returned, by span id.
	seen map[string]bool
}

// newObservationSink starts a sink that the dagger CLI of a container reaches
// (see cli).
func newObservationSink(ctx context.Context, t *testctx.T, c *dagger.Client) *observationSink {
	t.Helper()
	sink := newAgentTraceSink(t)
	base, err := url.Parse(sink.base)
	require.NoError(t, err)
	port, err := strconv.Atoi(base.Port())
	require.NoError(t, err)
	service := core.NewQuery(c).Host().Service([]core.PortForward{{Backend: port, Frontend: observationSinkPort}})
	_, err = service.Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = service.Stop(context.WithoutCancel(ctx)) })
	return &observationSink{sink: sink, service: service, seen: map[string]bool{}}
}

// observationSinkOf reads the sink of connectWithTrace, which receives the
// telemetry of the session of c.
func observationSinkOf(sink *agentTraceSink, c *dagger.Client) *observationSink {
	return &observationSink{sink: sink, client: c, seen: map[string]bool{}}
}

// cli runs the dagger CLI in the container, as a client of the engine under
// test whose telemetry goes to the sink. The engine gives every exec endpoints
// for the telemetry of its own session, which override any that the container
// sets with WithEnvVariable, so the command sets the sink's itself.
func (o *observationSink) cli(expect core.ReturnType, args ...string) core.WithContainerFunc {
	return func(ctr *core.Container) *core.Container {
		return ctr.
			With(o.bound).
			WithEnvVariable("XDG_STATE_HOME", "/tmp").
			WithMountedTemp("/tmp").
			WithExec(append([]string{"sh", "-c", o.exports() + `exec dagger "$@"`, "dagger"}, args...), core.ContainerWithExecOpts{
				DisableDaggerInDagger: true,
				Expect:                expect,
			})
	}
}

// bound gives the container the sink's service, under the name that exports
// points the CLI at.
func (o *observationSink) bound(ctr *core.Container) *core.Container {
	return ctr.WithServiceBinding("otel", o.service)
}

// exports is the start of a shell script that points every dagger CLI it runs at
// the sink, in a container that is bound (see bound). The script sets the
// endpoints itself, because the engine puts its own into the environment of
// every exec, and they override any that the container sets.
func (o *observationSink) exports() string {
	return fmt.Sprintf("export OTEL_EXPORTER_OTLP_ENDPOINT=http://otel:%[1]d OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=http://otel:%[1]d/v1/traces OTEL_EXPORTER_OTLP_LOGS_ENDPOINT=http://otel:%[1]d/v1/logs; ", observationSinkPort)
}

// await returns once the sink holds every log that the engine made before the
// call, where the session is still open and exports as it goes. The engine's
// logs reach the sink in the order it made them, so a log of a later exec is
// the proof.
func (o *observationSink) await(ctx context.Context, t *testctx.T) {
	t.Helper()
	if o.client == nil {
		return
	}
	marker := "observation-barrier-" + rand.Text()
	_, err := core.NewQuery(o.client).Container().From(alpineImage).WithExec([]string{"echo", marker}).Sync(ctx)
	require.NoError(t, err)
	deadline := time.Now().Add(observationBarrierWait)
	for {
		_, logs := o.sink.capture()
		if slices.ContainsFunc(logs, func(export *collogspb.ExportLogsServiceRequest) bool {
			for _, resource := range export.ResourceLogs {
				for _, scope := range resource.ScopeLogs {
					for _, record := range scope.LogRecords {
						if strings.Contains(record.Body.GetStringValue(), marker) {
							return true
						}
					}
				}
			}
			return false
		}) {
			return
		}
		require.True(t, time.Now().Before(deadline), "the telemetry of the session did not catch up in %s: no log of an exec that printed %s", observationBarrierWait, marker)
		time.Sleep(50 * time.Millisecond)
	}
}

// newIncomplete returns the execs that the engine has reported as observed
// incompletely since the last call, and names their checks from known.
func (o *observationSink) newIncomplete(known []string) []incompleteExec {
	traces, logs := o.sink.capture()
	var fresh []incompleteExec
	for _, exec := range reportedIncompleteExecs(traces, logs, known) {
		if !o.seen[exec.span] {
			o.seen[exec.span] = true
			fresh = append(fresh, exec)
		}
	}
	return fresh
}

// observationAttempt is one try of a test whose premise is that the engine
// holds a complete record of each exec the test relies on.
type observationAttempt struct {
	ctx  context.Context
	t    *testctx.T
	sink *observationSink
	// nonce is new for each attempt. A test puts it in the recipe of each exec
	// it relies on, so that the engine runs the exec again instead of taking
	// the result and the record of an earlier attempt.
	nonce string
	// incomplete are the execs that ended the attempt.
	incomplete []incompleteExec
}

// complete returns whether the engine observed every exec that the attempt has
// made since its last call to complete or skip completely. The test returns
// false from its attempt if it does not.
func (a *observationAttempt) complete() bool {
	a.t.Helper()
	a.sink.await(a.ctx, a.t)
	a.incomplete = append(a.incomplete, a.sink.newIncomplete(nil)...)
	return len(a.incomplete) == 0
}

// skip sets aside the execs that the attempt has made since its last call to
// complete or skip, for a test that makes execs it does not rely on records of.
func (a *observationAttempt) skip() {
	a.t.Helper()
	a.sink.await(a.ctx, a.t)
	a.sink.newIncomplete(nil)
}

// settle runs attempt until it returns true, at most observationAttempts times,
// and then fails the test. An attempt builds what the test needs from a.nonce,
// makes its execs, and returns false from a.complete() as soon as the engine
// has observed one that the test relies on incompletely. A failed assertion of
// the attempt ends the test as usual: the premise changes what the test
// observes, never what it accepts.
func (o *observationSink) settle(ctx context.Context, t *testctx.T, attempt func(a *observationAttempt) bool) {
	t.Helper()
	var last []incompleteExec
	for n := 1; n <= observationAttempts; n++ {
		a := &observationAttempt{ctx: ctx, t: t, sink: o, nonce: rand.Text()}
		if attempt(a) {
			return
		}
		last = a.incomplete
		t.Logf("attempt %d of %d: the engine observed %d exec(s) incompletely, so the test starts again: %v", n, observationAttempts, len(last), last)
	}
	require.Fail(t, "the engine observed an exec incompletely in every attempt", "%d attempts, the last: %v", observationAttempts, last)
}

// listingMismatch says how a check's place in a listing differs from what an
// edit asks of it, or "" if it does not. A listing names the check that the edit
// affects. It names no other, unless the engine reported an exec of the check as
// observed incompletely (excused), where no record says what the exec read, so
// any change of its mount runs it again.
func listingMismatch(name string, affected, listed, excused bool) string {
	switch {
	case affected && !listed:
		return fmt.Sprintf("the listing leaves out %s, which the edit affects", name)
	case !affected && listed && !excused:
		return fmt.Sprintf("the listing names %s, which the edit does not affect, and which the engine did not report as observed incompletely", name)
	}
	return ""
}

func (ChecksAffectedSuite) TestIncompleteExecsAreNamedByTheirCheck(ctx context.Context, t *testctx.T) {
	span := func(id, parent byte, name string) *tracepb.Span {
		return &tracepb.Span{SpanId: []byte{id}, ParentSpanId: []byte{parent}, Name: name}
	}
	spans := func(spans ...*tracepb.Span) *coltracepb.ExportTraceServiceRequest {
		return &coltracepb.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{Spans: spans}}}}}
	}
	record := func(span byte, body string) *logspb.LogRecord {
		return &logspb.LogRecord{SpanId: []byte{span}, Body: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: body}}}
	}
	logs := func(records ...*logspb.LogRecord) *collogspb.ExportLogsServiceRequest {
		return &collogspb.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{ScopeLogs: []*logspb.ScopeLogs{{LogRecords: records}}}}}
	}
	const warning = "the reads of /src were not all recorded, so this exec's result won't be reused after /src changes"

	// The spans arrive in two exports, and an exec's log twice. 1 is the report,
	// 2 and 5 are checks, 4 and 7 are the execs that ran under them, through the
	// calls that made them, and 8 is an exec under no check.
	traces := []*coltracepb.ExportTraceServiceRequest{
		spans(span(1, 0, "checks"), span(2, 1, "Probe.chkRead"), span(3, 2, "Container.withExec"), span(4, 3, "exec.run")),
		spans(span(5, 1, "Probe.chkMany"), span(6, 5, "Container.withExec"), span(7, 6, "exec.run"), span(8, 1, "exec.run"), span(9, 9, "exec.run")),
	}
	exports := []*collogspb.ExportLogsServiceRequest{
		logs(record(7, warning), record(4, "an exec's output"), record(4, warning)),
		logs(record(7, warning), record(8, warning), record(9, warning)),
	}
	known := []string{"Probe.chkRead", "Probe.chkMany"}
	require.Equal(t, []incompleteExec{
		{span: "04", check: "Probe.chkRead"},
		{span: "07", check: "Probe.chkMany"},
		{span: "08"},
		{span: "09"},
	}, reportedIncompleteExecs(traces, exports, known), "each exec is named by the nearest of its ancestors that is a known check, and an exec under none, or in a loop of spans, by none")
	require.Equal(t, []incompleteExec{{span: "04"}, {span: "07"}, {span: "08"}, {span: "09"}},
		reportedIncompleteExecs(traces, exports, nil), "an exec is named by none of the checks that the caller did not name")
	require.Empty(t, reportedIncompleteExecs(traces, exports[:0], known), "an exec with no log is not reported")
}

func (ChecksAffectedSuite) TestListingExcusesOnlyWhatTheEngineReported(ctx context.Context, t *testctx.T) {
	for _, tc := range []struct {
		name                      string
		affected, listed, excused bool
		wantMismatch              bool
	}{
		{"an affected check that is listed", true, true, false, false},
		{"an affected check that is listed and excused", true, true, true, false},
		{"an unaffected check that is not listed", false, false, false, false},
		{"an unaffected check that is not listed, and excused", false, false, true, false},
		{"an affected check that is left out", true, false, false, true},
		{"an affected check that is left out, though excused", true, false, true, true},
		{"an unaffected check that is listed", false, true, false, true},
		{"an unaffected check that is listed, and excused", false, true, true, false},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			got := listingMismatch("Probe.chkRead", tc.affected, tc.listed, tc.excused)
			if tc.wantMismatch {
				require.Contains(t, got, "Probe.chkRead")
			} else {
				require.Empty(t, got)
			}
		})
	}
}

// The engine reports an exec whose observation is incomplete to the session of
// its client, which a test of the session reads from its sink. This is the
// premise of every test that starts again when the engine reports one.
func (ObservedSuite) TestIncompleteObservationIsReportedToTheSession(ctx context.Context, t *testctx.T) {
	c, traces := connectWithTrace(ctx, t)
	sink := observationSinkOf(traces, c)
	query := core.NewQuery(c)
	src := query.Directory().WithNewFile("read", "one")
	_, err := query.Container().From(alpineImage).
		WithMountedObservedDirectory("/src", src.Observed()).
		WithExec([]string{"sh", "-c", ": " + rand.Text() + "; " + manyLookups("/src") + "; cat /src/read"}).
		Sync(ctx)
	require.NoError(t, err)
	sink.await(ctx, t)
	require.Len(t, sink.newIncomplete(nil), 1, "the engine reports the one exec that looked up more names than it records, to the client of the session")
}

// A test that takes a complete record as its premise starts again when the
// engine reports an exec of its attempt as observed incompletely, with a nonce
// that is new. The first attempt of this test makes an exec that always is, and
// the next makes an exec that is not, unless the kernel skips events, which
// starts a third attempt at most.
func (ObservedSuite) TestAnIncompleteObservationStartsTheAttemptAgain(ctx context.Context, t *testctx.T) {
	c, traces := connectWithTrace(ctx, t)
	sink := observationSinkOf(traces, c)
	query := core.NewQuery(c)
	src := query.Directory().WithNewFile("read", "one")
	var nonces []string
	sink.settle(ctx, t, func(a *observationAttempt) bool {
		nonces = append(nonces, a.nonce)
		script := ": " + a.nonce + "; cat /src/read"
		if len(nonces) == 1 {
			script = ": " + a.nonce + "; " + manyLookups("/src") + "; cat /src/read"
		}
		_, err := query.Container().From(alpineImage).
			WithMountedObservedDirectory("/src", src.Observed()).
			WithExec([]string{"sh", "-c", script}).
			Sync(ctx)
		require.NoError(t, err)
		return a.complete()
	})
	require.GreaterOrEqual(t, len(nonces), 2, "the report of the first attempt's exec started another")
	require.LessOrEqual(t, len(nonces), observationAttempts)
	require.Len(t, slices.Compact(slices.Sorted(slices.Values(nonces))), len(nonces), "each attempt has a nonce of its own")
}
