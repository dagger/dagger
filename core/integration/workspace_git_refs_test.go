package core

import (
	"context"
	"crypto/rand"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/dagger/internal/testutil"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

// hostCheckout is a Git checkout on the test's host.
type hostCheckout struct {
	dir string
	git func(args ...string) string
}

func newHostCheckout(ctx context.Context, t *testctx.T) hostCheckout {
	t.Helper()
	dir, home := t.TempDir(), t.TempDir()
	checkout := hostCheckout{dir: dir, git: func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_NOSYSTEM=1", "HOME="+home,
			"GIT_AUTHOR_NAME=Dagger Tests", "GIT_AUTHOR_EMAIL=dagger@example.com",
			"GIT_COMMITTER_NAME=Dagger Tests", "GIT_COMMITTER_EMAIL=dagger@example.com")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		return strings.TrimSpace(string(out))
	}}
	checkout.git("init", "-q", "-b", "main")
	return checkout
}

func (checkout hostCheckout) write(t *testctx.T, name, contents string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(checkout.dir, name), []byte(contents), 0o644))
}

// commit commits a file, and returns the commit.
func (checkout hostCheckout) commit(t *testctx.T, name, contents string) string {
	t.Helper()
	checkout.write(t, name, contents)
	checkout.git("add", name)
	checkout.git("commit", "-qm", name)
	return checkout.git("rev-parse", "HEAD")
}

// hostCheckoutQuery runs query in a session of its own in the checkout, and
// returns its answer and the names of the spans of the session.
func hostCheckoutQuery[R any](ctx context.Context, t *testctx.T, checkout hostCheckout, query string) (R, []string) {
	t.Helper()
	sink := newAgentTraceSink(t)
	c := connect(ctx, t, append(sink.clientOpts(), dagger.WithWorkdir(checkout.dir), dagger.WithLogOutput(io.Discard))...)
	got, err := testutil.QueryWithClient[R](c, t, query, nil)
	require.NoError(t, err)
	require.NoError(t, c.Close())
	var spans []string
	traces, _ := sink.capture()
	for _, request := range traces {
		for _, resource := range request.ResourceSpans {
			for _, scope := range resource.ScopeSpans {
				for _, span := range scope.Spans {
					spans = append(spans, span.Name)
				}
			}
		}
	}
	return *got, spans
}

// workingTreeSpans are the spans of reading a host checkout's working tree: the
// client's uncommitted changes, and the checkout they are applied to.
var workingTreeSpans = []string{
	"pack host git uncommitted changes",
	"materialize copy-on-write git checkout",
	"materialize local git checkout",
}

