package dagql

import (
	"context"
	"fmt"
	"iter"
	"math"
	"slices"
	"strings"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/dagql/egraph"
	"github.com/opencontainers/go-digest"
)

// The cache's e-graph is an egraph.Graph: which digests are equal, which calls
// gave which class, and which entries a digest finds. This file is what the rest
// of the cache asks of it and tells it. egraphMu guards it: what is told needs
// it for writing, and what is asked for reading.
//
// A class's number names it until the class is joined into another or goes, and
// can name another after that. What keeps one beyond that has the class stay
// with a pin (cache_reads.go).

// eqClassID is a class's number, and egraphTermID a term's. 0 is none.
type (
	eqClassID    = egraph.Class
	egraphTermID = egraph.TermID
)

// graphEntryLocked is what the e-graph is told of an entry. The graph asks only
// when an entry leaves a class whether another can still be used, so it is told
// again then (leaveGraphLocked), and not whenever that changes. Requires
// egraphMu.
func graphEntryLocked(res *sharedResult, nowUnix int64) egraph.Entry {
	entry := egraph.Entry{ID: egraph.EntryID(res.id), Value: egraph.TillUnix(res.expiresAtUnix)}
	if res.hasUnexpiredHoldingLocked(nowUnix) {
		entry.Held = egraph.Never
	}
	return entry
}

// graphCall is a call as the e-graph is told it. Its extra digests find the
// value it gave, and are of that value but for those that only find it
// (findsOnly). So is its key, unless the call differs: unless it, or the step
// that made the value, can give another (callCanDifferLocked).
func graphCall(key digest.Digest, extras []call.ExtraDigest, self digest.Digest, inputs []digest.Digest, provenance []egraphInputProvenanceKind, differs bool) *egraph.Call {
	out := &egraph.Call{Key: key, Self: self, Differs: differs}
	for _, extra := range extras {
		if extra.Digest == "" {
			continue
		}
		out.Finds = append(out.Finds, extra.Digest)
		if !findsOnly(extras, extra.Digest) {
			out.Equal = append(out.Equal, egraph.Labeled{Digest: extra.Digest, Label: extra.Label})
		}
	}
	for i, input := range inputs {
		result := i < len(provenance) && provenance[i] == egraphInputProvenanceKindResult
		out.Inputs = append(out.Inputs, egraph.Input{Digest: input, Result: result})
	}
	return out
}

// teachGraphLocked tells the e-graph of a call that gave res, and reports
// whether it knew less than that. Requires egraphMu for writing.
func (c *Cache) teachGraphLocked(ctx context.Context, res *sharedResult, call *egraph.Call) bool {
	c.initEgraphLocked()
	id, nowUnix := egraph.EntryID(res.id), c.clockNow().Unix()
	c.graph.PutEntry(graphEntryLocked(res, nowUnix))
	learned := c.graph.Teach(id, call, nowUnix)
	c.settleGraphLocked(ctx)
	return learned
}

// settleGraphLocked does what follows from classes that were joined: the calls
// that are now of equal inputs, and can differ, take the run of one of them
// (cache_run_adoption.go), which joins the classes of what they gave, until
// there are none, and the read index follows the classes. Whatever can join
// classes ends with it. Requires egraphMu for writing.
func (c *Cache) settleGraphLocked(ctx context.Context) {
	c.settleRunsLocked(ctx, c.graph.TakeCollided())
}

// settleRunsLocked is settleGraphLocked with the terms of the calls that may
// take a run to begin with.
func (c *Cache) settleRunsLocked(ctx context.Context, terms []egraphTermID) {
	var adopted []*sharedResult
	for len(terms) > 0 {
		// Only Join writes to the graph here, so what TakeCollided returned
		// still names terms.
		for _, term := range terms {
			adopted = append(adopted, c.adoptRunsLocked(ctx, term)...)
		}
		terms = c.graph.TakeCollided()
	}
	nowUnix := c.clockNow().Unix()
	for _, res := range adopted {
		c.graph.Teach(egraph.EntryID(res.id), &egraph.Call{Own: true, Value: res.storedValue()}, nowUnix)
	}
	c.rekeyReadTermsLocked()
}

// postKeyLocked has the digest of a call that res answers find it, after every
// answer that it found before. Requires egraphMu for writing.
func (c *Cache) postKeyLocked(ctx context.Context, res *sharedResult, key digest.Digest) {
	if key != "" {
		c.teachGraphLocked(ctx, res, &egraph.Call{Finds: []digest.Digest{key}})
	}
}

