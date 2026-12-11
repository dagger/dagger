package dagql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"hash/maphash"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dagger/dagger/dagql/persistdb"
	"github.com/dagger/dagger/engine/slog"
)

// An engine saves its store when it stops, and a start after a stop that was
// not clean discards the store with every snapshot (NewCache): the store is
// then as old as the last clean stop, and no longer says what the snapshots
// are.
//
// The results a caller asked the cache to keep for their own sake
// (RetainResult) are few, and what they keep is immutable. An engine opened
// with WithCrashRecovery also saves those, with all they own, while it runs:
// into a second store beside the first, the retained store, written by the
// same save as a stop's and holding only their closure. A start that finds
// the first store unclean takes the retained store in its place when it
// trusts it, and restores it as it restores any store: the restore checks
// every record, takes back the snapshots the kept entries own after checking
// that each is there, and lets go of every other snapshot the engine owned,
// which its garbage collection then removes. Anything that fails is the
// failed restore it always was: everything is discarded.
//
// What makes the retained store trusted is the token: the caller's name for
// the state of everything the store's rows refer to outside it. The engine
// passes the identity of the machine's boot. While the machine has not
// restarted, every write a dead process completed is in the files as the next
// process reads them, synced or not, so the snapshots, their metadata and
// the retained store are as that process left them; after a restart of the
// machine nothing says so, and the token differs.

// retainedStoreSuffix follows the store's path to name the retained store.
const retainedStoreSuffix = "-retained"

// errMutableStorage is why a save made while the engine runs leaves out a
// record that owns local mutable storage (checkSavedRecord).
var errMutableStorage = errors.New("owns mutable storage, which is not saved while the engine runs")

type runningSaveKey struct{}

// runningSave reports whether ctx is a save's made while the engine runs
// (saveRetained): its records are encoded as a live capture encodes them,
// without waiting for what is in use, and checked to own nothing mutable.
func runningSave(ctx context.Context) bool {
	running, _ := ctx.Value(runningSaveKey{}).(bool)
	return running
}

// WithCrashRecovery makes an engine's cache save its retained results while
// it runs, and restore them at a start after a stop that was not clean, if
// the store they were saved to carries the same token: see the retained
// store above. An empty token leaves the cache as it is without the option.
func WithCrashRecovery(token string) CacheOption {
	return func(c *Cache) {
		c.recoveryToken = token
	}
}

// retainedStore is the store an engine saves its retained results to while
// it runs.
type retainedStore struct {
	db  *sql.DB
	pdb *persistdb.Queries

	// mu serializes saves. kept is what the store holds, as persistKept is
	// what the cache's own store holds, and leftOut the roots the last save
	// left out for good, for its log line. framesTooLarge are the entries
	// it left out for their frames (maxSavedInlineCallBytes), for theirs.
	mu             sync.Mutex
	kept           persistKept
	leftOut        []sharedResultID
	framesTooLarge []sharedResultID

	wake      chan struct{}
	quit      chan struct{}
	quitOnce  sync.Once
	done      chan struct{}
	closeOnce sync.Once

	// requests counts the saves asked for (SaveRetained), and stats what
	// the saves did, for the ownership snapshot.
	requests atomic.Int64
	stats    retainedSaveStats
}

// RecoveredRetained reports whether this start found the store unclean and
// restored the retained results saved while the previous process ran.
func (c *Cache) RecoveredRetained() bool {
	return c != nil && c.recoveredRetained
}

