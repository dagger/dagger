package mac

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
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
	md := macForwardHeaders(metadata.Pairs("dagger-mac-lease", "id", NestedMacAncestorHeader, "1", "authorization", "secret", DesktopStreamHeader, "1", desktopSSHRequest, "1", desktopSSHUser, "username", desktopSSHPass, "private", "traceparent", "trace"))
	require.Equal(t, metadata.Pairs("dagger-mac-lease", "id", NestedMacAncestorHeader, "1", "traceparent", "trace"), md)
	for _, invalid := range []string{"-Fconfig", "user@host command", "host\nother", "ssh://user@host"} {
		_, err := sshVMHostCommand(t.Context(), invalid, "dagger", "internal-mac-provider")
		require.Error(t, err)
	}
}

func TestRemoteDesktopSharesSSHConnection(t *testing.T) {
	if mode := os.Getenv("TEST_DAGGER_REMOTE_DESKTOP_MODE"); mode != "" {
		server := grpc.NewServer()
		RegisterMachinesServer(server, &remoteDesktopTestProvider{mode: mode, signals: os.Getenv("TEST_DAGGER_REMOTE_DESKTOP_SIGNALS")})
		serveVMHostTransport(context.Background(), os.Stdin, os.Stdout, server, &http2.Server{}) //nolint:staticcheck // SSH carries one HTTP/2 connection without a listener.
		os.Exit(0)
	}
	if runtime.GOOS == "windows" {
		t.Skip("SSH VM host test uses a Unix process")
	}
	for _, mode := range []string{"stream", "legacy", "failure"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			private := t.TempDir()
			invocations := filepath.Join(private, "invocations")
			signals := filepath.Join(private, "signals")
			t.Setenv("PATH", private)
			t.Setenv("DAGGER_MAC_HOST", "test-vm-host")
			t.Setenv("TEST_DAGGER_REMOTE_DESKTOP_MODE", mode)
			t.Setenv("TEST_DAGGER_REMOTE_DESKTOP_SIGNALS", signals)
			t.Setenv("TEST_DAGGER_REMOTE_DESKTOP_INVOCATIONS", invocations)
			t.Setenv("TEST_DAGGER_REMOTE_DESKTOP_BINARY", os.Args[0])
			require.NoError(t, os.WriteFile(filepath.Join(private, "ssh"), []byte(`#!/bin/sh
printf '%s\n' "$*" >> "$TEST_DAGGER_REMOTE_DESKTOP_INVOCATIONS"
case "$*" in
  *' dagger internal-mac-provider') exec "$TEST_DAGGER_REMOTE_DESKTOP_BINARY" -test.run='^TestRemoteDesktopSharesSSHConnection$';;
  *) exit 99;;
esac
`), 0700))
			creds := make(chan [2]string, 1)
			proxy, _, err := NewVMHostAttachable(ctx, "test-client", func(user string, password []byte, _ error) {
				creds <- [2]string{user, string(password)}
			}, nil)
			require.NoError(t, err)
			defer proxy.Close()
			listener := bufconn.Listen(1 << 20)
			front := grpc.NewServer()
			proxy.Register(front)
			go front.Serve(listener)
			defer front.Stop()
			client, err := grpc.NewClient("passthrough:///front", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
				return listener.DialContext(ctx)
			}))
			require.NoError(t, err)
			defer client.Close()
			// Caller-supplied private flags and lease data must not select a viewer stream.
			desktop, err := NewMachinesClient(client).Desktop(metadata.AppendToOutgoingContext(ctx, DesktopStreamHeader, "0", LeaseHeader, "wrong"))
			require.NoError(t, err)
			require.NoError(t, desktop.Send(&DesktopRequest{}))
			ready, err := desktop.Recv()
			switch mode {
			case "legacy":
				require.Equal(t, codes.FailedPrecondition, status.Code(err))
				require.ErrorContains(t, err, "Update Dagger on the Mac VM host")
			case "failure":
				require.Equal(t, codes.Unavailable, status.Code(err))
				require.ErrorContains(t, err, "Screen Sharing startup failed")
			case "stream":
				require.NoError(t, err)
				require.Positive(t, ready.Port)
				headers, err := desktop.Header()
				require.NoError(t, err)
				for _, key := range []string{DesktopStreamHeader, desktopSSHUser, desktopSSHPass} {
					require.Empty(t, headers.Get(key))
				}
				select {
				case got := <-creds:
					require.Equal(t, [2]string{"test-user", "test-password"}, got)
				case <-ctx.Done():
					t.Fatal("desktop callback did not receive the credentials")
				}
				checkRemoteDesktopViewers(t, ctx, desktop, ready.Port, signals)
			}
			log, err := os.ReadFile(invocations)
			require.NoError(t, err)
			require.Equal(t, 1, strings.Count(string(log), "\n"), "only the provider process may use SSH")
			require.Contains(t, string(log), "test-vm-host dagger internal-mac-provider")
			require.NotContains(t, string(log), "-W")
		})
	}
}

