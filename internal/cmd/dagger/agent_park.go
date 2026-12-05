package daggercmd

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/dagql/idtui"
	"github.com/dagger/dagger/engine/agentcontrol"
	"github.com/dagger/dagger/engine/archive"
	"github.com/dagger/dagger/engine/client"
	"github.com/dagger/dagger/engine/slog"
	telemetry "github.com/dagger/otel-go"
	"go.opentelemetry.io/otel/trace"
)

// An interactive agent session does not hold its engine session open while
// nobody uses it. Once it has been idle for a while, the CLI closes the
// engine session ("parks" it) -- which lets the engine release everything
// the session held, its cache references above all -- and, when the user
// comes back, connects a new one under the same command span and re-hydrates
// the parked session's agents into it from the telemetry the frontend
// already holds ("rejoins"). It is `dagger agent --resume` without leaving
// the process or the trace.
//
// Parking is conservative: it waits until nothing is lost by it. Every agent
// is settled, nothing runs (no turn, no command, no service), no input is
// queued, and every conversation's work is saved to the checkout, since a
// rejoined conversation's save baseline is the state it was restored from.

const (
	// defaultAgentIdleDisconnect is how long a session stays connected with
	// nothing happening, by default.
	defaultAgentIdleDisconnect = 15 * time.Minute

	// agentParkRecheck is how soon a session that could not park when it
	// went idle is looked at again.
	agentParkRecheck = time.Minute

	// agentParkCheckTimeout bounds the engine round trips deciding whether
	// a session can park.
	agentParkCheckTimeout = time.Minute

	// agentArchiveWait bounds how long a rejoin waits for the engine to
	// finish archiving the parked session.
	agentArchiveWait = 30 * time.Second
)

// parkFrontend is what the parker needs from the frontend: the agents'
// control records and the call payloads to rebuild their conversations
// from, and whether a service is running.
type parkFrontend interface {
	idtui.AgentRestorer
	HasRunningService() bool
	// SetSessionParked keeps the roster from showing the agents a parked
	// session's teardown stops as stopped, until the rejoin restores them.
	SetSessionParked(sessionID string, parked bool)
}

// agentParker parks and rejoins one interactive agent session.
type agentParker struct {
	engine  *commandEngine
	handler *shellCallHandler
	fe      parkFrontend
	// ctx is the prompt's context, under the command's span: what a
	// rejoined session is set up under, whatever input woke it.
	ctx     context.Context
	traceID string
	idle    time.Duration

	// connMu serializes parking, rejoining, and work entering the engine.
	connMu sync.Mutex

	mu sync.Mutex
	// active counts the work in progress that entered the engine.
	active int
	// generation counts the work that started entering the engine, so that
	// a park can tell whether any did while it checked.
	generation uint64
	// parked is the ID of the engine session closed while idle; empty
	// while connected.
	parked  string
	timer   *time.Timer
	stopped bool
}

// newAgentParker returns the parker of the session handler drives, or nil
// when the session cannot park: its engine connection cannot be replaced,
// idle is not positive, or the frontend cannot restore agents.
func newAgentParker(ctx context.Context, eng *commandEngine, handler *shellCallHandler, idle time.Duration) *agentParker {
	if eng == nil || !eng.Reconnectable() || idle <= 0 {
		return nil
	}
	fe, ok := handler.frontend.(parkFrontend)
	if !ok {
		return nil
	}
	traceID := trace.SpanContextFromContext(ctx).TraceID()
	if !traceID.IsValid() {
		return nil
	}
	return &agentParker{
		engine:  eng,
		handler: handler,
		fe:      fe,
		ctx:     ctx,
		traceID: traceID.String(),
		idle:    idle,
	}
}

// engineGater is a frontend that starts engine work of its own (a span's
// terminal), which must hold the session open, and reconnect it, like the
// handler's.
type engineGater interface {
	SetEngineGate(func(context.Context) (*dagger.Client, func(), error))
}

