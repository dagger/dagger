package main

import (
	"context"
	"fmt"
	"strings"

	"dagger/release/internal/dagger"
	goclientdev "dagger/release/internal/dagger/clients/go-client-dev"

	"dagger.io/dagger/core"
)

// The Go SDK as its publish reads it, from the committed history of the
// workspace's repository.
type GoSdk struct {
	// The last commit of HEAD's first-parent history that changed sdk/go. The
	// check publishes a disposable copy of its history, so commit IDs match
	// the candidate's. The publish keeps only sdk/go, so a later commit that
	// doesn't change it publishes the same history.
	Candidate *dagger.GitCommit

	// internal/version/VERSION at HEAD, the release tag
	Version *dagger.File

	// git-filter-repo callback that the Go SDK publish applies
	Callback *dagger.File
}

const (
	goSDKPublishVersion  = "internal/version/VERSION"
	goSDKPublishCallback = ".dagger/modules/go-client-dev/git-filter-callback.py"
)

// The Go SDK's publish, from the workspace's committed history
func (r *Release) GoSdk(ctx context.Context, ws *dagger.Workspace) (*GoSdk, error) {
	// HEAD's workspace is its commit alone: what is read of it doesn't change
	// with the checkout's uncommitted changes.
	head := ws.Git().Head().AsWorkspace()
	ref := head.Git().Head()
	repo := ref.AsRepository()
	last, err := lastFirstParentChange(ctx, repo, ref, "sdk/go")
	if err != nil {
		return nil, err
	}
	return &GoSdk{
		Candidate: repo.Commit(last),
		Version: head.Directory("/", dagger.WorkspaceDirectoryOpts{
			Include: []string{goSDKPublishVersion},
		}).File(goSDKPublishVersion),
		Callback: ws.Directory("/", dagger.WorkspaceDirectoryOpts{
			Include: []string{goSDKPublishCallback},
		}).File(goSDKPublishCallback),
	}, nil
}

// lastFirstParentChange returns the commit `git log -1 --first-parent ref --
// path` gives: the last one of ref's first-parent line whose path differs from
// its first parent's. It reads only commits, never a tree.
//
// The newest commit a path-limited log lists from a commit has that commit's
// path: the log goes on to the first parent with the same path, if one has it,
// until a commit that changed it. So a commit changes the path from its first
// parent exactly when the two logs start with different commits. Down the
// first-parent line from ref, each commit before the one sought has its first
// parent's path, so each starts with the log of ref. A commit with one parent
// that isn't the start of that log keeps the path, so only merges need a log
// of their own.
func lastFirstParentChange(ctx context.Context, repo *dagger.GitRepository, ref *dagger.GitRef, path string) (string, error) {
	newest := func(ref *dagger.GitRef) (string, error) {
		commits, err := ref.Log(ctx, dagger.GitRefLogOpts{Paths: []string{path}, Limit: 1})
		if err != nil || len(commits) == 0 {
			return "", err
		}
		return commits[0].SHA(ctx)
	}
	want, err := newest(ref)
	if err != nil {
		return "", err
	}
	if want == "" {
		return "", fmt.Errorf("no commit of HEAD's history changes %s", path)
	}
	cur, err := ref.CommitSHA(ctx)
	if err != nil {
		return "", err
	}
	for cur != want {
		parents, err := repo.Commit(cur).ParentSHAs(ctx)
		if err != nil {
			return "", err
		}
		if len(parents) == 0 {
			return "", fmt.Errorf("HEAD's first-parent line ends at %s without reaching %s", cur, want)
		}
		if len(parents) > 1 {
			got, err := newest(repo.Ref(parents[0]))
			if err != nil {
				return "", err
			}
			if got != want {
				return cur, nil
			}
		}
		cur = parents[0]
	}
	return cur, nil
}

