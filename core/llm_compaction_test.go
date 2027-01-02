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
	first, err := base.WithCompactionSummary("first", LLMTokenUsage{TotalTokens: 800})
	require.NoError(t, err)
	require.Len(t, first.archive.removed, 2)
	require.Equal(t, "signed", first.Messages[4].Content[0].Signature)
	require.Equal(t, "2", first.Messages[5].ToolResultCallID())
	require.True(t, first.Messages[6].ToolResultErrored())
	second, err := first.WithSystemPrompt("late").WithCompactionSummary("second", LLMTokenUsage{TotalTokens: 900})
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
	require.NotContains(t, second.Transcript(false), "old result")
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
	_, err = cleared.WithCompactionSummary(" ", LLMTokenUsage{})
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
	custom := base.WithAutoCompactionThreshold(123_456)
	require.EqualValues(t, 123_456, custom.compaction.threshold(unknown, 0))
	require.Less(t, custom.compaction.threshold(small, 0), small.ContextWindow)
	// Off keeps the threshold, but nothing triggers a pass.
	for want, llm := range map[int64]*LLM{123_456: custom, 400_000: custom.WithAutoCompactionThreshold(0)} {
		off := llm.WithAutoCompaction(false)
		require.Equal(t, want, llm.compaction.trigger(million, 0))
		require.Equal(t, want, off.compaction.threshold(million, 0))
		require.Zero(t, off.compaction.trigger(million, 0))
		require.Equal(t, want, off.WithAutoCompaction(true).compaction.trigger(million, 0))
	}
	require.False(t, custom.WithAutoCompaction(false).WithAutoCompactionThreshold(100_000).AutoCompactionEnabled())
}

