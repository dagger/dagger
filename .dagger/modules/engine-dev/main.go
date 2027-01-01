package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"dagger.io/dagger/core"
	"github.com/dagger/dagger/util/parallel"
	"golang.org/x/mod/semver"
	"golang.org/x/sync/errgroup"

	"dagger/engine-dev/internal/dagger"
	clidev "dagger/engine-dev/internal/dagger/clients/cli-dev"
	"dagger/engine-dev/internal/dagger/clients/wolfi"
)

func New(
	ctx context.Context,
	// The workspace that holds the engine's source
	ws *dagger.Workspace,
	// The default address range of Service, and the range of the engine that
	// makes the image entries: 10.<subnetNumber>.0.0/16. Change it when the
	// engine that runs this module uses that range, as a dev engine does.
	// +default=90
	subnetNumber int,
	// A docker config file with credentials to install on clients,
	// to ensure they can access private registries
	// +optional
	clientDockerConfig *dagger.Secret,
	// Git commit to stamp the engine and the CLI with. Without one they are
	// built unstamped: engine-dev doesn't read the workspace's Git repository,
	// so builds from different commits of the same source are the same builds.
	// A build that is shipped or deployed, such as a publish or an export of
	// an engine or a CLI, is stamped only when its commit is given here.
	// +optional
	vcsCommit string,
	// Whether the tree of vcsCommit had uncommitted changes
	// +optional
	vcsDirty bool,
) (*EngineDev, error) {
	goSDK, err := goSDK(ctx, ws)
	if err != nil {
		return nil, fmt.Errorf("the workspace's go-sdk: %w", err)
	}
	return &EngineDev{
		GoSDK:              goSDK,
		VCSCommit:          vcsCommit,
		VCSDirty:           vcsDirty,
		Source:             ws.Directory("/", dagger.WorkspaceDirectoryOpts{Exclude: engineSourceExclude}),
		SubnetNumber:       subnetNumber,
		ClientDockerConfig: clientDockerConfig,
	}, nil
}

// engineSourceExclude filters a repository down to what the engine, its CLI and
// the built-in SDKs' files are built from, so that a check that holds the
// engine's source is the same check after an edit to anything else. The tests
// run in a source of their own (engine-tests' testSourceExclude).
// go-client-dev's engineSourceExclude copies this filter; keep them in sync.
//
// No .git: tests run their clients inside the source they run in, and a .git
// there would make every client a workspace client sharing one dagger.lock.
// CI's remote workspace has no .git either. Stamped binaries get their VCS
// info from vcsCommit instead.
var engineSourceExclude = []string{
	"*",
	"!go.mod",
	"!go.sum",
	"!core",
	"!engine",
	"!util",
	"!network",
	"!dagql",
	"!analytics",
	"!auth",
	"!cmd",
	"!internal",
	// Tests, their data and their fixtures, which no build reads.
	"core/integration",
	"dagql/idtui/viztest",
	"**/*_test.go",
	"**/testdata",
	// cmd/codegen embeds this directory whole. (With /**: a negated directory
	// that no pattern excluded does not bring its files back.)
	"!cmd/codegen/generator/typescript/templates/src/**",
	// The SDKs built into the engine's image, whole.
	"!sdk/go",
	"!sdk/python",
	"!sdk/typescript",
	"sdk/**/examples",
}

// goSDK is go-sdk's tree at the commit the workspace's module go-sdk pins
// (dagger.toml): the go-sdk this repository's own Go modules are generated
// with. Only the Go builds of an image's entries use it, so a workspace without
// the module, such as a tree older than it, gives nil and fails only those. A
// module that can't be read is an error: the engine-dev made of a nil would be
// cached, and fail them after it can be read again.
func goSDK(ctx context.Context, ws *dagger.Workspace) (*dagger.Directory, error) {
	modules, err := ws.Modules(ctx)
	if err != nil {
		return nil, err
	}
	for _, module := range modules {
		name, err := module.Name(ctx)
		if err != nil {
			return nil, err
		}
		if name != "go-sdk" {
			continue
		}
		source, err := module.Source(ctx)
		if err != nil {
			return nil, err
		}
		return core.NewModuleSource(source).ContextDirectory().Sync(ctx)
	}
	return nil, nil
}

// builder builds the engine's source, stamped with dev's commit.
func (dev *EngineDev) builder() *Builder {
	return newBuilder(dev.Source, dev.VCSCommit, dev.VCSDirty)
}

// cli builds the CLI of the engine's source for version, stamped as the
// engine is.
func (dev *EngineDev) cli(version string) *clidev.CLIDev {
	return clidev.New(clidev.CLIDevOpts{
		Source:    dev.CLISource(),
		Version:   version,
		VCSCommit: dev.VCSCommit,
		VCSDirty:  dev.VCSDirty,
	})
}

// Builds the engine and the CLI from the workspace's source, and runs them:
// the engine container, an engine service, and client containers of it
type EngineDev struct {
	// The source the engine is built from
	Source *dagger.Directory

	EngineConfig []string // +private
	SubnetNumber int      // +private
	EBPFProgs    []string // +private
	// The variables of WithEnvVariable, each as name=value.
	EnvVariables []string // +private
	// The services of WithServiceBinding.
	ServiceBindings []serviceBinding // +private

	ImageEntries       bool           // +private
	LegacyEntries      bool           // +private
	ClientDockerConfig *dagger.Secret // +private

	GoSDK     *dagger.Directory // +private
	VCSCommit string            // +private
	VCSDirty  bool              // +private
}

// serviceBinding is a service that the engine service reaches by an alias.
type serviceBinding struct {
	Alias   string
	Service *dagger.Service
}

// The default address range of Service, such as 10.90.0.0/16
func (dev *EngineDev) NetworkCidr() string {
	return fmt.Sprintf("10.%d.0.0/16", dev.SubnetNumber)
}

// Enable eBPF programs in the engine
func (dev *EngineDev) WithEBPFProgs(
	// The programs' names, such as ovl_inuse
	names []string,
) *EngineDev {
	dev.EBPFProgs = append(dev.EBPFProgs, names...)
	return dev
}

