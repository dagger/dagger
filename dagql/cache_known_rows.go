package dagql

import (
	"slices"
	"sync"
)

// KnownRows are the entries of an engine cache whose records one recipient,
// the Cloud over one service connection, holds: an export carried them in
// full and the recipient said it merged that export, or a merge of the
// recipient's own records landed on them. An export sends a known row that
// hasn't changed since as a held row, with no record, so that a record the
// closures of many exports share travels once: with nothing below it in a
// records-only export, and with its links to the rows below it and its parts
// in an export that selects parts. Whether a held row holds is the
// recipient's merge's to decide: it commits nothing unless every held row's
// recipe has a live value there, with every part the export puts on the
// row. KnownRows only chooses what to leave out.
//
// A known row that the recipient last got from this cache over an unrun step,
// which is the row itself or any below it, doesn't end an export's walk: that
// step may have run since, with no revision of the row moving, and the
// recipient learns that from the rows below (holdTransferClosure). The row
// being bound doesn't settle it: a step below can run after the row has, as a
// service's command does when something first starts the service.
type KnownRows struct {
	mu   sync.Mutex
	rows map[uint64]RowRevision
	// overUnrun are the rows of rows that the recipient last got over an
	// unrun step.
	overUnrun map[uint64]struct{}
}

// RowRevision is an entry's revisions as an export captured it: its
// replacement count, and the revisions of its transfer state and of its
// dependencies. A known row is held only while its entry still has them.
type RowRevision struct {
	Replacements uint64
	Transfer     uint64
	Dependencies uint64
}

// ExportedRows are the rows one export carried: in full, by number, with the
// revisions it captured, and as held rows, by number. OverUnrun are those of
// either that it carried over an unrun step.
type ExportedRows struct {
	Full      map[uint64]RowRevision
	Held      []uint64
	OverUnrun map[uint64]bool
}

func NewKnownRows() *KnownRows {
	return &KnownRows{rows: map[uint64]RowRevision{}, overUnrun: map[uint64]struct{}{}}
}

// Merged records that the recipient merged the export that carried rows: its
// full rows are known, at the revisions it captured. Its held rows were known
// already, and stay at theirs. Each row of either is known as over an unrun
// step where the export carried it so.
func (k *KnownRows) Merged(rows ExportedRows) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for number, rev := range rows.Full {
		k.rows[number] = rev
		k.noteOverUnrunLocked(number, rows.OverUnrun[number])
	}
	for _, number := range rows.Held {
		if _, ok := k.rows[number]; ok {
			k.noteOverUnrunLocked(number, rows.OverUnrun[number])
		}
	}
}

func (k *KnownRows) noteOverUnrunLocked(number uint64, overUnrun bool) {
	if overUnrun {
		k.overUnrun[number] = struct{}{}
	} else {
		delete(k.overUnrun, number)
	}
}

func (k *KnownRows) forgetLocked(number uint64) {
	delete(k.rows, number)
	delete(k.overUnrun, number)
}

// Received records that this cache merged a bundle of the recipient's. A row
// becomes known where the reply shows that the recipient holds its record and
// has heard of every run below it: the bundle carried the record, the reply
// gives it as of this cache's value (MergedValue.Other), and every dependency
// is shown so too. A held row of the bundle shows nothing by itself: that the
// recipient holds an entry says nothing of the runs it has heard of below it.
// It counts where this cache knows the entry and last sent it over no unrun
// step.
// reply.Values come dependencies first.
func (k *KnownRows) Received(reply MergeReply) {
	k.mu.Lock()
	defer k.mu.Unlock()
	shown := make(map[uint64]bool, len(reply.Values))
	for _, value := range reply.Values {
		if value.Held {
			rev, known := k.rows[value.Number]
			_, overUnrun := k.overUnrun[value.Number]
			shown[value.Number] = known && rev == value.Revision && !overUnrun
			continue
		}
		if value.Name.Unbound || value.Other || slices.ContainsFunc(value.Deps, func(dep uint64) bool { return !shown[dep] }) {
			continue
		}
		shown[value.Number] = true
		k.rows[value.Number] = value.Revision
	}
}

// NotMerged records that the recipient didn't merge the export that carried
// rows: its held rows are forgotten, so that another export of the same roots
// carries them in full. Its full rows were never marked.
func (k *KnownRows) NotMerged(rows ExportedRows) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, number := range rows.Held {
		k.forgetLocked(number)
	}
}

// Stale records that the recipient refused the export that carried rows
// because the held rows stale named no longer hold there: those of its held
// rows are forgotten, so that another export carries them in full, and the
// others stay known, since the recipient still holds them. Its full rows
// were never marked.
func (k *KnownRows) Stale(rows ExportedRows, stale []uint64) {
	named := make(map[uint64]bool, len(stale))
	for _, number := range stale {
		named[number] = true
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, number := range rows.Held {
		if named[number] {
			k.forgetLocked(number)
		}
	}
}

// knowsLocked reports whether the recipient merged res as it stands: an
// export it merged carried res in full, and res's revisions haven't moved
// since. A nil KnownRows knows nothing. Requires egraphMu.
func (k *KnownRows) knowsLocked(res *sharedResult) bool {
	knows, _ := k.lookup(uint64(res.id), RowRevision{Replacements: res.replacements, Transfer: res.transferRevision, Dependencies: res.dependencyOwnershipRevision})
	return knows
}

// lookup reports whether the recipient merged entry number at rev: an export
// it merged carried the entry in full with those revisions. sentOverUnrun
// reports, of such a row, that the recipient last got it over an unrun step. It
// reads both at once: another export's answer can forget the row between two
// reads. A nil KnownRows knows nothing.
func (k *KnownRows) lookup(number uint64, rev RowRevision) (knows, sentOverUnrun bool) {
	if k == nil {
		return false, false
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if known, ok := k.rows[number]; !ok || known != rev {
		return false, false
	}
	_, sentOverUnrun = k.overUnrun[number]
	return true, sentOverUnrun
}

// Len is the number of known rows.
func (k *KnownRows) Len() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.rows)
}
