// Command engine-image-entries exports the cache entries an engine image
// ships, on an engine of the image's own build, which the engine merges into
// its cache at start.
//
// Every image ships the built-in SDKs' files, each -sdk name=path a
// directory the engine finds by its content digest, and the Go toolchain
// image the Go SDK's container starts from (core/sdk's goSDKContainer).
// The digests go to -sdk-digests, by name, for the image to give the engine.
//
// With -seed, it also exports what Go module runtimes build with: the
// builds of the standard library and of what every Go module's generated
// code imports, as dagger/go builds them, with the module downloads and the
// tools those builds read, dagger/go's gobuild binary, and what a fresh
// engine would otherwise fetch to build with them: dagger/go's checkout, the
// golang image the builds run in and the image gobuild runs in.
//
// For those it loads the built-in Go SDK module from -builtin-go-sdk, and
// dagger/go as that module's dependency go, and fails unless
// -entrypoint-dagger-go, the dagger/go go-sdk's generated modules depend on,
// names the same, so that every result is the one their builds look up; and
// unless dagger/go builds in the Go SDK's image (distconsts.GoSDKGolangImage).
// It takes what codegen's archives of each Go module in -seed read from the
// cache (archiveBuilds of its root package, its dependencies alone, without
// tests), at -go-version with the Go SDK's build flags
// (distconsts.GoSDKBuildFlags), or for an -entrypoint-seed with dagger/go's
// own, as go-sdk's entrypoints build; gobuild's binary and the image its
// calls run in, which its entrypoint declares (Module._prebuild and
// Module._runtimeImage); and the programs dagger/go runs every project's
// tests with (testToolResults). It exports them with their blobs into -out,
// with -source-date-epoch every blob's entries dated at it at the latest.
//
// With -legacy-dagger-go, it also exports what each -entrypoint-seed builds
// with on that dagger/go: the one that modules an earlier go-sdk generated
// name, until they are generated again.
//
// With -check-bundle, it only checks that the bundle at that path, another
// engine image's, is of the version an engine of this source merges, and
// exits 3 (exitOtherBundleVersion) with the reason when it isn't, so that an
// engine of this source starts without those entries rather than failing.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"

	"dagger.io/dagger"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/distconsts"
	"golang.org/x/sync/errgroup"
)

// withID is a result's ID in this session.
type withID struct {
	ID string `json:"id"`
}

// seedFlags are the -seed and -sdk flags, in order.
type seedFlags []string

func (s *seedFlags) String() string     { return strings.Join(*s, ",") }
func (s *seedFlags) Set(v string) error { *s = append(*s, v); return nil }

func main() {
	var seeds seedFlags
	var entrypointSeeds seedFlags
	var sdks seedFlags
	flag.Var(&sdks, "sdk", "a built-in SDK's files, as name=path (repeatable)")
	sdkDigests := flag.String("sdk-digests", "", "where to write the built-in SDKs' content digests, as JSON by name")
	flag.Var(&seeds, "seed", "a Go module whose dependencies' builds to export, with the Go SDK's flags (repeatable)")
	flag.Var(&entrypointSeeds, "entrypoint-seed", "a Go module whose dependencies' builds to export, with dagger/go's own flags, as go-sdk's entrypoints build (repeatable)")
	builtinGoSDK := flag.String("builtin-go-sdk", "", "the built-in Go SDK module's directory, sdk/go/runtime")
	entrypointDaggerGo := flag.String("entrypoint-dagger-go", "", "the dagger/go module ref go-sdk's entrypoints build with, which must be the built-in Go SDK's")
	legacyDaggerGo := flag.String("legacy-dagger-go", "", "an earlier dagger/go module ref, whose builds of each -entrypoint-seed to export too")
	goVersion := flag.String("go-version", "", "the Go version the Go SDK builds with")
	out := flag.String("out", "", "where to export the entries")
	platform := flag.String("platform", "", "the platform of the engine image the entries are for (default: the engine's)")
	checkBundle := flag.String("check-bundle", "", "only check that the bundle at this path is of the version an engine of this source merges")
	sourceDateEpoch := flag.Int64("source-date-epoch", -1, "clamp the times of every entry of the exported blobs to this time, in seconds after the Unix epoch; negative clamps nothing")
	flag.Parse()
	if *checkBundle != "" {
		if err := mergeableBundle(*checkBundle); err != nil {
			fmt.Fprintln(os.Stderr, "engine-image-entries:", err)
			var other otherBundleVersionError
			if errors.As(err, &other) {
				os.Exit(exitOtherBundleVersion)
			}
			os.Exit(1)
		}
		return
	}
	if len(sdks) == 0 || *sdkDigests == "" || *goVersion == "" || *out == "" || (len(seeds) > 0 && *builtinGoSDK == "") {
		flag.Usage()
		os.Exit(2)
	}
	if err := run(context.Background(), sdks, *sdkDigests, seeds, entrypointSeeds, *builtinGoSDK, *entrypointDaggerGo, *legacyDaggerGo, *goVersion, *platform, *out, *sourceDateEpoch); err != nil {
		fmt.Fprintln(os.Stderr, "engine-image-entries:", err)
		os.Exit(1)
	}
}

