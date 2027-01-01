package core

// These tests cover `dagger.lock`, the workspace lockfile that pins resolved
// Git refs and runtime lookups. They verify lock resolution and how workspace
// config changes affect the lockfile.
//
// See also:
// - workspace_config_test.go: workspace config read/write behavior.
// - workspace_compat_test.go: legacy config shapes before migration.

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/util/lockfile"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	"golang.org/x/mod/semver"
)

type LockfileSuite struct{}

func TestLockfile(t *testing.T) {
	testctx.New(t, Middleware()...).RunTests(LockfileSuite{})
}

const containerFromQuery = `{
  container {
    from(address: "alpine:latest") {
      file(path: "/etc/alpine-release") {
        contents
      }
    }
  }
}
`

const (
	lockTestGitRepoURL      = "https://github.com/dagger/dagger.git"
	lockTestGitRepoIdentity = "github.com/dagger/dagger"
	lockTestGitBranchName   = "main"
	lockTestGitBranchCommit = "c80ac2c13df7d573a069938e01ca13f7a81f0345"
	lockTestGitTagName      = "v0.18.2"
	lockTestGitTagCommit    = "0b46ea3c49b5d67509f67747742e5d8b24be9ef7"
	lockTestGitStaleCommit  = "9ea5ea7c848fef2a2c47cce0716d5fcb8d6bedeb"
)

const gitBranchAndTagCommitQuery = `{
  git(url: "` + lockTestGitRepoURL + `") {
    branch(name: "main") {
      commit
    }
    tag(name: "` + lockTestGitTagName + `") {
      commit
    }
  }
}
`

func (LockfileSuite) TestDefaultUsesPinEntry(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	hostGitInit(t, workdir)
	writeEmptyWorkspaceConfig(t, workdir)
	queryPath := writeContainerFromQuery(t, workdir)

	_, _ = writeOCISHALock(t, workdir, "not-a-digest")

	_, err := hostDaggerExec(ctx, t, workdir, "--silent", "query", "--doc", queryPath)
	require.Error(t, err)
	require.ErrorContains(t, err, `invalid lock digest "not-a-digest"`)
}

func (LockfileSuite) TestContainerFromNoLockIgnoresReadAndWrite(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	hostGitInit(t, workdir)
	writeEmptyWorkspaceConfig(t, workdir)
	queryPath := writeQueryDoc(t, workdir, "query.graphql", `{
  container {
    from(address: "alpine:latest", noLock: true) {
      imageRef
    }
  }
}`)
	lockPath, lockContents := writeOCISHALock(t, workdir, "not-a-digest")

	out, err := hostDaggerExec(ctx, t, workdir, "--silent", "query", "--doc", queryPath)
	require.NoError(t, err, string(out))
	require.NotContains(t, string(out), "not-a-digest")

	lockBytes, err := os.ReadFile(lockPath)
	require.NoError(t, err)
	require.Equal(t, lockContents, string(lockBytes))

	require.NoError(t, os.WriteFile(lockPath, nil, 0o600))
	out, err = hostDaggerExec(ctx, t, workdir, "--silent", "query", "--doc", queryPath)
	require.NoError(t, err, string(out))
	lockBytes, err = os.ReadFile(lockPath)
	require.NoError(t, err)
	require.Empty(t, lockBytes)
}

func (LockfileSuite) TestGitNoLockIgnoresReadAndWrite(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	hostGitInit(t, workdir)
	writeEmptyWorkspaceConfig(t, workdir)
	queryPath := writeQueryDoc(t, workdir, "query.graphql", `{
  git(url: "`+lockTestGitRepoURL+`") {
    head(noLock: true) { commit }
    ref(name: "main", noLock: true) { commit }
    revision: ref(name: "main~1", noLock: true) { commit }
    branch(name: "main", noLock: true) { commit }
    tag(name: "`+lockTestGitTagName+`", noLock: true) { commit }
    latest(noLock: true) { commit }
  }
}`)

	lock := workspace.NewLock()
	for _, name := range []string{
		"HEAD",
		"main",
		"refs/heads/main",
		"refs/tags/" + lockTestGitTagName,
	} {
		require.NoError(t, lock.SetLookup(
			workspace.CoreLockNamespace,
			workspace.LockOperationGitSHA,
			[]any{lockTestGitRepoURL, name},
			"not-a-commit",
		))
	}
	require.NoError(t, lock.SetLookup(
		workspace.CoreLockNamespace,
		workspace.LockOperationGitLatest,
		[]any{lockTestGitRepoURL},
		"not-a-ref",
	))
	lockBytes, err := lock.Marshal()
	require.NoError(t, err)
	lockPath := filepath.Join(workdir, workspace.LockFileName)
	require.NoError(t, os.WriteFile(lockPath, lockBytes, 0o600))

	out, err := hostDaggerExec(ctx, t, workdir, "--silent", "query", "--doc", queryPath)
	require.NoError(t, err, string(out))
	require.NotContains(t, string(out), "not-a-commit")

	lockBytesAfter, err := os.ReadFile(lockPath)
	require.NoError(t, err)
	require.Equal(t, lockBytes, lockBytesAfter)

	require.NoError(t, os.WriteFile(lockPath, nil, 0o600))
	out, err = hostDaggerExec(ctx, t, workdir, "--silent", "query", "--doc", queryPath)
	require.NoError(t, err, string(out))
	lockBytesAfter, err = os.ReadFile(lockPath)
	require.NoError(t, err)
	require.Empty(t, lockBytesAfter)
}

func (LockfileSuite) TestAddressNoLockIgnoresReadAndWrite(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	hostGitInit(t, workdir)
	writeEmptyWorkspaceConfig(t, workdir)
	ref := lockTestGitRepoURL + "#main"
	queryPath := writeQueryDoc(t, workdir, "query.graphql", `{
  image: address(value: "alpine:latest") {
    container(noLock: true) { imageRef }
  }
  ref: address(value: "`+ref+`") {
    gitRef(noLock: true) { commit }
    directory(noLock: true) { id }
  }
  file: address(value: "`+ref+`:README.md") {
    file(noLock: true) { id }
  }
}`)

	lock := workspace.NewLock()
	require.NoError(t, lock.SetLookup("", "oci-sha", []any{"docker.io/library/alpine:latest"}, "not-a-digest"))
	require.NoError(t, lock.SetLookup(
		workspace.CoreLockNamespace,
		workspace.LockOperationGitSHA,
		[]any{lockTestGitRepoURL, "main"},
		"not-a-commit",
	))
	lockBytes, err := lock.Marshal()
	require.NoError(t, err)
	lockPath := filepath.Join(workdir, workspace.LockFileName)
	require.NoError(t, os.WriteFile(lockPath, lockBytes, 0o600))

	out, err := hostDaggerExec(ctx, t, workdir, "--silent", "query", "--doc", queryPath)
	require.NoError(t, err, string(out))
	require.NotContains(t, string(out), "not-a-")

	lockBytesAfter, err := os.ReadFile(lockPath)
	require.NoError(t, err)
	require.Equal(t, lockBytes, lockBytesAfter)

	require.NoError(t, os.WriteFile(lockPath, nil, 0o600))
	out, err = hostDaggerExec(ctx, t, workdir, "--silent", "query", "--doc", queryPath)
	require.NoError(t, err, string(out))
	lockBytesAfter, err = os.ReadFile(lockPath)
	require.NoError(t, err)
	require.Empty(t, lockBytesAfter)
}

func hostGitInit(t *testctx.T, dir string) {
	gitCmd := exec.Command("git", "init")
	gitCmd.Dir = dir
	out, err := gitCmd.CombinedOutput()
	require.NoError(t, err, out)
}

func (LockfileSuite) TestDefaultReplacesInvalidLockfile(ctx context.Context, t *testctx.T) {
	tests := map[string]string{
		"v1": strings.Join([]string{
			`[["version","1"]]`,
			`["","container.from",["alpine:latest"],"not-a-digest","pin"]`,
		}, "\n"),
		"malformed v2": strings.Join([]string{
			`[["version","2"]]`,
			`["","oci-sha"]`,
		}, "\n"),
	}

	for name, lockContents := range tests {
		t.Run(name, func(ctx context.Context, t *testctx.T) {
			workdir := t.TempDir()
			hostGitInit(t, workdir)
			writeEmptyWorkspaceConfig(t, workdir)
			queryPath := writeContainerFromQuery(t, workdir)
			lockPath := filepath.Join(workdir, workspace.LockFileName)
			require.NoError(t, os.WriteFile(lockPath, []byte(lockContents), 0o600))

			out, err := hostDaggerExec(ctx, t, workdir, "--silent", "query", "--doc", queryPath)
			require.NoError(t, err, string(out))
			require.Contains(t, string(out), "Warning: resetting invalid workspace lockfile.")

			lockBytes, err := os.ReadFile(lockPath)
			require.NoError(t, err)
			require.NotEqual(t, lockContents, string(lockBytes))
			assertOCISHALockEntry(t, lockBytes)
		})
	}
}

