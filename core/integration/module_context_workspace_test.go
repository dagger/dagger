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
// the ID of the check as the caller holds it, and the failure it reports. That
// ID is of a label that holds ws over the plan, which equal calls share (see
// Check.__withAddress). The labels of two workspaces made by different calls
// are different even when the plans under them are one, so compare two of these
// IDs with madeAlike, which looks through the label, and never as strings.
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
// planned in, as a +defaultPath directory is, and identifies the plan of the
// check by its content: the plans in two workspaces are the same when that
// file's content is, and differ when it isn't. The plans are compared through
// their labels (see plannedReport).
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

			same, failure := plannedReport(ctx, t, c, side.same)
			require.Contains(t, failure, "committed x")
			require.True(t, madeAlike(t, c, base, same), "an edit that changes nothing")

			other, failure := plannedReport(ctx, t, c, side.base.WithNewFile("other.txt", "edited other"))
			require.Contains(t, failure, "committed x")
			require.True(t, madeAlike(t, c, base, other), "an edit of another file")

			edited, failure := plannedReport(ctx, t, c, side.base.WithNewFile("x.txt", "edited x"))
			require.Contains(t, failure, "edited x")
			require.False(t, madeAlike(t, c, base, edited), "an edit of the file")
		})
	}
}

// A module of a workspace made from a checkout's commit gets that commit's
// repository for a +defaultPath git argument. The plan of a check changes with
// the commit and not with an uncommitted edit. The plans are compared through
// their labels (see plannedReport).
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
	require.False(t, madeAlike(t, c, headID, parentID), "another commit")

	editedID, failure := plannedReport(ctx, t, c, atHead.WithNewFile("other.txt", "edited"))
	require.Contains(t, failure, headSHA)
	require.True(t, madeAlike(t, c, headID, editedID), "an uncommitted edit leaves the ref alone")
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

