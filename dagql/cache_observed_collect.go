package dagql

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/opencontainers/go-digest"
)

// A result depends on what its call and its value name. A function that
// returns nothing, or a string, so keeps no edge to the execs its body ran,
// and neither does the result of a function it called. A call whose inputs
// hold observed directories therefore collects the results its work is
// handed, and gives its own result what their records say was read of those
// directories (CollectObservedReads).
//
// Only a record says what was not read. A result of a call that may read, with
// no record of its run, such as one from the remote cache, counts as having
// read all of every observed directory the call took.

// observedTypes names the types of the results that are observed directories.
var observedTypes sync.Map

// ObservedType declares that the results of the type named name are
// directories that only runs which record what they read may read.
func ObservedType(name string) {
	observedTypes.Store(name, struct{}{})
}

// observedRuns names the fields, as "Type.field", whose runs may read observed
// directories their calls take.
var observedRuns sync.Map

// ObservedRun declares that the run of the field named field that returns the
// type named typeName records what it reads of observed directories. A module's
// functions always may read.
func ObservedRun(typeName, field string) {
	observedRuns.Store(typeName+"."+field, struct{}{})
}

// isObservedRun reports whether running call may read an observed directory it
// takes.
func isObservedRun(call *ResultCall) bool {
	if call == nil || call.Kind != ResultCallKindField {
		return false
	}
	if call.Module != nil {
		return true
	}
	if call.Type == nil {
		return false
	}
	_, ok := observedRuns.Load(call.Type.NamedType + "." + call.Field)
	return ok
}

// isObservedDirectory reports whether res is an observed directory.
func isObservedDirectory(res *sharedResult) bool {
	call := res.loadResultCall()
	if call == nil || call.Type == nil {
		return false
	}
	_, ok := observedTypes.Load(call.Type.NamedType)
	return ok
}

// setObservedBelowLocked records whether a walk for observed records goes
// through res: it is an observed directory, has a record, or depends on a
// result of which that is so. It reports whether that changed. Requires egraphMu
// for writing.
func (c *Cache) setObservedBelowLocked(res *sharedResult) bool {
	below := isObservedDirectory(res) || c.observedByResult[res.id] != nil || slices.ContainsFunc(res.deps, func(id sharedResultID) bool {
		dep := c.resultsByID[id]
		return dep != nil && dep.observedBelow()
	})
	if below == res.observedBelow() {
		return false
	}
	res.setObservedBelow(below)
	return true
}

// cascadeObservedBelowLocked updates res and every result above it after res
// gained dependencies. Requires egraphMu for writing.
func (c *Cache) cascadeObservedBelowLocked(res *sharedResult) {
	for queue := []*sharedResult{res}; len(queue) > 0; queue = queue[1:] {
		if !c.setObservedBelowLocked(queue[0]) {
			continue
		}
		for _, id := range queue[0].depParents {
			if parent := c.resultsByID[id]; parent != nil {
				queue = append(queue, parent)
			}
		}
	}
}

// ObservedCollector collects what the work of one call is handed.
type ObservedCollector struct {
	// parent is the collector of the work the call is made under, which this
	// call's work is part of.
	parent *ObservedCollector

	mu     sync.Mutex
	handed map[sharedResultID]struct{}
	// failed are the inputs of the calls that failed. What such a call's runs
	// read is in no record the work can find, and the work may carry on.
	failed map[sharedResultID]struct{}
}

type observedCollectorKey struct{}

// NewObservedCollector returns a collector, whose gets also reach the one ctx
// collects into, if any.
func NewObservedCollector(ctx context.Context) *ObservedCollector {
	return &ObservedCollector{parent: observedCollectorFrom(ctx)}
}

// WithObservedCollector returns ctx with what its work is handed collected
// into collector. A nil one leaves ctx as it is.
func WithObservedCollector(ctx context.Context, collector *ObservedCollector) context.Context {
	if collector == nil {
		return ctx
	}
	return context.WithValue(ctx, observedCollectorKey{}, collector)
}

func observedCollectorFrom(ctx context.Context) *ObservedCollector {
	collector, _ := ctx.Value(observedCollectorKey{}).(*ObservedCollector)
	return collector
}

func (col *ObservedCollector) hand(id sharedResultID) {
	for ; col != nil; col = col.parent {
		col.mu.Lock()
		if col.handed == nil {
			col.handed = map[sharedResultID]struct{}{}
		}
		col.handed[id] = struct{}{}
		col.mu.Unlock()
	}
}

// fail records that call failed.
func (col *ObservedCollector) fail(call *ResultCall) {
	ids := call.inputResultIDs()
	for ; col != nil; col = col.parent {
		col.mu.Lock()
		if col.failed == nil {
			col.failed = map[sharedResultID]struct{}{}
		}
		for _, id := range ids {
			col.failed[id] = struct{}{}
		}
		col.mu.Unlock()
	}
}

func (col *ObservedCollector) ids() (handed, failed []sharedResultID) {
	col.mu.Lock()
	defer col.mu.Unlock()
	for id := range col.handed {
		handed = append(handed, id)
	}
	for id := range col.failed {
		failed = append(failed, id)
	}
	return handed, failed
}

