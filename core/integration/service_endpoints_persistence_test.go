package core

import (
	"context"
	"crypto/rand"
	"io"
	"net"
	"strings"
	"time"

	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/dagger/internal/testutil"
)

// A service made of endpoints, a binding of it, a HostTunnel, and a
// Host.service endpoint survive an engine restart.
func (CachePersistenceSuite) TestServiceEndpointsSurviveRestart(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	stateKey := "persist-service-endpoints-" + rand.Text()
	const gc = "1000000000000000"

	start := func(t *testctx.T) (*core.Service, *core.HostTunnel, *dagger.Client) {
		t.Helper()
		upstream := devEngineContainerAsService(devEngineContainerWithStateKey(c, stateKey,
			engineWithConfig(ctx, t, engineConfigWithEnabled(true), engineConfigWithGC(gc, "0", gc, "0"))))
		tunnel, endpoint, err := startTunnelURL(ctx, core.NewQuery(c), upstream, 0, "tcp")
		require.NoError(t, err)
		engineClient, err := dagger.Connect(ctx,
			dagger.WithRunnerHost(endpoint),
			dagger.WithLogOutput(testutil.ClientLogOutput(t)))
		require.NoError(t, err)
		return upstream, tunnel, engineClient
	}
	stop := func(t *testctx.T, upstream *core.Service, tunnel *core.HostTunnel, engineClient *dagger.Client) {
		t.Helper()
		require.NoError(t, engineClient.Close())
		_, err := upstream.Stop(ctx)
		require.NoError(t, err)
		require.NoError(t, tunnel.Stop(ctx))
	}

	type output struct{ service, count, url, client string }

	// composite is a web server with a random file, plus a stdio server.
	composite := func(q *core.Query) *core.Service {
		web := q.Container().From(busyboxImage).
			WithExec([]string{"sh", "-ec", "mkdir -p /work; head -c 32 /dev/urandom | sha256sum | cut -d' ' -f1 > /work/r.txt"}).
			WithExposedPort(8080).
			WithDefaultArgs([]string{"httpd", "-f", "-p", "8080", "-h", "/work"}).
			AsService()
		count := q.Container().From(busyboxImage).
			AsStdioServer(core.ContainerAsStdioServerOpts{Args: []string{"echo", "count"}}).
			WithTCPPort(7000).
			WithAppProtocol("count")
		return web.
			WithEndpoint("http", web.EndpointByName("tcp-8080").WithAppProtocol("http")).
			WithoutEndpoint("tcp-8080").
			WithEndpoint("count", count)
	}

	run := func(t *testctx.T, engineClient *dagger.Client) output {
		t.Helper()
		q := core.NewQuery(engineClient)
		work := q.Container().From(alpineImage).
			WithServiceBinding("app", composite(q)).
			WithServiceEndpointVariable("URL", "app", "http").
			WithExec([]string{"sh", "-ec", `
				mkdir -p /work
				wget -q -O /work/service.txt "$URL/r.txt"
				nc count.app 7000 > /work/count.txt
				echo "$URL" > /work/url.txt
				head -c 32 /dev/urandom | sha256sum | cut -d' ' -f1 > /work/client.txt`}).
			Directory("/work")
		var out output
		for name, dst := range map[string]*string{"service.txt": &out.service, "count.txt": &out.count, "url.txt": &out.url, "client.txt": &out.client} {
			s, err := work.File(name).Contents(ctx)
			require.NoError(t, err)
			*dst = strings.TrimSpace(s)
		}
		return out
	}

	tunnelRead := func(t *testctx.T, engineClient *dagger.Client) string {
		t.Helper()
		q := core.NewQuery(engineClient)
		svc := composite(q)
		svc = svc.WithEndpoint("http", svc.EndpointByName("http").WithTCPPort(0))
		svc = svc.WithoutEndpoint("count")
		tunnel, err := q.Host().Tunnel(svc).Start(ctx)
		require.NoError(t, err)
		defer tunnel.Stop(ctx)
		addr, err := tunnel.Address(ctx, "http")
		require.NoError(t, err)
		conn, err := net.DialTimeout("tcp", addr, 10*time.Second)
		require.NoError(t, err)
		defer conn.Close()
		_, err = conn.Write([]byte("GET /r.txt HTTP/1.0\r\n\r\n"))
		require.NoError(t, err)
		data, err := io.ReadAll(conn)
		require.NoError(t, err)
		return string(data)
	}

	// A TCP server on the client host, for a Host.service endpoint. The
	// port stays the same across the restart.
	hostLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { hostLn.Close() })
	go func() {
		for {
			conn, err := hostLn.Accept()
			if err != nil {
				return
			}
			_, _ = conn.Write([]byte("host\n"))
			conn.Close()
		}
	}()
	hostPort := hostLn.Addr().(*net.TCPAddr).Port

	// hostRead connects to a Host.service endpoint of a composite service,
	// in a new exec.
	hostRead := func(t *testctx.T, engineClient *dagger.Client) string {
		t.Helper()
		q := core.NewQuery(engineClient)
		hostSvc := q.Host().Service([]core.PortForward{{Backend: hostPort, Frontend: 9000}})
		svc := composite(q).WithEndpoint("host", hostSvc.EndpointByName("tcp-9000"))
		out, err := q.Container().From(alpineImage).
			WithServiceBinding("app", svc).
			WithEnvVariable("BUST", rand.Text()).
			WithExec([]string{"sh", "-c", "nc host.app 9000"}).
			Stdout(ctx)
		require.NoError(t, err)
		return out
	}

	upA, tunA, clientA := start(t)
	outA := run(t, clientA)
	require.Equal(t, "count", outA.count)
	require.Equal(t, "http://http.app:8080", outA.url)
	require.NotEmpty(t, outA.service)
	require.Contains(t, tunnelRead(t, clientA), outA.service)
	require.Equal(t, "host\n", hostRead(t, clientA))
	stop(t, upA, tunA, clientA)

	upB, tunB, clientB := start(t)
	t.Cleanup(func() { stop(t, upB, tunB, clientB) })
	outB := run(t, clientB)
	require.Equal(t, outA, outB, "the client exec and the service survive the restart")
	require.Contains(t, tunnelRead(t, clientB), outA.service, "a HostTunnel works after the restart")
	require.Equal(t, "host\n", hostRead(t, clientB), "a Host.service endpoint works after the restart")

	names, err := composite(core.NewQuery(clientB)).Endpoints(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"count", "http"}, names)
	proto, err := composite(core.NewQuery(clientB)).EndpointByName("count").AppProtocol(ctx)
	require.NoError(t, err)
	require.Equal(t, "count", proto)
}
