package schema

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/stretchr/testify/require"
)

// passiveProvider is a fake Anthropic endpoint for the passive-send tests. It
// holds the first model call until released, so a test can act while the
// agent's step is provably in flight, answers each call with the scripted
// response for its ordinal, and records every request body.
type passiveProvider struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
	count   atomic.Int64

	mu     sync.Mutex
	bodies []string
}

func (p *passiveProvider) requests() int64 { return p.count.Load() }

func (p *passiveProvider) body(i int) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.bodies[i]
}

func (p *passiveProvider) unblock() { p.once.Do(func() { close(p.release) }) }

func anthropicText(n int64, text string) string {
	return fmt.Sprintf("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_%d\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-4-5\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n", n) +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		fmt.Sprintf("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n", text) +
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
}

// anthropicToolUse answers with a single tool call. The tool does not exist,
// so the loop records an errored tool result: input pending for another step.
func anthropicToolUse(n int64) string {
	return fmt.Sprintf("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_%d\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-4-5\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n", n) +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"no_such_tool\",\"input\":{}}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{}\"}}\n\n" +
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":1}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
}

// passiveSession is an agent session whose loop talks to a passiveProvider
// scripted with one response per model call.
func passiveSession(t *testing.T, cache *dagql.Cache, index *core.AgentIndex, name string, script ...func(int64) string) (context.Context, *dagql.Server, *core.AgentRuntimes, *passiveProvider) {
	t.Helper()
	ctx, srv, agents := agentIdentitySessionWithIndex(t, cache, name, index)
	query, err := core.CurrentQuery(ctx)
	require.NoError(t, err)
	old := query.Server.(*agentIdentityTestServer)
	env := &llmAuthSecrets{vars: map[string]string{"env://ANTHROPIC_API_KEY": "key"}}
	query.Server = &agentEditSchemaServer{agentIdentityTestServer: old, conn: newLLMAuthAttachable(t, env)}

	p := &passiveProvider{started: make(chan struct{}), release: make(chan struct{})}
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		p.mu.Lock()
		p.bodies = append(p.bodies, string(body))
		p.mu.Unlock()
		n := p.count.Add(1)
		if n == 1 {
			close(p.started)
			select {
			case <-p.release:
			case <-r.Context().Done():
				return
			}
		}
		if int(n) > len(script) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"unexpected extra model call"}}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(script[n-1](n)))
	}))
	t.Cleanup(func() { p.unblock(); provider.Close() })
	old.mainClient.LLMConfig = &engine.LLMConfig{Providers: map[string]*engine.LLMProviderConfig{
		"anthropic": {APIKey: "env://ANTHROPIC_API_KEY", BaseURL: provider.URL},
	}}
	return ctx, srv, agents, p
}

func passiveSpawn(t *testing.T, ctx context.Context, srv *dagql.Server) dagql.ObjectResult[*core.Agent] {
	t.Helper()
	var base dagql.ObjectResult[*core.LLM]
	require.NoError(t, srv.Select(ctx, srv.Root(), &base,
		dagql.Selector{Field: "llm", Args: []dagql.NamedInput{{Name: "model", Value: dagql.Opt(dagql.String("claude-sonnet-4-5"))}}}))
	agent, err := spawnIdentityAgent(ctx, srv, base, dagql.NamedInput{Name: "name", Value: dagql.Opt(dagql.String("worker"))})
	require.NoError(t, err)
	return agent
}

// sendPassive drives Agent.send(passive: true) through the schema and loads
// the pinned message handle.
func sendPassive(t *testing.T, ctx context.Context, srv *dagql.Server, agent dagql.ObjectResult[*core.Agent], text string) dagql.ObjectResult[*core.AgentMessage] {
	t.Helper()
	var id core.AgentMessageID
	require.NoError(t, srv.Select(ctx, agent, &id, dagql.Selector{
		Field: "send",
		Args: []dagql.NamedInput{
			{Name: "message", Value: dagql.String(text)},
			{Name: "passive", Value: dagql.Opt(dagql.Boolean(true))},
		},
	}))
	msg, err := id.Load(ctx, srv)
	require.NoError(t, err)
	return msg
}

