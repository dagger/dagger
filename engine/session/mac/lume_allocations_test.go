package mac

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLumeAllocationReaperKeepsActiveAndUnrelatedVMs(t *testing.T) {
	ctx := t.Context()
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	log := filepath.Join(t.TempDir(), "removed")
	t.Setenv("DAGGER_TEST_LUME_REMOVED", log)
	require.NoError(t, os.WriteFile(filepath.Join(bin, "lume"), []byte(`#!/bin/sh
case "$1" in
  ls) printf '[]' ;;
  stop) exit 0 ;;
  delete) printf '%s\n' "$2" >> "$DAGGER_TEST_LUME_REMOVED" ;;
  *) exit 2 ;;
esac
`), 0700))
	j := lumeAllocationJournal(t.TempDir())
	active, err := j.begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, active.finish(true)) })
	require.NoError(t, active.cloned())
	orphan, err := j.begin(ctx)
	require.NoError(t, err)
	require.NoError(t, orphan.cloned())
	require.NoError(t, orphan.lock.Close())
	starting, err := j.begin(ctx)
	require.NoError(t, err)
	require.NoError(t, starting.lock.Close())
	const unrelated = "unrelated-vm"
	require.NoError(t, os.WriteFile(j.path(unrelated), []byte(clonedLumeAllocation), 0600))

	j.reap(ctx)
	require.FileExists(t, j.path(active.vm))
	require.FileExists(t, j.path(starting.vm))
	require.FileExists(t, j.path(unrelated))
	require.NoFileExists(t, j.path(orphan.vm))
	data, err := os.ReadFile(log)
	require.NoError(t, err)
	require.Equal(t, orphan.vm, strings.TrimSpace(string(data)))

	old := time.Now().Add(-2 * unsettledLumeCloneAge)
	require.NoError(t, os.Chtimes(j.path(starting.vm), old, old))
	j.reap(ctx)
	require.NoFileExists(t, j.path(starting.vm))
	data, err = os.ReadFile(log)
	require.NoError(t, err)
	require.Equal(t, []string{orphan.vm, starting.vm}, strings.Fields(string(data)))
}
