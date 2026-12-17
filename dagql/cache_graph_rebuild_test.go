package dagql

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/util/heapmodel"
	"gotest.tools/v3/assert"
)

// A map is due for a rebuild once the tables of its length plus the keys deleted
// from it are at least twice the tables of its length. At each length, the
// first count of deletions that makes it due is the one that takes the tables of
// length past the tables the length has, which is the entries those tables hold
// at seven eighths, and one fewer deletion does not.
func TestMapSlackIsDueAtTheDeletionThatDoublesTheTables(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		length int
		// firstDue is the fewest deletions that make a map of the length due.
		firstDue int
	}{
		{0, 897},
		{500, 397},
		{896, 1},
		{897, 896},
		{1792, 1},
		{3000, 585},
		{114688, 1},
		{114689, 114688},
		{150000, 79377},
	} {
		assert.Assert(t, !mapSlack{removed: tc.firstDue - 1}.due(tc.length), "length %d, %d deleted", tc.length, tc.firstDue-1)
		assert.Assert(t, mapSlack{removed: tc.firstDue}.due(tc.length), "length %d, %d deleted", tc.length, tc.firstDue)
		assert.Assert(t, mapSlack{removed: tc.firstDue + 1000}.due(tc.length), "length %d, %d deleted", tc.length, tc.firstDue+1000)
	}
	assert.Assert(t, !mapSlack{}.due(1_000_000), "a map nothing was deleted from is never due")
}

// Only a deletion of a key the map held counts.
func TestDeleteCountedCountsTheKeysTheMapHeld(t *testing.T) {
	t.Parallel()
	var slack mapSlack
	m := map[int]string{1: "a", 2: "b"}
	deleteCounted(m, 1, &slack)
	assert.Equal(t, 1, slack.removed)
	deleteCounted(m, 1, &slack)
	deleteCounted(m, 9, &slack)
	assert.Equal(t, 1, slack.removed, "the keys the map did not hold are not counted")
	deleteCounted(m, 2, &slack)
	assert.Equal(t, 2, slack.removed)
	deleteCounted(map[int]string(nil), 2, &slack)
	assert.Equal(t, 2, slack.removed, "a nil map holds no key")
}

// Each operation of an index counts the keys it deletes from the map they leave:
// a key whose second member arrives leaves the map of single members, and one
// whose set falls to a single member leaves the map of sets.
func TestIDSetIndexCountsTheKeysEachOperationDeletes(t *testing.T) {
	t.Parallel()
	var x idSetIndex[uint64, uint64]
	counts := func() [2]int { return [2]int{x.oneSlack.removed, x.manySlack.removed} }

	x.Insert(1, 10)
	assert.Equal(t, [2]int{0, 0}, counts())
	x.Insert(1, 11) // key 1 moves to the map of sets
	assert.Equal(t, [2]int{1, 0}, counts())
	x.Remove(1, 11) // and back to the map of single members
	assert.Equal(t, [2]int{1, 1}, counts())
	x.Remove(1, 99) // not a member
	assert.Equal(t, [2]int{1, 1}, counts())
	x.Remove(1, 10) // the last member: the key goes
	assert.Equal(t, [2]int{2, 1}, counts())

	x.Insert(2, 20)
	x.Delete(2)
	assert.Equal(t, [2]int{3, 1}, counts())
	x.Delete(2) // no such key
	assert.Equal(t, [2]int{3, 1}, counts())
	x.Insert(3, 30)
	x.Insert(3, 31)
	x.Delete(3)
	assert.Equal(t, [2]int{4, 2}, counts(), "the second member took key 3 out of the single-member map, and Delete out of the map of sets")

	// Move takes a key's set to another key.
	x = idSetIndex[uint64, uint64]{}
	x.Insert(1, 10)
	x.Insert(1, 11)
	assert.Equal(t, [2]int{1, 0}, counts())
	x.Move(1, 2)
	assert.Equal(t, [2]int{1, 1}, counts(), "the source's set left the map of sets")
	x.Insert(5, 50)
	x.Move(5, 2) // a single member joins a set
	assert.Equal(t, [2]int{2, 1}, counts())

	// Rename.
	x = idSetIndex[uint64, uint64]{}
	x.Insert(6, 60)
	x.Rename(6, 60, 61) // in place
	assert.Equal(t, [2]int{0, 0}, counts())
	x.Rename(6, 99, 62) // the key keeps its member and gains one
	assert.Equal(t, [2]int{1, 0}, counts())
	x.Rename(6, 61, 62) // the two members become one
	assert.Equal(t, [2]int{1, 1}, counts())
}

