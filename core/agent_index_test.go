package core

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/stretchr/testify/require"
)

// crossSessionHarness stands in for two (or more) engine sessions: each has
// its own AgentRuntimes registry and its own client scope, and all of them
// share one engine-wide AgentIndex.
type crossSessionHarness struct {
	t     *testing.T
	index *AgentIndex

	mu     sync.Mutex
	leases map[string][]*engine.ClientLifecycleLease
}

func newCrossSessionHarness(t *testing.T) *crossSessionHarness {
	return &crossSessionHarness{t: t, index: NewAgentIndex(), leases: map[string][]*engine.ClientLifecycleLease{}}
}

func (h *crossSessionHarness) newLease(session string, kind engine.ClientLeaseKind, owner string) *engine.ClientLifecycleLease {
	lease := engine.NewClientLifecycleLease(kind, owner, nil, func(kind engine.ClientLeaseKind, owner string) (*engine.ClientLifecycleLease, error) {
		return h.newLease(session, kind, owner), nil
	})
	h.mu.Lock()
	h.leases[session] = append(h.leases[session], lease)
	h.mu.Unlock()
	return lease
}

// held counts the session's held leases of a kind: which session's client
// scope a loop was launched under.
func (h *crossSessionHarness) held(session string, kind engine.ClientLeaseKind) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	count := 0
	for _, lease := range h.leases[session] {
		if lease.Kind() == kind && lease.Held() {
			count++
		}
	}
	return count
}

// session returns a request context scoped to the named session's client,
// and that session's registry.
func (h *crossSessionHarness) session(name string) (context.Context, *AgentRuntimes) {
	h.t.Helper()
	request := h.newLease(name, engine.ClientLeaseRequest, "request")
	h.t.Cleanup(request.Release)
	scope, err := engine.NewClientScope(&engine.ClientMetadata{ClientID: name + "-client", SessionID: name}, request)
	require.NoError(h.t, err)
	ctx, err := engine.ContextWithClientScope(h.t.Context(), scope)
	require.NoError(h.t, err)
	ars := NewAgentRuntimesWithIndex(h.index)
	h.t.Cleanup(func() { require.NoError(h.t, ars.KillAll(context.Background(), nil)) })
	return ctx, ars
}

// spawn creates an idle entry in the session's registry. It is parked
// (paused) so a loop started for it never needs a model or engine query.
func (h *crossSessionHarness) spawn(ctx context.Context, ars *AgentRuntimes, handle, name string) (*AgentRuntime, dagql.ObjectResult[*Agent]) {
	h.t.Helper()
	agent, ok := AgentFromContext(testAgentContext(h.t, ctx, handle, name))
	require.True(h.t, ok)
	rt, err := ars.Create(ctx, agent, AgentStatePaused, "", false, "")
	require.NoError(h.t, err)
	return rt, agent
}

// testAgentValue builds a seed-free agent value, pinned to a registry
// incarnation when one is given.
func testAgentValue(t *testing.T, agent *Agent) dagql.ObjectResult[*Agent] {
	t.Helper()
	srv, err := dagql.NewServer(context.Background(), &Query{})
	require.NoError(t, err)
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*Agent]{Typed: &Agent{}}))
	res, err := dagql.NewObjectResultForCall(agent, srv, &dagql.ResultCall{
		Kind:        dagql.ResultCallKindSynthetic,
		SyntheticOp: "test_agent",
		Type:        dagql.NewResultCallType(agent.Type()),
	})
	require.NoError(t, err)
	return res
}

// pinnedRef is the value a caller holds after the checked lookup
// (Query.agent): the handle, pinned to the registry the lookup resolved.
func pinnedRef(t *testing.T, rt *AgentRuntime) dagql.ObjectResult[*Agent] {
	t.Helper()
	return testAgentValue(t, &Agent{Handle: rt.key, Name: rt.name, Incarnation: rt.Incarnation()})
}

