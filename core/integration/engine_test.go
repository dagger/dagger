package core

// These tests cover the Dagger engine process and the client/engine contract.
// They verify signal handling, engine naming, `dagger api with-session`, version
// compatibility, cancellation, Prometheus metrics, DagQL cache cleanup, and
// client metadata reuse.
//
// See also:
// - provision_test.go: engine provisioning and driver selection.
// - engine_persistence_test.go: engine state across restarts.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"dagger.io/dagger/core"

	bkconfig "github.com/dagger/dagger/internal/buildkit/cmd/buildkitd/config"
	"github.com/pelletier/go-toml"
	"golang.org/x/sync/errgroup"

	"dagger.io/dagger"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/config"
	"github.com/dagger/dagger/engine/distconsts"
	"github.com/dagger/dagger/internal/testutil"
	"github.com/dagger/dagger/network"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type (
	EngineSuite           struct{}
	CachePersistenceSuite struct{}
	LocalCacheSuite       struct{}
)

func TestEngine(t *testing.T) {
	testctx.New(t, Middleware()...).RunTests(EngineSuite{})
}

func TestCachePersistence(t *testing.T) {
	testctx.New(t, Middleware()...).RunTests(CachePersistenceSuite{})
}

func TestLocalCache(t *testing.T) {
	testctx.New(t, Middleware()...).RunTests(LocalCacheSuite{})
}

func devEngineContainerAsService(ctr *core.Container) *core.Service {
	return ctr.AsService(core.ContainerAsServiceOpts{
		UseEntrypoint:            true,
		InsecureRootCapabilities: true,
	})
}

// devEngineContainer returns a nested dev engine.
func devEngineContainer(c *dagger.Client, withs ...func(*core.Container) *core.Container) *core.Container {
	return devEngineContainerWithStateKey(c, "dagger-dev-engine-state-"+rand.Text(), withs...)
}

func devEngineContainerWithStateKey(c *dagger.Client, stateCacheKey string, withs ...func(*core.Container) *core.Container) *core.Container {
	// This loads the engine.tar file from the host into the container, that
	// was set up by the test caller. This is used to spin up additional dev
	// engines.
	var tarPath string
	if v, ok := os.LookupEnv("_DAGGER_TESTS_ENGINE_TAR"); ok {
		tarPath = v
	} else {
		tarPath = "./bin/engine.tar"
	}
	devEngineTar := core.NewQuery(c).Host().File(tarPath)

	ctr := core.NewQuery(c).Container().Import(devEngineTar)
	for _, with := range withs {
		ctr = with(ctr)
	}

	deviceName, cidr := testutil.GetUniqueNestedEngineNetwork()
	return ctr.
		WithMountedCache("/var/lib/dagger", core.NewQuery(c).CacheVolume(stateCacheKey)).
		WithExposedPort(1234, core.ContainerWithExposedPortOpts{Protocol: core.NetworkProtocolTcp}).
		WithDefaultArgs([]string{
			"--addr", "tcp://0.0.0.0:1234",
			// avoid network conflicts with other tests
			"--network-name", deviceName,
			"--network-cidr", cidr,
			// An engine pre-creates a pool of network namespaces, 128 by
			// default. Tests run many nested engines at once, and the kernel
			// creates and destroys all of those namespaces under its global
			// network lock, which every service start and stop also needs.
			"--oci-cni-pool-size", "1",
		})
}

func engineWithConfig(ctx context.Context, t *testctx.T, cfgFns ...func(context.Context, *testctx.T, config.Config) config.Config) func(*core.Container) *core.Container {
	return func(ctr *core.Container) *core.Container {
		t.Helper()

		var cfg config.Config

		entries, err := ctr.Directory("/etc/dagger").Entries(ctx)
		require.NoError(t, err)
		if slices.Contains(entries, "engine.json") {
			existingCfgStr, err := ctr.File("/etc/dagger/engine.json").Contents(ctx)
			require.NoError(t, err)
			cfg, err = config.Load(strings.NewReader(existingCfgStr))
			require.NoError(t, err)
		}

		for _, cfgFn := range cfgFns {
			cfg = cfgFn(ctx, t, cfg)
		}

		var buf bytes.Buffer
		require.NoError(t, cfg.Save(&buf))
		return ctr.WithNewFile("/etc/dagger/engine.json", buf.String())
	}
}

func engineWithBkConfig(ctx context.Context, t *testctx.T, cfgFns ...func(context.Context, *testctx.T, bkconfig.Config) bkconfig.Config) func(*core.Container) *core.Container {
	return func(ctr *core.Container) *core.Container {
		t.Helper()

		var cfg bkconfig.Config

		entries, err := ctr.Directory("/etc/dagger").Entries(ctx)
		require.NoError(t, err)
		if slices.Contains(entries, "engine.toml") {
			existingCfgStr, err := ctr.File("/etc/dagger/engine.toml").Contents(ctx)
			require.NoError(t, err)

			cfg, err = bkconfig.Load(strings.NewReader(existingCfgStr))
			require.NoError(t, err)
		}

		for _, cfgFn := range cfgFns {
			cfg = cfgFn(ctx, t, cfg)
		}

		newCfgBytes, err := toml.Marshal(cfg)
		require.NoError(t, err)

		return ctr.WithNewFile("/etc/dagger/engine.toml", string(newCfgBytes))
	}
}

// CLI execs on this container must disable nesting to connect to devEngine.
func engineClientContainer(ctx context.Context, t *testctx.T, c *dagger.Client, devEngine *core.Service) *core.Container {
	daggerCli := daggerCliFile(t, c)

	cliBinPath := "/bin/dagger"
	endpoint, err := serviceEndpointURL(ctx, devEngine, 1234, "tcp")
	require.NoError(t, err)
	return core.NewQuery(c).Container().From(alpineImage).
		WithServiceBinding("dev-engine", devEngine).
		WithMountedFile(cliBinPath, daggerCli).
		WithEnvVariable("_EXPERIMENTAL_DAGGER_CLI_BIN", cliBinPath).
		WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", endpoint)
}

// withNonNestedDevEngine configures a Container to use the same dev engine
// as the tests are running against but while avoiding use of a nested exec.
// This is needed occasionally for tests like TestGenerators where we
// can't use nested execs.
// It works because our integ test setup code in the dagger-dev module mount
// in the engine service's unix sock to the test container.
func nonNestedDevEngine(c *dagger.Client) func(*core.Container) *core.Container {
	return func(ctr *core.Container) *core.Container {
		return ctr.
			WithUnixSocket("/run/dagger-engine.sock", core.NewQuery(c).Host().UnixSocket("/run/dagger-engine.sock")).
			WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", "unix:///run/dagger-engine.sock")
	}
}

// withStableClientID has the non-nested clients of a container be of the host that the ID
// names. Without it, each is of a host of its own, as a nested client always is.
func withStableClientID(id string) core.WithContainerFunc {
	return func(ctr *core.Container) *core.Container {
		return ctr.
			WithEnvVariable("XDG_STATE_HOME", "/state").
			WithNewFile("/state/dagger/stable_client_id", id)
	}
}

func (EngineSuite) TestExitsZeroOnSignal(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	// engine should shutdown with exit code 0 when receiving SIGTERM
	ctr := devEngineContainer(c, func(c *core.Container) *core.Container {
		t.Helper()

		c = c.WithNewFile(
			"/usr/local/bin/dagger-entrypoint.sh",
			`#!/bin/sh
set -ex
/usr/local/bin/dagger-engine --debug &
engine_pid=$!

sleep 5
kill -TERM $engine_pid
wait $engine_pid
exit $?
`,
			core.ContainerWithNewFileOpts{Permissions: 0o700},
		)

		// do a sync here so our timeout doesn't include overhead of importing the engine itself
		var err error
		c, err = c.Sync(ctx)
		require.NoError(t, err)
		return c
	})

	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	t = t.WithContext(ctx)
	_, err := ctr.Sync(ctx)
	require.NoError(t, err)
}

