package engineutil

import (
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestConnTrackingListenerClosesOpenConns(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	l := newConnTrackingListener(inner)
	t.Cleanup(func() { l.Close() })

	// connect returns the dialing end and the end the listener accepted.
	connect := func() (client, server net.Conn) {
		client, err := net.Dial("tcp", l.Addr().String())
		require.NoError(t, err)
		t.Cleanup(func() { client.Close() })
		server, err = l.Accept()
		require.NoError(t, err)
		return client, server
	}
	requirePeerClosed := func(client net.Conn) {
		require.NoError(t, client.SetReadDeadline(time.Now().Add(10*time.Second)))
		_, err := client.Read(make([]byte, 1))
		require.ErrorIs(t, err, io.EOF)
	}

	openClient, _ := connect()
	_, closedByOwner := connect()
	require.NoError(t, closedByOwner.Close())

	// Only the connection its owner left open counts and gets closed.
	require.Equal(t, 1, l.closeOpenConns())
	requirePeerClosed(openClient)

	// Once closed, the listener accepts no connection that could outlive that.
	lateClient, err := net.Dial("tcp", l.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { lateClient.Close() })
	_, err = l.Accept()
	require.ErrorIs(t, err, net.ErrClosed)
	requirePeerClosed(lateClient)
	require.Equal(t, 0, l.closeOpenConns())
}
