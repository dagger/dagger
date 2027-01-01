package main

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"strings"

	"dagger.io/dagger/core"
	toml "github.com/pelletier/go-toml"
	"golang.org/x/mod/modfile"

	"github.com/dagger/dagger/engine/distconsts"

	"dagger/engine-dev/internal/dagger"
	golang "dagger/engine-dev/internal/dagger/clients/go"
	pythonclientpayload "dagger/engine-dev/internal/dagger/clients/python-client-payload"

	"github.com/dagger/dagger/sdk/typescript/runtime/tsdistconsts"
)

// clientPayload is the files the engine image ships for one language. The
// image's entries ship them as a directory, and the engine finds it by its
// content digest, which the image gives in each of the variables EnvNames.
type clientPayload struct {
	// Name names the client payload: go, python or typescript.
	Name string
	// EnvNames are the image's variables that give the digest: the one the
	// engine reads, then the one no engine reads yet (build-settings.toml).
	EnvNames []string
	Dir      *dagger.Directory
}

// clientPayloads are the client payloads, for the image of build's platform.
func (build *Builder) clientPayloads(ctx context.Context) ([]clientPayload, error) {
	goPayload, err := build.goClientPayload(ctx)
	if err != nil {
		return nil, err
	}
	return []clientPayload{
		{
			Name:     "go",
			EnvNames: []string{settings.GoSDKDigestEnvName, settings.GoClientPayloadDigestEnvName},
			Dir:      goPayload,
		},
		{
			Name:     "python",
			EnvNames: []string{settings.PythonSDKDigestEnvName, settings.PythonClientPayloadDigestEnvName},
			Dir:      build.pythonClientPayload(),
		},
		{
			Name:     "typescript",
			EnvNames: []string{settings.TypescriptSDKDigestEnvName, settings.TypescriptClientPayloadDigestEnvName},
			Dir:      build.typescriptClientPayload(),
		},
	}, nil
}

// pythonClientPayload is the Python client payload of the image. The
// python-client-payload module holds what to build: the builder gives only
// its source and its platform.
func (build *Builder) pythonClientPayload() *dagger.Directory {
	return pythonclientpayload.New(build.source.AsWorkspace()).
		Payload(pythonclientpayload.PythonClientPayloadPayloadOpts{Platform: build.Platform()})
}

// pythonClientPayloadReproducible fails if two separate builds of the Python
// client payload differ.
func (build *Builder) pythonClientPayloadReproducible(ctx context.Context) error {
	return pythonclientpayload.New(build.source.AsWorkspace()).Reproducible(ctx)
}

const typescriptClientPayloadTSXVersion = "4.15.6"

// typescriptClientPayloadTypeScriptVersion is the TypeScript compiler that
// builds the client payload's type declarations. It is pinned because a
// compiler resolved from npm's latest can change, and break the build, between
// two builds of the same commit.
const typescriptClientPayloadTypeScriptVersion = "7.0.2"

