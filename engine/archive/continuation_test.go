package archive

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const (
	testContinuation      = "continuation-hash"
	testOtherContinuation = "other-continuation-hash"
)

// A later session of the same CLI (same continuation hash) continues the
// trace's archive once its session has ended, sealed or not: the archive is
// continued in its store, keeping its start time and title. A session that
// records into another store (one that fell back to a fresh store when it
// connected) is refused, so the archive's store is never left to store GC.
func TestManagerContinuesEndedArchive(t *testing.T) {
	for _, end := range []string{"closed", "interrupted", "incomplete"} {
		t.Run(end, func(t *testing.T) {
			root := t.TempDir()
			start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
			now := start
			config := Config{Root: root, TTL: time.Hour, Now: func() time.Time { return now }}
			manager, err := NewManager(config)
			if err != nil {
				t.Fatal(err)
			}
			first, err := manager.RegisterContinuable(testTraceA, "first", testContinuation)
			if err != nil {
				t.Fatal(err)
			}
			if first.ContinuationHash != testContinuation {
				t.Fatalf("registered = %+v, want the continuation hash recorded", first)
			}
			if err := manager.SetTitle(testTraceA, "parked session"); err != nil {
				t.Fatal(err)
			}
			now = now.Add(time.Minute)
			manager = endTestArchiveSession(t, manager, config, end, first, now)

			now = now.Add(time.Minute)
			if _, err := manager.RegisterContinuable(testTraceA, "second", testContinuation); !errors.Is(err, ErrContinuationStoreMismatch) {
				t.Fatalf("continuation of a %s archive into another store: %v, want ErrContinuationStoreMismatch", end, err)
			}
			if unchanged, err := manager.Manifest(testTraceA); err != nil || string(unchanged.State) != end || unchanged.MainClientID != "first" {
				t.Fatalf("archive after a refused continuation = %+v, %v; want it as it ended", unchanged, err)
			}
			if keep := manager.KeepSet(); !keep["first"] || keep["second"] {
				t.Fatalf("keep set = %v, want the archive's store after a refused continuation", keep)
			}

			continued, err := manager.RegisterContinuable(testTraceA, "first", testContinuation)
			if err != nil {
				t.Fatalf("continuation of a %s archive: %v", end, err)
			}
			checkContinuedTestArchive(t, manager, continued, start, now)

			// Persisted: a restarted engine recovers the continuing archive,
			// hash included, and a third session can continue it again.
			checkTestArchiveContinuesAfterRestart(t, config, start)
		})
	}
}

// endTestArchiveSession ends the session of the archive of testTraceA as
// end says, checks it ended so, and returns the manager to go on with.
func endTestArchiveSession(t *testing.T, manager *Manager, config Config, end string, first Manifest, now time.Time) *Manager {
	t.Helper()
	switch end {
	case "closed":
		if err := manager.BeginFinalizing(testTraceA); err != nil {
			t.Fatal(err)
		}
		if _, err := manager.Finalize(testTraceA, FinalizeInput{
			SealAt: now, StoreSizeBytes: 1, BootstrapBytes: testBootstrap(t, first, HighWater{}, now, 0),
		}); err != nil {
			t.Fatal(err)
		}
	case "interrupted":
		// The engine stopped under the session; the hash survives the
		// restart with the manifest.
		var err error
		manager, err = NewManager(config)
		if err != nil {
			t.Fatal(err)
		}
	case "incomplete":
		if err := manager.MarkIncomplete(testTraceA, errors.New("drain failed")); err != nil {
			t.Fatal(err)
		}
	}
	ended, err := manager.Manifest(testTraceA)
	if err != nil {
		t.Fatal(err)
	}
	if string(ended.State) != end || ended.ContinuationHash != testContinuation {
		t.Fatalf("ended archive = %+v", ended)
	}
	return manager
}

