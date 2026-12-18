package core

import (
	"context"
	"os"
	"path/filepath"

	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

// moduleRecommendCatalog is the catalog that TestModuleRecommend gives the
// CLI. Its module is one that dagger.io does not publish, so the test passes
// only when the CLI reads this catalog.
const moduleRecommendCatalog = `{
	"version": 1,
	"modules": [
		{
			"name": "ruff-from-the-test-catalog",
			"kind": "module",
			"ref": "example.com/test-catalog/ruff",
			"description": "Recommended for a ruff config file",
			"recommend": {"anyOf": [{"glob": "**/ruff.toml"}, {"glob": "**/.ruff.toml"}]}
		}
	]
}`

func (WorkspaceSuite) TestModuleRecommend(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	initGitRepo(ctx, t, workdir)

	// The CLI uses a cached catalog that is under an hour old as it is, and
	// fetches https://dagger.io/modules.json only without one. A cache
	// directory of its own, with a catalog the test just wrote, keeps the
	// test off the network.
	cacheHome := t.TempDir()
	catalogPath := filepath.Join(cacheHome, "dagger", "modules.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(catalogPath), 0o755))
	require.NoError(t, os.WriteFile(catalogPath, []byte(moduleRecommendCatalog), 0o644))
	recommend := func(args ...string) ([]byte, error) {
		cmd := hostDaggerCommandRaw(ctx, t, workdir, args...)
		cmd.Env = append(cmd.Env, "XDG_CACHE_HOME="+cacheHome)
		return cmd.CombinedOutput()
	}

	out, err := recommend("mod", "recommend", "--auto-apply")
	require.NoError(t, err, "%s", out)
	require.Contains(t, string(out), "No recommendations.")
	require.NoFileExists(t, filepath.Join(workdir, "dagger.toml"))

	require.NoError(t, os.WriteFile(filepath.Join(workdir, ".ruff.toml"), []byte("line-length = 88\n"), 0o644))
	for _, command := range []string{"mod", "module"} {
		out, err := recommend(command, "recommend")
		require.NoError(t, err, "%s", out)
		require.Contains(t, string(out), "No modules were installed. Run the commands for the modules you select.")
		require.Contains(t, string(out), "dagger module install example.com/test-catalog/ruff")
		require.NotContains(t, string(out), "Cloud account")
		require.NotContains(t, string(out), "Workspace migration")
		require.NotContains(t, string(out), "Setup complete.")
		require.NoFileExists(t, filepath.Join(workdir, "dagger.toml"))
	}
}