// handleOnly is an unpinned value naming only the handle, like a pure
// LLM.agent(handle:) reconstruction: it addresses only the holder's session.
func handleOnly(t *testing.T, handle, name string) dagql.ObjectResult[*Agent] {
	t.Helper()
	return testAgentValue(t, &Agent{Handle: handle, Name: name})
}

func TestAgentCrossSessionLookup(t *testing.T) {
	h := newCrossSessionHarness(t)
	ctxA, arsA := h.session("session-a")
	_, arsB := h.session("session-b")
	rtA, _ := h.spawn(ctxA, arsA, "worker-handle", "worker")

	// The owner resolves its own entry.
	rt, err := arsA.Lookup("worker-handle")
	require.NoError(t, err)
	require.Same(t, rtA, rt)
	require.True(t, arsA.Owns(rt))

	// Another session reaches the same entry through the index.
	rt, err = arsB.Lookup("worker-handle")
	require.NoError(t, err)
	require.Same(t, rtA, rt)
	require.False(t, arsB.Owns(rt))
	ref := pinnedRef(t, rt)
	rt, found, err := arsB.Get(t.Context(), ref)
	require.NoError(t, err)
	require.True(t, found)
	require.Same(t, rtA, rt)
	rt, err = arsB.Require(t.Context(), ref)
	require.NoError(t, err)
	require.Same(t, rtA, rt)
	require.Equal(t, AgentStatePaused, rt.State())

	// An unpinned value (LLM.agent's pure reconstruction) stays
	// session-local: only the checked lookup reaches across.
	_, found, err = arsB.Get(t.Context(), handleOnly(t, "worker-handle", "worker"))
	require.NoError(t, err)
	require.False(t, found)

	// A registry without the shared index stays session-local.
	isolated := NewAgentRuntimes()
	_, err = isolated.Lookup("worker-handle")
	require.ErrorContains(t, err, "no live agent")
	_, found, err = isolated.Get(t.Context(), ref)
	require.NoError(t, err)
	require.False(t, found)
}

func TestAgentCrossSessionLookupUnknown(t *testing.T) {
	h := newCrossSessionHarness(t)
	_, arsB := h.session("session-b")

	_, err := arsB.Lookup("bogus-handle")
	require.ErrorContains(t, err, `no live agent has handle "bogus-handle"`)
	_, err = arsB.Lookup("")
	require.Error(t, err)
	_, err = arsB.Require(t.Context(), handleOnly(t, "bogus-handle", "bogus"))
	require.ErrorContains(t, err, "no runtime in this session")
}

func TestAgentCrossSessionLookupAfterOwnerKillAll(t *testing.T) {
	h := newCrossSessionHarness(t)
	ctxA, arsA := h.session("session-a")
	_, arsB := h.session("session-b")
	h.spawn(ctxA, arsA, "worker-handle", "worker")
	rt, err := arsB.Lookup("worker-handle")
	require.NoError(t, err)
	ref := pinnedRef(t, rt)
	msg, err := arsB.Send(t.Context(), ref, "before the owner ends", "")
	require.NoError(t, err)

	require.NoError(t, arsA.KillAll(t.Context(), nil))

	_, err = arsB.Lookup("worker-handle")
	require.ErrorContains(t, err, "the session that owned it has ended")
	_, found, err := arsB.Get(t.Context(), ref)
	require.NoError(t, err)
	require.False(t, found, "a closed session's agents disappear from cross-session lookup")
	_, err = arsB.Send(t.Context(), ref, "hello?", "")
	require.ErrorContains(t, err, "no live runtime: the session that owned it has ended")
	_, err = arsB.MessageRef(t.Context(), msg)
	require.ErrorContains(t, err, "no live runtime")
	require.Empty(t, h.index.entries, "teardown unregisters every entry")

	// The owner itself still holds its tombstone.
	_, err = arsA.Lookup("worker-handle")
	require.ErrorContains(t, err, "the session that owned it has ended")
}

