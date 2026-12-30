package clientdb

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dagger/dagger/engine/slog"
)

// Each telemetry stream targets a 2 MiB in-memory window and blocks Append at
// 16x that budget (32 MiB by default) until the spiller makes room. The hard cap
// propagates backpressure into the bounded OTel BSP queues, which are the
// effective upstream bound; the wcprof completeness checksum accounts for
// dropped spans.
// A disk write that wedges without returning an error can therefore block
// appends indefinitely, matching SQLite's behavior under the same pathology.
const (
	telemetryTailBudget            int64 = 2 << 20
	telemetryTailHardCapMultiplier int64 = 16
)

var errStoreClosed = errors.New("telemetry store is closed")

// AppendStats describes the append-side work and the stream backlog visible
// when an append returns. CapWaitDuration is non-zero only when the hard memory
// cap applied backpressure to the caller.
type AppendStats struct {
	LastID          int64
	CapWaitDuration time.Duration
	SpillLagRows    int
	SpillLagBytes   int64

	// Where the append spent its time, besides the cap wait: taking the
	// stream's mutex, and running the in-memory index under it. The spiller's
	// append to the stream's file (encoding the rows, writing and flushing
	// them, and recording them in the file's index) is not the caller's time,
	// except under the cap, but a long one explains a stalled spill.
	// SpillAppendRunning is how long the spiller's current append has run when
	// Append returned, zero when none runs, and SpillLastAppend how long its
	// last one took.
	LockWait           time.Duration
	IndexDuration      time.Duration
	SpillAppendRunning time.Duration
	SpillLastAppend    time.Duration

	// FlushDuration is how long AppendLogsDurably waited for the rows, and the
	// span and log rows before them, to be written to the file. That is less
	// than the write takes if the caller's context ended first. It is zero
	// for appends that don't write them.
	FlushDuration time.Duration
}

type logStream[Row any] struct {
	mu         sync.Mutex
	codec      rowCodec[Row]
	nextID     int64
	tail       []Row
	tailSizes  []int64
	tailBase   int64
	tailBytes  int64
	budget     int64
	hardCap    int64
	spill      *spillFile[Row]
	cond       *sync.Cond
	capWaiters int
	// held are the first IDs of batches appended with appendHeld that readers
	// can't see yet; rows from the earliest on stay hidden. See visibleLocked.
	held []int64

	// index feeds rows to the store's in-memory indexes. Rows are indexed
	// only once a reader needs them: until ensureIndexed has caught up,
	// appends leave indexing to it. See ensureIndexed.
	index     func([]Row)
	indexed   bool
	indexMu   sync.Mutex
	indexedTo int64 // owned by the indexMu holder

	// spillAppendStart is when the spiller's current append to its file began,
	// in Unix nanoseconds, or 0 when none runs. spillLastAppend is how long the
	// last one took, in nanoseconds. Both are for AppendStats.
	spillAppendStart atomic.Int64
	spillLastAppend  atomic.Int64

	// testBeforeLock is a seam for a test of AppendStats.LockWait: Append calls
	// it once the wait has begun to be timed, just before it takes mu. Tests
	// install it while no append runs; production leaves it nil.
	testBeforeLock func()

	spillReq      chan struct{}
	checkpointReq chan checkpointRequest
	lifecycleMu   sync.Mutex
	closeReq      chan chan error
	closed        bool
	fatalErr      error
}

// checkpointRequest asks the spiller to write the whole tail to the file. With
// sync it also fsyncs, making the rows durable; without, they only survive the
// process (the page cache holds them), which is what a crash recovery needs.
type checkpointRequest struct {
	sync     bool
	response chan error
}

func openLogStream[Row any](
	ctx context.Context,
	path string,
	codec rowCodec[Row],
	budget int64,
	pos *spillPosition,
	index func([]Row),
) (*logStream[Row], error) {
	spill, err := openSpillFile(ctx, path, codec, pos)
	if err != nil {
		return nil, err
	}
	if spill.lastID == maxStreamID {
		return nil, errors.Join(fmt.Errorf("telemetry row ID space exhausted"), spill.close())
	}
	if budget <= 0 {
		budget = telemetryTailBudget
	}
	hardCap := maxStreamID
	if budget <= maxStreamID/telemetryTailHardCapMultiplier {
		hardCap = budget * telemetryTailHardCapMultiplier
	}
	stream := &logStream[Row]{
		codec:         codec,
		nextID:        spill.lastID + 1,
		tailBase:      spill.lastID + 1,
		budget:        budget,
		hardCap:       hardCap,
		spill:         spill,
		index:         index,
		spillReq:      make(chan struct{}, 1),
		checkpointReq: make(chan checkpointRequest),
		closeReq:      make(chan chan error),
	}
	stream.cond = sync.NewCond(&stream.mu)
	go stream.runSpiller()
	return stream, nil
}

