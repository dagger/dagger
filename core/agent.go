package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dagger/dagger/engine/agentcontrol"
	"github.com/google/uuid"

	"github.com/vektah/gqlparser/v2/ast"
	"go.opentelemetry.io/otel/codes"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"go.opentelemetry.io/otel/trace"
)

// Agent is a conversation loop packaged as an addressable, long-lived entity
// within the session (hack/designs/async-agents.md §3).
//
// An Agent is a spawned instance, not a derivable value: LLM.spawn mints a
// unique runtime handle before composing its conversation. Spawn's public ID
// retains the finalized seed through LLM.agent(handle:, name:). References
// injected into the conversation use Query.__agentReference(handle:) without a
// seed, avoiding an ID cycle when the conversation refers to its owning agent.
// Runtime state, including the fixed initial seed, lives in the session's
// AgentRuntimes table and is addressed only by handle.
type Agent struct {
	// Seed is the conversation the agent's evaluation loop starts from,
	// including its tools, workspace, and message history.
	Seed dagql.ObjectResult[*LLM]

	// Handle is the unique identity minted by the spawn that created
	// this agent, and the agent's runtime registry key: every spawn yields
	// a fresh entry, and a stopped instance's tombstone can never be
	// collided with by a later spawn of the same composition.
	//
	// Identity is the handle and nothing else — deliberately NOT the value's
	// content digest, which would make addressing depend on the seed
	// re-deriving byte-identically. It does not: a handle rebuilt from
	// telemetry is the RECIPE form, so using it re-executes the chain, and
	// a per-session or non-replayable leaf anywhere in the composition
	// (Query.currentWorkspace being the one every real agent carries)
	// mints a fresh value on every evaluation. Keyed on the digest, such a
	// handle missed the registry and — since Get never creates and
	// IDLE-with-seed-snapshot is the honest projection of a never-started
	// agent — looked healthy while addressing nothing, then spawned a
	// second loop from the seed on the first send.
	Handle string

	// Name is a display label — telemetry and error messages — with no
	// identity role: uniqueness comes from Handle, never from the
	// caller's choice of name.
	Name string

	// Incarnation pins the value to one session's runtime registry: set
	// only by the checked lookup (Query.agent), which may resolve another
	// session's agent. Such a value addresses that registry's entry and
	// nothing else — when the owning session ends, it names no live agent,
	// even if another session later restores the same handle. Empty (every
	// other value) addresses this session's own entry for the handle.
	Incarnation string
}

func (*Agent) Type() *ast.Type {
	return &ast.Type{
		NamedType: "Agent",
		NonNull:   true,
	}
}

func (*Agent) TypeDescription() string {
	return "EXPERIMENTAL: Agent APIs are likely to change.\n\n" +
		"A conversation loop running as an addressable, long-lived entity within the session. " +
		"The conversation itself remains observable at any time as an immutable LLM value."
}

func (a *Agent) Clone() *Agent {
	cp := *a
	return &cp
}

// AgentReference returns a seed-free reference to an existing runtime in the
// current session. Its recipe contains only the handle, so conversations can
// refer to their owning agent without a conversation/agent ID cycle.
func AgentReference(ctx context.Context, handle string) (dagql.ObjectResult[*Agent], error) {
	var result dagql.ObjectResult[*Agent]
	srv, err := CurrentDagqlServer(ctx)
	if err != nil {
		return result, err
	}
	err = srv.Select(ctx, srv.Root(), &result, dagql.Selector{
		Field: "__agentReference",
		Args:  []dagql.NamedInput{{Name: "handle", Value: dagql.String(handle)}},
	})
	return result, err
}

// WithLLMOwnerAgent records conversation ownership as a handle-only selector.
func WithLLMOwnerAgent(ctx context.Context, llm dagql.ObjectResult[*LLM], handle string) (dagql.ObjectResult[*LLM], error) {
	if llm.Self().OwnerAgentHandle == handle {
		return llm, nil
	}
	srv, err := CurrentDagqlServer(ctx)
	if err != nil {
		return llm, err
	}
	err = srv.Select(ctx, llm, &llm, dagql.Selector{
		Field: "__withOwnerAgent",
		Args:  []dagql.NamedInput{{Name: "handle", Value: dagql.String(handle)}},
	})
	return llm, err
}

// Reference resolves only the current session's runtime table. The runtime
// incarnation is cache eligibility metadata, never a selector input or recipe
// dependency: replay under another session resolves that session's runtime.
func (ars *AgentRuntimes) Reference(ctx context.Context, handle string) (dagql.ObjectResult[*Agent], error) {
	var result dagql.ObjectResult[*Agent]
	ars.mu.Lock()
	rt, found := ars.entries[handle]
	ars.mu.Unlock()
	if !found {
		return result, fmt.Errorf("agent handle %q has no runtime entry in this session: spawn or restore it first", handle)
	}
	return agentReferenceResult(ctx, "agent-reference:"+ars.incarnation+":"+handle, &Agent{Handle: handle, Name: rt.name})
}

// agentReferenceResult builds a seed-free Agent value for the current call,
// cache-eligible only in sessions that bound the given resource: the runtime
// it was resolved against.
func agentReferenceResult(ctx context.Context, resource string, agent *Agent) (dagql.ObjectResult[*Agent], error) {
	var result dagql.ObjectResult[*Agent]
	srv, err := CurrentDagqlServer(ctx)
	if err != nil {
		return result, err
	}
	result, err = dagql.NewObjectResultForCurrentCall(ctx, srv, agent)
	if err != nil {
		return result, err
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return result, err
	}
	md, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return result, err
	}
	handleResource := dagql.SessionResourceHandle(resource)
	if err := cache.BindSessionResource(ctx, md.SessionID, md.ClientID, handleResource, true); err != nil {
		return result, err
	}
	return result.WithSessionResourceHandle(ctx, handleResource)
}

// AgentState is the computed lifecycle state of an agent's runtime entry.
// It is always a projection of the entry's facts, never stored
// (hack/designs/async-agents.md §3.4).
type AgentState string

var AgentStates = dagql.NewEnum[AgentState]()

var (
	AgentStateIdle = AgentStates.Register("IDLE",
		"Mailbox empty, turn complete; blocked in receive.")
	AgentStateRunning = AgentStates.Register("RUNNING",
		"A model request or tool evaluation is in flight.")
	AgentStateWaitingInput = AgentStates.Register("WAITING_INPUT",
		"Blocked on input from the user.")
	AgentStatePaused = AgentStates.Register("PAUSED",
		"Mailbox accepting but not draining, until resume.")
	AgentStateStopped = AgentStates.Register("STOPPED",
		"Runtime released; snapshot remains readable.")
	AgentStateFailed = AgentStates.Register("FAILED",
		"The loop failed; snapshot holds the completed prefix. Resume retries.")
)

func (state AgentState) Type() *ast.Type {
	return &ast.Type{
		NamedType: "AgentState",
		NonNull:   true,
	}
}

func (state AgentState) TypeDescription() string {
	return "EXPERIMENTAL: Agent APIs are likely to change.\n\n" +
		"Computed lifecycle state of an agent."
}

func (state AgentState) Decoder() dagql.InputDecoder {
	return AgentStates
}

func (state AgentState) ToLiteral() call.Literal {
	return AgentStates.Literal(state)
}

// AgentStopReason distinguishes a stop somebody asked for from the stop the
// session's own teardown performs. It is a fact on the runtime entry, read by
// the state publisher and carried on the terminal record — never part of the
// projection, which knows only STOPPED.
//
// It exists because those two stops are indistinguishable otherwise, and a
// client restoring a trace has to tell them apart: session close stops every
// agent it holds (KillAll), so without a reason a cleanly closed session
// publishes a trace in which every agent looks deliberately dismissed —
// restore them all and every dismissal is reversed, restore none and a normal
// exit restores nothing at all.
type AgentStopReason string

const (
	// AgentStopExplicit is a stop somebody asked for: the stop verb, whoever
	// called it. A client restores such an agent in STOPPED state; a later
	// message may restart it from its preserved snapshot.
	AgentStopExplicit AgentStopReason = "EXPLICIT"

	// AgentStopSession is the stop session teardown performs on every
	// surviving entry. It says nothing about what the user wanted, so a
	// client restores the state the agent held BEFORE it.
	AgentStopSession AgentStopReason = "SESSION"
)

// AgentMessage is the handle returned by Agent.send: it identifies one
// permanent message record in an agent's runtime entry. The handle carries
// identity only; delivery and reply evidence stay on the runtime record and
// are read through it, so a pending native delivery can be finalized after
// send returns without freezing a prediction into the DagQL value. Reply
// correlation rides this handle — response returns the final reply of whichever
// turn consumed the message (hack/designs/async-agents.md §3.2), which under
// multiple senders is the only non-racy way to pair a reply with a message.
type AgentMessage struct {
	// AgentHandle is the agent runtime handle whose entry holds the message
	// record.
	AgentHandle string
	// AgentName is the agent's display name, carried for error messages.
	AgentName string
	// Ref identifies the message record within the entry: its short ref
	// ("#3"), the deterministic enqueue ordinal the attribution header shows
	// and a reply's replyTo names. It is the message's only public
	// identifier — the pinned chain is …agent(handle:)!message(ref:).
	Ref string
	// Incarnation is the registry incarnation whose entry holds the record,
	// so a message handle held in another session never resolves against a
	// different runtime that later took the same agent handle.
	Incarnation string
}

func (*AgentMessage) Type() *ast.Type {
	return &ast.Type{
		NamedType: "AgentMessage",
		NonNull:   true,
	}
}

func (*AgentMessage) TypeDescription() string {
	return "EXPERIMENTAL: Agent APIs are likely to change.\n\n" +
		"A message delivered to an agent's mailbox."
}

func (m *AgentMessage) Clone() *AgentMessage {
	cp := *m
	return &cp
}

// AgentMessageDelivery is conclusive delivery evidence for a message: how it
// landed in the agent's evaluation. It is finalized once and immutable after.
// A handle read may block while the permanent runtime record is still waiting
// for provider or native-harness evidence.
type AgentMessageDelivery string

var AgentMessageDeliveries = dagql.NewEnum[AgentMessageDelivery]()

var (
	AgentMessageStarted = AgentMessageDeliveries.Register("STARTED",
		"The message opened a new turn: the agent was idle or newly started.")
	AgentMessageSteered = AgentMessageDeliveries.Register("STEERED",
		"The message was absorbed into the in-flight turn at a step boundary, steering it.")
	// AgentMessageQueued is the evidence of a mailbox that accepts without
	// draining: the agent is paused (or a FAILED tombstone awaiting a
	// retry), so nothing consumes the message until a resume.
	AgentMessageQueued = AgentMessageDeliveries.Register("QUEUED",
		"The message is queued: the agent is paused or failed, and a resume will drain it.")
	// AgentMessageExpired is the conclusive negative evidence of a passive
	// send: the message never entered the model's context, because the
	// agent was not mid-turn when it arrived, or because the turn ended
	// (settled, paused, was interrupted, stopped, or failed) before taking
	// another model step.
	AgentMessageExpired = AgentMessageDeliveries.RegisterView("EXPIRED", AfterVersion(AgentNoWakeSendVersion),
		"The passive message was not delivered: the agent had no turn in flight, or the turn ended before its next model step.")
)

// AgentNoWakeSendVersion is the first API view with passive (no-wake) sends:
// the Agent.send(passive:) argument and the EXPIRED delivery only they produce.
const AgentNoWakeSendVersion = "v1.0.0-beta.34"

// errAgentMessageExpired is the error a passive message that expired resolves
// with: its response reports that it was never delivered.
var errAgentMessageExpired = errors.New("passive message expired undelivered")

func (delivery AgentMessageDelivery) Type() *ast.Type {
	return &ast.Type{
		NamedType: "AgentMessageDelivery",
		NonNull:   true,
	}
}

func (delivery AgentMessageDelivery) TypeDescription() string {
	return "EXPERIMENTAL: Agent APIs are likely to change.\n\n" +
		"How a message landed in an agent's evaluation."
}

func (delivery AgentMessageDelivery) Decoder() dagql.InputDecoder {
	return AgentMessageDeliveries
}

func (delivery AgentMessageDelivery) ToLiteral() call.Literal {
	return AgentMessageDeliveries.Literal(delivery)
}

// agentMessageRecord is the runtime side of an AgentMessage handle: one
// permanent entry in the runtime's message table, guarded by the entry mutex.
// Records are never deleted, so delivery and await stay idempotent for the rest
// of the session: canceled readers can retry and concurrent readers share the
// same immutable evidence and result.
type agentMessageRecord struct {
	// text can change under rt.mu only until the mailbox pop. The drain
	// then reads it without the lock, including for content-bearing sends.
	text string
	// content holds only the immutable, resolved blocks supplied separately
	// from text. The drain prepends the final text for withContent.
	content []*LLMContentBlock
	// origin is the message's resolved provenance — who sent it and what it
	// answers (hack/designs/agent-messaging.md §4.1). Resolved once at the
	// central enqueue path; drainMailbox records it on the withPrompt
	// selector for every non-trivial case.
	origin *LLMMessageOrigin
	// sender is the runtime key of the agent that sent the message, or empty
	// for a user or a non-agent caller. Used to check edits and identify
	// self-sends, but deliberately not persisted on the chain.
	sender string
	// seq is the record's 1-based enqueue ordinal within this runtime entry.
	// It IS the message's ref ("#3"): the deterministic, model-facing
	// correlation token and the record's key. Minted entropy cannot serve
	// there — replay recordings compare wire text byte for byte.
	seq uint64
	// deliveryHint preserves the provider-backed loop's enqueue-boundary
	// classification until its existing drain boundary conclusively confirms
	// that the message joined the promised turn. It is not exposed as evidence.
	deliveryHint AgentMessageDelivery
	// passive marks a no-wake send: it never opens, resumes, or extends a
	// turn. It is drained only into a model step the loop takes anyway
	// (pending tool results, or a wake-bearing message beside it), and
	// expires undelivered when the turn ends without another step.
	passive bool
	// delivery and deliveryErr are immutable once deliveryReady is closed.
	// A zero delivery with an error means the message conclusively failed or
	// was canceled before consumption; neither STARTED nor STEERED is fabricated.
	delivery    AgentMessageDelivery
	deliveryErr error
	// deliveryReady is closed exactly once when delivery evidence is conclusive.
	deliveryReady chan struct{}
	// consumed marks the record as drained into the current in-flight
	// turn: recorded in the history, reply pending.
	consumed bool
	// resolved marks reply/err as final. Set under the entry mutex just
	// before done is closed; awaiters that observed the close read them
	// freely.
	resolved bool
	reply    string
	err      error
	// done is closed when the record resolves, unblocking awaiters.
	done chan struct{}
}

// AgentRuntimes manages the lifecycle of agent runtime entries for a single
// session: one entry per spawned agent instance, keyed by the spawn-minted
// Handle, which is unique by construction so keys never collide across
// spawns. Entries persist as tombstones after their loop ends (state and the
// last snapshot stay readable for the rest of the session, like
// ExitedService); unlike Services — which free a running entry's key on exit
// precisely because their keys are reusable composition digests — an agent's
// key is born unique, so the tombstone can keep the keyed slot harmlessly
// forever.
//
// Keying on the ID rather than on the agent value's content digest is what
// makes a handle rebuilt from telemetry address the LIVE runtime (design
// §10.2 mode B): the ID is a literal on the pinned chain, so it survives
// re-execution of a composition whose leaves do not. The capability model
// (§3.3) is unaffected — the same trace that publishes the ID publishes the
// call payloads a client rebuilds the whole composition from, so the digest
// was never the stronger secret — and the ID itself is engine-minted
// entropy, scoped to this session's registry.
//
// The registry is session-scoped — created alongside Services in the session
// state (engine/server/session.go) — so keys carry no session component.
// Sessions of one engine share an AgentIndex, through which lookups that miss
// this table reach another session's live entries (see agent_index.go).
type AgentRuntimes struct {
	entries     map[string]*AgentRuntime
	index       *AgentIndex
	mu          sync.Mutex
	closeMu     sync.Mutex
	closing     bool
	incarnation string
	// controlTorn records, under closeMu, why teardown closed the publishers
	// without a fixed cut. No later expectation witness can be trusted.
	controlTorn error

	// The waits-for graph (hack/designs/agent-messaging.md §4.5): one edge
	// per blocking wait issued FROM an agent's turn, waiter runtime handle →
	// target runtime handle. Registered at the blocking primitives (await,
	// delivery, waitFor, wait, graceful stop) and released when the wait
	// returns; a wait whose edge would close a cycle is refused with the named path.
	// Non-agent callers (a human client, module code outside any turn)
	// register nothing: their waits cannot deadlock a turn and can always be
	// canceled. Guarded by waitsMu, never by mu — wait registration happens
	// while entry mutexes are free, and must not order against them.
	waitsMu sync.Mutex
	waits   map[string]map[string][]agentWaitEdge
}

