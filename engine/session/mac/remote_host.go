package mac

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/dagger/dagger/internal/buildkit/session/sshforward"
	"golang.org/x/net/http2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// A single SSH connection carries the Mac provider protocol for one client
// session. The remote CLI owns all VM records, image downloads and cleanup.
type remoteVMHost struct {
	credentials DesktopCredentialsHandler
	conn        *grpc.ClientConn
	machines    MachinesClient
	interactive InteractiveClient
}

var sshVMHostName = regexp.MustCompile(`^([a-zA-Z0-9_][a-zA-Z0-9._-]*@)?[a-zA-Z0-9][a-zA-Z0-9._-]*$`)

func sshVMHostCommand(ctx context.Context, host string, args ...string) (*exec.Cmd, error) {
	if !sshVMHostName.MatchString(host) {
		return nil, errors.New("DAGGER_MAC_HOST must name an SSH host or user@host; set a custom port in the SSH host configuration")
	}
	options := []string{"-T", "-oBatchMode=yes", "-oStrictHostKeyChecking=yes", "-oForwardAgent=no", "-oClearAllForwardings=yes", "-oPermitLocalCommand=no", "-oConnectTimeout=8", "--", host}
	return exec.CommandContext(ctx, "ssh", append(options, args...)...), nil
}

// VMHostAttachable serves one client's Mac requests until the session ends.
type VMHostAttachable interface {
	ExecutionProvider
	ManagementServer
	Register(*grpc.Server)
	io.Closer
}

// ConfirmXcodeFunc asks the user to accept the license for an Xcode release.
type ConfirmXcodeFunc func(ctx context.Context, version string) (bool, error)

// NewVMHostAttachable returns the session route and the local provider for
// Host.providers. Closing the route also closes the local provider.
func NewVMHostAttachable(ctx context.Context, clientID string, desktop DesktopCredentialsHandler, confirmXcode ConfirmXcodeFunc) (VMHostAttachable, *Provider, error) {
	local := NewProvider(ctx, clientID).WithDesktopCredentials(desktop)
	local.cua.confirmXcode = confirmXcode
	host := os.Getenv("DAGGER_MAC_HOST")
	if host == "" {
		return local, local, nil
	}
	conn, err := grpc.NewClient("passthrough:///mac-vm-host", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(dialCtx context.Context, _ string) (net.Conn, error) {
			if err := dialCtx.Err(); err != nil {
				return nil, err
			}
			cmd, err := sshVMHostCommand(ctx, host, "dagger", "internal-mac-provider")
			if err != nil {
				return nil, err
			}
			cmd.Stderr = os.Stderr
			return startProviderSSH(cmd)
		}))
	if err != nil {
		return nil, nil, errors.Join(err, local.Close())
	}
	p := &sshVMHost{
		remoteVMHost: &remoteVMHost{credentials: desktop, conn: conn, machines: NewMachinesClient(conn), interactive: NewInteractiveClient(conn)},
		local:        local,
	}
	context.AfterFunc(ctx, func() { _ = p.Close() })
	return p, local, nil
}

type sshVMHost struct {
	*remoteVMHost
	local *Provider
}

func (p *sshVMHost) Close() error {
	return errors.Join(p.remoteVMHost.Close(), p.local.Close())
}

func startProviderSSH(cmd *exec.Cmd) (net.Conn, error) {
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, err
	}
	local, peer := net.Pipe()
	go func() {
		_, _ = io.Copy(stdin, peer)
		_ = stdin.Close()
	}()
	go func() {
		_, _ = io.Copy(peer, stdout)
		_ = peer.Close()
		_ = cmd.Wait()
	}()
	return local, nil
}

