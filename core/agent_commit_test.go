package core

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
)

// An agent's committed conversation lets go of the conversation it replaces:
// once the step that made it releases its work, the cache holds the seed and
// the current conversation, not the calls in between. The committed digest
// is the one the conversation had when it was made.
func TestAgentCommitLetsGoOfTheConversationItReplaces(t *testing.T) {
	env := newOwnerScopeTestEnv(t)
	ctx, cache := env.ctx, env.cache
	env.srv.InstallObject(dagql.NewClass[*LLM](env.srv))

	resultID := func(res dagql.AnyResult) uint64 {
		id, err := res.ID()
		require.NoError(t, err)
		return id.EngineResultID()
	}
	// on calls field on receiver under an owner scope, as a step does.
	on := func(scope string, receiver dagql.AnyResult, field string) dagql.ObjectResult[*LLM] {
		t.Helper()
		frame := testResultCall(field, &LLM{}, nil)
		if receiver != nil {
			frame.Receiver = &dagql.ResultCallRef{ResultID: resultID(receiver)}
		}
		res, err := cache.GetOrInitCall(dagql.WithOwnerScope(ctx, scope), env.session, env.srv, &dagql.CallRequest{ResultCall: frame}, func(context.Context) (dagql.AnyResult, error) {
			return dagql.NewObjectResultForCall(&LLM{}, env.srv, frame)
		})
		require.NoError(t, err)
		llm, ok := res.(dagql.ObjectResult[*LLM])
		require.True(t, ok, "got %T", res)
		return llm
	}
	// step makes a response and a tool result on the committed conversation
	// under a scope of its own, commits, and releases the scope.
	rt := &AgentRuntime{name: "agent", key: "agent-key"}
	step := func(scope string) (response, committed dagql.ObjectResult[*LLM]) {
		t.Helper()
		response = on(scope, rt.last, "withResponse")
		committed = on(scope, response, "withToolResult")
		digest, err := committed.RecipeDigest(ctx)
		require.NoError(t, err)
		rt.last = committed
		rt.holdCommitted(ctx, committed)
		rt.lastRevision++
		require.NoError(t, cache.ReleaseOwnerScope(ctx, env.session, scope))
		after, err := committed.RecipeDigest(ctx)
		require.NoError(t, err)
		require.Equal(t, digest, after, "the committed digest does not change")
		return response, committed
	}

	seed := on("composer", nil, "llm")
	rt.seed, rt.last = seed, seed
	rt.retain(ctx, seed)
	rt.holdCommitted(ctx, seed)
	rt.lastRevision++
	require.NoError(t, cache.ReleaseOwnerScope(ctx, env.session, "composer"))

	response1, first := step("step-1")
	require.False(t, env.inCache(resultID(response1)), "a step's own calls go with the step")
	require.True(t, env.inCache(resultID(first)))
	require.True(t, env.inCache(resultID(seed)), "the session holds the seed")

	// A reader may have a local step running under the same handle as
	// the observed agent. Polling must release only the read's own hold.
	local := &AgentRuntime{key: rt.key}
	localCtx, finish := local.workScope(ctx)
	scratch := on(dagql.CurrentOwnerScope(localCtx), nil, "scratch")
	agents := &AgentRuntimes{entries: map[string]*AgentRuntime{rt.key: rt}}
	observed, err := agents.Conversation(ctx, handleOnly(t, rt.key, rt.name))
	require.NoError(t, err)
	require.Same(t, first.Self(), observed.Self())
	key, err := agents.ConversationDigest(ctx, handleOnly(t, rt.key, rt.name))
	require.NoError(t, err)
	want, err := first.RecipeDigest(ctx)
	require.NoError(t, err)
	require.True(t, env.inCache(resultID(scratch)))
	finish()
	require.False(t, env.inCache(resultID(scratch)))

	response2, second := step("step-2")
	require.False(t, env.inCache(resultID(response2)))
	require.False(t, env.inCache(resultID(first)), "the conversation replaced is gone")
	require.Equal(t, want.String(), key, "the observer has its key even after collection")
	require.True(t, env.inCache(resultID(second)))
	require.True(t, env.inCache(resultID(seed)))

	// A commit of the conversation already committed, as after a step that
	// recorded nothing, keeps it.
	rt.holdCommitted(ctx, second)
	rt.lastRevision++
	require.True(t, env.inCache(resultID(second)))

	// The next step's calls chain from the conversation as they did: the
	// call a step would make on it has the recipe it had before the commit.
	nextFrame := func() *dagql.ResultCall {
		frame := testResultCall("withResponse", &LLM{}, nil)
		frame.Receiver = &dagql.ResultCallRef{ResultID: resultID(rt.last)}
		return frame
	}
	// A frame's digest is derived once, so each derivation takes its own.
	rt.last = on("step-3", rt.last, "withPrompt")
	before, err := cache.RecipeDigestForCall(nextFrame())
	require.NoError(t, err)
	rt.holdCommitted(ctx, rt.last)
	rt.lastRevision++
	require.NoError(t, cache.ReleaseOwnerScope(ctx, env.session, "step-3"))
	require.False(t, env.inCache(resultID(second)))
	third := rt.last
	frame, err := third.ResultCall()
	require.NoError(t, err)
	require.Equal(t, dagql.ResultCallKindRecipe, frame.Receiver.Call.Kind)
	after, err := cache.RecipeDigestForCall(nextFrame())
	require.NoError(t, err)
	require.Equal(t, before, after)

	// A reader's client holds the conversation it is given, whatever is
	// committed next, for as long as it holds anything.
	read, err := rt.ComposedSnapshot(dagql.WithOwnerScope(ctx, "reader"))
	require.NoError(t, err)
	require.Equal(t, resultID(third), resultID(read))
	step("step-read")
	require.True(t, env.inCache(resultID(read)))
	require.NoError(t, cache.ReleaseOwnerScope(ctx, env.session, "reader"))
	require.False(t, env.inCache(resultID(read)))

	// With the detach off, the session holds every conversation committed,
	// and each keeps the calls it came by.
	require.True(t, SetConversationDetach(false))
	t.Cleanup(func() { SetConversationDetach(true) })
	current := rt.last
	response4, fourth := step("step-4")
	require.True(t, env.inCache(resultID(response4)))
	require.True(t, env.inCache(resultID(fourth)))
	require.True(t, env.inCache(resultID(current)))
}

