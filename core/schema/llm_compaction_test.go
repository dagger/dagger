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
	"github.com/dagger/dagger/engine"
	"github.com/stretchr/testify/require"
)

const handoffGuidance = "Keep attempted fixes and exact failing tests"

func compactionSeed() []dagql.Selector {
	return []dagql.Selector{
		{Field: "llm", Args: []dagql.NamedInput{{Name: "model", Value: dagql.Opt(dagql.String("claude-sonnet-4-5"))}}},
		{Field: "withSystemPrompt", Args: []dagql.NamedInput{{Name: "prompt", Value: dagql.String("permanent instructions")}}},
		{Field: "withCompactionInstructions", Args: []dagql.NamedInput{{Name: "instructions", Value: dagql.String(handoffGuidance)}}},
		{Field: "withAutoCompaction", Args: []dagql.NamedInput{{Name: "enabled", Value: dagql.Boolean(true)}, {Name: "threshold", Value: dagql.Opt(dagql.Int(1000))}}},
	}
}

// Speak the Anthropic streaming protocol so assertions cover the actual wire
// request (including tools), not the engine's candidate context or telemetry.
func compactionReply(w http.ResponseWriter, text, toolID string) {
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-4-5\",\"content\":[],\"usage\":{\"input_tokens\":998,\"output_tokens\":0}}}\n\n")
	reason := "end_turn"
	if toolID != "" {
		reason = "tool_use"
		fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"name\":\"ListServices\",\"id\":%q,\"input\":{}}}\n\n", toolID)
	} else {
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n", text)
	}
	fmt.Fprintf(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":%q},\"usage\":{\"output_tokens\":1}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", reason)
}

func compactionProvider(t *testing.T, respond func(int, http.ResponseWriter, *http.Request)) (*engine.LLMConfig, *llmAuthSecrets, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		mu.Lock()
		requests = append(requests, string(body))
		n := len(requests)
		mu.Unlock()
		respond(n, w, r)
	}))
	t.Cleanup(server.Close)
	config := &engine.LLMConfig{Providers: map[string]*engine.LLMProviderConfig{
		"anthropic": {APIKey: "env://ANTHROPIC_API_KEY", BaseURL: server.URL},
	}}
	return config, &llmAuthSecrets{vars: map[string]string{"env://ANTHROPIC_API_KEY": "key"}}, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), requests...)
	}
}

func TestLLMCompaction(t *testing.T) {
	for _, tc := range []struct {
		name      string
		threshold int
		operation string
		wantPass  bool
	}{
		{"at", 1000, "step", true},
		{"below", 1001, "loop", false},
		{"disabled", 1000, "loop", false},
		{"manual", 1001, "compact", true},
		{"failure", 1000, "step", true},
		{"nonshrinking", 1000, "loop", true},
		{"unexpected tool", 1000, "loop", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config, env, requests := compactionProvider(t, func(n int, w http.ResponseWriter, _ *http.Request) {
				if n == 2 && tc.wantPass {
					switch tc.name {
					case "failure":
						http.Error(w, "failed handoff", http.StatusBadRequest)
					case "nonshrinking":
						compactionReply(w, strings.Repeat("x", 5000), "")
					case "unexpected tool":
						compactionReply(w, "", "must-not-run")
					default:
						compactionReply(w, "handoff", "")
					}
					return
				}
				compactionReply(w, "answer", "")
			})
			ctx, dag, server := newLiveLLMMetadataTest(t, false, config, env)
			var base, pending, result dagql.ObjectResult[*core.LLM]
			prompt := func(text string) dagql.Selector {
				return dagql.Selector{Field: "withPrompt", Args: []dagql.NamedInput{{Name: "prompt", Value: dagql.String(text)}}}
			}
			require.NoError(t, dag.Select(ctx, dag.Root(), &base, append(compactionSeed(), prompt("earlier request 123"), dagql.Selector{Field: "step"})...))
			// 999 provider tokens plus one new token, independent of spend.
			require.NoError(t, dag.Select(ctx, base, &pending, dagql.Selector{Field: "withAutoCompaction", Args: []dagql.NamedInput{
				{Name: "enabled", Value: dagql.Boolean(tc.name != "disabled")}, {Name: "threshold", Value: dagql.Opt(dagql.Int(tc.threshold))},
			}}, prompt("p9q7")))
			err := dag.Select(ctx, pending, &result, dagql.Selector{Field: tc.operation})
			wire := requests()
			require.Zero(t, server.serviceLookups.Load())
			if tc.name == "failure" {
				require.ErrorContains(t, err, "auto-compact")
				require.Len(t, wire, 2)
				require.True(t, pending.Self().HasPending())
				require.Contains(t, pending.Self().Transcript(), "earlier request 123")
				return
			}
			require.NoError(t, err)
			if tc.wantPass {
				require.Contains(t, wire[1], handoffGuidance)
				require.Contains(t, wire[1], "CONTEXT CHECKPOINT COMPACTION")
				require.NotContains(t, wire[1], `"tools"`)
			}
			if tc.operation == "compact" {
				require.Len(t, wire, 2)
				require.True(t, result.Self().HasPending())
				require.Equal(t, "p9q7", result.Self().Messages[2].TextContent())
				recipe, err := result.RecipeID(ctx)
				require.NoError(t, err)
				require.Equal(t, "withCompaction", recipe.Field())
			} else {
				count := 2
				if tc.wantPass {
					count++
				}
				require.Len(t, wire, count)
				last := wire[count-1]
				require.NotContains(t, last, handoffGuidance)
				require.Equal(t, 1, strings.Count(last, "p9q7"))
				if tc.name == "at" {
					require.Contains(t, last, "handoff")
					require.NotContains(t, last, "earlier request 123")
				} else {
					require.Contains(t, last, "earlier request 123")
				}
			}
			usage, err := result.Self().TokenUsage(ctx, dag)
			require.NoError(t, err)
			require.EqualValues(t, len(wire)*999, usage.TotalTokens)
		})
	}
}

