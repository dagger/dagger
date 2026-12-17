package dagql

import (
	"context"
	"fmt"
	"hash/maphash"
	"log/slog"
	"path/filepath"
	"runtime"
	"runtime/metrics"
	"strings"
	"sync"
	"testing"
	"weak"

	"github.com/dagger/dagger/dagql/persistdb"
	"golang.org/x/sync/errgroup"
	"gotest.tools/v3/assert"
)

// importStreamTestStore saves n persisted int results to a new store at
// dbPath, then pads every row's saved envelope with padBytes of JSON
// whitespace, so its raw row is large and decodes to what it did before.
// It returns the results' ids in the table's order.
func importStreamTestStore(t *testing.T, ctx context.Context, dbPath string, n, padBytes int) []int64 {
	t.Helper()
	c, err := NewCache(ctx, dbPath, nil, nil)
	assert.NilError(t, err)
	for i := range n {
		key := cacheTestIntCall(fmt.Sprintf("import-stream-%d", i))
		_, err := c.GetOrInitCall(ctx, "test-session", noopTypeResolver{}, &CallRequest{
			ResultCall:    key,
			IsPersistable: true,
		}, func(context.Context) (AnyResult, error) {
			return cacheTestIntResult(key, i), nil
		})
		assert.NilError(t, err)
	}
	cacheTestReleaseSession(t, c, ctx)
	assert.NilError(t, c.persistCurrentState(ctx))
	assert.NilError(t, c.Close(context.Background()))

	db, q, err := prepareCacheDBs(ctx, dbPath, false)
	assert.NilError(t, err)
	if padBytes > 0 {
		// hex() of a zeroblob is padBytes '0' characters, each made a space.
		_, err = db.ExecContext(ctx, `UPDATE result_records SET self_payload = CAST(self_payload || replace(hex(zeroblob(?)), '0', ' ') AS BLOB)`, padBytes/2)
		assert.NilError(t, err)
	}
	var ids []int64
	err = q.EachMirrorResult(ctx, func(row persistdb.MirrorResult) error {
		ids = append(ids, row.ID)
		return nil
	})
	assert.NilError(t, err)
	assert.NilError(t, closeCacheDBs(db, q))
	assert.Equal(t, n, len(ids))
	return ids
}

// liveHeap collects and returns the bytes of live heap.
func liveHeap() uint64 {
	runtime.GC()
	sample := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
	metrics.Read(sample)
	return sample[0].Value.Uint64()
}

// A restore holds a row's raw bytes only until its batch is decoded, not
// the whole results table beside the decoded rows: what it holds at the last
// row stays far below the table's raw bytes.
//
// It measures where the listing has read the last row and returns to wait for
// the decoders. No row arrives then, and nothing allocates but the decoders
// finishing the last batches, so two collections read the heap without the
// allocation that a collection during the restore would count as live. It
// checks both the raw buffers still reachable, which it follows with weak
// pointers, and the heap, which also sees a copy of a buffer. It runs alone
// (not parallel), on two cores, which bounds the batches read and not yet
// decoded.
func TestCachePersistenceImportHoldsRawRowsOnlyUntilDecoded(t *testing.T) {
	const (
		rows     = 3000
		padBytes = 32 << 10
		// At the last row, the listing holds at most five batches of 64 rows
		// by construction: two queued for the decoders (one per core), two being
		// decoded, and the one being filled. One batch more is slack.
		maxRawRows = 6 * importResultBatchRows
		// What the listing holds at the last row, on top of the heap before the
		// read, is at most the decoded rows (3 MB for 3000 rows) and the raw
		// buffers of those five batches (13 MB, at 41 KB a row): 16 MB, which a
		// run with the decoders slowed to 10 ms a row reads. The rows' raw
		// buffers come to 123 MB, and the bound is a quarter of the 98 MB of
		// padding that they carry.
		heapBound = rows * padBytes / 4
	)
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(2))

	ctx := cacheTestContext(t.Context())
	dbPath := filepath.Join(t.TempDir(), "cache.db")
	importStreamTestStore(t, ctx, dbPath, rows, padBytes)

	db, q, err := prepareCacheDBs(ctx, dbPath, false)
	assert.NilError(t, err)
	defer func() { assert.NilError(t, closeCacheDBs(db, q)) }()

	heapBefore := liveHeap()
	var (
		raw           []weak.Pointer[byte]
		rawAtLastRow  int
		heapAtLastRow uint64
	)
	each := func(ctx context.Context, fn func(persistdb.MirrorResult) error) error {
		err := q.EachMirrorResult(ctx, func(row persistdb.MirrorResult) error {
			raw = append(raw, weak.Make(&row.SelfPayload[0]))
			return fn(row)
		})
		liveHeap()
		heapAtLastRow = liveHeap()
		for _, w := range raw {
			if w.Value() != nil {
				rawAtLastRow++
			}
		}
		return err
	}

	var (
		lists  errgroup.Group
		listed []importedResultRow
	)
	listImportedResultRows(&lists, ctx, &listed, nil, maphash.MakeSeed(), each)
	assert.NilError(t, lists.Wait())
	assert.Equal(t, rows, len(listed))
	assert.Equal(t, rows, len(raw))
	heapListed := liveHeap()
	runtime.KeepAlive(listed)

	// The readings mean something only if the rows were decoded, not
	// rejected after their raw buffers were dropped.
	for i := range listed {
		row := &listed[i]
		assert.Assert(t, row.env != nil, "row %d has no self payload", i)
		assert.NilError(t, row.envErr, "row %d self payload", i)
		assert.Assert(t, row.frame != nil, "row %d has no call frame", i)
		assert.NilError(t, row.frameErr, "row %d call frame", i)
	}

	held := int64(heapAtLastRow) - int64(heapBefore)
	t.Logf("at the last row: %d of %d raw buffers reachable, and the heap %d beyond the %d before the read, of which the rows kept at the end are %d",
		rawAtLastRow, rows, held, heapBefore, int64(heapListed)-int64(heapBefore))
	assert.Assert(t, rawAtLastRow <= maxRawRows, "%d raw buffers were reachable when the last row was read, over %d", rawAtLastRow, maxRawRows)
	assert.Assert(t, held < heapBound, "the heap was %d beyond what it was before the read when the last row was read, over %d", held, int64(heapBound))
}