func (LockfileSuite) TestDefaultMigratesInvalidLegacyLockfile(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	hostGitInit(t, workdir)
	writeEmptyWorkspaceConfig(t, workdir)
	queryPath := writeContainerFromQuery(t, workdir)
	legacyLockPath := filepath.Join(workdir, workspace.LegacyLockFilePath)
	legacyLockContents := []byte(`[["version","1"]]`)
	require.NoError(t, os.MkdirAll(filepath.Dir(legacyLockPath), 0o755))
	require.NoError(t, os.WriteFile(legacyLockPath, legacyLockContents, 0o600))

	out, err := hostDaggerExec(ctx, t, workdir, "--silent", "query", "--doc", queryPath)
	require.NoError(t, err, string(out))
	require.Contains(t, string(out), "Warning: resetting invalid workspace lockfile.")

	lockBytes, err := os.ReadFile(filepath.Join(workdir, workspace.LockFileName))
	require.NoError(t, err)
	assertOCISHALockEntry(t, lockBytes)

	legacyLockBytes, err := os.ReadFile(legacyLockPath)
	require.NoError(t, err)
	require.Equal(t, legacyLockContents, legacyLockBytes)
}

func (LockfileSuite) TestDefaultRejectsFutureLockfile(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	hostGitInit(t, workdir)
	writeEmptyWorkspaceConfig(t, workdir)
	queryPath := writeContainerFromQuery(t, workdir)
	lockPath := filepath.Join(workdir, workspace.LockFileName)
	lockContents := `[["version","3"]]`
	require.NoError(t, os.WriteFile(lockPath, []byte(lockContents), 0o600))

	_, err := hostDaggerExec(ctx, t, workdir, "--silent", "query", "--doc", queryPath)
	require.ErrorContains(t, err,
		`lockfile version "3" is newer than supported version "2"; upgrade Dagger to continue`,
	)

	lockBytes, readErr := os.ReadFile(lockPath)
	require.NoError(t, readErr)
	require.Equal(t, lockContents, string(lockBytes))
}

func (LockfileSuite) TestDefaultRejectsConflictedLockfile(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	hostGitInit(t, workdir)
	writeEmptyWorkspaceConfig(t, workdir)
	queryPath := writeContainerFromQuery(t, workdir)
	lockPath := filepath.Join(workdir, workspace.LockFileName)
	lockContents := strings.Join([]string{
		`<<<<<<< HEAD`,
		`[["version","2"]]`,
		`["","oci-sha",["alpine:latest"],"old"]`,
		`=======`,
		`[["version","2"]]`,
		`["","oci-sha",["alpine:latest"],"new"]`,
		`>>>>>>> branch`,
	}, "\n")
	require.NoError(t, os.WriteFile(lockPath, []byte(lockContents), 0o600))

	_, err := hostDaggerExec(ctx, t, workdir, "--silent", "query", "--doc", queryPath)
	require.ErrorContains(t, err,
		"workspace lockfile contains merge conflict markers; resolve the conflict before running Dagger",
	)

	lockBytes, readErr := os.ReadFile(lockPath)
	require.NoError(t, readErr)
	require.Equal(t, lockContents, string(lockBytes))
}

// A remote Git workspace, as used by Dagger Cloud checks, applies the pins in
// its committed dagger.lock. It cannot write back, so a lookup the lock has
// no entry for resolves live and the committed lock stays as it was.
func (LockfileSuite) TestDefaultRemoteWorkspaceUsesPins(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	imageRef, err := core.NewQuery(c).Container().From("alpine:3.20").ImageRef(ctx)
	require.NoError(t, err)
	_, digest, found := strings.Cut(imageRef, "@")
	require.True(t, found, "expected canonical image ref with digest: %q", imageRef)

	lock := workspace.NewLock()
	require.NoError(t, lock.SetLookup(workspace.CoreLockNamespace, workspace.LockOperationOCISHA,
		[]any{"docker.io/library/alpine:latest"}, digest))
	require.NoError(t, lock.SetLookup(workspace.CoreLockNamespace, workspace.LockOperationGitSHA,
		[]any{lockTestGitRepoURL, "refs/heads/" + lockTestGitBranchName}, lockTestGitStaleCommit))
	lockBytes, err := lock.Marshal()
	require.NoError(t, err)
	remote := newRemoteLockWorkspace(ctx, t, c, string(lockBytes))

	workdir := t.TempDir()
	queryPath := writeQueryDoc(t, workdir, "query.graphql", `{
  container {
    from(address: "alpine:latest") {
      imageRef
      file(path: "/etc/alpine-release") { contents }
    }
  }
  git(url: "`+lockTestGitRepoURL+`") {
    branch(name: "`+lockTestGitBranchName+`") { commit }
  }
}`)
	for _, tc := range []struct{ name, ref string }{
		{"commit", remote.commitRef},
		{"branch", remote.branchRef},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			out, err := hostDaggerExec(ctx, t, workdir, "--silent", "-W", tc.ref, "query", "--doc", queryPath)
			require.NoError(t, err)
			require.Contains(t, string(out), digest)
			require.Contains(t, string(out), "3.20")
			require.Contains(t, string(out), lockTestGitStaleCommit)
			requireRemoteLockUnchanged(ctx, t, c, remote, string(lockBytes))
			_, err = os.Stat(filepath.Join(workdir, workspace.LockFileName))
			require.True(t, os.IsNotExist(err), "a remote workspace must not create a local lockfile")
		})
	}
}

func (LockfileSuite) TestDefaultRemoteWorkspaceInvalidPinFails(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	lockContents := mustMarshalOCISHALock(t, "not-a-digest")
	remote := newRemoteLockWorkspace(ctx, t, c, lockContents)
	workdir := t.TempDir()
	queryPath := writeContainerFromQuery(t, workdir)

	for _, tc := range []struct{ name, ref string }{
		{"commit", remote.commitRef},
		{"branch", remote.branchRef},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			_, err := hostDaggerExec(ctx, t, workdir, "--silent", "-W", tc.ref, "query", "--doc", queryPath)
			require.ErrorContains(t, err, `invalid lock digest "not-a-digest"`)
			requireRemoteLockUnchanged(ctx, t, c, remote, lockContents)
		})
	}
}

func (LockfileSuite) TestDefaultRemoteWorkspaceWithoutEntryResolvesLive(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	// The lock pins other lookups than the query makes, as a stale lock does
	// after the config or code that made its lookups changed.
	lock := workspace.NewLock()
	require.NoError(t, lock.SetLookup(workspace.CoreLockNamespace, workspace.LockOperationOCISHA,
		[]any{"docker.io/library/alpine:3.19"}, "not-a-digest"))
	require.NoError(t, lock.SetLookup(workspace.CoreLockNamespace, workspace.LockOperationGitSHA,
		[]any{lockTestGitRepoURL, "refs/heads/not-the-queried-branch"}, "not-a-commit"))
	staleLock, err := lock.Marshal()
	require.NoError(t, err)

	workdir := t.TempDir()
	queryPath := writeQueryDoc(t, workdir, "query.graphql", `{
  container {
    from(address: "alpine:latest") { imageRef }
  }
  git(url: "`+lockTestGitRepoURL+`") {
    tag(name: "`+lockTestGitTagName+`") { commit }
  }
}`)
	for _, tc := range []struct {
		name   string
		remote remoteLockWorkspace
		lock   string
	}{
		{"absent lock", newRemoteWorkspace(ctx, t, c, core.NewQuery(c).Directory().WithNewFile("dagger.toml", "")), ""},
		{"empty lock", newRemoteLockWorkspace(ctx, t, c, ""), ""},
		{"stale lock", newRemoteLockWorkspace(ctx, t, c, string(staleLock)), string(staleLock)},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			for _, ref := range []string{tc.remote.commitRef, tc.remote.branchRef} {
				out, err := hostDaggerExec(ctx, t, workdir, "--silent", "-W", ref, "query", "--doc", queryPath)
				require.NoError(t, err)
				require.Contains(t, string(out), "sha256:")
				require.NotContains(t, string(out), "not-a-")
				require.Contains(t, string(out), lockTestGitTagCommit)
				if tc.lock != "" {
					requireRemoteLockUnchanged(ctx, t, c, tc.remote, tc.lock)
				}
			}
		})
	}
}

