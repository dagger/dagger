// Toolchain to develop the Dagger Rust SDK (experimental)
package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"dagger.io/dagger/core"
	"github.com/BurntSushi/toml"
	"golang.org/x/mod/semver"

	"dagger/rust-client-dev/internal/dagger"
	enginedev "dagger/rust-client-dev/internal/dagger/clients/engine-dev"
	engineschema "dagger/rust-client-dev/internal/dagger/clients/engine-schema"
)

const (
	rustSdkImage       = "rust:1.77-bookworm"
	rustSdkImageDigest = "sha256:83101f6985c93e1e6501b3375de188ee3d2cbb89968bcc91611591f9f447bd42"

	rustGeneratedClientFilePath = "crates/dagger-sdk/src/gen.rs"

	rustSdkCrate     = "dagger-sdk"
	cargoChefVersion = "0.1.62"

	mockCargoRegistryName = "mock"
)

// Develop the Dagger Rust SDK (experimental)
type RustClientDev struct {
	OriginalWorkspace *dagger.Directory // +private
	Workspace         *dagger.Directory // +private
	SourcePath        string            // +private
	// Rust container to develop the Rust SDK, without a Dagger engine
	BaseContainer *dagger.Container
	// The dev engine built from the workspace, for what runs one
	Engine *enginedev.EngineDev // +private
	// The API schema of the workspace's engine source
	APISchema *engineschema.EngineSchema // +private
}

func New(
	// A directory with all the files needed to develop the SDK
	workspace *dagger.Workspace,
	// The path of the SDK source in the workspace
	// +default="sdk/rust"
	sourcePath string,
	// A docker config file with credentials to install on clients.
	// +optional
	clientDockerConfig *dagger.Secret,
) *RustClientDev {
	rustSrc := workspace.Directory("/", dagger.WorkspaceDirectoryOpts{
		Exclude: []string{"*", "!sdk/rust/crates", "!sdk/rust/Cargo.lock", "!sdk/rust/Cargo.toml"},
	})

	baseContainer := core.NewContainer().
		From(rustSdkImage+"@"+rustSdkImageDigest).
		WithEnvVariable("CARGO_HOME", "/root/.cargo").
		WithMountedCache("/root/.cargo", core.NewCacheVolume("rust-cargo-"+rustSdkImage)).
		WithWorkdir("/src")

	return &RustClientDev{
		OriginalWorkspace: rustSrc,
		Workspace:         rustSrc,
		SourcePath:        sourcePath,
		BaseContainer:     baseContainer,
		Engine: enginedev.New(workspace, enginedev.EngineDevOpts{
			ClientDockerConfig: clientDockerConfig,
		}),
		APISchema: engineschema.New(workspace),
	}
}

// Return the Rust SDK workspace mounted in a dev container,
// and working directory set to the SDK source, with a client of a dev
// engine built from the workspace.
func (t *RustClientDev) DevContainer(
	// Install workspace dependencies and any tools required
	// to develop the Rust SDK.
	// +default="false"
	runInstall bool,
) *dagger.Container {
	return t.Engine.InstallClient(enginedev.EngineDevInstallClientOpts{
		Client: t.container(runInstall),
	})
}

// container is the Rust SDK workspace mounted in a container without a
// Dagger engine, with working directory set to the SDK source, for what
// doesn't run a Dagger client.
func (t *RustClientDev) container(runInstall bool) *dagger.Container {
	if !runInstall {
		return t.BaseContainer.
			WithMountedDirectory(".", t.Workspace).
			WithWorkdir(t.SourcePath)
	}

	// Source for installation (without code) to benefit
	// from caches.
	installSrc := t.Workspace.Filter(dagger.DirectoryFilterOpts{
		Include: []string{
			"**/Cargo.toml",
			"**/Cargo.lock",
			"**/main.rs",
			"**/lib.rs",
		},
	})

	ctr := t.BaseContainer.
		WithDirectory(".", installSrc).
		WithWorkdir(t.SourcePath).
		// combine into one layer so there's no assumptions on state of cache volume across steps
		// FIXME: how can Dagger API be improved to not require this?
		WithExec([]string{
			"sh", "-c",
			strings.Join([]string{
				"rustup component add rustfmt",
				"cargo install --locked cargo-chef@" + cargoChefVersion,
				"cargo chef prepare --recipe-path /tmp/recipe.json",
				"cargo chef cook --release --workspace --recipe-path /tmp/recipe.json",
			}, " && "),
		}).
		// Mount back the full source
		WithMountedDirectory("/src", t.Workspace)

	return ctr
}

