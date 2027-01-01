package schema

import (
	"context"
	"fmt"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
)

// agentSchema installs the Agent type: the async evaluation-loop entity of
// hack/designs/async-agents.md. Agent instances are created by LLM.spawn
// (minted, or restored under a supplied handle) and addressed through the
// pure LLM.agent(handle:) lookup (core/schema/llm.go) or the checked,
// cross-session Query.agent(handle:); this file installs the type's lifecycle
// fields, all of which operate on the session-scoped runtime registry
// (core.AgentRuntimes) rather than on the value. A Query.agent value is
// pinned to the registry it was resolved in (core.Agent.Incarnation), which
// may be another session's, reached through the engine-wide core.AgentIndex.
type agentSchema struct{}

var _ SchemaResolvers = &agentSchema{}

func (s agentSchema) Install(srv *dagql.Server) {
	const crossSessionVersion = "v1.0.0-beta.33"

	// Agents are v1+ API surface; installing the classes with a view gate also
	// gates their generated ID/load fields.
	srv.InstallObject(dagql.NewClass[*core.Agent](srv).View(AfterVersion("v1.0.0-0")))
	srv.InstallObject(dagql.NewClass[*core.AgentMessage](srv).View(AfterVersion("v1.0.0-0")))

	dagql.Fields[*core.Query]{
		dagql.NodeFunc("__agentReference", func(ctx context.Context, _ dagql.ObjectResult[*core.Query], args struct{ Handle string }) (dagql.ObjectResult[*core.Agent], error) {
			agents, err := agentRuntimes(ctx)
			if err != nil {
				return dagql.ObjectResult[*core.Agent]{}, err
			}
			return agents.Reference(ctx, args.Handle)
		}).View(AfterVersion("v1.0.0-0")),
		// The cached constructor Query.agent pins its result through, like
		// __agentReference but resolving other sessions' live agents too.
		// The incarnation names the registry the lookup resolved, so the
		// value (and its ID) is pinned to that one runtime.
		dagql.NodeFunc("__agentLookup", func(ctx context.Context, _ dagql.ObjectResult[*core.Query], args struct {
			Handle      string
			Incarnation string
		}) (dagql.ObjectResult[*core.Agent], error) {
			agents, err := agentRuntimes(ctx)
			if err != nil {
				return dagql.ObjectResult[*core.Agent]{}, err
			}
			return agents.LookupReference(ctx, args.Handle, args.Incarnation)
		}).View(AfterVersion(crossSessionVersion)),
		dagql.NodeFunc("agent", s.lookup).
			Experimental("Agent APIs are likely to change.").
			DoNotCache("Checks the engine's live agent runtimes on every call.").World(dagql.WorldUnverifiable).
			View(AfterVersion(crossSessionVersion)).
			Doc(`Look up a live agent by its runtime handle, in this session or any other session of the engine.`,
				`The handle is the capability: any client of the engine that holds an agent's handle may address it, as published on its loop span as dagger.io/agent.id. Fails if the handle names no live agent: one that was never spawned or restored, or whose owning session has ended. An agent of this session is found first; otherwise a handle restored into more than one other session is ambiguous, and refused.`,
				`The agent still lives in, and dies with, the session that spawned it: messages sent from here are consumed by its loop in that session, and traced there. The returned agent stays bound to that one instance; once its session ends, it names no live agent, even if another session restores the same handle. Verbs that exchange session-bound values with an agent of another session (seed, snapshot, reseed, notify across sessions) are not supported yet: read its conversation with messages, transcript, lastReply and tokenUsage instead. Blocking waits across sessions are not checked for deadlock cycles.`,
				`Unlike LLM.agent, which reconstructs an agent value without checking it, this is the checked lookup.`).
			Args(
				dagql.Arg("handle").Doc("The opaque runtime handle minted by the spawn that created the agent."),
			),
	}.Install(srv)

	dagql.Fields[*core.Agent]{
		// Private CLI control protocol: edits suspend at a step boundary, not
		// by injecting a prompt or abandoning the consumed turn via reseed.
		dagql.NodeFunc("__beginEdit", s.beginEdit).
			DoNotCache("Reserves a live conversation edit boundary.").World(dagql.WorldNeutral).Reevaluate(),
		dagql.NodeFunc("__commitEdit", s.commitEdit).
			DoNotCache("Commits a reserved conversation edit without replacing the turn.").World(dagql.WorldNeutral),
		dagql.NodeFunc("__abortEdit", s.abortEdit).
			DoNotCache("Releases a live conversation edit reservation.").World(dagql.WorldNeutral),
		dagql.NodeFunc("parent", s.parent).
			DoNotCache("Projects lineage from the current session's runtime registry.").World(dagql.WorldUnverifiable).
			Experimental("Agent APIs are likely to change.").
			Doc("The agent that spawned this agent, or null for a root agent."),
		dagql.Func("name", s.name).
			Experimental("Agent APIs are likely to change.").
			Doc(`Display label for the agent; carries no identity.`),

		// Views before Query.agent retain the original field descriptions.
		dagql.Func("handle", s.handle).
			View(BeforeVersion(crossSessionVersion)).
			Experimental("Agent APIs are likely to change.").
			Doc(`The opaque runtime handle minted by the spawn that created this agent.`,
				`It is the same value the agent's loop span publishes as dagger.io/agent.id, so a client can correlate the agent with what it discovers in the trace. Two spawns of an identical composition have different handles; a display name is shared freely.`),

		// The runtime handle is already public: it rides every loop span as
		// dagger.io/agent.id, which is how a client's roster keys its
		// entries (design §9). Reading it off a handle is what lets that
		// client tell whether a rostered agent is one it already drives —
		// the correlation focus needs — and it grants nothing extra: you
		// still need the handle to ask, so §3.3's capability model holds.
		// The handle IS that capability: Query.agent(handle:) addresses the
		// live agent from any session of the engine.
		dagql.Func("handle", s.handle).
			View(AfterVersion(crossSessionVersion)).
			Experimental("Agent APIs are likely to change.").
			Doc(`The opaque runtime handle minted by the spawn that created this agent.`,
				`It is the same value the agent's loop span publishes as dagger.io/agent.id, so a client can correlate the agent with what it discovers in the trace. Two spawns of an identical composition have different handles; a display name is shared freely.`,
				`The handle is a capability: any client of the engine that holds it can address the live agent with the top-level agent(handle:) lookup.`),

		dagql.NodeFunc("state", s.state).
			Experimental("Agent APIs are likely to change.").
			DoNotCache("Projects live runtime state.").World(dagql.WorldUnverifiable).
			Doc(`Computed lifecycle state; never stored.`,
				`An agent that was never started reports IDLE: its mailbox is empty and no turn is open.`),

		dagql.NodeFunc("error", s.loopError).
			Experimental("Agent APIs are likely to change.").
			DoNotCache("Projects live runtime state.").World(dagql.WorldUnverifiable).
			Doc(`Why the loop failed, for a FAILED agent; empty otherwise.`,
				`The snapshot holds the completed prefix — send or resume retries from it.`),

		// Public Agent IDs carry their fixed seed. Handle-only references read
		// it from the runtime, after initial composition has completed. Not
		// cached: a Query.agent value is shared by every session that looked
		// up the same runtime, and only the owner may read its seed, so the
		// answer depends on the caller, not just the receiver.
		dagql.NodeFunc("seed", s.seed).
			View(BeforeVersion(crossSessionVersion)).
			Experimental("Agent APIs are likely to change.").
			DoNotCache("Only the owning session may read the seed of an agent looked up across sessions.").World(dagql.WorldUnverifiable).
			Doc(`The conversation the agent was spawned from: the tools, workspace and message history its loop started with.`,
				`Fixed by the spawn; stepping does not move it (see snapshot for the latest committed step). Its workspace is the baseline the agent's own changes are measured from.`,
				`For an agent restored under a handle, this is the conversation it was restored from.`),
		dagql.NodeFunc("seed", s.seed).
			View(AfterVersion(crossSessionVersion)).
			Experimental("Agent APIs are likely to change.").
			DoNotCache("Only the owning session may read the seed of an agent looked up across sessions.").World(dagql.WorldUnverifiable).
			Doc(`The conversation the agent was spawned from: the tools, workspace and message history its loop started with.`,
				`Fixed by the spawn; stepping does not move it (see snapshot for the latest committed step). Its workspace is the baseline the agent's own changes are measured from.`,
				`For an agent restored under a handle, this is the conversation it was restored from.`,
				`Only the session that owns the agent may read it: the conversation is bound to that session's resources. Another session can read the agent's current conversation, not its seed, with messages or transcript.`),

		dagql.NodeFunc("snapshot", s.snapshot).
			View(BeforeVersion(crossSessionVersion)).
			Experimental("Agent APIs are likely to change.").
			DoNotCache("Reflects the loop's last committed step, which advances as the agent runs.").World(dagql.WorldUnverifiable).Reevaluate().
			Doc(`The conversation as of the last committed step: immutable, branchable, persistable.`,
				`The seed conversation if the agent never stepped.`,
				`Branching from it does not affect the agent.`),
		dagql.NodeFunc("snapshot", s.snapshot).
			View(AfterVersion(crossSessionVersion)).
			Experimental("Agent APIs are likely to change.").
			DoNotCache("Reflects the loop's last committed step, which advances as the agent runs.").World(dagql.WorldUnverifiable).Reevaluate().
			Doc(`The conversation as of the last committed step: immutable, branchable, persistable.`,
				`The seed conversation if the agent never stepped.`,
				`Branching from it does not affect the agent.`,
				`Only the session that owns the agent may read it: the conversation is bound to that session's resources. From another session, read the conversation's data with messages or transcript instead.`),

		// Data-only reads of the conversation snapshot holds. Unlike
		// snapshot, they hand back no LLM value bound to the owner's
		// session resources, so they work for an agent looked up from
		// another session too.
		//
		// The object-returning reads are not DoNotCache: a DoNotCache
		// result is detached, and its list items have no ID, while the
		// generated clients select each message's ID and load it back
		// through node(id:). Instead they are keyed by the conversation
		// they read (agentConversationCacheKey), resolved live on every
		// call: a read after a step misses, and repeated reads of an
		// unchanged conversation share one cached result rather than
		// piling up a copy of the history per poll.
		dagql.NodeFuncWithDynamicInputs("messages", s.messages, agentConversationCacheKey).World(dagql.WorldUnverifiable).
			View(AfterVersion(crossSessionVersion)).
			Experimental("Agent APIs are likely to change.").
			Reevaluate().
			Doc(`The conversation's message history as of the last committed step, as structured messages: what snapshot's messages would return.`,
				`The seed conversation's messages if the agent never stepped. Unlike snapshot, readable from any session that holds the agent, including one that looked it up with the top-level agent(handle:).`,
				`Not to be confused with message(ref:), which looks up one message sent to the agent's mailbox.`).
			ViewDoc(compactionView, `The active conversation as of the last committed step, as structured messages in the order they are sent to the model: what snapshot's messages would return.`,
				historyOrderDoc,
				`The seed conversation's messages if the agent never stepped. Unlike snapshot, readable from any session that holds the agent, including one that looked it up with the top-level agent(handle:).`,
				`Not to be confused with message(ref:), which looks up one message sent to the agent's mailbox.`).
			Args(includeCompactedArg()),

		dagql.NodeFunc("transcript", s.transcript).
			View(AfterVersion(crossSessionVersion)).
			Experimental("Agent APIs are likely to change.").
			DoNotCache("Reflects the loop's last committed step, which advances as the agent runs.").World(dagql.WorldUnverifiable).
			Doc(`The message history as of the last committed step, rendered as a plain-text transcript: what snapshot's transcript would return.`,
				`Readable from any session that holds the agent, like messages.`).
			ViewDoc(compactionView, `The active conversation as of the last committed step, rendered as a plain-text transcript: what snapshot's transcript would return. Messages are in the order they are sent to the model, without the system prompts. Compaction summaries are labeled.`,
				historyOrderDoc,
				`Readable from any session that holds the agent, like messages.`).
			Args(includeCompactedArg()),

		dagql.NodeFunc("lastReply", s.lastReply).
			View(AfterVersion(crossSessionVersion)).
			Experimental("Agent APIs are likely to change.").
			DoNotCache("Reflects the loop's last committed step, which advances as the agent runs.").World(dagql.WorldUnverifiable).
			Doc(`The text of the model's most recent reply as of the last committed step: what snapshot's lastReply would return.`,
				`Readable from any session that holds the agent, like messages.`).
			ViewDoc(compactionView, `The text of the model's most recent reply as of the last committed step, even if it has been compacted since: what snapshot's lastReply would return. A compaction summary is not a reply.`,
				`Readable from any session that holds the agent, like messages.`),

		dagql.NodeFuncWithDynamicInputs("tokenUsage", s.tokenUsage, agentConversationCacheKey).World(dagql.WorldUnverifiable).
			View(AfterVersion(crossSessionVersion)).
			Experimental("Agent APIs are likely to change.").
			Reevaluate().
			Doc(`The cumulative token usage of the conversation as of the last committed step, summed across every API call: what snapshot's tokenUsage would return.`,
				`Readable from any session that holds the agent, like messages.`).
			ViewDoc(compactionView, `The cumulative token usage of the conversation as of the last committed step, summed across every API call: what snapshot's tokenUsage would return. Includes calls whose messages have been compacted, the calls that generated summaries, and discarded compaction attempts as far as the provider reported their usage.`,
				`Readable from any session that holds the agent, like messages.`),

		dagql.NodeFunc("send", s.send).
			Experimental("Agent APIs are likely to change.").
			DoNotCache("Every send enqueues a distinct message into live runtime state.").World(dagql.WorldNeutral).
			Doc(`Enqueue a message, on the record: it is consumed at a step boundary, appends to the agent's history, and steers the running turn or opens a new one.`,
				`Never blocks, never drops; concurrent sends queue in order.`,
				`The returned message is pinned through the message lookup field, so its handle is re-addressable from any request in the session: cancel a response request and request it again freely.`,
				`Sending to a never-started agent starts it (signal-with-start). Sending to a stopped agent restarts the same instance from its last committed snapshot. Sending to a paused or failed agent enqueues with QUEUED delivery, to be drained by a resume.`).
			Args(
				dagql.Arg("message").Doc(`The message text, appended to the agent's history as a prompt when a turn consumes it. When content is supplied, nonempty text precedes those blocks in the same user message.`),
				dagql.Arg("replyTo").Doc(`The ref of a message in the SENDER's own mailbox this send answers (e.g. "#3", from its attribution header). The recipient sees the two paired, and awaiters of the replied-to message resolve with this reply immediately instead of at the sender's turn end.`),
				dagql.Arg("content").Doc(`Ordered TEXT, IMAGE, AUDIO, or DOCUMENT user content blocks. File inputs are resolved and all content is validated before enqueueing. Pass an empty message for media-only sends.`),
				dagql.Arg("passive").View(AfterVersion(core.AgentNoWakeSendVersion)).Doc(
					`Deliver only into a model step the agent takes anyway, never waking it: none of the starting, restarting, or queueing above applies.`,
					`A passive message never starts, restarts, resumes, or prolongs a turn. If the agent has no turn in flight (it is idle, never started, paused, failed, or stopped), the message expires at once and the agent is untouched. Mid-turn it waits without interrupting the in-flight step or tool call, and joins the turn's next model step when there is one (pending tool results, or another message to answer): delivery then reports STEERED.`,
					`If the turn instead settles with no further model step, or is paused, interrupted, or stopped first, the message expires: delivery reports EXPIRED and response fails. The check and the enqueue are atomic with the turn's completion, so a passive send racing a settling turn can never open a new one.`),
			),

		// message is deliberately cached (no DoNotCache): the ref argument
		// pins the lookup to one immutable identity-only handle and
		// permanent runtime records are never deleted. Mutable/pending delivery
		// evidence is read by AgentMessage.delivery, not copied onto this value,
		// so the same chain always denotes the same handle without freezing its
		// current runtime state. The chain is per-session by construction (every
		// Agent descends from Query.llm's PerSessionInput, or from a reference
		// bound to the session that resolved it), so the cached handle can
		// never leak across sessions. Caching is also what makes send's
		// re-exec pinning cheap: re-loading a pinned ID replays
		// …agent(handle:…)!message(ref:…) and lands on the same cached instance.
		dagql.NodeFunc("message", s.message).
			Experimental("Agent APIs are likely to change.").
			Doc(`Look up a previously sent message by its ref.`,
				`This is the lookup send pins its result's identity through: the returned handle's ID is an honest, replayable chain, addressable from any request in the session (the cancel-and-request-again contract).`,
				`Fails if the agent has no runtime entry in this session, or no record of the given ref.`).
			Args(
				dagql.Arg("ref").Doc(`The message's short ref within this agent's runtime, e.g. "#3": the token its attribution header shows and a reply's replyTo names. A bare ordinal ("3") is accepted too.`),
			),

		dagql.NodeFunc("compact", s.compact).
			View(compactionView).
			Experimental("Agent APIs are likely to change.").
			DoNotCache("Compacts the live conversation at a step boundary.").World(dagql.WorldNeutral).
			Doc(`Summarize the agent's conversation to free up context, like LLM.compact, but in place: waits for the next step boundary, then replaces the agent's own conversation.`,
				`Neither starts, wakes nor resumes the agent, and leaves its mailbox and an open turn as they are. Changes nothing if there is nothing to replace. Fails if the model doesn't return a usable summary, leaving the messages as they were.`,
				`Only the session that owns the agent may compact it.`),

		dagql.NodeFunc("pause", s.pause).
			Experimental("Agent APIs are likely to change.").
			DoNotCache("Imperatively mutates runtime state.").World(dagql.WorldNeutral).
			Doc(`Stop draining the mailbox once the in-flight step completes, or immediately with interrupt.`,
				`Pause takes priority over pending work: a mid-turn pause suspends the turn, which resume continues. Messages sent while paused enqueue with QUEUED delivery until a resume.`,
				`Pausing a never-started agent leaves it paused for its eventual resume; pausing a failed agent is allowed (resume decides the retry); pausing a stopped agent fails.`).
			Args(
				dagql.Arg("interrupt").Doc(`Preempt the in-flight step instead of letting it finish. All completed steps are kept and the interrupted turn stays open: messages it consumed remain pending, while unconsumed mailbox messages are discarded. Resume continues the turn from the last committed step. On an idle, never-started, or failed agent there is nothing to preempt, so this is a plain pause.`),
			),

		dagql.NodeFunc("resume", s.resume).
			Experimental("Agent APIs are likely to change.").
			DoNotCache("Imperatively mutates runtime state.").World(dagql.WorldNeutral).
			Doc(`Resume draining the mailbox: a suspended turn continues from the last committed step, and queued messages drain.`,
				`Resuming a never-started agent starts its evaluation loop, detached from the calling request: it steps the conversation while input is pending, then idles awaiting further lifecycle operations. Resuming a FAILED agent retries its pending step. Resuming a STOPPED agent relaunches the same instance from its last committed snapshot.`,
				`No-op on a running or idle agent.`),

		dagql.NodeFunc("wait", s.wait).
			Experimental("Agent APIs are likely to change.").
			DoNotCache("Blocks on live runtime state.").World(dagql.WorldNeutral).
			Doc(`Block until the agent settles: IDLE, FAILED, or STOPPED. Read which from state afterwards.`,
				`Unlike waiting for one exact state, this cannot hang merely because the agent settled in a different outcome.`),

		dagql.NodeFunc("notify", s.notify).
			Experimental("Agent APIs are likely to change.").
			DoNotCache("Imperatively mutates runtime state.").World(dagql.WorldNeutral).
			Doc(`Subscribe another agent to this agent's lifecycle: each transition into one of the given states enqueues an event message to the subscriber — steering its open turn, or waking it if idle, like any other message.`,
				`This is how a supervisor hears every completion and failure without polling or blocking: subscribe at spawn time, keep working, and events arrive as attributed messages.`,
				`Events never relaunch a stopped subscriber, and an already-reached state fires immediately at subscribe time, so a fast agent settling before the subscription lands is not missed.`,
				`A restored agent that nothing has sent to, started, or resumed yet is the exception: its state was reached in the session it was restored from, so subscribing to it announces nothing until it next transitions. This is how a restore reinstalls recorded subscriptions without waking their subscribers.`,
				`Idempotent per subscriber; re-subscribing replaces the state set.`).
			Args(
				dagql.Arg("subscriber").Doc(`The agent to deliver event messages to. You must hold its handle: subscriptions are capability-based like everything else.`),
				dagql.Arg("on").Doc(`The lifecycle states that fire an event. IDLE events carry the turn's final reply; FAILED events carry the loop error.`),
			),

		dagql.NodeFunc("stop", s.stop).
			Experimental("Agent APIs are likely to change.").
			DoNotCache("Imperatively mutates runtime state.").World(dagql.WorldNeutral).
			Doc(`Release the agent's runtime. The tombstone (state, snapshot) stays readable for the rest of the session.`).
			Args(
				dagql.Arg("kill").Doc(`Cancel the loop immediately instead of letting an in-flight step finish. Either way the completed steps are preserved in the snapshot.`),
			),

		dagql.NodeFunc("reseed", s.reseed).
			Experimental("Agent APIs are likely to change.").
			DoNotCache("Imperatively mutates runtime state.").World(dagql.WorldNeutral).
			Doc(`Replace this instance's committed conversation with the given one, keeping the entry: identity, mailbox, and lifecycle state are untouched. A paused suspended turn is abandoned and its consumed messages are resolved before replacement.`,
				`This is the continuity verb. Compaction, a workspace rebind, a model change, or rewinding an interrupted prompt produce a new conversation value for the SAME agent; reseed swaps it in place, where a stop-and-respawn would mint a successor instance and split the agent across two roster entries. It is the client-facing form of what a continuation tool already does mid-turn: the agent adopts a new conversation without changing who it is.`,
				`The next turn continues from the reseeded conversation, and queued messages drain onto it. A FAILED agent keeps its error — resume retries from the new conversation.`,
				`Fails if the instance has no runtime entry in this session (only a spawned or re-hydrated instance holds a conversation to replace), if a step is in flight, or if the agent is stopped.`).
			Args(
				dagql.Arg("conversation").Doc(`The conversation that becomes the agent's committed history, replacing the current one.`),
			),
	}.Install(srv)

	dagql.Fields[*core.AgentMessage]{
		// Views before passive sends retain the original description.
		dagql.Func("delivery", s.messageDelivery).
			View(BeforeVersion(core.AgentNoWakeSendVersion)).
			Experimental("Agent APIs are likely to change.").
			DoNotCache("Blocks on pending delivery evidence in live runtime state.").World(dagql.WorldUnverifiable).
			Doc(`How the message conclusively landed: opened a new turn (STARTED), was absorbed into the running turn at a step boundary (STEERED), or queued behind it (QUEUED).`,
				`Blocks until provider or native lifecycle evidence is conclusive. Once recorded, the result or cancellation error is immutable.`),

		dagql.Func("delivery", s.messageDelivery).
			View(AfterVersion(core.AgentNoWakeSendVersion)).
			Experimental("Agent APIs are likely to change.").
			DoNotCache("Blocks on pending delivery evidence in live runtime state.").World(dagql.WorldUnverifiable).
			Doc(`How the message conclusively landed: opened a new turn (STARTED), was absorbed into the running turn at a step boundary (STEERED), queued behind it (QUEUED), or, for a passive send, expired without entering the model's context (EXPIRED).`,
				`Blocks until provider or native lifecycle evidence is conclusive. Once recorded, the result or cancellation error is immutable.`),

		dagql.Func("edit", s.messageEdit).
			View(AfterVersion("v1.0.0-beta.34")).
			Experimental("Agent APIs are likely to change.").
			DoNotCache("Replaces text in the live mailbox only while pending.").World(dagql.WorldNeutral).
			Doc(`Replace the text of a message you sent, keeping its ref, queue position and content blocks.`,
				`Returns true if edited, false if the agent already took the message from its mailbox or discarded it. Edits never enqueue another message. Conversation history and already resolved replies are unchanged.`,
				`Only the original sender can edit pending mail. Non-agent callers share the user identity. Lifecycle events cannot be edited.`).
			Args(dagql.Arg("message").Doc(`Replacement for the message argument of send. Pass an empty string to clear the text.`)),

		dagql.Func("ref", s.messageRef).
			Experimental("Agent APIs are likely to change.").
			Doc(`The message's short ref within the receiving agent's runtime, e.g. "#3".`,
				`This is the deterministic token the recipient's attribution header shows and a reply's replyTo names — quote it when telling the recipient what to answer.`),

		dagql.Func("response", s.messageResponse).
			Experimental("Agent APIs are likely to change.").
			DoNotCache("Blocks on live runtime state.").World(dagql.WorldUnverifiable).
			Doc(`Block until this message is answered, and return the answer: an explicit reply (a send whose replyTo names this message), or the final reply of the turn that consumed it, whichever comes first.`,
				`Idempotent: cancel and request the response again freely; concurrent waiters share the result.`,
				`Fails if the agent stops before the message resolves. On a failed agent it projects the failure — but the message stays pending, so after a resume consumes it, requesting the response again returns the real reply.`,
				`Refused when called from inside an agent turn whose wait would deadlock: turns should not block on other agents — send without awaiting, and the reply arrives as a message.`),
	}.Install(srv)

	core.AgentStates.Install(srv, AfterVersion("v1.0.0-0"))
	core.AgentMessageDeliveries.Install(srv, AfterVersion("v1.0.0-0"))
}