// Append assigns increasing IDs and publishes rows under the stream mutex.
// Once it returns, every reader can observe every appended row, unless a batch
// appended before it is still held (see appendHeld). Blob slices in rows are
// immutable after Append; tail reads intentionally share their bytes.
func (s *logStream[Row]) Append(rows []Row) (int64, error) {
	stats, err := s.append(rows)
	return stats.LastID, err
}

func (s *logStream[Row]) append(rows []Row) (AppendStats, error) {
	stats, _, err := s.appendRows(rows, false)
	return stats, err
}

// appendHeld appends rows like append, but readers don't see them, or any row
// appended after them, until release is called; appends meanwhile go on as
// usual. release is non-nil whenever the rows were appended, even with an
// error. Indexing sees held rows: indexes serve the engine, not readers.
func (s *logStream[Row]) appendHeld(rows []Row) (_ AppendStats, release func(), _ error) {
	return s.appendRows(rows, true)
}

func (s *logStream[Row]) appendRows(rows []Row, hold bool) (_ AppendStats, release func(), _ error) {
	sizes := make([]int64, len(rows))
	var totalSize int64
	for i, row := range rows {
		sizes[i] = s.codec.size(row)
		if sizes[i] > maxStreamID-totalSize {
			totalSize = maxStreamID
		} else {
			totalSize += sizes[i]
		}
	}

	lockStart := time.Now()
	if s.testBeforeLock != nil {
		s.testBeforeLock()
	}
	s.mu.Lock()
	lockWait := time.Since(lockStart)
	var capWaitDuration, indexDuration time.Duration
	if err := s.stateErrLocked(); err != nil {
		stats := s.appendStatsLocked(capWaitDuration, lockWait, indexDuration)
		s.mu.Unlock()
		return stats, nil, err
	}
	if len(rows) == 0 {
		stats := s.appendStatsLocked(capWaitDuration, lockWait, indexDuration)
		s.mu.Unlock()
		return stats, nil, nil
	}

	oversized := totalSize > s.hardCap
	for (!oversized && s.tailBytes > s.hardCap-totalSize) || (oversized && s.tailBytes > 0) {
		s.capWaiters++
		s.requestSpill()
		waitStart := time.Now()
		s.cond.Wait()
		capWaitDuration += time.Since(waitStart)
		s.capWaiters--
		if err := s.stateErrLocked(); err != nil {
			stats := s.appendStatsLocked(capWaitDuration, lockWait, indexDuration)
			s.mu.Unlock()
			return stats, nil, err
		}
	}
	if int64(len(rows)) > maxStreamID-s.nextID {
		stats := s.appendStatsLocked(capWaitDuration, lockWait, indexDuration)
		s.mu.Unlock()
		return stats, nil, fmt.Errorf("telemetry row ID space exhausted")
	}
	if hold {
		first := s.nextID
		s.held = append(s.held, first)
		release = func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if i := slices.Index(s.held, first); i >= 0 {
				s.held = slices.Delete(s.held, i, i+1)
			}
		}
	}
	for i := range rows {
		s.codec.setID(&rows[i], s.nextID)
		s.nextID++
	}
	if s.indexed {
		indexStart := time.Now()
		s.index(rows)
		indexDuration = time.Since(indexStart)
	}
	s.tail = append(s.tail, rows...)
	s.tailSizes = append(s.tailSizes, sizes...)
	if totalSize > maxStreamID-s.tailBytes {
		s.tailBytes = maxStreamID
	} else {
		s.tailBytes += totalSize
	}
	needSpill := s.tailBytes > s.budget
	if oversized {
		// The caller already owns an oversized batch's blobs, so admitting it
		// into an empty tail adds only row headers. Keep this Append blocked so
		// another batch cannot accumulate until the spiller is below the cap.
		s.capWaiters++
		s.requestSpill()
		for s.tailBytes > s.hardCap {
			waitStart := time.Now()
			s.cond.Wait()
			capWaitDuration += time.Since(waitStart)
			if err := s.stateErrLocked(); err != nil {
				s.capWaiters--
				stats := s.appendStatsLocked(capWaitDuration, lockWait, indexDuration)
				s.mu.Unlock()
				return stats, release, err
			}
		}
		s.capWaiters--
	}
	stats := s.appendStatsLocked(capWaitDuration, lockWait, indexDuration)
	s.mu.Unlock()

	if needSpill {
		s.requestSpill()
	}
	return stats, release, nil
}