// A workspace module whose Git source names a branch loads the commit the
// committed lock pins, not the branch's current head. This is how a new
// upstream commit of a module dependency used to reach Dagger Cloud checks.
func (LockfileSuite) TestRemoteWorkspaceModuleUsesLockedGitRef(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	moduleSource := func(greeting string) string {
		return "type Greeter {\n  pub hello: String! {\n    \"" + greeting + "\"\n  }\n}\n"
	}
	moduleRepo := core.NewQuery(c).Container().From(alpineImage).WithExec([]string{"apk", "add", "git"}).With(gitUserConfig).
		WithWorkdir("/src").
		WithNewFile("dagger-module.toml", "name = \"greeter\"\nengineVersion = \"v1.0.0-beta.20\"\n[runtime]\nsource = \"dang\"\n").
		WithNewFile("main.dang", moduleSource("pinned")).
		WithExec([]string{"git", "init", "-b", "main"}).
		WithExec([]string{"git", "add", "."}).WithExec([]string{"git", "commit", "-m", "pinned"}).
		WithExec([]string{"git", "tag", "pinned"}).
		WithNewFile("main.dang", moduleSource("live")).
		WithExec([]string{"git", "add", "."}).WithExec([]string{"git", "commit", "-m", "live"})
	module := newRemoteWorkspace(ctx, t, c, moduleRepo.Directory("/src"))
	pinnedCommit, err := core.NewQuery(c).Git(module.repoURL).Tag("pinned").CommitSHA(ctx)
	require.NoError(t, err)
	require.NotEqual(t, module.commit, pinnedCommit)

	config := fmt.Sprintf("[modules.greeter]\nsource = '%s@main'\nmain = true\n", module.repoURL)

	// Let a local run record the module's lock entry, then point it at the
	// older commit.
	localDir := newWorkspaceConfigWorkdir(ctx, t, config)
	out, err := hostDaggerOutput(ctx, t, localDir, "call", "hello")
	require.NoError(t, err)
	require.Equal(t, "live", strings.TrimSpace(string(out)))
	liveLock, err := os.ReadFile(filepath.Join(localDir, workspace.LockFileName))
	require.NoError(t, err)
	require.Contains(t, string(liveLock), module.commit)
	pinnedLock := strings.ReplaceAll(string(liveLock), module.commit, pinnedCommit)
	require.NoError(t, os.WriteFile(filepath.Join(localDir, workspace.LockFileName), []byte(pinnedLock), 0o600))
	out, err = hostDaggerOutput(ctx, t, localDir, "call", "hello")
	require.NoError(t, err)
	require.Equal(t, "pinned", strings.TrimSpace(string(out)))

	remote := newRemoteWorkspace(ctx, t, c, core.NewQuery(c).Directory().
		WithNewFile("dagger.toml", config).
		WithNewFile(workspace.LockFileName, pinnedLock))
	workdir := t.TempDir()
	for _, tc := range []struct{ name, ref string }{
		{"commit", remote.commitRef},
		{"branch", remote.branchRef},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			out, err := hostDaggerOutput(ctx, t, workdir, "-W", tc.ref, "call", "hello")
			require.NoError(t, err)
			require.Equal(t, "pinned", strings.TrimSpace(string(out)))
		})
	}
}

// Selecting a workspace by branch resolves that branch live, before its lock
// is available. A later lookup of the same ref in the session still gets the
// pin from the workspace's lock, not the live resolution.
func (LockfileSuite) TestRemoteWorkspaceSelectorDoesNotBypassOwnPin(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	gitSrv, _ := gitService(ctx, t, c, core.NewQuery(c).Directory().WithNewFile("old", "old"))
	gitSrv, err := gitSrv.Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = gitSrv.Stop(ctx) })
	shortHost, err := gitSrv.Hostname(ctx)
	require.NoError(t, err)
	getentOut, err := core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"getent", "hosts", shortHost}).
		Stdout(ctx)
	require.NoError(t, err)
	fields := strings.Fields(getentOut)
	require.NotEmpty(t, fields, "unexpected getent output: %q", getentOut)
	repoURL := "git://" + fields[0] + "/repo.git"

	pinnedCommit, err := core.NewQuery(c).Git(repoURL).Branch("main").CommitSHA(ctx)
	require.NoError(t, err)

	// The workspace commit pins its own repository's main to the commit before it.
	lock := workspace.NewLock()
	require.NoError(t, lock.SetLookup(workspace.CoreLockNamespace, workspace.LockOperationGitSHA,
		[]any{repoURL, "main"}, pinnedCommit))
	lockBytes, err := lock.Marshal()
	require.NoError(t, err)
	_, err = core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).With(gitUserConfig).
		WithServiceBinding("gitsrv", gitSrv).
		WithEnvVariable("CACHEBUST", rand.Text()).
		WithExec([]string{"git", "clone", "git://gitsrv/repo.git", "/src"}).
		WithWorkdir("/src").
		WithNewFile("dagger.toml", "").
		WithNewFile(workspace.LockFileName, string(lockBytes)).
		WithExec([]string{"git", "add", "."}).
		WithExec([]string{"git", "commit", "-m", "workspace"}).
		WithExec([]string{"git", "push", "origin", "HEAD:main"}).
		Sync(ctx)
	require.NoError(t, err)

	workdir := t.TempDir()
	queryPath := writeQueryDoc(t, workdir, "query.graphql", `{
  git(url: "`+repoURL+`") {
    ref(name: "main") { commit }
  }
}`)
	out, err := hostDaggerExec(ctx, t, workdir, "--silent", "-W", repoURL+"@main", "query", "--doc", queryPath)
	require.NoError(t, err)
	require.Contains(t, string(out), pinnedCommit)
}

// Clients of one session can use different workspace locks, here two nested
// CLIs with their own workspaces. Each gets the image its own lock pins for a
// tag, not whichever client resolved that tag first.
func (LockfileSuite) TestNestedClientsUseOwnImagePins(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	digestOf := func(address string) string {
		imageRef, err := core.NewQuery(c).Container().From(address).ImageRef(ctx)
		require.NoError(t, err)
		_, digest, found := strings.Cut(imageRef, "@")
		require.True(t, found, "expected canonical image ref with digest: %q", imageRef)
		return digest
	}
	for _, tc := range []struct{ release, digest string }{
		{"3.20", digestOf("alpine:3.20")},
		{"3.19", digestOf("alpine:3.19")},
	} {
		out, err := workspaceBase(t, c).
			WithNewFile("dagger.toml", "").
			WithNewFile(workspace.LockFileName, mustMarshalOCISHALock(t, tc.digest)).
			WithNewFile("query.graphql", containerFromQuery).
			With(daggerExec("--silent", "query", "--doc", "query.graphql")).
			Stdout(ctx)
		require.NoError(t, err)
		require.Contains(t, out, tc.release)
	}
}

// A session keeps the lock of each remote workspace it reads. Clients of one
// session can have different remote workspaces, and each still gets the pins of
// its own workspace's commit. A local workspace in the same session still
// records its own lookups.
func (LockfileSuite) TestNestedClientsUseOwnRemoteWorkspaceLocks(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	digestOf := func(address string) string {
		imageRef, err := core.NewQuery(c).Container().From(address).ImageRef(ctx)
		require.NoError(t, err)
		_, digest, found := strings.Cut(imageRef, "@")
		require.True(t, found, "expected canonical image ref with digest: %q", imageRef)
		return digest
	}
	digest320, digest319 := digestOf("alpine:3.20"), digestOf("alpine:3.19")
	remote320 := newRemoteLockWorkspace(ctx, t, c, mustMarshalOCISHALock(t, digest320))
	remote319 := newRemoteLockWorkspace(ctx, t, c, mustMarshalOCISHALock(t, digest319))

	// Each of these calls looks the tag up in the lock for itself.
	const query = `{
  default: container { from(address: "alpine:latest") { file(path: "/etc/alpine-release") { contents } } }
  amd64: container(platform: "linux/amd64") { from(address: "alpine:latest") { file(path: "/etc/alpine-release") { contents } } }
  address: address(value: "alpine:latest") { container { file(path: "/etc/alpine-release") { contents } } }
}`
	base := workspaceBase(t, c).
		WithNewFile("dagger.toml", "").
		WithNewFile("query.graphql", query)
	releases := func(ctr *core.Container) []string {
		out, err := ctr.Stdout(ctx)
		require.NoError(t, err)
		var got map[string]json.RawMessage
		require.NoError(t, json.Unmarshal([]byte(out), &got), out)
		require.Len(t, got, 3, out)
		var releases []string
		for _, name := range []string{"default", "amd64", "address"} {
			release := regexp.MustCompile(`\d+\.\d+`).FindString(string(got[name]))
			releases = append(releases, release)
		}
		return releases
	}
	remoteRun := func(remote remoteLockWorkspace, nonce string) *core.Container {
		return base.WithEnvVariable("NONCE", nonce).
			With(daggerExec("--silent", "-W", remote.commitRef, "query", "--doc", "query.graphql"))
	}

	require.Equal(t, []string{"3.20", "3.20", "3.20"}, releases(remoteRun(remote320, rand.Text())))
	require.Equal(t, []string{"3.19", "3.19", "3.19"}, releases(remoteRun(remote319, rand.Text())))
	require.Equal(t, []string{"3.20", "3.20", "3.20"}, releases(remoteRun(remote320, rand.Text())))

	local := base.With(daggerExec("--silent", "query", "--doc", "query.graphql"))
	localLock, err := local.File("dagger.lock").Contents(ctx)
	require.NoError(t, err)
	assertOCISHALockEntry(t, []byte(localLock))
	require.NotContains(t, localLock, digest320)
	require.NotContains(t, localLock, digest319)
	requireRemoteLockUnchanged(ctx, t, c, remote320, mustMarshalOCISHALock(t, digest320))
	requireRemoteLockUnchanged(ctx, t, c, remote319, mustMarshalOCISHALock(t, digest319))
}

// A session reads a remote workspace's lock once, however many lookups it
// makes: a lock that can't be used is reported once.
func (LockfileSuite) TestRemoteWorkspaceLockIsReadOncePerSession(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	remote := newRemoteLockWorkspace(ctx, t, c, `[["version","1"]]`)
	workdir := t.TempDir()
	queryPath := writeQueryDoc(t, workdir, "query.graphql", `{
  container { from(address: "alpine:latest") { imageRef } }
  other: container { from(address: "alpine:3.20") { imageRef } }
  git(url: "`+lockTestGitRepoURL+`") {
    tag(name: "`+lockTestGitTagName+`") { commit }
  }
}`)

	out, err := hostDaggerExec(ctx, t, workdir, "--silent", "-W", remote.commitRef, "query", "--doc", queryPath)
	require.NoError(t, err, string(out))
	require.Equal(t, 1, strings.Count(string(out), "invalid workspace lockfile"), string(out))
}

