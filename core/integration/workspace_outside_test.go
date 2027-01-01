package core

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"dagger.io/dagger/engineconn"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// outsideDang has the tools of a file and shell agent whose paths are those of
// a machine: the project at /workspace, and everything else beside it.
const outsideDang = `
type Files {
  agent(base: LLM!): LLM! @agent {
    base.withTools(currentNode)
  }

  let rooted(ws: Workspace!): Workspace! { ws.withRoot("/workspace") }

  @cache(policy: FunctionCachePolicy.NEVER)
  write(ws: Workspace!, path: String!, contents: String!): Workspace! {
    rooted(ws).withNewFile(path, contents)
  }

  @cache(policy: FunctionCachePolicy.NEVER)
  read(ws: Workspace!, path: String!): String! { rooted(ws).file(path).contents }

  @cache(policy: FunctionCachePolicy.NEVER)
  glob(ws: Workspace!, pattern: String!): String! { rooted(ws).glob(pattern).join(" ") }

  @cache(policy: FunctionCachePolicy.NEVER)
  search(ws: Workspace!, pattern: String!, paths: [String!]! = []): String! {
    rooted(ws).search(pattern: pattern, paths: paths).{{filePath}}.map { r => r.filePath }.join(" ")
  }

  @cache(policy: FunctionCachePolicy.NEVER)
  shell(ws: Workspace!, script: String!): Workspace! {
    let fs = rooted(ws)
    let before = container.from("alpine:3.22")
      .withDirectory("/tmp", fs.directory("/tmp"))
      .withDirectory("/workspace", ws.directory("/"))
      .withWorkdir("/workspace")
    let after = before.withExec(["sh", "-ec", script]).sync
    fs.withChanges(after.directory("/workspace").changes(before.directory("/workspace")))
      .withNewDirectory("/tmp", after.directory("/tmp"))
  }

  @cache(policy: FunctionCachePolicy.NEVER)
  commit(ws: Workspace!, message: String!): Workspace! {
    ws.withCommit(ws.git.uncommitted, message, "2026-09-05T12:00:00Z")
  }

  # Written like any existing repository switch: it knows nothing of outside
  # files.
  @cache(policy: FunctionCachePolicy.NEVER)
  checkout(llm: LLM!, url: String!): LLM! {
    llm.withWorkspace(git(url).head.asWorkspace)
  }

  # What a module that never heard of outside files sees.
  @cache(policy: FunctionCachePolicy.NEVER)
  plain(ws: Workspace!): String! {
    ws.root + " " + ws.cwd + " " + ws.directory("/").glob("**").join(" ")
  }

  @cache(policy: FunctionCachePolicy.NEVER)
  mount(ws: Workspace!, path: String!, url: String!): Workspace! {
    rooted(ws).withMountedDirectory(path, git(url).head.tree)
  }

  # The next two change nothing in the files.
  @cache(policy: FunctionCachePolicy.NEVER)
  branch(url: String!, name: String!): Workspace! { git(url).branch(name).asWorkspace }

  @cache(policy: FunctionCachePolicy.NEVER)
  remote(url: String!, name: String!): Workspace! { git(url).withRemote(name, url).head.asWorkspace }

  # Any project with this module has this one check.
  verify: Void @check { null }
}
`

// onWorkspace runs a selection on a workspace by ID.
func onWorkspace(ctx context.Context, t *testctx.T, c *dagger.Client, id core.ID, selection string) (gjson.Result, error) {
	t.Helper()
	var res map[string]any
	if err := c.Do(ctx, &dagger.Request{
		Query:     `query($id: ID!) { node(id: $id) { ... on Workspace { ` + selection + ` } } }`,
		Variables: map[string]any{"id": string(id)},
	}, &dagger.Response{Data: &res}); err != nil {
		return gjson.Result{}, err
	}
	raw, err := json.Marshal(res)
	require.NoError(t, err)
	return gjson.GetBytes(raw, "node"), nil
}

func strs(r gjson.Result) []string {
	out := []string{}
	for _, v := range r.Array() {
		out = append(out, v.String())
	}
	return out
}

