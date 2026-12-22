package dagql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"hash/maphash"
	"log/slog"
	"net/url"
	"strconv"

	"github.com/dagger/dagger/dagql/persistdb"
)

// ErrFollowerStoreMismatch says the store a follower was asked to open is
// not one it can read: its schema version is not the cache's, or it holds
// none, as a database that was never saved holds none. A file that is no
// database, or that is missing, fails with the database's own error. A
// follower never wipes a store.
var ErrFollowerStoreMismatch = errors.New("follower: the store is not one this cache reads")

// OpenFollowerCache opens a blob-backed cache on the store at dbPath, which
// another process writes (Cache.AttachFollower), without writing it: it opens
// the database read-only, never wipes it, and restores the cache from one
// read transaction, so that every table is read as of one save. FollowedSave
// is that save's number.
//
// The cache is a copy of the store as of that save, with what a restore of the
// store would hold: it serves nothing, and writes nothing, until it becomes
// the store's writer. CatchUpFollower brings it up to the store's later
// saves, and TakeOver makes it the store's writer. Until then a close of it
// discards it, and Checkpoint refuses.
func OpenFollowerCache(ctx context.Context, dbPath string, opts ...CacheOption) (*Cache, error) {
	c := &Cache{
		traceBootID:       newTraceBootID(),
		partContentSource: NewPartContentSource(nil),
		partPrefetchRoom:  func(int64) bool { return true },
		storedLayers:      &storedLayers{},
	}
	for _, opt := range opts {
		opt(c)
	}
	c.nameLocks()
	if !c.blobBacked {
		return nil, errors.New("open a follower: the cache has no blob store")
	}
	c.countsFrames = !c.blobBacked

	// Read-only, with no schema and no journal mode set: the writer made both,
	// and a connection that wrote either would write the store.
	connURL := &url.URL{
		Scheme: "file",
		Path:   dbPath,
		RawQuery: url.Values{
			"mode":    []string{"ro"},
			"_pragma": []string{"busy_timeout=10000"},
		}.Encode(),
	}
	db, err := sql.Open("sqlite", connURL.String())
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", connURL, err)
	}
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping %s: %w", connURL, err)
	}
	c.sqlDB = db
	c.pdb = persistdb.New(db)
	c.persistSeed = maphash.MakeSeed()
	c.hasStore = true
	c.follower = true
	c.dbPath = dbPath
	if err := c.restoreFollower(ctx); err != nil {
		return nil, errors.Join(err, closeCacheDBs(c.sqlDB, c.pdb))
	}
	return c, nil
}

// restoreFollower restores the cache from the store in one read transaction:
// its first read fixes the snapshot every table is then read from.
func (c *Cache) restoreFollower(ctx context.Context) error {
	tx, err := c.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin the follower's read transaction: %w", err)
	}
	defer tx.Rollback()
	q := persistdb.New(tx)

	version, found, err := q.SelectMetaValue(ctx, persistdb.MetaKeySchemaVersion)
	if err != nil {
		return fmt.Errorf("read schema_version metadata: %w", err)
	}
	if !found {
		return fmt.Errorf("%w: it holds no schema version", ErrFollowerStoreMismatch)
	}
	if version != c.persistenceSchemaVersion() {
		return fmt.Errorf("%w: its schema version is %q, not %q", ErrFollowerStoreMismatch, version, c.persistenceSchemaVersion())
	}
	seq, err := storedSaveSeq(ctx, q)
	if err != nil {
		return err
	}
	c.followedSeq.Store(seq)
	// The numbers the writer had allocated by that save, as a restart takes
	// them back (openIdentity), but not its generation: the follower writes
	// nothing.
	if err := c.raiseNextResultIDFromStore(ctx, q); err != nil {
		return err
	}
	if c.testAfterFollowerSnapshot != nil {
		c.testAfterFollowerSnapshot()
	}

	if err := c.importPersistedStateFrom(ctx, q); err != nil {
		return fmt.Errorf("restore the follower's copy: %w", err)
	}
	// The restore changed every entry it restored, and no reader keeps
	// answers from before it: nothing is handed back for it.
	c.egraphMu.Lock()
	c.clearChangesLocked()
	c.egraphMu.Unlock()
	return nil
}