// The postings of a digest count the keys they delete from each map.
func TestDigestPostingsCountTheKeysEachOperationDeletes(t *testing.T) {
	t.Parallel()
	var p digestPostings
	counts := func() [2]int { return [2]int{p.oneSlack.removed, p.restSlack.removed} }

	p.Insert("d", 1)
	p.Insert("d", 2) // the digest moves to the map of postings
	assert.Equal(t, [2]int{1, 0}, counts())
	p.Remove("d", 1) // and back to the map of single results
	assert.Equal(t, [2]int{1, 1}, counts())
	p.Remove("d", 9) // not posted
	assert.Equal(t, [2]int{1, 1}, counts())
	p.Remove("d", 2)
	assert.Equal(t, [2]int{2, 1}, counts())
	p.Remove("d", 2) // no such digest
	assert.Equal(t, [2]int{2, 1}, counts())
}

// graphMapPointers is the identity of each map the rebuild may replace, by the
// names graphMaps gives them.
func graphMapPointers(c *Cache) map[string]uintptr {
	c.egraphMu.RLock()
	defer c.egraphMu.RUnlock()
	p := func(m any) uintptr { return reflect.ValueOf(m).Pointer() }
	return map[string]uintptr{
		"resultsByID":                  p(c.resultsByID),
		"resultIndexedDigests":         p(c.resultIndexedDigests),
		"persistedEdgesByResult":       p(c.persistedEdgesByResult),
		"entriesByRecipe":              p(c.entriesByRecipe),
		"egraphTerms":                  p(c.egraphTerms),
		"termInputProvenance":          p(c.termInputProvenance),
		"eqClassToDigests":             p(c.eqClassToDigests),
		"egraphDigestToClass":          p(c.egraphDigestToClass),
		"egraphResultsByDigest.one":    p(c.egraphResultsByDigest.one),
		"egraphResultsByDigest.rest":   p(c.egraphResultsByDigest.rest),
		"egraphTermsByTermDigest.one":  p(c.egraphTermsByTermDigest.one),
		"egraphTermsByTermDigest.many": p(c.egraphTermsByTermDigest.many),
		"inputEqClassToTerms.one":      p(c.inputEqClassToTerms.one),
		"inputEqClassToTerms.many":     p(c.inputEqClassToTerms.many),
		"outputEqClassToTerms.one":     p(c.outputEqClassToTerms.one),
		"outputEqClassToTerms.many":    p(c.outputEqClassToTerms.many),
		"resultOutputEqClasses.one":    p(c.resultOutputEqClasses.one),
		"resultOutputEqClasses.many":   p(c.resultOutputEqClasses.many),
		"outputEqClassResults.one":     p(c.outputEqClassResults.one),
		"outputEqClassResults.many":    p(c.outputEqClassResults.many),
		"termResults.one":              p(c.termResults.one),
		"termResults.many":             p(c.termResults.many),
		"resultTerms.one":              p(c.resultTerms.one),
		"resultTerms.many":             p(c.resultTerms.many),

		"readPlansByBucket":            p(c.reads.plansByBucket),
		"readPlans":                    p(c.reads.plans),
		"readTerms":                    p(c.reads.terms),
		"readTermsByKey.one":           p(c.reads.termsByKey.one),
		"readTermsByKey.many":          p(c.reads.termsByKey.many),
		"readTermsByResult.one":        p(c.reads.termsByResult.one),
		"readTermsByResult.many":       p(c.reads.termsByResult.many),
		"readTermsBySlot.one":          p(c.reads.termsBySlot.one),
		"readTermsBySlot.many":         p(c.reads.termsBySlot.many),
		"readInputEqClassToTerms.one":  p(c.reads.inputEqClassToTerms.one),
		"readInputEqClassToTerms.many": p(c.reads.inputEqClassToTerms.many),
	}
}

// graphMapRemoved is the count of deletions each map has, by the names graphMaps
// gives them.
func graphMapRemoved(c *Cache) map[string]int {
	c.egraphMu.RLock()
	defer c.egraphMu.RUnlock()
	s := c.graphSlack
	return map[string]int{
		"resultsByID":                  s.resultsByID.removed,
		"resultIndexedDigests":         s.resultIndexedDigests.removed,
		"persistedEdgesByResult":       s.persistedEdgesByResult.removed,
		"entriesByRecipe":              s.entriesByRecipe.removed,
		"egraphTerms":                  s.egraphTerms.removed,
		"termInputProvenance":          s.termInputProvenance.removed,
		"eqClassToDigests":             s.eqClassToDigests.removed,
		"egraphDigestToClass":          s.egraphDigestToClass.removed,
		"egraphResultsByDigest.one":    c.egraphResultsByDigest.oneSlack.removed,
		"egraphResultsByDigest.rest":   c.egraphResultsByDigest.restSlack.removed,
		"egraphTermsByTermDigest.one":  c.egraphTermsByTermDigest.oneSlack.removed,
		"egraphTermsByTermDigest.many": c.egraphTermsByTermDigest.manySlack.removed,
		"inputEqClassToTerms.one":      c.inputEqClassToTerms.oneSlack.removed,
		"inputEqClassToTerms.many":     c.inputEqClassToTerms.manySlack.removed,
		"outputEqClassToTerms.one":     c.outputEqClassToTerms.oneSlack.removed,
		"outputEqClassToTerms.many":    c.outputEqClassToTerms.manySlack.removed,
		"resultOutputEqClasses.one":    c.resultOutputEqClasses.oneSlack.removed,
		"resultOutputEqClasses.many":   c.resultOutputEqClasses.manySlack.removed,
		"outputEqClassResults.one":     c.outputEqClassResults.oneSlack.removed,
		"outputEqClassResults.many":    c.outputEqClassResults.manySlack.removed,
		"termResults.one":              c.termResults.oneSlack.removed,
		"termResults.many":             c.termResults.manySlack.removed,
		"resultTerms.one":              c.resultTerms.oneSlack.removed,
		"resultTerms.many":             c.resultTerms.manySlack.removed,

		"readPlansByBucket":            c.reads.slack.plansByBucket.removed,
		"readPlans":                    c.reads.slack.plans.removed,
		"readTerms":                    c.reads.slack.terms.removed,
		"readTermsByKey.one":           c.reads.termsByKey.oneSlack.removed,
		"readTermsByKey.many":          c.reads.termsByKey.manySlack.removed,
		"readTermsByResult.one":        c.reads.termsByResult.oneSlack.removed,
		"readTermsByResult.many":       c.reads.termsByResult.manySlack.removed,
		"readTermsBySlot.one":          c.reads.termsBySlot.oneSlack.removed,
		"readTermsBySlot.many":         c.reads.termsBySlot.manySlack.removed,
		"readInputEqClassToTerms.one":  c.reads.inputEqClassToTerms.oneSlack.removed,
		"readInputEqClassToTerms.many": c.reads.inputEqClassToTerms.manySlack.removed,
	}
}