// Planning the generators of HEAD's workspace leaves a generator of the
// checkout to run on the checkout, as it does a check, even one whose module
// reads the changed file only through a dependency's +defaultPath.
func (ModuleSuite) TestContextSideGeneratorPlanChangesNoRun(ctx context.Context, t *testctx.T) {
	workdir, commit := contextReader(ctx, t, `type Reader {
  pub generate(ws: Workspace!): Changeset! @generate {
    let before = ws.directory(".")
    before.withNewFile("generated.txt", dep.value).changes(before)
  }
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
	})
	// A session reads a file it has read once: edit before it reads anything.
	require.NoError(t, os.WriteFile(filepath.Join(workdir, "data", "x"), []byte("the checkout's data"), 0o644))
	c := connect(ctx, t, dagger.WithWorkdir(workdir))
	generator := func(ws *core.Workspace, fields string) (id, contents string) {
		t.Helper()
		wsID, err := ws.ID(ctx)
		require.NoError(t, err)
		res, err := testutil.QueryWithClient[struct {
			Node struct {
				Artifacts struct {
					FilterTypes struct {
						One struct {
							Value struct {
								ID        string
								Changeset struct {
									After struct{ File struct{ Contents string } }
								}
							}
						}
					}
				}
			}
		}](c, t, `query($ws: ID!) { node(id: $ws) { ... on Workspace {
  artifacts(include: ["reader/generate"]) { filterTypes(types: ["Generator"]) { one { value { ... on Generator { `+fields+` } } } } }
} } }`, &testutil.QueryOptions{Variables: map[string]any{"ws": wsID}})
		require.NoError(t, err)
		value := res.Node.Artifacts.FilterTypes.One.Value
		return value.ID, value.Changeset.After.File.Contents
	}

	sideID, _ := generator(core.NewQuery(c).CurrentWorkspace().Git().Head().AsWorkspace(), "id")
	require.NotEmpty(t, sideID, "the side is planned")
	_, generated := generator(core.NewQuery(c).CurrentWorkspace(), `changeset { after { file(path: "generated.txt") { contents } } }`)
	require.Equal(t, "the checkout's data", generated)
}

// A check that passed on HEAD's workspace does not give its pass to a label of
// the checkout whose module reads the changed file only through a dependency's
// +defaultPath: the checkout runs it again and sees its own data.
func (ModuleSuite) TestContextSidePassChangesNoRun(ctx context.Context, t *testctx.T) {
	contextSidePass(ctx, t, `type Reader {
  pub report: Void @check {
    container.from("`+alpineImage+`").withExec(["test", dep.value, "=", "HEAD's data"]).sync
    null
  }
}
`, nil)
}

// The same, for a check whose receiver holds an observed directory, which can
// stand for an earlier pass of the check when the directory holds what that
// run read of it. The directory is the same on both sides, and what the check
// reads through the dependency is not in it.
func (ModuleSuite) TestContextSidePassWithObservedInputChangesNoRun(ctx context.Context, t *testctx.T) {
	contextSidePass(ctx, t, `type Reader {
  let constant: ObservedDirectory!

  new() {
    self.constant = directory.withNewFile("constant", "x").observed
    self
  }

  pub report: Void @check {
    container.from("`+alpineImage+`").withExec(["test", dep.value, "=", "HEAD's data"]).sync
    null
  }
}
`, nil)
}

// contextSidePass plans the check reader:report of a module that depends on
// dep, whose +defaultPath file the checkout edits, and asks for its pass in
// HEAD's workspace and then in the checkout, in one session: HEAD's passes and
// the checkout's fails. The checks named in first run in HEAD's workspace
// before reader:report does.
func contextSidePass(ctx context.Context, t *testctx.T, reader string, extra map[string]string, first ...string) {
	t.Helper()
	workdir, commit := contextReader(ctx, t, reader)
	files := map[string]string{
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
	}
	for path, contents := range extra {
		files[path] = contents
	}
	commit(files)
	// A session reads a file it has read once: edit before it reads anything.
	require.NoError(t, os.WriteFile(filepath.Join(workdir, "data", "x"), []byte("the checkout's data"), 0o644))
	c := connect(ctx, t, dagger.WithWorkdir(workdir))
	head := core.NewQuery(c).CurrentWorkspace().Git().Head().AsWorkspace()
	for _, name := range first {
		require.True(t, checkPasses(ctx, t, c, head, "reader/"+name), "%s passes in HEAD's workspace", name)
	}
	require.True(t, readerPasses(ctx, t, c, head), "HEAD's data passes")
	require.False(t, readerPasses(ctx, t, c, core.NewQuery(c).CurrentWorkspace()), "the checkout's data fails, and does not take HEAD's pass")
}

// A check that gets what the dependency's +defaultPath file holds from a
// function of another module does not give its pass to the checkout when
// another check had called that function before it in HEAD's workspace: the
// check gets the function's cached answer, which its work never read itself.
func (ModuleSuite) TestContextWarmHelperPassChangesNoRun(ctx context.Context, t *testctx.T) {
	contextSidePass(ctx, t, `type Reader {
  let constant: ObservedDirectory!

  new() {
    self.constant = directory.withNewFile("constant", "x").observed
    self
  }

  pub warm: Void @check {
    container.from("`+alpineImage+`").withExec(["test", helper.data, "=", "HEAD's data"]).sync
    null
  }

  pub report: Void @check {
    container.from("`+alpineImage+`").withExec(["test", helper.data, "=", "HEAD's data"]).sync
    null
  }
}
`, map[string]string{
		"reader/dagger.json": `{"name":"reader","engineVersion":"latest","sdk":{"source":"dang"},"dependencies":[{"name":"helper","source":"../helper"}]}`,
		"helper/dagger.json": `{"name":"helper","engineVersion":"latest","sdk":{"source":"dang"},"dependencies":[{"name":"dep","source":"../dep"}]}`,
		"helper/main.dang": `type Helper {
  pub data: String! { dep.value }
}
`,
	}, "warm")
}

// A check that passed in the checkout does not give its pass to a run in the
// same checkout after a file changed that only a dependency's +defaultPath
// reads, though the observed directory the check was given changed in a file
// it did not read: what a run read of its observed directories is no record of
// what the dependency read.
func (ModuleSuite) TestContextObservedPassChangesNoRun(ctx context.Context, t *testctx.T) {
	workdir, commit := contextReader(ctx, t, `type Reader {
  let data: ObservedDirectory!

  new(ws: Workspace!) {
    self.data = ws.directory("observed").observed
    self
  }

  pub report: Void @check {
    container.from("`+alpineImage+`").
      withMountedObservedDirectory("/src", data).
      withExec(["cat", "/src/read"]).
      withExec(["test", dep.value, "=", "original data"]).
      sync
    null
  }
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
		"data/x":          "original data",
		"observed/read":   "read",
		"observed/unread": "one",
	})
	passes := func() bool {
		t.Helper()
		c := connect(ctx, t, dagger.WithWorkdir(workdir))
		defer c.Close()
		return readerPasses(ctx, t, c, core.NewQuery(c).CurrentWorkspace())
	}
	require.True(t, passes(), "the original data passes")

	// A session reads a file it has read once: edit before the next reads anything.
	require.NoError(t, os.WriteFile(filepath.Join(workdir, "data", "x"), []byte("edited data"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(workdir, "observed", "unread"), []byte("two"), 0o644))
	require.False(t, passes(), "the edited data fails, and does not take the earlier pass")
}

// readerPasses reports whether the check reader:report passes in ws.
func readerPasses(ctx context.Context, t *testctx.T, c *dagger.Client, ws *core.Workspace) bool {
	t.Helper()
	return checkPasses(ctx, t, c, ws, "reader/report")
}

// checkPasses reports whether the check at path passes in ws.
func checkPasses(ctx context.Context, t *testctx.T, c *dagger.Client, ws *core.Workspace, path string) bool {
	t.Helper()
	wsID, err := ws.ID(ctx)
	require.NoError(t, err)
	res, err := testutil.QueryWithClient[struct {
		Node struct {
			Artifacts struct {
				One struct {
					Value struct{ Pass bool }
				}
			}
		}
	}](c, t, `query($ws: ID!, $path: String!) { node(id: $ws) { ... on Workspace {
  artifacts(include: [$path]) { one { value { ... on Check { pass } } } }
} } }`, &testutil.QueryOptions{Variables: map[string]any{"ws": wsID, "path": path}})
	require.NoError(t, err)
	return res.Node.Artifacts.One.Value.Pass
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

// A generator that ran on HEAD's workspace does not give its changeset to a
// label of the checkout, whose module reads the changed file only through a
// dependency's +defaultPath.
func (ModuleSuite) TestContextSideGeneratorRunChangesNoRun(ctx context.Context, t *testctx.T) {
	workdir, commit := contextReader(ctx, t, `type Reader {
  pub generate: Changeset! @generate {
    directory.withNewFile("generated.txt", dep.value).changes(directory)
  }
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
	})
	// A session reads a file it has read once: edit before it reads anything.
	require.NoError(t, os.WriteFile(filepath.Join(workdir, "data", "x"), []byte("the checkout's data"), 0o644))
	c := connect(ctx, t, dagger.WithWorkdir(workdir))
	generated := func(ws *core.Workspace) string {
		t.Helper()
		wsID, err := ws.ID(ctx)
		require.NoError(t, err)
		res, err := testutil.QueryWithClient[struct {
			Node struct {
				Artifacts struct {
					FilterTypes struct {
						One struct {
							Value struct {
								Changeset struct {
									After struct{ File struct{ Contents string } }
								}
							}
						}
					}
				}
			}
		}](c, t, `query($ws: ID!) { node(id: $ws) { ... on Workspace {
  artifacts(include: ["reader/generate"]) { filterTypes(types: ["Generator"]) { one { value { ... on Generator { changeset { after { file(path: "generated.txt") { contents } } } } } } } }
} } }`, &testutil.QueryOptions{Variables: map[string]any{"ws": wsID}})
		require.NoError(t, err)
		return res.Node.Artifacts.FilterTypes.One.Value.Changeset.After.File.Contents
	}

	require.Equal(t, "HEAD's data", generated(core.NewQuery(c).CurrentWorkspace().Git().Head().AsWorkspace()))
	require.Equal(t, "the checkout's data", generated(core.NewQuery(c).CurrentWorkspace()))
}

// A plain function that reads a changed file only through a dependency's
// +defaultPath answers for the checkout with the checkout's file, though the
// same function was called on HEAD's workspace before, in another session as
// dagger call would.
func (ModuleSuite) TestContextPlainCallChangesNoRun(ctx context.Context, t *testctx.T) {
	workdir, commit := contextReader(ctx, t, `type Reader {
  pub value: String! { dep.value }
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
	})
	// A session reads a file it has read once: edit before it reads anything.
	require.NoError(t, os.WriteFile(filepath.Join(workdir, "data", "x"), []byte("the checkout's data"), 0o644))
	valueOf := func(workspace func(*core.Query) *core.Workspace) string {
		t.Helper()
		c := connect(ctx, t, dagger.WithWorkdir(workdir))
		defer c.Close()
		require.NoError(t, workspace(core.NewQuery(c)).ModuleSource("/reader").AsModule().Serve(ctx))
		res, err := testutil.QueryWithClient[struct {
			Reader struct{ Value string }
		}](c, t, `{ reader { value } }`, nil)
		require.NoError(t, err)
		return res.Reader.Value
	}

	require.Equal(t, "HEAD's data", valueOf(func(q *core.Query) *core.Workspace { return q.CurrentWorkspace().Git().Head().AsWorkspace() }))
	require.Equal(t, "the checkout's data", valueOf(func(q *core.Query) *core.Workspace { return q.CurrentWorkspace() }))
}
