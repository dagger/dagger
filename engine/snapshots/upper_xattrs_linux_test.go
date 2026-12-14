package snapshots

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// The xattrs of a root leave out the ones overlayfs keeps for itself, and
// keep every other, including the name a process sets that starts with the
// private prefix and "overlay.", which overlayfs stores escaped and shows as
// plain data.
func TestReadXattrsLeavesOutOnlyThePrivateNamespace(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "root")
	require.NoError(t, os.Mkdir(path, 0o755))
	for name, value := range map[string]string{
		"user.plain":                   "1",
		"user.overlay.uuid":            "2",
		"user.overlay.overlay.escaped": "3",
	} {
		if err := unix.Setxattr(path, name, []byte(value), 0); err != nil {
			t.Skipf("the test's filesystem refuses %s: %v", name, err)
		}
	}

	got, err := readXattrs(path, "user.overlay.")
	require.NoError(t, err)
	require.Equal(t, map[string]string{
		"user.plain":                   "1",
		"user.overlay.overlay.escaped": "3",
	}, got, "on a mount with userxattr, the user.overlay. names are private")

	got, err = readXattrs(path, "trusted.overlay.")
	require.NoError(t, err)
	require.Equal(t, map[string]string{
		"user.plain":                   "1",
		"user.overlay.uuid":            "2",
		"user.overlay.overlay.escaped": "3",
	}, got, "on a mount without userxattr, they are data")
}
