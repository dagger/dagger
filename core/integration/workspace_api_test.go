package core

// These tests cover the GraphQL Workspace object after a workspace has already
// been selected or injected into the session. They verify API behavior, not how
// the workspace was found.
//
// See also:
// - workspace_selection_test.go: explicit workspace selection.
// - contextual_workspace_test.go: workspace find-up from the current directory.
// - module_loading_test.go: module source selection and workspace main arbitration.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/dagger/core/gitref"
	"github.com/dagger/dagger/internal/testutil"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

// WorkspaceAPISuite owns behavior of the Workspace object once a Workspace has
// already been injected or passed explicitly.
type WorkspaceAPISuite struct{}

func TestWorkspaceAPI(t *testing.T) {
	testctx.New(t, Middleware()...).RunTests(WorkspaceAPISuite{})
}

// TestWorkspaceFileAndDirectory should cover the core file-system accessors on
// Workspace.
func (WorkspaceAPISuite) TestWorkspaceFileAndDirectory(ctx context.Context, t *testctx.T) {
	t.Run("file reads workspace content", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		ctr := workspaceFixture(t, c, "workspace-api").
			WithNewFile("data.txt", "file content here")

		out, err := ctr.With(daggerCall("reader", "read")).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "file content here", strings.TrimSpace(out))
	})

	t.Run("directory reads entries and subdirectories", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		t.Run("directory entries", func(ctx context.Context, t *testctx.T) {
			ctr := workspaceFixture(t, c, "workspace-api").
				WithNewFile("a.txt", "aaa").
				WithNewFile("b.txt", "bbb").
				WithNewFile("sub/c.txt", "ccc")

			out, err := ctr.With(daggerCall("lister", "ls")).Stdout(ctx)
			require.NoError(t, err)
			entries := strings.TrimSpace(out)
			require.Contains(t, entries, "a.txt")
			require.Contains(t, entries, "b.txt")
			require.Contains(t, entries, "sub")
		})

		t.Run("subdirectory", func(ctx context.Context, t *testctx.T) {
			ctr := workspaceFixture(t, c, "workspace-api").
				WithNewFile("sub/foo.txt", "foo").
				WithNewFile("sub/bar.txt", "bar")

			out, err := ctr.With(daggerCall("subdir", "ls")).Stdout(ctx)
			require.NoError(t, err)
			entries := strings.TrimSpace(out)
			require.Contains(t, entries, "foo.txt")
			require.Contains(t, entries, "bar.txt")
			require.NotContains(t, entries, "sub/")
		})
	})

	t.Run("directory exclude and gitignore filters apply", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		t.Run("exclude patterns", func(ctx context.Context, t *testctx.T) {
			ctr := workspaceFixture(t, c, "workspace-api").
				WithNewFile("keep.txt", "keep me").
				WithNewFile("drop.log", "drop me")

			out, err := ctr.With(daggerCall("filtered", "ls")).Stdout(ctx)
			require.NoError(t, err)
			entries := strings.TrimSpace(out)
			require.Contains(t, entries, "keep.txt")
			require.NotContains(t, entries, "drop.log")
		})

		t.Run("gitignore filters", func(ctx context.Context, t *testctx.T) {
			base := workspaceFixture(t, c, "workspace-api").
				WithNewFile(".gitignore", "*.log\nbuild/\n").
				WithNewFile("keep.txt", "kept").
				WithNewFile("drop.log", "dropped").
				WithNewFile("build/out.bin", "binary").
				WithNewFile("src/app.txt", "app").
				WithNewFile("src/debug.log", "debug log").
				WithExec([]string{"git", "add", "."}).
				WithExec([]string{"git", "commit", "-m", "init"})

			t.Run("root directory respects gitignore", func(ctx context.Context, t *testctx.T) {
				ctr := base
				out, err := ctr.With(daggerCall("gi-root", "ls")).Stdout(ctx)
				require.NoError(t, err)
				entries := strings.TrimSpace(out)
				require.Contains(t, entries, "keep.txt")
				require.Contains(t, entries, "src")
				require.NotContains(t, entries, "drop.log")
				require.NotContains(t, entries, "build")
			})

			t.Run("subdirectory respects gitignore", func(ctx context.Context, t *testctx.T) {
				ctr := base
				out, err := ctr.With(daggerCall("gi-sub", "ls")).Stdout(ctx)
				require.NoError(t, err)
				entries := strings.TrimSpace(out)
				require.Contains(t, entries, "app.txt")
				require.NotContains(t, entries, "debug.log")
			})

			t.Run("without gitignore includes all files", func(ctx context.Context, t *testctx.T) {
				ctr := base
				out, err := ctr.With(daggerCall("gi-off", "ls")).Stdout(ctx)
				require.NoError(t, err)
				entries := strings.TrimSpace(out)
				require.Contains(t, entries, "keep.txt")
				require.Contains(t, entries, "drop.log")
				require.Contains(t, entries, "build")
			})
		})
	})
}

// TestWorkspacePathSafety covers path normalization and root-boundary
// enforcement on Workspace APIs.
func (WorkspaceAPISuite) TestWorkspacePathSafety(ctx context.Context, t *testctx.T) {
	t.Run("parent paths outside the root are rejected", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		base := workspaceFixture(t, c, "workspace-api").
			WithNewFile("legit.txt", "legit")

		t.Run("directory outside root", func(ctx context.Context, t *testctx.T) {
			ctr := base
			_, err := ctr.With(daggerCall("escape-dir", "ls")).Stdout(ctx)
			require.Error(t, err)
			requireErrOut(t, err, "escapes workspace root")
		})

		t.Run("file outside root", func(ctx context.Context, t *testctx.T) {
			ctr := base
			_, err := ctr.With(daggerCall("escape-file", "read")).Stdout(ctx)
			require.Error(t, err)
			requireErrOut(t, err, "escapes workspace root")
		})
	})

	t.Run("absolute paths resolve from the workspace boundary", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		base := workspaceFixture(t, c, "workspace-api").
			WithNewFile("legit.txt", "legit")

		ctr := base.
			WithNewFile("sub/inner.txt", "inner")
		out, err := ctr.With(daggerCall("abs-rel", "ls")).Stdout(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "inner.txt")
	})
}

// TestWorkspaceFindUp should cover upward search behavior on Workspace.
func (WorkspaceAPISuite) TestWorkspaceFindUp(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	base := workspaceFixture(t, c, "workspace-api").
		WithNewFile("root.txt", "at root").
		WithNewFile("a/target.txt", "in a").
		WithNewFile("a/b/other.txt", "in a/b").
		WithExec([]string{"mkdir", "-p", "a/b/c"}).
		WithNewFile("a/b/c/leaf.txt", "leaf").
		WithExec([]string{"mkdir", "-p", "a/somedir"}).
		WithNewFile("a/somedir/hi.txt", "hi")

	t.Run("find file in start directory", func(ctx context.Context, t *testctx.T) {
		out, err := base.With(daggerCall("finder", "--name=other.txt", "--from=a/b", "result")).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "/a/b/other.txt", strings.TrimSpace(out))
	})

	t.Run("find file in parent directory", func(ctx context.Context, t *testctx.T) {
		out, err := base.With(daggerCall("finder", "--name=target.txt", "--from=a/b", "result")).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "/a/target.txt", strings.TrimSpace(out))
	})

	t.Run("find file at workspace root", func(ctx context.Context, t *testctx.T) {
		out, err := base.With(daggerCall("finder", "--name=root.txt", "--from=a/b", "result")).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "/root.txt", strings.TrimSpace(out))
	})

	t.Run("find directory in parent", func(ctx context.Context, t *testctx.T) {
		out, err := base.With(daggerCall("finder", "--name=somedir", "--from=a/b", "result")).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "/a/somedir", strings.TrimSpace(out))
	})

	t.Run("does not find child directory content", func(ctx context.Context, t *testctx.T) {
		out, err := base.With(daggerCall("finder", "--name=leaf.txt", "--from=a/b", "result")).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "", strings.TrimSpace(out))
	})

	t.Run("does not find missing file", func(ctx context.Context, t *testctx.T) {
		out, err := base.With(daggerCall("finder", "--name=nonexistent.txt", "--from=a/b", "result")).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "", strings.TrimSpace(out))
	})
}

// TestWorkspaceCopyFindUp verifies that Workspace.findUp on a copy of a host
// workspace sees what the copy added and removed.
func (WorkspaceAPISuite) TestWorkspaceCopyFindUp(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	initGitRepo(ctx, t, workdir)
	require.NoError(t, os.MkdirAll(filepath.Join(workdir, "sub", "deep"), 0o755))
	for _, file := range []string{"marker.txt", "sub/marker.txt", "sub/deep/keep.txt"} {
		require.NoError(t, os.WriteFile(filepath.Join(workdir, file), []byte(file), 0o600))
	}
	c := connect(ctx, t, dagger.WithWorkdir(workdir))
	ws := core.NewQuery(c).CurrentWorkspace()

	find := func(ws *core.Workspace) string {
		found, err := ws.FindUp(ctx, "marker.txt", core.WorkspaceFindUpOpts{From: "sub/deep"})
		require.NoError(t, err)
		return found
	}
	require.Equal(t, "/sub/marker.txt", find(ws))
	require.Equal(t, "/sub/marker.txt", find(ws.WithNewFile("other.txt", "other")))
	require.Equal(t, "/sub/deep/marker.txt", find(ws.WithNewFile("sub/deep/marker.txt", "new")))
	require.Equal(t, "/marker.txt", find(ws.WithoutFile("sub/marker.txt")))
	require.Equal(t, "/marker.txt", find(ws.WithoutDirectory("sub").WithNewFile("sub/deep/keep.txt", "keep")))
}

// TestWorkspaceGlob verifies that Workspace.glob matches files and
// directories on the host filesystem without syncing them into the engine.
func (WorkspaceAPISuite) TestWorkspaceGlob(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	base := workspaceFixture(t, c, "workspace-api").
		WithNewFile("README.md", "readme").
		WithNewFile("CHANGELOG.md", "changelog").
		WithNewFile("main.go", "package main").
		WithNewFile("src/app.go", "package src").
		WithNewFile("src/app_test.go", "package src")

	t.Run("match by extension", func(ctx context.Context, t *testctx.T) {
		out, err := base.With(daggerCall("globber", "--pattern=*.md", "results")).Stdout(ctx)
		require.NoError(t, err)
		lines := strings.TrimSpace(out)
		require.Contains(t, lines, "README.md")
		require.Contains(t, lines, "CHANGELOG.md")
		require.NotContains(t, lines, "main.go")
	})

	t.Run("recursive glob", func(ctx context.Context, t *testctx.T) {
		out, err := base.With(daggerCall("globber", "--pattern=**/*.go", "results")).Stdout(ctx)
		require.NoError(t, err)
		lines := strings.TrimSpace(out)
		require.Contains(t, lines, "main.go")
		require.Contains(t, lines, "src/app.go")
		require.Contains(t, lines, "src/app_test.go")
	})

	t.Run("subdirectory glob", func(ctx context.Context, t *testctx.T) {
		out, err := base.With(daggerCall("globber", "--pattern=src/*.go", "results")).Stdout(ctx)
		require.NoError(t, err)
		lines := strings.TrimSpace(out)
		require.Contains(t, lines, "src/app.go")
		require.Contains(t, lines, "src/app_test.go")
		require.NotContains(t, lines, "main.go")
	})

	t.Run("no matches", func(ctx context.Context, t *testctx.T) {
		out, err := base.With(daggerCall("globber", "--pattern=*.rs", "results")).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "", strings.TrimSpace(out))
	})
}

// TestWorkspaceSearch verifies that Workspace.search runs ripgrep (or grep)
// on the host filesystem and returns structured results.
func (WorkspaceAPISuite) TestWorkspaceSearch(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	base := workspaceFixture(t, c, "workspace-api").
		// The base image only has BusyBox grep; install ripgrep so the
		// client-side search runs its primary code path.
		WithExec([]string{"apk", "add", "ripgrep"}).
		WithNewFile("hello.txt", "hello world\nGoodbye World\n").
		WithNewFile("src/main.go", "package main\n\nfunc main() {\n\tprintln(\"hello\")\n}\n").
		WithNewFile("src/util.go", "package main\n\nfunc helper() string {\n\treturn \"hello\"\n}\n").
		WithNewFile("docs/readme.md", "# Hello\n\nThis is a hello world project.\n")

	t.Run("basic search", func(ctx context.Context, t *testctx.T) {
		out, err := base.With(daggerCall("searcher", "--pattern=hello", "file-paths")).Stdout(ctx)
		require.NoError(t, err)
		lines := strings.TrimSpace(out)
		require.Contains(t, lines, "hello.txt:1")
		require.Contains(t, lines, "src/main.go:4")
		require.Contains(t, lines, "src/util.go:4")
	})

	t.Run("files only", func(ctx context.Context, t *testctx.T) {
		out, err := base.With(daggerCall("files-searcher", "--pattern=hello", "files")).Stdout(ctx)
		require.NoError(t, err)
		lines := strings.TrimSpace(out)
		require.Contains(t, lines, "hello.txt")
		require.Contains(t, lines, "src/main.go")
		require.Contains(t, lines, "src/util.go")
		require.Contains(t, lines, "docs/readme.md")
	})

	t.Run("files only with glob filter", func(ctx context.Context, t *testctx.T) {
		out, err := base.With(daggerCall("files-searcher", "--pattern=hello", "--globs=*.go", "files")).Stdout(ctx)
		require.NoError(t, err)
		lines := strings.TrimSpace(out)
		require.Contains(t, lines, "src/main.go")
		require.Contains(t, lines, "src/util.go")
		require.NotContains(t, lines, "hello.txt")
		require.NotContains(t, lines, "readme.md")
	})

	t.Run("no matches", func(ctx context.Context, t *testctx.T) {
		out, err := base.With(daggerCall("searcher", "--pattern=nonexistent_pattern_xyz", "file-paths")).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "", strings.TrimSpace(out))
	})

	t.Run("limit caps results without hanging", func(ctx context.Context, t *testctx.T) {
		// Regression test: when matches far exceed the limit, the client-side
		// search must stop the subprocess instead of deadlocking. The match
		// output past the limit exceeds the OS pipe buffer (64KB), so a search
		// that doesn't stop the subprocess at the limit would block, hence the
		// large file.
		ctr := base.WithNewFile("many.txt", strings.Repeat("hello, again and again\n", 50000))
		out, err := ctr.With(daggerCall("searcher", "--pattern=hello", "--limit=5", "file-paths")).Stdout(ctx)
		require.NoError(t, err)
		lines := strings.Split(strings.TrimSpace(out), "\n")
		require.Len(t, lines, 5)
	})

	t.Run("a long line searched for anything is cut", func(ctx context.Context, t *testctx.T) {
		// One 1 MiB line searched for "." is a single ripgrep message of a
		// million submatches: the CLI used to collect them all and send ~42
		// MiB back, past gRPC's 16 MiB message limit.
		ctr := base.WithNewFile("min.js", strings.Repeat("var a=1;", 128<<10)+"\n")
		out, err := ctr.With(daggerCall("searcher", "--pattern=.", "--paths=min.js", "file-paths")).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "min.js:1", strings.TrimSpace(out))
	})

	t.Run("reject paths outside workspace", func(ctx context.Context, t *testctx.T) {
		ctr := base.WithNewFile("/secret.txt", "workspace-boundary-repro\n")
		_, err := ctr.With(daggerCall(
			"searcher",
			"--pattern=workspace-boundary-repro",
			"--paths=../secret.txt",
			"file-paths",
		)).Stdout(ctx)
		require.Error(t, err, "search paths outside the workspace must be rejected")
	})

	// Regression test: the grep fallback must apply limit to files-only results.
	t.Run("grep fallback honors files only limit", func(ctx context.Context, t *testctx.T) {
		ctr := workspaceFixture(t, c, "workspace-api").
			WithExec([]string{"apk", "add", "grep"})
		for i := range 5 {
			ctr = ctr.WithNewFile(fmt.Sprintf("match-%d.txt", i), "grep-fallback-repro\n")
		}
		out, err := ctr.With(daggerCall(
			"files-searcher",
			"--pattern=grep-fallback-repro",
			"--limit=2",
			"files",
		)).Stdout(ctx)
		require.NoError(t, err)
		require.Len(t, strings.Split(strings.TrimSpace(out), "\n"), 2)
	})
}

