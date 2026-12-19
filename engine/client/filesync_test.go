package client

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/internal/buildkit/session/filesync"
	fstypes "github.com/dagger/dagger/internal/fsutil/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

func TestGlobHostPathCancellation(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "match.txt"), []byte("x"), 0o600))

	opts := engine.LocalImportOpts{Path: root, GlobPattern: "**"}
	ctx := metadata.NewIncomingContext(context.Background(), opts.ToGRPCMD())
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	stream := &canceledDiffCopyStream{ctx: ctx}

	err := (FilesyncSource{}).DiffCopy(stream)
	require.ErrorIs(t, err, context.Canceled)
}

func TestGlobHostPathWildcardDirThenTrailingGlob(t *testing.T) {
	root := t.TempDir()
	for _, path := range []string{"a/b/keep.txt", "a/b/c/deep.txt", "a/top.txt"} {
		path = filepath.Join(root, filepath.FromSlash(path))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, nil, 0o600))
	}

	for _, test := range []struct {
		pattern string
		want    []string
	}{
		{pattern: "a/*/**", want: []string{"a/b/c/", "a/b/c/deep.txt", "a/b/keep.txt"}},
		{pattern: "a/*/*", want: []string{"a/b/c/", "a/b/keep.txt"}},
		{pattern: "a/b/**", want: []string{"a/b/c/", "a/b/c/deep.txt", "a/b/keep.txt"}},
	} {
		t.Run(test.pattern, func(t *testing.T) {
			matches, err := globHostPath(context.Background(), root, test.pattern)
			require.NoError(t, err)
			require.ElementsMatch(t, test.want, matches)
		})
	}
}

type canceledDiffCopyStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *canceledDiffCopyStream) Context() context.Context     { return s.ctx }
func (*canceledDiffCopyStream) Send(*fstypes.Packet) error     { return nil }
func (*canceledDiffCopyStream) Recv() (*fstypes.Packet, error) { return nil, io.EOF }
func (*canceledDiffCopyStream) SendMsg(any) error              { return nil }

var _ filesync.FileSync_DiffCopyServer = (*canceledDiffCopyStream)(nil)

// TestSearchHostPathNestedGitRepo covers the tree that host-side search walks:
// a nested git repository (a subdirectory with its own .git) must not become a
// hole in the search results, and a glob that happens to match nothing must
// come back empty rather than blowing up the whole search.
func TestSearchHostPathNestedGitRepo(t *testing.T) {
	if _, err := exec.LookPath("rg"); err != nil {
		t.Skip("ripgrep not installed; host search falls back to grep")
	}

	root := t.TempDir()

	// outer repo
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".git"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".gitignore"), []byte("ignored.txt\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "outer.txt"), []byte("needle\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "ignored.txt"), []byte("needle\n"), 0o600))

	// nested repo: a subdirectory that is itself a git repository
	nested := filepath.Join(root, "nested")
	require.NoError(t, os.MkdirAll(filepath.Join(nested, ".git"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(nested, "inner.txt"), []byte("needle\n"), 0o600))

	paths := func(t *testing.T, results []engine.LocalSearchResult) []string {
		t.Helper()
		var out []string
		for _, r := range results {
			out = append(out, r.FilePath)
		}
		return out
	}

	t.Run("nested repo files are searched", func(t *testing.T) {
		results, err := searchHostPath(context.Background(), root, &engine.LocalSearchOpts{
			Pattern: "needle",
		})
		require.NoError(t, err)
		require.Contains(t, paths(t, results), "nested/inner.txt")
	})

	t.Run("nested repo files are searched when honoring ignores", func(t *testing.T) {
		results, err := searchHostPath(context.Background(), root, &engine.LocalSearchOpts{
			Pattern:     "needle",
			SkipIgnored: true,
		})
		require.NoError(t, err)
		found := paths(t, results)
		require.Contains(t, found, "nested/inner.txt")
		require.Contains(t, found, "outer.txt")
		// the outer repo's own .gitignore is still honored
		require.NotContains(t, found, "ignored.txt")
	})

	t.Run("glob scoped to a nested repo file", func(t *testing.T) {
		results, err := searchHostPath(context.Background(), root, &engine.LocalSearchOpts{
			Pattern:     "needle",
			SkipIgnored: true,
			Globs:       []string{"nested/inner.txt"},
		})
		require.NoError(t, err)
		require.Equal(t, []string{"nested/inner.txt"}, paths(t, results))
	})

	t.Run("glob matching nothing is empty, not an error", func(t *testing.T) {
		// ripgrep exits 2 with "No files were searched" here. That must not
		// fail the search: results from other trees (workspace overlays) get
		// merged with these, and may contain the file being looked for.
		results, err := searchHostPath(context.Background(), root, &engine.LocalSearchOpts{
			Pattern: "needle",
			Globs:   []string{"nested/does-not-exist.txt"},
		})
		require.NoError(t, err)
		require.Empty(t, results)
	})

	t.Run("a path rooted at the search root", func(t *testing.T) {
		// Workspace searches pass "/" for the workspace root; on Windows it was
		// refused as escaping the root.
		results, err := searchHostPath(context.Background(), root, &engine.LocalSearchOpts{
			Pattern: "needle",
			Paths:   []string{"/"},
		})
		require.NoError(t, err)
		// ripgrep prints paths under its "." operand as ./outer.txt.
		var found []string
		for _, p := range paths(t, results) {
			found = append(found, path.Clean(p))
		}
		require.Contains(t, found, "outer.txt")
		require.Contains(t, found, "nested/inner.txt")

		results, err = searchHostPath(context.Background(), root, &engine.LocalSearchOpts{
			Pattern: "needle",
			Paths:   []string{"/nested"},
		})
		require.NoError(t, err)
		require.Equal(t, []string{"nested/inner.txt"}, paths(t, results))
	})
}