// exitOtherBundleVersion is the exit code of -check-bundle when the bundle is
// of another version than an engine of this source merges.
const exitOtherBundleVersion = 3

// otherBundleVersionError says that a bundle is of another version than an
// engine of this source merges (dagql.ValueBundleVersion), as one an engine
// released before or after a change of the version writes.
type otherBundleVersionError struct{ version int }

func (e otherBundleVersionError) Error() string {
	return fmt.Sprintf("the bundle is version %d, and an engine of this source merges only version %d", e.version, dagql.ValueBundleVersion)
}

// mergeableBundle is an otherBundleVersionError unless the bundle at path is
// of the version an engine of this source merges.
func mergeableBundle(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var bundle struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(raw, &bundle); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if bundle.Version != dagql.ValueBundleVersion {
		return otherBundleVersionError{bundle.Version}
	}
	return nil
}

// builtinGoSDKModule selects the built-in Go SDK module's source from its
// directory.
const builtinGoSDKModule = `host { directory(path: $builtinGoSDK) { asModuleSource { %s } } }`

// daggerGoSource is what names a dagger/go module source: its repository,
// commit and module.
type daggerGoSource struct {
	CloneRef          string `json:"cloneRef"`
	Commit            string `json:"commit"`
	SourceRootSubpath string `json:"sourceRootSubpath"`
}

func run(ctx context.Context, sdks []string, sdkDigests string, seeds, entrypointSeeds []string, builtinGoSDK, entrypointDaggerGo, legacyDaggerGo, goVersion, platform, out string, sourceDateEpoch int64) error {
	do, closeSession, err := session(ctx)
	if err != nil {
		return err
	}
	defer closeSession()

	results, digests, err := sdkResults(do, sdks, platform)
	if err != nil {
		return err
	}
	if len(seeds) > 0 {
		// The two dagger/gos build side by side: they share what they build
		// alike, and neither waits for the rest of the other's.
		var builds, legacy []string
		var both errgroup.Group
		both.Go(func() (err error) {
			builds, err = goBuildResults(do, seeds, entrypointSeeds, builtinGoSDK, entrypointDaggerGo, goVersion, platform)
			return err
		})
		if legacyDaggerGo != "" {
			// A session serves one module named go, so the other dagger/go
			// has a session of its own. It stays open until the export, which
			// loads its results by their IDs: the engine's, not a session's.
			legacyDo, closeLegacy, err := session(ctx)
			if err != nil {
				return errors.Join(err, both.Wait())
			}
			defer closeLegacy()
			both.Go(func() (err error) {
				legacy, err = legacyGoBuildResults(legacyDo, entrypointSeeds, legacyDaggerGo, goVersion, platform)
				if err != nil {
					return fmt.Errorf("builds with %s: %w", legacyDaggerGo, err)
				}
				return nil
			})
		}
		if err := both.Wait(); err != nil {
			return err
		}
		builds = append(builds, legacy...)
		// The Go builds' golang image is the SDK's too, and the two dagger/gos
		// share what they build alike: each result once.
		for _, id := range builds {
			if !slices.Contains(results, id) {
				results = append(results, id)
			}
		}
	}
	query := `query($results: [ID!]!, $out: String!) { _engineImageBundle(results: $results) { export(path: $out) } }`
	vars := map[string]any{"results": results, "out": out}
	if sourceDateEpoch >= 0 {
		query = `query($results: [ID!]!, $out: String!, $epoch: Int!) { _engineImageBundle(results: $results, sourceDateEpoch: $epoch) { export(path: $out) } }`
		vars["epoch"] = sourceDateEpoch
	}
	if err := do(query, vars, nil); err != nil {
		return fmt.Errorf("export the entries: %w", err)
	}
	raw, err := json.Marshal(digests)
	if err != nil {
		return err
	}
	if err := os.WriteFile(sdkDigests, raw, 0o644); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "engine-image-entries: exported %d results to %s; the built-in SDKs' files are %v\n", len(results), out, digests)
	return nil
}

