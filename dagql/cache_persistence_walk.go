package dagql

import (
	"cmp"
	"fmt"
	"hash/maphash"
	"maps"
	"slices"
	"time"

	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/dagql/egraph"
	persistdb "github.com/dagger/dagger/dagql/persistdb"
)

// A save reads the store holding egraphMu for reading in pieces, letting it
// go between them (readInPiecesFor), so that a writer that comes during the
// read waits for one piece and not the whole store, and so does every reader
// queued behind that writer. While a save reads, the writers of what it saves
// note the entries, terms and classes they change (persistNotes). After its
// walk of the whole store, the save reads again what was noted, in pieces
// too, until what is left fits in one piece; then, in one last hold, it reads
// again what was noted since and nothing else. A unit nobody noted since the
// save read it is as it was then, so what the save has read is the store as
// it was in that last hold. Which entries it keeps, the closure of the stored
// roots, it then works out on its own copy with no lock held (assemble).
//
// What changes under egraphMu held for reading is not noted, and a save reads
// it as a save under one hold did, at some moment of its read: an entry's
// record, whose write count is its mark (recordLock), and its last use, which
// its results row carries and every save compares.

// persistPieceHold is how long a save holds egraphMu for reading in one
// piece of its read. A writer waits for at most one piece behind a save.
// When writers always wait, as they do at a fill's peak, each piece costs the
// save one writer's hold: the save then reads for about this long between two
// of them, and its read takes about 1 + h/persistPieceHold times its reading
// time, h the writers' mean hold.
const persistPieceHold = 10 * time.Millisecond

// persistCatchUpRounds bounds the rounds in which a save reads again in
// pieces what writers noted during its read, before its last hold.
const persistCatchUpRounds = 3

// persistNotes are the entries, terms, read terms and classes whose saved rows
// a write changed while a save read the store, for the save to read again.
// Writers note under egraphMu held for writing, and a save takes the notes
// under it held for reading, which no writer can hold meanwhile
// (takePersistNotesLocked). Guarded by egraphMu.
type persistNotes struct {
	// reading is set while a save reads the store.
	reading   bool
	entries   []sharedResultID
	terms     []egraphTermID
	classes   []eqClassID
	readTerms []readTermID
}

// testPersistNotesAlways, set in tests, has writers note what they change at
// every write, not only while a save reads: each save then checks that every
// unit it finds changed since the save before was noted (checkPersistNotes).
var testPersistNotesAlways bool

func (n *persistNotes) taking() bool {
	return n.reading || testPersistNotesAlways
}

func (n *persistNotes) count() int {
	return len(n.entries) + len(n.terms) + len(n.classes) + len(n.readTerms)
}

// take returns the notes made so far, and starts afresh.
func (n *persistNotes) take() persistNotes {
	taken := persistNotes{entries: n.entries, terms: n.terms, classes: n.classes, readTerms: n.readTerms}
	n.entries, n.terms, n.classes, n.readTerms = nil, nil, nil, nil
	return taken
}

func (n *persistNotes) add(o persistNotes) {
	n.entries = append(n.entries, o.entries...)
	n.terms = append(n.terms, o.terms...)
	n.classes = append(n.classes, o.classes...)
	n.readTerms = append(n.readTerms, o.readTerms...)
}

// noteSavedEntryLocked notes that a write changed what a save writes of the
// entry numbered id, or that the entry came or went. Requires egraphMu for
// writing.
func (c *Cache) noteSavedEntryLocked(id sharedResultID) {
	if id == 0 || !c.persistNotes.taking() {
		return
	}
	// A write that changes an entry in several places in a row, as one that
	// posts it under each of its digests does, notes it once.
	if n := len(c.persistNotes.entries); n > 0 && c.persistNotes.entries[n-1] == id {
		return
	}
	c.persistNotes.entries = append(c.persistNotes.entries, id)
}

// takePersistNotesLocked returns the notes made so far, and starts afresh. The
// e-graph notes what changed of its terms and classes, and which entries went
// from one class to another. Requires egraphMu for reading, which no writer can
// hold meanwhile, and that only one save takes notes.
func (c *Cache) takePersistNotesLocked() persistNotes {
	taken, changed := c.persistNotes.take(), c.graph.TakeChanges()
	for _, id := range changed.Entries {
		taken.entries = append(taken.entries, sharedResultID(id))
	}
	taken.terms = append(taken.terms, changed.Terms...)
	taken.classes = append(taken.classes, changed.Classes...)
	return taken
}

// beginSaveReadLocked and endSaveReadLocked are around a save's read of the
// store: writers note what they change of it, and no class or term number that
// is freed meanwhile names another one.
func (c *Cache) beginSaveReadLocked() {
	c.persistNotes.reading = true
	c.graph.BeginSave()
}

func (c *Cache) endSaveReadLocked() {
	c.persistNotes.reading = false
	c.graph.EndSave(testPersistNotesAlways)
}

