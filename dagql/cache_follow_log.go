package dagql

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"

	"github.com/dagger/dagger/dagql/persistdb"
	"github.com/dagger/dagger/engine/slog"
)

// AttachFollower has the cache's saves record what they write in the store, so
// that another process can read the store while this one writes it, and keep
// a copy of it in step: the save log (persistdb.SaveLogRow) names, for each
// save after the attach, the units the save wrote or deleted, in the
// transaction that wrote them. A save made while no follower is attached
// writes none, so the cache's saves cost what they did before.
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
// Call detach when the follower is done with the log. A close of the cache
// keeps the log, with the save the close makes, for a follower to read.
func (c *Cache) AttachFollower(ctx context.Context) (detach func(), err error) {
	if !c.blobBacked {
		return nil, errors.New("attach a follower: the cache has no blob store")
	}
	op, err := c.beginCacheOperation()
	if err != nil {
		return nil, err
	}
	defer op.finish(false)
	if c.sqlDB == nil || c.pdb == nil {
		return nil, errors.New("attach a follower: the cache has no persistence database")
	}
	// A save holds checkpointMu from the start of its read of the store to
	// the end of its checkpoint, and reads c.followers inside it, so the
	// attach waits for the save that is running, and every save after it
	// writes the log.
	c.checkpointMu.Lock()
	defer c.checkpointMu.Unlock()
	if c.followers.Load() == 0 {
		// What an earlier attach left, when its process ended before it
		// detached, is not the log of the saves to come.
		if err := c.pdb.ClearSaveLog(ctx); err != nil {
			return nil, fmt.Errorf("attach a follower: clear the save log: %w", err)
		}
	}
	c.followers.Add(1)
	// The detach deletes the log through the handle found here, not the
	// cache's: a close that is cancelled while it waits for operations
	// releases the cache's handles with this one still running, and a close
	// that discards doesn't wait at all.
	pdb := c.pdb
	var once sync.Once
	return func() { once.Do(func() { c.detachFollower(pdb) }) }, nil
}

// detachFollower is an attached follower's detach. The last one's deletes the
// log, which no follower reads, through pdb, the handle the attach found. A
// cache that is closing or closed keeps its log and its count: the save its
// close makes is the follower's to read (beginCacheOperation). A detach that
// is admitted and finds the handle released by a close that didn't wait for it
// fails to delete the log, which the close's database no longer holds open.
func (c *Cache) detachFollower(pdb *persistdb.Queries) {
	op, err := c.beginCacheOperation()
	if err != nil {
		return
	}
	defer op.finish(false)
	c.checkpointMu.Lock()
	defer c.checkpointMu.Unlock()
	if c.followers.Add(-1) != 0 {
		return
	}
	if c.testBeforeFollowerLogClear != nil {
		c.testBeforeFollowerLogClear()
	}
	if err := pdb.ClearSaveLog(context.Background()); err != nil {
		slog.Warn("dagql: clear the save log after the last follower detached", "err", err)
	}
}

// writeSaveLog writes the save's log, on the save's transaction q, when a
// follower is attached: the next save number (persistdb.MetaKeySaveSeq) and a
// row for the save and for each unit it wrote or deleted. It runs after the
// save wrote its rows, so that it names the entries whose records it found
// unchanged no more than the save names them in its count.
func (c *Cache) writeSaveLog(ctx context.Context, q *persistdb.Queries, snapshot *persistStateSnapshot) error {
	if c.followers.Load() == 0 {
		return nil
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
