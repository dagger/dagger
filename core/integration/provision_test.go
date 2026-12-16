package core

// These tests cover starting Dagger engines through image-based runners. They
// verify Docker, nerdctl, and Podman drivers, selected engine images, runner
// config, CA certificates, and garbage collection of provisioned engines.
//
// See also:
// - engine_test.go: engine lifecycle behavior after provisioning.

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"dagger.io/dagger/core"

	"dagger.io/dagger"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"golang.org/x/mod/semver"
)

type ProvisionSuite struct{}

func TestProvision(t *testing.T) {
	testctx.New(t, Middleware()...).RunTests(ProvisionSuite{})
}

var driverTestCases = []struct {
	name      string
	driver    string
	provision func(ctx context.Context, t *testctx.T, dag *dagger.Client, opts containerSetupOpts) *core.Container
}{
	{
		name:      "docker",
		driver:    "image+docker",
		provision: dockerSetup,
	},
	{
		name:      "nerdctl",
		driver:    "image+nerdctl",
		provision: nerdctlSetup,
	},
	{
		name:      "podman",
		driver:    "image+podman",
		provision: podmanSetup,
	},
}

func (ProvisionSuite) TestImageDriver(ctx context.Context, t *testctx.T) {
	for _, tc := range driverTestCases {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			t.Run("default image", func(ctx context.Context, t *testctx.T) {
				c := connect(ctx, t)
				dockerc := tc.provision(ctx, t, c, containerSetupOpts{name: t.Name()})
				dockerc = dockerc.WithMountedFile("/bin/dagger", daggerCliFile(t, c))
				// HACK: pre-load the image tag the CLI defaults to (since the
				// original might not actually have been pushed to the registry)
				dockerc, err := doLoadEngine(ctx, c, dockerc, tc.name, defaultCLIEngineImage(ctx, t, dockerc))
				require.NoError(t, err)

				detected := detectEngineVersion(ctx, t, dockerc)
				require.True(t, semver.IsValid(detected), "invalid version %q", detected)
			})

			t.Run("specified image", func(ctx context.Context, t *testctx.T) {
				c := connect(ctx, t)
				version := "v0.16.1"
				dockerc := tc.provision(ctx, t, c, containerSetupOpts{name: t.Name()}).
					WithMountedFile("/bin/dagger", daggerCliFile(t, c))
				dockerc, engineRef, err := loadKernelCompatEngine(ctx, c, dockerc, tc.name, version)
				require.NoError(t, err)
				dockerc = dockerc.WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", tc.driver+"://"+engineRef)
				require.Equal(t, version, detectEngineVersion(ctx, t, dockerc))
			})

			t.Run("current image", func(ctx context.Context, t *testctx.T) {
				c := connect(ctx, t)
				dockerc := tc.provision(ctx, t, c, containerSetupOpts{name: t.Name()})
				dockerc = dockerc.WithMountedFile("/bin/dagger", daggerCliFile(t, c))
				dockerc, err := doLoadEngine(ctx, c, dockerc, tc.name, "registry.dagger.io/engine:dev")
				require.NoError(t, err)
				dockerc = dockerc.
					WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", tc.driver+"://registry.dagger.io/engine:dev")

				// the engine self-reports commit provenance as build metadata;
				// the test binary's engine.Version carries none, so compare
				// with the metadata stripped
				detected := detectEngineVersion(ctx, t, dockerc)
				require.Equal(t, engine.Version, strings.TrimSuffix(detected, semver.Build(detected)))
			})
		})
	}
}

