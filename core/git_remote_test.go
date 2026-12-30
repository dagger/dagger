package core

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/internal/buildkit/executor/oci"
	"github.com/dagger/dagger/util/gitutil"
	"github.com/stretchr/testify/require"
)

func gitMirrorTestRun(t testing.TB, dir string, args ...string) string {
	t.Helper()
	git := gitutil.NewEngineGitCLI(gitutil.WithDir(dir))
	out, err := git.Run(context.Background(), args...)
	require.NoError(t, err)
	return strings.TrimSpace(string(out))
}

// These use file:// (not Git's local-copy optimization), with packet and raw
// pack tracing, so negotiation regressions are visible in actual wire bytes.
func gitMirrorTestSource(t *testing.T) (source, base, next string) {
	t.Helper()
	source = t.TempDir()
	gitMirrorTestRun(t, source, "init", "--quiet", "--initial-branch=main")
	random := rand.New(rand.NewPCG(1, 2))
	commitTime := int64(1_000_000_000)
	commit := func(message string) {
		commitTime++
		git := gitutil.NewEngineGitCLI(gitutil.WithDir(source), gitutil.WithConfig(map[string]string{
			"user.name": "Dagger", "user.email": "dagger@localhost",
		}), gitutil.WithExec(func(_ context.Context, cmd *exec.Cmd) error {
			date := fmt.Sprintf("%d +0000", commitTime)
			cmd.Env = append(cmd.Env, "GIT_AUTHOR_DATE="+date, "GIT_COMMITTER_DATE="+date)
			return cmd.Run()
		}))
		_, err := git.Run(context.Background(), "commit", "-m", message)
		require.NoError(t, err)
	}
	writeRandom := func(name string, size int) {
		data := make([]byte, size)
		for i := range data {
			data[i] = byte(random.Uint32())
		}
		require.NoError(t, os.WriteFile(filepath.Join(source, name), data, 0o644))
	}
	writeRandom("history", 64*1024)
	gitMirrorTestRun(t, source, "add", ".")
	commit("history")
	gitMirrorTestRun(t, source, "rm", "history")
	writeRandom("large", 256*1024)
	gitMirrorTestRun(t, source, "add", ".")
	commit("base")
	base = gitMirrorTestRun(t, source, "rev-parse", "HEAD")
	gitMirrorTestRun(t, source, "tag", "base")
	require.NoError(t, os.WriteFile(filepath.Join(source, "small"), []byte("new"), 0o644))
	gitMirrorTestRun(t, source, "add", ".")
	commit("next")
	next = gitMirrorTestRun(t, source, "rev-parse", "HEAD")
	return source, base, next
}

func gitMirrorTestRepo(t *testing.T, source string) (*RemoteGitRepository, *gitutil.GitCLI, string) {
	t.Helper()
	mirror := t.TempDir()
	gitMirrorTestRun(t, mirror, "init", "--bare", "--quiet")
	gitMirrorTestRun(t, mirror, "remote", "add", "origin", "file://"+source)
	// Local transport is limited to this fixture, not accepted by the public API.
	url := &gitutil.GitURL{Scheme: "file", Path: source}
	return &RemoteGitRepository{URL: url}, gitutil.NewEngineGitCLI(gitutil.WithGitDir(mirror)), mirror
}

func gitMirrorTestFetch(t *testing.T, repo *RemoteGitRepository, git *gitutil.GitCLI, sha string, depth int) {
	t.Helper()
	ctx := context.Background()
	refs, err := gitRefsToFetch(ctx, git, depth, []*RemoteGitRef{{Ref: &gitutil.Ref{SHA: sha}}})
	require.NoError(t, err)
	_, err = repo.fetchObjects(ctx, git, depth, false, refs)
	require.NoError(t, err)
}

func gitMirrorTestTrace(t *testing.T, git *gitutil.GitCLI, fn func(*gitutil.GitCLI)) (string, int) {
	t.Helper()
	traceDir := t.TempDir()
	git = git.New(gitutil.WithExec(func(_ context.Context, cmd *exec.Cmd) error {
		cmd.Env = append(cmd.Env, "GIT_TRACE_PACKET="+filepath.Join(traceDir, "packets"), "GIT_TRACE_PACKFILE="+filepath.Join(traceDir, "pack"))
		return cmd.Run()
	}))
	fn(git)
	readTrace := func(name string) []byte {
		data, err := os.ReadFile(filepath.Join(traceDir, name))
		if !os.IsNotExist(err) {
			require.NoError(t, err)
		}
		return data
	}
	return string(readTrace("packets")), len(readTrace("pack"))
}

