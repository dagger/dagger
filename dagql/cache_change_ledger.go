package dagql

import (
	"maps"
	"slices"
	"strings"
)

// A write names a class's entries for a part only when it can raise or lower
// the class's state for the part, or bring sooner the moment that state can
// next change by time alone. A reader keeps, for a part, the state and the
// latest expiry among the unexpired holders in that state (AvailablePart):
// the answer stands until then, whoever comes or goes in between, as long as
// no write raises or lowers the state or brings that moment sooner. So a
// write takes what an entry held before it changed it, and what it holds
// after, and names the entry's class mates only for a part where
//
//   - the entry holds the part in a higher state than before, and no other
//     member of its class held it in that state or higher before the write (an
//     addition), or
//   - the entry held the part in a state and until a moment that no member of
//     its class holds now, the entry included, in a higher state, or in that
//     state until that moment or later (a removal).
//
// An addition is decided as the write makes it, against the members that
// hold the part then: those the same write added earlier named the class
// themselves, or were settled by members that held it. It names the class for
// the part and the state, and the hand-back names the class's members whose
// own answer for the part is below that state. A member's own answer is what
// heldPartLocked counts for the entry asked: its own stored copy while it has
// not expired, and its own record's mark that the part is absent, with or
// without a value, expired or not. No holder added to its class changes it.
//
// That matters because the rule that finds a holder counts a member only
// while it has a value and has not expired, so it finds none where members'
// records mark the part absent and the write is still giving them fresh
// values, or fresh expiries. A merge that replaces a class's expired entries
// in place finds none at the first it replaces, and a class named while it
// was small names the members of the class it joins, when its name goes to
// their root (rootLedgerClassesLocked). Each of them answers absent from its
// own mark the whole time, so naming the class whole names hundreds of entries
// whose answers stand. A class that a removal names stays named whole.
//
// A join and an upload's start are additions of the same kind, and name the
// same members: a join names the larger side's members whose own answer for a
// part the smaller side raises is below the state it holds it in
// (joinRaisedLocked), and an upload's start, which the entry that starts it
// is named for as before, names the members whose own answer for the part is
// below uploading (classChangeLocked). So every addition names only the
// members whose own answer is below. The smaller side of a join, whose size
// bounds what naming it costs, is named as before, and so is an upload's end.
//
// A removal is decided when the marks are handed back, against the members
// that hold the part then, so that two entries a write removes can't settle
// each other, and so that a hold of another write between two holds of a
// prune finds the members that remain at its own end: the removal records the
// part, its state and its expiry before the entry changes.

// holderPart is a part an entry holds for its class mates' answers, in the
// state its class mates read it in, until expires (0: never).
type holderPart struct {
	key     string
	state   PartAvailabilityState
	expires int64
}

// holderSnapshot is what an entry holds for its class mates' answers at a
// moment: the parts it stores, or its record marks absent, while it has a
// value and has not expired (heldPartLocked). Taken before a write changes
// the entry, and again after.
type holderSnapshot struct {
	// now is the cache's clock when the snapshot was taken, 0 if the entry
	// held nothing to judge by it.
	now   int64
	parts []holderPart
}

// rank orders the states an answer takes: stored, absent, uploading,
// unavailable.
func (s PartAvailabilityState) rank() int {
	switch s {
	case PartStored:
		return 3
	case PartAbsent:
		return 2
	case PartUploading:
		return 1
	}
	return 0
}

// endsSooner reports whether the expiry a, 0 for never, comes before b.
func endsSooner(a, b int64) bool {
	return a != 0 && (b == 0 || a < b)
}

// holderBeforeLocked is what res holds, before a write changes it, for
// holderChangedLocked to compare. It is empty on a cache that marks nothing,
// and for an entry that holds nothing. Requires egraphMu.
func (c *Cache) holderBeforeLocked(res *sharedResult) holderSnapshot {
	if c.changes == nil || res == nil {
		return holderSnapshot{}
	}
	return c.holderSnapshotLocked(res, 0)
}