// spillStats says how long the spiller's current append to its file has run,
// zero when none does, and how long its last one took.
func (s *logStream[Row]) spillStats() (running, last time.Duration) {
	if started := s.spillAppendStart.Load(); started != 0 {
		running = time.Since(time.Unix(0, started))
	}
	return running, time.Duration(s.spillLastAppend.Load())
}

func (s *logStream[Row]) appendStatsLocked(capWaitDuration, lockWait, indexDuration time.Duration) AppendStats {
	stats := AppendStats{
		LastID:          s.nextID - 1,
		CapWaitDuration: capWaitDuration,
		SpillLagRows:    len(s.tail),
		SpillLagBytes:   s.tailBytes,
		LockWait:        lockWait,
		IndexDuration:   indexDuration,
	}
	stats.SpillAppendRunning, stats.SpillLastAppend = s.spillStats()
	return stats
}

func (s *logStream[Row]) Since(ctx context.Context, id int64, limit int) ([]Row, error) {
	return s.since(ctx, id, limit, true)
}

// since reads up to limit rows after id. visibleOnly stops at the rows readers
// may see (see visibleLocked); without it, every appended row is read.
func (s *logStream[Row]) since(ctx context.Context, id int64, limit int, visibleOnly bool) ([]Row, error) {
	if limit <= 0 {
		return nil, nil
	}
	if id < 0 {
		id = 0
	}
	select {
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	default:
	}

	s.mu.Lock()
	visible := s.nextID - 1
	if visibleOnly {
		visible = s.visibleLocked()
	}
	if id >= visible {
		s.mu.Unlock()
		return nil, nil
	}
	if id >= s.tailBase-1 {
		start := id - s.tailBase + 1
		if start < 0 {
			start = 0
		}
		end := min(int64(len(s.tail)), visible-s.tailBase+1)
		if start >= end {
			s.mu.Unlock()
			return nil, nil
		}
		count := min(limit, int(end-start))
		rows := make([]Row, count)
		copy(rows, s.tail[int(start):int(start)+count])
		s.mu.Unlock()
		return rows, nil
	}
	tailBase := s.tailBase
	s.mu.Unlock()

	fileRows := min(tailBase-1, visible) - id
	if fileRows < int64(limit) {
		limit = int(fileRows)
	}
	return s.spill.readSince(ctx, id, limit)
}

func (s *logStream[Row]) readID(ctx context.Context, id int64) (Row, bool, error) {
	var zero Row
	if id <= 0 {
		return zero, false, nil
	}
	s.mu.Lock()
	if id >= s.tailBase {
		index := id - s.tailBase
		if index >= int64(len(s.tail)) {
			s.mu.Unlock()
			return zero, false, nil
		}
		row := s.tail[index]
		s.mu.Unlock()
		return row, true, nil
	}
	s.mu.Unlock()
	return s.spill.readID(ctx, id)
}

// readIDs reads the rows with the given IDs, which must be ascending, in
// that order, skipping IDs the stream does not hold. Spilled rows are read
// with one scanner pass (see spillFile.readIDs); the rest come from the tail.
func (s *logStream[Row]) readIDs(ctx context.Context, ids []int64) ([]Row, error) {
	rows := make([]Row, 0, len(ids))
	s.mu.Lock()
	tailBase := s.tailBase
	s.mu.Unlock()
	split := sort.Search(len(ids), func(i int) bool { return ids[i] >= tailBase })
	if err := s.spill.readIDs(ctx, ids[:split], func(row Row) {
		rows = append(rows, row)
	}); err != nil {
		return nil, err
	}
	// Rows spill from the tail's front, so IDs the tail no longer holds were
	// spilled after tailBase was read: read those one at a time.
	for _, id := range ids[split:] {
		row, found, err := s.readID(ctx, id)
		if err != nil {
			return nil, err
		}
		if found {
			rows = append(rows, row)
		}
	}
	return rows, nil
}

