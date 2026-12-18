package core

// These tests cover services as sets of named endpoints (dagger/dagger#15460):
// default endpoints, endpoint settings and forward levels, composition,
// bindings, Host.tunnel and the API views before v1.0.0-beta.33.
//
// See also:
// - services_test.go: service lifecycle and networking.
// - socket_connect_test.go: native connections to a socket.

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"dagger.io/dagger/core/socket"
	"github.com/dagger/dagger/internal/testutil"
)

type ServiceEndpointSuite struct{}

func TestServiceEndpoints(t *testing.T) {
	testctx.New(t, Middleware()...).RunTests(ServiceEndpointSuite{})
}

// socatContainer is alpine with socat.
//
// The servers of these tests answer a connection with the contents of a file
// (socat's OPEN:/reply,rdonly), not with the output of a command
// (SYSTEM:echo text). At startup the engine connects to the exposed TCP ports
// and unix sockets of these containers and closes each connection at once. On
// a unix socket, a socat server with fork that runs a command for each
// connection can lose the reply of a real connection that arrives at that
// moment: the forked process that serves it exits with status 1 before it
// relays the command's output, and the client reads an empty string. A server
// that reads a file has no command to run.
func socatContainer(c *dagger.Client) *core.Container {
	return core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"apk", "add", "--no-cache", "socat"})
}

// textService is a service that sends text on each connection to a TCP port,
// then closes the connection.
func textService(c *dagger.Client, port int, text string) *core.Service {
	return socatContainer(c).
		WithNewFile("/reply", text+"\n").
		WithExposedPort(port).
		AsService(core.ContainerAsServiceOpts{Args: []string{
			"socat", fmt.Sprintf("TCP-LISTEN:%d,fork,reuseaddr", port), "OPEN:/reply,rdonly",
		}})
}

// unixTextService is a service that sends text on each connection to a unix
// socket. The socket appears after delay seconds.
func unixTextService(c *dagger.Client, sockPath, text string, delay int) *core.Service {
	return socatContainer(c).
		WithNewFile("/reply", text+"\n").
		WithExposedUnixSocket(sockPath).
		AsService(core.ContainerAsServiceOpts{Args: []string{
			"sh", "-c", fmt.Sprintf("sleep %d; exec socat UNIX-LISTEN:%s,fork OPEN:/reply,rdonly", delay, sockPath),
		}})
}

// endpointInfo is the state of an endpoint, with null values kept.
type endpointInfo struct {
	AppProtocol  *string
	TCPPort      *int `json:"tcpPort"`
	UnixPath     *string
	ForwardLevel string
}

func getEndpointInfo(ctx context.Context, c *dagger.Client, ep *core.ServiceEndpoint) (endpointInfo, error) {
	id, err := ep.ID(ctx)
	if err != nil {
		return endpointInfo{}, err
	}
	var res struct {
		Node struct {
			endpointInfo
		}
	}
	err = c.Do(ctx, &dagger.Request{
		Query: `query($id: ID!) { node(id: $id) { ... on ServiceEndpoint {
			appProtocol tcpPort unixPath forwardLevel
		} } }`,
		Variables: map[string]any{"id": id},
	}, &dagger.Response{Data: &res})
	return res.Node.endpointInfo, err
}

// bindingOutput runs a shell script in a client container that binds svc as
// alias, and returns its combined output.
func bindingOutput(ctx context.Context, c *dagger.Client, alias string, svc *core.Service, script string) (string, error) {
	return socatContainer(c).
		WithServiceBinding(alias, svc).
		WithEnvVariable("BUST", rand.Text()).
		WithExec([]string{"sh", "-c", script}).
		CombinedOutput(ctx)
}

// 1. Default endpoints.

func (ServiceEndpointSuite) TestDefaultEndpoints(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	q := core.NewQuery(c)

	t.Run("container ports and unix sockets", func(ctx context.Context, t *testctx.T) {
		svc := q.Container().From(alpineImage).
			WithExposedPort(80).
			WithExposedPort(53, core.ContainerWithExposedPortOpts{Protocol: core.NetworkProtocolUdp}).
			WithExposedUnixSocket("/run/docker.sock").
			WithExposedUnixSocket("/var/run/my.api.sock").
			AsService()
		names, err := svc.Endpoints(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"docker", "my-api", "tcp-80", "udp-53"}, names)

		info, err := getEndpointInfo(ctx, c, svc.EndpointByName("tcp-80"))
		require.NoError(t, err)
		require.Equal(t, endpointInfo{TCPPort: ptr(80), ForwardLevel: "ANY_PROTOCOL"}, info)

		info, err = getEndpointInfo(ctx, c, svc.EndpointByName("udp-53"))
		require.NoError(t, err)
		require.Equal(t, endpointInfo{ForwardLevel: "IP"}, info)

		info, err = getEndpointInfo(ctx, c, svc.EndpointByName("docker"))
		require.NoError(t, err)
		require.Equal(t, endpointInfo{UnixPath: ptr("/run/docker.sock"), ForwardLevel: "ANY_PROTOCOL"}, info)

		_, err = svc.EndpointByName("tcp-81").ID(ctx)
		requireErrOut(t, err, `no endpoint "tcp-81"`)
	})

	t.Run("image ports", func(ctx context.Context, t *testctx.T) {
		// An image config port, not set with withExposedPort.
		svc := q.Container().From(alpineImage).
			WithLabel("x", "y").
			WithExposedPort(8080).
			AsTarball()
		names, err := q.Container().Import(svc).AsService().Endpoints(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"tcp-8080"}, names)
	})

	t.Run("no endpoints", func(ctx context.Context, t *testctx.T) {
		names, err := q.Container().From(alpineImage).AsService().Endpoints(ctx)
		require.NoError(t, err)
		require.Empty(t, names)
	})

	t.Run("host service", func(ctx context.Context, t *testctx.T) {
		svc := q.Host().Service([]core.PortForward{
			{Backend: 9000, Frontend: 8000},
			{Backend: 9001},
			{Backend: 9002, Protocol: core.NetworkProtocolUdp},
		})
		names, err := svc.Endpoints(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"tcp-8000", "tcp-9001"}, names)
		info, err := getEndpointInfo(ctx, c, svc.EndpointByName("tcp-8000"))
		require.NoError(t, err)
		require.Equal(t, endpointInfo{TCPPort: ptr(8000), ForwardLevel: "ANY_PROTOCOL"}, info)
	})
}

func (ServiceEndpointSuite) TestEndpointLookup(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	q := core.NewQuery(c)
	web := q.Container().From(alpineImage).WithExposedPort(8080, core.ContainerWithExposedPortOpts{Name: "http"}).AsService()
	http := web.EndpointByName("http").WithTCPPort(3000).WithUnixPath("/run/api.sock").WithAppProtocol("http")
	svc := q.Service().WithEndpoint("api", http)
	t.Run("same endpoint by name, binding port and path", func(ctx context.Context, t *testctx.T) {
		for _, ep := range []*core.ServiceEndpoint{svc.EndpointByName("api"), svc.EndpointByPort(3000), svc.EndpointByPath("/run/api.sock")} {
			info, err := getEndpointInfo(ctx, c, ep)
			require.NoError(t, err)
			require.Equal(t, endpointInfo{TCPPort: ptr(3000), UnixPath: ptr("/run/api.sock"), AppProtocol: ptr("http"), ForwardLevel: "ANY_PROTOCOL"}, info)
		}
		_, err := svc.EndpointByPort(8080).ID(ctx)
		requireErrOut(t, err, "no endpoint on TCP port 8080")
	})
	t.Run("missing bindings are not created", func(ctx context.Context, t *testctx.T) {
		empty := q.Container().From(alpineImage).AsService()
		_, err := empty.EndpointByPort(8080).ID(ctx)
		requireErrOut(t, err, "no endpoint on TCP port 8080")
		_, err = empty.EndpointByPath("/run/api.sock").ID(ctx)
		requireErrOut(t, err, "no endpoint at Unix socket")
	})
	t.Run("ambiguous bindings require a name", func(ctx context.Context, t *testctx.T) {
		both := svc.WithEndpoint("other", http)
		_, err := both.EndpointByPort(3000).ID(ctx)
		requireErrOut(t, err, "multiple endpoints on TCP port 3000")
		_, err = both.EndpointByPath("/run/api.sock").ID(ctx)
		requireErrOut(t, err, "multiple endpoints at Unix socket")
		_, err = both.EndpointByName("other").ID(ctx)
		require.NoError(t, err)
	})
	t.Run("protocol default and removed binding", func(ctx context.Context, t *testctx.T) {
		ep := q.Container().From(alpineImage).WithExposedUnixSocket("/run/test.sock").AsService().EndpointByName("test").WithAppProtocol("http")
		service := q.Service().WithEndpoint("web", ep)
		_, err := service.EndpointByPort(80).ID(ctx)
		require.NoError(t, err)
		_, err = service.WithEndpoint("web", ep.WithoutTCPPort()).EndpointByPort(80).ID(ctx)
		requireErrOut(t, err, "no endpoint on TCP port 80")
	})
}

