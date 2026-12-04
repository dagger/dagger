// The Go tests of the engine's source. They run in a test container, against
// a test engine: a dev engine that engine-dev builds from the same source.
package main

import (
	"context"
	"fmt"

	toml "github.com/pelletier/go-toml"

	"dagger/engine-tests/internal/dagger"
	enginedev "dagger/engine-tests/internal/dagger/clients/engine-dev"
	golang "dagger/engine-tests/internal/dagger/clients/go"
	"dagger/engine-tests/internal/dagger/clients/wolfi"
)

func New(
	ctx context.Context,
	// The workspace that holds the engine's source
	ws *dagger.Workspace,
	// The address range of the engine that makes the test engine's image
	// entries: 10.<subnetNumber>.0.0/16. Change it when the engine that runs
	// this module uses that range, as a dev engine does. Default: the default
	// of engine-dev's subnetNumber. A user default set for engine-dev, as in
	// a .env file, does not apply to the tests: set engineTests_subnetNumber
	// +optional
	subnetNumber int,
	// A docker config file with credentials to install in the test
	// container, to ensure the tests can access private registries. Default:
	// none. A user default set for engine-dev, as in a .env file, does not
	// apply to the tests: set engineTests_clientDockerConfig
	// +optional
	clientDockerConfig *dagger.Secret,
) (*EngineTests, error) {
	// What the tests take from the workspace is read here, so a check holds it
	// and not the workspace.
	settings, err := readBuildSettings(ctx, ws)
	if err != nil {
		return nil, err
	}
	return &EngineTests{
		Dev: enginedev.New(ws, enginedev.EngineDevOpts{
			SubnetNumber:       subnetNumber,
			ClientDockerConfig: clientDockerConfig,
		}),
		GolangVersion: settings.GolangVersion,
		AlpineVersion: settings.AlpineVersion,
	}, nil
}

// Runs the Go tests of the engine's source in a test container, against a
// test engine: a dev engine that engine-dev builds from the same source
type EngineTests struct {
	// engine-dev for the workspace, with the options of New
	Dev *enginedev.EngineDev // +private
	// The settings of the engine's build that New read
	GolangVersion string // +private
	AlpineVersion string // +private
	ImageEntries  bool   // +private
	// The tables of WithEngineConfig.
	EngineConfig []engineConfigTable // +private
}

// engineConfigTable is a table of the test engine's configuration file.
type engineConfigTable struct {
	Key   string
	Value string
}

// Build the test engine with the Go builds its image's entries ship, as a
// release does, so that every engine a test starts from its image is as warm
// as a user's. A test engine built without ships only the client payloads in
// its entries.
func (t *EngineTests) WithImageEntries() *EngineTests {
	t.ImageEntries = true
	return t
}

// Add a table to the test engine's configuration file, engine.toml. A table
// added again replaces the first.
func (t *EngineTests) WithEngineConfig(
	// The table's name, such as worker.oci
	key string,
	// The table's lines, such as gc = false
	value string,
) *EngineTests {
	t.EngineConfig = append(t.EngineConfig, engineConfigTable{Key: key, Value: value})
	return t
}

// source is the engine's source, as engine-dev builds it: without the tests,
// which run in a source of their own (TestSource).
func (t *EngineTests) source() *dagger.Directory {
	return t.Dev.Source()
}

// engine is the engine that the test engine is made from (testContainer):
// engine-dev's build of the source, with the options of WithImageEntries and
// WithEngineConfig.
func (t *EngineTests) engine() *enginedev.EngineDev {
	engine := t.Dev
	if t.ImageEntries {
		engine = engine.WithImageEntries()
	}
	for _, table := range t.EngineConfig {
		engine = engine.WithEngineConfig(table.Key, table.Value)
	}
	return engine
}

// buildSettings are the settings of the engine's build that the tests'
// builds follow.
type buildSettings struct {
	// The Go version the engine is built with
	GolangVersion string `toml:"golangVersion"`
	// The Alpine version of the build's helper containers
	AlpineVersion string `toml:"alpineVersion"`
}