// The engine cache keeps an agent's latest committed conversation past its
// session (agentLeafRetainer), and a committed conversation lets go of the
// ones it came from. A commit does both, in that order: the conversation is
// retained as it stands once detached, by an edge of its own that is there
// before the owner scope of the conversation it replaces is released, so
// what the cache keeps for the agent is that one conversation and nothing of
// its history.
func TestAgentCommitRetainsTheConversationOnItsOwn(t *testing.T) {
	env := newOwnerScopeTestEnv(t)
	ctx, cache := env.ctx, env.cache
	env.srv.InstallObject(dagql.NewClass[*LLM](env.srv))

	resultID := func(res dagql.AnyResult) uint64 {
		id, err := res.ID()
		require.NoError(t, err)
		return id.EngineResultID()
	}
	on := func(scope string, receiver dagql.AnyResult, field string) dagql.ObjectResult[*LLM] {
		t.Helper()
		frame := testResultCall(field, &LLM{}, nil)
		if receiver != nil {
			frame.Receiver = &dagql.ResultCallRef{ResultID: resultID(receiver)}
		}
		res, err := cache.GetOrInitCall(dagql.WithOwnerScope(ctx, scope), env.session, env.srv, &dagql.CallRequest{ResultCall: frame}, func(context.Context) (dagql.AnyResult, error) {
			return dagql.NewObjectResultForCall(&LLM{}, env.srv, frame)
		})
		require.NoError(t, err)
		return res.(dagql.ObjectResult[*LLM])
	}
	retained := func(res dagql.AnyResult) bool {
		t.Helper()
		// A second edge is not a new one.
		created, err := cache.RetainResult(ctx, res)
		require.NoError(t, err)
		return !created
	}

	rt := &AgentRuntime{name: "agent", key: "agent-key", retainer: newAgentLeafRetainer(ctx)}
	t.Cleanup(func() { require.NoError(t, rt.retainer.close(context.WithoutCancel(ctx))) })
	step := func(scope string) (response, committed dagql.ObjectResult[*LLM]) {
		t.Helper()
		response = on(scope, rt.last, "withResponse")
		committed = on(scope, response, "withToolResult")
		rt.last = committed
		rt.holdCommitted(ctx, committed)
		rt.lastRevision++
		require.NoError(t, cache.ReleaseOwnerScope(ctx, env.session, scope))
		return response, committed
	}

	seed := on("composer", nil, "llm")
	rt.seed, rt.last = seed, seed
	rt.retain(ctx, seed)
	rt.holdCommitted(ctx, seed)
	rt.lastRevision++
	require.NoError(t, cache.ReleaseOwnerScope(ctx, env.session, "composer"))

	_, first := step("step-1")
	require.True(t, retained(first), "a commit retains the conversation")
	frame, err := first.ResultCall()
	require.NoError(t, err)
	require.Equal(t, dagql.ResultCallKindRecipe, frame.Receiver.Call.Kind, "as it stands once detached")

	response2, second := step("step-2")
	require.True(t, retained(second))
	require.False(t, env.inCache(resultID(first)), "the edge moved: the conversation replaced is gone")
	require.False(t, env.inCache(resultID(response2)))

	// The edge alone keeps it: nothing else that holds it has to.
	require.NoError(t, cache.ReleaseOwnerScope(ctx, env.session, rt.lastScope))
	require.True(t, env.inCache(resultID(second)), "the cache keeps the conversation whatever scope lets go of it")
	frame, err = second.ResultCall()
	require.NoError(t, err)
	require.Equal(t, dagql.ResultCallKindRecipe, frame.Receiver.Call.Kind, "and it keeps nothing of its history")
}

