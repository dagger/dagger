package main

import (
	"context"
	"fmt"
	"strings"

	"dagger/release/internal/dagger"
	javaclientdev "dagger/release/internal/dagger/clients/java-client-dev"
	phpclientdev "dagger/release/internal/dagger/clients/php-client-dev"

	"dagger.io/dagger/core"
	"golang.org/x/sync/errgroup"
)

// Publish the SDKs that every commit of main publishes to local mock
// registries: the Java snapshots, and the PHP packages' main branches, with a
// tag after them. publishWithMockEndpoints publishes a tag alone, and
// goSdk's publishCheck the Go SDK.
// +check
func (r *Release) PublishMainSDKs(
	ctx context.Context,
	// Workspace the SDKs are built from
	ws *dagger.Workspace,
) error {
	version, err := targetVersion(ctx, ws.Directory("/", dagger.WorkspaceDirectoryOpts{Include: []string{versionFile}}))
	if err != nil {
		return err
	}
	var eg errgroup.Group
	eg.Go(func() error { return checkJavaSnapshots(ctx, ws, version) })
	eg.Go(func() error { return checkPHPMain(ctx, ws, version) })
	return eg.Wait()
}

// checkJavaSnapshots publishes the Java snapshots that lead to version.
func checkJavaSnapshots(ctx context.Context, ws *dagger.Workspace, version string) (rerr error) {
	env := &publishCheckEnv{releaseTag: "v" + version, releaseVersion: version}
	mock, err := env.newMockServer().AsService(dagger.ContainerAsServiceOpts{UseEntrypoint: true}).Start(ctx)
	if err != nil {
		return err
	}
	defer stopCheckService(ctx, mock, &rerr)
	hostname, err := mock.Hostname(ctx)
	if err != nil {
		return err
	}
	token := core.SetSecret("fake-maven-central-token-"+randomID(), "fake-central-user:fake-central-pass")
	if err := javaclientdev.New(ws).Snapshot(ctx, version, token, javaclientdev.JavaClientDevSnapshotOpts{
		URL: "http://" + hostname + ":8080/maven-snapshots/",
	}); err != nil {
		return fmt.Errorf("publish the Java snapshots: %w", err)
	}
	return env.assertMavenSnapshots(ctx)
}

// checkPHPMain publishes the PHP packages from main, then from version's tag,
// then both again, to repositories that hold an earlier release.
func checkPHPMain(ctx context.Context, ws *dagger.Workspace, version string) (rerr error) {
	const packages = "php-sdk php-clients-core"
	git, err := gitSmartHTTPService("", publishCheckTools("git").
		With(gitUserConfig).
		WithExec([]string{"sh", "-ec", `
for package in ` + packages + `; do
	git init -q /src
	touch /src/earlier
	git -C /src add earlier
	git -C /src commit -q -m "earlier $package"
	git clone -q --bare /src "/srv/$package.git"
	git -C "/srv/$package.git" config http.receivepack true
	rm -rf /src
done
`}).
		Directory("/srv")).
		Start(ctx)
	if err != nil {
		return err
	}
	defer stopCheckService(ctx, git, &rerr)
	hostname, err := git.Hostname(ctx)
	if err != nil {
		return err
	}

	php := phpclientdev.New()
	// The publish functions are cached: an identical call would return without
	// pushing, so the second round names the same repositories without the port.
	publish := func(remote string) error {
		for _, tag := range []string{"main", "v" + version} {
			if err := php.Release(ctx, ws, tag, phpclientdev.PhpClientDevReleaseOpts{
				Dest:            remote + "/php-sdk.git",
				ClientsCoreDest: remote + "/php-clients-core.git",
			}); err != nil {
				return fmt.Errorf("publish the PHP packages from %s: %w", tag, err)
			}
		}
		return nil
	}
	// inspect returns the repositories' refs.
	inspect := func() (string, error) {
		refs, err := publishCheckTools("git").
			WithEnvVariable("REMOTE", "http://"+hostname).
			WithEnvVariable("VERSION", version).
			WithEnvVariable("CACHE_BUSTER", randomID()).
			WithExec([]string{"sh", "-ec", `
fail() { echo "$*" >&2; exit 1; }
for package in ` + packages + `; do
	git clone -q "$REMOTE/$package.git"
	git -C "$package" merge-base --is-ancestor "$(git -C "$package" rev-list --max-parents=0 origin/main)" "v$VERSION" || fail "$package: v$VERSION doesn't follow main's history"
	[ "$(git -C "$package" rev-list --count origin/main)" = 2 ] || fail "$package: main isn't one commit after the earlier release"
	[ ! -e "$package/earlier" ] || fail "$package: main still has the earlier release's file"
	git ls-remote "$REMOTE/$package.git"
done
# The library is the same in both, and the core client requires the library of
# its own publish.
[ "$(git -C php-sdk rev-parse origin/main)" = "$(git -C php-sdk rev-parse "v$VERSION^{commit}")" ] || fail "php-sdk: v$VERSION isn't main's commit"
grep -qF '"dagger/dagger": "dev-main"' php-clients-core/composer.json || fail "php-clients-core: main doesn't require the library's main"
git -C php-clients-core show "v$VERSION:composer.json" | grep -qF "\"dagger/dagger\": \"$VERSION\"" || fail "php-clients-core: v$VERSION doesn't require the library's $VERSION"
`}).
			Stdout(ctx)
		if err != nil {
			return "", fmt.Errorf("inspect the PHP packages' repositories: %w", err)
		}
		return strings.TrimSpace(refs), nil
	}

	if err := publish("http://" + hostname + ":80"); err != nil {
		return err
	}
	before, err := inspect()
	if err != nil {
		return err
	}
	if err := publish("http://" + hostname); err != nil {
		return err
	}
	after, err := inspect()
	if err != nil {
		return err
	}
	if after != before {
		return fmt.Errorf("publishing the PHP packages again changed their repositories' refs:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	return nil
}

// stopCheckService stops svc, reporting a failure to in rerr when a check has
// no other error.
func stopCheckService(ctx context.Context, svc *dagger.Service, rerr *error) {
	if _, err := svc.Stop(ctx, dagger.ServiceStopOpts{Kill: true}); err != nil && *rerr == nil {
		*rerr = fmt.Errorf("stop a mock service: %w", err)
	}
}