func TestCompactionTrigger(t *testing.T) {
	base, err := (&Query{}).NewLLM(t.Context(), "unknown", "")
	require.NoError(t, err)
	// Threshold 80k, a response fits up to 91_808.
	ep := &LLMEndpoint{ContextWindow: 100_000}
	// A full response fits up to 179_520, and a short one up to 191_808.
	large := &LLMEndpoint{ContextWindow: 200_000, DefaultMaxTokens: 64_000}
	unknown := &LLMEndpoint{}
	base = base.WithAutoCompactionThreshold(80_000)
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
	guided := discarded.WithCompactionInstructions("shorter", "")
	require.Zero(t, discarded.WithAutoCompaction(false).compaction.trigger(unknown, 0))
	for name, reset := range map[string]*LLM{
		"model": discarded.WithModel("other", ""), "history": discarded.WithoutMessageHistory(),
		"policy": discarded.WithAutoCompaction(true), "threshold": discarded.WithAutoCompactionThreshold(80_000),
		"guidance": guided, "no guidance": guided.WithDiscardedCompaction(LLMTokenUsage{}).WithoutCompactionInstructions(),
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
		WithToolResult("1", "ok", false).WithCompactionSummary("handoff", LLMTokenUsage{})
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
		compacted, err := llm.WithCompactionSummary("handoff", LLMTokenUsage{})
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
	second := respond(first.WithPrompt("two"), text("second"))
	turn := respond(second.WithPrompt("three"), text("progress"), call("1")).WithToolResult("1", "ok", false)
	turn = check(respond(turn, call("2")).WithToolResult("2", "ok", false), "progress")
	check(respond(turn, text("third")), "third")
	got, _ := turn.WithoutMessageHistory().LastReply()
	require.Equal(t, "(no reply)", got)
}

// Providers count reasoning as output, and most models reason by default. A
// handoff reasons as much as the task, or it couldn't read the prompt cache.
func TestSummaryReasoning(t *testing.T) {
	router := &LLMRouter{}
	for _, tc := range []struct {
		model, provider, effort string
		want                    int64
	}{
		{"claude-sonnet-4-6", "anthropic", "high", 20_480},
		{"claude-sonnet-4-6", "anthropic", "none", 20_480},
		{"claude-haiku-4-5", "anthropic", "max", 20_480}, // takes a budget
		{"gpt-6.1-sol", "openai", "max", 20_480},
		{"gpt-6.1-sol", "openai", "", 20_480},
		{"gpt-4o", "openai", "", 4096}, // can't reason
		{"gemini-2.5-pro", "google", "high", 20_480},
		{"not-catalogued", "openai", "", 4096},
		{"not-catalogued", "openai", "high", 20_480},
	} {
		t.Run(tc.provider+"/"+tc.model+"/"+tc.effort, func(t *testing.T) {
			ep, err := router.Route(tc.model, tc.provider)
			require.NoError(t, err)
			ep.ReasoningEffort = tc.effort
			require.Equal(t, tc.want, summaryOutputTokens(ep))
		})
	}
}

// Every completed exchange is retired, whatever its size. What the user still
// waits for stays, and so does the latest tool batch.
func TestCompactionRetiresCompletedExchanges(t *testing.T) {
	base, err := (&Query{}).NewLLM(t.Context(), "unknown", "")
	require.NoError(t, err)
	answer := func(text string) []*LLMContentBlock { return []*LLMContentBlock{{Kind: LLMContentText, Text: text}} }
	call := func(id string) []*LLMContentBlock { return []*LLMContentBlock{{Kind: LLMContentToolCall, CallID: id}} }
	for name, size := range map[string]int{"short": 10, "long": 100_000} {
		t.Run(name, func(t *testing.T) {
			llm := base.WithSystemPrompt("rules").WithPrompt("Which fix?").
				WithResponse(answer(strings.Repeat("A or B? ", size)), LLMTokenUsage{}).
				WithPrompt("B, because A breaks replay").WithResponse(answer("Agreed: B."), LLMTokenUsage{}).
				WithPrompt("Implement it").WithResponse(call("1"), LLMTokenUsage{}).WithToolResult("1", "read", false).
				WithPrompt("Without new dependencies").WithResponse(call("2"), LLMTokenUsage{}).WithToolResult("2", "written", false)
			compacted, err := llm.WithCompactionSummary("handoff", LLMTokenUsage{})
			require.NoError(t, err)
			var active []string
			for _, msg := range compacted.Messages {
				active = append(active, msg.TextContent()+msg.ToolResultContent())
			}
			require.Equal(t, []string{"rules", "handoff", "Implement it", "Without new dependencies", "", "written"}, active)
			require.Len(t, compacted.MessageHistory(true), 12)

			// A recipe that recorded an earlier boundary keeps what it kept.
			pinned, err := llm.WithCompactionSummaryAt("handoff", LLMTokenUsage{}, 3)
			require.NoError(t, err)
			require.Len(t, pinned.Messages, 8)
			require.Equal(t, "B, because A breaks replay", pinned.Messages[2].TextContent())
		})
	}
}

// The whole conversation is sent whenever it fits. Otherwise the transcript is
// bounded, and labeled as partial.
func TestHandoffRequestFitsWindow(t *testing.T) {
	base, err := (&Query{}).NewLLM(t.Context(), "unknown", "")
	require.NoError(t, err)
	call := []*LLMContentBlock{{Kind: LLMContentToolCall, CallID: "1"}}
	tools := []LLMTool{{Name: "read", Description: strings.Repeat("d", 40_000)}} // 10k tokens
	const m = 1_000_000
	for name, tc := range map[string]struct {
		window    int64
		measured  int64
		trailing  int // tokens after the measurement
		maxTokens int
		fork      bool
		output    int
	}{
		"400k of 1M":                  {window: m, measured: 400_000, fork: true, output: 20_480},
		"default threshold of 200k":   {window: 200_000, measured: 160_000, trailing: 14_000, fork: true, output: 20_480},
		"nearly full 200k":            {window: 200_000, measured: 160_000, trailing: 16_000, output: 20_480},
		"huge result":                 {window: 200_000, measured: 100_000, trailing: 300_000, output: 20_480},
		"caller's cap leaves room":    {window: 200_000, measured: 160_000, trailing: 16_000, maxTokens: 8000, fork: true, output: 8000},
		"unknown window":              {measured: 100_000, fork: true, output: 20_480},
		"unknown window, more":        {measured: 104_000, output: 20_480},
		"small window":                {window: 8192, measured: 4000, fork: true, output: 2048},
		"unmeasured, tools don't fit": {window: 16_384, trailing: 2000, output: 4096},
		"unmeasured, tools fit":       {window: 32_768, trailing: 2000, fork: true, output: 8192},
	} {
		t.Run(name, func(t *testing.T) {
			llm := base.WithSystemPrompt("rules").WithPrompt("start "+strings.Repeat("😀", 50_000)).
				WithResponse([]*LLMContentBlock{{Kind: LLMContentText, Text: "end"}}, LLMTokenUsage{}).
				WithPrompt("pending")
			if tc.measured == 0 {
				llm = base.WithSystemPrompt("rules").WithPrompt("start").
					WithResponse([]*LLMContentBlock{{Kind: LLMContentText, Text: "end"}}, LLMTokenUsage{}).WithPrompt("pending")
			}
			llm = llm.WithResponse(call, LLMTokenUsage{InputTokens: tc.measured}).
				WithToolResult("1", strings.Repeat("r", 4*tc.trailing), false).
				WithCompactionInstructions("keep test names", "")
			ep := &LLMEndpoint{ContextWindow: tc.window, ReasoningMode: LLMReasoningEffort}
			req, err := llm.handoffRequestWith(ep, tools, llm.messagesToRetire(llm.CompactionBoundary()), tc.maxTokens)
			require.NoError(t, err)
			require.Equal(t, tc.fork, req.opts.Handoff)
			require.Equal(t, tc.output, req.opts.MaxTokens)
			messages := req.historyFor(ep)
			last := messages[len(messages)-1]
			require.Equal(t, LLMMessageRoleUser, last.Role)
			if tc.fork {
				require.Len(t, req.tools, 1)
				require.Equal(t, llm.Messages, messages[:len(messages)-1])
				require.Contains(t, last.TextContent(), "keep test names")
				require.NotContains(t, last.TextContent(), partialHandoffRules)
				return
			}
			window := tc.window
			if window == 0 {
				window = unknownContextWindow
			}
			require.Len(t, messages, 2)
			require.Empty(t, req.tools)
			require.Contains(t, messages[0].TextContent(), partialHandoffRules)
			require.Contains(t, messages[0].TextContent(), "keep test names")
			require.Less(t, estimateOccupiedContextTokens(messages)+int64(tc.output), window)
			text := last.TextContent()
			require.True(t, utf8.ValidString(text))
			require.Contains(t, text, "start")
			require.Contains(t, text, "end")
			require.NotContains(t, text, "pending")
		})
	}
}

// Guidance accumulates, whoever adds it, and each contributor can take back
// its own.
func TestCompactionInstructions(t *testing.T) {
	base, err := (&Query{}).NewLLM(t.Context(), "unknown", "")
	require.NoError(t, err)
	call := []*LLMContentBlock{{Kind: LLMContentToolCall, CallID: "1"}}
	base = base.WithPrompt("old").WithResponse(call, LLMTokenUsage{}).WithToolResult("1", "ok", false).
		WithResponse([]*LLMContentBlock{{Kind: LLMContentText, Text: "done"}}, LLMTokenUsage{})
	// What the model is asked for, in the fork and in the bounded fallback.
	guidance := func(llm *LLM, tools ...LLMTool) string {
		t.Helper()
		ep := &LLMEndpoint{ContextWindow: 16_384}
		req, err := llm.handoffRequestWith(ep, tools, llm.messagesToRetire(llm.CompactionBoundary()), 0)
		require.NoError(t, err)
		require.Equal(t, len(tools) == 0, req.opts.Handoff)
		messages := req.historyFor(ep)
		ask := messages[len(messages)-1]
		if !req.opts.Handoff {
			ask = messages[0]
		}
		builtin, extra, _ := strings.Cut(ask.TextContent(), "\n\nAdditional handoff requirements:\n")
		require.Contains(t, builtin, "CONTEXT CHECKPOINT COMPACTION")
		return extra
	}
	huge := LLMTool{Name: "read", Description: strings.Repeat("d", 60_000)}

	one := base.WithCompactionInstructions("Preserve exact failing tests.\n", "a")
	both := one.WithCompactionInstructions("Preserve the branch.", "b")
	other := one.WithCompactionInstructions("Preserve open questions.", "") // must not share both's list
	for _, tools := range [][]LLMTool{nil, {huge}} {
		require.Empty(t, guidance(base, tools...))
		require.Equal(t, "Preserve exact failing tests.\n\nPreserve the branch.", guidance(both, tools...))
	}
	require.Equal(t, "Preserve exact failing tests.\n\nPreserve open questions.", guidance(other))
	for _, blank := range []string{"", " \n"} {
		require.Equal(t, guidance(both), guidance(both.WithCompactionInstructions(blank, "a")), "blank isn't a reset")
	}
	require.Equal(t, "Preserve the branch.", guidance(both.WithoutComposition("a")))
	require.Equal(t, guidance(other), guidance(other.WithoutComposition("")), "the user's own guidance stays")
	require.Empty(t, guidance(both.WithoutCompactionInstructions()))
	require.NotEmpty(t, guidance(both), "the original is unchanged")
}

// Both views read the same through messages and transcript. A summary is sent
// before what it left in the context, but was committed after it.
func TestTranscriptIncludesCompacted(t *testing.T) {
	base, err := (&Query{}).NewLLM(t.Context(), "unknown", "")
	require.NoError(t, err)
	answer := []*LLMContentBlock{{Kind: LLMContentText, Text: "answer"}}
	llm := base.WithSystemPrompt("rules").WithPrompt("first").WithResponse(answer, LLMTokenUsage{}).WithPrompt("follow-up")
	require.Equal(t, llm.Transcript(false), llm.Transcript(true))
	llm, err = llm.WithCompactionSummary("old", LLMTokenUsage{})
	require.NoError(t, err)
	require.Equal(t, "[Summary]: old\n\n[User]: follow-up", llm.Transcript(false))
	require.Equal(t, "[User]: first\n\n[Assistant]: answer\n\n[User]: follow-up\n\n[Summary]: old", llm.Transcript(true))
	llm, err = llm.WithResponse(answer, LLMTokenUsage{}).WithPrompt("last").WithCompactionSummary("newer", LLMTokenUsage{})
	require.NoError(t, err)
	require.Equal(t, "[Summary]: newer\n\n[User]: last", llm.Transcript(false))
	require.Equal(t, "[User]: first\n\n[Assistant]: answer\n\n[User]: follow-up\n\n[Summary]: old\n\n"+
		"[Assistant]: answer\n\n[User]: last\n\n[Summary]: newer", llm.Transcript(true))
}

func TestCompactionBoundsOversizedHistory(t *testing.T) {
	base, err := (&Query{}).NewLLM(t.Context(), "unknown", "")
	require.NoError(t, err)
	base = base.WithPrompt("start").WithResponse([]*LLMContentBlock{{Kind: LLMContentToolCall, CallID: "big"}}, LLMTokenUsage{}).
		WithToolResult("big", strings.Repeat("😀", 100_000), false).
		WithResponse([]*LLMContentBlock{{Kind: LLMContentText, Text: "end"}}, LLMTokenUsage{}).WithPrompt("pending")
	retired := base.messagesToRetire(base.CompactionBoundary())
	small := &LLMEndpoint{ContextWindow: 8192}
	req, err := base.handoffRequestWith(small, nil, retired, 0)
	require.NoError(t, err)
	messages := req.historyFor(small)
	require.Less(t, estimateOccupiedContextTokens(messages)+int64(req.opts.MaxTokens), int64(8192))
	text := messages[1].TextContent()
	require.True(t, utf8.ValidString(text))
	require.Contains(t, text, "start")
	require.Contains(t, text, "omitted")
	require.Contains(t, text, "end")
	require.NotContains(t, text, "pending")
	_, err = base.WithCompactionInstructions(strings.Repeat("x", 100_000), "").handoffRequestWith(small, nil, retired, 0)
	require.Error(t, err)
}
