package core

import (
	"context"
	"crypto/rand"
	"fmt"
	"time"

	"dagger.io/dagger"
	"dagger.io/dagger/core"

	"dagger.io/dagger/engineconn"
	"github.com/dagger/dagger/engine/archive"
	enginetel "github.com/dagger/dagger/engine/telemetry"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
)

// TestArchiveResumeAfterEngineKill resumes an agent after its engine process
// was killed outright, with the work its recipe cannot reproduce (see
// TestArchiveResumeKeepsUnreproducibleWork): no session was closed and the
// engine saved nothing on its way out.
//
// An engine saves what its agents committed while it runs, and a start after
// such a death keeps exactly that when the machine has not restarted since:
//
//   - the engine is killed after two committed turns and started again over
//     the same state. The restored agent's workspace holds the build's
//     original output, and the agent goes on, its tool included;
//   - it is killed again, and started as if the machine had restarted in
//     between. Nothing the dead process left is trusted then: everything is
//     discarded, as it always was, and resuming replays the recipe, which
//     runs the builds again, with no error.
func (AgentRestoreSuite) TestArchiveResumeAfterEngineKill(ctx context.Context, t *testctx.T) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	host := connect(ctx, t)
	engine := devEngineContainer(host)
	provider := sdktrace.NewTracerProvider()
	defer provider.Shutdown(context.WithoutCancel(ctx))

	turns := []struct{ prompt, reply string }{
		{"build it", "built"},
		{"build it again", "built again"},
		{"go on", "went on after the kill"},
		{"once more", "went on after everything was discarded"},
	}
	// retainedSaveWait is how long the test gives the engine to save, behind
	// the agent, what the agent just committed. The save is asked for once
	// the committed workspace is evaluated, is made no later than 30 seconds
	// after the save before it ended (dagql's retainedSaveWindow), and takes
	// milliseconds.
	const retainedSaveWait = 30*time.Second + 6*time.Second

	running, tunnel, endpoint := startArchiveEngine(ctx, t, host, engine)
	// kill ends the engine process without any graceful finalization, while
	// client's session is still open.
	kill := func(client *dagger.Client) {
		t.Helper()
		time.Sleep(retainedSaveWait)
		_, err := running.Stop(ctx, core.ServiceStopOpts{Kill: true})
		require.NoError(t, err)
		_, _ = tunnel.Stop(ctx)
		_ = client.Close()
	}
	session := func(phase string) context.Context {
		phaseCtx, span := provider.Tracer("retain-acceptance").Start(ctx, phase, trace.WithNewRoot())
		t.Cleanup(func() { span.End() })
		return phaseCtx
	}
	workspaceFile := func(ctx context.Context, h *agentHandle, path string) string {
		t.Helper()
		out := h.mustRun(ctx, t, fmt.Sprintf(`snapshot { workspace { file(path: %q) { contents } } }`, path))
		return out.Get("snapshot.workspace.file.contents").String()
	}
	// turn sends the agent its next prompt and returns the nonce the build
	// it runs leaves in the workspace.
	turn := func(ctx context.Context, h *agentHandle, n int) string {
		t.Helper()
		_, reply, err := h.sendAndWait(ctx, t, turns[n].prompt)
		require.NoError(t, err, turns[n].prompt)
		require.Equal(t, turns[n].reply, reply)
		nonce := workspaceFile(ctx, h, "nonce.txt")
		require.Len(t, nonce, 32, "%s: the build did not leave its nonce in the agent's workspace", turns[n].prompt)
		return nonce
	}
	// committedTrace waits for the agent's latest commit and its IDLE record
	// to reach the session's trace, and returns the trace's ID.
	committedTrace := func(ctx context.Context, sink *agentTraceSink) string {
		t.Helper()
		node := sink.awaitRestorableCapture(ctx, t, 1, map[string]string{"builder": "IDLE"}).nodes["builder"]
		require.NotNil(t, node)
		require.NotNil(t, node.Control)
		return node.Control.Trace
	}
	// resume restores the killed session's agent into a session of its own
	// on the engine at endpoint, from the archive the dead engine never
	// sealed, as `dagger agent -r` does.
	resume := func(ctx context.Context, endpoint, traceID, phase string) (*dagger.Client, *agentTraceSink, *agentHandle) {
		t.Helper()
		target, targetSink := connectWithTrace(ctx, t, engineconn.Config{RunnerHost: endpoint})
		client := archive.NewClient(targetSink.conn)
		manifest := listedArchive(ctx, t, client, traceID)
		require.NotNil(t, manifest, "%s: the archive disappeared with the engine process", phase)
		require.Equal(t, archive.StateInterrupted, manifest.State, phase)
		unsealed, err := client.Unsealed(ctx, traceID)
		require.NoError(t, err, phase)
		db := restoringDB(t)
		importer := enginetel.NewTraceImporter(enginetel.TraceImportSinks{Spans: db, Logs: db.LogExporter(), Metrics: db.MetricExporter()})
		_, err = client.Traces(ctx, traceID, archive.StreamOptions{HighWater: unsealed.Cut.Spans, Unsealed: true}, func(_ int64, batch *coltracepb.ExportTraceServiceRequest) error {
			return importer.ImportSpans(ctx, batch)
		})
		require.NoError(t, err, phase)
		_, err = client.Logs(ctx, traceID, archive.StreamOptions{HighWater: unsealed.Cut.Logs, Unsealed: true}, func(_ int64, batch *collogspb.ExportLogsServiceRequest) error {
			return importer.ImportLogs(ctx, batch)
		})
		require.NoError(t, err, phase)
		plan := db.RestorePlan()
		require.Len(t, plan, 1, phase)
		require.Equal(t, "builder", plan[0].Name, phase)
		return target, targetSink, restoreAgent(ctx, t, target, db, plan[0])
	}

	sourceCtx := session("killed source")
	source, sourceSink := connectWithTrace(sourceCtx, t, engineconn.Config{RunnerHost: endpoint})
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
	script := core.NewQuery(source).LLM()
	for i, turn := range turns {
		callID := fmt.Sprintf("call_%d", i+1)
		script = script.WithPrompt(turn.prompt).
			WithResponse([]core.LLMContentBlockInput{{Kind: core.LLMContentBlockKindToolCall, CallID: callID, ToolName: "build"}}).
			WithToolResult(callID, "", false).
			WithResponse([]core.LLMContentBlockInput{{Kind: core.LLMContentBlockKindText, Text: turn.reply}})
	}
	model := cannedRecordingModel(sourceCtx, t, source, script)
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

	first := turn(sourceCtx, original, 0)
	nonce := turn(sourceCtx, original, 1)
	require.NotEqual(t, first, nonce, "the build did not run again")
	traceID := committedTrace(sourceCtx, sourceSink)
	kill(source)

	// The same machine, another process over the same state: the agent's
	// work is the work it left.
	running, tunnel, endpoint = startArchiveEngine(ctx, t, host, engine.WithEnvVariable("RETAIN_KILL_RESTART", rand.Text()))
	phaseCtx := session("resume after a kill")
	target, targetSink, restored := resume(phaseCtx, endpoint, traceID, "resume after a kill")
	transcript, _ := restored.snapshot(phaseCtx, t)
	require.Contains(t, transcript, turns[1].reply)
	require.Equal(t, "ELF\x00\x01", workspaceFile(phaseCtx, restored, "main.bin"))
	require.Equal(t, nonce, workspaceFile(phaseCtx, restored, "nonce.txt"),
		"resuming after the engine was killed ran the builds again instead of finding the conversation the engine had saved")
	nonce = turn(phaseCtx, restored, 2)
	traceID = committedTrace(phaseCtx, targetSink)
	kill(target)

	// As if the machine had restarted: what the dead process left is not
	// trusted, and resuming replays.
	_, _, endpoint = startArchiveEngine(ctx, t, host, engine.
		WithEnvVariable("RETAIN_KILL_RESTART", rand.Text()).
		WithEnvVariable("_EXPERIMENTAL_DAGGER_CRASH_RECOVERY_TOKEN", "another-boot-"+rand.Text()))
	phaseCtx = session("resume after everything was discarded")
	target, _, restored = resume(phaseCtx, endpoint, traceID, "resume after everything was discarded")
	transcript, _ = restored.snapshot(phaseCtx, t)
	require.Contains(t, transcript, turns[2].reply)
	// Replay runs the first build again and applies the later ones' recorded
	// changes on top of its new output, so the file is not any build's own:
	// what matters here is that it is not the dead process's either.
	replayed := workspaceFile(phaseCtx, restored, "nonce.txt")
	require.NotEmpty(t, replayed, "replaying the recipe did not rebuild the workspace")
	require.NotEqual(t, nonce, replayed, "a start under another token kept what the dead process left")
	turn(phaseCtx, restored, 3)
	require.NoError(t, target.Close())
}
