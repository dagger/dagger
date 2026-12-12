package core

// These tests cover the GraphQL Directory object: creating, reading, filtering,
// mounting, exporting, and comparing directory contents.
//
// See also:
// - file_test.go: core File object behavior.
// - ownership_test.go: file and directory ownership propagation.

import (
	"context"
	"crypto/rand"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dagger/dagger/engine/engineutil"
	"github.com/stretchr/testify/require"

	"dagger.io/dagger"
	sdkcore "dagger.io/dagger/core"
	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/internal/testutil"
	"github.com/dagger/testctx"
)

type DirectorySuite struct{}

func TestDirectory(t *testing.T) {
	testctx.New(t, Middleware()...).RunTests(DirectorySuite{})
}

// File.sync with keyByContent keys a file by its content whatever made it, so
// what consumes it is cached across recipes that produce the same file. Without
// the option, a file from an unevaluated directory keeps its recipe as its key.
func (DirectorySuite) TestSyncKeyByContent(ctx context.Context, t *testctx.T) {
	seed := rand.Text()
	// A filtered copy of a command's output. salt changes its recipe and
	// nothing it holds.
	dir := func(c *dagger.Client, salt string) *sdkcore.Directory {
		return sdkcore.NewQuery(c).Container().From(alpineImage).
			WithEnvVariable("SALT", salt).
			WithExec([]string{"sh", "-c", "mkdir /out && echo " + seed + " > /out/a && echo " + salt + " > /out/salt"}).
			Directory("/out").
			Filter(sdkcore.DirectoryFilterOpts{Include: []string{"a"}})
	}
	// Mounts the directory and runs a command, whose output is random, so an
	// equal output is a cache hit.
	consume := func(ctx context.Context, t *testctx.T, c *dagger.Client, dir *sdkcore.Directory) string {
		out, err := sdkcore.NewQuery(c).Container().From(alpineImage).
			WithMountedDirectory("/mnt/dir", dir).
			WithExec([]string{"sh", "-c", "cat /mnt/dir/a; head -c 16 /dev/urandom | od -An -tx1"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Contains(t, out, seed)
		return out
	}

	c := connect(ctx, t)
	one, err := dir(c, "one").Sync(ctx, sdkcore.DirectorySyncOpts{KeyByContent: true})
	require.NoError(t, err)
	two, err := dir(c, "two").Sync(ctx, sdkcore.DirectorySyncOpts{KeyByContent: true})
	require.NoError(t, err)
	require.Equal(t, consume(ctx, t, c, one), consume(ctx, t, c, two))
	// Without the key, the same files from another recipe miss.
	three, err := dir(c, "three").Sync(ctx)
	require.NoError(t, err)
	require.NotEqual(t, consume(ctx, t, c, one), consume(ctx, t, c, three))

	// Two copies of content-keyed directories are keyed by their arguments,
	// so the same files copied with other arguments get the key as well.
	t.Run("a directory keyed by how it was copied", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		src := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(src, "a"), []byte(seed+" copied"), 0o600))
		host := sdkcore.NewQuery(c).Host()
		copied := func(include string) *sdkcore.Directory {
			dir, err := host.Directory(t.TempDir()).
				WithDirectory("/", host.Directory(src), sdkcore.DirectoryWithDirectoryOpts{Include: []string{include}}).
				Sync(ctx, sdkcore.DirectorySyncOpts{KeyByContent: true})
			require.NoError(t, err)
			return dir
		}
		require.Equal(t, consume(ctx, t, c, copied("a")), consume(ctx, t, c, copied("*")))
	})

	// A copy that applies .gitignore rules reads those above the directory it
	// copies, so those tell two selected directories apart.
	t.Run("rules above a selected directory", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		copied := func(ignored string) []string {
			dir, err := sdkcore.NewQuery(c).Container().From(alpineImage).
				WithExec([]string{"sh", "-c", "mkdir -p /out/src && echo " + seed + " > /out/src/a && echo b > /out/src/b && echo " + ignored + " > /out/.gitignore"}).
				Directory("/out/src").
				Sync(ctx, sdkcore.DirectorySyncOpts{KeyByContent: true})
			require.NoError(t, err)
			entries, err := sdkcore.NewQuery(c).Directory().
				WithDirectory("/", dir, sdkcore.DirectoryWithDirectoryOpts{Gitignore: true}).
				Entries(ctx)
			require.NoError(t, err)
			return entries
		}
		require.Equal(t, []string{"b"}, copied("a"))
		require.Equal(t, []string{"a"}, copied("b"))
	})

	// A directory selected from a content-keyed one is keyed by the rules above
	// it, so a sync never keys another directory without those as one of them.
	t.Run("a selection without rules above it", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		exec := func(script string) *sdkcore.Container {
			return sdkcore.NewQuery(c).Container().From(alpineImage).
				WithExec([]string{"sh", "-c", "mkdir -p /out/src && echo " + seed + " selected > /out/src/a && echo b > /out/src/b" + script})
		}
		copied := func(dir *sdkcore.Directory) []string {
			entries, err := sdkcore.NewQuery(c).Directory().
				WithDirectory("/", dir, sdkcore.DirectoryWithDirectoryOpts{Gitignore: true}).
				Entries(ctx)
			require.NoError(t, err)
			return entries
		}
		ruled, err := exec(" && echo a > /out/.gitignore").Directory("/out").
			Sync(ctx, sdkcore.DirectorySyncOpts{KeyByContent: true})
		require.NoError(t, err)
		require.Equal(t, []string{"b"}, copied(ruled.Directory("src")))

		// The same files at the same path, with no rules above them.
		free, err := exec("").Directory("/out/src").
			Sync(ctx, sdkcore.DirectorySyncOpts{KeyByContent: true})
		require.NoError(t, err)
		require.Equal(t, []string{"a", "b"}, copied(free))
	})
}

// A directory selected from a content-keyed one is keyed by the .gitignore
// files above it as well as its own files, because a copy that applies
// .gitignore rules reads them. So when two parents differ only in a rule above
// the same selection, the copies of the two selections are two results, as they
// are of directories that are not keyed by content.
func (DirectorySuite) TestSelectionKeyedByRulesAbove(ctx context.Context, t *testctx.T) {
	seed := rand.Text()
	// selectionCopy copies the parent's selection with the .gitignore rules
	// applied, and copied is what it holds.
	selectionCopy := func(ctx context.Context, c *dagger.Client, parent *sdkcore.Directory, selected string) ([]string, error) {
		return sdkcore.NewQuery(c).Directory().
			WithDirectory("/", parent.Directory(selected), sdkcore.DirectoryWithDirectoryOpts{Gitignore: true}).
			Entries(ctx)
	}
	copied := func(ctx context.Context, t *testctx.T, c *dagger.Client, parent *sdkcore.Directory, selected string) []string {
		entries, err := selectionCopy(ctx, c, parent, selected)
		require.NoError(t, err)
		return entries
	}
	// host is a host directory holding the files, at the paths they name.
	host := func(t *testctx.T, c *dagger.Client, files map[string]string) *sdkcore.Directory {
		root := t.TempDir()
		for name, content := range files {
			require.NoError(t, os.MkdirAll(filepath.Join(root, filepath.Dir(name)), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(content), 0o600))
		}
		return sdkcore.NewQuery(c).Host().Directory(root)
	}

	t.Run("host directories", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		parent := func(ignored string) *sdkcore.Directory {
			return host(t, c, map[string]string{"src/a": seed, "src/b": seed, ".gitignore": ignored + "\n"})
		}
		require.Equal(t, []string{"b"}, copied(ctx, t, c, parent("a"), "src"))
		require.Equal(t, []string{"a"}, copied(ctx, t, c, parent("b"), "src"))
	})

	t.Run("synced directories", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		parent := func(ignored string) *sdkcore.Directory {
			dir, err := sdkcore.NewQuery(c).Container().From(alpineImage).
				WithExec([]string{"sh", "-c", "mkdir -p /out/src && echo " + seed + " > /out/src/a && echo " + seed + " > /out/src/b && echo " + ignored + " > /out/.gitignore"}).
				Directory("/out").
				Sync(ctx, sdkcore.DirectorySyncOpts{KeyByContent: true})
			require.NoError(t, err)
			return dir
		}
		require.Equal(t, []string{"b"}, copied(ctx, t, c, parent("a"), "src"))
		require.Equal(t, []string{"a"}, copied(ctx, t, c, parent("b"), "src"))
	})

	// Where one rule file ends and the next begins is part of what the copy
	// reads. A NUL byte in a file must not make two sets of files look alike.
	t.Run("rule files that run together", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		// Both parents hold the same bytes in .gitignore files, once as one file
		// whose line has NUL bytes in it, and once as two. Only the second has a
		// rule that matches b.
		one := host(t, c, map[string]string{"p/src/a": seed, "p/src/b": seed, "p/.gitignore": "#x\n\x00/\x00b\n"})
		two := host(t, c, map[string]string{"p/src/a": seed, "p/src/b": seed, "p/.gitignore": "#x\n", ".gitignore": "b\n"})
		require.Equal(t, []string{"a", "b"}, copied(ctx, t, c, one, "p/src"))
		require.Equal(t, []string{"a"}, copied(ctx, t, c, two, "p/src"))
	})

	// The copy walks up from where the selection really is, so rules above the
	// directory a link leads to count, though the selection's path doesn't name
	// that directory.
	t.Run("a link on the way to the selection", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		parent := func(ignored string) *sdkcore.Directory {
			root := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(root, "real", "inner", "src"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(root, "real", "inner", "src", "a"), []byte(seed), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(root, "real", "inner", "src", "b"), []byte(seed), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(root, "real", ".gitignore"), []byte(ignored+"\n"), 0o600))
			require.NoError(t, os.Symlink("real/inner", filepath.Join(root, "alias")))
			return sdkcore.NewQuery(c).Host().Directory(root)
		}
		require.Equal(t, []string{"b"}, copied(ctx, t, c, parent("a"), "alias/src"))
		require.Equal(t, []string{"a"}, copied(ctx, t, c, parent("b"), "alias/src"))
	})

	// A rule matches an entry by its path from the file that has the rule, so
	// where a link leads decides what a rule above the link matches. The two
	// parents hold the same files and the same rule file at the root, and differ
	// only in where alias leads. The directories the links lead to, selected by
	// their own paths, show what the selections through alias must hold.
	t.Run("a rule above that matches the path a link leads to", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		parent := func(leadsTo string) *sdkcore.Directory {
			root := t.TempDir()
			for _, dir := range []string{"one", "two"} {
				for _, name := range []string{"a", "b"} {
					require.NoError(t, os.MkdirAll(filepath.Join(root, "real", dir, "src"), 0o755))
					require.NoError(t, os.WriteFile(filepath.Join(root, "real", dir, "src", name), []byte(seed), 0o600))
				}
			}
			require.NoError(t, os.WriteFile(filepath.Join(root, ".gitignore"), []byte("real/one/src/a\n"), 0o600))
			require.NoError(t, os.Symlink(filepath.Join("real", leadsTo), filepath.Join(root, "alias")))
			return sdkcore.NewQuery(c).Host().Directory(root)
		}
		one, two := parent("one"), parent("two")
		require.Equal(t, []string{"b"}, copied(ctx, t, c, one, "real/one/src"))
		require.Equal(t, []string{"a", "b"}, copied(ctx, t, c, two, "real/two/src"))
		require.Equal(t, []string{"b"}, copied(ctx, t, c, one, "alias/src"))
		require.Equal(t, []string{"a", "b"}, copied(ctx, t, c, two, "alias/src"))
	})

	// Reading a FIFO blocks for good, so a rule file that is one must not be read
	// when a selection asks for no rules.
	t.Run("a rule file that is a FIFO", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		parent, err := sdkcore.NewQuery(c).Container().From(alpineImage).
			WithExec([]string{"sh", "-c", "mkdir -p /out/src && echo " + seed + " > /out/src/a && mkfifo /out/.gitignore"}).
			Directory("/out").
			Sync(ctx, sdkcore.DirectorySyncOpts{KeyByContent: true})
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		entries, err := parent.Directory("src").Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"a"}, entries)
	})

	// A rule file the copy can't read makes that copy fail. It must not make a
	// selection fail, which asks for no rules.
	t.Run("a rule file that is a directory", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		parent := host(t, c, map[string]string{"src/a": seed, "src/b": seed, ".gitignore/rules": "a\n"})
		entries, err := parent.Directory("src").Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"a", "b"}, entries)
		_, err = selectionCopy(ctx, c, parent, "src")
		require.ErrorContains(t, err, "is a directory")
	})
}

// Directory.filter of a directory keyed by its content keys its result by the
// files it selects without copying them, and by what the copy would be keyed
// by when it is made: the digest of the files the copy holds. So the filtered
// directory is one with the same files copied into an empty directory by any
// other filter, and not one with a directory that selects other files, or the
// same files with another mode, link target or empty directory. A command is
// given a random output to tell the directories apart: it is cached by the
// directory it mounts, so an equal output is a mount of one directory.
func (DirectorySuite) TestFilterKeyedByTheFilesItSelects(ctx context.Context, t *testctx.T) {
	seed := rand.Text()
	write := func(t *testctx.T, root, name, content string, mode os.FileMode) {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(content), mode))
		require.NoError(t, os.Chmod(filepath.Join(root, name), mode))
	}
	tree := func(t *testctx.T, change func(root string)) string {
		root := t.TempDir()
		write(t, root, "a.go", seed+" a", 0o644)
		write(t, root, "a_test.go", seed+" a test", 0o644)
		write(t, root, "README.md", seed+" readme", 0o644)
		write(t, root, "run.sh", seed+" run", 0o755)
		write(t, root, "pkg/x/x.go", seed+" x", 0o644)
		write(t, root, "pkg/x/x_test.go", seed+" x test", 0o644)
		require.NoError(t, os.MkdirAll(filepath.Join(root, "pkg/empty"), 0o755))
		require.NoError(t, os.Symlink("pkg/x/x.go", filepath.Join(root, "link")))
		if change != nil {
			change(root)
		}
		return root
	}
	consume := func(ctx context.Context, t *testctx.T, c *dagger.Client, dir *sdkcore.Directory) string {
		out, err := sdkcore.NewQuery(c).Container().From(alpineImage).
			WithMountedDirectory("/mnt/dir", dir).
			WithExec([]string{"sh", "-c", "cd /mnt/dir && find . | sort; head -c 16 /dev/urandom | od -An -tx1"}).
			Stdout(ctx)
		require.NoError(t, err)
		return out
	}
	// copied is what Directory.filter stands for: the files copied into an
	// empty directory, which is keyed by its files once it is synced so.
	copied := func(ctx context.Context, t *testctx.T, c *dagger.Client, src string, opts sdkcore.DirectoryFilterOpts) *sdkcore.Directory {
		dir, err := sdkcore.NewQuery(c).Directory().
			WithDirectory("/", sdkcore.NewQuery(c).Host().Directory(src), sdkcore.DirectoryWithDirectoryOpts{Include: opts.Include, Exclude: opts.Exclude}).
			Sync(ctx, sdkcore.DirectorySyncOpts{KeyByContent: true})
		require.NoError(t, err)
		return dir
	}
	filtered := func(c *dagger.Client, src string, opts sdkcore.DirectoryFilterOpts) *sdkcore.Directory {
		return sdkcore.NewQuery(c).Host().Directory(src).Filter(opts)
	}

	t.Run("equal selections are one directory, and other selections are not", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		src := tree(t, nil)
		// Filters with the same label select the same files.
		outputs := map[string]string{}
		for _, tc := range []struct {
			label string
			opts  sdkcore.DirectoryFilterOpts
		}{
			{"all", sdkcore.DirectoryFilterOpts{}},
			{"top go", sdkcore.DirectoryFilterOpts{Include: []string{"*.go"}}},
			{"top go", sdkcore.DirectoryFilterOpts{Include: []string{"a.go", "a_test.go"}}},
			{"a.go", sdkcore.DirectoryFilterOpts{Include: []string{"*.go"}, Exclude: []string{"*_test.go"}}},
			{"a.go", sdkcore.DirectoryFilterOpts{Include: []string{"a.go"}}},
			{"pkg", sdkcore.DirectoryFilterOpts{Include: []string{"pkg"}}},
			{"pkg", sdkcore.DirectoryFilterOpts{Exclude: []string{"*.go", "README.md", "run.sh", "link"}}},
			{"x without tests", sdkcore.DirectoryFilterOpts{Include: []string{"pkg/x/*.go"}, Exclude: []string{"**/*_test.go"}}},
			{"an empty directory", sdkcore.DirectoryFilterOpts{Include: []string{"pkg/empty"}}},
			{"a link", sdkcore.DirectoryFilterOpts{Include: []string{"link"}}},
			{"a script", sdkcore.DirectoryFilterOpts{Include: []string{"run.sh"}}},
			{"nothing", sdkcore.DirectoryFilterOpts{Include: []string{"missing"}}},
		} {
			name := fmt.Sprintf("%s: include %v exclude %v", tc.label, tc.opts.Include, tc.opts.Exclude)
			// The filter is the copy of the same files into an empty directory.
			out := consume(ctx, t, c, filtered(c, src, tc.opts))
			require.Equal(t, consume(ctx, t, c, copied(ctx, t, c, src, tc.opts)), out, name)
			// And it is the directory of every filter that selects the same
			// files, and not of one that selects others.
			for label, other := range outputs {
				require.Equal(t, label == tc.label, other == out, "%s and %s", label, name)
			}
			if prev, ok := outputs[tc.label]; ok {
				require.Equal(t, prev, out, name)
			}
			outputs[tc.label] = out
		}
	})

	t.Run("a change of what is selected changes the directory", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		opts := sdkcore.DirectoryFilterOpts{Include: []string{"pkg/**", "link", "run.sh"}, Exclude: []string{"**/*_test.go"}}
		base := consume(ctx, t, c, filtered(c, tree(t, nil), opts))
		for _, tc := range []struct {
			name     string
			change   func(root string)
			selected bool
		}{
			{"content of a selected file", func(root string) { write(t, root, "pkg/x/x.go", seed+" changed", 0o644) }, true},
			{"mode of a selected file", func(root string) { require.NoError(t, os.Chmod(filepath.Join(root, "run.sh"), 0o700)) }, true},
			{"mode of a directory above a selected file", func(root string) { require.NoError(t, os.Chmod(filepath.Join(root, "pkg/x"), 0o700)) }, true},
			{"an empty directory added", func(root string) { require.NoError(t, os.Mkdir(filepath.Join(root, "pkg/x/new"), 0o755)) }, true},
			{"target of a selected link", func(root string) {
				require.NoError(t, os.Remove(filepath.Join(root, "link")))
				require.NoError(t, os.Symlink("pkg/empty", filepath.Join(root, "link")))
			}, true},
			{"content of an excluded file", func(root string) { write(t, root, "pkg/x/x_test.go", seed+" changed", 0o644) }, false},
			{"content of a file outside the include", func(root string) { write(t, root, "README.md", seed+" changed", 0o644) }, false},
			{"a file added outside the include", func(root string) { write(t, root, "extra.txt", seed, 0o644) }, false},
		} {
			got := consume(ctx, t, c, filtered(c, tree(t, tc.change), opts))
			if tc.selected {
				require.NotEqual(t, base, got, tc.name)
			} else {
				require.Equal(t, base, got, tc.name)
			}
		}
	})

	t.Run("a directory selected from below the root", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		src := tree(t, nil)
		opts := sdkcore.DirectoryFilterOpts{Include: []string{"x/*.go", "empty"}}
		below := sdkcore.NewQuery(c).Host().Directory(src).Directory("pkg")
		viaCopy, err := sdkcore.NewQuery(c).Directory().
			WithDirectory("/", below, sdkcore.DirectoryWithDirectoryOpts{Include: opts.Include, Exclude: opts.Exclude}).
			Sync(ctx, sdkcore.DirectorySyncOpts{KeyByContent: true})
		require.NoError(t, err)
		require.Equal(t, consume(ctx, t, c, viaCopy), consume(ctx, t, c, below.Filter(opts)))
	})
}