func (WorkspaceAPISuite) TestRootlessCurrentWorkspace(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(workdir, "workspace.txt"), []byte("workspace"), 0o644))
	queryPath := writeQueryDoc(t, t.TempDir(), "rootless.graphql", `{
  currentWorkspace {
    cwd
    configFile
    directory(path: "/") {
      entries
    }
  }
}
`)

	out, err := hostDaggerOutput(ctx, t, workdir, "--silent", "query", "--doc", queryPath)
	require.NoError(t, err)
	require.JSONEq(t, `{
		"currentWorkspace": {
			"cwd": "/",
			"configFile": "",
			"directory": {"entries": []}
		}
	}`, string(out))
}

func (WorkspaceAPISuite) TestRootlessCurrentWorkspaceIgnoresIrrelevantDaggerJSON(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(workdir, "dagger.json"), []byte(`{}`), 0o644))
	queryPath := writeQueryDoc(t, workdir, "rootless-irrelevant-legacy.graphql", `{
  currentWorkspace {
    cwd
    configFile
  }
}
`)

	// JSON is written to stdout. Compatibility diagnostics on stderr are not
	// part of the query response.
	out, err := hostDaggerOutput(ctx, t, workdir, "--silent", "query", "--doc", queryPath)
	require.NoError(t, err)
	require.JSONEq(t, `{
		"currentWorkspace": {
			"cwd": "/",
			"configFile": ""
		}
	}`, string(out))
}

func (WorkspaceAPISuite) TestHostWorkspaceOverlayAndExport(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	initGitRepo(ctx, t, workdir)
	require.NoError(t, os.WriteFile(filepath.Join(workdir, "base.txt"), []byte("base"), 0o644))

	c := connect(ctx, t, dagger.WithWorkdir(workdir))
	baseID, err := core.NewQuery(c).CurrentWorkspace().ID(ctx)
	require.NoError(t, err)
	stageQuery := `query StageWorkspace($from: ID!) {
  currentWorkspace {
    withNewFile(path: "staged.txt", contents: "staged") {
      changes(from: $from) {
        isEmpty
        addedPaths
      }
      file(path: "staged.txt") {
        contents
      }
    }
  }
}
`
	out, err := testutil.QueryWithClient[json.RawMessage](c, t, stageQuery, &testutil.QueryOptions{
		Variables: map[string]any{"from": baseID},
	})
	require.NoError(t, err)
	require.JSONEq(t, `{
		"currentWorkspace": {
			"withNewFile": {
				"changes": {
					"isEmpty": false,
					"addedPaths": ["staged.txt"]
				},
				"file": {
					"contents": "staged"
				}
			}
		}
	}`, string(*out))
	_, err = os.Stat(filepath.Join(workdir, "staged.txt"))
	require.ErrorIs(t, err, os.ErrNotExist)

	exportQueryPath := writeQueryDoc(t, workdir, "export.graphql", `{
  currentWorkspace {
    withNewFile(path: "staged.txt", contents: "staged") {
      export
    }
  }
}
`)
	_, err = hostDaggerExec(ctx, t, workdir, "--silent", "query", "--doc", exportQueryPath)
	require.NoError(t, err)
	got, err := os.ReadFile(filepath.Join(workdir, "staged.txt"))
	require.NoError(t, err)
	require.Equal(t, "staged", string(got))
}

// TestHostWorkspaceSparseOverlayDiff verifies that editing an existing host file
// through the overlay reports it as modified (not added) and exports correctly.
// The overlay diffs against a sparse base (only the touched paths are synced from
// the host, never the whole tree), so the touched file's host version must be
// present for the diff to classify the edit as a modification; a broken sparse
// base would misreport the edit as an addition.
func (WorkspaceAPISuite) TestHostWorkspaceSparseOverlayDiff(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	initGitRepo(ctx, t, workdir)
	require.NoError(t, os.WriteFile(filepath.Join(workdir, "existing.txt"), []byte("one\ntwo\nthree\n"), 0o644))

	c := connect(ctx, t, dagger.WithWorkdir(workdir))
	baseID, err := core.NewQuery(c).CurrentWorkspace().ID(ctx)
	require.NoError(t, err)
	query := `query SparseModify($from: ID!) {
  currentWorkspace {
    withNewFile(path: "existing.txt", contents: "one\nCHANGED\nthree\n") {
      withNewFile(path: "brand-new.txt", contents: "new") {
        changes(from: $from) {
          addedPaths
          modifiedPaths
        }
      }
    }
  }
}
`
	out, err := testutil.QueryWithClient[json.RawMessage](c, t, query, &testutil.QueryOptions{
		Variables: map[string]any{"from": baseID},
	})
	require.NoError(t, err)
	require.JSONEq(t, `{
		"currentWorkspace": {
			"withNewFile": {
				"withNewFile": {
					"changes": {
						"addedPaths": ["brand-new.txt"],
						"modifiedPaths": ["existing.txt"]
					}
				}
			}
		}
	}`, string(*out))

	// The host tree is untouched until export.
	sparseGot, err := os.ReadFile(filepath.Join(workdir, "existing.txt"))
	require.NoError(t, err)
	require.Equal(t, "one\ntwo\nthree\n", string(sparseGot))

	exportQueryPath := writeQueryDoc(t, workdir, "sparse-export.graphql", `{
  currentWorkspace {
    withNewFile(path: "existing.txt", contents: "one\nCHANGED\nthree\n") {
      export
    }
  }
}
`)
	_, err = hostDaggerExec(ctx, t, workdir, "--silent", "query", "--doc", exportQueryPath)
	require.NoError(t, err)
	sparseGot, err = os.ReadFile(filepath.Join(workdir, "existing.txt"))
	require.NoError(t, err)
	require.Equal(t, "one\nCHANGED\nthree\n", string(sparseGot))
}

func (WorkspaceAPISuite) TestWorkspaceChangesFrom(ctx context.Context, t *testctx.T) {
	t.Run("keeps cumulative changes for clients that omit the baseline", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		changed := core.NewQuery(c).Directory().
			AsWorkspace().
			WithNewFile("generated.txt", "generated")

		added, err := changed.Changes().AddedPaths(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"generated.txt"}, added)
	})

	t.Run("reports only changes after the explicit baseline", func(ctx context.Context, t *testctx.T) {
		workdir := t.TempDir()
		initGitRepo(ctx, t, workdir)
		require.NoError(t, os.WriteFile(filepath.Join(workdir, "existing.txt"), []byte("before"), 0o644))

		c := connect(ctx, t, dagger.WithWorkdir(workdir))
		base := core.NewQuery(c).CurrentWorkspace()
		initialized := base.
			WithNewFile("scaffold.txt", "scaffold").
			WithNewFile("existing.txt", "initialized")
		generated := initialized.
			WithNewFile("generated.txt", "generated").
			WithoutFile("scaffold.txt")

		changes := generated.Changes(core.WorkspaceChangesOpts{From: initialized})
		added, err := changes.AddedPaths(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"generated.txt"}, added)
		removed, err := changes.RemovedPaths(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"scaffold.txt"}, removed)
		modified, err := changes.ModifiedPaths(ctx)
		require.NoError(t, err)
		require.Empty(t, modified)
	})

	t.Run("works for in-engine workspace values", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		base := core.NewQuery(c).Directory().WithNewFile("existing.txt", "before").AsWorkspace()
		after := base.
			WithNewFile("existing.txt", "after").
			WithNewFile("new.txt", "new")

		changes := after.Changes(core.WorkspaceChangesOpts{From: base})
		added, err := changes.AddedPaths(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"new.txt"}, added)
		modified, err := changes.ModifiedPaths(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"existing.txt"}, modified)
	})

	t.Run("returns paths relative to the receiving workspace cwd", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		base := core.NewQuery(c).Directory().WithNewFile("app/existing.txt", "existing").AsWorkspace(
			core.DirectoryAsWorkspaceOpts{Cwd: "/app"},
		)
		after := base.WithNewFile("generated.txt", "generated")

		added, err := after.Changes(core.WorkspaceChangesOpts{From: base}).AddedPaths(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"generated.txt"}, added)
	})

	t.Run("rejects unrelated host roots", func(ctx context.Context, t *testctx.T) {
		firstDir := t.TempDir()
		secondDir := t.TempDir()
		initGitRepo(ctx, t, firstDir)
		initGitRepo(ctx, t, secondDir)

		c := connect(ctx, t, dagger.WithWorkdir(firstDir))
		first := core.NewQuery(c).CurrentWorkspace()
		second := core.NewQuery(c).Host().Directory(secondDir).AsWorkspace()
		_, err := second.Changes(core.WorkspaceChangesOpts{From: first}).IsEmpty(ctx)
		require.ErrorContains(t, err, "cannot compare workspaces with different host roots")
	})
}

