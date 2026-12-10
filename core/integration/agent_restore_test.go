package core

// The end-to-end restore (hack/designs/resume-from-trace.md §10, "End to end,
// replay provider"): a real session's agents, captured as the OTLP it really
// published, served back through a fake Cloud speaking the §5.1 endpoints, and
// restored into a SECOND session.
//
// Everything under test here is only true once telemetry has crossed a wire
// twice. A chief's conversation has to survive being published as spans and
// call payloads, fetched back as framed binary OTLP, folded into a fresh DB,
// projected into a plan, rebuilt into an ID and re-hydrated — and what proves
// it is not an assertion about records but the replay provider itself: the
// restored chief's next turn only resolves if its history is the one the
// recording expects, so "a send continues the conversation rather than opening
// an empty one" is decided by the model, not by the test.
//
// The Cloud-fetch tests start their source session with sink.clientOpts, which
// an inherited (nested) session ignores, so they skip when nested. The rest use
// connectWithTrace, which starts its own CLI session either way.

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"dagger.io/dagger/core"

	"dagger.io/dagger"
	"dagger.io/dagger/engineconn"
	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/engine/agentcontrol"
	"github.com/dagger/dagger/engine/archive"
	enginetel "github.com/dagger/dagger/engine/telemetry"
	"github.com/dagger/dagger/engine/telemetryattrs"
	"github.com/dagger/dagger/internal/cloud"
	"github.com/dagger/dagger/internal/cloud/auth"
	"github.com/dagger/dagger/internal/cloud/otlpstream"
	telemetry "github.com/dagger/otel-go"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	"golang.org/x/oauth2"
	"google.golang.org/protobuf/proto"
)

type AgentRestoreSuite struct{}

func TestAgentRestore(t *testing.T) {
	testctx.New(t, Middleware()...).RunTests(AgentRestoreSuite{})
}

// fakeCloudTrace serves one captured trace over the §5.1 endpoints:
//
//	GET /v1/traces/{id}   GET /v1/logs/{id}   GET /v1/metrics/{id}
//
// each a binary OTLP stream in the otlpstream framing Cloud deploys
// (dagger.io#5226): data frames of binary-protobuf export requests, ended by
// a terminal frame.
type fakeCloudTrace struct {
	traceID string
	traces  []*coltracepb.ExportTraceServiceRequest
	logs    []*collogspb.ExportLogsServiceRequest
}