func TestAgentCrossSessionSendLandsInOwner(t *testing.T) {
	h := newCrossSessionHarness(t)
	ctxA, arsA := h.session("session-a")
	ctxB, arsB := h.session("session-b")
	rtA, _ := h.spawn(ctxA, arsA, "worker-handle", "worker")
	ref := pinnedRef(t, rtA)

	msg, err := arsB.Send(ctxB, ref, "from another session", "")
	require.NoError(t, err)
	require.Equal(t, "worker-handle", msg.AgentHandle)
	require.Equal(t, rtA.Incarnation(), msg.Incarnation)

	rtA.mu.Lock()
	mailbox := slices.Clone(rtA.mailbox)
	rec := rtA.messages[msg.Ref]
	started := rtA.started
	rtA.mu.Unlock()
	require.Equal(t, []string{msg.Ref}, mailbox, "the message is enqueued in the owner's runtime")
	require.NotNil(t, rec)
	require.Equal(t, AgentMessageQueued, rec.deliveryHint, "a paused agent queues the message")
	require.Equal(t, LLMMessageOriginUser, rec.origin.Kind)
	require.True(t, started, "signal-with-start launches the owner's loop")

	// The loop runs in the owning session: its client scope is cloned from
	// A's, never from the sender's.
	require.Eventually(t, func() bool { return h.held("session-a", engine.ClientLeaseAgent) == 1 }, time.Second, time.Millisecond)
	require.Zero(t, h.held("session-b", engine.ClientLeaseAgent), "the sender's session must not own the loop")

	// The message handle resolves from the sender's session too.
	looked, err := arsB.LookupMessage(t.Context(), ref, msg.Ref)
	require.NoError(t, err)
	require.Equal(t, msg.Ref, looked.Ref)
	shortRef, err := arsB.MessageRef(t.Context(), msg)
	require.NoError(t, err)
	require.Equal(t, msg.Ref, shortRef)

	// Imperative verbs act on the owner's runtime.
	rt, err := arsB.Require(t.Context(), ref)
	require.NoError(t, err)
	require.NoError(t, rt.Stop(t.Context(), true, nil, AgentStopExplicit))
	require.Equal(t, AgentStateStopped, rtA.State())
	require.Eventually(t, func() bool { return h.held("session-a", engine.ClientLeaseAgent) == 0 }, time.Second, time.Millisecond)

	// Resuming from the other session relaunches in the owner's session too.
	// Give the relaunched loop an empty conversation so it simply idles.
	srv := newCoreDagqlServerForTest(t, &Query{})
	srv.InstallObject(dagql.NewClass[*LLM](srv))
	empty, err := dagql.NewObjectResultForCall(&LLM{}, srv, &dagql.ResultCall{
		Kind: dagql.ResultCallKindSynthetic, SyntheticOp: "empty",
		Type: dagql.NewResultCallType((&LLM{}).Type()),
	})
	require.NoError(t, err)
	rtA.mu.Lock()
	rtA.last = empty
	rtA.mu.Unlock()
	require.NoError(t, arsB.Resume(ctxB, rt))
	require.Eventually(t, func() bool { return h.held("session-a", engine.ClientLeaseAgent) == 1 }, time.Second, time.Millisecond)
	require.Zero(t, h.held("session-b", engine.ClientLeaseAgent))
}

func TestAgentCrossSessionRefusals(t *testing.T) {
	h := newCrossSessionHarness(t)
	ctxA, arsA := h.session("session-a")
	ctxB, arsB := h.session("session-b")
	rtA, _ := h.spawn(ctxA, arsA, "worker-handle", "worker")
	_, supervisor := h.spawn(ctxB, arsB, "supervisor-handle", "supervisor")
	ref := pinnedRef(t, rtA)

	_, err := arsB.RequireOwned(t.Context(), ref, "snapshot")
	require.ErrorContains(t, err, "snapshot of an agent owned by another session is not supported yet")
	_, err = arsA.RequireOwned(t.Context(), ref, "snapshot")
	require.NoError(t, err, "the owner is not refused")
	err = arsB.Reseed(t.Context(), ref, dagql.ObjectResult[*LLM]{})
	require.ErrorContains(t, err, "not supported yet")

	// A subscription whose endpoints live in different sessions is refused
	// in both directions.
	err = arsB.Notify(t.Context(), ref, supervisor, []AgentState{AgentStateIdle})
	require.ErrorContains(t, err, "not supported yet")
	err = arsB.Notify(t.Context(), supervisor, ref, []AgentState{AgentStateIdle})
	require.ErrorContains(t, err, "not supported yet")
}

