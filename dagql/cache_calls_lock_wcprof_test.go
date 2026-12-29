package dagql

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/engine/telemetryattrs"
	"github.com/dagger/dagger/engine/wcprof"
)

// A profiled call that waits for the lock of the cache's in-flight calls
// shows the wait in the profile, as a lock wait of the call's op on
// dagql.calls.
func TestCallWaitsForCallsLockWcprof(t *testing.T) {
	ownGoroutines(t)
	ctx, c := lockWaitTestCache(t)
	call := cacheTestIntCall("callsLockWait")

	c.callsMu.Lock()
	done := lockWaitTestCall(ctx, c, call, nil)
	waitBlockedIn(t, "getOrInitCallInner")
	c.callsMu.Unlock()
	require.NoError(t, <-done)

	header, events := lockWaitTestDump(t)
	requireWaitUnder(t, header, events, callOps(header, events, call), callsMuIdent)
}

// A call of the cache's arbitrary values that waits for the same lock shows
// the wait as a lock wait of its op, too.
func TestArbitraryCallWaitsForCallsLockWcprof(t *testing.T) {
	ownGoroutines(t)
	ctx, c := lockWaitTestCache(t)
	ctx, op := wcprof.BeginOp(ctx, wcprof.OpKindCall, "test.arbitrary", wcprof.OpOpts{})
	require.NotNil(t, op)

	c.callsMu.Lock()
	done := make(chan error, 1)
	go func() {
		_, err := c.GetOrInitArbitrary(ctx, "test-session", "callsLockWait", ArbitraryValueFunc(1))
		done <- err
	}()
	waitBlockedIn(t, "getOrInitArbitrary")
	c.callsMu.Unlock()
	require.NoError(t, <-done)
	op.End(wcprof.OutcomeOK)

	header, events := lockWaitTestDump(t)
	requireWaitUnder(t, header, events, map[uint64]bool{op.ID(): true}, callsMuIdent)
}

// The debug snapshot's hold of the lock is an op of its own, which starts when
// the snapshot has the lock, so that what waits for the lock meanwhile can be
// told from the snapshot's own wait for it.
func TestDebugSnapshotHoldRecordedWcprof(t *testing.T) {
	ownGoroutines(t)
	ctx, c := lockWaitTestCache(t)
	ctx, op := wcprof.BeginOp(ctx, wcprof.OpKindInternal, "test.snapshot", wcprof.OpOpts{})
	require.NotNil(t, op)

	// the snapshot waits for the lock a call holds
	c.callsMu.Lock()
	done := make(chan error, 1)
	go func() { done <- c.writeDebugCacheSnapshot(ctx, &bytes.Buffer{}) }()
	waitBlockedIn(t, "writeDebugCacheSnapshot")
	c.callsMu.Unlock()
	require.NoError(t, <-done)
	op.End(wcprof.OutcomeOK)

	header, events := lockWaitTestDump(t)
	requireWaitUnder(t, header, events, map[uint64]bool{op.ID(): true}, callsMuIdent)
	var wait, held, snapshot *wcprof.DumpEvent
	for i, ev := range events {
		switch {
		case ev.Type == "wait" && ev.ParentID == op.ID() && header.Strings[ev.IdentID] == callsMuIdent:
			wait = &events[i]
		case ev.Type == "op" && ev.ParentID == op.ID() && header.Strings[ev.ClassID] == "dagql.debug_snapshot.held":
			held = &events[i]
		case ev.Type == "op" && ev.OpID == op.ID():
			snapshot = &events[i]
		}
	}
	require.NotNil(t, wait)
	require.NotNil(t, held, "no op for the hold of the lock")
	require.NotNil(t, snapshot)
	require.GreaterOrEqual(t, held.StartNS, wait.EndNS, "the hold starts once the lock is taken")
	require.LessOrEqual(t, held.EndNS, snapshot.EndNS)
}

