package dangv2

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vito/dang/v2/pkg/introspection"

	"github.com/dagger/dagger/core"
)

const sharedDangSource = "type Shared {\n  pub n: Int! { 1 }\n}\n"

// The tools read a module's source through a subdirFS, in one of two shapes.
// A mount of the module's directory alone (stripPrefix) makes the directory
// the root its links resolve in. A mount of the workspace root makes the
// workspace the root, which names every file of it. Either way a name the
// root does not have is a missing file named by its path, and only a regular
// file or a directory exists.
func TestSubdirFSReadsWithinItsRoot(t *testing.T) {
	root := confinedContext(t)
	mod := filepath.Join(root, "mod")
	link(t, "/shared.dang", filepath.Join(mod, "abs.dang"))
	link(t, "../shared.dang", filepath.Join(mod, "sib.dang"))
	link(t, "../../outside.dang", filepath.Join(mod, "rel.dang"))
	whole := subdirFS{prefix: "mod", fsys: confinedFS{root: root}}
	alone := subdirFS{prefix: "mod", fsys: confinedFS{root: mod}, stripPrefix: true}

	t.Run("the workspace root is the root", func(t *testing.T) {
		for _, name := range []string{"mod/abs.dang", "mod/sib.dang"} {
			text, err := fs.ReadFile(whole, name)
			require.NoError(t, err, name)
			require.Equal(t, sharedDangSource, string(text), name)
		}
		_, err := fs.ReadFile(whole, "mod/rel.dang")
		require.ErrorIs(t, err, fs.ErrNotExist)
		require.Equal(t, "readfile mod/rel.dang: no such file or directory", err.Error())
		require.NotContains(t, err.Error(), root)

		info, err := fs.Stat(whole, "mod/sib.dang")
		require.NoError(t, err)
		require.True(t, info.Mode().IsRegular())
		require.EqualValues(t, len(sharedDangSource), info.Size())
		entries, err := fs.ReadDir(whole, "mod")
		require.NoError(t, err)
		var names []string
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		require.Equal(t, []string{"abs.dang", "main.dang", "rel.dang", "sib.dang"}, names)
	})

	t.Run("nothing above the module's directory exists", func(t *testing.T) {
		for _, name := range []string{"shared.dang", ".", "outside.dang"} {
			_, err := fs.Stat(whole, name)
			require.ErrorIs(t, err, fs.ErrNotExist, name)
		}
	})

	t.Run("the directory is the root", func(t *testing.T) {
		text, err := fs.ReadFile(alone, "mod/main.dang")
		require.NoError(t, err)
		require.Equal(t, "type Main {\n  pub n: Int! { 1 }\n}\n", string(text))
		for _, name := range []string{"mod/abs.dang", "mod/sib.dang", "mod/rel.dang"} {
			_, err := fs.ReadFile(alone, name)
			require.ErrorIs(t, err, fs.ErrNotExist, "%s is not in the directory", name)
			require.Equal(t, "readfile "+name+": no such file or directory", err.Error(), "the file is named by its workspace path")
		}
		_, err = fs.ReadFile(alone, "shared.dang")
		require.ErrorIs(t, err, fs.ErrNotExist)
	})

	t.Run("only a regular file or a directory exists", func(t *testing.T) {
		require.NoError(t, syscall.Mkfifo(filepath.Join(mod, "pipe.dang"), 0o600))
		require.NoError(t, os.Mkdir(filepath.Join(root, "sub"), 0o755))
		link(t, "../sub", filepath.Join(mod, "dir.dang"))

		for _, fsys := range []fs.FS{whole, alone} {
			for op, read := range map[string]func() error{
				"readfile": func() error { _, err := fs.ReadFile(fsys, "mod/pipe.dang"); return err },
				"open": func() error {
					f, err := fsys.Open("mod/pipe.dang")
					if err == nil {
						f.Close()
					}
					return err
				},
				"stat": func() error { _, err := fs.Stat(fsys, "mod/pipe.dang"); return err },
			} {
				err := returnsWithin(t, read)
				require.EqualError(t, err, op+" mod/pipe.dang: not a regular file")
			}
		}

		// A link to a directory is a directory: it reads as one, not as a file.
		_, err := fs.ReadFile(whole, "mod/dir.dang")
		require.ErrorIs(t, err, syscall.EISDIR)
		info, err := fs.Stat(whole, "mod/dir.dang")
		require.NoError(t, err)
		require.True(t, info.IsDir())
	})
}

