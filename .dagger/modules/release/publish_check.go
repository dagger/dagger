package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"text/template"
	"time"

	"dagger/release/internal/dagger"
	"dagger/release/internal/dagger/clients/wolfi"

	"dagger.io/dagger/core"
	"golang.org/x/mod/semver"
	"golang.org/x/sync/errgroup"
	"sigs.k8s.io/yaml"
)

const (
	publishCheckRegistryUser = "dagger"
	publishCheckRegistryPass = "xFlejaPdjrt25Dvr" // #nosec G101 -- fake password for the local test registry.
	// The engine publish tags its images with crane, which speaks plain HTTP
	// to a registry named *.localhost, and TLS to any other such as the real
	// one. curl takes such a name for its own host, so it reaches the registry
	// by a second name.
	publishCheckRegistryHost     = "registry.localhost"
	publishCheckRegistryCurlHost = "registry"
	publishCheckRegistryAddress  = publishCheckRegistryHost + ":5000"
	publishCheckRegistryImage    = publishCheckRegistryAddress + "/dagger/engine"
	publishCheckEngineStateDir   = "/var/lib/dagger"

	// publishCheckEngineCLIPath is where an engine image keeps the dagger CLI
	// of its own version.
	publishCheckEngineCLIPath = "/usr/local/bin/dagger"
)

type publishCheckEnv struct {
	source *dagger.Directory

	releaseTag     string
	releaseVersion string
	commit         string
	moduleRef      string

	// releaseEngineImage is the engine image release runs on.
	releaseEngineImage string

	awsBucket                 string
	awsCloudfrontDistribution string

	gitSvc           *dagger.Service
	gitHost          string
	repoURL          string
	gitWorktree      *dagger.Directory
	goSDKDestRemote  string
	phpSDKDestRemote string

	phpClientsCoreDestRemote string

	mavenSigningKey *dagger.Secret
	mavenKeys       *dagger.Container

	registrySvc *dagger.Service
	motoSvc     *dagger.Service
	verdaccio   *dagger.Service
	mockSvc     *dagger.Service

	certs           *releaseCheckCerts
	mockRecords     *dagger.CacheVolume
	registryStorage *dagger.CacheVolume

	platform        dagger.Platform
	platformArchive string
}

// Exercise the release publish path against local mock endpoints.
// +check
//
//nolint:gocyclo
func (r *Release) PublishWithMockEndpoints(
	ctx context.Context,

	// Source tree to publish. The check commits this exact tree to a local git
	// service and invokes release through a nested engine using that git ref.
	// The default leaves out paths that a release never reads, so that an edit
	// to them alone doesn't select this check: the docs, apart from the file
	// the docs module loads with; the repository's own files, such as its
	// changelog and lint settings; and Go tests outside sdk/, whose SDKs are
	// published with theirs. Every module the workspace lists stays: the
	// release loads them all. A release that comes to read a left-out file by
	// its path finds it missing, and fails here.
	// +defaultPath="/"
	// +ignore=[
	//   ".git",
	//   ".github",
	//   "!.github/actions/call/action.yml",
	//   "README.md",
	//   "CODE_OF_CONDUCT.md",
	//   "CONTRIBUTING.md",
	//   "RELEASING.md",
	//   "CHANGELOG.md",
	//   ".changes",
	//   ".changie.yaml",
	//   ".env.gha",
	//   ".golangci.yml",
	//   ".markdownlint.yaml",
	//   ".ruff.toml",
	//   ".trivyignore",
	//   ".probe-git",
	//   "docs",
	//   "!docs/nginx.conf",
	//   "hack",
	//   "e2e",
	//   "evals",
	//   "future",
	//   "internal-docs",
	//   "skills",
	//   "lib",
	//   "core/integration",
	//   "**/*_test.go",
	//   "!sdk/**/*_test.go",
	//   "sdk/CONTRIBUTING.md",
	//   "sdk/cue",
	//   "sdk/dotnet",
	//   "modules/ruff"
	// ]
	source *dagger.Directory,
) (rerr error) {
	// A failure below reports the release report first; check that it does.
	if err := checkReportFirst(); err != nil {
		return err
	}

	env, err := newPublishCheckEnv(ctx, source)
	if err != nil {
		return err
	}

	var engine *dagger.Service
	var start errgroup.Group
	start.Go(func() error {
		started, err := env.releaseEngine().Start(ctx)
		if err != nil {
			return err
		}
		engine = started
		return nil
	})
	start.Go(func() (err error) {
		env.awsCloudfrontDistribution, err = env.createAWSFixtures(ctx)
		return err
	})
	err = start.Wait()
	if engine != nil {
		defer func() {
			_, err := engine.Stop(ctx, dagger.ServiceStopOpts{Kill: true})
			if rerr == nil && err != nil {
				rerr = fmt.Errorf("stop nested release engine: %w", err)
			}
		}()
	}
	if err != nil {
		return err
	}

	// A publish whose engine push fails must publish nothing else: the CLI
	// needs its engine image. Run the main publish once with a wrong registry
	// password, before anything has been published. Its engine builds are
	// the ones the real main publish below needs, so this costs little more
	// than the failed push.
	failedStart := time.Now()
	failedOut, err := env.runReleasePublish(ctx, engine, "main", "wrong-registry-password", "")
	if err != nil {
		return err
	}
	if err := env.assertNothingPublished(ctx, "main with a failing engine push", failedStart); err != nil {
		return err
	}
	if err := requireContains(failedOut, "Error while publishing 🚙 Engine", "publish with a failing engine push should report the engine error"); err != nil {
		return err
	}
	if err := requireContains(failedOut, "- [ ] 🚗 CLI", "publish with a failing engine push should not publish the CLI"); err != nil {
		return err
	}

	initialStart := time.Now()
	initialOut, err := env.runReleasePublish(ctx, engine, "main", publishCheckRegistryPass, "")
	if err != nil {
		return err
	}
	if err := requireContains(initialOut, "- [x] 🚙 Engine", "initial main publish should publish the engine"); err != nil {
		return err
	}
	if err := requireContains(initialOut, "- [x] 🚗 CLI", "initial main publish should publish the CLI"); err != nil {
		return err
	}
	if err := requireContains(initialOut, "- [x] 🐹 Go SDK", "initial main publish should publish the Go SDK"); err != nil {
		return err
	}
	if err := requireContains(initialOut, "- [x] 🐘 PHP SDK", "initial main publish should publish the PHP SDK"); err != nil {
		return err
	}
	if err := requireContains(initialOut, "- [x] ☕ Java SDK", "initial main publish should publish the Java SDK snapshot"); err != nil {
		return err
	}
	if err := requireNotContains(initialOut, "validated by the Central Portal", "a main publish uploads nothing to the Central Portal"); err != nil {
		return err
	}
	if err := env.assertPublishOrder(ctx, "main", initialStart); err != nil {
		return err
	}
	var initialAsserts errgroup.Group
	initialAsserts.Go(func() error { return env.assertInitialCLIReleaseOutputs(ctx) })
	initialAsserts.Go(func() error { return env.assertMavenSnapshots(ctx) })
	if err := initialAsserts.Wait(); err != nil {
		return err
	}

	if _, err := env.gitWorktreeStdout(ctx, `
git tag "$RELEASE_TAG" "$RELEASE_COMMIT"
git push "$REPO_URL" "$RELEASE_TAG"
git ls-remote --tags "$REPO_URL" "$RELEASE_TAG"
`); err != nil {
		return err
	}

	taggedStart := time.Now()
	taggedOut, err := env.runReleasePublish(ctx, engine, env.releaseTag, publishCheckRegistryPass, "")
	if err != nil {
		return err
	}
	type publishCheck struct {
		needle string
		msg    string
	}
	isPrerelease := semver.Prerelease(env.releaseTag) != ""
	checks := []publishCheck{
		{fmt.Sprintf("- [x] 🚙 Engine ([`%s`]", env.releaseTag), "release publish should publish the engine"},
		{fmt.Sprintf("- [x] 🚗 CLI ([`%s`]", env.releaseTag), "release publish should publish the CLI"},
		{"- [x] 🐹 Go SDK", "release publish should publish the Go SDK"},
		{"- [x] 🐍 Python SDK", "release publish should publish the Python SDK"},
		{"- [x] ⬢ TypeScript SDK", "release publish should publish the TypeScript SDK"},
		{"- [x] 🧪 Elixir SDK", "release publish should publish the Elixir SDK"},
		{"- [x] ⚙️ Rust SDK", "release publish should publish the Rust SDK"},
		{"- [x] 🐘 PHP SDK", "release publish should publish the PHP SDK"},
		{"- [x] ☕ Java SDK (validated by the Central Portal, Maven Central may list it later)", "release publish should publish the Java SDK, and say Maven Central may not list it yet"},
		{"- [x] 💎 Ruby SDK", "release publish should publish the Ruby SDK"},
		{"- [x] ☸️ Helm Chart", "release publish should publish the Helm chart"},
	}
	if !isPrerelease {
		checks = append(checks,
			publishCheck{"- [x] 📖 Docs", "release publish should publish docs"},
		)
	}
	for _, check := range checks {
		if err := requireContains(taggedOut, check.needle, check.msg); err != nil {
			return err
		}
	}
	if err := requireNotContains(taggedOut, "Error while publishing", "release publish should complete against mock endpoints"); err != nil {
		return err
	}
	// Cargo waits for the version it uploaded to be in the registry's index,
	// and only warns when it doesn't find it there within a minute.
	if err := requireNotContains(taggedOut, "timed out waiting for", "release publish should find its crate in the Cargo index"); err != nil {
		return err
	}
	if err := env.assertPublishOrder(ctx, env.releaseTag, taggedStart); err != nil {
		return err
	}

	// These only read what the publish left behind, so they run together.
	var phpRefs string
	var taggedAsserts errgroup.Group
	taggedAsserts.Go(func() error { return env.assertStableCLIReleaseArtifacts(ctx) })
	taggedAsserts.Go(func() error { return env.assertCLIPublishMetadata(ctx) })
	taggedAsserts.Go(func() error { return env.assertRegistryTags(ctx) })
	taggedAsserts.Go(func() error { return env.assertCLIVersion(ctx) })
	taggedAsserts.Go(func() error { return env.assertCLIPackageManagers(ctx) })
	if !isPrerelease {
		taggedAsserts.Go(func() error { return env.assertCLIGitHubRelease(ctx) })
		taggedAsserts.Go(func() error { return env.assertComponentGitHubReleases(ctx) })
		taggedAsserts.Go(func() error { return env.assertMockEvents(ctx) })
	} else {
		taggedAsserts.Go(func() error { return env.assertPrereleaseStableOutputsAbsent(ctx) })
	}
	taggedAsserts.Go(func() error { return env.assertPackageRegistryRequests(ctx, isPrerelease) })
	taggedAsserts.Go(func() error { return env.assertMavenCentralBundle(ctx) })
	taggedAsserts.Go(func() error { return env.assertNpmVersion(ctx, isPrerelease) })
	taggedAsserts.Go(func() error { return env.assertHelmTags(ctx) })
	taggedAsserts.Go(func() error { return env.assertSDKTags(ctx) })
	taggedAsserts.Go(func() (err error) {
		phpRefs, err = env.phpRefs(ctx)
		return err
	})
	if err := taggedAsserts.Wait(); err != nil {
		return err
	}

	// Rerunning a release must finish it, as when a run fails partway and is
	// rerun on a fresh runner. Package registries reject re-uploads, so the
	// rerun must recognize what they already have instead of uploading again.
	rerunStart := time.Now()
	rerunOut, err := env.runReleasePublish(ctx, engine, env.releaseTag, publishCheckRegistryPass, "-rerun")
	if err != nil {
		return err
	}
	if err := requireNotContains(rerunOut, "Error while publishing", "rerunning a release should complete"); err != nil {
		return err
	}
	for _, sdk := range []string{"🐍 Python SDK", "⬢ TypeScript SDK", "🧪 Elixir SDK", "⚙️ Rust SDK", "☕ Java SDK", "💎 Ruby SDK"} {
		if err := requireContains(rerunOut, "- [x] "+sdk+" (already published", "rerunning a release should find the "+sdk+" already published"); err != nil {
			return err
		}
	}
	if err := env.assertNoRegistryUploadsSince(ctx, rerunStart); err != nil {
		return err
	}
	rerunPHPRefs, err := env.phpRefs(ctx)
	if err != nil {
		return err
	}
	if rerunPHPRefs != phpRefs {
		return fmt.Errorf("rerunning a release should push nothing to the PHP repositories:\nbefore:\n%s\nafter:\n%s", phpRefs, rerunPHPRefs)
	}
	return nil
}

func (env *publishCheckEnv) phpRefs(ctx context.Context) (string, error) {
	return env.gitStdout(ctx, `
git ls-remote "$PHP_SDK_DEST_REMOTE"
git ls-remote "$PHP_CLIENTS_CORE_DEST_REMOTE"
`)
}

// assertNoRegistryUploadsSince checks that no package registry upload was
// attempted after since.
func (env *publishCheckEnv) assertNoRegistryUploadsSince(ctx context.Context, since time.Time) error {
	events, err := env.mockEvents(ctx)
	if err != nil {
		return err
	}
	uploads := map[string]bool{
		"pypi_publish": true, "pypi_publish_identical": true, "pypi_publish_conflict": true,
		"hex_publish": true, "hex_publish_duplicate": true, "hex_docs_publish": true,
		"cargo_publish": true, "cargo_publish_duplicate": true,
		"central_upload": true, "gem_push": true,
	}
	for _, line := range strings.Split(events, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var event struct {
			Kind string  `json:"kind"`
			Time float64 `json:"time"`
			Path string  `json:"path"`
		}
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			return fmt.Errorf("parse mock event %q: %w", line, err)
		}
		if uploads[event.Kind] && int64(event.Time) >= since.Unix() {
			return fmt.Errorf("rerunning a release should not upload to package registries again, but got %s %s", event.Kind, event.Path)
		}
	}
	return nil
}

func newPublishCheckEnv(ctx context.Context, source *dagger.Directory) (*publishCheckEnv, error) {
	platform, platformArchive, err := publishCheckPlatform(ctx)
	if err != nil {
		return nil, err
	}
	releaseTag, releaseVersion, err := publishCheckRelease(ctx, source)
	if err != nil {
		return nil, err
	}
	releaseEngineImage, err := publishWorkflowEngineImage(ctx, source)
	if err != nil {
		return nil, err
	}

	// A stable release reads release notes from a changelog file per published
	// component: the root .changes/<tag>.md for the engine and CLI (cli-dev's
	// publish step), and <component>/.changes/<tag>.md for each SDK and the Helm
	// chart (Changie.lookupEntry, used when cutting their GitHub releases). The
	// pre-release working tree under test carries none of these until the release
	// is actually cut, so stub them all.
	//
	// The check inspects each resulting release body (see the embedded python
	// below), asserting it mentions its own release tag, carries a "What to do
	// next?" follow-up section, and (for the root release) has at least one
	// "### Added/Changed/Fixed" section. Component release tags are
	// "<component>/<version>" (e.g. "sdk/go/v1.0.0") while the root engine/CLI
	// tag is just the version, so title each stub with its own tag — mirroring
	// the real changelog headers (e.g. "## sdk/go/v0.11.0 - <date>").
	// A component's changelog path and its release tag usually match, but not
	// always: the Helm chart's notes live under helm/dagger/ while its release
	// is tagged helm/chart/. Write each stub to its path but title it with its
	// tag (the string the check looks for in the body).
	for _, c := range []struct{ path, tag string }{
		{"", ""}, // engine + CLI (root .changes, tagged just <version>)
		{"sdk/go/", "sdk/go/"},
		{"sdk/python/", "sdk/python/"},
		{"sdk/typescript/", "sdk/typescript/"},
		{"sdk/elixir/", "sdk/elixir/"},
		{"sdk/rust/", "sdk/rust/"},
		{"sdk/php/", "sdk/php/"},
		{"helm/dagger/", "helm/chart/"},
	} {
		tag := c.tag + releaseTag // "v1.0.0", "sdk/go/v1.0.0", "helm/chart/v1.0.0"
		notes := "## " + tag + "\n\n" +
			"### Changed\n\n" +
			"- Publish-check placeholder entry.\n\n" +
			"### What to do next?\n\n" +
			"- Read the [documentation](https://docs.dagger.io)\n"
		source = source.WithNewFile(c.path+".changes/"+releaseTag+".md", notes)
	}

	env := &publishCheckEnv{
		source:             source,
		releaseTag:         releaseTag,
		releaseVersion:     releaseVersion,
		releaseEngineImage: releaseEngineImage,
		awsBucket:          "dagger-release-test-" + strings.ToLower(randomID()),
		platform:           platform,
		platformArchive:    platformArchive,
	}

	gitSetup := publishCheckTools("git").
		WithDirectory("/root/repo", source).
		WithNewFile("/root/create-release-repo.sh", `#!/bin/sh
set -e -u -x

git config --global user.email "test@dagger.io"
git config --global user.name "Test User"
git config --global init.defaultBranch main

cd /root/repo
rm -rf .git
git init
git checkout -B main
find . -mindepth 2 -name .git -print -exec rm -rf {} +
git add -A
git commit -m "initial release source"

mkdir -p /root/srv
git clone --no-local --bare . /root/srv/repo
for repo in repo go-sdk.git php-sdk.git php-clients-core.git; do
	if [ "$repo" != "repo" ]; then
		git init --bare "/root/srv/$repo"
	fi
	git -C "/root/srv/$repo" config http.receivepack true
	git -C "/root/srv/$repo" update-server-info
done

git clone /root/srv/php-sdk.git /root/php-sdk
cd /root/php-sdk
for dir in runtime scripts tests; do
	mkdir "$dir"
	touch "$dir/file"
done
git add -A
git commit -m "earlier PHP SDK"
git push origin HEAD:main
`).
		WithExec([]string{"sh", "/root/create-release-repo.sh"})

	env.gitWorktree = gitSetup.Directory("/root/repo")
	gitDir := gitSetup.Directory("/root/srv")
	gitHostname := "git.test"
	env.gitSvc, env.repoURL = gitSmartHTTPServiceDir(gitHostname, gitDir)
	env.repoURL += "/repo"
	env.goSDKDestRemote = strings.TrimSuffix(env.repoURL, "/repo") + "/go-sdk.git"
	env.phpSDKDestRemote = strings.TrimSuffix(env.repoURL, "/repo") + "/php-sdk.git"
	env.phpClientsCoreDestRemote = strings.TrimSuffix(env.repoURL, "/repo") + "/php-clients-core.git"
	env.gitHost, err = serviceHost(env.repoURL)
	if err != nil {
		return nil, err
	}

	// The registry's storage lives on a cache volume so assertPublishOrder can
	// read when each engine tag was pushed.
	env.registryStorage = core.NewCacheVolume("release-registry-storage-" + randomID())
	env.registrySvc = core.NewContainer().
		From("registry:3").
		WithMountedCache("/var/lib/registry", env.registryStorage).
		WithNewFile("/auth/htpasswd", publishCheckRegistryUser+":$2y$05$/iP8ud0Fs8o3NLlElyfVVOp6LesJl3oRLYoc3neArZKWX10OhynSC").
		WithEnvVariable("REGISTRY_AUTH", "htpasswd").
		WithEnvVariable("REGISTRY_AUTH_HTPASSWD_REALM", "Registry Realm").
		WithEnvVariable("REGISTRY_AUTH_HTPASSWD_PATH", "/auth/htpasswd").
		WithExposedPort(5000, dagger.ContainerWithExposedPortOpts{Protocol: dagger.NetworkProtocolTcp}).
		AsService()

	env.motoSvc = core.NewContainer().
		From("motoserver/moto:latest").
		WithExposedPort(5000, dagger.ContainerWithExposedPortOpts{Protocol: dagger.NetworkProtocolTcp}).
		AsService(dagger.ContainerAsServiceOpts{UseEntrypoint: true})

	env.verdaccio = core.NewContainer().
		From("verdaccio/verdaccio:5").
		WithNewFile("/verdaccio/conf/config.yaml", verdaccioConfig).
		WithExposedPort(4873, dagger.ContainerWithExposedPortOpts{Protocol: dagger.NetworkProtocolTcp}).
		AsService(dagger.ContainerAsServiceOpts{UseEntrypoint: true})

	keys := core.NewContainer().
		From("python:3.12-alpine").
		WithExec([]string{"apk", "add", "--no-cache", "gnupg"}).
		WithExec([]string{"sh", "-ec", `
export GNUPGHOME="$(mktemp -d)"
gpg --batch --pinentry-mode loopback --passphrase publish-check --quick-gen-key "Publish Check <publish-check@dagger.invalid>" ed25519 sign never
gpg --batch --pinentry-mode loopback --passphrase publish-check --armor --export-secret-keys > /secret.asc
gpg --armor --export > /public.asc
`})
	env.mavenKeys = keys

	env.mockSvc = env.newMockServer().AsService(dagger.ContainerAsServiceOpts{UseEntrypoint: true})

	// The git repository and the Maven signing key both take a while to make,
	// and neither needs the other.
	var setup errgroup.Group
	setup.Go(func() error {
		commit, err := gitSetup.WithExec([]string{"git", "-C", "/root/repo", "rev-parse", "HEAD"}).Stdout(ctx)
		if err != nil {
			return fmt.Errorf("make the release git repo: %w", err)
		}
		env.commit = strings.TrimSpace(commit)
		if env.commit == "" {
			return fmt.Errorf("created release git repo has empty HEAD commit")
		}
		env.moduleRef = env.repoURL + "@" + env.commit
		return nil
	})
	setup.Go(func() error {
		secretKey, err := keys.File("/secret.asc").Contents(ctx)
		if err != nil {
			return fmt.Errorf("make the Maven signing key: %w", err)
		}
		env.mavenSigningKey = core.SetSecret("maven-signing-key-"+randomID(), secretKey)
		return nil
	})
	if err := setup.Wait(); err != nil {
		return nil, err
	}

	return env, nil
}