// agentWaitEdge is one registered blocking wait: which named agent waits on
// which, and what it is blocked on — the detail the cycle refusal renders.
type agentWaitEdge struct {
	waiterName string
	targetName string
	why        string
}

// agentSubscription is one agent's standing interest in another's lifecycle
// (hack/designs/agent-messaging.md §4.3): the states that fire an event
// message, and the last state this subscriber was notified at — which is
// what makes the level check at subscribe time and the edge trigger at
// transition time compose without double-firing.
type agentSubscription struct {
	states map[AgentState]bool
	last   AgentState
}

// agentEvent is one queued lifecycle notification, waiting on the watched
// runtime's FIFO drain for delivery into the subscriber's mailbox.
type agentEvent struct {
	subscriberKey string
	text          string
}

// NewAgentRuntimes returns a new, empty AgentRuntimes registry that shares no
// engine-wide index: only its own entries are addressable.
func NewAgentRuntimes() *AgentRuntimes {
	return NewAgentRuntimesWithIndex(nil)
}

// NewAgentRuntimesWithIndex returns a new, empty AgentRuntimes registry that
// publishes its entries to, and falls back to, the given engine-wide index.
// A nil index behaves like NewAgentRuntimes.
func NewAgentRuntimesWithIndex(index *AgentIndex) *AgentRuntimes {
	return &AgentRuntimes{
		entries:     map[string]*AgentRuntime{},
		index:       index,
		incarnation: uuid.NewString(),
		waits:       map[string]map[string][]agentWaitEdge{},
	}
}

// beginAgentWait registers a blocking wait on target for the duration of the
// wait, when the caller is an agent's turn — the waits-for guard of
// hack/designs/agent-messaging.md §4.5. Returns a release func to defer, or
// an error when the wait is refused:
//
//   - a self-wait, always: a turn cannot end while a tool call inside it
//     waits for it to end (async-agents §8's self-await hazard, enforced);
//   - a wait whose edge closes a cycle, with the full named path — a loud,
//     teachable error at the moment of cycle formation, landing as the tool
//     result of the newest edge, in the conversation of the agent that can
//     act on it.
//
// Non-agent callers register nothing and are never refused.
func (ars *AgentRuntimes) beginAgentWait(ctx context.Context, target *AgentRuntime, why string) (func(), error) {
	caller, ok := CallerAgent(ctx)
	if !ok {
		return func() {}, nil
	}
	waiterID := caller.Self().Handle
	waiterName := caller.Self().Name
	if waiterID == target.key {
		return nil, fmt.Errorf(
			"agent %q cannot block on itself from within its own turn (%s): the turn cannot end while a tool call inside it waits for it — send without awaiting instead",
			target.name, why)
	}
	edge := agentWaitEdge{waiterName: waiterName, targetName: target.name, why: why}
	ars.waitsMu.Lock()
	defer ars.waitsMu.Unlock()
	if path, cyclic := ars.waitPathLocked(target.key, waiterID); cyclic {
		var b strings.Builder
		fmt.Fprintf(&b, "would deadlock: agent %q → agent %q (%s)", waiterName, target.name, why)
		for _, hop := range path {
			fmt.Fprintf(&b, " → agent %q (%s)", hop.targetName, hop.why)
		}
		b.WriteString(" — the cycle closes on you. Do not block: send without awaiting; replies and completions arrive as messages.")
		return nil, errors.New(b.String())
	}
	if ars.waits[waiterID] == nil {
		ars.waits[waiterID] = map[string][]agentWaitEdge{}
	}
	ars.waits[waiterID][target.key] = append(ars.waits[waiterID][target.key], edge)
	released := false
	return func() {
		ars.waitsMu.Lock()
		defer ars.waitsMu.Unlock()
		if released {
			return
		}
		released = true
		edges := ars.waits[waiterID][target.key]
		if len(edges) > 0 {
			edges = edges[:len(edges)-1]
		}
		if len(edges) == 0 {
			delete(ars.waits[waiterID], target.key)
			if len(ars.waits[waiterID]) == 0 {
				delete(ars.waits, waiterID)
			}
		} else {
			ars.waits[waiterID][target.key] = edges
		}
	}, nil
}

// waitPathLocked walks the waits-for graph from `from`, returning the edge
// path to `to` if one exists. Must be called with waitsMu held.
func (ars *AgentRuntimes) waitPathLocked(from, to string) ([]agentWaitEdge, bool) {
	seen := map[string]bool{}
	var dfs func(cur string) ([]agentWaitEdge, bool)
	dfs = func(cur string) ([]agentWaitEdge, bool) {
		if cur == to {
			return nil, true
		}
		if seen[cur] {
			return nil, false
		}
		seen[cur] = true
		// Deterministic order, so a refusal names the same path every time.
		for _, next := range slices.Sorted(maps.Keys(ars.waits[cur])) {
			edges := ars.waits[cur][next]
			if len(edges) == 0 {
				continue
			}
			if rest, found := dfs(next); found {
				return append([]agentWaitEdge{edges[0]}, rest...), true
			}
		}
		return nil, false
	}
	return dfs(from)
}

// agentKey is the registry key of an agent value: its runtime handle, minted by
// the spawn that created it. An agent with no runtime handle was never minted by
// a spawn (LLM.agent(handle: "") is the only way to build one), and has no
// identity to address a runtime by, so it is rejected rather than sharing one
// key with every other such value.
func agentKey(agent dagql.ObjectResult[*Agent]) (string, error) {
	self := agent.Self()
	if self == nil || self.Handle == "" {
		return "", fmt.Errorf("agent has no runtime handle: only an agent minted by spawn can be addressed")
	}
	return self.Handle, nil
}

// resolveMessageOrigin resolves who is sending a message, at the central
// enqueue path (hack/designs/agent-messaging.md §4.1): the agent whose turn
// the send descends from (in-process or through a module function's
// nested calls), or the user. The message's ref is assigned later, by the
// receiving runtime's enqueue. The sender's runtime key rides beside the
// origin rather than in it: the chain records who said what by name, and the
// key identifies self-sends, resolves replies and checks edits.
func resolveMessageOrigin(ctx context.Context) (origin *LLMMessageOrigin, senderKey string) {
	if caller, ok := CallerAgent(ctx); ok {
		return &LLMMessageOrigin{
			Kind:      LLMMessageOriginAgent,
			AgentName: caller.Self().Name,
		}, caller.Self().Handle
	}
	return &LLMMessageOrigin{Kind: LLMMessageOriginUser}, ""
}

// originOmittedFromChain reports whether a message's origin is deliberately
// NOT recorded on the conversation chain: a plain user prompt (the unmarked
// common case, which keeps every pre-provenance chain and recording
// byte-stable) and a self-send with nothing else to say (a tool steering its
// own calling agent — attributing the agent's own words to itself is noise).
// A reply marker always records, whoever sent it.
func originOmittedFromChain(origin *LLMMessageOrigin, senderKey, receiverKey string) bool {
	if origin.ReplyTo != "" {
		return false
	}
	switch origin.Kind {
	case LLMMessageOriginUser:
		return true
	case LLMMessageOriginAgent:
		return senderKey == receiverKey
	default:
		return false
	}
}

// Get returns the runtime entry for the given agent value, if one exists.
// It never creates an entry: an instance nothing in this session ever minted
// or re-hydrated has no runtime, and its observable state (IDLE, snapshot ==
// the value's own conversation) is projected from that absence.
//
// A value from the checked lookup (Query.agent) is pinned to the registry it
// was resolved in, which may be another session's: use Owns to tell. Every
// other value addresses only this session's table.
func (ars *AgentRuntimes) Get(ctx context.Context, agent dagql.ObjectResult[*Agent]) (*AgentRuntime, bool, error) {
	key, err := agentKey(agent)
	if err != nil {
		return nil, false, err
	}
	rt, found := ars.resolveIn(key, agent.Self().Incarnation)
	return rt, found, nil
}

// errAgentNotFound is Require's error for an agent with no reachable entry.
func (ars *AgentRuntimes) errAgentNotFound(agent *Agent) error {
	if agent.Incarnation != "" && agent.Incarnation != ars.incarnation {
		return fmt.Errorf("agent %q (%s) has no live runtime: the session that owned it has ended", agent.Name, agent.Handle)
	}
	return fmt.Errorf("agent %q has no runtime in this session: it must be spawned or re-hydrated before it can be addressed", agent.Name)
}

// Require returns the runtime entry for an agent that was explicitly created
// by spawn. Runtime verbs address an existing entry; they never
// infer creation from a reconstructed handle.
func (ars *AgentRuntimes) Require(ctx context.Context, agent dagql.ObjectResult[*Agent]) (*AgentRuntime, error) {
	rt, found, err := ars.Get(ctx, agent)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, ars.errAgentNotFound(agent.Self())
	}
	rt.mu.Lock()
	composing := rt.composing
	rt.mu.Unlock()
	if composing {
		return nil, fmt.Errorf("agent %q is still composing its initial conversation", agent.Self().Name)
	}
	return rt, nil
}

// Create creates the runtime entry for an instance, without starting its
// loop: the value's conversation becomes the entry's committed history. This
// is the one constructor behind LLM.spawn, whether the handle was minted for
// a fresh instance or supplied to restore one from a persisted conversation
// (hack/designs/resume-from-trace.md §4.1) — the difference is only which
// conversation the entry begins life holding.
//
// The seed is read off the value only HERE, when the entry is created. A
// later handle for the same instance addresses the entry as it stands — its
// own seed is not consulted, and cannot displace the conversation the loop
// has been building. That is what makes a rebuilt handle safe to use: it
// names an instance, it does not redefine one.
//
// state sets FACTS, never a stored state — the projection stays a projection
// (async-agents §3.4) — and only the states a conversation can actually be
// created into are accepted: nothing restores as RUNNING, because the loop
// died with the session that published it, and a roster redisplaying it as
// running would be lying. An instance that already has an entry is refused
// rather than re-seeded: a minted handle never collides, and a supplied one
// that does names an instance that may already have stepped — a late
// restore that silently discarded that would be worse than a loud one.
//
// restored says the handle was supplied rather than minted: the entry then
// publishes its identity immediately (§4.5), since nothing else will until a
// loop starts, and a restored agent that is never prompted would otherwise
// be invisible to the roster.
//
// parentHandle is the recorded parent a restore supplies; empty derives the
// parent from the agent being initially composed, or otherwise the calling
// agent, or otherwise the agent a nested exec client inherited (see
// inheritedAgentHandle). A supplied parent must already have an entry in this
// session and may be neither the agent itself nor one of its descendants (see
// checkParentLocked).
func (ars *AgentRuntimes) Create(ctx context.Context, agent dagql.ObjectResult[*Agent], state AgentState, loopErr string, restored bool, parentHandle string) (*AgentRuntime, error) {
	return ars.create(ctx, agent, state, loopErr, restored, parentHandle, false)
}

// Prepare reserves identity and lineage before running spawn's expertise. The
// entry is addressable by handle, but lifecycle mutations cannot start it until
// CompleteComposition installs the final seed.
func (ars *AgentRuntimes) Prepare(ctx context.Context, agent dagql.ObjectResult[*Agent], state AgentState, loopErr string, restored bool, parentHandle string) (*AgentRuntime, error) {
	return ars.create(ctx, agent, state, loopErr, restored, parentHandle, true)
}

func (ars *AgentRuntimes) create(ctx context.Context, agent dagql.ObjectResult[*Agent], state AgentState, loopErr string, restored bool, parentHandle string, composing bool) (*AgentRuntime, error) {
	key, err := agentKey(agent)
	if err != nil {
		return nil, err
	}
	name := agent.Self().Name

	switch state {
	case AgentStateIdle, AgentStatePaused, AgentStateFailed, AgentStateStopped:
	default:
		return nil, fmt.Errorf("agent %q cannot be spawned as %s: an agent is created holding a conversation, not a running loop — spawn it as IDLE, and its still-pending input steps when it is next prompted", name, state)
	}
	if loopErr != "" && state != AgentStateFailed {
		return nil, fmt.Errorf("agent %q: an error can only be spawned with state FAILED, not %s", name, state)
	}

	ars.mu.Lock()
	_, found := ars.entries[key]
	closing := ars.closing
	var parentErr error
	if parentHandle != "" {
		parentErr = ars.checkParentLocked(key, name, parentHandle)
	}
	ars.mu.Unlock()
	if closing {
		return nil, errors.New("agent registry is closing")
	}
	if found {
		return nil, fmt.Errorf("agent %q already has a runtime entry in this session: a restore must happen before anything else addresses the instance", name)
	}
	if parentErr != nil {
		return nil, parentErr
	}
	// Lease acquisition may enter the client lifecycle registry. Never hold the
	// agent registry mutex across it: lifecycle callbacks can inspect agents.
	home, lease, err := engine.DetachClientScope(ctx, engine.ClientLeaseAgentTombstone, key)
	if err != nil {
		return nil, fmt.Errorf("retain agent client scope: %w", err)
	}
	rt := newAgentRuntime(ars, key, agent)
	rt.composing = composing
	rt.clientScopeLease = lease
	rt.home = home
	rt.restored = restored
	rt.controlNamespace = agentcontrol.Namespace{Trace: trace.SpanContextFromContext(ctx).TraceID().String(), Incarnation: ars.incarnation}
	if md, err := engine.ClientMetadataFromContext(ctx); err == nil {
		rt.controlNamespace.Session, rt.controlOrigin = md.SessionID, md.ClientID
	}
	if composing := composingAgentHandle(ctx); composing != "" && composing != key {
		rt.parentHandle = composing
	} else if caller, ok := CallerAgent(ctx); ok && caller.Self().Handle != key {
		rt.parentHandle = caller.Self().Handle
	} else if inherited := inheritedAgentHandle(ctx); inherited != "" && inherited != key && ars.recordsInNamespace(inherited, rt.controlNamespace) {
		// A spawn from a nested exec client run on an agent's behalf, e.g. a
		// test binary connecting back to the engine. The client is arbitrary
		// code that may start its own trace, or outlive the registry entry
		// it inherited; control records only validate a parent recorded in
		// the same namespace, so lineage is dropped rather than poisoning
		// them.
		rt.parentHandle = inherited
	}
	if parentHandle != "" {
		rt.parentHandle = parentHandle
	}
	if digest, err := agent.RecipeDigest(ctx); err == nil {
		rt.controlCallDigest = digest.String()
	}
	rt.create(ctx, state, loopErr)
	ars.mu.Lock()
	if _, found := ars.entries[key]; found || ars.closing {
		ars.mu.Unlock()
		lease.Release()
		return nil, fmt.Errorf("agent %q acquired a runtime entry or registry closed while creation was staging", name)
	}
	// Lineage is re-checked where the entry becomes visible: an invalid
	// parent makes every control record for this agent fail validation,
	// poisoning the whole protected batch.
	if parentHandle != "" {
		if err := ars.checkParentLocked(key, name, parentHandle); err != nil {
			ars.mu.Unlock()
			lease.Release()
			return nil, err
		}
	}
	rt.control = newAgentControlPublisher(ctx)
	ars.entries[key] = rt
	// Visible to other sessions from the moment it is visible here; still
	// under ars.mu, so teardown's unregistration (also under ars.mu, after
	// closing is set) cannot miss it.
	ars.index.register(rt)
	// Creation and initial publication are complete before exposing the entry.
	rt.mu.Lock()
	rt.publishControlLocked()
	rt.mu.Unlock()
	ars.mu.Unlock()
	return rt, nil
}

