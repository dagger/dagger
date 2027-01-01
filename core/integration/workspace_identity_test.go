package core

// These tests cover how the current workspace is identified in the cache: a
// workspace that holds its own content (a Git ref) is identified by it, so
// functions that take it hit across sessions; a host checkout is read live,
// and functions that take it hit while what they read of it is the same, but the
// workspaces made of its refs hold their content too.
//
// See also:
// - engine_persistence_test.go: the same workspace across an engine restart.
// - workspace_content_keyed_test.go: content-keyed reads from a workspace.

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/dagger/internal/testutil"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

// workspaceIdentityRepo is a workspace whose main module, probe, takes the
// workspace in its constructor and in a check, and whose config includes
// another, so reading the effective config goes through the workspace's
// client.
func workspaceIdentityRepo(t testing.TB, c *dagger.Client) *core.Directory {
	t.Helper()
	return core.NewQuery(c).Directory().
		WithNewFile("dagger.toml", `[modules.probe]
source = ".dagger/modules/probe"
main = true

[[include]]
source = "./base"
`).
		WithNewFile("base/dagger.toml", `ignore = ["included-ignore"]
`).
		WithDirectory(".dagger/modules/probe",
			core.NewQuery(c).Host().Directory(testDataPath(t, "modules", "go", "workspace-identity")))
}

// workspaceIdentityCall runs dagger call in a new session each time, so
// nothing but the cache connects one call to the next.
func workspaceIdentityCall(ctx context.Context, t *testctx.T, ctr *core.Container, args ...string) string {
	t.Helper()
	return workspaceIdentityExec(ctx, t, ctr, true, append([]string{"call"}, args...)...)
}

// workspaceIdentityExec runs the dagger CLI as a new client, in a new session
// or as another client of the test's session.
func workspaceIdentityExec(ctx context.Context, t *testctx.T, ctr *core.Container, newSession bool, args ...string) string {
	t.Helper()
	out, err := ctr.
		WithEnvVariable("CACHE_BUST", rand.Text()).
		WithExec(append([]string{"dagger", "--progress=report"}, args...), core.ContainerWithExecOpts{
			UseEntrypoint:            true,
			DaggerInDaggerNewSession: newSession,
		}).
		Stdout(ctx)
	require.NoError(t, err)
	return strings.TrimSpace(out)
}

// workspaceIdentityExtraModule is a module, with a check so artifact
// discovery lists it, that a client can load beside the workspace's own with
// -m.
func workspaceIdentityExtraModule(c *dagger.Client, name, typeName string) *core.Directory {
	return core.NewQuery(c).Directory().
		WithNewFile("dagger.json", `{"name":"`+name+`","sdk":{"source":"dang"}}`).
		WithNewFile("main.dang", `
type `+typeName+` {
  pub verify: Void @check {
    null
  }
}
`)
}

// workspaceIdentityListerModule is an extra module whose functions call the
// lister module, beside it at ../lister, with the workspace.
func workspaceIdentityListerModule(c *dagger.Client, name, typeName string) *core.Directory {
	return core.NewQuery(c).Directory().
		WithNewFile("dagger.json", `{"name":"`+name+`","sdk":{"source":"dang"},"dependencies":[{"name":"lister","source":"../lister"}]}`).
		WithNewFile("main.dang", `
type `+typeName+` {
  pub verify: Void @check {
    null
  }

  pub list(ws: Workspace!): [String!]! {
    lister.list(ws: ws)
  }

  pub token(ws: Workspace!): String! {
    lister.token(ws: ws)
  }
}
`)
}

