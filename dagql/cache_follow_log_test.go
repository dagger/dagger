package dagql

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	persistdb "github.com/dagger/dagger/dagql/persistdb"
	"github.com/stretchr/testify/require"
)

// saveLogUnit names a unit of the store as the save log does.
type saveLogUnit struct {
	kind int
	id   int64
	key  string
}

// saveLogUnitTables are the tables that hold each kind of unit's rows, with
// the columns that name the unit in each: idColumn, for a unit named by a
// number, or keyColumns, for one named by text.
var saveLogUnitTables = []struct {
	kind       int
	table      string
	idColumn   string
	keyColumns []string
}{
	{kind: persistdb.SaveLogResult, table: "results", idColumn: "id"},
	{kind: persistdb.SaveLogResult, table: "result_records", idColumn: "result_id"},
	{kind: persistdb.SaveLogResult, table: "result_snapshot_links", idColumn: "result_id"},
	{kind: persistdb.SaveLogResult, table: "persisted_edges", idColumn: "result_id"},
	{kind: persistdb.SaveLogResult, table: "result_taught", idColumn: "result_id"},
	{kind: persistdb.SaveLogResult, table: "result_calls", idColumn: "result_id"},
	{kind: persistdb.SaveLogResult, table: "result_reads", idColumn: "result_id"},
	{kind: persistdb.SaveLogResult, table: "result_deps", idColumn: "parent_result_id"},
	{kind: persistdb.SaveLogResult, table: "result_output_eq_classes", idColumn: "result_id"},
	{kind: persistdb.SaveLogClass, table: "eq_classes", idColumn: "id"},
	{kind: persistdb.SaveLogClass, table: "eq_class_digests", idColumn: "eq_class_id"},
	{kind: persistdb.SaveLogTerm, table: "terms", idColumn: "id"},
	{kind: persistdb.SaveLogTerm, table: "term_inputs", idColumn: "term_id"},
	{kind: persistdb.SaveLogReadTerm, table: "read_terms", idColumn: "id"},
	{kind: persistdb.SaveLogReadTerm, table: "read_term_inputs", idColumn: "read_term_id"},
	{kind: persistdb.SaveLogReadPlan, table: "read_plans", keyColumns: []string{"digest"}},
	{kind: persistdb.SaveLogReadSlot, table: "read_plan_slots", keyColumns: []string{"base_self_digest", "plan_digest"}},
}

// saveLogUnits reads every unit the store holds, each with all its rows in
// every table, printed: two reads of a unit are equal when it has not changed.
func saveLogUnits(t *testing.T, ctx context.Context, db *sql.DB) map[saveLogUnit]string {
	t.Helper()
	units := map[saveLogUnit]string{}
	for _, ut := range saveLogUnitTables {
		rows, err := db.QueryContext(ctx, "SELECT * FROM "+ut.table)
		require.NoError(t, err)
		cols, err := rows.Columns()
		require.NoError(t, err)
		column := func(name string) int {
			i := slices.Index(cols, name)
			require.GreaterOrEqual(t, i, 0, "%s has a column %s", ut.table, name)
			return i
		}
		printed := map[saveLogUnit][]string{}
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			require.NoError(t, rows.Scan(ptrs...))
			unit := saveLogUnit{kind: ut.kind}
			if ut.idColumn != "" {
				id, ok := vals[column(ut.idColumn)].(int64)
				require.True(t, ok)
				unit.id = id
			}
			var key []string
			for _, name := range ut.keyColumns {
				key = append(key, fmt.Sprint(vals[column(name)]))
			}
			unit.key = strings.Join(key, "\n")
			printed[unit] = append(printed[unit], fmt.Sprintf("%q", vals))
		}
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
		for unit, rows := range printed {
			slices.Sort(rows)
			units[unit] += ut.table + ": " + strings.Join(rows, "; ") + "\n"
		}
	}
	return units
}

// saveLogOf returns the rows of the log, by save.
func saveLogOf(t *testing.T, ctx context.Context, c *Cache) map[int64][]persistdb.SaveLogRow {
	t.Helper()
	rows, err := c.pdb.SaveLogRows(ctx, 0)
	require.NoError(t, err)
	bySave := map[int64][]persistdb.SaveLogRow{}
	for _, row := range rows {
		bySave[row.Seq] = append(bySave[row.Seq], row)
	}
	return bySave
}

