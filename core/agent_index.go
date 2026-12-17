package core

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/google/uuid"

	"github.com/dagger/dagger/dagql"
)

// AgentIndex is the engine-wide index of live agent runtime entries by
// handle, shared by every session's AgentRuntimes registry. It is what lets a
// client of one session address an agent spawned in another: the handle is
// the capability (hack/designs/async-agents.md §3.3), so any client of the
// engine that holds it may reach the agent.
//
// The index never owns an entry. An agent still lives and dies with the
// session that spawned it: its registry registers each entry as it becomes
// visible, and unregisters all of them the moment session teardown closes
// the registry (closeControl), so a closed session's agents disappear from
// cross-session lookup rather than lingering as foreign tombstones.
//
// Lock ordering: a registry's mu may be held while taking the index's mu
// (register, unregister), never the reverse — lookup releases the index
// before touching the owning registry.
type AgentIndex struct {
	mu sync.Mutex
	// entries maps a handle to every registry's live entry for it. A minted
	// handle is unique, but a restore supplies one, so two sessions can both
	// hold an instance restored under the same handle.
	entries map[string][]*AgentRuntime
}

// NewAgentIndex returns an empty engine-wide agent index.
func NewAgentIndex() *AgentIndex {
	return &AgentIndex{entries: map[string][]*AgentRuntime{}}
}

