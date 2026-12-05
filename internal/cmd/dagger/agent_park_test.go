package daggercmd

import (
	"testing"
	"time"

	"github.com/dagger/dagger/engine/agentcontrol"
	"github.com/stretchr/testify/require"
)

type fakeAgentControl struct {
	agents []agentcontrol.Agent
	edges  []agentcontrol.Subscription
}

func (f fakeAgentControl) AgentControl() ([]agentcontrol.Agent, []agentcontrol.Subscription, error) {
	return f.agents, f.edges, nil
}

func parkTestAgent(session, incarnation, handle, state string, rev int64, at time.Time) agentcontrol.Agent {
	return agentcontrol.Agent{
		Key: agentcontrol.Key{
			Namespace: agentcontrol.Namespace{Session: session, Trace: "trace", Incarnation: incarnation},
			Handle:    handle,
		},
		Revision: rev, Name: handle, State: state, Digest: "xxh3:" + handle, Activity: at,
	}
}

// TestParkedAgentsSelectsTheClosedSession: a rejoin restores the agents of
// the session it closed, by their latest records, and the subscriptions
// between them; another session's records in the same trace (an earlier
// one, before an earlier rejoin) are left alone.
func TestParkedAgentsSelectsTheClosedSession(t *testing.T) {
	t0 := time.Unix(1000, 0)
	earlier := parkTestAgent("s1", "i1", "chief", "STOPPED", 9, t0)
	earlier.StopReason, earlier.PreTeardownState = "SESSION", "IDLE"
	chief := parkTestAgent("s2", "i2", "chief", "RUNNING", 3, t0.Add(time.Minute))
	chiefIdle := parkTestAgent("s2", "i2", "chief", "IDLE", 4, t0.Add(2*time.Minute))
	worker := parkTestAgent("s2", "i2", "worker", "IDLE", 2, t0.Add(time.Minute))
	otherTrace := parkTestAgent("s2", "i2", "stray", "IDLE", 1, t0)
	otherTrace.Trace = "elsewhere"

	ns := chief.Namespace
	edge := agentcontrol.Subscription{EdgeKey: agentcontrol.EdgeKey{Namespace: ns, Watched: "worker", Subscriber: "chief"}, Revision: 1, States: []string{"IDLE"}}
	removed := agentcontrol.Subscription{EdgeKey: agentcontrol.EdgeKey{Namespace: ns, Watched: "chief", Subscriber: "worker"}, Revision: 2}
	oldEdge := agentcontrol.Subscription{EdgeKey: agentcontrol.EdgeKey{Namespace: earlier.Namespace, Watched: "worker", Subscriber: "chief"}, Revision: 1, States: []string{"IDLE"}}

	agents, edges := parkedAgents(fakeAgentControl{
		agents: []agentcontrol.Agent{earlier, chief, worker, chiefIdle, otherTrace},
		edges:  []agentcontrol.Subscription{edge, removed, oldEdge},
	}, "s2", "trace")

	require.Len(t, agents, 2)
	require.Equal(t, "chief", agents[0].Handle)
	require.Equal(t, "IDLE", agents[0].State, "the latest record wins")
	require.Equal(t, int64(4), agents[0].Revision)
	require.Equal(t, "worker", agents[1].Handle)
	require.Equal(t, []agentcontrol.Subscription{edge}, edges,
		"only the session's live edges: no removal tombstones, no other session's edges")
}

// TestCarryConversationState: what only the client knows about a
// conversation follows it into the session that replaced the closed one.
func TestCarryConversationState(t *testing.T) {
	old := &LLMSession{}
	prev := old.newAgent("agent")
	prev.agentHandle = "h1"
	prev.autoCompact = false
	prev.references = []referenceInfo{{original: "~/notes.md", mount: ".refs/~/notes.md"}}
	prev.prevContextTokens, prev.prevStepContext = 1200, 300
	old.agents = []*sessionAgent{prev}

	s := &LLMSession{}
	placeholder := s.newAgent("agent")
	restored := s.newAgent("agent")
	restored.agentHandle = "h1"
	unrelated := s.newAgent("worker")
	unrelated.agentHandle = "h2"
	s.agents = []*sessionAgent{placeholder, restored, unrelated}

	carryConversationState(old, s)

	require.False(t, restored.ShouldAutocompact())
	require.Equal(t, prev.references, restored.references)
	require.Equal(t, 1200, restored.prevContextTokens)
	require.Equal(t, 300, restored.prevStepContext)
	require.True(t, unrelated.ShouldAutocompact(), "a conversation with no predecessor keeps its defaults")
	require.True(t, placeholder.ShouldAutocompact())
}
