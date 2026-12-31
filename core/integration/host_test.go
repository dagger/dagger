package core

// These tests cover the Host API for reading files, directories, sockets, and
// related metadata from the machine running the Dagger client.
//
// See also:
// - local_test.go: local directory import behavior across sessions.

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/dagger/testctx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
)

type HostSuite struct{}

func TestHost(t *testing.T) {
	testctx.New(t, Middleware()...).RunTests(HostSuite{})
}

func (HostSuite) TestWorkdir(ctx context.Context, t *testctx.T) {
	t.Run("contains the workdir's content", func(ctx context.Context, t *testctx.T) {
		dir := t.TempDir()
		err := os.WriteFile(filepath.Join(dir, "foo"), []byte("bar"), 0o600)
		require.NoError(t, err)

		c := connect(ctx, t, dagger.WithWorkdir(dir))

		contents, err := core.NewQuery(c).Container().
			From(alpineImage).
			WithMountedDirectory("/host", core.NewQuery(c).Host().Directory(".")).
			WithExec([]string{"ls", "/host"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "foo\n", contents)
	})

	t.Run("does NOT re-sync on each call", func(ctx context.Context, t *testctx.T) {
		dir := t.TempDir()
		err := os.WriteFile(filepath.Join(dir, "foo"), []byte("bar"), 0o600)
		require.NoError(t, err)

		c := connect(ctx, t, dagger.WithWorkdir(dir))

		contents, err := core.NewQuery(c).Container().
			From(alpineImage).
			WithMountedDirectory("/host", core.NewQuery(c).Host().Directory(".")).
			WithExec([]string{"ls", "/host"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "foo\n", contents)

		err = os.WriteFile(filepath.Join(dir, "fizz"), []byte("buzz"), 0o600)
		require.NoError(t, err)

		contents, err = core.NewQuery(c).Container().
			From(alpineImage).
			WithMountedDirectory("/host", core.NewQuery(c).Host().Directory(".")).
			WithExec([]string{"ls", "/host"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "foo\n", contents)
	})
}

// A synced directory has the digest of the same tree made in the engine.
func (HostSuite) TestSyncedDigestMatchesEngineMade(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sub", "file"), []byte("one"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tool"), []byte("two"), 0o755))
	require.NoError(t, os.Symlink("sub/file", filepath.Join(dir, "link")))
	// whatever the umask left of the modes
	for path, mode := range map[string]os.FileMode{"sub": 0o755, "sub/file": 0o644, "tool": 0o755} {
		require.NoError(t, os.Chmod(filepath.Join(dir, path), mode))
	}

	want, err := core.NewQuery(c).Container().From(alpineImage).WithExec([]string{"sh", "-c", `
		mkdir -p /made/sub &&
		printf one >/made/sub/file && printf two >/made/tool &&
		chmod 755 /made /made/sub /made/tool && chmod 644 /made/sub/file &&
		ln -s sub/file /made/link`}).Directory("/made").Digest(ctx)
	require.NoError(t, err)
	got, err := core.NewQuery(c).Host().Directory(dir).Digest(ctx)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func (HostSuite) TestWorkdirExcludeInclude(ctx context.Context, t *testctx.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("1"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "b.txt"), []byte("2"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "c.txt.rar"), []byte("3"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "subdir"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "subdir", "sub-file"), []byte("goodbye"), 0o600))

	c := connect(ctx, t, dagger.WithWorkdir(dir))

	t.Run("exclude", func(ctx context.Context, t *testctx.T) {
		wd := core.NewQuery(c).Host().Directory(".", core.HostDirectoryOpts{
			Exclude: []string{"*.rar"},
		})

		contents, err := core.NewQuery(c).Container().
			From(alpineImage).
			WithMountedDirectory("/host", wd).
			WithExec([]string{"ls", "/host"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "a.txt\nb.txt\nsubdir\n", contents)
	})

	t.Run("exclude directory", func(ctx context.Context, t *testctx.T) {
		wd := core.NewQuery(c).Host().Directory(".", core.HostDirectoryOpts{
			Exclude: []string{"subdir"},
		})

		contents, err := core.NewQuery(c).Container().
			From(alpineImage).
			WithMountedDirectory("/host", wd).
			WithExec([]string{"ls", "/host"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "a.txt\nb.txt\nc.txt.rar\n", contents)
	})

	t.Run("include", func(ctx context.Context, t *testctx.T) {
		wd := core.NewQuery(c).Host().Directory(".", core.HostDirectoryOpts{
			Include: []string{"*.rar"},
		})

		contents, err := core.NewQuery(c).Container().
			From(alpineImage).
			WithMountedDirectory("/host", wd).
			WithExec([]string{"ls", "/host"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "c.txt.rar\n", contents)
	})

	t.Run("exclude overrides include", func(ctx context.Context, t *testctx.T) {
		wd := core.NewQuery(c).Host().Directory(".", core.HostDirectoryOpts{
			Include: []string{"*.txt"},
			Exclude: []string{"b.txt"},
		})

		contents, err := core.NewQuery(c).Container().
			From(alpineImage).
			WithMountedDirectory("/host", wd).
			WithExec([]string{"ls", "/host"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "a.txt\n", contents)
	})

	t.Run("include does not override exclude", func(ctx context.Context, t *testctx.T) {
		wd := core.NewQuery(c).Host().Directory(".", core.HostDirectoryOpts{
			Include: []string{"a.txt"},
			Exclude: []string{"*.txt"},
		})

		contents, err := core.NewQuery(c).Container().
			From(alpineImage).
			WithMountedDirectory("/host", wd).
			WithExec([]string{"ls", "/host"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "", contents)
	})
}

func (HostSuite) TestDirectoryRelative(ctx context.Context, t *testctx.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "some-file"), []byte("hello"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "some-dir"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "some-dir", "sub-file"), []byte("goodbye"), 0o600))

	c := connect(ctx, t, dagger.WithWorkdir(dir))

	t.Run(". is same as workdir", func(ctx context.Context, t *testctx.T) {
		wdID1, err := core.NewQuery(c).Host().Directory(".").ID(ctx)
		require.NoError(t, err)

		wdID2, err := core.NewQuery(c).Host().Directory(".").ID(ctx)
		require.NoError(t, err)

		require.Equal(t, wdID1, wdID2)
	})

	t.Run("./foo is relative to workdir", func(ctx context.Context, t *testctx.T) {
		contents, err := core.NewQuery(c).Host().Directory("some-dir").Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"sub-file"}, contents)
	})

	t.Run("../ allows escaping", func(ctx context.Context, t *testctx.T) {
		_, err := core.NewQuery(c).Host().Directory("../").ID(ctx)
		require.NoError(t, err)
	})
}