// queryFunc runs a query with its variables in a session, into data.
type queryFunc = func(query string, vars map[string]any, data any) error

// session opens a session of the engine: its queries, and what closes it. It
// writes no progress, which nobody reads: a query that fails says why in its
// error, and the engine has its own log.
func session(ctx context.Context) (queryFunc, func() error, error) {
	client, err := dagger.Connect(ctx)
	if err != nil {
		return nil, nil, err
	}
	return func(query string, vars map[string]any, data any) error {
		return client.Do(ctx, &dagger.Request{Query: query, Variables: vars}, &dagger.Response{Data: data})
	}, client.Close, nil
}

// sdkResults are the built-in SDKs' files, each -sdk name=path, keyed by
// their content, and the Go toolchain image the Go SDK's container starts
// from, for platform; with each SDK's content digest by name.
func sdkResults(do queryFunc, sdks []string, platform string) ([]string, map[string]string, error) {
	var results []string
	digests := map[string]string{}
	for _, sdk := range sdks {
		name, path, ok := strings.Cut(sdk, "=")
		if !ok || name == "" || path == "" {
			return nil, nil, fmt.Errorf("-sdk %q: want name=path", sdk)
		}
		var files struct {
			Host struct {
				Directory struct {
					ID     string `json:"id"`
					Digest string `json:"digest"`
				} `json:"directory"`
			} `json:"host"`
		}
		// A host directory is keyed by its content: the digest it reports.
		if err := do(`query($path: String!) { host { directory(path: $path) { id digest } } }`, map[string]any{"path": path}, &files); err != nil {
			return nil, nil, fmt.Errorf("the %s SDK's files: %w", name, err)
		}
		dir := files.Host.Directory
		results = append(results, dir.ID)
		digests[name] = dir.Digest
	}
	// The Go SDK's container starts from the Go toolchain image (core/sdk's
	// goSDKContainer), which an image without the Go builds ships too.
	var golang struct {
		Container struct {
			From withID `json:"from"`
		} `json:"container"`
	}
	if err := do(`query($ref: String!, $platform: Platform) { container(platform: $platform) { from(address: $ref) { id } } }`, map[string]any{"ref": distconsts.GoSDKGolangImage, "platform": optional(platform)}, &golang); err != nil {
		return nil, nil, fmt.Errorf("image %s: %w", distconsts.GoSDKGolangImage, err)
	}
	results = append(results, golang.Container.From.ID)
	if digests["go"] == "" {
		return nil, nil, errors.New("no -sdk go: every image ships the Go SDK's files")
	}
	return results, digests, nil
}

