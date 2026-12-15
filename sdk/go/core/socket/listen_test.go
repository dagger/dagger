package socket

import (
	"context"
	"os"
	"testing"
	"time"

	"dagger.io/dagger/engineconn/streams"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// The peer opens a connection and never reads the response. Closing the
// accepted connection must let the RPC handler return without peer help.
func TestCloseAcceptedBlockedSend(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	l := &listener{ctx: ctx, incoming: make(chan *conn)}
	done := make(chan error, 1)
	client := testClient(t, func(_ string, stream streams.Socket_ConnectServer) error {
		err := l.Connect(stream)
		done <- err
		return err
	})
	cc, err := client.GRPCConn()
	require.NoError(t, err)
	rpcCtx := metadata.AppendToOutgoingContext(ctx, streams.SocketIDMetaKey, "blocked")
	stream, err := streams.NewSocketClient(cc).Connect(rpcCtx)
	require.NoError(t, err)
	require.NoError(t, waitConnected(stream))
	conn, err := l.Accept()
	require.NoError(t, err)
	require.NoError(t, conn.SetWriteDeadline(time.Now().Add(300*time.Millisecond)))
	n, err := conn.Write(make([]byte, 8<<20))
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	require.Positive(t, n)
	require.NoError(t, conn.Close())
	select {
	case err := <-done:
		require.Equal(t, codes.DeadlineExceeded, status.Code(err))
	case <-time.After(2 * time.Second):
		t.Fatal("listener handler blocked after Close")
	}
}
