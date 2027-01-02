package core

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/genai"
)

// handoffTestHistory is a conversation in the middle of a turn, with content
// that providers require back as it was.
func handoffTestHistory() []*LLMMessage {
	return []*LLMMessage{
		newTextMessage(LLMMessageRoleSystem, "be terse"),
		newTextMessage(LLMMessageRoleUser, "review the PR"),
		{Role: LLMMessageRoleAssistant, Content: []*LLMContentBlock{
			{Kind: LLMContentThinking, Text: "pondering", Signature: "c2ln"},
			{Kind: LLMContentToolCall, CallID: "call-1", ToolName: "read", Arguments: JSON(`{"path":"a.go"}`)},
		}},
		{Role: LLMMessageRoleUser, Content: []*LLMContentBlock{{
			Kind: LLMContentToolResult, CallID: "call-1", Text: "package a",
			Content: []*LLMContentBlock{{Kind: LLMContentImage, MIMEType: "image/png", Data: []byte("image")}},
		}}},
	}
}

func wireTestClient(t *testing.T, endpoint LLMEndpoint, url string) LLMClient {
	t.Helper()
	endpoint.BaseURL = url
	switch endpoint.Provider {
	case Google:
	case OpenAI:
		// newClient takes a custom URL for a merely compatible API.
		return newOpenAIResponsesClient(&endpoint)
	default:
		client, err := endpoint.newClient()
		require.NoError(t, err)
		return client
	}
	api, err := genai.NewClient(t.Context(), &genai.ClientConfig{
		APIKey: "key", Backend: genai.BackendGeminiAPI, HTTPOptions: genai.HTTPOptions{BaseURL: url},
	})
	require.NoError(t, err)
	return &GenaiClient{client: api, endpoint: &endpoint}
}

// Capture the actual Anthropic request after the send loop resolves the route.
func haikuReplaySession(t *testing.T) (context.Context, *LLM, func() map[string]json.RawMessage) {
	t.Helper()
	requests := make(chan map[string]json.RawMessage, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		requests <- request
		w.WriteHeader(http.StatusBadRequest) // capture only, no retry
	}))
	t.Cleanup(server.Close)
	ctx, env := newLLMEndpointTestCtx(t)
	env.anthropic.BaseURL = server.URL
	query, err := CurrentQuery(ctx)
	require.NoError(t, err)
	llm, err := query.NewLLM(ctx, "claude-haiku-4-5", "anthropic")
	require.NoError(t, err)
	return ctx, llm.WithReasoningEffort("high"), func() map[string]json.RawMessage {
		t.Helper()
		require.NotEmpty(t, requests, "no request reached the test provider")
		return <-requests
	}
}