func (ProvisionSuite) TestImageDriverConfig(ctx context.Context, t *testctx.T) {
	for _, tc := range driverTestCases {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			c := connect(ctx, t)

			configContents := `{"gc":{"reservedSpace": 1000, "maxUsedSpace": 2000, "minFreeSpace": 3000}}`
			middleware := func(ctr *core.Container) *core.Container {
				// this mounts the file into both the client+server containers
				return ctr.WithNewFile("/root/.config/dagger/engine.json", configContents)
			}

			dockerc := tc.provision(ctx, t, c, containerSetupOpts{name: t.Name(), middleware: middleware})
			dockerc, err := doLoadEngine(ctx, c, dockerc, tc.name, "registry.dagger.io/engine:dev")
			require.NoError(t, err)
			dockerc = dockerc.
				WithMountedFile("/bin/dagger", daggerCliFile(t, c)).
				WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", tc.driver+"://registry.dagger.io/engine:dev")

			// check that the config was used by the engine
			out, err := dockerc.WithExec([]string{"dagger", "query", "-M"}, core.ContainerWithExecOpts{Stdin: "{engine{localCache{reservedSpace,maxUsedSpace,minFreeSpace}}}", InsecureRootCapabilities: true, DisableDaggerInDagger: true}).Stdout(ctx)
			require.NoError(t, err)
			require.JSONEq(t, `{"engine": {"localCache": {"reservedSpace": 1000, "maxUsedSpace": 2000, "minFreeSpace": 3000}}}`, out)

			// also, just for good measure, check that the file was propagated to the right place
			ctrid, err := dockerc.WithExec([]string{tc.name, "ps", "-n1", "--format={{.ID}}"}).Stdout(ctx)
			require.NoError(t, err)
			ctrid = strings.TrimSpace(ctrid)
			require.NotEmpty(t, ctrid)
			result, err := dockerc.WithExec([]string{tc.name, "exec", ctrid, "cat", "/etc/dagger/engine.json"}).Stdout(ctx)
			require.NoError(t, err)
			require.JSONEq(t, configContents, result)
		})
	}
}

func (ProvisionSuite) TestImageDriverCACerts(ctx context.Context, t *testctx.T) {
	// tests that custom CA certs are properly propagated to the engine container when provisioned
	for _, tc := range driverTestCases {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			c := connect(ctx, t)

			fakeCACert := `-----BEGIN CERTIFICATE-----
FAKE CERTIFICATE DATA
-----END CERTIFICATE-----`

			middleware := func(ctr *core.Container) *core.Container {
				// this mounts the file into both the client+server containers
				return ctr.WithNewFile("/root/.config/dagger/ca-certificates/fake-ca.crt", fakeCACert)
			}

			dockerc := tc.provision(ctx, t, c, containerSetupOpts{name: t.Name(), middleware: middleware})
			dockerc, err := doLoadEngine(ctx, c, dockerc, tc.name, "registry.dagger.io/engine:dev")
			require.NoError(t, err)
			dockerc = dockerc.
				WithMountedFile("/bin/dagger", daggerCliFile(t, c)).
				WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", tc.driver+"://registry.dagger.io/engine:dev")

			// check that the ca-cert was used by the engine
			out, err := dockerc.WithExec([]string{"dagger", "query", "-M"}, core.ContainerWithExecOpts{Stdin: `
				query {
					container {
						from(address: "alpine:latest") {
							standalone: withExec(args: ["cat", "/usr/local/share/ca-certificates/fake-ca.crt"]) {
								stdout
							}
							bundle: withExec(args: ["cat", "/etc/ssl/certs/ca-certificates.crt"]) {
								stdout
							}
						}
					}
				}
			`, InsecureRootCapabilities: true, DisableDaggerInDagger: true}).Stdout(ctx)
			require.NoError(t, err)
			require.Contains(t, gjson.Get(out, "container.from.standalone.stdout").String(), fakeCACert)
			require.Contains(t, gjson.Get(out, "container.from.bundle.stdout").String(), fakeCACert)
		})
	}
}

