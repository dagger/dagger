package bbolt

import (
	"encoding/binary"
	stderrors "errors"
	"fmt"
	"hash/crc32"
	"os"
)

// A database opened with Options.Journal keeps a journal beside its file,
// path + ".journal", from Open to Close: every write transaction that
// commits appends what it changed, as one record, with one write and no
// sync. The file itself is still only written whole, at Close.
//
// A process that dies leaves the file marked in use, holding the database
// as of the journal's start, and the journal holding every transaction
// committed since: a write the process completed is in the journal as the
// next process reads it, synced or not, as long as the operating system
// itself has not restarted. So the next Open, given the same token, applies
// the journal to the file's contents and has the database as the dead
// process left it, where without a journal it refuses the file.
//
// The token is the caller's name for what makes that true, the identity of
// the machine's boot say. A journal started under another token is not
// applied: after a restart of the machine nothing says which unsynced writes
// reached the disk.
//
// The journal is:
//
//	magic (8 bytes) | file CRC (4) | file length (8) | token | CRC-32C of the header (4)
//	then records:  length (4) | CRC-32C of the payload (4) | payload
//
// with the token as a uvarint length and its bytes. The header names the
// file the journal continues, by the checksum and the length the file was
// written with, so a journal is never applied to another file's contents. A
// payload is a transaction's operations in order, each naming its bucket by
// the path of names from the root.
//
// Only a journal that is sound is applied: one whose header matches, and
// whose every record is whole and verified. The one exception is the end of
// the journal, where a process that died while appending leaves a record
// cut short: the record's transaction never returned from Commit, and the
// journal ends before it. Anything else, a record with a wrong checksum or
// an operation that does not apply, and Open refuses the file as one never
// closed.
//
// The journal starts again, over a file rewritten whole and still marked in
// use, once it has grown past twice the file's length (and journalMinRestart):
// that bounds what a later Open reads, and the journal's size, by the
// database's own.

var journalMagic = [8]byte{'d', 'g', 'm', 'e', 'm', 'j', 'l', 1}

// journalMinRestart is the length below which a journal never starts again.
var journalMinRestart = int64(16 << 20)

const (
	opPut byte = iota + 1
	opDelete
	opCreateBucket
	opDeleteBucket
	opSetSequence
)

var errJournal = stderrors.New("journal cannot be applied")

type journal struct {
	path  string
	token string
	f     *os.File
	// size is the length of the records appended, and restartAt the size
	// past which the journal starts again.
	size, restartAt int64
	buf             []byte
}

func journalPath(dbPath string) string { return dbPath + ".journal" }

func journalHeader(base baseFile, token string) []byte {
	h := append([]byte(nil), journalMagic[:]...)
	h = binary.LittleEndian.AppendUint32(h, base.crc)
	h = binary.LittleEndian.AppendUint64(h, uint64(base.size))
	h = binary.AppendUvarint(h, uint64(len(token)))
	h = append(h, token...)
	return binary.LittleEndian.AppendUint32(h, crc32.Checksum(h, castagnoli))
}

// createJournal starts the journal of the database at dbPath afresh, over
// the file base names.
func createJournal(dbPath string, base baseFile, token string) (*journal, error) {
	path := journalPath(dbPath)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	if _, err := f.Write(journalHeader(base, token)); err != nil {
		f.Close()
		return nil, err
	}
	return &journal{path: path, token: token, f: f, restartAt: max(journalMinRestart, 2*base.size)}, nil
}

// append writes one transaction's operations as a record, with one write.
func (j *journal) append(ops []byte) error {
	j.buf = binary.LittleEndian.AppendUint32(j.buf[:0], uint32(len(ops)))
	j.buf = binary.LittleEndian.AppendUint32(j.buf, crc32.Checksum(ops, castagnoli))
	j.buf = append(j.buf, ops...)
	n, err := j.f.Write(j.buf)
	j.size += int64(n)
	return err
}

func (j *journal) remove() {
	if j == nil {
		return
	}
	j.f.Close()
	os.Remove(j.path)
}

// readJournal returns the records of the journal of the database at dbPath,
// if it continues the file base names under token and is sound.
func readJournal(dbPath string, base baseFile, token string) ([][]byte, error) {
	data, err := os.ReadFile(journalPath(dbPath))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errJournal, err)
	}
	header := journalHeader(base, token)
	if len(data) < len(header) || string(data[:len(header)]) != string(header) {
		return nil, fmt.Errorf("%w: it does not continue this file under this token", errJournal)
	}
	data = data[len(header):]
	var records [][]byte
	for len(data) > 0 {
		if len(data) < 8 {
			break // cut short while it was appended
		}
		n := int(binary.LittleEndian.Uint32(data))
		sum := binary.LittleEndian.Uint32(data[4:])
		if len(data)-8 < n {
			break // cut short while it was appended
		}
		payload := data[8 : 8+n]
		if crc32.Checksum(payload, castagnoli) != sum {
			return nil, fmt.Errorf("%w: record %d fails its checksum", errJournal, len(records))
		}
		records = append(records, payload)
		data = data[8+n:]
	}
	return records, nil
}

