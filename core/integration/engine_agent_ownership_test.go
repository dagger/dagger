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
	// CacheResults is how many results the engine's cache holds in all,
	// whoever holds them: the session's, and those kept as cache entries.
	CacheResults int
	OwnerScopes  int
	InstallSpans int
	LazySpans    int
	// ClientRecords is how many clients the session has had.
	ClientRecords int
	// HeapBytes is the engine's live heap after a collection.
	HeapBytes uint64
	// Conversation is how many results the latest conversation the session
	// holds keeps in the cache, itself included: the result and everything
	// it depends on. ConversationTypes counts them by type and field.
	Conversation      int
	ConversationTypes map[string]int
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
// reclaimed and every agent step committed, which leaves the session scopes
// owner scopes, those that hold its agents' committed conversations. With
// heap, it also collects the engine's garbage and reads its live heap.
func (e *clientEngine) holdings(ctx context.Context, t *testctx.T, outer *dagger.Client, scopes int, heap bool) engineHoldings {
	t.Helper()
	var ownership struct {
		Results  int `json:"results"`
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
		if len(ownership.Sessions) == 1 && ownership.Sessions[0].OwnerScopes == scopes {
			settled = true
			break
		}
		time.Sleep(time.Second)
	}
	require.True(t, settled, "work still holds results of its own: %+v", ownership)
	out := engineHoldings{
		CacheResults: ownership.Results,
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

// heldSnapshot is the engine's one session's results, from the cache's
// debug snapshot.
type heldSnapshot struct {
	held    map[uint64]bool
	results map[uint64]heldResult
}

type heldResult struct {
	ID       uint64   `json:"shared_result_id"`
	TypeName string   `json:"type_name"`
	Deps     []uint64 `json:"explicit_dep_ids"`
	Frame    struct {
		Field    string `json:"field"`
		Receiver struct {
			ResultID uint64 `json:"resultID"`
			Call     struct {
				Kind string `json:"kind"`
			} `json:"call"`
		} `json:"receiver"`
	} `json:"result_call"`
}

func (res heldResult) kind() string { return res.TypeName + "." + res.Frame.Field }

func (e *clientEngine) heldSnapshot(ctx context.Context, t *testctx.T, outer *dagger.Client) heldSnapshot {
	t.Helper()
	var snapshot struct {
		SessionResults []struct {
			IDs []uint64 `json:"shared_result_ids"`
		} `json:"session_results"`
		Results []heldResult `json:"results"`
	}
	require.NoError(t, json.Unmarshal([]byte(e.debugGet(ctx, t, outer, "/debug/dagql/cache")), &snapshot))
	require.Len(t, snapshot.SessionResults, 1)
	out := heldSnapshot{held: map[uint64]bool{}, results: map[uint64]heldResult{}}
	for _, id := range snapshot.SessionResults[0].IDs {
		out.held[id] = true
	}
	for _, res := range snapshot.Results {
		out.results[res.ID] = res
	}
	return out
}

// heldTypes counts the results the session holds by type, and by the field
// that made them.
func (s heldSnapshot) heldTypes() map[string]int {
	types := map[string]int{}
	for id := range s.held {
		types[s.results[id].kind()]++
	}
	return types
}

// conversation counts, by type and field, the results that the latest
// conversation the session holds keeps in the cache: the conversation and
// everything it depends on, however indirectly. An agent's conversations are
// the last made in its session, so the latest is the one it committed last.
func (s heldSnapshot) conversation() map[string]int {
	latest := s.latestConversation().ID
	types := map[string]int{}
	if latest == 0 {
		return types
	}
	seen := map[uint64]bool{latest: true}
	queue := []uint64{latest}
	for len(queue) > 0 {
		res := s.results[queue[0]]
		queue = queue[1:]
		types[res.kind()]++
		for _, dep := range res.Deps {
			if _, known := s.results[dep]; known && !seen[dep] {
				seen[dep] = true
				queue = append(queue, dep)
			}
		}
	}
	return types
}

func (s heldSnapshot) latestConversation() heldResult {
	var latest uint64
	for id := range s.held {
		if s.results[id].TypeName == "LLM" && id > latest {
			latest = id
		}
	}
	return s.results[latest]
}

// describeLatestConversation says how the latest conversation names its
// receiver, and what it depends on directly.
func (s heldSnapshot) describeLatestConversation() string {
	latest := s.latestConversation()
	receiver := "none"
	switch {
	case latest.Frame.Receiver.ResultID != 0:
		receiver = "a result, " + s.results[latest.Frame.Receiver.ResultID].kind()
	case latest.Frame.Receiver.Call.Kind != "":
		receiver = "a " + latest.Frame.Receiver.Call.Kind + " call"
	}
	deps := map[string]int{}
	for _, dep := range latest.Deps {
		deps[s.results[dep].kind()]++
	}
	return fmt.Sprintf("%s, receiver: %s, depends on: %s", latest.kind(), receiver, formatHeldTypes(deps, 12))
}

func sumTypes(types map[string]int) int {
	total := 0
	for _, n := range types {
		total += n
	}
	return total
}

func formatHeldTypes(types map[string]int, top int) string {
	names := slices.Collect(func(yield func(string) bool) {
		for name := range types {
			if types[name] != 0 && !yield(name) {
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

// editsModule changes what an agent is bound to: its workspace, and its own
// state.
const editsModule = `
type Edits {
  pub count: Int!

  new(count: Int! = 0) {
    self.count = count
    self
  }

  """
  Writes a file into the workspace.
  """
  pub edit(ws: Workspace!, tag: String!): Changeset! {
    let root = ws.directory("/")
    root.withNewFile("edits/" + tag + ".txt", "edit-" + tag).changes(root)
  }

  """
  Counts a call in the object's own state.
  """
  pub bump(tag: String!): Edits! {
    self.count = count + 1
    self
  }
}
`

// scriptedAgent is an agent on a recorded model, and what the recording has
// the model say.
type scriptedAgent struct {
	agent *agentHandle
	// prompt is what starts a turn, reply what the model ends it with, and
	// tag the argument its tool calls are given in a step.
	prompt, reply func(turn int) string
	tag           func(turn, step int) string
}

// spawnScriptedAgent spawns an agent whose model, recorded, calls each of its
// tools once per step for stepsPerTurn steps of each turn, then says the turn
// is done. Its tool makes and reads a few results, or with edits its tools
// change its workspace and their own state.
func spawnScriptedAgent(ctx context.Context, t *testctx.T, client *dagger.Client, name string, turns, stepsPerTurn int, edits bool) scriptedAgent {
	t.Helper()
	opts := spawnOpts{name: name}
	tools := []string{"churn"}
	if edits {
		// The agent's tools change its workspace and their own state.
		mod := core.NewQuery(client).Directory().
			WithNewFile("dagger.json", `{"name":"edits","engineVersion":"latest","sdk":{"source":"dang"}}`).
			WithNewFile("main.dang", editsModule)
		require.NoError(t, mod.AsModule().Serve(ctx))
		wsID, err := core.NewQuery(client).Directory().WithNewFile("README", name).AsWorkspace().ID(ctx)
		require.NoError(t, err)
		opts.wsID = wsID
		opts.toolIDs = []core.ID{queryID(ctx, t, client, `{ edits { id } }`, "edits.id")}
		tools = []string{"edit", "bump"}
	} else {
		mod := core.NewQuery(client).Directory().
			WithNewFile("dagger.json", `{"name":"exhaust","engineVersion":"latest","sdk":{"source":"dang"}}`).
			WithNewFile("main.dang", exhaustModule)
		require.NoError(t, mod.AsModule().Serve(ctx))
		opts.toolIDs = []core.ID{queryID(ctx, t, client, `{ exhaust { id } }`, "exhaust.id")}
	}

	// The model's side of the conversation, recorded: in each turn it
	// calls the tools once per step, then says the turn is done.
	out := scriptedAgent{
		prompt: func(turn int) string { return fmt.Sprintf("%s turn %d", name, turn) },
		reply:  func(turn int) string { return fmt.Sprintf("%s turn %d done", name, turn) },
		tag:    func(turn, step int) string { return fmt.Sprintf("%s-%d-%d", name, turn, step) },
	}
	script := core.NewQuery(client).LLM()
	var err error
	for turn := range turns {
		script = script.WithPrompt(out.prompt(turn))
		for step := range stepsPerTurn {
			args, err := json.Marshal(map[string]string{"tag": out.tag(turn, step)})
			require.NoError(t, err)
			var calls []core.LLMContentBlockInput
			for _, tool := range tools {
				calls = append(calls, core.LLMContentBlockInput{Kind: core.LLMContentBlockKindToolCall, CallID: "call_" + tool + "_" + out.tag(turn, step), ToolName: tool, Arguments: core.JSON(args)})
			}
			script = script.WithResponse(calls)
			for _, call := range calls {
				script = script.WithToolResult(call.CallID, "", false)
			}
			if step%10 == 9 {
				// Keep each query's chain short.
				script, err = script.Sync(ctx)
				require.NoError(t, err)
			}
		}
		script, err = script.WithResponse([]core.LLMContentBlockInput{{Kind: core.LLMContentBlockKindText, Text: out.reply(turn)}}).Sync(ctx)
		require.NoError(t, err)
	}
	opts.model = cannedRecordingModel(ctx, t, client, script)
	out.agent = spawnAgent(ctx, t, client, opts)
	return out
}

// An agent's step holds what it obtains from the cache only until its
// conversation is committed: its tool calls' results, the values it passes
// them, what it selects on the way. And a committed conversation lets go of
// the one it replaces. So what a session holds for an agent is its current
// conversation, however many steps it took: not each conversation it had,
// nor each tool call's results. Each of the two can be turned off, to see
// what it holds without: every conversation, each still depending on the
// one before, and then every tool call's results as well.
func (EngineSuite) TestAgentStepResultsAreReleased(ctx context.Context, t *testctx.T) {
	outer := connect(ctx, t)
	e := startClientEngine(ctx, t, outer, "agent-ownership")

	const (
		turns        = 2
		stepsPerTurn = 100
	)
	type growth struct{ results, conversation, installSpans, lazySpans, clientRecords, heapBytes float64 }
	// conversation runs an agent through turns of tool-calling steps in a
	// session of its own, and returns how much more the engine holds for
	// each step. A step calls each of its tools once. scopes is how many
	// owner scopes the session is left with between steps.
	conversation := func(t *testctx.T, name string, scopes int, edits bool) growth {
		t.Helper()
		client := e.connect(ctx, t, t.TempDir())
		defer func() { require.NoError(t, client.Close()) }()
		scripted := spawnScriptedAgent(ctx, t, client, name, turns, stepsPerTurn, edits)
		agent, prompt, reply, tag := scripted.agent, scripted.prompt, scripted.reply, scripted.tag

		sample := func() engineHoldings {
			holdings := e.holdings(ctx, t, outer, scopes, true)
			holdings.ConversationTypes = e.heldSnapshot(ctx, t, outer).conversation()
			holdings.Conversation = sumTypes(holdings.ConversationTypes)
			return holdings
		}
		samples := []engineHoldings{sample()}
		for turn := range turns {
			_, got, err := agent.sendAndWait(ctx, t, prompt(turn))
			require.NoError(t, err)
			require.Equal(t, reply(turn), got)
			samples = append(samples, sample())
		}
		for i, sample := range samples {
			t.Logf("%s: after %d steps: %d results held, %d kept by the conversation, %d install spans, %d lazy spans, %d client records, %.1f MiB live heap",
				name, i*stepsPerTurn, sample.Results, sample.Conversation, sample.InstallSpans, sample.LazySpans, sample.ClientRecords, float64(sample.HeapBytes)/(1<<20))
		}
		first, last := samples[0], samples[len(samples)-1]
		final := e.heldSnapshot(ctx, t, outer)
		t.Logf("%s: held by type and field: %s", name, formatHeldTypes(final.heldTypes(), 16))
		t.Logf("%s: the conversation: %s", name, final.describeLatestConversation())
		t.Logf("%s: kept by the conversation, by type and field: %s", name, formatHeldTypes(last.ConversationTypes, 24))
		// What each step adds to what the conversation keeps, over the
		// second turn, per 100 steps.
		added := map[string]int{}
		for kind, n := range last.ConversationTypes {
			added[kind] = n - samples[len(samples)-2].ConversationTypes[kind]
		}
		t.Logf("%s: the last %d steps added to what the conversation keeps: %s", name, stepsPerTurn, formatHeldTypes(added, 24))

		// The conversation is all there: every tool call ran, and its result
		// is what the model was told.
		transcript, _ := agent.snapshot(ctx, t)
		for turn := range turns {
			for _, step := range []int{0, stepsPerTurn - 1} {
				if edits {
					require.Contains(t, transcript, "+edit-"+tag(turn, step))
				} else {
					require.Contains(t, transcript, "b-"+tag(turn, step))
				}
			}
		}

		steps := float64(turns * stepsPerTurn)
		return growth{
			results:       float64(last.Results-first.Results) / steps,
			conversation:  float64(last.Conversation-first.Conversation) / steps,
			installSpans:  float64(last.InstallSpans-first.InstallSpans) / steps,
			lazySpans:     float64(last.LazySpans-first.LazySpans) / steps,
			clientRecords: float64(last.ClientRecords-first.ClientRecords) / steps,
			heapBytes:     (float64(last.HeapBytes) - float64(first.HeapBytes)) / steps,
		}
	}

	// The first conversation an engine has pays for what the engine sets up
	// once, which the others' heap growth would not show.
	conversation(t, "warmup", 1, false)

	// Each agent's committed conversation is held under an owner scope.
	detached := conversation(t, "detached", 1, false)
	detachedEdits := conversation(t, "detached-edits", 1, true)
	e.debugGet(ctx, t, outer, "/debug/dagql/ownership?conversation_detach=off")
	released := conversation(t, "released", 0, false)
	releasedEdits := conversation(t, "released-edits", 0, true)
	e.debugGet(ctx, t, outer, "/debug/dagql/ownership?scoped_release=off")
	kept := conversation(t, "kept", 0, false)
	t.Logf("per step, steps released and conversations detached: %+v", detached)
	t.Logf("per step, steps released: %+v", released)
	t.Logf("per step, all kept for the session: %+v", kept)
	t.Logf("per step with edits, steps released and conversations detached: %+v", detachedEdits)
	t.Logf("per step with edits, steps released: %+v", releasedEdits)

	// The session holds the agent's current conversation, which keeps
	// nothing of the steps before it.
	require.LessOrEqual(t, detached.results, 0.25, "a step leaves the session holding no more than it did")
	require.LessOrEqual(t, detached.conversation, 0.25, "a conversation keeps nothing of the conversations before it")
	// Without the detach, a step adds two results to the conversation's own
	// chain: the model's response and the tool's result. Nothing else it
	// made is held.
	require.LessOrEqual(t, released.results, 2.25, "a step leaves the session holding the conversation's chain, not its tool calls' results")
	require.GreaterOrEqual(t, released.conversation, 1.9, "without the detach, a conversation keeps every conversation before it")
	require.Greater(t, kept.results, released.results+0.9, "without the release, each tool call's result stays held too")
	// A conversation is bound to a workspace, and a workspace still keeps
	// the versions it was made from, each with the change that made it. The
	// detach lets go of the conversation's own chain, and of the workspace
	// and tool states only that chain's calls were given.
	require.LessOrEqual(t, detachedEdits.results, 0.25)
	require.Less(t, detachedEdits.conversation, releasedEdits.conversation-4)
	require.LessOrEqual(t, detached.lazySpans, 0.25, "the session's records of a conversation go with it")
}
