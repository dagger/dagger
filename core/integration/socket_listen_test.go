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
		target, err := q.SocketListener(ctx)
		require.NoError(t, err)
		ln, err := socket.Listen(ctx, target, socket.WithClient(c))
		require.NoError(t, err)
		server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, reply)
		}), ReadHeaderTimeout: 10 * time.Second}
		t.Cleanup(func() { server.Close(); ln.Close() })
		go func() { _ = server.Serve(ln) }()
		return target.Socket()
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

func (ServiceSuite) TestSocketListenClientHalfCloseFirst(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	opts := socket.WithClient(c)
	listener, err := core.NewQuery(c).SocketListener(ctx)
	require.NoError(t, err)
	ln, err := socket.Listen(ctx, listener, opts)
	require.NoError(t, err)
	defer ln.Close()
	client, err := socket.Dial(ctx, listener.Socket(), opts)
	require.NoError(t, err)
	defer client.Close()
	conn, err := ln.Accept()
	require.NoError(t, err)
	server := conn.(socket.Conn)
	defer server.Close()
	deadline := time.Now().Add(10 * time.Second)
	require.NoError(t, client.SetDeadline(deadline))
	require.NoError(t, server.SetDeadline(deadline))
	require.NoError(t, client.CloseWrite())
	_, err = io.ReadAll(server)
	require.NoError(t, err)
	_, err = io.WriteString(server, "reply")
	require.NoError(t, err)
	require.NoError(t, server.CloseWrite())
	// The server still owns its connection until after the client sees EOF.
	b, err := io.ReadAll(client)
	require.NoError(t, err)
	require.Equal(t, "reply", string(b))
	require.NoError(t, server.Close())
	require.NoError(t, client.Close())
}

func (ServiceSuite) TestSocketListenHalfClose(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	opts := socket.WithClient(c)
	target, err := core.NewQuery(c).SocketListener(ctx)
	require.NoError(t, err)
	sock := target.Socket()
	before, err := sock.ID(ctx)
	require.NoError(t, err)
	id, err := target.ID(ctx)
	require.NoError(t, err)
	require.NotEqual(t, before, id)

	// Bypass the typed SDK. A socket ID cannot be used to register a server.
	_, err = socket.Listen(ctx, core.Loaded[*core.SocketListener](core.NewQuery(c), before), opts)
	require.ErrorContains(t, err, "expected SocketListener ID, got Socket")
	_, err = socket.Dial(ctx, core.Loaded[*core.Socket](core.NewQuery(c), id), opts)
	require.ErrorContains(t, err, "expected Socket ID, got SocketListener")
	got, err := target.Socket().ID(ctx)
	require.NoError(t, err)
	require.Equal(t, before, got)
	ln, err := socket.Listen(ctx, target, opts)
	require.NoError(t, err)
	defer ln.Close()
	got, err = target.ID(ctx)
	require.NoError(t, err)
	require.Equal(t, id, got)
	_, err = socket.Listen(ctx, target, opts)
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
	next, err := socket.Listen(ctx, core.Loaded[*core.SocketListener](core.NewQuery(c), id), opts)
	require.NoError(t, err)
	require.NoError(t, next.Close())
}

