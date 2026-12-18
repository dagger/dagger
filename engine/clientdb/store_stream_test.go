package clientdb

import (
	"bytes"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLogStreamAppendVisibilityAndSpill(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metrics.log")
	stream, err := openLogStream(t.Context(), path, metricCodec, 512, nil, nil)
	require.NoError(t, err)

	want := make([]Metric, 100)
	var previousID int64
	for i := range want {
		row := Metric{Data: bytes.Repeat([]byte{byte(i)}, 32)}
		last, err := stream.Append([]Metric{row})
		require.NoError(t, err)
		want[i] = row
		want[i].ID = last

		// The newest row must be readable as soon as Append returns, whether
		// the spiller has left it in the tail or already flushed it.
		got, err := stream.Since(t.Context(), previousID, 1)
		require.NoError(t, err)
		require.Equal(t, []Metric{want[i]}, got)
		previousID = last
	}

	require.Eventually(t, func() bool {
		stream.mu.Lock()
		defer stream.mu.Unlock()
		return stream.tailBase > 1 && stream.tailBytes <= stream.budget && len(stream.tail) > 0
	}, 5*time.Second, time.Millisecond)

	var got []Metric
	var cursor int64
	for {
		page, err := stream.Since(t.Context(), cursor, 17)
		require.NoError(t, err)
		if len(page) == 0 {
			break
		}
		got = append(got, page...)
		cursor = page[len(page)-1].ID
	}
	require.Equal(t, want, got)
	require.NoError(t, stream.close())
}

func TestLogStreamCloseFlushesTailAndContinuesIDs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metrics.log")
	stream, err := openLogStream(t.Context(), path, metricCodec, telemetryTailBudget, nil, nil)
	require.NoError(t, err)
	last, err := stream.Append([]Metric{{Data: nil}, {Data: []byte{}}, {Data: []byte("three")}})
	require.NoError(t, err)
	require.Equal(t, int64(3), last)
	require.NoError(t, stream.close())

	stream, err = openLogStream(t.Context(), path, metricCodec, telemetryTailBudget, nil, nil)
	require.NoError(t, err)
	last, err = stream.Append([]Metric{{Data: []byte("four")}})
	require.NoError(t, err)
	require.Equal(t, int64(4), last)

	got, err := stream.Since(t.Context(), 2, 10)
	require.NoError(t, err)
	// A behind read stops at the file/tail boundary; the next cursor read
	// continues from the in-memory tail.
	require.Equal(t, []Metric{{ID: 3, Data: []byte("three")}}, got)
	got, err = stream.Since(t.Context(), 3, 10)
	require.NoError(t, err)
	require.Equal(t, []Metric{{ID: 4, Data: []byte("four")}}, got)
	require.NoError(t, stream.close())
}

func TestLogStreamRejectsAppendAfterClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metrics.log")
	stream, err := openLogStream(t.Context(), path, metricCodec, telemetryTailBudget, nil, nil)
	require.NoError(t, err)
	require.NoError(t, stream.close())

	_, err = stream.Append([]Metric{{Data: []byte("late")}})
	require.ErrorIs(t, err, errStoreClosed)
}

func TestLogStreamHardCapBlocksUntilSpillDrains(t *testing.T) {
	stream, err := openLogStream(
		t.Context(),
		filepath.Join(t.TempDir(), "metrics.log"),
		metricCodec,
		64,
		nil,
		nil,
	)
	require.NoError(t, err)
	require.Equal(t, int64(1024), stream.hardCap)
	spillStarted, releaseSpill := blockSpillWrites(stream)

	_, err = stream.Append([]Metric{{Data: bytes.Repeat([]byte("a"), 900)}})
	require.NoError(t, err)
	select {
	case <-spillStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("spiller did not reach the write gate")
	}

	type appendOutcome struct {
		stats AppendStats
		err   error
	}
	appendDone := make(chan appendOutcome, 1)
	go func() {
		stats, err := stream.append([]Metric{{Data: bytes.Repeat([]byte("b"), 200)}})
		appendDone <- appendOutcome{stats: stats, err: err}
	}()
	require.Eventually(t, func() bool {
		stream.mu.Lock()
		defer stream.mu.Unlock()
		return stream.capWaiters == 1
	}, 5*time.Second, time.Millisecond)
	select {
	case outcome := <-appendDone:
		t.Fatalf("Append returned before the spiller drained: %v", outcome.err)
	case <-time.After(50 * time.Millisecond):
	}

	close(releaseSpill)
	select {
	case outcome := <-appendDone:
		require.NoError(t, outcome.err)
		require.Equal(t, int64(2), outcome.stats.LastID)
		require.Positive(t, outcome.stats.CapWaitDuration)
		require.Positive(t, outcome.stats.SpillLagRows)
		require.Positive(t, outcome.stats.SpillLagBytes)
	case <-time.After(5 * time.Second):
		t.Fatal("Append stayed blocked after the spiller drained")
	}
	require.NoError(t, stream.close())
}

