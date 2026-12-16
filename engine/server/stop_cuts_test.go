package server

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/cachevolumedir"
	"github.com/dagger/dagger/engine/remotecache"
	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/dagger/dagger/engine/telemetryattrs"
)

// cutsEnv is a remote cache adapter on a real cache, with a volume saver, on a
// server that emits its engine events.
type cutsEnv struct {
	*saverEnv
	cache    *dagql.Cache
	srv      *Server
	exporter *engineEventTestExporter
}

func newCutsEnv(t *testing.T) *cutsEnv {
	t.Helper()
	cache := openEngineEventTestCache(t, "")
	// The cache closes after the adapter, whose cleanup is registered later.
	t.Cleanup(func() { _ = cache.CloseDiscardingPersistence() })
	srv, exporter := engineEventTestServer(cache)
	t.Cleanup(func() { _ = srv.engineEvents.Close(context.Background()) })
	srv.startEngineEvents()
	adapter := newTestRemoteCacheAdapter(t, cache)
	srv.remoteCacheAdapter = adapter
	store, err := cachevolumedir.Open(t.TempDir(), cachevolumedir.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	adapter.saver = newVolumeSaver(ctx, store, "linux/amd64", adapter)
	return &cutsEnv{
		saverEnv: &saverEnv{store: store, adapter: adapter, saver: adapter.saver, ctx: ctx, cancel: cancel},
		cache:    cache,
		srv:      srv,
		exporter: exporter,
	}
}

// holdExport starts an export the service asked for, and holds it in progress
// until end closes or its context ends, which a regression that fails to cancel
// it still does, after boundedContext. It returns once the export is in
// progress, with the export's result to come.
func (e *cutsEnv) holdExport(t *testing.T, end <-chan struct{}) <-chan error {
	t.Helper()
	ctx := boundedContext(t)
	started, exported := make(chan struct{}), make(chan error, 1)
	go func() {
		exported <- e.adapter.Export(ctx, protocol.Export{Roots: []uint64{goneNumber}}, nil, func(ctx context.Context, _ remotecache.Export) error {
			close(started)
			select {
			case <-end:
				return nil
			case <-ctx.Done():
				return context.Cause(ctx)
			}
		})
	}()
	within(t, started)
	return exported
}

// startCopy ends a session that mounted the volume for writing, which starts
// the save of the volume's copy.
func (e *cutsEnv) startCopy(t *testing.T, session string, ident cachevolumedir.Identity) {
	t.Helper()
	e.mount(t, session, ident, manyFiles(session, 3))
	e.saver.sessionEnded(session, "claim-"+session)
}

// receive bounds a wait for the result of an operation, so that a regression
// that leaves it running fails the test instead of hanging the package.
func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting")
		panic("unreachable")
	}
}

// stopEvent closes the adapter and the cache as the engine's stop does, and
// returns the engine.stop event the server emits, decoded and as its JSON
// members.
func (e *cutsEnv) stopEvent(t *testing.T) (telemetryattrs.EngineStopEvent, map[string]json.RawMessage) {
	t.Helper()
	ctx := boundedContext(t)
	e.adapter.close(errServerShuttingDown)
	require.NoError(t, e.cache.Close(ctx))
	e.srv.stopEngineEvents(ctx, true)
	return decodeStopEvent(t, e.exporter)
}

func decodeStopEvent(t *testing.T, exporter *engineEventTestExporter) (telemetryattrs.EngineStopEvent, map[string]json.RawMessage) {
	t.Helper()
	events := exporter.events(t)
	stop := events[len(events)-1]
	require.Equal(t, telemetryattrs.EngineEventStop, stop.kind)
	var members map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(stop.body, &members))
	return decodeEngineEvent[telemetryattrs.EngineStopEvent](t, stop), members
}

