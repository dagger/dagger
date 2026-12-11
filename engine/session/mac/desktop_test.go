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
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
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

func TestDesktopConnectUsesOnlyTheActiveDesktopLease(t *testing.T) {
	guest, socket := desktopProbeListener(t)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	p := &Provider{connections: map[string]leaseSocket{
		"command": {ctx: ctx, path: socket},
	}}
	endDesktop := p.registerDesktopStream(ctx, "desktop", socket)
	defer endDesktop()
	server := grpc.NewServer()
	RegisterMachinesServer(server, p)
	listener := bufconn.Listen(1 << 20)
	go func() { _ = server.Serve(listener) }()
	defer server.Stop()
	conn, err := grpc.NewClient("passthrough:///mac", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	require.NoError(t, err)
	defer conn.Close()
	client := NewMachinesClient(conn)
	checkRejected := func(headers metadata.MD, want codes.Code) {
		t.Helper()
		stream, err := client.Connect(metadata.NewOutgoingContext(ctx, headers))
		require.NoError(t, err)
		_, err = stream.Recv()
		require.Equal(t, want, status.Code(err), "%v", err)
	}
	checkRejected(metadata.Pairs(LeaseHeader, "command", DesktopStreamHeader, "1"), codes.FailedPrecondition)
	checkRejected(metadata.Pairs(LeaseHeader, "desktop"), codes.FailedPrecondition)
	checkRejected(metadata.Pairs(LeaseHeader, "command", OutputChannelHeader, "cpu"), codes.FailedPrecondition)
	checkRejected(metadata.Pairs(LeaseHeader, "desktop", OutputChannelHeader, "cpu"), codes.FailedPrecondition)
	checkRejected(metadata.Pairs(LeaseHeader, "desktop", DesktopStreamHeader, "1", OutputChannelHeader, "stdout"), codes.InvalidArgument)
	checkRejected(metadata.Pairs(LeaseHeader, "desktop", DesktopStreamHeader, "1", DesktopStreamHeader, "1"), codes.InvalidArgument)

	headers := metadata.Pairs(LeaseHeader, "desktop", DesktopStreamHeader, "1")
	connect := func() (Machines_ConnectClient, *net.UnixConn) {
		t.Helper()
		stream, err := client.Connect(metadata.NewOutgoingContext(ctx, headers))
		require.NoError(t, err)
		ack, err := stream.Header()
		require.NoError(t, err)
		require.Equal(t, []string{"1"}, ack.Get(DesktopStreamHeader))
		peer, err := guest.AcceptUnix()
		require.NoError(t, err)
		t.Cleanup(func() { _ = peer.Close() })
		require.NoError(t, peer.SetDeadline(time.Now().Add(time.Second)))
		return stream, peer
	}
	stream, peer := connect()
	_, err = io.WriteString(peer, rfbBannerPattern)
	require.NoError(t, err)
	banner := make([]byte, 0, len(rfbBannerPattern))
	for len(banner) < len(rfbBannerPattern) {
		frame, err := stream.Recv()
		require.NoError(t, err)
		banner = append(banner, frame.GetData()...)
	}
	require.Equal(t, rfbBannerPattern, string(banner))
	// The server can finish writing while the viewer still sends data.
	require.NoError(t, peer.CloseWrite())
	frame, err := stream.Recv()
	require.NoError(t, err)
	require.True(t, frame.GetEof())
	require.NoError(t, stream.Send(&Bytes{Data: []byte("viewer")}))
	require.NoError(t, stream.CloseSend())
	reply, err := io.ReadAll(peer)
	require.NoError(t, err)
	require.Equal(t, "viewer", string(reply))
	_, err = stream.Recv()
	require.ErrorIs(t, err, io.EOF)

	active, activePeer := connect()
	endDesktop()
	_, err = active.Recv()
	require.Equal(t, codes.Canceled, status.Code(err), "%v", err)
	_, err = activePeer.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)
	checkRejected(headers, codes.NotFound)
}