func TestGitMirrorFetchNegotiation(t *testing.T) {
	source, base, next := gitMirrorTestSource(t)
	for _, legacy := range []bool{true, false} {
		for _, initialDepth := range []int{0, 1} {
			t.Run(fmt.Sprintf("legacy=%v/depth=%d", legacy, initialDepth), func(t *testing.T) {
				repo, git, mirror := gitMirrorTestRepo(t, source)
				fetch := func(sha string, depth int) (string, int) {
					return gitMirrorTestTrace(t, git, func(git *gitutil.GitCLI) {
						if !legacy {
							gitMirrorTestFetch(t, repo, git, sha, depth)
							return
						}
						// Reproduce the old fetch: no destination ref, only FETCH_HEAD.
						args := []string{"fetch", "--no-tags", "--force"}
						if depth > 0 {
							args = append(args, fmt.Sprintf("--depth=%d", depth))
						} else if _, err := os.Stat(filepath.Join(mirror, "shallow")); err == nil {
							args = append(args, "--unshallow")
						}
						_, err := git.Run(context.Background(), append(args, "origin", sha)...)
						require.NoError(t, err)
					})
				}
				_, initialBytes := fetch(base, initialDepth)
				if initialDepth == 1 {
					require.Equal(t, "1", gitMirrorTestRun(t, mirror, "rev-list", "--count", base))
					_, fullBytes := fetch(base, 0)
					t.Logf("initial shallow=%d bytes; unshallow=%d bytes", initialBytes, fullBytes)
					// Full history really is missing initially; retaining tips cannot
					// eliminate that transfer, but should not resend the large tree.
					require.Greater(t, fullBytes, 64*1024)
					if !legacy {
						require.Less(t, fullBytes, 128*1024)
					}
				}
				require.Equal(t, "2", gitMirrorTestRun(t, mirror, "rev-list", "--count", base))
				packets, nextBytes := fetch(next, 1)
				t.Logf("new depth1 tip=%d bytes; have base=%v", nextBytes, strings.Contains(packets, "fetch> have "+base))
				if legacy {
					require.NotContains(t, packets, "fetch> have "+base)
					require.Greater(t, nextBytes, 256*1024)
				} else {
					require.Contains(t, packets, "fetch> have "+base)
					require.Less(t, nextBytes, 4096, "existing large blob must not transfer again")
					// Depth limits would mark complete history shallow, and
					// removing those boundaries can resend all of it.
					_, err := os.Stat(filepath.Join(mirror, "shallow"))
					require.ErrorIs(t, err, os.ErrNotExist, "complete mirror must stay complete")
				}
				_, restoredBytes := fetch(next, 0)
				t.Logf("restore full history=%d bytes", restoredBytes)
				require.Equal(t, "3", gitMirrorTestRun(t, mirror, "rev-list", "--count", next))
				require.Equal(t, "65536", gitMirrorTestRun(t, mirror, "cat-file", "-s", base+"^:history"))
				if !legacy {
					require.Zero(t, restoredBytes, "complete mirror already holds full history")
					packets, cachedBytes := fetch(next, 0)
					require.Empty(t, packets, "complete cached refs need no remote contact")
					require.Zero(t, cachedBytes)
				}
				// A bare repository logs no ref updates, and nothing here asks it to,
				// so a hold has no reflog to expire.
				require.NoDirExists(t, filepath.Join(mirror, "logs"))
			})
		}
	}
}

// A blobless mirror's settings are written in one go. Git reads the config
// they leave as it reads the one three "git config" commands leave.
func TestInitMirrorRepoConfigMatchesGitConfig(t *testing.T) {
	t.Parallel()
	for i, remote := range []string{
		"https://github.com/dagger/dagger",
		"git://example.test/dagger.git",
		"ssh://git@github.com/dagger/dagger.git",
		"git@github.com:dagger/dagger.git",
		`https://example.test/a"b\c d.git`,
	} {
		for _, blobless := range []bool{true, false} {
			t.Run(fmt.Sprintf("remote%d/blobless=%v", i, blobless), func(t *testing.T) {
				t.Parallel()
				want := t.TempDir()
				gitMirrorTestRun(t, want, "-c", "init.defaultBranch=main", "init", "--bare", "--quiet")
				gitMirrorTestRun(t, want, "remote", "add", "origin", remote)
				if blobless {
					gitMirrorTestRun(t, want, "config", "extensions.partialClone", "origin")
					gitMirrorTestRun(t, want, "config", "remote.origin.promisor", "true")
					gitMirrorTestRun(t, want, "config", "remote.origin.partialCloneFilter", "blob:none")
				}
				got := t.TempDir()
				require.NoError(t, initMirrorRepo(t.Context(), got, remote, blobless))
				list := func(dir string) string { return gitMirrorTestRun(t, dir, "config", "--list", "--local") }
				require.Equal(t, list(want), list(got))
				require.Equal(t, remote, gitMirrorTestRun(t, got, "remote", "get-url", "origin"))
			})
		}
	}
}