func TestBudgetThinkingAfterToolCompaction(t *testing.T) {
	ctx, llm, request := haikuReplaySession(t)
	haiku, err := llm.Endpoint(ctx)
	require.NoError(t, err)
	openai := &LLMEndpoint{Provider: OpenAI, Model: "gpt-5"}
	batch := func(llm *LLM, ep *LLMEndpoint, id, signature string) *LLM {
		var blocks []*LLMContentBlock
		if signature != "" {
			blocks = append(blocks, &LLMContentBlock{Kind: LLMContentThinking, Text: "checking", Signature: signature})
		}
		blocks = append(blocks, &LLMContentBlock{Kind: LLMContentToolCall, CallID: id, ToolName: "read", Arguments: JSON(`{}`)})
		return llm.WithResponseReplayKey(blocks, LLMTokenUsage{}, ep.ReplayKey(), ep.Model).WithToolResult(id, "done", false)
	}
	send := func(llm *LLM) map[string]json.RawMessage {
		t.Helper()
		_, err := llm.sendQueryWithRetry(ctx, nil, renderMessagesForModel(llm.Messages), nil, "", 0)
		require.Error(t, err)
		return request()
	}
	handoff := func(llm *LLM) map[string]json.RawMessage {
		t.Helper()
		req, err := llm.handoffRequestWith(haiku, nil, llm.messagesToRetire(llm.CompactionBoundary()), 0)
		require.NoError(t, err)
		require.True(t, req.opts.Handoff)
		_, _, err = llm.generateSummary(ctx, nil, req, nil)
		require.Error(t, err)
		return request()
	}
	foreign := batch(llm.WithPrompt("read"), openai, "first", "foreign-signature")
	require.Empty(t, send(foreign)["thinking"])
	// Haiku continues without thinking. Compaction retires the foreign batch
	// but keeps the unsigned native call and its result in the same turn.
	continued := batch(foreign, haiku, "second", "")
	require.Empty(t, handoff(continued)["thinking"])
	compacted, err := continued.WithCompactionSummary("progress", LLMTokenUsage{})
	require.NoError(t, err)
	wire := send(compacted)
	require.NotContains(t, string(wire["messages"]), "first")
	require.Contains(t, string(wire["messages"]), `"tool_use_id":"second"`)
	require.Empty(t, wire["thinking"])
	require.Contains(t, string(send(compacted.WithPrompt("more"))["thinking"]), "budget_tokens")

	// Without interleaved thinking, only the opening reply needs a signature
	// for a sequence of native calls. It must survive the full handoff too.
	signed := batch(llm.WithPrompt("read"), haiku, "first", "earlier-signature")
	native := batch(signed, haiku, "second", "")
	for _, wire := range []map[string]json.RawMessage{send(signed), send(native), handoff(native)} {
		require.Contains(t, string(wire["thinking"]), "budget_tokens")
		require.Contains(t, string(wire["messages"]), "earlier-signature")
	}
	// That opening cannot cover another provider's batch or a later turn.
	require.Empty(t, send(batch(signed, openai, "second", "foreign-signature"))["thinking"])
	require.Empty(t, send(batch(signed.WithPrompt("again"), haiku, "second", ""))["thinking"])
	compacted, err = native.WithCompactionSummary("progress", LLMTokenUsage{})
	require.NoError(t, err)
	require.Empty(t, send(compacted)["thinking"], "compaction removed the opening signature")

	// A native batch that retained its signed thinking can still use it.
	signed, err = batch(signed, haiku, "second", "native-signature").WithCompactionSummary("progress", LLMTokenUsage{})
	require.NoError(t, err)
	wire = send(signed)
	require.Contains(t, string(wire["thinking"]), "budget_tokens")
	require.Contains(t, string(wire["messages"]), "native-signature")
}

func TestHandoffReplayUsesSendingRoute(t *testing.T) {
	for _, tc := range []struct {
		name     string
		measured int64
		full     bool
	}{
		{"full", 1200, true},
		{"bounded", 199_000, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, llm, request := haikuReplaySession(t)
			// The live route may change after sizing the handoff. A reply
			// native at planning time is foreign to the sending endpoint.
			previous := &LLMEndpoint{Provider: OpenAI, Model: "gpt-5", ContextWindow: 200_000}
			llm = llm.WithPrompt("start").WithResponse([]*LLMContentBlock{
				{Kind: LLMContentThinking, Text: "unverified-note", Signature: "private-import"},
				{Kind: LLMContentText, Text: "imported answer"},
			}, LLMTokenUsage{}).WithPrompt("next").WithResponseReplayKey([]*LLMContentBlock{
				{Kind: LLMContentThinking, Text: "check first", Signature: "private-source"},
				{Kind: LLMContentText, Text: "recorded answer"},
			}, LLMTokenUsage{InputTokens: tc.measured}, previous.ReplayKey(), previous.Model)
			req, err := llm.handoffRequestWith(previous, nil, llm.messagesToRetire(llm.CompactionBoundary()), 0)
			require.NoError(t, err)
			require.Equal(t, tc.full, req.opts.Handoff)
			_, _, err = llm.generateSummary(ctx, nil, req, nil)
			require.Error(t, err) // capture only
			wire := string(request()["messages"])
			require.NotContains(t, wire, "private-")
			require.NotContains(t, wire, "unverified-note")
			require.Contains(t, wire, "imported answer")
			require.Contains(t, wire, `Earlier reasoning from gpt-5:\ncheck first\n[End of earlier reasoning]`)
			require.Contains(t, wire, "recorded answer")
			require.Contains(t, llm.Transcript(false), "unverified-note")
		})
	}
}

