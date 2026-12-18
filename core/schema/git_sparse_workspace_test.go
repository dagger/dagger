package schema

import (
	"context"
	"fmt"
	"maps"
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
// reads by object ID do, records the list of each load, and fails the loads and
// reads a test names. A read of a file that its own load didn't ask for fails,
// so a plan that reads what it didn't load doesn't pass as one that skips it.
type planTestLoader struct {
	contents map[string]string
	failLoad func(n int) bool
	failRead func(p string) bool

	loads int
	lists [][]string
	reads []string
}

func (l *planTestLoader) load(_ context.Context, list []string) (core.GitFileReader, error) {
	l.loads++
	l.lists = append(l.lists, list)
	if l.failLoad != nil && l.failLoad(l.loads) {
		return nil, fmt.Errorf("load %d: the session was removed", l.loads)
	}
	loaded := map[string]bool{}
	for _, entry := range list {
		fields := strings.SplitN(entry, " ", 3)
		loaded[fields[2]] = true
	}
	return func(_ context.Context, p string) ([]byte, error) {
		l.reads = append(l.reads, p)
		if l.failRead != nil && l.failRead(p) {
			return nil, fmt.Errorf("read %q: the session was removed", p)
		}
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

// planTestFiles is a workspace whose config includes another and declares two
// modules, one with a legacy config and one with an entrypoint that has its
// own dang.toml, so the plan makes a read of each kind of file it follows.
func planTestFiles() map[string]string {
	return map[string]string{
		"dagger.toml":                  "[[include]]\nsource = \"inc/shared.toml\"\n\n[modules.app]\nsource = \".dagger\"\n\n[modules.mod]\nsource = \"mod\"\n",
		"inc/shared.toml":              "# an included config\n",
		"mod/dagger.json":              `{"name": "mod"}`,
		"mod/main.go":                  "package main\n",
		".dagger/dagger-module.toml":   "name = \"app\"\n\n[entrypoint]\nkind = \"dang\"\nsource = \"./entrypoint\"\n",
		".dagger/entrypoint/dang.toml": "dang = \"2.1\"\n\n[imports.Dagger]\ndagger = \"v1.0.0-beta.27\"\n",
		".dagger/entrypoint/main.dang": "# the entrypoint\n",
	}
}

// A failure to load or read a file of the tree fails the plan. A plan that goes
// on without the file is kept as the plan of its commit for every session, and
// the build of a session that was removed, which fails when it next reaches for
// the session, would otherwise end as a plan that left out what it couldn't
// read, and not as the failure its waiting sessions take over.
func TestPlanGitWorkspaceFilesFailsWhenAFileCantBeLoaded(t *testing.T) {
	t.Parallel()
	git, sha := planTestRepo(t, planTestFiles(), nil)
	for _, tc := range []struct {
		name     string
		failLoad func(int) bool
		failRead string
	}{
		{name: "a load after the configs fails", failLoad: func(n int) bool { return n == 2 }},
		{name: "the read of the workspace config fails", failRead: "dagger.toml"},
		{name: "the read of a module's config fails", failRead: "mod/dagger.json"},
		{name: "the read of an entrypoint's dang.toml fails", failRead: ".dagger/entrypoint/dang.toml"},
		{name: "the read of an included config fails", failRead: "inc/shared.toml"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			loader := &planTestLoader{contents: planTestFiles(), failLoad: tc.failLoad}
			if tc.failRead != "" {
				loader.failRead = func(p string) bool { return p == tc.failRead }
			}
			files, err := core.LoadGitTreeFiles(t.Context(), git, sha, loader.load)
			require.NoError(t, err)
			planned, err := planGitWorkspaceFiles(t.Context(), files, ".")
			require.Error(t, err)
			require.Nil(t, planned, "a plan that failed lists nothing")
			require.True(t, isGitPlanLoadError(err), "%v", err)
			if tc.failRead != "" {
				require.Contains(t, loader.reads, tc.failRead, "the plan reached the read that fails")
			} else {
				require.GreaterOrEqual(t, loader.loads, 2, "the plan reached the load that fails")
			}
		})
	}
}

// What the plan skips is a path the tree has no contents for, and a config it
// can't parse: the rest of its files are still planned.
func TestPlanGitWorkspaceFilesSkipsWhatHasNoContents(t *testing.T) {
	t.Parallel()
	without := func(p string) map[string]string {
		files := planTestFiles()
		delete(files, p)
		return files
	}
	badInclude := planTestFiles()
	badInclude["inc/shared.toml"] = "[[[ not toml"
	for _, tc := range []struct {
		name         string
		files, links map[string]string
		planned      []string
		notPlanned   []string
	}{
		{
			name:    "every file loads",
			files:   planTestFiles(),
			planned: []string{"dagger.toml", "inc/shared.toml", "mod/dagger.json", ".dagger/dagger-module.toml"},
		},
		{
			name:       "an included config that is a symlink",
			files:      without("inc/shared.toml"),
			links:      map[string]string{"inc/shared.toml": "../mod/dagger.json"},
			planned:    []string{"dagger.toml", "mod/dagger.json", ".dagger/dagger-module.toml"},
			notPlanned: []string{"inc/shared.toml"},
		},
		{
			name:       "an included config the tree doesn't have",
			files:      without("inc/shared.toml"),
			planned:    []string{"dagger.toml", "mod/dagger.json", ".dagger/dagger-module.toml"},
			notPlanned: []string{"inc/shared.toml"},
		},
		{
			name:    "an included config that doesn't parse",
			files:   badInclude,
			planned: []string{"dagger.toml", "inc/shared.toml", "mod/dagger.json", ".dagger/dagger-module.toml"},
		},
		{
			name:    "a module's config that is a symlink",
			files:   without("mod/dagger.json"),
			links:   map[string]string{"mod/dagger.json": "main.go"},
			planned: []string{"dagger.toml", "inc/shared.toml", ".dagger/dagger-module.toml"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			git, sha := planTestRepo(t, tc.files, tc.links)
			loader := &planTestLoader{contents: maps.Clone(tc.files)}
			files, err := core.LoadGitTreeFiles(t.Context(), git, sha, loader.load)
			require.NoError(t, err)
			planned, err := planGitWorkspaceFiles(t.Context(), files, ".")
			require.NoError(t, err)
			for _, p := range tc.planned {
				require.Contains(t, planned, p)
			}
			for _, p := range tc.notPlanned {
				require.NotContains(t, planned, p)
			}
		})
	}
}
