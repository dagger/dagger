package schema

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/telemetryattrs"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// requireForkOf checks that a handoff request extends the conversation's
// previous request, which the provider has in its prompt cache: the same tools,
// system prompt and settings, and the same messages first. It returns the text
// of the temporary message at its end.
func requireForkOf(t *testing.T, previous, handoff string) string {
	t.Helper()
	var before, after map[string]any
	require.NoError(t, json.Unmarshal([]byte(previous), &before))
	require.NoError(t, json.Unmarshal([]byte(handoff), &after))
	// Markers say what to cache, and move. They aren't content.
	var strip func(any)
	strip = func(value any) {
		switch value := value.(type) {
		case map[string]any:
			delete(value, "cache_control")
			for _, child := range value {
				strip(child)
			}
		case []any:
			for _, child := range value {
				strip(child)
			}
		}
	}
	strip(before)
	strip(after)
	old, messages := before["messages"].([]any), after["messages"].([]any)
	require.Greater(t, len(messages), len(old))
	require.Equal(t, old, messages[:len(old)])
	require.NotEmpty(t, after["tools"])
	for _, differs := range []string{"messages", "max_tokens"} {
		delete(before, differs)
		delete(after, differs)
	}
	require.Equal(t, before, after)

	last := messages[len(messages)-1].(map[string]any)
	require.Equal(t, "user", last["role"])
	blocks := last["content"].([]any)
	return blocks[len(blocks)-1].(map[string]any)["text"].(string)
}

// The summarizer has to tell what was proposed, approved, corrected and done,
// including what happened last and what the next model gets verbatim anyway.
func TestHandoffSeesConversation(t *testing.T) {
	const question, answer, task, correction = "Which fix?", "B, because A breaks replay", "Implement it", "Without new dependencies"
	var agents *core.AgentRuntimes
	var agent dagql.ObjectResult[*core.Agent]
	var sendCtx context.Context
	config, env, requests := compactionProvider(t, func(n int, w http.ResponseWriter, _ *http.Request) {
		switch n {
		case 1:
			providerReply{text: "A drops the cache, B pins the boundary.", input: 100, output: 1}.write(w)
		case 2:
			providerReply{text: "Agreed.", input: 200, output: 1}.write(w)
		case 3:
			providerReply{toolID: "read", input: 300, output: 1}.write(w)
		case 4:
			if _, err := agents.Send(sendCtx, agent, correction, ""); err != nil {
				t.Error(err)
			}
			providerReply{toolID: "write", input: 2000, output: 1}.write(w)
		case 5:
			compactionReply(w, "the handoff", "")
		case 6:
			compactionReply(w, "done", "")
		default:
			http.Error(w, "unexpected extra request", http.StatusBadRequest)
		}
	})
	ctx, srv, runtimes, server := compactionSession(t, config, env)
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	sendCtx, agents = ctx, runtimes
	var base dagql.ObjectResult[*core.LLM]
	require.NoError(t, srv.Select(ctx, srv.Root(), &base, compactionSeed()...))
	agent, err := spawnIdentityAgent(ctx, srv, base)
	require.NoError(t, err)
	var reply string
	for _, prompt := range []string{question, answer, task} {
		msg, err := agents.Send(ctx, agent, prompt, "")
		require.NoError(t, err)
		reply, err = agents.MessageResponse(ctx, msg)
		require.NoError(t, err)
	}
	require.Equal(t, "done", reply)
	require.EqualValues(t, 2, server.calls.Load(), "no action repeated")

	wire := requests()
	require.Len(t, wire, 6)
	temporary := requireForkOf(t, wire[3], wire[4])
	require.Contains(t, temporary, "CONTEXT CHECKPOINT COMPACTION")
	require.Contains(t, temporary, handoffGuidance)
	for _, text := range []string{question, answer, task, correction, `"tool_use_id":"read"`, `"tool_use_id":"write"`} {
		require.Equal(t, 1, strings.Count(wire[4], text), text)
		require.NotContains(t, temporary, text)
	}

	// The completed exchanges are short, but the handoff replaces them too.
	for _, text := range []string{question, answer, `"read"`, "CONTEXT CHECKPOINT COMPACTION", handoffGuidance} {
		require.NotContains(t, wire[5], text)
	}
	for _, text := range []string{"the handoff", task, correction, `"tool_use_id":"write"`} {
		require.Equal(t, 1, strings.Count(wire[5], text), text)
	}

	// The first full read, without any telemetry, has everything once. The
	// temporary request never happened.
	var full dagql.Array[*core.LLMMessage]
	require.NoError(t, srv.Select(ctx, agent, &full, dagql.Selector{Field: "messages", Args: []dagql.NamedInput{{Name: "includeCompacted", Value: dagql.Boolean(true)}}}))
	var record []string
	for _, msg := range full {
		switch calls := msg.ToolCalls(); {
		case msg.IsToolResult():
			record = append(record, "result "+msg.ToolResultCallID())
		case len(calls) > 0:
			record = append(record, "call "+calls[0].CallID)
		default:
			record = append(record, msg.TextContent())
		}
	}
	require.Equal(t, []string{
		"permanent instructions", question, "A drops the cache, B pins the boundary.", answer, "Agreed.",
		task, "call read", "result read", "call write", "result write", correction, "the handoff", "done",
	}, record)
}