// replayJournal applies the journal's transactions to the database, which
// holds its file's contents. It changes the database only if every one
// applies.
func (db *DB) replayJournal(base baseFile, token string) error {
	records, err := readJournal(db.path, base, token)
	if err != nil {
		return err
	}
	before, ids := db.root.Load(), db.ids
	for i, record := range records {
		if err := db.replay(record); err != nil {
			db.root.Store(before)
			db.ids = ids
			return fmt.Errorf("%w: record %d: %w", errJournal, i, err)
		}
	}
	return nil
}

// replay applies one record's operations in a transaction of their own.
func (db *DB) replay(record []byte) (rerr error) {
	tx, err := db.Begin(true)
	if err != nil {
		return err
	}
	defer func() {
		if rerr != nil {
			_ = tx.Rollback()
		}
	}()
	d := decoder{b: record}
	for len(d.b) > 0 && d.err == nil {
		op := d.b[0]
		d.b = d.b[1:]
		b := &tx.root
		for depth := d.uvarint(); depth > 0 && d.err == nil; depth-- {
			if b = b.Bucket(d.bytes()); b == nil {
				return stderrors.New("an operation names a bucket that is not there")
			}
		}
		if d.err != nil {
			break
		}
		var err error
		switch op {
		case opPut:
			key := d.bytes()
			value := d.bytes()
			if d.err == nil {
				err = b.Put(key, value)
			}
		case opDelete:
			if key := d.bytes(); d.err == nil {
				err = b.Delete(key)
			}
		case opCreateBucket:
			if key := d.bytes(); d.err == nil {
				_, err = b.CreateBucket(key)
			}
		case opDeleteBucket:
			if key := d.bytes(); d.err == nil {
				err = b.DeleteBucket(key)
			}
		case opSetSequence:
			if seq := d.uvarint(); d.err == nil {
				err = b.SetSequence(seq)
			}
		default:
			return fmt.Errorf("unknown operation %d", op)
		}
		if err != nil {
			return err
		}
	}
	if d.err != nil {
		return d.err
	}
	return tx.Commit()
}

// log notes an operation the write transaction made on b, for its journal
// record. An operation on a bucket the transaction has since deleted, or
// under one, changes nothing the transaction commits, and is not noted.
func (b *Bucket) log(op byte, key, value []byte, seq uint64) {
	tx := b.tx
	if tx.db.journal == nil {
		return
	}
	depth := 0
	for a := b; a.parent != nil; a = a.parent {
		a.cur()
		if a.detached {
			return
		}
		depth++
	}
	ops := tx.ops
	ops = append(ops, op)
	ops = binary.AppendUvarint(ops, uint64(depth))
	// The path is written root first: reserve its room, then fill it from
	// the bucket up.
	var room [8][]byte
	names := room[:0]
	if depth > len(room) {
		names = make([][]byte, depth)
	}
	names = names[:depth]
	for a, i := b, depth-1; a.parent != nil; a, i = a.parent, i-1 {
		names[i] = a.name
	}
	for _, name := range names {
		ops = binary.AppendUvarint(ops, uint64(len(name)))
		ops = append(ops, name...)
	}
	switch op {
	case opSetSequence:
		ops = binary.AppendUvarint(ops, seq)
	default:
		ops = binary.AppendUvarint(ops, uint64(len(key)))
		ops = append(ops, key...)
		if op == opPut {
			ops = binary.AppendUvarint(ops, uint64(len(value)))
			ops = append(ops, value...)
		}
	}
	tx.ops = ops
}

// journalCommit appends the committing transaction's record. An error
// leaves the transaction uncommitted. It then starts the journal again if
// it has grown enough: a failure there only leaves the database without a
// journal, to be refused by the next Open if this process never closes it.
func (tx *Tx) journalCommit() error {
	db := tx.db
	j := db.journal
	if j == nil || len(tx.ops) == 0 {
		return nil
	}
	if err := j.append(tx.ops); err != nil {
		return fmt.Errorf("append to the journal: %w", err)
	}
	if j.size >= j.restartAt {
		tx.restartJournal()
	}
	return nil
}

// restartJournal is best effort: the append already committed the write.
func (tx *Tx) restartJournal() {
	db := tx.db
	j := db.journal
	base, err := writeFile(db.path, db.mode, stateInUse, tx.root.data)
	if err != nil {
		// The file and the journal are as they were: try again once the
		// journal has grown as much again.
		j.restartAt = 2 * j.size
		return
	}
	j.f.Close()
	if db.journal, err = createJournal(db.path, base, j.token); err != nil {
		db.journal = nil
		os.Remove(j.path)
	}
}
