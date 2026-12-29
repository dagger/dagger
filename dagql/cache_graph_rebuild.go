package dagql

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"time"

	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/util/heapmodel"
)

// A Go map never gives back the tables it grew to, so the maps of the cache's
// graph, which grow with the cache and lose their keys when a prune removes
// results, hold after a prune the tables of their peak. The runtime exposes no
// map's number of tables, so each map counts the keys deleted from it since it
// was made (mapSlack), and a prune that has removed results copies each map
// whose count says it may hold twice the tables its length needs into a new map
// made at its length (rebuildGraphMaps).

// mapSlack counts the keys deleted from one map since the map was made at its
// length: since the cache started, or since the last rebuild. Every deletion of
// a present key counts, whichever path made it, so the count also bounds what
// keys replaced at a steady length add: a table that tombstones fill grows
// without gaining a key. It is guarded by egraphMu, as the map is.
type mapSlack struct {
	removed int
}

// due reports whether a map of length entries is selected for a rebuild: the
// tables the model gives (heapmodel.MapTables) to length plus the keys deleted from
// the map since it was made are at least twice the tables it gives to length. The
// map held at most that many keys at its peak, and a copy made at its length
// starts with the model's tables for length.
//
// The rule is the model's thresholds, and nothing more. It does not bound the
// tables the map holds, which the model does not know: the runtime splits tables
// one at a time, so a map can hold a number of tables between two powers of two (a
// map of 1,792 entries can hold three tables where the model gives two), and a
// copy made at the length can take more than the model gives it. The rule can
// therefore select a map whose copy gains nothing, and select it again at the next
// prune after one replaced key, because the count starts again at its first
// deletion, which costs the map's length once for each prune. It can also leave a
// map whose copy would free a table, when the model's tables for length plus the
// deletions fall short of twice those for length.
func (s mapSlack) due(length int) bool {
	return heapmodel.MapTables(length+s.removed) >= 2*heapmodel.MapTables(length)
}

// deleteCounted deletes k from m, and counts it in slack if m held it.
func deleteCounted[K comparable, V any](m map[K]V, k K, slack *mapSlack) {
	n := len(m)
	delete(m, k)
	if len(m) < n {
		slack.removed++
	}
}

// copyMapAtLength returns a map of the entries of m, made at their number.
// maps.Clone would not do: it keeps m's tables.
func copyMapAtLength[K comparable, V any](m map[K]V) map[K]V {
	out := make(map[K]V, len(m))
	maps.Copy(out, m)
	return out
}

// graphMapSlack are the counts of the Cache's plain maps. The indexes
// (idSetIndex, digestPostings) count their own maps.
type graphMapSlack struct {
	resultsByID            mapSlack
	resultIndexedDigests   mapSlack
	persistedEdgesByResult mapSlack
	entriesByRecipe        mapSlack
	egraphTerms            mapSlack
	termInputProvenance    mapSlack
	eqClassToDigests       mapSlack
	egraphDigestToClass    mapSlack
}

// graphMap is one map of the cache's graph that a prune may rebuild.
type graphMap struct {
	name string
	// due reports whether the map may hold twice the tables its length needs.
	due func() bool
	// rebuild replaces the map by a copy made at its length, and returns the
	// entries it copied.
	rebuild func() int
	// entries is the map's length, and removed its count of deleted keys
	// (mapSlack): what the estimate reports for each map.
	entries, removed func() int
}

func graphMapOf[K comparable, V any](name string, m *map[K]V, slack *mapSlack) graphMap {
	return graphMap{
		name: name,
		due:  func() bool { return slack.due(len(*m)) },
		rebuild: func() int {
			*m = copyMapAtLength(*m)
			slack.removed = 0
			return len(*m)
		},
		entries: func() int { return len(*m) },
		removed: func() int { return slack.removed },
	}
}

func idSetIndexMaps[K comparable, V cmp.Ordered](name string, x *idSetIndex[K, V]) []graphMap {
	return []graphMap{
		graphMapOf(name+".one", &x.one, &x.oneSlack),
		graphMapOf(name+".many", &x.many, &x.manySlack),
	}
}

// GraphMapCount is how many maps of the graph a prune may rebuild, which the
// estimate reports the length and the count of deleted keys of (graphMaps).
const GraphMapCount = 35

// graphMapNames are the names of the graph's maps, in the order the estimate
// reports them. A test checks that they are GraphMapCount of them, which no check
// at the start of the engine does: a count that is out of date leaves a map out
// of the report and fails the test.
var graphMapNames = func() (names [GraphMapCount]string) {
	for i, m := range (&Cache{}).graphMaps() {
		if i < len(names) {
			names[i] = m.name
		}
	}
	return names
}()

// GraphMapName is the name of the i-th map of the graph in the estimate's
// GraphMapEntries and GraphMapRemoved.
func GraphMapName(i int) string {
	return graphMapNames[i]
}

// graphMapList is graphMaps, made once for the cache.
func (c *Cache) graphMapList() []graphMap {
	c.graphMapsOnce.Do(func() { c.graphMapsList = c.graphMaps() })
	return c.graphMapsList
}