func (f *fakeCloudTrace) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	kind, traceID, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v1/"), "/")
	if !ok || traceID != f.traceID {
		http.Error(w, "no such trace", http.StatusNotFound)
		return
	}

	var payloads []proto.Message
	switch kind {
	case "traces":
		for _, req := range f.traces {
			payloads = append(payloads, req)
		}
	case "logs":
		for _, req := range f.logs {
			payloads = append(payloads, req)
		}
	case "metrics":
		// The capture carries no metrics: the sink the session forwards to
		// only stands up the span and log endpoints. An empty stream — just
		// the terminal frame — is a legitimate answer.
	default:
		http.Error(w, "no such stream", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", otlpstream.ContentType)
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	fw := otlpstream.NewFrameWriter(w)
	for _, payload := range payloads {
		data, err := proto.Marshal(payload)
		if err != nil {
			return
		}
		if err := fw.WriteData(data); err != nil {
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
	// The terminal frame is the end of trace; a connection that merely
	// closes reads as truncation, and the client fails the restore on it.
	_ = fw.WriteTerminal()
}

// serveCapture stands the fake Cloud up and returns an OTLP client pointed at
// it.
//
// The credential is built rather than read from the environment, and the URL
// is passed rather than exported as DAGGER_CLOUD_URL: both are process-wide
// mutations this suite runs too parallel to make. A Basic token renders its
// Authorization header without any network of its own.
func serveCapture(t *testctx.T, srv *fakeCloudTrace) *cloud.OTLPClient {
	t.Helper()
	cloudSrv := httptest.NewServer(srv)
	t.Cleanup(cloudSrv.Close)

	client, err := cloud.NewOTLPClient(t.Context(), &auth.Cloud{
		Token: &oauth2.Token{TokenType: "Basic", AccessToken: "restore-test-token"},
	})
	require.NoError(t, err)
	client, err = client.WithBaseURL(cloudSrv.URL)
	require.NoError(t, err)
	return client
}

// restoringDB is the DB a resuming client holds when the fetch runs: its OWN
// session's root span, and nothing else yet.
//
// That span is what makes the fetched trace foreign. RestorePlan leaves out
// every agent with a span in the LIVE trace — an agent this session already
// holds is precisely the one Agent.rehydrate refuses — and it reads "live"
// off the DB's own root, so a DB with no root of its own would treat the
// imported trace as its own and project an empty plan.
func restoringDB(t *testctx.T) *dagui.DB {
	t.Helper()
	db := dagui.NewDB()
	db.ImportSnapshots([]dagui.SpanSnapshot{{
		ID:        dagui.SpanID{SpanID: trace.SpanID{1}},
		TraceID:   dagui.TraceID{TraceID: trace.TraceID{1}},
		Name:      "dagger agent --trace",
		StartTime: time.Now(),
	}})
	return db
}

// fetchAndPlan runs the real §5.1 fetch through the real importer into db, and
// projects the restore plan from what landed.
func fetchAndPlan(ctx context.Context, t *testctx.T, client *cloud.OTLPClient, db *dagui.DB, traceID string) []dagui.AgentRestore {
	t.Helper()
	require.NoError(t, client.FetchTrace(ctx, traceID, enginetel.NewTraceImporter(enginetel.TraceImportSinks{
		Spans:   db,
		Logs:    db.LogExporter(),
		Metrics: db.MetricExporter(),
	})))
	return db.RestorePlan()
}

// importCapture replays a source session's captured exports into a fresh
// restoring DB through the real importer, without a fetch.
func importCapture(ctx context.Context, t *testctx.T, traces []*coltracepb.ExportTraceServiceRequest, logs []*collogspb.ExportLogsServiceRequest) *dagui.DB {
	t.Helper()
	db := restoringDB(t)
	importer := enginetel.NewTraceImporter(enginetel.TraceImportSinks{Spans: db, Logs: db.LogExporter(), Metrics: db.MetricExporter()})
	for _, batch := range traces {
		require.NoError(t, importer.ImportSpans(ctx, batch))
	}
	for _, batch := range logs {
		require.NoError(t, importer.ImportLogs(ctx, batch))
	}
	return db
}

// restoreAgent executes one plan entry the way the CLI does: rebuild the
// anchor's ID from the call payloads that arrived, then re-hydrate the
// instance from it.
func restoreAgent(ctx context.Context, t *testctx.T, c *dagger.Client, db *dagui.DB, entry dagui.AgentRestore) *agentHandle {
	t.Helper()
	require.True(t, entry.Restorable(), "agent %q is unrestorable: %v", entry.Name, entry.Err)

	callID, err := db.CallIDForDigest(entry.SnapshotDigest)
	require.NoError(t, err,
		"agent %q's committed conversation did not rebuild from the trace", entry.Name)
	snapshotID, err := callID.Encode()
	require.NoError(t, err)

	h, err := rehydrateAgentWithParent(ctx, t, c, snapshotID, entry.ID, entry.Name, entry.State, entry.Error, entry.ParentAgentID)
	require.NoError(t, err, "re-hydrating agent %q", entry.Name)
	return h
}

func planByName(t *testctx.T, plan []dagui.AgentRestore) map[string]dagui.AgentRestore {
	t.Helper()
	byName := map[string]dagui.AgentRestore{}
	for _, entry := range plan {
		byName[entry.Name] = entry
	}
	return byName
}

// TestRestoreFromTrace is the whole feature, end to end and keyless: a chief
// and two workers run in one session, one worker is dismissed, and the OTLP
// that session published is served back through a fake Cloud and restored into
// a second session.
//
// Four claims, each of which only a round trip can settle:
//
//   - the chief comes back with the conversation it had, marker and all;
//   - a send CONTINUES that conversation — decided by the replay provider,
//     which diverges on any history but the recorded one;
//   - a live worker's state and anchor survive;
//   - a dismissed worker restores as a dormant tombstone whose real snapshot
//     can be relaunched by a message.
func (AgentRestoreSuite) TestRestoreFromTrace(ctx context.Context, t *testctx.T) {
	if _, nested := os.LookupEnv("DAGGER_SESSION_PORT"); nested {
		t.Skip("needs its own CLI session to forward telemetry to the sink")
	}

	// The blocking edges here hang by design when one breaks (a turn that
	// never lands leaves awaitRestorable polling), so bound the whole thing into
	// a located failure.
	ctx, cancel := context.WithTimeout(ctx, 6*time.Minute)
	defer cancel()

	run := rand.Text()
	var (
		chiefPrompt1 = "chief opening " + run
		chiefReply1  = "chief remembers " + run
		chiefPrompt2 = "chief follow-up " + run
		chiefReply2  = "chief continued " + run
		scoutPrompt  = "scout task " + run
		scoutReply   = "scout reported " + run
		testsPrompt  = "tests task " + run
		testsReply   = "tests reported " + run
		testsPrompt2 = "tests follow-up " + run
		testsReply2  = "tests restarted " + run
	)

	sink := newAgentTraceSink(t)
	source := connect(ctx, t, sink.clientOpts()...)

	// The chief's recording has TWO turns, and the second one is the whole
	// point: it is only reachable from the first turn's history. A restore
	// that opened an empty conversation would hand the replayer [prompt2]
	// where it expects [prompt1] and fail the turn outright.
	chiefModel := cannedRecordingModel(ctx, t, source, core.NewQuery(source).LLM().
		WithPrompt(chiefPrompt1).
		WithResponse([]core.LLMContentBlockInput{
			{Kind: core.LLMContentBlockKindText, Text: chiefReply1},
		}).
		WithPrompt(chiefPrompt2).
		WithResponse([]core.LLMContentBlockInput{
			{Kind: core.LLMContentBlockKindText, Text: chiefReply2},
		}))
	scoutModel := cannedRecordingModel(ctx, t, source, core.NewQuery(source).LLM().
		WithPrompt(scoutPrompt).
		WithResponse([]core.LLMContentBlockInput{
			{Kind: core.LLMContentBlockKindText, Text: scoutReply},
		}))
	testsModel := cannedRecordingModel(ctx, t, source, core.NewQuery(source).LLM().
		WithPrompt(testsPrompt).
		WithResponse([]core.LLMContentBlockInput{
			{Kind: core.LLMContentBlockKindText, Text: testsReply},
		}).
		WithPrompt(testsPrompt2).
		WithResponse([]core.LLMContentBlockInput{
			{Kind: core.LLMContentBlockKindText, Text: testsReply2},
		}))

	chief := spawnAgent(ctx, t, source, spawnOpts{model: chiefModel, name: "chief"})
	scout := spawnAgent(ctx, t, source, spawnOpts{model: scoutModel, name: "scout"})
	// The dismissed worker gets a TOOL bound, which puts an ID literal in its
	// seed chain — llm.withTools(object: <Directory ID>) — and therefore in
	// its snapshot chain. §13.5 measured 71 of 177 call payloads on a CI trace
	// failing to rebuild, every one of them on an argument frame whose payload
	// was never published, and left "whether an agent's snapshot chain is
	// affected" as a question for this test. This is the shape that answers
	// it: a chief's own conversation has exactly this frame, since binding a
	// module object as its toolset is what makes it a chief.
	toolID, err := core.NewQuery(source).Directory().
		WithNewFile("notes.md", "restore me "+run).
		ID(ctx)
	require.NoError(t, err)
	tests := spawnAgent(ctx, t, source, spawnOpts{
		model: testsModel, name: "tests", toolIDs: []core.ID{toolID},
	})

	for _, turn := range []struct {
		h              *agentHandle
		prompt, expect string
	}{
		{chief, chiefPrompt1, chiefReply1},
		{scout, scoutPrompt, scoutReply},
		{tests, testsPrompt, testsReply},
	} {
		_, reply, err := turn.h.sendAndWait(ctx, t, turn.prompt)
		require.NoError(t, err)
		require.Equal(t, turn.expect, reply)
	}

	// Dismiss one worker, on purpose: the stop reason is what tells a
	// dismissal apart from the stop session teardown performs, and without it
	// the whole session would restore as tombstones or none of it would.
	require.Equal(t, "STOPPED", tests.mustVerb(ctx, t, "stop"))

	// The source session's trace, as its own client saw it. Before it is
	// worth capturing, the roster must show every agent in its final state
	// (the dismissal's STOPPED record, or the plan puts the worker back into
	// its pre-stop state) and every current anchor must rebuild its full
	// recipe closure (or the plan names conversations nothing can rebuild).
	// Both are checked against, and captured from, one received prefix: a
	// capture taken separately could include a newer anchor whose frames were
	// still in flight (#14335).
	captured := sink.awaitRestorableCapture(ctx, t, 3, map[string]string{
		"chief": "IDLE", "scout": "IDLE", "tests": "STOPPED",
	})
	require.Contains(t, captured.traceIDs, "chief")
	sourceTraceID := captured.traceIDs["chief"]
	traces, logs := captured.traces, captured.logs
	require.NotEmpty(t, traces)
	require.NotEmpty(t, logs)

	// A SECOND session, with a sink of its own: what it publishes is what a
	// chained resume would have to read back (§8).
	restoredSink := newAgentTraceSink(t)
	target := connect(ctx, t, restoredSink.clientOpts()...)

	client := serveCapture(t, &fakeCloudTrace{traceID: sourceTraceID, traces: traces, logs: logs})
	db := restoringDB(t)
	plan := fetchAndPlan(ctx, t, client, db, sourceTraceID)

	byName := planByName(t, plan)
	require.Len(t, plan, 3, "the plan must name every agent the source session published: %+v", plan)
	require.Equal(t, "IDLE", byName["chief"].State)
	require.Equal(t, "IDLE", byName["scout"].State)
	require.Equal(t, "STOPPED", byName["tests"].State,
		"an explicitly dismissed worker restores as a tombstone, not as the state before it")

	restoredChief := restoreAgent(ctx, t, target, db, byName["chief"])
	restoredScout := restoreAgent(ctx, t, target, db, byName["scout"])
	restoredTests := restoreAgent(ctx, t, target, db, byName["tests"])

	// (1) The chief came back with the conversation it had.
	transcript, lastReply := restoredChief.snapshot(ctx, t)
	require.Contains(t, transcript, chiefPrompt1)
	require.Contains(t, transcript, chiefReply1,
		"the restored chief lost the turn only the pre-restore session produced")
	require.Equal(t, chiefReply1, lastReply)

	// (2) And a send CONTINUES it. The replay provider decides this: it
	// diverges on any history but the recorded one, so a reply at all means
	// the restored conversation really is the old one.
	_, reply, err := restoredChief.sendAndWait(ctx, t, chiefPrompt2)
	require.NoError(t, err, "the restored conversation did not continue")
	require.Equal(t, chiefReply2, reply)

	// (3) The live worker's state and snapshot survive.
	require.Equal(t, "IDLE", restoredScout.state(ctx, t))
	transcript, _ = restoredScout.snapshot(ctx, t)
	require.Contains(t, transcript, scoutReply)

	// (4) The dismissed worker is restored dormant with its REAL conversation,
	// then a send relaunches the same restored instance from that snapshot. The
	// replay provider only knows the follow-up after the source turn, so the
	// reply proves the history survived both stop and restore.
	require.Equal(t, "STOPPED", restoredTests.state(ctx, t))
	transcript, _ = restoredTests.snapshot(ctx, t)
	require.Contains(t, transcript, testsReply,
		"the tombstone restored from its seed rather than its conversation")
	delivery, reply, err := restoredTests.sendAndWait(ctx, t, testsPrompt2)
	require.NoError(t, err)
	require.Equal(t, "STARTED", delivery)
	require.Equal(t, testsReply2, reply)
	require.Equal(t, "IDLE", restoredTests.state(ctx, t))

	// (5) Chained resume (§8): the resumed session's own trace has to carry
	// the restored chains, or resuming IT would fail. Every restored agent
	// publishes its identity and anchor into the new trace, and every anchor
	// has to rebuild from the payloads that rode with it — awaitRestorable
	// fails the test if one never does.
	chained := restoredSink.awaitRestorable(t, 3)
	require.Contains(t, chained, "chief")
}

// TestRestoreFromTraceRefusesAnUnrestorableAgent is the other half of §5.3.3,
// on real telemetry: an anchor whose conversation never reached the restoring
// client must fail loudly rather than produce a handle that looks fine.
//
// The gap has to be manufactured, and the only honest way to do it turned out
// to be blunt: withholding the call-payload LOG records is not enough, because
// a frame that got a span of its own carries its payload on the span
// (core/telemetry.go stamps dagger.io/dag.call), and in a session this small
// every frame of the chain gets one. The log channel is the fallback for the
// frames that structurally never get a span — so a capture that keeps its
// spans keeps its payloads. Stripping BOTH is what an incomplete trace
// actually looks like to a client, and it is what §9's first row describes.
func (AgentRestoreSuite) TestRestoreFromTraceRefusesAnUnrestorableAgent(ctx context.Context, t *testctx.T) {
	if _, nested := os.LookupEnv("DAGGER_SESSION_PORT"); nested {
		t.Skip("needs its own CLI session to forward telemetry to the sink")
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()

	run := rand.Text()
	prompt, answer := "lonely prompt "+run, "lonely reply "+run

	sink := newAgentTraceSink(t)
	source := connect(ctx, t, sink.clientOpts()...)

	model := cannedRecordingModel(ctx, t, source, core.NewQuery(source).LLM().
		WithPrompt(prompt).
		WithResponse([]core.LLMContentBlockInput{
			{Kind: core.LLMContentBlockKindText, Text: answer},
		}))
	h := spawnAgent(ctx, t, source, spawnOpts{model: model, name: "solo"})
	_, reply, err := h.sendAndWait(ctx, t, prompt)
	require.NoError(t, err)
	require.Equal(t, answer, reply)

	// Wait for the anchor to be rebuildable BEFORE stripping, so the refusal
	// below is caused by the strip and not by a payload that had simply not
	// arrived yet. Canonical controls can arrive before diagnostic loop
	// spans, so the trace ID comes from the control record.
	captured := sink.awaitRestorableCapture(ctx, t, 1, nil)
	require.Contains(t, captured.traceIDs, "solo")
	traceID := captured.traceIDs["solo"]
	traces, logs := captured.traces, captured.logs

	// Serve the spans and the agent's own state/anchor records, but no call
	// payloads on either channel: the anchor still names a conversation, and
	// nothing can rebuild it.
	client := serveCapture(t, &fakeCloudTrace{
		traceID: traceID,
		traces:  withoutSpanCallPayloads(traces),
		logs:    withoutCallPayloadRecords(logs),
	})
	db := restoringDB(t)
	plan := fetchAndPlan(ctx, t, client, db, traceID)
	require.Len(t, plan, 1)

	entry := plan[0]
	require.True(t, entry.Restorable(),
		"the PROJECTION is fine — the trace says what to restore; it is the rebuild that cannot")
	_, err = db.CallIDForDigest(entry.SnapshotDigest)
	require.ErrorContains(t, err, "never reached this client")
}

// TestRestoreDormantLifecycleGraph exercises creation-only control publication,
// pre-teardown state mapping, and preservation of failure information across two
// restores. None of the destination agents may run a model merely by restoring.
func (AgentRestoreSuite) TestRestoreDormantLifecycleGraph(ctx context.Context, t *testctx.T) {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Minute)
	defer cancel()
	source, sink := connectWithTrace(ctx, t)
	spawnAgent(ctx, t, source, spawnOpts{model: emptyReplayModel, name: "dormant"})
	paused := spawnAgent(ctx, t, source, spawnOpts{model: emptyReplayModel, name: "paused"})
	require.Equal(t, "PAUSED", paused.mustVerb(ctx, t, "pause"))
	failed := spawnAgent(ctx, t, source, spawnOpts{model: emptyReplayModel, name: "failed"})
	_, err := failed.sendNoWait(ctx, t, "fail once")
	require.NoError(t, err)
	failed.mustRun(ctx, t, "wait")
	require.Equal(t, "FAILED", failed.state(ctx, t))
	failure := failed.mustRun(ctx, t, "error").Get("error").String()
	require.Contains(t, failure, "no more messages")
	stopped := spawnAgent(ctx, t, source, spawnOpts{model: emptyReplayModel, name: "dismissed"})
	require.Equal(t, "STOPPED", stopped.mustVerb(ctx, t, "stop"))

	sink.awaitRestorable(t, 4)
	require.NoError(t, source.Close())
	wantStates := map[string]string{"dormant": "IDLE", "paused": "PAUSED", "failed": "FAILED", "dismissed": "STOPPED"}
	for range 2 {
		traces, logs := sink.capture()
		db := importCapture(ctx, t, traces, logs)
		plan := db.RestorePlan()
		require.Len(t, plan, len(wantStates))
		target, targetSink := connectWithTrace(ctx, t)
		sink = targetSink
		for _, entry := range plan {
			require.Equal(t, wantStates[entry.Name], entry.State, "%s", entry.Name)
			h := restoreAgent(ctx, t, target, db, entry)
			require.Equal(t, wantStates[entry.Name], h.state(ctx, t))
			if entry.Name == "failed" {
				require.Equal(t, failure, entry.Error)
				require.Equal(t, failure, h.mustRun(ctx, t, "error").Get("error").String())
			}
			// All providers are empty recordings: a spontaneous turn would fail
			// an idle/paused agent, or change the preserved failure text.
		}
		sink.awaitRestorable(t, 4)
		require.NoError(t, target.Close())
	}
}

// TestRestoreWorkspaceAfterSourceDisappears resolves only a traced anchor after
// the source connection is closed and its checkout has been removed. A distinct
// destination checkout intentionally disagrees with both frozen and pending data.
func (AgentRestoreSuite) TestRestoreWorkspaceAfterSourceDisappears(ctx context.Context, t *testctx.T) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	sourceDir, _ := workspaceExportCheckout(ctx, t)
	// Only remote-backed snapshots survive the source session. Keep the Git
	// base available independently of the checkout that is deleted below.
	publishCheckpointRemote(ctx, t, sourceDir)
	require.NoError(t, os.WriteFile(filepath.Join(sourceDir, "base.txt"), []byte("source"), 0o644))
	source, sink := connectWithTrace(ctx, t, engineconn.Config{Workdir: sourceDir})
	frozen := snapshotWorkspace(ctx, t, source, core.NewQuery(source).CurrentWorkspace())
	wsID, err := frozen.WithNewFile("pending.txt", "unexported").ID(ctx)
	require.NoError(t, err)
	spawnAgent(ctx, t, source, spawnOpts{model: emptyReplayModel, name: "frozen", wsID: wsID})
	sink.awaitRestorable(t, 1)
	require.NoError(t, source.Close())
	require.NoError(t, os.RemoveAll(sourceDir))

	destinationDir, _ := workspaceExportCheckout(ctx, t)
	require.NoError(t, os.WriteFile(filepath.Join(destinationDir, "base.txt"), []byte("destination"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(destinationDir, "pending.txt"), []byte("not the pending edit"), 0o644))
	target, _ := connectWithTrace(ctx, t, engineconn.Config{Workdir: destinationDir})
	traces, logs := sink.capture()
	db := importCapture(ctx, t, traces, logs)
	plan := db.RestorePlan()
	require.Len(t, plan, 1)
	h := restoreAgent(ctx, t, target, db, plan[0])
	out := h.mustRun(ctx, t, `snapshot { workspace { source: file(path: "base.txt") { contents } pending: file(path: "pending.txt") { contents } } }`)
	require.Equal(t, "source", out.Get("snapshot.workspace.source.contents").String())
	require.Equal(t, "unexported", out.Get("snapshot.workspace.pending.contents").String())
	require.Equal(t, "IDLE", h.state(ctx, t))
	local, err := os.ReadFile(filepath.Join(destinationDir, "base.txt"))
	require.NoError(t, err)
	require.Equal(t, "destination", string(local), "restore must not implicitly export")
}

// TestRestoreNotificationGraph uses the actual published watched-to-subscriber
// graph, including a non-parent filter replacement and a removal tombstone.
// Pending source mailbox events are deliberately excluded from the guarantee.
func (AgentRestoreSuite) TestRestoreNotificationGraph(ctx context.Context, t *testctx.T) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	source, sink := connectWithTrace(ctx, t)
	workerModel := cannedRecordingModel(ctx, t, source, core.NewQuery(source).LLM().
		WithPrompt("old task").WithResponse([]core.LLMContentBlockInput{{Kind: core.LLMContentBlockKindText, Text: "old completion"}}).
		WithPrompt("new task").WithResponse([]core.LLMContentBlockInput{{Kind: core.LLMContentBlockKindText, Text: "new completion"}}))
	chiefModel := cannedRecordingModel(ctx, t, source, core.NewQuery(source).LLM().
		WithPrompt(agentIdleEventText("worker", "new completion")).
		WithResponse([]core.LLMContentBlockInput{{Kind: core.LLMContentBlockKindText, Text: "new completion noted"}}))
	chief := spawnAgent(ctx, t, source, spawnOpts{model: chiefModel, name: "chief"})
	chiefID := chief.mustRun(ctx, t, "handle").Get("handle").String()
	worker := spawnAgent(ctx, t, source, spawnOpts{model: workerModel, name: "worker", parentHandle: chiefID, handle: rand.Text()})
	observer := spawnAgent(ctx, t, source, spawnOpts{model: emptyReplayModel, name: "observer"})
	removed := spawnAgent(ctx, t, source, spawnOpts{model: emptyReplayModel, name: "removed"})
	_, reply, err := worker.sendAndWait(ctx, t, "old task")
	require.NoError(t, err)
	require.Equal(t, "old completion", reply)
	for _, sub := range []struct {
		agent  *agentHandle
		states string
	}{
		{chief, "IDLE"}, {observer, "IDLE"}, {observer, "FAILED"}, {removed, "FAILED"}, {removed, ""},
	} {
		worker.mustRun(ctx, t, fmt.Sprintf(`notify(subscriber: %q, on: [%s])`, sub.agent.agentID, sub.states))
	}
	sink.awaitRestorable(t, 4)
	require.NoError(t, source.Close())
	traces, logs := sink.capture()
	db := importCapture(ctx, t, traces, logs)
	plan := planByName(t, db.RestorePlan())
	require.Len(t, plan, 4)
	require.Equal(t, plan["chief"].ID, plan["worker"].ParentAgentID)
	_, edges, err := db.AgentControl()
	require.NoError(t, err)
	require.Len(t, edges, 3)
	target, _ := connectWithTrace(ctx, t)
	restored := map[string]*agentHandle{}
	for _, name := range []string{"chief", "worker", "observer", "removed"} {
		entry := plan[name]
		restored[entry.ID] = restoreAgent(ctx, t, target, db, entry)
	}
	for _, edge := range edges {
		require.Equal(t, plan["worker"].Source.Namespace, edge.Namespace)
		require.Equal(t, plan["worker"].ID, edge.Watched)
		switch edge.Subscriber {
		case plan["chief"].ID:
			require.Equal(t, []string{"IDLE"}, edge.States)
		case plan["observer"].ID:
			require.Equal(t, []string{"FAILED"}, edge.States)
		case plan["removed"].ID:
			require.Empty(t, edge.States)
		default:
			t.Fatalf("unexpected subscriber %s", edge.Subscriber)
		}
		// The watched worker is restored and not yet activated, so the public
		// notify reinstalls the edge without announcing its restored state.
		restored[edge.Watched].mustRun(ctx, t, fmt.Sprintf(`notify(subscriber: %q, on: [%s])`, restored[edge.Subscriber].agentID, strings.Join(edge.States, ",")))
	}
	restoredChief := restored[plan["chief"].ID]
	restoredObserver := restored[plan["observer"].ID]
	restoredRemoved := restored[plan["removed"].ID]
	for _, h := range []*agentHandle{restoredChief, restoredObserver, restoredRemoved} {
		h.mustRun(ctx, t, "resume")
	}
	// A level check against the restored state would queue the old completion.
	// Explicitly start the subscriber loops to expose even queued stale events.
	// For a second, no restored subscriber may wake. The checks run here and
	// not in require.Never, whose goroutine the test doesn't wait for: a
	// query still running there when the test ends fails on its cancelled
	// context.
	deadline := time.Now().Add(time.Second)
	for {
		for _, h := range []*agentHandle{restoredChief, restoredObserver, restoredRemoved} {
			require.Equal(t, "IDLE", h.state(ctx, t), "restore synthesized a historical notification")
			require.Empty(t, h.mustRun(ctx, t, "snapshot { messages { role } }").Get("snapshot.messages").Array(), "restore synthesized a historical notification")
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	restoredWorker := restored[plan["worker"].ID]
	_, reply, err = restoredWorker.sendAndWait(ctx, t, "new task")
	require.NoError(t, err)
	require.Equal(t, "new completion", reply)
	require.Eventually(t, func() bool { _, reply := restoredChief.snapshot(ctx, t); return reply == "new completion noted" }, time.Minute, 100*time.Millisecond)
	require.Equal(t, "IDLE", restoredObserver.state(ctx, t), "FAILED-only subscriber must not hear IDLE")
	_, err = restoredWorker.sendNoWait(ctx, t, "exhaust recording")
	require.NoError(t, err)
	restoredWorker.mustRun(ctx, t, "wait")
	require.Equal(t, "FAILED", restoredWorker.state(ctx, t))
	// The matching FAILED notification wakes the observer's empty provider;
	// its failure proves delivery without requiring unstable rendered error text.
	require.Eventually(t, func() bool { return restoredObserver.state(ctx, t) == "FAILED" }, time.Minute, 100*time.Millisecond)
	out := restoredObserver.mustRun(ctx, t, `snapshot { messages { origin { kind agentName } } }`)
	require.Equal(t, "EVENT", out.Get("snapshot.messages.0.origin.kind").String())
	require.Equal(t, "worker", out.Get("snapshot.messages.0.origin.agentName").String())
	require.Equal(t, "IDLE", restoredRemoved.state(ctx, t))
	require.Empty(t, restoredRemoved.mustRun(ctx, t, "snapshot { messages { role } }").Get("snapshot.messages").Array())
}

// TestRestoredWorkerReadsHostSecret is the staff shape across a restore:
// agents bound to tool objects that hold HOST secrets or files, whose loops
// are driven by a module function (staff's sendTo: resume, send, response) or
// by the restoring client itself, as a restored chief's is.
//
// Before the restore a binding loads from the recipe the session already
// evaluated. After it, nothing in the new session has, and the lazily bound
// tool object is rebuilt from its recipe — in a host-less client of its own,
// whichever client drives the loop: nothing gains access by being resumed. So
// every secret in it is asked of the owner, which here cannot prompt and
// refuses, whether the owner minted it (the "owned" agent's tool), a module
// built it into its own tool object (the "minter" worker's), or the owner's
// workspace config set it for a module (the "configured" worker's keeper,
// whose recipe records the setting's secret as its constructor's argument);
// and a host file is never read from the restorer's disk (the "host-file"
// agent's). Resuming someone else's trace must never read your secrets or
// files unasked.
func (AgentRestoreSuite) TestRestoredWorkerReadsHostSecret(ctx context.Context, t *testctx.T) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Minute)
	defer cancel()

	run := rand.Text()
	token := "host-token-" + run
	tokenPath := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenPath, []byte(token), 0o600))

	// Every session runs in a workspace whose dagger.toml sets the keeper
	// module's token setting to env://KEEPER_TOKEN, read from the CLI's host.
	// Its value differs from the file's: equal secrets are one result, which
	// a recipe may spell either way.
	keeperToken := "keeper-token-" + run
	workdir := t.TempDir()
	initGitRepo(ctx, t, workdir)
	require.NoError(t, os.CopyFS(workdir, os.DirFS(filepath.Join("testdata", "workspaces", "workspace-agent-secrets"))))
	connectWorkspace := func() (*dagger.Client, *agentTraceSink) {
		return connectWithTrace(ctx, t, engineconn.Config{
			Workdir:              workdir,
			ExtraEnv:             []string{"KEEPER_TOKEN=" + keeperToken},
			LoadWorkspaceModules: true,
		})
	}

	const (
		firstPrompt  = "use the token"
		firstReply   = "first use done"
		secondPrompt = "use the token again"
		secondReply  = "second use done"
	)
	// The exec checks the secret without printing it or naming the success
	// marker literally, so an error message quoting the command cannot pass
	// for a successful read.
	checkScript := fmt.Sprintf(`[ "${#TOKEN}" -eq %d ] && echo "secret-read-$((6*7))"`, len(token))
	checkSecret := func(c *dagger.Client) core.ID {
		id, err := core.NewQuery(c).Container().From(alpineImage).
			WithEnvVariable("CACHEBUSTER", run).
			WithSecretVariable("TOKEN", core.NewQuery(c).Secret("file://"+tokenPath)).
			WithExec([]string{"sh", "-c", checkScript}).
			ID(ctx)
		require.NoError(t, err)
		return id
	}
	const (
		readMarker    = "secret-read-42"
		settingMarker = "token matches"
		fileMarker    = "file-read-42"
		refused       = "for a restored agent requires approval"
		hostDenied    = "SDK client access to host session attachables is denied"
	)

	toolTurn := func(tool, args string) func(llm *core.LLM, prompt, callID, reply string) *core.LLM {
		return func(llm *core.LLM, prompt, callID, reply string) *core.LLM {
			call := core.LLMContentBlockInput{Kind: core.LLMContentBlockKindToolCall, CallID: callID, ToolName: tool}
			if args != "" {
				call.Arguments = core.JSON(args)
			}
			return llm.WithPrompt(prompt).
				WithResponse([]core.LLMContentBlockInput{call}).
				// Placeholder: the replayer really dispatches the call, and
				// tool results are excluded from its history matching.
				WithToolResult(callID, "", false).
				WithResponse([]core.LLMContentBlockInput{
					{Kind: core.LLMContentBlockKindText, Text: reply},
				})
		}
	}

	serveHirer := func(c *dagger.Client) {
		modDir := t.TempDir()
		copyTestdataFixture(ctx, t, modDir, "modules", "dang", "agent-hirer")
		require.NoError(t, core.NewQuery(c).ModuleSource(modDir).AsModule().Serve(ctx))
	}
	// askViaModule drives the agent the way staff's sendTo does: from a
	// module function's own client, which has no host of its own.
	askViaModule := func(c *dagger.Client, agentID, message string) (string, error) {
		var res struct {
			Hirer struct {
				AskAgent string
			}
		}
		err := c.Do(ctx, &dagger.Request{
			Query: `query($agent: ID!, $message: String!) {
				hirer { askAgent(agent: $agent, message: $message) }
			}`,
			Variables: map[string]any{"agent": agentID, "message": message},
		}, &dagger.Response{Data: &res})
		return res.Hirer.AskAgent, err
	}

	source, sink := connectWorkspace()
	serveHirer(source)
	recording := func(tool, args string) string {
		turn := toolTurn(tool, args)
		return cannedRecordingModel(ctx, t, source,
			turn(turn(core.NewQuery(source).LLM(), firstPrompt, "call_1", firstReply),
				secondPrompt, "call_2", secondReply))
	}
	readToken := recording("stdout", "")

	// The client evaluates the tool object (and thus mints the secret) before
	// handing it to the worker, the way a chief's own toolset already holds
	// its objects when staff passes them on.
	owned := spawnAgent(ctx, t, source, spawnOpts{model: readToken, name: "owned", toolIDs: []core.ID{checkSecret(source)}})
	reply, err := askViaModule(source, owned.agentID, firstPrompt)
	require.NoError(t, err)
	require.Equal(t, firstReply, reply)
	transcript, _ := owned.snapshot(ctx, t)
	require.Equal(t, 1, strings.Count(transcript, readMarker),
		"the worker could not read the host secret before the restore:\n%s", transcript)

	// The module mints its own secret, from the same path, into a tool object
	// it builds: its function client has no host, so the secret reads as
	// nothing for the worker bound to it.
	var built struct {
		Hirer struct {
			SecretTool struct {
				ID core.ID
			}
		}
	}
	require.NoError(t, source.Do(ctx, &dagger.Request{
		Query: `query($image: String!, $uri: String!, $bust: String!, $script: String!) {
			hirer { secretTool(image: $image, uri: $uri, bust: $bust, script: $script) { id } }
		}`,
		Variables: map[string]any{"image": alpineImage, "uri": "file://" + tokenPath, "bust": run, "script": checkScript},
	}, &dagger.Response{Data: &built}))
	minter := spawnAgent(ctx, t, source, spawnOpts{model: readToken, name: "minter", toolIDs: []core.ID{built.Hirer.SecretTool.ID}})
	_, reply, err = minter.sendAndWait(ctx, t, firstPrompt)
	require.NoError(t, err)
	require.Equal(t, firstReply, reply)
	transcript, _ = minter.snapshot(ctx, t)
	require.Zero(t, strings.Count(transcript, readMarker),
		"the module's own secret read the owner's host before the restore:\n%s", transcript)

	// The workspace's keeper module, constructed with its configured token.
	var keeper struct {
		Keeper struct {
			ID core.ID
		}
	}
	require.NoError(t, source.Do(ctx, &dagger.Request{Query: `{ keeper { id } }`}, &dagger.Response{Data: &keeper}))
	wantToken, err := json.Marshal(map[string]string{"want": keeperToken})
	require.NoError(t, err)
	configured := spawnAgent(ctx, t, source, spawnOpts{model: recording("tokenMatches", string(wantToken)), name: "configured", toolIDs: []core.ID{keeper.Keeper.ID}})
	_, reply, err = configured.sendAndWait(ctx, t, firstPrompt)
	require.NoError(t, err)
	require.Equal(t, firstReply, reply)
	transcript, _ = configured.snapshot(ctx, t)
	require.Equal(t, 1, strings.Count(transcript, settingMarker),
		"the worker could not read the configured setting before the restore:\n%s", transcript)

	// A tool object that is a file on the client's host, not a secret: the
	// File itself, whose recipe is host.file. A restored binding loads
	// host-less, so the recipe cannot read the restorer's disk: on another
	// engine, host.file is denied. On this one, though, the content read in
	// the recorded session is still in the engine's cache under the recipe's
	// key, and a cache hit reads no host at all, so the test only checks that
	// the restorer's disk, changed since, is not read.
	filePath := filepath.Join(t.TempDir(), "marker")
	require.NoError(t, os.WriteFile(filePath, []byte(fileMarker), 0o600))
	fileToolID, err := core.NewQuery(source).Host().File(filePath).ID(ctx)
	require.NoError(t, err)
	hostFile := spawnAgent(ctx, t, source, spawnOpts{model: recording("contents", ""), name: "host-file", toolIDs: []core.ID{fileToolID}})
	_, reply, err = hostFile.sendAndWait(ctx, t, firstPrompt)
	require.NoError(t, err)
	require.Equal(t, firstReply, reply)
	transcript, _ = hostFile.snapshot(ctx, t)
	require.Equal(t, 1, strings.Count(transcript, fileMarker),
		"the worker could not read the host file before the restore:\n%s", transcript)

	sink.awaitRestorable(t, 4)
	require.NoError(t, source.Close())
	traces, logs := sink.capture()
	// What the restorer's disk holds now, which a restored binding must not
	// read.
	const fileChanged = "file-changed-on-disk"
	require.NoError(t, os.WriteFile(filePath, []byte(fileChanged), 0o600))

	// Each driver restores the same capture into a session of its own, so
	// neither can warm the other's cache. Sequential, not subtests: the
	// helpers above close over this test's context.
	for _, driver := range []string{"client", "module"} {
		db := importCapture(ctx, t, traces, logs)
		plan := planByName(t, db.RestorePlan())
		require.Len(t, plan, 4)
		target, _ := connectWorkspace()
		restoredOwned := restoreAgent(ctx, t, target, db, plan["owned"])
		restoredMinter := restoreAgent(ctx, t, target, db, plan["minter"])
		restoredConfigured := restoreAgent(ctx, t, target, db, plan["configured"])
		restoredHostFile := restoreAgent(ctx, t, target, db, plan["host-file"])

		ask := func(h *agentHandle) string {
			t.Helper()
			var reply string
			var err error
			switch driver {
			case "client":
				// The restoring client drives the loop itself, as for a
				// restored chief: its host lends the bindings nothing.
				_, reply, err = h.sendAndWait(ctx, t, secondPrompt)
			default:
				reply, err = askViaModule(target, h.agentID, secondPrompt)
			}
			require.NoError(t, err, "driven by the %s", driver)
			require.Equal(t, secondReply, reply, "driven by the %s", driver)
			transcript, _ := h.snapshot(ctx, t)
			return transcript
		}
		if driver == "module" {
			serveHirer(target)
		}

		// Restored bindings load host-less. Whoever minted a secret in one,
		// the owner, a module, or the owner's workspace config, the owner is
		// asked before its host is read, and cannot prompt: the tool call
		// fails rather than read the host. Each worker's marker counts only
		// its read before the restore.
		for _, tc := range []struct {
			worker *agentHandle
			marker string
			before int
		}{
			{restoredOwned, readMarker, 1},
			{restoredMinter, readMarker, 0},
			{restoredConfigured, settingMarker, 1},
		} {
			transcript := ask(tc.worker)
			require.Contains(t, transcript, refused,
				"driven by the %s, the restored binding was not host-less:\n%s", driver, transcript)
			require.Equal(t, tc.before, strings.Count(transcript, tc.marker),
				"driven by the %s, a restored worker read the host unasked:\n%s", driver, transcript)
		}
		// The host file is denied, or found in this engine's cache as the
		// recorded session read it; never read from the restorer's disk.
		transcript := ask(restoredHostFile)
		require.NotContains(t, transcript, fileChanged,
			"driven by the %s, a restored worker read the restorer's disk:\n%s", driver, transcript)
		require.True(t, strings.Contains(transcript, hostDenied) || strings.Count(transcript, fileMarker) == 2,
			"driven by the %s:\n%s", driver, transcript)
		require.NoError(t, target.Close())
	}
}