// TestWorkspaceMounts covers Workspace.withMountedDirectory/withMountedFile:
// mounted content is readable and editable through the normal workspace file
// tools (shadowing the source at the mount path, visible in listings above
// it), but stays out of the pending changeset and is never exported, edits
// included.
func (WorkspaceAPISuite) TestWorkspaceMounts(ctx context.Context, t *testctx.T) {
	t.Run("mounted directory reads, listings and changes", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		base := core.NewQuery(c).Directory().
			WithNewFile("base.txt", "base").
			AsWorkspace()
		ws := base.
			WithMountedDirectory(".refs/deps", core.NewQuery(c).Directory().WithNewFile("vendored.txt", "vendored"))

		contents, err := ws.File(".refs/deps/vendored.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "vendored", contents)

		entries, err := ws.Directory(".refs/deps").Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"vendored.txt"}, entries)

		// The mount's parent doesn't exist in the source; the mounted content
		// alone is served, like a container mount materializing its parents.
		entries, err = ws.Directory(".refs").Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"deps/"}, entries)

		// Mounted content shows up in listings above the mount point.
		entries, err = ws.Directory("/").Entries(ctx)
		require.NoError(t, err)
		require.Contains(t, entries, "base.txt")
		require.Contains(t, entries, ".refs/")

		// But it never rides along with the pending changeset.
		isEmpty, err := ws.Changes(core.WorkspaceChangesOpts{From: base}).IsEmpty(ctx)
		require.NoError(t, err)
		require.True(t, isEmpty)
	})

	t.Run("mounted file reads", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		note := core.NewQuery(c).Directory().WithNewFile("note.txt", "mounted note").File("note.txt")
		ws := core.NewQuery(c).Directory().
			WithNewFile("base.txt", "base").
			AsWorkspace().
			WithMountedFile(".refs/note.txt", note)

		contents, err := ws.File(".refs/note.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "mounted note", contents)

		entries, err := ws.Directory(".refs").Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"note.txt"}, entries)
	})

	t.Run("mounts shadow the source", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		ws := core.NewQuery(c).Directory().
			WithNewFile("shadowed/real.txt", "real").
			AsWorkspace().
			WithMountedDirectory("shadowed", core.NewQuery(c).Directory().WithNewFile("vendored.txt", "vendored"))

		entries, err := ws.Directory("shadowed").Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"vendored.txt"}, entries)
	})

	t.Run("mounted content is writable but never pending", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		base := core.NewQuery(c).Directory().
			WithNewFile("base.txt", "base").
			AsWorkspace()
		mounted := base.
			WithMountedDirectory(".refs/deps", core.NewQuery(c).Directory().
				WithNewFile("vendored.txt", "vendored").
				WithNewFile("old.txt", "old").
				WithNewFile("sub/nested.txt", "nested"))

		ws := mounted.
			WithNewFile(".refs/deps/new.txt", "new").
			WithFile(".refs/deps/copied.txt", core.NewQuery(c).Directory().WithNewFile("f", "copied").File("f")).
			WithDirectory(".refs/deps/merged", core.NewQuery(c).Directory().WithNewFile("m.txt", "merged")).
			WithNewDirectory(".refs/deps/sub", core.NewQuery(c).Directory().WithNewFile("replaced.txt", "replaced")).
			WithoutFile(".refs/deps/old.txt")

		for name, want := range map[string]string{
			".refs/deps/vendored.txt":     "vendored",
			".refs/deps/new.txt":          "new",
			".refs/deps/copied.txt":       "copied",
			".refs/deps/merged/m.txt":     "merged",
			".refs/deps/sub/replaced.txt": "replaced",
		} {
			got, err := ws.File(name).Contents(ctx)
			require.NoError(t, err, name)
			require.Equal(t, want, got, name)
		}
		for _, gone := range []string{".refs/deps/old.txt", ".refs/deps/sub/nested.txt"} {
			_, err := ws.File(gone).Contents(ctx)
			require.Error(t, err, gone)
		}

		// Mount edits are not pending changes, against either base.
		for _, from := range []*core.Workspace{base, mounted} {
			isEmpty, err := ws.Changes(core.WorkspaceChangesOpts{From: from}).IsEmpty(ctx)
			require.NoError(t, err)
			require.True(t, isEmpty)
		}
		isEmpty, err := ws.Changes().IsEmpty(ctx)
		require.NoError(t, err)
		require.True(t, isEmpty)

		// Removing beneath the mount works; the mount point itself is
		// withoutMount's job.
		_, err = ws.WithoutDirectory(".refs/deps/merged").File(".refs/deps/merged/m.txt").Contents(ctx)
		require.Error(t, err)
		_, err = ws.WithoutDirectory(".refs/deps").File(".refs/deps/new.txt").Contents(ctx)
		require.ErrorContains(t, err, "is a mount point and cannot be removed; use withoutMount")
	})

	t.Run("edits resolve into a mount from the cwd", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		ws := core.NewQuery(c).Directory().
			WithNewFile("src/main.txt", "main").
			AsWorkspace().
			WithMountedDirectory("deps", core.NewQuery(c).Directory().WithNewFile("lib.txt", "lib")).
			WithWorkdir("src").
			WithNewFile("../deps/from-src.txt", "from src").
			WithWorkdir("deps").
			WithNewFile("here.txt", "here").
			WithoutFiles([]string{"lib.txt", "../src/main.txt"})

		got, err := ws.File("/deps/from-src.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "from src", got)
		got, err = ws.File("here.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "here", got)
		_, err = ws.File("/deps/lib.txt").Contents(ctx)
		require.Error(t, err)

		// withoutFiles spanned both trees: only the root's removal is
		// pending.
		paths, err := ws.WithWorkdir(".").Changes().RemovedPaths(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"src/main.txt"}, paths)
		added, err := ws.WithWorkdir(".").Changes().AddedPaths(ctx)
		require.NoError(t, err)
		require.Empty(t, added)
	})

	t.Run("a changeset spanning a mount", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		base := core.NewQuery(c).Directory().
			WithNewFile("base.txt", "base").
			AsWorkspace().
			WithMountedDirectory("deps", core.NewQuery(c).Directory().WithNewFile("lib.txt", "lib"))
		before := base.Directory("/")
		after := before.
			WithNewFile("base.txt", "edited base").
			WithNewFile("deps/lib.txt", "edited lib").
			WithNewFile("deps/added.txt", "added")
		ws := base.WithChanges(after.Changes(before))

		for name, want := range map[string]string{
			"base.txt":       "edited base",
			"deps/lib.txt":   "edited lib",
			"deps/added.txt": "added",
		} {
			got, err := ws.File(name).Contents(ctx)
			require.NoError(t, err, name)
			require.Equal(t, want, got, name)
		}
		modified, err := ws.Changes().ModifiedPaths(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"base.txt"}, modified)
		added, err := ws.Changes().AddedPaths(ctx)
		require.NoError(t, err)
		require.Empty(t, added)

		// Entirely within the mount: nothing pending at all.
		inMount := before.WithNewFile("deps/only.txt", "only")
		ws = base.WithChanges(inMount.Changes(before))
		got, err := ws.File("deps/only.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "only", got)
		isEmpty, err := ws.Changes().IsEmpty(ctx)
		require.NoError(t, err)
		require.True(t, isEmpty)

		// Removing the mount point is refused.
		_, err = base.WithChanges(before.WithoutDirectory("deps").Changes(before)).File("base.txt").Contents(ctx)
		require.ErrorContains(t, err, "is a mount point and cannot be removed")
	})

	t.Run("mounting over the workspace root is rejected", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		base := core.NewQuery(c).Directory().AsWorkspace()
		_, err := base.
			WithMountedDirectory(".", core.NewQuery(c).Directory().WithNewFile("vendored.txt", "vendored")).
			Changes(core.WorkspaceChangesOpts{From: base}).IsEmpty(ctx)
		require.ErrorContains(t, err, "cannot mount over the workspace root")
	})

	t.Run("host workspace reads mounted content", func(ctx context.Context, t *testctx.T) {
		workdir := t.TempDir()
		initGitRepo(ctx, t, workdir)
		require.NoError(t, os.WriteFile(filepath.Join(workdir, "base.txt"), []byte("base"), 0o644))

		out, err := hostDaggerExec(ctx, t, workdir, "script", "-c",
			`current-workspace | with-mounted-directory .refs/deps $(directory | with-new-file vendored.txt "vendored") | file .refs/deps/vendored.txt | contents`)
		require.NoError(t, err)
		require.Contains(t, string(out), "vendored")

		// The .refs parent exists only through the mount, never on the host.
		out, err = hostDaggerExec(ctx, t, workdir, "script", "-c",
			`current-workspace | with-mounted-directory .refs/deps $(directory | with-new-file vendored.txt "vendored") | directory .refs | entries`)
		require.NoError(t, err)
		require.Contains(t, string(out), "deps")
		_, err = os.Stat(filepath.Join(workdir, ".refs"))
		require.ErrorIs(t, err, os.ErrNotExist)
	})

	t.Run("export skips mounts and their edits", func(ctx context.Context, t *testctx.T) {
		workdir := t.TempDir()
		initGitRepo(ctx, t, workdir)
		require.NoError(t, os.WriteFile(filepath.Join(workdir, "base.txt"), []byte("base"), 0o644))

		_, err := hostDaggerExec(ctx, t, workdir, "script", "-c",
			`current-workspace | with-mounted-directory .refs/deps $(directory | with-new-file vendored.txt "vendored") | with-new-file .refs/deps/edited.txt "edited" | with-new-file staged.txt "staged" | export`)
		require.NoError(t, err)

		got, err := os.ReadFile(filepath.Join(workdir, "staged.txt"))
		require.NoError(t, err)
		require.Equal(t, "staged", string(got))
		_, err = os.Stat(filepath.Join(workdir, ".refs"))
		require.ErrorIs(t, err, os.ErrNotExist)
	})

	t.Run("host workspace edits mounted content in the engine", func(ctx context.Context, t *testctx.T) {
		workdir := t.TempDir()
		initGitRepo(ctx, t, workdir)
		require.NoError(t, os.WriteFile(filepath.Join(workdir, "base.txt"), []byte("base"), 0o644))

		c := connect(ctx, t, dagger.WithWorkdir(workdir))
		ws := core.NewQuery(c).CurrentWorkspace().
			WithMountedDirectory(".refs/deps", core.NewQuery(c).Directory().WithNewFile("vendored.txt", "vendored")).
			WithNewFile(".refs/deps/vendored.txt", "edited").
			WithNewFile("base.txt", "edited base")
		got, err := ws.File(".refs/deps/vendored.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "edited", got)
		modified, err := ws.Changes().ModifiedPaths(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"base.txt"}, modified)
		added, err := ws.Changes().AddedPaths(ctx)
		require.NoError(t, err)
		require.Empty(t, added)
		_, err = os.Stat(filepath.Join(workdir, ".refs"))
		require.ErrorIs(t, err, os.ErrNotExist)
	})
}

func (WorkspaceAPISuite) TestWorkspaceWithoutMount(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := core.NewQuery(c).Directory().
		WithNewFile("deps/source.txt", "source").
		WithNewFile("note.txt", "source note").
		AsWorkspace()
	overlay := base.WithNewFile("deps/pending.txt", "pending")
	mounted := overlay.
		WithMountedDirectory("deps", core.NewQuery(c).Directory().WithNewFile("mounted.txt", "mounted")).
		WithMountedDirectory("deps/nested", core.NewQuery(c).Directory().WithNewFile("nested.txt", "nested")).
		WithMountedDirectory("deps-other", core.NewQuery(c).Directory().WithNewFile("sibling.txt", "sibling")).
		WithMountedFile("note.txt", core.NewQuery(c).Directory().WithNewFile("note.txt", "mounted note").File("note.txt"))

	t.Run("directory restores source and pending changes", func(ctx context.Context, t *testctx.T) {
		ws := mounted.WithoutMount("deps")
		entries, err := ws.Directory("deps").Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"pending.txt", "source.txt"}, entries)
		contents, err := ws.File("deps/source.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "source", contents)
		contents, err = ws.File("deps/pending.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "pending", contents)
		empty, err := ws.Changes(core.WorkspaceChangesOpts{From: overlay}).IsEmpty(ctx)
		require.NoError(t, err)
		require.True(t, empty)
		// Both the removed mount and nested mount are writable again.
		contents, err = ws.WithNewFile("deps/nested/new.txt", "new").File("deps/nested/new.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "new", contents)
		contents, err = ws.File("deps-other/sibling.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "sibling", contents)
		// Writes under the remaining mount land in it.
		contents, err = ws.WithNewFile("deps-other/new.txt", "mounted edit").File("deps-other/new.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "mounted edit", contents)
		// Unmounting does not mutate the original workspace.
		contents, err = mounted.File("deps/nested/nested.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "nested", contents)
	})

	t.Run("file restores source", func(ctx context.Context, t *testctx.T) {
		ws := mounted.WithoutMount("note.txt")
		contents, err := ws.File("note.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "source note", contents)
		contents, err = ws.WithNewFile("note.txt", "edited").File("note.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "edited", contents)
	})

	t.Run("paths resolve from cwd", func(ctx context.Context, t *testctx.T) {
		for _, path := range []string{"./nested/..", "../deps", "/deps"} {
			entries, err := mounted.WithWorkdir("deps").WithoutMount(path).Directory(".").Entries(ctx)
			require.NoError(t, err)
			require.Equal(t, []string{"pending.txt", "source.txt"}, entries)
		}
		_, err := mounted.WithoutMount("../outside").Directory("/").Entries(ctx)
		require.ErrorContains(t, err, "escapes workspace root")
	})

	t.Run("root removes all mounts", func(ctx context.Context, t *testctx.T) {
		for _, path := range []string{"/", "."} {
			ws := mounted.WithoutMount(path)
			entries, err := ws.Directory("/").Entries(ctx)
			require.NoError(t, err)
			require.Equal(t, []string{"deps/", "note.txt"}, entries)
			contents, err := ws.File("note.txt").Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, "source note", contents)
		}
	})

	t.Run("ancestor removes mounts beneath it", func(ctx context.Context, t *testctx.T) {
		ws := base.
			WithMountedDirectory("refs/a", core.NewQuery(c).Directory().WithNewFile("a.txt", "a")).
			WithMountedFile("refs/b.txt", core.NewQuery(c).Directory().WithNewFile("b.txt", "b").File("b.txt")).
			WithoutMount("refs")
		entries, err := ws.Directory("/").Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"deps/", "note.txt"}, entries)
	})

	t.Run("missing mount is a no-op", func(ctx context.Context, t *testctx.T) {
		for _, ws := range []*core.Workspace{base, mounted} {
			before, err := ws.Directory("/").Entries(ctx)
			require.NoError(t, err)
			after, err := ws.WithoutMount("missing").Directory("/").Entries(ctx)
			require.NoError(t, err)
			require.Equal(t, before, after)
		}
		contents, err := base.WithoutMount("note.txt").File("note.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "source note", contents)
	})
}

// TestWorkspaceMountsSearchGlobFindUp verifies that Workspace.search,
// Workspace.glob, and Workspace.findUp observe mounted content the same way
// Workspace.file and Workspace.directory do: mounted paths surface in results
// (including mount points whose parents exist only through the mount) and
// shadow the source at and under the mount point, on both value and
// host-backed workspaces.
func (WorkspaceAPISuite) TestWorkspaceMountsSearchGlobFindUp(ctx context.Context, t *testctx.T) {
	// valueWorkspace mounts content at .refs/deps (whose parents exist only
	// through the mount) and over the source directory shadowed/.
	valueWorkspace := func(c *dagger.Client) *core.Workspace {
		return core.NewQuery(c).Directory().
			WithNewFile("src/hay.txt", "needle in source\n").
			WithNewFile("shadowed/real.txt", "needle shadowed\n").
			AsWorkspace().
			WithMountedDirectory(".refs/deps", core.NewQuery(c).Directory().WithNewFile("vendored.txt", "needle vendored\n")).
			WithMountedDirectory("shadowed", core.NewQuery(c).Directory().WithNewFile("mounted.txt", "needle mounted\n"))
	}

	searchFilePaths := func(ctx context.Context, t *testctx.T, results []core.SearchResult) []string {
		t.Helper()
		paths := make([]string, 0, len(results))
		for _, r := range results {
			p, err := r.FilePath(ctx)
			require.NoError(t, err)
			paths = append(paths, p)
		}
		return paths
	}

	t.Run("value workspace search", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		results, err := valueWorkspace(c).Search(ctx, "needle", core.WorkspaceSearchOpts{Literal: true})
		require.NoError(t, err)
		paths := searchFilePaths(ctx, t, results)
		require.Contains(t, paths, "src/hay.txt")
		require.Contains(t, paths, ".refs/deps/vendored.txt", "mounted content must be searchable")
		require.Contains(t, paths, "shadowed/mounted.txt", "content mounted over a source directory must be searchable")
		require.NotContains(t, paths, "shadowed/real.txt", "mounts must shadow the source in search results")
	})

	t.Run("value workspace search scoped to a mounted path", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		results, err := valueWorkspace(c).Search(ctx, "needle", core.WorkspaceSearchOpts{
			Literal: true,
			Paths:   []string{"shadowed"},
		})
		require.NoError(t, err)
		paths := searchFilePaths(ctx, t, results)
		require.Equal(t, []string{"shadowed/mounted.txt"}, paths)
	})

	t.Run("value workspace search scoped to a path existing only through a mount", func(ctx context.Context, t *testctx.T) {
		// Regression test: .refs/deps exists in no source tree, only in the
		// mounts tree. Passing it to ripgrep as a path operand against the
		// source rootfs hard-errored the whole search.
		c := connect(ctx, t)
		results, err := valueWorkspace(c).Search(ctx, "needle", core.WorkspaceSearchOpts{
			Literal: true,
			Paths:   []string{".refs/deps"},
		})
		require.NoError(t, err)
		paths := searchFilePaths(ctx, t, results)
		require.Equal(t, []string{".refs/deps/vendored.txt"}, paths)
	})

	t.Run("value workspace search scoped to source and mount paths", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		results, err := valueWorkspace(c).Search(ctx, "needle", core.WorkspaceSearchOpts{
			Literal: true,
			Paths:   []string{"src", ".refs/deps"},
		})
		require.NoError(t, err)
		paths := searchFilePaths(ctx, t, results)
		require.Equal(t, []string{".refs/deps/vendored.txt", "src/hay.txt"}, paths)
	})

	t.Run("value workspace search scoped to a mount point ancestor", func(ctx context.Context, t *testctx.T) {
		// .refs exists in the workspace view only because the mount at
		// .refs/deps materializes its parents; scoping to it must not error.
		c := connect(ctx, t)
		results, err := valueWorkspace(c).Search(ctx, "needle", core.WorkspaceSearchOpts{
			Literal: true,
			Paths:   []string{".refs"},
		})
		require.NoError(t, err)
		paths := searchFilePaths(ctx, t, results)
		require.Equal(t, []string{".refs/deps/vendored.txt"}, paths)
	})

	t.Run("value workspace search keeps source content under a mount ancestor", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		results, err := valueWorkspace(c).
			WithNewFile(".refs/local.txt", "needle in source\n").
			Search(ctx, "needle", core.WorkspaceSearchOpts{
				Literal: true,
				Paths:   []string{".refs"},
			})
		require.NoError(t, err)
		require.Equal(t, []string{".refs/deps/vendored.txt", ".refs/local.txt"}, searchFilePaths(ctx, t, results))
	})

	t.Run("value workspace search scoped to a mounted file", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		results, err := core.NewQuery(c).Directory().AsWorkspace().
			WithMountedFile("refs/note.txt", core.NewQuery(c).Directory().WithNewFile("note.txt", "needle in mount\n").File("note.txt")).
			Search(ctx, "needle", core.WorkspaceSearchOpts{
				Literal: true,
				Paths:   []string{"refs/note.txt"},
			})
		require.NoError(t, err)
		require.Equal(t, []string{"refs/note.txt"}, searchFilePaths(ctx, t, results))
	})

	t.Run("value workspace search still rejects nonexistent paths", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		_, err := valueWorkspace(c).Search(ctx, "needle", core.WorkspaceSearchOpts{
			Literal: true,
			Paths:   []string{"no/such/dir"},
		})
		require.Error(t, err, "a path missing from both the source and the mounts must still error")
	})

	t.Run("value workspace search with a large mount", func(ctx context.Context, t *testctx.T) {
		// The mounts are searched whole, their results filtered by the
		// requested paths: the search budget must count only what's kept,
		// and the limit must apply to them too.
		c := connect(ctx, t)
		big := core.NewQuery(c).Container().From(alpineImage).
			WithExec([]string{"sh", "-c", `mkdir /d && cd /d && awk 'BEGIN {
  for (f = 0; f < 200; f++)
    for (l = 0; l < 100; l++)
      printf "line %d of file %d: needle\n", l, f > ("f" f ".txt")
}'`}).
			Directory("/d")
		ws := valueWorkspace(c).WithMountedDirectory("mnt/big", big)

		_, err := ws.Search(ctx, "needle", core.WorkspaceSearchOpts{Literal: true})
		requireErrOut(t, err, "search matched more than 10000 lines")

		results, err := ws.Search(ctx, "needle", core.WorkspaceSearchOpts{Literal: true, Limit: 5})
		require.NoError(t, err)
		require.Len(t, results, 5)

		results, err = ws.Search(ctx, "needle", core.WorkspaceSearchOpts{Literal: true, Paths: []string{"src"}})
		require.NoError(t, err)
		require.Equal(t, []string{"src/hay.txt"}, searchFilePaths(ctx, t, results))

		results, err = ws.Search(ctx, "needle", core.WorkspaceSearchOpts{Literal: true, Paths: []string{"mnt/big/f7.txt"}})
		require.NoError(t, err)
		require.Len(t, results, 100)
	})

	t.Run("value workspace glob", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		matches, err := valueWorkspace(c).Glob(ctx, "**/*.txt")
		require.NoError(t, err)
		require.Contains(t, matches, "src/hay.txt")
		require.Contains(t, matches, ".refs/deps/vendored.txt", "mounted content must be globbable")
		require.Contains(t, matches, "shadowed/mounted.txt")
		require.NotContains(t, matches, "shadowed/real.txt", "mounts must shadow the source in glob results")
	})

	t.Run("value workspace findUp", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		ws := valueWorkspace(c)

		found, err := ws.FindUp(ctx, "vendored.txt", core.WorkspaceFindUpOpts{From: ".refs/deps"})
		require.NoError(t, err)
		require.Equal(t, "/.refs/deps/vendored.txt", found, "mounted content must be findable")

		// A mount point is findable as a directory even though its parents
		// exist only through the mount.
		found, err = ws.FindUp(ctx, "deps", core.WorkspaceFindUpOpts{From: ".refs"})
		require.NoError(t, err)
		require.Equal(t, "/.refs/deps", found)

		// The walk falls back to the source on its way up out of the mount.
		found, err = ws.FindUp(ctx, "src", core.WorkspaceFindUpOpts{From: ".refs/deps"})
		require.NoError(t, err)
		require.Equal(t, "/src", found)

		found, err = ws.FindUp(ctx, "mounted.txt", core.WorkspaceFindUpOpts{From: "shadowed"})
		require.NoError(t, err)
		require.Equal(t, "/shadowed/mounted.txt", found)

		found, err = ws.FindUp(ctx, "real.txt", core.WorkspaceFindUpOpts{From: "shadowed"})
		require.NoError(t, err)
		require.Empty(t, found, "sources shadowed by a mount must not resurface")
	})

	t.Run("host workspace", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		// Mount sources are engine-side directories, so their IDs load in
		// the nested session.
		depsID, err := core.NewQuery(c).Directory().WithNewFile("vendored.txt", "needle vendored\n").ID(ctx)
		require.NoError(t, err)
		shadowID, err := core.NewQuery(c).Directory().WithNewFile("mounted.txt", "needle mounted\n").ID(ctx)
		require.NoError(t, err)

		base := workspaceBase(t, c).
			// The base image only has BusyBox grep; install ripgrep so the
			// client-side search runs its primary code path.
			WithExec([]string{"apk", "add", "ripgrep"}).
			WithNewFile("hay.txt", "needle in host\n").
			WithNewFile("shadowed/real.txt", "needle shadowed\n")

		mountedQuery := func(t *testctx.T, body string) map[string]any {
			t.Helper()
			out, err := base.With(daggerQuery(fmt.Sprintf(`{
				currentWorkspace {
					withMountedDirectory(path: ".refs/deps", source: %q) {
						withMountedDirectory(path: "shadowed", source: %q) {
							%s
						}
					}
				}
			}`, depsID, shadowID, body))).Stdout(ctx)
			require.NoError(t, err)
			var payload map[string]any
			require.NoError(t, json.Unmarshal([]byte(out), &payload))
			result := payload
			for _, key := range []string{"currentWorkspace", "withMountedDirectory", "withMountedDirectory"} {
				result = result[key].(map[string]any)
			}
			return result
		}

		t.Run("search sees mounts and shadows the host", func(ctx context.Context, t *testctx.T) {
			got := mountedQuery(t, `search(pattern: "needle", literal: true) { filePath }`)
			paths := []string{}
			for _, raw := range got["search"].([]any) {
				paths = append(paths, raw.(map[string]any)["filePath"].(string))
			}
			require.Contains(t, paths, "hay.txt")
			require.Contains(t, paths, ".refs/deps/vendored.txt")
			require.Contains(t, paths, "shadowed/mounted.txt")
			require.NotContains(t, paths, "shadowed/real.txt")
		})

		t.Run("search scoped to a path existing only through a mount", func(ctx context.Context, t *testctx.T) {
			// Regression test: .refs/deps exists only in the mounts tree, never
			// on the host. Passing it to the client-side ripgrep as a path
			// operand hard-errored the whole search.
			got := mountedQuery(t, `search(pattern: "needle", literal: true, paths: [".refs/deps"]) { filePath }`)
			paths := []string{}
			for _, raw := range got["search"].([]any) {
				paths = append(paths, raw.(map[string]any)["filePath"].(string))
			}
			require.Equal(t, []string{".refs/deps/vendored.txt"}, paths)
		})

		t.Run("search scoped to a mount point ancestor", func(ctx context.Context, t *testctx.T) {
			got := mountedQuery(t, `search(pattern: "needle", literal: true, paths: [".refs"]) { filePath }`)
			paths := []string{}
			for _, raw := range got["search"].([]any) {
				paths = append(paths, raw.(map[string]any)["filePath"].(string))
			}
			require.Equal(t, []string{".refs/deps/vendored.txt"}, paths)
		})

		t.Run("search scoped to host and mount paths", func(ctx context.Context, t *testctx.T) {
			got := mountedQuery(t, `search(pattern: "needle", literal: true, paths: ["hay.txt", ".refs/deps"]) { filePath }`)
			paths := []string{}
			for _, raw := range got["search"].([]any) {
				paths = append(paths, raw.(map[string]any)["filePath"].(string))
			}
			require.Equal(t, []string{".refs/deps/vendored.txt", "hay.txt"}, paths)
		})

		t.Run("glob sees mounts and shadows the host", func(ctx context.Context, t *testctx.T) {
			got := mountedQuery(t, `glob(pattern: "**/*.txt")`)
			require.Contains(t, got["glob"], ".refs/deps/vendored.txt")
			require.Contains(t, got["glob"], "shadowed/mounted.txt")
			require.NotContains(t, got["glob"], "shadowed/real.txt")
		})

		t.Run("findUp sees mounts and shadows the host", func(ctx context.Context, t *testctx.T) {
			got := mountedQuery(t, `findUp(name: "vendored.txt", from: ".refs/deps")`)
			require.Equal(t, "/.refs/deps/vendored.txt", got["findUp"])

			got = mountedQuery(t, `findUp(name: "real.txt", from: "shadowed")`)
			require.Nil(t, got["findUp"], "sources shadowed by a mount must not resurface")
		})
	})
}

