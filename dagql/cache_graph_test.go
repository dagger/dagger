package dagql

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/dagql/egraph"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// What tests tell the e-graph, and ask of it, beside what the cache does.

// classForTest returns the class of digests, which it makes equal. The class
// stays for as long as the cache. Requires egraphMu for writing.
func (c *Cache) classForTest(digests ...string) eqClassID {
	c.pinEqualDigestsLocked(context.Background(), digests)
	return c.classOfDigestLocked(digests[0])
}

// joinForTest joins the class from into the class into, which keeps its number:
// the class that more use does, and a pin uses it often meanwhile. Requires
// egraphMu for writing.
func (c *Cache) joinForTest(into, from eqClassID) {
	name := func(class eqClassID) (first digest.Digest) {
		for dig := range c.graph.Digests(class) {
			if first == "" || dig < first {
				first = dig
			}
		}
		if first == "" {
			panic(fmt.Sprintf("class %d isn't there", class))
		}
		return first
	}
	uses := 1
	for range c.graph.InputOf(from) {
		uses++
	}
	pin := c.graph.PinClasses(slices.Repeat([]eqClassID{into}, uses+len(c.reads.terms)*8+256))
	c.graph.Join(name(into), name(from), c.clockNow().Unix())
	c.rekeyReadTermsLocked()
	c.unpinLocked(pin)
	if into != from && (!c.graph.Has(into) || c.graph.Has(from)) {
		panic(fmt.Sprintf("class %d wasn't joined into class %d", from, into))
	}
}

// dropTermsForTest takes every term out of the e-graph, and leaves the rest.
// Requires egraphMu for writing.
func dropTermsForTest(t *testing.T, c *Cache) {
	t.Helper()
	nowUnix := c.clockNow().Unix()
	for id := range c.resultsByID {
		c.graph.PutEntry(egraph.Entry{ID: egraph.EntryID(id), Value: egraph.Past})
	}
	// A class loses its terms as an entry leaves it, and none of the others can be used.
	const leaves = egraph.EntryID(1 << 40)
	for _, class := range slices.Collect(c.graph.AllClasses()) {
		for dig := range c.graph.Digests(class) {
			c.graph.PutEntry(egraph.Entry{ID: leaves, Value: egraph.Never})
			c.graph.Teach(leaves, &egraph.Call{Equal: []egraph.Labeled{{Digest: dig}}}, nowUnix)
			c.graph.RemoveEntry(leaves, nowUnix)
			break
		}
	}
	require.Zero(t, c.graph.Stats().Terms)
	for _, res := range c.resultsByID {
		c.graph.PutEntry(graphEntryLocked(res, nowUnix))
	}
}

// enterForTest puts an entry in a class, as a call that gave the class does.
// One that is in another class has the two joined. Requires egraphMu for
// writing.
func (c *Cache) enterForTest(id sharedResultID, class eqClassID) {
	var equal []egraph.Labeled
	for dig := range c.graph.Digests(class) {
		equal = append(equal, egraph.Labeled{Digest: dig})
	}
	c.teachGraphLocked(context.Background(), c.resultsByID[id], &egraph.Call{Equal: equal[:1]})
}

// postForTest has a digest find an entry, as one of its value. Requires egraphMu
// for writing.
func (c *Cache) postForTest(id sharedResultID, dig string) bool {
	return c.teachGraphLocked(context.Background(), c.resultsByID[id], graphCall("", []call.ExtraDigest{{Digest: digest.Digest(dig)}}, "", nil, nil, false))
}

// digestFindsEntryLocked reports whether an entry is posted under a digest.
func (c *Cache) digestFindsEntryLocked(dig string, id sharedResultID) bool {
	return slices.Contains(c.digestsFindingEntryLocked(id), dig)
}

// foundByForTest returns the entries that a digest finds, in number order:
// those posted under it, and those of its class.
func (c *Cache) foundByForTest(dig string) []sharedResultID {
	var ids []sharedResultID
	for id := range c.graph.Lookup(digest.Digest(dig), c.clockNow().Unix()) {
		ids = append(ids, sharedResultID(id))
	}
	slices.Sort(ids)
	return ids
}

// classUsableForTest reports whether an entry of a class can be used, or is held
// by another cache that has it.
func (c *Cache) classUsableForTest(class eqClassID, nowUnix int64) bool {
	for id := range c.entriesOfClassLocked(class) {
		if graphEntryLocked(c.resultsByID[id], nowUnix).LiveAt(nowUnix) {
			return true
		}
	}
	return false
}

// verifyGraph checks what the cache holds by class against the e-graph, and the
// e-graph against the entries.
func (c *Cache) verifyGraph() error {
	c.egraphMu.Lock()
	defer c.egraphMu.Unlock()
	return c.verifyGraphLocked()
}

