package core

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/dagger/dagger/engine"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpenAIPromptCacheKey(t *testing.T) {
	system := &LLMMessage{Role: LLMMessageRoleSystem, Content: []*LLMContentBlock{{Kind: LLMContentText, Text: "be terse"}}}
	prompt := &LLMMessage{Role: LLMMessageRoleUser, Content: []*LLMContentBlock{{Kind: LLMContentText, Text: "review the PR"}}}
	reply := &LLMMessage{Role: LLMMessageRoleAssistant, Content: []*LLMContentBlock{
		{Kind: LLMContentToolCall, CallID: "call_1", ToolName: "read", Arguments: JSON(`{"path":"a.go"}`)},
	}}
	result := &LLMMessage{Role: LLMMessageRoleUser, Content: []*LLMContentBlock{
		{Kind: LLMContentToolResult, CallID: "call_1", Text: "package a"},
	}}

	first := openAIPromptCacheKey([]*LLMMessage{system, prompt})
	require.NotEmpty(t, first)

	// The key must not move as the conversation grows: that is the whole
	// point of it.
	assert.Equal(t, first, openAIPromptCacheKey([]*LLMMessage{system, prompt, reply, result}))
	assert.Equal(t, first, openAIPromptCacheKey([]*LLMMessage{system, prompt, reply, result, reply, result}))

	// A different opening prompt is a different conversation.
	other := &LLMMessage{Role: LLMMessageRoleUser, Content: []*LLMContentBlock{{Kind: LLMContentText, Text: "review the other PR"}}}
	assert.NotEqual(t, first, openAIPromptCacheKey([]*LLMMessage{system, other}))
	// So is the same prompt under different instructions.
	assert.NotEqual(t, first, openAIPromptCacheKey([]*LLMMessage{prompt}))
	// Media and tool blocks in the opening prompt count too.
	image := &LLMMessage{Role: LLMMessageRoleUser, Content: []*LLMContentBlock{
		{Kind: LLMContentText, Text: "review the PR"},
		{Kind: LLMContentImage, MIMEType: "image/png", Data: []byte("image")},
	}}
	assert.NotEqual(t, first, openAIPromptCacheKey([]*LLMMessage{system, image}))
}

func TestOpenAIChatSendsPromptCacheKey(t *testing.T) {
	requestBody := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		requestBody <- body
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"test","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(server.Close)

	history := llmTestHistory()
	// A tool keeps the non-streaming path in use, which the stub answers.
	tools := []LLMTool{{Name: "read", Schema: map[string]any{"type": "object"}}}
	var payload struct {
		PromptCacheKey *string `json:"prompt_cache_key"`
	}

	client := newOpenAIClient(&LLMEndpoint{Model: "gpt-5", Provider: OpenAI, BaseURL: server.URL}, "", true)
	_, err := client.SendQuery(t.Context(), history, tools, &LLMCallOpts{})
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(<-requestBody, &payload))
	require.NotNil(t, payload.PromptCacheKey)
	assert.Equal(t, openAIPromptCacheKey(history), *payload.PromptCacheKey)

	// Compatible endpoints get the plain request they always got.
	payload.PromptCacheKey = nil
	client = newOpenAIClient(&LLMEndpoint{Model: "llama", Provider: Local, BaseURL: server.URL}, "", true)
	_, err = client.SendQuery(t.Context(), history, tools, &LLMCallOpts{})
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(<-requestBody, &payload))
	assert.Nil(t, payload.PromptCacheKey)
}

func TestOpenRouterSendsReasoningEffort(t *testing.T) {
	requestBody := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		requestBody <- body
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"test","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(server.Close)

	history := llmTestHistory()
	// A tool keeps the non-streaming path in use, which the stub answers.
	tools := []LLMTool{{Name: "read", Schema: map[string]any{"type": "object"}}}
	send := func(endpoint *LLMEndpoint) map[string]any {
		t.Helper()
		_, err := newOpenAIClient(endpoint, "", true).SendQuery(t.Context(), history, tools, &LLMCallOpts{})
		require.NoError(t, err)
		var payload map[string]any
		require.NoError(t, json.Unmarshal(<-requestBody, &payload))
		return payload
	}

	payload := send(&LLMEndpoint{Model: "openai/gpt-5", Provider: OpenRouter, BaseURL: server.URL, ReasoningEffort: "high"})
	assert.Equal(t, map[string]any{"effort": "high"}, payload["reasoning"])
	assert.NotContains(t, payload, "reasoning_effort")

	// Unset leaves the request alone.
	payload = send(&LLMEndpoint{Model: "openai/gpt-5", Provider: OpenRouter, BaseURL: server.URL})
	assert.NotContains(t, payload, "reasoning")

	// Other compatible endpoints don't get OpenRouter's parameter.
	payload = send(&LLMEndpoint{Model: "llama", Provider: Local, BaseURL: server.URL, ReasoningEffort: "high"})
	assert.NotContains(t, payload, "reasoning")
}