func (EngineSuite) TestSetsNameFromEnv(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	engineName := "my-special-engine"
	engineVersion := engine.Version + "-special"
	devEngineSvc := devEngineContainerAsService(devEngineContainer(c, func(c *core.Container) *core.Container {
		return c.
			WithEnvVariable("_EXPERIMENTAL_DAGGER_ENGINE_NAME", engineName).
			WithEnvVariable("_EXPERIMENTAL_DAGGER_VERSION", engineVersion)
	}))

	clientCtr := engineClientContainer(ctx, t, c, devEngineSvc)

	// The engine name reaches the user via the client's "connected" INFO log,
	// which only the streaming plain frontend prints (the report frontend, the
	// non-TTY default, doesn't render passing-span logs).
	clientCtr = clientCtr.
		WithEnvVariable("DAGGER_PROGRESS", "plain").
		WithExec([]string{"dagger", "core", "version"}, core.ContainerWithExecOpts{DisableDaggerInDagger: true})

	// version call
	stdout, err := clientCtr.Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, engineVersion, strings.TrimSpace(stdout))

	// in progress output
	stderr, err := clientCtr.Stderr(ctx)
	require.NoError(t, err)
	require.Contains(t, stderr, engineName)
	require.Contains(t, stderr, engineVersion)

	clientCtr = clientCtr.WithExec([]string{"dagger", "core", "engine", "name"}, core.ContainerWithExecOpts{DisableDaggerInDagger: true})

	// name call
	stdout, err = clientCtr.Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, engineName, strings.TrimSpace(stdout))
}

// An engine started with default flags inside another engine whose containers
// are on the default range, as a released engine run inside a default engine
// is, still reaches the network: it moves its own container network off that
// range, rather than take over its parent's addresses, the parent's DNS server
// among them.
func (EngineSuite) TestNestedOnParentNetwork(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	// The parent: an engine whose containers are on the default range. The
	// engine under test is on another range, so the parent keeps it.
	parent := devEngineContainerAsService(devEngineContainer(c).
		WithDefaultArgs([]string{
			"--addr", "tcp://0.0.0.0:1234",
			"--network-cidr", network.DefaultCIDR,
			"--oci-cni-pool-size", "1",
		}))
	tunnel, endpoint, err := startTunnelURL(ctx, core.NewQuery(c), parent, 0, "tcp")
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = tunnel.Stop(context.WithoutCancel(ctx))
		_, _ = parent.Stop(context.WithoutCancel(ctx))
	})
	onParent, err := dagger.Connect(ctx,
		dagger.WithRunnerHost(endpoint),
		dagger.WithLogOutput(testutil.ClientLogOutput(t)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = onParent.Close() })

	// In one of the parent's containers, an engine on the default range: no
	// --network-cidr. Its pool size is the tests' own, as for every nested
	// engine.
	nested := devEngineContainerAsService(devEngineContainer(onParent).
		WithDefaultArgs([]string{
			"--addr", "tcp://0.0.0.0:1234",
			"--oci-cni-pool-size", "1",
		}))

	marker := rand.Text()
	out, err := engineClientContainer(ctx, t, onParent, nested).
		WithExec([]string{
			"dagger", "core", "container",
			"from", "--address=" + alpineImage,
			"with-exec", "--args", "echo," + marker,
			"stdout",
		}, core.ContainerWithExecOpts{DisableDaggerInDagger: true}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Contains(t, out, marker)
}

// An engine run as a Dagger service starts under Dagger's /.init, so its
// entrypoint isn't PID 1. The entrypoint must still move every process out
// of the root cgroup, or it can't enable controllers for the execs' cgroups.
//
// A process can also join the root cgroup while the entrypoint starts, as a
// client connecting through "docker exec" does. The entrypoint must retry
// then: without the controllers, every exec runs without them, and crun
// spends about a second retrying to enable them at each container start.
func (EngineSuite) TestExecCgroupControllers(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	for _, tc := range []struct {
		name   string
		rejoin bool
	}{
		{"entrypoint not PID 1", false},
		{"process joins the root cgroup at start", true},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.W[*testing.T]) {
			devEngineSvc := devEngineContainerAsService(devEngineContainer(c, func(ctr *core.Container) *core.Container {
				if !tc.rejoin {
					return ctr
				}
				path, err := ctr.EnvVariable(ctx, "PATH")
				require.NoError(t, err)
				// The entrypoint reads the root cgroup's processes with cat.
				// Right after its first read, a process starts in the root
				// cgroup, as a "docker exec" can, so it isn't among those the
				// entrypoint moves out before it enables the controllers. Like
				// a connected client's, it stays: once the root cgroup is
				// empty, crun could enable the controllers itself.
				return ctr.
					WithNewFile("/cgroup-race/cat", `#!/bin/sh
busybox cat "$@" || exit
if [ "$1" = /sys/fs/cgroup/cgroup.procs ] && mkdir /cgroup-race/joined 2>/dev/null; then
	sleep 86400 < /dev/null > /dev/null 2>&1 &
fi
`, core.ContainerWithNewFileOpts{Permissions: 0o755}).
					WithEnvVariable("PATH", "/cgroup-race:"+path)
			}))
			clientCtr := engineClientContainer(ctx, t, c, devEngineSvc).
				WithExec([]string{"dagger", "query"}, core.ContainerWithExecOpts{
					Stdin:                 `{container{from(address:"` + alpineImage + `"){withExec(args:["sh","-c","cat /sys/fs/cgroup/cgroup.controllers 2>/dev/null || echo no-cgroup-v2"]){stdout}}}}`,
					DisableDaggerInDagger: true,
				})
			stdout, err := clientCtr.Stdout(ctx)
			require.NoError(t, err)
			var res struct {
				Container struct {
					From struct {
						WithExec struct {
							Stdout string
						}
					}
				}
			}
			require.NoError(t, json.Unmarshal([]byte(stdout), &res))
			if strings.TrimSpace(res.Container.From.WithExec.Stdout) == "no-cgroup-v2" {
				// The entrypoint only sets up controllers on cgroup v2.
				t.Skip("the engine's execs aren't on cgroup v2")
			}
			controllers := strings.Fields(res.Container.From.WithExec.Stdout)
			for _, want := range []string{"cpu", "memory", "pids"} {
				require.Contains(t, controllers, want, "the exec's cgroup has no %s controller", want)
			}
		})
	}
}

