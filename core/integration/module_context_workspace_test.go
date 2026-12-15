package core

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/dagger/internal/testutil"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

// contextReader is a checkout of a workspace whose module reader is the given
// Dang source, with the files x.txt and other.txt outside the module. commit
// writes files and commits everything, and returns the commit.
func contextReader(ctx context.Context, t *testctx.T, source string) (workdir string, commit func(files map[string]string) string) {
	t.Helper()
	workdir = t.TempDir()
	initGitRepo(ctx, t, workdir)
	git := func(args ...string) string {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = workdir
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		return strings.TrimSpace(string(out))
	}
	commit = func(files map[string]string) string {
		for path, contents := range files {
			path = filepath.Join(workdir, path)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, os.WriteFile(path, []byte(contents), 0o644))
		}
		git("add", "-A")
		git("commit", "-qm", "commit")
		return git("rev-parse", "HEAD")
	}
	commit(map[string]string{
		"dagger.toml":        "[modules.reader]\nsource = \"reader\"\n",
		"reader/dagger.json": `{"name":"reader","engineVersion":"latest","sdk":{"source":"dang"}}`,
		"reader/main.dang":   source,
		"x.txt":              "committed x",
		"other.txt":          "committed other",
	})
	return workdir, commit
}

// plannedReport plans the check reader:report in ws and runs it. It returns
// the planned check's ID and the failure it reports.
func plannedReport(ctx context.Context, t *testctx.T, c *dagger.Client, ws *core.Workspace) (id, failure string) {
	t.Helper()
	wsID, err := ws.ID(ctx)
	require.NoError(t, err)
	res, err := testutil.QueryWithClient[struct {
		Node struct {
			Artifacts struct {
				One struct {
					Value struct {
						ID   string
						Sync struct {
							Error struct{ Message string }
						}
					}
				}
			}
		}
	}](c, t, `query($ws: ID!) { node(id: $ws) { ... on Workspace {
  artifacts(include: ["reader/report"]) { one { value { ... on Check { id sync { error { message } } } } } }
} } }`, &testutil.QueryOptions{Variables: map[string]any{"ws": wsID}})
	require.NoError(t, err)
	check := res.Node.Artifacts.One.Value
	return check.ID, check.Sync.Error.Message
}

// A tool object of one workspace that a conversation bound to another reads
// its +defaultPath file from the workspace its module was loaded through.
func (ModuleSuite) TestContextFileOfBoundTool(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	workspaceHolding := func(contents string) *core.Workspace {
		return core.NewQuery(c).Directory().
			WithNewFile("reader/dagger.json", `{"name":"reader","engineVersion":"latest","sdk":{"source":"dang"}}`).
			WithNewFile("reader/main.dang", `type Reader {
  pub report(input: File! @defaultPath(path: "/input.txt")): Void @check { raise input.contents }
}
`).
			WithNewFile("input.txt", contents).
			AsWorkspace()
	}
	require.NoError(t, workspaceHolding("the tool's own").ModuleSource("/reader").AsModule().Serve(ctx))
	tool, err := testutil.QueryWithClient[struct {
		Reader struct{ ID string }
	}](c, t, `{ reader { id } }`, nil)
	require.NoError(t, err)
	bound, err := workspaceHolding("the conversation's").ID(ctx)
	require.NoError(t, err)

	res, err := testutil.QueryWithClient[struct {
		LLM struct {
			WithTools struct {
				WithWorkspace struct {
					Artifacts struct {
						One struct {
							Value struct {
								Sync struct {
									Error struct{ Message string }
								}
							}
						}
					}
				}
			}
		} `json:"llm"`
	}](c, t, `query($tool: ID!, $bound: ID!) { llm(model: "unused") {
  withTools(object: $tool) { withWorkspace(workspace: $bound) {
    artifacts(include: ["reader/report"]) { one { value { ... on Check { sync { error { message } } } } } }
  } }
} }`, &testutil.QueryOptions{Variables: map[string]any{"tool": tool.Reader.ID, "bound": bound}})
	require.NoError(t, err)
	require.Contains(t, res.LLM.WithTools.WithWorkspace.Artifacts.One.Value.Sync.Error.Message, "the tool's own")
}

