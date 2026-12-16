package daggercmd

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"dagger.io/dagger/core"

	"github.com/charmbracelet/bubbles/key"

	"dagger.io/dagger"
	"github.com/dagger/dagger/core/modelcatalog"
	"github.com/dagger/dagger/dagql/idtui"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/slog"
	telemetry "github.com/dagger/otel-go"
)

// One conversation of an interactive session (hack/designs/async-agents.md
// §5.1).
//
// A session used to BE a conversation: one LLM value, one agent runtime, and
// every submit path inferring its destination from whichever turn happened to
// be in flight. Focus outlaws that inference -- a message belongs to the agent
// the user is looking at, never to the one that happens to be busy -- so the
// conversation is its own type here, and LLMSession (llm.go) becomes the owner
// that routes to it. Everything describing ONE conversation lives below;
// everything session-wide stays there.

// agentRuntime is the slice of the engine's Agent API a conversation drives.
//
// It exists so the two policies that decide correctness -- who a submitted
// message routes to, and whose business it is to stop a runtime -- are
// testable without an engine: a fake runtime records the verbs it was asked
// to perform, and the tests assert on the policy rather than on GraphQL.
type agentRuntime interface {
	// SendMessage enqueues a message, returning a handle on the turn that
	// consumes it. Never blocks on the turn itself.
	SendMessage(ctx context.Context, msg string) (agentMessage, error)
	// Resume un-parks a paused (or failed) runtime; a no-op otherwise.
	Resume(ctx context.Context) error
	// Interrupt preempts the in-flight step, keeping the completed prefix,
	// and parks the runtime PAUSED.
	Interrupt(ctx context.Context) error
	// State is the runtime's projected lifecycle state.
	State(ctx context.Context) (core.AgentState, error)
	// SnapshotID is the ID of the runtime's last committed conversation --
	// the honest chain the client re-roots on.
	SnapshotID(ctx context.Context) (core.ID, error)
	// Stop releases the runtime, leaving a readable tombstone.
	Stop(ctx context.Context) error
	// Reseed replaces the runtime's committed conversation in place,
	// keeping the instance -- the continuity path for wholesale LLM
	// replacements (compaction, workspace rebind, model change).
	Reseed(ctx context.Context, llm *core.LLM) error
}

// agentMessage is a handle on one enqueued message: its delivery evidence,
// and the reply of the turn that consumed it.
type agentMessage interface {
	Delivery(ctx context.Context) (core.AgentMessageDelivery, error)
	Response(ctx context.Context) (string, error)
}

// liveAgent binds a real engine Agent to the agentRuntime interface.
type liveAgent struct {
	dag   *dagger.Client
	agent *core.Agent
}

var _ agentRuntime = liveAgent{}

func (l liveAgent) SendMessage(ctx context.Context, msg string) (agentMessage, error) {
	// Send executes eagerly (it returns an ID scalar that the SDK loads as
	// the message) and the returned ID is pinned to the replayable
	// `…agent(handle:…)!message(ref:…)` chain, so a response read on the handle can be
	// canceled without losing it.
	message, err := l.agent.Send(ctx, msg)
	if err != nil {
		return nil, err
	}
	return message, nil
}

func (l liveAgent) Resume(ctx context.Context) error {
	_, err := l.agent.Resume(ctx)
	return err
}

func (l liveAgent) Interrupt(ctx context.Context) error {
	_, err := l.agent.Pause(ctx, core.AgentPauseOpts{Interrupt: true})
	return err
}

func (l liveAgent) State(ctx context.Context) (core.AgentState, error) {
	return l.agent.State(ctx)
}

// waitForAgentState is CLI plumbing for the exact PAUSED transition needed
// after an interrupt. Exact-state waiting is intentionally not public Agent
// API: it is easy for callers to wait forever when an agent settles elsewhere.
func waitForAgentState(ctx context.Context, rt agentRuntime, want core.AgentState) error {
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		state, err := rt.State(ctx)
		if err != nil {
			return err
		}
		if state == want {
			return nil
		}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-ticker.C:
		}
	}
}

func (l liveAgent) SnapshotID(ctx context.Context) (core.ID, error) {
	return l.agent.Snapshot().ID(ctx)
}

func (l liveAgent) Stop(ctx context.Context) error {
	_, err := l.agent.Stop(ctx)
	return err
}

func (l liveAgent) Reseed(ctx context.Context, llm *core.LLM) error {
	_, err := l.agent.Reseed(ctx, llm)
	return err
}

// sessionAgent is one conversation: its LLM value, the agent runtime backing
// its turns, and the per-conversation state the UI describes (model,
// references, auto-compact, context baselines).
//
// The session-wide plumbing it needs -- the dagger client, the frontend, the
// plumbing span -- lives on its owner.
type sessionAgent struct {
	session *LLMSession

	// llm is the conversation as an immutable value: the last committed
	// snapshot while a runtime drives it, and the seed before one exists.
	llmL     sync.RWMutex
	llm      *core.LLM
	model    string
	provider string

	// Serialize local prompt preparation, control edits and snapshot adoption.
	// Never held while waiting for a prompt's response.
	mutationOnce sync.Once
	mutationGate chan struct{}

	// name is the display label the roster shows. It carries no identity.
	name string

	// agentHandle is the runtime's spawn-minted runtime handle, learned when a
	// handle is bound. It is the roster's grouping key, so it is also how a
	// focus request coming back from the roster resolves to a conversation --
	// including the session's own, which must not be attached to twice.
	agentHandle string

	// agent is the runtime handle backing turns: created lazily on the first
	// prompt submit (spawned from llm), or bound by attaching to an agent
	// this session did not spawn. agentL guards the handle and the identity
	// beside it, and is held only for field access -- spawnL serializes the
	// engine round-trips that mint one.
	agent  agentRuntime
	agentL sync.Mutex
	spawnL sync.Mutex

	// owned records whether this session spawned the runtime, and is the
	// only thing that licenses stopping it. Set where a handle enters the
	// conversation, read where one leaves (detachAgent), so clearing a
	// conversation you merely attached to can never kill somebody else's
	// worker. It does NOT gate replacing the conversation in place
	// (reseedAgent): that keeps the runtime alive and is what the user asked
	// for by operating on the agent they focused.
	owned bool

	// attachedID is the encoded handle an attached conversation was rebuilt
	// from, kept so a re-attach recognises the same roster entry.
	attachedID string

	// turnCancel cancels the in-flight turn's response, non-nil only while
	// WithPrompt runs. It is per-conversation on purpose: Ctrl-C interrupts
	// the FOCUSED agent, which is not necessarily the one holding a turn.
	// pending buffers messages submitted while the turn was still opening,
	// before there was a runtime to send them to.
	turnCancel context.CancelCauseFunc
	turnDone   chan struct{}
	pending    []idtui.PromptInput
	turnL      sync.Mutex

	// refreshInFlight/refreshQueued coalesce UI refreshes triggered by step
	// boundaries (scheduleUIRefresh): a refresh makes several engine
	// round-trips, and an agent stepping faster than they complete must not
	// pile up goroutines -- at most one refresh runs, with at most one more
	// queued behind it. Guarded by refreshL.
	refreshInFlight bool
	refreshQueued   bool
	refreshL        sync.Mutex

	// refreshScopes are the engine-side scopes holding what refresh passes
	// obtained (see refreshUIFromRuntime). Guarded by refreshL.
	refreshScopes uiRefreshScopes

	// stepWG tracks asynchronous presentation callbacks. Rewind drains the old
	// turn's callbacks before publishing its edited state.
	stepWG sync.WaitGroup

	autoCompact  bool
	autoCompactL sync.Mutex

	// initialLLM is the base LLM to reset to on .clear, e.g. the workspace's
	// composed agent group as selected on startup (`dagger agent`). When nil,
	// .clear resets to a plain workspace-bound LLM. Its original workspace is
	// replaced with lastSyncedWorkspace on reset, preserving the composition
	// without resurrecting a stale checkpoint.
	initialLLM *core.LLM

	// tracedReset is captured once on attachment. Unlike the export baseline,
	// it never advances on Ctrl+S or reads the destination checkout on .clear.
	tracedReset *core.LLM

	// lastSyncedWorkspace is the immutable save/reload boundary in this
	// conversation's own history, not a mirror of the live checkout. Export
	// advances it without rebinding the LLM; reload captures the host instead.
	// Reset/clear reuse it. UI refreshes run asynchronously,
	// so every access is guarded by lastSyncedWorkspaceL.
	lastSyncedWorkspace  *core.Workspace
	lastSyncedWorkspaceL sync.RWMutex

	// syncOpL serializes explicit host synchronization (ExportChanges,
	// ResetWorkspace). Both take long enough that a user waiting with no
	// feedback used to mash ctrl+s/ctrl+u; a second operation must refuse
	// rather than race the first one's writes to the host checkout.
	syncOpL sync.Mutex

	// prevContextTokens is the cumulative prompt-token total (input + cache
	// reads + cache writes) observed after the previous turn, and
	// prevStepContext is that turn's own prompt size. Together they drive the
	// per-turn context growth shown in --debug mode (see reportContextUsage).
	prevContextTokens int
	prevStepContext   int

	// references tracks the host paths the user has attached with @ this
	// conversation (see attachReferences). They are mounted read-only in the
	// LLM's workspace, shown in the "References" sidebar, and dropped on
	// .clear. Paths already inside the workspace are not tracked here: they
	// are rewritten to workspace-relative paths instead of being mounted.
	references []referenceInfo

	// tunnels tracks the URLs the user has attached with @ this conversation
	// (see attachTunnel). Each runs as a container-to-host tunnel on the
	// session network, with the prompt token rewritten to its engine-side
	// address; they share the "References" sidebar and are likewise dropped
	// on .clear. The services themselves keep running: they are cached
	// per-session, so a sibling conversation may be relying on the same one.
	tunnels []tunnelInfo
}