// savingLocked reports whether a save is reading the store: no class or term
// number that is freed meanwhile is taken again, so that a number a save has read names
// one of them, or none, for the whole read. Requires egraphMu.
func (c *Cache) savingLocked() bool {
	return c.persistNotes.reading
}

// persistRead is what a save has read of the store: each entry, term and
// class as it last read it, from which assemble works out the save with no
// lock held. The walk reads each unit once; a unit read again after it
// (again) replaces its walk's read.
type persistRead struct {
	kept      *persistKept
	seed      maphash.Seed
	entries   []persistEntryRead
	terms     []persistTermRead
	classes   []persistClassRead
	readTerms []persistReadTermRead
	// again holds the reads made after the walk, in the order made, and
	// rereading says that reads go there.
	again struct {
		entries   []persistEntryRead
		terms     []persistTermRead
		classes   []persistClassRead
		readTerms []persistReadTermRead
	}
	rereading bool
	// The scratch rows of the unit being read: a unit whose rows moved
	// keeps a copy of them.
	deps      []persistdb.MirrorResultDep
	classRows []persistdb.MirrorResultOutputEqClass
	inputs    []persistdb.MirrorTermInput
	digests   []persistdb.MirrorEqClassDigest
	// readInputs are the inputs of the read term being read.
	readInputs []persistdb.MirrorReadTermInput
	// cursor is where the walk, which reads each kind of unit in number
	// order, is in kept's list of that kind. A unit read again after the
	// walk is found in kept by a search.
	cursor struct {
		entries, terms, classes, readTerms int
	}
	// edges holds each entry read's ownership edges, and ids each entry
	// read's class and each term's and read term's input classes.
	edges []sharedResultID
	ids   []eqClassID
	// goneObservedLists are the lists the cache had dropped at the last hold.
	goneObservedLists map[digest.Digest]uint64
	// units counts the units read.
	units int
	// prints are, in tests that note always, each unit's fingerprint of
	// what changes under egraphMu held for writing (checkPersistNotes).
	prints *persistPrints
}

// persistEntryRead is what a save read of one entry.
type persistEntryRead struct {
	id sharedResultID
	// present says the cache held the entry when it was read; nothing else
	// is read of one it didn't.
	present bool
	// valid says the entry is attached cleanly with its payload prepared,
	// root that it is a stored root.
	valid, root bool
	// edges is where its ownership edges are, in the read's edges, and class
	// is its class, or 0.
	edgeAt, edgeN int32
	class         eqClassID
	// next is its fingerprints, for the save's next kept table, and result
	// what the save writes of it when any moved from what the database
	// holds.
	next   keptEntry
	result *persistResultSnapshot
}

// persistTermRead is what a save read of one term.
type persistTermRead struct {
	id      egraphTermID
	present bool
	output  eqClassID
	inAt    int32
	inN     int32
	fp      uint64
	term    *persistTermSnapshot
}

// persistClassRead is what a save read of one class: present only if the cache
// held it.
type persistClassRead struct {
	id      eqClassID
	present bool
	fp      uint64
	class   *persistClassSnapshot
}

func newPersistRead(kept *persistKept, seed maphash.Seed) *persistRead {
	rd := &persistRead{kept: kept, seed: seed}
	if testPersistNotesAlways {
		rd.prints = newPersistPrints()
	}
	return rd
}

// sizeFor makes room for a walk of the store as it is: one read of each
// entry, term and class, and of as many edges as the last save read,
// with room for a little growth, so that no slice grows by copying. Requires
// egraphMu for reading.
func (rd *persistRead) sizeFor(c *Cache) {
	room := func(n int) int { return n + n/16 }
	rd.entries = slices.Grow(rd.entries, room(len(c.resultsByID)))
	stats := c.graph.Stats()
	rd.terms = slices.Grow(rd.terms, room(stats.Terms))
	rd.classes = slices.Grow(rd.classes, room(stats.Classes))
	rd.readTerms = slices.Grow(rd.readTerms, room(len(c.reads.terms)))
	rd.edges = slices.Grow(rd.edges, room(rd.kept.edges))
}

func (rd *persistRead) addEntry(e persistEntryRead) {
	if rd.rereading {
		rd.again.entries = append(rd.again.entries, e)
	} else {
		rd.entries = append(rd.entries, e)
	}
}

func (rd *persistRead) addTerm(t persistTermRead) {
	if rd.rereading {
		rd.again.terms = append(rd.again.terms, t)
	} else {
		rd.terms = append(rd.terms, t)
	}
}

func (rd *persistRead) addClass(k persistClassRead) {
	if rd.rereading {
		rd.again.classes = append(rd.again.classes, k)
	} else {
		rd.classes = append(rd.classes, k)
	}
}