// The exportPause counts each export and each volume copy the engine gives up
// while it is in progress, once, whichever of the engine's two give-up points
// comes first and however often they come. Work that ends on its own, and work
// refused after the engine gave up, is not counted.
func TestExportPauseCountsEachCutOnce(t *testing.T) {
	t.Parallel()
	var p exportPause
	_, endsOnItsOwn, ok := p.begin(context.Background(), opExport)
	require.True(t, ok)
	endsOnItsOwn.release()
	_, copyEndsOnItsOwn, ok := p.begin(context.Background(), opVolumeCopy)
	require.True(t, ok)
	copyEndsOnItsOwn.release()
	require.Zero(t, p.stopCuts(), "work that ended is not cut")

	_, releaseExport, ok := p.begin(context.Background(), opExport)
	require.True(t, ok)
	_, releaseOtherExport, ok := p.begin(context.Background(), opExport)
	require.True(t, ok)
	_, releaseCopy, ok := p.begin(context.Background(), opVolumeCopy)
	require.True(t, ok)

	p.pause()
	require.Equal(t, telemetryattrs.EngineStopCuts{Exports: 2, VolumeCopies: 1}, p.stopCuts())
	p.giveUp()
	p.pause()
	require.Equal(t, telemetryattrs.EngineStopCuts{Exports: 2, VolumeCopies: 1}, p.stopCuts(), "given up again, they are not counted again")

	_, _, ok = p.begin(context.Background(), opExport)
	require.False(t, ok)
	require.Equal(t, telemetryattrs.EngineStopCuts{Exports: 2, VolumeCopies: 1}, p.stopCuts(), "an export refused after the engine gave up never began")

	releaseExport.release()
	releaseOtherExport.release()
	releaseCopy.release()
	p.giveUp()
	require.Equal(t, telemetryattrs.EngineStopCuts{Exports: 2, VolumeCopies: 1}, p.stopCuts(), "work that ended is not counted when the stop gives up later")

	// A later session resumes the engine, and the work it then gives up
	// counts too.
	p.resume()
	_, releaseLater, ok := p.begin(context.Background(), opExport)
	require.True(t, ok)
	defer releaseLater.release()
	p.giveUp()
	require.Equal(t, telemetryattrs.EngineStopCuts{Exports: 3, VolumeCopies: 1}, p.stopCuts())
}

// An operation whose transfer to the service ended is not counted when the
// engine gives up, at either give-up point, though the operation is still in
// progress while it cleans up. One given up before its transfer ended stays
// counted.
func TestExportPauseDoesNotCountWhatReachedTheService(t *testing.T) {
	t.Parallel()
	var p exportPause
	_, uploaded, ok := p.begin(context.Background(), opExport)
	require.True(t, ok)
	_, saved, ok := p.begin(context.Background(), opVolumeCopy)
	require.True(t, ok)
	_, cutFirst, ok := p.begin(context.Background(), opExport)
	require.True(t, ok)
	uploaded.transferEnded()
	saved.transferEnded()

	p.giveUp()
	require.Equal(t, telemetryattrs.EngineStopCuts{Exports: 1}, p.stopCuts(), "only the export still transferring")
	cutFirst.transferEnded()
	p.pause()
	require.Equal(t, telemetryattrs.EngineStopCuts{Exports: 1}, p.stopCuts(), "the bound counts none of them again, and the transfer's end uncounts none")
	for _, op := range []*pausedOp{uploaded, saved, cutFirst} {
		op.release()
	}
}

