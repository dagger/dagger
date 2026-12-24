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

func TestCompactionTrigger(t *testing.T) {
	base, err := (&Query{}).NewLLM(t.Context(), "unknown", "")
	require.NoError(t, err)
	// Threshold 80k, a response fits up to 91_808.
	ep := &LLMEndpoint{ContextWindow: 100_000}
	// A full response fits up to 179_520, and a short one up to 191_808.
	large := &LLMEndpoint{ContextWindow: 200_000, DefaultMaxTokens: 64_000}
	unknown := &LLMEndpoint{}
	tokens := int64(80_000)
	base, err = base.WithAutoCompaction(true, &tokens)
	require.NoError(t, err)
	for _, tc := range []struct {
		ep            *LLMEndpoint
		settled, want int64
	}{
		{ep, 0, 80_000},
		{ep, 10_000, 80_000}, // a useful pass changes nothing
		{ep, 65_000, 85_000},
		{ep, 80_000, 91_808},
		{ep, 91_808, 92_832},
		{ep, 100_000, 80_000}, // stuck: only a pass can help
		{large, 150_000, 170_000},
		{large, 170_000, 179_520},
		{large, 179_520, 191_808},
		{large, 191_808, 192_832},
		{large, 199_500, 200_000},
		{large, 200_000, 80_000},
		{unknown, 80_000, 100_000},
		{unknown, 500_000, 520_000},
	} {
		config := base.compaction
		config.settled = tc.settled
		require.Equal(t, tc.want, config.trigger(tc.ep, 0), "settled at %d", tc.settled)
	}

	discarded := base.WithPrompt(strings.Repeat("x", 400_000)).WithDiscardedCompaction(LLMTokenUsage{TotalTokens: 7})
	require.EqualValues(t, 120_000, discarded.compaction.trigger(unknown, 0))
	require.EqualValues(t, 120_000, discarded.WithPrompt("more").compaction.trigger(unknown, 0))
	reenabled, err := discarded.WithAutoCompaction(true, nil)
	require.NoError(t, err)
	off, err := discarded.WithAutoCompaction(false, nil)
	require.NoError(t, err)
	require.Zero(t, off.compaction.trigger(unknown, 0))
	for name, reset := range map[string]*LLM{
		"model": discarded.WithModel("other", ""), "history": discarded.WithoutMessageHistory(),
		"guidance": discarded.WithCompactionInstructions("shorter"), "policy": reenabled,
	} {
		require.EqualValues(t, 80_000, reset.compaction.trigger(unknown, 0), name)
	}
	discarded.allowCompaction()
	require.EqualValues(t, 80_000, discarded.WithPrompt("resumed").compaction.trigger(unknown, 0))
}

// A pass sizes what it leaves by the messages alone. The next request also
// counts e.g. tool declarations, which must not pass for growth.
func TestCompactionSettlesOnMeasuredContext(t *testing.T) {
	base, err := (&Query{}).NewLLM(t.Context(), "unknown", "")
	require.NoError(t, err)
	call := []*LLMContentBlock{{Kind: LLMContentToolCall, CallID: "1"}}
	compacted, err := base.WithPrompt("task").WithResponse(call, LLMTokenUsage{InputTokens: 2000, OutputTokens: 5}).
		WithToolResult("1", "ok", false).WithResponse(call, LLMTokenUsage{InputTokens: 2000, OutputTokens: 5}).
		WithToolResult("1", "ok", false).WithCompaction("handoff", LLMTokenUsage{})
	require.NoError(t, err)
	left := compacted.compaction.settled
	require.Less(t, left, int64(100))

	// Whatever joins the context before the request is growth, not overhead.
	more := compacted.WithPrompt(strings.Repeat("x", 400))
	added := more.occupiedContextTokens() - left
	require.Positive(t, added)
	measured := more.WithResponse(call, LLMTokenUsage{InputTokens: 1000, CachedTokenReads: 1000, OutputTokens: 50})
	require.EqualValues(t, 2000-added, measured.compaction.settled)
	require.EqualValues(t, added+50, measured.occupiedContextTokens()-measured.compaction.settled)

	// Later responses only add to the measured size.
	next := measured.WithToolResult("1", "ok", false).WithResponse(call, LLMTokenUsage{InputTokens: 3000, OutputTokens: 5})
	require.Equal(t, measured.compaction.settled, next.compaction.settled)
	// Without usage there is nothing to go by.
	require.Equal(t, left, compacted.WithResponse(call, LLMTokenUsage{}).compaction.settled)
	// A discarded pass already starts from a measurement.
	discarded := next.WithDiscardedCompaction(LLMTokenUsage{})
	settled := discarded.compaction.settled
	require.EqualValues(t, 3005, settled)
	require.Equal(t, settled, discarded.WithResponse(call, LLMTokenUsage{InputTokens: 9000}).compaction.settled)
}

// The reply to report is the latest one, wherever compaction left it.
func TestLastReplyAfterCompaction(t *testing.T) {
	base, err := (&Query{}).NewLLM(t.Context(), "unknown", "")
	require.NoError(t, err)
	text := func(s string) *LLMContentBlock { return &LLMContentBlock{Kind: LLMContentText, Text: s} }
	call := func(id string) *LLMContentBlock { return &LLMContentBlock{Kind: LLMContentToolCall, CallID: id} }
	respond := func(llm *LLM, blocks ...*LLMContentBlock) *LLM { return llm.WithResponse(blocks, LLMTokenUsage{}) }
	check := func(llm *LLM, want string) *LLM {
		t.Helper()
		compacted, err := llm.WithCompaction("handoff", LLMTokenUsage{})
		require.NoError(t, err)
		for _, llm := range []*LLM{llm, compacted} {
			got, found := llm.LastReply()
			require.Equal(t, want, got)
			require.Equal(t, want != "(no reply)", found)
		}
		return compacted
	}
	check(base.WithPrompt("hi"), "(no reply)")
	first := check(respond(base.WithPrompt("one"), text("first")), "first")
	// The second exchange stays active, but the progress after it doesn't.
	second := respond(first.WithPrompt("two"), text("second"))
	turn := respond(second.WithPrompt("three"), text("progress"), call("1")).WithToolResult("1", "ok", false)
	turn = check(respond(turn, call("2")).WithToolResult("2", "ok", false), "progress")
	check(respond(turn, text("third")), "third")
	got, _ := turn.WithoutMessageHistory().LastReply()
	require.Equal(t, "(no reply)", got)
}