// TestWorkspaceGitHeadLeavesWorkingTree checks that what the refs and HEAD commit
// of a host checkout answer is read without a pack of its history, and that the
// history is read without its working tree. The checkout lists every branch and
// tag it has.
func (WorkspaceSuite) TestWorkspaceGitHeadLeavesWorkingTree(ctx context.Context, t *testctx.T) {
	checkout := newHostCheckout(ctx, t)
	checkout.commit(t, "a.txt", rand.Text())
	checkout.git("tag", "v1.0.0")
	head := checkout.commit(t, "b.txt", "b")
	checkout.git("tag", "-a", "-m", "two", "v2.0.0")
	checkout.git("checkout", "-q", "-b", "other")
	checkout.commit(t, "c.txt", "c")
	checkout.git("tag", "v3.0.0")
	checkout.git("checkout", "-q", "main")
	checkout.write(t, "a.txt", "edited")

	type ref struct{ Name string }
	type refs struct {
		CurrentWorkspace struct {
			Git struct {
				Head struct {
					Name, CommitSha string
					TargetCommit    struct {
						Sha, ShortSha, MessageHeadline string
						ReleaseTag                     ref
					}
					AsRepository struct {
						Branches, Tags []string
						Latest         ref
						Branch         struct{ CommitSha string }
					}
				}
			}
		}
	}
	const query = `{ currentWorkspace { git { head {
		name commitSha
		targetCommit { sha shortSha messageHeadline releaseTag { name } }
		asRepository { branches tags latest { name } branch(name: "other") { commitSha } }
	} } } }`
	got, spans := hostCheckoutQuery[refs](ctx, t, checkout, query)
	live := got.CurrentWorkspace.Git.Head
	require.Equal(t, "refs/heads/main", live.Name)
	require.Equal(t, head, live.CommitSha)
	require.Equal(t, head, live.TargetCommit.Sha)
	require.Equal(t, head[:7], live.TargetCommit.ShortSha)
	require.Equal(t, "b.txt", live.TargetCommit.MessageHeadline)
	require.Equal(t, "refs/tags/v2.0.0", live.TargetCommit.ReleaseTag.Name)
	require.Equal(t, []string{"main", "other"}, live.AsRepository.Branches)
	require.Equal(t, []string{"v1.0.0", "v2.0.0", "v3.0.0"}, live.AsRepository.Tags)
	require.Equal(t, "refs/tags/v3.0.0", live.AsRepository.Latest.Name)
	require.Equal(t, checkout.git("rev-parse", "other"), live.AsRepository.Branch.CommitSha)
	require.Contains(t, spans, "read host git checkout metadata")
	for _, name := range append([]string{"pack host git checkout"}, workingTreeSpans...) {
		require.NotContains(t, spans, name)
	}

	// The same spans show the pack, once a read needs the history.
	type ancestor struct {
		CurrentWorkspace struct {
			Git struct {
				Head struct {
					TargetCommit struct{ AncestorReleaseTag ref }
				}
			}
		}
	}
	tagged, spans := hostCheckoutQuery[ancestor](ctx, t, checkout, `{ currentWorkspace { git { head { targetCommit { ancestorReleaseTag { name } } } } } }`)
	require.Equal(t, "refs/tags/v2.0.0", tagged.CurrentWorkspace.Git.Head.TargetCommit.AncestorReleaseTag.Name)
	require.Contains(t, spans, "pack host git checkout")
	for _, name := range workingTreeSpans {
		require.NotContains(t, spans, name)
	}

	// And the working tree, once a read needs what is uncommitted.
	type uncommitted struct {
		CurrentWorkspace struct {
			Git struct {
				Head struct {
					AsRepository struct {
						Uncommitted struct{ ModifiedPaths []string }
					}
				}
			}
		}
	}
	dirty, spans := hostCheckoutQuery[uncommitted](ctx, t, checkout, `{ currentWorkspace { git { head { asRepository { uncommitted { modifiedPaths } } } } } }`)
	require.Equal(t, []string{"a.txt"}, dirty.CurrentWorkspace.Git.Head.AsRepository.Uncommitted.ModifiedPaths)
	require.Contains(t, spans, "pack host git uncommitted changes")
	require.Contains(t, spans, "materialize copy-on-write git checkout")
}

// TestWorkspaceGitHeadDescribedOnce checks that a session asks for a host
// checkout's refs only when they aren't those that an earlier session read.
func (WorkspaceSuite) TestWorkspaceGitHeadDescribedOnce(ctx context.Context, t *testctx.T) {
	checkout := newHostCheckout(ctx, t)
	first := checkout.commit(t, "a.txt", rand.Text())
	read := func() (string, bool) {
		t.Helper()
		got, spans := hostCheckoutQuery[struct {
			CurrentWorkspace struct {
				Git struct{ Head struct{ CommitSha string } }
			}
		}](ctx, t, checkout, `{ currentWorkspace { git { head { commitSha } } } }`)
		return got.CurrentWorkspace.Git.Head.CommitSha, slices.Contains(spans, "read host git checkout metadata")
	}

	head, described := read()
	require.Equal(t, first, head)
	require.True(t, described)

	checkout.write(t, "a.txt", "edited")
	head, described = read()
	require.Equal(t, first, head)
	require.False(t, described, "an edit moves none of the checkout's refs")

	second := checkout.commit(t, "a.txt", "committed")
	head, described = read()
	require.Equal(t, second, head)
	require.True(t, described)
}

