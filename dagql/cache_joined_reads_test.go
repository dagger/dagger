package dagql

import (
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// racedCall is what one caller of a call that another caller made at the same
// time got.
type racedCall struct {
	res AnyResult
	err error
}

// raceForeign makes the call of fnForeign at the commit from two callers of
// one session, as a module's calls of one function are when they overlap. The
// first reports what the cache decided into executor, and the second, which
// joins the call while it is held in the read of the directory at gate, into
// joiner. A nil carrier is a caller that has no span (ShouldEmitTelemetry
// is false for it). It returns what each got, once the call has ended.
//
// Which of the two publishes the call's result is not set: both wait for the
// call, and the first to be let go publishes it.
func (w *serveWorld) raceForeign(commit int, gate *readGate, executor, joiner *CacheDecision) (executed, joined AnyResult) {
	w.t.Helper()
	obj := w.commit(commit)
	start := func(evidence *CacheDecision) <-chan racedCall {
		// The carrier is read as the call is made, which the first caller has
		// done by the time it is held at the gate.
		w.evidence = evidence
		out := make(chan racedCall, 1)
		go func() {
			res, err := obj.Select(w.ctx, w.srv, Selector{Field: "fnForeign", Args: []NamedInput{{Name: "tag", Value: NewString("t")}}})
			out <- racedCall{res: res, err: err}
		}()
		return out
	}

	first := start(executor)
	require.Eventually(w.t, func() bool {
		gate.mu.Lock()
		defer gate.mu.Unlock()
		return gate.in == 1
	}, gateWait, time.Millisecond, "the first caller reads the directory")
	second := start(joiner)
	require.Eventually(w.t, func() bool {
		w.c.callsMu.Lock()
		defer w.c.callsMu.Unlock()
		for _, oc := range w.c.ongoingCalls {
			if oc.waiters >= 2 {
				return true
			}
		}
		return false
	}, gateWait, time.Millisecond, "the second caller joins the call")

	// The second arrival at the gate lets the first caller go on.
	gate.pass()
	a, b := <-first, <-second
	require.NoError(w.t, a.err)
	require.NoError(w.t, b.err)
	return a.res, b.res
}

// foreignRecordOf checks that reads, as a span reports them, are the record of
// the call of fnForeign: of its function, of its plan and of the one directory
// it read.
func (w *serveWorld) foreignRecordOf(reads string) TransferredRead {
	w.t.Helper()
	require.NotEmpty(w.t, reads)
	read, err := decodeCallReads(reads)
	require.NoError(w.t, err)
	base := digest.FromString("fnForeign")
	plans, _ := w.plans(base)
	require.Len(w.t, plans, 1)
	require.Equal(w.t, base, read.Base)
	require.Equal(w.t, plans[0].Digest, read.Plan)
	require.Len(w.t, read.Answers, 1)
	return read
}

// A call of a module function that returned the entry of another call reports
// its record with its span. The caller that has the span may be the one that
// joined the call, when the caller that ran it has none: of identical calls in
// a session only one has a span, and which one it is depends on which got
// there first. The record is the call's, and not the work of the caller that
// ran it, so the caller that joined reports it.
func TestACallerThatJoinedACallThatRanReportsItsRecord(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	gate := w.gate("dir", 2)

	joiner := NewCacheDecision()
	executed, joined := w.raceForeign(1, gate, nil, joiner)
	require.EqualValues(t, 1, w.fns.Load(), "the function ran once")
	require.Equal(t, resultID(executed), resultID(joined), "the entry the function returned")
	require.Equal(t, CacheOutcomeJoined, joiner.Outcome)
	w.foreignRecordOf(joiner.CallReads)
	require.Zero(t, joiner.CallReadsOmittedBytes)
}

// Two callers that have a span report the one record, each from its own
// encoding of it: they read the call's report at once, when the call ends. The
// race detector is what shows that they do not write what they share.
func TestCallersThatBothHaveASpanReportTheSameRecordOfACallThatRan(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	gate := w.gate("dir", 2)

	executor, joiner := NewCacheDecision(), NewCacheDecision()
	w.raceForeign(1, gate, executor, joiner)
	require.Equal(t, CacheOutcomeExecuted, executor.Outcome)
	require.Equal(t, CacheOutcomeJoined, joiner.Outcome)
	w.foreignRecordOf(executor.CallReads)
	require.Equal(t, executor.CallReads, joiner.CallReads, "one call, one record")
	require.Equal(t, executor.CallReadsOmittedBytes, joiner.CallReadsOmittedBytes)
}

// A call that a record answers is a hit for every caller that has a span, as
// it is for the caller that was answered: a caller that joined the call is not
// told that it joined a run, which would be told to the remote cache as an
// execution that never was, and reports the record that answered as the caller
// that did not join does. The counts of the plans checked are the work of the
// caller that did it, and the caller that joined did none.
func TestACallerThatJoinedACallThatARecordAnsweredReportsAHitAndItsRecord(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5, "noise": 1})

	w.evidence = NewCacheDecision()
	made, err := w.call(1, "fnForeign", "t")
	require.NoError(t, err)
	require.Equal(t, CacheOutcomeExecuted, w.evidence.Outcome)
	ran := w.foreignRecordOf(w.evidence.CallReads)
	// The entry the record answers with came from a merge, as one an engine was
	// sent does.
	w.c.egraphMu.Lock()
	made.cacheSharedResult().imported = true
	w.c.egraphMu.Unlock()

	// The call at the other commit is held where the record's step is made
	// again, which is the call's own work.
	gate := w.gate("dir", 2)
	joiner := NewCacheDecision()
	answered, joined := w.raceForeign(2, gate, nil, joiner)
	require.EqualValues(t, 1, w.fns.Load(), "the function did not run again")
	require.Equal(t, resultID(made), resultID(answered), "the entry the function returned at commit 1")
	require.Equal(t, resultID(made), resultID(joined))
	require.True(t, joined.HitCache())

	require.Equal(t, CacheOutcomeHit, joiner.Outcome)
	require.Equal(t, CacheHitRouteReadRecord, joiner.HitRoute)
	require.True(t, joiner.HitRemote, "the entry that answered it came from a merge")
	require.Zero(t, joiner.ReadPlansChecked, "the work is the caller's that did it")
	require.Zero(t, joiner.ReadStepsChecked)
	answeredRecord := w.foreignRecordOf(joiner.CallReads)
	require.Equal(t, storedReadsTestJSON(t, []TransferredRead{ran}), storedReadsTestJSON(t, []TransferredRead{answeredRecord}), "the record of the call at commit 1")
}
