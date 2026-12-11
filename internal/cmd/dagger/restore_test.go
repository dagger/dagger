package daggercmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	stdslog "log/slog"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/engine/agentcontrol"
	"github.com/dagger/dagger/engine/slog"
	"github.com/stretchr/testify/require"
)

// The CLI half of `dagger agent --trace`
// (hack/designs/resume-from-trace.md §5.3, §5.4). What is asserted here is
// POLICY, against a fake target and a fake plan source, in the style of
// session_agent_test.go: which flag combinations mean nothing, what order the
// plan is executed in, which agent the prompt ends up pointed at, and what
// happens to an entry the trace does not carry enough to restore.
//
// The engine round trips (rehydrate, attach) and the fetch have their own
// coverage; none of them is reachable — or interesting — without an engine.

// fakeRestorePlan is the frontend seam: a plan, plus the anchors that rebuild.
type fakeRestorePlan struct {
	plan    []dagui.AgentRestore
	anchors map[string]string // snapshot digest -> encoded conversation ID
	// named maps a snapshot digest to the agent handles its recipe names.
	// A digest missing from it has an unreadable recipe, so the restore
	// falls back to lineage: nil keeps every agent, as before the rule.
	named map[string][]string
}

func (f *fakeRestorePlan) AgentRestorePlan() []dagui.AgentRestore { return f.plan }

func (f *fakeRestorePlan) AgentHandlesNamedBy(digest string) ([]string, error) {
	if handles, ok := f.named[digest]; ok {
		return handles, nil
	}
	return nil, fmt.Errorf("call %s never reached this client", digest)
}

func (f *fakeRestorePlan) EncodedIDForCallDigest(digest string) (string, error) {
	if id, ok := f.anchors[digest]; ok {
		return id, nil
	}
	// The shape DB.CallIDForDigest reports when a frame's payload never
	// reached this client (§9's first row).
	return "", fmt.Errorf("cannot rebuild ID for %q: call %s never reached this client", "llm", digest)
}

// fakeRestoreTarget records the verbs the plan was executed with, in order.
type fakeRestoreTarget struct {
	calls    []string
	focused  string
	adopted  map[string]string // runtime handle -> encoded agent handle
	failOn   string            // runtime handle whose Rehydrate fails
	adoptErr string            // runtime handle whose Adopt fails
	rehydrat map[string]string // runtime handle -> snapshot it was re-hydrated from
}

var _ restoreTarget = (*fakeRestoreTarget)(nil)

func newFakeRestoreTarget() *fakeRestoreTarget {
	return &fakeRestoreTarget{
		adopted:  map[string]string{},
		rehydrat: map[string]string{},
	}
}

func (f *fakeRestoreTarget) Rehydrate(_ context.Context, entry dagui.AgentRestore, snapshotID string) (string, error) {
	f.calls = append(f.calls, "rehydrate:"+entry.ID)
	if entry.ID == f.failOn {
		return "", errors.New("already has a runtime entry in this session")
	}
	f.rehydrat[entry.ID] = snapshotID
	return "handle:" + entry.ID, nil
}

func (f *fakeRestoreTarget) Subscribe(_ context.Context, watched, subscriber string, states []string) error {
	f.calls = append(f.calls, fmt.Sprintf("subscribe:%s:%s:%v", watched, subscriber, states))
	return nil
}

func (f *fakeRestoreTarget) Adopt(_ context.Context, entry dagui.AgentRestore, agentID string) error {
	f.calls = append(f.calls, "adopt:"+entry.ID)
	if entry.ID == f.adoptErr {
		return errors.New("illegal base64 data at input byte 2")
	}
	f.adopted[entry.ID] = agentID
	return nil
}

func (f *fakeRestoreTarget) Focus(_ context.Context, entry dagui.AgentRestore, agentID string) error {
	f.calls = append(f.calls, "focus:"+entry.ID)
	f.focused = entry.ID
	return nil
}