// testConversation builds a committed conversation holding the given
// messages, to stand in for what an entry's loop stepped to.
func testConversation(t *testing.T, msgs ...*LLMMessage) dagql.ObjectResult[*LLM] {
	t.Helper()
	srv := newCoreDagqlServerForTest(t, &Query{})
	srv.InstallObject(dagql.NewClass[*LLM](srv))
	llm := &LLM{Messages: msgs}
	res, err := dagql.NewObjectResultForCall(llm, srv, &dagql.ResultCall{
		Kind: dagql.ResultCallKindSynthetic, SyntheticOp: "conversation",
		Type: dagql.NewResultCallType(llm.Type()),
	})
	require.NoError(t, err)
	return res
}

func textMessage(role LLMMessageRole, text string) *LLMMessage {
	return &LLMMessage{Role: role, Content: []*LLMContentBlock{{Kind: LLMContentText, Text: text}}}
}

// The conversation's data is readable across sessions, unlike the snapshot
// value itself: Conversation resolves the owner's committed conversation.
func TestAgentCrossSessionConversation(t *testing.T) {
	h := newCrossSessionHarness(t)
	ctxA, arsA := h.session("session-a")
	_, arsB := h.session("session-b")
	rtA, own := h.spawn(ctxA, arsA, "worker-handle", "worker")
	committed := testConversation(t,
		textMessage(LLMMessageRoleUser, "what is the answer?"),
		textMessage(LLMMessageRoleAssistant, "forty-two"))
	rtA.mu.Lock()
	rtA.last = committed
	rtA.mu.Unlock()
	ref := pinnedRef(t, rtA)

	// The owner and another session read the same committed conversation.
	for name, read := range map[string]func() (dagql.ObjectResult[*LLM], error){
		"owner":   func() (dagql.ObjectResult[*LLM], error) { return arsA.Conversation(t.Context(), own) },
		"foreign": func() (dagql.ObjectResult[*LLM], error) { return arsB.Conversation(t.Context(), ref) },
	} {
		res, err := read()
		require.NoError(t, err, name)
		llm := res.Self()
		require.Same(t, committed.Self(), llm, name)
		require.Contains(t, llm.Transcript(false), "[Assistant]: forty-two", name)
		reply, ok := llm.LastReply()
		require.True(t, ok, name)
		require.Equal(t, "forty-two", reply, name)
	}
	// ...while the snapshot value itself stays with its owner.
	_, err := arsB.RequireOwned(t.Context(), ref, "snapshot")
	require.ErrorContains(t, err, "not supported yet")

	// A later step is visible on the next read: nothing is cached.
	stepped := testConversation(t,
		textMessage(LLMMessageRoleUser, "what is the answer?"),
		textMessage(LLMMessageRoleAssistant, "forty-two"),
		textMessage(LLMMessageRoleUser, "are you sure?"),
		textMessage(LLMMessageRoleAssistant, "quite"))
	rtA.mu.Lock()
	rtA.last = stepped
	rtA.mu.Unlock()
	llm, err := arsB.Conversation(t.Context(), ref)
	require.NoError(t, err)
	require.Len(t, llm.Self().Messages, 4)

	// An entry still composing its initial conversation is not read.
	rtA.mu.Lock()
	rtA.composing = true
	rtA.mu.Unlock()
	_, err = arsB.Conversation(t.Context(), ref)
	require.ErrorContains(t, err, "still composing")
	rtA.mu.Lock()
	rtA.composing = false
	rtA.mu.Unlock()

	// An unpinned value stays session-local: without an entry here it
	// projects its own seed, or fails when it carries none.
	_, err = arsB.Conversation(t.Context(), handleOnly(t, "worker-handle", "worker"))
	require.ErrorContains(t, err, "no runtime entry in this session")
	seed := testConversation(t, textMessage(LLMMessageRoleUser, "never started"))
	llm, err = arsB.Conversation(t.Context(), testAgentValue(t, &Agent{Handle: "unstarted-handle", Name: "unstarted", Seed: seed}))
	require.NoError(t, err)
	require.Same(t, seed.Self(), llm.Self(), "a never-started agent's conversation is its seed")

	// Once the owner ends, the held reference names no live agent.
	require.NoError(t, arsA.KillAll(t.Context(), nil))
	_, err = arsB.Conversation(t.Context(), ref)
	require.ErrorContains(t, err, `no live agent has handle "worker-handle"`)
}