// A restore reports the first invalid row in the table's order, wherever
// the rows' batches fall and in whatever order they are decoded.
//
// It reads the process's default logger, so it runs alone (not parallel).
func TestCachePersistenceImportReportsFirstInvalidRow(t *testing.T) {
	ctx := cacheTestContext(t.Context())
	dbPath := filepath.Join(t.TempDir(), "cache.db")
	// Four batches of 64 rows (importResultBatchRows), with one invalid row
	// in the middle of the second, and one in the last.
	ids := importStreamTestStore(t, ctx, dbPath, 256, 0)
	first, later := ids[96], ids[253]

	db, q, err := prepareCacheDBs(ctx, dbPath, false)
	assert.NilError(t, err)
	for _, id := range []int64{first, later} {
		_, err = db.ExecContext(ctx, `UPDATE result_records SET self_payload = x'7B6E6F742D6A736F6E' WHERE result_id = ?`, id)
		assert.NilError(t, err)
	}
	assert.NilError(t, q.UpsertMeta(ctx, persistdb.MetaKeyCleanShutdown, "1"))
	assert.NilError(t, closeCacheDBs(db, q))

	var (
		mu     sync.Mutex
		failed []string
	)
	prev := slog.Default()
	slog.SetDefault(slog.New(importErrorHandler{record: func(msg, err string) {
		if msg == "dagql persistence import failed; wiping and cold-starting" {
			mu.Lock()
			failed = append(failed, err)
			mu.Unlock()
		}
	}}))
	c, err := NewCache(ctx, dbPath, nil, nil)
	slog.SetDefault(prev)
	assert.NilError(t, err)
	assert.Equal(t, CachePersistenceResetImportFailure, c.PersistenceResetReason())
	assert.NilError(t, c.Close(context.Background()))

	assert.Equal(t, 1, len(failed))
	want := fmt.Sprintf("import result %d self payload: ", first)
	assert.Assert(t, strings.HasPrefix(failed[0], want), "import failed with %q, want the error of result %d", failed[0], first)
}

// importErrorHandler is a slog handler that passes each record's message and
// its "err" attribute to record.
type importErrorHandler struct {
	record func(msg, err string)
}

func (importErrorHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h importErrorHandler) Handle(_ context.Context, r slog.Record) error {
	var errText string
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "err" {
			errText = a.Value.String()
		}
		return true
	})
	h.record(r.Message, errText)
	return nil
}

func (h importErrorHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h importErrorHandler) WithGroup(string) slog.Handler      { return h }
