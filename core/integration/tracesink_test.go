package core

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"dagger.io/dagger/core"

	"dagger.io/dagger"
	"dagger.io/dagger/engineconn"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/engine/agentcontrol"
	telemetry "github.com/dagger/otel-go"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"
)

// agentTraceSink is the consumer half of a trace-driven client, stood up
// in-process: an OTLP endpoint the session's CLI forwards engine telemetry
// to, folded into the same dagui.DB a frontend builds its view from. Tests
// that need to observe what the engine actually published (call payloads,
// spans, log records) use it in place of a canned approximation.
//
// A frontend owns its DB single-threaded, so ingest (HTTP handler
// goroutines) and the test's reads are serialized on one mutex rather than
// the DB being made concurrent.
//
// It also KEEPS every export request it was handed, in arrival order, so a
// capture of a real session can be served back as a recording.
type agentTraceSink struct {
	mu     sync.Mutex
	db     *dagui.DB
	logExp sdklog.Exporter
	base   string
	conn   engineconn.EngineConn
	// changed is closed and replaced after every ingested export, waking
	// observers blocked in restorableCapture.
	changed chan struct{}

	traces []*coltracepb.ExportTraceServiceRequest
	logs   []*collogspb.ExportLogsServiceRequest

	timing sinkTiming

	// onArrival, when set, is called as each export reaches a handler, after
	// its arrival is stamped and before the handler waits for mu. A test that
	// holds mu to make an export wait uses it to know the export has arrived.
	// It is set before the first export it is meant to see, and not changed
	// while handlers run.
	onArrival func()
}

func newAgentTraceSink(t testing.TB) *agentTraceSink {
	t.Helper()
	db := dagui.NewDB()
	sink := &agentTraceSink{db: db, logExp: db.LogExporter(), changed: make(chan struct{}), timing: sinkTiming{start: time.Now()}}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/traces", sink.tracesHandler)
	mux.HandleFunc("POST /v1/logs", sink.logsHandler)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := &http.Server{Handler: mux}
	go srv.Serve(l) //nolint:errcheck
	t.Cleanup(func() { srv.Close() })
	// A test waiting for telemetry that never came fails with only a
	// timeout; say how the sink answered the exports it was sent.
	t.Cleanup(func() {
		if t.Failed() {
			sink.mu.Lock()
			defer sink.mu.Unlock()
			t.Log(sink.timing.report())
		}
	})

	sink.base = "http://" + l.Addr().String()
	return sink
}

// clientOpts points the CLI session this client spawns at the sink. LIVE is
// what makes a still-running agent's loop span arrive at all: without it the
// CLI only forwards spans once they have ended.
func (sink *agentTraceSink) clientOpts() []dagger.ClientOpt {
	return []dagger.ClientOpt{
		dagger.WithEnvironmentVariable("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", sink.base+"/v1/traces"),
		dagger.WithEnvironmentVariable("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", sink.base+"/v1/logs"),
		dagger.WithEnvironmentVariable("OTEL_EXPORTER_OTLP_TRACES_LIVE", "1"),
	}
}

// arrive stamps the arrival of an export of the given kind, which its handler
// times its wait for mu from, and tells onArrival.
func (sink *agentTraceSink) arrive(kind string) sinkExport {
	ex := sinkExport{kind: kind, arrived: time.Now()}
	if sink.onArrival != nil {
		sink.onArrival()
	}
	return ex
}