// typescriptClientPayload is the TypeScript client payload of the image. All
// of it builds on the engine's own platform, whatever the image's: emulation
// slows the steps down, and bun install has hung under it.
func (build *Builder) typescriptClientPayload() *dagger.Directory {
	arch := build.platformSpec.Architecture
	npmCPU := arch
	if arch == "amd64" {
		npmCPU = "x64"
	}

	// tsx brings esbuild, whose binary is a package of its own for each
	// platform: npm picks the image's. esbuild's install script would fetch the
	// build platform's instead, only to put it in place of a launcher that
	// nothing here runs, so no scripts run.
	tsxNodeModule := core.NewContainer().
		From(tsdistconsts.DefaultNodeImageRef).
		WithExec([]string{
			"npm", "install", "-g", "--ignore-scripts",
			"--os=linux", "--cpu=" + npmCPU, "--libc=musl",
			fmt.Sprintf("tsx@%s", typescriptClientPayloadTSXVersion),
		}).
		Directory("/usr/local/lib/node_modules/tsx")

	rootfs := core.NewDirectory().WithDirectory("/", build.source.Directory("sdk/typescript"), dagger.DirectoryWithDirectoryOpts{
		Include: []string{
			"src/**/*.ts",
			"packages/core/streams.ts",
			"packages/core/reverse.ts",
			"packages/core/stream.gen.ts",
			"LICENSE",
			"README.md",
			"runtime",
			"package.json",
			"tsconfig.json",
			"rollup.dts.config.mjs",
			"dagger.json",
		},
		Exclude: []string{
			"src/**/test/*",
			"src/**/*.spec.ts",
		},
	})

	bunBuilderCtr := core.NewContainer().
		From(tsdistconsts.DefaultBunImageRef).
		// Install tsc binary. Like the other Node scripts here, it runs on the
		// image's fallback node, which is bun.
		WithExec([]string{"bun", "install", "-g", fmt.Sprintf("typescript@%s", typescriptClientPayloadTypeScriptVersion)}).
		// We cannot mount the directory because bun will struggle with symlinks when compiling
		// the introspector binary.
		WithDirectory("/src", rootfs).
		// Install from the committed yarn.lock (bun migrates it) instead of
		// resolving package.json ranges against whatever is newest on npm.
		// It's added to the builder only, so the client payload doesn't ship it.
		WithFile("/src/yarn.lock", build.source.File("sdk/typescript/yarn.lock")).
		WithWorkdir("/src").
		WithExec([]string{"bun", "install", "--frozen-lockfile"})

	// The introspector is the script with a Bun executable for the image's
	// platform. It comes from that platform's Bun image: bun build's own
	// --target would download it from npm.
	introspector := bunBuilderCtr.
		WithMountedFile("/target/bun", core.NewContainer(dagger.ContainerOpts{Platform: build.platform}).
			From(tsdistconsts.DefaultBunImageRef).
			File("/usr/local/bin/bun")).
		WithExec([]string{"bun", "-e", fmt.Sprintf(`await Bun.build({
	entrypoints: ["src/module/entrypoint/introspection_entrypoint.ts"],
	compile: {
		target: "bun-linux-%s-musl",
		executablePath: "/target/bun",
		outfile: "/bin/ts-introspector",
	},
})`, npmCPU)}).
		File("/bin/ts-introspector")

	bundle := bunBuilderCtr.
		// Build the bundle that contains the whole static library + default client
		// The bundle works for all runtimes as long as we target node since deno & bun have compatibility API for node.
		WithExec([]string{"bun", "build", "./src/index.ts", "--external=typescript", "--target=node", "--outfile", "/out-node/core.js"}).
		// Emit type declaration for these files
		WithExec([]string{"tsc", "--emitDeclarationOnly"}).
		WithExec([]string{"bun", "x", "rollup", "-c", "rollup.dts.config.mjs", "-o", "/out-node/core.d.ts"}).
		Directory("/out-node")

	return rootfs.
		WithFile("codegen", build.codegenBinary()).
		// We need to mount the typescript library because bun will not be able to resolve the
		// typescript library when introspecting the user's module.
		// TODO: As a follow up, this also enable skipping dependencies installation inside the module
		// runtime if only typescript library is used (by default)
		WithDirectory("typescript-library", bunBuilderCtr.Directory("/src/node_modules/typescript")).
		WithFile("bin/ts-introspector", introspector).
		WithDirectory("tsx_module", tsxNodeModule).
		WithDirectory("bundled_lib", bundle)
}

// exportDriver is golangci-lint's export driver: a GOPACKAGESDRIVER that
// serves a program loading Go packages, such as codegen, the export data of
// what they import from dagger/go's archives, so the go command compiles none
// of it.
func (build *Builder) exportDriver() *dagger.File {
	return goBinary(releaseSource(
		"https://github.com/dagger/golangci-lint/archive/"+golangciLintCommit+".tar.gz",
		golangciLintChecksum,
	).Directory("helpers/export-driver"), ".", build.platformSpec, golang.GoOpts{
		Version: settings.GolangVersion,
	})
}

