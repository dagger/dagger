package core

import (
	"context"
	"testing"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/stretchr/testify/require"
)

// heldToolFixture serves a conversation API whose tools can be bound loaded,
// and a tool object made from a token: a session resource.
type heldToolFixture struct {
	cache *dagql.Cache
	query *mockServer

	ran, tokenCalls int
}

func (f *heldToolFixture) session(t *testing.T, session string) (context.Context, *dagql.Server) {
	t.Helper()
	query := &Query{Server: f.query}
	srv := newCoreDagqlServerForTest(t, query)
	srv.InstallObject(dagql.NewClass[*LLM](srv))
	dagql.Fields[*Query]{
		dagql.Func("llm", func(ctx context.Context, q *Query, args struct{ Model string }) (*LLM, error) {
			f.ran++
			return q.NewLLM(ctx, args.Model, "test-provider")
		}),
		dagql.NodeFunc("token", func(ctx context.Context, self dagql.ObjectResult[*Query], _ struct{}) (dagql.ObjectResult[*LLM], error) {
			var zero dagql.ObjectResult[*LLM]
			f.tokenCalls++
			md, err := engine.ClientMetadataFromContext(ctx)
			if err != nil {
				return zero, err
			}
			const handle = dagql.SessionResourceHandle("held-tool-test-token")
			if err := f.cache.BindSessionResource(ctx, md.SessionID, md.ClientID, handle, "bound"); err != nil {
				return zero, err
			}
			llm, err := self.Self().NewLLM(ctx, "token", "test-provider")
			if err != nil {
				return zero, err
			}
			obj, err := dagql.NewObjectResultForCurrentCall(ctx, srv, llm)
			if err != nil {
				return zero, err
			}
			return obj.WithSessionResourceHandle(ctx, handle)
		}),
	}.Install(srv)
	dagql.Fields[*LLM]{
		dagql.Func("withPrompt", func(_ context.Context, llm *LLM, args struct{ Prompt string }) (*LLM, error) {
			f.ran++
			return llm.WithPrompt(args.Prompt), nil
		}),
		// As LLM.withTools binds an object named by a handle: loaded.
		dagql.Func("bindLoaded", func(ctx context.Context, llm *LLM, args struct{ Object dagql.AnyID }) (*LLM, error) {
			f.ran++
			id, err := args.Object.ID()
			if err != nil {
				return nil, err
			}
			obj, err := srv.Load(ctx, id)
			if err != nil {
				return nil, err
			}
			return llm.WithToolsOwner(obj, srv.Schema(), nil, "", 0), nil
		}).Args(dagql.Arg("object").LazyRef()),
	}.Install(srv)
	ctx := engine.ContextWithClientMetadata(t.Context(), &engine.ClientMetadata{SessionID: session, ClientID: session})
	return ContextWithQuery(dagql.ContextWithCache(ctx, f.cache), query), srv
}

// A conversation only holds the objects bound to it as tools. A session that
// has not bound what a tool object was built with is still served the
// conversation, without being asked for anything; the object is asked for
// where a tool is called on it. Only that call fails, until the session
// binds the token itself.
func TestConversationIsServedWithoutWhatItsToolObjectsRequire(t *testing.T) {
	t.Run("in memory", func(t *testing.T) { testHeldTool(t, "") })
	t.Run("after restart", func(t *testing.T) { testHeldTool(t, t.TempDir()+"/cache.db") })
}

func testHeldTool(t *testing.T, path string) {
	cache, err := dagql.NewCache(t.Context(), path, nil, nil)
	require.NoError(t, err)
	f := &heldToolFixture{cache: cache, query: &mockServer{}}
	ctx, srv := f.session(t, "source")

	prompt := func(text string) dagql.Selector {
		return dagql.Selector{Field: "withPrompt", Args: []dagql.NamedInput{{Name: "prompt", Value: dagql.NewString(text)}}}
	}
	var tool dagql.ObjectResult[*LLM]
	require.NoError(t, srv.Select(ctx, srv.Root(), &tool, dagql.Selector{Field: "token"}, prompt("built with the token")))
	toolID, err := tool.ID()
	require.NoError(t, err)
	require.True(t, toolID.IsHandle())
	var conversation dagql.ObjectResult[*LLM]
	require.NoError(t, srv.Select(ctx, srv.Root(), &conversation,
		dagql.Selector{Field: "llm", Args: []dagql.NamedInput{{Name: "model", Value: dagql.NewString("test-model")}}},
		dagql.Selector{Field: "bindLoaded", Args: []dagql.NamedInput{{Name: "object", Value: dagql.NewAnyID(toolID)}}},
		prompt("a step after the binding"),
	))
	require.NotNil(t, conversation.Self().mcp.boundTools[0].object, "the conversation carries its tool object loaded")
	recipe, err := conversation.RecipeID(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, f.tokenCalls)

	// In the session that made it, the object is used as it is.
	got, ok, err := conversation.Self().mcp.Clone().boundToolObject(ctx, srv, "LLM")
	require.NoError(t, err)
	require.True(t, ok)
	heldID, _ := engineResultID(tool)
	gotID, _ := engineResultID(got)
	require.Equal(t, heldID, gotID)

	_, err = cache.RetainResult(ctx, conversation)
	require.NoError(t, err)
	require.NoError(t, cache.ReleaseSession(ctx, "source"))
	require.NoError(t, cache.WaitSessionRelease(ctx, "source"))

	if path != "" {
		require.NoError(t, cache.Close(t.Context()))
		cache, err = dagql.NewCache(t.Context(), path, nil, nil)
		require.NoError(t, err)
		f.cache = cache
	}
	t.Cleanup(func() { require.NoError(t, cache.Close(context.Background())) })
	ctx, srv = f.session(t, "resumed")
	ran := f.ran
	loaded, err := srv.Load(ctx, recipe)
	require.NoError(t, err)
	require.Equal(t, ran, f.ran, "the conversation is a hit for a session without its tool's token")
	require.Equal(t, 1, f.tokenCalls, "and being served it asks for nothing")
	resumed, ok := dagql.UnwrapAs[*LLM](loaded)
	require.True(t, ok)
	require.Len(t, resumed.mcp.boundTools, 1)

	step := resumed.mcp.Clone()
	_, ok, err = step.boundToolObject(ctx, srv, "LLM")
	require.ErrorContains(t, err, "resources not bound in this session")
	require.True(t, ok, "the binding is there, its object is not to be had")
	_, err = loadRecomposeBinding(ctx, srv, resumed.mcp.boundTools[0])
	require.ErrorContains(t, err, "resources not bound in this session")
	require.Equal(t, 1, f.tokenCalls, "no implicit replay to acquire the token")

	// Once the session has bound the token the held object can be used.
	var token dagql.ObjectResult[*LLM]
	require.NoError(t, srv.Select(ctx, srv.Root(), &token, dagql.Selector{Field: "token"}))
	got, ok, err = step.boundToolObject(ctx, srv, "LLM")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, 2, f.tokenCalls)
	require.Equal(t, ran, f.ran, "nothing of the object's recipe ran again")
	gotID, _ = engineResultID(got)
	require.Equal(t, heldID, gotID)
}