// start starts counting idle time.
func (p *agentParker) start() {
	if gater, ok := p.fe.(engineGater); ok {
		gater.SetEngineGate(func(ctx context.Context) (*dagger.Client, func(), error) {
			leave, err := p.enter(ctx)
			if err != nil {
				return nil, nil, err
			}
			return p.handler.dag, leave, nil
		})
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.armLocked(p.idle)
}

// stop stops parking, for good.
func (p *agentParker) stop() {
	if gater, ok := p.fe.(engineGater); ok {
		gater.SetEngineGate(nil)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopped = true
	if p.timer != nil {
		p.timer.Stop()
	}
}

// isParked reports whether the engine session is closed while idle.
func (p *agentParker) isParked() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.parked != ""
}

func (p *agentParker) armLocked(d time.Duration) {
	if p.stopped {
		return
	}
	if p.timer != nil {
		p.timer.Stop()
	}
	p.timer = time.AfterFunc(d, p.tryPark)
}

// enter marks the start of work that needs the engine, rejoining first when
// the session is parked. The session does not park until the returned func
// is called.
func (p *agentParker) enter(ctx context.Context) (func(), error) {
	// Before waiting for connMu: a park whose checks are under way must not
	// close the session this work is about to use.
	p.mu.Lock()
	p.generation++
	p.mu.Unlock()
	p.connMu.Lock()
	defer p.connMu.Unlock()
	p.mu.Lock()
	parked := p.parked
	p.mu.Unlock()
	if parked != "" {
		if err := p.rejoin(ctx, parked); err != nil {
			return nil, err
		}
	}
	p.mu.Lock()
	p.active++
	if p.timer != nil {
		p.timer.Stop()
	}
	p.mu.Unlock()
	var once sync.Once
	return func() { once.Do(p.leave) }, nil
}

func (p *agentParker) leave() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.active--
	if p.active == 0 && p.parked == "" {
		p.armLocked(p.idle)
	}
}

// tryPark parks the session if it can, or looks again later.
//
// The checks run without connMu, so that input arriving meanwhile is not held
// up by them; any work entering since they started calls the park off.
func (p *agentParker) tryPark() {
	p.mu.Lock()
	if p.stopped || p.parked != "" || p.active > 0 {
		p.mu.Unlock()
		return
	}
	generation := p.generation
	p.mu.Unlock()
	sess := p.engine.Client()
	if sess == nil {
		return
	}
	// The checks' engine calls are plumbing, like the sidebar's.
	ctx, span := Tracer().Start(p.ctx, "checking whether the idle session can close", telemetry.Internal())
	ctx, cancel := context.WithTimeout(ctx, agentParkCheckTimeout)
	reason, retry := p.unparkable(ctx, sess.SessionID)
	cancel()
	span.End()
	if reason != "" {
		slog.Debug("keeping the idle engine session open", "reason", reason)
		p.mu.Lock()
		if p.active == 0 && p.generation == generation {
			p.armLocked(retry)
		}
		p.mu.Unlock()
		return
	}

	p.connMu.Lock()
	defer p.connMu.Unlock()
	p.mu.Lock()
	if p.stopped || p.parked != "" || p.active > 0 || p.generation != generation || p.engine.Client() != sess {
		// Something used the session since: it is not idle anymore.
		p.mu.Unlock()
		return
	}
	// Mark it parked before closing it: closing ends the session for good,
	// even when it reports an error, so the next input must rejoin.
	p.parked = sess.SessionID
	p.mu.Unlock()
	slog.Debug("closing the idle engine session", "session", sess.SessionID, "idle", p.idle)
	// What the hint printed at exit tells the user to resume from: decided
	// now, while the engine can still be asked.
	p.engine.noteResumable(resumeServable(p.ctx, archive.NewClient(client.EngineConn(sess)), p.traceID, cloudTraceConfigured))
	p.fe.SetSessionParked(sess.SessionID, true)
	if err := p.engine.Disconnect(); err != nil {
		slog.Warn("error closing the idle engine session", "error", err)
	}
}