// pinDigestsLocked has the classes of digests stay until they are unpinned
// (unpinLocked), so that something can be told that uses them. Requires egraphMu
// for writing.
func (c *Cache) pinDigestsLocked(ctx context.Context, digests []string) egraph.PinID {
	c.initEgraphLocked()
	names := make([]digest.Digest, len(digests))
	for i, dig := range digests {
		names[i] = digest.Digest(dig)
	}
	pin := c.graph.Pin(names, c.clockNow().Unix())
	c.settleGraphLocked(ctx)
	return pin
}

// pinEqualDigestsLocked is pinDigestsLocked for digests that another cache has
// in one class, which are in one here from then on. pinnedClassesLocked has its
// number, once all that is to be equal is. Requires egraphMu for writing.
func (c *Cache) pinEqualDigestsLocked(ctx context.Context, digests []string) egraph.PinID {
	pin, nowUnix := c.pinDigestsLocked(ctx, digests), c.clockNow().Unix()
	for i := 1; i < len(digests); i++ {
		c.graph.Join(digest.Digest(digests[0]), digest.Digest(digests[i]), nowUnix)
	}
	c.settleGraphLocked(ctx)
	return pin
}

// pinnedClassesLocked are the classes of pins that each have digests of one
// class. Requires egraphMu.
func (c *Cache) pinnedClassesLocked(pins []egraph.PinID) []eqClassID {
	classes := make([]eqClassID, len(pins))
	for i, pin := range pins {
		classes[i] = c.graph.Pinned(pin, nil)[0]
	}
	return classes
}

func (c *Cache) unpinLocked(pins ...egraph.PinID) {
	for _, pin := range pins {
		if c.graphLoad != nil {
			c.graphLoad.Unpin(pin)
		} else {
			c.graph.Unpin(pin)
		}
	}
}

// leaveGraphLocked takes an entry out of the e-graph. If that leaves its class
// with no entry that can be used, the terms that gave the class go, and with
// them the classes that nothing uses then. Requires egraphMu for writing.
func (c *Cache) leaveGraphLocked(res *sharedResult) {
	nowUnix := c.clockNow().Unix()
	c.tellClassLocked(res, nowUnix)
	c.graph.RemoveEntry(egraph.EntryID(res.id), nowUnix)
}

// leaveClassLocked takes an entry whose value another run's is replacing out of
// the class of the old one, and drops what found it but the calls it is the
// current entry of. Requires egraphMu for writing.
func (c *Cache) leaveClassLocked(res *sharedResult) {
	nowUnix := c.clockNow().Unix()
	c.tellClassLocked(res, nowUnix)
	c.graph.LeaveClass(egraph.EntryID(res.id), nowUnix)
}

// tellClassLocked tells the e-graph again of the entries in the class of res,
// which is about to leave it, until one of them can be used: the graph asks then,
// and has what it was told last. Requires egraphMu for writing.
func (c *Cache) tellClassLocked(res *sharedResult, nowUnix int64) {
	id := egraph.EntryID(res.id)
	for member := range c.graph.Entries(c.graph.ClassOf(id)) {
		other := c.resultsByID[sharedResultID(member)]
		if member == id || other == nil {
			continue
		}
		entry := graphEntryLocked(other, nowUnix)
		c.graph.PutEntry(entry)
		if entry.LiveAt(nowUnix) {
			break
		}
	}
}

