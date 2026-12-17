package clientdb

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/dagger/dagger/engine/slog"
	"github.com/moby/locker"
)

// CollectGarbageAfter is the time after which a store is considered garbage.
const CollectGarbageAfter = time.Hour

// Defaults for OpenHeld: how long a reader-only store stays open after its
// last use, and how many such stores may be held at once.
const (
	DefaultIdleHold     = 90 * time.Second
	DefaultMaxIdleHolds = 8
)

var errDBsClosed = errors.New("telemetry store registry is closed")

var errStoreRetired = errors.New("telemetry store was retired")

// DBs owns the refcounted set of open per-client telemetry stores. Live client
// runtimes and readers retain references; the final Close releases the streams.
//
// A store whose last reference closes is reopened when telemetry for its
// client arrives late, for example from the session's shutdown flush after the
// client's runtime was reclaimed. DBs remembers where each closed store's
// streams ended, so such a reopen appends without scanning the store; see
// OpenForAppend.
//
// Readers of ended sessions (archive requests) open stores with OpenHeld,
// which keeps the store open for an idle period after use, so that a burst of
// requests does not replay the whole store from disk per request. Such an
// idle hold is a reference of its own, but it never blocks Remove, GC or
// Close: each of those releases the hold first.
type DBs struct {
	Root string
	// IdleHold and MaxIdleHolds configure OpenHeld. Set them before use.
	IdleHold     time.Duration
	MaxIdleHolds int

	open        map[string]*DB
	closedAt    map[string]*storePosition
	retired     map[string]time.Time // since when, until GC forgets it (see Retire)
	held        map[string]*idleHold
	opening     int
	closed      bool
	mu          sync.RWMutex
	openingCond *sync.Cond

	perStoreLock *locker.Locker
	tailBudget   int64
	openStore    func(context.Context, string, string, int64, *storePosition) (*DB, error)
}

// idleHold is the reference OpenHeld keeps on a store until it has been idle
// for the registry's IdleHold. Its fields are guarded by DBs.mu.
type idleHold struct {
	store    *DB
	deadline time.Time
	timer    *time.Timer
}

// OpenStats is a measured snapshot of currently open telemetry stores.
// Each referenced store owns exactly three stream handles.
type OpenStats struct {
	Stores  int
	Streams int
	Refs    int
}

func (r *DBs) OpenStats() OpenStats {
	r.mu.RLock()
	defer r.mu.RUnlock()
	stats := OpenStats{Stores: len(r.open), Streams: len(r.open) * 3}
	for _, store := range r.open {
		stats.Refs += store.refCount
	}
	return stats
}

func NewDBs(root string) *DBs {
	r := &DBs{
		Root:         root,
		IdleHold:     DefaultIdleHold,
		MaxIdleHolds: DefaultMaxIdleHolds,
		open:         make(map[string]*DB),
		closedAt:     make(map[string]*storePosition),
		retired:      make(map[string]time.Time),
		held:         make(map[string]*idleHold),
		perStoreLock: locker.New(),
		tailBudget:   telemetryTailBudget,
		openStore:    openStoreStreams,
	}
	r.openingCond = sync.NewCond(&r.mu)
	return r
}

// Open returns a reference to the client's store, with its indexes built
// over every row it holds. Close the reference when done with it.
func (r *DBs) Open(ctx context.Context, clientID string) (*DB, error) {
	return r.openIndexed(ctx, clientID, false)
}

// OpenHeld opens clientID like Open, and additionally keeps the store open
// until it has gone unused for IdleHold; every OpenHeld refreshes that
// deadline. Use it for readers of stores no live session holds, such as
// archive requests, which otherwise reopen (and replay) the store per
// request. At most MaxIdleHolds stores are held; the least recently used hold
// beyond that is released. The caller still closes the returned handle.
func (r *DBs) OpenHeld(ctx context.Context, clientID string) (*DB, error) {
	store, err := r.openIndexed(ctx, clientID, true)
	if err != nil {
		return nil, err
	}
	r.evictIdleHolds()
	return store, nil
}

func (r *DBs) openIndexed(ctx context.Context, clientID string, hold bool) (*DB, error) {
	store, _, err := r.openStoreRef(ctx, clientID, hold)
	if err != nil {
		return nil, err
	}
	// Built outside the per-store lock: appends to the store go on while it
	// is built, and ensureIndexed catches up on them.
	if err := store.ensureIndexed(ctx); err != nil {
		return nil, errors.Join(err, store.Close())
	}
	return store, nil
}

