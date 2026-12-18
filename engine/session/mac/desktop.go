package mac

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"sync"
	"syscall"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func (p *Provider) Desktop(stream Machines_DesktopServer) (rerr error) {
	ctx, span := p.startRPC(stream.Context(), "Mac desktop lease")
	defer endSpan(span, &rerr)
	ctx, done, err := p.begin(ctx)
	if err != nil {
		return err
	}
	defer done()
	mode := metadata.ValueFromIncomingContext(ctx, DesktopStreamHeader)
	if len(mode) != 0 && !slices.Equal(mode, []string{"1"}) {
		return status.Error(codes.InvalidArgument, "invalid Mac desktop stream mode")
	}
	req, err := receive(ctx, stream.Recv)
	if err != nil {
		return err
	}
	if req.WorkspaceRoot != "" && !ValidContainerRoot(req.WorkspaceRoot) {
		return status.Error(codes.InvalidArgument, "invalid Mac container workspace root")
	}
	m, _, err := p.lookup(req.Environment, req.State)
	if err != nil {
		return err
	}
	if req.WorkspaceRoot != "" && m.Provider != "lume" && m.Provider != "cua" {
		return status.Error(codes.FailedPrecondition, "Mac containers require a private managed Mac")
	}
	port, err := p.desktopPort(m)
	if err != nil {
		return err
	}
	ctx, g, release, err := p.acquireInteractiveGuest(ctx, req.Environment, req.State, req.Replay, req.Affinity, req.WorkspaceRoot != "")
	if err != nil {
		return err
	}
	defer func() { rerr = errors.Join(rerr, release()) }()
	if g.config.usesScopedCuaRoot() {
		if err := g.runPrivateSetup(ctx, configureScreenSharing); err != nil {
			return fmt.Errorf("enable Screen Sharing in the Mac VM: %w", err)
		}
	}
	if req.WorkspaceRoot != "" {
		defer func() { rerr = errors.Join(rerr, g.cleanupInteractiveWorkspace(ctx, req.WorkspaceRoot)) }()
		archive := &terminalArchive{ctx: ctx, recv: func() (*TerminalRequest, error) {
			frame, err := stream.Recv()
			if err != nil {
				return nil, err
			}
			if frame.ArchiveEnd {
				return &TerminalRequest{Message: &TerminalRequest_ArchiveEnd{ArchiveEnd: true}}, nil
			}
			if len(frame.Archive) == 0 {
				return nil, errors.New("unexpected Mac desktop workspace message")
			}
			return &TerminalRequest{Message: &TerminalRequest_Archive{Archive: frame.Archive}}, nil
		}}
		if err := g.stageInteractiveWorkspace(ctx, archive, req.WorkspaceRoot); err != nil {
			return err
		}
	}
	if err := g.openTunnel(ctx, fmt.Sprintf("127.0.0.1:%d", port)); err != nil {
		return err
	}
	if err := probeDesktop(ctx, g.socket); err != nil {
		if ctx.Err() != nil {
			return status.FromContextError(ctx.Err()).Err()
		}
		return status.Errorf(codes.Unavailable, "Mac Screen Sharing did not respond on port %d: %v. Check Screen Sharing in System Settings > General > Sharing in the Mac VM", port, err)
	}
	ready := &DesktopResponse{Id: g.id}
	if len(mode) != 0 {
		defer p.registerDesktopStream(ctx, g.id, g.socket)()
		if err := stream.SetHeader(metadata.Pairs(DesktopStreamHeader, "1")); err != nil {
			return err
		}
	} else {
		listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return err
		}
		serveCtx, cancel := context.WithCancel(ctx)
		serveDone := make(chan struct{})
		go func() {
			defer close(serveDone)
			serveDesktop(serveCtx, listener, func(ctx context.Context, viewer *net.TCPConn) {
				proxyDesktop(ctx, viewer, g.socket)
			})
		}()
		defer func() {
			cancel()
			<-serveDone
		}()
		ready.Port = uint32(listener.Addr().(*net.TCPAddr).Port)
	}
	if ssh, ok := stream.(interface{ desktopLogin(string, []byte, error) }); ok {
		ssh.desktopLogin(p.readDesktopCredentials(g))
	} else if handler := p.desktopCredentials; handler != nil {
		handler(p.readDesktopCredentials(g))
	}
	if err := send(ctx, func() error { return stream.Send(ready) }); err != nil {
		return err
	}
	return waitForRelease(ctx, stream.Recv)
}