func (HostSuite) TestDirectoryAbsolute(ctx context.Context, t *testctx.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "some-file"), []byte("hello"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "some-dir"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "some-dir", "sub-file"), []byte("goodbye"), 0o600))

	c := connect(ctx, t, dagger.WithWorkdir(dir))

	entries, err := core.NewQuery(c).Host().Directory(filepath.Join(dir, "some-dir")).Entries(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"sub-file"}, entries)
}

func (HostSuite) TestDirectoryHome(ctx context.Context, t *testctx.T) {
	home, err := os.UserHomeDir()
	require.NoError(t, err)

	subdir := filepath.Join(".cache", "dagger-test-"+rand.Text())

	require.NoError(t, os.MkdirAll(filepath.Join(home, subdir), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(home, subdir, "some-file"), []byte("hello"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(home, subdir, "some-dir"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(home, subdir, "some-dir", "sub-file"), []byte("goodbye"), 0o600))

	c := connect(ctx, t, dagger.WithWorkdir("/tmp"))

	entries, err := core.NewQuery(c).Host().Directory(filepath.Join("~", subdir, "some-dir")).Entries(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"sub-file"}, entries)
}

func (HostSuite) TestDirectoryExcludeInclude(ctx context.Context, t *testctx.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("1"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "b.txt"), []byte("2"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "c.txt.rar"), []byte("3"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "subdir"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "subdir", "d.txt"), []byte("1"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "subdir", "e.txt"), []byte("2"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "subdir", "f.txt.rar"), []byte("3"), 0o600))

	c := connect(ctx, t)

	t.Run("exclude", func(ctx context.Context, t *testctx.T) {
		entries, err := core.NewQuery(c).Host().Directory(dir, core.HostDirectoryOpts{
			Exclude: []string{"*.rar"},
		}).Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"a.txt", "b.txt", "subdir/"}, entries)
	})

	t.Run("include", func(ctx context.Context, t *testctx.T) {
		entries, err := core.NewQuery(c).Host().Directory(dir, core.HostDirectoryOpts{
			Include: []string{"*.rar"},
		}).Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"c.txt.rar"}, entries)
	})

	t.Run("exclude overrides include", func(ctx context.Context, t *testctx.T) {
		entries, err := core.NewQuery(c).Host().Directory(dir, core.HostDirectoryOpts{
			Include: []string{"*.txt"},
			Exclude: []string{"b.txt"},
		}).Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"a.txt"}, entries)
	})

	t.Run("include does not override exclude", func(ctx context.Context, t *testctx.T) {
		entries, err := core.NewQuery(c).Host().Directory(dir, core.HostDirectoryOpts{
			Include: []string{"a.txt"},
			Exclude: []string{"*.txt"},
		}).Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{}, entries)
	})
}

