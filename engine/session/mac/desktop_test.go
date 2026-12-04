package mac

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestDesktopPort(t *testing.T) {
	for _, provider := range []string{"ssh", "cua"} {
		p := &Provider{useDefault: true}
		port, err := p.desktopPort(machine{Provider: provider})
		require.NoError(t, err)
		require.Equal(t, uint16(5900), port, provider)
	}
	p := &Provider{}
	_, err := p.desktopPort(machine{Provider: "lume"})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	port, err := p.desktopPort(machine{Provider: "lume", DesktopPort: 5901})
	require.NoError(t, err)
	require.Equal(t, uint16(5901), port)
}

func desktopProbeListener(t *testing.T) (*net.UnixListener, string) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "mac-vnc-probe-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	socket := filepath.Join(dir, "vnc")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	require.NoError(t, listener.SetDeadline(time.Now().Add(4*time.Second)))
	return listener, socket
}

func TestDesktopProbeWaitsForReadiness(t *testing.T) {
	listener, socket := desktopProbeListener(t)
	served := make(chan error, 1)
	go func() {
		for _, banner := range []string{"", "RFB 003.", "RFB 003.008\n"} {
			conn, err := listener.AcceptUnix()
			if err != nil {
				served <- err
				return
			}
			_, err = io.WriteString(conn, banner)
			_ = conn.Close()
			if err != nil {
				served <- err
				return
			}
		}
		served <- nil
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	require.NoError(t, probeDesktop(ctx, socket))
	require.NoError(t, <-served)
}

func TestDesktopProbeRejectsWrongService(t *testing.T) {
	listener, socket := desktopProbeListener(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- probeDesktop(ctx, socket) }()
	conn, err := listener.AcceptUnix()
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	// The other service sends an incompatible prefix and keeps its connection open.
	_, err = io.WriteString(conn, "HTTP")
	require.NoError(t, err)
	require.ErrorIs(t, <-result, errDesktopBanner)
}

func TestDesktopProbeCancellationInterruptsRead(t *testing.T) {
	listener, socket := desktopProbeListener(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- probeDesktop(ctx, socket) }()
	conn, err := listener.AcceptUnix()
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	cancel()
	select {
	case err := <-result:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("desktop probe did not stop after cancellation")
	}
}