// A filter keyed by the files it selects makes no copy of them until they are
// read. The copy is a result of the engine's cache with a snapshot of its own,
// which has no storage record before it is made. An engine of the test's own
// shows only its results.
func (DirectorySuite) TestFilterMakesItsCopyWhenRead(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	engineSvc, endpoint, err := startTunnelURL(ctx, sdkcore.NewQuery(c), devEngineContainerAsService(devEngineContainer(c)), 0, "tcp")
	require.NoError(t, err)
	t.Cleanup(func() { _ = engineSvc.Stop(ctx) })
	ec, err := dagger.Connect(ctx, dagger.WithRunnerHost(endpoint), dagger.WithLogOutput(testutil.ClientLogOutput(t)))
	require.NoError(t, err)
	t.Cleanup(func() { ec.Close() })

	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a"), []byte(rand.Text()), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(src, "b"), []byte(rand.Text()), 0o600))

	// copies is how many copies of directories have a snapshot: the results of
	// withDirectory that have a storage record, which the cache lists in
	// recordTypes. The disk a snapshot uses is no measure of it, as it depends on
	// the filesystem: the entry of a copy showed none on XFS.
	copies := func() int {
		res, err := testutil.QueryWithClient[struct {
			Engine struct {
				LocalCache struct {
					EntrySet struct {
						Entries []struct {
							Description string
							RecordTypes []string
						}
					}
				}
			}
		}](ec, t, `{ engine { localCache { entrySet { entries { description recordTypes } } } } }`, nil)
		require.NoError(t, err)
		n := 0
		for _, entry := range res.Engine.LocalCache.EntrySet.Entries {
			if entry.Description == "withDirectory" && len(entry.RecordTypes) > 0 {
				n++
			}
		}
		return n
	}
	host := sdkcore.NewQuery(ec).Host().Directory(src)

	// A filter that applies .gitignore rules reads files, so the filter makes
	// its copy: the measure sees a copy that is made.
	eager := host.Filter(sdkcore.DirectoryFilterOpts{Include: []string{"a"}, Gitignore: true})
	_, err = eager.ID(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, copies(), "a filter with .gitignore rules did not make its copy")

	lazy := host.Filter(sdkcore.DirectoryFilterOpts{Include: []string{"b"}})
	_, err = lazy.ID(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, copies(), "the filter made its copy before its files were read")

	entries, err := lazy.Entries(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"b"}, entries)
	require.Equal(t, 2, copies(), "the copy was not made when its files were read")

	// The digest of a directory keyed by its files is the key it already has,
	// so reading it makes no copy, and it is what the digest of the copy is.
	// The engine's entries are read three times here and no more: a version of
	// this test that read them after every digest ran its engine out of memory.
	tree := t.TempDir()
	write := func(name, content string, mode os.FileMode) {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(tree, name)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(tree, name), []byte(content), mode))
		require.NoError(t, os.Chmod(filepath.Join(tree, name), mode))
	}
	seed := rand.Text()
	write("a.go", seed+" a", 0o644)
	write("a_test.go", seed+" a test", 0o644)
	write("run.sh", seed+" run", 0o755)
	write("pkg/x/x.go", seed+" x", 0o644)
	require.NoError(t, os.MkdirAll(filepath.Join(tree, "pkg/empty"), 0o755))
	require.NoError(t, os.Symlink("pkg/x/x.go", filepath.Join(tree, "link")))
	root := sdkcore.NewQuery(ec).Host().Directory(tree)

	filters := []struct {
		name string
		opts sdkcore.DirectoryFilterOpts
	}{
		{"everything", sdkcore.DirectoryFilterOpts{}},
		{"go files", sdkcore.DirectoryFilterOpts{Include: []string{"*.go"}}},
		{"go files without tests", sdkcore.DirectoryFilterOpts{Include: []string{"*.go"}, Exclude: []string{"*_test.go"}}},
		{"a tree", sdkcore.DirectoryFilterOpts{Include: []string{"pkg"}}},
		{"an empty directory", sdkcore.DirectoryFilterOpts{Include: []string{"pkg/empty"}}},
		{"a link", sdkcore.DirectoryFilterOpts{Include: []string{"link"}}},
		{"a script", sdkcore.DirectoryFilterOpts{Include: []string{"run.sh"}}},
		{"nothing", sdkcore.DirectoryFilterOpts{Include: []string{"missing"}}},
	}
	lazies := make([]*sdkcore.Directory, len(filters))
	digests := make([]string, len(filters))
	for i, tc := range filters {
		lazies[i] = root.Filter(tc.opts)
		digests[i], err = lazies[i].Digest(ctx)
		require.NoError(t, err, tc.name)
	}
	require.Equal(t, 2, copies(), "the digest of a filter made its copy")

	// The same files copied into an empty directory by another call, which has
	// no digest of its own recorded, so its digest is that of its snapshot.
	for i, tc := range filters {
		want, err := sdkcore.NewQuery(ec).Directory().WithDirectory("/", lazies[i]).Digest(ctx)
		require.NoError(t, err, tc.name)
		require.Equal(t, want, digests[i], tc.name)
	}
	copied := copies()
	require.Greater(t, copied, 2, "the digests of the copies did not evaluate them")

	// A directory keyed by the copy that made it has no digest of its tree
	// recorded, so its digest is that of its snapshot, which is evaluated.
	other := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(other, "c"), []byte(rand.Text()), 0o600))
	merged := host.WithDirectory("/more", sdkcore.NewQuery(ec).Host().Directory(other))
	_, err = merged.ID(ctx)
	require.NoError(t, err)
	mergedDigest, err := merged.Digest(ctx)
	require.NoError(t, err)
	require.Regexp(t, `^sha256:[0-9a-f]{64}$`, mergedDigest)
	require.Greater(t, copies(), copied, "the digest of the merged directory did not evaluate it")
}

// A hard link in a directory imported with .gitignore rules is a file with the
// content of the file it links to, whichever of the two the import copies. When
// the sync does not find the link's source, it gives the link a digest of its
// attributes alone, so two checkouts' links with the same attributes have one
// digest. A filter keyed by the files it selects must still give the bytes of
// its own import's link.
func (DirectorySuite) TestFilterOfAHardLink(ctx context.Context, t *testctx.T) {
	// 16 bytes, so two checkouts differ in the content of their files and in no
	// other attribute.
	text := func() string { return rand.Text()[:16] }
	checkout := func(t *testctx.T) (root, sub string) {
		root = t.TempDir()
		sub = filepath.Join(root, "sub")
		require.NoError(t, os.MkdirAll(filepath.Join(root, ".git"), 0o755))
		require.NoError(t, os.MkdirAll(sub, 0o755))
		return root, sub
	}
	write := func(t *testctx.T, path, content string) {
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}
	// checkAt reads the file at path of imported as a filter selects it and as a
	// copy of it, and compares what each holds with want. The import is synced
	// first: an eager copy of it makes the digest of a link from its content,
	// which hides the link's.
	checkAt := func(ctx context.Context, t *testctx.T, c *dagger.Client, imported *sdkcore.Directory, path, want string) {
		imported, err := imported.Sync(ctx)
		require.NoError(t, err)
		filter := imported.Filter(sdkcore.DirectoryFilterOpts{Include: []string{path}})
		got, err := filter.File(path).Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, want, got, "the filter")
		copied := sdkcore.NewQuery(c).Directory().
			WithDirectory("/", imported, sdkcore.DirectoryWithDirectoryOpts{Include: []string{path}})
		got, err = copied.File(path).Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, want, got, "the copy")
	}
	check := func(ctx context.Context, t *testctx.T, c *dagger.Client, imported *sdkcore.Directory, want string) {
		checkAt(ctx, t, c, imported, "b", want)
	}

	t.Run("a link to a file the import copies", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		for range 2 {
			_, sub := checkout(t)
			content := text()
			write(t, filepath.Join(sub, "a"), content)
			require.NoError(t, os.Link(filepath.Join(sub, "a"), filepath.Join(sub, "b")))
			imported := sdkcore.NewQuery(c).Host().Directory(sub, sdkcore.HostDirectoryOpts{Gitignore: true})
			check(ctx, t, c, imported, content)
		}
	})

	// The sync gives the link the name of its source from the root of the
	// repository, sub/a, and the import has the source as a. A file or a link
	// the import has at sub/a is not the source, and is not what the link's
	// digest comes from.
	for _, other := range []struct {
		name string
		make func(t *testctx.T, path string)
	}{
		{"a file", func(t *testctx.T, path string) { write(t, path, "the same in both") }},
		{"a symlink", func(t *testctx.T, path string) { require.NoError(t, os.Symlink("nowhere", path)) }},
	} {
		t.Run("a link to a file the import copies, with "+other.name+" at the name the sync gives it", func(ctx context.Context, t *testctx.T) {
			c := connect(ctx, t)
			for range 2 {
				_, sub := checkout(t)
				content := text()
				write(t, filepath.Join(sub, "a"), content)
				require.NoError(t, os.Link(filepath.Join(sub, "a"), filepath.Join(sub, "b")))
				require.NoError(t, os.MkdirAll(filepath.Join(sub, "sub"), 0o755))
				other.make(t, filepath.Join(sub, "sub", "a"))
				imported := sdkcore.NewQuery(c).Host().Directory(sub, sdkcore.HostDirectoryOpts{Gitignore: true})
				check(ctx, t, c, imported, content)
			}
		})
	}

	// A link whose source is outside the directory the import copies. The
	// import's include pattern is the directory's name, and a name with a glob
	// character in it matches other directories too: sub* matches sub!, which
	// sorts before it, so the sync gives the link the name sub!/a of its source.
	// The import has an ordinary file of that name below it, which is not the
	// source.
	t.Run("a link to a file outside the import that its include pattern matches, with a file at the name the sync gives it", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		for i := range 2 {
			root := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(root, ".git"), 0o755))
			sibling := filepath.Join(root, "sub!")
			sub := filepath.Join(root, "sub*")
			require.NoError(t, os.MkdirAll(sibling, 0o755))
			require.NoError(t, os.MkdirAll(filepath.Join(sub, "sub!"), 0o755))
			content := text()
			write(t, filepath.Join(sibling, "a"), content)
			require.NoError(t, os.Link(filepath.Join(sibling, "a"), filepath.Join(sub, "b")))
			write(t, filepath.Join(sub, "sub!", "a"), "the same in both")
			// a file of its own tells the two checkouts' imports apart
			write(t, filepath.Join(sub, fmt.Sprintf("marker-%d", i)), "")
			imported := sdkcore.NewQuery(c).Host().Directory(sub, sdkcore.HostDirectoryOpts{Gitignore: true})
			check(ctx, t, c, imported, content)
		}
	})

	// A directory beside the import whose name begins with the import's, as sub*x
	// does with sub*, and that the include pattern matches too. The copy takes
	// nothing from it, so what the sync records of it must not be taken for what
	// the import holds: the sibling's link b to the import's a is not the
	// import's x/b.
	t.Run("a sibling whose name begins with the import's, linked to a file of the import", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		for i := range 2 {
			root := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(root, ".git"), 0o755))
			sub := filepath.Join(root, "sub*")
			sibling := filepath.Join(root, "sub*x")
			require.NoError(t, os.MkdirAll(filepath.Join(sub, "x"), 0o755))
			require.NoError(t, os.MkdirAll(sibling, 0o755))
			write(t, filepath.Join(sub, "a"), "the same in both")
			content := text()
			write(t, filepath.Join(sub, "x", "b"), content)
			require.NoError(t, os.Link(filepath.Join(sub, "a"), filepath.Join(sibling, "b")))
			// a file of its own tells the two checkouts' imports apart
			write(t, filepath.Join(sub, fmt.Sprintf("marker-%d", i)), "")
			imported := sdkcore.NewQuery(c).Host().Directory(sub, sdkcore.HostDirectoryOpts{Gitignore: true})
			checkAt(ctx, t, c, imported, "x/b", content)
		}
	})

	t.Run("a link to a file the import leaves out", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		for i := range 2 {
			root, sub := checkout(t)
			content := text()
			write(t, filepath.Join(sub, "a"), content)
			// The first import takes a into the mirror of the directory.
			_, err := sdkcore.NewQuery(c).Host().Directory(sub, sdkcore.HostDirectoryOpts{Gitignore: true}).Sync(ctx)
			require.NoError(t, err)
			// The second leaves a out, and takes b, a link to it. A file of its
			// own tells the two checkouts' imports apart.
			require.NoError(t, os.Link(filepath.Join(sub, "a"), filepath.Join(sub, "b")))
			write(t, filepath.Join(sub, fmt.Sprintf("marker-%d", i)), "")
			write(t, filepath.Join(root, ".gitignore"), "sub/a\n")
			imported := sdkcore.NewQuery(c).Host().Directory(sub, sdkcore.HostDirectoryOpts{Gitignore: true, NoCache: true})
			check(ctx, t, c, imported, content)
		}
	})
}

func (DirectorySuite) TestFileSyncKeyByContent(ctx context.Context, t *testctx.T) {
	seed := rand.Text()
	// A command's output. salt changes its recipe and nothing it writes.
	exec := func(c *dagger.Client, salt string) *sdkcore.Container {
		return sdkcore.NewQuery(c).Container().From(alpineImage).
			WithEnvVariable("SALT", salt).
			WithExec([]string{"sh", "-c", "mkdir /out && echo " + seed + " > /out/a"})
	}
	syncByContent := func(ctx context.Context, file *sdkcore.File) error {
		_, err := file.Sync(ctx, sdkcore.FileSyncOpts{KeyByContent: true})
		return err
	}
	// What a build's next step does: mount the file and run a command, whose
	// output is random, so an equal output is a cache hit.
	consume := func(ctx context.Context, t *testctx.T, c *dagger.Client, file *sdkcore.File) string {
		out, err := sdkcore.NewQuery(c).Container().From(alpineImage).
			WithMountedFiles("/mnt/files", []*sdkcore.File{file}).
			WithExec([]string{"sh", "-c", "cat /mnt/files/a; head -c 16 /dev/urandom | od -An -tx1"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Contains(t, out, seed)
		return out
	}

	t.Run("hits across recipes", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		one := exec(c, "one").Directory("/out").File("a")
		two := exec(c, "two").Directory("/out").File("a")
		require.NoError(t, syncByContent(ctx, one))
		require.NoError(t, syncByContent(ctx, two))
		require.Equal(t, consume(ctx, t, c, one), consume(ctx, t, c, two))
	})
	t.Run("hits for a file read from a container", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		one := exec(c, "container-one").File("/out/a")
		two := exec(c, "container-two").File("/out/a")
		require.NoError(t, syncByContent(ctx, one))
		require.NoError(t, syncByContent(ctx, two))
		require.Equal(t, consume(ctx, t, c, one), consume(ctx, t, c, two))
	})
	t.Run("a plain read of the same recipe gets the key", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		keyed := exec(c, "shared-one").Directory("/out").File("a")
		require.NoError(t, syncByContent(ctx, keyed))
		other := exec(c, "shared-two").Directory("/out").File("a")
		require.NoError(t, syncByContent(ctx, other))
		// A new client reading the same recipe, with no option.
		c2 := connect(ctx, t)
		plain := exec(c2, "shared-one").Directory("/out").File("a")
		require.Equal(t, consume(ctx, t, c, other), consume(ctx, t, c2, plain))
	})
	t.Run("without the option, misses across recipes", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		one, err := exec(c, "plain-one").Directory("/out").File("a").Sync(ctx)
		require.NoError(t, err)
		two, err := exec(c, "plain-two").Directory("/out").File("a").Sync(ctx)
		require.NoError(t, err)
		require.NotEqual(t, consume(ctx, t, c, one), consume(ctx, t, c, two))
	})
	t.Run("a failing command fails the sync", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		failing := sdkcore.NewQuery(c).Container().From(alpineImage).
			WithEnvVariable("SEED", seed).
			WithExec([]string{"sh", "-c", "mkdir /out && echo a > /out/a && exit 1"}).
			Directory("/out").
			File("a")
		_, err := failing.ID(ctx)
		require.NoError(t, err, "reading the file runs nothing")
		err = syncByContent(ctx, failing)
		var execErr *sdkcore.ExecError
		require.ErrorAs(t, err, &execErr)
		require.Equal(t, 1, execErr.ExitCode)
	})
}

func (DirectorySuite) TestEmpty(ctx context.Context, t *testctx.T) {
	res, err := testutil.Query[struct {
		Directory struct {
			ID      core.DirectoryID
			Entries []string
		}
	}](t,
		`{
			directory {
				entries
			}
		}`, nil)
	require.NoError(t, err)
	require.Empty(t, res.Directory.Entries)
}

func (DirectorySuite) TestFindUp(ctx context.Context, t *testctx.T) {
	// Reuse the same utility used to test Host.findUp()
	// It creates a directory on the host, but we just load it as a Directory
	dirPath := findupTestDir(t)
	c := connect(ctx, t)
	dir := sdkcore.NewQuery(c).Host().Directory(dirPath)
	start := "a/b"

	t.Run("find file in current directory", func(ctx context.Context, t *testctx.T) {
		found, err := dir.FindUp(ctx, "other.txt", start)
		require.NoError(t, err)
		require.Equal(t, "a/b/other.txt", found)
		content, err := dir.File(found).Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "this is a/b/other.txt", content)
	})

	t.Run("find file in parent directory", func(ctx context.Context, t *testctx.T) {
		found, err := dir.FindUp(ctx, "target.txt", start)
		require.NoError(t, err)
		require.Equal(t, "a/target.txt", found)
		content, err := dir.File(found).Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "this is a/target.txt", content)
	})

	t.Run("find file in root", func(ctx context.Context, t *testctx.T) {
		found, err := dir.FindUp(ctx, "root.txt", start)
		require.NoError(t, err)
		require.Equal(t, "root.txt", found)
		content, err := dir.File(found).Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "this is root.txt", content)
	})

	t.Run("find directory in parent directory", func(ctx context.Context, t *testctx.T) {
		found, err := dir.FindUp(ctx, "somedir", start)
		require.NoError(t, err)
		require.Equal(t, "a/somedir", found)
		entries, err := dir.Directory(found).Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"hi.txt"}, entries)
	})

	t.Run("DO NOT find file in child directory", func(ctx context.Context, t *testctx.T) {
		found, err := dir.FindUp(ctx, "leaf.txt", start)
		require.NoError(t, err)
		require.Equal(t, "", found)
	})

	t.Run("DO NOT find non-existent file", func(ctx context.Context, t *testctx.T) {
		found, err := dir.FindUp(ctx, "nonexistent.txt", start)
		require.NoError(t, err)
		require.Equal(t, "", found)
	})
}

func (DirectorySuite) TestScratch(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	_, err := sdkcore.NewQuery(c).Container().Directory("/").Entries(ctx)
	require.NoError(t, err)
	// require.ErrorContains(t, err, "no such file or directory")
}

func (DirectorySuite) TestWithNewFile(ctx context.Context, t *testctx.T) {
	res, err := testutil.Query[struct {
		Directory struct {
			WithNewFile struct {
				ID      core.DirectoryID
				Entries []string
			}
		}
	}](t,
		`{
			directory {
				withNewFile(path: "some-file", contents: "some-content") {
					id
					entries
				}
			}
		}`, nil)
	require.NoError(t, err)
	require.NotEmpty(t, res.Directory.WithNewFile.ID)
	require.Equal(t, []string{"some-file"}, res.Directory.WithNewFile.Entries)
}

// Each edit of a directory stacks a layer on its snapshot, and a mount stacks
// only so many layers. However long a series of edits gets, the directory
// still mounts, reads and runs in a container, with every write and deletion
// in it.
func (DirectorySuite) TestLongEditChain(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	const edits = 700
	want := map[string]string{}
	dir := sdkcore.NewQuery(c).Directory()
	for i := range edits {
		if i%10 == 9 {
			// Delete a file written some layers below.
			name := fmt.Sprintf("f%03d", i-5)
			dir = dir.WithoutFile(name)
			delete(want, name)
		} else {
			name := fmt.Sprintf("f%03d", i)
			dir = dir.WithNewFile(name, fmt.Sprintf("content %d", i))
			want[name] = fmt.Sprintf("content %d", i)
		}
		if i%50 == 49 {
			// Evaluate as the chain grows, so each query stays small.
			var err error
			dir, err = dir.Sync(ctx)
			require.NoError(t, err)
		}
	}
	// Change the first layer's files from the last.
	dir = dir.WithoutFile("f000").WithNewFile("f001", "rewritten")
	delete(want, "f000")
	want["f001"] = "rewritten"

	names := make([]string, 0, len(want))
	var listing strings.Builder
	for name := range want {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		fmt.Fprintf(&listing, "%s %s\n", name, want[name])
	}

	entries, err := dir.Entries(ctx)
	require.NoError(t, err)
	require.Equal(t, names, entries)

	contents, err := dir.File("f001").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "rewritten", contents)

	out, err := sdkcore.NewQuery(c).Container().From(alpineImage).
		WithMountedDirectory("/mnt", dir).
		WithWorkdir("/mnt").
		WithExec([]string{"sh", "-c", `for f in *; do echo "$f $(cat $f)"; done`}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, listing.String(), out)
}

func (DirectorySuite) TestEntries(ctx context.Context, t *testctx.T) {
	res, err := testutil.Query[struct {
		Directory struct {
			WithNewFile struct {
				WithNewFile struct {
					Entries []string
				}
			}
		}
	}](t,
		`{
			directory {
				withNewFile(path: "some-file", contents: "some-content") {
					withNewFile(path: "some-dir/sub-file", contents: "some-content") {
						entries
					}
				}
			}
		}`, nil)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"some-file", "some-dir/"}, res.Directory.WithNewFile.WithNewFile.Entries)
}

func (DirectorySuite) TestEntriesOfPath(ctx context.Context, t *testctx.T) {
	res, err := testutil.Query[struct {
		Directory struct {
			WithNewFile struct {
				WithNewFile struct {
					Entries []string
				}
			}
		}
	}](t,
		`{
			directory {
				withNewFile(path: "some-file", contents: "some-content") {
					withNewFile(path: "some-dir/sub-file", contents: "some-content") {
						entries(path: "some-dir")
					}
				}
			}
		}`, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"sub-file"}, res.Directory.WithNewFile.WithNewFile.Entries)
}

func (DirectorySuite) TestDirectory(ctx context.Context, t *testctx.T) {
	res, err := testutil.Query[struct {
		Directory struct {
			WithNewFile struct {
				WithNewFile struct {
					Directory struct {
						Entries []string
					}
				}
			}
		}
	}](t,
		`{
			directory {
				withNewFile(path: "some-file", contents: "some-content") {
					withNewFile(path: "some-dir/sub-file", contents: "some-content") {
						directory(path: "some-dir") {
							entries
						}
					}
				}
			}
		}`, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"sub-file"}, res.Directory.WithNewFile.WithNewFile.Directory.Entries)
}

func (DirectorySuite) TestDirectoryWithNewFile(ctx context.Context, t *testctx.T) {
	res, err := testutil.Query[struct {
		Directory struct {
			WithNewFile struct {
				WithNewFile struct {
					Directory struct {
						WithNewFile struct {
							Entries []string
						}
					}
				}
			}
		}
	}](t,
		`{
			directory {
				withNewFile(path: "some-file", contents: "some-content") {
					withNewFile(path: "some-dir/sub-file", contents: "some-content") {
						directory(path: "some-dir") {
							withNewFile(path: "another-file", contents: "more-content") {
								entries
							}
						}
					}
				}
			}
		}`, nil)
	require.NoError(t, err)
	require.ElementsMatch(t,
		[]string{"sub-file", "another-file"},
		res.Directory.WithNewFile.WithNewFile.Directory.WithNewFile.Entries)
}