func (WorkspaceAPISuite) TestHostWorkspaceExportFromGitWorktree(ctx context.Context, t *testctx.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	worktreeDir := filepath.Join(tmp, "worktree")
	initGitRepo(ctx, t, repoDir)
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, "base.txt"), []byte("base"), 0o644))
	runGit(ctx, t, repoDir, "add", ".")
	runGit(ctx, t, repoDir, "commit", "-m", "initial")
	runGit(ctx, t, repoDir, "worktree", "add", worktreeDir, "HEAD")

	exportQueryPath := writeQueryDoc(t, worktreeDir, "worktree-export.graphql", `{
  currentWorkspace {
    withNewFile(path: "staged.txt", contents: "staged") {
      export
    }
  }
}
`)
	_, err := hostDaggerExec(ctx, t, worktreeDir, "--silent", "query", "--doc", exportQueryPath)
	require.NoError(t, err)
	got, err := os.ReadFile(filepath.Join(worktreeDir, "staged.txt"))
	require.NoError(t, err)
	require.Equal(t, "staged", string(got))
}

// TestWorkspaceExportStaysOnCurrentClient locks in the Workspace.export
// contract from dagger/dagger#14007: a module handed the caller's workspace
// cannot use that workspace as a default destination on the caller's host.
func (WorkspaceAPISuite) TestWorkspaceExportStaysOnCurrentClient(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	initGitRepo(ctx, t, workdir)
	moduleDir := filepath.Join(workdir, "sandbox")
	copyTestdataFixture(ctx, t, moduleDir, "modules", "go", "workspace-export-sandbox")

	out, err := hostDaggerOutput(ctx, t, workdir, "--silent", "call", "-m", "./sandbox", "try-export")
	require.NoError(t, err, string(out))
	require.Equal(t, "refused", strings.TrimSpace(string(out)),
		"an inherited workspace is not a default export destination on the calling client")

	_, err = os.Stat(filepath.Join(workdir, "sneaky.txt"))
	require.ErrorIs(t, err, os.ErrNotExist,
		"a module must not write to its caller's workspace through Workspace.export")
}