// checkSaveLog checks the rows of one save against the units the store held
// before it and holds after: the log names the save, every unit that is new
// or whose rows changed as written, and every unit the save deleted as gone,
// and names no unit as written that the store does not hold, or as gone that
// it does.
func checkSaveLog(t *testing.T, rows []persistdb.SaveLogRow, seq int64, before, after map[saveLogUnit]string) (written, gone []saveLogUnit) {
	t.Helper()
	require.Contains(t, rows, persistdb.SaveLogRow{Seq: seq, Kind: persistdb.SaveLogSave}, "the log names the save")
	named := map[saveLogUnit]bool{}
	for _, row := range rows {
		if row.Kind == persistdb.SaveLogSave {
			continue
		}
		unit := saveLogUnit{kind: row.Kind, id: row.ID, key: row.Key}
		named[unit] = row.Gone
		_, held := after[unit]
		require.NotEqual(t, row.Gone, held, "a unit is named gone when the store no longer holds it, and written when it does: %+v", row)
	}
	for unit, state := range after {
		if before[unit] == state {
			continue
		}
		gone, found := named[unit]
		require.True(t, found, "the save changed %+v, and the log does not name it", unit)
		require.False(t, gone)
		written = append(written, unit)
	}
	for unit := range before {
		if _, held := after[unit]; held {
			continue
		}
		gone, found := named[unit]
		require.True(t, found, "the save deleted %+v, and the log does not name it", unit)
		require.True(t, gone)
	}
	for unit, isGone := range named {
		if isGone {
			require.Contains(t, before, unit, "a unit the log names gone was held before the save: %+v", unit)
			gone = append(gone, unit)
		}
	}
	return written, gone
}

func saveLogRowsCount(rows []persistdb.SaveLogRow, kind int, gone bool) int {
	n := 0
	for _, row := range rows {
		if row.Kind == kind && row.Gone == gone {
			n++
		}
	}
	return n
}

// A save writes the log only while a follower is attached, and then names
// the save and each unit it wrote or deleted, in the transaction that wrote
// the rows. The log of a save that changed nothing names the save alone, so
// the saves of a range of numbers can be told whole.
func TestASaveLogsTheUnitsItWritesAndDeletesWhileAFollowerIsAttached(t *testing.T) {
	t.Parallel()
	ctx, cloud := storedPersistenceTestCloud(t, filepath.Join(t.TempDir(), "cloud.db"))
	defer func() { require.NoError(t, cloud.Close(ctx)) }()

	a, _ := mergeTestSource(t, "log-a", "value")
	storedPersistenceTestMerge(t, ctx, cloud, a)
	require.NoError(t, cloud.Checkpoint(ctx))
	require.Empty(t, saveLogOf(t, ctx, cloud), "no follower is attached: the save writes no log")
	last, ok, err := cloud.pdb.SelectMetaValue(ctx, persistdb.MetaKeySaveSeq)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "1", last, "but it numbers the save: a follower that did not read it finds the log missing it")

	detach, err := cloud.AttachFollower(ctx)
	require.NoError(t, err)
	defer detach()
	require.Empty(t, saveLogOf(t, ctx, cloud), "the log starts empty")

	// A new value.
	before := saveLogUnits(t, ctx, cloud.sqlDB)
	b, _ := mergeTestSource(t, "log-b", "value-b")
	rootB := storedPersistenceTestMerge(t, ctx, cloud, b)[0]
	require.NoError(t, cloud.Checkpoint(ctx))
	after := saveLogUnits(t, ctx, cloud.sqlDB)
	saves := saveLogOf(t, ctx, cloud)
	require.Len(t, saves, 1)
	written, gone := checkSaveLog(t, saves[2], 2, before, after)
	require.NotEmpty(t, written, "the save wrote the new value's units")
	require.Empty(t, gone)
	require.Equal(t, cloud.PersistedWritten(), saveLogRowsCount(saves[2], persistdb.SaveLogResult, false), "the log names the entries the save counts as written")

	// A value that goes: its entries are collected once the last holding goes.
	before = after
	_, removed, _, err := cloud.removePrunedEdge(ctx, sharedResultID(rootB))
	require.NoError(t, err)
	require.True(t, removed)
	_, _, err = cloud.CollectRemoteHoldings(ctx, cloud.ReleaseRemoteCache(ctx, "cache-a").Candidates, nil)
	require.NoError(t, err)
	require.NoError(t, cloud.Checkpoint(ctx))
	after = saveLogUnits(t, ctx, cloud.sqlDB)
	saves = saveLogOf(t, ctx, cloud)
	_, gone = checkSaveLog(t, saves[3], 3, before, after)
	require.NotEmpty(t, gone, "the save deleted the value's entries")
	require.Positive(t, saveLogRowsCount(saves[3], persistdb.SaveLogResult, true))

	// A save that changes nothing.
	for seq := int64(4); seq <= 5; seq++ {
		before = after
		require.NoError(t, cloud.Checkpoint(ctx))
		after = saveLogUnits(t, ctx, cloud.sqlDB)
		saves = saveLogOf(t, ctx, cloud)
		checkSaveLog(t, saves[seq], seq, before, after)
	}
	require.Equal(t, []persistdb.SaveLogRow{{Seq: 5, Kind: persistdb.SaveLogSave}}, saves[5], "a save that changed nothing names itself alone")
	require.Equal(t, before, after)
}

