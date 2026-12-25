package schema

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/stretchr/testify/require"
)

func TestAgentCrossSessionViews(t *testing.T) {
	for _, view := range []call.View{"v1.0.0-beta.32", "v1.0.0-beta.33"} {
		_, srv := newNestingTestServer(t, view)
		schema := srv.SchemaForView(view)
		available := view == "v1.0.0-beta.33"
		require.Equal(t, available, schema.Query.Fields.ForName("agent") != nil, "%s Query.agent", view)
		fields := schema.Types["Agent"].Fields
		for _, name := range []string{"messages", "transcript", "lastReply", "tokenUsage"} {
			require.Equal(t, available, fields.ForName(name) != nil, "%s Agent.%s", view, name)
		}
		for name, text := range map[string]string{
			"handle":   "The handle is a capability",
			"seed":     "Only the session that owns the agent",
			"snapshot": "Only the session that owns the agent",
		} {
			field := fields.ForName(name)
			require.NotNil(t, field, "%s Agent.%s", view, name)
			if available {
				require.Contains(t, field.Description, text, name)
			} else {
				require.NotContains(t, field.Description, text, name)
			}
		}
	}
}

func TestCompactionViews(t *testing.T) {
	for _, view := range []call.View{"v1.0.0-beta.33", "v1.0.0-beta.34", "v1.0.0", "v1.0.1"} {
		_, srv := newNestingTestServer(t, view)
		schema := srv.SchemaForView(view)
		available := view == "v1.0.1"
		// Field order contributes to the digests of generated clients.
		var messageFields []string
		for _, field := range schema.Types["LLMMessage"].Fields {
			messageFields = append(messageFields, field.Name)
		}
		want := []string{"id", "origin", "role", "content", "tokenUsage"}
		if available {
			want = slices.Insert(want, 1, "compacted")
		}
		require.Equal(t, want, messageFields, view)
		require.Equal(t, "The role that produced this message.", schema.Types["LLMMessage"].Fields.ForName("role").Description)
		require.Equal(t, "The message's content blocks, in the order the model produced them.", schema.Types["LLMMessage"].Fields.ForName("content").Description)
		if !available {
			require.Equal(t, "The full message history, as structured messages.", schema.Types["LLM"].Fields.ForName("messages").Description)
			require.Equal(t, "Token usage reported by the provider for the API call that produced this message; all zeros except on assistant responses.", schema.Types["LLMMessage"].Fields.ForName("tokenUsage").Description)
		}
		for _, name := range []string{"Agent", "LLM"} {
			fields := schema.Types[name].Fields
			require.Equal(t, available, fields.ForName("compact") != nil)
			require.Equal(t, available, fields.ForName("messages").Arguments.ForName("includeCompacted") != nil)
		}
		require.Equal(t, available, schema.Types["LLMMessageRole"].EnumValues.ForName("SUMMARY") != nil)
	}
}

