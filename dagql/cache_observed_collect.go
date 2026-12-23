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
// Only a record says what was not read. A call that may read, answered with a
// result whose record doesn't name it, as one from the remote cache, counts as
// having read all of every observed directory it took. So does the call that
// made a result the work depends on. A module call may also have read what a
// module's context holds, which no input of it says, and only a record of it
// that names the call as executed here (ObservedRecord.Executed) says it did
// not: a result from the remote cache has none, and neither does a call the
// cache learned as another way to get a result.
//
// The cache can answer a call with a result that an equal call made from other
// results, which the work then borrows: another package's empty file, say. The
// value is what the work's own call makes of what it took, so that stands for
// what the result's own call took, which the work never depended on.

// observedTypes names the types of the results that are observed directories.
var observedTypes sync.Map

// ObservedType declares that the results of the type named name are
// directories that only runs which record what they read may read.
func ObservedType(name string) {
	observedTypes.Store(name, struct{}{})
}

// observedRuns names the fields, as "Type.field", whose runs may read observed
// directories their calls take, each with how to tell that a result of one is
// still to be made by its run, or nil.
var observedRuns sync.Map

// ObservedRun declares that the run of the field named field that returns the
// type named typeName records what it reads of observed directories. notRun, if
// not nil, reports whether a result's run has yet to happen, which has then read
// nothing. A module's functions always may read.
func ObservedRun(typeName, field string, notRun func(AnyResult) bool) {
	observedRuns.Store(typeName+"."+field, notRun)
}