// Add a table to the engine's configuration file, engine.toml. A table added
// again replaces the first.
func (dev *EngineDev) WithEngineConfig(
	// The table's name, such as registry."docker.io"
	key string,
	// The table's lines, such as mirrors = ["mirror.gcr.io"]
	value string,
) *EngineDev {
	dev.EngineConfig = append(dev.EngineConfig, key+"="+value)
	return dev
}

// Set an environment variable in the engine container
func (dev *EngineDev) WithEnvVariable(
	// The variable's name
	name string,
	// The variable's value
	value string,
) *EngineDev {
	dev.EnvVariables = append(dev.EnvVariables, name+"="+value)
	return dev
}

// Bind a service to the engine service that Service creates. The engine
// reaches it by its alias, as it reaches a registry it pulls from.
func (dev *EngineDev) WithServiceBinding(
	// The hostname the engine reaches the service by
	alias string,
	// The service to bind
	service *dagger.Service,
) *EngineDev {
	dev.ServiceBindings = append(dev.ServiceBindings, serviceBinding{Alias: alias, Service: service})
	return dev
}

// Build the engine with the Go builds its image's entries ship, as a release
// does. An engine of the image's own build makes them (imageEntries). An
// engine built without ships only the client payloads in its entries.
func (dev *EngineDev) WithImageEntries() *EngineDev {
	dev.ImageEntries = true
	return dev
}

// withReleaseEntries is WithImageEntries with the entries only a release's
// images ship: the builds of legacyDaggerGo too, which the images of tests and
// development don't need and take longer to make.
func (dev *EngineDev) withReleaseEntries() *EngineDev {
	release := *dev
	release.ImageEntries, release.LegacyEntries = true, true
	return &release
}

// legacyDaggerGo is dagger/go v0.6.1, which go-sdk v1.11.0 to v1.16.0 write
// into the modules they generate, where it stays until a module is generated
// again. A release's image ships its builds beside those of the dagger/go it
// builds with, which match none of them, so that the first call of such a
// module doesn't build what it needs from nothing.
const legacyDaggerGo = "github.com/dagger/go@f69d10fa111c67caf715581f36918ccf72bb0dc0"

// Build the engine container
func (dev *EngineDev) Container(
	ctx context.Context,

	// The platform to build for. Default: the platform of the engine that
	// runs this build
	// +optional
	platform dagger.Platform,
	// Add the NVIDIA driver and container toolkit, for GPU support (amd64
	// only)
	// +optional
	gpuSupport bool,
	// The release version to build as, such as v1.0.0. Default: a
	// development build of the commit
	// +optional
	version string,
) (_ *dagger.Container, rerr error) {
	builder := dev.builder()
	if platform != "" {
		builder = builder.withPlatform(platform)
	}
	if gpuSupport {
		builder = builder.withGPUSupport()
	}
	// What the image holds builds side by side: the tools, the engine's
	// binaries, the CLI and the client payloads. Nothing below waits for one
	// of them to build before asking for the next, and the order they finish
	// in doesn't change the image's layers. One that fails cancels the rest.
	builds, ctx := errgroup.WithContext(ctx)
	defer func() {
		// The group's error comes first: what failed otherwise may only have
		// been canceled by it.
		if err := builds.Wait(); err != nil {
			rerr = err
		}
	}()
	base, err := dev.engineBase(ctx, builds, builder)
	if err != nil {
		return nil, err
	}
	// The client payloads reach the engine only through its image's
	// entries, so every image ships them, made for its platform.
	payloads, err := builder.clientPayloads(ctx)
	if err != nil {
		return nil, err
	}
	// Making the entries is what reads the payloads: build them now, not
	// when that starts.
	for _, payload := range payloads {
		builds.Go(func() error {
			_, err := payload.Dir.Sync(ctx)
			return err
		})
	}
	// The entries are made by an engine of this build that runs here, for
	// the image's platform: an engine runs its own platform's binaries, and
	// every build the entries hold compiles for any platform. So it needs no
	// emulators, and doesn't wait for them to build.
	native := dev.builder().withoutEmulators()
	// The image's engine and its CLI build while the entries are made, and
	// nothing in them waits for the entries.
	engine := dev.withEngine(ctx, builds, base, builder, platform, version)
	builds.Go(func() error {
		_, err := engine.Sync(ctx)
		return err
	})
	entries, digests, err := dev.imageEntries(ctx, builds, native, builder.Platform(), payloads, dev.ImageEntries)
	if err != nil {
		return nil, fmt.Errorf("engine image entries: %w", err)
	}
	// The entries go under the binaries a commit changes and over
	// everything else: first their blobs, which change only when what they
	// hold does, then the bundle that names them, which differs at every
	// build.
	ctr := base.
		WithDirectory(settings.EngineContainerImageEntriesDir, entries.WithoutFile(imageEntriesBundleFile)).
		WithFile(path.Join(settings.EngineContainerImageEntriesDir, imageEntriesBundleFile), entries.File(imageEntriesBundleFile))
	ctr = dev.withEngine(ctx, nil, ctr, builder, platform, version)
	for _, payload := range payloads {
		for _, name := range payload.EnvNames {
			ctr = ctr.WithEnvVariable(name, digests[payload.Name])
		}
	}
	// The variables of WithEnvVariable are set last: they change no layer
	// below them, and the engine that makes the entries runs without them.
	for _, variable := range dev.EnvVariables {
		name, value, _ := strings.Cut(variable, "=")
		ctr = ctr.WithEnvVariable(name, value)
	}
	// The version is set after everything else, so that a commit's image and
	// the image of a release tag on it share every layer but the CLI's.
	if version != "" {
		ctr = ctr.WithAnnotation(versionAnnotation, version)
	}
	return ctr, nil
}

// imageEntriesBundleFile is the bundle in an image's entries, beside the
// blobs it names (core/schema's EngineImageBundleFile).
const imageEntriesBundleFile = "bundle.json"

// engine is the engine container builder builds, without the entries its
// image ships. Its binaries' platforms are checked in checks, which the
// caller waits for.
func (dev *EngineDev) engine(ctx context.Context, checks *errgroup.Group, builder *Builder, platform dagger.Platform, version string) (*dagger.Container, error) {
	base, err := dev.engineBase(ctx, checks, builder)
	if err != nil {
		return nil, err
	}
	return dev.withEngine(ctx, checks, base, builder, platform, version), nil
}