// checkParentLocked refuses lineage the control archive cannot validate: a
// self-parent, a parent with no runtime entry in this session, or a parent
// chain leading back to key. Restore installs parents first, so a recorded
// parent is always present by the time its child is created. Requires ars.mu.
func (ars *AgentRuntimes) checkParentLocked(key, name, parent string) error {
	if parent == key {
		return fmt.Errorf("agent %q cannot be its own parent", name)
	}
	if _, ok := ars.entries[parent]; !ok {
		return fmt.Errorf("agent %q: parent %q has no runtime entry in this session: restore the parent first, or omit parentHandle", name, parent)
	}
	seen := map[string]bool{}
	for cur := parent; cur != "" && !seen[cur]; {
		seen[cur] = true
		rt, ok := ars.entries[cur]
		if !ok {
			break
		}
		if rt.parentHandle == key {
			return fmt.Errorf("agent %q: parent %q descends from it; lineage cannot form a cycle", name, parent)
		}
		cur = rt.parentHandle
	}
	return nil
}

// recordsInNamespace reports whether handle has a runtime entry whose control
// records share ns, so it can be named as a parent in that namespace.
func (ars *AgentRuntimes) recordsInNamespace(handle string, ns agentcontrol.Namespace) bool {
	ars.mu.Lock()
	defer ars.mu.Unlock()
	rt, ok := ars.entries[handle]
	return ok && rt.controlNamespace == ns
}

// Reseed replaces an existing entry's committed conversation with the given
// one, keeping the entry: identity, mailbox, and lifecycle facts are all
// untouched. It is the continuity verb — the client-facing sibling of the
// continuation adoption a tool performs mid-turn (MCP.adoptLLM): compaction,
// a workspace rebind, or a model change produce a new conversation value for
// the SAME agent, and swapping it in place is what keeps one agent one
// roster entry, where a stop-and-respawn would mint a successor instance
// under the same display name.
//
// It routes through Require, never a constructor: a registry miss is an
// error (resume-from-trace §4.2) — an instance nothing here spawned has no
// conversation to replace. spawn is create; this is the swap on an entry that
// exists, and the create-vs-swap guards point in opposite directions
// deliberately: a restore that finds an entry must be loud (the instance may
// have stepped), and a reseed that finds none must be too (the caller's
// bookkeeping is wrong).
func (ars *AgentRuntimes) Reseed(ctx context.Context, agent dagql.ObjectResult[*Agent], conversation dagql.ObjectResult[*LLM]) error {
	// The conversation is a value of this session; the entry's loop runs in
	// its owner's.
	rt, err := ars.RequireOwned(ctx, agent, "reseed")
	if err != nil {
		return err
	}
	return rt.Reseed(ctx, conversation)
}

// newAgentRuntime builds an inert entry for an agent value: loop not started,
// snapshot == the value's conversation.
func newAgentRuntime(ars *AgentRuntimes, key string, agent dagql.ObjectResult[*Agent]) *AgentRuntime {
	return &AgentRuntime{
		ars:      ars,
		key:      key,
		name:     agent.Self().Name,
		self:     agent,
		seed:     agent.Self().Seed,
		last:     agent.Self().Seed,
		messages: map[string]*agentMessageRecord{},
		// wake has a single slot: it only needs to record "something changed,
		// re-check" (a stop request or a mailbox enqueue), not carry
		// payloads — the loop re-reads the facts after every wake.
		wake:           make(chan struct{}, 1),
		stateChanged:   make(chan struct{}),
		lastEventState: AgentStateIdle,
	}
}

// Send is the central enqueue path (design §3.3): it enqueues a message
// into the agent's mailbox and returns its handle, starting the agent's
// loop if it was never started (signal-with-start, Temporal's lesson — a
// message to an unstarted agent must start it rather than be lost).
//
// Sending to an instance this session holds no entry for is an ERROR, not a
// creation. A registry miss used to create the entry, which made a
// miss a constructor: a handle rebuilt from a trace whose agent this session
// never spawned booted a second loop from the handle's own seed, answered
// with no history, and published the same runtime handle as the original — one
// roster entry, two runtimes (async-agents §10.2). Restore makes that case
// routine rather than exotic, since importing a trace rosters every agent of
// the old session including any this one failed to re-hydrate, so the miss
// has to say so. Signal-with-start survives: it starts an entry that exists.
//
// Sending to a STOPPED tombstone reopens the same runtime entry from its last
// committed snapshot and starts a fresh loop, so held and trace-restored
// handles keep their identity and history. Sending to a paused agent or a
// FAILED tombstone enqueues with QUEUED delivery: an explicit resume drains it
// (retrying the loop in the FAILED case), and until then awaiting the message
// projects the tombstone's failure rather than blocking forever.
//
// replyTo names a message in the SENDER's own mailbox — the ref from its
// attribution header — marking this send as its answer: the recipient sees
// the two paired, and anyone awaiting the replied-to message resolves with
// this reply immediately instead of at the sender's turn end
// (hack/designs/agent-messaging.md §4.2).
func (ars *AgentRuntimes) Send(ctx context.Context, agent dagql.ObjectResult[*Agent], text, replyTo string, content ...*LLMContentBlock) (*AgentMessage, error) {
	return ars.send(ctx, agent, text, replyTo, false, content)
}

// SendPassive is Send without waking: the message joins the agent's
// in-flight turn at its next model step, or expires undelivered. It never
// starts, relaunches, resumes, or extends a turn, whatever state the agent is
// in, and the eligibility check and enqueue are one critical section on the
// entry mutex, so it cannot race a turn's completion into opening a new one.
//
//   - An agent that is not mid-turn (idle, never started, paused, failed,
//     stopped, or stopping) gets nothing: the record is created already
//     EXPIRED, and the agent's state is untouched.
//   - Mid-turn, the message waits in the mailbox without preempting the
//     in-flight step or tool call. If the loop goes on to take another model
//     step anyway — pending tool results, or another wake-bearing message —
//     the message is committed into that step's context and reports STEERED.
//   - If instead the turn settles (the last step returned no tool calls), or
//     is paused, interrupted, stopped, or fails first, the message expires
//     and reports EXPIRED: it never forces an extra model step.
func (ars *AgentRuntimes) SendPassive(ctx context.Context, agent dagql.ObjectResult[*Agent], text, replyTo string, content ...*LLMContentBlock) (*AgentMessage, error) {
	return ars.send(ctx, agent, text, replyTo, true, content)
}

func (ars *AgentRuntimes) send(ctx context.Context, agent dagql.ObjectResult[*Agent], text, replyTo string, passive bool, content []*LLMContentBlock) (*AgentMessage, error) {
	// Validate and freeze content before any reply resolution or mailbox mutation.
	blocks, err := agentMessageContent(content)
	if err != nil {
		return nil, err
	}
	rt, err := ars.Require(ctx, agent)
	if err != nil {
		return nil, err
	}
	// Provenance is resolved here, at the one central enqueue path, and
	// nowhere else (hack/designs/agent-messaging.md §4.1): the ambient agent
	// (a tool the loop dispatched in-process), the calling client's
	// function-call record (module functions and their nested API calls),
	// the agent an in-engine nested client acts for (a DangEval snippet's),
	// or the user. There is no "from" argument to forge.
	origin, senderKey := resolveMessageOrigin(ctx)
	if replyTo != "" {
		answer := text
		if len(blocks) > 0 {
			answer = (&LLMMessage{Content: prependMessageText(text, blocks)}).TextContent()
		}
		normalized, err := ars.resolveReply(senderKey, origin, replyTo, answer)
		if err != nil {
			return nil, err
		}
		origin.ReplyTo = normalized
	}
	ref, err := rt.enqueueMessage(text, blocks, origin, senderKey, passive)
	if err != nil {
		return nil, err
	}
	// No-op if the loop is already running. Enqueue-then-start (rather
	// than the reverse) guarantees the loop's very first mailbox check
	// sees the message; in the running case the enqueue's wake poke covers
	// delivery. A loop started on behalf of another session's caller runs
	// in its owning session (launchContext). A passive send never starts
	// anything: it was only accepted into a loop that is already running.
	if !passive {
		if err := rt.start(ars.launchContext(ctx, rt)); err != nil {
			return nil, err
		}
	}
	return &AgentMessage{
		AgentHandle: rt.key,
		AgentName:   rt.name,
		Ref:         ref,
		Incarnation: rt.ars.incarnation,
	}, nil
}

// resolveReply settles a replyTo marker against the SENDER's own runtime:
// the replied-to record lives in the mailbox of whoever was asked, and the
// asked party is the one replying. Returns the normalized ref ("#3") for the
// recorded origin. An agent naming a message it does not have is refused
// loudly — that is a model mistyping a ref, and silence would strand the
// asker. A non-agent sender (a user relaying an answer through the API) has
// no runtime to resolve within, so the marker passes through for the
// recipient's pairing only.
func (ars *AgentRuntimes) resolveReply(senderKey string, origin *LLMMessageOrigin, replyTo, answer string) (string, error) {
	if origin.Kind != LLMMessageOriginAgent {
		return replyTo, nil
	}
	ars.mu.Lock()
	sender := ars.entries[senderKey]
	ars.mu.Unlock()
	if sender == nil {
		return replyTo, nil
	}
	sender.mu.Lock()
	defer sender.mu.Unlock()
	rec, ref := sender.findRecordByRefLocked(replyTo)
	if rec == nil {
		return "", fmt.Errorf("agent %q has no message %s to reply to: replyTo names a message in your OWN mailbox, by the ref from its attribution header", origin.AgentName, replyTo)
	}
	if rec.consumed && !rec.resolved {
		// The direct answer beats the turn-end fallback: awaiters of the
		// question get THIS text, addressed to them, rather than whatever
		// reply eventually closes the sender's turn. First resolution wins,
		// so a question answered mid-turn is settled here and the turn-end
		// sweep becomes a no-op for it.
		sender.transitionLocked(func() {
			sender.resolveLocked(rec, answer, nil)
		})
	}
	return ref, nil
}

// findRecordByRefLocked resolves a message token — "#3" or a bare "3" — to
// this runtime's record and its normalized ref. Must be called with rt.mu
// held.
func (rt *AgentRuntime) findRecordByRefLocked(token string) (*agentMessageRecord, string) {
	if rec, found := rt.messages[token]; found {
		return rec, token
	}
	if n, err := strconv.ParseUint(strings.TrimPrefix(token, "#"), 10, 64); err == nil {
		ref := messageRef(n)
		if rec, found := rt.messages[ref]; found {
			return rec, ref
		}
	}
	return nil, ""
}

// messageRef renders a record's enqueue ordinal as its ref: the key of the
// record, the token attribution headers show, and the argument the pinned
// message chain carries.
func messageRef(seq uint64) string {
	return fmt.Sprintf("#%d", seq)
}

