package dagql

import (
	"bytes"
	"cmp"
	"context"
	"maps"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/engine/snapshots/config"
	"github.com/dagger/dagger/engine/wcprof"
)

// lockTakers records, for each exclusive take of c's graph lock while a
// recorder is active, the cache function that took it and the holder it
// marked; the returned function reads them, by the function's name after
// its receiver (holdTransferClosure, HoldEntry.func1). The cache's helpers
// that take the lock for a kind of work (graphLockHelpers) aren't takers:
// their callers are.
func lockTakers(t *testing.T, c *Cache) func() map[string][]uint64 {
	t.Helper()
	takes := lockTakes(t, c)
	return func() map[string][]uint64 {
		takers := map[string][]uint64{}
		for name, marks := range takes() {
			for _, mark := range marks {
				takers[name] = append(takers[name], mark.holder)
			}
		}
		return takers
	}
}

// lockMark is one exclusive take of the graph lock: the op it marked as
// holder, and the kind of work it named.
type lockMark struct {
	holder uint64
	kind   wcprof.LockHolder
}

// lockTakes is lockTakers with each take's kind of work.
func lockTakes(t *testing.T, c *Cache) func() map[string][]lockMark {
	t.Helper()
	// A take is recorded, and so observed, only while the recording is on or
	// its context carries a recorded op: most of these tests' contexts carry
	// none.
	if !wcprof.GloballyEnabled() {
		wcprof.EnableGlobal()
		t.Cleanup(wcprof.DisableGlobal)
	}
	var mu sync.Mutex
	takes := map[string][]lockMark{}
	stop := c.egraphMu.ObserveMarks(func(holder uint64, kind wcprof.LockHolder) {
		pcs := make([]uintptr, 32)
		frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
		for {
			f, more := frames.Next()
			if !strings.Contains(f.Function, "/engine/wcprof.") && !graphLockHelpers[strings.TrimPrefix(f.Function, "github.com/dagger/dagger/dagql.(*Cache).")] {
				name := f.Function
				if i := strings.Index(name, ")."); i >= 0 {
					name = name[i+2:]
				}
				mu.Lock()
				takes[name] = append(takes[name], lockMark{holder, kind})
				mu.Unlock()
				return
			}
			if !more {
				return
			}
		}
	})
	t.Cleanup(stop)
	return func() map[string][]lockMark {
		mu.Lock()
		defer mu.Unlock()
		return maps.Clone(takes)
	}
}

// graphLockHelpers are the cache's functions that take the graph lock for a
// kind of work on their callers' behalf.
var graphLockHelpers = map[string]bool{
	"lockGraphFor":        true,
	"lockGraphSkipping":   true,
	"lockGraphForCtx":     true,
	"lookupReadLockGraph": true,
	"lookupLockGraph":     true,
}

// requireTakesNamed checks that every take by a function whose name starts
// with one of names marked op, and that each of names took the lock.
func requireTakesNamed(t *testing.T, takers map[string][]uint64, op uint64, names ...string) {
	t.Helper()
	for _, want := range names {
		seen := false
		for name, holders := range takers {
			if !strings.HasPrefix(name, want) {
				continue
			}
			seen = true
			for _, h := range holders {
				require.Equal(t, op, h, "%s took the graph lock without naming its op", name)
			}
		}
		require.True(t, seen, "%s never took the graph lock (takers: %v)", want, takers)
	}
}

// TestExportCaptureNamesItsHolder: an export's capture takes the graph lock
// as its op, holding its closure, releasing it, and holding an entry by
// number, so a wait behind any of them names the export.
func TestExportCaptureNamesItsHolder(t *testing.T) {
	ctx, c := storedPartTestCache(t)
	root := storedPartTestPublish(t, ctx, c, "a", "capture-holder", &captureTestValue{text: "captured"})
	takers := lockTakers(t, c)
	opCtx, op := wcprof.BeginOp(wcprof.ContextWithProfiling(ctx), wcprof.OpKindRemoteCache, "test.export.capture", wcprof.OpOpts{})
	defer op.End(wcprof.OutcomeOK)

	exportTestBundle(t, opCtx, c, root)
	_, release, err := c.HoldEntry(opCtx, uint64(root.cacheSharedResult().id))
	require.NoError(t, err)
	require.NoError(t, release(opCtx))

	requireTakesNamed(t, takers(), op.ID(), "holdTransferClosure", "releaseResults", "HoldEntry")
}