// unparkable says why the session cannot park now, and when to look again;
// "" when it can.
func (p *agentParker) unparkable(ctx context.Context, sessionID string) (string, time.Duration) {
	h := p.handler
	s, err := h.llmMaybe()
	if err != nil || s == nil || !s.Resumable() {
		return "no agent to restore", agentParkRecheck
	}
	h.queuedMsgMu.Lock()
	queued := len(h.queuedCommands) > 0 || !h.queuedMsg.Empty()
	h.queuedMsgMu.Unlock()
	if queued {
		return "input is queued", agentParkRecheck
	}
	if p.fe.HasRunningService() {
		// Closing the session would stop it, under whoever relies on it.
		return "a service is running", agentParkRecheck
	}

	agents, _ := parkedAgents(p.fe, sessionID, p.traceID)
	if len(agents) == 0 {
		return "no agent records yet", agentParkRecheck
	}
	recorded := make(map[string]bool, len(agents))
	var lastActivity time.Time
	for _, a := range agents {
		recorded[a.Handle] = true
		if a.Activity.After(lastActivity) {
			lastActivity = a.Activity
		}
		switch a.State {
		case "IDLE", "FAILED":
		case "STOPPED":
			// A tombstone the rejoin cannot rebuild is only left out of the
			// new session: its history stays in the trace.
			continue
		default:
			return fmt.Sprintf("agent %s is %s", a.Name, a.State), agentParkRecheck
		}
		entry := dagui.RestoreEntryFromControl(a)
		if _, err := resolveAnchor(p.fe, entry); err != nil {
			return fmt.Sprintf("agent %s cannot be restored: %v", a.Name, err), agentParkRecheck
		}
	}
	// Idle counts from the agents' last activity too: a worker may have
	// finished long after the user last typed.
	if since := time.Since(lastActivity); since < p.idle {
		return "an agent was active recently", p.idle - since
	}

	s.mu.Lock()
	conversations := slices.Clone(s.agents)
	s.mu.Unlock()
	for _, a := range conversations {
		a.agentL.Lock()
		handle, rt := a.agentHandle, a.agent
		a.agentL.Unlock()
		a.llmL.RLock()
		seeded := a.llm != nil
		a.llmL.RUnlock()
		if handle == "" {
			if seeded {
				// A conversation that has not started an agent has nothing
				// in the trace to restore it from.
				return fmt.Sprintf("conversation %s has no agent", a.name), agentParkRecheck
			}
			continue
		}
		if !recorded[handle] {
			return fmt.Sprintf("agent %s has no record in this session yet", a.name), agentParkRecheck
		}
		a.turnL.Lock()
		busy := a.turnCancel != nil || len(a.pending) > 0
		a.turnL.Unlock()
		if busy {
			return fmt.Sprintf("conversation %s has a turn in flight", a.name), agentParkRecheck
		}
		if len(a.tunnels) > 0 {
			// Tunnels are services of this session.
			return fmt.Sprintf("conversation %s has tunnels", a.name), agentParkRecheck
		}
		if unsaved, err := conversationHasUnsavedWork(ctx, s, a, rt); err != nil {
			return fmt.Sprintf("could not compare conversation %s to its checkout: %v", a.name, err), agentParkRecheck
		} else if unsaved {
			// A rejoined conversation compares to the state it was restored
			// from: unsaved work would no longer show as changes to save.
			return fmt.Sprintf("conversation %s has unsaved changes", a.name), agentParkRecheck
		}
	}
	return "", 0
}

// conversationHasUnsavedWork reports whether the conversation's workspace
// differs from its save baseline: what Ctrl+S would save.
func conversationHasUnsavedWork(ctx context.Context, s *LLMSession, a *sessionAgent, rt agentRuntime) (bool, error) {
	baseline := a.lastSynced()
	if baseline == nil {
		return false, nil
	}
	llm, _ := a.llmSnapshot()
	if rt != nil {
		id, err := rt.SnapshotID(ctx)
		if err != nil {
			return false, err
		}
		llm = core.Ref[*core.LLM](core.NewQuery(s.dag), id)
	}
	if llm == nil {
		return false, nil
	}
	preview, err := previewWorkspaceChanges(ctx, s.dag, llm.Workspace(), baseline)
	if err != nil {
		var switched *workspaceSwitchedError
		if errors.As(err, &switched) {
			// Nothing to save to the checkout either way.
			return false, nil
		}
		return false, err
	}
	return len(preview.Files) > 0 || len(preview.Outgoing) > 0 || len(preview.Incoming) > 0, nil
}