// MessageRef returns a message's short ref ("#3") — the deterministic token
// attribution headers show and replies name.
func (ars *AgentRuntimes) MessageRef(ctx context.Context, msg *AgentMessage) (string, error) {
	rt, err := ars.runtimeForMessage(msg)
	if err != nil {
		return "", err
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rec, found := rt.messages[msg.Ref]
	if !found {
		return "", fmt.Errorf("agent %q has no record of this message", rt.name)
	}
	return fmt.Sprintf("#%d", rec.seq), nil
}

// Notify subscribes the subscriber agent to the target agent's lifecycle
// (hack/designs/agent-messaging.md §4.3): each transition of the target's
// projected state into one of the given states enqueues an event-origin
// message to the subscriber's mailbox — steering its open turn or waking it
// if idle, exactly like any other message. Capability-based: the caller must
// hold both handles. Idempotent per subscriber; a re-subscribe replaces the
// state set.
//
// Both entries must already exist: spawn is the only runtime
// constructor. A subscriber that exists but has not started yet still has a
// mailbox, so an event queues until something starts it rather than being
// dropped. (Only a STOPPED subscriber drops events: relaunch-by-notification
// would undo a dismissal.)
//
// A level check fires immediately when the target is ALREADY in a subscribed
// state, closing the race where a fast worker settles between its spawn and
// the subscription landing — an edge trigger alone would miss that
// completion forever.
//
// The level check is skipped while the target is a restored entry that
// nothing has activated yet. Its state was reached in the session that
// recorded it, not in this one: subscribers there already heard it, and it
// cannot change until something activates the entry, so there is no race to
// close. Announcing it would enqueue a historical completion and wake the
// subscriber merely because a restore happened. That is also what lets a
// restore reinstall recorded subscriptions through this same verb.
func (ars *AgentRuntimes) Notify(ctx context.Context, target, subscriber dagql.ObjectResult[*Agent], states []AgentState) error {
	rt, err := ars.Require(ctx, target)
	if err != nil {
		return err
	}
	sub, err := ars.Require(ctx, subscriber)
	if err != nil {
		return err
	}
	if sub.key == rt.key {
		return fmt.Errorf("agent %q cannot subscribe to its own lifecycle", rt.name)
	}
	if sub.ars != rt.ars {
		// Event delivery resolves the subscriber in the watched agent's
		// registry, and the control archive validates both endpoints of a
		// subscription within one session's roster.
		return ErrForeignAgent("a subscription between an agent and a subscriber")
	}
	set := make(map[AgentState]bool, len(states))
	for _, state := range states {
		set[state] = true
	}
	first, second := rt, sub
	if first.key > second.key {
		first, second = second, first
	}
	first.mu.Lock()
	defer first.mu.Unlock()
	second.mu.Lock()
	defer second.mu.Unlock()
	if rt.closing || sub.closing {
		return errors.New("agent is closing")
	}
	inertRestore := rt.restored && !rt.activated
	rt.installSubscriptionLocked(sub.key, set, !inertRestore)
	return nil
}

func (rt *AgentRuntime) installSubscriptionLocked(subscriber string, set map[AgentState]bool, immediate bool) {
	if rt.subs == nil {
		rt.subs = map[string]*agentSubscription{}
	}
	cur := rt.stateLocked()
	rt.subs[subscriber] = &agentSubscription{states: set, last: cur}
	if rt.subscriptionRevisions == nil {
		rt.subscriptionRevisions = map[string]int64{}
	}
	rt.subscriptionRevisions[subscriber]++
	if rt.control != nil {
		states := make([]string, 0, len(set))
		for state := range set {
			states = append(states, string(state))
		}
		slices.Sort(states)
		rt.control.subscription(agentcontrol.Subscription{EdgeKey: agentcontrol.EdgeKey{Namespace: rt.controlNamespace, Watched: rt.key, Subscriber: subscriber}, Revision: rt.subscriptionRevisions[subscriber], States: states})
	}
	if immediate && set[cur] {
		rt.queueEventLocked(subscriber, cur)
	}
}

// queueEventsLocked fans one projection transition out to every subscriber
// interested in the new state. Must be called with rt.mu held.
//
// An IDLE edge fans out only when the conversation advanced since the last
// one (idleEventDue): an IDLE event announces a completed turn and carries
// its final reply, and a projection that merely passes back through IDLE
// without new work — a tombstone relaunch that finds nothing to retry, a
// resume of a stopped agent — would re-announce a reply its subscribers
// already heard.
func (rt *AgentRuntime) queueEventsLocked(state AgentState) {
	suppress := false
	if state == AgentStateIdle {
		if rt.idleEventDue {
			rt.idleEventDue = false
		} else {
			suppress = true
		}
	}
	if len(rt.subs) == 0 {
		return
	}
	// Deterministic fan-out order, for the sake of tests and sanity.
	for _, subKey := range slices.Sorted(maps.Keys(rt.subs)) {
		sub := rt.subs[subKey]
		if sub.last == state {
			// Already notified at this level (the subscribe-time check).
			continue
		}
		// Edge bookkeeping advances even for a suppressed event: the NEXT
		// transition into this state is still an edge.
		sub.last = state
		if !sub.states[state] {
			continue
		}
		if suppress {
			continue
		}
		rt.queueEventLocked(subKey, state)
	}
}

// queueEventLocked appends one event to the FIFO and ensures a drainer is
// running. Must be called with rt.mu held; delivery happens outside it.
func (rt *AgentRuntime) queueEventLocked(subscriberKey string, state AgentState) {
	rt.eventQueue = append(rt.eventQueue, agentEvent{
		subscriberKey: subscriberKey,
		text:          rt.eventTextLocked(state),
	})
	if !rt.eventDispatchRunning {
		rt.eventDispatchRunning = true
		go rt.dispatchEvents()
	}
}

// Capture the terminal response before a boundary edit can archive it. An
// empty response is itself a result, not permission to reuse an older turn.
func (rt *AgentRuntime) captureStepReplyLocked() {
	messages := rt.last.Self().Messages
	text := ""
	if n := len(messages); n > 0 && messages[n-1].Role == LLMMessageRoleAssistant {
		text = messages[n-1].TextContent()
	}
	rt.stepReply = &text
}

func (rt *AgentRuntime) turnReplyLocked() (string, bool) {
	if rt.stepReply == nil {
		// An inert seed or reseed has no live step to report.
		return rt.last.Self().LastReply()
	}
	if *rt.stepReply == "" {
		return "(no reply)", false
	}
	return *rt.stepReply, true
}

// eventTextLocked renders the message body for a lifecycle event. IDLE
// carries the turn's final reply — the payload a supervisor's collect
// exists to fetch — and FAILED carries the loop error. Must be called with
// rt.mu held.
func (rt *AgentRuntime) eventTextLocked(state AgentState) string {
	switch state {
	case AgentStateIdle:
		text := fmt.Sprintf("Agent %q is now idle.", rt.name)
		if rt.last.Self() != nil {
			if reply, found := rt.turnReplyLocked(); found {
				text += "\n\nIts final reply:\n\n" + reply
			}
		}
		return text
	case AgentStateFailed:
		text := fmt.Sprintf("Agent %q FAILED", rt.name)
		if rt.loopErr != nil {
			text += ": " + rt.loopErr.Error()
		}
		return text + "\n\nSending to it (or resuming it) retries from its last committed step."
	case AgentStateStopped:
		return fmt.Sprintf("Agent %q stopped.", rt.name)
	default:
		return fmt.Sprintf("Agent %q is now %s.", rt.name, state)
	}
}

// dispatchEvents drains the event FIFO, delivering each into its
// subscriber's mailbox. Runs without rt.mu across deliveries (delivery takes
// the SUBSCRIBER's entry mutex — two agents watching each other must not
// order lock acquisition), single-flight so events per watched agent arrive
// in transition order.
func (rt *AgentRuntime) dispatchEvents() {
	for {
		rt.mu.Lock()
		if len(rt.eventQueue) == 0 {
			rt.eventDispatchRunning = false
			rt.mu.Unlock()
			return
		}
		ev := rt.eventQueue[0]
		rt.eventQueue = rt.eventQueue[1:]
		rt.mu.Unlock()
		rt.ars.deliverEvent(rt, ev)
	}
}

// deliverEvent enqueues one lifecycle event into the subscriber's mailbox
// with an EVENT origin naming the watched agent. Deliberately weaker than
// send (hack/designs/agent-messaging.md §4.3): a missing subscriber entry
// drops the event, and a STOPPED subscriber drops it too rather than being
// relaunched — resurrection-by-notification would undo an explicit
// dismissal. A live subscriber's loop is woken by the enqueue itself; a
// never-started one keeps the event queued for whatever starts it.
func (ars *AgentRuntimes) deliverEvent(source *AgentRuntime, ev agentEvent) {
	ars.mu.Lock()
	subscriber := ars.entries[ev.subscriberKey]
	ars.mu.Unlock()
	if subscriber == nil {
		return
	}
	origin := &LLMMessageOrigin{
		Kind:      LLMMessageOriginEvent,
		AgentName: source.name,
	}
	if _, err := subscriber.enqueue(ev.text, origin, source.key); err != nil {
		// errAgentEventDropped: the subscriber is stopped, by design.
		return
	}
}

// LookupMessage returns the identity-only handle for a message already
// enqueued into the given agent's permanent runtime record, by its ref. This
// is the runtime side of Agent.message — the lookup field send re-execs
// through to pin its result's identity (design §9). Delivery is deliberately
// not copied onto the value: the same (agent, ref) pair always denotes the
// same record while its evidence may still be pending. An agent with no
// runtime entry, or an entry with no record of the ref, is a clear error:
// message never creates anything.
func (ars *AgentRuntimes) LookupMessage(ctx context.Context, agent dagql.ObjectResult[*Agent], token string) (*AgentMessage, error) {
	rt, found, err := ars.Get(ctx, agent)
	if err != nil {
		return nil, err
	}
	if !found {
		if inc := agent.Self().Incarnation; inc != "" && inc != ars.incarnation {
			return nil, ars.errAgentNotFound(agent.Self())
		}
		return nil, fmt.Errorf("agent %q has no runtime entry in this session", agent.Self().Name)
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rec, ref := rt.findRecordByRefLocked(token)
	if rec == nil {
		return nil, fmt.Errorf("agent %q has no record of message %q", rt.name, token)
	}
	return &AgentMessage{
		AgentHandle: rt.key,
		AgentName:   rt.name,
		Ref:         ref,
		Incarnation: rt.ars.incarnation,
	}, nil
}

func (ars *AgentRuntimes) runtimeForMessage(msg *AgentMessage) (*AgentRuntime, error) {
	rt, found := ars.resolveIn(msg.AgentHandle, msg.Incarnation)
	if !found {
		if msg.Incarnation != "" && msg.Incarnation != ars.incarnation {
			return nil, fmt.Errorf("agent %q has no live runtime: the session that owned it has ended", msg.AgentName)
		}
		return nil, fmt.Errorf("agent %q has no runtime entry in this session", msg.AgentName)
	}
	return rt, nil
}

// EditMessage replaces the sender's text in place, racing the mailbox pop
// under the same lock. Neither delivery nor consumed marks that boundary:
// QUEUED can already be final, and consumed is set only after the unlocked
// Select has read the record.
func (ars *AgentRuntimes) EditMessage(ctx context.Context, msg *AgentMessage, text string) (bool, error) {
	rt, err := ars.runtimeForMessage(msg)
	if err != nil {
		return false, err
	}
	_, sender := resolveMessageOrigin(ctx)
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rec, found := rt.messages[msg.Ref]
	if !found {
		return false, fmt.Errorf("agent %q has no record of message %q", rt.name, msg.Ref)
	}
	// A stopping loop won't drain again, even if it hasn't finished
	// discarding the queue yet. A failed loop keeps its mail for retry.
	if rt.closing || (rt.stopRequested && !rt.done) || !slices.Contains(rt.mailbox, msg.Ref) {
		return false, nil
	}
	// A ref can be looked up by anyone holding the recipient. Don't let
	// an edit put words in another sender's mouth or rewrite an event.
	if rec.origin != nil && rec.origin.Kind == LLMMessageOriginEvent {
		return false, errors.New("cannot edit a lifecycle event")
	}
	if rec.sender != sender {
		return false, errors.New("only the sender can edit this message")
	}
	rec.text = text
	return true, nil
}

// MessageDelivery blocks until the permanent runtime record has conclusive
// delivery evidence, then returns its immutable classification or error.
func (ars *AgentRuntimes) MessageDelivery(ctx context.Context, msg *AgentMessage) (AgentMessageDelivery, error) {
	rt, err := ars.runtimeForMessage(msg)
	if err != nil {
		return "", err
	}
	return rt.messageDelivery(ctx, msg.Ref)
}

// MessageResponse blocks until the turn that consumed the given message ends,
// returning that turn's reply (or the error the message resolved with).
func (ars *AgentRuntimes) MessageResponse(ctx context.Context, msg *AgentMessage) (string, error) {
	rt, err := ars.runtimeForMessage(msg)
	if err != nil {
		return "", err
	}
	return rt.awaitMessage(ctx, msg.Ref)
}

// KillAll cancels every running loop and waits (bounded by ctx) for them to
// wind down. Called at session teardown, the agent analog of
// Services.StopSessionServices.
//
// Every entry is stopped with AgentStopSession, so the terminal record says
// the session ended it rather than a caller: a client restoring the trace
// restores such an agent in the state it held before teardown, instead of
// reading a clean exit as a session-wide dismissal.
//
// Leases and control publishers are released even when a loop outlives ctx:
// the error reports the stuck loop, but teardown never stays half-done.
func (ars *AgentRuntimes) KillAll(ctx context.Context, cause error) error {
	_, err := ars.closeControl(ctx, cause)
	return err
}

// AgentRuntime is the per-(agent value, session) runtime entry: the loop
// goroutine's shared state. Its lifecycle state is never stored — only the
// facts below are, and State projects them (design §3.4).
//
// After the loop ends the entry persists as a tombstone: State keeps
// reporting STOPPED/FAILED and Snapshot the last committed conversation for
// the rest of the session, like ExitedService (core/services.go).
type AgentRuntime struct {
	// The registry retains executable dependencies even for dormant snapshots.
	// Session teardown stops loops before releasing these tombstone leases.
	clientScopeLease *engine.ClientLifecycleLease

	key  string
	name string

	// ars is the registry this entry lives in — the backref the blocking
	// primitives use to register waits-for edges (§4.5) and the event
	// dispatcher uses to resolve subscribers.
	ars *AgentRuntimes

	// home is the creating request's context, detached under the tombstone
	// lease: the owning session's query, dagql server and client scope. A
	// loop launched on behalf of a caller in another session starts from it,
	// so the loop runs in the session that owns the agent (launchContext).
	home context.Context

	// self is the runtime's agent identity. Spawn finalizes it with the composed
	// seed before activation. The loop binds it into its context so tools can
	// identify their calling agent.
	self dagql.ObjectResult[*Agent]

	mu sync.Mutex

	// Facts, guarded by mu. State() is a pure projection of these.
	composing     bool                     // spawn is still composing the initial seed
	composeErr    error                    // initial composition failed: the entry is a tombstone that can never run
	seed          dagql.ObjectResult[*LLM] // fixed once initial composition completes
	started       bool                     // the loop goroutine was launched
	stepping      bool                     // a Step is in flight
	turnOpen      bool                     // a turn has consumed input and not yet resolved
	stepReply     *string                  // terminal step text (possibly empty), preserved across boundary edits
	draining      bool                     // a popped message is being recorded into the turn
	held          bool                     // last's pending input was reseeded in to wait for the next turn, not to be stepped now
	paused        bool                     // pause requested: park without draining or stepping
	stopRequested bool                     // a graceful stop was requested
	done          bool                     // the loop has ended (tombstone)
	sealed        bool                     // stop sealed the tombstone: projects STOPPED over FAILED
	stopReason    AgentStopReason          // who ended it: a caller's stop, or session teardown
	loopErr       error                    // why the loop failed, if it did
	last          dagql.ObjectResult[*LLM] // last committed conversation (initially the seed)
	cancel        context.CancelCauseFunc  // kills the loop context (set on start)
	stepCancel    context.CancelCauseFunc  // cancels the in-flight step's context (set while stepping)

	// edit is an independent step-boundary barrier: unlike Pause/Reseed it
	// never abandons a turn or changes the caller's pause/start decisions.
	edit         *agentConversationEdit
	lastRevision uint64

	// Mailbox, guarded by mu. mailbox is the FIFO of pending (not yet
	// consumed) message IDs; messages holds every record ever enqueued —
	// records are never deleted, keeping await idempotent for the rest of
	// the session; consumed is the set of records drained into the current
	// turn, awaiting its reply. interruptSeq increments whenever Interrupt
	// discards the mailbox, letting a drain that already popped a record detect
	// the race before committing it. msgSeq numbers records as they enqueue,
	// backing each message's short ref ("#3").
	mailbox      []string
	messages     map[string]*agentMessageRecord
	consumed     []*agentMessageRecord
	interruptSeq uint64
	msgSeq       uint64

	// wake unblocks the loop when it is idle. Stop and enqueue poke it;
	// the loop re-checks the facts (stop request, mailbox) after every
	// wake, so spurious pokes are harmless.
	wake chan struct{}

	// Lifecycle subscriptions (hack/designs/agent-messaging.md §4.3),
	// guarded by mu: subs maps a subscriber's runtime handle to the states it
	// wants event messages for; lastEventState edge-triggers emission on the
	// projection (transitionLocked fires on every fact change, most of which
	// move nothing). eventQueue and eventDispatchRunning implement a
	// mutex-guarded FIFO drain: delivery must happen OUTSIDE mu — it takes
	// the subscriber's entry mutex, and two agents watching each other would
	// otherwise deadlock on lock order — while a single drainer preserves
	// event order per watched agent.
	subs                 map[string]*agentSubscription
	lastEventState       AgentState
	eventQueue           []agentEvent
	eventDispatchRunning bool

	// idleEventDue records that the conversation has advanced since the
	// last IDLE event fanned out: every commitLast sets it, an IDLE
	// fan-out consumes it, and an IDLE edge with nothing newly committed
	// is suppressed. An IDLE event's meaning is "a turn completed; here
	// is its final reply" (agent-messaging.md §4.3) — a projection that
	// merely passes through IDLE without new work (a tombstone relaunch,
	// a fact toggle) would otherwise re-announce a stale reply. The
	// subscribe-time level check deliberately bypasses this: telling a
	// new subscriber the current state is news to THAT subscriber.
	idleEventDue bool

	// stateChanged is closed and replaced on every fact transition, so
	// WaitFor can block on transitions without polling.
	stateChanged chan struct{}

	// Compact telemetry attribution; never retains a resolver/query context.
	spanCtx context.Context

	control               *agentControlPublisher
	controlNamespace      agentcontrol.Namespace
	controlOrigin         string
	controlCallDigest     string
	controlRevision       int64
	controlActivity       time.Time
	controlDigest         string
	controlCaptureError   string
	controlLast           agentcontrol.Agent
	controlClosed         bool
	closing               bool
	parentHandle          string
	preTeardownState      AgentState
	subscriptionRevisions map[string]int64
	// restored says the handle was supplied rather than minted; activated
	// says send, start or resume has touched the entry since. A restored
	// entry that is not yet activated still holds its recorded state, which
	// Notify's level check must not announce again.
	restored  bool
	activated bool
}

// Name returns the agent's display name.
func (rt *AgentRuntime) Name() string {
	return rt.name
}

// LoopError returns why the loop failed, or "" while it has not — the
// FAILED tombstone's error, as a plain fact for clients and supervisors
// (Agent.error). A sealed tombstone keeps the fact even though the
// projection reads STOPPED.
func (rt *AgentRuntime) LoopError() string {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.loopErr == nil {
		return ""
	}
	return rt.loopErr.Error()
}

// transitionLocked applies a fact mutation and broadcasts it to any WaitFor
// blocked on stateChanged. Must be called with rt.mu held.
//
// It is also the single choke point for state telemetry: every fact change
// in the runtime goes through here, so publishing the projection here is
// what guarantees a client's roster can never miss a transition.
func (rt *AgentRuntime) transitionLocked(mut func()) {
	mut()
	close(rt.stateChanged)
	rt.stateChanged = make(chan struct{})
	rt.publishStateLocked()
	state := rt.stateLocked()
	if state != rt.lastEventState {
		rt.lastEventState = state
		rt.queueEventsLocked(state)
	}
}

// publishStateLocked publishes the complete projection after each mutation.
func (rt *AgentRuntime) publishStateLocked() {
	rt.publishControlLocked()
}

// commitLast commits next as the entry's last committed conversation and
// associates its call-frame leaf digest. Every advance of rt.last goes through
// here, which makes the published digest a fact about the runtime
// rather than an inference from whichever call spans happened to be emitted.
//
// Must be called with rt.mu held, from inside a transitionLocked mutation:
// the commit and the facts that go with it (a step landing, a message joining
// the turn) are one transition, and splitting them would let a reader observe
// a state that no longer matches the conversation it is reading.
func (rt *AgentRuntime) commitLast(ctx context.Context, next dagql.ObjectResult[*LLM]) {
	rt.last = next
	rt.lastRevision++
	// Whatever input the new commit holds is the loop's own to step; only
	// Reseed holds it back, and it marks that after committing.
	rt.held = false
	// New committed work makes the next IDLE event news again — see
	// idleEventDue.
	rt.idleEventDue = true
	rt.associateConversationLocked(ctx)
}

// State projects the entry's lifecycle state from its facts.
func (rt *AgentRuntime) State() AgentState {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.stateLocked()
}

func (rt *AgentRuntime) stateLocked() AgentState {
	switch {
	case rt.done && rt.loopErr != nil && !rt.sealed:
		// The loop failed and no stop sealed the tombstone: resume may
		// still retry it.
		return AgentStateFailed
	case rt.done:
		return AgentStateStopped
	case rt.stepping:
		// A pause or interrupt requested mid-step projects RUNNING until
		// the step actually lands: stepping is a live fact, and the state
		// never claims a park that hasn't happened.
		return AgentStateRunning
	case rt.paused:
		// Paused parks the loop even with a suspended turn or queued mail:
		// pause takes priority over pending work.
		return AgentStatePaused
	case rt.turnOpen:
		// A turn is suspended between steps (or awaiting its resolution):
		// the loop is about to continue it.
		return AgentStateRunning
	case len(rt.mailbox) > 0:
		// Mail has arrived but the loop hasn't opened a turn on it yet
		// (it is between the enqueue's wake and the drain): the agent is
		// about to run, and IDLE means "mailbox empty, turn complete" —
		// so this transient is RUNNING.
		return AgentStateRunning
	case rt.draining:
		// The drain popped a message off the mailbox and is recording it
		// as a prompt (the withPrompt Select runs outside the lock, before
		// turnOpen is set). Without this fact the pop-to-commit window
		// would project IDLE — letting wait return a reply that
		// predates the message, and Reseed swap the conversation out from
		// under the drain's imminent commit.
		return AgentStateRunning
	case rt.started && !rt.held && rt.last.Self() != nil && rt.last.Self().HasPending():
		// The loop is live and its committed snapshot still holds pending
		// input it is about to step: a relaunch retrying a FAILED step, or
		// a start whose seed carries an unstepped prompt. IDLE means the
		// turn is COMPLETE; pending input is the opposite, and projecting
		// IDLE here fired stale idle events on the FAILED→relaunch edge.
		// Input a reseed HELD is not about to be stepped — it waits to
		// lead the next turn — so that agent is IDLE.
		return AgentStateRunning
	default:
		// Started with nothing in flight (blocked in receive), or created
		// but never started: both are IDLE — mailbox empty, no turn open.
		return AgentStateIdle
	}
}

// CompleteComposition publishes the finalized seed and public agent identity
// before any lifecycle operation runs.
func (rt *AgentRuntime) CompleteComposition(ctx context.Context, self dagql.ObjectResult[*Agent], seed dagql.ObjectResult[*LLM]) error {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if !rt.composing || rt.closing {
		return fmt.Errorf("agent %q is not awaiting initial composition", rt.name)
	}
	rt.self = self
	rt.seed = seed
	rt.transitionLocked(func() {
		// commitLast leaves the seed's pending input unheld: spawn's contract
		// is that input pending on the conversation is stepped when the loop
		// starts (by send or resume). Only Reseed holds input back.
		rt.commitLast(ctx, seed)
		rt.composing = false
	})
	return nil
}

// AbortComposition preserves a failed spawn as a STOPPED tombstone: the handle
// stays reserved (and visible to the roster) so it is never reused, but the
// entry can never run. Its committed conversation is the provisional,
// pre-composition seed — missing whatever the expertise would have added — so
// every verb that would run or replace it (resume, send, reseed) is refused
// with the composition's cause, rather than relaunching the tombstone the way
// an ordinary STOPPED agent would. Read-only verbs and stop keep working.
func (rt *AgentRuntime) AbortComposition(ctx context.Context, cause error) {
	if cause == nil {
		cause = errors.New("initial composition aborted")
	}
	rt.mu.Lock()
	rt.composeErr = cause
	rt.mu.Unlock()
	_ = rt.Stop(ctx, true, cause, AgentStopExplicit)
	rt.mu.Lock()
	rt.composing = false
	rt.mu.Unlock()
}

// abortedLocked reports why the entry can never run, or nil when it can. Must
// be called with rt.mu held.
func (rt *AgentRuntime) abortedLocked() error {
	if rt.composeErr == nil {
		return nil
	}
	return fmt.Errorf("agent %q failed its initial composition and cannot be run: %w", rt.name, rt.composeErr)
}

// ParentHandle is the immutable lineage recorded when this runtime was created.
func (rt *AgentRuntime) ParentHandle() string {
	return rt.parentHandle
}

// Seed returns the initial conversation, independently of the reference used
// to address the runtime. Handle-only references deliberately carry no Seed.
func (rt *AgentRuntime) Seed() (dagql.ObjectResult[*LLM], error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.composing {
		return dagql.ObjectResult[*LLM]{}, fmt.Errorf("agent %q is still composing its initial conversation", rt.name)
	}
	return rt.seed, nil
}

// Snapshot returns the last committed conversation: the seed if the loop
// never stepped, otherwise the result of the last completed Step — always an
// honest dagql ID chain, since only instances produced by real Selects are
// ever stored.
func (rt *AgentRuntime) Snapshot() dagql.ObjectResult[*LLM] {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.last
}

// ComposedSnapshot is Snapshot for readers outside the runtime (Agent.snapshot):
// like Seed, it refuses while spawn is still composing the initial
// conversation, whose provisional value lacks the expertise being composed.
func (rt *AgentRuntime) ComposedSnapshot() (dagql.ObjectResult[*LLM], error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.composing {
		return dagql.ObjectResult[*LLM]{}, fmt.Errorf("agent %q is still composing its initial conversation", rt.name)
	}
	return rt.last, nil
}

// agentMessageContent validates user blocks and takes ownership of their data.
// Empty content deliberately retains the legacy withPrompt recipe, even when
// text is empty. A content-bearing send is always a single ordered message.
func agentMessageContent(content []*LLMContentBlock) ([]*LLMContentBlock, error) {
	if len(content) == 0 {
		return nil, nil
	}
	if err := ValidateLLMContent(content); err != nil {
		return nil, err
	}
	for _, block := range content {
		switch block.Kind {
		case LLMContentText, LLMContentImage, LLMContentAudio, LLMContentDocument:
		default:
			return nil, fmt.Errorf("%s is not user content", block.Kind)
		}
	}
	return cloneLLMContent(content), nil
}

func prependMessageText(text string, blocks []*LLMContentBlock) []*LLMContentBlock {
	if text == "" {
		return blocks
	}
	return append([]*LLMContentBlock{{Kind: LLMContentText, Text: text}}, blocks...)
}

// enqueue appends a legacy text message through the common mailbox path.
func (rt *AgentRuntime) enqueue(text string, origin *LLMMessageOrigin, senderKey string) (string, error) {
	return rt.enqueueMessage(text, nil, origin, senderKey, false)
}

// passiveEligibleLocked reports whether a passive message can still join a
// model step: the loop is running and has a turn in flight, or is about to
// open one on wake-bearing input it already holds. A paused, stopping,
// failed, stopped, idle, or never-started agent is not eligible. Must be
// called with rt.mu held.
func (rt *AgentRuntime) passiveEligibleLocked() bool {
	if !rt.started || rt.done || rt.paused || rt.stopRequested || rt.closing {
		return false
	}
	return rt.turnOpen || rt.stepping || rt.draining || rt.willStepLocked()
}

// hasWakingMailLocked reports whether the mailbox holds any wake-bearing
// (non-passive) message: one that justifies a model step of its own. Must be
// called with rt.mu held.
func (rt *AgentRuntime) hasWakingMailLocked() bool {
	for _, messageHandle := range rt.mailbox {
		if rec := rt.messages[messageHandle]; rec == nil || !rec.passive {
			return true
		}
	}
	return false
}

// willStepLocked reports whether the loop is going to take another model step
// regardless of any passive mail: input is pending on the committed snapshot
// (tool results, a drained prompt), or wake-bearing mail is queued. Only then
// may the drain commit a passive message. Must be called with rt.mu held.
func (rt *AgentRuntime) willStepLocked() bool {
	pending := !rt.held && rt.last.Self() != nil && rt.last.Self().HasPending()
	return pending || rt.hasWakingMailLocked()
}

// expireLocked conclusively records that a passive message was never
// delivered, and resolves it so its response fails rather than hangs. Must be
// called with rt.mu held, inside a transition when awaiters may be watching.
func (rt *AgentRuntime) expireLocked(rec *agentMessageRecord, why string) {
	rt.finalizeDeliveryLocked(rec, AgentMessageExpired, nil)
	rt.resolveLocked(rec, "", fmt.Errorf("agent %q did not take this passive message into a model step (%s): %w", rt.name, why, errAgentMessageExpired))
}

// expirePassiveLocked removes every passive message still in the mailbox and
// expires it: the turn it was waiting to join will take no further model
// step. Wake-bearing mail is left in place. Must be called with rt.mu held,
// inside a transition.
func (rt *AgentRuntime) expirePassiveLocked(why string) {
	if len(rt.mailbox) == 0 {
		return
	}
	kept := make([]string, 0, len(rt.mailbox))
	for _, messageHandle := range rt.mailbox {
		rec := rt.messages[messageHandle]
		if rec == nil || !rec.passive {
			kept = append(kept, messageHandle)
			continue
		}
		rt.expireLocked(rec, why)
	}
	if len(kept) == 0 {
		kept = nil
	}
	rt.mailbox = kept
}

// enqueueMessage accepts only resolved, validated, owned blocks from Send.
// It wakes an idle loop; STARTED and STEERED remain hints until drainMailbox
// commits the message at a step boundary. PAUSED and FAILED give conclusive
// QUEUED evidence, since they cannot drain until explicitly resumed.
// A STOPPED tombstone reopens from its snapshot unless this is an EVENT:
// lifecycle notifications must never relaunch a stopped subscriber.
//
// A passive message touches no lifecycle fact: if the agent is not mid-turn it
// is recorded already EXPIRED, and otherwise it queues without poking the loop
// (see SendPassive).
func (rt *AgentRuntime) enqueueMessage(text string, content []*LLMContentBlock, origin *LLMMessageOrigin, senderKey string, passive bool) (string, error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.closing {
		return "", errors.New("agent is closing")
	}
	if passive {
		return rt.enqueuePassiveLocked(text, content, origin, senderKey), nil
	}
	rt.activated = true
	stopped := rt.stateLocked() == AgentStateStopped
	if stopped && origin != nil && origin.Kind == LLMMessageOriginEvent {
		return "", errAgentEventDropped
	}
	if err := rt.abortedLocked(); err != nil {
		// A failed composition is STOPPED, but unlike an ordinary stopped
		// agent it must not reopen: its conversation is the provisional seed.
		return "", err
	}
	var deliveryHint AgentMessageDelivery
	switch {
	case stopped:
		// A stopped loop has fully wound down before STOPPED is observable.
		// Reopen the entry before recording the message; Send starts the fresh
		// loop after enqueue, guaranteeing its first mailbox drain sees it.
		deliveryHint = AgentMessageStarted
	case rt.done:
		// FAILED tombstone: the loop is gone until a resume retries it.
		// Accept rather than error — never silently drop — with conclusive
		// QUEUED evidence; awaitMessage projects the tombstone's failure until
		// a resume consumes the message.
		deliveryHint = AgentMessageQueued
	case rt.paused:
		// Accepting but not draining: the message waits behind the pause for a
		// resume, so QUEUED is already conclusive.
		deliveryHint = AgentMessageQueued
	case rt.turnOpen || rt.stepping:
		// A provider-backed turn is in flight. Its loop guarantees the message
		// joins that turn at the next boundary, but delivery remains pending
		// until drainMailbox actually commits the prompt there.
		deliveryHint = AgentMessageSteered
	default:
		// Idle or never started: the message is expected to open a new turn,
		// confirmed when the provider-backed loop drains it.
		deliveryHint = AgentMessageStarted
	}
	rec, messageHandle := rt.newMessageRecordLocked(text, content, origin, senderKey, deliveryHint)
	if deliveryHint == AgentMessageQueued {
		rt.finalizeDeliveryLocked(rec, deliveryHint, nil)
	}
	rt.transitionLocked(func() {
		if stopped {
			rt.resetForRelaunchLocked()
		}
		rt.messages[messageHandle] = rec
		rt.mailbox = append(rt.mailbox, messageHandle)
	})
	// Poke the idle receive; drop the poke if one is already pending (the
	// loop drains the whole mailbox per wake).
	select {
	case rt.wake <- struct{}{}:
	default:
	}
	return messageHandle, nil
}

// enqueuePassiveLocked is enqueueMessage for a passive send. The eligibility
// check and the enqueue share this critical section with the loop's
// settlement (continueTurnOrSettle), so a message either lands while the turn
// can still take a step — and settlement then expires it if none comes — or
// finds the turn already over and expires here. It never wakes the loop,
// reopens a tombstone, or marks a restored entry activated. Must be called
// with rt.mu held.
func (rt *AgentRuntime) enqueuePassiveLocked(text string, content []*LLMContentBlock, origin *LLMMessageOrigin, senderKey string) string {
	// Delivered passive mail joins a step of the turn in flight: STEERED.
	rec, messageHandle := rt.newMessageRecordLocked(text, content, origin, senderKey, AgentMessageSteered)
	rec.passive = true
	if !rt.passiveEligibleLocked() {
		// Nothing changes but the permanent record table: no fact moves, so
		// no transition fires.
		rt.messages[messageHandle] = rec
		rt.expireLocked(rec, fmt.Sprintf("it arrived while the agent was %s, with no turn in flight", rt.passiveStateLocked()))
		return messageHandle
	}
	rt.transitionLocked(func() {
		rt.messages[messageHandle] = rec
		rt.mailbox = append(rt.mailbox, messageHandle)
	})
	// No wake poke: a running loop reaches the drain at its next step
	// boundary on its own, and a passive message must never be what
	// prompts it to step.
	return messageHandle
}

// passiveStateLocked names the state a passive message found the agent in,
// for its expiry reason. Must be called with rt.mu held.
func (rt *AgentRuntime) passiveStateLocked() string {
	switch {
	case !rt.done && rt.stopRequested:
		return "stopping"
	case !rt.done && !rt.started && !rt.paused:
		return "never started"
	default:
		return strings.ToLower(string(rt.stateLocked()))
	}
}

// newMessageRecordLocked mints the next message record and its ref. The
// caller files it in rt.messages. Must be called with rt.mu held.
func (rt *AgentRuntime) newMessageRecordLocked(text string, content []*LLMContentBlock, origin *LLMMessageOrigin, senderKey string, deliveryHint AgentMessageDelivery) (*agentMessageRecord, string) {
	rec := &agentMessageRecord{
		text:          text,
		content:       content,
		origin:        origin,
		sender:        senderKey,
		deliveryHint:  deliveryHint,
		deliveryReady: make(chan struct{}),
		done:          make(chan struct{}),
	}
	rt.msgSeq++
	rec.seq = rt.msgSeq
	// The ref is the message's deterministic public identity within THIS
	// runtime: the record's key, what the attribution header shows, what a
	// reply's replyTo names, and the argument the pinned message chain
	// carries.
	messageHandle := messageRef(rec.seq)
	if origin != nil {
		origin.Ref = messageHandle
	}
	return rec, messageHandle
}

// finalizeDeliveryLocked records conclusive delivery evidence and wakes every
// reader. The first conclusion wins, making the record immutable. Must be
// called with rt.mu held.
func (rt *AgentRuntime) finalizeDeliveryLocked(rec *agentMessageRecord, delivery AgentMessageDelivery, err error) {
	select {
	case <-rec.deliveryReady:
		return
	default:
	}
	rec.delivery = delivery
	rec.deliveryErr = err
	close(rec.deliveryReady)
}

// resolveLocked finalizes a message record: reply/err become readable and
// every awaiter blocked on done unblocks. Idempotent — the first resolution
// wins. Must be called with rt.mu held; close never blocks, so holding the
// mutex here is safe.
func (rt *AgentRuntime) resolveLocked(rec *agentMessageRecord, reply string, err error) {
	if rec.resolved {
		return
	}
	// A message resolved before consumption (interrupt, stop, prompt-recording
	// failure) has conclusive negative delivery evidence. Do not fabricate a
	// successful classification from its enqueue-time hint.
	rt.finalizeDeliveryLocked(rec, "", err)
	rec.resolved = true
	rec.reply = reply
	rec.err = err
	close(rec.done)
}

func (rt *AgentRuntime) interruptedMessageError() error {
	return fmt.Errorf("agent %q interrupted before consuming this message: %w", rt.name, errAgentInterrupted)
}

// failMessage resolves a single record with an error, outside any held
// mutex — used when consuming a message fails before it joins a turn.
func (rt *AgentRuntime) failMessage(rec *agentMessageRecord, err error) {
	rt.mu.Lock()
	rt.transitionLocked(func() {
		rt.resolveLocked(rec, "", err)
	})
	rt.mu.Unlock()
}

// messageDelivery waits for the permanent record's conclusive delivery
// evidence. Canceling this read only detaches the waiter; the record remains
// pending and a later request can read the eventual immutable result.
//
// This is a blocking primitive like awaitMessage — a STEERED hint is only
// confirmed at the target's next step boundary, which a wedged target never
// reaches — so it registers a waits-for edge too (§4.5).
func (rt *AgentRuntime) messageDelivery(ctx context.Context, messageHandle string) (AgentMessageDelivery, error) {
	release, err := rt.beginMessageWait(ctx, messageHandle, "awaiting delivery of message")
	if err != nil {
		return "", err
	}
	defer release()
	for {
		rt.mu.Lock()
		rec, found := rt.messages[messageHandle]
		if !found {
			rt.mu.Unlock()
			return "", fmt.Errorf("agent %q has no record of this message", rt.name)
		}
		select {
		case <-rec.deliveryReady:
			delivery, err := rec.delivery, rec.deliveryErr
			rt.mu.Unlock()
			return delivery, err
		default:
		}
		ready := rec.deliveryReady
		rt.mu.Unlock()

		select {
		case <-ctx.Done():
			return "", context.Cause(ctx)
		case <-ready:
			// Conclusive: re-read the immutable result under the lock.
		}
	}
}

// awaitMessage blocks until the given message record resolves, returning
// its reply or error. Idempotent: records persist for the session, so a
// canceled request can re-await and read the same result, and concurrent
// awaiters share it. If the runtime reaches a tombstone while the record is
// still unresolved (a FAILED loop leaves unconsumed mail queued for a
// resume to drain), awaiting projects that context instead of blocking
// forever — without resolving the record, so a later resume can still
// consume the message and a re-await then reads its real reply.
func (rt *AgentRuntime) awaitMessage(ctx context.Context, messageHandle string) (string, error) {
	release, err := rt.beginMessageWait(ctx, messageHandle, "awaiting the reply to message")
	if err != nil {
		return "", err
	}
	defer release()
	for {
		rt.mu.Lock()
		rec, found := rt.messages[messageHandle]
		if !found {
			rt.mu.Unlock()
			return "", fmt.Errorf("agent %q has no record of this message", rt.name)
		}
		if rec.resolved {
			reply, err := rec.reply, rec.err
			rt.mu.Unlock()
			return reply, err
		}
		if rt.done {
			loopErr := rt.loopErr
			rt.mu.Unlock()
			if loopErr != nil {
				return "", fmt.Errorf("agent %q failed before consuming this message: %w", rt.name, loopErr)
			}
			return "", fmt.Errorf("agent %q stopped before consuming this message", rt.name)
		}
		done := rec.done
		ch := rt.stateChanged
		rt.mu.Unlock()

		select {
		case <-ctx.Done():
			return "", context.Cause(ctx)
		case <-done:
			// Resolved: re-read under the lock.
		case <-ch:
			// Fact transition (possibly to a terminal state): re-check.
		}
	}
}

func (rec *agentMessageRecord) selector(receiverKey string) (dagql.Selector, error) {
	sel := dagql.Selector{
		Field: "withPrompt",
		Args:  []dagql.NamedInput{{Name: "prompt", Value: dagql.NewString(rec.text)}},
	}
	if len(rec.content) > 0 {
		inputs, err := contentBlockInputs(prependMessageText(rec.text, rec.content))
		if err != nil {
			return dagql.Selector{}, err
		}
		sel = dagql.Selector{
			Field: "withContent",
			Args:  []dagql.NamedInput{{Name: "content", Value: inputs}},
		}
	}
	// Keep plain user prompts and self-sends byte-stable; retain attribution
	// and reply pairing for both prompt and content selectors.
	if origin := rec.origin; origin != nil && !originOmittedFromChain(origin, rec.sender, receiverKey) {
		originArg, err := originInput(origin)
		if err != nil {
			return dagql.Selector{}, err
		}
		sel.Args = append(sel.Args, dagql.NamedInput{Name: "origin", Value: dagql.Opt(originArg)})
	}
	return sel, nil
}

// drainMailbox consumes every queued message into the current turn: each is
// recorded as a real withPrompt or withContent Select on the committed conversation —
// the honest-chain discipline: a message that influences the agent appears
// in its history exactly as the model saw it (design §3.2, influence ⇔
// append) — committed as the new snapshot, and marked consumed by the
// in-flight turn. The entry mutex is never held across a Select.
func (rt *AgentRuntime) drainMailbox(ctx context.Context) error {
	for {
		rt.mu.Lock()
		if err := ctx.Err(); err != nil {
			// Canceled: surface the context error; the loop's caller treats
			// it as a stop, not a failure.
			rt.mu.Unlock()
			return err
		}
		if rt.stopRequested || rt.paused || rt.edit != nil || len(rt.mailbox) == 0 {
			// Stop settles the queue itself; pause parks without draining
			// (pause takes priority over pending work).
			rt.mu.Unlock()
			return nil
		}
		if rec := rt.messages[rt.mailbox[0]]; rec != nil && rec.passive && !rt.willStepLocked() {
			// Passive mail only joins a step the loop takes anyway. With no
			// pending input and no wake-bearing mail behind it, committing it
			// would itself force a step: leave it for settlement to expire.
			rt.mu.Unlock()
			return nil
		}
		messageHandle := rt.mailbox[0]
		rt.mailbox = rt.mailbox[1:]
		// The pop empties the mailbox before the turn opens; draining keeps
		// the projection RUNNING across the unlocked withPrompt Select
		// below. No transition fires: the projection reads RUNNING both
		// before (mailbox non-empty) and after (draining) this mutation.
		rt.draining = true
		rec := rt.messages[messageHandle]
		inst := rt.last
		interruptSeq := rt.interruptSeq
		rt.mu.Unlock()

		srv, err := CurrentDagqlServer(ctx)
		if err != nil {
			rt.failMessage(rec, err)
			return err
		}
		selector, err := rec.selector(rt.key)
		if err != nil {
			rt.failMessage(rec, err)
			return err
		}
		var next dagql.ObjectResult[*LLM]
		if err := srv.Select(ctx, inst, &next, selector); err != nil {
			// The message was popped but never joined the turn: resolve
			// it with the failure rather than leaving awaiters to hang on
			// a record nothing will ever touch again.
			err = fmt.Errorf("record message as prompt: %w", err)
			rt.failMessage(rec, err)
			return err
		}

		rt.mu.Lock()
		if rt.interruptSeq != interruptSeq {
			// Interrupt raced with the pure withPrompt Select after this record
			// left the mailbox. It never influenced the model and must follow the
			// rest of the discarded queue, not survive invisibly on the snapshot.
			rt.transitionLocked(func() {
				rt.draining = false
				if rec.passive {
					rt.expireLocked(rec, "the agent was interrupted")
				} else {
					rt.resolveLocked(rec, "", rt.interruptedMessageError())
				}
			})
			rt.mu.Unlock()
			continue
		}
		if rec.passive && (rt.paused || rt.stopRequested || ctx.Err() != nil) {
			// A pause or stop raced in after this passive record left the
			// mailbox: the turn will take no further step for it to join, so
			// it expires like the passive mail still queued, rather than
			// sitting on a suspended snapshot as if delivered.
			rt.transitionLocked(func() {
				rt.draining = false
				if rt.paused && !rt.stopRequested && ctx.Err() == nil {
					rt.expireLocked(rec, "the agent paused")
				} else {
					rt.expireLocked(rec, "the agent stopped")
				}
			})
			rt.mu.Unlock()
			continue
		}
		rt.transitionLocked(func() {
			// The provider-backed loop's successful withPrompt commit is the
			// conclusive step-boundary evidence for the classification captured
			// at enqueue. Harness-backed loops can use the same record helper when
			// correlated native lifecycle evidence arrives.
			rt.finalizeDeliveryLocked(rec, rec.deliveryHint, nil)
			rt.commitLast(ctx, next)
			rt.stepReply = nil
			rec.consumed = true
			rt.consumed = append(rt.consumed, rec)
			rt.draining = false
			rt.turnOpen = true
		})
		rt.mu.Unlock()
	}
}

// create initializes an inert entry before registry publication. The canonical
// control projection, not a synthetic loop span, publishes every fresh or
// restored dormant agent. No model loop is started by creation.
func (rt *AgentRuntime) create(ctx context.Context, state AgentState, loopErr string) {
	rt.spanCtx = agentTelemetryContext(ctx)
	rt.associateConversationLocked(ctx)
	switch state {
	case AgentStatePaused:
		rt.paused = true
	case AgentStateFailed:
		// FAILED projects from done + an error, so the error is a fact, not
		// a label: a resume retries from the snapshot, and mail queued
		// meanwhile projects this error rather than blocking. A restore with
		// no error text still has to hold one, or the projection would read
		// STOPPED and foreclose the retry.
		if loopErr == "" {
			loopErr = "failed in a previous session"
		}
		rt.done = true
		rt.loopErr = errors.New(loopErr)
	case AgentStateStopped:
		// A dormant tombstone. Only an EXPLICIT stop restores this way — a
		// session-teardown stop says nothing about what the user wanted, so a
		// client restores the state held before it (§3.1) and never asks for
		// STOPPED here. A later send or resume relaunches from rt.last.
		rt.done = true
		rt.sealed = true
		rt.stopRequested = true
		rt.stopReason = AgentStopExplicit
	}
	rt.lastEventState = rt.stateLocked()
}

// start launches an evaluation loop for a live entry, once. Subsequent calls
// are no-ops, as are calls on tombstones; Resume is the explicit relaunch path
// for failed and stopped entries.
func (rt *AgentRuntime) start(ctx context.Context) error {
	rt.mu.Lock()
	if rt.closing {
		rt.mu.Unlock()
		return errors.New("agent is closing")
	}
	if err := rt.abortedLocked(); err != nil {
		rt.mu.Unlock()
		return err
	}
	rt.activated = true
	if rt.started || rt.done {
		rt.mu.Unlock()
		return nil
	}
	// The loop must outlive this request: detach from the resolver's
	// cancellation but keep its values (query, dagql server, client
	// metadata), mirroring the detached service start (services.go).
	base, lease, err := engine.DetachClientScope(ctx, engine.ClientLeaseAgent, rt.key)
	if err != nil {
		rt.mu.Unlock()
		return fmt.Errorf("acquire agent client scope: %w", err)
	}
	loopCtx, cancel := context.WithCancelCause(base)
	rt.cancel = cancel
	rt.transitionLocked(func() {
		rt.started = true
	})
	rt.mu.Unlock()

	go func() {
		defer lease.Release()
		rt.loop(loopCtx)
	}()
	return nil
}

// errAgentInterrupted is the cancellation cause Interrupt uses on the
// in-flight step's context. The loop uses it to distinguish "step preempted
// by interrupt" — park PAUSED with the turn suspended and its consumed
// messages still pending — from "loop context canceled by stop or session
// teardown", which tombstones as STOPPED.
var errAgentInterrupted = errors.New("agent interrupted")

// errAgentEventDropped reports an event that found its subscriber STOPPED.
// Events never relaunch a runtime (hack/designs/agent-messaging.md §4.3) —
// resurrection-by-notification would undo an explicit dismissal — so the
// event is dropped, and the dispatcher treats this as a non-error.
var errAgentEventDropped = errors.New("agent event dropped: subscriber is stopped")

// agentLoopContext is the context an agent's evaluation loop runs under.
//
// It binds the agent, so the module calls the loop makes know which agent they
// serve (CallerAgent): the child->parent channel of design §3.1.
//
// It also marks the context as not composing. The loop's detached context keeps
// the client of whatever started it, which may be a module call made while
// another agent's spawn was composing (an entry that spawns a worker and sends
// it a task). Without the mark, composingAgentHandle would fall back to that
// call's record, and everything the loop spawns would name the composing agent
// as its parent instead of this one.
func agentLoopContext(ctx context.Context, self dagql.ObjectResult[*Agent]) context.Context {
	return WithComposingAgent(AgentToContext(ctx, self), "")
}

// restoredBindingContext marks the tool bindings a restored agent was
// restored with, so they load host-less (see LoadBoundObject), whichever
// client drives the loop. The bindings are read from the seed, which a
// restore fixes as the restored conversation; bindings the agent gains later
// load in the loop's own client, as for a fresh agent.
func (rt *AgentRuntime) restoredBindingContext(ctx context.Context) context.Context {
	rt.mu.Lock()
	restored, seed := rt.restored, rt.seed
	rt.mu.Unlock()
	if !restored || seed.Self() == nil || seed.Self().mcp == nil {
		return ctx
	}
	bindings, err := seed.Self().mcp.BoundToolBindings()
	if err != nil {
		slog.Warn("agent restore: cannot read restored tool bindings", "agent", rt.name, "error", err)
		return ctx
	}
	recipes := make(map[*call.ID]struct{}, len(bindings))
	for _, binding := range bindings {
		// Handle-form IDs name results held in this session, which loading
		// does not re-evaluate; only recipes are rebuilt.
		if binding.ID != nil && !binding.ID.IsHandle() {
			recipes[binding.ID] = struct{}{}
		}
	}
	return withRestoredBindings(ctx, recipes)
}

// loop is the agent's evaluation loop, run on a goroutine under a detached
// context. It mirrors LLM.Loop (core/llm.go) with the mailbox spliced in:
// drain queued messages onto the conversation (each recorded as a
// withPrompt Select), step while anything is pending — draining again at
// every step boundary, so mid-turn messages steer the in-flight turn — and
// when the turn ends, resolve every message it consumed with the turn's
// reply, then block in receive (state: IDLE) until mail or a stop arrives.
//
// A pause parks the loop in that same receive without draining or stepping,
// even mid-turn: the suspended turn (and any queued mail) waits for a
// resume, which wakes the loop to continue exactly where it left off.
//
//nolint:gocyclo
func (rt *AgentRuntime) loop(ctx context.Context) {
	// Bind the agent's own handle into the loop context: every Step below —
	// and thus every tool dispatched within one — descends from it. Covers the
	// Resume-retry relaunch too, which re-enters here on a fresh detached
	// context.
	ctx = agentLoopContext(ctx, rt.self)
	ctx = rt.restoredBindingContext(ctx)
	ctx, span := Tracer(ctx).Start(ctx, fmt.Sprintf("agent: %s", rt.name),
		agentSpanAttrs(ctx, rt.name, rt.self)...)

	// Publish a control revision for the loop's start: the state it starts
	// in, plus the digest of the conversation it is starting FROM — so an
	// agent that never steps still carries a resume anchor, and a consumer
	// needs no special case for its absence.
	// Everything after this point flows through transitionLocked, which
	// publishes on every change of the projection (design §3.3: telemetry is
	// the directory) and, via commitLast, on every commit.
	rt.mu.Lock()
	rt.spanCtx = agentTelemetryContext(ctx)
	rt.publishControlLocked()
	rt.mu.Unlock()

	var loopErr error
	defer func() {
		// Make a final failure part of the permanent conversation before waking
		// message awaiters. This gives the focused-agent TUI a durable error line
		// to render instead of racing the await's transient prompt error.
		emitAgentFailure(ctx, loopErr)

		rt.mu.Lock()
		rt.transitionLocked(func() {
			// Settle the mailbox in the same transition that makes the
			// tombstone observable, so no awaiter sees a terminal state
			// with records still apparently in flight. Passive mail never
			// queues for a retry or relaunch: it expires either way.
			if loopErr != nil {
				rt.expirePassiveLocked("the agent failed")
				// FAILED: messages consumed by the failed turn resolve with its
				// error. Unconsumed mail stays queued for a resume to pick up;
				// failure is conclusive QUEUED evidence because this loop can no
				// longer dispatch those records. awaitMessage projects the failure
				// from the tombstone meanwhile.
				for _, rec := range rt.consumed {
					rt.resolveLocked(rec, "", fmt.Errorf("agent %q failed during the turn that consumed this message: %w", rt.name, loopErr))
				}
				rt.consumed = nil
				for _, messageHandle := range rt.mailbox {
					if rec := rt.messages[messageHandle]; rec != nil {
						rt.finalizeDeliveryLocked(rec, AgentMessageQueued, nil)
					}
				}
			} else {
				// STOPPED: no turn will ever consume anything again, so
				// consumed and queued messages alike resolve with a stop
				// error.
				rt.expirePassiveLocked("the agent stopped")
				for _, rec := range rt.consumed {
					rt.resolveLocked(rec, "", fmt.Errorf("agent %q stopped before completing the turn that consumed this message", rt.name))
				}
				rt.consumed = nil
				for _, messageHandle := range rt.mailbox {
					if rec := rt.messages[messageHandle]; rec != nil {
						rt.resolveLocked(rec, "", fmt.Errorf("agent %q stopped before consuming this message", rt.name))
					}
				}
				rt.mailbox = nil
			}
			rt.stepping = false
			rt.stepCancel = nil
			rt.draining = false
			rt.turnOpen = false
			rt.done = true
			rt.loopErr = loopErr
		})
		rt.mu.Unlock()
		if loopErr != nil {
			span.SetStatus(codes.Error, loopErr.Error())
		}
		span.End()
	}()

	for {
		// Run the turn: drain queued mail into the conversation, then step
		// while anything is pending, draining again at every step boundary
		// — a message arriving mid-turn joins the in-flight turn (its
		// STEERED delivery evidence) rather than waiting behind it.
		for {
			rt.mu.Lock()
			if rt.stopRequested || ctx.Err() != nil {
				rt.mu.Unlock()
				return
			}
			if rt.paused || rt.edit != nil {
				// Pause takes priority over pending work: park without
				// draining or stepping, even mid-turn — a suspended turn
				// (turnOpen, pending input on the snapshot) waits for
				// resume to continue it.
				rt.mu.Unlock()
				break
			}
			rt.mu.Unlock()

			if err := rt.drainMailbox(ctx); err != nil {
				if ctx.Err() != nil {
					return
				}
				loopErr = err
				return
			}

			rt.mu.Lock()
			if rt.stopRequested || ctx.Err() != nil {
				rt.mu.Unlock()
				return
			}
			if rt.paused || rt.edit != nil {
				// A pause raced in during the drain: whatever was drained
				// already joined the turn; park before stepping.
				rt.mu.Unlock()
				break
			}
			inst := rt.last
			if rt.held || !inst.Self().HasPending() {
				// Nothing to step — or only input a reseed held for the
				// next turn, which a stray wake must not answer on its own.
				rt.mu.Unlock()
				break
			}
			// Each step gets its own cancellable context so Interrupt can
			// preempt just the step: the loop context stays alive, which is
			// exactly what distinguishes an interrupt from a stop below.
			stepCtx, stepCancel := context.WithCancelCause(ctx)
			rt.transitionLocked(func() {
				rt.turnOpen = true
				rt.stepping = true
				rt.stepCancel = stepCancel
			})
			rt.mu.Unlock()

			// Step selects through the dagql server carried by the resolver's
			// context (preserved by WithoutCancel above), so every committed
			// snapshot is an honest ID chain — the same mechanism LLM.Loop
			// uses.
			next, err := inst.Self().step(stepCtx, inst, llmStepOpts{agent: rt.self})
			// Read the cause before the cleanup cancel below overwrites it:
			// errAgentInterrupted means Interrupt preempted this step while
			// the loop context stayed alive.
			interrupted := errors.Is(context.Cause(stepCtx), errAgentInterrupted)
			stepCancel(nil)
			rt.mu.Lock()
			rt.transitionLocked(func() {
				// On failure keep the step busy until loop teardown settles its
				// message handles. A boundary editor must not race that teardown.
				if err == nil || interrupted {
					rt.stepping = false
				}
				rt.stepCancel = nil
				// Step returns the last successfully recorded state even on
				// error, so committing unconditionally preserves the
				// completed prefix (mirrors LLM.Loop).
				rt.commitLast(ctx, next)
				if err == nil && !next.Self().HasPending() {
					rt.captureStepReplyLocked()
				}
			})
			rt.mu.Unlock()
			if err != nil {
				if ctx.Err() != nil {
					// Loop context canceled (stop --kill or session
					// teardown): keep the prefix, end as STOPPED rather
					// than FAILED, mirroring LLM.Loop's interrupt
					// semantics.
					return
				}
				if interrupted {
					// Interrupt preempted the step: the completed prefix is
					// committed, the turn stays open with its consumed
					// messages pending (their input is still pending on the
					// snapshot), and Interrupt set paused — loop back to the
					// pause check and park. Resume re-steps the pending
					// input, continuing the turn.
					continue
				}
				loopErr = err
				return
			}
		}

		// Turn end — but a message that raced in since the final drain was
		// enqueued while the turn was still open (its delivery evidence
		// says STEERED), so it belongs to this turn: re-check the mailbox
		// under the same lock that would resolve it, and keep stepping
		// instead of resolving if anything is queued. This is what makes
		// STEERED truthful: enqueue and this check are serialized on
		// rt.mu, so a STEERED message is either already consumed or still
		// in the mailbox here, never silently deferred to the next turn.
		//
		// A paused park skips both: no turn resolution (a suspended turn
		// resolves only after resume completes it — pause never cuts a
		// turn short) and no mailbox continuation (queued mail waits for
		// resume too).
		if rt.continueTurnOrSettle(ctx) {
			continue
		}

		// Mailbox empty and turn complete (IDLE), or paused (PAUSED):
		// block in receive until an enqueue, a resume, or a stop request
		// pokes wake.
		select {
		case <-ctx.Done():
			return
		case <-rt.wake:
			// Re-check stop, pause, and the mailbox at the top of the loop.
		}
	}
}

// continueTurnOrSettle rechecks all runnable input at the settlement boundary.
// An editor can release its barrier after the inner loop decides to park but
// before this lock is acquired, so mailbox emptiness alone cannot end a turn.
func (rt *AgentRuntime) continueTurnOrSettle(ctx context.Context) bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	// Only wake-bearing mail keeps a turn going: passive mail joins a step
	// the turn takes anyway, and never extends one that is settling.
	if !rt.paused && rt.edit == nil && rt.willStepLocked() && !rt.stopRequested && ctx.Err() == nil {
		return true
	}
	if rt.edit != nil {
		// A boundary edit holds the turn open; it continues (and passive
		// mail may still join it) once the editor releases the barrier.
		return false
	}
	// Whatever ends the turn's stepping here, no further model step will
	// take passive mail: expire it in the same transition, so it is never
	// observably pending on a settled, paused, or stopping agent.
	why := "the turn settled without another model step"
	switch {
	case rt.stopRequested || ctx.Err() != nil:
		why = "the agent stopped"
	case rt.paused:
		why = "the agent paused"
	}
	if rt.turnOpen && !rt.paused {
		// Reply correlation follows every message through its complete turn.
		reply, _ := rt.turnReplyLocked()
		rt.transitionLocked(func() {
			for _, rec := range rt.consumed {
				rt.resolveLocked(rec, reply, nil)
			}
			rt.consumed = nil
			rt.turnOpen = false
			rt.expirePassiveLocked(why)
		})
	} else if rt.hasPassiveMailLocked() {
		rt.transitionLocked(func() {
			rt.expirePassiveLocked(why)
		})
	}
	return false
}

// hasPassiveMailLocked reports whether any passive message is still queued.
// Must be called with rt.mu held.
func (rt *AgentRuntime) hasPassiveMailLocked() bool {
	for _, messageHandle := range rt.mailbox {
		if rec := rt.messages[messageHandle]; rec != nil && rec.passive {
			return true
		}
	}
	return false
}

type agentConversationEdit struct {
	token    string
	ready    bool
	revision uint64
	expires  time.Time
	timer    *time.Timer
}

const agentConversationEditLease = 10 * time.Minute

// BeginConversationEdit reserves the next step/drain boundary without
// interrupting work or changing pause state. The caller chooses the token so
// cancellation before receiving the snapshot can still be followed by Abort.
// Repeating the same token renews the lease; a different editor is rejected.
// A fully stopped tombstone is editable without restarting it, so credentials
// and model selection can be repaired before a later explicit Send/Resume.
func (rt *AgentRuntime) BeginConversationEdit(ctx context.Context, token string) (dagql.ObjectResult[*LLM], error) {
	return rt.beginConversationEdit(ctx, token, agentConversationEditLease)
}

func (rt *AgentRuntime) beginConversationEdit(ctx context.Context, token string, lease time.Duration) (snapshot dagql.ObjectResult[*LLM], rerr error) {
	if token == "" {
		return snapshot, errors.New("conversation edit token is empty")
	}
	if rt.ars != nil {
		release, err := rt.ars.beginAgentWait(ctx, rt, "editing conversation")
		if err != nil {
			return snapshot, err
		}
		defer release()
	}
	rt.mu.Lock()
	if rt.closing || (rt.stopRequested && !rt.done) {
		rt.mu.Unlock()
		return snapshot, errors.New("agent is stopping or closing")
	}
	if rt.edit != nil && rt.edit.token != token {
		rt.mu.Unlock()
		return snapshot, errors.New("another conversation edit is in progress")
	}
	if rt.edit == nil {
		edit := &agentConversationEdit{token: token}
		rt.transitionLocked(func() { rt.edit = edit })
	}
	edit := rt.edit
	defer func() {
		if rerr != nil {
			rt.AbortConversationEdit(token)
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			rt.mu.Unlock()
			return snapshot, err
		}
		if rt.edit != edit {
			rt.mu.Unlock()
			return snapshot, errors.New("conversation edit was released or expired")
		}
		if rt.closing || (rt.stopRequested && !rt.done) {
			rt.mu.Unlock()
			return snapshot, errors.New("agent stopped while waiting for conversation edit")
		}
		if err := rt.abortedLocked(); err != nil {
			rt.mu.Unlock()
			return snapshot, err
		}
		if !rt.composing && !rt.stepping && !rt.draining {
			if !edit.ready {
				edit.ready, edit.revision = true, rt.lastRevision
			}
			// Waiting for a long build/step is bounded by the live request's
			// context, not the handed-out snapshot lease. Start (or renew) the
			// orphan protection only when there is a stable snapshot to edit.
			edit.expires = time.Now().Add(lease)
			if edit.timer == nil {
				edit.timer = time.AfterFunc(lease, func() {
					rt.mu.Lock()
					defer rt.mu.Unlock()
					if rt.edit == edit && !time.Now().Before(edit.expires) {
						rt.releaseConversationEditLocked()
					}
				})
			} else {
				edit.timer.Reset(lease)
			}
			snapshot = rt.last
			rt.mu.Unlock()
			return snapshot, nil
		}
		changed := rt.stateChanged
		rt.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-changed:
		}
		rt.mu.Lock()
	}
}