// Source returns the source directory for the Rust SDK.
func (t *RustClientDev) Source() *dagger.Directory {
	return t.Workspace.Directory(t.SourcePath)
}

// Check the Rust SDK's formatting, then test it. cargo test compiles every
// target cargo check would.
// +check
func (t *RustClientDev) Test(ctx context.Context) error {
	// It takes seconds on the container the tests build on.
	_, err := t.container(true).
		WithExec([]string{"cargo", "fmt", "--check"}).
		Sync(ctx)
	if err != nil {
		return err
	}

	_, err = t.DevContainer(true).
		WithExec([]string{"rustc", "--version"}).
		WithExec([]string{"env", "-u", "DAGGER_SESSION_PORT", "-u", "DAGGER_SESSION_TOKEN", "cargo", "test", "--release", "--all"}).
		Sync(ctx)

	return err
}

// Regenerate the Rust SDK API client.
// +generate
func (t *RustClientDev) APIClient() *dagger.Changeset {
	return t.WithGeneratedClient().Changes()
}

func (t *RustClientDev) Changes() *dagger.Changeset {
	return t.Workspace.Changes(t.OriginalWorkspace)
}

func (t *RustClientDev) WithGeneratedClient() *RustClientDev {
	relLayer := t.container(true).
		WithMountedFile("/introspection.json", t.APISchema.IntrospectionJSON()).
		WithExec([]string{"cargo", "run", "-p", "dagger-bootstrap", "generate", "/introspection.json", "--output", rustGeneratedClientFilePath}).
		WithExec([]string{"cargo", "fix", "--all", "--allow-no-vcs"}).
		WithExec([]string{"cargo", "fmt"}).
		Directory(".").
		Filter(dagger.DirectoryFilterOpts{
			Exclude: []string{"target"},
		})

	t.Workspace = t.Workspace.
		// Merge rel layer inside the current workspace (excluding target)
		WithDirectory(t.SourcePath, relLayer)

	return t
}

// Test the publishing process
// +check
func (t *RustClientDev) ReleaseDryRun(
	ctx context.Context,

	// Source git tag to fake-release
	// +default="HEAD"
	sourceTag string,
) (err error) {
	version := strings.TrimPrefix(sourceTag, "sdk/rust/")
	targetVersion := strings.TrimPrefix(version, "v")
	if !semver.IsValid(version) {
		// just pick any version, it's a dry-run: the next release candidate
		cargoToml, err := t.Source().File("Cargo.toml").Contents(ctx)
		if err != nil {
			return err
		}
		targetVersion, err = nextReleaseCandidate(cargoToml)
		if err != nil {
			return err
		}
	}

	ctr, err := t.releaseContainer(ctx, targetVersion)
	if err != nil {
		return err
	}
	base := ctr.WithExec([]string{"cargo", "publish", "-p", rustSdkCrate, "-v", "--all-features", "--dry-run"})

	// check we created the right files
	_, err = base.Directory(fmt.Sprintf("./target/package/dagger-sdk-%s", targetVersion)).Sync(ctx)
	if err != nil {
		return err
	}
	_, err = base.File(fmt.Sprintf("./target/package/dagger-sdk-%s.crate", targetVersion)).Sync(ctx)
	if err != nil {
		return err
	}

	// check that Cargo.toml got the version
	dt, err := base.File(fmt.Sprintf("./target/package/dagger-sdk-%s/Cargo.toml", targetVersion)).Contents(ctx)
	if err != nil {
		return err
	}
	if !strings.Contains(dt, "\nversion = \""+targetVersion+"\"\n") {
		//nolint:staticcheck
		return fmt.Errorf("Cargo.toml did not contain %q", targetVersion)
	}

	_, err = base.Sync(ctx)
	if err != nil {
		return fmt.Errorf("failed to run test release: %w", err)
	}

	return nil
}