// TestWorkspaceOutside: every kind of workspace keeps files outside its
// project, which nothing that describes the project shows.
func (WorkspaceAPISuite) TestWorkspaceOutside(ctx context.Context, t *testctx.T) {
	project := func(c *dagger.Client) *core.Directory {
		return core.NewQuery(c).Directory().
			WithNewFile("base.txt", "base\n").
			WithNewFile("sub/marker", "m\n").
			WithNewFile("tmp/keep.txt", "the project's own needle\n").
			WithNewFile("mnt/own/own.txt", "own\n")
	}
	hostCheckout := func(ctx context.Context, t *testctx.T) string {
		workdir := t.TempDir()
		initGitRepo(ctx, t, workdir)
		for name, contents := range map[string]string{
			"base.txt": "base\n", "sub/marker": "m\n",
			"tmp/keep.txt": "the project's own needle\n", "mnt/own/own.txt": "own\n",
		} {
			require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(workdir, name)), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(workdir, name), []byte(contents), 0o644))
		}
		return workdir
	}

	for _, kind := range []string{"directory", "git ref", "local checkout", "pending edits"} {
		t.Run(kind, func(ctx context.Context, t *testctx.T) {
			var c *dagger.Client
			var ws *core.Workspace
			switch kind {
			case "directory":
				c = connect(ctx, t)
				ws = project(c).AsWorkspace()
			case "git ref":
				c = connect(ctx, t)
				daemon, url := gitService(ctx, t, c, project(c))
				ws = core.NewQuery(c).Git(url, core.GitOpts{ExperimentalServiceHost: daemon}).Head().AsWorkspace()
			default:
				c = connect(ctx, t, dagger.WithWorkdir(hostCheckout(ctx, t)))
				ws = core.NewQuery(c).CurrentWorkspace()
			}
			if kind == "pending edits" {
				ws = ws.WithNewFile("pending.txt", "pending\n")
			}
			before, err := ws.Directory("/").Glob(ctx, "**")
			require.NoError(t, err)
			wantAdded, err := ws.Changes().AddedPaths(ctx)
			require.NoError(t, err)
			id, err := ws.ID(ctx)
			require.NoError(t, err)

			got, err := onWorkspace(ctx, t, c, id, `withRoot(path: "/workspace") {
				withNewFile(path: "/tmp/notes.md", contents: "a needle\n") {
				withNewFile(path: "/data/deep/x.txt", contents: "x\n") { withoutFile(path: "/data/deep/x.txt") {
					id root cwd
					notes: file(path: "/tmp/notes.md") { contents }
					relative: file(path: "../tmp/notes.md") { contents }
					own: file(path: "tmp/keep.txt") { contents }
					ownAbs: file(path: "/workspace/tmp/keep.txt") { contents }
					ownMnt: file(path: "/workspace/mnt/own/own.txt") { contents }
					tmp: directory(path: "/tmp") { entries }
					top: directory(path: "/") { entries tmp: directory(path: "tmp") { entries } ws: directory(path: "workspace") { glob(pattern: "**") } }
					here: directory(path: ".") { glob(pattern: "**") }
					searchDefault: search(pattern: "needle") { filePath }
					searchTmp: search(pattern: "needle", paths: ["/tmp"]) { filePath }
					searchAll: search(pattern: "needle", paths: ["/"]) { filePath }
					globDefault: glob(pattern: "**/*.md")
					globTmp: glob(pattern: "/tmp/**")
					globProject: glob(pattern: "/workspace/*.txt")
					up: findUp(name: "marker", from: "sub")
					upOutside: findUp(name: "notes.md", from: "/tmp")
					upNone: findUp(name: "notes.md", from: "sub")
					globTop: glob(pattern: "/*")
					globAll: glob(pattern: "/**/*.txt")
					slashName: directory(path: "/", include: ["base.txt"]) { glob(pattern: "**") }
					slashDeep: directory(path: "/", include: ["**/base.txt"]) { glob(pattern: "**/*.txt") }
					projectName: directory(path: "/workspace", include: ["base.txt"]) { entries }
					changes { addedPaths modifiedPaths removedPaths }
					atSlash: withRoot(path: "/") { root cwd directory(path: "/") { glob(pattern: "**") } }
				} } } }`)
			require.NoError(t, err)
			got = got.Get("withRoot.withNewFile.withNewFile.withoutFile")

			require.Equal(t, "/workspace", got.Get("root").String())
			require.Equal(t, "/workspace", got.Get("cwd").String())
			require.Equal(t, "a needle\n", got.Get("notes.contents").String())
			require.Equal(t, "a needle\n", got.Get("relative.contents").String())
			require.Equal(t, "the project's own needle\n", got.Get("own.contents").String())
			require.Equal(t, "the project's own needle\n", got.Get("ownAbs.contents").String())
			require.Equal(t, "own\n", got.Get("ownMnt.contents").String())
			require.Equal(t, []string{"notes.md"}, strs(got.Get("tmp.entries")))
			require.ElementsMatch(t, []string{"data/", "tmp/", "workspace/"}, strs(got.Get("top.entries")))
			require.Equal(t, []string{"notes.md"}, strs(got.Get("top.tmp.entries")))
			require.ElementsMatch(t, before, strs(got.Get("top.ws.glob")))
			require.ElementsMatch(t, before, strs(got.Get("here.glob")))
			require.Equal(t, []string{"tmp/keep.txt"}, strs(got.Get("searchDefault.#.filePath")))
			require.Equal(t, []string{"/tmp/notes.md"}, strs(got.Get("searchTmp.#.filePath")))
			require.ElementsMatch(t, []string{"/tmp/notes.md", "tmp/keep.txt"}, strs(got.Get("searchAll.#.filePath")))
			require.Empty(t, strs(got.Get("globDefault")))
			require.Equal(t, []string{"/tmp/notes.md"}, strs(got.Get("globTmp")))
			require.Contains(t, strs(got.Get("globProject")), "/workspace/base.txt")
			require.Equal(t, "/workspace/sub/marker", got.Get("up").String())
			require.Equal(t, "/tmp/notes.md", got.Get("upOutside").String())
			require.False(t, got.Get("upNone").Exists() && got.Get("upNone").Type != gjson.Null)
			// The path / is the whole filesystem, as in a container.
			require.ElementsMatch(t, []string{"/data/", "/tmp/", "/workspace/"}, strs(got.Get("globTop")))
			require.Subset(t, strs(got.Get("globAll")), []string{"/workspace/base.txt", "/workspace/tmp/keep.txt"})
			require.Empty(t, strs(got.Get("slashName.glob")), "the project's file is workspace/base.txt there")
			require.Equal(t, []string{"workspace/base.txt"}, strs(got.Get("slashDeep.glob")))
			require.Equal(t, []string{"base.txt"}, strs(got.Get("projectName.entries")))
			require.ElementsMatch(t, wantAdded, strs(got.Get("changes.addedPaths")))
			require.Empty(t, strs(got.Get("changes.modifiedPaths")))
			require.Empty(t, strs(got.Get("changes.removedPaths")))
			// Code that never sets a root sees exactly the project it saw before.
			require.Equal(t, "/", got.Get("atSlash.root").String())
			require.Equal(t, "/", got.Get("atSlash.cwd").String())
			require.ElementsMatch(t, before, strs(got.Get("atSlash.directory.glob")))

			// A checkout with no commit has no Git status with or without this.
			_, gitErr := ws.Git().Uncommitted().AddedPaths(ctx)
			t.Logf("git status without outside files: %v", gitErr)
			if kind != "directory" && gitErr == nil {
				git, err := onWorkspace(ctx, t, c, core.ID(got.Get("id").String()), `git { uncommitted { addedPaths } }`)
				require.NoError(t, err)
				for _, p := range strs(git.Get("git.uncommitted.addedPaths")) {
					require.NotContains(t, p, "notes.md")
				}
			}
		})
	}

	t.Run("nothing outside is exported", func(ctx context.Context, t *testctx.T) {
		workdir := hostCheckout(ctx, t)
		// A file only the host's own /tmp has must not be readable, and one only
		// the workspace's /tmp has must not reach the host.
		hostFile, err := os.CreateTemp("/tmp", "outside-host-*")
		require.NoError(t, err)
		t.Cleanup(func() { os.Remove(hostFile.Name()) })
		c := connect(ctx, t, dagger.WithWorkdir(workdir))
		id, err := core.NewQuery(c).CurrentWorkspace().ID(ctx)
		require.NoError(t, err)

		_, err = onWorkspace(ctx, t, c, id, `withRoot(path: "/workspace") { file(path: "`+hostFile.Name()+`") { contents } }`)
		require.Error(t, err)

		name := "outside-" + strings.ToLower(filepath.Base(hostFile.Name())) + ".md"
		mounted, err := core.NewQuery(c).Directory().WithNewFile("mounted.txt", "x").ID(ctx)
		require.NoError(t, err)
		_, err = onWorkspace(ctx, t, c, id, `withRoot(path: "/workspace") {
			withNewFile(path: "/tmp/`+name+`", contents: "x") { withMountedDirectory(path: "/mnt/`+name+`", source: "`+string(mounted)+`") {
			withNewFile(path: "/workspace/staged.txt", contents: "staged") { export } } } }`)
		require.NoError(t, err)
		require.FileExists(t, filepath.Join(workdir, "staged.txt"))
		for _, dir := range []string{"/tmp", "/mnt", filepath.Join(workdir, "tmp"), filepath.Join(workdir, "mnt")} {
			_, err := os.Lstat(filepath.Join(dir, name))
			require.ErrorIs(t, err, os.ErrNotExist)
		}
	})

	t.Run("mounts in the project and outside it", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		srcID, err := core.NewQuery(c).Directory().WithNewFile("lib.txt", "lib").ID(ctx)
		require.NoError(t, err)
		id, err := project(c).AsWorkspace().ID(ctx)
		require.NoError(t, err)
		got, err := onWorkspace(ctx, t, c, id, `withMountedDirectory(path: "mnt/lib", source: "`+string(srcID)+`") {
			withRoot(path: "/workspace") { withNewFile(path: "/mnt/other/below.txt", contents: "below") {
			withMountedDirectory(path: "/mnt/other", source: "`+string(srcID)+`") {
				id
				in: file(path: "mnt/lib/lib.txt") { contents }
				inAbs: file(path: "/workspace/mnt/lib/lib.txt") { contents }
				out: file(path: "/mnt/other/lib.txt") { contents }
				other: directory(path: "/mnt/other") { entries }
				mnt: directory(path: "/mnt") { glob(pattern: "**") }
				top: directory(path: "/") { glob(pattern: "**") }
				globbed: glob(pattern: "/mnt/other/*")
				globbedMissing: glob(pattern: "/nowhere/*")
				searched: search(pattern: "lib", paths: ["/mnt"], filesOnly: true) { filePath }
				project: directory(path: ".") { glob(pattern: "mnt/**") }
				changes { isEmpty }
				withNewFile(path: "/mnt/other/edited.txt", contents: "edited") {
					directory(path: "/mnt/other") { entries }
					withoutMount(path: "/mnt/other") {
						unmounted: directory(path: "/mnt/other") { entries }
						in: file(path: "mnt/lib/lib.txt") { contents }
					}
				}
			} } } }`)
		require.NoError(t, err)
		got = got.Get("withMountedDirectory.withRoot.withNewFile.withMountedDirectory")
		require.Equal(t, "lib", got.Get("in.contents").String())
		require.Equal(t, "lib", got.Get("inAbs.contents").String())
		require.Equal(t, "lib", got.Get("out.contents").String())
		// A mount shadows what is beneath it, in the project or outside it.
		require.Equal(t, []string{"lib.txt"}, strs(got.Get("other.entries")))
		require.Contains(t, strs(got.Get("mnt.glob")), "other/lib.txt")
		require.Subset(t, strs(got.Get("top.glob")), []string{
			"mnt/other/lib.txt", "workspace/mnt/lib/lib.txt", "workspace/mnt/own/own.txt",
		})
		require.Equal(t, []string{"/mnt/other/lib.txt"}, strs(got.Get("globbed")))
		require.Empty(t, strs(got.Get("globbedMissing")))
		require.Equal(t, []string{"/mnt/other/lib.txt"}, strs(got.Get("searched.#.filePath")))
		require.NotContains(t, got.Get("project.glob").String(), "other")
		require.True(t, got.Get("changes.isEmpty").Bool())
		require.Equal(t, []string{"edited.txt", "lib.txt"}, strs(got.Get("withNewFile.directory.entries")))
		require.Equal(t, []string{"below.txt"}, strs(got.Get("withNewFile.withoutMount.unmounted.entries")))
		require.Equal(t, "lib", got.Get("withNewFile.withoutMount.in.contents").String())

		for call, want := range map[string]string{
			`withoutDirectory(path: "/mnt/other") { id }`:                                        "use withoutMount",
			`withoutDirectory(path: "/") { id }`:                                                 "it holds the project, which is at /workspace",
			`withNewFile(path: "/workspace", contents: "") { directory(path: ".") { entries } }`: "a directory",
			`withRoot(path: "relative") { id }`:                                                  "must be an absolute path",
		} {
			_, err := onWorkspace(ctx, t, c, core.ID(got.Get("id").String()), call)
			require.ErrorContains(t, err, want, call)
		}
	})

	// A container gets a directory with its mounts, and gives it back edited.
	t.Run("write over mounts", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		q := core.NewQuery(c)
		idOf := func(dir *core.Directory) string {
			t.Helper()
			id, err := dir.ID(ctx)
			require.NoError(t, err)
			return string(id)
		}
		wsID, err := q.Directory().AsWorkspace().ID(ctx)
		require.NoError(t, err)
		one, err := q.Directory().WithNewFile("one.txt", "one").File("one.txt").ID(ctx)
		require.NoError(t, err)
		start, err := onWorkspace(ctx, t, c, wsID, `withRoot(path: "/workspace") { withNewFile(path: "/mnt/key", contents: "key") {
			withMountedDirectory(path: "/mnt/lib", source: "`+idOf(q.Directory().WithNewFile("lib.txt", "lib").WithNewFile("key", "key").WithNewFile("old.txt", "old"))+`") {
			withMountedDirectory(path: "/mnt/lib/nested", source: "`+idOf(q.Directory().WithNewFile("nested.txt", "nested"))+`") {
			withMountedFile(path: "/mnt/one.txt", source: "`+string(one)+`") {
				id directory(path: "/mnt") { id }
			} } } } }`)
		require.NoError(t, err)
		start = start.Get("withRoot.withNewFile.withMountedDirectory.withMountedDirectory.withMountedFile")
		id := core.ID(start.Get("id").String())

		// Everything about each file: Git records only some of it.
		list := func(dir *core.Directory, script string) (*core.Directory, []string) {
			t.Helper()
			ctr := q.Container().From(alpineImage).WithDirectory("/mnt", dir).WithWorkdir("/mnt").WithExec([]string{"sh", "-ec",
				script + `find . -mindepth 1 | sort | while read p; do echo "$(stat -c '%n %a %u:%g' "$p") $(test -d "$p" || cat "$p")"; done`})
			out, err := ctr.Stdout(ctx)
			require.NoError(t, err)
			return ctr.Directory("/mnt"), strings.Split(strings.TrimSpace(out), "\n")
		}
		mnt := core.Ref[*core.Directory](q, core.ID(start.Get("directory.id").String()))
		edited, want := list(mnt, `
			echo edited | tee lib/lib.txt lib/nested/nested.txt one.txt lib/new.txt new.txt >/dev/null
			rm lib/old.txt; mkdir -m 700 lib/dir; chmod 700 lib lib/nested
			chmod 600 key lib/key one.txt; chown 1000:1000 new.txt lib/new.txt lib/nested
		`)
		require.Subset(t, want, []string{"./key 600 0:0 key", "./lib/key 600 0:0 key", "./lib 700 0:0 ", "./lib/new.txt 644 1000:1000 edited"})

		state := `directory(path: "/mnt") { id } lib: directory(path: "/mnt/lib") { entries } changes { isEmpty }
			withoutMount(path: "/mnt") { directory(path: "/mnt") { glob(pattern: "**") } }`
		got, err := onWorkspace(ctx, t, c, id, `
			replaced: withNewDirectory(path: "/mnt", source: "`+idOf(edited)+`") { `+state+` }
			merged: withDirectory(path: "/mnt", source: "`+idOf(edited)+`") { `+state+` }
			partly: withDirectory(path: "/mnt", source: "`+idOf(q.Directory().WithNewFile("extra.txt", ""))+`") { directory(path: "/mnt") { glob(pattern: "**/*.txt") } }`)
		require.NoError(t, err)
		for call, want := range map[string][]string{"replaced": want, "merged": append(want, "./lib/old.txt 644 0:0 old")} {
			_, listed := list(core.Ref[*core.Directory](q, core.ID(got.Get(call+".directory.id").String())), "")
			require.ElementsMatch(t, want, listed, call)
			require.Contains(t, strs(got.Get(call+".lib.entries")), "new.txt")
			require.True(t, got.Get(call+".changes.isEmpty").Bool())
			require.ElementsMatch(t, []string{"key", "new.txt"}, strs(got.Get(call+".withoutMount.directory.glob")), "nothing of the mounts is beneath them")
		}
		require.ElementsMatch(t, []string{"extra.txt", "lib/lib.txt", "lib/nested/nested.txt", "lib/old.txt", "one.txt"}, strs(got.Get("partly.directory.glob")))

		_, err = onWorkspace(ctx, t, c, id, `withNewDirectory(path: "/mnt", source: "`+idOf(edited.WithoutDirectory("lib/nested"))+`") { id }`)
		require.ErrorContains(t, err, `must have what is mounted at "/mnt/lib/nested"; use withoutMount`)
	})

	// The reason to mount outside the project: whatever a module finds in the
	// project, such as what to check, it doesn't find in what is mounted there.
	for _, kind := range []string{"directory", "git ref"} {
		t.Run("modules find nothing in mounts outside the project, from a "+kind, func(ctx context.Context, t *testctx.T) {
			c := connect(ctx, t)
			q := core.NewQuery(c)
			main := q.Directory().
				WithNewFile("dagger.toml", "[modules.gomods]\nsource = \"gomods\"\n").
				WithNewFile("gomods/dagger.json", `{"name":"gomods","engineVersion":"v1.0.0-0","sdk":"dang"}`).
				WithNewFile("gomods/main.dang", `
type Gomods {
  modules(ws: Workspace!): Modules! { Modules(paths: ws.findRoots(markers: ["go.mod"])) }
  globbed(ws: Workspace!): Modules! { Modules(paths: ws.glob("**/go.mod")) }
  searched(ws: Workspace!): Modules! {
    Modules(paths: ws.search(pattern: "^module", globs: ["**/go.mod"]).{{filePath}}.map { r => r.filePath })
  }
  read(ws: Workspace!): Modules! { Modules(paths: ws.directory("/").glob("**/go.mod")) }
  filtered(ws: Workspace!): Modules! {
    Modules(paths: ws.directory("/", include: ["**/go.mod"]).glob("**/go.mod"))
  }
}
type Modules @collection {
  pub paths: [String!]! @keys
  module(path: String!): Module! @get { Module(path: path) }
}
type Module {
  pub path: String!
  test: Void @check {
    if (path.contains("mnt")) { raise "checked a mounted project" } else { null }
  }
  generate: Changeset! @generate { directory.changes(directory) }
}
`).
				WithNewFile("go.mod", "module own\n")
			ws := main.AsWorkspace()
			gitState := ""
			if kind == "git ref" {
				daemon, url := gitService(ctx, t, c, main)
				ws = q.Git(url, core.GitOpts{ExperimentalServiceHost: daemon}).Head().AsWorkspace()
				gitState = `git { uncommitted { isEmpty } }`
			}
			id, err := ws.ID(ctx)
			require.NoError(t, err)
			// Another project, with modules and a Go module of its own.
			mounted, err := q.Directory().
				WithNewFile("go.mod", "module mounted\n").
				WithNewFile("dagger.toml", "[modules.theirs]\nsource = \"theirs\"\n").
				WithNewFile("theirs/dagger.json", `{"name":"theirs","engineVersion":"v1.0.0-0","sdk":"dang"}`).
				WithNewFile("theirs/main.dang", "type Theirs { test: Void @check { raise \"checked a mounted project\" } }\n").
				ID(ctx)
			require.NoError(t, err)

			// Every check and generator, listed and run.
			all := `artifacts {
			checks: filterTypes(types: ["Check"]) { items { uri } asChecks { pass } }
			generators: filterTypes(types: ["Generator"]) { items { uri } asGenerators { changeset { isEmpty } } }
		}`
			got, err := onWorkspace(ctx, t, c, id, all+`
			inProject: withMountedDirectory(path: "mnt/x", source: "`+string(mounted)+`") { `+all+` }
			withRoot(path: "/workspace") { withMountedDirectory(path: "/mnt/x", source: "`+string(mounted)+`") {
				`+all+`
				file(path: "/mnt/x/go.mod") { contents }
				search(pattern: "^module mounted", paths: ["/mnt/x"]) { filePath }
				glob(pattern: "/mnt/x/**/*.dang")
				changes { isEmpty } `+gitState+`
			} }`)
			require.NoError(t, err)
			// The test and the generator's staleness check of one module, found in
			// each of the five ways.
			require.Len(t, got.Get("artifacts.checks.items").Array(), 10)
			require.Len(t, got.Get("artifacts.generators.items").Array(), 5)
			require.NotContains(t, got.Get("artifacts.checks.asChecks").String(), "false")

			outside := got.Get("withRoot.withMountedDirectory")
			require.JSONEq(t, got.Get("artifacts").Raw, outside.Get("artifacts").Raw)
			require.Equal(t, "module mounted\n", outside.Get("file.contents").String())
			require.Equal(t, []string{"/mnt/x/go.mod"}, strs(outside.Get("search.#.filePath")))
			require.Equal(t, []string{"/mnt/x/theirs/main.dang"}, strs(outside.Get("glob")))
			require.True(t, outside.Get("changes.isEmpty").Bool())
			if gitState != "" {
				require.True(t, outside.Get("git.uncommitted.isEmpty").Bool())
			}

			// A mount in the project is part of what modules see.
			require.Len(t, got.Get("inProject.artifacts.checks.items").Array(), 20)
			require.Len(t, got.Get("inProject.artifacts.generators.items").Array(), 10)
			require.Contains(t, got.Get("inProject.artifacts.checks.asChecks").String(), "false")
		})
	}

	// A module finds the project at / however its caller placed it, whichever
	// API version it has. So does the caller with what the module returns.
	t.Run("the root ends at a module", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		const callee = `
type %s {
  look(ws: Workspace!): String! { ws.cwd + " " + ws.directory("/").entries.join(" ") }
  looks(all: [Workspace!]!): [String!]! { all.{{cwd}}.map { ws => ws.cwd } }
  edit(ws: Workspace!): Workspace! { ws.withNewFile("/edited.txt", "edited") }
  edits(ws: Workspace!): [Workspace!]! { [ws, ws.withNewFile("/edited.txt", "edited")] }
}
`
		mod := core.NewQuery(c).Directory().
			WithNewFile("dagger.json", `{"name":"caller","engineVersion":"latest","sdk":"dang","dependencies":[{"name":"older","source":"older"},{"name":"newer","source":"newer"}]}`).
			WithNewFile("main.dang", `
type Caller {
  let ws: Workspace! {
    directory.withNewFile("base.txt", "base").asWorkspace.withRoot("/workspace").withNewFile("/tmp/notes.md", "notes")
  }
  let kept(ws: Workspace!): String! { ws.root + " " + ws.withRoot("/workspace").file("/tmp/notes.md").contents }
  callOlder: [String!]! {
    [older.look(ws), older.looks([ws, ws]).join(" "), older.edit(ws).directory("/").entries.join(" "), kept(older.edit(ws)), older.edits(ws).{{root}}.map { ws => ws.root }.join(" ")]
  }
  callNewer: [String!]! {
    [newer.look(ws), newer.looks([ws, ws]).join(" "), newer.edit(ws).directory("/").entries.join(" "), kept(newer.edit(ws)), newer.edits(ws).{{root}}.map { ws => ws.root }.join(" ")]
  }
}
`).
			WithNewFile("older/dagger.json", `{"name":"older","engineVersion":"v1.0.0-0","sdk":"dang"}`).
			WithNewFile("older/main.dang", fmt.Sprintf(callee, "Older")).
			WithNewFile("newer/dagger.json", `{"name":"newer","engineVersion":"latest","sdk":"dang"}`).
			WithNewFile("newer/main.dang", fmt.Sprintf(callee, "Newer"))
		require.NoError(t, mod.AsModule().Serve(ctx, core.ModuleServeOpts{}))
		var res struct {
			Caller struct{ CallOlder, CallNewer []string }
		}
		require.NoError(t, c.Do(ctx, &dagger.Request{Query: `{ caller { callOlder callNewer } }`}, &dagger.Response{Data: &res}))
		want := []string{"/ base.txt", "/ /", "base.txt edited.txt", "/ notes", "/ /"}
		require.Equal(t, want, res.Caller.CallOlder)
		require.Equal(t, want, res.Caller.CallNewer)
	})

	// Fields that know nothing of roots act on the project, and keep the root.
	t.Run("project operations", func(ctx context.Context, t *testctx.T) {
		workdir, git := workspaceExportCheckout(ctx, t)
		require.NoError(t, os.WriteFile(filepath.Join(workdir, "base.txt"), []byte("base\n"), 0o644))
		require.NoError(t, os.MkdirAll(filepath.Join(workdir, "lib"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(workdir, "lib/dagger.json"), []byte(`{"name":"lib","engineVersion":"v1.0.0-0","sdk":"dang"}`), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(workdir, "lib/main.dang"), []byte("type Lib { hi: String! { \"hi\" } }\n"), 0o644))
		git("add", "-A")
		git("commit", "-m", "base")
		require.NoError(t, os.WriteFile(filepath.Join(workdir, "base.txt"), []byte("edited on the host\n"), 0o644))

		c := connect(ctx, t, dagger.WithWorkdir(workdir))
		id, err := core.NewQuery(c).CurrentWorkspace().ID(ctx)
		require.NoError(t, err)
		// Each result is the project with this change, whole, and the outside.
		state := `root outside: file(path: "/tmp/notes.md") { contents } mounted: file(path: "/mnt/other/mounted.txt") { contents } project: directory(path: "/workspace", exclude: [".git"]) { glob(pattern: "**") }`
		mounted, err := core.NewQuery(c).Directory().WithNewFile("mounted.txt", "mounted\n").ID(ctx)
		require.NoError(t, err)
		rooted, err := onWorkspace(ctx, t, c, id, `withRoot(path: "/workspace") {
			withMountedDirectory(path: "/mnt/other", source: "`+string(mounted)+`") {
			withNewFile(path: "/tmp/notes.md", contents: "notes\n") { withNewFile(path: "/workspace/pending.txt", contents: "pending\n") {
				id `+state+` changes { addedPaths asPatch { contents } }
			} } } }`)
		require.NoError(t, err)
		rooted = rooted.Get("withRoot.withMountedDirectory.withNewFile.withNewFile")
		require.Contains(t, rooted.Get("changes.asPatch.contents").String(), "+++ b/pending.txt")
		require.NotContains(t, rooted.Get("changes.asPatch.contents").String(), "mounted")
		require.Equal(t, []string{"pending.txt"}, strs(rooted.Get("changes.addedPaths")))
		before := strs(rooted.Get("project.glob"))
		rootedID := core.ID(rooted.Get("id").String())

		check := func(t *testctx.T, got gjson.Result, added ...string) {
			t.Helper()
			require.Equal(t, "/workspace", got.Get("root").String())
			require.Equal(t, "notes\n", got.Get("outside.contents").String())
			require.Equal(t, "mounted\n", got.Get("mounted.contents").String())
			require.ElementsMatch(t, append(slices.Clone(before), added...), strs(got.Get("project.glob")))
		}

		got, err := onWorkspace(ctx, t, c, rootedID, `
			snapshot { `+state+` git { uncommitted { addedPaths modifiedPaths } } }
			withInitialized { `+state+` }
			withModule(ref: "lib") {
				`+state+` config: file(path: "/workspace/dagger.toml") { contents }
				withoutModule(name: "lib") { config: file(path: "/workspace/dagger.toml") { contents } }
			}
			moduleSource(path: "lib") { moduleName }
			withWorkdir(path: "lib") { cwd root file(path: "main.dang") { contents } }
			migrate(modules: ["lib"]) { steps { code } }
			migrateModule(path: "lib") { steps { code } }
			changes(from: "`+string(rootedID)+`") { isEmpty }`)
		require.NoError(t, err)
		check(t, got.Get("snapshot"))
		require.Equal(t, []string{"pending.txt"}, strs(got.Get("snapshot.git.uncommitted.addedPaths")))
		require.Equal(t, []string{"base.txt"}, strs(got.Get("snapshot.git.uncommitted.modifiedPaths")))
		check(t, got.Get("withInitialized"), "dagger.toml")
		check(t, got.Get("withModule"), "dagger.toml")
		require.Equal(t, "lib", got.Get("moduleSource.moduleName").String())
		require.Equal(t, "/workspace/lib", got.Get("withWorkdir.cwd").String())
		require.Contains(t, got.Get("withModule.config.contents").String(), "lib")
		require.NotContains(t, got.Get("withModule.withoutModule.config.contents").String(), "lib")
		require.True(t, got.Get("changes.isEmpty").Bool())

		uncommitted, err := onWorkspace(ctx, t, c, rootedID, `git { uncommitted { id } }`)
		require.NoError(t, err)
		commit := `withCommit(changes: "` + uncommitted.Get("git.uncommitted.id").String() + `", message: "work", date: "2026-09-05T12:00:00Z") {
			` + state + `
			git { uncommitted { addedPaths } head { tree { glob(pattern: "**") } } }
			withReset(commit: "HEAD~1") { ` + state + ` git { uncommitted { addedPaths } } } }`
		got, err = onWorkspace(ctx, t, c, rootedID, commit)
		require.NoError(t, err)
		check(t, got.Get("withCommit"))
		require.Empty(t, strs(got.Get("withCommit.git.uncommitted.addedPaths")))
		require.Contains(t, strs(got.Get("withCommit.git.head.tree.glob")), "pending.txt")
		require.NotContains(t, got.Get("withCommit.git.head.tree").String(), "notes.md")
		check(t, got.Get("withCommit.withReset"))
		require.Equal(t, []string{"pending.txt"}, strs(got.Get("withCommit.withReset.git.uncommitted.addedPaths")))
	})

	// The working directory and local modules can be named by either path.
	t.Run("absolute paths in the project", func(ctx context.Context, t *testctx.T) {
		workdir, git := workspaceExportCheckout(ctx, t)
		require.NoError(t, os.CopyFS(filepath.Join(workdir, "sdk"), os.DirFS("testdata/sdks/module-max-lifecycle")))
		files := map[string]string{
			"dagger.toml": "[modules.sdk]\nsource = \"sdk\"\n\n[modules.lib]\nsource = \"lib\"\n\n[sdks.go]\nmodule = \"sdk\"\n",
			"app/go.mod":  "module app\n",
			// Not installed, so only migrated when asked for.
			"old/dagger.json": `{"name":"old","engineVersion":"v1.0.0-0","sdk":"dang"}`,
			"old/main.dang":   "type Old { hi: String! { \"hi\" } }\n",
		}
		for _, name := range []string{"lib", "other"} {
			files[name+"/dagger-module.toml"] = "name = \"" + name + "\"\nengineVersion = \"latest\"\n\n[runtime]\nsource = \"dang\"\n"
			files[name+"/main.dang"] = "type " + strings.ToUpper(name[:1]) + name[1:] + " { hi: String! { \"hi\" } }\n"
		}
		for name, contents := range files {
			require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(workdir, name)), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(workdir, name), []byte(contents), 0o644))
		}
		git("add", "-A")
		git("commit", "-m", "base")

		c := connect(ctx, t, dagger.WithWorkdir(workdir))
		id, err := core.NewQuery(c).CurrentWorkspace().ID(ctx)
		require.NoError(t, err)
		// From /workspace/app, except where a test says otherwise.
		inApp := func(selection string) (gjson.Result, error) {
			got, err := onWorkspace(ctx, t, c, id, `withRoot(path: "/workspace") { withWorkdir(path: "/workspace/app") { `+selection+` } }`)
			return got.Get("withRoot.withWorkdir"), err
		}
		const config = `{ cwd file(path: "/workspace/dagger.toml") { contents } }`
		for _, tc := range []struct {
			name, call, relative, absolute string
			// want is in the result, and absent from it if it starts with "!".
			want string
		}{
			{"withWorkdir", `withWorkdir(path: %q) { cwd }`, "lib", "/workspace/lib", `"/workspace/lib"`},
			{"withWorkdir to the root", `withWorkdir(path: %q) { cwd }`, ".", "/workspace", `"/workspace"`},
			{"moduleSource", `moduleSource(path: %q) { moduleName }`, "../lib", "/workspace/lib", `"lib"`},
			{"withModule", `withModule(ref: %q) ` + config, "../other", "/workspace/other", `source = \"other\"`},
			{"withoutModule", `withoutModule(name: %q) ` + config, "../lib", "/workspace/lib", `!modules.lib`},
			{"withUpdatedModules", `withUpdatedModules(names: [%[1]q], source: "/workspace/other") ` + config, "../lib", "/workspace/lib", `source = \"other\"`},
			{"withSdk", `withSdk(ref: %q, name: "second") ` + config, "../sdk", "/workspace/sdk", `modules.second`},
			{"withClient", `withClient(module: %q) ` + config, "../lib", "/workspace/lib", `clients = [\"./lib\"]`},
			{"withInitModule", `withInitModule(sdk: "go", path: %q) ` + config, "new", "/workspace/app/new", `scopes.\"app/new\"`},
			{"findRoots", `findRoots(start: %q, markers: ["main.dang"])`, "../lib", "/workspace/lib", `"../lib"`},
			{"migrate", `migrate(modules: [%q]) { changes { addedPaths } }`, "../old", "/workspace/old", `"old/dagger-module.toml"`},
			{"migrateModule", `migrateModule(path: %q) { changes { addedPaths } }`, "../old", "/workspace/old", `"old/dagger-module.toml"`},
		} {
			t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
				relative, err := inApp(fmt.Sprintf(tc.call, tc.relative))
				require.NoError(t, err)
				if unwanted, ok := strings.CutPrefix(tc.want, "!"); ok {
					require.NotContains(t, relative.Raw, unwanted)
				} else {
					require.Contains(t, relative.Raw, tc.want)
				}
				absolute, err := inApp(fmt.Sprintf(tc.call, tc.absolute))
				require.NoError(t, err)
				require.JSONEq(t, relative.Raw, absolute.Raw)

				for _, outside := range []string{"/tmp", "/", "/workspace/../lib"} {
					_, err = inApp(fmt.Sprintf(tc.call, outside))
					require.ErrorContains(t, err, fmt.Sprintf("%q is outside the project, which is at /workspace", outside))
				}
			})
		}

		got, err := inApp(`cwd`)
		require.NoError(t, err)
		got, err = inApp(fmt.Sprintf(`withWorkdir(path: "/workspace/lib") { withWorkdir(path: %q) { cwd directory(path: ".") { entries } } }`, got.Get("cwd").String()))
		require.NoError(t, err)
		require.Equal(t, "/workspace/app", got.Get("withWorkdir.withWorkdir.cwd").String())
		require.Equal(t, []string{"go.mod"}, strs(got.Get("withWorkdir.withWorkdir.directory.entries")))
	})
}

