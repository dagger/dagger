package dagql

import (
	"fmt"
	"hash/maphash"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql/persistdb"
)

// keptFromImportedRows gives each entry the fingerprint of its own rows, in
// whatever order the rows come, when a row repeats, and with rows among them
// that name no saved entry.
func TestKeptFromImportedRowsGivesEachEntryItsRows(t *testing.T) {
	t.Parallel()
	seed := maphash.MakeSeed()
	var results []importedResultRow
	for _, id := range []int64{3, 5, 9, 12} {
		results = append(results, importedResultRow{MirrorResult: persistdb.MirrorResult{ID: id}})
	}
	// 1, 7 and 99 name no entry: below, between and above the saved numbers.
	var deps []persistdb.MirrorResultDep
	var links []persistdb.MirrorResultSnapshotLink
	for i, id := range []int64{9, 9, 3, 9, 7, 7, 9, 1, 99, 12, 3, 3} {
		deps = append(deps, persistdb.MirrorResultDep{ParentResultID: id, DepResultID: int64(i % 5)})
		links = append(links, persistdb.MirrorResultSnapshotLink{ResultID: id, RefKey: "ref", Role: fmt.Sprint(i % 5)})
	}

	kept := keptFromImportedRows(seed, results, nil, nil, nil, nil, nil, nil, nil, nil, nil, deps, links, nil, nil, nil, nil, nil)

	require.Len(t, kept.entries, len(results))
	for i, result := range results {
		var wantDeps, wantLinks rowsPrint
		for _, row := range deps {
			if row.ParentResultID == result.ID {
				wantDeps.add(rowPrint(seed, row))
			}
		}
		for _, row := range links {
			if row.ResultID == result.ID {
				wantLinks.add(rowPrint(seed, row))
			}
		}
		entry := kept.entries[i]
		require.Equal(t, sharedResultID(result.ID), entry.id)
		require.Equal(t, wantDeps.value(seed), entry.deps, "dependencies of entry %d", result.ID)
		require.Equal(t, recordPrint(seed, result.recordBytes, wantLinks), entry.record, "snapshot links of entry %d", result.ID)
	}
}
