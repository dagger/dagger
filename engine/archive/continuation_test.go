package archive

import (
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
// superseded, keeping its start time and title.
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
				// The engine stopped under the session; the hash survives
				// the restart with the manifest.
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

			now = now.Add(time.Minute)
			continued, err := manager.RegisterContinuable(testTraceA, "second", testContinuation)
			if err != nil {
				t.Fatalf("continuation of a %s archive: %v", end, err)
			}
			if continued.MainClientID != "second" || continued.State != StateActive || continued.TelemetryOnly ||
				continued.ContinuationHash != testContinuation || continued.Bootstrap.File != "" || continued.ClosedAt != nil {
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
			if keep := manager.KeepSet(); keep["first"] || !keep["second"] {
				t.Fatalf("keep set = %v, want the continuing store only", keep)
			}
			if manifest, err := manager.Manifest(testTraceA); err != nil || manifest.MainClientID != "second" {
				t.Fatalf("lookup = %+v, %v", manifest, err)
			}

			// Persisted: a restarted engine recovers the continuing archive,
			// hash included, and a third session can continue it again.
			restarted, err := NewManager(config)
			if err != nil {
				t.Fatal(err)
			}
			recovered, err := restarted.Manifest(testTraceA)
			if err != nil {
				t.Fatal(err)
			}
			if recovered.MainClientID != "second" || recovered.State != StateInterrupted ||
				recovered.ContinuationHash != testContinuation || !recovered.StartedAt.Equal(start) || recovered.Title != "parked session" {
				t.Fatalf("recovered = %+v", recovered)
			}
			if _, err := restarted.RegisterContinuable(testTraceA, "third", testOtherContinuation); err == nil {
				t.Fatal("another CLI's token continued the archive")
			}
			third, err := restarted.RegisterContinuable(testTraceA, "third", testContinuation)
			if err != nil {
				t.Fatalf("continuation after restart: %v", err)
			}
			if third.MainClientID != "third" || !third.StartedAt.Equal(start) {
				t.Fatalf("third = %+v", third)
			}
		})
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
// delete the continuing archive, though it inherited the start time.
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
				_, registerErr = manager.RegisterContinuable(testTraceA, "second", testContinuation)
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
		t.Fatalf("removed = %v, want the superseded store only", removed)
	}
	if manifest, err := manager.Manifest(testTraceA); err != nil || manifest.MainClientID != "second" || !manifest.StartedAt.Equal(registered.StartedAt) {
		t.Fatalf("continuing archive = %+v, %v; want it kept", manifest, err)
	}
	if _, err := os.Stat(filepath.Join(root, testTraceA+".json")); err != nil {
		t.Fatalf("continuing manifest removed: %v", err)
	}
}