func (ServiceSuite) TestSocketNoServer(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	listener, err := core.NewQuery(c).SocketListener(ctx)
	require.NoError(t, err)
	_, err = socket.Dial(ctx, listener.Socket(), socket.WithClient(c))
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

func socketTestModule(ctx context.Context, t *testctx.T, entrypoint string) *core.Container {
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
	if entrypoint == "go" || entrypoint == "builtin" {
		goMod := `module dagger/tiny

go 1.27

require dagger.io/dagger v1.0.0-beta.33
`
		base := goGitBase(t, c).WithFile("dispatch", binary)
		if entrypoint == "go" {
			// Use the client library under test until the next release includes it.
			// The built-in SDK takes the library from its own pin, as a user's module does.
			base = base.WithDirectory("tiny/client", code.Directory("sdk/go"))
			goMod += "replace dagger.io/dagger => ./client\n"
		}
		base = base.
			WithNewFile("tiny/go.mod", goMod).
			WithNewFile("tiny/main.go", `package main

import (
	"context"
	"fmt"
	"net/http"
	"sync/atomic"

	"dagger.io/dagger/core"
	"dagger.io/dagger/core/socket"
)

type Tiny struct{}

func (*Tiny) Web() *Simulator { return &Simulator{Prefix: "web"} }

type Simulator struct{ Prefix string }

func (s *Simulator) Serve(ctx context.Context, listener *core.SocketListener) error {
	ln, err := socket.Listen(ctx, listener)
	if err != nil {
		return err
	}
	defer ln.Close()
	var calls atomic.Int32
	return http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, "%s%d", s.Prefix, calls.Add(1))
	}))
}
`)
		if entrypoint == "builtin" {
			return base.WithNewFile("dagger.toml", "[modules.tiny]\nsource = \"tiny\"\n").
				WithNewFile("tiny/dagger.json", `{"name":"tiny","engineVersion":"v1.0.0-beta.33","sdk":{"source":"go"}}`)
		}
		return base.WithNewFile("dagger.toml", `[modules.go-sdk]
source = "github.com/dagger/go-sdk@v1.13.0"
[sdks.go]
module = "go-sdk"
[sdks.go.scopes.tiny]
is-module = true
[sdks.go.scopes.tiny.settings]
targetVersion = "v1.0.0-beta.33"
[modules.tiny]
source = "tiny"
`).WithExec([]string{"dagger", "generate", "-y"})
	}
	// Dang entrypoints select their API version in dang.toml. The default
	// predates SocketListener.
	return goGitBase(t, c).
		WithNewFile("dagger.toml", "[modules.tiny]\nsource = \"tiny\"\n").
		WithNewFile("tiny/dagger-module.toml", "name = \"tiny\"\n[entrypoint]\nkind = \"dang\"\nsource = \"entrypoint\"\n").
		WithNewFile("tiny/entrypoint/dang.toml", "[imports.Dagger]\ndagger = \"v1.0.0-beta.33\"\n").
		WithFile("tiny/dispatch", binary).
		WithFile("tiny/entrypoint/main.dang", code.File("core/integration/testdata/nested-socket/"+entrypoint))
}

// The constructor and method run in separate processes. The only state
// passed between them is the listener ID in the module object.
func (ServiceSuite) TestSocketListenAcrossModuleCalls(ctx context.Context, t *testctx.T) {
	out, err := socketTestModule(ctx, t, "main.dang").
		With(daggerCallAt("tiny", "serve")).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "nested", strings.TrimSpace(out))
}

func (ServiceSuite) TestSocketServerGoModule(ctx context.Context, t *testctx.T) {
	for _, sdk := range []string{"go", "builtin"} {
		t.Run(sdk, func(ctx context.Context, t *testctx.T) {
			out, err := socketTestModule(ctx, t, sdk).WithExec([]string{"dagger", "api", "with-session", "./dispatch", "client", "direct"}).Stdout(ctx)
			require.NoError(t, err)
			require.Equal(t, "web1web2web3", strings.TrimSpace(out))
		})
	}
}

func (ServiceSuite) TestSocketServer(ctx context.Context, t *testctx.T) {
	for _, tc := range []struct{ first, want string }{
		{"service", "web1web2"},
		{"direct", "web1web2web3"},
	} {
		t.Run(tc.first, func(ctx context.Context, t *testctx.T) {
			out, err := socketTestModule(ctx, t, "server.dang").
				WithExec([]string{"dagger", "api", "with-session", "./tiny/dispatch", "client", tc.first}).Stdout(ctx)
			require.NoError(t, err)
			require.Equal(t, tc.want, strings.TrimSpace(out))
		})
	}
}
