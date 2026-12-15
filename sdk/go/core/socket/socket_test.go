package socket

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"

	"dagger.io/dagger"
	"dagger.io/dagger/engineconn"
	"dagger.io/dagger/engineconn/streams"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type socketServer struct {
	streams.UnimplementedSocketServer
	connect func(string, streams.Socket_ConnectServer) error
}

func (s *socketServer) Connect(stream streams.Socket_ConnectServer) error {
	ids := metadata.ValueFromIncomingContext(stream.Context(), streams.SocketIDMetaKey)
	if len(ids) != 1 {
		return status.Error(codes.InvalidArgument, "missing socket ID")
	}
	return s.connect(ids[0], stream)
}

// Exercise the same HTTP/2 handler and session port as the engine and CLI.
func testClient(t *testing.T, connect func(string, streams.Socket_ConnectServer) error) *dagger.Client {
	t.Helper()
	server := grpc.NewServer()
	streams.RegisterSocketServer(server, &socketServer{connect: connect})
	session := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token, _, ok := r.BasicAuth(); !ok || token != "test-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		server.ServeHTTP(w, r)
	}))
	session.Config.Protocols = new(http.Protocols)
	session.Config.Protocols.SetUnencryptedHTTP2(true)
	// As in engine.SessionHTTP2Config, allow more than one stream window.
	session.Config.HTTP2 = &http.HTTP2Config{MaxReceiveBufferPerConnection: 2 << 20}
	session.Start()
	t.Cleanup(session.Close)
	t.Cleanup(server.Stop)

	t.Setenv("DAGGER_SESSION_PORT", strconv.Itoa(session.Listener.Addr().(*net.TCPAddr).Port))
	t.Setenv("DAGGER_SESSION_TOKEN", "test-token")
	conn, ok, err := engineconn.FromSessionEnv()
	require.NoError(t, err)
	require.True(t, ok)
	client, err := dagger.Connect(t.Context(), dagger.WithConn(conn))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	return client
}

func connected(stream streams.Socket_ConnectServer) error {
	return stream.SendHeader(metadata.Pairs(streams.SocketConnectedMetaKey, "true"))
}

