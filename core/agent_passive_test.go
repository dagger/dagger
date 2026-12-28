package core

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// requireNoWake fails if anything poked the loop's receive.
func requireNoWake(t *testing.T, rt *AgentRuntime) {
	t.Helper()
	select {
	case <-rt.wake:
		t.Fatal("a passive send must never poke the loop")
	default:
	}
}

// drainWake discards a pending poke left by test setup.
func drainWake(rt *AgentRuntime) {
	select {
	case <-rt.wake:
	default:
	}
}

// requireExpired asserts the conclusive negative evidence of a passive
// message: delivery reads EXPIRED without error, and its response fails with
// the expiry rather than hanging.
func requireExpired(t *testing.T, rt *AgentRuntime, ref, why string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	delivery, err := rt.messageDelivery(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, AgentMessageExpired, delivery)
	_, err = rt.awaitMessage(ctx, ref)
	require.ErrorIs(t, err, errAgentMessageExpired)
	require.ErrorContains(t, err, why)
}

// requirePending asserts the message has no conclusive delivery yet.
func requirePending(t *testing.T, rt *AgentRuntime, ref string) {
	t.Helper()
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rec := rt.messages[ref]
	require.NotNil(t, rec)
	select {
	case <-rec.deliveryReady:
		t.Fatalf("message %s is already conclusive: %q %v", ref, rec.delivery, rec.deliveryErr)
	default:
	}
	require.True(t, rec.passive)
	require.Contains(t, rt.mailbox, ref)
}

// TestPassiveSendNeverWakes covers every state with no turn in flight: a
// passive send through the registry's central path neither starts, reopens,
// resumes, nor otherwise touches the agent, and its delivery is conclusively
// EXPIRED at once.
func TestPassiveSendNeverWakes(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*AgentRuntime)
		state AgentState
		why   string
	}{
		{"never started", func(*AgentRuntime) {}, AgentStateIdle, "never started"},
		{"never started with queued mail", func(rt *AgentRuntime) {
			// An event queued to a subscriber nothing has started yet
			// projects RUNNING, but no loop exists to take a step.
			_, err := rt.enqueue("event", &LLMMessageOrigin{Kind: LLMMessageOriginEvent}, "")
			require.NoError(t, err)
		}, AgentStateRunning, "never started"},
		{"idle", func(rt *AgentRuntime) { rt.started = true }, AgentStateIdle, "idle"},
		{"idle with held input", func(rt *AgentRuntime) {
			rt.started = true
			rt.held = true
		}, AgentStateIdle, "idle"},
		{"paused", func(rt *AgentRuntime) {
			rt.started = true
			rt.paused = true
		}, AgentStatePaused, "paused"},
		{"paused mid-turn", func(rt *AgentRuntime) {
			rt.started = true
			rt.paused = true
			rt.turnOpen = true
		}, AgentStatePaused, "paused"},
		{"paused never started", func(rt *AgentRuntime) { rt.paused = true }, AgentStatePaused, "paused"},
		{"failed", func(rt *AgentRuntime) {
			rt.started = true
			rt.done = true
			rt.loopErr = errors.New("provider failed")
		}, AgentStateFailed, "failed"},
		{"stopped", func(rt *AgentRuntime) {
			rt.started = true
			rt.done = true
			rt.sealed = true
			rt.stopRequested = true
		}, AgentStateStopped, "stopped"},
		{"stopping mid-turn", func(rt *AgentRuntime) {
			rt.started = true
			rt.turnOpen = true
			rt.stepping = true
			rt.stopRequested = true
		}, AgentStateRunning, "stopping"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ars, _, rt, _, receiverCtx := twoAgentRegistry(t)
			receiver, ok := AgentFromContext(receiverCtx)
			require.True(t, ok)
			rt.mu.Lock()
			rt.restored = true // a restored entry must stay un-activated
			rt.mu.Unlock()
			tc.setup(rt)
			drainWake(rt)

			rt.mu.Lock()
			require.Equal(t, tc.state, rt.stateLocked())
			type facts struct {
				started, done, paused, turnOpen, stopRequested, sealed, activated bool
				mailbox                                                           []string
				loopErr                                                           error
			}
			before := facts{rt.started, rt.done, rt.paused, rt.turnOpen, rt.stopRequested, rt.sealed, rt.activated, append([]string(nil), rt.mailbox...), rt.loopErr}
			rt.mu.Unlock()

			msg, err := ars.SendPassive(context.Background(), receiver, "owner context", "")
			require.NoError(t, err)
			requireExpired(t, rt, msg.Ref, tc.why)
			requireNoWake(t, rt)

			rt.mu.Lock()
			defer rt.mu.Unlock()
			after := facts{rt.started, rt.done, rt.paused, rt.turnOpen, rt.stopRequested, rt.sealed, rt.activated, append([]string(nil), rt.mailbox...), rt.loopErr}
			require.Equal(t, before, after, "a passive send must leave every lifecycle fact untouched")
			require.Equal(t, tc.state, rt.stateLocked())
			require.NotContains(t, rt.mailbox, msg.Ref)
		})
	}
}

