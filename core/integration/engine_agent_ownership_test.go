package core

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

// engineHoldings is what an engine with one live session holds for it, read
// from the engine's debug handlers.
type engineHoldings struct {
	// Results is how many results the session holds, InstallSpans and
	// LazySpans how many of its records of them.
	Results      int
	OwnerScopes  int
	InstallSpans int
	LazySpans    int
	// ClientRecords is how many clients the session has had.
	ClientRecords int
	// HeapBytes is the engine's live heap after a collection.
	HeapBytes uint64
}

// debugGet reads a path of the client engine's debug handlers.
func (e *clientEngine) debugGet(ctx context.Context, t *testctx.T, outer *dagger.Client, path string) string {
	t.Helper()
	out, err := core.NewQuery(outer).Container().From(alpineImage).
		WithServiceBinding("dev-engine", e.service).
		WithEnvVariable("READ", rand.Text()).
		WithExec([]string{"wget", "-qO-", "http://dev-engine:6060" + path}).
		Stdout(ctx)
	require.NoError(t, err)
	return out
}

// holdings reads what the engine holds for its one session, once no piece
// of work holds anything of its own anymore: every function call's client is
// reclaimed and every agent step committed. With heap, it also collects the
// engine's garbage and reads its live heap.
func (e *clientEngine) holdings(ctx context.Context, t *testctx.T, outer *dagger.Client, heap bool) engineHoldings {
	t.Helper()
	var ownership struct {
		Sessions []struct {
			Results      int `json:"results"`
			OwnerScopes  int `json:"owner_scopes"`
			InstallSpans int `json:"install_spans"`
			LazySpans    int `json:"lazy_spans"`
		} `json:"sessions"`
	}
	settled := false
	for range 90 {
		require.NoError(t, json.Unmarshal([]byte(e.debugGet(ctx, t, outer, "/debug/dagql/ownership")), &ownership))
		if len(ownership.Sessions) == 1 && ownership.Sessions[0].OwnerScopes == 0 {
			settled = true
			break
		}
		time.Sleep(time.Second)
	}
	require.True(t, settled, "work still holds results of its own: %+v", ownership)
	out := engineHoldings{
		Results:      ownership.Sessions[0].Results,
		OwnerScopes:  ownership.Sessions[0].OwnerScopes,
		InstallSpans: ownership.Sessions[0].InstallSpans,
		LazySpans:    ownership.Sessions[0].LazySpans,
	}
	var lifecycle struct {
		Records int `json:"records"`
	}
	require.NoError(t, json.Unmarshal([]byte(e.debugGet(ctx, t, outer, "/debug/client-lifecycle")), &lifecycle))
	out.ClientRecords = lifecycle.Records
	if heap {
		e.debugGet(ctx, t, outer, "/debug/gc")
		e.debugGet(ctx, t, outer, "/debug/gc")
		var vars struct {
			Memstats struct{ HeapAlloc uint64 } `json:"memstats"`
		}
		require.NoError(t, json.Unmarshal([]byte(e.debugGet(ctx, t, outer, "/debug/vars")), &vars))
		out.HeapBytes = vars.Memstats.HeapAlloc
	}
	return out
}

// heldTypes counts the results the engine's one session holds by type, and
// by the field that made them for the types that are not a conversation's.
func (e *clientEngine) heldTypes(ctx context.Context, t *testctx.T, outer *dagger.Client) map[string]int {
	t.Helper()
	var snapshot struct {
		SessionResults []struct {
			IDs []uint64 `json:"shared_result_ids"`
		} `json:"session_results"`
		Results []struct {
			ID       uint64 `json:"shared_result_id"`
			TypeName string `json:"type_name"`
			Frame    struct {
				Field string `json:"field"`
			} `json:"result_call"`
		} `json:"results"`
	}
	require.NoError(t, json.Unmarshal([]byte(e.debugGet(ctx, t, outer, "/debug/dagql/cache")), &snapshot))
	require.Len(t, snapshot.SessionResults, 1)
	held := map[uint64]bool{}
	for _, id := range snapshot.SessionResults[0].IDs {
		held[id] = true
	}
	types := map[string]int{}
	for _, res := range snapshot.Results {
		if held[res.ID] {
			types[res.TypeName+"."+res.Frame.Field]++
		}
	}
	return types
}

func formatHeldTypes(types map[string]int, top int) string {
	names := slices.Collect(func(yield func(string) bool) {
		for name := range types {
			if !yield(name) {
				return
			}
		}
	})
	sort.Slice(names, func(i, j int) bool {
		if types[names[i]] != types[names[j]] {
			return types[names[i]] > types[names[j]]
		}
		return names[i] < names[j]
	})
	var parts []string
	for i, name := range names {
		if i == top {
			break
		}
		parts = append(parts, fmt.Sprintf("%s=%d", name, types[name]))
	}
	return strings.Join(parts, " ")
}