// newMockServer is the server that stands in for GitHub, Netlify and the package
// registries but npm's. It records what it's sent in mockRecords.
func (env *publishCheckEnv) newMockServer() *dagger.Container {
	env.certs = newReleaseCheckCerts("ca")
	githubCert, githubKey := env.certs.newServerCerts("github.test")
	env.mockRecords = core.NewCacheVolume("release-mock-records-" + randomID())
	return core.NewContainer().
		From("python:3.12-alpine").
		WithMountedFile("/certs/github.test.crt", githubCert).
		WithMountedFile("/certs/github.test.key", githubKey).
		WithMountedCache("/records", env.mockRecords).
		WithNewFile("/server.py", releaseMockServerScript).
		WithEnvVariable("PUBLISH_CHECK_TAG", env.releaseTag).
		WithExposedPort(443, dagger.ContainerWithExposedPortOpts{Protocol: dagger.NetworkProtocolTcp}).
		WithExposedPort(8080, dagger.ContainerWithExposedPortOpts{Protocol: dagger.NetworkProtocolTcp}).
		WithEntrypoint([]string{"python", "/server.py"})
}

func publishCheckRelease(ctx context.Context, source *dagger.Directory) (tag, version string, rerr error) {
	chartYaml, err := source.File("helm/dagger/Chart.yaml").Contents(ctx)
	if err != nil {
		return "", "", fmt.Errorf("read Helm chart metadata: %w", err)
	}
	var chart struct {
		Version string `json:"version"`
	}
	if err := yaml.Unmarshal([]byte(chartYaml), &chart); err != nil {
		return "", "", fmt.Errorf("parse Helm chart metadata: %w", err)
	}

	version = strings.TrimSpace(chart.Version)
	if version == "" {
		return "", "", fmt.Errorf("helm chart version is empty")
	}
	tag = version
	if !strings.HasPrefix(tag, "v") {
		tag = "v" + tag
	}
	if !semver.IsValid(tag) {
		return "", "", fmt.Errorf("helm chart version %q does not produce a valid release tag", version)
	}
	return tag, strings.TrimPrefix(tag, "v"), nil
}

func (env *publishCheckEnv) releaseEngine() *dagger.Service {
	// The nested engine's own network, apart from those of the engines it runs
	// among.
	const networkCIDR = "10.91.0.0/16"

	// Release runs on the engine the Publish workflow publishes with, not on
	// one built from the tree: that is the engine a real publish runs on.
	// This replaces the image's default engine.json, so keep a docker.io
	// mirror: without it the release engine pulls straight from Docker Hub.
	engineCtr := core.NewContainer().
		From(env.releaseEngineImage).
		WithNewFile("/etc/dagger/engine.json", `{
  "registries": {
    "docker.io": {
      "mirrors": ["mirror.gcr.io"]
    },
    "`+publishCheckRegistryAddress+`": {
      "http": true
    }
  }
}`).
		WithServiceBinding(env.gitHost, env.gitSvc).
		WithServiceBinding(publishCheckRegistryHost, env.registrySvc).
		WithServiceBinding("moto", env.motoSvc).
		WithServiceBinding("verdaccio", env.verdaccio).
		WithServiceBinding("mock", env.mockSvc).
		WithServiceBinding("github.test", env.mockSvc).
		WithExposedPort(1234, dagger.ContainerWithExposedPortOpts{Protocol: dagger.NetworkProtocolTcp}).
		WithMountedCache(publishCheckEngineStateDir, core.NewCacheVolume("release-publish-nested-engine-state-"+randomID()), dagger.ContainerWithMountedCacheOpts{
			Sharing: dagger.CacheSharingModeLocked,
		})

	return engineCtr.AsService(dagger.ContainerAsServiceOpts{
		Args: []string{
			"--addr", "tcp://0.0.0.0:1234",
			"--network-name", "dagger-dev",
			"--network-cidr", networkCIDR,
		},
		UseEntrypoint:            true,
		InsecureRootCapabilities: true,
	})
}

// client is a container with the CLI of the release engine's version, bound
// to engine.
func (env *publishCheckEnv) client(engine *dagger.Service) *dagger.Container {
	cli := core.NewContainer().From(env.releaseEngineImage).File(publishCheckEngineCLIPath)
	return wolfi.New().
		Container(wolfi.WolfiContainerOpts{
			Packages: []string{"apk-tools", "ca-certificates", "curl", "git"},
		}).
		WithEnvVariable("HOME", "/root").
		WithDirectory("/src", env.gitWorktree).
		WithWorkdir("/src").
		WithServiceBinding(env.gitHost, env.gitSvc).
		WithServiceBinding(publishCheckRegistryHost, env.registrySvc).
		WithServiceBinding("moto", env.motoSvc).
		WithServiceBinding("verdaccio", env.verdaccio).
		WithServiceBinding("mock", env.mockSvc).
		WithServiceBinding("github.test", env.mockSvc).
		WithMountedFile("/github-ca.pem", env.certs.caRootCert).
		WithServiceBinding("dagger-engine", engine).
		WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", "tcp://dagger-engine:1234").
		WithMountedFile("/.dagger-cli", cli).
		WithEnvVariable("_EXPERIMENTAL_DAGGER_CLI_BIN", "/.dagger-cli").
		WithSymlink("/.dagger-cli", "/usr/local/bin/dagger")
}

// publishWorkflowEngineImage is the engine image the Publish workflow runs
// release on: the dagger version .github/actions/call runs by default.
func publishWorkflowEngineImage(ctx context.Context, source *dagger.Directory) (string, error) {
	const path = ".github/actions/call/action.yml"
	contents, err := source.File(path).Contents(ctx)
	if err != nil {
		return "", err
	}
	var action struct {
		Inputs map[string]struct {
			Default string `json:"default"`
		} `json:"inputs"`
	}
	if err := yaml.Unmarshal([]byte(contents), &action); err != nil {
		return "", fmt.Errorf("parse %s: %w", path, err)
	}
	version := action.Inputs["version"].Default
	if !semver.IsValid(version) {
		return "", fmt.Errorf("%s: the version input's default %q is not a version", path, version)
	}
	return "registry.dagger.io/engine:" + version, nil
}

// runReleasePublish runs release publish for tag in the nested engine.
// tokenSuffix is appended to the fake package registry, Netlify and AWS
// tokens. Secrets are cached by value, so a new suffix makes every step that
// uses them run again, like a rerun on a fresh CI runner instead of a cache
// hit. The GitHub token keeps its value: the Helm publish also logs in to
// the local registry with it.
func (env *publishCheckEnv) runReleasePublish(ctx context.Context, engine *dagger.Service, tag, registryPassword, tokenSuffix string) (string, error) {
	script := `set +e
	env -u DAGGER_SESSION_PORT -u DAGGER_SESSION_TOKEN dagger --progress=plain -W "$MODULE_REF" call release publish \
  --tag "$RELEASE_TAG" --commit "$RELEASE_COMMIT" \
  --registry-image "` + publishCheckRegistryImage + `" \
  --registry-username "` + publishCheckRegistryUser + `" \
  --registry-password=env://REGISTRY_PASSWORD \
  --github-token=env://FAKE_GITHUB_TOKEN \
  --github-org-name "dagger" \
  --github-host "github.test" \
  --github-ca-cert "/github-ca.pem" \
  --netlify-token=env://FAKE_NETLIFY_TOKEN \
  --netlify-api-url "http://mock:8080/netlify/api/v1" \
  --pypi-token=env://FAKE_PYPI_TOKEN \
  --pypi-clients-core-token=env://FAKE_PYPI_CLIENTS_CORE_TOKEN \
  --pypi-url "http://mock:8080/pypi/legacy/" \
  --npm-token=env://FAKE_NPM_TOKEN \
  --npm-registry-url "http://verdaccio:4873" \
  --hex-api-key=env://FAKE_HEX_API_KEY \
  --hex-api-url "http://mock:8080/hex/api" \
  --cargo-registry-token=env://FAKE_CARGO_REGISTRY_TOKEN \
  --cargo-registry-index "sparse+http://mock:8080/cargo/" \
  --aws-access-key-id=env://AWS_ACCESS_KEY_ID \
  --aws-secret-access-key=env://AWS_SECRET_ACCESS_KEY \
  --aws-region "us-east-1" \
  --aws-bucket "$AWS_BUCKET" \
  --aws-cloudfront-distribution "$AWS_CLOUDFRONT_DISTRIBUTION" \
  --aws-endpoint-url "http://moto:5000" \
  --artefacts-fqdn "mock:8080" \
  --go-sdk-dest-remote "$GO_SDK_DEST_REMOTE" \
  --php-sdk-dest-remote "$PHP_SDK_DEST_REMOTE" \
  --php-clients-core-dest-remote "$PHP_CLIENTS_CORE_DEST_REMOTE" \
  --maven-central-token=env://FAKE_MAVEN_CENTRAL_TOKEN \
  --maven-signing-key=env://MAVEN_SIGNING_KEY \
  --maven-signing-passphrase=env://MAVEN_SIGNING_PASSPHRASE \
  --maven-central-url "http://mock:8080/central" \
  --maven-repository-url "http://mock:8080/maven2" \
  --maven-snapshots-url "http://mock:8080/maven-snapshots/" \
  --rubygems-api-key=env://FAKE_RUBYGEMS_API_KEY \
  --rubygems-url "http://mock:8080/rubygems" \
  --helm-registry "registry.localhost:5000/dagger" \
  markdown > /tmp/publish.log 2>&1
status=$?
cat /tmp/publish.log
exit "$status"
`

	out, err := env.client(engine).
		WithSecretVariable("REGISTRY_PASSWORD", core.SetSecret("release-registry-password-"+randomID(), registryPassword)).
		WithSecretVariable("FAKE_GITHUB_TOKEN", core.SetSecret("fake-github-token-"+randomID(), publishCheckRegistryPass)).
		WithSecretVariable("FAKE_NETLIFY_TOKEN", core.SetSecret("fake-netlify-token-"+randomID(), "fake-netlify-token"+tokenSuffix)).
		WithSecretVariable("FAKE_PYPI_TOKEN", core.SetSecret("fake-pypi-token-"+randomID(), "fake-pypi-token"+tokenSuffix)).
		WithSecretVariable("FAKE_PYPI_CLIENTS_CORE_TOKEN", core.SetSecret("fake-clients-core-token-"+randomID(), "fake-clients-core-token"+tokenSuffix)).
		WithSecretVariable("FAKE_NPM_TOKEN", core.SetSecret("fake-npm-token-"+randomID(), "fake-npm-token"+tokenSuffix)).
		WithSecretVariable("FAKE_HEX_API_KEY", core.SetSecret("fake-hex-api-key-"+randomID(), "fake-hex-api-key"+tokenSuffix)).
		WithSecretVariable("FAKE_CARGO_REGISTRY_TOKEN", core.SetSecret("fake-cargo-token-"+randomID(), "fake-cargo-token"+tokenSuffix)).
		WithSecretVariable("FAKE_MAVEN_CENTRAL_TOKEN", core.SetSecret("fake-maven-central-token-"+randomID(), "fake-central-user:fake-central-pass"+tokenSuffix)).
		WithSecretVariable("MAVEN_SIGNING_KEY", env.mavenSigningKey).
		WithSecretVariable("FAKE_RUBYGEMS_API_KEY", core.SetSecret("fake-rubygems-api-key-"+randomID(), "fake-rubygems-api-key"+tokenSuffix)).
		WithSecretVariable("MAVEN_SIGNING_PASSPHRASE", core.SetSecret("maven-signing-passphrase-"+randomID(), "publish-check")).
		WithSecretVariable("AWS_ACCESS_KEY_ID", core.SetSecret("fake-aws-access-key-"+randomID(), "test"+tokenSuffix)).
		WithSecretVariable("AWS_SECRET_ACCESS_KEY", core.SetSecret("fake-aws-secret-key-"+randomID(), "test"+tokenSuffix)).
		WithEnvVariable("MODULE_REF", env.moduleRef).
		WithEnvVariable("RELEASE_TAG", tag).
		WithEnvVariable("RELEASE_COMMIT", env.commit).
		WithEnvVariable("AWS_BUCKET", env.awsBucket).
		WithEnvVariable("AWS_CLOUDFRONT_DISTRIBUTION", env.awsCloudfrontDistribution).
		WithEnvVariable("GO_SDK_DEST_REMOTE", env.goSDKDestRemote).
		WithEnvVariable("PHP_SDK_DEST_REMOTE", env.phpSDKDestRemote).
		WithEnvVariable("PHP_CLIENTS_CORE_DEST_REMOTE", env.phpClientsCoreDestRemote).
		WithEnvVariable("PUBLISH_RUN_CACHE_BUSTER", randomID()).
		WithExec([]string{"sh", "-ec", script}).
		Stdout(ctx)
	if err != nil {
		return out, fmt.Errorf("release publish %s failed: %w\n%s", tag, err, out)
	}
	return out, nil
}

func (env *publishCheckEnv) gitStdout(ctx context.Context, script string) (string, error) {
	out, err := publishCheckTools("git").
		With(gitUserConfig).
		WithServiceBinding(env.gitHost, env.gitSvc).
		WithWorkdir("/src").
		WithEnvVariable("REPO_URL", env.repoURL).
		WithEnvVariable("RELEASE_TAG", env.releaseTag).
		WithEnvVariable("RELEASE_COMMIT", env.commit).
		WithEnvVariable("GO_SDK_DEST_REMOTE", env.goSDKDestRemote).
		WithEnvVariable("PHP_SDK_DEST_REMOTE", env.phpSDKDestRemote).
		WithEnvVariable("PHP_CLIENTS_CORE_DEST_REMOTE", env.phpClientsCoreDestRemote).
		WithEnvVariable("GIT_CACHE_BUSTER", randomID()).
		WithExec([]string{"sh", "-ec", script}).
		Stdout(ctx)
	if err != nil {
		return out, fmt.Errorf("git command failed: %w\n%s", err, out)
	}
	return strings.TrimSpace(out), nil
}

func (env *publishCheckEnv) gitWorktreeStdout(ctx context.Context, script string) (string, error) {
	out, err := publishCheckTools("git").
		With(gitUserConfig).
		WithServiceBinding(env.gitHost, env.gitSvc).
		WithDirectory("/src", env.gitWorktree).
		WithWorkdir("/src").
		WithEnvVariable("REPO_URL", env.repoURL).
		WithEnvVariable("RELEASE_TAG", env.releaseTag).
		WithEnvVariable("RELEASE_COMMIT", env.commit).
		WithEnvVariable("GIT_CACHE_BUSTER", randomID()).
		WithExec([]string{"sh", "-ec", script}).
		Stdout(ctx)
	if err != nil {
		return out, fmt.Errorf("git worktree command failed: %w\n%s", err, out)
	}
	return strings.TrimSpace(out), nil
}

// publishCheckTools is a Wolfi container with pkgs, for the check's own steps.
// It is for the engine's platform, which is the check's platform too (see
// publishCheckPlatform).
func publishCheckTools(pkgs ...string) *dagger.Container {
	return wolfi.New().Container(wolfi.WolfiContainerOpts{Packages: pkgs})
}

// awsCLI is a container with the AWS CLI, curl and pkgs, set up to talk to the
// mock AWS service.
func (env *publishCheckEnv) awsCLI(pkgs ...string) *dagger.Container {
	return publishCheckTools(append([]string{"aws-cli-v2", "curl"}, pkgs...)...).
		WithServiceBinding("moto", env.motoSvc).
		WithEnvVariable("AWS_ACCESS_KEY_ID", "test").
		WithEnvVariable("AWS_SECRET_ACCESS_KEY", "test").
		WithEnvVariable("AWS_REGION", "us-east-1").
		WithEnvVariable("AWS_ENDPOINT_URL", "http://moto:5000").
		WithEnvVariable("AWS_EC2_METADATA_DISABLED", "true")
}

