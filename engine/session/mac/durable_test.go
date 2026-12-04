package mac

import (
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDurablePreparationRequiresPinnedBaseAndParent(t *testing.T) {
	p := NewProvider(t.Context(), "host")
	t.Cleanup(func() { require.NoError(t, p.Close()) })
	m := machine{MacOSBuild: "build", Revision: "one"}
	request := &Preparation{Environment: "base", Command: &Command{CacheKey: "pinned-input"}}
	require.False(t, p.permitsDurablePreparation(m, request))
	m.CacheSystemSnapshots = true
	require.True(t, p.permitsDurablePreparation(m, request))
	request.Parent = "parent"
	p.recordSnapshot(request.Parent, snapshotRecord{Environment: request.Environment})
	require.False(t, p.permitsDurablePreparation(m, request))
	p.recordSnapshot(request.Parent, snapshotRecord{Environment: request.Environment, Persistent: true})
	require.True(t, p.permitsDurablePreparation(m, request))
	request.Command.CacheKey = ""
	require.False(t, p.permitsDurablePreparation(m, request))
}

func TestSnapshotCatalogCollectionKeepsLockedSnapshots(t *testing.T) {
	ctx := t.Context()
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "lume"), []byte("#!/bin/sh\nexit 0\n"), 0700))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	catalog := snapshotCatalog(t.TempDir())
	const key = "recipe-test"
	state := durableState{ID: durableVMNamePrefix + rand.Text(), Ready: true}
	require.NoError(t, catalog.write(key, state))
	read, err := catalog.read(key)
	require.NoError(t, err)
	require.Equal(t, state, read)
	old := time.Now().Add(-48 * time.Hour)
	require.NoError(t, os.Chtimes(catalog.path(key), old, old))
	cutoff := time.Now().Add(-24 * time.Hour)

	lock := catalog.lock(state.ID)
	require.NoError(t, lockSnapshot(ctx, lock, true))
	catalog.collect(ctx, cutoff)
	require.FileExists(t, catalog.path(key))
	require.NoError(t, lock.Close())
	catalog.collect(ctx, cutoff)
	require.NoFileExists(t, catalog.path(key))
}