// CommitConversationEdit changes only conversation state. In particular the
// consumed message handles and open turn survive, so their response waiters
// still observe the eventual reply rather than a rewind/cancellation error.
func (rt *AgentRuntime) CommitConversationEdit(ctx context.Context, token string, next dagql.ObjectResult[*LLM]) error {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	edit := rt.edit
	if edit == nil || edit.token != token {
		return errors.New("conversation edit token is not active")
	}
	if edit.ready && !time.Now().Before(edit.expires) {
		rt.releaseConversationEditLocked()
		return errors.New("conversation edit expired")
	}
	if rt.closing || (rt.stopRequested && !rt.done) {
		return errors.New("agent is stopping or closing")
	}
	if !edit.ready || rt.stepping || rt.draining || rt.lastRevision != edit.revision {
		return errors.New("conversation changed before edit commit")
	}
	if next.Self() == nil {
		return errors.New("edited conversation is empty")
	}
	// A compacted summary on an idle agent leads the next user turn. It must
	// not wake the agent merely because it ends in a pending user message.
	// Hold only newly introduced idle input. Existing pending input may be a
	// failed step or an unstarted/paused seed that an explicit Resume must
	// still run; a route/effort edit must not silently change that contract.
	oldPending := rt.last.Self() != nil && rt.last.Self().HasPending()
	held := rt.held || (!rt.turnOpen && !oldPending)
	rt.transitionLocked(func() {
		rt.commitLast(ctx, next)
		rt.held = held && next.Self().HasPending()
	})
	rt.releaseConversationEditLocked()
	return nil
}