func (env *publishCheckEnv) createAWSFixtures(ctx context.Context) (string, error) {
	// The mock keeps what it is given in memory. Start it for the rest of the
	// session: left to its bindings, it would stop ten seconds after the
	// container below, and a release engine that starts later than that would
	// get another one, without the bucket.
	if _, err := env.motoSvc.Start(ctx); err != nil {
		return "", fmt.Errorf("start mock AWS service: %w", err)
	}
	out, err := env.awsCLI().
		WithEnvVariable("AWS_BUCKET", env.awsBucket).
		WithNewFile("/tmp/distribution.json", `{
  "CallerReference": "`+randomID()+`",
  "Comment": "dagger release publish check",
  "Enabled": true,
  "Origins": {
    "Quantity": 1,
    "Items": [{
      "Id": "origin",
      "DomainName": "example.com",
      "CustomOriginConfig": {
        "HTTPPort": 80,
        "HTTPSPort": 443,
        "OriginProtocolPolicy": "http-only",
        "OriginSslProtocols": {"Quantity": 1, "Items": ["TLSv1.2"]}
      }
    }]
  },
  "DefaultCacheBehavior": {
    "TargetOriginId": "origin",
    "ViewerProtocolPolicy": "allow-all",
    "TrustedSigners": {"Enabled": false, "Quantity": 0},
    "ForwardedValues": {"QueryString": false, "Cookies": {"Forward": "none"}},
    "MinTTL": 0
  }
}`).
		WithExec([]string{"sh", "-ec", `
aws --endpoint-url "$AWS_ENDPOINT_URL" s3 mb "s3://$AWS_BUCKET" >/dev/null
aws --endpoint-url "$AWS_ENDPOINT_URL" cloudfront create-distribution \
  --distribution-config file:///tmp/distribution.json \
  --query 'Distribution.Id' --output text
`}).
		Stdout(ctx)
	if err != nil {
		return "", fmt.Errorf("create mock AWS fixtures: %w", err)
	}
	out = strings.TrimSpace(out)
	if out == "" {
		return "", fmt.Errorf("create mock AWS fixtures: empty CloudFront distribution id")
	}
	return out, nil
}

func (env *publishCheckEnv) assertMockEvents(ctx context.Context) error {
	events, err := env.mockEvents(ctx)
	if err != nil {
		return err
	}

	for _, needle := range []string{
		`"kind": "netlify_list_deploys"`,
		`"kind": "netlify_restore"`,
		`"kind": "pypi_publish"`,
		`"kind": "hex_publish"`,
		`"kind": "hex_docs_publish"`,
		`"kind": "cargo_publish"`,
		`"crate_version": "` + env.releaseVersion + `"`,
	} {
		if err := requireContains(events, needle, "mock endpoint should receive expected request"); err != nil {
			return err
		}
	}
	return nil
}

// assertPublishOrder checks that nothing user-visible went out before the
// engine image it depends on: every S3 object written and every write request
// the mock endpoints received since the publish started must come no earlier
// than the last engine tag pushed during that publish. All mock services run
// on the same host, so their clocks agree; S3 LastModified has one-second
// resolution, so times are compared in whole seconds.
func (env *publishCheckEnv) assertPublishOrder(ctx context.Context, ref string, since time.Time) error {
	return env.checkPublishWrites(ctx, ref, since, false)
}

// assertNothingPublished checks that a publish that should have stopped early
// pushed no engine tag and wrote nothing to S3 or the mock endpoints.
func (env *publishCheckEnv) assertNothingPublished(ctx context.Context, ref string, since time.Time) error {
	return env.checkPublishWrites(ctx, ref, since, true)
}

func (env *publishCheckEnv) checkPublishWrites(ctx context.Context, ref string, since time.Time, expectNothing bool) error {
	out, err := env.awsCLI("python3").
		WithMountedCache("/records", env.mockRecords).
		WithMountedCache("/registry", env.registryStorage).
		WithEnvVariable("AWS_BUCKET", env.awsBucket).
		WithEnvVariable("PUBLISH_REF", ref).
		WithEnvVariable("PUBLISH_SINCE", fmt.Sprint(since.Unix())).
		WithEnvVariable("EXPECT_NOTHING", fmt.Sprint(expectNothing)).
		WithExec([]string{"sh", "-ec", `
set -eu
aws --endpoint-url "$AWS_ENDPOINT_URL" s3api list-objects-v2 --bucket "$AWS_BUCKET" > /tmp/s3-objects.json
python3 - <<'PY'
import datetime
import glob
import json
import os
import sys

def fail(msg):
    print(msg, file=sys.stderr)
    raise SystemExit(1)

def utc(ts):
    return datetime.datetime.fromtimestamp(ts, datetime.timezone.utc).strftime("%H:%M:%S")

ref = os.environ["PUBLISH_REF"]
since = int(os.environ["PUBLISH_SINCE"])

engine_tags = {}
for link in glob.glob("/registry/docker/registry/v2/repositories/dagger/engine/_manifests/tags/*/current/link"):
    pushed = int(os.stat(link).st_mtime)
    if pushed >= since:
        engine_tags[link.split("/")[-3]] = pushed

writes = []
listing = json.load(open("/tmp/s3-objects.json", encoding="utf-8"))
for obj in listing.get("Contents") or []:
    modified = int(datetime.datetime.fromisoformat(obj["LastModified"].replace("Z", "+00:00")).timestamp())
    if modified >= since:
        writes.append((modified, "s3://" + obj["Key"]))
s3_writes = len(writes)
# The mock server creates its records file on its first request, which a main
# publish may never make.
events = []
if os.path.exists("/records/events.jsonl"):
    with open("/records/events.jsonl", encoding="utf-8") as f:
        events = [json.loads(line) for line in f if line.strip()]
for event in events:
    if event.get("method") not in ("POST", "PUT", "PATCH", "DELETE"):
        continue
    at = int(event.get("time", 0))
    if at >= since:
        writes.append((at, event.get("method") + " " + event.get("path", "")))
writes.sort()

if os.environ["EXPECT_NOTHING"] == "true":
    if writes or engine_tags:
        lines = [f"  {utc(at)} {what}" for at, what in writes[:10]]
        fail(
            f"{ref}: expected nothing to be published, but engine tags [{', '.join(sorted(engine_tags))}] were pushed "
            f"and {len(writes)} writes went public:\n" + "\n".join(lines)
        )
    print(f"{ref}: nothing was published, as expected")
    raise SystemExit(0)

if not writes:
    fail(f"{ref} publish: expected S3 objects or mock endpoint writes, found none")
if not engine_tags:
    fail(f"{ref} publish: {len(writes)} writes went public but no engine tag was pushed; first: {writes[0][1]} at {utc(writes[0][0])}")

engine_done = max(engine_tags.values())
early = [w for w in writes if w[0] < engine_done]
if early:
    lines = [f"  {utc(at)} {what}" for at, what in early[:10]]
    fail(
        f"{ref} publish: {len(early)} of {len(writes)} writes went public before the last engine tag was pushed at {utc(engine_done)} "
        f"(tags: {', '.join(sorted(engine_tags))}); earliest:\n" + "\n".join(lines)
    )
print(
    f"{ref} publish order ok: engine tags {', '.join(sorted(engine_tags))} pushed by {utc(engine_done)}; "
    f"{s3_writes} S3 objects and {len(writes) - s3_writes} mock endpoint writes from {utc(writes[0][0])} "
    f"({writes[0][1]}, {writes[0][0] - engine_done}s after) to {utc(writes[-1][0])}"
)
for at, what in writes:
    print(f"  {utc(at)} {what}")
PY
`}).
		Stdout(ctx)
	if err != nil {
		return fmt.Errorf("check %s publish order: %w", ref, err)
	}
	fmt.Println(strings.TrimSpace(out))
	return nil
}

func (env *publishCheckEnv) assertInitialCLIReleaseOutputs(ctx context.Context) error {
	var archiveSets errgroup.Group
	archiveSets.Go(func() error {
		if err := env.assertS3ArchiveSet(ctx, "dagger/main/"+env.commit, publishCheckArchiveNames(env.commit), false); err != nil {
			return fmt.Errorf("check main SHA CLI artifacts: %w", err)
		}
		return nil
	})
	archiveSets.Go(func() error {
		if err := env.assertS3ArchiveSet(ctx, "dagger/main/head", publishCheckArchiveNames("head"), false); err != nil {
			return fmt.Errorf("check main head CLI artifacts: %w", err)
		}
		return nil
	})
	if err := archiveSets.Wait(); err != nil {
		return err
	}

	events, err := env.mockEvents(ctx)
	if err != nil {
		return err
	}
	for _, needle := range []string{
		`"kind": "github_release_create"`,
		`"kind": "github_release_asset_upload"`,
		`/api/v3/repos/dagger/nix/contents/pkgs/dagger/default.nix`,
		`/api/v3/repos/dagger/homebrew-tap/contents/dagger.rb`,
		`/api/v3/repos/dagger/winget-pkgs/contents/`,
		`/api/v3/repos/microsoft/winget-pkgs/pulls`,
	} {
		if err := requireNotContains(events, needle, "initial main publish should not perform stable CLI publishing"); err != nil {
			return err
		}
	}
	return nil
}

func (env *publishCheckEnv) assertPrereleaseStableOutputsAbsent(ctx context.Context) error {
	events, err := env.mockEvents(ctx)
	if err != nil {
		return err
	}

	for _, needle := range []string{
		`"kind": "github_release_lookup"`,
		`"kind": "github_release_create"`,
		`"kind": "github_release_update"`,
		`"kind": "github_release_asset_list"`,
		`"kind": "github_release_asset_delete"`,
		`"kind": "github_release_asset_upload"`,
		`"kind": "github_release_publish"`,
	} {
		msg := "prerelease should not perform stable release publishing"
		if err := requireNotContains(events, needle, msg); err != nil {
			return err
		}
	}
	return nil
}

func (env *publishCheckEnv) assertStableCLIReleaseArtifacts(ctx context.Context) error {
	return env.assertS3ArchiveSet(ctx, "dagger/releases/"+env.releaseVersion, publishCheckArchiveNames(env.releaseTag), true)
}

func (env *publishCheckEnv) assertCLIPublishMetadata(ctx context.Context) error {
	isPrerelease := "0"
	if semver.Prerelease(env.releaseTag) != "" {
		isPrerelease = "1"
	}
	_, err := env.awsCLI("python3").
		WithEnvVariable("AWS_BUCKET", env.awsBucket).
		WithEnvVariable("AWS_CLOUDFRONT_DISTRIBUTION", env.awsCloudfrontDistribution).
		WithEnvVariable("RELEASE_TAG", env.releaseTag).
		WithEnvVariable("RELEASE_VERSION", env.releaseVersion).
		WithEnvVariable("RELEASE_COMMIT", env.commit).
		WithEnvVariable("IS_PRERELEASE", isPrerelease).
		WithExec([]string{"sh", "-ec", `
set -eu
aws --endpoint-url "$AWS_ENDPOINT_URL" s3api list-objects-v2 --bucket "$AWS_BUCKET" > /tmp/s3-objects.json
latest_keys="dagger/latest_version dagger/versions/latest"
if [ "$IS_PRERELEASE" = "1" ]; then
	latest_keys=""
fi
for key in $latest_keys dagger/versions/${RELEASE_VERSION%.*} dagger/install.sh dagger/install.ps1; do
	aws --endpoint-url "$AWS_ENDPOINT_URL" s3 cp "s3://$AWS_BUCKET/$key" "/tmp/$(basename "$key")" >/dev/null
done
aws --endpoint-url "$AWS_ENDPOINT_URL" cloudfront list-invalidations --distribution-id "$AWS_CLOUDFRONT_DISTRIBUTION" > /tmp/cloudfront-invalidations.json
python3 - <<'PY' > /tmp/cloudfront-invalidation-ids
import json
data = json.load(open("/tmp/cloudfront-invalidations.json", encoding="utf-8"))
items = data.get("InvalidationList", {}).get("Items") or []
for item in items:
    if item.get("Id"):
        print(item["Id"])
PY
: > /tmp/cloudfront-invalidation-details.jsonl
while IFS= read -r invalidation_id; do
	[ -n "$invalidation_id" ] || continue
	aws --endpoint-url "$AWS_ENDPOINT_URL" cloudfront get-invalidation \
		--distribution-id "$AWS_CLOUDFRONT_DISTRIBUTION" \
		--id "$invalidation_id" >> /tmp/cloudfront-invalidation-details.jsonl
	printf '\n' >> /tmp/cloudfront-invalidation-details.jsonl
done < /tmp/cloudfront-invalidation-ids
python3 - <<'PY'
import json
import os
import sys

def fail(msg):
    print(msg, file=sys.stderr)
    raise SystemExit(1)

tag = os.environ["RELEASE_TAG"]
version = os.environ["RELEASE_VERSION"]
commit = os.environ["RELEASE_COMMIT"]
is_prerelease = os.environ["IS_PRERELEASE"] == "1"
suffixes = [
    "darwin_amd64.tar.gz",
    "darwin_arm64.tar.gz",
    "linux_amd64.tar.gz",
    "linux_arm64.tar.gz",
    "linux_armv7.tar.gz",
    "windows_amd64.zip",
    "windows_arm64.zip",
]

expected = set()
for label, prefix in (
    (commit, "dagger/main/" + commit),
    ("head", "dagger/main/head"),
    (tag, "dagger/releases/" + version),
):
    for suffix in suffixes:
        expected.add(prefix + "/dagger_" + label + "_" + suffix)
    expected.add(prefix + "/checksums.txt")
# Mirrors the shell's ${RELEASE_VERSION%.*}: "1.0.0" -> "1.0" (stable
# major.minor pointer), "1.0.0-beta.7" -> "1.0.0-beta" (prerelease variant).
version_pointer = version.rsplit(".", 1)[0]
expected.update({
    "dagger/install.sh",
    "dagger/install.ps1",
    "dagger/versions/" + version_pointer,
})
if not is_prerelease:
    expected.update({
        "dagger/latest_version",
        "dagger/versions/latest",
    })

objects = json.load(open("/tmp/s3-objects.json", encoding="utf-8"))
actual = {item["Key"] for item in objects.get("Contents", [])}
if actual != expected:
    fail("S3 object set mismatch\nexpected: %r\nactual:   %r" % (sorted(expected), sorted(actual)))

pointers = [version_pointer]
if not is_prerelease:
    pointers += ["latest_version", "latest"]
for pointer in pointers:
    path = "/tmp/" + pointer
    got = open(path, encoding="utf-8").read()
    if got != version:
        fail(f"{pointer} should contain {version!r}, got {got!r}")

for script in ("install.sh", "install.ps1"):
    contents = open("/tmp/" + script, encoding="utf-8").read()
    if "dagger" not in contents.lower():
        fail(f"{script} did not look like a Dagger install script")

details = open("/tmp/cloudfront-invalidation-details.jsonl", encoding="utf-8").read()
if "/dagger/install.sh" not in details or "/dagger/install.ps1" not in details:
    fail("CloudFront invalidation should include install script paths: " + details)
PY
`}).
		Stdout(ctx)
	if err != nil {
		return fmt.Errorf("check CLI publish metadata: %w", err)
	}
	return nil
}

func (env *publishCheckEnv) assertS3ArchiveSet(ctx context.Context, dir string, archives []string, inspectArchives bool) error {
	inspect := "0"
	if inspectArchives {
		inspect = "1"
	}

	// py3.13-boto3 brings python3.13 with boto3. The container has no python3, so
	// both Python steps of the script name python3.13.
	_, err := env.awsCLI("coreutils", "py3.13-boto3", "unzip").
		WithEnvVariable("AWS_BUCKET", env.awsBucket).
		WithEnvVariable("S3_DIR", dir).
		WithEnvVariable("INSPECT_ARCHIVES", inspect).
		WithNewFile("/tmp/expected-artifacts", strings.Join(archives, "\n")+"\n").
		WithExec([]string{"sh", "-ec", `
set -eu
mkdir -p /tmp/artifacts

# Download every object and check its headers with one S3 client: starting the
# AWS CLI once per object and header costs far more than the requests.
python3.13 - <<'PY'
import os
import sys

import boto3

def fail(msg):
    print(msg, file=sys.stderr)
    raise SystemExit(1)

s3 = boto3.client("s3", endpoint_url=os.environ["AWS_ENDPOINT_URL"], region_name=os.environ["AWS_REGION"])
with open("/tmp/expected-artifacts", encoding="utf-8") as f:
    expected = [line.strip() for line in f if line.strip()]

for file in expected + ["checksums.txt"]:
    if file == "checksums.txt":
        expected_type = "text/plain; charset=utf-8"
    elif file.endswith(".tar.gz"):
        expected_type = "application/x-gzip"
    elif file.endswith(".zip"):
        expected_type = "application/zip"
    else:
        fail(f"unknown artifact extension for {file}")

    obj = s3.get_object(Bucket=os.environ["AWS_BUCKET"], Key=os.environ["S3_DIR"] + "/" + file)
    disposition = obj.get("ContentDisposition")
    if disposition != "attachment;filename=" + file:
        fail(f"unexpected content disposition for {file}: {disposition}")
    content_type = obj.get("ContentType")
    if content_type != expected_type:
        fail(f"unexpected content type for {file}: expected {expected_type}, got {content_type}")
    content_encoding = obj.get("ContentEncoding")
    if content_encoding:
        fail(f"unexpected content encoding for {file}: {content_encoding}")
    with open(os.path.join("/tmp/artifacts", file), "wb") as out:
        out.write(obj["Body"].read())
PY

cd /tmp/artifacts
awk '{print $2}' checksums.txt > /tmp/checksum-names
if ! sort /tmp/checksum-names | cmp -s - /tmp/checksum-names; then
	echo "checksums.txt should be sorted by artifact filename" >&2
	cat checksums.txt >&2
	exit 1
fi

while IFS= read -r file; do
	[ -n "$file" ] || continue
	matches="$(grep -F "  $file" checksums.txt | wc -l | tr -d ' ')"
	if [ "$matches" != "1" ]; then
		echo "expected exactly one checksum entry for $file, got $matches" >&2
		cat checksums.txt >&2
		exit 1
	fi
done < /tmp/expected-artifacts
sha256sum -c checksums.txt --ignore-missing >/tmp/checksums.out
cat /tmp/checksums.out

	if [ "$INSPECT_ARCHIVES" = "1" ]; then
	while IFS= read -r file; do
		[ -n "$file" ] || continue
		case "$file" in
			*.tar.gz)
				tar -tzf "$file" > /tmp/archive-list
				printf 'LICENSE\ndagger\n' > /tmp/expected-archive-list
				if ! cmp -s /tmp/expected-archive-list /tmp/archive-list; then
					echo "unexpected tar archive entries for $file" >&2
					cat /tmp/archive-list >&2
					exit 1
				fi
				;;
			*.zip)
				unzip -Z1 "$file" > /tmp/archive-list
				printf 'LICENSE\ndagger.exe\n' > /tmp/expected-archive-list
				if ! cmp -s /tmp/expected-archive-list /tmp/archive-list; then
					echo "unexpected zip archive entries for $file" >&2
					cat /tmp/archive-list >&2
					exit 1
				fi
				;;
			*)
				echo "unknown archive format: $file" >&2
				exit 1
				;;
		esac
	done < /tmp/expected-artifacts
	python3.13 - <<'PY'
import os
import stat
import struct
import sys
import tarfile
import zipfile

def fail(msg):
    print(msg, file=sys.stderr)
    raise SystemExit(1)

def check_macho(file, data, expected_cputype):
    if len(data) < 8 or data[:4] != b"\xcf\xfa\xed\xfe":
        fail(f"{file} should be a 64-bit little-endian Mach-O binary")
    cputype = struct.unpack("<I", data[4:8])[0]
    if cputype != expected_cputype:
        fail(f"{file} Mach-O cputype mismatch: expected {expected_cputype:#x}, got {cputype:#x}")

def check_elf(file, data, expected_machine, expected_class):
    if len(data) < 20 or data[:4] != b"\x7fELF":
        fail(f"{file} should be an ELF binary")
    if data[4] != expected_class:
        fail(f"{file} ELF class mismatch: expected {expected_class}, got {data[4]}")
    if data[5] != 1:
        fail(f"{file} should be little-endian ELF, got data encoding {data[5]}")
    machine = struct.unpack("<H", data[18:20])[0]
    if machine != expected_machine:
        fail(f"{file} ELF machine mismatch: expected {expected_machine}, got {machine}")

def check_pe(file, data, expected_machine):
    if len(data) < 0x40 or data[:2] != b"MZ":
        fail(f"{file} should be a PE binary")
    pe_offset = struct.unpack("<I", data[0x3c:0x40])[0]
    if len(data) < pe_offset + 6 or data[pe_offset:pe_offset+4] != b"PE\0\0":
        fail(f"{file} should contain a PE header")
    machine = struct.unpack("<H", data[pe_offset+4:pe_offset+6])[0]
    if machine != expected_machine:
        fail(f"{file} PE machine mismatch: expected {expected_machine:#x}, got {machine:#x}")

def check_binary_arch(file, data):
    if not data:
        fail(f"{file} binary should be non-empty")
    if "_darwin_amd64." in file:
        check_macho(file, data, 0x01000007)
    elif "_darwin_arm64." in file:
        check_macho(file, data, 0x0100000c)
    elif "_linux_amd64." in file:
        check_elf(file, data, 62, 2)
    elif "_linux_arm64." in file:
        check_elf(file, data, 183, 2)
    elif "_linux_armv7." in file:
        check_elf(file, data, 40, 1)
    elif "_windows_amd64." in file:
        check_pe(file, data, 0x8664)
    elif "_windows_arm64." in file:
        check_pe(file, data, 0xaa64)
    else:
        fail(f"missing binary architecture assertion for {file}")

expected = [line.strip() for line in open("/tmp/expected-artifacts", encoding="utf-8") if line.strip()]
for file in expected:
    if file.endswith(".tar.gz"):
        with tarfile.open(file, "r:gz") as archive:
            entries = archive.getmembers()
            by_name = {entry.name: entry for entry in entries}
            binary = archive.extractfile(by_name["dagger"]).read(4096) if "dagger" in by_name else b""
        names = [entry.name for entry in entries]
        if names != ["LICENSE", "dagger"]:
            fail(f"unexpected tar entries for {file}: {names!r}")
        for name, expected_mode in (("LICENSE", 0o644), ("dagger", 0o755)):
            entry = by_name[name]
            if entry.uid != 0 or entry.gid != 0:
                fail(f"{file}:{name} should be owned by uid/gid 0, got {entry.uid}/{entry.gid}")
            if entry.mtime != 0:
                fail(f"{file}:{name} should have deterministic mtime 0, got {entry.mtime}")
            mode = stat.S_IMODE(entry.mode)
            if mode != expected_mode:
                fail(f"{file}:{name} mode mismatch: expected {oct(expected_mode)}, got {oct(mode)}")
        check_binary_arch(file, binary)
    elif file.endswith(".zip"):
        with zipfile.ZipFile(file) as archive:
            entries = archive.infolist()
            binary = archive.read("dagger.exe")[:4096] if "dagger.exe" in archive.namelist() else b""
        names = [entry.filename for entry in entries]
        if names != ["LICENSE", "dagger.exe"]:
            fail(f"unexpected zip entries for {file}: {names!r}")
        by_name = {entry.filename: entry for entry in entries}
        for name, expected_mode in (("LICENSE", 0o644), ("dagger.exe", 0o755)):
            entry = by_name[name]
            if entry.date_time != (1980, 1, 1, 0, 0, 0):
                fail(f"{file}:{name} should have deterministic zip timestamp, got {entry.date_time!r}")
            mode = (entry.external_attr >> 16) & 0o777
            if mode and mode != expected_mode:
                fail(f"{file}:{name} mode mismatch: expected {oct(expected_mode)}, got {oct(mode)}")
        check_binary_arch(file, binary)
    else:
        fail(f"unknown archive format: {file}")
PY
fi
`}).
		Stdout(ctx)
	if err != nil {
		return fmt.Errorf("check S3 archive set %s: %w", dir, err)
	}
	return nil
}

