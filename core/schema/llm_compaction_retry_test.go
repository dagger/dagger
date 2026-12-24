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
	"github.com/stretchr/testify/require"
)

// compactLoop runs a tool loop of the given number of task requests. It
// returns the numbers of the ones that a handoff request preceded.
func compactLoop(t *testing.T, steps int, prompt string, task func(n int) providerReply, handoff providerReply, run dagql.Selector, setup ...dagql.Selector) (handoffs []int, result dagql.ObjectResult[*core.LLM]) {
	t.Helper()
	tasks := 0
	var requests func() []string
	config, env, requests := compactionProvider(t, func(n int, w http.ResponseWriter, _ *http.Request) {
		if n > 3*steps {
			http.Error(w, "too many requests", http.StatusBadRequest)
			return
		}
		if isHandoff(requests()[n-1]) {
			handoffs = append(handoffs, tasks+1)
			handoff.write(w)
			return
		}
		tasks++
		reply := task(tasks)
		if tasks < steps {
			reply.toolID = fmt.Sprintf("tool-%d", tasks)
		} else {
			reply.text = "done"
		}
		reply.write(w)
	})
	ctx, srv, _, _ := compactionSession(t, config, env)
	chain := append(compactionSeed(), setup...)
	require.NoError(t, srv.Select(ctx, srv.Root(), &result, append(chain, promptSelector(prompt), run)...))
	require.Equal(t, steps, tasks)
	reply, _ := result.Self().LastReply()
	require.Equal(t, "done", reply)
	return handoffs, result
}

// The caller's cap also bounds a handoff it didn't ask for, so one too tight
// for a summary must not fail work that still fits.
func TestCompactionCutOffByCallerLimit(t *testing.T) {
	handoffs, result := compactLoop(t, 6, "task",
		func(int) providerReply { return providerReply{input: 2000, output: 1} },
		providerReply{text: "half", input: 998, output: 1024, stop: "max_tokens"},
		dagql.Selector{Field: "loop", View: "v1.0.0", Args: []dagql.NamedInput{{Name: "maxTokens", Value: dagql.Opt(dagql.Int(1024))}}})
	require.Equal(t, []int{3}, handoffs, "one attempt, not one per step")
	require.Zero(t, result.Self().RetainedMessageCount())
	usage, err := result.Self().TokenUsage(t.Context(), nil)
	require.NoError(t, err)
	require.EqualValues(t, 6*2001+998+1024, usage.TotalTokens)
}

// A pass that couldn't shrink the context enough won't do better a step later.
func TestCompactionWaitsForGrowth(t *testing.T) {
	loop := dagql.Selector{Field: "loop"}
	t.Run("discarded", func(t *testing.T) {
		// The context grows by 100 tokens a step. Retry after 250.
		handoffs, _ := compactLoop(t, 12, "task",
			func(n int) providerReply { return providerReply{input: 900 + 100*n, output: 1} },
			providerReply{text: strings.Repeat("x", 16_800), input: 998, output: 3500}, loop)
		require.Equal(t, []int{3, 6, 9, 12}, handoffs)
	})
	t.Run("applied", func(t *testing.T) {
		// The pending request alone is over the threshold, and stays.
		handoffs, result := compactLoop(t, 6, strings.Repeat("pending ", 1000),
			func(int) providerReply { return providerReply{input: 2000, output: 1} },
			providerReply{text: "handoff", input: 998, output: 1}, loop)
		require.Equal(t, []int{3}, handoffs)
		require.NotZero(t, result.Self().RetainedMessageCount())
	})
	// Tool declarations and other overhead of the request alone are over the
	// threshold. They aren't growth, but what joins the conversation is.
	for name, tc := range map[string]struct {
		grow int
		want []int
	}{"overhead": {0, []int{3}}, "overhead and growth": {100, []int{3, 7}}} {
		t.Run(name, func(t *testing.T) {
			handoffs, _ := compactLoop(t, 10, "task",
				func(n int) providerReply { return providerReply{input: 2000 + tc.grow*n, output: 1} },
				providerReply{text: "handoff", input: 998, output: 1}, loop)
			require.Equal(t, tc.want, handoffs)
		})
	}
}

