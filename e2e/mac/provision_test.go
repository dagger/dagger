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
	"github.com/dagger/querybuilder"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
)

const (
	dockerModule  = "dagger.io/docker@9fbde5dd4c8cdb7077d9cd945a93dea21a064b34"
	dockerVersion = "28.5.1"
	dockerPort    = 2375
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
	mac := s.workspace(s.source, goTools(s.dag))
	mac = macCommand(mac, true, "go", "test", "-c", "-o", "../go-provision.test", ".")
	binary := new(core.File).WithGraphQLQuery(mac.Select("file").Arg("path", "go-provision.test"))
	runtime := s.workspace(s.dag.Directory().WithFile("go-provision.test", binary), s.dag.Directory())
	out := s.test(runtime, "./go-provision.test", "-test.v", "-test.run=^TestProvision$")
	require.Contains(t, out, "--- PASS: TestProvision (", "the Go client must run its provisioning test")
}

func TestPythonProvision(t *testing.T) {
	t.Parallel()
	s := newMacSuite(t, "python")
	mac := s.workspace(s.source, pythonTools(s.dag))
	mac = macCommand(mac, true, "uv", "sync", "--locked")
	out := s.test(mac, "uv", "run", "--no-sync", "pytest", "-v", "-x", "-m", "provision")
	require.Regexp(t, `(?m)::test_download_bin(?:\[[^\]]+\])? PASSED\b`, out, "the Python client must run its provisioning test")
}

func TestNodeProvision(t *testing.T) {
	t.Parallel()
	s := newMacSuite(t, "typescript")
	mac := s.yarnWorkspace()
	s.test(mac, "yarn", "test:node", "--fail-zero", "--forbid-pending", "-g", "Automatic Provisioned CLI Binary")
}

func TestBunProvision(t *testing.T) {
	t.Parallel()
	s := newMacSuite(t, "typescript")
	mac := s.yarnWorkspace().
		Select("withFile").Arg("path", ".client-tools/bin/bun").Arg("file", bunCLI(s.dag))
	s.test(mac, "yarn", "test:bun", "--fail-zero", "--forbid-pending", "-g", "Automatic Provisioned CLI Binary")
}

type macSuite struct {
	t      *testing.T
	ctx    context.Context
	client *dagger.Client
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
	return macSuite{t: t, ctx: ctx, client: client, dag: dag, source: source}
}

// The dogfood SDK predates MacContainer. Use its core types for inputs and
// the query builder for the Mac selections.
func (s macSuite) workspace(source, tools *core.Directory) *querybuilder.Selection {
	return querybuilder.Query().Client(s.client.GraphQLClient()).
		Select("mac").Arg("arch", "arm64").Arg("macOSVersion", "15").
		Select("withDirectory").Arg("path", "src").Arg("directory", source).
		Select("withDirectory").Arg("path", ".client-tools").Arg("directory", tools).
		Select("withFile").Arg("path", "in-workspace.sh").Arg("file", s.dag.File("in-workspace.sh", workspaceLauncher))
}

func (s macSuite) yarnWorkspace() *querybuilder.Selection {
	manifests := s.dag.Directory().WithFile("package.json", s.source.File("package.json")).
		WithFile("yarn.lock", s.source.File("yarn.lock"))
	mac := macCommand(s.workspace(manifests, nodeTools(s.dag)), true, "yarn", "install", "--frozen-lockfile")
	deps := new(core.Directory).WithGraphQLQuery(mac.Select("directory").Arg("path", "src/node_modules"))
	return s.workspace(s.source.WithDirectory("node_modules", deps), nodeTools(s.dag))
}

// Preparation saves workspace files. The release test always runs and discards its edits.
func macCommand(mac *querybuilder.Selection, saveWorkspace bool, args ...string) *querybuilder.Selection {
	return mac.Select("withExec").Arg("args", append([]string{"/bin/sh", "in-workspace.sh"}, args...)).
		Arg("discardMachineChanges", true).Arg("discardContainerChanges", !saveWorkspace).
		Arg("disableDaggerInDagger", true).Arg("noCache", !saveWorkspace).Arg("timeoutSeconds", 3600)
}

var sharedDocker struct {
	sync.Once
	service *core.Service
	image   *preloadedEngine
	err     error
}