// lookup is Query.agent: the checked, cross-session lookup. It re-checks
// liveness on every call (the field is not cached), then pins its result's
// identity through the cached __agentLookup constructor so imperative verbs
// can return the agent's ID.
func (s agentSchema) lookup(ctx context.Context, _ dagql.ObjectResult[*core.Query], args struct {
	Handle string
}) (res dagql.ObjectResult[*core.Agent], _ error) {
	agents, err := agentRuntimes(ctx)
	if err != nil {
		return res, err
	}
	rt, err := agents.Lookup(args.Handle)
	if err != nil {
		return res, err
	}
	return agentLookup(ctx, args.Handle, rt.Incarnation())
}

func agentLookup(ctx context.Context, handle, incarnation string) (res dagql.ObjectResult[*core.Agent], _ error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return res, err
	}
	err = srv.Select(ctx, srv.Root(), &res, dagql.Selector{
		Field: "__agentLookup",
		Args: []dagql.NamedInput{
			{Name: "handle", Value: dagql.String(handle)},
			{Name: "incarnation", Value: dagql.String(incarnation)},
		},
	})
	return res, err
}

// agentNotLive is the error for a value from the checked lookup whose pinned
// runtime is gone: it named another session's agent, and that session has
// ended. Projecting IDLE from that absence would report a dead agent as
// healthy. Other values keep projecting from absence.
func agentNotLive(agent dagql.ObjectResult[*core.Agent]) error {
	if agent.Self().Incarnation == "" {
		return nil
	}
	return core.ErrNoLiveAgent(agent.Self().Handle)
}

