package engineutil

import (
	"net"
	"sync"
)

// connTrackingListener records the connections its listener accepts, so the
// ones still open can all be closed together.
//
// http.Server.Close does not close a hijacked connection, because the handler
// that hijacked it owns it from then on. A new session endpoint serves the
// session's attachables over such a connection, so closing the server leaves
// that connection open until its owner sees the peer close it, which is a
// network signal the exec's end does not guarantee.
type connTrackingListener struct {
	net.Listener

	mu     sync.Mutex
	conns  map[*trackedConn]struct{}
	closed bool
}

func newConnTrackingListener(l net.Listener) *connTrackingListener {
	return &connTrackingListener{Listener: l, conns: map[*trackedConn]struct{}{}}
}

func (l *connTrackingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		// closeOpenConns already ran, so no connection may outlive it.
		conn.Close()
		return nil, net.ErrClosed
	}
	tc := &trackedConn{Conn: conn, listener: l}
	l.conns[tc] = struct{}{}
	return tc, nil
}

// closeOpenConns closes every accepted connection that is still open, makes
// Accept refuse new ones, and returns how many connections it closed.
func (l *connTrackingListener) closeOpenConns() int {
	l.mu.Lock()
	l.closed = true
	open := make([]*trackedConn, 0, len(l.conns))
	for tc := range l.conns {
		open = append(open, tc)
	}
	l.mu.Unlock()

	for _, tc := range open {
		tc.Close()
	}
	return len(open)
}

type trackedConn struct {
	net.Conn
	listener *connTrackingListener
}

func (c *trackedConn) Close() error {
	c.listener.mu.Lock()
	delete(c.listener.conns, c)
	c.listener.mu.Unlock()
	return c.Conn.Close()
}