func (ProvisionSuite) TestImageDriverGarbageCollectEngines(ctx context.Context, t *testctx.T) {
	dockerPs := func(ctx context.Context, t *testctx.T, dockerc *core.Container, cli string) []string {
		out, err := dockerc.
			WithEnvVariable("CACHEBUSTER", rand.Text()).
			WithExec([]string{cli, "ps", "-q"}).
			Stdout(ctx)
		require.NoError(t, err)
		out = strings.TrimSpace(out)
		if out == "" {
			return []string{}
		}
		return strings.Split(out, "\n")
	}

	for _, tc := range driverTestCases {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			t.Run("cleanup", func(ctx context.Context, t *testctx.T) {
				c := connect(ctx, t)
				dockerc := tc.provision(ctx, t, c, containerSetupOpts{name: t.Name()})
				dockerc = dockerc.WithMountedFile("/bin/dagger", daggerCliFile(t, c))

				require.Len(t, dockerPs(ctx, t, dockerc, tc.name), 0)

				version := "v0.16.1"
				dockerc, engineRef, err := loadKernelCompatEngine(ctx, c, dockerc, tc.name, version)
				require.NoError(t, err)
				first := dockerc.WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", tc.driver+"://"+engineRef)
				require.Equal(t, version, detectEngineVersion(ctx, t, first))

				require.Len(t, dockerPs(ctx, t, dockerc, tc.name), 1)

				version = "v0.16.0"
				dockerc, engineRef, err = loadKernelCompatEngine(ctx, c, dockerc, tc.name, version)
				require.NoError(t, err)
				second := dockerc.WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", tc.driver+"://"+engineRef)
				require.Equal(t, version, detectEngineVersion(ctx, t, second))

				require.Len(t, dockerPs(ctx, t, dockerc, tc.name), 1)
			})

			t.Run("no cleanup", func(ctx context.Context, t *testctx.T) {
				if tc.name == "podman" {
					// this is weiiird, nested podman uses host networking everywhere
					t.Skip("nested podman doesn't support multiple running containers")
				}

				c := connect(ctx, t)
				dockerc := tc.provision(ctx, t, c, containerSetupOpts{name: t.Name()})
				dockerc = dockerc.WithMountedFile("/bin/dagger", daggerCliFile(t, c))
				dockerc = dockerc.WithEnvVariable("DAGGER_LEAVE_OLD_ENGINE", "true")

				require.Len(t, dockerPs(ctx, t, dockerc, tc.name), 0)

				version := "v0.16.1"
				dockerc, engineRef, err := loadKernelCompatEngine(ctx, c, dockerc, tc.name, version)
				require.NoError(t, err)
				first := dockerc.WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", tc.driver+"://"+engineRef)
				require.Equal(t, version, detectEngineVersion(ctx, t, first))

				require.Len(t, dockerPs(ctx, t, dockerc, tc.name), 1)

				version = "v0.16.0"
				dockerc, engineRef, err = loadKernelCompatEngine(ctx, c, dockerc, tc.name, version)
				require.NoError(t, err)
				second := dockerc.WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", tc.driver+"://"+engineRef)
				require.Equal(t, version, detectEngineVersion(ctx, t, second))

				require.Len(t, dockerPs(ctx, t, dockerc, tc.name), 2)
			})
		})
	}
}

func defaultCLIEngineImage(ctx context.Context, t *testctx.T, ctr *core.Container) string {
	out, err := ctr.WithExec([]string{"dagger", "version"}).Stdout(ctx)
	require.NoError(t, err)
	match := regexp.MustCompile(`runner-host:\s+\S+?://([^?\s]+)`).FindStringSubmatch(out)
	require.NotEmptyf(t, match, "no runner-host in dagger version output: %s", out)
	return match[1]
}

func detectEngineVersion(ctx context.Context, t *testctx.T, ctr *core.Container) string {
	out, err := ctr.
		// NOTE: we don't use any interesting functionality, so disable this check
		WithEnvVariable("_EXPERIMENTAL_DAGGER_MIN_VERSION", "v0.0.0").
		WithExec([]string{"dagger", "query", "-M"}, core.ContainerWithExecOpts{Stdin: "{version}", InsecureRootCapabilities: true, DisableDaggerInDagger: true}).
		Stdout(ctx)
	require.NoError(t, err)

	var data struct {
		Version string
	}
	err = json.Unmarshal([]byte(out), &data)
	require.NoError(t, err)

	return data.Version
}

type containerSetupOpts struct {
	name    string
	version string

	middleware func(*core.Container) *core.Container
}

