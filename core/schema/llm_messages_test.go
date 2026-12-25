package schema

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/stretchr/testify/require"
)

func promptSelector(text string) dagql.Selector {
	return dagql.Selector{Field: "withPrompt", Args: []dagql.NamedInput{{Name: "prompt", Value: dagql.String(text)}}}
}

// How a summary reads depends on the reader's schema, whichever schema the
// message was obtained in.
func TestSummaryReadByOlderSchema(t *testing.T) {
	config, env, _ := compactionProvider(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
		compactionReply(w, "the handoff", "")
	})
	ctx, srv, agents, _ := compactionSession(t, config, env)
	var base dagql.ObjectResult[*core.LLM]
	require.NoError(t, srv.Select(ctx, srv.Root(), &base, compactionSeed()...))
	agent, err := spawnIdentityAgent(ctx, srv, base)
	require.NoError(t, err)
	msg, err := agents.Send(ctx, agent, "task", "")
	require.NoError(t, err)
	_, err = agents.MessageResponse(ctx, msg)
	require.NoError(t, err)
	var id core.AgentID
	require.NoError(t, srv.Select(ctx, agent, &id, dagql.Selector{Field: "compact"}))
	var snapshot dagql.ObjectResult[*core.LLM]
	require.NoError(t, srv.Select(ctx, agent, &snapshot, dagql.Selector{Field: "snapshot"}))

	const older, newer call.View = "v1.0.0", "v1.0.1"
	type message struct {
		Role       string
		Content    []struct{ Kind, Text string }
		TokenUsage struct{ TotalTokens int }
	}
	srv.SetNodeLoader(nil) // the fixture has no module dependencies to resolve
	read := func(t *testing.T, view call.View, id *call.ID) (msg message) {
		t.Helper()
		encoded, err := id.Encode()
		require.NoError(t, err)
		srv.View = view
		defer func() { srv.View = "" }()
		res, err := srv.Query(ctx, fmt.Sprintf(`{node(id: %q) {... on LLMMessage {role content {kind text} tokenUsage {totalTokens}}}}`, encoded), nil)
		require.NoError(t, err)
		data, err := json.Marshal(res["node"])
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(data, &msg))
		return msg
	}
	for name, parent := range map[string]dagql.AnyObjectResult{"LLM": snapshot, "Agent": agent} {
		for _, from := range []call.View{newer, older} {
			t.Run(fmt.Sprintf("%s/%s", name, from), func(t *testing.T) {
				var msgs []dagql.ObjectResult[*core.LLMMessage]
				require.NoError(t, srv.Select(ctx, parent, &msgs, dagql.Selector{Field: "messages", View: from}))
				require.Len(t, msgs, 2)
				id, err := msgs[1].ID()
				require.NoError(t, err)
				for range 2 { // neither view's answer may be served to the other
					got := read(t, newer, id)
					require.Equal(t, "SUMMARY", got.Role)
					require.Equal(t, "the handoff", got.Content[0].Text)
					require.Equal(t, 999, got.TokenUsage.TotalTokens)

					got = read(t, older, id)
					require.Equal(t, "USER", got.Role)
					require.Len(t, got.Content, 1)
					require.Equal(t, "TEXT", got.Content[0].Kind)
					require.Regexp(t, `^\[Previous conversation summary\. Background only[^\n]*\n\nthe handoff$`, got.Content[0].Text)
					require.Zero(t, got.TokenUsage.TotalTokens)
				}
				// Everything else reads the same.
				id, err = msgs[0].ID()
				require.NoError(t, err)
				require.Equal(t, read(t, newer, id), read(t, older, id))
			})
		}
		for _, view := range []call.View{older, newer} {
			var usage dagql.ObjectResult[*core.LLMTokenUsage]
			require.NoError(t, srv.Select(ctx, parent, &usage, dagql.Selector{Field: "tokenUsage", View: view}))
			require.EqualValues(t, 2*999, usage.Self().TotalTokens, "cumulative usage counts the handoff in every view")
		}
	}
}

// A follower reads the whole archive again after every step.
func TestFullHistorySharesMedia(t *testing.T) {
	ctx, srv := newNestingTestServer(t, "")
	media := make([]byte, 1<<20)
	blocks := func(raw ...any) dagql.Input {
		input, err := (dagql.ArrayInput[dagql.InputObject[core.LLMContentBlockInput]]{}).Decoder().DecodeInput(raw)
		require.NoError(t, err)
		return input
	}
	document := map[string]any{"kind": "DOCUMENT", "mimeType": "application/pdf", "data": dagql.Bytes(media)}
	var llm dagql.ObjectResult[*core.LLM]
	require.NoError(t, srv.Select(ctx, srv.Root(), &llm,
		dagql.Selector{Field: "llm", Args: []dagql.NamedInput{{Name: "model", Value: dagql.Opt(dagql.String("test-model"))}}},
		promptSelector("look"),
		dagql.Selector{Field: "withResponse", Args: []dagql.NamedInput{{Name: "content", Value: blocks(
			map[string]any{"kind": "TOOL_CALL", "toolName": "shot", "callId": "one", "arguments": "{}"})}}},
		dagql.Selector{Field: "withToolResult", Args: []dagql.NamedInput{
			{Name: "callId", Value: dagql.String("one")}, {Name: "content", Value: dagql.String("page")},
			{Name: "errored", Value: dagql.Boolean(false)}, {Name: "blocks", Value: blocks(document)},
		}},
		dagql.Selector{Field: "withResponse", Args: []dagql.NamedInput{{Name: "content", Value: blocks(map[string]any{"kind": "TEXT", "text": "seen"})}}},
		dagql.Selector{Field: "withCompactionSummary", Args: []dagql.NamedInput{{Name: "summary", Value: dagql.String("handoff")}}},
	))
	original := llm.Self().MessageHistory(true)[2]
	require.Nil(t, original.TokenUsage)
	for i := range 3 {
		var msgs []dagql.ObjectResult[*core.LLMMessage]
		require.NoError(t, srv.Select(ctx, llm, &msgs, dagql.Selector{Field: "messages", Args: []dagql.NamedInput{{Name: "includeCompacted", Value: dagql.Boolean(true)}}}))
		require.Len(t, msgs, 5+i)
		archived := msgs[2].Self()
		require.True(t, archived.Compacted)
		require.Same(t, &original.Content[0].Content[0].Data[0], &archived.Content[0].Content[0].Data[0])
		for _, msg := range msgs {
			var usage dagql.ObjectResult[*core.LLMTokenUsage]
			require.NoError(t, srv.Select(ctx, msg, &usage, dagql.Selector{Field: "tokenUsage"}))
			require.NotNil(t, usage.Self())
			require.Zero(t, *usage.Self())
		}
		require.Nil(t, original.TokenUsage)
		require.NoError(t, srv.Select(ctx, llm, &llm, promptSelector(fmt.Sprintf("next %d", i))))
	}
}