// codexStubRequest is what the stub backend saw of one Codex request.
type codexStubRequest struct {
	sessionID string
	turnState string
	body      []byte
}

// codexStubServer answers every Codex request with a minimal completed
// stream, issuing the given sticky-routing token, and records what it saw.
func codexStubServer(t *testing.T, issueTurnState func(n int) string) (*httptest.Server, func() []codexStubRequest) {
	t.Helper()
	var mu sync.Mutex
	var seen []codexStubRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		n := len(seen)
		seen = append(seen, codexStubRequest{
			sessionID: r.Header.Get("session-id"),
			turnState: r.Header.Get(codexTurnStateHeader),
			body:      body,
		})
		mu.Unlock()
		if token := issueTurnState(n); token != "" {
			w.Header().Set(codexTurnStateHeader, token)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: response.completed\n"+
			`data: {"type":"response.completed","sequence_number":1,"response":{"id":"resp","object":"response","status":"completed","output":[{"id":"msg","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"done","annotations":[]}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2,"input_tokens_details":{"cached_tokens":0},"output_tokens_details":{"reasoning_tokens":0}}}}`+
			"\n\n")
	}))
	t.Cleanup(server.Close)
	return server, func() []codexStubRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]codexStubRequest(nil), seen...)
	}
}

func TestCodexConversationAffinity(t *testing.T) {
	server, requests := codexStubServer(t, func(n int) string {
		if n == 0 {
			return "turn-1"
		}
		if n == 2 {
			return "turn-2"
		}
		// Later requests of a turn re-issue a token; the first one must win.
		return "ignored"
	})
	client := newOpenAICodexClient(&LLMEndpoint{
		Model: "openai-codex/gpt-5", Provider: OpenAICodex, BaseURL: server.URL, AuthToken: "tok",
	})

	system := &LLMMessage{Role: LLMMessageRoleSystem, Content: []*LLMContentBlock{{Kind: LLMContentText, Text: "be terse"}}}
	prompt := &LLMMessage{Role: LLMMessageRoleUser, Content: []*LLMContentBlock{{Kind: LLMContentText, Text: "review the PR"}}}
	call := &LLMMessage{Role: LLMMessageRoleAssistant, Content: []*LLMContentBlock{
		{Kind: LLMContentToolCall, CallID: "call_1", ToolName: "read", Arguments: JSON(`{}`)},
	}}
	result := &LLMMessage{Role: LLMMessageRoleUser, Content: []*LLMContentBlock{
		{Kind: LLMContentToolResult, CallID: "call_1", Text: "package a"},
	}}
	answer := &LLMMessage{Role: LLMMessageRoleAssistant, Content: []*LLMContentBlock{{Kind: LLMContentText, Text: "looks fine"}}}
	followUp := &LLMMessage{Role: LLMMessageRoleUser, Content: []*LLMContentBlock{{Kind: LLMContentText, Text: "and the tests?"}}}

	turns := [][]*LLMMessage{
		{system, prompt},                                               // turn 1, opens it
		{system, prompt, call, result},                                 // turn 1, tool round
		{system, prompt, call, result, answer, followUp},               // turn 2, opens it
		{system, prompt, call, result, answer, followUp, call, result}, // turn 2, tool round
	}
	for _, history := range turns {
		_, err := client.SendQuery(t.Context(), history, nil, &LLMCallOpts{})
		require.NoError(t, err)
	}

	seen := requests()
	require.Len(t, seen, len(turns))
	key := openAIPromptCacheKey(turns[0])
	for i, req := range seen {
		assert.Equal(t, key, req.sessionID, "request %d: the session id is the conversation's key", i)
		var payload struct {
			PromptCacheKey string `json:"prompt_cache_key"`
		}
		require.NoError(t, json.Unmarshal(req.body, &payload))
		assert.Equal(t, key, payload.PromptCacheKey, "request %d: the body carries the same key", i)
	}
	// The token issued at the start of a turn is replayed for the rest of
	// that turn, and never into the next one.
	assert.Empty(t, seen[0].turnState, "no token before the backend issues one")
	assert.Equal(t, "turn-1", seen[1].turnState)
	assert.Empty(t, seen[2].turnState, "a new prompt starts a new turn without the old token")
	assert.Equal(t, "turn-2", seen[3].turnState)
}

