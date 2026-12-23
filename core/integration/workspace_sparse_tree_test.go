package core

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"dagger.io/dagger/core"

	"dagger.io/dagger"
	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// sparseWorkspaceRepo serves one Git repository from two servers, both able to
// serve partial fetches, with two commits tagged base and moved. The partial
// server has lost the contents of outside/lost.txt, as a full fetch of either
// commit needs them and a fetch of only what module loading reads doesn't. It
// returns refs without a version for the complete and partial servers.
func sparseWorkspaceRepo(ctx context.Context, t *testctx.T, c *dagger.Client, moduleBody string) (complete, partial string) {
	t.Helper()
	return serveLossyGitRepo(ctx, t, c, sparseWorkspaceContent(c, moduleBody), "outside/lost.txt", sparseWorkspaceMove)
}

// sparseWorkspaceMove is what the commit moved of a sparseWorkspaceRepo
// changes.
const sparseWorkspaceMove = `echo changed > .dagger/modules/probe/sub/keep.txt
echo moved > outside/also.txt`

// sparseWorkspaceContent is the files of a sparseWorkspaceRepo at its base
// commit.
func sparseWorkspaceContent(c *dagger.Client, moduleBody string) *core.Directory {
	nonce := rand.Text()
	return core.NewQuery(c).Directory().
		// Files .gitignore lists, committed anyway: a read with gitignore
		// drops them, from a sparse tree as from the full one.
		WithNewFile(".gitignore", "*.skip\n").
		WithNewFile("outside/kept.skip", "kept\n").
		WithNewFile(".dagger/modules/probe/sub/kept.skip", "kept\n").
		// A nested ignore file that takes a file back, and a file whose bytes
		// the root's attributes change, both outside every module.
		WithNewFile("outside/nested/.gitignore", "!again.skip\n").
		WithNewFile("outside/nested/again.skip", "again\n").
		WithNewFile("outside/nested/dropped.skip", "dropped\n").
		WithNewFile("outside/nested/notes.crlf", "one\ntwo\n").
		WithNewFile("dagger.toml", `[modules.probe]
source = ".dagger/modules/probe"

[[include]]
source = "./settings/base.toml"
`).
		WithNewFile("settings/base.toml", "# "+nonce+"\n").
		// Outside every module, and still applying to its files.
		WithNewFile(".gitattributes", "*.crlf text eol=crlf\n").
		WithNewFile(".dagger/modules/probe/dagger.json", `{"name":"probe","sdk":{"source":"dang"},"dependencies":[{"name":"dep","source":"../dep"}]}`).
		WithNewFile(".dagger/modules/probe/main.dang", moduleBody).
		WithNewFile(".dagger/modules/probe/run.sh", "#!/bin/sh\n", core.DirectoryWithNewFileOpts{Permissions: 0o755}).
		WithSymlink("run.sh", ".dagger/modules/probe/link").
		WithNewFile(".dagger/modules/probe/notes.crlf", "one\ntwo\n").
		// An ordinary file in each directory the order test reads (here and
		// in unplanned), so that no two repositories hold the same files there
		// and a read of one is never answered from the cache by a read of
		// another.
		WithNewFile(".dagger/modules/probe/nonce.txt", nonce+"\n").
		WithNewFile(".dagger/modules/probe/sub/keep.txt", "keep\n").
		WithNewFile(".dagger/modules/probe/sub/other.txt", "other\n").
		WithSymlink("../../../outside/also.txt", ".dagger/modules/probe/outward").
		WithNewFile(".dagger/modules/dep/dagger.json", `{"name":"dep","sdk":{"source":"dang"}}`).
		WithNewFile(".dagger/modules/dep/main.dang", "type Dep { pub name: String! { \"dep\" } }\n").
		WithNewFile("outside/also.txt", "also\n").
		WithNewFile("outside/lost.txt", "lost "+nonce+"\n").
		WithSymlink("outside", "linkdir").
		// A directory no module reads, so the plan holds none of its files but
		// its symlink, which leads out of it.
		WithNewFile("unplanned/inner.txt", "inner\n").
		WithNewFile("unplanned/nonce.txt", nonce+"\n").
		WithNewFile("unplanned/sub/deep.txt", "deep\n").
		WithNewFile("unplanned/dropped.skip", "dropped\n").
		WithSymlink("../outside/also.txt", "unplanned/escape")
}

// serveLossyGitRepo commits content, tagged base, then runs move and commits
// what it changes, tagged moved, and serves the repository from two servers,
// both able to serve partial fetches. The partial server has lost the contents
// of lost at base, which any fetch of a whole tree needs. Files .gitignore
// lists are committed too. It returns refs without a version for the complete
// and partial servers.
func serveLossyGitRepo(ctx context.Context, t *testctx.T, c *dagger.Client, content *core.Directory, lost, move string) (complete, partial string) {
	t.Helper()
	srv := core.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		WithDirectory("/repo", content).
		WithWorkdir("/").
		WithExec([]string{"sh", "-c", `set -e
git config --global user.email "root@localhost"
git config --global user.name "Test User"
cd /repo
git init -q -b main
git add -A && git add -f . && git commit -qm base && git tag base
lost=$(git rev-parse HEAD:` + lost + `)
` + move + `
git add -A && git commit -qm moved && git tag moved
cd /
mkdir -p /complete /partial
git clone -q --no-local --bare /repo /complete/repo.git
git -C /complete/repo.git config uploadpack.allowFilter true
git -C /complete/repo.git config uploadpack.allowAnySHA1InWant true
git -C /complete/repo.git update-server-info
cp -r /complete/repo.git /partial/repo.git
cd /partial/repo.git
mkdir /unpack
mv objects/pack/* /unpack/ 2>/dev/null || true
for pack in /unpack/*.pack; do
	[ -e "$pack" ] && git unpack-objects -q < "$pack"
done
rm "objects/$(echo "$lost" | cut -c1-2)/$(echo "$lost" | cut -c3-)"
`})

	serve := func(dir string) string {
		gitSrv, _ := gitSmartHTTPServiceDirAuth(ctx, t, c, "", srv.Directory(dir), "", nil)
		gitSrv, err := gitSrv.Start(ctx)
		require.NoError(t, err)
		t.Cleanup(func() { _, _ = gitSrv.Stop(ctx) })
		host, err := gitSrv.Hostname(ctx)
		require.NoError(t, err)
		out, err := core.NewQuery(c).Container().From(alpineImage).
			WithExec([]string{"getent", "hosts", host}).
			Stdout(ctx)
		require.NoError(t, err)
		fields := strings.Fields(out)
		require.NotEmpty(t, fields, "unexpected getent output: %q", out)
		return "http://" + fields[0] + "/repo.git"
	}
	return serve("/complete"), serve("/partial")
}

// workspaceQuery runs a query on the workspace at ref from an empty directory,
// as a user's session does.
func workspaceQuery(ctx context.Context, t *testctx.T, c *dagger.Client, ref, query string) (string, error) {
	t.Helper()
	return core.NewQuery(c).Container().From(alpineImage).
		WithMountedFile(testCLIBinPath, daggerCliFile(t, c)).
		WithWorkdir("/empty").
		With(workspaceSelectionDaggerQuery(query, "-W", ref)).
		Stdout(ctx)
}

// workspaceDirectoryArgs is the arguments of a Workspace.directory query.
func workspaceDirectoryArgs(t *testctx.T, dirPath string, opts core.WorkspaceDirectoryOpts) string {
	t.Helper()
	args := []string{fmt.Sprintf("path: %q", dirPath)}
	quoted := func(patterns []string) string {
		bs, err := json.Marshal(patterns)
		require.NoError(t, err)
		return string(bs)
	}
	if len(opts.Include) > 0 {
		args = append(args, "include: "+quoted(opts.Include))
	}
	if len(opts.Exclude) > 0 {
		args = append(args, "exclude: "+quoted(opts.Exclude))
	}
	if opts.Gitignore {
		args = append(args, "gitignore: true")
	}
	return strings.Join(args, ", ")
}

func workspaceReadDigest(ctx context.Context, t *testctx.T, c *dagger.Client, ref, dirPath string, opts core.WorkspaceDirectoryOpts) (string, error) {
	t.Helper()
	return workspaceReadDigestFrom(ctx, t, core.NewQuery(c).Container().From(alpineImage).
		WithMountedFile(testCLIBinPath, daggerCliFile(t, c)), ref, dirPath, opts)
}

// workspaceReadDigestFrom is workspaceReadDigest from client, a container
// whose dagger CLI reaches the engine to read on.
func workspaceReadDigestFrom(ctx context.Context, t *testctx.T, client *core.Container, ref, dirPath string, opts core.WorkspaceDirectoryOpts) (string, error) {
	t.Helper()
	out, err := client.WithWorkdir("/empty").
		With(workspaceSelectionDaggerQuery(fmt.Sprintf(`{currentWorkspace{directory(%s){digest}}}`, workspaceDirectoryArgs(t, dirPath, opts)), "-W", ref)).
		Stdout(ctx)
	if err != nil {
		return "", err
	}
	var res struct {
		CurrentWorkspace struct {
			Directory struct {
				Digest string
			}
		}
	}
	require.NoError(t, json.Unmarshal([]byte(out), &res))
	return res.CurrentWorkspace.Directory.Digest, nil
}

// TestGitWorkspaceSparseReadsAreTheSameOnTwoEngines reads a Git workspace's
// files on two fresh engines from a server that has lost a file outside its
// modules, so that each read goes through what loading a workspace fetches:
// the sparse tree of the module (__sparseWorkspaceTree, keyed by its commit)
// and the files read outside it (__sparseFiles, keyed by their blob ids).
// What each copies out is the same on both engines: the reads fetch only
// content a hash in their key addresses, so another engine's run of either
// call is the same result (dagql.FieldSpec.FollowsFromInputs).
func (WorkspaceSuite) TestGitWorkspaceSparseReadsAreTheSameOnTwoEngines(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	_, partial := sparseWorkspaceRepo(ctx, t, c, "type Probe { pub name: String! { \"probe\" } }\n")
	reads := []struct {
		name string
		path string
		opts core.WorkspaceDirectoryOpts
	}{
		{"module files", "/", core.WorkspaceDirectoryOpts{Include: []string{".dagger/modules/probe/**"}}},
		{"attributes from outside the read", "/.dagger/modules/probe", core.WorkspaceDirectoryOpts{Include: []string{"notes.crlf"}}},
		{"a file outside the modules", "/outside", core.WorkspaceDirectoryOpts{Include: []string{"also.txt"}}},
	}
	var first []string
	for engine := range 2 {
		client := engineClientContainer(ctx, t, c, devEngineContainerAsService(devEngineContainer(c)))
		for i, read := range reads {
			digest, err := workspaceReadDigestFrom(ctx, t, client, partial+"@moved", read.path, read.opts)
			require.NoError(t, err, read.name)
			require.NotEmpty(t, digest, read.name)
			if engine == 0 {
				first = append(first, digest)
				continue
			}
			require.Equal(t, first[i], digest, read.name)
		}
	}
}

