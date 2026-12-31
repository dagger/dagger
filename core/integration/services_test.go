// NB(vito): be careful how you test services, in particular with a container
// as the client! It's easy to end up with a falsely passing test because
// various container APIs eagerly build and cache the client call, for example
// Container.Directory and Container.File. When the container exec is cached
// it's no longer possible to test whether its services are started
// just-in-time for a File or Directory accessed from it.
//
// So, in order to actually test that services convey to/from a Directory or
// File and are started just-in-time wherever they end up, a few of these tests
// instead use the Git and HTTP Dagger APIs since they will directly yield a
// Directory or File without eager evaluation.

package core

// These tests cover Dagger services: starting long-running containers, wiring
// service endpoints into clients, and reaching services over the network.
//
// See also:
// - container_test.go: core Container behavior.
// - module_runtime_behavior_test.go: services used from module code.

import (
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"text/template"
	"time"

	"dagger.io/dagger/core"

	bkconfig "github.com/dagger/dagger/internal/buildkit/cmd/buildkitd/config"
	resolverconfig "github.com/dagger/dagger/internal/buildkit/util/resolver/config"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"dagger.io/dagger"
	"github.com/dagger/dagger/engine/config"
	"github.com/dagger/dagger/internal/testutil"
	"github.com/dagger/dagger/network"
	"github.com/dagger/testctx"
	"mvdan.cc/sh/v3/syntax"
)

type ServiceSuite struct{}

func TestServices(t *testing.T) {
	testctx.New(t, Middleware()...).RunTests(ServiceSuite{})
}

func (ServiceSuite) TestNesting(ctx context.Context, t *testctx.T) {
	for _, tc := range []struct {
		name                  string
		disableDaggerInDagger bool
		want                  string
	}{
		{name: "default enabled", want: "enabled\n"},
		{name: "nesting disabled", disableDaggerInDagger: true, want: "disabled\n"},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			c := connect(ctx, t)
			svc := core.NewQuery(c).Container().From(busyboxImage).
				WithExposedPort(8080).
				AsService(core.ContainerAsServiceOpts{
					Args:                  []string{"sh", "-c", `mkdir -p /www; if [ -n "$DAGGER_SESSION_PORT" ]; then echo enabled; else echo disabled; fi > /www/index.html; exec httpd -f -p 8080 -h /www`},
					DisableDaggerInDagger: tc.disableDaggerInDagger,
				})
			out, err := core.NewQuery(c).Container().From(alpineImage).
				WithServiceBinding("nested", svc).
				WithExec([]string{"wget", "-qO-", "http://nested:8080"}).Stdout(ctx)
			require.NoError(t, err)
			require.Equal(t, tc.want, out)
		})
	}
}

func (ServiceSuite) TestNestingNewSession(ctx context.Context, t *testctx.T) {
	// clientListed reports whether engine.clients lists clientID, or nil if
	// the query fails, so polling retries instead of failing off the test
	// goroutine.
	clientListed := func(ctx context.Context, c *dagger.Client, clientID string) *bool {
		clients, err := core.NewQuery(c).Engine().Clients(ctx)
		if err != nil {
			return nil
		}
		listed := slices.Contains(clients, clientID)
		return &listed
	}
	engineHasClient := func(ctx context.Context, c *dagger.Client, clientID string) bool {
		listed := clientListed(ctx, c, clientID)
		return listed != nil && *listed
	}
	engineLacksClient := func(ctx context.Context, c *dagger.Client, clientID string) bool {
		listed := clientListed(ctx, c, clientID)
		return listed != nil && !*listed
	}

	// newSessionService runs a Dagger CLI as a service whose query blocks, so its
	// session stays open until the service stops. engine.clients lists the
	// main client of every session on the engine.
	newSessionService := func(c *dagger.Client, clientID string) *core.Container {
		block := fmt.Sprintf(`{ container { from(address: %q) { withEnvVariable(name: "BUST", value: %q) { withExec(args: ["sleep", "3600"]) { sync } } } } }`,
			alpineImage, rand.Text())
		return core.NewQuery(c).Container().From(busyboxImage).
			WithMountedFile(testCLIBinPath, daggerCliFile(t, c)).
			WithNewFile("/block.graphql", block).
			WithEnvVariable("DAGGER_SESSION_CLIENT_ID", clientID).
			WithExposedPort(8080)
	}
	const serve = `dagger query --doc /block.graphql & mkdir -p /www && exec httpd -f -p 8080 -h /www`

	t.Run("asService", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		clientID := rand.Text()
		svc, err := newSessionService(c, clientID).
			AsService(core.ContainerAsServiceOpts{
				Args:                     []string{"sh", "-c", serve},
				DaggerInDaggerNewSession: true,
			}).
			Start(ctx)
		require.NoError(t, err)

		require.Eventually(t, func() bool { return engineHasClient(ctx, c, clientID) },
			3*time.Minute, time.Second, "the service's client never started a session")

		_, err = svc.Stop(ctx)
		require.NoError(t, err)
		require.Eventually(t, func() bool { return engineLacksClient(ctx, c, clientID) },
			time.Minute, time.Second, "the service's session outlived the service")
	})

	t.Run("asService when the client's close never arrives", func(ctx context.Context, t *testctx.T) {
		// Taking the service's loopback down stops the nested client's last
		// packets, including the close of its connection to the engine, from
		// reaching the engine's side of that connection. The engine must end
		// the session because the service ended, not because the client said so.
		// The script reports success only when the loopback went down, so a
		// service that lacks the capability fails the test instead of passing
		// as an ordinary asService.
		const loopbackDown = "#!/bin/sh\necho 'Content-Type: text/plain'\necho\nip link set lo down && echo loopback-down\n"

		c := connect(ctx, t)
		clientID := rand.Text()
		svc, err := newSessionService(c, clientID).
			WithNewFile("/www/cgi-bin/loopback-down", loopbackDown, core.ContainerWithNewFileOpts{Permissions: 0o755}).
			AsService(core.ContainerAsServiceOpts{
				Args:                     []string{"sh", "-c", serve},
				DaggerInDaggerNewSession: true,
				InsecureRootCapabilities: true,
			}).
			Start(ctx)
		require.NoError(t, err)

		require.Eventually(t, func() bool { return engineHasClient(ctx, c, clientID) },
			3*time.Minute, time.Second, "the service's client never started a session")

		out, err := core.NewQuery(c).Container().From(busyboxImage).
			WithServiceBinding("svc", svc).
			WithExec([]string{"wget", "-q", "-O-", "http://svc:8080/cgi-bin/loopback-down"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "loopback-down\n", out)

		_, err = svc.Stop(ctx)
		require.NoError(t, err)
		require.Eventually(t, func() bool { return engineLacksClient(ctx, c, clientID) },
			time.Minute, time.Second, "the service's session outlived the service")
	})

	t.Run("up", func(ctx context.Context, t *testctx.T) {
		// up keeps its service running until the calling client closes, so
		// close that client and observe from another one.
		c := connect(ctx, t)
		observer := connect(ctx, t)
		clientID := rand.Text()
		upCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		upErr := make(chan error, 1)
		go func() {
			upErr <- newSessionService(c, clientID).Up(upCtx, core.ContainerUpOpts{
				Args:                     []string{"sh", "-c", serve},
				Random:                   true,
				DaggerInDaggerNewSession: true,
			})
		}()

		require.Eventually(t, func() bool {
			select {
			case err := <-upErr:
				// up returned on its own, e.g. its tunnel failed; keep the
				// result for the check below.
				upErr <- err
				return true
			default:
			}
			return engineHasClient(ctx, observer, clientID)
		}, 3*time.Minute, time.Second, "the service's client never started a session")
		select {
		case err := <-upErr:
			require.Failf(t, "up returned before it was canceled", "%v", err)
		default:
		}

		cancel()
		if err := <-upErr; err != nil {
			require.ErrorIs(t, err, context.Canceled)
		}
		require.NoError(t, c.Close())
		require.Eventually(t, func() bool { return engineLacksClient(ctx, observer, clientID) },
			time.Minute, time.Second, "the service's session outlived its caller")
	})

	t.Run("conflicts with disableDaggerInDagger", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		_, err := core.NewQuery(c).Container().From(busyboxImage).
			WithExposedPort(8080).
			AsService(core.ContainerAsServiceOpts{
				Args:                     []string{"httpd", "-f", "-p", "8080"},
				DisableDaggerInDagger:    true,
				DaggerInDaggerNewSession: true,
			}).
			Hostname(ctx)
		requireErrOut(t, err, `cannot set both "disableDaggerInDagger" and "daggerInDaggerNewSession"`)
	})
}

func (ServiceSuite) TestHostnamesAreStable(ctx context.Context, t *testctx.T) {
	hostname := func(ctx context.Context, c *dagger.Client) string {
		www := core.NewQuery(c).Directory().WithNewFile("index.html", "Hello, world!")

		srv := core.NewQuery(c).Container().
			From("python").
			WithMountedDirectory("/srv/www", www).
			WithWorkdir("/srv/www").
			// NB: chain a few things to make the container a bit more complicated.
			//
			// for example, ContainerIDs aren't totally deterministic as WithExec adds
			// some randomization to how LLB gets marshalled.
			WithExec([]string{"echo", "first"}).
			WithExec([]string{"echo", "second"}).
			WithExec([]string{"echo", "third"}).
			WithEnvVariable("FOO", "123").
			WithEnvVariable("BAR", "456").
			WithExposedPort(8000).
			WithDefaultArgs([]string{"python", "-m", "http.server"}).
			AsService()

		hostname, err := srv.Hostname(ctx)
		require.NoError(t, err)

		return hostname
	}

	t.Run("hostnames are different for different services", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		srv1 := core.NewQuery(c).Container().
			From("python").
			WithExposedPort(8000).
			WithDefaultArgs([]string{"python", "-m", "http.server"}).
			AsService()

		srv2 := core.NewQuery(c).Container().
			From("python").
			WithExposedPort(8001).
			WithDefaultArgs([]string{"python", "-m", "http.server", "8081"}).
			AsService()

		hn1, err := srv1.Hostname(ctx)
		require.NoError(t, err)
		hn2, err := srv2.Hostname(ctx)
		require.NoError(t, err)

		require.NotEqual(t, hn1, hn2)
	})

	t.Run("hostnames are stable within a session", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		hosts := map[string]int{}
		for range 10 {
			hosts[hostname(ctx, c)]++
		}

		require.Len(t, hosts, 1)
	})

	t.Run("hostnames are stable across sessions", func(ctx context.Context, t *testctx.T) {
		hosts := map[string]int{}

		for range 5 {
			c := connect(ctx, t)
			hosts[hostname(ctx, c)]++
		}

		require.Len(t, hosts, 1)
	})
}

func (ServiceSuite) TestHostnameEndpoint(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	t.Run("hostname is same as endpoint", func(ctx context.Context, t *testctx.T) {
		srv := core.NewQuery(c).Container().
			From("python").
			WithExposedPort(8000).
			WithDefaultArgs([]string{"python", "-m", "http.server"}).
			AsService()

		hn, err := srv.Hostname(ctx)
		require.NoError(t, err)

		ep, err := serviceEndpointURL(ctx, srv, 0, "")
		require.NoError(t, err)

		require.Equal(t, hn+":8000", ep)
	})

	t.Run("endpoint can specify arbitrary port", func(ctx context.Context, t *testctx.T) {
		srv := core.NewQuery(c).Container().
			From("python").
			WithDefaultArgs([]string{"python", "-m", "http.server"}).
			AsService()

		hn, err := srv.Hostname(ctx)
		require.NoError(t, err)

		ep, err := serviceEndpointURL(ctx, srv, 1234, "")
		require.NoError(t, err)

		require.Equal(t, hn+":1234", ep)
	})

	t.Run("endpoint with no port errors if no exposed port", func(ctx context.Context, t *testctx.T) {
		srv := core.NewQuery(c).Container().
			From("python").
			WithDefaultArgs([]string{"python", "-m", "http.server"}).
			AsService()

		_, err := serviceEndpointURL(ctx, srv, 0, "")
		require.Error(t, err)
	})
}

