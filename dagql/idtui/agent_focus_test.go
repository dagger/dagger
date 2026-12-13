package idtui

import (
	"bytes"
	"context"
	"io"
	stdslog "log/slog"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/charmbracelet/bubbles/key"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/dagger/dagger/dagql/call/callpbv1"
	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/engine/agentcontrol"
	"github.com/dagger/dagger/engine/slog"
	"github.com/stretchr/testify/require"
	"github.com/vito/tuist"
	"go.opentelemetry.io/otel/attribute"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/trace"
)

// The client half of roster focus (hack/designs/async-agents.md §5.1): who a
// submitted message goes to, what Ctrl-C preempts, and what a keypress does to
// the roster. The rule under test throughout is that all three follow FOCUS,
// never "whatever turn happens to be running".

// focusShellHandler is a ShellHandler that also implements the routing and
// focus contract the frontend probes for.
type focusShellHandler struct {
	stubShellHandler

	mu         sync.Mutex
	absorb     bool
	serial     bool
	submitted  []string
	interrupts int
	handled    []string
	target     string
	focused    []string
	focusErr   error
	queued     string
}

func (h *focusShellHandler) SubmitToTarget(msg string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.absorb {
		return false
	}
	h.submitted = append(h.submitted, msg)
	return true
}

func (h *focusShellHandler) InterruptTarget() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.interrupts++
	return true
}

func (h *focusShellHandler) Serial(string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.serial
}

func (h *focusShellHandler) TargetAgentID() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.target
}

func (h *focusShellHandler) FocusAgent(_ context.Context, agentID, _, encodedID string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.focusErr != nil {
		return h.focusErr
	}
	if encodedID == "" {
		panic("focus without a rebuilt handle")
	}
	h.focused = append(h.focused, agentID)
	h.target = agentID
	return nil
}

func (h *focusShellHandler) Handle(_ context.Context, input string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.handled = append(h.handled, input)
	return nil
}

func (h *focusShellHandler) QueueMessage(msg string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.queued = msg
}

func (h *focusShellHandler) DequeueMessage() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	msg := h.queued
	h.queued = ""
	return msg
}

func (h *focusShellHandler) submittedMessages() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.submitted...)
}

func (h *focusShellHandler) handledInput() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.handled...)
}

func (h *focusShellHandler) focusedAgents() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.focused...)
}

func (h *focusShellHandler) interruptCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.interrupts
}

// focusTestFrontend brings up a headless shell frontend around handler.
func focusTestFrontend(t *testing.T, db *dagui.DB, handler *focusShellHandler) *frontendPretty {
	t.Helper()
	t.Setenv("NO_COLOR", "1")
	term := tuist.NewHeadlessTerminal(120, 10)
	fe := newWithTerminal(io.Discard, db, term)
	fe.setupTUI()
	fe.startShell(context.Background(), handler)
	fe.tui.Step()
	return fe
}

func pressEditlineKey(t *testing.T, fe *frontendPretty, key uv.Key) bool {
	t.Helper()
	return fe.interceptEditlineKey(tuist.Context{}, uv.KeyPressEvent(key))
}

// pressNavKey drives one nav-mode keypress, the way HandleKeyPress does when
// the span tree holds tuist's focus.
func pressNavKey(t *testing.T, fe *frontendPretty, r rune) {
	t.Helper()
	fe.handleNavKeyUV(uv.KeyPressEvent(uv.Key{Code: r, Text: string(r)}))
}

// runFocusTest keeps the UI driver and shell workers in one bubble. The
// headless frontend starts key-highlight timers even without an event loop;
// finish them in virtual time before the bubble exits, including on failure.
func runFocusTest(t *testing.T, run func(*testing.T)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		t.Cleanup(func() {
			synctest.Wait() // every key-highlight timer has now started
			time.Sleep(keypressDuration + 50*time.Millisecond)
			synctest.Wait() // timer workers have enqueued their final redraws
		})
		run(t)
	})
}

// awaitFocus settles a focus request in a synctest bubble. The handler's
// recorded target can change before sendFocusRequest queues its UI callback;
// waiting only for that record and then stepping once can miss settlement.
func awaitFocus(t *testing.T, fe *frontendPretty, handler *focusShellHandler, want ...string) {
	t.Helper()
	synctest.Wait()
	fe.tui.Step()
	require.False(t, fe.focusInFlight, "focus completion must reach the UI before another key")
	require.Equal(t, want, handler.focusedAgents())
}

// focusedRosterName is the agent the STRIP says is focused -- the client's
// belief, which moves on the keypress rather than when the handler catches up.
// It is what the user reads, and what the next roster key steps from.
func focusedRosterName(t *testing.T, fe *frontendPretty) string {
	t.Helper()
	for _, entry := range fe.agentRosterEntries() {
		if entry.Focused {
			return entry.Name
		}
	}
	return ""
}

