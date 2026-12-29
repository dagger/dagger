package dagql

import (
	"context"
	"log/slog"
	"slices"
	"sync"

	"go.opentelemetry.io/otel/attribute"

	"github.com/dagger/dagger/dagql/egraph"
	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/dagger/dagger/engine/telemetryattrs"
)

// An entry of a call that can differ (cache_runs.go) holds one run's value, and
// a lazy one holds none yet. Such an entry takes the run of another entry of
// the same call over equal inputs, once one has run it, rather than make its
// own, as a call over those inputs hits one. It takes the other's V, so it is
// of that value's class, and its parts come through part acquisition from the
// entries of that value. It does so as soon as both are known to be of one
// call: when its inputs are found equal to the other's (congruence), or when
// the other's step has run.
//
// Only the cache that would run a step decides which run it takes. So the
// service, which runs none, keeps its record of a step that hasn't run under the
// V that the sending engine gives it, until that engine names the run that it
// took (Adoption.Run).
//
// The entry keeps the V it was made with as its own name, and so do the
// following steps above it (entryName). A digest finds an entry only if a call
// with that key was answered with the entry, so what was asked over the entry
// before it took the run is answered the same after.

// entryRun is whether an entry of a call that can differ holds a run.
type entryRun uint8

const (
	// entryRunNone takes no run and gives none: an entry of a step that
	// follows from its inputs, or one with a lazy value that can take no
	// parts.
	entryRunNone entryRun = iota
	// entryUnrun has a lazy value none of whose step has completed, and which
	// can take its parts from another entry (HasPartHost). Its step may be
	// running. What it only copies, such as a container's read-only mount or
	// an exec's metadata, is none of its step and counts for nothing here or
	// in the states below (PartHost.RunCopy, LazyOperationRoute.Copies).
	entryUnrun
	// entryPartRan has run some of its step: its other parts are of that run,
	// which no other entry's are.
	entryPartRan
	// entryRan holds the run of its own step, complete.
	entryRan
	// entryAdopted holds another entry's run.
	entryAdopted
)

// runOfNewValue is the entryRun of a value its call just returned. It reads the
// value, so the caller holds no lock of the cache.
func runOfNewValue(res AnyResult) entryRun {
	if !pendingOwnRun(res) {
		return entryRan
	}
	if _, ok := UnwrapAs[HasPartHost](res); ok {
		return entryUnrun
	}
	return entryRunNone
}

// HasPendingOwnStep is implemented by a value some of whose parts its step only
// copies.
type HasPendingOwnStep interface {
	// HasPendingOwnStep reports whether the value has yet to compute
	// something its step makes. It must not perform I/O or evaluation.
	HasPendingOwnStep() bool
}

// pendingOwnRun reports whether res's value has yet to run some of its step.
func pendingOwnRun(res AnyResult) bool {
	if own, ok := UnwrapAs[HasPendingOwnStep](res); ok {
		return own.HasPendingOwnStep()
	}
	if reporting, ok := UnwrapAs[HasLazyEvaluationReporting](res); ok {
		return reporting.HasPendingLazyComputation()
	}
	return lazyEvalFuncOfResult(res) != nil
}

// servesRunLocked reports whether another entry can take res's run: res ran
// its step, and every part of it is there to take.
func (c *Cache) servesRunLocked(res *sharedResult) bool {
	return res.runState == entryRan &&
		res.boundSession == "" &&
		res.attachmentState() == resultAttachmentClean &&
		!res.refusedPayloadLocked() &&
		!c.resultExpiredAtLocked(res, c.clockNow().Unix()) &&
		c.servableLocked(res)
}

// adoptRunsLocked has each unrun entry of the calls like that of a term, which
// can differ, take a run: that of the lowest-numbered of their entries that has
// one to give and holds nothing res may not, which res then keeps. None takes one
// once a part of one of them has been lost: its call was run again for it
// (runCallForPart), and the run made for that has to be its own. It returns those
// that took one, and only joins classes. Requires egraphMu for writing.
func (c *Cache) adoptRunsLocked(ctx context.Context, term egraphTermID) (adopted []*sharedResult) {
	var sources, unrun []*sharedResult
	// An entry is of the call that made it: the rest of the term's class are
	// equal to it, or answered other calls.
	for id := range c.graph.CallEntries(term) {
		res := c.resultsByID[sharedResultID(id)]
		if res == nil {
			continue
		}
		if len(res.unavailableParts) > 0 {
			return nil
		}
		switch {
		case res.runState == entryUnrun:
			unrun = append(unrun, res)
		case c.servesRunLocked(res):
			sources = append(sources, res)
		}
	}
	if len(sources) == 0 {
		return nil
	}
	slices.SortFunc(sources, compareSharedResults)
	for _, res := range unrun {
		// res keeps the entry it takes the run from.
		i := slices.IndexFunc(sources, func(source *sharedResult) bool { return c.mayKeepLocked(res, source) })
		if i >= 0 && c.adoptRunLocked(ctx, res, sources[i]) {
			c.keepRowLocked(ctx, res, sources[i])
			adopted = append(adopted, res)
		}
	}
	return adopted
}