// In a list that mixes "!" patterns with others, the last pattern that matches
// a path, or a directory above it, decides whether the path is selected. That
// holds both reading a host directory and filtering one in the engine.
func (HostSuite) TestDirectoryLastPatternWins(ctx context.Context, t *testctx.T) {
	dir := t.TempDir()
	all := []string{"a/f", "app/node_modules/deep/image.webp", "app/node_modules/image.webp", "app/x.webp", "x/b/f"}
	for _, name := range all {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, filepath.Dir(name)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600))
	}

	c := connect(ctx, t)
	files := func(t *testctx.T, d *core.Directory) []string {
		entries, err := d.Glob(ctx, "**/*")
		require.NoError(t, err)
		return slices.DeleteFunc(entries, func(e string) bool { return strings.HasSuffix(e, "/") })
	}
	// Read unfiltered first, so each filtered read below finds every file in
	// the engine's mirror of the directory.
	unfiltered := core.NewQuery(c).Host().Directory(dir)
	require.ElementsMatch(t, all, files(t, unfiltered))

	for _, tc := range []struct {
		name             string
		include, exclude []string
		want             []string
	}{
		{
			name:    "a later exclude takes back re-included files",
			exclude: []string{"**", "!**/*.webp", "**/node_modules"},
			want:    []string{"app/x.webp"},
		},
		{
			name:    "a later exclude takes them back with a re-include after it",
			exclude: []string{"**", "!**/*.webp", "**/node_modules", "!**/*.png"},
			want:    []string{"app/x.webp"},
		},
		{
			name:    "re-including a directory brings back what an exclude took from it",
			exclude: []string{"a/**", "!a"},
			want:    all,
		},
		{
			name:    "a later negation takes back included files",
			include: []string{"a/**", "!a"},
		},
		{
			name:    "a later include brings back negated files",
			include: []string{"**", "!**/*.webp", "**/node_modules"},
			want:    []string{"a/f", "app/node_modules/deep/image.webp", "app/node_modules/image.webp", "x/b/f"},
		},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			read := core.NewQuery(c).Host().Directory(dir, core.HostDirectoryOpts{Include: tc.include, Exclude: tc.exclude})
			assert.ElementsMatch(t, tc.want, files(t, read), "Host.directory")
			filtered := unfiltered.Filter(core.DirectoryFilterOpts{Include: tc.include, Exclude: tc.exclude})
			assert.ElementsMatch(t, tc.want, files(t, filtered), "Directory.filter")
		})
	}
}