func (DirectorySuite) TestWithDirectory(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	dir := sdkcore.NewQuery(c).Directory().
		WithNewFile("some-file", "some-content").
		WithNewFile("some-dir/sub-file", "sub-content").
		Directory("some-dir")

	entries, err := sdkcore.NewQuery(c).Directory().WithDirectory("with-dir", dir).Entries(ctx, sdkcore.DirectoryEntriesOpts{
		Path: "with-dir",
	})
	require.NoError(t, err)
	require.Equal(t, []string{"sub-file"}, entries)

	entries, err = sdkcore.NewQuery(c).Directory().WithDirectory("sub-dir/sub-sub-dir/with-dir", dir).Entries(ctx, sdkcore.DirectoryEntriesOpts{
		Path: "sub-dir/sub-sub-dir/with-dir",
	})
	require.NoError(t, err)
	require.Equal(t, []string{"sub-file"}, entries)

	t.Run("copies directory contents to .", func(ctx context.Context, t *testctx.T) {
		entries, err := sdkcore.NewQuery(c).Directory().WithDirectory(".", dir).Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"sub-file"}, entries)
	})

	t.Run("respects permissions", func(ctx context.Context, t *testctx.T) {
		dir := sdkcore.NewQuery(c).Directory().
			WithNewFile("some-file", "some content", sdkcore.DirectoryWithNewFileOpts{Permissions: 0o444}).
			WithNewDirectory("some-dir", sdkcore.DirectoryWithNewDirectoryOpts{Permissions: 0o444}).
			WithNewFile("some-dir/sub-file", "sub-content", sdkcore.DirectoryWithNewFileOpts{Permissions: 0o444})
		ctr := sdkcore.NewQuery(c).Container().From(alpineImage).WithDirectory("/permissions-test", dir)

		stdout, err := ctr.WithExec([]string{"ls", "-ld", "/permissions-test"}).Stdout(ctx)

		require.NoError(t, err)
		require.Contains(t, stdout, "drwxr-xr-x")

		stdout, err = ctr.WithExec([]string{"ls", "-l", "/permissions-test/some-file"}).Stdout(ctx)

		require.NoError(t, err)
		require.Contains(t, stdout, "-r--r--r--")

		stdout, err = ctr.WithExec([]string{"ls", "-ld", "/permissions-test/some-dir"}).Stdout(ctx)

		require.NoError(t, err)
		require.Contains(t, stdout, "dr--r--r--")

		stdout, err = ctr.WithExec([]string{"ls", "-l", "/permissions-test/some-dir/sub-file"}).Stdout(ctx)

		require.NoError(t, err)
		require.Contains(t, stdout, "-r--r--r--")
	})

	t.Run("scratch into scratch", func(ctx context.Context, t *testctx.T) {
		_, err := sdkcore.NewQuery(c).Directory().WithDirectory("/", sdkcore.NewQuery(c).Directory()).Sync(ctx)
		require.NoError(t, err)
	})

	t.Run("chains preserve layered semantics", func(ctx context.Context, t *testctx.T) {
		base := sdkcore.NewQuery(c).Directory().
			WithNewFile("keep.txt", "base").
			WithNewFile("conflict.txt", "base")
		srcA := sdkcore.NewQuery(c).Directory().
			WithNewFile("a.txt", "a").
			WithNewFile("conflict.txt", "a").
			WithNewFile("skip.txt", "skip")
		srcB := sdkcore.NewQuery(c).Directory().
			WithNewFile("b.txt", "b")
		srcC := sdkcore.NewQuery(c).Directory().
			WithNewFile("c.txt", "c").
			WithNewFile("conflict.txt", "c")

		dir := base.
			WithDirectory("/", srcA, sdkcore.DirectoryWithDirectoryOpts{Exclude: []string{"skip.txt"}}).
			WithDirectory("nested", srcB).
			WithDirectory("/", srcC)

		contents, err := dir.File("keep.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "base", contents)

		contents, err = dir.File("a.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "a", contents)

		contents, err = dir.File("nested/b.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "b", contents)

		contents, err = dir.File("c.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "c", contents)

		contents, err = dir.File("conflict.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "c", contents)

		_, err = dir.File("skip.txt").Contents(ctx)
		require.Error(t, err)
	})

	t.Run("directory replacing file hides older lower directory contents", func(ctx context.Context, t *testctx.T) {
		seed := sdkcore.NewQuery(c).Container().
			WithDirectory("/node", sdkcore.NewQuery(c).Directory().WithNewFile("hidden.txt", "hidden")).
			WithoutDirectory("/node").
			WithNewFile("/node", "file")

		seedRef, err := seed.Publish(ctx, registryRef("with-directory-file-to-dir-opaque-seed"))
		require.NoError(t, err)

		baseDir := sdkcore.NewQuery(c).Container().From(seedRef).Rootfs()
		resultDir := baseDir.WithDirectory("/node", sdkcore.NewQuery(c).Directory().WithNewFile("new.txt", "new"))

		nodeEntries, err := resultDir.Directory("node").Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"new.txt"}, nodeEntries)
	})
}

func (DirectorySuite) TestWithDirectoryOpaqueSourceAncestor(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	source := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithDirectory("/data", sdkcore.NewQuery(c).Directory().
			WithNewFile("a/x.txt", "old").
			WithNewFile("a/b/y.txt", "old")).
		WithExec([]string{"sh", "-c", "rm -rf /data/a && mkdir -p /data/a/b && echo new > /data/a/b/new.txt"}).
		Directory("/data")

	mountedFiles, err := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithMountedDirectory("/view", source).
		WithExec([]string{"sh", "-c", "find /view -type f | sed 's#^/view/##' | sort"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "a/b/new.txt\n", mountedFiles)

	exportPath := filepath.Join(t.TempDir(), "export")
	_, err = source.Export(ctx, exportPath)
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(exportPath, "a", "b", "new.txt"))
	require.NoFileExists(t, filepath.Join(exportPath, "a", "x.txt"))
	require.NoFileExists(t, filepath.Join(exportPath, "a", "b", "y.txt"))

	copiedFiles, err := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithDirectory("/view", source).
		WithExec([]string{"sh", "-c", "find /view -type f | sed 's#^/view/##' | sort"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "a/b/new.txt\n", copiedFiles)

	copiedSubdirFiles, err := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithDirectory("/view", source.Directory("a/b")).
		WithExec([]string{"sh", "-c", "find /view -type f | sed 's#^/view/##' | sort"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "new.txt\n", copiedSubdirFiles)
}

func (DirectorySuite) TestWithDirectoryWhiteoutSourceAncestor(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	source := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithDirectory("/data", sdkcore.NewQuery(c).Directory().
			WithNewFile("a/x.txt", "old").
			WithNewFile("a/b/y.txt", "old").
			WithNewFile("a/b/keep.txt", "old")).
		WithExec([]string{"sh", "-c", "rm -rf /data/a/b"}).
		WithExec([]string{"sh", "-c", "mkdir -p /data/a/b && echo new > /data/a/b/new.txt"}).
		Directory("/data")

	mountedFiles, err := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithMountedDirectory("/view", source).
		WithExec([]string{"sh", "-c", "find /view -type f | sed 's#^/view/##' | sort"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "a/b/new.txt\na/x.txt\n", mountedFiles)

	copied := sdkcore.NewQuery(c).Directory().WithDirectory("view", source)
	copiedFiles, err := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithMountedDirectory("/result", copied).
		WithExec([]string{"sh", "-c", "find /result/view -type f | sed 's#^/result/view/##' | sort"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "a/b/new.txt\na/x.txt\n", copiedFiles)

	contents, err := copied.File("view/a/b/new.txt").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "new\n", contents)

	copiedSubdir := sdkcore.NewQuery(c).Directory().WithDirectory("view", source.Directory("a/b"))
	copiedSubdirFiles, err := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithMountedDirectory("/result", copiedSubdir).
		WithExec([]string{"sh", "-c", "find /result/view -type f | sed 's#^/result/view/##' | sort"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "new.txt\n", copiedSubdirFiles)
}

func (DirectorySuite) TestWithDirectoryPermissionsOverride(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	src := sdkcore.NewQuery(c).Directory().
		WithNewDirectory("nested", sdkcore.DirectoryWithNewDirectoryOpts{Permissions: 0o700}).
		WithNewFile("nested/file.txt", "nested", sdkcore.DirectoryWithNewFileOpts{Permissions: 0o600}).
		WithNewFile("root.txt", "root", sdkcore.DirectoryWithNewFileOpts{Permissions: 0o640})

	dir := sdkcore.NewQuery(c).Directory().WithDirectory("out", src, sdkcore.DirectoryWithDirectoryOpts{
		Permissions: 0o751,
	})

	ctr := sdkcore.NewQuery(c).Container().From(alpineImage).WithDirectory("/", dir)
	stdout, err := ctr.WithExec([]string{"sh", "-lc", "stat -c '%a %n' /out /out/nested /out/nested/file.txt /out/root.txt"}).Stdout(ctx)
	require.NoError(t, err)
	require.Contains(t, stdout, "751 /out")
	require.Contains(t, stdout, "751 /out/nested")
	require.Contains(t, stdout, "751 /out/nested/file.txt")
	require.Contains(t, stdout, "751 /out/root.txt")

	dir = sdkcore.NewQuery(c).Directory().WithDirectory("/", src, sdkcore.DirectoryWithDirectoryOpts{
		Permissions: 0o751,
	})

	ctr = sdkcore.NewQuery(c).Container().From(alpineImage).WithDirectory("/", dir)
	stdout, err = ctr.WithExec([]string{"sh", "-lc", "stat -c '%a %n' /nested /nested/file.txt /root.txt"}).Stdout(ctx)
	require.NoError(t, err)
	require.Contains(t, stdout, "751 /nested")
	require.Contains(t, stdout, "751 /nested/file.txt")
	require.Contains(t, stdout, "751 /root.txt")
}

func (DirectorySuite) TestWithDirectoryUnion(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	dir1 := sdkcore.NewQuery(c).Container().From(alpineImage).
		WithMountedDirectory("/working", sdkcore.NewQuery(c).Directory()).
		WithWorkdir("/working").
		WithNewFile("data/some-file", "some-content").
		Directory("/working")

	dir2 := sdkcore.NewQuery(c).Container().From(alpineImage).
		WithMountedDirectory("/working", sdkcore.NewQuery(c).Directory()).
		WithWorkdir("/working").
		WithNewFile("data/some-other-file", "some-other-content").
		Directory("/working")

	dir1 = dir1.WithDirectory("/d", dir1.Directory("/data")).
		WithoutDirectory("/data")

	dir2 = dir2.WithDirectory("/d", dir2.Directory("/data")).
		WithoutDirectory("/data")

	ctr := sdkcore.NewQuery(c).Container().From(alpineImage)

	ctr = ctr.WithDirectory("/", dir1)
	ctr = ctr.WithDirectory("/", dir2)

	contents, err := ctr.File("/d/some-file").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "some-content", contents)

	contents, err = ctr.File("/d/some-other-file").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "some-other-content", contents)
}

func (DirectorySuite) TestDirectoryFilterIncludeExclude(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	dir := sdkcore.NewQuery(c).Directory().
		WithNewFile("a.txt", "").
		WithNewFile("b.txt", "").
		WithNewFile("c.txt.rar", "").
		WithNewFile("subdir/d.txt", "").
		WithNewFile("subdir/e.txt", "").
		WithNewFile("subdir/f.txt.rar", "")

	t.Run("exclude", func(ctx context.Context, t *testctx.T) {
		entries, err := dir.Filter(sdkcore.DirectoryFilterOpts{
			Exclude: []string{"*.rar"},
		}).Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"a.txt", "b.txt", "subdir/"}, entries)
	})

	t.Run("include", func(ctx context.Context, t *testctx.T) {
		entries, err := dir.Filter(sdkcore.DirectoryFilterOpts{
			Include: []string{"*.rar"},
		}).Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"c.txt.rar"}, entries)
	})

	t.Run("exclude overrides include", func(ctx context.Context, t *testctx.T) {
		entries, err := dir.Filter(sdkcore.DirectoryFilterOpts{
			Include: []string{"*.txt"},
			Exclude: []string{"b.txt"},
		}).Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"a.txt"}, entries)
	})

	t.Run("include does not override exclude", func(ctx context.Context, t *testctx.T) {
		entries, err := dir.Filter(sdkcore.DirectoryFilterOpts{
			Include: []string{"a.txt"},
			Exclude: []string{"*.txt"},
		}).Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{}, entries)
	})

	t.Run("exclude works on directory", func(ctx context.Context, t *testctx.T) {
		entries, err := dir.Filter(sdkcore.DirectoryFilterOpts{
			Exclude: []string{"subdir"},
		}).Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"a.txt", "b.txt", "c.txt.rar"}, entries)
	})

	t.Run("exclude respects subdir", func(ctx context.Context, t *testctx.T) {
		subdir := dir.Directory("subdir")
		entries, err := subdir.Filter(sdkcore.DirectoryFilterOpts{
			Exclude: []string{"*.rar"},
		}).Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"d.txt", "e.txt"}, entries)
	})

	t.Run("gitignore works", func(ctx context.Context, t *testctx.T) {
		dir := dir.WithNewFile(".gitignore", "b.txt\nsubdir/\n")
		entries, err := dir.Filter(sdkcore.DirectoryFilterOpts{
			Gitignore: true,
		}).Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{".gitignore", "a.txt", "c.txt.rar"}, entries)
	})
}

// A directory put together from content-keyed directories is keyed by its
// content: a command over one of its subdirectories stays cached when a file
// elsewhere in it changes.
func (DirectorySuite) TestWithDirectoryContentKeyed(ctx context.Context, t *testctx.T) {
	base := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(base, "pkg"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(base, "pkg", "a.txt"), []byte(rand.Text()), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(base, "other.txt"), []byte("1"), 0o644))
	extra := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(extra, "extra.txt"), []byte(rand.Text()), 0o644))

	// Each run is a new client, so it reads the host directories again.
	run := func() string {
		c := connect(ctx, t)
		q := sdkcore.NewQuery(c)
		merged := q.Host().Directory(base).WithDirectory(".", q.Host().Directory(extra))
		out, err := q.Container().From(alpineImage).
			WithMountedDirectory("/pkg", merged.Directory("pkg")).
			WithExec([]string{"cat", "/proc/sys/kernel/random/uuid"}).
			Stdout(ctx)
		require.NoError(t, err)
		return out
	}

	first := run()
	require.NoError(t, os.WriteFile(filepath.Join(base, "other.txt"), []byte("2"), 0o644))
	require.Equal(t, first, run())
}

// A copy keeps the files it copies and not where they were rooted, so copies of
// the same files to the same place are one result whichever root they came
// from: a command over the copy runs once.
func (DirectorySuite) TestCopyKeyedByCopiedFiles(ctx context.Context, t *testctx.T) {
	base := t.TempDir()
	contents := rand.Text()
	for _, sub := range []string{"a", "b"} {
		require.NoError(t, os.MkdirAll(filepath.Join(base, sub), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(base, sub, "f"), []byte(contents), 0o644))
	}
	c := connect(ctx, t)
	q := sdkcore.NewQuery(c)
	host := q.Host().Directory(base)
	uuid := func(ctr *sdkcore.Container) string {
		out, err := ctr.WithExec([]string{"cat", "/proc/sys/kernel/random/uuid"}).Stdout(ctx)
		require.NoError(t, err)
		return out
	}

	t.Run("into a directory, from two subdirectories", func(ctx context.Context, t *testctx.T) {
		run := func(sub string) string {
			return uuid(q.Container().From(alpineImage).
				WithMountedDirectory("/src", host.WithDirectory("copy", host.Directory(sub))))
		}
		require.Equal(t, run("a"), run("b"))
	})

	t.Run("into a container, from a subdirectory and a directory of its own", func(ctx context.Context, t *testctx.T) {
		// A host directory and a copy of it can hash the same files
		// differently, so both sources come from one copy of the host
		// directory: the subdirectory is rooted at /a, and the filtered copy
		// of it at /.
		whole := sdkcore.DirectoryFilterOpts{Exclude: []string{"absent"}}
		sub := host.Filter(whole).Directory("a")
		run := func(src *sdkcore.Directory) string {
			return uuid(q.Container().From(alpineImage).WithDirectory("/src", src))
		}
		require.Equal(t, run(sub), run(sub.Filter(whole)))
	})
}

func (DirectorySuite) TestWithDirectoryIncludeExclude(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	dir := sdkcore.NewQuery(c).Directory().
		WithNewFile("a.txt", "").
		WithNewFile("b.txt", "").
		WithNewFile("c.txt.rar", "").
		WithNewFile("subdir/d.txt", "").
		WithNewFile("subdir/e.txt", "").
		WithNewFile("subdir/f.txt.rar", "")

	t.Run("exclude", func(ctx context.Context, t *testctx.T) {
		entries, err := sdkcore.NewQuery(c).Directory().WithDirectory(".", dir, sdkcore.DirectoryWithDirectoryOpts{
			Exclude: []string{"*.rar"},
		}).Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"a.txt", "b.txt", "subdir/"}, entries)
	})

	t.Run("include", func(ctx context.Context, t *testctx.T) {
		entries, err := sdkcore.NewQuery(c).Directory().WithDirectory(".", dir, sdkcore.DirectoryWithDirectoryOpts{
			Include: []string{"*.rar"},
		}).Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"c.txt.rar"}, entries)
	})

	t.Run("exclude overrides include", func(ctx context.Context, t *testctx.T) {
		entries, err := sdkcore.NewQuery(c).Directory().WithDirectory(".", dir, sdkcore.DirectoryWithDirectoryOpts{
			Include: []string{"*.txt"},
			Exclude: []string{"b.txt"},
		}).Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"a.txt"}, entries)
	})

	t.Run("include does not override exclude", func(ctx context.Context, t *testctx.T) {
		entries, err := sdkcore.NewQuery(c).Directory().WithDirectory(".", dir, sdkcore.DirectoryWithDirectoryOpts{
			Include: []string{"a.txt"},
			Exclude: []string{"*.txt"},
		}).Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{}, entries)
	})

	t.Run("exclude works on directory", func(ctx context.Context, t *testctx.T) {
		entries, err := sdkcore.NewQuery(c).Directory().WithDirectory(".", dir, sdkcore.DirectoryWithDirectoryOpts{
			Exclude: []string{"subdir"},
		}).Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"a.txt", "b.txt", "c.txt.rar"}, entries)
	})

	subdir := dir.Directory("subdir")

	t.Run("exclude respects subdir", func(ctx context.Context, t *testctx.T) {
		entries, err := sdkcore.NewQuery(c).Directory().WithDirectory(".", subdir, sdkcore.DirectoryWithDirectoryOpts{
			Exclude: []string{"*.rar"},
		}).Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"d.txt", "e.txt"}, entries)
	})

	t.Run("gitignore works", func(ctx context.Context, t *testctx.T) {
		dir := dir.WithNewFile(".gitignore", "b.txt\nsubdir/\n")
		entries, err := dir.Filter(sdkcore.DirectoryFilterOpts{
			Gitignore: true,
		}).Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{".gitignore", "a.txt", "c.txt.rar"}, entries)
	})
}

func (DirectorySuite) TestWithNewDirectory(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	dir := sdkcore.NewQuery(c).Directory().
		WithNewDirectory("a").
		WithNewDirectory("b/c")

	entries, err := dir.Entries(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"a/", "b/"}, entries)

	entries, err = dir.Entries(ctx, sdkcore.DirectoryEntriesOpts{
		Path: "b",
	})
	require.NoError(t, err)
	require.Equal(t, []string{"c/"}, entries)

	t.Run("does not permit creating directory outside of root", func(ctx context.Context, t *testctx.T) {
		_, err := dir.Directory("b").WithNewDirectory("../c").Sync(ctx)
		require.ErrorContains(t, err, "cannot create directory outside parent")
	})
}

func (DirectorySuite) TestWithFile(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	file := sdkcore.NewQuery(c).Directory().
		WithNewFile("some-file", "some-content").
		WithNewFile("some-other-file", "some-other-content").
		File("some-file")

	dirWithFile := sdkcore.NewQuery(c).Directory().WithFile("target-file", file)
	content, err := dirWithFile.
		File("target-file").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "some-content", content)
	_, err = dirWithFile.File("some-other-file").Contents(ctx)
	require.Error(t, err)

	// Same as above, but use the same name for the file rather than changing it.
	// Needed for testing merge-op corner cases.
	dirWithFile = sdkcore.NewQuery(c).Directory().WithFile("some-file", file)
	content, err = dirWithFile.
		File("some-file").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "some-content", content)
	_, err = dirWithFile.File("some-other-file").Contents(ctx)
	require.Error(t, err)

	content, err = sdkcore.NewQuery(c).Directory().
		WithFile("sub-dir/target-file", file).
		File("sub-dir/target-file").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "some-content", content)

	t.Run("respects permissions", func(ctx context.Context, t *testctx.T) {
		dir := sdkcore.NewQuery(c).Directory().
			WithNewFile(
				"file-with-permissions",
				"this should have rwxrwxrwx permissions",
				sdkcore.DirectoryWithNewFileOpts{Permissions: 0o777})

		ctr := sdkcore.NewQuery(c).Container().From(alpineImage).WithDirectory("/permissions-test", dir)

		stdout, err := ctr.WithExec([]string{"ls", "-l", "/permissions-test/file-with-permissions"}).Stdout(ctx)
		require.NoError(t, err)
		require.Contains(t, stdout, "rwxrwxrwx")

		dir2 := sdkcore.NewQuery(c).Directory().
			WithNewFile(
				"file-with-permissions",
				"this should have rw-r--r-- permissions")
		ctr2 := sdkcore.NewQuery(c).Container().From(alpineImage).WithDirectory("/permissions-test", dir2)
		stdout2, err := ctr2.WithExec([]string{"ls", "-l", "/permissions-test/file-with-permissions"}).Stdout(ctx)
		require.NoError(t, err)
		require.Contains(t, stdout2, "rw-r--r--")
	})

	t.Run("dir reference is kept", func(ctx context.Context, t *testctx.T) {
		f := sdkcore.NewQuery(c).Directory().WithNewFile("some-file", "data").File("some-file")

		d2 := sdkcore.NewQuery(c).Directory().
			WithNewFile("some-other-file", "other-data").
			WithNewDirectory("some-dir").
			Directory("/some-dir").
			WithFile("f", f)

		// this should no longer be available, since dir.Dir should now be "/dir1"
		_, err := d2.File("some-other-file").Contents(ctx)
		require.Error(t, err)

		s, err := d2.File("f").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "data", s)
	})

	for _, dst := range []string{".", "", "/"} {
		t.Run(fmt.Sprintf("src filename is used dst is a directory referenced by %s", dst), func(ctx context.Context, t *testctx.T) {
			f := sdkcore.NewQuery(c).Directory().WithNewFile("some-file", "data").File("some-file")
			d := sdkcore.NewQuery(c).Directory().WithFile(dst, f)
			s, err := d.File("some-file").Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, "data", s)
		})
	}

	t.Run("src filename (and not directory names) is used dst is empty", func(ctx context.Context, t *testctx.T) {
		f := sdkcore.NewQuery(c).Directory().WithNewFile("sub/subterrain/some-file", "data").File("sub/subterrain/some-file")
		d := sdkcore.NewQuery(c).Directory().WithFile("", f)
		s, err := d.File("some-file").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "data", s)
	})
}