// graphMaps are the maps a prune rebuilds when they are due: the maps of the
// graph that grow with the results, terms, classes and digests, and so shrink
// with them, and those of the read index. Per-key sets and slices indexed by
// class number are not here.
func (c *Cache) graphMaps() []graphMap {
	s := &c.graphSlack
	out := []graphMap{
		graphMapOf("resultsByID", &c.resultsByID, &s.resultsByID),
		graphMapOf("resultIndexedDigests", &c.resultIndexedDigests, &s.resultIndexedDigests),
		graphMapOf("persistedEdgesByResult", &c.persistedEdgesByResult, &s.persistedEdgesByResult),
		graphMapOf("entriesByRecipe", &c.entriesByRecipe, &s.entriesByRecipe),
		graphMapOf("egraphTerms", &c.egraphTerms, &s.egraphTerms),
		graphMapOf("termInputProvenance", &c.termInputProvenance, &s.termInputProvenance),
		graphMapOf("eqClassToDigests", &c.eqClassToDigests, &s.eqClassToDigests),
		graphMapOf("egraphDigestToClass", &c.egraphDigestToClass, &s.egraphDigestToClass),
		graphMapOf("egraphResultsByDigest.one", &c.egraphResultsByDigest.one, &c.egraphResultsByDigest.oneSlack),
		graphMapOf("egraphResultsByDigest.rest", &c.egraphResultsByDigest.rest, &c.egraphResultsByDigest.restSlack),
	}
	out = append(out, idSetIndexMaps("egraphTermsByTermDigest", &c.egraphTermsByTermDigest)...)
	out = append(out, idSetIndexMaps("inputEqClassToTerms", &c.inputEqClassToTerms)...)
	out = append(out, idSetIndexMaps("outputEqClassToTerms", &c.outputEqClassToTerms)...)
	out = append(out, idSetIndexMaps("resultOutputEqClasses", &c.resultOutputEqClasses)...)
	out = append(out, idSetIndexMaps("outputEqClassResults", &c.outputEqClassResults)...)
	out = append(out, idSetIndexMaps("termResults", &c.termResults)...)
	out = append(out, idSetIndexMaps("resultTerms", &c.resultTerms)...)
	// The read index's (cache_reads.go): the plans of the module functions that
	// were recorded and the terms that find them again. They grow with the
	// records and lose their keys with the results the records answer for.
	r := &c.reads
	out = append(out,
		graphMapOf("readPlansByBucket", &r.plansByBucket, &r.slack.plansByBucket),
		graphMapOf("readPlans", &r.plans, &r.slack.plans),
		graphMapOf("readTerms", &r.terms, &r.slack.terms),
	)
	out = append(out, idSetIndexMaps("readTermsByKey", &r.termsByKey)...)
	out = append(out, idSetIndexMaps("readTermsByResult", &r.termsByResult)...)
	out = append(out, idSetIndexMaps("readTermsBySlot", &r.termsBySlot)...)
	out = append(out, idSetIndexMaps("readInputEqClassToTerms", &r.inputEqClassToTerms)...)
	return out
}

// GraphMapRebuild is what one prune's rebuild of the graph's maps did.
type GraphMapRebuild struct {
	// Maps is how many maps it rebuilt, and Entries how many entries it
	// copied in all.
	Maps    int
	Entries int
	// Duration is the time from its start to its end, the waits for the graph
	// lock included, and LongestHold the longest the graph lock was held to
	// rebuild one map.
	Duration    time.Duration
	LongestHold time.Duration
}

// rebuiltGraphMap is one map a rebuild replaced.
type rebuiltGraphMap struct {
	name    string
	entries int
	hold    time.Duration
}

// rebuildGraphMaps copies each map of the graph that may hold twice the tables
// its length needs (mapSlack.due) into a map made at its length. A prune that
// removed results runs it as its last step. It holds the graph lock for writing
// for one map at a time, and not at all when no map is due.
//
// A swap changes no map's content, and no code keeps a map across a hold of the
// graph lock except one walk: a read of the store in pieces (walkStoreLocked)
// ranges over resultsByID and egraphTerms while it lets the lock go between
// steps. It already tolerates the map changing there: a key added or deleted
// meanwhile may or may not be visited, and the writers' notes make the save read
// it again. After a swap it goes on over the old map, which no writer changes, so
// it misses what the writers did after the swap, as it may miss any change.
func (c *Cache) rebuildGraphMaps(ctx context.Context) GraphMapRebuild {
	started := time.Now()
	var report GraphMapRebuild
	var rebuilt []rebuiltGraphMap

	var due []graphMap
	read := c.readLockGraphAs(ctx, "dagql.prune.rebuildDue", workUpkeep)
	for _, m := range c.graphMapList() {
		if m.due() {
			due = append(due, m)
		}
	}
	c.runlockGraphAs(&read)

	for _, m := range due {
		if ctx.Err() != nil {
			break
		}
		step := c.lockGraphAs(ctx, "dagql.prune.rebuildMap")
		held := time.Now()
		entries := 0
		// The map may have changed since it was found due.
		ok := m.due()
		if ok {
			entries = m.rebuild()
		}
		hold := time.Since(held)
		c.unlockGraphAs(step)
		if c.testGraphMapRebuilt != nil {
			c.testGraphMapRebuilt(m.name)
		}
		if !ok {
			continue
		}
		report.Maps++
		report.Entries += entries
		if hold > report.LongestHold {
			report.LongestHold = hold
		}
		rebuilt = append(rebuilt, rebuiltGraphMap{name: m.name, entries: entries, hold: hold})
	}
	report.Duration = time.Since(started)

	if report.Maps > 0 {
		details := make([]string, len(rebuilt))
		for i, m := range rebuilt {
			details[i] = fmt.Sprintf("%s: %d entries, held %s", m.name, m.entries, m.hold)
		}
		slog.InfoContext(ctx, "dagql prune rebuilt graph maps",
			"maps", report.Maps,
			"entries", report.Entries,
			"duration", report.Duration,
			"longestHold", report.LongestHold,
			"rebuilt", details)
		c.traceGraphMapsRebuilt(ctx, report, details)
	}
	return report
}