// inputResultIDs returns the results call takes: its receiver and arguments.
func (frame *ResultCall) inputResultIDs() []sharedResultID {
	if frame == nil {
		return nil
	}
	var ids []sharedResultID
	// The digest visits each input once. Its value is not used.
	_, _ = frame.digestWithInputs(func(ref *ResultCallRef) (digest.Digest, error) {
		switch {
		case ref.ResultID != 0:
			ids = append(ids, sharedResultID(ref.ResultID))
		case ref.Call != nil:
			ids = append(ids, ref.Call.inputResultIDs()...)
		}
		return observedArgDigest, nil
	})
	return ids
}

// walkObservedLocked calls visit once for each result among ids and what they
// depend on that is observedBelow. Requires egraphMu.
func (c *Cache) walkObservedLocked(ids []sharedResultID, visit func(*sharedResult)) {
	seen := map[sharedResultID]struct{}{}
	for queue := slices.Clone(ids); len(queue) > 0; {
		id := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		res := c.resultsByID[id]
		if res == nil || !res.observedBelow() {
			continue
		}
		visit(res)
		queue = append(queue, res.deps...)
	}
}

// observedDirectories returns the content digests of the observed directories
// among ids and what they depend on, sorted.
func (c *Cache) observedDirectories(ctx context.Context, ids []sharedResultID) ([]digest.Digest, error) {
	var found []*sharedResult
	read := c.readLockGraphGathered(ctx, workOther)
	c.walkObservedLocked(ids, func(res *sharedResult) {
		if isObservedDirectory(res) {
			found = append(found, res)
		}
	})
	read.Unlock()

	var digests []digest.Digest
	for _, res := range found {
		d, err := res.loadResultCall().deriveContentPreferredDigest(c)
		if err != nil {
			return nil, fmt.Errorf("digest observed directory %d: %w", res.id, err)
		}
		digests = append(digests, d)
	}
	slices.Sort(digests)
	return slices.Compact(digests), nil
}

// DependsOnObserved reports whether res is an observed directory or depends on
// one.
func (c *Cache) DependsOnObserved(ctx context.Context, res AnyResult) bool {
	shared := res.cacheSharedResult()
	if shared == nil {
		return false
	}
	read := c.readLockGraphGathered(ctx, workOther)
	defer read.Unlock()
	return shared.observedBelow()
}

// ObservedInputs returns the content digests of the observed directories that
// call's receiver and arguments are or depend on.
func (c *Cache) ObservedInputs(ctx context.Context, call *ResultCall) ([]digest.Digest, error) {
	return c.observedDirectories(ctx, call.inputResultIDs())
}

// CollectObservedReads returns what the work handed to collector read of each
// of the observed directories in sources: the union of what the records of
// those results, and of what they depend on, say. A directory's reads are not
// complete if any run that observed it didn't see them all, a run that took it
// left no record, or a call that took it failed.
func (c *Cache) CollectObservedReads(ctx context.Context, collector *ObservedCollector, sources []digest.Digest) ([]ObservedReads, error) {
	handed, failed := collector.ids()
	var found []ObservedReads
	read := c.readLockGraphGathered(ctx, workOther)
	c.walkObservedLocked(handed, func(res *sharedResult) {
		entry := c.observedByResult[res.id]
		if entry != nil {
			found = append(found, entry.record.Reads...)
			found = append(found, entry.record.Also...)
		}
		if call := res.loadResultCall(); isObservedRun(call) && (entry == nil || !entry.record.Ran) {
			failed = append(failed, call.inputResultIDs()...)
		}
	})
	read.Unlock()

	// What a failed call, or a run with no record, took may all have been read.
	unknown, err := c.observedDirectories(ctx, failed)
	if err != nil {
		return nil, err
	}
	for _, source := range unknown {
		found = append(found, ObservedReads{Source: source})
	}

	out := make([]ObservedReads, 0, len(sources))
	for _, source := range sources {
		reads := ObservedReads{Source: source, Complete: true}
		for _, other := range found {
			if other.Source == source {
				reads.add(other)
			}
		}
		out = append(out, reads)
	}
	return out, nil
}

// add makes reads the union of itself and other, which are of one directory.
func (reads *ObservedReads) add(other ObservedReads) {
	if !reads.Complete || !other.Complete {
		*reads = ObservedReads{Mount: reads.Mount, Source: reads.Source}
		return
	}
	union := func(a, b []string) []string {
		out := slices.Concat(a, b)
		slices.Sort(out)
		return slices.Compact(out)
	}
	reads.Looked = union(reads.Looked, other.Looked)
	reads.Listed = union(reads.Listed, other.Listed)
	reads.Absent = union(reads.Absent, other.Absent)
}

// mergeObservedReads returns the union of a and b for each directory in them.
func mergeObservedReads(a, b []ObservedReads) []ObservedReads {
	var out []ObservedReads
	for _, reads := range slices.Concat(a, b) {
		i := slices.IndexFunc(out, func(other ObservedReads) bool { return other.Source == reads.Source })
		if i < 0 {
			out = append(out, ObservedReads{Source: reads.Source, Complete: true})
			i = len(out) - 1
		}
		out[i].add(reads)
	}
	return out
}