// engineBase is the engine container builder builds, with its configuration,
// without the binaries a commit of the source changes (withEngine). It is
// built in checks, unless nil: what else goes in the image is added by a call
// that waits for each file it adds first.
func (dev *EngineDev) engineBase(ctx context.Context, checks *errgroup.Group, builder *Builder) (*dagger.Container, error) {
	cfg, err := generateConfig()
	if err != nil {
		return nil, err
	}
	engineTOML, err := generateEngineTOML(dev.EngineConfig)
	if err != nil {
		return nil, err
	}
	entrypoint, err := generateEntrypoint()
	if err != nil {
		return nil, err
	}

	ctr, err := builder.engineBase(ctx, checks)
	if err != nil {
		return nil, err
	}
	for _, prog := range dev.EBPFProgs {
		ctr = ctr.WithEnvVariable("DAGGER_EBPF_PROG_"+strings.ToUpper(prog), "y")
	}

	ctr = ctr.
		WithFile(engineJSONPath, cfg).
		WithFile(engineTOMLPath, engineTOML).
		WithFile(engineEntrypointPath, entrypoint).
		WithEntrypoint([]string{filepath.Base(engineEntrypointPath)})
	if checks != nil {
		checks.Go(func() error {
			_, err := ctr.Sync(ctx)
			return err
		})
	}
	return ctr, nil
}

// withEngine is ctr with the binaries a commit of the source changes: the
// engine's (builder's withEngineBinaries), then the CLI. They are the image's
// last layers, so that an image of another commit shares every layer below
// them.
func (dev *EngineDev) withEngine(ctx context.Context, checks *errgroup.Group, ctr *dagger.Container, builder *Builder, platform dagger.Platform, version string) *dagger.Container {
	cli := dev.cli(version).Binary(clidev.CLIDevBinaryOpts{
		Platform: platform,
	})
	return builder.withEngineBinaries(ctx, checks, ctr).
		WithFile(settings.DaggerCLIPath, cli).
		WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", settings.DefaultEngineSockAddr)
}

// imageEntries are the cache entries an engine image of platform ships, which
// the engine merges at start, and the content digest of each client payload
// by its name. They are the client payloads, payloads, and the Go SDK's
// container made from the Go client payload; and with goBuilds, what Go
// module runtimes build with: the builds of the standard library and of what
// generated Go module code imports, the built-in Go SDK's
// (goImageEntriesSeed) and go-sdk's (goSDKImageEntriesSeed), gobuild's
// binary, which dagger/go builds every runtime with, and what a fresh engine
// would fetch to build with them (dagger/go's tree and the two images the
// builds run in). dagger/go declares each build as made for the platform it
// compiles for (Directory.withPlatform), so an engine of the image's
// platform finds the builds made for it here.
//
// An engine of the image's own build makes them, inside one exec, on state of
// its own (withSeedEngine): whatever the engine running this build holds is
// never exported, and a remote cache's offers, which carry keys the image's
// engine refuses at start, never reach the image. With the Go builds, that
// engine starts holding the entries of the release the engine running this
// build is (releaseEntries), platform's and its own platform's, and builds
// whatever they don't hold; what it takes from them through an equivalent
// result it exports under its own recipe or with its contents. It exports
// only what it is asked for, so none of its own platform's entries reach
// another platform's image. builder builds what runs here.
func (dev *EngineDev) imageEntries(ctx context.Context, checks *errgroup.Group, builder *Builder, platform string, payloads []clientPayload, goBuilds bool) (*dagger.Directory, map[string]string, error) {
	engine, err := dev.engine(ctx, checks, builder, "", "")
	if err != nil {
		return nil, nil, err
	}
	ctr, exporter, err := dev.entriesTool(ctx, builder, engine, platform, payloads, goBuilds)
	if err != nil {
		return nil, nil, err
	}
	var seeds []seedEntries
	if goBuilds {
		seeds = append(seeds, releaseEntries(ctx, platform))
		// dagger/go's own programs run on the platform of the engine here, and
		// only that platform's image ships them built for it.
		if host := builder.Platform(); host != platform {
			seeds = append(seeds, releaseEntries(ctx, host))
		}
	}
	const out = "/entries"
	const payloadDigests = "/sdk-digests.json"
	ran := dev.withSeedEngine(ctr, seeds, append(exporter, "-out", out, "-sdk-digests", payloadDigests))
	if err := entriesExported(ctx, ran, exporter); err != nil {
		return nil, nil, err
	}
	raw, err := ran.File(payloadDigests).Contents(ctx)
	if err != nil {
		return nil, nil, err
	}
	digests := map[string]string{}
	if err := json.Unmarshal([]byte(raw), &digests); err != nil {
		return nil, nil, fmt.Errorf("the client payloads' digests: %w", err)
	}
	for _, payload := range payloads {
		if digests[payload.Name] == "" {
			return nil, nil, fmt.Errorf("the client payloads' digests name none for %s", payload.Name)
		}
	}
	return ran.Directory(out), digests, nil
}

// entriesTool is client with what cmd/engine-image-entries needs to make an
// image of platform's entries, with the client payloads, payloads, and with
// goBuilds the Go builds, on the engine client is a client of, and the
// command that makes them, but for its -out and -sdk-digests. builder builds
// what runs here.
func (dev *EngineDev) entriesTool(ctx context.Context, builder *Builder, client *dagger.Container, platform string, payloads []clientPayload, goBuilds bool) (*dagger.Container, []string, error) {
	client = client.
		WithMountedFile("/usr/local/bin/engine-image-entries", builder.imageEntriesBinary())
	exporter := []string{"engine-image-entries",
		"-go-version", settings.GolangVersion,
		"-platform", platform,
		// The entries' blobs carry their files dated as the image's
		// layers are, so that the same files make the same blobs in every
		// build.
		"-source-date-epoch", strconv.Itoa(imageSourceDateEpoch),
	}
	for _, payload := range payloads {
		path := "/builtin-sdks/" + payload.Name
		client = client.WithMountedDirectory(path, payload.Dir)
		exporter = append(exporter, "-sdk", payload.Name+"="+path)
	}
	if !goBuilds {
		return client, exporter, nil
	}
	seed, err := builder.goImageEntriesSeed(ctx)
	if err != nil {
		return nil, nil, err
	}
	if dev.GoSDK == nil {
		return nil, nil, errors.New("the workspace has no module go-sdk, which the Go image entries are made with")
	}
	goSDKVersions, err := readGoSDKVersions(ctx, dev.GoSDK)
	if err != nil {
		return nil, nil, err
	}
	seedGoSDK, err := builder.goSDKImageEntriesSeed(ctx, dev.GoSDK, goSDKVersions.DefaultTarget)
	if err != nil {
		return nil, nil, err
	}
	client = client.
		WithMountedDirectory("/seed", seed).
		WithMountedDirectory("/seed-go-sdk", seedGoSDK).
		WithMountedDirectory("/builtin-go-sdk", dev.Source.Directory("sdk/go/runtime"))
	if dev.LegacyEntries {
		exporter = append(exporter, "-legacy-dagger-go", legacyDaggerGo)
	}
	return client, append(exporter,
		"-seed", "/seed",
		"-entrypoint-seed", "/seed-go-sdk",
		"-builtin-go-sdk", "/builtin-go-sdk",
		"-entrypoint-dagger-go", goSDKVersions.DaggerGo,
	), nil
}