// Holding off the next pass must not keep a conversation from recovering.
func TestCompactionAfterDiscard(t *testing.T) {
	const cutOff = "max_tokens"
	for _, tc := range []struct {
		name, model string
		threshold   int // explicit, or zero for the default
		input       int
	}{
		{"known window", "claude-sonnet-4-6", 0, 185_000},
		{"unknown window", "claude-not-in-catalog", 100_000, 124_000},
	} {
		// The provider rejects the task as too long until it is compacted.
		// Its estimate of the context can differ from ours.
		t.Run("rejected request/"+tc.name, func(t *testing.T) {
			var requests func() []string
			handoffs := 0
			config, env, requests := compactionProvider(t, func(n int, w http.ResponseWriter, _ *http.Request) {
				request := requests()[n-1]
				switch {
				case isHandoff(request):
					handoffs++
					if handoffs == 1 {
						providerReply{text: "half", input: 998, output: 4096, stop: cutOff}.write(w)
						return
					}
					compactionReply(w, "handoff", "")
				case n <= 2:
					providerReply{toolID: fmt.Sprintf("tool-%d", n), input: tc.input, output: 1}.write(w)
				case strings.Contains(request, `"tool-1"`):
					http.Error(w, "prompt is too long", http.StatusBadRequest)
				default:
					compactionReply(w, "done", "")
				}
			})
			ctx, srv, agents, server := compactionSession(t, config, env)
			ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			seed := []dagql.Selector{{Field: "llm", Args: []dagql.NamedInput{{Name: "model", Value: dagql.Opt(dagql.String(tc.model))}}}}
			if tc.threshold > 0 {
				seed = append(seed, dagql.Selector{Field: "withAutoCompaction", Args: []dagql.NamedInput{
					{Name: "enabled", Value: dagql.Boolean(true)}, {Name: "threshold", Value: dagql.Opt(dagql.Int(tc.threshold))},
				}})
			}
			var base dagql.ObjectResult[*core.LLM]
			require.NoError(t, srv.Select(ctx, srv.Root(), &base, seed...))
			agent, err := spawnIdentityAgent(ctx, srv, base)
			require.NoError(t, err)
			rt, err := agents.Require(ctx, agent)
			require.NoError(t, err)
			_, err = agents.Send(ctx, agent, "task", "")
			require.NoError(t, err)
			state, err := rt.WaitSettled(ctx)
			require.NoError(t, err)
			require.Equal(t, core.AgentStateFailed, state)
			require.Len(t, requests(), 4, "two tasks, the discarded handoff and the rejected task")

			require.NoError(t, rt.Resume(ctx))
			state, err = rt.WaitSettled(ctx)
			require.NoError(t, err)
			require.Equal(t, core.AgentStateIdle, state)
			require.Len(t, requests(), 6, "a new handoff, then the task")
			reply, _ := rt.Snapshot().Self().LastReply()
			require.Equal(t, "done", reply)
			require.EqualValues(t, 2, server.calls.Load(), "no action repeated")
			usage, err := rt.Snapshot().Self().TokenUsage(ctx, srv)
			require.NoError(t, err)
			require.EqualValues(t, 2*(tc.input+1)+998+4096+2*999, usage.TotalTokens)
		})
	}

	// The next pass comes while a short response still fits, not at the end
	// of the window.
	t.Run("little room left", func(t *testing.T) {
		handoffs, _ := compactLoop(t, 6, "task", func(n int) providerReply {
			return providerReply{input: 180_000 + 4000*max(0, n-2), output: 1}
		}, providerReply{text: "half", input: 998, output: 4096, stop: cutOff}, dagql.Selector{Field: "loop"},
			dagql.Selector{Field: "withoutAutoCompactionThreshold"})
		// 180k is past the threshold, and 192k leaves 4k for a response.
		require.Equal(t, []int{3, 6}, handoffs)
	})
}

// A handoff that takes too long isn't worth failing the task for.
func TestCompactionTimeout(t *testing.T) {
	timeout := core.LLMCompactionTimeout
	core.LLMCompactionTimeout = 200 * time.Millisecond
	t.Cleanup(func() { core.LLMCompactionTimeout = timeout })

	// Report the input, then stay busy until the request is abandoned.
	stall := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-4-6\",\"content\":[],\"usage\":{\"input_tokens\":998,\"output_tokens\":0}}}\n\n")
		for {
			fmt.Fprint(w, "event: ping\ndata: {\"type\":\"ping\"}\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	start := func(t *testing.T, filled int) (context.Context, *dagql.Server, dagql.ObjectResult[*core.LLM], func() []string, *compactionTrace) {
		t.Helper()
		var requests func() []string
		config, env, requests := compactionProvider(t, func(n int, w http.ResponseWriter, r *http.Request) {
			if isHandoff(requests()[n-1]) {
				stall(w, r)
				return
			}
			providerReply{text: fmt.Sprintf("answer %d", n), input: filled, output: 1}.write(w)
		})
		ctx, srv, _, _ := compactionSession(t, config, env)
		ctx, spans := traceCompactions(t, ctx)
		var llm dagql.ObjectResult[*core.LLM]
		require.NoError(t, srv.Select(ctx, srv.Root(), &llm, append(compactionSeed(),
			promptSelector("first"), dagql.Selector{Field: "step"}, promptSelector("second"))...))
		return ctx, srv, llm, requests, spans
	}
	step := dagql.Selector{Field: "step"}

	t.Run("automatic", func(t *testing.T) {
		ctx, srv, llm, requests, spans := start(t, 2000)
		var result dagql.ObjectResult[*core.LLM]
		require.NoError(t, srv.Select(ctx, llm, &result, step, promptSelector("third"), step))
		require.Len(t, requests(), 4, "one handoff, not one per step")
		reply, _ := result.Self().LastReply()
		require.Equal(t, "answer 4", reply)
		require.Zero(t, result.Self().RetainedMessageCount())
		usage, err := result.Self().TokenUsage(ctx, srv)
		require.NoError(t, err)
		require.EqualValues(t, 3*2001+998, usage.TotalTokens, "with what the provider had reported")
		spans.finished(t, 1)[0].check(t, "auto", "discarded", nil)
	})
	t.Run("over the window", func(t *testing.T) {
		ctx, srv, llm, requests, _ := start(t, 250_000)
		var result dagql.ObjectResult[*core.LLM]
		err := srv.Select(ctx, llm, &result, step)
		require.ErrorContains(t, err, "active context still exceeds")
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Len(t, requests(), 2)
	})
	t.Run("manual", func(t *testing.T) {
		ctx, srv, llm, _, _ := start(t, 2000)
		var result dagql.ObjectResult[*core.LLM]
		require.ErrorIs(t, srv.Select(ctx, llm, &result, dagql.Selector{Field: "compact"}), context.DeadlineExceeded)
	})
	t.Run("caller's own deadline", func(t *testing.T) {
		ctx, srv, llm, requests, spans := start(t, 2000)
		ctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()
		var result dagql.ObjectResult[*core.LLM]
		require.Error(t, srv.Select(ctx, llm, &result, step))
		require.Len(t, requests(), 2)
		spans.finished(t, 1)[0].check(t, "auto", "cancelled", nil)
	})
}