func TestBackpressure(t *testing.T) {
	resume := make(chan struct{})
	client := testClient(t, func(id string, stream streams.Socket_ConnectServer) error {
		if err := connected(stream); err != nil {
			return err
		}
		if id == "slow" {
			select {
			case <-resume:
			case <-stream.Context().Done():
				return stream.Context().Err()
			}
		}
		var size int
		for {
			msg, err := stream.Recv()
			if err == io.EOF {
				return stream.Send(&streams.ConnectionData{Data: []byte(strconv.Itoa(size))})
			}
			if err != nil {
				return err
			}
			size += len(msg.Data)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	slow, err := dial(ctx, client, "slow")
	require.NoError(t, err)
	defer slow.Close()
	payload := bytes.Repeat([]byte("a"), 8<<20)
	require.NoError(t, slow.SetWriteDeadline(time.Now().Add(500*time.Millisecond)))
	n, err := slow.Write(payload)
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	require.Positive(t, n)
	require.Less(t, n, len(payload))

	// The stalled stream must not prevent another RPC on the same channel.
	fast, err := dial(ctx, client, "fast")
	require.NoError(t, err)
	defer fast.Close()
	require.NoError(t, fast.SetDeadline(time.Now().Add(5*time.Second)))
	_, err = fast.Write([]byte("abc"))
	require.NoError(t, err)
	require.NoError(t, fast.CloseWrite())
	reply, err := io.ReadAll(fast)
	require.NoError(t, err)
	require.Equal(t, "3", string(reply))

	// Continue at the byte count returned by the timed-out Write.
	close(resume)
	require.NoError(t, slow.SetDeadline(time.Now().Add(10*time.Second)))
	_, err = slow.Write(payload[n:])
	require.NoError(t, err)
	require.NoError(t, slow.CloseWrite())
	reply, err = io.ReadAll(slow)
	require.NoError(t, err)
	require.Equal(t, strconv.Itoa(len(payload)), string(reply))
}

func TestServerHalfClose(t *testing.T) {
	resume := make(chan struct{})
	got := make(chan string, 1)
	client := testClient(t, func(_ string, stream streams.Socket_ConnectServer) error {
		if err := connected(stream); err != nil {
			return err
		}
		select {
		case <-resume:
		case <-stream.Context().Done():
			return stream.Context().Err()
		}
		if err := stream.Send(&streams.ConnectionData{CloseWrite: true}); err != nil {
			return err
		}
		msg, err := stream.Recv()
		if err != nil {
			return err
		}
		if _, err := stream.Recv(); err == io.EOF {
			got <- string(msg.Data)
		}
		return nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, err := dial(ctx, client, "half-close")
	require.NoError(t, err)
	defer conn.Close()
	cancel() // The dial context no longer owns the connection.
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(10*time.Millisecond)))
	_, err = conn.Read(make([]byte, 1))
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	close(resume)
	_, err = conn.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)
	_, err = conn.Write([]byte("reply"))
	require.NoError(t, err)
	require.NoError(t, conn.CloseWrite())
	// No out-of-band acknowledgment. Close must deliver the last write.
	require.NoError(t, conn.Close())
	select {
	case reply := <-got:
		require.Equal(t, "reply", reply)
	case <-time.After(5 * time.Second):
		t.Fatal("missing reply after half-close")
	}
	// Both halves are closed. The engine has acknowledged the reply.
	select {
	case <-conn.stream.Context().Done():
	case <-time.After(5 * time.Second):
		t.Fatal("RPC still open after both sides finished writing")
	}
}

func TestSocketStatus(t *testing.T) {
	client := testClient(t, func(id string, stream streams.Socket_ConnectServer) error {
		if id == "reject" {
			return status.Error(codes.Unavailable, "refused")
		}
		if err := connected(stream); err != nil {
			return err
		}
		return status.Error(codes.Aborted, "process failed")
	})
	_, err := dial(t.Context(), client, "reject")
	require.Equal(t, &StatusError{Code: int(codes.Unavailable), Message: "refused"}, err)
	conn, err := dial(t.Context(), client, "abort")
	require.NoError(t, err)
	defer conn.Close()
	_, err = io.ReadAll(conn)
	require.Equal(t, &StatusError{Code: int(codes.Aborted), Message: "process failed"}, err)
}

func TestCloseInterruptsWrite(t *testing.T) {
	started := make(chan struct{})
	client := testClient(t, func(_ string, stream streams.Socket_ConnectServer) error {
		if err := connected(stream); err != nil {
			return err
		}
		if _, err := stream.Recv(); err != nil {
			return err
		}
		close(started)
		<-stream.Context().Done()
		return stream.Context().Err()
	})
	conn, err := dial(t.Context(), client, "blocked")
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() {
		_, err := conn.Write(make([]byte, 8<<20))
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("server did not receive the first message")
	}
	require.NoError(t, conn.Close())
	select {
	case err := <-done:
		require.ErrorIs(t, err, net.ErrClosed)
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not unblock Write")
	}
}

func TestCloseAfterHalfCloseHonorsDeadline(t *testing.T) {
	client := testClient(t, func(_ string, stream streams.Socket_ConnectServer) error {
		if err := connected(stream); err != nil {
			return err
		}
		if err := stream.Send(&streams.ConnectionData{CloseWrite: true}); err != nil {
			return err
		}
		<-stream.Context().Done()
		return stream.Context().Err()
	})
	conn, err := dial(t.Context(), client, "stalled")
	require.NoError(t, err)
	_, err = io.ReadAll(conn)
	require.NoError(t, err)
	require.NoError(t, conn.CloseWrite())
	require.NoError(t, conn.SetWriteDeadline(time.Now().Add(100*time.Millisecond)))
	require.ErrorIs(t, conn.Close(), os.ErrDeadlineExceeded)
}