func (DirectorySuite) TestWithFiles(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	file1 := sdkcore.NewQuery(c).Directory().
		WithNewFile("first-file", "file1 content").
		File("first-file")
	file2 := sdkcore.NewQuery(c).Directory().
		WithNewFile("second-file", "file2 content").
		File("second-file")
	files := []*sdkcore.File{file1, file2}

	check := func(ctx context.Context, t *testctx.T, dir *sdkcore.Directory, path string) {
		contents, err := dir.File(filepath.Join(path, "first-file")).Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "file1 content", contents)

		contents, err = dir.File(filepath.Join(path, "second-file")).Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "file2 content", contents)
	}

	t.Run("root", func(ctx context.Context, t *testctx.T) {
		path := "/"
		dir := sdkcore.NewQuery(c).Directory().WithFiles(path, files)
		check(ctx, t, dir, path)
	})

	t.Run("sub", func(ctx context.Context, t *testctx.T) {
		path := "/a/b/c"
		dir := sdkcore.NewQuery(c).Directory().WithFiles(path, files)
		check(ctx, t, dir, path)
	})

	t.Run("sub trailing", func(ctx context.Context, t *testctx.T) {
		path := "/a/b/c/"
		dir := sdkcore.NewQuery(c).Directory().WithFiles(path, files)
		check(ctx, t, dir, path)
	})

	t.Run("respects permissions", func(ctx context.Context, t *testctx.T) {
		file1 := sdkcore.NewQuery(c).Directory().
			WithNewFile("file-set-permissions", "this should have rwxrwxrwx permissions", sdkcore.DirectoryWithNewFileOpts{Permissions: 0o777}).
			File("file-set-permissions")
		file2 := sdkcore.NewQuery(c).Directory().
			WithNewFile("file-default-permissions", "this should have rw-r--r-- permissions").
			File("file-default-permissions")
		files := []*sdkcore.File{file1, file2}
		dir := sdkcore.NewQuery(c).Directory().
			WithFiles("/", files)

		ctr := sdkcore.NewQuery(c).Container().From(alpineImage).WithDirectory("/permissions-test", dir)

		stdout, err := ctr.WithExec([]string{"ls", "-l", "/permissions-test/file-set-permissions"}).Stdout(ctx)
		require.NoError(t, err)
		require.Contains(t, stdout, "rwxrwxrwx")

		ctr2 := sdkcore.NewQuery(c).Container().From(alpineImage).WithDirectory("/permissions-test", dir)
		stdout2, err := ctr2.WithExec([]string{"ls", "-l", "/permissions-test/file-default-permissions"}).Stdout(ctx)
		require.NoError(t, err)
		require.Contains(t, stdout2, "rw-r--r--")
	})

	// sameAsChain checks that withFiles gives the same directory as the
	// equivalent withFile chain, and returns that directory's listing.
	sameAsChain := func(ctx context.Context, t *testctx.T, base *sdkcore.Directory, dest string, files []*sdkcore.File, mode *int) string {
		var opts sdkcore.DirectoryWithFilesOpts
		var fileOpts sdkcore.DirectoryWithFileOpts
		if mode != nil {
			opts.Permissions = *mode
			fileOpts.Permissions = *mode
		}
		bulk := base.WithFiles(dest, files, opts)
		chain := base
		for _, f := range files {
			name, err := f.Name(ctx)
			require.NoError(t, err)
			chain = chain.WithFile(filepath.Join(dest, name), f, fileOpts)
		}

		bulkDigest, err := bulk.Digest(ctx)
		require.NoError(t, err)
		chainDigest, err := chain.Digest(ctx)
		require.NoError(t, err)
		require.Equal(t, chainDigest, bulkDigest)

		// A directory's size is left out of the listing, because it depends on
		// the engine's filesystem. On XFS, a mounted directory reports the
		// bytes of the entries in its top layer only, so a withFile chain,
		// which adds one file per layer, reports a smaller size than withFiles.
		listing := func(dir *sdkcore.Directory) string {
			out, err := sdkcore.NewQuery(c).Container().From(alpineImage).
				WithMountedDirectory("/m", dir).
				WithWorkdir("/m").
				WithExec([]string{"sh", "-c", `{ find . -type d -exec stat -c '%n %F %a %u:%g' {} +; find . ! -type d -exec stat -c '%n %F %a %u:%g %s' {} +; } | sort; find . -type f | sort | xargs cat`}).
				Stdout(ctx)
			require.NoError(t, err)
			return out
		}
		want := listing(chain)
		require.Equal(t, want, listing(bulk))
		return want
	}
	perms := 0o640

	t.Run("same result as a withFile chain", func(ctx context.Context, t *testctx.T) {
		src := sdkcore.NewQuery(c).Directory().
			WithNewFile("one", "one").
			WithNewFile("nested/two", "two", sdkcore.DirectoryWithNewFileOpts{Permissions: 0o755}).
			WithNewFile("other/one", "one again")
		owned := sdkcore.NewQuery(c).Container().From(alpineImage).
			WithExec([]string{"sh", "-c", "echo owned > /owned && chown 1000:1000 /owned && chmod 0640 /owned"}).
			File("/owned")
		files := []*sdkcore.File{
			src.File("one"),
			src.File("nested/two"),
			sdkcore.NewQuery(c).Directory().WithNewFile("three", "three", sdkcore.DirectoryWithNewFileOpts{Permissions: 0o600}).File("three"),
			owned,
			// Same name as the first: the later copy wins.
			src.File("other/one"),
			sdkcore.NewQuery(c).Directory().WithNewFile("deep/four", "four").File("deep/four").WithName("renamed"),
		}
		// The receiver is a subdirectory and has a file that one copy replaces.
		base := sdkcore.NewQuery(c).Directory().
			WithNewFile("root/keep", "keep").
			WithNewFile("root/dest/three", "replaced").
			WithNewFile("outside", "not in the receiver").
			Directory("root")

		for _, dest := range []string{"dest", "/dest/", ".", "a/b/c"} {
			for _, mode := range []*int{nil, &perms} {
				t.Run(fmt.Sprintf("%s permissions=%v", dest, mode != nil), func(ctx context.Context, t *testctx.T) {
					got := sameAsChain(ctx, t, base, dest, files, mode)
					require.Contains(t, got, "one again")
					require.NotContains(t, got, "not in the receiver")
					if strings.Contains(dest, "dest") {
						require.NotContains(t, got, "replaced")
					}
				})
			}
		}
	})

	t.Run("repeated and hard-linked sources", func(ctx context.Context, t *testctx.T) {
		// A/a and A/b are one inode; B/a has the same name as A/a.
		ctr := sdkcore.NewQuery(c).Container().From(alpineImage).
			WithExec([]string{"sh", "-c", "mkdir /A /B && echo A > /A/a && ln /A/a /A/b && echo B > /B/a"})
		for name, files := range map[string][]*sdkcore.File{
			"same file twice": {ctr.File("/A/a"), ctr.File("/A/a")},
			"replaced link":   {ctr.File("/A/a"), ctr.File("/B/a"), ctr.File("/A/b")},
		} {
			for _, mode := range []*int{nil, &perms} {
				t.Run(fmt.Sprintf("%s permissions=%v", name, mode != nil), func(ctx context.Context, t *testctx.T) {
					got := sameAsChain(ctx, t, sdkcore.NewQuery(c).Directory(), "dest", files, mode)
					if name == "replaced link" {
						require.Contains(t, got, "B\nA\n")
					}
				})
			}
		}
	})
}

func (DirectorySuite) TestWithTimestamps(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	reallyImportantTime := time.Date(1985, 10, 26, 8, 15, 0, 0, time.UTC)

	dir := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"sh", "-c", `
		  mkdir output
			touch output/some-file
			mkdir output/sub-dir
			touch output/sub-dir/sub-file
		`}).
		Directory("output").
		WithTimestamps(int(reallyImportantTime.Unix()))

	t.Run("changes file and directory timestamps recursively", func(ctx context.Context, t *testctx.T) {
		ls, err := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithMountedDirectory("/dir", dir).
			WithEnvVariable("RANDOM", rand.Text()).
			WithExec([]string{"sh", "-c", "ls -al /dir && ls -al /dir/sub-dir"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Regexp(t, regexp.MustCompile(`-rw-r--r--\s+\d+ root\s+root\s+\d+ Oct 26  1985 some-file`), ls)
		require.Regexp(t, regexp.MustCompile(`drwxr-xr-x\s+\d+ root\s+root\s+\d+ Oct 26  1985 sub-dir`), ls)
		require.Regexp(t, regexp.MustCompile(`-rw-r--r--\s+\d+ root\s+root\s+\d+ Oct 26  1985 sub-file`), ls)
	})

	t.Run("results in stable tar archiving", func(ctx context.Context, t *testctx.T) {
		content, err := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithMountedDirectory("/dir", dir).
			WithEnvVariable("RANDOM", rand.Text()).
			// NB: there's a gotcha here: we need to tar * and not . because the
			// directory itself has an unstable timestamp. :(
			WithExec([]string{"sh", "-c", "tar -cf - -C /dir * | sha256sum -"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Contains(t, content, "5f70bf18a086007016e948b04aed3b82103a36bea41755b6cddfaf10ace3c6ef")
	})

	t.Run("changes symlink timestamps without following them", func(ctx context.Context, t *testctx.T) {
		links := sdkcore.NewQuery(c).Directory().
			WithNewFile("some-file", "content").
			WithSymlink("does-not-exist", "dangling").
			WithSymlink("/etc/passwd", "absolute").
			WithSymlink("some-file", "relative").
			WithTimestamps(int(reallyImportantTime.Unix()))

		ls, err := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithMountedDirectory("/dir", links).
			WithEnvVariable("RANDOM", rand.Text()).
			WithExec([]string{"ls", "-al", "/dir"}).
			Stdout(ctx)
		require.NoError(t, err)
		for _, link := range []string{"dangling -> does-not-exist", "absolute -> /etc/passwd", "relative -> some-file"} {
			require.Regexp(t, regexp.MustCompile(`lrwxrwxrwx\s+\d+ root\s+root\s+\d+ Oct 26  1985 `+regexp.QuoteMeta(link)), ls)
		}
		require.Regexp(t, regexp.MustCompile(`-rw-r--r--\s+\d+ root\s+root\s+\d+ Oct 26  1985 some-file`), ls)
	})
}

func (DirectorySuite) TestWithoutPaths(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	dir1 := sdkcore.NewQuery(c).Directory().
		WithNewFile("some-file", "some-content").
		WithNewFile("some-dir/sub-file", "sub-content")

	entries, err := dir1.
		WithoutDirectory("some-dir").
		Entries(ctx)

	require.NoError(t, err)
	require.Equal(t, []string{"some-file"}, entries)

	entries, err = dir1.
		WithoutDirectory("non-existent").
		Entries(ctx)

	require.NoError(t, err)
	require.Equal(t, []string{"some-dir/", "some-file"}, entries)

	dir := sdkcore.NewQuery(c).Directory().
		WithNewFile("foo.txt", "foo").
		WithNewFile("a/bar.txt", "bar").
		WithNewFile("a/data.json", "{\"datum\": 10}").
		WithNewFile("b/foo.txt", "foo").
		WithNewFile("b/bar.txt", "bar").
		WithNewFile("b/data.json", "{\"datum\": 10}").
		WithNewFile("c/file-a1.txt", "file-a1.txt").
		WithNewFile("c/file-a1.json", "file-a1.json").
		WithNewFile("c/file-b1.txt", "file-b1.txt").
		WithNewFile("c/file-b1.json", "file-b1.json")

	entries, err = dir.Entries(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"a/", "b/", "c/", "foo.txt"}, entries)

	entries, err = dir.
		WithoutDirectory("a").
		Entries(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"b/", "c/", "foo.txt"}, entries)

	entries, err = dir.
		WithoutFile("b/*.txt").
		Entries(ctx, sdkcore.DirectoryEntriesOpts{Path: "b"})

	require.NoError(t, err)
	require.Equal(t, []string{"data.json"}, entries)

	entries, err = dir.
		WithoutFile("c/*a1*").
		Entries(ctx, sdkcore.DirectoryEntriesOpts{Path: "c"})

	require.NoError(t, err)
	require.Equal(t, []string{"file-b1.json", "file-b1.txt"}, entries)

	dirDir := sdkcore.NewQuery(c).Directory().
		WithNewFile("foo.txt", "foo").
		WithNewFile("a1/a1-file", "a1-file").
		WithNewFile("a2/a2-file", "a2-file").
		WithNewFile("b1/b1-file", "b1-file")

	entries, err = dirDir.WithoutDirectory("a*").Entries(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"b1/", "foo.txt"}, entries)

	// Test WithoutFile
	filesDir := sdkcore.NewQuery(c).Directory().
		WithNewFile("some-file", "some-content").
		WithNewFile("some-dir/sub-file", "sub-content").
		WithoutFile("some-file")

	entries, err = filesDir.Entries(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"some-dir/"}, entries)

	// Test WithoutFiles
	filesDir = sdkcore.NewQuery(c).Directory().
		WithNewFile("some-file", "some-content").
		WithNewFile("some-file-2", "some-content").
		WithNewFile("some-dir/sub-file", "sub-content").
		WithoutFiles([]string{"some-file", "some-file-2"})

	entries, err = filesDir.Entries(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"some-dir/"}, entries)

	// verify WithoutFile works when dir has be selected to a subdir
	subdirWithout := sdkcore.NewQuery(c).Directory().
		WithDirectory("subdir", sdkcore.NewQuery(c).Directory().
			WithNewFile("some-file", "delete me").
			WithNewFile("some-other-file", "keep me"),
		).
		Directory("subdir").
		WithoutFile("some-file")
	entries, err = subdirWithout.Entries(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"some-other-file"}, entries)
}

func (DirectorySuite) TestDiff(ctx context.Context, t *testctx.T) {
	t.Run("basic", func(ctx context.Context, t *testctx.T) {
		aID := newDirWithFile(t, "a-file", "a-content")
		bID := newDirWithFile(t, "b-file", "b-content")

		diff := `query Diff($id: ID!, $other: ID!) {
			directory: node(id: $id) {
				... on Directory {
					diff(other: $other) {
						entries
					}
				}
			}
		}`
		c := connect(ctx, t)
		res, err := testutil.QueryWithClient[struct {
			Directory struct {
				Diff struct {
					Entries []string
				}
			} `json:"directory"`
		}](c, t, diff, &testutil.QueryOptions{
			Variables: map[string]any{
				"id":    aID,
				"other": bID,
			},
		})
		require.NoError(t, err)

		require.Equal(t, []string{"b-file"}, res.Directory.Diff.Entries)

		res, err = testutil.QueryWithClient[struct {
			Directory struct {
				Diff struct {
					Entries []string
				}
			} `json:"directory"`
		}](c, t, diff, &testutil.QueryOptions{
			Variables: map[string]any{
				"id":    bID,
				"other": aID,
			},
		})
		require.NoError(t, err)

		require.Equal(t, []string{"a-file"}, res.Directory.Diff.Entries)
	})

	// this is a regression test for: https://github.com/dagger/dagger/pull/7328
	t.Run("equivalent", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		// This diff checks source content equivalence; .git checkout metadata is not stable enough for it.
		a := sdkcore.NewQuery(c).Git("github.com/dagger/dagger").Ref("main").Tree(sdkcore.GitRefTreeOpts{DiscardGitDir: true})
		b := sdkcore.NewQuery(c).Directory().WithDirectory("", a)
		ents, err := a.Diff(b).Entries(ctx)
		require.NoError(t, err)
		require.Len(t, ents, 0)
	})

	// this is a regression test for: https://github.com/dagger/dagger/pull/11107
	t.Run("equivalent subdirs", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		a := sdkcore.NewQuery(c).Git("github.com/dagger/dagger").Ref("main").Tree().Directory("engine")
		b := sdkcore.NewQuery(c).Directory().WithDirectory("engine", a).Directory("engine")
		_, err := a.Diff(b).Sync(ctx)
		require.NoError(t, err)
		ents, err := a.Diff(b).Entries(ctx)
		require.NoError(t, err)
		require.Len(t, ents, 0)
	})

	t.Run("different subdirs", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		d := sdkcore.NewQuery(c).Directory().
			WithNewDirectory("sub").
			WithNewDirectory("submarine").
			WithNewFile("sub/file1", "data1").
			WithNewFile("submarine/file1", "data1").
			WithNewFile("submarine/file2", "data2").
			WithTimestamps(0)

		ents, err := d.Directory("sub").Diff(d.Directory("submarine")).Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, ents, []string{"file2"})
	})

	t.Run("lower scratch", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		upper := sdkcore.NewQuery(c).Directory().WithNewFile("file", "content")
		lower := sdkcore.NewQuery(c).Directory()

		ents, err := lower.Diff(upper).Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, ents, []string{"file"})
	})

	/*
		This triggers a nil panic in Buildkit!

		Issue: https://github.com/dagger/dagger/issues/3337

		This might be fixed once we update Buildkit.

		err = testutil.Query(diff, &res, &testutil.QueryOptions{
			Variables: map[string]any{
				"id":    aID,
				"other": aID,
			},
		})
		require.NoError(t, err)

		require.Empty(t, res.Directory.Diff.Entries)
	*/
}

func (DirectorySuite) TestChown(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	_, err := sdkcore.NewQuery(c).Directory().
		WithNewDirectory("dir").
		Chown("dir", "555:556").
		Sync(ctx)
	require.NoError(t, err)
}

func (DirectorySuite) TestChownLookup(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	d := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"sh", "-c", "addgroup -g 4321 agroup && adduser -D -u 1234 -G agroup auser"}).
		Rootfs().
		WithNewDirectory("dir").
		WithNewFile("dir/file.txt", "hello").
		Chown("dir", "auser:agroup")

	out, err := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"sh", "-c", "addgroup -g 4321 agroup && adduser -D -u 1234 -G agroup auser"}).
		WithMountedDirectory("/mnt", d.Directory("dir")).
		WithExec([]string{"stat", "-c", "%u:%g %U:%G", "/mnt/file.txt"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "1234:4321 auser:agroup\n", out)
}

func (DirectorySuite) TestExport(ctx context.Context, t *testctx.T) {
	wd := t.TempDir()
	dest := t.TempDir()

	c := connect(ctx, t, dagger.WithWorkdir(wd))

	dir := sdkcore.NewQuery(c).Container().From(alpineImage).Directory("/etc/profile.d")

	t.Run("to absolute dir", func(ctx context.Context, t *testctx.T) {
		actual, err := dir.Export(ctx, dest)
		require.NoError(t, err)
		require.Equal(t, dest, actual)

		entries, err := ls(dest)
		require.NoError(t, err)
		require.Equal(t, []string{"20locale.sh", "README", "color_prompt.sh.disabled"}, entries)
	})

	t.Run("to workdir", func(ctx context.Context, t *testctx.T) {
		actual, err := dir.Export(ctx, ".")
		require.NoError(t, err)
		require.Equal(t, wd, actual)

		entries, err := ls(wd)
		require.NoError(t, err)
		require.Equal(t, []string{"20locale.sh", "README", "color_prompt.sh.disabled"}, entries)

		t.Run("wipe flag", func(ctx context.Context, t *testctx.T) {
			dir := dir.WithoutFile("README")

			// by default a delete in the source dir won't overwrite the destination on the host
			actual, err := dir.Export(ctx, ".")
			require.NoError(t, err)
			require.Contains(t, wd, actual)
			entries, err = ls(wd)
			require.NoError(t, err)
			require.Equal(t, []string{"20locale.sh", "README", "color_prompt.sh.disabled"}, entries)

			// wipe results in the destination being replaced with the source entirely, including deletes
			actual, err = dir.Export(ctx, ".", sdkcore.DirectoryExportOpts{Wipe: true})
			require.NoError(t, err)
			require.Equal(t, wd, actual)
			entries, err = ls(wd)
			require.NoError(t, err)
			require.Equal(t, []string{"20locale.sh", "color_prompt.sh.disabled"}, entries)
		})
	})

	t.Run("to outer dir", func(ctx context.Context, t *testctx.T) {
		actual, err := dir.Export(ctx, "../")
		require.NoError(t, err)
		require.Contains(t, actual, "/")
	})
}

func (DirectorySuite) TestWithNewFileExceedingLength(ctx context.Context, t *testctx.T) {
	_, err := testutil.Query[struct {
		Directory struct {
			WithNewFile struct {
				ID core.DirectoryID
			}
		}
	}](t,
		`{
			directory {
				withNewFile(path: "bhhivbryticrxrjssjtflvkxjsqyltawpjexixdfnzoxpoxtdheuhvqalteblsqspfeblfaayvrxejknhpezrxtwxmqzaxgtjdupwnwyosqbvypdwroozcyplzhdxrrvhpskmocmgtdnoeaecbyvpovpwdwpytdxwwedueyaxytxsnnnsfpfjtnlkrxwxtcikcocnkobvdxdqpbafqhmidqbrnhxlxqynesyijgkfepokrnsfqneixfvgsdy.txt", contents: "some-content") {
					sync
				}
			}
		}`, nil)
	require.Error(t, err)
	requireErrOut(t, err, "File name length exceeds the maximum supported 255 characters")
}

func (DirectorySuite) TestWithFileExceedingLength(ctx context.Context, t *testctx.T) {
	_, err := testutil.Query[struct {
		Directory struct {
			WithNewFile struct {
				file struct {
					ID core.DirectoryID
				}
			}
		}
	}](t,
		`{
			directory {
				withNewFile(path: "dir/bhhivbryticrxrjssjtflvkxjsqyltawpjexixdfnzoxpoxtdheuhvqalteblsqspfeblfaayvrxejknhpezrxtwxmqzaxgtjdupwnwyosqbvypdwroozcyplzhdxrrvhpskmocmgtdnoeaecbyvpovpwdwpytdxwwedueyaxytxsnnnsfpfjtnlkrxwxtcikcocnkobvdxdqpbafqhmidqbrnhxlxqynesyijgkfepokrnsfqneixfvgsdy.txt", contents: "some-content") {
					file(path: "dir/bhhivbryticrxrjssjtflvkxjsqyltawpjexixdfnzoxpoxtdheuhvqalteblsqspfeblfaayvrxejknhpezrxtwxmqzaxgtjdupwnwyosqbvypdwroozcyplzhdxrrvhpskmocmgtdnoeaecbyvpovpwdwpytdxwwedueyaxytxsnnnsfpfjtnlkrxwxtcikcocnkobvdxdqpbafqhmidqbrnhxlxqynesyijgkfepokrnsfqneixfvgsdy.txt") {
						sync
					}
				}
			}
		}`, nil)
	require.Error(t, err)
	requireErrOut(t, err, "File name length exceeds the maximum supported 255 characters")
}