// TestGitWorkspaceUnreadReadStaysWithItsRepository names a filtered read on a
// server that has lost one of its files, which leaves it unread, then reads the
// same files on a server that has them all: that read is its own, fetched from
// its own server.
func (WorkspaceSuite) TestGitWorkspaceUnreadReadStaysWithItsRepository(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	complete, partial := sparseWorkspaceRepo(ctx, t, c, "type Probe { pub name: String! { \"probe\" } }\n")

	// Git.asWorkspace holds no sparse tree, so these are clients' own
	// workspaces. Each comes to hold the lists that name its reads by their
	// files.
	open := func(ref string) *core.Workspace {
		client := connect(ctx, t, dagger.WithWorkspace(ref))
		ws := core.NewQuery(client).CurrentWorkspace()
		_, err := ws.Directory("/", core.WorkspaceDirectoryOpts{Include: []string{".dagger/modules/probe/**"}}).Digest(ctx)
		require.NoError(t, err)
		return ws
	}
	lost, held := open(partial+"@base"), open(complete+"@moved")

	// The same files in both, which the commit between them didn't move.
	opts := core.WorkspaceDirectoryOpts{Include: []string{"outside/lost.txt", "unplanned/**"}}
	_, err := lost.Directory("/", opts).ID(ctx)
	require.NoError(t, err, "a read that is only named fetches nothing")
	_, err = held.Directory("/", opts).Digest(ctx)
	require.NoError(t, err, "a read must not be fetched from another repository's server")
}

// TestGitWorkspaceLoadsWithoutItsWholeTree asserts that a Git workspace's
// session fetches only what it reads: on a server that has lost a file outside
// its modules, which any fetch of the whole tree needs, its modules still list
// and run, and a read of the lost file fails rather than coming back empty.
func (WorkspaceSuite) TestGitWorkspaceLoadsWithoutItsWholeTree(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	_, partial := sparseWorkspaceRepo(ctx, t, c, `type Probe {
  pub verify: Void @check { null }
  pub hello: String! { "hello from " + dep.name }
}
`)
	for _, tag := range []string{"base", "moved"} {
		t.Run(tag, func(ctx context.Context, t *testctx.T) {
			ref := partial + "@" + tag
			base := core.NewQuery(c).Container().From(alpineImage).
				WithMountedFile(testCLIBinPath, daggerCliFile(t, c)).
				WithWorkdir("/empty")

			out, err := base.With(workspaceSelectionDaggerExec("-W", ref, "check", "-l", "-f=link")).Stdout(ctx)
			require.NoError(t, err)
			require.Equal(t, "dag://#Probe.verify\n", out)

			out, err = base.With(workspaceSelectionDaggerCall("-W", ref, "probe", "hello")).Stdout(ctx)
			require.NoError(t, err)
			require.Equal(t, "hello from dep", strings.TrimSpace(out))

			_, err = workspaceReadDigest(ctx, t, c, ref, "/outside", core.WorkspaceDirectoryOpts{Include: []string{"lost.txt"}})
			require.Error(t, err, "a read of a file the sparse tree doesn't hold must not come back without it")
			_, err = workspaceReadDigest(ctx, t, c, ref, "/outside", core.WorkspaceDirectoryOpts{Include: []string{"*.txt"}, Gitignore: true})
			require.Error(t, err, "a read's own sparse tree must not come back without a file it selects")
			_, err = workspaceReadDigest(ctx, t, c, ref, "/outside", core.WorkspaceDirectoryOpts{Exclude: []string{"**/.git"}, Gitignore: true})
			require.Error(t, err, "a read of everything in a directory must not come back without a file in it")

			out, err = workspaceQuery(ctx, t, c, ref, `{currentWorkspace{directory(path: "/outside", include: ["also.txt", "kept.skip"], gitignore: true){entries}}}`)
			require.NoError(t, err)
			require.Contains(t, out, "also.txt")
			require.NotContains(t, out, "kept.skip")
		})
	}
}

// TestGitWorkspaceNativeDangDependenciesWithoutItsWholeTree asserts that a
// native Dang module of a Git workspace runs with the dependency its dang.toml
// declares, without its whole tree: on a server that has lost a file outside
// its modules, which any fetch of the whole tree needs.
func (WorkspaceSuite) TestGitWorkspaceNativeDangDependenciesWithoutItsWholeTree(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	content := core.NewQuery(c).Directory().
		WithNewFile("dagger.toml", "[modules.probe]\nsource = \".dagger/modules/probe\"\n").
		WithNewFile(".dagger/modules/probe/dagger-module.toml", "name = \"probe\"\n").
		WithNewFile(".dagger/modules/probe/dang.toml", "[imports.Dagger]\ndagger = \"v1.0.0-beta.32\"\n\n[imports.Dagger.modules.dep]\nsource = \"../dep\"\n").
		WithNewFile(".dagger/modules/probe/main.dang", "type Probe {\n  hello: String! {\n    \"hello from \" + dep.name\n  }\n}\n").
		WithNewFile(".dagger/modules/dep/dagger.json", `{"name":"dep","sdk":{"source":"dang"}}`).
		WithNewFile(".dagger/modules/dep/main.dang", "type Dep { pub name: String! { \"dep\" } }\n").
		WithNewFile("outside/lost.txt", "lost "+rand.Text()+"\n")
	_, partial := serveLossyGitRepo(ctx, t, c, content, "outside/lost.txt", "echo moved > outside/moved.txt")

	out, err := core.NewQuery(c).Container().From(alpineImage).
		WithMountedFile(testCLIBinPath, daggerCliFile(t, c)).
		WithWorkdir("/empty").
		With(workspaceSelectionDaggerCall("-W", partial+"@base", "probe", "hello")).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "hello from dep", strings.TrimSpace(out))
}

// TestGitWorkspaceEntrypointSourcesWithoutItsWholeTree asserts that a module
// whose entrypoint's sources member reads files outside its own directory, as
// the Go SDK's members read a repository's root module, loads and runs from a
// Git workspace without its whole tree: on a server that has lost a file
// outside the module, which any fetch of the whole tree needs. The member reads
// its own directory with an include, or whole as a generated member does.
func (WorkspaceSuite) TestGitWorkspaceEntrypointSourcesWithoutItsWholeTree(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	for _, cwdRead := range []struct {
		name string
		args string
		// files is what the module's directory holds in what the member returns.
		files []string
	}{
		{"an include", `include: ["dagger-module.toml", "entrypoint/**"], gitignore: true`, nil},
		{"everything in the module's directory", `exclude: ["**/.git"], gitignore: true`, []string{"m/data/local.txt"}},
	} {
		t.Run(cwdRead.name, func(ctx context.Context, t *testctx.T) {
			member := `  pub sources(workspace: Workspace!): Directory! {
    directory
      .withDirectory("shared", workspace.directory("/shared", exclude: ["testdata"], gitignore: true))
      .withDirectory(workspace.cwd, workspace.directory(".", ` + cwdRead.args + `))
  }`
			content := sourcesModuleFixture(c, member).
				WithNewFile("dagger.toml", "[modules.m]\nsource = \"m\"\n").
				WithNewFile(".gitignore", "*.skip\n").
				WithNewFile("shared/generated.skip", "ignored\n").
				WithNewFile("other/lost.txt", "lost "+rand.Text()+"\n")
			_, partial := serveLossyGitRepo(ctx, t, c, content, "other/lost.txt", "echo moved > shared/value.txt")

			for _, tag := range []string{"base", "moved"} {
				t.Run(tag, func(ctx context.Context, t *testctx.T) {
					base := core.NewQuery(c).Container().From(alpineImage).
						WithMountedFile(testCLIBinPath, daggerCliFile(t, c)).
						WithWorkdir("/empty")
					out, err := base.With(workspaceSelectionDaggerCall("-W", partial+"@"+tag, "m", "shared")).Stdout(ctx)
					require.NoError(t, err)
					want := "from the shared sibling"
					if tag == "moved" {
						want = "moved"
					}
					require.Equal(t, want, strings.TrimSpace(out))

					out, err = base.With(workspaceSelectionDaggerCall("-W", partial+"@"+tag, "m", "context-files")).Stdout(ctx)
					require.NoError(t, err)
					require.Contains(t, out, "shared/value.txt")
					require.NotContains(t, out, "generated.skip")
					require.NotContains(t, out, "testdata")
					for _, file := range cwdRead.files {
						require.Contains(t, out, file)
					}
				})
			}
		})
	}
}