// keptAt finds the unit numbered id in kept's sorted list: from the walk's
// cursor, which only moves forward, or, for a unit read again, by a search.
func keptAt[T any](list []T, cursor *int, rereading bool, id uint64, idOf func(*T) uint64) (T, bool) {
	var zero T
	if rereading {
		i, found := slices.BinarySearchFunc(list, id, func(u T, id uint64) int { return cmp.Compare(idOf(&u), id) })
		if !found {
			return zero, false
		}
		return list[i], true
	}
	for *cursor < len(list) && idOf(&list[*cursor]) < id {
		*cursor++
	}
	if *cursor < len(list) && idOf(&list[*cursor]) == id {
		return list[*cursor], true
	}
	return zero, false
}

func keptEntryID(e *keptEntry) uint64 { return uint64(e.id) }
func keptUnitID(u *keptUnit) uint64   { return u.id }

func (rd *persistRead) keptEntry(id sharedResultID) (keptEntry, bool) {
	return keptAt(rd.kept.entries, &rd.cursor.entries, rd.rereading, uint64(id), keptEntryID)
}

// readEntryLocked reads the entry numbered id, res or nil if the cache
// doesn't hold it: what the closure of the stored roots needs, its
// fingerprints, and, when any moved from what the database holds, what the
// save writes of it. Requires egraphMu for reading.
//
//nolint:gocyclo // one entry's every kind of row, in the order the save writes them
func (c *Cache) readEntryLocked(rd *persistRead, id sharedResultID, res *sharedResult) error {
	rd.units++
	if c.testPersistRead != nil {
		c.testPersistRead()
	}
	if res == nil {
		rd.addEntry(persistEntryRead{id: id})
		if rd.prints != nil {
			delete(rd.prints.entries, id)
		}
		return nil
	}
	seed := rd.seed
	e := persistEntryRead{id: id, present: true}
	// A record whose payload is still as the Cloud sent it names rows by the
	// Cloud's numbers: one refused at its preparation
	// (prepareMergedPayloadsForSave) is left out, with all that owns it. So is
	// an entry that awaits the files of a run (awaitingFiles): what it lacks
	// isn't saved, so restored it would answer its call.
	_, awaiting := c.awaitingFiles[id]
	e.valid = !awaiting && res.attachmentState() == resultAttachmentClean && !res.holdsUnpreparedPayload()
	e.edgeAt = int32(len(rd.edges))
	for depID := range c.savedResultIDsLocked(res) {
		rd.edges = append(rd.edges, depID)
	}
	e.edgeN = int32(len(rd.edges)) - e.edgeAt

	prev, held := rd.keptEntry(id)
	next := keptEntry{id: id}

	deps := rd.deps[:0]
	var depsPrint rowsPrint
	for _, depID := range res.deps {
		row := persistdb.MirrorResultDep{ParentResultID: int64(id), DepResultID: int64(depID)}
		depsPrint.add(rowPrint(seed, row))
		deps = append(deps, row)
	}
	next.deps = depsPrint.value(seed)
	rd.deps = deps

	classes := rd.classRows[:0]
	var classesPrint rowsPrint
	if e.class = c.classOfEntryLocked(id); e.class != 0 {
		row := persistdb.MirrorResultOutputEqClass{ResultID: int64(id), EqClassID: int64(e.class)}
		classesPrint.add(rowPrint(seed, row))
		classes = append(classes, row)
	}
	next.classes = classesPrint.value(seed)
	rd.classRows = classes

	var observed *persistdb.MirrorResultObserved
	var observedPrint rowsPrint
	if entry := c.observedByResult[id]; entry != nil {
		observed = &persistdb.MirrorResultObserved{ResultID: int64(id), Record: entry.encoded}
		observedPrint.add(rowPrint(seed, string(entry.encoded)))
	}
	next.observed = observedPrint.value(seed)

	var edge *persistdb.MirrorPersistedEdge
	var edgePrint rowsPrint
	if pe, root := c.persistedEdgesByResult[id]; root {
		e.root = true
		edge = &persistdb.MirrorPersistedEdge{
			ResultID:          int64(id),
			CreatedAtUnixNano: pe.createdAtUnixNano,
			ExpiresAtUnix:     pe.expiresAtUnix,
			Unpruneable:       pe.unpruneable,
		}
		edgePrint.add(rowPrint(seed, *edge))
	}
	next.edge = edgePrint.value(seed)

	// The record's write count is read before the record itself
	// (recordLock): a write the save misses moves it past what the save
	// keeps.
	payload := res.loadPayloadState()
	offers, err := res.pendingOffersLocked()
	if err != nil {
		return err
	}
	// The zero holding, of no number, is saved as none.
	cloud := holding{unstored: true}
	if held := res.cloudHoldingLocked(); held != nil {
		cloud = *held
	}
	row := persistdb.MirrorResult{
		ID:            int64(id),
		ExpiresAtUnix: res.expiresAtUnix,
		Replacements:  int64(res.replacements),

		CloudHoldingNumber:        int64(cloud.number),
		CloudHoldingStored:        !cloud.unstored,
		CloudHoldingExpiresAtUnix: cloud.expiresAtUnix,
		CreatedAtUnixNano:         payload.createdAtUnixNano,
		LastUsedAtUnixNano:        payload.lastUsedAtUnixNano,
		RecordType:                handleString(res.recordType),
		Description:               handleString(res.description),
		Postings:                  c.savedPostingsLocked(id),
		RunState:                  int64(res.runState),
		RunTerm:                   int64(c.graph.Made(egraph.EntryID(id))),
	}
	if value := res.storedValue(); value != "" {
		row.Value = value.String()
	}

	next.row = resultRowPrint(seed, row)
	run := res.run
	if next.recordInputs, err = recordInputsPrint(seed, res.persistDeclined, savedBoundSession(res), run, res.runOfImage, offers); err != nil {
		return fmt.Errorf("persist result %d: %w", id, err)
	}
	next.recordWrites = payload.recordWrites
	// A record held encoded is the one the database holds while its write
	// count and the fields it takes haven't moved. A live value can change
	// inside itself: it is encoded and compared.
	live := payload.persistedEnvelope == nil && payload.hasValue && payload.self != nil
	next.record = prev.record
	e.next = next
	if rd.prints != nil {
		rd.prints.noteEntry(seed, &e, row)
	}

	var writes persistEntryWrites
	if !held || next.row != prev.row {
		writes |= persistWriteRow
	}
	if !held || live || next.recordWrites != prev.recordWrites || next.recordInputs != prev.recordInputs {
		writes |= persistWriteRecord
	}
	if !held || next.deps != prev.deps {
		writes |= persistWriteDeps
	}
	if !held || next.classes != prev.classes {
		writes |= persistWriteClasses
	}
	if !held || next.observed != prev.observed {
		writes |= persistWriteObserved
	}
	if !held || next.edge != prev.edge {
		writes |= persistWriteEdge
	}
	if writes != 0 {
		result := &persistResultSnapshot{
			resultID:   id,
			row:        row,
			write:      writes,
			held:       held,
			keptRecord: prev.record,
		}
		if writes&persistWriteDeps != 0 {
			result.resultDeps = slices.Clone(deps)
		}
		if writes&persistWriteClasses != 0 {
			result.outputEqClasses = slices.Clone(classes)
		}
		if writes&persistWriteObserved != 0 {
			result.observed = observed
			result.observedLists = c.observedListRowsLocked(id)
		}
		if writes&persistWriteEdge != 0 {
			result.edge = edge
		}
		if writes&persistWriteRecord != 0 {
			if payload.snapshotLinkIntent != nil {
				payload.snapshotOwnerLinks = cloneSnapshotRefLinks(payload.snapshotLinkIntent.Links)
			}
			result.imported = res.imported
			result.completedElsewhere = payload.completedElsewhere
			result.persistDeclined = res.persistDeclined
			result.boundSession = savedBoundSession(res)
			result.run = run
			result.runOfImage = res.runOfImage
			result.pendingOffers = offers
			result.frame = res.loadResultCall().clone()
			result.self = payload.self
			result.isObject = payload.isObject
			result.hasValue = payload.hasValue
			result.sessionResourceHandle = res.sessionResourceHandle
			result.persistedEnvelope = payload.persistedEnvelope
			result.snapshotOwnerLinks = payload.snapshotOwnerLinks
		}
		e.result = result
	}
	rd.addEntry(e)
	return nil
}