// Release the Rust SDK
func (t *RustClientDev) Release(
	ctx context.Context,

	// Source git tag to release
	sourceTag string,

	cargoRegistryToken *dagger.Secret,

	// Cargo registry index URL to publish to instead of crates.io.
	// +optional
	cargoRegistryIndex string,
) (err error) {
	version := strings.TrimPrefix(sourceTag, "sdk/rust/")
	if !semver.IsValid(version) {
		return fmt.Errorf("invalid version %q", version)
	}

	ctr, err := t.releaseContainer(ctx, strings.TrimPrefix(version, "v"))
	if err != nil {
		return err
	}
	args := []string{"cargo", "publish", "-p", rustSdkCrate, "-v", "--all-features"}
	if cargoRegistryIndex != "" {
		// Cargo alternate registries are configured through
		// CARGO_REGISTRIES_<NAME>_* environment variables.
		ctr = ctr.
			WithEnvVariable("CARGO_REGISTRIES_MOCK_INDEX", cargoRegistryIndex).
			WithSecretVariable("CARGO_REGISTRIES_MOCK_TOKEN", cargoRegistryToken)
		args = append(args, "--registry", mockCargoRegistryName)
	} else {
		ctr = ctr.WithSecretVariable("CARGO_REGISTRY_TOKEN", cargoRegistryToken)
	}

	ctr = ctr.WithExec(args)
	if cargoRegistryIndex == "" {
		_, err = ctr.Sync(ctx)
		return err
	}
	// Cargo waits up to a minute for its upload to be in the registry's index,
	// and then only warns. That suits crates.io, whose index can lag, but would
	// hide an index that Cargo can't read.
	stderr, err := ctr.Stderr(ctx)
	if err != nil {
		return err
	}
	if published := fmt.Sprintf("Published %s %s at registry", rustSdkCrate, version); !strings.Contains(stderr, published) {
		return fmt.Errorf("cargo didn't find its upload in the registry's index: its output has no %q", published)
	}
	return nil
}

// releaseContainer is the SDK source, its version set to version, in a
// container that publishes it.
func (t *RustClientDev) releaseContainer(ctx context.Context, version string) (*dagger.Container, error) {
	// The release runs without the cache volume: a cache volume's contents can
	// be absent on any run, so no step may need what another left there.
	ctr := t.container(false).WithoutMount("/root/.cargo")
	cargoToml, err := ctr.File("Cargo.toml").Contents(ctx)
	if err != nil {
		return nil, err
	}
	cargoToml, err = setWorkspaceVersion(cargoToml, version)
	if err != nil {
		return nil, err
	}
	return ctr.WithNewFile("Cargo.toml", cargoToml), nil
}

// setWorkspaceVersion is cargoToml, a workspace's manifest, with version as
// the version its crates inherit. The rest stays as it was written.
func setWorkspaceVersion(cargoToml, version string) (string, error) {
	lines := strings.SplitAfter(cargoToml, "\n")
	inWorkspacePackage := false
	for i, line := range lines {
		if strings.HasPrefix(line, "[") {
			inWorkspacePackage = strings.TrimSpace(line) == "[workspace.package]"
		}
		if inWorkspacePackage && strings.HasPrefix(line, "version = ") {
			lines[i] = "version = " + strconv.Quote(version) + "\n"
			return strings.Join(lines, ""), nil
		}
	}
	return "", fmt.Errorf("Cargo.toml has no version in [workspace.package]")
}

// nextReleaseCandidate is the release candidate after cargoToml's workspace
// version: the next one after a release candidate, the first one of any other
// prerelease, and the first one of the next patch after a release.
func nextReleaseCandidate(cargoToml string) (string, error) {
	var config struct {
		Workspace struct {
			Package struct {
				Version string
			}
		}
	}
	if _, err := toml.Decode(cargoToml, &config); err != nil {
		return "", err
	}
	current := config.Workspace.Package.Version
	if !semver.IsValid("v" + current) {
		return "", fmt.Errorf("Cargo.toml's workspace version %q is not a version", current)
	}
	release, prerelease, _ := strings.Cut(current, "-")
	if number, ok := strings.CutPrefix(prerelease, "rc."); ok {
		n, err := strconv.Atoi(number)
		if err != nil {
			return "", fmt.Errorf("release candidate number of %q: %w", current, err)
		}
		return fmt.Sprintf("%s-rc.%d", release, n+1), nil
	}
	if prerelease != "" {
		return release + "-rc.1", nil
	}
	dot := strings.LastIndex(release, ".")
	patch, err := strconv.Atoi(release[dot+1:])
	if err != nil {
		return "", fmt.Errorf("patch number of %q: %w", current, err)
	}
	return fmt.Sprintf("%s.%d-rc.1", release[:dot], patch+1), nil
}