// The log names a unit of each kind the save writes or deletes, with the key
// of each. A result is named only when the save wrote a row of it: a record
// the save found unchanged is not one.
func TestTheSaveLogNamesEveryKindOfUnit(t *testing.T) {
	t.Parallel()
	ctx, cloud := storedPersistenceTestCloud(t, filepath.Join(t.TempDir(), "cloud.db"))
	defer func() { require.NoError(t, cloud.Close(ctx)) }()
	detach, err := cloud.AttachFollower(ctx)
	require.NoError(t, err)
	defer detach()

	snapshot := persistStateSnapshot{
		results: []persistResultSnapshot{
			{resultID: 7, write: persistWriteRow},
			{resultID: 8, write: persistWriteRecord},
			{resultID: 9, write: persistWriteRecord, recordWritten: true},
			{resultID: 10, write: persistWriteDeps | persistWriteRecord},
		},
		terms:         []persistTermSnapshot{{row: persistdb.MirrorTerm{ID: 3}}},
		classes:       []persistClassSnapshot{{id: 4}},
		readTerms:     []persistReadTermSnapshot{{row: persistdb.MirrorReadTerm{ID: 5}}},
		readPlans:     []persistdb.MirrorReadPlan{{Digest: "plan-1"}},
		readSlots:     []persistdb.MirrorReadPlanSlot{{BaseSelfDigest: "base-1", PlanDigest: "plan-1"}},
		goneResults:   []int64{1},
		goneTerms:     []int64{2},
		goneClasses:   []int64{3},
		goneReadTerms: []int64{4},
		goneReadPlans: []string{"plan-0"},
		goneReadSlots: []persistReadSlotKey{{base: "base-0", plan: "plan-0"}},
	}
	tx, err := cloud.sqlDB.BeginTx(ctx, nil)
	require.NoError(t, err)
	require.NoError(t, cloud.writeSaveLog(ctx, cloud.pdb.WithTx(tx), &snapshot, true))
	require.NoError(t, tx.Commit())

	slot := func(base, plan string) string { return persistdb.SaveLogSlotKey(base, plan) }
	require.Equal(t, []persistdb.SaveLogRow{
		{Seq: 1, Kind: persistdb.SaveLogSave},
		{Seq: 1, Kind: persistdb.SaveLogResult, ID: 1, Gone: true},
		{Seq: 1, Kind: persistdb.SaveLogResult, ID: 7},
		{Seq: 1, Kind: persistdb.SaveLogResult, ID: 9},
		{Seq: 1, Kind: persistdb.SaveLogResult, ID: 10},
		{Seq: 1, Kind: persistdb.SaveLogTerm, ID: 2, Gone: true},
		{Seq: 1, Kind: persistdb.SaveLogTerm, ID: 3},
		{Seq: 1, Kind: persistdb.SaveLogClass, ID: 3, Gone: true},
		{Seq: 1, Kind: persistdb.SaveLogClass, ID: 4},
		{Seq: 1, Kind: persistdb.SaveLogReadTerm, ID: 4, Gone: true},
		{Seq: 1, Kind: persistdb.SaveLogReadTerm, ID: 5},
		{Seq: 1, Kind: persistdb.SaveLogReadPlan, Key: "plan-0", Gone: true},
		{Seq: 1, Kind: persistdb.SaveLogReadPlan, Key: "plan-1"},
		{Seq: 1, Kind: persistdb.SaveLogReadSlot, Key: slot("base-0", "plan-0"), Gone: true},
		{Seq: 1, Kind: persistdb.SaveLogReadSlot, Key: slot("base-1", "plan-1")},
	}, saveLogOf(t, ctx, cloud)[1])
	base, plan, ok := persistdb.SplitSaveLogSlotKey(slot("base-1", "plan-1"))
	require.True(t, ok)
	require.Equal(t, [2]string{"base-1", "plan-1"}, [2]string{base, plan})
}