func readDelivery(t *testing.T, ctx context.Context, srv *dagql.Server, msg dagql.ObjectResult[*core.AgentMessage]) core.AgentMessageDelivery {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var delivery core.AgentMessageDelivery
	require.NoError(t, srv.Select(ctx, msg, &delivery, dagql.Selector{Field: "delivery"}))
	return delivery
}

func readResponse(ctx context.Context, srv *dagql.Server, msg dagql.ObjectResult[*core.AgentMessage]) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var reply string
	err := srv.Select(ctx, msg, &reply, dagql.Selector{Field: "response"})
	return reply, err
}

func waitStarted(t *testing.T, p *passiveProvider) {
	t.Helper()
	select {
	case <-p.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the model call never started")
	}
}

// TestAgentPassiveSendView gates passive sends on v1.0.1: older views keep
// the API they were released with, argument, enum and descriptions alike.
func TestAgentPassiveSendView(t *testing.T) {
	for _, view := range []call.View{"v1.0.0-beta.33", "v1.0.0-beta.34", "v1.0.0", "v1.0.1"} {
		available := view == "v1.0.1"
		_, srv := newNestingTestServer(t, view)
		schema := srv.SchemaForView(view)
		send := schema.Types["Agent"].Fields.ForName("send")
		require.NotNil(t, send)
		require.Equal(t, available, send.Arguments.ForName("passive") != nil, "%s Agent.send(passive:)", view)
		require.Equal(t, available, schema.Types["AgentMessageDelivery"].EnumValues.ForName("EXPIRED") != nil, "%s EXPIRED", view)
		delivery := schema.Types["AgentMessage"].Fields.ForName("delivery")
		require.NotNil(t, delivery)
		require.Equal(t, available, strings.Contains(delivery.Description, "EXPIRED"), "%s AgentMessage.delivery description", view)
	}
}