func (s agentSchema) parent(ctx context.Context, agent dagql.ObjectResult[*core.Agent], _ struct{}) (dagql.Nullable[dagql.ObjectResult[*core.Agent]], error) {
	var result dagql.Nullable[dagql.ObjectResult[*core.Agent]]
	agents, err := agentRuntimes(ctx)
	if err != nil {
		return result, err
	}
	rt, found, err := agents.Get(ctx, agent)
	if err != nil {
		return result, err
	}
	if !found {
		if err := agentNotLive(agent); err != nil {
			return result, err
		}
		return result, fmt.Errorf("agent %q has no runtime entry in this session", agent.Self().Handle)
	}
	if handle := rt.ParentHandle(); handle != "" {
		var parent dagql.ObjectResult[*core.Agent]
		if agents.Owns(rt) {
			parent, err = core.AgentReference(ctx, handle)
		} else {
			// Lineage lives in the owning session's registry; the parent is
			// another of its agents, reached the same way.
			parent, err = agentLookup(ctx, handle, rt.Incarnation())
		}
		if err != nil {
			return result, err
		}
		return dagql.NonNull(parent), nil
	}
	return result, nil
}

func (s agentSchema) name(ctx context.Context, agent *core.Agent, _ struct{}) (string, error) {
	return agent.Name, nil
}