// readTermLocked reads the term numbered id, if the cache holds it. Requires
// egraphMu for reading.
func (c *Cache) readTermLocked(rd *persistRead, id egraphTermID) {
	rd.units++
	term, held := c.graph.ReadTerm(id)
	if !held {
		rd.addTerm(persistTermRead{id: id})
		if rd.prints != nil {
			delete(rd.prints.terms, id)
		}
		return
	}
	seed := rd.seed
	t := persistTermRead{id: id, present: true, output: term.Output}
	inputs := rd.inputs[:0]
	var inputsPrint rowsPrint
	t.inAt = int32(len(rd.ids))
	for i, input := range term.Inputs {
		rd.ids = append(rd.ids, input.Class)
		row := persistdb.MirrorTermInput{
			TermID:         int64(id),
			Position:       int64(i),
			InputEqClassID: int64(input.Class),
			ProvenanceKind: inputProvenance(input).String(),
		}
		inputsPrint.add(rowPrint(seed, row))
		inputs = append(inputs, row)
	}
	t.inN = int32(len(rd.ids)) - t.inAt
	rd.inputs = inputs
	selfDigest := term.Self.String()
	t.fp = termPrint(seed, keptTermRow{SelfDigest: selfDigest, OutputEqClassID: int64(t.output), CanDiffer: term.Differs}, inputsPrint)
	if rd.prints != nil {
		rd.prints.terms[id] = t.fp
	}
	if prev, held := keptAt(rd.kept.terms, &rd.cursor.terms, rd.rereading, uint64(id), keptUnitID); !held || prev.fp != t.fp {
		t.term = &persistTermSnapshot{
			row: persistdb.MirrorTerm{
				ID:              int64(id),
				SelfDigest:      selfDigest,
				TermDigest:      termDigest(term),
				OutputEqClassID: int64(t.output),
				CanDiffer:       term.Differs,
			},
			inputs: slices.Clone(inputs),
			held:   held,
		}
	}
	rd.addTerm(t)
}

