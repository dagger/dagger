package dagql

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"

	"github.com/dagger/dagger/dagql/persistdb"
)

// AttachFollower has the cache's saves record what they write in the store, so
// that another process can read the store while this one writes it, and keep
// a copy of it in step: the save log (persistdb.SaveLogRow) names, for each
// save after the attach, the units the save wrote or deleted, in the
// transaction that wrote them. A save made while no follower is attached
// writes none of that, and only counts itself, so the cache's saves cost
// what they did before but for one number: a follower that has not read it
// finds the log missing the save, and is discarded.
//
// It returns once no save is running that would not record: a follower that
// reads the store after AttachFollower returns finds every later save's units
// in the log. The follower reads the store's save number (persistdb.MetaKeySaveSeq),
// and the log after it, in one read transaction, so that it holds the store as
// of one save and the units of the saves after.
//
// A save in the log's store is checkpointed with PASSIVE while a follower is
// attached, as a follower's read transaction keeps a TRUNCATE checkpoint from
// completing and would stall the save until it ends: the write-ahead log
// then grows for as long as a follower's transaction holds it.
//
// Attaching and detaching touch no database handle: the save that follows the
// first attach, and the one that follows the last detach, delete the log the
// store holds (writeSaveLog), so a cache that is closing can release its
// handles whenever it does. Call detach when the follower is done with the
// log. A close of the cache keeps the log, with the save the close makes, for
// a follower to read.
func (c *Cache) AttachFollower(ctx context.Context) (detach func(), err error) {
	if !c.blobBacked {
		return nil, errors.New("attach a follower: the cache has no blob store")
	}
	if !c.hasStore || c.follower {
		return nil, errors.New("attach a follower: the cache is not the writer of a persistence database")
	}
	op, err := c.beginCacheOperation()
	if err != nil {
		return nil, err
	}
	defer op.finish(false)
	// A save holds checkpointMu from the start of its read of the store to
	// the end of its checkpoint, and reads c.followers inside it, so the
	// attach waits for the save that is running, and every save after it
	// writes the log.
	c.checkpointMu.Lock()
	defer c.checkpointMu.Unlock()
	if c.closing.Load() {
		// A close that doesn't wait for this operation began while it waited
		// for the save.
		return nil, ErrCacheClosed
	}
	if c.followers.Add(1) == 1 {
		// What an earlier attach left, when its process ended before it
		// detached, is not the log of the saves to come.
		c.saveLogReset = true
	}
	var once sync.Once
	return func() { once.Do(c.detachFollower) }, nil
}

// detachFollower is an attached follower's detach. A cache that is closing or
// closed keeps its count and its log: the save its close makes is the
// follower's to read (beginCacheOperation).
func (c *Cache) detachFollower() {
	op, err := c.beginCacheOperation()
	if err != nil {
		return
	}
	defer op.finish(false)
	c.checkpointMu.Lock()
	defer c.checkpointMu.Unlock()
	if c.followers.Add(-1) == 0 {
		// No follower reads the log: the next save deletes it.
		c.saveLogReset = true
	}
}

// writeSaveLog counts the save, on the save's transaction q, and writes its log
// when a follower is attached, after it deletes what the log holds when it
// is to (saveLogReset): the next save number (persistdb.MetaKeySaveSeq),
// and for a save that logs a row for the save and for each unit it wrote or
// deleted. It runs after the save wrote its rows, so that it names the
// entries whose records it found unchanged no more than the save names them
// in its count.
//
// own says the transaction is the cache's own database's: a save of the cache's
// state into another database, as a test makes to compare a full save, writes
// no log and leaves the cache's flags alone.
func (c *Cache) writeSaveLog(ctx context.Context, q *persistdb.Queries, snapshot *persistStateSnapshot, own bool) error {
	if !own || !c.blobBacked {
		return nil
	}
	attached := c.followers.Load() > 0
	if c.saveLogReset {
		// The first save after an attach, and the first after the last
		// detach, delete what the log holds. A row an earlier process left
		// names a save no later than the store's save number, which a
		// follower that reads the store after the attach doesn't read.
		if err := q.ClearSaveLog(ctx); err != nil {
			return fmt.Errorf("delete the save log: %w", err)
		}
		snapshot.clearedSaveLog = true
	}
	var seq int64
	last, ok, err := q.SelectMetaValue(ctx, persistdb.MetaKeySaveSeq)
	if err != nil {
		return fmt.Errorf("read the save number: %w", err)
	}
	if ok {
		if seq, err = strconv.ParseInt(last, 10, 64); err != nil {
			return fmt.Errorf("read the save number %q: %w", last, err)
		}
	}
	seq++
	if err := q.UpsertMeta(ctx, persistdb.MetaKeySaveSeq, strconv.FormatInt(seq, 10)); err != nil {
		return fmt.Errorf("save the save number: %w", err)
	}
	if !attached {
		return nil
	}
	w, err := q.NewSaveLogWriter(ctx)
	if err != nil {
		return err
	}
	defer w.Close()
	var werr error
	add := func(kind int, id int64, key string, gone bool) {
		if werr == nil {
			werr = w.Add(ctx, persistdb.SaveLogRow{Seq: seq, Kind: kind, ID: id, Key: key, Gone: gone})
		}
	}
	add(persistdb.SaveLogSave, 0, "", false)
	for _, id := range snapshot.goneResults {
		add(persistdb.SaveLogResult, id, "", true)
	}
	for _, id := range snapshot.goneTerms {
		add(persistdb.SaveLogTerm, id, "", true)
	}
	for _, id := range snapshot.goneClasses {
		add(persistdb.SaveLogClass, id, "", true)
	}
	for _, id := range snapshot.goneReadTerms {
		add(persistdb.SaveLogReadTerm, id, "", true)
	}
	for _, digest := range snapshot.goneReadPlans {
		add(persistdb.SaveLogReadPlan, 0, digest, true)
	}
	for _, key := range snapshot.goneReadSlots {
		add(persistdb.SaveLogReadSlot, 0, persistdb.SaveLogSlotKey(key.base, key.plan), true)
	}
	for i := range snapshot.results {
		// The entries the save wrote a row of, as it counts them.
		if result := &snapshot.results[i]; result.recordWritten || result.write&^persistWriteRecord != 0 {
			add(persistdb.SaveLogResult, int64(result.resultID), "", false)
		}
	}
	for i := range snapshot.terms {
		add(persistdb.SaveLogTerm, snapshot.terms[i].row.ID, "", false)
	}
	for i := range snapshot.classes {
		add(persistdb.SaveLogClass, snapshot.classes[i].id, "", false)
	}
	for i := range snapshot.readTerms {
		add(persistdb.SaveLogReadTerm, snapshot.readTerms[i].row.ID, "", false)
	}
	for i := range snapshot.readPlans {
		add(persistdb.SaveLogReadPlan, 0, snapshot.readPlans[i].Digest, false)
	}
	for i := range snapshot.readSlots {
		slot := &snapshot.readSlots[i]
		add(persistdb.SaveLogReadSlot, 0, persistdb.SaveLogSlotKey(slot.BaseSelfDigest, slot.PlanDigest), false)
	}
	if werr != nil {
		return fmt.Errorf("write the save log: %w", werr)
	}
	return nil
}
