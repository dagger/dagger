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
	"testing"
	"time"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/querybuilder"
	"github.com/stretchr/testify/require"
)

const (
	dockerModule  = "dagger.io/docker@9fbde5dd4c8cdb7077d9cd945a93dea21a064b34"
	dockerVersion = "28.5.1"
	dockerPort    = 2375
)

//go:embed testdata/provision.sh
var provisionScript string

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
	testProvisioning(t, "go", "go", goTools)
}

func TestPythonProvision(t *testing.T) {
	t.Parallel()
	testProvisioning(t, "python", "python", pythonTools)
}

func TestNodeProvision(t *testing.T) {
	t.Parallel()
	testProvisioning(t, "node", "typescript", nodeTools)
}

func TestBunProvision(t *testing.T) {
	t.Parallel()
	testProvisioning(t, "bun", "typescript", bunTools)
}

func testProvisioning(t *testing.T, suite, sdk string, tools func(*core.Query) *core.Directory) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 75*time.Minute)
	defer cancel()
	// Share a provider session so the four workspaces can use the same VM.
	client, err := dagger.Default(context.WithoutCancel(ctx))
	require.NoError(t, err, "connect with a Mac-capable Dagger CLI and engine")

	dag := core.NewQuery(client)
	source := dag.CurrentWorkspace().Directory("/sdk/"+sdk, core.WorkspaceDirectoryOpts{
		Exclude: []string{"**/.venv", "**/node_modules", "**/dist", "**/__pycache__", "**/.pytest_cache"},
	})
	input := dag.Directory().
		WithDirectory("src", source).
		WithDirectory(".client-tools", tools(dag).WithFile("bin/docker", dockerCLI(dag))).
		WithFile("provision.sh", dag.File("provision.sh", provisionScript))
	var engine *core.Service
	if host := os.Getenv("DAGGER_TEST_MAC_DOCKER_HOST"); host != "" {
		engine = dag.Host().Service([]core.PortForward{{
			Frontend: dockerPort,
			Backend:  dockerPort,
		}}, core.HostServiceOpts{Host: host})
	}

	out, err := provisionOnMac(ctx, client, suite, input, engine)
	require.NoError(t, err, "test %s client provisioning on macOS", suite)
	out = strings.TrimSpace(out)
	require.Equal(t, suite+" client provisioning passed on arm64", out)
	t.Log(out)
}

func provisionOnMac(ctx context.Context, client *dagger.Client, suite string, input *core.Directory, engine *core.Service) (string, error) {
	if engine == nil {
		var err error
		engine, err = defaultDockerService(ctx, client)
		if err != nil {
			return "", fmt.Errorf("load the official Docker service: %w", err)
		}
		engine = engine.WithHostname("mac-" + suite + "-docker")
	}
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

	// The dogfood SDK predates MacContainer. Reuse its core bindings for
	// arguments and use the query builder for the Mac selections.
	var output string
	err := querybuilder.Query().Client(client.GraphQLClient()).
		Select("mac").Arg("arch", "arm64").Arg("macOSVersion", "15").
		Select("withDirectory").Arg("path", ".").Arg("directory", input).
		Select("withServiceBinding").Arg("alias", "docker").Arg("service", engine).
		Select("withServiceEndpointVariable").
		Arg("name", "DOCKER_HOST").Arg("alias", "docker").Arg("port", dockerPort).Arg("scheme", "tcp").
		Select("withEnvVariable").Arg("name", "_INTERNAL_DAGGER_TEST_CLI_URL").
		Arg("value", artifacts+"/dagger_"+version+"_darwin_arm64.tar.gz").
		Select("withEnvVariable").Arg("name", "_INTERNAL_DAGGER_TEST_CLI_CHECKSUMS_URL").
		Arg("value", artifacts+"/checksums.txt").
		Select("withEnvVariable").Arg("name", "_EXPERIMENTAL_DAGGER_RUNNER_HOST").Arg("value", "docker-image://"+image).
		Select("withExec").Arg("args", []string{"/bin/bash", "provision.sh", suite}).
		Arg("noCache", true).Arg("timeoutSeconds", 3600).
		Arg("discardMachineChanges", true).Arg("discardContainerChanges", true).
		Arg("disableDaggerInDagger", true).
		Select("stdout").Bind(&output).Execute(ctx)
	return output, err
}

func defaultDockerService(ctx context.Context, client *dagger.Client) (*core.Service, error) {
	var id core.ID
	err := querybuilder.Query().Client(dagger.ModuleGraphQLClient(client, dockerModule, "")).
		Select("docker").
		Select("engine").Arg("version", dockerVersion).Arg("persist", false).
		Select("id").Bind(&id).Execute(ctx)
	if err != nil {
		return nil, err
	}
	return core.Ref[*core.Service](core.NewQuery(client), id), nil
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

func bunTools(dag *core.Query) *core.Directory {
	bun := dag.HTTP("https://github.com/oven-sh/bun/releases/download/bun-v1.3.0/bun-darwin-aarch64.zip").
		Extract(core.FileExtractOpts{StripComponents: 1, Include: []string{"bun"}}).
		File("bun")
	return nodeTools(dag).WithFile("bin/bun", bun)
}

func dockerCLI(dag *core.Query) *core.File {
	return dag.HTTP("https://download.docker.com/mac/static/stable/aarch64/docker-" + dockerVersion + ".tgz").
		Extract(core.FileExtractOpts{StripComponents: 1, Include: []string{"docker"}}).
		File("docker")
}