// graphContents is what each map of the graph holds, as plain values to compare:
// each index's members by key, and each posting's results by digest.
func graphContents(c *Cache) map[string]any {
	c.egraphMu.RLock()
	defer c.egraphMu.RUnlock()
	postings := map[string][]sharedResultID{}
	for dig := range c.egraphResultsByDigest.Digests() {
		postings[dig] = slices.Sorted(c.egraphResultsByDigest.Items(dig))
	}
	return map[string]any{
		"resultsByID":             maps.Clone(c.resultsByID),
		"resultIndexedDigests":    maps.Clone(c.resultIndexedDigests),
		"persistedEdgesByResult":  maps.Clone(c.persistedEdgesByResult),
		"entriesByRecipe":         maps.Clone(c.entriesByRecipe),
		"egraphTerms":             maps.Clone(c.egraphTerms),
		"termInputProvenance":     maps.Clone(c.termInputProvenance),
		"eqClassToDigests":        maps.Clone(c.eqClassToDigests),
		"egraphDigestToClass":     maps.Clone(c.egraphDigestToClass),
		"egraphResultsByDigest":   postings,
		"egraphTermsByTermDigest": idSetIndexMembers(&c.egraphTermsByTermDigest),
		"inputEqClassToTerms":     idSetIndexMembers(&c.inputEqClassToTerms),
		"outputEqClassToTerms":    idSetIndexMembers(&c.outputEqClassToTerms),
		"resultOutputEqClasses":   idSetIndexMembers(&c.resultOutputEqClasses),
		"outputEqClassResults":    idSetIndexMembers(&c.outputEqClassResults),
		"termResults":             idSetIndexMembers(&c.termResults),
		"resultTerms":             idSetIndexMembers(&c.resultTerms),

		"readPlansByBucket":       maps.Clone(c.reads.plansByBucket),
		"readPlans":               maps.Clone(c.reads.plans),
		"readTerms":               maps.Clone(c.reads.terms),
		"readTermsByKey":          idSetIndexMembers(&c.reads.termsByKey),
		"readTermsByResult":       idSetIndexMembers(&c.reads.termsByResult),
		"readTermsBySlot":         idSetIndexMembers(&c.reads.termsBySlot),
		"readInputEqClassToTerms": idSetIndexMembers(&c.reads.inputEqClassToTerms),
	}
}

// removalsFixture is a cache that has held a thousand results and lost all but a
// few: its results are made by the sessions of its fixture, and the session
// that made most of them has ended, which collected them.
type removalsFixture struct {
	c *Cache
	// before is the identity of each map before the session ended.
	before map[string]uintptr
	// kept are the results of the session that is still running.
	kept []sharedResultID
}

const (
	removalsFixtureGone = 2000
	removalsFixtureKept = 40
)