// readClassLocked reads the class numbered id, if the cache holds it, with the
// digests a save writes for it. Requires egraphMu for reading.
func (c *Cache) readClassLocked(rd *persistRead, id eqClassID) {
	rd.units++
	if !c.graph.Has(id) {
		rd.addClass(persistClassRead{id: id})
		return
	}
	seed := rd.seed
	rows := rd.digests[:0]
	for dig := range c.digestsOfClassLocked(id) {
		rows = append(rows, persistdb.MirrorEqClassDigest{EqClassID: int64(id), Digest: dig})
	}
	for extra := range c.graph.Labeled(id) {
		rows = append(rows, persistdb.MirrorEqClassDigest{EqClassID: int64(id), Digest: extra.Digest.String(), Label: extra.Label})
	}
	slices.SortFunc(rows, func(a, b persistdb.MirrorEqClassDigest) int {
		return cmp.Or(cmp.Compare(a.Digest, b.Digest), cmp.Compare(a.Label, b.Label))
	})
	rd.digests = rows
	var digestsPrint rowsPrint
	for _, row := range rows {
		digestsPrint.add(rowPrint(seed, row))
	}
	k := persistClassRead{id: id, present: true, fp: digestsPrint.value(seed)}
	if prev, held := keptAt(rd.kept.classes, &rd.cursor.classes, rd.rereading, uint64(id), keptUnitID); !held || prev.fp != k.fp {
		k.class = &persistClassSnapshot{id: int64(id), held: held, digests: slices.Clone(rows)}
	}
	rd.addClass(k)
}

// walkStoreLocked reads every entry, term and class of the store, each kind
// in number order, taking a step of r after each, which lets egraphMu go
// between two pieces; a nil r reads it all in the hold the caller has.
// Requires egraphMu for reading.
//
// It first collects the numbers of the entries and of the read terms by
// ranging over the cache's maps across the holds it lets go, and sorts them
// with no lock held. A map may change between two steps of a range: every key
// there at the start and still there is visited once, and one added or deleted
// meanwhile may or may not be. A writer notes each of those, and the save
// reads it again. The e-graph yields its terms and classes by number, with the
// same rule.
func (c *Cache) walkStoreLocked(rd *persistRead, r *readPieces) error {
	rd.sizeFor(c)
	step := func() {
		if r != nil {
			r.step()
		}
	}
	sorted := func(sortIDs func()) {
		if r == nil {
			sortIDs()
			return
		}
		r.without(sortIDs)
	}
	resultIDs := make([]sharedResultID, 0, len(c.resultsByID))
	for id := range c.resultsByID {
		resultIDs = append(resultIDs, id)
		step()
	}
	sorted(func() { slices.Sort(resultIDs) })
	for _, id := range resultIDs {
		if err := c.readEntryLocked(rd, id, c.resultsByID[id]); err != nil {
			return err
		}
		step()
	}
	for id := range c.graph.AllTerms() {
		c.readTermLocked(rd, id)
		step()
	}
	readTermIDs := make([]readTermID, 0, len(c.reads.terms))
	for id := range c.reads.terms {
		readTermIDs = append(readTermIDs, id)
		step()
	}
	sorted(func() { slices.Sort(readTermIDs) })
	for _, id := range readTermIDs {
		c.readReadTermLocked(rd, id, c.reads.terms[id])
		step()
	}
	for id := range c.graph.AllClasses() {
		c.readClassLocked(rd, id)
		step()
	}
	return nil
}

// readNotedLocked reads again each unit noted, taking a step of r after
// each, or none with a nil r. Requires egraphMu for reading.
func (c *Cache) readNotedLocked(rd *persistRead, notes persistNotes, r *readPieces) error {
	slices.Sort(notes.entries)
	for _, id := range slices.Compact(notes.entries) {
		if err := c.readEntryLocked(rd, id, c.resultsByID[id]); err != nil {
			return err
		}
		if r != nil {
			r.step()
		}
	}
	slices.Sort(notes.terms)
	for _, id := range slices.Compact(notes.terms) {
		c.readTermLocked(rd, id)
		if r != nil {
			r.step()
		}
	}
	slices.Sort(notes.readTerms)
	for _, id := range slices.Compact(notes.readTerms) {
		c.readReadTermLocked(rd, id, c.reads.terms[id])
		if r != nil {
			r.step()
		}
	}
	slices.Sort(notes.classes)
	for _, id := range slices.Compact(notes.classes) {
		c.readClassLocked(rd, id)
		if r != nil {
			r.step()
		}
	}
	return nil
}

