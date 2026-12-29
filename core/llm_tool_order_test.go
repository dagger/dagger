package core

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func toolOrderCalls(ids ...string) *LLMMessage {
	msg := &LLMMessage{Role: LLMMessageRoleAssistant}
	for _, id := range ids {
		msg.Content = append(msg.Content, &LLMContentBlock{Kind: LLMContentToolCall, CallID: id, ToolName: "tool-" + id, Arguments: JSON(`{}`)})
	}
	return msg
}

func toolOrderUser(blocks ...*LLMContentBlock) *LLMMessage {
	return &LLMMessage{Role: LLMMessageRoleUser, Content: blocks}
}

func toolOrderText(text string) *LLMContentBlock {
	return &LLMContentBlock{Kind: LLMContentText, Text: text}
}

func toolOrderImage(data string) *LLMContentBlock {
	return &LLMContentBlock{Kind: LLMContentImage, MIMEType: "image/png", Data: []byte(data)}
}

func toolOrderResult(id, text string) *LLMContentBlock {
	return &LLMContentBlock{Kind: LLMContentToolResult, CallID: id, Text: text}
}

// screenshotTurn is what a step records when, of two parallel calls, one
// fails and the other returns a conversation with four screenshots added.
func screenshotTurn() []*LLMMessage {
	failed := toolOrderResult("check", "check failed")
	failed.Errored = true
	return []*LLMMessage{
		toolOrderUser(toolOrderText("show me")),
		toolOrderCalls("check", "shots"),
		toolOrderUser(toolOrderImage("one")),
		toolOrderUser(toolOrderImage("two")),
		toolOrderUser(toolOrderImage("three")),
		toolOrderUser(toolOrderImage("four")),
		toolOrderUser(failed),
		toolOrderUser(toolOrderResult("shots", "Continuing from the returned conversation.")),
	}
}

// describeToolOrder writes each message as its blocks' texts, media and IDs.
func describeToolOrder(messages []*LLMMessage) []string {
	var described []string
	for _, msg := range messages {
		var blocks []string
		for _, block := range msg.Content {
			switch block.Kind {
			case LLMContentToolCall:
				blocks = append(blocks, "call "+block.CallID)
			case LLMContentToolResult:
				blocks = append(blocks, "result "+block.CallID)
			case LLMContentImage:
				blocks = append(blocks, "image "+string(block.Data))
			default:
				blocks = append(blocks, block.Text)
			}
		}
		described = append(described, strings.Join(blocks, " | "))
	}
	return described
}

func cloneToolOrder(messages []*LLMMessage) []*LLMMessage {
	clones := make([]*LLMMessage, len(messages))
	for i, msg := range messages {
		clones[i] = msg.Clone()
	}
	return clones
}

func TestRenderMessagesForModelToolResultsFirst(t *testing.T) {
	t.Parallel()

	reply := newTextMessage(LLMMessageRoleAssistant, "done")
	followUp := toolOrderUser(toolOrderText("thanks"))
	stored := append(screenshotTurn(), reply, followUp)
	before := cloneToolOrder(stored)

	rendered := renderMessagesForModel(stored)
	require.Equal(t, []string{
		"show me", "call check | call shots", "result check", "result shots",
		"image one", "image two", "image three", "image four", "done", "thanks",
	}, describeToolOrder(rendered))
	for _, msg := range rendered {
		require.Contains(t, stored, msg, "messages move whole, with their errors, media and IDs")
	}
	require.Equal(t, before, stored, "rendering must not change the stored history")

	// A history already in order is returned as is, not copied.
	again := renderMessagesForModel(rendered)
	require.Same(t, &rendered[0], &again[0])

	for name, history := range map[string][]*LLMMessage{
		"no calls":           {stored[0], reply, stored[2], followUp},
		"no calls, a result": {stored[0], reply, stored[2], stored[6]},
		"no results":         stored[:6],
		"next turn's result": {stored[1], stored[2], reply, stored[6]},
		"empty":              nil,
	} {
		require.Equal(t, describeToolOrder(history), describeToolOrder(renderMessagesForModel(history)), name)
	}

	// Every turn is put in order by itself.
	turns := append(screenshotTurn(), screenshotTurn()...)
	require.Equal(t, slices.Repeat(describeToolOrder(renderMessagesForModel(screenshotTurn())), 2),
		describeToolOrder(renderMessagesForModel(turns)))
}