// TestExportCaptureRecordsItsLockWaitOnce: a capture that waits for the
// graph lock records that wait once, so the capture's waits on the lock
// never overlap: one waiter can't wait twice at once.
func TestExportCaptureRecordsItsLockWaitOnce(t *testing.T) {
	ctx, c := storedPartTestCache(t)
	root := storedPartTestPublish(t, ctx, c, "a", "capture-wait", &captureTestValue{text: "captured"})
	opCtx, op := profiledRoot(ctx, "test.export.capture")
	c.egraphMu.Lock()
	done := make(chan error, 1)
	go func() {
		done <- c.WithExportedValues(opCtx, ValueSelection{Roots: []AnyResult{root}}, config.RefConfig{}, func(context.Context, *ExportedValues) error { return nil })
	}()
	time.Sleep(50 * time.Millisecond)
	c.egraphMu.Unlock()
	require.NoError(t, <-done)
	op.End(wcprof.OutcomeOK)

	events, _ := profiledUnder(t, op.ID())
	var waits []profiledEvent
	for _, ev := range events {
		if ev.Type == "wait" && ev.ParentID == op.ID() && ev.ident == egraphLockIdent {
			waits = append(waits, ev)
		}
	}
	require.NotEmpty(t, waits, "the capture waited for the lock")
	slices.SortFunc(waits, func(a, b profiledEvent) int { return cmp.Compare(a.StartNS, b.StartNS) })
	for i := 1; i < len(waits); i++ {
		require.GreaterOrEqual(t, waits[i].StartNS, waits[i-1].EndNS, "the capture's waits on the lock overlap: %+v", waits)
	}
}

// TestMakeResultUnpruneableNamesItsHolder: making a result unpruneable, as
// loading a module's type definitions does, takes the graph lock as its op.
func TestMakeResultUnpruneableNamesItsHolder(t *testing.T) {
	ctx, c := storedPartTestCache(t)
	root := storedPartTestPublish(t, ctx, c, "a", "unpruneable-holder", &captureTestValue{text: "kept"})
	takers := lockTakers(t, c)
	opCtx, op := wcprof.BeginOp(wcprof.ContextWithProfiling(ctx), wcprof.OpKindCall, "test.coremod", wcprof.OpOpts{})
	defer op.End(wcprof.OutcomeOK)
	require.NoError(t, c.MakeResultUnpruneable(opCtx, root))
	requireTakesNamed(t, takers(), op.ID(), "MakeResultUnpruneable")
}

// TestOfferNamesItsHolder: an offer takes the graph lock as the op it runs
// under, the remote-cache adapter's op for the offered item, in OfferParts
// and in each part's offer.
func TestOfferNamesItsHolder(t *testing.T) {
	ctx, c, srv := transferTestCache(t)
	r := persistedListTestResult(t, ctx, c, srv, "receiver", &transferTestValue{Text: "pending"})
	takers := lockTakers(t, c)
	opCtx, op := wcprof.BeginOp(wcprof.ContextWithProfiling(ctx), wcprof.OpKindRemoteCache, "test.offer.item", wcprof.OpOpts{})
	defer op.End(wcprof.OutcomeOK)
	out, err := c.testOfferParts(opCtx, r, []PersistedPartOffer{testLiveOffer()})
	require.NoError(t, err)
	require.Equal(t, OfferAccepted, out[0].Outcome)
	requireTakesNamed(t, takers(), op.ID(), "OfferParts", "offerPart")
}