// AbortConversationEdit is idempotent and never releases another editor's
// token. It also serves as explicit cleanup when the caller cancels its UI.
func (rt *AgentRuntime) AbortConversationEdit(token string) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.edit != nil && rt.edit.token == token {
		rt.releaseConversationEditLocked()
	}
}

func (rt *AgentRuntime) releaseConversationEditLocked() {
	if rt.edit == nil {
		return
	}
	if rt.edit.timer != nil {
		rt.edit.timer.Stop()
	}
	rt.transitionLocked(func() { rt.edit = nil })
	// Never starts/restarts a loop or clears paused. Runnable loops simply
	// continue their existing turn; idle, failed, and paused agents stay so.
	select {
	case rt.wake <- struct{}{}:
	default:
	}
}

// Pause marks the runtime paused. The in-flight step (if any) completes;
// after that the loop parks without draining the mailbox or stepping, even
// if input is still pending — pause takes priority over pending work, so a
// mid-turn pause suspends the turn for resume to continue. Messages sent
// while paused enqueue with QUEUED delivery.
//
// Pausing a never-started agent leaves its (lazily created) entry paused,
// so a later start or send parks immediately. Pausing a FAILED tombstone is
// allowed — it only sets the flag; resume decides the retry. Pausing a
// STOPPED tombstone fails: a released runtime has nothing to pause.
func (rt *AgentRuntime) Pause() error {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.closing {
		return errors.New("agent is closing")
	}
	if rt.stateLocked() == AgentStateStopped {
		return fmt.Errorf("agent %q is stopped; a released runtime cannot be paused", rt.name)
	}
	if rt.paused {
		return nil
	}
	rt.transitionLocked(func() {
		rt.paused = true
		// Passive mail never waits behind a pause: a paused turn takes no
		// further model step until an explicit resume.
		rt.expirePassiveLocked("the agent paused")
	})
	return nil
}