// A host directory read with more include patterns than an HTTP/2 server
// accepts as header values by default (500 since Go 1.27), and long enough
// to span several frames, reads every file it names.
func (HostSuite) TestDirectoryManyPatterns(ctx context.Context, t *testctx.T) {
	dir := t.TempDir()
	const n = 600
	include := make([]string, 0, n)
	for i := range n {
		name := fmt.Sprintf("%s-%03d.txt", strings.Repeat("x", 64), i)
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("1"), 0o600))
		include = append(include, name)
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "other.txt"), []byte("2"), 0o600))

	c := connect(ctx, t)

	entries, err := core.NewQuery(c).Host().Directory(dir, core.HostDirectoryOpts{
		Include: include,
	}).Entries(ctx)
	require.NoError(t, err)
	require.Len(t, entries, n)
	require.NotContains(t, entries, "other.txt")
}

func (HostSuite) TestDirectoryGitIgnore(ctx context.Context, t *testctx.T) {
	dir := t.TempDir()
	gitignore := strings.Join([]string{
		"**.txt",
		".git/",
		"!subdir/e.txt",
		"*.md",
		"internal/foo/",
	}, "\n")

	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".git"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(gitignore), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "b.md"), []byte("2"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "c.txt.rar"), []byte("3"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "subdir"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "subdir", "b.md"), []byte("1"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "subdir", "e.txt"), []byte("2"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "subdir", "g.txt"), []byte("6"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "subdir", "h.yaml"), []byte("6"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "subdir2"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "subdir2", ".gitignore"), []byte(`*.yaml
.gitignore
`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "subdir2", "foo.go"), []byte("1"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "subdir2", "bar.txt"), []byte("1"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "subdir2", "baz.md"), []byte("1"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "subdir2", "bool.yaml"), []byte("1"), 0o600))

	c := connect(ctx, t)

	t.Run("no git ignore by default", func(ctx context.Context, t *testctx.T) {
		entries, err := core.NewQuery(c).Host().Directory(dir).Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{".git/", ".gitignore", "b.md", "c.txt.rar", "subdir/", "subdir2/"}, entries)

		subDirEntries, err := core.NewQuery(c).Host().Directory(filepath.Join(dir, "subdir")).Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"b.md", "e.txt", "g.txt", "h.yaml"}, subDirEntries)

		subDir2Entries, err := core.NewQuery(c).Host().Directory(filepath.Join(dir, "subdir2")).Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{".gitignore", "bar.txt", "baz.md", "bool.yaml", "foo.go"}, subDir2Entries)
	})

	t.Run("apply git ignore", func(ctx context.Context, t *testctx.T) {
		hostDir := core.NewQuery(c).Host().Directory(dir, core.HostDirectoryOpts{Gitignore: true})

		rootHostDir, err := hostDir.Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{".gitignore", "c.txt.rar", "subdir/", "subdir2/"}, rootHostDir)

		subDirEntries, err := hostDir.Directory("subdir").Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"e.txt", "h.yaml"}, subDirEntries)

		subDir2Entries, err := hostDir.Directory("subdir2").Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"foo.go"}, subDir2Entries)
	})

	t.Run("correctly apply parent .gitignore when children path is given", func(ctx context.Context, t *testctx.T) {
		subDirEntries, err := core.NewQuery(c).Host().Directory(filepath.Join(dir, "subdir"), core.HostDirectoryOpts{Gitignore: true}).Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"e.txt", "h.yaml"}, subDirEntries)
	})

	t.Run("don't apply .gitignore if no .git found", func(ctx context.Context, t *testctx.T) {
		dir := t.TempDir()

		require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(`**/**`), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "bar.txt"), []byte("1"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "foo.go"), []byte("1"), 0o600))

		entries, err := core.NewQuery(c).Host().Directory(dir, core.HostDirectoryOpts{Gitignore: true}).Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{".gitignore", "bar.txt", "foo.go"}, entries)
	})

	t.Run("don't load files ignored by .gitignore", func(ctx context.Context, t *testctx.T) {
		hostDir := t.TempDir()

		require.NoError(t, os.MkdirAll(filepath.Join(hostDir, ".git"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(hostDir, ".gitignore"), []byte("bar/\nbaz.txt\n"), 0o600))
		require.NoError(t, os.MkdirAll(filepath.Join(hostDir, "foo/"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(hostDir, "foo/foo.txt"), []byte("1"), 0o600))
		require.NoError(t, os.MkdirAll(filepath.Join(hostDir, "bar/"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(hostDir, "bar/bar.txt"), []byte("1"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(hostDir, "baz.txt"), []byte("1"), 0o600))

		// sanity check!
		rootEntries, err := core.NewQuery(c).Host().Directory(hostDir, core.HostDirectoryOpts{Gitignore: true}).Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{".git/", ".gitignore", "foo/"}, rootEntries)

		fooEntries, err := core.NewQuery(c).Host().Directory(filepath.Join(hostDir, "foo/"), core.HostDirectoryOpts{Gitignore: true}).Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"foo.txt"}, fooEntries)

		barEntries, err := core.NewQuery(c).Host().Directory(filepath.Join(hostDir, "bar/"), core.HostDirectoryOpts{Gitignore: true}).Entries(ctx)
		require.Error(t, err, fmt.Errorf("expected error, got: %#v (root entries: %#v)", barEntries, rootEntries))
		requireErrOut(t, err, "bar: no such file or directory")
	})

	t.Run("correctly handle excluded gitignore", func(ctx context.Context, t *testctx.T) {
		hostDir := core.NewQuery(c).Host().Directory(dir, core.HostDirectoryOpts{
			Gitignore: true,
			Exclude:   []string{".gitignore"},
		})

		rootHostDir, err := hostDir.Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"c.txt.rar", "subdir/", "subdir2/"}, rootHostDir)

		subDirEntries, err := hostDir.Directory("subdir").Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"e.txt", "h.yaml"}, subDirEntries)

		subDir2Entries, err := hostDir.Directory("subdir2").Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"foo.go"}, subDir2Entries)
	})

	t.Run("use gitignores after no git ignores", func(ctx context.Context, t *testctx.T) {
		// tests a weird edge case, where we populate the local dir, but then
		// copy doesn't actually respect gitignores

		dir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".git"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("a.txt\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("1"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "b.txt"), []byte("2"), 0o600))

		entries, err := core.NewQuery(c).Host().Directory(dir).Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{".git/", ".gitignore", "a.txt", "b.txt"}, entries)

		entries, err = core.NewQuery(c).Host().Directory(dir, core.HostDirectoryOpts{Gitignore: true}).Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{".git/", ".gitignore", "b.txt"}, entries)
	})
}