// An entrypoint module pulls the image the workspace lock pins for a tag, both
// in the entrypoint's own code and in a process it starts with nesting, which
// is how an SDK entrypoint runs a module's code.
func (LockfileSuite) TestEntrypointModuleUsesImagePin(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	pinned, err := core.NewQuery(c).Container().From("alpine:3.19").ImageRef(ctx)
	require.NoError(t, err)
	_, digest, found := strings.Cut(pinned, "@")
	require.True(t, found, "expected canonical image ref with digest: %q", pinned)

	ctr := workspaceBase(t, c).
		WithNewFile("dagger.toml", "[modules.pins]\nsource = \"pins\"\n").
		WithNewFile(workspace.LockFileName, mustMarshalOCISHALock(t, digest)).
		WithNewFile("pins/dagger-module.toml", "name = \"pins\"\n\n[entrypoint]\nkind = \"dang\"\nsource = \"./entrypoint\"\n").
		WithNewFile("pins/entrypoint/main.dang", pinnedPullEntrypointSource)
	for _, fn := range []string{"pull", "process-pull"} {
		t.Run(fn, func(ctx context.Context, t *testctx.T) {
			out, err := ctr.With(daggerCallAt("pins", fn)).Stdout(ctx)
			require.NoError(t, err)
			require.True(t, strings.HasPrefix(strings.TrimSpace(out), "3.19."), "expected the pinned alpine 3.19 release, got %q", out)
		})
	}
}

var pinnedPullEntrypointSource = fmt.Sprintf(`type Entrypoint implements ModuleEntrypoint {
  pub types(workspace: Workspace!): [TypeDef!]! {
    let release = typeDef.withKind(TypeDefKind.STRING_KIND)
    [
      typeDef
        .withObject("Pins")
        .withConstructor(function("", typeDef.withObject("Pins")))
        .withFunction(function("Pull", release))
        .withFunction(function("ProcessPull", release)),
    ]
  }

  pub call(
    workspace: Workspace!,
    receiverType: String!,
    receiverValue: JSON,
    fnName: String!,
    fnArgs: JSON!,
  ): JSON! {
    if (fnName == "") {
      ("{}" :: JSON!)
    } else if (fnName == "Pull") {
      let release = container.from("alpine:latest").withExec(["sh", "-c", "tr -d '\\n' < /etc/alpine-release"]).stdout
      (("\"" + release + "\"") :: JSON!)
    } else if (fnName == "ProcessPull") {
      let result = container
        .from(%q)
        .withExec(["sh", "-c", %q], experimentalPrivilegedNesting: true)
        .file("/result.json")
        .contents
      (result :: JSON!)
    } else {
      raise "unknown function: " + fnName
    }
  }
}
`, alpineImage, `set -e
auth=$(printf '%s:' "$DAGGER_SESSION_TOKEN" | base64 | tr -d '\n')
wget -qO /response.json --header "Authorization: Basic $auth" --header 'Content-Type: application/json' \
  --post-data '{"query":"{container{from(address:\"alpine:latest\"){file(path:\"/etc/alpine-release\"){contents}}}}"}' \
  "http://127.0.0.1:$DAGGER_SESSION_PORT/query"
sed -n 's/.*"contents":"\([0-9.]*\).*/"\1"/p' /response.json > /result.json
test -s /result.json || { cat /response.json >&2; exit 1; }`)

// TestImageSettingResolvesOncePerSession covers a module setting set to an
// image address: the checks of one run share one resolution of it.
func (LockfileSuite) TestImageSettingResolvesOncePerSession(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	out, err := workspaceBase(t, c).
		WithNewFile("dagger.toml", `[modules.imaged]
source = "./imaged"
settings.base = "alpine:latest"
`).
		WithNewFile("imaged/dagger-module.toml", `name = "imaged"
engineVersion = "v1.0.0-beta.20"
[runtime]
source = "dang"
`).
		WithNewFile("imaged/main.dang", `type Imaged {
  pub base: Container!
  pub first: Void @check { base.withNewFile("/check", "first").sync; null }
  pub second: Void @check { base.withNewFile("/check", "second").sync; null }
  pub third: Void @check { base.withNewFile("/check", "third").sync; null }
}`).
		WithEnvVariable("NO_COLOR", "1").
		With(daggerExec("--progress=plain", "-vvv", "check")).
		CombinedOutput(ctx)
	require.NoError(t, err, out)
	require.Equal(t, 1, strings.Count(out, "Address.container DONE"), out)
}

func requireRemoteLockUnchanged(ctx context.Context, t *testctx.T, c *dagger.Client, remote remoteLockWorkspace, want string) {
	t.Helper()
	committedLock, err := core.NewQuery(c).Git(remote.repoURL).Commit(remote.commit).Tree().File(workspace.LockFileName).Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, want, committedLock)
}

func (LockfileSuite) TestUpdateCreatesNewFile(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	hostGitInit(t, workdir)
	writeEmptyWorkspaceConfig(t, workdir)
	lockPath := filepath.Join(workdir, workspace.LockFileName)

	_, err := hostDaggerExec(ctx, t, workdir, "lock", "update")
	require.NoError(t, err)

	lockBytes, err := os.ReadFile(lockPath)
	require.NoError(t, err)
	require.Empty(t, lockBytes, "a lockfile with zero entries should not be serialized with a version")
}

func (LockfileSuite) TestUpdateRefreshesExistingEntry(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	hostGitInit(t, workdir)
	writeEmptyWorkspaceConfig(t, workdir)
	lockPath, originalLock := writeOCISHALock(t, workdir, "sha256:"+strings.Repeat("0", 64))

	_, err := hostDaggerExec(ctx, t, workdir, "lock", "update")
	require.NoError(t, err)

	lockBytes, err := os.ReadFile(lockPath)
	require.NoError(t, err)
	require.NotEqual(t, originalLock, string(lockBytes))
	assertOCISHALockEntry(t, lockBytes)
}

func (LockfileSuite) TestUpdateSelectsEntriesAndLists(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	hostGitInit(t, workdir)
	writeEmptyWorkspaceConfig(t, workdir)

	lock := workspace.NewLock()
	imageRef := "docker.io/library/alpine:latest"
	staleDigest := "sha256:" + strings.Repeat("0", 64)
	require.NoError(t, lock.SetLookup("", workspace.LockOperationOCISHA, []any{imageRef}, staleDigest))
	require.NoError(t, lock.SetLookup("", workspace.LockOperationGitSHA, []any{
		lockTestGitRepoIdentity,
		"refs/tags/" + lockTestGitTagName,
	}, lockTestGitStaleCommit))
	before, err := lock.Marshal()
	require.NoError(t, err)
	lockPath := filepath.Join(workdir, workspace.LockFileName)
	require.NoError(t, os.WriteFile(lockPath, before, 0o600))

	selector := imageRef
	for _, args := range [][]string{
		{"lock", "list", selector},
		{"lock", "update", "--list", selector},
		{"lock", "update", "-l", selector},
	} {
		out, err := hostDaggerOutput(ctx, t, workdir, args...)
		require.NoError(t, err)
		require.Equal(t, selector, strings.TrimSpace(string(out)))
		afterList, err := os.ReadFile(lockPath)
		require.NoError(t, err)
		require.Equal(t, before, afterList)
	}

	_, err = hostDaggerExec(ctx, t, workdir, "lock", "update", selector)
	require.NoError(t, err)
	afterUpdate, err := os.ReadFile(lockPath)
	require.NoError(t, err)
	require.NotEqual(t, staleDigest, requireOCISHALockValue(t, afterUpdate, imageRef))
	assertGitLockEntry(t, afterUpdate, []any{
		lockTestGitRepoIdentity,
		"refs/tags/" + lockTestGitTagName,
	})
	require.Contains(t, string(afterUpdate), lockTestGitStaleCommit)
}

func (LockfileSuite) TestUpdateRefreshesExistingGitEntry(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	hostGitInit(t, workdir)
	writeEmptyWorkspaceConfig(t, workdir)
	lockPath, originalLock := writeGitRefLock(t, workdir, "git.branch", lockTestGitBranchName, lockTestGitBranchCommit)

	out, err := hostDaggerOutput(ctx, t, workdir, "lock", "update")
	require.NoError(t, err)
	require.Equal(t, "Updated dagger.lock", strings.TrimSpace(string(out)))

	lockBytes, err := os.ReadFile(lockPath)
	require.NoError(t, err)
	require.NotEqual(t, originalLock, string(lockBytes))
	assertGitLockEntry(t, lockBytes, []any{
		lockTestGitRepoIdentity,
		"refs/heads/" + lockTestGitBranchName,
	})
	require.NotContains(t, string(lockBytes), lockTestGitBranchCommit)
}

