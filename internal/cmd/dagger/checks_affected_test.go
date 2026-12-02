package daggercmd

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dagger/dagger/core/artifact"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestAffectedFlagsExcludeEachOther(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want affectedMode
		err  string
	}{
		{args: nil, want: affectedNone},
		{args: []string{"--uncommitted"}, want: affectedUncommitted},
		{args: []string{"--since=main"}, want: affectedSince},
		{args: []string{"--changed=a", "--changed=b/c"}, want: affectedChanged},
		{args: []string{"--uncommitted", "--since=main"}, err: "none of the others can be"},
		{args: []string{"--since=main", "--changed=a"}, err: "none of the others can be"},
		{args: []string{"--uncommitted", "--changed=a"}, err: "none of the others can be"},
		{args: []string{"--uncommitted", "--since=main", "--changed=a"}, err: "none of the others can be"},
		{args: []string{"--since="}, err: "needs a Git revision"},
		{args: []string{"--changed="}, err: "needs a path"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			checksUncommitted, checksSince, checksChanged = false, "", nil
			var got affectedMode
			cmd := &cobra.Command{Use: "check", RunE: func(cmd *cobra.Command, _ []string) (err error) {
				got, err = affectedModeOf(cmd)
				return err
			}}
			registerAffectedFlags(cmd)
			cmd.SetArgs(tc.args)
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			err := cmd.Execute()
			if tc.err != "" {
				require.ErrorContains(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestModuleSourceDirs(t *testing.T) {
	source := func(kind, original, subpath string) *moduleSourceNode {
		return &moduleSourceNode{Kind: kind, OriginalSubpath: original, SourceSubpath: subpath}
	}
	app := moduleNode{
		Name:   "app",
		Source: source("DIR_SOURCE", "app", "app/src"),
		Dependencies: []moduleNode{
			{Source: source("DIR_SOURCE", "libs/util", "libs/util")},
			{Source: source("LOCAL_SOURCE", "", ""), Dependencies: []moduleNode{{Source: source("DIR_SOURCE", "libs/deep", "libs/deep/src")}}},
			{Source: source("GIT_SOURCE", "sdk/go", "sdk/go"), Dependencies: []moduleNode{{Source: source("DIR_SOURCE", "libs/under-git", "libs/under-git")}}},
			{},
		},
	}
	// The directory a module's config is in, which holds dagger.json, and the
	// one its source is in, which can be below it. A module from another
	// repository is not in the workspace, and neither are its directories.
	require.Equal(t, []string{"app", "app/src", "libs/deep", "libs/deep/src", "libs/under-git", "libs/util"}, app.sourceDirs())
}

func TestWithoutCovered(t *testing.T) {
	file := func(root string) namedPath { return namedPath{arg: root, root: root} }
	dir := func(root string) namedPath { return namedPath{arg: root, root: root, dir: true} }
	roots := func(paths []namedPath) []string {
		var out []string
		for _, p := range paths {
			out = append(out, p.path())
		}
		return out
	}
	require.Equal(t, []string{"src/"}, roots(withoutCovered([]namedPath{dir("src"), file("src/a.txt")})), "a file in a directory that is named")
	require.Equal(t, []string{"src/"}, roots(withoutCovered([]namedPath{file("src/a.txt"), dir("src")})), "whichever is named first")
	require.Equal(t, []string{"src/"}, roots(withoutCovered([]namedPath{dir("src"), dir("src")})), "a directory named twice")
	require.Equal(t, []string{"src/a.txt"}, roots(withoutCovered([]namedPath{file("src/a.txt"), file("src/a.txt")})), "a file named twice")
	require.Equal(t, []string{"src/", "srcs/a.txt"}, roots(withoutCovered([]namedPath{dir("src"), file("srcs/a.txt")})), "src does not hold srcs")
	require.Equal(t, []string{"src/a/", "src/b.txt"}, roots(withoutCovered([]namedPath{dir("src/a"), file("src/b.txt")})), "nothing holds what only one holds")
	require.Equal(t, []string{"./"}, roots(withoutCovered([]namedPath{file("README.md"), dir("."), dir("src")})), "the workspace holds everything")
}

// TestAffectedVerdictsForTheWholeWorkspace: when the change is the whole
// workspace, no side is planned (there are none), and every live check depends
// on it.
func TestAffectedVerdictsForTheWholeWorkspace(t *testing.T) {
	live := liveChecks([]artifactExecutionItem{
		{URI: "dag://?module=app&name=verify", ModuleName: "app", Path: []string{"verify"}},
		{URI: "dag://?module=docs&name=verify", ModuleName: "docs", Path: []string{"verify"}},
	})
	change := &affectedChange{
		mode:       affectedChanged,
		files:      []string{workspaceDir},
		paths:      []string{workspaceDir},
		everything: true,
	}
	verdicts, notes := affectedVerdicts(context.Background(), nil, nil, nil, change, live)
	require.Empty(t, notes)
	require.Len(t, verdicts, 2)
	for _, v := range verdicts {
		require.True(t, v.Affected)
		require.Equal(t, "depends on `./`", v.Reason)
	}
}

func TestRequireLiteralPath(t *testing.T) {
	for _, p := range []string{"src/a.txt", "src", "src/a b.txt", "src/a-b_c.tsx", "../x", "src/id)"} {
		require.NoError(t, requireLiteralPath(p, p), p)
	}
	for _, p := range []string{"src/a*.txt", "src/[id].tsx", "src/a?.txt", `src/a\b.txt`, "*", "!input.txt", "src/ a.txt ", " src"} {
		err := requireLiteralPath(p, p)
		require.Error(t, err, p)
		require.ErrorContains(t, err, "name the directory it is in instead")
	}
	// The engine reads the path from the workspace's root, so it is the path a
	// name has from there that counts, as given from a directory of the workspace.
	err := requireLiteralPath("page.tsx", "src/[id]/page.tsx")
	require.ErrorContains(t, err, "--changed page.tsx: the path src/[id]/page.tsx has '['")
	require.NoError(t, requireLiteralPath("a!b", "src/a!b"), "a ! is a pattern only at the start of the path")
	require.ErrorContains(t, requireLiteralPath("!input.txt", "!input.txt"), `starts with "!"`)
}

func TestWorkspacePath(t *testing.T) {
	got, err := workspacePath("/", "internal/fastbolt")
	require.NoError(t, err)
	require.Equal(t, "internal/fastbolt", got)

	got, err = workspacePath("/sub", "../go.mod")
	require.NoError(t, err)
	require.Equal(t, "go.mod", got, "paths are relative to the current directory")

	got, err = workspacePath("/sub/dir", "./file.txt")
	require.NoError(t, err)
	require.Equal(t, "sub/dir/file.txt", got)

	_, err = workspacePath("/", "../outside")
	require.ErrorContains(t, err, "outside the workspace")
	_, err = workspacePath("/sub", "../../outside")
	require.ErrorContains(t, err, "outside the workspace")
	_, err = workspacePath("/", "/etc/passwd")
	require.ErrorContains(t, err, "relative to the current directory")
}

func TestLocalWorkspaceRoot(t *testing.T) {
	root, ok := localWorkspaceRoot("file:///home/me/project")
	require.True(t, ok)
	require.Equal(t, "/home/me/project", root)
	// The engine writes the path of the checkout as it is on the client's host,
	// escaped: that of a Windows checkout is not a URL a parser reads.
	root, ok = localWorkspaceRoot(`file://C:%5CUsers%5Cme`)
	require.True(t, ok)
	require.Equal(t, `C:\Users\me`, root)
	root, ok = localWorkspaceRoot("file:///home/me/my%20project")
	require.True(t, ok)
	require.Equal(t, "/home/me/my project", root)
	// A path that cannot be unescaped is still a checkout, as it was written.
	root, ok = localWorkspaceRoot("file:///home/me/100%")
	require.True(t, ok)
	require.Equal(t, "/home/me/100%", root)
	_, ok = localWorkspaceRoot("file://")
	require.False(t, ok, "no directory")
	_, ok = localWorkspaceRoot("github.com/dagger/dagger@abc")
	require.False(t, ok)
	_, ok = localWorkspaceRoot("dag://opaque-123")
	require.False(t, ok)
}

func TestChangedSubmodulePaths(t *testing.T) {
	require.Empty(t, changedSubmodulePaths(""))
	require.Empty(t, changedSubmodulePaths("1 .M N... 100644 100644 100644 aaa bbb src/a.txt\x00"), "a file")
	require.Equal(t, []string{"vendor/sub"}, changedSubmodulePaths("1 .M S.M. 160000 160000 160000 aaa bbb vendor/sub\x00"), "an edited file in it")
	require.Equal(t, []string{"vendor/sub"}, changedSubmodulePaths("1 .M SC.. 160000 160000 160000 aaa bbb vendor/sub\x00"), "a commit of its own")
	require.Equal(t, []string{"vendor/sub"}, changedSubmodulePaths("1 .M S..U 160000 160000 160000 aaa bbb vendor/sub\x00"), "an untracked file in it")
	require.Equal(t, []string{"a dir/sub"},
		changedSubmodulePaths("1 .M N... 100644 100644 100644 aaa bbb src/a.txt\x001 .M S.M. 160000 160000 160000 aaa bbb a dir/sub\x00"),
		"a path with a space, after a file")
	require.Equal(t, []string{"vendor/sub"}, changedSubmodulePaths("u UU S... 160000 160000 160000 160000 aaa bbb ccc vendor/sub\x00"), "unmerged")
	// The path a file was renamed from is not an entry of its own.
	require.Empty(t, changedSubmodulePaths("2 R. N... 100644 100644 100644 aaa bbb R100 new.txt\x00old.txt\x00"))
	require.Equal(t, []string{"new"}, changedSubmodulePaths("2 R. S... 160000 160000 160000 aaa bbb R100 new\x00old\x00"))
}

func TestRejectChangedSubmodule(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	ctx := context.Background()
	commit := func(dir, file string) {
		require.NoError(t, os.WriteFile(filepath.Join(dir, file), []byte(file), 0o600))
		gitIn(t, dir, "add", file)
		gitIn(t, dir, "commit", "-q", "-m", file)
	}
	sub := t.TempDir()
	gitIn(t, sub, "init", "-q", "-b", "main")
	commit(sub, "needed.txt")
	parent := t.TempDir()
	gitIn(t, parent, "init", "-q", "-b", "main")
	commit(parent, "README.md")
	gitIn(t, parent, "-c", "protocol.file.allow=always", "submodule", "--quiet", "add", sub, "vendor/sub")
	gitIn(t, parent, "commit", "-q", "-m", "submodule")
	require.NoError(t, os.MkdirAll(filepath.Join(parent, "src"), 0o755))
	require.NoError(t, rejectChangedSubmodule(ctx, "--uncommitted", parent), "nothing changed")

	// An edit of a file of the parent is the engine's to read.
	require.NoError(t, os.WriteFile(filepath.Join(parent, "README.md"), []byte("edited"), 0o600))
	require.NoError(t, rejectChangedSubmodule(ctx, "--uncommitted", parent))

	// An edit inside the submodule is not, from the root or from a directory of it.
	require.NoError(t, os.WriteFile(filepath.Join(parent, "vendor", "sub", "needed.txt"), []byte("edited"), 0o600))
	for _, dir := range []string{parent, filepath.Join(parent, "src")} {
		err := rejectChangedSubmodule(ctx, "--since", dir)
		require.EqualError(t, err, `--since cannot read the changes of a submodule: changed submodule at "vendor/sub"; name paths with --changed`)
	}

	// A repository with no submodules is not asked twice, and a directory that is no checkout is not an error.
	plain := t.TempDir()
	gitIn(t, plain, "init", "-q", "-b", "main")
	commit(plain, "a")
	require.NoError(t, rejectChangedSubmodule(ctx, "--uncommitted", plain))
	require.NoError(t, rejectChangedSubmodule(ctx, "--uncommitted", t.TempDir()))
}

func TestGitReadError(t *testing.T) {
	for _, tc := range []struct{ message, want string }{
		{`repository does not contain ref "HEAD"`, "--uncommitted needs a commit to compare with, and this checkout has none yet"},
		{"git pack exceeds limit 4294967296", "--uncommitted cannot read the changes: they are too large (git pack exceeds limit 4294967296)"},
		{"workspace is not in a git repository", "--uncommitted needs a Git repository: workspace is not in a git repository"},
		{"something else\nwith details", "--uncommitted cannot read the changes of this checkout: something else"},
	} {
		require.EqualError(t, gitReadError("--uncommitted", errString(tc.message), false), tc.want)
	}

	// Whatever the engine says, a shallow clone is the cause that the reader can
	// act on, unless the message names another.
	require.EqualError(t,
		gitReadError("--since", errString("fetch checkout pack: error: Could not read 08c06781\nmore"), true),
		"--since cannot read the changes: this is a shallow clone; run `git fetch --unshallow`, or name paths with --changed")
	require.EqualError(t,
		gitReadError("--uncommitted", errString("workspace is not in a git repository"), true),
		"--uncommitted needs a Git repository: workspace is not in a git repository")
}

func TestIsShallowClone(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	ctx := context.Background()
	full := t.TempDir()
	gitIn(t, full, "init", "-q", "-b", "main")
	for _, file := range []string{"one", "two"} {
		require.NoError(t, os.WriteFile(filepath.Join(full, file), []byte(file), 0o600))
		gitIn(t, full, "add", file)
		gitIn(t, full, "commit", "-q", "-m", file)
	}
	require.False(t, isShallowClone(ctx, full))

	shallow := filepath.Join(t.TempDir(), "clone")
	gitIn(t, full, "clone", "-q", "--depth", "1", "file://"+full, shallow)
	require.True(t, isShallowClone(ctx, shallow))

	require.False(t, isShallowClone(ctx, t.TempDir()), "a directory that is no checkout")
}

type errString string

func (e errString) Error() string { return string(e) }

func TestAffectedListing(t *testing.T) {
	definitions := artifact.Dimensions{
		{Identifier: artifact.ModuleDimension, Kind: "MODULE", Name: "module"},
		{Identifier: "type:Check", Kind: "TYPE", Name: "check", ItemType: "Check"},
	}
	row, err := affectedListing(verdict{
		Item:   artifactExecutionItem{URI: "dag://?module=app&name=verify", Path: []string{"verify"}},
		Reason: "depends on `src/a.txt`",
	}, definitions)
	require.NoError(t, err)
	require.Equal(t, "app", row.ModuleName)
	require.Equal(t, "depends on `src/a.txt`", row.Reason)

	// The reason is a column of the table, before the link.
	var table bytes.Buffer
	require.NoError(t, writeArtifactTable(&table, []listedArtifact{row}, nil))
	lines := strings.Split(strings.TrimSpace(table.String()), "\n")
	require.Len(t, lines, 2)
	require.Regexp(t, `REASON\s+LINK$`, lines[0])
	require.Regexp(t, "depends on `src/a.txt`\\s+dag://\\?module=app&name=verify$", lines[1])

	// Listings of checks that are not listed for a change have no such column.
	row.Reason = ""
	table.Reset()
	require.NoError(t, writeArtifactTable(&table, []listedArtifact{row}, nil))
	require.NotContains(t, table.String(), "REASON")
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	return strings.TrimSpace(string(out))
}

func TestAffectedScaleOutError(t *testing.T) {
	for _, mode := range []affectedMode{affectedUncommitted, affectedSince, affectedChanged} {
		err := affectedScaleOutError(mode)
		require.ErrorContains(t, err, "--"+string(mode)+" cannot be used with scale-out")
		require.ErrorContains(t, err, "_EXPERIMENTAL_DAGGER_CHECKS_SCALE_OUT")
	}
}

func TestMergeBase(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q", "-b", "main")
	commit := func(file string) string {
		require.NoError(t, os.WriteFile(filepath.Join(dir, file), []byte(file), 0o600))
		gitIn(t, dir, "add", file)
		gitIn(t, dir, "commit", "-q", "-m", file)
		return gitIn(t, dir, "rev-parse", "HEAD")
	}
	base := commit("base")
	gitIn(t, dir, "checkout", "-q", "-b", "feature")
	commit("feature")
	gitIn(t, dir, "checkout", "-q", "main")
	commit("main-only")
	gitIn(t, dir, "checkout", "-q", "feature")

	ctx := context.Background()
	got, err := mergeBase(ctx, dir, "main")
	require.NoError(t, err)
	require.Equal(t, base, got, "the last commit the branch shares with main, not the tip of main")

	_, err = mergeBase(ctx, dir, "no-such-branch")
	require.ErrorContains(t, err, `"no-such-branch" is not a commit, branch or tag`)

	// An unrelated history has no merge base.
	gitIn(t, dir, "checkout", "-q", "--orphan", "unrelated")
	commit("unrelated")
	_, err = mergeBase(ctx, dir, "main")
	require.ErrorContains(t, err, "main and HEAD have no common ancestor")
}