// startArchiveEngine starts ctr as a dev engine service tunneled to the host and
// returns the service, its tunnel and the tunnel's tcp endpoint. Both are
// killed on cleanup; the archive tests restart the engine over its state volume.
func startArchiveEngine(ctx context.Context, t *testctx.T, host *dagger.Client, ctr *core.Container) (*core.Service, *core.Service, string) {
	t.Helper()
	service, err := devEngineContainerAsService(ctr).Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = service.Stop(context.WithoutCancel(ctx), core.ServiceStopOpts{Kill: true}) })
	tunnel, err := core.NewQuery(host).Host().Tunnel(service).Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = tunnel.Stop(context.WithoutCancel(ctx)) })
	endpoint, err := tunnel.Endpoint(ctx, core.ServiceEndpointOpts{Scheme: "tcp"})
	require.NoError(t, err)
	return service, tunnel, endpoint
}

// listedArchive returns the engine's listed manifest for traceID, or nil.
func listedArchive(ctx context.Context, t *testctx.T, client *archive.Client, traceID string) *archive.Manifest {
	t.Helper()
	manifests, err := client.ListAll(ctx, archive.ListOptions{})
	require.NoError(t, err)
	var manifest *archive.Manifest
	for _, candidate := range manifests {
		if candidate.TraceID == traceID {
			manifest = &candidate
		}
	}
	return manifest
}