func TestGitMirrorFetchRetainsExistingCommits(t *testing.T) {
	source, base, _ := gitMirrorTestSource(t)
	for _, depth := range []int{0, 1} {
		t.Run(fmt.Sprint(depth), func(t *testing.T) {
			repo, git, mirror := gitMirrorTestRepo(t, source)
			// An existing mirror created before negotiation tips were retained.
			args := []string{"fetch", "--no-tags"}
			if depth > 0 {
				args = append(args, "--depth=1")
			}
			_, err := git.Run(context.Background(), append(args, "origin", base)...)
			require.NoError(t, err)
			require.Empty(t, gitMirrorTestRun(t, mirror, "for-each-ref", "--format=%(refname)"))
			packets, packBytes := gitMirrorTestTrace(t, git, func(git *gitutil.GitCLI) {
				gitMirrorTestFetch(t, repo, git, base, 0)
			})
			require.Equal(t, base, gitMirrorTestRun(t, mirror, "rev-parse", fetchedGitRef(base)))
			if depth == 0 {
				require.Empty(t, packets)
				require.Zero(t, packBytes)
			} else {
				require.Contains(t, packets, "fetch> have "+base)
				require.Less(t, packBytes, 128*1024)
			}
		})
	}
}

func TestGitMirrorFetchPrivateRefs(t *testing.T) {
	source, base, next := gitMirrorTestSource(t)
	repo, git, mirror := gitMirrorTestRepo(t, source)
	gitMirrorTestFetch(t, repo, git, base, 1)
	gitMirrorTestFetch(t, repo, git, next, 1)
	require.Equal(t, "1", gitMirrorTestRun(t, mirror, "rev-list", "--count", next), "successive shallow fetches must stay shallow")
	require.Empty(t, gitMirrorTestRun(t, mirror, "for-each-ref", "--format=%(refname)", "refs/heads", "refs/tags", "refs/remotes"))
	require.Equal(t, base, gitMirrorTestRun(t, mirror, "rev-parse", fetchedGitRef(base)))
	require.Equal(t, next, gitMirrorTestRun(t, mirror, "rev-parse", fetchedGitRef(next)))
	checkout := t.TempDir()
	checkoutGit := gitutil.NewEngineGitCLI(gitutil.WithWorkTree(checkout), gitutil.WithGitDir(filepath.Join(checkout, ".git")))
	require.NoError(t, doGitCheckout(context.Background(), checkoutGit, nil, "file://"+mirror, &gitutil.Ref{SHA: next}, 1, false))
	require.Empty(t, gitMirrorTestRun(t, checkout, "for-each-ref", "--format=%(refname)"), "private mirror refs and unrequested tags must not leak into checkout")
	require.Equal(t, "new", gitMirrorTestRun(t, checkout, "show", "HEAD:small"))
}