func (env *publishCheckEnv) assertCLIGitHubRelease(ctx context.Context) error {
	assets := append(publishCheckArchiveNames(env.releaseTag), "checksums.txt")
	_, err := env.awsCLI("python3").
		WithMountedCache("/records", env.mockRecords).
		WithEnvVariable("AWS_BUCKET", env.awsBucket).
		WithEnvVariable("RELEASE_TAG", env.releaseTag).
		WithEnvVariable("RELEASE_VERSION", env.releaseVersion).
		WithEnvVariable("RELEASE_COMMIT", env.commit).
		WithNewFile("/tmp/expected-assets", strings.Join(assets, "\n")+"\n").
		WithExec([]string{"sh", "-ec", `
set -eu
mkdir -p /tmp/s3-assets
while IFS= read -r asset; do
	[ -n "$asset" ] || continue
	aws --endpoint-url "$AWS_ENDPOINT_URL" s3 cp "s3://$AWS_BUCKET/dagger/releases/$RELEASE_VERSION/$asset" "/tmp/s3-assets/$asset" >/dev/null
done < /tmp/expected-assets
python3 - <<'PY'
import json
import os
import hashlib
import sys
import urllib.parse

def fail(msg):
    print(msg, file=sys.stderr)
    raise SystemExit(1)

events = []
with open("/records/events.jsonl", encoding="utf-8") as f:
    for line in f:
        if line.strip():
            events.append(json.loads(line))

tag = os.environ["RELEASE_TAG"]
commit = os.environ["RELEASE_COMMIT"]

lookups = [e for e in events if e.get("kind") == "github_release_lookup" and e.get("tag_name") == tag]
if len(lookups) != 1:
    fail(f"expected exactly one root release lookup for {tag}, got {len(lookups)}")

creates = [e for e in events if e.get("kind") == "github_release_create" and e.get("tag_name") == tag]
if len(creates) != 1:
    fail(f"expected exactly one root release create for {tag}, got {len(creates)}")

updates = [e for e in events if e.get("kind") == "github_release_update" and e.get("tag_name") == tag]
if updates:
    fail(f"root release should exercise first-release create path, got update events: {updates}")
release = creates[0]
if release.get("target_commitish") != "main":
    fail(f"release target mismatch: expected main, got {release.get('target_commitish')}")
if release.get("name") != tag:
    fail(f"release name mismatch: expected {tag}, got {release.get('name')}")
if release.get("draft") is not True:
    fail(f"new release should be created as a draft before asset uploads: {release.get('draft')}")
if release.get("prerelease") not in (None, False):
    fail(f"stable release should not be marked prerelease: {release.get('prerelease')}")
body = release.get("release_body", "")
if tag not in body:
    fail("root release body should mention its release tag")
if "What to do next" not in body:
    fail("root release body should include standard follow-up section")
if not any(section in body for section in ("### Added", "### Changed", "### Fixed")):
    fail("root release body should include release note sections")

expected_assets = sorted(line.strip() for line in open("/tmp/expected-assets", encoding="utf-8") if line.strip())

asset_lists = [e for e in events if e.get("kind") == "github_release_asset_list"]
if len(asset_lists) != 1:
    fail(f"expected one release asset list before upload, got {len(asset_lists)}")

deleted_assets = sorted(e.get("asset_name", "") for e in events if e.get("kind") == "github_release_asset_delete")
if deleted_assets:
    fail(f"new root release should not delete existing assets, got {deleted_assets}")

actual_assets = sorted(e.get("asset_name", "") for e in events if e.get("kind") == "github_release_asset_upload")
if actual_assets != expected_assets:
    fail("release assets mismatch\nexpected: %r\nactual:   %r" % (expected_assets, actual_assets))

uploads = [e for e in events if e.get("kind") == "github_release_asset_upload"]
for asset in expected_assets:
    s3_path = os.path.join("/tmp/s3-assets", asset)
    record_path = os.path.join("/records/github-assets", urllib.parse.quote(asset, safe=""))
    with open(s3_path, "rb") as f:
        s3_bytes = f.read()
    try:
        with open(record_path, "rb") as f:
            uploaded_bytes = f.read()
    except FileNotFoundError:
        fail(f"missing recorded GitHub release asset bytes for {asset}")
    if uploaded_bytes != s3_bytes:
        fail(f"GitHub release asset bytes differ from S3 artifact for {asset}")
    expected_sha = hashlib.sha256(s3_bytes).hexdigest()
    upload = next((e for e in uploads if e.get("asset_name") == asset), None)
    if upload is None or upload.get("body_sha256") != expected_sha:
        fail(f"recorded GitHub upload hash mismatch for {asset}")

publishes = [e for e in events if e.get("kind") == "github_release_publish"]
if len(publishes) != 1:
    fail(f"expected exactly one root release publish after asset upload, got {len(publishes)}")
if publishes[0].get("draft") is not False:
    fail(f"release publish should undraft the release: {publishes[0].get('draft')}")
if uploads and publishes[0].get("time", 0) <= max(e.get("time", 0) for e in uploads):
    fail("root release was published before all assets were uploaded")
PY
`}).
		Stdout(ctx)
	if err != nil {
		return fmt.Errorf("check CLI GitHub release: %w", err)
	}
	return nil
}

func (env *publishCheckEnv) assertComponentGitHubReleases(ctx context.Context) error {
	_, err := core.NewContainer().
		From("python:3.12-alpine").
		WithMountedCache("/records", env.mockRecords).
		WithEnvVariable("RELEASE_TAG", env.releaseTag).
		WithEnvVariable("RELEASE_COMMIT", env.commit).
		WithNewFile("/tmp/expected-component-tags", strings.Join([]string{
			"sdk/go/" + env.releaseTag,
			"sdk/python/" + env.releaseTag,
			"sdk/typescript/" + env.releaseTag,
			"sdk/elixir/" + env.releaseTag,
			"sdk/rust/" + env.releaseTag,
			"sdk/php/" + env.releaseTag,
			"helm/chart/" + env.releaseTag,
		}, "\n")+"\n").
		WithExec([]string{"python", "-c", `
import json
import os
import sys

def fail(msg):
    print(msg, file=sys.stderr)
    raise SystemExit(1)

events = [json.loads(line) for line in open("/records/events.jsonl", encoding="utf-8") if line.strip()]
expected = [line.strip() for line in open("/tmp/expected-component-tags", encoding="utf-8") if line.strip()]
commit = os.environ["RELEASE_COMMIT"]

creates = [e for e in events if e.get("kind") == "github_release_create"]
by_tag = {}
for event in creates:
    by_tag.setdefault(event.get("tag_name"), []).append(event)

for tag in expected:
    matches = by_tag.get(tag, [])
    if len(matches) != 1:
        fail(f"expected exactly one component GitHub release create for {tag}, got {len(matches)}")
    release = matches[0]
    if release.get("target_commitish") != commit:
        fail(f"component release {tag} target mismatch: expected {commit}, got {release.get('target_commitish')}")
    if release.get("name") != tag:
        fail(f"component release {tag} name mismatch: {release.get('name')}")
    if release.get("draft") not in (None, False):
        fail(f"component release {tag} should not be draft: {release.get('draft')}")
    if release.get("prerelease") not in (None, False):
        fail(f"component release {tag} should not be prerelease: {release.get('prerelease')}")
    if release.get("make_latest") != "false":
        fail(f"component release {tag} should pass latest=false, got {release.get('make_latest')!r}")
    body = release.get("release_body", "")
    if tag not in body:
        fail(f"component release {tag} body should mention its release tag")
    if "What to do next" not in body:
        fail(f"component release {tag} body should include standard follow-up section")

unexpected_components = sorted(tag for tag in by_tag if tag and tag.startswith(("sdk/", "helm/")) and tag not in expected)
if unexpected_components:
    fail(f"unexpected component GitHub release tags: {unexpected_components}")
`}).
		Stdout(ctx)
	if err != nil {
		return fmt.Errorf("check component GitHub releases: %w", err)
	}
	return nil
}

func (env *publishCheckEnv) assertCLIPackageManagers(ctx context.Context) error {
	_, err := env.awsCLI("python3").
		WithMountedCache("/records", env.mockRecords).
		WithEnvVariable("AWS_BUCKET", env.awsBucket).
		WithEnvVariable("RELEASE_TAG", env.releaseTag).
		WithEnvVariable("RELEASE_VERSION", env.releaseVersion).
		WithExec([]string{"sh", "-ec", `
set -eu
aws --endpoint-url "$AWS_ENDPOINT_URL" s3 cp "s3://$AWS_BUCKET/dagger/releases/$RELEASE_VERSION/checksums.txt" /tmp/checksums.txt >/dev/null
mkdir -p /tmp/nix-artifacts
cat > /tmp/nix-archives <<'EOF'
x86_64-linux linux_amd64.tar.gz
armv7l-linux linux_armv7.tar.gz
aarch64-linux linux_arm64.tar.gz
x86_64-darwin darwin_amd64.tar.gz
aarch64-darwin darwin_arm64.tar.gz
EOF
while read -r platform suffix; do
	name="dagger_${RELEASE_TAG}_${suffix}"
	aws --endpoint-url "$AWS_ENDPOINT_URL" s3 cp "s3://$AWS_BUCKET/dagger/releases/$RELEASE_VERSION/$name" "/tmp/nix-artifacts/$platform" >/dev/null
done < /tmp/nix-archives
python3 - <<'PY'
import hashlib
import json
import os
import re
import sys

def fail(msg):
    print(msg, file=sys.stderr)
    raise SystemExit(1)

def need(condition, msg):
    if not condition:
        fail(msg)

def read_record(path):
    full = os.path.join("/records/github-content", path)
    try:
        with open(full, encoding="utf-8") as f:
            return f.read()
    except FileNotFoundError:
        fail(f"missing recorded GitHub content write: {path}")

tag = os.environ["RELEASE_TAG"]
version = os.environ["RELEASE_VERSION"]
base_url = f"https://mock:8080/dagger/releases/{version}"

checksums = {}
with open("/tmp/checksums.txt", encoding="utf-8") as f:
    for line in f:
        line = line.strip()
        if not line:
            continue
        checksum, name = line.split(None, 1)
        checksums[name] = checksum

def archive(suffix):
    name = f"dagger_{tag}_{suffix}"
    need(name in checksums, f"missing checksum for {name}")
    return name

def nix_base32(data):
    alphabet = "0123456789abcdfghijklmnpqrsvwxyz"
    if not data:
        return ""
    out = []
    length = (len(data) * 8 - 1) // 5 + 1
    for n in range(length - 1, -1, -1):
        bit = n * 5
        i = bit // 8
        j = bit % 8
        value = data[i] >> j
        if i + 1 < len(data):
            value |= data[i + 1] << (8 - j)
        out.append(alphabet[value & 0x1f])
    return "".join(out)

homebrew = read_record("dagger/homebrew-tap/dagger.rb")
need("This file was generated by Dagger release tooling" in homebrew, "homebrew formula should be generated by Dagger release tooling")
need("class Dagger < Formula" in homebrew, "homebrew formula should define Dagger formula")
need(f'version "{version}"' in homebrew, "homebrew formula should set release version")
need('system "#{bin}/dagger version"' in homebrew, "homebrew formula should keep smoke test")
for suffix in ("darwin_amd64.tar.gz", "darwin_arm64.tar.gz", "linux_amd64.tar.gz", "linux_arm64.tar.gz"):
    name = archive(suffix)
    need(f'url "{base_url}/{name}"' in homebrew, f"homebrew formula missing URL for {name}")
    need(f'sha256 "{checksums[name]}"' in homebrew, f"homebrew formula missing sha256 for {name}")
need("linux_armv7" not in homebrew, "homebrew formula should not include linux armv7")

nix = read_record("dagger/nix/pkgs/dagger/default.nix")
need("This file was generated by Dagger release tooling" in nix, "nix package should be generated by Dagger release tooling")
need('pname = "dagger";' in nix, "nix package should set pname")
need(f'version = "{version}";' in nix, "nix package should set release version")
need('sourceRoot = ".";' in nix, "nix package should use the archive root as sourceRoot")
need("sourceRootMap" not in nix, "nix package should not need per-platform source roots for unwrapped archives")
need("installShellCompletion --cmd dagger" in nix, "nix package should install shell completions")
need("lib.licenses.asl20" in nix, "nix package should set license")
nix_archives = {
    "x86_64-linux": "linux_amd64.tar.gz",
    "armv7l-linux": "linux_armv7.tar.gz",
    "aarch64-linux": "linux_arm64.tar.gz",
    "x86_64-darwin": "darwin_amd64.tar.gz",
    "aarch64-darwin": "darwin_arm64.tar.gz",
}
for platform, suffix in nix_archives.items():
    name = archive(suffix)
    need(f'{platform} = "{base_url}/{name}";' in nix, f"nix package missing URL for {platform}")
    with open(f"/tmp/nix-artifacts/{platform}", "rb") as f:
        expected_nix_hash = nix_base32(hashlib.sha256(f.read()).digest())
    need(f'{platform} = "{expected_nix_hash}";' in nix, f"nix package hash mismatch for {platform}")
need("windows_amd64" not in nix and "windows_arm64" not in nix, "nix package should not include windows archives")

version_manifest = read_record(f"dagger/winget-pkgs/manifests/d/Dagger/Cli/{version}/Dagger.Cli.yaml")
need("# yaml-language-server: $schema=https://aka.ms/winget-manifest.version.1.10.0.schema.json" in version_manifest, "winget version manifest should set schema")
need("PackageIdentifier: Dagger.Cli" in version_manifest, "winget version manifest should set package id")
need(f"PackageVersion: {version}" in version_manifest, "winget version manifest should set version")
need("ManifestType: version" in version_manifest, "winget version manifest should be a version manifest")
need("ManifestVersion: 1.10.0" in version_manifest, "winget version manifest should use manifest version 1.10.0")

installer_manifest = read_record(f"dagger/winget-pkgs/manifests/d/Dagger/Cli/{version}/Dagger.Cli.installer.yaml")
need("# yaml-language-server: $schema=https://aka.ms/winget-manifest.installer.1.10.0.schema.json" in installer_manifest, "winget installer manifest should set schema")
need("InstallerType: zip" in installer_manifest, "winget installer manifest should use zip installers")
need(re.search(r'ReleaseDate: "\d{4}-\d{2}-\d{2}"', installer_manifest), "winget installer manifest should set a release date")
need("NestedInstallerType: portable" in installer_manifest, "winget installer manifest should use portable nested installer")
need("RelativeFilePath: dagger.exe" in installer_manifest, "winget installer manifest should point at dagger.exe")
need("PortableCommandAlias: dagger" in installer_manifest, "winget installer manifest should set portable alias")
need("ManifestVersion: 1.10.0" in installer_manifest, "winget installer manifest should use manifest version 1.10.0")
for arch, suffix in (("arm64", "windows_arm64.zip"), ("x64", "windows_amd64.zip")):
    name = archive(suffix)
    need(f"Architecture: {arch}" in installer_manifest, f"winget installer manifest missing {arch}")
    need(f"InstallerUrl: {base_url}/{name}" in installer_manifest, f"winget installer manifest missing URL for {name}")
    need(f"InstallerSha256: {checksums[name]}" in installer_manifest, f"winget installer manifest missing sha256 for {name}")

locale_manifest = read_record(f"dagger/winget-pkgs/manifests/d/Dagger/Cli/{version}/Dagger.Cli.locale.en-US.yaml")
need("# yaml-language-server: $schema=https://aka.ms/winget-manifest.defaultLocale.1.10.0.schema.json" in locale_manifest, "winget locale manifest should set schema")
for needle in (
    "PackageIdentifier: Dagger.Cli",
    f"PackageVersion: {version}",
    "Publisher: Dagger",
    "PublisherUrl: https://dagger.io",
    "PublisherSupportUrl: https://github.com/dagger/dagger/issues/new/choose",
    "PackageName: dagger",
    "Moniker: dagger",
    "License: asl20",
    "ShortDescription: Dagger is an integrated platform to orchestrate the delivery of applications",
    "ManifestType: defaultLocale",
    "ManifestVersion: 1.10.0",
):
    need(needle in locale_manifest, f"winget locale manifest missing {needle}")

events = [json.loads(line) for line in open("/records/events.jsonl", encoding="utf-8") if line.strip()]
content_writes = {
    (e.get("github_owner"), e.get("github_repo"), e.get("content_path"))
    for e in events
    if e.get("kind") == "github_content_write" and e.get("github_repo") in {"homebrew-tap", "nix", "winget-pkgs"}
}
expected_writes = {
    ("dagger", "homebrew-tap", "dagger.rb"),
    ("dagger", "nix", "pkgs/dagger/default.nix"),
    ("dagger", "winget-pkgs", f"manifests/d/Dagger/Cli/{version}/Dagger.Cli.yaml"),
    ("dagger", "winget-pkgs", f"manifests/d/Dagger/Cli/{version}/Dagger.Cli.installer.yaml"),
    ("dagger", "winget-pkgs", f"manifests/d/Dagger/Cli/{version}/Dagger.Cli.locale.en-US.yaml"),
}
need(content_writes == expected_writes, f"package manager content writes mismatch\nexpected: {sorted(expected_writes)}\nactual:   {sorted(content_writes)}")

content_by_path = {
    (e.get("github_owner"), e.get("github_repo"), e.get("content_path")): e
    for e in events
    if e.get("kind") == "github_content_write"
}
expected_write_details = {
	("dagger", "homebrew-tap", "dagger.rb"): {
		"branch": "main",
		"message": f"Brew formula update for dagger version {tag}",
		"sha": "9999999999999999999999999999999999999999",
	},
	("dagger", "nix", "pkgs/dagger/default.nix"): {
		"branch": "main",
		"message": f"dagger:  -> {tag}",
		"sha": "9999999999999999999999999999999999999999",
	},
	("dagger", "winget-pkgs", f"manifests/d/Dagger/Cli/{version}/Dagger.Cli.yaml"): {
		"branch": f"dagger-{version}",
		"message": f"New version: Dagger.Cli {version}: add version",
		"sha": "",
	},
	("dagger", "winget-pkgs", f"manifests/d/Dagger/Cli/{version}/Dagger.Cli.installer.yaml"): {
		"branch": f"dagger-{version}",
		"message": f"New version: Dagger.Cli {version}: add installer",
		"sha": "",
	},
	("dagger", "winget-pkgs", f"manifests/d/Dagger/Cli/{version}/Dagger.Cli.locale.en-US.yaml"): {
		"branch": f"dagger-{version}",
		"message": f"New version: Dagger.Cli {version}: add locale",
		"sha": "",
	},
}
for key, expected in expected_write_details.items():
    event = content_by_path.get(key)
    need(event is not None, f"missing content write event for {key}")
    for field, value in expected.items():
        need(event.get(field) == value, f"content write {key} should have {field}={value!r}, got {event.get(field)!r}")
    need(event.get("committer_name") == "dagger-bot", f"content write {key} should use dagger-bot committer")
    need(event.get("committer_email") == "noreply@dagger.io", f"content write {key} should use dagger-bot email")

winget_refs = [
    e for e in events
    if e.get("kind") == "github_ref_create" and e.get("path") == "/api/v3/repos/dagger/winget-pkgs/git/refs"
]
need(len(winget_refs) == 1, f"expected one winget branch create, got {len(winget_refs)}")
need(winget_refs[0].get("ref") == f"refs/heads/dagger-{version}", f"unexpected winget branch ref: {winget_refs[0].get('ref')}")
need(winget_refs[0].get("sha") == "4444444444444444444444444444444444444444", f"winget branch should be created from upstream master, got {winget_refs[0].get('sha')}")
winget_upstream_ref_lookups = [
    e for e in events
    if e.get("kind") == "github_ref_lookup" and e.get("path") == "/api/v3/repos/microsoft/winget-pkgs/git/ref/heads/master"
]
need(len(winget_upstream_ref_lookups) == 1, f"expected one winget upstream master ref lookup, got {len(winget_upstream_ref_lookups)}")
winget_syncs = [e for e in events if e.get("kind") == "github_merge_upstream"]
need(len(winget_syncs) == 0, f"winget should create release branch from upstream master directly, got sync events: {winget_syncs}")
winget_prs = [e for e in events if e.get("kind") == "github_pull_request_create" and e.get("path") == "/api/v3/repos/microsoft/winget-pkgs/pulls"]
need(len(winget_prs) == 1, f"expected one winget pull request, got {len(winget_prs)}")
need(winget_prs[0].get("title") == f"New version: Dagger.Cli {version}", f"unexpected winget PR title: {winget_prs[0].get('title')}")
need(winget_prs[0].get("head") == f"dagger:dagger-{version}", f"unexpected winget PR head: {winget_prs[0].get('head')}")
need(winget_prs[0].get("base") == "master", f"unexpected winget PR base: {winget_prs[0].get('base')}")
winget_body = winget_prs[0].get("body", "")
need("## 📖 Description" in winget_body, "winget PR body should include description section")
need("## ✅ Checklist" in winget_body, "winget PR body should include checklist section")
need("Signed the [Contributor License Agreement]" in winget_body, "winget PR body should include CLA checklist")
need("## 📦 Manifest Checklist" in winget_body, "winget PR body should include manifest checklist section")
need("This PR only modifies one (1) manifest" in winget_body, "winget PR body should include manifest checklist")
need("winget validate --manifest <path>" in winget_body, "winget PR body should include validation checklist")
need("Dagger release tooling" in winget_body, "winget PR body should include Dagger release tooling footer")
PY
	`}).
		Stdout(ctx)
	if err != nil {
		return fmt.Errorf("check CLI package manager outputs: %w", err)
	}
	return nil
}