// TestLocalSearchPath pins how a search path maps to a path under the search
// root on every OS: slash-separated, rooted at the search root, and never
// outside it.
func TestLocalSearchPath(t *testing.T) {
	for p, want := range map[string]string{
		"/":                         ".",
		".":                         ".",
		"/src":                      "src",
		"src":                       "src",
		"/testdata/project-nested/": filepath.Join("testdata", "project-nested"),
		"/a/./b/../c":               filepath.Join("a", "c"),
	} {
		got, err := localSearchPath(p)
		require.NoError(t, err, p)
		require.Equal(t, want, got, p)
	}
	for _, p := range []string{"../x", "/../x", "a/../../x", "//server/share"} {
		_, err := localSearchPath(p)
		require.ErrorContains(t, err, "path cannot escape search root", p)
	}
	if runtime.GOOS == "windows" {
		for _, p := range []string{`C:\Windows`, `\\server\share`} {
			_, err := localSearchPath(p)
			require.ErrorContains(t, err, "path cannot escape search root", p)
		}
	}
}

// TestSearchWithRipgrepNoFilesSearched pins the fix for the case above without
// needing a real ripgrep: a stub that reproduces ripgrep's exit-2
// "No files were searched" diagnostic must be reported as an empty result,
// while any other stderr is still a real error.
func TestSearchWithRipgrepNoFilesSearched(t *testing.T) {
	stubRg := func(t *testing.T, script string) string {
		t.Helper()
		dir := t.TempDir()
		path := filepath.Join(dir, "rg")
		require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o755))
		return path
	}

	t.Run("no files searched is empty", func(t *testing.T) {
		rg := stubRg(t, `echo "rg: No files were searched, which means ripgrep probably applied a filter you didn't expect." >&2
exit 2
`)
		results, err := searchWithRipgrep(context.Background(), t.TempDir(), rg, &engine.LocalSearchOpts{
			Pattern: "needle",
			Globs:   []string{"nope"},
		})
		require.NoError(t, err)
		require.Empty(t, results)
	})

	t.Run("other failures still error", func(t *testing.T) {
		rg := stubRg(t, `echo "rg: something actually went wrong" >&2
exit 2
`)
		_, err := searchWithRipgrep(context.Background(), t.TempDir(), rg, &engine.LocalSearchOpts{
			Pattern: "needle",
		})
		require.ErrorContains(t, err, "something actually went wrong")
	})
}

// TestSearchWithRipgrepBudget pins the host search's budgets: a search
// matching without end (here a stub printing matches forever, like "." over a
// huge tree) fails with a budget error once it matched too much, and one with
// a limit returns that many results; either way ripgrep is stopped, or the
// search would never return.
func TestSearchWithRipgrepBudget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stub is a shell script")
	}
	dir := t.TempDir()
	rg := filepath.Join(dir, "rg")
	require.NoError(t, os.WriteFile(rg, []byte(`#!/bin/sh
while :; do
  printf '%s\n' '{"type":"match","data":{"path":{"text":"a.txt"},"lines":{"text":"abc\n"},"line_number":1,"absolute_offset":0,"submatches":[{"match":{"text":"a"},"start":0,"end":1}]}}'
done
`), 0o755))

	t.Run("no limit", func(t *testing.T) {
		_, err := searchWithRipgrep(context.Background(), t.TempDir(), rg, &engine.LocalSearchOpts{Pattern: "."})
		require.ErrorContains(t, err, "search matched more than 2000 lines")
	})

	t.Run("limit", func(t *testing.T) {
		limit := 5
		results, err := searchWithRipgrep(context.Background(), t.TempDir(), rg, &engine.LocalSearchOpts{Pattern: ".", Limit: &limit})
		require.NoError(t, err)
		require.Len(t, results, 5)
	})
}