// rejoin connects a new engine session and restores the parked session's
// agents and conversations into it.
func (p *agentParker) rejoin(ctx context.Context, parked string) (rerr error) {
	// Set up under the prompt's context, not the input's that woke the
	// session, but give up when the input does.
	rctx, cancel := context.WithCancelCause(p.ctx)
	defer cancel(nil)
	stop := context.AfterFunc(ctx, func() { cancel(context.Cause(ctx)) })
	defer stop()
	rctx, span := Tracer().Start(rctx, "reconnecting to the engine", telemetry.Reveal())
	defer telemetry.EndWithCause(span, &rerr)

	sess, err := p.engine.Connect(rctx)
	if err != nil {
		return fmt.Errorf("reconnect to the engine: %w", err)
	}
	defer func() {
		if rerr != nil {
			// Start over on the next input: a partly restored session
			// can't be completed, since its re-hydrated agents refuse a
			// second re-hydration.
			if err := p.engine.Disconnect(); err != nil {
				slog.Warn("error closing the partly restored engine session", "error", err)
			}
		}
	}()
	p.awaitArchive(rctx, sess)
	if err := p.handler.rejoinEngine(rctx, p.ctx, sess.Dagger(), p.fe, parked, p.traceID); err != nil {
		return fmt.Errorf("restore the session's agents: %w", err)
	}
	p.mu.Lock()
	p.parked = ""
	p.mu.Unlock()
	// The restored agents have records of the new session; one the rejoin
	// skipped is as stopped as its record says.
	p.fe.SetSessionParked(parked, false)
	return nil
}

