package schema

import (
	"context"
	"fmt"
	"testing"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/stretchr/testify/require"
)

// TestAgentQueryLookupAcrossSessions drives Query.agent(handle:) and the
// Agent verbs from one session against an agent spawned in another, with the
// two sessions sharing an engine cache and an engine-wide agent index, as
// sessions of one engine do.
func TestAgentQueryLookupAcrossSessions(t *testing.T) {
	cache, err := dagql.NewCache(t.Context(), "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.Close(context.Background())) })
	index := core.NewAgentIndex()
	ctxA, srvA, arsA := agentIdentitySessionWithIndex(t, cache, "owner-session", index)
	ctxB, srvB, _ := agentIdentitySessionWithIndex(t, cache, "caller-session", index)

	base := agentIdentityLLM(t, ctxA, srvA)
	chief, err := spawnIdentityAgent(ctxA, srvA, base, dagql.NamedInput{Name: "name", Value: dagql.Opt(dagql.String("chief"))})
	require.NoError(t, err)
	worker, err := spawnIdentityAgent(core.AgentToContext(ctxA, chief), srvA, base, dagql.NamedInput{Name: "name", Value: dagql.Opt(dagql.String("worker"))})
	require.NoError(t, err)
	handle := worker.Self().Handle

	lookup := func(ctx context.Context, srv *dagql.Server, handle string) (dagql.ObjectResult[*core.Agent], error) {
		var agent dagql.ObjectResult[*core.Agent]
		err := srv.Select(ctx, srv.Root(), &agent, dagql.Selector{
			Field: "agent",
			Args:  []dagql.NamedInput{{Name: "handle", Value: dagql.String(handle)}},
		})
		return agent, err
	}
	state := func(ctx context.Context, srv *dagql.Server, agent dagql.ObjectResult[*core.Agent]) (core.AgentState, error) {
		var st core.AgentState
		err := srv.Select(ctx, agent, &st, dagql.Selector{Field: "state"})
		return st, err
	}

	// A bogus handle fails, rather than projecting an idle agent.
	_, err = lookup(ctxB, srvB, "bogus-handle")
	require.ErrorContains(t, err, `no live agent has handle "bogus-handle"`)

	// The owner's own session resolves it too.
	own, err := lookup(ctxA, srvA, handle)
	require.NoError(t, err)
	require.Equal(t, handle, own.Self().Handle)

	remote, err := lookup(ctxB, srvB, handle)
	require.NoError(t, err)
	require.Equal(t, handle, remote.Self().Handle)
	require.Equal(t, "worker", remote.Self().Name)
	require.Nil(t, remote.Self().Seed.Self(), "a looked-up agent carries no seed from the owner's session")
	_, err = remote.ID()
	require.NoError(t, err, "the lookup is pinned to an addressable result")

	st, err := state(ctxB, srvB, remote)
	require.NoError(t, err)
	require.Equal(t, core.AgentStateIdle, st)

	// Imperative verbs act on the owner's runtime and return the agent's ID.
	var paused core.AgentID
	require.NoError(t, srvB.Select(ctxB, remote, &paused, dagql.Selector{Field: "pause"}))
	ownerRT, err := arsA.Require(ctxA, worker)
	require.NoError(t, err)
	require.Equal(t, core.AgentStatePaused, ownerRT.State())
	st, err = state(ctxB, srvB, remote)
	require.NoError(t, err)
	require.Equal(t, core.AgentStatePaused, st)

	// A send from the caller's session lands in the owner's mailbox, and its
	// pinned handle is readable from the caller's session.
	var sent core.AgentMessageID
	require.NoError(t, srvB.Select(ctxB, remote, &sent, dagql.Selector{
		Field: "send",
		Args:  []dagql.NamedInput{{Name: "message", Value: dagql.String("from another session")}},
	}))
	msg, err := sent.Load(ctxB, srvB)
	require.NoError(t, err)
	var ref string
	require.NoError(t, srvB.Select(ctxB, msg, &ref, dagql.Selector{Field: "ref"}))
	require.Equal(t, "#1", ref)
	inOwner, err := arsA.LookupMessage(ctxA, worker, ref)
	require.NoError(t, err)
	require.Equal(t, handle, inOwner.AgentHandle)
	var delivery core.AgentMessageDelivery
	require.NoError(t, srvB.Select(ctxB, msg, &delivery, dagql.Selector{Field: "delivery"}))
	require.Equal(t, core.AgentMessageQueued, delivery)

	// Lineage resolves within the owner's registry.
	var parent dagql.Nullable[dagql.ObjectResult[*core.Agent]]
	require.NoError(t, srvB.Select(ctxB, remote, &parent, dagql.Selector{Field: "parent"}))
	require.True(t, parent.Valid)
	require.Equal(t, chief.Self().Handle, parent.Value.Self().Handle)

	// Fields that hand back the owner's session-bound conversations are
	// refused, as are verbs that take this session's conversations — even
	// after the owner read them through its own lookup of the same runtime,
	// whose value the caller's lookup shares.
	for _, field := range []string{"snapshot", "seed"} {
		var llm dagql.ObjectResult[*core.LLM]
		require.NoError(t, srvA.Select(ctxA, own, &llm, dagql.Selector{Field: field}), "the owner reads its own %s", field)
	}
	for _, field := range []string{"snapshot", "seed"} {
		var llm dagql.ObjectResult[*core.LLM]
		err := srvB.Select(ctxB, remote, &llm, dagql.Selector{Field: field})
		require.ErrorContains(t, err, fmt.Sprintf("%s of an agent owned by another session is not supported yet", field))
	}

	// The agent dies with its session: lookups fail, and a held reference
	// reports that rather than an idle agent.
	require.NoError(t, arsA.KillAll(context.Background(), fmt.Errorf("owner session closed")))
	_, err = lookup(ctxB, srvB, handle)
	require.ErrorContains(t, err, "no live agent")
	_, err = state(ctxB, srvB, remote)
	require.ErrorContains(t, err, "no live agent")
	var resumed core.AgentID
	err = srvB.Select(ctxB, remote, &resumed, dagql.Selector{Field: "resume"})
	require.ErrorContains(t, err, "no live runtime")
	var lateDelivery core.AgentMessageDelivery
	err = srvB.Select(ctxB, msg, &lateDelivery, dagql.Selector{Field: "delivery"})
	require.ErrorContains(t, err, "no live runtime")

	// Another session restores the same handle. The held reference stays
	// dead rather than attaching to the restored runtime; a fresh lookup
	// finds the restored instance under a different identity.
	ctxC, srvC, _ := agentIdentitySessionWithIndex(t, cache, "restoring-session", index)
	_, err = spawnIdentityAgent(ctxC, srvC, agentIdentityLLM(t, ctxC, srvC),
		dagql.NamedInput{Name: "name", Value: dagql.Opt(dagql.String("worker"))},
		dagql.NamedInput{Name: "handle", Value: dagql.Opt(dagql.String(handle))})
	require.NoError(t, err)
	_, err = state(ctxB, srvB, remote)
	require.ErrorContains(t, err, "no live agent")
	again, err := lookup(ctxB, srvB, handle)
	require.NoError(t, err)
	st, err = state(ctxB, srvB, again)
	require.NoError(t, err)
	require.Equal(t, core.AgentStateIdle, st)
	require.NotEmpty(t, again.Self().Incarnation)
	require.NotEqual(t, remote.Self().Incarnation, again.Self().Incarnation,
		"the fresh lookup is pinned to the restoring session's runtime, not served the cached dead one")
}