// dockerHubMirror is the mirror that the test engine and the dev engines the
// tests start pull Docker Hub images through (registry."docker.io" in
// .dagger/modules/engine-tests/container.go, and engine.json in
// .dagger/modules/engine-dev/config.go). The daemons that dockerSetup and
// nerdctlSetup start pull images themselves. Without the mirror those pulls
// go to Docker Hub, which can answer them with HTTP 429. When the mirror
// fails, they go on to Docker Hub.
const dockerHubMirror = "mirror.gcr.io"

// nerdctlDockerHubHosts is the containerd hosts file that makes nerdctl pull
// from Docker Hub through dockerHubMirror. nerdctl reads
// /etc/containerd/certs.d/<registry>/hosts.toml by default.
const nerdctlDockerHubHosts = `server = "https://registry-1.docker.io"

[host."https://` + dockerHubMirror + `"]
  capabilities = ["pull", "resolve"]
`

const dockerdKernelCompatEntrypoint = `#!/bin/sh
set -eu

# docker:20.10-dind and docker:23.0-dind default to legacy xtables.
if [ "${1:-}" = "dockerd" ] && [ ! -e /proc/net/ip_tables_names ] && [ -e /sbin/xtables-nft-multi ]; then
	for name in iptables iptables-save iptables-restore ip6tables ip6tables-save ip6tables-restore; do
		ln -sf xtables-nft-multi "/sbin/$name"
	done
fi

# Their dind script also enables the cgroup v2 controllers with one write, and
# exits 4 ("sed: write error") when it fails, as it does while any process is
# still in the root cgroup. Newer dind retries; retry here too, so that dind's
# write finds the controllers already enabled, which the kernel accepts.
if [ "${1:-}" = "dockerd" ] && [ -f /sys/fs/cgroup/cgroup.controllers ]; then
	mkdir -p /sys/fs/cgroup/init
	tries=0
	until {
		xargs -rn1 < /sys/fs/cgroup/cgroup.procs > /sys/fs/cgroup/init/cgroup.procs || :
		sed -e 's/ / +/g' -e 's/^/+/' < /sys/fs/cgroup/cgroup.controllers > /sys/fs/cgroup/cgroup.subtree_control
	}; do
		for pid in $(cat /sys/fs/cgroup/cgroup.procs); do
			echo "still in the root cgroup: $pid $(tr '\0' ' ' < "/proc/$pid/cmdline" 2>/dev/null)" >&2
		done
		tries=$((tries + 1))
		if [ "$tries" -ge 50 ]; then
			echo "could not enable the cgroup controllers" >&2
			exit 1
		fi
		sleep 0.1
	done
fi

exec /usr/local/bin/dockerd-entrypoint.sh "$@"
`

const engineKernelCompatEntrypoint = `#!/bin/sh
set -eu

# Older engine images write a CNI bridge config without ipMasqBackend. On kernels
# without legacy xtables, force the same nft backend that current engines detect.
if [ ! -e /proc/net/ip_tables_names ] && [ -e /sbin/xtables-nft-multi ]; then
	for name in iptables iptables-save iptables-restore ip6tables ip6tables-save ip6tables-restore; do
		ln -sf xtables-nft-multi "/sbin/$name"
		ln -sf /sbin/xtables-nft-multi "/usr/sbin/$name"
	done

	cat >/etc/dagger/dagger-nft-cni.conflist <<'EOF'
{
  "cniVersion": "0.4.0",
  "name": "dagger",
  "plugins": [
    {
      "type": "bridge",
      "bridge": "dagger0",
      "isDefaultGateway": true,
      "ipMasq": true,
      "ipMasqBackend": "nftables",
      "hairpinMode": true,
      "ipam": {
        "type": "host-local",
        "ranges": [
          [
            {
              "subnet": "10.87.0.0/16"
            }
          ]
        ]
      }
    },
    {
      "type": "firewall"
    },
    {
      "type": "dnsname",
      "domainName": "dagger.local",
      "pidfile": "/var/run/containers/cni/dnsname/dagger/pidfile",
      "hosts": "/var/run/containers/cni/dnsname/dagger/addnhosts",
      "lockfile": "/var/run/containers/cni/dnsname/dagger/lock",
      "capabilities": {
        "aliases": true
      }
    }
  ]
}
EOF

	cat >/etc/dagger/engine.toml <<'EOF'
[worker.oci]
  cniConfigPath = "/etc/dagger/dagger-nft-cni.conflist"
  cniBinaryPath = "/opt/cni/bin"
  cniPoolSize = 16
EOF
fi

exec /usr/local/bin/dagger-entrypoint.sh "$@"
`