// errAgentInterrupted is the cancellation cause a Ctrl-C on this conversation
// uses, distinguishing "the user preempted this turn" from a canceled session.
var errAgentInterrupted = errors.New("interrupted")

// errAgentRewound cancels the client-side response when an in-place
// replacement of the conversation (inline-edit rewind, branch, /compact)
// abandons a turn. The shell suppresses it: unlike Ctrl-C, these are
// successful control operations that are about to replace the conversation.
var errAgentRewound = errors.New("rewound")

// agentDetachedError reports the fallback of a wholesale replacement: the
// runtime refused to adopt the new conversation in place, so the conversation
// was detached from it (stopping it only if this session owns it) and the
// next prompt will start a NEW agent from the replacement. It is surfaced to
// the user rather than swallowed, because a silent fallback forks a
// same-named duplicate agent on the next prompt.
type agentDetachedError struct {
	name string
	err  error
}

func (e *agentDetachedError) Error() string {
	return fmt.Sprintf("could not replace %s's conversation in place: %v (detached from it; the next prompt starts a new agent)", e.name, e.err)
}

func (e *agentDetachedError) Unwrap() error { return e.err }

// agentInterruptGrace bounds how long an interrupt waits for the preempted
// step to land (the agent parks PAUSED once it does) before giving up and
// snapshotting whatever prefix is committed so far.
const (
	agentInterruptGrace = 15 * time.Second
	sessionTitleTimeout = 15 * time.Second
)

// GenerateSessionTitle asks a stripped, lightweight copy of the conversation's
// LLM to name the session from its first request. It deliberately excludes the
// conversation's history and system prompts, caps the loop to one short step,
// and never mutates the real conversation.
func (a *sessionAgent) GenerateSessionTitle(ctx context.Context, initialPrompt string) (string, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionTitleTimeout)
	defer cancel()

	titleLLM := a.llm.
		WithoutMessageHistory().
		WithoutSystemPrompts().
		WithoutDefaultSystemPrompt().
		WithSmallModel()

	prompt := fmt.Sprintf(`Create a concise title describing this Dagger agent session.
Use 3-7 words and no more than 60 characters. Return only the plain-text title,
with no quotation marks, label, explanation, or punctuation. Do not call tools.

<user-request>
%s
</user-request>`, initialPrompt)
	return titleLLM.
		WithSystemPrompt("You name coding-agent sessions. Follow the requested output format exactly.").
		WithPrompt(prompt).
		Loop(core.LLMLoopOpts{MaxSteps: 1, MaxTokens: 32}).
		LastReply(ctx)
}

func (s *LLMSession) newAgent(name string) *sessionAgent {
	return &sessionAgent{
		session:     s,
		name:        name,
		autoCompact: true,
	}
}

// Name is the conversation's display label.
func (a *sessionAgent) Name() string { return a.name }

// isTarget reports whether this conversation is the one the session's prompt
// currently addresses. The UI surfaces that describe a conversation -- status
// line, changes preview, references -- follow the target, so they refresh only
// from here.
func (a *sessionAgent) isTarget() bool {
	return a.session != nil && a.session.Target() == a
}

// uiActive reports whether this conversation should paint the
// conversation-scoped surfaces: it must be the target, and there must be a
// frontend to paint on (the routing policy is exercised without one).
func (a *sessionAgent) uiActive() bool {
	return a.isTarget() && a.session.frontend != nil
}

func (a *sessionAgent) ShouldAutocompact() bool {
	a.autoCompactL.Lock()
	defer a.autoCompactL.Unlock()
	return a.autoCompact
}

func (a *sessionAgent) ToggleAutocompact() {
	a.autoCompactL.Lock()
	a.autoCompact = !a.autoCompact
	a.autoCompactL.Unlock()
	// Refresh the status line so its "(auto)" tag reflects the new state.
	// Done after releasing autoCompactL, since updateStatusLine reads it back
	// via ShouldAutocompact.
	if a.llm != nil {
		if err := a.updateStatusLine(a.llm); err != nil {
			slog.Error("failed to update status line after toggling auto-compact", "error", err)
		}
	}
}

func (a *sessionAgent) lastSynced() *core.Workspace {
	a.lastSyncedWorkspaceL.RLock()
	defer a.lastSyncedWorkspaceL.RUnlock()
	return a.lastSyncedWorkspace
}

func (a *sessionAgent) setLastSynced(workspace *core.Workspace) {
	a.lastSyncedWorkspaceL.Lock()
	a.lastSyncedWorkspace = workspace
	a.lastSyncedWorkspaceL.Unlock()
}

// setInitialLLM installs the composition selected when prompt mode starts and
// records its workspace as the conversation's first synchronization baseline.
// Install it before any status reads, without capturing a temporary workspace.
func (a *sessionAgent) setInitialLLM(llm *core.LLM) error {
	a.initialLLM = llm
	workspace := llm.Workspace()
	if id, err := workspace.ID(a.session.plumbingCtx); err != nil {
		// Trace restore deliberately starts from an unbound base. It is still the
		// reset composition, but it cannot serve as a comparison baseline; the
		// restored snapshot (or a later explicit sync) supplies one instead.
		slog.Debug("starting LLM has no workspace synchronization baseline", "error", err)
		workspace = nil
	} else {
		workspace = core.Ref[*core.Workspace](core.NewQuery(a.session.dag), id)
	}
	return a.updateSyncedLLM(llm, workspace)
}

// updateSyncedLLM replaces the conversation and advances its synchronization
// baseline under the same lock used by asynchronous UI refreshes. The lock is
// held across updateLLM because it schedules a refresh before returning; that
// refresh must not race the baseline pointer update.
func (a *sessionAgent) updateSyncedLLM(llm *core.LLM, workspace *core.Workspace) error {
	a.lastSyncedWorkspaceL.Lock()
	defer a.lastSyncedWorkspaceL.Unlock()
	err := a.updateLLM(llm)
	var detached *agentDetachedError
	if err != nil && !errors.As(err, &detached) {
		return err
	}
	// A detached conversation still adopted the new value; only its runtime
	// was left behind, so the baseline advances with it.
	a.lastSyncedWorkspace = workspace
	return err
}

func (a *sessionAgent) reset() error {
	return a.updateLLM(a.resetLLM())
}