// chiefAndWorkers is the shape a restore is usually asked for: a top-level
// conversation with two workers spawned under it, each anchored on a
// conversation whose payloads arrived.
func chiefAndWorkers() *fakeRestorePlan {
	now := time.Unix(1_700_000_000, 0)
	return &fakeRestorePlan{
		plan: []dagui.AgentRestore{
			{
				ID: "agent-chief", Name: "interactive", State: "IDLE",
				SnapshotDigest: "xxh3:chief", LastActivity: now.Add(3 * time.Minute),
			},
			{
				ID: "agent-scout", Name: "scout", State: "IDLE",
				SnapshotDigest: "xxh3:scout", ParentAgentID: "agent-chief",
				LastActivity: now.Add(time.Minute),
			},
			{
				ID: "agent-tests", Name: "tests", State: "STOPPED",
				SnapshotDigest: "xxh3:tests", ParentAgentID: "agent-chief",
				LastActivity: now.Add(2 * time.Minute),
			},
		},
		anchors: map[string]string{
			"xxh3:chief": "llm:chief",
			"xxh3:scout": "llm:scout",
			"xxh3:tests": "llm:tests",
		},
	}
}

func restoreRequest() traceRestore {
	return traceRestore{traceID: "2f123ba77bf7bd2d4db2f70ed20613e8"}
}

// TestRestorePlanRehydratesEverythingBeforeAnythingIsAddressed is §5.3's
// order, and it is load-bearing rather than incidental: the chief's recorded
// chain binds its workers BY ID, so a tool dispatched before a worker's
// re-hydration resolves the handle against a registry that has never heard of
// it (the seed race, hack/designs/resume-from-trace.md §4.1). Attaching a
// conversation is the first thing that can lead to one, so every rehydrate has
// to precede every attach.
func TestRestorePlanRehydratesEverythingBeforeAnythingIsAddressed(t *testing.T) {
	src, dst := chiefAndWorkers(), newFakeRestoreTarget()
	require.NoError(t, executeRestorePlan(context.Background(), src, dst, restoreRequest()))

	require.Equal(t, []string{
		"rehydrate:agent-chief", "rehydrate:agent-scout", "rehydrate:agent-tests",
		"adopt:agent-chief", "adopt:agent-scout", "adopt:agent-tests",
		"focus:agent-chief",
	}, dst.calls)

	// Each instance is re-hydrated from ITS OWN anchor, rebuilt through the
	// frontend's payloads — mixing two up would restore an agent under
	// somebody else's conversation, silently.
	require.Equal(t, map[string]string{
		"agent-chief": "llm:chief",
		"agent-scout": "llm:scout",
		"agent-tests": "llm:tests",
	}, dst.rehydrat)

	// And each conversation is adopted by the handle rehydrate returned, not
	// by the one the roster advertises: the restored runtime is the new
	// entry, not the dead one the trace describes.
	require.Equal(t, "handle:agent-scout", dst.adopted["agent-scout"])
}

// TestRestoreFocusesTheAgentWithNoAgentAboveIt is §3.1c. A worker's loop span
// is started under its chief's tool-call span, so "top-level" is a fact the
// plan carries; focusing a worker would point the prompt at somebody else's
// employee.
func TestRestoreFocusesTheAgentWithNoAgentAboveIt(t *testing.T) {
	src, dst := chiefAndWorkers(), newFakeRestoreTarget()
	require.NoError(t, executeRestorePlan(context.Background(), src, dst, restoreRequest()))
	require.Equal(t, "agent-chief", dst.focused)
}

// TestRestoreFocusesTheMostRecentlyActiveOfSeveral: with more than one
// top-level agent there is no single right answer, so the rule is "the one
// that was doing something most recently" — NOT the plan's order, which is
// when each agent first appeared. The two disagree here on purpose: the agent
// that appeared first is the one that went quiet first.
func TestRestoreFocusesTheMostRecentlyActiveOfSeveral(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	src := &fakeRestorePlan{
		plan: []dagui.AgentRestore{
			{ID: "agent-first", Name: "interactive", State: "IDLE",
				SnapshotDigest: "xxh3:first", LastActivity: now},
			{ID: "agent-second", Name: "reviewer", State: "IDLE",
				SnapshotDigest: "xxh3:second", LastActivity: now.Add(time.Hour)},
		},
		anchors: map[string]string{"xxh3:first": "llm:first", "xxh3:second": "llm:second"},
	}
	dst := newFakeRestoreTarget()
	require.NoError(t, executeRestorePlan(context.Background(), src, dst, restoreRequest()))
	require.Equal(t, "agent-second", dst.focused)
}