// Refreshing an agent's modules can add a system prompt after the call that
// did it. It must not hide the results behind it, nor the media in between.
func TestRenderMessagesForModelToolResultsFirstSystemPrompt(t *testing.T) {
	t.Parallel()

	system := newTextMessage(LLMMessageRoleSystem, "new instructions")
	rendered := renderMessagesForModel([]*LLMMessage{
		toolOrderCalls("a", "b"), system, toolOrderUser(toolOrderImage("one")),
		toolOrderUser(toolOrderResult("a", "ok")), toolOrderUser(toolOrderResult("b", "ok")),
	})
	require.Equal(t, []string{"call a | call b", "result a", "result b", "new instructions", "image one"}, describeToolOrder(rendered))
	require.Same(t, system, rendered[3])
}

// An agent message injected mid-turn is attributed, then follows the results.
func TestRenderMessagesForModelToolResultsFirstAttributed(t *testing.T) {
	t.Parallel()

	injected := toolOrderUser(toolOrderText("status?"))
	injected.Origin = &LLMMessageOrigin{Kind: LLMMessageOriginAgent, AgentName: "scout", Ref: "#1"}
	picture := toolOrderUser(toolOrderImage("one"))
	picture.Origin = &LLMMessageOrigin{Kind: LLMMessageOriginAgent, AgentName: "scout", Ref: "#2"}
	result := toolOrderUser(toolOrderResult("call", "ok"))

	rendered := renderMessagesForModel([]*LLMMessage{toolOrderCalls("call"), injected, picture, result})
	require.Same(t, result, rendered[1])
	require.Equal(t, []string{
		"call call", "result call",
		"[message #1 from agent \"scout\"]\n\nstatus?",
		"[message #2 from agent \"scout\"] | image one",
	}, describeToolOrder(rendered))
	require.Equal(t, injected.Origin, rendered[2].Origin)
	require.Equal(t, picture.Origin, rendered[3].Origin)
}

