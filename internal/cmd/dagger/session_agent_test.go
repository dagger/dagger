package daggercmd

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/dagger/dagql/idtui"
	"github.com/dagger/dagger/engine/telemetryattrs"
	"github.com/dagger/dagger/internal/cmd/dagger/llmconfig"
	telemetry "github.com/dagger/otel-go"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	otellog "go.opentelemetry.io/otel/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// The two policies this slice is about are policies, not plumbing: WHO a
// submitted message goes to, and WHOSE business it is to stop a runtime. Both
// are exercised here against a fake runtime, with no engine — the point of
// hiding the handle behind agentRuntime (hack/designs/async-agents.md §5.1).

type fakeRuntime struct {
	mu         sync.Mutex
	sent       []string
	interrupts int
	resumes    int
	stops      int
	reseeds    int
	reseedErr  error
	compactErr error
	// refuseRunningReseed makes Reseed fail while the state is RUNNING, as
	// the engine's Agent.reseed does.
	refuseRunningReseed bool
	snapshot            core.ID
	state               core.AgentState
	delivered           chan string
	// verbs logs send, resume, interrupt and (successful) reseed calls in
	// order, for policies that are about sequencing.
	verbs []string
}

var _ agentRuntime = (*fakeRuntime)(nil)

func newFakeRuntime() *fakeRuntime {
	return &fakeRuntime{
		state:     core.AgentStateRunning,
		delivered: make(chan string, 8),
	}
}

func (f *fakeRuntime) SendMessage(_ context.Context, msg string) (agentMessage, error) {
	f.mu.Lock()
	f.sent = append(f.sent, msg)
	f.verbs = append(f.verbs, "send")
	f.mu.Unlock()
	f.delivered <- msg
	return fakeMessage{}, nil
}

func (f *fakeRuntime) Resume(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resumes++
	f.verbs = append(f.verbs, "resume")
	return nil
}

func (f *fakeRuntime) Interrupt(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.interrupts++
	f.verbs = append(f.verbs, "interrupt")
	f.state = core.AgentStatePaused
	return nil
}

func (f *fakeRuntime) State(context.Context) (core.AgentState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state, nil
}

func (f *fakeRuntime) setState(state core.AgentState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.state = state
}

func (f *fakeRuntime) SnapshotID(context.Context) (core.ID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snapshot, nil
}

func (f *fakeRuntime) Compact(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.verbs = append(f.verbs, "compact")
	f.snapshot = "after-compact"
	return f.compactErr
}

func (f *fakeRuntime) Stop(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stops++
	return nil
}

func (f *fakeRuntime) Reseed(context.Context, *core.LLM) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.reseedErr != nil {
		return f.reseedErr
	}
	if f.refuseRunningReseed && f.state == core.AgentStateRunning {
		// Mirrors the engine: Agent.reseed refuses a running agent.
		return errors.New("cannot reseed a running agent")
	}
	f.reseeds++
	f.verbs = append(f.verbs, "reseed")
	return nil
}

func (f *fakeRuntime) verbLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.verbs...)
}

func (f *fakeRuntime) reseedCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reseeds
}

func (f *fakeRuntime) counts() (sent, interrupts, stops int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sent), f.interrupts, f.stops
}

// awaitSend waits for a message to reach the runtime (Submit is
// fire-and-forget, so the send happens on its own goroutine).
func (f *fakeRuntime) awaitSend(t *testing.T) string {
	t.Helper()
	select {
	case msg := <-f.delivered:
		return msg
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the message to reach the runtime")
		return ""
	}
}

// awaitNoSend asserts nothing reaches the runtime.
func (f *fakeRuntime) awaitNoSend(t *testing.T) {
	t.Helper()
	select {
	case msg := <-f.delivered:
		t.Fatalf("unexpected message delivered: %q", msg)
	case <-time.After(50 * time.Millisecond):
	}
}

type fakeMessage struct{}

func (fakeMessage) Delivery(context.Context) (core.AgentMessageDelivery, error) {
	return core.AgentMessageDeliverySteered, nil
}

func (fakeMessage) Response(context.Context) (string, error) { return "", nil }

// testSession builds a session with no dagger client or frontend: enough for
// the routing and ownership policies, which must not need either.
func testSession(t *testing.T, names ...string) (*LLMSession, []*sessionAgent) {
	t.Helper()
	s := &LLMSession{plumbingCtx: context.Background()}
	var agents []*sessionAgent
	for _, name := range names {
		a := s.newAgent(name)
		a.bindRuntime(newFakeRuntime(), "agent-"+name, "", true)
		s.agents = append(s.agents, a)
		agents = append(agents, a)
	}
	if len(agents) > 0 {
		s.target = agents[0]
	}
	return s, agents
}

func runtimeOf(t *testing.T, a *sessionAgent) *fakeRuntime {
	t.Helper()
	rt, ok := a.runtime().(*fakeRuntime)
	require.True(t, ok, "conversation has no fake runtime bound")
	return rt
}