// goBuildResults are what Go module runtimes build with, as this session's
// IDs of them: what codegen's archives of each seed read, dagger/go's
// checkout, gobuild's binary and image, and the golang image.
func goBuildResults(do queryFunc, seeds, entrypointSeeds []string, builtinGoSDK, entrypointDaggerGo, goVersion, platform string) ([]string, error) {
	// dagger/go is the Go SDK module's dependency go, as the engine loads it
	// for the SDK, served with it.
	vars := map[string]any{"builtinGoSDK": builtinGoSDK}
	if err := do(`query($builtinGoSDK: String!) { `+fmt.Sprintf(builtinGoSDKModule, "asModule { serve(includeDependencies: true) }")+` }`, vars, nil); err != nil {
		return nil, fmt.Errorf("load the Go SDK module: %w", err)
	}
	// dagger/go's module source, whose checkout the module loads from, and
	// its context directory; and gobuild's binary and the image its calls
	// run in, which dagger/go's dependency gobuild declares as its
	// entrypoint's prebuild and runtimeImage members, as an engine of the
	// image's platform builds and pulls them.
	var mod struct {
		Host struct {
			Directory struct {
				AsModuleSource struct {
					Dependencies []struct {
						daggerGoSource
						ModuleName       string         `json:"moduleName"`
						ID               string         `json:"id"`
						ContextDirectory withID         `json:"contextDirectory"`
						AsModule         daggerGoModule `json:"asModule"`
					} `json:"dependencies"`
				} `json:"asModuleSource"`
			} `json:"directory"`
		} `json:"host"`
	}
	params := "$builtinGoSDK: String!"
	if platform != "" {
		params += ", $platform: Platform"
		vars["platform"] = platform
	}
	if err := do(`query(`+params+`) { `+fmt.Sprintf(builtinGoSDKModule, `dependencies { moduleName id cloneRef commit sourceRootSubpath contextDirectory { id } asModule { `+gobuildMembers(platform)+` } }`)+` }`, vars, &mod); err != nil {
		return nil, fmt.Errorf("dagger/go: %w", err)
	}
	var daggerGo []string
	var gobuild []string
	for _, dep := range mod.Host.Directory.AsModuleSource.Dependencies {
		if dep.ModuleName != "go" {
			continue
		}
		if err := samePin(do, dep.daggerGoSource, entrypointDaggerGo); err != nil {
			return nil, err
		}
		daggerGo = append(daggerGo, dep.ID, dep.ContextDirectory.ID)
		var err error
		if gobuild, err = dep.AsModule.gobuildResults(); err != nil {
			return nil, err
		}
	}
	if len(daggerGo) != 2 {
		return nil, errors.New("dagger/go: the Go SDK module has no dependency go")
	}
	goImage, golang, err := golangImage(do, goVersion, platform)
	if err != nil {
		return nil, err
	}
	// The Go SDK's container starts from the image dagger/go builds in, so
	// the two share it.
	if goImage != distconsts.GoSDKGolangImage {
		return nil, fmt.Errorf("dagger/go builds Go %s in %s, and the Go SDK's container starts from %s (distconsts.GoSDKGolangImage): move them together", goVersion, goImage, distconsts.GoSDKGolangImage)
	}
	// The seeds share what they import alike, such as the standard library,
	// and the tools: each result once.
	var ids []string
	seen := map[string]bool{}
	exportSeeds := func(seeds []string, flags []string) error {
		for _, seed := range seeds {
			seedIDs, err := archiveBuilds(do, seed, goVersion, platform, flags, false)
			if err != nil {
				return fmt.Errorf("seed %s: %w", seed, err)
			}
			for _, id := range seedIDs {
				if !seen[id] {
					seen[id] = true
					ids = append(ids, id)
				}
			}
		}
		return nil
	}
	if err := exportSeeds(seeds, distconsts.GoSDKBuildFlags()); err != nil {
		return nil, err
	}
	// go-sdk's entrypoints build with dagger/go's own flags: they set none.
	if err := exportSeeds(entrypointSeeds, nil); err != nil {
		return nil, err
	}
	testTools, err := testToolResults(do, entrypointDaggerGo, platform)
	if err != nil {
		return nil, err
	}
	return slices.Concat(ids, daggerGo, gobuild, testTools, []string{golang}), nil
}

// daggerGoModule is what an image ships of a dagger/go module's own
// dependencies, as gobuildMembers selects it.
type daggerGoModule struct {
	Dependencies []struct {
		Name         string  `json:"name"`
		Prebuild     *withID `json:"_prebuild"`
		RuntimeImage *withID `json:"_runtimeImage"`
	} `json:"dependencies"`
}

// gobuildMembers selects a daggerGoModule of a module, with the query's
// variable platform when the image's platform is set.
func gobuildMembers(platform string) string {
	arg := ""
	if platform != "" {
		arg = "(platform: $platform)"
	}
	return `dependencies { name _prebuild` + arg + ` { id } _runtimeImage` + arg + ` { id } }`
}

// gobuildResults are gobuild's binary and the image its calls run in.
func (mod daggerGoModule) gobuildResults() ([]string, error) {
	for _, dep := range mod.Dependencies {
		if dep.Name == "gobuild" && dep.Prebuild != nil && dep.RuntimeImage != nil {
			return []string{dep.Prebuild.ID, dep.RuntimeImage.ID}, nil
		}
	}
	return nil, errors.New("gobuild: dagger/go's dependency gobuild declares no prebuild or runtimeImage member")
}