// 2. withExposedUnixSocket.

func (ServiceEndpointSuite) TestExposedUnixSocket(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	q := core.NewQuery(c)
	base := q.Container().From(alpineImage)

	t.Run("OCI label", func(ctx context.Context, t *testctx.T) {
		ctr := base.WithExposedUnixSocket("/run/docker.sock")
		label, err := ctr.Label(ctx, "io.dagger.unix-socket.docker")
		require.NoError(t, err)
		require.Equal(t, "/run/docker.sock", label)

		// The path is clean.
		label, err = base.WithExposedUnixSocket("/run//x/../docker.sock").Label(ctx, "io.dagger.unix-socket.docker")
		require.NoError(t, err)
		require.Equal(t, "/run/docker.sock", label)
	})

	t.Run("survives export and import", func(ctx context.Context, t *testctx.T) {
		tarball := base.WithExposedUnixSocket("/run/docker.sock").AsTarball()
		imported := q.Container().Import(tarball)
		label, err := imported.Label(ctx, "io.dagger.unix-socket.docker")
		require.NoError(t, err)
		require.Equal(t, "/run/docker.sock", label)
		names, err := imported.AsService().Endpoints(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"docker"}, names)
	})

	t.Run("survives publish", func(ctx context.Context, t *testctx.T) {
		ref, err := base.WithExposedUnixSocket("/run/docker.sock").
			WithNewFile("/bust", rand.Text()).
			Publish(ctx, registryRef("service-endpoints-unix-label"))
		require.NoError(t, err)
		names, err := q.Container().From(ref).AsService().Endpoints(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"docker"}, names)
	})

	t.Run("label alone exposes", func(ctx context.Context, t *testctx.T) {
		names, err := base.WithLabel("io.dagger.unix-socket.api", "/run/api.sock").AsService().Endpoints(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"api"}, names)
	})

	t.Run("without", func(ctx context.Context, t *testctx.T) {
		ctr := base.WithExposedUnixSocket("/run/docker.sock").WithoutExposedUnixSocket("/run/docker.sock")
		names, err := ctr.AsService().Endpoints(ctx)
		require.NoError(t, err)
		require.Empty(t, names)
	})

	t.Run("same path twice", func(ctx context.Context, t *testctx.T) {
		names, err := base.WithExposedUnixSocket("/run/docker.sock").WithExposedUnixSocket("/run/docker.sock").AsService().Endpoints(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"docker"}, names)
	})

	t.Run("name collision fails", func(ctx context.Context, t *testctx.T) {
		_, err := base.WithExposedUnixSocket("/run/docker.sock").WithExposedUnixSocket("/var/docker.sock").ID(ctx)
		requireErrOut(t, err, `same endpoint name "docker"`)
	})

	t.Run("name collision with a port endpoint", func(ctx context.Context, t *testctx.T) {
		// A socket file "tcp-80.sock" has the endpoint name "tcp-80".
		_, err := base.WithExposedPort(80).WithExposedUnixSocket("/run/tcp-80.sock").AsService().Endpoints(ctx)
		requireErrOut(t, err, "tcp-80")
	})

	t.Run("relative path fails", func(ctx context.Context, t *testctx.T) {
		_, err := base.WithExposedUnixSocket("run/docker.sock").ID(ctx)
		requireErrOut(t, err, "not absolute")
	})

	t.Run("service waits for the socket", func(ctx context.Context, t *testctx.T) {
		// The socket appears 3 seconds after the start. /var/run is a link
		// to /run in alpine.
		svc := unixTextService(c, "/var/run/late.sock", "late", 3)
		conn, err := socket.Dial(ctx, svc.EndpointByName("late").Socket(), socket.WithClient(c))
		require.NoError(t, err)
		defer conn.Close()
		out, err := io.ReadAll(conn)
		require.NoError(t, err)
		require.Equal(t, "late\n", string(out))
	})

	t.Run("a socket path that cannot exist fails at once", func(ctx context.Context, t *testctx.T) {
		// /etc/passwd is a file, so a connection to /etc/passwd/x.sock fails
		// with ENOTDIR. The health check does not retry this error.
		svc := socatContainer(c).
			WithEnvVariable("BUST", rand.Text()).
			WithExposedUnixSocket("/etc/passwd/x.sock").
			AsService(core.ContainerAsServiceOpts{Args: []string{"sleep", "300"}})
		ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
		defer cancel()
		begin := time.Now()
		_, err := svc.Start(ctx)
		requireErrOut(t, err, "/etc/passwd/x.sock")
		require.Less(t, time.Since(begin), 2*time.Minute)
	})

	t.Run("noInit fails", func(ctx context.Context, t *testctx.T) {
		svc := socatContainer(c).WithExposedUnixSocket("/run/x.sock").
			AsService(core.ContainerAsServiceOpts{Args: []string{"sleep", "100"}, NoInit: true})
		_, err := svc.Start(ctx)
		requireErrOut(t, err, "noInit")
	})
}

// 3. Endpoint settings and forward levels.