// The ChatGPT backend gets the system prompt as the leading developer message,
// which it caches with the conversation, instead of top-level instructions,
// which it never caches.
func TestCodexInstructionsAsDeveloperMessage(t *testing.T) {
	server, requests := codexStubServer(t, func(int) string { return "" })
	client := newOpenAICodexClient(&LLMEndpoint{
		Model: "openai-codex/gpt-5", Provider: OpenAICodex, BaseURL: server.URL, AuthToken: "tok",
	})
	tools := []LLMTool{{Name: "read", Schema: map[string]any{"type": "object"}}}

	system := func(text string) *LLMMessage {
		return &LLMMessage{Role: LLMMessageRoleSystem, Content: []*LLMContentBlock{{Kind: LLMContentText, Text: text}}}
	}
	user := func(text string) *LLMMessage {
		return &LLMMessage{Role: LLMMessageRoleUser, Content: []*LLMContentBlock{{Kind: LLMContentText, Text: text}}}
	}
	call := &LLMMessage{Role: LLMMessageRoleAssistant, Content: []*LLMContentBlock{
		{Kind: LLMContentToolCall, CallID: "call_1", ToolName: "read", Arguments: JSON(`{"path":"a.go"}`)},
	}}
	result := &LLMMessage{Role: LLMMessageRoleUser, Content: []*LLMContentBlock{
		{Kind: LLMContentToolResult, CallID: "call_1", Text: "package a"},
	}}

	type item struct {
		Type    string `json:"type"`
		Role    string `json:"role"`
		ID      string `json:"id"`
		Content any    `json:"content"`
		CallID  string `json:"call_id"`
	}
	send := func(history ...*LLMMessage) (map[string]json.RawMessage, []item, string) {
		t.Helper()
		_, err := client.SendQuery(t.Context(), history, tools, &LLMCallOpts{})
		require.NoError(t, err)
		seen := requests()
		body := seen[len(seen)-1].body
		var payload map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(body, &payload))
		var input []item
		require.NoError(t, json.Unmarshal(payload["input"], &input))
		return payload, input, string(body)
	}
	developer := func(t *testing.T, it item, text string) {
		t.Helper()
		assert.Equal(t, "message", it.Type)
		assert.Equal(t, "developer", it.Role)
		assert.Equal(t, []any{map[string]any{"type": "input_text", "text": text}}, it.Content)
		assert.Regexp(t, `^msg_[0-9a-f-]{36}$`, it.ID)
	}

	// Several system prompts become one developer message ahead of the
	// history, joined as they were for instructions; nothing else moves.
	opening := []*LLMMessage{system("be terse"), user("review the PR"), system("cite files")}
	payload, first, body := send(opening...)
	assert.NotContains(t, payload, "instructions")
	require.Len(t, first, 2)
	developer(t, first[0], "be terse\n\ncite files")
	assert.Equal(t, "user", first[1].Role)
	assert.Equal(t, []any{map[string]any{"type": "input_text", "text": "review the PR"}}, first[1].Content)
	assert.Equal(t, 1, strings.Count(body, "be terse"), "the instructions are sent exactly once")
	var sentTools []map[string]any
	require.NoError(t, json.Unmarshal(payload["tools"], &sentTools))
	require.Len(t, sentTools, 1, "tools stay top-level")
	assert.Equal(t, "read", sentTools[0]["name"])
	var key string
	require.NoError(t, json.Unmarshal(payload["prompt_cache_key"], &key))
	assert.Equal(t, openAIPromptCacheKey(opening), key)

	// As the conversation grows, the prefix stays byte-identical, ID
	// included, and tool calls and results replay after it in order.
	payload, grown, _ := send(append(opening, call, result)...)
	assert.NotContains(t, payload, "instructions")
	require.Len(t, grown, 4)
	assert.Equal(t, first[:2], grown[:2])
	assert.Equal(t, "function_call", grown[2].Type)
	assert.Equal(t, "function_call_output", grown[3].Type)
	assert.Equal(t, "call_1", grown[3].CallID)

	// Other instructions are another message, with another ID.
	_, changed, _ := send(system("be verbose"), user("review the PR"))
	developer(t, changed[0], "be verbose")
	assert.NotEqual(t, first[0].ID, changed[0].ID)

	// The same instructions in another conversation get another ID too.
	_, other, _ := send(system("be terse"), user("review the other PR"), system("cite files"))
	developer(t, other[0], "be terse\n\ncite files")
	assert.NotEqual(t, first[0].ID, other[0].ID)

	// No system prompt, no developer message and no instructions.
	payload, bare, _ := send(user("hi"))
	assert.NotContains(t, payload, "instructions")
	require.Len(t, bare, 1)
	assert.Equal(t, "user", bare[0].Role)
}

