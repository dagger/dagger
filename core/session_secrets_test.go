package core

import (
	"testing"

	"github.com/dagger/dagger/dagql"
	"github.com/stretchr/testify/require"
)

func TestSessionSecretsRecord(t *testing.T) {
	secrets := NewSessionSecrets()
	secrets.Record(nil)
	secrets.Record([]byte(""))
	secrets.Record([]byte(" \n\t"))
	const s = "a b\nc\td"
	require.Equal(t, s, secrets.Scrub(s), "empty and whitespace-only values are not recorded")

	secrets.Record([]byte("hunter2"))
	require.Equal(t, "a *** b", secrets.Scrub("a hunter2 b"))

	var none *SessionSecrets
	none.Record([]byte("hunter2"))
	require.Equal(t, "a hunter2 b", none.Scrub("a hunter2 b"))
}

func TestToolResultSelectorsScrubResolvedSecrets(t *testing.T) {
	secrets := NewSessionSecrets()
	ctx := ContextWithQuery(t.Context(), &Query{Server: &mockServer{sessionSecrets: secrets}})

	// Resolve a secret in the session, as withSecretVariable, a mounted
	// secret or the Secret.plaintext API would.
	plaintext, err := (&Secret{PlaintextVal: []byte("hunter2-resolved")}).Plaintext(ctx)
	require.NoError(t, err)
	require.Equal(t, "hunter2-resolved", string(plaintext))

	sessionSecrets, err := currentSessionSecrets(ctx)
	require.NoError(t, err)
	require.Same(t, secrets, sessionSecrets)

	toolCall := &LLMMessage{
		Role: LLMMessageRoleAssistant,
		Content: []*LLMContentBlock{{
			Kind:     LLMContentToolCall,
			CallID:   "call-1",
			ToolName: "eval",
		}},
	}
	result := func() *LLMMessage {
		return &LLMMessage{
			Role: LLMMessageRoleUser,
			Content: []*LLMContentBlock{{
				Kind:   LLMContentToolResult,
				CallID: "call-1",
				Text:   "token=hunter2-resolved other=never-resolved",
				Content: []*LLMContentBlock{
					{Kind: LLMContentText, Text: "again hunter2-resolved"},
					{Kind: LLMContentImage, MIMEType: "image/png", Data: []byte("hunter2-resolved")},
				},
			}},
		}
	}

	t.Run("attached result records scrubbed content", func(t *testing.T) {
		msg := result()
		sels, err := toolResultSelectors(&LLM{Messages: []*LLMMessage{toolCall}}, []*LLMMessage{msg}, nil, sessionSecrets)
		require.NoError(t, err)
		require.Len(t, sels, 1)
		require.Equal(t, "withToolResult", sels[0].Field)
		require.Equal(t, "content", sels[0].Args[1].Name)
		// The resolved secret is scrubbed; a value the session never resolved
		// is left alone.
		require.Equal(t, dagql.NewString("token=*** other=never-resolved"), sels[0].Args[1].Value)

		require.Equal(t, "blocks", sels[0].Args[3].Name)
		blocks := sels[0].Args[3].Value.(dagql.ArrayInput[dagql.InputObject[LLMContentBlockInput]])
		require.Len(t, blocks, 2)
		require.Equal(t, "again ***", blocks[0].Value.Text)
		// Media bytes are not text: they are passed through as they are.
		require.Equal(t, []byte("hunter2-resolved"), []byte(blocks[1].Value.Data.Value))

		// The dispatched result itself is not mutated.
		require.Equal(t, "token=hunter2-resolved other=never-resolved", msg.Content[0].Text)
		require.Equal(t, "again hunter2-resolved", msg.Content[0].Content[0].Text)
	})

	t.Run("continuation fallback records scrubbed content", func(t *testing.T) {
		sels, err := toolResultSelectors(&LLM{}, []*LLMMessage{result()}, map[string]string{"call-1": "eval"}, sessionSecrets)
		require.NoError(t, err)
		require.Len(t, sels, 1)
		require.Equal(t, "withContent", sels[0].Field)
		inputs := sels[0].Args[0].Value.(dagql.ArrayInput[dagql.InputObject[LLMContentBlockInput]])
		require.Len(t, inputs, 3)
		require.Equal(t, "[continued via tool eval]\ntoken=*** other=never-resolved", inputs[0].Value.Text)
		require.Equal(t, "again ***", inputs[1].Value.Text)

		textOnly := &LLMMessage{Role: LLMMessageRoleUser, Content: []*LLMContentBlock{{
			Kind:   LLMContentToolResult,
			CallID: "call-1",
			Text:   "hunter2-resolved",
		}}}
		sels, err = toolResultSelectors(&LLM{}, []*LLMMessage{textOnly}, map[string]string{"call-1": "eval"}, sessionSecrets)
		require.NoError(t, err)
		require.Equal(t, "withPrompt", sels[0].Field)
		require.Equal(t, dagql.NewString("[continued via tool eval]\n***"), sels[0].Args[0].Value)
	})

	t.Run("an errored result's display span status is scrubbed", func(t *testing.T) {
		sr, spanCtx := recordingTestRecorder(t)
		spanCtx = ContextWithQuery(spanCtx, &Query{Server: &mockServer{sessionSecrets: secrets}})
		spanCtx, span := Tracer(spanCtx).Start(spanCtx, "eval")
		displays := map[string]toolCallDisplay{"call-1": {Ctx: spanCtx, Span: span}}
		endToolCallDisplay(displays, "call-1", true, "failed: hunter2-resolved never-resolved")
		ended := sr.Ended()
		require.NotEmpty(t, ended)
		require.Equal(t, "failed: *** never-resolved", ended[len(ended)-1].Status().Description)
	})

	t.Run("a session that resolved nothing scrubs nothing", func(t *testing.T) {
		sels, err := toolResultSelectors(nil, []*LLMMessage{result()}, nil, NewSessionSecrets())
		require.NoError(t, err)
		require.Equal(t, dagql.NewString("token=hunter2-resolved other=never-resolved"), sels[0].Args[1].Value)
	})
}
