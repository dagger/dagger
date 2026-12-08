//go:test:include ../../sdk/go
//go:test:include ../../sdk/python
//go:test:include ../../sdk/typescript
package mac_test

import (
	"context"
	_ "embed"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
)

const (
	dockerVersion         = "28.5.1"
	dockerPort            = 2375
	commandTimeoutSeconds = 3600
)

//go:embed testdata/in-workspace.sh
var workspaceLauncher string

func TestMain(m *testing.M) {
	code := m.Run()
	if err := dagger.Close(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = 1
	}
	os.Exit(code)
}

func TestGoProvision(t *testing.T) {
	t.Parallel()
	s := newMacSuite(t, "go")
	goSDK := s.dag.HTTP("https://dl.google.com/go/go1.27.0.darwin-arm64.tar.gz").
		Extract(core.FileExtractOpts{StripComponents: 1})
	binary := s.workspace(s.source, s.dag.Directory().WithDirectory("go", goSDK)).
		WithExec([]string{"/bin/sh", "in-workspace.sh", "--clear-staging", "go", "test", "-c", "-o", "../go-provision.test", "."},
			core.MacContainerWithExecOpts{DisableDaggerInDagger: true, TimeoutSeconds: commandTimeoutSeconds}).
		File("go-provision.test")
	runtime := s.workspace(s.dag.Directory().WithFile("go-provision.test", binary), s.dag.Directory())
	out := s.test(runtime, "./go-provision.test", "-test.v", "-test.run=^TestProvision$")
	require.Contains(t, out, "--- PASS: TestProvision (", "the Go client must run its provisioning test")
}

func TestPythonProvision(t *testing.T) {
	t.Parallel()
	s := newMacSuite(t, "python")
	uv := s.dag.HTTP("https://github.com/astral-sh/uv/releases/download/0.10.3/uv-aarch64-apple-darwin.tar.gz").
		Extract(core.FileExtractOpts{StripComponents: 1, Include: []string{"uv"}}).
		File("uv")
	mac := s.workspace(s.source, s.dag.Directory().WithFile("bin/uv", uv)).
		WithExec([]string{"/bin/sh", "in-workspace.sh", "uv", "sync", "--locked"},
			core.MacContainerWithExecOpts{DisableDaggerInDagger: true, TimeoutSeconds: commandTimeoutSeconds})
	out := s.test(mac, "uv", "run", "--no-sync", "pytest", "-v", "-x", "-m", "provision")
	require.Regexp(t, `(?m)::test_download_bin(?:\[[^\]]+\])? PASSED\b`, out, "the Python client must run its provisioning test")
}

func TestNodeProvision(t *testing.T) {
	t.Parallel()
	s := newMacSuite(t, "typescript")
	s.test(s.yarnWorkspace(), "yarn", "test:node", "--fail-zero", "--forbid-pending", "-g", "Automatic Provisioned CLI Binary")
}

func TestBunProvision(t *testing.T) {
	t.Parallel()
	s := newMacSuite(t, "typescript")
	bun := s.dag.HTTP("https://github.com/oven-sh/bun/releases/download/bun-v1.3.0/bun-darwin-aarch64.zip").
		Extract(core.FileExtractOpts{StripComponents: 1, Include: []string{"bun"}}).
		File("bun")
	mac := s.yarnWorkspace().WithFile(".client-tools/bin/bun", bun)
	s.test(mac, "yarn", "test:bun", "--fail-zero", "--forbid-pending", "-g", "Automatic Provisioned CLI Binary")
}

type macSuite struct {
	t      *testing.T
	ctx    context.Context
	dag    *core.Query
	source *core.Directory
}

func newMacSuite(t *testing.T, sdk string) macSuite {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 75*time.Minute)
	t.Cleanup(cancel)
	// Share a provider session so all four workspaces can use one VM.
	client, err := dagger.Default(context.WithoutCancel(ctx))
	require.NoError(t, err, "connect with a Mac-capable Dagger CLI and engine")
	dag := core.NewQuery(client)
	source := dag.CurrentWorkspace().Directory("/sdk/"+sdk, core.WorkspaceDirectoryOpts{
		Exclude: []string{"**/.venv", "**/node_modules", "**/dist", "**/__pycache__", "**/.pytest_cache"},
	})
	return macSuite{t: t, ctx: ctx, dag: dag, source: source}
}

func (s macSuite) workspace(source, tools *core.Directory) *core.MacContainer {
	return s.dag.Mac(core.MacOpts{Arch: "arm64", MacOSVersion: "15"}).
		WithDirectory("src", source).
		WithDirectory(".client-tools", tools).
		WithFile("in-workspace.sh", s.dag.File("in-workspace.sh", workspaceLauncher))
}

