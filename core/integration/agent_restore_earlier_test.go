package core

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"
	"time"

	"dagger.io/dagger/core"

	"dagger.io/dagger/engineconn"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// TestArchiveResumeKeepsEarlierUnreproducibleWork is
// TestArchiveResumeKeepsUnreproducibleWork for work done well before the
// conversation's last commit: the tool whose output no replay reproduces ran
// in the first turn, and several turns followed it.
//
// A committed conversation lets go of the conversations it came from, so the
// engine keeps the last one alone, with the workspace it is bound to. Resuming
// must find exactly that, and make none of the calls before it: replaying the
// turns that led to the last commit would run the build again, for a
// workspace the resumed agent never uses, and bring back into the resuming
// session everything the source session let go of.
//
//   - on the engine that ran the session, restoring the agent runs no call of
//     its conversation and no build, and the workspace holds the build's
//     original output;
//   - the restoring session's own trace can be resumed from in turn;
//   - the agent goes on, and its restored tool builds again;
//   - the same after the engine stops gracefully and another process starts
//     over its state;
//   - and there, going back to an earlier turn by its recipe makes that
//     turn's calls again, as it must, but not the build: the last
//     conversation's workspace was made from the build's changes and keeps
//     them, so the call that made them finds them.
func (AgentRestoreSuite) TestArchiveResumeKeepsEarlierUnreproducibleWork(ctx context.Context, t *testctx.T) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	host := connect(ctx, t)
	engine := devEngineContainer(host)
	first, tunnel, endpoint := startArchiveEngine(ctx, t, host, engine)
	provider := sdktrace.NewTracerProvider()
	defer provider.Shutdown(context.WithoutCancel(ctx))
	session := func(phase string) context.Context {
		phaseCtx, span := provider.Tracer("retain-acceptance").Start(ctx, phase, trace.WithNewRoot())
		t.Cleanup(func() { span.End() })
		return phaseCtx
	}

	const (
		buildPrompt = "build it"
		buildReply  = "built"
		nextPrompt  = "go on"
		nextReply   = "went on after the restore"
		laterTurns  = 4
	)
	conversationCall := func(name string) bool { return strings.HasPrefix(name, "LLM.with") }
	buildCall := func(name string) bool { return name == "Builder.build" }
	text := func(reply string) []core.LLMContentBlockInput {
		return []core.LLMContentBlockInput{{Kind: core.LLMContentBlockKindText, Text: reply}}
	}
	laterPrompt := func(i int) string { return fmt.Sprintf("later turn %d", i) }
	laterReply := func(i int) string { return fmt.Sprintf("answered later turn %d", i) }

	sourceCtx := session("earlier work source")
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
	recording := core.NewQuery(source).LLM().
		WithPrompt(buildPrompt).
		WithResponse([]core.LLMContentBlockInput{{
			Kind: core.LLMContentBlockKindToolCall, CallID: "call_1", ToolName: "build",
		}}).
		WithToolResult("call_1", "", false).
		WithResponse(text(buildReply))
	for i := range laterTurns {
		recording = recording.WithPrompt(laterPrompt(i)).WithResponse(text(laterReply(i)))
	}
	recording = recording.
		WithPrompt(nextPrompt).
		WithResponse([]core.LLMContentBlockInput{{
			Kind: core.LLMContentBlockKindToolCall, CallID: "call_2", ToolName: "build",
		}}).
		WithToolResult("call_2", "", false).
		WithResponse(text(nextReply))
	model := cannedRecordingModel(sourceCtx, t, source, recording)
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
	// committedAfter returns the recipe of the conversation the agent has
	// committed, once that is no longer previous: what a client that goes
	// back to this point of the conversation has of it.
	committedAfter := func(previous core.ID) core.ID {
		t.Helper()
		var recipe core.ID
		require.Eventually(t, func() bool {
			node := sourceSink.awaitRestorableCapture(sourceCtx, t, 1, map[string]string{"builder": "IDLE"}).nodes["builder"]
			if node == nil || node.Control == nil {
				return false
			}
			committed, err := sourceSink.committedRecipe(sourceCtx, node.Control.Handle)
			if err != nil || committed == previous {
				return false
			}
			recipe = committed
			return true
		}, time.Minute, 100*time.Millisecond)
		return recipe
	}
	afterBuildTurn := committedAfter("")
	// The turns after it: each commits the conversation again, and again
	// lets go of the one before.
	var afterLaterTurn core.ID
	for i := range laterTurns {
		_, reply, err := original.sendAndWait(sourceCtx, t, laterPrompt(i))
		require.NoError(t, err)
		require.Equal(t, laterReply(i), reply)
		if i == 0 {
			afterLaterTurn = committedAfter(afterBuildTurn)
		}
	}
	require.Equal(t, nonce, workspaceFile(sourceCtx, original, "nonce.txt"))

	node := sourceSink.awaitRestorableCapture(sourceCtx, t, 1, map[string]string{"builder": "IDLE"}).nodes["builder"]
	require.NotNil(t, node)
	require.NotNil(t, node.Control)
	traceID := node.Control.Trace
	require.NoError(t, source.Close(), "graceful close must finish durable finalization")
	sourceTraces, _ := sourceSink.capture()
	require.Positive(t, countSpans(sourceTraces, conversationCall),
		"the source session's trace shows none of the calls that made its conversation")
	require.Positive(t, countSpans(sourceTraces, buildCall),
		"the source session's trace does not show the build")

	// restoreAlone restores the agent into a session that does nothing
	// else, and returns that session's own trace ID: it ran no call of the
	// conversation and no build, the workspace is the one the agent left,
	// and its trace holds what a later session needs to resume from it.
	restoreAlone := func(endpoint, fromTrace, phase string) string {
		t.Helper()
		phaseCtx := session(phase)
		target, targetSink, restored := restoreAgentsFromArchive(phaseCtx, t, engineconn.Config{RunnerHost: endpoint}, fromTrace, phase)
		require.Len(t, restored, 1, phase)
		builder := restored["builder"]
		require.NotNil(t, builder, phase)
		transcript, _ := builder.snapshot(phaseCtx, t)
		require.Contains(t, transcript, buildReply, phase)
		require.Contains(t, transcript, laterReply(laterTurns-1), phase)
		require.Equal(t, "ELF\x00\x01", workspaceFile(phaseCtx, builder, "main.bin"), phase)
		require.Equal(t, nonce, workspaceFile(phaseCtx, builder, "nonce.txt"),
			"%s: the workspace is not the one the agent left: the build ran again", phase)
		chained := targetSink.awaitRestorable(t, 1)["builder"]
		require.NotNil(t, chained, "%s: the restoring session's trace cannot be resumed from", phase)
		require.NotNil(t, chained.Control, phase)
		require.NoError(t, target.Close(), phase)
		traces, _ := targetSink.capture()
		require.Zero(t, countSpans(traces, conversationCall),
			"%s: restoring replayed the conversation instead of finding it in the cache", phase)
		require.Zero(t, countSpans(traces, buildCall),
			"%s: restoring ran the build again", phase)
		return chained.Control.Trace
	}
	// resume restores the agent and gives it its next turn, which builds
	// again on the restored binding.
	resume := func(endpoint, fromTrace, phase string) {
		t.Helper()
		phaseCtx := session(phase)
		target, _, restored := restoreAgentsFromArchive(phaseCtx, t, engineconn.Config{RunnerHost: endpoint}, fromTrace, phase)
		builder := restored["builder"]
		require.NotNil(t, builder, phase)
		require.Equal(t, nonce, workspaceFile(phaseCtx, builder, "nonce.txt"), phase)
		_, reply, err := builder.sendAndWait(phaseCtx, t, nextPrompt)
		require.NoError(t, err, phase)
		require.Equal(t, nextReply, reply, phase)
		rebuilt := workspaceFile(phaseCtx, builder, "nonce.txt")
		require.Len(t, rebuilt, 32, "%s: the restored agent's tool did not build", phase)
		require.NotEqual(t, nonce, rebuilt, "%s: the restored agent's tool did not run", phase)
		require.NoError(t, target.Close(), phase)
	}

	// On the engine that ran the session.
	restoredTrace := restoreAlone(endpoint, traceID, "restore alone on the same engine")
	// From the restoring session's own trace: it holds the conversation's
	// calls, which that session never made.
	restoreAlone(endpoint, restoredTrace, "restore from the restored session's trace")
	resume(endpoint, traceID, "resume on the same engine")

	// branch starts an agent from an earlier point of the conversation, by
	// that point's recipe, as going back to it does. The engine kept only
	// the last conversation, so the calls up to that point are made again:
	// that is the price of going back. The build among them is not run
	// again, though: the workspace the last conversation is bound to was
	// made from the build's changes, which it keeps and which are saved
	// with it, so the call that made them finds them.
	branch := func(endpoint string, from core.ID, phase, has, hasNot string) {
		t.Helper()
		phaseCtx := session(phase)
		target, targetSink := connectWithTrace(phaseCtx, t, engineconn.Config{RunnerHost: endpoint})
		branched, err := rehydrateAgent(phaseCtx, t, target, string(from), rand.Text(), "branched", "IDLE", "")
		require.NoError(t, err, phase)
		transcript, _ := branched.snapshot(phaseCtx, t)
		require.Contains(t, transcript, has, phase)
		require.NotContains(t, transcript, hasNot, phase)
		got := workspaceFile(phaseCtx, branched, "nonce.txt")
		require.NoError(t, target.Close(), phase)
		traces, _ := targetSink.capture()
		t.Logf("%s: %d calls of the conversation made again, %d builds, original nonce: %v",
			phase, countSpans(traces, conversationCall), countSpans(traces, buildCall), got == nonce)
		require.Positive(t, countSpans(traces, conversationCall),
			"%s: the earlier turn was found in the cache: this phase did not exercise going back by its recipe", phase)
		require.Zero(t, countSpans(traces, buildCall), "%s: going back ran the build again", phase)
		require.Equal(t, nonce, got, "%s: the workspace of the earlier turn is not the one the build left", phase)
	}

	// After a graceful stop and a new process over the same state.
	_, err = tunnel.Stop(ctx)
	require.NoError(t, err)
	_, err = first.Stop(ctx)
	require.NoError(t, err)
	_, _, endpoint = startArchiveEngine(ctx, t, host, engine.WithEnvVariable("RETAIN_RESTART", rand.Text()))
	restoreAlone(endpoint, traceID, "restore alone after an engine restart")
	// No session went back before the restart: nothing but the saved last
	// conversation, and what it keeps, is there for the calls to find.
	branch(endpoint, afterLaterTurn, "branch from a later turn after an engine restart", laterReply(0), laterReply(1))
	resume(endpoint, traceID, "resume after an engine restart")
}