// When memory runs out, the kernel's OOM killer kills an exec before the
// engine, whose death would end every session on it, including when the
// engine was started with OOM protection, as in a Kubernetes Guaranteed pod.
func (EngineSuite) TestExecOOMScoreAboveEngine(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	for _, tc := range []struct {
		name       string
		startScore string
	}{
		{"default start score", ""},
		// Kubernetes gives every container of a Guaranteed pod -997.
		{"protected start score", "-997"},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.W[*testing.T]) {
			// Each runtime command the engine runs starts with the engine's
			// OOM score; a wrapper around the runtime records it.
			scores := core.NewQuery(c).CacheVolume("oom-scores-" + rand.Text())
			devEngineSvc := devEngineContainerAsService(devEngineContainer(c, func(ctr *core.Container) *core.Container {
				ctr = ctr.
					WithMountedCache("/oom-scores", scores).
					WithFile("/usr/local/bin/crun.real", ctr.File(distconsts.RuntimePath)).
					WithNewFile(distconsts.RuntimePath, `#!/bin/sh
cat /proc/self/oom_score_adj > /oom-scores/engine
exec /usr/local/bin/crun.real "$@"
`, core.ContainerWithNewFileOpts{Permissions: 0o755})
				if tc.startScore == "" {
					return ctr
				}
				entrypoint, err := ctr.Entrypoint(ctx)
				require.NoError(t, err)
				return ctr.WithEntrypoint(append([]string{"sh", "-c",
					`echo ` + tc.startScore + ` > /proc/self/oom_score_adj && exec "$0" "$@"`,
				}, entrypoint...))
			}))
			stdout, err := engineClientContainer(ctx, t, c, devEngineSvc).
				WithExec([]string{"dagger", "query"}, core.ContainerWithExecOpts{
					Stdin:                 `{container{from(address:"` + alpineImage + `"){withExec(args:["cat","/proc/self/oom_score_adj"]){stdout}}}}`,
					DisableDaggerInDagger: true,
				}).
				Stdout(ctx)
			require.NoError(t, err)
			var res struct {
				Container struct {
					From struct {
						WithExec struct {
							Stdout string
						}
					}
				}
			}
			require.NoError(t, json.Unmarshal([]byte(stdout), &res))
			execScore, err := strconv.Atoi(strings.TrimSpace(res.Container.From.WithExec.Stdout))
			require.NoError(t, err)

			engineOut, err := core.NewQuery(c).Container().From(alpineImage).
				WithMountedCache("/oom-scores", scores).
				WithExec([]string{"cat", "/oom-scores/engine"}).
				Stdout(ctx)
			require.NoError(t, err)
			engineScore, err := strconv.Atoi(strings.TrimSpace(engineOut))
			require.NoError(t, err)

			// -999 is the lowest score that leaves the engine killable.
			require.Equal(t, -999, engineScore, "the engine's OOM score")
			require.Equal(t, 0, execScore, "an exec's OOM score")
		})
	}
}

// Once an exec is done, its container is gone from the runtime, whether its
// process succeeded, failed or couldn't start, and whether the runtime
// removed it or the engine had to.
func (EngineSuite) TestExecLeavesNoContainer(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	for _, tc := range []struct {
		name    string
		runtime func(*core.Container) *core.Container
	}{
		{"runtime removes it", func(ctr *core.Container) *core.Container { return ctr }},
		{"runtime keeps it", func(ctr *core.Container) *core.Container {
			// Keep every container after its run, as a run that fails before
			// the runtime can remove it does.
			return ctr.
				WithFile("/usr/local/bin/crun.real", ctr.File(distconsts.RuntimePath)).
				WithNewFile(distconsts.RuntimePath, `#!/bin/sh
for arg do
	shift
	set -- "$@" "$arg"
	if [ "$arg" = run ]; then
		set -- "$@" --keep
	fi
done
exec /usr/local/bin/crun.real "$@"
`, core.ContainerWithNewFileOpts{Permissions: 0o755})
		}},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.W[*testing.T]) {
			// The runtime keeps each container's state in a directory named by
			// its ID.
			runtimeState := core.NewQuery(c).CacheVolume("runtime-state-" + rand.Text())
			devEngineSvc := devEngineContainerAsService(devEngineContainer(c, func(ctr *core.Container) *core.Container {
				return tc.runtime(ctr).WithMountedCache(distconsts.RuntimeStateRoot, runtimeState)
			}))
			_, err := engineClientContainer(ctx, t, c, devEngineSvc).
				WithExec([]string{"dagger", "query"}, core.ContainerWithExecOpts{
					Stdin: `{container{from(address:"` + alpineImage + `"){
						succeeded: withExec(args:["true"]){exitCode}
						failed: withExec(args:["false"], expect: ANY){exitCode}
						missing: withExec(args:["/no-such-command"], expect: ANY){exitCode}
					}}}`,
					DisableDaggerInDagger: true,
				}).
				Sync(ctx)
			require.NoError(t, err)

			// The runtime's own entries are hidden.
			containers, err := core.NewQuery(c).Container().From(alpineImage).
				WithMountedCache("/state", runtimeState).
				WithExec([]string{"ls", "/state"}).
				Stdout(ctx)
			require.NoError(t, err)
			require.Empty(t, strings.TrimSpace(containers), "containers left in the runtime")
		})
	}
}

// Something outside an exec's container can still be using its rootfs mount
// after the process exits (#14744). The exec must still succeed, its rootfs
// must not stay mounted, and its result must stay usable while the old mount
// is still held.
func (EngineSuite) TestExecRootfsBusyAfterExit(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	// A process in the engine's mount namespace keeps its cwd in the rootfs of
	// the exec that marks it, until the engine has unmounted it or 30s pass,
	// and then until an exec on the first one's result runs. It reports
	// whether the engine detached the rootfs while it was held, and whether
	// that next exec ran while it still was.
	results := core.NewQuery(c).CacheVolume("rootfs-holder-" + rand.Text())
	devEngineSvc := devEngineContainerAsService(devEngineContainer(c, func(ctr *core.Container) *core.Container {
		entrypoint, err := ctr.Entrypoint(ctx)
		require.NoError(t, err)
		return ctr.
			WithMountedCache("/holder", results).
			WithEntrypoint(append([]string{"sh", "-c", `(
	until set -- /tmp/rootfs*/hold-rootfs && [ -e "$1" ]; do sleep 0.05; done
	d=${1%/hold-rootfs}
	cd "$d" || exit 1
	touch rootfs-held
	i=0
	while grep -q " $d " /proc/self/mountinfo && [ $i -lt 300 ]; do sleep 0.1; i=$((i+1)); done
	if grep -q " $d " /proc/self/mountinfo; then result=mounted; else result=detached; fi
	i=0
	until set -- /tmp/rootfs*/reused && [ -e "$1" ] || [ $i -ge 300 ]; do sleep 0.1; i=$((i+1)); done
	if [ $result = detached ] && [ ! -e "$1" ]; then result=not-reused-while-held; fi
	cd /
	echo $result > /holder/result.tmp
	mv /holder/result.tmp /holder/result
) &
exec "$0" "$@"`,
			}, entrypoint...))
	}))
	// Keep the engine, and so the holder, running after the client is done.
	_, err := devEngineSvc.Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = devEngineSvc.Stop(context.WithoutCancel(ctx), core.ServiceStopOpts{Kill: true})
	})
	_, err = engineClientContainer(ctx, t, c, devEngineSvc).
		WithExec([]string{"dagger", "query"}, core.ContainerWithExecOpts{
			Stdin: `{container{from(address:"` + alpineImage + `"){
				withExec(args:["sh","-c","touch /hold-rootfs && timeout 60 sh -c 'until [ -e /rootfs-held ]; do sleep 0.1; done'"]){
					withExec(args:["sh","-c","touch /reused && sleep 1"]){exitCode}
				}
			}}}`,
			DisableDaggerInDagger: true,
		}).
		Sync(ctx)
	assert.NoError(t, err)

	result, err := core.NewQuery(c).Container().From(alpineImage).
		WithMountedCache("/holder", results).
		WithEnvVariable("READ", rand.Text()).
		WithExec([]string{"sh", "-c", "timeout 120 sh -c 'until [ -e /holder/result ]; do sleep 0.1; done'; cat /holder/result"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "detached", strings.TrimSpace(result), "the exec's rootfs mount while still held")
}