// golangImage is the image the session's dagger/go builds goVersion in, and
// its result for platform.
func golangImage(do queryFunc, goVersion, platform string) (string, string, error) {
	var goImage struct {
		Go struct {
			Image string `json:"image"`
		} `json:"go"`
	}
	if err := do(`query($version: String!) { go(version: $version) { image(version: $version) } }`, map[string]any{"version": goVersion}, &goImage); err != nil {
		return "", "", fmt.Errorf("the golang image: %w", err)
	}
	var golang struct {
		Container struct {
			From withID `json:"from"`
		} `json:"container"`
	}
	if err := do(`query($ref: String!, $platform: Platform) { container(platform: $platform) { from(address: $ref) { id } } }`, map[string]any{"ref": goImage.Go.Image, "platform": optional(platform)}, &golang); err != nil {
		return "", "", fmt.Errorf("image %s: %w", goImage.Go.Image, err)
	}
	return goImage.Go.Image, golang.Container.From.ID, nil
}

// legacyGoBuildResults are what a module that go-sdk generated for daggerGo,
// a dagger/go module ref, builds with, as goBuildResults' are for the
// dagger/go of the image, in a session that serves no other dagger/go.
func legacyGoBuildResults(do queryFunc, seeds []string, daggerGo, goVersion, platform string) ([]string, error) {
	vars := map[string]any{"ref": daggerGo}
	if err := do(`query($ref: String!) { moduleSource(refString: $ref) { asModule { serve(includeDependencies: true) } } }`, vars, nil); err != nil {
		return nil, fmt.Errorf("load the module: %w", err)
	}
	var mod struct {
		ModuleSource struct {
			ID               string         `json:"id"`
			ContextDirectory withID         `json:"contextDirectory"`
			AsModule         daggerGoModule `json:"asModule"`
		} `json:"moduleSource"`
	}
	params := "$ref: String!"
	if platform != "" {
		params += ", $platform: Platform"
		vars["platform"] = platform
	}
	if err := do(`query(`+params+`) { moduleSource(refString: $ref) { id contextDirectory { id } asModule { `+gobuildMembers(platform)+` } } }`, vars, &mod); err != nil {
		return nil, err
	}
	gobuild, err := mod.ModuleSource.AsModule.gobuildResults()
	if err != nil {
		return nil, err
	}
	_, golang, err := golangImage(do, goVersion, platform)
	if err != nil {
		return nil, err
	}
	ids := append([]string{mod.ModuleSource.ID, mod.ModuleSource.ContextDirectory.ID, golang}, gobuild...)
	for _, seed := range seeds {
		seedIDs, err := archiveBuilds(do, seed, goVersion, platform, nil, true)
		if err != nil {
			return nil, fmt.Errorf("seed %s: %w", seed, err)
		}
		ids = append(ids, seedIDs...)
	}
	return ids, nil
}

// testToolResults are the programs dagger/go runs the tests of every project
// with, for platform: otelgotest, which runs a test binary, and
// go-test-report, which reads its report. Its dependency gomod builds them.
func testToolResults(do queryFunc, daggerGo, platform string) ([]string, error) {
	repo, commit, ok := strings.Cut(daggerGo, "@")
	if !ok {
		return nil, fmt.Errorf("dagger/go %q: want a ref with a version", daggerGo)
	}
	if err := do(`query($ref: String!) { moduleSource(refString: $ref) { asModule { serve } } }`, map[string]any{"ref": repo + "/gomod@" + commit}, nil); err != nil {
		return nil, fmt.Errorf("load gomod: %w", err)
	}
	if platform == "" {
		var host struct {
			DefaultPlatform string `json:"defaultPlatform"`
		}
		if err := do(`{ defaultPlatform }`, nil, &host); err != nil {
			return nil, err
		}
		platform = host.DefaultPlatform
	}
	var tools struct {
		Gomod struct {
			Otelgotest   withID `json:"otelgotest"`
			GoTestReport withID `json:"goTestReport"`
		} `json:"gomod"`
	}
	if err := do(`query($platform: String!) { gomod { otelgotest(platform: $platform) { id } goTestReport(platform: $platform) { id } } }`, map[string]any{"platform": platform}, &tools); err != nil {
		return nil, fmt.Errorf("the test tools: %w", err)
	}
	return []string{tools.Gomod.Otelgotest.ID, tools.Gomod.GoTestReport.ID}, nil
}

