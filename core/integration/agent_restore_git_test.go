package core

import (
	"context"
	"time"

	"dagger.io/dagger/core"

	"dagger.io/dagger/engineconn"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// TestArchiveResumeGitWorkspaceModule resumes an agent whose workspace is a
// Git ref's, with a module of the workspace as its tools. Such a module is one
// module in every version of the workspace whose edits leave its files alone
// (core.ModuleSource.CallAnchored): the conversation's tool object names the
// module the first version loaded, and the workspace the agent left is a later
// one, made by its own tool.
//
//   - resuming finds the conversation: the workspace holds the nonce the
//     tool wrote, which no replay reproduces (see
//     TestArchiveResumeKeepsUnreproducibleWork);
//   - the resumed agent's tools are the module's, loaded for the workspace
//     it left, and they act in the workspace the agent has by the time it
//     calls them: a contextual file is read from the version the tool call
//     before it made, in this session.
func (AgentRestoreSuite) TestArchiveResumeGitWorkspaceModule(ctx context.Context, t *testctx.T) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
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
		readPrefix  = "nonce read: "
	)

	sourceCtx := session("git workspace source")
	source, sourceSink := connectWithTrace(sourceCtx, t)
	repo := core.NewQuery(source).Directory().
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
    let after = before.withExec(["sh", "-ec", "head -c 16 /dev/urandom | od -An -tx1 | tr -d ' \\n' > nonce.txt"])
    after.directory(".").changes(before.directory("."))
  }

  read(f: File! @defaultPath(path: "/nonce.txt")): String! {
    "`+readPrefix+`" + f.contents
  }
}
`)
	gitDaemon, repoURL := gitService(sourceCtx, t, source, repo)
	ws := core.NewQuery(source).Git(repoURL, core.GitOpts{ExperimentalServiceHost: gitDaemon}).Head().AsWorkspace()

	toolCall := func(llm *core.LLM, callID, tool string) *core.LLM {
		return llm.
			WithResponse([]core.LLMContentBlockInput{{Kind: core.LLMContentBlockKindToolCall, CallID: callID, ToolName: tool}}).
			WithToolResult(callID, "", false)
	}
	text := func(reply string) []core.LLMContentBlockInput {
		return []core.LLMContentBlockInput{{Kind: core.LLMContentBlockKindText, Text: reply}}
	}
	script := core.NewQuery(source).LLM().WithPrompt(buildPrompt)
	script = toolCall(script, "call_1", "build")
	script = toolCall(script, "call_2", "read")
	script = script.WithResponse(text(buildReply)).WithPrompt(nextPrompt)
	script = toolCall(script, "call_3", "build")
	script = toolCall(script, "call_4", "read")
	script = script.WithResponse(text(nextReply))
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

	nonceOf := func(ctx context.Context, h *agentHandle) string {
		t.Helper()
		out := h.mustRun(ctx, t, `snapshot { workspace { file(path: "nonce.txt") { contents } } }`)
		return out.Get("snapshot.workspace.file.contents").String()
	}
	_, reply, err := original.sendAndWait(sourceCtx, t, buildPrompt)
	require.NoError(t, err)
	require.Equal(t, buildReply, reply)
	nonce := nonceOf(sourceCtx, original)
	require.Len(t, nonce, 32, "the build did not leave its nonce in the agent's workspace")
	transcript, _ := original.snapshot(sourceCtx, t)
	require.Contains(t, transcript, readPrefix+nonce,
		"the module's tool did not read the workspace its agent had:\n%s", transcript)

	node := sourceSink.awaitRestorable(t, 1)["builder"]
	require.NotNil(t, node)
	require.NotNil(t, node.Control)
	traceID := node.Control.Trace
	require.NoError(t, source.Close(), "graceful close must finish durable finalization")

	phaseCtx := session("resume a git workspace")
	target, restored := restoreSoleAgentFromArchive(phaseCtx, t, engineconn.Config{}, traceID, "builder", "resume a git workspace")
	require.Equal(t, nonce, nonceOf(phaseCtx, restored),
		"resuming ran the build again instead of finding the conversation in the cache")
	_, reply, err = restored.sendAndWait(phaseCtx, t, nextPrompt)
	require.NoError(t, err)
	require.Equal(t, nextReply, reply)
	rebuilt := nonceOf(phaseCtx, restored)
	require.Len(t, rebuilt, 32, "the restored agent's tool did not build")
	require.NotEqual(t, nonce, rebuilt, "the restored agent's tool did not run")
	transcript, _ = restored.snapshot(phaseCtx, t)
	require.Contains(t, transcript, readPrefix+rebuilt,
		"the restored agent's tool did not read the workspace its agent has now:\n%s", transcript)
	require.NoError(t, target.Close())
}
