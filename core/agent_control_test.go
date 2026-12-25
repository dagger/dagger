package core

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/agentcontrol"
	telemetry "github.com/dagger/otel-go"
	"github.com/stretchr/testify/require"
	sdklog "go.opentelemetry.io/otel/sdk/log"
)

func TestIdleNotificationAfterCompaction(t *testing.T) {
	srv := newCoreDagqlServerForTest(t, &Query{})
	srv.InstallObject(dagql.NewClass[*LLM](srv))
	llm, err := (&Query{}).NewLLM(t.Context(), "test", "")
	require.NoError(t, err)
	answer := func(llm *LLM, text string) *LLM {
		return llm.WithPrompt("request").WithResponse([]*LLMContentBlock{{Kind: LLMContentText, Text: text}}, LLMTokenUsage{})
	}
	rt := &AgentRuntime{}
	notice := func(llm *LLM, step bool) string {
		last, err := dagql.NewObjectResultForCall(llm, srv, testResultCall("llm", &LLM{}, nil))
		require.NoError(t, err)
		rt.last = last
		if step {
			rt.captureStepReplyLocked()
		}
		return rt.eventTextLocked(AgentStateIdle)
	}
	llm = answer(llm, "original answer")
	before := notice(llm, true)
	require.Contains(t, before, "original answer")
	for range 2 {
		llm, err = llm.WithCompactionSummary("not an answer", LLMTokenUsage{})
		require.NoError(t, err)
		require.Equal(t, before, notice(llm, false))
	}
	require.NotContains(t, notice(answer(llm, ""), true), "final reply")
	llm = answer(llm, "new answer")
	require.Contains(t, notice(llm, true), "new answer")
	require.NotContains(t, notice(answer(llm, ""), true), "final reply", "even a retained answer is not this turn's result")
}

func TestControlPublishesComposedSeed(t *testing.T) {
	_, ctx := stateRecorderCtx(t)
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = dagql.ContextWithCache(ctx, cache)
	srv := newCoreDagqlServerForTest(t, &Query{})
	srv.InstallObject(dagql.NewClass[*LLM](srv))
	frame := testResultCall("__withOwnerAgent", &LLM{}, testResultCall("withSystemPrompt", &LLM{}, nil))
	seed, err := dagql.NewObjectResultForCall(&LLM{OwnerAgentHandle: "composed"}, srv, frame)
	require.NoError(t, err)
	rt := testRuntime(t, ctx)
	rt.composing = true
	rt.controlDigest = "old-seed"
	require.NoError(t, rt.CompleteComposition(ctx, rt.self, seed))
	digest, err := seed.RecipeDigest(ctx)
	require.NoError(t, err)
	require.Equal(t, digest.String(), rt.controlDigest, "restore must use the composed seed, not the provisional conversation")
	require.Equal(t, digest.String(), rt.controlLast.Digest)
	require.Empty(t, rt.controlCaptureError)
}