// adoptRunLocked has res take source's run, and joins their classes, unless its
// step is running or has run some of it, and reports whether it did. A part res
// copied, or is copying, stays as it is.
func (c *Cache) adoptRunLocked(ctx context.Context, res, source *sharedResult) bool {
	value, had := source.storedValue(), res.storedValue()
	if value == "" || had == "" || res.attachmentState() == resultAttachmentFailed {
		return false
	}
	// From here the gate refuses the entry's own step (PartHost.RunNative), so
	// its parts come through part acquisition.
	gate := res.partGateCell().loadOrCreate()
	gate.mu.Lock()
	for _, entry := range gate.groups {
		if state := entry.state; state.phase != LazyEvaluationOpen && !state.copies {
			gate.mu.Unlock()
			return false
		}
	}
	gate.managed = true
	res.partGateCell().active.Store(true)
	gate.revision++
	gate.mu.Unlock()

	was := res.ownName()
	res.renameValue(value, had)
	c.renames.Add(1)
	c.open.changes.Add(1)
	// What a record of the entry names changes: whoever knew the row is
	// sent it again.
	res.transferRevision++
	res.run = c.capturedRunLocked(source)
	res.runOfImage = source.runOfImage
	res.runState = entryAdopted
	// The run is whole (servesRunLocked), so a sync of res has nothing left to
	// complete.
	res.completeElsewhere()
	c.noteSavedEntryLocked(res.id)
	c.pendingRenames = append(c.pendingRenames, res.id)
	c.renamesPending.Store(true)
	c.noteAdoption(ctx, Adoption{Number: uint64(res.id), Replacements: res.replacements, Value: value, Was: was, Run: res.run})
	slog.DebugContext(ctx, "cache entry adopted a run", "entry", uint64(res.id), "from", uint64(source.id))
	c.graph.Join(value, had, c.clockNow().Unix())
	return true
}

// capturedRunLocked is the run that a record of res names: the one it took or was
// given, or its own once any of its step has run. It is nil for a step that
// follows from its inputs and for one that has no run yet. Requires egraphMu.
func (c *Cache) capturedRunLocked(res *sharedResult) *RunName {
	switch res.runState {
	case entryPartRan, entryRan, entryAdopted:
	default:
		return nil
	}
	if res.run != nil {
		return res.run
	}
	run := c.ownRunName(res)
	return &run
}

// requiresAll reports whether res requires every session resource other does.
func requiresAll(res, other *sharedResult) bool {
	if other.requiredSessionResources == nil {
		return true
	}
	for handle := range other.requiredSessionResources.Items() {
		if res.requiredSessionResources == nil || !res.requiredSessionResources.Contains(handle) {
			return false
		}
	}
	return true
}

// joinRunsOfLocked has the entries of res's call that haven't run take one of
// its runs, res's among them.
func (c *Cache) joinRunsOfLocked(ctx context.Context, res *sharedResult) {
	if term := c.graph.Made(egraph.EntryID(res.id)); term != 0 && c.resultsByID[res.id] == res {
		c.settleRunsLocked(ctx, []egraphTermID{term})
	}
}

// ranPartsLocked records that res, which hadn't completed its step, ran some of
// it. Once that completes it, res holds its own run, and the unrun entries of
// its call take it.
func (c *Cache) ranPartsLocked(ctx context.Context, res *sharedResult, completed bool) {
	if res.runState != entryUnrun && res.runState != entryPartRan || c.resultsByID[res.id] != res {
		return
	}
	if res.runState == entryUnrun {
		// A record of the entry names its run from here.
		res.transferRevision++
		c.open.changes.Add(1)
	}
	switch {
	case completed:
		res.runState = entryRan
		c.noteSavedEntryLocked(res.id)
		c.joinRunsOfLocked(ctx, res)
	case res.runState == entryUnrun:
		res.runState = entryPartRan
		c.noteSavedEntryLocked(res.id)
	}
}