// Providers count reasoning as output, and most models reason by default.
func TestSummaryReasoning(t *testing.T) {
	router := &LLMRouter{}
	for _, tc := range []struct {
		model, provider, effort string
		wantEffort              string
		wantOutput              int64
	}{
		{"claude-sonnet-4-6", "anthropic", "high", "low", 20_480},
		{"claude-sonnet-4-6", "anthropic", "none", "", 20_480},
		{"claude-haiku-4-5", "anthropic", "max", "low", 20_480}, // takes a budget
		{"gpt-6.1-sol", "openai", "max", "low", 20_480},
		{"gpt-6-sol", "openai", "high", "low", 20_480}, // also lists "none"
		{"gpt-6.1-sol", "openai", "", "", 20_480},
		{"gpt-5.4-pro", "openai", "xhigh", "medium", 20_480}, // takes no less
		{"gpt-4o", "openai", "", "", 4096},                   // can't reason
		{"gemini-2.5-pro", "google", "high", "low", 20_480},
		{"gemini-3.6-flash", "google", "high", "minimal", 20_480},
		{"not-catalogued", "openai", "", "", 4096},
		{"not-catalogued", "openai", "high", "low", 20_480},
	} {
		t.Run(tc.provider+"/"+tc.model+"/"+tc.effort, func(t *testing.T) {
			ep, err := router.Route(tc.model, tc.provider)
			require.NoError(t, err)
			ep.ReasoningEffort = tc.effort
			require.Equal(t, tc.wantEffort, summaryEffort(ep))
			require.Equal(t, tc.wantOutput, summaryOutputTokens(ep))
		})
	}
}

// The override applies to one request, in each provider's own terms.
func TestCallReasoningEffort(t *testing.T) {
	opts := &LLMCallOpts{MaxTokens: 20_480, ReasoningEffort: "low"}
	endpoint := func(provider LLMProvider, mode LLMReasoningMode) *LLMEndpoint {
		return &LLMEndpoint{Provider: provider, Model: "gpt-6.1-sol", Key: "sk", ReasoningEffort: "high", ReasoningMode: mode}
	}
	anthropic := &AnthropicClient{endpoint: endpoint(Anthropic, LLMReasoningEffort)}
	require.EqualValues(t, "low", anthropic.reasoningParams(nil, nil, opts).outputConfig.Effort)
	require.EqualValues(t, "high", anthropic.reasoningParams(nil, nil, &LLMCallOpts{}).outputConfig.Effort)
	anthropic.endpoint.ReasoningMode = LLMReasoningBudget
	require.EqualValues(t, 4096, anthropic.reasoningParams(nil, nil, opts).thinking.OfEnabled.BudgetTokens)

	google := &GenaiClient{endpoint: endpoint(Google, LLMReasoningBudget)}
	require.EqualValues(t, 1024, *google.thinkingConfig(opts).ThinkingBudget)
	require.EqualValues(t, 16_384, *google.thinkingConfig(nil).ThinkingBudget)

	server, requests := codexStubServer(t, func(int) string { return "turn" })
	openai := endpoint(OpenAI, LLMReasoningEffort)
	openai.BaseURL = server.URL
	client := newOpenAIResponsesClient(openai)
	for _, opts := range []*LLMCallOpts{opts, {}} {
		_, err := client.SendQuery(t.Context(), llmTestHistory(), nil, opts)
		require.NoError(t, err)
	}
	seen := requests()
	require.Len(t, seen, 2)
	require.Contains(t, string(seen[0].body), `"reasoning":{"effort":"low"}`)
	require.Contains(t, string(seen[0].body), `"max_output_tokens":20480`)
	require.Contains(t, string(seen[1].body), `"reasoning":{"effort":"high"}`)
}

func TestCompactionBoundsOversizedHistory(t *testing.T) {
	base, err := (&Query{}).NewLLM(t.Context(), "unknown", "")
	require.NoError(t, err)
	base = base.WithPrompt("start").WithResponse([]*LLMContentBlock{{Kind: LLMContentToolCall, CallID: "big"}}, LLMTokenUsage{}).
		WithToolResult("big", strings.Repeat("😀", 100_000), false).
		WithResponse([]*LLMContentBlock{{Kind: LLMContentText, Text: "end"}}, LLMTokenUsage{}).WithPrompt("pending")
	history := base.historyToSummarize(base.CompactionBoundary())
	small := &LLMEndpoint{ContextWindow: 8192}
	messages, limit, err := base.summaryRequest(history, small)
	require.NoError(t, err)
	require.Less(t, estimateOccupiedContextTokens(messages)+int64(limit), int64(8192))
	text := messages[1].TextContent()
	require.True(t, utf8.ValidString(text))
	require.Contains(t, text, "start")
	require.Contains(t, text, "omitted")
	require.Contains(t, text, "end")
	require.NotContains(t, text, "pending")
	_, _, err = base.WithCompactionInstructions(strings.Repeat("x", 100_000)).summaryRequest(history, small)
	require.Error(t, err)
}