func (ServiceSuite) TestWithHostname(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	srv := core.NewQuery(c).Container().
		From(busyboxImage).
		WithWorkdir("/srv").
		WithNewFile("index.html", "Hello, world!").
		WithDefaultArgs([]string{"httpd", "-v", "-f"}).
		WithExposedPort(80).
		AsService().
		WithHostname("wwwhatsup")

	hn, err := srv.Hostname(ctx)
	require.NoError(t, err)
	require.Equal(t, "wwwhatsup", hn)

	ep, err := serviceEndpointURL(ctx, srv, 0, "")
	require.NoError(t, err)

	require.Equal(t, hn+":80", ep)

	_, err = srv.Start(ctx)
	require.NoError(t, err)

	resp, err := core.NewQuery(c).Container().
		From(busyboxImage).
		WithExec([]string{"wget", "-O-", "http://wwwhatsup"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "Hello, world!", resp)
}

// networkGate holds the teardown of service networks in a dev engine, standing
// in for a host whose network lock is contended: the engine waits for the gate
// to open before tearing down a service's network namespace.
type networkGate struct {
	c   *dagger.Client
	dir *core.CacheVolume
}

// gatedNetworkSession connects to a new dev engine whose service network
// teardowns wait for the returned gate. The gate opens when the test ends.
func gatedNetworkSession(ctx context.Context, t *testctx.T) (*dagger.Client, networkGate) {
	c := connect(ctx, t)
	gate := networkGate{c: c, dir: core.NewQuery(c).CacheVolume("network-gate-" + rand.Text())}
	devEngine := devEngineContainerAsService(devEngineContainer(c, func(ctr *core.Container) *core.Container {
		return ctr.
			WithMountedCache("/network-gate", gate.dir).
			WithEnvVariable("_DAGGER_TEST_CNI_RELEASE_GATE", "/network-gate")
	}))
	tunnel, endpoint, err := startTunnelURL(ctx, core.NewQuery(c), devEngine, 0, "tcp")
	require.NoError(t, err)
	t.Cleanup(func() {
		gate.open(context.Background(), t)
		_ = tunnel.Stop(context.Background())
		_, _ = devEngine.Stop(context.Background())
	})
	session, err := dagger.Connect(ctx, dagger.WithRunnerHost(endpoint), dagger.WithLogOutput(testutil.ClientLogOutput(t)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	return session, gate
}

func (g networkGate) run(ctx context.Context, script string) (string, error) {
	return core.NewQuery(g.c).Container().
		From(busyboxImage).
		WithMountedCache("/network-gate", g.dir).
		WithEnvVariable("CACHEBUST", rand.Text()).
		WithExec([]string{"sh", "-c", script}).
		Stdout(ctx)
}

// waitEntered waits until a network teardown is held at the gate, and returns
// its namespace's ID.
func (g networkGate) waitEntered(ctx context.Context, t *testctx.T) string {
	out, err := g.run(ctx, `for i in $(seq 1200); do
for f in /network-gate/entered-*; do [ -e "$f" ] && echo "${f#/network-gate/entered-}" && exit 0; done
sleep 0.1
done
exit 1`)
	require.NoError(t, err, "no network teardown reached the gate")
	return strings.TrimSpace(out)
}

// result returns how the teardown of namespace id ended: "ok", its error, or
// "" if it has not finished.
func (g networkGate) result(ctx context.Context, t *testctx.T, id string) string {
	out, err := g.run(ctx, fmt.Sprintf(`cat /network-gate/done-%s 2>/dev/null || true`, id))
	require.NoError(t, err)
	return out
}

// waitDone waits until the teardown of namespace id has succeeded.
func (g networkGate) waitDone(ctx context.Context, t *testctx.T, id string) {
	out, err := g.run(ctx, fmt.Sprintf(`for i in $(seq 1200); do
[ -e /network-gate/done-%[1]s ] && cat /network-gate/done-%[1]s && exit 0
sleep 0.1
done
exit 1`, id))
	require.NoError(t, err, "the network teardown of %s did not finish", id)
	require.Equal(t, "ok", out, "the network teardown of %s failed", id)
}

func (g networkGate) open(ctx context.Context, t testing.TB) {
	_, err := g.run(ctx, "touch /network-gate/open")
	require.NoError(t, err)
}

// addressService serves its own address over HTTP under hostname.
func addressService(c *dagger.Client, hostname string) *core.Service {
	return core.NewQuery(c).Container().
		From(busyboxImage).
		WithWorkdir("/srv").
		WithDefaultArgs([]string{"sh", "-c", `ip -4 addr show scope global | awk '$1 == "inet" {split($2, a, "/"); printf "%s", a[1]}' > index.html && test -s index.html && exec httpd -v -f`}).
		WithExposedPort(80).
		AsService().
		WithHostname(hostname)
}

// resolve returns the addresses hostname resolves to, and the address of the
// addressService instance that answers on it.
func resolve(ctx context.Context, t *testctx.T, c *dagger.Client, hostname string) (addrs []string, answered string) {
	out, err := core.NewQuery(c).Container().
		From(busyboxImage).
		WithEnvVariable("CACHEBUST", rand.Text()).
		WithExec([]string{"sh", "-c", fmt.Sprintf(
			`nslookup -type=a %[1]s | awk '/^Name:/ {n=1} n && /^Address/ {print $NF}' | sort && echo -- && wget -q -T 5 -O- http://%[1]s`,
			hostname,
		)}).
		Stdout(ctx)
	require.NoError(t, err)
	resolved, served, ok := strings.Cut(out, "--\n")
	require.True(t, ok, out)
	return strings.Fields(resolved), served
}

// Stopping a service does not wait for its network namespace's teardown,
// which can wait a long time for the host's network lock under load.
func (ServiceSuite) TestStopDoesNotWaitForNetworkTeardown(ctx context.Context, t *testctx.T) {
	c, gate := gatedNetworkSession(ctx, t)
	srv := addressService(c, "teardown")
	_, err := srv.Start(ctx)
	require.NoError(t, err)

	// The teardown never finishes while the gate is shut, so a stop that waits
	// for it times out.
	stopCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	_, err = srv.Stop(stopCtx)
	require.NoError(t, err)
	id := gate.waitEntered(ctx, t)
	require.Empty(t, gate.result(ctx, t, id), "the stop returned while its network teardown was held")
}

// A restarted service resolves only to its new instance, both while its
// previous instance's network is still being torn down and after.
func (ServiceSuite) TestRestartResolvesOnlyNewInstance(ctx context.Context, t *testctx.T) {
	c, gate := gatedNetworkSession(ctx, t)
	srv := addressService(c, "restarted")
	_, err := srv.Start(ctx)
	require.NoError(t, err)
	addrs, oldAddr := resolve(ctx, t, c, "restarted")
	require.Equal(t, []string{oldAddr}, addrs)
	stopCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	_, err = srv.Stop(stopCtx)
	require.NoError(t, err)
	oldID := gate.waitEntered(ctx, t)

	_, err = srv.Start(ctx)
	require.NoError(t, err)
	addrs, newAddr := resolve(ctx, t, c, "restarted")
	require.NotEqual(t, oldAddr, newAddr)
	require.Equal(t, []string{newAddr}, addrs, "resolves only to the new instance during the old teardown")

	gate.open(ctx, t)
	gate.waitDone(ctx, t, oldID)
	addrs, answered := resolve(ctx, t, c, "restarted")
	require.Equal(t, newAddr, answered)
	require.Equal(t, []string{newAddr}, addrs, "resolves only to the new instance after the old teardown")
}

func (ServiceSuite) TestContentAddressedModuleScoping(ctx context.Context, t *testctx.T) {
	t.Run("addressable within module", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		_, err := moduleFixture(t, c, "go/service-content-addressed-hoster").
			With(daggerCall("run")).
			Sync(ctx)
		require.NoError(t, err)
	})

	t.Run("addressable across modules", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		_, err := moduleFixture(t, c, "go/service-content-addressed-cross").
			With(withModuleFixture(t, c, "caller", "go/service-content-addressed-caller")).
			With(daggerCall("run")).
			Sync(ctx)
		require.NoError(t, err)
	})
}

func (ServiceSuite) TestWithHostnameModuleScoping(ctx context.Context, t *testctx.T) {
	t.Run("works within module", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		_, err := moduleFixture(t, c, "go/service-hostname-hoster").
			With(daggerCall("run")).
			Sync(ctx)
		require.NoError(t, err)
	})

	t.Run("is not reachable across modules", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		_, err := moduleFixture(t, c, "go/service-hostname-cross").
			With(withModuleFixture(t, c, "caller", "go/service-hostname-caller")).
			With(daggerCall("run")).
			Sync(ctx)
		require.NoError(t, err)
	})
}

// A custom hostname is namespaced into the DNS domain of whichever module
// starts the service, and the running instance is then shared session-wide by
// content digest without that domain being part of its identity. A consumer in
// another module therefore ends up holding a valid handle to a running service
// whose only registered name it cannot resolve. Binding it explicitly still has
// to work: unlike bare-hostname DNS (see TestWithHostnameModuleScoping), the
// consumer was handed the service on purpose.
func (ServiceSuite) TestWithHostnameServiceBindingAcrossModules(ctx context.Context, t *testctx.T) {
	t.Run("service already started by the producing module", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		_, err := moduleFixture(t, c, "go/service-bind-hostname-cross").
			With(withModuleFixture(t, c, "producer", "go/service-bind-hostname-producer")).
			With(daggerCall("run")).
			Sync(ctx)
		require.NoError(t, err)
	})

	t.Run("service first started by the binding itself", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		_, err := moduleFixture(t, c, "go/service-bind-hostname-cross").
			With(withModuleFixture(t, c, "producer", "go/service-bind-hostname-producer")).
			With(daggerCall("run-lazy")).
			Sync(ctx)
		require.NoError(t, err)
	})

	for _, composite := range []bool{false, true} {
		t.Run(fmt.Sprintf("same hostname, composite=%t", composite), func(ctx context.Context, t *testctx.T) {
			c := connect(ctx, t)
			out, err := moduleFixture(t, c, "go/service-bind-hostname-cross").
				With(withModuleFixture(t, c, "producer", "go/service-bind-hostname-producer")).
				With(daggerCall("same-hostname", fmt.Sprintf("--composite=%t", composite))).
				Stdout(ctx)
			require.NoError(t, err)
			require.Equal(t, "hello from the started producer\nlocal", strings.TrimSpace(out))
		})
	}
}

func (ServiceSuite) TestWithHostnameCircular(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	_, err := moduleFixture(t, c, "go/service-relay-caller").
		With(withModuleFixture(t, c, "relayer", "go/service-relayer")).
		With(daggerCall("run")).
		Sync(ctx)
	require.NoError(t, err)
}

func (ServiceSuite) TestServiceTunnelStartsOnceForDifferentClients(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	out, err := moduleFixture(t, c, "go/service-starter-caller").
		With(withModuleFixture(t, c, "starter", "go/service-starter")).
		With(daggerCall("run")).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "1 /cache/svc.txt", strings.TrimSpace(out))
}

