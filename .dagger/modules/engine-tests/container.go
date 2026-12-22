package main

import (
	"context"
	"crypto/rand"
	"path"

	"dagger.io/dagger/core"

	"dagger/engine-tests/internal/dagger"
	clidev "dagger/engine-tests/internal/dagger/clients/cli-dev"
	enginedev "dagger/engine-tests/internal/dagger/clients/engine-dev"
	golang "dagger/engine-tests/internal/dagger/clients/go"
)

// Where the test container has the source, a package's test binary, the
// runner the test binaries run under, and the downloads of the source's Go
// modules (goModuleDownloads).
const (
	testSourcePath            = "/app"
	testBinaryPath            = "/dagger-tests/pkg.test"
	otelgotestPath            = "/usr/local/bin/otelgotest"
	testGoModuleDownloadsPath = "/go-module-downloads"
)

// testEngineNetworkCIDR is the address range the test engine gives its
// containers. It is apart from three ranges: 10.87.0.0/16, the default of the
// engine that runs this module; 10.89.0.0/16, which the engines that the
// tests start each take a part of (GetUniqueNestedEngineNetwork in
// internal/testutil); and 10.90.0.0/16, the default of the engines engine-dev
// starts, so that the tests also run on a dev engine.
const testEngineNetworkCIDR = "10.88.0.0/16"

// How the test container reaches the test engine, which it binds as
// daggerengine, by the contract of engine-dev's Service: the engine mounts
// its socket volume at /run, and serves its debug endpoints on port 6060,
// its wcprof recording among them. engineDumpWatchdog reads the engine's
// goroutines from the same port.
const (
	testEngineSocketDir = "/run"
	wcprofDumpURL       = "http://daggerengine:6060/debug/wcprof/dump"
)

// testEnv is where the tests of one Go module run.
type testEnv struct {
	// The test container of the engine's tests (testContainer). Unset for
	// another module's tests, which run in their caller's container
	container *dagger.Container
	// The build of the module's test binaries
	build testBuild
	// The module's directory in the container
	moduleDir string
}

// newTestEnv is the testEnv of the engine's tests: the test container, with a
// client of a test engine made from engine, and the build of the test binaries
// of source, the source the tests run in. With wcprof, the test engine records
// a wcprof wall-clock profile of all its work from startup (wcprofDumpURL).
func (t *EngineTests) newTestEnv(ctx context.Context, engine *enginedev.EngineDev, source *dagger.Directory, ebpfProgs []string, wcprof bool) (*testEnv, error) {
	settings := t.buildSettings()
	ctr, err := t.testContainer(ctx, engine, source, settings, ebpfProgs, wcprof)
	if err != nil {
		return nil, err
	}
	return &testEnv{
		container: ctr,
		build: testBuild{
			source:    source,
			goVersion: settings.GolangVersion,
		},
		moduleDir: testSourcePath,
	}, nil
}

