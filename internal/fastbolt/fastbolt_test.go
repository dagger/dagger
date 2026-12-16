package bbolt

import (
	stderrors "errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"go.etcd.io/bbolt/errors"
)

func dump(t *testing.T, db *DB) string {
	t.Helper()
	var out string
	if err := db.View(func(tx *Tx) error {
		out = dumpTx(tx)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// dumpTx is what tx sees of the database, bucket by bucket and in key order.
func dumpTx(tx *Tx) string {
	var sb strings.Builder
	var rec func(b *Bucket, indent string)
	rec = func(b *Bucket, indent string) {
		fmt.Fprintf(&sb, "%sseq=%d\n", indent, b.Sequence())
		_ = b.ForEach(func(k, v []byte) error {
			if v == nil {
				fmt.Fprintf(&sb, "%s%q/\n", indent, k)
				rec(b.Bucket(k), indent+"  ")
				return nil
			}
			fmt.Fprintf(&sb, "%s%q=%q\n", indent, k, v)
			return nil
		})
	}
	rec(&tx.root, "")
	return sb.String()
}

func fill(t *testing.T, db *DB) {
	t.Helper()
	if err := db.Update(func(tx *Tx) error {
		v1, err := tx.CreateBucket([]byte("v1"))
		if err != nil {
			return err
		}
		for i := 0; i < 50; i++ {
			s, err := v1.CreateBucket([]byte(fmt.Sprintf("snap-%03d", i)))
			if err != nil {
				return err
			}
			if err := s.Put([]byte("parent"), []byte(fmt.Sprintf("snap-%03d", i-1))); err != nil {
				return err
			}
			if err := s.Put([]byte("empty"), []byte{}); err != nil {
				return err
			}
			if _, err := s.NextSequence(); err != nil {
				return err
			}
		}
		return v1.SetSequence(77)
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCloseAndReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "meta.db")
	db, err := Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	fill(t, db)
	want := dump(t, db)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.View(func(*Tx) error { return nil }); !stderrors.Is(err, errors.ErrDatabaseNotOpen) {
		t.Fatalf("view after close: %v", err)
	}

	db, err = Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := dump(t, db); got != want {
		t.Fatalf("reopened database differs:\n%s\nwant:\n%s", got, want)
	}
	// An empty value stays non-nil, as in bbolt.
	if err := db.View(func(tx *Tx) error {
		if v := tx.Bucket([]byte("v1")).Bucket([]byte("snap-001")).Get([]byte("empty")); v == nil {
			t.Error("empty value read back as nil")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Writes after a reopen persist too.
	if err := db.Update(func(tx *Tx) error {
		return tx.Bucket([]byte("v1")).DeleteBucket([]byte("snap-010"))
	}); err != nil {
		t.Fatal(err)
	}
	want = dump(t, db)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := dump(t, db); got != want {
		t.Fatalf("second reopen differs:\n%s\nwant:\n%s", got, want)
	}
}

func TestOpenRefusesUncleanFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "meta.db")
	db, err := Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	fill(t, db)
	// The process "dies": the database is never closed.
	if _, err := Open(path, 0o600, nil); !stderrors.Is(err, ErrUncleanShutdown) {
		t.Fatalf("open of a never-closed new database: %v", err)
	}

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path, 0o600, nil); err != nil {
		t.Fatal(err)
	}
	// Opened from a clean file, then never closed.
	if _, err := Open(path, 0o600, nil); !stderrors.Is(err, ErrUncleanShutdown) {
		t.Fatalf("open of a never-closed reopened database: %v", err)
	}
}

// TestCloseOnAFullDisk saves a database larger than its filesystem holds.
// The save fails and leaves no partial file behind, and the file on disk
// still marks the database in use, so the next Open refuses it rather than
// reading part of a save. It needs a small filesystem of its own:
// test-split's testFastbolt, part of its testPackages check, mounts one and
// names it in FASTBOLT_SMALL_FS.
func TestCloseOnAFullDisk(t *testing.T) {
	dir := os.Getenv("FASTBOLT_SMALL_FS")
	if dir == "" {
		t.Skip("FASTBOLT_SMALL_FS names no small filesystem to fill")
	}
	path := filepath.Join(dir, "meta.db")
	t.Cleanup(func() {
		os.Remove(path)
		os.Remove(path + ".tmp")
	})
	db, err := Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	value := make([]byte, 64<<10)
	if err := db.Update(func(tx *Tx) error {
		b, err := tx.CreateBucketIfNotExists([]byte("big"))
		if err != nil {
			return err
		}
		for i := range 64 {
			if err := b.Put([]byte(fmt.Sprint(i)), value); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err == nil {
		t.Fatal("close saved a database larger than its filesystem")
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("a failed save left its temporary file: %v", err)
	}
	if _, err := Open(path, 0o600, nil); !stderrors.Is(err, ErrUncleanShutdown) {
		t.Fatalf("open after a failed save: %v", err)
	}
}

func TestOpenRefusesDamagedFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "meta.db")
	db, err := Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	fill(t, db)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		data []byte
		want error
	}{
		"flipped byte": {append(append([]byte(nil), good[:40]...), append([]byte{good[40] ^ 1}, good[41:]...)...), errors.ErrChecksum},
		"truncated":    {good[:len(good)/2], errors.ErrChecksum},
		"a bbolt file": {append([]byte{0, 0, 0, 0, 0, 0, 0, 0, 0xed, 0xda, 0x0c, 0xed}, make([]byte, 4096)...), errors.ErrInvalid},
		"short":        {[]byte("dg"), errors.ErrInvalid},
	} {
		p := filepath.Join(dir, strings.ReplaceAll(name, " ", "-"))
		if err := os.WriteFile(p, tc.data, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(p, 0o600, nil); !stderrors.Is(err, tc.want) {
			t.Errorf("%s: got %v, want %v", name, err, tc.want)
		}
	}
	// A missing or empty file starts an empty database.
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(dir, "missing"), empty} {
		db, err := Open(p, 0o600, nil)
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		if got := dump(t, db); got != "seq=0\n" {
			t.Fatalf("%s: not empty: %q", p, got)
		}
		db.Close()
	}
}

// A reader that began before Close keeps its view, and Close waits for the
// writer, whose commit is in the file.
func TestCloseWithTransactions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "meta.db")
	db, err := Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	fill(t, db)
	ro, err := db.Begin(false)
	if err != nil {
		t.Fatal(err)
	}
	wtx, err := db.Begin(true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wtx.CreateBucket([]byte("late")); err != nil {
		t.Fatal(err)
	}
	closed := make(chan error)
	go func() { closed <- db.Close() }()
	if err := wtx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	if ro.Bucket([]byte("late")) != nil || ro.Bucket([]byte("v1")) == nil {
		t.Fatal("reader's view changed")
	}
	ro.Rollback()
	db, err = Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.View(func(tx *Tx) error {
		if tx.Bucket([]byte("late")) == nil {
			t.Error("the writer's commit is missing from the file")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// A write transaction may hold several handles to one bucket, opened before
// or after writes through the others, deep in a scan or not: each must see
// every write, and a handle to a deleted bucket must not bring it back.
func TestHandlesToOneBucket(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "meta.db"), 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	fill(t, db)
	if err := db.Update(func(tx *Tx) error {
		v1 := tx.Bucket([]byte("v1"))
		var early []*Bucket
		for i := 0; i < 50; i++ {
			early = append(early, v1.Bucket([]byte(fmt.Sprintf("snap-%03d", i))))
		}
		for i, h := range early {
			name := []byte(fmt.Sprintf("snap-%03d", i))
			// Through a second root path, so even v1's handle differs.
			late := tx.Bucket([]byte("v1")).Bucket(name)
			if err := h.Put([]byte("n"), []byte(fmt.Sprint(i))); err != nil {
				return err
			}
			if got := string(late.Get([]byte("n"))); got != fmt.Sprint(i) {
				t.Errorf("%s: a later handle read %q", name, got)
			}
			if err := late.Put([]byte("m"), []byte(fmt.Sprint(i))); err != nil {
				return err
			}
			if got := string(h.Get([]byte("m"))); got != fmt.Sprint(i) {
				t.Errorf("%s: an earlier handle read %q", name, got)
			}
			if _, err := h.NextSequence(); err != nil {
				return err
			}
			if _, err := late.NextSequence(); err != nil {
				return err
			}
		}
		gone := early[20]
		if err := tx.Bucket([]byte("v1")).DeleteBucket([]byte("snap-020")); err != nil {
			return err
		}
		if err := gone.Put([]byte("ghost"), []byte("x")); err != nil {
			return err
		}
		if v1.Bucket([]byte("snap-020")) != nil {
			t.Error("deleted bucket came back")
		}
		fresh, err := v1.CreateBucket([]byte("snap-021-fresh"))
		if err != nil {
			return err
		}
		if err := fresh.Put([]byte("k"), []byte("v")); err != nil {
			return err
		}
		if _, err := v1.CreateBucket([]byte("snap-020")); err != nil {
			return err
		}
		// The old handle stays detached from the new bucket of its name.
		if err := gone.Put([]byte("ghost2"), []byte("x")); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.View(func(tx *Tx) error {
		v1 := tx.Bucket([]byte("v1"))
		for i := 0; i < 50; i++ {
			b := v1.Bucket([]byte(fmt.Sprintf("snap-%03d", i)))
			n, m, seq := string(b.Get([]byte("n"))), string(b.Get([]byte("m"))), b.Sequence()
			if i == 20 {
				if n != "" || m != "" || b.Get([]byte("ghost")) != nil || b.Get([]byte("ghost2")) != nil || seq != 0 {
					t.Errorf("recreated bucket has old contents: n=%q m=%q seq=%d", n, m, seq)
				}
				continue
			}
			if n != fmt.Sprint(i) || m != fmt.Sprint(i) || seq != 3 {
				t.Errorf("snap-%03d: n=%q m=%q seq=%d", i, n, m, seq)
			}
		}
		if got := string(v1.Bucket([]byte("snap-021-fresh")).Get([]byte("k"))); got != "v" {
			t.Errorf("new bucket: %q", got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// Readers share one handle per bucket version; it refuses writes, and a write
// that commits gives later readers a new version's handle, not the old one.
func TestReadHandles(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "meta.db"), 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	fill(t, db)
	var first *Bucket
	for i := 0; i < 2; i++ {
		if err := db.View(func(tx *Tx) error {
			b := tx.Bucket([]byte("v1")).Bucket([]byte("snap-003"))
			if first == nil {
				first = b
			} else if b != first {
				t.Error("two readers of one version got different handles")
			}
			if b.Writable() {
				t.Error("read handle is writable")
			}
			if err := b.Put([]byte("x"), []byte("y")); !stderrors.Is(err, errors.ErrTxNotWritable) {
				t.Errorf("put through a read handle: %v", err)
			}
			if _, err := b.CreateBucket([]byte("x")); !stderrors.Is(err, errors.ErrTxNotWritable) {
				t.Errorf("create through a read handle: %v", err)
			}
			n := 0
			return b.ForEach(func(k, v []byte) error { n++; return nil })
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Update(func(tx *Tx) error {
		return tx.Bucket([]byte("v1")).Bucket([]byte("snap-003")).Put([]byte("x"), []byte("y"))
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.View(func(tx *Tx) error {
		b := tx.Bucket([]byte("v1")).Bucket([]byte("snap-003"))
		if b == first {
			t.Error("a reader after a commit got the old version's handle")
		}
		if string(b.Get([]byte("x"))) != "y" {
			t.Error("committed write missing")
		}
		if first.Get([]byte("x")) != nil {
			t.Error("the old version's handle sees the new write")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// walkedBytes is what a bucket version and everything under it hold, found by
// walking it: what the version's own count is checked against.
func walkedBytes(d *bucketData) int64 {
	total := bucketDataBytes
	_ = walk(d.root, func(n *node) error {
		total += nodeBytes + heapBytes(len(n.kv))
		if n.bkt != nil {
			total += walkedBytes(n.bkt)
		}
		return nil
	})
	return total
}

// wrongBytes returns a description of the first bucket version under d, d
// included, whose count is not what its walk finds, or "" if each is right.
func wrongBytes(d *bucketData, path string) string {
	if walked := walkedBytes(d); walked != d.bytes {
		return fmt.Sprintf("%q counts %d bytes, but holds %d", path, d.bytes, walked)
	}
	var wrong string
	_ = walk(d.root, func(n *node) error {
		if n.bkt != nil {
			if wrong = wrongBytes(n.bkt, path+"/"+string(n.key())); wrong != "" {
				return errors.ErrInvalid
			}
		}
		return nil
	})
	return wrong
}

// treeBytes is what MemoryBytes says, found by walking the committed version.
func treeBytes(db *DB) int64 { return walkedBytes(db.root.Load()) }

func openMemoryDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "meta.db"), 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// heapBytes follows the allocator's size classes: sizes below sixteen bytes are
// packed to a word, sizes up to 32 KiB take the smallest class that holds them,
// and larger ones take whole 8 KiB pages.
func TestHeapBytesFollowsTheAllocatorsSizeClasses(t *testing.T) {
	for n, want := range map[int]int64{
		-1: 0, 0: 0, 1: 8, 8: 8, 9: 16, 15: 16, 16: 16, 17: 24, 24: 24, 25: 32, 33: 48, 49: 64, 65: 80,
		129: 144, 257: 288, 1025: 1152, 4097: 4864, 8193: 9472, 32768: 32768, 32769: 40960, 40960: 40960, 40961: 49152,
	} {
		if got := heapBytes(n); got != want {
			t.Errorf("heapBytes(%d) = %d, want %d", n, got, want)
		}
	}
	// Each class holds the sizes after the one below it, so the count never
	// falls as a size grows.
	last := int64(0)
	for n := 1; n <= 70000; n++ {
		got := heapBytes(n)
		if got < int64(n) || got < last {
			t.Fatalf("heapBytes(%d) = %d, after %d", n, got, last)
		}
		last = got
	}
}

func TestMemoryBytesFollowsWrites(t *testing.T) {
	db := openMemoryDB(t)
	check := func(step string, want int64) {
		t.Helper()
		if got := db.MemoryBytes(); got != want {
			t.Fatalf("%s: MemoryBytes %d, want %d", step, got, want)
		}
		if walked := treeBytes(db); walked != db.MemoryBytes() {
			t.Fatalf("%s: counted %d, but the tree holds %d", step, db.MemoryBytes(), walked)
		}
		if wrong := wrongBytes(db.root.Load(), ""); wrong != "" {
			t.Fatalf("%s: %s", step, wrong)
		}
	}
	check("empty", bucketDataBytes)

	key, value := []byte("key"), []byte("0123456789")
	if err := db.Update(func(tx *Tx) error {
		b, err := tx.CreateBucket([]byte("bucket"))
		if err != nil {
			return err
		}
		return b.Put(key, value)
	}); err != nil {
		t.Fatal(err)
	}
	// The root, the bucket's entry and its version, and one value. Each key, and
	// each key with its value, is one allocation, which takes the size of the
	// class that holds it: the name of eight bytes is a word, and the thirteen
	// bytes of the key and the value are sixteen.
	check("one bucket with one value", bucketDataBytes+
		nodeBytes+8+bucketDataBytes+
		nodeBytes+16)

	// A longer value in place of the old one changes only the bytes: the
	// seventeen bytes of the key and the new value take the class of 24.
	before := db.MemoryBytes()
	if err := db.Update(func(tx *Tx) error {
		return tx.Bucket([]byte("bucket")).Put(key, append(value, "more"...))
	}); err != nil {
		t.Fatal(err)
	}
	check("a value replaced by a longer one", before+24-16)

	// A rolled back write changes nothing.
	tx, err := db.Begin(true)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 50 {
		if err := tx.Bucket([]byte("bucket")).Put([]byte(fmt.Sprintf("extra-%02d", i)), make([]byte, 100)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	check("after a rollback", before+24-16)

	// A deleted bucket takes everything under it.
	if err := db.Update(func(tx *Tx) error {
		return tx.DeleteBucket([]byte("bucket"))
	}); err != nil {
		t.Fatal(err)
	}
	check("bucket deleted", bucketDataBytes)
}

// A handle to a bucket that has been deleted writes nowhere, and counts
// nothing.
func TestMemoryBytesIgnoresWritesToADeletedBucket(t *testing.T) {
	db := openMemoryDB(t)
	if err := db.Update(func(tx *Tx) error {
		parent, err := tx.CreateBucket([]byte("parent"))
		if err != nil {
			return err
		}
		child, err := parent.CreateBucket([]byte("child"))
		if err != nil {
			return err
		}
		if err := parent.DeleteBucket([]byte("child")); err != nil {
			return err
		}
		if err := child.Put([]byte("lost"), make([]byte, 1000)); err != nil {
			return err
		}
		_, err = child.CreateBucket([]byte("lost-too"))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got, walked := db.MemoryBytes(), treeBytes(db); got != walked {
		t.Fatalf("counted %d, but the tree holds %d", got, walked)
	}
}

// A database loaded from its file counts what it loaded, and counts the writes
// that follow it.
func TestMemoryBytesAfterReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "meta.db")
	db, err := Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	fill(t, db)
	before := db.MemoryBytes()
	if before != treeBytes(db) {
		t.Fatalf("counted %d, but the tree holds %d", before, treeBytes(db))
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := db.MemoryBytes(); got != before {
		t.Fatalf("reopened with %d bytes, closed with %d", got, before)
	}
	if err := db.Update(func(tx *Tx) error {
		return tx.Bucket([]byte("v1")).DeleteBucket([]byte("snap-010"))
	}); err != nil {
		t.Fatal(err)
	}
	if got, walked := db.MemoryBytes(), treeBytes(db); got != walked || got >= before {
		t.Fatalf("counted %d after a delete, the tree holds %d, and it held %d", got, walked, before)
	}
}

func TestTotalMemoryBytesSumsTheOpenDatabases(t *testing.T) {
	base := TotalMemoryBytes()
	first := openMemoryDB(t)
	fill(t, first)
	second, err := Open(filepath.Join(t.TempDir(), "other.db"), 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Update(func(tx *Tx) error {
		b, err := tx.CreateBucket([]byte("b"))
		if err != nil {
			return err
		}
		return b.Put([]byte("k"), make([]byte, 5000))
	}); err != nil {
		t.Fatal(err)
	}
	if got, want := TotalMemoryBytes()-base, first.MemoryBytes()+second.MemoryBytes(); got != want {
		t.Fatalf("total grew by %d, the two databases hold %d", got, want)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	if got, want := TotalMemoryBytes()-base, first.MemoryBytes(); got != want {
		t.Fatalf("after one closed, the total grew by %d, the open one holds %d", got, want)
	}
}

// Random writes in nested buckets, with replacements, deletions of values and
// of buckets, writes through handles to buckets deleted meanwhile, and rolled
// back transactions, leave the count equal to what the committed tree holds.
func TestMemoryBytesMatchesTheTreeThroughRandomWrites(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 8))
	db := openMemoryDB(t)
	names := []string{"a", "b", "c"}
	for step := range 400 {
		tx, err := db.Begin(true)
		if err != nil {
			t.Fatal(err)
		}
		for range 1 + rng.IntN(8) {
			b := &tx.root
			var path []string
			for range rng.IntN(3) {
				path = append(path, names[rng.IntN(len(names))])
				if b, err = b.CreateBucketIfNotExists([]byte(path[len(path)-1])); err != nil {
					t.Fatal(err)
				}
			}
			key := []byte(fmt.Sprintf("k%d", rng.IntN(6)))
			value := make([]byte, rng.IntN(300))
			op := rng.IntN(6)
			before := walkedBytes(tx.root.data)
			counted := tx.root.data.bytes
			desc := fmt.Sprintf("step %d: op %d at /%s, key %s, %d bytes (held %d before, tree %d before; key held %v)",
				step, op, strings.Join(path, "/"), key, len(value), counted, before, b.Get(key) != nil)
			switch op {
			case 5:
				// Delete the topmost bucket of the handle's path, and write
				// through the handle: it is under a bucket that is gone.
				if len(path) < 2 {
					break
				}
				if err := tx.root.DeleteBucket([]byte(path[0])); err != nil {
					t.Fatal(err)
				}
				_ = b.Put(key, value)
				_, _ = b.CreateBucketIfNotExists([]byte("y"))
			case 0, 1:
				if err := b.Put(key, value); err != nil {
					t.Fatal(err)
				}
			case 2:
				if err := b.Delete(key); err != nil {
					t.Fatal(err)
				}
			case 3:
				if err := b.DeleteBucket([]byte(names[rng.IntN(len(names))])); err != nil && !stderrors.Is(err, errors.ErrBucketNotFound) {
					t.Fatal(err)
				}
			default:
				name := []byte(names[rng.IntN(len(names))])
				child, err := b.CreateBucketIfNotExists(name)
				if err != nil {
					t.Fatal(err)
				}
				if err := b.DeleteBucket(name); err != nil {
					t.Fatal(err)
				}
				_ = child.Put(key, value)
				_, _ = child.CreateBucketIfNotExists([]byte("x"))
			}
			// Inside the transaction, each bucket version it holds counts what
			// its tree holds now.
			if wrong := wrongBytes(tx.root.data, ""); wrong != "" {
				// An open write transaction would keep the database from closing.
				_ = tx.Rollback()
				t.Fatalf("%s: %s", desc, wrong)
			}
		}
		if rng.IntN(5) == 0 {
			err = tx.Rollback()
		} else {
			err = tx.Commit()
		}
		if err != nil {
			t.Fatal(err)
		}
		if wrong := wrongBytes(db.root.Load(), ""); wrong != "" {
			t.Fatalf("step %d: %s", step, wrong)
		}
		if got, walked := db.MemoryBytes(), treeBytes(db); got != walked {
			t.Fatalf("step %d: counted %d, but the tree holds %d", step, got, walked)
		}
		// A copy of the database changes none of what it holds, and the writes
		// that follow it are counted as they were before it.
		if rng.IntN(6) == 0 {
			was := dump(t, db)
			db.compact(false)
			if now := dump(t, db); now != was {
				t.Fatalf("step %d: the copy changed what the database holds:\n%s\nbecame\n%s", step, was, now)
			}
		}
	}
}

// liveHeapBytes is the heap the program holds after two collections.
func liveHeapBytes() uint64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// loadEngineMetadata writes the metadata of snapshots snapshots into db, in
// transactions of a thousand: each snapshot is a bucket of small values with a
// bucket of labels, and each blob a bucket of three values under a digest's name.
func loadEngineMetadata(t *testing.T, db *DB, snapshots int) {
	t.Helper()
	for from := 0; from < snapshots; from += 1000 {
		if err := db.Update(func(tx *Tx) error {
			snaps, err := tx.CreateBucketIfNotExists([]byte("snapshots"))
			if err != nil {
				return err
			}
			blobs, err := tx.CreateBucketIfNotExists([]byte("blobs"))
			if err != nil {
				return err
			}
			for i := from; i < from+1000; i++ {
				id := fmt.Sprintf("%025d", i)
				snap, err := snaps.CreateBucket([]byte(id))
				if err != nil {
					return err
				}
				for _, kv := range [][2]string{
					{"id", id}, {"parent", fmt.Sprintf("%025d", i-1)}, {"kind", "\x03"},
					{"size", "\x00\x00\x00\x00\x00\x01\x02\x03"}, {"inodes", "\x00\x00\x00\x00\x00\x00\x00\x9a"},
				} {
					if err := snap.Put([]byte(kv[0]), []byte(kv[1])); err != nil {
						return err
					}
				}
				labels, err := snap.CreateBucket([]byte("labels"))
				if err != nil {
					return err
				}
				for _, kv := range [][2]string{
					{"containerd.io/gc.ref.content.0", "sha256:" + strings.Repeat("a", 64)},
					{"containerd.io/snapshot/dagger.owner", id},
				} {
					if err := labels.Put([]byte(kv[0]), []byte(kv[1])); err != nil {
						return err
					}
				}
				blob, err := blobs.CreateBucket([]byte(fmt.Sprintf("sha256:%064d", i)))
				if err != nil {
					return err
				}
				for _, kv := range [][2]string{
					{"size", "\x00\x00\x00\x00\x00\x10\x00\x00"},
					{"createdat", "2026-12-09T08:00:00.123456789Z"},
					{"updatedat", "2026-12-09T08:00:00.123456789Z"},
				} {
					if err := blob.Put([]byte(kv[0]), []byte(kv[1])); err != nil {
						return err
					}
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// readEngineMetadata reads every bucket loadEngineMetadata made, as the engine's
// reads do. A read transaction leaves a handle on each bucket version it opens,
// which the bucket keeps as long as the version lives.
func readEngineMetadata(t *testing.T, db *DB, snapshots int) {
	t.Helper()
	if err := db.View(func(tx *Tx) error {
		snaps, blobs := tx.Bucket([]byte("snapshots")), tx.Bucket([]byte("blobs"))
		for i := range snapshots {
			snap := snaps.Bucket([]byte(fmt.Sprintf("%025d", i)))
			if snap == nil || snap.Get([]byte("id")) == nil || snap.Bucket([]byte("labels")) == nil {
				return fmt.Errorf("snapshot %d is missing", i)
			}
			if blobs.Bucket([]byte(fmt.Sprintf("sha256:%064d", i))) == nil {
				return fmt.Errorf("blob %d is missing", i)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// A database with the layout of the engine's metadata counts about the heap it
// takes. Each snapshot is a bucket of small values with a bucket of labels, and
// each blob a bucket of three values under a digest's name; the counted bytes
// are compared with the heap a collection finds live. The count is meant to sit
// within a band of the heap, not to equal it.
func TestMemoryBytesTracksTheHeapOfTheEnginesMetadata(t *testing.T) {
	// Not parallel: it reads the whole process's heap.
	const snapshots = 20000
	db, err := Open(filepath.Join(t.TempDir(), "meta.db"), 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	base := liveHeapBytes()

	loadEngineMetadata(t, db, snapshots)
	// The heap is measured after a read of every bucket, which leaves the
	// handles the engine's reads leave.
	readEngineMetadata(t, db, snapshots)
	heap := liveHeapBytes() - base
	counted := db.MemoryBytes()
	runtime.KeepAlive(db)
	ratio := float64(counted) / float64(heap)
	t.Logf("%d snapshots: counted %d bytes, the heap holds %d, ratio %.2f (%d bytes a snapshot counted, %d held)",
		snapshots, counted, heap, ratio, counted/snapshots, heap/snapshots)
	if ratio < 0.9 || ratio > 1.15 {
		t.Fatalf("counted bytes are %.2f of the live heap, outside the band 0.9 to 1.15", ratio)
	}
}