// A committed conversation's chain of calls is not in the cache to walk, so
// a reseed to a conversation holding fewer of the same messages is taken for
// a rewind, and any other replacement is not.
func TestRewindDigestsOfADetachedConversation(t *testing.T) {
	ctx := dagql.ContextWithCache(context.Background(), nil)
	srv := newCoreDagqlServerForTest(t, &Query{})
	srv.InstallObject(dagql.NewClass[*LLM](srv))

	said := func(texts ...string) *LLM {
		llm := &LLM{}
		for _, text := range texts {
			llm.Messages = append(llm.Messages, &LLMMessage{
				Role:    LLMMessageRoleUser,
				Content: []*LLMContentBlock{{Kind: LLMContentText, Text: text}},
			})
		}
		return llm
	}
	conversation := func(frame *dagql.ResultCall, llm *LLM) dagql.ObjectResult[*LLM] {
		t.Helper()
		res, err := dagql.NewObjectResultForCall(llm, srv, frame)
		require.NoError(t, err)
		return res
	}

	// The tip knows its receiver by recipe digest alone.
	llmFrame := testResultCall("llm", &LLM{}, nil)
	promptFrame := testResultCall("withPrompt", &LLM{}, llmFrame)
	promptDigest, err := conversation(promptFrame, said("one")).RecipeDigest(ctx)
	require.NoError(t, err)
	tipFrame := testResultCall("withResponse", &LLM{}, nil)
	tipFrame.Receiver = &dagql.ResultCallRef{Call: &dagql.ResultCall{
		Kind:   dagql.ResultCallKindRecipe,
		Type:   dagql.NewResultCallType((&LLM{}).Type()),
		Recipe: promptDigest,
	}}
	tip := conversation(tipFrame, said("one", "two", "three"))
	_, err = tip.RecipeID(ctx)
	require.ErrorIs(t, err, dagql.ErrDetachedInput)
	tipDigest, err := tip.RecipeDigest(ctx)
	require.NoError(t, err)

	earlier := conversation(promptFrame, said("one"))
	from, to, ok := rewindDigests(ctx, tip, earlier)
	require.True(t, ok, "an earlier conversation holds the first of the tip's messages")
	require.Equal(t, tipDigest.String(), from)
	require.Equal(t, promptDigest.String(), to)

	_, _, ok = rewindDigests(ctx, tip, tip)
	require.False(t, ok, "replacing a conversation with itself abandons nothing")

	_, _, ok = rewindDigests(ctx, tip, conversation(testResultCall("withModel", &LLM{}, promptFrame), said("one", "two", "three")))
	require.False(t, ok, "a conversation that keeps every message is not a rewind")

	_, _, ok = rewindDigests(ctx, tip, conversation(promptFrame, said("summary")))
	require.False(t, ok, "other messages are a replacement, not a rewind")
}