// TestWorkspaceGitHeadUncommittedPerSession checks that a ref or commit of a host
// checkout never leads to what another session found uncommitted there, by any
// way from it to its repository.
func (WorkspaceSuite) TestWorkspaceGitHeadUncommittedPerSession(ctx context.Context, t *testctx.T) {
	checkout := newHostCheckout(ctx, t)
	for _, name := range []string{"a.txt", "b.txt"} {
		checkout.commit(t, name, rand.Text())
	}
	checkout.git("tag", "v1.0.0")

	type repository struct {
		AsRepository struct {
			Uncommitted struct{ ModifiedPaths []string }
		}
	}
	for _, edited := range []string{"a.txt", "b.txt"} {
		checkout.git("checkout", "-q", "--", ".")
		checkout.write(t, edited, "edited")
		got, _ := hostCheckoutQuery[struct {
			CurrentWorkspace struct {
				Git struct {
					Head struct {
						repository
						TargetCommit struct{ ReleaseTag repository }
					}
				}
			}
		}](ctx, t, checkout, `{ currentWorkspace { git { head {
			asRepository { uncommitted { modifiedPaths } }
			targetCommit { releaseTag { asRepository { uncommitted { modifiedPaths } } } }
		} } } }`)
		head := got.CurrentWorkspace.Git.Head
		require.Equal(t, []string{edited}, head.AsRepository.Uncommitted.ModifiedPaths)
		require.Equal(t, []string{edited}, head.TargetCommit.ReleaseTag.AsRepository.Uncommitted.ModifiedPaths)
	}
}

// TestWorkspaceGitHeadAsArgument checks what a function given the repository of a
// host checkout's HEAD is reused for: another read of HEAD in the session, and
// never another session, which may have other uncommitted changes. The call is
// answered without the function, so what the function reads can't tell them apart.
func (WorkspaceSuite) TestWorkspaceGitHeadAsArgument(ctx context.Context, t *testctx.T) {
	checkout := newHostCheckout(ctx, t)
	module := filepath.Join(checkout.dir, "lister")
	copyTestdataFixture(ctx, t, module, "modules", "go", "workspace-identity-lister")
	checkout.git("add", "lister")
	checkout.commit(t, "note.txt", rand.Text())

	var tokens []string
	for _, edit := range []string{"first", "second"} {
		checkout.write(t, "note.txt", edit)
		func() {
			c := connect(ctx, t, dagger.WithWorkdir(checkout.dir))
			defer func() { require.NoError(t, c.Close()) }()
			require.NoError(t, core.NewQuery(c).ModuleSource(module).AsModule().Serve(ctx))

			// Two operations read the current workspace twice.
			for range 2 {
				repo, err := testutil.QueryWithClient[struct {
					CurrentWorkspace struct {
						Git struct {
							Head struct{ AsRepository struct{ ID string } }
						}
					}
				}](c, t, `{ currentWorkspace { git { head { asRepository { id } } } } }`, nil)
				require.NoError(t, err)
				got, err := testutil.QueryWithClient[struct {
					Lister struct{ OfRepository, UncommittedFile string }
				}](c, t, `query($repo: ID!) { lister { ofRepository(repo: $repo) uncommittedFile(repo: $repo, path: "note.txt") } }`,
					&testutil.QueryOptions{Variables: map[string]any{"repo": repo.CurrentWorkspace.Git.Head.AsRepository.ID}})
				require.NoError(t, err)
				require.Equal(t, edit, got.Lister.UncommittedFile)
				tokens = append(tokens, got.Lister.OfRepository)
			}
		}()
	}
	require.Equal(t, tokens[0], tokens[1], "a second read of HEAD in the session is the same repository")
	require.Equal(t, tokens[2], tokens[3], "a second read of HEAD in the session is the same repository")
	require.NotEqual(t, tokens[0], tokens[2], "another session has uncommitted changes of its own")
}

