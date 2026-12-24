package schema

import (
	"context"
	"encoding/base64"
	"testing"
	"time"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/stretchr/testify/require"
)

// panickingServicesServer makes the ListServices builtin panic in its own Go
// code, beneath no GraphQL resolver.
type panickingServicesServer struct {
	*agentIdentityTestServer
}

func (panickingServicesServer) Services(context.Context) (*core.Services, error) {
	panic("services are broken")
}

func (s panickingServicesServer) NonModuleParentClientMetadata(context.Context) (*engine.ClientMetadata, error) {
	return s.mainClient, nil
}

// An agent's loop runs on a goroutine of its own, where nothing recovers a
// panic: one in a tool must become that call's result, for the agent's next
// step to read, rather than end the process.
func TestAgentContinuesAfterToolPanic(t *testing.T) {
	cache, err := dagql.NewCache(t.Context(), "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.Close(context.Background())) })
	ctx, srv, agents := agentIdentitySession(t, cache, "tool-panic-session")
	query := srv.Root().Unwrap().(*core.Query)
	query.Server = panickingServicesServer{query.Server.(*agentIdentityTestServer)}

	const panicked = `tool "ListServices" panicked: services are broken`
	recording := `[
		{"role": "USER", "content": [{"kind": "TEXT", "text": "list services"}]},
		{"role": "ASSISTANT", "content": [{"kind": "TOOL_CALL", "callId": "call_1", "toolName": "ListServices", "arguments": "{}"}]},
		{"role": "USER", "content": [{"kind": "TOOL_RESULT", "callId": "call_1", "errored": true}]},
		{"role": "ASSISTANT", "content": [{"kind": "TEXT", "text": "carrying on without them"}]}
	]`
	var seed dagql.ObjectResult[*core.LLM]
	require.NoError(t, srv.Select(ctx, srv.Root(), &seed, dagql.Selector{Field: "llm", Args: []dagql.NamedInput{
		{Name: "model", Value: dagql.Opt(dagql.NewString("recording/" + base64.StdEncoding.EncodeToString([]byte(recording))))},
	}}))
	agent, err := spawnIdentityAgent(ctx, srv, seed, dagql.NamedInput{Name: "name", Value: dagql.Opt(dagql.NewString("worker"))})
	require.NoError(t, err)

	msg, err := agents.Send(ctx, agent, "list services", "")
	require.NoError(t, err)
	awaitCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	reply, err := agents.MessageResponse(awaitCtx, msg)
	require.NoError(t, err)
	require.Equal(t, "carrying on without them", reply)

	rt, err := agents.Require(ctx, agent)
	require.NoError(t, err)
	require.Equal(t, core.AgentStateIdle, rt.State())
	var snapshot dagql.ObjectResult[*core.LLM]
	require.NoError(t, srv.Select(ctx, agent, &snapshot, dagql.Selector{Field: "snapshot"}))
	msgs := snapshot.Self().Messages
	require.Len(t, msgs, 4)
	require.Len(t, msgs[2].Content, 1)
	result := msgs[2].Content[0]
	require.Equal(t, core.LLMContentToolResult, result.Kind)
	require.Equal(t, "call_1", result.CallID)
	require.True(t, result.Errored)
	require.Equal(t, panicked, result.Text)
}