func (HostSuite) TestDirectoryCacheBehavior(ctx context.Context, t *testctx.T) {
	baseDir := t.TempDir()
	c := connect(ctx, t)

	tests := []struct {
		name            string
		opts            core.HostDirectoryOpts
		expectedEntries []string
		expectedContent string
	}{
		{
			name:            "default aka cache",
			opts:            core.HostDirectoryOpts{},
			expectedEntries: []string{"file1.txt"},
			expectedContent: "1",
		},
		{
			name:            "explicit cache",
			opts:            core.HostDirectoryOpts{NoCache: false},
			expectedEntries: []string{"file1.txt"},
			expectedContent: "1",
		},
		{
			name:            "explicit no cache",
			opts:            core.HostDirectoryOpts{NoCache: true},
			expectedEntries: []string{"file1.txt", "file2.txt"},
			expectedContent: "12",
		},
	}

	for _, test := range tests {
		setup := func() (string, *core.Directory) {
			dir := filepath.Join(baseDir, rand.Text())
			require.NoError(t, os.MkdirAll(dir, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "file1.txt"), []byte("1"), 0o600))

			directory := core.NewQuery(c).Host().Directory(dir, test.opts)
			return dir, directory
		}

		t.Run(test.name, func(ctx context.Context, t *testctx.T) {
			dir, directory := setup()
			entries, err := directory.Entries(ctx)
			require.NoError(t, err)
			require.Equal(t, []string{"file1.txt"}, entries)

			require.NoError(t, os.WriteFile(filepath.Join(dir, "file2.txt"), []byte("1"), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "file1.txt"), []byte("12"), 0o600))

			entries, err = directory.Entries(ctx)
			require.NoError(t, err)
			require.Equal(t, test.expectedEntries, entries)

			contents, err := directory.File("file1.txt").Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, test.expectedContent, contents)
		})

		t.Run(test.name+" fresh query", func(ctx context.Context, t *testctx.T) {
			dir, directory := setup()
			entries, err := directory.Entries(ctx)
			require.NoError(t, err)
			require.Equal(t, []string{"file1.txt"}, entries)

			require.NoError(t, os.WriteFile(filepath.Join(dir, "file2.txt"), []byte("1"), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "file1.txt"), []byte("12"), 0o600))

			directory = core.NewQuery(c).Host().Directory(dir, test.opts)
			entries, err = directory.Entries(ctx)
			require.NoError(t, err)
			require.Equal(t, test.expectedEntries, entries)

			contents, err := directory.File("file1.txt").Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, test.expectedContent, contents)
		})

		t.Run(test.name+" explicit sync always caches", func(ctx context.Context, t *testctx.T) {
			dir, directory := setup()
			directory, err := directory.Sync(ctx)
			require.NoError(t, err)

			entries, err := directory.Entries(ctx)
			require.NoError(t, err)
			require.Equal(t, []string{"file1.txt"}, entries)

			require.NoError(t, os.WriteFile(filepath.Join(dir, "file2.txt"), []byte("1"), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "file1.txt"), []byte("12"), 0o600))

			entries, err = directory.Entries(ctx)
			require.NoError(t, err)
			// note the expectation here doesn't vary with test.expected
			require.Equal(t, []string{"file1.txt"}, entries)

			contents, err := directory.File("file1.txt").Contents(ctx)
			require.NoError(t, err)
			// note the expectation here doesn't vary with test.expected
			require.Equal(t, "1", contents)
		})
	}
}