// holderSnapshotLocked is what res holds at now, read from the cache's clock
// if now is 0 and res holds anything. Requires egraphMu.
func (c *Cache) holderSnapshotLocked(res *sharedResult, now int64) holderSnapshot {
	declared := res.declaredPartsLocked()
	if len(res.storedParts) == 0 && len(declared) == 0 {
		return holderSnapshot{now: now}
	}
	if now == 0 {
		now = c.clockNow().Unix()
	}
	snap := holderSnapshot{now: now}
	if c.resultExpiredAtLocked(res, now) || res.noValueLocked() {
		return snap
	}
	snap.parts = make([]holderPart, 0, len(res.storedParts)+len(declared))
	for _, part := range res.storedParts {
		snap.parts = append(snap.parts, holderPart{key: part.key, state: PartStored, expires: res.expiresAtUnix})
	}
	stored := len(snap.parts)
	for _, part := range declared {
		if part.state == "absent" {
			snap.parts = append(snap.parts, holderPart{key: part.key, state: PartAbsent, expires: res.expiresAtUnix})
		}
	}
	if len(snap.parts) > stored {
		// A part both stored and marked absent is held as stored.
		slices.SortStableFunc(snap.parts, func(a, b holderPart) int { return strings.Compare(a.key, b.key) })
		snap.parts = slices.CompactFunc(snap.parts, func(a, b holderPart) bool { return a.key == b.key })
	}
	return snap
}

// holderChangedLocked notes what a write that changed what res holds, from
// before to now, changes for res's class mates: for each part it holds in a
// higher state than before, whether its classes' other members already hold
// it in that state or higher (an addition), and for each part it held in a
// state and until a moment that it no longer holds, the removal, to check
// when the marks are handed back. res's own answers are named by its own
// mark. Requires egraphMu.
func (c *Cache) holderChangedLocked(res *sharedResult, before holderSnapshot) {
	if c.changes == nil || res == nil {
		return
	}
	after := c.holderSnapshotLocked(res, before.now)
	if len(before.parts) == 0 && len(after.parts) == 0 {
		return
	}
	var roots []eqClassID
	gotRoots := false
	classes := func() []eqClassID {
		if !gotRoots {
			roots, gotRoots = slices.Collect(maps.Keys(c.outputEqClassRootsLocked(res.id))), true
		}
		return roots
	}
	remove := func(p holderPart) {
		if len(classes()) > 0 {
			c.changes.removals = append(c.changes.removals, holderRemoval{roots: roots, key: p.key, state: p.state, expires: p.expires})
		}
	}
	add := func(p holderPart) {
		for _, root := range classes() {
			c.nameClassUnlessHeldLocked(root, res.id, p.key, p.state, after.now)
		}
	}
	i, j := 0, 0
	for i < len(before.parts) || j < len(after.parts) {
		switch {
		case j == len(after.parts) || i < len(before.parts) && before.parts[i].key < after.parts[j].key:
			remove(before.parts[i])
			i++
		case i == len(before.parts) || after.parts[j].key < before.parts[i].key:
			add(after.parts[j])
			j++
		default:
			was, is := before.parts[i], after.parts[j]
			switch {
			case is.state.rank() > was.state.rank():
				add(is)
			case is.state.rank() < was.state.rank() || endsSooner(is.expires, was.expires):
				remove(was)
			}
			i++
			j++
		}
	}
}

// setExpiryLocked sets res's expiry to expires (0: never), naming what the
// change makes for res's class mates: a holder that expires sooner is a
// removal, and one that was expired and is not any more, an addition.
// Requires egraphMu.
func (c *Cache) setExpiryLocked(res *sharedResult, expires int64) {
	if res.expiresAtUnix == expires {
		return
	}
	before := c.holderBeforeLocked(res)
	res.expiresAtUnix = expires
	c.holderChangedLocked(res, before)
}