func TestLogStreamHardCapWaiterUnblocksOnClose(t *testing.T) {
	stream, err := openLogStream(
		t.Context(),
		filepath.Join(t.TempDir(), "metrics.log"),
		metricCodec,
		64,
		nil,
		nil,
	)
	require.NoError(t, err)
	spillStarted, releaseSpill := blockSpillWrites(stream)

	_, err = stream.Append([]Metric{{Data: bytes.Repeat([]byte("a"), 900)}})
	require.NoError(t, err)
	select {
	case <-spillStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("spiller did not reach the write gate")
	}

	appendDone := make(chan error, 1)
	go func() {
		_, err := stream.Append([]Metric{{Data: bytes.Repeat([]byte("b"), 200)}})
		appendDone <- err
	}()
	require.Eventually(t, func() bool {
		stream.mu.Lock()
		defer stream.mu.Unlock()
		return stream.capWaiters == 1
	}, 5*time.Second, time.Millisecond)

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- stream.close()
	}()
	select {
	case err := <-appendDone:
		require.ErrorIs(t, err, errStoreClosed)
	case <-time.After(5 * time.Second):
		t.Fatal("Append stayed blocked after stream close")
	}

	close(releaseSpill)
	select {
	case err := <-closeDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not finish after the spiller resumed")
	}
}

func blockSpillWrites(stream *logStream[Metric]) (<-chan struct{}, chan<- struct{}) {
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	stream.spill.testWriteHook = func(buf []byte) (int, error) {
		once.Do(func() { close(started) })
		<-release
		return stream.spill.file.Write(buf)
	}
	return started, release
}

// Rows appended while ensureIndexed replays the stream are indexed by its
// catch-up, before Append takes over: every row once, in ID order.
func TestLogStreamIndexesRowsAppendedDuringReplay(t *testing.T) {
	var (
		stream  *logStream[Metric]
		indexed []int64
	)
	appendRows := func(n int) {
		rows := make([]Metric, n)
		for i := range rows {
			rows[i].Data = []byte("row")
		}
		_, err := stream.Append(rows)
		require.NoError(t, err)
	}
	stream, err := openLogStream(t.Context(), filepath.Join(t.TempDir(), "metrics.log"), metricCodec, 64, nil, func(rows []Metric) {
		replaying := len(indexed) == 0
		for _, row := range rows {
			indexed = append(indexed, row.ID)
		}
		if replaying {
			// The replay has read its first batch and not yet handed over.
			appendRows(10)
		}
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, stream.close()) })

	appendRows(indexBatchRows + 5)
	require.Empty(t, indexed, "rows are indexed only once a reader needs them")
	require.NoError(t, stream.ensureIndexed(t.Context()))
	appendRows(3)

	want := make([]int64, indexBatchRows+5+10+3)
	for i := range want {
		want[i] = int64(i + 1)
	}
	require.Equal(t, want, indexed)
}

