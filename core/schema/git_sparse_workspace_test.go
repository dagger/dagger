package schema

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/util/gitutil"
)

// planTestRepo commits files and symlinks to a repository of its own, and
// returns the Git CLI that reads it and the commit.
func planTestRepo(t *testing.T, files, links map[string]string) (*gitutil.GitCLI, string) {
	t.Helper()
	root := t.TempDir()
	work := filepath.Join(root, "work")
	require.NoError(t, os.Mkdir(work, 0o755))
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = work
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "HOME="+root,
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_AUTHOR_DATE=2026-01-01T00:00:00Z",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com", "GIT_COMMITTER_DATE=2026-01-01T00:00:00Z")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, out)
		return strings.TrimSpace(string(out))
	}
	run("init", "-q", "-b", "main")
	for p, body := range files {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(work, p)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(work, p), []byte(body), 0o644))
	}
	for p, target := range links {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(work, p)), 0o755))
		require.NoError(t, os.Symlink(target, filepath.Join(work, p)))
	}
	run("add", "-A")
	run("commit", "-q", "-m", "tree")
	return gitutil.NewEngineGitCLI(gitutil.WithGitDir(filepath.Join(work, ".git"))), run("rev-parse", "HEAD")
}

// planTestLoader answers the plan's loads from the contents it holds, as the
// reads by object ID do, and records the list of each load. A read of a file
// that its own load didn't ask for fails, so a plan that reads what it didn't
// load doesn't pass as one that skips it.
type planTestLoader struct {
	contents map[string]string

	loads int
	lists [][]string
	reads []string
}

func (l *planTestLoader) load(_ context.Context, list []string) (core.GitFileReader, error) {
	l.loads++
	l.lists = append(l.lists, list)
	loaded := map[string]bool{}
	for _, entry := range list {
		fields := strings.SplitN(entry, " ", 3)
		loaded[fields[2]] = true
	}
	return func(_ context.Context, p string) ([]byte, error) {
		l.reads = append(l.reads, p)
		if !loaded[p] {
			return nil, fmt.Errorf("read %q: its load didn't ask for it", p)
		}
		return []byte(l.contents[p]), nil
	}, nil
}

// A workspace with a native module and a module whose entrypoint is a Dang
// source plans its files with one load of file contents: the config files and
// every dang.toml go together. The walk reads the two modules' dang.toml files,
// through the two reads that load what they find, and they hold different
// contents, so a read that loaded its own would be a load of its own.
func TestPlanGitWorkspaceFilesFetchesEveryDangConfigWithTheConfigFiles(t *testing.T) {
	t.Parallel()
	const (
		nativeDang = "native/dang.toml"
		entryDang  = "entry/entrypoint/dang.toml"
	)
	contents := map[string]string{
		"dagger.toml":                "[modules.native]\nsource = \"./native\"\n\n[modules.entry]\nsource = \"./entry\"\n",
		"native/dagger-module.toml":  "name = \"native\"\n",
		nativeDang:                   "dang = \"2.5\"\n\n[imports.Dagger]\ndagger = \"v1.0.0-beta.32\"\n",
		"entry/dagger-module.toml":   "name = \"entry\"\n\n[entrypoint]\nkind = \"dang\"\nsource = \"./entrypoint\"\n",
		entryDang:                    "dang = \"2.1\"\n\n[imports.Dagger]\ndagger = \"v1.0.0-beta.32\"\n",
		"entry/entrypoint/main.dang": "pub hello: String! { \"hello\" }\n",
		"unrelated/file.txt":         "not a config\n",
	}
	require.NotEqual(t, contents[nativeDang], contents[entryDang], "the two dang.toml files must be different blobs")
	git, sha := planTestRepo(t, contents, nil)
	loader := &planTestLoader{contents: contents}
	files, err := core.LoadGitTreeFiles(t.Context(), git, sha, loader.load)
	require.NoError(t, err)

	planned, err := planGitWorkspaceFiles(t.Context(), files, ".")
	require.NoError(t, err)

	// The walk visited both modules and read both dang.toml files.
	require.Contains(t, planned, "native/dagger-module.toml")
	require.Contains(t, planned, "entry/dagger-module.toml")
	require.Contains(t, loader.reads, nativeDang)
	require.Contains(t, loader.reads, entryDang)

	// One load, which asks for the config files and both dang.toml files.
	require.Len(t, loader.lists, 1, "loads of file contents: %v", loader.lists)
	var asked []string
	for _, entry := range loader.lists[0] {
		asked = append(asked, strings.SplitN(entry, " ", 3)[2])
	}
	for _, p := range []string{"dagger.toml", "native/dagger-module.toml", "entry/dagger-module.toml", nativeDang, entryDang} {
		require.Contains(t, asked, p, "the load does not ask for %s", p)
	}
	require.NotContains(t, asked, "unrelated/file.txt")
}