func (ServiceEndpointSuite) TestEndpointSettings(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	q := core.NewQuery(c)
	svc := q.Container().From(alpineImage).
		WithExposedPort(80).
		WithExposedPort(53, core.ContainerWithExposedPortOpts{Protocol: core.NetworkProtocolUdp}).
		WithExposedUnixSocket("/run/api.sock").
		AsService()
	tcp := svc.EndpointByName("tcp-80")
	udp := svc.EndpointByName("udp-53")
	unix := svc.EndpointByName("api")
	stdio := q.Container().From(alpineImage).AsStdioServer(core.ContainerAsStdioServerOpts{Args: []string{"cat"}})

	info := func(t *testctx.T, ep *core.ServiceEndpoint) endpointInfo {
		t.Helper()
		i, err := getEndpointInfo(ctx, c, ep)
		require.NoError(t, err)
		return i
	}
	fails := func(t *testctx.T, ep *core.ServiceEndpoint, msg string) {
		t.Helper()
		_, err := ep.ID(ctx)
		requireErrOut(t, err, msg)
	}

	t.Run("stdio server defaults", func(ctx context.Context, t *testctx.T) {
		require.Equal(t, endpointInfo{ForwardLevel: "ANY_PROTOCOL"}, info(t, stdio))
	})

	t.Run("withTcpPort", func(ctx context.Context, t *testctx.T) {
		require.Equal(t, ptr(8080), info(t, tcp.WithTCPPort(8080)).TCPPort)
		require.Equal(t, ptr(0), info(t, tcp.WithTCPPort(0)).TCPPort)
		require.Equal(t, ptr(7000), info(t, stdio.WithTCPPort(7000)).TCPPort)
		require.Equal(t, ptr(7000), info(t, unix.WithTCPPort(7000)).TCPPort)
		fails(t, tcp.WithTCPPort(-1), "invalid port")
		fails(t, tcp.WithTCPPort(65536), "invalid port")
		fails(t, udp.WithTCPPort(53), "UDP")
	})

	t.Run("withoutTcpPort", func(ctx context.Context, t *testctx.T) {
		require.Nil(t, info(t, tcp.WithoutTCPPort()).TCPPort)
		// appProtocol does not give the port back.
		require.Nil(t, info(t, tcp.WithoutTCPPort().WithAppProtocol("http")).TCPPort)
		require.Equal(t, ptr(81), info(t, tcp.WithoutTCPPort().WithTCPPort(81)).TCPPort)
	})

	t.Run("withAppProtocol", func(ctx context.Context, t *testctx.T) {
		i := info(t, stdio.WithAppProtocol("http"))
		require.Equal(t, ptr("http"), i.AppProtocol)
		require.Equal(t, ptr(80), i.TCPPort)
		require.Equal(t, ptr(5432), info(t, stdio.WithAppProtocol("postgresql")).TCPPort)
		require.Equal(t, ptr(443), info(t, stdio.WithAppProtocol("https")).TCPPort)
		// The server's port wins over the protocol's port.
		require.Equal(t, ptr(80), info(t, tcp.WithAppProtocol("https")).TCPPort)
		// An explicit port wins too.
		require.Equal(t, ptr(9000), info(t, stdio.WithTCPPort(9000).WithAppProtocol("http")).TCPPort)
		// An unknown protocol has no port.
		i = info(t, stdio.WithAppProtocol("no-such-protocol"))
		require.Equal(t, ptr("no-such-protocol"), i.AppProtocol)
		require.Nil(t, i.TCPPort)
		// A unix socket with a protocol gets the TCP port of the protocol.
		i = info(t, unix.WithAppProtocol("http"))
		require.Equal(t, ptr(80), i.TCPPort)
		require.Equal(t, ptr("/run/api.sock"), i.UnixPath)
	})

	t.Run("withUnixPath", func(ctx context.Context, t *testctx.T) {
		require.Equal(t, ptr("/tmp/web.sock"), info(t, tcp.WithUnixPath("/tmp/web.sock")).UnixPath)
		require.Equal(t, ptr("/tmp/web.sock"), info(t, tcp.WithUnixPath("/tmp//x/../web.sock")).UnixPath)
		require.Equal(t, ptr("/tmp/cat.sock"), info(t, stdio.WithUnixPath("/tmp/cat.sock")).UnixPath)
		fails(t, tcp.WithUnixPath("tmp/web.sock"), "not absolute")
		fails(t, udp.WithUnixPath("/tmp/dns.sock"), "UDP")
	})

	t.Run("withoutUnixPath", func(ctx context.Context, t *testctx.T) {
		require.Nil(t, info(t, unix.WithoutUnixPath()).UnixPath)
	})

	t.Run("withForwardLevel", func(ctx context.Context, t *testctx.T) {
		require.Equal(t, "TCP_ANY_PORT", info(t, tcp.WithForwardLevel(core.ForwardLevelTcpAnyPort)).ForwardLevel)
		require.Equal(t, "TCP_SAME_PORT", info(t, tcp.WithForwardLevel(core.ForwardLevelTcpSamePort)).ForwardLevel)
		require.Equal(t, "IP", info(t, tcp.WithForwardLevel(core.ForwardLevelIp)).ForwardLevel)
		require.Equal(t, "TCP_ANY_PORT", info(t, stdio.WithTCPPort(7000).WithForwardLevel(core.ForwardLevelTcpAnyPort)).ForwardLevel)
		require.Equal(t, "TCP_SAME_PORT", info(t, stdio.WithTCPPort(7000).WithForwardLevel(core.ForwardLevelTcpSamePort)).ForwardLevel)
		// Back to a lower level.
		require.Equal(t, "ANY_PROTOCOL", info(t, tcp.WithForwardLevel(core.ForwardLevelIp).WithForwardLevel(core.ForwardLevelAnyProtocol)).ForwardLevel)
	})

	t.Run("settings that break the level fail at once", func(ctx context.Context, t *testctx.T) {
		// TCP levels need a TCP port, and no unix socket binding.
		fails(t, unix.WithForwardLevel(core.ForwardLevelTcpAnyPort), "needs a TCP port")
		fails(t, stdio.WithForwardLevel(core.ForwardLevelTcpAnyPort), "needs a TCP port")
		fails(t, tcp.WithForwardLevel(core.ForwardLevelTcpAnyPort).WithoutTCPPort(), "needs a TCP port")
		fails(t, tcp.WithForwardLevel(core.ForwardLevelTcpAnyPort).WithUnixPath("/tmp/x.sock"), "unix")
		fails(t, tcp.WithUnixPath("/tmp/x.sock").WithForwardLevel(core.ForwardLevelTcpAnyPort), "unix")
		// TCP_SAME_PORT keeps the port of the server.
		fails(t, tcp.WithForwardLevel(core.ForwardLevelTcpSamePort).WithTCPPort(81), "TCP port of the server")
		fails(t, tcp.WithTCPPort(81).WithForwardLevel(core.ForwardLevelTcpSamePort), "TCP port of the server")
		fails(t, tcp.WithForwardLevel(core.ForwardLevelTcpSamePort).WithTCPPort(0), "TCP_SAME_PORT")
		fails(t, stdio.WithTCPPort(0).WithForwardLevel(core.ForwardLevelTcpSamePort), "random port")
		// TCP_ANY_PORT permits another port.
		require.Equal(t, ptr(81), info(t, tcp.WithForwardLevel(core.ForwardLevelTcpAnyPort).WithTCPPort(81)).TCPPort)
		// IP is only for a port of a container.
		fails(t, stdio.WithTCPPort(7000).WithForwardLevel(core.ForwardLevelIp), "only a port of a container")
		fails(t, unix.WithTCPPort(7000).WithoutUnixPath().WithForwardLevel(core.ForwardLevelIp), "only a port of a container")
		fails(t, tcp.WithForwardLevel(core.ForwardLevelIp).WithUnixPath("/tmp/x.sock"), "unix")
		fails(t, tcp.WithForwardLevel(core.ForwardLevelIp).WithTCPPort(81), "TCP port of the server")
		// A UDP port is always IP.
		fails(t, udp.WithForwardLevel(core.ForwardLevelAnyProtocol), "UDP")
		fails(t, udp.WithForwardLevel(core.ForwardLevelTcpSamePort), "UDP")
	})
}

// 4. ServiceEndpoint.socket.

func (ServiceEndpointSuite) TestEndpointSocket(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	q := core.NewQuery(c)

	dialText := func(ctx context.Context, t *testctx.T, sock *core.Socket, in string) string {
		t.Helper()
		conn, err := socket.Dial(ctx, sock, socket.WithClient(c))
		require.NoError(t, err)
		defer conn.Close()
		if in != "" {
			_, err = conn.Write([]byte(in))
			require.NoError(t, err)
		}
		require.NoError(t, conn.CloseWrite())
		out, err := io.ReadAll(conn)
		require.NoError(t, err)
		return string(out)
	}

	t.Run("tcp", func(ctx context.Context, t *testctx.T) {
		svc := textService(c, 7000, "tcp")
		require.Equal(t, "tcp\n", dialText(ctx, t, svc.EndpointByName("tcp-7000").Socket(), ""))
		// The settings of the endpoint do not change its backend.
		require.Equal(t, "tcp\n", dialText(ctx, t, svc.EndpointByName("tcp-7000").WithTCPPort(9999).Socket(), ""))
	})

	t.Run("unix", func(ctx context.Context, t *testctx.T) {
		svc := unixTextService(c, "/run/echo.sock", "unix", 0)
		require.Equal(t, "unix\n", dialText(ctx, t, svc.EndpointByName("echo").Socket(), ""))
	})

	t.Run("stdio server", func(ctx context.Context, t *testctx.T) {
		ep := q.Container().From(alpineImage).AsStdioServer(core.ContainerAsStdioServerOpts{Args: []string{"tr", "a-z", "A-Z"}})
		require.Equal(t, "HELLO", dialText(ctx, t, ep.Socket(), "hello"))
		// Through a composite service.
		svc := q.Service().WithEndpoint("upper", ep)
		require.Equal(t, "HELLO", dialText(ctx, t, svc.EndpointByName("upper").Socket(), "hello"))
	})

	t.Run("host unix socket", func(ctx context.Context, t *testctx.T) {
		sockPath := hostEchoSocket(t)
		ep := q.Host().UnixSocket(sockPath).AsServiceEndpoint()
		require.Equal(t, "host", dialText(ctx, t, ep.Socket(), "host"))
	})

	t.Run("fails at IP", func(ctx context.Context, t *testctx.T) {
		svc := textService(c, 7000, "tcp")
		_, err := svc.EndpointByName("tcp-7000").WithForwardLevel(core.ForwardLevelIp).Socket().ID(ctx)
		requireErrOut(t, err, "forward level IP")
		_, err = q.Container().From(alpineImage).
			WithExposedPort(53, core.ContainerWithExposedPortOpts{Protocol: core.NetworkProtocolUdp}).
			AsService().EndpointByName("udp-53").Socket().ID(ctx)
		requireErrOut(t, err, "forward level IP")
	})

	t.Run("mount with withUnixSocket", func(ctx context.Context, t *testctx.T) {
		svc := textService(c, 7000, "mounted")
		out, err := socatContainer(c).
			WithUnixSocket("/tmp/web.sock", svc.EndpointByName("tcp-7000").Socket()).
			WithExec([]string{"socat", "-u", "UNIX-CONNECT:/tmp/web.sock", "-"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "mounted\n", out)
	})
}

// hostEchoSocket listens on a unix socket of the host, and echoes each
// connection. It returns the path.
func hostEchoSocket(t *testctx.T) string {
	dir, err := os.MkdirTemp("", "endpoint")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	sockPath := filepath.Join(dir, "echo.sock")
	l, err := net.Listen("unix", sockPath)
	require.NoError(t, err)
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				data, _ := io.ReadAll(conn)
				conn.Write(data)
			}()
		}
	}()
	return sockPath
}

// 5. Composition.