// scanIDs visits the rows with the given IDs, which must be ascending, in
// that order, skipping IDs the stream does not hold, without materializing
// them: a spilled row is passed to onFrame as its encoded frame, in a buffer
// reused for the next one; a row still in the tail is passed to onRow as it
// is held. Either way nothing outlives the call unless the callback keeps it.
func (s *logStream[Row]) scanIDs(ctx context.Context, ids []int64, onFrame func([]byte) error, onRow func(Row) error) error {
	s.mu.Lock()
	tailBase := s.tailBase
	s.mu.Unlock()
	split := sort.Search(len(ids), func(i int) bool { return ids[i] >= tailBase })
	if err := s.spill.readFrames(ctx, ids[:split], onFrame); err != nil {
		return err
	}
	for _, id := range ids[split:] {
		row, found, err := s.readID(ctx, id)
		if err != nil {
			return err
		}
		if found {
			if err := onRow(row); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *logStream[Row]) requestSpill() {
	select {
	case s.spillReq <- struct{}{}:
	default:
	}
}

func (s *logStream[Row]) stateErrLocked() error {
	if s.closed {
		return errStoreClosed
	}
	return s.fatalErr
}

func (s *logStream[Row]) runSpiller() {
	for {
		select {
		case <-s.spillReq:
			for {
				spilled, err := s.spillOnce(false)
				if err != nil || !spilled {
					break
				}
			}
		case req := <-s.checkpointReq:
			var err error
			for {
				spilled, spillErr := s.spillOnce(true)
				err = errors.Join(err, spillErr)
				if spillErr != nil || !spilled {
					break
				}
			}
			if err == nil && req.sync {
				if s.spill.testSyncHook != nil {
					err = s.spill.testSyncHook()
				} else {
					err = s.spill.file.Sync()
				}
			}
			req.response <- err
		case response := <-s.closeReq:
			var err error
			for {
				spilled, spillErr := s.spillOnce(true)
				err = errors.Join(err, spillErr)
				if spillErr != nil || !spilled {
					break
				}
			}
			err = errors.Join(err, s.spill.close())
			response <- err
			return
		}
	}
}

func (s *logStream[Row]) spillOnce(force bool) (bool, error) {
	s.mu.Lock()
	if s.fatalErr != nil {
		err := s.fatalErr
		s.mu.Unlock()
		return false, err
	}
	underPressure := s.capWaiters > 0
	if len(s.tail) == 0 || (!force && !underPressure && s.tailBytes <= s.budget) {
		s.mu.Unlock()
		return false, nil
	}

	n := len(s.tail)
	if !force && !underPressure {
		// Spill down to half the target to amortize wakeups and file flushes.
		remaining := s.tailBytes
		n = 0
		for n < len(s.tail) && remaining > s.budget/2 {
			remaining -= s.tailSizes[n]
			n++
		}
	}
	// The spiller is the only writer of the tail's first n slots: Append
	// writes past the end, and readers copy rows out under the mutex. So the
	// rows are spilled in place, without a copy.
	rows := s.tail[:n:n]
	var spilledBytes int64
	for _, size := range s.tailSizes[:n] {
		spilledBytes += size
	}
	s.mu.Unlock()

	appendStart := time.Now()
	s.spillAppendStart.Store(appendStart.UnixNano())
	err := s.spill.append(rows)
	s.spillLastAppend.Store(int64(time.Since(appendStart)))
	s.spillAppendStart.Store(0)
	if err != nil {
		s.setFatal(err)
		return false, err
	}

	s.mu.Lock()
	// Move the rows left to the front, so Append keeps filling the same
	// arrays instead of growing new ones past a front it can't reuse.
	kept := copy(s.tail, s.tail[n:])
	clear(s.tail[kept:])
	s.tail = s.tail[:kept]
	s.tailSizes = s.tailSizes[:copy(s.tailSizes, s.tailSizes[n:])]
	s.tailBytes -= spilledBytes
	if len(s.tail) > 0 {
		s.tailBase = s.codec.getID(s.tail[0])
	} else {
		s.tailBase = s.nextID
	}
	s.cond.Broadcast()
	s.mu.Unlock()
	return true, nil
}

func (s *logStream[Row]) setFatal(err error) {
	s.mu.Lock()
	if s.fatalErr == nil {
		s.fatalErr = fmt.Errorf("spill telemetry stream %s: %w", s.spill.file.Name(), err)
		slog.Error("client telemetry spill failed", "path", s.spill.file.Name(), "error", err)
		s.cond.Broadcast()
	}
	s.mu.Unlock()
}

// checkpoint writes the tail to the file and fsyncs it.
func (s *logStream[Row]) checkpoint(ctx context.Context) error {
	return s.spillAll(ctx, true)
}

// flush writes the tail to the file without fsyncing: the rows survive the
// engine process dying, not the machine.
func (s *logStream[Row]) flush(ctx context.Context) error {
	return s.spillAll(ctx, false)
}

func (s *logStream[Row]) spillAll(ctx context.Context, sync bool) error {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	s.mu.Lock()
	err := s.stateErrLocked()
	s.mu.Unlock()
	if err != nil {
		return err
	}
	req := checkpointRequest{sync: sync, response: make(chan error, 1)}
	select {
	case s.checkpointReq <- req:
	case <-ctx.Done():
		return context.Cause(ctx)
	}
	select {
	case err := <-req.response:
		return err
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

func (s *logStream[Row]) highWater() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.visibleLocked()
}

// visibleLocked is the last row ID readers may see: the last appended, or the
// one before the earliest held batch.
func (s *logStream[Row]) visibleLocked() int64 {
	if len(s.held) == 0 {
		return s.nextID - 1
	}
	return slices.Min(s.held) - 1
}

// ensureIndexed feeds every row the stream holds to its index, in ID order,
// and then has Append index new rows as they arrive. A store opened only to
// append never calls it, so reopening a store for a late write reads none of
// its rows; the first reader pays for the replay instead.
//
// Rows appended while it reads are caught up on before Append takes over: it
// hands over under the stream mutex, only once it has indexed every row
// assigned an ID, so each row is indexed exactly once. A failed or canceled
// call keeps what it indexed, and the next call carries on from there.
func (s *logStream[Row]) ensureIndexed(ctx context.Context) error {
	if s.index == nil {
		return nil
	}
	s.indexMu.Lock()
	defer s.indexMu.Unlock()
	for {
		s.mu.Lock()
		if !s.indexed && s.nextID-1 == s.indexedTo {
			s.indexed = true
		}
		indexed := s.indexed
		s.mu.Unlock()
		if indexed {
			return nil
		}
		rows, err := s.since(ctx, s.indexedTo, indexBatchRows, false)
		if err != nil {
			return err
		}
		if len(rows) > 0 {
			s.index(rows)
			s.indexedTo = s.codec.getID(rows[len(rows)-1])
		}
	}
}

// indexBatchRows bounds the rows ensureIndexed holds in memory at once.
const indexBatchRows = 16 * int(sparseIndexStride)

// position reports where the stream's file ends, for a later reopen. It is
// only meaningful once the stream has been closed without error.
func (s *logStream[Row]) position() *spillPosition {
	return s.spill.position()
}

func (s *logStream[Row]) Range(ctx context.Context, after, through int64, limit int) ([]Row, error) {
	if after >= through {
		return nil, nil
	}
	rows, err := s.Since(ctx, after, limit)
	if err != nil {
		return nil, err
	}
	for i, row := range rows {
		if s.codec.getID(row) > through {
			return rows[:i], nil
		}
	}
	return rows, nil
}

func (s *logStream[Row]) close() error {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errStoreClosed
	}
	s.closed = true
	s.cond.Broadcast()
	s.mu.Unlock()

	response := make(chan error, 1)
	s.closeReq <- response
	err := <-response
	// The rows are in the file, unless writing them failed for good. The
	// arrays that held them stay as large as the tail ever was.
	s.mu.Lock()
	s.tail, s.tailSizes = nil, nil
	s.mu.Unlock()
	return err
}

const maxStreamID = int64(^uint64(0) >> 1)