type sessionTitleLogRecorder struct {
	records []sdklog.Record
}

func (r *sessionTitleLogRecorder) OnEmit(_ context.Context, rec *sdklog.Record) error {
	r.records = append(r.records, rec.Clone())
	return nil
}

func (*sessionTitleLogRecorder) Shutdown(context.Context) error   { return nil }
func (*sessionTitleLogRecorder) ForceFlush(context.Context) error { return nil }
func (*sessionTitleLogRecorder) Enabled(context.Context, sdklog.EnabledParameters) bool {
	return true
}

func sessionTitleSpan(t *testing.T, spans []sdktrace.ReadOnlySpan, name string) sdktrace.ReadOnlySpan {
	t.Helper()
	for _, span := range spans {
		if span.Name() == name {
			return span
		}
	}
	t.Fatalf("span %q not recorded", name)
	return nil
}

func sessionTitleBoolAttr(span sdktrace.ReadOnlySpan, key attribute.Key) bool {
	for _, attr := range span.Attributes() {
		if attr.Key == key {
			return attr.Value.AsBool()
		}
	}
	return false
}

func TestSessionTitleGenerationTelemetryIsContained(t *testing.T) {
	spanRecorder := tracetest.NewSpanRecorder()
	tracerProvider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spanRecorder))
	t.Cleanup(func() { require.NoError(t, tracerProvider.Shutdown(context.Background())) })

	previousTracerProvider := otel.GetTracerProvider()
	otel.SetTracerProvider(tracerProvider)
	t.Cleanup(func() { otel.SetTracerProvider(previousTracerProvider) })

	ctx, plumbingSpan := Tracer().Start(context.Background(), "LLM plumbing", telemetry.Internal())
	session := &LLMSession{
		plumbingCtx: ctx,
		titleGenerator: func(ctx context.Context, _ *sessionAgent, _ string) (string, error) {
			tracer := trace.SpanFromContext(ctx).TracerProvider().Tracer("test")
			_, promptSpan := tracer.Start(ctx, "title prompt", trace.WithAttributes(
				attribute.String(telemetry.LLMRoleAttr, telemetry.LLMRoleUser),
			))
			promptSpan.End()
			_, replySpan := tracer.Start(ctx, "title reply", trace.WithAttributes(
				attribute.String(telemetry.LLMRoleAttr, telemetry.LLMRoleAssistant),
			))
			replySpan.End()
			return "Hide title generation", nil
		},
	}

	require.Equal(t, "Hide title generation", session.ensureTitle(session.newAgent("agent"), "fix the title leak"))
	plumbingSpan.End()

	spans := spanRecorder.Ended()
	generation := sessionTitleSpan(t, spans, "generate session title")
	prompt := sessionTitleSpan(t, spans, "title prompt")
	reply := sessionTitleSpan(t, spans, "title reply")

	require.True(t, sessionTitleBoolAttr(generation, telemetry.UIInternalAttr))
	require.True(t, sessionTitleBoolAttr(generation, telemetry.UIEncapsulateAttr))
	require.Equal(t, plumbingSpan.SpanContext().SpanID(), generation.Parent().SpanID())
	require.Equal(t, generation.SpanContext().SpanID(), prompt.Parent().SpanID())
	require.Equal(t, generation.SpanContext().SpanID(), reply.Parent().SpanID())
}

func TestSessionTitleGeneratedOncePublishedThroughTheAPI(t *testing.T) {
	spanRecorder := tracetest.NewSpanRecorder()
	tracerProvider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spanRecorder))
	t.Cleanup(func() { require.NoError(t, tracerProvider.Shutdown(context.Background())) })
	ctx, primary := tracerProvider.Tracer("test").Start(context.Background(), "dagger agent")

	logRecorder := new(sessionTitleLogRecorder)
	loggerProvider := sdklog.NewLoggerProvider(sdklog.WithProcessor(logRecorder))
	t.Cleanup(func() { require.NoError(t, loggerProvider.Shutdown(context.Background())) })
	ctx = telemetry.WithLoggerProvider(ctx, loggerProvider)
	plumbingCtx, plumbing := tracerProvider.Tracer("test").Start(ctx, "plumbing")

	calls := 0
	var published []string
	session := &LLMSession{
		plumbingCtx: plumbingCtx,
		titleGenerator: func(context.Context, *sessionAgent, string) (string, error) {
			calls++
			return "Title: Fix flaky cache tests.\nExtra explanation", nil
		},
		titlePublisher: func(ctx context.Context, title string) error {
			require.Equal(t, plumbing.SpanContext().SpanID(), trace.SpanContextFromContext(ctx).SpanID(), "the API call stays under plumbing")
			published = append(published, title)
			return nil
		},
	}
	agent := session.newAgent("agent")

	require.Equal(t, "Fix flaky cache tests", session.ensureTitle(agent, "please fix the cache tests"))
	require.Equal(t, "Fix flaky cache tests", session.ensureTitle(agent, "a later prompt"))
	require.Equal(t, 1, calls)
	require.Equal(t, []string{"Fix flaky cache tests"}, published)

	// The CLI names nothing itself: the rename arrives back from the engine.
	require.Empty(t, logRecorder.records)
	plumbing.End()
	primary.End()
	for _, span := range spanRecorder.Ended() {
		require.NotEqual(t, "Fix flaky cache tests", span.Name())
	}
}