func (ServiceEndpointSuite) TestComposition(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	q := core.NewQuery(c)
	web := textService(c, 80, "web")
	stdio := q.Container().From(alpineImage).AsStdioServer(core.ContainerAsStdioServerOpts{Args: []string{"echo", "count"}})

	t.Run("empty service", func(ctx context.Context, t *testctx.T) {
		names, err := q.Service().Endpoints(ctx)
		require.NoError(t, err)
		require.Empty(t, names)
		_, err = q.Service().Start(ctx)
		requireErrOut(t, err, "no endpoints")
	})

	t.Run("withEndpoint adds and replaces", func(ctx context.Context, t *testctx.T) {
		svc := web.WithEndpoint("count", stdio.WithTCPPort(7000))
		names, err := svc.Endpoints(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"count", "tcp-80"}, names)

		svc = svc.WithEndpoint("count", stdio.WithTCPPort(7001))
		names, err = svc.Endpoints(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"count", "tcp-80"}, names)
		port, err := svc.EndpointByName("count").TCPPort(ctx)
		require.NoError(t, err)
		require.Equal(t, 7001, port)
	})

	t.Run("withoutEndpoint", func(ctx context.Context, t *testctx.T) {
		names, err := web.WithoutEndpoint("tcp-80").Endpoints(ctx)
		require.NoError(t, err)
		require.Empty(t, names)
		_, err = web.WithoutEndpoint("tcp-81").ID(ctx)
		requireErrOut(t, err, `no endpoint "tcp-81"`)
	})

	t.Run("names", func(ctx context.Context, t *testctx.T) {
		for _, name := range []string{"Web", "-web", "web-", "we_b", "web.api", "", strings.Repeat("a", 64)} {
			_, err := q.Service().WithEndpoint(name, stdio).ID(ctx)
			requireErrOut(t, err, "invalid endpoint name")
		}
		_, err := q.Service().WithEndpoint(strings.Repeat("a", 63), stdio).ID(ctx)
		require.NoError(t, err)
	})

	t.Run("a stdio server in a service", func(ctx context.Context, t *testctx.T) {
		svc := q.Service().WithEndpoint("count", stdio.WithTCPPort(7000))
		out, err := bindingOutput(ctx, c, "app", svc, "socat -u TCP:app:7000 -; socat -u TCP:count.app:7000 -")
		require.NoError(t, err, out)
		require.Equal(t, "count\ncount\n", out)
	})

	t.Run("nginx plus a stdio server", func(ctx context.Context, t *testctx.T) {
		// The example of the spec: app:80 and app:7000.
		svc := web.WithEndpoint("count", stdio.WithTCPPort(7000))
		out, err := bindingOutput(ctx, c, "app", svc, "socat -u TCP:app:80 -; socat -u TCP:app:7000 -; socat -u TCP:tcp-80.app:80 -")
		require.NoError(t, err, out)
		require.Equal(t, "web\ncount\nweb\n", out)
	})

	t.Run("Socket.asServiceEndpoint", func(ctx context.Context, t *testctx.T) {
		sockPath := hostEchoSocket(t)
		svc := q.Service().WithEndpoint("echo", q.Host().UnixSocket(sockPath).AsServiceEndpoint().WithTCPPort(9000))
		out, err := bindingOutput(ctx, c, "app", svc, "echo hi | socat -t5 - TCP:echo.app:9000")
		require.NoError(t, err, out)
		require.Equal(t, "hi\n", out)
	})

	t.Run("a shared container starts one time", func(ctx context.Context, t *testctx.T) {
		// The server answers with an ID made at its start.
		shared := socatContainer(c).
			WithExposedPort(80).
			WithEnvVariable("BUST", rand.Text()).
			AsService(core.ContainerAsServiceOpts{Args: []string{"sh", "-c",
				"cat /proc/sys/kernel/random/uuid > /id; exec socat TCP-LISTEN:80,fork,reuseaddr OPEN:/id,rdonly"}})
		a := q.Service().WithEndpoint("a", shared.EndpointByName("tcp-80"))
		b := q.Service().WithEndpoint("b", shared.EndpointByName("tcp-80").WithTCPPort(81))
		out, err := socatContainer(c).
			WithServiceBinding("a", a).
			WithServiceBinding("b", b).
			WithServiceBinding("shared", shared).
			WithEnvVariable("BUST", rand.Text()).
			WithExec([]string{"sh", "-c", "socat -u TCP:a.a:80 -; socat -u TCP:b.b:81 -; socat -u TCP:shared:80 -"}).
			Stdout(ctx)
		require.NoError(t, err)
		ids := strings.Fields(out)
		require.Len(t, ids, 3, out)
		require.Equal(t, ids[0], ids[1], "two services that share a container start it one time")
		require.Equal(t, ids[0], ids[2], "a service and the container service start it one time")
	})
}

// 6. Bindings.