// A remote checkout borrows the locked mirror only for copyGitCheckout. Once
// that returns, nothing may depend on the mirror: no alternates, borrowed
// paths or further reads. Deleting it before finishing proves it, for the
// pack-objects copy (full history) and the fetch (depth-limited) alike.
func TestGitCheckoutIndependentAfterFetch(t *testing.T) {
	source, _, next := gitMirrorTestSource(t)
	for _, tc := range []struct {
		name    string
		refName string
		depth   int
		discard bool
		method  string
	}{
		{name: "branch full history", refName: "refs/heads/main", method: "pack"},
		{name: "detached full history", method: "pack"},
		{name: "detached shallow", depth: 1, method: "fetch"},
		{name: "discard git dir", depth: 1, discard: true, method: "fetch"},
		{name: "discard git dir full history", discard: true, method: "pack"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			repo, git, mirror := gitMirrorTestRepo(t, source)
			gitMirrorTestFetch(t, repo, git, next, 0)
			ref := &gitutil.Ref{SHA: next, Name: tc.refName}
			checkout := t.TempDir()
			checkoutGit := gitutil.NewEngineGitCLI(gitutil.WithWorkTree(checkout), gitutil.WithGitDir(filepath.Join(checkout, ".git")))
			tmpref, method, err := copyGitCheckout(ctx, checkoutGit, git, filepath.Join(checkout, ".git"), ref, tc.depth, nil)
			require.NoError(t, err)
			require.Equal(t, tc.method, method)

			require.NoError(t, os.RemoveAll(mirror))
			remotes := []GitRemote{{Name: "origin", URL: "https://example.com/repo", Implicit: true}}
			require.NoError(t, finishGitCheckout(ctx, checkoutGit, remotes, "https://example.com/repo", ref, tc.discard, tmpref, gitCheckoutFresh))
			contents, err := os.ReadFile(filepath.Join(checkout, "small"))
			require.NoError(t, err)
			require.Equal(t, "new", string(contents))
			if tc.discard {
				require.NoDirExists(t, filepath.Join(checkout, ".git"))
				return
			}
			require.NoFileExists(t, filepath.Join(checkout, ".git", "objects", "info", "alternates"))
			gitMirrorTestRun(t, checkout, "fsck", "--full")
			require.Equal(t, "https://example.com/repo", gitMirrorTestRun(t, checkout, "remote", "get-url", "origin"))
			require.Equal(t, next, gitMirrorTestRun(t, checkout, "rev-parse", "HEAD"))
			if tc.depth == 0 {
				require.Equal(t, "3", gitMirrorTestRun(t, checkout, "rev-list", "--count", "HEAD"))
			}
		})
	}
}

func TestGitMirrorFetchNamedFallback(t *testing.T) {
	source, base, _ := gitMirrorTestSource(t)
	for _, depth := range []int{0, 1} {
		t.Run(fmt.Sprint(depth), func(t *testing.T) {
			repo, git, mirror := gitMirrorTestRepo(t, source)
			rejections := 0
			git = git.New(gitutil.WithExec(func(_ context.Context, cmd *exec.Cmd) error {
				for _, arg := range cmd.Args {
					if arg == base+":"+fetchedGitRef(base) {
						rejections++
						return gitutil.ErrSHAFetchUnsupported
					}
				}
				return cmd.Run()
			}))
			// The branch moved to next after base was resolved. Only a full
			// fallback fetch can materialize the pinned base in this fixture.
			_, err := repo.fetchObjects(context.Background(), git, depth, false, []*RemoteGitRef{{Ref: &gitutil.Ref{Name: "refs/heads/main", SHA: base}}})
			require.Equal(t, 1, rejections)
			if depth == 0 {
				require.NoError(t, err)
				require.Equal(t, base, gitMirrorTestRun(t, mirror, "rev-parse", fetchedGitRef(base)))
				require.Equal(t, fetchedGitRef(base), gitMirrorTestRun(t, mirror, "for-each-ref", "--format=%(refname)", "refs/dagger.fetched"))
				require.Empty(t, gitMirrorTestRun(t, mirror, "for-each-ref", "--format=%(refname)", "refs/dagger.fetch", "refs/heads", "refs/tags"))
			} else {
				require.ErrorContains(t, err, "did not materialize expected sha")
				require.Empty(t, gitMirrorTestRun(t, mirror, "for-each-ref", "--format=%(refname)", "refs/dagger.fetched", "refs/dagger.fetch"), "failed fallback must not retain an incorrect tip")
			}
		})
	}
}