func TestCodexTurnIndex(t *testing.T) {
	system := &LLMMessage{Role: LLMMessageRoleSystem, Content: []*LLMContentBlock{{Kind: LLMContentText, Text: "be terse"}}}
	prompt := &LLMMessage{Role: LLMMessageRoleUser, Content: []*LLMContentBlock{{Kind: LLMContentText, Text: "hi"}}}
	call := &LLMMessage{Role: LLMMessageRoleAssistant, Content: []*LLMContentBlock{{Kind: LLMContentToolCall, CallID: "c", ToolName: "t"}}}
	result := &LLMMessage{Role: LLMMessageRoleUser, Content: []*LLMContentBlock{{Kind: LLMContentToolResult, CallID: "c", Text: "ok"}}}
	// A prompt appended alongside tool results (a continuation steering the
	// model) opens a new turn too.
	mixed := &LLMMessage{Role: LLMMessageRoleUser, Content: []*LLMContentBlock{
		{Kind: LLMContentToolResult, CallID: "c", Text: "ok"},
		{Kind: LLMContentText, Text: "also do this"},
	}}

	assert.Equal(t, -1, codexTurnIndex([]*LLMMessage{system}))
	assert.Equal(t, 1, codexTurnIndex([]*LLMMessage{system, prompt}))
	assert.Equal(t, 1, codexTurnIndex([]*LLMMessage{system, prompt, call, result}))
	assert.Equal(t, 1, codexTurnIndex([]*LLMMessage{system, prompt, call, result, call, result}))
	assert.Equal(t, 3, codexTurnIndex([]*LLMMessage{system, prompt, call, mixed}))
}

func TestOpenAIResponsesRequest(t *testing.T) {
	server, requests := codexStubServer(t, func(int) string { return "turn" })
	history := append([]*LLMMessage{{
		Role: LLMMessageRoleSystem, Content: []*LLMContentBlock{{Kind: LLMContentText, Text: "be terse"}},
	}}, llmTestHistory()...)
	tools := []LLMTool{{Name: "read", Schema: map[string]any{"type": "object"}}}
	send := func(endpoint *LLMEndpoint) map[string]any {
		t.Helper()
		_, err := newOpenAIResponsesClient(endpoint).SendQuery(t.Context(), history, tools, &LLMCallOpts{MaxTokens: 100})
		require.NoError(t, err)
		seen := requests()
		req := seen[len(seen)-1]
		// The ChatGPT backend's affinity headers stay with Codex.
		assert.Empty(t, req.sessionID)
		assert.Empty(t, req.turnState)
		var payload map[string]any
		require.NoError(t, json.Unmarshal(req.body, &payload))
		return payload
	}

	payload := send(&LLMEndpoint{Model: "gpt-6.1-sol", Provider: OpenAI, BaseURL: server.URL, Key: "sk", ReasoningEffort: "high"})
	assert.Equal(t, "gpt-6.1-sol", payload["model"])
	assert.Len(t, payload["tools"], 1)
	// Only the ChatGPT backend moves the system prompt into the input.
	assert.Equal(t, "be terse", payload["instructions"])
	require.Len(t, payload["input"], 1)
	assert.Equal(t, "user", payload["input"].([]any)[0].(map[string]any)["role"])
	assert.Equal(t, openAIPromptCacheKey(history), payload["prompt_cache_key"])
	assert.EqualValues(t, 100, payload["max_output_tokens"])
	// No summary: OpenAI's API refuses it to unverified organizations.
	assert.Equal(t, map[string]any{"effort": "high"}, payload["reasoning"])
	assert.Equal(t, []any{"reasoning.encrypted_content"}, payload["include"])

	// A model that can't reason gets no reasoning parameters at all.
	payload = send(&LLMEndpoint{Model: "gpt-4.1", Provider: OpenAI, BaseURL: server.URL, Key: "sk", ReasoningEffort: "high", ReasoningMode: LLMReasoningUnsupported})
	assert.NotContains(t, payload, "reasoning")
	assert.NotContains(t, payload, "include")
}

