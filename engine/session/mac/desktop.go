package mac

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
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
	req, err := receive(ctx, stream.Recv)
	if err != nil {
		return err
	}
	m, _, err := p.lookup(req.Environment, req.State)
	if err != nil {
		return err
	}
	if m.DesktopPort == 0 {
		return status.Error(codes.FailedPrecondition, "set desktopPort to the Screen Sharing port in the Mac configuration")
	}
	g, err := p.allocate(ctx, req.Environment, req.State, req.Replay, true)
	if err != nil {
		return err
	}
	defer func() { rerr = errors.Join(rerr, g.release(ctx)) }()
	if err := g.openTunnel(ctx, fmt.Sprintf("127.0.0.1:%d", m.DesktopPort)); err != nil {
		return err
	}
	if err := probeDesktop(ctx, g.socket); err != nil {
		return status.Errorf(codes.Unavailable, "Mac Screen Sharing did not respond on port %d: %v", m.DesktopPort, err)
	}
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		serveDesktop(ctx, listener, g.socket)
	}()
	defer func() {
		cancel()
		<-serveDone
	}()
	port := uint32(listener.Addr().(*net.TCPAddr).Port)
	if err := send(ctx, func() error { return stream.Send(&DesktopResponse{Port: port, Id: g.id}) }); err != nil {
		return err
	}
	return waitForRelease(ctx, stream.Recv)
}

var rfbBanner = regexp.MustCompile(`^RFB [0-9]{3}\.[0-9]{3}\n$`)

func probeDesktop(ctx context.Context, socket string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	var banner [12]byte
	if _, err := io.ReadFull(conn, banner[:]); err != nil {
		return fmt.Errorf("enable Screen Sharing on the Mac and check SSH forwarding: %w", err)
	}
	if !rfbBanner.Match(banner[:]) {
		return errors.New("the configured port did not return a VNC protocol banner")
	}
	return nil
}

func serveDesktop(ctx context.Context, listener *net.TCPListener, socket string) {
	var active sync.WaitGroup
	defer active.Wait()
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stop()
	for {
		conn, err := listener.AcceptTCP()
		if err != nil {
			return
		}
		active.Go(func() { proxyDesktop(ctx, conn, socket) })
	}
}

func proxyDesktop(ctx context.Context, conn *net.TCPConn, socket string) {
	defer conn.Close()
	peer, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
	if err != nil {
		return
	}
	unix := peer.(*net.UnixConn)
	defer unix.Close()
	stop := context.AfterFunc(ctx, func() {
		_ = conn.Close()
		_ = unix.Close()
	})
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