func (env *publishCheckEnv) assertPackageRegistryRequests(
	ctx context.Context,
	isPrerelease bool,
) error {
	prerelease := "0"
	if isPrerelease {
		prerelease = "1"
	}
	_, err := core.NewContainer().
		From("python:3.12-alpine").
		WithMountedCache("/records", env.mockRecords).
		WithEnvVariable("RELEASE_VERSION", env.releaseVersion).
		WithEnvVariable("IS_PRERELEASE", prerelease).
		WithExec([]string{"python", "-c", `
import base64
import json
import os
import re
import sys

def fail(msg):
    print(msg, file=sys.stderr)
    raise SystemExit(1)

def need(condition, msg):
    if not condition:
        fail(msg)

def auth_payload(header):
    if header.startswith("Basic "):
        return base64.b64decode(header.removeprefix("Basic ")).decode("utf-8", "replace")
    return header

events = [json.loads(line) for line in open("/records/events.jsonl", encoding="utf-8") if line.strip()]
version = os.environ["RELEASE_VERSION"]
is_prerelease = os.environ["IS_PRERELEASE"] == "1"

registry_version = version
match = re.fullmatch(r"(\d+\.\d+\.\d+)-(alpha|beta|rc)\.?([0-9]+)", version)
if match:
    prefix, prerelease, number = match.groups()
    prerelease = {"alpha": "a", "beta": "b", "rc": "rc"}[prerelease]
    registry_version = prefix + prerelease + number

netlify_lists = [e for e in events if e.get("kind") == "netlify_list_deploys"]
netlify_restores = [e for e in events if e.get("kind") == "netlify_restore"]
if is_prerelease:
    need(not netlify_lists, f"prerelease should not deploy docs: {netlify_lists}")
    need(not netlify_restores, f"prerelease should not restore docs: {netlify_restores}")
else:
    need(
        len(netlify_lists) == 1,
        f"expected one Netlify deploy list request, got {len(netlify_lists)}",
    )
    need(
        "branch=main" in netlify_lists[0].get("path", ""),
        f"Netlify deploy list should filter branch=main: {netlify_lists[0].get('path')}",
    )
    need(
        netlify_lists[0].get("auth_header") == "Bearer fake-netlify-token",
        f"unexpected Netlify list auth header: {netlify_lists[0].get('auth_header')!r}",
    )
    need(
        len(netlify_restores) == 1,
        f"expected one Netlify restore request, got {len(netlify_restores)}",
    )
    need(
        netlify_restores[0].get("path", "").endswith("/deploys/deploy-1/restore"),
        f"Netlify restore should use listed deploy: {netlify_restores[0].get('path')}",
    )
    need(
        netlify_restores[0].get("auth_header") == "Bearer fake-netlify-token",
        f"unexpected Netlify restore auth header: {netlify_restores[0].get('auth_header')!r}",
    )

pypi = [e for e in events if e.get("kind") == "pypi_publish"]
need(len(pypi) == 4, f"expected exactly four PyPI uploads, got {len(pypi)}")
for project, token in {"dagger_io": "fake-pypi-token", "dagger_clients_core": "fake-clients-core-token"}.items():
    uploads = [e for e in pypi if e.get("package_name", "").replace("-", "_") == project]
    filetypes = sorted(e.get("filetype") for e in uploads)
    need(filetypes == ["bdist_wheel", "sdist"], f"PyPI should upload exactly one sdist and one wheel of {project}, got {filetypes}")
    filenames = {e.get("filename") for e in uploads}
    expected_filenames = {
        f"{project}-{registry_version}.tar.gz",
        f"{project}-{registry_version}-py3-none-any.whl",
    }
    need(filenames == expected_filenames, f"PyPI upload filenames of {project} mismatch: expected {expected_filenames}, got {filenames}")
    for event in uploads:
        need(token in auth_payload(event.get("auth_header", "")), f"PyPI upload of {project} missing its own fake token auth: {event.get('auth_header')!r}")
for event in pypi:
    need(
        event.get("package_version") == registry_version,
        f"PyPI upload version mismatch: {event.get('package_version')!r}",
    )

hex_publish = [e for e in events if e.get("kind") == "hex_publish"]
need(len(hex_publish) == 1, f"expected one Hex package publish, got {len(hex_publish)}")
need(hex_publish[0].get("package_version") == version, f"Hex publish version mismatch: {hex_publish[0].get('package_version')!r}")
need(hex_publish[0].get("body_sha256"), "Hex publish should record uploaded package bytes")
need("fake-hex-api-key" in hex_publish[0].get("auth_header", ""), f"Hex publish missing API key auth: {hex_publish[0].get('auth_header')!r}")
hex_docs = [e for e in events if e.get("kind") == "hex_docs_publish"]
need(len(hex_docs) == 1, f"expected one Hex docs publish, got {len(hex_docs)}")
need(hex_docs[0].get("package_version") == version, f"Hex docs version mismatch: {hex_docs[0].get('package_version')!r}")
need("fake-hex-api-key" in hex_docs[0].get("auth_header", ""), f"Hex docs publish missing API key auth: {hex_docs[0].get('auth_header')!r}")

cargo = [e for e in events if e.get("kind") == "cargo_publish"]
need(len(cargo) == 1, f"expected one Cargo publish, got {len(cargo)}")
need(cargo[0].get("crate_name") == "dagger-sdk", f"Cargo crate name mismatch: {cargo[0].get('crate_name')!r}")
need(cargo[0].get("crate_version") == version, f"Cargo crate version mismatch: {cargo[0].get('crate_version')!r}")
need(cargo[0].get("deps_count", 0) > 0, "Cargo publish metadata should include dependencies")
need("fake-cargo-token" in cargo[0].get("auth_header", ""), f"Cargo publish missing registry token auth: {cargo[0].get('auth_header')!r}")
need(any(e.get("kind") == "cargo_config" for e in events), "Cargo should fetch registry config")

gem_version = version.replace("-", ".")
gems = [e for e in events if e.get("kind") == "gem_push"]
pushed = [(e.get("gem_name"), e.get("gem_version")) for e in gems]
need(pushed == [("dagger-sdk", gem_version), ("dagger-clients-core", gem_version)], f"expected dagger-sdk then dagger-clients-core pushed to RubyGems at {gem_version}, got {pushed}")
for event in gems:
    need(event.get("auth_header", "").startswith("fake-rubygems-api-key"), f"RubyGems push of {event.get('gem_name')} missing its API key")
`}).
		Stdout(ctx)
	if err != nil {
		return fmt.Errorf("check package registry requests: %w", err)
	}
	return nil
}

func (env *publishCheckEnv) assertMavenCentralBundle(ctx context.Context) error {
	_, err := env.mavenKeys.
		WithMountedCache("/records", env.mockRecords).
		WithEnvVariable("VERSION", env.releaseVersion).
		WithEnvVariable("MOCK_EVENTS_CACHE_BUSTER", randomID()).
		WithExec([]string{"python3", "-c", `
import json, os, subprocess, zipfile

def need(condition, msg):
    if not condition:
        raise SystemExit(msg)

version = os.environ["VERSION"]
files = [
    f"io/dagger/{artifact}/{version}/{artifact}-{version}{suffix}"
    for artifact in ("dagger-clients-core", "dagger-clojure", "dagger-java-annotation-processor", "dagger-java-sdk")
    for suffix in ("-javadoc.jar", "-sources.jar", ".jar", ".pom")
]
events = [json.loads(line) for line in open("/records/events.jsonl", encoding="utf-8") if line.strip()]
uploads = [e for e in events if e.get("kind") == "central_upload"]
need(len(uploads) == 1, f"expected one Central Portal upload, got {len(uploads)}")
need("publishingType=AUTOMATIC" in uploads[0]["path"], f"the bundle should publish once it validates: {uploads[0]['path']}")
# The mock Portal answers PUBLISHING, which it reports once a bundle has
# passed validation: the release should not wait for more than that.
statuses = [e for e in events if e.get("kind") == "central_status"]
need(len(statuses) == 1, f"expected one status request, got {len(statuses)}")
bundle = zipfile.ZipFile("/records/" + uploads[0]["bundle"])
names = sorted(n for n in bundle.namelist() if not n.endswith("/"))
want = sorted(f + ext for f in files for ext in ("", ".asc", ".md5", ".sha1"))
need(names == want, f"the bundle holds {names}, expected {want}")
subprocess.run(["gpg", "--batch", "--import", "/public.asc"], check=True)
for name in files:
    open("/tmp/file", "wb").write(bundle.read(name))
    open("/tmp/file.asc", "wb").write(bundle.read(name + ".asc"))
    subprocess.run(["gpg", "--batch", "--verify", "/tmp/file.asc", "/tmp/file"], check=True)
`}).
		Sync(ctx)
	if err != nil {
		return fmt.Errorf("check the Maven Central bundle: %w", err)
	}
	return nil
}

// assertMavenSnapshots checks that the main publish deployed each Java
// library's jar, pom, sources and javadoc once, as the -SNAPSHOT of the
// version main leads to, with the Central Portal token.
func (env *publishCheckEnv) assertMavenSnapshots(ctx context.Context) error {
	_, err := core.NewContainer().
		From("python:3.12-alpine").
		WithMountedCache("/records", env.mockRecords).
		WithEnvVariable("VERSION", env.releaseVersion).
		WithEnvVariable("MOCK_EVENTS_CACHE_BUSTER", randomID()).
		WithExec([]string{"python", "-c", `
import base64, json, os, re

def need(condition, msg):
    if not condition:
        raise SystemExit(msg)

version = os.environ["VERSION"]
snapshot = version + "-SNAPSHOT"
events = [json.loads(line) for line in open("/records/events.jsonl", encoding="utf-8") if line.strip()]
uploads = [e for e in events if e.get("kind") == "maven_snapshot_upload"]
token = "Basic " + base64.b64encode(b"fake-central-user:fake-central-pass").decode()
need(uploads and all(e["auth_header"] == token for e in uploads), f"the snapshot uploads should all carry the Central Portal token: {uploads}")
# Maven names a deployed snapshot file with a timestamp and build number in
# place of SNAPSHOT, and adds checksums and maven-metadata.xml beside it.
files = sorted(
    re.sub(re.escape(version) + r"-\d{8}\.\d{6}-\d+", snapshot, e["path"])
    for e in uploads
    if not re.search(r"(maven-metadata\.xml|\.md5|\.sha1|\.sha256|\.sha512)$", e["path"])
)
want = sorted(
    f"/maven-snapshots/io/dagger/{artifact}/{snapshot}/{artifact}-{snapshot}{suffix}"
    for artifact in ("dagger-clients-core", "dagger-clojure", "dagger-java-annotation-processor", "dagger-java-sdk")
    for suffix in ("-javadoc.jar", "-sources.jar", ".jar", ".pom")
)
need(files == want, f"the snapshot uploads are {files}, expected {want}")
`}).
		Sync(ctx)
	if err != nil {
		return fmt.Errorf("check the Maven snapshots: %w", err)
	}
	return nil
}

func (env *publishCheckEnv) mockEvents(ctx context.Context) (string, error) {
	events, err := core.NewContainer().
		From("alpine:latest").
		WithMountedCache("/records", env.mockRecords).
		WithEnvVariable("MOCK_EVENTS_CACHE_BUSTER", randomID()).
		WithExec([]string{"sh", "-ec", "cat /records/events.jsonl 2>/dev/null || true"}).
		Stdout(ctx)
	if err != nil {
		return "", fmt.Errorf("read mock events: %w", err)
	}
	return events, nil
}