// readStore reads the store for a save: a walk of every unit in pieces,
// rounds that read again in pieces what writers noted meanwhile, and a last
// hold that reads again what was noted since. It returns what it read, the
// next result number as of the last hold, and, in tests that check saves
// (testPersistFullSave), a read of the whole store taken in that last hold.
func (c *Cache) readStore() (rd *persistRead, nextResultID sharedResultID, full *persistRead, rerr error) {
	rd = newPersistRead(&c.persistKept, c.persistSeed)
	r := c.readInPiecesFor(graphHolders[workUpkeep], persistPieceHold)
	// What was noted since the last save, in tests that note always, is
	// what testPersistNotes holds this save's changes against.
	since := c.takePersistNotesLocked()
	c.beginSaveReadLocked()
	defer func() {
		if rerr != nil {
			// A save that fails leaves the notes for the next one, which
			// reads the whole store again anyway.
			since.add(c.takePersistNotesLocked())
			c.endSaveReadLocked()
			c.persistNotes.add(since)
		}
		r.done()
	}()
	fail := func(err error) (*persistRead, sharedResultID, *persistRead, error) {
		return nil, 0, nil, err
	}
	if err := c.walkStoreLocked(rd, r); err != nil {
		return fail(err)
	}
	if c.testPersistWalked != nil {
		r.without(c.testPersistWalked)
	}
	rd.rereading = true
	// What fits in one piece is read in the last hold.
	perPiece := rd.units / (r.yields() + 1)
	notes := c.takePersistNotesLocked()
	since.add(notes)
	for round := 0; round < persistCatchUpRounds && notes.count() > perPiece; round++ {
		if err := c.readNotedLocked(rd, notes, r); err != nil {
			return fail(err)
		}
		notes = c.takePersistNotesLocked()
		since.add(notes)
	}
	// The last hold starts afresh, with what was noted before it: it holds
	// egraphMu for reading only as long as reading those again takes.
	r.yield()
	last := c.takePersistNotesLocked()
	since.add(last)
	notes.add(last)
	if err := c.readNotedLocked(rd, notes, nil); err != nil {
		return fail(err)
	}
	// Every entry the save keeps was installed under egraphMu, so its number
	// is below this, whatever a merge reserves meanwhile (takeResultIDs).
	nextResultID = sharedResultID(c.nextSharedResultID.Load())
	rd.goneObservedLists = maps.Clone(c.observedListsDropped)
	// A save into a database that holds nothing writes everything, as a full
	// save does: only one that could leave something out is checked.
	if testPersistFullSave != nil && !c.persistKept.empty() {
		full = newPersistRead(&persistKept{}, c.persistSeed)
		full.prints = nil
		if err := c.walkStoreLocked(full, nil); err != nil {
			return fail(err)
		}
	}
	c.endSaveReadLocked()
	if rd.prints != nil {
		rd.prints.noted = since
	}
	return rd, nextResultID, full, nil
}

// persistPrints are, in tests that note always (testPersistNotesAlways),
// what a save read of each unit that changes only under egraphMu held for
// writing: each entry's fingerprints without its last use and its record,
// each term's and read term's fingerprint (a base's use of a plan is no part
// of a read term's), and each class's that a unit names. noted is what
// was noted since the save before. A test checks each save's prints against
// the save before's (testPersistNotes): a unit that came, went or changed
// without a note is a write that doesn't note.
type persistPrints struct {
	entries   map[sharedResultID]persistEntryPrint
	terms     map[egraphTermID]uint64
	readTerms map[readTermID]uint64
	classes   map[eqClassID]uint64
	noted     persistNotes
}

func newPersistPrints() *persistPrints {
	return &persistPrints{entries: map[sharedResultID]persistEntryPrint{}, terms: map[egraphTermID]uint64{}, readTerms: map[readTermID]uint64{}, classes: map[eqClassID]uint64{}}
}

// persistEntryPrint is an entry's fingerprints but its record's, with its
// results row's taken without its last use.
type persistEntryPrint struct {
	Row, RecordInputs, Deps, Classes, Observed, Edge uint64
}

// noteEntry keeps an entry read's fingerprints without its last use, which a
// lookup moves under egraphMu held for reading, and its record, which its
// write count covers.
func (p *persistPrints) noteEntry(seed maphash.Seed, e *persistEntryRead, row persistdb.MirrorResult) {
	row.LastUsedAtUnixNano = 0
	p.entries[e.id] = persistEntryPrint{
		Row:          resultRowPrint(seed, row),
		RecordInputs: e.next.recordInputs,
		Deps:         e.next.deps,
		Classes:      e.next.classes,
		Observed:     e.next.observed,
		Edge:         e.next.edge,
	}
}