func (WorkspaceSuite) TestGitWorkspaceIdentity(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	ctr := core.NewQuery(c).Container().From(alpineImage).
		WithMountedFile(testCLIBinPath, daggerCliFile(t, c)).
		WithWorkdir("/empty")
	// Each subtest serves its own content, so subtests running at the same
	// time can't produce or reuse each other's results.
	remote := func(ctx context.Context, t *testctx.T) string {
		return workspaceSelectionRemoteRef(ctx, t, c,
			workspaceIdentityRepo(t, c).WithNewFile("nonce.txt", rand.Text()))
	}

	t.Run("a check on the same commit is a cache hit in a new session", func(ctx context.Context, t *testctx.T) {
		remoteRef := remote(ctx, t)
		first := workspaceIdentityCall(ctx, t, ctr, "-W", remoteRef, "check-nonce")
		second := workspaceIdentityCall(ctx, t, ctr, "-W", remoteRef, "check-nonce")
		require.Equal(t, first, second, "a check given the same Git workspace must not run again")
	})

	// The object constructed with the workspace is reused from another
	// session's call, so it holds a workspace loaded by a client that this
	// session doesn't have. Reading the effective config needs a client.
	t.Run("an object holding the workspace works in a session that reuses it", func(ctx context.Context, t *testctx.T) {
		remoteRef := remote(ctx, t)
		workspaceIdentityCall(ctx, t, ctr, "-W", remoteRef, "check")
		out := workspaceIdentityCall(ctx, t, ctr, "-W", remoteRef, "config", "--nonce", rand.Text())
		require.Contains(t, out, "included-ignore")
	})

	// Another client of the same session reuses the object, whose workspace
	// was loaded by a client that has since exited. Artifact discovery loads
	// modules through a client the caller can use.
	t.Run("a sibling client lists artifacts through a reused object", func(ctx context.Context, t *testctx.T) {
		remoteRef := remote(ctx, t)
		workspaceIdentityExec(ctx, t, ctr, false, "call", "-W", remoteRef, "check")
		out := workspaceIdentityExec(ctx, t, ctr, false, "call", "-W", remoteRef, "artifact-modules", "--nonce", rand.Text())
		require.Contains(t, out, "probe")
	})

	// Artifact discovery covers the modules a client loads beside the
	// workspace's own, which aren't part of the workspace's content. The two
	// clients share the test's session, so the first list is still live when
	// the second client asks.
	t.Run("clients loading different modules list their own artifacts", func(ctx context.Context, t *testctx.T) {
		remoteRef := remote(ctx, t)
		const query = `{currentWorkspace{artifacts{modules{name}}}}`
		withExtras := ctr.
			WithDirectory("/extra-a", workspaceIdentityExtraModule(c, "extra-a", "ExtraA")).
			WithDirectory("/extra-b", workspaceIdentityExtraModule(c, "extra-b", "ExtraB")).
			WithNewFile("/query.graphql", query)
		listA := workspaceIdentityExec(ctx, t, withExtras, false,
			"query", "--doc", "/query.graphql", "-W", remoteRef, "-m", "/extra-a")
		listB := workspaceIdentityExec(ctx, t, withExtras, false,
			"query", "--doc", "/query.graphql", "-W", remoteRef, "-m", "/extra-b")
		require.Contains(t, listA, "extra-a")
		require.NotContains(t, listA, "extra-b")
		require.Contains(t, listB, "extra-b")
		require.NotContains(t, listB, "extra-a")
	})

	// A function that lists artifacts inside its body runs only when it isn't
	// reused, so its key must cover the extra modules the client loaded: the
	// same extra modules reuse its result, different ones run it again. Each
	// extra module calls the same function in a shared dependency, so only the
	// workspace can tell the two clients apart.
	t.Run("a function listing artifacts is keyed by the client's extra modules", func(ctx context.Context, t *testctx.T) {
		remoteRef := remote(ctx, t)
		// The extra modules and their dependency share one Git repository, the
		// context a local module's dependency must stay within.
		withExtras := goGitBase(t, c).
			WithDirectory("/work/lister", core.NewQuery(c).Host().Directory(testDataPath(t, "modules", "go", "workspace-identity-lister"))).
			WithDirectory("/work/extra-a", workspaceIdentityListerModule(c, "extra-a", "ExtraA")).
			WithDirectory("/work/extra-b", workspaceIdentityListerModule(c, "extra-b", "ExtraB"))
		listA := workspaceIdentityExec(ctx, t, withExtras, false, "call", "-W", remoteRef, "-m", "/work/extra-a", "list")
		listB := workspaceIdentityExec(ctx, t, withExtras, false, "call", "-W", remoteRef, "-m", "/work/extra-b", "list")
		require.Contains(t, listA, "extra-a")
		require.NotContains(t, listA, "extra-b")
		require.Contains(t, listB, "extra-b")
		require.NotContains(t, listB, "extra-a")

		require.Equal(t,
			workspaceIdentityCall(ctx, t, withExtras, "-W", remoteRef, "-m", "/work/extra-a", "token"),
			workspaceIdentityCall(ctx, t, withExtras, "-W", remoteRef, "-m", "/work/extra-a", "token"),
			"the same extra modules must reuse a function given the workspace")
	})

	// Serving a module's dependencies lists them. dagger script serves the
	// -m module's dependencies, so the shared lister becomes listed for that
	// client only, and its list must not be another client's.
	t.Run("a function listing artifacts is keyed by which modules are listed", func(ctx context.Context, t *testctx.T) {
		remoteRef := remote(ctx, t)
		withExtras := goGitBase(t, c).
			WithDirectory("/work/lister", core.NewQuery(c).Host().Directory(testDataPath(t, "modules", "go", "workspace-identity-lister"))).
			WithDirectory("/work/extra-a", workspaceIdentityListerModule(c, "extra-a", "ExtraA"))
		called := workspaceIdentityExec(ctx, t, withExtras, false, "call", "-W", remoteRef, "-m", "/work/extra-a", "list")
		require.NotContains(t, called, "lister")
		scripted, err := withExtras.
			WithEnvVariable("CACHE_BUST", rand.Text()).
			WithExec([]string{"dagger", "script", "-W", remoteRef, "-m", "/work/extra-a"}, core.ContainerWithExecOpts{
				Stdin: "list",
			}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Contains(t, scripted, "lister")
	})

	// The check itself, not only a function, is reused: a check's result is
	// cached across sessions, and the workspace it takes has the same key.
	t.Run("a check given the same Git workspace runs once across sessions", func(ctx context.Context, t *testctx.T) {
		remoteRef := remote(ctx, t)
		workspaceIdentityExec(ctx, t, ctr, true, "check", "-W", remoteRef, "recorded")
		workspaceIdentityExec(ctx, t, ctr, true, "check", "-W", remoteRef, "recorded")
		require.Equal(t, "1", workspaceIdentityCall(ctx, t, ctr, "-W", remoteRef, "runs"))
	})

	t.Run("a check on other content runs again", func(ctx context.Context, t *testctx.T) {
		require.NotEqual(t,
			workspaceIdentityCall(ctx, t, ctr, "-W", remote(ctx, t), "check-nonce"),
			workspaceIdentityCall(ctx, t, ctr, "-W", remote(ctx, t), "check-nonce"))
	})
}

// TestLiveWorkspaceCallsFollowWhatTheyRead checks that a call that takes a workspace
// read live from the host is answered in another session while what the function read of
// it is the same: its files can change between calls without the workspace changing.
func (WorkspaceSuite) TestLiveWorkspaceCallsFollowWhatTheyRead(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	t.Run("host checkout", func(ctx context.Context, t *testctx.T) {
		ctr := goGitBase(t, c).
			WithDirectory("/work", workspaceIdentityRepo(t, c)).
			WithNewFile("nonce.txt", rand.Text()).
			WithExec([]string{"git", "add", "."}).
			WithExec([]string{"git", "commit", "-m", "init"})
		edited := ctr.WithNewFile("nonce.txt", rand.Text())
		require.Equal(t,
			workspaceIdentityCall(ctx, t, ctr, "check"),
			workspaceIdentityCall(ctx, t, edited, "check"),
			"a function that reads nothing of the workspace is answered after an edit")
		first := workspaceIdentityCall(ctx, t, ctr, "check-nonce")
		require.Equal(t, first, workspaceIdentityCall(ctx, t, ctr.WithNewFile("other.txt", "new"), "check-nonce"))
		require.NotEqual(t, first, workspaceIdentityCall(ctx, t, edited, "check-nonce"))
	})

	// A workspace with no root has no files to read, so only a function that reads
	// nothing of it can be told here.
	t.Run("rootless", func(ctx context.Context, t *testctx.T) {
		ctr := core.NewQuery(c).Container().From(alpineImage).
			WithMountedFile(testCLIBinPath, daggerCliFile(t, c)).
			WithDirectory("/mod", core.NewQuery(c).Host().Directory(testDataPath(t, "modules", "go", "workspace-identity"))).
			WithWorkdir("/empty")
		require.Equal(t,
			workspaceIdentityCall(ctx, t, ctr, "-m", "/mod", "check"),
			workspaceIdentityCall(ctx, t, ctr, "-m", "/mod", "check"))
	})
}

// TestHostCheckoutRefWorkspaceIdentity checks what a later session finds of a
// workspace made from a host checkout's repository. The workspace of a ref has
// nothing uncommitted, so it is the same one after an edit. The repository's own
// workspace holds the edits, and is the same one until they change.
func (WorkspaceSuite) TestHostCheckoutRefWorkspaceIdentity(ctx context.Context, t *testctx.T) {
	repo := t.TempDir()
	home := t.TempDir()
	copyTestdataFixture(ctx, t, filepath.Join(repo, "lister"), "modules", "go", "workspace-identity-lister")
	// Unique per run, so nothing an earlier run computed is found.
	committed := rand.Text()
	note := filepath.Join(repo, "note.txt")
	require.NoError(t, os.WriteFile(note, []byte(committed), 0o644))
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "."}, {"commit", "-qm", "init"}} {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_NOSYSTEM=1", "HOME="+home,
			"GIT_AUTHOR_NAME=Dagger Tests", "GIT_AUTHOR_EMAIL=dagger@example.com",
			"GIT_COMMITTER_NAME=Dagger Tests", "GIT_COMMITTER_EMAIL=dagger@example.com")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	}

	type changes struct {
		IsEmpty       bool
		ModifiedPaths []string
	}
	type read struct {
		// head and changed are what lister.read returned of the workspace of
		// HEAD and of the repository: the note, and a value made when it ran.
		head, changed []string
	}
	// Each session is a new client, as each dagger invocation is.
	session := func(contents string) read {
		t.Helper()
		require.NoError(t, os.WriteFile(note, []byte(contents), 0o644))
		c := connect(ctx, t, dagger.WithWorkdir(repo))
		defer func() { require.NoError(t, c.Close()) }()
		require.NoError(t, core.NewQuery(c).ModuleSource(filepath.Join(repo, "lister")).AsModule().Serve(ctx))

		ws, err := testutil.QueryWithClient[struct {
			CurrentWorkspace struct {
				Git struct {
					Live struct {
						CommitSha    string
						AsRepository struct{ Uncommitted changes }
					}
					Head struct {
						AsWorkspace struct {
							ID  string
							Git struct {
								Uncommitted changes
								Head        struct {
									Name         string
									AsRepository struct{ Uncommitted changes }
								}
							}
						}
					}
					Repository struct {
						AsRepository struct {
							AsWorkspace struct {
								ID  string
								Git struct {
									Uncommitted changes
									Head        struct {
										AsRepository struct {
											Uncommitted changes
											AsWorkspace struct {
												File struct{ Contents string }
											}
										}
									}
								}
							}
						}
					}
				}
			}
		}](c, t, `{ currentWorkspace { git {
			live: head { commitSha asRepository { uncommitted { modifiedPaths } } }
			head { asWorkspace { id git {
				uncommitted { isEmpty }
				head { name asRepository { uncommitted { isEmpty } } }
			} } }
			repository: head { asRepository { asWorkspace { id git {
				uncommitted { modifiedPaths }
				head { asRepository { uncommitted { isEmpty } asWorkspace { file(path: "note.txt") { contents } } } }
			} } } }
		} } }`, nil)
		require.NoError(t, err)
		git := ws.CurrentWorkspace.Git
		ofRepository := git.Repository.AsRepository.AsWorkspace

		if contents != committed {
			require.Equal(t, []string{"note.txt"}, git.Live.AsRepository.Uncommitted.ModifiedPaths)

			// The workspace of HEAD has nothing uncommitted, and its
			// repository says so too.
			ofHead := git.Head.AsWorkspace.Git
			require.Equal(t, "refs/heads/main", ofHead.Head.Name)
			require.True(t, ofHead.Uncommitted.IsEmpty)
			require.True(t, ofHead.Head.AsRepository.Uncommitted.IsEmpty)

			// The repository's workspace holds the edits: they are its own
			// uncommitted changes, not those of the repository of its HEAD.
			ofRepo := ofRepository.Git
			require.Equal(t, []string{"note.txt"}, ofRepo.Uncommitted.ModifiedPaths)
			require.True(t, ofRepo.Head.AsRepository.Uncommitted.IsEmpty)
			require.Equal(t, committed, ofRepo.Head.AsRepository.AsWorkspace.File.Contents)

			// What an overlay writes in .git is in the repository of the
			// workspace of HEAD.
			overlaid, err := testutil.QueryWithClient[struct {
				CurrentWorkspace struct {
					WithNewFile struct {
						Git struct {
							Head struct {
								AsWorkspace struct {
									Git struct {
										Head struct {
											AsRepository struct{ Tags []string }
										}
									}
								}
							}
						}
					}
				}
			}](c, t, `query($sha: String!) { currentWorkspace { withNewFile(path: ".git/refs/tags/overlaid", contents: $sha) {
				git { head { asWorkspace { git { head { asRepository { tags } } } } } }
			} } }`, &testutil.QueryOptions{Variables: map[string]any{"sha": git.Live.CommitSha + "\n"}})
			require.NoError(t, err)
			require.Equal(t, []string{"overlaid"}, overlaid.CurrentWorkspace.WithNewFile.Git.Head.AsWorkspace.Git.Head.AsRepository.Tags)
		}

		got, err := testutil.QueryWithClient[struct {
			Lister struct{ Head, Changed []string }
		}](c, t, `query($head: ID!, $changed: ID!) { lister {
			head: read(ws: $head, path: "note.txt")
			changed: read(ws: $changed, path: "note.txt")
		} }`, &testutil.QueryOptions{Variables: map[string]any{
			"head":    git.Head.AsWorkspace.ID,
			"changed": ofRepository.ID,
		}})
		require.NoError(t, err)
		return read{head: got.Lister.Head, changed: got.Lister.Changed}
	}

	clean := session(committed)
	require.Equal(t, committed, clean.head[0])

	first := session(committed + " first edit")
	require.Equal(t, clean.head, first.head, "the workspace of HEAD is the clean checkout's, found again after an edit")
	require.Equal(t, committed+" first edit", first.changed[0])

	second := session(committed + " second edit")
	require.Equal(t, clean.head, second.head, "the workspace of HEAD is found again after another edit")
	require.Equal(t, committed+" second edit", second.changed[0])

	again := session(committed + " second edit")
	require.Equal(t, second, again, "with nothing edited since, both workspaces are found again")
}