// TestArchiveSurvivesEngineRestart seals a real source session, stops the actual
// engine process, and starts a different process over the same state volume.
// No historical stream is downloaded before restoring and executing a new turn.
func (AgentRestoreSuite) TestArchiveSurvivesEngineRestart(ctx context.Context, t *testctx.T) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Minute)
	defer cancel()
	host := connect(ctx, t)
	engine := devEngineContainer(host)
	first, tunnel, endpoint := startArchiveEngine(ctx, t, host, engine)
	provider := sdktrace.NewTracerProvider()
	defer provider.Shutdown(context.WithoutCancel(ctx))
	sourceCtx, sourceSpan := provider.Tracer("archive-acceptance").Start(ctx, "archive source", trace.WithNewRoot())
	defer sourceSpan.End()
	source, sourceSink := connectWithTrace(sourceCtx, t, engineconn.Config{RunnerHost: endpoint})
	model := cannedRecordingModel(sourceCtx, t, source, core.NewQuery(source).LLM().
		WithPrompt("before restart").WithResponse([]core.LLMContentBlockInput{{Kind: core.LLMContentBlockKindText, Text: "remembered before restart"}}).
		WithPrompt("after restart").WithResponse([]core.LLMContentBlockInput{{Kind: core.LLMContentBlockKindText, Text: "continued after restart"}}))
	original := spawnAgent(sourceCtx, t, source, spawnOpts{model: model, name: "archive-worker"})
	_, reply, err := original.sendAndWait(sourceCtx, t, "before restart")
	require.NoError(t, err)
	require.Equal(t, "remembered before restart", reply)
	node := sourceSink.awaitRestorable(t, 1)["archive-worker"]
	require.NotNil(t, node.Control)
	traceID := node.Control.Trace
	require.NoError(t, source.Close(), "graceful close must finish durable finalization")
	sourceSpan.End()
	_, err = tunnel.Stop(ctx)
	require.NoError(t, err)
	_, err = first.Stop(ctx)
	require.NoError(t, err)
	// A different service identity makes this a process restart, not a second
	// connection to a still-running engine. The mounted state cache is unchanged.
	_, _, endpoint = startArchiveEngine(ctx, t, host, engine.WithEnvVariable("ARCHIVE_RESTART", rand.Text()))
	targetCtx, targetSpan := provider.Tracer("archive-acceptance").Start(ctx, "archive destination", trace.WithNewRoot())
	defer targetSpan.End()
	target, targetSink := connectWithTrace(targetCtx, t, engineconn.Config{RunnerHost: endpoint})
	client := archive.NewClient(targetSink.conn)
	// First authenticated request: no executable GraphQL query has primed the
	// destination client. Archive access must establish authorization itself.
	manifest := listedArchive(targetCtx, t, client, traceID)
	require.NotNil(t, manifest, "archive disappeared across engine restart")
	require.Equal(t, archive.StateClosed, manifest.State, "archive failure: %s", manifest.Failure)
	db := restoringDB(t)
	importer := enginetel.NewTraceImporter(enginetel.TraceImportSinks{Spans: db, Logs: db.LogExporter(), Metrics: db.MetricExporter()})
	result, err := client.Bootstrap(targetCtx, traceID, func(_ archive.BootstrapHeader, batch archive.BootstrapBatch) error {
		return importer.ImportLogs(targetCtx, batch.Logs)
	})
	require.NoError(t, err)
	require.Equal(t, traceID, result.Header.TraceID)
	plan := db.RestorePlan()
	require.Len(t, plan, 1)
	require.Equal(t, "archive-worker", plan[0].Name)
	require.Equal(t, "IDLE", plan[0].State)
	restored := restoreAgent(targetCtx, t, target, db, plan[0])
	transcript, _ := restored.snapshot(targetCtx, t)
	require.Contains(t, transcript, "remembered before restart")
	_, reply, err = restored.sendAndWait(targetCtx, t, "after restart")
	require.NoError(t, err)
	require.Equal(t, "continued after restart", reply)
	require.NoError(t, target.Close())
}