func TestBoundedHandoffClipsWholeReasoningNotes(t *testing.T) {
	for _, tc := range []struct {
		name        string
		first, last int
	}{
		{"both cuts inside different notes", 9000, 9000},
		{"whole note at start", 10, 9000},
		{"whole note at end", 9000, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, llm, request := haikuReplaySession(t)
			a := &LLMEndpoint{Provider: Google, Model: "gemini-pro"}
			b := &LLMEndpoint{Provider: OpenAI, Model: "gpt-5"}
			llm = llm.WithPrompt("start").WithResponseReplayKey([]*LLMContentBlock{
				{Kind: LLMContentText, Text: "before"},
				{Kind: LLMContentThinking, Text: "first-note" + strings.Repeat("a", tc.first)},
				{Kind: LLMContentToolCall, CallID: "read", ToolName: "read", Arguments: JSON(`{}`)},
			}, LLMTokenUsage{}, a.ReplayKey(), a.Model).
				WithToolResult("read", strings.Repeat("x", 48_000), false).
				WithResponseReplayKey([]*LLMContentBlock{
					{Kind: LLMContentThinking, Text: strings.Repeat("b", tc.last) + "last-note"},
					{Kind: LLMContentText, Text: "after"},
				}, LLMTokenUsage{}, b.ReplayKey(), b.Model)
			small := &LLMEndpoint{ContextWindow: 8192}
			req, err := llm.handoffRequestWith(small, nil, llm.messagesToRetire(llm.CompactionBoundary()), 0)
			require.NoError(t, err)
			require.NotNil(t, req.bounded)
			_, _, err = llm.generateSummary(ctx, nil, req, nil)
			require.Error(t, err)
			var messages []struct{ Content []struct{ Text string } }
			require.NoError(t, json.Unmarshal(request()["messages"], &messages))
			require.Len(t, messages, 1)
			require.Len(t, messages[0].Content, 1)
			text := messages[0].Content[0].Text
			require.LessOrEqual(t, int64(len(text)), req.bounded.budget)
			left, right, found := strings.Cut(text, "[... middle of transcript omitted ...]")
			require.True(t, found)
			require.Contains(t, left, "before")
			require.Contains(t, right, "after")
			check := func(side, source, marker string, kept bool) {
				t.Helper()
				require.Equal(t, kept, strings.Contains(side, "Earlier reasoning from "+source+":"))
				require.Equal(t, kept, strings.Contains(side, marker))
				require.Equal(t, kept, strings.Contains(side, "[End of earlier reasoning]"))
			}
			check(left, a.Model, "first-note", tc.first == 10)
			check(right, b.Model, "last-note", tc.last == 10)
		})
	}
}