func (EngineSuite) TestDaggerExec(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	for _, tc := range []struct {
		name string
		cmd  string
	}{
		{"with-session", "dagger api with-session"},
		{"compat", "dagger run"},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.W[*testing.T]) {
			devEngine := devEngineContainerAsService(devEngineContainer(c))

			clientCtr := engineClientContainer(ctx, t, c, devEngine)

			command := fmt.Sprintf(`
				export NO_COLOR=1
				jq -n '{query:"{container{from(address: \"%s\"){file(path: \"/etc/alpine-release\"){contents}}}}"}' | \
				%s sh -c 'curl -s \
					-u $DAGGER_SESSION_TOKEN: \
					--max-time 30 \
					-H "content-type:application/json" \
					-d @- \
					http://127.0.0.1:$DAGGER_SESSION_PORT/query'`,
				alpineImage,
				tc.cmd,
			)

			clientCtr = clientCtr.
				// The stderr assertion below checks the plain frontend's live
				// span stream ("Container.from"); the report frontend (the
				// non-TTY default) renders the tree once at exit with
				// call-chain naming instead.
				WithEnvVariable("DAGGER_PROGRESS", "plain").
				WithExec([]string{"apk", "add", "jq", "curl"}).
				WithExec([]string{"sh", "-c", command}, core.ContainerWithExecOpts{DisableDaggerInDagger: true})

			stdout, err := clientCtr.Stdout(ctx)
			require.NoError(t, err)
			require.Contains(t, stdout, distconsts.AlpineVersion)
			require.JSONEq(t, `{"data": {"container": {"from": {"file": {"contents": "`+distconsts.AlpineVersion+`\n"}}}}}`, stdout)

			stderr, err := clientCtr.Stderr(ctx)
			require.NoError(t, err)
			// verify we got some progress output
			require.Contains(t, stderr, "Container.from")
		})
	}
}

func (EngineSuite) TestCurrentTimestamp(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	before := time.Now().UTC().Truncate(time.Second)
	first, err := core.NewQuery(c).CurrentTimestamp(ctx)
	require.NoError(t, err)
	firstTime, err := time.Parse(time.RFC3339, first)
	require.NoError(t, err)
	require.True(t, strings.HasSuffix(first, "Z"), "timestamp must use UTC")
	require.False(t, firstTime.Before(before))
	require.False(t, firstTime.After(time.Now()))

	// RFC3339 timestamps have second precision. Cross a second boundary to
	// verify that repeated calls through the same client are not cached.
	time.Sleep(time.Second)
	second, err := core.NewQuery(c).CurrentTimestamp(ctx)
	require.NoError(t, err)
	secondTime, err := time.Parse(time.RFC3339, second)
	require.NoError(t, err)
	require.True(t, strings.HasSuffix(second, "Z"), "timestamp must use UTC")
	require.True(t, secondTime.After(firstTime), "timestamp must not be cached")
	require.False(t, secondTime.After(time.Now()))
}

func (EngineSuite) TestVersionCompat(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	tcs := []struct {
		name string

		engineVersion    string
		engineMinVersion string
		clientVersion    string
		clientMinVersion string

		errs []string
	}{
		{
			// v2.0.0 > v1.0.0 for both client and engine
			name:             "compatible",
			engineVersion:    "v2.0.0",
			engineMinVersion: "v1.0.0",
			clientVersion:    "v2.0.0",
			clientMinVersion: "v1.0.0",
		},
		{
			// v2.0.0 > v1.0.0 for both client and engine
			name:             "compatible",
			engineVersion:    "v2.0.0",
			engineMinVersion: "v2.0.0",
			clientVersion:    "v2.0.0",
			clientMinVersion: "v2.0.0",
		},
		{
			// v2.0.0 < v3.0.0 for the client
			name:             "client incompatible",
			engineVersion:    "v2.0.0",
			engineMinVersion: "v1.0.0",
			clientVersion:    "v2.0.0",
			clientMinVersion: "v3.0.0",
			errs: []string{
				"incompatible client version v2.0.0",
			},
		},
		{
			// v2.0.0 < v3.0.0 for the engine
			name:             "engine incompatible",
			engineVersion:    "v2.0.0",
			engineMinVersion: "v3.0.0",
			clientVersion:    "v2.0.0",
			clientMinVersion: "v1.0.0",
			errs: []string{
				"incompatible engine version v2.0.0",
			},
		},
		{
			// v2.0.0 < v3.0.0 for both client and engine
			name:             "client and engine incompatible",
			engineVersion:    "v2.0.0",
			engineMinVersion: "v3.0.0",
			clientVersion:    "v2.0.0",
			clientMinVersion: "v3.0.0",
			errs: []string{
				"incompatible engine version v2.0.0",
			},
		},
		{
			// v2.0.1-foobar > v2.0.0 for both client and engine
			name:             "new dev version",
			engineVersion:    "v2.0.1-foobar",
			engineMinVersion: "v2.0.0",
			clientVersion:    "v2.0.1-foobar",
			clientMinVersion: "v2.0.0",
		},
		{
			// a prerelease of v2.0.0 shares base v2.0.0, so it satisfies a
			// ">= v2.0.0" gate under base-version comparison
			name:             "prerelease of the required version",
			engineVersion:    "v2.0.0-foobar",
			engineMinVersion: "v2.0.0",
			clientVersion:    "v2.0.0-foobar",
			clientMinVersion: "v2.0.0",
		},

		{
			// dev versions for the same version are happily compatible (even
			// if not a perfect match)
			name:             "compatible dev versions",
			engineVersion:    "v2.0.0-dev-123",
			engineMinVersion: "v2.0.0-dev-456",
			clientVersion:    "v2.0.0-dev-456",
			clientMinVersion: "v2.0.0-dev-123",
		},
		{
			// but for different versions, they're incompatible
			name:             "incompatible dev versions",
			engineVersion:    "v2.0.0-dev-123",
			engineMinVersion: "v2.0.1-dev-456",
			clientVersion:    "v2.0.1-dev-456",
			clientMinVersion: "v2.0.0-dev-123",
			errs: []string{
				"incompatible engine version v2.0.0-dev-123",
			},
		},

		{
			// pre-releases match if they're exactly the same
			name:             "compatible prereleases",
			engineVersion:    "v2.0.0-foo-123",
			engineMinVersion: "v2.0.0-foo-123",
			clientVersion:    "v2.0.0-foo-123",
			clientMinVersion: "v2.0.0-foo-123",
		},
		{
			// differing prerelease suffixes still share base v2.0.0, so they
			// are compatible too: base-version comparison ignores the suffix
			name:             "prereleases of the same base",
			engineVersion:    "v2.0.0-foo-123",
			engineMinVersion: "v2.0.0-foo-456",
			clientVersion:    "v2.0.0-foo-456",
			clientMinVersion: "v2.0.0-foo-123",
		},

		// empty clients/engines can happen with manual builds
		{
			name:             "compatible empty client",
			engineVersion:    "v2.0.0",
			engineMinVersion: "v1.0.0",
			clientVersion:    "",
			clientMinVersion: "v1.0.0",
		},
		{
			name:             "compatible empty engine",
			engineVersion:    "",
			engineMinVersion: "v1.0.0",
			clientVersion:    "v2.0.0",
			clientMinVersion: "v1.0.0",
		},
	}

	engines := map[string]*core.Service{}
	enginesMu := sync.Mutex{}

	for _, tc := range tcs {
		// get a cached engine if possible (saves spinning up more engines than we need to)
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			devEngineSvcKey := tc.engineVersion + " " + tc.clientMinVersion
			enginesMu.Lock()
			devEngineSvc, ok := engines[devEngineSvcKey]
			if !ok {
				devEngine := devEngineContainer(c, func(c *core.Container) *core.Container {
					return c.
						WithEnvVariable("_EXPERIMENTAL_DAGGER_VERSION", tc.engineVersion).
						WithEnvVariable("_EXPERIMENTAL_DAGGER_MIN_VERSION", tc.clientMinVersion)
				})
				devEngineSvc = devEngineContainerAsService(devEngine)
				engines[devEngineSvcKey] = devEngineSvc
			}
			enginesMu.Unlock()

			clientCtr := engineClientContainer(ctx, t, c, devEngineSvc)

			clientCtr = clientCtr.
				WithEnvVariable("_EXPERIMENTAL_DAGGER_VERSION", tc.clientVersion).
				WithEnvVariable("_EXPERIMENTAL_DAGGER_MIN_VERSION", tc.engineMinVersion)
			if tc.errs == nil {
				clientCtr = clientCtr.
					WithNewFile("/query.graphql", `{ version }`).
					WithExec([]string{"sh", "-c", "dagger version && dagger query --doc /query.graphql"}, core.ContainerWithExecOpts{DisableDaggerInDagger: true})
			} else {
				clientCtr = clientCtr.
					WithNewFile("/query.graphql", `{ version }`).
					WithExec([]string{"sh", "-c", "! dagger query --doc /query.graphql"}, core.ContainerWithExecOpts{DisableDaggerInDagger: true})
			}

			if tc.errs == nil {
				stdout, err := clientCtr.Stdout(ctx)
				require.NoError(t, err)

				// check that both the client and engine versions appear
				// somewhere in the combined output
				require.Contains(t, stdout, tc.clientVersion)
				require.Contains(t, stdout, tc.engineVersion)
			} else {
				stderr, err := clientCtr.Stderr(ctx)
				require.NoError(t, err)

				// check the error is contained
				for _, tcerr := range tc.errs {
					require.Contains(t, stderr, tcerr)
				}
			}
		})
	}
}