// TestWorkspaceGitHeadMovedCheckout checks that changes read after the host
// commits are never taken for changes to the commit that was HEAD before.
func (WorkspaceSuite) TestWorkspaceGitHeadMovedCheckout(ctx context.Context, t *testctx.T) {
	checkout := newHostCheckout(ctx, t)
	checkout.commit(t, "a.txt", rand.Text())
	first := checkout.commit(t, "b.txt", rand.Text())

	c := connect(ctx, t, dagger.WithWorkdir(checkout.dir))
	type head struct {
		CurrentWorkspace struct {
			Git struct{ Head struct{ CommitSha string } }
		}
	}
	got, err := testutil.QueryWithClient[head](c, t, `{ currentWorkspace { git { head { commitSha } } } }`, nil)
	require.NoError(t, err)
	require.Equal(t, first, got.CurrentWorkspace.Git.Head.CommitSha)

	// Applied to the first commit, the change to a.txt alone would leave the
	// second commit's b.txt out.
	second := checkout.commit(t, "b.txt", "second")
	checkout.write(t, "a.txt", "edited")

	got, err = testutil.QueryWithClient[head](c, t, `{ currentWorkspace { git { head { commitSha } } } }`, nil)
	require.NoError(t, err)
	require.Equal(t, first, got.CurrentWorkspace.Git.Head.CommitSha, "a session keeps the HEAD it read")

	for _, selection := range []string{
		`asRepository { uncommitted { modifiedPaths } }`,
		`asRepository { asWorkspace { file(path: "b.txt") { contents } } }`,
	} {
		_, err = testutil.QueryWithClient[map[string]any](c, t, `{ currentWorkspace { git { head { `+selection+` } } } }`, nil)
		require.ErrorContains(t, err, "moved from commit "+first+" to "+second, selection)
	}

	// Alone, the changes are those to the commit the host is at now.
	changes, err := testutil.QueryWithClient[struct {
		CurrentWorkspace struct {
			Git struct {
				Uncommitted struct{ ModifiedPaths []string }
			}
		}
	}](c, t, `{ currentWorkspace { git { uncommitted { modifiedPaths } } } }`, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"a.txt"}, changes.CurrentWorkspace.Git.Uncommitted.ModifiedPaths)
}

// TestWorkspaceGitHeadObjectsOfMovedCheckout checks what a session reads of a
// host checkout's objects when it first needs them after the host has moved on:
// those of the HEAD that it read before, with nothing that came later beside
// them, for as long as the host's repository has them.
func (WorkspaceSuite) TestWorkspaceGitHeadObjectsOfMovedCheckout(ctx context.Context, t *testctx.T) {
	for _, test := range []struct {
		name string
		move [][]string
		lost bool
	}{
		{name: "commit", move: [][]string{{"commit", "-qam", "later"}}},
		{name: "amend", move: [][]string{{"commit", "-qa", "--amend", "-m", "later"}}},
		{name: "prune", lost: true, move: [][]string{
			{"commit", "-qa", "--amend", "-m", "later"},
			{"reflog", "expire", "--expire=now", "--all"},
			{"gc", "-q", "--prune=now"},
		}},
	} {
		t.Run(test.name, func(ctx context.Context, t *testctx.T) {
			checkout := newHostCheckout(ctx, t)
			checkout.commit(t, "a.txt", rand.Text())
			earlier := rand.Text()
			head := checkout.commit(t, "b.txt", earlier)

			c := connect(ctx, t, dagger.WithWorkdir(checkout.dir))
			read, err := testutil.QueryWithClient[struct {
				CurrentWorkspace struct {
					Git struct{ Head struct{ CommitSha string } }
				}
			}](c, t, `{ currentWorkspace { git { head { commitSha } } } }`, nil)
			require.NoError(t, err)
			require.Equal(t, head, read.CurrentWorkspace.Git.Head.CommitSha)

			checkout.write(t, "b.txt", "later")
			for _, args := range test.move {
				checkout.git(args...)
			}
			later := checkout.git("rev-parse", "HEAD")

			got, err := testutil.QueryWithClient[struct {
				CurrentWorkspace struct {
					Git struct {
						Head struct {
							CommitSha string
							Tree      struct{ File struct{ Contents string } }
						}
					}
				}
			}](c, t, `{ currentWorkspace { git { head { commitSha tree { file(path: "b.txt") { contents } } } } } }`, nil)
			if test.lost {
				require.ErrorContains(t, err, "moved from commit "+head)
				return
			}
			require.NoError(t, err)
			require.Equal(t, head, got.CurrentWorkspace.Git.Head.CommitSha)
			require.Equal(t, earlier, got.CurrentWorkspace.Git.Head.Tree.File.Contents)

			_, err = testutil.QueryWithClient[map[string]any](c, t,
				`{ currentWorkspace { git { head { asRepository { commit(id: "`+later[:12]+`") { sha } } } } } }`, nil)
			require.ErrorContains(t, err, "no commit matches short SHA")
		})
	}
}