func checkRemoteDesktopViewers(t *testing.T, ctx context.Context, desktop Machines_DesktopClient, port uint32, signals string) {
	t.Helper()
	addr := (&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(port)}).String()
	dial := func() (*net.TCPConn, *bufio.Reader) {
		t.Helper()
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp4", addr)
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		deadline, _ := ctx.Deadline()
		require.NoError(t, conn.SetDeadline(deadline))
		reader := bufio.NewReader(conn)
		banner, err := reader.ReadString('\n')
		require.NoError(t, err)
		require.Equal(t, "RFB 003.008\n", banner)
		return conn.(*net.TCPConn), reader
	}
	clientFirst, clientFirstRead := dial()
	providerFirst, providerFirstRead := dial()
	_, err := io.WriteString(clientFirst, "client-first")
	require.NoError(t, err)
	require.NoError(t, clientFirst.CloseWrite())
	echo, err := io.ReadAll(clientFirstRead)
	require.NoError(t, err)
	require.Equal(t, "echo", string(echo))

	_, err = io.WriteString(providerFirst, "provider-first")
	require.NoError(t, err)
	_, err = providerFirstRead.ReadByte()
	require.ErrorIs(t, err, io.EOF)
	_, err = io.WriteString(providerFirst, "after-eof")
	require.NoError(t, err)
	require.NoError(t, providerFirst.CloseWrite())
	require.Eventually(t, func() bool {
		data, _ := os.ReadFile(signals)
		return string(data) == "after-eof"
	}, 3*time.Second, 10*time.Millisecond)

	_, active := dial()
	require.NoError(t, desktop.CloseSend())
	_, err = desktop.Recv()
	require.ErrorIs(t, err, io.EOF)
	_, err = active.ReadByte()
	require.ErrorIs(t, err, io.EOF)
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp4", addr)
	if conn != nil {
		conn.Close()
	}
	require.Error(t, err, "the desktop listener must close with its lease")
}

type remoteDesktopTestProvider struct {
	UnimplementedMachinesServer
	mode    string
	signals string
}

func (p remoteDesktopTestProvider) Desktop(stream Machines_DesktopServer) error {
	if _, err := stream.Recv(); err != nil {
		return err
	}
	if p.mode == "failure" {
		return status.Error(codes.Unavailable, "Screen Sharing startup failed")
	}
	ready := &DesktopResponse{Id: "test-desktop"}
	if p.mode == "legacy" {
		ready.Port = 5900
	} else {
		if !slices.Equal(metadata.ValueFromIncomingContext(stream.Context(), DesktopStreamHeader), []string{"1"}) ||
			!slices.Equal(metadata.ValueFromIncomingContext(stream.Context(), desktopSSHRequest), []string{"1"}) {
			return status.Error(codes.InvalidArgument, "invalid desktop negotiation")
		}
		if err := stream.SendHeader(metadata.Pairs(DesktopStreamHeader, "1", desktopSSHUser, "test-user", desktopSSHPass, "test-password")); err != nil {
			return err
		}
	}
	if err := stream.Send(ready); err != nil {
		return err
	}
	return waitForRelease(stream.Context(), stream.Recv)
}

func (p remoteDesktopTestProvider) Connect(stream Machines_ConnectServer) error {
	if !slices.Equal(metadata.ValueFromIncomingContext(stream.Context(), DesktopStreamHeader), []string{"1"}) ||
		!slices.Equal(metadata.ValueFromIncomingContext(stream.Context(), LeaseHeader), []string{"test-desktop"}) {
		return status.Error(codes.InvalidArgument, "invalid viewer lease metadata")
	}
	if err := stream.SendHeader(metadata.Pairs(DesktopStreamHeader, "1")); err != nil {
		return err
	}
	if err := stream.Send(&Bytes{Data: []byte("RFB 003.008\n")}); err != nil {
		return err
	}
	data, err := stream.Recv()
	if err != nil {
		return err
	}
	if string(data.Data) == "provider-first" {
		if err := stream.Send(&Bytes{Eof: true}); err != nil {
			return err
		}
		var body []byte
		for {
			data, err := stream.Recv()
			if errors.Is(err, io.EOF) {
				return os.WriteFile(p.signals, body, 0600)
			}
			if err != nil {
				return err
			}
			body = append(body, data.Data...)
		}
	}
	if err := waitForRelease(stream.Context(), stream.Recv); err != nil {
		return err
	}
	return stream.Send(&Bytes{Data: []byte("echo"), Eof: true})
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
		done <- serveVMHost(ctx, "test-vm-host", peer, peer, &http2.Server{ //nolint:staticcheck // SSH carries one HTTP/2 connection without a listener.
			ReadIdleTimeout: 100 * time.Millisecond, //nolint:staticcheck // SSH carries one HTTP/2 connection without a listener.
			PingTimeout:     500 * time.Millisecond, //nolint:staticcheck // SSH carries one HTTP/2 connection without a listener.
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