func newRemovalsFixture(t *testing.T) *removalsFixture {
	t.Helper()
	baseCtx := t.Context()
	c, err := NewCache(baseCtx, "", nil, nil)
	assert.NilError(t, err)
	f := &removalsFixture{c: c}
	populate := func(session string, n int, persistable bool) context.Context {
		ctx := engine.ContextWithClientMetadata(baseCtx, &engine.ClientMetadata{ClientID: session, SessionID: session})
		for i := range n {
			call := cacheTestIntCall(fmt.Sprintf("%s-%d", session, i))
			res, err := c.GetOrInitCall(ctx, session, noopTypeResolver{}, &CallRequest{ResultCall: call, IsPersistable: persistable}, ValueFunc(cacheTestIntResult(call, i)))
			assert.NilError(t, err)
			if session == "removals-kept" {
				f.kept = append(f.kept, res.cacheSharedResult().id)
			}
		}
		return ctx
	}
	keptCtx := populate("removals-kept", removalsFixtureKept, false)
	t.Cleanup(func() { assert.NilError(t, c.ReleaseSession(keptCtx, "removals-kept")) })
	goneCtx := populate("removals-gone", removalsFixtureGone, false)
	f.before = graphMapPointers(c)
	assert.NilError(t, c.ReleaseSession(goneCtx, "removals-gone"))
	return f
}

// graphMapIndexForTest is the place of a map in the estimate's GraphMapEntries
// and GraphMapRemoved.
func graphMapIndexForTest(t *testing.T, name string) int {
	t.Helper()
	for i := range GraphMapCount {
		if GraphMapName(i) == name {
			return i
		}
	}
	t.Fatalf("the estimate has no graph map %q", name)
	return -1
}

// The estimate reports every map of the graph a prune may rebuild: the count of
// maps the estimate holds room for is the number the cache lists, and each name
// is the one the estimate gives its place. An engine does not check this when it
// starts, so a map added to the list without the count fails here.
func TestGraphMapCountIsTheNumberOfGraphMaps(t *testing.T) {
	t.Parallel()
	maps := (&Cache{}).graphMapList()
	assert.Equal(t, GraphMapCount, len(maps), "GraphMapCount and the graph maps differ")
	seen := map[string]bool{}
	for i, m := range maps {
		assert.Equal(t, m.name, GraphMapName(i))
		assert.Assert(t, m.name != "", "map %d has no name", i)
		assert.Assert(t, !seen[m.name], "%s is listed twice", m.name)
		seen[m.name] = true
	}
}

// graphMapLengths is the length of each map the estimate reports, by name.
func graphMapLengths(c *Cache) map[string]int {
	c.egraphMu.RLock()
	defer c.egraphMu.RUnlock()
	return map[string]int{
		"resultsByID":                  len(c.resultsByID),
		"resultIndexedDigests":         len(c.resultIndexedDigests),
		"persistedEdgesByResult":       len(c.persistedEdgesByResult),
		"entriesByRecipe":              len(c.entriesByRecipe),
		"egraphTerms":                  len(c.egraphTerms),
		"termInputProvenance":          len(c.termInputProvenance),
		"eqClassToDigests":             len(c.eqClassToDigests),
		"egraphDigestToClass":          len(c.egraphDigestToClass),
		"egraphResultsByDigest.one":    len(c.egraphResultsByDigest.one),
		"egraphResultsByDigest.rest":   len(c.egraphResultsByDigest.rest),
		"egraphTermsByTermDigest.one":  len(c.egraphTermsByTermDigest.one),
		"egraphTermsByTermDigest.many": len(c.egraphTermsByTermDigest.many),
		"inputEqClassToTerms.one":      len(c.inputEqClassToTerms.one),
		"inputEqClassToTerms.many":     len(c.inputEqClassToTerms.many),
		"outputEqClassToTerms.one":     len(c.outputEqClassToTerms.one),
		"outputEqClassToTerms.many":    len(c.outputEqClassToTerms.many),
		"resultOutputEqClasses.one":    len(c.resultOutputEqClasses.one),
		"resultOutputEqClasses.many":   len(c.resultOutputEqClasses.many),
		"outputEqClassResults.one":     len(c.outputEqClassResults.one),
		"outputEqClassResults.many":    len(c.outputEqClassResults.many),
		"termResults.one":              len(c.termResults.one),
		"termResults.many":             len(c.termResults.many),
		"resultTerms.one":              len(c.resultTerms.one),
		"resultTerms.many":             len(c.resultTerms.many),

		"readPlansByBucket":            len(c.reads.plansByBucket),
		"readPlans":                    len(c.reads.plans),
		"readTerms":                    len(c.reads.terms),
		"readTermsByKey.one":           len(c.reads.termsByKey.one),
		"readTermsByKey.many":          len(c.reads.termsByKey.many),
		"readTermsByResult.one":        len(c.reads.termsByResult.one),
		"readTermsByResult.many":       len(c.reads.termsByResult.many),
		"readTermsBySlot.one":          len(c.reads.termsBySlot.one),
		"readTermsBySlot.many":         len(c.reads.termsBySlot.many),
		"readInputEqClassToTerms.one":  len(c.reads.inputEqClassToTerms.one),
		"readInputEqClassToTerms.many": len(c.reads.inputEqClassToTerms.many),
	}
}