// testPersistNotes, when set, is called after each save's read of the store
// with the prints of the read before and of this one (persistPrints).
var testPersistNotes func(c *Cache, before, after *persistPrints)

// printClasses keeps the fingerprint of each class a present entry or term
// read names.
func (rd *persistRead) printClasses(entries []persistEntryRead) {
	named := make(map[eqClassID]struct{})
	for i := range entries {
		named[entries[i].class] = struct{}{}
	}
	for i := range rd.terms {
		t := &rd.terms[i]
		if !t.present {
			continue
		}
		named[t.output] = struct{}{}
		for _, id := range rd.ids[t.inAt : t.inAt+t.inN] {
			named[id] = struct{}{}
		}
	}
	for i := range rd.readTerms {
		t := &rd.readTerms[i]
		if !t.present {
			continue
		}
		for _, id := range rd.ids[t.inAt : t.inAt+t.inN] {
			named[id] = struct{}{}
		}
	}
	for i := range rd.classes {
		k := &rd.classes[i]
		if _, ok := named[k.id]; ok && k.present {
			rd.prints.classes[k.id] = k.fp
		}
	}
}

// readAgain lays the reads made after the walk over the walk's, which are in
// number order with each number once: a number read again takes its last
// read, in place, and a number only read again, as a unit made after the walk
// passed its number, is merged in, moving the walk's reads from the end.
func readAgain[T any](walk, again []T, id func(*T) uint64) []T {
	var only []T
	for i := range again {
		n := id(&again[i])
		if at, found := slices.BinarySearchFunc(walk, n, func(u T, n uint64) int { return cmp.Compare(id(&u), n) }); found {
			walk[at] = again[i]
			continue
		}
		if at, found := slices.BinarySearchFunc(only, n, func(u T, n uint64) int { return cmp.Compare(id(&u), n) }); found {
			only[at] = again[i]
		} else {
			only = slices.Insert(only, at, again[i])
		}
	}
	if len(only) == 0 {
		return walk
	}
	n := len(walk)
	walk = slices.Grow(walk, len(only))[:n+len(only)]
	i, j := n-1, len(only)-1
	for k := len(walk) - 1; j >= 0; k-- {
		if i >= 0 && id(&walk[i]) > id(&only[j]) {
			walk[k] = walk[i]
			i--
		} else {
			walk[k] = only[j]
			j--
		}
	}
	return walk
}

// noEntry is an ownership edge to an entry the store doesn't hold, once the
// edges are turned into entries' indexes.
const noEntry = ^sharedResultID(0)