func (ServiceSuite) TestPorts(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	srv := core.NewQuery(c).Container().
		From("python").
		WithExposedPort(8000, core.ContainerWithExposedPortOpts{
			Description: "eight thousand",
		}).
		WithExposedPort(9000, core.ContainerWithExposedPortOpts{
			Description: "nine thousand",
			Protocol:    core.NetworkProtocolUdp,
		}).
		WithDefaultArgs([]string{"python", "-m", "http.server"}).
		AsService()

	portCfgs, err := srv.Ports(ctx)
	require.NoError(t, err)

	for i, cfg := range portCfgs {
		port, err := cfg.Port(ctx)
		require.NoError(t, err)

		desc, err := cfg.Description(ctx)
		require.NoError(t, err)

		proto, err := cfg.Protocol(ctx)
		require.NoError(t, err)

		switch i {
		case 0:
			require.Equal(t, 8000, port)
			require.Equal(t, "eight thousand", desc)
			require.Equal(t, core.NetworkProtocolTcp, proto)
		case 1:
			require.Equal(t, 9000, port)
			require.Equal(t, "nine thousand", desc)
			require.Equal(t, core.NetworkProtocolUdp, proto)
		}
	}
}

func (ServiceSuite) TestPortsSkipHealthCheck(ctx context.Context, t *testctx.T) {
	t.Run("Healthchecks pass when all ports are skipped", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		srv := core.NewQuery(c).Container().
			From("python").
			WithExposedPort(6214, core.ContainerWithExposedPortOpts{
				ExperimentalSkipHealthcheck: true,
			}).
			WithExposedPort(6215, core.ContainerWithExposedPortOpts{
				ExperimentalSkipHealthcheck: true,
			}).
			WithDefaultArgs([]string{"python", "-m", "http.server"}).
			AsService()

		_, err := srv.Start(ctx)
		require.NoError(t, err)
	})

	t.Run("Healthchecks pass when some ports are skipped", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		srv := core.NewQuery(c).Container().
			From("python").
			WithExposedPort(6214, core.ContainerWithExposedPortOpts{
				ExperimentalSkipHealthcheck: true,
			}).
			WithExposedPort(8000).
			WithExposedPort(6215, core.ContainerWithExposedPortOpts{
				ExperimentalSkipHealthcheck: true,
			}).
			WithDefaultArgs([]string{"python", "-m", "http.server", "8000"}).
			AsService()

		_, err := srv.Start(ctx)
		require.NoError(t, err)
	})
}

// TestPortHealthCheckIsPrompt checks that services which take a while to
// listen are noticed soon after they do. Each service times the health
// check's dial on its own clock, from the moment it listens. A check that backs
// off between dials is late by seconds for most of these delays, and rarely
// prompt for all three.
func (ServiceSuite) TestPortHealthCheckIsPrompt(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	srvpy := `import http.server, socket, sys, time

time.sleep(float(sys.argv[1]))

s = socket.socket()
s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
s.bind(("", 8000))
s.listen()
listened = time.monotonic()
conn, _ = s.accept()
late = time.monotonic() - listened
conn.close()
s.close()

class Late(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.end_headers()
        self.wfile.write(str(late).encode())

http.server.HTTPServer(("", 8000), Late).serve_forever()
`
	delays := []string{"7", "10", "13"}

	// A cached exec would report an earlier run's services.
	client := core.NewQuery(c).Container().
		From(alpineImage).
		WithEnvVariable("BUST", rand.Text())
	for _, delay := range delays {
		srv := core.NewQuery(c).Container().
			From("python").
			WithNewFile("/srv.py", srvpy).
			WithExposedPort(8000).
			WithDefaultArgs([]string{"python", "/srv.py", delay}).
			AsService()
		client = client.WithServiceBinding("www"+delay, srv)
	}

	// Every service starts before the exec runs, so one exec reads them all.
	out, err := client.
		WithExec([]string{"sh", "-c", `for d in ` + strings.Join(delays, " ") + `; do
			for i in $(seq 10); do wget -q -O- http://www$d:8000 && break; sleep 0.2; done
			echo
		done`}).
		Stdout(ctx)
	require.NoError(t, err)

	lates := strings.Fields(out)
	require.Len(t, lates, len(delays), "output: %q", out)
	for i, delay := range delays {
		late, err := strconv.ParseFloat(lates[i], 64)
		require.NoError(t, err)
		require.Less(t, late, 1.0, "health check noticed the service that listened after %ss %.2fs late", delay, late)
	}
}

func (ServiceSuite) TestPortLifecycle(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	withPorts := core.NewQuery(c).Container().
		From("python").
		WithExposedPort(8000, core.ContainerWithExposedPortOpts{
			Description: "eight thousand tcp",
		}).
		WithExposedPort(8000, core.ContainerWithExposedPortOpts{
			Protocol:    core.NetworkProtocolUdp,
			Description: "eight thousand udp",
		}).
		WithExposedPort(5432)

	cid, err := withPorts.ID(ctx)
	require.NoError(t, err)

	getPorts := `query Test($id: ID!) {
		container: node(id: $id) {
			... on Container {
				exposedPorts {
					port
					protocol
					description
				}
			}
		}
	}`

	type GetPortsResponse struct {
		Container struct {
			ExposedPorts []struct {
				Port        int
				Protocol    core.NetworkProtocol
				Description *string
			}
		} `json:"container"`
	}

	res, err := testutil.QueryWithClient[GetPortsResponse](c, t, getPorts, &testutil.QueryOptions{
		Variables: map[string]any{
			"id": cid,
		},
	})
	require.NoError(t, err)
	require.Len(t, res.Container.ExposedPorts, 3)

	ports := map[string]*string{}
	for _, p := range res.Container.ExposedPorts {
		ports[fmt.Sprintf("%d/%s", p.Port, p.Protocol)] = p.Description
	}

	desc, ok := ports["8000/TCP"]
	require.True(t, ok)
	require.NotNil(t, desc)
	require.Equal(t, "eight thousand tcp", *desc)

	desc, ok = ports["8000/UDP"]
	require.True(t, ok)
	require.NotNil(t, desc)
	require.Equal(t, "eight thousand udp", *desc)

	desc, ok = ports["5432/TCP"]
	require.True(t, ok)
	require.Nil(t, desc)

	withoutTCP := withPorts.WithoutExposedPort(8000)
	cid, err = withoutTCP.ID(ctx)
	require.NoError(t, err)
	res, err = testutil.QueryWithClient[GetPortsResponse](c, t, getPorts, &testutil.QueryOptions{
		Variables: map[string]any{
			"id": cid,
		},
	})
	require.NoError(t, err)
	require.Len(t, res.Container.ExposedPorts, 2)

	ports = map[string]*string{}
	for _, p := range res.Container.ExposedPorts {
		ports[fmt.Sprintf("%d/%s", p.Port, p.Protocol)] = p.Description
	}

	desc, ok = ports["8000/UDP"]
	require.True(t, ok)
	require.NotNil(t, desc)
	require.Equal(t, "eight thousand udp", *desc)

	desc, ok = ports["5432/TCP"]
	require.True(t, ok)
	require.Nil(t, desc)

	withoutUDP := withPorts.WithoutExposedPort(8000, core.ContainerWithoutExposedPortOpts{
		Protocol: core.NetworkProtocolUdp,
	})
	cid, err = withoutUDP.ID(ctx)
	require.NoError(t, err)
	res, err = testutil.QueryWithClient[GetPortsResponse](c, t, getPorts, &testutil.QueryOptions{
		Variables: map[string]any{
			"id": cid,
		},
	})
	require.NoError(t, err)
	require.Len(t, res.Container.ExposedPorts, 2)

	ports = map[string]*string{}
	for _, p := range res.Container.ExposedPorts {
		ports[fmt.Sprintf("%d/%s", p.Port, p.Protocol)] = p.Description
	}

	desc, ok = ports["8000/TCP"]
	require.True(t, ok)
	require.NotNil(t, desc)
	require.NotNil(t, desc)
	require.Equal(t, "eight thousand tcp", *desc)

	desc, ok = ports["5432/TCP"]
	require.True(t, ok)
	require.Nil(t, desc)
}

func (ServiceSuite) TestPortOCIConfig(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	withPorts := core.NewQuery(c).Container().
		From("python").
		WithExposedPort(8000, core.ContainerWithExposedPortOpts{
			Description: "eight thousand tcp",
		}).
		WithExposedPort(8000, core.ContainerWithExposedPortOpts{
			Protocol:    core.NetworkProtocolUdp,
			Description: "eight thousand udp",
		}).
		WithExposedPort(5432).
		WithExposedPort(5432, core.ContainerWithExposedPortOpts{
			Protocol: core.NetworkProtocolUdp,
		})

	dest := t.TempDir()

	imageTar := filepath.Join(dest, "image.tar")

	_, err := withPorts.Export(ctx, imageTar)
	require.NoError(t, err)

	image, err := tarball.ImageFromPath(imageTar, nil)
	require.NoError(t, err)

	config, err := image.ConfigFile()
	require.NoError(t, err)
	ports := []string{}
	for k := range config.Config.ExposedPorts {
		ports = append(ports, k)
	}
	require.ElementsMatch(t, []string{"8000/tcp", "8000/udp", "5432/tcp", "5432/udp"}, ports)

	withoutPorts := withPorts.
		WithoutExposedPort(8000, core.ContainerWithoutExposedPortOpts{
			Protocol: core.NetworkProtocolUdp,
		}).
		WithoutExposedPort(5432)

	imageTar = filepath.Join(dest, "image-without.tar")

	_, err = withoutPorts.Export(ctx, imageTar)
	require.NoError(t, err)

	image, err = tarball.ImageFromPath(imageTar, nil)
	require.NoError(t, err)

	config, err = image.ConfigFile()
	require.NoError(t, err)
	ports = []string{}
	for k := range config.Config.ExposedPorts {
		ports = append(ports, k)
	}
	require.ElementsMatch(t, []string{"8000/tcp", "5432/udp"}, ports)
}

func (ServiceSuite) TestExecServicesSimple(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	srv, url := httpService(ctx, t, c, "Hello, world!")

	hostname, err := srv.Hostname(ctx)
	require.NoError(t, err)

	client := core.NewQuery(c).Container().
		From(alpineImage).
		WithServiceBinding("www", srv).
		WithExec([]string{"apk", "add", "curl"}).
		WithExec([]string{"curl", "-v", url})

	_, err = client.Sync(ctx)
	require.NoError(t, err)

	stdout, err := client.Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "Hello, world!", stdout)

	stderr, err := client.Stderr(ctx)
	require.NoError(t, err)
	require.Contains(t, stderr, "Host: "+hostname)
}

func (ServiceSuite) TestExecServicesWithDagOpsInChain(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	script := core.NewQuery(c).Container().
		From(alpineImage).
		WithNewFile("script", "#!/bin/sh\nmkdir -p /www && echo -n cool > /www/index.html && exec httpd -f -p 1337 -h /www").
		WithExec([]string{"/bin/sh", "-c", "chmod +x script"}).
		File("script")

	srv := core.NewQuery(c).Container().
		From(busyboxImage).
		WithFile("/bin/app", script).
		WithSymlink("doesnt", "matter"). // WithSymlink runs as a dagOp, so this covers services built from dagOp-produced containers
		WithEntrypoint([]string{"/bin/app", "via-entrypoint"}).
		WithDefaultArgs([]string{"/bin/app", "via-default-args"}).
		WithExposedPort(1337)

	s, err := core.NewQuery(c).Container().
		From(alpineImage).
		WithServiceBinding("coolserver", srv.AsService()).
		WithExec([]string{"sh", "-c", "wget -q -O- http://coolserver:1337"}).
		Stdout(ctx)

	require.NoError(t, err)
	require.Equal(t, "cool", s)
}

func (ServiceSuite) TestExecServicesError(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	srv := core.NewQuery(c).Container().
		From(alpineImage).
		WithExposedPort(8080).
		WithDefaultArgs([]string{"sh", "-c", "echo nope; exit 42"}).
		AsService()

	host, err := srv.Hostname(ctx)
	require.NoError(t, err)

	client := core.NewQuery(c).Container().
		From(alpineImage).
		WithServiceBinding("www", srv).
		WithExec([]string{"wget", "http://www:8080"})

	_, err = client.Sync(ctx)
	require.Error(t, err)
	requireErrOut(t, err, "start "+host+" (aliased as www): exit code:")

	var execErr *core.ExecError
	require.True(t, errors.As(err, &execErr), "expected error to be an ExecError, got %T", err)

	// Verify the ExecError contains expected information
	require.Equal(t, 42, execErr.ExitCode)
	require.Equal(t, []string{"sh", "-c", "echo nope; exit 42"}, execErr.Cmd)
	require.Contains(t, execErr.Stdout, "nope\n")
}