// The log is written for as long as a follower is attached. The save after the
// first attach deletes what an earlier process left, which is not the log of
// the saves to come, and the save after the last detach deletes the log. The
// save numbers go on across the cache's opens, so a follower's position taken
// from an earlier open compares with the later saves.
func TestTheSaveLogIsKeptWhileAFollowerIsAttached(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "cloud.db")
	ctx, cloud := storedPersistenceTestCloud(t, path)
	stale := func() {
		t.Helper()
		_, err := cloud.sqlDB.ExecContext(ctx, `INSERT INTO save_log (seq, kind, id, key, gone) VALUES (9, ?, 1, '', 0)`, persistdb.SaveLogResult)
		require.NoError(t, err)
	}

	stale()
	first, err := cloud.AttachFollower(ctx)
	require.NoError(t, err)
	require.Len(t, saveLogOf(t, ctx, cloud), 1, "the attach itself writes nothing")
	a, _ := mergeTestSource(t, "log-kept-a", "value")
	storedPersistenceTestMerge(t, ctx, cloud, a)
	require.NoError(t, cloud.Checkpoint(ctx))
	require.Equal(t, []int64{1}, saveLogSeqs(t, ctx, cloud), "the first save deletes what an earlier process left")

	second, err := cloud.AttachFollower(ctx)
	require.NoError(t, err)
	require.Len(t, saveLogOf(t, ctx, cloud), 1, "a second follower reads the same log")
	first()
	first()
	require.Len(t, saveLogOf(t, ctx, cloud), 1, "a detach that is not the last leaves it, and a second call of it does nothing")
	require.EqualValues(t, 1, cloud.followers.Load())
	b, _ := mergeTestSource(t, "log-kept-b", "value")
	storedPersistenceTestMerge(t, ctx, cloud, b)
	require.NoError(t, cloud.Checkpoint(ctx))
	require.Equal(t, []int64{1, 2}, saveLogSeqs(t, ctx, cloud), "the log goes on for the follower that is attached")
	second()
	require.Zero(t, cloud.followers.Load())
	require.Equal(t, []int64{1, 2}, saveLogSeqs(t, ctx, cloud), "the detach itself writes nothing")

	c, _ := mergeTestSource(t, "log-kept-c", "value")
	storedPersistenceTestMerge(t, ctx, cloud, c)
	require.NoError(t, cloud.Checkpoint(ctx))
	require.Empty(t, saveLogOf(t, ctx, cloud), "no follower is attached: the save after the last detach deletes the log, and writes none")

	// The numbers go on across opens.
	again, err := cloud.AttachFollower(ctx)
	require.NoError(t, err)
	d, _ := mergeTestSource(t, "log-kept-d", "value")
	storedPersistenceTestMerge(t, ctx, cloud, d)
	require.NoError(t, cloud.Checkpoint(ctx))
	require.Equal(t, []int64{4}, saveLogSeqs(t, ctx, cloud), "the save before it, which logged nothing, has its number")
	// The close makes a save of its own, as the last follower to attach, which
	// has not detached, would read it.
	require.NoError(t, cloud.Close(ctx))
	again()
	ctx, cloud = storedPersistenceTestCloud(t, path)
	defer func() { require.NoError(t, cloud.Close(ctx)) }()
	require.Equal(t, []int64{4, 5}, saveLogSeqs(t, ctx, cloud), "the save the close made is in the log the next open finds")
	stale()
	last, err := cloud.AttachFollower(ctx)
	require.NoError(t, err)
	defer last()
	e, _ := mergeTestSource(t, "log-kept-e", "value")
	storedPersistenceTestMerge(t, ctx, cloud, e)
	require.NoError(t, cloud.Checkpoint(ctx))
	require.Equal(t, []int64{6}, saveLogSeqs(t, ctx, cloud), "the next save has the next number after the close's, and the rows an earlier open left are gone")
}