// recoverRetainedStore puts the retained store in the place of the cache's
// unclean store, when there is one to trust: saved under this build's schema
// with the cache's token, by a save that completed, and holding at least one
// retained root. It reports whether it did; the cache's store is then open on
// the retained rows, to be restored as any store's are. Otherwise the cache's
// store is as it was, for the caller to discard.
func (c *Cache) recoverRetainedStore(ctx context.Context, dbPath string) bool {
	if c.recoveryToken == "" || c.blobBacked {
		return false
	}
	path := dbPath + retainedStoreSuffix
	if _, err := os.Stat(path); err != nil {
		return false
	}
	why, err := checkRetainedStore(ctx, path, c.persistenceSchemaVersion(), c.recoveryToken)
	if err != nil || why != "" {
		slog.Warn("dagql retained store is not restored", "reason", why, "err", err)
		return false
	}
	// From here the cache's own store is gone either way.
	if err := closeCacheDBs(c.sqlDB, c.pdb); err != nil {
		slog.Warn("dagql retained store is not restored: closing the unclean store", "err", err)
	}
	c.sqlDB, c.pdb = nil, nil
	err = wipeSQLiteFiles(dbPath)
	if err == nil {
		err = os.Rename(path, dbPath)
	}
	if err == nil {
		// The checkpoint emptied the retained store's log.
		err = wipeSQLiteFiles(path)
	}
	recovered := err == nil
	if err != nil {
		slog.Warn("dagql retained store is not restored: moving it into place", "err", err)
		_ = wipeSQLiteFiles(dbPath)
		_ = wipeSQLiteFiles(path)
	}
	db, pdb, err := prepareCacheDBs(ctx, dbPath, c.blobBacked)
	if err != nil {
		// NewCache's next read of the store fails as an open that failed.
		slog.Warn("dagql retained store: reopening the store", "err", err)
		return false
	}
	c.sqlDB, c.pdb = db, pdb
	return recovered
}

// checkRetainedStore opens the retained store at path and says why it is not
// to be trusted, or "" when it is, leaving its log emptied into its file.
func checkRetainedStore(ctx context.Context, path, schemaVersion, token string) (why string, rerr error) {
	db, pdb, err := prepareCacheDBs(ctx, path, false)
	if err != nil {
		return "", err
	}
	defer func() {
		rerr = errors.Join(rerr, closeCacheDBs(db, pdb))
	}()
	for _, want := range []struct{ key, value, why string }{
		{persistdb.MetaKeySchemaVersion, schemaVersion, "saved by another build's schema"},
		{persistdb.MetaKeyRecoveryToken, token, "saved in another state of the machine"},
	} {
		got, found, err := pdb.SelectMetaValue(ctx, want.key)
		if err != nil {
			return "", err
		}
		if !found || got != want.value {
			return want.why, nil
		}
	}
	if _, found, err := pdb.SelectMetaValue(ctx, persistdb.MetaKeyNextResultID); err != nil {
		return "", err
	} else if !found {
		return "no save completed", nil
	}
	roots, found, err := pdb.SelectMetaValue(ctx, persistdb.MetaKeyRetainedRoots)
	if err != nil {
		return "", err
	}
	if !found || roots == "" || roots == "[]" || roots == "null" {
		return "nothing retained", nil
	}
	var busy, logFrames, copied int
	if err := db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logFrames, &copied); err != nil {
		return "", err
	}
	if busy != 0 {
		return "its log is in use", nil
	}
	return "", nil
}

// openRetainedStore starts the retained store afresh for this process, and
// saves what the cache restored of retained results into it, so that a
// second stop that is not clean keeps them too. A failure leaves the cache
// without one: it then stops and starts as it always did.
func (c *Cache) openRetainedStore(ctx context.Context, dbPath string) {
	if c.recoveryToken == "" || c.blobBacked || c.sqlDB == nil {
		return
	}
	path := dbPath + retainedStoreSuffix
	if err := wipeSQLiteFiles(path); err != nil {
		slog.Warn("dagql retained store: removing the previous one", "err", err)
		return
	}
	db, pdb, err := prepareCacheDBs(ctx, path, false)
	if err != nil {
		slog.Warn("dagql retained store: opening", "err", err)
		return
	}
	for key, value := range map[string]string{
		persistdb.MetaKeySchemaVersion: c.persistenceSchemaVersion(),
		persistdb.MetaKeyRecoveryToken: c.recoveryToken,
	} {
		if err := pdb.UpsertMeta(ctx, key, value); err != nil {
			slog.Warn("dagql retained store: writing its metadata", "err", err)
			_ = closeCacheDBs(db, pdb)
			_ = wipeSQLiteFiles(path)
			return
		}
	}
	rs := &retainedStore{
		db:   db,
		pdb:  pdb,
		wake: make(chan struct{}, 1),
		quit: make(chan struct{}),
		done: make(chan struct{}),
	}
	c.retained = rs
	if err := c.saveRetained(ctx); err != nil {
		slog.Warn("dagql retained store: saving what the start restored", "err", err)
	}
	go c.runRetainedSaves(context.WithoutCancel(ctx), rs)
}