// goClientPayload is the Go client payload: the codegen binary and the
// export driver in usr/local/bin, the Go SDK module in sdk/runtime, the
// module cache codegen starts from in go/pkg/mod, and in apk what installing
// git and SSH adds to the Go toolchain image. The engine puts them on that
// image (core/sdk's goSDKContainer).
func (build *Builder) goClientPayload(ctx context.Context) (*dagger.Directory, error) {
	seedMod, libVersion, err := goModuleSeed(ctx, build.source)
	if err != nil {
		return nil, err
	}
	modCache := build.withRerun(core.NewContainer().From(settings.golangImage())).
		// pre-cache what module codegen downloads for a generated module (see
		// goModuleSeed): the pinned client library version, everything
		// `go mod tidy` needs, and the version info `go get` reads
		WithDirectory("/seed", seedMod).
		WithWorkdir("/seed").
		WithExec([]string{"go", "get", "dagger.io/dagger@" + libVersion}).
		WithExec([]string{"go", "mod", "tidy"}).
		WithExec([]string{"go", "list", "-m", "all"})

	// golangci-lint's export driver serves codegen the export data of what a
	// module imports from dagger/go's archives, so no Go build cache ships.
	exportDriver := build.exportDriver()

	// Installed here, for the image's platform, so no engine installs them:
	// the engine copies in what the install added. --no-cache keeps apk from
	// storing the indexes it downloads in /var/cache/apk, which the image
	// leaves empty: two builds could differ whenever Alpine republished an
	// index between them.
	toolchain := build.withRerun(core.NewContainer(dagger.ContainerOpts{Platform: build.platform}).From(distconsts.GoSDKGolangImage))
	withGitAndSSH := toolchain.WithExec(append([]string{"apk", "add", "--no-cache"}, settings.GoClientPayloadBasePackages...))

	return core.NewDirectory().
		// apk's log records when the install ran, so it would make these
		// files different on every build.
		WithDirectory("apk", toolchain.Rootfs().Diff(withGitAndSSH.Rootfs()).WithoutFile("var/log/apk.log")).
		WithFile("usr/local/bin/codegen", build.codegenBinary()).
		WithFile("usr/local/bin/export-driver", exportDriver).
		// The Go SDK module, which the engine loads for every module with the
		// Go runtime. It depends on dagger/go by go-sdk's pin, and builds
		// every runtime with it as dagger/go builds a user's Go code: one
		// graph of package builds and one cache.
		WithDirectory("sdk/runtime", build.source.Directory("sdk/go/runtime")).
		// this cache directory seeds the module cache volume the engine mounts at /go/pkg/mod (core/sdk's goSDKConstructorArgs).
		// Go's checksum database answers are left out: each records the
		// database's size and signature when it was fetched, so they would
		// make these files different on every build.
		WithDirectory("go/pkg/mod", modCache.Directory("/go/pkg/mod").WithoutDirectory("cache/download/sumdb")), nil
}

// goImageEntriesSeed is the Go module whose dependencies' builds the engine
// image ships for Go module runtimes: a module as module codegen generates
// one (goModuleSeed), tidied with the dagger.io/dagger version codegen pins,
// whose main package imports every package of the standard library a build
// can import and everything generated module code imports. The builds of what its
// root package imports are what every Go module's codegen and runtime build
// read first: the standard library and the constant dependencies.
func (build *Builder) goImageEntriesSeed(ctx context.Context) (*dagger.Directory, error) {
	seedMod, libVersion, err := goModuleSeed(ctx, build.source)
	if err != nil {
		return nil, err
	}
	stdList, err := core.NewContainer().
		From(settings.golangImage()).
		WithEnvVariable("CGO_ENABLED", "0").
		WithExec([]string{"go", "list", "-e", "-f", "{{if and (not .Incomplete) (ne .Name \"main\") (not .Error)}}{{.ImportPath}}{{end}}", "std"}).
		Stdout(ctx)
	if err != nil {
		return nil, err
	}
	generated, err := goFileImports(ctx, build.source.File("sdk/go/internal/codegendeps/codegendeps.go"))
	if err != nil {
		return nil, err
	}
	// Generated module code imports these, and none of dagger.io/dagger:
	// a module has bindings of its own.
	imports := generated
	for _, pkg := range strings.Split(strings.TrimSpace(stdList), "\n") {
		if pkg == "" || strings.HasPrefix(pkg, "vendor/") || strings.HasPrefix(pkg, "cmd/") ||
			pkg == "internal" || strings.HasPrefix(pkg, "internal/") || strings.Contains(pkg, "/internal/") || strings.HasSuffix(pkg, "/internal") {
			continue
		}
		imports = append(imports, pkg)
	}
	var mainGo strings.Builder
	mainGo.WriteString("package main\n\nimport (\n")
	for _, imp := range imports {
		fmt.Fprintf(&mainGo, "\t_ %q\n", imp)
	}
	mainGo.WriteString(")\n\nfunc main() {}\n")
	return core.NewContainer().
		From(settings.golangImage()).
		WithEnvVariable("GOPROXY", seedGoProxy).
		WithDirectory("/seed", seedMod.WithNewFile("main.go", mainGo.String())).
		WithWorkdir("/seed").
		WithExec([]string{"go", "get", "dagger.io/dagger@" + libVersion}).
		WithExec([]string{"go", "mod", "tidy"}).
		Directory("/seed"), nil
}