func (a *sessionAgent) resetLLM() *core.LLM {
	current, model := a.llmSnapshot()
	if a.tracedReset != nil {
		llm := a.tracedReset
		if model.Model != "" {
			llm = llm.WithModel(model.Model, core.LLMWithModelOpts{Provider: model.Provider})
		}
		return llm
	}
	// Reset to the initially selected agent group (e.g. `dagger agent`), if
	// any, so .clear returns to those agents rather than a blank LLM. Preserve
	// the currently selected model, but bind the original composition to the
	// latest synchronized checkpoint rather than its original workspace.
	dag := a.session.dag
	baseline := a.lastSynced()
	if baseline == nil && current != nil {
		// Attached and trace-restored conversations may not carry their original
		// synchronization checkpoint. Their current portable workspace is the
		// safest fallback when it is bound: it cannot compare unlike host roots.
		candidate := current.Workspace()
		if _, err := candidate.ID(a.session.plumbingCtx); err != nil {
			slog.Debug("current conversation has no workspace reset baseline", "error", err)
		} else {
			baseline = candidate
		}
	}
	var llm *core.LLM
	if a.initialLLM != nil {
		llm = a.initialLLM
		if model.Model != "" {
			llm = llm.WithModel(model.Model, core.LLMWithModelOpts{Provider: model.Provider})
		}
	} else {
		llm = core.NewQuery(dag).LLM(core.LLMOpts{Model: model.Model, Provider: model.Provider})
	}
	if baseline != nil {
		llm = llm.WithWorkspace(baseline)
	}
	return llm
}

// currentAgent returns the runtime backing this conversation's turns,
// spawning one from its LLM on first use. Spawn mints a unique instance per
// call -- the engine's guarantee that a fresh spawn can never resolve to an
// earlier agent's runtime (e.g. two .clear'd conversations with identical
// history) -- and returns the pinned runtime handle, so later verbs re-load a
// compact reference instead of replaying the whole conversation chain.
//
// The engine round-trips run under spawnL rather than agentL: agentL is taken
// by the render path (the roster reads the target's runtime handle on every
// frame), so holding it across a spawn would stall the UI for as long as the
// spawn takes.
func (a *sessionAgent) currentAgent(ctx context.Context) (agentRuntime, error) {
	a.spawnL.Lock()
	defer a.spawnL.Unlock()
	if rt := a.runtime(); rt != nil {
		return rt, nil
	}
	handle, err := a.llm.Spawn(ctx, core.LLMSpawnOpts{Name: a.name})
	if err != nil {
		return nil, err
	}
	// Learn the spawn-minted runtime handle: it is what the roster keys on, so
	// without it a focus request naming this very agent would attach a second
	// conversation to the runtime this one already drives. Best-effort: an
	// engine older than the field still spawns and prompts perfectly well, it
	// just cannot be correlated with its roster entry, so this must never
	// fail a turn.
	agentHandle, err := handle.Handle(ctx)
	if err != nil {
		slog.Debug("agent runtime handle unavailable; roster correlation disabled", "error", err)
		agentHandle = ""
	}
	rt := liveAgent{dag: a.session.dag, agent: handle}
	a.bindRuntime(rt, agentHandle, "", true)
	return rt, nil
}

// runtime returns the conversation's runtime handle, or nil when it has none
// yet (never prompted, or dropped by a wholesale LLM replacement).
func (a *sessionAgent) runtime() agentRuntime {
	a.agentL.Lock()
	defer a.agentL.Unlock()
	return a.agent
}

// bindRuntime binds an already-existing runtime to this conversation, e.g. one
// attached to from the roster. owned records whether stopping it is this
// session's business.
func (a *sessionAgent) bindRuntime(rt agentRuntime, agentHandle, attachedID string, owned bool) {
	a.agentL.Lock()
	defer a.agentL.Unlock()
	a.agent = rt
	a.agentHandle = agentHandle
	a.attachedID = attachedID
	a.owned = owned
}

// detachAgent unbinds the conversation's runtime, returning it only when this
// session spawned it. An attached runtime is somebody else's: forgetting it is
// the most this session may do.
func (a *sessionAgent) detachAgent() agentRuntime {
	a.agentL.Lock()
	defer a.agentL.Unlock()
	rt, owned := a.agent, a.owned
	a.agent = nil
	a.owned = false
	a.agentHandle = ""
	a.attachedID = ""
	if !owned {
		return nil
	}
	return rt
}

// dropAgent detaches the conversation from its runtime, stopping it in the
// background when the session owns it (best-effort; the tombstone stays
// readable) and merely forgetting it when it is attached. This is the
// FALLBACK for a wholesale LLM replacement, not the rule: updateLLM reseeds
// the bound runtime in place, owned or attached, and drops only when the
// engine refuses the swap (a running agent, an engine older than the verb).
// After a drop the next prompt submit spawns a fresh agent from the new
// value, so updateLLM reports the drop as an error instead of letting that
// duplicate appear silently.
func (a *sessionAgent) dropAgent() {
	rt := a.detachAgent()
	if rt == nil {
		return
	}
	go func() {
		if err := rt.Stop(a.session.plumbingCtx); err != nil {
			slog.Debug("failed to stop replaced agent", "error", err)
		}
	}()
}

// beginTurn publishes the cancel func of the turn now in flight, making this
// conversation interruptible and its turn able to absorb submitted messages.
//
// It is called at the START of a submit, not when the response opens: sending
// the prompt takes engine round-trips (compaction, spawn, send), and a message
// typed during that window must join THIS turn rather than open a rival one --
// a rival submit would re-run attachReferences and auto-compaction, either of
// which can replace the LLM wholesale and so stop the runtime mid-turn.
func (a *sessionAgent) beginTurn(cancel context.CancelCauseFunc) {
	a.turnL.Lock()
	a.turnCancel = cancel
	a.turnDone = make(chan struct{})
	a.turnL.Unlock()
}

func (a *sessionAgent) endTurn() {
	a.turnL.Lock()
	a.turnCancel = nil
	if a.turnDone != nil {
		close(a.turnDone)
		a.turnDone = nil
	}
	pending := a.pending
	a.pending = nil
	a.turnL.Unlock()
	// Anything still buffered was accepted for a turn that never got to send
	// it (an error before the runtime existed). Report rather than drop: the
	// user was told it landed.
	for _, msg := range pending {
		slog.Warn("message could not be delivered to the agent", "message", msg.Summary())
	}
}

// Submit hands a message to this conversation's in-flight turn, reporting
// whether there was one. The send is fire-and-forget: the engine records it
// immediately (absorbing it into the running turn at the next step boundary --
// STEERED -- or queuing it behind a pause), and its reply arrives within the
// same turn's response, so there is nothing further to wait on here.
//
// A turn that is still opening has no runtime to send to yet, so the message
// is buffered and flushed by the submit that opened it -- accepted either
// way, since the alternative is opening a rival turn on the same conversation.
func (a *sessionAgent) Submit(msg string) bool {
	return a.SubmitPrompt(idtui.PromptInput{Text: msg})
}

func (a *sessionAgent) SubmitPrompt(input idtui.PromptInput) bool {
	if input.Empty() {
		return false
	}
	a.turnL.Lock()
	if a.turnCancel == nil {
		a.turnL.Unlock()
		return false
	}
	input = input.Clone()
	rt := a.runtime()
	if rt == nil {
		a.pending = append(a.pending, input)
		a.turnL.Unlock()
		return true
	}
	a.turnL.Unlock()
	go a.sendPrompt(rt, input)
	return true
}

func (a *sessionAgent) sendPrompt(rt agentRuntime, input idtui.PromptInput) {
	handle, err := sendAgentPrompt(a.session.plumbingCtx, rt, input)
	if err != nil {
		slog.Error("failed to submit message to agent", "error", err)
		return
	}
	delivery, err := handle.Delivery(a.session.plumbingCtx)
	if err != nil {
		slog.Error("failed to read submitted message delivery", "error", err)
		return
	}
	slog.Debug("submitted mid-turn message", "delivery", delivery)
}