// checkContinuedTestArchive checks that a second session continued the
// archive of testTraceA in its store, "first", at now.
func checkContinuedTestArchive(t *testing.T, manager *Manager, continued Manifest, start, now time.Time) {
	t.Helper()
	if continued.MainClientID != "first" || continued.State != StateActive || continued.TelemetryOnly ||
		continued.ContinuationHash != testContinuation || continued.Bootstrap.File != "" || continued.ClosedAt != nil ||
		continued.SegmentCount() != 2 {
		t.Fatalf("continued = %+v", continued)
	}
	if !continued.StartedAt.Equal(start) || continued.Title != "parked session" {
		t.Fatalf("continued = %+v, want the original start and title", continued)
	}
	if !continued.ExpiresAt.Equal(now.Add(time.Hour)) {
		t.Fatalf("expires = %s, want a fresh TTL", continued.ExpiresAt)
	}
	if _, err := os.Stat(manager.BootstrapPath(testTraceA)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("superseded bootstrap remains: %v", err)
	}
	if keep := manager.KeepSet(); !keep["first"] || len(keep) != 1 {
		t.Fatalf("keep set = %v, want the archive's store only", keep)
	}
	if manifest, err := manager.Manifest(testTraceA); err != nil || manifest.MainClientID != "first" {
		t.Fatalf("lookup = %+v, %v", manifest, err)
	}
}

// checkTestArchiveContinuesAfterRestart checks that a restarted engine
// recovers the second session's continuing archive of testTraceA, hash
// included, and that a third session of the same CLI, and only of it, can
// continue it again.
func checkTestArchiveContinuesAfterRestart(t *testing.T, config Config, start time.Time) {
	t.Helper()
	restarted, err := NewManager(config)
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := restarted.Manifest(testTraceA)
	if err != nil {
		t.Fatal(err)
	}
	if recovered.MainClientID != "first" || recovered.State != StateInterrupted ||
		recovered.ContinuationHash != testContinuation || !recovered.StartedAt.Equal(start) || recovered.Title != "parked session" {
		t.Fatalf("recovered = %+v", recovered)
	}
	if _, err := restarted.RegisterContinuable(testTraceA, "first", testOtherContinuation); err == nil {
		t.Fatal("another CLI's token continued the archive")
	}
	third, err := restarted.RegisterContinuable(testTraceA, "first", testContinuation)
	if err != nil {
		t.Fatalf("continuation after restart: %v", err)
	}
	if third.MainClientID != "first" || !third.StartedAt.Equal(start) || third.SegmentCount() != 3 {
		t.Fatalf("third = %+v", third)
	}
}

// A later session that records into the archive's own store continues the
// archive in place: it keeps its store, gains a segment, and keeps the start
// time and title. Every segment survives a restart and further continuations,
// and a manifest written before segments were counted still loads as one.
func TestManagerContinuesIntoItsStore(t *testing.T) {
	root := t.TempDir()
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	now := start
	config := Config{Root: root, TTL: time.Hour, Now: func() time.Time { return now }}
	manager, err := NewManager(config)
	if err != nil {
		t.Fatal(err)
	}
	seal := func(m *Manager) Manifest {
		t.Helper()
		current, err := m.Manifest(testTraceA)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.BeginFinalizing(testTraceA); err != nil {
			t.Fatal(err)
		}
		closed, err := m.Finalize(testTraceA, FinalizeInput{SealAt: now, StoreSizeBytes: 10, BootstrapBytes: testBootstrap(t, current, HighWater{}, now, 0)})
		if err != nil {
			t.Fatal(err)
		}
		return closed
	}
	first, err := manager.RegisterContinuable(testTraceA, "first", testContinuation)
	if err != nil {
		t.Fatal(err)
	}
	if first.SegmentCount() != 1 || first.Segments != 0 {
		t.Fatalf("first = %+v, want one implicit segment", first)
	}
	if err := manager.SetTitle(testTraceA, "parked session"); err != nil {
		t.Fatal(err)
	}
	seal(manager)

	now = now.Add(time.Minute)
	continued, err := manager.RegisterContinuable(testTraceA, "first", testContinuation)
	if err != nil {
		t.Fatal(err)
	}
	if continued.MainClientID != "first" || continued.Segments != 2 || continued.State != StateActive ||
		!continued.StartedAt.Equal(start) || continued.Title != "parked session" || continued.Bootstrap.File != "" {
		t.Fatalf("continued = %+v", continued)
	}
	if keep := manager.KeepSet(); !keep["first"] || len(keep) != 1 {
		t.Fatalf("keep set = %v, want the shared store", keep)
	}
	resealed := seal(manager)
	if resealed.Segments != 2 || resealed.MainClientID != "first" {
		t.Fatalf("resealed = %+v", resealed)
	}

	restarted, err := NewManager(config)
	if err != nil {
		t.Fatal(err)
	}
	if recovered, err := restarted.Manifest(testTraceA); err != nil || recovered.Segments != 2 || recovered.State != StateClosed {
		t.Fatalf("recovered = %+v, %v", recovered, err)
	}
	third, err := restarted.RegisterContinuable(testTraceA, "first", testContinuation)
	if err != nil || third.Segments != 3 {
		t.Fatalf("third = %+v, %v", third, err)
	}
}