// TestRestoreFocusOverride covers --agent: by display name, by runtime handle,
// and the two ways of naming one that cannot be resolved. A name is a label
// two agents may legitimately share, so an ambiguous one is refused rather
// than resolved arbitrarily.
func TestRestoreFocusOverride(t *testing.T) {
	t.Run("by name", func(t *testing.T) {
		src, dst := chiefAndWorkers(), newFakeRestoreTarget()
		req := restoreRequest()
		req.agent = "scout"
		require.NoError(t, executeRestorePlan(context.Background(), src, dst, req))
		require.Equal(t, "agent-scout", dst.focused)
	})

	t.Run("by runtime handle", func(t *testing.T) {
		src, dst := chiefAndWorkers(), newFakeRestoreTarget()
		req := restoreRequest()
		req.agent = "agent-tests"
		require.NoError(t, executeRestorePlan(context.Background(), src, dst, req))
		require.Equal(t, "agent-tests", dst.focused)
	})

	t.Run("unknown", func(t *testing.T) {
		src, dst := chiefAndWorkers(), newFakeRestoreTarget()
		req := restoreRequest()
		req.agent = "nobody"
		err := executeRestorePlan(context.Background(), src, dst, req)
		require.ErrorContains(t, err, `no restored agent named "nobody"`)
		require.ErrorContains(t, err, "scout", "the failure must list what there is")
		require.Empty(t, dst.focused)
	})

	t.Run("ambiguous", func(t *testing.T) {
		src, dst := chiefAndWorkers(), newFakeRestoreTarget()
		src.plan[1].Name = "twin"
		src.plan[2].Name = "twin"
		req := restoreRequest()
		req.agent = "twin"
		err := executeRestorePlan(context.Background(), src, dst, req)
		require.ErrorContains(t, err, "name one by runtime handle")
		require.ErrorContains(t, err, "agent-scout")
		require.Empty(t, dst.focused)
	})
}