func (ServiceSuite) TestExecServiceExitShortCircuits(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	srv := core.NewQuery(c).Container().
		From(alpineImage).
		WithDefaultArgs([]string{"sh", "-c", "while [ ! -f /checked ]; do sleep 1; done; sleep 1; echo service crashed >&2; exit 42"}).
		WithDockerHealthcheck([]string{"touch", "/checked"}, core.ContainerWithDockerHealthcheckOpts{
			Interval:      "1s",
			Timeout:       "1s",
			StartInterval: "100ms",
			Retries:       3,
		}).
		AsService()

	host, err := srv.Hostname(ctx)
	require.NoError(t, err)

	_, err = core.NewQuery(c).Container().
		From(alpineImage).
		WithEnvVariable("CACHEBUST", rand.Text()).
		WithServiceBinding("www", srv).
		WithExec([]string{"sh", "-c", "sleep 10; echo should-not-run"}).
		Sync(ctx)
	require.Error(t, err)
	requireErrOut(t, err, "bound service "+host+" (aliased as www) exited")
	requireErrOut(t, err, "exit code: 42")
	requireErrOut(t, err, "[traceparent:")
}

func (ServiceSuite) TestServiceDependencyExitShortCircuits(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	// dep only crashes once the consumer's command has started, so app has
	// already been returned as running and the exit must propagate through it.
	// The watchdog exits with a different code so a missing signal can't pass
	// for the intended crash.
	gate := core.NewQuery(c).CacheVolume("service-dependency-exit-" + rand.Text())

	dep := core.NewQuery(c).Container().
		From(alpineImage).
		WithMountedCache("/gate", gate).
		WithDefaultArgs([]string{"sh", "-c",
			"for i in $(seq 1 1200); do if [ -f /gate/consumer-started ]; then echo dependency crashed >&2; exit 42; fi; sleep 0.1; done; echo consumer never started >&2; exit 1"}).
		AsService()

	depHost, err := dep.Hostname(ctx)
	require.NoError(t, err)

	srv := core.NewQuery(c).Container().
		From(alpineImage).
		WithServiceBinding("dep", dep).
		WithDefaultArgs([]string{"sh", "-c", "while true; do sleep 1; done"}).
		AsService()

	host, err := srv.Hostname(ctx)
	require.NoError(t, err)

	_, err = core.NewQuery(c).Container().
		From(alpineImage).
		WithEnvVariable("CACHEBUST", rand.Text()).
		WithMountedCache("/gate", gate).
		WithServiceBinding("app", srv).
		WithExec([]string{"sh", "-c", "touch /gate/consumer-started; sleep 10; echo should-not-run"}).
		Sync(ctx)
	require.Error(t, err)
	requireErrOut(t, err, "bound service "+host+" (aliased as app) exited")
	requireErrOut(t, err, "bound service "+depHost+" (aliased as dep) exited")
	requireErrOut(t, err, "exit code: 42")
	requireErrOut(t, err, "[traceparent:")
}

func (ServiceSuite) TestStartExecError(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	// Create a service that will fail immediately with a non-zero exit code
	// The service will start but fail during execution, triggering Service.Start error handling
	failingService := core.NewQuery(c).Container().
		From(alpineImage).
		WithExposedPort(8080).
		WithDefaultArgs([]string{"sh", "-c", "echo 'stdout message'; echo 'stderr message' >&2; exit 42"}).
		AsService()

	// Start the service directly, which should trigger Service.Start and fail
	_, err := failingService.Start(ctx)

	// Verify we get an ExecError
	require.Error(t, err)

	var execErr *core.ExecError
	require.True(t, errors.As(err, &execErr), "expected error to be an ExecError, got %T", err)

	// Verify the ExecError contains expected information
	require.Equal(t, 42, execErr.ExitCode)
	require.Equal(t, []string{"sh", "-c", "echo 'stdout message'; echo 'stderr message' >&2; exit 42"}, execErr.Cmd)
	require.Contains(t, execErr.Stdout, "stdout message")
	require.Contains(t, execErr.Stderr, "stderr message")
}

// A service that the engine refuses to run fails to start with the reason.
func (ServiceSuite) TestStartRefused(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	devEngine := devEngineContainerAsService(devEngineContainer(c,
		engineWithConfig(ctx, t, func(_ context.Context, _ *testctx.T, cfg config.Config) config.Config {
			cfg.Security = &config.Security{InsecureRootCapabilities: ptr(false)}
			return cfg
		}),
	))
	engineSvc, endpoint, err := startTunnelURL(ctx, core.NewQuery(c), devEngine, 0, "tcp")
	require.NoError(t, err)
	t.Cleanup(func() { _ = engineSvc.Stop(ctx) })

	c2, err := dagger.Connect(ctx, dagger.WithRunnerHost(endpoint), dagger.WithLogOutput(testutil.NewTWriter(t)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = c2.Close() })

	serve := func(insecure bool) *core.Service {
		return core.NewQuery(c2).Container().
			From(alpineImage).
			WithExposedPort(8080).
			AsService(core.ContainerAsServiceOpts{
				Args:                     []string{"nc", "-lk", "-p", "8080", "-e", "cat"},
				InsecureRootCapabilities: insecure,
			})
	}

	// The same service starts without the capabilities.
	_, err = serve(false).Start(ctx)
	require.NoError(t, err)

	startCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	_, err = serve(true).Start(startCtx)
	require.ErrorContains(t, err, "security.insecure is not allowed")

	// An exec that needs the service fails with the same reason.
	_, err = core.NewQuery(c2).Container().
		From(alpineImage).
		WithServiceBinding("svc", serve(true)).
		WithExec([]string{"true"}).
		Sync(startCtx)
	require.ErrorContains(t, err, "security.insecure is not allowed")
}

func (ServiceSuite) TestServiceNoExec(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	srv := core.NewQuery(c).Container().
		From(alpineImage).
		WithExposedPort(8080).
		// using error to compare hostname after WithServiceBinding
		WithDefaultArgs([]string{"sh", "-c", "echo nope; exit 42"}).
		AsService()

	host, err := srv.Hostname(ctx)
	require.NoError(t, err)

	client := core.NewQuery(c).Container().
		From(alpineImage).
		WithServiceBinding("www", srv).
		WithExec([]string{"wget", "http://www:8080"})

	_, err = client.Sync(ctx)
	require.Error(t, err)
	requireErrOut(t, err, "start "+host+" (aliased as www)")
}

//go:embed testdata/udp-service.go
var udpSrc string

func (ServiceSuite) TestExecUDPServices(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	srv := core.NewQuery(c).Container().
		From(golangImage).
		WithMountedFile("/src/main.go", core.NewQuery(c).Directory().WithNewFile("main.go", udpSrc).File("main.go")).
		WithExposedPort(4321, core.ContainerWithExposedPortOpts{
			Protocol: core.NetworkProtocolUdp,
		}).
		// use TCP :4322 for health-check to avoid test flakiness, since UDP dial
		// health-checks aren't really a thing
		WithExposedPort(4322).
		WithDefaultArgs([]string{"go", "run", "/src/main.go"}).
		AsService()

	client := core.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"apk", "add", "socat"}).
		WithServiceBinding("echo", srv).
		WithExec([]string{"socat", "-", "udp:echo:4321"}, core.ContainerWithExecOpts{
			Stdin: "Hello, world!",
		})

	_, err := client.Sync(ctx)
	require.NoError(t, err)

	stdout, err := client.Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "Hello, world!", stdout)
}

func (ServiceSuite) TestExecServiceAlias(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	srv, _ := httpService(ctx, t, c, "Hello, world!")

	client := core.NewQuery(c).Container().
		From(alpineImage).
		WithServiceBinding("hello", srv).
		WithExec([]string{"apk", "add", "curl"}).
		WithExec([]string{"curl", "-v", "http://hello"})

	_, err := client.Sync(ctx)
	require.NoError(t, err)

	stdout, err := client.Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "Hello, world!", stdout)

	stderr, err := client.Stderr(ctx)
	require.NoError(t, err)
	require.Contains(t, stderr, "Host: hello")
}

//go:embed testdata/pipe.go
var pipeSrc string

func (ServiceSuite) TestExecServicesDeduping(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	srv := core.NewQuery(c).Container().
		From(golangImage).
		WithMountedFile("/src/main.go", core.NewQuery(c).Directory().WithNewFile("main.go", pipeSrc).File("main.go")).
		WithExposedPort(8080).
		WithDefaultArgs([]string{"go", "run", "/src/main.go"}).
		AsService()

	client := core.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"apk", "add", "curl"}).
		WithServiceBinding("www", srv).
		WithEnvVariable("CACHEBUST", rand.Text())

	eg := new(errgroup.Group)
	eg.Go(func() error {
		_, err := client.
			WithExec([]string{"curl", "-s", "-X", "POST", "http://www:8080/write", "-d", "hello"}).
			Sync(ctx)
		return err
	})

	msg, err := client.
		WithExec([]string{"curl", "-s", "http://www:8080/read"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "hello", msg)

	require.NoError(t, eg.Wait())
}

func (ServiceSuite) TestExecServicesChained(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	srv, _ := httpService(ctx, t, c, "0\n")

	for i := 1; i < 10; i++ {
		httpURL, err := serviceEndpointURL(ctx, srv, 0, "http")
		require.NoError(t, err)

		srv = core.NewQuery(c).Container().
			From("python").
			WithFile(
				"/srv/www/index.html", core.NewQuery(c).HTTP(httpURL, core.HTTPOpts{
					ExperimentalServiceHost: srv,
				}),
			).
			WithExec([]string{"sh", "-c", "echo $0 >> /srv/www/index.html", strconv.Itoa(i)}).
			WithWorkdir("/srv/www").
			WithExposedPort(8000).
			WithDefaultArgs([]string{"python", "-m", "http.server"}).
			AsService()
	}
	require.Equal(t, "0\n1\n2\n3\n4\n5\n6\n7\n8\n9\n", httpQuery(t, c, srv, "http://www:8000"))
}

func (ServiceSuite) TestExecServicesNestedExec(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	nestingLimit := calculateNestingLimit(ctx, c, t)

	thisRepoPath, err := filepath.Abs("../..")
	require.NoError(t, err)

	code := core.NewQuery(c).Host().Directory(thisRepoPath, core.HostDirectoryOpts{
		Include: []string{"core/integration/testdata/nested-c2c/", "sdk/go/", "go.mod", "go.sum"},
	})

	content := rand.Text()
	srv, svcURL := httpService(ctx, t, c, content)

	fileContent, err := core.NewQuery(c).Container().
		From(golangImage).
		With(goCache(c)).
		WithServiceBinding("www", srv).
		WithMountedDirectory("/src", code).
		WithWorkdir("/src").
		WithExec([]string{
			"go", "run", "./core/integration/testdata/nested-c2c/",
			"exec", strconv.Itoa(nestingLimit), svcURL,
		}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, content, fileContent)
}

