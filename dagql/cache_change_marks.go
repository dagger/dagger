package dagql

import (
	"cmp"
	"maps"
	"slices"
	"strings"

	"github.com/opencontainers/go-digest"
)

// changeMarks are the holdings and entries a blob-backed cache's writes have
// changed since the last write handed them back (takeChangesLocked), for its
// reader to ask again of only those (RemoteChange.Entries), or to take as the
// write left them (RemoteChange.Holdings).
//
// An entry is marked where anything a reader asks of it changes: its value,
// record, stored parts or expiry (markEntryClassLocked), or its recipes
// (markEntryLocked). Its class mates' part answers change only for a part the
// entry holds for the class, a stored copy or a record that marks it absent,
// or an upload in progress for it, and only when what the write does can
// raise or lower the state of the class's answer for the part, or bring
// sooner the moment that state can next change by time alone (AvailablePart).
// A reader keeps that state and moment, so it keeps its answer for the class
// when another member comes, goes or expires with the state standing. The
// write names the entry's class mates for the parts it changes by the rule in
// cache_change_ledger.go, and so does a join of two classes (markJoinLocked), an
// entry that enters a class (holderInsertedLocked), one that leaves
// (markLeavingLocked), and an upload's start and end (StartPartUploads,
// EndPartUploads): no reader keeps a class's list of entries (RemoteChange),
// and naming a class's thousands of entries makes every engine that holds one
// ask all its part answers again.
//
// Its holdings are no reader's to keep (RemoteChange): a holding's arrival or
// removal marks the holding, not the entry. They would reach the entry's own
// facts and part answers, and its class mates', only by turning
// whether it has a value (noValueLocked), which never happens to an entry
// that stays: an entry with no value is owned by its holdings alone, as a
// prune drops only values that holdings alone keep and a value depends only
// on entries with values, so it goes with its last engine holding
// (markLeavingLocked); and one gains its first holding only as it is
// created, which marks it.
//
// A holding is marked where any of its facts (HoldingFacts) changes, and
// where it is created or removed: not where only what a reader reads fresh
// of its description changes, its content digest, sessions, count of
// dependents or offered parts.
//
// Marks are appended, an entry or holding as often as it changes, and sorted
// and deduplicated once, when handed back: a write's marks cost an append
// each. Only a blob-backed cache marks: an engine's own cache has no reader
// to tell, and its changes is nil. Guarded by egraphMu.
type changeMarks struct {
	// entries are named as they are; classes are the entries named for a
	// change to themselves, whose class mates the ledger names (named,
	// removals) and whose stamps are applied (stampClassMarksLocked).
	entries  []sharedResultID
	classes  []sharedResultID
	causes   []StampCause
	holdings []HolderKey
	// handed counts the times marks were handed back (takeChangesLocked),
	// since the cache was made: the count a change carries
	// (RemoteChange.At), and a read of what a change names (RemoteHeldEntry
	// and EntryFacts' At), so that a reader that learns of a holding both
	// ways keeps whichever is newer.
	handed uint64
	// stamped counts the class marks, from the first, whose entries' stamps
	// a write applied before handing them back (stampPendingLocked).
	stamped int
	// lends says, for each class mark, whether the marked entry had a stored
	// part at the mark, or the mark is a stored part's own write: whether
	// the write can change what its class mates borrow (stampEntryLocked).
	lends []bool
	// joined are classes, by an id of each, whose every entry a join
	// brought a stored part to borrow, stamped when the marks are applied,
	// as the class is then (markJoinLocked). A collection moves each to its
	// root before it frees the classes that ended (freeEndedEqClassesLocked),
	// so a class a later join joined away is stamped under its new root.
	joined []eqClassID
	// lending are the entries with a class mark that can lend whose stamps
	// no write has applied yet: an entry that leaves its classes before they
	// are applied, its class mates no longer reachable from it, lends to
	// them at its leaving (markLeavingLocked), though a prune or a part's
	// retirement has emptied its stored parts.
	lending map[sharedResultID]struct{}
	// left are the classes whose entries a leaving entry has stamped, so
	// collecting a whole class walks it once, not once per entry, and
	// whether their entries' stamps moved: a later leaving entry that lends
	// still moves them.
	left map[eqClassID]bool
	// named are the classes, by a root of each as of its mark, that a write
	// named because an entry it gave a part held it in a higher state than
	// any other member of the class (holderChangedLocked), with the parts and
	// states, whose members the hand-back names where the addition can change
	// their answers (nameLedgerLocked). removals are the parts the entries a
	// write changed or removed held before it, whose classes are named whole
	// at the hand-back unless the members that remain hold them as well or
	// better (holderRemoval).
	named    map[eqClassID]*namedClass
	removals []holderRemoval
	// unnamedBlobs and unnamedPacks are the layer blobs and the packs that
	// the pool's stored parts stopped naming since the last hand-back and
	// have not named again (unnamedLocked, namedAgainLocked), handed back
	// with the marks (RemoteChange.UnnamedBlobs).
	unnamedBlobs, unnamedPacks map[digest.Digest]struct{}
}