// An export that finished its upload and a copy the service acknowledged are
// not cut by the engine giving up while they release what they held and write
// the copy's state: the engine.stop event counts none.
func TestEngineStopEventCountsNothingForWorkThatReachedTheService(t *testing.T) {
	t.Parallel()
	e := newCutsEnv(t)
	cleaning, proceed := make(chan opKind, 2), make(chan struct{})
	var proceedOnce sync.Once
	t.Cleanup(func() { proceedOnce.Do(func() { close(proceed) }) })
	e.adapter.paused.afterTransfer = func(kind opKind) {
		cleaning <- kind
		<-proceed
	}

	end := make(chan struct{})
	exported := e.holdExport(t, end)
	close(end)
	e.startCopy(t, "s1", cachevolumedir.Identity{Key: "go-build"})
	e.take(t).Done(nil)
	kinds := []opKind{receive(t, cleaning), receive(t, cleaning)}
	require.ElementsMatch(t, []opKind{opExport, opVolumeCopy}, kinds, "both operations are cleaning up after their transfer")
	require.Equal(t, 2, e.adapter.exports.count(), "and still in progress")

	e.adapter.paused.pause()
	e.adapter.paused.giveUp()
	proceedOnce.Do(func() { close(proceed) })
	require.NoError(t, receive(t, exported))
	e.idle(t)
	event, members := e.stopEvent(t)
	require.Zero(t, event.StopCuts)
	require.NotContains(t, members, "stopCuts")
}

// When the 20 s bound after the last session ends gives up an export, a
// volume copy waiting for a connection and a volume copy the connection took
// and has not had the service's answer to, the engine.stop event the engine
// emits at its stop counts one export and two copies.
func TestEngineStopEventCountsWhatTheBoundCutOff(t *testing.T) {
	t.Parallel()
	e := newCutsEnv(t)
	// The ledger and the adapter are wired as startRemoteCacheIntegration does.
	l := &e.srv.sessionLedger
	e.adapter.ledger = l
	l.attachRemote(e.adapter.exports.count, e.adapter.paused.pause, e.adapter.paused.resume)
	l.remote.bound = 50 * time.Millisecond
	l.sessionStarted("s1", "client-1", "claim-s1")

	exported := e.holdExport(t, nil)
	e.startCopy(t, "s1", cachevolumedir.Identity{Key: "go-build"})
	taken := e.take(t)
	e.startCopy(t, "s2", cachevolumedir.Identity{Key: "go-mod"})
	require.Equal(t, 3, e.adapter.exports.count())
	l.sessionEnded("s1", "client-1", "claim-s1", true)

	require.ErrorIs(t, receive(t, exported), errRemoteCacheTimedOut, "the bound gave the export up")
	// The connection ends the copy it took, as the bound cancels it.
	receive(t, taken.Ctx.Done())
	require.ErrorIs(t, context.Cause(taken.Ctx), errRemoteCacheTimedOut)
	taken.Done(context.Cause(taken.Ctx))
	e.idle(t)
	event, members := e.stopEvent(t)
	require.Equal(t, telemetryattrs.EngineStopCuts{Exports: 1, VolumeCopies: 2}, event.StopCuts)
	require.JSONEq(t, `{"exports": 1, "volumeCopies": 2}`, string(members["stopCuts"]))
}

