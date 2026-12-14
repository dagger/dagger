// Toolchain to develop the Dagger Python SDK
package main

import (
	"context"
	_ "embed"
	"fmt"
	"runtime"
	"strings"

	"dagger.io/dagger/core"

	"dagger/python-client-dev/internal/dagger"
	"dagger/python-client-dev/internal/dagger/clients/dockerd"
	enginedev "dagger/python-client-dev/internal/dagger/clients/engine-dev"
	engineschema "dagger/python-client-dev/internal/dagger/clients/engine-schema"
	pythonsdk "dagger/python-client-dev/internal/dagger/clients/python-sdk"
	"dagger/python-client-dev/internal/dagger/clients/wolfi"
)

// A toolchain to develop the Dagger Python SDK
type PythonClientDev struct {
	// Python container to develop Python SDK, without a Dagger engine
	BaseContainer *dagger.Container // +private
	Workspace     *dagger.Directory
	SourcePath    string
	// Supported Python versions
	SupportedVersions []string

	// Credentials to install on clients of the dev engine
	ClientDockerConfig *dagger.Secret // +private
}

func New(
	// A workspace containing the SDK source code and other relevant files
	// +defaultPath="/"
	// +ignore=[
	//   "*",
	//   "!sdk/python/*.toml",
	//   "!sdk/python/*.lock",
	//   "!sdk/python/*/*.toml",
	//   "!sdk/python/*/*.lock",
	//   "!sdk/python/.python-version",
	//   "!sdk/python/dev/src/**/*.py",
	//   "!sdk/python/docs/**/*.py",
	//   "!sdk/python/docs/**/*.rst",
	//   "!sdk/python/runtime/images",
	//   "!sdk/python/src/**/*.py", "!sdk/python/src/**/*.pyi",
	//   "!sdk/python/src/**/py.typed",
	//   "!sdk/python/tests/**/*.py",
	//   "!sdk/python/codegen/**/*.py",
	//   "!sdk/python/README.md",
	//   "!sdk/python/LICENSE"
	// ]
	workspaceDir *dagger.Directory,

	// +default="sdk/python"
	sourcePath string,
	// A docker config file with credentials to install on clients.
	// +optional
	clientDockerConfig *dagger.Secret,
) *PythonClientDev {
	return &PythonClientDev{
		BaseContainer: pythonBase(workspaceDir).
			WithDirectory("/src/sdk/python", workspaceDir.Directory(sourcePath)).
			WithWorkdir("/src/sdk/python").
			WithExec(uv("sync")),
		Workspace:          workspaceDir,
		SourcePath:         sourcePath,
		SupportedVersions:  supportedVersions,
		ClientDockerConfig: clientDockerConfig,
	}
}

// A container with uv, as the workspace's SDK pins it, and no SDK yet.
func pythonBase(workspace *dagger.Directory) *dagger.Container {
	return wolfi.New().
		Container(wolfi.WolfiContainerOpts{Packages: []string{"libgcc", "libstdc++"}}).
		WithEnvVariable("PYTHONUNBUFFERED", "1").
		WithEnvVariable(
			"PATH",
			"/root/.local/bin:/usr/local/bin:$PATH",
			dagger.ContainerWithEnvVariableOpts{Expand: true}).
		With(toolsCache("uv", "ruff", "mypy")).
		With(uvTool(workspace))
}

// The checks and generators that run a dev engine built from the workspace.
// They are on an object of their own, so that only they are different checks
// after the engine changes.
func (t PythonClientDev) Engine(
	// Workspace the dev engine is built from
	ws *dagger.Workspace,
) *EngineChecks {
	return &EngineChecks{SDK: &t, Dev: t.devEngine(ws), APISchema: engineschema.New(ws)}
}

func (t PythonClientDev) devEngine(ws *dagger.Workspace) *enginedev.EngineDev {
	return enginedev.New(ws, enginedev.EngineDevOpts{
		ClientDockerConfig: t.ClientDockerConfig,
	})
}

// Python container to develop Python SDK, with a client of a dev engine
// built from the workspace
func (t PythonClientDev) DevContainer(
	// Workspace the dev engine is built from
	ws *dagger.Workspace,
) *dagger.Container {
	return installClient(t.devEngine(ws), t.BaseContainer)
}

// installClient binds the dev engine to the given container, and installs its
// CLI.
func installClient(dev *enginedev.EngineDev, ctr *dagger.Container) *dagger.Container {
	return dev.InstallClient(enginedev.EngineDevInstallClientOpts{Client: ctr})
}

var supportedVersions = []string{"3.14", "3.13", "3.12", "3.11", "3.10"}

