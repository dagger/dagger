package core

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/wcprof"
)

// profile marks the session's calls for profiling, under an op of the session's
// own, and returns that op. Only this session's work is recorded, so the tests
// of the package can run beside it.
func (s *sparseShareSession) profile(t *testing.T) *wcprof.Op {
	t.Helper()
	wcprof.EnsureRecorder()
	ctx, op := wcprof.BeginOp(wcprof.ContextWithProfiling(s.ctx), wcprof.OpKindSessionPhase, "test.session", wcprof.OpOpts{})
	require.NotNil(t, op)
	s.ctx = ctx
	return op
}

// sparseBuildProfile is what the profile holds of the sparse tree builds
// the session ops asked for.
type sparseBuildProfile struct {
	header *wcprof.DumpHeader
	events []wcprof.DumpEvent
}

func readSparseBuildProfile(t *testing.T) *sparseBuildProfile {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, wcprof.Active().WriteDump(&buf, false))
	header, events, err := wcprof.ReadDump(&buf)
	require.NoError(t, err)
	return &sparseBuildProfile{header: header, events: events}
}

// opsUnder returns the recorded ops of class that are children of the op parentID.
func (p *sparseBuildProfile) opsUnder(parentID uint64, class string) []wcprof.DumpEvent {
	var ops []wcprof.DumpEvent
	for _, ev := range p.events {
		if ev.Type == "op" && ev.ParentID == parentID && p.header.Strings[ev.ClassID] == class {
			ops = append(ops, ev)
		}
	}
	return ops
}

// waitsOf returns the waits the op recorded, by their reasons.
func (p *sparseBuildProfile) waitsOf(opID uint64) map[string][]wcprof.DumpEvent {
	waits := map[string][]wcprof.DumpEvent{}
	for _, ev := range p.events {
		if ev.Type == "wait" && ev.ParentID == opID {
			waits[ev.Reason] = append(waits[ev.Reason], ev)
		}
	}
	return waits
}

// factsOf returns the facts recorded of the op.
func (p *sparseBuildProfile) factsOf(opID uint64) []string {
	var facts []string
	for _, ev := range p.events {
		if ev.Type == "link" && ev.LinkKind == wcprof.LinkKindFact.String() && ev.ParentID == opID {
			facts = append(facts, p.header.Strings[ev.IdentID])
		}
	}
	return facts
}

// onlyBuildOp returns the one op of the sparse tree build that a session's op
// recorded for its call.
func (p *sparseBuildProfile) onlyBuildOp(t *testing.T, session *wcprof.Op) wcprof.DumpEvent {
	t.Helper()
	ops := p.opsUnder(session.ID(), "git.sparse.build.tree")
	require.Len(t, ops, 1)
	return ops[0]
}

// A session's part in a shared sparse tree build is recorded as what it was:
// the one that ran the build, one that waited for it while it ran, and one that
// came after it finished. Each one's wait names the run of the build as what it
// waited for, which is where the build's time is.
func TestSharedGitSparseTreeBuildOutcomesRecorded(t *testing.T) {
	env := newSparseShareEnv(t)
	a, b, c := env.session(t, "a"), env.session(t, "b"), env.session(t, "c")
	aOp, bOp, cOp := a.profile(t), b.profile(t), c.profile(t)
	build := env.newBuild("tree")

	aResult := a.ask(env, "key", build)
	awaitBuildWritten(t, build, aResult)
	// The build B would run if it didn't join A's, which the test checks it
	// doesn't.
	joiner := env.newBuild("joiner")
	close(joiner.proceed)
	bResult := b.ask(env, "key", joiner)
	awaitSharedBuildWaiters(t, 2)
	close(build.proceed)
	require.NoError(t, (<-aResult).err)
	require.NoError(t, (<-bResult).err)
	late := env.newBuild("late")
	close(late.proceed)
	require.NoError(t, (<-c.ask(env, "key", late)).err)
	require.EqualValues(t, 1, build.runs.Load(), "the build ran once")
	require.Zero(t, joiner.runs.Load()+late.runs.Load(), "no other session built anything")

	p := readSparseBuildProfile(t)
	aBuild, bBuild, cBuild := p.onlyBuildOp(t, aOp), p.onlyBuildOp(t, bOp), p.onlyBuildOp(t, cOp)
	require.Equal(t, wcprof.OutcomeExecuted.String(), aBuild.Outcome)
	require.Equal(t, wcprof.OutcomeJoined.String(), bBuild.Outcome)
	require.Equal(t, wcprof.OutcomeHit.String(), cBuild.Outcome)

	// The build ran once, as a child of the op of the session that ran it.
	runs := p.opsUnder(aBuild.OpID, "git.sparse.run.tree")
	require.Len(t, runs, 1)
	run := runs[0]
	require.Equal(t, wcprof.OutcomeOK.String(), run.Outcome)

	for _, tc := range []struct {
		name   string
		build  wcprof.DumpEvent
		reason string
	}{
		{"the session that ran it", aBuild, wcprof.WaitReasonCallExec.String()},
		{"the session that waited for it", bBuild, wcprof.WaitReasonSingleflight.String()},
		{"the session that came after it", cBuild, wcprof.WaitReasonSingleflight.String()},
	} {
		waits := p.waitsOf(tc.build.OpID)
		require.Len(t, waits, 1, tc.name)
		require.Len(t, waits[tc.reason], 1, tc.name)
		require.Equal(t, run.OpID, waits[tc.reason][0].TargetID, "%s waits for the run of the build", tc.name)
	}
}

// A session that takes a build over from a removed session records it: the
// build op of the session that ran the build the second time says so.
func TestSharedGitSparseTreeTakeoverRecorded(t *testing.T) {
	env := newSparseShareEnv(t)
	a, b := env.session(t, "a"), env.session(t, "b")
	aOp, bOp := a.profile(t), b.profile(t)
	aBuild := env.newBuild("from a")
	aBuild.fail = func(ctx context.Context) error {
		if scope, ok := engine.ClientScopeFromContext(ctx); ok && scope.Lease().SessionClosed() {
			return errors.New("the session's credentials are gone")
		}
		return nil
	}
	bBuild := env.newBuild("from b")
	close(bBuild.proceed)

	aResult := a.ask(env, "key", aBuild)
	awaitBuildWritten(t, aBuild, aResult)
	bResult := b.ask(env, "key", bBuild)
	awaitSharedBuildWaiters(t, 2)
	a.remove()
	a.cancel()
	require.Error(t, (<-aResult).err)
	a.endCall()
	close(aBuild.proceed)
	require.NoError(t, (<-bResult).err)
	require.EqualValues(t, 1, bBuild.runs.Load(), "the waiting session took the build over")

	p := readSparseBuildProfile(t)
	aRecorded, bRecorded := p.onlyBuildOp(t, aOp), p.onlyBuildOp(t, bOp)
	require.Contains(t, []string{wcprof.OutcomeCanceled.String(), wcprof.OutcomeError.String()}, aRecorded.Outcome, "the session that gave up didn't finish the build")
	require.Equal(t, wcprof.OutcomeExecuted.String(), bRecorded.Outcome, "the session ran the build it took over")
	require.Equal(t, []string{"takeover"}, p.factsOf(bRecorded.OpID))
	require.Empty(t, p.factsOf(aRecorded.OpID))
	require.NoError(t, env.cache.ReleaseSession(t.Context(), "b"))
}