// OpenForAppend returns a reference to the client's store for appending
// telemetry, or for reading its rows in order. Unlike Open it doesn't build
// the store's indexes, so reopening a closed store this way reads none of its
// rows; the selectors that answer from the indexes must not be used through
// it. Close the reference when done with it.
func (r *DBs) OpenForAppend(ctx context.Context, clientID string) (*DB, error) {
	store, _, err := r.openStoreRef(ctx, clientID, false)
	return store, err
}

// OpenTimings says where an open spent its time, for a caller that reports
// slow telemetry writes.
type OpenTimings struct {
	// LockWait is the time waiting for the client's store lock, which an
	// open, close or removal of the same client's store holds.
	LockWait time.Duration
	// Open is the rest: the registry's mutex, and opening the files when the
	// store was not open.
	Open time.Duration
}

// OpenForAppendTimed is OpenForAppend, and also says where the open spent its
// time.
func (r *DBs) OpenForAppendTimed(ctx context.Context, clientID string) (*DB, OpenTimings, error) {
	return r.openStoreRef(ctx, clientID, false)
}

func (r *DBs) openStoreRef(ctx context.Context, clientID string, hold bool) (*DB, OpenTimings, error) {
	lockStart := time.Now()
	r.perStoreLock.Lock(clientID)
	defer r.perStoreLock.Unlock(clientID)
	timings := OpenTimings{LockWait: time.Since(lockStart)}
	openStart := time.Now()
	store, err := r.openStoreLocked(ctx, clientID, hold)
	timings.Open = time.Since(openStart)
	return store, timings, err
}

// openStoreLocked requires clientID's per-store lock.
func (r *DBs) openStoreLocked(ctx context.Context, clientID string, hold bool) (*DB, error) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, errDBsClosed
	}
	if store := r.open[clientID]; store != nil {
		store.refCount++
		if hold {
			r.holdLocked(clientID, store)
		}
		r.mu.Unlock()
		return store, nil
	}
	if _, retired := r.retired[clientID]; retired {
		r.mu.Unlock()
		return nil, fmt.Errorf("open client %q: %w", clientID, errStoreRetired)
	}
	pos := r.closedAt[clientID]
	delete(r.closedAt, clientID)
	r.opening++
	r.mu.Unlock()

	store, err := r.openStore(ctx, r.Root, clientID, r.tailBudget, pos)

	r.mu.Lock()
	r.opening--
	r.openingCond.Broadcast()
	if err != nil {
		r.mu.Unlock()
		return nil, err
	}
	if r.closed {
		err = errors.Join(errDBsClosed, store.closeStreams())
		r.mu.Unlock()
		return nil, err
	}
	store.refCount = 1
	store.closeFn = func() error {
		return r.close(store)
	}
	r.open[clientID] = store
	if hold {
		r.holdLocked(clientID, store)
	}
	r.mu.Unlock()
	return store, nil
}

// holdLocked takes or refreshes clientID's idle hold on store. It requires
// r.mu and clientID's per-store lock, with store open and referenced.
func (r *DBs) holdLocked(clientID string, store *DB) {
	if _, retired := r.retired[clientID]; retired {
		return
	}
	if r.IdleHold <= 0 || r.MaxIdleHolds <= 0 {
		return
	}
	deadline := time.Now().Add(r.IdleHold)
	if h := r.held[clientID]; h != nil {
		// While a hold exists its store stays open, so it is this store.
		h.deadline = deadline
		return
	}
	h := &idleHold{store: store, deadline: deadline}
	store.refCount++
	r.held[clientID] = h
	h.timer = time.AfterFunc(r.IdleHold, func() { r.expireIdleHold(clientID, h) })
}

