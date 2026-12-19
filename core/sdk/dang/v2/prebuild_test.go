package dangv2

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/stretchr/testify/require"
	"github.com/vito/dang/v2/pkg/dang"

	"github.com/dagger/dagger/core"
)

// recordDangParses records the files parseDangSource parses until the test
// ends, and gives the test its own empty memo of declared type names. Tests
// using it must not run in parallel.
func recordDangParses(t *testing.T) *[]string {
	t.Helper()
	var parsed []string
	origParse, origNames := parseDangSource, declaredTypeNames
	parseDangSource = func(ctx context.Context, filename string) (*dang.FileBlock, error) {
		parsed = append(parsed, filename)
		return origParse(ctx, filename)
	}
	fresh, err := lru.New[string, []string](8)
	require.NoError(t, err)
	declaredTypeNames = fresh
	t.Cleanup(func() { parseDangSource, declaredTypeNames = origParse, origNames })
	return &parsed
}

// The prebuild reads a module's source as the module's load does, within the
// root of the mount of the module's context: a link to a file the root does not
// have is a source it cannot read, which it leaves to the load, and nothing is
// parsed.
func TestPrebuildSourceTypesReadsWithinTheContext(t *testing.T) {
	useStagedDangDirs(t, maxStagedDangSources)
	parsed := recordDangParses(t)
	root := confinedContext(t)
	mod := filepath.Join(root, "mod")
	src := &core.ModuleSource{ModuleOriginalName: "probe", SourceSubpath: "mod"}

	for name, setup := range map[string]func(){
		"a link above the context": func() { link(t, "../../outside.dang", filepath.Join(mod, "x.dang")) },
		"a link to a directory": func() {
			require.NoError(t, os.Mkdir(filepath.Join(root, "sub"), 0o755))
			link(t, "../sub", filepath.Join(mod, "x.dang"))
		},
	} {
		setup()
		require.False(t, prebuildSourceTypes(t.Context(), root, src), name)
		require.Empty(t, *parsed, "%s: nothing is parsed", name)
		require.NoError(t, os.Remove(filepath.Join(mod, "x.dang")))
	}

	// Links within the context are the source, whichever way they name it.
	link(t, "/shared.dang", filepath.Join(mod, "abs.dang"))
	link(t, "../shared.dang", filepath.Join(mod, "sib.dang"))
	require.True(t, prebuildSourceTypes(t.Context(), root, src))
	require.NotEmpty(t, *parsed)
	for _, file := range *parsed {
		require.True(t, strings.HasPrefix(file, stagedDangSources.root+string(filepath.Separator)), "%s is parsed from the staged source", file)
	}
	require.Equal(t, []string{"Probe", "Shared", "Main"}, moduleDeclaredTypeNames(t.Context(), stagedDir(t, root, src), "probe"))
}

// stagedDir is the directory the source of src, in root, is staged in.
func stagedDir(t *testing.T, root string, src *core.ModuleSource) string {
	t.Helper()
	source, err := stageDangSource(t.Context(), root, src.SourceSubpath, src.ModuleOriginalName)
	require.NoError(t, err)
	t.Cleanup(source.release)
	return source.dir
}