func (LockfileSuite) TestDefaultDiscoversQueryEntries(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	hostGitInit(t, workdir)
	writeEmptyWorkspaceConfig(t, workdir)
	queryPath := writeContainerFromQuery(t, workdir)

	_, err := hostDaggerExec(ctx, t, workdir, "--silent", "query", "--doc", queryPath)
	require.NoError(t, err)

	lockPath := filepath.Join(workdir, workspace.LockFileName)
	lockBytes, err := os.ReadFile(lockPath)
	require.NoError(t, err)
	assertOCISHALockEntry(t, lockBytes)
}

func (LockfileSuite) TestDefaultDiscoversGitEntries(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	hostGitInit(t, workdir)
	writeEmptyWorkspaceConfig(t, workdir)
	queryPath := writeQueryDoc(t, workdir, "git.graphql", gitBranchAndTagCommitQuery)

	_, err := hostDaggerExec(ctx, t, workdir, "--silent", "query", "--doc", queryPath)
	require.NoError(t, err)

	lockPath := filepath.Join(workdir, workspace.LockFileName)
	lockBytes, err := os.ReadFile(lockPath)
	require.NoError(t, err)
	assertGitLockEntry(t, lockBytes, []any{
		lockTestGitRepoIdentity,
		"refs/heads/" + lockTestGitBranchName,
	})
	assertGitLockEntry(t, lockBytes, []any{
		lockTestGitRepoIdentity,
		"refs/tags/" + lockTestGitTagName,
	})
}

func (LockfileSuite) TestDefaultNestedQuery(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	updated := workspaceBase(t, c).
		WithNewFile("dagger.toml", "").
		WithNewFile("query.graphql", containerFromQuery).
		With(daggerExec("--silent", "query", "--doc", "query.graphql"))

	_, err := updated.Stdout(ctx)
	require.NoError(t, err)

	lockContents, err := updated.File("/work/dagger.lock").Contents(ctx)
	require.NoError(t, err)
	assertOCISHALockEntry(t, []byte(lockContents))
}

func (LockfileSuite) TestNoConfigDoesNotCreateLockfile(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	hostGitInit(t, workdir)
	queryPath := writeContainerFromQuery(t, workdir)

	out, err := hostDaggerExec(ctx, t, workdir, "--silent", "query", "--doc", queryPath)
	require.NoError(t, err, string(out))
	require.Contains(t, string(out), "3.")

	_, err = os.Stat(filepath.Join(workdir, workspace.LockFileName))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func (LockfileSuite) TestExistingLockWithoutConfigIsRead(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	hostGitInit(t, workdir)
	queryPath := writeContainerFromQuery(t, workdir)
	lockContents := mustMarshalOCISHALock(t, "not-a-digest")
	require.NoError(t, os.WriteFile(
		filepath.Join(workdir, workspace.LockFileName),
		[]byte(lockContents),
		0o600,
	))

	_, err := hostDaggerExec(ctx, t, workdir, "--silent", "query", "--doc", queryPath)
	require.ErrorContains(t, err, `invalid lock digest "not-a-digest"`)

	lockBytes, err := os.ReadFile(filepath.Join(workdir, workspace.LockFileName))
	require.NoError(t, err)
	require.Equal(t, lockContents, string(lockBytes))
}

func (LockfileSuite) TestDefaultModuleCall(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	base := moduleMainFixture(t, c, "lockmod", "dang/lockmod")

	updated := base.With(daggerExec("--silent", "call", "release"))
	out, err := updated.Stdout(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, strings.TrimSpace(out))

	lockContents, err := updated.File("/work/dagger.lock").Contents(ctx)
	require.NoError(t, err)
	assertOCISHALockEntry(t, []byte(lockContents))

	reused := updated.With(daggerExec("--silent", "call", "release"))
	out, err = reused.Stdout(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, strings.TrimSpace(out))

	lockContentsAfter, err := reused.File("/work/dagger.lock").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, lockContents, lockContentsAfter)
}

func (LockfileSuite) TestWorkspaceModuleLockUpdate(ctx context.Context, t *testctx.T) {
	t.Run("top-level update is a no-op with empty workspace config", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		ctr := nativeWorkspaceBase(t, c)

		ctr = ctr.With(daggerExecRaw("lock", "update"))
		out, err := ctr.Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "Updated dagger.lock", strings.TrimSpace(out))

		out, err = ctr.With(daggerExecRaw("lock", "update")).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "Lockfile already up to date", strings.TrimSpace(out))

		lockContents, err := ctr.File("dagger.lock").Contents(ctx)
		require.NoError(t, err)
		require.Empty(t, lockContents)
	})
}

func writeContainerFromQuery(t *testctx.T, workdir string) string {
	return writeQueryDoc(t, workdir, "query.graphql", containerFromQuery)
}

type remoteLockWorkspace struct {
	repoURL   string
	branchRef string
	commitRef string
	commit    string
}

func newRemoteLockWorkspace(ctx context.Context, t *testctx.T, c *dagger.Client, lockContents string) remoteLockWorkspace {
	t.Helper()
	return newRemoteWorkspace(ctx, t, c, core.NewQuery(c).Directory().
		WithNewFile("dagger.toml", "").
		WithNewFile(workspace.LockFileName, lockContents))
}

func newRemoteWorkspace(ctx context.Context, t *testctx.T, c *dagger.Client, content *core.Directory) remoteLockWorkspace {
	t.Helper()
	branchRef := workspaceSelectionRemoteRef(ctx, t, c, content)
	repoURL := strings.TrimSuffix(branchRef, "@main")
	commit, err := core.NewQuery(c).Git(repoURL).Branch("main").CommitSHA(ctx)
	require.NoError(t, err)
	require.Len(t, commit, 40)
	return remoteLockWorkspace{
		repoURL:   repoURL,
		branchRef: branchRef,
		commitRef: repoURL + "@" + commit,
		commit:    commit,
	}
}

func writeQueryDoc(t *testctx.T, workdir, name, contents string) string {
	t.Helper()

	queryPath := filepath.Join(workdir, name)
	require.NoError(t, os.WriteFile(queryPath, []byte(contents), 0o600))
	return queryPath
}

func writeOCISHALock(t *testctx.T, workdir, digest string) (string, string) {
	t.Helper()

	lockPath := filepath.Join(workdir, workspace.LockFileName)

	lockContents := mustMarshalOCISHALock(t, digest)
	require.NoError(t, os.WriteFile(lockPath, []byte(lockContents), 0o600))

	// a valid workspace must contain a dagger.toml file
	configPath := filepath.Join(workdir, "dagger.toml")
	require.NoError(t, os.WriteFile(configPath, []byte{}, 0o600))

	return lockPath, lockContents
}

func writeEmptyWorkspaceConfig(t *testctx.T, workdir string) {
	t.Helper()

	// a valid workspace must contain a dagger.toml file
	configPath := filepath.Join(workdir, "dagger.toml")
	require.NoError(t, os.MkdirAll(filepath.Dir(configPath), 0o755))
	require.NoError(t, os.WriteFile(configPath, []byte{}, 0o600))
}

func writeGitRefLock(t *testctx.T, workdir, operation, name, commit string) (string, string) {
	t.Helper()

	lockPath := filepath.Join(workdir, workspace.LockFileName)

	lockContents := mustMarshalGitRefLock(t, operation, name, commit)
	require.NoError(t, os.WriteFile(lockPath, []byte(lockContents), 0o600))
	return lockPath, lockContents
}

func mustMarshalOCISHALock(t *testctx.T, digest string) string {
	t.Helper()

	lock := workspace.NewLock()
	require.NoError(t, lock.SetLookup("", "oci-sha", []any{"docker.io/library/alpine:latest"}, digest))

	lockBytes, err := lock.Marshal()
	require.NoError(t, err)
	return string(lockBytes)
}

func mustMarshalGitRefLock(t *testctx.T, operation, name, commit string) string {
	t.Helper()

	selector := name
	switch operation {
	case "git.head":
		selector = "HEAD"
	case "git.branch":
		selector = "refs/heads/" + strings.TrimPrefix(name, "refs/heads/")
	case "git.tag":
		selector = "refs/tags/" + strings.TrimPrefix(name, "refs/tags/")
	case "git.ref":
	default:
		require.FailNow(t, "unsupported Git lock operation", operation)
	}

	lock := workspace.NewLock()
	require.NoError(t, lock.SetLookup("", "git-sha", []any{lockTestGitRepoURL, selector}, commit))

	lockBytes, err := lock.Marshal()
	require.NoError(t, err)
	return string(lockBytes)
}

func assertOCISHALockEntry(t *testctx.T, lockBytes []byte) {
	t.Helper()
	require.True(t, strings.HasPrefix(string(lockBytes), lockfile.HeaderComment+"\n"+`[["version","2"]]`), "lockfile: %q", string(lockBytes))
	parsed, err := lockfile.Parse(lockBytes)
	require.NoError(t, err)

	var found bool
	for _, entry := range parsed.Entries() {
		if entry.Namespace != "" || entry.Operation != "oci-sha" {
			continue
		}
		found = true
		require.Len(t, entry.Inputs, 1)

		ref, ok := entry.Inputs[0].(string)
		require.True(t, ok)
		require.Contains(t, ref, "alpine:latest")

		value := entry.Value
		require.True(t, strings.HasPrefix(value, "sha256:"))
	}

	require.True(t, found, "expected oci-sha entry in lockfile")
}