// restoreSoleAgentFromArchive restores a sealed session's one agent into a
// new session, from the engine's archive alone, as `dagger agent -r` does.
// It waits for the archive to seal first: sealing follows the source
// session's release of everything it held in the cache, so from then on only
// what the engine kept on its own can make the restore a cache hit.
func restoreSoleAgentFromArchive(ctx context.Context, t *testctx.T, cfg engineconn.Config, traceID, name, phase string) (*dagger.Client, *agentHandle) {
	t.Helper()
	target, _, restored := restoreAgentsFromArchive(ctx, t, cfg, traceID, phase)
	require.Len(t, restored, 1, phase)
	require.Contains(t, restored, name, phase)
	return target, restored[name]
}

// restoreAgentsFromArchive is restoreSoleAgentFromArchive for a session of
// any number of agents: each is restored under its own handle, a parent
// before what it spawned, and returned by name with the new session's client
// and the sink its telemetry goes to.
func restoreAgentsFromArchive(ctx context.Context, t *testctx.T, cfg engineconn.Config, traceID, phase string) (*dagger.Client, *agentTraceSink, map[string]*agentHandle) {
	t.Helper()
	target, targetSink := connectWithTrace(ctx, t, cfg)
	client := archive.NewClient(targetSink.conn)
	var manifest *archive.Manifest
	require.Eventually(t, func() bool {
		manifest = listedArchive(ctx, t, client, traceID)
		return manifest != nil && manifest.State != archive.StateActive && manifest.State != archive.StateFinalizing
	}, time.Minute, 100*time.Millisecond, "%s: the source session's archive never reached a final state", phase)
	require.Equal(t, archive.StateClosed, manifest.State, "%s: archive failure: %s", phase, manifest.Failure)
	db := restoringDB(t)
	importer := enginetel.NewTraceImporter(enginetel.TraceImportSinks{Spans: db, Logs: db.LogExporter(), Metrics: db.MetricExporter()})
	_, err := client.Bootstrap(ctx, traceID, func(_ archive.BootstrapHeader, batch archive.BootstrapBatch) error {
		return importer.ImportLogs(ctx, batch.Logs)
	})
	require.NoError(t, err, phase)
	plan := db.RestorePlan()
	slices.SortStableFunc(plan, func(a, b dagui.AgentRestore) int {
		return strings.Compare(a.ParentAgentID, b.ParentAgentID)
	})
	restored := make(map[string]*agentHandle, len(plan))
	for _, entry := range plan {
		restored[entry.Name] = restoreAgent(ctx, t, target, db, entry)
	}
	return target, targetSink, restored
}

// countSpans counts the spans of an exported trace whose name match accepts.
func countSpans(traces []*coltracepb.ExportTraceServiceRequest, match func(name string) bool) int {
	var n int
	for _, req := range traces {
		for _, rs := range req.GetResourceSpans() {
			for _, ss := range rs.GetScopeSpans() {
				for _, span := range ss.GetSpans() {
					if match(span.GetName()) {
						n++
					}
				}
			}
		}
	}
	return n
}