// The estimate reports, for each map of the graph, its length and the keys deleted
// from it since it was made, as one reading: after a session ended they show the
// removals, and after a rebuild the count starts again with the length the same.
func TestMetadataEstimateReportsEachGraphMapsLengthAndRemovals(t *testing.T) {
	t.Parallel()
	f := newRemovalsFixture(t)
	c := f.c

	check := func(when string, lengths, removed map[string]int) {
		t.Helper()
		estimate := c.MetadataEstimate()
		assert.Equal(t, len(lengths), GraphMapCount)
		for i := range GraphMapCount {
			name := GraphMapName(i)
			assert.Equal(t, int64(lengths[name]), estimate.GraphMapEntries[i], "%s: entries of %s", when, name)
			assert.Equal(t, int64(removed[name]), estimate.GraphMapRemoved[i], "%s: removed from %s", when, name)
		}
	}
	lengths, removed := graphMapLengths(c), graphMapRemoved(c)
	assert.Assert(t, removed["resultsByID"] >= removalsFixtureGone)
	assert.Assert(t, lengths["resultsByID"] >= removalsFixtureKept)
	check("after the session ended", lengths, removed)

	report := c.rebuildGraphMaps(t.Context())
	assert.Assert(t, report.Maps > 0)
	after := graphMapRemoved(c)
	assert.Equal(t, 0, after["resultsByID"])
	check("after the rebuild", graphMapLengths(c), after)
	assert.DeepEqual(t, lengths, graphMapLengths(c))
}

// A session that ends removes its results, and each removal counts in the maps
// it deletes from, but the end of a session rebuilds no map: only a prune does.
func TestSessionEndCountsRemovalsAndRebuildsNothing(t *testing.T) {
	t.Parallel()
	f := newRemovalsFixture(t)
	c := f.c
	var rebuilt []string
	c.testGraphMapRebuilt = func(name string) { rebuilt = append(rebuilt, name) }

	c.egraphMu.RLock()
	remaining := len(c.resultsByID)
	c.egraphMu.RUnlock()
	assert.Assert(t, remaining <= removalsFixtureKept+10, "the ended session's results were collected: %d remain", remaining)

	removed := graphMapRemoved(c)
	assert.Assert(t, removed["resultsByID"] >= removalsFixtureGone, "resultsByID lost %d keys", removed["resultsByID"])
	assert.Assert(t, removed["resultTerms.one"] >= removalsFixtureGone, "resultTerms lost %d keys", removed["resultTerms.one"])
	assert.Assert(t, removed["egraphTerms"] >= removalsFixtureGone, "egraphTerms lost %d keys", removed["egraphTerms"])
	assert.DeepEqual(t, f.before, graphMapPointers(c))
	assert.Equal(t, 0, len(rebuilt))
}

// A rebuild finds the maps that lost enough of their keys, replaces each with a
// copy, and changes what no lookup through any of them returns. A map that did
// not lose enough keys is the same map, and a second rebuild has nothing to do.
func TestRebuildKeepsEveryLookupAndReplacesTheMapsThatLostKeys(t *testing.T) {
	t.Parallel()
	f := newRemovalsFixture(t)
	c := f.c
	ctx := t.Context()

	names := []string{}
	for _, m := range c.graphMaps() {
		names = append(names, m.name)
	}
	pointers := graphMapPointers(c)
	assert.DeepEqual(t, slices.Sorted(maps.Keys(pointers)), slices.Sorted(slices.Values(names)))

	removed := graphMapRemoved(c)
	c.egraphMu.RLock()
	due := map[string]bool{}
	for _, m := range c.graphMaps() {
		due[m.name] = m.due()
	}
	c.egraphMu.RUnlock()
	assert.Assert(t, due["resultsByID"] && due["resultTerms.one"] && due["egraphTerms"], "the lost results leave their maps due: %v", due)

	before := graphContents(c)
	report := c.rebuildGraphMaps(ctx)

	// Every map that was due is a new map, and the others are the same.
	after := graphMapPointers(c)
	var wantMaps int
	for name, was := range due {
		if was {
			wantMaps++
			assert.Assert(t, pointers[name] != after[name], "%s was due and is the same map", name)
		} else {
			assert.Equal(t, pointers[name], after[name], "%s was not due and is a new map", name)
		}
	}
	assert.Equal(t, wantMaps, report.Maps)
	assert.Assert(t, report.Entries > 0)
	assert.Assert(t, report.LongestHold > 0 && report.LongestHold <= report.Duration, "longest hold %s, duration %s", report.LongestHold, report.Duration)

	// No lookup through any map of the graph finds anything else.
	assert.Assert(t, reflect.DeepEqual(before, graphContents(c)), "a rebuilt map holds something else than it held")
	assert.Assert(t, report.Entries >= len(f.kept), "the results that remain were copied")
	c.egraphMu.RLock()
	for _, id := range f.kept {
		assert.Assert(t, c.resultsByID[id] != nil, "result %d is not found by its number", id)
		assert.Assert(t, c.resultTerms.Size(id) > 0, "result %d has no term", id)
		assert.Assert(t, c.resultOutputEqClasses.Size(id) > 0, "result %d has no output class", id)
	}
	c.egraphMu.RUnlock()

	// The count of each rebuilt map starts again, and nothing is due.
	for name, was := range due {
		if was {
			assert.Equal(t, 0, graphMapRemoved(c)[name], "%s keeps its count after its rebuild", name)
		} else {
			assert.Equal(t, removed[name], graphMapRemoved(c)[name], "%s lost its count without a rebuild", name)
		}
	}
	again := c.rebuildGraphMaps(ctx)
	assert.Equal(t, 0, again.Maps)
	assert.Equal(t, 0, again.Entries)
	assert.DeepEqual(t, after, graphMapPointers(c))
}