// A handoff can only read the prompt cache if its request matches the
// conversation's own up to the temporary message, settings included.
func TestHandoffKeepsRequestPrefix(t *testing.T) {
	const request = "write a handoff"
	tools := []LLMTool{
		{Name: "read", Description: "Read a file", Schema: map[string]any{"type": "object"}},
		{Name: "edit", Description: "Edit a file", Schema: map[string]any{"type": "object"}},
	}
	busy := handoffTestHistory()
	idle := append(handoffTestHistory(), newTextMessage(LLMMessageRoleAssistant, "looks fine"))
	steered := append(handoffTestHistory(), newTextMessage(LLMMessageRoleUser, "also check the docs"))
	reordered := handoffTestHistory()
	reordered = renderMessagesForModel(slices.Insert(reordered, 3, newTextMessage(LLMMessageRoleUser, "from the tool")))

	for _, tc := range []struct {
		name     string
		endpoint LLMEndpoint
		stepMax  int
		messages string // the request's list of messages
		output   string // its output cap, if any
		want     int    // that cap in the handoff, for busy
		choice   string // the only other setting that may differ
	}{
		{
			name:     "anthropic effort",
			endpoint: LLMEndpoint{Provider: Anthropic, Model: "claude-sonnet-4-6", Key: "key", ReasoningEffort: "high", ReasoningMode: LLMReasoningEffort, DefaultMaxTokens: 128_000, ContextWindow: 1_000_000},
			messages: "messages", output: "max_tokens", want: 20_480,
		},
		{
			name:     "anthropic subscription",
			endpoint: LLMEndpoint{Provider: Anthropic, Model: "claude-sonnet-4-6", IsOAuth: true, AuthToken: "token", DefaultMaxTokens: 128_000, ContextWindow: 1_000_000},
			messages: "messages", output: "max_tokens", want: 20_480,
		},
		{
			name:     "anthropic budget",
			endpoint: LLMEndpoint{Provider: Anthropic, Model: "claude-haiku-4-5", Key: "key", ReasoningEffort: "xhigh", ReasoningMode: LLMReasoningBudget, DefaultMaxTokens: 64_000, ContextWindow: 200_000},
			messages: "messages", output: "max_tokens", want: 32_000 + 4096,
		},
		{
			name:     "anthropic budget from the caller's cap",
			endpoint: LLMEndpoint{Provider: Anthropic, Model: "claude-haiku-4-5", Key: "key", ReasoningEffort: "high", ReasoningMode: LLMReasoningBudget, DefaultMaxTokens: 64_000, ContextWindow: 200_000},
			stepMax:  4096,
			messages: "messages", output: "max_tokens", want: 4096,
		},
		{
			name:     "openai",
			endpoint: LLMEndpoint{Provider: OpenAI, Model: "gpt-6.1-sol", Key: "key", ReasoningEffort: "high", ReasoningMode: LLMReasoningEffort},
			messages: "input", output: "max_output_tokens", want: 20_480, choice: "none",
		},
		{
			name:     "openai subscription",
			endpoint: LLMEndpoint{Provider: OpenAICodex, Model: "gpt-6.1-sol", IsOAuth: true, AuthToken: "token", ReasoningEffort: "high", ReasoningMode: LLMReasoningEffort},
			messages: "input",
		},
		{
			name:     "copilot",
			endpoint: LLMEndpoint{Provider: GitHubCopilot, Model: "gpt-5.4", IsOAuth: true, AuthToken: "token", ReasoningEffort: "high", ReasoningMode: LLMReasoningEffort},
			messages: "input", output: "max_output_tokens", want: 20_480,
		},
		{
			name:     "openai compatible",
			endpoint: LLMEndpoint{Provider: Local, Model: "llama", Key: "key", apiCompat: "openai"},
			messages: "messages", output: "max_tokens", want: 20_480,
		},
		{
			name:     "google",
			endpoint: LLMEndpoint{Provider: Google, Model: "gemini-2.5-pro", Key: "key", ReasoningEffort: "high", ReasoningMode: LLMReasoningBudget},
			messages: "contents", output: "maxOutputTokens", want: 20_480,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type sent struct {
				headers http.Header
				payload map[string]any
			}
			requests := make(chan sent, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				s := sent{headers: r.Header}
				if err := json.NewDecoder(r.Body).Decode(&s.payload); err != nil {
					t.Error(err)
				}
				requests <- s
				w.WriteHeader(http.StatusBadRequest) // only the request matters
			}))
			t.Cleanup(server.Close)
			client := wireTestClient(t, tc.endpoint, server.URL)
			send := func(history []*LLMMessage, opts *LLMCallOpts) sent {
				t.Helper()
				_, err := client.SendQuery(t.Context(), history, tools, opts)
				require.Error(t, err)
				s := <-requests
				// Google nests its settings.
				if config, ok := s.payload["generationConfig"].(map[string]any); ok {
					for name, value := range config {
						s.payload[name] = value
					}
					delete(s.payload, "generationConfig")
				}
				return s
			}

			for name, history := range map[string][]*LLMMessage{"busy": busy, "idle": idle, "steered": steered, "reordered": reordered} {
				if name == "idle" && tc.endpoint.Provider == Google {
					continue // no such ordinary request: the SDK makes the last message the user's
				}
				ordinary := send(history, &LLMCallOpts{MaxTokens: tc.stepMax})
				limit := 20_480
				if tc.stepMax > 0 {
					limit = min(limit, tc.stepMax)
				}
				fork := send(append(history[:len(history):len(history)], newTextMessage(LLMMessageRoleUser, request)),
					&LLMCallOpts{MaxTokens: limit, Handoff: true, StepMaxTokens: tc.stepMax})

				for _, header := range []string{"session-id", "X-Initiator", "anthropic-beta"} {
					require.Equal(t, ordinary.headers.Get(header), fork.headers.Get(header), "%s: %s", name, header)
				}
				require.Len(t, fork.payload["tools"], len(ordinary.payload["tools"].([]any)))

				before, after := ordinary.payload[tc.messages].([]any), fork.payload[tc.messages].([]any)
				if len(after) == len(before) { // merged into the last user message
					last := len(before) - 1
					key := "content"
					if tc.messages == "contents" {
						key = "parts"
					}
					require.Equal(t, before[:last], after[:last], name)
					before = before[last].(map[string]any)[key].([]any)
					after = after[last].(map[string]any)[key].([]any)
				}
				require.Len(t, after, len(before)+1, name)
				require.Equal(t, before, after[:len(before)], name)
				require.Contains(t, fmt.Sprint(after[len(before)]), request)
				require.NotContains(t, fmt.Sprint(after[len(before)]), "cache_control", "only this request has it")

				if tc.output != "" {
					require.EqualValues(t, tc.want, fork.payload[tc.output], name)
				}
				if tc.choice != "" {
					require.Equal(t, "auto", ordinary.payload["tool_choice"])
					require.Equal(t, tc.choice, fork.payload["tool_choice"])
				} else {
					require.Equal(t, ordinary.payload["tool_choice"], fork.payload["tool_choice"])
				}
				for _, differs := range []string{tc.messages, tc.output, "tool_choice"} {
					delete(ordinary.payload, differs)
					delete(fork.payload, differs)
				}
				require.Equal(t, ordinary.payload, fork.payload, name)
			}
		})
	}
}