func TestControlPublishesCommittedCallLeaf(t *testing.T) {
	rec, ctx := stateRecorderCtx(t)
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = dagql.ContextWithCache(ctx, cache)
	srv := newCoreDagqlServerForTest(t, &Query{})
	srv.InstallObject(dagql.NewClass[*LLM](srv))
	root := testResultCall("llm", &LLM{}, nil)
	frame := testResultCall("withResponse", &LLM{}, root)
	// No reconstructible in-memory MCP state: publication must use the actual
	// committed call, not synthesize a conversation from the LLM's contents.
	value, err := dagql.NewObjectResultForCall(&LLM{}, srv, frame)
	require.NoError(t, err)
	attached, err := cache.GetOrInitCall(ctx, "committed-leaf", srv,
		&dagql.CallRequest{ResultCall: frame}, dagql.ValueFunc(value))
	require.NoError(t, err)
	committed := attached.(dagql.ObjectResult[*LLM])
	handle, err := committed.ID()
	require.NoError(t, err)
	require.True(t, handle.IsHandle())
	committedFrame, err := committed.ResultCall()
	require.NoError(t, err)
	payload, err := committedFrame.CallPB(ctx)
	require.NoError(t, err)

	// A later descendant call in the resolver context is not the committed tip.
	descendant := testResultCall("withToolResult", &LLM{}, frame)
	ctx = dagql.ContextWithCall(ctx, descendant)
	rt := testRuntime(t, ctx)
	rt.testTransition(func() { rt.commitLast(ctx, committed) })
	rt.testTransition(func() { rt.paused = true })
	next, err := dagql.NewObjectResultForCall(&LLM{}, srv, descendant)
	require.NoError(t, err)
	nextPayload, err := descendant.CallPB(ctx)
	require.NoError(t, err)
	rt.testTransition(func() { rt.commitLast(ctx, next) })

	rec.mu.Lock()
	defer rec.mu.Unlock()
	require.Len(t, rec.control, 3)
	require.Len(t, rec.records, 3, "agent publication does not re-emit call payloads")
	for i, record := range rec.control {
		projection, _, err := agentcontrol.Decode(record)
		require.NoError(t, err)
		require.Empty(t, projection.CaptureError)
		require.EqualValues(t, i+1, projection.Revision)
		want := payload.Digest
		if i == 2 {
			want = nextPayload.Digest
		}
		require.Equal(t, want, projection.Digest)
		if i > 0 {
			require.Equal(t, "PAUSED", projection.State)
		}
	}
}

func TestControlCaptureFailureReplacesPreviousAnchor(t *testing.T) {
	rec, ctx := stateRecorderCtx(t)
	rt := testRuntime(t, ctx)
	rt.testTransition(func() {})
	rt.testTransition(func() {
		rt.commitLast(ctx, dagql.ObjectResult[*LLM]{})
	})
	rec.mu.Lock()
	defer rec.mu.Unlock()
	require.Len(t, rec.control, 2)
	first, _, err := agentcontrol.Decode(rec.control[0])
	require.NoError(t, err)
	last, _, err := agentcontrol.Decode(rec.control[1])
	require.NoError(t, err)
	require.NotEmpty(t, first.Digest)
	require.Empty(t, last.Digest)
	require.ErrorContains(t, errors.New(last.CaptureError), "no committed conversation")
	require.Greater(t, last.Revision, first.Revision)
	_, err = last.RestoreState()
	require.Error(t, err)
}

