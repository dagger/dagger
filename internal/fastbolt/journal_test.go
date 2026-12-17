package bbolt

import (
	stderrors "errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// journalWork runs transactions of every kind a journal records, and some it
// must not: a rollback, and writes to a bucket its transaction deleted.
func journalWork(t *testing.T, db *DB, round int) {
	t.Helper()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	name := func(s string) []byte { return []byte(fmt.Sprintf("%s-%d", s, round)) }
	check(db.Update(func(tx *Tx) error {
		top, err := tx.CreateBucketIfNotExists([]byte("v1"))
		if err != nil {
			return err
		}
		ns, err := top.CreateBucketIfNotExists(name("ns"))
		if err != nil {
			return err
		}
		leases, err := ns.CreateBucket([]byte("leases"))
		if err != nil {
			return err
		}
		for i := range 5 {
			if err := leases.Put([]byte(fmt.Sprintf("lease-%d", i)), []byte(fmt.Sprintf("resource-%d-%d", round, i))); err != nil {
				return err
			}
		}
		if _, err := leases.NextSequence(); err != nil {
			return err
		}
		if err := ns.SetSequence(uint64(100 + round)); err != nil {
			return err
		}
		return tx.root.Put(name("at-the-root"), []byte("value"))
	}))
	check(db.Update(func(tx *Tx) error {
		ns := tx.Bucket([]byte("v1")).Bucket(name("ns"))
		leases := ns.Bucket([]byte("leases"))
		if err := leases.Delete([]byte("lease-1")); err != nil {
			return err
		}
		if err := leases.Put([]byte("lease-2"), nil); err != nil {
			return err
		}
		// A bucket deleted and made again under the same name: the old
		// handle, and one under it, write nowhere.
		gone, err := ns.CreateBucket([]byte("gone"))
		if err != nil {
			return err
		}
		under, err := gone.CreateBucket([]byte("under"))
		if err != nil {
			return err
		}
		if err := ns.DeleteBucket([]byte("gone")); err != nil {
			return err
		}
		again, err := ns.CreateBucket([]byte("gone"))
		if err != nil {
			return err
		}
		if err := gone.Put([]byte("lost"), []byte("x")); err != nil {
			return err
		}
		if err := under.Put([]byte("lost"), []byte("x")); err != nil {
			return err
		}
		return again.Put([]byte("kept"), []byte("y"))
	}))
	if err := db.Update(func(tx *Tx) error {
		if err := tx.Bucket([]byte("v1")).Put([]byte("rolled-back"), []byte("x")); err != nil {
			return err
		}
		return stderrors.New("roll back")
	}); err == nil {
		t.Fatal("the transaction was not rolled back")
	}
	if round%2 == 1 {
		check(db.Update(func(tx *Tx) error {
			return tx.Bucket([]byte("v1")).DeleteBucket([]byte(fmt.Sprintf("ns-%d", round-1)))
		}))
	}
}

// die leaves the database as a process that died leaves it: never closed.
func die(db *DB) {
	if db.journal != nil {
		db.journal.f.Close()
	}
}

func reopen(t *testing.T, path, token string) *DB {
	t.Helper()
	db, err := Open(path, 0o600, &Options{Journal: token})
	if err != nil {
		t.Fatal(err)
	}
	return db
}

// A database that keeps a journal is, after its process died, the database
// that process left: the next Open applies the journal. The journal goes
// when the database is closed.
func TestJournalRestoresADatabaseNeverClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	db := reopen(t, path, "boot-1")
	for round := range 4 {
		journalWork(t, db, round)
	}
	want := dump(t, db)
	die(db)

	// Twice: the first Open after a death leaves a file and a journal a
	// second death is restored from too.
	for i := range 2 {
		db = reopen(t, path, "boot-1")
		if got := dump(t, db); got != want {
			t.Fatalf("after the journal was applied:\n%s\nwant:\n%s", got, want)
		}
		journalWork(t, db, 4+2*i)
		journalWork(t, db, 5+2*i)
		want = dump(t, db)
		die(db)
	}

	db = reopen(t, path, "boot-1")
	if got := dump(t, db); got != want {
		t.Fatalf("after the journal was applied:\n%s\nwant:\n%s", got, want)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(journalPath(path)); !os.IsNotExist(err) {
		t.Fatalf("a closed database left its journal: %v", err)
	}
	// A clean file opens without a journal, as it always did.
	db, err := Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := dump(t, db); got != want {
		t.Fatalf("after a clean close:\n%s\nwant:\n%s", got, want)
	}
}

// A journal is applied only when it is sound and was kept under the same
// token. Anything else, and the file is one its last process never closed,
// which Open refuses as it does without a journal.
func TestJournalNotTrustedIsRefused(t *testing.T) {
	died := func(t *testing.T) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "db")
		db := reopen(t, path, "boot-1")
		for round := range 3 {
			journalWork(t, db, round)
		}
		die(db)
		return path
	}
	refused := func(t *testing.T, path, token string) {
		t.Helper()
		var opts *Options
		if token != "" {
			opts = &Options{Journal: token}
		}
		if _, err := Open(path, 0o600, opts); !stderrors.Is(err, ErrUncleanShutdown) {
			t.Fatalf("Open = %v, want ErrUncleanShutdown", err)
		}
	}
	t.Run("another token", func(t *testing.T) { refused(t, died(t), "boot-2") })
	t.Run("no journal asked for", func(t *testing.T) { refused(t, died(t), "") })
	t.Run("no journal", func(t *testing.T) {
		path := died(t)
		if err := os.Remove(journalPath(path)); err != nil {
			t.Fatal(err)
		}
		refused(t, path, "boot-1")
	})
	t.Run("a record changed", func(t *testing.T) {
		path := died(t)
		data, err := os.ReadFile(journalPath(path))
		if err != nil {
			t.Fatal(err)
		}
		// Inside the first record's payload.
		data[len(journalHeader(baseFile{}, "boot-1"))+8+3] ^= 0xff
		if err := os.WriteFile(journalPath(path), data, 0o600); err != nil {
			t.Fatal(err)
		}
		refused(t, path, "boot-1")
	})
	t.Run("another file's journal", func(t *testing.T) {
		path, other := died(t), filepath.Join(t.TempDir(), "other")
		db := reopen(t, other, "boot-1")
		journalWork(t, db, 0)
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		db = reopen(t, other, "boot-1")
		journalWork(t, db, 1)
		die(db)
		data, err := os.ReadFile(journalPath(other))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(journalPath(path), data, 0o600); err != nil {
			t.Fatal(err)
		}
		refused(t, path, "boot-1")
	})
}