// markEntryLocked marks the entry numbered id: its own facts changed.
// Requires egraphMu for writing.
func (c *Cache) markEntryLocked(id sharedResultID) {
	c.noteSavedEntryLocked(id)
	if c.changes == nil || id == 0 {
		return
	}
	c.changes.entries = append(c.changes.entries, id)
}

// markEntryClassLocked marks the entry numbered id, whose value, record,
// stored parts or expiry changed, or that joined a class, and the stamps of its
// class mates' bundles that borrow its stored parts. Its class mates' part
// answers are named by what the write that changed it holds before and after
// (holderBeforeLocked, holderChangedLocked), which the caller notes. Requires
// egraphMu for writing.
func (c *Cache) markEntryClassLocked(id sharedResultID, cause StampCause) {
	c.noteSavedEntryLocked(id)
	if c.changes == nil || id == 0 {
		return
	}
	c.changes.classes = append(c.changes.classes, id)
	c.changes.causes = append(c.changes.causes, cause)
	// Whether the entry has a stored part is read now, before a replacement
	// or a prune empties it.
	lends := cause == StampPartStored || cause == StampPartDropped
	res := c.resultsByID[id]
	if res != nil && len(res.storedParts) > 0 {
		lends = true
	}
	c.changes.lends = append(c.changes.lends, lends)
	if lends {
		if c.changes.lending == nil {
			c.changes.lending = map[sharedResultID]struct{}{}
		}
		c.changes.lending[id] = struct{}{}
	}
}

// markLeavingLocked marks an entry that is leaving its classes, before it
// leaves them: the entry itself, the stamps of its class mates' bundles that
// borrowed its stored parts, and, for each part it held for its class, the
// removal that names its class mates unless the members that remain hold the
// part as well (holderLeavingLocked). Requires egraphMu for writing.
func (c *Cache) markLeavingLocked(id sharedResultID) {
	if c.changes == nil {
		return
	}
	c.changes.entries = append(c.changes.entries, id)
	leaving := c.resultsByID[id]
	c.stampEntryLocked(leaving, StampLeft)
	// Its class mates' bundles change only if it could lend them a part:
	// one it stores, or one a mark not yet applied says it stored.
	_, lends := c.changes.lending[id]
	lends = lends || leaving != nil && len(leaving.storedParts) > 0
	// Its class mates' part answers change only for a part it held for them,
	// which they answer from the members that remain when the marks are
	// handed back (holderRemoval); a part a write of its own took earlier
	// was recorded as that write took it.
	c.holderLeavingLocked(leaving)
	for eqID := range c.resultOutputEqClasses.All(id) {
		root := c.eqClassRootLocked(eqID)
		if root == 0 {
			continue
		}
		stamped, seen := c.changes.left[root]
		if seen && (stamped || !lends) {
			continue
		}
		if c.changes.left == nil {
			c.changes.left = map[eqClassID]bool{}
		}
		c.changes.left[root] = lends
		if !lends {
			continue
		}
		for member := range c.outputEqClassResults.All(root) {
			if member != id {
				c.stampEntryLocked(c.resultsByID[member], StampLeft|StampViaClass)
			}
		}
	}
}