// samePin fails unless go-sdk's entrypoints build with the dagger/go the
// built-in Go SDK module depends on, builtin: the same repository, commit and
// module. One engine session serves one dagger/go, and its builds are the
// ones both seeds export, so a go-sdk module building with another would
// find none of them.
func samePin(do queryFunc, builtin daggerGoSource, entrypointDaggerGo string) error {
	var res struct {
		ModuleSource daggerGoSource `json:"moduleSource"`
	}
	if err := do(`query($pin: String!) { moduleSource(refString: $pin) { cloneRef commit sourceRootSubpath } }`, map[string]any{"pin": entrypointDaggerGo}, &res); err != nil {
		return fmt.Errorf("go-sdk's dagger/go %s: %w", entrypointDaggerGo, err)
	}
	if res.ModuleSource != builtin {
		return fmt.Errorf("go-sdk's entrypoints build with dagger/go %s (go-sdk's versions.toml daggerGo), and the built-in Go SDK module with %s@%s (sdk/go/runtime/dagger-module.toml): the image's builds serve both only when the two pins name the same dagger/go, so move them together", entrypointDaggerGo, builtin.CloneRef, builtin.Commit)
	}
	return nil
}

// archiveBuilds is what codegen's archives of the Go module in seed read
// from the cache, as this session's IDs of them: archiveBuilds of its root
// package, its dependencies alone, without tests, at goVersion with flags,
// or with dagger/go's own when flags is nil. packTool is whether the session's
// dagger/go is one before v0.7.2, whose builds also run Go's pack tool, which
// it builds.
func archiveBuilds(do queryFunc, seed, goVersion, platform string, flags []string, packTool bool) ([]string, error) {
	var ws struct {
		Host struct {
			Directory struct {
				AsWorkspace struct {
					ID string `json:"id"`
				} `json:"asWorkspace"`
			} `json:"directory"`
		} `json:"host"`
	}
	if err := do(`query($path: String!) { host { directory(path: $path) { asWorkspace { id } } } }`,
		map[string]any{"path": seed}, &ws); err != nil {
		return nil, fmt.Errorf("workspace: %w", err)
	}
	var builds struct {
		Go struct {
			Module struct {
				ArchiveBuilds struct {
					Builds         []withID `json:"builds"`
					Downloads      []withID `json:"downloads"`
					Tool           withID   `json:"tool"`
					ManifestTool   withID   `json:"manifestTool"`
					ManifestSource withID   `json:"manifestSource"`
					Tools          *withID  `json:"tools"`
					HelperBinary   withID   `json:"helperBinary"`
				} `json:"archiveBuilds"`
			} `json:"module"`
		} `json:"go"`
	}
	vars := map[string]any{"ws": ws.Host.Directory.AsWorkspace.ID, "version": goVersion}
	flagsArg, flagsVar := "", ""
	if flags != nil {
		flagsArg, flagsVar = ", buildFlags: $flags", ", $flags: [String!]!"
		vars["flags"] = flags
	}
	platformArg, platformVar := "", ""
	if platform != "" {
		platformArg, platformVar = ", platform: $platform", ", $platform: String"
		vars["platform"] = platform
	}
	toolsField := ""
	if packTool {
		toolsField = "tools { id }"
	}
	if err := do(`query($ws: ID!, $version: String!`+flagsVar+platformVar+`) {
		go(version: $version`+flagsArg+`) {
			module(ws: $ws, path: ".", findUp: false) {
				archiveBuilds(ws: $ws, dependencies: true, packages: ["."], noTests: true`+platformArg+`) {
					builds { id }
					downloads { id }
					tool { id }
					manifestTool { id }
					manifestSource { id }
					`+toolsField+`
					helperBinary { id }
				}
			}
		}
	}`, vars, &builds); err != nil {
		return nil, fmt.Errorf("archive builds: %w", err)
	}
	// Each result's ID is taken here, in this session: the archive builds
	// are results, and their IDs this session's handles to them.
	got := builds.Go.Module.ArchiveBuilds
	if len(got.Builds) == 0 {
		return nil, errors.New("archive builds: none")
	}
	var ids []string
	for _, list := range [][]withID{got.Builds, got.Downloads, {got.Tool, got.ManifestTool, got.ManifestSource, got.HelperBinary}} {
		for _, r := range list {
			ids = append(ids, r.ID)
		}
	}
	if got.Tools != nil {
		ids = append(ids, got.Tools.ID)
	}
	return ids, nil
}

// optional is v as a nullable argument: null when empty.
func optional(v string) any {
	if v == "" {
		return nil
	}
	return v
}
