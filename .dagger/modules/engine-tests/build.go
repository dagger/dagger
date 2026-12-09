package main

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"dagger.io/dagger/core"
	"golang.org/x/mod/modfile"

	"dagger/engine-tests/internal/dagger"
	golang "dagger/engine-tests/internal/dagger/clients/go"
	"dagger/engine-tests/internal/dagger/clients/wolfi"
)

// testBuild builds the test binaries of a Go module's packages with
// dagger/go's per-package build, and lists the module's tests.
type testBuild struct {
	// The source whose root Go module is tested
	source *dagger.Directory
	// The Go version to build with: the engine's build's
	goVersion string
	// The build flags that stamp VCS info into a test binary
	// (vcsBuildFlags), or none
	vcsFlags []string
}

// tests are the test function names of each package of the source's root Go
// module that has any, by package directory. They are read from the source,
// without a build.
func (build testBuild) tests(ctx context.Context) (map[string][]string, error) {
	ws := build.source.AsWorkspace()
	pkgs, err := golang.New(golang.GoOpts{Version: build.goVersion}).
		Module(ws, ".").
		Packages(ws).
		List(ctx)
	if err != nil {
		return nil, err
	}
	tests := map[string][]string{}
	for _, pkg := range pkgs {
		dir, err := pkg.Path(ctx)
		if err != nil {
			return nil, err
		}
		names, err := pkg.Tests().Keys(ctx)
		if err != nil {
			return nil, err
		}
		if len(names) > 0 {
			tests[dir] = names
		}
	}
	return tests, nil
}

// binary is the test binary of the package in dir, a directory of the
// source's root Go module, built as go test -c builds it, with the build's
// VCS info stamped in, by dagger/go's per-package build. It is planned with
// the other packages of run, the package directories whose test binaries one
// test run builds, which include dir: they share one plan of what they
// compile, and no package outside run is compiled for it.
func (build testBuild) binary(dir string, run []string, race bool) *dagger.File {
	opts := golang.GoOpts{
		Version:    build.goVersion,
		BuildFlags: slices.Clone(build.vcsFlags),
	}
	if race {
		opts = build.withRace(opts)
	}
	ws := build.source.AsWorkspace()
	return golang.New(opts).Module(ws, dir).Packages(ws).Subset(run).Get(dir).TestBinary(ws)
}

// withRace builds with the race detector. It needs cgo, and a cgo binary
// links the C library of the image it is built in, so it is built where it
// runs: wolfi.
func (build testBuild) withRace(opts golang.GoOpts) golang.GoOpts {
	opts.Base = wolfi.New().
		Container(wolfi.WolfiContainerOpts{
			Packages: []string{"go-" + build.goVersion, "build-base"},
			Arch:     runtime.GOARCH,
		}).
		WithEnvVariable("CGO_ENABLED", "1")
	opts.BuildFlags = append(opts.BuildFlags, "-race")
	return opts
}

// vcsBuildFlags are the build flags that stamp the workspace's git commit,
// and whether its tree has uncommitted changes, into a test binary of the
// engine's source: the definitions that engine-dev stamps into the engine
// (its vcsValues) and cli-dev into the CLI, so that the tests, the test
// engine and its CLI report one version. Change the three together. Without
// a commit there are none. An error is not fatal: the test binaries then
// carry what was read, possibly nothing.
func vcsBuildFlags(ctx context.Context, ws *dagger.Workspace) []string {
	git := ws.Git()
	commit, err := git.Head().CommitSHA(ctx)
	if err != nil || commit == "" {
		return nil
	}
	dirty := false
	if clean, err := git.Uncommitted().IsEmpty(ctx); err == nil {
		dirty = !clean
	}
	const buildinfo = "github.com/dagger/dagger/internal/version/buildinfo."
	return []string{"-ldflags=" + strings.Join([]string{
		"-X '" + buildinfo + "InjectedVCS=git'",
		"-X '" + buildinfo + "InjectedVCSRevision=" + commit + "'",
		"-X '" + buildinfo + "InjectedVCSModified=" + strconv.FormatBool(dirty) + "'",
	}, " ")}
}

// otelgotest is the runner the test binaries run under, built from otel-go's
// source at the version that the go.mod of source, the engine's source,
// requires.
func otelgotest(ctx context.Context, source *dagger.Directory, settings buildSettings) (*dagger.File, error) {
	const otelGo = "github.com/dagger/otel-go"
	contents, err := source.File("go.mod").Contents(ctx)
	if err != nil {
		return nil, err
	}
	mod, err := modfile.ParseLax("go.mod", []byte(contents), nil)
	if err != nil {
		return nil, err
	}
	var version string
	for _, req := range mod.Require {
		if req.Mod.Path == otelGo {
			version = req.Mod.Version
		}
	}
	if version == "" {
		return nil, fmt.Errorf("go.mod does not require %s", otelGo)
	}
	// The module's source as the Go module proxy serves it for that version,
	// the same files go install would build. It is the build's workspace, so
	// the build is keyed by its content and never by the caller's session.
	src := core.NewContainer().
		From(settings.alpineImage()).
		WithMountedFile("/src.zip", core.HTTP("https://proxy.golang.org/"+otelGo+"/@v/"+version+".zip")).
		WithExec([]string{"unzip", "-q", "/src.zip", "-d", "/out"}).
		Directory("/out/" + otelGo + "@" + version).
		AsWorkspace()
	const pkg = "cmd/otelgotest"
	return golang.New(golang.GoOpts{
		Version:    settings.GolangVersion,
		BuildFlags: []string{"-ldflags=-s -w"},
	}).
		Module(src, pkg).
		Packages(src).
		Get(pkg).
		Platforms().
		// The platform of the engine that runs this module: the tests run
		// there.
		Get(runtime.GOOS + "/" + runtime.GOARCH).
		Binary(src), nil
}