// verifyGraphLocked is verifyGraph for a caller that holds egraphMu: every
// class's digests find that class, and its entries are in the cache and in it
// alone; something uses every class; every term's classes are classes, one with
// a term has an entry, and no two terms with the same inputs gave two classes,
// unless the call can differ; and the read index holds together
// (readIndexErrorsLocked).
func (c *Cache) verifyGraphLocked() error {
	errs := c.readIndexErrorsLocked()
	bad := func(format string, args ...any) {
		if len(errs) < 10 {
			errs = append(errs, fmt.Errorf(format, args...))
		}
	}
	stats := c.graph.Stats()
	used := map[eqClassID]bool{}
	for _, term := range c.reads.terms {
		for _, class := range term.inputEqIDs {
			used[class] = true
		}
	}
	terms := 0
	gave := map[string]eqClassID{}
	for id := range c.graph.AllTerms() {
		term, ok := c.graph.ReadTerm(id)
		if !ok {
			bad("term %d can't be read", id)
			continue
		}
		terms++
		for _, input := range term.Inputs {
			// 0 is an input with no digest.
			if input.Class != 0 && !c.graph.Has(input.Class) {
				bad("term %d takes class %d, which isn't there", id, input.Class)
			}
			used[input.Class] = true
		}
		if !c.graph.Has(term.Output) {
			bad("term %d gave class %d, which isn't there", id, term.Output)
		}
		if term.Differs {
			// Each run of the call gave a value of its own.
			continue
		}
		if key := termDigest(term); gave[key] == 0 {
			gave[key] = term.Output
		} else if gave[key] != term.Output {
			bad("term %d gave class %d, and another with its inputs class %d", id, term.Output, gave[key])
		}
	}
	if terms != stats.Terms {
		bad("the e-graph counts %d terms, and has %d", stats.Terms, terms)
	}
	classes, entries := 0, 0
	for class := range c.graph.AllClasses() {
		classes++
		digests, members, outputs := 0, 0, 0
		for dig := range c.graph.Digests(class) {
			digests++
			if found := c.graph.Find(dig); found != class {
				bad("digest %s of class %d finds class %d", dig, class, found)
			}
		}
		for id := range c.entriesOfClassLocked(class) {
			members++
			if c.resultsByID[id] == nil {
				bad("entry %d of class %d isn't in the cache", id, class)
			}
			if in := c.classOfEntryLocked(id); in != class {
				bad("entry %d of class %d is in class %d", id, class, in)
			}
		}
		for range c.graph.Terms(class) {
			outputs++
		}
		entries += members
		switch {
		case digests == 0:
			bad("class %d has no digest", class)
		case outputs > 0 && members == 0:
			bad("class %d has %d terms and no entry", class, outputs)
		case members == 0 && !used[class] && stats.Pins == len(c.reads.terms):
			// A test's own pins say nothing of what they have stay.
			bad("nothing uses class %d", class)
		}
	}
	if classes != stats.Classes {
		bad("the e-graph counts %d classes, and has %d", stats.Classes, classes)
	}
	if entries > stats.Entries || stats.Entries > len(c.resultsByID) {
		bad("%d entries have a class, of %d of the e-graph's and %d of the cache's", entries, stats.Entries, len(c.resultsByID))
	}
	return errors.Join(errs...)
}

// graphFactsForTest prints what the e-graph has, with its numbers: each class's
// digests, labels and entries, each term, and the digests each entry is posted
// under. Requires egraphMu.
func graphFactsForTest(c *Cache) string {
	var b strings.Builder
	for class := range c.graph.AllClasses() {
		var labels []string
		for _, extra := range c.labeledDigestsOfClassLocked(class) {
			labels = append(labels, extra.Label+"="+extra.Digest.String())
		}
		slices.Sort(labels)
		fmt.Fprintf(&b, "class %d: digests %v, labels %v, entries %v, terms %v\n", class,
			slices.Sorted(c.digestsOfClassLocked(class)), labels, slices.Sorted(c.entriesOfClassLocked(class)), slices.Sorted(c.graph.Terms(class)))
	}
	for id := range c.graph.AllTerms() {
		term, _ := c.graph.ReadTerm(id)
		fmt.Fprintf(&b, "term %d: %s %v -> %d\n", id, term.Self, term.Inputs, term.Output)
	}
	ids := make([]sharedResultID, 0, len(c.resultsByID))
	for id := range c.resultsByID {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		posted := c.digestsFindingEntryLocked(id)
		slices.Sort(posted)
		fmt.Fprintf(&b, "entry %d: class %d, posted under %v\n", id, c.classOfEntryLocked(id), posted)
	}
	stats := c.graph.Stats()
	fmt.Fprintf(&b, "%d digests, %d classes, %d terms, %d pins, %d inputs, %d entries, %d postings, %d labels\n",
		stats.Digests, stats.Classes, stats.Terms, stats.Pins, stats.Inputs, stats.Entries, stats.Postings, stats.Labels)
	return b.String()
}