type outsideStep struct{ tool, args string }

func runOutsideAgent(ctx context.Context, t *testctx.T, c *dagger.Client, ws *core.Workspace, steps []outsideStep) *core.LLM {
	t.Helper()
	recording := core.NewQuery(c).LLM().WithPrompt("go")
	for i, step := range steps {
		callID := "call_" + string(rune('a'+i))
		recording = recording.WithResponse([]core.LLMContentBlockInput{{
			Kind: core.LLMContentBlockKindToolCall, CallID: callID, ToolName: step.tool, Arguments: core.JSON(step.args),
		}}).WithToolResult(callID, "", false)
	}
	model := cannedRecordingModel(ctx, t, c, recording.WithResponse([]core.LLMContentBlockInput{
		{Kind: core.LLMContentBlockKindText, Text: "all done"},
	}))
	base := core.NewQuery(c).LLM(core.LLMOpts{Model: model}).WithWorkspace(ws)
	composed, err := composeArtifactAgents(ctx, c, ws, nil, base)
	require.NoError(t, err)
	return composed.WithPrompt("go").Loop()
}

// TestOutsideFilesAgent is an agent's whole session: it writes to /tmp, reads
// it back, uses it from a container, commits, switches repository with a tool
// that knows nothing of outside files, and is restored in another session.
func (LLMSuite) TestOutsideFilesAgent(ctx context.Context, t *testctx.T) {
	repo := func(ctx context.Context, t *testctx.T, name string) string {
		dir, git := workspaceExportCheckout(ctx, t)
		for file, contents := range map[string]string{
			"dagger.toml":               "[modules.files]\nsource = \"modules/files\"\n",
			"modules/files/dagger.json": `{"name":"files","engineVersion":"latest","sdk":"dang"}`,
			"modules/files/main.dang":   outsideDang,
			"name.txt":                  name + "\n",
			"tmp/keep.txt":              "own\n",
		} {
			require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, file)), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(dir, file), []byte(contents), 0o644))
		}
		git("add", "-Af")
		git("commit", "-m", name)
		publishCheckpointRemote(ctx, t, dir)
		return git("remote", "get-url", "origin")
	}
	first, second := repo(ctx, t, "first"), repo(ctx, t, "second")

	for _, tc := range []struct {
		name string
		// scripts are what containers do to the files, one after another.
		scripts []string
		want    []string
	}{
		{"file tool", nil, []string{"notes.md"}},
		{
			"containers",
			[]string{
				"test $(stat -c %a /tmp) = 777; wc -l < /tmp/notes.md > /tmp/count; mkdir /tmp/empty; cp /tmp/notes.md from-tmp.txt",
				"head -c 100 /dev/zero > /tmp/zeros; chmod 600 /tmp/zeros",
				"test $(stat -c %a /tmp/zeros) = 600; test $(cat /tmp/count) = 1; test -f from-tmp.txt",
			},
			[]string{"count", "empty/", "notes.md", "zeros"},
		},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			c, sink := connectWithTrace(ctx, t, engineconn.Config{})
			ws := core.NewQuery(c).Git(strings.TrimSpace(first)).Head().AsWorkspace()
			steps := []outsideStep{
				{"write", `{"path":"/tmp/notes.md","contents":"remember this\n"}`},
				{"read", `{"path":"/tmp/notes.md"}`},
				{"write", `{"path":"/workspace/code.txt","contents":"code\n"}`},
				{"plain", `{}`},
			}
			for _, script := range tc.scripts {
				args, err := json.Marshal(map[string]string{"script": script})
				require.NoError(t, err)
				steps = append(steps, outsideStep{"shell", string(args)})
			}
			steps = append(steps,
				outsideStep{"mount", `{"path":"/mnt/lib","url":"` + strings.TrimSpace(first) + `"}`},
				outsideStep{"commit", `{"message":"work"}`},
				outsideStep{"glob", `{"pattern":"/tmp/**"}`},
				outsideStep{"checkout", `{"url":"` + strings.TrimSpace(second) + `"}`},
				outsideStep{"read", `{"path":"name.txt"}`},
				outsideStep{"read", `{"path":"/tmp/notes.md"}`},
			)
			result := runOutsideAgent(ctx, t, c, ws, steps)
			transcript, err := result.Transcript(ctx)
			require.NoError(t, err)
			t.Logf("transcript:\n%s", transcript)
			require.Contains(t, transcript, "all done")
			require.Contains(t, transcript, "Added outside the project: /tmp/notes.md")
			require.Contains(t, transcript, "Mounted: /mnt/lib")
			require.Contains(t, transcript, "second")

			check := func(ctx context.Context, t *testctx.T, c *dagger.Client, ws *core.Workspace) {
				id, err := ws.ID(ctx)
				require.NoError(t, err)
				got, err := onWorkspace(ctx, t, c, id, `
					root name: file(path: "name.txt") { contents } own: directory(path: "/tmp") { entries }
					all: directory(path: "/") { glob(pattern: "**") }
					changes { isEmpty } git { uncommitted { isEmpty } }
					artifacts { filterTypes(types: ["Check"]) { items { uri } } }
					withRoot(path: "/workspace") {
						file(path: "/tmp/notes.md") { contents }
						mounted: file(path: "/mnt/lib/name.txt") { contents }
						directory(path: "/tmp") { entries }
					}`)
				require.NoError(t, err)
				require.Equal(t, "/", got.Get("root").String())
				require.Equal(t, "second\n", got.Get("name.contents").String())
				require.Equal(t, []string{"keep.txt"}, strs(got.Get("own.entries")))
				require.NotContains(t, got.Get("all.glob").String(), "notes.md")
				require.True(t, got.Get("changes.isEmpty").Bool())
				require.True(t, got.Get("git.uncommitted.isEmpty").Bool())
				require.Equal(t, "remember this\n", got.Get("withRoot.file.contents").String())
				// The mounted project is still there, and its check still isn't found.
				require.Equal(t, "first\n", got.Get("withRoot.mounted.contents").String())
				require.Len(t, got.Get("artifacts.filterTypes.items").Array(), 1)
				require.Equal(t, tc.want, strs(got.Get("withRoot.directory.entries")))
			}
			check(ctx, t, c, result.Workspace())

			// An agent hired with this workspace has the files too.
			wsID, err := result.Workspace().ID(ctx)
			require.NoError(t, err)
			hired := spawnAgent(ctx, t, c, spawnOpts{model: emptyReplayModel, name: "hired", wsID: wsID})
			require.Equal(t, "remember this\n", hired.mustRun(ctx, t,
				`snapshot { workspace { withRoot(path: "/workspace") { file(path: "/tmp/notes.md") { contents } } } }`).
				Get("snapshot.workspace.withRoot.file.contents").String())

			recipe, _ := recipeFields(ctx, t, c, sink, result)
			require.NoError(t, c.Close())
			target := connect(ctx, t)
			restored := core.Ref[*core.LLM](core.NewQuery(target), recipe)
			check(ctx, t, target, restored.Workspace())
		})
	}
}