// maybeResetEgraphLocked begins the e-graph and its indexes anew once they are
// empty, which gives back the memory of the most they held.
func (c *Cache) maybeResetEgraphLocked() {
	// Not while a save reads the store, for that starts class and term numbers
	// again.
	if len(c.resultsByID) != 0 || !c.graph.Empty() || c.savingLocked() {
		return
	}
	// The next save is still to be told what went, where that is noted.
	c.persistNotes = c.takePersistNotesLocked()
	c.graph = egraph.Graph{}
	c.reads = readIndex{}
	c.resultsByID = nil
	c.lackingParts = nil
	c.awaitingFiles = nil
	c.observedByResult = nil
	c.observedByKey = nil
	for name, list := range c.observedLists {
		if list.captured.Load() {
			c.dropObservedListLocked(name)
		}
	}
	c.observedLists = nil
	c.observedBytes = 0
	// persistedEdgesByResult and observedListsDropped are not released here, so
	// they keep their counts: the keys of what left are deleted from them, and
	// each map still holds the tables it grew to.
	c.graphSlack = graphMapSlack{
		persistedEdgesByResult: c.graphSlack.persistedEdgesByResult,
		observedListsDropped:   c.graphSlack.observedListsDropped,
	}
	c.resultPayloadBytes.Store(0)
	c.resultFrameBytes.Store(0)
	c.resetChargesLocked()
	// nextSharedResultID deliberately survives the reset: numeric result IDs
	// must be engine-lifetime unique because they outlive this index (session
	// records, dependency edges, persisted rows, results held by in-flight
	// callers). Recycling a number could alias two different results. Class
	// and term numbers never leave what is cleared above, so theirs can start
	// again. Import seeds nextSharedResultID past the highest persisted ID at
	// startup for the same reason.
}

func (c *Cache) initEgraphLocked() {
	if testPersistNotesAlways {
		c.graph.NoteChanges()
	}
	if c.resultsByID == nil {
		c.resultsByID = make(map[sharedResultID]*sharedResult)
	}
	c.nextSharedResultID.CompareAndSwap(0, 1)
}

// classOfDigestLocked returns the class of a digest, or 0 for one that is in
// none.
func (c *Cache) classOfDigestLocked(dig string) eqClassID {
	return c.graph.Find(digest.Digest(dig))
}

// classOfEntryLocked returns the class of an entry, or 0 for one that nothing
// was told of.
func (c *Cache) classOfEntryLocked(id sharedResultID) eqClassID {
	return c.graph.ClassOf(egraph.EntryID(id))
}

// sharesClassLocked reports whether two entries are in one class, and so hold one
// value.
func (c *Cache) sharesClassLocked(a, b sharedResultID) bool {
	class := c.classOfEntryLocked(a)
	return class != 0 && class == c.classOfEntryLocked(b)
}

// classMembersLocked yields the entries of the class of an entry, itself
// included, in no order.
func (c *Cache) classMembersLocked(id sharedResultID) iter.Seq[sharedResultID] {
	return c.entriesOfClassLocked(c.classOfEntryLocked(id))
}

// entriesOfClassLocked yields the numbers of a class's entries, in no order.
func (c *Cache) entriesOfClassLocked(class eqClassID) iter.Seq[sharedResultID] {
	return func(yield func(sharedResultID) bool) {
		for id := range c.graph.Entries(class) {
			if !yield(sharedResultID(id)) {
				return
			}
		}
	}
}

// digestsOfClassLocked yields a class's digests, in no order.
func (c *Cache) digestsOfClassLocked(class eqClassID) iter.Seq[string] {
	return func(yield func(string) bool) {
		for dig := range c.graph.Digests(class) {
			if !yield(dig.String()) {
				return
			}
		}
	}
}

// labeledDigestsOfClassLocked returns the digests of a class that calls gave
// with a label.
func (c *Cache) labeledDigestsOfClassLocked(class eqClassID) (labeled []call.ExtraDigest) {
	for extra := range c.graph.Labeled(class) {
		labeled = append(labeled, call.ExtraDigest(extra))
	}
	return labeled
}

// termsOfClassLocked yields the terms whose output is in a class.
func (c *Cache) termsOfClassLocked(class eqClassID) iter.Seq[egraph.TermInfo] {
	return func(yield func(egraph.TermInfo) bool) {
		for id := range c.graph.Terms(class) {
			if term, ok := c.graph.ReadTerm(id); ok && !yield(term) {
				return
			}
		}
	}
}

// classesOfTermLocked returns the classes that calls with a self digest over
// inputs equal to these gave. missing is the first input that is in no class,
// or -1.
func (c *Cache) classesOfTermLocked(self digest.Digest, inputs []digest.Digest) (classes []eqClassID, missing int) {
	return c.graph.Term(self, inputs, c.clockNow().Unix())
}

// termInputClassesLocked resolves a term's input digests to their classes, as
// the structural lookup matches them. missing is the index of the first input
// that is in no class, with the classes before it resolved, or -1 when every
// input resolves. Requires egraphMu.
func (c *Cache) termInputClassesLocked(inputDigests []digest.Digest) (ids []eqClassID, missing int) {
	ids = make([]eqClassID, len(inputDigests))
	for i, dig := range inputDigests {
		if ids[i] = c.graph.Find(dig); ids[i] == 0 {
			return ids, i
		}
	}
	return ids, -1
}