// Interrupt preempts the in-flight step and pauses: it cancels the step's
// context (the completed prefix stays committed — Step returns the last
// recorded state on cancellation) and sets the paused flag. Messages already
// consumed into the interrupted turn stay pending, but unconsumed mailbox
// entries are discarded: they never influenced the model and Ctrl-C abandons
// queued follow-up input. Resume continues from the completed prefix and turn
// end resolves the consumed messages normally. On an idle, never-started, or
// FAILED agent there is no step to preempt, so interrupt degenerates to pause.
// Interrupting a STOPPED tombstone fails.
func (rt *AgentRuntime) Interrupt() error {
	rt.mu.Lock()
	if rt.closing {
		rt.mu.Unlock()
		return errors.New("agent is closing")
	}
	if rt.stateLocked() == AgentStateStopped {
		rt.mu.Unlock()
		return fmt.Errorf("agent %q is stopped; a released runtime cannot be interrupted", rt.name)
	}
	rt.transitionLocked(func() {
		rt.paused = true
		rt.interruptSeq++
		rt.expirePassiveLocked("the agent was interrupted")
		for _, messageHandle := range rt.mailbox {
			rec := rt.messages[messageHandle]
			rt.resolveLocked(rec, "", rt.interruptedMessageError())
		}
		rt.mailbox = nil
	})
	// Read the step cancel AFTER committing paused and discarding the queue,
	// under the same lock hold: once paused is set the loop starts no new step,
	// so this either targets the one step in flight or is nil (nothing to
	// preempt).
	stepCancel := rt.stepCancel
	rt.mu.Unlock()

	if stepCancel != nil {
		stepCancel(errAgentInterrupted)
	}
	return nil
}