// TestGitWorkspaceSparseReadsMatchFullReads asserts that what a Git workspace's
// session reads without its whole tree is what the whole tree holds, by content
// digest: file bytes after attributes, modes, symlinks and empty selections
// alike. So work keyed by these reads is reused between the two.
func (WorkspaceSuite) TestGitWorkspaceSparseReadsMatchFullReads(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	complete, partial := sparseWorkspaceRepo(ctx, t, c, "type Probe { pub name: String! { \"probe\" } }\n")

	moduleDir := "/.dagger/modules/probe"
	inModules := []struct {
		name string
		path string
		opts core.WorkspaceDirectoryOpts
	}{
		{"module files", "/", core.WorkspaceDirectoryOpts{Include: []string{".dagger/modules/probe/**"}}},
		{"config file", moduleDir, core.WorkspaceDirectoryOpts{Include: []string{"dagger.json"}}},
		{"executable and symlink", moduleDir, core.WorkspaceDirectoryOpts{Include: []string{"run.sh", "link"}}},
		{"attributes from outside the read", moduleDir, core.WorkspaceDirectoryOpts{Include: []string{"notes.crlf"}}},
		{"exclude", moduleDir, core.WorkspaceDirectoryOpts{Exclude: []string{"sub"}}},
		{"directory with its files excluded", moduleDir, core.WorkspaceDirectoryOpts{Include: []string{"sub"}, Exclude: []string{"sub/**"}}},
		{"nothing selected", moduleDir, core.WorkspaceDirectoryOpts{Include: []string{"no-such-file"}}},
		{"nothing selected in a directory the read doesn't hold files of", "/outside", core.WorkspaceDirectoryOpts{Include: []string{"no-such-file"}}},
		{"gitignore", moduleDir, core.WorkspaceDirectoryOpts{Include: []string{"dagger.json", "sub/**"}, Gitignore: true}},
		// Each gets a sparse tree of its own, written with only what it
		// selects, so the lost file stays unfetched.
		{"a file outside the modules", "/outside", core.WorkspaceDirectoryOpts{Include: []string{"also.txt"}}},
		{"a file outside the modules, with gitignore", "/outside", core.WorkspaceDirectoryOpts{Include: []string{"also.txt", "kept.skip"}, Gitignore: true}},
		{"both inside and outside", "/", core.WorkspaceDirectoryOpts{Include: []string{".dagger/modules/probe/**", "outside/also.txt"}}},
		{"a nested ignore file outside the modules", "/outside", core.WorkspaceDirectoryOpts{Include: []string{"nested/**", "also.txt"}, Gitignore: true}},
		{"attributes outside the modules", "/outside/nested", core.WorkspaceDirectoryOpts{Include: []string{"notes.crlf"}}},
		{"both inside and outside, with gitignore", "/", core.WorkspaceDirectoryOpts{Include: []string{".dagger/modules/probe/sub/**", "outside/*.*"}, Exclude: []string{"outside/lost.txt"}, Gitignore: true}},
		// Everything in a directory is read as any other read is: from the
		// sparse tree where it holds the directory, and otherwise from a tree
		// of the read's own, so the lost file outside it stays unfetched.
		{"everything in a module", moduleDir, core.WorkspaceDirectoryOpts{Exclude: []string{"**/.git"}, Gitignore: true}},
		{"every file of a module", moduleDir, core.WorkspaceDirectoryOpts{Include: []string{"**"}}},
		{"everything in a module, with gitignore alone", moduleDir, core.WorkspaceDirectoryOpts{Gitignore: true}},
		{"everything in a directory no module reads", "/unplanned", core.WorkspaceDirectoryOpts{Exclude: []string{"**/.git"}, Gitignore: true}},
		{"every file of a directory no module reads", "/unplanned", core.WorkspaceDirectoryOpts{Include: []string{"**"}}},
		{"everything in a directory no module reads, with gitignore alone", "/unplanned", core.WorkspaceDirectoryOpts{Gitignore: true}},
	}
	// Reads on the complete server: the full tree serves a path through a
	// symlink, and /outside holds the file the partial server lost, which a
	// read of everything in it selects.
	outsideModules := []struct {
		name string
		path string
		opts core.WorkspaceDirectoryOpts
	}{
		{"through a symlink", "/linkdir", core.WorkspaceDirectoryOpts{Include: []string{"also.txt"}}},
		{"everything in a directory with a file the partial server lost, with gitignore", "/outside", core.WorkspaceDirectoryOpts{Gitignore: true}},
	}

	fullRead := func(ctx context.Context, tag, dirPath string, opts core.WorkspaceDirectoryOpts) string {
		t.Helper()
		digest, err := core.NewQuery(c).Git(complete).Ref(tag).AsWorkspace().Directory(dirPath, opts).Digest(ctx)
		require.NoError(t, err)
		return digest
	}

	for _, tag := range []string{"base", "moved"} {
		t.Run(tag, func(ctx context.Context, t *testctx.T) {
			for _, read := range inModules {
				t.Run(read.name, func(ctx context.Context, t *testctx.T) {
					sparse, err := workspaceReadDigest(ctx, t, c, partial+"@"+tag, read.path, read.opts)
					require.NoError(t, err)
					require.Equal(t, fullRead(ctx, tag, read.path, read.opts), sparse)
				})
			}
			for _, read := range outsideModules {
				t.Run(read.name, func(ctx context.Context, t *testctx.T) {
					got, err := workspaceReadDigest(ctx, t, c, complete+"@"+tag, read.path, read.opts)
					require.NoError(t, err)
					require.Equal(t, fullRead(ctx, tag, read.path, read.opts), got)
				})
			}

			t.Run("a path the commit doesn't have", func(ctx context.Context, t *testctx.T) {
				// The read itself fails, in both, so a caller finds out when
				// it makes the read.
				opts := core.WorkspaceDirectoryOpts{Include: []string{"anything"}}
				_, err := workspaceReadDigest(ctx, t, c, partial+"@"+tag, "/no/such/dir", opts)
				require.Error(t, err)
				_, err = workspaceQuery(ctx, t, c, partial+"@"+tag,
					`{currentWorkspace{directory(path: "/no/such/dir", include: ["anything"]){exists(path: "anything")}}}`)
				require.Error(t, err)
				_, err = core.NewQuery(c).Git(complete).Ref(tag).AsWorkspace().Directory("/no/such/dir", opts).Exists(ctx, "anything")
				require.ErrorContains(t, err, "no such file or directory")
			})

			t.Run("bytes after attributes", func(ctx context.Context, t *testctx.T) {
				out, err := workspaceQuery(ctx, t, c, partial+"@"+tag,
					fmt.Sprintf(`{currentWorkspace{file(path: %q){contents}}}`, moduleDir+"/notes.crlf"))
				require.NoError(t, err)
				require.Contains(t, out, `one\r\ntwo\r\n`)
			})

			t.Run("a commit's own files", func(ctx context.Context, t *testctx.T) {
				out, err := workspaceQuery(ctx, t, c, partial+"@"+tag,
					fmt.Sprintf(`{currentWorkspace{file(path: %q){contents}}}`, moduleDir+"/sub/keep.txt"))
				require.NoError(t, err)
				want := "keep"
				if tag == "moved" {
					want = "changed"
				}
				require.Contains(t, out, want)
			})
		})
	}
}

// TestGitWorkspaceListsMatchFullReads asserts that the glob, findUp and
// findRoots of a Git workspace give what the same reads of its full tree give,
// the same paths in the same order. A server that has lost a file of the commit
// can't serve its full tree, so a read it answers is one that the lists of the
// workspace's sparse tree decided. A read the lists can't decide, the path of a
// symlink, goes to the full tree, and is read on the complete server alone.
func (WorkspaceSuite) TestGitWorkspaceListsMatchFullReads(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	content := sparseWorkspaceContent(c, "type Probe { pub name: String! { \"probe\" } }\n").
		WithNewFile("package.json", "{}\n").
		WithNewFile("app/package.json", "{}\n").
		WithNewFile("app/web/package.json", "{}\n").
		WithNewFile("app/web/src/index.js", "//\n").
		WithNewFile("app/web/src/.hidden.js", "//\n").
		WithNewFile("app/node_modules/dep/package.json", "{}\n").
		// A symlink to a directory, and a marker that is a symlink to nothing.
		WithSymlink("web", "app/link").
		WithSymlink("../nowhere", "app/dangling/package.json").
		WithNewFile("libs/a/go.mod", "module a\n").
		WithNewFile("libs/b/go.mod", "module b\n").
		WithNewFile("libs/b/vendor/x/go.mod", "module x\n").
		// A marker that is a symlink to a file.
		WithSymlink("a/go.mod", "libs/go.mod").
		WithNewFile("docs/a b/package.json", "{}\n").
		WithNewFile(".hidden/package.json", "{}\n")
	complete, partial := serveLossyGitRepo(ctx, t, c, content, "outside/lost.txt", sparseWorkspaceMove)

	globs := []string{
		"*", "**/*", "**/package.json", "**/go.mod", "**/dagger.json", "app/*", "app/**/*.js", "libs/**", ".hidden/*",
		"**/node_modules", "docs/a b/*", "outside/*", "**/*.skip", "**/link", "app/web", "app/web/", "!app", "nothing",
	}
	ups := []listsUpRead{
		{"package.json", "app/web/src"}, {"package.json", "libs/a"}, {"package.json", "."}, {"go.mod", "libs/b/vendor/x"},
		{"go.mod", "libs/b"}, {"dagger.toml", "app/web"}, {"nothing.json", "app/web"}, {"web", "app/web/src"},
		{"lost.txt", "outside/nested"},
	}
	roots := []listsRootsRead{
		{".", []string{"package.json"}, nil},
		{".", []string{"package.json"}, []string{"**/node_modules/**"}},
		{".", []string{"package.json", "go.mod"}, []string{"**/node_modules/**", "**/vendor/**"}},
		{"app/web/src", []string{"package.json"}, nil},
		{"libs/b/vendor", []string{"go.mod"}, nil},
		{".dagger", []string{"dagger.json"}, nil},
		{"app", []string{"package.json"}, []string{"web/**"}},
		{".", []string{"nothing.json"}, nil},
		{"docs", []string{"package.json"}, nil},
		{".dagger/modules/probe/sub", []string{"package.json", "dagger.json"}, nil},
		// a marker whose file the server lost: the lists name it, and a copy
		// of it would fetch it
		{".", []string{"lost.txt"}, nil},
		{"outside", []string{"also.txt", "lost.txt"}, nil},
	}
	// Reads of a symlink at a path the walk looks at: only the full tree says
	// whether it leads to something.
	fullUps := []listsUpRead{{"go.mod", "libs"}, {"package.json", "app/dangling"}, {"linkdir", "outside/nested"}, {"link", "app/web/src"}, {"package.json", "app/link"}}
	fullRoots := []listsRootsRead{{"libs", []string{"go.mod"}, nil}, {"app/dangling", []string{"package.json"}, nil}, {"app/link", []string{"package.json"}, nil}}

	tree := core.NewQuery(c).Git(complete).Ref("base").Tree(core.GitRefTreeOpts{DiscardGitDir: true})
	requireWorkspaceListsMatch(ctx, t, c, tree, partial+"@base", globs, ups, roots)
	requireWorkspaceListsMatch(ctx, t, c, tree, complete+"@base", globs, slices.Concat(ups, fullUps), slices.Concat(roots, fullRoots))

	// A pattern that can't be matched is the glob of the full tree's error to
	// report, as the glob of the lists leaves it to.
	_, err := tree.Glob(ctx, "[")
	require.Error(t, err)
	_, err = workspaceQuery(ctx, t, c, complete+"@base", `{currentWorkspace{glob(pattern: "[")}}`)
	require.Error(t, err)

	// Content mounted below the start holds markers too, which the lists of the
	// commit don't list.
	mounted, err := core.NewQuery(c).Directory().WithNewFile("extra/package.json", "{}\n").ID(ctx)
	require.NoError(t, err)
	out, err := workspaceQuery(ctx, t, c, complete+"@base", fmt.Sprintf(
		`{currentWorkspace{withMountedDirectory(path: "mounted", source: %s){findRoots(markers: ["package.json"])}}}`, listsQuoted(t, mounted)))
	require.NoError(t, err)
	var res struct {
		CurrentWorkspace struct {
			WithMountedDirectory struct {
				FindRoots []string
			}
		}
	}
	require.NoError(t, json.Unmarshal([]byte(out), &res))
	reference := listsReference{ctx: ctx, t: t, tree: tree}
	require.ElementsMatch(t,
		append(reference.findRoots(listsRootsRead{".", []string{"package.json"}, nil}), "mounted/extra"),
		res.CurrentWorkspace.WithMountedDirectory.FindRoots)
}

