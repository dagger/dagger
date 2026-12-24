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
	"github.com/dagger/dagger/dagql/call"
	"github.com/stretchr/testify/require"
)

func isHandoff(request string) bool {
	return strings.Contains(request, "CONTEXT CHECKPOINT COMPACTION")
}

// A legacy client can't turn compaction off, but can cap its API calls. Every
// response here fills the context past the threshold.
func TestCompactionWithinCallLimit(t *testing.T) {
	const legacy, modern call.View = "v0.21.5", "v1.0.1"
	start := func(t *testing.T, limit int, tools bool) (context.Context, *dagql.Server, dagql.ObjectResult[*core.LLM], func() (handoffs, tasks int)) {
		t.Helper()
		var requests func() []string
		config, env, requests := compactionProvider(t, func(n int, w http.ResponseWriter, _ *http.Request) {
			reply := providerReply{text: "answer", input: 2000, output: 1}
			if n > 10 {
				http.Error(w, "limit ignored", http.StatusBadRequest)
				return
			}
			if tools && n > 1 && !isHandoff(requests()[n-1]) {
				reply.toolID = fmt.Sprintf("tool-%d", n)
			}
			reply.write(w)
		})
		ctx, srv, _, _ := compactionSession(t, config, env)
		args := []dagql.NamedInput{{Name: "model", Value: dagql.Opt(dagql.String("claude-sonnet-4-6"))}}
		if limit > 0 {
			args = append(args, dagql.NamedInput{Name: "maxAPICalls", Value: dagql.Opt(dagql.Int(limit))})
		}
		var seeded dagql.ObjectResult[*core.LLM]
		require.NoError(t, srv.Select(ctx, srv.Root(), &seeded,
			dagql.Selector{Field: "llm", View: legacy, Args: args}, compactionSeed()[3],
			promptSelector("first"+strings.Repeat(" detail", 100)),
			dagql.Selector{Field: "loop", View: legacy},
			promptSelector("second")))
		return ctx, srv, seeded, func() (handoffs, tasks int) {
			for _, request := range requests()[1:] {
				if isHandoff(request) {
					handoffs++
				} else {
					tasks++
				}
			}
			return handoffs, tasks
		}
	}

	// The second step has nothing to compact; the third needs two more calls.
	for limit, wantHandoffs := range map[int]int{1: 0, 2: 1, 3: 1, 4: 1, 5: 2} {
		t.Run(fmt.Sprintf("loop until %d", limit), func(t *testing.T) {
			ctx, srv, seeded, count := start(t, limit, true)
			var result dagql.ObjectResult[*core.LLM]
			err := srv.Select(ctx, seeded, &result, dagql.Selector{Field: "loop", View: legacy})
			require.ErrorContains(t, err, fmt.Sprintf("reached step limit: %d", limit))
			handoffs, tasks := count()
			require.Equal(t, limit, handoffs+tasks)
			require.Equal(t, wantHandoffs, handoffs)
		})
	}
	for name, tc := range map[string]struct {
		limit, handoffs int
		run             dagql.Selector
	}{
		"loop within limit":   {2, 1, dagql.Selector{Field: "loop", View: legacy}},
		"loop at limit":       {1, 0, dagql.Selector{Field: "loop", View: legacy}},
		"standalone step":     {5, 0, dagql.Selector{Field: "step", View: legacy}},
		"step without limit":  {0, 1, dagql.Selector{Field: "step", View: legacy}},
		"modern step limit":   {0, 1, dagql.Selector{Field: "loop", View: modern, Args: []dagql.NamedInput{{Name: "maxSteps", Value: dagql.Opt(dagql.Int(1))}}}},
		"step limit replaces": {1, 1, dagql.Selector{Field: "loop", View: modern, Args: []dagql.NamedInput{{Name: "maxSteps", Value: dagql.Opt(dagql.Int(1))}}}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, srv, seeded, count := start(t, tc.limit, false)
			var result dagql.ObjectResult[*core.LLM]
			require.NoError(t, srv.Select(ctx, seeded, &result, tc.run))
			handoffs, tasks := count()
			require.Equal(t, 1, tasks)
			require.Equal(t, tc.handoffs, handoffs)
			require.False(t, result.Self().HasPending())
		})
	}
}

// The cap has to survive the way a legacy client passes it, whether or not it
// names a model.
func TestLegacyCallLimitFromQuery(t *testing.T) {
	for _, model := range []string{"", `model: "claude-sonnet-4-6", `} {
		config, env, requests := compactionProvider(t, func(n int, w http.ResponseWriter, _ *http.Request) {
			if n > 5 {
				http.Error(w, "limit ignored", http.StatusBadRequest)
				return
			}
			compactionReply(w, "", fmt.Sprintf("tool-%d", n))
		})
		config.DefaultProvider, config.DefaultModel = "anthropic", "claude-sonnet-4-6"
		ctx, srv, _, _ := compactionSession(t, config, env)
		srv.View = "v0.21.5"
		_, err := srv.Query(ctx, `{llm(`+model+`maxAPICalls: 2) {withPrompt(prompt: "task") {loop {lastReply}}}}`, nil)
		require.ErrorContains(t, err, "reached step limit: 2")
		require.Len(t, requests(), 2)
	}
}