// resetForRelaunchLocked clears the facts left by a completed loop while
// preserving its committed conversation and message history. The caller must
// launch a fresh loop after releasing rt.mu.
func (rt *AgentRuntime) resetForRelaunchLocked() {
	rt.started = false
	rt.stepping = false
	rt.turnOpen = false
	rt.paused = false
	rt.stopRequested = false
	rt.done = false
	rt.sealed = false
	rt.stopReason = ""
	rt.loopErr = nil
	rt.cancel = nil
	rt.stepCancel = nil
}

// Resume clears the paused flag and wakes the loop: the suspended turn (if
// any) continues from the last committed step, and queued mail drains.
//
// On a FAILED tombstone, resume retries (design §3.5, supervision-lite):
// the loop relaunches from the last committed snapshot — the failed step's
// input is still pending on it, so the loop naturally retries the step, and
// QUEUED mail drains into the turn. A STOPPED tombstone relaunches from the
// same preserved snapshot, keeping the instance and runtime entry. A
// never-started agent's loop is started, so a seed with pending input steps
// it. Input a Reseed held stays held: it leads the next message rather than
// being answered on its own. On a running or idle non-paused agent resume is a
// no-op. An entry whose initial composition failed is refused: its tombstone
// holds only the provisional seed.
func (rt *AgentRuntime) Resume(ctx context.Context) error {
	rt.mu.Lock()
	if rt.closing {
		rt.mu.Unlock()
		return errors.New("agent is closing")
	}
	if err := rt.abortedLocked(); err != nil {
		rt.mu.Unlock()
		return err
	}
	rt.activated = true
	switch rt.stateLocked() {
	case AgentStateStopped, AgentStateFailed:
		// Relaunch from the last committed snapshot. FAILED retries its
		// pending step; STOPPED may have no pending input and simply idle until
		// the resume-first caller follows with send.
		base, lease, err := engine.DetachClientScope(ctx, engine.ClientLeaseAgent, rt.key)
		if err != nil {
			rt.mu.Unlock()
			return fmt.Errorf("acquire resumed agent client scope: %w", err)
		}
		loopCtx, cancel := context.WithCancelCause(base)
		rt.transitionLocked(func() {
			rt.resetForRelaunchLocked()
			// A FAILED (or killed) tombstone can hold a suspended turn:
			// the failed step's input is still pending on the committed
			// snapshot, and the relaunched loop will step it. Restore the
			// suspended-turn fact the tombstone reset erased, so the
			// projection claims RUNNING across the relaunch window — a
			// transient IDLE here fired a stale idle event carrying the
			// PREVIOUS turn's reply, and let a racing send hint STARTED
			// for a message that in fact steers the retried turn.
			if last := rt.last.Self(); last != nil && last.HasPending() && !rt.held {
				rt.turnOpen = true
			}
			rt.cancel = cancel
			rt.started = true
		})
		rt.mu.Unlock()
		go func() {
			defer lease.Release()
			rt.loop(loopCtx)
		}()
		return nil
	}
	if rt.paused {
		rt.transitionLocked(func() {
			rt.paused = false
		})
	}
	started := rt.started
	rt.mu.Unlock()

	if !started {
		// Never started: there is no parked loop to wake. Launch it; it
		// steps whatever input the seed holds, then idles.
		return rt.start(ctx)
	}

	// Wake the parked loop; it re-checks the facts (suspended turn, queued
	// mail) and continues where the pause left off.
	select {
	case rt.wake <- struct{}{}:
	default:
	}
	return nil
}

// Reseed commits the given conversation as the entry's committed history.
// Queued mail stays queued (and drains onto the NEW conversation when a turn
// next opens — a message is addressed to the agent, not to a particular
// history), and a FAILED tombstone keeps its error, so resume retries from the
// new conversation.
//
// A paused suspended turn is the one deliberate exception to "touching nothing
// else": reseed abandons that turn, resolving the messages it consumed and
// clearing turnOpen before committing next. This is the rewind primitive used
// by inline prompt editing — Interrupt first parks the step and discards its
// unconsumed mailbox, then reseed atomically cuts the consumed prompt and all
// later history from the active conversation. The pause itself remains, so the
// edited prompt's send queues and Resume starts it from next.
//
// The guards exist because the swap races the loop's own commits otherwise: a
// step in flight (or a drain about to open a turn) commits a conversation
// derived from the one it read, and a swap between the read and the commit
// would be silently overwritten. So reseed requires the loop parked — idle,
// paused, failed, or never started. A non-paused suspended turn remains refused,
// and a stopped agent is refused until send or resume relaunches its loop.
//
// A conversation that ends in pending input is never stepped by the reseed
// itself: the input is HELD, the agent stays IDLE (or wherever it was), and the
// input leads the next message — a compaction or branch summary, or the tool
// results of a reply a branch kept, sit in front of the user's next message
// rather than being answered on their own. Resume leaves held input held, so
// a resume-then-send caller still gets a single turn opened by its message.
func (rt *AgentRuntime) Reseed(ctx context.Context, next dagql.ObjectResult[*LLM]) error {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.edit != nil {
		return errors.New("a boundary conversation edit is in progress")
	}
	if rt.closing {
		return errors.New("agent is closing")
	}
	if err := rt.abortedLocked(); err != nil {
		return err
	}
	switch rt.stateLocked() {
	case AgentStateStopped:
		return fmt.Errorf("agent %q is stopped; a released runtime's conversation cannot be replaced", rt.name)
	case AgentStateRunning:
		return fmt.Errorf("agent %q is mid-turn; wait for the turn to finish (or interrupt it) before reseeding", rt.name)
	}
	if rt.draining {
		// PAUSED can still have a popped prompt being recorded outside the
		// mutex. That drain must finish before replacing the history it read.
		return fmt.Errorf("agent %q is draining its mailbox; wait for the drain to finish before reseeding", rt.name)
	}
	if rt.turnOpen && !rt.paused {
		return fmt.Errorf("agent %q has a suspended turn; pause or interrupt it before reseeding", rt.name)
	}
	rt.transitionLocked(func() {
		if rt.turnOpen {
			err := fmt.Errorf("agent %q rewound before completing the turn that consumed this message", rt.name)
			for _, rec := range rt.consumed {
				rt.resolveLocked(rec, "", err)
			}
			rt.consumed = nil
			rt.turnOpen = false
		}
		rt.publishRewindLocked(ctx, next)
		rt.stepReply = nil
		rt.commitLast(ctx, next)
		// Pending input on the new conversation is HELD: it leads the next
		// turn instead of being answered on its own.
		rt.held = next.Self() != nil && next.Self().HasPending()
	})
	return nil
}

// publishRewindLocked emits a rewind marker beneath the loop span when the
// conversation about to be committed is an ancestor of the one committed now
// — the shape inline prompt editing produces. Must be called with rt.mu held,
// BEFORE commitLast replaces rt.last: the marker records the conversation
// being abandoned, which only rt.last knows.
//
// The marker is what lets a transcript renderer show which messages the
// model no longer remembers (engine/telemetryattrs, AgentRewindFromDigestAttr).
// Like every other publication here it is best-effort: a conversation whose
// recipe cannot be rebuilt still reseeds, it just leaves no marker.
func (rt *AgentRuntime) publishRewindLocked(ctx context.Context, next dagql.ObjectResult[*LLM]) {
	if rt.spanCtx == nil {
		// The loop never started, so no message span was ever emitted and
		// there is nothing in a transcript to mark as abandoned.
		return
	}
	from, to, ok := rewindDigests(ctx, rt.last, next)
	if !ok {
		return
	}
	emitAgentRewind(rt.spanCtx, from, to)
}

// Stop ends the agent's loop and waits for the tombstone. Graceful stop
// (kill=false) lets an in-flight step finish before the loop ends; kill
// cancels the loop context immediately (the Step cancellation path already
// preserves the completed prefix). Idempotent on tombstones — though
// stopping a FAILED tombstone seals it: no resume will retry it anymore, so
// its queued mail settles with stop errors and its state projects STOPPED
// from then on.
//
// reason records who ended it (a caller, or session teardown) and rides the
// terminal control record: the projection is STOPPED either way, and only the
// reason lets a client restoring the trace tell a dismissal from a teardown.
func (rt *AgentRuntime) Stop(ctx context.Context, kill bool, cause error, reason AgentStopReason) error {
	if !kill && rt.ars != nil {
		// A graceful stop waits for the target's current tool call to return.
		// Refuse self-waits and cycles before requesting shutdown, so a
		// rejected call leaves the target running.
		release, err := rt.ars.beginAgentWait(ctx, rt, "stopping gracefully")
		if err != nil {
			return err
		}
		defer release()
	}
	rt.mu.Lock()
	if rt.controlClosed {
		rt.mu.Unlock()
		return nil
	}
	rt.releaseConversationEditLocked()
	if reason == AgentStopSession && rt.preTeardownState == "" {
		rt.preTeardownState = rt.stateLocked()
		rt.closing = true
	}
	if rt.done {
		if rt.stateLocked() == AgentStateFailed {
			// A FAILED tombstone still admits a resume-retry and may hold
			// QUEUED mail waiting on one. Stop forecloses the retry:
			// settle the queue in the same transition that seals the
			// tombstone, so no awaiter sees STOPPED with mail apparently
			// still in flight.
			rt.transitionLocked(func() {
				for _, messageHandle := range rt.mailbox {
					if rec := rt.messages[messageHandle]; rec != nil {
						rt.resolveLocked(rec, "", fmt.Errorf("agent %q stopped before consuming this message", rt.name))
					}
				}
				rt.mailbox = nil
				rt.sealed = true
				rt.stopReason = reason
			})
		}
		rt.mu.Unlock()
		return nil
	}
	if !rt.started {
		// Never started: there is no loop to wind down, so stopping is a
		// pure transition to the tombstone. Settle any mail that raced in
		// through Send's enqueue-then-start window, so awaiters aren't
		// left projecting the terminal state themselves.
		rt.transitionLocked(func() {
			for _, messageHandle := range rt.mailbox {
				if rec := rt.messages[messageHandle]; rec != nil {
					rt.resolveLocked(rec, "", fmt.Errorf("agent %q stopped before consuming this message", rt.name))
				}
			}
			rt.mailbox = nil
			rt.stopRequested = true
			rt.stopReason = reason
			rt.done = true
		})
		rt.mu.Unlock()
		return nil
	}
	rt.transitionLocked(func() {
		rt.stopRequested = true
		// Recorded before the loop winds down, so the tombstone transition
		// the loop's own defer performs already carries the reason.
		rt.stopReason = reason
		// A stopping loop drains nothing more: passive mail is conclusively
		// undelivered now, not only once an in-flight step winds down.
		rt.expirePassiveLocked("the agent stopped")
	})
	cancel := rt.cancel
	rt.mu.Unlock()

	if kill {
		if cause == nil {
			cause = errors.New("agent killed")
		}
		cancel(cause)
	} else {
		// Wake the loop if it is idle; if it is mid-step, it re-checks
		// stopRequested at the next step boundary.
		select {
		case rt.wake <- struct{}{}:
		default:
		}
	}

	// Block until the loop has actually ended, so a stop followed by a state
	// read deterministically observes the tombstone.
	for {
		rt.mu.Lock()
		done := rt.done
		ch := rt.stateChanged
		rt.mu.Unlock()
		if done {
			return nil
		}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-ch:
		}
	}
}

// beginMessageWait registers a waits-for edge for a blocking read of one of
// this runtime's message records, naming the message by its short ref when
// the record is known. No-op (and never refused) for non-agent callers; see
// beginAgentWait.
func (rt *AgentRuntime) beginMessageWait(ctx context.Context, messageHandle, verb string) (func(), error) {
	if rt.ars == nil {
		// Unit-test runtimes constructed without a registry have no graph to
		// guard; every real entry is born through newRuntime.
		return func() {}, nil
	}
	rt.mu.Lock()
	why := verb
	if rec, found := rt.messages[messageHandle]; found && rec.seq > 0 {
		why = fmt.Sprintf("%s #%d", verb, rec.seq)
	}
	rt.mu.Unlock()
	return rt.ars.beginAgentWait(ctx, rt, why)
}

// WaitFor blocks until the entry's projected state equals want, returning
// immediately if it already does. STOPPED and FAILED are both dormant rather
// than terminal: resume or send can relaunch the same entry, so waiting for a
// later state remains valid until the caller cancels.
func (rt *AgentRuntime) WaitFor(ctx context.Context, want AgentState) error {
	if rt.ars != nil {
		release, err := rt.ars.beginAgentWait(ctx, rt, fmt.Sprintf("waiting for %s", want))
		if err != nil {
			return err
		}
		defer release()
	}
	for {
		rt.mu.Lock()
		cur := rt.stateLocked()
		ch := rt.stateChanged
		rt.mu.Unlock()

		if cur == want {
			return nil
		}

		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-ch:
		}
	}
}

// WaitSettled blocks until the entry's projected state is settled — IDLE,
// FAILED, or STOPPED — and returns which. This is the safe supervisor wait
// (hack/designs/agent-messaging.md §4.4): waitFor(IDLE) on an agent whose
// loop then fails hangs forever, because a FAILED projection never reaches
// IDLE on its own. A settled wait cannot hang on an outcome.
func (rt *AgentRuntime) WaitSettled(ctx context.Context) (AgentState, error) {
	if rt.ars != nil {
		release, err := rt.ars.beginAgentWait(ctx, rt, "waiting for it to settle")
		if err != nil {
			return "", err
		}
		defer release()
	}
	for {
		rt.mu.Lock()
		cur := rt.stateLocked()
		ch := rt.stateChanged
		rt.mu.Unlock()

		switch cur {
		case AgentStateIdle, AgentStateFailed, AgentStateStopped:
			return cur, nil
		}

		select {
		case <-ctx.Done():
			return "", context.Cause(ctx)
		case <-ch:
		}
	}
}