func (idx *AgentIndex) register(rt *AgentRuntime) {
	if idx == nil {
		return
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if !slices.Contains(idx.entries[rt.key], rt) {
		idx.entries[rt.key] = append(idx.entries[rt.key], rt)
	}
}

func (idx *AgentIndex) unregister(rt *AgentRuntime) {
	if idx == nil {
		return
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()
	rest := slices.DeleteFunc(idx.entries[rt.key], func(other *AgentRuntime) bool {
		return other == rt
	})
	if len(rest) == 0 {
		delete(idx.entries, rt.key)
	} else {
		idx.entries[rt.key] = rest
	}
}

// lookup returns the live entry for handle held by a registry other than
// exclude, or nil if there is none. A handle live in more than one other
// session (restored into each) is ambiguous and refused.
func (idx *AgentIndex) lookup(handle string, exclude *AgentRuntimes) (*AgentRuntime, error) {
	if idx == nil {
		return nil, nil
	}
	idx.mu.Lock()
	var found []*AgentRuntime
	for _, rt := range idx.entries[handle] {
		if rt.ars != exclude {
			found = append(found, rt)
		}
	}
	idx.mu.Unlock()
	// Teardown unregisters right after closing the registry, so a lookup
	// can race it: drop entries whose owner is already closing.
	found = slices.DeleteFunc(found, func(rt *AgentRuntime) bool {
		return rt.ars.isClosing()
	})
	switch len(found) {
	case 0:
		return nil, nil
	case 1:
		return found[0], nil
	default:
		return nil, fmt.Errorf("agent handle %q is live in %d other sessions (a restore takes the handle into the restoring session), so it does not name one agent", handle, len(found))
	}
}

// lookupIncarnation returns the live entry for handle held by the registry
// with the given incarnation, or nil if that registry holds none or is gone.
func (idx *AgentIndex) lookupIncarnation(handle, incarnation string) *AgentRuntime {
	if idx == nil {
		return nil
	}
	idx.mu.Lock()
	var found *AgentRuntime
	for _, rt := range idx.entries[handle] {
		if rt.ars.incarnation == incarnation {
			found = rt
			break
		}
	}
	idx.mu.Unlock()
	if found == nil || found.ars.isClosing() {
		return nil
	}
	return found
}

func (ars *AgentRuntimes) isClosing() bool {
	ars.mu.Lock()
	defer ars.mu.Unlock()
	return ars.closing
}

// resolveIn finds the runtime entry for handle held by the registry with the
// given incarnation: this session's own table for an empty or own
// incarnation, otherwise the engine-wide index. A pinned value never
// resolves against a different registry that later took the same handle.
func (ars *AgentRuntimes) resolveIn(handle, incarnation string) (*AgentRuntime, bool) {
	if incarnation == "" || incarnation == ars.incarnation {
		ars.mu.Lock()
		rt, found := ars.entries[handle]
		ars.mu.Unlock()
		return rt, found
	}
	rt := ars.index.lookupIncarnation(handle, incarnation)
	return rt, rt != nil
}

// resolve finds the runtime entry for handle: in this session's own table
// first, then — if the registry shares an engine-wide index — in another
// session's. An own entry always wins, so a session that restored an
// instance addresses its own copy.
func (ars *AgentRuntimes) resolve(handle string) (*AgentRuntime, bool, error) {
	ars.mu.Lock()
	rt, found := ars.entries[handle]
	ars.mu.Unlock()
	if found {
		return rt, true, nil
	}
	rt, err := ars.index.lookup(handle, ars)
	if err != nil {
		return nil, false, err
	}
	return rt, rt != nil, nil
}

// Owns reports whether rt is an entry of this session's own registry, as
// opposed to one reached through the engine-wide index.
func (ars *AgentRuntimes) Owns(rt *AgentRuntime) bool {
	return rt != nil && rt.ars == ars
}

// ErrNoLiveAgent is the error for a handle that names no live agent in this
// session or, through the engine-wide index, any other.
func ErrNoLiveAgent(handle string) error {
	return fmt.Errorf("no live agent has handle %q: it was never spawned or restored, or the session that owned it has ended", handle)
}

// Lookup resolves a handle to a live runtime entry, in this session or any
// other sharing the engine-wide index. It fails if the handle names no live
// agent anywhere, or if the owning session is closing. This is the checked
// lookup behind Query.agent(handle:).
func (ars *AgentRuntimes) Lookup(handle string) (*AgentRuntime, error) {
	if handle == "" {
		return nil, fmt.Errorf("agent handle is empty")
	}
	rt, found, err := ars.resolve(handle)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, ErrNoLiveAgent(handle)
	}
	if rt.ars.isClosing() {
		return nil, fmt.Errorf("agent %q (%s) is no longer live: the session that owned it has ended", rt.name, handle)
	}
	return rt, nil
}

// LookupReference is the object form of a lookup Lookup already resolved: a
// seed-free Agent value pinned to the registry with the given incarnation
// (Agent.Incarnation), wherever it lives. The incarnation is part of the
// caller's selector, so a session that later finds the handle in a different
// registry gets a different value, never this cached one; the session
// resource keeps the value from being served to a session that never
// resolved it.
func (ars *AgentRuntimes) LookupReference(ctx context.Context, handle, incarnation string) (res dagql.ObjectResult[*Agent], _ error) {
	rt, found := ars.resolveIn(handle, incarnation)
	if !found {
		return res, ErrNoLiveAgent(handle)
	}
	if rt.ars.isClosing() {
		return res, fmt.Errorf("agent %q (%s) is no longer live: the session that owned it has ended", rt.name, handle)
	}
	return agentReferenceResult(ctx, "agent-lookup:"+incarnation+":"+handle, &Agent{
		Handle:      handle,
		Name:        rt.name,
		Incarnation: incarnation,
	})
}

// Incarnation is the incarnation of the registry that owns the entry.
func (rt *AgentRuntime) Incarnation() string {
	return rt.ars.incarnation
}

// RequireOwned is Require restricted to this session's own entries: for verbs
// whose inputs or results are session-bound values (conversations, edit
// reservations, subscriptions recorded in this session's control archive),
// which cannot safely cross into another session's runtime yet.
func (ars *AgentRuntimes) RequireOwned(ctx context.Context, agent dagql.ObjectResult[*Agent], what string) (*AgentRuntime, error) {
	rt, err := ars.Require(ctx, agent)
	if err != nil {
		return nil, err
	}
	if !ars.Owns(rt) {
		return nil, ErrForeignAgent(what)
	}
	return rt, nil
}

// ErrForeignAgent refuses an operation on an agent owned by another session
// that only works within the owning session.
func ErrForeignAgent(what string) error {
	return fmt.Errorf("%s of an agent owned by another session is not supported yet", what)
}

// Conversation returns the agent's live conversation as of its last committed
// step, for data-only reads (Agent.messages, transcript, lastReply,
// tokenUsage). Unlike Agent.snapshot, it works for an agent owned by another
// session: callers read only the plain message data off the returned LLM
// (use ConversationDigest for cache keys) and never hand the value itself,
// which is bound to the owner's session resources (workspace, tool objects,
// secrets, sockets), across.
//
// An agent value with no runtime entry projects its seed, the conversation
// it would start from, as snapshot does; a value from the checked lookup
// whose owning session has ended names no live agent and fails.
func (ars *AgentRuntimes) Conversation(ctx context.Context, agent dagql.ObjectResult[*Agent]) (dagql.ObjectResult[*LLM], error) {
	readCtx, release := conversationReadScope(ctx)
	defer release()
	return ars.conversation(readCtx, agent)
}

// ConversationDigest reads the digest while the row is held. Unlike message
// data, the call frame can disappear as soon as the observer releases it.
func (ars *AgentRuntimes) ConversationDigest(ctx context.Context, agent dagql.ObjectResult[*Agent]) (string, error) {
	readCtx, release := conversationReadScope(ctx)
	defer release()
	snapshot, err := ars.conversation(readCtx, agent)
	if err != nil {
		return "", err
	}
	dgst, err := snapshot.RecipeDigest(readCtx)
	if err != nil {
		return "", fmt.Errorf("agent %q conversation digest: %w", agent.Self().Name, err)
	}
	return dgst.String(), nil
}

// A reader may have its own runtime with the same handle and work sequence.
// Never borrow the observed runtime's step scope for a data-only read.
func conversationReadScope(ctx context.Context) (context.Context, func()) {
	scope := "agent-read/" + uuid.NewString()
	return dagql.WithOwnerScope(ctx, scope), func() { releaseOwnerScope(ctx, scope) }
}

func (ars *AgentRuntimes) conversation(ctx context.Context, agent dagql.ObjectResult[*Agent]) (res dagql.ObjectResult[*LLM], _ error) {
	rt, found, err := ars.Get(ctx, agent)
	if err != nil {
		return res, err
	}
	if !found {
		if agent.Self().Incarnation != "" {
			return res, ErrNoLiveAgent(agent.Self().Handle)
		}
		if agent.Self().Seed.Self() != nil {
			return agent.Self().Seed, nil
		}
		return res, fmt.Errorf("agent %q has no runtime entry in this session", agent.Self().Handle)
	}
	snapshot, err := rt.ComposedSnapshot(ctx)
	if err != nil {
		return res, err
	}
	if snapshot.Self() == nil {
		return res, fmt.Errorf("agent %q has no committed conversation", rt.name)
	}
	return snapshot, nil
}

// Resume resumes an entry's mailbox (see AgentRuntime.Resume), launching any
// relaunched loop in the owning session's context.
func (ars *AgentRuntimes) Resume(ctx context.Context, rt *AgentRuntime) error {
	return rt.Resume(ars.launchContext(ctx, rt))
}

// launchContext is the context a loop of rt is launched from on behalf of a
// caller in this session. A loop runs in its owning session: it detaches from
// the request that started it but keeps that request's query, dagql server
// and client scope, so a caller in another session must not lend its own.
// For a foreign entry it is the owner's spawn context instead, retained by
// the entry when it was created.
func (ars *AgentRuntimes) launchContext(ctx context.Context, rt *AgentRuntime) context.Context {
	if ars.Owns(rt) || rt.home == nil {
		return ctx
	}
	return rt.home
}
