package schema

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/stretchr/testify/require"
)

// compactLoop runs a tool loop of the given number of task requests. It
// returns the numbers of the ones that a handoff request preceded.
func compactLoop(t *testing.T, steps int, prompt string, task func(n int) providerReply, handoff providerReply, run dagql.Selector) (handoffs []int, result dagql.ObjectResult[*core.LLM]) {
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
	require.NoError(t, srv.Select(ctx, srv.Root(), &result, append(compactionSeed(), promptSelector(prompt), run)...))
	require.Equal(t, steps, tasks)
	reply, _ := result.Self().LastReply()
	require.Equal(t, "done", reply)
	return handoffs, result
}

// A released client can neither raise the handoff's cap nor turn compaction
// off, so a cap too tight for a summary must not fail work that still fits.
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
