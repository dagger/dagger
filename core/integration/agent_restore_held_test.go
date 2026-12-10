package core

import (
	"context"
	"crypto/rand"
	"encoding/json"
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

// TestArchiveResumeFindsConversationWhateverItsToolsHold resumes a chief
// whose tool objects hold what a resuming session does not: a container built
// with a secret, rebound by a tool that returned it, and a module object that
// keeps the worker it hired, as a staff object keeps its members. The
// conversation carries both objects loaded, and neither keeps it from the
// resuming session:
//
//   - restoring the session's agents runs none of their conversations' calls:
//     they are found in the engine's cache, and the chief's workspace holds
//     the nonce its tool wrote;
//   - the module object's worker is the worker restored in the new session:
//     asking it through the chief's tool continues its conversation;
//   - the container is asked for where a tool is called on it, as a restored
//     binding is: the owner cannot be prompted here, so that call is refused,
//     and nothing else is. Once the session holds the secret, read by its own
//     client, the tool works on the object the conversation held all along.
func (AgentRestoreSuite) TestArchiveResumeFindsConversationWhateverItsToolsHold(ctx context.Context, t *testctx.T) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	provider := sdktrace.NewTracerProvider()
	defer provider.Shutdown(context.WithoutCancel(ctx))

	run := rand.Text()
	token := "vault-token-" + run
	session := func(phase string) (context.Context, engineconn.Config) {
		phaseCtx, span := provider.Tracer("retain-acceptance").Start(ctx, phase, trace.WithNewRoot())
		t.Cleanup(func() { span.End() })
		return phaseCtx, engineconn.Config{ExtraEnv: []string{"VAULT_TOKEN=" + token}}
	}
	const (
		workPrompt   = "set up"
		workReply    = "set up done"
		resumePrompt = "carry on"
		resumeReply  = "carried on after the restore"
		vaultPrompt  = "read the vault"
		vaultReply   = "vault read"
		task         = "first task"
		taskReply    = "helper did the first task"
		nextTask     = "second task"
		nextReply    = "helper did the second task"
		readMarker   = "secret-read-42"
		refused      = "for a restored agent requires approval"
	)
	conversationCall := func(name string) bool { return strings.HasPrefix(name, "LLM.with") }

	sourceCtx, sourceCfg := session("held tools source")
	source, sourceSink := connectWithTrace(sourceCtx, t, sourceCfg)
	text := func(reply string) []core.LLMContentBlockInput {
		return []core.LLMContentBlockInput{{Kind: core.LLMContentBlockKindText, Text: reply}}
	}
	// toolCall appends the model calling tool with args, and a placeholder
	// for its result: the replayer really dispatches the call, and results
	// are left out of its history matching.
	calls := 0
	toolCall := func(llm *core.LLM, tool string, args map[string]string) *core.LLM {
		calls++
		callID := fmt.Sprintf("call_%d", calls)
		call := core.LLMContentBlockInput{Kind: core.LLMContentBlockKindToolCall, CallID: callID, ToolName: tool}
		if args != nil {
			raw, err := json.Marshal(args)
			require.NoError(t, err)
			call.Arguments = core.JSON(raw)
		}
		return llm.WithResponse([]core.LLMContentBlockInput{call}).WithToolResult(callID, "", false)
	}
	workerModel := cannedRecordingModel(sourceCtx, t, source, core.NewQuery(source).LLM().
		WithPrompt(task).WithResponse(text(taskReply)).
		WithPrompt(nextTask).WithResponse(text(nextReply)))

	// The chief's module object: it forges a nonce no replay reproduces (see
	// TestArchiveResumeKeepsUnreproducibleWork), and hires a worker that it
	// keeps in its own state, returning itself: the conversation's binding
	// is from then on the loaded object holding the worker.
	ws := core.NewQuery(source).Directory().
		WithNewFile("dagger.toml", "[modules.crew]\nsource = \"modules/crew\"\n").
		WithNewFile("modules/crew/dagger.json", `{"name":"crew","engineVersion":"v1.0.0-0","sdk":"dang"}`).
		WithNewFile("modules/crew/main.dang", strings.ReplaceAll(`
type Crew {
  let workers: Map[Agent!]! = [:]

  agent(base: LLM!): LLM! @agent {
    base.withTools(currentNode)
  }

  @cache(policy: FunctionCachePolicy.Never)
  forge(ws: Workspace!): Changeset! {
    let before = container.from("alpine:3.22")
      .withWorkdir("/workspace")
      .withDirectory(".", ws.directory("/"))
      .withEnvVariable("CACHEBUST", UUID.v7)
    let after = before.withExec(["sh", "-ec", "head -c 16 /dev/urandom | od -An -tx1 | tr -d ' \\n' > nonce.txt"])
    after.directory(".").changes(before.directory("."))
  }

  hire(name: String!): Dagger.Crew! @cache(policy: FunctionCachePolicy.Never) {
    let worker = llm(model: "__WORKER_MODEL__").spawn(name: name)
    currentNode.{{... on Dagger.Crew!}}.withWorker(name, worker)
  }

  withWorker(name: String!, worker: Agent!): Crew! {
    self.workers = self.workers.with(name, worker)
    self
  }

  review(name: String!): String! @cache(policy: FunctionCachePolicy.Never) {
    let worker = workers[name]
    if (worker == null) {
      raise "no hired worker of that name"
    }
    worker.snapshot.transcript
  }
}
`, "__WORKER_MODEL__", workerModel)).
		AsWorkspace()
	// The chief's other tool: a container whose exec proves it read the
	// secret without printing it. The client mints the secret from its own
	// environment.
	checkScript := fmt.Sprintf(`[ "${#TOKEN}" -eq %d ] && echo "secret-read-$((6*7))"`, len(token))
	vault := core.NewQuery(source).Container().From(alpineImage).
		WithEnvVariable("CACHEBUSTER", run).
		WithSecretVariable("TOKEN", core.NewQuery(source).Secret("env://VAULT_TOKEN")).
		WithExec([]string{"sh", "-c", checkScript})

	chiefScript := core.NewQuery(source).LLM().WithPrompt(workPrompt)
	chiefScript = toolCall(chiefScript, "forge", nil)
	chiefScript = toolCall(chiefScript, "hire", map[string]string{"name": "helper"})
	// A tool returning the bound object's own type rebinds it: from here on
	// the conversation carries the container loaded, secret and all.
	chiefScript = toolCall(chiefScript, "withEnvVariable", map[string]string{"name": "STEP", "value": "one"})
	chiefScript = toolCall(chiefScript, "stdout", nil)
	chiefScript = chiefScript.WithResponse(text(workReply)).WithPrompt(resumePrompt)
	chiefScript = toolCall(chiefScript, "review", map[string]string{"name": "helper"})
	chiefScript = toolCall(chiefScript, "stdout", nil)
	chiefScript = chiefScript.WithResponse(text(resumeReply)).WithPrompt(vaultPrompt)
	chiefScript = toolCall(chiefScript, "stdout", nil)
	chiefScript = chiefScript.WithResponse(text(vaultReply))
	chiefModel := cannedRecordingModel(sourceCtx, t, source, chiefScript)

	expertise, err := ws.Artifacts().FilterTypes([]string{"Expertise"}).AsExpertise(sourceCtx)
	require.NoError(t, err)
	require.NotEmpty(t, expertise, "the crew module's agent entry was not discovered")
	refs := make([]*core.Expertise, len(expertise))
	for i := range expertise {
		refs[i] = &expertise[i]
	}
	spawned, err := core.NewQuery(source).LLM(core.LLMOpts{Model: chiefModel}).WithWorkspace(ws).WithTools(vault).
		Spawn(sourceCtx, core.LLMSpawnOpts{Name: "chief", Expertise: refs})
	require.NoError(t, err)
	spawnedID, err := spawned.ID(sourceCtx)
	require.NoError(t, err)
	original := ownedAgent(sourceCtx, t, source, string(spawnedID))

	nonceOf := func(ctx context.Context, h *agentHandle) string {
		t.Helper()
		out := h.mustRun(ctx, t, `snapshot { workspace { file(path: "nonce.txt") { contents } } }`)
		return out.Get("snapshot.workspace.file.contents").String()
	}
	_, reply, err := original.sendAndWait(sourceCtx, t, workPrompt)
	require.NoError(t, err)
	require.Equal(t, workReply, reply)
	nonce := nonceOf(sourceCtx, original)
	require.Len(t, nonce, 32, "the forge did not leave its nonce in the chief's workspace")
	transcript, _ := original.snapshot(sourceCtx, t)
	require.Equal(t, 1, strings.Count(transcript, readMarker), "the chief's container did not read the secret:\n%s", transcript)
	// The worker lives in the module object's state alone: address it as the
	// trace names it, and give it a turn of its own.
	nodes := sourceSink.awaitRestorable(t, 2)
	require.NotNil(t, nodes["helper"], "the chief's tool hired no worker")
	helper, _ := sourceSink.rebuild(t, source, nodes["helper"])
	_, reply, err = helper.sendAndWait(sourceCtx, t, task)
	require.NoError(t, err)
	require.Equal(t, taskReply, reply)

	nodes = sourceSink.awaitRestorableCapture(sourceCtx, t, 2, map[string]string{"chief": "IDLE", "helper": "IDLE"}).nodes
	node := nodes["chief"]
	require.NotNil(t, node)
	require.NotNil(t, node.Control)
	traceID := node.Control.Trace
	require.NoError(t, source.Close(), "graceful close must finish durable finalization")
	sourceTraces, _ := sourceSink.capture()
	require.Positive(t, countSpans(sourceTraces, conversationCall),
		"the source session's trace shows none of the calls that made its conversations")

	// Restoring the agents is all this session does: it runs no call of
	// either conversation, the chief's found though its tool objects hold a
	// secret this session never read and another session's agent.
	phaseCtx, cfg := session("restore alone")
	target, targetSink, restored := restoreAgentsFromArchive(phaseCtx, t, cfg, traceID, "restore alone")
	require.Len(t, restored, 2)
	require.Equal(t, nonce, nonceOf(phaseCtx, restored["chief"]), "the restored chief's workspace is not the one it left")
	require.NoError(t, target.Close())
	restoreTraces, _ := targetSink.capture()
	require.Zero(t, countSpans(restoreTraces, conversationCall),
		"restoring replayed the agents' conversations instead of finding them in the cache")

	// And the session goes on from there.
	phaseCtx, cfg = session("resume and continue")
	target, _, restored = restoreAgentsFromArchive(phaseCtx, t, cfg, traceID, "resume and continue")
	require.Len(t, restored, 2)
	chief := restored["chief"]
	// The restored worker takes a turn only this session saw, and the
	// chief's tool object, which holds the worker as the source session
	// hired it, reads that turn back: its agent is this session's.
	_, reply, err = restored["helper"].sendAndWait(phaseCtx, t, nextTask)
	require.NoError(t, err)
	require.Equal(t, nextReply, reply)
	_, reply, err = chief.sendAndWait(phaseCtx, t, resumePrompt)
	require.NoError(t, err)
	require.Equal(t, resumeReply, reply)
	transcript, _ = chief.snapshot(phaseCtx, t)
	require.Contains(t, transcript, nextReply,
		"the chief's tool object did not reach the worker restored in this session:\n%s", transcript)
	require.Contains(t, transcript, refused,
		"the container was used without asking for the secret it was built with:\n%s", transcript)
	require.Equal(t, 1, strings.Count(transcript, readMarker),
		"the restored chief read the secret unasked:\n%s", transcript)

	// The session's own client reads the secret: the session holds it now,
	// and the tool is called on the container the conversation kept.
	_, err = core.NewQuery(target).Secret("env://VAULT_TOKEN").Plaintext(phaseCtx)
	require.NoError(t, err)
	_, reply, err = chief.sendAndWait(phaseCtx, t, vaultPrompt)
	require.NoError(t, err)
	require.Equal(t, vaultReply, reply)
	transcript, _ = chief.snapshot(phaseCtx, t)
	require.Equal(t, 2, strings.Count(transcript, readMarker),
		"the container did not work once the session held its secret:\n%s", transcript)
	require.Equal(t, nonce, nonceOf(phaseCtx, chief), "going on replaced the workspace the chief left")
	require.NoError(t, target.Close())
}
