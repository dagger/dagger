package schema

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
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
		{Field: "llm", Args: []dagql.NamedInput{{Name: "model", Value: dagql.Opt(dagql.String("claude-sonnet-4-6"))}}},
		{Field: "withSystemPrompt", Args: []dagql.NamedInput{{Name: "prompt", Value: dagql.String("permanent instructions")}}},
		{Field: "withCompactionInstructions", Args: []dagql.NamedInput{{Name: "instructions", Value: dagql.String(handoffGuidance)}}},
		thresholdSelector(1000),
	}
}

func thresholdSelector(tokens int) dagql.Selector {
	return dagql.Selector{Field: "withAutoCompactionThreshold", Args: []dagql.NamedInput{{Name: "tokens", Value: dagql.Int(tokens)}}}
}

func autoCompactionSelector(enabled bool) dagql.Selector {
	if enabled {
		return dagql.Selector{Field: "withAutoCompaction"}
	}
	return dagql.Selector{Field: "withoutAutoCompaction"}
}

// Speak the Anthropic streaming protocol so assertions cover the actual wire
// request (including tools), not the engine's candidate context or telemetry.
func compactionReply(w http.ResponseWriter, text, toolID string) {
	providerReply{text: text, toolID: toolID, input: 998, output: 1}.write(w)
}

type providerReply struct {
	text, toolID  string
	input, output int
	stop          string
}

func (r providerReply) write(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-4-6\",\"content\":[],\"usage\":{\"input_tokens\":%d,\"output_tokens\":0}}}\n\n", r.input)
	reason, lastBlock := "end_turn", 0
	if r.toolID != "" {
		reason, lastBlock = "tool_use", 1
		// A real stretch of work for the handoff to shrink, independent of
		// request overhead reported by the provider.
		fmt.Fprintf(w, `event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":%q}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","name":"ListServices","id":%q,"input":{}}}

`, strings.Repeat("progress ", 40), r.toolID)
	} else {
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n", r.text)
	}
	if r.stop != "" {
		reason = r.stop
	}
	fmt.Fprintf(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":%d}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":%q},\"usage\":{\"output_tokens\":%d}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", lastBlock, reason, r.output)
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

func TestCompactionThresholdFollowsModel(t *testing.T) {
	ctx, dag, _ := newLiveLLMMetadataTest(t, false, &engine.LLMConfig{Providers: map[string]*engine.LLMProviderConfig{
		"anthropic": {APIKey: "env://ANTHROPIC_API_KEY"},
	}}, &llmAuthSecrets{})
	var base, switched dagql.ObjectResult[*core.LLM]
	require.NoError(t, dag.Select(ctx, dag.Root(), &base, compactionSeed()[0]))
	read := func(llm dagql.ObjectResult[*core.LLM], sels ...dagql.Selector) (threshold dagql.Nullable[dagql.Int]) {
		t.Helper()
		require.NoError(t, dag.Select(ctx, llm, &threshold, append(sels, dagql.Selector{Field: "autoCompactionThreshold"})...))
		return threshold
	}
	known := read(base)
	require.True(t, known.Valid)
	require.Equal(t, known, read(base, autoCompactionSelector(false)), "the threshold doesn't depend on the toggle")
	require.NoError(t, dag.Select(ctx, base, &switched, dagql.Selector{Field: "withModel", Args: []dagql.NamedInput{
		{Name: "model", Value: dagql.String("claude-not-in-catalog")},
	}}))
	require.False(t, read(switched).Valid, "an unknown window has no default threshold")
	custom := dagql.NonNull(dagql.Int(1000))
	require.Equal(t, custom, read(switched, thresholdSelector(1000)))
	require.Equal(t, custom, read(switched, thresholdSelector(1000), autoCompactionSelector(false)))
	require.False(t, read(switched, thresholdSelector(1000), dagql.Selector{Field: "withoutAutoCompactionThreshold"}).Valid)
	require.Equal(t, known, read(switched, dagql.Selector{Field: "withModel", Args: []dagql.NamedInput{
		{Name: "model", Value: dagql.String("claude-sonnet-4-6")},
	}}))
}