// A +defaultPath file outside its module is read from the workspace a check is
// planned in, as a +defaultPath directory is, and identifies the check by its
// content.
func (ModuleSuite) TestContextFileOfWorkspaceCopy(ctx context.Context, t *testctx.T) {
	workdir, _ := contextReader(ctx, t, `type Reader {
  let x: File!

  new(x: File! @defaultPath(path: "/x.txt")) {
    self.x = x
    self
  }

  pub report: Void @check { raise x.contents }
}
`)
	c := connect(ctx, t, dagger.WithWorkdir(workdir))
	live := core.NewQuery(c).CurrentWorkspace()
	head := live.Git().Head().AsWorkspace()

	for _, side := range []struct {
		name string
		base *core.Workspace
		same *core.Workspace
	}{
		{"copies of the checkout", live.WithNewFile("other.txt", "committed other"), live.WithNewFile("x.txt", "committed x")},
		{"HEAD and HEAD with edits", head, head.WithNewFile("x.txt", "committed x")},
	} {
		t.Run(side.name, func(ctx context.Context, t *testctx.T) {
			base, failure := plannedReport(ctx, t, c, side.base)
			require.Contains(t, failure, "committed x")

			same, _ := plannedReport(ctx, t, c, side.same)
			require.Equal(t, base, same, "an edit that changes nothing")

			other, _ := plannedReport(ctx, t, c, side.base.WithNewFile("other.txt", "edited other"))
			require.Equal(t, base, other, "an edit of another file")

			edited, failure := plannedReport(ctx, t, c, side.base.WithNewFile("x.txt", "edited x"))
			require.NotEqual(t, base, edited, "an edit of the file")
			require.Contains(t, failure, "edited x")
		})
	}
}

// A module of a workspace made from a checkout's commit gets that commit's
// repository for a +defaultPath git argument.
func (ModuleSuite) TestContextGitOfWorkspaceCommit(ctx context.Context, t *testctx.T) {
	workdir, commit := contextReader(ctx, t, `type Reader {
  pub report(ref: GitRef! @defaultPath(path: "/")): Void @check { raise ref.commitSha }
}
`)
	parentSHA := commit(map[string]string{"other.txt": "parent"})
	headSHA := commit(map[string]string{"other.txt": "head"})
	c := connect(ctx, t, dagger.WithWorkdir(workdir))

	head := core.NewQuery(c).CurrentWorkspace().Git().Head()
	atHead := head.AsWorkspace()
	atParent := head.AsRepository().Ref(parentSHA).AsWorkspace()

	headID, failure := plannedReport(ctx, t, c, atHead)
	require.Contains(t, failure, headSHA)

	parentID, failure := plannedReport(ctx, t, c, atParent)
	require.Contains(t, failure, parentSHA)
	require.NotEqual(t, headID, parentID, "another commit")

	editedID, failure := plannedReport(ctx, t, c, atHead.WithNewFile("other.txt", "edited"))
	require.Equal(t, headID, editedID, "an uncommitted edit leaves the ref alone")
	require.Contains(t, failure, headSHA)
}

