package core

import (
	"context"
	"testing"

	"github.com/dagger/dagger/dagql"
	"github.com/stretchr/testify/require"
)

// The latest committed conversation outlives the session that committed it:
// a later session's load of the same call is a hit. Only the latest does; a
// conversation the agent moved on from goes with the session, unless the
// latest descends from it.
func TestAgentRetainsLatestCommittedConversation(t *testing.T) {
	_, ctx := stateRecorderCtx(t)
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = dagql.ContextWithCache(ctx, cache)
	srv := newCoreDagqlServerForTest(t, &Query{})
	srv.InstallObject(dagql.NewClass[*LLM](srv))

	var ran int
	commit := func(ctx context.Context, session string, frame *dagql.ResultCall) dagql.ObjectResult[*LLM] {
		t.Helper()
		res, err := cache.GetOrInitCall(ctx, session, srv, &dagql.CallRequest{ResultCall: frame},
			func(context.Context) (dagql.AnyResult, error) {
				ran++
				return dagql.NewObjectResultForCall(&LLM{}, srv, frame)
			})
		require.NoError(t, err)
		return res.(dagql.ObjectResult[*LLM])
	}
	root := testResultCall("llm", &LLM{}, nil)
	abandonedFrame := testResultCall("withPrompt", &LLM{}, root)
	firstFrame := testResultCall("withResponse", &LLM{}, root)
	latestFrame := testResultCall("withToolResult", &LLM{}, firstFrame)

	registry := NewAgentRuntimes()
	agentCtx := testAgentContext(t, ctx, "worker", "worker")
	agent, ok := AgentFromContext(agentCtx)
	require.True(t, ok)
	rt, err := registry.Create(agentCtx, agent, AgentStateIdle, "", false, "")
	require.NoError(t, err)
	require.NotNil(t, rt.retainer)

	abandoned := commit(ctx, "source", abandonedFrame)
	first := commit(ctx, "source", firstFrame)
	latest := commit(ctx, "source", latestFrame)
	// These frames name their receivers by call, not by result, so say what
	// a real chain's receiver reference says: the latest keeps the first.
	require.NoError(t, cache.AddExplicitDependency(ctx, latest, first, "receiver"))
	for _, leaf := range []dagql.ObjectResult[*LLM]{abandoned, first, latest} {
		rt.testTransition(func() { rt.commitLast(ctx, leaf) })
	}

	// Teardown puts the edge in place before the session lets go.
	_, err = registry.CloseControl(t.Context())
	require.NoError(t, err)
	require.NoError(t, cache.ReleaseSession(ctx, "source"))
	require.NoError(t, cache.WaitSessionRelease(ctx, "source"))

	ran = 0
	hit := commit(ctx, "resumed", latestFrame)
	require.Zero(t, ran, "the latest committed conversation is still in the cache")
	require.True(t, hit.HitCache())
	commit(ctx, "resumed", firstFrame)
	require.Zero(t, ran, "what the latest descends from stays with it")
	commit(ctx, "resumed", abandonedFrame)
	require.Equal(t, 1, ran, "a conversation the agent moved on from is not kept on its own")
}

// A conversation bound to a workspace that reads the host of the client that
// loaded it is of no use to a later session, whose replay of the recipe would
// resolve its own workspace instead: it is not kept, and what the agent had
// kept before it is let go.
func TestAgentDoesNotRetainConversationBoundToItsClientsHost(t *testing.T) {
	_, ctx := stateRecorderCtx(t)
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = dagql.ContextWithCache(ctx, cache)
	srv := newCoreDagqlServerForTest(t, &Query{})
	srv.InstallObject(dagql.NewClass[*LLM](srv))
	srv.InstallObject(dagql.NewClass[*Workspace](srv))

	// A fresh value each time: the session that made one lets go of it.
	hostBound := func() *LLM {
		t.Helper()
		ws, err := dagql.NewObjectResultForCall(
			&Workspace{ClientID: "source-client", hostPath: "/src"}, srv, testResultCall("currentWorkspace", &Workspace{}, nil))
		require.NoError(t, err)
		llm := &LLM{mcp: newMCP()}
		llm.mcp.workspace = ws
		return llm
	}
	var ran int
	commit := func(session string, frame *dagql.ResultCall, llm *LLM) dagql.ObjectResult[*LLM] {
		t.Helper()
		res, err := cache.GetOrInitCall(ctx, session, srv, &dagql.CallRequest{ResultCall: frame},
			func(context.Context) (dagql.AnyResult, error) {
				ran++
				return dagql.NewObjectResultForCall(llm, srv, frame)
			})
		require.NoError(t, err)
		return res.(dagql.ObjectResult[*LLM])
	}
	root := testResultCall("llm", &LLM{}, nil)
	plainFrame := testResultCall("withPrompt", &LLM{}, root)
	boundFrame := testResultCall("withWorkspace", &LLM{}, root)

	registry := NewAgentRuntimes()
	agentCtx := testAgentContext(t, ctx, "worker", "worker")
	agent, ok := AgentFromContext(agentCtx)
	require.True(t, ok)
	rt, err := registry.Create(agentCtx, agent, AgentStateIdle, "", false, "")
	require.NoError(t, err)

	plain := commit("source", plainFrame, &LLM{})
	bound := commit("source", boundFrame, hostBound())
	for _, leaf := range []dagql.ObjectResult[*LLM]{plain, bound} {
		rt.testTransition(func() { rt.commitLast(ctx, leaf) })
	}
	_, err = registry.CloseControl(t.Context())
	require.NoError(t, err)
	require.NoError(t, cache.ReleaseSession(ctx, "source"))
	require.NoError(t, cache.WaitSessionRelease(ctx, "source"))

	ran = 0
	commit("resumed", boundFrame, hostBound())
	require.Equal(t, 1, ran, "a conversation bound to its client's host is not kept")
	commit("resumed", plainFrame, &LLM{})
	require.Equal(t, 2, ran, "nor is what the agent kept before it")
}