// seedGoProxy is the GOPROXY of the seeds' downloads: proxy.golang.org
// sometimes resets a module zip download mid-stream, which Go's default fails
// on; "|" retries the proxy once, then fetches from the origin, as the Go SDK
// does (core/sdk's goSDKDefaultGoProxy). go.sum still verifies the result.
const seedGoProxy = "https://proxy.golang.org|https://proxy.golang.org|direct"

// GoSDKVersions is what go-sdk's versions.toml names that the engine
// image's builds for go-sdk's modules depend on.
type GoSDKVersions struct {
	// DefaultTarget is the dagger.io/dagger release a new module pins.
	DefaultTarget string `toml:"defaultTarget"`
	// DaggerGo is the dagger/go its modules build with.
	DaggerGo string `toml:"daggerGo"`
}

// readGoSDKVersions reads go-sdk's versions.toml from goSDK, go-sdk's tree.
func readGoSDKVersions(ctx context.Context, goSDK *dagger.Directory) (GoSDKVersions, error) {
	var versions GoSDKVersions
	contents, err := goSDK.File("versions.toml").Contents(ctx)
	if err != nil {
		return versions, err
	}
	if err := toml.Unmarshal([]byte(contents), &versions); err != nil {
		return versions, fmt.Errorf("parse go-sdk's versions.toml: %w", err)
	}
	return versions, nil
}

// goSDKImageEntriesSeed is the Go module whose dependencies' builds the
// engine image ships for the modules go-sdk generates: one that imports
// what their generated code imports, tidied with the dagger.io/dagger
// version they pin, libVersion (go-sdk's defaultTarget), and sdk/go's
// requirements. goImageEntriesSeed has the standard library's.
//
// goSDK is go-sdk's tree. Its generated-imports.txt lists what a new
// module's generated code imports besides the standard library, which
// go-sdk's end-to-end checks hold to its generator's output.
//
// The seed requires sdk/go's raised requirements itself until a release of
// dagger.io/dagger carries them. Then go-sdk's defaultTarget names that
// release, whose go.mod requires them, and the seed needs no requirements of
// its own. Until then a new go-sdk module on the released target's lower
// requirements misses these builds.
func (build *Builder) goSDKImageEntriesSeed(ctx context.Context, goSDK *dagger.Directory, libVersion string) (*dagger.Directory, error) {
	importList, err := goSDK.File("generated-imports.txt").Contents(ctx)
	if err != nil {
		return nil, err
	}
	var imports []string
	for _, line := range strings.Split(importList, "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			imports = append(imports, line)
		}
	}
	sdkGoMod, err := build.source.File("sdk/go/go.mod").Contents(ctx)
	if err != nil {
		return nil, err
	}
	sdkMod, err := modfile.Parse("go.mod", []byte(sdkGoMod), nil)
	if err != nil {
		return nil, fmt.Errorf("parse sdk/go/go.mod: %w", err)
	}
	seedMod := new(modfile.File)
	if err := seedMod.AddModuleStmt("seed"); err != nil {
		return nil, err
	}
	if err := seedMod.AddGoStmt(settings.GolangVersion); err != nil {
		return nil, err
	}
	for _, req := range sdkMod.Require {
		seedMod.AddNewRequire(req.Mod.Path, req.Mod.Version, req.Indirect)
	}
	goMod, err := seedMod.Format()
	if err != nil {
		return nil, err
	}
	var mainGo strings.Builder
	mainGo.WriteString("package main\n\nimport (\n")
	for _, imp := range imports {
		fmt.Fprintf(&mainGo, "\t_ %q\n", imp)
	}
	mainGo.WriteString(")\n\nfunc main() {}\n")
	return core.NewContainer().
		From(settings.golangImage()).
		WithEnvVariable("GOPROXY", seedGoProxy).
		WithNewFile("/seed/go.mod", string(goMod)).
		WithNewFile("/seed/main.go", mainGo.String()).
		WithWorkdir("/seed").
		WithExec([]string{"go", "get", "dagger.io/dagger@" + libVersion}).
		WithExec([]string{"go", "mod", "tidy"}).
		Directory("/seed"), nil
}

