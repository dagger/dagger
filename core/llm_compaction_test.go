package core

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

func TestCompactionHistory(t *testing.T) {
	ctx := t.Context()
	base, err := (&Query{}).NewLLM(ctx, "unknown", "")
	require.NoError(t, err)
	base = base.WithSystemPromptOwner("instructions", "owner").WithPrompt("original").
		WithResponse([]*LLMContentBlock{{Kind: LLMContentToolCall, CallID: "1"}}, LLMTokenUsage{TotalTokens: 500}).
		WithToolResult("1", "old result", false).WithPrompt("correction").
		WithResponse([]*LLMContentBlock{
			{Kind: LLMContentThinking, Signature: "signed"},
			{Kind: LLMContentToolCall, CallID: "2"},
			{Kind: LLMContentToolCall, CallID: "3"},
		}, LLMTokenUsage{TotalTokens: 1000}).WithToolResult("2", "ok", false).WithToolResult("3", "failed", true)
	first, err := base.WithCompaction("first", LLMTokenUsage{TotalTokens: 800})
	require.NoError(t, err)
	require.Len(t, first.archive.removed, 2)
	require.Equal(t, "signed", first.Messages[4].Content[0].Signature)
	require.Equal(t, "2", first.Messages[5].ToolResultCallID())
	require.True(t, first.Messages[6].ToolResultErrored())
	second, err := first.WithSystemPrompt("late").WithCompaction("second", LLMTokenUsage{TotalTokens: 900})
	require.NoError(t, err)
	require.Same(t, first.archive, second.archive.previous)
	require.Len(t, second.archive.removed, 1)
	full := second.MessageHistory(true)
	require.Len(t, full, len(base.Messages)+3)
	for i, msg := range base.Messages {
		require.Equal(t, msg.Content, full[i].Content)
		require.False(t, msg.Compacted)
	}
	require.Equal(t, "first", full[8].TextContent())
	require.True(t, full[8].Compacted)
	require.Equal(t, "late", full[9].TextContent())
	require.Equal(t, "second", full[10].TextContent())
	require.True(t, second.HasPending())
	wire := renderMessagesForModel(second.Messages)
	require.Equal(t, LLMMessageRoleUser, wire[2].Role)
	require.Contains(t, wire[2].TextContent(), "Background only")
	require.Equal(t, LLMMessageRoleSummary, second.Messages[2].Role)
	require.Equal(t, "original", wire[3].TextContent())
	require.Equal(t, "correction", wire[4].TextContent())
	require.NotContains(t, second.Transcript(), "old result")
	usage, err := second.TokenUsage(ctx, nil)
	require.NoError(t, err)
	require.EqualValues(t, 3200, usage.TotalTokens)
	occupied, err := second.ContextTokens(ctx, nil)
	require.NoError(t, err)
	require.Less(t, occupied, 100, "neither summaries nor retained answers can baseline a different request")
	require.Len(t, second.WithoutComposition("owner").MessageHistory(true), len(full)-1)
	cleared := second.WithoutMessageHistory()
	require.Len(t, cleared.MessageHistory(true), 2)
	usage, err = cleared.TokenUsage(ctx, nil)
	require.NoError(t, err)
	require.Zero(t, usage.TotalTokens)
	_, err = cleared.WithCompaction(" ", LLMTokenUsage{})
	require.Error(t, err)
}

func TestCompactionPolicy(t *testing.T) {
	base, err := (&Query{}).NewLLM(t.Context(), "unknown", "")
	require.NoError(t, err)
	million := &LLMEndpoint{ContextWindow: 1_000_000}
	small := &LLMEndpoint{ContextWindow: 100_000}
	unknown := &LLMEndpoint{}
	require.EqualValues(t, 400_000, base.compaction.threshold(million, 0))
	require.EqualValues(t, 80_000, base.WithModel("smaller", "").compaction.threshold(small, 0))
	require.Less(t, base.compaction.threshold(small, 30_000), int64(70_000))
	require.Zero(t, base.compaction.threshold(unknown, 0))
	threshold := int64(123_456)
	custom, err := base.WithAutoCompaction(true, &threshold)
	require.NoError(t, err)
	require.Equal(t, threshold, custom.compaction.threshold(unknown, 0))
	require.Less(t, custom.compaction.threshold(small, 0), small.ContextWindow)
	off, err := custom.WithAutoCompaction(false, nil)
	require.NoError(t, err)
	require.Zero(t, off.compaction.threshold(million, 0))
	threshold = -1
	_, err = base.WithAutoCompaction(true, &threshold)
	require.Error(t, err)
}

func TestCompactionBoundsOversizedHistory(t *testing.T) {
	base, err := (&Query{}).NewLLM(t.Context(), "unknown", "")
	require.NoError(t, err)
	base = base.WithPrompt("start").WithResponse([]*LLMContentBlock{{Kind: LLMContentToolCall, CallID: "big"}}, LLMTokenUsage{}).
		WithToolResult("big", strings.Repeat("😀", 100_000), false).
		WithResponse([]*LLMContentBlock{{Kind: LLMContentText, Text: "end"}}, LLMTokenUsage{}).WithPrompt("pending")
	history := base.historyToSummarize(base.CompactionBoundary())
	messages, limit, err := base.summaryRequest(history, 8192)
	require.NoError(t, err)
	require.Less(t, estimateOccupiedContextTokens(messages)+int64(limit), int64(8192))
	text := messages[1].TextContent()
	require.True(t, utf8.ValidString(text))
	require.Contains(t, text, "start")
	require.Contains(t, text, "omitted")
	require.Contains(t, text, "end")
	require.NotContains(t, text, "pending")
	_, _, err = base.WithCompactionInstructions(strings.Repeat("x", 100_000)).summaryRequest(history, 8192)
	require.Error(t, err)
}