func (s agentSchema) handle(ctx context.Context, agent *core.Agent, _ struct{}) (string, error) {
	return agent.Handle, nil
}

func agentRuntimes(ctx context.Context) (*core.AgentRuntimes, error) {
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	return query.Agents(ctx)
}

// agentSelfID returns the parent agent's own ID as the field's result — the
// sync-style contract of the imperative verbs (like Service.start/stop): they
// return ID! with @expectedType rather than the object, so lazy clients force
// the verb at the call site and re-hydrate the handle from the ID instead of
// re-evaluating a DoNotCache chain (which would re-run the side effect).
func agentSelfID(ctx context.Context, parent dagql.ObjectResult[*core.Agent]) (res dagql.Result[core.AgentID], _ error) {
	parentID, err := parent.ID()
	if err != nil {
		return res, fmt.Errorf("agent ID: %w", err)
	}
	return dagql.NewResultForCurrentCall(ctx, dagql.NewID[*core.Agent](parentID))
}

func (s agentSchema) state(ctx context.Context, parent dagql.ObjectResult[*core.Agent], _ struct{}) (core.AgentState, error) {
	agents, err := agentRuntimes(ctx)
	if err != nil {
		return "", err
	}
	rt, found, err := agents.Get(ctx, parent)
	if err != nil {
		return "", err
	}
	if !found {
		// No runtime entry (reads never create one), which today means a
		// handle built by the bare agent(handle:) lookup rather than by a
		// spawn, which creates the entry it names. The projected state of
		// that absence is IDLE: mailbox empty, no turn open. Runtime verbs
		// still reject the handle: only spawn may create the entry.
		//
		// A seed-free reference is different: it was resolved against a
		// live entry, so its absence means the owning session ended.
		if err := agentNotLive(parent); err != nil {
			return "", err
		}
		return core.AgentStateIdle, nil
	}
	return rt.State(), nil
}

