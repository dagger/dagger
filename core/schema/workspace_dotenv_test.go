package schema

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIgnoredByRulesStaysInRoot(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "checkout")
	for _, dir := range []string{"lib", "out"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, dir), 0o700))
	}
	require.NoError(t, os.WriteFile(filepath.Join(root, ".gitignore"), []byte("/.env\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(tmp, "rules"), []byte(".env\n"), 0o600))
	// "/" is root, so this link leads to the checkout's own rules.
	require.NoError(t, os.Symlink("/.gitignore", filepath.Join(root, "lib", ".gitignore")))
	// This link climbs out of root.
	require.NoError(t, os.Symlink("../../rules", filepath.Join(root, "out", ".gitignore")))

	ignored, err := ignoredByRules(root, "lib/.env")
	require.NoError(t, err)
	assert.True(t, ignored, "a link to an absolute path was not read within root")

	ignored, err = ignoredByRules(root, "out/.env")
	require.NoError(t, err)
	assert.False(t, ignored, "rules outside root were read")
}