// Only a link can lead a read of a .dang file or dang.toml out of the
// directory, so only a link among them sends the tools to the workspace root.
func TestDangEntriesLinked(t *testing.T) {
	dir := filepath.Join(confinedContext(t), "mod")
	require.False(t, dangEntriesLinked(dir))
	require.False(t, dangEntriesLinked(filepath.Join(dir, "missing")))

	// Links to what the tools do not read, and a directory named like a source.
	link(t, "../fixtures", filepath.Join(dir, "testdata"))
	link(t, "../shared.dang", filepath.Join(dir, "shared.txt"))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "dir.dang"), 0o755))
	require.False(t, dangEntriesLinked(dir))

	link(t, "../../nowhere", filepath.Join(dir, "dang.toml"))
	require.True(t, dangEntriesLinked(dir), "a dang.toml link, though it names nothing")
	require.NoError(t, os.Remove(filepath.Join(dir, "dang.toml")))
	link(t, "main.dang", filepath.Join(dir, "same.dang"))
	require.True(t, dangEntriesLinked(dir), "a .dang link, though it stays in the directory")
}

// The tools find the names a module's own source declares through the file
// system they read it from, and skip a file it does not have, which fails the
// module's own load. They share the memo of the runtime's reads: a source is
// parsed once for both.
func TestModuleDeclaredTypeNamesFS(t *testing.T) {
	parses := countDangParses(t)
	root := confinedContext(t)
	mod := filepath.Join(root, "mod")
	writeDangFilesIn(t, mod, map[string]string{"other.dang": "type Other {\n  pub n: Int! { 1 }\n}\n"})
	link(t, "/shared.dang", filepath.Join(mod, "abs.dang"))
	link(t, "../../outside.dang", filepath.Join(mod, "rel.dang"))
	fsys := subdirFS{prefix: "mod", fsys: confinedFS{root: root}}

	names := moduleDeclaredTypeNamesFS(t.Context(), fsys, "mod", "my-mod")
	require.Equal(t, []string{"MyMod", "Shared", "Main", "Other"}, names, "the file the link names is skipped, not read from beside the root")
	require.Zero(t, declaredTypeNames.Len(), "names of a source not all read are not remembered")

	require.NoError(t, os.Remove(filepath.Join(mod, "rel.dang")))
	require.Equal(t, names, moduleDeclaredTypeNamesFS(t.Context(), fsys, "mod", "my-mod"))
	require.Equal(t, 1, declaredTypeNames.Len())

	// The same source, as files of a directory, is already parsed.
	copyDir := t.TempDir()
	writeDangFilesIn(t, copyDir, map[string]string{
		"abs.dang":   sharedDangSource,
		"main.dang":  "type Main {\n  pub n: Int! { 1 }\n}\n",
		"other.dang": "type Other {\n  pub n: Int! { 1 }\n}\n",
	})
	require.Equal(t, names, moduleDeclaredTypeNames(t.Context(), copyDir, "my-mod"))
	require.Zero(t, *parses)

	var response introspection.Response
	require.NoError(t, json.Unmarshal([]byte(`{"__schema":{"queryType":{"name":"Query"},"types":[{"kind":"OBJECT","name":"Query"}]}}`), &response))
	schema := ensureModuleSelfTypesFS(t.Context(), response.Schema, &core.ModuleSource{ModuleName: "my-mod", ModuleOriginalName: "my-mod"}, fsys, "mod")
	require.Equal(t, []string{"Query", "MyMod", "MyModShared", "MyModMain", "MyModOther"}, typeNames(schema))
	require.Len(t, response.Schema.Types, 1, "the given schema is not modified")
}