func (ServiceSuite) TestExecServicesNestedHTTP(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	nestingLimit := calculateNestingLimit(ctx, c, t)

	thisRepoPath, err := filepath.Abs("../..")
	require.NoError(t, err)

	code := core.NewQuery(c).Host().Directory(thisRepoPath, core.HostDirectoryOpts{
		Include: []string{"core/integration/testdata/nested-c2c/", "sdk/go/", "go.mod", "go.sum"},
	})

	content := rand.Text()
	srv, svcURL := httpService(ctx, t, c, content)

	fileContent, err := core.NewQuery(c).Container().
		From(golangImage).
		WithServiceBinding("www", srv).
		WithMountedDirectory("/src", code).
		WithWorkdir("/src").
		WithMountedCache("/go/pkg/mod", core.NewQuery(c).CacheVolume("go-mod")).
		With(withRepoGoModules(c)).
		WithEnvVariable("GOMODCACHE", "/go/pkg/mod").
		WithMountedCache("/go/build-cache", core.NewQuery(c).CacheVolume("go-build")).
		WithEnvVariable("GOCACHE", "/go/build-cache").
		WithExec([]string{
			"go", "run", "./core/integration/testdata/nested-c2c/",
			"http", strconv.Itoa(nestingLimit), svcURL,
		}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, content, fileContent)
}

func (ServiceSuite) TestExecServicesNestedGit(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	nestingLimit := calculateNestingLimit(ctx, c, t)

	thisRepoPath, err := filepath.Abs("../..")
	require.NoError(t, err)

	code := core.NewQuery(c).Host().Directory(thisRepoPath, core.HostDirectoryOpts{
		Include: []string{"core/integration/testdata/nested-c2c/", "sdk/go/", "go.mod", "go.sum"},
	})

	content := rand.Text()
	srv, svcURL := gitService(ctx, t, c, core.NewQuery(c).Directory().WithNewFile("/index.html", content))

	fileContent, err := core.NewQuery(c).Container().
		From(golangImage).
		WithServiceBinding("www", srv).
		WithMountedDirectory("/src", code).
		WithWorkdir("/src").
		WithMountedCache("/go/pkg/mod", core.NewQuery(c).CacheVolume("go-mod")).
		With(withRepoGoModules(c)).
		WithEnvVariable("GOMODCACHE", "/go/pkg/mod").
		WithMountedCache("/go/build-cache", core.NewQuery(c).CacheVolume("go-build")).
		WithEnvVariable("GOCACHE", "/go/build-cache").
		WithExec([]string{
			"go", "run", "./core/integration/testdata/nested-c2c/",
			"git", strconv.Itoa(nestingLimit), svcURL,
		}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, content, fileContent)
}

func (ServiceSuite) TestExportServices(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	content := rand.Text()
	srv, httpURL := httpService(ctx, t, c, content)

	client := core.NewQuery(c).Container().
		From(alpineImage).
		WithServiceBinding("www", srv).
		WithExec([]string{"wget", httpURL})

	filePath := filepath.Join(t.TempDir(), "image.tar")
	actual, err := client.Export(ctx, filePath)
	require.NoError(t, err)
	require.Equal(t, filePath, actual)
}

func (ServiceSuite) TestMultiPlatformExportServices(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	variants := make([]*core.Container, 0, len(platformToUname))
	for platform := range platformToUname {
		srv, url := httpService(ctx, t, c, string(platform))

		ctr := core.NewQuery(c).Container(core.ContainerOpts{Platform: platform}).
			From(alpineImage).
			WithServiceBinding("www", srv).
			WithExec([]string{"wget", url}).
			WithExec([]string{"uname", "-m"})

		variants = append(variants, ctr)
	}

	dest := filepath.Join(t.TempDir(), "image.tar")
	actual, err := core.NewQuery(c).Container().Export(ctx, dest, core.ContainerExportOpts{
		PlatformVariants: variants,
	})
	require.NoError(t, err)
	require.Equal(t, dest, actual)
}

func (ServiceSuite) TestContainerPublish(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	content := rand.Text()
	srv, url := httpService(ctx, t, c, content)

	testRef := registryRef("services-container-publish")
	pushedRef, err := core.NewQuery(c).Container().
		From(alpineImage).
		WithServiceBinding("www", srv).
		WithExec([]string{"wget", url}).
		Publish(ctx, testRef)
	require.NoError(t, err)
	require.NotEqual(t, testRef, pushedRef)
	require.Contains(t, pushedRef, "@sha256:")

	fileContent, err := core.NewQuery(c).Container().
		From(pushedRef).Rootfs().File("/index.html").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, fileContent, content)
}

func (ServiceSuite) TestRootFSServices(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	content := rand.Text()
	srv, url := httpService(ctx, t, c, content)

	fileContent, err := core.NewQuery(c).Container().
		From(alpineImage).
		WithServiceBinding("www", srv).
		WithWorkdir("/sub/out").
		WithExec([]string{"wget", url}).
		Rootfs().
		File("/sub/out/index.html").
		Contents(ctx)

	require.NoError(t, err)
	require.Equal(t, content, fileContent)
}

func (ServiceSuite) TestWithRootFSServices(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	content := rand.Text()
	srv, url := httpService(ctx, t, c, content)

	gitDaemon, repoURL := gitService(ctx, t, c, core.
		// this little maneuver commits the entire rootfs into a git repo
		NewQuery(c).Container().
		From(alpineImage).
		WithServiceBinding("www", srv).
		WithWorkdir("/sub/out").
		WithExec([]string{"wget", url}).
		// NB(vito): related to the package-level comment: Rootfs is not eager,
		// so this is actually OK. File and Directory are eager because they need
		// to check that the path exists (and is a file/dir), but Rootfs always
		// exists, and is always a directory.
		Rootfs())

	gitDir := core.NewQuery(c).Git(repoURL, core.GitOpts{ExperimentalServiceHost: gitDaemon}).
		Branch("main").
		Tree()

	fileContent, err := core.NewQuery(c).Container().
		WithRootfs(gitDir).
		WithExec([]string{"cat", "/sub/out/index.html"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, content, fileContent)
}

func (ServiceSuite) TestDirectoryServices(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	content := rand.Text()
	srv, url := httpService(ctx, t, c, content)

	wget := core.NewQuery(c).Container().
		From(alpineImage).
		WithServiceBinding("www", srv).
		WithWorkdir("/sub/out").
		WithExec([]string{"wget", url})

	t.Run("runs services for Container.Directory.Entries", func(ctx context.Context, t *testctx.T) {
		entries, err := wget.Directory(".").Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"index.html"}, entries)
	})

	t.Run("runs services for Container.Directory.Directory.Entries", func(ctx context.Context, t *testctx.T) {
		entries, err := wget.Directory("/sub").Directory("out").Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"index.html"}, entries)
	})

	t.Run("runs services for Container.Directory.File.Contents", func(ctx context.Context, t *testctx.T) {
		fileContent, err := wget.Directory(".").File("index.html").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, content, fileContent)
	})

	t.Run("runs services for Container.Directory.Export", func(ctx context.Context, t *testctx.T) {
		dest := t.TempDir()

		actual, err := wget.Directory(".").Export(ctx, dest)
		require.NoError(t, err)
		require.Equal(t, dest, actual)

		fileContent, err := os.ReadFile(filepath.Join(dest, "index.html"))
		require.NoError(t, err)
		require.Equal(t, content, string(fileContent))
	})
}

func (ServiceSuite) TestFileServices(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	content := rand.Text()
	srv, url := httpService(ctx, t, c, content)

	client := core.NewQuery(c).Container().
		From(alpineImage).
		WithServiceBinding("www", srv).
		WithWorkdir("/out").
		WithExec([]string{"wget", url})

	fileContent, err := client.File("index.html").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, content, fileContent)
}

func (ServiceSuite) TestWithServiceFileDirectory(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	response := rand.Text()
	srv, httpURL := httpService(ctx, t, c, response)
	httpFile := core.NewQuery(c).HTTP(httpURL, core.HTTPOpts{
		ExperimentalServiceHost: srv,
	})

	gitDaemon, repoURL := gitService(ctx, t, c, core.NewQuery(c).Directory().WithNewFile("README.md", response))
	gitDir := core.NewQuery(c).Git(repoURL, core.GitOpts{ExperimentalServiceHost: gitDaemon}).
		Branch("main").
		Tree()

	t.Run("mounting", func(ctx context.Context, t *testctx.T) {
		useBoth := core.NewQuery(c).Container().
			From(alpineImage).
			WithMountedDirectory("/mnt/repo", gitDir).
			WithMountedFile("/mnt/index.html", httpFile)

		httpContent, err := useBoth.File("/mnt/index.html").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, response, httpContent)

		gitContent, err := useBoth.File("/mnt/repo/README.md").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, response, gitContent)
	})

	t.Run("copying", func(ctx context.Context, t *testctx.T) {
		useBoth := core.NewQuery(c).Container().
			From(alpineImage).
			WithDirectory("/mnt/repo", gitDir).
			WithFile("/mnt/index.html", httpFile)

		httpContent, err := useBoth.File("/mnt/index.html").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, response, httpContent)

		gitContent, err := useBoth.File("/mnt/repo/README.md").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, response, gitContent)
	})
}

func (ServiceSuite) TestDirectoryEntries(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	content := rand.Text()

	gitDaemon, repoURL := gitService(ctx, t, c, core.NewQuery(c).Directory().WithNewFile("README.md", content))

	entries, err := core.NewQuery(c).Git(repoURL, core.GitOpts{ExperimentalServiceHost: gitDaemon}).
		Branch("main").
		Tree().
		Entries(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{".git/", "README.md"}, entries)
}

func (ServiceSuite) TestDirectorySync(ctx context.Context, t *testctx.T) {
	t.Run("triggers error", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		content := rand.Text()
		gitDaemon, repoURL := gitService(ctx, t, c, core.NewQuery(c).Directory().WithNewFile("README.md", content))
		_, err := core.NewQuery(c).Git(repoURL, core.GitOpts{ExperimentalServiceHost: gitDaemon}).
			Branch("foobar").
			Tree().
			Sync(ctx)
		require.Error(t, err)
	})

	t.Run("with chaining", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		content := rand.Text()
		gitDaemon, repoURL := gitService(ctx, t, c, core.NewQuery(c).Directory().WithNewFile("README.md", content))
		repo, err := core.NewQuery(c).Git(repoURL, core.GitOpts{ExperimentalServiceHost: gitDaemon}).
			Branch("main").
			Tree().
			Sync(ctx)
		require.NoError(t, err)

		entries, err := repo.Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{".git/", "README.md"}, entries)
	})
}

func (ServiceSuite) TestDirectoryTimestamp(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	content := rand.Text()
	gitDaemon, repoURL := gitService(ctx, t, c, core.NewQuery(c).Directory().WithNewFile("README.md", content))

	ts := time.Date(1991, 6, 3, 0, 0, 0, 0, time.UTC)
	stamped := core.NewQuery(c).Git(repoURL, core.GitOpts{ExperimentalServiceHost: gitDaemon}).
		Branch("main").
		Tree().
		WithTimestamps(int(ts.Unix()))

	stdout, err := core.NewQuery(c).Container().From(alpineImage).
		WithDirectory("/repo", stamped).
		WithExec([]string{"stat", "/repo/README.md"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Contains(t, stdout, "1991-06-03")
}

func (ServiceSuite) TestWithDirectoryFileServices(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	content := rand.Text()

	gitSrv, repoURL := gitService(ctx, t, c, core.NewQuery(c).Directory().WithNewFile("README.md", content))

	httpSrv, httpURL := httpService(ctx, t, c, content)

	useBoth := core.NewQuery(c).Directory().
		WithDirectory("/repo", core.NewQuery(c).Git(repoURL, core.GitOpts{ExperimentalServiceHost: gitSrv}).Branch("main").Tree()).
		WithFile("/index.html", core.NewQuery(c).HTTP(httpURL, core.HTTPOpts{ExperimentalServiceHost: httpSrv}))

	entries, err := useBoth.Directory("/repo").Entries(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{".git/", "README.md"}, entries)

	fileContent, err := useBoth.File("/index.html").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, content, fileContent)
}

func (ServiceSuite) TestDirectoryExport(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	content := rand.Text()

	gitDaemon, repoURL := gitService(ctx, t, c, core.NewQuery(c).Directory().WithNewFile("README.md", content))

	dest := t.TempDir()

	actual, err := core.NewQuery(c).Git(repoURL, core.GitOpts{ExperimentalServiceHost: gitDaemon}).
		Branch("main").
		Tree().
		Export(ctx, dest)
	require.NoError(t, err)
	require.Equal(t, dest, actual)

	exportedContent, err := os.ReadFile(filepath.Join(dest, "README.md"))
	require.NoError(t, err)
	require.Equal(t, content, string(exportedContent))
}

func (FileSuite) TestServiceContents(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	content := rand.Text()

	gitDaemon, repoURL := gitService(ctx, t, c, core.NewQuery(c).Directory().WithNewFile("README.md", content))

	fileContent, err := core.NewQuery(c).Git(repoURL, core.GitOpts{ExperimentalServiceHost: gitDaemon}).
		Branch("main").
		Tree().
		File("README.md").
		Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, content, fileContent)
}