// The read index's maps are rebuilt as the graph's are: results that records
// answered for leave with their records, which leaves the index's maps holding the
// tables of their peak, and a prune copies each that lost enough keys.
func TestRebuildReplacesTheMapsOfTheReadIndexThatLostKeys(t *testing.T) {
	t.Parallel()
	ctx, c := storedPartTestCache(t)
	c.egraphMu.Lock()
	c.initEgraphLocked()
	h := &readIndexTest{t: t, ctx: ctx, c: c}
	const gone, kept = 2000, 5
	var targets []*sharedResult
	for i := range gone + kept {
		// each record has the inputs, the plan and the target of its own, so
		// that it is a bucket, a slot and a term of its own
		target := h.entry(fmt.Sprintf("result-%d", i))
		h.index("fn", h.plan(fmt.Sprintf("file-%d", i)), []string{fmt.Sprintf("arg-%d", i)}, []string{fmt.Sprintf("answer-%d", i)}, target, 1)
		targets = append(targets, target)
	}
	for _, target := range targets[kept:] {
		c.removeReadTermsOfResultLocked(target.id)
	}
	c.egraphMu.Unlock()

	lost := []string{
		"readPlansByBucket", "readPlans", "readTerms",
		"readTermsByKey.one", "readTermsByResult.one", "readTermsBySlot.one", "readInputEqClassToTerms.one",
	}
	removed, lengths := graphMapRemoved(c), graphMapLengths(c)
	for _, name := range lost {
		assert.Assert(t, removed[name] >= gone, "%s lost %d keys, and a record's removal deletes at least one", name, removed[name])
	}
	assert.Equal(t, kept, lengths["readTerms"])
	assert.Equal(t, kept, lengths["readPlans"])
	assert.Equal(t, kept, lengths["readPlansByBucket"])

	before, pointers := graphContents(c), graphMapPointers(c)
	report := c.rebuildGraphMaps(t.Context())
	assert.Assert(t, report.Maps >= len(lost), "the read index's %d maps that lost their keys were due: %d rebuilt", len(lost), report.Maps)

	after := graphMapPointers(c)
	for _, name := range lost {
		assert.Assert(t, pointers[name] != after[name], "%s lost its keys and is the same map", name)
		assert.Equal(t, 0, graphMapRemoved(c)[name], "%s keeps its count after its rebuild", name)
	}
	assert.Assert(t, reflect.DeepEqual(before, graphContents(c)), "a rebuilt map holds something else than it held")
	c.egraphMu.RLock()
	errs := c.readIndexErrorsLocked()
	c.egraphMu.RUnlock()
	assert.Equal(t, 0, len(errs), "the index is not what it held: %v", errs)
}

// The graph lock is held for one map at a time: when a map's hold ends, the lock
// is free before the next one begins.
func TestRebuildHoldsTheGraphLockForOneMapAtATime(t *testing.T) {
	t.Parallel()
	f := newRemovalsFixture(t)
	c := f.c

	var (
		mu    sync.Mutex
		names []string
	)
	c.testGraphMapRebuilt = func(name string) {
		// Another goroutine of the cache may hold the lock for a moment.
		deadline := time.Now().Add(5 * time.Second)
		for !c.egraphMu.TryLock() {
			if time.Now().After(deadline) {
				t.Errorf("the graph lock is still held after the hold for %s", name)
				return
			}
			time.Sleep(time.Millisecond)
		}
		c.egraphMu.Unlock()
		mu.Lock()
		names = append(names, name)
		mu.Unlock()
	}
	report := c.rebuildGraphMaps(t.Context())
	assert.Assert(t, report.Maps > 1, "only %d maps were rebuilt", report.Maps)
	assert.Equal(t, report.Maps, len(names), "the lock was free after each rebuilt map's hold")
}

// A rebuild stops between two maps when its context ends, and leaves the maps it
// did not reach with their counts.
func TestRebuildStopsWhenItsContextEnds(t *testing.T) {
	t.Parallel()
	f := newRemovalsFixture(t)
	c := f.c
	ctx, cancel := context.WithCancel(t.Context())
	var holds int
	c.testGraphMapRebuilt = func(string) {
		holds++
		cancel()
	}
	report := c.rebuildGraphMaps(ctx)
	assert.Equal(t, 1, holds)
	assert.Equal(t, 1, report.Maps)
	assert.Assert(t, graphMapRemoved(c)["resultsByID"] > 0 || graphMapRemoved(c)["resultTerms.one"] > 0, "the maps it did not reach keep their counts")
}

