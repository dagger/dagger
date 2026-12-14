package core

import (
	"context"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"

	"dagger.io/dagger/core"
	"dagger.io/dagger/core/socket"
)

func (ServiceSuite) TestSocketListen(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	q := core.NewQuery(c)
	listen := func(reply string) *core.Socket {
		t.Helper()
		sock := q.NativeSocket()
		ln, err := socket.Listen(ctx, sock, socket.WithClient(c))
		require.NoError(t, err)
		server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, reply)
		}), ReadHeaderTimeout: 10 * time.Second}
		t.Cleanup(func() { server.Close(); ln.Close() })
		go func() { _ = server.Serve(ln) }()
		return ln.Socket
	}
	a, b := listen("one"), listen("two")
	id1, err := a.ID(ctx)
	require.NoError(t, err)
	id2, err := b.ID(ctx)
	require.NoError(t, err)
	require.NotEqual(t, id1, id2)
	app := q.Service().WithEndpoint("a", a.AsServiceEndpoint().WithTCPPort(8000)).
		WithEndpoint("b", b.AsServiceEndpoint().WithTCPPort(8001))
	out, err := q.Container().From(alpineImage).WithServiceBinding("app", app).
		WithExec([]string{"sh", "-ec", "wget -qO- http://app:8000; wget -qO- http://app:8001; wget -qO- http://app:8000"}).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "onetwoone", out)
	out, err = socatContainer(c).WithUnixSocket("/run/web.sock", b).
		WithExec([]string{"sh", "-c", `printf 'GET / HTTP/1.0\r\n\r\n' | socat -t5 - UNIX-CONNECT:/run/web.sock`}).Stdout(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "two")
}

func (ServiceSuite) TestSocketListenHalfClose(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	opts := socket.WithClient(c)
	sock := core.NewQuery(c).NativeSocket()
	id, err := sock.ID(ctx)
	require.NoError(t, err)
	ln, err := socket.Listen(ctx, sock, opts)
	require.NoError(t, err)
	defer ln.Close()
	got, err := sock.ID(ctx)
	require.NoError(t, err)
	require.Equal(t, id, got)
	_, err = socket.Listen(ctx, sock, opts)
	require.ErrorContains(t, err, "already has a listener")
	dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	client, err := socket.Dial(dialCtx, sock, opts)
	require.NoError(t, err)
	defer client.Close()
	accepted, err := ln.Accept()
	require.NoError(t, err)
	defer accepted.Close()
	server := accepted.(socket.Conn)
	require.NoError(t, server.SetDeadline(time.Now().Add(10*time.Second)))
	require.NoError(t, client.SetDeadline(time.Now().Add(10*time.Second)))
	_, err = server.Write([]byte("ready"))
	require.NoError(t, err)
	require.NoError(t, server.CloseWrite())
	data, err := io.ReadAll(client)
	require.NoError(t, err)
	require.Equal(t, "ready", string(data))
	_, err = client.Write([]byte("reply"))
	require.NoError(t, err)
	require.NoError(t, client.CloseWrite())
	data, err = io.ReadAll(server)
	require.NoError(t, err)
	require.Equal(t, "reply", string(data))
	require.NoError(t, ln.Close())
	_, err = socket.Dial(dialCtx, sock, opts)
	require.ErrorContains(t, err, "no server")
	next, err := socket.Listen(ctx, core.Loaded[*core.Socket](core.NewQuery(c), id), opts)
	require.NoError(t, err)
	require.NoError(t, next.Close())
}

func (ServiceSuite) TestSocketNoServer(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	_, err := socket.Dial(ctx, core.NewQuery(c).NativeSocket(), socket.WithClient(c))
	require.ErrorContains(t, err, "native socket: no server")
}

// In an exec, the engine serves the session port itself.
func (ServiceSuite) TestSocketListenNested(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	q := core.NewQuery(c)
	repo, err := filepath.Abs("../..")
	require.NoError(t, err)
	code := q.Host().Directory(repo, core.HostDirectoryOpts{
		Include: []string{"core/integration/testdata/nested-socket/", "sdk/go/", "go.mod", "go.sum"},
	})
	out, err := q.Container().From(golangImage).With(goCache(c)).
		WithMountedDirectory("/src", code).WithWorkdir("/src").
		WithExec([]string{"go", "run", "./core/integration/testdata/nested-socket/"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "nested", out)
}

// The constructor and method run in separate processes. The only state
// passed between them is the native socket ID in the module object.
func (ServiceSuite) TestSocketListenAcrossModuleCalls(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	q := core.NewQuery(c)
	repo, err := filepath.Abs("../..")
	require.NoError(t, err)
	code := q.Host().Directory(repo, core.HostDirectoryOpts{
		Include: []string{"core/integration/testdata/nested-socket/", "sdk/go/", "go.mod", "go.sum"},
	})
	binary := q.Container().From(golangImage).With(goCache(c)).
		WithMountedDirectory("/src", code).WithWorkdir("/src").
		WithEnvVariable("CGO_ENABLED", "0").
		WithExec([]string{"go", "build", "-o", "/dispatch", "./core/integration/testdata/nested-socket/"}).File("/dispatch")
	out, err := goGitBase(t, c).
		WithNewFile("dagger.toml", "[modules.tiny]\nsource = \"tiny\"\n").
		WithNewFile("tiny/dagger-module.toml", "name = \"tiny\"\n[entrypoint]\nkind = \"dang\"\nsource = \"entrypoint\"\n").
		WithFile("tiny/dispatch", binary).
		WithFile("tiny/entrypoint/main.dang", code.File("core/integration/testdata/nested-socket/main.dang")).
		With(daggerCallAt("tiny", "serve")).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "nested", strings.TrimSpace(out))
}