func TestAgentConversationCacheKeyDuringComposition(t *testing.T) {
	cache, err := dagql.NewCache(t.Context(), "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.Close(context.Background())) })
	ctx, srv, agents := agentIdentitySession(t, cache, "composing-session")
	seed := agentIdentityLLM(t, ctx, srv)
	var agent dagql.ObjectResult[*core.Agent]
	require.NoError(t, srv.Select(ctx, seed, &agent, dagql.Selector{
		Field: "agent",
		Args: []dagql.NamedInput{
			{Name: "handle", Value: dagql.NewString("composing-handle")},
			{Name: "name", Value: dagql.NewString("worker")},
		},
	}))
	rt, err := agents.Prepare(ctx, agent, core.AgentStateIdle, "", false, "")
	require.NoError(t, err)

	// Fail before the resolver: composition may finish between the two
	// lookups, and an uncached success would have no addressable ID.
	err = agentConversationCacheKey(ctx, agent, struct{}{}, &dagql.CallRequest{})
	require.ErrorContains(t, err, "still composing its initial conversation")
	require.NoError(t, rt.CompleteComposition(ctx, agent, seed))
	var usage dagql.ObjectResult[*core.LLMTokenUsage]
	require.NoError(t, srv.Select(ctx, agent, &usage, dagql.Selector{Field: "tokenUsage"}))
	_, err = usage.ID()
	require.NoError(t, err)
}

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
	var workerSeed dagql.ObjectResult[*core.LLM]
	require.NoError(t, srvA.Select(ctxA, base, &workerSeed, dagql.Selector{
		Field: "withPrompt",
		Args:  []dagql.NamedInput{{Name: "prompt", Value: dagql.String("remember forty-two")}},
	}))
	worker, err := spawnIdentityAgent(core.AgentToContext(ctxA, chief), srvA, workerSeed, dagql.NamedInput{Name: "name", Value: dagql.Opt(dagql.String("worker"))})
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
		require.ErrorContains(t, err, "messages or transcript", "the refusal points at the reads that work")
	}

	// The conversation's data is not session-bound: both sessions read what
	// the owner's snapshot holds.
	var ownerSnapshot dagql.ObjectResult[*core.LLM]
	require.NoError(t, srvA.Select(ctxA, own, &ownerSnapshot, dagql.Selector{Field: "snapshot"}))
	for _, reader := range []struct {
		name  string
		ctx   context.Context
		srv   *dagql.Server
		agent dagql.ObjectResult[*core.Agent]
	}{
		{"owner", ctxA, srvA, own},
		{"caller", ctxB, srvB, remote},
	} {
		var msgs []dagql.ObjectResult[*core.LLMMessage]
		require.NoError(t, reader.srv.Select(reader.ctx, reader.agent, &msgs, dagql.Selector{Field: "messages"}), reader.name)
		require.Len(t, msgs, len(ownerSnapshot.Self().Messages), reader.name)
		last := msgs[len(msgs)-1].Self()
		require.Equal(t, core.LLMMessageRoleUser, last.Role, reader.name)
		require.Equal(t, "remember forty-two", last.TextContent(), reader.name)
		var lastUsage dagql.ObjectResult[*core.LLMTokenUsage]
		require.NoError(t, reader.srv.Select(reader.ctx, msgs[len(msgs)-1], &lastUsage, dagql.Selector{Field: "tokenUsage"}))
		require.NotNil(t, lastUsage.Self(), "%s: tokenUsage is non-null, like LLM.messages", reader.name)

		// Each message is addressable, as the generated clients need: they
		// select its ID and load it back.
		id, err := msgs[len(msgs)-1].ID()
		require.NoError(t, err, reader.name)
		loaded, err := dagql.NewID[*core.LLMMessage](id).Load(reader.ctx, reader.srv)
		require.NoError(t, err, reader.name)
		require.Equal(t, "remember forty-two", loaded.Self().TextContent(), reader.name)
		// Reads of an unchanged conversation share one result rather than
		// caching a copy of the history per call.
		require.Equal(t, lastMessageDigest(t, reader.ctx, reader.srv, reader.agent), lastMessageDigest(t, reader.ctx, reader.srv, reader.agent), reader.name)

		var transcript string
		require.NoError(t, reader.srv.Select(reader.ctx, reader.agent, &transcript, dagql.Selector{Field: "transcript"}), reader.name)
		require.Equal(t, ownerSnapshot.Self().Transcript(false), transcript, reader.name)
		require.Contains(t, transcript, "[User]: remember forty-two", reader.name)

		var lastReply string
		require.NoError(t, reader.srv.Select(reader.ctx, reader.agent, &lastReply, dagql.Selector{Field: "lastReply"}), reader.name)
		require.Equal(t, "(no reply)", lastReply, reader.name)

		var usage dagql.ObjectResult[*core.LLMTokenUsage]
		require.NoError(t, reader.srv.Select(reader.ctx, reader.agent, &usage, dagql.Selector{Field: "tokenUsage"}), reader.name)
		require.Zero(t, usage.Self().TotalTokens, reader.name)
		_, err = usage.ID()
		require.NoError(t, err, "%s: the usage is addressable too", reader.name)
	}
	messages := func(ctx context.Context, srv *dagql.Server, agent dagql.ObjectResult[*core.Agent]) error {
		var msgs dagql.Array[*core.LLMMessage]
		return srv.Select(ctx, agent, &msgs, dagql.Selector{Field: "messages"})
	}
	lastText := func(ctx context.Context, srv *dagql.Server, agent dagql.ObjectResult[*core.Agent]) string {
		var msgs dagql.Array[*core.LLMMessage]
		require.NoError(t, srv.Select(ctx, agent, &msgs, dagql.Selector{Field: "messages"}))
		return msgs[len(msgs)-1].TextContent()
	}

	// The reads follow the live conversation: once the owner moves it, the
	// caller reads the new one, and moving it back reads the old one again.
	before := lastMessageDigest(t, ctxB, srvB, remote)
	var moved dagql.ObjectResult[*core.LLM]
	require.NoError(t, srvA.Select(ctxA, base, &moved, dagql.Selector{
		Field: "withPrompt",
		Args:  []dagql.NamedInput{{Name: "prompt", Value: dagql.String("remember forty-three")}},
	}))
	require.NoError(t, arsA.Reseed(ctxA, worker, moved))
	require.Equal(t, "remember forty-three", lastText(ctxB, srvB, remote))
	require.NotEqual(t, before, lastMessageDigest(t, ctxB, srvB, remote))
	var transcript string
	require.NoError(t, srvB.Select(ctxB, remote, &transcript, dagql.Selector{Field: "transcript"}))
	require.Contains(t, transcript, "remember forty-three")
	require.NoError(t, arsA.Reseed(ctxA, worker, ownerSnapshot))
	require.Equal(t, "remember forty-two", lastText(ctxB, srvB, remote))
	require.Equal(t, before, lastMessageDigest(t, ctxB, srvB, remote))

	// Full history is also a data-only read, keyed separately from active
	// context even when both are read from the same committed conversation.
	var compacted dagql.ObjectResult[*core.LLM]
	require.NoError(t, srvA.Select(ctxA, ownerSnapshot, &compacted, dagql.Selector{
		Field: "withCompactionSummary", Args: []dagql.NamedInput{{Name: "summary", Value: dagql.String("first")}},
	}, dagql.Selector{
		Field: "withCompactionSummary", Args: []dagql.NamedInput{{Name: "summary", Value: dagql.String("second")}},
	}))
	require.NoError(t, arsA.Reseed(ctxA, worker, compacted))
	var full, active dagql.Array[*core.LLMMessage]
	require.NoError(t, srvB.Select(ctxB, remote, &full, dagql.Selector{
		Field: "messages", Args: []dagql.NamedInput{{Name: "includeCompacted", Value: dagql.Boolean(true)}},
	}))
	require.NoError(t, srvB.Select(ctxB, remote, &active, dagql.Selector{Field: "messages"}))
	require.Len(t, full, len(active)+1)
	require.Equal(t, "first", full[len(full)-2].TextContent())
	require.True(t, full[len(full)-2].Compacted)
	require.Equal(t, core.LLMMessageRoleSummary, full[len(full)-1].Role)
	for includeCompacted, want := range map[bool]string{
		false: "[Summary]: second\n\n[User]: remember forty-two",
		true:  "[User]: remember forty-two\n\n[Summary]: first\n\n[Summary]: second",
	} {
		read := dagql.Selector{Field: "transcript", Args: []dagql.NamedInput{{Name: "includeCompacted", Value: dagql.Boolean(includeCompacted)}}}
		for name, sels := range map[string][]dagql.Selector{"Agent": {read}, "LLM": {{Field: "snapshot"}, read}} {
			var transcript string
			if name == "Agent" {
				require.NoError(t, srvB.Select(ctxB, remote, &transcript, sels...))
				require.Equal(t, want, transcript, "another session")
			}
			require.NoError(t, srvA.Select(ctxA, own, &transcript, sels...))
			require.Equal(t, want, transcript, name)
		}
	}
	var foreignEdit core.AgentID
	err = srvB.Select(ctxB, remote, &foreignEdit, dagql.Selector{Field: "compact"})
	require.ErrorContains(t, err, "owned by another session")
	require.Equal(t, "second", active[len(active)-2].TextContent())
	require.Equal(t, "remember forty-two", active[len(active)-1].TextContent())
	require.Equal(t, core.AgentStatePaused, ownerRT.State())

	// The agent dies with its session: lookups fail, and a held reference
	// reports that rather than an idle agent.
	require.NoError(t, arsA.KillAll(context.Background(), fmt.Errorf("owner session closed")))
	_, err = lookup(ctxB, srvB, handle)
	require.ErrorContains(t, err, "no live agent")
	_, err = state(ctxB, srvB, remote)
	require.ErrorContains(t, err, "no live agent")
	err = messages(ctxB, srvB, remote)
	require.ErrorContains(t, err, "no live agent", "the cached read is not served once the owner has gone")
	var usage dagql.ObjectResult[*core.LLMTokenUsage]
	err = srvB.Select(ctxB, remote, &usage, dagql.Selector{Field: "tokenUsage"})
	require.ErrorContains(t, err, "no live agent")
	err = srvB.Select(ctxB, remote, &transcript, dagql.Selector{Field: "transcript"})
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
	require.ErrorContains(t, messages(ctxB, srvB, remote), "no live agent",
		"the held reference does not read the restored runtime's conversation")
	again, err := lookup(ctxB, srvB, handle)
	require.NoError(t, err)
	st, err = state(ctxB, srvB, again)
	require.NoError(t, err)
	require.Equal(t, core.AgentStateIdle, st)
	require.NoError(t, messages(ctxB, srvB, again), "a fresh lookup reads the restored conversation")
	require.NotEmpty(t, again.Self().Incarnation)
	require.NotEqual(t, remote.Self().Incarnation, again.Self().Incarnation,
		"the fresh lookup is pinned to the restoring session's runtime, not served the cached dead one")
}

// lastMessageDigest reads an agent's messages and returns the recipe digest
// of the last one: equal digests mean the reads shared one cached result.
func lastMessageDigest(t *testing.T, ctx context.Context, srv *dagql.Server, agent dagql.ObjectResult[*core.Agent]) string {
	t.Helper()
	var msgs []dagql.ObjectResult[*core.LLMMessage]
	require.NoError(t, srv.Select(ctx, agent, &msgs, dagql.Selector{Field: "messages"}))
	require.NotEmpty(t, msgs)
	digest, err := msgs[len(msgs)-1].RecipeDigest(ctx)
	require.NoError(t, err)
	return digest.String()
}