// seedEntries are the entries an engine that makes an image's entries starts
// holding, as its own image's (entries), or why it starts without any (none).
type seedEntries struct {
	entries *dagger.Directory
	none    string
}

// releaseEntriesPath is where the engine that makes an image's entries finds
// the release's entries it may start holding.
const releaseEntriesPath = "/release-entries"

// releaseEntries are the entries the image of the release the engine running
// this build is ships for platform: what that engine started from. They hold
// the Go builds of the release's dagger/go, which the builds of another
// dagger/go mostly find through equivalent results. When that engine is no
// release, or its image ships no entries, there are none, and why.
func releaseEntries(ctx context.Context, platform string) seedEntries {
	version, err := core.Version(ctx)
	if err != nil {
		return seedEntries{none: fmt.Sprintf("the engine running this build has no version: %v", err)}
	}
	tag, _, _ := strings.Cut(version, "+")
	if !releaseVersion(tag) {
		return seedEntries{none: fmt.Sprintf("the engine running this build, %s, is no release", version)}
	}
	image := engineImageRepo + ":" + tag
	entries, err := core.NewContainer(dagger.ContainerOpts{Platform: dagger.Platform(platform)}).
		From(image).
		Directory(settings.EngineContainerImageEntriesDir).
		Sync(ctx)
	if err != nil {
		return seedEntries{none: fmt.Sprintf("no entries from %s: %s", image, firstLine(err.Error()))}
	}
	return seedEntries{entries: entries}
}

// engineImageRepo is where releases' engine images are.
const engineImageRepo = "registry.dagger.io/engine"

// releaseVersion reports whether version has the shape of a release's tag,
// such as v0.19.1 or v1.0.0-beta.27, rather than of a build from source
// between releases. A build whose version is a release's tag with build
// metadata, as an engine built from that release's source reports, starts
// from that release's entries too: they are only what its builds can find.
func releaseVersion(version string) bool {
	if !semver.IsValid(version) || semver.Build(version) != "" {
		return false
	}
	pre := semver.Prerelease(version)
	if pre == "" {
		return true
	}
	kind, n, ok := strings.Cut(strings.TrimPrefix(pre, "-"), ".")
	if !ok || (kind != "alpha" && kind != "beta" && kind != "rc") {
		return false
	}
	_, err := strconv.Atoi(n)
	return err == nil
}

// firstLine is s up to its first newline.
func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// withSeedEngine is ctr, a container of an engine's build, after an exec
// that starts that engine, runs cmd as its client once it listens, and stops
// it. The engine's state is a temporary mount on the outer engine's disk: a
// plain directory there, so the engine inside can put its overlays on it, and
// no output of the exec, so nothing keeps or uploads the state, which is
// removed once the exec ends. The engine starts holding the entries of each of
// seeds as its own image's when ctr's engine-image-entries finds their bundle
// of the version it merges. It starts without the others, or without any, and
// says why.
func (dev *EngineDev) withSeedEngine(ctr *dagger.Container, seeds []seedEntries, cmd []string) *dagger.Container {
	var none []string
	for i, seed := range seeds {
		if seed.entries != nil {
			ctr = ctr.WithMountedDirectory(fmt.Sprintf("%s/%d", releaseEntriesPath, i), seed.entries, core.ContainerWithMountedDirectoryOpts{ReadOnly: true})
		} else {
			none = append(none, seed.none)
		}
	}
	if len(none) > 0 {
		ctr = ctr.WithEnvVariable("SEED_ENTRIES_NONE", strings.Join(none, "; "))
	}
	return ctr.
		WithEnvVariable("_EXPERIMENTAL_DAGGER_CLI_BIN", settings.DaggerCLIPath).
		WithMountedTemp(settings.EngineDefaultStateDir, core.ContainerWithMountedTempOpts{Disk: true}).
		WithExec(
			withoutOuterSession(append([]string{
				"sh", "-c", seedEngineScript, "seed-engine",
				// Its network is the default one of Service: it runs
				// beside an engine service, in a container of the engine
				// that runs this build, never inside one.
				dev.NetworkCidr(),
				settings.EngineContainerImageEntriesDir,
				strings.TrimPrefix(settings.DefaultEngineSockAddr, "unix://"),
			}, cmd...)...),
			dagger.ContainerWithExecOpts{InsecureRootCapabilities: true},
		)
}