func TestNotifySkipsLevelCheckForInertRestore(t *testing.T) {
	registry := NewAgentRuntimes()
	ctx := testAgentContext(t, t.Context(), "worker", "worker")
	worker, _ := AgentFromContext(ctx)
	ctx = testAgentContext(t, ctx, "chief", "chief")
	chief, _ := AgentFromContext(ctx)
	watched := newAgentRuntime(registry, "worker", worker)
	subscriber := newAgentRuntime(registry, "chief", chief)
	watched.restored, subscriber.restored = true, true
	registry.entries["worker"], registry.entries["chief"] = watched, subscriber
	require.NoError(t, registry.Notify(ctx, worker, chief, []AgentState{AgentStateIdle}))
	watched.mu.Lock()
	require.Empty(t, watched.eventQueue, "restoration does not announce a historical completion")
	require.False(t, watched.eventDispatchRunning)
	watched.mu.Unlock()
	require.Empty(t, subscriber.mailbox, "restoration does not enqueue a historical completion")
	require.False(t, subscriber.started, "restoration never launches a model loop")
	watched.mu.Lock()
	// Hold event dispatch so assertions can inspect the deterministic queue.
	watched.eventDispatchRunning = true
	watched.transitionLocked(func() { watched.stepping = true })
	watched.transitionLocked(func() { watched.stepping = false })
	require.Empty(t, watched.eventQueue, "state alone is not a committed-work watermark")
	watched.transitionLocked(func() { watched.stepping = true })
	watched.transitionLocked(func() { watched.idleEventDue = true; watched.stepping = false })
	require.Len(t, watched.eventQueue, 1, "a new committed turn notifies the restored subscriber")
	require.Equal(t, "chief", watched.eventQueue[0].subscriberKey)
	watched.eventQueue = nil
	watched.mu.Unlock()
	require.NoError(t, registry.Notify(ctx, worker, chief, []AgentState{AgentStateFailed}))
	watched.mu.Lock()
	watched.transitionLocked(func() { watched.stepping = true })
	watched.transitionLocked(func() { watched.idleEventDue = true; watched.stepping = false })
	require.Empty(t, watched.eventQueue, "replacement filter suppresses nonmatching states")
	watched.transitionLocked(func() { watched.done = true; watched.loopErr = errors.New("failed") })
	require.Len(t, watched.eventQueue, 1)
	watched.eventQueue = nil
	watched.mu.Unlock()
	require.NoError(t, registry.Notify(ctx, worker, chief, nil))
	watched.mu.Lock()
	require.Empty(t, watched.subs["chief"].states)
	watched.mu.Unlock()

	// Once activated, or when never restored, the watched agent's current
	// state was reached in this session and the level check applies again.
	for _, tc := range []struct {
		name                string
		restored, activated bool
	}{
		{"activated restore", true, true},
		{"fresh entry", false, false},
	} {
		watched.mu.Lock()
		watched.restored, watched.activated = tc.restored, tc.activated
		watched.mu.Unlock()
		require.NoError(t, registry.Notify(ctx, worker, chief, []AgentState{AgentStateFailed}), tc.name)
		watched.mu.Lock()
		require.Len(t, watched.eventQueue, 1, tc.name)
		watched.eventQueue = nil
		watched.mu.Unlock()
	}
}

func TestCloseControlWaitsForProducersAndPreservesCause(t *testing.T) {
	rec, ctx := stateRecorderCtx(t)
	rt := testRuntime(t, ctx)
	registry := NewAgentRuntimes()
	registry.entries[rt.key] = rt
	rt.started = true
	loopCtx, cancel := context.WithCancelCause(context.Background())
	rt.cancel = cancel
	rt.testTransition(func() { rt.paused = true })
	unwound := make(chan struct{})
	go func() {
		defer close(unwound)
		<-loopCtx.Done()
		time.Sleep(10 * time.Millisecond)
		rt.testTransition(func() { rt.done = true }) // the loop's completed unwind
	}()
	cause := errors.New("session transport closed")
	require.NoError(t, registry.KillAll(t.Context(), cause))
	<-unwound
	require.ErrorIs(t, context.Cause(loopCtx), cause, "finalization retains teardown's original cancellation cause")
	require.True(t, rt.controlClosed)
	expect, err := registry.CloseControl(t.Context())
	require.NoError(t, err)
	lastRevision := rt.controlRevision
	require.Error(t, rt.Resume(t.Context()))
	require.Error(t, rt.Pause())
	require.Error(t, rt.Interrupt())
	require.NoError(t, rt.Stop(t.Context(), true, nil, AgentStopExplicit))
	require.Equal(t, lastRevision, rt.controlRevision)
	again, err := registry.CloseControl(t.Context())
	require.NoError(t, err)
	require.Equal(t, expect, again, "successful fixed cut is idempotent")
	rec.mu.Lock()
	defer rec.mu.Unlock()
	var idx agentcontrol.Index
	for _, record := range rec.control {
		_, err := idx.ApplyRecord(record)
		require.NoError(t, err)
	}
	require.NoError(t, idx.Verify(expect[""]))
	state, err := idx.Agents()[0].RestoreState()
	require.NoError(t, err)
	require.Equal(t, "PAUSED", state, "capture pre-teardown facts before cancellation rewrites them")
}