// Whether a Cloud record a call adopted had committed
// before the call's lookup is a fact of the call, with the route of the
// merge: a record that was there to be found and wasn't usable differs from
// one that was not there yet.
func TestMergedRecordFact(t *testing.T) {
	t.Parallel()
	const attr = telemetryattrs.CacheAdoptedRemoteAttr
	for _, tc := range []struct {
		name               string
		mergedAt, lookupAt int64
		route              MergeRoute
		want               string
	}{
		{"before the lookup", 100, 200, MergeRouteSetFile, "adopted.remote.merged_before_lookup.set_file"},
		{"at the lookup", 200, 200, MergeRouteDeferred, "adopted.remote.merged_before_lookup.deferred"},
		{"after the lookup", 300, 200, MergeRouteLookup, "adopted.remote.merged_after_lookup.lookup"},
		{"no merge time", 0, 200, MergeRouteUnnamed, "adopted.remote.merged_unknown.unnamed"},
		{"no lookup time", 100, 0, MergeRouteLookup, "adopted.remote.merged_unknown.lookup"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, mergedRecordFact(attr, tc.mergedAt, tc.lookupAt, tc.route))
		})
	}
}

// What the service answered for a call's lookup is a fact of the call's op,
// recorded from a context that is not recording itself, as the lookup
// connection's is, and only for a call that is recorded: an answer with no op
// to name is recorded for none, not for the op its context is in.
func TestRecordRemoteLookupAnswer(t *testing.T) {
	wcprof.EnsureRecorder()
	ctx := wcprof.ContextWithProfiling(context.Background())
	_, op := wcprof.BeginOp(ctx, wcprof.OpKindCall, "test.miss", wcprof.OpOpts{})
	require.NotNil(t, op)
	unqueuedCtx, unqueued := wcprof.BeginOp(ctx, wcprof.OpKindCall, "test.miss.unqueued", wcprof.OpOpts{})
	require.NotNil(t, unqueued)

	for _, status := range []string{"unknown", "notStored", "deferred", "a status of a later service"} {
		RecordRemoteLookupAnswer(context.Background(), op.ID(), status)
	}
	RecordRemoteLookupAnswer(unqueuedCtx, 0, "deferred")
	op.End(wcprof.OutcomeOK)
	unqueued.End(wcprof.OutcomeOK)

	// the dump holds other tests' ops too: look at the two of this test
	header, events := lockWaitTestDump(t)
	facts := map[uint64][]string{}
	for _, ev := range events {
		if ev.Type != "link" || ev.LinkKind != wcprof.LinkKindFact.String() || !strings.HasPrefix(header.Strings[ev.IdentID], "miss.remote_lookup.answer.") {
			continue
		}
		if ev.ParentID == op.ID() || ev.ParentID == unqueued.ID() {
			facts[ev.ParentID] = append(facts[ev.ParentID], header.Strings[ev.IdentID])
		}
	}
	require.Equal(t, []string{
		"miss.remote_lookup.answer.unknown",
		"miss.remote_lookup.answer.notStored",
		"miss.remote_lookup.answer.deferred",
		"miss.remote_lookup.answer.other",
	}, facts[op.ID()])
	require.Empty(t, facts[unqueued.ID()])
}

// A call's wait for callsMu in its callback, once the function has returned,
// is within the execution's op, which ends when the callback has let go of
// the lock.
func TestCallbackWaitsForCallsLockWithinExecWcprof(t *testing.T) {
	ownGoroutines(t)
	ctx, c := lockWaitTestCache(t)
	call := cacheTestIntCall("callsLockCallback")

	var unlocked sync.WaitGroup
	unlocked.Add(1)
	done := lockWaitTestCall(ctx, c, call, func() {
		// held from inside the execution, so that the callback waits for it
		// once the function returns
		c.callsMu.Lock()
		go func() {
			defer unlocked.Done()
			waitBlockedIn(t, "(*Cache).runCall")
			c.callsMu.Unlock()
		}()
	})
	require.NoError(t, <-done)
	unlocked.Wait()

	header, events := lockWaitTestDump(t)
	requireWaitsWithin(t, header, events, wcprof.OpKindCallExec.String(), profCallClass(call), callsMuIdent)
}

// A call's wait for callsMu when its publication has finished is within the
// publication's op, which ends when it has let go of the lock.
func TestPublicationWaitsForCallsLockWithinPublicationWcprof(t *testing.T) {
	ownGoroutines(t)
	ctx, c := lockWaitTestCache(t)
	call := cacheTestIntCall("callsLockPublication")

	var unlocked sync.WaitGroup
	unlocked.Add(1)
	c.testBeforePublicationLock = func() {
		// held from the end of the publication's work, so that its last
		// section waits for it
		c.callsMu.Lock()
		go func() {
			defer unlocked.Done()
			waitBlockedIn(t, "(*Cache).publishRun")
			c.callsMu.Unlock()
		}()
	}
	require.NoError(t, <-lockWaitTestCall(ctx, c, call, nil))
	unlocked.Wait()

	header, events := lockWaitTestDump(t)
	requireWaitsWithin(t, header, events, "", publishResultSpanName, callsMuIdent)
}