type compactionAgentServer struct {
	*agentEditSchemaServer
	calls atomic.Int64
}

func (s *compactionAgentServer) Services(context.Context) (*core.Services, error) {
	s.calls.Add(1)
	return core.NewServices(), nil
}

func TestAgentAutoCompaction(t *testing.T) {
	interrupted := make(chan struct{})
	config, env, requests := compactionProvider(t, func(n int, w http.ResponseWriter, r *http.Request) {
		switch n {
		case 1, 2, 5:
			compactionReply(w, "", fmt.Sprintf("tool-%d", n))
		case 3:
			close(interrupted)
			select {
			case <-r.Context().Done():
			case <-time.After(10 * time.Second):
				t.Error("summary not canceled")
			}
		case 4, 6:
			compactionReply(w, fmt.Sprintf("handoff-%d", n), "")
		case 7:
			compactionReply(w, "done", "")
		default:
			http.Error(w, "unexpected extra request", http.StatusBadRequest)
		}
	})
	cache, err := dagql.NewCache(t.Context(), "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.Close(context.Background())) })
	ctx, srv, agents := agentIdentitySession(t, cache, "auto-compaction")
	query, err := core.CurrentQuery(ctx)
	require.NoError(t, err)
	old := query.Server.(*agentIdentityTestServer)
	old.mainClient.LLMConfig = config
	server := &compactionAgentServer{agentEditSchemaServer: &agentEditSchemaServer{agentIdentityTestServer: old, conn: newLLMAuthAttachable(t, env)}}
	query.Server = server
	var base dagql.ObjectResult[*core.LLM]
	require.NoError(t, srv.Select(ctx, srv.Root(), &base, compactionSeed()...))
	agent, err := spawnIdentityAgent(ctx, srv, base)
	require.NoError(t, err)
	rt, err := agents.Require(ctx, agent)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	message, err := agents.Send(ctx, agent, "original user request", "")
	require.NoError(t, err)
	select {
	case <-interrupted:
	case <-ctx.Done():
		t.Fatalf("summary did not start: %s (%d requests)", rt.State(), len(requests()))
	}
	require.NoError(t, rt.Interrupt())
	require.Eventually(t, func() bool { return rt.State() == core.AgentStatePaused }, 5*time.Second, time.Millisecond)
	require.NoError(t, rt.Resume(ctx))
	reply, err := agents.MessageResponse(ctx, message)
	require.NoError(t, err)
	require.Equal(t, "done", reply)
	require.EqualValues(t, 3, server.calls.Load(), "each action ran once despite interruption")

	// First observation, after two handoffs inside one turn.
	var full, active dagql.Array[*core.LLMMessage]
	require.NoError(t, srv.Select(ctx, agent, &full, dagql.Selector{Field: "messages", Args: []dagql.NamedInput{{Name: "includeCompacted", Value: dagql.Boolean(true)}}}))
	require.NoError(t, srv.Select(ctx, agent, &active, dagql.Selector{Field: "messages"}))
	var record []string
	for _, msg := range full {
		switch {
		case msg.IsToolResult():
			require.False(t, msg.ToolResultErrored())
			record = append(record, "result "+msg.ToolResultCallID())
		case len(msg.ToolCalls()) > 0:
			record = append(record, msg.ToolCalls()[0].CallID)
		default:
			record = append(record, msg.TextContent())
		}
	}
	require.Equal(t, []string{"permanent instructions", "original user request", "tool-1", "result tool-1", "tool-2", "result tool-2", "handoff-4", "tool-5", "result tool-5", "handoff-6", "done"}, record)
	require.Len(t, active, 6)
	require.Equal(t, core.LLMMessageRoleSummary, active[1].Role)
	require.Equal(t, "handoff-6", active[1].TextContent())
	var usage dagql.ObjectResult[*core.LLMTokenUsage]
	require.NoError(t, srv.Select(ctx, agent, &usage, dagql.Selector{Field: "tokenUsage"}))
	require.EqualValues(t, 6*999, usage.Self().TotalTokens)
	wire := requests()
	require.Len(t, wire, 7)
	for _, i := range []int{2, 3, 5} {
		require.Contains(t, wire[i], handoffGuidance)
		require.Contains(t, wire[i], "CONTEXT CHECKPOINT COMPACTION")
		require.NotContains(t, wire[i], `"tools"`)
		require.Contains(t, wire[i], `"max_tokens":4096`)
	}
	require.Contains(t, wire[5], "handoff-4")
	last := wire[6]
	for _, text := range []string{"original user request", "permanent instructions", "handoff-6", `"id":"tool-5"`, `"tool_use_id":"tool-5"`} {
		require.Equal(t, 1, strings.Count(last, text), text)
	}
	for _, text := range []string{"tool-1", "tool-2", "handoff-4", handoffGuidance} {
		require.NotContains(t, last, text)
	}
}