func (FileSuite) TestServiceSync(ctx context.Context, t *testctx.T) {
	t.Run("triggers error", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		content := rand.Text()
		httpSrv, httpURL := httpService(ctx, t, c, content)

		_, err := core.NewQuery(c).HTTP(httpURL+"/foobar", core.HTTPOpts{
			ExperimentalServiceHost: httpSrv,
		}).Sync(ctx)

		require.Error(t, err)
		requireErrOut(t, err, "status 404")
	})

	t.Run("with chaining", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		content := rand.Text()
		httpSrv, httpURL := httpService(ctx, t, c, content)

		file, err := core.NewQuery(c).HTTP(httpURL, core.HTTPOpts{
			ExperimentalServiceHost: httpSrv,
		}).Sync(ctx)
		require.NoError(t, err)

		fileContent, err := file.Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, content, fileContent)
	})
}

func (FileSuite) TestServiceExport(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	content := rand.Text()

	gitDaemon, repoURL := gitService(ctx, t, c, core.NewQuery(c).Directory().WithNewFile("README.md", content))

	dest := t.TempDir()
	filePath := filepath.Join(dest, "README.md")

	actual, err := core.NewQuery(c).Git(repoURL, core.GitOpts{ExperimentalServiceHost: gitDaemon}).
		Branch("main").
		Tree().
		File("README.md").
		Export(ctx, filePath)
	require.NoError(t, err)
	require.Equal(t, filePath, actual)

	exportedContent, err := os.ReadFile(filePath)
	require.NoError(t, err)
	require.Equal(t, content, string(exportedContent))
}

func (FileSuite) TestServiceTimestamp(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	content := rand.Text()

	httpSrv, httpURL := httpService(ctx, t, c, content)

	ts := time.Date(1991, 6, 3, 0, 0, 0, 0, time.UTC)
	stamped := core.NewQuery(c).HTTP(httpURL, core.HTTPOpts{ExperimentalServiceHost: httpSrv}).
		WithTimestamps(int(ts.Unix()))

	stdout, err := core.NewQuery(c).Container().From(alpineImage).
		WithFile("/index.html", stamped).
		WithExec([]string{"stat", "/index.html"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Contains(t, stdout, "1991-06-03")
}

// TestStartStop tests that a service can be started and stopped. While
// started it can be reached by containers that do not explicitly bind it.
//
// TODO(vito): test that the service stops when the client closes... somehow
func (ServiceSuite) TestStartStop(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	content := rand.Text()

	httpSrv, httpURL := httpService(ctx, t, c, content)

	fetch := func() (string, error) {
		return core.NewQuery(c).Container().
			From(alpineImage).
			WithEnvVariable("BUST", rand.Text()).
			WithExec([]string{"wget", "-O-", httpURL}).
			Stdout(ctx)
	}

	out, err := fetch()
	require.Error(t, err)
	require.Empty(t, out)

	_, err = httpSrv.Start(ctx)
	require.NoError(t, err)

	out, err = fetch()
	require.NoError(t, err)
	require.Equal(t, out, content)

	_, err = httpSrv.Stop(ctx)
	require.NoError(t, err)

	out, err = fetch()
	require.Error(t, err)
	require.Empty(t, out)
}

// TestStartStopKill tests that we send SIGTERM by default, instead of SIGKILL.
// Additionally, we check that we can attempt to SIGKILL a process that is not
// responding to SIGTERM.
func (ServiceSuite) TestStartStopKill(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	httpSrv, httpURL := signalService(ctx, t, c)

	fetch := func() (string, error) {
		return core.NewQuery(c).Container().
			From(alpineImage).
			WithEnvVariable("BUST", rand.Text()).
			WithExec([]string{"wget", "-O-", httpURL + "/signals.txt"}).
			Stdout(ctx)
	}

	out, err := fetch()
	require.Error(t, err)
	require.Empty(t, out)

	_, err = httpSrv.Start(ctx)
	require.NoError(t, err)

	out, err = fetch()
	require.NoError(t, err)
	require.Empty(t, out)

	eg := errgroup.Group{}
	eg.Go(func() error {
		// attempt to SIGTERM the service
		// this won't stop the service though, since the process ignores this one - we'll
		// end up blocking here until the SIGKILL applies
		_, err := httpSrv.Stop(ctx)
		return err
	})

	// ensures that the subprocess gets SIGTERM
	require.Eventually(t, func() bool {
		out, err = fetch()
		require.NoError(t, err)
		return out == "Terminated\n"
	}, time.Minute, time.Second)

	eg.Go(func() error {
		// attempt to SIGKILL the serive (this will work)
		_, err := httpSrv.Stop(ctx, core.ServiceStopOpts{Kill: true})
		return err
	})

	// ensure everyone eventually stops
	eg.Wait()

	out, err = fetch()
	require.Error(t, err)
	require.Empty(t, out)
}

// TestNoCrossTalk shows that services spawned in one client cannot be
// reached by another client.
func (ServiceSuite) TestNoCrossTalk(ctx context.Context, t *testctx.T) {
	c1 := connect(ctx, t)
	defer c1.Close()

	c2 := connect(ctx, t)
	defer c2.Close()

	content1 := rand.Text()

	httpSrv1, httpURL1 := httpService(ctx, t, c1, content1)

	fetch := func(c *dagger.Client) (string, error) {
		return core.NewQuery(c).Container().
			From(alpineImage).
			WithEnvVariable("BUST", rand.Text()).
			WithExec([]string{"wget", "-O-", httpURL1}).
			Stdout(ctx)
	}

	_, err := httpSrv1.Start(ctx)
	require.NoError(t, err)

	out, err := fetch(c1)
	require.NoError(t, err)
	require.Equal(t, out, content1)

	out, err = fetch(c2)
	require.Error(t, err)
	require.Empty(t, out)
}

func (ServiceSuite) TestHostToContainer(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	content := rand.Text()

	t.Run("no options means bind to random", func(ctx context.Context, t *testctx.T) {
		srv := core.NewQuery(c).Container().
			From("python").
			WithMountedDirectory(
				"/srv/www", core.NewQuery(c).Directory().WithNewFile("index.html", content),
			).
			WithWorkdir("/srv/www").
			WithExposedPort(8000).
			WithDefaultArgs([]string{"python", "-m", "http.server"}).
			AsService()

		tunnel, srvURL, err := startTunnelURL(ctx, core.NewQuery(c), srv, 0, "")
		require.NoError(t, err)

		defer func() {
			err := tunnel.Stop(ctx)
			require.NoError(t, err)
		}()

		for range 10 {
			res, err := http.Get("http://" + srvURL)
			require.NoError(t, err)
			defer res.Body.Close()

			body, err := io.ReadAll(res.Body)
			require.NoError(t, err)

			require.Equal(t, content, string(body))
		}
	})

	t.Run("multiple ports", func(ctx context.Context, t *testctx.T) {
		srv := core.NewQuery(c).Container().
			From("python").
			WithMountedDirectory("/srv/www1", core.NewQuery(c).Directory().WithNewFile("index.html", content+"-1")).
			WithMountedDirectory("/srv/www2", core.NewQuery(c).Directory().WithNewFile("index.html", content+"-2")).
			WithDefaultArgs([]string{
				"sh", "-c",
				`( cd /srv/www1 && python -m http.server 8000 ) &
				 ( cd /srv/www2 && python -m http.server 9000 ) &
				 wait`,
			}).
			WithExposedPort(8000).
			WithExposedPort(9000).
			AsService()

		tunnel, addrs, err := startTunnel(ctx, core.NewQuery(c), srv, 8000, 9000)
		require.NoError(t, err)

		defer func() {
			err := tunnel.Stop(ctx)
			require.NoError(t, err)
		}()

		require.Len(t, addrs, 2)
		for i, addr := range addrs {
			res, err := http.Get("http://" + addr)
			require.NoError(t, err)
			defer res.Body.Close()

			body, err := io.ReadAll(res.Body)
			require.NoError(t, err)

			require.Equal(t, fmt.Sprintf("%s-%d", content, i+1), string(body))
		}
	})

	t.Run("native mapping", func(ctx context.Context, t *testctx.T) {
		srv := core.NewQuery(c).Container().
			From("python").
			WithMountedDirectory("/srv/www1", core.NewQuery(c).Directory().WithNewFile("index.html", content+"-1")).
			WithMountedDirectory("/srv/www2", core.NewQuery(c).Directory().WithNewFile("index.html", content+"-2")).
			WithDefaultArgs([]string{
				"sh", "-c",
				`( cd /srv/www1 && python -m http.server 32767 ) &
				 ( cd /srv/www2 && python -m http.server 32766 ) &
				 wait`,
			}).
			WithExposedPort(32767). // NB: trying to avoid conflicts...
			WithExposedPort(32766).
			AsService()

		tunnel, err := core.NewQuery(c).Host().Tunnel(srv).Start(ctx)
		require.NoError(t, err)

		defer func() {
			err := tunnel.Stop(ctx)
			require.NoError(t, err)
		}()

		ports := []int{32767, 32766}
		for _, port := range ports {
			addr, err := tunnel.Address(ctx, fmt.Sprintf("tcp-%d", port))
			require.NoError(t, err)
			_, addrPort, err := net.SplitHostPort(addr)
			require.NoError(t, err)
			require.Equal(t, strconv.Itoa(port), addrPort)
		}

		for i, port := range ports {
			res, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d", port))
			require.NoError(t, err)
			defer res.Body.Close()

			body, err := io.ReadAll(res.Body)
			require.NoError(t, err)

			require.Equal(t, fmt.Sprintf("%s-%d", content, i+1), string(body))
		}
	})

	t.Run("native mapping + extra ports", func(ctx context.Context, t *testctx.T) {
		srv := core.NewQuery(c).Container().
			From("python").
			WithMountedDirectory("/srv/www1", core.NewQuery(c).Directory().WithNewFile("index.html", content+"-1")).
			WithMountedDirectory("/srv/www2", core.NewQuery(c).Directory().WithNewFile("index.html", content+"-2")).
			WithDefaultArgs([]string{
				"sh", "-c",
				// 32764 is not exposed, so nothing health-checks it; wait for it
				// before starting 32765 so the 32765 health check covers both.
				`( cd /srv/www2 && python -m http.server 32764 ) &
				 python -c 'import socket, sys, time; any(socket.socket().connect_ex(("127.0.0.1", 32764)) == 0 or time.sleep(0.1) for _ in range(300)) or sys.exit("port 32764 not ready")' || exit 1
				 ( cd /srv/www1 && python -m http.server 32765 ) &
				 wait`,
			}).
			WithExposedPort(32765). // NB: trying to avoid conflicts...
			// A port is an endpoint only if the container exposes it. Skip its
			// health check, as for a port that is not exposed.
			WithExposedPort(32764, core.ContainerWithExposedPortOpts{ExperimentalSkipHealthcheck: true}).
			AsService()

		tunnel, err := core.NewQuery(c).Host().Tunnel(
			srv.WithEndpoint("tcp-32764", srv.EndpointByName("tcp-32764").WithTCPPort(32764)),
		).Start(ctx)
		require.NoError(t, err)

		defer func() {
			err := tunnel.Stop(ctx)
			require.NoError(t, err)
		}()

		ports := []int{32765, 32764}
		for _, port := range ports {
			addr, err := tunnel.Address(ctx, fmt.Sprintf("tcp-%d", port))
			require.NoError(t, err)
			_, addrPort, err := net.SplitHostPort(addr)
			require.NoError(t, err)
			require.Equal(t, strconv.Itoa(port), addrPort)
		}

		for i, port := range ports {
			res, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d", port))
			require.NoError(t, err)
			defer res.Body.Close()

			body, err := io.ReadAll(res.Body)
			require.NoError(t, err)

			require.Equal(t, fmt.Sprintf("%s-%d", content, i+1), string(body))
		}
	})

	t.Run("no ports to forward", func(ctx context.Context, t *testctx.T) {
		srv := core.NewQuery(c).Container().
			From("python").
			WithMountedDirectory(
				"/srv/www", core.NewQuery(c).Directory().WithNewFile("index.html", content),
			).
			WithWorkdir("/srv/www").
			// WithExposedPort(8000). // INTENTIONAL
			WithDefaultArgs([]string{"python", "-m", "http.server"}).
			AsService()

		_, err := core.NewQuery(c).Host().Tunnel(srv).Start(ctx)
		require.Error(t, err)
	})
}

func tcpService(t *testctx.T, h func(http.ResponseWriter, *http.Request)) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	go http.Serve(l, http.HandlerFunc(h))
	_, portStr, err := net.SplitHostPort(l.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)
	return port
}

func httpQuery(t *testctx.T, c *dagger.Client, svc *core.Service, urls ...string) string {
	var cmds []string
	for _, url := range urls {
		quoted, err := syntax.Quote(url, syntax.LangBash)
		require.NoError(t, err)
		cmds = append(cmds, "wget -O- "+quoted)
	}
	script := strings.Join(cmds, "\n")
	out, err := core.NewQuery(c).Container().
		From(alpineImage).
		WithServiceBinding("www", svc).
		WithExec([]string{"sh", "-c", script}).
		Stdout(t.Context())
	require.NoError(t, err)
	return out
}

func (ServiceSuite) TestContainerToHost(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	port := tcpService(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, r.URL.Query().Get("content"))
	})

	t.Run("simple", func(ctx context.Context, t *testctx.T) {
		host := core.NewQuery(c).Host().Service([]core.PortForward{
			{Frontend: 80, Backend: port},
		})
		for _, content := range []string{"yes", "no", "maybe", "so"} {
			url := "http://www/?content=" + content
			require.Equal(t, content+"\n", httpQuery(t, c, host, url))
		}
	})

	t.Run("using hostname", func(ctx context.Context, t *testctx.T) {
		host := core.NewQuery(c).Host().Service([]core.PortForward{
			{Frontend: 80, Backend: port},
		})
		hn, err := host.Hostname(ctx)
		require.NoError(t, err)
		url := fmt.Sprintf("http://%s/?content=hello", hn)
		require.Equal(t, "hello\n", httpQuery(t, c, host, url))
	})

	t.Run("using endpoint", func(ctx context.Context, t *testctx.T) {
		host := core.NewQuery(c).Host().Service([]core.PortForward{
			{Frontend: 80, Backend: port},
		})
		rootURL, err := serviceEndpointURL(ctx, host, 0, "http")
		require.NoError(t, err)
		require.Equal(t, "hello\n", httpQuery(t, c, host, rootURL+"/?content=hello"))
	})

	t.Run("multiple ports", func(ctx context.Context, t *testctx.T) {
		port2 := tcpService(t, func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintln(w, r.URL.Query().Get("content")+"-2")
		})
		host := core.NewQuery(c).Host().Service([]core.PortForward{
			{Frontend: 80, Backend: port},
			{Frontend: 8000, Backend: port2},
		})
		require.Equal(t, "hey\nhey-2\n", httpQuery(t, c, host,
			"http://www/?content=hey",
			"http://www:8000/?content=hey",
		))
	})

	t.Run("invalid host service", func(ctx context.Context, t *testctx.T) {
		_, err := core.NewQuery(c).Host().Service(nil).ID(ctx)
		require.Error(t, err)
	})
}