func (env *publishCheckEnv) assertRegistryTags(ctx context.Context) error {
	isPrerelease := "0"
	if semver.Prerelease(env.releaseTag) != "" {
		isPrerelease = "1"
	}
	tags, err := publishCheckTools("curl").
		WithServiceBinding(publishCheckRegistryCurlHost, env.registrySvc).
		WithEnvVariable("REGISTRY_USERNAME", publishCheckRegistryUser).
		WithSecretVariable("REGISTRY_PASSWORD", core.SetSecret("registry-list-password-"+randomID(), publishCheckRegistryPass)).
		WithExec([]string{"sh", "-ec", `curl -fsS -u "$REGISTRY_USERNAME:$REGISTRY_PASSWORD" http://registry:5000/v2/dagger/engine/tags/list`}).
		Stdout(ctx)
	if err != nil {
		return fmt.Errorf("list registry tags: %w", err)
	}
	expectedTags := []string{
		"main",
		env.commit,
		env.releaseTag,
		"main-gpu",
		env.commit + "-gpu",
		env.releaseTag + "-gpu",
	}
	if isPrerelease == "0" {
		expectedTags = append(expectedTags, "latest", "latest-gpu")
	}
	for _, tag := range expectedTags {
		if err := requireContains(tags, tag, "registry should contain engine tag"); err != nil {
			return err
		}
	}
	craneCtr := core.NewContainer(dagger.ContainerOpts{Platform: env.platform}).
		From("gcr.io/go-containerregistry/crane:debug").
		WithServiceBinding(publishCheckRegistryHost, env.registrySvc).
		WithEnvVariable("REGISTRY_USERNAME", publishCheckRegistryUser).
		WithSecretVariable("REGISTRY_PASSWORD", core.SetSecret("registry-manifest-password-"+randomID(), publishCheckRegistryPass)).
		WithEnvVariable("RELEASE_TAG", env.releaseTag).
		WithEnvVariable("IS_PRERELEASE", isPrerelease)

	_, err = craneCtr.
		WithExec([]string{"sh", "-ec", `
set -eu
	crane auth login registry.localhost:5000 --insecure --username "$REGISTRY_USERNAME" --password "$REGISTRY_PASSWORD"
	manifest_tags="main $RELEASE_TAG"
	if [ "$IS_PRERELEASE" != "1" ]; then
		manifest_tags="$manifest_tags latest"
	fi
	for tag in $manifest_tags; do
		crane manifest --insecure "registry.localhost:5000/dagger/engine:$tag" > "/tmp/default-$tag.json"
		crane config --insecure "registry.localhost:5000/dagger/engine:$tag-gpu" > "/tmp/gpu-$tag.json"
	done
check_platform_counts() {
	file="$1"
	expected_amd64="$2"
	expected_arm64="$3"
	expected_linux="$4"
	amd64="$(grep -o '"architecture"[[:space:]]*:[[:space:]]*"amd64"' "$file" | wc -l | tr -d ' ')"
	arm64="$(grep -o '"architecture"[[:space:]]*:[[:space:]]*"arm64"' "$file" | wc -l | tr -d ' ')"
	linux="$(grep -o '"os"[[:space:]]*:[[:space:]]*"linux"' "$file" | wc -l | tr -d ' ')"
	if [ "$amd64" != "$expected_amd64" ] || [ "$arm64" != "$expected_arm64" ] || [ "$linux" != "$expected_linux" ]; then
		echo "unexpected platform counts in $file: amd64=$amd64 arm64=$arm64 linux=$linux" >&2
		cat "$file" >&2
		exit 1
	fi
}
	for tag in $manifest_tags; do
		check_platform_counts "/tmp/default-$tag.json" 1 1 2
		architecture="$(grep -o '"architecture"[[:space:]]*:[[:space:]]*"[^"]*"' "/tmp/gpu-$tag.json" | head -1 | sed 's/.*"architecture"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/')"
		os="$(grep -o '"os"[[:space:]]*:[[:space:]]*"[^"]*"' "/tmp/gpu-$tag.json" | head -1 | sed 's/.*"os"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/')"
		if [ "$architecture" != "amd64" ] || [ "$os" != "linux" ]; then
		echo "unexpected GPU platform in /tmp/gpu-$tag.json: architecture=$architecture os=$os" >&2
		cat "/tmp/gpu-$tag.json" >&2
			exit 1
		fi
	done
	if [ "$IS_PRERELEASE" != "1" ]; then
		release_digest="$(crane digest --insecure "registry.localhost:5000/dagger/engine:$RELEASE_TAG")"
		latest_digest="$(crane digest --insecure "registry.localhost:5000/dagger/engine:latest")"
		if [ "$release_digest" != "$latest_digest" ]; then
			echo "stable release tag and latest should point at the same engine manifest: release=$release_digest latest=$latest_digest" >&2
			exit 1
		fi
		release_gpu_digest="$(crane digest --insecure "registry.localhost:5000/dagger/engine:$RELEASE_TAG-gpu")"
		latest_gpu_digest="$(crane digest --insecure "registry.localhost:5000/dagger/engine:latest-gpu")"
		if [ "$release_gpu_digest" != "$latest_gpu_digest" ]; then
			echo "stable GPU release tag and latest-gpu should point at the same engine image: release=$release_gpu_digest latest=$latest_gpu_digest" >&2
			exit 1
		fi
	fi
	`}).
		Sync(ctx)
	if err != nil {
		return fmt.Errorf("check engine registry manifests: %w", err)
	}

	// crane writes an image's newest layers first, so GNU tar has the engine,
	// which is in the last ones, long before the export would end. It stops at
	// the first match, and crane then stops pulling the layers below.
	engineBinaries := publishCheckTools("crane", "gnutar").
		WithServiceBinding(publishCheckRegistryHost, env.registrySvc).
		WithEnvVariable("REGISTRY_USERNAME", publishCheckRegistryUser).
		WithSecretVariable("REGISTRY_PASSWORD", core.SetSecret("registry-export-password-"+randomID(), publishCheckRegistryPass)).
		WithEnvVariable("RELEASE_TAG", env.releaseTag).
		WithExec([]string{"sh", "-ec", `
set -eu
	crane auth login registry.localhost:5000 --insecure --username "$REGISTRY_USERNAME" --password "$REGISTRY_PASSWORD"
	mkdir -p /tmp/engine-binaries
	engine_binary() {
		crane export --insecure --platform "$1" "registry.localhost:5000/dagger/engine:$2" - | tar --occurrence=1 -xOf - usr/local/bin/dagger-engine > "/tmp/engine-binaries/$3"
	}
	engine_binary linux/amd64 "$RELEASE_TAG" default-linux-amd64 & amd64=$!
	engine_binary linux/arm64 "$RELEASE_TAG" default-linux-arm64 & arm64=$!
	engine_binary linux/amd64 "$RELEASE_TAG-gpu" gpu-linux-amd64 & gpu=$!
	wait "$amd64"
	wait "$arm64"
	wait "$gpu"
	`}).
		Directory("/tmp/engine-binaries")
	_, err = core.NewContainer().
		From("python:3.12-alpine").
		WithDirectory("/engine-binaries", engineBinaries).
		WithExec([]string{"python", "-c", `
import os
import struct
import sys

def fail(msg):
    print(msg, file=sys.stderr)
    raise SystemExit(1)

def check_elf(file, expected_machine):
    path = "/engine-binaries/" + file
    data = open(path, "rb").read(64)
    if not data:
        fail(f"{file} should be non-empty")
    if len(data) < 20 or data[:4] != b"\x7fELF":
        fail(f"{file} should be an ELF binary")
    if data[4] != 2:
        fail(f"{file} should be a 64-bit ELF binary, got class {data[4]}")
    if data[5] != 1:
        fail(f"{file} should be little-endian ELF, got data encoding {data[5]}")
    machine = struct.unpack("<H", data[18:20])[0]
    if machine != expected_machine:
        fail(f"{file} ELF machine mismatch: expected {expected_machine}, got {machine}")

check_elf("default-linux-amd64", 62)
check_elf("default-linux-arm64", 183)
check_elf("gpu-linux-amd64", 62)
`}).
		Sync(ctx)
	if err != nil {
		return fmt.Errorf("check engine image binary architectures: %w", err)
	}

	// The native platform's binary also has to run and report the release.
	_, nativeArch, _ := strings.Cut(string(env.platform), "/")
	return env.assertEngineVersion(ctx, craneCtr.
		WithFile("/tmp/dagger-engine", engineBinaries.File("default-linux-"+nativeArch), core.ContainerWithFileOpts{Permissions: 0o755}))
}

// assertEngineVersion checks the version that /tmp/dagger-engine in ctr, taken
// from the published engine image, reports.
func (env *publishCheckEnv) assertEngineVersion(ctx context.Context, ctr *dagger.Container) error {
	version, err := ctr.
		WithExec([]string{"/tmp/dagger-engine", "--version"}).
		Stdout(ctx)
	if err != nil {
		return fmt.Errorf("check engine version in published image: %w", err)
	}
	// dagger-engine --version prints "<version> <tag> <platform>".
	lines := strings.Split(strings.TrimSpace(version), "\n")
	if fields := strings.Fields(lines[len(lines)-1]); len(fields) == 0 || fields[0] != env.releaseTag {
		return fmt.Errorf("published engine binary should report version %s, got %q", env.releaseTag, version)
	}
	return nil
}

func (env *publishCheckEnv) assertCLIVersion(ctx context.Context) error {
	version, err := env.awsCLI().
		WithEnvVariable("AWS_BUCKET", env.awsBucket).
		WithExec([]string{"sh", "-ec", `
aws --endpoint-url "$AWS_ENDPOINT_URL" s3 cp "s3://$AWS_BUCKET/dagger/releases/` + env.releaseVersion + `/dagger_` + env.releaseTag + `_` + env.platformArchive + `.tar.gz" /tmp/dagger.tgz
mkdir -p /tmp/dagger
tar -xzf /tmp/dagger.tgz -C /tmp/dagger
/tmp/dagger/dagger version
`}).
		Stdout(ctx)
	if err != nil {
		return fmt.Errorf("check CLI version in published archive: %w", err)
	}
	for _, line := range strings.Split(version, "\n") {
		if fields := strings.Fields(line); len(fields) == 2 && fields[0] == "version:" && fields[1] == env.releaseTag {
			return nil
		}
	}
	return fmt.Errorf("published CLI binary should report version %s, got %q", env.releaseTag, version)
}

func (env *publishCheckEnv) assertNpmVersion(
	ctx context.Context,
	isPrerelease bool,
) error {
	distTag := "latest"
	if isPrerelease {
		distTag = strings.SplitN(env.releaseVersion, "-", 2)[1]
		distTag = strings.SplitN(distTag, ".", 2)[0]
	}
	_, err := core.NewContainer().
		From("node:20-alpine").
		WithServiceBinding("verdaccio", env.verdaccio).
		WithEnvVariable("RELEASE_VERSION", env.releaseVersion).
		WithEnvVariable("NPM_DIST_TAG", distTag).
		WithExec([]string{"sh", "-ec", `
	set -eu
	npm view "@dagger.io/core@$RELEASE_VERSION" --registry "http://verdaccio:4873" --json > /tmp/npm-view.json
	npm view "@dagger.io/core" dist-tags \
	  --registry "http://verdaccio:4873" --json > /tmp/npm-tags.json
	npm pack "@dagger.io/core@$RELEASE_VERSION" --registry "http://verdaccio:4873" --pack-destination /tmp --json > /tmp/npm-pack.json
	node <<'JS'
	const fs = require("fs");
	const childProcess = require("child_process");

	function fail(msg) {
	  console.error(msg);
	  process.exit(1);
	}
	function need(condition, msg) {
	  if (!condition) fail(msg);
	}

	const version = process.env.RELEASE_VERSION;
	const distTag = process.env.NPM_DIST_TAG;
	const view = JSON.parse(fs.readFileSync("/tmp/npm-view.json", "utf8"));
		need(view.name === "@dagger.io/core", "unexpected npm package name: " + view.name);
		need(view.version === version, "unexpected npm package version: " + view.version);
		need(typeof view.dist?.tarball === "string" && view.dist.tarball.endsWith("@dagger.io/core/-/core-" + version + ".tgz"), "unexpected npm tarball URL: " + view.dist?.tarball);
		need(typeof view.dist?.integrity === "string" && view.dist.integrity.startsWith("sha512-"), "unexpected npm integrity: " + view.dist?.integrity);
	const tags = JSON.parse(fs.readFileSync("/tmp/npm-tags.json", "utf8"));
		need(tags[distTag] === version, "unexpected npm " + distTag + " tag: " + tags[distTag]);

	const pack = JSON.parse(fs.readFileSync("/tmp/npm-pack.json", "utf8"))[0];
		need(pack.name === "@dagger.io/core", "unexpected packed npm package name: " + pack.name);
		need(pack.version === version, "unexpected packed npm package version: " + pack.version);
		const filename = "/tmp/" + pack.filename;
		need(fs.existsSync(filename), "npm pack did not produce " + filename);
	const listing = childProcess.execFileSync("tar", ["-tzf", filename], {encoding: "utf8"}).trim().split("\n");
	for (const file of [
	  "package/package.json",
	  "package/dist/index.js",
	  "package/dist/index.d.ts",
	]) {
		  need(listing.includes(file), "packed npm package missing " + file);
		}
		childProcess.execFileSync("tar", ["-xzf", filename, "-C", "/tmp", "package/package.json"]);
		const packageJSON = JSON.parse(fs.readFileSync("/tmp/package/package.json", "utf8"));
		need(packageJSON.name === "@dagger.io/core", "packed package.json name mismatch: " + packageJSON.name);
		need(packageJSON.version === version, "packed package.json version mismatch: " + packageJSON.version);
		need(packageJSON.main === "./dist/index.js", "packed package.json main mismatch: " + packageJSON.main);
		need(packageJSON.types === "./dist/index.d.ts", "packed package.json types mismatch: " + packageJSON.types);
JS
	`}).
		Sync(ctx)
	if err != nil {
		return fmt.Errorf("check npm package version: %w", err)
	}
	return nil
}

func (env *publishCheckEnv) assertHelmTags(ctx context.Context) error {
	tags, err := publishCheckTools("curl").
		WithServiceBinding(publishCheckRegistryCurlHost, env.registrySvc).
		WithEnvVariable("REGISTRY_USERNAME", publishCheckRegistryUser).
		WithSecretVariable("REGISTRY_PASSWORD", core.SetSecret("registry-helm-list-password-"+randomID(), publishCheckRegistryPass)).
		WithExec([]string{"sh", "-ec", `curl -fsS -u "$REGISTRY_USERNAME:$REGISTRY_PASSWORD" http://registry:5000/v2/dagger/dagger-helm/tags/list`}).
		Stdout(ctx)
	if err != nil {
		return fmt.Errorf("list helm chart tags: %w", err)
	}
	if err := requireContains(tags, env.releaseVersion, "helm registry should contain release tag"); err != nil {
		return err
	}

	_, err = publishCheckTools("curl", "python3").
		WithServiceBinding(publishCheckRegistryCurlHost, env.registrySvc).
		WithEnvVariable("REGISTRY_USERNAME", publishCheckRegistryUser).
		WithSecretVariable("REGISTRY_PASSWORD", core.SetSecret("registry-helm-password-"+randomID(), publishCheckRegistryPass)).
		WithEnvVariable("RELEASE_VERSION", env.releaseVersion).
		WithExec([]string{"sh", "-ec", `
	set -eu
	curl -fsS -u "$REGISTRY_USERNAME:$REGISTRY_PASSWORD" \
		-H 'Accept: application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json' \
		"http://registry:5000/v2/dagger/dagger-helm/manifests/$RELEASE_VERSION" > /tmp/helm-manifest.json
	chart_digest="$(python3 - <<'PY'
import json
import sys

manifest = json.load(open("/tmp/helm-manifest.json", encoding="utf-8"))
layers = [
    layer for layer in manifest.get("layers", [])
    if layer.get("mediaType") == "application/vnd.cncf.helm.chart.content.v1.tar+gzip"
]
if len(layers) != 1:
    print(f"expected exactly one helm chart content layer, got {len(layers)}", file=sys.stderr)
    print(json.dumps(manifest, indent=2, sort_keys=True), file=sys.stderr)
    raise SystemExit(1)
print(layers[0]["digest"])
PY
	)"
	curl -fsS -u "$REGISTRY_USERNAME:$REGISTRY_PASSWORD" \
		"http://registry:5000/v2/dagger/dagger-helm/blobs/$chart_digest" > /tmp/chart.tgz
	mkdir -p /tmp/chart
	tar -xzf /tmp/chart.tgz -C /tmp/chart
	test -f /tmp/chart/dagger-helm/Chart.yaml
	grep -F "name: dagger-helm" /tmp/chart/dagger-helm/Chart.yaml
	grep -F "version: $RELEASE_VERSION" /tmp/chart/dagger-helm/Chart.yaml
	`}).
		Sync(ctx)
	if err != nil {
		return fmt.Errorf("check helm chart contents: %w", err)
	}
	return nil
}

func (env *publishCheckEnv) assertSDKTags(ctx context.Context) error {
	goSDKTags, err := env.gitStdout(ctx, `git ls-remote --tags "`+env.goSDKDestRemote+`" "`+env.releaseTag+`"`)
	if err != nil {
		return err
	}
	if err := requireContains(goSDKTags, env.releaseTag, "Go SDK git remote should contain release tag"); err != nil {
		return err
	}

	phpSDKTags, err := env.gitStdout(ctx, `git ls-remote --tags "`+env.phpSDKDestRemote+`" "`+env.releaseTag+`"`)
	if err != nil {
		return err
	}
	if err := requireContains(phpSDKTags, env.releaseTag, "PHP SDK git remote should contain release tag"); err != nil {
		return err
	}

	if _, err := env.gitStdout(ctx, `
set -eu
git clone "$GO_SDK_DEST_REMOTE" go-sdk
git -C go-sdk checkout "$RELEASE_TAG"
test -f go-sdk/go.mod
test -f go-sdk/client.go
test -f go-sdk/engineconn/version.gen.go
test ! -d go-sdk/sdk
grep -F 'const CLIVersion = "`+env.releaseVersion+`"' go-sdk/engineconn/version.gen.go
if grep -F 'replace github.com/dagger/dagger' go-sdk/go.mod; then
	echo "Go SDK mirror should not retain local monorepo replace" >&2
	exit 1
fi

git clone "$PHP_SDK_DEST_REMOTE" php-sdk
git -C php-sdk checkout "$RELEASE_TAG"
test -f php-sdk/composer.json
test -f php-sdk/src/Connection/version.php
for path in generated runtime scripts tests sdk; do
	test ! -e "php-sdk/$path"
done
git -C php-sdk log --format=%s origin/main | grep -Fx "earlier PHP SDK"
git -C php-sdk log --format=%s "$RELEASE_TAG" | grep -Fx "earlier PHP SDK"
grep -F "return '`+env.releaseVersion+`';" php-sdk/src/Connection/version.php

git clone "$PHP_CLIENTS_CORE_DEST_REMOTE" php-clients-core
grep -F '"dagger/dagger": "dev-main"' php-clients-core/composer.json
git -C php-clients-core checkout "$RELEASE_TAG"
test -f php-clients-core/generated/Client.php
test ! -e php-clients-core/src
grep -F '"dagger/dagger": "`+env.releaseVersion+`"' php-clients-core/composer.json
`); err != nil {
		return fmt.Errorf("check SDK mirror contents: %w", err)
	}
	return nil
}

func gitSmartHTTPServiceDir(hostname string, dir *dagger.Directory) (*dagger.Service, string) {
	return gitSmartHTTPService(hostname, dir).WithHostname("git"), "http://" + hostname
}

// hostname only names the repository in go-get responses; the service keeps
// its content-derived hostname, which other modules can resolve.
func gitSmartHTTPService(hostname string, dir *dagger.Directory) *dagger.Service {
	tmpl := template.Must(template.New("").Parse(`
server {
	listen       80;
	server_name  localhost;
	# Pushing a full repository history exceeds the 1m default.
	client_max_body_size 0;

	location ~ ^/(.*)$ {
		if ($arg_go-get = "1") {
			return 200 '<html><head><meta name="go-import" content="{{ .ImportPath }} git {{ .RepoURL }}"></head></html>';
		}

		include               /etc/nginx/fastcgi_params;
		fastcgi_param         GIT_HTTP_EXPORT_ALL "";
		fastcgi_param         GIT_PROJECT_ROOT      /var/www;
		fastcgi_param         PATH_INFO             /$1;
		fastcgi_param         SCRIPT_FILENAME       /usr/lib/git-core/git-http-backend;
		fastcgi_pass          unix:/var/run/fcgiwrap.socket;
	}
}
`))

	var config bytes.Buffer
	_ = tmpl.Execute(&config, struct {
		ImportPath string
		RepoURL    string
	}{
		ImportPath: hostname + "/repo",
		RepoURL:    "http://" + hostname + "/repo",
	})

	return core.NewContainer().
		From("nginx").
		WithExec([]string{"sh", "-lc", `
set -eux
apt-get update
apt-get install -y --no-install-recommends git fcgiwrap spawn-fcgi ca-certificates
rm -rf /var/lib/apt/lists/*
test -x /usr/lib/git-core/git-http-backend
`}).
		WithNewFile("/etc/nginx/conf.d/default.conf", config.String()).
		WithMountedDirectory("/var/www", dir).
		WithEnvVariable("CACHE_BUSTER", time.Now().Format(time.RFC3339Nano)).
		WithExposedPort(80).
		WithEntrypoint([]string{"sh", "-lc", "spawn-fcgi -s /var/run/fcgiwrap.socket -M 766 /usr/sbin/fcgiwrap && exec nginx -g 'daemon off;'"}).
		AsService(dagger.ContainerAsServiceOpts{UseEntrypoint: true})
}