func (p *Provider) registerDesktopStream(ctx context.Context, id, path string) func() {
	ctx, cancel := context.WithCancel(ctx)
	p.mu.Lock()
	p.connections[id] = leaseSocket{ctx: ctx, desktopPath: path}
	p.mu.Unlock()
	return func() {
		cancel()
		p.mu.Lock()
		delete(p.connections, id)
		p.mu.Unlock()
	}
}

const configureScreenSharing = `
set -eu
/usr/bin/defaults write /Library/Preferences/com.apple.RemoteManagement VNCLegacyConnectionsEnabled -bool false
/usr/bin/defaults write /Library/Preferences/com.apple.RemoteManagement ScreenSharingReqPermEnabled -bool false
/bin/rm -f /Library/Preferences/com.apple.VNCSettings.txt
sharing_group=com.apple.access_screensharing
if /usr/sbin/dseditgroup -o read "$sharing_group" >/dev/null 2>&1; then
  /usr/sbin/dseditgroup -o delete -q "$sharing_group"
fi
/usr/sbin/dseditgroup -o create "$sharing_group"
/usr/sbin/dseditgroup -o edit -a ` + cuaGuestUser + ` -t user "$sharing_group"
/bin/launchctl enable system/com.apple.screensharing
if ! /bin/launchctl print system/com.apple.screensharing >/dev/null 2>&1; then
  /bin/launchctl bootstrap system /System/Library/LaunchDaemons/com.apple.screensharing.plist
fi
`

func (p *Provider) desktopPort(m machine) (uint16, error) {
	if m.DesktopPort != 0 {
		return m.DesktopPort, nil
	}
	if p.useDefault {
		return 5900, nil
	}
	return 0, status.Error(codes.FailedPrecondition, "set desktopPort to the Screen Sharing port in the Mac configuration")
}

const (
	desktopReadyTimeout = 75 * time.Second
	desktopProbeTimeout = 5 * time.Second
	desktopProbeDelay   = 500 * time.Millisecond
	rfbBannerPattern    = "RFB 000.000\n"
)

var errDesktopBanner = errors.New("the configured port did not return a VNC protocol banner")

func probeDesktop(ctx context.Context, socket string) error {
	ready, cancel := context.WithTimeout(ctx, desktopReadyTimeout)
	defer cancel()
	// SSH can accept a forwarded connection before Screen Sharing listens.
	for {
		err := readDesktopBanner(ready, socket)
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		if err == nil || !retryDesktopProbe(err) {
			return err
		}
		select {
		case <-ready.Done():
			if cause := context.Cause(ctx); cause != nil {
				return cause
			}
			return fmt.Errorf("waiting for Screen Sharing: %w (last probe: %w)", context.Cause(ready), err)
		case <-time.After(desktopProbeDelay):
		}
	}
}

func retryDesktopProbe(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, os.ErrNotExist) {
		return true
	}
	var networkErr net.Error
	return errors.As(err, &networkErr) && networkErr.Timeout()
}

func readDesktopBanner(ctx context.Context, socket string) error {
	ctx, cancel := context.WithTimeout(ctx, desktopProbeTimeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	var banner [len(rfbBannerPattern)]byte
	for read := 0; read < len(banner); {
		n, err := io.ReadAtLeast(conn, banner[read:], 1)
		if err != nil {
			if cause := context.Cause(ctx); cause != nil {
				return cause
			}
			return err
		}
		for i := read; i < read+n; i++ {
			expected, actual := rfbBannerPattern[i], banner[i]
			if expected == '0' {
				if actual < '0' || actual > '9' {
					return errDesktopBanner
				}
			} else if actual != expected {
				return errDesktopBanner
			}
		}
		read += n
	}
	return nil
}

func serveDesktop(ctx context.Context, listener *net.TCPListener, handle func(context.Context, *net.TCPConn)) {
	ctx, cancel := context.WithCancel(ctx)
	var active sync.WaitGroup
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer func() {
		cancel()
		stop()
		_ = listener.Close()
		active.Wait()
	}()
	for {
		conn, err := listener.AcceptTCP()
		if err != nil {
			return
		}
		active.Go(func() {
			defer conn.Close()
			stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
			defer stop()
			handle(ctx, conn)
		})
	}
}

func proxyDesktop(ctx context.Context, conn *net.TCPConn, socket string) {
	peer, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
	if err != nil {
		return
	}
	unix := peer.(*net.UnixConn)
	defer unix.Close()
	stop := context.AfterFunc(ctx, func() { _ = unix.Close() })
	defer stop()
	var copies sync.WaitGroup
	copies.Go(func() {
		_, _ = io.Copy(unix, conn)
		_ = unix.CloseWrite()
	})
	_, _ = io.Copy(conn, unix)
	_ = conn.CloseWrite()
	copies.Wait()
}