// SaveRetained asks for a save of the retained results, with all they own,
// into the retained store. It returns at once: the save is made behind the
// caller, no sooner than retainedSaveWindow after the save before it ended,
// and one save answers every request made before it starts. A cache without
// a retained store does nothing.
//
// A caller that retains a result asks once the result is as it wants it
// kept. The cache asks itself when a retention edge goes.
func (c *Cache) SaveRetained() {
	if c == nil || c.retained == nil {
		return
	}
	c.retained.requests.Add(1)
	select {
	case c.retained.wake <- struct{}{}:
	default:
	}
}

// retainedSaveRetry is how long the retained store's saves wait, at first
// and at most, before trying again a save that found something in use.
const (
	retainedSaveRetryMin = 250 * time.Millisecond
	retainedSaveRetryMax = 5 * time.Second
)

// retainedSaveWindow is how long the retained store's saves leave between
// the end of one and the start of the next. A request made within it of a
// save's end waits for the rest of it, and the save made then answers every
// request made meanwhile; a request made later than that is answered at
// once.
//
// A save reads and encodes again everything the retained roots own, in one
// hold of the graph lock for reading, however little of it changed. With a
// save for every request, an engine with six live sessions had the saves'
// goroutine running 78% of the time and allocating 54 of the 60 GB the
// engine allocated in 45 seconds (8.5 TB in under four hours), which kept
// about five cores collecting garbage. The window is measured from a save's
// end, so that saves that take long leave it too.
//
// What it costs is how old the store may be when the process dies: what was
// retained within the window before that is not in it, or is there as the
// save before left it, and its calls run again after the restart. Nothing
// else is lost, and a clean stop saves everything whatever was asked for
// (CloseWithShutdownError).
const retainedSaveWindow = 30 * time.Second

func (c *Cache) runRetainedSaves(ctx context.Context, rs *retainedStore) {
	defer close(rs.done)
	window := retainedSaveWindow
	if c.testRetainedSaveWindow > 0 {
		window = c.testRetainedSaveWindow
	}
	// ended is when the last save made here ended, whatever came of it. The
	// save a start makes of what it restored (openRetainedStore) is not one
	// of them: the first request is answered at once.
	var ended time.Time
	for {
		select {
		case <-rs.wake:
		case <-rs.quit:
			return
		}
		if wait := window - time.Since(ended); !ended.IsZero() && wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-timer.C:
			case <-rs.quit:
				timer.Stop()
				return
			}
			// The save answers the requests made during the wait too.
			select {
			case <-rs.wake:
			default:
			}
		}
		began := time.Now()
		for retry := retainedSaveRetryMin; ; retry = min(2*retry, retainedSaveRetryMax) {
			err := c.saveRetained(ctx)
			if err == nil {
				break
			}
			if !errors.Is(err, ErrPersistStateNotReady) {
				slog.Warn("dagql retained store: save failed", "err", err)
				break
			}
			timer := time.NewTimer(retry)
			select {
			case <-timer.C:
			case <-rs.wake:
				timer.Stop()
			case <-rs.quit:
				timer.Stop()
				return
			}
		}
		ended = time.Now()
		if c.testRetainedSaved != nil {
			c.testRetainedSaved(began, ended)
		}
	}
}