// A waiter that leaves a published call and waits for callsMu to count itself
// out shows the wait as a lock wait of its call's op.
func TestWaiterLeaveWaitsForCallsLockWcprof(t *testing.T) {
	ownGoroutines(t)
	ctx, c := lockWaitTestCache(t)
	call := cacheTestIntCall("callsLockLeave")

	var unlocked sync.WaitGroup
	unlocked.Add(1)
	c.testBeforeWaiterLeave = func() {
		c.callsMu.Lock()
		go func() {
			defer unlocked.Done()
			waitBlockedIn(t, "(*Cache).wait")
			c.callsMu.Unlock()
		}()
	}
	require.NoError(t, <-lockWaitTestCall(ctx, c, call, nil))
	unlocked.Wait()

	header, events := lockWaitTestDump(t)
	requireWaitUnder(t, header, events, callOps(header, events, call), callsMuIdent)
}

// The snapshot's wait for the graph, once it holds callsMu, is a wait of the
// hold's own, within it, so that the calls that queue for callsMu meanwhile
// are inside the hold and the two waits are told apart.
func TestDebugSnapshotGraphWaitIsPartOfTheHoldWcprof(t *testing.T) {
	ownGoroutines(t)
	ctx, c := lockWaitTestCache(t)
	ctx, op := wcprof.BeginOp(ctx, wcprof.OpKindInternal, "test.snapshot.graph", wcprof.OpOpts{})
	require.NotNil(t, op)

	// the snapshot waits for callsMu a call holds, and a writer has the graph
	// by the time it has callsMu
	c.callsMu.Lock()
	done := make(chan error, 1)
	go func() { done <- c.writeDebugCacheSnapshot(ctx, &bytes.Buffer{}) }()
	waitBlockedIn(t, "writeDebugCacheSnapshot")
	c.egraphMu.Lock()
	c.callsMu.Unlock()
	waitBlockedIn(t, "wcprof.ReadLockAs")
	c.egraphMu.Unlock()
	require.NoError(t, <-done)
	op.End(wcprof.OutcomeOK)

	header, events := lockWaitTestDump(t)
	var held *wcprof.DumpEvent
	for i, ev := range events {
		if ev.Type == "op" && ev.ParentID == op.ID() && header.Strings[ev.ClassID] == "dagql.debug_snapshot.held" {
			held = &events[i]
		}
	}
	require.NotNil(t, held, "no op for the hold of the lock")
	var graphWait *wcprof.DumpEvent
	for i, ev := range events {
		if ev.Type == "wait" && ev.ParentID == held.OpID && header.Strings[ev.IdentID] == egraphLockIdent {
			graphWait = &events[i]
		}
	}
	require.NotNil(t, graphWait, "the wait for the graph is not a wait of the hold")
	require.LessOrEqual(t, held.StartNS, graphWait.StartNS)
	require.LessOrEqual(t, graphWait.EndNS, held.EndNS)
}

// requireWaitsWithin requires a lock wait on ident under an op of the kind (any
// when it is empty) and class, and each such wait to be within its op.
func requireWaitsWithin(t *testing.T, header *wcprof.DumpHeader, events []wcprof.DumpEvent, kind, class, ident string) {
	t.Helper()
	ops := map[uint64]wcprof.DumpEvent{}
	for _, ev := range events {
		if ev.Type == "op" && header.Strings[ev.ClassID] == class && (kind == "" || ev.OpKind == kind) {
			ops[ev.OpID] = ev
		}
	}
	require.NotEmpty(t, ops, "no %s op", class)
	var waits int
	for _, ev := range events {
		if ev.Type != "wait" || header.Strings[ev.IdentID] != ident {
			continue
		}
		if op, ok := ops[ev.ParentID]; ok {
			require.LessOrEqual(t, op.StartNS, ev.StartNS)
			require.LessOrEqual(t, ev.EndNS, op.EndNS, "a wait on %s ends after its %s op", ident, class)
			waits++
		}
	}
	require.NotZero(t, waits, "no lock wait on %s under a %s op", ident, class)
}