// markJoinLocked marks what a join of two classes' entries, a and b, into
// the class joined names, changes, walking only the smaller side: each
// side's entries now answer from the other side's holders too
// (AvailablePart), and borrow the other side's stored parts
// (stampEntryLocked), so what a side gains is what the other side holds and
// stores.
//
// The larger side's entries are named only when the smaller side holds a part
// in a higher state than any of them does (joinRaisedLocked), reading the
// larger side only until each part the smaller holds is found there, and only
// those whose own answer for such a part is below that state. They are
// stamped when an entry of the smaller side stores a part: joined is marked,
// and every entry of its class is stamped when the marks are applied, once
// however many joins marked it, and no other class an entry of the smaller
// side is in, which gained nothing. The smaller side's entries are named when
// the larger side holds a part, and stamped when it stores one, read from as
// many of the larger side's entries as the smaller side has: all of them when
// the sides are as large, as two lone entries are, and otherwise until a part
// stored decides both. Where that read doesn't decide, the smaller side is
// named and stamped all the same, a change a reader finds it didn't need, and
// which a new entry's own marks make already. So deciding what a join marks
// reads at most twice its smaller side for the smaller side's own marks, and the
// larger side only as far as the parts the smaller holds are held there:
// where a class of thousands holds what a new entry does, it reads the first
// that holds it. Requires egraphMu for writing.
func (c *Cache) markJoinLocked(a, b idMembers[sharedResultID], joined eqClassID) {
	if c.changes == nil {
		return
	}
	small, large := a, b
	if small.Size() > large.Size() {
		small, large = large, small
	}
	// What the larger side holds and stores, from as many of its entries as
	// the smaller side has, or fewer once one stores a part.
	read, largeHolds, largeLends := 0, false, false
	for id := range large.All() {
		if read == small.Size() || largeLends {
			break
		}
		read++
		if res := c.resultsByID[id]; res != nil {
			largeLends = largeLends || len(res.storedParts) > 0
			largeHolds = largeHolds || c.holdsAnyPartLocked(res)
		}
	}
	whole := read == large.Size()
	nameSmall, stampSmall := largeHolds || !whole, largeLends || !whole
	lends := false
	for id := range small.All() {
		if nameSmall {
			c.changes.entries = append(c.changes.entries, id)
		}
		res := c.resultsByID[id]
		if res == nil {
			continue
		}
		if stampSmall {
			c.stampEntryLocked(res, StampJoin)
		}
		lends = lends || len(res.storedParts) > 0
	}
	if lends {
		c.changes.joined = append(c.changes.joined, joined)
	}
	// The larger side's entries answer from the smaller side's holders now:
	// they are named only for a part the smaller side holds in a higher state
	// than any of them does, and then only those whose own answer for such a
	// part is below that state (answersBelowLocked): an entry that answers
	// at that state or above from its own copy or its own record's mark
	// answers so whoever joins its class.
	raised, now := c.joinRaisedLocked(small, large)
	if len(raised) == 0 {
		return
	}
	for id := range large.All() {
		if c.answersBelowLocked(id, raised, now) {
			c.changes.entries = append(c.changes.entries, id)
		}
	}
}

// markHoldingLocked marks the holding key. Requires egraphMu for writing.
func (c *Cache) markHoldingLocked(key HolderKey) {
	if c.changes == nil {
		return
	}
	c.changes.holdings = append(c.changes.holdings, key)
}