// The ChatGPT backend routes a turn's requests by a token it issues. The
// temporary message isn't a new turn.
func TestHandoffKeepsCodexTurn(t *testing.T) {
	server, requests := codexStubServer(t, func(n int) string { return fmt.Sprintf("token-%d", n) })
	client := newOpenAICodexClient(&LLMEndpoint{Provider: OpenAICodex, Model: "gpt-5", BaseURL: server.URL, AuthToken: "tok"})
	history := handoffTestHistory()
	for _, handoff := range []bool{false, true, false} {
		sent := history
		if handoff {
			sent = append(sent[:len(sent):len(sent)], newTextMessage(LLMMessageRoleUser, "write a handoff"))
		}
		_, err := client.SendQuery(t.Context(), sent, nil, &LLMCallOpts{Handoff: handoff})
		require.NoError(t, err)
	}
	seen := requests()
	require.Empty(t, seen[0].turnState)
	require.Equal(t, "token-0", seen[1].turnState)
	require.Equal(t, "token-0", seen[2].turnState)
	require.Equal(t, seen[0].sessionID, seen[1].sessionID)
}

// Half a summary must not replace the conversation. Clients differ in what
// they make of a stream that just ends.
func TestHandoffNeedsFinishedResponse(t *testing.T) {
	sse := func(events ...string) (stream string) {
		for _, data := range events {
			var event struct{ Type string }
			if json.Unmarshal([]byte(data), &event) == nil && event.Type != "" {
				stream += "event: " + event.Type + "\n"
			}
			stream += "data: " + data + "\n\n"
		}
		return stream
	}
	for _, tc := range []struct {
		name           string
		endpoint       LLMEndpoint
		partial, final string
		usage          int64 // known by the time it is cut off
	}{
		{
			"anthropic", LLMEndpoint{Provider: Anthropic, Model: "claude-sonnet-4-6", Key: "key"},
			sse(
				`{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","content":[],"usage":{"input_tokens":10,"output_tokens":0}}}`,
				`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Remaining: do NOT"}}`,
			),
			sse(
				`{"type":"content_block_stop","index":0}`,
				`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}`,
				`{"type":"message_stop"}`,
			), 10,
		},
		{
			"openai", LLMEndpoint{Provider: OpenAI, Model: "gpt-6.1-sol", Key: "key"},
			sse(`{"type":"response.output_text.delta","delta":"Remaining: do NOT"}`),
			sse(`{"type":"response.completed","response":{"status":"completed","output":[]}}`), 0,
		},
		{
			"openai compatible", LLMEndpoint{Provider: Local, Model: "llama", Key: "key", apiCompat: "openai"},
			sse(`{"choices":[{"index":0,"delta":{"role":"assistant","content":"Remaining: do NOT"}}]}`),
			sse(`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`, "[DONE]"), 0,
		},
		{
			"google", LLMEndpoint{Provider: Google, Model: "gemini-2.5-pro", Key: "key"},
			sse(`{"candidates":[{"content":{"role":"model","parts":[{"text":"Remaining: do NOT"}]}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4,"totalTokenCount":14}}`),
			sse(`{"candidates":[{"content":{"role":"model","parts":[{"text":" merge"}]},"finishReason":"STOP"}]}`), 14,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body string
			var stall bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, body)
				if stall {
					w.(http.Flusher).Flush()
					<-r.Context().Done()
				}
			}))
			t.Cleanup(server.Close)
			client := wireTestClient(t, tc.endpoint, server.URL)
			history := handoffTestHistory()[:2]

			body = tc.partial + tc.final
			res, err := client.SendQuery(t.Context(), history, nil, &LLMCallOpts{RequireFinish: true})
			require.NoError(t, err)
			require.Contains(t, res.Content[0].Text, "Remaining")

			body = tc.partial
			_, err = client.SendQuery(t.Context(), history, nil, &LLMCallOpts{RequireFinish: true})
			var finished *ModelFinishedError
			require.ErrorAs(t, err, &finished)
			require.Equal(t, unfinishedResponse, finished.Reason)
			require.Equal(t, tc.usage, finished.TokenUsage.TotalTokens)

			// Out of time: not a finished response either.
			stall = true
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			var usage LLMTokenUsage
			_, err = client.SendQuery(ctx, history, nil, &LLMCallOpts{RequireFinish: true, PartialUsage: &usage})
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.Equal(t, tc.usage, usage.TotalTokens)
		})
	}
}

// A tool can compact the conversation that is calling it. Its own call has no
// result yet, and providers reject such a request.
func TestSettledMessages(t *testing.T) {
	roles := func(messages []*LLMMessage) (roles []string) {
		for _, msg := range settledMessages(messages) {
			roles = append(roles, strings.ToLower(string(msg.Role)))
		}
		return roles
	}
	history := handoffTestHistory()
	require.Equal(t, []string{"system", "user", "assistant", "user"}, roles(history))
	require.Equal(t, []string{"system", "user"}, roles(history[:3]))

	parallel := handoffTestHistory()
	parallel[2].Content = append(parallel[2].Content, &LLMContentBlock{Kind: LLMContentToolCall, CallID: "call-2", ToolName: "compact"})
	parallel = append(parallel, newTextMessage(LLMMessageRoleUser, "correction"))
	settled := settledMessages(parallel)
	require.Len(t, settled, 3)
	require.Equal(t, "correction", settled[2].TextContent())
	require.Len(t, parallel, 5)
}