func gitUserConfig(ctr *dagger.Container) *dagger.Container {
	return ctr.
		WithExec([]string{"git", "config", "--global", "user.email", "test@dagger.io"}).
		WithExec([]string{"git", "config", "--global", "user.name", "Test User"}).
		WithExec([]string{"git", "config", "--global", "init.defaultBranch", "main"})
}

type releaseCheckCerts struct {
	ctr        *dagger.Container
	caRootCert *dagger.File
	password   string
}

func newReleaseCheckCerts(caHostname string) *releaseCheckCerts {
	const password = "hunter4"
	ctr := publishCheckTools("openssl").
		WithExec([]string{"openssl", "genrsa", "-aes256", "-out", "/ca.key", "-passout", "pass:" + password, "2048"}).
		WithExec([]string{"openssl", "req", "-new", "-key", "/ca.key", "-out", "/ca.csr", "-passin", "pass:" + password, "-subj", "/C=US/ST=CA/L=San Francisco/O=Example/CN=" + caHostname}).
		WithNewFile("/ca.ext", fmt.Sprintf(`basicConstraints=critical,CA:TRUE,pathlen:0
keyUsage=critical,keyCertSign,cRLSign
subjectKeyIdentifier=hash
authorityKeyIdentifier=keyid:always,issuer:always
subjectAltName=@alt_names

[alt_names]
DNS.1 = %s
`, caHostname)).
		WithExec([]string{"openssl", "x509", "-req", "-in", "/ca.csr", "-signkey", "/ca.key", "-out", "/ca.pem", "-days", "99999", "-sha256", "-extfile", "/ca.ext", "-passin", "pass:" + password})

	return &releaseCheckCerts{
		ctr:        ctr,
		caRootCert: ctr.File("/ca.pem"),
		password:   password,
	}
}

func (g *releaseCheckCerts) newServerCerts(serverHostname string) (*dagger.File, *dagger.File) {
	ctr := g.ctr.
		WithExec([]string{"openssl", "genrsa", "-out", "/server.key", "2048"}).
		WithExec([]string{"openssl", "req", "-new", "-key", "/server.key", "-out", "/server.csr", "-passin", "pass:" + g.password, "-subj", "/C=US/ST=CA/L=San Francisco/O=Example/CN=" + serverHostname}).
		WithNewFile("/server.ext", fmt.Sprintf(`authorityKeyIdentifier=keyid,issuer
basicConstraints=CA:FALSE
keyUsage = digitalSignature, nonRepudiation, keyEncipherment, dataEncipherment
subjectAltName = @alt_names

[alt_names]
DNS.1 = %s
`, serverHostname)).
		WithExec([]string{"openssl", "x509", "-req", "-in", "/server.csr", "-CA", "/ca.pem", "-CAkey", "/ca.key", "-CAcreateserial", "-out", "/server.pem", "-days", "99999", "-sha256", "-extfile", "/server.ext", "-passin", "pass:" + g.password})

	return ctr.File("/server.pem"), ctr.File("/server.key")
}

func publishCheckPlatform(ctx context.Context) (dagger.Platform, string, error) {
	defaultPlatform, err := core.DefaultPlatform(ctx)
	if err != nil {
		return "", "", err
	}
	switch {
	case strings.HasPrefix(string(defaultPlatform), "linux/arm64"):
		return dagger.Platform("linux/arm64"), "linux_arm64", nil
	case strings.HasPrefix(string(defaultPlatform), "linux/amd64"):
		return dagger.Platform("linux/amd64"), "linux_amd64", nil
	default:
		return "", "", fmt.Errorf("unsupported default platform for publish check: %s", defaultPlatform)
	}
}

func publishCheckArchiveNames(version string) []string {
	prefix := "dagger_" + version + "_"
	return []string{
		prefix + "darwin_amd64.tar.gz",
		prefix + "darwin_arm64.tar.gz",
		prefix + "linux_amd64.tar.gz",
		prefix + "linux_arm64.tar.gz",
		prefix + "linux_armv7.tar.gz",
		prefix + "windows_amd64.zip",
		prefix + "windows_arm64.zip",
	}
}

func serviceHost(rawURL string) (string, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	host := parsed.Hostname()
	if host == "" {
		return "", fmt.Errorf("could not determine host from %q", rawURL)
	}
	return host, nil
}

func requireContains(haystack, needle, msg string) error {
	if !strings.Contains(haystack, needle) {
		return fmt.Errorf("%s: missing %q\n%s", msg, needle, withReportFirst(haystack))
	}
	return nil
}

func requireNotContains(haystack, needle, msg string) error {
	if strings.Contains(haystack, needle) {
		return fmt.Errorf("%s: found %q\n%s", msg, needle, withReportFirst(haystack))
	}
	return nil
}

// reportLimit caps the report lines withReportFirst puts first.
const reportLimit = 8 << 10

// withReportFirst is a publish's output with the release report's own lines
// first: its checklist ("- [x] …", "- [ ] …") and its error blocks ("> …"),
// which say which artifact failed and why. The output before the report, a
// publish's progress, is long, and a view of the error shows only its start.
// An error block quotes its message in a fence, "> ```", of which
// report.md.tmpl prefixes only the first line: every line inside the fence is
// the message's.
func withReportFirst(output string) string {
	var report []string
	inFence := false
	for _, line := range strings.Split(output, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "> ```" {
			inFence = !inFence
			report = append(report, trimmed)
			continue
		}
		if inFence || strings.HasPrefix(trimmed, "- [") || strings.HasPrefix(trimmed, ">") {
			report = append(report, trimmed)
		}
	}
	lines := strings.Join(report, "\n")
	if lines == "" {
		lines = "(none)"
	}
	if len(lines) > reportLimit {
		lines = lines[:reportLimit] + "\n…"
	}
	return "release report:\n" + lines + "\nin:\n" + output
}

// checkReportFirst checks that withReportFirst puts a report's checklist and
// a multi-line error's every line before the progress that comes ahead of
// them, so a failing publish check names its cause where it's seen.
func checkReportFirst() error {
	output := strings.Join([]string{
		"1   : connect",
		"2   : progress of the publish",
		"Published:",
		"- [x] 🚙 Engine",
		"- [ ] 🐍 Python SDK",
		"> [!CAUTION]",
		"> Error while publishing 🐍 Python SDK:",
		">",
		"> ```",
		"> first line of the error",
		"second line of the error",
		"> ```",
		"after the report",
	}, "\n")
	got := withReportFirst(output)
	report, _, ok := strings.Cut(got, "\nin:\n")
	if !ok {
		return fmt.Errorf("withReportFirst: no full output after the report:\n%s", got)
	}
	for _, want := range []string{"- [ ] 🐍 Python SDK", "> Error while publishing 🐍 Python SDK:", "> first line of the error", "second line of the error"} {
		if !strings.Contains(report, want) {
			return fmt.Errorf("withReportFirst: the report lacks %q:\n%s", want, report)
		}
	}
	for _, unwanted := range []string{"progress of the publish", "after the report"} {
		if strings.Contains(report, unwanted) {
			return fmt.Errorf("withReportFirst: the report holds %q:\n%s", unwanted, report)
		}
	}
	if !strings.HasSuffix(got, output) {
		return fmt.Errorf("withReportFirst: the full output doesn't follow the report:\n%s", got)
	}
	return nil
}

func randomID() string {
	return strings.ToLower(rand.Text())
}

const verdaccioConfig = `storage: /verdaccio/storage
auth:
  htpasswd:
    file: /verdaccio/conf/htpasswd
    max_users: -1
uplinks: {}
packages:
  '@*/*':
    access: $all
    publish: $all
    unpublish: $all
  '**':
    access: $all
    publish: $all
    unpublish: $all
log: { type: stdout, format: pretty, level: http }
`

