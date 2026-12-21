package core

import (
	"fmt"
	"slices"
	"strings"
)

// An immutable delta, never an LLM, MCP or a copy of the retained prefix.
// Positions order the original messages even when a request survives several
// compactions and the summary precedes it on the wire.
type llmArchive struct {
	previous *llmArchive
	removed  []*LLMMessage
	end      int
	usage    LLMTokenUsage
}

func (u *LLMTokenUsage) add(other *LLMTokenUsage) {
	if other == nil {
		return
	}
	u.InputTokens += other.InputTokens
	u.OutputTokens += other.OutputTokens
	u.CachedTokenReads += other.CachedTokenReads
	u.CachedTokenWrites += other.CachedTokenWrites
	u.TotalTokens += other.TotalTokens
}

// MessageHistory returns active context in request order or the complete
// record in commit order, including each summary at the point it was made.
func (llm *LLM) MessageHistory(includeCompacted bool) []*LLMMessage {
	if !includeCompacted || llm.archive == nil {
		return llm.Messages
	}
	history := make([]*LLMMessage, llm.archive.end)
	for chunk := llm.archive; chunk != nil; chunk = chunk.previous {
		for _, msg := range chunk.removed {
			history[msg.position-1] = msg
		}
	}
	for _, msg := range llm.Messages {
		if msg.position == 0 {
			history = append(history, msg)
		} else {
			history[msg.position-1] = msg
		}
	}
	// System prompts may have been explicitly removed since compaction.
	return slices.DeleteFunc(history, func(m *LLMMessage) bool { return m == nil })
}

// compactionMask selects messages to retire. Never cut inside an assistant
// response (including signed thinking) or between its calls and results.
// Since the last final answer, keep every request and correction verbatim,
// but allow earlier tool batches in that very turn to be summarized.
func compactionMask(messages []*LLMMessage) []bool {
	lastAnswer, previousAnswer, lastAssistant := -1, -1, -1
	for i, msg := range messages {
		if msg.Role == LLMMessageRoleAssistant {
			lastAssistant = i
			if len(msg.ToolCalls()) == 0 {
				previousAnswer, lastAnswer = lastAnswer, i
			}
		}
	}
	// Keep a recent complete exchange as well when there's older work
	// to summarize and doing so won't carry a large result forward.
	through := lastAnswer
	if previousAnswer >= 0 {
		var recent int64
		for _, msg := range messages[previousAnswer+1 : lastAnswer+1] {
			recent += msg.estimateTokens()
		}
		if recent <= 8192 {
			through = previousAnswer
		}
	}
	mask := make([]bool, len(messages))
	for i, msg := range messages {
		switch msg.Role {
		case LLMMessageRoleSystem:
			continue
		case LLMMessageRoleSummary:
			mask[i] = true
		default:
			mask[i] = i <= through || (i > lastAnswer && i < lastAssistant && (msg.Role == LLMMessageRoleAssistant || msg.IsToolResult()))
		}
	}
	return mask
}

// WithCompaction installs a supplied handoff without calling a model. It is
// also the pure selector recorded by generated compactions for ID replay.
func (llm *LLM) WithCompaction(summary string, usage LLMTokenUsage) (*LLM, error) {
	if strings.TrimSpace(summary) == "" {
		return nil, fmt.Errorf("empty compaction summary")
	}
	mask := compactionMask(llm.Messages)
	chunk := &llmArchive{previous: llm.archive}
	if llm.archive != nil {
		chunk.end = llm.archive.end
		chunk.usage = llm.archive.usage
	}
	var systems, retained []*LLMMessage
	for i, original := range llm.Messages {
		msg := *original // immutable blocks, origins and usage stay shared
		if msg.position == 0 || llm.archive == nil {
			chunk.end++
			msg.position = chunk.end
		}
		switch {
		case mask[i]:
			msg.Compacted = true
			chunk.removed = append(chunk.removed, &msg)
			chunk.usage.add(msg.TokenUsage)
		case msg.Role == LLMMessageRoleSystem:
			systems = append(systems, &msg)
		default:
			retained = append(retained, &msg)
		}
	}
	chunk.end++
	handoff := &LLMMessage{
		Role: LLMMessageRoleSummary, position: chunk.end, TokenUsage: &usage,
		Content: []*LLMContentBlock{{Kind: LLMContentText, Text: summary}},
	}
	out := llm.Clone()
	out.archive = chunk
	out.Messages = append(append(systems, handoff), retained...)
	return out, nil
}