// seedEngineScript starts the container's engine on network $1, waits until
// its socket, $3, is there, runs the rest of its arguments as its client, and
// stops the engine. The engine starts holding the releases' entries mounted
// below releaseEntriesPath as its own image's, at $2, where an overlay shows
// the blobs of them all beside the bundle of each, when engine-image-entries
// finds the bundle of the version it merges. The engine's log goes to the
// exec's stderr as it is written, so the exec's output holds it whether the
// exec succeeds, fails or is cancelled.
const seedEngineScript = `set -eu
network_cidr=$1 entries=$2 socket=$3
shift 3
# The bundles, each under a name of its own, over the blobs of them all.
bundles=$(mktemp -d)
releases=
for release in ` + releaseEntriesPath + `/*; do
	[ -d "$release" ] || continue
	if engine-image-entries -check-bundle "$release/bundle.json"; then
		cp "$release/bundle.json" "$bundles/bundle${releases:+-${release##*/}}.json"
		releases=$releases:$release
	else
		echo "starting without a release's entries, $release" >&2
	fi
done
if [ -n "$releases" ]; then
	mkdir -p "$entries"
	if mount -t overlay overlay -o "ro,lowerdir=$bundles$releases" "$entries"; then
		echo "starting from the release's entries, $(ls "$bundles" | tr '\n' ' ')" >&2
	else
		echo "starting without a release's entries: can't mount them as an overlay" >&2
	fi
fi
if [ -n "${SEED_ENTRIES_NONE:-}" ]; then
	echo "starting without a release's entries: $SEED_ENTRIES_NONE" >&2
fi
# Its bridge is the name and "0": at most 15 characters.
dagger-entrypoint.sh --network-name dagger-seed --network-cidr "$network_cidr" >&2 &
engine=$!
stop() {
	kill "$engine" 2>/dev/null || :
	wait "$engine" 2>/dev/null || :
}
failed() {
	echo "$1" >&2
	stop
	exit 1
}
started=$(date +%s)
until [ -S "$socket" ]; do
	kill -0 "$engine" 2>/dev/null || failed "the engine exited before it listened"
	[ $(($(date +%s) - started)) -lt 120 ] || failed "the engine didn't listen within 120 s"
	sleep 0.1
done
"$@" || failed "$1 exited $?"
stop
`

// entriesExported is nil when ran, an exec that makes an image's entries
// with exporter, succeeded, and otherwise says why it didn't, such as dagger/go
// unreachable at the Go SDK module's dependency, rather than only its exit code.
// ran expects success: a run that fails is an error, which isn't cached, so a
// later build runs the exporter again rather than being served the failure.
func entriesExported(ctx context.Context, ran *dagger.Container, exporter []string) error {
	_, err := ran.Sync(ctx)
	var execErr *dagger.ExecError
	if errors.As(err, &execErr) {
		return fmt.Errorf("make the engine image's entries, with %s (exit code %d):\n%s", strings.Join(exporter, " "), execErr.ExitCode, tailLines(execErr.Stdout+"\n"+execErr.Stderr, 40))
	}
	return err
}

// tailLines keeps the last n lines of s.
func tailLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) <= n {
		return strings.Join(lines, "\n")
	}
	return fmt.Sprintf("… (%d earlier lines omitted) …\n", len(lines)-n) + strings.Join(lines[len(lines)-n:], "\n")
}

// The entries an engine image ships can be made again on the state an
// earlier making left after a prune cut part of it, as a later release's
// making does: an engine of this build makes them, prunes its cache to half
// its size, least recently used first, and makes them again. The two makings
// ship the same blobs, those of results the prune cut and the engine made
// again among them: the next image's build, on an engine of its own, then
// makes the same blobs for every result its commit leaves alone, and a host
// that holds one image pulls only what the next one changed. ReleaseDryRun
// checks it.
func (dev *EngineDev) ImageEntriesAfterPrune(ctx context.Context) (rerr error) {
	builder := dev.builder()
	checks, ctx := errgroup.WithContext(ctx)
	defer func() {
		if err := checks.Wait(); err != nil {
			rerr = err
		}
	}()
	engine, err := dev.engine(ctx, checks, builder, "", "")
	if err != nil {
		return err
	}
	payloads, err := builder.clientPayloads(ctx)
	if err != nil {
		return err
	}
	// An engine of this build, on state of its own, which it prunes.
	ctr, exporter, err := dev.entriesTool(ctx, builder, engine, builder.Platform(), payloads, true)
	if err != nil {
		return err
	}
	ran := dev.withSeedEngine(ctr, nil, append([]string{"sh", "-c", `set -e
"$@" -out /entries-before -sdk-digests /sdk-digests-before.json
size=$(echo '{ engine { localCache { entrySet { diskSpaceBytes } } } }' | dagger query | grep -o '"diskSpaceBytes": *[0-9]*' | grep -o '[0-9]*$')
half=$((size / 2 / 1048576))MB
echo "pruning the cache of $size bytes to $half"
echo "{ engine { localCache { prune(maxUsedSpace: \"$half\", targetSpace: \"$half\") } } }" | dagger query
"$@" -out /entries -sdk-digests /sdk-digests.json
ls /entries-before/blobs/sha256 > /blobs-before
ls /entries/blobs/sha256 > /blobs
differ=$(comm -3 /blobs-before /blobs)
if [ -n "$differ" ]; then
	echo "the two makings ship different blobs: $(wc -l < /blobs-before) before the prune, $(wc -l < /blobs) after, these in one only (first column before, second after):"
	echo "$differ" | head -40
	exit 1
fi
echo "the two makings ship the same $(wc -l < /blobs) blobs"
`, "sh"}, exporter...))
	return entriesExported(ctx, ran, exporter)
}

// The build steps that have built to different bytes before build to the
// same bytes when they run twice: QEMU's emulators and the Go and Python
// client payloads. Two engines that each build the image then hold the same
// image, and the cache can serve what one built on it to the other.
// ReleaseDryRun checks it.
func (dev *EngineDev) ReproducibleBuild(ctx context.Context) error {
	builder := dev.builder()
	// The qemu and python-client-payload modules check their own builds.
	// The checks run apart and none stops another, so one error names all
	// the builds that differ.
	checks := []func(context.Context) error{
		builder.qemuReproducible,
		builder.pythonClientPayloadReproducible,
		builder.goClientPayloadReproducible,
	}
	errs := make([]error, len(checks))
	var wg sync.WaitGroup
	for i, check := range checks {
		wg.Go(func() { errs[i] = check(ctx) })
	}
	wg.Wait()
	return errors.Join(errs...)
}

// goClientPayloadReproducible fails if two separate builds of the Go client
// payload differ, and names the files that do.
func (build *Builder) goClientPayloadReproducible(ctx context.Context) error {
	var runs [2]*dagger.Directory
	var sums [2]string
	for i := range runs {
		var err error
		runs[i], err = build.WithRerun(strconv.Itoa(i + 1)).goClientPayload(ctx)
		if err != nil {
			return err
		}
		sums[i], err = runs[i].Digest(ctx)
		if err != nil {
			return fmt.Errorf("the Go client payload: %w", err)
		}
	}
	if sums[0] == sums[1] {
		return nil
	}
	files, err := differentFiles(ctx, runs[0], runs[1])
	if err != nil {
		return fmt.Errorf("two builds of the Go client payload differ; listing the files that do: %w", err)
	}
	return fmt.Errorf("two builds of the Go client payload differ: %s", strings.Join(files, ", "))
}