const releaseMockServerScript = `import base64
import gzip
import http.server
import hashlib
import io
import json
import os
import re
import ssl
import struct
import tarfile
import threading
import time
import urllib.parse
import zipfile

records_path = "/records/events.jsonl"
os.makedirs(os.path.dirname(records_path), exist_ok=True)
github_content_records_dir = "/records/github-content"
github_release_records_dir = "/records/github-releases"
github_asset_records_dir = "/records/github-assets"
os.makedirs(github_content_records_dir, exist_ok=True)
os.makedirs(github_release_records_dir, exist_ok=True)
os.makedirs(github_asset_records_dir, exist_ok=True)
published_crates = {}
published_pypi_files = {}
published_pypi_versions = {}
published_hex_versions = set()
published_hex_docs = set()
published_maven_paths = set()
published_gem_paths = set()
github_refs = {}
github_releases = {}
deleted_github_assets = set()
state_lock = threading.Lock()
existing_content_sha = "9999999999999999999999999999999999999999"
# The single-version package files pin an older release, so publishing
# replaces them.
existing_package_content = {
    ("dagger", "homebrew-tap", "dagger.rb"): '  version "0.0.1"\n',
    ("dagger", "nix", "pkgs/dagger/default.nix"): '  version = "0.0.1";\n',
}

publish_check_tag = os.environ["PUBLISH_CHECK_TAG"]
publish_check_assets = [
    "dagger_" + publish_check_tag + "_darwin_amd64.tar.gz",
    "dagger_" + publish_check_tag + "_darwin_arm64.tar.gz",
    "dagger_" + publish_check_tag + "_linux_amd64.tar.gz",
    "dagger_" + publish_check_tag + "_linux_arm64.tar.gz",
    "dagger_" + publish_check_tag + "_linux_armv7.tar.gz",
    "dagger_" + publish_check_tag + "_windows_amd64.zip",
    "dagger_" + publish_check_tag + "_windows_arm64.zip",
    "checksums.txt",
]
existing_root_release_id = 42
existing_root_release_assets = [
    {"id": 9000 + i, "name": name}
    for i, name in enumerate(publish_check_assets)
]

def record(kind, handler, body, extra=None):
    event = {
        "time": time.time(),
        "kind": kind,
        "method": handler.command,
        "path": handler.path,
        "body_len": len(body),
    }
    if extra:
        event.update(extra)
    with open(records_path, "a", encoding="utf-8") as f:
        f.write(json.dumps(event, sort_keys=True) + "\n")

def safe_filename(value):
    return urllib.parse.quote(value, safe="")

def auth_header(handler):
    return handler.headers.get("authorization", "")

def multipart_field(body, name):
    marker = ('name="' + name + '"').encode("utf-8")
    idx = body.find(marker)
    if idx < 0:
        return ""
    start = body.find(b"\r\n\r\n", idx)
    if start < 0:
        return ""
    start += 4
    end = body.find(b"\r\n--", start)
    if end < 0:
        end = len(body)
    return body[start:end].decode("utf-8", "replace").strip()

def multipart_file(body, name, content_type):
    # The file part ends at the next boundary, which can't occur inside it.
    boundary = content_type.split("boundary=", 1)[-1].strip().strip('"').encode("utf-8")
    marker = ('name="' + name + '"').encode("utf-8")
    idx = body.find(marker)
    if idx < 0 or not boundary:
        return b""
    start = body.find(b"\r\n\r\n", idx)
    if start < 0:
        return b""
    start += 4
    end = body.find(b"\r\n--" + boundary, start)
    return body[start:] if end < 0 else body[start:end]

def multipart_filename(body, name):
    marker = ('name="' + name + '"').encode("utf-8")
    idx = body.find(marker)
    if idx < 0:
        return ""
    header_end = body.find(b"\r\n\r\n", idx)
    if header_end < 0:
        return ""
    header = body[idx:header_end].decode("utf-8", "replace")
    match = re.search(r'filename="([^"]+)"', header)
    return match.group(1) if match else ""

def hex_package_version(body):
    candidates = [body]
    try:
        with tarfile.open(fileobj=io.BytesIO(body), mode="r:*") as archive:
            for member in archive.getmembers():
                extracted = archive.extractfile(member)
                if extracted is not None:
                    candidates.append(extracted.read())
    except tarfile.TarError:
        pass
    for candidate in candidates:
        text = candidate.decode("utf-8", "ignore")
        match = re.search(r'(?:version|vsn)[^0-9A-Za-z]+([0-9]+\.[0-9]+\.[0-9][0-9A-Za-z.+-]*)', text)
        if match:
            return match.group(1)
    return ""

def github_content_target(path):
    parsed = urllib.parse.urlparse(path)
    parts = parsed.path.split("/")
    if len(parts) < 8:
        return "dagger", "dagger", parsed.path.lstrip("/")
    owner = urllib.parse.unquote(parts[4])
    repo = urllib.parse.unquote(parts[5])
    content_path = urllib.parse.unquote("/".join(parts[7:]))
    return owner, repo, content_path

def github_repo_target(path):
    parsed = urllib.parse.urlparse(path)
    parts = parsed.path.split("/")
    owner = urllib.parse.unquote(parts[4]) if len(parts) > 4 else "dagger"
    repo = urllib.parse.unquote(parts[5]) if len(parts) > 5 else "dagger"
    return owner, repo

def github_default_branch(repo):
    return "master" if repo == "winget-pkgs" else "main"

def github_ref_sha(owner, repo, branch):
    if (owner, repo, branch) == ("microsoft", "winget-pkgs", "master"):
        return "4444444444444444444444444444444444444444"
    if (owner, repo, branch) == ("dagger", "winget-pkgs", "master"):
        return "5555555555555555555555555555555555555555"
    if branch == github_default_branch(repo):
        return "1111111111111111111111111111111111111111"
    with state_lock:
        return github_refs.get((owner, repo, branch))

def write_github_content_record(owner, repo, content_path, content):
    full = os.path.join(github_content_records_dir, owner, repo, content_path)
    os.makedirs(os.path.dirname(full), exist_ok=True)
    with open(full, "wb") as f:
        f.write(content)

def write_github_release_record(tag, payload):
    with open(os.path.join(github_release_records_dir, safe_filename(tag) + ".json"), "w", encoding="utf-8") as f:
        json.dump(payload, f, sort_keys=True)

def write_github_asset_record(asset_name, body):
    with open(os.path.join(github_asset_records_dir, safe_filename(asset_name)), "wb") as f:
        f.write(body)

def cargo_index_path(crate_name):
    if len(crate_name) == 1:
        return "1/" + crate_name
    if len(crate_name) == 2:
        return "2/" + crate_name
    if len(crate_name) == 3:
        return "3/" + crate_name[:1] + "/" + crate_name
    return crate_name[:2] + "/" + crate_name[2:4] + "/" + crate_name

def cargo_index_dep(dep):
    # The index names a dependency's fields differently than the publish
    # request does: the requirement is "req", and a renamed dependency has its
    # new name in "name" and the crate's in "package".
    entry = {
        "name": dep["name"],
        "req": dep["version_req"],
        "features": dep.get("features") or [],
        "optional": dep.get("optional", False),
        "default_features": dep.get("default_features", True),
        "target": dep.get("target"),
        "kind": dep.get("kind") or "normal",
        "registry": dep.get("registry"),
    }
    renamed = dep.get("explicit_name_in_toml")
    if renamed:
        entry["name"] = renamed
        entry["package"] = dep["name"]
    return entry

def cargo_index_entry(crate_name, meta, checksum):
    deps = [cargo_index_dep(dep) for dep in meta.get("deps") or []]
    return json.dumps({
        "name": crate_name,
        "vers": meta.get("vers"),
        "deps": deps,
        "cksum": checksum,
        "features": meta.get("features") or {},
        "features2": meta.get("features2") or {},
        "yanked": False,
        "links": meta.get("links"),
        "v": 2,
    }, sort_keys=True).encode("utf-8") + b"\n"

def decode_cargo_publish(body):
    if len(body) < 8:
        return {}, b""
    meta_len = struct.unpack("<I", body[:4])[0]
    meta_start = 4
    meta_end = meta_start + meta_len
    meta = json.loads(body[meta_start:meta_end].decode("utf-8"))
    crate_len = struct.unpack("<I", body[meta_end:meta_end + 4])[0]
    crate_start = meta_end + 4
    crate_end = crate_start + crate_len
    return meta, body[crate_start:crate_end]

def record_cargo_publish(handler, body):
    meta, crate = decode_cargo_publish(body)
    crate_name = meta.get("name", "")
    crate_version = meta.get("vers", "")
    checksum = hashlib.sha256(crate).hexdigest()
    with state_lock:
        duplicate = crate_name in published_crates and published_crates[crate_name]["meta"].get("vers") == crate_version
    if duplicate:
        # crates.io rejects re-uploading a version it already has.
        record("cargo_publish_duplicate", handler, body, {"crate_name": crate_name, "crate_version": crate_version})
        handler.send_json(200, {"errors": [{"detail": "crate version " + crate_version + " is already uploaded"}]})
        return
    with state_lock:
        published_crates[crate_name] = {
            "name": crate_name,
            "meta": meta,
            "checksum": checksum,
        }
    record("cargo_publish", handler, body, {
        "crate_name": crate_name,
        "crate_version": crate_version,
        "deps_count": len(meta.get("deps") or []),
        "auth_header": auth_header(handler),
        "checksum": checksum,
    })
    handler.send_json(200, {"warnings": {"invalid_categories": [], "invalid_badges": [], "other": []}})

def etf(value):
    if isinstance(value, dict):
        out = b"t" + struct.pack(">I", len(value))
        for key, item in value.items():
            out += etf(key) + etf(item)
        return out
    if isinstance(value, list):
        if not value:
            return b"j"
        out = b"l" + struct.pack(">I", len(value))
        for item in value:
            out += etf(item)
        return out + b"j"
    if isinstance(value, bool):
        atom = b"true" if value else b"false"
        return b"w" + bytes([len(atom)]) + atom
    if isinstance(value, int):
        if 0 <= value <= 255:
            return b"a" + bytes([value])
        return b"b" + struct.pack(">i", value)
    if value is None:
        return b"w\x03nil"
    data = str(value).encode("utf-8")
    return b"m" + struct.pack(">I", len(data)) + data

def etf_body(value):
    return b"\x83" + etf(value)

class Handler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, fmt, *args):
        return

    def read_body(self):
        length = int(self.headers.get("content-length", "0") or "0")
        return self.rfile.read(length) if length else b""

    def send_bytes(self, status, body, content_type="application/json", headers=None):
        self.send_response(status)
        self.send_header("content-type", content_type)
        self.send_header("content-length", str(len(body)))
        for key, value in (headers or {}).items():
            self.send_header(key, value)
        self.end_headers()
        self.wfile.write(body)

    def send_json(self, status, data):
        self.send_bytes(status, json.dumps(data).encode("utf-8"))

    def send_etf(self, status, data, headers=None):
        self.send_bytes(status, etf_body(data), "application/vnd.hex+erlang", headers)

    # Maven sends credentials only once challenged.
    def maven_snapshot(self, body):
        if not auth_header(self):
            self.send_bytes(401, b"", "text/plain", {"www-authenticate": 'Basic realm="maven-snapshots"'})
        elif self.command == "PUT":
            record("maven_snapshot_upload", self, body, {"auth_header": auth_header(self)})
            self.send_bytes(201, b"", "text/plain")
        else:
            self.send_bytes(404, b"", "text/plain")

    def do_HEAD(self):
        record("head", self, b"")
        self.send_bytes(200, b"")

    def do_GET(self):
        if self.path.startswith("/maven-snapshots/"):
            self.maven_snapshot(b"")
            return
        if self.path.startswith("/netlify/api/v1/sites/docs.dagger.io/deploys"):
            record("netlify_list_deploys", self, b"", {"auth_header": auth_header(self)})
            self.send_json(200, [{"id": "deploy-1"}])
            return
        if self.path.startswith("/pypi/") and self.path.endswith("/json"):
            # PyPI JSON API: /pypi/<project>/<version>/json
            parts = self.path.strip("/").split("/")
            name, version = (parts[1].lower().replace("_", "-"), parts[2]) if len(parts) == 4 else ("", "")
            with state_lock:
                files = sorted(published_pypi_versions.get((name, version), set()))
            found = bool(files)
            record("pypi_version_lookup", self, b"", {"package_name": name, "package_version": version, "files": files})
            if found:
                self.send_json(200, {"info": {"name": name, "version": version}, "urls": [{"filename": f} for f in files]})
            else:
                self.send_json(404, {"message": "Not Found"})
            return
        if self.path.startswith("/hex/api/packages/dagger/releases/"):
            version = self.path.removeprefix("/hex/api/packages/dagger/releases/").strip("/")
            with state_lock:
                found = version in published_hex_versions
                has_docs = version in published_hex_docs
            record("hex_version_lookup", self, b"", {"package_version": version, "found": found, "has_docs": has_docs})
            if found:
                self.send_json(200, {"version": version, "has_docs": has_docs})
            else:
                self.send_json(404, {"message": "Not Found"})
            return
        if self.path.startswith("/maven2/"):
            path = self.path.removeprefix("/maven2/")
            with state_lock:
                found = path in published_maven_paths
            record("maven_lookup", self, b"", {"found": found})
            self.send_bytes(200 if found else 404, b"", "text/plain")
            return
        if self.path.startswith("/rubygems/api/v2/rubygems/"):
            with state_lock:
                found = self.path in published_gem_paths
            record("rubygems_lookup", self, b"", {"found": found})
            self.send_json(200 if found else 404, {})
            return
        if self.path == "/hex/api/users/me":
            record("hex_user_me", self, b"")
            self.send_etf(200, {
                "username": "mock",
                "organizations": [],
            })
            return
        if self.path == "/cargo/config.json":
            record("cargo_config", self, b"")
            self.send_json(200, {
                "dl": "http://mock:8080/cargo/api/v1/crates",
                "api": "http://mock:8080/cargo",
            })
            return
        if self.path.startswith("/cargo/"):
            crate_path = self.path.removeprefix("/cargo/")
            with state_lock:
                match = next((entry for entry in published_crates.values() if cargo_index_path(entry["name"]) == crate_path), None)
            if match is None:
                record("cargo_index_missing", self, b"")
                self.send_bytes(404, b"", "text/plain")
                return
            record("cargo_index", self, b"", {"crate_name": match["name"], "crate_version": match["meta"].get("vers", "")})
            self.send_bytes(200, cargo_index_entry(match["name"], match["meta"], match["checksum"]), "text/plain")
            return
        if self.path == "/api/v3/rate_limit":
            record("github_rate_limit", self, b"")
            self.send_json(200, {
                "resources": {"core": {"limit": 5000, "remaining": 4999, "reset": int(time.time()) + 3600}},
                "rate": {"limit": 5000, "remaining": 4999, "reset": int(time.time()) + 3600},
            })
            return
        if self.path.startswith("/api/v3/repos/") and "/releases/tags/" in self.path:
            tag = urllib.parse.unquote(self.path.split("/releases/tags/", 1)[1].split("?", 1)[0])
            with state_lock:
                existing = github_releases.get(tag)
            record("github_release_lookup", self, b"", {"tag_name": tag, "found": existing is not None})
            if existing is None:
                self.send_json(404, {"message": "Not Found"})
            else:
                # A release an earlier attempt created, as a rerun finds it.
                self.send_json(200, existing)
            return
        if self.path == "/api/v3/repos/dagger/dagger/releases/" + str(existing_root_release_id) + "/assets":
            record("github_release_asset_list", self, b"")
            with state_lock:
                assets = [asset for asset in existing_root_release_assets if asset["id"] not in deleted_github_assets]
            self.send_json(200, assets)
            return
        if self.path.startswith("/api/v3/repos/dagger/dagger/releases/") and self.path.endswith("/assets"):
            record("github_release_asset_list", self, b"")
            self.send_json(200, [])
            return
        if self.path in ("/api/v3", "/api/v3/"):
            record("github_api_root", self, b"")
            self.send_json(200, {"verifiable_password_authentication": False})
            return
        if self.path.startswith("/api/v3/repos/") and "/contents/" in self.path:
            record("github_content_lookup", self, b"")
            owner, repo, content_path = github_content_target(self.path)
            if (owner, repo, content_path) in existing_package_content:
                content = existing_package_content[(owner, repo, content_path)]
                self.send_json(200, {
                    "sha": existing_content_sha,
                    "content": base64.encodebytes(content.encode()).decode(),
                })
                return
            self.send_json(404, {"message": "Not Found"})
            return
        if self.path.startswith("/api/v3/repos/") and "/branches/" in self.path:
            record("github_branch_lookup", self, b"")
            owner, repo = github_repo_target(self.path)
            branch = urllib.parse.unquote(self.path.split("/branches/", 1)[1].split("?", 1)[0])
            sha = github_ref_sha(owner, repo, branch)
            if sha is None:
                self.send_json(404, {"message": "Not Found"})
                return
            self.send_json(200, {"name": branch, "commit": {"sha": sha}})
            return
        if self.path.startswith("/api/v3/repos/") and "/git/ref/heads/" in self.path:
            record("github_ref_lookup", self, b"")
            owner, repo = github_repo_target(self.path)
            branch = urllib.parse.unquote(self.path.split("/git/ref/heads/", 1)[1].split("?", 1)[0])
            sha = github_ref_sha(owner, repo, branch)
            if sha is None:
                self.send_json(404, {"message": "Not Found"})
                return
            self.send_json(200, {"ref": "refs/heads/" + branch, "object": {"sha": sha}})
            return
        if self.path.startswith("/api/v3/repos/"):
            record("github_repo", self, b"")
            parts = self.path.split("/")
            owner = parts[4] if len(parts) > 4 else "dagger"
            name = parts[5] if len(parts) > 5 else "dagger"
            default_branch = "master" if name == "winget-pkgs" else "main"
            self.send_json(200, {"full_name": owner + "/" + name, "default_branch": default_branch})
            return
        record("get", self, b"")
        self.send_json(200, {})

    def do_POST(self):
        body = self.read_body()
        if self.path.startswith("/netlify/api/v1/sites/docs.dagger.io/deploys/") and self.path.endswith("/restore"):
            record("netlify_restore", self, body, {"auth_header": auth_header(self)})
            self.send_json(200, {"id": "deploy-1"})
            return
        if self.path == "/rubygems/api/v1/gems":
            with tarfile.open(fileobj=io.BytesIO(body)) as gem:
                metadata = gzip.decompress(gem.extractfile("metadata.gz").read()).decode("utf-8")
            name = re.search(r"^name: (\S+)$", metadata, re.M).group(1)
            gem_version = re.search(r"^version: !ruby/object:Gem::Version\n  version: (\S+)$", metadata, re.M).group(1)
            with state_lock:
                published_gem_paths.add("/rubygems/api/v2/rubygems/" + name + "/versions/" + gem_version + ".json")
            record("gem_push", self, body, {"gem_name": name, "gem_version": gem_version, "auth_header": auth_header(self)})
            self.send_bytes(200, ("Successfully registered gem: " + name + " (" + gem_version + ")").encode("utf-8"), "text/plain")
            return
        if self.path.startswith("/central/api/v1/publisher/upload"):
            bundle = multipart_file(body, "bundle", self.headers.get("content-type", ""))
            with zipfile.ZipFile(io.BytesIO(bundle)) as archive, state_lock:
                published_maven_paths.update(archive.namelist())
            filename = "central-bundle-" + str(time.time_ns()) + ".zip"
            with open(os.path.join("/records", filename), "wb") as f:
                f.write(bundle)
            record("central_upload", self, body, {"auth_header": auth_header(self), "bundle": filename})
            self.send_bytes(201, b"deployment-1", "text/plain")
            return
        if self.path.startswith("/central/api/v1/publisher/status"):
            record("central_status", self, body)
            self.send_json(200, {"deploymentId": "deployment-1", "deploymentState": "PUBLISHING"})
            return
        if self.path.startswith("/pypi/"):
            name = multipart_field(body, "name").lower().replace("_", "-")
            version = multipart_field(body, "version")
            filename = multipart_filename(body, "content")
            digest = hashlib.sha256(multipart_file(body, "content", self.headers.get("content-type", ""))).hexdigest()
            with state_lock:
                existing = published_pypi_files.get(filename)
                if existing is None:
                    published_pypi_files[filename] = digest
                    published_pypi_versions.setdefault((name, version), set()).add(filename)
            if existing == digest:
                # PyPI accepts re-uploading an identical file and ignores it.
                record("pypi_publish_identical", self, body, {"filename": filename})
                self.send_bytes(200, b"OK", "text/plain")
                return
            if existing is not None:
                # PyPI rejects a different file under a name it already has.
                record("pypi_publish_conflict", self, body, {"filename": filename})
                self.send_bytes(400, b"File already exists. See https://pypi.org/help/#file-name-reuse for more information.", "text/plain")
                return
            record("pypi_publish", self, body, {
                "auth_header": auth_header(self),
                "content_type": self.headers.get("content-type", ""),
                "package_name": multipart_field(body, "name"),
                "package_version": version,
                "filetype": multipart_field(body, "filetype"),
                "filename": filename,
            })
            self.send_bytes(200, b"OK", "text/plain")
            return
        if self.path.startswith("/hex/api/packages/dagger/releases/") and self.path.endswith("/docs"):
            version = self.path.split("/releases/", 1)[-1].split("/docs", 1)[0]
            with state_lock:
                published_hex_docs.add(version)
            record("hex_docs_publish", self, body, {
                "auth_header": auth_header(self),
                "package_version": version,
            })
            self.send_etf(201, {}, {"location": "http://mock:8080/hexdocs/dagger/" + version})
            return
        if self.path.startswith("/hex/api/packages/dagger/releases"):
            version = hex_package_version(body)
            with state_lock:
                duplicate = version in published_hex_versions
                published_hex_versions.add(version)
            if duplicate:
                # Hex rejects re-publishing a version it already has.
                record("hex_publish_duplicate", self, body, {"package_version": version})
                self.send_etf(422, {"status": 422, "message": "Validation error(s)", "errors": {"inserted_at": "can only modify a release up to one hour after publication"}})
                return
            record("hex_publish", self, body, {
                "auth_header": auth_header(self),
                "package_version": version,
                "body_sha256": hashlib.sha256(body).hexdigest(),
            })
            self.send_etf(201, {
                "html_url": "http://mock:8080/hex/packages/dagger/" + version,
                "url": "http://mock:8080/hex/api/packages/dagger/releases/" + version,
                "version": version,
            })
            return
        if self.path == "/cargo/api/v1/crates/new":
            record_cargo_publish(self, body)
            return
        if self.path == "/api/v3/repos/dagger/dagger/releases":
            payload = json.loads(body.decode("utf-8") or "{}")
            tag = payload.get("tag_name", "")
            with state_lock:
                duplicate = tag in github_releases
            if duplicate:
                # GitHub refuses to create a second release for a tag.
                record("github_release_create_duplicate", self, body, {"tag_name": tag})
                self.send_json(422, {
                    "message": "Validation Failed",
                    "errors": [{"resource": "Release", "code": "already_exists", "field": "tag_name"}],
                })
                return
            write_github_release_record(tag, payload)
            release_id = int(time.time() * 1000)
            with state_lock:
                github_releases[tag] = {
                    "id": release_id,
                    "tag_name": tag,
                    "name": payload.get("name", tag),
                    "draft": bool(payload.get("draft")),
                    "prerelease": bool(payload.get("prerelease")),
                    "target_commitish": payload.get("target_commitish", ""),
                    "body": payload.get("body", ""),
                    "html_url": "https://github.test/dagger/dagger/releases/tag/" + tag,
                    "url": "https://github.test/api/v3/repos/dagger/dagger/releases/" + str(release_id),
                    "upload_url": "https://github.test/api/uploads/repos/dagger/dagger/releases/" + str(release_id) + "/assets{?name,label}",
                    "assets": [],
                }
            record("github_release_create", self, body, {
                "tag_name": tag,
                "target_commitish": payload.get("target_commitish", ""),
                "name": payload.get("name", ""),
                "draft": payload.get("draft"),
                "prerelease": payload.get("prerelease"),
                "make_latest": payload.get("make_latest"),
                "release_body": payload.get("body", ""),
            })
            self.send_json(201, {
                "id": release_id,
                "tag_name": tag,
                "name": payload.get("name", tag),
                "html_url": "https://github.test/dagger/dagger/releases/tag/" + tag,
                "upload_url": "https://github.test/api/uploads/repos/dagger/dagger/releases/1/assets{?name,label}",
            })
            return
        if self.path.startswith("/api/uploads/repos/dagger/dagger/releases/") and "/assets" in self.path:
            parsed = urllib.parse.urlparse(self.path)
            asset_name = urllib.parse.parse_qs(parsed.query).get("name", [""])[0]
            write_github_asset_record(asset_name, body)
            record("github_release_asset_upload", self, body, {
                "asset_name": asset_name,
                "body_sha256": hashlib.sha256(body).hexdigest(),
            })
            self.send_json(201, {"id": int(time.time() * 1000), "name": asset_name})
            return
        if self.path.startswith("/api/v3/repos/") and self.path.endswith("/merge-upstream"):
            record("github_merge_upstream", self, body)
            self.send_json(200, {"message": "mock merge upstream", "merge_type": "none", "base_branch": "master"})
            return
        if self.path.startswith("/api/v3/repos/") and self.path.endswith("/git/refs"):
            payload = json.loads(body.decode("utf-8") or "{}")
            owner, repo = github_repo_target(self.path)
            ref = payload.get("ref", "")
            sha = (payload.get("sha") or payload.get("object", {}).get("sha") or "")
            if ref.startswith("refs/heads/"):
                with state_lock:
                    github_refs[(owner, repo, ref.removeprefix("refs/heads/"))] = sha
            record("github_ref_create", self, body, {
                "ref": ref,
                "sha": sha,
            })
            self.send_json(201, {"ref": "refs/heads/mock", "object": {"sha": "1111111111111111111111111111111111111111"}})
            return
        if self.path.startswith("/api/v3/repos/") and self.path.endswith("/pulls"):
            payload = json.loads(body.decode("utf-8") or "{}")
            record("github_pull_request_create", self, body, {
                "title": payload.get("title", ""),
                "head": payload.get("head", ""),
                "base": payload.get("base", ""),
                "body": payload.get("body", ""),
            })
            self.send_json(201, {"html_url": "https://github.test/mock/pull/1", "number": 1})
            return
        record("post", self, body)
        self.send_json(200, {})

    def do_PUT(self):
        body = self.read_body()
        if self.path.startswith("/maven-snapshots/"):
            self.maven_snapshot(body)
            return
        if self.path == "/cargo/api/v1/crates/new":
            record_cargo_publish(self, body)
            return
        if self.path.startswith("/api/v3/repos/") and "/contents/" in self.path:
            owner, repo, content_path = github_content_target(self.path)
            payload = json.loads(body.decode("utf-8") or "{}")
            content = base64.b64decode(payload.get("content", ""))
            write_github_content_record(owner, repo, content_path, content)
            record("github_content_write", self, body, {
                "github_owner": owner,
                "github_repo": repo,
                "content_path": content_path,
                "message": payload.get("message", ""),
                "branch": payload.get("branch", ""),
                "sha": payload.get("sha", ""),
                "committer_name": payload.get("committer", {}).get("name", ""),
                "committer_email": payload.get("committer", {}).get("email", ""),
                "decoded_len": len(content),
            })
            self.send_json(201, {
                "content": {"path": self.path.split("/contents/", 1)[-1].split("?", 1)[0], "sha": "2222222222222222222222222222222222222222"},
                "commit": {"sha": "3333333333333333333333333333333333333333"},
            })
            return
        record("put", self, body)
        self.send_json(200, {})

    def do_PATCH(self):
        body = self.read_body()
        if self.path.startswith("/api/v3/repos/dagger/dagger/releases/"):
            payload = json.loads(body.decode("utf-8") or "{}")
            if "tag_name" in payload:
                tag = payload.get("tag_name", "")
                write_github_release_record(tag, payload)
                record("github_release_update", self, body, {
                    "tag_name": tag,
                    "target_commitish": payload.get("target_commitish", ""),
                    "name": payload.get("name", ""),
                    "draft": payload.get("draft"),
                    "prerelease": payload.get("prerelease"),
                    "release_body": payload.get("body", ""),
                })
                self.send_json(200, {
                    "id": existing_root_release_id,
                    "tag_name": tag,
                    "html_url": "https://github.test/dagger/dagger/releases/tag/" + tag,
                    "upload_url": "https://github.test/api/uploads/repos/dagger/dagger/releases/" + str(existing_root_release_id) + "/assets{?name,label}",
                })
                return
            record("github_release_publish", self, body, {
                "draft": payload.get("draft"),
                "prerelease": payload.get("prerelease"),
            })
            self.send_json(200, {"id": existing_root_release_id, "tag_name": "mock", "html_url": "https://github.test/dagger/dagger/releases/tag/mock"})
            return
        record("patch", self, body)
        self.send_json(200, {})

    def do_DELETE(self):
        body = self.read_body()
        if self.path.startswith("/api/v3/repos/dagger/dagger/releases/assets/"):
            asset_id = int(self.path.rsplit("/", 1)[-1])
            with state_lock:
                deleted_github_assets.add(asset_id)
            asset_name = next((asset["name"] for asset in existing_root_release_assets if asset["id"] == asset_id), "")
            record("github_release_asset_delete", self, body, {
                "asset_id": asset_id,
                "asset_name": asset_name,
            })
            self.send_bytes(204, b"")
            return
        record("delete", self, body)
        self.send_json(200, {})

def serve_http():
    http.server.ThreadingHTTPServer(("0.0.0.0", 8080), Handler).serve_forever()

threading.Thread(target=serve_http, daemon=True).start()
https = http.server.ThreadingHTTPServer(("0.0.0.0", 443), Handler)
ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
ctx.load_cert_chain("/certs/github.test.crt", "/certs/github.test.key")
https.socket = ctx.wrap_socket(https.socket, server_side=True)
https.serve_forever()
`
