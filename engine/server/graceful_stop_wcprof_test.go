package server

import (
	"compress/gzip"
	"context"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/engine/wcprof"
)

// recordGlobally turns on engine-global recording for the test.
func recordGlobally(t *testing.T) {
	t.Helper()
	wcprof.EnableGlobal()
	t.Cleanup(wcprof.DisableGlobal)
}

// flushStopDumpAtCleanup has the test wait, before its directories go, for
// the stop dump writes the server asked for.
func flushStopDumpAtCleanup(t *testing.T, srv *Server) {
	t.Helper()
	t.Cleanup(func() { _ = wcprof.FlushStopDump(wcprof.StopDumpPath(srv.backend.rootDir)) })
}

// readStopDump reads the server's stop dump, once the writes asked for so
// far are on disk.
func readStopDump(t *testing.T, srv *Server) (*wcprof.DumpHeader, []wcprof.DumpEvent) {
	t.Helper()
	require.NoError(t, wcprof.FlushStopDump(wcprof.StopDumpPath(srv.backend.rootDir)))
	f, err := os.Open(wcprof.StopDumpPath(srv.backend.rootDir))
	require.NoError(t, err)
	defer f.Close()
	zr, err := gzip.NewReader(f)
	require.NoError(t, err)
	h, evs, err := wcprof.ReadDump(zr)
	require.NoError(t, err)
	return h, evs
}

// stopDump reads the server's stop dump: the names of its ended ops and of
// its open ones.
func stopDump(t *testing.T, srv *Server) (ended, open map[string]bool) {
	t.Helper()
	h, evs := readStopDump(t, srv)
	ended, open = map[string]bool{}, map[string]bool{}
	for _, oo := range h.OpenOps {
		open[h.Strings[oo.ClassID]] = true
	}
	for _, ev := range evs {
		if ev.Type == "op" {
			ended[h.Strings[ev.ClassID]] = true
		}
	}
	return ended, open
}

func TestGracefulStopRecordsItsPhases(t *testing.T) {
	// each stop phase is an op, and the stop dump written at the end holds
	// them all, ended
	recordGlobally(t)
	srv := newGracefulStopServer(t, filepath.Join(t.TempDir(), "cache.db"))
	flushStopDumpAtCleanup(t, srv)
	require.NoError(t, srv.GracefulStop(boundedContext(t)))
	ended, _ := stopDump(t, srv)
	for _, class := range []string{"engine.stop", "engine.stop.stop remote cache integration", "engine.stop.wait for garbage collection", "engine.stop.remove sessions", "engine.stop.close metadata DBs"} {
		require.True(t, ended[class], "stop dump lacks %q; has %v", class, ended)
	}
	// within this stop (the recorder outlives each test, so earlier stops'
	// ops are there too): its phases are under it
	h, evs := readStopDump(t, srv)
	var stop *wcprof.DumpEvent
	for i, ev := range evs {
		if ev.Type == "op" && h.Strings[ev.ClassID] == "engine.stop" && (stop == nil || ev.StartNS > stop.StartNS) {
			stop = &evs[i]
		}
	}
	require.NotNil(t, stop)
	var phase uint64
	for _, ev := range evs {
		if ev.Type == "op" && h.Strings[ev.ClassID] == "engine.stop.remove sessions" && ev.StartNS >= stop.StartNS {
			require.Equal(t, stop.OpID, ev.ParentID, "the phase isn't under its stop")
			phase = ev.OpID
		}
	}
	require.NotZero(t, phase, "this stop has no remove-sessions phase")
}