// TestPassiveSendSettlingTurn covers a passive message held through the
// turn's final model step: the step returns a reply with no tool calls, so
// settlement ends the turn IDLE without another step and expires the message.
func TestPassiveSendSettlingTurn(t *testing.T) {
	rt, conversation := editTestRuntime(t)
	rt.started, rt.turnOpen, rt.stepping = true, true, true
	rt.last = conversation("the opener", true)
	opener, err := rt.enqueue("the opener", nil, "")
	require.NoError(t, err)
	rec := rt.messages[opener]
	rt.mailbox = nil
	rec.consumed = true
	rt.consumed = []*agentMessageRecord{rec}
	drainWake(rt)

	ref, err := rt.enqueueMessage("owner context", nil, nil, "", true)
	require.NoError(t, err)
	requirePending(t, rt, ref)
	requireNoWake(t, rt)
	require.Equal(t, AgentStateRunning, rt.State())

	// The final step lands: a reply, no tool calls, nothing pending.
	rt.mu.Lock()
	rt.transitionLocked(func() {
		rt.stepping = false
		rt.commitLast(t.Context(), conversation("final reply", false))
	})
	rt.mu.Unlock()

	// The step boundary's drain must not commit the passive message: that
	// would itself make input pending and force an extra model step.
	require.NoError(t, rt.drainMailbox(t.Context()))
	requirePending(t, rt, ref)

	require.False(t, rt.continueTurnOrSettle(t.Context()), "a passive message must not extend a settling turn")
	require.Equal(t, AgentStateIdle, rt.State())
	requireExpired(t, rt, ref, "the turn settled without another model step")
	require.True(t, rec.resolved)
	require.Equal(t, "final reply", rec.reply, "the turn's own messages still resolve with its reply")
	require.Empty(t, rt.mailbox)
	requireNoWake(t, rt)
	reply, _ := rt.Snapshot().Self().LastReply()
	require.Equal(t, "final reply", reply)
	require.Len(t, rt.Snapshot().Self().Messages, 1, "the passive message never entered the conversation")
}

// TestPassiveSendJoinsNextStep covers the cases where the loop takes another
// model step anyway: settlement continues the turn, and the passive message
// stays queued for the drain that precedes that step.
func TestPassiveSendJoinsNextStep(t *testing.T) {
	t.Run("pending tool results", func(t *testing.T) {
		rt, conversation := editTestRuntime(t)
		rt.started, rt.turnOpen, rt.stepping = true, true, true
		ref, err := rt.enqueueMessage("owner context", nil, nil, "", true)
		require.NoError(t, err)
		requirePending(t, rt, ref)

		// The step lands with tool results pending (user-role input).
		rt.mu.Lock()
		rt.transitionLocked(func() {
			rt.stepping = false
			rt.commitLast(t.Context(), conversation("tool result", true))
		})
		require.True(t, rt.willStepLocked(), "pending tool results mean another model step")
		rt.mu.Unlock()
		require.True(t, rt.continueTurnOrSettle(t.Context()))
		requirePending(t, rt, ref)
		require.Equal(t, AgentStateRunning, rt.State())
	})

	t.Run("wake-bearing message", func(t *testing.T) {
		rt, conversation := editTestRuntime(t)
		rt.started, rt.turnOpen, rt.stepping = true, true, true
		ref, err := rt.enqueueMessage("owner context", nil, nil, "", true)
		require.NoError(t, err)
		steer, err := rt.enqueue("a steering message", nil, "")
		require.NoError(t, err)

		rt.mu.Lock()
		rt.transitionLocked(func() {
			rt.stepping = false
			rt.commitLast(t.Context(), conversation("final reply", false))
		})
		rt.mu.Unlock()
		require.True(t, rt.continueTurnOrSettle(t.Context()), "the steering message takes a step, and the passive one may join it")
		requirePending(t, rt, ref)
		require.Equal(t, []string{ref, steer}, rt.mailbox)
	})

	t.Run("queued behind wake-bearing mail before the turn opens", func(t *testing.T) {
		rt, _ := editTestRuntime(t)
		rt.started = true
		_, err := rt.enqueue("opens the turn", nil, "")
		require.NoError(t, err)
		drainWake(rt)
		ref, err := rt.enqueueMessage("owner context", nil, nil, "", true)
		require.NoError(t, err)
		requirePending(t, rt, ref)
		requireNoWake(t, rt)
	})
}