// flushPending sends the messages that arrived while the turn was still
// opening, in the order they were submitted and after the prompt that opened
// the turn.
func (a *sessionAgent) flushPending(rt agentRuntime) {
	a.turnL.Lock()
	pending := a.pending
	a.pending = nil
	a.turnL.Unlock()
	for _, msg := range pending {
		a.sendPrompt(rt, msg)
	}
}

// Interrupt preempts this conversation, reporting whether there was anything
// to preempt. It is what Ctrl-C means with a roster: the FOCUSED agent stops,
// which is not necessarily the agent holding a turn.
//
// With a turn in flight, canceling its response is enough -- WithPrompt then
// issues the server-side interrupt and re-roots on the kept prefix. Without
// one the runtime may still be working on its own (an attached agent), so it
// is interrupted directly -- but only if it is actually busy: interrupt on an
// idle agent is equivalent to pause, and Ctrl-C to clear a half-typed line
// must not park somebody's worker.
func (a *sessionAgent) Interrupt() bool {
	a.turnL.Lock()
	cancel := a.turnCancel
	if cancel != nil {
		// Messages accepted while the turn was still spawning have not reached
		// the runtime. Abandon them with the turn instead of letting a racing
		// flush send stale input after Ctrl-C (or warning from endTurn as though
		// delivery failed unexpectedly).
		a.pending = nil
	}
	a.turnL.Unlock()
	if cancel != nil {
		cancel(errAgentInterrupted)
		return true
	}
	rt := a.runtime()
	if rt == nil {
		return false
	}
	go a.interruptIfBusy(rt)
	return true
}

// Rewind abandons this conversation's active branch and replaces it with the
// immutable LLM state immediately before the prompt being edited. The turn is
// settled first (settleTurn): a client turn is canceled and allowed to finish
// its normal interrupt/snapshot cleanup; a runtime working independently is
// interrupted directly. The parked runtime is then reseeded in place, owned
// or attached -- the user is editing the agent they focused, so it stays the
// same instance and roster entry. Submitting the edited text therefore cannot
// join the old turn, and no background conversation is touched.
func (a *sessionAgent) Rewind(ctx context.Context, base *core.LLM) error {
	return a.withSettledRuntime(ctx, func(rt agentRuntime) error {
		if rt != nil {
			if err := rt.Reseed(ctx, base); err != nil {
				return err
			}
		}
		return a.setLLM(base)
	})
}

// rewindRuntime exercises the runtime-only half of Rewind under the same
// settlement and conversation guard, so routing and turn-ordering policy can be
// tested without a live dagger client.
//
// Unlike updateLLM, a refused reseed is NOT a reason to detach here: the edit
// is abandoned with the error and the conversation left exactly as it was,
// since the inline editor only exposes the old prompt once the rewind holds.
func (a *sessionAgent) rewindRuntime(ctx context.Context, base *core.LLM) error {
	return a.withSettledRuntime(ctx, func(rt agentRuntime) error {
		if rt != nil {
			return rt.Reseed(ctx, base)
		}
		return nil
	})
}

// settleTurn brings the conversation to rest before an explicit in-place
// replacement (rewind, branch, clear). The engine refuses to reseed a RUNNING agent,
// so a replacement issued mid-turn must first stop that turn:
//
//   - a client turn in flight (WithPrompt) is canceled with errAgentRewound
//     and awaited, so its own cleanup -- the server-side interrupt and the
//     re-root on the kept prefix -- lands before the replacement does;
//   - otherwise a runtime working on its own (an attached worker, say) is
//     interrupted directly and awaited until it parks PAUSED.
//
// The abandoned turn's presentation callbacks are drained either way.
func (a *sessionAgent) settleTurn(ctx context.Context) error {
	a.turnL.Lock()
	cancel := a.turnCancel
	done := a.turnDone
	if cancel != nil {
		a.pending = nil
	}
	a.turnL.Unlock()

	if cancel != nil {
		cancel(errAgentRewound)
		if done != nil {
			select {
			case <-ctx.Done():
				return context.Cause(ctx)
			case <-done:
			}
		}
	}
	// Cancellation during preparation can finish before the client turn reaches
	// its normal response/interrupt cleanup, yet still have spawned a runtime.
	// Recheck it after the turn settles rather than assuming it is already parked.
	if rt := a.runtime(); rt != nil {
		state, err := rt.State(ctx)
		if err != nil {
			return err
		}
		switch state {
		case core.AgentStateRunning, core.AgentStateWaitingInput:
			if err := rt.Interrupt(ctx); err != nil {
				return err
			}
			if err := waitForAgentState(ctx, rt, core.AgentStatePaused); err != nil {
				return err
			}
		}
	}

	// Drain the abandoned turn's presentation callbacks before exposing the
	// replacement.
	a.stepWG.Wait()
	return nil
}

// CompactInPlace summarizes the latest committed state at a step boundary. The
// engine preserves any active turn and resumes its existing work after commit;
// idle/paused agents remain idle/paused and no user message is injected.
func (a *sessionAgent) CompactInPlace(ctx context.Context) error {
	return a.editAtBoundary(ctx, "compact agent conversation", compactLLM)
}

// Branch replaces the conversation with an earlier state of it (target), IN
// PLACE like CompactInPlace. With summary.Summarize, the branch being
// abandoned is summarized first and the summary injected into the target, so
// context carries forward; a failed summary falls back to a plain branch.
//
// Like Pi's /tree and Claude Code's /rewind, a branch never starts a turn: the
// engine holds whatever the target leaves pending (the summary note, or the
// tool results of a reply the branch kept) to lead the user's next message.
// Nothing is resumed afterwards either, so a branch taken mid-turn leaves the
// interrupted agent parked until that next message.
func (a *sessionAgent) Branch(ctx context.Context, target *core.LLM, summary idtui.BranchSummary) error {
	return a.withSettledRuntime(ctx, func(rt agentRuntime) error {
		if summary.Summarize {
			if rt != nil {
				if err := a.syncFromAgentLocked(rt); err != nil {
					slog.Warn("failed to sync conversation before summarizing branch", "error", err)
				}
			}
			summaryText, err := a.BranchSummary(ctx, summary.CustomPrompt)
			if err != nil {
				slog.Error("failed to summarize old branch", "error", err)
			} else {
				target = target.WithPrompt(fmt.Sprintf(
					"The user explored a different conversation branch before returning here. Summary of that exploration:\n\n%s",
					summaryText,
				))
			}
		}
		return a.updateLLM(target)
	})
}

// interruptIfBusy preempts a runtime this session is not currently driving,
// after checking that it has work to preempt.
func (a *sessionAgent) interruptIfBusy(rt agentRuntime) {
	ctx, cancel := context.WithTimeout(
		context.WithoutCancel(a.session.plumbingCtx), agentInterruptGrace)
	defer cancel()
	state, err := rt.State(ctx)
	if err != nil {
		slog.Debug("could not read agent state for interrupt", "error", err)
		return
	}
	switch state {
	case core.AgentStateRunning, core.AgentStateWaitingInput:
		a.interruptAgent(rt)
	default:
		slog.Debug("nothing to interrupt", "state", state)
	}
}

// interruptAgent preempts the agent's in-flight step server-side. It runs on a
// fresh context (the turn's own context is already canceled by the time this
// is called from WithPrompt): Interrupt keeps every completed step and parks
// the agent PAUSED with the turn suspended -- the next prompt submit resumes
// it. The wait for PAUSED lets the canceled step land so the caller's snapshot
// reflects the final kept prefix (state projects RUNNING until then).
func (a *sessionAgent) interruptAgent(rt agentRuntime) {
	ctx, cancel := context.WithTimeout(
		context.WithoutCancel(a.session.plumbingCtx), agentInterruptGrace)
	defer cancel()
	if err := rt.Interrupt(ctx); err != nil {
		slog.Warn("failed to interrupt agent", "error", err)
		return
	}
	if err := waitForAgentState(ctx, rt, core.AgentStatePaused); err != nil {
		slog.Debug("interrupted agent did not park in time", "error", err)
	}
}