// A spill writes the tail's rows where they lie, then moves the rows left to
// the front of the same arrays. Rows a reader holds, rows appended while the
// spill writes, and every read after it must all be unaffected.
func TestLogStreamSpillInPlaceKeepsRows(t *testing.T) {
	stream, err := openLogStream(t.Context(), filepath.Join(t.TempDir(), "metrics.log"), metricCodec, 512, nil, nil)
	require.NoError(t, err)
	spillStarted, releaseSpill := blockSpillWrites(stream)

	var want []Metric
	appendRows := func(n int) {
		rows := make([]Metric, n)
		for i := range rows {
			rows[i].Data = bytes.Repeat([]byte{byte(len(want) + i)}, 32)
		}
		last, err := stream.Append(rows)
		require.NoError(t, err)
		for i := range rows {
			rows[i].ID = last - int64(n-1-i)
		}
		want = append(want, rows...)
	}

	// Over budget: the spiller starts writing the oldest rows and blocks.
	appendRows(20)
	select {
	case <-spillStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("spiller did not reach the write gate")
	}
	held, err := stream.Since(t.Context(), 0, 100)
	require.NoError(t, err)
	require.Equal(t, want, held)
	heldRow, found, err := stream.readID(t.Context(), 3)
	require.NoError(t, err)
	require.True(t, found)
	// Appended while the spill writes, growing the tail past its array.
	appendRows(30)
	// Read from the array the spill then compacts.
	heldAfter, err := stream.Since(t.Context(), 0, 100)
	require.NoError(t, err)
	require.Equal(t, want, heldAfter)

	close(releaseSpill)
	require.Eventually(t, func() bool {
		stream.mu.Lock()
		defer stream.mu.Unlock()
		return stream.tailBase > 1 && stream.tailBytes <= stream.budget
	}, 5*time.Second, time.Millisecond)

	require.Equal(t, want[:20], held, "rows a reader held are unchanged")
	require.Equal(t, want, heldAfter, "rows read from the compacted array are unchanged")
	require.Equal(t, want[2], heldRow)
	readAll := func() []Metric {
		var all []Metric
		var cursor int64
		for {
			page, err := stream.Since(t.Context(), cursor, 17)
			require.NoError(t, err)
			if len(page) == 0 {
				return all
			}
			all = append(all, page...)
			cursor = page[len(page)-1].ID
		}
	}
	require.Equal(t, want, readAll())
	ids := []int64{1, 7, 19, 20, 21, 35, 50}
	got, err := stream.readIDs(t.Context(), ids)
	require.NoError(t, err)
	require.Len(t, got, len(ids))
	for i, id := range ids {
		require.Equal(t, want[id-1], got[i], "row %d", id)
	}

	// Later spills keep filling the same arrays and lose no rows.
	appendRows(40)
	require.NoError(t, stream.flush(t.Context()))
	require.Equal(t, want, readAll())
	require.NoError(t, stream.close())
}

// An append reports where it spent its time besides the cap wait, so that a
// slow telemetry write says whether it waited for the stream's mutex, ran the
// index under it, or found the spiller in the middle of a slow append to its
// file.
func TestLogStreamAppendStatsSayWhereTheTimeWent(t *testing.T) {
	const pause = 30 * time.Millisecond
	row := []Metric{{Data: bytes.Repeat([]byte("x"), 64)}}

	var indexPause atomic.Int64
	stream, err := openLogStream(t.Context(), filepath.Join(t.TempDir(), "metrics.log"), metricCodec, 64, nil, func([]Metric) {
		time.Sleep(time.Duration(indexPause.Load()))
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, stream.close()) })
	require.NoError(t, stream.ensureIndexed(t.Context()))

	t.Run("the index runs under the mutex", func(t *testing.T) {
		indexPause.Store(int64(pause))
		defer indexPause.Store(0)
		stats, err := stream.append(row)
		require.NoError(t, err)
		require.GreaterOrEqual(t, stats.IndexDuration, pause)
	})

	t.Run("the mutex is held by someone else", func(t *testing.T) {
		reached := make(chan struct{})
		var reachedOnce sync.Once
		stream.testBeforeLock = func() { reachedOnce.Do(func() { close(reached) }) }
		defer func() { stream.testBeforeLock = nil }()

		stream.mu.Lock()
		unlock := sync.OnceFunc(stream.mu.Unlock)
		defer unlock()
		type result struct {
			stats AppendStats
			err   error
		}
		done := make(chan result, 1)
		go func() {
			stats, err := stream.append(row)
			done <- result{stats, err}
		}()
		select {
		case <-reached:
		case <-time.After(10 * time.Second):
			t.Fatal("the append never started waiting for the mutex")
		}
		// The append timed its wait before it signaled, so a mutex held for
		// the pause from here is a wait of at least the pause, however long
		// the append took to reach it.
		time.Sleep(pause)
		unlock()
		select {
		case res := <-done:
			require.NoError(t, res.err)
			require.GreaterOrEqual(t, res.stats.LockWait, pause)
		case <-time.After(10 * time.Second):
			t.Fatal("the append never finished")
		}
	})

	t.Run("the spiller is in the middle of an append to its file", func(t *testing.T) {
		// Let the spiller finish what the earlier appends gave it, so that
		// nothing reads the write hook as the test sets it.
		require.NoError(t, stream.flush(t.Context()))
		started, release := blockSpillWrites(stream)
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		_, err := stream.append(row)
		require.NoError(t, err)
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			t.Fatal("the spiller never started writing")
		}
		time.Sleep(pause)
		stats, err := stream.append(row)
		require.NoError(t, err)
		require.GreaterOrEqual(t, stats.SpillAppendRunning, pause)

		unblock()
		require.NoError(t, stream.flush(t.Context()))
		stats, err = stream.append(nil)
		require.NoError(t, err)
		require.Zero(t, stats.SpillAppendRunning)
		require.Positive(t, stats.SpillLastAppend)
	})
}
