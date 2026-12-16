package bbolt

import (
	"slices"
	"time"
	"unsafe"
)

// Every entry of a database is a few small allocations (a node, its key and
// value, a bucket's version and its handle), which the Go allocator takes from
// spans that it shares with every other object of the same size class. When a
// prune deletes most of a database's entries, the survivors stay in the spans
// they were made in, one here and one there among the engine's short-lived
// objects, and each keeps its span in use. The database then holds many times
// what its entries need.
//
// A copy of the database (compact) makes the survivors again. It takes the
// writer lock, copies the committed version's buckets, nodes, keys and values
// into new allocations, one object each, and publishes the copy with the store
// that a commit uses. The allocator gives a goroutine's next object of a size
// class a slot in a span of that class that is already partly used before it
// takes a new span, so the copies can fill the holes of spans that are in use,
// and spans that held only the old version's objects can empty once the read
// transactions that began before the swap have ended and a collection has run.
// A copy can also take a slot in a span that an old object is about to vacate,
// and keep it in use, so how much a copy gives back is measured in the engine
// and not assumed. Writes after the swap copy their paths into ordinary
// allocations, as they always have.
//
// The copy does not put the entries into chunks of its own. Go keeps a whole
// allocation alive while any part of it is referenced, so one surviving entry
// would hold its chunk, and every dead entry in the chunk would hold what its
// pointers reach (its value, its subtrees, other chunks), because a write copies
// the path to an entry and never clears the old pointers. Objects of their own
// are freed one at a time.
//
// A copy runs after a prune that removed results, once containerd has collected
// the snapshots and content those results owned, and before the heap goes back
// to the system (CompactDue).

const (
	bucketDataSize = int64(unsafe.Sizeof(bucketData{}))
	bucketSize     = int64(unsafe.Sizeof(Bucket{}))
)

// Compaction is what one copy of a database did.
type Compaction struct {
	// Path is the database's file.
	Path string
	// Entries is the nodes copied, Buckets the versions of buckets among them
	// and the root's.
	Entries int
	Buckets int
	// Freed is the modeled bytes of entries that committed writes had deleted or
	// replaced since the database was opened or last copied, and Held what the
	// database held when this copy began (MemoryBytes), both by the byte model of
	// MemoryBytes: the copy ran because Freed reached Held.
	Freed int64
	Held  int64
	// Bytes is what the copy's objects take by that model, which is the model of
	// the size classes, with every positive payload size below 16 bytes rounded
	// up to the next multiple of 8. It is an estimate of what the copy allocated:
	// it does not establish how far the heap grew, or what it held at its peak
	// while the old and the new version were both live.
	Bytes int64
	// Wait is how long the copy waited for the writer lock, and Hold how long it
	// held it, from taking it to publishing the copy.
	Wait time.Duration
	Hold time.Duration
}

// due reports whether the database has let go of enough to be copied: the
// modeled bytes of entries that committed writes have deleted or replaced since
// it was opened or last copied reach the bytes it holds now, both by the byte
// model of MemoryBytes. It measures how much of the database has turned over, and
// not the holes it left in spans: a read transaction can still hold a replaced
// value, and a large value has a span of its own. It is the rule that dagql uses
// for the graph's maps (mapSlack.due), counted in bytes.
func (db *DB) due() bool {
	return db.freed.Load() >= db.root.Load().bytes
}

// CompactDue copies every open database that is due (due), one after the
// other, and returns what each copy did. A database that is closed while it
// waits for its lock is left out.
func CompactDue() []Compaction {
	openDBs.Lock()
	dbs := make([]*DB, 0, len(openDBs.set))
	for db := range openDBs.set {
		dbs = append(dbs, db)
	}
	openDBs.Unlock()
	slices.SortFunc(dbs, func(a, b *DB) int {
		switch {
		case a.path < b.path:
			return -1
		case a.path > b.path:
			return 1
		}
		return 0
	})

	var done []Compaction
	for _, db := range dbs {
		if !db.due() {
			continue
		}
		if c, copied := db.compact(true); copied {
			done = append(done, c)
		}
	}
	return done
}

// compact copies the committed version and publishes the copy. It returns whether
// it copied: it does not when the database was closed while it waited for the
// writer lock, and, with onlyDue, when the database is no longer due once it
// holds the lock, which the check before it did not.
//
// Nothing the old version holds is changed, and the copy is published last, so a
// call that returns without copying changes nothing. A panic in the copy is not
// recovered: it propagates, as a panic does elsewhere in a prune, after the
// deferred unlock has let go of the writer lock, and it has published nothing.
func (db *DB) compact(onlyDue bool) (c Compaction, copied bool) {
	asked := time.Now()
	db.wmu.Lock()
	held := time.Now()
	defer db.wmu.Unlock()
	if db.closed.Load() || (onlyDue && !db.due()) {
		return Compaction{}, false
	}

	old := db.root.Load()
	var cp copier
	db.root.Store(cp.bucket(old))
	freed := db.freed.Swap(0)
	return Compaction{
		Path:    db.path,
		Entries: cp.entries,
		Buckets: cp.buckets,
		Freed:   freed,
		Held:    old.bytes,
		Bytes:   cp.bytes,
		Wait:    held.Sub(asked),
		Hold:    time.Since(held),
	}, true
}

// copier makes a copy of one version of a database.
type copier struct {
	entries, buckets int
	// bytes is what the copy's objects take, as the allocator rounds them.
	bytes int64
}

// bucket copies a bucket's version and everything under it. The copy is owned
// by no transaction (gen 0), as the versions that Open reads from the file are,
// and keeps the original's sequence, id and byte count: the count follows the
// size classes of the objects an entry takes, and a copy takes the same ones.
func (c *copier) bucket(d *bucketData) *bucketData {
	c.buckets++
	c.bytes += bucketDataSize
	return &bucketData{seq: d.seq, id: d.id, bytes: d.bytes, root: c.tree(d.root)}
}

// tree copies a treap, with its shape and its priorities, so that a copy is
// searched, walked and changed as the original is. A bucket that a read
// transaction had opened has its handle again, as the first read of a bucket
// makes it.
func (c *copier) tree(n *node) *node {
	if n == nil {
		return nil
	}
	kv := make([]byte, len(n.kv))
	copy(kv, n.kv)
	cp := &node{kv: kv, klen: n.klen, prio: n.prio}
	c.entries++
	c.bytes += nodeBytes + heapBytes(len(kv))
	cp.left = c.tree(n.left)
	cp.right = c.tree(n.right)
	if n.bkt != nil {
		cp.bkt = c.bucket(n.bkt)
		if n.bkt.ro.Load() != nil {
			cp.bkt.ro.Store(&Bucket{data: cp.bkt, name: cp.key()})
			c.bytes += bucketSize
		}
	}
	return cp
}