// differentFiles are the paths of the regular files whose content differs
// between a and b, or that only one of them has.
func differentFiles(ctx context.Context, a, b *dagger.Directory) ([]string, error) {
	var sums [2]map[string]string
	for i, dir := range []*dagger.Directory{a, b} {
		paths, err := dir.Glob(ctx, "**")
		if err != nil {
			return nil, err
		}
		sums[i] = map[string]string{}
		for _, path := range paths {
			regular, err := dir.Exists(ctx, path, core.DirectoryExistsOpts{
				ExpectedType:        core.ExistsTypeRegularType,
				DoNotFollowSymlinks: true,
			})
			if err != nil {
				return nil, err
			}
			if !regular {
				continue
			}
			sums[i][path], err = dir.File(path).Digest(ctx)
			if err != nil {
				return nil, err
			}
		}
	}
	var differ []string
	for path, sum := range sums[0] {
		if sums[1][path] != sum {
			differ = append(differ, path)
		}
	}
	for path := range sums[1] {
		if _, ok := sums[0][path]; !ok {
			differ = append(differ, path)
		}
	}
	sort.Strings(differ)
	return differ, nil
}

// Where an engine service listens, and where it mounts the volume of its
// unix socket.
const (
	engineServicePort      = 1234
	engineServiceDebugPort = 6060
	engineSocketDir        = "/run"
	engineSocketAddr       = "unix://" + engineSocketDir + "/dagger-engine.sock"
)

// Create an engine service: the engine container, with the services of
// WithServiceBinding bound to it, that listens on TCP port 1234.
// InstallClient connects a client container to it.
func (dev *EngineDev) Service(
	ctx context.Context,
	// A name for this engine, added to the name of its state volume
	// +optional
	name string,
	// Add the NVIDIA driver and container toolkit, for GPU support (amd64
	// only)
	// +optional
	gpuSupport bool,
	// Keep the engine's state between runs, in one volume for every engine
	// started with this option. Default: a new, empty volume
	// +optional
	sharedCache bool,
	// Serve the engine's metrics on port 9090
	// +optional
	metrics bool,
	// The address range the engine gives its containers, such as
	// 10.88.0.0/16. Default: NetworkCidr
	// +optional
	networkCidr string,
	// Serve the engine's debug endpoints, such as pprof, on port 6060
	// +optional
	debugEndpoint bool,
	// Record a wall-clock profile (wcprof) of all the engine's work, from its
	// start, and serve it at /debug/wcprof/dump on port 6060
	// +optional
	wcprof bool,
	// A volume to mount at /run in the engine, which then also listens on
	// the unix socket /run/dagger-engine.sock. A container that mounts the
	// same volume at /run reaches the engine by that socket.
	// +optional
	socketVolume *dagger.CacheVolume,
) (*dagger.Service, error) {
	cacheVolumeName := "dagger-dev-engine-state"
	if !sharedCache {
		cacheVolumeName = "dagger-dev-engine-state-" + rand.Text()
		if name != "" {
			cacheVolumeName += "-" + name
		}
	}
	if networkCidr == "" {
		networkCidr = dev.NetworkCidr()
	}
	// The profile is read from the debug endpoints.
	debugEndpoint = debugEndpoint || wcprof

	devEngine, err := dev.Container(ctx, "", gpuSupport, "")
	if err != nil {
		return nil, err
	}

	for _, binding := range dev.ServiceBindings {
		devEngine = devEngine.WithServiceBinding(binding.Alias, binding.Service)
	}

	var args []string
	if socketVolume != nil {
		args = append(args, "--addr", engineSocketAddr)
	}
	args = append(args,
		"--addr", fmt.Sprintf("tcp://0.0.0.0:%d", engineServicePort),
		"--network-name", "dagger-dev",
		"--network-cidr", networkCidr,
	)
	devEngine = devEngine.
		WithExposedPort(engineServicePort, dagger.ContainerWithExposedPortOpts{Protocol: dagger.NetworkProtocolTcp})
	if debugEndpoint {
		args = append(args, "--debugaddr", fmt.Sprintf("0.0.0.0:%d", engineServiceDebugPort))
		devEngine = devEngine.
			WithExposedPort(engineServiceDebugPort, dagger.ContainerWithExposedPortOpts{Protocol: dagger.NetworkProtocolTcp})
	}
	if wcprof {
		// Record all of the engine's work from startup.
		args = append(args, "--wcprof")
	}

	devEngine = devEngine.
		WithMountedCache(settings.EngineDefaultStateDir, core.NewCacheVolume(cacheVolumeName), dagger.ContainerWithMountedCacheOpts{
			// Only one engine can safely use a state dir at a time. LOCKED keeps the
			// cache identity stable while serializing concurrent users.
			Sharing: dagger.CacheSharingModeLocked,
		})
	if socketVolume != nil {
		devEngine = devEngine.WithMountedCache(engineSocketDir, socketVolume)
	}

	if metrics {
		devEngine = devEngine.
			WithEnvVariable("_EXPERIMENTAL_DAGGER_METRICS_ADDR", "0.0.0.0:9090").
			WithEnvVariable("_EXPERIMENTAL_DAGGER_METRICS_CACHE_UPDATE_INTERVAL", "10s")
	}

	return devEngine.AsService(dagger.ContainerAsServiceOpts{
		Args:                     args,
		UseEntrypoint:            true,
		InsecureRootCapabilities: true,
	}), nil
}