// holderInsertedLocked names the class rooted at root for each part res holds
// that no other member of the class holds in that state or higher, as res
// enters it: its stored copies, its record's absent marks, and an upload in
// progress for it, and names the entry itself. Requires egraphMu.
func (c *Cache) holderInsertedLocked(res *sharedResult, root eqClassID) {
	if c.changes == nil || res == nil {
		return
	}
	// The entry answers from the class's holders now: its own answers may
	// change, whatever it holds.
	c.changes.entries = append(c.changes.entries, res.id)
	snap := c.holderSnapshotLocked(res, 0)
	for _, part := range snap.parts {
		c.nameClassUnlessHeldLocked(root, res.id, part.key, part.state, snap.now)
	}
	c.uploadsMu.Lock()
	var uploads []string
	for key, n := range c.uploads[res.id] {
		if n > 0 {
			uploads = append(uploads, key)
		}
	}
	c.uploadsMu.Unlock()
	if len(uploads) > 0 && snap.now == 0 {
		snap.now = c.clockNow().Unix()
	}
	for _, key := range uploads {
		c.nameClassUnlessHeldLocked(root, res.id, key, PartUploading, snap.now)
	}
}

// rootLedgerClassesLocked moves the classes the ledger keeps (changeMarks.named
// and the roots of each holderRemoval) to the roots they were joined into, while
// the parents still lead there, and forgets one that nothing uses, as
// freeEndedEqClassesLocked does for the joins (changeMarks.joined): the ledger
// keeps class numbers across holds of the cache until its marks are handed back,
// and a class that ended is freed, and its number taken by another. It is
// needed only when a class ended since the last. Requires egraphMu for writing.
func (c *Cache) rootLedgerClassesLocked() {
	marks := c.changes
	if len(c.endedEqClasses) == 0 {
		return
	}
	if len(marks.named) > 0 {
		rooted := make(map[eqClassID]*namedClass, len(marks.named))
		for id, named := range marks.named {
			if root := c.findEqClassLocked(id); root != 0 && c.egraphUses[root] > 0 {
				if joined := rooted[root]; joined != nil {
					joined.merge(named)
				} else {
					rooted[root] = named
				}
			}
		}
		marks.named = rooted
	}
	for _, removal := range marks.removals {
		// The removals of one entry share their roots, and moving a root to
		// its root again changes nothing: a class gone becomes 0, which the
		// hand-back skips.
		for i, id := range removal.roots {
			root := c.findEqClassLocked(id)
			if root != 0 && c.egraphUses[root] == 0 {
				root = 0
			}
			removal.roots[i] = root
		}
	}
}

// holderLeavingLocked records, as res leaves its classes, the removal of each
// part it holds: the stored copies it keeps, the marks of its record, and an
// upload in progress for it (StartPartUploads), which its class mates counted
// while it was among them. Called before it leaves. Requires egraphMu.
func (c *Cache) holderLeavingLocked(res *sharedResult) {
	if c.changes == nil || res == nil {
		return
	}
	roots := slices.Collect(maps.Keys(c.outputEqClassRootsLocked(res.id)))
	if len(roots) == 0 {
		return
	}
	for _, part := range c.holderSnapshotLocked(res, 0).parts {
		c.changes.removals = append(c.changes.removals, holderRemoval{roots: roots, key: part.key, state: part.state, expires: part.expires})
	}
	c.uploadsMu.Lock()
	for key, n := range c.uploads[res.id] {
		if n > 0 {
			c.changes.removals = append(c.changes.removals, holderRemoval{roots: roots, key: key, state: PartUploading})
		}
	}
	c.uploadsMu.Unlock()
}

// holderRemoval is a part an entry held, in a state and until expires (0:
// never), before a write took it, and the classes, by a root of each, whose
// members counted it.
type holderRemoval struct {
	roots   []eqClassID
	key     string
	state   PartAvailabilityState
	expires int64
}

