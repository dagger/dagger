package dagql

import (
	"cmp"
	"encoding/json"
	"hash/maphash"
	"slices"
	"sync"
	"sync/atomic"

	persistdb "github.com/dagger/dagger/dagql/persistdb"
)

// A save writes only what differs from what the persistence database
// already holds. The database holds the cache as its last committed save
// wrote it, or as the open read it, and the cache keeps that as fingerprints
// (persistKept): one for each kind of row of each entry, term and class the
// database holds. A save takes, under the same read hold of egraphMu, the
// fingerprints of the rows it would write now, and writes the units whose
// fingerprints moved, deletes those the store no longer holds, and leaves
// the rest (snapshotPersistStateLocked, applyPersistStateSnapshot). It
// replaces the kept fingerprints only once its transaction commits, so a save
// that fails leaves them describing the database as it still is. After any
// successful save, the database holds exactly what a save of the whole store
// at that save's hold would have written.
//
// An entry's record is most of its row's bytes and most of what a save
// encodes, so a save doesn't encode it to see whether it moved. A record the
// cache holds encoded changes only by being written: under the entry's payload
// lock, which counts each write (recordLock), or by its frame changing, which
// counts too, or by the entry's own fields its envelope takes (recordInputs),
// which the save fingerprints. While the count and those fields are what they
// were when the record row was last written, the row is as the save would write
// it. A live value can change inside itself, so a save encodes it and compares
// its bytes.
//
// The fingerprints are seeded (Cache.persistSeed), per cache and per open, and
// never leave memory.

// recordLock is an entry's payload lock (sharedResult.payloadMu). It counts
// the writes to what the entry's saved record holds: each unlock for writing
// counts one, as does a frame stored or dropped (storeResultCall,
// dropResultCall), after the write. A save reads the count before what it saves
// of the record, so a write it misses moves the count past the one it keeps, and
// the next save writes the record.
type recordLock struct {
	sync.RWMutex
	writes atomic.Uint32
}

// Unlock counts a write to the entry's record and unlocks l for writing.
func (l *recordLock) Unlock() {
	l.writes.Add(1)
	l.RWMutex.Unlock()
}

// noteWrite counts a write to the entry's record made under another lock.
func (l *recordLock) noteWrite() {
	l.writes.Add(1)
}

// unlockUncounted unlocks l for writing without counting a write to the
// entry's record: for a write of a field the saved record doesn't hold, such
// as the entry's last use, which its results row holds and a save
// fingerprints every time.
func (l *recordLock) unlockUncounted() {
	l.RWMutex.Unlock()
}

// persistKept is what the persistence database holds of the cache: each
// entry, term and class it holds, sorted by number, with the fingerprints of
// their rows.
type persistKept struct {
	entries []keptEntry
	terms   []keptUnit
	classes []keptUnit
	// readTerms are the read terms (persistReadTermRead), by number, readPlans
	// the plans they read by, sorted by digest, and readSlots each base's use
	// of a plan, sorted by base and plan.
	readTerms []keptUnit
	readPlans []keptReadPlan
	readSlots []keptReadSlot
	// edges counts the ownership edges of the entries the save that made
	// this table read: the next save sizes its read by it. The database
	// doesn't hold it.
	edges int
}

// empty reports whether the database holds nothing of the cache.
func (k *persistKept) empty() bool {
	return len(k.entries) == 0 && len(k.terms) == 0 && len(k.classes) == 0
}

// keptEntry is what the database holds of one entry: a fingerprint of its
// results row, of its record row with its snapshot links, and of each other
// kind of its rows. recordWrites and recordInputs are the entry's count of
// writes to its record and the fingerprint of its fields the record takes,
// as they were when its record row was last written or read.
type keptEntry struct {
	id           sharedResultID
	row          uint64
	record       uint64
	recordInputs uint64
	deps         uint64
	classes      uint64
	observed     uint64
	edge         uint64
	recordWrites uint32
}

// keptUnit is what the database holds of a term or a class: its number and
// the fingerprint of its rows.
type keptUnit struct {
	id uint64
	fp uint64
}