// A metadata prune that removes roots rebuilds the maps that lost enough keys:
// the keys the earlier end of a session removed count with the ones the prune
// removes. Its report and its log say what it did.
func TestMetadataPruneRebuildsTheGraphMapsAfterRemovingRoots(t *testing.T) {
	t.Parallel()
	f := newRemovalsFixture(t)
	c := f.c
	baseCtx := t.Context()
	pointers := graphMapPointers(c)

	coldCtx := engine.ContextWithClientMetadata(baseCtx, &engine.ClientMetadata{ClientID: "removals-cold", SessionID: "removals-cold"})
	for i := range 3 {
		call := cacheTestIntCall(fmt.Sprintf("removals-cold-%d", i))
		_, err := c.GetOrInitCall(coldCtx, "removals-cold", noopTypeResolver{}, &CallRequest{ResultCall: call, IsPersistable: true}, ValueFunc(cacheTestIntResult(call, i)))
		assert.NilError(t, err)
	}
	assert.NilError(t, c.ReleaseSession(coldCtx, "removals-cold"))

	// A prune that removes nothing rebuilds nothing, however due the maps are.
	nothing, err := c.PruneMetadataEstimate(baseCtx, 1<<40, 1<<39)
	assert.NilError(t, err)
	assert.Assert(t, !nothing.Triggered)
	assert.Equal(t, GraphMapRebuild{}, nothing.GraphRebuild)
	assert.Equal(t, pointers["resultsByID"], graphMapPointers(c)["resultsByID"])

	report, err := c.PruneMetadataEstimate(baseCtx, c.MetadataEstimate().EstimatedBytes-1, 1)
	assert.NilError(t, err)
	assert.Assert(t, report.Triggered)
	assert.Equal(t, 3, report.RemovedPersistedRootCount)
	assert.Assert(t, report.GraphRebuild.Maps > 0, "the prune rebuilt no map")
	assert.Assert(t, report.GraphRebuild.Entries > 0)
	assert.Assert(t, report.GraphRebuild.LongestHold > 0)
	assert.Assert(t, pointers["resultsByID"] != graphMapPointers(c)["resultsByID"], "resultsByID is the map it was")
	assert.Equal(t, 0, graphMapRemoved(c)["resultsByID"])
}

// A disk prune that removes entries rebuilds the maps that lost enough keys, and
// one that removes none rebuilds none.
func TestDiskPruneRebuildsTheGraphMapsAfterRemovingEntries(t *testing.T) {
	t.Parallel()
	f := newRemovalsFixture(t)
	c := f.c
	baseCtx := t.Context()
	pointers := graphMapPointers(c)

	empty, err := c.Prune(baseCtx, []CachePrunePolicy{{All: true}})
	assert.NilError(t, err)
	assert.Equal(t, 0, len(empty.Entries))
	assert.Equal(t, GraphMapRebuild{}, empty.GraphRebuild)
	assert.Equal(t, pointers["resultsByID"], graphMapPointers(c)["resultsByID"])

	coldCtx := engine.ContextWithClientMetadata(baseCtx, &engine.ClientMetadata{ClientID: "removals-cold", SessionID: "removals-cold"})
	for i := range 3 {
		call := cacheTestIntCall(fmt.Sprintf("removals-cold-%d", i))
		_, err := c.GetOrInitCall(coldCtx, "removals-cold", noopTypeResolver{}, &CallRequest{ResultCall: call, IsPersistable: true}, ValueFunc(cacheTestIntResult(call, i)))
		assert.NilError(t, err)
	}
	assert.NilError(t, c.ReleaseSession(coldCtx, "removals-cold"))

	report, err := c.Prune(baseCtx, []CachePrunePolicy{{All: true}})
	assert.NilError(t, err)
	assert.Assert(t, len(report.Entries) > 0)
	assert.Assert(t, report.GraphRebuild.Maps > 0, "the prune rebuilt no map")
	assert.Assert(t, report.GraphRebuild.Entries > 0)
	assert.Assert(t, pointers["resultsByID"] != graphMapPointers(c)["resultsByID"], "resultsByID is the map it was")
}