// loopError projects the FAILED tombstone's error. Like state, absence of a
// runtime is an honest empty answer, never a creation.
func (s agentSchema) loopError(ctx context.Context, parent dagql.ObjectResult[*core.Agent], _ struct{}) (string, error) {
	agents, err := agentRuntimes(ctx)
	if err != nil {
		return "", err
	}
	rt, found, err := agents.Get(ctx, parent)
	if err != nil {
		return "", err
	}
	if !found {
		return "", agentNotLive(parent)
	}
	return rt.LoopError(), nil
}

func (s agentSchema) seed(ctx context.Context, parent dagql.ObjectResult[*core.Agent], _ struct{}) (dagql.ObjectResult[*core.LLM], error) {
	if parent.Self().Seed.Self() != nil {
		return parent.Self().Seed, nil
	}
	agents, err := agentRuntimes(ctx)
	if err != nil {
		return dagql.ObjectResult[*core.LLM]{}, err
	}
	rt, found, err := agents.Get(ctx, parent)
	if err != nil {
		return dagql.ObjectResult[*core.LLM]{}, err
	}
	if found {
		if !agents.Owns(rt) {
			// The seed is a value of the owning session.
			return dagql.ObjectResult[*core.LLM]{}, fmt.Errorf("%w; messages or transcript read its current conversation, not its seed", core.ErrForeignAgent("seed"))
		}
		return rt.Seed()
	}
	if err := agentNotLive(parent); err != nil {
		return dagql.ObjectResult[*core.LLM]{}, err
	}
	return dagql.ObjectResult[*core.LLM]{}, fmt.Errorf("agent %q has no runtime entry in this session", parent.Self().Handle)
}