// saveLogSeqs are the numbers of the saves the log names, in order.
func saveLogSeqs(t *testing.T, ctx context.Context, c *Cache) []int64 {
	t.Helper()
	return slices.Sorted(maps.Keys(saveLogOf(t, ctx, c)))
}

// An attach waits for a save that is running, which does not write the log:
// a follower that reads the store after the attach returns finds the log of
// every save after what it read.
func TestAttachingAFollowerWaitsForTheSaveThatIsRunning(t *testing.T) {
	t.Parallel()
	ctx, cloud := storedPersistenceTestCloud(t, filepath.Join(t.TempDir(), "cloud.db"))
	defer func() { require.NoError(t, cloud.Close(ctx)) }()

	// A save holds checkpointMu from its read of the store to its checkpoint.
	cloud.checkpointMu.Lock()
	type attached struct {
		detach func()
		err    error
	}
	done := make(chan attached, 1)
	go func() {
		detach, err := cloud.AttachFollower(ctx)
		done <- attached{detach, err}
	}()
	select {
	case <-done:
		t.Fatal("the attach returned while a save was running")
	case <-time.After(100 * time.Millisecond):
	}
	require.Zero(t, cloud.followers.Load(), "the save in progress does not see the follower")
	cloud.checkpointMu.Unlock()
	got := <-done
	require.NoError(t, got.err)
	defer got.detach()
	require.EqualValues(t, 1, cloud.followers.Load())
}

// Only a blob-backed cache's saves are followed.
func TestAnEnginesCacheHasNoFollowers(t *testing.T) {
	t.Parallel()
	ctx := cacheTestContext(t.Context())
	engine, err := NewCache(ctx, filepath.Join(t.TempDir(), "engine.db"), nil, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, engine.CloseDiscardingPersistence()) }()
	_, err = engine.AttachFollower(ctx)
	require.ErrorContains(t, err, "no blob store")
}

// A follower holds a read transaction while it restores its copy, and a
// TRUNCATE checkpoint waits for a reader that is behind the write-ahead log,
// up to the database's busy timeout, with the save's write lock held. With a
// follower attached a save's checkpoint copies what it can and does not wait,
// and the log is truncated by the first save after the last detach.
func TestASaveDoesNotWaitForAFollowersRead(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "cloud.db")
	ctx, cloud := storedPersistenceTestCloud(t, path)
	defer func() { require.NoError(t, cloud.Close(ctx)) }()
	walSize := func() int64 {
		info, err := os.Stat(path + "-wal")
		require.NoError(t, err)
		return info.Size()
	}

	a, _ := mergeTestSource(t, "log-wal-a", "value")
	storedPersistenceTestMerge(t, ctx, cloud, a)
	require.NoError(t, cloud.Checkpoint(ctx))
	require.Zero(t, walSize(), "a save with no follower attached truncates the log")

	detach, err := cloud.AttachFollower(ctx)
	require.NoError(t, err)
	// The follower's read of the store, begun before the next save.
	conn, err := cloud.sqlDB.Conn(ctx)
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.ExecContext(ctx, "BEGIN")
	require.NoError(t, err)
	var results int
	require.NoError(t, conn.QueryRowContext(ctx, "SELECT count(*) FROM results").Scan(&results))

	b, _ := mergeTestSource(t, "log-wal-b", "value")
	storedPersistenceTestMerge(t, ctx, cloud, b)
	start := time.Now()
	require.NoError(t, cloud.Checkpoint(ctx))
	require.Less(t, time.Since(start), 3*time.Second, "the save did not wait for the follower's read")
	require.Positive(t, walSize(), "the follower's read keeps the log from being truncated")
	var after int
	require.NoError(t, conn.QueryRowContext(ctx, "SELECT count(*) FROM results").Scan(&after))
	require.Equal(t, results, after, "the follower still reads the store as of when it began")

	_, err = conn.ExecContext(ctx, "COMMIT")
	require.NoError(t, err)
	detach()
	c, _ := mergeTestSource(t, "log-wal-c", "value")
	storedPersistenceTestMerge(t, ctx, cloud, c)
	require.NoError(t, cloud.Checkpoint(ctx))
	require.Zero(t, walSize(), "the first save after the last detach truncates the log")
}