func TestGitCheckoutContentOnlyDepthWithSubmodule(t *testing.T) {
	ctx := context.Background()
	submodule := t.TempDir()
	gitBundleTestRun(t, submodule, "init", "--quiet", "--initial-branch=main")
	require.NoError(t, os.WriteFile(filepath.Join(submodule, "value"), []byte("pinned"), 0o644))
	gitBundleTestRun(t, submodule, "add", ".")
	gitBundleTestRun(t, submodule, "commit", "-m", "pinned submodule")
	pinned := gitBundleTestRun(t, submodule, "rev-parse", "HEAD")
	require.NoError(t, os.WriteFile(filepath.Join(submodule, "value"), []byte("later"), 0o644))
	gitBundleTestRun(t, submodule, "commit", "-am", "later submodule")
	source := t.TempDir()
	gitBundleTestRun(t, source, "init", "--quiet", "--initial-branch=main")
	gitBundleTestRun(t, source, "-c", "protocol.file.allow=always", "submodule", "add", "file://"+submodule, "module")
	gitBundleTestRun(t, filepath.Join(source, "module"), "checkout", pinned)
	gitBundleTestRun(t, source, "add", ".")
	gitBundleTestRun(t, source, "commit", "-m", "submodule at older commit")
	gitBundleTestRun(t, source, "commit", "--allow-empty", "-m", "later parent")
	head := gitBundleTestRun(t, source, "rev-parse", "HEAD")
	for _, depth := range []int{0, 1} {
		t.Run(fmt.Sprint(depth), func(t *testing.T) {
			root := t.TempDir()
			git := gitutil.NewEngineGitCLI(gitutil.WithDir(root), gitutil.WithWorkTree(root),
				gitutil.WithGitDir(filepath.Join(root, ".git")),
				// Only this private test fixture allows local submodule URLs.
				gitutil.WithArgs("-c", "protocol.file.allow=always"))
			require.NoError(t, doGitCheckout(ctx, git, nil, "file://"+source, &gitutil.Ref{SHA: head}, depth, true))
			data, err := os.ReadFile(filepath.Join(root, "module", "value"))
			require.NoError(t, err)
			require.Equal(t, "pinned", string(data), "parent depth does not change the gitlink checkout")
			_, err = os.Stat(filepath.Join(root, ".git"))
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}

func TestRemoteFromCacheResultAcceptsStringPayload(t *testing.T) {
	payloadRemote := &gitutil.Remote{
		Refs: []*gitutil.Ref{
			{Name: "refs/heads/main", SHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		},
		Symrefs: map[string]string{
			"HEAD": "refs/heads/main",
		},
	}
	payload, err := json.Marshal(payloadRemote)
	require.NoError(t, err)

	remote, err := remoteFromCacheResult(string(payload))
	require.NoError(t, err)
	require.Len(t, remote.Refs, 1)
	require.Equal(t, payloadRemote.Refs[0].Name, remote.Refs[0].Name)
	require.Equal(t, payloadRemote.Refs[0].SHA, remote.Refs[0].SHA)
	require.Equal(t, payloadRemote.Symrefs["HEAD"], remote.Symrefs["HEAD"])
}

func TestRemoteFromCacheResultRejectsInvalidPayload(t *testing.T) {
	_, err := remoteFromCacheResult("{not-json")
	require.ErrorContains(t, err, "decode cached remote")
}

func TestRemoteMetadataCacheKeyIsolation(t *testing.T) {
	ctx := context.Background()

	cacheIface, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)

	remotePayload := `{"refs":[]}`
	_, err = cacheIface.GetOrInitArbitrary(ctx, "git-remote-test-session", "git-remote-test-dedicated-key", dagql.ArbitraryValueFunc(remotePayload))
	require.NoError(t, err)

	gitInitCalls := 0
	gitPayload := `{"refs":[{"name":"refs/heads/main","sha":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}]}`
	res, err := cacheIface.GetOrInitArbitrary(ctx, "git-remote-test-session", "git-current-call-key", func(context.Context) (any, error) {
		gitInitCalls++
		return gitPayload, nil
	})
	require.NoError(t, err)
	require.Equal(t, 1, gitInitCalls, "unrelated call key should not be aliased to remote metadata payload")
	require.Equal(t, gitPayload, res.Value())
}

// Known hosts are the caller's string, so no value of theirs may read as the
// credential that follows them.
func TestRemoteGitAccessKeyKeepsFieldsApart(t *testing.T) {
	key := func(knownHosts, username string) []string {
		repo := &RemoteGitRepository{
			URL:           &gitutil.GitURL{Scheme: "https", Host: "example.com", Path: "/repo"},
			SSHKnownHosts: knownHosts,
			AuthUsername:  username,
		}
		key, err := repo.accessKey(t.Context())
		require.NoError(t, err)
		return key
	}
	require.NotEqual(t, key("hosts\x00username:alice", ""), key("hosts", "alice"))
}

func TestPrimePublicRemoteScope(t *testing.T) {
	secret, err := dagql.NewResultForCall(&Secret{Handle: "private-token"}, &dagql.ResultCall{})
	require.NoError(t, err)
	socket, err := dagql.NewResultForCall(&Socket{Handle: "private-socket"}, &dagql.ResultCall{})
	require.NoError(t, err)
	for name, change := range map[string]func(*RemoteGitRepository){
		"anonymous": func(*RemoteGitRepository) {},
		"username":  func(r *RemoteGitRepository) { r.AuthUsername = "user" },
		"token":     func(r *RemoteGitRepository) { r.AuthToken = dagql.ObjectResult[*Secret]{Result: secret} },
		"header":    func(r *RemoteGitRepository) { r.AuthHeader = dagql.ObjectResult[*Secret]{Result: secret} },
		"socket":    func(r *RemoteGitRepository) { r.SSHAuthSocket = dagql.ObjectResult[*Socket]{Result: socket} },
		"userinfo":  func(r *RemoteGitRepository) { r.URL.User = url.UserPassword("user", "password") },
		"service":   func(r *RemoteGitRepository) { r.Services = ServiceBindings{{Hostname: "git"}} },
		"ssh":       func(r *RemoteGitRepository) { r.URL.Scheme = "ssh" },
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			cache, err := dagql.NewCache(ctx, "", nil, nil)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, cache.Close(context.Background())) })
			ctx = engine.ContextWithClientMetadata(dagql.ContextWithCache(ctx, cache), &engine.ClientMetadata{ClientID: "cli", SessionID: "first"})
			repo := &RemoteGitRepository{URL: &gitutil.GitURL{Scheme: "https", Host: "example.com", Path: "/repo"}}
			change(repo)
			metadata := &gitutil.Remote{Refs: []*gitutil.Ref{{Name: "HEAD", SHA: strings.Repeat("a", 40)}}}
			require.NoError(t, repo.PrimePublicRemote(ctx, metadata))
			key, err := repo.remoteCacheKey(ctx)
			require.NoError(t, err)
			initialized := false
			res, err := cache.GetOrInitArbitrary(ctx, "first", key, func(context.Context) (any, error) { initialized = true; return "existing", nil })
			require.NoError(t, err)
			require.Equal(t, name != "anonymous", initialized, "only anonymous HTTP metadata may be primed")
			if name == "anonymous" {
				got, err := remoteFromCacheResult(res.Value())
				require.NoError(t, err)
				require.Equal(t, metadata, got)
				metadata.Refs[0].SHA = strings.Repeat("b", 40)
				require.NoError(t, repo.PrimePublicRemote(ctx, metadata))
				got, err = repo.Remote(ctx)
				require.NoError(t, err)
				require.Equal(t, strings.Repeat("a", 40), got.Refs[0].SHA, "first session view wins; input mutation cannot affect it")
				ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{ClientID: "cli", SessionID: "second"})
				require.NoError(t, repo.PrimePublicRemote(ctx, metadata))
				got, err = repo.Remote(ctx)
				require.NoError(t, err)
				require.Equal(t, strings.Repeat("b", 40), got.Refs[0].SHA, "new session sees new refs")
			} else {
				require.Equal(t, "existing", res.Value())
			}
		})
	}
}