func (DirectorySuite) TestHardlinkCopy(ctx context.Context, t *testctx.T) {
	getDirInodes := func(c *dagger.Client, t *testctx.T, dir *sdkcore.Directory, fileNames ...string) []string {
		t.Helper()
		ctr := sdkcore.NewQuery(c).Container().From(alpineImage).
			WithMountedDirectory("/src", dir).
			WithWorkdir("/src")

		var inodes []string
		for _, fileName := range fileNames {
			out, err := ctr.WithExec([]string{
				"stat", "-c", "%i", fileName,
			}).Stdout(t.Context())
			require.NoError(t, err)
			inodes = append(inodes, strings.TrimSpace(out))
		}
		return inodes
	}

	getFileInode := func(c *dagger.Client, t *testctx.T, f *sdkcore.File) string {
		t.Helper()
		ctr := sdkcore.NewQuery(c).Container().From(alpineImage).
			WithMountedFile("/src/file", f).
			WithWorkdir("/src")

		out, err := ctr.WithExec([]string{
			"stat", "-c", "%i", "file",
		}).Stdout(t.Context())
		require.NoError(t, err)
		return strings.TrimSpace(out)
	}

	t.Run("with directory", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		dirA := sdkcore.NewQuery(c).Directory().
			WithNewFile("fileA1", "contentA1").
			WithNewFile("fileA2", "contentA2").
			WithNewFile("common/f", "f").
			WithNewFile("common/a", "a")
		aRootInodes := getDirInodes(c, t, dirA, "fileA1", "fileA2")
		aCommonInodes := getDirInodes(c, t, dirA, "common/a")

		dirB := sdkcore.NewQuery(c).Directory().
			WithNewFile("fileB1", "contentB1").
			WithNewFile("fileB2", "contentB2").
			WithNewFile("subdir/fileB3", "contentB3").
			WithNewFile("extra/subdir/fileB4", "contentB4").
			WithNewFile("common/f", "f").
			WithNewFile("common/b", "b")
		bRootInodes := getDirInodes(c, t, dirB, "fileB1", "fileB2")
		bSubdirInodes := getDirInodes(c, t, dirB, "subdir/fileB3")
		bExtraSubdirInodes := getDirInodes(c, t, dirB, "extra/subdir/fileB4")
		bCommonInodes := getDirInodes(c, t, dirB, "common/b")
		bCommonFInodes := getDirInodes(c, t, dirB, "common/f")

		dirC := sdkcore.NewQuery(c).Directory().
			WithNewFile("fileC1", "contentC1").
			WithNewFile("fileC2", "contentC2").
			WithNewFile("subdir/fileC3", "contentC3")
		cRootInodes := getDirInodes(c, t, dirC, "fileC1", "fileC2")
		cSubdirInodes := getDirInodes(c, t, dirC, "subdir/fileC3")

		combinedDir := dirA.
			WithDirectory("/", dirB).
			WithDirectory("another/subdir", dirC)
		combinedRootInodes := getDirInodes(c, t, combinedDir,
			"fileA1", "fileA2",
			"fileB1", "fileB2",
		)
		combinedCommonInodes := getDirInodes(c, t, combinedDir,
			"common/a", "common/b",
		)
		combinedFInodes := getDirInodes(c, t, combinedDir,
			"common/f",
		)
		combinedSubdirInodes := getDirInodes(c, t, combinedDir,
			"subdir/fileB3",
		)
		combinedExtraSubdirInodes := getDirInodes(c, t, combinedDir,
			"extra/subdir/fileB4",
		)
		combinedCSubdirInodes := getDirInodes(c, t, combinedDir,
			"another/subdir/fileC1",
			"another/subdir/fileC2",
			"another/subdir/subdir/fileC3",
		)

		require.EqualValues(t, aRootInodes, combinedRootInodes[:2], "dirA root inodes should be preserved")
		require.EqualValues(t, bRootInodes, combinedRootInodes[2:4], "dirB root inodes should be preserved")
		require.EqualValues(t, aCommonInodes, combinedCommonInodes[:1], "dirA common inodes should be preserved")
		require.EqualValues(t, bCommonInodes, combinedCommonInodes[1:2], "dirB common inodes should be preserved")
		require.EqualValues(t, bCommonFInodes, combinedFInodes, "dirB common/f inode should be preserved")
		require.EqualValues(t, bSubdirInodes, combinedSubdirInodes, "dirB subdir inodes should be preserved")
		require.EqualValues(t, bExtraSubdirInodes, combinedExtraSubdirInodes, "dirB extra/subdir inodes should be preserved")
		require.EqualValues(t, cRootInodes, combinedCSubdirInodes[:2], "dirC root inodes should be preserved")
		require.EqualValues(t, cSubdirInodes, combinedCSubdirInodes[2:3], "dirC subdir inodes should be preserved")
	})

	t.Run("with file", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		dirA := sdkcore.NewQuery(c).Directory().
			WithNewFile("fileA1", "contentA1")
		aInodes := getDirInodes(c, t, dirA, "fileA1")

		f1 := sdkcore.NewQuery(c).File("f1", "contentF1")
		f1Inode := getFileInode(c, t, f1)

		f2 := sdkcore.NewQuery(c).File("f2", "contentF2")
		f2Inode := getFileInode(c, t, f2)

		combinedDir := dirA.
			WithFile("fileFromF1", f1).
			WithFile("subdir/fileFromF2", f2)
		combinedInodes := getDirInodes(c, t, combinedDir,
			"fileA1",
			"fileFromF1",
			"subdir/fileFromF2",
		)

		require.EqualValues(t, aInodes, combinedInodes[:1], "dirA inodes should be preserved")
		require.Equal(t, f1Inode, combinedInodes[1], "f1 inode should be preserved")
		require.Equal(t, f2Inode, combinedInodes[2], "f2 inode should be preserved")
	})
}

func (DirectorySuite) TestFallbackMerge(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	t.Run("dest path same as src selector", func(ctx context.Context, t *testctx.T) {
		// corner case where we need to use the fallback rather than direct merge
		srcDir := sdkcore.NewQuery(c).Directory().
			WithNewFile("/toplevel", "").
			WithNewFile("/dir/lowerlevel", "")
		srcSubdir := srcDir.Directory("/dir")

		mergedDir := sdkcore.NewQuery(c).Directory().WithDirectory("/dir", srcSubdir)
		_, err := mergedDir.File("/dir/lowerlevel").Contents(ctx)
		require.NoError(t, err)
		_, err = mergedDir.File("/toplevel").Contents(ctx)
		require.Error(t, err)
	})
}

func (DirectorySuite) TestSync(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	t.Run("empty", func(ctx context.Context, t *testctx.T) {
		dir, err := sdkcore.NewQuery(c).Directory().Sync(ctx)
		require.NoError(t, err)

		entries, err := dir.Entries(ctx)
		require.NoError(t, err)
		require.Empty(t, entries)
	})

	t.Run("triggers error", func(ctx context.Context, t *testctx.T) {
		_, err := sdkcore.NewQuery(c).Directory().Directory("/foo").Sync(ctx)
		require.Error(t, err)
		requireErrOut(t, err, "foo: no such file or directory")

		_, err = sdkcore.NewQuery(c).Container().From(alpineImage).Directory("/bar").Sync(ctx)
		require.Error(t, err)
		requireErrOut(t, err, "bar: no such file or directory")
	})

	t.Run("allows chaining", func(ctx context.Context, t *testctx.T) {
		dir, err := sdkcore.NewQuery(c).Directory().WithNewFile("foo", "bar").Sync(ctx)
		require.NoError(t, err)

		entries, err := dir.Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"foo"}, entries)
	})
}

func (DirectorySuite) TestGlob(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	srcDir := sdkcore.NewQuery(c).Directory().
		WithNewFile("main.go", "").
		WithNewFile("func.go", "").
		WithNewFile("test.md", "").
		WithNewFile("foo.txt", "").
		WithNewFile("README.txt", "").
		WithNewDirectory("/subdir").
		WithNewFile("/subdir/foo.txt", "").
		WithNewFile("/subdir/README.md", "").
		WithNewDirectory("/subdir2").
		WithNewDirectory("/subdir2/subsubdir").
		WithNewFile("/subdir2/baz.txt", "").
		WithNewFile("/subdir2/TESTING.md", "").
		WithNewFile("/subdir/subsubdir/package.json", "").
		WithNewFile("/subdir/subsubdir/index.mts", "").
		WithNewFile("/subdir/subsubdir/JS.md", "")

	srcSubDir := sdkcore.NewQuery(c).Directory().
		WithDirectory("foobar", srcDir).
		Directory("foobar")

	srcAbsDir := sdkcore.NewQuery(c).Directory().
		WithDirectory("/foo/bar", srcDir).
		Directory("/foo/bar")

	testCases := []struct {
		name string
		src  *sdkcore.Directory
	}{
		{
			name: "current directory",
			src:  srcDir,
		},
		{
			name: "sub directory",
			src:  srcSubDir,
		},
		{
			name: "absolute directory",
			src:  srcAbsDir,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			t.Run("include only markdown", func(ctx context.Context, t *testctx.T) {
				entries, err := tc.src.Glob(ctx, "*.md")

				require.NoError(t, err)
				require.ElementsMatch(t, entries, []string{"test.md"})
			})

			t.Run("recursive listing", func(ctx context.Context, t *testctx.T) {
				entries, err := tc.src.Glob(ctx, "**/*")

				require.NoError(t, err)
				require.ElementsMatch(t, entries, []string{
					"func.go", "main.go", "test.md", "foo.txt", "README.txt",
					"subdir/", "subdir/foo.txt", "subdir/README.md",
					"subdir2/", "subdir2/subsubdir/", "subdir2/baz.txt", "subdir2/TESTING.md",
					"subdir/subsubdir/", "subdir/subsubdir/package.json",
					"subdir/subsubdir/index.mts", "subdir/subsubdir/JS.md",
				})
			})

			t.Run("recursive that include only markdown", func(ctx context.Context, t *testctx.T) {
				entries, err := tc.src.Glob(ctx, "**/*.md")

				require.NoError(t, err)
				require.ElementsMatch(t, entries, []string{
					"test.md", "subdir/README.md",
					"subdir2/TESTING.md", "subdir/subsubdir/JS.md",
				})
			})

			t.Run("wildcard directory then trailing double star", func(ctx context.Context, t *testctx.T) {
				entries, err := tc.src.Glob(ctx, "subdir/*/**")

				require.NoError(t, err)
				require.ElementsMatch(t, entries, []string{
					"subdir/subsubdir/package.json", "subdir/subsubdir/index.mts", "subdir/subsubdir/JS.md",
				})
			})

			t.Run("recursive with complex pattern that include only markdown", func(ctx context.Context, t *testctx.T) {
				entries, err := tc.src.Glob(ctx, "subdir/**/*.md")

				require.NoError(t, err)
				require.ElementsMatch(t, entries, []string{
					"subdir/README.md", "subdir/subsubdir/JS.md",
				})
			})
		})
	}

	t.Run("recursive with directories in the pattern", func(ctx context.Context, t *testctx.T) {
		srcDir := sdkcore.NewQuery(c).Directory().
			WithNewFile("foo/bar.md/w.md", "").
			WithNewFile("foo/bar.md/x.go", "").
			WithNewFile("foo/baz.go/y.md", "").
			WithNewFile("foo/baz.go/z.go", "")

		entries, err := srcDir.Glob(ctx, "**/*.md")

		require.NoError(t, err)
		require.ElementsMatch(t, entries, []string{
			"foo/bar.md/",
			"foo/bar.md/w.md",
			"foo/baz.go/y.md",
		})
	})

	t.Run("sub directory in path", func(ctx context.Context, t *testctx.T) {
		srcDir := sdkcore.NewQuery(c).Directory().
			WithNewFile("foo/bar/x.md", "").
			WithNewFile("foo/bar/y.go", "")

		entries, err := srcDir.Directory("foo").Glob(ctx, "**/*.md")

		require.NoError(t, err)
		require.ElementsMatch(t, entries, []string{"bar/x.md"})
	})

	t.Run("empty sub directory", func(ctx context.Context, t *testctx.T) {
		entries, err := sdkcore.NewQuery(c).Directory().WithNewDirectory("foo").Glob(ctx, "**/*.md")
		require.NoError(t, err)
		require.Empty(t, entries)
	})

	t.Run("empty directory", func(ctx context.Context, t *testctx.T) {
		entries, err := sdkcore.NewQuery(c).Directory().Glob(ctx, "**/*")
		require.NoError(t, err)
		require.Empty(t, entries)
	})

	t.Run("directory doesn't exist", func(ctx context.Context, t *testctx.T) {
		_, err := sdkcore.NewQuery(c).Directory().Directory("foo").Glob(ctx, "**/*")
		requireErrOut(t, err, "foo: no such file or directory")
	})
}

func (DirectorySuite) TestDigest(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	t.Run("compute directory digest", func(ctx context.Context, t *testctx.T) {
		dir := sdkcore.NewQuery(c).Directory().WithNewFile("/foo.txt", "Hello, World!")

		digest, err := dir.Directory("/").Digest(ctx)
		require.NoError(t, err)
		require.Equal(t, "sha256:48ac4b4b73af8a75a3c77e9dc6211d89321c6ed4f13c6987c6837ac58645bd89", digest)
	})

	t.Run("directory digest with same contents should be same", func(ctx context.Context, t *testctx.T) {
		a := sdkcore.NewQuery(c).Directory().WithNewDirectory("a").WithNewFile("a/foo.txt", "Hello, World!")
		b := sdkcore.NewQuery(c).Directory().WithNewDirectory("b").WithNewFile("b/foo.txt", "Hello, World!")

		aDigest, err := a.Directory("a").Digest(ctx)
		require.NoError(t, err)
		bDigest, err := b.Directory("b").Digest(ctx)
		require.NoError(t, err)
		require.Equal(t, aDigest, bDigest)
	})

	t.Run("directory digest with different metadata should be different", func(ctx context.Context, t *testctx.T) {
		fileWithOverwrittenMetadata := sdkcore.NewQuery(c).Directory().WithNewFile("foo.txt", "Hello, World!", sdkcore.DirectoryWithNewFileOpts{
			Permissions: 0777,
		}).File("foo.txt")
		fileWithDefaultMetadata := sdkcore.NewQuery(c).Directory().WithNewFile("foo.txt", "Hello, World!").File("foo.txt")

		digestFileWithOverwrittenMetadata, err := fileWithOverwrittenMetadata.Digest(ctx)
		require.NoError(t, err)

		digestFileWithDefaultMetadata, err := fileWithDefaultMetadata.Digest(ctx)
		require.NoError(t, err)

		require.NotEqual(t, digestFileWithOverwrittenMetadata, digestFileWithDefaultMetadata)
	})

	t.Run("scratch directory", func(ctx context.Context, t *testctx.T) {
		dir := sdkcore.NewQuery(c).Directory()

		digest, err := dir.Digest(ctx)
		require.NoError(t, err)
		require.Equal(t, "sha256:0e5db88383bce812f795689f5318a2b2f4fde740ef31c2a2365a46368aafddd2", digest)
	})
}

// A directory read at a subpath and a directory holding the same files at its
// root are keyed by content, and both keys must say where each is rooted:
// otherwise the cache treats them as one, and a call on one returns the
// other's result, rooted elsewhere.
func (DirectorySuite) TestContentKeyCoversRoot(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	q := sdkcore.NewQuery(c)
	daemon, url := gitService(ctx, t, c, q.Directory().WithNewFile("pkg/a.txt", rand.Text()))
	ws := q.Git(url, sdkcore.GitOpts{ExperimentalServiceHost: daemon}).Head().AsWorkspace()
	// A Git workspace's root is keyed by content, and so is a subdirectory read
	// from it.
	atSubpath := ws.Directory("/").Directory("pkg")
	// A filtered read that drops nothing copies the same files into a
	// directory of their own, rooted at /.
	atRoot := ws.Directory("pkg", sdkcore.WorkspaceDirectoryOpts{Exclude: []string{"**/.git"}, Gitignore: true})

	name, err := atSubpath.WithNewFile("b.txt", "b").Name(ctx)
	require.NoError(t, err)
	require.Equal(t, "pkg/", name)

	name, err = atRoot.WithNewFile("b.txt", "b").Name(ctx)
	require.NoError(t, err)
	require.Equal(t, "/", name)
}

// Two directories rooted at / that hold the same files are one result,
// however they were made: here a copy of a host directory, and a copy of a
// subdirectory of a copy of another one.
func (DirectorySuite) TestContentKeyAtRootIsItsFiles(ctx context.Context, t *testctx.T) {
	contents := rand.Text()
	flat, nested := t.TempDir(), t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(flat, "f"), []byte(contents), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(nested, "a"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(nested, "a", "f"), []byte(contents), 0o644))
	c := connect(ctx, t)
	q := sdkcore.NewQuery(c)
	whole := sdkcore.DirectoryFilterOpts{Exclude: []string{"absent"}}
	run := func(src *sdkcore.Directory) string {
		out, err := q.Container().From(alpineImage).
			WithMountedDirectory("/src", src).
			WithExec([]string{"cat", "/proc/sys/kernel/random/uuid"}).
			Stdout(ctx)
		require.NoError(t, err)
		return out
	}
	require.Equal(t,
		run(q.Host().Directory(flat).Filter(whole)),
		run(q.Host().Directory(nested).Filter(whole).Directory("a").Filter(whole)))
}

func (DirectorySuite) TestDirectoryName(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	t.Run("empty directory name", func(ctx context.Context, t *testctx.T) {
		name, err := sdkcore.NewQuery(c).Directory().Name(ctx)
		require.NoError(t, err)
		require.Equal(t, "/", name)
	})

	t.Run("not found directory", func(ctx context.Context, t *testctx.T) {
		_, err := sdkcore.NewQuery(c).Directory().Directory("foo").Name(ctx)
		requireErrOut(t, err, "foo: no such file or directory")
	})

	t.Run("not found file displays full path in error", func(ctx context.Context, t *testctx.T) {
		_, err := sdkcore.NewQuery(c).Directory().Directory("keep/../this").Name(ctx)
		requireErrOut(t, err, "keep/../this: no such file or directory")
	})

	t.Run("structured directory", func(ctx context.Context, t *testctx.T) {
		dir := sdkcore.NewQuery(c).Directory().WithDirectory("nested", sdkcore.NewQuery(c).Directory()).WithDirectory("very/nested", sdkcore.NewQuery(c).Directory())

		t.Run("root directory", func(ctx context.Context, t *testctx.T) {
			rootName, err := dir.Name(ctx)
			require.NoError(t, err)
			require.Equal(t, "/", rootName)
		})

		t.Run("nested directory", func(ctx context.Context, t *testctx.T) {
			nestedName, err := dir.Directory("nested").Name(ctx)
			require.NoError(t, err)
			require.Equal(t, "nested/", nestedName)
		})

		t.Run("very nested directory", func(ctx context.Context, t *testctx.T) {
			veryNestedName, err := dir.Directory("very/nested").Name(ctx)
			require.NoError(t, err)
			require.Equal(t, "nested/", veryNestedName)
		})
	})

	t.Run("git directory", func(ctx context.Context, t *testctx.T) {
		// Pin the commit explicitly: a git URL fragment is not honored by .Head()
		// (which tracks the live default branch), and .dagger no longer exists there.
		dir := sdkcore.NewQuery(c).Git("https://github.com/dagger/dagger").Commit("ee32df913f57c876e067bd5ecc159561510b6f50").Tree()

		t.Run("root directory", func(ctx context.Context, t *testctx.T) {
			rootName, err := dir.Name(ctx)
			require.NoError(t, err)
			require.Equal(t, "/", rootName)
		})

		t.Run("nested hidden directory", func(ctx context.Context, t *testctx.T) {
			nestedName, err := dir.Directory(".dagger").Name(ctx)
			require.NoError(t, err)
			require.Equal(t, ".dagger/", nestedName)
		})

		t.Run("nested directory", func(ctx context.Context, t *testctx.T) {
			nestedName, err := dir.Directory("sdk").Directory("go").Name(ctx)
			require.NoError(t, err)
			require.Equal(t, "go/", nestedName)
		})
	})
}