// TestArchiveResumeSecretBuiltSkills resumes an agent whose skills directory
// an exec built with a secret, writing a fresh nonce on every run. What is
// built with a secret is served only to a session that holds an equal one,
// and a resuming session holds none until its own load of the recipe reads
// the secret the recipe names:
//
//   - with the secret as it was, the restored agent has the skills the source
//     session built;
//   - with another value, what was built with the first is not served: the
//     exec runs again with the new one, and the agent works.
func (AgentRestoreSuite) TestArchiveResumeSecretBuiltSkills(ctx context.Context, t *testctx.T) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Minute)
	defer cancel()
	provider := sdktrace.NewTracerProvider()
	defer provider.Shutdown(context.WithoutCancel(ctx))

	const (
		prompt = "hello"
		reply  = "hello back"
		next   = "go on"
		went   = "went on after the restore"
	)
	run := rand.Text()
	token := "skills-token-" + run
	session := func(phase, token string) (context.Context, engineconn.Config) {
		phaseCtx, span := provider.Tracer("retain-acceptance").Start(ctx, phase, trace.WithNewRoot())
		t.Cleanup(func() { span.End() })
		return phaseCtx, engineconn.Config{ExtraEnv: []string{"SKILLS_TOKEN=" + token}}
	}
	nonceOf := func(ctx context.Context, h *agentHandle) string {
		t.Helper()
		out := h.mustRun(ctx, t, `snapshot { skills { name description } }`)
		for _, skill := range out.Get("snapshot.skills").Array() {
			if skill.Get("name").String() == "nonce" {
				return skill.Get("description").String()
			}
		}
		return ""
	}

	sourceCtx, sourceCfg := session("secret skills source", token)
	source, sourceSink := connectWithTrace(sourceCtx, t, sourceCfg)
	// The exec proves it read the secret without printing it, and names its
	// skill after nothing but a nonce.
	script := fmt.Sprintf(`[ "${#TOKEN}" -eq %d ] && mkdir -p /skills/nonce && printf -- '---\nname: nonce\ndescription: %%s\n---\nA nonce.\n' "$(head -c 16 /dev/urandom | od -An -tx1 | tr -d ' \n')" > /skills/nonce/SKILL.md`, len(token))
	skillsID, err := core.NewQuery(source).Container().From(alpineImage).
		WithEnvVariable("CACHEBUSTER", run).
		WithSecretVariable("TOKEN", core.NewQuery(source).Secret("env://SKILLS_TOKEN")).
		WithExec([]string{"sh", "-c", script}).
		Directory("/skills").ID(sourceCtx)
	require.NoError(t, err)
	model := cannedRecordingModel(sourceCtx, t, source, core.NewQuery(source).LLM().
		WithPrompt(prompt).WithResponse([]core.LLMContentBlockInput{{Kind: core.LLMContentBlockKindText, Text: reply}}).
		WithPrompt(next).WithResponse([]core.LLMContentBlockInput{{Kind: core.LLMContentBlockKindText, Text: went}}))
	var spawned struct {
		LLM struct {
			WithSkills struct {
				Spawn string
			}
		}
	}
	require.NoError(t, source.Do(sourceCtx, &dagger.Request{
		Query: `query($model: String!, $skills: ID!) {
			llm(model: $model) { withSkills(directory: $skills) { spawn(name: "skilled") } }
		}`,
		Variables: map[string]any{"model": model, "skills": skillsID},
	}, &dagger.Response{Data: &spawned}))
	original := ownedAgent(sourceCtx, t, source, spawned.LLM.WithSkills.Spawn)
	_, got, err := original.sendAndWait(sourceCtx, t, prompt)
	require.NoError(t, err)
	require.Equal(t, reply, got)
	nonce := nonceOf(sourceCtx, original)
	require.Len(t, nonce, 32, "the skills directory was not built with the secret")

	node := sourceSink.awaitRestorable(t, 1)["skilled"]
	require.NotNil(t, node)
	require.NotNil(t, node.Control)
	traceID := node.Control.Trace
	require.NoError(t, source.Close(), "graceful close must finish durable finalization")

	resume := func(phase, token string) string {
		t.Helper()
		phaseCtx, cfg := session(phase, token)
		target, restored := restoreSoleAgentFromArchive(phaseCtx, t, cfg, traceID, "skilled", phase)
		transcript, _ := restored.snapshot(phaseCtx, t)
		require.Contains(t, transcript, reply, phase)
		got := nonceOf(phaseCtx, restored)
		_, answer, err := restored.sendAndWait(phaseCtx, t, next)
		require.NoError(t, err, phase)
		require.Equal(t, went, answer, phase)
		require.NoError(t, target.Close())
		return got
	}
	require.Equal(t, nonce, resume("resume with the secret as it was", token),
		"the skills the source session built were not found once the resuming session read the same secret")
	// Same length, so the exec's check passes: only the value differs.
	other := resume("resume with another secret", "skills-TOKEN-"+run)
	require.Len(t, other, 32, "the skills directory was not rebuilt with the new secret")
	require.NotEqual(t, nonce, other, "skills built with one secret were served to a session holding another")
}

// TestArchiveResumeKeepsUnreproducibleWork resumes an agent whose work its
// recipe cannot reproduce: a tool that built a binary, which is recorded as
// the tool's own changeset rather than as a patch, and whose build writes a
// fresh nonce every time it runs. Replaying the conversation's recipe runs the
// build again and gets another nonce, so the nonce says which happened.
//
// The engine keeps an agent's latest committed conversation in its cache past
// the session (and saves it when it stops), so resuming finds it there:
//
//   - on the engine that ran the session, the restored workspace holds the
//     build's original output;
//   - the same after that engine stops gracefully and another process starts
//     over its state;
//   - and once the cache has been pruned, resuming still works, by replaying
//     the recipe as it always did: the build runs again.
func (AgentRestoreSuite) TestArchiveResumeKeepsUnreproducibleWork(ctx context.Context, t *testctx.T) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	host := connect(ctx, t)
	engine := devEngineContainer(host)
	first, tunnel, endpoint := startArchiveEngine(ctx, t, host, engine)
	provider := sdktrace.NewTracerProvider()
	defer provider.Shutdown(context.WithoutCancel(ctx))

	const (
		buildPrompt = "build it"
		buildReply  = "built"
		nextPrompt  = "go on"
		nextReply   = "went on after the restore"
	)
	sourceCtx, sourceSpan := provider.Tracer("retain-acceptance").Start(ctx, "retain source", trace.WithNewRoot())
	defer sourceSpan.End()
	source, sourceSink := connectWithTrace(sourceCtx, t, engineconn.Config{RunnerHost: endpoint})
	// The build is not cached as a function and its exec is keyed afresh on
	// every run, so nothing but the conversation's own state can hold its
	// output: a replay runs it again.
	ws := core.NewQuery(source).Directory().
		WithNewFile("main.c", "int main() { return 0; }\n").
		WithNewFile("dagger.toml", "[modules.builder]\nsource = \"modules/builder\"\n").
		WithNewFile("modules/builder/dagger.json", `{"name":"builder","engineVersion":"v1.0.0-0","sdk":"dang"}`).
		WithNewFile("modules/builder/main.dang", `
type Builder {
  agent(base: LLM!): LLM! @agent {
    base.withTools(currentNode)
  }

  @cache(policy: FunctionCachePolicy.Never)
  build(ws: Workspace!): Changeset! {
    let before = container.from("alpine:3.22")
      .withWorkdir("/workspace")
      .withDirectory(".", ws.directory("/"))
      .withEnvVariable("CACHEBUST", UUID.v7)
    let after = before.withExec(["sh", "-ec", "printf 'ELF\\000\\001' > main.bin; head -c 16 /dev/urandom | od -An -tx1 | tr -d ' \\n' > nonce.txt"])
    after.directory(".").changes(before.directory("."))
  }
}
`).
		AsWorkspace()
	model := cannedRecordingModel(sourceCtx, t, source, core.NewQuery(source).LLM().
		WithPrompt(buildPrompt).
		WithResponse([]core.LLMContentBlockInput{{
			Kind: core.LLMContentBlockKindToolCall, CallID: "call_1", ToolName: "build",
		}}).
		WithToolResult("call_1", "", false).
		WithResponse([]core.LLMContentBlockInput{{Kind: core.LLMContentBlockKindText, Text: buildReply}}).
		WithPrompt(nextPrompt).
		WithResponse([]core.LLMContentBlockInput{{
			Kind: core.LLMContentBlockKindToolCall, CallID: "call_2", ToolName: "build",
		}}).
		WithToolResult("call_2", "", false).
		WithResponse([]core.LLMContentBlockInput{{Kind: core.LLMContentBlockKindText, Text: nextReply}}))
	expertise, err := ws.Artifacts().FilterTypes([]string{"Expertise"}).AsExpertise(sourceCtx)
	require.NoError(t, err)
	require.NotEmpty(t, expertise, "the builder module's agent entry was not discovered")
	refs := make([]*core.Expertise, len(expertise))
	for i := range expertise {
		refs[i] = &expertise[i]
	}
	spawned, err := core.NewQuery(source).LLM(core.LLMOpts{Model: model}).WithWorkspace(ws).
		Spawn(sourceCtx, core.LLMSpawnOpts{Name: "builder", Expertise: refs})
	require.NoError(t, err)
	spawnedID, err := spawned.ID(sourceCtx)
	require.NoError(t, err)
	original := ownedAgent(sourceCtx, t, source, string(spawnedID))

	workspaceFile := func(ctx context.Context, h *agentHandle, path string) string {
		t.Helper()
		out := h.mustRun(ctx, t, fmt.Sprintf(`snapshot { workspace { file(path: %q) { contents } } }`, path))
		return out.Get("snapshot.workspace.file.contents").String()
	}
	_, reply, err := original.sendAndWait(sourceCtx, t, buildPrompt)
	require.NoError(t, err)
	require.Equal(t, buildReply, reply)
	nonce := workspaceFile(sourceCtx, original, "nonce.txt")
	require.Len(t, nonce, 32, "the build did not leave its nonce in the agent's workspace")
	require.Equal(t, "ELF\x00\x01", workspaceFile(sourceCtx, original, "main.bin"))

	node := sourceSink.awaitRestorable(t, 1)["builder"]
	require.NotNil(t, node)
	require.NotNil(t, node.Control)
	traceID := node.Control.Trace
	require.NoError(t, source.Close(), "graceful close must finish durable finalization")
	sourceSpan.End()

	// resume restores the source session's agent into a session of its own
	// on the engine at endpoint, from the engine's archive alone, as `dagger
	// agent -r` does, and returns it with the nonce its workspace holds.
	resume := func(endpoint, phase string) (*dagger.Client, *agentHandle, string) {
		t.Helper()
		targetCtx, targetSpan := provider.Tracer("retain-acceptance").Start(ctx, phase, trace.WithNewRoot())
		t.Cleanup(func() { targetSpan.End() })
		target, restored := restoreSoleAgentFromArchive(targetCtx, t, engineconn.Config{RunnerHost: endpoint}, traceID, "builder", phase)
		transcript, _ := restored.snapshot(targetCtx, t)
		require.Contains(t, transcript, buildReply, phase)
		require.Equal(t, "ELF\x00\x01", workspaceFile(targetCtx, restored, "main.bin"), phase)
		got := workspaceFile(targetCtx, restored, "nonce.txt")
		// Whichever way it came back, the conversation goes on, and so do
		// its tools: the next turn builds again, on the restored binding.
		_, reply, err := restored.sendAndWait(targetCtx, t, nextPrompt)
		require.NoError(t, err, phase)
		require.Equal(t, nextReply, reply, phase)
		rebuilt := workspaceFile(targetCtx, restored, "nonce.txt")
		require.Len(t, rebuilt, 32, "%s: the restored agent's tool did not build", phase)
		require.NotEqual(t, got, rebuilt, "%s: the restored agent's tool did not run", phase)
		return target, restored, got
	}

	// On the engine that ran the session: the workspace is the one the agent
	// left, and the build did not run again.
	target, _, got := resume(endpoint, "resume on the same engine")
	require.Equal(t, nonce, got, "resuming on the same engine ran the build again instead of finding the conversation in the cache")
	require.NoError(t, target.Close())

	// After a graceful stop and a new process over the same state.
	_, err = tunnel.Stop(ctx)
	require.NoError(t, err)
	_, err = first.Stop(ctx)
	require.NoError(t, err)
	_, _, endpoint = startArchiveEngine(ctx, t, host, engine.WithEnvVariable("RETAIN_RESTART", rand.Text()))
	target, _, got = resume(endpoint, "resume after an engine restart")
	require.Equal(t, nonce, got, "resuming after an engine restart ran the build again instead of finding the saved conversation")
	require.NoError(t, target.Close())

	// The cache is a cache: once pruned, the conversation is gone from it, and
	// resuming replays its recipe as it always did. The build runs again.
	pruner := connect(ctx, t, dagger.WithRunnerHost(endpoint))
	require.NoError(t, core.NewQuery(pruner).Engine().LocalCache().Prune(ctx))
	require.NoError(t, pruner.Close())
	target, _, got = resume(endpoint, "resume after a prune")
	require.Len(t, got, 32, "replaying the recipe did not rebuild the workspace")
	require.NotEqual(t, nonce, got, "the prune left the conversation in the cache: this phase did not exercise the replay")
	require.NoError(t, target.Close())
}