// isObservedRun reports whether running call may read an observed directory it
// takes. A call that names a part of a value, a field of an object or an item of
// a list, runs nothing that reads: what made the value did, and its record says
// what. Most parts are results no call of theirs ever made, so none has a record
// of its own.
func isObservedRun(call *ResultCall) bool {
	if call == nil || call.Kind != ResultCallKindField || call.Trivial || call.Nth != 0 {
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

// isModuleRun reports whether call is a module function's call, which may read
// what a module's context holds as no other call does.
func isModuleRun(call *ResultCall) bool {
	return isObservedRun(call) && call.Module != nil
}

// stillToRun reports whether the run of call that makes res has yet to happen.
// A module function has run once it is answered, so only a field that says how
// to tell can be.
func stillToRun(call *ResultCall, res *sharedResult) bool {
	if res == nil || call.Module != nil || call.Type == nil {
		return false
	}
	declared, _ := observedRuns.Load(call.Type.NamedType + "." + call.Field)
	notRun, _ := declared.(func(AnyResult) bool)
	return notRun != nil && notRun(Result[Typed]{shared: res})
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
// through res: it is an observed directory, has a record that says what a run
// read, is a module call's result with no evidence that the call executed in
// this cache, or depends on a result of which that is so. It reports whether
// that changed. Requires egraphMu for writing.
func (c *Cache) setObservedBelowLocked(res *sharedResult) bool {
	below := isObservedDirectory(res) || c.observedToVisitLocked(res) || slices.ContainsFunc(res.deps, func(id sharedResultID) bool {
		dep := c.resultsByID[id]
		return dep != nil && dep.observedBelow()
	})
	if below == res.observedBelow() {
		return false
	}
	res.setObservedBelow(below)
	return true
}

// observedToVisitLocked reports whether a walk for observed records has
// something to find at res itself: a record that says what a run read, or the
// result of a module call that no record says executed here, which the work
// that is handed it may have read context through (CollectObservedReads). Most
// results of module calls have a record that only says they did. Requires
// egraphMu.
func (c *Cache) observedToVisitLocked(res *sharedResult) bool {
	if entry := c.observedByResult[res.id]; entry != nil {
		if entry.record.hasFacts() {
			return true
		}
		if entry.record.Made {
			return false
		}
	}
	return isModuleRun(res.loadResultCall())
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
	// failed are the inputs of the calls that failed, and what else was read in a
	// way no record tells of (ReadAllObserved). What the runs of a failed call
	// read is in no record the work can find, and the work may carry on.
	failed map[sharedResultID]struct{}
	// answers are the calls that may read and the results they were answered
	// with, which another call may have made.
	answers []observedAnswer
	// given are the receiver and arguments of the call whose work this is.
	given []sharedResultID
	// answeredWith are all the results that calls of the work were answered with.
	answeredWith map[sharedResultID]struct{}
	// byHandle are the results that the work loaded by their handle, as a
	// client does that loads a result it was told. A call of the work may have
	// answered with the same result as well: the work got it both ways.
	byHandle map[sharedResultID]struct{}
	// borrowed are the results that calls of the work were answered with and an
	// equal call made from other results. own are those that a call of the work
	// made from the same results, which it so doesn't only borrow.
	borrowed map[sharedResultID]observedBorrowed
	own      map[sharedResultID]struct{}
	// released is set once the collector holds nothing (Release).
	released bool
	// readsContext is set when the work read what a module's context holds
	// through a call of its own (MarkReadsContext).
	readsContext bool
	// told is set when the work was told what no record of what it read can
	// hold, as by a user's answer to a question it asked (MarkWorkTold).
	told bool
}

// MarkReadsContext says that the call under ctx reads what a module's context
// holds, through an argument it resolves itself, as a contextual argument. The
// work of every call that this one is made under, up to the outermost, read it,
// and its record says so (ObservedRecord.ReadsContext). What it read is in no
// key, and in none of the directories those calls observe.
//
// A call made with no work collecting does nothing: its own arguments are in
// its key.
func MarkReadsContext(ctx context.Context) {
	observedCollectorFrom(ctx).markReadsContext()
}

// markReadsContext says that the work col collects, and the work of every
// collector above it, read what a module's context holds.
func (col *ObservedCollector) markReadsContext() {
	for ; col != nil; col = col.parent {
		col.collect(func() { col.readsContext = true })
	}
}

// ReadsContext reports whether the work col collects read what a module's
// context holds (MarkReadsContext).
func (col *ObservedCollector) ReadsContext() bool {
	if col == nil {
		return false
	}
	col.mu.Lock()
	defer col.mu.Unlock()
	return col.readsContext
}

// MarkWorkTold says that the work collected under ctx was told something that
// no read of an observed directory holds, as by the answer to a question it
// asked the user. What the work did may depend on that, which nothing in its
// key says, so what it read of its observed directories can't stand for it:
// HandedObservedReads and CollectObservedReads report unknown for it, and for
// the work of every call that this one is made under, up to the outermost.
//
// A call made with no work collecting does nothing.
func MarkWorkTold(ctx context.Context) {
	observedCollectorFrom(ctx).markTold()
}

// markTold says that the work col collects, and the work of every collector
// above it, was told what no record holds.
func (col *ObservedCollector) markTold() {
	for ; col != nil; col = col.parent {
		col.collect(func() { col.told = true })
	}
}

// foldReadsContext says that the work col collects read what a module's
// context holds, if read is set: a result it was handed or answered with, or
// that one depends on, has a record that says so.
func (col *ObservedCollector) foldReadsContext(read bool) {
	if col == nil || !read {
		return
	}
	col.collect(func() { col.readsContext = true })
}

// Release drops what col collected, and has it keep nothing more. Its owner
// calls it once done with it: what holds a collector, such as the metadata of
// an exec, may live as long as a cached result.
func (col *ObservedCollector) Release() {
	if col == nil {
		return
	}
	col.mu.Lock()
	defer col.mu.Unlock()
	col.released = true
	col.handed, col.failed, col.answers = nil, nil, nil
	col.given, col.answeredWith, col.byHandle, col.borrowed, col.own = nil, nil, nil, nil, nil
}

// collect calls add, with col locked, unless col keeps nothing.
func (col *ObservedCollector) collect(add func()) {
	col.mu.Lock()
	defer col.mu.Unlock()
	if !col.released {
		add()
	}
}

type observedAnswer struct {
	call   *ResultCall
	result sharedResultID
}

// observedBorrowed is a borrowed result: made is what its own call took, and
// took what the work's calls it answered took.
type observedBorrowed struct {
	made, took []sharedResultID
}

// answered records that call was answered with res.
func (col *ObservedCollector) answered(call *ResultCall, res AnyResult) {
	if call == nil || res == nil {
		return
	}
	// A result the cache doesn't hold was made just now, for this call alone:
	// what its run was handed, the work was handed.
	shared := res.cacheSharedResult()
	if shared == nil || shared.id == 0 {
		return
	}
	run := isObservedRun(call)
	// Whether the result is one that an equal call made, and from what.
	var op, madeOp digest.Digest
	var took, made []sharedResultID
	if madeBy := shared.loadResultCall(); madeBy != nil {
		op, took = call.operation()
		madeOp, made = madeBy.operation()
	}
	equal := op != "" && op == madeOp
	for ; col != nil; col = col.parent {
		col.collect(func() {
			if run {
				col.answers = append(col.answers, observedAnswer{call: call, result: shared.id})
			}
			if col.answeredWith == nil {
				col.answeredWith = map[sharedResultID]struct{}{}
			}
			col.answeredWith[shared.id] = struct{}{}
			switch {
			case !equal:
			case slices.Equal(took, made):
				if col.own == nil {
					col.own = map[sharedResultID]struct{}{}
				}
				col.own[shared.id] = struct{}{}
			default:
				if col.borrowed == nil {
					col.borrowed = map[sharedResultID]observedBorrowed{}
				}
				all := slices.Concat(col.borrowed[shared.id].took, took)
				slices.Sort(all)
				col.borrowed[shared.id] = observedBorrowed{made: made, took: slices.Compact(all)}
			}
		})
	}
}

type observedCollectorKey struct{}

// NewObservedCollector returns a collector for the work of call, if it is that
// of one call, whose gets also reach the one ctx collects into, if any.
func NewObservedCollector(ctx context.Context, call *ResultCall) *ObservedCollector {
	return &ObservedCollector{parent: observedCollectorFrom(ctx), given: call.inputResultIDs()}
}

// WithObservedCollector returns ctx with what its work is handed collected
// into collector. A nil one leaves ctx as it is.
func WithObservedCollector(ctx context.Context, collector *ObservedCollector) context.Context {
	if collector == nil {
		return ctx
	}
	return context.WithValue(ctx, observedCollectorKey{}, collector)
}

// withObservedCollectorOf returns ctx with what its work is handed collected
// into the collector of from, and into none if from has none. It is not
// WithObservedCollector, which leaves a ctx that already has a collector with
// it when given none.
func withObservedCollectorOf(ctx, from context.Context) context.Context {
	return context.WithValue(ctx, observedCollectorKey{}, observedCollectorFrom(from))
}

func observedCollectorFrom(ctx context.Context) *ObservedCollector {
	collector, _ := ctx.Value(observedCollectorKey{}).(*ObservedCollector)
	return collector
}

// hand records that the work was handed res. Requires egraphMu.
func (col *ObservedCollector) hand(res *sharedResult) {
	for ; col != nil; col = col.parent {
		col.collect(func() {
			if col.handed == nil {
				col.handed = map[sharedResultID]struct{}{}
			}
			col.handed[res.id] = struct{}{}
		})
	}
}

// loadedByHandle records that the work loaded res by its handle, which it got
// from where its own calls don't say. A call of the work may also answer with
// res, before or after: the work got it both ways, and the way by handle has
// the history of the result whole.
func (col *ObservedCollector) loadedByHandle(res AnyResult) {
	if col == nil || res == nil {
		return
	}
	shared := res.cacheSharedResult()
	if shared == nil || shared.id == 0 {
		return
	}
	for ; col != nil; col = col.parent {
		col.collect(func() {
			if col.byHandle == nil {
				col.byHandle = map[sharedResultID]struct{}{}
			}
			col.byHandle[shared.id] = struct{}{}
		})
	}
}

// fail records that call failed. A module call that failed may have read what a
// module's context holds before it did, and no record of its result says so,
// as it made none: the work that caught the error counts as having read it. So
// does a caller that joined the call and got the error, though what the call
// read was marked on the collector of the caller that made it.
func (col *ObservedCollector) fail(call *ResultCall) {
	col.readAll(call.inputResultIDs())
	if isModuleRun(call) {
		col.markReadsContext()
	}
}

// readAll records that all of every observed directory that the results ids
// are or depend on may have been read.
func (col *ObservedCollector) readAll(ids []sharedResultID) {
	for ; col != nil; col = col.parent {
		col.collect(func() {
			if col.failed == nil {
				col.failed = map[sharedResultID]struct{}{}
			}
			for _, id := range ids {
				col.failed[id] = struct{}{}
			}
		})
	}
}

// observedWork is what a collector has collected.
type observedWork struct {
	handed, failed []sharedResultID
	answers        []observedAnswer
	// held are the results that no call of the work answered it with, that it
	// loaded by their handle, or that it was given: what it got from where its
	// own calls don't say, as by the handle of a result a client was told.
	held []sharedResultID
	// borrowed are the results that the work only borrowed.
	borrowed map[sharedResultID]observedBorrowed
	// told is set if the work was told what no record holds (MarkWorkTold).
	told bool
}

func (col *ObservedCollector) collected() (work observedWork) {
	col.mu.Lock()
	defer col.mu.Unlock()
	work.told = col.told
	for id := range col.handed {
		work.handed = append(work.handed, id)
		// A call that answered with the result says how the work got it by
		// that call, not by the handle.
		_, answered := col.answeredWith[id]
		_, byHandle := col.byHandle[id]
		if !answered || byHandle {
			work.held = append(work.held, id)
		}
	}
	for id := range col.failed {
		work.failed = append(work.failed, id)
	}
	work.answers = slices.Clone(col.answers)
	for _, id := range col.given {
		if _, ok := col.handed[id]; ok {
			work.held = append(work.held, id)
		}
	}
	for id, borrowed := range col.borrowed {
		if _, ok := col.own[id]; ok {
			continue
		}
		if work.borrowed == nil {
			work.borrowed = map[sharedResultID]observedBorrowed{}
		}
		work.borrowed[id] = borrowed
	}
	return work
}

// inputResultIDs returns the results call takes: its receiver and arguments.
func (frame *ResultCall) inputResultIDs() []sharedResultID {
	if frame == nil {
		return nil
	}
	_, ids := frame.operation()
	return ids
}

// operation returns what call does apart from which results it takes, and those
// results, sorted: its receiver, its arguments and its module. The implicit
// inputs that records leave out are no part of it (see LeaveOutOfRecords): a
// call that differs from another only in one does what the other does, as
// far as what it reads goes. The digest is empty if the call can't be told.
func (frame *ResultCall) operation() (digest.Digest, []sharedResultID) {
	var ids []sharedResultID
	op, err := frame.digestWithInputsLeaving(func(ref *ResultCallRef) (digest.Digest, error) {
		switch {
		case ref.ResultID != 0:
			ids = append(ids, sharedResultID(ref.ResultID))
		case ref.Call != nil:
			inner, took := ref.Call.operation()
			ids = append(ids, took...)
			return inner, nil
		}
		return observedArgDigest, nil
	}, LeftOutOfRecords)
	if err != nil {
		op = ""
	}
	slices.Sort(ids)
	return op, slices.Compact(ids)
}

// executionName names the module call frame for the evidence that it executed
// in this cache (ObservedRecord.Executed): its content-preferred digest, which
// counts each result the call takes by its content where that is known, and
// has every implicit input, among them the kind of source its module reads its
// context from.
//
// A call asked again in another session takes results of its own, which the
// cache finds equal to the first session's by their content, and it has the
// name of the first. A call on a receiver of other content, or of another
// kind, has another, so a call that the cache taught as another way to get the
// result of one that executed has none. It is empty if the call can't be told.
// It can derive, so it is not called with the graph lock held.
func (c *Cache) executionName(frame *ResultCall) digest.Digest {
	name, err := frame.deriveContentPreferredDigest(c)
	if err != nil {
		return ""
	}
	return name
}

// walkObservedLocked calls visit once for each result among ids and what they
// depend on that is observedBelow. For a result in borrowed, what the work's
// calls took stands for what the result's own call took. Requires egraphMu.
func (c *Cache) walkObservedLocked(ids []sharedResultID, borrowed map[sharedResultID]observedBorrowed, visit func(*sharedResult)) {
	seen := map[sharedResultID]struct{}{}
	for queue := slices.Clone(ids); len(queue) > 0; {
		id := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		res := c.resultsByID[id]
		if res == nil {
			continue
		}
		instead, isBorrowed := borrowed[id]
		queue = append(queue, instead.took...)
		if !res.observedBelow() {
			continue
		}
		visit(res)
		for _, dep := range res.deps {
			// The value may hold what its own call took, as a File holds its
			// directory, which says nothing of what the work depends on.
			if !isBorrowed || !slices.Contains(instead.made, dep) {
				queue = append(queue, dep)
			}
		}
	}
}

// walkWorkLocked calls visit once for each result among ids, and what they
// depend on, that work depends on. What the work was given or got from where its
// own calls don't say came with its own history, so all that it depends on is
// walked as well. Requires egraphMu.
func (c *Cache) walkWorkLocked(work observedWork, ids []sharedResultID, visit func(*sharedResult)) {
	seen := map[sharedResultID]struct{}{}
	once := func(res *sharedResult) {
		if _, ok := seen[res.id]; !ok {
			seen[res.id] = struct{}{}
			visit(res)
		}
	}
	c.walkObservedLocked(ids, work.borrowed, once)
	// Only those among ids: a walk for what a failed call took has no use for
	// what else the work holds.
	c.walkObservedLocked(among(work.held, ids), nil, once)
}

// among returns those of subset that are in ids, in the order of subset. It reads
// each list once. A walk holds the egraph lock, so scanning ids with
// slices.Contains for each of subset, which takes the product of their lengths,
// would keep other cache work waiting.
func among(subset, ids []sharedResultID) []sharedResultID {
	if len(subset) == 0 || len(ids) == 0 {
		return nil
	}
	in := make(map[sharedResultID]struct{}, len(ids))
	for _, id := range ids {
		in[id] = struct{}{}
	}
	var found []sharedResultID
	for _, id := range subset {
		if _, ok := in[id]; ok {
			found = append(found, id)
		}
	}
	return found
}

// observedDirectories returns the content digests of the observed directories
// among ids and what they depend on for work, sorted.
func (c *Cache) observedDirectories(ctx context.Context, work observedWork, ids []sharedResultID) ([]digest.Digest, error) {
	var found []*sharedResult
	read := c.readLockGraphGathered(ctx, workOther)
	c.walkWorkLocked(work, ids, func(res *sharedResult) {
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
	return c.observedDirectories(ctx, observedWork{}, call.inputResultIDs())
}

// ReadAllObserved records that the work of ctx may have read all of every
// observed directory that results are or depend on, as a field does that reads
// them in a way no record tells of.
func ReadAllObserved(ctx context.Context, results ...AnyResult) {
	var ids []sharedResultID
	for _, res := range results {
		if res == nil {
			continue
		}
		if shared := res.cacheSharedResult(); shared != nil && shared.id != 0 {
			ids = append(ids, shared.id)
		}
	}
	observedCollectorFrom(ctx).readAll(ids)
}

// HandedObservedReads is CollectObservedReads of the directories in sources, the
// work's inputs, and of every other observed directory that the work was
// handed, as a client that loads one by its ID is, or that a record of what it
// was handed or answered with says was read. Those are marked ByID.
func (c *Cache) HandedObservedReads(ctx context.Context, collector *ObservedCollector, sources []digest.Digest) (_ []ObservedReads, unknown bool, _ error) {
	work := collector.collected()
	unknown = work.told
	ids := slices.Concat(work.handed, work.failed)
	for _, answer := range work.answers {
		ids = append(ids, answer.result)
	}
	found, err := c.observedDirectories(ctx, work, ids)
	if err != nil {
		return nil, false, err
	}
	read := c.readLockGraphGathered(ctx, workOther)
	c.walkWorkLocked(work, ids, func(res *sharedResult) {
		if entry := c.observedByResult[res.id]; entry != nil {
			unknown = unknown || entry.record.ReadsUnknown
			for _, reads := range slices.Concat(entry.record.Reads, entry.record.Also) {
				found = append(found, reads.Source)
			}
		}
	})
	read.Unlock()
	all := slices.Concat(sources, found)
	slices.Sort(all)
	all = slices.Compact(all)
	// Whether the work read what a module's context holds is told the same
	// way, when it has no observed directory to read.
	out, _, err := c.CollectObservedReads(ctx, collector, all)
	if err != nil {
		return nil, false, err
	}
	if len(all) == 0 {
		return nil, unknown, nil
	}
	for i := range out {
		out[i].ByID = !slices.Contains(sources, out[i].Source)
	}
	return out, unknown, nil
}

// CollectObservedReads returns what the work handed to collector read of each
// of the observed directories in sources: the union of what the records of
// those results, and of what they depend on, say. A directory's reads are not
// complete if any run that observed it didn't see them all, a call that took
// it has no record, or a call that took it failed. None are, and unknown is
// set, if one of those results says reads are unknown, or if the work was told
// what no record holds (MarkWorkTold). If one says its work read what a
// module's context holds, so did the work of collector
// (ObservedCollector.ReadsContext).
func (c *Cache) CollectObservedReads(ctx context.Context, collector *ObservedCollector, sources []digest.Digest) (_ []ObservedReads, unknown bool, _ error) {
	work := collector.collected()
	unknown = work.told
	var found []ObservedReads
	// ran are the calls that may read, each with its result and the record that
	// has to name it.
	type run struct {
		call   *ResultCall
		result *sharedResult
		record *ObservedRecord
	}
	var ran []run
	read := c.readLockGraphGathered(ctx, workOther)
	recordOf := func(id sharedResultID) *ObservedRecord {
		if entry := c.observedByResult[id]; entry != nil {
			return entry.record
		}
		return nil
	}
	c.walkWorkLocked(work, work.handed, func(res *sharedResult) {
		record := recordOf(res.id)
		if record != nil {
			found = append(found, record.Reads...)
			found = append(found, record.Also...)
		}
		if call := res.loadResultCall(); isObservedRun(call) {
			ran = append(ran, run{call: call, result: res, record: record})
		}
	})
	reached := slices.Concat(work.handed, work.failed)
	for _, answer := range work.answers {
		ran = append(ran, run{call: answer.call, result: c.resultsByID[answer.result], record: recordOf(answer.result)})
		reached = append(reached, answer.result)
	}
	var readsContext bool
	c.walkWorkLocked(work, reached, func(res *sharedResult) {
		if record := recordOf(res.id); record != nil {
			unknown = unknown || record.ReadsUnknown
			readsContext = readsContext || record.ReadsContext
		}
	})
	read.Unlock()

	// What a failed call took may all have been read.
	all, err := c.observedDirectories(ctx, work, work.failed)
	if err != nil {
		return nil, false, err
	}
	// So may what a call with no record of it took. A collection has many runs
	// over the same inputs, so one walk names them all, as observedRun does
	// each, and one more finds what those with no record took.
	names := newRecordNamesWalk(c)
	var uncovered []sharedResultID
	for _, run := range ran {
		// A module call that no record says executed in this cache may have
		// read what a module's context holds, as one an imported result, or a
		// call another cache taught, stands for: neither the key of the work nor
		// its observed directories hold that.
		if isModuleRun(run.call) && !readsContext && !run.record.executedBy(c.executionName(run.call)) {
			readsContext = true
		}
		if run.record != nil {
			name, err := run.call.digestWithInputsLeaving(names.refDigest, names.leaveOut)
			if err != nil {
				return nil, false, fmt.Errorf("name call %s: %w", run.call.Field, err)
			}
			if run.record.covers(name) {
				continue
			}
		}
		// A run still to come has read nothing: its record is found by whatever
		// is handed what it makes. A run that failed is among failed.
		if stillToRun(run.call, run.result) {
			continue
		}
		uncovered = append(uncovered, run.call.inputResultIDs()...)
	}
	collector.foldReadsContext(readsContext)
	took, err := c.observedDirectories(ctx, work, uncovered)
	if err != nil {
		return nil, false, err
	}
	all = append(all, took...)
	if unknown {
		all = append(all, sources...)
	}
	for _, source := range all {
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
	return out, unknown, nil
}

// add makes reads the union of itself and other, which are of one directory.
func (reads *ObservedReads) add(other ObservedReads) {
	reads.ByID = reads.ByID || other.ByID
	if !reads.Complete || !other.Complete {
		*reads = ObservedReads{Mount: reads.Mount, Source: reads.Source, ByID: reads.ByID}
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
	at := map[digest.Digest]int{}
	for _, reads := range slices.Concat(a, b) {
		i, ok := at[reads.Source]
		if !ok {
			i = len(out)
			at[reads.Source] = i
			out = append(out, ObservedReads{Source: reads.Source, Complete: true})
		}
		out[i].add(reads)
	}
	return out
}