// listsUpRead is a findUp of name from a directory.
type listsUpRead struct{ name, from string }

// listsRootsRead is a findRoots from start.
type listsRootsRead struct {
	start            string
	markers, exclude []string
}

// listsReference gives what the glob, findUp and findRoots of a Git workspace
// give, from the full checkout of its commit: the Directory.glob and
// Directory.exists of its tree, walked as the resolvers walk.
type listsReference struct {
	ctx  context.Context
	t    *testctx.T
	tree *core.Directory
}

func (r listsReference) glob(dir *core.Directory, pattern string) []string {
	r.t.Helper()
	matches, err := dir.Glob(r.ctx, pattern)
	require.NoError(r.t, err)
	return append([]string{}, matches...)
}

// findUp is the path findUp finds, or "".
func (r listsReference) findUp(name, from string) string {
	r.t.Helper()
	for dir := path.Clean(from); ; dir = path.Dir(dir) {
		candidate := path.Join(dir, name)
		exists, err := r.tree.Exists(r.ctx, candidate)
		require.NoError(r.t, err)
		if exists {
			return "/" + candidate
		}
		if dir == "." {
			return ""
		}
	}
}

// findRoots is the nearest ancestor of start that holds a marker, then the
// directories at and below start that do, from a copy of the markers' files.
func (r listsReference) findRoots(read listsRootsRead) []string {
	r.t.Helper()
	var dirs []string
	add := func(dir string) {
		if !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	depth := func(dir string) int {
		if dir == "." {
			return 0
		}
		return strings.Count(dir, "/") + 1
	}
	bestDir, bestDepth := "", -1
	for _, marker := range read.markers {
		if hit := r.findUp(marker, read.start); hit != "" {
			dir := strings.TrimPrefix(path.Dir(hit), "/")
			if dir == "" {
				dir = "."
			}
			if depth(dir) > bestDepth {
				bestDir, bestDepth = dir, depth(dir)
			}
		}
	}
	if bestDepth >= 0 && bestDir != path.Clean(read.start) {
		add(bestDir)
	}
	include := make([]string, len(read.markers))
	for i, marker := range read.markers {
		include[i] = "**/" + marker
	}
	held := r.tree.Directory(read.start).Filter(core.DirectoryFilterOpts{Include: include, Exclude: read.exclude})
	for _, marker := range read.markers {
		for _, match := range r.glob(held, "**/"+marker) {
			add(path.Join(read.start, path.Dir(match)))
		}
	}
	return append([]string{}, dirs...)
}

func listsQuoted(t *testctx.T, v any) string {
	t.Helper()
	bs, err := json.Marshal(v)
	require.NoError(t, err)
	return string(bs)
}

// requireWorkspaceListsMatch reads the globs, the findUps and the findRoots in
// one query of the workspace at ref, and requires each to be what the full tree
// gives, in the same order.
func requireWorkspaceListsMatch(ctx context.Context, t *testctx.T, c *dagger.Client, tree *core.Directory, ref string, globs []string, ups []listsUpRead, roots []listsRootsRead) {
	t.Helper()
	var fields []string
	for i, pattern := range globs {
		fields = append(fields, fmt.Sprintf("glob%d: glob(pattern: %s)", i, listsQuoted(t, pattern)))
	}
	for i, up := range ups {
		fields = append(fields, fmt.Sprintf("up%d: findUp(name: %s, from: %s)", i, listsQuoted(t, up.name), listsQuoted(t, up.from)))
	}
	for i, r := range roots {
		fields = append(fields, fmt.Sprintf("roots%d: findRoots(start: %s, markers: %s, exclude: %s)", i,
			listsQuoted(t, r.start), listsQuoted(t, r.markers), listsQuoted(t, append([]string{}, r.exclude...))))
	}
	out, err := workspaceQuery(ctx, t, c, ref, "{currentWorkspace{"+strings.Join(fields, "\n")+"}}")
	require.NoError(t, err)
	var res struct {
		CurrentWorkspace map[string]json.RawMessage
	}
	require.NoError(t, json.Unmarshal([]byte(out), &res))
	list := func(field string) []string {
		var got []string
		require.NoError(t, json.Unmarshal(res.CurrentWorkspace[field], &got), field)
		return append([]string{}, got...)
	}
	reference := listsReference{ctx: ctx, t: t, tree: tree}
	for i, pattern := range globs {
		require.Equal(t, reference.glob(tree, pattern), list(fmt.Sprintf("glob%d", i)), "%s: glob %q", ref, pattern)
	}
	for i, up := range ups {
		var got *string
		require.NoError(t, json.Unmarshal(res.CurrentWorkspace[fmt.Sprintf("up%d", i)], &got))
		want := reference.findUp(up.name, up.from)
		if want == "" {
			require.Nil(t, got, "%s: findUp %q from %q", ref, up.name, up.from)
			continue
		}
		require.NotNil(t, got, "%s: findUp %q from %q", ref, up.name, up.from)
		require.Equal(t, want, *got, "%s: findUp %q from %q", ref, up.name, up.from)
	}
	for i, r := range roots {
		require.Equal(t, reference.findRoots(r), list(fmt.Sprintf("roots%d", i)), "%s: findRoots %v", ref, r)
	}
}

// TestGitWorkspaceSparseReadsAcrossCommits asserts that a read of a Git
// workspace's files a commit didn't change is answered at that commit by the
// read at the one before, found by the files it selects before anything runs,
// for a workspace named by its full commit SHA, as CI names one; and that a read
// of a file the commit changed reads the new commit's file. Two sessions of one
// engine read the workspace, at base and then at moved, and the engine reports
// each read's cache outcome to Cloud. The reads by object ID that loading the
// workspace makes, for the plan of its lists and for its sparse tree, are told
// from the workspace's own reads by the span they are made under.
func (WorkspaceSuite) TestGitWorkspaceSparseReadsAcrossCommits(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	_, partial := sparseWorkspaceRepo(ctx, t, c, "type Probe { pub name: String! { \"probe\" } }\n")
	commit := func(tag string) string {
		sha, err := core.NewQuery(c).Git(partial).Ref(tag).CommitSHA(ctx)
		require.NoError(t, err)
		return sha
	}
	base, moved := commit("base"), commit("moved")

	cloud := newTelemetrySplitCloud(t, c)
	engine, err := devEngineContainerAsService(telemetrySplitEngineWithoutCloud(c, devEngineContainer(c))).Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = engine.Stop(ctx) })
	client := telemetrySplitClient(ctx, t, c, daggerCliFile(t, c), engine, cloud)

	// Neither read is one the sparse tree covers, so each makes a sparse tree
	// of its own. moved changes outside/also.txt and nothing in outside/nested.
	const query = `{currentWorkspace{
  unchanged: directory(path: "/outside/nested", include: ["notes.crlf"]){digest}
  changed: directory(path: "/outside", include: ["also.txt"]){file(path: "also.txt"){contents}}
}}`
	type reads struct {
		CurrentWorkspace struct {
			Unchanged struct {
				Digest string
			}
			Changed struct {
				File struct {
					Contents string
				}
			}
		}
	}
	read := func(sha string) reads {
		out, err := client.
			WithNewFile("/query.graphql", query).
			WithEnvVariable("CACHEBUSTER", rand.Text()).
			WithExec([]string{"/bin/dagger", "query", "--doc", "/query.graphql", "-W", partial + "@" + sha}, core.ContainerWithExecOpts{DisableDaggerInDagger: true}).
			Stdout(ctx)
		require.NoError(t, err)
		var res reads
		require.NoError(t, json.Unmarshal([]byte(out), &res))
		return res
	}
	atBase, atMoved := read(base), read(moved)
	require.Equal(t, atBase.CurrentWorkspace.Unchanged.Digest, atMoved.CurrentWorkspace.Unchanged.Digest)
	require.Equal(t, "also\n", atBase.CurrentWorkspace.Changed.File.Contents)
	require.Equal(t, "moved\n", atMoved.CurrentWorkspace.Changed.File.Contents, "a read of a file the commit changed must read the new commit's file")

	type span struct {
		SpanID   string            `json:"spanID"`
		ParentID string            `json:"parentID"`
		Session  string            `json:"session"`
		Name     string            `json:"name"`
		Attrs    map[string]string `json:"attrs"`
	}
	spans := readTelemetrySplitLines[span](ctx, t, cloud, "v1/traces.json.spans")
	// A span is on a line when it starts and on another when it ends, and a
	// span names its parent by its ID.
	spanName := map[string]string{}
	for _, s := range spans {
		spanName[s.SpanID] = s.Name
	}
	// Both sessions run under the test's trace. The engine names each span's
	// session, and parsing each session's workspace ref names its commit.
	commitOf := map[string]string{}
	for _, s := range spans {
		for _, sha := range []string{base, moved} {
			if s.Session != "" && strings.Contains(s.Name, "@"+sha) {
				commitOf[s.Session] = sha
			}
		}
	}
	// The cache outcomes of the reads by object ID, by the span each is made
	// under: the workspace's own reads (Workspace.directory), the loads of the
	// plan of its lists (GitRef.__sparseWorkspaceLists) and the loads of its
	// sparse tree (GitRef.__sparseWorkspaceTree). A read made under another span
	// fails the test, so that none drops out of these silently.
	outcomes := map[string][]string{}
	planOutcomes := map[string][]string{}
	treeOutcomes := map[string][]string{}
	// the routes of the workspace's reads that were answered
	routes := map[string][]string{}
	for _, s := range spans {
		sha := commitOf[s.Session]
		switch {
		case s.Name == "GitRepository.__sparseFiles" && s.Attrs["dagger.io/cache.outcome"] != "":
			outcome := s.Attrs["dagger.io/cache.outcome"]
			switch parent := spanName[s.ParentID]; parent {
			case "Workspace.directory":
				outcomes[sha] = append(outcomes[sha], outcome)
			case "GitRef.__sparseWorkspaceLists":
				planOutcomes[sha] = append(planOutcomes[sha], outcome)
			case "GitRef.__sparseWorkspaceTree":
				treeOutcomes[sha] = append(treeOutcomes[sha], outcome)
			default:
				require.Failf(t, "a read by object ID is made under a span the test does not know", "%q is under %q", s.Name, parent)
			}
		case s.Name == "Workspace.directory" && s.Attrs["dagger.io/cache.outcome"] == "hit":
			routes[sha] = append(routes[sha], s.Attrs["dagger.io/cache.hit.route"])
		}
	}
	t.Logf("sparse read outcomes: base %v, moved %v, other %v; the plan's loads: base %v, moved %v; the sparse tree's: base %v, moved %v; answered reads: base %v, moved %v", outcomes[base], outcomes[moved], outcomes[""], planOutcomes[base], planOutcomes[moved], treeOutcomes[base], treeOutcomes[moved], routes[base], routes[moved])
	require.NotEmpty(t, outcomes[base], "the first session's reads must be found by their session")
	require.NotEmpty(t, outcomes[moved], "the second session's reads must be found by their session")
	require.NotContains(t, outcomes[base], "hit", "the first session's reads have nothing to reuse")
	require.NotContains(t, routes[base], "digest", "the first session's reads have nothing to reuse")
	require.Contains(t, routes[moved], "digest", "a read of files the commit didn't change must be found by the files it selects, as at the commit before")
	require.Equal(t, []string{"executed"}, outcomes[moved], "only the read of a file the commit changed makes a sparse tree, which it makes again")
	// Loading the workspace reads its config files by object ID. The plan's loads
	// at base have nothing to reuse, and moved changed none of the files they
	// read, so base's loads answer both.
	require.Equal(t, []string{"executed", "executed"}, planOutcomes[base], "the plan's two loads, of the config files and of the config they include, have nothing to reuse")
	require.Equal(t, []string{"hit", "hit"}, planOutcomes[moved], "base's loads answer the plan's two at moved, which changed none of the files they read")
	// moved changed a file the sparse tree holds (sparseWorkspaceMove), so its
	// load of the held files runs again.
	require.Equal(t, []string{"executed"}, treeOutcomes[base], "the sparse tree's load has nothing to reuse")
	require.Equal(t, []string{"executed"}, treeOutcomes[moved], "moved changes a file the sparse tree holds, so its load runs again")
}