// namedPart is a part a write added a holder of, and the state it holds it in.
type namedPart struct {
	key   string
	state PartAvailabilityState
}

// namedClass is why the ledger names a class: the parts, each in the highest
// state a write added it in, whose addition names the class's members that
// answer for the part below that state (answersBelowLocked), or, if whole, a
// removal that no member that remains settles, which names every member.
type namedClass struct {
	whole bool
	parts []namedPart
}

// covers reports whether the class is already named for key in state: every
// member is named, or a part in that state or higher is.
func (n *namedClass) covers(key string, state PartAvailabilityState) bool {
	if n == nil {
		return false
	}
	if n.whole {
		return true
	}
	for _, part := range n.parts {
		if part.key == key && part.state.rank() >= state.rank() {
			return true
		}
	}
	return false
}

// add names the class for key in state, which covers does not yet find.
func (n *namedClass) add(key string, state PartAvailabilityState) {
	for i := range n.parts {
		if n.parts[i].key == key {
			n.parts[i].state = state
			return
		}
	}
	n.parts = append(n.parts, namedPart{key: key, state: state})
}

// merge names the class for all that other names it for, as two classes that
// joined are named for what each was.
func (n *namedClass) merge(other *namedClass) {
	if other.whole {
		n.whole, n.parts = true, nil
		return
	}
	if n.whole {
		return
	}
	for _, part := range other.parts {
		if !n.covers(part.key, part.state) {
			n.add(part.key, part.state)
		}
	}
}

// nameClassUnlessHeldLocked names the class rooted at root for a write that
// gave the entry except the part key in state, unless another member of the
// class already holds the part in that state or higher, then: a member that
// has a value, and has not expired. An upload in progress holds a part
// in the state uploading. The hand-back names the members whose own answers
// the addition can change (nameLedgerLocked). Requires egraphMu.
func (c *Cache) nameClassUnlessHeldLocked(root eqClassID, except sharedResultID, key string, state PartAvailabilityState, now int64) {
	named := c.changes.named[root]
	if named.covers(key, state) {
		return
	}
	if state == PartUploading {
		c.uploadsMu.Lock()
		defer c.uploadsMu.Unlock()
	}
	if c.classHoldsLocked(root, except, key, state, now) {
		return
	}
	if named == nil {
		if c.changes.named == nil {
			c.changes.named = map[eqClassID]*namedClass{}
		}
		named = &namedClass{}
		c.changes.named[root] = named
	}
	named.add(key, state)
}

// classHoldsLocked reports whether a member of the class rooted at root, but
// except, holds the part key in state or higher at now (memberHoldsLocked).
// Requires egraphMu, and uploadsMu if state is uploading.
func (c *Cache) classHoldsLocked(root eqClassID, except sharedResultID, key string, state PartAvailabilityState, now int64) bool {
	for id := range c.outputEqClassResults.All(root) {
		if id == except {
			continue
		}
		if held, _, ok := c.memberHoldsLocked(id, key, now, state == PartUploading); ok && held.rank() >= state.rank() {
			return true
		}
	}
	return false
}