// A pass that rebuilt maps logs which, with each map's entries and hold, in a line
// that the benchmark harness's filter of the engine's log keeps (it keeps a line
// that says "prune", as it keeps the metadata prune's own record).
func TestPruneLogsTheMapsItRebuilt(t *testing.T) {
	t.Parallel()
	f := newRemovalsFixture(t)
	c := f.c
	var logs bytes.Buffer
	ctx := slog.WithLogger(t.Context(), slog.New(slog.NewTextHandler(&logs, nil)))

	coldCtx := engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{ClientID: "removals-cold", SessionID: "removals-cold"})
	call := cacheTestIntCall("removals-cold-log")
	_, err := c.GetOrInitCall(coldCtx, "removals-cold", noopTypeResolver{}, &CallRequest{ResultCall: call, IsPersistable: true}, ValueFunc(cacheTestIntResult(call, 1)))
	assert.NilError(t, err)
	assert.NilError(t, c.ReleaseSession(coldCtx, "removals-cold"))

	report, err := c.Prune(ctx, []CachePrunePolicy{{All: true}})
	assert.NilError(t, err)
	assert.Assert(t, report.GraphRebuild.Maps > 0)

	var line string
	for _, l := range strings.Split(logs.String(), "\n") {
		if strings.Contains(l, "rebuilt graph maps") {
			assert.Equal(t, "", line, "one line for one pass")
			line = l
		}
	}
	assert.Assert(t, line != "", "the pass logged nothing: %s", logs.String())
	assert.Assert(t, regexp.MustCompile(`[Pp]rune`).MatchString(line), "the harness's filter drops %q", line)
	assert.Assert(t, strings.Contains(line, fmt.Sprintf("maps=%d", report.GraphRebuild.Maps)), line)
	assert.Assert(t, strings.Contains(line, "resultsByID: ") && strings.Contains(line, ", held "), "each map's entries and hold are in the line: %s", line)
}

// A prune that removes the last result releases the graph's maps, but leaves
// persistedEdgesByResult allocated with the tables it grew to: it is still due,
// and the prune rebuilds it.
func TestPruneThatEmptiesTheCacheRebuildsTheEdgesMapTheResetKeeps(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"disk", "metadata"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			c, err := NewCache(ctx, "", nil, nil)
			assert.NilError(t, err)
			sessionCtx := engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{ClientID: "emptied", SessionID: "emptied"})
			const roots = 2000
			for i := range roots {
				call := cacheTestIntCall(fmt.Sprintf("emptied-%d", i))
				_, err := c.GetOrInitCall(sessionCtx, "emptied", noopTypeResolver{}, &CallRequest{ResultCall: call, IsPersistable: true}, ValueFunc(cacheTestIntResult(call, i)))
				assert.NilError(t, err)
			}
			assert.NilError(t, c.ReleaseSession(sessionCtx, "emptied"))
			edges := graphMapPointers(c)["persistedEdgesByResult"]
			assert.Assert(t, edges != 0)

			var rebuilt GraphMapRebuild
			if mode == "disk" {
				report, err := c.Prune(ctx, []CachePrunePolicy{{All: true}})
				assert.NilError(t, err)
				assert.Equal(t, roots, len(report.Entries))
				rebuilt = report.GraphRebuild
			} else {
				report, err := c.PruneMetadataEstimate(ctx, c.MetadataEstimate().EstimatedBytes-1, 1)
				assert.NilError(t, err)
				assert.Equal(t, roots, report.RemovedPersistedRootCount)
				rebuilt = report.GraphRebuild
			}
			c.egraphMu.RLock()
			assert.Equal(t, 0, len(c.resultsByID), "the prune removed every result")
			assert.Equal(t, 0, len(c.persistedEdgesByResult))
			c.egraphMu.RUnlock()
			assert.Equal(t, 1, rebuilt.Maps, "only the map the reset keeps is due")
			assert.Assert(t, edges != graphMapPointers(c)["persistedEdgesByResult"], "persistedEdgesByResult is the map it was")
			assert.Equal(t, 0, graphMapRemoved(c)["persistedEdgesByResult"])
		})
	}
}

// A map made at its length takes the tables of its length: after a map that
// lost four fifths of its keys is copied, the heap holds what the map at the
// smaller length needs and no longer what it grew to. This reads the heap of
// the whole process, so it runs alone.
func TestCopyMapAtLengthReturnsWhatTheDeletedKeysLeft(t *testing.T) {
	// Not parallel: it reads the whole process's heap.
	started := time.Now()
	const n = 300000
	value := &sharedResult{}
	base := heapAfterCollections()
	m := make(map[sharedResultID]*sharedResult)
	for i := range n {
		m[sharedResultID(i+1)] = value
	}
	for i := range n {
		if i%5 != 0 {
			delete(m, sharedResultID(i+1))
		}
	}
	kept := len(m)
	grown := heapAfterCollections() - base

	rebuilt := copyMapAtLength(m)
	assert.Equal(t, kept, len(rebuilt))
	for id := range m {
		assert.Assert(t, rebuilt[id] == value, "key %d", id)
	}
	// m is not used again, so the collections free it.
	held := heapAfterCollections() - base
	runtime.KeepAlive(rebuilt)

	layout := heapmodel.MapLayout{SlotBytes: 16}
	fresh := layout.Bytes(kept)
	freed := int64(grown) - int64(held)
	t.Logf("%d keys of %d left: the map held %d bytes, its copy holds %d (the model at that length: %d), %d freed, in %s",
		kept, n, grown, held, fresh, freed, time.Since(started))
	assert.Assert(t, float64(held) < 1.2*float64(fresh), "the copy holds %d bytes and a map at its length takes %d", held, fresh)
	assert.Assert(t, freed > (layout.Bytes(n)-fresh)/2, "the copy freed %d bytes of the %d the grown map had over its length", freed, layout.Bytes(n)-fresh)
}