// TestGitWorkspaceFullReadsStayInsideAfterASparseRead asserts that a read of
// a directory without a filter, after a filtered read of the same directory
// that the whole tree wasn't needed for, and before one, holds only its own
// files: a link in it leading outside it reaches nothing, as it does in the
// filtered copy, while the workspace itself still reads what's outside the
// directory. The filtered read comes from the sparse tree where it holds the
// directory's files (the module's, "planned") and from a tree of the read's own
// where it doesn't ("own"), and the directory has a symlink that leads out of
// it.
func (WorkspaceSuite) TestGitWorkspaceFullReadsStayInsideAfterASparseRead(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	type read struct {
		name string
		opts core.WorkspaceDirectoryOpts
	}
	for _, route := range []struct {
		name string
		dir  string
		// link is the symlink out of dir, and one is a file the read selects
		// beside it.
		link  string
		one   string
		reads []read
	}{
		{
			"planned", "/.dagger/modules/probe", "outward", "dagger.json", []read{
				{"every file", core.WorkspaceDirectoryOpts{Include: []string{"**"}}},
				{"what a sources member reads", core.WorkspaceDirectoryOpts{Exclude: []string{"**/.git"}, Gitignore: true}},
			},
		},
		{
			"own", "/unplanned", "escape", "inner.txt", []read{
				{"every file", core.WorkspaceDirectoryOpts{Include: []string{"**"}}},
				{"what a sources member reads", core.WorkspaceDirectoryOpts{Exclude: []string{"**/.git"}, Gitignore: true}},
			},
		},
	} {
		t.Run(route.name, func(ctx context.Context, t *testctx.T) {
			// The reads run in subtests that run in parallel, so each takes the
			// context and test of the one that calls it.
			view := func(ctx context.Context, t *testctx.T, ref string) {
				t.Helper()
				// The workspace itself reads the file the symlink leads to, so
				// the view failing to is the boundary, not a missing file.
				out, err := workspaceQuery(ctx, t, c, ref, `{currentWorkspace{file(path: "/outside/also.txt"){contents}}}`)
				require.NoError(t, err)
				require.Contains(t, out, "also")
				_, err = workspaceQuery(ctx, t, c, ref,
					fmt.Sprintf(`{currentWorkspace{directory(path: %q){file(path: %q){contents}}}}`, route.dir, route.link))
				require.Error(t, err, "a link out of a directory read must not reach outside it")
			}
			copied := func(ctx context.Context, t *testctx.T, ref string, opts core.WorkspaceDirectoryOpts) {
				t.Helper()
				// The copy holds the symlink, not what it leads to.
				out, err := workspaceQuery(ctx, t, c, ref,
					fmt.Sprintf(`{currentWorkspace{directory(%s){entries}}}`, workspaceDirectoryArgs(t, route.dir, opts)))
				require.NoError(t, err)
				require.Contains(t, out, route.link)
				_, err = workspaceQuery(ctx, t, c, ref,
					fmt.Sprintf(`{currentWorkspace{directory(%s){file(path: %q){contents}}}}`, workspaceDirectoryArgs(t, route.dir, opts), route.link))
				require.Error(t, err, "the copy can't follow the symlink out of the directory")
			}

			t.Run("one file", func(ctx context.Context, t *testctx.T) {
				complete, _ := sparseWorkspaceRepo(ctx, t, c, "type Probe { pub name: String! { \"probe\" } }\n")
				ref := complete + "@base"
				_, err := workspaceReadDigest(ctx, t, c, ref, route.dir, core.WorkspaceDirectoryOpts{Include: []string{route.one}})
				require.NoError(t, err)
				view(ctx, t, ref)
			})
			for _, r := range route.reads {
				t.Run(r.name+", copy first", func(ctx context.Context, t *testctx.T) {
					complete, _ := sparseWorkspaceRepo(ctx, t, c, "type Probe { pub name: String! { \"probe\" } }\n")
					ref := complete + "@base"
					_, err := workspaceReadDigest(ctx, t, c, ref, route.dir, r.opts)
					require.NoError(t, err)
					view(ctx, t, ref)
					copied(ctx, t, ref, r.opts)
				})
				t.Run(r.name+", view first", func(ctx context.Context, t *testctx.T) {
					complete, _ := sparseWorkspaceRepo(ctx, t, c, "type Probe { pub name: String! { \"probe\" } }\n")
					ref := complete + "@base"
					view(ctx, t, ref)
					_, err := workspaceReadDigest(ctx, t, c, ref, route.dir, r.opts)
					require.NoError(t, err)
					view(ctx, t, ref)
					copied(ctx, t, ref, r.opts)
				})
			}
		})
	}
}

// TestGitWorkspaceSubmoduleReadsMatchFullReads asserts that a read of files
// inside a submodule holds them: they are in no list of the commit's own paths,
// so such a read must not count as selecting nothing.
func (WorkspaceSuite) TestGitWorkspaceSubmoduleReadsMatchFullReads(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	srv := core.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		WithNewFile("/parent/dagger.toml", "# "+rand.Text()+"\n").
		WithWorkdir("/").
		WithExec([]string{"sh", "-c", `set -e
git config --global user.email "root@localhost"
git config --global user.name "Test User"
git config --global protocol.file.allow always
git init -q -b main /sub
echo needed > /sub/needed.txt
git -C /sub add -A
git -C /sub commit -qm sub
cd /parent
git init -q -b main
git submodule --quiet add /sub vendor/sub
git config -f .gitmodules submodule.vendor/sub.url ../sub.git
git add -A
git commit -qm parent
mkdir /served
git clone -q --no-local --bare /parent /served/parent.git
git clone -q --no-local --bare /sub /served/sub.git
git -C /served/parent.git update-server-info
git -C /served/sub.git update-server-info
`})
	gitSrv, _ := gitSmartHTTPServiceDirAuth(ctx, t, c, "", srv.Directory("/served"), "", nil)
	gitSrv, err := gitSrv.Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = gitSrv.Stop(ctx) })
	host, err := gitSrv.Hostname(ctx)
	require.NoError(t, err)
	out, err := core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"getent", "hosts", host}).
		Stdout(ctx)
	require.NoError(t, err)
	fields := strings.Fields(out)
	require.NotEmpty(t, fields, "unexpected getent output: %q", out)
	repo := "http://" + fields[0] + "/parent.git"

	opts := core.WorkspaceDirectoryOpts{Include: []string{"vendor/sub/needed.txt"}}
	got, err := workspaceReadDigest(ctx, t, c, repo+"@main", "/", opts)
	require.NoError(t, err)
	want, err := core.NewQuery(c).Git(repo).Ref("main").AsWorkspace().Directory("/", opts).Digest(ctx)
	require.NoError(t, err)
	require.Equal(t, want, got)

	out, err = workspaceQuery(ctx, t, c, repo+"@main", `{currentWorkspace{file(path: "/vendor/sub/needed.txt"){contents}}}`)
	require.NoError(t, err)
	require.Contains(t, out, "needed")

	// The paths of the commit's own tree hold only the submodule's path, so the
	// listing reads find its files in the full tree.
	tree := core.NewQuery(c).Git(repo).Ref("main").Tree(core.GitRefTreeOpts{DiscardGitDir: true})
	requireWorkspaceListsMatch(ctx, t, c, tree, repo+"@main",
		[]string{"*", "**/*", "**/needed.txt", "vendor/**", "vendor/sub/*"},
		[]listsUpRead{{"needed.txt", "vendor/sub"}, {"dagger.toml", "vendor/sub"}, {"needed.txt", "."}, {"sub", "vendor"}},
		[]listsRootsRead{{".", []string{"needed.txt"}, nil}, {"vendor", []string{"needed.txt", "dagger.toml"}, nil}, {"vendor/sub", []string{"dagger.toml"}, nil}})
}

// TestGitWorkspaceModuleReadsOutsideItsFiles asserts that a module can still
// read what module loading didn't: a +defaultPath directory outside every
// module comes from the whole tree, whole.
func (WorkspaceSuite) TestGitWorkspaceModuleReadsOutsideItsFiles(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	complete, _ := sparseWorkspaceRepo(ctx, t, c, `type Probe {
  pub read(dir: Directory! @defaultPath(path: "/outside")): String! {
    dir.file("also.txt").contents + dir.file("lost.txt").contents
  }
}
`)
	out, err := core.NewQuery(c).Container().From(alpineImage).
		WithMountedFile(testCLIBinPath, daggerCliFile(t, c)).
		WithWorkdir("/empty").
		With(workspaceSelectionDaggerCall("-W", complete+"@base", "probe", "read")).
		Stdout(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "also")
	require.Contains(t, out, "lost ")
}