func TestPrimarySpanNamerAppliesEngineRename(t *testing.T) {
	spanRecorder := tracetest.NewSpanRecorder()
	tracerProvider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spanRecorder))
	t.Cleanup(func() { require.NoError(t, tracerProvider.Shutdown(context.Background())) })
	_, primary := tracerProvider.Tracer("test").Start(context.Background(), "dagger session")
	loggerProvider := sdklog.NewLoggerProvider(sdklog.WithProcessor(primarySpanNamer{span: primary}))
	t.Cleanup(func() { require.NoError(t, loggerProvider.Shutdown(context.Background())) })

	emit := func(spanID trace.SpanID, role, body string) {
		ctx := trace.ContextWithSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{
			TraceID: primary.SpanContext().TraceID(), SpanID: spanID,
		}))
		var rec otellog.Record
		rec.SetBody(attribute.StringValue(body))
		if role != "" {
			rec.AddAttributes(attribute.String(telemetryattrs.LogRoleAttr, role))
		}
		loggerProvider.Logger("engine").Emit(ctx, rec)
	}
	// Ordinary output on the primary span, and renames of other spans, are
	// left alone.
	emit(primary.SpanContext().SpanID(), "", "hello")
	emit(trace.SpanID{9}, telemetryattrs.LogRoleSpanName, "Other")
	emit(primary.SpanContext().SpanID(), telemetryattrs.LogRoleSpanName, "Deploy the docs")
	primary.End()
	require.Len(t, spanRecorder.Ended(), 1)
	require.Equal(t, "Deploy the docs", spanRecorder.Ended()[0].Name())
}

func TestSessionTitleFallsBackAndResetsForBranch(t *testing.T) {
	calls := 0
	session := &LLMSession{
		titleGenerator: func(context.Context, *sessionAgent, string) (string, error) {
			calls++
			return "", errors.New("small model unavailable")
		},
	}
	agent := session.newAgent("agent")
	prompt := "  Investigate why the telemetry exporter sometimes deadlocks while shutting down cleanly  "

	first := session.ensureTitle(agent, prompt)
	require.Equal(t, "Investigate why the telemetry exporter sometimes deadlocks…", first)
	require.Equal(t, first, session.ensureTitle(agent, "ignored"))
	require.Equal(t, 1, calls)

	session.resetTitle()
	require.Equal(t, "Name the resumed session", session.ensureTitle(agent, "Name the resumed session"))
	require.Equal(t, 2, calls)
}

func TestNormalizeSessionTitle(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		input string
		want  string
	}{
		"empty":      {" \n ", ""},
		"label":      {" TITLE: Add OTLP title emission. ", "Add OTLP title emission"},
		"quotes":     {"`Repair agent autosaves`", "Repair agent autosaves"},
		"first line": {"Debug session restore\nThis is an explanation", "Debug session restore"},
		"unicode":    {"Improve 🗡️ agent naming", "Improve 🗡️ agent naming"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, normalizeSessionTitle(tc.input))
		})
	}
}

// TestSubmitGoesToTheFocusedAgentNotTheBusyOne is the routing rule the whole
// split exists for: a message follows FOCUS. Before the split the frontend
// handed a submitted message to whichever agent owned the in-flight turn,
// which with a roster is routinely somebody else's conversation.
func TestSubmitGoesToTheFocusedAgentNotTheBusyOne(t *testing.T) {
	s, agents := testSession(t, "chief", "scout")
	chief, scout := agents[0], agents[1]

	// The scout is mid-turn; the chief (focused) is not.
	scout.beginTurn(func(error) {})

	// Nothing absorbs it: the focused conversation has no open turn, so the
	// caller must open one rather than steer the busy agent.
	require.False(t, s.SubmitToTarget("for the chief"))
	runtimeOf(t, scout).awaitNoSend(t)

	// Focus the scout: now its open turn absorbs the message.
	s.SetTarget(scout)
	require.True(t, s.SubmitToTarget("for the scout"))
	require.Equal(t, "for the scout", runtimeOf(t, scout).awaitSend(t))

	sent, _, _ := runtimeOf(t, chief).counts()
	require.Zero(t, sent, "the chief must not have received anything")
}