func TestCompactionProtectsOversizedPendingInput(t *testing.T) {
	config, env, requests := compactionProvider(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "should not send oversized input", http.StatusBadRequest)
	})
	ctx, dag, _ := newLiveLLMMetadataTest(t, false, config, env)
	var base dagql.ObjectResult[*core.LLM]
	require.NoError(t, dag.Select(ctx, dag.Root(), &base, compactionSeed()[0]))
	ep, err := base.Self().Route(ctx)
	require.NoError(t, err)
	huge := strings.Repeat("X", int(ep.ContextWindow)*4)
	call, err := (dagql.InputObject[core.LLMContentBlockInput]{}).Decoder().DecodeInput(map[string]any{
		"kind": "TOOL_CALL", "toolName": "ListServices", "callId": "one", "arguments": "{}",
	})
	require.NoError(t, err)
	content := dagql.ArrayInput[dagql.InputObject[core.LLMContentBlockInput]]{call.(dagql.InputObject[core.LLMContentBlockInput])}
	var pending dagql.ObjectResult[*core.LLM]
	require.NoError(t, dag.Select(ctx, base, &pending,
		dagql.Selector{Field: "withPrompt", Args: []dagql.NamedInput{{Name: "prompt", Value: dagql.String("still needed")}}},
		dagql.Selector{Field: "withResponse", Args: []dagql.NamedInput{{Name: "content", Value: content}}},
		dagql.Selector{Field: "withToolResult", Args: []dagql.NamedInput{
			{Name: "callId", Value: dagql.String("one")},
			{Name: "content", Value: dagql.String(huge)},
			{Name: "errored", Value: dagql.Boolean(false)},
		}}))
	// The entire batch is protected: no inference, retry or partial
	// truncation can make an irreducible pending result safe to send.
	kept, err := pending.Self().Step(ctx, pending, 0)
	require.ErrorContains(t, err, "reduce pending input")
	require.Empty(t, requests())
	require.Equal(t, huge, kept.Self().Messages[2].ToolResultContent())
}

func TestCompactionReplayAcrossImageLimits(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, image.NewGray(image.Rect(0, 0, 1920, 1080))))
	content := func(blocks ...any) dagql.Selector {
		input, err := (dagql.ArrayInput[dagql.InputObject[core.LLMContentBlockInput]]{}).Decoder().DecodeInput(blocks)
		require.NoError(t, err)
		return dagql.Selector{Field: "withContent", Args: []dagql.NamedInput{{Name: "content", Value: input}}}
	}
	answer := func(text string) dagql.Selector {
		sel := content(map[string]any{"kind": "TEXT", "text": text})
		sel.Field = "withResponse"
		return sel
	}
	shot := map[string]any{"kind": "IMAGE", "mimeType": "image/png", "data": dagql.Bytes(buf.Bytes())}
	// Models take images of different sizes, so a replay under another default
	// refits the screenshots. That must not change what was retired. Recipes
	// may have recorded an older boundary, which kept the last exchange.
	const sonnet, opus = "claude-sonnet-4-6", "claude-opus-4-7"
	for from, to := range map[string]string{sonnet: opus, opus: sonnet} {
		for op, active := range map[string]int{"withCompactionSummary": 1, "pinned withCompactionSummary": 3, "compact": 1} {
			t.Run(from+"/"+op, func(t *testing.T) {
				config, env, requests := compactionProvider(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
					compactionReply(w, "handoff", "")
				})
				config.DefaultProvider, config.DefaultModel = "anthropic", from
				ctx, dag, _ := newLiveLLMMetadataTest(t, false, config, env)
				compact := dagql.Selector{Field: "withCompactionSummary", Args: []dagql.NamedInput{{Name: "summary", Value: dagql.String("handoff")}}}
				switch op {
				case "compact":
					compact = dagql.Selector{Field: op}
				case "pinned withCompactionSummary":
					compact.Args = append(compact.Args, dagql.NamedInput{Name: "boundary", Value: dagql.Opt(dagql.Int(2))})
				}
				var result dagql.ObjectResult[*core.LLM]
				require.NoError(t, dag.Select(ctx, dag.Root(), &result, compactionSeed()[0],
					dagql.Selector{Field: "withModel", Args: []dagql.NamedInput{{Name: "model", Value: dagql.String("")}}},
					dagql.Selector{Field: "withPrompt", Args: []dagql.NamedInput{{Name: "prompt", Value: dagql.String("old")}}}, answer("done"),
					content(shot, shot, shot, shot, shot, shot), answer("recent"), compact))
				require.Len(t, result.Self().Messages, active)
				recipe, err := result.RecipeID(ctx)
				require.NoError(t, err)
				other := *config
				other.DefaultModel = to
				ctx, dag, _ = newLiveLLMMetadataTest(t, false, &other, env)
				loaded, err := dag.Load(ctx, recipe)
				require.NoError(t, err)
				restored := loaded.(dagql.ObjectResult[*core.LLM]).Self()
				require.Len(t, restored.MessageHistory(true), 5)
				require.Len(t, restored.Messages, active)
				require.Equal(t, "handoff", restored.Messages[0].TextContent())
				if active == 3 {
					require.Len(t, restored.Messages[1].Content, 6)
					require.Equal(t, "recent", restored.Messages[2].TextContent())
				}
				if op == "compact" {
					require.Len(t, requests(), 1)
					require.Contains(t, requests()[0], "recent")
					require.Equal(t, 6, strings.Count(requests()[0], `"type":"image"`))
				} else {
					require.Empty(t, requests())
				}
			})
		}
	}
}