func (DirectorySuite) TestPatch(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	t.Run("onConflict LEAVE_CONFLICT_MARKERS", func(ctx context.Context, t *testctx.T) {
		// The patch expects "Hello, World!" in hello.txt, but the content has
		// drifted; other.txt still matches. This is the session-resume shape:
		// a recorded patch reapplied against files that moved on.
		dir := sdkcore.NewQuery(c).Directory().
			WithNewFile("hello.txt", "Hello, Drifted!\n").
			WithNewFile("other.txt", "unchanged\n")

		patch := `--- a/hello.txt
+++ b/hello.txt
@@ -1 +1 @@
-Hello, World!
+Hello, Dagger!
--- a/other.txt
+++ b/other.txt
@@ -1 +1 @@
-unchanged
+updated
`

		// The default (FAIL) rejects the whole patch on the drifted hunk.
		_, err := dir.WithPatch(patch).Sync(ctx)
		require.Error(t, err)

		// LEAVE_CONFLICT_MARKERS applies what fits and marks what doesn't.
		patched := dir.WithPatch(patch, sdkcore.DirectoryWithPatchOpts{
			OnConflict: sdkcore.PatchConflictLeaveConflictMarkers,
		})
		content, err := patched.File("hello.txt").Contents(ctx)
		require.NoError(t, err)
		require.Contains(t, content, "<<<<<<< workspace")
		require.Contains(t, content, "Hello, Dagger!")
		require.Contains(t, content, "Hello, Drifted!")
		require.Contains(t, content, ">>>>>>> patch")

		other, err := patched.File("other.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "updated\n", other)
	})

	t.Run("basic patch application", func(ctx context.Context, t *testctx.T) {
		// Create a directory with a simple file
		dir := sdkcore.NewQuery(c).Directory().
			WithNewFile("hello.txt", "Hello, World!\n")

		// Create a patch that modifies the file
		patch := `--- a/hello.txt
+++ b/hello.txt
@@ -1 +1 @@
-Hello, World!
+Hello, Dagger!
`

		// Apply the patch
		patchedDir := dir.WithPatch(patch)

		// Verify the patch was applied
		content, err := patchedDir.File("hello.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "Hello, Dagger!\n", content)
	})

	t.Run("patching a subdirectory", func(ctx context.Context, t *testctx.T) {
		// Create a directory with a simple file
		dir := sdkcore.NewQuery(c).Directory().
			WithNewFile("sub/hello.txt", "Hello, World!\n").
			Directory("sub")

		// Create a patch that modifies the file
		patch := `--- a/hello.txt
+++ b/hello.txt
@@ -1 +1 @@
-Hello, World!
+Hello, Dagger!
`

		// Apply the patch
		patchedDir := dir.WithPatch(patch)

		// Verify the patch was applied
		content, err := patchedDir.File("hello.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "Hello, Dagger!\n", content)
	})

	t.Run("patch adding new file", func(ctx context.Context, t *testctx.T) {
		// Start with an empty directory
		dir := sdkcore.NewQuery(c).Directory()

		// Create a patch that adds a new file
		patch := `--- /dev/null
+++ b/newfile.txt
@@ -0,0 +1 @@
+This is a new file!
`

		// Apply the patch
		patchedDir := dir.WithPatch(patch)

		// Verify the new file was created
		content, err := patchedDir.File("newfile.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "This is a new file!\n", content)
	})

	t.Run("patch deleting file", func(ctx context.Context, t *testctx.T) {
		// Create a directory with a file to delete
		dir := sdkcore.NewQuery(c).Directory().
			WithNewFile("delete-me.txt", "This file will be deleted\n").
			WithNewFile("keep-me.txt", "This file will be kept\n")

		// Create a patch that deletes the file
		patch := `--- a/delete-me.txt
+++ /dev/null
@@ -1 +0,0 @@
-This file will be deleted
`

		// Apply the patch
		patchedDir := dir.WithPatch(patch)

		// Verify the file was deleted
		ents, err := patchedDir.Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"keep-me.txt"}, ents)
	})

	t.Run("multiple file patch", func(ctx context.Context, t *testctx.T) {
		// Create a directory with multiple files
		dir := sdkcore.NewQuery(c).Directory().
			WithNewFile("file1.txt", "Content 1\n").
			WithNewFile("file2.txt", "Content 2\n")

		// Create a patch that modifies both files
		patch := `--- a/file1.txt
+++ b/file1.txt
@@ -1 +1 @@
-Content 1
+Modified Content 1
--- a/file2.txt
+++ b/file2.txt
@@ -1 +1 @@
-Content 2
+Modified Content 2
`

		// Apply the patch
		patchedDir := dir.WithPatch(patch)

		// Verify both files were modified
		content1, err := patchedDir.File("file1.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "Modified Content 1\n", content1)

		content2, err := patchedDir.File("file2.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "Modified Content 2\n", content2)
	})

	t.Run("empty patch", func(ctx context.Context, t *testctx.T) {
		dir := sdkcore.NewQuery(c).Directory().
			WithNewFile("test.txt", "test content")

		// Create an empty patch
		invalidPatch := ""

		// Apply the empty patch and expect no error
		_, err := dir.WithPatch(invalidPatch).Sync(ctx)
		require.NoError(t, err)
	})

	t.Run("bad patch application", func(ctx context.Context, t *testctx.T) {
		// Create a directory with a simple file
		dir := sdkcore.NewQuery(c).Directory().
			WithNewFile("hello.txt", "Hello, World!\n")

		// Create a patch that is looking for the wrong content
		invalidPatch := `--- a/hello.txt
+++ b/hello.txt
@@ -1 +1 @@
-Goodbye, World!
+Hello, Dagger!
`

		// Apply the invalid patch and expect an error
		_, err := dir.WithPatch(invalidPatch).Sync(ctx)
		require.Error(t, err)
	})
}

func (DirectorySuite) TestPatchFileLargerThanMaxFileContentsSize(ctx context.Context, t *testctx.T) {
	// Regression: WithPatchFile should not require loading patch contents into memory.
	// A patch larger than MaxFileContentsSize must still apply successfully.
	c := connect(ctx, t)
	largeFile := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{
			"sh",
			"-c",
			fmt.Sprintf("head -c %d /dev/zero | tr '\\000' 'a' > /large.txt", engineutil.MaxFileContentsSize+1),
		}).
		File("/large.txt")

	patchFile := sdkcore.NewQuery(c).Directory().
		WithFile("large.txt", largeFile).
		Changes(sdkcore.NewQuery(c).Directory()).
		AsPatch()

	patchSize, err := patchFile.Size(ctx)
	require.NoError(t, err)
	require.Greater(t, patchSize, engineutil.MaxFileContentsSize)

	patchID, err := patchFile.ID(ctx)
	require.NoError(t, err)

	loadedPatch := sdkcore.Ref[*sdkcore.File](sdkcore.NewQuery(c), patchID)
	loadedPatchID, err := loadedPatch.ID(ctx)
	require.NoError(t, err)
	require.Equal(t, patchID, loadedPatchID)

	loadedPatchSize, err := loadedPatch.Size(ctx)
	require.NoError(t, err)
	require.Equal(t, patchSize, loadedPatchSize)

	patchedDir := sdkcore.NewQuery(c).Directory().WithPatchFile(loadedPatch)
	_, err = patchedDir.Sync(ctx)
	require.NoError(t, err)

	size, err := patchedDir.File("large.txt").Size(ctx)
	require.NoError(t, err)
	require.Equal(t, engineutil.MaxFileContentsSize+1, size)
}

func (DirectorySuite) TestSearch(ctx context.Context, t *testctx.T) {
	t.Run("literal search", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		dir := sdkcore.NewQuery(c).Directory().
			WithNewFile("file1.txt", "Hello, World!\nThis is a test file.\nWorld is great.").
			WithNewFile("file2.txt", "Hello, Dagger!\nThis is another test file.").
			WithNewFile("subdir/file3.txt", "Hello from subdirectory!\nWorld tour.")

		results, err := dir.Search(ctx, "World")
		require.NoError(t, err)

		// Collect all matches to check they're all present (order doesn't matter)
		var matches []string
		for _, result := range results {
			filePath, err := result.FilePath(ctx)
			require.NoError(t, err)
			lineNumber, err := result.LineNumber(ctx)
			require.NoError(t, err)
			absoluteOffset, err := result.AbsoluteOffset(ctx)
			require.NoError(t, err)
			matchedText, err := result.MatchedLines(ctx)
			require.NoError(t, err)
			submatches, err := result.Submatches(ctx)
			require.NoError(t, err)

			// Verify AbsoluteOffset is reasonable (non-negative)
			require.GreaterOrEqual(t, absoluteOffset, 0)

			// Verify we have at least one submatch for each result
			require.NotEmpty(t, submatches)

			// Verify submatch structure
			for _, submatch := range submatches {
				submatchText, err := submatch.Text(ctx)
				require.NoError(t, err)
				start, err := submatch.Start(ctx)
				require.NoError(t, err)
				end, err := submatch.End(ctx)
				require.NoError(t, err)

				require.NotEmpty(t, submatchText)
				require.GreaterOrEqual(t, start, 0)
				require.Equal(t, len("World"), end-start)
				require.Equal(t, "World", submatchText)
			}

			matches = append(matches, fmt.Sprintf("%s:%d:%s", filePath, lineNumber, matchedText))
		}

		// Check that we have all expected matches
		require.Contains(t, matches, "file1.txt:1:Hello, World!\n")
		require.Contains(t, matches, "file1.txt:3:World is great.")
		require.Contains(t, matches, "subdir/file3.txt:2:World tour.")
	})

	t.Run("search beginning with hyphen", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		dir := sdkcore.NewQuery(c).Directory().
			WithNewFile("file1.txt", "Hello, World!\nThis is a --test-- file.\nWorld is great.").
			WithNewFile("file2.txt", "Hello, Dagger!\nThis is another test file.").
			WithNewFile("subdir/file3.txt", "Hello from subdirectory!\nWorld tour.")

		results, err := dir.Search(ctx, "-test")
		require.NoError(t, err)

		// Collect all matches to check they're all present (order doesn't matter)
		var matches []string
		for _, result := range results {
			filePath, err := result.FilePath(ctx)
			require.NoError(t, err)
			lineNumber, err := result.LineNumber(ctx)
			require.NoError(t, err)
			absoluteOffset, err := result.AbsoluteOffset(ctx)
			require.NoError(t, err)
			matchedText, err := result.MatchedLines(ctx)
			require.NoError(t, err)
			submatches, err := result.Submatches(ctx)
			require.NoError(t, err)

			// Verify AbsoluteOffset is reasonable (non-negative)
			require.GreaterOrEqual(t, absoluteOffset, 0)

			// Verify we have at least one submatch for each result
			require.NotEmpty(t, submatches)

			// Verify submatch structure
			for _, submatch := range submatches {
				submatchText, err := submatch.Text(ctx)
				require.NoError(t, err)
				start, err := submatch.Start(ctx)
				require.NoError(t, err)
				end, err := submatch.End(ctx)
				require.NoError(t, err)

				require.NotEmpty(t, submatchText)
				require.GreaterOrEqual(t, start, 0)
				require.Equal(t, len("-test"), end-start)
				require.Equal(t, "-test", submatchText)
			}

			matches = append(matches, fmt.Sprintf("%s:%d:%s", filePath, lineNumber, matchedText))
		}

		// Check that we have all expected matches
		require.Contains(t, matches, "file1.txt:2:This is a --test-- file.\n")
	})

	t.Run("files-only search", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		dir := sdkcore.NewQuery(c).Directory().
			WithNewFile("file1.txt", "Hello, World!\nThis is a test file.\nWorld is great.").
			WithNewFile("file2.txt", "Hello, Dagger!\nThis is another test file.").
			WithNewFile("subdir/file3.txt", "Hello from subdirectory!\nWorld tour.")

		results, err := dir.Search(ctx, "World", sdkcore.DirectorySearchOpts{
			FilesOnly: true,
		})
		require.NoError(t, err)

		// Collect all matches to check they're all present (order doesn't matter)
		var matches []string
		for _, result := range results {
			filePath, err := result.FilePath(ctx)
			require.NoError(t, err)
			lineNumber, err := result.LineNumber(ctx)
			require.NoError(t, err)
			require.Zero(t, lineNumber)
			matchedText, err := result.MatchedLines(ctx)
			require.NoError(t, err)
			require.Empty(t, matchedText)
			matches = append(matches, filePath)
		}

		// Check that we have all expected matches
		require.ElementsMatch(t, matches, []string{"file1.txt", "subdir/file3.txt"})
	})

	t.Run("limiting results", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		dir := sdkcore.NewQuery(c).Directory().
			WithNewFile("file1.txt", "Hello, World!\nThis is a test file.\nWorld is great.").
			WithNewFile("file2.txt", "Hello, Dagger!\nThis is another test file.").
			WithNewFile("file3.txt", "Hello, Dagger!\nThis is another test file.").
			WithNewFile("file4.txt", "Hello, Dagger!\nThis is another test file.").
			WithNewFile("file5.txt", "Hello, Dagger!\nThis is another test file.").
			WithNewFile("file6.txt", "Hello, Dagger!\nThis is another test file.").
			WithNewFile("file7.txt", "Hello, Dagger!\nThis is another test file.").
			WithNewFile("subdir/file3.txt", "Hello from subdirectory!\nWorld tour.")

		results, err := dir.Search(ctx, "another", sdkcore.DirectorySearchOpts{
			Limit: 3,
		})
		require.NoError(t, err)

		// Collect all matches to check they're all present (order doesn't matter)
		var matches []string
		for _, result := range results {
			filePath, err := result.FilePath(ctx)
			require.NoError(t, err)
			lineNumber, err := result.LineNumber(ctx)
			require.NoError(t, err)
			absoluteOffset, err := result.AbsoluteOffset(ctx)
			require.NoError(t, err)
			matchedText, err := result.MatchedLines(ctx)
			require.NoError(t, err)
			submatches, err := result.Submatches(ctx)
			require.NoError(t, err)

			// Verify AbsoluteOffset is reasonable (non-negative)
			require.GreaterOrEqual(t, absoluteOffset, 0)

			// Verify we have at least one submatch for each result
			require.NotEmpty(t, submatches)

			// Verify submatch structure
			for _, submatch := range submatches {
				submatchText, err := submatch.Text(ctx)
				require.NoError(t, err)
				start, err := submatch.Start(ctx)
				require.NoError(t, err)
				end, err := submatch.End(ctx)
				require.NoError(t, err)

				require.NotEmpty(t, submatchText)
				require.GreaterOrEqual(t, start, 0)
				require.Equal(t, len("another"), end-start)
				require.Equal(t, "another", submatchText)
			}

			matches = append(matches, fmt.Sprintf("%s:%d:%s", filePath, lineNumber, matchedText))
		}

		// Check that we have all expected matches
		// Check that we get exactly 3 matches from the possible files
		require.Len(t, matches, 3)

		// Define all possible matches since order is not stable
		possibleMatches := []string{
			"file2.txt:2:This is another test file.",
			"file3.txt:2:This is another test file.",
			"file4.txt:2:This is another test file.",
			"file5.txt:2:This is another test file.",
			"file6.txt:2:This is another test file.",
			"file7.txt:2:This is another test file.",
		}

		// Verify that all 3 matches are from the possible set and are distinct
		matchSet := make(map[string]bool)
		for _, match := range matches {
			require.Contains(t, possibleMatches, match, "unexpected match: %s", match)
			require.False(t, matchSet[match], "duplicate match: %s", match)
			matchSet[match] = true
		}
	})

	t.Run("regex search", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		dir := sdkcore.NewQuery(c).Directory().
			WithNewFile("main.go", "package main\n\nfunc main() {\n\tfmt.Println(\"hello\")\n}").
			WithNewFile("test.go", "package main\n\nfunc TestSomething() {\n\t// test code\n}").
			WithNewFile("lib/helper.go", "package lib\n\nfunc Helper() string {\n\treturn \"help\"\n}")

		// Search for function definitions
		results, err := dir.Search(ctx, `func \w+\(\)`)
		require.NoError(t, err)
		require.Len(t, results, 3)

		// Collect all matches to check they're all present
		var matches []string
		for _, result := range results {
			filePath, err := result.FilePath(ctx)
			require.NoError(t, err)
			lineNumber, err := result.LineNumber(ctx)
			require.NoError(t, err)
			absoluteOffset, err := result.AbsoluteOffset(ctx)
			require.NoError(t, err)
			matchedText, err := result.MatchedLines(ctx)
			require.NoError(t, err)
			submatches, err := result.Submatches(ctx)
			require.NoError(t, err)

			// Verify AbsoluteOffset is reasonable (non-negative)
			require.GreaterOrEqual(t, absoluteOffset, 0)

			// Verify we have at least one submatch for each result
			require.NotEmpty(t, submatches)

			// Verify submatch structure for regex - should match "func <name>()"
			for _, submatch := range submatches {
				submatchText, err := submatch.Text(ctx)
				require.NoError(t, err)
				start, err := submatch.Start(ctx)
				require.NoError(t, err)
				end, err := submatch.End(ctx)
				require.NoError(t, err)

				require.NotEmpty(t, submatchText)
				require.GreaterOrEqual(t, start, 0)
				require.Equal(t, len(submatchText), end-start)
				require.Regexp(t, `func \w+\(\)`, submatchText)
			}

			matches = append(matches, fmt.Sprintf("%s:%d:%s", filePath, lineNumber, matchedText))
		}

		// Check that we have all expected matches (order doesn't matter)
		// Note: matches may have trailing newlines, so we use partial matches
		require.Contains(t, matches, "main.go:3:func main() {\n")
		require.Contains(t, matches, "test.go:3:func TestSomething() {\n")
		require.Contains(t, matches, "lib/helper.go:3:func Helper() string {\n")
	})

	t.Run("multiline search", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		dir := sdkcore.NewQuery(c).Directory().
			WithNewFile("dir/code.go", `package main

import "fmt"

func main() {
	name := "Alice"
	age := 30
	fmt.Printf("Name: %s, Age: %d\n", name, age)
}

func another() {
	name := "Alice"
	age := 50
	fmt.Printf("Name: %s, Age: %d\n", name, age)
}`)

		// Search for variable assignments
		results, err := dir.Search(ctx, ":= \"Alice\"\n\tage", sdkcore.DirectorySearchOpts{Multiline: true})
		require.NoError(t, err)
		require.NotEmpty(t, results)

		// Check that we have the expected variable assignments
		var matches []string
		for _, result := range results {
			filePath, err := result.FilePath(ctx)
			require.NoError(t, err)
			lineNumber, err := result.LineNumber(ctx)
			require.NoError(t, err)
			matchedText, err := result.MatchedLines(ctx)
			require.NoError(t, err)
			matches = append(matches, fmt.Sprintf("%s:%d:%s", filePath, lineNumber, matchedText))
		}

		// Check for the specific assignments we expect (may have different formatting)
		require.Contains(t, matches, "dir/code.go:6:\tname := \"Alice\"\n\tage := 30\n")
		require.Contains(t, matches, "dir/code.go:12:\tname := \"Alice\"\n\tage := 50\n")
	})

	t.Run("multiline regexp search", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		dir := sdkcore.NewQuery(c).Directory().
			WithNewFile("dir/code.go", `package main

import "fmt"

func main() {
	name := "Alice"
	age := 30
	fmt.Printf("Name: %s, Age: %d\n", name, age)
}

func another() {
	name := "Alice"
	age := 50
	fmt.Printf("Name: %s, Age: %d\n", name, age)
}`)

		// Search for variable assignments
		results, err := dir.Search(ctx, `:= ".*"\n\s+age`, sdkcore.DirectorySearchOpts{
			Multiline: true,
		})
		require.NoError(t, err)
		require.NotEmpty(t, results)

		// Check that we have the expected variable assignments
		var matches []string
		for _, result := range results {
			filePath, err := result.FilePath(ctx)
			require.NoError(t, err)
			lineNumber, err := result.LineNumber(ctx)
			require.NoError(t, err)
			matchedText, err := result.MatchedLines(ctx)
			require.NoError(t, err)
			matches = append(matches, fmt.Sprintf("%s:%d:%s", filePath, lineNumber, matchedText))
		}

		// Check for the specific assignments we expect (may have different formatting)
		require.Contains(t, matches, "dir/code.go:6:\tname := \"Alice\"\n\tage := 30\n")
		require.Contains(t, matches, "dir/code.go:12:\tname := \"Alice\"\n\tage := 50\n")
	})

	t.Run("empty directory", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		dir := sdkcore.NewQuery(c).Directory()

		results, err := dir.Search(ctx, "anything")
		require.NoError(t, err)
		require.Empty(t, results)
	})

	t.Run("no matches", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		dir := sdkcore.NewQuery(c).Directory().
			WithNewFile("file.txt", "Hello, World!")

		results, err := dir.Search(ctx, "nonexistent")
		require.NoError(t, err)
		require.Empty(t, results)
	})

	t.Run("search in subdirectory", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		dir := sdkcore.NewQuery(c).Directory().
			WithNewFile("root.txt", "Root content").
			WithNewFile("sub/file.txt", "Subdirectory content").
			WithNewFile("sub/deep/file.txt", "Deep subdirectory content")

		subdir := dir.Directory("sub")
		results, err := subdir.Search(ctx, "ubdirectory")
		require.NoError(t, err)
		require.Equal(t, len(results), 2)

		// Get all file paths
		var filePaths []string
		for _, result := range results {
			path, err := result.FilePath(ctx)
			require.NoError(t, err)
			filePaths = append(filePaths, path)
		}

		// Check that we have the expected files (order doesn't matter)
		require.Contains(t, filePaths, "file.txt")
		require.Contains(t, filePaths, "deep/file.txt")
	})

	t.Run("case sensitive search", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		dir := sdkcore.NewQuery(c).Directory().
			WithNewFile("file.txt", "Hello\nhello\nHELLO")

		results, err := dir.Search(ctx, "Hello")
		require.NoError(t, err)
		require.Len(t, results, 1)
		lineNumber0, err := results[0].LineNumber(ctx)
		require.NoError(t, err)
		require.Equal(t, 1, lineNumber0)
	})

	t.Run("case insensitive search", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		dir := sdkcore.NewQuery(c).Directory().
			WithNewFile("file.txt", "Hello\nhello\nHELLO")

		results, err := dir.Search(ctx, "hello", sdkcore.DirectorySearchOpts{
			Insensitive: true,
		})
		require.NoError(t, err)
		require.Len(t, results, 3)

		// Collect all line numbers to verify we got all matches
		var lineNumbers []int
		for _, result := range results {
			lineNumber, err := result.LineNumber(ctx)
			require.NoError(t, err)
			lineNumbers = append(lineNumbers, lineNumber)
		}
		require.ElementsMatch(t, []int{1, 2, 3}, lineNumbers)
	})

	t.Run("multiple matches in one file", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		dir := sdkcore.NewQuery(c).Directory().
			WithNewFile("code.go", `package main

import "fmt"

func main() {
	fmt.Println("Hello")
	fmt.Println("World")
}`)

		results, err := dir.Search(ctx, "fmt")
		require.NoError(t, err)
		require.Len(t, results, 3)

		lineNumber0, err := results[0].LineNumber(ctx)
		require.NoError(t, err)
		lineNumber1, err := results[1].LineNumber(ctx)
		require.NoError(t, err)
		lineNumber2, err := results[2].LineNumber(ctx)
		require.NoError(t, err)
		require.Equal(t, 3, lineNumber0)
		require.Equal(t, 6, lineNumber1)
		require.Equal(t, 7, lineNumber2)
	})

	t.Run("binary files are skipped", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		// Ripgrep detects binary files by NUL bytes; random data need not
		// contain one. Keep matching text after a deterministic binary marker.
		dir := sdkcore.NewQuery(c).Directory().
			WithNewFile("text.txt", "text content\n").
			WithNewFile("binary.bin", "\x00text content\n")

		results, err := dir.Search(ctx, "content")
		require.NoError(t, err)

		files := []string{}
		for _, result := range results {
			filePath, err := result.FilePath(ctx)
			require.NoError(t, err)
			files = append(files, filePath)
		}
		require.Equal(t, []string{"text.txt"}, files)
	})

	t.Run("skip hidden files", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		dir := sdkcore.NewQuery(c).Directory().
			WithNewFile("visible.txt", "content with target").
			WithNewFile(".hidden.txt", "content with target").
			WithNewFile("subdir/.hidden2.txt", "content with target")

		t.Run("default behavior includes hidden files", func(ctx context.Context, t *testctx.T) {
			results, err := dir.Search(ctx, "target")
			require.NoError(t, err)

			var filePaths []string
			for _, result := range results {
				path, err := result.FilePath(ctx)
				require.NoError(t, err)
				filePaths = append(filePaths, path)
			}
			// Default should include hidden files
			require.Contains(t, filePaths, "visible.txt")
			require.Contains(t, filePaths, ".hidden.txt")
			require.Contains(t, filePaths, "subdir/.hidden2.txt")
		})

		t.Run("skipHidden excludes hidden files", func(ctx context.Context, t *testctx.T) {
			results, err := dir.Search(ctx, "target", sdkcore.DirectorySearchOpts{
				SkipHidden: true,
			})
			require.NoError(t, err)

			var filePaths []string
			for _, result := range results {
				path, err := result.FilePath(ctx)
				require.NoError(t, err)
				filePaths = append(filePaths, path)
			}
			// Should only include visible files
			require.Contains(t, filePaths, "visible.txt")
			require.NotContains(t, filePaths, ".hidden.txt")
			require.NotContains(t, filePaths, "subdir/.hidden2.txt")
		})
	})

	t.Run("skip ignored files", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		dir := sdkcore.NewQuery(c).Directory().
			WithNewFile("tracked.txt", "content with target").
			WithNewFile("ignored.log", "content with target").
			WithNewFile("build/output.bin", "content with target").
			WithNewFile(".rgignore", "*.log\nbuild/")

		t.Run("default behavior includes ignored files", func(ctx context.Context, t *testctx.T) {
			results, err := dir.Search(ctx, "target")
			require.NoError(t, err)

			var filePaths []string
			for _, result := range results {
				path, err := result.FilePath(ctx)
				require.NoError(t, err)
				filePaths = append(filePaths, path)
			}
			// Default should include ignored files
			require.Contains(t, filePaths, "tracked.txt")
			require.Contains(t, filePaths, "ignored.log")
			require.Contains(t, filePaths, "build/output.bin")
		})

		t.Run("skipIgnored respects rgignore", func(ctx context.Context, t *testctx.T) {
			results, err := dir.Search(ctx, "target", sdkcore.DirectorySearchOpts{
				SkipIgnored: true,
			})
			require.NoError(t, err)

			var filePaths []string
			for _, result := range results {
				path, err := result.FilePath(ctx)
				require.NoError(t, err)
				filePaths = append(filePaths, path)
			}
			// Should only include tracked files
			require.Contains(t, filePaths, "tracked.txt")
			require.NotContains(t, filePaths, "ignored.log")
			require.NotContains(t, filePaths, "build/output.bin")
		})
	})

	t.Run("globs option", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		dir := sdkcore.NewQuery(c).Directory().
			WithNewFile("main.go", "package main\nfunc main() { fmt.Println(\"hello\") }").
			WithNewFile("test.go", "package main\nfunc TestSomething() { /* test code */ }").
			WithNewFile("README.md", "# Project\nThis is a documentation file").
			WithNewFile("config.yaml", "version: 1\nname: test-project").
			WithNewFile("lib/helper.go", "package lib\nfunc Helper() string { return \"help\" }")

		t.Run("single glob pattern", func(ctx context.Context, t *testctx.T) {
			// Search for "func" only in .go files
			results, err := dir.Search(ctx, "func", sdkcore.DirectorySearchOpts{
				Globs: []string{"*.go"},
			})
			require.NoError(t, err)
			require.Len(t, results, 3) // main(), TestSomething(), Helper()

			// Verify all results are from .go files
			for _, result := range results {
				filePath, err := result.FilePath(ctx)
				require.NoError(t, err)
				require.True(t, strings.HasSuffix(filePath, ".go"), "Expected .go file, got: %s", filePath)
			}
		})

		t.Run("multiple glob patterns", func(ctx context.Context, t *testctx.T) {
			// Search for "test" in both .go and .md files
			results, err := dir.Search(ctx, "test", sdkcore.DirectorySearchOpts{
				Globs: []string{"*.go", "*.md"},
			})
			require.NoError(t, err)
			// Only test.go contains "test" (TestSomething function) - README.md doesn't contain "test"
			require.Len(t, results, 1)

			result := results[0]
			filePath, err := result.FilePath(ctx)
			require.NoError(t, err)
			require.Equal(t, "test.go", filePath)
		})

		t.Run("glob with subdirectories", func(ctx context.Context, t *testctx.T) {
			// Search for "func" in all .go files, including subdirectories
			results, err := dir.Search(ctx, "func", sdkcore.DirectorySearchOpts{
				Globs: []string{"**/*.go"},
			})
			require.NoError(t, err)
			require.Len(t, results, 3) // main(), TestSomething(), Helper()

			var filePaths []string
			for _, result := range results {
				filePath, err := result.FilePath(ctx)
				require.NoError(t, err)
				filePaths = append(filePaths, filePath)
			}
			require.Contains(t, filePaths, "main.go")
			require.Contains(t, filePaths, "test.go")
			require.Contains(t, filePaths, "lib/helper.go")
		})

		t.Run("glob with no matches", func(ctx context.Context, t *testctx.T) {
			// Search for a pattern that exists in files but not in the files matching the glob
			results, err := dir.Search(ctx, "main", sdkcore.DirectorySearchOpts{
				Globs: []string{"*.md", "*.yaml"}, // Only search in markdown and yaml files where "main" doesn't appear
			})
			require.NoError(t, err)
			require.Empty(t, results)
		})
	})

	t.Run("paths option", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		dir := sdkcore.NewQuery(c).Directory().
			WithNewFile("src/main.go", "package main\nfunc main() { fmt.Println(\"hello world\") }").
			WithNewFile("src/helper.go", "package main\nfunc Helper() { return \"world peace\" }").
			WithNewFile("tests/main_test.go", "package main\nfunc TestMain() { /* world testing */ }").
			WithNewFile("docs/README.md", "# Project\nHello world documentation").
			WithNewFile("config/app.yaml", "name: world-app\nversion: 1.0").
			WithNewFile("etc/passwd", "root:world passwd").
			WithSymlink("/etc", "symlink")

		t.Run("single path", func(ctx context.Context, t *testctx.T) {
			// Search for "world" only in src directory
			results, err := dir.Search(ctx, "world", sdkcore.DirectorySearchOpts{
				Paths: []string{"src"},
			})
			require.NoError(t, err)
			require.Len(t, results, 2) // "hello world" and "world peace"

			// Verify all results are from src directory
			for _, result := range results {
				filePath, err := result.FilePath(ctx)
				require.NoError(t, err)
				require.True(t, strings.HasPrefix(filePath, "src/"), "Expected src/ path, got: %s", filePath)
			}
		})

		t.Run("multiple paths", func(ctx context.Context, t *testctx.T) {
			// Search for "world" in both src and docs directories
			results, err := dir.Search(ctx, "world", sdkcore.DirectorySearchOpts{
				Paths: []string{"src", "docs"},
			})
			require.NoError(t, err)
			require.Len(t, results, 3) // src/main.go, src/helper.go, docs/README.md

			var filePaths []string
			for _, result := range results {
				filePath, err := result.FilePath(ctx)
				require.NoError(t, err)
				filePaths = append(filePaths, filePath)
				// Should be in src or docs directory
				require.True(t,
					strings.HasPrefix(filePath, "src/") || strings.HasPrefix(filePath, "docs/"),
					"Expected src/ or docs/ path, got: %s", filePath)
			}
			// config/ and tests/ should be excluded
			for _, path := range filePaths {
				require.False(t, strings.HasPrefix(path, "config/"))
				require.False(t, strings.HasPrefix(path, "tests/"))
			}
		})

		t.Run("specific file path", func(ctx context.Context, t *testctx.T) {
			// Search for "main" in a specific file
			results, err := dir.Search(ctx, "main", sdkcore.DirectorySearchOpts{
				Paths: []string{"src/main.go"},
			})
			require.NoError(t, err)
			require.Len(t, results, 2) // "package main" and "func main"

			// Verify all results are from the specific file
			for _, result := range results {
				filePath, err := result.FilePath(ctx)
				require.NoError(t, err)
				require.Equal(t, "src/main.go", filePath)
			}
		})

		t.Run("path with no matches", func(ctx context.Context, t *testctx.T) {
			// Search for non-existent pattern in existing directory
			results, err := dir.Search(ctx, "nonexistent-pattern", sdkcore.DirectorySearchOpts{
				Paths: []string{"src"},
			})
			require.NoError(t, err)
			require.Empty(t, results)
		})

		t.Run("normalizes absolute paths", func(ctx context.Context, t *testctx.T) {
			// Test that absolute paths are treated as relative to the directory
			results, err := dir.Search(ctx, "world", sdkcore.DirectorySearchOpts{
				Paths: []string{"/src"},
			})
			require.NoError(t, err)
			require.Len(t, results, 2) // Should find results in src directory

			// Verify all results are from src directory
			for _, result := range results {
				filePath, err := result.FilePath(ctx)
				require.NoError(t, err)
				require.True(t, strings.HasPrefix(filePath, "src/"), "Expected src/ path, got: %s", filePath)
			}
		})

		t.Run("keeps symlinks within the directory", func(ctx context.Context, t *testctx.T) {
			// Test that symlinks are resolved within the directory
			results, err := dir.Search(ctx, "root", sdkcore.DirectorySearchOpts{
				Paths: []string{"symlink"},
			})
			require.NoError(t, err)
			require.Len(t, results, 1)
			matched, err := results[0].MatchedLines(ctx)
			require.NoError(t, err)
			require.Equal(t, "root:world passwd", matched)

			// Test that we don't allow naively evaluating symlinks by following them
			// first (e.g. symlink/passwd => /etc/passwd)
			results, err = dir.Search(ctx, "root", sdkcore.DirectorySearchOpts{
				Paths: []string{"symlink/passwd"},
			})
			require.NoError(t, err)
			require.Len(t, results, 1)
			matched, err = results[0].MatchedLines(ctx)
			require.NoError(t, err)
			require.Equal(t, "root:world passwd", matched)
		})

		t.Run("resolves symlinks within a scoped dir", func(ctx context.Context, t *testctx.T) {
			dir := sdkcore.NewQuery(c).Directory().
				WithNewFile("symlink", "im innocent").
				WithNewFile("subdir/etc/passwd", "root:world passwd").
				WithSymlink("/etc/passwd", "subdir/symlink")

			results, err := dir.Directory("subdir").Search(ctx, "root", sdkcore.DirectorySearchOpts{
				Paths: []string{"symlink"},
			})
			require.NoError(t, err)
			require.Len(t, results, 1)
			matched, err := results[0].MatchedLines(ctx)
			require.NoError(t, err)
			// make sure we correctly resolve the path WITHIN the directory - in the
			// failure case this will have content from `/etc/passwd` on the host!
			require.Equal(t, "root:world passwd", matched)
		})

		t.Run("rejects paths that escape directory", func(ctx context.Context, t *testctx.T) {
			// Test that paths trying to escape via .. are rejected
			_, err := dir.Search(ctx, "world", sdkcore.DirectorySearchOpts{
				Paths: []string{"../../etc/passwd"},
			})
			require.Error(t, err)
			require.Contains(t, err.Error(), "path cannot escape directory")
		})

		t.Run("rejects nested directory escape attempts", func(ctx context.Context, t *testctx.T) {
			// Test that paths containing ".." anywhere that would escape are rejected
			_, err := dir.Search(ctx, "world", sdkcore.DirectorySearchOpts{
				Paths: []string{"some/../../etc/passwd"},
			})
			require.Error(t, err)
			require.Contains(t, err.Error(), "path cannot escape directory")
		})

		t.Run("allows valid relative paths with double dots", func(ctx context.Context, t *testctx.T) {
			// Test that valid relative paths that don't escape still work
			results, err := dir.Search(ctx, "package main", sdkcore.DirectorySearchOpts{
				Paths: []string{"/src/../"},
			})
			require.NoError(t, err)
			require.Len(t, results, 3)
		})
	})

	t.Run("combined globs and paths", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		dir := sdkcore.NewQuery(c).Directory().
			WithNewFile("src/main.go", "package main\nfunc main() { fmt.Println(\"hello\") }").
			WithNewFile("src/helper.js", "function helper() { console.log('hello'); }").
			WithNewFile("tests/main_test.go", "package main\nfunc TestMain() { /* hello testing */ }").
			WithNewFile("tests/helper_test.js", "function testHelper() { console.log('hello'); }")

		t.Run("globs and paths together", func(ctx context.Context, t *testctx.T) {
			// Search for "hello" in .go files within src directory only
			results, err := dir.Search(ctx, "hello", sdkcore.DirectorySearchOpts{
				Globs: []string{"*.go"},
				Paths: []string{"src"},
			})
			require.NoError(t, err)
			require.Len(t, results, 1) // Only src/main.go should match

			result := results[0]
			filePath, err := result.FilePath(ctx)
			require.NoError(t, err)
			require.Equal(t, "src/main.go", filePath)
		})

		t.Run("globs and paths with multiple patterns", func(ctx context.Context, t *testctx.T) {
			// Search for "hello" in both .go and .js files within tests directory
			results, err := dir.Search(ctx, "hello", sdkcore.DirectorySearchOpts{
				Globs: []string{"*.go", "*.js"},
				Paths: []string{"tests"},
			})
			require.NoError(t, err)
			require.Len(t, results, 2) // tests/main_test.go and tests/helper_test.js

			var filePaths []string
			for _, result := range results {
				filePath, err := result.FilePath(ctx)
				require.NoError(t, err)
				filePaths = append(filePaths, filePath)
				require.True(t, strings.HasPrefix(filePath, "tests/"))
			}
			require.Contains(t, filePaths, "tests/main_test.go")
			require.Contains(t, filePaths, "tests/helper_test.js")
		})
	})

	// A search matching everything ("." over a whole tree) used to collect
	// every line, and every byte as a submatch, until the engine ran out of
	// memory. Now it fails fast unless it sets a limit, and long lines are
	// cut.
	t.Run("pathological searches are bounded", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		// 200 files of 100 lines: ten times the default budget of 2000 lines.
		tree := sdkcore.NewQuery(c).Container().From(alpineImage).
			WithExec([]string{"sh", "-c", `mkdir /d && cd /d && awk 'BEGIN {
  for (f = 0; f < 200; f++)
    for (l = 0; l < 100; l++)
      printf "line %d of file %d: the quick brown fox\n", l, f > ("f" f ".txt")
}'`}).
			Directory("/d")

		t.Run("without a limit it fails", func(ctx context.Context, t *testctx.T) {
			_, err := tree.Search(ctx, ".")
			requireErrOut(t, err, "search matched more than 2000 lines")
			requireErrOut(t, err, "set a limit")

			_, err = tree.Search(ctx, "fox")
			requireErrOut(t, err, "search matched more than 2000 lines")

			_, err = tree.AsWorkspace().Search(ctx, "fox")
			requireErrOut(t, err, "search matched more than 2000 lines")
		})

		t.Run("past the byte budget it fails, limit or not", func(ctx context.Context, t *testctx.T) {
			// Every byte of "." is a submatch: the results outgrow their byte
			// budget long before they reach this limit.
			_, err := tree.Search(ctx, ".", sdkcore.DirectorySearchOpts{Limit: 20000})
			requireErrOut(t, err, "search results exceed 8 MiB")
			requireErrOut(t, err, "set a lower limit")
		})

		t.Run("with a limit it truncates", func(ctx context.Context, t *testctx.T) {
			results, err := tree.Search(ctx, ".", sdkcore.DirectorySearchOpts{Limit: 5})
			require.NoError(t, err)
			require.Len(t, results, 5)

			results, err = tree.AsWorkspace().Search(ctx, ".", sdkcore.WorkspaceSearchOpts{Limit: 5})
			require.NoError(t, err)
			require.Len(t, results, 5)
		})

		t.Run("a limit above the budget replaces it", func(ctx context.Context, t *testctx.T) {
			results, err := tree.Search(ctx, "fox", sdkcore.DirectorySearchOpts{Limit: 3000})
			require.NoError(t, err)
			require.Len(t, results, 3000)
		})

		t.Run("long lines are cut", func(ctx context.Context, t *testctx.T) {
			minified := strings.Repeat("var a=1;", 128<<10) // one 1 MiB line
			results, err := sdkcore.NewQuery(c).Directory().
				WithNewFile("min.js", minified+"\n").
				Search(ctx, ".")
			require.NoError(t, err)
			require.Len(t, results, 1)
			lines, err := results[0].MatchedLines(ctx)
			require.NoError(t, err)
			require.Less(t, len(lines), 9<<10)
			require.Equal(t, minified[:8<<10]+fmt.Sprintf("[... omitted %d bytes of long line]\n", len(minified)-8<<10), lines)
			submatches, err := results[0].Submatches(ctx)
			require.NoError(t, err)
			require.Len(t, submatches, 64)
		})
	})
}