// Configure a client container to use an engine service: bind the service,
// install the CLI built from the same source, and set the variables by which
// the CLI finds the engine and the client libraries find the CLI
func (dev *EngineDev) InstallClient(
	ctx context.Context,
	// The client container to configure. Default: a new Wolfi container
	// +optional
	client *dagger.Container,
	// The engine service to bind. Default: a new one, as Service creates it
	// with no argument
	// +optional
	service *dagger.Service,
) (*dagger.Container, error) {
	if client == nil {
		// By default, start from a simple base container
		client = wolfi.New().Container()
	}
	if service == nil {
		var err error
		service, err = dev.Service(
			ctx,
			"",    // name
			false, // gpuSupport
			false, // sharedCache
			false, // metrics
			"",    // networkCidr
			false, // debugEndpoint
			false, // wcprof
			nil,   // socketVolume
		)
		if err != nil {
			return nil, err
		}
	}
	cliPath := "/.dagger-cli"
	client = client.
		// Reach the engine by the alias it is bound under. The service's
		// own hostname is chosen by the engine, and two engines can choose
		// differently; as an environment variable it would be in the cache
		// key of everything run in this container.
		WithServiceBinding("dagger-engine", service).
		WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", fmt.Sprintf("tcp://dagger-engine:%d", engineServicePort)).
		WithMountedFile(cliPath, dev.cli("").Binary()).
		WithEnvVariable("_EXPERIMENTAL_DAGGER_CLI_BIN", cliPath).
		WithSymlink(cliPath, "/usr/local/bin/dagger")
	if cfg := dev.ClientDockerConfig; cfg != nil {
		client = client.WithMountedSecret(
			"${HOME}/.docker/config.json",
			cfg,
			dagger.ContainerWithMountedSecretOpts{Expand: true},
		)
	}
	return client, nil
}

// withoutOuterSession wraps a command whose Dagger client must reach an
// engine that the command starts (withSeedEngine), not the engine that runs
// the command. On the v1.0 API, execs get a session
// to the engine running them (DAGGER_SESSION_PORT/TOKEN), and Dagger clients
// prefer that session over _EXPERIMENTAL_DAGGER_RUNNER_HOST. The engine sets
// those variables when the process starts, so WithoutEnvVariable cannot
// remove them; unset them at the process boundary instead. This works
// whether or not the outer engine nests by default.
func withoutOuterSession(args ...string) []string {
	return append([]string{"env", "-u", "DAGGER_SESSION_PORT", "-u", "DAGGER_SESSION_TOKEN"}, args...)
}

// Build the export driver the Go SDK's code generation loads packages
// through: a GOPACKAGESDRIVER that serves the export data of what they import
// from dagger/go's archives, so the go command compiles none of it.
func (dev *EngineDev) ExportDriver() *dagger.File {
	// Unstamped: the driver doesn't read the commit.
	builder := newBuilder(dev.Source, "", false)
	return builder.exportDriver()
}

var targets = []struct {
	Name       string
	Tag        string
	Platforms  []dagger.Platform
	GPUSupport bool
}{
	{
		Name:      "wolfi (default)",
		Tag:       "%s",
		Platforms: []dagger.Platform{"linux/amd64", "linux/arm64"},
	},
	{
		Name:       "wolfi with nvidia variant",
		Tag:        "%s-gpu",
		Platforms:  []dagger.Platform{"linux/amd64"},
		GPUSupport: true,
	},
}

type targetResult struct {
	Platforms []*dagger.Container
	Tags      []string
}

// Every engine image target of a release builds, with its entries, without
// being pushed, with only the engine and the CLI carrying the commit; the
// entries can be made again after a prune; and the build steps that have
// built to different bytes before build to the same bytes twice.
// +check
func (dev *EngineDev) ReleaseDryRun(ctx context.Context) error {
	// One check rather than three: each is a few minutes of work, which as
	// a check of its own would take a CI engine of its own.
	return parallel.New().
		WithJob("build the release's engine images", func(ctx context.Context) error {
			// As Publish builds them, without pushing them. A release stamps
			// its commit; the dry run stamps one that stands for it.
			// FIXME: why not from HEAD like the client libraries?
			stamped := *dev
			stamped.VCSCommit, stamped.VCSDirty = dryRunCommit, false
			results, err := stamped.withReleaseEntries().buildTargets(ctx, []string{"main"})
			if err != nil {
				return err
			}
			return onlyEngineStamped(ctx, results[0].Platforms[0], dryRunCommit)
		}).
		WithJob("make the image's entries again after a prune", dev.ImageEntriesAfterPrune).
		WithJob("build reproducibly", dev.ReproducibleBuild).
		Run(ctx)
}

// dryRunCommit is the commit ReleaseDryRun stamps. It is no commit of the
// repository, so the check is the same one from one commit to the next.
const dryRunCommit = "5f1d9c0e7a3b4d268c91e04fb7a2d6c3185e0f9a"

// onlyEngineStamped fails unless, of what image, an engine image stamped with
// commit, holds that was built from the source, only the engine and the CLI
// carry the commit: any other binary stamped with it, or a cache entry that
// holds one, differs at every commit, and so does its layer, which every host
// then pulls again.
func onlyEngineStamped(ctx context.Context, image *dagger.Container, commit string) error {
	_, err := image.WithExec([]string{"sh", "-c", onlyEngineStampedScript, "sh",
		commit, settings.EngineServerPath, settings.DaggerCLIPath,
	}).Sync(ctx)
	var execErr *dagger.ExecError
	if errors.As(err, &execErr) {
		return fmt.Errorf("the image's binaries and the commit %s: %s", commit, strings.TrimSpace(execErr.Stdout))
	}
	return err
}

// onlyEngineStampedScript fails unless the commit $1 is in the engine, $2,
// and the CLI, $3, and in no other file under /usr or /opt, the image's
// entries among them (settings.EngineContainerImageEntriesDir).
const onlyEngineStampedScript = `commit=$1 engine=$2 cli=$3
for f in "$engine" "$cli"; do
	grep -q "$commit" "$f" || { echo "$f doesn't carry it"; exit 1; }
done
others=$(grep -rl "$commit" /usr /opt | grep -vx -e "$engine" -e "$cli")
[ -z "$others" ] || { echo "carried by more than the engine and the CLI:"; echo "$others"; exit 1; }
`