// TestSubmitBuffersWhileTheTurnIsStillOpening: sending the prompt takes
// engine round-trips, and a message typed during that window must join the
// turn being opened rather than open a rival one -- a rival submit would
// re-run reference attachment and auto-compaction, either of which can
// replace the LLM wholesale and stop the runtime mid-turn.
func TestSubmitBuffersWhileTheTurnIsStillOpening(t *testing.T) {
	s, _ := testSession(t)
	opening := s.newAgent("fresh")
	s.agents = append(s.agents, opening)
	s.SetTarget(opening)

	// No turn at all: nothing absorbs the message.
	require.False(t, s.SubmitToTarget("nobody home"))

	// A turn is opening, but has no runtime yet: accepted and buffered.
	opening.beginTurn(func(error) {})
	require.True(t, s.SubmitToTarget("typed while spawning"))

	// The submit that opened the turn flushes the buffer once its runtime
	// exists, so the message lands on the record behind the prompt.
	rt := newFakeRuntime()
	opening.bindRuntime(rt, "agent-fresh", "", true)
	opening.flushPending(rt)
	require.Equal(t, "typed while spawning", rt.awaitSend(t))
}

// TestSubmitNeedsATurn: with no turn open the message is not absorbed, so the
// caller opens one.
func TestSubmitNeedsATurn(t *testing.T) {
	s, agents := testSession(t, "chief")
	chief := agents[0]

	require.False(t, s.SubmitToTarget("no turn open"))

	chief.beginTurn(func(error) {})
	require.True(t, s.SubmitToTarget("absorbed"))
	require.Equal(t, "absorbed", runtimeOf(t, chief).awaitSend(t))
}

// TestInterruptTargetPreemptsTheFocusedAgent locks in Ctrl-C's addressing:
// it names the focused agent's runtime rather than re-pointing a cancel at
// whichever turn holds the client. An agent that is running but is not the
// one blocking the client used to be uninterruptible from the client at all.
func TestInterruptTargetPreemptsTheFocusedAgent(t *testing.T) {
	s, agents := testSession(t, "chief", "scout")
	chief, scout := agents[0], agents[1]

	// The scout holds the only in-flight turn, but the chief has focus.
	scout.beginTurn(func(error) {})

	require.True(t, s.InterruptTarget())
	require.Eventually(t, func() bool {
		_, interrupts, _ := runtimeOf(t, chief).counts()
		return interrupts == 1
	}, 5*time.Second, 10*time.Millisecond, "the focused agent's runtime must be interrupted")

	_, scoutInterrupts, _ := runtimeOf(t, scout).counts()
	require.Zero(t, scoutInterrupts, "the busy agent must be left alone")
}

// TestInterruptSkipsAnIdleRuntime: interrupt on an idle agent is equivalent to
// pause, so Ctrl-C on a quiet prompt -- which is mostly how it is used, to
// clear a half-typed line -- must not park the agent.
func TestInterruptSkipsAnIdleRuntime(t *testing.T) {
	s, agents := testSession(t, "chief")
	chief := agents[0]
	rt := runtimeOf(t, chief)
	rt.setState(core.AgentStateIdle)

	require.True(t, s.InterruptTarget())
	require.Never(t, func() bool {
		_, interrupts, _ := rt.counts()
		return interrupts > 0
	}, 200*time.Millisecond, 10*time.Millisecond)

	// Once it is genuinely working, the same keypress preempts it.
	rt.setState(core.AgentStateRunning)
	require.True(t, s.InterruptTarget())
	require.Eventually(t, func() bool {
		_, interrupts, _ := rt.counts()
		return interrupts == 1
	}, 5*time.Second, 10*time.Millisecond)
}

// TestInterruptTargetCancelsItsOwnTurn: with a turn in flight on the focused
// conversation, cancelling that turn's response request is the interrupt -- WithPrompt
// then issues the server-side preempt and re-roots on the kept prefix, so
// interrupting twice would be wrong.
func TestInterruptTargetCancelsItsOwnTurn(t *testing.T) {
	s, agents := testSession(t, "chief")
	chief := agents[0]

	var canceled error
	chief.beginTurn(func(cause error) { canceled = cause })

	require.True(t, s.InterruptTarget())
	require.True(t, errors.Is(canceled, errAgentInterrupted))

	_, interrupts, _ := runtimeOf(t, chief).counts()
	require.Zero(t, interrupts, "the turn's own path issues the server-side interrupt")
}

// TestInterruptDropsMessagesBufferedDuringTurnOpen covers the pre-runtime queue:
// a follow-up accepted while spawn is opening must not race flushPending after
// Ctrl-C and become stale input on the newly created runtime.
func TestInterruptDropsMessagesBufferedDuringTurnOpen(t *testing.T) {
	s, _ := testSession(t)
	opening := s.newAgent("opening")
	s.agents = append(s.agents, opening)
	s.SetTarget(opening)

	var canceled error
	opening.beginTurn(func(cause error) { canceled = cause })
	require.True(t, s.SubmitToTarget("queued while spawning"))

	require.True(t, s.InterruptTarget())
	require.ErrorIs(t, canceled, errAgentInterrupted)

	// Even if the spawn finishes after Ctrl-C, flushPending has nothing stale
	// left to deliver.
	rt := newFakeRuntime()
	opening.bindRuntime(rt, "agent-opening", "", true)
	opening.flushPending(rt)
	rt.awaitNoSend(t)
}