// TestSubmitAsksTheTargetFirst covers the routing order: the focused
// conversation's own in-flight turn absorbs the message, and only when there
// is nothing to absorb it does the frontend open a new turn.
func TestSubmitAsksTheTargetFirst(t *testing.T) {
	handler := &focusShellHandler{absorb: true}
	fe := focusTestFrontend(t, dagui.NewDB(), handler)

	fe.textInput.SetValue("steer the focused agent")
	fe.handleInputComplete()

	require.Equal(t, []string{"steer the focused agent"}, handler.submittedMessages())
	require.Empty(t, handler.handledInput(), "an absorbed message must not open a turn")

	// With nothing to absorb it, the same message opens a turn instead.
	handler.mu.Lock()
	handler.absorb = false
	handler.mu.Unlock()

	fe.textInput.SetValue("open a new turn")
	fe.handleInputComplete()
	require.Eventually(t, func() bool {
		handled := handler.handledInput()
		return len(handled) == 1 && handled[0] == "open a new turn"
	}, 5*time.Second, 10*time.Millisecond)
}

// TestMessageQueuesOnlyBehindASerialTurn: a prompt turn no longer blocks the
// client, so only the handler's single interpreter -- a shell command or a
// /command -- makes a submission wait. Before the split ANY running turn did,
// which with a roster meant you could not speak to a second agent at all.
func TestMessageQueuesOnlyBehindASerialTurn(t *testing.T) {
	handler := &focusShellHandler{serial: true}
	fe := focusTestFrontend(t, dagui.NewDB(), handler)

	// A serial turn is in flight.
	fe.serialRunning = true
	fe.textInput.SetValue("wait your turn")
	fe.handleInputComplete()

	require.Empty(t, handler.handledInput())
	require.Equal(t, "wait your turn", fe.queuedMsgLabel.Message())

	// Nothing serial running: the message opens its own turn immediately,
	// even though another (prompt) turn may still be live.
	fe.serialRunning = false
	fe.turnsRunning = 1
	fe.textInput.SetValue("straight through")
	fe.handleInputComplete()
	require.Eventually(t, func() bool {
		handled := handler.handledInput()
		return len(handled) == 1 && handled[0] == "straight through"
	}, 5*time.Second, 10*time.Millisecond)
}

// TestCtrlCPreemptsTheFocusedAgent: Ctrl-C is an explicit interrupt addressed
// at the focused agent's runtime, not a cancel re-pointed at whichever turn
// holds the client. A serial turn is the exception -- that turn IS the client.
// In either case, queued input is abandoned with the interrupted work.
func TestCtrlCPreemptsTheFocusedAgent(t *testing.T) {
	handler := &focusShellHandler{}
	fe := focusTestFrontend(t, dagui.NewDB(), handler)

	var canceled int
	fe.shellInterrupt = func(error) { canceled++ }

	fe.setInterjectHint("stale agent follow-up")
	pressEditlineKey(t, fe, uv.Key{Code: 'c', Mod: uv.ModCtrl})
	require.Equal(t, 1, handler.interruptCount())
	require.Zero(t, canceled, "the focused agent is interrupted server-side")
	require.Empty(t, fe.queuedMsgLabel.Message(), "Ctrl-C must retire the sent interject hint")

	// A shell command owns the client, so Ctrl-C cancels it as before and
	// drops the client-side message waiting behind it.
	fe.serialRunning = true
	fe.setQueuedMessage("stale serial follow-up")
	pressEditlineKey(t, fe, uv.Key{Code: 'c', Mod: uv.ModCtrl})
	require.Equal(t, 1, handler.interruptCount(),
		"no agent is interrupted while a shell command runs")
	require.Equal(t, 1, canceled)
	require.Empty(t, fe.queuedMsgLabel.Message())
	require.Empty(t, handler.DequeueMessage(), "Ctrl-C must drain the handler's queue")
}