func TestAutoCompactionRetiresScreenshots(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, image.NewGray(image.Rect(0, 0, 1000, 750))))
	blocks := func(block map[string]any) dagql.Input {
		input, err := (dagql.ArrayInput[dagql.InputObject[core.LLMContentBlockInput]]{}).Decoder().DecodeInput([]any{block})
		require.NoError(t, err)
		return input
	}
	shot := blocks(map[string]any{"kind": "IMAGE", "mimeType": "image/png", "data": dagql.Bytes(buf.Bytes())})
	for _, source := range []string{"prompt", "tool result"} {
		t.Run(source, func(t *testing.T) {
			config, env, requests := compactionProvider(t, func(n int, w http.ResponseWriter, _ *http.Request) {
				if n == 2 {
					compactionReply(w, "screenshot handoff", "")
					return
				}
				compactionReply(w, "ok", "")
			})
			ctx, dag, _ := newLiveLLMMetadataTest(t, false, config, env)
			chain := append(compactionSeed(), dagql.Selector{Field: "withPrompt", Args: []dagql.NamedInput{{Name: "prompt", Value: dagql.String("look")}}})
			if source == "prompt" {
				chain = append(chain, dagql.Selector{Field: "withContent", Args: []dagql.NamedInput{{Name: "content", Value: shot}}})
			} else {
				call := blocks(map[string]any{"kind": "TOOL_CALL", "toolName": "shot", "callId": "one", "arguments": "{}"})
				chain = append(chain,
					dagql.Selector{Field: "withResponse", Args: []dagql.NamedInput{{Name: "content", Value: call}}},
					dagql.Selector{Field: "withToolResult", Args: []dagql.NamedInput{
						{Name: "callId", Value: dagql.String("one")}, {Name: "content", Value: dagql.String("image")},
						{Name: "errored", Value: dagql.Boolean(false)}, {Name: "blocks", Value: shot},
					}})
			}
			var result dagql.ObjectResult[*core.LLM]
			require.NoError(t, dag.Select(ctx, dag.Root(), &result, append(chain, dagql.Selector{Field: "step"},
				dagql.Selector{Field: "withPrompt", Args: []dagql.NamedInput{{Name: "prompt", Value: dagql.String("next")}}},
				dagql.Selector{Field: "step"})...))
			// The CLI gets the same weight for a top-level image or one
			// nested in a result, without querying the media bytes.
			index, want := 3, 737 // 732 visual tokens + projected image label
			if source == "tool result" {
				index, want = 4, 739 // plus result text and call ID
			}
			var weight int
			require.NoError(t, dag.Select(ctx, result, &weight,
				dagql.Selector{Field: "messages", Nth: index, Args: []dagql.NamedInput{{Name: "includeCompacted", Value: dagql.Boolean(true)}}},
				dagql.Selector{Field: "content", Nth: 1}, dagql.Selector{Field: "__estimatedTokens"}))
			require.Equal(t, want, weight)
			wire := requests()
			require.Len(t, wire, 3)
			require.Contains(t, wire[0], `"type":"image"`)
			require.Contains(t, wire[1], `"type":"image"`)
			require.Equal(t, core.LLMMessageRoleSummary, result.Self().Messages[1].Role)
			require.NotContains(t, wire[2], `"type":"image"`)
			require.Contains(t, wire[2], "screenshot handoff")
		})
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
		{"tool overhead", 1000, "step", true},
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
			earlier := "earlier request 123"
			if tc.name != "tool overhead" {
				earlier += strings.Repeat(" detail", 100)
			}
			require.NoError(t, dag.Select(ctx, dag.Root(), &base, append(compactionSeed(), prompt(earlier), dagql.Selector{Field: "step"})...))
			// 999 provider tokens plus one new token, independent of spend.
			require.NoError(t, dag.Select(ctx, base, &pending, autoCompactionSelector(tc.name != "disabled"), thresholdSelector(tc.threshold), prompt("p9q7")))
			err := dag.Select(ctx, pending, &result, dagql.Selector{Field: tc.operation})
			wire := requests()
			require.Zero(t, server.serviceLookups.Load())
			if tc.name == "failure" {
				require.ErrorContains(t, err, "auto-compact")
				require.Len(t, wire, 2)
				require.True(t, pending.Self().HasPending())
				require.Contains(t, pending.Self().Transcript(false), "earlier request 123")
				return
			}
			require.NoError(t, err)
			if tc.wantPass {
				temporary := requireForkOf(t, wire[0], wire[1])
				require.Contains(t, temporary, handoffGuidance)
				require.Contains(t, temporary, "CONTEXT CHECKPOINT COMPACTION")
			}
			if tc.operation == "compact" {
				require.Len(t, wire, 2)
				require.True(t, result.Self().HasPending())
				require.Equal(t, "p9q7", result.Self().Messages[2].TextContent())
				recipe, err := result.RecipeID(ctx)
				require.NoError(t, err)
				require.Equal(t, "withCompactionSummary", recipe.Field())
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
					require.NotEqual(t, core.LLMMessageRoleSummary, result.Self().Messages[1].Role)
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

func compactionSession(t *testing.T, config *engine.LLMConfig, env *llmAuthSecrets) (context.Context, *dagql.Server, *core.AgentRuntimes, *compactionAgentServer) {
	t.Helper()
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
	return ctx, srv, agents, server
}

func TestAgentReplyAfterCompactedTurn(t *testing.T) {
	for _, response := range []string{"", "new answer"} {
		t.Run("second reply: "+response, func(t *testing.T) {
			config, env, requests := compactionProvider(t, func(n int, w http.ResponseWriter, _ *http.Request) {
				switch n {
				case 1:
					compactionReply(w, "first answer", "")
				case 2:
					compactionReply(w, "handoff", "")
				case 3:
					compactionReply(w, response, "")
				default:
					http.Error(w, "unexpected request", http.StatusBadRequest)
				}
			})
			ctx, srv, agents, _ := compactionSession(t, config, env)
			var base dagql.ObjectResult[*core.LLM]
			require.NoError(t, srv.Select(ctx, srv.Root(), &base, compactionSeed()...))
			agent, err := spawnIdentityAgent(ctx, srv, base)
			require.NoError(t, err)
			send := func(prompt string) string {
				msg, err := agents.Send(ctx, agent, prompt, "")
				require.NoError(t, err)
				reply, err := agents.MessageResponse(ctx, msg)
				require.NoError(t, err)
				return reply
			}
			require.Equal(t, "first answer", send("first"))
			var id core.AgentID
			require.NoError(t, srv.Select(ctx, agent, &id, dagql.Selector{Field: "compact"}))
			// The reply was compacted away, not taken back.
			for _, path := range [][]dagql.Selector{{{Field: "lastReply"}}, {{Field: "snapshot"}, {Field: "lastReply"}}} {
				var last string
				require.NoError(t, srv.Select(ctx, agent, &last, path...))
				require.Equal(t, "first answer", last)
			}
			want := response
			if want == "" {
				want = "(no reply)"
			}
			require.Equal(t, want, send("second"))
			require.Len(t, requests(), 3)
		})
	}
}

func TestAgentCompactDuringFinalRequest(t *testing.T) {
	for _, outcome := range []string{"summary", "discard", "provider error"} {
		t.Run(outcome, func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			config, env, requests := compactionProvider(t, func(n int, w http.ResponseWriter, r *http.Request) {
				if n == 1 {
					close(started)
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
					compactionReply(w, "task reply", "")
					return
				}
				switch outcome {
				case "discard":
					compactionReply(w, "", "do-not-run")
				case "provider error":
					http.Error(w, "unavailable", http.StatusBadRequest)
				default:
					compactionReply(w, "handoff", "")
				}
			})
			ctx, srv, agents, server := compactionSession(t, config, env)
			ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			var base dagql.ObjectResult[*core.LLM]
			require.NoError(t, srv.Select(ctx, srv.Root(), &base, compactionSeed()...))
			agent, err := spawnIdentityAgent(ctx, srv, base)
			require.NoError(t, err)
			rt, err := agents.Require(ctx, agent)
			require.NoError(t, err)
			msg, err := agents.Send(ctx, agent, "task", "")
			require.NoError(t, err)
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("task request not started")
			}
			done := make(chan error, 1)
			go func() {
				var id core.AgentID
				done <- srv.Select(ctx, agent, &id, dagql.Selector{Field: "compact"})
			}()
			require.Eventually(t, func() bool {
				err := rt.Reseed(ctx, base)
				return err != nil && strings.Contains(err.Error(), "boundary")
			}, 5*time.Second, time.Millisecond)
			close(release)
			err = <-done
			wantTokens := 2 * 999
			switch outcome {
			case "discard":
				require.ErrorContains(t, err, "usable compaction summary")
			case "provider error":
				require.Error(t, err)
				wantTokens = 999
			default:
				require.NoError(t, err)
			}
			reply, err := agents.MessageResponse(ctx, msg)
			require.NoError(t, err)
			require.Equal(t, "task reply", reply)
			var usage dagql.ObjectResult[*core.LLMTokenUsage]
			require.NoError(t, srv.Select(ctx, agent, &usage, dagql.Selector{Field: "tokenUsage"}))
			require.EqualValues(t, wantTokens, usage.Self().TotalTokens)
			require.Zero(t, server.calls.Load())
			require.Len(t, requests(), 2)
			var transcript string
			require.NoError(t, srv.Select(ctx, agent, &transcript, dagql.Selector{Field: "transcript"}))
			if outcome == "summary" {
				require.Equal(t, "[Summary]: handoff", transcript)
			} else {
				require.Contains(t, transcript, "task reply")
			}
		})
	}
}