func TestParseGrepOutput(t *testing.T) {
	long := strings.Repeat("x", 20<<10)
	out := "./a.txt:1:hello\nb.txt:2:" + long + "\nnot a match line\n"
	results, limitReached, err := parseGrepOutput(strings.NewReader(out), false, searchParseOptions(&engine.LocalSearchOpts{}))
	require.NoError(t, err)
	require.False(t, limitReached)
	require.Len(t, results, 2)
	require.Equal(t, engine.LocalSearchResult{FilePath: "a.txt", LineNumber: 1, MatchedLines: "hello\n"}, results[0])
	require.Equal(t, "b.txt", results[1].FilePath)
	require.Equal(t, long[:8<<10]+fmt.Sprintf("[... omitted %d bytes of long line]\n", len(long)-8<<10), results[1].MatchedLines)

	limits := searchParseOptions(&engine.LocalSearchOpts{})
	limits.Limits.MaxResults = 1
	_, _, err = parseGrepOutput(strings.NewReader(out), false, limits)
	require.ErrorContains(t, err, "search matched more than 1 lines")

	_, _, err = parseGrepOutput(strings.NewReader("a\nb\n"), true, limits)
	require.ErrorContains(t, err, "search matched more than 1 files")
}

// TestSearchHostPathWithGrep covers host search on a host without ripgrep. A
// search path is a file name, even when it starts with "-", and the search
// does not follow a symlink out of the search root.
func TestSearchHostPathWithGrep(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the grep fallback is for Unix hosts")
	}
	grep, err := exec.LookPath("grep")
	if err != nil {
		t.Skip("grep not installed")
	}
	// A PATH with grep and no rg.
	bin := t.TempDir()
	require.NoError(t, os.Symlink(grep, filepath.Join(bin, "grep")))
	t.Setenv("PATH", bin)

	outside := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("needle outside\n"), 0o600))

	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, "-R"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "-R", "inside.txt"), []byte("needle inside\n"), 0o600))
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "link")))

	for _, tc := range []struct {
		name  string
		paths []string
	}{
		{"whole root", nil},
		{"path that looks like an option", []string{"-R"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			results, err := searchHostPath(context.Background(), root, &engine.LocalSearchOpts{
				Pattern: "needle",
				Paths:   tc.paths,
			})
			require.NoError(t, err)
			var files []string
			for _, r := range results {
				files = append(files, r.FilePath)
			}
			require.Equal(t, []string{"-R/inside.txt"}, files)
		})
	}
}

// fileSendStream feeds a file stream export its chunks.
type fileSendStream struct {
	grpc.ServerStream
	ctx    context.Context
	chunks [][]byte
}

func (s *fileSendStream) Context() context.Context { return s.ctx }
func (s *fileSendStream) SendMsg(any) error        { return nil }
func (s *fileSendStream) RecvMsg(m any) error {
	if len(s.chunks) == 0 {
		return io.EOF
	}
	m.(*filesync.BytesMessage).Data = s.chunks[0]
	s.chunks = s.chunks[1:]
	return nil
}
func (s *fileSendStream) Send(*filesync.BytesMessage) error { return nil }
func (s *fileSendStream) Recv() (*filesync.BytesMessage, error) {
	msg := &filesync.BytesMessage{}
	if err := s.RecvMsg(msg); err != nil {
		return nil, err
	}
	return msg, nil
}

func exportFileStream(t *testing.T, opts engine.LocalExportOpts, chunks ...string) {
	t.Helper()
	fs, err := NewFilesyncer()
	require.NoError(t, err)
	stream := &fileSendStream{ctx: metadata.NewIncomingContext(t.Context(), opts.ToGRPCMD())}
	for _, c := range chunks {
		stream.chunks = append(stream.chunks, []byte(c))
	}
	require.NoError(t, fs.AsTarget().DiffCopy(stream))
}

