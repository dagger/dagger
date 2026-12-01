package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
	"google.golang.org/grpc"

	"github.com/dagger/dagger/engine/engineutil"
)

// registerAttachables registers attachables for clientID on m, ending them
// when the test does.
func registerAttachables(t *testing.T, m *sessionAttachableManager, clientID string) {
	t.Helper()
	serverConn, clientConn := net.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		clientConn.Close()
	})
	go m.Register(ctx, clientID, serverConn, nil)
}

func waitResult(t *testing.T, m *sessionAttachableManager, ctx context.Context, clientID string) <-chan error {
	t.Helper()
	got := make(chan error, 1)
	go func() {
		_, err := m.Wait(ctx, clientID, true)
		got <- err
	}()
	return got
}

func requireResult(t *testing.T, got <-chan error) error {
	t.Helper()
	select {
	case err := <-got:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("wait for attachables did not return")
		return nil
	}
}

// A nested exec's session helper starts alongside its command, so a query can
// wait for its attachables past the default bound, until they register.
func TestExpectedAttachablesOutlastTheDefaultWait(t *testing.T) {
	m := newSessionAttachableManager()
	_, done := m.Expect("nested")
	defer done()

	ctx, cancel := m.waitContext(t.Context(), 50*time.Millisecond, true)
	defer cancel()
	got := waitResult(t, m, ctx, "nested")
	time.Sleep(200 * time.Millisecond)
	select {
	case err := <-got:
		t.Fatalf("wait ended before the attachables registered: %v", err)
	default:
	}
	registerAttachables(t, m, "nested")
	require.NoError(t, requireResult(t, got))
}

func TestUnexpectedAttachablesKeepTheDefaultWait(t *testing.T) {
	m := newSessionAttachableManager()
	ctx, cancel := m.waitContext(t.Context(), 50*time.Millisecond, false)
	defer cancel()
	_, err := m.Wait(ctx, "other", false)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

// When /.init reports that the helper failed, waiting queries fail at once
// with its status, and so do later ones.
func TestExpectedAttachablesFailWithTheHelper(t *testing.T) {
	m := newSessionAttachableManager()
	fail, done := m.Expect("nested")
	defer done()

	got := waitResult(t, m, t.Context(), "nested")
	time.Sleep(50 * time.Millisecond)
	helperErr := errors.New("the Dagger session helper in this container exited with status 3")
	fail(helperErr)
	require.ErrorIs(t, requireResult(t, got), helperErr)

	_, err := m.Wait(t.Context(), "nested", true)
	require.ErrorIs(t, err, helperErr)
}

// exitOnClose is the engine's end of a helper's connection. Closing it
// reports at once that the helper exited, the soonest /.init could, since the
// helper exits when its connection is gone.
type exitOnClose struct {
	net.Conn
	once       sync.Once
	reportExit func()
}

func (c *exitOnClose) Close() error {
	c.once.Do(c.reportExit)
	return c.Conn.Close()
}

// When a helper's attachables fail the engine's health checks, the engine
// closes their connection, and the helper, its connection gone, exits with
// status 0. Waits fail with why the engine closed it, not with that exit.
func TestExpectedAttachablesFailWithFailedHealthChecks(t *testing.T) {
	m := newSessionAttachableManager()
	m.healthInterval = 10 * time.Millisecond
	fail, done := m.Expect("nested")
	defer done()

	// The helper's end serves gRPC without the health service, so every
	// health check fails.
	serverConn, clientConn := net.Pipe()
	t.Cleanup(func() { clientConn.Close() })
	//nolint:staticcheck // SA1019: x/net's HTTP/2 client and server are deprecated in favor of net/http's; moving off them is its own change
	go (&http2.Server{}).ServeConn(clientConn, &http2.ServeConnOpts{Handler: grpc.NewServer()})
	conn := &exitOnClose{Conn: serverConn, reportExit: func() {
		fail(errors.New("the Dagger session helper in this container exited with status 0"))
	}}
	ended := make(chan error, 1)
	go func() { ended <- m.Register(t.Context(), "nested", conn, nil) }()
	require.NoError(t, requireResult(t, ended))

	_, err := m.Wait(t.Context(), "nested", true)
	require.ErrorIs(t, err, errHealthChecksFailed)
	require.ErrorContains(t, err, "the engine closed its connection to the Dagger session helper in this container")
	require.NotContains(t, err.Error(), "exited with status 0")
}

func TestExpectedAttachablesEndWithTheExec(t *testing.T) {
	m := newSessionAttachableManager()
	_, done := m.Expect("nested")
	got := waitResult(t, m, t.Context(), "nested")
	time.Sleep(50 * time.Millisecond)
	done()
	require.ErrorIs(t, requireResult(t, got), errExecEnded)
}

// Attachables that registered stay usable after the helper is reported gone:
// a report only fails waits that have nothing to use.
func TestRegisteredAttachablesOutliveAFailureReport(t *testing.T) {
	m := newSessionAttachableManager()
	fail, done := m.Expect("nested")
	defer done()
	registerAttachables(t, m, "nested")
	require.Eventually(t, func() bool {
		_, ok := m.Lookup("nested")
		return ok
	}, 5*time.Second, time.Millisecond)
	fail(errors.New("exited"))
	_, err := m.Wait(t.Context(), "nested", true)
	require.NoError(t, err)
}

// A canceled query stops waiting for a nested exec's attachables, though
// those waits have no fixed bound.
func TestClientCallerCancelStopsExpectedWait(t *testing.T) {
	sess := &daggerSession{sessionID: "sess", attachables: newSessionAttachableManager()}
	sess.state.Store(sessionStateInitialized)
	sess.clientRecords = map[string]*clientRecord{"nested": {daggerSession: sess, clientID: "nested", attachablesFromExecHelper: true}}
	srv := &Server{daggerSessions: map[string]*daggerSession{"sess": sess}, engineUtilOpts: &engineutil.Opts{}}
	require.NoError(t, srv.initializeSessionEngineClient(t.Context(), sess))
	_, done := sess.attachables.Expect("nested")
	defer done()

	ctx, cancel := context.WithCancel(t.Context())
	got := make(chan error, 1)
	go func() {
		_, err := sess.getClientCaller(ctx, "nested")
		got <- err
	}()
	require.Eventually(t, func() bool {
		sess.attachables.mu.Lock()
		defer sess.attachables.mu.Unlock()
		return len(sess.attachables.waiters["nested"]) != 0
	}, 5*time.Second, time.Millisecond, "the query never waited for the attachables")
	cancel()
	require.ErrorIs(t, requireResult(t, got), context.Canceled)
}

// The manager keeps nothing for an exec once it has ended, so a session that
// runs many nested execs doesn't accrete an entry per exec.
func TestEndedExecAttachablesAreForgotten(t *testing.T) {
	m := newSessionAttachableManager()
	for i := range 100 {
		fail, done := m.Expect(fmt.Sprintf("nested-%d", i))
		if i%2 == 0 {
			fail(errors.New("exited"))
		}
		done()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	require.Empty(t, m.expected)
	require.Empty(t, m.waiters)
}