// TestCtrlDExitsQuietly: Ctrl-D on an empty prompt is how a session is left,
// so it tears the run down without the "canceling..." warning an interrupt
// earns -- leaving is the expected outcome, not an aborted one.
func TestCtrlDExitsQuietly(t *testing.T) {
	var logged bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(stdslog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	handler := &focusShellHandler{}
	fe := focusTestFrontend(t, dagui.NewDB(), handler)
	fe.runCtx, fe.interrupt = context.WithCancelCause(context.Background())

	require.True(t, pressEditlineKey(t, fe, uv.Key{Code: 'd', Mod: uv.ModCtrl}))
	require.ErrorIs(t, context.Cause(fe.runCtx), ErrShellExited, "Ctrl-D must end the run")
	require.NotContains(t, logged.String(), "canceling", "leaving the session is not an interrupt")

	// An actual interrupt still says what it is doing.
	fe = focusTestFrontend(t, dagui.NewDB(), handler)
	fe.runCtx, fe.interrupt = context.WithCancelCause(context.Background())
	fe.quitAction(ErrInterrupted)
	require.Contains(t, logged.String(), "canceling")
}

// rosterDB builds a trace with two agents, each with a loop span carrying its
// identity plus the (internal) call span whose payload a client rebuilds the
// agent's handle from.
func rosterDB(t *testing.T) *dagui.DB {
	t.Helper()
	db := dagui.NewDB()
	calls, snapshots := rosterTrace()
	for digest, call := range calls {
		db.Calls[digest] = call
	}
	db.ImportSnapshots(snapshots)
	return db
}

// singleAgentDB builds a visible but non-switchable roster fixture.
func singleAgentDB(t *testing.T) *dagui.DB {
	t.Helper()
	db := dagui.NewDB()
	calls, snapshots := rosterTraceFor("chief")
	for digest, call := range calls {
		db.Calls[digest] = call
	}
	db.ImportSnapshots(snapshots)
	return db
}

// threeAgentDB is rosterDB with one more agent, so a cycle has somewhere to
// wrap around from.
func threeAgentDB(t *testing.T) *dagui.DB {
	t.Helper()
	db := dagui.NewDB()
	calls, snapshots := rosterTraceFor("chief", "scout", "docs")
	for digest, call := range calls {
		db.Calls[digest] = call
	}
	db.ImportSnapshots(snapshots)
	return db
}

// rosterTrace is the raw material of rosterDB: the call payloads a client
// ingests, and the spans that carry them.
func rosterTrace() (map[string]*callpbv1.Call, []dagui.SpanSnapshot) {
	return rosterTraceFor("chief", "scout")
}

// rosterTraceFor is rosterTrace for a roster of a given size, in the order
// the agents were born -- which is the order the strip numbers them in.
func rosterTraceFor(names ...string) (map[string]*callpbv1.Call, []dagui.SpanSnapshot) {
	start := time.Unix(100, 0)
	traceID := prettyTestTraceID()
	calls := map[string]*callpbv1.Call{}
	var snapshots []dagui.SpanSnapshot

	for i, name := range names {
		id := "agent-" + name
		digest := "sha256:" + name
		calls[digest] = &callpbv1.Call{
			Digest: digest,
			Field:  "agent",
			Type:   &callpbv1.Type{NamedType: "Agent"},
		}
		snapshots = append(snapshots,
			dagui.SpanSnapshot{
				ID:        prettyTestSpanID(byte(2*i + 1)),
				TraceID:   traceID,
				Name:      "agent: " + name,
				StartTime: start.Add(time.Duration(i) * time.Second),
				Agent:     true,
				AgentID:   id,
				AgentName: name,
				// The identity the loop span publishes, including the digest
				// of the call that produced the agent value.
				AgentCallDigest: digest,
			},
			dagui.SpanSnapshot{
				ID:         prettyTestSpanID(byte(2*i + 2)),
				TraceID:    traceID,
				Name:       "agent(handle:)",
				StartTime:  start.Add(time.Duration(i) * time.Second),
				CallDigest: digest,
			},
		)
	}
	return calls, snapshots
}

// publishAgentControl feeds an agent's next control revision through the DB's
// log ingestion, the way the engine publishes one on every lifecycle change
// and commit. The revision continues from whatever the DB already holds for
// the agent; a first revision starts IDLE in the agent's newest loop span's
// trace, carrying the identity its spans stamp.
func publishAgentControl(t *testing.T, db *dagui.DB, handle string, revise func(*agentcontrol.Agent)) {
	t.Helper()
	var a agentcontrol.Agent
	for _, node := range db.Agents() {
		if node.ID != handle {
			continue
		}
		if node.Control != nil {
			a = *node.Control
		} else {
			traceID := prettyTestTraceID()
			if span := node.Span(); span != nil {
				traceID = span.TraceID
			}
			a = agentcontrol.Agent{
				Key: agentcontrol.Key{
					Namespace: agentcontrol.Namespace{Session: "session", Trace: traceID.String(), Incarnation: "incarnation"},
					Handle:    handle,
				},
				Name: node.Name, CallDigest: node.CallDigest, State: "IDLE", Digest: "xxh3:" + handle + "-seed",
			}
		}
	}
	require.NotEmpty(t, a.Handle, "no agent %q on the roster", handle)
	a.Revision++
	a.Activity = time.Unix(a.Revision, 0).UTC()
	revise(&a)
	ingestAgentControl(t, db, a)
}

// ingestAgentControl feeds one control revision through the DB's log
// ingestion, the way records arrive from the engine.
func ingestAgentControl(t *testing.T, db *dagui.DB, a agentcontrol.Agent) {
	t.Helper()
	rec := a.Record()
	var attrs []attribute.KeyValue
	rec.WalkAttributes(func(kv attribute.KeyValue) bool {
		attrs = append(attrs, kv)
		return true
	})
	db.IngestLogs([]sdklog.Record{frontendTestLogRecord(trace.SpanID{}, attribute.StringValue(""), attrs...)})
	_, _, err := db.AgentControl()
	require.NoError(t, err, "fixture: control record rejected")
}

// TestFocusKeyRetargetsAndKeepsDrafts covers the switcher: a numbered jump
// retargets the prompt through a handle rebuilt from the trace, the
// half-typed line is parked against the agent being left, and the
// last-focused toggle brings it back.
func TestFocusKeyRetargetsAndKeepsDrafts(t *testing.T) {
	runFocusTest(t, testFocusKeyRetargetsAndKeepsDrafts)
}

func testFocusKeyRetargetsAndKeepsDrafts(t *testing.T) {
	handler := &focusShellHandler{target: "agent-chief"}
	fe := focusTestFrontend(t, rosterDB(t), handler)

	entries := fe.agentRosterEntries()
	require.Len(t, entries, 2)
	require.True(t, entries[0].Focused, "the session's own agent starts focused")
	require.False(t, entries[1].Focused)

	help := navKeyHelp(fe.keys(NewOutput(io.Discard)))
	require.Contains(t, help, "ctrl+1…9 focus agent")
	require.False(t, pressEditlineKey(t, fe, uv.Key{Code: '2', Mod: uv.ModAlt}),
		"the old Alt+digit binding must remain unclaimed")

	// Half a sentence to the chief, then jump to the scout.
	fe.textInput.SetValue("half a thought")
	require.True(t, pressEditlineKey(t, fe, uv.Key{Code: '2', Mod: uv.ModCtrl}))
	awaitFocus(t, fe, handler, "agent-scout")

	require.Equal(t, "", fe.textInput.Value(), "the scout has no draft yet")
	entries = fe.agentRosterEntries()
	require.True(t, entries[1].Focused, "focus follows the handler's target")

	// Type at the scout, then toggle back to the chief: each draft returns to
	// the agent it was meant for.
	fe.textInput.SetValue("for the scout")
	require.True(t, pressEditlineKey(t, fe, uv.Key{Code: 'l', Mod: uv.ModAlt}))
	awaitFocus(t, fe, handler, "agent-scout", "agent-chief")
	require.Equal(t, "half a thought", fe.textInput.Value())

	require.True(t, pressEditlineKey(t, fe, uv.Key{Code: '2', Mod: uv.ModCtrl}))
	awaitFocus(t, fe, handler, "agent-scout", "agent-chief", "agent-scout")
	require.Equal(t, "for the scout", fe.textInput.Value())
}

// TestUnaddressableAgentIsReadOnly: an agent whose handle cannot be rebuilt
// from this client's trace can be watched, not spoken to. The failure must be
// loud and the entry marked, rather than a focus that silently goes nowhere.
func TestUnaddressableAgentIsReadOnly(t *testing.T) {
	db := rosterDB(t)
	// Drop the scout's call payload: the frame never reached this client.
	delete(db.Calls, "sha256:scout")

	handler := &focusShellHandler{target: "agent-chief"}
	fe := focusTestFrontend(t, db, handler)

	require.True(t, pressEditlineKey(t, fe, uv.Key{Code: '2', Mod: uv.ModCtrl}))
	require.Empty(t, handler.focusedAgents(),
		"focus must not move to an agent with no handle")
	require.Error(t, fe.promptErr)

	entries := fe.agentRosterEntries()
	require.True(t, entries[1].ReadOnly)
	require.True(t, entries[0].Focused, "focus stays where it was")

	// And the strip says so, rather than rendering a normal-looking entry.
	// (Going through updateAgentRoster is the real path: the strip's content
	// comes from the trace, so something has to push it.)
	fe.updateAgentRoster()
	frame := strings.Join(fe.tui.Step(), "\n")
	require.Contains(t, frame, "scout·")
}

// TestNavDigitFailedFocusStaysInNav: a nav-mode digit that names an agent
// whose handle cannot be rebuilt reports the error and STAYS in nav mode.
// Handing the prompt back on the error path would type the user's next nav
// keys into the draft ("draft text that should survive323").
func TestNavDigitFailedFocusStaysInNav(t *testing.T) {
	db := rosterDB(t)
	delete(db.Calls, "sha256:scout")
	handler := &focusShellHandler{target: "agent-chief"}
	fe := focusTestFrontend(t, db, handler)

	fe.enterNavMode()
	require.False(t, fe.inputFocused())

	pressNavKey(t, fe, '2')
	require.Empty(t, handler.focusedAgents(), "focus must not move")
	require.Error(t, fe.promptErr, "the failure must be loud")
	require.False(t, fe.inputFocused(),
		"a failed focus must not hand the prompt back: the user's fingers are on nav keys")
}

// TestFocusRetriesAfterPayloadArrives: an entry marked unaddressable by a
// failed rebuild is a cached verdict, not a permanent one — payloads keep
// arriving as the trace streams, so naming the entry again retries, and a
// success clears both the mark and the stale error line.
func TestFocusRetriesAfterPayloadArrives(t *testing.T) {
	runFocusTest(t, func(t *testing.T) {
		db := rosterDB(t)
		scoutCall := db.Calls["sha256:scout"]
		delete(db.Calls, "sha256:scout")
		handler := &focusShellHandler{target: "agent-chief"}
		fe := focusTestFrontend(t, db, handler)

		require.True(t, pressEditlineKey(t, fe, uv.Key{Code: '2', Mod: uv.ModCtrl}))
		require.Empty(t, handler.focusedAgents())
		require.Error(t, fe.promptErr)
		require.True(t, fe.agentRosterEntries()[1].ReadOnly)

		// The missing payload lands late; the next explicit focus retries the
		// rebuild instead of refusing off the cached mark.
		db.Calls["sha256:scout"] = scoutCall
		require.True(t, pressEditlineKey(t, fe, uv.Key{Code: '2', Mod: uv.ModCtrl}))
		awaitFocus(t, fe, handler, "agent-scout")
		require.NoError(t, fe.promptErr, "a successful focus clears the stale error")
		require.False(t, fe.agentRosterEntries()[1].ReadOnly, "and the read-only mark with it")
	})
}

// TestTurnCompletionLeavesFocusUntouched verifies that agent lifecycle cannot
// change the meaning of the user's next key.
func TestTurnCompletionLeavesFocusUntouched(t *testing.T) {
	handler := &focusShellHandler{}
	fe := focusTestFrontend(t, dagui.NewDB(), handler)

	require.True(t, fe.inputFocused())
	fe.handleShellDone(nil, false)
	require.True(t, fe.inputFocused(), "completion must leave prompt focus alone")

	fe.enterNavMode()
	nav := fe.tui.Focused()
	require.False(t, fe.inputFocused())
	fe.handleShellDone(nil, false)
	require.Same(t, nav, fe.tui.Focused(), "completion must not leave navigation")
}

// TestRosterRendersWhenAgentsAppear: the strip's content comes from the trace
// rather than from a setter, so a component that is never marked dirty renders
// once -- empty -- and never again. The trace push is what makes it visible at
// all.
func TestRosterRendersWhenAgentsAppear(t *testing.T) {
	handler := &focusShellHandler{target: "agent-chief"}
	fe := focusTestFrontend(t, dagui.NewDB(), handler)

	frame := strings.Join(fe.tui.Step(), "\n")
	require.NotContains(t, frame, "chief", "a session with no agents has no strip")

	// The agents arrive on the trace, exactly as the exporters deliver them.
	calls, snapshots := rosterTrace()
	for digest, call := range calls {
		fe.db.Calls[digest] = call
	}
	fe.db.ImportSnapshots(snapshots)
	fe.updateAgentRoster()

	frame = strings.Join(fe.tui.Step(), "\n")
	require.Contains(t, frame, "1 chief")
	require.Contains(t, frame, "2 scout")
}

// TestRosterStaysVisibleInNavMode is the precondition for nav mode's roster
// keys: the digits address entries by their position on the strip, so a strip
// that vanished on esc would leave the user aiming at something they cannot
// see.
func TestRosterStaysVisibleInNavMode(t *testing.T) {
	handler := &focusShellHandler{target: "agent-chief"}
	fe := focusTestFrontend(t, rosterDB(t), handler)
	fe.updateAgentRoster()

	fe.enterNavMode()
	frame := ansi.Strip(strings.Join(fe.tui.Step(), "\n"))
	require.Contains(t, navKeyHelp(fe.keys(NewOutput(io.Discard))), "i input mode", "sanity: this is nav mode")
	require.Contains(t, frame, "1 chief")
	require.Contains(t, frame, "2 scout")
}

// TestNavDigitFocusesAndReturnsToPrompt covers the binding that always
// arrives: modified digits need an enhanced keyboard protocol or
// terminal-specific encoding, so nav mode offers the same jump on the bare
// digit. Focusing is a prelude to typing at the agent, so it hands the prompt
// back -- which is also what makes the per-agent draft worth keeping.
func TestNavDigitFocusesAndReturnsToPrompt(t *testing.T) {
	runFocusTest(t, func(t *testing.T) {
		handler := &focusShellHandler{target: "agent-chief"}
		fe := focusTestFrontend(t, rosterDB(t), handler)

		fe.textInput.SetValue("half a thought")
		fe.enterNavMode()
		require.False(t, fe.inputFocused())

		pressNavKey(t, fe, '2')
		awaitFocus(t, fe, handler, "agent-scout")

		require.True(t, fe.inputFocused(), "a roster key means 'go talk to that agent'")
		require.Equal(t, "", fe.textInput.Value(), "the scout has no draft yet")

		// The drafts follow the agents exactly as they do in prompt mode.
		fe.textInput.SetValue("for the scout")
		fe.enterNavMode()
		pressNavKey(t, fe, '1')
		awaitFocus(t, fe, handler, "agent-scout", "agent-chief")
		require.True(t, fe.inputFocused())
		require.Equal(t, "half a thought", fe.textInput.Value())
	})
}

// TestNavDigitWithoutAnEntryIsUnclaimed: nav mode's digits are unmodified
// keys, so they may only speak for the roster when there is a roster on
// screen to speak for. A digit past the end of the strip -- or any digit at
// all in a single-agent session, where the roster is visible but cannot
// switch -- must pass through untouched rather than silently dropping the user
// at a prompt.
func TestNavDigitWithoutAnEntryIsUnclaimed(t *testing.T) {
	handler := &focusShellHandler{target: "agent-chief"}
	fe := focusTestFrontend(t, rosterDB(t), handler)
	fe.enterNavMode()

	pressNavKey(t, fe, '3')
	require.Empty(t, handler.focusedAgents())
	require.False(t, fe.inputFocused(), "a digit naming nobody must not switch modes")

	solo := focusTestFrontend(t, singleAgentDB(t), &focusShellHandler{target: "agent-chief"})
	soloFrame := ansi.Strip(strings.Join(solo.tui.Step(), "\n"))
	require.Contains(t, soloFrame, "1 chief", "single-agent roster should remain visible")
	require.NotContains(t, soloFrame, "1…9 focus agent", "single-agent roster must not advertise switching")
	solo.enterNavMode()
	pressNavKey(t, solo, '1')
	require.False(t, solo.inputFocused(), "single-agent roster must not claim digit bindings")
}

func TestInsertCycleKeepsModeAndDrafts(t *testing.T) {
	handler := &focusShellHandler{target: "agent-chief"}
	fe := focusTestFrontend(t, threeAgentDB(t), handler)

	require.Contains(t, navKeyHelp(fe.keys(NewOutput(io.Discard))), "alt+[/] prev/next agent")
	fe.textInput.SetValue("chief draft")
	for _, step := range []struct {
		key   string
		agent string
		draft string
	}{
		{"alt+]", "scout", ""},
		{"alt+]", "docs", ""},
		{"alt+]", "chief", "chief draft"},
		{"alt+[", "docs", "docs draft"},
		{"alt+[", "scout", "scout draft"},
		{"alt+[", "chief", "chief draft"},
		{"alt+[", "docs", "docs draft"},
	} {
		fe.tui.Inject(tuist.ParseKey(step.key))
		fe.tui.Step()
		require.Equal(t, step.agent, focusedRosterName(t, fe))
		require.True(t, fe.inputFocused(), "cycling must preserve insert mode")
		require.Equal(t, step.draft, fe.textInput.Value())
		fe.textInput.SetValue(step.agent + " draft")
	}

	// Unmodified brackets still type, rather than navigating the roster.
	fe.textInput.SetValue("")
	fe.tui.Inject(tuist.ParseKey("["))
	fe.tui.Inject(tuist.ParseKey("]"))
	fe.tui.Step()
	require.Equal(t, "[]", fe.textInput.Value())
	require.Equal(t, "docs", focusedRosterName(t, fe))
}

func TestInsertCycleSkipsReadOnlyAgents(t *testing.T) {
	db := threeAgentDB(t)
	delete(db.Calls, "sha256:scout")
	fe := focusTestFrontend(t, db, &focusShellHandler{target: "agent-chief"})
	require.True(t, pressEditlineKey(t, fe, uv.Key{Code: '2', Mod: uv.ModCtrl}))
	require.Error(t, fe.promptErr)
	fe.setPromptError(nil)

	for _, step := range []struct {
		key   rune
		agent string
	}{
		{']', "docs"},
		{'[', "chief"},
	} {
		require.True(t, pressEditlineKey(t, fe, uv.Key{Code: step.key, Mod: uv.ModAlt}))
		require.Equal(t, step.agent, focusedRosterName(t, fe))
		require.True(t, fe.inputFocused())
		require.NoError(t, fe.promptErr)
	}
}

func TestInsertCycleWithNobodyToCycleTo(t *testing.T) {
	for _, names := range [][]string{nil, {"chief"}, {"chief", "scout"}} {
		db := dagui.NewDB()
		calls, snapshots := rosterTraceFor(names...)
		for digest, call := range calls {
			db.Calls[digest] = call
		}
		db.ImportSnapshots(snapshots)
		handler := &focusShellHandler{target: "agent-chief"}
		fe := focusTestFrontend(t, db, handler)
		if len(names) == 2 {
			delete(db.Calls, "sha256:scout")
			require.True(t, pressEditlineKey(t, fe, uv.Key{Code: '2', Mod: uv.ModCtrl}))
			require.Error(t, fe.promptErr)
			fe.setPromptError(nil)
		}
		for _, key := range []rune{'[', ']'} {
			require.False(t, pressEditlineKey(t, fe, uv.Key{Code: key, Mod: uv.ModAlt}))
		}
		require.True(t, fe.inputFocused())
		require.Empty(t, handler.focusedAgents())
		require.NoError(t, fe.promptErr)
		require.NotContains(t, navKeyHelp(fe.keys(NewOutput(io.Discard))), "prev/next agent")
	}
}

// TestNavCycleWalksTheRoster covers [/]: one step per press, wrapping at both
// ends, WITHOUT leaving nav mode. A cycle is a survey verb -- you tap it until
// you land on the one you want -- so the presses here are consecutive, with no
// mode switch in between. That is the shape that catches both ways this can
// break: a cycle that returned to the prompt would type its own second press
// into the input, and one that counted from the handler's settled target would
// step to the same agent three times, since focus is retargeted asynchronously.
func TestNavCycleWalksTheRoster(t *testing.T) {
	handler := &focusShellHandler{target: "agent-chief"}
	fe := focusTestFrontend(t, threeAgentDB(t), handler)
	fe.enterNavMode()

	// Three taps in a row: chief -> scout -> docs -> back to chief.
	for _, want := range []string{"scout", "docs", "chief"} {
		pressNavKey(t, fe, ']')
		require.Equal(t, want, focusedRosterName(t, fe))
		require.False(t, fe.inputFocused(),
			"a cycle key must stay in nav mode, or its next press types itself")
	}

	// And backwards, off the front of the list.
	pressNavKey(t, fe, '[')
	require.Equal(t, "docs", focusedRosterName(t, fe))
	require.False(t, fe.inputFocused())
}

// TestNavCycleCoalescesRequests: only one focus request is allowed out at a
// time, so a burst of taps asks the handler to attach to where the user landed
// rather than to every agent walked past -- and never twice to the same one,
// which is what a cycle counting from the stale target would do.
func TestNavCycleCoalescesRequests(t *testing.T) {
	handler := &focusShellHandler{target: "agent-chief"}
	fe := focusTestFrontend(t, threeAgentDB(t), handler)
	fe.enterNavMode()

	pressNavKey(t, fe, ']')
	pressNavKey(t, fe, ']')
	pressNavKey(t, fe, ']')
	require.Equal(t, "chief", focusedRosterName(t, fe), "the walk wrapped all the way round")

	// The first request goes out on the press; the rest ride on the client's
	// belief until it lands, and then one catch-up request is sent.
	require.Eventually(t, func() bool {
		return len(handler.focusedAgents()) >= 1
	}, 5*time.Second, 10*time.Millisecond)
	fe.tui.Step()
	require.Eventually(t, func() bool {
		focused := handler.focusedAgents()
		return len(focused) > 0 && focused[len(focused)-1] == "agent-chief"
	}, 5*time.Second, 10*time.Millisecond)
	fe.tui.Step()

	focused := handler.focusedAgents()
	require.Less(t, len(focused), 3, "taps behind an in-flight request coalesce")
	for i := 1; i < len(focused); i++ {
		require.NotEqual(t, focused[i-1], focused[i],
			"the same agent must never be requested twice in a row")
	}
}

// TestNavCycleWithNobodyToCycleTo: with one addressable agent the cycle has
// nowhere to go, and must say so rather than consuming the key to mime a
// switch that never happened.
func TestNavCycleWithNobodyToCycleTo(t *testing.T) {
	// One agent: the roster is visible as state, but cycle keys are not bound.
	solo := focusTestFrontend(t, singleAgentDB(t), &focusShellHandler{target: "agent-chief"})
	solo.enterNavMode()
	pressNavKey(t, solo, ']')
	pressNavKey(t, solo, '[')
	require.False(t, solo.inputFocused(), "no strip, no cycle bindings")
	require.False(t, solo.cycleAgent(1), "the binding reports the no-op")
	require.False(t, solo.cycleAgent(-1))

	// Two agents, one of them watch-only: the strip is up, but there is still
	// only one agent focus can move to -- itself.
	db := rosterDB(t)
	delete(db.Calls, "sha256:scout")
	handler := &focusShellHandler{target: "agent-chief"}
	fe := focusTestFrontend(t, db, handler)
	require.True(t, pressEditlineKey(t, fe, uv.Key{Code: '2', Mod: uv.ModCtrl}))
	require.Error(t, fe.promptErr, "naming a read-only entry reports why")

	fe.setPromptError(nil)
	fe.enterNavMode()
	pressNavKey(t, fe, ']')
	require.Empty(t, handler.focusedAgents())
	require.False(t, fe.inputFocused())
	// A cycle names nobody in particular, so it steps over the entry it
	// cannot address instead of answering with an error about an agent the
	// user never asked for.
	require.NoError(t, fe.promptErr)
}

// TestNavToggleReturnsToLastAgent: nav mode gets the last-focused toggle too,
// or it would be strictly weaker than the prompt at the very thing §5.1 calls
// the common case. Unlike the cycle it names a destination, so it hands the
// prompt back.
func TestNavToggleReturnsToLastAgent(t *testing.T) {
	runFocusTest(t, func(t *testing.T) {
		handler := &focusShellHandler{target: "agent-chief"}
		fe := focusTestFrontend(t, rosterDB(t), handler)
		fe.enterNavMode()

		// Nothing focused before, so there is nothing to toggle back to yet.
		pressNavKey(t, fe, '`')
		require.Empty(t, handler.focusedAgents())
		require.False(t, fe.inputFocused(), "an unarmed toggle must not switch modes")

		pressNavKey(t, fe, '2')
		awaitFocus(t, fe, handler, "agent-scout")

		fe.enterNavMode()
		pressNavKey(t, fe, '`')
		awaitFocus(t, fe, handler, "agent-scout", "agent-chief")
		require.True(t, fe.inputFocused(), "the toggle names an agent, so it lands at the prompt")
		require.Equal(t, "chief", focusedRosterName(t, fe))
	})
}

// TestNavRosterKeysAreAdvertised: the keys are only useful if the keymap bar
// names them, and only honest if it names them exactly when focus can switch.
func TestNavRosterKeysAreAdvertised(t *testing.T) {
	runFocusTest(t, func(t *testing.T) {
		out := NewOutput(io.Discard)

		solo := focusTestFrontend(t, singleAgentDB(t), &focusShellHandler{target: "agent-chief"})
		solo.enterNavMode()
		require.NotContains(t, navKeyHelp(solo.keys(out)), "focus agent")

		handler := &focusShellHandler{target: "agent-chief"}
		fe := focusTestFrontend(t, rosterDB(t), handler)
		fe.enterNavMode()
		help := navKeyHelp(fe.keys(out))
		require.Contains(t, help, "1…9 focus agent")
		require.Contains(t, help, "[/] prev/next agent")
		require.NotContains(t, help, "last agent",
			"the toggle greys out until there is somewhere to toggle back to")

		// Once focus has moved, the toggle has a destination and lights up. (The
		// digit landed us at the prompt, so go back to nav mode to read its bar.)
		pressNavKey(t, fe, '2')
		awaitFocus(t, fe, handler, "agent-scout")
		fe.enterNavMode()
		require.Contains(t, navKeyHelp(fe.keys(out)), "` last agent")

		// With the second entry watch-only there is nobody to cycle to, so the
		// cycle greys out while the numbered jump -- which can still report why
		// that entry is unreachable -- stays.
		readOnly := rosterDB(t)
		delete(readOnly.Calls, "sha256:scout")
		ro := focusTestFrontend(t, readOnly, &focusShellHandler{target: "agent-chief"})
		require.True(t, pressEditlineKey(t, ro, uv.Key{Code: '2', Mod: uv.ModCtrl}))
		ro.enterNavMode()
		help = navKeyHelp(ro.keys(out))
		require.Contains(t, help, "1…9 focus agent")
		require.NotContains(t, help, "prev/next agent")
	})
}

// navKeyHelp renders the enabled bindings the way the keymap bar does.
func navKeyHelp(binds []key.Binding) string {
	var help []string
	for _, b := range binds {
		if !b.Enabled() {
			continue
		}
		help = append(help, b.Help().Key+" "+b.Help().Desc)
	}
	return strings.Join(help, " | ")
}

// hierarchyDB is a chief with two workers, the first running a reviewer --
// three levels, linked the way the engine records them: by the control
// record's parent, while every loop span sits at the trace root.
func hierarchyDB(t *testing.T) *dagui.DB {
	t.Helper()
	db := dagui.NewDB()
	calls, snapshots := rosterTraceFor("chief", "w1", "w2", "r1")
	for digest, call := range calls {
		db.Calls[digest] = call
	}
	db.ImportSnapshots(snapshots)
	for child, parent := range map[string]string{"w1": "chief", "w2": "chief", "r1": "w1"} {
		publishAgentControl(t, db, "agent-"+child, func(a *agentcontrol.Agent) {
			a.Parent = "agent-" + parent
		})
	}
	return db
}

func rosterTabLabels(fe *frontendPretty) []string {
	var names []string
	for _, entry := range fe.agentRosterEntries() {
		names = append(names, entry.Name)
	}
	return names
}

// TestRosterJumpsAddressTabsOnly: the strip shows the neighborhood of focus,
// and the digits number what it shows -- so a reviewer two levels down gets a
// number once its worker is focused, and the last-focused toggle can still
// reach it after it has left the strip again.
func TestRosterJumpsAddressTabsOnly(t *testing.T) {
	runFocusTest(t, func(t *testing.T) {
		handler := &focusShellHandler{target: "agent-chief"}
		fe := focusTestFrontend(t, hierarchyDB(t), handler)
		require.Equal(t, []string{"chief", "w1", "w2"}, rosterTabLabels(fe),
			"the chief's view: itself and its workers, not the reviewer")

		require.True(t, pressEditlineKey(t, fe, uv.Key{Code: '2', Mod: uv.ModCtrl}))
		awaitFocus(t, fe, handler, "agent-w1")
		require.Equal(t, []string{"chief", "w1", "r1"}, rosterTabLabels(fe),
			"a worker's view: its chain and its reviewer; its sibling leaves the strip")

		require.True(t, pressEditlineKey(t, fe, uv.Key{Code: '3', Mod: uv.ModCtrl}))
		awaitFocus(t, fe, handler, "agent-w1", "agent-r1")

		require.True(t, pressEditlineKey(t, fe, uv.Key{Code: '1', Mod: uv.ModCtrl}))
		awaitFocus(t, fe, handler, "agent-w1", "agent-r1", "agent-chief")
		require.NotContains(t, rosterTabLabels(fe), "r1")

		// Off the strip, but not out of reach.
		require.True(t, pressEditlineKey(t, fe, uv.Key{Code: 'l', Mod: uv.ModAlt}))
		awaitFocus(t, fe, handler, "agent-w1", "agent-r1", "agent-chief", "agent-r1")
		require.Equal(t, "r1", focusedRosterName(t, fe))
	})
}

// TestNavCycleWalksTheWholeTree: [/] walks every agent depth-first by
// lineage, including the ones the strip leaves out -- that is what keeps a
// focus-relative strip from making anyone unreachable.
func TestNavCycleWalksTheWholeTree(t *testing.T) {
	handler := &focusShellHandler{target: "agent-chief"}
	fe := focusTestFrontend(t, hierarchyDB(t), handler)
	fe.enterNavMode()
	require.NotContains(t, rosterTabLabels(fe), "r1", "sanity: the reviewer starts off the strip")

	for _, want := range []string{"w1", "r1", "w2", "chief"} {
		pressNavKey(t, fe, ']')
		require.Equal(t, want, focusedRosterName(t, fe))
	}
	pressNavKey(t, fe, '[')
	require.Equal(t, "w2", focusedRosterName(t, fe))
}