// Exercise the Go SDK publish of the committed history against a local git
// destination.
// +check
func (g *GoSdk) PublishCheck(ctx context.Context) (rerr error) {
	candidate, err := g.Candidate.SHA(ctx)
	if err != nil {
		return err
	}

	fixture := goSDKGitContainer().
		WithDirectory("/src", g.Candidate.Tree(dagger.GitCommitTreeOpts{Depth: -1})).
		WithFile("/version", g.Version).
		WithWorkdir("/src").
		WithEnvVariable("CANDIDATE", candidate).
		WithExec([]string{"sh", "-ec", `
fail() { echo "$*" >&2; exit 1; }
head=$(git rev-parse HEAD)
[ "$head" = "$CANDIDATE" ] || fail "history copy is at $head, not the candidate $CANDIDATE"
seed=$(git rev-parse --verify -q "$CANDIDATE^") || fail "retained history has no parent for $CANDIDATE, the last sdk/go change"
tag=$(tr -d '[:space:]' < /version)
git checkout -q --detach
git branch -f main "$CANDIDATE"
git tag -f "$tag" "$CANDIDATE"
printf '%s %s' "$seed" "$tag" > /fixture
`})
	fixtureOut, err := fixture.File("/fixture").Contents(ctx)
	if err != nil {
		return err
	}
	seed, releaseTag, _ := strings.Cut(fixtureOut, " ")
	candidateHistory := fixture.Directory("/src")
	candidateRepo := candidateHistory.AsGit()
	seedRepo := goSDKGitContainer().
		WithDirectory("/src", candidateHistory).
		WithWorkdir("/src").
		WithExec([]string{"git", "branch", "-f", "main", seed}).
		WithExec([]string{"git", "tag", "-d", releaseTag}).
		Directory("/src").
		AsGit()

	// The publish exports sourceRepo.Ref(tag), not the commit the workflow
	// checked out, so a named ref that drifted from the candidate would
	// publish other content.
	for _, ref := range []struct {
		repo *dagger.GitRepository
		name string
		want string
	}{
		{candidateRepo, "main", candidate},
		{candidateRepo, releaseTag, candidate},
		{seedRepo, "main", seed},
	} {
		got, err := ref.repo.Ref(ref.name).CommitSHA(ctx)
		if err != nil {
			return err
		}
		if got != ref.want {
			return fmt.Errorf("fixture ref %s resolves to %s, want %s", ref.name, got, ref.want)
		}
	}

	destSvc, err := gitSmartHTTPService("", goSDKGitContainer().
		WithExec([]string{"sh", "-ec", `
git init -q --bare --initial-branch=main /srv/dest.git
git -C /srv/dest.git config http.receivepack true
`}).
		Directory("/srv")).
		Start(ctx)
	if err != nil {
		return err
	}
	defer func() {
		_, err := destSvc.Stop(ctx, dagger.ServiceStopOpts{Kill: true})
		if rerr == nil && err != nil {
			rerr = fmt.Errorf("stop Go SDK destination: %w", err)
		}
	}()
	endpoint, err := destSvc.Endpoint(ctx, dagger.ServiceEndpointOpts{Scheme: "http"})
	if err != nil {
		return err
	}
	destRemote := endpoint + "/dest.git"
	destGit := func(script string) (string, error) {
		out, err := goSDKGitContainer().
			WithMountedDirectory("/candidate", candidateHistory).
			WithEnvVariable("DEST_REMOTE", destRemote).
			WithEnvVariable("CANDIDATE", candidate).
			WithEnvVariable("RELEASE_TAG", releaseTag).
			WithEnvVariable("CACHE_BUSTER", randomID()).
			WithExec([]string{"sh", "-ec", "fail() { echo \"$*\" >&2; exit 1; }\n" + script}).
			Stdout(ctx)
		if err != nil {
			return "", fmt.Errorf("inspect Go SDK destination: %w", err)
		}
		return strings.TrimSpace(out), nil
	}

	// Releasing uses go-client's Git releaser alone, nothing of its sources.
	// Its source directory is given empty: left to its default, it is read
	// from the workspace while the check runs.
	goSDK := goclientdev.New(goclientdev.GoClientDevOpts{
		WorkspaceDir: core.NewDirectory(),
	})
	if err := goSDK.Release(ctx, "main", goclientdev.GoClientDevReleaseOpts{
		SourceRepo: seedRepo,
		DestRemote: destRemote,
		Callback:   g.Callback,
	}); err != nil {
		return fmt.Errorf("seed Go SDK destination from %s: %w", seed, err)
	}
	seedTip, err := destGit(`git ls-remote "$DEST_REMOTE" refs/heads/main | cut -f1`)
	if err != nil {
		return err
	}
	if seedTip == "" {
		return fmt.Errorf("seeding from %s did not create main in the Go SDK destination", seed)
	}

	if err := goSDK.ReleaseDryRun(ctx, goclientdev.GoClientDevReleaseDryRunOpts{
		SourceRepo: candidateRepo,
		SourceTag:  "main",
		DestRemote: destRemote,
		Callback:   g.Callback,
	}); err != nil {
		return fmt.Errorf("dry-run Go SDK publish of main: %w", err)
	}
	for _, ref := range []string{"main", releaseTag} {
		if err := goSDK.Release(ctx, ref, goclientdev.GoClientDevReleaseOpts{
			SourceRepo: candidateRepo,
			DestRemote: destRemote,
			Callback:   g.Callback,
		}); err != nil {
			return fmt.Errorf("publish Go SDK %s: %w", ref, err)
		}
	}

	published, err := destGit(`
git clone -q "$DEST_REMOTE" dest
cd dest
main=$(git rev-parse origin/main)
tagged=$(git rev-parse "refs/tags/$RELEASE_TAG^{commit}")
[ "$tagged" = "$main" ] || fail "tag $RELEASE_TAG is at $tagged, main is at $main"
[ "$main" != "` + seedTip + `" ] || fail "main did not advance from the seed"
git merge-base --is-ancestor "` + seedTip + `" "$main" || fail "main $main does not fast-forward the seed"
git checkout -q "$RELEASE_TAG"

[ "$(head -n1 go.mod)" = "module dagger.io/dagger" ] || fail "go.mod is not at the root of the Go SDK"
for f in client.go core/core.gen.go dag/dag.gen.go engineconn/version.gen.go; do
	[ -f "$f" ] || fail "Go SDK is missing $f"
done
[ ! -e sdk ] || fail "Go SDK still contains the monorepo layout"
grep -qxF "const CLIVersion = \"${RELEASE_TAG#v}\"" engineconn/version.gen.go || fail "engineconn/version.gen.go does not pin ${RELEASE_TAG#v}"

git -C /candidate ls-tree -r "$CANDIDATE:sdk/go" | grep -v '	go.mod$' > /tmp/want
git ls-tree -r HEAD | grep -v '	go.mod$' > /tmp/got
diff -u /tmp/want /tmp/got >&2 || fail "Go SDK tree differs from sdk/go at $CANDIDATE"

replace='github.com/dagger/dagger( [^ ]+)? =>'
git -C /candidate show "$CANDIDATE:sdk/go/go.mod" > /tmp/go.mod
if ! grep -qE "$replace" /tmp/go.mod; then
	cmp -s /tmp/go.mod go.mod || fail "go.mod differs from sdk/go/go.mod at $CANDIDATE"
fi
replaced=0
for c in $(git -C /candidate rev-list "$CANDIDATE" -- sdk/go/go.mod); do
	if git -C /candidate show "$c:sdk/go/go.mod" | grep -qE "$replace"; then
		replaced=$((replaced + 1))
	fi
done
[ "$replaced" -gt 0 ] || fail "no sdk/go/go.mod in the history replaces github.com/dagger/dagger, so the callback is not exercised"
for c in $(git rev-list origin/main -- go.mod); do
	if git show "$c:go.mod" | grep -qE "$replace"; then
		fail "published $c keeps the github.com/dagger/dagger replace"
	fi
done
echo "$main $replaced"
`)
	if err != nil {
		return err
	}
	publishedTip, replaced, _ := strings.Cut(published, " ")

	refsBefore, err := destGit(`git ls-remote "$DEST_REMOTE"`)
	if err != nil {
		return err
	}
	hostname, err := destSvc.Hostname(ctx)
	if err != nil {
		return err
	}
	// The Go SDK publish functions are cached: an identical call would
	// return without pushing, so address the same destination differently.
	rerunRemote := "http://" + hostname + "/dest.git"
	for _, ref := range []string{"main", releaseTag} {
		if err := goSDK.Release(ctx, ref, goclientdev.GoClientDevReleaseOpts{
			SourceRepo: candidateRepo,
			DestRemote: rerunRemote,
			Callback:   g.Callback,
		}); err != nil {
			return fmt.Errorf("republish Go SDK %s: %w", ref, err)
		}
	}
	refsAfter, err := destGit(`git ls-remote "$DEST_REMOTE"`)
	if err != nil {
		return err
	}
	if refsAfter != refsBefore {
		return fmt.Errorf("republishing changed the Go SDK destination refs:\nbefore:\n%s\nafter:\n%s", refsBefore, refsAfter)
	}

	fmt.Printf("Go SDK publish of %s (%s): seed %s published as %s, candidate published as %s; callback dropped %s monorepo replaces\n",
		candidate, releaseTag, seed, seedTip, publishedTip, replaced)
	return nil
}

func goSDKGitContainer() *dagger.Container {
	return core.NewContainer().
		From("alpine:latest").
		WithExec([]string{"apk", "add", "git"})
}