// digestsFindingEntryLocked returns the digests an entry is posted under, in no
// order. Those of its class find it too.
func (c *Cache) digestsFindingEntryLocked(id sharedResultID) (digests []string) {
	for posting := range c.graph.Postings(egraph.EntryID(id)) {
		digests = append(digests, posting.Digest.String())
	}
	return digests
}

// digestFindsLocked reports whether a digest finds an entry.
func (c *Cache) digestFindsLocked(dig digest.Digest, id sharedResultID, nowUnix int64) bool {
	if class := c.graph.Find(dig); class != 0 && class == c.classOfEntryLocked(id) {
		return true
	}
	for found, posted := range c.graph.Lookup(dig, nowUnix) {
		if !posted {
			break
		}
		if sharedResultID(found) == id {
			return true
		}
	}
	return false
}

// currentKeysLocked returns the keys of the calls an entry is the current one of
// (cache_current_entry.go), in no order.
func (c *Cache) currentKeysLocked(id sharedResultID) (keys []digest.Digest) {
	for posting := range c.graph.Postings(egraph.EntryID(id)) {
		if posting.Current {
			keys = append(keys, posting.Digest)
		}
	}
	return keys
}

// What a saved posting begins with, before a "=", where the entry is the current
// one of the call, where the call made the entry's value, and where the digest
// finds the entry before any other.
const (
	savedPostingCurrent = "c"
	savedPostingOwn     = "o"
	savedPostingFirst   = "f"
)

// savedPostingsLocked are the postings of an entry as the store has them, a
// space between each: those that its class doesn't say, since it doesn't have
// the digest, or since the posting says more than that the digest finds the
// entry. The first posting of each digest is among them, so a call is answered
// after a restart with the result that answered it before, and not with an equal
// one. That holds while the entry is there and the session may use it: the store
// has no order for the others, so the next one is then the one with the lowest
// number.
func (c *Cache) savedPostingsLocked(id sharedResultID) string {
	var saved []string
	for posting := range c.graph.Postings(egraph.EntryID(id)) {
		says := ""
		if posting.Current {
			says += savedPostingCurrent
		}
		if posting.Own {
			says += savedPostingOwn
		}
		if posting.First {
			says += savedPostingFirst
		}
		switch {
		case says != "":
			saved = append(saved, says+"="+posting.Digest.String())
		case posting.Loose:
			saved = append(saved, posting.Digest.String())
		}
	}
	// The graph has them in no order, and a save compares the text.
	slices.Sort(saved)
	return strings.Join(saved, " ")
}

// restorePostingsLocked gives an entry the postings that savedPostingsLocked
// wrote.
func (c *Cache) restorePostingsLocked(res *sharedResult, saved string) error {
	nowUnix := c.clockNow().Unix()
	c.graph.PutEntry(graphEntryLocked(res, nowUnix))
	for _, text := range strings.Fields(saved) {
		says, dig, found := strings.Cut(text, "=")
		if !found {
			says, dig = "", text
		}
		posting := egraph.Posting{
			Digest:  digest.Digest(dig),
			First:   strings.Contains(says, savedPostingFirst),
			Own:     strings.Contains(says, savedPostingOwn),
			Current: strings.Contains(says, savedPostingCurrent),
		}
		if err := c.graphLoad.Post(egraph.EntryID(res.id), posting, nowUnix); err != nil {
			return fmt.Errorf("posting %q: %w", text, err)
		}
	}
	return nil
}

// termDigest is a term's digest: of its self digest and its inputs' classes.
func termDigest(term egraph.TermInfo) string {
	inputs := make([]eqClassID, len(term.Inputs))
	for i, input := range term.Inputs {
		inputs[i] = input.Class
	}
	return calcEgraphTermDigest(term.Self, inputs)
}

// inputProvenance is whether any call of a term took a result for an input.
func inputProvenance(input egraph.TermInput) egraphInputProvenanceKind {
	if input.Result {
		return egraphInputProvenanceKindResult
	}
	return egraphInputProvenanceKindDigest
}

// storedNumber is the number of a class or a term in the store, or 0 for one
// that can't be: a graph has fewer.
func storedNumber(id int64) uint32 {
	if id <= 0 || id > math.MaxInt32 {
		return 0
	}
	return uint32(id)
}