// TestGitWorkspaceSparseFilesNeedAccess asserts that a Git workspace's sparse
// files, which every caller of a repository's URL shares in the engine's
// mirror, are served only to a caller who may read the repository: after a
// caller with the token has fetched a file, a caller with the wrong token gets
// an error, not the file.
func (WorkspaceSuite) TestGitWorkspaceSparseFilesNeedAccess(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	secret := "secret " + rand.Text()
	srv := core.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		WithNewFile("/repo/data/secret.txt", secret+"\n").
		WithWorkdir("/repo").
		WithExec([]string{"sh", "-c", `set -e
git init -q -b main
git add -A
git -c user.email=root@localhost -c user.name=Test commit -qm base
git clone -q --bare /repo /served/repo.git
git -C /served/repo.git config uploadpack.allowFilter true
git -C /served/repo.git config uploadpack.allowAnySHA1InWant true
git -C /served/repo.git update-server-info
git rev-parse HEAD:data/secret.txt > /oid
`})
	oid, err := srv.File("/oid").Contents(ctx)
	require.NoError(t, err)
	token := "token-" + rand.Text()
	gitSrv, _ := gitSmartHTTPServiceDirAuth(ctx, t, c, "", srv.Directory("/served"), "", core.NewQuery(c).SetSecret("sparse-token-"+rand.Text(), token))
	gitSrv, err = gitSrv.Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = gitSrv.Stop(ctx) })
	host, err := gitSrv.Hostname(ctx)
	require.NoError(t, err)
	out, err := core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"getent", "hosts", host}).
		Stdout(ctx)
	require.NoError(t, err)
	fields := strings.Fields(out)
	require.NotEmpty(t, fields, "unexpected getent output: %q", out)
	repoURL := "http://" + fields[0] + "/repo.git"

	read := func(token string) (string, error) {
		id, err := core.NewQuery(c).SetSecret("sparse-read-"+rand.Text(), token).ID(ctx)
		require.NoError(t, err)
		var res struct {
			Git struct {
				SparseFiles struct {
					File struct {
						Contents string
					}
				} `json:"__sparseFiles"`
			}
		}
		err = c.Do(ctx, &dagger.Request{Query: fmt.Sprintf(
			`query{git(url: %q, httpAuthToken: %q){__sparseFiles(files: [%q]){file(path: "data/secret.txt"){contents}}}}`,
			repoURL, id, "100644 "+strings.TrimSpace(oid)+" data/secret.txt",
		)}, &dagger.Response{Data: &res})
		return res.Git.SparseFiles.File.Contents, err
	}

	got, err := read(token)
	require.NoError(t, err)
	require.Equal(t, secret+"\n", got)

	got, err = read(token + "-wrong")
	require.Error(t, err, "a wrong token must not be served files another caller fetched")
	require.NotContains(t, got, secret)
}

// TestGitWorkspaceSparsePartReads asserts that a filtered read of a Git
// workspace that needs a tree of its own fetches no file until one is used, that
// taking a directory of it needs only the files of that directory, that asking
// whether a path is in it needs none where the list of its files settles that,
// and that a directory, a file or a path of it is answered as on the same read
// of a full checkout. Taking a file of it needs all its files.
func (WorkspaceSuite) TestGitWorkspaceSparsePartReads(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	complete, partial := sparseWorkspaceRepo(ctx, t, c, "type Probe { pub name: String! { \"probe\" } }\n")

	// The read of everything selects the file the partial server has lost, so
	// nothing that takes all its files succeeds there.
	everything := core.WorkspaceDirectoryOpts{Include: []string{"outside/**", "unplanned/**", "linkdir"}}
	full := func(opts core.WorkspaceDirectoryOpts) *core.Directory {
		return core.NewQuery(c).Git(complete).Ref("base").AsWorkspace().Directory("/", opts)
	}
	query := func(ctx context.Context, t *testctx.T, ref string, opts core.WorkspaceDirectoryOpts, selection string) (gjson.Result, error) {
		t.Helper()
		out, err := workspaceQuery(ctx, t, c, ref+"@base",
			fmt.Sprintf(`{currentWorkspace{directory(%s){%s}}}`, workspaceDirectoryArgs(t, "/", opts), selection))
		return gjson.Get(out, "currentWorkspace.directory"), err
	}
	sameDirectory := func(ctx context.Context, t *testctx.T, ref string, opts core.WorkspaceDirectoryOpts, p string) {
		t.Helper()
		want, err := full(opts).Directory(p).Digest(ctx)
		require.NoError(t, err)
		got, err := query(ctx, t, ref, opts, fmt.Sprintf(`directory(path: %q){digest}`, p))
		require.NoError(t, err)
		require.Equal(t, want, got.Get("directory.digest").String())
	}
	sameFile := func(ctx context.Context, t *testctx.T, ref string, opts core.WorkspaceDirectoryOpts, p string) {
		t.Helper()
		want, err := full(opts).File(p).Contents(ctx)
		require.NoError(t, err)
		got, err := query(ctx, t, ref, opts, fmt.Sprintf(`file(path: %q){contents}`, p))
		require.NoError(t, err)
		require.Equal(t, want, got.Get("file.contents").String())
	}
	sameExists := func(ctx context.Context, t *testctx.T, ref, p string) {
		t.Helper()
		want, wantErr := full(everything).Exists(ctx, p)
		got, err := query(ctx, t, ref, everything, fmt.Sprintf(`exists(path: %q)`, p))
		if wantErr != nil {
			require.Error(t, err, "exists %q", p)
			return
		}
		require.NoError(t, err)
		require.Equal(t, want, got.Get("exists").Bool(), "exists %q", p)
	}

	t.Run("only the files of a directory that is taken", func(ctx context.Context, t *testctx.T) {
		// A file of its own .gitattributes changes, a directory with a
		// .gitignore below the root's, and one with a link leading out of it.
		for _, p := range []string{"outside/nested", "/unplanned/", "unplanned/sub", "outside/../unplanned"} {
			t.Run(p, func(ctx context.Context, t *testctx.T) {
				sameDirectory(ctx, t, partial, everything, p)
			})
		}
		// A file is taken from the whole read, so these need all of it.
		for _, p := range []string{"outside/nested/notes.crlf", "unplanned/inner.txt"} {
			t.Run(p, func(ctx context.Context, t *testctx.T) {
				sameFile(ctx, t, complete, everything, p)
			})
		}
		for _, p := range []string{"outside/lost.txt", "unplanned", "unplanned/sub/deep.txt", "unplanned/sub/", "outside/../unplanned", "outside/none", ".gitattributes", ""} {
			t.Run("exists "+p, func(ctx context.Context, t *testctx.T) {
				sameExists(ctx, t, partial, p)
			})
		}
		t.Run("a path the read doesn't have", func(ctx context.Context, t *testctx.T) {
			_, err := query(ctx, t, partial, everything, `directory(path: "no/such"){digest}`)
			requireErrOut(t, err, "no such file or directory")
			_, err = query(ctx, t, complete, everything, `file(path: "no/such"){contents}`)
			requireErrOut(t, err, "no such file or directory")
		})
		t.Run("all of them", func(ctx context.Context, t *testctx.T) {
			// The read is made, and only taking all of it, or a file of it,
			// needs the lost file.
			_, err := query(ctx, t, partial, everything, `id`)
			require.NoError(t, err)
			for _, selection := range []string{`digest`, `file(path: "unplanned/inner.txt"){contents}`} {
				_, err = query(ctx, t, partial, everything, selection)
				require.Error(t, err, selection)
			}
		})
	})

	t.Run("what the list of files can't settle", func(ctx context.Context, t *testctx.T) {
		// Through a link, to a link, or back up with "..": each takes the read's
		// files, from the complete server.
		for _, p := range []string{".", ":", "linkdir/nested"} {
			t.Run(p, func(ctx context.Context, t *testctx.T) {
				sameDirectory(ctx, t, complete, everything, p)
			})
		}
		t.Run("a link", func(ctx context.Context, t *testctx.T) {
			sameFile(ctx, t, complete, everything, "unplanned/escape")
		})
		for _, p := range []string{"unplanned/escape", "linkdir/nested", "outside/also.txt/child"} {
			t.Run("exists "+p, func(ctx context.Context, t *testctx.T) {
				sameExists(ctx, t, complete, p)
			})
		}
	})

	t.Run("a read that is already here", func(ctx context.Context, t *testctx.T) {
		// A repository of its own: a checkout another test has made would
		// not show here.
		own, _ := sparseWorkspaceRepo(ctx, t, c, "type Probe { pub name: String! { \"probe\" } }\n")
		sink := newAgentTraceSink(t)
		client := connect(ctx, t, append(sink.clientOpts(), dagger.WithWorkspace(own+"@base"))...)
		read := func(include ...string) *core.Directory {
			return core.NewQuery(client).CurrentWorkspace().Directory("/", core.WorkspaceDirectoryOpts{Include: include})
		}
		// checkouts returns how many files each sparse checkout by ID in the
		// trace holds, once one holds files.
		checkouts := func(files int) (got []int) {
			require.EventuallyWithT(t, func(ct *assert.CollectT) {
				got = nil
				sink.read(func(db *dagui.DB) {
					for _, fetch := range gitFetchesByID(db, own) {
						got = append(got, fetch.selected)
					}
				})
				assert.Contains(ct, got, files)
			}, time.Minute, 100*time.Millisecond)
			return got
		}
		// The same files as here, by a call of its own that nothing has read,
		// so a part of it is checked out on its own.
		elsewhere := read("linkdir", "unplanned/**", "outside/**")

		here := read(everything.Include...)
		_, err := here.Glob(ctx, "**")
		require.NoError(t, err)
		// outside/nested's four files and the root's .gitattributes.
		_, err = elsewhere.Directory("outside/nested").Digest(ctx)
		require.NoError(t, err)
		before := checkouts(5)

		contents, err := here.File("outside/also.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "also\n", contents)
		_, err = here.Directory("unplanned").Digest(ctx)
		require.NoError(t, err)
		// outside's seven files and .gitattributes. Its span arrives after
		// those of any checkout the parts of here had made.
		_, err = elsewhere.Directory("outside").Digest(ctx)
		require.NoError(t, err)
		require.Equal(t, append(before, 8), checkouts(8))
	})

	t.Run("files that can't be fetched", func(ctx context.Context, t *testctx.T) {
		// Asking only for an id asks whether the call itself succeeds.
		t.Run("a read made at once", func(ctx context.Context, t *testctx.T) {
			opts := core.WorkspaceDirectoryOpts{Include: []string{"outside/lost.txt"}, Gitignore: true}
			_, err := query(ctx, t, partial, opts, `id`)
			require.Error(t, err)
		})
		t.Run("a part of a read", func(ctx context.Context, t *testctx.T) {
			for _, selection := range []string{`directory(path: "outside"){id}`, `file(path: "outside/lost.txt"){id}`} {
				_, err := query(ctx, t, partial, everything, selection)
				require.Error(t, err, selection)
			}
		})
		t.Run("a copy of a read", func(ctx context.Context, t *testctx.T) {
			// Git.asWorkspace would check out the whole tree, so this is the
			// client's own workspace.
			client := connect(ctx, t, dagger.WithWorkspace(partial+"@base"))
			read := core.NewQuery(client).CurrentWorkspace().Directory("/", everything)
			_, err := read.ID(ctx)
			require.NoError(t, err)
			_, err = core.NewQuery(client).Directory().WithDirectory("/x", read).ID(ctx)
			require.Error(t, err)
		})
	})

	t.Run("a path that is all the read selects", func(ctx context.Context, t *testctx.T) {
		sameDirectory(ctx, t, complete, core.WorkspaceDirectoryOpts{Include: []string{"unplanned/**"}}, "unplanned")
		sameFile(ctx, t, complete, core.WorkspaceDirectoryOpts{Include: []string{"outside/also.txt"}}, "outside/also.txt")
	})
}

// TestGitWorkspaceSparsePartReadsAcrossCommits asserts that work on a directory
// or a file of a read that a commit didn't change is reused at that commit,
// though the read as a whole changed, whether or not something had read the
// whole read before the part was taken, at either commit.
func (WorkspaceSuite) TestGitWorkspaceSparsePartReadsAcrossCommits(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	for _, order := range []struct {
		name string
		// Whether the whole read is used before its parts, at each commit.
		wholeFirstAtBase, wholeFirstAtMoved bool
	}{
		{"the parts first", false, false},
		{"the whole read first", true, true},
		{"the whole read first, then the parts first", true, false},
		{"the parts first, then the whole read first", false, true},
	} {
		t.Run(order.name, func(ctx context.Context, t *testctx.T) {
			complete, _ := sparseWorkspaceRepo(ctx, t, c, "type Probe { pub name: String! { \"probe\" } }\n")
			// Each exec prints bytes of its own, so two print the same only if
			// the second is the first, reused.
			build := func(tag string, wholeFirst bool) (whole, dir, file string) {
				sha, err := core.NewQuery(c).Git(complete).Ref(tag).CommitSHA(ctx)
				require.NoError(t, err)
				client := connect(ctx, t, dagger.WithWorkspace(complete+"@"+sha))
				read := core.NewQuery(client).CurrentWorkspace().Directory("/", core.WorkspaceDirectoryOpts{Include: []string{"outside/**", "unplanned/**"}})
				run := func(ctr *core.Container) string {
					out, err := ctr.
						WithExec([]string{"sh", "-c", "head -c 16 /dev/urandom | base64; find /src -type f | sort | xargs cat"}).
						Stdout(ctx)
					require.NoError(t, err)
					return out
				}
				base := core.NewQuery(client).Container().From(alpineImage)
				if wholeFirst {
					whole = run(base.WithMountedDirectory("/src", read))
				}
				dir = run(base.WithMountedDirectory("/src", read.Directory("unplanned")))
				file = run(base.WithMountedFile("/src", read.File("unplanned/sub/deep.txt")))
				if !wholeFirst {
					whole = run(base.WithMountedDirectory("/src", read))
				}
				return whole, dir, file
			}
			// moved changes outside/also.txt, and nothing in unplanned.
			wholeAtBase, dirAtBase, fileAtBase := build("base", order.wholeFirstAtBase)
			wholeAtMoved, dirAtMoved, fileAtMoved := build("moved", order.wholeFirstAtMoved)
			require.NotEqual(t, wholeAtBase, wholeAtMoved)
			require.Contains(t, dirAtBase, "inner")
			require.Contains(t, fileAtBase, "deep")
			require.Equal(t, dirAtBase, dirAtMoved)
			require.Equal(t, fileAtBase, fileAtMoved)
		})
	}
}

// wideReadRepoScript makes, from the nonce it is given, a repository of 324
// files that a read excluding **/*.log selects all of and three more that it
// leaves out, at several depths, tagged base, and a commit tagged moved that
// changes one of the files. It leaves a bare clone that serves partial fetches
// at /served/repo.git.
const wideReadRepoScript = `set -e
git config --global user.email "root@localhost"
git config --global user.name "Test User"
nonce=$1
git init -q -b main /repo
cd /repo
files() {
	mkdir -p "$1"
	i=0
	while [ "$i" -lt "$2" ]; do
		echo "$1/$i $nonce" > "$1/f$i"
		i=$((i+1))
	done
}
echo "# $nonce" > dagger.toml
files app/src 60
files app/src/nested 40
files app/assets 20
printf '#!/bin/sh\necho %s\n' "$nonce" > app/src/run.sh
chmod +x app/src/run.sh
ln -s src/f0 app/link
files lib/a 80
files lib/b 50
echo "notes $nonce" > lib/notes.txt
files svc/api/handlers 60
files svc/api/model 10
for log in skip.log lib/debug.log svc/api/handlers/trace.log; do
	echo "$log $nonce" > "$log"
done
git add -A
git commit -qm base
git tag base
echo "moved $nonce" > app/src/nested/f0
git commit -qam moved
git tag moved
git clone -q --no-local --bare /repo /served/repo.git
git -C /served/repo.git config uploadpack.allowFilter true
git -C /served/repo.git config uploadpack.allowAnySHA1InWant true
git -C /served/repo.git update-server-info
`

// serveWideReadRepo serves a repository of its own, made by wideReadRepoScript,
// and returns its ref without a version.
func serveWideReadRepo(ctx context.Context, t *testctx.T, c *dagger.Client) string {
	t.Helper()
	srv := core.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		WithExec([]string{"sh", "-c", wideReadRepoScript, "sh", rand.Text()})
	gitSrv, _ := gitSmartHTTPServiceDirAuth(ctx, t, c, "", srv.Directory("/served"), "", nil)
	gitSrv, err := gitSrv.Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = gitSrv.Stop(ctx) })
	host, err := gitSrv.Hostname(ctx)
	require.NoError(t, err)
	out, err := core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"getent", "hosts", host}).
		Stdout(ctx)
	require.NoError(t, err)
	fields := strings.Fields(out)
	require.NotEmpty(t, fields, "unexpected getent output: %q", out)
	return "http://" + fields[0] + "/repo.git"
}

