package bbolt

import (
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"
)

// deleteEngineMetadata deletes the snapshots and blobs that loadEngineMetadata
// made, except every keepth one, in transactions of a thousand.
func deleteEngineMetadata(t *testing.T, db *DB, snapshots, keep int) {
	t.Helper()
	for from := 0; from < snapshots; from += 1000 {
		if err := db.Update(func(tx *Tx) error {
			snaps, blobs := tx.Bucket([]byte("snapshots")), tx.Bucket([]byte("blobs"))
			for i := from; i < min(from+1000, snapshots); i++ {
				if i%keep == 0 {
					continue
				}
				if err := snaps.DeleteBucket([]byte(fmt.Sprintf("%025d", i))); err != nil {
					return err
				}
				if err := blobs.DeleteBucket([]byte(fmt.Sprintf("sha256:%064d", i))); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// objectsOf records the address of every node, bucket version and key and value
// under d, d included.
func objectsOf(d *bucketData, into map[unsafe.Pointer]struct{}) {
	into[unsafe.Pointer(d)] = struct{}{}
	_ = walk(d.root, func(n *node) error {
		into[unsafe.Pointer(n)] = struct{}{}
		into[unsafe.Pointer(unsafe.SliceData(n.kv))] = struct{}{}
		if n.bkt != nil {
			objectsOf(n.bkt, into)
		}
		return nil
	})
}

// A copy of a database holds what the database held: the same buckets, keys,
// values and sequences, the same count of bytes, and the same file once it is
// closed. It shares no object with the version it copied, so that the old
// version can be collected, and each bucket version has the handle that a read
// transaction made for it before.
func TestCompactCopiesTheCommittedVersion(t *testing.T) {
	t.Parallel()
	const snapshots = 2000
	db := openMemoryDB(t)
	fill(t, db)
	loadEngineMetadata(t, db, snapshots)
	readEngineMetadata(t, db, snapshots)
	if err := db.Update(func(tx *Tx) error {
		v1 := tx.Bucket([]byte("v1"))
		empty, err := v1.CreateBucket([]byte("an empty bucket"))
		if err != nil {
			return err
		}
		return empty.SetSequence(9)
	}); err != nil {
		t.Fatal(err)
	}
	// The dump opens every bucket, as the engine's reads do.
	was, held := dump(t, db), db.MemoryBytes()
	old := db.root.Load()
	oldObjects := map[unsafe.Pointer]struct{}{}
	objectsOf(old, oldObjects)

	c, copied := db.compact(false)
	if !copied {
		t.Fatal("the copy did not run")
	}

	if now := dump(t, db); now != was {
		t.Fatalf("the copy changed what the database holds")
	}
	if got := db.MemoryBytes(); got != held {
		t.Fatalf("the database counted %d bytes before the copy and %d after", held, got)
	}
	if wrong := wrongBytes(db.root.Load(), ""); wrong != "" {
		t.Fatal(wrong)
	}
	if db.root.Load() == old {
		t.Fatal("the copy did not publish a new version")
	}
	newObjects := map[unsafe.Pointer]struct{}{}
	objectsOf(db.root.Load(), newObjects)
	if len(newObjects) != len(oldObjects) {
		t.Fatalf("the copy has %d objects and the original %d", len(newObjects), len(oldObjects))
	}
	for p := range newObjects {
		if _, shared := oldObjects[p]; shared {
			t.Fatalf("the copy shares the object at %p with the original", p)
		}
	}

	// The copy took the objects the count says the entries take, but for the root
	// bucket's handle, which no read transaction makes.
	entries, buckets := 0, 1
	var count func(d *bucketData)
	count = func(d *bucketData) {
		_ = walk(d.root, func(n *node) error {
			entries++
			if n.bkt != nil {
				buckets++
				count(n.bkt)
			}
			return nil
		})
	}
	count(db.root.Load())
	if c.Entries != entries || c.Buckets != buckets || c.Held != held || c.Path != db.Path() || c.Bytes != held-bucketSize {
		t.Fatalf("the copy reports %d entries, %d buckets, %d bytes taken, %d held, path %q; the database has %d entries, %d buckets, %d bytes taken, %d held, path %q",
			c.Entries, c.Buckets, c.Bytes, c.Held, c.Path, entries, buckets, held-bucketSize, held, db.Path())
	}

	// Every bucket version has its handle, which the read transactions share.
	var visit func(d *bucketData)
	visit = func(d *bucketData) {
		_ = walk(d.root, func(n *node) error {
			if n.bkt == nil {
				return nil
			}
			if h := n.bkt.ro.Load(); h == nil || h.data != n.bkt || string(h.name) != string(n.key()) || h.tx != nil {
				t.Errorf("the bucket %q has the handle %+v", n.key(), h)
			}
			visit(n.bkt)
			return nil
		})
	}
	visit(db.root.Load())
	if err := db.View(func(tx *Tx) error {
		if got, want := tx.Bucket([]byte("v1")), get(db.root.Load().root, []byte("v1")).bkt.ro.Load(); got != want {
			t.Errorf("a read transaction opened %p for a bucket whose handle is %p", got, want)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	path := db.Path()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	again, err := Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if now := dump(t, again); now != was {
		t.Fatalf("the file of the copy holds something else")
	}
}

// A read transaction that began before the swap goes on reading its own version,
// whatever the writes and the copy do after it.
func TestCompactLeavesAReadTransactionItsVersion(t *testing.T) {
	t.Parallel()
	db := openMemoryDB(t)
	fill(t, db)

	old, err := db.Begin(false)
	if err != nil {
		t.Fatal(err)
	}
	was := dumpTx(old)
	snap := old.Bucket([]byte("v1")).Bucket([]byte("snap-007"))

	if err := db.Update(func(tx *Tx) error {
		v1 := tx.Bucket([]byte("v1"))
		for i := 0; i < 40; i++ {
			if err := v1.DeleteBucket([]byte(fmt.Sprintf("snap-%03d", i))); err != nil {
				return err
			}
		}
		return v1.Put([]byte("new"), []byte("value"))
	}); err != nil {
		t.Fatal(err)
	}
	if _, copied := db.compact(false); !copied {
		t.Fatal("the copy did not run")
	}
	if err := db.Update(func(tx *Tx) error {
		return tx.Bucket([]byte("v1")).Put([]byte("after"), []byte("value"))
	}); err != nil {
		t.Fatal(err)
	}

	if now := dumpTx(old); now != was {
		t.Fatalf("a read transaction that began before the copy sees:\n%s\ninstead of:\n%s", now, was)
	}
	if got := snap.Get([]byte("parent")); string(got) != "snap-006" {
		t.Fatalf("a handle opened before the copy reads %q", got)
	}
	if err := old.Rollback(); err != nil {
		t.Fatal(err)
	}
	now := dump(t, db)
	if strings.Contains(now, "snap-007") || !strings.Contains(now, `"new"="value"`) || !strings.Contains(now, `"after"="value"`) {
		t.Fatalf("a transaction that began after the copy sees:\n%s", now)
	}
}

// Writes after the swap work, whatever their kind, and a read transaction that
// holds the copy's version does not see them.
func TestWritesAfterACopyLeaveTheCopyAlone(t *testing.T) {
	t.Parallel()
	db := openMemoryDB(t)
	fill(t, db)
	if _, copied := db.compact(false); !copied {
		t.Fatal("the copy did not run")
	}
	reader, err := db.Begin(false)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Rollback()
	was := dumpTx(reader)

	if err := db.Update(func(tx *Tx) error {
		v1 := tx.Bucket([]byte("v1"))
		snap := v1.Bucket([]byte("snap-007"))
		if err := snap.Put([]byte("added"), []byte("value")); err != nil {
			return err
		}
		if err := snap.Put([]byte("parent"), []byte("a longer value than the one it replaces")); err != nil {
			return err
		}
		if err := snap.Delete([]byte("empty")); err != nil {
			return err
		}
		if _, err := snap.NextSequence(); err != nil {
			return err
		}
		child, err := snap.CreateBucket([]byte("child"))
		if err != nil {
			return err
		}
		if err := child.Put([]byte("k"), []byte("v")); err != nil {
			return err
		}
		if err := v1.DeleteBucket([]byte("snap-001")); err != nil {
			return err
		}
		c := v1.Bucket([]byte("snap-002")).Cursor()
		for k, _ := c.First(); k != nil; k, _ = c.Next() {
			if err := c.Delete(); err != nil {
				return err
			}
		}
		return v1.SetSequence(78)
	}); err != nil {
		t.Fatal(err)
	}

	if now := dumpTx(reader); now != was {
		t.Fatalf("a write after the copy changed the version a reader holds:\n%s\ninstead of:\n%s", now, was)
	}
	now := dump(t, db)
	for _, want := range []string{`"added"="value"`, "a longer value than the one it replaces", `"child"/`, `"k"="v"`, "seq=78"} {
		if !strings.Contains(now, want) {
			t.Fatalf("after the writes, the database lacks %s:\n%s", want, now)
		}
	}
	if strings.Contains(now, `"snap-001"`) {
		t.Fatalf("a bucket deleted after the copy is still there")
	}
	if wrong := wrongBytes(db.root.Load(), ""); wrong != "" {
		t.Fatal(wrong)
	}
	if got, walked := db.MemoryBytes(), treeBytes(db); got != walked {
		t.Fatalf("counted %d, but the tree holds %d", got, walked)
	}
}

// A copy is due when the bytes of entries the database has let go of since the
// last one reach what it holds now. A deleted bucket counts what is under it, a
// transaction that is rolled back counts nothing, and CompactDue copies the
// databases that are due and no other.
func TestCompactDueFollowsTheBytesFreed(t *testing.T) {
	// Not parallel: CompactDue copies every database that is open and due, the
	// ones of other tests too.
	const snapshots = 1000
	db := openMemoryDB(t)
	loadEngineMetadata(t, db, snapshots)
	if db.freed.Load() != 0 || db.due() {
		t.Fatalf("a database that nothing was freed in has %d bytes freed, due %v", db.freed.Load(), db.due())
	}

	// A transaction that is rolled back frees nothing.
	tx, err := db.Begin(true)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Bucket([]byte("snapshots")).DeleteBucket([]byte(fmt.Sprintf("%025d", 900))); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if got := db.freed.Load(); got != 0 {
		t.Fatalf("a rolled back transaction freed %d bytes", got)
	}

	// A deleted bucket counts what it held: its keys and the bucket under it.
	held := db.MemoryBytes()
	if err := db.Update(func(tx *Tx) error {
		return tx.Bucket([]byte("snapshots")).DeleteBucket([]byte(fmt.Sprintf("%025d", 900)))
	}); err != nil {
		t.Fatal(err)
	}
	if got, want := db.freed.Load(), held-db.MemoryBytes(); got != want || got < 500 {
		t.Fatalf("deleting a snapshot of %d bytes counted %d", want, got)
	}

	// A key counts too.
	before := db.freed.Load()
	if err := db.Update(func(tx *Tx) error {
		return tx.Bucket([]byte("snapshots")).Bucket([]byte(fmt.Sprintf("%025d", 901))).Delete([]byte("kind"))
	}); err != nil {
		t.Fatal(err)
	}
	if got := db.freed.Load() - before; got != nodeBytes+heapBytes(len("kind")+1) {
		t.Fatalf("deleting a key of one byte counted %d", got)
	}

	// Four of ten snapshots and blobs deleted: the database holds more than it
	// let go of. Seven of ten: it let go of more than it holds.
	deleteEngineMetadata(t, db, snapshots*4/10, 1<<30)
	if db.due() {
		t.Fatalf("a database that let go of %d bytes and holds %d is due", db.freed.Load(), db.MemoryBytes())
	}
	if copies := CompactDue(); copiedPath(copies, db.Path()) {
		t.Fatalf("CompactDue copied a database that is not due: %v", copies)
	}
	if err := db.Update(func(tx *Tx) error {
		snaps, blobs := tx.Bucket([]byte("snapshots")), tx.Bucket([]byte("blobs"))
		for i := snapshots * 4 / 10; i < snapshots*7/10; i++ {
			if err := snaps.DeleteBucket([]byte(fmt.Sprintf("%025d", i))); err != nil {
				return err
			}
			if err := blobs.DeleteBucket([]byte(fmt.Sprintf("sha256:%064d", i))); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !db.due() {
		t.Fatalf("a database that let go of %d bytes and holds %d is not due", db.freed.Load(), db.MemoryBytes())
	}

	freed, held := db.freed.Load(), db.MemoryBytes()
	var c Compaction
	for _, got := range CompactDue() {
		if got.Path == db.Path() {
			c = got
		}
	}
	if c.Path == "" {
		t.Fatalf("CompactDue did not copy a database that is due")
	}
	if c.Freed != freed || c.Held != held {
		t.Fatalf("the copy reports %d bytes freed and %d held; the database had %d and %d", c.Freed, c.Held, freed, held)
	}
	if db.freed.Load() != 0 || db.due() {
		t.Fatalf("after its copy the database has %d bytes freed, due %v", db.freed.Load(), db.due())
	}
	if copies := CompactDue(); copiedPath(copies, db.Path()) {
		t.Fatalf("CompactDue copied the database again: %v", copies)
	}
}

func copiedPath(copies []Compaction, path string) bool {
	for _, c := range copies {
		if c.Path == path {
			return true
		}
	}
	return false
}

// A value that a write replaces leaves a hole as a deleted one does, so its
// bytes count as freed, whatever the size of the value that replaces it. A
// database whose only entry shrank from a megabyte to a byte is due, and its
// copy takes a few hundred bytes.
func TestCompactDueCountsTheValueAReplacementFrees(t *testing.T) {
	t.Parallel()
	db := openMemoryDB(t)
	key := []byte("key")
	if err := db.Update(func(tx *Tx) error {
		b, err := tx.CreateBucket([]byte("b"))
		if err != nil {
			return err
		}
		return b.Put(key, make([]byte, 1<<20))
	}); err != nil {
		t.Fatal(err)
	}
	if got := db.freed.Load(); got != 0 {
		t.Fatalf("writing a new key freed %d bytes", got)
	}
	big := heapBytes(len(key) + 1<<20)

	if err := db.Update(func(tx *Tx) error { return tx.Bucket([]byte("b")).Put(key, []byte("x")) }); err != nil {
		t.Fatal(err)
	}
	if got := db.freed.Load(); got != big {
		t.Fatalf("replacing a value of %d bytes by one byte freed %d", big, got)
	}
	if !db.due() {
		t.Fatalf("a database that let go of %d bytes and holds %d is not due", db.freed.Load(), db.MemoryBytes())
	}

	// A value replaced by one of its own size frees it too.
	if err := db.Update(func(tx *Tx) error { return tx.Bucket([]byte("b")).Put(key, []byte("y")) }); err != nil {
		t.Fatal(err)
	}
	if got := db.freed.Load(); got != big+heapBytes(len(key)+1) {
		t.Fatalf("replacing a value by another of its size freed %d more", got-big)
	}

	c, copied := db.compact(true)
	if !copied || c.Freed != big+heapBytes(len(key)+1) {
		t.Fatalf("copied %v, freed %d", copied, c.Freed)
	}
	if c.Bytes > 1024 {
		t.Fatalf("the copy of a database of %d bytes took %d", c.Held, c.Bytes)
	}
	if wrong := wrongBytes(db.root.Load(), ""); wrong != "" {
		t.Fatal(wrong)
	}
}

// A database that was emptied is due, and its copy is its root bucket.
func TestCompactOfAnEmptiedDatabaseTakesItsRootOnly(t *testing.T) {
	t.Parallel()
	db := openMemoryDB(t)
	if err := db.Update(func(tx *Tx) error {
		b, err := tx.CreateBucket([]byte("b"))
		if err != nil {
			return err
		}
		return b.Put([]byte("k"), []byte("v"))
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Update(func(tx *Tx) error { return tx.DeleteBucket([]byte("b")) }); err != nil {
		t.Fatal(err)
	}
	if !db.due() {
		t.Fatalf("a database that let go of %d bytes and holds %d is not due", db.freed.Load(), db.MemoryBytes())
	}
	c, copied := db.compact(true)
	if !copied || c.Entries != 0 || c.Buckets != 1 || c.Bytes != bucketDataSize || db.MemoryBytes() != bucketDataBytes {
		t.Fatalf("copied %v: %+v, the database holds %d", copied, c, db.MemoryBytes())
	}
}

// A copy that does not run, or does not finish, changes nothing: a database that
// is closed or no longer due is left alone, and the panic of a copy propagates,
// with the writer lock let go of and nothing published.
func TestCompactThatDoesNotFinishChangesNothing(t *testing.T) {
	t.Parallel()
	db := openMemoryDB(t)
	fill(t, db)
	loadEngineMetadata(t, db, 1000)
	if err := db.Update(func(tx *Tx) error {
		return tx.Bucket([]byte("snapshots")).DeleteBucket([]byte(fmt.Sprintf("%025d", 3)))
	}); err != nil {
		t.Fatal(err)
	}
	was, freed, root := dump(t, db), db.freed.Load(), db.root.Load()

	if _, copied := db.compact(true); copied {
		t.Fatal("a database that is not due was copied")
	}
	if db.root.Load() != root || db.freed.Load() != freed {
		t.Fatal("a copy that did not run changed the database")
	}

	// A bucket entry whose key is longer than what it holds cannot be copied.
	good := root.root
	broken := &bucketData{}
	broken.ro.Store(&Bucket{})
	root.root = &node{kv: []byte("ab"), klen: 5, bkt: broken}
	root.root.left = good
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the copy of a tree it cannot read did not panic")
			}
		}()
		db.compact(false)
	}()
	root.root = good
	if db.root.Load() != root || db.freed.Load() != freed {
		t.Fatal("a copy that panicked changed the database")
	}
	if now := dump(t, db); now != was {
		t.Fatal("a copy that panicked changed what the database holds")
	}
	// The writer lock is free, and a copy that works follows.
	if err := db.Update(func(tx *Tx) error { return tx.Bucket([]byte("v1")).Put([]byte("k"), []byte("v")) }); err != nil {
		t.Fatal(err)
	}
	if _, copied := db.compact(false); !copied {
		t.Fatal("the copy did not run")
	}

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	closed := db.root.Load()
	if _, copied := db.compact(false); copied || db.root.Load() != closed {
		t.Fatal("a closed database was copied")
	}
}

// heapInuse is the bytes of the spans the heap has in use after two collections,
// and the bytes of the objects in them.
func heapInuse() (inuse, alloc uint64) {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapInuse, m.HeapAlloc
}

// A database that a prune left with a tenth of its entries holds the spans of
// all of them, because the survivors are spread over them, and a copy makes it
// hold what the survivors need. A caller sees that in the heap the process has
// in use after a collection.
func TestCompactGivesBackTheSpansOfADatabaseThatLostMostOfItsEntries(t *testing.T) {
	// Not parallel: it reads the whole process's heap.
	const snapshots = 20000
	db := openMemoryDB(t)
	loadEngineMetadata(t, db, snapshots)
	readEngineMetadata(t, db, snapshots)
	full, _ := heapInuse()
	deleteEngineMetadata(t, db, snapshots, 10)
	// What the engine reads of the survivors leaves their handles.
	if err := db.View(func(tx *Tx) error {
		snaps, blobs := tx.Bucket([]byte("snapshots")), tx.Bucket([]byte("blobs"))
		for i := 0; i < snapshots; i += 10 {
			if snaps.Bucket([]byte(fmt.Sprintf("%025d", i))) == nil || blobs.Bucket([]byte(fmt.Sprintf("sha256:%064d", i))) == nil {
				return fmt.Errorf("snapshot %d is missing", i)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !db.due() {
		t.Fatalf("a database that lost nine tenths of its entries is not due")
	}
	beforeInuse, beforeAlloc := heapInuse()

	c, copied := db.compact(true)
	if !copied {
		t.Fatal("the copy did not run")
	}
	afterInuse, afterAlloc := heapInuse()
	runtime.KeepAlive(db)

	t.Logf("the database held %d MiB of spans with its %d snapshots; after the deletions its objects take %d MiB of %d MiB of spans; after the copy (%d MiB of objects, lock held %s) %d MiB of %d MiB",
		full>>20, snapshots, beforeAlloc>>20, beforeInuse>>20, c.Bytes>>20, c.Hold, afterAlloc>>20, afterInuse>>20)
	if beforeInuse < 3*beforeAlloc {
		t.Fatalf("the deletions left %d MiB of spans for %d MiB of objects: the test shows nothing", beforeInuse>>20, beforeAlloc>>20)
	}
	if afterInuse > beforeInuse/2 || afterInuse > 2*afterAlloc {
		t.Fatalf("after the copy the heap has %d MiB of spans in use for %d MiB of objects, from %d MiB for %d MiB before it",
			afterInuse>>20, afterAlloc>>20, beforeInuse>>20, beforeAlloc>>20)
	}
}

// What a write deletes after a copy is freed with the entry, whatever else
// survives: a megabyte value beside a surviving entry does not stay in the heap.
func TestAValueDeletedAfterACopyIsFreed(t *testing.T) {
	// Not parallel: it reads the whole process's heap.
	db := openMemoryDB(t)
	if err := db.Update(func(tx *Tx) error {
		b, err := tx.CreateBucket([]byte("b"))
		if err != nil {
			return err
		}
		if err := b.Put([]byte("a"), []byte("small")); err != nil {
			return err
		}
		return b.Put([]byte("b"), make([]byte, 1<<20))
	}); err != nil {
		t.Fatal(err)
	}
	if _, copied := db.compact(false); !copied {
		t.Fatal("the copy did not run")
	}
	held := int64(liveHeapBytes())
	if err := db.Update(func(tx *Tx) error { return tx.Bucket([]byte("b")).Delete([]byte("b")) }); err != nil {
		t.Fatal(err)
	}
	after := int64(liveHeapBytes())
	runtime.KeepAlive(db)
	if held-after < 1<<20-64<<10 {
		t.Fatalf("deleting a value of a megabyte after a copy freed %d bytes of the heap", held-after)
	}
}

// Copies run while readers read and a writer commits: every read transaction
// sees one consistent version, and none of them races with a copy. The writer
// keeps a bucket of keys with a count of them, and grows and shrinks it, so
// that the copies find different trees and the readers find a count that does not
// match the keys the moment a version is mixed up with another.
func TestCompactWhileReadersAndAWriterRun(t *testing.T) {
	t.Parallel()
	db := openMemoryDB(t)
	var stop atomic.Bool
	var wg sync.WaitGroup
	defer func() {
		stop.Store(true)
		wg.Wait()
	}()
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				err := db.View(func(tx *Tx) error {
					b := tx.Bucket([]byte("b"))
					if b == nil {
						return nil
					}
					n := 0
					if err := b.ForEach(func(k, v []byte) error {
						if k[0] == 'k' {
							n++
							if string(v) != string(k) {
								return fmt.Errorf("key %q holds %q", k, v)
							}
						}
						return nil
					}); err != nil {
						return err
					}
					want, err := strconv.Atoi(string(b.Get([]byte("count"))))
					if err != nil {
						return fmt.Errorf("the count is not a number: %w", err)
					}
					if want != n {
						return fmt.Errorf("the count says %d keys and the bucket holds %d", want, n)
					}
					return nil
				})
				if err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stop.Load() {
			db.compact(false)
			runtime.Gosched()
		}
	}()

	lo, hi := 0, 0
	for step := range 300 {
		if err := db.Update(func(tx *Tx) error {
			b, err := tx.CreateBucketIfNotExists([]byte("b"))
			if err != nil {
				return err
			}
			if step%3 == 2 && hi-lo >= 40 {
				for ; lo < hi-20; lo++ {
					if err := b.Delete([]byte(fmt.Sprintf("k%06d", lo))); err != nil {
						return err
					}
				}
			} else {
				for range 20 {
					k := []byte(fmt.Sprintf("k%06d", hi))
					if err := b.Put(k, k); err != nil {
						return err
					}
					hi++
				}
			}
			return b.Put([]byte("count"), []byte(strconv.Itoa(hi-lo)))
		}); err != nil {
			t.Fatal(err)
		}
	}
}