// FollowedSave is the number of the save a follower's copy holds
// (persistdb.MetaKeySaveSeq), which is 0 for a store whose saves wrote no log.
func (c *Cache) FollowedSave() int64 {
	return c.followedSeq.Load()
}

// storedSaveSeq is the number of the store's last save, as q reads it, which is
// 0 for a store whose saves have not been numbered.
func storedSaveSeq(ctx context.Context, q *persistdb.Queries) (int64, error) {
	val, found, err := q.SelectMetaValue(ctx, persistdb.MetaKeySaveSeq)
	if err != nil {
		return 0, fmt.Errorf("read the save number: %w", err)
	}
	if !found {
		return 0, nil
	}
	seq, err := strconv.ParseInt(val, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("read the save number %q: %w", val, err)
	}
	return seq, nil
}

// TakeOver makes a follower the writer of its store, as a start that opens the
// store would, but with the copy it holds: it opens the store for writing,
// takes the store's identity as the next generation of it, and starts the
// work a cache does once it holds a restore, so that its next save writes
// what its copy holds beyond the store's last save, which is nothing unless
// it has changed since.
//
// The caller has caught the follower up (CatchUpFollower) to the store's last
// save, and the store's last writer writes nothing more, nor will any other
// process: the cache does not keep the store from a writer that does. TakeOver
// does not wait for one. A store whose last save the copy does not hold
// fails with ErrFollowerLogGap, and the cache is as it was, a follower that
// can catch up and try again. Any other error leaves it so too. A follower that
// has been closed fails with ErrCacheClosed.
//
// Nothing else may use the cache while it takes the store over. Once it
// returns, the cache is an ordinary one that serves, and saves with Checkpoint.
func (c *Cache) TakeOver(ctx context.Context) error {
	if !c.follower {
		return errors.New("take over: the cache is not a follower")
	}
	// A follower that has been closed holds no store: it has closed its handles,
	// and nothing would close the ones this opens.
	op, err := c.beginCacheOperation()
	if err != nil {
		return fmt.Errorf("take over: %w", err)
	}
	defer op.finish(false)
	db, pdb, err := prepareCacheDBs(ctx, c.dbPath, true)
	if err != nil {
		return fmt.Errorf("take over: open the store for writing: %w", err)
	}
	identity, existing, err := c.claimStore(ctx, db)
	if err != nil {
		return errors.Join(err, closeCacheDBs(db, pdb))
	}

	// The store is this cache's now: its reads and its writes go through the
	// new handles, and the follower's are done with.
	follows, followsPDB := c.sqlDB, c.pdb
	c.sqlDB, c.pdb = db, pdb
	c.identity, c.openedExisting = identity, existing
	c.follower = false
	if err := closeCacheDBs(follows, followsPDB); err != nil {
		slog.Warn("dagql follower: closing the read-only handles of the store it took over", "err", err)
	}

	c.countBootRestored()
	c.startStoredBodyWorker()
	c.queueRestoredTaughtContent()
	return nil
}

// claimStore checks, in one write transaction of the store db opens for
// writing, that the store's last save is the one the copy holds, and takes
// the store's identity as its next generation: no save can commit between the
// two.
func (c *Cache) claimStore(ctx context.Context, db *sql.DB) (_ CacheIdentity, existing bool, _ error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return CacheIdentity{}, false, fmt.Errorf("take over: begin the write transaction: %w", err)
	}
	defer tx.Rollback()
	q := persistdb.New(tx)
	seq, err := storedSaveSeq(ctx, q)
	if err != nil {
		return CacheIdentity{}, false, fmt.Errorf("take over: %w", err)
	}
	if held := c.FollowedSave(); seq != held {
		return CacheIdentity{}, false, fmt.Errorf("take over: %w: the store's last save is %d, and the copy holds %d", ErrFollowerLogGap, seq, held)
	}
	identity, existing, err := c.readIdentity(ctx, q)
	if err != nil {
		return CacheIdentity{}, false, fmt.Errorf("take over: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return CacheIdentity{}, false, fmt.Errorf("take over: commit the identity: %w", err)
	}
	return identity, existing, nil
}