func (EngineSuite) TestModuleVersionCompat(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	tcs := []struct {
		name string

		engineVersion    string
		moduleVersion    string
		moduleMinVersion string

		errs []string
	}{
		{
			name:             "compatible equal",
			engineVersion:    "v2.0.0",
			moduleVersion:    "v2.0.0",
			moduleMinVersion: "v1.0.0",
		},
		{
			name:             "compatible less",
			engineVersion:    "v2.0.0",
			moduleVersion:    "v1.0.0",
			moduleMinVersion: "v1.0.0",
		},
		{
			name:             "incompatible too old",
			engineVersion:    "v2.0.0",
			moduleVersion:    "v0.9.0",
			moduleMinVersion: "v1.0.0",
			errs: []string{
				"module requires dagger v0.9.0",
				"support for that version has been removed",
			},
		},
		{
			name:             "incompatible too new",
			engineVersion:    "v2.0.0",
			moduleVersion:    "v2.0.1",
			moduleMinVersion: "v1.0.0",
			errs: []string{
				"module requires dagger v2.0.1, but you have v2.0.0",
			},
		},
		{
			name:             "old style dev version",
			engineVersion:    "v2.0.0",
			moduleVersion:    "badbadbad",
			moduleMinVersion: "v1.0.0",
			errs: []string{
				"module requires dagger v0.11.9", // old-style dev versions are equivalent to v0.11.9
				"support for that version has been removed",
			},
		},
	}

	engines := map[string]*core.Service{}
	enginesMu := sync.Mutex{}

	for _, tc := range tcs {
		// get a cached engine if possible (saves spinning up more engines than we need to)
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			devEngineSvcKey := tc.engineVersion + " " + tc.moduleMinVersion
			enginesMu.Lock()
			devEngineSvc, ok := engines[devEngineSvcKey]
			if !ok {
				devEngine := devEngineContainer(c, func(c *core.Container) *core.Container {
					return c.
						WithEnvVariable("_EXPERIMENTAL_DAGGER_VERSION", tc.engineVersion).
						WithEnvVariable("_EXPERIMENTAL_DAGGER_MIN_VERSION", tc.moduleMinVersion)
				})
				devEngineSvc = devEngineContainerAsService(devEngine)
				engines[devEngineSvcKey] = devEngineSvc
			}
			enginesMu.Unlock()

			clientCtr := engineClientContainer(ctx, t, c, devEngineSvc)

			clientCtr = clientCtr.
				WithWorkdir("/work").
				// set version to empty, this makes it the latest, we don't want to
				// test client compat (that's the previous tests)
				WithEnvVariable("_EXPERIMENTAL_DAGGER_VERSION", "").
				With(withModuleFixture(t, c, "/work", "go/bare"))

			clientCtr = clientCtr.
				WithNewFile("/work/dagger.json", `{"name": "bare", "sdk": "go", "engineVersion": "`+tc.moduleVersion+`"}`).
				WithNewFile("/query.graphql", `{containerEcho(stringArg:"hello"){stdout}}`)

			if tc.errs == nil {
				clientCtr = clientCtr.
					WithExec([]string{"sh", "-c", "dagger query -m . --doc /query.graphql"}, core.ContainerWithExecOpts{DisableDaggerInDagger: true})
			} else {
				clientCtr = clientCtr.
					WithExec([]string{"sh", "-c", "! dagger query -m . --doc /query.graphql"}, core.ContainerWithExecOpts{DisableDaggerInDagger: true})
			}

			stderr, err := clientCtr.Stderr(ctx)
			require.NoError(t, err)
			for _, tcerr := range tc.errs {
				require.Contains(t, stderr, tcerr)
			}
		})
	}
}

func (EngineSuite) TestModuleVersionCompatInvalid(ctx context.Context, t *testctx.T) {
	// a variant of the above test, but the format of the config file has
	// changed, and can't be correctly unmarshalled - but we should still get a
	// reasonable error

	c := connect(ctx, t)

	modGen := moduleFixture(t, c, "go/bare").
		WithNewFile("dagger.json", `{ "name": "bare", "engineVersion": "v100.0.0", "sdk": 123 }`)
	_, err := modGen.
		With(daggerQueryAt(".", `{containerEcho(stringArg:"hello"){stdout}}`)).
		Stdout(ctx)
	require.Error(t, err)
	requireErrOut(t, err, `module requires dagger v100.0.0, but you have`)
}

func (EngineSuite) TestConcurrentCallContextCanceled(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	l, err := net.Listen("tcp", "localhost:0")
	require.NoError(t, err)
	t.Cleanup(func() {
		l.Close()
	})
	port := l.Addr().(*net.TCPAddr).Port

	hitCh := make(chan struct{}, 1)
	allDoneCh := make(chan struct{})
	httpSrv := http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case hitCh <- struct{}{}:
			default:
			}

			select {
			case <-allDoneCh:
				w.Write([]byte("done"))
			default:
				w.Write([]byte("hi"))
			}
		}),
		BaseContext: func(net.Listener) context.Context {
			return ctx
		},
	}
	go httpSrv.Serve(l)

	httpSvc := core.NewQuery(c).Host().Service([]core.PortForward{{
		Backend:  port,
		Frontend: port,
	}})

	ctr, err := core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"apk", "add", "curl"}).
		WithServiceBinding("srv", httpSvc).
		WithEnvVariable("PORT", fmt.Sprintf("%d", port)).
		WithEnvVariable("CACHEBUSTER", rand.Text()).
		Sync(ctx)
	require.NoError(t, err)
	ctr = ctr.WithExec([]string{
		"sh", "-c",
		// request http://srv:$PORT/ in a loop until it returns "done"
		"until [ \"$(curl -s http://srv:$PORT/)\" = \"done\" ]; do sleep 1; done",
	})

	ctx1, cancel1 := context.WithCancel(ctx)
	errCh1 := make(chan error, 1)
	go func() {
		defer close(errCh1)
		_, err := ctr.Sync(ctx1)
		errCh1 <- err
	}()
	// wait for the first hit to the server so we know the exec is running
	select {
	case <-hitCh:
	case <-time.After(60 * time.Second): // extremely generous for when the engine is very slow under load
	}

	// start the second duped exec
	errCh2 := make(chan error, 1)
	go func() {
		defer close(errCh2)
		_, err := ctr.Sync(ctx)
		errCh2 <- err
	}()

	// give the second dupe exec some time to start running
	for range 3 {
		select {
		case <-hitCh:
		case <-time.After(60 * time.Second):
		}
	}

	// cancel the first exec, verify it errors
	cancel1()
	select {
	case err := <-errCh1:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(60 * time.Second):
		t.Fatal("timed out waiting for errCh1")
	}

	// make sure the exec is still running despite cancelation of first client
	for range 2 {
		select {
		case <-hitCh:
		case <-time.After(60 * time.Second):
		}
	}

	// tell the exec to break its loop and exit, verify no error despite earlier cancelation
	close(allDoneCh)
	select {
	case err := <-errCh2:
		require.NoError(t, err)
	case <-time.After(60 * time.Second):
		t.Fatal("timed out waiting for errCh2")
	}
}