func findupTestDir(t *testctx.T) string {
	dir := t.TempDir()

	// /
	// ├── target.txt
	// ├── root.txt
	// └── a/
	//     ├── target.txt
	//     ├── somedir/
	//     │   └── hi.txt
	//     └── b/
	//         ├── other.txt
	//         └── c/
	//             └── leaf.txt
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "a", "b", "c"), 0o755))

	require.NoError(t, os.WriteFile(filepath.Join(dir, "target.txt"), []byte("target.txt"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "root.txt"), []byte("this is root.txt"), 0o600))

	require.NoError(t, os.MkdirAll(filepath.Join(dir, "a", "somedir"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a", "somedir", "hi.txt"), []byte("this is a/somedir/hi.txt"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a", "target.txt"), []byte("this is a/target.txt"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a", "b", "other.txt"), []byte("this is a/b/other.txt"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a", "b", "c", "leaf.txt"), []byte("leaf"), 0o600))

	return dir
}

func (HostSuite) TestFindUp(ctx context.Context, t *testctx.T) {
	dir := findupTestDir(t)
	c := connect(ctx, t, dagger.WithWorkdir(filepath.Join(dir, "a", "b")))

	t.Run("find file in current directory", func(ctx context.Context, t *testctx.T) {
		found, err := core.NewQuery(c).Host().FindUp(ctx, "other.txt")
		require.NoError(t, err)
		require.Equal(t, "other.txt", found)
		content, err := core.NewQuery(c).Host().File(found).Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "this is a/b/other.txt", content)
	})

	t.Run("find file in parent directory", func(ctx context.Context, t *testctx.T) {
		found, err := core.NewQuery(c).Host().FindUp(ctx, "target.txt")
		require.NoError(t, err)
		require.Equal(t, "../target.txt", found)
		content, err := core.NewQuery(c).Host().File(found).Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "this is a/target.txt", content)
	})

	t.Run("find file in root", func(ctx context.Context, t *testctx.T) {
		found, err := core.NewQuery(c).Host().FindUp(ctx, "root.txt")
		require.NoError(t, err)
		require.Equal(t, "../../root.txt", found)
		content, err := core.NewQuery(c).Host().File(found).Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "this is root.txt", content)
	})

	t.Run("find directory in parent directory", func(ctx context.Context, t *testctx.T) {
		found, err := core.NewQuery(c).Host().FindUp(ctx, "somedir")
		require.NoError(t, err)
		require.Equal(t, "../somedir", found)
		entries, err := core.NewQuery(c).Host().Directory(found).Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"hi.txt"}, entries)
	})

	t.Run("DO NOT find file in child directory", func(ctx context.Context, t *testctx.T) {
		found, err := core.NewQuery(c).Host().FindUp(ctx, "leaf.txt")
		require.NoError(t, err)
		require.Equal(t, "", found)
	})

	t.Run("DO NOT find non-existent file", func(ctx context.Context, t *testctx.T) {
		found, err := core.NewQuery(c).Host().FindUp(ctx, "nonexistent.txt")
		require.NoError(t, err)
		require.Equal(t, "", found)
	})
}