func assertGitLockEntry(t *testctx.T, lockBytes []byte, expectedInputs []any) {
	t.Helper()
	require.True(t, strings.HasPrefix(string(lockBytes), lockfile.HeaderComment+"\n"+`[["version","2"]]`), "lockfile: %q", string(lockBytes))
	parsed, err := lockfile.Parse(lockBytes)
	require.NoError(t, err)

	var found bool
	for _, entry := range parsed.Entries() {
		if entry.Namespace != "" || entry.Operation != "git-sha" {
			continue
		}
		if !equalLockInputs(entry.Inputs, expectedInputs) {
			continue
		}

		found = true
		result := entry.Value
		require.Len(t, result, 40)
	}

	require.True(t, found, "expected git-sha entry in lockfile")
}

func assertNoModuleResolveLockEntry(t *testctx.T, lockBytes []byte) {
	t.Helper()
	parsed, err := lockfile.Parse(lockBytes)
	require.NoError(t, err)

	for _, entry := range parsed.Entries() {
		require.NotEqual(t, "modules.resolve", entry.Operation)
	}
}

func equalLockInputs(actual, expected []any) bool {
	if len(actual) != len(expected) {
		return false
	}
	for i := range actual {
		if actual[i] != expected[i] {
			return false
		}
	}
	return true
}

const gitLatestCommitQuery = `{
  git(url: "` + lockTestGitRepoURL + `") {
    latest {
      ref
      commit
    }
  }
}
`

func (LockfileSuite) TestGitLatestCreatesPin(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	hostGitInit(t, workdir)
	writeEmptyWorkspaceConfig(t, workdir)
	queryPath := writeQueryDoc(t, workdir, "git-latest.graphql", gitLatestCommitQuery)

	_, err := hostDaggerExec(ctx, t, workdir, "--silent", "query", "--doc", queryPath)
	require.NoError(t, err)

	lockBytes, err := os.ReadFile(filepath.Join(workdir, workspace.LockFileName))
	require.NoError(t, err)
	assertGitLatestLockEntry(t, lockBytes)
}

func (LockfileSuite) TestGitLatestVersionQueryCreatesPin(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	hostGitInit(t, workdir)
	writeEmptyWorkspaceConfig(t, workdir)
	queryPath := writeQueryDoc(t, workdir, "git-version.graphql", `{
  git(url: "`+lockTestGitRepoURL+`") {
    latest(version: "v0.18") {
      ref
      commit
    }
  }
}`)

	out, err := hostDaggerExec(ctx, t, workdir, "--silent", "query", "--doc", queryPath)
	require.NoError(t, err)

	lockBytes, err := os.ReadFile(filepath.Join(workdir, workspace.LockFileName))
	require.NoError(t, err)
	parsed, err := lockfile.Parse(lockBytes)
	require.NoError(t, err)

	var selectedRef string
	for _, entry := range parsed.Entries() {
		if entry.Namespace != "" || entry.Operation != workspace.LockOperationGitLatest {
			continue
		}
		require.Equal(t, workspace.LookupInputs(
			[]any{lockTestGitRepoIdentity},
			workspace.LookupOption{Name: "version", Value: "v0.18"},
		), entry.Inputs)
		selectedRef = entry.Value
	}
	require.True(t, strings.HasPrefix(selectedRef, "refs/tags/v0.18."), selectedRef)
	require.Contains(t, string(out), selectedRef)
	assertGitLockEntry(t, lockBytes, []any{lockTestGitRepoIdentity, selectedRef})
}

func (LockfileSuite) TestGitLatestUsesPin(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	hostGitInit(t, workdir)
	writeEmptyWorkspaceConfig(t, workdir)
	queryPath := writeQueryDoc(t, workdir, "git-latest.graphql", gitLatestCommitQuery)
	writeGitLatestLock(t, workdir, "refs/tags/"+lockTestGitTagName+"@"+lockTestGitStaleCommit)

	out, err := hostDaggerExec(ctx, t, workdir, "--silent", "query", "--doc", queryPath)
	require.NoError(t, err)
	require.Contains(t, string(out), "refs/tags/"+lockTestGitTagName)
	require.Contains(t, string(out), lockTestGitStaleCommit)
}

func (LockfileSuite) TestGitLatestPinnedDoesNotLoadRemoteMetadata(ctx context.Context, t *testctx.T) {
	const unavailableRemote = "git://example.invalid/dagger.git"
	const pinnedCommit = "0123456789abcdef0123456789abcdef01234567"

	workdir := t.TempDir()
	hostGitInit(t, workdir)
	writeEmptyWorkspaceConfig(t, workdir)
	queryPath := writeQueryDoc(t, workdir, "git-latest.graphql", `{
  git(url: "`+unavailableRemote+`") {
    latest {
      ref
      commit
    }
  }
}
`)
	writeGitLatestLockForRemote(
		t,
		workdir,
		unavailableRemote,
		"refs/tags/v1.2.3@"+pinnedCommit,
	)

	out, err := hostDaggerExec(
		ctx,
		t,
		workdir,
		"--silent",
		"query",
		"--doc",
		queryPath,
	)
	require.NoError(t, err)
	require.Contains(t, string(out), "refs/tags/v1.2.3")
	require.Contains(t, string(out), pinnedCommit)
}

// Unlike git://, an https:// URL without explicit auth makes the parent git
// resolver probe the remote for visibility before latest can use the workspace
// pin. That probe must not fail the query when the remote is unreachable.
func (LockfileSuite) TestGitLatestPinnedHTTPSUnavailableRemoteUsesPin(ctx context.Context, t *testctx.T) {
	const unavailableRemote = "https://git.example.invalid/dagger.git"
	const pinnedCommit = "0123456789abcdef0123456789abcdef01234567"

	workdir := t.TempDir()
	hostGitInit(t, workdir)
	writeEmptyWorkspaceConfig(t, workdir)
	queryPath := writeQueryDoc(t, workdir, "git-latest.graphql", `{
  git(url: "`+unavailableRemote+`") {
    latest {
      ref
      commit
    }
  }
}
`)
	writeGitLatestLockForRemote(
		t,
		workdir,
		unavailableRemote,
		"refs/tags/v1.2.3@"+pinnedCommit,
	)

	out, err := hostDaggerExec(
		ctx,
		t,
		workdir,
		"--silent",
		"query",
		"--doc",
		queryPath,
	)
	require.NoError(t, err)
	require.Contains(t, string(out), "refs/tags/v1.2.3")
	require.Contains(t, string(out), pinnedCommit)
}

// A scheme-less source must keep its own transport fallback. The workspace
// lock is shared and committed, so it can name a transport that this user
// cannot reach: one contributor pins over SSH, the next has HTTPS access only.
// Selecting the locked transport strands the second contributor on a
// repository they can otherwise read.
//
// The entry is written userless, as ssh://host/path, because that is the form
// ParseCloneURL builds for a scheme-less ref and therefore the only form a
// candidate can match. Dagger records a resolved SSH remote as
// ssh://git@host/path, which matches no candidate, so rewriting the entry that
// way would leave the test passing against the very selection it guards.
//
// This covers transport selection, not credentials. Proving the HTTPS-only
// versus SSH-only case needs two credential environments, which the suite
// cannot provide.
func (LockfileSuite) TestSchemelessRemoteIgnoresLockedTransport(ctx context.Context, t *testctx.T) {
	const schemelessRemote = "github.com/dagger/dagger-test-modules"
	const sshRemote = "ssh://" + schemelessRemote

	workdir := t.TempDir()
	hostGitInit(t, workdir)
	writeEmptyWorkspaceConfig(t, workdir)
	queryPath := writeQueryDoc(t, workdir, "git-url.graphql", `{
  git(url: "`+schemelessRemote+`") {
    url
  }
}
`)
	writeGitLatestLockForRemote(
		t,
		workdir,
		sshRemote,
		"refs/heads/main@4232918aa11c5347758ce657659e92f43610f0ff",
	)

	out, err := hostDaggerExec(
		ctx,
		t,
		workdir,
		"--silent",
		"query",
		"--doc",
		queryPath,
	)
	require.NoError(t, err)
	require.Contains(t, string(out), "https://"+schemelessRemote)
}

func (LockfileSuite) TestGitLatestPinnedRejectsInvalidRef(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	hostGitInit(t, workdir)
	writeEmptyWorkspaceConfig(t, workdir)
	queryPath := writeQueryDoc(t, workdir, "git-latest.graphql", `{
  git(url: "git://example.invalid/dagger.git") {
    latest { commit }
  }
}`)
	writeGitLatestLockForRemote(
		t,
		workdir,
		"git://example.invalid/dagger.git",
		"refs/pull/1/head@0123456789abcdef0123456789abcdef01234567",
	)

	_, err := hostDaggerExec(
		ctx,
		t,
		workdir,
		"--silent",
		"query",
		"--doc",
		queryPath,
	)
	require.ErrorContains(t, err, `invalid git-latest ref "refs/pull/1/head"`)
}