// syncFromAgent re-roots the conversation's LLM on the agent's last committed
// snapshot -- the honest, immutable conversation chain -- pinned by ID so the
// value stays put as the runtime advances. Unlike updateLLM this keeps the
// runtime handle: the snapshot is the agent's own progression, not a wholesale
// replacement.
func (a *sessionAgent) syncFromAgent(rt agentRuntime) error {
	unlock, err := a.lockConversation(a.session.plumbingCtx)
	if err != nil {
		return err
	}
	defer unlock()
	return a.syncFromAgentLocked(rt)
}

// syncFromAgentLocked is the snapshot/adoption half for callers that already
// hold the conversation gate across a larger replacement operation.
func (a *sessionAgent) syncFromAgentLocked(rt agentRuntime) error {
	snapID, err := rt.SnapshotID(a.session.plumbingCtx)
	if err != nil {
		return err
	}
	return a.setLLM(core.Ref[*core.LLM](core.NewQuery(a.session.dag), snapID))
}

// WithPrompt submits one prompt-mode message and blocks until the turn it
// opens (or joins) ends. The turn itself runs server-side in the Agent
// runtime: submit = send the message, resume the agent (a no-op unless a prior
// Ctrl-C parked it), then response the message's reply. Mid-turn submissions
// (Submit) and interrupts (Interrupt) act on that same runtime; when the turn
// ends the conversation's LLM is re-rooted on the agent's committed snapshot
// so history, /commands, and session saving keep operating on the honest
// chain.
func (a *sessionAgent) WithPrompt(ctx context.Context, input string) error {
	return a.WithPromptInput(ctx, idtui.PromptInput{Text: input})
}

func (a *sessionAgent) WithPromptInput(ctx context.Context, input idtui.PromptInput) error {
	input = input.Clone()
	// The turn's context is this conversation's own, so an interrupt aimed at
	// this agent stops this turn and no other. It is published before any of
	// the work below: from here on the conversation is busy, so a message
	// typed while the prompt is still being sent joins this turn instead of
	// opening a rival one.
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	a.beginTurn(cancel)
	defer a.endTurn()
	unlock, err := a.lockConversation(ctx)
	if err != nil {
		return err
	}
	preparing := true
	defer func() {
		if preparing {
			unlock()
		}
	}()

	// Resolve any @-references in the prompt: paths already inside the
	// workspace are rewritten to workspace-relative paths, other paths are
	// mounted read-only in the workspace, and URLs are remapped to
	// container-to-host tunnels — with the prompt annotated with the
	// resulting workspace locations and addresses.
	input.Text = a.attachReferences(a.session.plumbingCtx, input.Text)

	resolvedModel, err := a.llm.Model(a.session.plumbingCtx)
	if err != nil {
		return err
	}
	a.llmL.Lock()
	a.model = resolvedModel
	a.llmL.Unlock()

	// Check if we need to compact before adding the prompt.
	compacted, err := a.maybeAutoCompact(ctx)
	if err != nil {
		return fmt.Errorf("auto-compact: %w", err)
	}
	if compacted != a.llm {
		// Compaction rebuilt the conversation: that is a wholesale
		// replacement (different value digest), so reseed the agent with it
		// in place before prompting it below.
		if err := a.updateLLM(compacted); err != nil {
			return err
		}
	}

	rt, err := a.currentAgent(ctx)
	if err != nil {
		return err
	}

	// Enqueue the prompt on the record.
	msg, err := sendAgentPrompt(ctx, rt, input)
	if err != nil {
		return err
	}

	// Anything submitted while this turn was opening goes on the record
	// behind the prompt, in the order it was typed.
	a.flushPending(rt)

	// Un-park the agent: a no-op unless it is paused (a prior Ctrl-C
	// interrupt) or failed (resume retries), in which case the suspended turn
	// continues from its last committed step and the just-sent prompt drains
	// into it.
	if err := rt.Resume(a.session.plumbingCtx); err != nil {
		return err
	}

	preparing = false
	unlock()

	// Block until the turn that consumed the prompt ends.
	_, responseErr := msg.Response(ctx)

	if responseErr != nil && ctx.Err() != nil {
		// The response was canceled -- by Ctrl-C on this agent, or by the
		// session going away. Interrupt the agent server-side, keeping the
		// completed prefix. The turn stays open with the prompt pending; the
		// next submit's Resume continues it.
		a.interruptAgent(rt)
		// Report the cancellation as what it was, not as the transport's
		// canceled POST: a Ctrl-C surfaces as "interrupted" above the
		// prompt, and a canceled session stays context.Canceled so the turn
		// span is marked canceled rather than failed.
		if cause := context.Cause(ctx); cause != nil {
			responseErr = cause
		}
	}

	// Whether the turn ended with a reply, failed (the snapshot holds the
	// completed prefix; the next submit's Resume retries), or was
	// interrupted, re-root on the agent's committed snapshot so the rest of
	// the session reflects everything that actually happened.
	if err := a.syncFromAgent(rt); err != nil {
		if responseErr != nil {
			slog.Warn("failed to sync LLM from agent snapshot", "error", err)
			return responseErr
		}
		return err
	}

	// In --debug, surface how much this turn grew the context.
	current, _ := a.llmSnapshot()
	a.reportContextUsage(ctx, current)

	// Run post-turn presentation work (title generation), even across
	// interrupted turns.
	a.session.stepped(a)

	return responseErr
}

// updateLLM replaces the conversation's LLM wholesale -- prompt-turn snapshots
// go through setLLM instead. The conversation remains THE SAME agent: its
// bound runtime adopts the new conversation in place (Agent.reseed), keeping
// its identity, roster entry, and mailbox -- whether this session spawned it
// or attached to it. Every caller is an operation on the conversation the
// user is driving (/compact, branch, .clear, .model, auto-compaction of the
// turn they submitted, ...), so swapping it out from under them would be the
// surprise: detaching instead left the conversation mapped to no roster entry
// and the next prompt spawned a same-named duplicate.
//
// Detaching survives only as the fallback when the engine refuses the swap.
// The new value is still adopted locally, and an agentDetachedError tells the
// user the next prompt will start a new agent.
func (a *sessionAgent) updateLLM(llm *core.LLM) error {
	var detached error
	if err := a.reseedAgent(llm); err != nil {
		slog.Debug("could not reseed the agent; detaching from the runtime instead", "error", err)
		a.dropAgent()
		detached = &agentDetachedError{name: a.name, err: err}
	}
	if err := a.setLLM(llm); err != nil {
		return errors.Join(detached, err)
	}
	return detached
}

// reseedAgent pushes the replacement conversation into the runtime backing
// this conversation, keeping the instance -- same identity, same roster
// entry, same transcript. Returns an error when the swap did not happen; the
// caller decides the fallback (updateLLM detaches). A conversation with no
// runtime reports success with nothing to do: the next prompt submit packages
// the new value as a fresh agent anyway.
//
// Ownership does not enter into it: an attached runtime (a worker the user's
// own agent spawned, focused from the roster) is reseeded just like an owned
// one, because the user is deliberately operating on it. Ownership governs
// STOPPING (detachAgent), which reseeding never does.
func (a *sessionAgent) reseedAgent(llm *core.LLM) error {
	rt := a.runtime()
	if rt == nil {
		return nil
	}
	return rt.Reseed(a.session.plumbingCtx, llm)
}

func (a *sessionAgent) setLLM(llm *core.LLM) error {
	model, err := resolveCommandModel(a.session.plumbingCtx, llm)
	if err != nil {
		return err
	}
	a.adoptLLM(llm, model)
	return nil
}

func (a *sessionAgent) adoptLLM(llm *core.LLM, model modelSelection) {
	a.llmL.Lock()
	a.llm = llm
	a.model = model.Model
	a.provider = model.Provider
	a.llmL.Unlock()

	// Refresh the status line (and changes preview) so its token/cost/context
	// stats stay in sync with the LLM. Routing this through setLLM means
	// every operation that swaps the conversation's LLM -- prompt turns,
	// .clear, .compact, .model, branching, resuming -- keeps the status line
	// current without each call site having to remember to refresh it. The
	// repaint runs on the coalescing refresh goroutine: it costs a dozen
	// engine round-trips (the changes preview above all), and a turn that
	// paid for them synchronously kept the client's "working" indicator lit
	// well after the reply had landed.
	a.scheduleUIRefresh()
}