// captureRestoreWarnings collects what a best-effort restore logs about the
// agents and subscriptions it skipped.
func captureRestoreWarnings(t *testing.T) *bytes.Buffer {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(stdslog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// TestRestoreSkipsAnUnrestorableAgent: restore is best-effort. An agent the
// trace does not carry enough to restore is skipped rather than costing the
// rest of the session, and the warning names it and says why — the skipped
// worker is the hole a later tool dispatch falls into, so the reason must be
// on record before that happens.
func TestRestoreSkipsAnUnrestorableAgent(t *testing.T) {
	for _, tc := range []struct {
		name      string
		breakPlan func(*fakeRestorePlan)
		reason    string
	}{
		{"the projection refused it", func(src *fakeRestorePlan) {
			src.plan[1].Err = errors.New("published a STOPPED record with no reason")
		}, "published a STOPPED record with no reason"},
		{"the anchor does not rebuild", func(src *fakeRestorePlan) {
			delete(src.anchors, "xxh3:scout")
		}, "never reached this client"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			warnings := captureRestoreWarnings(t)
			src, dst := chiefAndWorkers(), newFakeRestoreTarget()
			tc.breakPlan(src)
			require.NoError(t, executeRestorePlan(context.Background(), src, dst, restoreRequest()))
			require.Equal(t, []string{
				"rehydrate:agent-chief", "rehydrate:agent-tests",
				"adopt:agent-chief", "adopt:agent-tests", "focus:agent-chief",
			}, dst.calls)
			require.Contains(t, warnings.String(), "agent not restored")
			require.Contains(t, warnings.String(), "scout (agent-scout)")
			require.Contains(t, warnings.String(), tc.reason)
		})
	}
}

// TestRestoreSkipsExactlyTheUnrestorableOnes: best-effort skips precisely
// the entries that were refused and restores the rest.
func TestRestoreSkipsExactlyTheUnrestorableOnes(t *testing.T) {
	src, dst := chiefAndWorkers(), newFakeRestoreTarget()
	delete(src.anchors, "xxh3:scout")
	src.plan[2].Err = errors.New("published no snapshot digest")

	require.NoError(t, executeRestorePlan(context.Background(), src, dst, restoreRequest()))

	require.Equal(t, []string{"rehydrate:agent-chief", "adopt:agent-chief", "focus:agent-chief"},
		dst.calls, "restore must skip the refused entries and restore the rest")
}

// TestRestoreDropsEdgesToSkippedAgents: a recorded subscription is
// reinstalled only when both of its endpoints were restored.
func TestRestoreDropsEdgesToSkippedAgents(t *testing.T) {
	warnings := captureRestoreWarnings(t)
	src, dst := chiefAndWorkers(), newFakeRestoreTarget()
	ns := agentcontrol.Namespace{Session: "source", Trace: restoreRequest().traceID, Incarnation: "generation"}
	for i := range src.plan {
		src.plan[i].Source = agentcontrol.Key{Namespace: ns, Handle: src.plan[i].ID}
	}
	delete(src.anchors, "xxh3:scout")
	edges := []agentcontrol.Subscription{
		{EdgeKey: agentcontrol.EdgeKey{Namespace: ns, Watched: "agent-scout", Subscriber: "agent-chief"}, Revision: 1, States: []string{"IDLE"}},
		{EdgeKey: agentcontrol.EdgeKey{Namespace: ns, Watched: "agent-tests", Subscriber: "agent-chief"}, Revision: 1, States: []string{"IDLE"}},
	}
	require.NoError(t, executeRestoreGraph(t.Context(), src, dst, restoreRequest(), edges))
	require.Equal(t, []string{
		"rehydrate:agent-chief", "rehydrate:agent-tests",
		"subscribe:handle:agent-tests:handle:agent-chief:[IDLE]",
		"adopt:agent-chief", "adopt:agent-tests", "focus:agent-chief",
	}, dst.calls)
	require.Contains(t, warnings.String(), "dropped subscription to an agent that was not restored")
	require.Contains(t, warnings.String(), "watched=agent-scout")
}

// TestRestoreSkipsARefusedRehydration: best-effort extends to an agent the
// engine refuses, not just one whose anchor did not resolve.
func TestRestoreSkipsARefusedRehydration(t *testing.T) {
	warnings := captureRestoreWarnings(t)
	src, dst := chiefAndWorkers(), newFakeRestoreTarget()
	dst.failOn = "agent-chief"
	require.NoError(t, executeRestorePlan(t.Context(), src, dst, restoreRequest()))
	require.NotContains(t, dst.calls, "adopt:agent-chief")
	require.Contains(t, dst.calls, "adopt:agent-scout")
	require.Contains(t, dst.calls, "adopt:agent-tests")
	// With the chief gone, both workers are restored top-level; focus goes to
	// the most recently active of them.
	require.Equal(t, "agent-tests", dst.focused)
	require.Contains(t, warnings.String(), "interactive (agent-chief)")
	require.Contains(t, warnings.String(), "already has a runtime entry")
}

// TestRestoreSkipsARefusedAttach: an agent the session cannot attach (a check's
// fixture agent whose model does not route) is skipped like one the engine
// refused to re-hydrate, and is never focused.
func TestRestoreSkipsARefusedAttach(t *testing.T) {
	warnings := captureRestoreWarnings(t)
	src, dst := chiefAndWorkers(), newFakeRestoreTarget()
	dst.adoptErr = "agent-chief"
	require.NoError(t, executeRestorePlan(t.Context(), src, dst, restoreRequest()))
	require.Equal(t, []string{
		"rehydrate:agent-chief", "rehydrate:agent-scout", "rehydrate:agent-tests",
		"adopt:agent-chief", "adopt:agent-scout", "adopt:agent-tests",
		"focus:agent-tests",
	}, dst.calls)
	require.Contains(t, warnings.String(), "interactive (agent-chief)")
	require.Contains(t, warnings.String(), "illegal base64 data")
}

// TestRestoreFailsWhenNothingCanBeAttached: skipping every attach is still a
// failed restore, listing why.
func TestRestoreFailsWhenNothingCanBeAttached(t *testing.T) {
	src := &fakeRestorePlan{
		plan:    chiefAndWorkers().plan[:1],
		anchors: chiefAndWorkers().anchors,
	}
	dst := newFakeRestoreTarget()
	dst.adoptErr = "agent-chief"
	err := executeRestorePlan(t.Context(), src, dst, restoreRequest())
	require.ErrorContains(t, err, "no agent in trace")
	require.ErrorContains(t, err, "interactive (agent-chief): attach: illegal base64 data")
	require.NotContains(t, dst.calls, "focus:agent-chief")
}

// checkFixtures is chiefAndWorkers after the chief ran a check that spawned
// agents of its own: lineage records them as the chief's children, like its
// workers, but only the workers are in the chief's conversation.
func checkFixtures() *fakeRestorePlan {
	src := chiefAndWorkers()
	now := time.Unix(1_700_000_000, 0)
	src.plan = append(src.plan,
		dagui.AgentRestore{
			ID: "agent-fixture-chief", Name: "fixture-chief", State: "STOPPED",
			SnapshotDigest: "xxh3:fixture-chief", ParentAgentID: "agent-chief",
			LastActivity: now.Add(4 * time.Minute),
		},
		dagui.AgentRestore{
			ID: "agent-twice", Name: "twice", State: "STOPPED",
			SnapshotDigest: "xxh3:twice", ParentAgentID: "agent-chief",
			LastActivity: now.Add(4 * time.Minute),
		},
		dagui.AgentRestore{
			ID: "agent-helper", Name: "helper", State: "IDLE",
			SnapshotDigest: "xxh3:helper", ParentAgentID: "agent-scout",
			LastActivity: now,
		},
	)
	src.anchors["xxh3:fixture-chief"] = "llm:fixture-chief"
	src.anchors["xxh3:twice"] = "llm:twice"
	src.anchors["xxh3:helper"] = "llm:helper"
	src.named = map[string][]string{
		"xxh3:chief": {"agent-chief", "agent-scout", "agent-tests", "agent-absent"},
		"xxh3:scout": {"agent-helper"},
		"xxh3:tests": {},
		// The fixture chief holds its fixture: neither is reached, since
		// nothing kept names the fixture chief.
		"xxh3:fixture-chief": {"agent-twice"},
		"xxh3:twice":         {},
		"xxh3:helper":        {},
	}
	return src
}

// TestRestoreLeavesOutAgentsNoConversationNames: agents spawned under the
// chief's tool calls but absent from its conversation (a check's fixtures)
// are left out, with one notice, along with the edges between them; a worker's
// own worker, named by the worker, is kept.
func TestRestoreLeavesOutAgentsNoConversationNames(t *testing.T) {
	warnings := captureRestoreWarnings(t)
	src, dst := checkFixtures(), newFakeRestoreTarget()
	ns := agentcontrol.Namespace{Session: "source", Trace: restoreRequest().traceID, Incarnation: "generation"}
	for i := range src.plan {
		src.plan[i].Source = agentcontrol.Key{Namespace: ns, Handle: src.plan[i].ID}
	}
	edges := []agentcontrol.Subscription{
		{EdgeKey: agentcontrol.EdgeKey{Namespace: ns, Watched: "agent-twice", Subscriber: "agent-fixture-chief"}, Revision: 1, States: []string{"IDLE"}},
	}
	require.NoError(t, executeRestoreGraph(t.Context(), src, dst, restoreRequest(), edges))
	require.Equal(t, []string{
		"rehydrate:agent-chief", "rehydrate:agent-scout", "rehydrate:agent-tests", "rehydrate:agent-helper",
		"adopt:agent-chief", "adopt:agent-scout", "adopt:agent-tests", "adopt:agent-helper",
		"focus:agent-chief",
	}, dst.calls)
	require.NotContains(t, warnings.String(), "dropped subscription",
		"an edge between left-out agents is not a loss worth a warning")
}

// TestRestoreKeepsTheAgentAskedFor: --agent (or a rejoin's focus) names an
// agent outright, so it is kept even when no conversation names it.
func TestRestoreKeepsTheAgentAskedFor(t *testing.T) {
	src, dst := checkFixtures(), newFakeRestoreTarget()
	req := restoreRequest()
	req.agent = "fixture-chief"
	require.NoError(t, executeRestorePlan(t.Context(), src, dst, req))
	require.Contains(t, dst.calls, "rehydrate:agent-fixture-chief")
	require.Contains(t, dst.calls, "rehydrate:agent-twice", "named by the agent asked for")
	require.Equal(t, "agent-fixture-chief", dst.focused)
}

// TestRestoreFallsBackToLineageWhenARecipeIsUnreadable: a gap in a kept
// agent's recipe must not lose its workers, so its lineage children are kept.
func TestRestoreFallsBackToLineageWhenARecipeIsUnreadable(t *testing.T) {
	src, dst := checkFixtures(), newFakeRestoreTarget()
	delete(src.named, "xxh3:chief")
	require.NoError(t, executeRestorePlan(t.Context(), src, dst, restoreRequest()))
	for _, id := range []string{"agent-chief", "agent-scout", "agent-tests", "agent-fixture-chief", "agent-twice", "agent-helper"} {
		require.Contains(t, dst.calls, "rehydrate:"+id)
	}
}

func TestLeftOutNotice(t *testing.T) {
	leftOut := map[string]dagui.AgentRestore{}
	for i, name := range []string{"b", "a", "a", "c", "d", "e", "f"} {
		id := fmt.Sprint(i)
		leftOut[id] = dagui.AgentRestore{ID: id, Name: name}
	}
	require.Equal(t,
		"left out 7 agent(s) no restored conversation can address, e.g. spawned by a check: a, b, c, d, e and 1 more",
		leftOutNotice(leftOut))
}

// TestRestoreFailsWhenNothingCanBeRestored: best-effort degrades a restore,
// it does not turn one into an empty session that looks like it worked.
func TestRestoreFailsWhenNothingCanBeRestored(t *testing.T) {
	src, dst := chiefAndWorkers(), newFakeRestoreTarget()
	src.anchors = nil

	err := executeRestorePlan(context.Background(), src, dst, restoreRequest())
	require.ErrorContains(t, err, "no agent in trace")
	require.ErrorContains(t, err, "scout (agent-scout)", "the failure must list what was skipped and why")
	require.Empty(t, dst.calls)
}

// TestRestoreFailsOnAnEmptyPlan: a trace with no agents in it — a CI run, a
// typo'd ID that resolved — must say so rather than drop the user into a
// prompt that restored nothing.
func TestRestoreFailsOnAnEmptyPlan(t *testing.T) {
	dst := newFakeRestoreTarget()
	err := executeRestorePlan(context.Background(), &fakeRestorePlan{}, dst, restoreRequest())
	require.ErrorContains(t, err, "carries no agents to restore")
	require.Empty(t, dst.calls)
}

func TestRestoreInstallsGraphBeforeAttachment(t *testing.T) {
	src, dst := chiefAndWorkers(), newFakeRestoreTarget()
	// Archive order need not be parent-first.
	src.plan[0], src.plan[2] = src.plan[2], src.plan[0]
	ns := agentcontrol.Namespace{Session: "source", Trace: restoreRequest().traceID, Incarnation: "generation"}
	for i := range src.plan {
		src.plan[i].Source = agentcontrol.Key{Namespace: ns, Handle: src.plan[i].ID}
	}
	edges := []agentcontrol.Subscription{
		{EdgeKey: agentcontrol.EdgeKey{Namespace: ns, Watched: "agent-scout", Subscriber: "agent-chief"}, Revision: 2, States: []string{"IDLE", "FAILED"}},
		{EdgeKey: agentcontrol.EdgeKey{Namespace: ns, Watched: "agent-tests", Subscriber: "agent-scout"}, Revision: 1, States: []string{"PAUSED"}},
		{EdgeKey: agentcontrol.EdgeKey{Namespace: ns, Watched: "agent-tests", Subscriber: "agent-chief"}, Revision: 3},
	}
	require.NoError(t, executeRestoreGraph(t.Context(), src, dst, restoreRequest(), edges))
	require.Equal(t, []string{
		"rehydrate:agent-chief", "rehydrate:agent-tests", "rehydrate:agent-scout",
		"subscribe:handle:agent-scout:handle:agent-chief:[IDLE FAILED]",
		"subscribe:handle:agent-tests:handle:agent-scout:[PAUSED]",
		"adopt:agent-chief", "adopt:agent-tests", "adopt:agent-scout", "focus:agent-chief",
	}, dst.calls)
}

func TestRestoreRejectsInvalidGraphBeforeCreation(t *testing.T) {
	for _, mode := range []string{"cycle", "duplicate"} {
		t.Run(mode, func(t *testing.T) {
			src, dst := chiefAndWorkers(), newFakeRestoreTarget()
			switch mode {
			case "cycle":
				src.plan[0].ParentAgentID = "agent-scout"
			case "duplicate":
				src.plan = append(src.plan, src.plan[0])
			}
			require.Error(t, executeRestoreGraph(t.Context(), src, dst, restoreRequest(), nil))
			require.Empty(t, dst.calls)
		})
	}
}

// parentRecordingTarget also records the parent each agent was spawned under.
type parentRecordingTarget struct {
	*fakeRestoreTarget
	parents map[string]string
}

func (f *parentRecordingTarget) Rehydrate(ctx context.Context, entry dagui.AgentRestore, snapshotID string) (string, error) {
	f.parents[entry.ID] = entry.ParentAgentID
	return f.fakeRestoreTarget.Rehydrate(ctx, entry, snapshotID)
}

// TestRestoreDetachesAgentsWhoseParentWasNotRestored: a parent absent from
// the trace, or skipped, costs neither the restore nor its workers. They are
// restored top-level: naming a parent outside the new session's roster would
// leave its archive unable to seal.
func TestRestoreDetachesAgentsWhoseParentWasNotRestored(t *testing.T) {
	for _, tc := range []struct {
		name      string
		breakPlan func(*fakeRestorePlan, *fakeRestoreTarget)
		calls     []string
	}{
		{"parent outside the roster", func(src *fakeRestorePlan, _ *fakeRestoreTarget) {
			src.plan = src.plan[1:]
		}, []string{
			"rehydrate:agent-scout", "rehydrate:agent-tests",
			"adopt:agent-scout", "adopt:agent-tests", "focus:agent-tests",
		}},
		{"parent anchor does not rebuild", func(src *fakeRestorePlan, _ *fakeRestoreTarget) {
			delete(src.anchors, "xxh3:chief")
		}, []string{
			"rehydrate:agent-scout", "rehydrate:agent-tests",
			"adopt:agent-scout", "adopt:agent-tests", "focus:agent-tests",
		}},
		{"parent refused by the engine", func(_ *fakeRestorePlan, dst *fakeRestoreTarget) {
			dst.failOn = "agent-chief"
		}, []string{
			"rehydrate:agent-chief", "rehydrate:agent-scout", "rehydrate:agent-tests",
			"adopt:agent-scout", "adopt:agent-tests", "focus:agent-tests",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			warnings := captureRestoreWarnings(t)
			src := chiefAndWorkers()
			dst := &parentRecordingTarget{fakeRestoreTarget: newFakeRestoreTarget(), parents: map[string]string{}}
			tc.breakPlan(src, dst.fakeRestoreTarget)
			require.NoError(t, executeRestorePlan(t.Context(), src, dst, restoreRequest()))
			require.Equal(t, tc.calls, dst.calls)
			require.Equal(t, "", dst.parents["agent-scout"])
			require.Equal(t, "", dst.parents["agent-tests"])
			require.Contains(t, warnings.String(), "restoring agent without its parent")
			require.Contains(t, warnings.String(), "scout (agent-scout)")
			require.Contains(t, warnings.String(), "parent=agent-chief")
		})
	}

	t.Run("restored parent is kept", func(t *testing.T) {
		src := chiefAndWorkers()
		dst := &parentRecordingTarget{fakeRestoreTarget: newFakeRestoreTarget(), parents: map[string]string{}}
		require.NoError(t, executeRestorePlan(t.Context(), src, dst, restoreRequest()))
		require.Equal(t, map[string]string{"agent-chief": "", "agent-scout": "agent-chief", "agent-tests": "agent-chief"}, dst.parents)
	})
}

// TestRestoreDropsEdgesOutsideTheRoster: a subscription naming an agent the
// trace never carried is dropped with a warning, like one to a skipped agent.
func TestRestoreDropsEdgesOutsideTheRoster(t *testing.T) {
	warnings := captureRestoreWarnings(t)
	src, dst := chiefAndWorkers(), newFakeRestoreTarget()
	ns := agentcontrol.Namespace{Session: "source", Trace: restoreRequest().traceID, Incarnation: "generation"}
	for i := range src.plan {
		src.plan[i].Source = agentcontrol.Key{Namespace: ns, Handle: src.plan[i].ID}
	}
	edges := []agentcontrol.Subscription{
		{EdgeKey: agentcontrol.EdgeKey{Namespace: ns, Watched: "agent-chief", Subscriber: "missing"}, Revision: 1, States: []string{"IDLE"}},
		{EdgeKey: agentcontrol.EdgeKey{Namespace: ns, Watched: "agent-tests", Subscriber: "agent-chief"}, Revision: 1, States: []string{"IDLE"}},
	}
	require.NoError(t, executeRestoreGraph(t.Context(), src, dst, restoreRequest(), edges))
	require.Equal(t, []string{
		"rehydrate:agent-chief", "rehydrate:agent-scout", "rehydrate:agent-tests",
		"subscribe:handle:agent-tests:handle:agent-chief:[IDLE]",
		"adopt:agent-chief", "adopt:agent-scout", "adopt:agent-tests", "focus:agent-chief",
	}, dst.calls)
	require.Contains(t, warnings.String(), "dropped subscription to an agent that was not restored")
	require.Contains(t, warnings.String(), "subscriber=missing")
}

// TestAgentTraceFlagConflicts is §5.4's surface: a restored session's
// composition comes from the trace rather than from the workspace.
func TestAgentTraceFlagConflicts(t *testing.T) {
	const traceID = "2f123ba77bf7bd2d4db2f70ed20613e8"

	require.NoError(t, validateAgentTraceFlags(traceID, nil))
	require.NoError(t, validateAgentTraceFlags("", []string{"editor"}))

	err := validateAgentTraceFlags(traceID, []string{"editor", "dagger-go"})
	require.ErrorContains(t, err, "editor, dagger-go")
	require.ErrorContains(t, err, "come from the trace")
}

// TestResumeFlagResolution covers -r/--resume and its deprecated --trace
// alias: a bare -r lists archives, and a trace ID restores whichever way it
// is spelled.
func TestResumeFlagResolution(t *testing.T) {
	const traceID = "2f123ba77bf7bd2d4db2f70ed20613e8"
	for _, tc := range []struct {
		name      string
		resume    agentResumeFlag
		resumeSet bool
		alias     string
		aliasSet  bool
		args      []string
		wantTrace string
		wantList  bool
		wantArgs  []string
		wantErr   string
	}{
		{name: "compose", args: []string{"editor"}, wantArgs: []string{"editor"}},
		{name: "bare -r lists", resume: agentResumeList, resumeSet: true, wantList: true},
		{name: "-r=<id>", resume: traceID, resumeSet: true, wantTrace: traceID},
		{name: "-r <id>", resume: agentResumeList, resumeSet: true, args: []string{traceID}, wantTrace: traceID},
		{name: "bare -r with agent names still lists", resume: agentResumeList, resumeSet: true, args: []string{"editor"}, wantList: true, wantArgs: []string{"editor"}},
		{name: "--trace alias", alias: traceID, aliasSet: true, wantTrace: traceID},
		{name: "both", resume: traceID, resumeSet: true, alias: traceID, aliasSet: true, wantErr: "deprecated alias"},
		{name: "empty -r=", resume: "", resumeSet: true, wantErr: "requires a trace ID"},
		{name: "empty --trace", alias: "", aliasSet: true, wantErr: "requires a trace ID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			traceID, list, args, err := resolveResumeFlags(tc.resume, tc.resumeSet, tc.alias, tc.aliasSet, tc.args)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantTrace, traceID)
			require.Equal(t, tc.wantList, list)
			require.Equal(t, tc.wantArgs, args)
		})
	}
}

// TestTraceFlagIsDeprecated: --trace still works but warns on use and is
// hidden from help; -r/--resume is the documented flag.
func TestTraceFlagIsDeprecated(t *testing.T) {
	flag := agentCmd.Flags().Lookup("trace")
	require.NotNil(t, flag)
	require.NotEmpty(t, flag.Deprecated)
	require.Contains(t, flag.Deprecated, "-r/--resume")
	resume := agentCmd.Flags().Lookup("resume")
	require.NotNil(t, resume)
	require.Equal(t, "r", resume.Shorthand)
	require.False(t, resume.Hidden)
	require.Equal(t, string(agentResumeList), resume.NoOptDefVal)
}