// goModuleSeed returns a Go module shaped like the ones module codegen
// generates, and the dagger.io/dagger version codegen pins in them.
//
// The module has the Go client library's requirements, its go.sum, and the
// third-party imports of generated code (sdk/go/internal/codegendeps).
// Running codegen's
// commands in it fills the module cache with what codegen downloads for a
// generated module that has no dependencies of its own.
func goModuleSeed(ctx context.Context, source *dagger.Directory) (*dagger.Directory, string, error) {
	sdkGoMod, err := source.File("sdk/go/go.mod").Contents(ctx)
	if err != nil {
		return nil, "", err
	}
	sdkMod, err := modfile.Parse("go.mod", []byte(sdkGoMod), nil)
	if err != nil {
		return nil, "", fmt.Errorf("parse sdk/go/go.mod: %w", err)
	}
	seedMod := new(modfile.File)
	if err := seedMod.AddModuleStmt("seed"); err != nil {
		return nil, "", err
	}
	if err := seedMod.AddGoStmt(sdkMod.Go.Version); err != nil {
		return nil, "", err
	}
	for _, req := range sdkMod.Require {
		seedMod.AddNewRequire(req.Mod.Path, req.Mod.Version, req.Indirect)
	}
	goMod, err := seedMod.Format()
	if err != nil {
		return nil, "", err
	}

	imports, err := goFileImports(ctx, source.File("sdk/go/internal/codegendeps/codegendeps.go"))
	if err != nil {
		return nil, "", err
	}
	var mainGo strings.Builder
	mainGo.WriteString("package main\n\nimport (\n")
	for _, imp := range imports {
		fmt.Fprintf(&mainGo, "\t_ %q\n", imp)
	}
	mainGo.WriteString(")\n\nfunc main() {}\n")

	libVersion, err := goSDKLibVersion(ctx, source.File("core/sdk/go_sdk_module.go"))
	if err != nil {
		return nil, "", err
	}

	return core.NewDirectory().
		WithNewFile("go.mod", string(goMod)).
		WithFile("go.sum", source.File("sdk/go/go.sum")).
		WithNewFile("main.go", mainGo.String()), libVersion, nil
}

// goFileImports returns the import paths of a Go file.
func goFileImports(ctx context.Context, file *dagger.File) ([]string, error) {
	src, err := file.Contents(ctx)
	if err != nil {
		return nil, err
	}
	f, err := parser.ParseFile(token.NewFileSet(), "", src, parser.ImportsOnly)
	if err != nil {
		return nil, err
	}
	var imports []string
	for _, imp := range f.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			return nil, err
		}
		imports = append(imports, path)
	}
	return imports, nil
}

// goSDKLibVersion returns the dagger.io/dagger version the engine has module
// codegen pin: the goSDKLibVersion constant in core/sdk/go_sdk_module.go.
func goSDKLibVersion(ctx context.Context, file *dagger.File) (string, error) {
	src, err := file.Contents(ctx)
	if err != nil {
		return "", err
	}
	f, err := parser.ParseFile(token.NewFileSet(), "", src, 0)
	if err != nil {
		return "", err
	}
	for _, decl := range f.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vspec := spec.(*ast.ValueSpec)
			for i, name := range vspec.Names {
				if name.Name != "goSDKLibVersion" || i >= len(vspec.Values) {
					continue
				}
				if lit, ok := vspec.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
					return strconv.Unquote(lit.Value)
				}
			}
		}
	}
	return "", fmt.Errorf("goSDKLibVersion constant not found in core/sdk/go_sdk_module.go")
}