// TestEnginePassesNameTheirHolder: the passes the engine starts on its own
// take the graph lock each as a profile step of their own, though their
// context carries no op: a session's release, a prune's measurement of
// result sizes, its snapshot of the prune state and its removal of each
// edge, a metadata prune's estimate and its measure after, and a save. So a
// wait behind any of them names the step, and the step spans the hold. They
// run on contexts only engine-wide recording reaches, so the test records
// engine-wide and doesn't run in parallel.
func TestEnginePassesNameTheirHolder(t *testing.T) {
	rec := wcprof.NewRecorder(1 << 16)
	t.Cleanup(wcprof.SetActiveForTest(rec, true))
	ctx := cacheTestContext(context.Background())
	c, err := NewCache(ctx, filepath.Join(t.TempDir(), "cache.db"), nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.CloseDiscardingPersistence()) })
	publish := func(session, field string) {
		frame := cacheTestIntCall(field)
		_, err := c.GetOrInitCall(ctx, session, noopTypeResolver{}, &CallRequest{ResultCall: frame, IsPersistable: true}, ValueFunc(cacheTestIntResult(frame, 1)))
		require.NoError(t, err)
	}
	publish("pruned", "holder-pruned")
	publish("metadata", "holder-metadata")

	takers := lockTakers(t, c)
	require.NoError(t, c.ReleaseSession(context.Background(), "pruned"))
	require.NoError(t, c.persistCurrentState(context.Background()))
	report, err := c.Prune(context.Background(), []CachePrunePolicy{{All: true}})
	require.NoError(t, err)
	require.NotEmpty(t, report.DroppedEdges, "the prune removed an edge")
	require.NoError(t, c.ReleaseSession(context.Background(), "metadata"))
	estimate, err := c.PruneMetadataEstimate(context.Background(), c.MetadataEstimate().EstimatedBytes-1, 1)
	require.NoError(t, err)
	require.True(t, estimate.Triggered, "the metadata prune ran")

	var buf bytes.Buffer
	require.NoError(t, rec.WriteDump(&buf, false))
	header, events, err := wcprof.ReadDump(&buf)
	require.NoError(t, err)
	classes := map[uint64]string{}
	for _, ev := range events {
		if ev.Type == "op" {
			classes[ev.OpID] = header.Strings[ev.ClassID]
		}
	}
	held := map[string]bool{}
	for name, holders := range takers() {
		for _, h := range holders {
			require.NotEqual(t, wcprof.HolderUnknown, h, "%s took the graph lock as an unknown holder", name)
			class, ok := classes[h]
			require.True(t, ok, "%s's holder %d is an op in the dump", name, h)
			held[class] = true
		}
	}
	for _, want := range []string{
		"dagql.releaseSession",
		"dagql.persist",
		"dagql.usage.capture",
		"dagql.usage.publish",
		"dagql.prune.snapshot",
		"dagql.prune.removeEdge",
		"dagql.prune.metadataEstimate",
		"dagql.prune.metadataMeasure",
	} {
		require.True(t, held[want], "a %s step held the graph lock (held: %v)", want, held)
	}
}

// TestPartAcquisitionAndDecodeNameTheirHolder: starting to manage a row's
// part gate, as the first lazy evaluation of a value decoded from another
// engine's record does, takes the graph lock as the op it runs under.
// Sizing a decoded payload takes it only for reading, so it names no holder.
func TestPartAcquisitionAndDecodeNameTheirHolder(t *testing.T) {
	ctx, c, srv := persistedListTestCache(t, "")
	srv.InstallObject(NewClass(srv, ClassOpts[*inlineCaptureTestValue]{}))
	value := &inlineCaptureTestValue{}
	frame := persistCodecFrame("acquisition-holder", value)
	res, err := c.GetOrInitCall(ctx, "acquisition-holder", noopTypeResolver{}, &CallRequest{ResultCall: frame}, func(context.Context) (AnyResult, error) {
		return NewResultForCall(value, frame)
	})
	require.NoError(t, err)
	row := res.cacheSharedResult()
	c.egraphMu.Lock()
	row.imported = true
	c.egraphMu.Unlock()
	takers := lockTakers(t, c)
	opCtx, op := wcprof.BeginOp(wcprof.ContextWithProfiling(ctx), wcprof.OpKindLazy, "test.lazy", wcprof.OpOpts{})
	defer op.End(wcprof.OutcomeOK)
	require.True(t, c.usesPartAcquisition(opCtx, res, row), "a decoded value acquires its parts")
	c.updateDecodedPayloadBytes(opCtx, row, NewString("decoded"), row.loadPayloadState().payloadRevision)
	took := takers()
	requireTakesNamed(t, took, op.ID(), "usesPartAcquisition")
	for name := range took {
		require.False(t, strings.HasPrefix(name, "updateDecodedPayloadBytes"), "sizing a decoded payload took the graph lock for writing")
	}
	require.Equal(t, int64(len("decoded")), row.payloadBytes.Load(), "the row is sized by its decoded value")
}