// Without a summary, a context past the window can't go on. Say why.
func TestDiscardedCompactionOverWindow(t *testing.T) {
	config, env, requests := compactionProvider(t, func(n int, w http.ResponseWriter, _ *http.Request) {
		if n == 1 {
			providerReply{text: "answer", input: 250_000, output: 1}.write(w)
			return
		}
		providerReply{text: "half", input: 998, output: 4096, stop: "max_tokens"}.write(w)
	})
	ctx, srv, _, _ := compactionSession(t, config, env)
	var result dagql.ObjectResult[*core.LLM]
	step := dagql.Selector{Field: "step"}
	err := srv.Select(ctx, srv.Root(), &result, append(compactionSeed(), promptSelector("first"), step, promptSelector("second"), step)...)
	require.ErrorContains(t, err, "active context still exceeds")
	require.ErrorContains(t, err, "model finished: max_tokens")
	require.Len(t, requests(), 2)
}

// Reasoning counts as output. The effort chosen for the task must not leave a
// handoff without room for its text.
func TestCompactionWithReasoning(t *testing.T) {
	type payload struct {
		MaxTokens    int                     `json:"max_tokens"`
		OutputConfig struct{ Effort string } `json:"output_config"`
	}
	for _, effort := range []string{"high", "max"} {
		t.Run(effort, func(t *testing.T) {
			var requests func() []string
			config, env, requests := compactionProvider(t, func(n int, w http.ResponseWriter, _ *http.Request) {
				if n != 2 {
					compactionReply(w, "answer", "")
					return
				}
				// Even at the lightest effort, think past the text limit.
				var request payload
				if err := json.Unmarshal([]byte(requests()[n-1]), &request); err != nil {
					t.Error(err)
				}
				reply := providerReply{text: "handoff", input: 998, output: 6000}
				if request.MaxTokens < reply.output || request.OutputConfig.Effort != "low" {
					reply.output, reply.stop = request.MaxTokens, "max_tokens"
				}
				reply.write(w)
			})
			ctx, srv, _, _ := compactionSession(t, config, env)
			var result dagql.ObjectResult[*core.LLM]
			step := dagql.Selector{Field: "step", View: "v1.0.0"}
			require.NoError(t, srv.Select(ctx, srv.Root(), &result, append(compactionSeed(),
				dagql.Selector{Field: "withReasoningEffort", Args: []dagql.NamedInput{{Name: "effort", Value: dagql.String(effort)}}},
				promptSelector("first"+strings.Repeat(" detail", 100)), step, promptSelector("second"), step)...))
			require.Equal(t, core.LLMMessageRoleSummary, result.Self().Messages[1].Role)
			var got []payload
			for _, request := range requests() {
				var p payload
				require.NoError(t, json.Unmarshal([]byte(request), &p))
				got = append(got, p)
			}
			require.Len(t, got, 3)
			require.Equal(t, 20_480, got[1].MaxTokens)
			require.Equal(t, "low", got[1].OutputConfig.Effort)
			for _, i := range []int{0, 2} {
				require.Equal(t, 128_000, got[i].MaxTokens)
				require.Equal(t, effort, got[i].OutputConfig.Effort, "the task keeps its effort")
			}
		})
	}
}