// saveRetained saves the closure of the retained roots into the retained
// store, in one transaction: the store then holds exactly that, as the
// cache's own store holds the closure of every stored root after a stop.
//
// It is a stop's save made while the engine runs. It reads the closure in
// one hold of the graph lock, not the whole store in pieces; it encodes
// records as a live capture does, without waiting for what is in use; and it
// refuses a record that owns mutable storage (checkSavedRecord). A record it
// can never write is left out with the retained roots that own it, as a
// stop's save leaves out what it cannot encode. Anything only in use now
// fails the save with ErrPersistStateNotReady instead, leaving the store as
// the last save left it: leaving the root out would drop what the store
// holds of it, and what the store holds is still what a start can restore,
// the root's older state.
func (c *Cache) saveRetained(ctx context.Context) (rerr error) {
	rs := c.retained
	if rs == nil {
		return nil
	}
	op, err := c.beginCacheOperation()
	if err != nil {
		return err
	}
	defer op.finish(false)
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.db == nil {
		return nil
	}
	began := time.Now()
	var saved *persistStateSnapshot
	defer func() { rs.noteSave(began, saved, rerr) }()
	ctx = context.WithValue(ctx, runningSaveKey{}, true)
	var (
		snapshot persistStateSnapshot
		refused  map[sharedResultID]struct{}
		reasons  []error
	)
	for attempt := 1; ; attempt++ {
		var busy int
		snapshot, busy, err = c.snapshotRetained(ctx, rs, refused)
		if err != nil {
			return err
		}
		if busy > 0 {
			return fmt.Errorf("%w: %d retained result(s) being attached", ErrPersistStateNotReady, busy)
		}
		err = c.applyPersistStateSnapshot(ctx, rs.db, rs.pdb, &snapshot)
		if err == nil {
			break
		}
		var records *persistRefusedRecords
		if !errors.As(err, &records) {
			return err
		}
		if errors.Is(err, ErrPersistStateNotReady) || attempt >= persistRefusedAttempts {
			return err
		}
		if refused == nil {
			refused = make(map[sharedResultID]struct{}, len(records.ids))
		}
		for i, id := range records.ids {
			refused[id] = struct{}{}
			reasons = append(reasons, fmt.Errorf("result %d: %w", id, records.errs[i]))
		}
	}
	rs.kept = snapshot.next
	if !slices.Equal(rs.framesTooLarge, snapshot.framesTooLarge) {
		rs.framesTooLarge = snapshot.framesTooLarge
		if err := snapshot.framesTooLargeErr(); err != nil {
			// Neither this save nor a stop's writes them.
			slog.Warn("dagql retained store leaves out results no save can write, and the retained results that own them: their calls run again after a restart",
				"roots", snapshot.retainedLeftOut, "err", err)
		}
	}
	if !slices.Equal(rs.leftOut, snapshot.retainedLeftOut) {
		rs.leftOut = snapshot.retainedLeftOut
		// Roots left out with no record refused, while some frames are
		// too large to write, are left out for those: the line above
		// said so, and a clean stop doesn't keep them either.
		if len(rs.leftOut) > 0 && (len(reasons) > 0 || len(snapshot.framesTooLarge) == 0) {
			slog.Warn("dagql retained store leaves out retained results it cannot save while the engine runs: a stop that is not clean loses them",
				"roots", rs.leftOut, "err", errors.Join(reasons...))
		}
	}
	slog.Debug("dagql retained store saved", "roots", len(snapshot.retainedRoots), "entries", len(snapshot.next.entries), "written", snapshot.written)
	saved = &snapshot
	return nil
}