// A handoff declares the conversation's tools but never runs one, and text
// next to an attempt is no summary.
func TestHandoffNeverRunsTools(t *testing.T) {
	config, env, requests := compactionProvider(t, func(n int, w http.ResponseWriter, _ *http.Request) {
		switch n {
		case 1, 2, 4, 5:
			providerReply{toolID: fmt.Sprintf("tool-%d", n), input: 2000 + n, output: 1}.write(w)
		case 3, 7:
			compactionReply(w, "", "refused-call") // along with text
		case 6:
			compactionReply(w, "done", "")
		default:
			http.Error(w, "unexpected extra request", http.StatusBadRequest)
		}
	})
	ctx, srv, agents, server := compactionSession(t, config, env)
	ctx, spans := traceCompactions(t, ctx)
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var base dagql.ObjectResult[*core.LLM]
	require.NoError(t, srv.Select(ctx, srv.Root(), &base, compactionSeed()...))
	agent, err := spawnIdentityAgent(ctx, srv, base)
	require.NoError(t, err)
	rt, err := agents.Require(ctx, agent)
	require.NoError(t, err)
	msg, err := agents.Send(ctx, agent, "task", "")
	require.NoError(t, err)
	reply, err := agents.MessageResponse(ctx, msg)
	require.NoError(t, err)
	require.Equal(t, "done", reply)
	require.EqualValues(t, 4, server.calls.Load(), "the task's own calls, after the attempt too")

	wire := requests()
	require.Len(t, wire, 6)
	requireForkOf(t, wire[1], wire[2])
	require.Equal(t, strings.Count(wire[2], `"tool_result"`), strings.Count(wire[3], `"tool_result"`), "the task goes on with its context as it was")

	before := rt.Snapshot().Self()
	var id core.AgentID
	require.ErrorIs(t, srv.Select(ctx, agent, &id, dagql.Selector{Field: "compact"}), core.ErrDiscardedCompaction)
	require.EqualValues(t, 4, server.calls.Load())
	requireForkOf(t, requests()[5], requests()[6])
	after := rt.Snapshot().Self()
	require.Equal(t, before.Messages, after.Messages)
	require.NotContains(t, strings.Join(requests()[:6], ""), "refused-call")
	usage, err := after.TokenUsage(ctx, srv)
	require.NoError(t, err)
	require.EqualValues(t, 2001+2002+2004+2005+4+3*999, usage.TotalTokens)

	require.Equal(t, "discarded", spans.finished(t, 2)[1].end[telemetryattrs.LLMCompactionOutcomeAttr])
	open, refused := map[trace.SpanID]string{}, 0
	for _, stub := range spans.exp.GetSpans() {
		if stub.EndTime.IsZero() {
			open[stub.SpanContext.SpanID()] = stub.Name
			continue
		}
		delete(open, stub.SpanContext.SpanID())
		if stub.Name == "ListServices" && stub.Status.Code == codes.Error {
			refused++
		}
	}
	require.NotContains(t, open, "ListServices")
	require.Equal(t, 2, refused, "the attempts read as such")
}

// A tool result can take most of the window at once. What can't be sent whole
// is summarized from a transcript, once, and nothing pending is dropped.
func TestHandoffOfOversizedConversation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		tokens   int // of the latest tool result
		fork     bool
		tooLarge bool
	}{
		{"fits", 165_000, true, false},
		{"nearly full", 180_000, false, false},
		{"over the window", 220_000, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests func() []string
			config, env, requests := compactionProvider(t, func(n int, w http.ResponseWriter, _ *http.Request) {
				if isHandoff(requests()[n-1]) {
					compactionReply(w, "the handoff", "")
					return
				}
				providerReply{text: "done", input: tc.tokens, output: 1}.write(w)
			})
			ctx, srv, _, _ := compactionSession(t, config, env)
			call := func(id string) dagql.Selector {
				input, err := (dagql.ArrayInput[dagql.InputObject[core.LLMContentBlockInput]]{}).Decoder().DecodeInput([]any{map[string]any{
					"kind": "TOOL_CALL", "toolName": "ListServices", "callId": id, "arguments": "{}",
				}})
				require.NoError(t, err)
				return dagql.Selector{Field: "withResponse", Args: []dagql.NamedInput{{Name: "content", Value: input}}}
			}
			result := func(id, text string) dagql.Selector {
				return dagql.Selector{Field: "withToolResult", Args: []dagql.NamedInput{
					{Name: "callId", Value: dagql.String(id)}, {Name: "content", Value: dagql.String(text)}, {Name: "errored", Value: dagql.Boolean(false)},
				}}
			}
			huge := strings.Repeat("huge", tc.tokens)
			var pending, stepped dagql.ObjectResult[*core.LLM]
			require.NoError(t, srv.Select(ctx, srv.Root(), &pending, llmSelector("claude-haiku-4-5"), promptSelector("task"),
				call("one"), result("one", "earlier result"+strings.Repeat(" detail", 100)), call("two"), result("two", huge)))
			next, err := pending.Self().Step(ctx, pending, 0)
			stepped = next
			wire := requests()
			require.Equal(t, tc.fork, strings.Contains(wire[0], huge))
			require.Equal(t, tc.fork, strings.Contains(wire[0], `"tools"`))
			require.Equal(t, !tc.fork, strings.Contains(wire[0], "It is incomplete"))
			require.Contains(t, wire[0], "earlier result")
			require.Equal(t, core.LLMMessageRoleSummary, stepped.Self().Messages[0].Role)
			require.Equal(t, huge, stepped.Self().Messages[3].ToolResultContent())
			if !tc.tooLarge {
				require.NoError(t, err)
				require.Len(t, wire, 2)
				require.Contains(t, wire[1], huge)
				require.NotContains(t, wire[1], "earlier result")
				return
			}
			require.ErrorContains(t, err, "reduce pending input")
			require.Len(t, wire, 1)
			// Trying again can't help, so it costs nothing.
			_, err = stepped.Self().Step(ctx, stepped, 0)
			require.ErrorContains(t, err, "reduce pending input")
			require.Len(t, requests(), 1)
		})
	}
}