// ServeVMHost serves exactly one SSH session without opening a listening port.
func ServeVMHost(ctx context.Context, hostID string, in io.Reader, out io.Writer) error {
	// A partition can leave SSH waiting without sending EOF. An idle healthy
	// gRPC client answers these HTTP/2 pings even with no active viewer.
	return serveVMHost(ctx, hostID, in, out, &http2.Server{ //nolint:staticcheck // SSH carries one HTTP/2 connection without a listener.
		ReadIdleTimeout: 30 * time.Second, //nolint:staticcheck // SSH carries one HTTP/2 connection without a listener.
		PingTimeout:     15 * time.Second, //nolint:staticcheck // SSH carries one HTTP/2 connection without a listener.
	})
}

func serveVMHost(ctx context.Context, hostID string, in io.Reader, out io.Writer, transport *http2.Server) error { //nolint:staticcheck // SSH carries one HTTP/2 connection without a listener.
	provider := NewProvider(ctx, hostID)
	server := grpc.NewServer()
	RegisterMachinesServer(server, sshHostedMachines{provider})
	RegisterInteractiveServer(server, provider)
	RegisterManagementServer(server, provider)
	serveVMHostTransport(ctx, in, out, server, transport)
	return provider.Close()
}

func serveVMHostTransport(ctx context.Context, in io.Reader, out io.Writer, server *grpc.Server, transport *http2.Server) { //nolint:staticcheck // SSH carries one HTTP/2 connection without a listener.
	defer server.Stop()
	conn, peer := net.Pipe()
	defer conn.Close()
	defer peer.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	go func() { _, _ = io.Copy(peer, in); _ = peer.Close() }()
	go func() { _, _ = io.Copy(out, peer); _ = peer.Close() }()
	transport.ServeConn(conn, &http2.ServeConnOpts{Context: ctx, Handler: server}) //nolint:staticcheck // SSH carries one HTTP/2 connection without a listener.
}

func (p *remoteVMHost) Register(server *grpc.Server) {
	RegisterMachinesServer(server, p)
	RegisterInteractiveServer(server, p)
	RegisterManagementServer(server, p)
}
func (p *remoteVMHost) Close() error {
	err := p.conn.Close()
	if errors.Is(err, grpc.ErrClientConnClosing) { //nolint:staticcheck // A second Close returns this sentinel in the pinned gRPC version.
		return nil
	}
	return err
}

func macForwardHeaders(md metadata.MD) metadata.MD {
	out := metadata.MD{}
	for k, values := range md {
		if k == DesktopStreamHeader {
			continue // Desktop forwarding metadata stays on the SSH hop.
		}
		if strings.HasPrefix(k, "dagger-mac-") || k == "traceparent" || k == "tracestate" {
			out[k] = values
		}
	}
	return out
}

func macForwardContext(ctx context.Context) context.Context {
	md, _ := metadata.FromIncomingContext(ctx)
	return metadata.NewOutgoingContext(ctx, macForwardHeaders(md))
}

func (p *remoteVMHost) Resolve(ctx context.Context, req *Requirements) (*Environment, error) {
	return p.machines.Resolve(macForwardContext(ctx), req)
}
func (p *remoteVMHost) ResolveCache(ctx context.Context, req *Requirements) (*Environment, error) {
	return p.machines.ResolveCache(macForwardContext(ctx), req)
}
func (p *remoteVMHost) PinActionState(ctx context.Context, req *ActionStatePinRequest) (*ActionStatePinResponse, error) {
	return p.machines.PinActionState(macForwardContext(ctx), req)
}
func (p *remoteVMHost) Prepare(ctx context.Context, req *Preparation) (*State, error) {
	return p.machines.Prepare(macForwardContext(ctx), req)
}