func TestCachedGitRemoteLiveRefresh(t *testing.T) {
	ctx := t.Context()
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.Close(context.Background())) })
	ctx = engine.ContextWithClientMetadata(dagql.ContextWithCache(ctx, cache), &engine.ClientMetadata{ClientID: "cli", SessionID: "session"})

	const key = "git-remote-live-refresh"
	head := strings.Repeat("a", 40)
	lists := 0
	list := func(context.Context) (*gitutil.Remote, error) { //nolint:unparam // signature fixed by cachedGitRemote
		lists++
		return &gitutil.Remote{Refs: []*gitutil.Ref{{Name: "refs/heads/main", SHA: head}}}, nil
	}
	get := func(ctx context.Context) string {
		t.Helper()
		remote, _, err := cachedGitRemote(ctx, cache, "session", key, list)
		require.NoError(t, err)
		require.Len(t, remote.Refs, 1)
		return remote.Refs[0].SHA
	}

	require.Equal(t, head, get(ctx))
	require.Equal(t, 1, lists)

	// The remote moves: ordinary lookups keep the session's listing.
	old := head
	head = strings.Repeat("b", 40)
	require.Equal(t, old, get(ctx))
	require.Equal(t, 1, lists)

	// A live lookup lists again, once, however many times it reads.
	live := ContextWithLiveGitRemote(ctx)
	require.Same(t, liveGitRemoteFromContext(live), liveGitRemoteFromContext(ContextWithLiveGitRemote(live)),
		"nested live lookups share one refresh")
	require.Equal(t, head, get(live))
	require.Equal(t, head, get(live))
	require.Equal(t, 2, lists)

	// The refreshed listing replaced the session's: ordinary lookups see it.
	require.Equal(t, head, get(ctx))
	require.Equal(t, 2, lists)

	// Each live lookup lists again.
	head = strings.Repeat("c", 40)
	require.Equal(t, head, get(ContextWithLiveGitRemote(ctx)))
	require.Equal(t, 3, lists)

	// A live lookup whose own read populated the listing does not list twice.
	freshKey := key + "-fresh"
	live = ContextWithLiveGitRemote(ctx)
	for range 2 {
		remote, _, err := cachedGitRemote(live, cache, "session", freshKey, list)
		require.NoError(t, err)
		require.Equal(t, head, remote.Refs[0].SHA)
	}
	require.Equal(t, 4, lists)
}