// renameAboveAdopted gives the following steps above an entry that took
// another's run their V over its new one, so that what they hold is named as it
// would be had they been made over that run. An entry of a call that can differ
// keeps its V, which names its run, and so does what is above it. Nothing is
// posted: a step is still found by the keys its calls were answered under, and
// by its class. Every call does this before it derives its key. The caller
// holds no lock of the cache.
func (c *Cache) renameAboveAdopted(ctx context.Context) {
	if !c.renamesPending.Load() {
		return
	}
	// One call renames while the others wait, so none takes a V that is about
	// to change.
	c.renameMu.Lock()
	defer c.renameMu.Unlock()
	var renames []stepRename
	for {
		c.lockGraphForCtx(ctx, workDependency)
		renamed := c.pendingRenames
		c.pendingRenames = nil
		if len(renamed) == 0 {
			c.noteRenamesLocked(renames)
			c.renamesPending.Store(false)
			c.egraphMu.Unlock()
			return
		}
		above := c.followingAboveLocked(renamed)
		c.egraphMu.Unlock()
		if c.testRenamesListed != nil {
			c.testRenamesListed(above)
		}
		for _, res := range above {
			rename, err := c.renameEntry(ctx, res)
			if err != nil {
				// The entry keeps its V: another cache derives another.
				slog.WarnContext(ctx, "name a cache entry over an adopted run", "entry", uint64(res.id), "error", err)
			}
			if rename != nil {
				renames = append(renames, *rename)
			}
		}
	}
}

// followingAboveLocked returns the following steps among the roots, and those
// that depend on the roots with no step that can differ between, each after
// every one of them it depends on.
func (c *Cache) followingAboveLocked(roots []sharedResultID) []*sharedResult {
	seen := make(map[sharedResultID]struct{})
	var above []*sharedResult
	var walk func(*sharedResult)
	walk = func(res *sharedResult) {
		for _, parentID := range res.depParents {
			if _, ok := seen[parentID]; ok {
				continue
			}
			seen[parentID] = struct{}{}
			if parent := c.resultsByID[parentID]; parent != nil && parent.followsLocked() {
				walk(parent)
				above = append(above, parent)
			}
		}
	}
	for _, id := range roots {
		res := c.resultsByID[id]
		if res == nil {
			continue
		}
		walk(res)
		if _, ok := seen[id]; !ok && res.followsLocked() {
			seen[id] = struct{}{}
			above = append(above, res)
		}
	}
	slices.Reverse(above)
	return above
}

// followsLocked reports whether res's call follows from its inputs.
func (res *sharedResult) followsLocked() bool {
	frame := res.loadResultCall()
	return frame != nil && !frame.canDiffer()
}

// stepRename is another V that renameEntry gave a step. noteRenamesLocked says
// whether the adoption is Unbound.
type stepRename struct {
	step     *sharedResult
	adoption Adoption
}

// noteRenamesLocked notes the renames of renameAboveAdopted, in their order,
// with the entries that took a run (Cache.unreported), bound or not: a step may
// have no row of its own after this to say what it holds, and what was asked
// over the V it held before is found by nothing else. It is called once no step
// waits to be named again. Until then a step that no unrun step is below can
// hold a V over one that a step below it is about to give up. That V names
// nothing that the step holds, as an unbound step's doesn't, so each rename of a
// step but the last is noted as unbound. Requires egraphMu.
func (c *Cache) noteRenamesLocked(renames []stepRename) {
	if len(renames) == 0 {
		return
	}
	last := make(map[*sharedResult]int, len(renames))
	for i, rename := range renames {
		last[rename.step] = i
	}
	seen := map[sharedResultID]bool{}
	for i, rename := range renames {
		step, adoption := rename.step, rename.adoption
		holds := i == last[step] && c.resultsByID[step.id] == step && step.replacements == adoption.Replacements
		adoption.Unbound = !holds || c.unboundLocked(step, seen)
		c.unreported.add(adoption)
	}
}