func (HostSuite) TestFile(ctx context.Context, t *testctx.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("1"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "subdir"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "subdir", "d.txt"), []byte("hello world"), 0o600))

	c := connect(ctx, t)

	t.Run("get simple file", func(ctx context.Context, t *testctx.T) {
		content, err := core.NewQuery(c).Host().File(filepath.Join(dir, "a.txt")).Contents(ctx)

		require.NoError(t, err)
		require.Equal(t, "1", content)
	})

	t.Run("get nested file", func(ctx context.Context, t *testctx.T) {
		content, err := core.NewQuery(c).Host().File(filepath.Join(dir, "subdir", "d.txt")).Contents(ctx)

		require.NoError(t, err)
		require.Equal(t, "hello world", content)
	})
}

func (HostSuite) TestFileCacheBehavior(ctx context.Context, t *testctx.T) {
	dir := t.TempDir()
	c := connect(ctx, t)

	tests := []struct {
		name     string
		opts     []core.HostFileOpts
		expected string
	}{
		{
			name:     "default aka cache",
			opts:     []core.HostFileOpts{},
			expected: "1",
		},
		{
			name:     "explicit cache",
			opts:     []core.HostFileOpts{{NoCache: false}},
			expected: "1",
		},
		{
			name:     "explicit no cache",
			opts:     []core.HostFileOpts{{NoCache: true}},
			expected: "12",
		},
	}

	for _, test := range tests {
		setup := func() (string, *core.File) {
			bPath := filepath.Join(dir, rand.Text())
			require.NoError(t, os.WriteFile(bPath, []byte("1"), 0o600))

			file := core.NewQuery(c).Host().File(bPath, test.opts...)
			return bPath, file
		}

		t.Run(test.name, func(ctx context.Context, t *testctx.T) {
			bPath, file := setup()
			content, err := file.Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, "1", content)

			require.NoError(t, os.WriteFile(bPath, []byte("12"), 0o600))

			content, err = file.Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, test.expected, content)
		})

		t.Run(test.name+" fresh query", func(ctx context.Context, t *testctx.T) {
			bPath, file := setup()
			content, err := file.Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, "1", content)

			require.NoError(t, os.WriteFile(bPath, []byte("12"), 0o600))

			file = core.NewQuery(c).Host().File(bPath, test.opts...)
			content, err = file.Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, test.expected, content)
		})

		t.Run(test.name+" explicit sync always caches", func(ctx context.Context, t *testctx.T) {
			bPath, file := setup()
			file, err := file.Sync(ctx)
			require.NoError(t, err)

			content, err := file.Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, "1", content)

			require.NoError(t, os.WriteFile(bPath, []byte("12"), 0o600))

			content, err = file.Contents(ctx)
			require.NoError(t, err)
			// note the expectation here doesn't vary with test.expected
			require.Equal(t, "1", content)
		})
	}
}