// awaitArchive waits, bounded, for the engine to finish archiving the
// parked session: the engine continues the trace's archive with the new
// session only once the old one has ended, and the first agent record the
// new session publishes decides whether it does.
func (p *agentParker) awaitArchive(ctx context.Context, sess *client.Client) {
	src := archive.NewClient(client.EngineConn(sess))
	ctx, cancel := context.WithTimeout(ctx, agentArchiveWait)
	defer cancel()
	for {
		_, err := src.Inspect(ctx, p.traceID)
		var reqErr *archive.RequestError
		if err == nil || !errors.As(err, &reqErr) || reqErr.Kind != archive.ErrorState ||
			(reqErr.State != archive.StateActive && reqErr.State != archive.StateFinalizing) {
			// Ended, or nothing to wait for (no archive, an engine without
			// archives, ...).
			return
		}
		select {
		case <-ctx.Done():
			slog.Warn("the engine is still archiving the closed session; the new session may not be archived")
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// rejoinEngine moves the shell to a new engine session, whose client is dag,
// and restores into it the agents and conversations of the parked session
// with ID parked: everything the shell held belongs to the closed session.
// baseCtx is the prompt's context, which the new conversations live under.
func (h *shellCallHandler) rejoinEngine(ctx, baseCtx context.Context, dag *dagger.Client, fe idtui.AgentRestorer, parked, traceID string) error {
	old, _ := h.llmMaybe()
	if old == nil {
		return errors.New("no session to restore")
	}
	agents, edges := parkedAgents(fe, parked, traceID)
	if len(agents) == 0 {
		return errors.New("the closed session left no agent records")
	}
	plan := appliedRestorePlan{rebuild: fe.EncodedIDForCallDigest}
	focus := old.TargetAgentID()
	focusRestored := false
	for _, a := range agents {
		plan.plan = append(plan.plan, dagui.RestoreEntryFromControl(a))
		focusRestored = focusRestored || a.Handle == focus
	}

	// The shell's own engine state. Pipeline state is kept: its calls are
	// query chains, which the new session evaluates like the old one did.
	// Definitions are loaded again, since loading a module also serves it
	// to the session. The module is read from the host as it is now, so it
	// may not load anymore (an agent's saved edits): the prompt goes on
	// with the core API rather than being locked out.
	h.dag = dag
	h.lastResult = nil
	wd, oldwd := h.wd, h.oldwd
	h.modDefs.Clear()
	if err := h.loadInitialDefs(ctx, true); err != nil {
		slog.Warn("could not load the module again; continuing with the core API", "error", err)
		h.modDefs.Clear()
		if err := h.loadInitialDefs(ctx, false); err != nil {
			return err
		}
	}
	if h.initwd.Module == wd.Module {
		// Same module: stay where the shell was.
		h.wd, h.oldwd = wd, oldwd
	}

	s, err := newRestoringLLMSession(baseCtx, dag, h, h.frontend)
	if err != nil {
		return err
	}
	old.titleL.Lock()
	s.title, s.titleAttempted, s.titleGeneration = old.title, old.titleAttempted, old.titleGeneration
	old.titleL.Unlock()
	// A context visualizer the old session started serves whichever session
	// is in service: keep using it.
	old.contextVizL.Lock()
	s.contextVizURL = old.contextVizURL
	old.contextVizL.Unlock()
	req := traceRestore{traceID: traceID}
	if focusRestored {
		req.agent = focus
	}
	if err := executeRestoreGraph(ctx, plan, &sessionRestore{dag: dag, session: s}, req, edges); err != nil {
		return err
	}
	carryConversationState(old, s)
	old.retire()

	h.llmL.Lock()
	h.llmSession, h.llmErr = s, nil
	h.llmL.Unlock()
	if h.generateSessionTitle {
		s.onStep = func(a *sessionAgent) {
			h.promptL.Lock()
			initialPrompt := h.initialPrompt
			h.promptL.Unlock()
			s.ensureTitle(a, initialPrompt)
		}
	}
	if target := s.Target(); target != nil {
		target.updateReferencesPreview()
	}
	return nil
}

// carryConversationState gives each restored conversation the client-side
// state its predecessor in the closed session had: what the trace does not
// record, since it never reaches the engine.
func carryConversationState(old, s *LLMSession) {
	s.mu.Lock()
	restored := slices.Clone(s.agents)
	s.mu.Unlock()
	for _, a := range restored {
		a.agentL.Lock()
		handle := a.agentHandle
		a.agentL.Unlock()
		prev := old.agentByHandle(handle)
		if prev == nil {
			continue
		}
		a.autoCompactL.Lock()
		prev.autoCompactL.Lock()
		a.autoCompact = prev.autoCompact
		prev.autoCompactL.Unlock()
		a.autoCompactL.Unlock()
		a.references = slices.Clone(prev.references)
		a.prevContextTokens = prev.prevContextTokens
		a.prevStepContext = prev.prevStepContext
	}
}

// agentControlSource is the frontend's canonical agent control projection.
type agentControlSource interface {
	AgentControl() ([]agentcontrol.Agent, []agentcontrol.Subscription, error)
}

// parkedAgents returns the parked session's agents, by their latest control
// record in traceID, and its notification subscriptions between them.
func parkedAgents(fe agentControlSource, sessionID, traceID string) ([]agentcontrol.Agent, []agentcontrol.Subscription) {
	all, allEdges, err := fe.AgentControl()
	if err != nil {
		// An unusable record elsewhere in the trace (e.g. a restored
		// session's import) does not make this session's records unusable.
		slog.Debug("agent control records carry errors", "error", err)
	}
	latest := map[string]int{}
	var agents []agentcontrol.Agent
	for _, a := range all {
		if a.Session != sessionID || a.Trace != traceID {
			continue
		}
		if i, ok := latest[a.Handle]; ok {
			prev := agents[i]
			if a.Activity.After(prev.Activity) || (a.Activity.Equal(prev.Activity) && a.Revision > prev.Revision) {
				agents[i] = a
			}
			continue
		}
		latest[a.Handle] = len(agents)
		agents = append(agents, a)
	}
	namespaces := map[agentcontrol.Namespace]bool{}
	for _, a := range agents {
		namespaces[a.Namespace] = true
	}
	var edges []agentcontrol.Subscription
	for _, edge := range allEdges {
		if namespaces[edge.Namespace] && len(edge.States) > 0 {
			edges = append(edges, edge)
		}
	}
	return agents, edges
}