func (EngineSuite) TestMaxParallelism(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	connectEngine := func(t *testctx.T, maxParallelism int) *core.Query {
		devEngine := devEngineContainer(c, engineWithBkConfig(ctx, t, func(ctx context.Context, t *testctx.T, cfg bkconfig.Config) bkconfig.Config {
			cfg.Workers.OCI.MaxParallelism = maxParallelism
			return cfg
		}))
		engineSvc, endpoint, err := startTunnelURL(ctx, core.NewQuery(c), devEngineContainerAsService(devEngine), 0, "tcp")
		require.NoError(t, err)
		t.Cleanup(func() { _ = engineSvc.Stop(ctx) })
		nested := connect(ctx, t,
			dagger.WithRunnerHost(endpoint),
			dagger.WithLogOutput(testutil.ClientLogOutput(t)),
		)
		return core.NewQuery(nested)
	}

	t.Run("limits concurrent execs", func(ctx context.Context, t *testctx.T) {
		const maxParallelism = 2
		const execs = 4
		nested := connectEngine(t, maxParallelism)

		// Each exec reports the system uptime when it starts and ends, a clock
		// that all containers on the host share. The execs can reach the Dagger
		// API but never call it, so they count toward the limit throughout.
		type interval struct{ start, end float64 }
		intervals := make([]interval, execs)
		base := nested.Container().From(alpineImage)
		var eg errgroup.Group
		for i := range execs {
			eg.Go(func() error {
				out, err := base.
					WithEnvVariable("EXEC", strconv.Itoa(i)).
					WithExec([]string{"sh", "-c", `cut -d" " -f1 /proc/uptime; sleep 3; cut -d" " -f1 /proc/uptime`}).
					Stdout(ctx)
				if err != nil {
					return err
				}
				fields := strings.Fields(out)
				if len(fields) != 2 {
					return fmt.Errorf("exec %d: unexpected output %q", i, out)
				}
				start, err := strconv.ParseFloat(fields[0], 64)
				if err != nil {
					return err
				}
				end, err := strconv.ParseFloat(fields[1], 64)
				if err != nil {
					return err
				}
				intervals[i] = interval{start, end}
				return nil
			})
		}
		require.NoError(t, eg.Wait())

		// The most execs running at once is the most intervals that contain
		// any interval's start.
		maxRunning := 0
		for _, a := range intervals {
			running := 0
			for _, b := range intervals {
				if b.start <= a.start && a.start < b.end {
					running++
				}
			}
			maxRunning = max(maxRunning, running)
		}
		t.Logf("exec intervals: %+v", intervals)
		require.Equal(t, maxParallelism, maxRunning)
	})

	t.Run("an exec that calls the API gives up its slot", func(ctx context.Context, t *testctx.T) {
		nested := connectEngine(t, 1)

		// With a limit of 1, the inner exec can only run if the outer exec,
		// which waits for it, no longer holds the only slot.
		ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		out, err := nested.Container().From(alpineImage).
			WithExec([]string{"dagger", "query"}, core.ContainerWithExecOpts{
				Stdin: `{container{from(address:"` + alpineImage + `"){withExec(args:["echo","inner exec ran"]){stdout}}}}`,
			}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "inner exec ran")
	})
}