// TestGitWorkspaceSparsePartReadsFetchTheRest asserts that directories of a
// read taken one after another ask the remote twice, for the first one's files
// and then, when one lacks files, for the rest of the read, and that each gives
// what a full checkout gives.
func (WorkspaceSuite) TestGitWorkspaceSparsePartReadsFetchTheRest(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	repo := serveWideReadRepo(ctx, t, c)
	sha, err := core.NewQuery(c).Git(repo).Tag("base").CommitSHA(ctx)
	require.NoError(t, err)
	sink := newAgentTraceSink(t)
	client := connect(ctx, t, append(sink.clientOpts(), dagger.WithWorkspace(repo+"@"+sha))...)
	opts := core.WorkspaceDirectoryOpts{Exclude: []string{"**/*.log"}}
	read := core.NewQuery(client).CurrentWorkspace().Directory("/", opts)

	// Each of these holds more files than anything the workspace load fetches,
	// and a number of its own. app/src holds nothing app doesn't.
	parts := []string{"app", "app/src", "lib/a", "lib/b", "svc"}
	const fewestFiles = 50
	digests := make([]string, len(parts))
	for i, p := range parts {
		digests[i], err = read.Directory(p).Digest(ctx)
		require.NoError(t, err, p)
	}

	// A span for each part's checkout, and one for each of the two holds of the
	// mirror that fetch for a part.
	var fetches []gitFetchByID
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		fetches = nil
		sink.read(func(db *dagui.DB) {
			for _, fetch := range gitFetchesByID(db, repo) {
				if fetch.selected >= fewestFiles {
					fetches = append(fetches, fetch)
				}
			}
		})
		assert.Len(ct, fetches, len(parts)+2)
	}, time.Minute, 100*time.Millisecond)
	// The objects asked for, by how many files the part that asked holds: app's
	// 122 files by its tree, and no others. app/src, which lacks none, asks for
	// nothing. lib/a's 80 files bring the rest: the trees of lib/a, lib/b and
	// svc/api/model, and lib/notes.txt and the 60 files of svc/api/handlers by
	// ID. lib/b and svc then lack none.
	asked := map[int][]int{}
	for _, fetch := range fetches {
		if len(fetch.requests) > 0 {
			asked[fetch.selected] = append(asked[fetch.selected], fetch.requests...)
		}
	}
	require.Equal(t, map[int][]int{122: {1}, 80: {3 + 61}}, asked)

	// The workspace of a ref reads the full checkout.
	full := core.NewQuery(c).Git(repo).Ref(sha).AsWorkspace().Directory("/", opts)
	for i, p := range parts {
		want, err := full.Directory(p).Digest(ctx)
		require.NoError(t, err, p)
		require.Equal(t, want, digests[i], p)
	}
}

// TestGitWorkspaceSparseReadFetchesWholeDirectories asserts that a wide read of
// a Git workspace asks for each directory it selects whole by its tree's ID and
// for the other files by their IDs, that the same read of a commit that changed
// one file asks for that file alone, and that both give what a full checkout
// gives.
func (WorkspaceSuite) TestGitWorkspaceSparseReadFetchesWholeDirectories(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	repo := serveWideReadRepo(ctx, t, c)

	opts := core.WorkspaceDirectoryOpts{Exclude: []string{"**/*.log"}}
	for _, read := range []struct {
		tag   string
		trees int
		asked []int
	}{
		// app, lib/a, lib/b and svc/api/model are selected whole. The other
		// selected files, lib/notes.txt and the 60 of svc/api/handlers, are in
		// directories with a file left out, so they are asked by ID.
		{"base", 4, []int{4 + 61}},
		// One file is too few to ask for a tree.
		{"moved", 0, []int{1}},
	} {
		sha, err := core.NewQuery(c).Git(repo).Tag(read.tag).CommitSHA(ctx)
		require.NoError(t, err)
		sink := newAgentTraceSink(t)
		client := connect(ctx, t, append(sink.clientOpts(), dagger.WithWorkspace(repo+"@"+sha))...)
		var res struct {
			CurrentWorkspace struct {
				Directory struct{ Digest string }
			}
		}
		require.NoError(t, client.Do(ctx, &dagger.Request{
			Query:     `query($exclude: [String!]) { currentWorkspace { directory(path: "/", exclude: $exclude) { digest } } }`,
			Variables: map[string]any{"exclude": opts.Exclude},
		}, &dagger.Response{Data: &res}), read.tag)

		// The workspace of a ref reads the full checkout.
		full, err := core.NewQuery(c).Git(repo).Ref(sha).AsWorkspace().Directory("/", opts).Digest(ctx)
		require.NoError(t, err)
		require.Equal(t, full, res.CurrentWorkspace.Directory.Digest, read.tag)

		// The load fetches a few files by ID too: the read's fetch is the one
		// for all 324.
		var fetch gitFetchByID
		require.EventuallyWithT(t, func(ct *assert.CollectT) {
			sink.read(func(db *dagui.DB) {
				for _, got := range gitFetchesByID(db, repo) {
					if got.selected == 324 {
						fetch = got
					}
				}
			})
			assert.Equal(ct, 324, fetch.selected, "%s: the trace shows no fetch for the read", read.tag)
		}, time.Minute, 100*time.Millisecond)
		require.Equal(t, read.trees, fetch.trees, read.tag)
		require.Equal(t, read.asked, fetch.requests, read.tag)
	}
}

