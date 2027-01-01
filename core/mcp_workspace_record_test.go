package core

import (
	"io/fs"
	"syscall"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/require"
)

func TestPatchKeepsMetadata(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		mode    fs.FileMode
		uid     uint32
		created bool
		want    bool
	}{
		{name: "file", mode: 0o644, want: true},
		{name: "executable", mode: 0o755, want: true},
		{name: "private file", mode: 0o600},
		{name: "setuid", mode: 0o755 | fs.ModeSetuid},
		{name: "another owner", mode: 0o644, uid: 1000},
		{name: "symlink", mode: 0o777 | fs.ModeSymlink, want: true},
		{name: "directory", mode: 0o755 | fs.ModeDir, want: true},
		{name: "private directory", mode: 0o700 | fs.ModeDir},
		{name: "directory created with its mode", mode: 0o700 | fs.ModeDir, created: true, want: true},
		{name: "sticky directory", mode: 0o777 | fs.ModeDir | fs.ModeSticky, created: true},
		{name: "socket", mode: 0o644 | fs.ModeSocket},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, patchKeepsMetadata(nil, metadataInfo(t, tc.mode, tc.uid), tc.created))
		})
	}
}

// Git shows no change in most of these, so an empty patch would undo them.
func TestPatchKeepsChangedMetadata(t *testing.T) {
	t.Parallel()
	type meta struct {
		mode fs.FileMode
		uid  uint32
	}
	for _, tc := range []struct {
		name          string
		before, after meta
		want          bool
	}{
		{"same file", meta{mode: 0o644}, meta{mode: 0o644}, true},
		{"made executable", meta{mode: 0o644}, meta{mode: 0o755}, true},
		{"private file opened up", meta{mode: 0o600}, meta{mode: 0o644}, false},
		{"file given to root", meta{mode: 0o644, uid: 1000}, meta{mode: 0o644}, false},
		{"same directory", meta{mode: 0o777 | fs.ModeDir, uid: 1000}, meta{mode: 0o777 | fs.ModeDir, uid: 1000}, true},
		{"private directory opened up", meta{mode: 0o700 | fs.ModeDir}, meta{mode: 0o755 | fs.ModeDir}, false},
		{"directory given to root", meta{mode: 0o755 | fs.ModeDir, uid: 1000}, meta{mode: 0o755 | fs.ModeDir}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before, after := metadataInfo(t, tc.before.mode, tc.before.uid), metadataInfo(t, tc.after.mode, tc.after.uid)
			require.Equal(t, tc.want, patchKeepsMetadata(before, after, false))
		})
	}
}

func metadataInfo(t *testing.T, mode fs.FileMode, uid uint32) fs.FileInfo {
	t.Helper()
	info, err := fstest.MapFS{"it": {Mode: mode, Sys: &syscall.Stat_t{Uid: uid}}}.Lstat("it")
	require.NoError(t, err)
	return info
}