// Publish all engine images to a registry. The images' engine and CLI carry a
// commit only when engine-dev was given one (vcsCommit).
// +cache="session"
func (dev *EngineDev) Publish(
	ctx context.Context,

	// Image target to push to
	// +default="ghcr.io/dagger/engine"
	image string,
	// List of tags to use
	tag []string,

	// Build the images without pushing them
	// +optional
	dryRun bool,

	// The username to log in to the registry with
	// +optional
	registryUsername *string,
	// The password to log in to the registry with
	// +optional
	registryPassword *dagger.Secret,
) error {
	// The released image ships its entries.
	targetResults, err := dev.withReleaseEntries().buildTargets(ctx, tag)
	if err != nil {
		return err
	}
	if dryRun {
		return nil
	}
	return dev.pushTargets(ctx, targetResults, image, registryUsername, registryPassword)
}

func (dev *EngineDev) buildTargets(ctx context.Context, tags []string) ([]targetResult, error) {
	releaseVersion := releaseVersionFromTags(tags)
	targetResults := make([]targetResult, len(targets))
	jobs := parallel.New()
	for i, target := range targets {
		// determine the target tags
		for _, tag := range tags {
			targetResults[i].Tags = append(targetResults[i].Tags, fmt.Sprintf(target.Tag, tag))
		}
		// build all the target platforms
		targetResults[i].Platforms = make([]*dagger.Container, len(target.Platforms))
		for j, platform := range target.Platforms {
			jobs = jobs.WithJob(fmt.Sprintf("build %s for %s", target.Name, platform),
				func(ctx context.Context) error {
					ctr, err := dev.Container(ctx, platform, target.GPUSupport, releaseVersion)
					if err != nil {
						return err
					}
					ctr, err = ctr.Sync(ctx)
					if err != nil {
						return err
					}
					targetResults[i].Platforms[j] = ctr
					return nil
				},
			)
		}
	}
	if err := jobs.Run(ctx); err != nil {
		return nil, err
	}
	return targetResults, nil
}

func releaseVersionFromTags(tags []string) string {
	for _, tag := range tags {
		if semver.IsValid(tag) {
			return tag
		}
	}
	return ""
}

// imageSourceDateEpoch is the time every file of a published engine image
// carries (Container.publish's sourceDateEpoch), and every file of its
// entries' blobs (engine-image-entries -source-date-epoch), in seconds: one
// constant, not the commit's time, so that a layer whose files didn't change
// is the same bytes in every image, and a host that holds one image pulls
// only the layers the next one changed. It is 1980-01-02T00:00:00Z: zip
// can't hold a time before 1980, and in no time zone is this one before it.
const imageSourceDateEpoch = 315619200

func (dev *EngineDev) pushTargets(
	ctx context.Context,
	targetResults []targetResult,
	image string,
	registryUsername *string,
	registryPassword *dagger.Secret,
) error {
	ctr := core.NewContainer()
	registry, _, _ := strings.Cut(image, "/")
	if registryUsername != nil && registryPassword != nil {
		ctr = ctr.WithRegistryAuth(registry, *registryUsername, registryPassword)
	}
	useCrane := canAliasWithCrane(registry, registryUsername, registryPassword)
	jobs := parallel.New()
	for i, target := range targets {
		result := targetResults[i]
		jobs = jobs.WithJob(fmt.Sprintf("push target %s", target.Name),
			func(ctx context.Context) error {
				if len(result.Tags) == 0 {
					return nil
				}
				publishOpts := dagger.ContainerPublishOpts{
					PlatformVariants: result.Platforms,
					// use gzip to avoid incompatibility w/ older docker versions
					ForcedCompression: dagger.ImageLayerCompressionGzip,
					SourceDateEpoch:   imageSourceDateEpoch,
				}
				if !useCrane {
					for _, tag := range result.Tags {
						if _, err := ctr.Publish(ctx, image+":"+tag, publishOpts); err != nil {
							return err
						}
					}
					return nil
				}
				// Push the image under its first tag only: publishing it again
				// for another tag exports and uploads it again.
				pushed, err := ctr.Publish(ctx, image+":"+result.Tags[0], publishOpts)
				if err != nil {
					return err
				}
				return tagPushedImage(ctx, pushed, result.Tags[1:], registry, *registryUsername, registryPassword)
			})
	}
	return jobs.Run(ctx)
}

// canAliasWithCrane reports whether additional tags for registry can be written
// by crane inside a Wolfi container instead of running Container.Publish again.
// It requires explicit credentials (so callers relying on session Docker auth
// keep using the engine) and a standard release or loopback registry (so custom
// registries with engine.json transport or CA settings keep using the engine).
func canAliasWithCrane(registry string, username *string, password *dagger.Secret) bool {
	if username == nil || password == nil {
		return false
	}
	host := registry
	if h, _, err := net.SplitHostPort(registry); err == nil {
		host = h
	}
	host = strings.ToLower(host)
	return host == "ghcr.io" ||
		host == "registry.dagger.io" ||
		host == "localhost" ||
		strings.HasSuffix(host, ".localhost")
}

// tagPushedImage gives the image at ref, which its registry already holds, each
// of tags too, in order.
func tagPushedImage(
	ctx context.Context,
	ref string,
	tags []string,
	registry string,
	username string,
	password *dagger.Secret,
) error {
	if len(tags) == 0 {
		return nil
	}
	ctr := wolfi.New().
		Container(wolfi.WolfiContainerOpts{Packages: []string{"ca-certificates", "crane"}}).
		// Logging in writes the password to a config file, which has to stay
		// out of the container's layers. A temporary mount lasts for one exec,
		// so logging in and tagging are one script.
		WithMountedTemp("/tmp/docker-config").
		WithEnvVariable("DOCKER_CONFIG", "/tmp/docker-config").
		WithEnvVariable("REGISTRY", registry).
		WithEnvVariable("IMAGE_REF", ref).
		WithEnvVariable("REGISTRY_USERNAME", username).
		WithSecretVariable("REGISTRY_PASSWORD", password).
		// Tag every time: a cached run would leave a tag wherever a later
		// publish moved it.
		WithEnvVariable("CACHE_BUSTER", rand.Text())
	script := `printf %s "$REGISTRY_PASSWORD" | crane auth login "$REGISTRY" --username "$REGISTRY_USERNAME" --password-stdin
for tag; do
	crane tag "$IMAGE_REF" "$tag"
done
`
	if _, err := ctr.WithExec(append([]string{"sh", "-euc", script, "sh"}, tags...)).Sync(ctx); err != nil {
		return fmt.Errorf("tag %s as %s: %w", ref, strings.Join(tags, ", "), err)
	}
	return nil
}
