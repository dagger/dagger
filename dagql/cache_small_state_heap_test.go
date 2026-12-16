package dagql

import (
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

// Most rows of the cache hold a few parts, a group that ran on them and no writer,
// and a Go map takes a table of eight slots for its first entry (200 to 350
// bytes) that it keeps after its last entry goes. The gate of a row that ran one
// group holds what that group and its part need, and no table of eight. The rows
// are measured with the part installed and not settled, which is where
// RunNative leaves a part: the token of the task is still in the gate, which the
// retirement of a settled task (cache_part_retire_test.go) lets go of.
func TestGateOfARowThatRanOneGroupHoldsLittle(t *testing.T) {
	// Not parallel: it reads the whole process's heap.
	const rows = 4000
	c := new(Cache)
	c.resultsByID = make(map[sharedResultID]*sharedResult, rows)
	results := make([]*sharedResult, rows)
	for i := range results {
		results[i] = &sharedResult{id: sharedResultID(i + 1)}
		c.resultsByID[results[i].id] = results[i]
	}
	hosts := make([]*PartHost, rows)
	names := newPartGroupNames(1, 1)
	base := heapAfterCollections()
	for i, row := range results {
		hosts[i] = c.partHostFor(row)
		runPartGroups(t, hosts[i], names)
	}
	// What a row holds without the gate is a cell and a host, which the
	// rows of this test share the shape of.
	held := int64(heapAfterCollections()-base) / rows
	runtime.KeepAlive(results)
	runtime.KeepAlive(hosts)
	runtime.KeepAlive(c)

	for _, row := range results {
		gate := row.writerGate()
		require.NotNil(t, gate)
		gate.mu.Lock()
		require.Empty(t, gate.writers, "no writer holds a permit once the group ended")
		gate.mu.Unlock()
	}
	t.Logf("%d rows ran one group of one part each: %d bytes a row", rows, held)
	require.Less(t, held, int64(1000), "a row that ran one group holds more than its gate needs")
}

// The cache keeps the roles of the leases a row may have, and a row has one or
// two of them: a set of them made as a map holds a 48-byte header and a table
// of eight slots for its first role.
func TestLeaseCleanupRolesOfAFewHoldLittle(t *testing.T) {
	// Not parallel: it reads the whole process's heap.
	const rows = 20000
	keys := []snapshotOwnerKey{{Path: "rootfs", Role: "snapshot"}, {Path: "mounts/0", Role: "snapshot"}}
	snapshots := make([]*resultSnapshots, rows)
	for i := range snapshots {
		snapshots[i] = &resultSnapshots{}
	}
	base := heapAfterCollections()
	for _, s := range snapshots {
		s.addLeaseCleanupRoleLocked(keys[0])
		s.addLeaseCleanupRoleLocked(keys[0])
	}
	one := int64(heapAfterCollections()-base) / rows
	for _, s := range snapshots {
		require.Len(t, s.leaseCleanupRoles, 1, "a role added twice is held once")
		s.addLeaseCleanupRoleLocked(keys[1])
	}
	two := int64(heapAfterCollections()-base) / rows
	runtime.KeepAlive(snapshots)

	t.Logf("%d rows hold one role: %d bytes a row; two: %d", rows, one, two)
	for _, s := range snapshots {
		require.Len(t, s.leaseCleanupRoles, 2, "a row holds each of its two roles")
	}
	require.Less(t, one, int64(100), "a row with one role holds more than the role")
	require.Less(t, two, int64(150), "a row with two roles holds more than the roles")
}