func (s macSuite) test(mac *querybuilder.Selection, args ...string) string {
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
			sharedDocker.service, sharedDocker.err = dockerService(s.ctx, s.client, s.dag)
			if sharedDocker.err == nil {
				sharedDocker.image, sharedDocker.err = preloadEngine(s.ctx, s.dag, sharedDocker.service, image)
			}
		})
		return sharedDocker.err
	})
	group.Go(func() error {
		var id core.ID
		return mac.Select("sync").Select("id").Bind(&id).Execute(prepCtx)
	})
	require.NoError(t, group.Wait(), "prepare the Mac workspace and engine image")
	runnerHost, verify := prepareEngine(t, s.ctx, sharedDocker.image)
	mac = mac.Select("withFile").Arg("path", ".client-tools/bin/docker").Arg("file", dockerCLI(s.dag)).
		Select("withServiceBinding").Arg("alias", "docker").Arg("service", sharedDocker.service).
		Select("withServiceEndpointVariable").Arg("name", "DOCKER_HOST").Arg("alias", "docker").Arg("port", dockerPort).Arg("scheme", "tcp").
		Select("withEnvVariable").Arg("name", "_INTERNAL_DAGGER_TEST_CLI_URL").Arg("value", artifacts+"/dagger_"+version+"_darwin_arm64.tar.gz").
		Select("withEnvVariable").Arg("name", "_INTERNAL_DAGGER_TEST_CLI_CHECKSUMS_URL").Arg("value", artifacts+"/checksums.txt").
		Select("withEnvVariable").Arg("name", "DAGGER_LEAVE_OLD_ENGINE").Arg("value", "true").
		Select("withEnvVariable").Arg("name", "_EXPERIMENTAL_DAGGER_RUNNER_HOST").Arg("value", runnerHost)
	var out string
	err := macCommand(mac, false, args...).Select("stdout").Bind(&out).Execute(s.ctx)
	require.NoError(t, err, "run the macOS client provisioning test")
	verify()
	return out
}

func dockerService(ctx context.Context, client *dagger.Client, dag *core.Query) (*core.Service, error) {
	if host := os.Getenv("DAGGER_TEST_MAC_DOCKER_HOST"); host != "" {
		return dag.Host().Service([]core.PortForward{{Frontend: dockerPort, Backend: dockerPort}}, core.HostServiceOpts{Host: host}), nil
	}
	var id core.ID
	err := querybuilder.Query().Client(dagger.ModuleGraphQLClient(client, dockerModule, "")).
		Select("docker").Select("engine").Arg("version", dockerVersion).Arg("persist", false).
		Select("id").Bind(&id).Execute(ctx)
	if err != nil {
		return nil, fmt.Errorf("load the official Docker service: %w", err)
	}
	return core.Ref[*core.Service](dag, id), nil
}

func goTools(dag *core.Query) *core.Directory {
	archive := dag.HTTP("https://dl.google.com/go/go1.27.0.darwin-arm64.tar.gz")
	return dag.Directory().WithDirectory("go", archive.Extract(core.FileExtractOpts{StripComponents: 1}))
}

func pythonTools(dag *core.Query) *core.Directory {
	uv := dag.HTTP("https://github.com/astral-sh/uv/releases/download/0.10.3/uv-aarch64-apple-darwin.tar.gz").
		Extract(core.FileExtractOpts{StripComponents: 1, Include: []string{"uv"}}).
		File("uv")
	return dag.Directory().WithFile("bin/uv", uv)
}

func nodeTools(dag *core.Query) *core.Directory {
	node := dag.HTTP("https://nodejs.org/dist/v22.22.0/node-v22.22.0-darwin-arm64.tar.xz").
		Extract(core.FileExtractOpts{StripComponents: 1})
	yarn := dag.HTTP("https://registry.npmjs.org/yarn/-/yarn-1.22.22.tgz").
		Extract(core.FileExtractOpts{StripComponents: 1})
	return dag.Directory().WithDirectory("node", node).WithDirectory("yarn", yarn)
}

func bunCLI(dag *core.Query) *core.File {
	return dag.HTTP("https://github.com/oven-sh/bun/releases/download/bun-v1.3.0/bun-darwin-aarch64.zip").
		Extract(core.FileExtractOpts{StripComponents: 1, Include: []string{"bun"}}).
		File("bun")
}

func dockerCLI(dag *core.Query) *core.File {
	return dag.HTTP("https://download.docker.com/mac/static/stable/aarch64/docker-" + dockerVersion + ".tgz").
		Extract(core.FileExtractOpts{StripComponents: 1, Include: []string{"docker"}}).
		File("docker")
}