func TestGracefulStopRecordsWhetherTheExportsWereCut(t *testing.T) {
	// the export drain's phase ends ok when the exports finished, and
	// canceled when the drain cut them at its deadline
	recordGlobally(t)
	drainOutcome := func(t *testing.T, cut bool) string {
		t.Helper()
		srv := newGracefulStopServer(t, filepath.Join(t.TempDir(), "cache.db"))
		flushStopDumpAtCleanup(t, srv)
		release := make(chan struct{})
		if !cut {
			close(release)
		}
		exported := slowExport(t, srv, release)
		// the drain gets a second; the later phases keep the engine's reserve,
		// which they may need under load
		ctx, cancel := context.WithTimeout(context.Background(), time.Second+remoteCacheStopReserve)
		defer cancel()
		require.NoError(t, srv.GracefulStop(ctx))
		<-exported
		// the phase of this stop: the latest one
		h, evs := readStopDump(t, srv)
		var phase *wcprof.DumpEvent
		for i, ev := range evs {
			if ev.Type == "op" && h.Strings[ev.ClassID] == "engine.stop.stop remote cache integration" && (phase == nil || ev.StartNS > phase.StartNS) {
				phase = &evs[i]
			}
		}
		require.NotNil(t, phase, "the stop dump has no export drain phase")
		return phase.Outcome
	}
	require.Equal(t, "ok", drainOutcome(t, false), "the exports finished")
	require.Equal(t, "canceled", drainOutcome(t, true), "the drain cut the export at its deadline")
}

func TestGracefulStopDoesNotWaitForItsDump(t *testing.T) {
	// with a recorder holding enough events that one stop dump write takes
	// a while, as a test-base engine's does (about 1.6 s for 1.1M events),
	// the stop doesn't wait for its dump: each phase asks for a rewrite and
	// goes on, instead of waiting for two writes
	recordGlobally(t)
	ctx := context.Background()
	for range 200_000 {
		_, op := wcprof.BeginOp(ctx, wcprof.OpKindInternal, "test.filler", wcprof.OpOpts{})
		op.End(wcprof.OutcomeOK)
	}
	// drop the filler, so later tests' dumps stay small
	t.Cleanup(func() { _ = wcprof.Active().WriteDump(io.Discard, true) })
	start := time.Now()
	require.NoError(t, wcprof.WriteDumpFile(filepath.Join(t.TempDir(), "probe.ndjson.gz")))
	oneWrite := time.Since(start)

	srv := newGracefulStopServer(t, filepath.Join(t.TempDir(), "cache.db"))
	flushStopDumpAtCleanup(t, srv)
	start = time.Now()
	require.NoError(t, srv.GracefulStop(boundedContext(t)))
	took := time.Since(start)
	require.Less(t, took, 3*oneWrite, "the stop took %s, waiting for its dump writes of %s each", took, oneWrite)
	ended, _ := stopDump(t, srv)
	require.True(t, ended["engine.stop"], "the flushed stop dump lacks the ended stop")
}

func TestGracefulStopWritesNoDumpWhenNotRecording(t *testing.T) {
	// an engine that recorded once and then stopped recording writes no stop
	// dump
	recordGlobally(t)
	wcprof.DisableGlobal()
	srv := newGracefulStopServer(t, filepath.Join(t.TempDir(), "cache.db"))
	flushStopDumpAtCleanup(t, srv)
	require.NoError(t, srv.GracefulStop(boundedContext(t)))
	_, err := os.Stat(wcprof.StopDumpPath(srv.backend.rootDir))
	require.True(t, os.IsNotExist(err), "stat = %v, want no stop dump", err)
}

func TestGracefulStopDumpShowsAHungPhase(t *testing.T) {
	// a phase that hangs, as one does until CI's SIGKILL, is already in the
	// stop dump as an open op, written when the phase began
	recordGlobally(t)
	srv := newGracefulStopServer(t, filepath.Join(t.TempDir(), "cache.db"))
	flushStopDumpAtCleanup(t, srv)
	release := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	require.NoError(t, srv.startRemoteCacheIntegration(&RemoteCacheIntegrationConfig{Run: func(ctx context.Context, _ *RemoteCacheAdapter) error {
		<-ctx.Done()
		<-release // ignores cancellation
		return nil
	}}))
	stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		_ = srv.GracefulStop(stopCtx)
	}()
	require.Eventually(t, func() bool {
		if _, err := os.Stat(wcprof.StopDumpPath(srv.backend.rootDir)); err != nil {
			return false
		}
		_, open := stopDump(t, srv)
		return open["engine.stop.stop remote cache integration"]
	}, 10*time.Second, 20*time.Millisecond, "the hung phase never showed as an open op in the stop dump")
	// let the stop finish on its own: cancelling it would return
	// GracefulStop while its last phase still writes into the test's
	// directory
	releaseOnce.Do(func() { close(release) })
	<-stopped
}