// takeChangesLocked hands the marks back, sorted, and clears them: each
// marked holding with its facts as they stand now (changedHoldingLocked),
// each marked entry, and every entry of the classes the ledger names: those
// where an entry gave the class a part in a higher state than it held, and
// those where an entry took a part that the members that remain don't hold as
// well, as they hold it now (nameLedgerLocked). A write takes them at
// its end, under the hold that made them, so each is handed back by the write
// that made it, and a holding's facts are taken under that hold too. Each
// hand-back raises the cache's count of them, which the change carries
// (RemoteChange.At). The numbers the write left named by no holding go back
// with it too, on any cache (takeUnheldCandidatesLocked).
//
// The take builds its own part of the change, and hands it back twice: to
// the change hook (WithChangeHook), at the end of the take, as it is taken,
// and to total, the running change of the write that takes, which a write
// that takes at several holds returns whole. Requires egraphMu for writing.
func (c *Cache) takeChangesLocked(total *RemoteChange) {
	change := &RemoteChange{Saved: total.Saved}
	defer c.handBackLocked(total, change)
	c.takeUnheldCandidatesLocked(change)
	c.takeUnnamedLocked(change)
	if !c.changesPendingLocked() {
		return
	}
	marks := c.changes
	marks.handed++
	change.At = marks.handed
	change.Entries = slices.Grow(change.Entries, len(marks.entries)+len(marks.classes))
	for _, id := range marks.entries {
		change.Entries = append(change.Entries, uint64(id))
	}
	c.stampClassMarksLocked(marks.stamped)
	for _, id := range marks.classes {
		change.Entries = append(change.Entries, uint64(id))
	}
	// The class mates of an entry whose parts changed are named only where a
	// part's state or its end can have changed for them.
	c.nameLedgerLocked(change)
	slices.Sort(change.Entries)
	change.Entries = slices.Compact(change.Entries)
	if len(marks.holdings) > 0 {
		slices.SortFunc(marks.holdings, compareChangedHoldings)
		keys := slices.Compact(marks.holdings)
		held := make([]ChangedHolding, len(keys))
		for i, key := range keys {
			held[i] = c.changedHoldingLocked(key, marks.handed)
		}
		change.Holdings = held
	}
	marks.entries, marks.classes, marks.causes, marks.lends, marks.holdings = marks.entries[:0], marks.classes[:0], marks.causes[:0], marks.lends[:0], marks.holdings[:0]
	marks.stamped = 0
	marks.lending = nil
	marks.left = nil
}

// unnamedLocked marks that the last entry of the pool naming the blob, or the
// pack, stopped naming it: the next hand-back reports it. Requires egraphMu
// for writing.
func (c *Cache) unnamedLocked(pack bool, id digest.Digest) {
	if c.changes == nil {
		return
	}
	set := &c.changes.unnamedBlobs
	if pack {
		set = &c.changes.unnamedPacks
	}
	if *set == nil {
		*set = map[digest.Digest]struct{}{}
	}
	(*set)[id] = struct{}{}
}

// namedAgainLocked takes back the mark of unnamedLocked for an object that an
// entry of the pool names again before the marks are handed back: it is
// named when they are, so there is nothing to report. Requires egraphMu for
// writing.
func (c *Cache) namedAgainLocked(pack bool, id digest.Digest) {
	if c.changes == nil {
		return
	}
	if pack {
		delete(c.changes.unnamedPacks, id)
		return
	}
	delete(c.changes.unnamedBlobs, id)
}

// takeUnnamedLocked hands back, in change, the blobs and the packs marked
// unnamed since the last hand-back, sorted, and clears the marks. It runs on
// every take, whatever else is marked, as takeUnheldCandidatesLocked does.
// Requires egraphMu for writing.
func (c *Cache) takeUnnamedLocked(change *RemoteChange) {
	marks := c.changes
	if marks == nil {
		return
	}
	if len(marks.unnamedBlobs) > 0 {
		change.UnnamedBlobs = slices.Sorted(maps.Keys(marks.unnamedBlobs))
		marks.unnamedBlobs = nil
	}
	if len(marks.unnamedPacks) > 0 {
		change.UnnamedPacks = slices.Sorted(maps.Keys(marks.unnamedPacks))
		marks.unnamedPacks = nil
	}
}

// WithChangeHook has the cache call hook with each change its writes hand
// back, as the change is taken, in the hold of the lock that made it: the
// order of the calls is the order of the hand-backs (RemoteChange.At), which a
// reader that learns of the changes only as the writes return, each in its
// own time, does not have. A write that takes at several holds calls it for
// each, with the part that take handed back, not the running change it
// returns (but for Saved, which the write sets before it takes, and every take
// of it carries). An upload's start and end call it with what they name
// (StartPartUploads, EndPartUploads), which has no At: those run in a hold of
// the lock for reading, so the hook can be called by several at once, and
// beside no take. The change carries no Candidates, which the writes return.
// The hook may keep its slices, which nothing changes after. It runs under
// the cache's lock, so it takes no lock that anything holds while it waits
// for the cache's, and does little. Only a blob-backed cache makes changes.
func WithChangeHook(hook func(RemoteChange)) CacheOption {
	return func(c *Cache) { c.changeHook = hook }
}