// Planning the checks of HEAD's workspace, as a comparison does for a side,
// leaves a check of the checkout to run on the checkout, even one whose module
// reads the changed file only through a dependency's +defaultPath. So does
// asking what an SDK's staleness check reads.
func (ModuleSuite) TestContextSidePlanChangesNoRun(ctx context.Context, t *testctx.T) {
	// The SDK module is served over Git, as a local one is not asked what its
	// check reads. Its service outlives the sessions of the subtests.
	sdk := serveSDKSources(ctx, t, connect(ctx, t), map[string]string{"says": sdkSources})
	for _, closed := range []bool{false, true} {
		name := "a side planned in the run's session"
		if closed {
			name = "a side planned in an earlier session"
		}
		t.Run(name, func(ctx context.Context, t *testctx.T) {
			workdir, commit := contextReader(ctx, t, `type Reader {
  pub report: Void @check { raise dep.value }
}
`)
			commit(map[string]string{
				"reader/dagger.json": `{"name":"reader","engineVersion":"latest","sdk":{"source":"dang"},"dependencies":[{"name":"dep","source":"../dep"}]}`,
				"dep/dagger.json":    `{"name":"dep","engineVersion":"latest","sdk":{"source":"dang"}}`,
				"dep/main.dang": `type Dep {
  let dir: Directory!

  new(dir: Directory! @defaultPath(path: "/data")) {
    self.dir = dir
    self
  }

  pub value: String! { dir.file("x").contents }
}
`,
				"data/x": "HEAD's data",
				"dagger.toml": `[modules.reader]
source = "reader"

[modules.scope-sdk]
source = "` + sdk.source("says") + `"

[sdks.test]
module = "scope-sdk"

[sdks.test.scopes.tool]
clients = ["./reader"]
`,
				"tool/input.txt":     "HEAD's input",
				"tool/generated.txt": "HEAD's input",
			})
			edit := func() {
				require.NoError(t, os.WriteFile(filepath.Join(workdir, "data", "x"), []byte("the checkout's data"), 0o644))
				require.NoError(t, os.WriteFile(filepath.Join(workdir, "tool", "input.txt"), []byte("the checkout's input"), 0o644))
			}
			// A session reads a file it has read once: edit before the run's
			// session reads anything.
			if !closed {
				edit()
			}
			c := connect(ctx, t, dagger.WithWorkdir(workdir))
			headID, err := core.NewQuery(c).CurrentWorkspace().Git().Head().AsWorkspace().ID(ctx)
			require.NoError(t, err)
			side, err := testutil.QueryWithClient[struct {
				Node struct {
					Artifacts struct {
						One struct {
							Value struct{ ID string }
						}
					}
				}
			}](c, t, `query($ws: ID!) { node(id: $ws) { ... on Workspace {
  artifacts(include: ["reader/report"]) { one { value { ... on Check { id } } } }
} } }`, &testutil.QueryOptions{Variables: map[string]any{"ws": headID}})
			require.NoError(t, err)
			require.NotEmpty(t, side.Node.Artifacts.One.Value.ID)
			sideStale := staleSDKCheck(t, c, headID, `id reads: __reads { id }`)
			require.NotEmpty(t, sideStale.Reads.ID, "the side is asked what the SDK's check reads")
			if closed {
				require.NoError(t, c.Close())
				edit()
				c = connect(ctx, t, dagger.WithWorkdir(workdir))
			}

			_, failure := plannedReport(ctx, t, c, core.NewQuery(c).CurrentWorkspace())
			require.Contains(t, failure, "the checkout's data")
			liveID, err := core.NewQuery(c).CurrentWorkspace().ID(ctx)
			require.NoError(t, err)
			liveStale := staleSDKCheck(t, c, liveID, `sync { error { message } }`)
			require.Contains(t, liveStale.Sync.Error.Message, "generated files are not up to date")
		})
	}
}

type plannedStaleCheck struct {
	ID    string
	Reads struct{ ID string }
	Sync  struct {
		Error struct{ Message string }
	}
}

// staleSDKCheck reads fields of the check that what the SDK scope-sdk generates
// in a workspace is up to date.
func staleSDKCheck(t *testctx.T, c *dagger.Client, wsID core.ID, fields string) plannedStaleCheck {
	t.Helper()
	res, err := testutil.QueryWithClient[struct {
		Node struct {
			Artifacts struct {
				One struct{ Value plannedStaleCheck }
			}
		}
	}](c, t, `query($ws: ID!) { node(id: $ws) { ... on Workspace {
  artifacts(include: ["scope-sdk/generate/stale"]) { one { value { ... on Check { `+fields+` } } } }
} } }`, &testutil.QueryOptions{Variables: map[string]any{"ws": wsID}})
	require.NoError(t, err)
	return res.Node.Artifacts.One.Value
}