// TestWorkspaceGitHeadCheckoutsShared checks that a tree of a host checkout's
// commit is made once, whatever is uncommitted in the checkout.
func (WorkspaceSuite) TestWorkspaceGitHeadCheckoutsShared(ctx context.Context, t *testctx.T) {
	checkout := newHostCheckout(ctx, t)
	committed := rand.Text()
	checkout.commit(t, "a.txt", committed)

	type file struct{ File struct{ Contents string } }
	for i, edit := range []string{"", "first", "second"} {
		if edit != "" {
			checkout.write(t, "a.txt", edit)
		}
		got, spans := hostCheckoutQuery[struct {
			CurrentWorkspace struct {
				Git struct {
					Head struct {
						Tree         file
						TargetCommit struct{ Tree file }
					}
				}
			}
		}](ctx, t, checkout, `{ currentWorkspace { git { head {
			tree(depth: 0) { file(path: "a.txt") { contents } }
			targetCommit { tree(depth: 0) { file(path: "a.txt") { contents } } }
		} } } }`)
		head := got.CurrentWorkspace.Git.Head
		require.Equal(t, committed, head.Tree.File.Contents)
		require.Equal(t, committed, head.TargetCommit.Tree.File.Contents)
		made := slices.Contains(spans, "materialize copy-on-write git checkout")
		require.Equal(t, i == 0, made, "checkouts made in session %d", i)
		require.NotContains(t, spans, "pack host git uncommitted changes")
	}
}

// TestWorkspaceGitHeadReleaseTagOfRemote checks that a release tag which only the
// checkout's remote has can be read as any other ref of the checkout.
func (WorkspaceSuite) TestWorkspaceGitHeadReleaseTagOfRemote(ctx context.Context, t *testctx.T) {
	checkout := newHostCheckout(ctx, t)
	c := connect(ctx, t, dagger.WithWorkdir(checkout.dir))
	hostname := "git-live-release-tag-" + strings.ToLower(rand.Text()[:8])
	serveGitDaemon(ctx, t, c, hostname, taggedRepoScript("v1.0.0", "v2.0.0"))
	checkout.git("remote", "add", "origin", "git://"+hostname+"/repo.git")
	// The checkout is a clone from before v2.0.0. Its Git can't reach the
	// remote, whose name is one of the session's.
	bundle := filepath.Join(t.TempDir(), "repo.bundle")
	_, err := core.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		WithExec([]string{"git", "clone", "--bare", "git://" + hostname + "/repo.git", "/repo.git"}).
		WithExec([]string{"git", "-C", "/repo.git", "bundle", "create", "/repo.bundle", "main", "v1.0.0"}).
		File("/repo.bundle").
		Export(ctx, bundle)
	require.NoError(t, err)
	checkout.git("fetch", "-q", "--update-head-ok", bundle, "main:main", "v1.0.0:refs/tags/v1.0.0")
	checkout.git("reset", "-q", "--hard")
	checkout.write(t, "README.md", "edited")

	type tag struct {
		Name string
		Tree struct{ File struct{ Contents string } }
		Full struct {
			File struct{ Contents string }
		}
		AsWorkspace struct{ File struct{ Contents string } }
		// AsRepository leads back to what is uncommitted.
		AsRepository struct {
			Tags        []string
			Uncommitted struct{ ModifiedPaths []string }
		}
	}
	got, err := testutil.QueryWithClient[struct {
		CurrentWorkspace struct {
			Git struct {
				Head struct {
					TargetCommit struct{ ReleaseTag, AncestorReleaseTag tag }
				}
			}
		}
	}](c, t, `{ currentWorkspace { git { head { targetCommit {
		releaseTag { ...tag }
		ancestorReleaseTag { ...tag }
	} } } } }
	fragment tag on GitRef {
		name
		tree(discardGitDir: true) { file(path: "README.md") { contents } }
		full: tree(depth: 0) { file(path: "README.md") { contents } }
		asWorkspace { file(path: "README.md") { contents } }
		asRepository { tags uncommitted { modifiedPaths } }
	}`, nil)
	require.NoError(t, err)
	commit := got.CurrentWorkspace.Git.Head.TargetCommit
	for _, release := range []tag{commit.ReleaseTag, commit.AncestorReleaseTag} {
		require.Equal(t, "refs/tags/v2.0.0", release.Name)
		require.Equal(t, "content\n", release.Tree.File.Contents)
		require.Equal(t, "content\n", release.Full.File.Contents)
		require.Equal(t, "content\n", release.AsWorkspace.File.Contents)
		require.Equal(t, []string{"v1.0.0"}, release.AsRepository.Tags)
		require.Equal(t, []string{"README.md"}, release.AsRepository.Uncommitted.ModifiedPaths)
	}
}