// handBackLocked folds a take's own part of a change into total, the running
// change of the write that took, and hands the part to the change hook if it
// names anything. Requires egraphMu for writing.
func (c *Cache) handBackLocked(total, part *RemoteChange) {
	if part.At != 0 {
		total.At = part.At
	}
	total.Saved = total.Saved || part.Saved
	total.UnheldCandidates = foldSorted(total.UnheldCandidates, part.UnheldCandidates, compareHolderKeys)
	total.UnnamedBlobs = foldSorted(total.UnnamedBlobs, part.UnnamedBlobs, cmp.Compare[digest.Digest])
	total.UnnamedPacks = foldSorted(total.UnnamedPacks, part.UnnamedPacks, cmp.Compare[digest.Digest])
	total.Entries = foldSorted(total.Entries, part.Entries, cmp.Compare[uint64])
	if len(part.Holdings) > 0 {
		// A change handed back before names a holding as it was then: this
		// hand-back's facts replace it.
		held := make([]ChangedHolding, 0, len(total.Holdings)+len(part.Holdings))
		older := total.Holdings
		for _, h := range part.Holdings {
			for len(older) > 0 && compareChangedHoldings(older[0].Key, h.Key) < 0 {
				held = append(held, older[0])
				older = older[1:]
			}
			if len(older) > 0 && older[0].Key == h.Key {
				older = older[1:]
			}
			held = append(held, h)
		}
		held = append(held, older...)
		total.Holdings = held
	}
	if c.changeHook != nil && (part.At != 0 || part.Saved || len(part.UnheldCandidates) > 0 || len(part.UnnamedBlobs) > 0 || len(part.UnnamedPacks) > 0) {
		c.changeHook(*part)
	}
}

// foldSorted returns a and b, each sorted and with no repeat, as one sorted
// list with none. It returns one of them when the other is empty.
func foldSorted[T any](a, b []T, compare func(T, T) int) []T {
	switch {
	case len(b) == 0:
		return a
	case len(a) == 0:
		return b
	}
	all := slices.Concat(a, b)
	slices.SortFunc(all, compare)
	return slices.CompactFunc(all, func(x, y T) bool { return compare(x, y) == 0 })
}

// stampClassMarksLocked applies the stamps of the class marks from the from'th
// (stampEntryLocked): each marked entry's own, with its cause, and, as a
// write to its class, each other entry's of its classes when the write can
// change what they borrow. A class mate's bundle reads the class only to
// borrow a stored part, so its stamp moves only when the marked entry had a
// stored part, or the write is a stored part's own; and the entries of each
// class a join brought a stored part to (markJoinLocked), applied and then
// dropped. Requires egraphMu for writing.
func (c *Cache) stampClassMarksLocked(from int) {
	marks := c.changes
	// widened has each class reached, and whether its entries' stamps moved:
	// a later mark of the class that can lend still moves them.
	var widened map[eqClassID]bool
	for i := from; i < len(marks.classes); i++ {
		id, cause := marks.classes[i], marks.causes[i]
		c.stampEntryLocked(c.resultsByID[id], cause)
		for eqID := range c.resultOutputEqClasses.All(id) {
			root := c.eqClassRootLocked(eqID)
			if root == 0 {
				continue
			}
			stamped, seen := widened[root]
			if seen && stamped {
				continue
			}
			lends := marks.lends[i]
			if seen && !lends {
				continue
			}
			if widened == nil {
				widened = map[eqClassID]bool{}
			}
			widened[root] = lends
			if !lends {
				continue
			}
			for member := range c.outputEqClassResults.All(root) {
				if member != id {
					c.stampEntryLocked(c.resultsByID[member], cause|StampViaClass)
				}
			}
		}
	}
	for _, class := range marks.joined {
		root := c.eqClassRootLocked(class)
		if root == 0 || widened[root] {
			continue
		}
		if widened == nil {
			widened = map[eqClassID]bool{}
		}
		widened[root] = true
		for member := range c.outputEqClassResults.All(root) {
			c.stampEntryLocked(c.resultsByID[member], StampJoin|StampViaClass)
		}
	}
	marks.joined = marks.joined[:0]
}