// reportContextUsage emits a --debug span showing this turn's context size (the
// full prompt sent to the model) and how much it grew since the previous turn,
// so context spikes (e.g. a tool dumping a huge result) are visible between
// turns. LLM.TokenUsage is cumulative over the message history, so its change
// since the previous turn is this turn's own prompt growth. Compaction resets
// the history (WithoutMessageHistory), dropping the cumulative total; a drop is
// treated as a fresh baseline rather than negative growth.
func (a *sessionAgent) reportContextUsage(ctx context.Context, llm *core.LLM) {
	if !debugFlag {
		return
	}
	plumbing := a.session.plumbingCtx
	usage := llm.TokenUsage()
	input, err := usage.InputTokens(plumbing)
	if err != nil {
		return
	}
	cacheReads, err := usage.CachedTokenReads(plumbing)
	if err != nil {
		return
	}
	cacheWrites, err := usage.CachedTokenWrites(plumbing)
	if err != nil {
		return
	}

	cumulative := input + cacheReads + cacheWrites
	stepContext := cumulative - a.prevContextTokens
	if stepContext < 0 {
		// Compaction reset the cumulative total; this step is the new baseline.
		stepContext = cumulative
	}
	growth := stepContext - a.prevStepContext
	a.prevContextTokens = cumulative
	a.prevStepContext = stepContext

	_, span := Tracer().Start(ctx, fmt.Sprintf("context %s tokens (%s)",
		fmtTokenCount(stepContext), fmtTokenGrowth(growth)),
		telemetry.Reveal())
	span.End()
}

// updateStatusLine refreshes the compact status line. During a live turn the
// frontend recomputes the token rollup and cost from live metrics (all models +
// sub-agents) at render time, so they stay current between turns; here we supply
// the model, subscription label, auto-compact state, context occupancy, and a
// token/cost snapshot read from the LLM object itself. That snapshot is the
// fallback the frontend renders before any metrics arrive — most visibly on
// load/resume, where the conversation has usage but no live metrics yet.
//
// It describes ONE conversation, so it no-ops unless this conversation is the
// one the prompt is pointed at: a status line following a background agent
// would be a status line lying about what the user is typing into.
func (a *sessionAgent) updateStatusLine(llm *core.LLM) error {
	return a.updateStatusLineIn(a.session.plumbingCtx, llm)
}

// updateStatusLineIn is updateStatusLine reading through plumbing, which a
// refresh pass marks with the scope that holds what it reads.
func (a *sessionAgent) updateStatusLineIn(plumbing context.Context, llm *core.LLM) error {
	if !a.uiActive() {
		return nil
	}
	contextTokens, err := llm.ContextTokens(plumbing)
	if err != nil {
		return err
	}

	_, selectedModel := a.llmSnapshot()
	statusData := idtui.StatusLineData{
		Model:             selectedModel.Model,
		SubscriptionLabel: a.session.subscriptionLabel(selectedModel.Provider),
		ContextPercent:    -1, // unknown by default
		AutoCompact:       a.ShouldAutocompact(),
	}

	// Seed the cumulative token rollup and cost straight from the LLM object so
	// the status line is populated immediately on load/resume, before any new
	// metrics arrive. During a live turn the frontend overrides these with the
	// live metric rollup (all models + sub-agents); this is the fallback that
	// keeps a resumed conversation from rendering an empty bar. Best-effort:
	// stats aren't worth failing a turn over.
	usage := llm.TokenUsage()
	statusData.InputTokens, _ = usage.InputTokens(plumbing)
	statusData.OutputTokens, _ = usage.OutputTokens(plumbing)
	statusData.CacheReads, _ = usage.CachedTokenReads(plumbing)
	statusData.CacheWrites, _ = usage.CachedTokenWrites(plumbing)
	if provider, err := llm.Provider(plumbing); err == nil {
		statusData.TotalCost = modelcatalog.Cost(provider, selectedModel.Model,
			int64(statusData.InputTokens), int64(statusData.OutputTokens),
			int64(statusData.CacheReads), int64(statusData.CacheWrites))
	}

	// The engine is the source of truth for the context window (backed by the
	// shared catwalk catalog); it reports 0 for uncatalogued/local models or an
	// older engine without the field.
	contextWindow, err := llm.ContextWindow(plumbing)
	if err != nil {
		contextWindow = 0
	}
	if contextWindow > 0 {
		statusData.ContextWindow = contextWindow
		if contextTokens > 0 {
			statusData.ContextPercent = float64(contextTokens) / float64(contextWindow) * 100
		}
	}
	a.session.frontend.SetStatusLine(statusData)

	// Best-effort: refresh the "Changes" preview from the workspace overlay diff.
	// Never fail a turn on a preview error (e.g. an unbound/rootless workspace).
	if err := a.updateChangesPreviewIn(plumbing, llm); err != nil {
		slog.Debug("could not refresh changes preview", "error", err)
	}

	return nil
}

// updateChangesPreview refreshes the "Changes" notification bubble with a
// summary of uncommitted edits above the workspace's HEAD and commits since
// the last-synced checkpoint. With unchanged history, edits are measured against
// the checkpoint so pre-existing or already-saved dirt is not reported as new
// work. Pressing ctrl+s exports edits and commits to the local Git workspace
// (see ExportChanges). When neither remains, the bubble is cleared.
func (a *sessionAgent) updateChangesPreview(llm *core.LLM) error {
	return a.updateChangesPreviewIn(a.session.plumbingCtx, llm)
}

// updateChangesPreviewIn is updateChangesPreview reading through plumbing,
// which a refresh pass marks with the scope that holds what it reads. The
// bubble's diffs load through it too, when the viewer shows them: what they
// name is held for as long as the bubble shows them (see uiRefreshScopes).
func (a *sessionAgent) updateChangesPreviewIn(plumbing context.Context, llm *core.LLM) error {
	if !a.uiActive() || llm == nil {
		return nil
	}
	workspace := llm.Workspace()
	// A genuinely unbound trace restore has no workspace state to preview. The
	// synchronization checkpoint is also our established bound/unbound marker;
	// skip the query rather than issuing one guaranteed to fail.
	baseline := a.lastSynced()
	if baseline == nil {
		a.setChangesSection(plumbing, idtui.SidebarSection{Title: "Changes"})
		return nil
	}
	preview, err := previewWorkspaceChanges(plumbing, a.session.dag, workspace, baseline)
	if err != nil {
		// Replace the bubble rather than leaving the previous preview up: it
		// described an earlier workspace and may advertise a save that no
		// longer applies. A switched workspace is a state, not a failure.
		a.setChangesSection(plumbing, changesPreviewFailure(err))
		var switched *workspaceSwitchedError
		if errors.As(err, &switched) {
			return nil
		}
		return err
	}
	if preview.empty() {
		a.setChangesSection(plumbing, idtui.SidebarSection{Title: "Changes"})
		return nil
	}
	a.setChangesSection(plumbing, idtui.SidebarSection{
		Title:       "Changes",
		ContentFunc: preview.render,
		KeyMap:      []key.Binding{changesSaveBinding, changesReloadBinding},
		Diffs:       preview.diffEntries(plumbing, a.session.dag),
	})
	return nil
}

// setChangesSection paints the Changes bubble, naming this conversation's
// runtime as the agent it describes, so the diff viewer can tell this agent's
// changes from those of the agent focus just left. The bubble replaces the
// one before it: what that one named is no longer shown, and what this one
// names was read through plumbing.
func (a *sessionAgent) setChangesSection(plumbing context.Context, section idtui.SidebarSection) {
	a.agentL.Lock()
	section.Agent = a.agentHandle
	a.agentL.Unlock()
	a.session.frontend.SetSidebarContent(section)
	a.refreshL.Lock()
	a.refreshScopes.changes.publish(plumbing)
	a.refreshL.Unlock()
}

