package core

import (
	"context"
	"crypto/rand"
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

// workspaceKeyTree is a workspace whose caller module depends on dep, declares
// lib as a client, and lib declares sublib. Stamp changes on every run, so an
// equal answer is a shared result.
func workspaceKeyTree() map[string]string {
	dang := func(name string) string {
		return "type " + name + " {\n  pub message: String! {\n    \"hi\"\n  }\n}\n"
	}
	manifest := func(name string) string {
		return "name = \"" + name + "\"\nengineVersion = \"latest\"\n\n[runtime]\nsource = \"dang\"\n"
	}
	return map[string]string{
		"README.md": "readme\n",
		"dagger.toml": `[modules.go]
source = "go"

[sdks.go]
module = "go"

[sdks.go.scopes."modules/caller"]
is-module = true
clients = ["./modules/lib"]

[sdks.go.scopes."modules/lib"]
is-module = true
clients = ["./modules/sublib"]
`,
		"modules/caller/dagger.json": `{"name":"caller","engineVersion":"latest","sdk":{"source":"go"},"source":".","dependencies":[{"name":"dep","source":"../dep"}]}`,
		"modules/caller/main.go": `package main

import (
	"strconv"
	"time"
)

type Caller struct{}

func (m *Caller) Stamp() string {
	return strconv.FormatInt(time.Now().UnixNano(), 10)
}
`,
		// Each test run has its own module, so it never hits another's results.
		"modules/caller/nonce.go":           "package main\n\n// " + rand.Text() + "\n",
		"modules/dep/dagger-module.toml":    manifest("dep"),
		"modules/dep/main.dang":             dang("Dep"),
		"modules/lib/dagger-module.toml":    manifest("lib"),
		"modules/lib/main.dang":             dang("Lib"),
		"modules/sublib/dagger-module.toml": manifest("sublib"),
		"modules/sublib/main.dang":          dang("Sublib"),
	}
}

// workspaceKeyChanges are changes that give the caller module another
// identity, each a file and its new contents.
var workspaceKeyChanges = map[string][2]string{
	"the module":           {"modules/caller/extra.go", "package main\n"},
	"a dependency":         {"modules/dep/main.dang", "type Dep {\n  pub message: String! {\n    \"changed\"\n  }\n}\n"},
	"a declared client":    {"modules/lib/main.dang", "type Lib {\n  pub message: String! {\n    \"changed\"\n  }\n}\n"},
	"a client of a client": {"modules/sublib/main.dang", "type Sublib {\n  pub message: String! {\n    \"changed\"\n  }\n}\n"},
}

// callerStamp serves the workspace's caller module and returns its stamp.
func callerStamp(t *testctx.T, c *dagger.Client, ws *core.Workspace) string {
	t.Helper()
	require.NoError(t, ws.ModuleSource("/modules/caller").AsModule().Serve(t.Context()))
	res, err := testutil.QueryWithClient[struct {
		Caller struct {
			Stamp string
		}
	}](c, t, `{caller{stamp}}`, nil)
	require.NoError(t, err)
	return res.Caller.Stamp
}

// A module of a checkout's HEAD, which has no repository URL and so loads as a
// directory, is keyed on its code and its dependencies, and its calls on the
// clients the config of its tree declares for it and theirs. Neither the
// commit nor the rest of the tree is part of it. Each stamp is read in a
// session of its own.
func (ModuleLoadingSuite) TestHeadWorkspaceModuleKey(ctx context.Context, t *testctx.T) {
	// checkout commits files to a checkout of their own, and returns a commit
	// function and the stamp of the caller module of HEAD's workspace, with the
	// edits.
	checkout := func(t *testctx.T, files map[string]string) (commit func(map[string]string), stamp func(...[2]string) string) {
		workdir := t.TempDir()
		initGitRepo(ctx, t, workdir)
		commit = func(files map[string]string) {
			for path, contents := range files {
				path = filepath.Join(workdir, path)
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, []byte(contents), 0o644))
			}
			for _, args := range [][]string{{"add", "-A"}, {"commit", "-qm", "commit"}} {
				cmd := exec.CommandContext(ctx, "git", args...)
				cmd.Dir = workdir
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, string(out))
			}
		}
		commit(files)
		stamp = func(edits ...[2]string) string {
			c := connect(ctx, t, dagger.WithWorkdir(workdir))
			ws := core.NewQuery(c).CurrentWorkspace().Git().Head().AsWorkspace()
			for _, file := range edits {
				ws = ws.WithNewFile(file[0], file[1])
			}
			return callerStamp(t, c, ws)
		}
		return commit, stamp
	}

	t.Run("edits and commits", func(ctx context.Context, t *testctx.T) {
		commit, stamp := checkout(t, workspaceKeyTree())
		base := stamp()
		for name, change := range workspaceKeyChanges {
			require.NotEqual(t, base, stamp(change), "an edit to %s", name)
		}
		require.Equal(t, base, stamp([2]string{"README.md", "edited\n"}), "an edit outside the module")

		commit(map[string]string{"README.md": "next\n"})
		require.Equal(t, base, stamp(), "another commit that leaves the module alone")
		change := workspaceKeyChanges["a declared client"]
		commit(map[string]string{change[0]: change[1]})
		require.NotEqual(t, base, stamp(), "a commit that changes a declared client")
	})

	// The declarations are those of the workspace's selected config, here the
	// root's, whatever config lies nearer to the module.
	t.Run("a module with a dagger.toml of its own", func(ctx context.Context, t *testctx.T) {
		files := workspaceKeyTree()
		files["modules/caller/dagger.toml"] = "# a workspace of its own, for work inside it\n"
		_, stamp := checkout(t, files)

		base := stamp()
		require.Equal(t, base, stamp(), "the same workspace again")
		require.NotEqual(t, base, stamp(workspaceKeyChanges["a declared client"]), "an edit to a declared client")
	})

	t.Run("a client declared by an edit of the config", func(ctx context.Context, t *testctx.T) {
		files := workspaceKeyTree()
		declared := files["dagger.toml"]
		const clients = `clients = ["./modules/lib"]` + "\n"
		require.Contains(t, declared, clients)
		files["dagger.toml"] = strings.Replace(declared, clients, "", 1)
		_, stamp := checkout(t, files)
		config := [2]string{"dagger.toml", declared}

		base := stamp(config)
		require.Equal(t, base, stamp(config), "the same edit of the config")
		require.NotEqual(t, base, stamp(config, workspaceKeyChanges["a declared client"]), "an edit to the client it declares")
	})
}