// stampPendingLocked applies, at the end of a write, or of one hold of a write,
// that hands no marks back, the stamps of the class marks it made, which a
// stored bundle's reader reads (ChangedSince): the marks stay for the next
// write that hands marks back, for the readers of the changes, but a bundle
// built in between must not read the entries as current. Requires egraphMu for
// writing.
func (c *Cache) stampPendingLocked() {
	if c.changes == nil {
		return
	}
	c.stampClassMarksLocked(c.changes.stamped)
	c.changes.stamped = len(c.changes.classes)
	c.changes.lending = nil
	// A later hold of the write walks a leaving entry's classes afresh: their
	// entries can have changed between the holds, and one walked in an
	// earlier hold must still be stamped, and named, by a later entry's
	// leaving.
	c.changes.left = nil
}

// compareChangedHoldings orders a change's holdings: by number, then cache.
// Most keys differ in their numbers, and an integer compares faster than a
// cache's name.
func compareChangedHoldings(a, b HolderKey) int {
	return cmp.Or(cmp.Compare(a.Number, b.Number), strings.Compare(string(a.Cache), string(b.Cache)))
}

// clearChangesLocked drops every mark, for a cache that has just opened: no
// reader keeps answers from before an open. Requires egraphMu for writing.
func (c *Cache) clearChangesLocked() {
	if c.changes != nil {
		// The count of hand-backs goes on: a reader orders what it learns by
		// it.
		*c.changes = changeMarks{handed: c.changes.handed}
	}
}

// handedLocked is the cache's count of hand-backs of its marks (handed): a
// read made now sees every change handed back with a count at or below it.
// 0 on an engine's own cache, which marks nothing. Requires egraphMu.
func (c *Cache) handedLocked() uint64 {
	if c.changes == nil {
		return 0
	}
	return c.changes.handed
}

// changesPendingLocked reports whether any mark waits to be handed back.
// Requires egraphMu.
func (c *Cache) changesPendingLocked() bool {
	return c.changes != nil && len(c.changes.entries)+len(c.changes.classes)+len(c.changes.holdings)+len(c.changes.named)+len(c.changes.removals) > 0
}

// stampEntryLocked records, on a blob-backed cache, that what a stored
// bundle carries of res changed at this write: res takes the next write
// count (sharedResult.changedAt), so every bundle built before it reads res
// as changed (ChangedSince). The writes that stamp are those a bundle reads:
// a class mark (markEntryClassLocked: the entry's value, record, stored
// parts or expiry, or its class's, whose parts it can borrow), a join that
// brings its class a stored part, or its own smaller class's join
// (markJoinLocked), an entry leaving its classes (markLeavingLocked), a
// kept call added
// (keepCallLocked), and a frame rewritten with a taught content digest
// (teachContentDigest). A holding added or removed, which marks its entry
// alone (markEntryLocked), doesn't: a bundle carries no holding. It is a
// no-op on any other cache, and for a nil res. Requires egraphMu for
// writing.
func (c *Cache) stampEntryLocked(res *sharedResult, cause StampCause) {
	if c.changes == nil || res == nil {
		return
	}
	c.writes++
	res.changedAt = c.writes
	res.stampCause = cause
	c.noteSavedEntryLocked(res.id)
}

// changedSinceLocked reports whether a write since position, a stored
// bundle's, changed what a stored bundle carries of res (stampEntryLocked).
// Requires egraphMu.
func (res *sharedResult) changedSinceLocked(position uint64) bool {
	return res.changedAt > position
}

// StampCause is what last changed what a stored bundle carries of an entry
// (stampEntryLocked), for a reader's diagnostics: which write it was, and,
// with StampViaClass, that the write was to another entry of its class.
type StampCause uint8