func (ServiceSuite) TestSearchDomainAlwaysSet(ctx context.Context, t *testctx.T) {
	// verify that even if the engine doesn't have any search domains to propagate to execs, we still
	// set search domains in those execs

	c, err := dagger.Connect(
		ctx,
		dagger.WithLogOutput(testutil.ClientLogOutput(t)),
	)
	require.NoError(t, err)
	t.Cleanup(func() { c.Close() })

	resolvContents, err := core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"cat", "/etc/resolv.conf"}).
		Stdout(ctx)
	require.NoError(t, err)

	var newResolvContents string
	for line := range strings.SplitSeq(resolvContents, "\n") {
		if strings.HasPrefix(line, "search") {
			continue
		}
		newResolvContents += line + "\n"
	}

	newResolvConf := core.NewQuery(c).Directory().
		WithNewFile("resolv.conf", newResolvContents, core.DirectoryWithNewFileOpts{Permissions: 0644}).
		File("resolv.conf")

	devEngine := devEngineContainer(c, func(ctr *core.Container) *core.Container {
		return ctr.WithMountedFile("/etc/resolv.conf", newResolvConf)
	})
	devEngineSvc := devEngineContainerAsService(devEngine)
	t.Cleanup(func() {
		devEngineSvc.Stop(ctx, core.ServiceStopOpts{Kill: true})
	})

	hostSvc, err := core.NewQuery(c).Host().Tunnel(
		devEngineSvc.WithEndpoint("tcp-1234", devEngineSvc.EndpointByName("tcp-1234").WithTCPPort(32132)),
	).Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() {
		hostSvc.Stop(ctx)
	})

	c2, err := dagger.Connect(ctx,
		dagger.WithRunnerHost("tcp://127.0.0.1:32132"),
		dagger.WithLogOutput(testutil.ClientLogOutput(t)),
	)
	require.NoError(t, err)
	t.Cleanup(func() { c2.Close() })

	resolvContents2, err := core.NewQuery(c2).Container().From(alpineImage).
		WithExec([]string{"cat", "/etc/resolv.conf"}).
		Stdout(ctx)
	require.NoError(t, err)
	var found bool
	for line := range strings.SplitSeq(resolvContents2, "\n") {
		if strings.HasPrefix(line, "search") {
			found = true
			require.Regexp(t, `search [a-z0-9]+\.dagger\.local`, line)
		}
	}
	require.True(t, found)
}

func (ServiceSuite) TestServiceFromUncachedPrivateImage(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	const htpasswd = "john:$2y$05$/iP8ud0Fs8o3NLlElyfVVOp6LesJl3oRLYoc3neArZKWX10OhynSC"
	privateRegistrySvc := core.NewQuery(c).Container().
		From("registry:2").
		WithNewFile("/auth/htpasswd", htpasswd).
		WithEnvVariable("REGISTRY_AUTH", "htpasswd").
		WithEnvVariable("REGISTRY_AUTH_HTPASSWD_REALM", "Registry Realm").
		WithEnvVariable("REGISTRY_AUTH_HTPASSWD_PATH", "/auth/htpasswd").
		WithExposedPort(5000, core.ContainerWithExposedPortOpts{Protocol: core.NetworkProtocolTcp}).
		AsService(core.ContainerAsServiceOpts{UseEntrypoint: true})

	engineSvc := devEngineContainerAsService(devEngineContainer(c,
		func(ctr *core.Container) *core.Container {
			return ctr.
				WithServiceBinding("registry", privateRegistrySvc)
		},
		engineWithBkConfig(ctx, t, func(ctx context.Context, t *testctx.T, cfg bkconfig.Config) bkconfig.Config {
			cfg.Registries = map[string]resolverconfig.RegistryConfig{
				"registry:5000": {
					PlainHTTP: ptr(true),
				},
			}
			return cfg
		}),
	))

	const authFile = `{
        "auths": {
                "registry:5000": {
                        "auth": "am9objp4RmxlamFQZGpydDI1RHZy"
                }
        }
}`

	privateImageRef := "registry:5000/test:latest"
	ctr := engineClientContainer(ctx, t, c, engineSvc).
		WithNewFile("/docker/config.json", authFile).
		WithEnvVariable("DOCKER_CONFIG", "/docker").
		With(daggerNonNestedExec("core",
			"container",
			"from", "--address", busyboxImage,
			"with-workdir", "--path", "/srv",
			"with-new-file", "--path", "index.html", "--contents", "yoyoyo",
			"with-default-args", "--args", "httpd,-v,-f",
			"with-exposed-port", "--port", "80",
			"publish", "--address", privateImageRef,
		)).
		// prune the engine to ensure it's not cached no mo
		With(daggerNonNestedExec("core",
			"engine", "local-cache", "prune",
		)).
		With(daggerNonNestedExec("-c",
			"container | from "+alpineImage+" | with-service-binding idc $(container | from "+privateImageRef+" | with-exposed-port 80 | as-service) | with-exec apk add curl | with-exec curl http://idc | stdout",
		))

	out, err := ctr.Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "yoyoyo", strings.TrimSpace(out))
}

func httpService(ctx context.Context, t testing.TB, c *dagger.Client, content string) (*core.Service, string) {
	return httpServiceAuth(ctx, t, c, content, "", nil)
}
func httpServiceDir(ctx context.Context, t testing.TB, c *dagger.Client, dir *core.Directory) (*core.Service, string) {
	return httpServiceDirAuth(ctx, t, c, "", dir, "", nil)
}

func httpServiceAuth(ctx context.Context, t testing.TB, c *dagger.Client, content string, username string, token *core.Secret) (*core.Service, string) {
	return httpServiceDirAuth(ctx, t, c, "", core.NewQuery(c).Directory().WithNewFile("index.html", content), username, token)
}

func httpServiceDirAuth(ctx context.Context, t testing.TB, c *dagger.Client, hostname string, dir *core.Directory, username string, token *core.Secret) (*core.Service, string) {
	t.Helper()

	if username == "" {
		username = "x-access-token"
	}

	var tokenPlaintext string
	if token != nil {
		var err error
		tokenPlaintext, err = token.Plaintext(ctx)
		require.NoError(t, err)
	}

	tmpl, err := template.New("").Parse(`
server {
	listen       80;
	server_name  localhost;

	location / {
		root   /usr/share/nginx/html;
		index  index.html index.htm;
	}

	{{ if .token }}
	auth_basic            "Restricted";
	auth_basic_user_file  /usr/share/nginx/htpasswd;
	{{ end }}
}
`)
	require.NoError(t, err)

	var config bytes.Buffer
	err = tmpl.Execute(&config, map[string]any{
		"token": tokenPlaintext,
	})
	require.NoError(t, err)

	svc := core.NewQuery(c).Container().
		From("nginx").
		WithNewFile("/etc/nginx/conf.d/default.conf", config.String()).
		WithMountedDirectory("/usr/share/nginx/html", dir).
		WithEnvVariable("CACHE_BUSTER", fmt.Sprintf("%s-%d", username, time.Now().UnixNano())).
		WithMountedSecret("/usr/share/nginx/htpasswd", core.NewQuery(c).SetSecret("htpasswd-"+rand.Text(), username+":{PLAIN}"+tokenPlaintext), core.ContainerWithMountedSecretOpts{
			Owner: "nginx",
		}).
		WithExposedPort(80).
		AsService(core.ContainerAsServiceOpts{UseEntrypoint: true})

	if hostname == "" {
		hostname, err = svc.Hostname(ctx)
		require.NoError(t, err)
	} else {
		svc = svc.WithHostname(hostname)
	}
	url := fmt.Sprintf("http://%s", hostname)
	return svc, url
}