func (sink *agentTraceSink) tracesHandler(w http.ResponseWriter, r *http.Request) {
	ex := sink.arrive("traces")
	sink.mu.Lock()
	defer sink.mu.Unlock()
	ex.lockWait = time.Since(ex.arrived)
	defer func() {
		ex.total = time.Since(ex.arrived)
		sink.timing.record(ex)
	}()
	body, err := io.ReadAll(r.Body)
	ex.read, ex.bytes = time.Since(ex.arrived)-ex.lockWait, len(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req coltracepb.ExportTraceServiceRequest
	if err := proto.Unmarshal(body, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	sink.traces = append(sink.traces, &req)
	for _, rs := range req.ResourceSpans {
		for _, ss := range rs.ScopeSpans {
			ex.items += len(ss.Spans)
		}
	}
	if err := sink.db.ExportSpans(r.Context(), telemetry.SpansFromPB(req.ResourceSpans)); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	sink.notifyLocked()
	w.WriteHeader(http.StatusCreated)
}

func (sink *agentTraceSink) logsHandler(w http.ResponseWriter, r *http.Request) {
	ex := sink.arrive("logs")
	sink.mu.Lock()
	defer sink.mu.Unlock()
	ex.lockWait = time.Since(ex.arrived)
	defer func() {
		ex.total = time.Since(ex.arrived)
		sink.timing.record(ex)
	}()
	body, err := io.ReadAll(r.Body)
	ex.read, ex.bytes = time.Since(ex.arrived)-ex.lockWait, len(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req collogspb.ExportLogsServiceRequest
	if err := proto.Unmarshal(body, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	sink.logs = append(sink.logs, &req)
	for _, rl := range req.ResourceLogs {
		for _, sl := range rl.ScopeLogs {
			ex.items += len(sl.LogRecords)
		}
	}
	if err := telemetry.ReexportLogsFromPB(r.Context(), sink.logExp, req.GetResourceLogs()); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	sink.notifyLocked()
	w.WriteHeader(http.StatusCreated)
}

// connectWithTrace creates a source session whose agent control records and
// payloads are observable by tests. The resulting recipes come from committed
// agent telemetry, never from an engine-local LLM handle. It explicitly starts
// the from-source CLI even when the test process is nested, without changing
// the process-global session environment.
func connectWithTrace(ctx context.Context, t *testctx.T, configs ...engineconn.Config) (*dagger.Client, *agentTraceSink) {
	t.Helper()
	require.LessOrEqual(t, len(configs), 1)
	var cfg engineconn.Config
	if len(configs) == 1 {
		cfg = configs[0]
	}
	sink := newAgentTraceSink(t)
	cfg.UnsetEnv = append(slices.Clone(cfg.UnsetEnv), "DAGGER_SESSION_PORT", "DAGGER_SESSION_TOKEN")
	cfg.ExtraEnv = append(slices.Clone(cfg.ExtraEnv),
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT="+sink.base+"/v1/traces",
		"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT="+sink.base+"/v1/logs",
		"OTEL_EXPORTER_OTLP_TRACES_LIVE=1",
	)
	conn, found, err := engineconn.FromLocalCLI(ctx, &cfg)
	require.NoError(t, err)
	require.True(t, found, "set _EXPERIMENTAL_DAGGER_CLI_BIN to the from-source CLI")
	sink.conn = conn
	return connect(ctx, t, dagger.WithConn(conn)), sink
}

// captureLLMRecipe seeds an inert agent with the given conversation and waits for
// its committed anchor's entire payload closure to cross the telemetry wire. The
// temporary agent never starts a loop. Returning an encoded recipe rather than
// its local seed ID allows the caller to close the source and use a fresh client.
// This is capture evidence, not archive finalization evidence.
func (sink *agentTraceSink) captureLLMRecipe(ctx context.Context, t *testctx.T, c *dagger.Client, llm *core.LLM) (core.ID, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	seed, err := llm.ID(ctx)
	if err != nil {
		return "", err
	}
	name := "recipe-capture-" + rand.Text()
	_, err = rehydrateAgent(ctx, t, c, string(seed), name, name, "IDLE", "")
	if err != nil {
		return "", err
	}
	return sink.committedRecipe(ctx, name)
}

// unownedRecipe strips the owner stamp the capturing agent puts on the
// committed conversation. The stamp names the capture's random handle, so
// tests comparing or inspecting the captured conversation itself use this.
func unownedRecipe(t *testctx.T, recipe core.ID) core.ID {
	t.Helper()
	var id call.ID
	require.NoError(t, id.Decode(string(recipe)))
	require.Equal(t, "__withOwnerAgent", id.Field())
	enc, err := id.Receiver().Encode()
	require.NoError(t, err)
	return core.ID(enc)
}

// captureShellRecipe captures a nested shell's committed conversation after its
// client exits. The outer session's telemetry carries the nested control records.
// The caller's base is evaluated first, under the caller's deadline, so the
// capture budget covers only the shell and its recipe's arrival.
func (sink *agentTraceSink) captureShellRecipe(ctx context.Context, t *testctx.T, base *core.Container, selection string) (string, error) {
	t.Helper()
	if _, err := base.Sync(ctx); err != nil {
		return "", fmt.Errorf("evaluate capture shell base: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	name := "shell-recipe-" + rand.Text()
	start := time.Now()
	_, err := base.With(daggerShell(selection + " | spawn --handle " + name + " --name " + name)).Sync(ctx)
	if err != nil {
		return "", fmt.Errorf("run capture shell after %s: %w", time.Since(start).Round(time.Millisecond), err)
	}
	id, err := sink.committedRecipe(ctx, name)
	return string(id), err
}

// committedRecipe also serves containerized shell fixtures: they spawn a named
// inert agent instead of invoking a serialization API, then the enclosing client
// observes that agent's committed recipe in forwarded telemetry.
func (sink *agentTraceSink) committedRecipe(ctx context.Context, handle string) (core.ID, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	var source agentcontrol.Key
	var lastErr error
	for {
		var encoded string
		var invalid error
		sink.read(func(db *dagui.DB) {
			agents, _, err := db.AgentControl()
			if err != nil {
				invalid = err
				return
			}
			var selected *agentcontrol.Agent
			for _, agent := range agents {
				if agent.Handle != handle {
					continue
				}
				if selected != nil || (source.Handle != "" && source != agent.Key) {
					invalid = fmt.Errorf("capture handle %q appeared in multiple source namespaces", handle)
					return
				}
				source = agent.Key
				selected = &agent
			}
			if selected == nil {
				return
			}
			if _, err := selected.RestoreState(); err != nil {
				invalid = err
				return
			}
			id, err := db.CallIDForDigest(selected.Digest)
			if err != nil {
				lastErr = err
				return
			}
			encoded, lastErr = id.Encode()
		})
		if invalid != nil {
			return "", invalid
		}
		if encoded != "" {
			return core.ID(encoded), nil
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("capture committed recipe %q: %w", handle, errors.Join(ctx.Err(), lastErr))
		case <-ticker.C:
		}
	}
}

// read runs fn against the DB with ingest held off.
func (sink *agentTraceSink) read(fn func(db *dagui.DB)) {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	fn(sink.db)
}

// capture returns the OTLP export requests the session forwarded, in arrival
// order — the raw material a fake Cloud serves back.
func (sink *agentTraceSink) capture() ([]*coltracepb.ExportTraceServiceRequest, []*collogspb.ExportLogsServiceRequest) {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	return slices.Clone(sink.traces), slices.Clone(sink.logs)
}

// notifyLocked wakes every observer after either telemetry channel is
// ingested. Reading the predicate and this channel under mu prevents lost
// wakeups.
func (sink *agentTraceSink) notifyLocked() {
	close(sink.changed)
	sink.changed = make(chan struct{})
}

// restorableTraceCapture is a received prefix of the trace that was verified
// restorable, and that same prefix's export requests.
type restorableTraceCapture struct {
	nodes    map[string]*dagui.AgentNode
	traceIDs map[string]string
	traces   []*coltracepb.ExportTraceServiceRequest
	logs     []*collogspb.ExportLogsServiceRequest
}

// errAgentCaptureFailed is terminal: waiting longer cannot make an agent
// whose producer reported a capture error restorable.
var errAgentCaptureFailed = errors.New("agent capture failed")

// restorableCaptureLocked validates the current received prefix and captures
// that same prefix: the roster size, each agent's required state, and that
// each agent's CURRENT anchor rebuilds its full recipe closure. Checking and
// capturing separately would let a newer revision (a turn's final commit, a
// dismissal) move an anchor to frames still in flight between the two.
func (sink *agentTraceSink) restorableCaptureLocked(count int, states map[string]string) (restorableTraceCapture, error) {
	agents := sink.db.Agents()
	if len(agents) != count {
		return restorableTraceCapture{}, fmt.Errorf("want %d agents, received %d", count, len(agents))
	}
	nodes := make(map[string]*dagui.AgentNode, count)
	traceIDs := make(map[string]string, count)
	for _, agent := range agents {
		if agent.Control != nil && agent.Control.CaptureError != "" {
			return restorableTraceCapture{}, fmt.Errorf("%w: agent %q: %s", errAgentCaptureFailed, agent.Name, agent.Control.CaptureError)
		}
		if agent.Control == nil || agent.CallDigest == "" || agent.SnapshotDigest == "" {
			return restorableTraceCapture{}, fmt.Errorf("agent %q lacks a control record, call digest or snapshot digest", agent.Name)
		}
		if state, ok := states[agent.Name]; ok && agent.State != state {
			return restorableTraceCapture{}, fmt.Errorf("agent %q state %q, want %q", agent.Name, agent.State, state)
		}
		if _, err := sink.db.CallIDForDigest(agent.SnapshotDigest); err != nil {
			return restorableTraceCapture{}, fmt.Errorf("agent %q anchor %s: %w", agent.Name, agent.SnapshotDigest, err)
		}
		nodes[agent.Name] = agent
		traceIDs[agent.Name] = agent.Control.Trace
	}
	for name := range states {
		if _, ok := nodes[name]; !ok {
			return restorableTraceCapture{}, fmt.Errorf("required agent %q not in trace", name)
		}
	}
	return restorableTraceCapture{
		nodes:    nodes,
		traceIDs: traceIDs,
		traces:   slices.Clone(sink.traces),
		logs:     slices.Clone(sink.logs),
	}, nil
}

// restorableCapture blocks until the received prefix is restorable, then
// returns it. It waits on the sink's change notification, not a poll.
func (sink *agentTraceSink) restorableCapture(ctx context.Context, count int, states map[string]string) (restorableTraceCapture, error) {
	for {
		if err := ctx.Err(); err != nil {
			return restorableTraceCapture{}, err
		}
		sink.mu.Lock()
		captured, err := sink.restorableCaptureLocked(count, states)
		changed := sink.changed
		sink.mu.Unlock()
		if err == nil {
			return captured, nil
		}
		if errors.Is(err, errAgentCaptureFailed) {
			return restorableTraceCapture{}, err
		}
		select {
		case <-ctx.Done():
			return restorableTraceCapture{}, fmt.Errorf("waiting for restorable trace: %w: %w", ctx.Err(), err)
		case <-changed:
		}
	}
}

// awaitRestorableCapture is restorableCapture bounded to a minute, failing
// the test if the trace never becomes restorable. states names the lifecycle
// state an agent's latest record must show; agents it omits may be in any.
func (sink *agentTraceSink) awaitRestorableCapture(ctx context.Context, t testing.TB, count int, states map[string]string) restorableTraceCapture {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	captured, err := sink.restorableCapture(ctx, count, states)
	require.NoError(t, err)
	return captured
}

// awaitAgentRecord blocks, for up to a minute, until name's latest received
// control record shows state with activity at or after after: the record of a
// turn that committed its conversation since then, not an earlier one in the
// same state.
func (sink *agentTraceSink) awaitAgentRecord(ctx context.Context, t testing.TB, name, state string, after time.Time) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for {
		sink.mu.Lock()
		found := false
		for _, agent := range sink.db.Agents() {
			if agent.Name == name && agent.Control != nil && agent.State == state && !agent.Control.Activity.Before(after) {
				found = true
			}
		}
		changed := sink.changed
		sink.mu.Unlock()
		if found {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("agent %q has no %s record with activity since %s: %v", name, state, after, ctx.Err())
		case <-changed:
		}
	}
}

// rewriteLayerCounts sums the counts of the received "rewrite layers" spans:
// the layers an image export rewrote to its sourceDateEpoch, and those it
// reused from an earlier export.
func (sink *agentTraceSink) rewriteLayerCounts() (rewritten, reused int64) {
	traces, _ := sink.capture()
	// A live export sends a span when it starts and again when it ends, and
	// only an ended one has its counts.
	seen := map[string]bool{}
	for _, req := range traces {
		for _, resource := range req.ResourceSpans {
			for _, scope := range resource.ScopeSpans {
				for _, span := range scope.Spans {
					if span.Name != "rewrite layers" || span.EndTimeUnixNano < span.StartTimeUnixNano || seen[string(span.SpanId)] {
						continue
					}
					seen[string(span.SpanId)] = true
					for _, attr := range span.Attributes {
						switch attr.Key {
						case "rewriteLayers.rewritten":
							rewritten += attr.Value.GetIntValue()
						case "rewriteLayers.reused":
							reused += attr.Value.GetIntValue()
						}
					}
				}
			}
		}
	}
	return rewritten, reused
}