// joinRaisedLocked returns the parts that a join of the small side's entries to
// the large side's raises for the large side, each in the state the small side
// holds it in: a part the small side holds that none of the large side's
// entries holds in the same state or higher. It returns none where the join
// raises nothing, and with them the cache's clock it judged the members at. It
// reads the large side only until each of the small side's parts is held there,
// so a class of entries that hold what a new entry holds costs the entries read
// before one does. Requires egraphMu.
func (c *Cache) joinRaisedLocked(small, large idMembers[sharedResultID]) ([]namedPart, int64) {
	now := int64(0)
	needs := map[string]PartAvailabilityState{}
	need := func(key string, state PartAvailabilityState) {
		if held, ok := needs[key]; !ok || state.rank() > held.rank() {
			needs[key] = state
		}
	}
	for id := range small.All() {
		res := c.resultsByID[id]
		if res == nil {
			continue
		}
		snap := c.holderSnapshotLocked(res, now)
		now = snap.now
		for _, part := range snap.parts {
			need(part.key, part.state)
		}
	}
	c.uploadsMu.Lock()
	defer c.uploadsMu.Unlock()
	for id := range small.All() {
		for key, n := range c.uploads[id] {
			if n > 0 {
				need(key, PartUploading)
			}
		}
	}
	if len(needs) == 0 {
		return nil, now
	}
	if now == 0 {
		now = c.clockNow().Unix()
	}
	for id := range large.All() {
		for key, state := range needs {
			if held, _, ok := c.memberHoldsLocked(id, key, now, state == PartUploading); ok && held.rank() >= state.rank() {
				delete(needs, key)
			}
		}
		if len(needs) == 0 {
			return nil, now
		}
	}
	raised := make([]namedPart, 0, len(needs))
	for key, state := range needs {
		raised = append(raised, namedPart{key: key, state: state})
	}
	slices.SortFunc(raised, func(a, b namedPart) int { return strings.Compare(a.key, b.key) })
	return raised, now
}

// uploadSettledLocked reports whether the answer of every class of res for the
// part key stays what it was, as an upload of it starts or ends for res: a
// member of each class holds the part in state or higher, which is absent for a
// start, as the upload it counts is not to count for itself, and uploading for
// an end, so that another upload of it in progress settles it too. Requires
// egraphMu and uploadsMu.
func (c *Cache) uploadSettledLocked(res *sharedResult, key string, state PartAvailabilityState, now int64) bool {
	settled := false
	for root := range c.outputEqClassRootsLocked(res.id) {
		if !c.classHoldsLocked(root, 0, key, state, now) {
			return false
		}
		settled = true
	}
	return settled
}

// memberHoldsLocked is the state in which the entry id holds the part key for
// its class mates, and until when (0: never): stored, or marked absent, while
// it has a value and has not expired at now, or uploading if withUploads and
// an upload of it is in progress, which counts whether or not it has expired.
// Requires egraphMu, and uploadsMu if withUploads.
func (c *Cache) memberHoldsLocked(id sharedResultID, key string, now int64, withUploads bool) (PartAvailabilityState, int64, bool) {
	res := c.resultsByID[id]
	if res == nil {
		return PartUnavailable, 0, false
	}
	state, expires, ok := PartUnavailable, int64(0), false
	switch {
	case res.storedParts.has(key) && !c.resultExpiredAtLocked(res, now) && !res.noValueLocked():
		state, expires, ok = PartStored, res.expiresAtUnix, true
	case res.marksAbsentLocked(func(k string) bool { return k == key }) && !c.resultExpiredAtLocked(res, now) && !res.noValueLocked():
		state, expires, ok = PartAbsent, res.expiresAtUnix, true
	case withUploads && c.uploads[id][key] > 0:
		state, expires, ok = PartUploading, 0, true
	}
	return state, expires, ok
}

// strongestHolder is the strongest way the members of a class held a part
// that a read of them found: the highest state, and in it until when, the
// latest expiry, or never.
type strongestHolder struct {
	state  PartAvailabilityState
	found  bool
	never  bool
	latest int64
}

func (s *strongestHolder) add(state PartAvailabilityState, expires int64) {
	switch {
	case !s.found || state.rank() > s.state.rank():
		*s = strongestHolder{state: state, found: true, never: expires == 0, latest: expires}
	case state == s.state:
		s.never = s.never || expires == 0
		s.latest = max(s.latest, expires)
	}
}

// settles reports whether the way the members held the part makes a removal
// of a holder in state, until expires, change no answer: they hold it in a
// higher state, or in that state until the same moment or later.
func (s strongestHolder) settles(state PartAvailabilityState, expires int64) bool {
	switch {
	case !s.found:
		return false
	case s.state.rank() > state.rank():
		return true
	case s.state != state:
		return false
	}
	return s.never || expires != 0 && s.latest >= expires
}