// The results of messages that mix them with other content come first too,
// without changing how many messages there are.
func TestRenderMessagesForModelToolResultsFirstMixed(t *testing.T) {
	t.Parallel()

	text, image, result := toolOrderText, toolOrderImage, toolOrderResult
	for name, tc := range map[string]struct{ stored, want []*LLMMessage }{
		"one": {
			[]*LLMMessage{toolOrderUser(text("note"), result("a", ""))},
			[]*LLMMessage{toolOrderUser(result("a", ""), text("note"))},
		},
		"interleaved": {
			[]*LLMMessage{toolOrderUser(text("1"), result("a", ""), image("2"), result("b", ""), text("3"))},
			[]*LLMMessage{toolOrderUser(result("a", ""), result("b", ""), text("1"), image("2"), text("3"))},
		},
		"followed by a result": {
			[]*LLMMessage{toolOrderUser(result("a", ""), text("1")), toolOrderUser(result("b", ""))},
			[]*LLMMessage{toolOrderUser(result("a", ""), result("b", "")), toolOrderUser(text("1"))},
		},
		"preceded by a result": {
			[]*LLMMessage{toolOrderUser(result("a", "")), toolOrderUser(result("b", ""), text("1"))},
			[]*LLMMessage{toolOrderUser(result("a", ""), result("b", "")), toolOrderUser(text("1"))},
		},
		"all mixed, after an image": {
			[]*LLMMessage{toolOrderUser(image("1")), toolOrderUser(text("2"), result("a", "")), toolOrderUser(result("b", ""), text("3"))},
			[]*LLMMessage{toolOrderUser(result("a", ""), result("b", ""), image("1")), toolOrderUser(text("2")), toolOrderUser(text("3"))},
		},
		"after a system prompt": {
			[]*LLMMessage{newTextMessage(LLMMessageRoleSystem, "s"), toolOrderUser(text("1"), result("a", ""))},
			[]*LLMMessage{toolOrderUser(result("a", ""), text("1")), newTextMessage(LLMMessageRoleSystem, "s")},
		},
		"some mixed": {
			[]*LLMMessage{toolOrderUser(text("1"), result("a", "")), toolOrderUser(result("b", "")), toolOrderUser(image("2")), toolOrderUser(result("c", "")), toolOrderUser(result("d", ""))},
			[]*LLMMessage{toolOrderUser(result("a", ""), result("b", "")), toolOrderUser(result("c", "")), toolOrderUser(result("d", "")), toolOrderUser(text("1")), toolOrderUser(image("2"))},
		},
	} {
		t.Run(name, func(t *testing.T) {
			calls := toolOrderCalls("a", "b", "c", "d")
			stored := append([]*LLMMessage{calls}, tc.stored...)
			before := cloneToolOrder(stored)
			rendered := renderMessagesForModel(stored)
			require.Equal(t, describeToolOrder(append([]*LLMMessage{calls}, tc.want...)), describeToolOrder(rendered))
			require.Len(t, rendered, len(stored))
			require.Equal(t, before, stored, "rendering must not change the stored history")
		})
	}

	// The attribution stays with the content, not the result.
	mixed := toolOrderUser(result("a", ""), text("status?"))
	mixed.Origin = &LLMMessageOrigin{Kind: LLMMessageOriginAgent, AgentName: "scout", Ref: "#1"}
	rendered := renderMessagesForModel([]*LLMMessage{toolOrderCalls("a", "b"), mixed, toolOrderUser(result("b", ""))})
	require.Equal(t, []string{"call a | call b", "result a | result b", "[message #1 from agent \"scout\"] | status?"}, describeToolOrder(rendered))
	require.Nil(t, rendered[1].Origin)
	require.Equal(t, mixed.Origin, rendered[2].Origin)
}

// A recording made in the old order still replays: both sides of the
// comparison are rendered the same way.
func TestRecordedResponseToolResultsFirst(t *testing.T) {
	for name, turn := range map[string][]*LLMMessage{
		"screenshots": screenshotTurn(),
		"mixed": {
			toolOrderUser(toolOrderText("show me")), toolOrderCalls("a", "b"),
			toolOrderUser(toolOrderText("note"), toolOrderResult("a", "ok")), toolOrderUser(toolOrderResult("b", "ok")),
		},
	} {
		t.Run(name, func(t *testing.T) {
			recording := slices.Concat(turn, []*LLMMessage{
				newTextMessage(LLMMessageRoleAssistant, "a picture"),
				toolOrderUser(toolOrderText("thanks")), newTextMessage(LLMMessageRoleAssistant, "you're welcome"),
			})
			_, ctx := recordingTestRecorder(t)
			provider := newRecordedResponseProvider(recording)
			response, err := provider.SendQuery(ctx, renderMessagesForModel(recording[:len(turn)]), nil, nil)
			require.NoError(t, err)
			require.Equal(t, "a picture", response.TextContent())
			response, err = provider.SendQuery(ctx, renderMessagesForModel(recording[:len(turn)+2]), nil, nil)
			require.NoError(t, err)
			require.Equal(t, "you're welcome", response.TextContent())
		})
	}
}

// wireToolOrder lists what a request sends after the call "shots", as
// "<message>:<kind>", with numbers counting from the message after it.
func wireToolOrder(t *testing.T, messages []map[string]any) []string {
	t.Helper()
	start := slices.IndexFunc(messages, func(msg map[string]any) bool { return strings.Contains(fmt.Sprint(msg), "tool-shots") })
	require.NotEqual(t, -1, start)
	var order []string
	for i, msg := range messages[start+1:] {
		parts, ok := msg["content"].([]any)
		if !ok {
			parts, ok = msg["parts"].([]any)
		}
		if !ok || msg["role"] == "tool" || msg["type"] == "function_call_output" {
			parts = []any{msg}
		}
		for _, part := range parts {
			text, err := json.Marshal(part)
			require.NoError(t, err)
			kind := "other"
			for _, id := range []string{"check", "shots"} {
				if strings.Contains(string(text), `"`+id+`"`) {
					kind = "result " + id
				}
			}
			for _, image := range []string{"one", "two", "three", "four"} {
				if strings.Contains(string(text), base64.StdEncoding.EncodeToString([]byte(image))) {
					kind = "image " + image
				}
			}
			order = append(order, fmt.Sprintf("%d:%s", i, kind))
		}
	}
	return order
}

