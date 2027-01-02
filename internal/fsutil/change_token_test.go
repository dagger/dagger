//go:build linux || darwin

package fsutil

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/dagger/dagger/internal/fsutil/types"
	"github.com/stretchr/testify/require"
)

func TestHostImportChangeToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(path, []byte("file"), 0o644))
	fi, err := os.Stat(path)
	require.NoError(t, err)
	s := fi.Sys().(*syscall.Stat_t)
	ctime := changeTime(s)
	var old, recent, other types.Stat
	setSourceChangeToken(&old, fi, ctime+int64(time.Second))
	require.NotZero(t, old.SourceChangeToken)
	require.False(t, old.SourceChangeRacy)
	setSourceChangeToken(&recent, fi, ctime)
	require.Equal(t, old.SourceChangeToken, recent.SourceChangeToken)
	require.True(t, recent.SourceChangeRacy)

	// Two inodes can have the same ctime.
	s.Ino++
	setSourceChangeToken(&other, fi, ctime+int64(time.Second))
	require.NotEqual(t, old.SourceChangeToken, other.SourceChangeToken)

	plain, err := Stat(path)
	require.NoError(t, err)
	require.Zero(t, plain.SourceChangeToken)
}