// TestPassiveSendExpiresWhenTurnEnds covers a passive message held mid-turn
// when the turn ends some other way: pause, interrupt and stop each expire it
// conclusively, while wake-bearing mail keeps its existing semantics.
func TestPassiveSendExpiresWhenTurnEnds(t *testing.T) {
	setup := func(t *testing.T) (*AgentRuntime, string, string) {
		rt, _ := editTestRuntime(t)
		rt.started, rt.turnOpen, rt.stepping = true, true, true
		rt.cancel = func(error) {}
		ref, err := rt.enqueueMessage("owner context", nil, nil, "", true)
		require.NoError(t, err)
		other, err := rt.enqueue("wake-bearing", nil, "")
		require.NoError(t, err)
		requirePending(t, rt, ref)
		return rt, ref, other
	}

	t.Run("pause", func(t *testing.T) {
		rt, ref, other := setup(t)
		require.NoError(t, rt.Pause())
		requireExpired(t, rt, ref, "the agent paused")
		require.Equal(t, []string{other}, rt.mailbox, "wake-bearing mail stays queued behind the pause")
		// A resume does not revive it.
		rt.mu.Lock()
		rt.transitionLocked(func() { rt.stepping = false })
		rt.mu.Unlock()
		require.NoError(t, rt.Resume(t.Context()))
		requireExpired(t, rt, ref, "the agent paused")
	})

	t.Run("interrupt", func(t *testing.T) {
		rt, ref, other := setup(t)
		require.NoError(t, rt.Interrupt())
		requireExpired(t, rt, ref, "the agent was interrupted")
		_, err := rt.awaitMessage(t.Context(), other)
		require.ErrorIs(t, err, errAgentInterrupted)
		require.Empty(t, rt.mailbox)
	})

	t.Run("stop", func(t *testing.T) {
		rt, ref, _ := setup(t)
		// No loop runs here to reach the tombstone; the expiry must not
		// wait for it.
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		require.ErrorIs(t, rt.Stop(ctx, false, nil, AgentStopExplicit), context.DeadlineExceeded)
		requireExpired(t, rt, ref, "the agent stopped")
	})

	t.Run("paused at settlement", func(t *testing.T) {
		rt, _ := editTestRuntime(t)
		rt.started, rt.turnOpen = true, true
		ref, err := rt.enqueueMessage("owner context", nil, nil, "", true)
		require.NoError(t, err)
		// A pause that lands without going through Pause (a restored or
		// raced fact) is still caught at the settlement boundary.
		rt.mu.Lock()
		rt.paused = true
		rt.mu.Unlock()
		require.False(t, rt.continueTurnOrSettle(t.Context()))
		requireExpired(t, rt, ref, "the agent paused")
		require.True(t, rt.turnOpen, "the suspended turn stays open for resume")
	})
}

// TestPassiveSendRacesSettlement races a passive send against the turn's
// settlement many times: whichever wins the entry mutex, the turn ends IDLE,
// the loop is never poked into another turn, and the message is conclusively
// EXPIRED.
func TestPassiveSendRacesSettlement(t *testing.T) {
	rt, conversation := editTestRuntime(t)
	rt.started = true
	rt.last = conversation("final reply", false)
	for i := range 200 {
		rt.mu.Lock()
		rt.transitionLocked(func() { rt.turnOpen = true })
		rt.mu.Unlock()
		drainWake(rt)

		var wg sync.WaitGroup
		var ref string
		var sendErr error
		var continued bool
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			ref, sendErr = rt.enqueueMessage("owner context", nil, nil, "", true)
		}()
		go func() {
			defer wg.Done()
			<-start
			continued = rt.continueTurnOrSettle(t.Context())
		}()
		close(start)
		wg.Wait()

		require.NoError(t, sendErr, "iteration %d", i)
		require.False(t, continued, "iteration %d: a passive send must never extend the turn", i)
		require.Equal(t, AgentStateIdle, rt.State(), "iteration %d", i)
		require.Empty(t, rt.mailbox, "iteration %d: nothing left for a new turn to drain", i)
		requireNoWake(t, rt)
		requireExpired(t, rt, ref, "")
	}
}