func dockerSetup(ctx context.Context, t *testctx.T, dag *dagger.Client, opts containerSetupOpts) *core.Container {
	middleware := opts.middleware
	if middleware == nil {
		middleware = func(ctr *core.Container) *core.Container {
			return ctr
		}
	}

	dockerdTag := "dind"
	dockercTag := "cli"
	if opts.version != "" {
		dockerdTag = opts.version + "-" + dockerdTag
		dockercTag = opts.version + "-" + dockercTag
	}

	port := 4000
	dockerd := core.NewQuery(dag).Container().From("docker:"+dockerdTag).
		WithNewFile("/usr/local/bin/dagger-dockerd-entrypoint.sh", dockerdKernelCompatEntrypoint, core.ContainerWithNewFileOpts{
			Permissions: 0o755,
		}).
		With(middleware).
		WithMountedCache("/var/lib/docker", core.NewQuery(dag).CacheVolume(opts.name+"-"+opts.version+"-docker-lib"), core.ContainerWithMountedCacheOpts{
			Sharing: core.CacheSharingModePrivate,
		}).
		WithExposedPort(port).
		AsService(
			core.ContainerAsServiceOpts{
				Args: []string{
					"/usr/local/bin/dagger-dockerd-entrypoint.sh",
					"dockerd",
					"--host=tcp://0.0.0.0:" + strconv.Itoa(port),
					"--tls=false",
					"--registry-mirror=https://" + dockerHubMirror,
				},
				InsecureRootCapabilities: true,
			},
		)
	dockerd, err := dockerd.Start(ctx)
	require.NoError(t, err)
	dockerHost, err := serviceEndpointURL(ctx, dockerd, 0, "tcp")
	require.NoError(t, err)

	dockerc := core.NewQuery(dag).Container().From("docker:"+dockercTag).
		With(middleware).
		With(mountDockerConfig(dag)).
		WithServiceBinding("docker", dockerd).
		WithEnvVariable("DOCKER_HOST", dockerHost).
		WithEnvVariable("CACHEBUSTER", rand.Text()).
		WithWorkdir("/work")

	t.Cleanup(func() {
		_, err := dockerc.WithExec([]string{"sh", "-c", "docker rm -f $(docker ps -aq); docker system prune --force --all --volumes; true"}).Sync(ctx)
		require.NoError(t, err)

		_, err = dockerd.Stop(ctx)
		require.NoError(t, err)
	})

	return dockerc
}

func podmanSetup(ctx context.Context, t *testctx.T, dag *dagger.Client, opts containerSetupOpts) *core.Container {
	middleware := opts.middleware
	if middleware == nil {
		middleware = func(ctr *core.Container) *core.Container {
			return ctr
		}
	}

	port := 4000
	base := core.NewQuery(dag).Container().
		From("quay.io/podman/stable:" + cmp.Or(opts.version, "latest")).
		With(middleware)
	podman := base.
		WithMountedCache("/var/lib/containers", core.NewQuery(dag).CacheVolume(opts.name+"-"+opts.version+"-podman-lib"), core.ContainerWithMountedCacheOpts{
			Sharing: core.CacheSharingModePrivate,
		}).
		WithExposedPort(port).
		AsService(
			core.ContainerAsServiceOpts{
				Args:                     []string{"podman", "system", "service", fmt.Sprintf("tcp://0.0.0.0:%d", port), "--time=0"},
				InsecureRootCapabilities: true,
			},
		)
	podman, err := podman.Start(ctx)
	require.NoError(t, err)
	podmanHost, err := serviceEndpointURL(ctx, podman, 0, "tcp")
	require.NoError(t, err)

	dockerc := base.
		With(mountDockerConfig(dag)).
		WithServiceBinding("podman", podman).
		WithEnvVariable("CONTAINER_HOST", podmanHost).
		WithEnvVariable("CACHEBUSTER", rand.Text()).
		WithWorkdir("/work")

	t.Cleanup(func() {
		_, err := dockerc.WithExec([]string{"sh", "-c", "podman rm -f $(podman ps -aq); podman system prune --force --all --volumes; true"}).Sync(ctx)
		require.NoError(t, err)

		_, err = podman.Stop(ctx)
		require.NoError(t, err)
	})

	return dockerc
}

