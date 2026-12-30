package schema

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"strings"
	"testing"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/stretchr/testify/require"
)

// anthropicToolOrderError applies Anthropic's rule: the message after tool
// calls must start with a result for each.
func anthropicToolOrderError(request string) string {
	var body struct {
		Messages []struct {
			Content []struct {
				Type      string `json:"type"`
				ID        string `json:"id"`
				ToolUseID string `json:"tool_use_id"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(request), &body); err != nil {
		return err.Error()
	}
	for i, msg := range body.Messages {
		unanswered := map[string]bool{}
		for _, block := range msg.Content {
			if block.Type == "tool_use" {
				unanswered[block.ID] = true
			}
		}
		if i+1 < len(body.Messages) {
			for _, block := range body.Messages[i+1].Content {
				if block.Type != "tool_result" {
					break
				}
				delete(unanswered, block.ToolUseID)
			}
		}
		if len(unanswered) > 0 {
			return fmt.Sprintf("messages.%d: `tool_use` ids were found without `tool_result` blocks immediately after: %v", i, unanswered)
		}
	}
	return ""
}

// A saved conversation in which a tool's screenshots precede the results of
// the turn that took them is usable again, in every way it can go on, without
// running the tools again or changing what was saved.
func TestSavedConversationToolResultsFirst(t *testing.T) {
	var requests func() []string
	config, env, requests := compactionProvider(t, func(n int, w http.ResponseWriter, _ *http.Request) {
		if problem := anthropicToolOrderError(requests()[n-1]); problem != "" {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"type": "error", "error": map[string]any{"type": "invalid_request_error", "message": problem}})
			return
		}
		compactionReply(w, "done", "")
	})

	content := func(field string, blocks ...any) dagql.Selector {
		input, err := (dagql.ArrayInput[dagql.InputObject[core.LLMContentBlockInput]]{}).Decoder().DecodeInput(blocks)
		require.NoError(t, err)
		return dagql.Selector{Field: field, Args: []dagql.NamedInput{{Name: "content", Value: input}}}
	}
	call := func(id string) map[string]any {
		return map[string]any{"kind": "TOOL_CALL", "toolName": "ListServices", "callId": id, "arguments": "{}"}
	}
	result := func(id, text string, errored bool) dagql.Selector {
		return dagql.Selector{Field: "withToolResult", Args: []dagql.NamedInput{
			{Name: "callId", Value: dagql.String(id)}, {Name: "content", Value: dagql.String(text)}, {Name: "errored", Value: dagql.Boolean(errored)},
		}}
	}
	sels := []dagql.Selector{
		compactionSeed()[0],
		promptSelector("earlier task"), content("withResponse", map[string]any{"kind": "TEXT", "text": "earlier answer"}),
		promptSelector("show me"), content("withResponse", call("check"), call("shots")),
	}
	for width := range 4 {
		var buf bytes.Buffer
		require.NoError(t, png.Encode(&buf, image.NewGray(image.Rect(0, 0, width+1, 1))))
		sels = append(sels, content("withContent", map[string]any{"kind": "IMAGE", "mimeType": "image/png", "data": dagql.Bytes(buf.Bytes())}))
	}
	sels = append(sels, result("check", "check failed", true), result("shots", "Continuing from the returned conversation.", false))

	ctx, dag, _ := newLiveLLMMetadataTest(t, false, config, env)
	var saved dagql.ObjectResult[*core.LLM]
	require.NoError(t, dag.Select(ctx, dag.Root(), &saved, sels...))
	recipe, err := saved.RecipeID(ctx)
	require.NoError(t, err)

	for name, next := range map[string][]dagql.Selector{
		"step":              {{Field: "step"}},
		"steer":             {promptSelector("go on"), {Field: "step"}},
		"later turns":       {{Field: "step"}, promptSelector("go on"), {Field: "step"}},
		"compact":           {{Field: "compact"}, {Field: "step"}},
		"compact when idle": {{Field: "step"}, {Field: "compact"}},
		"compact by a step": {thresholdSelector(1), {Field: "step"}},
	} {
		t.Run(name, func(t *testing.T) {
			// Load it into another session, as when resuming.
			ctx, dag, srv := newLiveLLMMetadataTest(t, false, config, env)
			loaded, err := dag.Load(ctx, recipe)
			require.NoError(t, err)
			before := len(requests())
			var stepped dagql.ObjectResult[*core.LLM]
			require.NoError(t, dag.Select(ctx, loaded, &stepped, next...))
			require.Zero(t, srv.serviceLookups.Load(), "no tool runs again")
			wire := requests()[before:]
			require.NotEmpty(t, wire)
			require.Equal(t, 4, strings.Count(wire[0], `"type":"image"`))
			require.Contains(t, wire[0], `"is_error":true`)

			history := stepped.Self().MessageHistory(true)
			require.Greater(t, len(history), len(saved.Self().Messages))
			for i, msg := range saved.Self().Messages {
				require.Equal(t, msg.Content, history[i].Content, "the saved order is unchanged")
			}
		})
	}
}