func (WorkspaceAPISuite) TestWorkspaceExportToStaysOnCurrentClient(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	initGitRepo(ctx, t, workdir)
	moduleDir := filepath.Join(workdir, "sandbox")
	copyTestdataFixture(ctx, t, moduleDir, "modules", "go", "workspace-export-sandbox")
	runGit(ctx, t, workdir, "add", ".")
	runGit(ctx, t, workdir, "commit", "-m", "initial")
	out, err := hostDaggerOutput(ctx, t, workdir, "--silent", "call", "-m", "./sandbox", "try-export-to")
	require.NoError(t, err, string(out))
	require.Equal(t, "refused", strings.TrimSpace(string(out)))
	_, err = os.Stat(filepath.Join(workdir, "sneaky.txt"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

// TestHostWorkspaceGitLog covers workspace.git.head.log against a host
// checkout: the workspace's git ref is an ordinary GitRef, so it lists commits
// like any other.
func (WorkspaceAPISuite) TestHostWorkspaceGitLog(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	initGitRepo(ctx, t, workdir)
	require.NoError(t, os.WriteFile(filepath.Join(workdir, "base.txt"), []byte("base"), 0o644))
	runGit(ctx, t, workdir, "add", ".")
	runGit(ctx, t, workdir, "commit", "-m", "initial")
	require.NoError(t, os.WriteFile(filepath.Join(workdir, "base.txt"), []byte("more"), 0o644))
	runGit(ctx, t, workdir, "commit", "-am", "second")

	queryPath := writeQueryDoc(t, workdir, "git-log.graphql", `{
  currentWorkspace {
    git {
      head {
        log {
          messageHeadline
          authorEmail
          tree {
            file(path: "base.txt") {
              contents
            }
          }
        }
      }
    }
  }
}
`)
	out, err := hostDaggerOutput(ctx, t, workdir, "--silent", "query", "--doc", queryPath)
	require.NoError(t, err)

	var got struct {
		CurrentWorkspace struct {
			Git struct {
				Head struct {
					Log []struct {
						MessageHeadline string `json:"messageHeadline"`
						AuthorEmail     string `json:"authorEmail"`
						Tree            struct {
							File struct {
								Contents string `json:"contents"`
							} `json:"file"`
						} `json:"tree"`
					} `json:"log"`
				} `json:"head"`
			} `json:"git"`
		} `json:"currentWorkspace"`
	}
	require.NoError(t, json.Unmarshal(out, &got))

	log := got.CurrentWorkspace.Git.Head.Log
	require.Len(t, log, 2)
	require.Equal(t, "second", log[0].MessageHeadline)
	require.Equal(t, "initial", log[1].MessageHeadline)
	require.Equal(t, "dagger@example.com", log[0].AuthorEmail)

	// a log entry is a full GitCommit, so it checks out the tree as of that
	// commit, not as of HEAD
	require.Equal(t, "more", log[0].Tree.File.Contents)
	require.Equal(t, "base", log[1].Tree.File.Contents)
}

func runGit(ctx context.Context, t *testctx.T, dir string, args ...string) {
	t.Helper()

	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
}

func (WorkspaceAPISuite) TestWorkspaceConfigBuildersStageOverlay(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	initGitRepo(ctx, t, workdir)

	c := connect(ctx, t, dagger.WithWorkdir(workdir))
	baseID, err := core.NewQuery(c).CurrentWorkspace().ID(ctx)
	require.NoError(t, err)
	query := `query ConfigBuilders($from: ID!) {
  currentWorkspace {
    withConfigValue(key: "modules.demo.source", value: "./demo") {
      withConfigEnv(name: "dev") {
        configFile
        changes(from: $from) {
          isEmpty
          addedPaths
        }
        file(path: "dagger.toml") {
          contents
        }
      }
    }
  }
}
`
	out, err := testutil.QueryWithClient[json.RawMessage](c, t, query, &testutil.QueryOptions{
		Variables: map[string]any{"from": baseID},
	})
	require.NoError(t, err)

	var got struct {
		CurrentWorkspace struct {
			WithConfigValue struct {
				WithConfigEnv struct {
					ConfigFile string `json:"configFile"`
					Changes    struct {
						IsEmpty    bool     `json:"isEmpty"`
						AddedPaths []string `json:"addedPaths"`
					} `json:"changes"`
					File struct {
						Contents string `json:"contents"`
					} `json:"file"`
				} `json:"withConfigEnv"`
			} `json:"withConfigValue"`
		} `json:"currentWorkspace"`
	}
	require.NoError(t, json.Unmarshal(*out, &got))
	staged := got.CurrentWorkspace.WithConfigValue.WithConfigEnv
	require.Equal(t, "dagger.toml", staged.ConfigFile)
	require.False(t, staged.Changes.IsEmpty)
	require.Equal(t, []string{"dagger.toml"}, staged.Changes.AddedPaths)
	require.Contains(t, staged.File.Contents, `[modules.demo]`)
	require.Contains(t, staged.File.Contents, `source = "./demo"`)
	require.Contains(t, staged.File.Contents, `[env.dev]`)

	_, err = os.Stat(filepath.Join(workdir, "dagger.toml"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func (WorkspaceAPISuite) TestWorkspaceBuilderExportPreservesCommentsAndFullOverlay(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	initGitRepo(ctx, t, workdir)
	require.NoError(t, os.WriteFile(filepath.Join(workdir, "dagger.toml"), []byte(`# keep this comment
[modules.demo]
source = "./demo"
`), 0o644))

	queryPath := writeQueryDoc(t, workdir, "builder-export.graphql", `{
  currentWorkspace {
    withConfigValue(key: "modules.demo.settings.message", value: "hello") {
      withNewFile(path: "generated.txt", contents: "generated") {
        export
      }
    }
  }
}
`)
	_, err := hostDaggerExec(ctx, t, workdir, "--silent", "query", "--doc", queryPath)
	require.NoError(t, err)

	config, err := os.ReadFile(filepath.Join(workdir, "dagger.toml"))
	require.NoError(t, err)
	require.Contains(t, string(config), "# keep this comment")
	require.Contains(t, string(config), `message = "hello"`)
	generated, err := os.ReadFile(filepath.Join(workdir, "generated.txt"))
	require.NoError(t, err)
	require.Equal(t, "generated", string(generated))
}

func (WorkspaceAPISuite) TestSyntheticWorkspaceModuleBuildersUseWorkspaceSnapshot(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	workspaceID, err := core.NewQuery(c).Directory().
		WithNewFile("modules/demo/dagger.json", `{
  "name": "demo",
  "engineVersion": "latest",
  "sdk": {"source": "go"},
  "source": "."
}`).
		WithNewFile("modules/demo/main.go", "package main\n\ntype Demo struct{}\n").
		AsWorkspace().
		ID(ctx)
	require.NoError(t, err)

	var got struct {
		Node struct {
			WithModule struct {
				ConfigFile string `json:"configFile"`
				Changes    struct {
					AddedPaths []string `json:"addedPaths"`
				} `json:"changes"`
				Module struct {
					Name   string `json:"name"`
					Source string `json:"source"`
				} `json:"module"`
				WithUpdatedLock struct {
					Changes struct {
						AddedPaths []string `json:"addedPaths"`
					} `json:"changes"`
					Lock struct {
						Contents string `json:"contents"`
					} `json:"lock"`
				} `json:"withUpdatedLock"`
				WithoutModule struct {
					Modules []struct {
						Name string `json:"name"`
					} `json:"modules"`
					Config struct {
						Contents string `json:"contents"`
					} `json:"config"`
				} `json:"withoutModule"`
			} `json:"withModule"`
		} `json:"node"`
	}
	err = c.Do(ctx, &dagger.Request{
		Query: `query SyntheticWorkspaceModuleBuilders($workspace: ID!) {
  node(id: $workspace) {
    ... on Workspace {
      withModule(ref: "./modules/demo") {
        configFile
        changes(from: $workspace) { addedPaths }
        module(name: "demo") { name source }
        withUpdatedLock {
          changes(from: $workspace) { addedPaths }
          lock: file(path: "dagger.lock") { contents }
        }
        withoutModule(name: "demo") {
          modules { name }
          config: file(path: "dagger.toml") { contents }
        }
      }
    }
  }
}`,
		Variables: map[string]any{"workspace": workspaceID},
	}, &dagger.Response{Data: &got})
	require.NoError(t, err)
	require.Equal(t, "dagger.toml", got.Node.WithModule.ConfigFile)
	require.Equal(t, []string{"dagger.toml"}, got.Node.WithModule.Changes.AddedPaths)
	require.Equal(t, "demo", got.Node.WithModule.Module.Name)
	require.Equal(t, "modules/demo", got.Node.WithModule.Module.Source)
	require.ElementsMatch(t, []string{"dagger.lock", "dagger.toml"}, got.Node.WithModule.WithUpdatedLock.Changes.AddedPaths)
	require.Empty(t, got.Node.WithModule.WithUpdatedLock.Lock.Contents)
	require.Empty(t, got.Node.WithModule.WithoutModule.Modules)
	require.NotContains(t, got.Node.WithModule.WithoutModule.Config.Contents, "modules.demo")
}

func (WorkspaceAPISuite) TestAbsoluteModuleRefInsideLocalWorkspaceUsesOverlaySnapshot(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	initGitRepo(ctx, t, workdir)
	c := connect(ctx, t, dagger.WithWorkdir(workdir))

	ws := core.NewQuery(c).CurrentWorkspace()
	updated := ws.
		WithNewFile("modules/demo/dagger.json", `{
  "name": "demo",
  "engineVersion": "latest",
  "sdk": {"source": "go"},
  "source": "."
}`).
		WithNewFile("modules/demo/main.go", "package main\n\ntype Demo struct{}\n").
		WithModule(filepath.Join(workdir, "modules", "demo"))

	name, err := updated.Module("demo").Name(ctx)
	require.NoError(t, err)
	require.Equal(t, "demo", name)
	added, err := updated.Changes(core.WorkspaceChangesOpts{From: ws}).AddedPaths(ctx)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"dagger.toml", "modules/", "modules/demo/", "modules/demo/dagger.json", "modules/demo/main.go"}, added)

	_, err = os.Stat(filepath.Join(workdir, "modules", "demo", "dagger.json"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

// A local install is explicit and must work under an ignore rule. Unrelated
// ignored host content must still be pruned before filesync walks it.
func (WorkspaceAPISuite) TestLocalModuleInstallDoesNotUploadGitignoredFiles(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	depDir := filepath.Join(workdir, "dep")
	require.NoError(t, os.MkdirAll(depDir, 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(depDir, "entrypoint"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(depDir, "dagger-module.toml"), []byte(`name = "dep"
[entrypoint]
kind = "dang"
source = "./entrypoint"
`), 0644))
	// The entrypoint runs during install. Inspect its actual context because
	// upload progress reports nested files only under their top-level directory.
	require.NoError(t, os.WriteFile(filepath.Join(depDir, "entrypoint/main.dang"), []byte(`type Entrypoint implements ModuleEntrypoint {
  pub types(workspace: Workspace!): [TypeDef!]! {
    if (currentModule.contextDirectory.exists("dep/.venv/should-not-upload-inside-module")) {
      raise "install loaded the nested ignored cache"
    } else if (!currentModule.contextDirectory.exists("dep/entrypoint/main.dang")) {
      raise "install context is missing the module source"
    } else {
      [typeDef.withObject("Dep").withConstructor(function("", typeDef.withObject("Dep")))]
    }
  }
  pub call(workspace: Workspace!, receiverType: String!, receiverValue: JSON, fnName: String!, fnArgs: JSON!): JSON! {
    ("{}" :: JSON!)
  }
}
`), 0644))
	initGitRepo(ctx, t, workdir)
	require.NoError(t, os.WriteFile(filepath.Join(workdir, ".gitignore"), []byte("**/.venv/\n"), 0o644))
	require.NoError(t, os.Mkdir(filepath.Join(depDir, ".venv"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(depDir, ".venv", "should-not-upload-inside-module"), []byte("ignored\n"), 0o644))
	require.NoError(t, os.Mkdir(filepath.Join(workdir, ".venv"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(workdir, ".venv", "should-not-upload"), []byte("ignored\n"), 0o644))

	var logs safeBuffer
	c := connect(ctx, t, dagger.WithWorkdir(workdir), dagger.WithLogOutput(&logs), dagger.WithVerbosity(2))
	current := core.NewQuery(c).CurrentWorkspace()
	_, err := current.WithModule("dep").Changes(core.WorkspaceChangesOpts{From: current}).AddedPaths(ctx)
	require.NoError(t, err)
	require.NoError(t, c.Close())
	require.NotRegexp(t, `(?m)^\d+\s+:\s+(?:┆\s+)*\.venv(?:\s+DONE.*)?$`, logs.String(), "local module install must not upload gitignored content")
}

func (WorkspaceAPISuite) TestWorkspaceRejectsGitignoredModules(ctx context.Context, t *testctx.T) {
	for _, ignored := range []string{"app", "shared", "code"} {
		t.Run(ignored, func(ctx context.Context, t *testctx.T) {
			workdir := t.TempDir()
			initGitRepo(ctx, t, workdir)
			require.NoError(t, os.WriteFile(filepath.Join(workdir, ".gitignore"), []byte("/"+ignored+"/\n"), 0644))
			for name, config := range map[string]string{
				"app":    `{"name":"app","sdk":"dang","source":"../code","dependencies":[{"name":"shared","source":"../shared"}]}`,
				"shared": `{"name":"shared","sdk":"dang"}`,
			} {
				require.NoError(t, os.MkdirAll(filepath.Join(workdir, name), 0755))
				require.NoError(t, os.WriteFile(filepath.Join(workdir, name, "dagger.json"), []byte(config), 0644))
			}
			require.NoError(t, os.Mkdir(filepath.Join(workdir, "code"), 0755))
			require.NoError(t, os.WriteFile(filepath.Join(workdir, "code/main.dang"), []byte("type App { pub value: String! { shared.value } }\n"), 0644))
			require.NoError(t, os.WriteFile(filepath.Join(workdir, "shared/main.dang"), []byte("type Shared { pub value: String! { \"ok\" } }\n"), 0644))
			c := connect(ctx, t, dagger.WithWorkdir(workdir))
			ws := core.NewQuery(c).CurrentWorkspace()
			_, err := ws.WithModule("app").Changes(core.WorkspaceChangesOpts{From: ws}).AddedPaths(ctx)
			require.ErrorContains(t, err, `module path "`+ignored+`" is gitignored`)
			_, err = ws.ModuleSource("app").AsModule().Name(ctx)
			require.ErrorContains(t, err, `module path "`+ignored+`" is gitignored`)
		})
	}
}

func (WorkspaceAPISuite) TestWorkspaceDirectoryUsesOverlayGitignore(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	initGitRepo(ctx, t, workdir)
	require.NoError(t, os.WriteFile(filepath.Join(workdir, ".gitignore"), []byte("/secret/\n/.venv/\n"), 0o644))
	require.NoError(t, os.Mkdir(filepath.Join(workdir, ".venv"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(workdir, ".venv", "cache"), []byte("ignored\n"), 0o644))
	require.NoError(t, os.Mkdir(filepath.Join(workdir, "secret"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(workdir, "secret", "value"), []byte("secret\n"), 0o644))
	require.NoError(t, os.Mkdir(filepath.Join(workdir, "overlay-only"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(workdir, "overlay-only", "value"), []byte("secret\n"), 0o644))

	var logs safeBuffer
	c := connect(ctx, t, dagger.WithWorkdir(workdir), dagger.WithLogOutput(&logs), dagger.WithVerbosity(2))
	current := core.NewQuery(c).CurrentWorkspace()
	visible, err := current.
		WithNewFile(".gitignore", "/.venv/\n").
		Directory(".", core.WorkspaceDirectoryOpts{Gitignore: true}).
		Exists(ctx, "secret/value")
	require.NoError(t, err)
	require.True(t, visible, "an overlay can remove an ignore rule")

	hidden, err := current.
		WithNewFile(".gitignore", "/secret/\n/overlay-only/\n/.venv/\n").
		Directory(".", core.WorkspaceDirectoryOpts{Gitignore: true}).
		Exists(ctx, "overlay-only/value")
	require.NoError(t, err)
	require.False(t, hidden, "an overlay can add an ignore rule")

	entries, err := current.WithNewFile("docs/.gitignore", "*.tmp\n").
		Directory("overlay-only", core.WorkspaceDirectoryOpts{Include: []string{"value"}, Gitignore: true}).Entries(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"value"}, entries)
	require.NoError(t, c.Close())
	require.NotRegexp(t, `(?m)^\d+\s+:\s+(?:┆\s+)*\.venv(?:\s+DONE.*)?$`, logs.String(), "overlay ignore edits must not upload ignored content")
}

func (WorkspaceAPISuite) TestOverlayGitignoreLinkUsesHostTarget(ctx context.Context, t *testctx.T) {
	root := t.TempDir()
	for _, target := range []string{"rules.txt", "rules[1].txt", "!rules.txt", "rules^1?.txt"} {
		t.Run(target, func(ctx context.Context, t *testctx.T) {
			// Keep the metacharacters in the target filename, not the host path
			// used by filesync's parent-directory include/exclude patterns.
			workdir, err := os.MkdirTemp(root, "workspace-")
			require.NoError(t, err)
			initGitRepo(ctx, t, workdir)
			require.NoError(t, os.WriteFile(filepath.Join(workdir, target), []byte("/secret/\n"), 0644))
			require.NoError(t, os.Mkdir(filepath.Join(workdir, "secret"), 0755))
			require.NoError(t, os.WriteFile(filepath.Join(workdir, "secret/value"), []byte("hidden\n"), 0644))
			require.NoError(t, os.WriteFile(filepath.Join(workdir, "visible"), []byte("visible\n"), 0644))
			c := connect(ctx, t, dagger.WithWorkdir(workdir))
			query := core.NewQuery(c)
			staged := query.CurrentWorkspace().WithDirectory("/", query.Directory().WithSymlink(target, ".gitignore"))
			dir := staged.Directory(".", core.WorkspaceDirectoryOpts{Gitignore: true})
			hidden, err := dir.Exists(ctx, "secret/value")
			require.NoError(t, err)
			require.False(t, hidden)
			visible, err := dir.Exists(ctx, "visible")
			require.NoError(t, err)
			require.True(t, visible)

			// A deletion in the overlay must not fall back to the host target.
			_, err = staged.WithoutFile(target).Directory(".", core.WorkspaceDirectoryOpts{Gitignore: true}).Entries(ctx)
			require.Error(t, err)
		})
	}
}

func (WorkspaceAPISuite) TestOverlayGitignoreLinkResolvesDirectoryBeforeParent(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	initGitRepo(ctx, t, workdir)
	require.NoError(t, os.MkdirAll(filepath.Join(workdir, "config/subdir"), 0755))
	require.NoError(t, os.Mkdir(filepath.Join(workdir, "rules"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(workdir, "config/ignore"), []byte("/secret/\n"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(workdir, "rules/ignore"), nil, 0644))
	require.NoError(t, os.Symlink("../config/subdir", filepath.Join(workdir, "rules/link")))
	require.NoError(t, os.Mkdir(filepath.Join(workdir, "secret"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(workdir, "secret/value"), nil, 0644))
	c := connect(ctx, t, dagger.WithWorkdir(workdir))
	query := core.NewQuery(c)
	staged := query.CurrentWorkspace().WithDirectory("/", query.Directory().WithSymlink("rules/link/../ignore", ".gitignore"))
	exists, err := staged.Directory(".", core.WorkspaceDirectoryOpts{Gitignore: true}).Exists(ctx, "secret/value")
	require.NoError(t, err)
	require.False(t, exists)
}

func (WorkspaceAPISuite) TestModuleSourceResolvesWorkspacePaths(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	base := core.NewQuery(c).Directory().
		WithNewFile("dagger.toml", "\n").
		WithNewFile("sub/dagger-module.toml", `name = "submod"
engineVersion = "latest"
`).
		WithNewFile("dep-a/dagger-module.toml", `name = "dep-a"
engineVersion = "latest"
`).
		WithNewFile("dep-b/dagger-module.toml", `name = "dep-b"
engineVersion = "latest"
`).
		WithNewFile("nested/marker", "x")

	t.Run("relative path resolves from the workspace root cwd", func(ctx context.Context, t *testctx.T) {
		src := base.AsWorkspace().ModuleSource("sub")
		kind, err := src.Kind(ctx)
		require.NoError(t, err)
		require.Equal(t, core.ModuleSourceKindDirSource, kind)
		exists, err := src.ConfigExists(ctx)
		require.NoError(t, err)
		require.True(t, exists)
		name, err := src.ModuleOriginalName(ctx)
		require.NoError(t, err)
		require.Equal(t, "submod", name)
	})

	t.Run("relative path resolves from a nested cwd", func(ctx context.Context, t *testctx.T) {
		ws := base.AsWorkspace(core.DirectoryAsWorkspaceOpts{Cwd: "/nested"})
		name, err := ws.ModuleSource("../sub").ModuleOriginalName(ctx)
		require.NoError(t, err)
		require.Equal(t, "submod", name)
	})

	t.Run("absolute path resolves from the workspace root regardless of cwd", func(ctx context.Context, t *testctx.T) {
		ws := base.AsWorkspace(core.DirectoryAsWorkspaceOpts{Cwd: "/nested"})
		name, err := ws.ModuleSource("/sub").ModuleOriginalName(ctx)
		require.NoError(t, err)
		require.Equal(t, "submod", name)
	})

	t.Run("path without a module errors", func(ctx context.Context, t *testctx.T) {
		_, err := base.AsWorkspace().ModuleSource("nested").ModuleOriginalName(ctx)
		require.Error(t, err)
		require.ErrorContains(t, err, "does not contain a dagger config file")
	})

	t.Run("path escaping the workspace root errors", func(ctx context.Context, t *testctx.T) {
		_, err := base.AsWorkspace().ModuleSource("../../etc").ModuleOriginalName(ctx)
		require.Error(t, err)
		require.ErrorContains(t, err, "escapes workspace root")
	})

	t.Run("directory sources preserve distinct dependencies", func(ctx context.Context, t *testctx.T) {
		ws := base.AsWorkspace()
		withDeps := ws.ModuleSource("sub").WithDependencies([]*core.ModuleSource{
			ws.ModuleSource("dep-a"),
			ws.ModuleSource("dep-b"),
		})
		deps, err := withDeps.Dependencies(ctx)
		require.NoError(t, err)
		require.Len(t, deps, 2)

		remaining, err := withDeps.WithoutDependencies([]string{"../dep-a"}).Dependencies(ctx)
		require.NoError(t, err)
		require.Len(t, remaining, 1)
		name, err := remaining[0].ModuleOriginalName(ctx)
		require.NoError(t, err)
		require.Equal(t, "dep-b", name)
	})
}

func (WorkspaceAPISuite) TestModuleSourcePreservesWorkspaceBacking(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	initGitRepo(ctx, t, workdir)
	for path, contents := range map[string]string{
		"modules/parent/dagger-module.toml": `name = "parent"
engineVersion = "latest"

[[dependencies]]
name = "dep-a"
source = "../dep-a"
`,
		"modules/dep-a/dagger-module.toml": `name = "dep-a"
engineVersion = "latest"
`,
		"modules/dep-b/dagger-module.toml": `name = "dep-b"
engineVersion = "latest"
`,
	} {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(workdir, path)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(workdir, path), []byte(contents), 0o600))
	}
	c := connect(ctx, t, dagger.WithWorkdir(workdir))
	ws := core.NewQuery(c).CurrentWorkspace()

	parent := ws.ModuleSource("modules/parent")
	kind, err := parent.Kind(ctx)
	require.NoError(t, err)
	require.Equal(t, core.ModuleSourceKindLocalSource, kind)
	configuredDeps, err := parent.Dependencies(ctx)
	require.NoError(t, err)
	require.Len(t, configuredDeps, 1)
	configuredDepKind, err := configuredDeps[0].Kind(ctx)
	require.NoError(t, err)
	require.Equal(t, core.ModuleSourceKindLocalSource, configuredDepKind)

	staged := ws.WithNewFile("modules/parent/dagger-module.toml", `name = "staged-parent"
engineVersion = "latest"
`).ModuleSource("modules/parent")
	stagedKind, err := staged.Kind(ctx)
	require.NoError(t, err)
	require.Equal(t, core.ModuleSourceKindLocalSource, stagedKind)
	stagedName, err := staged.ModuleOriginalName(ctx)
	require.NoError(t, err)
	require.Equal(t, "staged-parent", stagedName)

	withDeps := parent.WithDependencies([]*core.ModuleSource{
		ws.ModuleSource("modules/dep-a"),
		ws.ModuleSource("modules/dep-b"),
	})
	deps, err := withDeps.Dependencies(ctx)
	require.NoError(t, err)
	require.Len(t, deps, 2)

	withoutA := withDeps.WithoutDependencies([]string{"../dep-a"})
	remaining, err := withoutA.Dependencies(ctx)
	require.NoError(t, err)
	require.Len(t, remaining, 1)
	name, err := remaining[0].ModuleOriginalName(ctx)
	require.NoError(t, err)
	require.Equal(t, "dep-b", name)
}

// A workspace-backed module records its local dependencies relative to its own
// source root, which makes the resolved path workspace-root relative. It must
// resolve as such even when the workspace cwd sits below the root, as it does
// while an SDK generates a module scope.
func (WorkspaceAPISuite) TestModuleSourceResolvesDependenciesFromWorkspaceRoot(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	initGitRepo(ctx, t, workdir)
	for path, contents := range map[string]string{
		"dagger.toml": "\n",
		"a/b/app/dagger-module.toml": `name = "app"
engineVersion = "latest"

[[dependencies]]
name = "dep"
source = "../../../clients/dep"
`,
		"clients/dep/dagger-module.toml": `name = "dep"
engineVersion = "latest"
`,
	} {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(workdir, path)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(workdir, path), []byte(contents), 0o600))
	}

	c := connect(ctx, t, dagger.WithWorkdir(filepath.Join(workdir, "a", "b", "app")))
	deps, err := core.NewQuery(c).CurrentWorkspace().ModuleSource(".").Dependencies(ctx)
	require.NoError(t, err)
	require.Len(t, deps, 1)
	name, err := deps[0].ModuleOriginalName(ctx)
	require.NoError(t, err)
	require.Equal(t, "dep", name)
}

func (WorkspaceAPISuite) TestGitWorkspaceModuleSourcePreservesKind(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	source := core.NewQuery(c).Directory().WithNewFile("module/dagger-module.toml", `name = "git-module"
engineVersion = "latest"
`)
	gitDaemon, repoURL := gitService(ctx, t, c, source)
	ws := core.NewQuery(c).Git(repoURL, core.GitOpts{ExperimentalServiceHost: gitDaemon}).Head().AsWorkspace()

	src := ws.ModuleSource("module")
	kind, err := src.Kind(ctx)
	require.NoError(t, err)
	require.Equal(t, core.ModuleSourceKindGitSource, kind)
	name, err := src.ModuleOriginalName(ctx)
	require.NoError(t, err)
	require.Equal(t, "git-module", name)
	// Nested clients reload this string: it must parse back to the same
	// repository and subpath without import-path discovery.
	ref, err := src.AsString(ctx)
	require.NoError(t, err)
	parsed, err := gitref.Parse(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, repoURL, parsed.CloneRef)
	require.Equal(t, "module", parsed.RepoRootSubdir)
	require.Equal(t, gitref.GitRefSelector, parsed.Selector)
}

func (WorkspaceAPISuite) TestGitWorkspaceModuleSourcePrivateSSH(ctx context.Context, t *testctx.T) {
	const repoPath = "gitlab.com/dagger-modules/private/test/more/dagger-test-modules-private"
	for _, cloneRef := range []string{
		"git@gitlab.com:dagger-modules/private/test/more/dagger-test-modules-private.git",
		"ssh://git@" + repoPath + ".git",
	} {
		t.Run(cloneRef, func(ctx context.Context, t *testctx.T) {
			c := connect(ctx, t)
			sockPath, cleanup := setupPrivateRepoSSHAgent(t)
			defer cleanup()

			ref := core.NewQuery(c).Git(cloneRef, core.GitOpts{
				SSHAuthSocket: core.NewQuery(c).Host().UnixSocket(sockPath),
			}).Head()
			commit, err := ref.CommitSHA(ctx)
			require.NoError(t, err)
			ws := ref.AsWorkspace().WithNewFile("workspace-module/dagger-module.toml", `name = "workspace-module"
engineVersion = "latest"

[[dependencies]]
name = "dep"
source = "../workspace-dep"
`).WithNewFile("workspace-dep/dagger-module.toml", `name = "dep"
engineVersion = "latest"
`)
			src := ws.ModuleSource("workspace-module")
			kind, err := src.Kind(ctx)
			require.NoError(t, err)
			require.Equal(t, core.ModuleSourceKindGitSource, kind)
			gotClone, err := src.CloneRef(ctx)
			require.NoError(t, err)
			require.Equal(t, cloneRef, gotClone)
			repoURL, err := src.HTMLRepoURL(ctx)
			require.NoError(t, err)
			require.Equal(t, "https://"+repoPath, repoURL)
			link, err := src.HTMLURL(ctx)
			require.NoError(t, err)
			require.Equal(t, "https://"+repoPath+"/tree/"+commit+"/workspace-module", link)
			deps, err := src.Dependencies(ctx)
			require.NoError(t, err)
			require.Len(t, deps, 1)
			name, err := deps[0].ModuleOriginalName(ctx)
			require.NoError(t, err)
			require.Equal(t, "dep", name)
		})
	}
}

func (WorkspaceAPISuite) TestGitWorkspaceModuleSourcePreservesGitContext(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	moduleDir := core.NewQuery(c).Directory().
		WithNewFile("module/dagger-module.toml", `name = "git-module"
engineVersion = "latest"
source = "."

[runtime]
source = "go"
`).
		WithNewFile("module/main.go", `package main

import (
	"context"
	"fmt"

	"dagger/git-module/internal/dagger"
)

type GitModule struct{}

func (m *GitModule) ContextCommits(
	ctx context.Context,
	// +defaultPath="/"
	repoRoot *dagger.GitRepository,
	// +defaultPath="."
	repoDot *dagger.GitRepository,
	// +defaultPath="./.git"
	repoDotGit *dagger.GitRepository,
	// +defaultPath=".git"
	repoGit *dagger.GitRepository,
	// +defaultPath="/"
	refRoot *dagger.GitRef,
	// +defaultPath="."
	refDot *dagger.GitRef,
	// +defaultPath="./.git"
	refDotGit *dagger.GitRef,
	// +defaultPath=".git"
	refGit *dagger.GitRef,
) ([]string, error) {
	refs := map[string]*dagger.GitRef{
		"repo /":       head(repoRoot),
		"repo .":       head(repoDot),
		"repo ./.git":  head(repoDotGit),
		"repo .git":    head(repoGit),
		"ref /":        refRoot,
		"ref .":        refDot,
		"ref ./.git":   refDotGit,
		"ref .git":     refGit,
	}
	commits := make([]string, 0, len(refs))
	for name, ref := range refs {
		if ref == nil {
			return nil, fmt.Errorf("%s context is nil", name)
		}
		commit, err := ref.Commit(ctx)
		if err != nil {
			return nil, fmt.Errorf("%s commit: %w", name, err)
		}
		commits = append(commits, commit)
	}
	return commits, nil
}

func head(repo *dagger.GitRepository) *dagger.GitRef {
	if repo == nil {
		return nil
	}
	return repo.Head()
}
`)
	moduleDir = moduleDir.WithDirectory("module", moduleDir.Directory("module").
		AsModuleSource().GeneratedContextDirectory())
	source := core.NewQuery(c).Directory().WithDirectory("module", moduleDir.Directory("module"))
	repoCtr := core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		WithDirectory("/repo", source).
		WithWorkdir("/repo").
		WithExec([]string{"git", "init", "-b", "main"}).
		WithExec([]string{"git", "config", "user.email", "root@localhost"}).
		WithExec([]string{"git", "config", "user.name", "Test User"}).
		WithExec([]string{"git", "add", "-A"}).
		WithExec([]string{"git", "commit", "-m", "module"}).
		WithExec([]string{"git", "branch", "workspace-ref"}).
		WithNewFile("/repo/main-only.txt", "not in the workspace ref").
		WithExec([]string{"git", "add", "-A"}).
		WithExec([]string{"git", "commit", "-m", "advance default branch"})
	wantCommit, err := repoCtr.WithExec([]string{"git", "rev-parse", "workspace-ref"}).Stdout(ctx)
	require.NoError(t, err)
	wantCommit = strings.TrimSpace(wantCommit)
	defaultCommit, err := repoCtr.WithExec([]string{"git", "rev-parse", "main"}).Stdout(ctx)
	require.NoError(t, err)
	defaultCommit = strings.TrimSpace(defaultCommit)
	require.NotEqual(t, defaultCommit, wantCommit)

	source = repoCtr.Directory("/repo")
	gitDaemon, repoURL := gitService(ctx, t, c, source)
	repo := core.NewQuery(c).Git(repoURL, core.GitOpts{ExperimentalServiceHost: gitDaemon})
	ref := repo.Branch("workspace-ref")

	src := ref.AsWorkspace().ModuleSource("module")
	require.NoError(t, src.AsModule().Serve(ctx))
	got, err := testutil.QueryWithClient[struct {
		GitModule struct {
			ContextCommits []string
		}
	}](c, t, `{gitModule{contextCommits}}`, nil)
	require.NoError(t, err)
	require.Len(t, got.GitModule.ContextCommits, 8)
	for _, commit := range got.GitModule.ContextCommits {
		require.Equal(t, wantCommit, commit)
	}
}

func (WorkspaceAPISuite) TestSyntheticWorkspaceGitModuleStagesConfigAndLock(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	workspaceID, err := core.NewQuery(c).Directory().AsWorkspace().ID(ctx)
	require.NoError(t, err)

	var got struct {
		Node struct {
			WithModule struct {
				Changes struct {
					AddedPaths []string `json:"addedPaths"`
				} `json:"changes"`
				Config struct {
					Contents string `json:"contents"`
				} `json:"config"`
				Lock struct {
					Contents string `json:"contents"`
				} `json:"lock"`
			} `json:"withModule"`
		} `json:"node"`
	}
	err = c.Do(ctx, &dagger.Request{
		Query: `query SyntheticWorkspaceGitModule($workspace: ID!) {
  node(id: $workspace) {
    ... on Workspace {
      withModule(ref: "github.com/dagger/dagger/modules/wolfi@v0.20.2") {
        changes(from: $workspace) { addedPaths }
        config: file(path: "dagger.toml") { contents }
        lock: file(path: "dagger.lock") { contents }
      }
    }
  }
}`,
		Variables: map[string]any{"workspace": workspaceID},
	}, &dagger.Response{Data: &got})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"dagger.lock", "dagger.toml"}, got.Node.WithModule.Changes.AddedPaths)
	require.Contains(t, got.Node.WithModule.Config.Contents, `source = "github.com/dagger/dagger/modules/wolfi@v0.20.2"`)
	require.Contains(t, got.Node.WithModule.Lock.Contents, `[["version","2"]]`)
	require.Contains(t, got.Node.WithModule.Lock.Contents, `"git-sha"`)
}

func (WorkspaceAPISuite) TestSyntheticWorkspaceDetectsExistingConfigAndLock(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	ws := core.NewQuery(c).Directory().
		WithNewFile("app/dagger.toml", `# keep this comment
[modules.existing]
source = "../modules/existing"
`).
		WithNewFile("app/dagger.lock", "").
		WithNewFile("app/nested/marker", "nested").
		AsWorkspace(core.DirectoryAsWorkspaceOpts{Cwd: "/app/nested"})

	configFile, err := ws.ConfigFile(ctx)
	require.NoError(t, err)
	require.Equal(t, "../dagger.toml", configFile)

	updated := ws.WithModule("github.com/dagger/dagger/modules/wolfi@v0.20.2")
	// withModule updates the discovered config above the nested cwd. Inspect
	// that root-scoped operation from the workspace root.
	modified, err := updated.WithWorkdir(".").Changes(core.WorkspaceChangesOpts{From: ws}).ModifiedPaths(ctx)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"app/dagger.lock", "app/dagger.toml"}, modified)

	config, err := updated.File("/app/dagger.toml").Contents(ctx)
	require.NoError(t, err)
	require.Contains(t, config, "# keep this comment")
	require.Contains(t, config, "[modules.existing]")
	require.Contains(t, config, "[modules.wolfi]")
}

func (WorkspaceAPISuite) TestWorkspaceWithoutSDKUsesSDKName(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	initGitRepo(ctx, t, workdir)
	require.NoError(t, os.WriteFile(filepath.Join(workdir, "dagger.toml"), []byte(`[modules.dagger-go-sdk]
source = "github.com/dagger/go-sdk"

[sdks.go]
module = "dagger-go-sdk"
`), 0o644))

	c := connect(ctx, t, dagger.WithWorkdir(workdir))
	_, err := core.NewQuery(c).CurrentWorkspace().WithoutSDK("go").ID(ctx)
	require.NoError(t, err)
}

func (WorkspaceAPISuite) TestWorkspaceSDKsHaveDistinctIdentity(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	initGitRepo(ctx, t, workdir)
	require.NoError(t, os.WriteFile(filepath.Join(workdir, "dagger.toml"), []byte(`[modules.alpha]
source = "sdk-alpha"

[modules.beta]
source = "sdk-beta"

[sdks.alpha-sdk]
module = "alpha"

[sdks.alpha-sdk.scopes."modules/alpha"]
is-module = true
name = "alpha"

[sdks.alpha-sdk.scopes."clients/alpha"]
clients = ["github.com/example/alpha@deadbeef"]

[sdks.beta-sdk]
module = "beta"

[sdks.beta-sdk.scopes."modules/beta"]
is-module = true
name = "beta"

[sdks.beta-sdk.scopes."clients/beta"]
clients = ["github.com/example/beta"]
`), 0o644))

	queryPath := writeQueryDoc(t, workdir, "sdk-identities.graphql", `{
  currentWorkspace {
    sdks {
      id
      name
      ref
      modules { name source }
      clients { name source }
    }
  }
}
`)
	out, err := hostDaggerOutput(ctx, t, workdir, "--silent", "query", "--doc", queryPath)
	require.NoError(t, err)

	var got struct {
		CurrentWorkspace struct {
			SDKs []struct {
				ID      string `json:"id"`
				Name    string `json:"name"`
				Ref     string `json:"ref"`
				Modules []struct {
					Name   string `json:"name"`
					Source string `json:"source"`
				} `json:"modules"`
				Clients []struct {
					Name   string `json:"name"`
					Source string `json:"source"`
				} `json:"clients"`
			} `json:"sdks"`
		} `json:"currentWorkspace"`
	}
	require.NoError(t, json.Unmarshal(out, &got))
	require.Len(t, got.CurrentWorkspace.SDKs, 2)
	alpha, beta := got.CurrentWorkspace.SDKs[0], got.CurrentWorkspace.SDKs[1]
	require.NotEmpty(t, alpha.ID)
	require.NotEmpty(t, beta.ID)
	require.NotEqual(t, alpha.ID, beta.ID)
	require.Equal(t, "alpha-sdk", alpha.Name)
	require.Equal(t, "sdk-alpha", alpha.Ref)
	require.Len(t, alpha.Modules, 1)
	require.Len(t, alpha.Clients, 1)
	require.Equal(t, "alpha", alpha.Modules[0].Name)
	require.Equal(t, "modules/alpha", alpha.Modules[0].Source)
	require.Equal(t, "clients/alpha", alpha.Clients[0].Name)
	require.Equal(t, "github.com/example/alpha@deadbeef", alpha.Clients[0].Source)
	require.Equal(t, "beta-sdk", beta.Name)
	require.Equal(t, "sdk-beta", beta.Ref)
	require.Len(t, beta.Modules, 1)
	require.Len(t, beta.Clients, 1)
	require.Equal(t, "beta", beta.Modules[0].Name)
	require.Equal(t, "modules/beta", beta.Modules[0].Source)
	require.Equal(t, "clients/beta", beta.Clients[0].Name)
	require.Equal(t, "github.com/example/beta", beta.Clients[0].Source)
}

func (WorkspaceAPISuite) TestWorkspaceExportFailureBySource(ctx context.Context, t *testctx.T) {
	t.Run("rootless local", func(ctx context.Context, t *testctx.T) {
		workdir := t.TempDir()
		queryPath := writeQueryDoc(t, workdir, "rootless-export.graphql", `{
  currentWorkspace {
    withNewFile(path: "staged.txt", contents: "staged") {
      export
    }
  }
}
`)
		_, err := hostDaggerExec(ctx, t, workdir, "--silent", "query", "--doc", queryPath)
		require.Error(t, err)
		requireErrOut(t, err, "workspace export requires a local Git workspace")
	})

	t.Run("synthetic directory", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		_, err := testutil.QueryWithClient[struct{}](c, t, `{
  directory {
    asWorkspace {
      withNewFile(path: "staged.txt", contents: "staged") {
        export
      }
    }
  }
}`, nil)
		requireErrOut(t, err, "cannot export a synthetic workspace")
	})

	t.Run("remote git ref", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		remoteRef := workspaceSelectionRemoteRef(ctx, t, c, core.NewQuery(c).Directory().
			WithNewFile("base.txt", "base"))
		workdir := t.TempDir()
		queryPath := writeQueryDoc(t, workdir, "remote-export.graphql", `{
  currentWorkspace {
    withNewFile(path: "staged.txt", contents: "staged") {
      export
    }
  }
}
`)
		_, err := hostDaggerExec(ctx, t, workdir, "--silent", "-W", remoteRef, "query", "--doc", queryPath)
		require.Error(t, err)
		requireErrOut(t, err, "cannot export a remote Git workspace")
	})
}

func (WorkspaceAPISuite) TestHostWorkspaceFunctionalOverlayAPIsChain(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	initGitRepo(ctx, t, workdir)

	c := connect(ctx, t, dagger.WithWorkdir(workdir))
	baseID, err := core.NewQuery(c).CurrentWorkspace().ID(ctx)
	require.NoError(t, err)

	sourceID, err := core.NewQuery(c).Directory().WithNewFile("nested.txt", "nested").ID(ctx)
	require.NoError(t, err)

	baseDir := core.NewQuery(c).Directory().WithNewFile("base.txt", "base")
	changedDir := baseDir.WithNewFile("changed.txt", "changed")
	changesID, err := changedDir.Changes(baseDir).ID(ctx)
	require.NoError(t, err)

	for _, tc := range []struct {
		name       string
		query      string
		variables  map[string]any
		wantOutput string
	}{
		{
			name: "withNewFile",
			query: `query HostWorkspaceWithNewFile($from: ID!) {
				currentWorkspace {
					withNewFile(path: "new.txt", contents: "new") {
						changes(from: $from) {
							addedPaths
						}
					}
				}
			}`,
			variables:  map[string]any{"from": baseID},
			wantOutput: `{"currentWorkspace":{"withNewFile":{"changes":{"addedPaths":["new.txt"]}}}}`,
		},
		{
			name: "withNewDirectory",
			query: `query HostWorkspaceWithNewDirectory($source: ID!, $from: ID!) {
				currentWorkspace {
					withNewDirectory(path: "dir", source: $source) {
						changes(from: $from) {
							addedPaths
						}
					}
				}
			}`,
			variables:  map[string]any{"source": sourceID, "from": baseID},
			wantOutput: `{"currentWorkspace":{"withNewDirectory":{"changes":{"addedPaths":["dir/","dir/nested.txt"]}}}}`,
		},
		{
			name: "withChanges",
			query: `query HostWorkspaceWithChanges($changes: ID!, $from: ID!) {
				currentWorkspace {
					withChanges(changes: $changes) {
						changes(from: $from) {
							addedPaths
						}
					}
				}
			}`,
			variables:  map[string]any{"changes": changesID, "from": baseID},
			wantOutput: `{"currentWorkspace":{"withChanges":{"changes":{"addedPaths":["changed.txt"]}}}}`,
		},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			out, err := testutil.QueryWithClient[map[string]any](c, t, tc.query, &testutil.QueryOptions{
				Variables: tc.variables,
			})
			require.NoError(t, err)
			got, err := json.Marshal(out)
			require.NoError(t, err)
			require.JSONEq(t, tc.wantOutput, string(got))
		})
	}
}

// TestHostWorkspaceFunctionalRemoves verifies that withoutFile / withoutDirectory
// record removals of host files in the overlay changeset without mutating the
// host, mirroring Directory.withoutFile / Directory.withoutDirectory.
func (WorkspaceAPISuite) TestHostWorkspaceFunctionalRemoves(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	initGitRepo(ctx, t, workdir)
	require.NoError(t, os.WriteFile(filepath.Join(workdir, "keep.txt"), []byte("keep"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(workdir, "drop.txt"), []byte("drop"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(workdir, "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(workdir, "sub", "inner.txt"), []byte("inner"), 0o644))

	c := connect(ctx, t, dagger.WithWorkdir(workdir))
	baseID, err := core.NewQuery(c).CurrentWorkspace().ID(ctx)
	require.NoError(t, err)

	for _, tc := range []struct {
		name        string
		query       string
		field       string
		wantRemoved []string
	}{
		{
			name: "withoutFile",
			query: `query HostWorkspaceWithoutFile($from: ID!) {
				currentWorkspace {
					withoutFile(path: "drop.txt") {
						changes(from: $from) {
							removedPaths
						}
					}
				}
			}`,
			field:       "withoutFile",
			wantRemoved: []string{"drop.txt"},
		},
		{
			name: "withoutDirectory",
			query: `query HostWorkspaceWithoutDirectory($from: ID!) {
				currentWorkspace {
					withoutDirectory(path: "sub") {
						changes(from: $from) {
							removedPaths
						}
					}
				}
			}`,
			field:       "withoutDirectory",
			wantRemoved: []string{"sub/"},
		},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			raw, err := testutil.QueryWithClient[map[string]any](c, t, tc.query, &testutil.QueryOptions{
				Variables: map[string]any{"from": baseID},
			})
			require.NoError(t, err)
			ws := (*raw)["currentWorkspace"].(map[string]any)
			changes := ws[tc.field].(map[string]any)["changes"].(map[string]any)
			removedAny := changes["removedPaths"].([]any)
			removed := make([]string, len(removedAny))
			for i, p := range removedAny {
				removed[i] = p.(string)
			}
			require.ElementsMatch(t, tc.wantRemoved, removed)
		})
	}
}

// TestHostWorkspaceWithoutFiles removes several host files in one step and
// exports the removals, leaving the files beside them alone.
func (WorkspaceAPISuite) TestHostWorkspaceWithoutFiles(ctx context.Context, t *testctx.T) {
	checkout, git := workspaceExportCheckout(ctx, t)
	for name, contents := range map[string]string{
		"sub/drop.txt":   "drop",
		"sub/keep.txt":   "keep",
		"other/drop.txt": "drop",
		"other/keep.txt": "keep",
	} {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(checkout, name)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(checkout, name), []byte(contents), 0o644))
	}
	git("add", "-A")
	git("commit", "-m", "fixture")

	c := connect(ctx, t, dagger.WithWorkdir(filepath.Join(checkout, "sub")))
	base := core.NewQuery(c).CurrentWorkspace()
	ws := base.WithoutFiles([]string{"drop.txt", "/other/drop.txt"})

	_, err := ws.File("drop.txt").Contents(ctx)
	require.Error(t, err, "a removed file must not resurface from the host")
	got, err := ws.File("/other/keep.txt").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "keep", got)

	require.NoError(t, ws.Export(ctx))
	for _, name := range []string{"sub/drop.txt", "other/drop.txt"} {
		_, err := os.Stat(filepath.Join(checkout, name))
		require.ErrorIs(t, err, os.ErrNotExist, name)
	}
	for _, name := range []string{"base.txt", "sub/keep.txt", "other/keep.txt"} {
		_, err := os.Stat(filepath.Join(checkout, name))
		require.NoError(t, err, name)
	}
	var status []string
	for line := range strings.SplitSeq(git("status", "--porcelain"), "\n") {
		status = append(status, strings.Join(strings.Fields(line), " "))
	}
	require.ElementsMatch(t, []string{"D other/drop.txt", "D sub/drop.txt"}, status)
}

// TestHostWorkspaceOverlayReads verifies reads through a host overlay: the
// overlay stores no full read root (materializing one would upload the whole
// host tree — the perf half is checked by tracing Host.directory for a missing
// include filter), so reads resolve as a sparse host slice with the overlay
// changeset applied on top. Untouched paths must serve host content, edited and
// created paths the overlay content, and removed paths must not resurface from
// the host.
func (WorkspaceAPISuite) TestHostWorkspaceOverlayReads(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	initGitRepo(ctx, t, workdir)
	require.NoError(t, os.WriteFile(filepath.Join(workdir, "untouched.txt"), []byte("host"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(workdir, "edited.txt"), []byte("before"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(workdir, "doomed.txt"), []byte("doomed"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(workdir, "notes.md"), []byte("# notes"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(workdir, "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(workdir, "sub", "inner.txt"), []byte("inner"), 0o644))

	c := connect(ctx, t, dagger.WithWorkdir(workdir))

	// A changeset that modifies edited.txt and removes doomed.txt.
	baseDir := core.NewQuery(c).Directory().
		WithNewFile("edited.txt", "before").
		WithNewFile("doomed.txt", "doomed")
	changedDir := core.NewQuery(c).Directory().WithNewFile("edited.txt", "after")
	changesID, err := changedDir.Changes(baseDir).ID(ctx)
	require.NoError(t, err)

	// All reads go through the same overlay: changeset applied, plus files
	// created directly (one at the root, one in a new directory for glob).
	const overlayPrefix = `query OverlayReads($changes: ID!) {
		currentWorkspace {
			withChanges(changes: $changes) {
				withNewFile(path: "created.txt", contents: "created") {
					withNewFile(path: "docs/new.md", contents: "new doc") {
	`
	const overlaySuffix = `
					}
				}
			}
		}
	}`
	overlayQuery := func(body string) (map[string]any, error) {
		out, err := testutil.QueryWithClient[map[string]any](c, t, overlayPrefix+body+overlaySuffix, &testutil.QueryOptions{
			Variables: map[string]any{"changes": changesID},
		})
		if err != nil {
			return nil, err
		}
		result := *out
		for _, key := range []string{"currentWorkspace", "withChanges", "withNewFile", "withNewFile"} {
			result = result[key].(map[string]any)
		}
		return result, nil
	}

	t.Run("untouched file serves host content", func(ctx context.Context, t *testctx.T) {
		got, err := overlayQuery(`untouched: file(path: "untouched.txt") { contents }`)
		require.NoError(t, err)
		require.Equal(t, "host", got["untouched"].(map[string]any)["contents"])
	})

	t.Run("edited and created files serve overlay content", func(ctx context.Context, t *testctx.T) {
		got, err := overlayQuery(`
			edited: file(path: "edited.txt") { contents }
			created: file(path: "created.txt") { contents }
		`)
		require.NoError(t, err)
		require.Equal(t, "after", got["edited"].(map[string]any)["contents"])
		require.Equal(t, "created", got["created"].(map[string]any)["contents"])
	})

	t.Run("removed file does not resurface from the host", func(ctx context.Context, t *testctx.T) {
		_, err := overlayQuery(`doomed: file(path: "doomed.txt") { contents }`)
		require.Error(t, err)
		require.Contains(t, err.Error(), "doomed.txt")
	})

	t.Run("filtered listing merges host and overlay", func(ctx context.Context, t *testctx.T) {
		got, err := overlayQuery(`listing: directory(path: ".", include: ["*.txt"]) { entries }`)
		require.NoError(t, err)
		require.ElementsMatch(t,
			[]any{"created.txt", "edited.txt", "untouched.txt"},
			got["listing"].(map[string]any)["entries"],
		)
	})

	t.Run("untouched subdirectory reads from host", func(ctx context.Context, t *testctx.T) {
		got, err := overlayQuery(`
			sub: directory(path: "sub") { entries }
			inner: file(path: "sub/inner.txt") { contents }
		`)
		require.NoError(t, err)
		require.ElementsMatch(t, []any{"inner.txt"}, got["sub"].(map[string]any)["entries"])
		require.Equal(t, "inner", got["inner"].(map[string]any)["contents"])
	})

	t.Run("glob includes span host and overlay", func(ctx context.Context, t *testctx.T) {
		got, err := overlayQuery(`markdown: directory(path: ".", include: ["**/*.md"]) { glob(pattern: "**/*.md") }`)
		require.NoError(t, err)
		require.ElementsMatch(t,
			[]any{"notes.md", "docs/new.md"},
			got["markdown"].(map[string]any)["glob"],
		)
	})
}

// TestHostWorkspaceOverlaySearchAndGlob verifies that Workspace.search and
// Workspace.glob see pending overlay edits on a host-backed workspace: the
// overlay's view of a touched path wholly replaces the host's (modified files
// serve overlay content, removed files drop out), while untouched paths keep
// serving host results. Runs through a nested CLI so the client-side host
// search has ripgrep available.
func (WorkspaceAPISuite) TestHostWorkspaceOverlaySearchAndGlob(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	// A changeset that modifies edited.txt and removes doomed.txt. It is built
	// from engine-side directories, so its ID loads in the nested session.
	baseDir := core.NewQuery(c).Directory().
		WithNewFile("edited.txt", "needle before edit\n").
		WithNewFile("doomed.txt", "needle doomed\n")
	changedDir := core.NewQuery(c).Directory().WithNewFile("edited.txt", "needle after edit\n")
	changesID, err := changedDir.Changes(baseDir).ID(ctx)
	require.NoError(t, err)

	base := workspaceBase(t, c).
		// The base image only has BusyBox grep; install ripgrep so the
		// client-side search runs its primary code path.
		WithExec([]string{"apk", "add", "ripgrep"}).
		WithNewFile("untouched.txt", "needle in host\n").
		WithNewFile("edited.txt", "needle before edit\n").
		WithNewFile("doomed.txt", "needle doomed\n").
		WithNewFile("docs/notes.md", "needle in docs\n")

	// All reads go through the same overlay: the changeset applied, plus files
	// created directly (one at the root, one in a subdirectory).
	overlayQuery := func(t *testctx.T, body string) map[string]any {
		t.Helper()
		out, err := base.With(daggerQuery(fmt.Sprintf(`{
			currentWorkspace {
				withChanges(changes: %q) {
					withNewFile(path: "created.txt", contents: "needle created\n") {
						withNewFile(path: "docs/new.md", contents: "needle new doc\n") {
							%s
						}
					}
				}
			}
		}`, changesID, body))).Stdout(ctx)
		require.NoError(t, err)
		var payload map[string]any
		require.NoError(t, json.Unmarshal([]byte(out), &payload))
		result := payload
		for _, key := range []string{"currentWorkspace", "withChanges", "withNewFile", "withNewFile"} {
			result = result[key].(map[string]any)
		}
		return result
	}

	searchHits := func(got map[string]any) map[string]string {
		hits := map[string]string{}
		for _, raw := range got["search"].([]any) {
			hit := raw.(map[string]any)
			hits[hit["filePath"].(string)] += hit["matchedLines"].(string)
		}
		return hits
	}

	t.Run("search merges host and overlay per file", func(ctx context.Context, t *testctx.T) {
		got := overlayQuery(t, `search(pattern: "needle", literal: true) { filePath matchedLines }`)
		hits := searchHits(got)

		require.Contains(t, hits, "untouched.txt", "untouched host files must keep matching")
		require.Contains(t, hits, "docs/notes.md")
		require.Contains(t, hits, "created.txt", "overlay-created files must match")
		require.Contains(t, hits, "docs/new.md")
		require.Contains(t, hits["edited.txt"], "needle after edit", "modified files must serve overlay content")
		require.NotContains(t, hits["edited.txt"], "before", "stale host content must not resurface")
		require.NotContains(t, hits, "doomed.txt", "removed files must not resurface from the host")
	})

	t.Run("search paths scope applies to both sides", func(ctx context.Context, t *testctx.T) {
		got := overlayQuery(t, `search(pattern: "needle", literal: true, paths: ["docs"]) { filePath matchedLines }`)
		hits := searchHits(got)

		require.Contains(t, hits, "docs/notes.md")
		require.Contains(t, hits, "docs/new.md")
		require.NotContains(t, hits, "untouched.txt")
		require.NotContains(t, hits, "created.txt")
	})

	t.Run("glob merges host and overlay per path", func(ctx context.Context, t *testctx.T) {
		got := overlayQuery(t, `txt: glob(pattern: "*.txt") md: glob(pattern: "docs/*.md")`)
		require.ElementsMatch(t,
			[]any{"created.txt", "edited.txt", "untouched.txt"},
			got["txt"],
			"glob must add overlay files, keep host files, and drop removed ones",
		)
		require.ElementsMatch(t,
			[]any{"docs/notes.md", "docs/new.md"},
			got["md"],
		)
	})
}

// TestWorkspaceConfigBuildersAfterUnrelatedEdit verifies that config builders
// still read the host's dagger.toml through an overlay whose edits don't touch
// it (host overlays store no full read root, so config reads dispatch on the
// touched-paths set), and that subsequent builder writes accumulate through the
// overlay's delta.
func (WorkspaceAPISuite) TestWorkspaceConfigBuildersAfterUnrelatedEdit(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	initGitRepo(ctx, t, workdir)
	require.NoError(t, os.WriteFile(filepath.Join(workdir, "dagger.toml"), []byte("[modules.existing]\nsource = \"./existing\"\n"), 0o644))

	c := connect(ctx, t, dagger.WithWorkdir(workdir))
	baseID, err := core.NewQuery(c).CurrentWorkspace().ID(ctx)
	require.NoError(t, err)
	query := `query ConfigBuildersAfterEdit($from: ID!) {
  currentWorkspace {
    withNewFile(path: "unrelated.txt", contents: "x") {
      withConfigValue(key: "modules.demo.source", value: "./demo") {
        withConfigEnv(name: "dev") {
          changes(from: $from) {
            addedPaths
            modifiedPaths
          }
          file(path: "dagger.toml") {
            contents
          }
        }
      }
    }
  }
}
`
	out, err := testutil.QueryWithClient[json.RawMessage](c, t, query, &testutil.QueryOptions{
		Variables: map[string]any{"from": baseID},
	})
	require.NoError(t, err)

	var got struct {
		CurrentWorkspace struct {
			WithNewFile struct {
				WithConfigValue struct {
					WithConfigEnv struct {
						Changes struct {
							AddedPaths    []string `json:"addedPaths"`
							ModifiedPaths []string `json:"modifiedPaths"`
						} `json:"changes"`
						File struct {
							Contents string `json:"contents"`
						} `json:"file"`
					} `json:"withConfigEnv"`
				} `json:"withConfigValue"`
			} `json:"withNewFile"`
		} `json:"currentWorkspace"`
	}
	require.NoError(t, json.Unmarshal(*out, &got))
	staged := got.CurrentWorkspace.WithNewFile.WithConfigValue.WithConfigEnv
	require.Equal(t, []string{"unrelated.txt"}, staged.Changes.AddedPaths)
	require.Equal(t, []string{"dagger.toml"}, staged.Changes.ModifiedPaths)
	// Host config content survives (the first builder read the untouched host
	// file), and both builder writes are present (the second read the staged
	// overlay copy).
	require.Contains(t, staged.File.Contents, `[modules.existing]`)
	require.Contains(t, staged.File.Contents, `[modules.demo]`)
	require.Contains(t, staged.File.Contents, `[env.dev]`)

	// The host tree stays untouched until export.
	hostConfig, err := os.ReadFile(filepath.Join(workdir, "dagger.toml"))
	require.NoError(t, err)
	require.NotContains(t, string(hostConfig), "demo")
}

// TestWorkspaceBoundLLMAcrossSessions verifies that a module function returning
// a workspace-bound LLM still works from a fresh session once a previous
// session has cached it. The auto-injected Workspace! arg hands the module the
// calling session's live workspace — including its owning client — so the
// cached value must not be served to later sessions. Today that holds by
// construction: the injected currentWorkspace ID carries a per-call nonce, so
// the module call is never shared across sessions, and cross-session sharing
// rides only on returned-module-object content digests, which carry no client
// binding. A regression here surfaces on the second run as
// "failed to retrieve session main client: client ... not found".
func (WorkspaceAPISuite) TestWorkspaceBoundLLMAcrossSessions(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	initGitRepo(ctx, t, workdir)
	modDir := filepath.Join(workdir, "agentmod")
	require.NoError(t, os.MkdirAll(modDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(modDir, "dagger.json"),
		[]byte(`{"name":"agentmod","engineVersion":"latest","sdk":{"source":"dang"}}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(modDir, "main.dang"), []byte(`type Agentmod {
  pub agent(ws: Workspace!): LLM! {
    llm.withWorkspace(ws)
  }
}
`), 0o644))

	// The first session computes and caches the module call chain, embedding an
	// LLM explicitly bound to this session's workspace via the injected arg.
	// LLM.tools derives the tool schema from the bound workspace, which routes
	// through the workspace's owning client.
	out1, err := hostDaggerOutput(ctx, t, workdir, "--silent", "-m", "./agentmod", "call", "agent", "tools")
	require.NoError(t, err)

	// A new session must not inherit the first session's workspace client
	// binding from cache: the cached LLM requires resources bound in the first
	// session, so this call re-resolves against the new session's own workspace.
	out2, err := hostDaggerOutput(ctx, t, workdir, "--silent", "-m", "./agentmod", "call", "agent", "tools")
	require.NoError(t, err, "second session must not fail on a stale workspace client binding")
	require.Equal(t, string(out1), string(out2))
}

func (WorkspaceAPISuite) TestWorkspaceSDKScopeSetting(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	initGitRepo(ctx, t, workdir)
	require.NoError(t, os.Mkdir(filepath.Join(workdir, "app"), 0o755))
	config := filepath.Join(workdir, "dagger.toml")
	provider := "[modules.scope-sdk]\nsource = \"sdk\"\n"
	require.NoError(t, os.WriteFile(config, []byte(provider+`
[sdks.scope]
module = "scope-sdk"

[sdks.scope.scopes.app.settings]
targetVersion = "v1"
`), 0o644))

	c := connect(ctx, t, dagger.WithWorkdir(filepath.Join(workdir, "app")))
	sdk := core.NewQuery(c).CurrentWorkspace().SDK("scope")
	value, err := sdk.ScopeSetting(ctx, ".", "targetVersion")
	require.NoError(t, err)
	require.NotNil(t, value)
	contents, err := value.Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, core.JSON(`"v1"`), contents)

	sdkID, err := sdk.ID(ctx)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(config, []byte(provider), 0o644))
	_, err = testutil.QueryWithClient[json.RawMessage](c, t,
		`query($id: ID!) { node(id: $id) { ... on WorkspaceSDK { scopeSetting(path: ".", key: "targetVersion") { id } } } }`,
		&testutil.QueryOptions{Variables: map[string]any{"id": sdkID}})
	require.ErrorContains(t, err, `"scope" is not installed as an SDK in this workspace`)
}