// assemble works out a save from what readStore read, holding no lock: the
// closure of the stored roots, with entries that aren't valid carried up to
// what owns them; the terms whose output class a kept entry names; the
// classes kept entries and terms name; what of each the database doesn't
// hold as it is, and what the database holds that the store no longer does.
//
//nolint:gocyclo // the closure, then each kind of unit in turn
func (rd *persistRead) assemble(nextResultID sharedResultID) (persistStateSnapshot, error) {
	var snapshot persistStateSnapshot
	snapshot.nextResultID = nextResultID
	snapshot.goneObservedLists = rd.goneObservedLists

	rd.entries = readAgain(rd.entries, rd.again.entries, func(e *persistEntryRead) uint64 { return uint64(e.id) })
	rd.terms = readAgain(rd.terms, rd.again.terms, func(t *persistTermRead) uint64 { return uint64(t.id) })
	rd.classes = readAgain(rd.classes, rd.again.classes, func(k *persistClassRead) uint64 { return uint64(k.id) })
	rd.readTerms = readAgain(rd.readTerms, rd.again.readTerms, func(t *persistReadTermRead) uint64 { return uint64(t.id) })
	rd.again.entries, rd.again.terms, rd.again.classes, rd.again.readTerms = nil, nil, nil, nil
	entries := slices.DeleteFunc(rd.entries, func(e persistEntryRead) bool { return !e.present })
	if rd.prints != nil {
		rd.printClasses(entries)
	}

	// The closure: an entry that isn't valid, or owns one the store doesn't
	// hold, is invalid, and so is everything that owns it; the stored roots
	// that are valid, and what they own, are kept. Each entry's ownership
	// edges are turned into indexes of entries in place, and the next save
	// sizes its edges by their count.
	index := make(map[sharedResultID]int32, len(entries))
	for i := range entries {
		index[entries[i].id] = int32(i)
	}
	invalid := make([]bool, len(entries))
	var queue []int32
	for i := range entries {
		e := &entries[i]
		snapshot.next.edges += int(e.edgeN)
		for k := e.edgeAt; k < e.edgeAt+e.edgeN; k++ {
			j, found := index[rd.edges[k]]
			if !found {
				rd.edges[k] = noEntry
				e.valid = false
				continue
			}
			rd.edges[k] = sharedResultID(j)
		}
		if !e.valid {
			invalid[i] = true
			queue = append(queue, int32(i))
		}
	}
	owned := func(i int32) []sharedResultID {
		e := &entries[i]
		return rd.edges[e.edgeAt : e.edgeAt+e.edgeN]
	}
	if len(queue) > 0 {
		owners := make([][]int32, len(entries))
		for i := range entries {
			for _, j := range owned(int32(i)) {
				if j != noEntry {
					owners[j] = append(owners[j], int32(i))
				}
			}
		}
		for len(queue) > 0 {
			i := queue[len(queue)-1]
			queue = queue[:len(queue)-1]
			for _, owner := range owners[i] {
				if !invalid[owner] {
					invalid[owner] = true
					queue = append(queue, owner)
				}
			}
		}
	}
	selected := make([]bool, len(entries))
	var stack []int32
	for i := range entries {
		if entries[i].root && !invalid[i] {
			stack = append(stack, int32(i))
		}
	}
	kept := 0
	for len(stack) > 0 {
		i := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if selected[i] || invalid[i] {
			continue
		}
		selected[i] = true
		kept++
		for _, j := range owned(i) {
			stack = append(stack, int32(j))
		}
	}

	retainedOutputs := make(map[eqClassID]struct{})
	namedClasses := make(map[eqClassID]struct{})
	for i := range entries {
		if !selected[i] {
			continue
		}
		e := &entries[i]
		for _, j := range owned(int32(i)) {
			if j == noEntry || !selected[j] {
				return persistStateSnapshot{}, fmt.Errorf("persist result %d: a dependency is outside persisted root closure", e.id)
			}
		}
		if e.class != 0 {
			retainedOutputs[e.class] = struct{}{}
			namedClasses[e.class] = struct{}{}
		}
	}

	keptTerms := persistKeptCursor[keptUnit]{list: rd.kept.terms, id: func(u keptUnit) uint64 { return u.id }}
	for i := range rd.terms {
		t := &rd.terms[i]
		if !t.present {
			continue
		}
		if _, retained := retainedOutputs[t.output]; !retained || t.output == 0 {
			continue
		}
		namedClasses[t.output] = struct{}{}
		for _, id := range rd.ids[t.inAt : t.inAt+t.inN] {
			if id != 0 {
				namedClasses[id] = struct{}{}
			}
		}
		keptTerms.at(uint64(t.id))
		snapshot.next.terms = append(snapshot.next.terms, keptUnit{id: uint64(t.id), fp: t.fp})
		if t.term != nil {
			snapshot.terms = append(snapshot.terms, *t.term)
		}
	}
	snapshot.goneTerms = keptTerms.finish()

	// The read terms whose target is kept, and the classes they name, which
	// no entry or term of the e-graph need name: those of a scalar, a lock or
	// a digest a function read.
	rd.assembleReads(&snapshot, func(id sharedResultID) bool {
		i, found := index[id]
		return found && selected[i]
	}, namedClasses)

	keptClasses := persistKeptCursor[keptUnit]{list: rd.kept.classes, id: func(u keptUnit) uint64 { return u.id }}
	for i := range rd.classes {
		k := &rd.classes[i]
		if _, named := namedClasses[k.id]; !named {
			continue
		}
		if !k.present {
			return persistStateSnapshot{}, fmt.Errorf("persist eq class %d: a saved unit names it, but the cache does not hold it", k.id)
		}
		delete(namedClasses, k.id)
		keptClasses.at(uint64(k.id))
		snapshot.next.classes = append(snapshot.next.classes, keptUnit{id: uint64(k.id), fp: k.fp})
		if k.class != nil {
			snapshot.classes = append(snapshot.classes, *k.class)
		}
	}
	for id := range namedClasses {
		return persistStateSnapshot{}, fmt.Errorf("persist eq class %d: a saved unit names it, but it was not read", id)
	}
	snapshot.goneClasses = keptClasses.finish()

	// What the read held of edges, classes and terms goes before the next
	// kept table of entries is made.
	rd.edges, rd.ids, rd.terms, rd.classes, rd.readTerms = nil, nil, nil, nil, nil
	keptEntries := persistKeptCursor[keptEntry]{list: rd.kept.entries, id: func(e keptEntry) uint64 { return uint64(e.id) }}
	snapshot.next.entries = make([]keptEntry, 0, kept)
	for i := range entries {
		if !selected[i] {
			continue
		}
		e := &entries[i]
		keptEntries.at(uint64(e.id))
		snapshot.next.entries = append(snapshot.next.entries, e.next)
		if e.result != nil {
			e.result.kept = len(snapshot.next.entries) - 1
			snapshot.results = append(snapshot.results, *e.result)
		}
	}
	snapshot.goneResults = keptEntries.finish()
	return snapshot, nil
}