func TestNamedFetchRefSpecs(t *testing.T) {
	commitSHA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	refs := []*RemoteGitRef{
		{
			Ref: &gitutil.Ref{
				Name: "refs/heads/main",
				SHA:  commitSHA,
			},
		},
		{
			Ref: &gitutil.Ref{
				Name: "refs/tags/v1.0.0",
				SHA:  "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			},
		},
		{
			Ref: &gitutil.Ref{
				SHA: "cccccccccccccccccccccccccccccccccccccccc",
			},
		},
		{
			Ref: &gitutil.Ref{
				Name: commitSHA,
				SHA:  commitSHA,
			},
		},
		nil,
	}

	specs := namedFetchRefSpecs(refs)
	require.Len(t, specs, 2, "only named, non-commit refs should generate fallback specs")
	require.Equal(t, namedFetchRefSpecs(refs), specs, "fallback specs should be deterministic")

	for _, spec := range specs {
		src, dst, ok := strings.Cut(spec, ":")
		require.True(t, ok)
		require.NotEmpty(t, src)
		require.True(t, strings.HasPrefix(dst, "refs/dagger.fetch/"))
		require.NotContains(t, dst, ":", "fallback destination ref should be a valid git ref component")
	}
}

func TestNamedFetchRefSpecsChangesWithPinnedSHA(t *testing.T) {
	base := []*RemoteGitRef{
		{
			Ref: &gitutil.Ref{
				Name: "refs/heads/main",
				SHA:  "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			},
		},
	}
	updated := []*RemoteGitRef{
		{
			Ref: &gitutil.Ref{
				Name: "refs/heads/main",
				SHA:  "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			},
		},
	}

	baseSpecs := namedFetchRefSpecs(base)
	updatedSpecs := namedFetchRefSpecs(updated)
	require.Len(t, baseSpecs, 1)
	require.Len(t, updatedSpecs, 1)
	require.NotEqual(t, baseSpecs[0], updatedSpecs[0], "fallback destination should track pinned ref+sha pair")
}

// Remote Git commands must keep maintenance inside the caller's mirror lock.
func TestRemoteGitMaintenanceFinishesBeforeFetchReturns(t *testing.T) {
	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	root := t.TempDir()
	origin := filepath.Join(root, "origin")
	mirror := filepath.Join(root, "mirror")
	setupGit := gitutil.NewEngineGitCLI(gitutil.WithConfig(map[string]string{
		"user.name": "Test", "user.email": "test@example.invalid",
		"maintenance.auto": "false",
	}))
	gitRun := func(cli *gitutil.GitCLI, args ...string) string {
		t.Helper()
		out, err := cli.Run(ctx, args...)
		require.NoError(t, err, "%v", args)
		return strings.TrimSpace(string(out))
	}
	gitRun(setupGit, "init", "--quiet", "--initial-branch=main", origin)
	originGit := setupGit.New(gitutil.WithDir(origin))
	var commits []string
	for _, value := range []string{"first", "second", "third"} {
		require.NoError(t, os.WriteFile(filepath.Join(origin, "value"), []byte(value), 0600))
		gitRun(originGit, "add", "value")
		gitRun(originGit, "commit", "--quiet", "-m", value)
		commits = append(commits, gitRun(originGit, "rev-parse", "HEAD"))
	}
	gitRun(setupGit, "init", "--bare", "--quiet", mirror)
	mirrorGit := setupGit.New(gitutil.WithGitDir(mirror))
	gitRun(mirrorGit, "remote", "add", "origin", "file://"+origin)
	// Small real packs make automatic maintenance eligible without a large repo.
	gitRun(mirrorGit, "config", "fetch.unpackLimit", "1")
	gitRun(mirrorGit, "config", "gc.autoPackLimit", "1")
	// New Git versions use geometric repacking instead of the gc task.
	gitRun(mirrorGit, "config", "maintenance.geometric-repack.auto", "-1")
	gitRun(mirrorGit, "fetch", "--depth=1", "origin", commits[0])
	gitRun(mirrorGit, "update-ref", "refs/heads/keep", commits[0])

	bin := filepath.Join(root, "bin")
	require.NoError(t, os.Mkdir(bin, 0700))
	ready := filepath.Join(root, "repack-ready")
	release := filepath.Join(root, "repack-release")
	// Only pause the real maintenance child; every command still executes Git.
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = repack ]; then
 touch %q
 attempts=0
 while [ ! -e %q ]; do
  # An early test failure can remove the fixture before release is observed.
  if [ ! -d %q ] || [ "$attempts" -ge 500 ]; then
   echo "repack release was not observed" >&2
   exit 1
  fi
  attempts=$((attempts + 1))
  sleep .01
 done
fi
exec %q "$@"
`, ready, release, root, realGit)
	require.NoError(t, os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0700))
	t.Cleanup(func() { require.NoError(t, os.WriteFile(release, nil, 0600)) })
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{SessionID: t.Name()})
	ctx = ContextWithQuery(ctx, &Query{Server: &remoteGitMaintenanceServer{}})
	remoteGit, cleanup, err := new(RemoteGitRepository).setup(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cleanup()) })
	remoteGit = remoteGit.New(gitutil.WithGitDir(mirror), gitutil.WithExec(func(ctx context.Context, cmd *exec.Cmd) error {
		// Local file transport needs no mount namespace or network override.
		cmd.Env = append(cmd.Env, "GIT_EXEC_PATH="+bin)
		return runProcessGroup(ctx, cmd)
	}))
	fetch := func(sha string) error {
		_, err := remoteGit.Run(ctx, "fetch", "--progress", "--no-tags", "--update-head-ok", "--force", "--depth=1", "origin", sha)
		return err
	}
	done := make(chan error, 1)
	go func() { done <- fetch(commits[1]) }()
	require.Eventually(t, func() bool {
		_, err := os.Stat(ready)
		return err == nil
	}, 5*time.Second, 10*time.Millisecond, "automatic repack did not start")
	select {
	case err := <-done:
		t.Fatalf("fetch returned before its maintenance finished: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	require.NoError(t, os.WriteFile(release, nil, 0600))
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("fetch did not finish after releasing maintenance")
	}
	require.NoError(t, fetch(commits[2]))
	require.Equal(t, "third", gitRun(remoteGit, "show", commits[2]+":value"))
}

type remoteGitMaintenanceServer struct{ *mockServer }

func (*remoteGitMaintenanceServer) DNS() *oci.DNSConfig { return &oci.DNSConfig{} }

func TestGitMirrorFetchSHARefusals(t *testing.T) {
	source, base, _ := gitMirrorTestSource(t)
	// advertised by no ref, unlike base, which a tag points at
	history := gitMirrorTestRun(t, source, "rev-parse", base+"~")
	missing := "0123456789abcdef0123456789abcdef01234567"
	fetch := func(t *testing.T, protocol string, ref *gitutil.Ref) (bool, error) {
		repo, git, _ := gitMirrorTestRepo(t, source)
		git = git.New(gitutil.WithArgs("-c", "protocol.version="+protocol))
		return repo.fetchObjects(context.Background(), git, 0, false, []*RemoteGitRef{{Ref: ref}})
	}

	t.Run("missing commit", func(t *testing.T) {
		for _, protocol := range []string{"0", "2"} {
			t.Run("v"+protocol, func(t *testing.T) {
				if protocol == "0" {
					// v0 servers refuse unadvertised objects unless configured to serve them
					gitMirrorTestRun(t, source, "config", "uploadpack.allowReachableSHA1InWant", "true")
					defer gitMirrorTestRun(t, source, "config", "--unset", "uploadpack.allowReachableSHA1InWant")
				}
				_, err := fetch(t, protocol, &gitutil.Ref{SHA: missing})
				require.ErrorIs(t, err, gitutil.ErrCommitNotFound)
				require.NotErrorIs(t, err, gitutil.ErrSHAFetchUnsupported)
				require.ErrorContains(t, err, missing)
			})
		}
	})

	t.Run("remote serves no unadvertised object", func(t *testing.T) {
		_, err := fetch(t, "0", &gitutil.Ref{SHA: history})
		require.ErrorIs(t, err, gitutil.ErrSHAFetchUnsupported)
		require.NotErrorIs(t, err, gitutil.ErrCommitNotFound)
	})

	t.Run("remote serves only advertised tips", func(t *testing.T) {
		// the server replies as for a missing commit, so the named ref is retried
		gitMirrorTestRun(t, source, "config", "uploadpack.allowTipSHA1InWant", "true")
		defer gitMirrorTestRun(t, source, "config", "--unset", "uploadpack.allowTipSHA1InWant")
		retried, err := fetch(t, "0", &gitutil.Ref{Name: "refs/heads/main", SHA: history})
		require.NoError(t, err)
		require.True(t, retried)
	})
}
