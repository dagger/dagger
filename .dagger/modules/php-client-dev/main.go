package main

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"dagger/php-client-dev/internal/dagger"
	enginedev "dagger/php-client-dev/internal/dagger/clients/engine-dev"
	engineschema "dagger/php-client-dev/internal/dagger/clients/engine-schema"
	gitreleaser "dagger/php-client-dev/internal/dagger/clients/git-releaser"
	phpsdk "dagger/php-client-dev/internal/dagger/clients/php-sdk"

	"dagger.io/dagger/core"
)

const (
	phpSDKImage         = "php:8.3-cli-alpine"
	phpSDKDigest        = "sha256:e4ffe0a17a6814009b5f0713a5444634a9c5b688ee34b8399e7d4f2db312c3b4"
	phpSDKComposerImage = "composer/composer:2.10-bin" +
		"@sha256:696bfbbb82d8ab6ad3672c505bedd659e3815fd1c03cb5ef65ef7ee07a083fa6"
)

// Toolchain to develop the Dagger PHP SDK (experimental)
type PhpClientDev struct {
	OriginalWorkspace *dagger.Directory // +private
	Workspace         *dagger.Directory // +private
	SourcePath        string            // +private
	// The dev engine built from the workspace, for what runs one
	Engine *enginedev.EngineDev // +private
	// The API schema of the workspace's engine source
	APISchema *engineschema.EngineSchema // +private
}

// Develop the Dagger PHP SDK (experimental)
func New(
	// A directory with all the files needed to develop the SDK
	// +defaultPath="/"
	// +ignore=["*", "!sdk/php", "sdk/php/.changes"]
	workspaceDir *dagger.Directory,
	// The path of the SDK source in the workspace
	// +default="sdk/php"
	sourcePath string,
	// A docker config file with credentials to install on clients.
	// +optional
	clientDockerConfig *dagger.Secret,
	// Workspace the dev engine is built from. Auto-injected on a direct call;
	// dependencies don't inherit it, so callers must forward it.
	ws *dagger.Workspace,
) *PhpClientDev {
	return &PhpClientDev{
		Workspace:         workspaceDir,
		OriginalWorkspace: workspaceDir,
		SourcePath:        sourcePath,
		Engine: enginedev.New(ws, enginedev.EngineDevOpts{
			ClientDockerConfig: clientDockerConfig,
		}),
		APISchema: engineschema.New(ws),
	}
}

func (t PhpClientDev) BaseContainer() *dagger.Container {
	return t.installClient(t.base())
}

// base is the PHP base container, without a Dagger engine.
func (t PhpClientDev) base() *dagger.Container {
	// Extract the PHP base container from the native SDK dev module
	// - We build the base container eagerly, to avoid keeping a reference to DaggerDev
	// - But we build the full dev container *lazily*, because we may have mutated our workspace with generated files
	composerBinary := core.NewContainer().
		From(phpSDKComposerImage).
		File("/composer")
	return core.NewContainer().
		From(phpSDKImage+"@"+phpSDKDigest).
		WithMountedFile("/usr/bin/composer", composerBinary).
		WithMountedCache(
			"/root/.composer",
			core.NewCacheVolume(fmt.Sprintf("composer-%s", phpSDKImage)),
		).
		WithEnvVariable("COMPOSER_HOME", "/root/.composer").
		WithEnvVariable("COMPOSER_NO_INTERACTION", "1").
		WithEnvVariable("COMPOSER_ALLOW_SUPERUSER", "1").
		WithWorkdir("/src")
}

// Returns the PHP SDK workspace mounted in a dev container, with a client of a
// dev engine built from the workspace, and working directory set to the SDK source
func (t PhpClientDev) DevContainer(
	// Run composer install before returning the container
	//+default="false"
	runInstall bool,
) *dagger.Container {
	return t.installClient(t.container(runInstall))
}

// installClient binds a dev engine built from the workspace to the given
// container, and installs its CLI.
func (t PhpClientDev) installClient(ctr *dagger.Container) *dagger.Container {
	return t.Engine.InstallClient(enginedev.EngineDevInstallClientOpts{Client: ctr})
}

// container is the PHP SDK workspace mounted in a container without a Dagger
// engine, with working directory set to the SDK source, for what doesn't run a
// Dagger client.
func (t PhpClientDev) container(runInstall bool) *dagger.Container {
	ctr := t.base().
		WithMountedDirectory(".", t.Workspace).
		WithWorkdir(t.SourcePath)

	if runInstall {
		ctr = ctr.
			WithExec([]string{"composer", "install"}).
			WithEnvVariable("PATH", "./vendor/bin:$PATH", dagger.ContainerWithEnvVariableOpts{
				Expand: true,
			})
	}

	return ctr
}

// Source returns the source directory for the PHP SDK
func (t PhpClientDev) Source() *dagger.Directory {
	return t.Workspace.Directory(t.SourcePath)
}

// Lint the PHP code with PHP CodeSniffer (https://github.com/squizlabs/PHP_CodeSniffer)
// +check
func (t PhpClientDev) PhpCodeSniffer(ctx context.Context) error {
	_, err := t.container(true).
		WithExec([]string{"phpcs"}).
		Sync(ctx)

	return err
}

// Analyze the PHP code with PHPStan (https://phpstan.org)
// +check
func (t PhpClientDev) PhpStan(ctx context.Context) error {
	_, err := t.
		container(true).
		WithExec([]string{"phpstan", "--no-progress", "--memory-limit=1G"}).
		Sync(ctx)

	return err
}