// leasedAgentContext is a client scope whose agent tombstone leases count
// their releases.
func leasedAgentContext(t *testing.T) (context.Context, *atomic.Int32) {
	t.Helper()
	released := &atomic.Int32{}
	request := engine.NewClientLifecycleLease(engine.ClientLeaseRequest, "request", nil,
		func(kind engine.ClientLeaseKind, owner string) (*engine.ClientLifecycleLease, error) {
			if kind != engine.ClientLeaseAgentTombstone {
				return engine.NewClientLifecycleLease(kind, owner, nil, nil), nil
			}
			return engine.NewClientLifecycleLease(kind, owner, func() { released.Add(1) }, nil), nil
		})
	scope, err := engine.NewClientScope(&engine.ClientMetadata{ClientID: "client", SessionID: "session"}, request)
	require.NoError(t, err)
	_, recCtx := stateRecorderCtx(t)
	ctx, err := engine.ContextWithClientScope(recCtx, scope)
	require.NoError(t, err)
	return ctx, released
}

// A producer that outlives teardown's deadline costs the archive its fixed
// cut, never the session its leases or publisher goroutines: a held tombstone
// lease blocks the client-scope drain forever.
func TestCloseControlFailureStillReleases(t *testing.T) {
	base, released := leasedAgentContext(t)
	registry := NewAgentRuntimes()
	start := func(id string, unwind <-chan struct{}) *AgentRuntime {
		ctx := testAgentContext(t, base, id, id)
		agent, ok := AgentFromContext(ctx)
		require.True(t, ok)
		rt, err := registry.Create(ctx, agent, AgentStateIdle, "", false, "")
		require.NoError(t, err)
		loopCtx, cancel := context.WithCancelCause(context.Background())
		rt.mu.Lock()
		rt.started, rt.cancel = true, cancel
		rt.mu.Unlock()
		go func() {
			<-loopCtx.Done()
			<-unwind
			rt.testTransition(func() { rt.done = true })
		}()
		return rt
	}
	prompt := make(chan struct{})
	close(prompt)
	stubborn := make(chan struct{})
	polite := start("polite", prompt)
	slow := start("stubborn", stubborn)

	short, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	out, err := registry.CloseControl(short)
	require.Error(t, err)
	require.Nil(t, out, "no fixed cut while a producer is still winding down")
	require.Error(t, registry.KillAll(short, errors.New("session closed")), "kill still reports the stuck producer")
	require.EqualValues(t, 2, released.Load(), "every tombstone lease is released")
	for _, rt := range []*AgentRuntime{polite, slow} {
		select {
		case <-rt.control.done:
		case <-time.After(5 * time.Second):
			t.Fatalf("publisher for %q leaked", rt.name)
		}
		require.False(t, rt.controlClosed, "a failed teardown fixes no cut")
	}

	close(stubborn)
	require.NoError(t, registry.KillAll(t.Context(), nil), "the producer has since unwound")
	_, err = registry.CloseControl(t.Context())
	require.Error(t, err, "publishers closed before quiescence: no later witness is trustworthy")
	require.EqualValues(t, 2, released.Load())
}