// rowsPrint fingerprints a set of rows of one kind: their count, and the sum
// of each row's seeded hash. A row's position, where it has one, is one of
// its columns, so the sum fingerprints an ordered list as well as a set, and
// rows can be added in any order.
type rowsPrint struct {
	n   uint64
	sum uint64
}

func (p *rowsPrint) add(h uint64) {
	p.n++
	p.sum += h
}

func (p rowsPrint) value(seed maphash.Seed) uint64 {
	return maphash.Comparable(seed, [2]uint64{p.n, p.sum})
}

// rowPrint is a hash of one row: of its columns, as a comparable value.
func rowPrint[T comparable](seed maphash.Seed, row T) uint64 {
	return maphash.Comparable(seed, row)
}

// keptResultRow is the columns of an entry's results row, all but its
// record's.
type keptResultRow struct {
	OutputEffectIDs string
	ExpiresAtUnix   int64
	Replacements    int64

	CloudHoldingNumber        int64
	CloudHoldingStored        bool
	CloudHoldingExpiresAtUnix int64
	CreatedAtUnixNano         int64
	LastUsedAtUnixNano        int64
	RecordType                string
	Description               string

	Value    string
	Postings string
	RunState int64
	RunTerm  int64
}

// resultRowPrint fingerprints an entry's results row.
func resultRowPrint(seed maphash.Seed, row persistdb.MirrorResult) uint64 {
	return rowPrint(seed, keptResultRow{
		OutputEffectIDs: row.OutputEffectIDs,
		ExpiresAtUnix:   row.ExpiresAtUnix,
		Replacements:    row.Replacements,

		CloudHoldingNumber:        row.CloudHoldingNumber,
		CloudHoldingStored:        row.CloudHoldingStored,
		CloudHoldingExpiresAtUnix: row.CloudHoldingExpiresAtUnix,
		CreatedAtUnixNano:         row.CreatedAtUnixNano,
		LastUsedAtUnixNano:        row.LastUsedAtUnixNano,
		RecordType:                row.RecordType,
		Description:               row.Description,

		Value:    row.Value,
		Postings: row.Postings,
		RunState: row.RunState,
		RunTerm:  row.RunTerm,
	})
}

// recordBytesPrint fingerprints an entry's record row: its call frame and
// its self payload.
func recordBytesPrint(seed maphash.Seed, callFrameJSON string, selfPayload []byte) uint64 {
	return maphash.Comparable(seed, [2]uint64{maphash.String(seed, callFrameJSON), maphash.Bytes(seed, selfPayload)})
}

// recordPrint fingerprints an entry's record row, from recordBytesPrint, with
// its snapshot links, which the record's encoding names.
func recordPrint(seed maphash.Seed, recordBytes uint64, links rowsPrint) uint64 {
	return maphash.Comparable(seed, [2]uint64{recordBytes, links.value(seed)})
}

// keptRecordInputs is what of an entry's own fields its record's envelope
// takes besides those its payload lock counts (persistResultEnvelope).
type keptRecordInputs struct {
	PersistDeclined bool
	BoundSession    SessionResourceHandle
	HasRun          bool
	Run             RunName
	RunOfImage      bool
	Offers          uint64
}

// recordInputsPrint fingerprints keptRecordInputs. Offers are rare, and
// fingerprinted by their JSON when there are any.
func recordInputsPrint(seed maphash.Seed, persistDeclined bool, boundSession SessionResourceHandle, run *RunName, runOfImage bool, offers []PersistedPartOffer) (uint64, error) {
	in := keptRecordInputs{PersistDeclined: persistDeclined, BoundSession: boundSession, RunOfImage: runOfImage}
	if run != nil {
		in.HasRun, in.Run = true, *run
	}
	if len(offers) > 0 {
		raw, err := json.Marshal(offers)
		if err != nil {
			return 0, err
		}
		in.Offers = maphash.Bytes(seed, raw)
	}
	return rowPrint(seed, in), nil
}

