package mac

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

func TestRemoteVMHostTransport(t *testing.T) {
	if os.Getenv("TEST_DAGGER_MAC_PROVIDER_CHILD") == "1" {
		if err := ServeVMHost(context.Background(), "test-vm-host", os.Stdin, os.Stdout); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	if runtime.GOOS == "windows" {
		t.Skip("SSH VM host test uses a Unix process")
	}
	private := t.TempDir()
	path := filepath.Join(private, "config.toml")
	require.NoError(t, os.WriteFile(path, []byte(`[[machines]]
os="macos"
arch="arm64"
provider="lume"
image="test-base"
user="builder"
macOSVersion="15.3.1"
macOSBuild="24D70"
revision="test"
`), 0600))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ssh, err := grpc.NewClient("passthrough:///stdio", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
		child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRemoteVMHostTransport$")
		child.Env = append(os.Environ(), "TEST_DAGGER_MAC_PROVIDER_CHILD=1", "DAGGER_CONFIG="+path, "HOME="+private, "XDG_CACHE_HOME="+private, "PATH="+private)
		child.Stderr = os.Stderr
		return startProviderSSH(child)
	}))
	require.NoError(t, err)
	defer ssh.Close()
	proxy := &remoteVMHost{conn: ssh, machines: NewMachinesClient(ssh), interactive: NewInteractiveClient(ssh)}
	lis := bufconn.Listen(1 << 20)
	front := grpc.NewServer()
	proxy.Register(front)
	go front.Serve(lis)
	defer front.Stop()
	client, err := grpc.NewClient("passthrough:///front", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }))
	require.NoError(t, err)
	defer client.Close()
	management := NewManagementClient(client)
	inventory, err := management.Inventory(ctx, &MachineInventoryRequest{})
	require.NoError(t, err)
	require.Empty(t, inventory.Machines)
	capacity, err := management.Capacity(ctx, &MachineCapacityRequest{})
	require.NoError(t, err)
	require.NotEmpty(t, capacity.Host)
	require.EqualValues(t, 0, capacity.Waiting)
	_, err = management.StopMachine(ctx, &StopMachineRequest{Name: "unmanaged"})
	require.Equal(t, codes.NotFound, status.Code(err))
	machines := NewMachinesClient(client)
	result, err := machines.Resolve(ctx, &Requirements{Arch: "arm64"})
	require.NoError(t, err)
	require.Equal(t, "24D70", result.MacosBuild)
	require.NotEmpty(t, result.Id)
	// This stream fails in the allocator before opening a VM socket. The status
	// must return over both hops even if the caller has already closed its upload.
	connect, err := machines.Connect(metadata.AppendToOutgoingContext(ctx, "dagger-mac-lease", "missing"))
	require.NoError(t, err)
	require.NoError(t, connect.CloseSend())
	_, err = connect.Recv()
	require.ErrorContains(t, err, "unknown or released Mac lease")
	require.False(t, errors.Is(err, io.EOF))

	terminal, err := NewInteractiveClient(client).Terminal(ctx)
	require.NoError(t, err)
	require.NoError(t, terminal.Send(&TerminalRequest{Message: &TerminalRequest_Start{Start: &TerminalStart{
		Environment: result.Id, Args: []string{"/bin/zsh"}, InitialSize: &TerminalSize{Rows: 24, Cols: 80},
	}}}))
	headers, err := terminal.Header()
	require.NoError(t, err)
	require.Empty(t, headers.Get(NestedSessionLeaseHeader))
	require.Empty(t, headers.Get(NestedSessionPortHeader))
	_, err = terminal.Recv()
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	require.ErrorContains(t, err, "set allowTerminal in the Mac configuration")
}

func TestRemoteVMHostHeadersAndTarget(t *testing.T) {
	md := macForwardHeaders(metadata.Pairs("dagger-mac-lease", "id", NestedMacAncestorHeader, "1", "authorization", "secret", desktopSSHUser, "username", desktopSSHPass, "private", "traceparent", "trace"))
	require.Equal(t, metadata.Pairs("dagger-mac-lease", "id", NestedMacAncestorHeader, "1", "traceparent", "trace"), md)
	for _, invalid := range []string{"-Fconfig", "user@host command", "host\nother", "ssh://user@host"} {
		_, err := sshVMHostCommand(t.Context(), invalid, "dagger", "internal-mac-provider")
		require.Error(t, err)
	}
}

func TestSSHDesktopViewerClosesAfterSSHExit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses a Unix process")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer listener.Close()
	viewer, err := (&net.Dialer{}).DialContext(ctx, "tcp", listener.Addr().String())
	require.NoError(t, err)
	defer viewer.Close()
	conn, err := listener.AcceptTCP()
	require.NoError(t, err)
	defer conn.Close()
	finished := make(chan error, 1)
	go func() {
		err := runSSHDesktopViewer(exec.CommandContext(ctx, "/bin/sh", "-c", "exit 1"), conn)
		_ = conn.Close()
		finished <- err
	}()
	select {
	case err := <-finished:
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit)
		require.Equal(t, 1, exit.ExitCode())
	case <-ctx.Done():
		t.Fatal("SSH exited but the desktop viewer did not close")
	}
	require.NoError(t, viewer.SetReadDeadline(time.Now().Add(time.Second)))
	_, err = viewer.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)
}

func TestRemoteVMHostClosesAfterMissedPing(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client, peer := net.Pipe()
	defer client.Close()
	defer peer.Close()
	require.NoError(t, client.SetDeadline(time.Now().Add(4*time.Second)))

	done := make(chan error, 1)
	go func() {
		done <- serveVMHost(ctx, "test-vm-host", peer, peer, &http2.Server{
			ReadIdleTimeout: 100 * time.Millisecond,
			PingTimeout:     500 * time.Millisecond,
		})
	}()
	reader := http2.NewFramer(nil, client)
	writer := http2.NewFramer(client, nil)
	handshake := make(chan error, 1)
	go func() {
		_, err := io.WriteString(client, http2.ClientPreface)
		if err == nil {
			err = writer.WriteSettings()
		}
		if err == nil {
			err = writer.WriteSettingsAck()
		}
		handshake <- err
	}()
	readPing := func() *http2.PingFrame {
		t.Helper()
		for {
			frame, err := reader.ReadFrame()
			require.NoError(t, err)
			if ping, ok := frame.(*http2.PingFrame); ok {
				return ping
			}
		}
	}
	firstPing := readPing()
	require.NoError(t, <-handshake)
	require.NoError(t, writer.WritePing(true, firstPing.Data))
	readPing()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("VM host did not close the unresponsive SSH transport")
	}
}

type desktopCredentialTestStream struct {
	Machines_DesktopServer
	headers metadata.MD
}

func (s *desktopCredentialTestStream) SetHeader(headers metadata.MD) error {
	s.headers = headers
	return nil
}

func TestSSHDesktopUsernameWithoutPassword(t *testing.T) {
	s := &desktopCredentialTestStream{}
	sshHostedDesktop{s}.desktopLogin("builder", nil, os.ErrNotExist)
	require.Equal(t, metadata.Pairs(desktopSSHUser, "builder"), s.headers)
	require.Empty(t, macForwardHeaders(s.headers))
}
