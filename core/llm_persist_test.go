package core

import (
	"context"
	"fmt"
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
	srv.InstallObject(dagql.NewClass[*Service](srv))
	ran := new(int)
	dagql.Fields[*Query]{
		dagql.Func("llm", func(ctx context.Context, q *Query, args struct{ Model string }) (*LLM, error) {
			*ran++
			return q.NewLLM(ctx, args.Model, "test-provider")
		}),
		dagql.Func("mcpService", func(_ context.Context, _ *Query, args struct{ Command string }) (*Service, error) {
			*ran++
			return &Service{Args: []string{args.Command}}, nil
		}),
	}.Install(srv)
	dagql.Fields[*LLM]{
		dagql.Func("withPrompt", func(_ context.Context, llm *LLM, args struct{ Prompt string }) (*LLM, error) {
			*ran++
			return llm.WithPrompt(args.Prompt), nil
		}),
		dagql.Func("withTool", func(ctx context.Context, llm *LLM, args struct{ Object dagql.ID[*LLM] }) (*LLM, error) {
			*ran++
			obj, err := args.Object.Load(ctx, srv)
			if err != nil {
				return nil, err
			}
			return llm.WithToolsOwner(obj, srv.Schema(), []string{"hidden"}, "owner", 3), nil
		}),
		dagql.Func("withMcpServer", func(ctx context.Context, llm *LLM, args struct {
			Name    string
			Service dagql.ID[*Service]
		}) (*LLM, error) {
			*ran++
			svc, err := args.Service.Load(ctx, srv)
			if err != nil {
				return nil, err
			}
			return llm.WithMCPServer(args.Name, svc), nil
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

	// A conversation with a tool bound, and steps after it that leave the
	// binding as it is: those name the receiver's bindings.
	var toolObject dagql.ObjectResult[*LLM]
	require.NoError(t, srv.Select(ctx, srv.Root(), &toolObject,
		dagql.Selector{Field: "llm", Args: []dagql.NamedInput{{Name: "model", Value: dagql.NewString("tool-model")}}}))
	toolObjectID, err := toolObject.ID()
	require.NoError(t, err)
	toolObjectDigest, err := toolObject.RecipeDigest(ctx)
	require.NoError(t, err)
	var withTool dagql.ObjectResult[*LLM]
	require.NoError(t, srv.Select(ctx, leaf, &withTool,
		dagql.Selector{Field: "withTool", Args: []dagql.NamedInput{{Name: "object", Value: dagql.NewID[*LLM](toolObjectID)}}},
		dagql.Selector{Field: "withPrompt", Args: []dagql.NamedInput{{Name: "prompt", Value: dagql.NewString("fourth prompt")}}},
		dagql.Selector{Field: "withPrompt", Args: []dagql.NamedInput{{Name: "prompt", Value: dagql.NewString("fifth prompt")}}},
	))
	toolRecipe, err := withTool.RecipeID(ctx)
	require.NoError(t, err)
	encoding, err = dagql.DefaultPersistedSelfCodec.EncodeResult(ctx, cache, withTool)
	require.NoError(t, err)
	require.Contains(t, string(encoding.Envelope.ObjectJSON), `"baseTools":true`)
	require.NotContains(t, string(encoding.Envelope.ObjectJSON), `"tools"`)

	for _, res := range []dagql.AnyResult{leaf, cleared, withTool} {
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

	// A bound tool object comes back by reference: its recipe and type, to
	// be loaded by whoever first calls a tool on it.
	loaded, err = srv.Load(ctx, toolRecipe)
	require.NoError(t, err)
	require.Zero(t, *ran)
	restored, ok = dagql.UnwrapAs[*LLM](loaded)
	require.True(t, ok)
	require.Len(t, restored.Messages, 5)
	require.Len(t, restored.mcp.boundTools, 1)
	bound := restored.mcp.boundTools[0]
	require.Nil(t, bound.object, "the bound object is not loaded to load the conversation")
	require.NotNil(t, bound.id)
	require.False(t, bound.id.IsHandle())
	require.Equal(t, toolObjectDigest, bound.id.Digest(), "the binding names the object it was made with")
	require.Equal(t, "LLM", bound.typeName())
	require.NotNil(t, bound.definingSchema)
	require.Equal(t, []string{"hidden"}, bound.Except)
	require.Equal(t, "owner", bound.Owner)
	require.Equal(t, 3, bound.Version)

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

// A conversation detached from the one it was made from, as an agent's
// committed conversation is (dagql.Cache.DetachReceiver), has no receiver's
// row to be a difference from: it is saved whole, every message and every
// tool binding in its own row, and that row with what the value refers to is
// all the store keeps for it, however long the conversation. Without the
// detach the store keeps a row for every step. Either way it is a hit after a
// restart, from its own recipe, and nothing of the recipe runs.
func TestLLMDetachedConversationPersistsOnItsOwn(t *testing.T) {
	const steps = 200
	for _, detach := range []bool{false, true} {
		name := "attached"
		if detach {
			name = "detached"
		}
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "cache.db")
			cache, err := dagql.NewCache(t.Context(), path, nil, nil)
			require.NoError(t, err)
			ctx, srv, ran := llmPersistTestServer(t, "source", cache)

			var toolObject dagql.ObjectResult[*LLM]
			require.NoError(t, srv.Select(ctx, srv.Root(), &toolObject,
				dagql.Selector{Field: "llm", Args: []dagql.NamedInput{{Name: "model", Value: dagql.NewString("tool-model")}}}))
			toolObjectID, err := toolObject.ID()
			require.NoError(t, err)
			var service dagql.ObjectResult[*Service]
			require.NoError(t, srv.Select(ctx, srv.Root(), &service,
				dagql.Selector{Field: "mcpService", Args: []dagql.NamedInput{{Name: "command", Value: dagql.NewString("notes-server")}}}))
			serviceID, err := service.ID()
			require.NoError(t, err)
			sels := []dagql.Selector{
				{Field: "llm", Args: []dagql.NamedInput{{Name: "model", Value: dagql.NewString("test-model")}}},
				{Field: "withTool", Args: []dagql.NamedInput{{Name: "object", Value: dagql.NewID[*LLM](toolObjectID)}}},
				{Field: "withMcpServer", Args: []dagql.NamedInput{
					{Name: "name", Value: dagql.NewString("notes")},
					{Name: "service", Value: dagql.NewID[*Service](serviceID)},
				}},
			}
			for i := range steps {
				sels = append(sels, dagql.Selector{Field: "withPrompt", Args: []dagql.NamedInput{{Name: "prompt", Value: dagql.NewString(fmt.Sprintf("prompt %d", i))}}})
			}
			var leaf dagql.ObjectResult[*LLM]
			require.NoError(t, srv.Select(ctx, srv.Root(), &leaf, sels...))
			recipe, err := leaf.RecipeID(ctx)
			require.NoError(t, err)

			if detach {
				detached, err := cache.DetachReceiver(ctx, leaf)
				require.NoError(t, err)
				require.True(t, detached)
			}
			encoding, err := dagql.DefaultPersistedSelfCodec.EncodeResult(ctx, cache, leaf)
			require.NoError(t, err)
			saved := string(encoding.Envelope.ObjectJSON)
			if detach {
				require.NotContains(t, saved, `"baseResultID"`, "there is no receiver's row to name")
				require.NotContains(t, saved, `"baseTools"`)
				require.Contains(t, saved, `"tools"`)
				require.Contains(t, saved, `"prompt 0"`)
			} else {
				require.Contains(t, saved, `"baseResultID"`)
				require.NotContains(t, saved, `"prompt 0"`)
			}
			require.Contains(t, saved, fmt.Sprintf(`"prompt %d"`, steps-1))

			_, err = cache.RetainResult(ctx, leaf)
			require.NoError(t, err)
			require.NoError(t, cache.ReleaseSession(ctx, "source"))
			require.NoError(t, cache.WaitSessionRelease(ctx, "source"))
			kept := cache.Size()
			t.Logf("%s: the cache keeps %d results for a conversation of %d steps", name, kept, steps)
			if detach {
				require.Equal(t, 3, kept, "the conversation, the tool object it holds and its MCP server's service")
			} else {
				require.GreaterOrEqual(t, kept, steps, "every step it was made from")
			}
			require.NoError(t, cache.Close(ctx))

			cache, err = dagql.NewCache(t.Context(), path, nil, nil)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, cache.Close(context.Background())) })
			require.Equal(t, dagql.CachePersistenceResetNone, cache.PersistenceResetReason())
			require.Equal(t, kept, cache.Size(), "what the store restores is what was kept")
			ctx, srv, ran = llmPersistTestServer(t, "resumed", cache)

			loaded, err := srv.Load(ctx, recipe)
			require.NoError(t, err)
			require.Zero(t, *ran, "the conversation is a hit after the restart: nothing of its recipe runs")
			restored, ok := dagql.UnwrapAs[*LLM](loaded)
			require.True(t, ok)
			require.Len(t, restored.Messages, steps)
			require.Equal(t, "prompt 0", restored.Messages[0].TextContent())
			require.Equal(t, fmt.Sprintf("prompt %d", steps-1), restored.Messages[steps-1].TextContent())
			require.Len(t, restored.mcp.boundTools, 1)
			require.Nil(t, restored.mcp.boundTools[0].object, "the bound object is not loaded to load the conversation")
			// An MCP server's service is a dependency of the conversation
			// like its workspace: it neither keeps the conversation from
			// the store nor from the session that resumes it.
			require.Contains(t, restored.mcp.mcpServers, "notes")
			require.Equal(t, []string{"notes-server"}, restored.mcp.mcpServers["notes"].Service.Self().Args)
			require.Equal(t, kept, cache.Size(), "nothing of the recipe is loaded either")

			// It goes on as one made here does.
			var next dagql.ObjectResult[*LLM]
			require.NoError(t, srv.Select(ctx, loaded, &next,
				dagql.Selector{Field: "withPrompt", Args: []dagql.NamedInput{{Name: "prompt", Value: dagql.NewString("and on")}}}))
			require.Equal(t, 1, *ran)
			require.Len(t, next.Self().Messages, steps+1)
		})
	}
}