// TestRewindWaitsForTheCanceledTurnAndPreservesFocus verifies the client seam
// around Agent.reseed: edit cancels only the focused turn, waits for its cleanup
// barrier, then reseeds the same runtime. A background agent is untouched.
func TestRewindWaitsForTheCanceledTurnAndPreservesFocus(t *testing.T) {
	s, agents := testSession(t, "chief", "scout")
	chief, scout := agents[0], agents[1]
	chiefRT, scoutRT := runtimeOf(t, chief), runtimeOf(t, scout)

	// Model WithPrompt's ordering: its save is scheduled before endTurn. Hold
	// that save open so the test proves rewind drains it as well as the turn.
	saveStarted := make(chan struct{})
	saveRelease := make(chan struct{})
	s.onStep = func(*sessionAgent) {
		close(saveStarted)
		<-saveRelease
	}

	// The cancel cause lands from rewind's goroutine while the test polls it.
	var (
		canceledL sync.Mutex
		canceled  error
	)
	chief.beginTurn(func(cause error) {
		canceledL.Lock()
		defer canceledL.Unlock()
		canceled = cause
	})
	s.stepped(chief)
	<-saveStarted
	done := make(chan error, 1)
	go func() {
		done <- chief.rewindRuntime(context.Background(), nil)
	}()

	require.Eventually(t, func() bool {
		canceledL.Lock()
		defer canceledL.Unlock()
		return errors.Is(canceled, errAgentRewound)
	}, time.Second, 10*time.Millisecond)
	require.Zero(t, chiefRT.reseedCount(), "reseed must wait for old turn cleanup")

	chief.endTurn()
	select {
	case err := <-done:
		t.Fatalf("rewind completed before the abandoned save drained: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(saveRelease)
	require.NoError(t, <-done)
	require.Equal(t, 1, chiefRT.reseedCount())
	require.Same(t, chiefRT, chief.runtime(), "rewind preserves instance identity")

	_, scoutInterrupts, scoutStops := scoutRT.counts()
	require.Zero(t, scoutInterrupts)
	require.Zero(t, scoutStops)
	require.Zero(t, scoutRT.reseedCount(), "rewind must not mutate another agent")

	// An attached focused agent (a worker focused from the roster) is the
	// agent the user is editing: rewind interrupts the work it is doing on its
	// own, then reseeds that same runtime in place -- it is never detached,
	// which would fork a same-named duplicate on the next prompt.
	attached := s.newAgent("attached")
	attachedRT := newFakeRuntime()
	attachedRT.refuseRunningReseed = true
	attached.bindRuntime(attachedRT, "agent-attached", "encoded", false)
	require.NoError(t, attached.rewindRuntime(context.Background(), nil))
	require.Same(t, attachedRT, attached.runtime(), "rewind keeps the attached runtime")
	require.Equal(t, "agent-attached", attached.agentHandle, "rewind keeps the roster entry")
	_, attachedInterrupts, attachedStops := attachedRT.counts()
	require.Equal(t, 1, attachedInterrupts)
	require.Zero(t, attachedStops)
	require.Equal(t, 1, attachedRT.reseedCount())

	// A refused reseed abandons the edit without detaching: the conversation
	// stays bound to the agent it was.
	attachedRT.reseedErr = errors.New("refused")
	require.Error(t, attached.rewindRuntime(context.Background(), nil))
	require.Same(t, attachedRT, attached.runtime())
}

// TestDropAgentStopsOnlyWhatTheSessionSpawned is the ownership rule: clearing
// a conversation you merely attached to must never stop somebody else's
// worker. dropAgent is the choke point every wholesale LLM replacement goes
// through, so this is the only place that guarantee can be enforced.
func TestDropAgentStopsOnlyWhatTheSessionSpawned(t *testing.T) {
	s, agents := testSession(t, "own")
	own := agents[0]

	attached := s.newAgent("someone-elses")
	attachedRT := newFakeRuntime()
	attached.bindRuntime(attachedRT, "agent-attached", "encoded-handle", false)
	s.agents = append(s.agents, attached)

	attached.dropAgent()
	require.Nil(t, attached.runtime(), "the handle is forgotten either way")
	require.Eventually(t, func() bool {
		_, _, stops := attachedRT.counts()
		return stops == 0
	}, 200*time.Millisecond, 10*time.Millisecond)

	ownRT := runtimeOf(t, own)
	own.dropAgent()
	require.Eventually(t, func() bool {
		_, _, stops := ownRT.counts()
		return stops == 1
	}, 5*time.Second, 10*time.Millisecond, "a runtime this session spawned is stopped")
}

// TestReseedKeepsTheInstance is the continuity rule: a wholesale LLM
// replacement reseeds the conversation's runtime in place -- same instance, no
// stop, no successor -- instead of minting a STOPPED tombstone per
// replacement. Ownership does not gate it: an attached runtime (a worker
// focused from the roster) is the agent the user is operating on, and
// refusing it used to detach the conversation and fork a duplicate.
func TestReseedKeepsTheInstance(t *testing.T) {
	s, agents := testSession(t, "own")
	own := agents[0]

	// Owned runtime: reseeded in place, still bound, never stopped.
	require.NoError(t, own.reseedAgent(nil))
	ownRT := runtimeOf(t, own)
	require.Equal(t, 1, ownRT.reseedCount())
	_, _, stops := ownRT.counts()
	require.Zero(t, stops, "reseed must not stop the runtime")
	require.NotNil(t, own.runtime(), "the runtime stays bound")

	// Attached runtime: reseeded in place just the same, never stopped.
	attached := s.newAgent("someone-elses")
	attachedRT := newFakeRuntime()
	attached.bindRuntime(attachedRT, "agent-attached", "encoded-handle", false)
	require.NoError(t, attached.reseedAgent(nil))
	require.Equal(t, 1, attachedRT.reseedCount())
	_, _, stops = attachedRT.counts()
	require.Zero(t, stops)
	require.Same(t, attachedRT, attached.runtime())

	// A refused reseed is reported; reseedAgent itself never detaches.
	attachedRT.reseedErr = errors.New("refused")
	require.Error(t, attached.reseedAgent(nil))
	require.NotNil(t, attached.runtime(), "reseedAgent itself never detaches")

	// A conversation with no runtime has nothing to swap: success, so the
	// caller does NOT drop -- the next prompt submit spawns fresh anyway.
	fresh := s.newAgent("unspawned")
	require.NoError(t, fresh.reseedAgent(nil))
}

func TestStatusSubscriptionLabelFollowsProvider(t *testing.T) {
	cfg := &llmconfig.Config{LLM: llmconfig.LLMConfig{
		DefaultProvider: "openai-codex",
		Providers: map[string]llmconfig.Provider{
			"openai-codex": {Enabled: true, AuthType: "oauth", SubscriptionType: "chatgpt"},
			"anthropic":    {Enabled: true, APIKey: "test-key"},
		},
	}}
	useTempLLMConfig(t, cfg)
	dag, err := dagger.Connect(t.Context(), dagger.WithConn(agentTestConn{do: func(*http.Request) (*http.Response, error) {
		body := `{"data":{"node":{"contextTokens":0,"contextWindow":0,"provider":"","tokenUsage":{"inputTokens":0,"outputTokens":0,"cachedTokenReads":0,"cachedTokenWrites":0}}}}`
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	}}))
	require.NoError(t, err)
	t.Cleanup(func() { dag.Close() })
	s, agents := testSession(t, "main", "worker")
	var status idtui.StatusLineData
	s.frontend = &idtui.FrontendMock{
		SetStatusLineFunc:     func(data idtui.StatusLineData) { status = data },
		SetSidebarContentFunc: func(idtui.SidebarSection) {},
	}
	llm := core.Ref[*core.LLM](core.NewQuery(dag), "status-llm")
	check := func(agent *sessionAgent, provider, model, wantLabel string) {
		t.Helper()
		s.target = agent
		agent.provider = provider
		agent.model = model
		require.NoError(t, agent.updateStatusLine(llm))
		require.Equal(t, model, status.Model)
		require.Equal(t, wantLabel, status.SubscriptionLabel)
	}
	check(agents[0], "openai-codex", "gpt-6-astra", "ChatGPT")
	// Switching models or focused agents must not retain the default's label.
	check(agents[0], "anthropic", "claude-opus-5-5", "")
	check(agents[1], "openai-codex", "gpt-6-astra", "ChatGPT")
	check(agents[0], "anthropic", "claude-opus-5-5", "")

	// Setup/re-authentication changes the plan without changing the provider.
	cfg.LLM.Providers["anthropic"] = llmconfig.Provider{Enabled: true, AuthType: "oauth", SubscriptionType: "pro"}
	require.NoError(t, cfg.Save())
	check(agents[0], "anthropic", "claude-opus-5-5", "Claude Pro")
	cfg.LLM.Providers["anthropic"] = llmconfig.Provider{Enabled: true, AuthType: "oauth", SubscriptionType: "max"}
	require.NoError(t, cfg.Save())
	check(agents[0], "anthropic", "claude-opus-5-5", "Claude Max")
	cfg.LLM.Providers["anthropic"] = llmconfig.Provider{Enabled: false, AuthType: "oauth", SubscriptionType: "max"}
	require.NoError(t, cfg.Save())
	check(agents[0], "anthropic", "claude-opus-5-5", "")
	check(agents[0], "local", "custom-model", "")
	check(agents[0], "", "unresolved-model", "")
}

// modelOnlyDag answers the LLM model/provider reads setLLM makes, enough to
// drive updateLLM without an engine.
func modelOnlyDag(t *testing.T) *dagger.Client {
	t.Helper()
	dag, err := dagger.Connect(t.Context(), dagger.WithConn(agentTestConn{do: func(req *http.Request) (*http.Response, error) {
		var query dagger.Request
		require.NoError(t, json.NewDecoder(req.Body).Decode(&query))
		require.Regexp(t, "model|provider|autoCompactionEnabled", query.Query)
		body := `{"data":{"node":{"model":"test-model","provider":"local","autoCompactionEnabled":true}}}`
		if strings.Contains(query.Query, "withModel") {
			// .clear re-applies the selected model and provider to the reset base.
			body = `{"data":{"node":{"withModel":{"model":"test-model","provider":"local","autoCompactionEnabled":true}}}}`
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	}}))
	require.NoError(t, err)
	t.Cleanup(func() { dag.Close() })
	return dag
}

// focusedWorker builds a session whose own agent is "agent" and which has
// focused an ATTACHED worker "alice" -- the shape `dagger agent` has after the
// user's agent staff-spawns a worker and the user presses ctrl+2.
func focusedWorker(t *testing.T) (*LLMSession, *sessionAgent, *fakeRuntime) {
	t.Helper()
	dag := modelOnlyDag(t)
	s, agents := testSession(t, "agent")
	s.dag = dag
	agents[0].llm = core.Ref[*core.LLM](core.NewQuery(dag), "agent-llm")
	alice := s.newAgent("alice")
	alice.llm = core.Ref[*core.LLM](core.NewQuery(dag), "alice-llm")
	// As attach sets it: .clear resets to the traced snapshot sans history.
	alice.tracedReset = core.Ref[*core.LLM](core.NewQuery(dag), "alice-reset")
	aliceRT := newFakeRuntime()
	aliceRT.refuseRunningReseed = true
	aliceRT.setState(core.AgentStateIdle)
	alice.bindRuntime(aliceRT, "agent-alice", "encoded-alice", false)
	s.agents = append(s.agents, alice)
	s.SetTarget(alice)
	return s, alice, aliceRT
}

// requireStillAlice asserts the focused worker is still the same agent: same
// runtime, same roster entry, still focused, never stopped, and no second
// conversation in the session.
func requireStillAlice(t *testing.T, s *LLMSession, alice *sessionAgent, aliceRT *fakeRuntime) {
	t.Helper()
	require.Same(t, aliceRT, alice.runtime(), "the worker's runtime stays bound")
	require.Same(t, alice, s.Target(), "focus stays on the worker")
	require.Equal(t, "agent-alice", s.TargetAgentID(), "the conversation still maps to its roster entry")
	require.Same(t, alice, s.agentByHandle("agent-alice"))
	require.False(t, alice.owned, "an attached runtime stays attached")
	require.Len(t, s.agents, 2, "no duplicate conversation")
	_, _, stops := aliceRT.counts()
	require.Zero(t, stops, "an attached runtime is never stopped")
}

// TestCompactingAFocusedWorkerReseedsItInPlace is the /compact bug: updateLLM
// on an attached worker used to refuse the reseed and detach, clearing the
// roster mapping (the view fell back to the main agent) and making the next
// prompt spawn a same-named duplicate.
func TestCompactingAFocusedWorkerReseedsItInPlace(t *testing.T) {
	s, alice, aliceRT := focusedWorker(t)

	compacted := core.Ref[*core.LLM](core.NewQuery(s.dag), "compacted")
	require.NoError(t, alice.updateLLM(compacted))
	require.Equal(t, 1, aliceRT.reseedCount(), "the worker adopts the compacted conversation")
	require.Same(t, compacted, alice.llm)
	requireStillAlice(t, s, alice, aliceRT)

	// .clear goes the same way: reseeded in place, not stopped or detached.
	require.NoError(t, alice.Clear(t.Context()))
	require.Equal(t, 2, aliceRT.reseedCount())
	requireStillAlice(t, s, alice, aliceRT)
}

// TestRefusedReseedDetachesLoudly: when the engine genuinely refuses the swap,
// the conversation detaches (stopping only what it owns) and adopts the new
// value -- but says so, instead of silently forking a duplicate on the next
// prompt.
func TestRefusedReseedDetachesLoudly(t *testing.T) {
	s, alice, aliceRT := focusedWorker(t)
	aliceRT.reseedErr = errors.New("engine says no")

	replacement := core.Ref[*core.LLM](core.NewQuery(s.dag), "replacement")
	err := alice.updateLLM(replacement)
	var detached *agentDetachedError
	require.ErrorAs(t, err, &detached)
	require.ErrorContains(t, err, "engine says no")
	require.ErrorContains(t, err, "alice")
	require.Nil(t, alice.runtime(), "the fallback detaches")
	require.Same(t, replacement, alice.llm, "the replacement is still adopted")
	require.Never(t, func() bool {
		_, _, stops := aliceRT.counts()
		return stops > 0
	}, 100*time.Millisecond, 10*time.Millisecond, "an attached runtime is never stopped")

	// An owned runtime is stopped by the same fallback.
	own := s.agents[0]
	ownRT := runtimeOf(t, own)
	ownRT.reseedErr = errors.New("engine says no")
	require.ErrorAs(t, own.updateLLM(replacement), &detached)
	require.Eventually(t, func() bool {
		_, _, stops := ownRT.counts()
		return stops == 1
	}, 5*time.Second, 10*time.Millisecond)
}

// TestBranchReseedsTheFocusedWorkerInPlace is the `b` bug on a worker: the
// branch must interrupt the worker if it is running (the engine refuses to
// reseed a running agent) and reseed it in place.
func TestBranchReseedsTheFocusedWorkerInPlace(t *testing.T) {
	s, alice, aliceRT := focusedWorker(t)
	aliceRT.setState(core.AgentStateRunning)
	h := &shellCallHandler{dag: s.dag, mode: modeShell, llmSession: s}

	work := h.BranchFromID(t.Context(), "branch-point", idtui.BranchSummary{})
	// Focus moving after the branch was requested must not redirect it.
	s.SetTarget(s.agents[0])
	work()

	_, interrupts, _ := aliceRT.counts()
	require.Equal(t, 1, interrupts, "a running worker is interrupted before reseed")
	require.Equal(t, 1, aliceRT.reseedCount())
	require.Equal(t, modePrompt, h.mode)
	s.SetTarget(alice)
	requireStillAlice(t, s, alice, aliceRT)
	require.Zero(t, runtimeOf(t, s.agents[0]).reseedCount(), "the main agent is untouched")
}

// TestBranchMidTurnWaitsForTheTurn: branching the main agent while its own
// client turn is in flight used to reseed a RUNNING agent, which the engine
// refuses -- and the fallback then STOPPED the main agent so the next prompt
// spawned a duplicate. Branch now cancels the turn and waits for its cleanup
// (which parks the agent) before reseeding, like rewind.
func TestBranchMidTurnWaitsForTheTurn(t *testing.T) {
	s, _, _ := focusedWorker(t)
	main := s.agents[0]
	s.SetTarget(main)
	mainRT := runtimeOf(t, main)
	mainRT.refuseRunningReseed = true
	h := &shellCallHandler{dag: s.dag, mode: modePrompt, llmSession: s}

	// Model WithPrompt: on cancel, its cleanup interrupts the runtime (parking
	// it PAUSED) and only then ends the turn.
	var cause error
	canceled := make(chan struct{})
	main.beginTurn(func(c error) {
		cause = c
		close(canceled)
	})
	go func() {
		<-canceled
		mainRT.Interrupt(context.Background()) //nolint:errcheck
		main.endTurn()
	}()

	h.BranchFromID(t.Context(), "branch-point", idtui.BranchSummary{})()
	require.ErrorIs(t, cause, errAgentRewound)
	require.Equal(t, 1, mainRT.reseedCount(), "reseeded once the turn parked")
	require.Same(t, mainRT, main.runtime(), "the main agent keeps its runtime")
	_, _, stops := mainRT.counts()
	require.Zero(t, stops, "the main agent is never stopped by a branch")
}

// TestFocusResolvesToAnExistingConversation: focusing an agent the session
// already drives -- its own, most importantly -- must retarget it rather than
// attach a second conversation to one runtime. That correlation is exactly
// what the runtime's runtime handle buys.
func TestFocusResolvesToAnExistingConversation(t *testing.T) {
	s, agents := testSession(t, "chief", "scout")
	chief, scout := agents[0], agents[1]

	require.Equal(t, chief, s.Target())
	require.Equal(t, "agent-chief", s.TargetAgentID())

	// No encoded handle needed: the session already holds this one.
	require.NoError(t, s.Focus(context.Background(), "agent-scout", "scout", ""))
	require.Equal(t, scout, s.Target())
	require.Equal(t, "agent-scout", s.TargetAgentID())
	require.Len(t, s.agents, 2, "focusing a held agent must not add a conversation")

	// An agent nobody holds, with no rebuilt handle, cannot be attached to --
	// and the error must say so rather than silently focusing nothing.
	err := s.Focus(context.Background(), "agent-ghost", "ghost", "")
	require.ErrorContains(t, err, "not addressable")
	require.Equal(t, scout, s.Target(), "a failed attach leaves focus where it was")
}