// TestHostCheckoutCommitWorkspaceIdentity checks that the workspace of a commit
// of a host checkout, and what a value can keep of it, is found by a later
// session whatever the checkout's branches and HEAD have done since. The commit and its
// repository are others once the tags, the remotes or the upstream change, and a
// function that only read a file of the workspace is answered still.
func (WorkspaceSuite) TestHostCheckoutCommitWorkspaceIdentity(ctx context.Context, t *testctx.T) {
	repo := t.TempDir()
	home := t.TempDir()
	copyTestdataFixture(ctx, t, filepath.Join(repo, "lister"), "modules", "go", "workspace-identity-lister")
	copyTestdataFixture(ctx, t, filepath.Join(repo, "commit-lister"), "modules", "go", "workspace-identity-commit-lister")
	// Unique per run, so nothing an earlier run computed is found.
	committed := rand.Text()
	note := filepath.Join(repo, "note.txt")
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_NOSYSTEM=1", "HOME="+home,
			"GIT_AUTHOR_NAME=Dagger Tests", "GIT_AUTHOR_EMAIL=dagger@example.com",
			"GIT_COMMITTER_NAME=Dagger Tests", "GIT_COMMITTER_EMAIL=dagger@example.com")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		return strings.TrimSpace(string(out))
	}
	commit := func(contents string) {
		t.Helper()
		require.NoError(t, os.WriteFile(note, []byte(contents), 0o644))
		git("add", ".")
		git("commit", "-qm", contents)
	}
	git("init", "-q", "-b", "main")
	commit(committed)
	base := git("rev-parse", "HEAD")

	// What lister returned of each value: its token is the same as an earlier
	// session's when the value is the same one.
	// workspace is the workspace of base; commit, tree and repository are what a
	// function in it can keep of the commit.
	type found struct{ workspace, commit, tree, repository string }
	session := func(opts ...dagger.ClientOpt) found {
		t.Helper()
		c := connect(ctx, t, append([]dagger.ClientOpt{dagger.WithWorkdir(repo)}, opts...)...)
		defer func() { require.NoError(t, c.Close()) }()
		for _, module := range []string{"lister", "commit-lister"} {
			require.NoError(t, core.NewQuery(c).ModuleSource(filepath.Join(repo, module)).AsModule().Serve(ctx))
		}

		values, err := testutil.QueryWithClient[struct {
			CurrentWorkspace struct {
				Git struct {
					Head struct {
						AsRepository struct {
							Ref struct {
								AsWorkspace struct {
									ID  string
									Git struct {
										Head struct {
											TargetCommit, Tree, AsRepository struct{ ID string }
										}
									}
								}
							}
						}
					}
				}
			}
		}](c, t, `query($base: String!) { currentWorkspace { git { head { asRepository { ref(name: $base) { asWorkspace {
			id
			git { head { targetCommit { id } tree { id } asRepository { id } } }
		} } } } } } }`, &testutil.QueryOptions{Variables: map[string]any{"base": base}})
		require.NoError(t, err)
		ws := values.CurrentWorkspace.Git.Head.AsRepository.Ref.AsWorkspace

		got, err := testutil.QueryWithClient[struct {
			Lister struct {
				Workspace        []string
				Tree, Repository string
			}
			CommitLister struct{ OfCommit string }
		}](c, t, `query($ws: ID!, $commit: ID!, $tree: ID!, $repository: ID!) {
			lister {
				workspace: read(ws: $ws, path: "note.txt")
				tree: ofDirectory(dir: $tree)
				repository: ofRepository(repo: $repository)
			}
			commitLister { ofCommit(commit: $commit) }
		}`, &testutil.QueryOptions{Variables: map[string]any{
			"ws":         ws.ID,
			"commit":     ws.Git.Head.TargetCommit.ID,
			"tree":       ws.Git.Head.Tree.ID,
			"repository": ws.Git.Head.AsRepository.ID,
		}})
		require.NoError(t, err)
		require.Equal(t, committed, got.Lister.Workspace[0])
		return found{
			workspace:  got.Lister.Workspace[1],
			commit:     got.CommitLister.OfCommit,
			tree:       got.Lister.Tree,
			repository: got.Lister.Repository,
		}
	}
	sameCommit := func(want, got found, after string) {
		t.Helper()
		require.Equal(t, want.workspace, got.workspace, "workspace of the commit after %s", after)
		require.Equal(t, want.commit, got.commit, "commit after %s", after)
		require.Equal(t, want.tree, got.tree, "tree with .git after %s", after)
		require.Equal(t, want.repository, got.repository, "repository of the ref after %s", after)
	}

	last := session()

	// A copy of the workspace with an edit of its own, as dagger check
	// --changed makes, has the same commit: the edit is one more uncommitted
	// change.
	func() {
		c := connect(ctx, t, dagger.WithWorkdir(repo))
		defer func() { require.NoError(t, c.Close()) }()
		require.NoError(t, core.NewQuery(c).ModuleSource(filepath.Join(repo, "commit-lister")).AsModule().Serve(ctx))
		type ofHead struct {
			Head struct {
				AsWorkspace struct {
					Git struct {
						Head struct{ TargetCommit struct{ ID string } }
					}
				}
			}
		}
		commits, err := testutil.QueryWithClient[struct {
			CurrentWorkspace struct {
				Git         ofHead
				WithNewFile struct{ Git ofHead }
			}
		}](c, t, `query { currentWorkspace {
			git { ...commit }
			withNewFile(path: "copy.txt", contents: "an edit of the copy's own") { git { ...commit } }
		} }
		fragment commit on WorkspaceGit { head { asWorkspace { git { head { targetCommit { id } } } } } }`, nil)
		require.NoError(t, err)
		got, err := testutil.QueryWithClient[struct {
			CommitLister struct{ Live, Copy string }
		}](c, t, `query($live: ID!, $copy: ID!) {
			commitLister { live: ofCommit(commit: $live) copy: ofCommit(commit: $copy) }
		}`, &testutil.QueryOptions{Variables: map[string]any{
			"live": commits.CurrentWorkspace.Git.Head.AsWorkspace.Git.Head.TargetCommit.ID,
			"copy": commits.CurrentWorkspace.WithNewFile.Git.Head.AsWorkspace.Git.Head.TargetCommit.ID,
		}})
		require.NoError(t, err)
		require.Equal(t, got.CommitLister.Live, got.CommitLister.Copy, "commit of a copy of the workspace with an edit")
	}()

	// None of these changes what the commit is.
	for _, step := range []struct {
		after string
		do    func()
	}{
		{"a commit on the checked-out branch", func() { commit("second") }},
		{"an uncommitted edit", func() { require.NoError(t, os.WriteFile(note, []byte("edit"), 0o644)) }},
		{"a new branch", func() { git("checkout", "-q", "--", "."); git("branch", "other") }},
		{"a commit on another branch", func() {
			git("checkout", "-q", "other")
			commit("other")
			git("checkout", "-q", "main")
		}},
		{"a checkout of another branch at the same commit", func() { git("checkout", "-q", "-b", "twin") }},
	} {
		step.do()
		got := session()
		sameCommit(last, got, step.after)
		last = got
	}

	// Another client finds them too, in its own checkout of the commit at
	// another path, on a detached HEAD as CI leaves one.
	elsewhere := t.TempDir()
	out, err := exec.CommandContext(ctx, "cp", "-a", repo+"/.", elsewhere).CombinedOutput()
	require.NoError(t, err, string(out))
	out, err = exec.CommandContext(ctx, "git", "-C", elsewhere, "checkout", "-q", "--detach").CombinedOutput()
	require.NoError(t, err, string(out))
	sameCommit(last, session(dagger.WithWorkdir(elsewhere), dagger.WithEnvironmentVariable("XDG_STATE_HOME", t.TempDir())), "another client's checkout")

	// Each of these is something a function can read of the commit, and lister
	// read only a file of its workspace. The branch gets an upstream once its
	// remote is set too.
	git("config", "branch.twin.merge", "refs/heads/main")
	for _, step := range []struct {
		after string
		args  []string
	}{
		{"a new tag", []string{"tag", "light", base}},
		{"a moved tag", []string{"tag", "-f", "light", "HEAD"}},
		{"a new annotated tag", []string{"tag", "-a", "-m", "one", "annotated", base}},
		{"a new message for an annotated tag", []string{"tag", "-f", "-a", "-m", "two", "annotated", base}},
		{"a new remote", []string{"remote", "add", "origin", "https://example.invalid/one.git"}},
		{"a changed remote", []string{"remote", "set-url", "origin", "https://example.invalid/two.git"}},
		{"a branch with an upstream", []string{"config", "branch.twin.remote", "origin"}},
	} {
		git(step.args...)
		got := session()
		require.Equal(t, last.workspace, got.workspace, "a file of the workspace of the commit after %s", step.after)
		require.NotEqual(t, last.commit, got.commit, "commit after %s", step.after)
		require.NotEqual(t, last.repository, got.repository, "repository of the ref after %s", step.after)
		last = got
	}
}