func (ServiceEndpointSuite) TestBindings(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	q := core.NewQuery(c)
	one := textService(c, 80, "one")
	two := textService(c, 80, "two")

	t.Run("endpoint host names", func(ctx context.Context, t *testctx.T) {
		svc := q.Container().From(alpineImage).
			WithExec([]string{"apk", "add", "--no-cache", "socat"}).
			WithExposedPort(80).
			WithExposedPort(81).
			AsService(core.ContainerAsServiceOpts{Args: []string{"sh", "-c",
				"echo 80 > /r80; echo 81 > /r81; socat TCP-LISTEN:80,fork,reuseaddr OPEN:/r80,rdonly & exec socat TCP-LISTEN:81,fork,reuseaddr OPEN:/r81,rdonly"}})
		out, err := bindingOutput(ctx, c, "app", svc, "socat -u TCP:tcp-80.app:80 -; socat -u TCP:tcp-81.app:81 -; socat -u TCP:app:81 -")
		require.NoError(t, err, out)
		require.Equal(t, "80\n81\n81\n", out)
	})

	t.Run("a changed port in one container", func(ctx context.Context, t *testctx.T) {
		// The container does not serve port 8080: the service gets a new
		// address, with a listener on port 8080.
		svc := one.WithEndpoint("tcp-80", one.EndpointByName("tcp-80").WithTCPPort(8080))
		out, err := bindingOutput(ctx, c, "app", svc, "socat -u TCP:app:8080 -; socat -u TCP:tcp-80.app:8080 -")
		require.NoError(t, err, out)
		require.Equal(t, "one\none\n", out)
	})

	t.Run("two containers share a new address", func(ctx context.Context, t *testctx.T) {
		svc := q.Service().
			WithEndpoint("one", one.EndpointByName("tcp-80")).
			WithEndpoint("two", two.EndpointByName("tcp-80").WithTCPPort(81))
		out, err := bindingOutput(ctx, c, "app", svc, `
			socat -u TCP:app:80 -
			socat -u TCP:app:81 -
			socat -u TCP:one.app:80 -
			socat -u TCP:two.app:81 -
			test "$(getent hosts one.app | cut -d' ' -f1)" = "$(getent hosts two.app | cut -d' ' -f1)" && echo same`)
		require.NoError(t, err, out)
		require.Equal(t, "one\ntwo\none\ntwo\nsame\n", out)
	})

	t.Run("an IP endpoint keeps its own address", func(ctx context.Context, t *testctx.T) {
		svc := q.Service().
			WithEndpoint("one", one.EndpointByName("tcp-80").WithForwardLevel(core.ForwardLevelIp)).
			WithEndpoint("two", two.EndpointByName("tcp-80").WithTCPPort(81))
		out, err := bindingOutput(ctx, c, "app", svc, `
			socat -u TCP:one.app:80 -
			socat -u TCP:two.app:81 -
			test "$(getent hosts one.app | cut -d' ' -f1)" != "$(getent hosts two.app | cut -d' ' -f1)" && echo different
			getent hosts app || echo "app does not resolve"`)
		require.NoError(t, err, out)
		require.Equal(t, "one\ntwo\ndifferent\napp does not resolve\n", out)
	})

	t.Run("a UDP endpoint in a service of two containers", func(ctx context.Context, t *testctx.T) {
		dns := socatContainer(c).
			WithExposedPort(53, core.ContainerWithExposedPortOpts{Protocol: core.NetworkProtocolUdp}).
			AsService(core.ContainerAsServiceOpts{Args: []string{"socat", "UDP-RECVFROM:53,fork", "SYSTEM:echo udp"}})
		svc := q.Service().
			WithEndpoint("dns", dns.EndpointByName("udp-53")).
			WithEndpoint("web", one.EndpointByName("tcp-80"))
		out, err := bindingOutput(ctx, c, "app", svc, `
			echo x | socat -t2 - UDP:dns.app:53 2>/dev/null | head -n1
			socat -u TCP:web.app:80 -`)
		require.NoError(t, err, out)
		require.Equal(t, "udp\none\n", out)
	})

	t.Run("a unix endpoint mounts at its path", func(ctx context.Context, t *testctx.T) {
		svc := unixTextService(c, "/run/api.sock", "unix", 0)
		out, err := bindingOutput(ctx, c, "app", svc, "socat -u UNIX-CONNECT:/run/api.sock -")
		require.NoError(t, err, out)
		require.Equal(t, "unix\n", out)
	})

	t.Run("a unix endpoint at another path", func(ctx context.Context, t *testctx.T) {
		svc := unixTextService(c, "/run/api.sock", "unix", 0)
		svc = svc.WithEndpoint("api", svc.EndpointByName("api").WithUnixPath("/tmp/other.sock"))
		out, err := bindingOutput(ctx, c, "app", svc, "socat -u UNIX-CONNECT:/tmp/other.sock -; test -e /run/api.sock || echo none")
		require.NoError(t, err, out)
		require.Equal(t, "unix\nnone\n", out)
	})

	t.Run("a TCP endpoint as a unix socket", func(ctx context.Context, t *testctx.T) {
		svc := one.WithEndpoint("tcp-80", one.EndpointByName("tcp-80").WithUnixPath("/run/web.sock"))
		out, err := bindingOutput(ctx, c, "app", svc, "socat -u UNIX-CONNECT:/run/web.sock -; socat -u TCP:app:80 -")
		require.NoError(t, err, out)
		require.Equal(t, "one\none\n", out)
	})

	t.Run("a unix endpoint as a TCP port", func(ctx context.Context, t *testctx.T) {
		svc := unixTextService(c, "/run/api.sock", "unix", 0)
		svc = svc.WithEndpoint("api", svc.EndpointByName("api").WithTCPPort(8000).WithoutUnixPath())
		out, err := bindingOutput(ctx, c, "app", svc, "socat -u TCP:api.app:8000 -; test -e /run/api.sock || echo none")
		require.NoError(t, err, out)
		require.Equal(t, "unix\nnone\n", out)
	})

	// Placement. A service uses the address of a container only if that
	// container serves every endpoint at its own port. Otherwise the
	// service gets a new address, with listeners. Listeners never go in the
	// network namespace of a container.
	newWeb := func() *core.Service {
		return socatContainer(c).
			WithEnvVariable("BUST", rand.Text()).
			WithNewFile("/reply", "web\n").
			WithExposedPort(80).
			AsService(core.ContainerAsServiceOpts{Args: []string{
				"socat", "TCP-LISTEN:80,fork,reuseaddr", "OPEN:/reply,rdonly",
			}})
	}
	echo := func(text string) *core.ServiceEndpoint {
		return q.Container().From(alpineImage).
			AsStdioServer(core.ContainerAsStdioServerOpts{Args: []string{"echo", text}})
	}

	t.Run("two services over one container use the same extra port", func(ctx context.Context, t *testctx.T) {
		web := newWeb()
		a := web.WithEndpoint("extra", echo("a").WithTCPPort(7000))
		b := web.WithEndpoint("extra", echo("b").WithTCPPort(7000))
		out, err := socatContainer(c).
			WithServiceBinding("a", a).
			WithServiceBinding("b", b).
			WithEnvVariable("BUST", rand.Text()).
			WithExec([]string{"sh", "-c", `
				socat -u TCP:a:7000 -
				socat -u TCP:b:7000 -
				socat -u TCP:a:80 -
				socat -u TCP:b:80 -`}).
			CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.Equal(t, "a\nb\nweb\nweb\n", out)
	})

	t.Run("a plain binding of the container does not have the extra port", func(ctx context.Context, t *testctx.T) {
		web := newWeb()
		svc := web.WithEndpoint("extra", echo("extra").WithTCPPort(7000))
		out, err := socatContainer(c).
			WithServiceBinding("app", svc).
			WithServiceBinding("web", web).
			WithEnvVariable("BUST", rand.Text()).
			WithExec([]string{"sh", "-c", `
				socat -u TCP:app:7000 -
				socat -u TCP:web:80 -
				socat -u TCP:web:7000 - 2>/dev/null || echo "web:7000 refused"`}).
			CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.Equal(t, "extra\nweb\nweb:7000 refused\n", out)
	})

	t.Run("a direct service has the host name of its container", func(ctx context.Context, t *testctx.T) {
		web := newWeb()
		// The container serves every endpoint at its own port.
		svc := web.WithEndpoint("http", web.EndpointByName("tcp-80").WithAppProtocol("http"))
		hn, err := svc.Hostname(ctx)
		require.NoError(t, err)
		webHn, err := web.Hostname(ctx)
		require.NoError(t, err)
		require.Equal(t, webHn, hn)
		out, err := socatContainer(c).
			WithServiceBinding("app", svc).
			WithEnvVariable("HN", hn).
			WithEnvVariable("BUST", rand.Text()).
			WithExec([]string{"sh", "-c", `socat -u TCP:$HN:80 -; socat -u TCP:http.app:80 -`}).
			CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.Equal(t, "web\nweb\n", out)
	})

	t.Run("a service with listeners has a new host name", func(ctx context.Context, t *testctx.T) {
		web := newWeb()
		svc := web.WithEndpoint("extra", echo("extra").WithTCPPort(7000))
		hn, err := svc.Hostname(ctx)
		require.NoError(t, err)
		webHn, err := web.Hostname(ctx)
		require.NoError(t, err)
		require.NotEqual(t, webHn, hn)
		out, err := socatContainer(c).
			WithServiceBinding("app", svc).
			WithEnvVariable("HN", hn).
			WithEnvVariable("BUST", rand.Text()).
			WithExec([]string{"sh", "-c", `socat -u TCP:$HN:7000 -; socat -u TCP:$HN:80 -`}).
			CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.Equal(t, "extra\nweb\n", out)
	})

	t.Run("a service does not copy the host name of a container", func(ctx context.Context, t *testctx.T) {
		named := newWeb().WithHostname("named-web")
		svc := named.WithEndpoint("extra", echo("extra").WithTCPPort(7000))
		hn, err := svc.Hostname(ctx)
		require.NoError(t, err)
		require.NotEqual(t, "named-web", hn)
		out, err := socatContainer(c).
			WithServiceBinding("app", svc).
			WithServiceBinding("named", named).
			WithEnvVariable("BUST", rand.Text()).
			WithExec([]string{"sh", "-c", `
				socat -u TCP:app:7000 -
				socat -u TCP:named-web:80 -
				socat -u TCP:named-web:7000 - 2>/dev/null || echo "named-web:7000 refused"`}).
			CombinedOutput(ctx)
		require.NoError(t, err, out)
		require.Equal(t, "extra\nweb\nnamed-web:7000 refused\n", out)

		// A direct service of the container has the name of the container.
		direct := named.WithEndpoint("http", named.EndpointByName("tcp-80").WithAppProtocol("http"))
		hn, err = direct.Hostname(ctx)
		require.NoError(t, err)
		require.Equal(t, "named-web", hn)
	})

	t.Run("port conflict fails", func(ctx context.Context, t *testctx.T) {
		svc := q.Service().
			WithEndpoint("one", one.EndpointByName("tcp-80")).
			WithEndpoint("two", two.EndpointByName("tcp-80"))
		_, err := bindingOutput(ctx, c, "app", svc, "true")
		requireErrOut(t, err, "same TCP port 80")
	})

	t.Run("port conflict in one container fails", func(ctx context.Context, t *testctx.T) {
		svc := one.WithEndpoint("count", q.Container().From(alpineImage).
			AsStdioServer(core.ContainerAsStdioServerOpts{Args: []string{"echo"}}).WithTCPPort(80))
		_, err := bindingOutput(ctx, c, "app", svc, "true")
		requireErrOut(t, err, "same TCP port 80")
	})

	t.Run("unix path conflict fails", func(ctx context.Context, t *testctx.T) {
		a := unixTextService(c, "/run/api.sock", "a", 0)
		b := unixTextService(c, "/run/api.sock", "b", 0).WithHostname("b")
		_, err := socatContainer(c).
			WithServiceBinding("a", a).
			WithServiceBinding("b", b).
			WithExec([]string{"true"}).
			Sync(ctx)
		requireErrOut(t, err, "/run/api.sock")
	})

	t.Run("random port fails", func(ctx context.Context, t *testctx.T) {
		svc := q.Service().WithEndpoint("one", one.EndpointByName("tcp-80").WithTCPPort(0))
		_, err := bindingOutput(ctx, c, "app", svc, "true")
		requireErrOut(t, err, "random port")
	})
}

// 7. withServiceEndpointVariable.