func gitSmartHTTPServiceDirAuth(ctx context.Context, t testing.TB, c *dagger.Client, hostname string, dir *core.Directory, username string, token *core.Secret, publicRead ...bool) (*core.Service, string) {
	t.Helper()

	if username == "" {
		username = "x-access-token"
	}

	var tokenPlaintext string
	if token != nil {
		var err error
		tokenPlaintext, err = token.Plaintext(ctx)
		require.NoError(t, err)
	}

	tmpl, err := template.New("").Parse(`
{{ if .publicRead }}
map "$arg_service:$uri" $git_auth_realm {
	default off;
	~git-receive-pack "Git";
}
{{ end }}
server {
	listen       80;
	server_name  localhost;

	# Route everything to git-http-backend (smart-HTTP)
	location ~ ^/(?<git_path>.*)$ {
		{{ if .token }}
		auth_basic            {{ if .publicRead }}$git_auth_realm{{ else }}"Git"{{ end }};
		auth_basic_user_file  /usr/share/nginx/htpasswd;
		{{ end }}

		include               /etc/nginx/fastcgi_params;
		fastcgi_param         GIT_HTTP_EXPORT_ALL "";
		fastcgi_param         GIT_PROJECT_ROOT      /var/www;
		fastcgi_param         PATH_INFO             /$git_path;
		fastcgi_param         SCRIPT_FILENAME       /usr/lib/git-core/git-http-backend;
		fastcgi_pass          unix:/var/run/fcgiwrap.socket;
	}
}
`)
	require.NoError(t, err)

	var config bytes.Buffer
	require.NoError(t, tmpl.Execute(&config, map[string]any{
		"token":      tokenPlaintext,
		"publicRead": len(publicRead) > 0 && publicRead[0],
	}))

	ctr := core.NewQuery(c).Container().
		From("nginx").
		WithExec([]string{"sh", "-lc", `
set -eux
apt-get update
apt-get install -y --no-install-recommends git fcgiwrap spawn-fcgi ca-certificates
rm -rf /var/lib/apt/lists/*
test -x /usr/lib/git-core/git-http-backend
`}).
		WithNewFile("/etc/nginx/conf.d/default.conf", config.String()).
		WithMountedDirectory("/var/www", dir).
		WithEnvVariable("CACHE_BUSTER", fmt.Sprintf("%s-%d", username, time.Now().UnixNano()))

	if token != nil {
		ctr = ctr.WithMountedSecret(
			"/usr/share/nginx/htpasswd", core.NewQuery(c).SetSecret("htpasswd-"+rand.Text(), username+":{PLAIN}"+tokenPlaintext), core.ContainerWithMountedSecretOpts{Owner: "nginx"},
		)
	}

	svc := ctr.
		WithExposedPort(80).
		WithEntrypoint([]string{"sh", "-lc",
			"spawn-fcgi -s /var/run/fcgiwrap.socket -M 766 /usr/sbin/fcgiwrap && exec nginx -g 'daemon off;'"}).
		AsService(core.ContainerAsServiceOpts{UseEntrypoint: true})

	if hostname == "" {
		var err error
		hostname, err = svc.Hostname(ctx)
		require.NoError(t, err)
	} else {
		svc = svc.WithHostname(hostname)
	}
	return svc, "http://" + hostname
}

func gitService(ctx context.Context, t *testctx.T, c *dagger.Client, content *core.Directory) (*core.Service, string) {
	t.Helper()
	return gitServiceWithBranch(ctx, t, c, content, "main")
}

func gitServiceWithBranch(ctx context.Context, t *testctx.T, c *dagger.Client, content *core.Directory, branchName string) (*core.Service, string) {
	t.Helper()

	const gitPort = 9418
	gitDaemon := core.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"apk", "add", "git", "git-daemon"}).
		WithDirectory("/root/srv", makeGitDir(c, content, branchName)).
		WithExposedPort(gitPort).
		WithDefaultArgs([]string{"sh", "-c", "git daemon --verbose --export-all --enable=receive-pack --base-path=/root/srv"}).
		AsService()

	gitHost, err := gitDaemon.Hostname(ctx)
	require.NoError(t, err)

	repoURL := fmt.Sprintf("git://%s/repo.git", gitHost)

	return gitDaemon, repoURL
}

func gitServiceHTTPWithBranch(ctx context.Context, t testing.TB, c *dagger.Client, hostname string, content *core.Directory, branchName string, username string, token *core.Secret) (*core.Service, string) {
	t.Helper()

	gitDaemon, repoURL := httpServiceDirAuth(ctx, t, c, hostname, makeGitDir(c, content, branchName), username, token)
	repoURL += "/repo.git"
	return gitDaemon, repoURL
}

func makeGitDir(c *dagger.Client, content *core.Directory, branchName string) *core.Directory {
	return core.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		WithDirectory("/root/repo", content).
		WithNewFile("/root/create.sh", fmt.Sprintf(`#!/bin/sh

set -e -u -x

cd /root

git config --global user.email "root@localhost"
git config --global user.name "Test User"

mkdir srv

cd repo
	if [ ! -d .git ]; then
		git init
		git branch -m %s
		git add -A
		git commit -m "init"
	fi
cd ..

cd srv
	git clone --no-local --bare ../repo repo.git
	cd repo.git
		git update-server-info
	cd ..
cd ..
`, branchName),
		).
		WithExec([]string{"sh", "/root/create.sh"}).
		Directory("/root/srv")
}

// signalService is a little helper service that writes assorted signals that
// it receives to /signals.txt.
func signalService(ctx context.Context, t *testctx.T, c *dagger.Client) (*core.Service, string) {
	t.Helper()

	srv := core.NewQuery(c).Container().
		From("python").
		WithNewFile("/signals.py", `
import http.server
import signal
import socketserver
import sys
import time

def print_signal(signum, frame):
        with open("./signals.txt", "a+") as f:
                print(signal.strsignal(signum), file=f)
for sig in [signal.SIGINT, signal.SIGTERM]:
	signal.signal(sig, print_signal)

with socketserver.TCPServer(("", 8000), http.server.SimpleHTTPRequestHandler) as httpd:
    print("serving at port 8000")
    httpd.serve_forever()
`).
		WithWorkdir("/srv/www").
		WithNewFile("signals.txt", "").
		WithExposedPort(8000).
		WithDefaultArgs([]string{"python", "/signals.py"}).
		AsService()

	httpURL, err := serviceEndpointURL(ctx, srv, 0, "http")
	require.NoError(t, err)

	return srv, httpURL
}

var (
	nestingLimitOnce       = &sync.Once{}
	calculatedNestingLimit int
)

// search domains cap out at 256 chars, and these tests have to run in
// environments that may have some pre-configured (k8s) or may already be
// nested (dagger-in-dagger), so we need to calculate how deeply we can nest.
func calculateNestingLimit(ctx context.Context, c *dagger.Client, t *testctx.T) int {
	nestingLimitOnce.Do(func() {
		baseSearch, err := core.NewQuery(c).Container().
			From(alpineImage).
			WithExec([]string{"grep", `^search\s`, "/etc/resolv.conf"}).
			Stdout(ctx)
		require.NoError(t, err)

		t.Logf("initial search domains list: %s", strings.TrimSpace(baseSearch))

		// first, lop off the prefix and strip any remaining whitespace
		baseSearchLen := len(strings.TrimSpace(strings.TrimPrefix(baseSearch, "search")))

		// next, calculate the length each additional domain will consume
		domainLen := len(network.SessionDomain("dummy")) + 1 // account for space

		// finally, divide the available space by the amount needed for each domain
		calculatedNestingLimit = (256 - baseSearchLen) / domainLen

		t.Logf("nesting limit: %d (256-%d)/%d",
			calculatedNestingLimit,
			baseSearchLen,
			domainLen)
	})

	if calculatedNestingLimit < 1 {
		t.Skipf("too many search domains; unable to test nesting")
	}

	return calculatedNestingLimit
}

func (ServiceSuite) TestHealthcheckCommand(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	maingo := `package main

import (
	"fmt"
	"net/http"
	"os"
	"time"
)

func main() {
	http.HandleFunc("/test-file-was-created", func(w http.ResponseWriter, r *http.Request) {
		for i := 0; i < 10; i++ {
			f, err := os.Open("/the-check-was-run")
			if err != nil {
				time.Sleep(time.Second)
				continue
			}
			_ = f.Close()
			fmt.Fprintf(w, "OK")
			return
		}
		fmt.Fprintf(w, "FAIL")
	})

	fmt.Println(http.ListenAndServe(":8080", nil))
}`
	buildctr := core.NewQuery(c).Container().
		From(golangImage).
		WithWorkdir("/work").
		WithNewFile("/work/main.go", maingo).
		WithExec([]string{"go", "build", "-o=app", "main.go"})

	for _, tt := range []struct {
		name    string
		shell   bool
		command []string
	}{
		// A healthcheck replaces the engine's port check, so each check also
		// waits for the app to accept connections on 8080 before it records
		// that it ran: otherwise the service can be ready before the app
		// listens, and the client's request is refused.
		{
			name:    "shell",
			shell:   true,
			command: []string{"nc -z -w 1 127.0.0.1 8080 && touch /the-check-was-run"},
		},
		{
			name:    "cmd",
			shell:   false,
			command: []string{"/bin/sh", "-c", "/usr/bin/nc -z -w 1 127.0.0.1 8080 && /bin/touch /the-check-was-run"},
		},
	} {
		t.Run(tt.name, func(ctx context.Context, t *testctx.T) {
			binctr := core.NewQuery(c).Container().
				From(alpineImage).
				WithFile("/bin/app", buildctr.File("/work/app")).
				WithEntrypoint([]string{"/bin/app", "via-entrypoint"}).
				WithDefaultArgs([]string{"/bin/app", "via-default-args"}).
				WithDockerHealthcheck(tt.command, core.ContainerWithDockerHealthcheckOpts{
					Shell:         tt.shell,
					Interval:      "1s",
					Timeout:       "3s",
					StartPeriod:   "10s",
					StartInterval: "1s",
					Retries:       1,
				}).
				WithExposedPort(8080)

			curlctr := core.NewQuery(c).Container().
				From(alpineImage).
				WithExec([]string{"sh", "-c", "apk add curl"})

			output, err := curlctr.
				WithServiceBinding("myapp", binctr.AsService()).
				WithExec([]string{"sh", "-c", "curl -vXGET 'http://myapp:8080/test-file-was-created'"}).
				Stdout(ctx)
			require.NoError(t, err)
			require.Equal(t, "OK", output)
		})
	}
}

func (ServiceSuite) TestServiceHealthcheckFailure(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	srv := core.NewQuery(c).Container().
		From("python").
		WithDefaultArgs([]string{"python", "-m", "http.server", "8080"}).
		WithExposedPort(8080).
		WithDockerHealthcheck([]string{"sh", "-c", "echo 'check said no' && echo 'eek an error' >&2 && exit 42"}).
		AsService()

	host, err := srv.Hostname(ctx)
	require.NoError(t, err)

	client := core.NewQuery(c).Container().
		From(alpineImage).
		WithServiceBinding("www", srv).
		WithExec([]string{"wget", "http://www:8080"})

	_, err = client.Sync(ctx)
	require.Error(t, err)
	requireErrOut(t, err, "start "+host+" (aliased as www): health check errored: exit code:")

	var execErr *core.ExecError
	require.True(t, errors.As(err, &execErr), "expected error to be an ExecError, got %T", err)

	// Verify the ExecError contains expected information
	require.Equal(t, "check said no\n", execErr.Stdout)
	require.Equal(t, "eek an error\n", execErr.Stderr)
	require.Equal(t, []string{"sh", "-c", "echo 'check said no' && echo 'eek an error' >&2 && exit 42"}, execErr.Cmd)
}