// gitFetchByID is what the span of a hold of a Git mirror records of the files
// fetched by ID during it.
type gitFetchByID struct {
	selected, trees int
	requests        []int
}

// gitFetchesByID lists the fetches by ID a session's trace shows from the Git
// repository at url.
func gitFetchesByID(db *dagui.DB, url string) (fetches []gitFetchByID) {
	for _, span := range db.Spans.Order {
		if span.Name != "holding git mirror lock: "+url {
			continue
		}
		var fetch gitFetchByID
		for name, value := range map[string]any{
			"dagger.git.sparse.selected_objects":  &fetch.selected,
			"dagger.git.sparse.requested_trees":   &fetch.trees,
			"dagger.git.sparse.requested_objects": &fetch.requests,
		} {
			if recorded, ok := span.ExtraAttributes.Get(name); ok {
				_ = json.Unmarshal(recorded, value)
			}
		}
		if fetch.selected > 0 {
			fetches = append(fetches, fetch)
		}
	}
	return fetches
}

// sparseTreeBuilds counts the sparse trees a session's trace shows built from
// the Git repository at url: each is a hold of the repository's mirror lock
// that lists a commit's tree. A copy doesn't count: a session that waits on the
// run of another session that builds the tree has a copy of that run's spans in
// its trace (dagui.Span.Copy), which shows the build and isn't this session's
// own.
//
// A trace holds what has reached the sink, and no span says that all of a
// call's spans have. The engine exports a call's own span at once, and the
// spans of the work under it in batches every 100ms, so a trace can hold the
// call's finished span, and even its finished resolver, before the lock hold or
// its git ls-tree. A count of 0 is therefore never read as "no build" on its
// own: a test waits for the build it expects (awaitSparseTreeBuilds), and counts
// again after the sessions have ended, for builds it doesn't expect. A batch
// the sink never gets can then only hide a duplicate build. It can't fail a
// run that was right, except by hiding the one expected build's own spans,
// which makes the wait time out.
func sparseTreeBuilds(db *dagui.DB, url string) (builds int) {
	for _, span := range db.Spans.Order {
		if span.Copy || span.Name != "holding git mirror lock: "+url {
			continue
		}
		for _, child := range span.ChildSpans.Spans() {
			if strings.HasPrefix(child.Name, "git ls-tree") {
				builds++
			}
		}
	}
	return builds
}

// awaitSparseTreeBuilds waits for the session's trace to show a build of the
// sparse tree from the repository at url, and returns the builds it shows by
// then.
func awaitSparseTreeBuilds(t *testctx.T, sink *agentTraceSink, url string) (builds int) {
	t.Helper()
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		sink.read(func(db *dagui.DB) { builds = sparseTreeBuilds(db, url) })
		assert.NotZero(ct, builds, "the session's trace shows no build of the sparse tree")
	}, time.Minute, 100*time.Millisecond)
	return builds
}

// TestGitWorkspaceSparseTreeBuiltOnceAcrossSessions asserts that sessions on
// one engine that ask for one commit's sparse workspace tree at the same moment
// don't each build it under the repository's Git mirror lock, one after
// another: the tree is built once, and every session gets a tree of its own to
// read, which outlives the session that built it.
func (WorkspaceSuite) TestGitWorkspaceSparseTreeBuiltOnceAcrossSessions(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	url, _ := sparseWorkspaceRepo(ctx, t, c, "type Probe { pub name: String! { \"probe\" } }\n")
	sha, err := core.NewQuery(c).Git(url).Tag("base").CommitSHA(ctx)
	require.NoError(t, err)

	type session struct {
		sink   *agentTraceSink
		client *dagger.Client
	}
	sessions := make([]*session, 6)
	for i := range sessions {
		sink := newAgentTraceSink(t)
		client := connect(ctx, t, sink.clientOpts()...)
		// Each session resolves the commit first, so that the calls below start
		// together.
		_, err := core.NewQuery(client).Git(url).Ref(sha).CommitSHA(ctx)
		require.NoError(t, err)
		sessions[i] = &session{sink: sink, client: client}
	}

	type treeRead struct {
		Git struct {
			Ref struct {
				Tree struct {
					Entries []string
					File    struct{ Contents string }
				} `json:"tree"`
			}
		}
	}
	read := func(s *session, selection string) (treeRead, error) {
		var res treeRead
		err := s.client.Do(ctx, &dagger.Request{
			Query: `query($url: String!, $sha: String!) {
				git(url: $url) { ref(name: $sha) { tree: __sparseWorkspaceTree(cwd: ".") { ` + selection + ` } } }
			}`,
			Variables: map[string]any{"url": url, "sha": sha},
		}, &dagger.Response{Data: &res})
		return res, err
	}

	reads := make([]treeRead, len(sessions))
	errs := make([]error, len(sessions))
	gate := make(chan struct{})
	var wg sync.WaitGroup
	for i, s := range sessions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-gate
			reads[i], errs[i] = read(s, "entries")
		}()
	}
	close(gate)
	wg.Wait()
	for i := range sessions {
		require.NoError(t, errs[i], "session %d", i)
		require.Contains(t, reads[i].Git.Ref.Tree.Entries, "dagger.toml")
		require.Equal(t, reads[0].Git.Ref.Tree.Entries, reads[i].Git.Ref.Tree.Entries, "session %d", i)
	}

	// The reads have returned, so the tree is built, but the spans of its build
	// may still be on their way: wait for them to show in a trace.
	var builder *session
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		builder = nil
		for _, s := range sessions {
			s.sink.read(func(db *dagui.DB) {
				if sparseTreeBuilds(db, url) > 0 {
					builder = s
				}
			})
		}
		assert.NotNil(ct, builder, "no session's trace shows a build of the sparse tree")
	}, time.Minute, 100*time.Millisecond)

	// The session that built the tree ends, and the others still read theirs.
	require.NoError(t, builder.client.Close())
	for i, s := range sessions {
		if s == builder {
			continue
		}
		res, err := read(s, `file(path: "dagger.toml") { contents }`)
		require.NoError(t, err, "session %d after the builder ended", i)
		require.Contains(t, res.Git.Ref.Tree.File.Contents, "probe")
	}

	// Then the others end, which delivers what their traces still hold, and every
	// trace is counted again: the tree was built once, by one session.
	for _, s := range sessions {
		if s != builder {
			require.NoError(t, s.client.Close())
		}
	}
	builds := make([]int, len(sessions))
	total := 0
	for i, s := range sessions {
		s.sink.read(func(db *dagui.DB) { builds[i] = sparseTreeBuilds(db, url) })
		total += builds[i]
	}
	require.Equal(t, 1, total, "sparse trees built by %d sessions that asked for it at the same moment, per session: %v", len(sessions), builds)
}

// TestGitWorkspaceSparseTreeNotSharedAcrossCredentials asserts that a session
// holding another token for a repository doesn't share the sparse tree that a
// session with the right token asked for at the same moment: it builds a tree of
// its own, or is refused, and is never handed the first session's. The secrets
// have different names, which is what sets their handles apart: the handle of a
// setSecret secret is made from its name, not its value.
func (WorkspaceSuite) TestGitWorkspaceSparseTreeNotSharedAcrossCredentials(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	srv := core.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		WithNewFile("/repo/dagger.toml", "# "+rand.Text()+"\n").
		WithWorkdir("/repo").
		WithExec([]string{"sh", "-c", `set -e
git init -q -b main
git add -A
git -c user.email=root@localhost -c user.name=Test commit -qm base
git clone -q --bare /repo /served/repo.git
git -C /served/repo.git config uploadpack.allowFilter true
git -C /served/repo.git config uploadpack.allowAnySHA1InWant true
git -C /served/repo.git update-server-info
git rev-parse HEAD > /sha
`})
	sha, err := srv.File("/sha").Contents(ctx)
	require.NoError(t, err)
	sha = strings.TrimSpace(sha)
	token := "token-" + rand.Text()
	gitSrv, _ := gitSmartHTTPServiceDirAuth(ctx, t, c, "", srv.Directory("/served"), "", core.NewQuery(c).SetSecret("sparse-token-"+rand.Text(), token))
	gitSrv, err = gitSrv.Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = gitSrv.Stop(ctx) })
	host, err := gitSrv.Hostname(ctx)
	require.NoError(t, err)
	out, err := core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"getent", "hosts", host}).
		Stdout(ctx)
	require.NoError(t, err)
	fields := strings.Fields(out)
	require.NotEmpty(t, fields, "unexpected getent output: %q", out)
	repoURL := "http://" + fields[0] + "/repo.git"

	type session struct {
		sink   *agentTraceSink
		client *dagger.Client
	}
	read := func(s *session, name, token string) error {
		id, err := core.NewQuery(s.client).SetSecret(name, token).ID(ctx)
		require.NoError(t, err)
		var res struct {
			Git struct {
				Ref struct {
					Tree struct{ ID string }
				}
			}
		}
		query := fmt.Sprintf(
			`query{git(url: %q, httpAuthToken: %q){ref(name: %q){tree: __sparseWorkspaceTree(cwd: "."){id}}}}`,
			repoURL, id, sha,
		)
		return s.client.Do(ctx, &dagger.Request{Query: query}, &dagger.Response{Data: &res})
	}
	newSession := func() *session {
		sink := newAgentTraceSink(t)
		return &session{sink: sink, client: connect(ctx, t, sink.clientOpts()...)}
	}

	holder, other := newSession(), newSession()
	require.NoError(t, read(holder, "sparse-token-holder", token))
	require.Equal(t, 1, awaitSparseTreeBuilds(t, holder.sink, repoURL), "the session with the token builds the tree")

	// A read that succeeds built its tree, and the trace shows the build once its
	// spans arrive. A session handed the first session's tree shows none.
	err = read(other, "sparse-token-other", token+"-wrong")
	if err == nil {
		require.Equal(t, 1, awaitSparseTreeBuilds(t, other.sink, repoURL), "a session with another token must be refused or build its own tree, not be handed the first session's")
	}
}
