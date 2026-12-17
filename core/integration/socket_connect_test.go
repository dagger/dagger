package core

// These tests cover connections that a client opens to a socket, through the
// Go SDK's core/socket package.

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"time"

	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"

	"dagger.io/dagger/core"
	"dagger.io/dagger/core/socket"
)

func (ServiceSuite) TestSocketConnectRefused(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	port := freeHostPort(t)
	service := core.NewQuery(c).Host().Service([]core.PortForward{{Backend: port, Protocol: core.NetworkProtocolTcp}})
	sock := service.EndpointByPort(port).Socket()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	conn, err := socket.Dial(ctx, sock, socket.WithClient(c))
	if conn != nil {
		conn.Close()
	}
	require.ErrorContains(t, err, "refused")
}

func (ServiceSuite) TestSocketConnectImagePort(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	q := core.NewQuery(c)
	image := q.Container().From(busyboxImage).WithExposedPort(8080).AsTarball()
	svc := q.Container().Import(image).AsService(core.ContainerAsServiceOpts{Args: []string{"sh", "-c", "sleep 1; exec httpd -f -p 8080"}})
	conn, err := socket.Dial(ctx, svc.EndpointByPort(8080).Socket(), socket.WithClient(c))
	require.NoError(t, err)
	require.NoError(t, conn.Close())
}

func (ServiceSuite) TestSocketConnectServiceTCP(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	sock := core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"apk", "add", "--no-cache", "socat"}).
		WithExposedPort(7000).
		AsService(core.ContainerAsServiceOpts{Args: []string{"socat", "TCP-LISTEN:7000,fork,reuseaddr", "EXEC:cat"}}).
		EndpointByPort(7000).
		Socket()

	for range 2 {
		conn, err := socket.Dial(ctx, sock, socket.WithClient(c))
		require.NoError(t, err)
		_, err = conn.Write([]byte("hello"))
		require.NoError(t, err)
		require.NoError(t, conn.CloseWrite())
		out, err := io.ReadAll(conn)
		require.NoError(t, err)
		require.Equal(t, "hello", string(out))
		require.NoError(t, conn.Close())
	}
}

func (ServiceSuite) TestSocketConnectStdioServer(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	ctr := core.NewQuery(c).Container().From(alpineImage)

	for _, tc := range []struct {
		name    string
		disable bool
		want    string
	}{
		{"Dagger access by default", false, "enabled"},
		{"Dagger access disabled", true, "disabled"},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			sock := ctr.AsStdioServer(core.ContainerAsStdioServerOpts{
				Args:                  []string{"sh", "-c", `if [ -n "$DAGGER_SESSION_PORT" ]; then echo enabled; else echo disabled; fi`},
				DisableDaggerInDagger: tc.disable,
			}).Socket()
			conn, err := socket.Dial(ctx, sock, socket.WithClient(c))
			require.NoError(t, err)
			defer conn.Close()
			out, err := io.ReadAll(conn)
			require.NoError(t, err)
			require.Equal(t, tc.want+"\n", string(out))
		})
	}

	t.Run("stdin and stdout", func(ctx context.Context, t *testctx.T) {
		sock := ctr.AsStdioServer(core.ContainerAsStdioServerOpts{Args: []string{"tr", "a-z", "A-Z"}}).Socket()
		conn, err := socket.Dial(ctx, sock, socket.WithClient(c))
		require.NoError(t, err)
		defer conn.Close()
		_, err = conn.Write([]byte("hello"))
		require.NoError(t, err)
		require.NoError(t, conn.CloseWrite())
		out, err := io.ReadAll(conn)
		require.NoError(t, err)
		require.Equal(t, "HELLO", string(out))
	})

	t.Run("exit code aborts", func(ctx context.Context, t *testctx.T) {
		sock := ctr.AsStdioServer(core.ContainerAsStdioServerOpts{Args: []string{"sh", "-c", "echo partial; exit 3"}}).Socket()
		conn, err := socket.Dial(ctx, sock, socket.WithClient(c))
		require.NoError(t, err)
		defer conn.Close()
		out, err := io.ReadAll(conn)
		require.Equal(t, "partial\n", string(out))
		var st *socket.StatusError
		require.True(t, errors.As(err, &st), "error: %v", err)
	})
}

func (ServiceSuite) TestSocketBackpressure(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	ctr := core.NewQuery(c).Container().From(alpineImage)
	slow := ctr.AsStdioServer(core.ContainerAsStdioServerOpts{Args: []string{"sleep", "60"}}).Socket()
	blocked, err := socket.Dial(ctx, slow, socket.WithClient(c))
	require.NoError(t, err)
	defer blocked.Close()

	// A process that never reads stdin must eventually block the writer.
	require.NoError(t, blocked.SetWriteDeadline(time.Now().Add(2*time.Second)))
	payload := make([]byte, 8<<20)
	n, err := blocked.Write(payload)
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	require.Positive(t, n)
	require.Less(t, n, len(payload))

	// The same session still has to serve other sockets.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	fast := ctr.AsStdioServer(core.ContainerAsStdioServerOpts{Args: []string{"cat"}}).Socket()
	conn, err := socket.Dial(ctx, fast, socket.WithClient(c))
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))
	_, err = io.WriteString(conn, "hello")
	require.NoError(t, err)
	require.NoError(t, conn.CloseWrite())
	out, err := io.ReadAll(conn)
	require.NoError(t, err)
	require.Equal(t, "hello", string(out))
}

func (ServiceSuite) TestSocketForward(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	sock := core.NewQuery(c).Container().From(alpineImage).
		AsStdioServer(core.ContainerAsStdioServerOpts{Args: []string{"cat"}}).Socket()

	for _, shutdown := range []string{"cancel context", "close listener"} {
		t.Run(shutdown, func(ctx context.Context, t *testctx.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			defer ln.Close()
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				done <- socket.Forward(ctx, ln, sock, socket.WithClient(c))
			}()

			dial := func() *net.TCPConn {
				conn, err := net.DialTimeout("tcp", ln.Addr().String(), 10*time.Second)
				require.NoError(t, err)
				t.Cleanup(func() { conn.Close() })
				require.NoError(t, conn.SetDeadline(time.Now().Add(time.Minute)))
				return conn.(*net.TCPConn)
			}

			// Keep the first client connected while the second finishes.
			first := dial()
			checkFirst := func(msg string) {
				t.Helper()
				_, err := io.WriteString(first, msg)
				require.NoError(t, err)
				buf := make([]byte, len(msg))
				_, err = io.ReadFull(first, buf)
				require.NoError(t, err)
				require.Equal(t, msg, string(buf))
			}
			checkFirst("one")

			second := dial()
			_, err = io.WriteString(second, "two")
			require.NoError(t, err)
			require.NoError(t, second.CloseWrite())
			out, err := io.ReadAll(second)
			require.NoError(t, err)
			require.Equal(t, "two", string(out))
			checkFirst("still connected")

			if shutdown == "cancel context" {
				cancel()
			} else {
				require.NoError(t, ln.Close())
			}
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(10 * time.Second):
				t.Fatal("socket.Forward did not stop")
			}
			require.NoError(t, first.SetReadDeadline(time.Now().Add(5*time.Second)))
			_, err = first.Read(make([]byte, 1))
			require.ErrorIs(t, err, io.EOF)
		})
	}
}