func TestAgentCrossSessionAmbiguousRestore(t *testing.T) {
	h := newCrossSessionHarness(t)
	ctxA, arsA := h.session("session-a")
	ctxC, arsC := h.session("session-c")
	_, arsB := h.session("session-b")
	rtA, _ := h.spawn(ctxA, arsA, "restored-handle", "worker")
	rtC, _ := h.spawn(ctxC, arsC, "restored-handle", "worker")

	// Each holder addresses its own copy.
	rt, err := arsA.Lookup("restored-handle")
	require.NoError(t, err)
	require.Same(t, rtA, rt)
	rt, err = arsC.Lookup("restored-handle")
	require.NoError(t, err)
	require.Same(t, rtC, rt)

	// A third session cannot tell which one it means.
	_, err = arsB.Lookup("restored-handle")
	require.ErrorContains(t, err, "is live in 2 other sessions")

	// Once one holder ends, the handle names one agent again.
	require.NoError(t, arsC.KillAll(t.Context(), nil))
	rt, err = arsB.Lookup("restored-handle")
	require.NoError(t, err)
	require.Same(t, rtA, rt)
}

// A value from the checked lookup is pinned to the runtime it resolved: when
// that runtime's session ends and another session restores the same handle,
// the held agent and message references name no live agent rather than
// silently attaching to the restored runtime, whose records are unrelated.
func TestAgentCrossSessionPinnedAcrossRestore(t *testing.T) {
	h := newCrossSessionHarness(t)
	ctxA, arsA := h.session("session-a")
	ctxB, arsB := h.session("session-b")
	ctxC, arsC := h.session("session-c")
	rtA, _ := h.spawn(ctxA, arsA, "worker-handle", "worker")
	ref := pinnedRef(t, rtA)
	held, err := arsB.Send(ctxB, ref, "question for the original", "")
	require.NoError(t, err)

	require.NoError(t, arsA.KillAll(t.Context(), nil))
	rtC, restored := h.spawn(ctxC, arsC, "worker-handle", "worker")
	unrelated, err := arsC.Send(ctxC, restored, "an unrelated message", "")
	require.NoError(t, err)
	require.Equal(t, held.Ref, unrelated.Ref, "the restored runtime reuses the ref")

	_, found, err := arsB.Get(t.Context(), ref)
	require.NoError(t, err)
	require.False(t, found, "the held reference does not attach to the restored runtime")
	_, err = arsB.LookupMessage(t.Context(), ref, held.Ref)
	require.ErrorContains(t, err, "no live runtime")
	_, err = arsB.MessageRef(t.Context(), held)
	require.ErrorContains(t, err, "no live runtime")
	_, err = arsB.Send(ctxB, ref, "still there?", "")
	require.ErrorContains(t, err, "no live runtime")
	// Nor does it read the restored runtime's conversation.
	rtC.mu.Lock()
	rtC.last = testConversation(t, textMessage(LLMMessageRoleUser, "an unrelated conversation"))
	rtC.mu.Unlock()
	_, err = arsB.Conversation(t.Context(), ref)
	require.ErrorContains(t, err, "no live agent")

	// A fresh lookup finds the restored instance, pinned anew.
	rt, err := arsB.Lookup("worker-handle")
	require.NoError(t, err)
	require.Same(t, rtC, rt)
	require.NotEqual(t, rtA.Incarnation(), rt.Incarnation())
}