// An invalid parent makes every control record for the agent fail
// validation, poisoning the archive's whole protected batch: refuse it at
// creation instead.
func TestAgentCreateRejectsInvalidParent(t *testing.T) {
	base, released := leasedAgentContext(t)
	registry := NewAgentRuntimes()
	create := func(id, parent string) (*AgentRuntime, error) {
		ctx := testAgentContext(t, base, id, id)
		agent, ok := AgentFromContext(ctx)
		require.True(t, ok)
		return registry.Create(ctx, agent, AgentStateIdle, "", true, parent)
	}
	_, err := create("chief", "")
	require.NoError(t, err)

	_, err = create("self", "self")
	require.ErrorContains(t, err, "cannot be its own parent")

	_, err = create("orphan", "ghost")
	require.ErrorContains(t, err, "restore the parent first, or omit parentHandle")

	// Lineage already recorded as x -> y: y may not then name x as its parent.
	xCtx := testAgentContext(t, base, "x", "x")
	xAgent, _ := AgentFromContext(xCtx)
	x := newAgentRuntime(registry, "x", xAgent)
	x.parentHandle = "y"
	registry.mu.Lock()
	registry.entries["x"] = x
	registry.mu.Unlock()
	_, err = create("y", "x")
	require.ErrorContains(t, err, "cycle")

	for _, id := range []string{"self", "orphan", "y"} {
		registry.mu.Lock()
		_, found := registry.entries[id]
		registry.mu.Unlock()
		require.False(t, found, "rejected agent %q must not be installed", id)
	}

	worker, err := create("worker", "chief")
	require.NoError(t, err)
	require.Equal(t, "chief", worker.parentHandle)

	require.NoError(t, registry.KillAll(t.Context(), nil))
	require.EqualValues(t, 2, released.Load(), "rejections hold no lease; accepted ones release at teardown")
}

// heldControlProcessor holds the first agent control record in OnEmit until
// released, as a slow log pipeline would.
type heldControlProcessor struct {
	emitting, release chan struct{}
	once              sync.Once
	emitted           atomic.Int32
}

func (p *heldControlProcessor) OnEmit(_ context.Context, rec *sdklog.Record) error {
	if agentcontrol.IsRecord(*rec) {
		p.once.Do(func() {
			close(p.emitting)
			<-p.release
		})
		p.emitted.Add(1)
	}
	return nil
}
func (p *heldControlProcessor) Shutdown(context.Context) error   { return nil }
func (p *heldControlProcessor) ForceFlush(context.Context) error { return nil }
func (p *heldControlProcessor) Enabled(context.Context, sdklog.EnabledParameters) bool {
	return true
}

// FlushControl returns only once the revisions pending when it was called
// have been emitted, leaving publication open: the server orders a lookup of
// the session's archive after the records that register it.
func TestFlushControlWaitsForPendingPublication(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		held := &heldControlProcessor{emitting: make(chan struct{}), release: make(chan struct{})}
		provider := sdklog.NewLoggerProvider(sdklog.WithProcessor(held))
		request := engine.NewClientLifecycleLease(engine.ClientLeaseRequest, "request", nil,
			func(kind engine.ClientLeaseKind, owner string) (*engine.ClientLifecycleLease, error) {
				return engine.NewClientLifecycleLease(kind, owner, nil, nil), nil
			})
		scope, err := engine.NewClientScope(&engine.ClientMetadata{ClientID: "client", SessionID: "session"}, request)
		require.NoError(t, err)
		base, err := engine.ContextWithClientScope(telemetry.WithLoggerProvider(context.Background(), provider), scope)
		require.NoError(t, err)
		ctx := testAgentContext(t, base, "worker", "worker")
		agent, ok := AgentFromContext(ctx)
		require.True(t, ok)
		registry := NewAgentRuntimes()
		_, err = registry.Create(ctx, agent, AgentStateIdle, "", false, "")
		require.NoError(t, err)
		t.Cleanup(func() { _ = registry.KillAll(context.Background(), errors.New("test done")) })

		<-held.emitting
		flushed := make(chan error, 1)
		go func() { flushed <- registry.FlushControl(t.Context()) }()
		synctest.Wait()
		select {
		case err := <-flushed:
			close(held.release)
			t.Fatalf("flush returned while the initial revision was still being emitted: %v", err)
		default:
		}
		close(held.release)
		require.NoError(t, <-flushed)
		require.GreaterOrEqual(t, held.emitted.Load(), int32(1))
		second := testAgentContext(t, base, "second", "second")
		secondAgent, ok := AgentFromContext(second)
		require.True(t, ok)
		_, err = registry.Create(second, secondAgent, AgentStateIdle, "", false, "")
		require.NoError(t, err, "the registry stays open after a flush")
	})
}