// A process that dies while it appends a record leaves the record cut
// short: its transaction never committed, and the journal ends before it.
func TestJournalCutShortAtItsEnd(t *testing.T) {
	size := func(path string) int64 {
		t.Helper()
		st, err := os.Stat(journalPath(path))
		if err != nil {
			t.Fatal(err)
		}
		return st.Size()
	}
	// The last record is cut by one byte, inside its payload, and inside
	// its length and checksum.
	for _, cut := range []func(before, after int64) int64{
		func(_, after int64) int64 { return after - 1 },
		func(before, _ int64) int64 { return before + 9 },
		func(before, _ int64) int64 { return before + 3 },
	} {
		path := filepath.Join(t.TempDir(), "db")
		db := reopen(t, path, "boot-1")
		journalWork(t, db, 0)
		want := dump(t, db)
		before := size(path)
		if err := db.Update(func(tx *Tx) error {
			return tx.Bucket([]byte("v1")).Put([]byte("last"), []byte("a value long enough to cut"))
		}); err != nil {
			t.Fatal(err)
		}
		die(db)
		after := size(path)
		at := cut(before, after)
		if err := os.Truncate(journalPath(path), at); err != nil {
			t.Fatal(err)
		}
		db = reopen(t, path, "boot-1")
		if got := dump(t, db); got != want {
			t.Fatalf("journal cut at %d of %d:\n%s\nwant:\n%s", at, after, got, want)
		}
		die(db)
	}
}

// The journal starts again over a rewritten file once it has outgrown the
// file, so it stays within a small multiple of the database's size however
// long the process runs.
func TestJournalStartsAgainWhenItOutgrowsTheFile(t *testing.T) {
	old := journalMinRestart
	journalMinRestart = 1 << 10
	t.Cleanup(func() { journalMinRestart = old })

	path := filepath.Join(t.TempDir(), "db")
	db := reopen(t, path, "boot-1")
	var largest int64
	for round := range 200 {
		journalWork(t, db, round)
		st, err := os.Stat(journalPath(path))
		if err != nil {
			t.Fatal(err)
		}
		largest = max(largest, st.Size())
	}
	file, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if limit := 2*file.Size() + 4<<10; largest > limit {
		t.Fatalf("the journal grew to %d bytes over a file of %d", largest, file.Size())
	}
	want := dump(t, db)
	die(db)
	db = reopen(t, path, "boot-1")
	if got := dump(t, db); got != want {
		t.Fatalf("after the journal was applied:\n%s\nwant:\n%s", got, want)
	}
}

// BenchmarkJournalUpdate measures a write transaction shaped like one of
// containerd's, a few small writes several buckets down, with and without a
// journal, and what the journal writes for it.
func BenchmarkJournalUpdate(b *testing.B) {
	for _, bench := range []struct {
		name, token string
	}{{"no journal", ""}, {"journal", "boot-1"}} {
		b.Run(bench.name, func(b *testing.B) {
			old := journalMinRestart
			journalMinRestart = 1 << 62
			defer func() { journalMinRestart = old }()
			path := filepath.Join(b.TempDir(), "db")
			db, err := Open(path, 0o600, &Options{Journal: bench.token})
			if err != nil {
				b.Fatal(err)
			}
			defer db.Close()
			value := make([]byte, 200)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := db.Update(func(tx *Tx) error {
					bkt, err := tx.CreateBucketIfNotExists([]byte("v1"))
					for _, name := range []string{"dagger", "snapshots", "overlayfs"} {
						if err != nil {
							return err
						}
						bkt, err = bkt.CreateBucketIfNotExists([]byte(name))
					}
					if err != nil {
						return err
					}
					key := []byte(fmt.Sprintf("snapshot-%09d", i%100000))
					if err := bkt.Put(key, value); err != nil {
						return err
					}
					if err := bkt.Put(append(key, "-labels"...), value[:40]); err != nil {
						return err
					}
					_, err = bkt.NextSequence()
					return err
				}); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
			if db.journal != nil {
				b.ReportMetric(float64(db.journal.size)/float64(b.N), "journal-B/op")
			}
		})
	}
}
