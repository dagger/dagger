package core

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	telemetry "github.com/dagger/otel-go"
	"github.com/stretchr/testify/require"
	sdklog "go.opentelemetry.io/otel/sdk/log"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/dagui"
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

	// A secret JSON escapes is scrubbed escaped too, as it appears in a
	// JSON-encoded result.
	const key = "-----BEGIN KEY-----\nabc\"<123>\n-----END KEY-----\n"
	secrets.Record([]byte(key))
	encoded, err := json.Marshal([]string{key})
	require.NoError(t, err)
	require.Equal(t, `["***"]`, secrets.Scrub(string(encoded)))
	require.Equal(t, "raw: ***", secrets.Scrub("raw: "+key))

	var none *SessionSecrets
	none.Record([]byte("hunter2"))
	require.Equal(t, "a hunter2 b", none.Scrub("a hunter2 b"))
}

func TestScrubSessionSecretsWriter(t *testing.T) {
	secrets := NewSessionSecrets()
	ctx := ContextWithQuery(t.Context(), &Query{Server: &mockServer{sessionSecrets: secrets}})

	var buf strings.Builder
	w := ScrubSessionSecretsWriter(ctx, &buf)
	_, err := io.WriteString(w, "before: hunter2\n")
	require.NoError(t, err)
	// A secret resolved after the writer was made, as a running snippet
	// resolves one, is scrubbed from what is written after.
	RecordSessionSecret(ctx, []byte("hunter2"))
	n, err := io.WriteString(w, "after: hunter2\n")
	require.NoError(t, err)
	require.Equal(t, len("after: hunter2\n"), n, "reports the bytes it was given")
	require.Equal(t, "before: hunter2\nafter: ***\n", buf.String())

	// Outside a session, the writer is returned as it is.
	require.Same(t, &buf, ScrubSessionSecretsWriter(t.Context(), &buf))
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

	t.Run("a dispatched result is scrubbed before it is bounded and logged", func(t *testing.T) {
		_, logCtx := recordingTestRecorder(t)
		recorder := &mediaLogRecorder{}
		logCtx = telemetry.WithLoggerProvider(logCtx, sdklog.NewLoggerProvider(sdklog.WithProcessor(recorder)))
		logCtx = ContextWithQuery(logCtx, &Query{Server: &mockServer{sessionSecrets: secrets}})

		// A line clamped partway through the secret would leave a fragment
		// the exact match misses, were the result bounded first.
		long := strings.Repeat("x", llmLogsMaxLineLen-8) + "hunter2-resolved tail"
		tools := []LLMTool{
			{Name: "leak", Call: func(context.Context, any) (any, error) { return long, nil }},
			{Name: "fail", Call: func(context.Context, any) (any, error) {
				return nil, errors.New("boom: hunter2-resolved")
			}},
		}
		ok := newMCP().CallContent(logCtx, tools, &LLMToolCall{Name: "leak", CallID: "call-1"})
		require.False(t, ok.Errored)
		require.NotContains(t, ok.Text, "hunter2")
		failed := newMCP().CallContent(logCtx, tools, &LLMToolCall{Name: "fail", CallID: "call-2"})
		require.True(t, failed.Errored)
		require.Contains(t, failed.Text, "boom: ***")
		require.NotContains(t, failed.Text, "hunter2")

		recorder.mu.Lock()
		defer recorder.mu.Unlock()
		require.NotEmpty(t, recorder.records)
		for _, record := range recorder.records {
			body, _ := dagui.LogBodyString(record)
			require.NotContains(t, body, "hunter2")
		}
	})

	t.Run("a session that resolved nothing scrubs nothing", func(t *testing.T) {
		sels, err := toolResultSelectors(nil, []*LLMMessage{result()}, nil, NewSessionSecrets())
		require.NoError(t, err)
		require.Equal(t, dagql.NewString("token=hunter2-resolved other=never-resolved"), sels[0].Args[1].Value)
	})
}