const (
	StampUnknown StampCause = iota
	StampValue
	StampUnpruneable
	StampLookupHit
	StampCallReturned
	StampReplaced
	StampJoin
	StampEdgeExpiry
	StampPartStored
	StampPartDropped
	StampPruned
	StampMergeExpiry
	StampMergeInstall
	StampMergeFailed
	StampCallExpiry
	StampLeft
	StampKeptCallNewTerm
	StampKeptCallUnsendable
	StampKeptCallsJoined
	StampFrame
	StampKeptReads

	// StampViaClass marks a stamp of a write to another entry of the
	// entry's class, widened to it.
	StampViaClass StampCause = 0x80
)

var stampCauseNames = [...]string{
	StampUnknown: "unknown", StampValue: "value", StampUnpruneable: "unpruneable", StampLookupHit: "lookup hit",
	StampCallReturned: "call returned", StampReplaced: "replaced", StampJoin: "class joined", StampEdgeExpiry: "edge expiry",
	StampPartStored: "part stored", StampPartDropped: "part dropped", StampPruned: "pruned", StampMergeExpiry: "merge expiry",
	StampMergeInstall: "merge install", StampMergeFailed: "merge failed", StampCallExpiry: "call expiry", StampLeft: "left class",
	StampKeptCallNewTerm: "kept call, new term", StampKeptCallUnsendable: "kept call, unsendable",
	StampKeptCallsJoined: "kept calls joined", StampFrame: "frame rewritten", StampKeptReads: "kept reads",
}

func (s StampCause) String() string {
	name := "unknown"
	if base := s &^ StampViaClass; int(base) < len(stampCauseNames) {
		name = stampCauseNames[base]
	}
	if s&StampViaClass != 0 {
		name += " (class)"
	}
	return name
}

// StampCauses counts, for entry numbers, the cause of each one's last stamp
// (StampCause), by name, and "gone" for an entry that is gone: a reader's
// diagnostic of why entries changed. It holds egraphMu for reading
// changedSincePiece entries at a time.
func (c *Cache) StampCauses(numbers []uint64) map[string]int {
	causes := map[string]int{}
	for start := 0; start < len(numbers); start += changedSincePiece {
		end := min(start+changedSincePiece, len(numbers))
		read := c.readGraphAs(workRemote)
		for _, number := range numbers[start:end] {
			if res := c.resultsByID[sharedResultID(number)]; res == nil {
				causes["gone"]++
			} else {
				causes[res.stampCause.String()]++
			}
		}
		read.Unlock()
	}
	return causes
}

// BundlePosition is the cache's write count (Cache.writes) now: a stored
// bundle built now would have it as its Position, and if it equals a
// bundle's Position, nothing the bundle carries has changed since.
func (c *Cache) BundlePosition() uint64 {
	read := c.readGraphAs(workRemote)
	defer read.Unlock()
	return c.writes
}

// RestoredPosition is the write count a blob-backed cache's open took back
// from its store: the count its last save read, under the same hold as each
// entry's stamp. A stored bundle built before the cache opened compares
// with ChangedSince only if its Position is at most this: one built after
// the last save, before a crash, may carry what the restore lost. It is
// read at the restore, before the cache's own work after the open, such as
// the body worker's, moves the count on (BundlePosition). Zero for a cache
// that restored nothing.
func (c *Cache) RestoredPosition() uint64 {
	read := c.readGraphAs(workRemote)
	defer read.Unlock()
	return c.restoredWrites
}

// changedSincePiece is how many entries ChangedSince reads in one hold of
// egraphMu.
const changedSincePiece = 1024

// ChangedSince reports, for each entry number, whether a write since
// position, a stored bundle's (StoredBundleResult.Position), changed what a
// stored bundle carries of the entry (stampEntryLocked), or the entry is
// gone. A position taken before a restart compares after it, as long as it
// is at most the count the open took back (RestoredPosition). It holds
// egraphMu for reading changedSincePiece entries at a time.
func (c *Cache) ChangedSince(numbers []uint64, position uint64) []bool {
	changed := make([]bool, len(numbers))
	for start := 0; start < len(numbers); start += changedSincePiece {
		end := min(start+changedSincePiece, len(numbers))
		read := c.readGraphAs(workRemote)
		for i := start; i < end; i++ {
			res := c.resultsByID[sharedResultID(numbers[i])]
			changed[i] = res == nil || res.changedSinceLocked(position)
		}
		read.Unlock()
	}
	return changed
}