// renameEntry derives the K of res, a following step, anew, and gives res that
// V. It returns the rename, or nil where res has that V already.
func (c *Cache) renameEntry(ctx context.Context, res *sharedResult) (*stepRename, error) {
	frame := res.loadResultCall()
	if frame == nil {
		return nil, nil
	}
	key, err := c.callKey(frame)
	if err != nil {
		return nil, err
	}
	recipe, err := frame.deriveRecipeDigest(c)
	if err != nil {
		return nil, err
	}
	c.lockGraphForCtx(ctx, workDependency)
	defer c.egraphMu.Unlock()
	was := namedValueDigest(res)
	if c.resultsByID[res.id] != res || key == was {
		return nil, nil
	}
	value := key
	if value == recipe {
		value = ""
	}
	res.renameValue(value, was)
	c.renames.Add(1)
	c.open.changes.Add(1)
	res.transferRevision++
	c.noteSavedEntryLocked(res.id)
	c.teachGraphLocked(ctx, res, &egraph.Call{Own: true, Value: key})
	// A call of the new K is this step's to answer, where no entry has it.
	if len(c.currentKeysLocked(res.id)) > 0 && c.currentEntryForRecipeLocked(key) == nil {
		c.indexRecipeLocked(key, res)
	}
	return &stepRename{res, Adoption{Number: uint64(res.id), Replacements: res.replacements, Value: key, Was: was}}, nil
}

// Adoption is an entry that took another's run, or follows from one that did.
// The span of a call or of a lazy evaluation names it (CacheDecision.TakeRunAdoptions),
// since an entry that takes a run and is never evaluated has no span of its own to
// say so.
type Adoption = protocol.Adoption

// AdoptionAttrs are the span attributes that name the entries that took runs
// (telemetryattrs.CacheRunAdoptersAttr).
func AdoptionAttrs(adoptions []Adoption) []attribute.KeyValue {
	if len(adoptions) == 0 {
		return nil
	}
	named := make([]string, len(adoptions))
	for i, adoption := range adoptions {
		named[i] = adoption.String()
	}
	return []attribute.KeyValue{attribute.StringSlice(telemetryattrs.CacheRunAdoptersAttr, named)}
}

// adoptionList is a list of adoptions, oldest first.
type adoptionList struct {
	// mu guards list. It is a leaf.
	mu   sync.Mutex
	list []Adoption
}

type adoptionListKey struct{}

// withAdoptions returns a context under which the entries that take runs are
// collected on the returned list.
func withAdoptions(ctx context.Context) (context.Context, *adoptionList) {
	list := &adoptionList{}
	return context.WithValue(ctx, adoptionListKey{}, list), list
}

// noteAdoption adds adoption to those no row has named yet, and to the list ctx
// collects on, where it has one: a merge's reply names its commit's too.
func (c *Cache) noteAdoption(ctx context.Context, adoption Adoption) {
	c.unreported.add(adoption)
	if list, _ := ctx.Value(adoptionListKey{}).(*adoptionList); list != nil {
		list.add(adoption)
	}
}

func (l *adoptionList) add(adoption Adoption) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.list = append(l.list, adoption)
}

const (
	// maxRowAdoptions bounds what one row names; the rest wait for the next.
	maxRowAdoptions = 512
	// maxUnreportedAdoptions bounds what waits for a row, on an engine that
	// writes none for long.
	maxUnreportedAdoptions = 16384
)

// unreportedAdoptions are the adoptions no row has named yet: the entries that
// took runs, and the steps renamed above them. One that is dropped costs hits.
// Only an engine has any.
type unreportedAdoptions struct {
	adoptionList
	// noted counts all that were added and dropped those a full list lost,
	// both under mu.
	noted, dropped int
}

// AdoptionCounts is how many adoptions the cache noted for the service to hear
// of from spans, to count against those the service applied: noted in all,
// dropped by a full list, and unnamed, which no row has named.
func (c *Cache) AdoptionCounts() (noted, dropped, unnamed int) {
	return c.unreported.counts()
}

// counts is how many adoptions were noted, how many of them a full list
// dropped, and how many wait for a row: the rest have been named on one.
func (u *unreportedAdoptions) counts() (noted, dropped, waiting int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.noted, u.dropped, len(u.list)
}

// add adds adoption, dropping the older half of a full list.
func (u *unreportedAdoptions) add(adoption Adoption) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.list) >= maxUnreportedAdoptions {
		u.list = slices.Delete(u.list, 0, maxUnreportedAdoptions/2)
		u.dropped += maxUnreportedAdoptions / 2
	}
	u.list = append(u.list, adoption)
	u.noted++
}

// take removes and returns the oldest of the list that one row may name.
func (u *unreportedAdoptions) take() []Adoption {
	u.mu.Lock()
	defer u.mu.Unlock()
	n := min(len(u.list), maxRowAdoptions)
	if n == 0 {
		return nil
	}
	taken := slices.Clone(u.list[:n])
	u.list = slices.Delete(u.list, 0, n)
	return taken
}

// taken is what the list has collected so far.
func (l *adoptionList) taken() []Adoption {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.list)
}