func (s agentSchema) snapshot(ctx context.Context, parent dagql.ObjectResult[*core.Agent], _ struct{}) (res dagql.ObjectResult[*core.LLM], _ error) {
	agents, err := agentRuntimes(ctx)
	if err != nil {
		return res, err
	}
	rt, found, err := agents.Get(ctx, parent)
	if err != nil {
		return res, err
	}
	if !found {
		if err := agentNotLive(parent); err != nil {
			return res, err
		}
		// Never started: the last committed conversation is the seed.
		return parent.Self().Seed, nil
	}
	if !agents.Owns(rt) {
		// The snapshot is a value of the owning session, bound to its
		// session resources.
		return res, fmt.Errorf("%w; read its messages or transcript instead", core.ErrForeignAgent("snapshot"))
	}
	return rt.ComposedSnapshot()
}

// agentConversation is the agent's committed conversation for the data-only
// reads, resolved in whichever session owns it (core.AgentRuntimes.Conversation).
func agentConversation(ctx context.Context, parent dagql.ObjectResult[*core.Agent]) (*core.LLM, error) {
	agents, err := agentRuntimes(ctx)
	if err != nil {
		return nil, err
	}
	conversation, err := agents.Conversation(ctx, parent)
	if err != nil {
		return nil, err
	}
	return conversation.Self(), nil
}

// agentConversationInput is the implicit input agentConversationCacheKey keys
// a conversation read by.
const agentConversationInput = "agentConversation"

// agentConversationCacheKey keys a cached conversation read (messages,
// tokenUsage) by the conversation it reads: the value digest of the agent's
// committed conversation, resolved live before every call. Lookup failures
// stop the read before cache lookup or execution. An uncached retry in the
// resolver could succeed if composition finishes in between, returning
// detached results with no IDs.
//
// The resolver reads the conversation again. A step committing in between
// stores the newer conversation's answer under the older key, which is only
// ever asked for again if the agent is reseeded back to that very
// conversation; a read then sees the later history until its next step.
//
// The key names the conversation, and not that of the run that makes the read, for
// which the conversation can be another at every call.
func agentConversationCacheKey[A any](ctx context.Context, parent dagql.ObjectResult[*core.Agent], _ A, req *dagql.CallRequest) error {
	dagql.MarkLiveRead(ctx)
	agents, err := agentRuntimes(ctx)
	if err != nil {
		return err
	}
	conversation, err := agents.Conversation(ctx, parent)
	if err != nil {
		return err
	}
	digest, err := dagql.ValueDigest(ctx, conversation)
	if err != nil {
		return fmt.Errorf("agent %q conversation digest: %w", parent.Self().Name, err)
	}
	return req.SetImplicitInput(ctx, agentConversationInput, dagql.NewString(digest.String()))
}