func (ServiceEndpointSuite) TestServiceEndpointVariable(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	q := core.NewQuery(c)
	web := textService(c, 8080, "web")
	http := web.WithEndpoint("http", web.EndpointByName("tcp-8080").WithAppProtocol("http")).WithoutEndpoint("tcp-8080")
	base := socatContainer(c).WithServiceBinding("api", http)

	env := func(t *testctx.T, ctr *core.Container) string {
		t.Helper()
		v, err := ctr.EnvVariable(ctx, "URL")
		require.NoError(t, err)
		return v
	}

	t.Run("scheme from appProtocol", func(ctx context.Context, t *testctx.T) {
		require.Equal(t, "http://http.api:8080", env(t, base.WithServiceEndpointVariable("URL", "api", "http")))
	})

	t.Run("explicit scheme", func(ctx context.Context, t *testctx.T) {
		require.Equal(t, "tcp://http.api:8080", env(t, base.WithServiceEndpointVariable("URL", "api", "http", core.ContainerWithServiceEndpointVariableOpts{Scheme: "tcp"})))
	})

	t.Run("no scheme", func(ctx context.Context, t *testctx.T) {
		ctr := socatContainer(c).WithServiceBinding("www", web).WithServiceEndpointVariable("URL", "www", "tcp-8080")
		require.Equal(t, "tcp-8080.www:8080", env(t, ctr))
	})

	t.Run("the value works", func(ctx context.Context, t *testctx.T) {
		ctr := socatContainer(c).WithServiceBinding("www", web).WithServiceEndpointVariable("ADDR", "www", "tcp-8080")
		out, err := ctr.WithEnvVariable("BUST", rand.Text()).WithExec([]string{"sh", "-c", `socat -u TCP:"$ADDR" -`}).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "web\n", out)
	})

	t.Run("the value works in a later exec", func(ctx context.Context, t *testctx.T) {
		ctr := base.WithServiceEndpointVariable("URL", "api", "http").
			WithEnvVariable("BUST", rand.Text()).
			WithExec([]string{"sh", "-c", `h=${URL#http://}; socat -u TCP:"$h" -`})
		out, err := ctr.Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "web\n", out)
	})

	t.Run("unknown alias fails", func(ctx context.Context, t *testctx.T) {
		_, err := base.WithServiceEndpointVariable("URL", "nope", "http").ID(ctx)
		requireErrOut(t, err, `alias "nope"`)
	})

	t.Run("unknown endpoint fails", func(ctx context.Context, t *testctx.T) {
		_, err := base.WithServiceEndpointVariable("URL", "api", "nope").ID(ctx)
		requireErrOut(t, err, `no endpoint "nope"`)
	})

	t.Run("no TCP port fails", func(ctx context.Context, t *testctx.T) {
		unix := unixTextService(c, "/run/api.sock", "unix", 0)
		_, err := socatContainer(c).WithServiceBinding("u", unix).WithServiceEndpointVariable("URL", "u", "api").ID(ctx)
		requireErrOut(t, err, "no fixed TCP port")
		_ = q
	})
}

// 8. Host.tunnel.

func (ServiceEndpointSuite) TestMappedTunnel(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	q := core.NewQuery(c)
	// The tunnel uses endpoint names, even when several ports are assigned at startup.
	web := textService(c, 8080, "web")
	api := textService(c, 8081, "api")
	svc := q.Service().
		WithEndpoint("web", web.EndpointByName("tcp-8080").WithTCPPort(0)).
		WithEndpoint("api", api.EndpointByName("tcp-8081").WithTCPPort(0))
	tun, err := q.Host().Tunnel(svc).Start(ctx)
	require.NoError(t, err)
	defer tun.Stop(ctx)
	addrs := map[string]string{}
	for _, name := range []string{"web", "api"} {
		addr, err := tun.Address(ctx, name)
		require.NoError(t, err)
		addrs[name] = addr
		conn, err := net.DialTimeout("tcp", addr, 10*time.Second)
		require.NoError(t, err)
		defer conn.Close()
		require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))
		out, err := io.ReadAll(conn)
		require.NoError(t, err)
		require.Equal(t, name+"\n", string(out))
	}
	require.NotEqual(t, addrs["web"], addrs["api"])
}

func (ServiceEndpointSuite) TestHostTunnel(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	q := core.NewQuery(c)
	// Each subtest has its own backend: two Host.tunnel calls of one client
	// with one service are one tunnel, and a subtest stops its tunnel.
	newWeb := func() *core.Service {
		return socatContainer(c).
			WithEnvVariable("BUST", rand.Text()).
			WithNewFile("/reply", "web\n").
			WithExposedPort(80).
			AsService(core.ContainerAsServiceOpts{Args: []string{"socat", "TCP-LISTEN:80,fork,reuseaddr", "OPEN:/reply,rdonly"}})
	}

	read := func(t *testctx.T, addr string) (string, error) {
		t.Helper()
		conn, err := net.DialTimeout("tcp", addr, 10*time.Second)
		if err != nil {
			return "", err
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(30 * time.Second))
		out, err := io.ReadAll(conn)
		return string(out), err
	}

	t.Run("port selection belongs to the service", func(ctx context.Context, t *testctx.T) {
		var res struct {
			Host struct {
				Fields []struct {
					Name string
					Args []struct{ Name string }
				}
			}
		}
		err := c.Do(ctx, &dagger.Request{Query: `{ host: __type(name: "Host") { fields { name args { name } } } }`}, &dagger.Response{Data: &res})
		require.NoError(t, err)
		var args []string
		for _, field := range res.Host.Fields {
			if field.Name == "tunnel" {
				for _, arg := range field.Args {
					args = append(args, arg.Name)
				}
			}
		}
		require.ElementsMatch(t, []string{"service", "allInterfaces"}, args)
	})

	t.Run("random port", func(ctx context.Context, t *testctx.T) {
		web := newWeb()
		svc := web.WithEndpoint("tcp-80", web.EndpointByName("tcp-80").WithTCPPort(0))
		tunnel, err := q.Host().Tunnel(svc).Start(ctx)
		require.NoError(t, err)
		addr, err := tunnel.Address(ctx, "tcp-80")
		require.NoError(t, err)
		host, port, err := net.SplitHostPort(addr)
		require.NoError(t, err)
		require.Equal(t, "127.0.0.1", host)
		require.NotEqual(t, "0", port)
		require.NotEqual(t, "80", port)
		out, err := read(t, addr)
		require.NoError(t, err)
		require.Equal(t, "web\n", out)

		// The address is stable while the tunnel runs.
		again, err := tunnel.Address(ctx, "tcp-80")
		require.NoError(t, err)
		require.Equal(t, addr, again)

		require.NoError(t, tunnel.Stop(ctx))
		_, err = read(t, addr)
		require.Error(t, err, "the tunnel stops")
	})

	t.Run("only an explicit opt-in accepts connections on other interfaces", func(ctx context.Context, t *testctx.T) {
		host := nonLoopbackIPv4(t)
		svc := newWeb().WithTCPPort("tcp-80", 0)
		local := q.Host().Tunnel(svc)
		addr, err := local.Address(ctx, "tcp-80")
		require.NoError(t, err)
		defer local.Stop(ctx)
		_, port, err := net.SplitHostPort(addr)
		require.NoError(t, err)
		out, err := read(t, addr)
		require.NoError(t, err)
		require.Equal(t, "web\n", out)
		conn, err := net.DialTimeout("tcp4", net.JoinHostPort(host, port), 3*time.Second)
		if conn != nil {
			conn.Close()
		}
		require.Error(t, err, "the default tunnel must only accept local connections")

		// The same service can have a second tunnel with a different bind address.
		shared := q.Host().Tunnel(svc, core.HostTunnelOpts{AllInterfaces: true})
		addr, err = shared.Address(ctx, "tcp-80")
		require.NoError(t, err)
		defer shared.Stop(ctx)
		_, port, err = net.SplitHostPort(addr)
		require.NoError(t, err)
		out, err = read(t, net.JoinHostPort(host, port))
		require.NoError(t, err)
		require.Equal(t, "web\n", out)
	})

	t.Run("endpoint port", func(ctx context.Context, t *testctx.T) {
		web := newWeb()
		port := freeHostPort(t)
		svc := q.Service().WithEndpoint("web", web.EndpointByName("tcp-80").WithTCPPort(port))
		tunnel, err := q.Host().Tunnel(svc).Start(ctx)
		require.NoError(t, err)
		defer tunnel.Stop(ctx)
		addr, err := tunnel.Address(ctx, "web")
		require.NoError(t, err)
		require.Equal(t, fmt.Sprintf("127.0.0.1:%d", port), addr)
		out, err := read(t, addr)
		require.NoError(t, err)
		require.Equal(t, "web\n", out)
	})

	t.Run("address starts the tunnel", func(ctx context.Context, t *testctx.T) {
		web := newWeb()
		svc := web.WithEndpoint("tcp-80", web.EndpointByName("tcp-80").WithTCPPort(0))
		tunnel := q.Host().Tunnel(svc)
		addr, err := tunnel.Address(ctx, "tcp-80")
		require.NoError(t, err)
		defer tunnel.Stop(ctx)
		out, err := read(t, addr)
		require.NoError(t, err)
		require.Equal(t, "web\n", out)
	})

	t.Run("several endpoints", func(ctx context.Context, t *testctx.T) {
		web := newWeb()
		sockPath := hostEchoSocket(t)
		svc := q.Service().
			WithEndpoint("web", web.EndpointByName("tcp-80").WithTCPPort(0)).
			WithEndpoint("echo", q.Host().UnixSocket(sockPath).AsServiceEndpoint().WithTCPPort(0)).
			WithEndpoint("upper", q.Container().From(alpineImage).
				AsStdioServer(core.ContainerAsStdioServerOpts{Args: []string{"tr", "a-z", "A-Z"}}).WithTCPPort(0))
		tunnel, err := q.Host().Tunnel(svc).Start(ctx)
		require.NoError(t, err)
		defer tunnel.Stop(ctx)

		addr, err := tunnel.Address(ctx, "web")
		require.NoError(t, err)
		out, err := read(t, addr)
		require.NoError(t, err)
		require.Equal(t, "web\n", out)

		for name, want := range map[string]string{"echo": "hi", "upper": "HI"} {
			addr, err := tunnel.Address(ctx, name)
			require.NoError(t, err)
			conn, err := net.Dial("tcp", addr)
			require.NoError(t, err)
			conn.SetDeadline(time.Now().Add(30 * time.Second))
			_, err = conn.Write([]byte("hi"))
			require.NoError(t, err)
			require.NoError(t, conn.(*net.TCPConn).CloseWrite())
			got, err := io.ReadAll(conn)
			conn.Close()
			require.NoError(t, err)
			require.Equal(t, want, string(got), name)
		}
	})

	t.Run("unknown endpoint leaves host port free", func(ctx context.Context, t *testctx.T) {
		port := freeHostPort(t)
		tunnel := q.Host().Tunnel(newWeb().WithTCPPort("tcp-80", port))
		_, err := tunnel.Address(ctx, "nope")
		requireErrOut(t, err, `no TCP endpoint "nope"`)
		ln, err := net.Listen("tcp", fmt.Sprintf("0.0.0.0:%d", port))
		require.NoError(t, err)
		require.NoError(t, ln.Close())
	})

	t.Run("unknown endpoint fails", func(ctx context.Context, t *testctx.T) {
		web := newWeb()
		svc := web.WithEndpoint("tcp-80", web.EndpointByName("tcp-80").WithTCPPort(0))
		tunnel, err := q.Host().Tunnel(svc).Start(ctx)
		require.NoError(t, err)
		defer tunnel.Stop(ctx)
		_, err = tunnel.Address(ctx, "nope")
		requireErrOut(t, err, `no TCP endpoint "nope"`)
	})

	t.Run("IP level fails", func(ctx context.Context, t *testctx.T) {
		web := newWeb()
		svc := web.WithEndpoint("tcp-80", web.EndpointByName("tcp-80").WithForwardLevel(core.ForwardLevelIp))
		_, err := q.Host().Tunnel(svc).Start(ctx)
		requireErrOut(t, err, "forward level IP")
	})

	t.Run("one client starts one tunnel for one service", func(ctx context.Context, t *testctx.T) {
		web := newWeb()
		svc := web.WithEndpoint("tcp-80", web.EndpointByName("tcp-80").WithTCPPort(0))
		a, err := q.Host().Tunnel(svc).Start(ctx)
		require.NoError(t, err)
		addrA, err := a.Address(ctx, "tcp-80")
		require.NoError(t, err)
		b, err := q.Host().Tunnel(svc).Start(ctx)
		require.NoError(t, err)
		addrB, err := b.Address(ctx, "tcp-80")
		require.NoError(t, err)
		require.Equal(t, addrA, addrB)
		out, err := read(t, addrB)
		require.NoError(t, err)
		require.Equal(t, "web\n", out)
		require.NoError(t, b.Stop(ctx))
	})

	t.Run("no TCP endpoints fails", func(ctx context.Context, t *testctx.T) {
		svc := unixTextService(c, "/run/api.sock", "unix", 0)
		_, err := q.Host().Tunnel(svc).Start(ctx)
		requireErrOut(t, err, "no TCP endpoints")
	})

	t.Run("a UDP endpoint is skipped", func(ctx context.Context, t *testctx.T) {
		svc := q.Container().From(alpineImage).
			WithExec([]string{"apk", "add", "--no-cache", "socat"}).
			WithNewFile("/reply", "web\n").
			WithExposedPort(80).
			WithExposedPort(53, core.ContainerWithExposedPortOpts{Protocol: core.NetworkProtocolUdp}).
			AsService(core.ContainerAsServiceOpts{Args: []string{"socat", "TCP-LISTEN:80,fork,reuseaddr", "OPEN:/reply,rdonly"}})
		svc = svc.WithEndpoint("tcp-80", svc.EndpointByName("tcp-80").WithTCPPort(0))
		tunnel, err := q.Host().Tunnel(svc).Start(ctx)
		require.NoError(t, err)
		defer tunnel.Stop(ctx)
		addr, err := tunnel.Address(ctx, "tcp-80")
		require.NoError(t, err)
		out, err := read(t, addr)
		require.NoError(t, err)
		require.Equal(t, "web\n", out)
	})
}