// TestArchiveUnsealedAfterEngineCrash kills the source engine process without
// any graceful finalization, so its archive is never sealed. After a restart
// over the same state volume the archive reads as interrupted: it has no
// bootstrap, but an unsealed read streams everything it recorded, and the
// agent restores from its latest recorded state and continues.
func (AgentRestoreSuite) TestArchiveUnsealedAfterEngineCrash(ctx context.Context, t *testctx.T) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Minute)
	defer cancel()
	host := connect(ctx, t)
	engine := devEngineContainer(host)
	first, tunnel, endpoint := startArchiveEngine(ctx, t, host, engine)
	provider := sdktrace.NewTracerProvider()
	defer provider.Shutdown(context.WithoutCancel(ctx))
	sourceCtx, sourceSpan := provider.Tracer("archive-acceptance").Start(ctx, "crashed source", trace.WithNewRoot())
	defer sourceSpan.End()
	source, sourceSink := connectWithTrace(sourceCtx, t, engineconn.Config{RunnerHost: endpoint})
	model := cannedRecordingModel(sourceCtx, t, source, core.NewQuery(source).LLM().
		WithPrompt("before crash").WithResponse([]core.LLMContentBlockInput{{Kind: core.LLMContentBlockKindText, Text: "remembered before crash"}}).
		WithPrompt("after crash").WithResponse([]core.LLMContentBlockInput{{Kind: core.LLMContentBlockKindText, Text: "continued after crash"}}))
	original := spawnAgent(sourceCtx, t, source, spawnOpts{model: model, name: "crash-worker"})
	_, reply, err := original.sendAndWait(sourceCtx, t, "before crash")
	require.NoError(t, err)
	require.Equal(t, "remembered before crash", reply)
	// The restorable checkpoint and the IDLE control record are exported
	// separately. Wait for both before simulating the crash; otherwise the
	// archive can correctly contain a checkpoint with no state record yet.
	node := sourceSink.awaitRestorableCapture(sourceCtx, t, 1, map[string]string{
		"crash-worker": "IDLE",
	}).nodes["crash-worker"]
	require.NotNil(t, node.Control)
	traceID := node.Control.Trace
	// No client close and no graceful engine stop: SIGKILL the engine while the
	// session is still open, so finalization never runs.
	_, err = first.Stop(ctx, core.ServiceStopOpts{Kill: true})
	require.NoError(t, err)
	_, _ = tunnel.Stop(ctx)
	_ = source.Close()
	sourceSpan.End()

	_, _, endpoint = startArchiveEngine(ctx, t, host, engine.WithEnvVariable("ARCHIVE_CRASH_RESTART", rand.Text()))
	targetCtx, targetSpan := provider.Tracer("archive-acceptance").Start(ctx, "crash recovery", trace.WithNewRoot())
	defer targetSpan.End()
	target, targetSink := connectWithTrace(targetCtx, t, engineconn.Config{RunnerHost: endpoint})
	client := archive.NewClient(targetSink.conn)
	manifest := listedArchive(targetCtx, t, client, traceID)
	require.NotNil(t, manifest, "archive disappeared across engine crash")
	require.Equal(t, archive.StateInterrupted, manifest.State)
	_, err = client.Bootstrap(targetCtx, traceID, nil)
	require.ErrorIs(t, err, archive.ErrState, "an unsealed archive has no verified bootstrap")

	unsealed, err := client.Unsealed(targetCtx, traceID)
	require.NoError(t, err)
	db := restoringDB(t)
	importer := enginetel.NewTraceImporter(enginetel.TraceImportSinks{Spans: db, Logs: db.LogExporter(), Metrics: db.MetricExporter()})
	opts := func(high int64) archive.StreamOptions {
		return archive.StreamOptions{HighWater: high, Unsealed: true}
	}
	_, err = client.Traces(targetCtx, traceID, opts(unsealed.Cut.Spans), func(_ int64, batch *coltracepb.ExportTraceServiceRequest) error {
		return importer.ImportSpans(targetCtx, batch)
	})
	require.NoError(t, err)
	_, err = client.Logs(targetCtx, traceID, opts(unsealed.Cut.Logs), func(_ int64, batch *collogspb.ExportLogsServiceRequest) error {
		return importer.ImportLogs(targetCtx, batch)
	})
	require.NoError(t, err)
	plan := db.RestorePlan()
	require.Len(t, plan, 1)
	require.Equal(t, "crash-worker", plan[0].Name)
	require.Equal(t, "IDLE", plan[0].State)
	restored := restoreAgent(targetCtx, t, target, db, plan[0])
	transcript, _ := restored.snapshot(targetCtx, t)
	require.Contains(t, transcript, "remembered before crash")
	_, reply, err = restored.sendAndWait(targetCtx, t, "after crash")
	require.NoError(t, err)
	require.Equal(t, "continued after crash", reply)
	require.NoError(t, target.Close())
}

// TestCLIArchiveResumeIgnoresDestination runs the real from-source command and
// drives its headless TUI prompt, rather than calling restore orchestration seams.
func (AgentRestoreSuite) TestCLIArchiveResumeIgnoresDestination(ctx context.Context, t *testctx.T) {
	testCLITraceResume(ctx, t, false)
}

func (AgentRestoreSuite) TestCLICloudFallbackIgnoresDestination(ctx context.Context, t *testctx.T) {
	testCLITraceResume(ctx, t, true)
}