func (DirectorySuite) TestSymlink(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	t.Run("symlink in same directory", func(ctx context.Context, t *testctx.T) {
		dir := sdkcore.NewQuery(c).Directory().
			WithNewFile("some-file", "some-content").
			WithSymlink("some-file", "symlink-to-some-file")

		ctr := sdkcore.NewQuery(c).Container().From(alpineImage).WithDirectory("/test-dir", dir)

		// test the symlink is an actual symlink
		_, err := ctr.WithExec([]string{"test", "-L", "/test-dir/symlink-to-some-file"}).Stdout(ctx)
		require.NoError(t, err)

		symlinkContents, err := dir.File("symlink-to-some-file").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "some-content", symlinkContents)

		symlinkContents, err = dir.WithNewFile("some-file", "overwritten-contents").File("symlink-to-some-file").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "overwritten-contents", symlinkContents)
	})

	t.Run("symlink to parent directory", func(ctx context.Context, t *testctx.T) {
		dir := sdkcore.NewQuery(c).Directory().
			WithSymlink("../root", "its-root")
		f := sdkcore.NewQuery(c).Container().From(alpineImage).
			WithDirectory("/test-dir", dir).
			WithNewFile("/test-dir/its-root/f", "data").
			File("/root/f")
		s, err := f.Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "data", s)
	})

	t.Run("symlink with abs path", func(ctx context.Context, t *testctx.T) {
		s, err := sdkcore.NewQuery(c).Directory().
			WithNewFile("/some-file", "some-content").
			WithSymlink("/some-file", "/symlink-to-some-file").
			File("symlink-to-some-file").
			Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "some-content", s)
	})

	t.Run("symlink with abs path mounted as a subdir", func(ctx context.Context, t *testctx.T) {
		d := sdkcore.NewQuery(c).Directory().
			WithNewFile("/some-file", "some-content").
			WithSymlink("/some-file", "/symlink-to-some-file")

		d2 := sdkcore.NewQuery(c).Directory().
			WithNewFile("/some-file", "other-content").
			WithDirectory("/sub-dir", d)

		s, err := d2.
			File("sub-dir/symlink-to-some-file").
			Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "other-content", s)
	})

	t.Run("symlink creates parent dirs", func(ctx context.Context, t *testctx.T) {
		s, err := sdkcore.NewQuery(c).Directory().
			WithNewFile("/some-file", "some-content").
			WithSymlink("../../some-file", "/sub/subdir/symlink").
			File("/sub/subdir/symlink").
			Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "some-content", s)
	})

	t.Run("symlink correctly passes dir path", func(ctx context.Context, t *testctx.T) {
		d := sdkcore.NewQuery(c).Directory().WithNewFile("some-file", "data")

		d2 := sdkcore.NewQuery(c).Directory().
			WithNewFile("some-other-file", "other-data").
			WithNewDirectory("dir1").
			Directory("/dir1").
			WithDirectory("/", d).
			WithSymlink("anything", "link")

		// this should no longer be available, since dir.Dir should now be "/dir1"
		_, err := d2.File("some-other-file").Contents(ctx)
		require.Error(t, err)

		s, err := d2.File("some-file").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "data", s)
	})

	t.Run("symlink follows symlinks in dir path but not basename", func(ctx context.Context, t *testctx.T) {
		s, err := sdkcore.NewQuery(c).Directory().
			WithNewDirectory("dir1").
			WithSymlink("dir1", "dir2").
			WithSymlink("file", "dir2/symlink").
			WithoutFile("dir2").
			WithNewFile("dir1/file", "data").
			File("/dir1/symlink").
			Contents(ctx)

		require.NoError(t, err)
		require.Equal(t, "data", s)
	})

	t.Run("symlink errors rather when symlink already exists", func(ctx context.Context, t *testctx.T) {
		_, err := sdkcore.NewQuery(c).Directory().
			WithSymlink("target", "symlink").
			WithSymlink("newtarget", "symlink").
			Sync(ctx)

		require.Error(t, err)
		require.Regexp(t, "symlink newtarget /.*/symlink: file exists", err.Error())
	})
}

func (DirectorySuite) TestExists(ctx context.Context, t *testctx.T) {
	for _, tc := range []struct {
		Description         string
		Path                string
		Type                sdkcore.ExistsType
		Expected            bool
		DoNotFollowSymlinks bool
		ErrorContains       string
	}{
		{
			Description: "test exists is false when referencing a non-existent file",
			Path:        "We believe in nothing Lebowski",
			Type:        "",
			Expected:    false,
		},
		{
			Description: "test existence works on a directory without specifying an expected type",
			Path:        "quotes",
			Type:        "",
			Expected:    true,
		},
		{
			Description: "test is a directory",
			Path:        "quotes",
			Type:        sdkcore.ExistsTypeDirectoryType,
			Expected:    true,
		},
		{
			Description: "test is a directory fails when referencing a file that exists",
			Path:        "quotes/descartes",
			Type:        sdkcore.ExistsTypeDirectoryType,
			Expected:    false,
		},
		{
			Description: "test is a file works",
			Path:        "quotes/descartes",
			Type:        sdkcore.ExistsTypeRegularType,
			Expected:    true,
		},
		{
			Description: "test is a file fails when referencing a directory that exists",
			Path:        "quotes",
			Type:        sdkcore.ExistsTypeRegularType,
			Expected:    false,
		},
		{
			Description: "test is a symlink works",
			Path:        "i-am",
			Type:        sdkcore.ExistsTypeSymlinkType,
			Expected:    true,
		},
		{
			Description: "test symlink fails",
			Path:        "quotes/descartes",
			Type:        sdkcore.ExistsTypeSymlinkType,
			Expected:    false,
		},

		// this is to follow the same functionality as the `test` shell command,
		// from `man test`, it states that "all FILE-related tests dereference symbolic links (except -h and -L, which don't apply here)",
		// so we should do the same.
		{
			Description: "test is a file works on a symlink",
			Path:        "i-am",
			Type:        sdkcore.ExistsTypeRegularType,
			Expected:    true,
		},
		{
			Description:         "test DoNotFollowSymlinks is true when target does not exist",
			Path:                "nothing",
			DoNotFollowSymlinks: true,
			Expected:            true,
		},
		{
			Description:         "test DoNotFollowSymlinks prevents regular file type from being true when referencing a symlink",
			Path:                "i-am",
			Type:                sdkcore.ExistsTypeRegularType,
			DoNotFollowSymlinks: true,
			Expected:            false,
		},
	} {
		t.Run(tc.Description, func(ctx context.Context, t *testctx.T) {
			c := connect(ctx, t)
			quotesDir := sdkcore.NewQuery(c).Directory().WithNewFile("quotes/descartes", "Cogito, ergo sum").WithSymlink("quotes/descartes", "i-am").WithSymlink("quotes/does-not-exist", "nothing")
			exists, err := quotesDir.Exists(ctx, tc.Path, sdkcore.DirectoryExistsOpts{
				ExpectedType:        tc.Type,
				DoNotFollowSymlinks: tc.DoNotFollowSymlinks,
			})
			if tc.ErrorContains == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.ErrorContains)
			}
			require.Equal(t, tc.Expected, exists)
		})
	}
}

func (DirectorySuite) TestStat(ctx context.Context, t *testctx.T) {
	t.Run("file-exists", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stat, err := sdkcore.NewQuery(c).Directory().
			WithNewFile("f", "data", sdkcore.DirectoryWithNewFileOpts{Permissions: 0o444}).
			Stat(ctx, "f")
		require.NoError(t, err)
		require.NotNil(t, stat)

		name, err := stat.Name(ctx)
		require.NoError(t, err)
		require.Equal(t, "f", name)

		size, err := stat.Size(ctx)
		require.NoError(t, err)
		require.Equal(t, 4, size)

		fileType, err := stat.FileType(ctx)
		require.NoError(t, err)
		require.Equal(t, sdkcore.FileTypeRegularType, fileType)

		permissions, err := stat.Permissions(ctx)
		require.NoError(t, err)
		require.Equal(t, 0o444, permissions)
	})
	t.Run("file-dir-exists", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stat, err := sdkcore.NewQuery(c).Directory().
			WithNewDirectory("d", sdkcore.DirectoryWithNewDirectoryOpts{Permissions: 0o750}).
			Stat(ctx, "d")
		require.NoError(t, err)
		require.NotNil(t, stat)

		name, err := stat.Name(ctx)
		require.NoError(t, err)
		require.Equal(t, "d", name)

		// A directory's size is whatever the engine's filesystem reports: 4096
		// on ext4, and the bytes of its entries on XFS.
		_, err = stat.Size(ctx)
		require.NoError(t, err)

		fileType, err := stat.FileType(ctx)
		require.NoError(t, err)
		require.Equal(t, sdkcore.FileTypeDirectoryType, fileType)

		permissions, err := stat.Permissions(ctx)
		require.NoError(t, err)
		require.Equal(t, 0o750, permissions)
	})
	t.Run("empty-path-fails", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		_, err := sdkcore.NewQuery(c).Directory().Stat(ctx, "")
		require.ErrorContains(t, err, ": no such file or directory")
	})
}

