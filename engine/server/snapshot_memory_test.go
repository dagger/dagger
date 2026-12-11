package server

import (
	"path/filepath"
	"testing"

	bolt "go.etcd.io/bbolt"

	"github.com/stretchr/testify/require"

	bkcache "github.com/dagger/dagger/engine/snapshots"
)

// snapshotManagerWithMemory is a snapshot manager that reports a size.
type snapshotManagerWithMemory struct {
	bkcache.SnapshotManager
	bytes int64
}

func (m *snapshotManagerWithMemory) MemoryBytes() int64 { return m.bytes }

// What the engine reports for its snapshots is what its in-memory metadata
// databases hold, with what the snapshot manager holds. The databases are
// counted for the whole process, so the test reads them before and after it
// opens one, and the other tests of the package can only add to what it reads.
func TestSnapshotMemoryBytesSumsTheMetadataDatabasesAndTheSnapshotManager(t *testing.T) {
	manager := &snapshotManagerWithMemory{}
	report := snapshotMemoryBytes(manager)
	before := report()

	db, err := bolt.Open(filepath.Join(t.TempDir(), "meta.db"), 0o600, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	require.NoError(t, db.Update(func(tx *bolt.Tx) error {
		bucket, err := tx.CreateBucket([]byte("snapshots"))
		if err != nil {
			return err
		}
		return bucket.Put([]byte("key"), make([]byte, 4096))
	}))
	require.GreaterOrEqual(t, report()-before, int64(4096), "the database's records count")

	manager.bytes = 1 << 40
	require.GreaterOrEqual(t, report(), int64(1<<40), "the manager's bytes count")
}