// When the stop's drain gives up an export and a volume copy in progress at
// its deadline less the reserve, the engine.stop event counts one of each.
func TestRemoteCacheGracefulStopReportsTheExportAndCopyItCutOff(t *testing.T) {
	t.Parallel()
	srv := newGracefulStopServer(t, filepath.Join(t.TempDir(), "cache.db"))
	events, exporter := engineEventTestServer(srv.engineCache)
	srv.engineName, srv.engineEvents, srv.engineEventExport, srv.engineEventShutdownBudget = events.engineName, events.engineEvents, events.engineEventExport, events.engineEventShutdownBudget
	srv.startEngineEvents()
	store, err := cachevolumedir.Open(t.TempDir(), cachevolumedir.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	srv.cacheVolumeDir = store

	exported := slowExport(t, srv, nil)
	(&saverEnv{store: store}).mount(t, "s1", cachevolumedir.Identity{Key: "go-build"}, manyFiles("a", 3))
	srv.saveSessionVolumes("s1", "claim-1")
	adapter := srv.remoteCacheAdapter
	require.Equal(t, 2, adapter.exports.count())
	adapter.stopReserve = time.Second
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	require.NoError(t, srv.GracefulStop(ctx))
	require.ErrorIs(t, receive(t, exported), errServerShuttingDown)
	require.True(t, adapter.exportsCut, "the drain gave up")
	event, members := decodeStopEvent(t, exporter)
	require.Equal(t, telemetryattrs.EngineStopCuts{Exports: 1, VolumeCopies: 1}, event.StopCuts)
	require.JSONEq(t, `{"exports": 1, "volumeCopies": 1}`, string(members["stopCuts"]))
}

// Exports and copies that end on their own, with or without an error, are not
// cuts, and neither is an export refused after the bound passed: the event
// then carries no counts.
func TestEngineStopEventCountsNothingForWorkThatEnded(t *testing.T) {
	t.Parallel()
	e := newCutsEnv(t)

	end := make(chan struct{})
	exported := e.holdExport(t, end)
	close(end)
	require.NoError(t, receive(t, exported))
	failed := errors.New("the upload failed")
	require.ErrorIs(t, e.adapter.Export(t.Context(), protocol.Export{Roots: []uint64{goneNumber}}, nil, func(context.Context, remotecache.Export) error {
		return failed
	}), failed)

	e.startCopy(t, "s1", cachevolumedir.Identity{Key: "copied"})
	e.take(t).Done(nil)
	e.startCopy(t, "s2", cachevolumedir.Identity{Key: "failed"})
	e.take(t).Done(failed)
	e.idle(t)
	require.Zero(t, e.adapter.exports.count())

	// The bound passes with nothing in progress, and refuses what follows.
	e.adapter.paused.pause()
	var refused remotecache.Export
	require.NoError(t, e.adapter.Export(t.Context(), protocol.Export{Roots: []uint64{goneNumber}}, nil, func(_ context.Context, exp remotecache.Export) error {
		refused = exp
		return nil
	}))
	require.Len(t, refused.Skipped, 1)
	require.Equal(t, protocol.SkipRefused, refused.Skipped[0].Reason)

	event, members := e.stopEvent(t)
	require.Zero(t, event.StopCuts)
	require.NotContains(t, members, "stopCuts")
}

// A copy the engine did not begin because it had given up or stopped counts as
// cut. One it did not begin because the integration's connection ended does
// not: the service is gone, and the engine did not give it up. The first
// cause the adapter closed with decides, as the stop closes it, and so does
// Run's return.
func TestVolumeSaverCountsTheCopiesItDidNotBegin(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, *cutsEnv)
		cut   int
	}{
		{"the engine gave up", func(t *testing.T, e *cutsEnv) { e.adapter.paused.pause() }, 1},
		{"the stop's drain closed the exports", func(t *testing.T, e *cutsEnv) {
			require.NoError(t, e.adapter.exports.closeWhenIdle(t.Context()))
		}, 1},
		{"the engine stopped", func(t *testing.T, e *cutsEnv) { e.adapter.close(errServerShuttingDown) }, 1},
		{"the integration exited", func(t *testing.T, e *cutsEnv) { e.adapter.close(errRemoteCacheIntegrationExited) }, 0},
		{"the integration exited, then the engine stopped", func(t *testing.T, e *cutsEnv) {
			e.adapter.close(errRemoteCacheIntegrationExited)
			e.adapter.close(errServerShuttingDown)
		}, 0},
		{"the engine stopped, then the integration exited", func(t *testing.T, e *cutsEnv) {
			e.adapter.close(errServerShuttingDown)
			e.adapter.close(errRemoteCacheIntegrationExited)
		}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newCutsEnv(t)
			tc.setup(t, e)
			e.mount(t, "s1", cachevolumedir.Identity{Key: "go-build"}, manyFiles("a", 3))
			e.saver.sessionEnded("s1", "claim-1")
			require.Zero(t, e.adapter.exports.count(), "no save began")
			require.Equal(t, telemetryattrs.EngineStopCuts{VolumeCopies: tc.cut}, e.adapter.paused.stopCuts())
		})
	}
}