// TestNamedReadersSpanTheirHold: a reader that takes the graph lock as a
// step of its own, as a save's snapshot and a prune's snapshot do, records
// a step that spans its hold, so a writer's wait behind the readers, which
// names only the readers, lines up with the reader that held the lock when
// it began. Engine-wide recording, as a save runs on a context with no op.
func TestNamedReadersSpanTheirHold(t *testing.T) {
	rec := wcprof.NewRecorder(1 << 16)
	t.Cleanup(wcprof.SetActiveForTest(rec, true))
	ctx := cacheTestContext(context.Background())
	c, err := NewCache(ctx, filepath.Join(t.TempDir(), "cache.db"), nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.CloseDiscardingPersistence()) })

	step := c.readLockGraphAs(ctx, "test.read", workOther)
	waiterCtx, waiter := wcprof.BeginOp(ctx, wcprof.OpKindLazy, "test.writer", wcprof.OpOpts{})
	locked := make(chan struct{})
	go func() {
		wcprof.WriteLock(waiterCtx, &c.egraphMu, egraphLockIdent)
		close(locked)
	}()
	// A pending writer keeps new readers out; a probe that gets in leaves.
	require.Eventually(t, func() bool {
		if c.egraphMu.TryRLock() {
			c.egraphMu.RUnlock()
			return false
		}
		return true
	}, 10*time.Second, time.Millisecond, "the writer waits")
	c.runlockGraphAs(&step)
	<-locked
	c.egraphMu.Unlock()
	waiter.End(wcprof.OutcomeOK)
	require.NoError(t, c.persistCurrentState(context.Background()))

	var buf bytes.Buffer
	require.NoError(t, rec.WriteDump(&buf, false))
	header, events, err := wcprof.ReadDump(&buf)
	require.NoError(t, err)
	var reads, saves []wcprof.DumpEvent
	var wait *wcprof.DumpEvent
	for i, ev := range events {
		switch {
		case ev.Type == "op" && header.Strings[ev.ClassID] == "test.read":
			reads = append(reads, ev)
		case ev.Type == "op" && header.Strings[ev.ClassID] == "dagql.persist.snapshot":
			saves = append(saves, ev)
		case ev.Type == "wait" && ev.ParentID == waiter.ID() && header.Strings[ev.IdentID] == egraphLockIdent:
			wait = &events[i]
		}
	}
	require.Len(t, reads, 1)
	require.NotNil(t, wait, "the writer's wait is recorded")
	require.Equal(t, wcprof.HolderReaders, wait.HolderID, "the writer waited behind readers")
	require.LessOrEqual(t, reads[0].StartNS, wait.StartNS, "the reader's step began before the wait")
	require.GreaterOrEqual(t, reads[0].EndNS, wait.StartNS, "and spans its start")
	require.Len(t, saves, 1, "a save's snapshot reads as a step of its own")
}

// graphLockHolds reads the holds of the graph lock out of rec's dump, with
// each hold's kind of work and the function names of its stack, innermost
// first, and the ops and strings of the dump to look up its taker.
func graphLockHolds(t *testing.T, rec *wcprof.Recorder) (holds []graphLockHold, ops map[uint64]wcprof.DumpEvent, strs []string) {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, rec.WriteDump(&buf, false))
	header, events, err := wcprof.ReadDump(&buf)
	require.NoError(t, err)
	ops = map[uint64]wcprof.DumpEvent{}
	for _, ev := range events {
		switch ev.Type {
		case "op":
			ops[ev.OpID] = ev
		case wcprof.DumpTypeHold:
			holds = append(holds, graphLockHold{
				event: ev,
				kind:  header.Strings[ev.ClassID],
				stack: strings.Split(header.Strings[ev.MetaID], " < "),
			})
		}
	}
	return holds, ops, header.Strings
}