func (s agentSchema) messages(ctx context.Context, parent dagql.ObjectResult[*core.Agent], args llmHistoryArgs) ([]*core.LLMMessage, error) {
	llm, err := agentConversation(ctx, parent)
	if err != nil {
		return nil, err
	}
	return llm.MessageHistory(args.IncludeCompacted), nil
}

func (s agentSchema) transcript(ctx context.Context, parent dagql.ObjectResult[*core.Agent], args llmHistoryArgs) (string, error) {
	llm, err := agentConversation(ctx, parent)
	if err != nil {
		return "", err
	}
	return llm.Transcript(args.IncludeCompacted), nil
}

func (s agentSchema) lastReply(ctx context.Context, parent dagql.ObjectResult[*core.Agent], _ struct{}) (string, error) {
	llm, err := agentConversation(ctx, parent)
	if err != nil {
		return "", err
	}
	reply, _ := llm.LastReply()
	return reply, nil
}

func (s agentSchema) tokenUsage(ctx context.Context, parent dagql.ObjectResult[*core.Agent], _ struct{}) (*core.LLMTokenUsage, error) {
	llm, err := agentConversation(ctx, parent)
	if err != nil {
		return nil, err
	}
	// TokenUsage only sums the messages' recorded usage; it never consults
	// the server it is given, so the caller's own is fine for a foreign
	// agent's conversation.
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, err
	}
	return llm.TokenUsage(ctx, srv)
}

func (s agentSchema) send(ctx context.Context, parent dagql.ObjectResult[*core.Agent], args struct {
	Message string
	ReplyTo string                                         `name:"replyTo" default:""`
	Content []dagql.InputObject[core.LLMContentBlockInput] `default:"[]"`
	Passive bool                                           `default:"false"`
}) (res dagql.Result[core.AgentMessageID], _ error) {
	blocks, err := resolveLLMContent(ctx, args.Content)
	if err != nil {
		return res, err
	}
	agents, err := agentRuntimes(ctx)
	if err != nil {
		return res, err
	}
	// Signal-with-start plus delivery-evidence computation both live in the
	// registry's central enqueue path.
	send := agents.Send
	if args.Passive {
		send = agents.SendPassive
	}
	msg, err := send(ctx, parent, args.Message, args.ReplyTo, blocks...)
	if err != nil {
		return res, err
	}
	// send is DoNotCache — every send enqueues a distinct message — and
	// DoNotCache results are detached in dagql: they have no addressable
	// ID, which would break cancel-and-request-again across
	// requests. Pin the handle's identity by re-exec (design §9, the same
	// trick step() uses to materialize state as selectors): a real Select
	// through the message lookup field, on the agent receiver instance,
	// yields an instance whose ID is the honest, replayable chain
	// `…agent(handle:…)!message(ref:"#3")` — addressable from any request in
	// the session. That pinned ID is the result: send is imperative, so like
	// the other verbs it returns ID! rather than the object, forcing lazy
	// clients to execute the (unrepeatable) enqueue exactly once and
	// re-hydrate the handle from the ID — which replays the lookup, not
	// the send.
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return res, err
	}
	var pinned dagql.ObjectResult[*core.AgentMessage]
	if err := srv.Select(ctx, parent, &pinned, dagql.Selector{
		Field: "message",
		Args: []dagql.NamedInput{
			{
				Name:  "ref",
				Value: dagql.NewString(msg.Ref),
			},
		},
	}); err != nil {
		return res, err
	}
	pinnedID, err := pinned.ID()
	if err != nil {
		return res, fmt.Errorf("message ID: %w", err)
	}
	return dagql.NewResultForCurrentCall(ctx, dagql.NewID[*core.AgentMessage](pinnedID))
}

func (s agentSchema) message(ctx context.Context, parent dagql.ObjectResult[*core.Agent], args struct {
	Ref string
}) (*core.AgentMessage, error) {
	agents, err := agentRuntimes(ctx)
	if err != nil {
		return nil, err
	}
	return agents.LookupMessage(ctx, parent, args.Ref)
}

func (s agentSchema) pause(ctx context.Context, parent dagql.ObjectResult[*core.Agent], args struct {
	Interrupt bool `default:"false"`
}) (res dagql.Result[core.AgentID], _ error) {
	agents, err := agentRuntimes(ctx)
	if err != nil {
		return res, err
	}
	rt, err := agents.Require(ctx, parent)
	if err != nil {
		return res, err
	}
	if args.Interrupt {
		err = rt.Interrupt()
	} else {
		err = rt.Pause()
	}
	if err != nil {
		return res, err
	}
	return agentSelfID(ctx, parent)
}

func (s agentSchema) resume(ctx context.Context, parent dagql.ObjectResult[*core.Agent], _ struct{}) (res dagql.Result[core.AgentID], _ error) {
	agents, err := agentRuntimes(ctx)
	if err != nil {
		return res, err
	}
	rt, err := agents.Require(ctx, parent)
	if err != nil {
		return res, err
	}
	if err := agents.Resume(ctx, rt); err != nil {
		return res, err
	}
	return agentSelfID(ctx, parent)
}

func (s agentSchema) messageDelivery(ctx context.Context, msg *core.AgentMessage, _ struct{}) (core.AgentMessageDelivery, error) {
	agents, err := agentRuntimes(ctx)
	if err != nil {
		return "", err
	}
	return agents.MessageDelivery(ctx, msg)
}

func (s agentSchema) messageEdit(ctx context.Context, msg *core.AgentMessage, args struct {
	Message string
}) (dagql.Boolean, error) {
	agents, err := agentRuntimes(ctx)
	if err != nil {
		return false, err
	}
	edited, err := agents.EditMessage(ctx, msg, args.Message)
	return dagql.Boolean(edited), err
}

func (s agentSchema) messageRef(ctx context.Context, msg *core.AgentMessage, _ struct{}) (string, error) {
	agents, err := agentRuntimes(ctx)
	if err != nil {
		return "", err
	}
	return agents.MessageRef(ctx, msg)
}