// AwaitContinuable finds the archive a reconnecting session continues,
// waiting while the session it continues still archives, and nothing for
// any other session.
func TestManagerAwaitContinuable(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	manager, err := NewManager(Config{Root: t.TempDir(), Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := manager.AwaitContinuable(t.Context(), testTraceA, testContinuation); ok || err != nil {
		t.Fatalf("no archive: ok=%t err=%v", ok, err)
	}
	registered, err := manager.RegisterContinuable(testTraceA, "first", testContinuation)
	if err != nil {
		t.Fatal(err)
	}
	for _, hash := range []string{"", testOtherContinuation} {
		if _, ok, err := manager.AwaitContinuable(t.Context(), testTraceA, hash); ok || err != nil {
			t.Fatalf("hash %q: ok=%t err=%v", hash, ok, err)
		}
	}
	// Active: the wait ends with its context.
	short, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, ok, err := manager.AwaitContinuable(short, testTraceA, testContinuation); ok || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("active: ok=%t err=%v", ok, err)
	}
	// Finalizing, then sealed: the wait ends with the seal.
	if err := manager.BeginFinalizing(testTraceA); err != nil {
		t.Fatal(err)
	}
	type awaited struct {
		manifest Manifest
		ok       bool
		err      error
	}
	result := make(chan awaited, 1)
	go func() {
		manifest, ok, err := manager.AwaitContinuable(t.Context(), testTraceA, testContinuation)
		result <- awaited{manifest, ok, err}
	}()
	select {
	case got := <-result:
		t.Fatalf("returned while finalizing: %+v", got)
	case <-time.After(20 * time.Millisecond):
	}
	if _, err := manager.Finalize(testTraceA, FinalizeInput{SealAt: now, BootstrapBytes: testBootstrap(t, registered, HighWater{}, now, 0)}); err != nil {
		t.Fatal(err)
	}
	got := <-result
	if !got.ok || got.err != nil || got.manifest.MainClientID != "first" || got.manifest.State != StateClosed {
		t.Fatalf("sealed: %+v", got)
	}
	// A telemetry-only archive is never continued.
	sealArchive(t, manager, testTraceC, "plain", true, now, 1)
	if _, ok, err := manager.AwaitContinuable(t.Context(), testTraceC, testContinuation); ok || err != nil {
		t.Fatalf("telemetry-only: ok=%t err=%v", ok, err)
	}
}

// GC that chose an ended archive spares it once a later session continued
// it into its store, though the store and start time are unchanged: the
// continuing session holds the store open, and the manifest it continued is
// no longer the one GC chose.
func TestManagerGCSparesArchiveContinuedIntoItsStore(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	var manager *Manager
	var registerErr error
	removeCalls := 0
	manager, err := NewManager(Config{
		Root: t.TempDir(), TTL: time.Hour, Now: func() time.Time { return now },
		RemoveStore: func(clientID string) (bool, error) {
			removeCalls++
			_, registerErr = manager.RegisterContinuable(testTraceA, "first", testContinuation)
			// Without the hold, the store would be gone; with it, the
			// archive must still not be dropped under its new session.
			return true, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	registered, err := manager.RegisterContinuable(testTraceA, "first", testContinuation)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.BeginFinalizing(testTraceA); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Finalize(testTraceA, FinalizeInput{SealAt: now, BootstrapBytes: testBootstrap(t, registered, HighWater{}, now, 0)}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Hour)
	if _, err := manager.GC(); err != nil {
		t.Fatal(err)
	}
	if registerErr != nil || removeCalls != 1 {
		t.Fatalf("register = %v, removes = %d", registerErr, removeCalls)
	}
	if manifest, err := manager.Manifest(testTraceA); err != nil || manifest.State != StateActive || manifest.Segments != 2 {
		t.Fatalf("continued archive = %+v, %v; want it kept", manifest, err)
	}
}

// Without the registering CLI's token, or while its session still owns the
// archive, a registration is refused exactly as before.
func TestManagerContinuationRefused(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	manager, err := NewManager(Config{Root: root, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	refusedAs := func(t *testing.T, traceID, clientID, hash string, state State) {
		t.Helper()
		_, err := manager.RegisterContinuable(traceID, clientID, hash)
		var failure *Failure
		if !errors.As(err, &failure) || failure.Kind != FailureState || failure.State != state {
			t.Fatalf("registration = %v, want refused as %s", err, state)
		}
	}

	// Active, then finalizing: the session still owns its archive, even
	// against its own CLI.
	registered, err := manager.RegisterContinuable(testTraceA, "first", testContinuation)
	if err != nil {
		t.Fatal(err)
	}
	refusedAs(t, testTraceA, "second", testContinuation, StateActive)
	if err := manager.BeginFinalizing(testTraceA); err != nil {
		t.Fatal(err)
	}
	refusedAs(t, testTraceA, "second", testContinuation, StateFinalizing)
	if _, err := manager.Finalize(testTraceA, FinalizeInput{
		SealAt: now, BootstrapBytes: testBootstrap(t, registered, HighWater{}, now, 0),
	}); err != nil {
		t.Fatal(err)
	}

	// Ended: only the same token continues it.
	refusedAs(t, testTraceA, "nested", testOtherContinuation, StateClosed)
	refusedAs(t, testTraceA, "nested", "", StateClosed)
	if _, err := manager.Register(testTraceA, "nested"); err == nil {
		t.Fatal("registration without a token continued the archive")
	}
	if _, err := manager.RegisterTelemetryOnly(testTraceA, "plain", now.Add(-time.Hour)); err == nil {
		t.Fatal("telemetry-only registration displaced an agent archive")
	}
	if manifest, err := manager.Manifest(testTraceA); err != nil || manifest.MainClientID != "first" || manifest.State != StateClosed {
		t.Fatalf("archive = %+v, %v; want it untouched", manifest, err)
	}
	if _, err := os.Stat(manager.BootstrapPath(testTraceA)); err != nil {
		t.Fatalf("refused registrations removed the bootstrap: %v", err)
	}

	// An archive registered without a token is never continued.
	sealArchive(t, manager, testTraceB, "tokenless", false, now, 1)
	refusedAs(t, testTraceB, "second", testContinuation, StateClosed)

	// A telemetry-only archive is superseded by any agent session, as before,
	// but is not a continuation: the new archive starts afresh.
	sealArchive(t, manager, testTraceC, "plain", true, now.Add(-time.Hour), 1)
	agent, err := manager.RegisterContinuable(testTraceC, "agent", testContinuation)
	if err != nil {
		t.Fatal(err)
	}
	if !agent.StartedAt.Equal(now) || agent.TelemetryOnly || agent.ContinuationHash != testContinuation {
		t.Fatalf("agent archive over telemetry-only = %+v", agent)
	}
}

// GC that chose an ended archive before a later session continued it must not
// delete the continuing archive, though it kept the start time. (A session
// continues an archive in its store, which the engine holds open from when the
// session connects, so a real store removal would have spared the store too.)
func TestManagerGCSparesContinuingArchive(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	var manager *Manager
	var registerErr error
	var removed []string
	manager, err := NewManager(Config{
		Root: root, TTL: time.Hour, Now: func() time.Time { return now },
		RemoveStore: func(clientID string) (bool, error) {
			removed = append(removed, clientID)
			if clientID == "first" {
				_, registerErr = manager.RegisterContinuable(testTraceA, "first", testContinuation)
			}
			return true, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	registered, err := manager.RegisterContinuable(testTraceA, "first", testContinuation)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.BeginFinalizing(testTraceA); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Finalize(testTraceA, FinalizeInput{
		SealAt: now, BootstrapBytes: testBootstrap(t, registered, HighWater{}, now, 0),
	}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Hour)
	if _, err := manager.GC(); err != nil {
		t.Fatal(err)
	}
	if registerErr != nil {
		t.Fatal(registerErr)
	}
	if len(removed) != 1 || removed[0] != "first" {
		t.Fatalf("removed = %v, want the store GC chose only", removed)
	}
	if manifest, err := manager.Manifest(testTraceA); err != nil || manifest.MainClientID != "first" || manifest.SegmentCount() != 2 ||
		manifest.State != StateActive || !manifest.StartedAt.Equal(registered.StartedAt) {
		t.Fatalf("continuing archive = %+v, %v; want it kept", manifest, err)
	}
	if _, err := os.Stat(filepath.Join(root, testTraceA+".json")); err != nil {
		t.Fatalf("continuing manifest removed: %v", err)
	}
}