// dagger lock update must refresh git-latest entries for private repositories: the
// lock stores only the remote URL, so the update path has to recover the same
// credential-helper access that created the pin.
func (LockfileSuite) TestUpdateRefreshesPrivateGitLatestEntry(ctx context.Context, t *testctx.T) {
	const privateRepoURL = "https://github.com/grouville/daggerverse-private.git"
	stalePin := "refs/heads/main@" + strings.Repeat("0", 40)

	workdir := t.TempDir()
	hostGitInit(t, workdir)
	writeEmptyWorkspaceConfig(t, workdir)
	lockPath, originalLock := writeGitLatestLockForRemote(t, workdir, privateRepoURL, stalePin)

	// same committed read-only PAT as TestGitCredentialErrors
	encodedPAT := "Z2l0aHViX3BhdF8xMUFIUlpENFEwMEtMbWswNkJCV2RIX2MyM1psUWU2MzVTVFJ6YkhGdUg4QXNoR2hXN3hCZnFYSDA0YmllejhRZXdFNlpCVFRSUnBlRjdQRDI5Cg=="
	decodedPAT, err := base64.StdEncoding.DecodeString(encodedPAT)
	require.NoError(t, err)
	token := strings.TrimSpace(string(decodedPAT))

	gitConfigPath := filepath.Join(workdir, ".gitconfig")
	require.NoError(t, os.WriteFile(gitConfigPath, []byte(makeGitCredentials("github.com", "x-token-auth", token)), 0o600))

	cmd := hostDaggerCommandRaw(ctx, t, workdir, "lock", "update")
	cmd.Env = append(cmd.Env,
		"GIT_CONFIG_GLOBAL="+gitConfigPath,
		"GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))

	lockBytes, err := os.ReadFile(lockPath)
	require.NoError(t, err)
	require.NotEqual(t, originalLock, string(lockBytes))
	require.NotContains(t, string(lockBytes), stalePin)
}

// dagger lock update must refresh an entry for a repository served over SSH on
// a non-default port. The lock records the repository scheme-less, as
// host:port/path, so the update path has to pick the transport again: HTTPS
// to that port reaches an SSH server and fails, and SSH must still be tried.
func (LockfileSuite) TestUpdateRefreshesSSHCustomPortGitEntry(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	sockPath, cleanup := setupPrivateRepoSSHAgent(t)
	t.Cleanup(cleanup)
	decodedKey, err := base64.StdEncoding.DecodeString(base64EncodedPrivateKey)
	require.NoError(t, err)
	signer, err := ssh.ParsePrivateKey(decodedKey)
	require.NoError(t, err)

	const sshPort = 2222
	sshSvc, err := core.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"apk", "add", "git", "openssh"}).
		WithExec([]string{"ssh-keygen", "-t", "ed25519", "-f", "/etc/ssh/host_key", "-N", ""}).
		// A locked account ("!") cannot log in over SSH, even with a key.
		WithExec([]string{"sh", "-c", "adduser -D git && sed -i 's/^git:!/git:*/' /etc/shadow"}).
		WithNewFile("/home/git/.ssh/authorized_keys", string(ssh.MarshalAuthorizedKey(signer.PublicKey()))).
		With(gitUserConfig).
		WithExec([]string{"sh", "-c", `set -e
git init -b main /dagger/module
cd /dagger/module
echo test > README.md
git add README.md
git commit -m init
chown -R git:git /home/git /dagger
chmod 700 /home/git/.ssh
chmod 600 /home/git/.ssh/authorized_keys`}).
		WithExposedPort(sshPort).
		WithDefaultArgs([]string{"/usr/sbin/sshd", "-D", "-e", "-h", "/etc/ssh/host_key", "-p", fmt.Sprint(sshPort)}).
		AsService().
		Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = sshSvc.Stop(ctx) })

	// The host CLI's engine reaches the service by address, not by its
	// session-scoped name.
	shortHost, err := sshSvc.Hostname(ctx)
	require.NoError(t, err)
	getentOut, err := core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"getent", "hosts", shortHost}).
		Stdout(ctx)
	require.NoError(t, err)
	fields := strings.Fields(getentOut)
	require.NotEmpty(t, fields, "unexpected getent output: %q", getentOut)
	sshURL := fmt.Sprintf("ssh://git@%s:%d/dagger/module", fields[0], sshPort)

	mainCommit, err := core.NewQuery(c).Git(sshURL, core.GitOpts{
		SSHAuthSocket: core.NewQuery(c).Host().UnixSocket(sockPath),
	}).Branch("main").CommitSHA(ctx)
	require.NoError(t, err)

	workdir := t.TempDir()
	hostGitInit(t, workdir)
	writeEmptyWorkspaceConfig(t, workdir)
	lock := workspace.NewLock()
	require.NoError(t, lock.SetLookup("", "git-sha", []any{sshURL, "refs/heads/main"}, strings.Repeat("0", 40)))
	lockBytes, err := lock.Marshal()
	require.NoError(t, err)
	identity := fmt.Sprintf("%s:%d/dagger/module", fields[0], sshPort)
	require.Contains(t, string(lockBytes), identity)
	require.NotContains(t, string(lockBytes), sshURL)
	lockPath := filepath.Join(workdir, workspace.LockFileName)
	require.NoError(t, os.WriteFile(lockPath, lockBytes, 0o600))

	cmd := hostDaggerCommandRaw(ctx, t, workdir, "lock", "update")
	cmd.Env = append(cmd.Env, "SSH_AUTH_SOCK="+sockPath)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))

	lockBytes, err = os.ReadFile(lockPath)
	require.NoError(t, err)
	assertGitLockEntryResult(t, lockBytes, []any{identity, "refs/heads/main"}, mainCommit)
}

func (LockfileSuite) TestUpdateRefreshesExistingGitLatestEntry(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	hostGitInit(t, workdir)
	writeEmptyWorkspaceConfig(t, workdir)
	staleCommit := strings.Repeat("0", 40)
	lockPath, originalLock := writeGitLatestLock(
		t,
		workdir,
		"refs/tags/"+lockTestGitTagName+"@"+staleCommit,
	)

	// `dagger lock update` renders no pipeline, so the engine warning it emits is only
	// visible through the plain frontend, selected via DAGGER_PROGRESS.
	updateCmd := hostDaggerCommand(ctx, t, workdir, "lock", "update")
	updateCmd.Env = append(updateCmd.Env, "DAGGER_PROGRESS=plain")
	out, err := updateCmd.CombinedOutput()
	require.NoError(t, err, string(out))
	require.Contains(t, string(out), "git tag points to a different commit")
	require.Contains(t, string(out), "Updated dagger.lock")

	lockBytes, err := os.ReadFile(lockPath)
	require.NoError(t, err)
	require.NotEqual(t, originalLock, string(lockBytes))
	assertGitLatestLockEntry(t, lockBytes)
	assertGitLockEntryResult(t, lockBytes, []any{
		lockTestGitRepoIdentity,
		"refs/tags/" + lockTestGitTagName,
	}, lockTestGitTagCommit)
	require.NotContains(t, string(lockBytes), staleCommit)
}

func writeGitLatestLock(t *testctx.T, workdir, pin string) (string, string) {
	return writeGitLatestLockForRemote(
		t,
		workdir,
		lockTestGitRepoURL,
		pin,
	)
}

func writeGitLatestLockForRemote(
	t *testctx.T,
	workdir,
	remoteURL,
	pin string,
) (string, string) {
	t.Helper()

	lock := workspace.NewLock()
	ref, commit, found := strings.Cut(pin, "@")
	require.True(t, found)
	require.NoError(t, lock.SetLookup("", "git-latest", []any{remoteURL}, ref))
	require.NoError(t, lock.SetLookup("", "git-sha", []any{remoteURL, ref}, commit))
	lockBytes, err := lock.Marshal()
	require.NoError(t, err)

	lockPath := filepath.Join(workdir, workspace.LockFileName)
	require.NoError(t, os.WriteFile(lockPath, lockBytes, 0o600))
	return lockPath, string(lockBytes)
}

func assertGitLockEntryResult(
	t *testctx.T,
	lockBytes []byte,
	expectedInputs []any,
	expectedResult string,
) {
	t.Helper()

	parsed, err := lockfile.Parse(lockBytes)
	require.NoError(t, err)
	for _, entry := range parsed.Entries() {
		if entry.Namespace != "" || entry.Operation != "git-sha" {
			continue
		}
		if !equalLockInputs(entry.Inputs, expectedInputs) {
			continue
		}
		result := entry.Value
		require.Equal(t, expectedResult, result)
		return
	}
	require.FailNow(t, "expected git-sha entry")
}

func assertGitLatestLockEntry(t *testctx.T, lockBytes []byte) {
	t.Helper()

	parsed, err := lockfile.Parse(lockBytes)
	require.NoError(t, err)
	var selectedRef string
	for _, entry := range parsed.Entries() {
		if entry.Namespace != "" || entry.Operation != "git-latest" {
			continue
		}
		require.Equal(t, []any{lockTestGitRepoIdentity}, entry.Inputs)
		selectedRef = entry.Value
		require.True(t, strings.HasPrefix(selectedRef, "refs/tags/"), selectedRef)
		break
	}
	require.NotEmpty(t, selectedRef, "expected git-latest entry in lockfile")
	assertGitLockEntry(t, lockBytes, []any{lockTestGitRepoIdentity, selectedRef})
}

const ociLatestImageRefQuery = `{
  container {
    from(address: "alpine") {
      imageRef
    }
  }
}
`