// TestWorkspaceGitHeadAsWorkspaceBranches checks that a workspace of a ref of a
// host checkout is of that ref's branch alone: the same workspace is found again
// whatever the checkout's other branches are, so it can't list them.
func (WorkspaceSuite) TestWorkspaceGitHeadAsWorkspaceBranches(ctx context.Context, t *testctx.T) {
	checkout := newHostCheckout(ctx, t)
	committed := rand.Text()
	checkout.commit(t, "a.txt", committed)
	checkout.git("branch", "other")
	checkout.write(t, "a.txt", "edited")

	type workspace struct {
		AsWorkspace struct {
			File struct{ Contents string }
			Git  struct {
				Head struct {
					Name         string
					AsRepository struct {
						Branches    []string
						Uncommitted struct {
							IsEmpty bool
							After   struct{ File struct{ Contents string } }
						}
					}
				}
			}
		}
	}
	session := func(branches ...string) {
		t.Helper()
		got, spans := hostCheckoutQuery[struct {
			CurrentWorkspace struct {
				Git struct {
					Head struct {
						workspace
						AsRepository struct {
							Branches []string
							Branch   workspace
						}
					}
				}
			}
		}](ctx, t, checkout, `{ currentWorkspace { git { head {
			...workspace
			asRepository { branches branch(name: "other") { ...workspace } }
		} } } }
		fragment workspace on GitRef { asWorkspace {
			file(path: "a.txt") { contents }
			git { head { name asRepository { branches uncommitted { isEmpty after { file(path: "a.txt") { contents } } } } } }
		} }`)
		head := got.CurrentWorkspace.Git.Head
		require.Equal(t, branches, head.AsRepository.Branches)
		require.NotContains(t, spans, "pack host git uncommitted changes")
		for branch, ws := range map[string]workspace{"main": head.workspace, "other": head.AsRepository.Branch} {
			require.Equal(t, committed, ws.AsWorkspace.File.Contents, branch)
			ref := ws.AsWorkspace.Git.Head
			require.Equal(t, "refs/heads/"+branch, ref.Name)
			require.Equal(t, []string{branch}, ref.AsRepository.Branches)
			require.True(t, ref.AsRepository.Uncommitted.IsEmpty)
			require.Equal(t, committed, ref.AsRepository.Uncommitted.After.File.Contents)
		}
	}
	session("main", "other")
	checkout.git("branch", "third")
	session("main", "other", "third")
}

// TestWorkspaceGitUnbornHead checks that a checkout with no commit yet still
// answers from its working tree, and has no HEAD.
func (WorkspaceSuite) TestWorkspaceGitUnbornHead(ctx context.Context, t *testctx.T) {
	checkout := newHostCheckout(ctx, t)
	checkout.write(t, "a.txt", rand.Text())
	c := connect(ctx, t, dagger.WithWorkdir(checkout.dir))
	_, err := testutil.QueryWithClient[map[string]any](c, t, `{ currentWorkspace { git { head { commitSha } } } }`, nil)
	require.ErrorContains(t, err, `repository does not contain ref "HEAD"`)
}