// A follower detaches from a cache that is closing without touching the
// database handles the close releases: a detach that races the close either
// finishes first, and the close's save is not logged, or finds the cache
// closing, and leaves the log. Run under the race detector, it fails if a
// detach reads a handle the close sets to nil.
func TestDetachingAFollowerRacesTheCachesClose(t *testing.T) {
	t.Parallel()
	for range 10 {
		ctx, cloud := storedPersistenceTestCloud(t, filepath.Join(t.TempDir(), "cloud.db"))
		detach, err := cloud.AttachFollower(ctx)
		require.NoError(t, err)
		done := make(chan struct{})
		go func() {
			defer close(done)
			detach()
		}()
		require.NoError(t, cloud.Close(ctx))
		<-done
	}
}

// An attach or a detach that is admitted, and waits for a save, when a close
// that doesn't wait for it releases the cache's handles, goes on without
// reading the cache's handles, which the close has set to nil: the attach
// finds the cache closing, and fails, and the detach finds nothing to do. A cancelled close returns without waiting for
// the operations it found, and a discarding one never waits.
func TestAnAttachOrADetachRunningWhenACloseThatDoesNotWaitReleasesTheHandlesLeavesThemAlone(t *testing.T) {
	t.Parallel()
	closers := map[string]func(ctx context.Context, c *Cache) error{
		"a cancelled close": func(ctx context.Context, c *Cache) error {
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			return c.Close(cancelled)
		},
		"a discarding close": func(_ context.Context, c *Cache) error {
			return c.CloseDiscardingPersistence()
		},
	}
	for name, closer := range closers {
		t.Run("a detach, "+name, func(t *testing.T) {
			t.Parallel()
			ctx, cloud := storedPersistenceTestCloud(t, filepath.Join(t.TempDir(), "cloud.db"))
			detach, err := cloud.AttachFollower(ctx)
			require.NoError(t, err)
			cloud.checkpointMu.Lock()
			done := make(chan struct{})
			go func() {
				defer close(done)
				detach()
			}()
			require.Eventually(t, func() bool { return cloud.activeGlobalOperations.Load() > 0 }, 10*time.Second, time.Millisecond, "the detach is admitted")
			closeErr := closer(ctx, cloud)
			require.Nil(t, cloud.pdb, "the close released the handles with the detach waiting")
			cloud.checkpointMu.Unlock()
			<-done
			checkCloseResult(t, name, closeErr)
		})
		t.Run("an attach, "+name, func(t *testing.T) {
			t.Parallel()
			ctx, cloud := storedPersistenceTestCloud(t, filepath.Join(t.TempDir(), "cloud.db"))
			cloud.checkpointMu.Lock()
			attached := make(chan error, 1)
			go func() {
				_, err := cloud.AttachFollower(ctx)
				attached <- err
			}()
			require.Eventually(t, func() bool { return cloud.activeGlobalOperations.Load() > 0 }, 10*time.Second, time.Millisecond, "the attach is admitted")
			closeErr := closer(ctx, cloud)
			require.Nil(t, cloud.pdb, "the close released the handles with the attach waiting")
			cloud.checkpointMu.Unlock()
			err := <-attached
			checkCloseResult(t, name, closeErr)
			require.ErrorIs(t, err, ErrCacheClosed, "the attach finds the cache closing")
		})
	}
}

func checkCloseResult(t *testing.T, name string, closeErr error) {
	t.Helper()
	if name == "a cancelled close" {
		require.ErrorIs(t, closeErr, context.Canceled)
	} else {
		require.NoError(t, closeErr)
	}
}