// TestHostCheckoutRefWorkspaceShallowBoundary checks that a workspace made from
// a shallow clone's commit holds the history that clone holds. Another clone of
// the commit on the same engine, and the same clone once deepened, are cut
// where they are, not where the clone read first was.
func (WorkspaceSuite) TestHostCheckoutRefWorkspaceShallowBoundary(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	repo := gitRepoBase(t, c).
		WithEnvVariable("_EXPERIMENTAL_DAGGER_CLI_BIN", testCLIBinPath).
		With(nonNestedDevEngine(c)).
		// Where a tree of three commits of the workspace's HEAD is cut.
		WithNewFile("/boundary.graphql", `{ currentWorkspace { git { head { asWorkspace { git { head { tree(depth: 3) { file(path: ".git/shallow") { contents } } } } } } } } }`)
	for i := range 5 {
		repo = repo.WithNewFile("f.txt", string(rune('a'+i))).
			WithExec([]string{"git", "add", "."}).
			WithExec([]string{"git", "commit", "-qm", string(rune('a' + i))})
	}
	shas, err := repo.WithExec([]string{"git", "rev-parse", "HEAD", "HEAD~2"}).Stdout(ctx)
	require.NoError(t, err)
	head, third := strings.Fields(shas)[0], strings.Fields(shas)[1]

	out, err := repo.
		WithEnvVariable("XDG_STATE_HOME", "/tmp").
		WithMountedTemp("/tmp").
		WithExec([]string{"sh", "-c", `set -e
boundary() { dagger query --doc /boundary.graphql | grep -o '"contents": *"[0-9a-f]*' | grep -o '[0-9a-f]*$'; }
git clone -q --depth 1 file:///work /shallow
git clone -q file:///work /full
echo "shallow $(cd /shallow && boundary)"
echo "full $(cd /full && boundary)"
cd /shallow && git fetch -q --unshallow
echo "deepened $(boundary)"
`}, core.ContainerWithExecOpts{DisableDaggerInDagger: true}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf("shallow %s\nfull %s\ndeepened %s\n", head, third, third), out)
}