// A file stream export with ReplaceAtomically renames a complete file into
// place: a reader holding the old file keeps reading it whole, and no
// temporary file is left behind. Without it the file is rewritten in place.
func TestFileStreamExportReplacesAtomically(t *testing.T) {
	t.Parallel()
	// On Windows a file held open cannot be renamed over (the export then
	// fails and leaves it untouched), and modes are not Unix permissions, so
	// no reader holds it open there and only the contents are checked.
	unix := runtime.GOOS != "windows"
	dir := t.TempDir()
	dest := filepath.Join(dir, "credentials.json")
	require.NoError(t, os.WriteFile(dest, []byte(`{"old":"token"}`), 0o600))
	var held *os.File
	if unix {
		var err error
		held, err = os.Open(dest)
		require.NoError(t, err)
		defer held.Close()
	}

	exportFileStream(t, engine.LocalExportOpts{Path: dest, IsFileStream: true, FileMode: 0o600, ReplaceAtomically: true},
		`{"new":`, `"token"}`)
	got, err := os.ReadFile(dest)
	require.NoError(t, err)
	require.Equal(t, `{"new":"token"}`, string(got))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1, "no temporary file left behind")
	if !unix {
		return
	}
	old, err := io.ReadAll(held)
	require.NoError(t, err)
	require.Equal(t, `{"old":"token"}`, string(old), "the old file was replaced, not rewritten")
	info, err := os.Stat(dest)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	inPlace, err := os.Open(dest)
	require.NoError(t, err)
	defer inPlace.Close()
	exportFileStream(t, engine.LocalExportOpts{Path: dest, IsFileStream: true, FileMode: 0o600}, `{"third":1}`)
	rewritten, err := io.ReadAll(inPlace)
	require.NoError(t, err)
	require.Equal(t, `{"third":1}`, string(rewritten), "an ordinary export rewrites the file in place")
}

// FindUp answers in one call what the engine used to ask with a stat per name
// and directory level: the nearest directory holding each name, from the start
// directory up to the root, with names found nowhere left out.
func TestFilesyncSourceFindUp(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	mod := filepath.Join(repo, "mod")
	start := filepath.Join(mod, "a", "b")
	require.NoError(t, os.MkdirAll(start, 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(repo, ".git"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "dagger.json"), []byte("{}"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(mod, "dagger.json"), []byte("{}"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".env"), []byte("A=1"), 0o644))

	resp, err := FilesyncSource{}.FindUp(context.Background(), &filesync.FindUpRequest{
		Start: start,
		Names: []string{".git", "dagger.json", ".env", "missing-everywhere"},
	})
	require.NoError(t, err)
	require.Equal(t, filepath.ToSlash(start), resp.Start)
	require.Equal(t, map[string]string{
		".git":        filepath.ToSlash(repo),
		"dagger.json": filepath.ToSlash(mod),
		".env":        filepath.ToSlash(root),
	}, resp.Found)
}

// A local import's stats carry what the engine's Linux mirror can hold. A
// symlink there is always 0777, so the bits a host such as macOS records for
// a link are not sent. A file's and a directory's bits are, less the group and
// other write bits (see TestNormalizeLocalImportStatUmaskWriteBits).
func TestNormalizeLocalImportStatSymlinkPermissions(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		mode os.FileMode
		want os.FileMode
	}{
		{"symlink created under umask 022 on macOS", os.ModeSymlink | 0o755, os.ModeSymlink | 0o777},
		{"symlink created under umask 077 on macOS", os.ModeSymlink | 0o700, os.ModeSymlink | 0o777},
		{"symlink on Linux", os.ModeSymlink | 0o777, os.ModeSymlink | 0o777},
		{"file", 0o640, 0o640},
		{"directory", os.ModeDir | 0o750, os.ModeDir | 0o750},
	} {
		st := &fstypes.Stat{Mode: uint32(tc.mode)}
		normalizeLocalImportStat(st)
		require.Equal(t, tc.want, os.FileMode(st.Mode), tc.name)
	}
}

// Group and other write bits come from the umask a tree was created under, so
// they are not sent: a checkout under umask 002 sends what one under 022 does.
// The other bits, the executable ones included, are sent.
func TestNormalizeLocalImportStatUmaskWriteBits(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		mode os.FileMode
		want os.FileMode
	}{
		{"file checked out under umask 022", 0o644, 0o644},
		{"file checked out under umask 002", 0o664, 0o644},
		{"file created under umask 000", 0o666, 0o644},
		{"executable checked out under umask 002", 0o775, 0o755},
		{"file without group or other bits", 0o600, 0o600},
		{"directory created under umask 022", os.ModeDir | 0o755, os.ModeDir | 0o755},
		{"directory created under umask 002", os.ModeDir | 0o775, os.ModeDir | 0o755},
		{"directory created under umask 000", os.ModeDir | 0o777, os.ModeDir | 0o755},
		{"symlink", os.ModeSymlink | 0o777, os.ModeSymlink | 0o777},
	} {
		st := &fstypes.Stat{Mode: uint32(tc.mode)}
		normalizeLocalImportStat(st)
		require.Equal(t, tc.want, os.FileMode(st.Mode), tc.name)
	}
}