// keptTermRow is a term's row, all but its term digest, which the save
// derives from the rest (calcEgraphTermDigest).
type keptTermRow struct {
	SelfDigest      string
	OutputEqClassID int64
	CanDiffer       bool
}

// termPrint fingerprints a term's rows: its row and its inputs.
func termPrint(seed maphash.Seed, row keptTermRow, inputs rowsPrint) uint64 {
	return maphash.Comparable(seed, [2]uint64{rowPrint(seed, row), inputs.value(seed)})
}

// persistKeptCursor walks a sorted kept list beside the save's own walk in
// number order, telling for each number whether the database holds it, and
// collecting the numbers it holds that the walk passed by: those the store
// no longer holds.
type persistKeptCursor[T any] struct {
	list []T
	id   func(T) uint64
	next int
	gone []int64
}

// at returns the kept unit numbered id, if the database holds one, after
// collecting every kept number below id as gone. Calls come in increasing id
// order.
func (k *persistKeptCursor[T]) at(id uint64) (T, bool) {
	for k.next < len(k.list) && k.id(k.list[k.next]) < id {
		k.gone = append(k.gone, int64(k.id(k.list[k.next])))
		k.next++
	}
	if k.next < len(k.list) && k.id(k.list[k.next]) == id {
		unit := k.list[k.next]
		k.next++
		return unit, true
	}
	var zero T
	return zero, false
}

// finish collects every kept number the walk didn't reach as gone, and
// returns all the gone numbers.
func (k *persistKeptCursor[T]) finish() []int64 {
	for ; k.next < len(k.list); k.next++ {
		k.gone = append(k.gone, int64(k.id(k.list[k.next])))
	}
	return k.gone
}

// keptFromImportedRows is what the database holds, as an open read it: the
// fingerprints of every entry's, term's and class's rows as they are there,
// and of the fields each entry's saved envelope carries, with each entry's
// count of record writes as the import installed it. Whatever the restore
// changed or dropped is kept as it was read, so the next save compares it
// and writes it again if it differs: a record whose count moved since its
// install is encoded and its bytes compared. resultRows are sorted by entry
// number (listMirrorResults); the other rows may come in any order.
func keptFromImportedRows(
	seed maphash.Seed,
	resultRows []importedResultRow,
	eqClassRows []persistdb.MirrorEqClass,
	eqClassDigestRows []persistdb.MirrorEqClassDigest,
	termRows []persistdb.MirrorTerm,
	termInputRows []persistdb.MirrorTermInput,
	resultOutputEqClassRows []persistdb.MirrorResultOutputEqClass,
	persistedEdgeRows []persistdb.MirrorPersistedEdge,
	resultObservedRows []persistdb.MirrorResultObserved,
	resultDepRows []persistdb.MirrorResultDep,
	resultSnapshotRows []persistdb.MirrorResultSnapshotLink,
	readPlanRows []persistdb.MirrorReadPlan,
	readSlotRows []persistdb.MirrorReadPlanSlot,
	readTermRows []persistdb.MirrorReadTerm,
	readTermInputRows []persistdb.MirrorReadTermInput,
	readPlans map[string]*ReadPlan,
) persistKept {
	var kept persistKept
	kept.entries = make([]keptEntry, len(resultRows))
	type entryPrints struct {
		deps, classes, observed, edge, links rowsPrint
	}
	prints := make([]entryPrints, len(resultRows))
	// at returns the prints of the entry numbered id, or nil when resultRows
	// has none. A large store has several rows for each entry, so it searches
	// the numbers alone, not kept.entries, whose every comparison would copy a
	// whole entry, and first tries the entry it found last: the rows of one
	// entry mostly come together.
	ids := make([]int64, len(resultRows))
	last := -1
	at := func(id int64) *entryPrints {
		if last >= 0 && ids[last] == id {
			return &prints[last]
		}
		i, found := slices.BinarySearch(ids, id)
		if !found {
			return nil
		}
		last = i
		return &prints[i]
	}
	for i := range resultRows {
		ids[i] = resultRows[i].ID
		kept.entries[i].id = sharedResultID(resultRows[i].ID)
	}
	for _, row := range resultDepRows {
		if p := at(row.ParentResultID); p != nil {
			p.deps.add(rowPrint(seed, row))
		}
	}
	for _, row := range resultOutputEqClassRows {
		if p := at(row.ResultID); p != nil {
			p.classes.add(rowPrint(seed, row))
		}
	}
	for _, row := range resultObservedRows {
		if p := at(row.ResultID); p != nil {
			p.observed.add(rowPrint(seed, string(row.Record)))
		}
	}
	for _, row := range persistedEdgeRows {
		if p := at(row.ResultID); p != nil {
			p.edge.add(rowPrint(seed, row))
		}
	}
	for _, row := range resultSnapshotRows {
		if p := at(row.ResultID); p != nil {
			p.links.add(rowPrint(seed, row))
		}
	}
	for i := range resultRows {
		e, p := &kept.entries[i], &prints[i]
		e.row = resultRowPrint(seed, resultRows[i].MirrorResult)
		e.record = recordPrint(seed, resultRows[i].recordBytes, p.links)
		e.recordInputs = resultRows[i].recordInputs
		e.recordWrites = resultRows[i].recordWrites
		e.deps = p.deps.value(seed)
		e.classes = p.classes.value(seed)
		e.observed = p.observed.value(seed)
		e.edge = p.edge.value(seed)
	}

	kept.terms = keptTermsFromImportedRows(seed, termRows, termInputRows)
	kept.classes = keptClassesFromImportedRows(seed, eqClassRows, eqClassDigestRows)
	keptReadsFromImportedRows(seed, &kept, readPlanRows, readPlans, readSlotRows, readTermRows, readTermInputRows)
	return kept
}

