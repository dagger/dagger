package core

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/stretchr/testify/require"
)

// llmPersistTestServer serves just enough of the LLM API to grow a
// conversation call by call, counting the calls that run.
func llmPersistTestServer(t *testing.T, session string, cache *dagql.Cache) (context.Context, *dagql.Server, *int) {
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
		dagql.Func("withoutHistory", func(_ context.Context, llm *LLM, _ struct{}) (*LLM, error) {
			*ran++
			llm = llm.Clone()
			llm.Messages = nil
			return llm, nil
		}),
	}.Install(srv)
	ctx := engine.ContextWithClientMetadata(t.Context(), &engine.ClientMetadata{SessionID: session, ClientID: session})
	ctx = ContextWithQuery(dagql.ContextWithCache(ctx, cache), query)
	return ctx, srv, ran
}

// A conversation is saved with the store and is a hit after a restart: no
// call of its recipe runs again. Each step is saved as what it adds to the
// step before, so a long conversation's rows do not each repeat its history.
func TestLLMPersistsAcrossRestartAsDifferences(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache.db")
	cache, err := dagql.NewCache(t.Context(), path, nil, nil)
	require.NoError(t, err)
	ctx, srv, ran := llmPersistTestServer(t, "source", cache)

	prompts := []string{"first prompt", "second prompt", "third prompt"}
	sels := []dagql.Selector{{Field: "llm", Args: []dagql.NamedInput{{Name: "model", Value: dagql.NewString("test-model")}}}}
	for _, prompt := range prompts {
		sels = append(sels, dagql.Selector{Field: "withPrompt", Args: []dagql.NamedInput{{Name: "prompt", Value: dagql.NewString(prompt)}}})
	}
	var leaf dagql.ObjectResult[*LLM]
	require.NoError(t, srv.Select(ctx, srv.Root(), &leaf, sels...))
	require.Equal(t, 4, *ran)
	recipe, err := leaf.RecipeID(ctx)
	require.NoError(t, err)

	// The leaf's record names its receiver's row for the history they share.
	encoding, err := dagql.DefaultPersistedSelfCodec.EncodeResult(ctx, cache, leaf)
	require.NoError(t, err)
	saved := string(encoding.Envelope.ObjectJSON)
	require.Contains(t, saved, `"baseResultID"`)
	require.Contains(t, saved, "third prompt")
	require.NotContains(t, saved, "first prompt", "a step's record does not repeat the history before it")
	require.NotContains(t, saved, "second prompt")

	// A step that shares no history with its receiver is saved whole.
	var cleared dagql.ObjectResult[*LLM]
	require.NoError(t, srv.Select(ctx, leaf, &cleared,
		dagql.Selector{Field: "withoutHistory"},
		dagql.Selector{Field: "withPrompt", Args: []dagql.NamedInput{{Name: "prompt", Value: dagql.NewString("after clearing")}}},
	))
	clearedRecipe, err := cleared.RecipeID(ctx)
	require.NoError(t, err)

	for _, res := range []dagql.AnyResult{leaf, cleared} {
		created, err := cache.RetainResult(ctx, res)
		require.NoError(t, err)
		require.True(t, created)
	}
	require.NoError(t, cache.ReleaseSession(ctx, "source"))
	require.NoError(t, cache.WaitSessionRelease(ctx, "source"))
	require.NoError(t, cache.Close(ctx))

	cache, err = dagql.NewCache(t.Context(), path, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.Close(context.Background())) })
	require.Equal(t, dagql.CachePersistenceResetNone, cache.PersistenceResetReason(), "the save with conversation rows left the store clean")
	ctx, srv, ran = llmPersistTestServer(t, "resumed", cache)

	loaded, err := srv.Load(ctx, recipe)
	require.NoError(t, err)
	require.Zero(t, *ran, "the conversation is a hit after the restart: nothing of its recipe runs")
	restored, ok := dagql.UnwrapAs[*LLM](loaded)
	require.True(t, ok)
	require.Equal(t, "test-model", restored.model)
	require.Equal(t, "test-provider", restored.provider)
	var got []string
	for _, message := range restored.Messages {
		got = append(got, message.TextContent())
	}
	require.Equal(t, prompts, got, "the history is rebuilt from the rows it was spread over")
	require.NotNil(t, restored.mcp)
	require.NotNil(t, restored.endpointMtx)

	loaded, err = srv.Load(ctx, clearedRecipe)
	require.NoError(t, err)
	require.Zero(t, *ran)
	restored, ok = dagql.UnwrapAs[*LLM](loaded)
	require.True(t, ok)
	require.Len(t, restored.Messages, 1)
	require.True(t, strings.HasPrefix(restored.Messages[0].TextContent(), "after clearing"))

	// The restored conversation goes on as one made here does.
	var next dagql.ObjectResult[*LLM]
	require.NoError(t, srv.Select(ctx, loaded, &next,
		dagql.Selector{Field: "withPrompt", Args: []dagql.NamedInput{{Name: "prompt", Value: dagql.NewString("and on")}}}))
	require.Equal(t, 1, *ran)
	require.Len(t, next.Self().Messages, 2)
}
