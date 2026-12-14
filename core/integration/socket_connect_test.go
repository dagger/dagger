package core

// These tests cover connections that a client opens to a socket, through the
// Go SDK's core/socket package.

import (
	"context"
	"errors"
	"io"

	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"

	"dagger.io/dagger/core"
	"dagger.io/dagger/core/socket"
)

func (ServiceSuite) TestSocketConnectServiceTCP(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	sock := core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"apk", "add", "--no-cache", "socat"}).
		WithExposedPort(7000).
		AsService(core.ContainerAsServiceOpts{Args: []string{"socat", "TCP-LISTEN:7000,fork,reuseaddr", "EXEC:cat"}}).
		Endpoint("tcp-7000").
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