// uiRefreshScopes are the engine-side scopes that hold what an agent's UI
// refresh passes obtained (engine.ResultScopeHeader), and which of them the
// UI still needs.
//
// A pass reads the agent's conversation and what the status line and the
// Changes bubble show of it, and a session would hold every result of every
// pass until it ends: a conversation per step, each with its own list of
// every message so far. So each pass reads under a scope of its own, and
// the next pass releases the scopes the UI has stopped using.
//
// The UI keeps two things a pass obtained, both naming results by ID: the
// Changes bubble's diffs, which load when the viewer shows them, and the
// shell's $agent. An ID the engine hands this client names a result in its
// cache and cannot be loaded once the result is gone, so the scope of the
// pass that published each stays until another pass has replaced it, and
// for one pass more, for a use that began just before the replacement.
type uiRefreshScopes struct {
	// changes and agentVar are the scopes behind the Changes bubble and
	// behind $agent.
	changes, agentVar publishedUIScope
	// held are the scopes of the passes made and not yet released, oldest
	// first.
	held []string
}

// publishedUIScope is the scope holding what something the UI shows names,
// and the one that held what it showed before.
type publishedUIScope struct {
	current, previous string
}

// publish records that what is shown now was read through plumbing.
func (p *publishedUIScope) publish(plumbing context.Context) {
	scope := engine.RequestResultScopeFromContext(plumbing).Claim
	if scope != p.current {
		p.previous, p.current = p.current, scope
	}
}

// uiRefreshPasses numbers the refresh passes of this process, to name their
// scopes.
var uiRefreshPasses atomic.Int64

// begin returns plumbing marked for a new pass: with a scope of its own for
// what it reads, and releasing the scopes of earlier passes that the UI no
// longer uses.
func (s *uiRefreshScopes) begin(plumbing context.Context) context.Context {
	var release, held []string
	for _, scope := range s.held {
		switch scope {
		case s.changes.current, s.changes.previous, s.agentVar.current, s.agentVar.previous:
			held = append(held, scope)
		default:
			release = append(release, scope)
		}
	}
	scope := fmt.Sprintf("ui-refresh/%d", uiRefreshPasses.Add(1))
	held = append(held, scope)
	s.held = held
	plumbing = engine.ContextWithResultScope(plumbing, scope)
	if len(release) > 0 {
		plumbing = engine.ContextWithResultScopeRelease(plumbing, release...)
	}
	return plumbing
}

// refreshUI re-renders the conversation-scoped surfaces for a conversation
// that has just become the target: the status line, changes preview and
// reference list all describe one conversation, so they follow focus.
//
// The status line and changes preview are painted from the runtime's LATEST
// committed snapshot (scheduleUIRefresh), not from a.llm: a.llm is re-rooted
// at turn boundaries, so for an agent mid-turn it describes the world as of
// the last turn -- and a focus switch must show what the agent has done since,
// not wait for the user to interact with it.
func (a *sessionAgent) refreshUI() error {
	a.updateReferencesPreview()
	a.scheduleUIRefresh()
	return nil
}

// scheduleUIRefresh repaints the status line and changes preview from the
// agent's last committed snapshot, in the background. It is called on every
// step boundary the trace reports for this agent (LLMSession.AgentStepped) and
// on focus, so the surfaces track the conversation step by step instead of
// turn by turn.
//
// Refreshes coalesce: one runs at a time, and however many step boundaries
// land while it runs collapse into a single follow-up pass, which reads the
// newest snapshot anyway.
func (a *sessionAgent) scheduleUIRefresh() {
	if !a.uiActive() {
		return
	}
	a.refreshL.Lock()
	if a.refreshInFlight {
		a.refreshQueued = true
		a.refreshL.Unlock()
		return
	}
	a.refreshInFlight = true
	a.refreshL.Unlock()
	go func() {
		for {
			a.refreshUIFromRuntime()
			a.refreshL.Lock()
			if !a.refreshQueued {
				a.refreshInFlight = false
				a.refreshL.Unlock()
				return
			}
			a.refreshQueued = false
			a.refreshL.Unlock()
		}
	}()
}

// refreshUIFromRuntime paints the status line (and changes preview) from the
// runtime's last committed snapshot, falling back to the conversation's own
// LLM value when no runtime exists yet. It deliberately does NOT re-root
// a.llm: the conversation value moves at turn boundaries (WithPrompt's
// syncFromAgent) and on focus/attach, where its single-writer discipline
// holds; this path only feeds the UI.
func (a *sessionAgent) refreshUIFromRuntime() {
	if !a.uiActive() {
		return
	}
	// What the pass reads, the engine holds under a scope of the pass's own
	// rather than for the rest of the session, and lets go of once the UI
	// has stopped using it (see uiRefreshScopes).
	a.refreshL.Lock()
	plumbing := a.refreshScopes.begin(a.session.plumbingCtx)
	a.refreshL.Unlock()
	llm := a.llm
	if rt := a.runtime(); rt != nil {
		snapID, err := rt.SnapshotID(plumbing)
		if err != nil {
			slog.Debug("could not read agent snapshot for UI refresh", "error", err)
		} else {
			llm = core.Ref[*core.LLM](core.NewQuery(a.session.dag), snapID)
		}
	}
	if llm == nil {
		return
	}
	if err := a.updateStatusLineIn(plumbing, llm); err != nil {
		slog.Debug("could not refresh status line", "error", err)
	}
	// $agent is a session-local reference, not a persistence recipe. Keep it
	// pointed at the focused conversation.
	if a.session.shell != nil {
		id, err := llm.ID(plumbing)
		if err != nil {
			slog.Debug("could not refresh $agent", "error", err)
			return
		}
		a.session.mu.Lock()
		assigned := a.session.target == a
		if assigned {
			a.session.shell.assignAgent(id)
		}
		a.session.mu.Unlock()
		if assigned {
			a.refreshL.Lock()
			a.refreshScopes.agentVar.publish(plumbing)
			a.refreshL.Unlock()
		}
	}
}

// busy reports whether this conversation has a turn in flight. Reload waits
// rather than replacing a workspace the agent is still editing. Save also waits
// for a turn boundary so a.llm describes the latest committed conversation state.
func (a *sessionAgent) busy() bool {
	a.turnL.Lock()
	defer a.turnL.Unlock()
	return a.turnCancel != nil
}

// ExportChanges contributes commits and pending edits since the last save to
// the live checkout. Saving advances the checkpoint, not the agent's workspace:
// host-side cherry-picks and unrelated work stay on the host until an explicit
// reload. Failed exports retain the checkpoint so the save can be retried.
func (a *sessionAgent) ExportChanges(ctx context.Context) (rerr error) {
	llm, _ := a.llmSnapshot()
	if llm == nil {
		return fmt.Errorf("no LLM session active")
	}
	if !a.syncOpL.TryLock() {
		return fmt.Errorf("another save/reload is already in progress")
	}
	defer a.syncOpL.Unlock()
	ctx, span := Tracer().Start(ctx, "saving changes to local checkout", telemetry.Reveal())
	defer telemetry.EndWithCause(span, &rerr)

	if a.busy() {
		return fmt.Errorf("agent is mid-turn; wait for it to finish (or interrupt with ctrl+c) before synchronizing")
	}
	root, _, ok := a.session.workspaceHostPaths(ctx)
	if !ok {
		return fmt.Errorf("saving requires a local checkout")
	}
	// Pin exactly what is exported. The save boundary remains in the agent's
	// history even when export cherry-picks its commits onto different host IDs.
	sourceID, err := llm.Workspace().ID(ctx)
	if err != nil {
		return err
	}
	source := core.Ref[*core.Workspace](core.NewQuery(a.session.dag), sourceID)
	if err := source.Export(ctx, core.WorkspaceExportOpts{
		Path: root,
		From: a.lastSynced(),
	}); err != nil {
		// The engine refuses to export a workspace unrelated to the checkout,
		// but with a Git-level reason; name the swap instead.
		return switchedWorkspace(ctx, source, err)
	}
	a.setLastSynced(source)
	a.scheduleUIRefresh()
	a.session.stepped(a)
	return nil
}