func (DirectorySuite) TestExistsUsingAbsoluteSymlink(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	ok, err := sdkcore.NewQuery(c).Directory().
		WithNewFile("/some-file", "some-content").
		WithSymlink("/some-file", "/symlink-to-some-file").
		Exists(ctx, "symlink-to-some-file", sdkcore.DirectoryExistsOpts{
			ExpectedType: sdkcore.ExistsTypeRegularType,
		})
	require.NoError(t, err)
	require.True(t, ok)
}

func (DirectorySuite) TestDirCaching(ctx context.Context, t *testctx.T) {
	// NOTE: This test requires that WithNewFile sets the creation date to the current time,
	// if this side-effect were to ever change (i.e. adopting SOURCE_DATE_EPOCH functionality),
	// then this test will break.

	randID := rand.Text()

	c := connect(ctx, t)
	d1, err := sdkcore.NewQuery(c).Directory().
		WithoutFile("non-existent").
		WithNewFile("file", randID).
		Sync(ctx)
	require.NoError(t, err)

	d2, err := sdkcore.NewQuery(c).Directory().
		WithoutFile("also-non-existent").
		WithNewFile("file", randID).
		Sync(ctx)
	require.NoError(t, err)

	out, err := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithMountedDirectory("/d1", d1).
		WithMountedDirectory("/d2", d2).
		WithExec([]string{"sh", "-c", "diff <(stat /d1/file | grep Modify) <(stat /d2/file | grep Modify)"}). // they should be the exact same file (i.e. same creation time)
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, out, "")

	d3 := sdkcore.NewQuery(c).Directory().
		WithNewFile("not", "used").
		WithNewFile("file", "data")

	out, err = sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithMountedDirectory("/d1", d1).
		WithMountedDirectory("/d3", d3).
		WithExec([]string{"sh", "-c", "! diff <(stat /d1/file | grep Modify) <(stat /d3/file | grep Modify)"}). // should be different since "not", "used" file still changed the disk
		Stdout(ctx)
	require.NoError(t, err)
	require.NotEqual(t, out, "")
}

func (DirectorySuite) TestDirectoryResolveBrokenSymlinks(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	dag := sdkcore.NewQuery(c)
	source := dag.Directory().
		WithNewDirectory("src", sdkcore.DirectoryWithNewDirectoryOpts{Permissions: 0700}).
		WithNewFile("target/nested/keep.txt", "hello").
		WithSymlink("nested/keep.txt", "target/file-link").
		WithSymlink("../target", "src/relative").
		WithSymlink("/target", "src/absolute").
		WithSymlink("relative", "src/chain")

	selectors := []struct {
		name      string
		selectDir func(*sdkcore.Directory, string, bool) *sdkcore.Directory
	}{
		{"directory", func(parent *sdkcore.Directory, path string, follow bool) *sdkcore.Directory {
			return parent.Directory(path, sdkcore.DirectoryDirectoryOpts{ResolveBrokenSymlinks: follow})
		}},
		{"container", func(parent *sdkcore.Directory, path string, follow bool) *sdkcore.Directory {
			return dag.Container().WithRootfs(parent).
				Directory(path, sdkcore.ContainerDirectoryOpts{ResolveBrokenSymlinks: follow})
		}},
		{"container mount", func(parent *sdkcore.Directory, path string, follow bool) *sdkcore.Directory {
			return dag.Container().WithRootfs(parent).WithMountedDirectory("/mount", parent).
				Directory("/mount/"+path, sdkcore.ContainerDirectoryOpts{ResolveBrokenSymlinks: follow})
		}},
	}
	for _, tc := range selectors {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			for _, follow := range []bool{false, true} {
				out := tc.selectDir(source, "src", follow)
				stat, err := out.Stat(ctx, ".")
				require.NoError(t, err)
				permissions, err := stat.Permissions(ctx)
				require.NoError(t, err)
				require.Equal(t, 0700, permissions)
				for _, name := range []string{"relative", "absolute", "chain"} {
					stat, err := out.Stat(ctx, name, sdkcore.DirectoryStatOpts{DoNotFollowSymlinks: true})
					require.NoError(t, err)
					typ, err := stat.FileType(ctx)
					require.NoError(t, err)
					if !follow {
						require.Equal(t, sdkcore.FileTypeSymlink, typ)
						continue
					}
					if name == "absolute" || name == "relative" && tc.name == "container mount" {
						require.Equal(t, sdkcore.FileTypeDirectory, typ)
					} else {
						require.Equal(t, sdkcore.FileTypeSymlink, typ)
					}
					stat, err = out.Stat(ctx, name+"/file-link", sdkcore.DirectoryStatOpts{DoNotFollowSymlinks: true})
					require.NoError(t, err)
					typ, err = stat.FileType(ctx)
					require.NoError(t, err)
					require.Equal(t, sdkcore.FileTypeSymlink, typ)
				}
			}

			for _, selected := range []struct{ path, file string }{
				{".", "src/absolute/file-link"}, {"alias", "file-link"},
			} {
				t.Run("select "+selected.path, func(ctx context.Context, t *testctx.T) {
					parent := source.WithSymlink("target", "alias")
					content, err := tc.selectDir(parent, selected.path, true).File(selected.file).Contents(ctx)
					require.NoError(t, err)
					require.Equal(t, "hello", content)
				})
			}

			t.Run("select a symlink with dot dot after another link", func(ctx context.Context, t *testctx.T) {
				for _, decoy := range []string{"missing", "file", "directory"} {
					t.Run(decoy, func(ctx context.Context, t *testctx.T) {
						parent := dag.Directory().
							WithNewDirectory("outside/deep").
							WithNewFile("outside/chosen/value", "correct").
							WithSymlink("../outside/deep", "src/link").
							WithSymlink("link/../chosen", "src/alias")
						switch decoy {
						case "file":
							parent = parent.WithNewFile("src/chosen", "wrong")
						case "directory":
							parent = parent.WithNewFile("src/chosen/value", "wrong")
						}
						out := tc.selectDir(parent, "src/alias", true)
						content, err := out.File("value").Contents(ctx)
						require.NoError(t, err)
						require.Equal(t, "correct", content)
					})
				}
			})

			t.Run("copy needs no parent", func(ctx context.Context, t *testctx.T) {
				out := tc.selectDir(source, "src", true)
				copies := []*sdkcore.Directory{
					out,
					dag.Directory().WithDirectory("out", out).Directory("out"),
					dag.Container().WithDirectory("/out", out).Directory("/out"),
				}
				for _, copied := range copies {
					for _, name := range []string{"relative", "absolute", "chain"} {
						content, err := copied.File(name + "/file-link").Contents(ctx)
						require.NoError(t, err)
						require.Equal(t, "hello", content)
					}
				}
				// A fresh snapshot must not retain the parent's sibling paths.
				_, err := out.Directory("../target").Sync(ctx)
				require.ErrorContains(t, err, "no such file or directory")
				entries, err := out.Directory("..").Entries(ctx)
				require.NoError(t, err)
				expected := []string{"absolute/", "chain", "relative"}
				if tc.name == "container mount" {
					expected[2] = "relative/"
				}
				require.Equal(t, expected, entries)
			})

			t.Run("parent selection is the boundary", func(ctx context.Context, t *testctx.T) {
				parent := source.Directory("src")
				out := tc.selectDir(parent, ".", true)
				_, err := out.Sync(ctx)
				require.NoError(t, err)
				_, err = out.File("relative/file-link").Contents(ctx)
				require.ErrorContains(t, err, "no such file or directory")
			})

			t.Run("content hash reuse keeps the result isolated", func(ctx context.Context, t *testctx.T) {
				root := t.TempDir()
				_, err := dag.Directory().WithNewFile("src/file", "hello").
					WithNewFile("outside/secret", "outside").Export(ctx, root)
				require.NoError(t, err)
				parent := dag.Host().Directory(root)
				// Prime a selection with identical contents but a larger snapshot.
				_, err = parent.Directory("src").Sync(ctx)
				require.NoError(t, err)
				out := tc.selectDir(parent, "src", true)
				entries, err := out.Directory("..").Entries(ctx)
				require.NoError(t, err)
				require.Equal(t, []string{"file"}, entries)
			})

			t.Run("absolute links use the parent root", func(ctx context.Context, t *testctx.T) {
				parent := dag.Directory().WithNewFile("target/value", "outside").
					WithNewFile("project/target/value", "inside").
					WithSymlink("/target", "project/src/link").Directory("project")
				content, err := tc.selectDir(parent, "src", true).File("link/value").Contents(ctx)
				require.NoError(t, err)
				require.Equal(t, "inside", content)
			})

			for _, link := range []struct{ target, wantErr string }{
				{"missing", "no such file or directory"}, {".", ""},
				{"link", "too many links"}, {"/etc/hostname", "no such file or directory"},
				{"/proc/mounts", "no such file or directory"},
			} {
				t.Run("preserve target "+link.target, func(ctx context.Context, t *testctx.T) {
					parent := dag.Directory().WithSymlink(link.target, "src/link")
					out := tc.selectDir(parent, "src", true)
					stat, err := out.Stat(ctx, "link", sdkcore.DirectoryStatOpts{DoNotFollowSymlinks: true})
					require.NoError(t, err)
					typ, err := stat.FileType(ctx)
					require.NoError(t, err)
					require.Equal(t, sdkcore.FileTypeSymlink, typ)
					if link.wantErr != "" {
						_, err := out.File("link").Contents(ctx)
						require.ErrorContains(t, err, link.wantErr)
					}
				})
			}
			for _, path := range []string{"missing", "file"} {
				t.Run("invalid selection "+path, func(ctx context.Context, t *testctx.T) {
					parent := dag.Directory().WithNewFile("file", "hello")
					_, err := tc.selectDir(parent, path, true).Sync(ctx)
					if path == "missing" {
						require.ErrorContains(t, err, "no such file or directory")
					} else {
						require.ErrorContains(t, err, "not a directory")
					}
				})
			}
		})
	}

	t.Run("later copies can filter the materialized targets", func(ctx context.Context, t *testctx.T) {
		selected := source.Directory("src", sdkcore.DirectoryDirectoryOpts{ResolveBrokenSymlinks: true})
		out := dag.Directory().WithDirectory("out", selected, sdkcore.DirectoryWithDirectoryOpts{
			Include: []string{"absolute/nested/*.txt"},
		})
		paths, err := out.Glob(ctx, "**/*.txt")
		require.NoError(t, err)
		require.Equal(t, []string{"out/absolute/nested/keep.txt"}, paths)
	})
}

func (DirectorySuite) TestDirectoryResolveBrokenSymlinksResources(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	dag := sdkcore.NewQuery(c)
	opts := sdkcore.ContainerDirectoryOpts{ResolveBrokenSymlinks: true}
	socketPath := filepath.Join(t.TempDir(), "selection.sock")
	listener, err := net.Listen("unix", socketPath)
	require.NoError(t, err)
	defer listener.Close()
	for _, tc := range []struct {
		name, target string
		mount        func(*sdkcore.Container) *sdkcore.Container
	}{
		{"cache", "/resource", func(ctr *sdkcore.Container) *sdkcore.Container {
			return ctr.WithMountedCache("/resource", dag.CacheVolume("selection-resource"))
		}},
		{"tmpfs", "/resource", func(ctr *sdkcore.Container) *sdkcore.Container {
			return ctr.WithMountedTemp("/resource")
		}},
		{"secret", "/resource/hidden", func(ctr *sdkcore.Container) *sdkcore.Container {
			return ctr.WithMountedSecret("/resource/hidden", dag.SetSecret("selection-resource", "secret"))
		}},
		{"socket", "/resource/hidden", func(ctr *sdkcore.Container) *sdkcore.Container {
			return ctr.WithUnixSocket("/resource/hidden", dag.Host().UnixSocket(socketPath))
		}},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			root := dag.Directory().WithNewFile("shared/value", "shared").
				WithNewFile("resource/hidden", "hidden").WithSymlink("../shared", "app/link")
			ctr := tc.mount(dag.Container().WithRootfs(root))
			content, err := ctr.Directory("/app", opts).File("link/value").Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, "shared", content)
			if tc.target == "/resource" {
				known := ctr.WithMountedDirectory("/resource/known", dag.Directory().WithNewFile("value", "known"))
				for _, path := range []string{"/resource/known", "/resource", "/app"} {
					_, err := known.Directory(path, opts).Sync(ctx)
					require.ErrorContains(t, err, "cannot resolve mount target through non-snapshot mount /resource")
				}
			}
			for _, path := range []string{tc.target, "/"} {
				_, err := ctr.Directory(path, opts).Sync(ctx)
				require.ErrorContains(t, err, "cannot retrieve path from non-snapshot mount "+tc.target)
			}
			for _, target := range []string{tc.target, "/resource/hidden"} {
				linked := tc.mount(dag.Container().WithRootfs(root.WithSymlink(target, "app/blocked")))
				_, err := linked.Directory("/app", opts).Sync(ctx)
				require.ErrorContains(t, err, "cannot retrieve path from non-snapshot mount "+tc.target)
			}
		})
	}
	t.Run("cache alias cannot expose a covered rootfs path", func(ctx context.Context, t *testctx.T) {
		ctr := dag.Container().From(alpineImage).WithNewFile("/app/value", "hidden").
			WithMountedCache("/cache", dag.CacheVolume("opaque-parent-"+rand.Text())).
			WithExec([]string{"sh", "-c", "ln -s /app /cache/redirect"}).
			WithMountedDirectory("/cache/redirect", dag.Directory().WithNewFile("value", "mounted"))
		_, err := ctr.Directory("/app", opts).File("value").Contents(ctx)
		require.ErrorContains(t, err, "cannot resolve mount target through non-snapshot mount /cache")
	})
}

func (DirectorySuite) TestDirectoryResolveBrokenSymlinksLazyMounts(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	dag := sdkcore.NewQuery(c)
	opts := sdkcore.ContainerDirectoryOpts{ResolveBrokenSymlinks: true}
	root := dag.Directory().WithNewFile("shared/value", "shared").WithSymlink("../shared", "app/link")
	failing := dag.Container().From(alpineImage).WithExec([]string{"sh", "-c", "exit 3"})
	for _, tc := range []struct {
		name  string
		mount func(*sdkcore.Container, string) *sdkcore.Container
	}{
		{"directory", func(ctr *sdkcore.Container, target string) *sdkcore.Container {
			return ctr.WithMountedDirectory(target, failing.Directory("/"))
		}},
		{"file", func(ctr *sdkcore.Container, target string) *sdkcore.Container {
			return ctr.WithMountedFile(target, failing.File("/value"))
		}},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			ctr := tc.mount(dag.Container().WithRootfs(root), "/other")
			content, err := ctr.Directory("/app", opts).File("link/value").Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, "shared", content)
			linked := tc.mount(dag.Container().WithRootfs(root.WithSymlink("/other", "app/reached")), "/other")
			_, err = linked.Directory("/app", opts).Sync(ctx)
			require.ErrorContains(t, err, "exit code: 3")
			_, err = tc.mount(dag.Container().WithRootfs(root), "/app/nested").Directory("/app", opts).Sync(ctx)
			require.ErrorContains(t, err, "exit code: 3")
		})
	}
	t.Run("mountpoint resolution needs an available rootfs", func(ctx context.Context, t *testctx.T) {
		// The rootfs is needed to tell whether /app is a mountpoint alias.
		_, err := failing.WithMountedDirectory("/app", dag.Directory().WithNewFile("value", "mounted")).
			Directory("/app", opts).File("value").Contents(ctx)
		require.ErrorContains(t, err, "exit code: 3")
	})
	t.Run("files mount hides rootfs contents", func(ctx context.Context, t *testctx.T) {
		root := root.WithNewFile("files/hidden", "hidden").WithSymlink("/files", "app/files")
		file := dag.Directory().WithNewFile("value", "mounted").File("value")
		out := dag.Container().WithRootfs(root).WithMountedFiles("/files", []*sdkcore.File{file}).Directory("/app", opts)
		content, err := out.File("files/value").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "mounted", content)
		_, err = out.File("files/hidden").Contents(ctx)
		require.ErrorContains(t, err, "no such file or directory")
	})
	t.Run("shared source keeps each mount context", func(ctx context.Context, t *testctx.T) {
		root := dag.Directory().WithNewFile("left/value", "left").WithNewFile("right/value", "right").
			WithSymlink("/left/data", "app/a").WithSymlink("/right/data", "app/b")
		mounted := dag.Directory().WithSymlink("../value", "link")
		out := dag.Container().WithRootfs(root).WithMountedDirectory("/left/data", mounted).
			WithMountedDirectory("/right/data", mounted).Directory("/app", opts)
		for _, tc := range []struct{ name, want string }{{"a/link", "left"}, {"b/link", "right"}} {
			content, err := out.File(tc.name).Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, tc.want, content)
		}
	})
}

func (DirectorySuite) TestDirectoryResolveBrokenSymlinksMounts(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	dag := sdkcore.NewQuery(c)
	opts := sdkcore.ContainerDirectoryOpts{ResolveBrokenSymlinks: true}
	root := dag.Directory().WithNewFile("data/v", "rootfs").
		WithNewFile("data/hidden", "hidden").
		WithNewFile("etc/release", "root release").
		WithSymlink("/data", "app/link")
	mounted := dag.Directory().WithNewFile("v", "mount").
		WithNewFile("nested/v", "old nested").
		WithSymlink("/etc/release", "release").
		WithSymlink("/data/nested", "nested-link")
	ctr := dag.Container().WithRootfs(root).
		WithMountedDirectory("/data", mounted).
		WithMountedDirectory("/data/nested", dag.Directory().WithNewFile("v", "nested mount")).
		WithMountedFile("/etc/release", dag.Directory().WithNewFile("value", "file mount").File("value"))
	for _, tc := range []struct{ selection, file, want string }{
		{"/app", "link/v", "mount"},
		{"/app", "link/nested/v", "nested mount"},
		{"/data", "release", "file mount"},
		{"/data", "nested-link/v", "nested mount"},
	} {
		t.Run(tc.selection+"/"+tc.file, func(ctx context.Context, t *testctx.T) {
			out := ctr.Directory(tc.selection, opts)
			content, err := out.File(tc.file).Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, tc.want, content)
			copied := dag.Directory().WithDirectory("copy", out)
			content, err = copied.File("copy/" + tc.file).Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, tc.want, content)
		})
	}
	_, err := ctr.Directory("/app", opts).File("link/hidden").Contents(ctx)
	require.ErrorContains(t, err, "no such file or directory")
	t.Run("root mount retains earlier child mounts", func(ctx context.Context, t *testctx.T) {
		for _, rootFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("root first=%t", rootFirst), func(ctx context.Context, t *testctx.T) {
				ctr := dag.Container().WithRootfs(dag.Directory())
				if rootFirst {
					ctr = ctr.WithMountedDirectory("/", root)
				}
				ctr = ctr.WithMountedDirectory("/data", dag.Directory().WithNewFile("v", "mount"))
				if !rootFirst {
					ctr = ctr.WithMountedDirectory("/", root)
				}
				out := ctr.Directory("/app", opts)
				content, err := out.File("link/v").Contents(ctx)
				require.NoError(t, err)
				require.Equal(t, "mount", content)
				_, err = out.File("link/hidden").Contents(ctx)
				require.ErrorContains(t, err, "no such file or directory")
			})
		}
	})
	t.Run("mount aliases use exec order", func(ctx context.Context, t *testctx.T) {
		root := dag.Directory().WithNewFile("z/v", "rootfs").
			WithSymlink("/z", "a").WithSymlink("/z", "app/link")
		ctr := dag.Container().WithRootfs(root).
			WithMountedDirectory("/z", dag.Directory().WithNewFile("v", "z mount")).
			WithMountedDirectory("/a", dag.Directory().WithNewFile("v", "a mount").WithNewFile("hidden", "hidden"))
		out := ctr.Directory("/app", opts)
		content, err := out.File("link/v").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "z mount", content)
		_, err = out.File("link/hidden").Contents(ctx)
		require.ErrorContains(t, err, "no such file or directory")
	})
	t.Run("direct mount aliases keep their canonical parent", func(ctx context.Context, t *testctx.T) {
		root := dag.Directory().WithNewFile("value", "wrong").WithNewFile("deep/value", "right").
			WithNewFile("deep/target/hidden", "hidden").WithSymlink("/deep/target", "alias")
		mounted := dag.Directory().WithSymlink("../value", "link")
		ctr := dag.Container().WithRootfs(root).WithMountedDirectory("/alias", mounted)
		for _, out := range []*sdkcore.Directory{
			ctr.Directory("/alias", opts), ctr.Directory("/", opts).Directory("alias"),
		} {
			content, err := out.File("link").Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, "right", content)
			_, err = out.File("hidden").Contents(ctx)
			require.ErrorContains(t, err, "no such file or directory")
		}
	})
	t.Run("mount back to rootfs", func(ctx context.Context, t *testctx.T) {
		content, err := dag.Container().WithRootfs(root).WithMountedDirectory("/src", mounted).
			Directory("/src", opts).File("release").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "root release", content)
	})
	t.Run("replaced mount ancestors keep their own timestamps", func(ctx context.Context, t *testctx.T) {
		for _, keepOld := range []bool{false, true} {
			t.Run(fmt.Sprintf("keep old=%t", keepOld), func(ctx context.Context, t *testctx.T) {
				root := dag.Directory().WithNewDirectory("z/old").
					WithSymlink("/z", "a").WithTimestamps(111)
				replacement := dag.Directory().WithNewFile("value", "replacement")
				if keepOld {
					replacement = replacement.WithNewDirectory("old")
				}
				replacement = replacement.WithTimestamps(222)
				out := dag.Container().WithRootfs(root).
					WithMountedDirectory("/a/old/child", dag.Directory().WithNewFile("hidden", "hidden")).
					WithMountedDirectory("/z", replacement).Directory("/z", opts)
				content, err := out.File("value").Contents(ctx)
				require.NoError(t, err)
				require.Equal(t, "replacement", content)
				_, err = out.File("old/child/hidden").Contents(ctx)
				require.ErrorContains(t, err, "no such file or directory")
				args := []string{"stat", "-c", "%Y", "/result"}
				want := "222\n"
				if keepOld {
					args = append(args, "/result/old")
					want += "222\n"
				}
				stamps, err := dag.Container().From(alpineImage).
					WithMountedDirectory("/result", out, sdkcore.ContainerWithMountedDirectoryOpts{ReadOnly: true}).
					WithExec(args).Stdout(ctx)
				require.NoError(t, err)
				require.Equal(t, want, stamps)
			})
		}
	})
}