// holdTakers maps each hold of a lock for writing that rec recorded, by the
// ID a wait names it by, to the op of the context that took the lock.
func holdTakers(t *testing.T, rec *wcprof.Recorder) map[uint64]uint64 {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, rec.WriteDump(&buf, false))
	_, events, err := wcprof.ReadDump(&buf)
	require.NoError(t, err)
	takers := map[uint64]uint64{}
	for _, ev := range events {
		if ev.Type == wcprof.DumpTypeHold {
			takers[ev.OpID] = ev.ParentID
		}
	}
	return takers
}

// graphLockHold is one hold of the graph lock as a dump records it.
type graphLockHold struct {
	event wcprof.DumpEvent
	kind  string
	stack []string
}

// TestGraphLockHoldsStartAtTheCodeThatAskedForThem: the cache's helpers that
// take the graph lock for a kind of work leave themselves out of the hold's
// stack, so a hold names the code that asked for the lock and the kind of
// work it asked as, whichever helper it went through.
func TestGraphLockHoldsStartAtTheCodeThatAskedForThem(t *testing.T) {
	rec := wcprof.NewRecorder(1 << 16)
	t.Cleanup(wcprof.SetActiveForTest(rec, true))
	ctx := cacheTestContext(context.Background())
	c, err := NewCache(ctx, filepath.Join(t.TempDir(), "cache.db"), nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.CloseDiscardingPersistence()) })

	for _, take := range []func(){
		func() { c.lockGraphFor(ctx, workPublication) },
		func() { c.lockGraphForCtx(ctx, workPart) },
		func() { c.lookupLockGraph(ctx) },
	} {
		take()
		c.egraphMu.Unlock()
	}

	holds, _, strs := graphLockHolds(t, rec)
	const test = "dagql.TestGraphLockHoldsStartAtTheCodeThatAskedForThem.func"
	var kinds []string
	for _, h := range holds {
		require.NotContains(t, []string{
			"dagql.(*Cache).lockGraphFor", "dagql.(*Cache).lockGraphForCtx",
			"dagql.(*Cache).lockGraphSkipping", "dagql.(*Cache).lookupLockGraph",
		}, h.stack[0], "a %s hold's stack starts in the helper that took the lock: %v", h.kind, h.stack)
		if strings.HasPrefix(h.stack[0], test) {
			kinds = append(kinds, h.kind)
			require.Equal(t, egraphLockIdent, strs[h.event.IdentID])
		}
	}
	require.ElementsMatch(t, []string{"publication", "part", "lookup"}, kinds)
}

// TestPublicationHoldNamesThePublishingCall: a call's publication of its
// result holds the graph lock as a step of its own, under the call that
// published, so a wait behind the hold names the hold, its taker (the
// publication step), and through it the call whose result was published.
func TestPublicationHoldNamesThePublishingCall(t *testing.T) {
	rec := wcprof.NewRecorder(1 << 16)
	t.Cleanup(wcprof.SetActiveForTest(rec, true))
	ctx := cacheTestContext(context.Background())
	c, err := NewCache(ctx, filepath.Join(t.TempDir(), "cache.db"), nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.CloseDiscardingPersistence()) })

	frame := cacheTestIntCall("published-by-this-call")
	_, err = c.GetOrInitCall(ctx, "publication-hold", noopTypeResolver{}, &CallRequest{ResultCall: frame, IsPersistable: true}, ValueFunc(cacheTestIntResult(frame, 1)))
	require.NoError(t, err)

	holds, ops, strs := graphLockHolds(t, rec)
	published := 0
	for _, h := range holds {
		if h.kind != "publication" || !slices.ContainsFunc(h.stack, func(f string) bool { return strings.HasPrefix(f, "dagql.(*Cache).initCompletedResult") }) {
			continue
		}
		published++
		taker, ok := ops[h.event.ParentID]
		require.True(t, ok, "the hold's taker %d is an op in the dump (stack %v)", h.event.ParentID, h.stack)
		require.Equal(t, "dagql.publishResult", strs[taker.ClassID])
		call, ok := ops[taker.ParentID]
		require.True(t, ok, "the publication step's call %d is an op in the dump", taker.ParentID)
		require.Equal(t, "Query.published-by-this-call", strs[call.ClassID])
	}
	require.NotZero(t, published, "the publication took the graph lock under a hold that names it (holds: %+v)", holds)
}