// The lint of the documentation's Python snippets, on an object of its own that
// holds only what that lint reads, so that an SDK change isn't a different
// check.
func (t PythonClientDev) DocsSnippets(
	// The workspace the snippets are in. The object holds of it the snippets,
	// ruff's configurations, and what installs the ruff that the SDK's lock
	// pins.
	ws *dagger.Workspace,
) *DocsSnippets {
	return &DocsSnippets{Workspace: ws.Directory("/", dagger.WorkspaceDirectoryOpts{
		Include: []string{
			"docs/current_docs/**/*.py",
			"docs/current_docs/**/.ruff.toml",
			".ruff.toml",
			"sdk/python/ruff.toml",
			"sdk/python/pyproject.toml",
			"sdk/python/uv.lock",
			"sdk/python/.python-version",
			"sdk/python/codegen/pyproject.toml",
			"sdk/python/runtime/images/uv/**",
		},
	})}
}

// The Python snippets in the documentation
type DocsSnippets struct {
	Workspace *dagger.Directory // +private
}

// Lint the Python snippets in the documentation
// +check
func (t DocsSnippets) Lint(ctx context.Context) error {
	// The files keep their places in the tree, for the extend rules in
	// .ruff.toml. ruff comes with the development dependencies; neither the SDK
	// nor its codegen is installed, as the lint runs no Python of theirs.
	_, err := pythonBase(t.Workspace).
		WithDirectory("/src", t.Workspace).
		WithWorkdir("/src/sdk/python").
		WithExec(uv("sync", "--no-install-workspace")).
		WithExec(uv("run", "--no-sync", "ruff", "check", "../../docs")).
		WithExec(uv("run", "--no-sync", "ruff", "format", "--check", "--diff", "../../docs")).
		Sync(ctx)
	return err
}

// +check
// Check for linting errors
func (t PythonClientDev) Lint(
	ctx context.Context,
	// List of files or directories to check
	// +default=[]
	paths []string,
) error {
	_, err := t.lint(paths).Sync(ctx)
	return err
}

func (t PythonClientDev) lint(paths []string) *dagger.Container {
	return t.BaseContainer.
		WithExec(append(uvRun("ruff", "check"), paths...)).
		WithExec(append(uvRun("ruff", "format", "--check", "--diff"), paths...))
}

// Run the type checker (mypy)
// FIXME: this is not included as an automated check. Should it?
func (t PythonClientDev) Typecheck(
	ctx context.Context,
	// Workspace the dev engine is built from
	ws *dagger.Workspace,
) error {
	_, err := t.DevContainer(ws).
		WithExec(uvRun("mypy", ".")).
		Sync(ctx)
	return err
}

// Test suite for python 3.10
func (t PythonClientDev) Python310(
	// Workspace the dev engine is built from
	ws *dagger.Workspace,
) *TestForPythonVersion {
	return t.testFor(ws, "3.10")
}

// Test suite for python 3.11
func (t PythonClientDev) Python311(
	// Workspace the dev engine is built from
	ws *dagger.Workspace,
) *TestForPythonVersion {
	return t.testFor(ws, "3.11")
}

// Test suite for python 3.12
func (t PythonClientDev) Python312(
	// Workspace the dev engine is built from
	ws *dagger.Workspace,
) *TestForPythonVersion {
	return t.testFor(ws, "3.12")
}

// Test suite for python 3.13
func (t PythonClientDev) Python313(
	// Workspace the dev engine is built from
	ws *dagger.Workspace,
) *TestForPythonVersion {
	return t.testFor(ws, "3.13")
}

// Test suite for python 3.14
func (t PythonClientDev) Python314(
	// Workspace the dev engine is built from
	ws *dagger.Workspace,
) *TestForPythonVersion {
	return t.testFor(ws, "3.14")
}

func (t PythonClientDev) testFor(ws *dagger.Workspace, version string) *TestForPythonVersion {
	return &TestForPythonVersion{
		BaseContainer: t.BaseContainer,
		Dev:           t.devEngine(ws),
		Version:       version,
	}
}

// Release the Python SDK
func (t PythonClientDev) Release(
	ctx context.Context,
	// Workspace the dev engine that generates the libraries is built from
	ws *dagger.Workspace,

	// Git tag to release from
	sourceTag string,

	// +optional
	dryRun bool,

	// +optional
	pypiRepo string,

	// +optional
	pypiURL string,

	// +optional
	pypiToken *dagger.Secret,

	// +optional
	pypiClientsCoreToken *dagger.Secret,
) error {
	version := strings.TrimPrefix(sourceTag, "sdk/python/")

	if dryRun {
		return t.Engine(ws).ReleaseDryRun(ctx)
	}
	url := pypiURL
	if url == "" && pypiRepo == "test" {
		url = "https://test.pypi.org/legacy/"
	}
	_, err := t.Publish(ws, pypiToken, pypiClientsCoreToken, strings.TrimPrefix(version, "v"), url).Sync(ctx)
	return err
}