func nerdctlSetup(ctx context.Context, t *testctx.T, dag *dagger.Client, opts containerSetupOpts) *core.Container {
	repo := core.NewQuery(dag).Git("https://github.com/containerd/nerdctl.git")
	var ref *core.GitRef
	if opts.version == "" {
		ref = repo.Tag("v2.1.2")
	} else {
		ref = repo.Tag(opts.version)
	}

	// build nerdctl from scratch (annoying, but there *is no upstream package*)
	base := withRetryingGoProxy(ctx, t, ref.Tree(), "AS build-base\n").
		DockerBuild().
		WithMountedCache("/run/containerd", core.NewQuery(dag).CacheVolume(opts.name+"-run-containerd")).
		WithMountedCache("/var/lib/containerd", core.NewQuery(dag).CacheVolume(opts.name+"-containerd")).
		WithMountedCache("/var/lib/buildkit", core.NewQuery(dag).CacheVolume(opts.name+"-buildkit")).
		WithMountedCache("/var/lib/containerd-stargz-grpc", core.NewQuery(dag).CacheVolume(opts.name+"-containerd-stargz-grpc")).
		WithMountedCache("/var/lib/nerdctl", core.NewQuery(dag).CacheVolume(opts.name+"-nerdctl")).
		WithNewFile("/etc/containerd/certs.d/docker.io/hosts.toml", nerdctlDockerHubHosts).
		WithEnvVariable("CACHEBUST", rand.Text()) // use a new service every test run
	if opts.middleware != nil {
		base = base.With(opts.middleware)
	}

	svc := base.AsService(core.ContainerAsServiceOpts{
		Args:                     []string{"containerd"},
		InsecureRootCapabilities: true,
	})
	svc, err := svc.Start(ctx)
	require.NoError(t, err)

	ctr := base.WithServiceBinding("containerd", svc)

	// try stat'ing /run/containerd/containerd.sock every 1 second, up to 30s. That's what we connect to so
	// can't rely on network health checks atm
	_, err = ctr.
		WithEnvVariable("CACHEBUSTER", rand.Text()).
		WithExec([]string{
			"sh", "-c", `
			for i in $(seq 1 30); do
				if stat /run/containerd/containerd.sock; then
					exit 0
				else
					sleep 1
				fi
			done
			exit 1
			`,
		}).
		Sync(ctx)
	require.NoError(t, err)

	t.Cleanup(func() {
		opts := core.ContainerWithExecOpts{Expect: core.ReturnTypeAny, InsecureRootCapabilities: true}
		_, err := ctr.
			WithEnvVariable("CACHEBUSTER", rand.Text()).
			WithExec([]string{"sh", "-c", "nerdctl rm -f $(nerdctl ps -aq)"}, opts).
			WithExec([]string{"sh", "-c", "ctr image rm $(ctr image ls -q)"}, opts).
			WithExec([]string{"sh", "-c", "ctr content rm $(ctr content ls -q)"}, opts).
			Sync(ctx)
		require.NoError(t, err)

		_, err = svc.Stop(ctx)
		require.NoError(t, err)
	})

	return ctr
}

// proxy.golang.org sometimes resets a module zip download mid-stream
// ("stream error: ... INTERNAL_ERROR"). With Go's default GOPROXY
// ("https://proxy.golang.org,direct") only a 404 or 410 falls through to the
// next entry, so that fails the build. "|" falls through on any error: retry
// the proxy once, then fetch from the origin.
const retryingGoProxy = "https://proxy.golang.org|https://proxy.golang.org|direct"