func (EngineSuite) TestPrometheusMetrics(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	devEngineCtr := devEngineContainer(c, func(c *core.Container) *core.Container {
		return c.
			WithEnvVariable("_EXPERIMENTAL_DAGGER_METRICS_ADDR", "0.0.0.0:9090").
			WithEnvVariable("_EXPERIMENTAL_DAGGER_METRICS_CACHE_UPDATE_INTERVAL", "3s").
			WithExposedPort(9090, core.ContainerWithExposedPortOpts{
				Protocol: core.NetworkProtocolTcp,
			})
	})
	// Hold this engine across setup and scraping, including gaps between execs.
	devEngine, err := devEngineContainerAsService(devEngineCtr).Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = devEngine.Stop(ctx, core.ServiceStopOpts{Kill: true}) })

	// Seed through the same session whose connection we measure, and keep it
	// alive throughout scraping. A separate seed session can be pruned after
	// it closes, leaving the disk-size gauge at zero indefinitely.
	token := rand.Text()
	clientSvc, err := engineClientContainer(ctx, t, c, devEngine).
		WithEnvVariable("DAGGER_SESSION_TOKEN", token).
		WithDefaultArgs([]string{"dagger", "-m", "core", "api", "listen", "--listen", "0.0.0.0:8080"}).
		WithExposedPort(8080).
		AsService(core.ContainerAsServiceOpts{DisableDaggerInDagger: true}).Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = clientSvc.Stop(ctx, core.ServiceStopOpts{Kill: true}) })

	metricsCtr := core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"apk", "add", "curl"}).
		WithServiceBinding("dev-engine", devEngine).
		WithServiceBinding("client", clientSvc)
	out, err := metricsCtr.WithExec([]string{
		"curl", "--fail", "--silent", "--show-error", "-u", token + ":",
		"-H", "content-type: application/json", "-d",
		`{"query":"{directory{withNewFile(path: \"metrics-fixture\", contents: \"cached\"){file(path: \"metrics-fixture\"){contents}}}}"}`,
		"http://client:8080/query",
	}).Stdout(ctx)
	require.NoError(t, err)
	require.JSONEq(t, `{"data":{"directory":{"withNewFile":{"file":{"contents":"cached"}}}}}`, out)

	var foundAll bool
	var lastMetrics map[string]float64
	for range 30 {
		out, err := metricsCtr.
			WithEnvVariable("CACHEBUST", rand.Text()).
			WithExec([]string{"curl", "--fail", "--silent", "--show-error", "http://dev-engine:9090/metrics"}).
			Stdout(ctx)
		if err != nil {
			t.Logf("error fetching metrics: %v", err)
			time.Sleep(1 * time.Second)
			continue
		}

		// find the lines with metrics we care about testing
		soughtMetrics := map[string]struct{}{
			"dagger_connected_clients":                    {},
			"dagger_dagql_cache_entries":                  {},
			"dagger_dagql_cache_metadata_estimated_bytes": {},
			// The terms the estimate is built from.
			"dagger_dagql_cache_metadata_results":           {},
			"dagger_dagql_cache_metadata_terms":             {},
			"dagger_dagql_cache_metadata_class_slots":       {},
			"dagger_dagql_cache_metadata_digests":           {},
			"dagger_dagql_cache_metadata_edges":             {},
			"dagger_dagql_cache_metadata_offer_owner_bytes": {},
			"dagger_dagql_cache_metadata_payload_bytes":     {},
			"dagger_dagql_cache_metadata_frame_bytes":       {},
			"dagger_dagql_cache_metadata_external_bytes":    {},
			// The parts of the external bytes.
			"dagger_dagql_cache_metadata_external_snapshot_manager_bytes": {},
			"dagger_dagql_cache_metadata_external_metadata_db_bytes":      {},
			"dagger_local_cache_total_disk_size_bytes":                    {},
			"dagger_local_cache_entries":                                  {},
		}
		foundMetrics := map[string]float64{}
		lastMetrics = foundMetrics
		for _, line := range strings.Split(out, "\n") {
			line = strings.TrimSpace(line)

			for metricName := range soughtMetrics {
				numStr, found := strings.CutPrefix(line, metricName+" ")
				if !found {
					continue
				}
				num, err := strconv.ParseFloat(strings.TrimSpace(numStr), 64)
				require.NoError(t, err)

				delete(soughtMetrics, metricName)
				foundMetrics[metricName] = num
			}

			if len(soughtMetrics) == 0 {
				break
			}
		}

		if len(soughtMetrics) != 0 {
			t.Logf("did not find all sought metrics in output: %v", soughtMetrics)
			time.Sleep(1 * time.Second)
			continue
		}

		// found everything, but validate values
		validatedAll := true
		for metricName, num := range foundMetrics {
			switch metricName {
			case "dagger_connected_clients":
				if num != 1 {
					t.Logf("expected dagger_connected_clients = 1, got %v", num)
					validatedAll = false
				}
			case "dagger_dagql_cache_entries":
				if num < 0 {
					t.Logf("expected dagger_dagql_cache_entries >= 0, got %v", num)
					validatedAll = false
				}
			case "dagger_dagql_cache_metadata_estimated_bytes",
				"dagger_dagql_cache_metadata_results",
				"dagger_dagql_cache_metadata_terms",
				"dagger_dagql_cache_metadata_class_slots",
				"dagger_dagql_cache_metadata_digests",
				"dagger_dagql_cache_metadata_edges",
				"dagger_dagql_cache_metadata_offer_owner_bytes",
				"dagger_dagql_cache_metadata_payload_bytes",
				"dagger_dagql_cache_metadata_frame_bytes",
				"dagger_dagql_cache_metadata_external_bytes",
				"dagger_dagql_cache_metadata_external_snapshot_manager_bytes",
				"dagger_dagql_cache_metadata_external_metadata_db_bytes":
				if num < 0 {
					t.Logf("expected %s >= 0, got %v", metricName, num)
					validatedAll = false
				}
			case "dagger_local_cache_total_disk_size_bytes":
				if num <= 0 {
					t.Logf("expected dagger_local_cache_total_disk_size_bytes > 0, got %v", num)
					validatedAll = false
				}
			case "dagger_local_cache_entries":
				if num <= 0 {
					t.Logf("expected dagger_local_cache_entries > 0, got %v", num)
					validatedAll = false
				}
			default:
				t.Fatalf("unexpected metric %q found in output", metricName)
			}
		}

		if validatedAll {
			foundAll = true
			break // everything found + validated, exit retry loop
		}

		// retry again in a second
		time.Sleep(1 * time.Second)
	}
	require.True(t, foundAll, "did not find all expected metrics in output after 30 attempts; last=%v", lastMetrics)
}

// TestSessionTeardownSurvivesNestedClientStartup kills the CLI while module
// calls are starting their nested SDK clients, then requires every session to
// finish teardown and the engine to keep serving. Teardown waits for every
// client scope lease without a deadline, so a registration that blocks behind
// teardown, or a lease stranded by a registration racing it, leaves a removed
// session in the lifecycle snapshot forever.
func (EngineSuite) TestSessionTeardownSurvivesNestedClientStartup(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	devEngine := devEngineContainerAsService(devEngineContainer(c,
		engineWithBkConfig(ctx, t, func(_ context.Context, _ *testctx.T, cfg bkconfig.Config) bkconfig.Config {
			cfg.GRPC.DebugAddress = "0.0.0.0:6060"
			return cfg
		}),
		func(ctr *core.Container) *core.Container {
			return ctr.WithExposedPort(6060, core.ContainerWithExposedPortOpts{
				Protocol: core.NetworkProtocolTcp,
			})
		},
	))

	// The function runs an uncached exec that outlives every kill delay below,
	// so a kill lands while the nested SDK client is starting, registering, or
	// running rather than after the call has already completed.
	workloadDir := core.NewQuery(c).Directory().
		WithNewFile("dagger.json", `{"name":"main","engineVersion":"latest","sdk":{"source":"go"}}`).
		WithNewFile("main.go", `package main

import "context"

type Main struct{}

func (m *Main) Hello(ctx context.Context, seed string) (string, error) {
	return dag.Container().
		From("`+alpineImage+`").
		WithEnvVariable("SEED", seed).
		WithExec([]string{"sh", "-c", "sleep 3; echo hi"}).
		Stdout(ctx)
}
`)

	client := engineClientContainer(ctx, t, c, devEngine).
		WithMountedDirectory("/tmp/main", workloadDir).
		WithWorkdir("/tmp/main")

	callHello := func(seed string) (string, error) {
		return client.
			WithEnvVariable("CACHEBUST", rand.Text()).
			WithExec([]string{"dagger", "call", "hello", "--seed=" + seed}).
			Stdout(ctx)
	}

	// Warm the module so the timed calls below are bounded by nested client
	// startup rather than SDK builds.
	out, err := callHello("warmup")
	require.NoError(t, err)
	require.Contains(t, out, "hi")

	// Kill the CLI at staggered points during module calls. Each kill drops
	// the main client's connections, which reaps the session while the
	// module's SDK runtime may still be starting, registering its nested
	// client, or running its exec. The exit codes are irrelevant; what
	// matters is what the engine does with the disconnects.
	_, err = client.
		WithEnvVariable("CACHEBUST", rand.Text()).
		WithExec([]string{"sh", "-c", `
i=0
for delay in 0.2 0.25 0.3 0.35 0.4 0.45 0.5 0.55 0.6 0.7 0.85 1 1.5 2.5; do
  i=$((i+1))
  dagger call hello --seed="kill-$i" >/dev/null 2>&1 &
  pid=$!
  sleep "$delay"
  kill -9 "$pid" 2>/dev/null || true
  wait "$pid" 2>/dev/null || true
done
`}).Sync(ctx)
	require.NoError(t, err)

	type lifecycleSnapshot struct {
		Runtimes int `json:"runtimes"`
		Sessions []struct {
			SessionID string `json:"session_id"`
			State     string `json:"state"`
		} `json:"sessions"`
	}
	debugCtr := core.NewQuery(c).Container().From(alpineImage).WithServiceBinding("dev-engine", devEngine)
	var lastSnapshot string
	settled := false
	for attempt := 0; attempt < 60; attempt++ {
		raw, err := debugCtr.
			WithEnvVariable("CACHEBUST", rand.Text()).
			WithExec([]string{"wget", "-qO-", "http://dev-engine:6060/debug/client-lifecycle"}).
			Stdout(ctx)
		if err != nil {
			lastSnapshot = err.Error()
			time.Sleep(time.Second)
			continue
		}
		lastSnapshot = raw
		var snapshot lifecycleSnapshot
		require.NoError(t, json.Unmarshal([]byte(raw), &snapshot))
		if len(snapshot.Sessions) == 0 && snapshot.Runtimes == 0 {
			settled = true
			break
		}
		time.Sleep(time.Second)
	}
	if !settled {
		// A stuck teardown is waiting on something; the goroutine dump says what.
		dump, err := debugCtr.
			WithEnvVariable("CACHEBUST", rand.Text()).
			WithExec([]string{"wget", "-qO-", "http://dev-engine:6060/debug/pprof/goroutine?debug=2"}).
			Stdout(ctx)
		if err != nil {
			dump = err.Error()
		}
		t.Logf("engine goroutines while teardown is stuck:\n%s", dump)
	}
	require.True(t, settled, "sessions did not finish teardown after client disconnects: %s", lastSnapshot)

	// The engine must still serve a fresh session afterwards.
	out, err = callHello("final")
	require.NoError(t, err)
	require.Contains(t, out, "hi")
}