// buildSettingsPath is engine-dev's file of the engine's build settings, in
// the workspace.
const buildSettingsPath = "/.dagger/modules/engine-dev/build-settings.toml"

// readBuildSettings reads the settings from the workspace: the tests are
// built with the Go version that the workspace's engine-dev builds the engine
// with.
func readBuildSettings(ctx context.Context, ws *dagger.Workspace) (buildSettings, error) {
	var settings buildSettings
	contents, err := ws.File(buildSettingsPath).Contents(ctx)
	if err != nil {
		return settings, err
	}
	if err := toml.Unmarshal([]byte(contents), &settings); err != nil {
		return settings, fmt.Errorf("%s: %w", buildSettingsPath, err)
	}
	if settings.GolangVersion == "" || settings.AlpineVersion == "" {
		return settings, fmt.Errorf("%s: golangVersion and alpineVersion must be set", buildSettingsPath)
	}
	return settings, nil
}

// buildSettings are the settings that New read.
func (t *EngineTests) buildSettings() buildSettings {
	return buildSettings{GolangVersion: t.GolangVersion, AlpineVersion: t.AlpineVersion}
}

// alpineImage is the Alpine image of the build's helper containers.
func (s buildSettings) alpineImage() string {
	return "alpine:" + s.AlpineVersion
}

// Build a Go environment for working on dagger/dagger: Wolfi with the Go
// toolchain, a C toolchain, and what the engine's tests use, with dagger/go's
// Go caches, and the source mounted at /app as its working directory. It is
// for running Go code and the go command; dagger/dagger's own binaries and
// test binaries are built with dagger/go's per-package build, not here.
func (t *EngineTests) GoEnv(
	// The source to work in. Default: the workspace's, with its tests
	// +defaultPath="/"
	// +ignore=["*", "!go.mod", "!go.sum", "!dagger.toml", "!core", "!engine", "!util", "!network", "!dagql", "!analytics", "!auth", "!cmd", "!internal", "!sdk", "!.dagger/modules"]
	source *dagger.Directory,
	// Enable cgo
	// +optional
	cgo bool,
) *dagger.Container {
	return goEnv(t.buildSettings(), source, cgo)
}

// goEnv is the Go environment of GoEnv, with the Go version of settings.
func goEnv(settings buildSettings, source *dagger.Directory, cgo bool) *dagger.Container {
	base := wolfi.New().
		Container(wolfi.WolfiContainerOpts{Packages: []string{
			"go-" + settings.GolangVersion,
			"ca-certificates",
			// a C toolchain, for cgo and the race detector
			"build-base",
			"git",
			// protoc, at the version dagger/dagger's own protobuf code needs
			"protobuf~35",
			"protobuf-dev~35",
			// the engine's tests exercise real client-managed agents and
			// encrypted key loading
			"openssh-client",
			"curl",
		}}).
		WithEnvVariable("GOPATH", "/go").
		WithEnvVariable("PATH", "${GOPATH}/bin:${PATH}", dagger.ContainerWithEnvVariableOpts{Expand: true})
	cgoEnabled := "0"
	if cgo {
		cgoEnabled = "1"
	}
	ws := source.AsWorkspace()
	return golang.New(golang.GoOpts{Base: base}).
		Module(ws, ".").
		Base(ws).
		// Go's module index keys imports by path, size and mtime, so normalized
		// Git trees can alias across builds sharing GOCACHE. Keep the compiled
		// artifact cache, but read imports from source (dagger/dagger#8031).
		WithEnvVariable("GODEBUG", "${GODEBUG},goindex=0", dagger.ContainerWithEnvVariableOpts{Expand: true}).
		WithEnvVariable("CGO_ENABLED", cgoEnabled).
		WithMountedDirectory(testSourcePath, source).
		WithWorkdir(testSourcePath)
}