// withRetryingGoProxy sets retryingGoProxy in the Go build stage of an
// upstream Dockerfile, right after the line ending in stageSuffix.
func withRetryingGoProxy(ctx context.Context, t *testctx.T, dir *core.Directory, stageSuffix string) *core.Directory {
	dockerfile, err := dir.File("Dockerfile").Contents(ctx)
	require.NoError(t, err)
	require.Contains(t, dockerfile, stageSuffix)
	dockerfile = strings.Replace(dockerfile, stageSuffix, stageSuffix+"ENV GOPROXY="+retryingGoProxy+"\n", 1)
	return dir.WithNewFile("Dockerfile", dockerfile)
}

func dockerLoadEngine(ctx context.Context, dag *dagger.Client, ctr *core.Container, engineTag string) (*core.Container, error) {
	return doLoadEngine(ctx, dag, ctr, "docker", engineTag)
}

func nerdctlLoadEngine(ctx context.Context, dag *dagger.Client, ctr *core.Container, engineTag string) (*core.Container, error) {
	return doLoadEngine(ctx, dag, ctr, "nerdctl", engineTag)
}

func doLoadEngine(ctx context.Context, dag *dagger.Client, ctr *core.Container, cli string, engineTag string) (*core.Container, error) {
	var tarPath string
	if v, ok := os.LookupEnv("_DAGGER_TESTS_ENGINE_TAR"); ok {
		tarPath = v
	} else {
		tarPath = "./bin/engine.tar"
	}
	return loadEngineTar(ctx, ctr, cli, engineTag, core.NewQuery(dag).Host().File(tarPath))
}

func loadKernelCompatEngine(ctx context.Context, dag *dagger.Client, ctr *core.Container, cli string, version string) (*core.Container, string, error) {
	engineTag := "registry.dagger.io/engine:" + version
	compatTag := engineTag + "-kernel-compat"
	engineTar := core.NewQuery(dag).Container().
		From(engineTag).
		WithNewFile("/usr/local/bin/dagger-engine-kernel-compat-entrypoint.sh", engineKernelCompatEntrypoint, core.ContainerWithNewFileOpts{
			Permissions: 0o755,
		}).
		WithEntrypoint([]string{"/usr/local/bin/dagger-engine-kernel-compat-entrypoint.sh"}).
		AsTarball(core.ContainerAsTarballOpts{
			ForcedCompression: core.ImageLayerCompressionGzip,
			MediaTypes:        core.ImageMediaTypesDocker,
		})

	ctr, err := loadEngineTar(ctx, ctr, cli, compatTag, engineTar)
	if err != nil {
		return nil, "", err
	}
	return ctr, compatTag, nil
}

func loadEngineTar(ctx context.Context, ctr *core.Container, cli string, engineTag string, engineTar *core.File) (*core.Container, error) {
	out, err := ctr.
		WithMountedFile("engine.tar", engineTar).
		WithEnvVariable("CACHEBUSTER", rand.Text()).
		WithExec([]string{cli, "image", "load", "-i", "engine.tar"}).
		Stdout(ctx)
	if err != nil {
		return nil, err
	}
	result := regexp.MustCompile("sha256:([0-9a-f]+)").FindStringSubmatch(out)
	if len(result) == 0 {
		return nil, fmt.Errorf("unexpected output from docker load: %s", out)
	}
	imageID := result[1]
	_, err = ctr.WithExec([]string{cli, "tag", imageID, engineTag}).Sync(ctx)
	if err != nil {
		return nil, err
	}

	return ctr, nil
}

// mountDockerConfig is a helper for mounting the host's docker config if it exists
func mountDockerConfig(dag *dagger.Client) core.WithContainerFunc {
	return func(ctr *core.Container) *core.Container {
		home, err := os.UserHomeDir()
		if err != nil {
			return ctr
		}
		content, err := os.ReadFile(filepath.Join(home, ".docker/config.json"))
		if err != nil {
			return ctr
		}

		return ctr.WithMountedSecret(
			"/root/.docker/config.json", core.NewQuery(dag).SetSecret("docker-config-"+rand.Text(), string(content)),
		)
	}
}