// TestAgentPassiveSendFinalStep sends passively while the agent's final model
// call (a plain reply, no tool calls) is in flight: the turn must settle IDLE
// with no extra model call, and the message must expire undelivered. Later
// passive sends to the idle and stopped agent must not wake or relaunch it.
func TestAgentPassiveSendFinalStep(t *testing.T) {
	cache, err := dagql.NewCache(t.Context(), "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.Close(context.Background())) })
	ctx, srv, agents, p := passiveSession(t, cache, nil, "passive-final",
		func(n int64) string { return anthropicText(n, "final reply") })
	agent := passiveSpawn(t, ctx, srv)
	rt, err := agents.Require(ctx, agent)
	require.NoError(t, err)

	opener, err := agents.Send(ctx, agent, "do the thing", "")
	require.NoError(t, err)
	waitStarted(t, p)
	require.Equal(t, core.AgentStateRunning, rt.State())

	msg := sendPassive(t, ctx, srv, agent, "owner context during the final step")
	require.Equal(t, core.AgentStateRunning, rt.State())
	p.unblock()

	reply, err := agents.MessageResponse(ctx, opener)
	require.NoError(t, err)
	require.Equal(t, "final reply", reply)
	require.Equal(t, core.AgentMessageExpired, readDelivery(t, ctx, srv, msg))
	_, err = readResponse(ctx, srv, msg)
	require.ErrorContains(t, err, "the turn settled without another model step")
	state, err := rt.WaitSettled(ctx)
	require.NoError(t, err)
	require.Equal(t, core.AgentStateIdle, state)
	require.EqualValues(t, 1, p.requests(), "the passive message must not force an extra model step")
	require.NotContains(t, rt.Snapshot().Self().Transcript(false), "owner context")

	// Idle: expires at once, never opens a turn.
	idle := sendPassive(t, ctx, srv, agent, "owner context while idle")
	require.Equal(t, core.AgentMessageExpired, readDelivery(t, ctx, srv, idle))
	require.Equal(t, core.AgentStateIdle, rt.State())

	// Stopped: expires at once, never relaunches.
	require.NoError(t, rt.Stop(ctx, false, nil, core.AgentStopExplicit))
	stopped := sendPassive(t, ctx, srv, agent, "owner context while stopped")
	require.Equal(t, core.AgentMessageExpired, readDelivery(t, ctx, srv, stopped))
	require.Equal(t, core.AgentStateStopped, rt.State())

	// Bounded observation: nothing woke behind the test's back.
	time.Sleep(200 * time.Millisecond)
	require.EqualValues(t, 1, p.requests())
	require.Equal(t, core.AgentStateStopped, rt.State())
	require.NotContains(t, rt.Snapshot().Self().Transcript(false), "owner context")
}

// TestAgentPassiveSendFailingStep holds a passive message through a model
// call that fails the loop: the FAILED tombstone keeps wake-bearing mail
// QUEUED for a retry, but the passive message expires.
func TestAgentPassiveSendFailingStep(t *testing.T) {
	cache, err := dagql.NewCache(t.Context(), "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.Close(context.Background())) })
	// No scripted responses: the held first call answers with an error.
	ctx, srv, agents, p := passiveSession(t, cache, nil, "passive-failing")
	agent := passiveSpawn(t, ctx, srv)
	rt, err := agents.Require(ctx, agent)
	require.NoError(t, err)

	_, err = agents.Send(ctx, agent, "do the thing", "")
	require.NoError(t, err)
	waitStarted(t, p)
	msg := sendPassive(t, ctx, srv, agent, "owner context before the failure")
	p.unblock()

	require.Equal(t, core.AgentMessageExpired, readDelivery(t, ctx, srv, msg))
	_, err = readResponse(ctx, srv, msg)
	require.ErrorContains(t, err, "the agent failed")
	state, err := rt.WaitSettled(ctx)
	require.NoError(t, err)
	require.Equal(t, core.AgentStateFailed, state)
	require.EqualValues(t, 1, p.requests())
}

// TestAgentPassiveSendJoinsToolStep sends passively, from another session
// through Query.agent(handle:), while a step that ends in a tool call is in
// flight: the tool result makes the loop step again anyway, and the passive
// message must join exactly that step, reporting STEERED and the turn's reply.
func TestAgentPassiveSendJoinsToolStep(t *testing.T) {
	cache, err := dagql.NewCache(t.Context(), "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.Close(context.Background())) })
	index := core.NewAgentIndex()
	ctxA, srvA, agentsA, p := passiveSession(t, cache, index, "passive-owner",
		anthropicToolUse,
		func(n int64) string { return anthropicText(n, "done with context") })
	ctxB, srvB, _ := agentIdentitySessionWithIndex(t, cache, "passive-caller", index)
	agent := passiveSpawn(t, ctxA, srvA)
	rt, err := agentsA.Require(ctxA, agent)
	require.NoError(t, err)

	var remote dagql.ObjectResult[*core.Agent]
	require.NoError(t, srvB.Select(ctxB, srvB.Root(), &remote, dagql.Selector{
		Field: "agent",
		Args:  []dagql.NamedInput{{Name: "handle", Value: dagql.String(agent.Self().Handle)}},
	}))

	// Before any turn, the remote passive send expires and starts nothing.
	early := sendPassive(t, ctxB, srvB, remote, "owner context before start")
	require.Equal(t, core.AgentMessageExpired, readDelivery(t, ctxB, srvB, early))
	require.Equal(t, core.AgentStateIdle, rt.State())
	require.Zero(t, p.requests())

	opener, err := agentsA.Send(ctxA, agent, "use a tool", "")
	require.NoError(t, err)
	waitStarted(t, p)
	msg := sendPassive(t, ctxB, srvB, remote, "owner context mid-turn")
	p.unblock()

	require.Equal(t, core.AgentMessageSteered, readDelivery(t, ctxB, srvB, msg))
	reply, err := readResponse(ctxB, srvB, msg)
	require.NoError(t, err)
	require.Equal(t, "done with context", reply)
	reply, err = agentsA.MessageResponse(ctxA, opener)
	require.NoError(t, err)
	require.Equal(t, "done with context", reply)
	state, err := rt.WaitSettled(ctxA)
	require.NoError(t, err)
	require.Equal(t, core.AgentStateIdle, state)
	require.EqualValues(t, 2, p.requests(), "the passive message rides the step the tool result takes anyway")
	require.NotContains(t, p.body(0), "owner context mid-turn")
	require.Contains(t, p.body(1), "owner context mid-turn", "the passive message is in the next model call's context")
	require.NotContains(t, p.body(1), "owner context before start")
	transcript := rt.Snapshot().Self().Transcript(false)
	require.Equal(t, 1, strings.Count(transcript, "owner context mid-turn"))
}