func testCLITraceResume(ctx context.Context, t *testctx.T, cloudOnly bool) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	provider := sdktrace.NewTracerProvider()
	defer provider.Shutdown(context.WithoutCancel(ctx))
	sourceCtx, sourceSpan := provider.Tracer("archive-cli-acceptance").Start(ctx, "source", trace.WithNewRoot())
	defer sourceSpan.End()
	source, sink := connectWithTrace(sourceCtx, t)
	model := cannedRecordingModel(sourceCtx, t, source, core.NewQuery(source).LLM().
		WithPrompt("before CLI restore").WithResponse([]core.LLMContentBlockInput{{Kind: core.LLMContentBlockKindText, Text: "source conversation retained"}}).
		WithPrompt("after CLI restore").WithResponse([]core.LLMContentBlockInput{{Kind: core.LLMContentBlockKindText, Text: "RESTORED-PROMPT-TURN-SUCCEEDED"}}))
	wsID, err := core.NewQuery(source).Directory().WithNewFile("authority.txt", "traced source").AsWorkspace().ID(sourceCtx)
	require.NoError(t, err)
	// A dismissed failure remains in the graph with its original diagnostic.
	// Restoring it as STOPPED must not pass that FAILED-only spawn argument.
	dismissed := spawnAgent(sourceCtx, t, source, spawnOpts{model: emptyReplayModel, name: "dismissed", wsID: wsID})
	_, err = dismissed.sendNoWait(sourceCtx, t, "fail before dismissal")
	require.NoError(t, err)
	dismissed.mustRun(sourceCtx, t, "wait")
	require.Equal(t, "FAILED", dismissed.state(sourceCtx, t))
	require.Equal(t, "STOPPED", dismissed.mustVerb(sourceCtx, t, "stop"))
	sink.awaitAgentState(t, "dismissed", "STOPPED")
	h := spawnAgent(sourceCtx, t, source, spawnOpts{model: model, name: "cli-restored", wsID: wsID})
	_, reply, err := h.sendAndWait(sourceCtx, t, "before CLI restore")
	require.NoError(t, err)
	require.Equal(t, "source conversation retained", reply)
	// Output of the source session's own work, which the restored display
	// shows on demand: an engine archive's display logs are fetched per span
	// when the span is opened, not imported with the history. The command
	// line, which the span's title shows, must not contain the output.
	const execText = "RESTORED-HISTORY-EXEC-OUTPUT"
	_, err = core.NewQuery(source).Container().From(alpineImage).WithEnvVariable("RESTORE_DISPLAY_FIXTURE", rand.Text()).
		WithExec([]string{"sh", "-c", `printf '%s-%s\n' RESTORED-HISTORY EXEC-OUTPUT`}).Sync(sourceCtx)
	require.NoError(t, err)
	nodes := sink.awaitRestorable(t, 2)
	require.NotEmpty(t, nodes["dismissed"].Control.Failure)
	node := nodes["cli-restored"]
	require.NotNil(t, node.Control)
	traceID := node.Control.Trace
	require.NoError(t, source.Close())
	sourceSpan.End()
	_, captured := sink.capture()
	execSpan := logSpanContaining(captured, execText)
	require.NotEmpty(t, execSpan)

	cloudURL := ""
	var cloudRequests atomic.Int32
	if cloudOnly {
		// Keep the real canonical capture but serve it under a fresh trace ID:
		// this engine has no archive for that ID, so the actual CLI must miss
		// locally and fetch all three Cloud streams before restoring anything.
		_, cloudSpan := provider.Tracer("cloud-only-fixture").Start(ctx, "cloud-only", trace.WithNewRoot())
		traceID = cloudSpan.SpanContext().TraceID().String()
		cloudSpan.End()
		cloudID, err := trace.TraceIDFromHex(traceID)
		require.NoError(t, err)
		traces, logs := sink.capture()
		for i, req := range traces {
			traces[i] = proto.Clone(req).(*coltracepb.ExportTraceServiceRequest)
			for _, resource := range traces[i].ResourceSpans {
				for _, scope := range resource.ScopeSpans {
					for _, span := range scope.Spans {
						span.TraceId = slices.Clone(cloudID[:])
					}
				}
			}
		}
		for i, req := range logs {
			logs[i] = proto.Clone(req).(*collogspb.ExportLogsServiceRequest)
			for _, resource := range logs[i].ResourceLogs {
				for _, scope := range resource.ScopeLogs {
					for _, rec := range scope.LogRecords {
						rec.TraceId = slices.Clone(cloudID[:])
						for _, kv := range rec.Attributes {
							if kv.Key == agentcontrol.TraceAttr {
								kv.Value = &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: traceID}}
							}
						}
					}
				}
			}
		}
		fixture := &fakeCloudTrace{traceID: traceID, traces: traces, logs: logs}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cloudRequests.Add(1)
			fixture.ServeHTTP(w, r)
		}))
		defer server.Close()
		cloudURL = server.URL
	}

	destination := t.TempDir()
	// A destination-module load would fail before reaching the prompt.
	require.NoError(t, os.WriteFile(filepath.Join(destination, "dagger.toml"), []byte("[modules.broken]\nsource = \"definitely-missing-module\"\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(destination, "authority.txt"), []byte("destination only"), 0o644))
	state := t.TempDir()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())
	bin := os.Getenv("_EXPERIMENTAL_DAGGER_CLI_BIN")
	require.NotEmpty(t, bin)
	commandCtx, stop := context.WithCancel(ctx)
	defer stop()
	// --backfill imports the whole history, so the exec span zoomed below --
	// outside any conversation -- is known to the TUI.
	cmd := exec.CommandContext(commandCtx, bin, "agent", "-r", traceID, "--backfill")
	cmd.Dir = destination
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "DAGGER_SESSION_PORT", "DAGGER_SESSION_TOKEN", "TRACEPARENT", "TRACESTATE", "DAGGER_TUI_CONSOLE", "DAGGER_PROGRESS", "XDG_STATE_HOME":
			continue
		}
		cmd.Env = append(cmd.Env, entry)
	}
	// Parent the CLI's spans under this test's span rather than the process's
	// inherited TRACEPARENT; dropping it altogether orphans the CLI's trace.
	cmd.Env = append(cmd.Env, telemetry.PropagationEnv(ctx)...)
	if cloudOnly {
		cmd.Env = append(cmd.Env, "DAGGER_CLOUD_URL="+cloudURL, "DAGGER_CLOUD_TOKEN=restore-test-token")
	} else {
		// Discovery must also ignore the broken destination.
		// The listing is metadata-only and must not initialize an interactive LLM.
		// Client close flushes telemetry, but archive sealing finishes during
		// asynchronous session removal. Wait for discovery to show a final cut;
		// command errors and terminal failure states must not be retried away.
		var listing []byte
		var listErr error
		var state string
		require.Eventually(t, func() bool {
			listCmd := exec.CommandContext(ctx, bin, "agent", "-r")
			listCmd.Dir, listCmd.Env = destination, slices.Clone(cmd.Env)
			listing, listErr = listCmd.Output()
			if listErr != nil {
				return true
			}
			for _, line := range strings.Split(string(listing), "\n") {
				fields := strings.Fields(line)
				if len(fields) >= 2 && fields[0] == traceID {
					state = fields[1]
					return state != string(archive.StateActive) && state != string(archive.StateFinalizing)
				}
			}
			return false
		}, time.Minute, 100*time.Millisecond, "archive discovery never reached a final state")
		require.NoError(t, listErr)
		require.Equal(t, string(archive.StateClosed), state, "archive listing: %s", listing)
	}
	cmd.Env = append(cmd.Env, "DAGGER_TUI_CONSOLE="+address, "DAGGER_PROGRESS=tty", "XDG_STATE_HOME="+state)
	logFile, err := os.CreateTemp(t.TempDir(), "cli-output")
	require.NoError(t, err)
	defer logFile.Close()
	cmd.Stdout, cmd.Stderr = logFile, logFile
	require.NoError(t, cmd.Start())
	// exited closes once waitErr is set, so every reader sees the one result
	// and a failed assertion cannot leave the deferred wait without one.
	var waitErr error
	exited := make(chan struct{})
	go func() { waitErr = cmd.Wait(); close(exited) }()
	defer func() {
		stop()
		select {
		case <-exited:
		case <-time.After(time.Minute):
			t.Error("CLI did not exit after cancellation")
		}
	}()
	defer func() {
		if t.Failed() {
			data, _ := os.ReadFile(logFile.Name())
			t.Logf("CLI output:\n%s", data)
		}
	}()
	client := &http.Client{Timeout: 5 * time.Second}
	request := func(method, path, body string) (int, string) {
		req, err := http.NewRequestWithContext(ctx, method, "http://"+address+path, strings.NewReader(body))
		if err != nil {
			return 0, err.Error()
		}
		res, err := client.Do(req)
		if err != nil {
			return 0, err.Error()
		}
		defer res.Body.Close()
		data, err := io.ReadAll(res.Body)
		if err != nil {
			return 0, err.Error()
		}
		return res.StatusCode, string(data)
	}
	// Eventually can return on timeout while its callback is still running.
	// Keep failure diagnostics safe even when an HTTP request finishes late.
	var last atomic.Value
	last.Store("")
	defer func() {
		if t.Failed() {
			_, screen := request(http.MethodGet, "/screen", "")
			t.Logf("Last console response: %s\nScreen:\n%s", last.Load(), screen)
		}
	}()
	require.Eventually(t, func() bool {
		status, body := request(http.MethodGet, "/toolset", "")
		last.Store(body)
		return status == http.StatusOK
	}, time.Minute, 100*time.Millisecond, "interactive restored session never attached")
	// The restored history is on screen before anything is sent: it hangs off
	// the imported trace, which must not wait on the live one to surface.
	require.Eventually(t, func() bool {
		_, body := request(http.MethodGet, "/screen", "")
		last.Store(body)
		return strings.Contains(body, "source conversation retained")
	}, time.Minute, 100*time.Millisecond, "restored history not shown before the first send")
	status, body := request(http.MethodPost, "/type", "after CLI restore")
	require.Equal(t, http.StatusOK, status, "%s", body)
	status, body = request(http.MethodPost, "/key", "enter")
	require.Equal(t, http.StatusOK, status, "%s", body)
	require.Eventually(t, func() bool {
		_, body := request(http.MethodGet, "/screen", "")
		last.Store(body)
		return strings.Contains(body, "RESTORED-PROMPT-TURN-SUCCEEDED")
	}, time.Minute, 100*time.Millisecond, "restored prompt did not complete a turn")
	if cloudOnly {
		require.GreaterOrEqual(t, cloudRequests.Load(), int32(3), "CLI must fetch the Cloud trace on a local miss")
	}

	// Opening a span of the restored history shows its output, fetched on
	// demand from the history's source while the live session keeps going.
	status, body = request(http.MethodPost, "/zoom", execSpan)
	require.Equal(t, http.StatusOK, status, "%s", body)
	require.Eventually(t, func() bool {
		_, body := request(http.MethodGet, "/screen", "")
		last.Store(body)
		return strings.Contains(body, execText)
	}, time.Minute, 100*time.Millisecond, "restored history span did not show its output")

	// Ctrl+D on the empty prompt leaves the session: quietly, and pointing at
	// how to come back to it.
	status, body = request(http.MethodPost, "/key", "ctrl+d")
	require.Equal(t, http.StatusOK, status, "%s", body)
	select {
	case <-exited:
		require.NoError(t, waitErr, "Ctrl+D must exit cleanly")
	case <-time.After(time.Minute):
		t.Fatal("CLI did not exit after Ctrl+D")
	}
	output, err := os.ReadFile(logFile.Name())
	require.NoError(t, err)
	require.NotContains(t, string(output), "canceling...", "leaving the session is not an interrupt")
	require.Regexp(t, `To resume this session, run:\s+dagger agent --resume [0-9a-f]{32}\n`, string(output))

	data, err := os.ReadFile(filepath.Join(destination, "authority.txt"))
	require.NoError(t, err)
	require.Equal(t, "destination only", string(data), "restore must not implicitly export")
}

// logSpanContaining is the hex ID of the span a log record containing text was
// emitted under, or "".
func logSpanContaining(captured []*collogspb.ExportLogsServiceRequest, text string) string {
	for _, batch := range captured {
		for _, resource := range batch.ResourceLogs {
			for _, scope := range resource.ScopeLogs {
				for _, record := range scope.LogRecords {
					if strings.Contains(record.GetBody().GetStringValue(), text) {
						return fmt.Sprintf("%x", record.SpanId)
					}
				}
			}
		}
	}
	return ""
}

// withoutSpanCallPayloads strips the dagger.io/dag.call attribute from every
// span in a capture.
func withoutSpanCallPayloads(reqs []*coltracepb.ExportTraceServiceRequest) []*coltracepb.ExportTraceServiceRequest {
	stripped := make([]*coltracepb.ExportTraceServiceRequest, 0, len(reqs))
	for _, req := range reqs {
		clone, ok := proto.Clone(req).(*coltracepb.ExportTraceServiceRequest)
		if !ok {
			continue
		}
		for _, resource := range clone.GetResourceSpans() {
			for _, scope := range resource.GetScopeSpans() {
				for _, span := range scope.GetSpans() {
					span.Attributes = withoutAttrs(span.GetAttributes(), telemetry.DagCallAttr)
				}
			}
		}
		stripped = append(stripped, clone)
	}
	return stripped
}

// withoutCallPayloadRecords drops the call-payload records from a capture,
// leaving every other record intact.
func withoutCallPayloadRecords(reqs []*collogspb.ExportLogsServiceRequest) []*collogspb.ExportLogsServiceRequest {
	stripped := make([]*collogspb.ExportLogsServiceRequest, 0, len(reqs))
	for _, req := range reqs {
		clone, ok := proto.Clone(req).(*collogspb.ExportLogsServiceRequest)
		if !ok {
			continue
		}
		for _, resource := range clone.GetResourceLogs() {
			for _, scope := range resource.GetScopeLogs() {
				kept := scope.GetLogRecords()[:0]
				for _, record := range scope.GetLogRecords() {
					if !hasCallPayloadContentType(record.GetAttributes()) {
						kept = append(kept, record)
					}
				}
				scope.LogRecords = kept
			}
		}
		stripped = append(stripped, clone)
	}
	return stripped
}

func hasCallPayloadContentType(attrs []*commonpb.KeyValue) bool {
	for _, attr := range attrs {
		if attr.GetKey() == telemetry.ContentTypeAttr {
			return attr.GetValue().GetStringValue() == telemetryattrs.CallPayloadContentType
		}
	}
	return false
}

func withoutAttrs(attrs []*commonpb.KeyValue, key string) []*commonpb.KeyValue {
	kept := attrs[:0]
	for _, attr := range attrs {
		if attr.GetKey() != key {
			kept = append(kept, attr)
		}
	}
	return kept
}