// Forward both halves independently. A caller can finish its upload and still
// receive the command result and the final status of VM cleanup.
func forwardMacStream[Request, Response any](server grpc.ServerStream, open func(context.Context) (grpc.ClientStream, error)) error {
	ctx, cancel := context.WithCancel(macForwardContext(server.Context()))
	defer cancel()
	client, err := open(ctx)
	if err != nil {
		return err
	}
	go func() {
		for {
			req := new(Request)
			err := server.RecvMsg(req)
			if errors.Is(err, io.EOF) {
				_ = client.CloseSend()
				return
			}
			if err != nil {
				cancel()
				return
			}
			if err := client.SendMsg(req); err != nil {
				return
			}
		}
	}()
	headers, err := client.Header()
	if err != nil {
		return err
	}
	if desktop, ok := server.(*remoteDesktopStream); ok {
		desktop.receiveHeaders(headers)
	}
	if err := server.SendHeader(macForwardHeaders(headers)); err != nil {
		return err
	}
	for {
		res := new(Response)
		if err := client.RecvMsg(res); err != nil {
			server.SetTrailer(macForwardHeaders(client.Trailer()))
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if err := server.SendMsg(res); err != nil {
			return err
		}
	}
}

func (p *remoteVMHost) StageFile(stream Machines_StageFileServer) error {
	return forwardMacStream[StageFileRequest, StageFileResponse](stream, func(ctx context.Context) (grpc.ClientStream, error) { return p.machines.StageFile(ctx) })
}
func (p *remoteVMHost) Lease(stream Machines_LeaseServer) error {
	return forwardMacStream[LeaseRequest, LeaseResponse](stream, func(ctx context.Context) (grpc.ClientStream, error) { return p.machines.Lease(ctx) })
}
func (p *remoteVMHost) Connect(stream Machines_ConnectServer) error {
	return forwardMacStream[Bytes, Bytes](stream, func(ctx context.Context) (grpc.ClientStream, error) { return p.machines.Connect(ctx) })
}
func (p *remoteVMHost) ServiceConnections(req *ServiceConnectionsRequest, stream Machines_ServiceConnectionsServer) error {
	client, err := p.machines.ServiceConnections(macForwardContext(stream.Context()), req)
	if err != nil {
		return err
	}
	header, err := client.Header()
	if err != nil {
		return err
	}
	if err := stream.SendHeader(macForwardHeaders(header)); err != nil {
		return err
	}
	for {
		connection, err := client.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := stream.Send(connection); err != nil {
			return err
		}
	}
}
func (p *remoteVMHost) ServiceConnect(stream Machines_ServiceConnectServer) error {
	return forwardMacStream[Bytes, Bytes](stream, func(ctx context.Context) (grpc.ClientStream, error) { return p.machines.ServiceConnect(ctx) })
}
func (p *remoteVMHost) Desktop(stream Machines_DesktopServer) error {
	bridge := &remoteDesktopStream{Machines_DesktopServer: stream, machines: p.machines, credentials: p.credentials}
	defer func() {
		if bridge.stop != nil {
			bridge.stop()
		}
	}()
	return forwardMacStream[DesktopRequest, DesktopResponse](bridge, func(ctx context.Context) (grpc.ClientStream, error) {
		ctx = metadata.AppendToOutgoingContext(ctx, DesktopStreamHeader, "1")
		if p.credentials != nil {
			ctx = metadata.AppendToOutgoingContext(ctx, desktopSSHRequest, "1")
		}
		return p.machines.Desktop(ctx)
	})
}
func (p *remoteVMHost) Terminal(stream Interactive_TerminalServer) error {
	return forwardMacStream[TerminalRequest, TerminalResponse](stream, func(ctx context.Context) (grpc.ClientStream, error) { return p.interactive.Terminal(ctx) })
}

// Keep the Engine's loopback endpoint on the client. Give each viewer a
// scoped stream over the same SSH connection that holds the desktop lease.
type remoteDesktopStream struct {
	Machines_DesktopServer
	machines    MachinesClient
	credentials DesktopCredentialsHandler
	supported   bool
	stop        func()
}

func (s *remoteDesktopStream) receiveHeaders(md metadata.MD) {
	s.supported = slices.Equal(md.Get(DesktopStreamHeader), []string{"1"})
	if s.credentials == nil || !s.supported {
		return
	}
	users, passwords := md.Get(desktopSSHUser), md.Get(desktopSSHPass)
	if len(users) == 1 && len(passwords) <= 1 {
		var password []byte
		if len(passwords) == 1 {
			password = []byte(passwords[0])
		}
		s.credentials(users[0], password, nil)
	}
}

func (s *remoteDesktopStream) SendMsg(msg any) error {
	ready, ok := msg.(*DesktopResponse)
	if !ok || ready.Id == "" || s.stop != nil {
		return errors.New("invalid remote Mac desktop lease")
	}
	if !s.supported && ready.Port > 0 && ready.Port <= 65535 {
		return status.Error(codes.FailedPrecondition, "the remote Mac provider does not support forwarding Screen Sharing over its SSH connection. Update Dagger on the Mac VM host")
	}
	if !s.supported || ready.Port != 0 {
		return errors.New("invalid remote Mac desktop lease")
	}
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(s.Context())
	ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs(DesktopStreamHeader, "1", LeaseHeader, ready.Id))
	serveDone := make(chan struct{})
	s.stop = func() {
		cancel()
		<-serveDone
	}
	go func() {
		defer close(serveDone)
		serveDesktop(ctx, listener, func(ctx context.Context, viewer *net.TCPConn) {
			_ = forwardRemoteDesktopViewer(ctx, s.machines, viewer)
		})
	}()
	ready.Port = uint32(listener.Addr().(*net.TCPAddr).Port)
	return s.Machines_DesktopServer.Send(ready)
}