func (EngineSuite) TestDagqlCacheEntriesNoLeak(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	devEngine := devEngineContainerAsService(devEngineContainer(c, func(c *core.Container) *core.Container {
		return c.
			WithEnvVariable("_EXPERIMENTAL_DAGGER_METRICS_ADDR", "0.0.0.0:9090").
			WithEnvVariable("_EXPERIMENTAL_DAGGER_METRICS_CACHE_UPDATE_INTERVAL", "1s").
			WithExposedPort(9090, core.ContainerWithExposedPortOpts{
				Protocol: core.NetworkProtocolTcp,
			})
	}))

	metricsCtr := core.NewQuery(c).Container().From(alpineImage).
		WithServiceBinding("dev-engine", devEngine).
		WithExec([]string{"apk", "add", "curl"})

	getMetrics := func() (map[string]float64, error) {
		out, err := metricsCtr.
			WithEnvVariable("CACHEBUST", rand.Text()).
			WithExec([]string{"sh", "-c", "curl -s http://dev-engine:9090/metrics"}).
			Stdout(ctx)
		if err != nil {
			return nil, err
		}

		sought := map[string]struct{}{
			"dagger_connected_clients":   {},
			"dagger_dagql_cache_entries": {},
		}
		found := map[string]float64{}
		for _, line := range strings.Split(out, "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			for metricName := range sought {
				numStr, ok := strings.CutPrefix(line, metricName+" ")
				if !ok {
					continue
				}
				num, err := strconv.ParseFloat(strings.TrimSpace(numStr), 64)
				if err != nil {
					return nil, fmt.Errorf("parse metric %s=%q: %w", metricName, numStr, err)
				}
				found[metricName] = num
				delete(sought, metricName)
				break
			}
			if len(sought) == 0 {
				break
			}
		}
		if len(sought) > 0 {
			return nil, fmt.Errorf("missing metrics: %v", sought)
		}
		return found, nil
	}

	// Write the workload's Go module, its Python dependency and the dep
	// wiring directly with the Go API so the WithExec measures only repeated
	// schema loads via dagger api functions.
	workloadDir := core.NewQuery(c).Directory().
		WithNewFile("dagger.json", `{"name":"main","engineVersion":"latest","sdk":{"source":"go"},"dependencies":[{"name":"dep","source":"./dep"}]}`).
		WithNewFile("main.go", `package main

type Main struct{}

func (m *Main) Hello() string { return "hi" }
`).
		WithNewFile("dep/dagger.json", `{"name":"dep","engineVersion":"latest","sdk":{"source":"python"}}`).
		WithNewFile("dep/pyproject.toml", `[project]
name = "dep"
version = "0.0.0"
requires-python = ">=3.14"
dependencies = ["dagger-io"]

[build-system]
requires = ["uv_build>=0.8.4,<0.9.0"]
build-backend = "uv_build"
`).
		WithNewFile("dep/src/dep/__init__.py", `import dagger

@dagger.object_type
class Dep:
    @dagger.function
    def hello(self) -> str:
        return "hi"
`)

	runWorkload := func() error {
		_, err := engineClientContainer(ctx, t, c, devEngine).
			WithMountedDirectory("/tmp/main", workloadDir).
			WithWorkdir("/tmp/main").
			WithExec([]string{"sh", "-ec", `
set -eu
# Load module + dependency schema a few times to exercise cache lifecycle.
for i in $(seq 1 4); do
  dagger api functions >/dev/null
done
			`}, core.ContainerWithExecOpts{DisableDaggerInDagger: true}).Sync(ctx)
		return err
	}

	require.NoError(t, runWorkload())

	var (
		baselineReady bool
		baselineDagql float64
	)
	for attempt := 1; attempt <= 24; attempt++ {
		metrics, err := getMetrics()
		if err != nil {
			t.Logf("warmup attempt %d: failed to fetch metrics: %v", attempt, err)
			time.Sleep(500 * time.Millisecond)
			continue
		}
		if metrics["dagger_connected_clients"] == 0 {
			baselineDagql = metrics["dagger_dagql_cache_entries"]
			baselineReady = true
			break
		}
		t.Logf(
			"warmup attempt %d: waiting for connected clients to drain (connected=%v dagql_cache=%v)",
			attempt,
			metrics["dagger_connected_clients"],
			metrics["dagger_dagql_cache_entries"],
		)
		time.Sleep(500 * time.Millisecond)
	}
	require.True(t, baselineReady, "failed to capture warmed dagql cache baseline")

	require.NoError(t, runWorkload())

	var (
		settled    bool
		lastClient float64
		lastDagql  float64
	)
	for attempt := 1; attempt <= 24; attempt++ {
		metrics, err := getMetrics()
		if err != nil {
			t.Logf("attempt %d: failed to fetch metrics: %v", attempt, err)
			time.Sleep(500 * time.Millisecond)
			continue
		}
		lastClient = metrics["dagger_connected_clients"]
		lastDagql = metrics["dagger_dagql_cache_entries"]
		if lastClient == 0 && lastDagql == baselineDagql {
			settled = true
			break
		}
		t.Logf(
			"attempt %d: waiting for metrics to settle (connected=%v dagql_cache=%v baseline=%v)",
			attempt,
			lastClient,
			lastDagql,
			baselineDagql,
		)
		time.Sleep(500 * time.Millisecond)
	}

	require.Truef(
		t,
		settled,
		"dagql cache entries did not return to warmed baseline after clients closed (connected_clients=%v dagql_cache_entries=%v baseline=%v)",
		lastClient,
		lastDagql,
		baselineDagql,
	)
}

func (EngineSuite) TestClientMetadataReuse(ctx context.Context, t *testctx.T) {
	c1 := connect(ctx, t)
	c2 := connect(ctx, t)

	rando := rand.Text()

	base1, err := core.NewQuery(c1).Container().
		From(alpineImage).
		WithEnvVariable("CACHEBUSTER", rando).
		Sync(ctx)
	require.NoError(t, err)
	base2, err := core.NewQuery(c2).Container().
		From(alpineImage).
		WithEnvVariable("CACHEBUSTER", rando).
		Sync(ctx)
	require.NoError(t, err)

	var eg errgroup.Group

	// Run the same exec in both clients, but cancel the first one
	// in the middle and close the client right away. The second exec
	// should still successfully finish the exec.

	var err1 error
	eg.Go(func() error {
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		_, err1 = base1.
			WithExec([]string{"sh", "-c", "sleep 30; echo hello"}).
			Stdout(ctx)
		if err1 == nil {
			return fmt.Errorf("expected first exec to be canceled")
		}
		return c1.Close()
	})

	var out2 string
	eg.Go(func() error {
		time.Sleep(10 * time.Second)
		var err error
		out2, err = base2.
			WithExec([]string{"sh", "-c", "sleep 30; echo hello"}).
			Stdout(ctx)
		return err
	})

	require.NoError(t, eg.Wait())
	require.Equal(t, "hello\n", out2)
}
