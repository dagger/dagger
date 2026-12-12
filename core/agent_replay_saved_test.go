package core

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
)

// replaySavedTestServer serves just enough of the LLM API to compose an
// agent's conversation with a tool object, as LLM.withTools binds one, and to
// replay it from its recipe, counting the calls that run.
func replaySavedTestServer(t *testing.T, session string, cache *dagql.Cache) (context.Context, *dagql.Server, *int) {
	t.Helper()
	query := &Query{Server: &mockServer{}}
	srv := newCoreDagqlServerForTest(t, query)
	srv.InstallObject(dagql.NewClass[*LLM](srv))
	ran := new(int)
	dagql.Fields[*Query]{
		dagql.Func("llm", func(ctx context.Context, q *Query, args struct{ Model string }) (*LLM, error) {
			*ran++
			return q.NewLLM(ctx, args.Model, "test-provider")
		}),
	}.Install(srv)
	dagql.Fields[*LLM]{
		dagql.Func("withPrompt", func(_ context.Context, llm *LLM, args struct{ Prompt string }) (*LLM, error) {
			*ran++
			return llm.WithPrompt(args.Prompt), nil
		}),
		// joined names other beside its receiver: called with its receiver,
		// it doubles the paths to every call before it, as the recipe of a
		// workspace built by many edits shares its earlier states.
		dagql.Func("joined", func(_ context.Context, llm *LLM, _ struct{ Other dagql.ID[*LLM] }) (*LLM, error) {
			*ran++
			return llm.WithPrompt("joined"), nil
		}),
		// As LLM.withTools: an object given as a recipe is bound without
		// being loaded, one given as a handle is loaded.
		dagql.Func("withTools", func(ctx context.Context, llm *LLM, args struct{ Object dagql.AnyID }) (*LLM, error) {
			*ran++
			id, err := args.Object.ID()
			if err != nil {
				return nil, err
			}
			if !id.IsHandle() {
				objType, defining, ok, err := srv.ObjectTypeAndServerForID(ctx, id)
				if err != nil || !ok {
					return nil, err
				}
				return llm.WithLazyToolsOwner(id, objType, defining.Schema(), nil, "", 0), nil
			}
			obj, err := srv.Load(ctx, id)
			if err != nil {
				return nil, err
			}
			return llm.WithToolsOwner(obj, srv.Schema(), nil, "", 0), nil
		}).Args(dagql.Arg("object").LazyRef()),
		// As a tool that returns its object's own type leaves the binding:
		// the object loaded, by its recipe when the binding was lazy.
		dagql.Func("withToolsLoaded", func(ctx context.Context, llm *LLM, _ struct{}) (*LLM, error) {
			*ran++
			for _, bound := range llm.mcp.boundTools {
				if bound.object != nil {
					continue
				}
				obj, err := LoadBoundObject(ctx, srv, bound.id)
				if err != nil {
					return nil, err
				}
				llm = llm.WithToolsOwner(obj, bound.definingSchema, bound.Except, bound.Owner, bound.Version)
			}
			return llm, nil
		}),
	}.Install(srv)
	ctx := engine.ContextWithClientMetadata(t.Context(), &engine.ClientMetadata{SessionID: session, ClientID: session})
	return ContextWithQuery(dagql.ContextWithCache(ctx, cache), query), srv, ran
}