func TestAgentAutoCompaction(t *testing.T) {
	interrupted := make(chan struct{})
	config, env, requests := compactionProvider(t, func(n int, w http.ResponseWriter, r *http.Request) {
		switch n {
		case 1, 2:
			compactionReply(w, "", fmt.Sprintf("tool-%d", n))
		case 5:
			// Enough growth over the 998 tokens the first handoff left.
			providerReply{toolID: "tool-5", input: 998, output: 300}.write(w)
		case 3:
			close(interrupted)
			select {
			case <-r.Context().Done():
			case <-time.After(10 * time.Second):
				t.Error("summary not canceled")
			}
		case 4, 6, 8:
			compactionReply(w, fmt.Sprintf("handoff-%d", n), "")
		case 7:
			compactionReply(w, "done", "")
		default:
			http.Error(w, "unexpected extra request", http.StatusBadRequest)
		}
	})
	ctx, srv, agents, server := compactionSession(t, config, env)
	var base dagql.ObjectResult[*core.LLM]
	const branchGuidance = "Keep the current branch"
	require.NoError(t, srv.Select(ctx, srv.Root(), &base, append(compactionSeed(), dagql.Selector{
		Field: "withCompactionInstructions", Args: []dagql.NamedInput{{Name: "instructions", Value: dagql.String(branchGuidance)}},
	})...))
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
	// The transcripts tell the same two stories, in the same orders.
	for includeCompacted, story := range map[bool]string{
		true:  "User Assistant Tool Assistant Tool Summary Assistant Tool Summary Assistant",
		false: "Summary User Assistant Tool Assistant",
	} {
		var transcript string
		require.NoError(t, srv.Select(ctx, agent, &transcript, dagql.Selector{Field: "transcript", Args: []dagql.NamedInput{{Name: "includeCompacted", Value: dagql.Boolean(includeCompacted)}}}))
		var got []string
		for _, line := range strings.Split(transcript, "\n") {
			// A reply's text and its tool calls are separate lines.
			if label, ok := strings.CutPrefix(line, "["); ok && !strings.HasPrefix(label, "Assistant tool calls]") {
				got = append(got, strings.FieldsFunc(label, func(r rune) bool { return r == ' ' || r == ']' })[0])
			}
		}
		require.Equal(t, story, strings.Join(got, " "), transcript)
	}
	var usage dagql.ObjectResult[*core.LLMTokenUsage]
	require.NoError(t, srv.Select(ctx, agent, &usage, dagql.Selector{Field: "tokenUsage"}))
	require.EqualValues(t, 5*999+998+300, usage.Self().TotalTokens)
	wire := requests()
	require.Len(t, wire, 7)
	for i, previous := range map[int]int{2: 1, 3: 1, 5: 4} {
		temporary := requireForkOf(t, wire[previous], wire[i])
		require.Contains(t, temporary, handoffGuidance+"\n\n"+branchGuidance)
		require.Contains(t, temporary, "CONTEXT CHECKPOINT COMPACTION")
		require.Contains(t, wire[i], `"max_tokens":20480`)
	}
	for _, text := range []string{"original user request", "handoff-4", `"tool_use_id":"tool-2"`, `"tool_use_id":"tool-5"`} {
		require.Contains(t, wire[5], text)
	}
	last := wire[6]
	for _, text := range []string{"original user request", "permanent instructions", "handoff-6", `"id":"tool-5"`, `"tool_use_id":"tool-5"`} {
		require.Equal(t, 1, strings.Count(last, text), text)
	}
	for _, text := range []string{"tool-1", "tool-2", "handoff-4", handoffGuidance, branchGuidance} {
		require.NotContains(t, last, text)
	}

	// An explicit compact on an idle agent must not wake it or make a
	// summary pending. A second compact has no new work and costs nothing.
	for range 2 {
		var id core.AgentID
		require.NoError(t, srv.Select(ctx, agent, &id, dagql.Selector{Field: "compact"}))
		require.Equal(t, core.AgentStateIdle, rt.State())
		active = nil
		require.NoError(t, srv.Select(ctx, agent, &active, dagql.Selector{Field: "messages"}))
		require.Len(t, active, 2)
		require.Equal(t, "handoff-8", active[1].TextContent())
	}
	require.Len(t, requests(), 8)
	require.Contains(t, requireForkOf(t, wire[6], requests()[7]), handoffGuidance+"\n\n"+branchGuidance)
}
