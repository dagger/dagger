package persistdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// MetaKeySaveSeq is the number of the last save a blob-backed cache made of the
// store. Every save counts, whether it wrote the save log or not, so that a
// reader that holds the store as of one save finds out that a save it has not
// read left no log: the log names each save it holds (SaveLogSave), and a
// number without one is a save that wrote none. A store that was never saved
// by such a cache has none.
const MetaKeySaveSeq = "save_seq"

// The kinds of unit the save log names.
const (
	// SaveLogSave is a save, by its number in the row's seq. Each save that
	// writes the log writes one, so that a reader finds the saves in a
	// range of numbers whole, and none missing, even when a save wrote or
	// deleted no unit: a number with none is a save that wrote no log.
	SaveLogSave = iota
	// SaveLogResult is an entry, by its number in id.
	SaveLogResult
	// SaveLogTerm is a term, by its number in id.
	SaveLogTerm
	// SaveLogClass is an equivalence class, by its number in id.
	SaveLogClass
	// SaveLogReadTerm is a read term, by its number in id.
	SaveLogReadTerm
	// SaveLogReadPlan is a read plan, by its digest in key.
	SaveLogReadPlan
	// SaveLogReadSlot is a base's use of a read plan, by SaveLogSlotKey in
	// key.
	SaveLogReadSlot
)

// SaveLogSlotKey is the key of a read slot's row in the save log.
func SaveLogSlotKey(base, plan string) string { return base + "\n" + plan }

// SplitSaveLogSlotKey is SaveLogSlotKey's inverse.
func SplitSaveLogSlotKey(key string) (base, plan string, ok bool) {
	return strings.Cut(key, "\n")
}

// SaveLogRow is one unit one save wrote or deleted.
type SaveLogRow struct {
	Seq  int64
	Kind int
	ID   int64
	Key  string
	// Gone is whether the save deleted the unit. A unit it wrote may be new
	// or changed.
	Gone bool
}

const (
	insertSaveLog    = `INSERT OR REPLACE INTO save_log (seq, kind, id, key, gone) VALUES (?, ?, ?, ?, ?)`
	deleteSaveLog    = `DELETE FROM save_log`
	listSaveLogSince = `SELECT seq, kind, id, key, gone FROM save_log WHERE seq > ? ORDER BY seq, kind, id, key`
)

// SaveLogWriter inserts the rows of one save's log, on the save's
// transaction.
type SaveLogWriter struct {
	stmt *sql.Stmt
}

// NewSaveLogWriter prepares the inserts of a save's log. q must be a
// transaction's (WithTx).
func (q *Queries) NewSaveLogWriter(ctx context.Context) (*SaveLogWriter, error) {
	if q.tx == nil {
		return nil, errors.New("save log writer: not in a transaction")
	}
	stmt, err := q.tx.PrepareContext(ctx, insertSaveLog)
	if err != nil {
		return nil, fmt.Errorf("prepare the save log's insert: %w", err)
	}
	return &SaveLogWriter{stmt: stmt}, nil
}

// Add inserts a row.
func (w *SaveLogWriter) Add(ctx context.Context, row SaveLogRow) error {
	gone := 0
	if row.Gone {
		gone = 1
	}
	_, err := w.stmt.ExecContext(ctx, row.Seq, row.Kind, row.ID, row.Key, gone)
	return err
}

// Close releases the writer's statement.
func (w *SaveLogWriter) Close() error { return w.stmt.Close() }

// ClearSaveLog deletes every row of the log.
func (q *Queries) ClearSaveLog(ctx context.Context) error {
	_, err := q.exec(ctx, nil, deleteSaveLog)
	return err
}

// SaveLogRows returns the rows of the saves after seq, in the order of their
// saves.
func (q *Queries) SaveLogRows(ctx context.Context, seq int64) ([]SaveLogRow, error) {
	rows, err := q.db.QueryContext(ctx, listSaveLogSince, seq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SaveLogRow
	for rows.Next() {
		var r SaveLogRow
		var gone int
		if err := rows.Scan(&r.Seq, &r.Kind, &r.ID, &r.Key, &gone); err != nil {
			return nil, err
		}
		r.Gone = gone != 0
		out = append(out, r)
	}
	return out, rows.Err()
}