// An agent's step holds what it obtains from the cache only until its
// conversation is committed: its tool calls' results, the values it passes
// them, what it selects on the way. So a conversation's steps leave the
// session holding what the conversation is made of, its own chain of
// prompts, responses and tool results, and not something more for every
// tool call. With the release turned off, each tool call leaves its result
// held as well.
func (EngineSuite) TestAgentStepResultsAreReleased(ctx context.Context, t *testctx.T) {
	outer := connect(ctx, t)
	e := startClientEngine(ctx, t, outer, "agent-ownership")

	const (
		turns        = 2
		stepsPerTurn = 100
	)
	type growth struct{ results, installSpans, lazySpans, clientRecords, heapBytes float64 }
	// conversation runs an agent through turns of tool-calling steps in a
	// session of its own, and returns how much more the engine holds for
	// each step.
	conversation := func(t *testctx.T, name string) growth {
		t.Helper()
		client := e.connect(ctx, t, t.TempDir())
		defer func() { require.NoError(t, client.Close()) }()
		mod := core.NewQuery(client).Directory().
			WithNewFile("dagger.json", `{"name":"exhaust","engineVersion":"latest","sdk":{"source":"dang"}}`).
			WithNewFile("main.dang", exhaustModule)
		require.NoError(t, mod.AsModule().Serve(ctx))
		exhaustID := queryID(ctx, t, client, `{ exhaust { id } }`, "exhaust.id")

		// The model's side of the conversation, recorded: in each turn it
		// calls the tool once per step, then says the turn is done.
		prompt := func(turn int) string { return fmt.Sprintf("%s turn %d", name, turn) }
		reply := func(turn int) string { return fmt.Sprintf("%s turn %d done", name, turn) }
		tag := func(turn, step int) string { return fmt.Sprintf("%s-%d-%d", name, turn, step) }
		script := core.NewQuery(client).LLM()
		var err error
		for turn := range turns {
			script = script.WithPrompt(prompt(turn))
			for step := range stepsPerTurn {
				args, err := json.Marshal(map[string]string{"tag": tag(turn, step)})
				require.NoError(t, err)
				callID := "call_" + tag(turn, step)
				script = script.
					WithResponse([]core.LLMContentBlockInput{{Kind: core.LLMContentBlockKindToolCall, CallID: callID, ToolName: "churn", Arguments: core.JSON(args)}}).
					WithToolResult(callID, "", false)
				if step%10 == 9 {
					// Keep each query's chain short.
					script, err = script.Sync(ctx)
					require.NoError(t, err)
				}
			}
			script, err = script.WithResponse([]core.LLMContentBlockInput{{Kind: core.LLMContentBlockKindText, Text: reply(turn)}}).Sync(ctx)
			require.NoError(t, err)
		}
		model := cannedRecordingModel(ctx, t, client, script)
		agent := spawnAgent(ctx, t, client, spawnOpts{model: model, name: name, toolIDs: []core.ID{exhaustID}})

		samples := []engineHoldings{e.holdings(ctx, t, outer, true)}
		for turn := range turns {
			_, got, err := agent.sendAndWait(ctx, t, prompt(turn))
			require.NoError(t, err)
			require.Equal(t, reply(turn), got)
			samples = append(samples, e.holdings(ctx, t, outer, true))
		}
		for i, sample := range samples {
			t.Logf("%s: after %d steps: %d results held, %d install spans, %d lazy spans, %d client records, %.1f MiB live heap",
				name, i*stepsPerTurn, sample.Results, sample.InstallSpans, sample.LazySpans, sample.ClientRecords, float64(sample.HeapBytes)/(1<<20))
		}
		t.Logf("%s: held by type and field: %s", name, formatHeldTypes(e.heldTypes(ctx, t, outer), 16))

		// The conversation is all there: every tool call ran, and its result
		// is what the model was told.
		transcript, _ := agent.snapshot(ctx, t)
		for turn := range turns {
			for _, step := range []int{0, stepsPerTurn - 1} {
				require.Contains(t, transcript, "b-"+tag(turn, step))
			}
		}

		first, last := samples[0], samples[len(samples)-1]
		steps := float64(turns * stepsPerTurn)
		return growth{
			results:       float64(last.Results-first.Results) / steps,
			installSpans:  float64(last.InstallSpans-first.InstallSpans) / steps,
			lazySpans:     float64(last.LazySpans-first.LazySpans) / steps,
			clientRecords: float64(last.ClientRecords-first.ClientRecords) / steps,
			heapBytes:     (float64(last.HeapBytes) - float64(first.HeapBytes)) / steps,
		}
	}

	released := conversation(t, "released")
	e.debugGet(ctx, t, outer, "/debug/dagql/ownership?scoped_release=off")
	kept := conversation(t, "kept")
	t.Logf("per step, released: %+v", released)
	t.Logf("per step, kept for the session: %+v", kept)

	// A step adds two results to the conversation's own chain: the model's
	// response and the tool's result. Nothing else it made is held.
	require.LessOrEqual(t, released.results, 2.25, "a step leaves the session holding the conversation's chain, not its tool calls' results")
	require.Greater(t, kept.results, released.results+0.9, "without the release, each tool call's result stays held too")
}