// expireIdleHold releases h once its deadline has passed, or re-arms its timer
// for a deadline refreshed since it was set. A store still in use by other
// handles is not idle: its hold is extended, so a request outliving IdleHold
// does not close the store (and drop its caches) when it finishes.
func (r *DBs) expireIdleHold(clientID string, h *idleHold) {
	r.mu.Lock()
	if r.held[clientID] != h {
		r.mu.Unlock()
		return
	}
	if h.store.refCount > 1 {
		h.deadline = time.Now().Add(r.IdleHold)
	}
	if remaining := time.Until(h.deadline); remaining > 0 {
		h.timer.Reset(remaining)
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()
	r.releaseIdleHold(clientID, h)
}

// releaseIdleHold drops h's reference, if h is still clientID's hold. It
// takes clientID's per-store lock, so the caller must not hold it.
func (r *DBs) releaseIdleHold(clientID string, h *idleHold) {
	r.perStoreLock.Lock(clientID)
	defer r.perStoreLock.Unlock(clientID)
	if err := r.releaseIdleHoldLocked(clientID, h); err != nil {
		slog.Warn("closing idle telemetry store", "clientID", clientID, "err", err)
	}
}

// releaseIdleHoldLocked drops clientID's idle hold (h, or whichever hold it
// has when h is nil), closing the store if that was its last reference. It
// requires clientID's per-store lock and not r.mu.
func (r *DBs) releaseIdleHoldLocked(clientID string, h *idleHold) error {
	r.mu.Lock()
	current := r.held[clientID]
	if current == nil || (h != nil && current != h) {
		r.mu.Unlock()
		return nil
	}
	delete(r.held, clientID)
	current.timer.Stop()
	r.mu.Unlock()
	return r.closeLocked(current.store)
}

// evictIdleHolds releases the least recently used holds beyond MaxIdleHolds.
func (r *DBs) evictIdleHolds() {
	for {
		r.mu.Lock()
		if len(r.held) <= max(r.MaxIdleHolds, 0) {
			r.mu.Unlock()
			return
		}
		var victimID string
		var victim *idleHold
		for clientID, h := range r.held {
			if victim == nil || h.deadline.Before(victim.deadline) {
				victimID, victim = clientID, h
			}
		}
		r.mu.Unlock()
		r.releaseIdleHold(victimID, victim)
	}
}

// close assumes no registry mutex is held. The per-client lock serializes
// reference changes and keeps a new writer from opening until the old one closes.
func (r *DBs) close(store *DB) error {
	r.perStoreLock.Lock(store.clientID)
	defer r.perStoreLock.Unlock(store.clientID)
	return r.closeLocked(store)
}

// closeLocked drops one reference to store. It requires store's per-store
// lock and not r.mu.
func (r *DBs) closeLocked(store *DB) error {
	r.mu.Lock()
	if store.refCount <= 0 {
		r.mu.Unlock()
		return errStoreClosed
	}
	store.refCount--
	if store.refCount > 0 {
		r.mu.Unlock()
		return nil
	}
	delete(r.open, store.clientID)
	// Whether to delete the store is settled with its last reference, so GC
	// forgetting the retirement meanwhile can't keep it.
	_, retired := r.retired[store.clientID]
	r.mu.Unlock()
	err := store.closeStreams()
	if retired {
		// Deleted even when the final spill failed, as it does on a full disk.
		return errors.Join(err, r.removeStreams(store.clientID))
	}
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.closedAt[store.clientID] = store.position()
	r.mu.Unlock()
	return nil
}

// Retire deletes a client's store once nothing can read it any more: now if
// nothing holds it, or when its last reference closes. From then on the
// store can't be reopened, so a late writer can't recreate it. A session
// retires its clients' stores when it ends.
func (r *DBs) Retire(clientID string) error {
	r.perStoreLock.Lock(clientID)
	defer r.perStoreLock.Unlock(clientID)
	r.mu.Lock()
	r.retired[clientID] = time.Now()
	delete(r.closedAt, clientID)
	r.mu.Unlock()
	// Retirement must not wait for a reader-only idle hold to expire.
	holdErr := r.releaseIdleHoldLocked(clientID, nil)
	r.mu.Lock()
	used := r.open[clientID] != nil
	r.mu.Unlock()
	if used {
		return holdErr
	}
	return errors.Join(holdErr, r.removeStreams(clientID))
}

// Close prevents new stores from opening, waits for in-flight opens, and
// releases idle holds. Actively referenced stores remain usable and close
// their streams when their final handle is released.
func (r *DBs) Close() error {
	r.mu.Lock()
	r.closed = true
	for r.opening > 0 {
		r.openingCond.Wait()
	}
	held := r.held
	r.held = make(map[string]*idleHold)
	for _, h := range held {
		h.timer.Stop()
	}
	r.mu.Unlock()
	var result error
	for clientID, h := range held {
		r.perStoreLock.Lock(clientID)
		result = errors.Join(result, r.closeLocked(h.store))
		r.perStoreLock.Unlock(clientID)
	}
	return result
}

type storeGCGroup struct {
	clientID string
	newest   time.Time
	names    []string
}

// GC removes complete client stores whose newest stream (or transitional
// SQLite sidecar) is older than CollectGarbageAfter. Grouping files by client
// keeps a recently active stream from being separated from an older sibling.
func (r *DBs) GC(keep map[string]bool) error {
	r.mu.Lock()
	for clientID, at := range r.retired {
		// A store still held is deleted when its last reference closes.
		if r.open[clientID] == nil && time.Since(at) >= CollectGarbageAfter {
			delete(r.retired, clientID)
		}
	}
	r.mu.Unlock()
	return r.collect(keep, CollectGarbageAfter)
}

// Sweep removes every client store not in keep, however recent. An engine
// sweeps when it starts: its previous run's sessions and forwarders are gone,
// so nothing but the archives in keep can read those stores.
func (r *DBs) Sweep(keep map[string]bool) error {
	return r.collect(keep, 0)
}

// collect removes the unreferenced client stores not in keep whose newest
// stream is at least minAge old.
func (r *DBs) collect(keep map[string]bool, minAge time.Duration) error {
	entries, err := os.ReadDir(r.Root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("readdir %s: %w", r.Root, err)
	}

	groups := make(map[string]*storeGCGroup)
	for _, entry := range entries {
		clientID, recognized := storeFileClientID(entry.Name())
		if !recognized {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return fmt.Errorf("stat %s: %w", entry.Name(), err)
		}
		group := groups[clientID]
		if group == nil {
			group = &storeGCGroup{clientID: clientID}
			groups[clientID] = group
		}
		group.names = append(group.names, entry.Name())
		if info.ModTime().After(group.newest) {
			group.newest = info.ModTime()
		}
	}

	var removed []string
	var result error
	for _, group := range groups {
		if keep[group.clientID] || time.Since(group.newest) < minAge {
			continue
		}

		r.perStoreLock.Lock(group.clientID)
		// An idle hold never keeps an otherwise collectable store.
		if err := r.releaseIdleHoldLocked(group.clientID, nil); err != nil {
			result = errors.Join(result, fmt.Errorf("close idle store %s: %w", group.clientID, err))
		}
		r.mu.Lock()
		store := r.open[group.clientID]
		if store != nil {
			slog.Warn("skipping garbage collection of referenced client telemetry store", "clientID", group.clientID)
			r.mu.Unlock()
			r.perStoreLock.Unlock(group.clientID)
			continue
		}
		delete(r.closedAt, group.clientID)
		r.mu.Unlock()
		for _, name := range group.names {
			if err := os.RemoveAll(filepath.Join(r.Root, name)); err != nil {
				result = errors.Join(result, fmt.Errorf("remove %s: %w", name, err))
				continue
			}
			removed = append(removed, name)
		}
		r.perStoreLock.Unlock(group.clientID)
	}
	if len(removed) > 0 {
		slog.ExtraDebug("removed client telemetry stores", "files", removed)
	}
	return result
}

// Remove deletes a store only when no live writer or reader holds a reference.
// An idle hold (see OpenHeld) is released first rather than blocking removal.
// The same per-store lock serializes reopening, so GC cannot unlink a newly
// reopened archive stream.
func (r *DBs) Remove(clientID string) (bool, error) {
	r.perStoreLock.Lock(clientID)
	defer r.perStoreLock.Unlock(clientID)
	if err := r.releaseIdleHoldLocked(clientID, nil); err != nil {
		return false, err
	}
	r.mu.Lock()
	used := r.open[clientID] != nil
	if !used {
		delete(r.closedAt, clientID)
	}
	r.mu.Unlock()
	if used {
		return false, nil
	}
	err := r.removeStreams(clientID)
	return err == nil, err
}

// removeStreams deletes a client's stream files. The caller holds the
// client's per-store lock and has made sure nothing has the store open.
func (r *DBs) removeStreams(clientID string) error {
	var result error
	for _, suffix := range storeStreamSuffixes {
		err := os.Remove(filepath.Join(r.Root, clientID+suffix))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			result = errors.Join(result, err)
		}
	}
	return result
}

// StoreSize is the on-disk size of a client's store streams, measured without
// opening (and replaying) the store. Missing streams count as empty.
func (r *DBs) StoreSize(clientID string) (int64, error) {
	var total int64
	for _, suffix := range storeStreamSuffixes {
		info, err := os.Stat(filepath.Join(r.Root, clientID+suffix))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, err
		}
		total += info.Size()
	}
	return total, nil
}

var storeStreamSuffixes = []string{".spans.log", ".logs.log", ".metrics.log"}

func storeFileClientID(name string) (string, bool) {
	for _, suffix := range storeStreamSuffixes {
		if clientID, found := strings.CutSuffix(name, suffix); found && clientID != "" {
			return clientID, true
		}
	}
	if dbAt := strings.Index(name, ".db"); dbAt > 0 {
		suffix := name[dbAt+len(".db"):]
		if suffix == "" || suffix == "-wal" || suffix == "-shm" {
			return name[:dbAt], true
		}
	}
	return "", false
}