func TestOpenAINonStreamingResponses(t *testing.T) {
	disabled := true
	router := routerWith(t, map[string]*engine.LLMProviderConfig{
		"openai": {DisableStreaming: &disabled, ReasoningEffort: "high"},
	})
	endpoint, err := router.Route("", "openai")
	require.NoError(t, err)
	require.Equal(t, modelDefaultOpenAI, endpoint.Model)
	require.True(t, endpoint.usesOpenAIResponses())
	client, err := endpoint.newClient()
	require.NoError(t, err)
	require.IsType(t, &OpenAIResponsesClient{}, client)

	for _, tc := range []struct {
		name, body, wantError string
		status                int
	}{
		{
			name: "complete tool and reasoning turn",
			body: `{"id":"resp_1","status":"completed","output":[
				{"type":"reasoning","id":"rs_1","encrypted_content":"opaque","summary":[{"type":"summary_text","text":"Thinking"}]},
				{"type":"function_call","id":"fc_1","call_id":"call_1","name":"read","arguments":"{\"path\":\"a.go\"}"},
				{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Hello "},{"type":"output_text","text":"world"}]}
			],"usage":{"input_tokens":10,"input_tokens_details":{"cached_tokens":4},"output_tokens":3,"total_tokens":13}}`,
		},
		{name: "incomplete", body: `{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}}`, wantError: "max_output_tokens"},
		{name: "failed", body: `{"status":"failed","error":{"message":"provider failure"}}`, wantError: "provider failure"},
		{name: "HTTP error", status: http.StatusBadRequest, body: `{"error":{"message":"invalid request"}}`, wantError: "invalid request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/responses", r.URL.Path)
				var payload map[string]any
				require.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
				assert.Equal(t, modelDefaultOpenAI, payload["model"])
				assert.NotEqual(t, true, payload["stream"])
				assert.Len(t, payload["tools"], 1)
				assert.Equal(t, map[string]any{"effort": "high"}, payload["reasoning"])
				assert.Equal(t, []any{"reasoning.encrypted_content"}, payload["include"])
				assert.EqualValues(t, 100, payload["max_output_tokens"])
				w.Header().Set("Content-Type", "application/json")
				if tc.status != 0 {
					w.WriteHeader(tc.status)
				}
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			// Select the native client above, then redirect its HTTP request
			// to the fixture without changing the user's transport policy.
			ep := *endpoint
			ep.BaseURL = server.URL
			response, err := newOpenAIResponsesClient(&ep).SendQuery(t.Context(), llmTestHistory(),
				[]LLMTool{{Name: "read", Schema: map[string]any{"type": "object"}}}, &LLMCallOpts{MaxTokens: 100})
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				require.Nil(t, response)
				return
			}
			require.NoError(t, err)
			require.Len(t, response.Content, 3)
			assert.Equal(t, LLMContentThinking, response.Content[0].Kind)
			assert.NotEmpty(t, response.Content[0].Signature)
			assert.Equal(t, "Thinking", response.Content[0].Text)
			assert.Equal(t, LLMContentToolCall, response.Content[1].Kind)
			assert.Equal(t, "call_1", response.Content[1].CallID)
			assert.JSONEq(t, `{"path":"a.go"}`, string(response.Content[1].Arguments))
			assert.Equal(t, "Hello world", response.Content[2].Text)
			assert.EqualValues(t, 6, response.TokenUsage.InputTokens)
			assert.EqualValues(t, 4, response.TokenUsage.CachedTokenReads)
			assert.EqualValues(t, 3, response.TokenUsage.OutputTokens)
			assert.EqualValues(t, 13, response.TokenUsage.TotalTokens)
		})
	}
}