// ResetWorkspace discards the workspace's pending overlay edits, re-binding the
// LLM to the live workspace without exporting first.
// It is the ctrl+u action: conceptually the opposite direction of ctrl+s, it
// "uploads" the host's current state to the agent by throwing away the agent's
// accumulated changes rather than writing them out. Capture a fresh immutable
// baseline from the checkout; capture failure leaves the conversation unchanged.
// Bind it eagerly so binding failures surface here.
func (a *sessionAgent) ResetWorkspace(ctx context.Context) (rerr error) {
	if !a.syncOpL.TryLock() {
		return fmt.Errorf("another save/reload is already in progress")
	}
	defer a.syncOpL.Unlock()
	ctx, span := Tracer().Start(ctx, "reloading workspace from local checkout", telemetry.Reveal())
	defer telemetry.EndWithCause(span, &rerr)

	// Lock order is syncOpL -> conversation gate -> synchronization baseline.
	// Read the LLM only after a pending boundary edit has committed or aborted,
	// and retain the gate through reseed/adoption so reload cannot race its lease.
	unlock, err := a.lockConversation(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	llm, _ := a.llmSnapshot()
	if llm == nil {
		return fmt.Errorf("no LLM session active")
	}
	if a.busy() {
		return fmt.Errorf("agent is mid-turn; wait for it to finish (or interrupt with ctrl+c) before synchronizing")
	}
	baseline, err := snapshotWorkspace(ctx, a.session.dag)
	if err != nil {
		return err
	}
	reset, err := llm.WithWorkspace(baseline).Sync(ctx)
	if err != nil {
		return fmt.Errorf("reset workspace: %w", err)
	}
	if err := a.updateSyncedLLM(reset, baseline); err != nil {
		return err
	}
	a.session.stepped(a)
	return nil
}

const autoCompactReserveTokens = 16_384

// maybeAutoCompact checks whether the current context is inside the response
// reserve and automatically compacts if so.
func (a *sessionAgent) maybeAutoCompact(ctx context.Context) (_ *core.LLM, rerr error) {
	if !a.ShouldAutocompact() {
		return a.llm, nil
	}

	contextTokens, err := a.llm.ContextTokens(a.session.plumbingCtx)
	if err != nil {
		return nil, err
	}

	// The engine reports the model's context window (shared catwalk catalog);
	// 0 means uncatalogued/local, so we can't determine a threshold — skip.
	contextWindow, err := a.llm.ContextWindow(a.session.plumbingCtx)
	if err != nil || contextWindow <= 0 {
		return a.llm, nil
	}

	threshold := contextWindow - autoCompactReserveTokens
	if threshold <= 0 {
		threshold = int(float64(contextWindow) * 0.80)
	}

	if contextTokens > threshold {
		ctx, span := Tracer().Start(ctx, "auto-compacting LLM history", telemetry.Reveal())
		defer telemetry.EndWithCause(span, &rerr)
		return a.Compact(ctx)
	}

	return a.llm, nil
}

// Clear resets the conversation to its base LLM, dropping history and
// references.
//
// Undo remains disabled, but not for the original reason: interrupts used to
// be client-side context cancels that threw away a turn's partial progress
// (see https://github.com/dagger/dagger/pull/10765), which made a
// forked-session undo stack do more harm than good. Interrupts now happen
// server-side (Agent.interrupt) and preserve the completed prefix, so that
// rationale is gone -- re-enabling undo is a deliberate follow-up, not blocked
// on interrupt semantics anymore.
//
// The agent's runtime is reseeded with the cleared conversation in place, like
// any wholesale replacement; an attached runtime is never stopped.
func (a *sessionAgent) Clear(ctx context.Context) error {
	if err := a.settleTurn(ctx); err != nil {
		return err
	}
	unlock, err := a.lockConversation(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	next := a.resetLLM()
	model, err := resolveCommandModel(ctx, next)
	if err != nil {
		return err
	}
	if rt := a.runtime(); rt != nil {
		if err := rt.Reseed(ctx, next); err != nil {
			return err // failed clear never detaches or silently forks the agent
		}
	}
	a.adoptLLM(next, model)
	a.references = nil
	a.tunnels = nil
	a.updateReferencesPreview()
	return nil
}

func (a *sessionAgent) Compact(ctx context.Context) (*core.LLM, error) {
	llm, _ := a.llmSnapshot()
	return compactLLM(ctx, llm)
}

func compactLLM(ctx context.Context, llm *core.LLM) (_ *core.LLM, rerr error) {
	ctx, span := Tracer().Start(ctx, "compact", telemetry.Internal(), telemetry.Encapsulate())
	defer telemetry.EndWithCause(span, &rerr)

	compactedPrompt, err := llm.
		WithoutSystemPrompts().
		WithSystemPrompt("You are a helpful AI assistant tasked with summarizing conversations.").
		WithPrompt(compactPrompt).
		Loop().
		LastReply(ctx)
	if err != nil {
		return nil, err
	}

	return llm.
		WithoutMessageHistory().
		WithPrompt(fmt.Sprintf(
			"This session is being continued from a previous conversation that ran out of context. The conversation is summarized below:\n\n%s",
			compactedPrompt,
		)), nil
}

func (a *sessionAgent) History(ctx context.Context) error {
	llm, _ := a.llmSnapshot()
	transcript, err := llm.Transcript(ctx)
	if err != nil {
		return err
	}
	stdio := telemetry.SpanStdio(ctx, InstrumentationLibrary)
	fmt.Fprintln(stdio.Stdout, transcript)
	return nil
}

func (a *sessionAgent) Model(ctx context.Context, model string, opts ...core.LLMWithModelOpts) error {
	return a.editAtBoundary(ctx, "change agent model", func(_ context.Context, llm *core.LLM) (*core.LLM, error) {
		return llm.WithModel(model, opts...), nil
	})
}

// Effort changes the reasoning effort for the rest of the conversation,
// overriding any provider-configured default. "none" disables reasoning.
func (a *sessionAgent) Effort(ctx context.Context, effort string) error {
	return a.editAtBoundary(ctx, "change agent reasoning effort", func(ctx context.Context, llm *core.LLM) (*core.LLM, error) {
		next := llm.WithReasoningEffort(effort)
		// Validate before committing, so an invalid edit leaves the runtime alone.
		if _, err := next.ReasoningEffort(ctx); err != nil {
			return nil, err
		}
		return next, nil
	})
}

// BranchSummary generates a summary of the current conversation branch. It is
// used when branching to describe what was explored in the branch being
// abandoned, so the summary can be injected at the branch target.
//
// The conversation is serialized to plain text first (so the model treats it
// as data to summarize, not a conversation to continue), then passed to a
// fresh lightweight LLM call with a small output budget. If customInstructions
// is non-empty it is appended to the default prompt.
func (a *sessionAgent) BranchSummary(ctx context.Context, customInstructions string) (_ string, rerr error) {
	ctx, span := Tracer().Start(ctx, "branch summary", telemetry.Internal(), telemetry.Encapsulate())
	defer telemetry.EndWithCause(span, &rerr)

	conversationText, err := a.llm.Transcript(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to serialize history: %w", err)
	}
	// Budget the input to the model's actual context window; unknown models
	// (e.g. local endpoints) report null (decoded as 0) and get a
	// conservative fallback.
	contextWindow, err := a.llm.ContextWindow(ctx)
	if err != nil {
		contextWindow = 0
	}
	conversationText = trimConversationForSummary(conversationText, contextWindow)

	instructions := branchSummaryPrompt
	if customInstructions != "" {
		instructions += "\n\nAdditional focus: " + customInstructions
	}

	prompt := fmt.Sprintf("<conversation>\n%s\n</conversation>\n\n%s", conversationText, instructions)

	// Use a fresh LLM (no tools, no history) with a small output budget.
	summaryText, err := a.llm.
		WithoutMessageHistory().
		WithoutSystemPrompts().
		WithSystemPrompt("You are a context summarization assistant. Your task is to read a conversation between a user and an AI coding assistant, then produce a structured summary following the exact format specified. Do NOT continue the conversation. Do NOT respond to any questions in the conversation. ONLY output the structured summary.").
		WithPrompt(prompt).
		Loop(core.LLMLoopOpts{MaxSteps: 1, MaxTokens: 2048}).
		LastReply(ctx)
	if err != nil {
		return "", err
	}
	return summaryText, nil
}