// classPart is a part of a class, for a hand-back's memo of the strongest
// holders it found.
type classPart struct {
	root eqClassID
	key  string
}

// nameLedgerLocked names, into change, the entries of every class a write
// named for an addition no member held (holderChangedLocked), and of every
// class that holds no part to settle a removal a write took (holderRemoval),
// as the members hold it now, at the cache's clock. Requires egraphMu.
func (c *Cache) nameLedgerLocked(change *RemoteChange) {
	marks := c.changes
	if len(marks.named) == 0 && len(marks.removals) == 0 {
		return
	}
	named := marks.named
	marks.named = nil
	if len(marks.removals) > 0 {
		now := c.clockNow().Unix()
		var strongest map[classPart]*strongestHolder
		// An upload in progress is counted under uploadsMu: held for the
		// removals only if one is an upload's.
		if slices.ContainsFunc(marks.removals, func(r holderRemoval) bool { return r.state == PartUploading }) {
			c.uploadsMu.Lock()
			defer c.uploadsMu.Unlock()
		}
		for _, removal := range marks.removals {
			for _, r := range removal.roots {
				root := c.eqClassRootLocked(r)
				if root == 0 {
					continue
				}
				if n := named[root]; n != nil && n.whole {
					continue
				}
				key := classPart{root: root, key: removal.key}
				best := strongest[key]
				if best == nil {
					if strongest == nil {
						strongest = map[classPart]*strongestHolder{}
					}
					best = &strongestHolder{}
					strongest[key] = best
				}
				if best.settles(removal.state, removal.expires) {
					continue
				}
				settled := false
				for id := range c.outputEqClassResults.All(root) {
					if state, expires, ok := c.memberHoldsLocked(id, removal.key, now, removal.state == PartUploading); ok {
						best.add(state, expires)
						if best.settles(removal.state, removal.expires) {
							settled = true
							break
						}
					}
				}
				if !settled {
					if named == nil {
						named = map[eqClassID]*namedClass{}
					}
					n := named[root]
					if n == nil {
						n = &namedClass{}
						named[root] = n
					}
					n.whole, n.parts = true, nil
				}
			}
		}
		// The removals' roots and keys are let go with them, not held by the
		// backing array until the next prune fills it.
		clear(marks.removals)
		marks.removals = marks.removals[:0]
	}
	// A class is walked once, though two numbers named it may have joined
	// into one root since.
	classes := make(map[eqClassID]*namedClass, len(named))
	for r, n := range named {
		root := c.eqClassRootLocked(r)
		if root == 0 {
			continue
		}
		if joined := classes[root]; joined != nil {
			joined.merge(n)
		} else {
			classes[root] = n
		}
	}
	var now int64
	for root, n := range classes {
		if !n.whole && now == 0 {
			now = c.clockNow().Unix()
		}
		for member := range c.outputEqClassResults.All(root) {
			if n.whole || c.answersBelowLocked(member, n.parts, now) {
				change.Entries = append(change.Entries, uint64(member))
			}
		}
	}
}

// answersBelowLocked reports whether the entry id answers for itself, for any
// of the parts, in a state below the part's: what heldPartLocked counts for
// the entry asked, before any other member of its classes: its own stored
// copy while it has not expired, which no state is above, and its own
// record's mark that the part is absent, with or without a value and expired
// or not. An entry that answers at or above the state in its own right
// answers so whoever is added to its class, so an addition changes nothing it
// keeps. Requires egraphMu.
func (c *Cache) answersBelowLocked(id sharedResultID, parts []namedPart, now int64) bool {
	res := c.resultsByID[id]
	if res == nil {
		return true
	}
	for _, part := range parts {
		if res.storedParts.has(part.key) && !c.resultExpiredAtLocked(res, now) {
			continue
		}
		if part.state != PartStored && res.marksAbsentLocked(func(k string) bool { return k == part.key }) {
			continue
		}
		return true
	}
	return false
}