// Use an address on the test host. No second machine is needed.
func nonLoopbackIPv4(t *testctx.T) string {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	require.NoError(t, err)
	for _, addr := range addrs {
		if ip, ok := addr.(*net.IPNet); ok && ip.IP.To4() != nil && ip.IP.IsGlobalUnicast() {
			return ip.IP.String()
		}
	}
	t.Skip("the test host has no non-loopback IPv4 address")
	return ""
}

// freeHostPort returns a TCP port that is free on the host.
func freeHostPort(t *testctx.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// 9. Compatibility.

func (ServiceEndpointSuite) TestOldAPIView(ctx context.Context, t *testctx.T) {
	const ctrQuery = `container { from(address: "` + alpineImage + `") { withExposedPort(port: 80) { asService(args: ["sleep", "100"]) { %s } } } }`

	type oldEndpoint struct {
		Container struct {
			From struct {
				WithExposedPort struct {
					AsService struct {
						Endpoint string
					}
				}
			}
		}
	}

	t.Run("v1.0.0-beta.31 has Service.endpoint(port, scheme)", func(ctx context.Context, t *testctx.T) {
		res, err := testutil.Query[oldEndpoint](t,
			"{"+fmt.Sprintf(ctrQuery, `endpoint(port: 80, scheme: "http")`)+"}", nil,
			dagger.WithVersionOverride("v1.0.0-beta.31"))
		require.NoError(t, err)
		require.Regexp(t, `^http://[a-z0-9]+:80$`, res.Container.From.WithExposedPort.AsService.Endpoint)
	})

	t.Run("v1.0.0-beta.31 has Host.tunnel(service, native, ports): Service", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t, dagger.WithVersionOverride("v1.0.0-beta.31"))
		svc := textService(c, 80, "web")
		id, err := svc.ID(ctx)
		require.NoError(t, err)
		var started struct {
			Host struct {
				Tunnel struct {
					Start string
				}
			}
		}
		err = c.Do(ctx, &dagger.Request{
			Query:     `query($svc: ID!) { host { tunnel(service: $svc, native: false) { start } } }`,
			Variables: map[string]any{"svc": id},
		}, &dagger.Response{Data: &started})
		require.NoError(t, err)
		var res struct {
			Node struct {
				Endpoint string
			}
		}
		err = c.Do(ctx, &dagger.Request{
			Query:     `query($id: ID!) { node(id: $id) { ... on Service { endpoint(scheme: "tcp") } } }`,
			Variables: map[string]any{"id": started.Host.Tunnel.Start},
		}, &dagger.Response{Data: &res})
		require.NoError(t, err)
		require.Regexp(t, `^tcp://(localhost|127\.0\.0\.1):[0-9]+$`, res.Node.Endpoint)
		addr := strings.TrimPrefix(res.Node.Endpoint, "tcp://")
		conn, err := net.Dial("tcp", addr)
		require.NoError(t, err)
		conn.SetDeadline(time.Now().Add(30 * time.Second))
		out, err := io.ReadAll(conn)
		conn.Close()
		require.NoError(t, err)
		require.Equal(t, "web\n", string(out))

		// Older API versions still bind to all interfaces.
		_, port, err := net.SplitHostPort(addr)
		require.NoError(t, err)
		conn, err = net.DialTimeout("tcp4", net.JoinHostPort(nonLoopbackIPv4(t), port), 3*time.Second)
		require.NoError(t, err)
		conn.Close()
	})

	t.Run("v1.0.0-beta.31 endpoint(port) works on a direct service", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		web := textService(c, 80, "web")
		svc := web.WithEndpoint("http", web.EndpointByName("tcp-80").WithAppProtocol("http"))
		id, err := svc.ID(ctx)
		require.NoError(t, err)
		hn, err := web.Hostname(ctx)
		require.NoError(t, err)
		old := connect(ctx, t, dagger.WithVersionOverride("v1.0.0-beta.31"))
		var res struct {
			Node struct {
				Endpoint string
			}
		}
		err = old.Do(ctx, &dagger.Request{
			Query:     `query($id: ID!) { node(id: $id) { ... on Service { endpoint(port: 80, scheme: "http") } } }`,
			Variables: map[string]any{"id": id},
		}, &dagger.Response{Data: &res})
		require.NoError(t, err)
		require.Equal(t, "http://"+hn+":80", res.Node.Endpoint)

		// With two backends, IP endpoints do not listen on the composite host.
		mixed := core.NewQuery(c).Service().
			WithEndpoint("web", web.EndpointByName("tcp-80").WithForwardLevel(core.ForwardLevelIp)).
			WithEndpoint("other", textService(c, 81, "other").EndpointByName("tcp-81"))
		mixedID, err := mixed.ID(ctx)
		require.NoError(t, err)
		err = old.Do(ctx, &dagger.Request{
			Query:     `query($id: ID!) { node(id: $id) { ... on Service { endpoint(port: 80, scheme: "http") } } }`,
			Variables: map[string]any{"id": mixedID},
		}, &dagger.Response{Data: &res})
		require.NoError(t, err)
		require.Equal(t, "http://"+hn+":80", res.Node.Endpoint)
	})

	// v1.0.0-beta.32 is a release: its clients and modules know the old form.
	t.Run("v1.0.0-beta.32 has the old form", func(ctx context.Context, t *testctx.T) {
		_, err := testutil.Query[oldEndpoint](t,
			"{"+fmt.Sprintf(ctrQuery, `endpoint(port: 80)`)+"}", nil,
			dagger.WithVersionOverride("v1.0.0-beta.32"))
		require.NoError(t, err)
	})

	// The first view with named endpoints no longer has the old URL field.
	t.Run("v1.0.0-beta.33 has the new form", func(ctx context.Context, t *testctx.T) {
		_, err := testutil.Query[oldEndpoint](t,
			"{"+fmt.Sprintf(ctrQuery, `endpoint(port: 80)`)+"}", nil,
			dagger.WithVersionOverride("v1.0.0-beta.33"))
		requireErrOut(t, err, `Cannot query field "endpoint"`)
	})

	t.Run("the new view has endpointByName(name)", func(ctx context.Context, t *testctx.T) {
		_, err := testutil.Query[oldEndpoint](t,
			"{"+fmt.Sprintf(ctrQuery, `endpoint(port: 80)`)+"}", nil)
		require.Error(t, err)
		type newEndpoint struct {
			Container struct {
				From struct {
					WithExposedPort struct {
						AsService struct {
							Endpoint struct {
								TCPPort int `json:"tcpPort"`
							}
						}
					}
				}
			}
		}
		res, err := testutil.Query[newEndpoint](t,
			"{"+fmt.Sprintf(ctrQuery, `endpoint: endpointByName(name: "tcp-80") { tcpPort }`)+"}", nil)
		require.NoError(t, err)
		require.Equal(t, 80, res.Container.From.WithExposedPort.AsService.Endpoint.TCPPort)
	})
}