func forwardRemoteDesktopViewer(ctx context.Context, machines MachinesClient, viewer *net.TCPConn) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopViewer := context.AfterFunc(ctx, func() { _ = viewer.Close() })
	defer stopViewer()
	stream, err := machines.Connect(ctx)
	if err != nil {
		return err
	}
	headers, err := stream.Header()
	if err != nil {
		return err
	}
	if !slices.Equal(headers.Get(DesktopStreamHeader), []string{"1"}) {
		return errors.New("the remote Mac provider did not accept the desktop viewer")
	}
	stopStream := context.AfterFunc(stream.Context(), cancel)
	defer stopStream()
	if err := sshforward.Copy(ctx, desktopViewerConn{viewer, cancel}, stream, stream.CloseSend); err != nil {
		return err
	}
	// An in-band EOF closes only the provider's write side. CloseSend queues
	// the viewer's final writes. Wait for the RPC to finish before canceling it.
	_, err = stream.Recv()
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err == nil {
		return errors.New("remote desktop sent data after EOF")
	}
	return err
}

type desktopViewerConn struct {
	*net.TCPConn
	cancel context.CancelFunc
}

func (conn desktopViewerConn) Read(buf []byte) (int, error) {
	n, err := conn.TCPConn.Read(buf)
	if err != nil && !errors.Is(err, io.EOF) {
		conn.cancel()
	}
	return n, err
}

// These credentials travel only between the remote allocator and the local
// CLI over their private SSH connection. Never forward them to the Engine.
const (
	desktopSSHUser    = "x-dagger-ssh-desktop-user"
	desktopSSHPass    = "x-dagger-ssh-desktop-password-bin" //nolint:gosec // This is a metadata name, not a credential.
	desktopSSHRequest = "x-dagger-ssh-desktop-login"
)

type sshHostedMachines struct{ *Provider }
type sshHostedDesktop struct{ Machines_DesktopServer }

func (p sshHostedMachines) Desktop(stream Machines_DesktopServer) error {
	if v := metadata.ValueFromIncomingContext(stream.Context(), desktopSSHRequest); len(v) == 1 && v[0] == "1" {
		return p.Provider.Desktop(sshHostedDesktop{stream})
	}
	return p.Provider.Desktop(stream)
}

func (s sshHostedDesktop) desktopLogin(user string, password []byte, err error) {
	defer clear(password)
	if user == "" {
		return
	}
	headers := metadata.Pairs(desktopSSHUser, user)
	if err == nil && len(password) > 0 {
		headers.Set(desktopSSHPass, string(password))
	}
	_ = s.SetHeader(headers)
}