// keptTermsFromImportedRows is the fingerprint of each term's row and inputs as
// the database holds them, sorted by number.
func keptTermsFromImportedRows(seed maphash.Seed, termRows []persistdb.MirrorTerm, termInputRows []persistdb.MirrorTermInput) []keptUnit {
	terms := make([]keptUnit, len(termRows))
	termInputs := make([]rowsPrint, len(termRows))
	for i, row := range termRows {
		terms[i].id = uint64(row.ID)
	}
	slices.SortFunc(terms, func(a, b keptUnit) int { return cmp.Compare(a.id, b.id) })
	termAt := func(id int64) int {
		i, found := slices.BinarySearchFunc(terms, uint64(id), func(u keptUnit, id uint64) int { return cmp.Compare(u.id, id) })
		if !found {
			return -1
		}
		return i
	}
	for _, row := range termInputRows {
		if i := termAt(row.TermID); i >= 0 {
			termInputs[i].add(rowPrint(seed, row))
		}
	}
	for _, row := range termRows {
		i := termAt(row.ID)
		terms[i].fp = termPrint(seed, keptTermRow{SelfDigest: row.SelfDigest, OutputEqClassID: row.OutputEqClassID, CanDiffer: row.CanDiffer}, termInputs[i])
	}
	return terms
}

// keptClassesFromImportedRows is the fingerprint of each class's digests as
// the database holds them, sorted by number.
func keptClassesFromImportedRows(seed maphash.Seed, eqClassRows []persistdb.MirrorEqClass, eqClassDigestRows []persistdb.MirrorEqClassDigest) []keptUnit {
	classes := make([]keptUnit, len(eqClassRows))
	classDigests := make([]rowsPrint, len(eqClassRows))
	for i, row := range eqClassRows {
		classes[i].id = uint64(row.ID)
	}
	slices.SortFunc(classes, func(a, b keptUnit) int { return cmp.Compare(a.id, b.id) })
	for _, row := range eqClassDigestRows {
		i, found := slices.BinarySearchFunc(classes, uint64(row.EqClassID), func(u keptUnit, id uint64) int { return cmp.Compare(u.id, id) })
		if found {
			classDigests[i].add(rowPrint(seed, row))
		}
	}
	for i := range classes {
		classes[i].fp = classDigests[i].value(seed)
	}
	return classes
}
