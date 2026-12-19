package core

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	fsutiltypes "github.com/dagger/dagger/internal/fsutil/types"
	"github.com/stretchr/testify/require"
)

func TestPathSets(t *testing.T) {
	cs := &ChangesetPaths{
		Added:    []string{"/a/file1", "/b/file2"},
		Modified: []string{"/c/file3"},
		Removed:  []string{"/d/file4"},
	}

	sets := cs.pathSets()

	// Verify added paths
	_, ok := sets.added["/a/file1"]
	require.True(t, ok)
	_, ok = sets.added["/b/file2"]
	require.True(t, ok)
	_, ok = sets.added["/nonexistent"]
	require.False(t, ok)

	// Verify modified paths
	_, ok = sets.modified["/c/file3"]
	require.True(t, ok)
	_, ok = sets.modified["/nonexistent"]
	require.False(t, ok)

	// Verify removed paths
	_, ok = sets.removed["/d/file4"]
	require.True(t, ok)
	_, ok = sets.removed["/nonexistent"]
	require.False(t, ok)
}

func TestChangesetConflicts(t *testing.T) {
	origin := &ChangesetPaths{
		Added: []string{
			"/path1/file1",
			"/path1/file2",
		},
		Modified: []string{
			"/path1/file3",
			"/path2/filea",
		},
		Removed: []string{
			"/path3/fileb",
		},
	}
	for _, tc := range []struct {
		name          string
		addition      *ChangesetPaths
		expectedError error
	}{
		{
			"no conflicts",
			&ChangesetPaths{
				Added: []string{
					"/path1/file3",
					"/path4/filez",
				},
				Modified: []string{
					"/path4/filex",
				},
				Removed: []string{
					"/path1/file4",
				},
			},
			nil,
		},
		{
			"empty addition",
			&ChangesetPaths{},
			nil,
		},
		{
			"added path",
			&ChangesetPaths{
				Added: []string{
					"/path1/file2",
				},
			},
			ErrAddedTwice,
		},
		{
			"modified",
			&ChangesetPaths{
				Modified: []string{
					"/path1/file3",
				},
			},
			ErrModifiedTwice,
		},
		{
			"modified and deleted",
			&ChangesetPaths{
				Removed: []string{
					"/path2/filea",
				},
			},
			ErrModifiedRemoved,
		},
		{
			"deleted and modified",
			&ChangesetPaths{
				Modified: []string{
					"/path3/fileb",
				},
			},
			ErrModifiedRemoved,
		},
		{
			"removed twice",
			&ChangesetPaths{
				Removed: []string{
					"/path3/fileb",
				},
			},
			nil,
		},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			err := origin.CheckConflicts(tc.addition).Error()
			if tc.expectedError != nil {
				require.ErrorIs(t, err, tc.expectedError)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestChangesetExportFSStampsFiles(t *testing.T) {
	root := t.TempDir()
	for _, p := range []string{"dir/changed.txt", "dir/unchanged.txt", "other.txt"} {
		name := filepath.Join(root, filepath.FromSlash(p))
		require.NoError(t, os.MkdirAll(filepath.Dir(name), 0o755))
		require.NoError(t, os.WriteFile(name, []byte(p), 0o644))
		require.NoError(t, os.Chtimes(name, gitCheckoutTime, gitCheckoutTime))
	}
	require.NoError(t, os.Chtimes(filepath.Join(root, "dir"), gitCheckoutTime, gitCheckoutTime))

	now := time.Now().UnixNano()
	exportFS, err := changesetExportFS(root, map[string]struct{}{"dir": {}, "dir/changed.txt": {}}, now)
	require.NoError(t, err)
	mtimes := map[string]int64{}
	require.NoError(t, exportFS.Walk(context.Background(), "/", func(p string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		mtimes[filepath.ToSlash(p)] = info.Sys().(*fsutiltypes.Stat).ModTime
		return nil
	}))
	require.Equal(t, map[string]int64{
		"dir":             gitCheckoutTime.UnixNano(),
		"dir/changed.txt": now,
	}, mtimes)
}