// Test the PHP SDK with PHPUnit (https://phpunit.de/)
// +check
func (t PhpClientDev) Test(ctx context.Context) error {
	_, err := t.DevContainer(true).
		WithExec([]string{"env", "-u", "DAGGER_SESSION_PORT", "-u", "DAGGER_SESSION_TOKEN", "phpunit"}).Sync(ctx)

	return err
}

// Regenerate the PHP SDK API
// +generate
func (t *PhpClientDev) API() *dagger.Changeset {
	return t.WithGeneratedClient().Changes()
}

func (t *PhpClientDev) Changes() *dagger.Changeset {
	return t.Workspace.Changes(t.OriginalWorkspace)
}

func (t *PhpClientDev) WithGeneratedClient() *PhpClientDev {
	relLayer := t.DevContainer(true).
		WithExec([]string{"env", "-u", "DAGGER_SESSION_PORT", "-u", "DAGGER_SESSION_TOKEN", "dagger", "api", "exec", "--load-workspace-modules", "./scripts/codegen.php"}).
		Directory(".").
		Filter(dagger.DirectoryFilterOpts{
			Exclude: []string{
				"vendor",
			},
		})

	t.Workspace = t.Workspace.
		// Merge rel layer inside the current workspace
		WithDirectory(t.SourcePath, relLayer)

	return t
}

// The packages a release publishes, built by dagger/php-sdk: dagger/, the SDK
// library, and clients-core/, the core client generated from this workspace's API
func (t PhpClientDev) Libraries(
	// The version of the packages, without a leading "v"
	version string,
	// The version of the library that the core client requires, if not version
	// +optional
	requirement string,
) *dagger.Directory {
	return phpsdk.New().Libraries().Dist(version, t.APISchema.IntrospectionJSON(), phpsdk.PhpSDKLibrariesDistOpts{
		Requirement: requirement,
	})
}

// Test the publishing process
// +cache="session"
func (t PhpClientDev) ReleaseDryRun(
	ctx context.Context,
	// Tag to fake-release: names the version and the destination tag. The
	// content is the workspace's, which must be at that tag.
	// +default="main"
	sourceTag string,
	// Target git remote to fake-release the library *to*
	// +default="https://github.com/dagger/dagger-php-sdk.git"
	destRemote string,
	// Target git remote to fake-release the core client *to*
	// +default="https://github.com/dagger/dagger-php-clients-core.git"
	clientsCoreDestRemote string,
) error {
	return t.release(ctx, sourceTag, destRemote, clientsCoreDestRemote, nil, true)
}

// Get v1.2.3 from sdk/php/v1.2.3
func (t PhpClientDev) VersionFromTag(tag string) string {
	prefix := strings.TrimRight(t.SourcePath, "/") + "/"
	return strings.TrimPrefix(tag, prefix)
}

// Publish the PHP SDK
// +cache="session"
func (t PhpClientDev) Release(
	ctx context.Context,

	// Tag to release: names the version and the destination tag. The content
	// is the workspace's, which must be at that tag.
	sourceTag string,

	// +optional
	// +default="https://github.com/dagger/dagger-php-sdk.git"
	dest string,
	// +optional
	// +default="https://github.com/dagger/dagger-php-clients-core.git"
	clientsCoreDest string,
	// +optional
	githubToken *dagger.Secret,
) error {
	return t.release(ctx, sourceTag, dest, clientsCoreDest, githubToken, false)
}

func (t PhpClientDev) release(
	ctx context.Context,
	sourceTag, dest, clientsCoreDest string,
	githubToken *dagger.Secret,
	dryRun bool,
) error {
	tag := t.VersionFromTag(sourceTag)
	version, requirement := strings.TrimPrefix(tag, "v"), ""
	if tag == "main" {
		contents, err := t.Source().File("src/Connection/version.php").Contents(ctx)
		if err != nil {
			return err
		}
		match := regexp.MustCompile(`return '(.+)';`).FindStringSubmatch(contents)
		if match == nil {
			return fmt.Errorf("no version in src/Connection/version.php")
		}
		version, requirement = match[1], "dev-main"
	}
	libraries := t.Libraries(version, requirement)
	if dryRun {
		if err := phpsdk.New().Libraries().Check(ctx, libraries); err != nil {
			return err
		}
	}

	// The library goes first: the core client requires it.
	for _, pkg := range []struct{ name, dest string }{
		{"dagger", dest},
		{"clients-core", clientsCoreDest},
	} {
		err := gitreleaser.New().ReleaseTree(
			ctx,
			libraries.Directory(pkg.name),
			pkg.dest,
			tag,
			fmt.Sprintf("dagger/%s %s", pkg.name, tag),
			gitreleaser.GitReleaserReleaseTreeOpts{
				GitHubToken: githubToken,
				DryRun:      dryRun,
			},
		)
		// Without credentials, GitHub answers this for a repository that does
		// not exist, or is private. Drop this once dagger-php-clients-core exists.
		var execErr *dagger.ExecError
		if dryRun && pkg.name == "clients-core" && errors.As(err, &execErr) && strings.Contains(execErr.Stderr, "could not read Username") {
			continue
		}
		if err != nil {
			return fmt.Errorf("dagger/%s: %w", pkg.name, err)
		}
	}
	return nil
}