func (s macSuite) yarnWorkspace() *core.MacContainer {
	node := s.dag.HTTP("https://nodejs.org/dist/v22.22.0/node-v22.22.0-darwin-arm64.tar.xz").
		Extract(core.FileExtractOpts{StripComponents: 1})
	yarn := s.dag.HTTP("https://registry.npmjs.org/yarn/-/yarn-1.22.22.tgz").
		Extract(core.FileExtractOpts{StripComponents: 1})
	tools := s.dag.Directory().WithDirectory("node", node).WithDirectory("yarn", yarn)

	manifests := s.dag.Directory().WithFile("package.json", s.source.File("package.json")).
		WithFile("yarn.lock", s.source.File("yarn.lock"))
	deps := s.workspace(manifests, tools).
		WithExec([]string{"/bin/sh", "in-workspace.sh", "yarn", "install", "--frozen-lockfile"},
			core.MacContainerWithExecOpts{DisableDaggerInDagger: true, TimeoutSeconds: commandTimeoutSeconds}).
		Directory("src/node_modules")
	return s.workspace(s.source.WithDirectory("node_modules", deps), tools)
}

var sharedDocker struct {
	sync.Once
	image *preloadedEngine
	err   error
}

func (s macSuite) test(mac *core.MacContainer, args ...string) string {
	t := s.t
	t.Helper()
	version, base, image := os.Getenv("DAGGER_TEST_MAC_VERSION"), os.Getenv("DAGGER_TEST_MAC_RELEASE_BASE"), os.Getenv("DAGGER_TEST_MAC_ENGINE_IMAGE")
	if version == "" {
		version = "head"
	}
	if base == "" {
		base = "https://dl.dagger.io/dagger"
	}
	if image == "" {
		tag := version
		if tag == "head" {
			tag = "main"
		}
		image = "registry.dagger.io/engine:" + tag
	}
	releasePath := "/main/" + version
	if tag, ok := strings.CutPrefix(version, "v"); ok {
		releasePath = "/releases/" + tag
	}
	artifacts := strings.TrimRight(base, "/") + releasePath

	// The Linux image and the Mac workspace are independent prerequisites.
	group, prepCtx := errgroup.WithContext(s.ctx)
	group.Go(func() error {
		sharedDocker.Do(func() {
			var service *core.Service
			if host := os.Getenv("DAGGER_TEST_MAC_DOCKER_HOST"); host != "" {
				service = s.dag.Host().Service([]core.PortForward{{Frontend: dockerPort, Backend: dockerPort}}, core.HostServiceOpts{Host: host})
			} else {
				service = s.dag.CurrentWorkspace().Resolve("dag://e2e-mac/disposableDocker").Service()
			}
			sharedDocker.image, sharedDocker.err = preloadEngine(s.ctx, s.dag, service, image)
		})
		return sharedDocker.err
	})
	group.Go(func() error {
		_, err := mac.Sync().ID(prepCtx)
		return err
	})
	require.NoError(t, group.Wait(), "prepare the Mac workspace and engine image")
	runnerHost := sharedDocker.image.runnerHost(t, s.ctx)
	dockerBinary := s.dag.HTTP("https://download.docker.com/mac/static/stable/aarch64/docker-" + dockerVersion + ".tgz").
		Extract(core.FileExtractOpts{StripComponents: 1, Include: []string{"docker"}}).
		File("docker")
	out, err := mac.WithFile(".client-tools/bin/docker", dockerBinary).
		WithServiceBinding("docker", sharedDocker.image.service).
		WithServiceEndpointVariable("DOCKER_HOST", "docker", dockerPort, core.MacContainerWithServiceEndpointVariableOpts{Scheme: "tcp"}).
		WithEnvVariable("_INTERNAL_DAGGER_TEST_CLI_URL", artifacts+"/dagger_"+version+"_darwin_arm64.tar.gz").
		WithEnvVariable("_INTERNAL_DAGGER_TEST_CLI_CHECKSUMS_URL", artifacts+"/checksums.txt").
		WithEnvVariable("DAGGER_LEAVE_OLD_ENGINE", "true").
		WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", runnerHost).
		WithExec(append([]string{"/bin/sh", "in-workspace.sh", "--clear-staging"}, args...),
			core.MacContainerWithExecOpts{DisableDaggerInDagger: true, TimeoutSeconds: commandTimeoutSeconds, NoCache: true}).
		Stdout(s.ctx)
	require.NoError(t, err, "run the macOS client provisioning test")
	return out
}
