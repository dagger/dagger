package dagql

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/engine/telemetryattrs"
	"github.com/dagger/dagger/engine/wcprof"
)

// A profiled call that waits for the lock of the cache's in-flight calls
// shows the wait in the profile, as a lock wait of the call's op on
// dagql.calls.
func TestCallWaitsForCallsLockWcprof(t *testing.T) {
	ctx, c := lockWaitTestCache(t)
	call := cacheTestIntCall("callsLockWait")

	c.callsMu.Lock()
	done := lockWaitTestCall(ctx, c, call, nil)
	waitBlockedIn(t, "getOrInitCallInner(")
	c.callsMu.Unlock()
	require.NoError(t, <-done)

	header, events := lockWaitTestDump(t)
	requireWaitUnder(t, header, events, callOps(header, events, call), callsMuIdent)
}

// A call of the cache's arbitrary values that waits for the same lock shows
// the wait as a lock wait of its op, too.
func TestArbitraryCallWaitsForCallsLockWcprof(t *testing.T) {
	ctx, c := lockWaitTestCache(t)
	ctx, op := wcprof.BeginOp(ctx, wcprof.OpKindCall, "test.arbitrary", wcprof.OpOpts{})
	require.NotNil(t, op)

	c.callsMu.Lock()
	done := make(chan error, 1)
	go func() {
		_, err := c.GetOrInitArbitrary(ctx, "test-session", "callsLockWait", ArbitraryValueFunc(1))
		done <- err
	}()
	waitBlockedIn(t, "getOrInitArbitrary(")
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
	ctx, c := lockWaitTestCache(t)
	ctx, op := wcprof.BeginOp(ctx, wcprof.OpKindInternal, "test.snapshot", wcprof.OpOpts{})
	require.NotNil(t, op)

	// the snapshot waits for the lock a call holds
	c.callsMu.Lock()
	done := make(chan error, 1)
	go func() { done <- c.writeDebugCacheSnapshot(ctx, &bytes.Buffer{}) }()
	waitBlockedIn(t, "writeDebugCacheSnapshot(")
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

// Whether a Cloud record a call adopted or kept its value over had committed
// before the call's lookup is a fact of the call, with the route of the
// merge: a record that was there to be found and wasn't usable differs from
// one that was not there yet.
func TestMergedRecordFact(t *testing.T) {
	t.Parallel()
	const attr = telemetryattrs.CacheKeptOverRemoteAttr
	for _, tc := range []struct {
		name               string
		mergedAt, lookupAt int64
		route              MergeRoute
		want               string
	}{
		{"before the lookup", 100, 200, MergeRouteSetFile, "kept_over_remote.merged_before_lookup.set_file"},
		{"at the lookup", 200, 200, MergeRouteDeferred, "kept_over_remote.merged_before_lookup.deferred"},
		{"after the lookup", 300, 200, MergeRouteLookup, "kept_over_remote.merged_after_lookup.lookup"},
		{"no merge time", 0, 200, MergeRouteUnnamed, "kept_over_remote.merged_unknown.unnamed"},
		{"no lookup time", 100, 0, MergeRouteLookup, "kept_over_remote.merged_unknown.lookup"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, mergedRecordFact(attr, tc.mergedAt, tc.lookupAt, tc.route))
		})
	}
}

// What the service answered for a call's lookup is a fact of the call's op,
// recorded from a context that is not recording itself, as the lookup
// connection's is, and only for a call that is recorded.
func TestRecordRemoteLookupAnswer(t *testing.T) {
	wcprof.EnsureRecorder()
	_, op := wcprof.BeginOp(wcprof.ContextWithProfiling(context.Background()), wcprof.OpKindCall, "test.miss", wcprof.OpOpts{})
	require.NotNil(t, op)

	for _, status := range []string{"unknown", "notStored", "deferred", "a status of a later service"} {
		RecordRemoteLookupAnswer(context.Background(), op.ID(), status)
	}
	RecordRemoteLookupAnswer(context.Background(), 0, "deferred")
	op.End(wcprof.OutcomeOK)

	header, events := lockWaitTestDump(t)
	var facts []string
	for _, ev := range events {
		if ev.Type != "link" || ev.LinkKind != wcprof.LinkKindFact.String() || !strings.HasPrefix(header.Strings[ev.IdentID], "miss.remote_lookup.answer.") {
			continue
		}
		if ev.ParentID != op.ID() {
			t.Errorf("an answer recorded for op %d: %s", ev.ParentID, header.Strings[ev.IdentID])
			continue
		}
		facts = append(facts, header.Strings[ev.IdentID])
	}
	require.Equal(t, []string{
		"miss.remote_lookup.answer.unknown",
		"miss.remote_lookup.answer.notStored",
		"miss.remote_lookup.answer.deferred",
		"miss.remote_lookup.answer.other",
	}, facts)
}