func TestOpenAIResponsesPreserveInterleavedItems(t *testing.T) {
	items := []json.RawMessage{
		json.RawMessage(`{"type":"reasoning","id":"rs_1","encrypted_content":"opaque1","summary":[]}`),
		json.RawMessage(`{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"Let me check."}]}`),
		json.RawMessage(`{"type":"reasoning","id":"rs_2","encrypted_content":"opaque2","summary":[]}`),
		json.RawMessage(`{"type":"function_call","id":"fc_1","call_id":"call_1","name":"read","arguments":"{}"}`),
	}
	response := map[string]any{"id": "resp_1", "status": "completed", "output": items}
	for _, streaming := range []bool{false, true} {
		name := "non-streaming"
		if streaming {
			name = "streaming"
		}
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !streaming {
					w.Header().Set("Content-Type", "application/json")
					require.NoError(t, json.NewEncoder(w).Encode(response))
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				emit := func(event map[string]any) {
					data, err := json.Marshal(event)
					require.NoError(t, err)
					_, _ = io.WriteString(w, "data: "+string(data)+"\n\n")
				}
				for i, item := range items {
					if i == 1 {
						emit(map[string]any{"type": "response.output_text.delta", "delta": "Let me check."})
					}
					emit(map[string]any{"type": "response.output_item.done", "output_index": i, "item": item})
				}
				emit(map[string]any{"type": "response.completed", "response": response})
			}))
			defer server.Close()
			client := newOpenAIResponsesClient(&LLMEndpoint{
				Provider: OpenAI, Model: modelDefaultOpenAI, BaseURL: server.URL, disableStreaming: !streaming,
			})
			got, err := client.SendQuery(t.Context(), llmTestHistory(), nil, &LLMCallOpts{})
			require.NoError(t, err)
			require.Len(t, got.Content, 4)
			for i, kind := range []LLMContentBlockKind{LLMContentThinking, LLMContentText, LLMContentThinking, LLMContentToolCall} {
				assert.Equal(t, kind, got.Content[i].Kind)
			}
			assert.Equal(t, "Let me check.", got.Content[1].Text)
			_, replay, err := convertToCodexResponsesFormat([]*LLMMessage{{Role: LLMMessageRoleAssistant, Content: got.Content}})
			require.NoError(t, err)
			require.Len(t, replay, 4)
			require.NotNil(t, replay[0].OfReasoning)
			require.NotNil(t, replay[1].OfMessage)
			require.NotNil(t, replay[2].OfReasoning)
			require.NotNil(t, replay[3].OfFunctionCall)
			assert.Equal(t, "rs_1", replay[0].OfReasoning.ID)
			assert.Equal(t, "rs_2", replay[2].OfReasoning.ID)
		})
	}
}

func TestOpenAIEndpointUsesResponses(t *testing.T) {
	for _, tc := range []struct {
		name     string
		endpoint LLMEndpoint
		want     bool
	}{
		{"default base URL", LLMEndpoint{}, true},
		{"explicit OpenAI base URL", LLMEndpoint{BaseURL: "https://api.openai.com/v1"}, true},
		{"compatible server", LLMEndpoint{BaseURL: "http://localhost:11434/v1"}, false},
		{"azure", LLMEndpoint{BaseURL: "https://x.openai.azure.com", azureVersion: "2024-06-01"}, false},
		{"streaming disabled", LLMEndpoint{Model: modelDefaultOpenAI, disableStreaming: true}, true},
		{"uncatalogued non-streaming", LLMEndpoint{Model: "custom-model", disableStreaming: true}, false},
		{"audio non-streaming", LLMEndpoint{Model: "gpt-4o-audio-preview", disableStreaming: true}, false},
		{"compatible non-streaming", LLMEndpoint{BaseURL: "http://localhost:11434/v1", disableStreaming: true}, false},
		{"azure non-streaming", LLMEndpoint{BaseURL: "https://x.openai.azure.com", azureVersion: "2024-06-01", disableStreaming: true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.endpoint.usesOpenAIResponses())
		})
	}
}