// testContainer starts a test engine made from engine, and builds the test
// container: a Go environment with source, the engine's source, and what its
// tests use, configured as a client of the test engine.
func (t *EngineTests) testContainer(
	ctx context.Context,
	engine *enginedev.EngineDev,
	source *dagger.Directory,
	settings buildSettings,
	ebpfProgs []string,
	wcprof bool,
) (*dagger.Container, error) {
	registrySvc := registry()
	if len(ebpfProgs) > 0 {
		engine = engine.WithEbpfProgs(ebpfProgs)
	}
	engine = engine.
		WithEngineConfig(`registry."registry:5000"`, `http = true`).
		WithEngineConfig(`registry."privateregistry:5000"`, `http = true`).
		WithEngineConfig(`registry."docker.io"`, `mirrors = ["mirror.gcr.io"]`).
		// TODO: mitigation for https://github.com/dagger/dagger/issues/8031
		// during our test suite
		WithEnvVariable("_DAGGER_ENGINE_SYSTEMENV_GODEBUG", "goindex=0").
		// Test runs are not usage. Without this, the test engine, and the
		// engines the tests start from its image, report the tests' module
		// calls, and Dagger Cloud queues their refs, on the tests' private git
		// servers, for crawling by the Daggerverse.
		WithEnvVariable("DO_NOT_TRACK", "1").
		WithServiceBinding("registry", registrySvc).
		WithServiceBinding("privateregistry", privateRegistry())
	devEngine := engine.Container()
	devEnginePlatform, err := devEngine.Platform(ctx)
	if err != nil {
		return nil, err
	}

	// The CLI of the source the engine is built from, as engine-dev builds it.
	// The source is passed explicitly: what cli-dev reads through its own
	// default path is no part of a check's identity.
	devBinary := clidev.New(clidev.CLIDevOpts{Source: t.Dev.CLISource()}).Binary()
	// The test engine's image as a tarball, with the CLI beside it, for the
	// tests that start engines of their own (_DAGGER_TESTS_ENGINE_TAR in
	// core/integration).
	testEngineUtils := core.NewDirectory().
		WithFile("engine.tar", devEngine.AsTarball()).
		WithFile("dagger", devBinary, dagger.DirectoryWithFileOpts{
			Permissions: 0o755,
		})

	// The tests also reach the engine by its unix socket, in a volume that
	// the engine and the test container both mount at /run
	// (nonNestedDevEngine in core/integration).
	engineRunVol := core.NewCacheVolume("dagger-dev-engine-test-varrun" + rand.Text())
	// manually starting service to ensure it's not reaped between benchmark prewarm & run
	// FIXME: just persist the dev engine into a field of the object... cleaner
	devEngineSvc, err := engine.
		Service(enginedev.EngineDevServiceOpts{
			Name:          "test",
			NetworkCidr:   testEngineNetworkCIDR,
			DebugEndpoint: true,
			Wcprof:        wcprof,
			SocketVolume:  engineRunVol,
		}).
		Start(ctx)
	if err != nil {
		return nil, err
	}

	runner, err := otelgotest(ctx, source, settings)
	if err != nil {
		return nil, err
	}
	utilDirPath := "/dagger-dev"
	tests := goEnv(settings, source, false).
		// Tests that compile parts of this repository in the dev engine serve
		// it the repository's dependencies from this directory, as a file://
		// module proxy (withRepoGoModules in core/integration).
		WithMountedDirectory(testGoModuleDownloadsPath, goModuleDownloads(source, settings)).
		WithEnvVariable("_DAGGER_TESTS_GO_MODULE_DOWNLOADS", testGoModuleDownloadsPath).
		WithFile(otelgotestPath, runner).
		WithMountedDirectory(utilDirPath, testEngineUtils).
		WithEnvVariable("_DAGGER_TESTS_ENGINE_TAR", path.Join(utilDirPath, "engine.tar")).
		WithEnvVariable("_DAGGER_TESTS_ENGINE_PLATFORM", string(devEnginePlatform)).
		// The tests' clients can't detect that they run inside Dagger by
		// DAGGER_SESSION_PORT, which withoutOuterSession unsets; tell them.
		WithEnvVariable("_DAGGER_TESTS_IN_DAGGER", "1").
		WithEnvVariable("DO_NOT_TRACK", "1").
		WithServiceBinding("daggerengine", devEngineSvc).
		WithMountedCache(testEngineSocketDir, engineRunVol).
		WithServiceBinding("registry", registrySvc)

	return engine.InstallClient(enginedev.EngineDevInstallClientOpts{
		Client:  tests,
		Service: devEngineSvc,
	}), nil
}

// goModuleDownloads are the downloads of every module version that the root
// go.sum of source names, as dagger/go serves them: one directory laid out as
// a Go module proxy, which a file:// GOPROXY serves. Each version is
// downloaded once, keyed by its path, version and checksums, so the directory
// is a result on every engine that has it, with no cache volume.
func goModuleDownloads(source *dagger.Directory, settings buildSettings) *dagger.Directory {
	return golang.New(golang.GoOpts{Version: settings.GolangVersion}).
		ModuleProxy(source.File("go.sum"))
}

// registry is the registry that the tests push to and pull from, without
// authentication. The test engine and the test container bind it as registry.
func registry() *dagger.Service {
	return core.NewContainer().
		From("registry:2").
		WithExposedPort(5000, dagger.ContainerWithExposedPortOpts{Protocol: dagger.NetworkProtocolTcp}).
		AsService(dagger.ContainerAsServiceOpts{UseEntrypoint: true})
}

// privateRegistry is a registry that asks for the credentials of one user,
// john. The test engine binds it as privateregistry.
func privateRegistry() *dagger.Service {
	const htpasswd = "john:$2y$05$/iP8ud0Fs8o3NLlElyfVVOp6LesJl3oRLYoc3neArZKWX10OhynSC" //nolint:gosec
	return core.NewContainer().
		From("registry:2").
		WithNewFile("/auth/htpasswd", htpasswd).
		WithEnvVariable("REGISTRY_AUTH", "htpasswd").
		WithEnvVariable("REGISTRY_AUTH_HTPASSWD_REALM", "Registry Realm").
		WithEnvVariable("REGISTRY_AUTH_HTPASSWD_PATH", "/auth/htpasswd").
		WithExposedPort(5000, dagger.ContainerWithExposedPortOpts{Protocol: dagger.NetworkProtocolTcp}).
		AsService(dagger.ContainerAsServiceOpts{UseEntrypoint: true})
}