// A conversation composed in a live session binds its tool objects by handle,
// and its recipe, which is what a trace records of it, names each by the
// object's whole recipe. Resuming it on an engine that does not hold it
// replays that recipe: withTools is then given a recipe, binds it without
// loading it, and its frame names the object's calls inline, however the
// trace was recorded. The engine's save writes those calls as the object's
// recipe ID, each call once, however many times the recipe shares them: the
// replayed conversation is saved, and is a hit after a restart, with its
// tool object still bound by its recipe.
//
// The agent's next commit is detached from the conversation it came from and
// retained on its own: it is saved and found after a restart too, and so is
// one that holds a tool object loaded, whose own recipe binds tools that
// way, as an agent kept in a tool object's state does: the binding was
// loaded by replaying that recipe.
//
// Only a recipe larger than a save writes as an ID (dagql's
// maxSavedCallIDBytes) is still left out: that conversation replays again
// after a restart.
func TestReplayedConversationIsSavedOnceItCommitsAStep(t *testing.T) {
	prompt := func(text string) dagql.Selector {
		return dagql.Selector{Field: "withPrompt", Args: []dagql.NamedInput{{Name: "prompt", Value: dagql.NewString(text)}}}
	}
	llm := func(model string) dagql.Selector {
		return dagql.Selector{Field: "llm", Args: []dagql.NamedInput{{Name: "model", Value: dagql.NewString(model)}}}
	}
	withTools := func(t *testing.T, object dagql.AnyResult) dagql.Selector {
		t.Helper()
		id, err := object.ID()
		require.NoError(t, err)
		require.True(t, id.IsHandle(), "a live session names the object by handle")
		return dagql.Selector{Field: "withTools", Args: []dagql.NamedInput{{Name: "object", Value: dagql.NewAnyID(id)}}}
	}

	// record is the session that is recorded: a chief whose tool object is
	// a member agent, itself composed with a tool object whose recipe has
	// 2^joins paths to its first call, whose model is model. It returns the
	// recipes of the chief and of the member.
	record := func(t *testing.T, joins int, model string) (chiefRecipe, memberRecipe *call.ID) {
		t.Helper()
		recording, err := dagql.NewCache(t.Context(), "", nil, nil)
		require.NoError(t, err)
		ctx, srv, _ := replaySavedTestServer(t, "recorded", recording)
		var shared dagql.ObjectResult[*LLM]
		require.NoError(t, srv.Select(ctx, srv.Root(), &shared, llm(model)))
		for range joins {
			id, err := shared.ID()
			require.NoError(t, err)
			require.NoError(t, srv.Select(ctx, shared, &shared,
				dagql.Selector{Field: "joined", Args: []dagql.NamedInput{{Name: "other", Value: dagql.NewID[*LLM](id)}}}))
		}
		var member, chief dagql.ObjectResult[*LLM]
		require.NoError(t, srv.Select(ctx, srv.Root(), &member, llm("member"), withTools(t, shared), prompt("member composed")))
		require.NoError(t, srv.Select(ctx, srv.Root(), &chief, llm("chief"), withTools(t, member), prompt("chief composed")))
		memberRecipe, err = member.RecipeID(ctx)
		require.NoError(t, err)
		chiefRecipe, err = chief.RecipeID(ctx)
		require.NoError(t, err)
		bound, ok := chiefRecipe.Receiver().Args()[0].Value().(*call.LiteralID)
		require.True(t, ok)
		require.Equal(t, "withTools", chiefRecipe.Receiver().Field())
		require.False(t, bound.Value().IsHandle(), "the recipe of a binding made by handle names the object's recipe")
		require.Equal(t, memberRecipe.Digest(), bound.Value().Digest())
		require.NoError(t, recording.ReleaseSession(ctx, "recorded"))
		require.NoError(t, recording.Close(ctx))
		return chiefRecipe, memberRecipe
	}
	const (
		// Few enough paths to write as a tree, and far too many: 2^200.
		fewJoins  = 3
		manyJoins = 200
	)
	// A recipe with a literal value larger than a save writes in an ID.
	tooLarge := strings.Repeat("m", 9<<20)
	newStep := &dagql.Selector{Field: "withPrompt", Args: prompt("a new step").Args}
	loadTools := &dagql.Selector{Field: "withToolsLoaded"}
	for _, tc := range []struct {
		name  string
		joins int
		// model is the model of the tool object's first call, "shared"
		// when unset.
		model string
		// step is the call the agent commits after the replay, if any.
		step     *dagql.Selector
		saved    bool
		messages []string
	}{
		{name: "replayed alone", joins: manyJoins, saved: true, messages: []string{"chief composed"}},
		{name: "one more step", joins: manyJoins, step: newStep, saved: true, messages: []string{"chief composed", "a new step"}},
		{name: "a step that leaves the tool object loaded", joins: manyJoins, step: loadTools, saved: true, messages: []string{"chief composed"}},
		// The same with a recipe that is few to write as a tree.
		{name: "few paths, replayed alone", joins: fewJoins, saved: true, messages: []string{"chief composed"}},
		{name: "few paths, one more step", joins: fewJoins, step: newStep, saved: true, messages: []string{"chief composed", "a new step"}},
		{name: "few paths, tool object loaded", joins: fewJoins, step: loadTools, saved: true, messages: []string{"chief composed"}},
		// The bound on what a save writes as an ID still leaves a
		// conversation out.
		{name: "a recipe too large to write, replayed alone", joins: fewJoins, model: tooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := tc.model
			if model == "" {
				model = "shared"
			}
			chiefRecipe, memberRecipe := record(t, tc.joins, model)
			path := filepath.Join(t.TempDir(), "cache.db")
			cache, err := dagql.NewCache(t.Context(), path, nil, nil)
			require.NoError(t, err)
			ctx, srv, ran := replaySavedTestServer(t, "resumed", cache)

			// The resume: nothing is held, so the recipe is replayed, and
			// the tool object is bound by its recipe, not loaded.
			loaded, err := srv.Load(ctx, chiefRecipe)
			require.NoError(t, err)
			require.Equal(t, 3, *ran, "the chief's three calls ran, and none of its tool object's")
			seed, ok := loaded.(dagql.ObjectResult[*LLM])
			require.True(t, ok, "got %T", loaded)
			require.Nil(t, seed.Self().mcp.boundTools[0].object)

			rt := &AgentRuntime{name: "agent", key: "agent-key", retainer: newAgentLeafRetainer(ctx)}
			rt.seed, rt.last = seed, seed
			rt.retain(ctx, seed)
			rt.holdCommitted(ctx, seed)
			rt.lastRevision++
			recipe := chiefRecipe
			if tc.step != nil {
				const scope = "step-1"
				var next dagql.ObjectResult[*LLM]
				require.NoError(t, srv.Select(dagql.WithOwnerScope(ctx, scope), seed, &next, *tc.step))
				// The recipe a client has of it, from the calls as they
				// were made.
				recipe, err = next.RecipeID(ctx)
				require.NoError(t, err)
				rt.last = next
				rt.holdCommitted(ctx, next)
				rt.lastRevision++
				require.NoError(t, cache.ReleaseOwnerScope(ctx, "resumed", scope))
				frame, err := next.ResultCall()
				require.NoError(t, err)
				require.Equal(t, dagql.ResultCallKindRecipe, frame.Receiver.Call.Kind, "the commit is detached from the replayed conversation")
			}
			require.NoError(t, rt.retainer.close(context.WithoutCancel(ctx)))
			require.NoError(t, cache.ReleaseSession(ctx, "resumed"))
			require.NoError(t, cache.WaitSessionRelease(ctx, "resumed"))
			require.NoError(t, cache.Close(ctx))

			cache, err = dagql.NewCache(t.Context(), path, nil, nil)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, cache.Close(context.Background())) })
			require.Equal(t, dagql.CachePersistenceResetNone, cache.PersistenceResetReason())
			ctx, srv, ran = replaySavedTestServer(t, "restarted", cache)
			loaded, err = srv.Load(ctx, recipe)
			require.NoError(t, err)
			if !tc.saved {
				require.Positive(t, *ran, "the save left the conversation out: it replays")
				return
			}
			require.Zero(t, *ran, "the committed conversation is a hit after the restart")
			restored, ok := dagql.UnwrapAs[*LLM](loaded)
			require.True(t, ok)
			var got []string
			for _, message := range restored.Messages {
				got = append(got, message.TextContent())
			}
			require.Equal(t, tc.messages, got)
			require.Len(t, restored.mcp.boundTools, 1)
			require.Nil(t, restored.mcp.boundTools[0].object, "its tool object is bound by its recipe, to be loaded where it is used")
			require.Equal(t, memberRecipe.Digest(), restored.mcp.boundTools[0].id.Digest())
		})
	}
}