// Build the dagger-io distribution from sdk/python, for local use. Releases
// publish Libraries instead.
func (t PythonClientDev) Build(
	// The version for the distribution package
	// +default="0.0.0"
	version string,
) *dagger.Container {
	return t.BaseContainer.
		WithoutDirectory("dist").
		WithExec(uv("version", version)).
		WithExec(uv("build"))
}

// The distributions a release publishes, built by dagger/python-sdk:
// dagger-io, the SDK library, and dagger-clients-core, the core client
// generated from this workspace's API
func (t PythonClientDev) Libraries(
	// Workspace the dev engine that generates the libraries is built from
	ws *dagger.Workspace,
	// The version for the distribution packages, without a leading "v"
	version string,
) *dagger.Directory {
	return t.Engine(ws).libraries(version)
}

// Libraries' sdists need uv 0.13 or later to read them. The uv 0.10 of
// sdk/python's runtime fails on them with "malformed pax extension", so
// Publish uploads with this uv instead.
const librariesUvImage = "ghcr.io/astral-sh/uv:0.13.9@sha256:d3b601f0c7b118bc1753febf7c41cc80981df678445e0254284eecf84db79a7d"

// Publish Libraries to PyPI
func (t PythonClientDev) Publish(
	// Workspace the dev engine that generates the libraries is built from
	ws *dagger.Workspace,
	// The token for the dagger-io upload
	token *dagger.Secret,
	// The token for the dagger-clients-core upload
	clientsCoreToken *dagger.Secret,
	// The version for the distribution package to publish
	// +default="0.0.0"
	version string,
	// The URL of the upload endpoint (empty means PyPI)
	// +optional
	url string,
) *dagger.Container {
	ctr := t.BaseContainer.
		WithFile("/usr/local/bin/uv", core.NewContainer().From(librariesUvImage).File("/uv")).
		WithMountedDirectory("dist", t.Libraries(ws, version)).
		WithSecretVariable("PYPI_TOKEN", token).
		WithSecretVariable("PYPI_CLIENTS_CORE_TOKEN", clientsCoreToken)
	if url != "" {
		ctr = ctr.WithEnvVariable("UV_PUBLISH_URL", url)
	}
	// One exec, so that a missing token fails it before either upload. CI passes
	// a secret that doesn't exist as an empty token.
	return ctr.WithExec([]string{"sh", "-ec", `
: "${PYPI_TOKEN:?}" "${PYPI_CLIENTS_CORE_TOKEN:?}"
UV_PUBLISH_TOKEN="$PYPI_TOKEN" uv publish dist/dagger_io-*
UV_PUBLISH_TOKEN="$PYPI_CLIENTS_CORE_TOKEN" uv publish dist/dagger_clients_core-*
`})
}

// Test the publishing of the Python SDK client library to TestPyPI
func (t PythonClientDev) TestPublish(
	// Workspace the dev engine that generates the libraries is built from
	ws *dagger.Workspace,
	// TestPyPI token for dagger-io
	token *dagger.Secret,
	// TestPyPI token for dagger-clients-core
	clientsCoreToken *dagger.Secret,
	// The version for the distribution package to publish
	// +default="0.0.0"
	version string,
) *dagger.Container {
	return t.Publish(ws, token, clientsCoreToken, version, "https://test.pypi.org/legacy/")
}

// Preview the reference documentation
func (t PythonClientDev) Docs(
	// Workspace the dev engine is built from
	ws *dagger.Workspace,
) *Docs {
	return &Docs{
		Container: t.DevContainer(ws),
	}
}