func (LockfileSuite) TestOCILatestLockLifecycle(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	hostGitInit(t, workdir)
	writeEmptyWorkspaceConfig(t, workdir)
	queryPath := writeQueryDoc(t, workdir, "latest-image-ref.graphql", ociLatestImageRefQuery)

	out, err := hostDaggerExec(ctx, t, workdir, "--silent", "query", "--doc", queryPath)
	require.NoError(t, err)

	lockPath := filepath.Join(workdir, workspace.LockFileName)
	lockBytes, err := os.ReadFile(lockPath)
	require.NoError(t, err)
	pin := assertOCILatestLockEntry(t, lockBytes)
	require.Contains(t, string(out), pin)

	pinnedOut, err := hostDaggerExec(ctx, t, workdir, "--silent", "query", "--doc", queryPath)
	require.NoError(t, err)
	require.Contains(t, string(pinnedOut), pin)

	pinnedLockBytes, err := os.ReadFile(lockPath)
	require.NoError(t, err)
	require.Equal(t, lockBytes, pinnedLockBytes)

	staleSelectedRef := "docker.io/library/alpine:3.20"
	staleSelectedDigest := "sha256:" + strings.Repeat("0", 64)
	stalePin := staleSelectedRef + "@" + staleSelectedDigest
	staleLatestDigest := "sha256:" + strings.Repeat("1", 64)
	writeOCILatestLock(t, workdir, stalePin, staleLatestDigest)

	_, err = hostDaggerExec(ctx, t, workdir, "lock", "update")
	require.NoError(t, err)

	updatedLockBytes, err := os.ReadFile(lockPath)
	require.NoError(t, err)
	updatedPin := assertOCILatestLockEntry(t, updatedLockBytes)
	require.NotEqual(t, stalePin, updatedPin)
	require.NotEqual(
		t,
		staleSelectedDigest,
		requireOCISHALockValue(t, updatedLockBytes, staleSelectedRef),
	)
	require.NotEqual(
		t,
		staleLatestDigest,
		requireOCISHALockValue(t, updatedLockBytes, "docker.io/library/alpine:latest"),
	)
}

func (LockfileSuite) TestOCIVersionQueryCreatesPin(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	hostGitInit(t, workdir)
	writeEmptyWorkspaceConfig(t, workdir)
	queryPath := writeQueryDoc(t, workdir, "oci-version.graphql", `{
  container {
    from(address: "alpine", version: "3.20") {
      imageRef
    }
  }
}`)

	_, err := hostDaggerExec(ctx, t, workdir, "--silent", "query", "--doc", queryPath)
	require.NoError(t, err)

	lockBytes, err := os.ReadFile(filepath.Join(workdir, workspace.LockFileName))
	require.NoError(t, err)
	parsed, err := lockfile.Parse(lockBytes)
	require.NoError(t, err)

	var selectedTag string
	for _, entry := range parsed.Entries() {
		if entry.Namespace != "" || entry.Operation != workspace.LockOperationOCILatest {
			continue
		}
		require.Equal(t, workspace.LookupInputs(
			[]any{"docker.io/library/alpine"},
			workspace.LookupOption{Name: "version", Value: "3.20"},
		), entry.Inputs)
		selectedTag = entry.Value
	}
	require.True(t, strings.HasPrefix(selectedTag, "3.20."), selectedTag)
	require.NotEmpty(t, requireOCISHALockValue(t, lockBytes, "docker.io/library/alpine:"+selectedTag))
}

func (LockfileSuite) TestOCIVersionQueryRejectsTaggedAddress(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	hostGitInit(t, workdir)
	writeEmptyWorkspaceConfig(t, workdir)
	queryPath := writeQueryDoc(t, workdir, "oci-version-tag.graphql", `{
  container {
    from(address: "alpine:3.20", version: "3.20") {
      imageRef
    }
  }
}`)

	_, err := hostDaggerExec(ctx, t, workdir, "--silent", "query", "--doc", queryPath)
	require.ErrorContains(t, err, `version query "3.20" cannot be used with image address "alpine:3.20" because it contains a tag or digest`)
}

func writeOCILatestLock(
	t *testctx.T,
	workdir,
	pin,
	latestDigest string,
) {
	t.Helper()

	ref, imageDigest, found := strings.Cut(pin, "@")
	require.True(t, found)
	tag := strings.TrimPrefix(ref, "docker.io/library/alpine:")
	lock := workspace.NewLock()
	require.NoError(t, lock.SetLookup(
		"",
		"oci-latest",
		[]any{"docker.io/library/alpine"},
		tag,
	))
	require.NoError(t, lock.SetLookup(
		"",
		"oci-sha",
		[]any{"docker.io/library/alpine:latest"},
		latestDigest,
	))
	require.NoError(t, lock.SetLookup(
		"",
		"oci-sha",
		[]any{ref},
		imageDigest,
	))
	lockBytes, err := lock.Marshal()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(
		filepath.Join(workdir, workspace.LockFileName),
		lockBytes,
		0o600,
	))
}

func requireOCISHALockValue(t *testctx.T, lockBytes []byte, ref string) string {
	t.Helper()

	parsed, err := lockfile.Parse(lockBytes)
	require.NoError(t, err)
	for _, entry := range parsed.Entries() {
		if entry.Namespace != "" || entry.Operation != "oci-sha" {
			continue
		}
		if !equalLockInputs(entry.Inputs, []any{ref}) {
			continue
		}
		return entry.Value
	}
	require.FailNow(t, "expected oci-sha entry", ref)
	return ""
}

func assertOCILatestLockEntry(t *testctx.T, lockBytes []byte) string {
	t.Helper()

	parsed, err := lockfile.Parse(lockBytes)
	require.NoError(t, err)

	var selectedTag string
	for _, entry := range parsed.Entries() {
		if entry.Namespace != "" || entry.Operation != "oci-latest" {
			continue
		}
		require.Len(t, entry.Inputs, 1)
		require.Equal(t, "docker.io/library/alpine", entry.Inputs[0])
		selectedTag = entry.Value

		version := selectedTag
		if !strings.HasPrefix(version, "v") {
			version = "v" + version
		}
		require.True(t, semver.IsValid(version), "expected semantic-version tag in %q", selectedTag)
		require.Empty(t, semver.Prerelease(version), "expected stable tag in %q", selectedTag)
		break
	}

	require.NotEmpty(t, selectedTag, "expected oci-latest entry in lockfile")
	taggedRef := "docker.io/library/alpine:" + selectedTag
	for _, entry := range parsed.Entries() {
		if entry.Namespace != "" || entry.Operation != "oci-sha" {
			continue
		}
		if !equalLockInputs(entry.Inputs, []any{taggedRef}) {
			continue
		}
		imageDigest := entry.Value
		require.True(t, strings.HasPrefix(imageDigest, "sha256:"), imageDigest)
		return taggedRef + "@" + imageDigest
	}
	require.FailNow(t, "expected oci-sha entry for selected tag")
	return ""
}

// The repository result behind Query.git is shared across clients, but a named
// ref lookup consults the calling client's workspace lock: which pin applies,
// and whether a missing pin should be written. Those lookups must therefore be
// scoped per client, or one workspace's pinned (or unpinned) answer would be
// served to the next workspace that asks.
func (LockfileSuite) TestGitLatestPinIsolatedAcrossClients(ctx context.Context, t *testctx.T) {
	newWorkdir := func() (string, string) {
		workdir := t.TempDir()
		hostGitInit(t, workdir)
		writeEmptyWorkspaceConfig(t, workdir)
		return workdir, writeQueryDoc(t, workdir, "git-latest.graphql", gitLatestCommitQuery)
	}
	stalePin := "refs/tags/" + lockTestGitTagName + "@" + lockTestGitStaleCommit

	// An unpinned workspace resolves fresh and records its own pin. Its result
	// is now cached engine-wide.
	unpinned, unpinnedQuery := newWorkdir()
	out, err := hostDaggerExec(ctx, t, unpinned, "--silent", "query", "--doc", unpinnedQuery)
	require.NoError(t, err)
	require.NotContains(t, string(out), lockTestGitStaleCommit)
	lockBytes, err := os.ReadFile(filepath.Join(unpinned, workspace.LockFileName))
	require.NoError(t, err)
	assertGitLatestLockEntry(t, lockBytes)

	// A pinned workspace still gets its pin, not the cached fresh result.
	pinned, pinnedQuery := newWorkdir()
	writeGitLatestLock(t, pinned, stalePin)
	out, err = hostDaggerExec(ctx, t, pinned, "--silent", "query", "--doc", pinnedQuery)
	require.NoError(t, err)
	require.Contains(t, string(out), "refs/tags/"+lockTestGitTagName)
	require.Contains(t, string(out), lockTestGitStaleCommit)

	// And another unpinned workspace neither inherits that pin nor skips
	// writing its own.
	unpinnedAgain, unpinnedAgainQuery := newWorkdir()
	out, err = hostDaggerExec(ctx, t, unpinnedAgain, "--silent", "query", "--doc", unpinnedAgainQuery)
	require.NoError(t, err)
	require.NotContains(t, string(out), lockTestGitStaleCommit)
	lockBytes, err = os.ReadFile(filepath.Join(unpinnedAgain, workspace.LockFileName))
	require.NoError(t, err)
	assertGitLatestLockEntry(t, lockBytes)
}