// Check the requests providers get, both as they were sent before and now.
func TestToolResultsFirstOnTheWire(t *testing.T) {
	merged := []string{"0:result check", "0:result shots", "0:image one", "0:image two", "0:image three", "0:image four"}
	separate := []string{"0:result check", "1:result shots", "2:image one", "3:image two", "4:image three", "5:image four"}
	for _, tc := range []struct {
		name      string
		endpoint  LLMEndpoint
		messages  string
		old, want []string
	}{
		{
			name:     "anthropic",
			endpoint: LLMEndpoint{Provider: Anthropic, Model: "claude-sonnet-4-6", Key: "key"},
			messages: "messages",
			old:      []string{"0:image one", "0:image two", "0:image three", "0:image four", "0:result check", "0:result shots"},
			want:     merged,
		},
		{
			name:     "openai responses",
			endpoint: LLMEndpoint{Provider: OpenAI, Model: "gpt-6.1-sol", Key: "key"},
			messages: "input",
			old:      []string{"0:image one", "1:image two", "2:image three", "3:image four", "4:result check", "5:result shots"},
			want:     separate,
		},
		{
			name:     "openai chat",
			endpoint: LLMEndpoint{Provider: Local, Model: "llama", Key: "key", apiCompat: "openai"},
			messages: "messages",
			old:      []string{"0:image one", "1:image two", "2:image three", "3:image four", "4:result check", "5:result shots"},
			want:     separate,
		},
		{
			name:     "google",
			endpoint: LLMEndpoint{Provider: Google, Model: "gemini-2.5-pro", Key: "key"},
			messages: "contents",
			old:      []string{"0:image one", "1:image two", "2:image three", "3:image four", "4:result check", "4:result shots"},
			want:     []string{"0:result check", "0:result shots", "1:image one", "2:image two", "3:image three", "4:image four"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := make(chan map[string]json.RawMessage, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
				}
				requests <- request
				w.WriteHeader(http.StatusBadRequest) // only the request matters
			}))
			t.Cleanup(server.Close)
			client := wireTestClient(t, tc.endpoint, server.URL)
			sent := func(history []*LLMMessage) []string {
				t.Helper()
				_, err := client.SendQuery(t.Context(), history, nil, &LLMCallOpts{})
				require.Error(t, err)
				var messages []map[string]any
				require.NoError(t, json.Unmarshal((<-requests)[tc.messages], &messages))
				return wireToolOrder(t, messages)
			}
			require.Equal(t, tc.old, sent(renderAttribution(screenshotTurn())))
			require.Equal(t, tc.want, sent(renderMessagesForModel(screenshotTurn())))
		})
	}
}

// Copilot bills requests by who made them. Content a tool added is sent after
// its result, but isn't a new prompt.
func TestCopilotInitiatorToolResultsFirst(t *testing.T) {
	steered := append(screenshotTurn(), toolOrderUser(toolOrderText("also check the docs")))
	for want, history := range map[string][]*LLMMessage{
		"agent": screenshotTurn(),
		"user":  steered,
	} {
		headers := make(chan http.Header, 1)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			headers <- r.Header
			w.WriteHeader(http.StatusBadRequest)
		}))
		t.Cleanup(server.Close)
		client := wireTestClient(t, LLMEndpoint{Provider: GitHubCopilot, Model: "gpt-5.4", IsOAuth: true, AuthToken: "token"}, server.URL)
		_, err := client.SendQuery(t.Context(), renderMessagesForModel(history), nil, &LLMCallOpts{})
		require.Error(t, err)
		require.Equal(t, want, (<-headers).Get("X-Initiator"))
	}
}
