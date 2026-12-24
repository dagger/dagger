package core

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genai"
)

// A turn cut short has to surface as a ModelFinishedError even when partial
// content streamed before it stopped, so each provider's reason check is
// exercised on its own rather than through a live client.

func TestAnthropicStoppedCleanly(t *testing.T) {
	for _, reason := range []anthropic.StopReason{
		anthropic.StopReasonEndTurn,
		anthropic.StopReasonToolUse,
		anthropic.StopReasonStopSequence,
		anthropic.StopReasonPauseTurn,
		"",                        // not reported
		"some_reason_added_later", // unknown reasons stay usable
	} {
		assert.True(t, anthropicStoppedCleanly(reason), "reason %q should be clean", reason)
	}

	for _, reason := range []anthropic.StopReason{
		anthropic.StopReasonRefusal,
		anthropic.StopReasonMaxTokens,
		"model_context_window_exceeded",
	} {
		assert.False(t, anthropicStoppedCleanly(reason), "reason %q should end the turn", reason)
	}
}

func TestOpenAIFinishedCleanly(t *testing.T) {
	for _, reason := range []string{"stop", "tool_calls", "function_call", ""} {
		assert.True(t, openAIFinishedCleanly(reason), "reason %q should be clean", reason)
	}

	for _, reason := range []string{"length", "content_filter"} {
		assert.False(t, openAIFinishedCleanly(reason), "reason %q should end the turn", reason)
	}
}

// The provider charges for a turn cut short like for any other. Anthropic's is
// covered on the wire by TestAgentKeepsTruncatedHandoffUsage.
func TestModelFinishedErrorKeepsUsage(t *testing.T) {
	const (
		chatUsage     = `"usage":{"prompt_tokens":100,"completion_tokens":7,"total_tokens":107,"prompt_tokens_details":{"cached_tokens":60}}`
		responseUsage = `"usage":{"input_tokens":100,"output_tokens":7,"total_tokens":107,"input_tokens_details":{"cached_tokens":60}}`
		incomplete    = `{"id":"r","object":"response","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[],` + responseUsage + `}`
	)
	want := LLMTokenUsage{InputTokens: 40, CachedTokenReads: 60, OutputTokens: 7, TotalTokens: 107}
	chat := func(ep *LLMEndpoint) LLMClient { return newOpenAIClient(ep, "", ep.disableStreaming) }
	respond := func(ep *LLMEndpoint) LLMClient { return newOpenAIResponsesClient(ep) }
	for _, tc := range []struct {
		name, body, reason string
		client             func(*LLMEndpoint) LLMClient
		disableStreaming   bool
	}{
		{"chat", `{"id":"c","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"partial"},"finish_reason":"length"}],` + chatUsage + `}`, "length", chat, true},
		{"chat stream", `data: {"id":"c","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"partial"},"finish_reason":"length"}]}` + "\n\n" +
			`data: {"id":"c","object":"chat.completion.chunk","choices":[],` + chatUsage + "}\n\ndata: [DONE]\n\n", "length", chat, false},
		{"responses", incomplete, "max_output_tokens", respond, true},
		{"responses stream", `data: {"type":"response.incomplete","response":` + incomplete + "}\n\n", "max_output_tokens", respond, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				contentType := "text/event-stream"
				if tc.disableStreaming {
					contentType = "application/json"
				}
				w.Header().Set("Content-Type", contentType)
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(server.Close)
			// A tool keeps the non-streaming path in use.
			tools := []LLMTool{{Name: "read", Schema: map[string]any{"type": "object"}}}
			client := tc.client(&LLMEndpoint{Model: "gpt-5", Provider: OpenAI, BaseURL: server.URL, disableStreaming: tc.disableStreaming})
			_, err := client.SendQuery(t.Context(), llmTestHistory(), tools, &LLMCallOpts{})
			var finished *ModelFinishedError
			require.ErrorAs(t, err, &finished)
			assert.Equal(t, tc.reason, finished.Reason)
			assert.Equal(t, want, finished.TokenUsage)
		})
	}

	t.Run("genai", func(t *testing.T) {
		stream := func(yield func(*genai.GenerateContentResponse, error) bool) {
			yield(&genai.GenerateContentResponse{
				UsageMetadata: &genai.GenerateContentResponseUsageMetadata{},
				Candidates: []*genai.Candidate{{
					FinishReason: genai.FinishReasonMaxTokens,
					Content:      &genai.Content{Parts: []*genai.Part{{Text: "partial"}}},
				}},
			}, nil)
		}
		c := &GenaiClient{endpoint: &LLMEndpoint{}}
		_, _, err := c.processStreamResponse(stream, newDisplayPhases(t.Context(), "", nil),
			func(*genai.GenerateContentResponseUsageMetadata) LLMTokenUsage { return want })
		var finished *ModelFinishedError
		require.ErrorAs(t, err, &finished)
		assert.Equal(t, want, finished.TokenUsage)
	})
}

func TestGenaiFinishedCleanly(t *testing.T) {
	// Empty is the common case: Gemini reports a finish reason only on the last
	// streamed chunk.
	for _, reason := range []genai.FinishReason{
		"",
		genai.FinishReasonStop,
		genai.FinishReasonUnspecified,
	} {
		assert.True(t, genaiFinishedCleanly(reason), "reason %q should be clean", reason)
	}

	for _, reason := range []genai.FinishReason{
		genai.FinishReasonSafety,
		genai.FinishReasonMaxTokens,
		genai.FinishReasonRecitation,
		genai.FinishReasonBlocklist,
		genai.FinishReasonProhibitedContent,
		genai.FinishReasonMalformedFunctionCall,
		genai.FinishReasonOther,
	} {
		assert.False(t, genaiFinishedCleanly(reason), "reason %q should end the turn", reason)
	}
}
