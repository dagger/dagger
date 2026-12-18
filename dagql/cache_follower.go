package dagql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"hash/maphash"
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
// saves. A close of it discards it, and Checkpoint refuses.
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
	var seq int64
	if val, found, err := q.SelectMetaValue(ctx, persistdb.MetaKeySaveSeq); err != nil {
		return fmt.Errorf("read the save number: %w", err)
	} else if found {
		if seq, err = strconv.ParseInt(val, 10, 64); err != nil {
			return fmt.Errorf("read the save number %q: %w", val, err)
		}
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