func (t PythonClientDev) Provision(
	ctx context.Context,
	// Workspace the dev engine is built from
	ws *dagger.Workspace,
	// Dagger binary to use for test
	cliBin *dagger.File,
	// _EXPERIMENTAL_DAGGER_RUNNER_HOST value
	// +optional
	runnerHost string,
) (*dagger.Container, error) {
	archiveName := fmt.Sprintf("dagger_v0.x.y_%s_%s.tar.gz", runtime.GOOS, runtime.GOARCH)
	checksumsName := "checksums.txt"

	httpServer := t.DevContainer(ws).
		WithMountedFile("/src/dagger", cliBin).
		WithWorkdir("/work").
		WithExec([]string{"tar", "cvzf", archiveName, "-C", "/src", "dagger"}).
		WithExec(
			[]string{"sha256sum", archiveName},
			dagger.ContainerWithExecOpts{RedirectStdout: checksumsName}).
		WithExec([]string{"python", "-m", "http.server"}).
		WithExposedPort(8000).
		AsService()

	httpServerURL, err := httpServer.Endpoint(ctx, dagger.ServiceEndpointOpts{Scheme: "http"})
	if err != nil {
		return nil, err
	}
	archiveURL := fmt.Sprintf("%s/%s", httpServerURL, archiveName)
	checksumsURL := fmt.Sprintf("%s/%s", archiveURL, checksumsName)

	dockerVersion := "24.0.7"

	ctr := dockerd.New().Attach(
		t.DevContainer(ws).WithMountedFile(
			"/opt/docker.tgz",
			core.HTTP(fmt.Sprintf("https://download.docker.com/linux/static/stable/%s/docker-%s.tgz", runtime.GOARCH, dockerVersion)),
			dagger.ContainerWithMountedFileOpts{Owner: "root"}).
			WithExec([]string{
				"tar",
				"xzvf",
				"/opt/docker.tgz",
				"--strip-components=1",
				"-C",
				"/usr/local/bin",
				"docker/docker",
			}),
		dockerd.DockerdAttachOpts{DockerVersion: dockerVersion})

	if runnerHost != "" {
		ctr = ctr.WithEnvVariable(
			"_EXPERIMENTAL_DAGGER_RUNNER_HOST",
			runnerHost)
	}

	return ctr.
			WithServiceBinding("http_server", httpServer).
			WithEnvVariable("_INTERNAL_DAGGER_TEST_CLI_URL", archiveURL).
			WithEnvVariable("_INTERNAL_DAGGER_TEST_CLI_CHECKSUMS_URL", checksumsURL).
			WithExec(
				[]string{"env", "-u", "DAGGER_SESSION_PORT", "-u", "DAGGER_SESSION_TOKEN", "pytest", "-m", "provision"},
				dagger.ContainerWithExecOpts{InsecureRootCapabilities: true}),
		nil
}

// The Python SDK's checks and generators that run a dev engine
type EngineChecks struct {
	SDK *PythonClientDev // +private
	// The dev engine built from the workspace
	Dev *enginedev.EngineDev // +private
	// The API schema of the workspace's engine source
	APISchema *engineschema.EngineSchema // +private
}

// Regenerate the core Python client library
// +generate
func (t EngineChecks) ClientLibrary(_ context.Context) (*dagger.Changeset, error) {
	// Generating the client needs no engine: the introspection JSON is computed
	// without one.
	ctr := t.SDK.BaseContainer

	// We don't control the input source, it's defined in wrapped native module
	srcMountPath := "/src"
	src := ctr.Directory(srcMountPath)
	// FIXME: workaround for Directory.changes() bug
	src = core.NewDirectory().WithDirectory("", src)
	genFile := ctr.
		WithMountedFile("/schema.json", t.APISchema.IntrospectionJSON()).
		WithWorkdir("codegen").
		WithExec(uvRun(
			"python", "-m", "codegen", "generate", "-i", "/schema.json", "-o", "gen.py",
		)).
		WithExec(uvRun(
			"ruff", "check", "--fix-only", "gen.py",
		)).
		WithExec(uvRun(
			"ruff", "format", "gen.py",
		)).
		File("gen.py")
	genRelPath := "src/dagger/client/gen.py"
	formattedGenFile := ctr.
		WithFile(genRelPath, genFile).
		WithExec(uvRun(
			"ruff", "check", "--fix-only", genRelPath,
		)).
		WithExec(uvRun(
			"ruff", "format", genRelPath,
		)).
		File(genRelPath)
	return changes(
		src,
		src.WithFile("sdk/python/"+genRelPath, formattedGenFile),
		[]string{
			"sdk/python/.uv_cache",
			"sdk/python/.venv",
			"sdk/python/__pycache__",
			"sdk/python/uv.lock",
			"sdk/python/**/__pycache__",
		},
	), nil
}

// Test the publishing process
// +check
func (t EngineChecks) ReleaseDryRun(ctx context.Context) error {
	return pythonsdk.New().Libraries().Check(ctx, t.libraries("0.0.0"))
}

// Libraries, with the core client that Dev's engine describes.
func (t EngineChecks) libraries(version string) *dagger.Directory {
	return pythonsdk.New().Libraries().Dist(version, t.APISchema.IntrospectionJSON())
}