func (s agentSchema) messageResponse(ctx context.Context, msg *core.AgentMessage, _ struct{}) (string, error) {
	agents, err := agentRuntimes(ctx)
	if err != nil {
		return "", err
	}
	return agents.MessageResponse(ctx, msg)
}

func (s agentSchema) wait(ctx context.Context, parent dagql.ObjectResult[*core.Agent], _ struct{}) (res dagql.Result[core.AgentID], _ error) {
	agents, err := agentRuntimes(ctx)
	if err != nil {
		return res, err
	}
	rt, err := agents.Require(ctx, parent)
	if err != nil {
		return res, err
	}
	if _, err := rt.WaitSettled(ctx); err != nil {
		return res, err
	}
	return agentSelfID(ctx, parent)
}

func (s agentSchema) notify(ctx context.Context, parent dagql.ObjectResult[*core.Agent], args struct {
	Subscriber core.AgentID
	On         []core.AgentState `default:"[\"IDLE\",\"FAILED\"]"`
}) (res dagql.Result[core.AgentID], _ error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return res, err
	}
	subscriber, err := args.Subscriber.Load(ctx, srv)
	if err != nil {
		return res, err
	}
	agents, err := agentRuntimes(ctx)
	if err != nil {
		return res, err
	}
	if err := agents.Notify(ctx, parent, subscriber, args.On); err != nil {
		return res, err
	}
	return agentSelfID(ctx, parent)
}

func (s agentSchema) stop(ctx context.Context, parent dagql.ObjectResult[*core.Agent], args struct {
	Kill bool `default:"false"`
}) (res dagql.Result[core.AgentID], _ error) {
	agents, err := agentRuntimes(ctx)
	if err != nil {
		return res, err
	}
	rt, err := agents.Require(ctx, parent)
	if err != nil {
		return res, err
	}
	// Somebody asked for this stop, which is what distinguishes it from the
	// one session teardown performs on every surviving entry — the terminal
	// telemetry record carries the difference (core.AgentStopReason).
	if err := rt.Stop(ctx, args.Kill, nil, core.AgentStopExplicit); err != nil {
		return res, err
	}
	return agentSelfID(ctx, parent)
}

func (s agentSchema) compact(ctx context.Context, parent dagql.ObjectResult[*core.Agent], _ struct{}) (res dagql.Result[core.AgentID], _ error) {
	agents, err := agentRuntimes(ctx)
	if err != nil {
		return res, err
	}
	rt, err := agents.RequireOwned(ctx, parent, "compaction")
	if err != nil {
		return res, err
	}
	if err := rt.Compact(ctx); err != nil {
		return res, err
	}
	return agentSelfID(ctx, parent)
}

func (s agentSchema) beginEdit(ctx context.Context, parent dagql.ObjectResult[*core.Agent], args struct {
	Token string
}) (dagql.ObjectResult[*core.LLM], error) {
	agents, err := agentRuntimes(ctx)
	if err != nil {
		return dagql.ObjectResult[*core.LLM]{}, err
	}
	rt, err := agents.RequireOwned(ctx, parent, "a conversation edit")
	if err != nil {
		return dagql.ObjectResult[*core.LLM]{}, err
	}
	return rt.BeginConversationEdit(ctx, args.Token)
}

func (s agentSchema) commitEdit(ctx context.Context, parent dagql.ObjectResult[*core.Agent], args struct {
	Token        string
	Conversation core.LLMID
}) (res dagql.Result[core.AgentID], _ error) {
	agents, err := agentRuntimes(ctx)
	if err != nil {
		return res, err
	}
	rt, err := agents.RequireOwned(ctx, parent, "a conversation edit")
	if err != nil {
		return res, err
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return res, err
	}
	conversation, err := args.Conversation.Load(ctx, srv)
	if err != nil {
		return res, err
	}
	conversation, err = core.WithLLMOwnerAgent(ctx, conversation, parent.Self().Handle)
	if err != nil {
		return res, err
	}
	if err := rt.CommitConversationEdit(ctx, args.Token, conversation); err != nil {
		return res, err
	}
	return agentSelfID(ctx, parent)
}

func (s agentSchema) abortEdit(ctx context.Context, parent dagql.ObjectResult[*core.Agent], args struct {
	Token string
}) (res dagql.Result[core.AgentID], _ error) {
	agents, err := agentRuntimes(ctx)
	if err != nil {
		return res, err
	}
	rt, err := agents.RequireOwned(ctx, parent, "a conversation edit")
	if err != nil {
		return res, err
	}
	rt.AbortConversationEdit(args.Token)
	return agentSelfID(ctx, parent)
}

// reseed swaps the receiver instance's committed conversation for the one
// given as an argument. Argument-shaped deliberately, unlike spawn: a
// runtime verb's receiver NAMES an instance and never redefines one — the
// invariant that makes telemetry-rebuilt handles safe to hold (design §10.2:
// the seed is read only at entry creation). The creation verb (LLM.spawn)
// reads the receiver as the seed because creation is the one moment a chain
// defines an entry; everything an already-created entry is told to do arrives
// as an argument.
func (s agentSchema) reseed(ctx context.Context, parent dagql.ObjectResult[*core.Agent], args struct {
	Conversation core.LLMID
}) (res dagql.Result[core.AgentID], _ error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return res, err
	}
	conversation, err := args.Conversation.Load(ctx, srv)
	if err != nil {
		return res, err
	}
	agents, err := agentRuntimes(ctx)
	if err != nil {
		return res, err
	}
	conversation, err = core.WithLLMOwnerAgent(ctx, conversation, parent.Self().Handle)
	if err != nil {
		return res, err
	}
	if err := agents.Reseed(ctx, parent, conversation); err != nil {
		return res, err
	}
	return agentSelfID(ctx, parent)
}