// The caller's cap on the model's output covers the handoff it didn't ask for.
func TestCompactionWithinOutputLimit(t *testing.T) {
	for _, op := range []string{"step", "loop"} {
		for _, tc := range []struct{ limit, handoff int }{{128, 128}, {10_000, 4096}} {
			t.Run(fmt.Sprintf("%s/%d", op, tc.limit), func(t *testing.T) {
				config, env, requests := compactionProvider(t, func(n int, w http.ResponseWriter, _ *http.Request) {
					providerReply{text: "handoff", input: 2000, output: 1}.write(w)
				})
				ctx, dag, _ := newLiveLLMMetadataTest(t, false, config, env)
				run := dagql.Selector{Field: op, View: "v1.0.0", Args: []dagql.NamedInput{{Name: "maxTokens", Value: dagql.Opt(dagql.Int(tc.limit))}}}
				var result dagql.ObjectResult[*core.LLM]
				require.NoError(t, dag.Select(ctx, dag.Root(), &result, compactionSeed()[0], compactionSeed()[3],
					promptSelector("first"+strings.Repeat(" detail", 100)), run, promptSelector("second"), run))
				var limits []int
				for i, request := range requests() {
					var payload struct {
						MaxTokens int `json:"max_tokens"`
					}
					require.NoError(t, json.Unmarshal([]byte(request), &payload))
					limits = append(limits, payload.MaxTokens)
					require.Equal(t, i == 1, isHandoff(request))
				}
				require.Equal(t, []int{tc.limit, tc.handoff, tc.limit}, limits)
			})
		}
	}
}

// A handoff cut off by its output limit is unusable but charged, every time.
func TestAgentKeepsTruncatedHandoffUsage(t *testing.T) {
	truncated := providerReply{text: "half a hand", input: 998, output: 4096, stop: "max_tokens"}
	config, env, requests := compactionProvider(t, func(n int, w http.ResponseWriter, _ *http.Request) {
		switch n {
		case 1, 2:
			compactionReply(w, "", fmt.Sprintf("tool-%d", n))
		case 3, 4, 7, 8:
			truncated.write(w)
		case 5, 9:
			compactionReply(w, "handoff", "")
		case 6:
			compactionReply(w, "done", "")
		default:
			http.Error(w, "unexpected extra request", http.StatusBadRequest)
		}
	})
	ctx, srv, agents, server := compactionSession(t, config, env)
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var base dagql.ObjectResult[*core.LLM]
	require.NoError(t, srv.Select(ctx, srv.Root(), &base, compactionSeed()...))
	agent, err := spawnIdentityAgent(ctx, srv, base)
	require.NoError(t, err)
	rt, err := agents.Require(ctx, agent)
	require.NoError(t, err)

	const reply, charge = 998 + 1, 998 + 4096
	check := func(tokens int) {
		t.Helper()
		var usage dagql.ObjectResult[*core.LLMTokenUsage]
		require.NoError(t, srv.Select(ctx, agent, &usage, dagql.Selector{Field: "tokenUsage"}))
		require.EqualValues(t, tokens, usage.Self().TotalTokens)
	}
	read := func(full bool) (roles []core.LLMMessageRole) {
		t.Helper()
		var msgs dagql.Array[*core.LLMMessage]
		require.NoError(t, srv.Select(ctx, agent, &msgs, dagql.Selector{Field: "messages", Args: []dagql.NamedInput{{Name: "includeCompacted", Value: dagql.Boolean(full)}}}))
		for _, msg := range msgs {
			require.NotContains(t, msg.TextContent(), "half a hand")
			roles = append(roles, msg.Role)
		}
		return roles
	}

	// Automatic: the turn fails with the provider's reason and its input
	// pending. A resume tries again, at a new charge.
	_, err = agents.Send(ctx, agent, "task", "")
	require.NoError(t, err)
	for i := range 2 {
		if i > 0 {
			require.NoError(t, agents.Resume(ctx, rt))
		}
		state, err := rt.WaitSettled(ctx)
		require.NoError(t, err)
		require.Equal(t, core.AgentStateFailed, state)
		require.Equal(t, "auto-compact: model finished: max_tokens", rt.LoopError())
		require.Len(t, requests(), 3+i)
		check(2*reply + (i+1)*charge)
		require.NotContains(t, read(true), core.LLMMessageRoleSummary)
		require.Len(t, read(false), 6)
		require.True(t, rt.Snapshot().Self().HasPending())
	}
	require.NoError(t, agents.Resume(ctx, rt))
	state, err := rt.WaitSettled(ctx)
	require.NoError(t, err)
	require.Equal(t, core.AgentStateIdle, state)
	check(4*reply + 2*charge)
	require.EqualValues(t, 2, server.calls.Load(), "no action repeated")

	// Manual: the same, leaving the idle agent and its last handoff alone.
	before := read(false)
	compact := func() error {
		var id core.AgentID
		return srv.Select(ctx, agent, &id, dagql.Selector{Field: "compact"})
	}
	for i := range 2 {
		var finished *core.ModelFinishedError
		require.ErrorAs(t, compact(), &finished)
		require.Equal(t, "max_tokens", finished.Reason)
		check(4*reply + (3+i)*charge)
		require.Equal(t, before, read(false))
		require.Equal(t, core.AgentStateIdle, rt.State())
	}
	require.NoError(t, compact())
	check(5*reply + 4*charge)
	require.Len(t, requests(), 9)
	require.Equal(t, []core.LLMMessageRole{core.LLMMessageRoleSystem, core.LLMMessageRoleSummary}, read(false))
}