// A service made of endpoints, and a host tunnel, exit when a backend exits.

func (ServiceEndpointSuite) TestBackendExit(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	q := core.NewQuery(c)
	// exiting is a TCP server on port 80 that exits after secs seconds.
	exiting := func(secs int) *core.Service {
		return socatContainer(c).
			WithEnvVariable("BUST", rand.Text()).
			WithExposedPort(80).
			AsService(core.ContainerAsServiceOpts{Args: []string{"sh", "-c", fmt.Sprintf(
				"echo bye > /reply; timeout %d socat TCP-LISTEN:80,fork,reuseaddr OPEN:/reply,rdonly; exit 3", secs)}})
	}

	t.Run("a service exits when a backend exits", func(ctx context.Context, t *testctx.T) {
		count := q.Container().From(alpineImage).
			AsStdioServer(core.ContainerAsStdioServerOpts{Args: []string{"echo", "count"}})
		svc := exiting(10).WithEndpoint("count", count.WithTCPPort(7000))
		// The client exec stops when its bound service exits.
		ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
		defer cancel()
		_, err := bindingOutput(ctx, c, "app", svc, "socat -u TCP:app:7000 -; sleep 120")
		requireErrOut(t, err, "(aliased as app) exited: endpoint backend")
	})

	t.Run("a host tunnel exits when a backend exits", func(ctx context.Context, t *testctx.T) {
		tunnel, addrs, err := startTunnel(ctx, q, exiting(10))
		require.NoError(t, err)
		t.Cleanup(func() { _ = tunnel.Stop(ctx) })
		require.Len(t, addrs, 1)
		conn, err := net.DialTimeout("tcp", addrs[0], 5*time.Second)
		require.NoError(t, err)
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		out, err := io.ReadAll(conn)
		conn.Close()
		require.NoError(t, err)
		require.Equal(t, "bye\n", string(out))
		require.Eventually(t, func() bool {
			conn, err := net.DialTimeout("tcp", addrs[0], time.Second)
			if err != nil {
				return true
			}
			conn.Close()
			return false
		}, time.Minute, time.Second, "the tunnel stops listening")
	})
}

// A container and a service with port mappings use the legacy forwarding path.
func (ServiceEndpointSuite) TestUpLoopback(ctx context.Context, t *testctx.T) {
	host := nonLoopbackIPv4(t)
	for _, kind := range []string{"container", "service"} {
		for _, all := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/all=%t", kind, all), func(ctx context.Context, t *testctx.T) {
				c := connect(ctx, t)
				ctr := socatContainer(c).WithNewFile("/reply", "web\n").WithExposedPort(80).
					WithDefaultArgs([]string{"socat", "TCP-LISTEN:80,fork,reuseaddr", "OPEN:/reply,rdonly"})
				port := freeHostPort(t)
				ports := []core.PortForward{{Frontend: port, Backend: 80, Protocol: core.NetworkProtocolTcp}}
				upCtx, cancel := context.WithCancel(ctx)
				defer cancel()
				done := make(chan error, 1)
				go func() {
					if kind == "container" {
						done <- ctr.Up(upCtx, core.ContainerUpOpts{Ports: ports, AllInterfaces: all})
					} else {
						done <- ctr.AsService().Up(upCtx, core.ServiceUpOpts{Ports: ports, AllInterfaces: all})
					}
				}()
				require.Eventually(t, func() bool {
					conn, err := net.DialTimeout("tcp4", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
					if err != nil {
						return false
					}
					conn.Close()
					return true
				}, time.Minute, time.Second)
				conn, err := net.DialTimeout("tcp4", fmt.Sprintf("%s:%d", host, port), 3*time.Second)
				if conn != nil {
					conn.Close()
				}
				if all {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
				}
				cancel()
				select {
				case <-done:
				case <-time.After(30 * time.Second):
					t.Fatal("up did not return after cancel")
				}
			})
		}
	}
}

// 10. Service.up with a composite service.

func (ServiceEndpointSuite) TestUpComposite(ctx context.Context, t *testctx.T) {
	// Each subtest cancels its own Up call. Keep the clients and service
	// lifetimes independent, and choose the port when the subtest starts.
	webService := func(ctx context.Context, t *testctx.T, port int) *core.Service {
		c := connect(ctx, t)
		web := textService(c, 80, "web")
		return core.NewQuery(c).Service().WithEndpoint("web", web.EndpointByName("tcp-80").WithTCPPort(port))
	}

	t.Run("random", func(ctx context.Context, t *testctx.T) {
		svc := webService(ctx, t, 80)
		upCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- svc.Up(upCtx, core.ServiceUpOpts{Random: true}) }()
		select {
		case err := <-done:
			t.Fatalf("unexpected return: %v", err)
		case <-time.After(time.Second):
		}
		cancel()
		require.Error(t, <-done)
	})

	checkUp := func(ctx context.Context, t *testctx.T, svc *core.Service, port int, opts ...core.ServiceUpOpts) {
		upCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- svc.Up(upCtx, opts...) }()
		addr := fmt.Sprintf("127.0.0.1:%d", port)
		deadline := time.NewTimer(2 * time.Minute)
		defer deadline.Stop()
		tick := time.NewTicker(250 * time.Millisecond)
		defer tick.Stop()
		var conn net.Conn
		var err error
		for conn == nil {
			select {
			case err := <-done:
				t.Fatalf("Service.up returned before accepting connections: %v", err)
			case <-deadline.C:
				t.Fatalf("dial %s: %v", addr, err)
			case <-tick.C:
				conn, err = net.DialTimeout("tcp", addr, time.Second)
			}
		}
		defer conn.Close()
		require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))
		out, err := io.ReadAll(conn)
		require.NoError(t, err)
		require.Equal(t, "web\n", string(out))
		cancel()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Fatal("Service.up did not return after cancel")
		}
	}
	t.Run("endpoint ports on the host", func(ctx context.Context, t *testctx.T) {
		port := freeHostPort(t)
		checkUp(ctx, t, webService(ctx, t, port), port)
	})
	t.Run("explicit and automatic bindings of one endpoint", func(ctx context.Context, t *testctx.T) {
		port := freeHostPort(t)
		checkUp(ctx, t, webService(ctx, t, 80), port, core.ServiceUpOpts{Ports: []core.PortForward{
			{Backend: 80, Frontend: port, Protocol: core.NetworkProtocolTcp},
			{Backend: 80, Protocol: core.NetworkProtocolTcp},
			{Backend: 80, Protocol: core.NetworkProtocolTcp},
		}})
	})
}