// snapshotRetained reads the closure of the retained roots in one hold of
// the graph lock, and works out what a save of it writes. It also counts the
// entries of the closure still being attached.
func (c *Cache) snapshotRetained(ctx context.Context, rs *retainedStore, refused map[sharedResultID]struct{}) (persistStateSnapshot, int, error) {
	if c.persistSeed == (maphash.Seed{}) {
		c.persistSeed = maphash.MakeSeed()
	}
	rd := newPersistRead(&rs.kept, c.persistSeed)
	rd.prints = nil
	rd.onlyRetained, rd.refused = true, refused

	read := c.lookupReadLockGraph(ctx)
	busy, err := c.readRetainedLocked(rd)
	nextResultID := sharedResultID(c.nextSharedResultID.Load())
	writes := c.writes
	read.Unlock()
	if err != nil {
		return persistStateSnapshot{}, 0, err
	}
	snapshot, err := rd.assemble(nextResultID, writes)
	return snapshot, busy, err
}

// readRetainedLocked reads the closure of the retained roots: each entry
// they own, the terms whose output class one of those names, and the classes
// those entries and terms name, each kind in number order as a walk of the
// whole store reads them (walkStoreLocked). It returns how many of the
// entries are still being attached. Requires egraphMu for reading.
func (c *Cache) readRetainedLocked(rd *persistRead) (busy int, _ error) {
	var stack []sharedResultID
	for id, edge := range c.persistedEdgesByResult {
		if edge.retained {
			stack = append(stack, id)
		}
	}
	seen := make(map[sharedResultID]struct{}, len(stack))
	var ids []sharedResultID
	for len(stack) > 0 {
		id := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
		res := c.resultsByID[id]
		if res == nil {
			continue
		}
		if res.attachmentState() != resultAttachmentClean {
			busy++
		}
		for depID := range c.ownedResultIDsLocked(res) {
			stack = append(stack, depID)
		}
	}
	slices.Sort(ids)
	for _, id := range ids {
		if err := c.readEntryLocked(rd, id, c.resultsByID[id]); err != nil {
			return busy, err
		}
	}

	var termIDs []egraphTermID
	seenTerms := map[egraphTermID]struct{}{}
	for _, class := range slices.Compact(slices.Sorted(slices.Values(rd.ids))) {
		for termID := range c.outputEqClassToTerms.All(class) {
			if _, dup := seenTerms[termID]; !dup {
				seenTerms[termID] = struct{}{}
				termIDs = append(termIDs, termID)
			}
		}
	}
	slices.Sort(termIDs)
	for _, id := range termIDs {
		if err := c.readTermLocked(rd, id, c.egraphTerms[id]); err != nil {
			return busy, err
		}
	}

	for _, class := range slices.Compact(slices.Sorted(slices.Values(rd.ids))) {
		if class != 0 {
			c.readClassLocked(rd, class)
		}
	}
	return busy, nil
}

// stopRetainedSaves ends the retained store's saves, waiting for one that is
// being made: a stopping cache does it before it waits for its own work to
// end.
func (c *Cache) stopRetainedSaves() {
	rs := c.retained
	if rs == nil {
		return
	}
	rs.quitOnce.Do(func() { close(rs.quit) })
	<-rs.done
}

// closeRetainedStore stops the retained store's saves and closes it. After a
// clean stop the cache's own store holds everything, and the retained store
// is removed; otherwise it stays for the next start.
func (c *Cache) closeRetainedStore(dbPath string, clean bool) {
	rs := c.retained
	if rs == nil {
		return
	}
	c.stopRetainedSaves()
	rs.closeOnce.Do(func() {
		rs.mu.Lock()
		defer rs.mu.Unlock()
		if err := closeCacheDBs(rs.db, rs.pdb); err != nil {
			slog.Warn("dagql retained store: closing", "err", err)
		}
		rs.db, rs.pdb = nil, nil
		if clean && dbPath != "" {
			if err := wipeSQLiteFiles(dbPath + retainedStoreSuffix); err != nil {
				slog.Warn("dagql retained store: removing it after a clean stop", "err", err)
			}
		}
	})
}
