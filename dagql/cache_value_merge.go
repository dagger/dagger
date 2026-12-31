package dagql

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync/atomic"
	"time"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/dagql/egraph"
	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/dagger/dagger/engine/wcprof"
	"github.com/opencontainers/go-digest"
)

// MergeValues merges a bundle of transferred values into the cache, and
// replaces a fresh import: every record lands on the entry that holds the
// value the record is, when the cache has one (cache_merge_landing.go). An
// engine calls it for the Cloud's merge, from
// cloudCacheID, and at start for its image's entries, from imageCacheID.
//
// It derives each record's recipe outside the graph lock, in a private cache
// with provisional numbers, as an import did. It prepares a record its cache
// already holds a value for from its call and offers only, since merge keeps
// that value. Then, in one hold of egraphMu, it picks every record's
// target and decides it, relocates the records to the final numbers and runs
// every check that can fail, and only then changes the cache. The decision
// starts again in two cases: an entry whose dependency attachment is still
// open is waited on first, and a decision that installs a record prepared from
// its call and offers only prepares the bundle in full first.
//
// For each record, by the entry it lands on:
//   - none: a new entry stores the record;
//   - an unexpired value: the entry keeps it, since it is the record's value;
//   - an expired value and an unexpired record: the record replaces the value
//     in place when nothing uses the entry. Otherwise the entry is retired and
//     a new one stores the record;
//   - both expired: the entry keeps its value and adds only what it lacks.
//
// Every target learns the record's identity, and the sender's copy, as its
// Cloud or image holding. Unexpired roots are retained, and the bundle's parts
// are admitted as offers by what the target kept. An expired root is answered
// expired, and only what the live roots need is merged; but a part of a set
// file, cut from one bundle, lands its expired roots too
// (valueMergePrep.restore). An engine merges its image's entries without the
// expiries the cache that built the image gave them, so none is left out
// however old the image.
//
// A held row names a value the engine holds already (HeldRow). It lands on the
// entry it names, which keeps its value, and the rows that depend on it
// relocate onto that entry. It holds when merge would keep the entry's value
// for a record with the row's expiry, judged against the cache before the
// merge. If any held row doesn't hold, the merge commits nothing and its reply
// names every stale held row.
//
// The reply reports every target as the commit left it, read under the same
// lock, with the cache's generation and clock. Merge runs in no session and
// emits no span.
//
// MergeValues is PrepareValueMerge then CommitValueMerge. A caller that holds
// a lock of its own across a merge can call them apart, and prepare outside
// that lock.
func (c *Cache) MergeValues(ctx context.Context, from CacheID, input ValueBundle) (MergeReply, error) {
	ctx = withCacheWork(ctx, workMerge)
	p, err := c.PrepareValueMerge(ctx, from, input)
	if err != nil {
		return MergeReply{}, err
	}
	return c.CommitValueMerge(ctx, p)
}

// MergeServiceValues merges a bundle the remote cache service sent an
// engine, as MergeValues merges one from the Cloud, with the same reply,
// errors and locks; source names the route that brought it and the
// service's number for it (PreparedValueMerge.Source).
func (c *Cache) MergeServiceValues(ctx context.Context, input ValueBundle, source MergeSource) (MergeReply, error) {
	ctx = withCacheWork(ctx, workMerge)
	p, err := c.PrepareValueMerge(ctx, cloudCacheID, input)
	if err != nil {
		return MergeReply{}, err
	}
	p.Source(source)
	return c.CommitValueMerge(ctx, p)
}

// RestoreValues merges a part of a file of the Cloud's records that an engine
// restores, as MergeValues merges a bundle from the Cloud, with the same
// reply, errors and locks. Only what it lands and holds tells them apart:
// the closure of its expired roots too (valueMergePrep.restore), every entry
// it lands on until the reply's Release, and the roots it leaves unretained.
// Neither merge prefetches the offers it attaches: only the service's plan
// for the file (Cache.PlanPartFetch) fetches a part ahead.
//
// It is CheckRestoreValues then RestoreCheckedValues, and its reply's Prepare
// is both parts of the preparation.
//
// The commit also holds every entry the part lands on, until the reply's
// Release: a set file's later parts name its earlier parts' records as held
// rows, and a part's roots in unretained, the closure of a root that a later
// part carries, are merged with no retention edge (Unretained), so that only
// the hold keeps them until the root lands. source names the set file, for
// the log of a record whose payload fails at its first use, and its
// records' route is a set file's (Source).
func (c *Cache) RestoreValues(ctx context.Context, bundle ValueBundle, unretained []TransferOrdinal, source string) (MergeReply, error) {
	checked, err := c.CheckRestoreValues(bundle)
	if err != nil {
		return MergeReply{}, err
	}
	reply, err := c.RestoreCheckedValues(ctx, checked, unretained, source)
	reply.Prepare += checked.Took()
	return reply, err
}

// CheckedValues is a part of a set file checked for its restore ahead of it
// (CheckRestoreValues): everything RestoreValues does before it reads the
// cache's state, which nothing the cache does meanwhile changes. A restore
// checks a file's next part while the part before it merges, and merges it
// with RestoreCheckedValues, once.
type CheckedValues struct {
	cache *Cache
	// input is the bundle as sent, for a commit that prepares in full again
	// (PreparedValueMerge.input).
	input ValueBundle
	prep  *valueMergePrep
	took  time.Duration
	used  atomic.Bool
}

// PlacedRow is the engine's entry that the record of an earlier part of a set
// file landed on, as a held row of a later part names it.
type PlacedRow struct {
	Number, Replacements uint64
	// Other says that the entry may not hold the record's value
	// (MergedValue.Other).
	Other bool
}

// NameHeldRows names each of the part's held rows by the recipient's own
// entry, where placed, which knows what the records of earlier parts landed
// as, has one for the row's sender number. An entry can hold another V here
// than the part names it by, as a step over one that hasn't run does. It is
// called before the part is merged.
func (v *CheckedValues) NameHeldRows(placed func(senderNumber uint64) (PlacedRow, bool)) {
	others := map[uint64]bool{}
	name := func(row *TransferredValue) {
		if row.Held == nil {
			return
		}
		if entry, ok := placed(row.Number); ok {
			row.Held = &HeldRow{Number: entry.Number, Replacements: entry.Replacements}
			others[uint64(row.Ordinal)] = entry.Other
		}
	}
	for i := range v.input.Rows {
		name(&v.input.Rows[i])
	}
	if v.prep != nil {
		for _, row := range v.prep.index {
			name(row)
		}
		v.prep.heldOther = others
	}
}

// Took returns how long the check took.
func (v *CheckedValues) Took() time.Duration {
	return v.took
}

// CheckRestoreValues checks a part of a set file of the Cloud's records for
// an engine's restore, as RestoreValues begins: its addresses, and the start
// of its merge's preparation, everything before that reads the cache's
// state (checkValueMerge). Its caller leaves bundle unchanged until the part
// is merged, and never writes into the bytes of its records' payloads: the
// check copies the records but not those bytes, so that each record's JSON is
// in memory once. An entry the merge creates from a record that carries its
// parts keeps that record's bytes, which are bundle's, for as long as it keeps
// its envelope. The caller may drop bundle once the part is merged.
func (c *Cache) CheckRestoreValues(bundle ValueBundle) (*CheckedValues, error) {
	began := time.Now()
	if err := checkSenderAddresses(cloudCacheID, bundle); err != nil {
		return nil, err
	}
	prep, err := c.checkValueMerge(cloudCacheID, bundle, true)
	if err != nil {
		return nil, err
	}
	prep.restore = true
	return &CheckedValues{cache: c, input: bundle, prep: prep, took: time.Since(began)}, nil
}

// RestoreCheckedValues merges a checked part (CheckRestoreValues) as
// RestoreValues merges a part: it prepares the rest of its merge as the
// cache stands and commits it, with the same reply, errors, locks and hold.
// The reply's Prepare is the rest of the preparation, without the check.
func (c *Cache) RestoreCheckedValues(ctx context.Context, checked *CheckedValues, unretained []TransferOrdinal, source string) (MergeReply, error) {
	switch {
	case checked == nil:
		return MergeReply{}, errors.New("restore values: no checked part")
	case checked.cache != c:
		return MergeReply{}, errors.New("restore values: the part was checked for another cache")
	case !checked.used.CompareAndSwap(false, true):
		return MergeReply{}, errors.New("restore values: the checked part was merged already")
	}
	ctx = withCacheWork(ctx, workRestore)
	began := time.Now()
	p, err := c.prepareCheckedMerge(ctx, cloudCacheID, checked.input, checked.prep)
	checked.prep = nil
	if err != nil {
		return MergeReply{}, err
	}
	prepared := time.Now()
	p.restore, p.hold = true, true
	p.Unretained(unretained...)
	p.Source(MergeSource{Route: MergeRouteSetFile, File: source})
	reply, err := c.CommitValueMerge(ctx, p)
	reply.Prepare, reply.Commit = prepared.Sub(began), time.Since(prepared)
	return reply, err
}

// PreparedValueMerge is a merge prepared for one cache and sending cache,
// waiting for its one terminal action: CommitValueMerge, or Release when it
// won't be committed. Until then it holds a cache operation, so the cache
// doesn't close under it, and the prepared bundle, whose memory grows with
// the input's. The cache bounds neither how many prepared merges are open nor
// how long one waits, as it bounds no caller's concurrent MergeValues: the
// caller that prepares merges ahead of committing them bounds them.
type PreparedValueMerge struct {
	cache *Cache
	from  CacheID
	// input is the bundle as sent, for the commit to prepare in full again
	// if it installs a light record after all. It is kept only when the
	// preparation prepared some.
	input ValueBundle
	prep  *valueMergePrep
	op    cacheOperation
	// unretained are the bundle's roots, by ordinal, the commit gives no
	// retention edge (Unretained).
	unretained map[TransferOrdinal]bool
	// restore is set for a restore's merge (RestoreValues): it lands the
	// closure of its expired roots too (valueMergePrep.restore), and hold
	// has it hold every entry it lands on until the reply's Release.
	restore bool
	hold    bool
	// source names where the bundle came from (Source).
	source MergeSource
	// ended is set once, by the terminal action.
	ended atomic.Bool
}

// Source names where the bundle came from: the route that brought it and the
// service's number for it or its set file
// (MergeSource). The entries the merge installs keep it, and the first uses
// of their records are counted by it (FirstUseStats.Routes). Call it
// before CommitValueMerge.
func (p *PreparedValueMerge) Source(source MergeSource) {
	p.source = source
}

// Unretained has the commit give the bundle's roots of these ordinals no
// retention edge. Such a root's value lives, as any value nothing retains does,
// only through what holds it: the entries that depend on it, and a restore's
// hold (RestoreValues). It is the merging caller's choice, never a bundle's.
// Call it before CommitValueMerge.
func (p *PreparedValueMerge) Unretained(ordinals ...TransferOrdinal) {
	if p.unretained == nil {
		p.unretained = map[TransferOrdinal]bool{}
	}
	for _, ordinal := range ordinals {
		p.unretained[ordinal] = true
	}
}

// testMergedRecipes, when set, is called after each committed merge, still
// under the commit's hold of egraphMu, with the frame each entry that took a
// record holds and the recipe the merge landed the record by: a test checks
// that the frame keeps that recipe, and that deriving the frame again from
// the graph as the commit leaves it gives it. It must not take egraphMu.
var testMergedRecipes func(c *Cache, landed []mergedRecipe)

// mergedRecipe is an installed record's frame, and the recipe its merge
// landed it by (testMergedRecipes).
type mergedRecipe struct {
	frame  *ResultCall
	recipe digest.Digest
}

// checkMergedRecipesForTests calls testMergedRecipes, when set, with the
// records the commit installed. Requires egraphMu, which the commit holds.
func (c *Cache) checkMergedRecipesForTests(commit *valueMergeCommit) {
	if testMergedRecipes == nil {
		return
	}
	var landed []mergedRecipe
	for _, row := range commit.rows {
		if row.action.installs() {
			landed = append(landed, mergedRecipe{frame: row.res.loadResultCall(), recipe: row.recipe})
		}
	}
	if len(landed) > 0 {
		testMergedRecipes(c, landed)
	}
}

// errValueMergeEnded is CommitValueMerge's answer for a prepared merge whose
// terminal action has already run.
var errValueMergeEnded = errors.New("commit value merge: the prepared merge has ended")

// PrepareValueMerge prepares a merge of input, from the cache from, as
// MergeValues does before it decides: it clones and validates the bundle,
// reserves the records' numbers, derives each record's identity, and decodes
// and validates every payload the merge will install. It reserves the
// numbers without egraphMu (takeResultIDs), and takes egraphMu to read the
// cache and, warming its targets' parts, to capture them. It reads input
// only while it runs, and keeps it only if it prepared light records, for the
// commit to prepare in full again (PreparedValueMerge.input): its caller leaves
// input unchanged until the prepared merge's terminal action.
//
// A preparation that fails, or whose context is cancelled, returns no
// prepared merge.
func (c *Cache) PrepareValueMerge(ctx context.Context, from CacheID, input ValueBundle) (*PreparedValueMerge, error) {
	switch {
	case from == "":
		return nil, fmt.Errorf("merge values: no sending cache")
	case from != cloudCacheID && from != imageCacheID:
		return nil, fmt.Errorf("merge values: an engine merges only from the Cloud or its image, not %q", from)
	}
	if err := checkSenderAddresses(from, input); err != nil {
		return nil, err
	}
	prep, err := c.checkValueMerge(from, input, false)
	if err != nil {
		return nil, err
	}
	return c.prepareCheckedMerge(ctx, from, input, prep)
}

// prepareCheckedMerge is PrepareValueMerge's rest for a bundle
// checkValueMerge checked: the rest of the preparation as the cache stands
// (prepareCheckedValueMerge), the warming of its targets' parts, and the
// renumbering of its records.
func (c *Cache) prepareCheckedMerge(ctx context.Context, from CacheID, input ValueBundle, prep *valueMergePrep) (*PreparedValueMerge, error) {
	op, err := c.beginCacheOperation()
	if err != nil {
		return nil, err
	}
	prep, err = c.prepareCheckedValueMerge(ctx, prep, true)
	if err != nil {
		op.finish(false)
		return nil, err
	}
	p := &PreparedValueMerge{cache: c, from: from, prep: prep, op: op}
	if len(prep.light) > 0 {
		p.input = input
	}
	// The commit's warming captures only targets that changed since: the
	// captures take egraphMu for writing, which waits for egraphMu's readers.
	// It renumbers its records too, as the commit will decide them: the
	// commit takes each one whose numbers still hold, and relocates any
	// other under the graph lock (relocateMergeRowsLocked).
	if len(prep.stale) == 0 {
		// The warming's and renumbering's waits for egraphMu are the
		// preparation's.
		warmCtx := withGraphLockWaits(ctx, prep.lockWaits)
		c.warmMergeTargetParts(warmCtx, prep)
		c.prerelocateMergeRows(warmCtx, prep)
	}
	// The early decision is the preparation's, as the records it relocated
	// by: the commit decides again under the lock, and takes each record
	// relocated before it whose numbers still hold (prerelocated).
	if !c.testKeepRecordCopies {
		prep.early = nil
	}
	// A prepare cancelled while it warmed fails, as one cancelled before
	// it did: its caller has no merge to commit or release.
	if err := context.Cause(ctx); err != nil {
		p.Release()
		return nil, err
	}
	return p, nil
}

// CommitValueMerge commits a prepared merge as MergeValues does: it selects
// warming targets under egraphMu.RLock, releases it before capturing their
// complete parts, waits for attachments, decides under egraphMu by the cache
// as it stands, prepares in full again outside egraphMu when the decision
// installs a light record, commits, and runs the commit's finish, with
// MergeValues' committed-with-error result. It is the prepared merge's
// terminal action whatever it returns, but for a prepared merge of another
// cache, which it refuses and leaves to its owner.
func (c *Cache) CommitValueMerge(ctx context.Context, p *PreparedValueMerge) (MergeReply, error) {
	switch {
	case p == nil:
		return MergeReply{}, errors.New("commit value merge: no prepared merge")
	case p.cache != c:
		return MergeReply{}, errors.New("commit value merge: the merge was prepared for another cache")
	case !p.ended.CompareAndSwap(false, true):
		return MergeReply{}, errValueMergeEnded
	}
	defer p.op.finish(false)
	from, input, prep, restore, hold := p.from, p.input, p.prep, p.restore, p.hold
	// The commit, and the first uses its warming makes, are the merge's, or
	// the restore's.
	work := workMerge
	if restore {
		work = workRestore
	}
	ctx = withCacheWork(ctx, work)
	p.input, p.prep = ValueBundle{}, nil
	prep.unretained = p.unretained
	origin := &mergeOrigin{route: p.source.Route, number: p.source.Merge, file: p.source.File}
	prep.origin = origin
	if len(prep.stale) > 0 {
		return c.staleMergeReply(prep.stale, prep.staleReasons()), nil
	}
	// Reading an entry's complete parts captures its record, which needs the
	// graph lock free. The reply reads them back only while that capture
	// still describes the entry's value.
	warming := time.Now()
	if c.testWarmStarted != nil {
		c.testWarmStarted()
	}
	c.warmMergeTargetParts(ctx, prep)
	warmed := time.Since(warming)
	if c.testBeforeTransferCommit != nil {
		c.testBeforeTransferCommit()
	}
	for {
		asked := time.Now()
		c.lockGraphFor(ctx, work)
		// The rows find entries by their V: an adoption since the preparation
		// leaves steps to name first, as before a call.
		if c.renamesPending.Load() {
			c.egraphMu.Unlock()
			c.renameAboveAdopted(ctx)
			continue
		}
		locked := time.Now()
		steps := beginMergeSteps(ctx, locked)
		if c.testMergeCommitLocked != nil {
			c.testMergeCommitLocked()
		}
		// The rows are decided once in a hold, for every step of the commit
		// that reads them: nothing else writes meanwhile. Every expiry is
		// judged by the clock read under the lock that decides.
		commit := &valueMergeCommit{prep: prep, from: from, byOrdinal: map[uint64]*mergeRow{}, now: c.clockNow().Unix()}
		decided := c.decideMergeRowsLocked(commit)
		steps.done("decide")
		target, wait := c.mergeAttachmentWaitLocked(commit)
		steps.done("attachments")
		if wait != nil {
			c.egraphMu.Unlock()
			if c.testMergeWaitsOnAttachment != nil {
				c.testMergeWaitsOnAttachment(target)
			}
			select {
			case <-wait:
			case <-ctx.Done():
				return MergeReply{}, context.Cause(ctx)
			}
			continue
		}
		err := c.planValueMergeLocked(ctx, commit, decided, steps)
		var stale *mergeStaleError
		if errors.As(err, &stale) {
			c.egraphMu.Unlock()
			return c.staleMergeReply(stale.ordinals, stale.why), nil
		}
		if errors.Is(err, errMergeNeedsFullPrep) {
			c.egraphMu.Unlock()
			waited, others, answers := prep.lockWaits, prep.heldOther, prep.answers
			if prep, err = c.checkValueMerge(from, input, restore); err != nil {
				return MergeReply{}, err
			}
			// Before the held rows are resolved, which derives the calls that
			// they answer.
			prep.answers = answers
			if prep, err = c.prepareCheckedValueMerge(ctx, prep, false); err != nil {
				return MergeReply{}, err
			}
			prep.lockWaits.addAll(waited)
			prep.heldOther = others
			prep.unretained = p.unretained
			prep.restore = restore
			prep.origin = origin
			if len(prep.stale) > 0 {
				return c.staleMergeReply(prep.stale, prep.staleReasons()), nil
			}
			continue
		}
		if err != nil {
			c.egraphMu.Unlock()
			return MergeReply{}, err
		}
		commit.hold = hold
		commit.steps = steps
		commitCtx, adoptions := withAdoptions(ctx)
		reply, parts, finish := c.commitValueMergeLocked(commitCtx, commit)
		reply.Committed, reply.CommitHold, reply.Warm = true, time.Since(locked), warmed
		reply.LockWait = locked.Sub(asked)
		reply.PrepareLockWait, reply.PrepareLockWaits = prep.lockWaits.total(), prep.lockWaits.byHolder()
		merged := 0
		for _, row := range commit.rows {
			if row.action.installs() && row.firstUse != nil {
				merged++
			}
		}
		c.checkMergedRecipesForTests(commit)
		steps.done("after")
		c.egraphMu.Unlock()
		c.finishMergeReply(&reply, parts)
		sent := 0
		for _, value := range prep.bundle.Rows {
			if value.Held == nil {
				sent++
			}
		}
		c.mergeCommitted(origin, sent, merged)
		// A recording engine records the commit's hold of the graph lock as
		// an op of the merge's, and the steps of the commit as ops of its own.
		steps.record(ctx, locked, reply.CommitHold, commit.rows, commit.kept)
		// Releasing a replaced value can let its entry, and so others of
		// its call, take a run: the reply reports those too. The steps renamed
		// above them wait for a span: a reply names no join that only what was
		// asked here could use.
		err = finish(commitCtx)
		if reply.Adopted = adoptions.taken(); len(reply.Adopted) > 0 {
			c.nameAdopted(commitCtx, &reply)
		}
		if c.testAfterTransferCommit != nil {
			c.testAfterTransferCommit()
		}
		return reply, err
	}
}

// Release is a prepared merge's terminal action when it won't be committed:
// it drops the prepared bundle and ends the cache operation. The numbers the
// preparation reserved stay unused, as gaps: the counter isn't rewound. After
// the terminal action, and on a nil prepared merge, Release does nothing, so
// a caller can defer it.
func (p *PreparedValueMerge) Release() {
	if p == nil || !p.ended.CompareAndSwap(false, true) {
		return
	}
	p.input, p.prep = ValueBundle{}, nil
	p.op.finish(false)
}

// MergeReply is what a merge committed, read under the lock that committed it.
type MergeReply struct {
	// Values has one entry per merged record, in dependency order.
	Values []MergedValue
	// Roots has one entry per root of the bundle.
	Roots []MergedRoot
	// Generation and EngineTimeUnixNano are the cache's start count and clock
	// at the commit. They order the reply's retention among the cache's other
	// observations.
	Generation         uint64
	EngineTimeUnixNano int64
	// Adopted are the entries that took a run during the commit. The spans that
	// follow name them too (CacheDecision.TakeRunAdoptions), and name the steps
	// renamed above them, which this doesn't.
	Adopted []Adoption
	// Committed reports that the merge changed the cache. A committed merge
	// can still return an error, from releasing a replaced value after the
	// lock; the reply then describes what the cache holds all the same.
	Committed bool
	// Stale are the held rows the cache didn't hold when the merge decided.
	// A merge with stale rows commits nothing: the reply has only them, and
	// the generation and clock.
	Stale []TransferOrdinal
	// StaleWhy says, for each of Stale in order, which check found it stale.
	StaleWhy []string
	// CommitHold is how long the commit held egraphMu, from taking it to
	// releasing it, and LockWait how long the commit waited to take it.
	CommitHold time.Duration
	LockWait   time.Duration
	// Release, on a restore's reply (RestoreValues), releases the commit's
	// hold of the entries it landed on; it does something once. Nil on any
	// other merge's.
	Release func(context.Context) error
	// Rows counts the bundle's records by what the commit did with each.
	Rows MergeRowCounts
	// Warm is how long the commit took to capture its targets' complete
	// parts before it decided (warmMergeTargetParts). Each capture takes
	// egraphMu for writing, briefly, so it waits for egraphMu's readers.
	Warm time.Duration
	// Prepare and Commit are, on a restore's reply (RestoreValues), how long
	// the merge took to prepare and to commit, from end to end.
	Prepare, Commit time.Duration
	// PrepareLockWait is how long the merge's preparation waited for
	// egraphMu, in all, and PrepareLockWaits that time by the kind of writer
	// whose release let each wait in, as LookupLockWaits names them.
	PrepareLockWait  time.Duration
	PrepareLockWaits map[string]time.Duration
}

// MergeRowCounts counts a merge's records by what its commit did with each:
// a held row, which stands for the recipient's own value; a record that
// lands on an entry that keeps its value (kept): one the cache already had,
// or one another record of the bundle with the same recipe stores; one a new
// entry stores (created); one that replaces an expired value in place
// (replaced), and one a new entry stores while the expired value it supersedes
// stays in use (retired). Of the kept records, Unchanged are those of the
// Cloud's whose entry merged them already, unchanged since: the commit didn't
// teach them again (unchangedCloudRowLocked).
type MergeRowCounts struct {
	Held, Kept, Created, Replaced, Retired int
	Unchanged                              int
}

// count counts one decided row.
func (n *MergeRowCounts) count(row *mergeRow) {
	switch {
	case row.value.Held != nil:
		n.Held++
	case row.action == mergeKeep:
		n.Kept++
		if row.unchanged {
			n.Unchanged++
		}
	case row.action == mergeCreate:
		n.Created++
	case row.action == mergeReplace:
		n.Replaced++
	case row.action == mergeRetire:
		n.Retired++
	}
}

// MergedValue is one merged record's target as the commit left it.
type MergedValue struct {
	Ordinal      TransferOrdinal
	Number       uint64
	Replacements uint64
	// Revision is the target's revisions as the commit left them, for
	// KnownRows on an engine.
	Revision RowRevision
	// ExpiresAtUnix is the target's own expiry (0: none).
	ExpiresAtUnix int64
	// Deps are the target's actual direct dependencies by number: a kept
	// value's own, which can differ from the record's.
	Deps []uint64
	// Parts are the target's complete parts, and OfferedParts those it has an
	// offer of and not the bytes.
	Parts        []PersistedPartAddress
	OfferedParts []PersistedPartAddress
	// Stored reports that the commit stored the record's value on the
	// target: a new entry, or one in place of an expired value
	// (MergeRowCounts' created, replaced and retired).
	Stored bool
	// Name is, on an engine, what the reply calls the target: its V, and
	// whether it is unbound or mixed. It has no O.
	Name RowName
	// Other reports, on an engine, that the target may not hold the value of
	// the record merged onto it: it is unbound or mixed, the record's step can
	// differ and the target isn't of its run, or the step follows from its
	// inputs and one below it is reported so. V is then the target's V, where
	// the target is bound. A restore tells the service of these
	// (protocol.RestoredFile.Others).
	Other bool
	V     digest.Digest
	// Held reports that the record was a held row (KnownRows.Received).
	Held bool
}

// MergedRoot is one root of the bundle: its target and retention, or expired.
type MergedRoot struct {
	Ordinal TransferOrdinal
	// Expired marks a root that had expired when the merge decided: it has
	// no number and no retention edge. The merge skipped it, with whatever
	// only it needed, unless it is a part of a set file's
	// (valueMergePrep.restore), which lands it.
	Expired                bool
	Number                 uint64
	Retained               bool
	RetentionExpiresAtUnix int64
}

// Imported returns the unexpired roots' numbers.
func (r MergeReply) Imported() []ImportedValue {
	out := make([]ImportedValue, 0, len(r.Roots))
	for _, root := range r.Roots {
		if !root.Expired {
			out = append(out, ImportedValue{Ordinal: root.Ordinal, ResultID: root.Number})
		}
	}
	return out
}

// valueMergePrep is what merge prepares outside the graph lock: the validated
// bundle, its records in dependency order, and each record's identity, derived
// in a private cache under provisional numbers. A record that becomes a new
// entry keeps its provisional number, firstID + ordinal - 1.
type valueMergePrep struct {
	// payloadPreparing is the cache's testRecordPayloadPreparing.
	payloadPreparing func(uint64) error
	// lockWaits gathers the preparation's waits for egraphMu, by the kind of
	// writer that let each in (MergeReply.PrepareLockWaits): its own
	// sections', and its warming's.
	lockWaits *graphLockWaits
	// prerelocated are the records relocated before the commit took
	// egraphMu, by ordinal (prerelocateMergeRows); the commit takes each
	// whose numbers still hold.
	prerelocated map[uint64]*prerelocatedRecord
	// from is the cache the bundle is from.
	from   CacheID
	bundle ValueBundle
	// unretained are the bundle's roots the commit gives no retention edge
	// (PreparedValueMerge.Unretained).
	unretained map[TransferOrdinal]bool
	// restore marks a part of a set file (RestoreValues): the bundle the
	// file's parts were cut from, merged one part after another. Its later
	// parts name its earlier parts' records as held rows, and a part can't
	// tell which of its expired roots a later part's unexpired root needs,
	// as the bundle merged whole could. So the merge lands the closure of
	// every root, an expired root included (liveClosure), and the restore's
	// hold keeps them until the file ends, when what no unexpired root
	// retained or needs is released.
	restore bool
	order   []uint64
	index   map[uint64]*TransferredValue
	firstID uint64
	plans   map[uint64]transferIdentityPlan
	// records are the bundle's records at their provisional numbers, by
	// ordinal, and refs the provisional numbers each one references, itself
	// included. A light record is relocated in its call and offers only, and
	// has no refs.
	records map[uint64]PersistedRecord
	refs    map[uint64][]uint64
	// completeParts are the part keys each record but a light one proves
	// complete, by ordinal. A part key is an address and its completeness,
	// which the record's payload decides; relocation rewrites only reference
	// numbers, never to or from zero, so the keys read at provisional numbers
	// are the ones at the final numbers.
	completeParts map[uint64][]string
	// landed is what each record but a light one says of its parts, by
	// ordinal (landRunLocked).
	landed map[uint64]landedParts
	// targets are the entries the preparation found the rows to land on, for
	// the commit to warm (warmMergeTargetParts).
	targets []*sharedResult
	// light are the records prepared from their call and offers only: the
	// cache held a value for their recipe that merge keeps.
	light map[uint64]bool
	// unprepared are the records whose values carry their parts
	// (TransferredValue.Parts), the Cloud's: each is prepared from its call
	// and offers only, its complete parts are the ones it carries, and an
	// install leaves its payload for its first use (mergedFirstUse). origin
	// is the merge that installs them (mergeOrigin).
	unprepared map[uint64]bool
	origin     *mergeOrigin
	// held are the held rows, by ordinal, and heldRows the entry the
	// preparation found each to stand for. Each is prepared from that entry's
	// call frame, with no record or payload, and its plan has only its
	// recipe. stale are the held rows the cache didn't hold at preparation: a
	// merge with any commits nothing, and its preparation stops once they are
	// known.
	held     map[uint64]bool
	heldRows map[uint64]heldRowEntry
	stale    []TransferOrdinal
	// heldOther are the held rows whose entry may not hold the value of the
	// record it stands for: an earlier part of a set file landed that record
	// there (CheckedValues.NameHeldRows).
	heldOther map[uint64]bool
	// chains are the layers of the chain of each output the bundle offers, as
	// the cache holds them (storedLayers), by ordinal and
	// part key: taken from the table as the outputs become offers
	// (embedMergedParts), before the commit's lock, under which the commit
	// attaches the offers it admits with them (mergedOfferLocked).
	chains map[uint64]map[string][]*storedLayer
	// staleWhy says why each of stale is stale (markStale).
	staleWhy map[TransferOrdinal]string
	// early is the decision of the rows made as the records were prepared
	// (earlyMergeRows), or nil: each record that installs is
	// relocated to its final numbers as it is prepared, where it can be
	// (earlyNumbers), and only the others are relocated after. A restore
	// that prepares no record with its payload relocates them all after, by
	// this decision (prerelocationDecision).
	early *valueMergeCommit
	// calls are the bundle's calls, each with its identity, for the rows of
	// the entries they returned.
	calls []mergedCall
	// answers is where the merge records what the bundle answers, or nil
	// (CheckedValues.RecordAnswers).
	answers *answersToRecord
	// reads are the records of the calls that made each row's entry, made
	// again, by ordinal, and returned those of the calls that returned it
	// (prepareMergedReads).
	reads    map[uint64][]*decodedRead
	returned map[uint64][]*decodedRead
}

// mergedCall is a bundle's call to teach onto the entry of a row: its
// identity, and by input the place in the bundle's lists of the digests that
// name it, counted from 1 (TransferredCall.Inputs).
type mergedCall struct {
	value  uint64
	id     callIdentity
	inputs []int
}

// mergeStaleError is planValueMergeLocked's answer when a held row doesn't
// hold: the merge commits nothing, and answers with the stale rows.
type mergeStaleError struct {
	ordinals []TransferOrdinal
	// why says, for each of ordinals, which check found it stale.
	why []string
}

func (e *mergeStaleError) Error() string {
	return fmt.Sprintf("merge values: %d held rows are stale", len(e.ordinals))
}

// staleMergeReply is the reply of a merge refused for stale held rows.
func (c *Cache) staleMergeReply(stale []TransferOrdinal, why []string) MergeReply {
	read := c.readGraphAs(workMerge)
	generation := c.identity.Generation
	read.Unlock()
	return MergeReply{Generation: generation, EngineTimeUnixNano: time.Now().UnixNano(), Stale: stale, StaleWhy: why}
}

// errMergeNeedsFullPrep is planValueMergeLocked's answer when it installs a
// light record: the merge prepares the bundle in full and decides again.
var errMergeNeedsFullPrep = errors.New("merge values: a light record is installed")

// prepareValueMerge validates the bundle and derives each record's identity.
// The bundle's outputs with chains become offers embedded in their records.
//
// A record's identity comes from its call. With skipKept, a record that lands
// on an entry whose value merge would keep, as the cache stands, is prepared
// light: from its call and offers only, since merge doesn't install it. Its
// payload is neither validated by its codec nor
// relocated; its shape, its call's references and its offers' are checked
// (validateTransferRecordShape).
//
// It returns ctx's cause when ctx is cancelled: it checks before each payload
// and once more at the end.
func (c *Cache) prepareValueMerge(ctx context.Context, from CacheID, input ValueBundle, skipKept, sharePayloads bool) (*valueMergePrep, error) {
	prep, err := c.checkValueMerge(from, input, sharePayloads)
	if err != nil {
		return nil, err
	}
	return c.prepareCheckedValueMerge(ctx, prep, skipKept)
}

// checkValueMerge is the start of a merge's preparation (prepareValueMerge),
// everything before it reads the cache's state: it clones the bundle,
// resolves its chains' prefixes, validates it, embeds its parts as offers, and
// derives its calls' identities. Nothing the cache does meanwhile changes what
// it returns, so the rest of the preparation (prepareCheckedValueMerge) can
// follow it at any later time.
//
// With sharePayloads, the clone leaves the bytes of each record's payload
// shared with input (copyValueBundle), for a caller that never writes into
// them and leaves them to the entries that keep them: a set file's restore
// (CheckRestoreValues). The merges of every other caller, which may change or
// reuse their input once the merge is prepared, copy them.
func (c *Cache) checkValueMerge(from CacheID, input ValueBundle, sharePayloads bool) (*valueMergePrep, error) {
	bundle, err := copyValueBundle(input, !sharePayloads)
	if err != nil {
		return nil, err
	}
	if from == imageCacheID {
		// An expiry the image's bundle carries is the one the cache that
		// built the image gave an entry, such as the lifetime of the module
		// function that returned it. The image outlives it, so the merge
		// drops it.
		for i := range bundle.Roots {
			bundle.Roots[i].ExpiresAtUnix = 0
		}
		for i := range bundle.Rows {
			bundle.Rows[i].ExpiresAtUnix = 0
		}
	}
	// A prefix output becomes the offer of the chain layers it names.
	if err := protocol.ResolveChainPrefixes(&bundle); err != nil {
		return nil, err
	}
	// The bundle is validated once, before its outputs become offers: each
	// output with a chain is checked as the offer it becomes, against the
	// same slots, and the ownership walk takes its owner's dependencies in
	// the same order. Each payload merge uses is validated below.
	checked, err := checkValueBundle(from, bundle, true, carriedDeclaredParts(bundle))
	if err != nil {
		return nil, err
	}
	dropDigestsOverUnbound(bundle)
	chains, err := c.embedMergedParts(&bundle, checked.values)
	if err != nil {
		return nil, err
	}
	prep := &valueMergePrep{lockWaits: &graphLockWaits{}, payloadPreparing: c.testRecordPayloadPreparing, from: from, bundle: bundle, order: checked.order, index: map[uint64]*TransferredValue{}, plans: map[uint64]transferIdentityPlan{}, records: map[uint64]PersistedRecord{}, refs: map[uint64][]uint64{}, completeParts: map[uint64][]string{}, landed: map[uint64]landedParts{}, held: map[uint64]bool{}, heldRows: map[uint64]heldRowEntry{}, chains: chains}
	senders := transferSenderNumbers(nil)
	if from != cloudCacheID {
		senders = transferSenders(prep.bundle)
	}
	for i := range prep.bundle.Rows {
		row := &prep.bundle.Rows[i]
		prep.index[uint64(row.Ordinal)] = row
		if senders != nil && row.Held == nil {
			// From here on, each record's numbers are those the row says.
			row.DepNumbers = senders.dependencies(row.Deps)
		}
		// What the Cloud learned of a value's content after it got the record
		// is of the call from here on, as if the record had had it.
		for _, content := range row.Contents {
			row.Record.Call = frameWithContentDigest(row.Record.Call, content, contentDigestMarks{})
		}
	}
	prep.markUnprepared()
	prep.calls = prepareMergedCalls(prep.bundle.Calls, prep.bundle.InputDigests)
	prep.reads, prep.returned = c.prepareMergedReads(prep.bundle)
	return prep, nil
}

// dropDigestsOverUnbound takes the digests of what a result holds, which join it
// with others (withoutContentJoins), from each record, and each call, of a result
// that had an unbound entry among its dependencies where the record was made. Such
// a digest may count that dependency by the V of a run that hadn't happened, which
// only the cache that made the record knows. This cache can give the dependency
// another run, and the digest would then join this result with what that cache
// later makes over that V.
func dropDigestsOverUnbound(bundle ValueBundle) {
	rows := make(map[TransferOrdinal]*TransferredValue, len(bundle.Rows))
	for i := range bundle.Rows {
		rows[bundle.Rows[i].Ordinal] = &bundle.Rows[i]
	}
	unbound := make(map[TransferOrdinal]bool, len(bundle.Rows))
	var isUnbound func(TransferOrdinal) bool
	isUnbound = func(ordinal TransferOrdinal) bool {
		if answer, asked := unbound[ordinal]; asked {
			return answer
		}
		unbound[ordinal] = false
		answer := false
		switch row := rows[ordinal]; {
		case row == nil:
		case row.Held != nil:
			answer = row.Held.Unbound
		case row.Record.Call.canDiffer():
			answer = row.Run == nil
		default:
			answer = slices.ContainsFunc(row.Deps, isUnbound)
		}
		unbound[ordinal] = answer
		return answer
	}
	overUnbound := func(ordinal TransferOrdinal) bool {
		row := rows[ordinal]
		return row != nil && slices.ContainsFunc(row.Deps, isUnbound)
	}
	for i := range bundle.Rows {
		row := &bundle.Rows[i]
		if row.Record.Call == nil || !overUnbound(row.Ordinal) {
			continue
		}
		extras := row.Record.Call.ExtraDigests
		// Those that the service learned later are of the same kind.
		row.Contents = slices.DeleteFunc(row.Contents, func(content digest.Digest) bool { return !findsOnly(extras, content) })
		row.Record.Call.ExtraDigests = withoutContentJoins(extras)
	}
	for i := range bundle.Calls {
		if kept := &bundle.Calls[i]; overUnbound(kept.Value) {
			kept.Extras = withoutContentJoins(kept.Extras)
		}
	}
}

// withoutContentJoins returns extras less the digests of what a result holds
// that join it with others. One that only finds the result (findsOnly), as a
// module's implementation-scoped digest does, joins nothing and is kept.
func withoutContentJoins(extras []call.ExtraDigest) []call.ExtraDigest {
	all := slices.Clone(extras)
	return slices.DeleteFunc(extras, func(extra call.ExtraDigest) bool {
		switch extra.Label {
		case call.ExtraDigestLabelContent, call.ExtraDigestLabelReplacedContent:
			return !findsOnly(all, extra.Digest)
		}
		return false
	})
}

// prepareCheckedValueMerge is the rest of a merge's preparation
// (prepareValueMerge) for a bundle checkValueMerge checked: it resolves the
// held rows and derives each record's identity as the cache stands, decides
// which records are light with skipKept, and prepares the others' payloads.
func (c *Cache) prepareCheckedValueMerge(ctx context.Context, prep *valueMergePrep, skipKept bool) (*valueMergePrep, error) {
	ctx = withGraphLockWaits(ctx, prep.lockWaits)
	// A merge finds entries by their V, so it first names the steps above an
	// entry that took another run, as a call does.
	c.renameAboveAdopted(ctx)
	heldFrames := c.resolveHeldRows(ctx, prep)
	if len(prep.stale) > 0 {
		return prep, nil
	}

	// The records' numbers are the merge's own from here, taken without the
	// graph lock (takeResultIDs): no entry takes one until the commit, under
	// egraphMu, and those it doesn't take stay gaps.
	prep.firstID = uint64(c.takeResultIDs(uint64(len(prep.bundle.Rows))))

	relocate := func(ref *PersistedRef) error {
		if ref.RecipeID != nil || ref.ResultID == 0 {
			return nil
		}
		if prep.index[ref.ResultID] == nil {
			return fmt.Errorf("missing transfer reference %d", ref.ResultID)
		}
		ref.ResultID = prep.firstID + ref.ResultID - 1
		return nil
	}
	// Every record is first relocated in its call and offers, which is all
	// its identity and the bundle's ownership graph read. Relocation maps
	// ordinals one to one onto nonzero numbers, so what the validation
	// checked at ordinals holds at provisional numbers: neither the records
	// nor the private cache's ownership are checked again.
	private, err := c.privateMergeCache(ctx, prep, heldFrames, relocate)
	if err != nil {
		return nil, err
	}
	if err := c.planMergeIdentities(prep, private); err != nil {
		return nil, err
	}

	// The rows are decided now, as the cache stands: a record merge keeps is
	// left light, and one it installs is relocated to its final numbers as it
	// is prepared, with one decode of its payload (earlyMergeRows), rather
	// than decoded again to be relocated after (prerelocateMergeRows).
	if skipKept || !c.testNoPrerelocation && prep.preparesPayloads() {
		if decided := c.earlyMergeRows(ctx, prep); decided != nil {
			for _, row := range decided.rows {
				if row.target != nil {
					prep.targets = append(prep.targets, row.target)
				}
			}
			if skipKept {
				prep.light = decided.keptRows()
			}
			// A merge that prepares no record with its payload has nothing
			// to relocate so. A restore of a set file, whose every record
			// carries its parts, keeps the decision all the same, to
			// relocate its records by once its targets are warm.
			if !c.testNoPrerelocation && (prep.restore || prep.preparesPayloads()) && !decided.installsLight() {
				prep.early = decided
			}
		}
	}
	// Every other record is prepared with its payload.
	if err := prep.prepareRecordPayloads(ctx, relocate); err != nil {
		return nil, err
	}
	// A preparation cancelled after its last payload, or with every record
	// light, returns its cause all the same.
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	if !c.testKeepRecordCopies {
		prep.dropRecordCopies()
	}
	return prep, nil
}

// dropRecordCopies lets go of what only the preparation read, once every
// record is prepared: each row's record but its offers, which the commit's
// closure reads (liveClosure), and the private cache it derived identities
// in. The plans keep what the commit reads of the private entries (their
// frames, descriptions and record types), and the frames of the records,
// which the private entries share, are unbound from it: the commit binds an
// installed frame's references to the entries they name
// (bindMergedFrameLocked). So the commit reads each record as prepared
// (records), each row's own fields and its plan, and commits the same merge;
// a prepared merge waiting for its commit holds only that. After
// preparation, read a row's record, its call and payload, from records,
// never from the bundle's row.
func (prep *valueMergePrep) dropRecordCopies() {
	for i := range prep.bundle.Rows {
		row := &prep.bundle.Rows[i]
		row.Record = PersistedRecord{Envelope: PersistedResultEnvelope{PendingOffers: row.Record.Envelope.PendingOffers}}
	}
	for _, rec := range prep.records {
		// A held row keeps no record, and its frame is the cache's own.
		_ = walkTransferCalls(rec.Call, func(*ResultCall) error { return nil }, func(ref *ResultCallRef) error {
			ref.shared = nil
			return nil
		})
	}
}

// prepareMergedCalls gives each of a bundle's calls its identity, each
// input's digest the first of those the bundle names it by (lists,
// ValueBundle.InputDigests). checkValueBundle has checked the places.
func prepareMergedCalls(calls []TransferredCall, lists [][]string) []mergedCall {
	if len(calls) == 0 {
		return nil
	}
	merged := make([]mergedCall, 0, len(calls))
	for _, transferred := range calls {
		id := callIdentity{key: transferred.Key, self: transferred.Self, extras: transferred.Extras, inputs: make([]digest.Digest, len(transferred.Inputs))}
		for j, place := range transferred.Inputs {
			id.inputs[j] = digest.Digest(lists[place-1][0])
		}
		merged = append(merged, mergedCall{value: uint64(transferred.Value), id: id, inputs: transferred.Inputs})
	}
	return merged
}

// privateMergeCache builds the private cache a preparation derives the
// records' identities in: each record at its provisional number, relocated
// in its call and offers, a held row standing in with its entry's own call
// frame (heldFrames), and the bundle's ownership graph, with its offers'
// owners. It holds no lock: the private cache is the preparation's own.
func (c *Cache) privateMergeCache(ctx context.Context, prep *valueMergePrep, heldFrames map[uint64]*ResultCall, relocate PersistedRefVisitor) (*Cache, error) {
	private := &Cache{resultsByID: map[sharedResultID]*sharedResult{}, storedLayers: c.storedLayers}
	for _, id := range prep.order {
		row := prep.index[id]
		if prep.held[id] {
			// The held row stands in with its entry's own call frame, whose
			// recipe the rows that depend on it derive theirs from. The frame
			// is the cache's: nothing below relocates or rewires it. It has
			// no record: the commit installs none for it.
			res := &sharedResult{id: sharedResultID(prep.firstID + id - 1), imported: true, expiresAtUnix: row.ExpiresAtUnix}
			res.storeResultCall(heldFrames[id])
			private.putResultLocked(res)
			continue
		}
		rec := row.Record
		rec.ResultID = prep.firstID + id - 1
		rec.Envelope.ResultID = rec.ResultID
		rec.Envelope.Imported = true
		rec.Call = rec.Call.clone()
		if err := visitResultCallReferences(rec.Call, recordReferences(row, relocate)); err != nil {
			return nil, err
		}
		offers, err := clonePartOffers(rec.Envelope.PendingOffers)
		if err != nil {
			return nil, err
		}
		for i := range offers {
			if err := visitPersistedPartOffer(&offers[i], nil, relocate); err != nil {
				return nil, err
			}
		}
		rec.Envelope.PendingOffers = offers
		deps := make(resultIDSet, 0, len(row.Deps))
		for _, dep := range row.Deps {
			deps.add(sharedResultID(prep.firstID + uint64(dep) - 1))
		}
		prep.records[id] = rec
		res := &sharedResult{id: sharedResultID(rec.ResultID), imported: true, isObject: rec.Envelope.Kind == persistedResultKindObject, persistedEnvelope: &rec.Envelope, deps: deps, expiresAtUnix: row.ExpiresAtUnix, sessionResourceHandle: rec.Envelope.SessionResourceHandle, boundSession: rec.Envelope.BoundSession}
		res.storeResultCall(rec.Call)
		// The private offers attach to the sender's holding, as they will
		// in the cache.
		res.noteSenderCopyLocked(prep.from, row.Number, row.ExpiresAtUnix)
		private.putResultLocked(res)
	}
	for _, res := range private.resultsByID {
		if prep.held[uint64(res.id)-prep.firstID+1] {
			continue
		}
		if err := walkTransferCalls(res.loadResultCall(), func(*ResultCall) error { return nil }, func(ref *ResultCallRef) error {
			ref.shared = private.resultsByID[sharedResultID(ref.ResultID)]
			return nil
		}); err != nil {
			return nil, err
		}
		for _, depID := range res.deps {
			dep := private.resultsByID[depID]
			private.rememberDependencyEdgeLocked(res, dep)
			private.incrementIncomingOwnershipLocked(ctx, dep)
		}
	}
	// The bundle's offers are checked in its own ownership graph here, and
	// against the cache's when the merge decides.
	if err := private.restoreOfferOwnersLocked(ctx); err != nil {
		return nil, err
	}
	if c.testPrivateMergeCache != nil {
		c.testPrivateMergeCache(private)
	}
	return private, nil
}

// notePlanRefs records on plan what the frame of the row numbered from firstID
// refers to in the private cache c.
func (c *Cache) notePlanRefs(plan *transferIdentityPlan, firstID uint64) error {
	module := func(ref *ResultCallRef) {
		content := c.contentOfRef(ref)
		if content == "" {
			return
		}
		plan.codeApart = true
		if ref.Call == nil {
			if plan.codes == nil {
				plan.codes = map[uint64]digest.Digest{}
			}
			plan.codes[ref.ResultID-firstID+1] = content
		}
	}
	return walkTransferCalls(plan.frame, func(frame *ResultCall) error {
		if frame.Module != nil && frame.Module.ResultRef != nil {
			module(frame.Module.ResultRef)
		}
		for _, arg := range frame.Args {
			if arg != nil && arg.Code {
				module(arg.Value.ResultRef)
			}
		}
		return nil
	}, func(ref *ResultCallRef) error {
		if ref.Call == nil && ref.ResultID != 0 {
			plan.over = append(plan.over, ref.ResultID-firstID+1)
		}
		return nil
	})
}

// planMergeIdentities derives each record's identity in the private cache,
// in dependency order; a held row's is its recipe alone, as its entry's frame
// derives it (resolveHeldRows), which stays there (valueMergePrep.planOf).
func (c *Cache) planMergeIdentities(prep *valueMergePrep, private *Cache) error {
	for i, id := range prep.order {
		if !prep.held[id] {
			plan, err := private.transferIdentityPlanOf(private.resultsByID[sharedResultID(prep.firstID+id-1)])
			if err != nil {
				return err
			}
			if err := private.notePlanRefs(&plan, prep.firstID); err != nil {
				return err
			}
			if run := prep.index[id].Run; run != nil && plan.frame.canDiffer() {
				plan.runValue = run.Value()
			}
			prep.plans[id] = plan
		}
		if c.testTransferPlanPrepared != nil {
			if err := c.testTransferPlanPrepared(i + 1); err != nil {
				return err
			}
		}
	}
	return nil
}

// preparesPayload reports whether the merge prepares record id with its
// payload: one that isn't light, held, or left for its first use
// (valueMergePrep.unprepared).
func (prep *valueMergePrep) preparesPayload(id uint64) bool {
	return !prep.light[id] && !prep.held[id] && !prep.unprepared[id]
}

// preparesPayloads reports whether the merge prepares any record with its
// payload (preparesPayload). A restore of a set file, whose every record
// carries its parts, prepares none.
func (prep *valueMergePrep) preparesPayloads() bool {
	return slices.ContainsFunc(prep.order, prep.preparesPayload)
}

// prepareRecordPayloads prepares every record but a light one with its
// payload (prepareRecordPayload), on up to GOMAXPROCS goroutines
// (forEachIndexParallel), and applies the prepared records in dependency
// order. A record's preparation reads only what the merge fixed before it and
// writes only its own result, so each is prepared as it would be alone. It
// returns what preparing them one by one would: ctx's cause when ctx was
// cancelled before the first record in dependency order that failed was
// started, or once a record before it was prepared; otherwise that record's
// failure.
func (prep *valueMergePrep) prepareRecordPayloads(ctx context.Context, relocate PersistedRefVisitor) error {
	ids := make([]uint64, 0, len(prep.order))
	for _, id := range prep.order {
		if prep.preparesPayload(id) {
			ids = append(ids, id)
		}
	}
	prepared := make([]preparedRecordPayload, len(ids))
	// cancelled[i] is whether ctx was cancelled once record i was prepared,
	// when preparing the records one by one wouldn't have started the next.
	cancelled := make([]bool, len(ids))
	failures := make([]bool, len(ids))
	if err := forEachIndexParallel(len(ids), func(i int) (err error) {
		defer func() { failures[i] = err != nil }()
		if err := context.Cause(ctx); err != nil {
			return err
		}
		if prep.payloadPreparing != nil {
			if err := prep.payloadPreparing(ids[i]); err != nil {
				return err
			}
		}
		if prepared[i], err = prep.prepareRecordPayload(ids[i], relocate, prep.earlyNumbers(ids[i])); err != nil {
			return err
		}
		cancelled[i] = context.Cause(ctx) != nil
		return nil
	}); err != nil {
		if slices.Contains(cancelled[:slices.Index(failures, true)], true) {
			return context.Cause(ctx)
		}
		return err
	}
	for i, id := range ids {
		p := prepared[i]
		if p.numbers != nil {
			// Relocated to its final numbers as it was prepared: the
			// merge keeps the record at those alone, and its call and
			// offers at its provisional numbers too, for a commit that
			// keeps the entry's value instead.
			if prep.prerelocated == nil {
				prep.prerelocated = map[uint64]*prerelocatedRecord{}
			}
			// One-to-one by earlyNumbers.
			prep.prerelocated[id] = newPreparedRelocation(p.record, p.numbers)
			call := prep.records[id].Call
			prep.records[id] = PersistedRecord{ResultID: prep.firstID + id - 1, Call: call, Envelope: PersistedResultEnvelope{PendingOffers: p.offers}}
		} else {
			prep.records[id] = p.record
		}
		prep.refs[id] = p.refs
		prep.completeParts[id] = p.completeParts
		prep.landed[id] = p.landed
	}
	return nil
}

// preparedRecordPayload is a record prepared with its payload
// (prepareRecordPayload), which prepareRecordPayloads applies to the merge's
// preparation. A record relocated to its final numbers as it was prepared
// has the final number of each provisional number it references, in
// numbers, and its offers at their provisional numbers too, in offers.
type preparedRecordPayload struct {
	record        PersistedRecord
	refs          []uint64
	completeParts []string
	landed        landedParts
	numbers       map[uint64]sharedResultID
	offers        []PersistedPartOffer
}

// earlyMergeRows decides the bundle's rows under the read lock as the commit
// would decide them as the cache stands (decideMergeRowsLocked), and returns
// nil when that fails: the commit decides again, and answers the failure.
func (c *Cache) earlyMergeRows(ctx context.Context, prep *valueMergePrep) *valueMergeCommit {
	commit := &valueMergeCommit{prep: prep, byOrdinal: map[uint64]*mergeRow{}, now: c.clockNow().Unix()}
	read := c.readLockGraphGathered(ctx, workMerge)
	defer read.Unlock()
	if err := c.decideMergeRowsLocked(commit); err != nil {
		return nil
	}
	return commit
}

// keptRows returns, by ordinal, the records commit keeps rather than
// installs.
func (commit *valueMergeCommit) keptRows() map[uint64]bool {
	kept := map[uint64]bool{}
	for _, row := range commit.rows {
		if row.action == mergeKeep && !commit.prep.held[row.ordinal] {
			kept[row.ordinal] = true
		}
	}
	return kept
}

// earlyNumbers returns the final number the early decision (earlyMergeRows)
// gives each provisional number, for the record of ordinal id, or nil when
// the record isn't to be relocated early: nothing was decided early, its row
// doesn't install its record, a row it can name was left out of the merge,
// or two rows it can name land on one entry. A record names only itself, its
// direct dependencies and, in its offers, their owners' dependencies and
// services, so with the function it returns its preparation relocates every
// reference, and to numbers that each name one provisional number: a commit
// that decides other numbers relocates the record from those
// (relocateMergeRowsLocked).
func (prep *valueMergePrep) earlyNumbers(id uint64) func(uint64) (sharedResultID, bool) {
	if prep.early == nil {
		return nil
	}
	row := prep.early.byOrdinal[id]
	if row == nil || !row.action.installs() {
		return nil
	}
	final := func(provisional uint64) (sharedResultID, bool) {
		decided := prep.early.entryOf(provisional - prep.firstID + 1)
		if decided == nil {
			return 0, false
		}
		return decided.id, true
	}
	named := []uint64{id}
	for _, dep := range prep.index[id].Deps {
		named = append(named, uint64(dep))
	}
	for _, offer := range prep.index[id].Record.Envelope.PendingOffers {
		named = append(named, offer.Owner.DependencyIDs...)
		for _, service := range offer.Value.Services {
			named = append(named, service.ServiceResultID)
		}
	}
	landed := make(map[sharedResultID]uint64, len(named))
	for _, ordinal := range named {
		n, ok := final(prep.firstID + ordinal - 1)
		if !ok {
			return nil
		}
		if other, ok := landed[n]; ok && other != ordinal {
			return nil
		}
		landed[n] = ordinal
	}
	return final
}

// recipe returns the recipe of row id: a held row's, that of the frame of the
// entry it stands for (resolveHeldRows), and a record's, as its plan derived
// it.
func (prep *valueMergePrep) recipe(id uint64) digest.Digest {
	if plan, ok := prep.plans[id]; ok {
		return plan.recipe
	}
	return prep.heldRows[id].recipe
}

// planOf returns the identity plan of row id: a held row's is its recipe alone
// (planMergeIdentities).
func (prep *valueMergePrep) planOf(id uint64) transferIdentityPlan {
	if plan, ok := prep.plans[id]; ok {
		return plan
	}
	return transferIdentityPlan{recipe: prep.heldRows[id].recipe}
}

// heldRowEntry is the entry a held row stands for, as the preparation found
// it: its replacement count then, and its frame's recipe.
type heldRowEntry struct {
	res          *sharedResult
	replacements uint64
	recipe       digest.Digest
	// term is the call that made the entry, for what the merge records it
	// answers, where that call can differ.
	term *frameTerm
}

// heldEntryLocked returns the entry a held row stands for, or nil. The
// recipient's own number and replacement count name it exactly. A V names the
// entry that holds that value. Requires egraphMu.
func (c *Cache) heldEntryLocked(held *HeldRow) *sharedResult {
	if held.Number != 0 {
		res := c.resultsByID[sharedResultID(held.Number)]
		if res == nil || res.replacements != held.Replacements {
			return nil
		}
		return res
	}
	// The current entry of a step that follows from its inputs is found by
	// its V, which is its K.
	if res := c.currentEntryForRecipeLocked(held.V); res != nil && currentOfValue(res, held.V) {
		return res
	}
	return c.entryOfValueLocked(held.V, c.clockNow().Unix())
}

// preparedHeldEntryLocked returns the entry the preparation found the held
// row of ordinal to stand for, while the cache still has it at its
// replacement count, and nil otherwise. Requires egraphMu.
func (c *Cache) preparedHeldEntryLocked(prep *valueMergePrep, ordinal uint64) *sharedResult {
	held := prep.heldRows[ordinal]
	if held.res == nil || c.resultsByID[held.res.id] != held.res || held.res.replacements != held.replacements {
		return nil
	}
	return held.res
}

// resolveHeldRows marks the bundle's held rows, finds the entry each stands
// for (prep.heldRows), and returns, by ordinal, their call frames. A held row
// is stale (prep.stale, sorted) when the commit would find it so as the cache
// stands (planValueMergeLocked), so the list is complete for this moment. It
// derives the frames' recipes after egraphMu is released, since deriving can
// read the cache.
func (c *Cache) resolveHeldRows(ctx context.Context, prep *valueMergePrep) map[uint64]*ResultCall {
	frames := map[uint64]*ResultCall{}
	read := c.readLockGraphGathered(ctx, workMerge)
	now := c.clockNow().Unix()
	for _, row := range prep.bundle.Rows {
		if row.Held == nil {
			continue
		}
		id := uint64(row.Ordinal)
		prep.held[id] = true
		cur := c.heldEntryLocked(row.Held)
		why := c.heldRowStaleWhyLocked(cur, row.ExpiresAtUnix, now)
		var frame *ResultCall
		if why == "" {
			if frame = cur.loadResultCall(); frame == nil {
				why = "no call frame"
			}
		}
		if why != "" {
			prep.markStale(row.Ordinal, why)
			continue
		}
		frames[id] = frame
		prep.heldRows[id] = heldRowEntry{res: cur, replacements: cur.replacements}
	}
	read.Unlock()
	for id, frame := range frames {
		recipe, err := frame.deriveRecipeDigest(c)
		if err != nil {
			prep.markStale(TransferOrdinal(id), fmt.Sprintf("recipe: %v", err))
			continue
		}
		held := prep.heldRows[id]
		held.recipe = recipe
		if prep.answers != nil && frame.canDiffer() {
			term, err := c.frameTermOf(frame)
			if err != nil {
				prep.markStale(TransferOrdinal(id), fmt.Sprintf("term: %v", err))
				continue
			}
			held.term = &term
		}
		prep.heldRows[id] = held
	}
	slices.Sort(prep.stale)
	return frames
}

// markStale records the held row ordinal as stale at preparation, and why.
func (prep *valueMergePrep) markStale(ordinal TransferOrdinal, why string) {
	prep.stale = append(prep.stale, ordinal)
	if prep.staleWhy == nil {
		prep.staleWhy = map[TransferOrdinal]string{}
	}
	prep.staleWhy[ordinal] = why
}

// staleReasons are why each of prep's stale rows is stale, in their order.
func (prep *valueMergePrep) staleReasons() []string {
	why := make([]string, len(prep.stale))
	for i, ordinal := range prep.stale {
		why[i] = prep.staleWhy[ordinal]
	}
	return why
}

// heldRowStaleWhyLocked says why a held row with the expiry doesn't hold on
// cur, the entry it names, and "" when it holds: merge would keep cur's value
// for a record with that expiry (decideMergeRowLocked) only when cur has a
// value, and the value hasn't expired or the row has. An engine stands on no
// unbound entry: not on one that hasn't run, which the record may bring the
// run of, nor on one that follows from such an entry, whose value isn't
// decided yet. Nor does it stand on one closed for a mixed run. Requires
// egraphMu.
func (c *Cache) heldRowStaleWhyLocked(cur *sharedResult, expiresAtUnix, now int64) string {
	switch {
	case cur == nil:
		return "no entry"
	case cur.runState == entryUnrun:
		return "hasn't run"
	case c.unboundLocked(cur):
		return "unbound"
	case mixedBeyond(cur, nil):
		return "closed for a mixed run"
	case c.resultExpiredAtLocked(cur, now) && (expiresAtUnix == 0 || expiresAtUnix > now):
		return "expired"
	}
	return ""
}

// prepareRecordPayload validates the record of ordinal id with its payload,
// as validateTransferRecord does, and relocates it in full to its provisional
// numbers with relocate. One visit of the record's references both checks
// and relocates them, since visiting decodes its payload; its offers, whose
// references validateTransferRecordContent checks, are relocated apart. With
// final, the same visit relocates every reference on to the final number
// final gives its provisional number, which must give one, so the record is
// decoded and encoded once to reach the numbers the commit installs it at;
// the result's numbers are those final numbers, by provisional number, when
// any differs, and its offers the record's offers at provisional numbers. It
// returns the prepared record and changes nothing in prep.
func (prep *valueMergePrep) prepareRecordPayload(id uint64, relocate PersistedRefVisitor, final func(uint64) (sharedResultID, bool)) (preparedRecordPayload, error) {
	row := prep.index[id]
	// The record's payloads are decoded once for its validation, its part
	// mapping and its part description, which all read them as sent; the
	// visit below checks and relocates its references.
	memos := payloadMemos{}
	direct, err := validateMemoTransferRecordContent(row.Record, namedDependencies(row.DepNumbers), memos)
	if err != nil {
		return preparedRecordPayload{}, fmt.Errorf("row %d: %w", id, err)
	}
	outputs, err := mapMemoTransferredOutputs(row.Record, memos)
	if err != nil {
		return preparedRecordPayload{}, err
	}
	// The complete parts and what the record says of its run are read from the
	// parts' addresses and states, which relocation leaves as sent, so they're
	// described as sent.
	completeParts, copied := memoRecordPartKeys(row.Record, memos)
	landed, err := landedPartsOf(outputs, row.Record.Envelope.PendingOffers, copied)
	if err != nil {
		return preparedRecordPayload{}, fmt.Errorf("row %d: %w", id, err)
	}
	var refs []uint64
	numbers := map[uint64]sharedResultID{}
	moved := false
	collect := func(relocate PersistedRefVisitor) PersistedRefVisitor {
		return func(ref *PersistedRef) error {
			if err := relocate(ref); err != nil {
				return err
			}
			if ref.RecipeID == nil && ref.ResultID != 0 {
				refs = append(refs, ref.ResultID)
				if final != nil {
					n, ok := final(ref.ResultID)
					if !ok {
						return fmt.Errorf("row %d: reference %d is outside the merged closure", id, ref.ResultID)
					}
					numbers[ref.ResultID] = n
					moved = moved || uint64(n) != ref.ResultID
					ref.ResultID = uint64(n)
				}
			}
			return nil
		}
	}
	// The record's own references name rows by the numbers that it has for
	// them, as do its direct dependencies here; its offers, the bundle's, by
	// ordinal.
	checkDirect := directTransferReferences(direct)
	ownRef := collect(recordReferences(row, relocate))
	bare := row.Record
	bare.Envelope.PendingOffers = nil
	// The visit reads each payload's decode from memos, and is their last
	// reader.
	rec, err := visitMemoEncodedReferences(bare, memos, func(ref *PersistedRef) error {
		if err := checkDirect(ref); err != nil {
			return fmt.Errorf("row %d: %w", id, err)
		}
		return ownRef(ref)
	})
	if err != nil {
		return preparedRecordPayload{}, err
	}
	if rec.Envelope.PendingOffers, err = clonePartOffers(row.Record.Envelope.PendingOffers); err != nil {
		return preparedRecordPayload{}, err
	}
	offerRef := collect(relocate)
	for i := range rec.Envelope.PendingOffers {
		if err := visitPersistedPartOffer(&rec.Envelope.PendingOffers[i], nil, offerRef); err != nil {
			return preparedRecordPayload{}, err
		}
	}
	slices.Sort(refs)
	rec.Envelope.Imported = true
	out := preparedRecordPayload{record: rec, refs: slices.Compact(refs), landed: landed, completeParts: completeParts}
	if moved {
		// Relocated to its final numbers, call and all: the record's call
		// and offers at provisional numbers are the merge's too.
		out.numbers = numbers
		if out.offers, err = clonePartOffers(row.Record.Envelope.PendingOffers); err != nil {
			return preparedRecordPayload{}, err
		}
		for i := range out.offers {
			if err := visitPersistedPartOffer(&out.offers[i], nil, relocate); err != nil {
				return preparedRecordPayload{}, err
			}
		}
	} else {
		// The record shares its call with the private cache's entry, whose
		// identity merge applies.
		out.record.Call = prep.records[id].Call
	}
	return out, nil
}

// embedMergedParts prepares the bundle's parts for the cache: the outputs with
// chains become offers embedded in their records (one with none offers nothing,
// and its part has no offer), and every offer the records carry has its chain's
// layers taken from the cache's table (valueMergePrep.chains), by ordinal and
// part key: the bundle's check refused a row that offers one part twice. values
// are the outputs' values, as the check read them.
func (c *Cache) embedMergedParts(bundle *ValueBundle, values []SnapshotValue) (map[uint64]map[string][]*storedLayer, error) {
	index := map[uint64]*TransferredValue{}
	for i := range bundle.Rows {
		index[uint64(bundle.Rows[i].Ordinal)] = &bundle.Rows[i]
	}
	for i, output := range bundle.Outputs {
		if output.Chain == nil {
			continue
		}
		row := index[uint64(output.Ordinal)]
		row.Record.Envelope.PendingOffers = append(row.Record.Envelope.PendingOffers, PersistedPartOffer{Address: output.Address, Value: values[i], Chain: *output.Chain, Owner: *output.Owner})
	}
	bundle.Outputs = nil
	var chains map[uint64]map[string][]*storedLayer
	for i := range bundle.Rows {
		row := &bundle.Rows[i]
		for _, offer := range row.Record.Envelope.PendingOffers {
			key, err := partAddressKey(offer.Address)
			if err != nil {
				return nil, err
			}
			if chains == nil {
				chains = map[uint64]map[string][]*storedLayer{}
			}
			if chains[uint64(row.Ordinal)] == nil {
				chains[uint64(row.Ordinal)] = map[string][]*storedLayer{}
			}
			chains[uint64(row.Ordinal)][key] = c.storedLayers.hold(offer).layers
		}
	}
	return chains, nil
}

// cloneValueBundle copies a bundle for merge to change, leaving the input
// untouched, without encoding its payloads: each record and each output
// field by field. Layers, the bundle's and its chains', are copied no deeper
// than their slices: an offered layer is never written after it's built
// (clonePartOffer).
func cloneValueBundle(in ValueBundle) (ValueBundle, error) {
	return copyValueBundle(in, true)
}

// copyValueBundle is cloneValueBundle, which also copies the bytes of each
// record's payload when payloads is true. Without it, the copy's envelopes
// carry the input's bytes (copyPersistedEnvelope).
func copyValueBundle(in ValueBundle, payloads bool) (ValueBundle, error) {
	out := ValueBundle{Roots: slices.Clone(in.Roots), Calls: slices.Clone(in.Calls), InputDigests: cloneDigestLists(in.InputDigests), Layers: slices.Clone(in.Layers), Addresses: maps.Clone(in.Addresses), Store: in.Store}
	for i := range out.Calls {
		call := &out.Calls[i]
		call.Inputs, call.Extras = slices.Clone(call.Inputs), slices.Clone(call.Extras)
	}
	if in.Rows != nil {
		out.Rows = make([]TransferredValue, len(in.Rows))
	}
	for i, value := range in.Rows {
		env, err := copyPersistedEnvelope(value.Record.Envelope, payloads)
		if err != nil {
			return ValueBundle{}, err
		}
		value.Record.Envelope = env
		value.Record.Call = value.Record.Call.clone()
		value.Record.SnapshotLinks = cloneSnapshotRefLinks(value.Record.SnapshotLinks)
		value.Deps, value.DepNumbers, value.Contents = slices.Clone(value.Deps), slices.Clone(value.DepNumbers), slices.Clone(value.Contents)
		value.Reads = cloneTransferredReads(value.Reads)
		value.ReturnedReads = cloneTransferredReads(value.ReturnedReads)
		out.Rows[i] = value
	}
	if in.Outputs != nil {
		out.Outputs = make([]TransferredOutput, len(in.Outputs))
		for i, output := range in.Outputs {
			cloned, err := cloneTransferredOutput(output)
			if err != nil {
				return ValueBundle{}, err
			}
			out.Outputs[i] = cloned
		}
	}
	return out, nil
}

// cloneTransferredReads copies reads with every list and byte they hold: a
// prepared merge keeps them.
func cloneTransferredReads(reads []TransferredRead) []TransferredRead {
	out := slices.Clone(reads)
	for i := range out {
		read := &out[i]
		read.Steps, read.Return = bytes.Clone(read.Steps), bytes.Clone(read.Return)
		read.NonRev, read.Answers = cloneDigestLists(read.NonRev), cloneDigestLists(read.Answers)
	}
	return out
}

func cloneDigestLists(lists [][]string) [][]string {
	out := slices.Clone(lists)
	for i := range out {
		out[i] = slices.Clone(out[i])
	}
	return out
}

// cloneTransferredOutput copies output for merge to change, as
// clonePartOffer copies an offer: every nested map, slice and pointer of its
// address, value, chain, prefix and owner, sharing the chain's layers. It
// refuses an output whose chain can't be encoded as the bundle is.
func cloneTransferredOutput(output TransferredOutput) (TransferredOutput, error) {
	output.Address = clonePartAddress(output.Address)
	if output.Value != nil {
		value := *output.Value
		value.Services, value.Record = slices.Clone(value.Services), bytes.Clone(value.Record)
		output.Value = &value
	}
	if output.Chain != nil {
		chain, err := cloneOfferedChain(*output.Chain)
		if err != nil {
			return TransferredOutput{}, err
		}
		output.Chain = &chain
	}
	if output.Prefix != nil {
		prefix := *output.Prefix
		prefix.Address = clonePartAddress(prefix.Address)
		output.Prefix = &prefix
	}
	if output.Owner != nil {
		owner := PersistedOfferOwner{DependencyIDs: slices.Clone(output.Owner.DependencyIDs)}
		output.Owner = &owner
	}
	output.Layers = slices.Clone(output.Layers)
	return output, nil
}

// transferIdentityPlanOf derives the identity of res, a record in the private
// cache c: its recipe, and its term's self digest, inputs and provenance.
func (c *Cache) transferIdentityPlanOf(res *sharedResult) (transferIdentityPlan, error) {
	frame := res.loadResultCall()
	recipe, err := frame.deriveRecipeDigest(c)
	if err != nil {
		return transferIdentityPlan{}, err
	}
	self, refs, err := frame.selfDigestAndInputRefs(c)
	if err != nil {
		return transferIdentityPlan{}, err
	}
	plan := transferIdentityPlan{frame: frame, description: res.description, recordType: res.recordType, recipe: recipe, self: self, inputRefs: refs}
	plan.provenance, err = c.inputProvenanceForRefs(refs)
	if err != nil {
		return transferIdentityPlan{}, err
	}
	for _, ref := range refs {
		dig, err := ref.inputValue(c)
		if err != nil {
			return transferIdentityPlan{}, err
		}
		plan.inputs = append(plan.inputs, dig)
	}
	return plan, nil
}

// warmMergeTargetParts reads the complete parts of the entries the rows are
// likely to land on, each record's recipe's current entry and those the
// preparation found, so the reply can report them without capturing under the
// lock. It holds the entries whose parts it must read again for their captures
// together (holdRowsForCapture), in a few holds of egraphMu for writing
// rather than two for each: each hold waits for egraphMu's readers.
func (c *Cache) warmMergeTargetParts(ctx context.Context, prep *valueMergePrep) {
	reader := c.completePartSizeReader()
	read := c.readLockGraphGathered(ctx, workMerge)
	targets := make([]*sharedResult, 0, len(prep.order))
	seen := map[*sharedResult]bool{}
	warm := func(res *sharedResult) {
		if res != nil && c.resultsByID[res.id] == res && !seen[res] && !res.holdsUnpreparedPayload() && !completePartsCurrent(res, reader) {
			seen[res] = true
			targets = append(targets, res)
		}
	}
	// A held row's entry is the one the preparation found it to stand for.
	for _, id := range prep.order {
		if held := prep.heldRows[id].res; held != nil {
			warm(held)
		} else {
			warm(c.currentEntryForRecipeLocked(prep.recipe(id)))
		}
	}
	for _, res := range prep.targets {
		warm(res)
	}
	read.Unlock()
	if len(targets) == 0 {
		return
	}
	op, err := c.beginCacheOperation()
	if err != nil {
		return
	}
	defer op.finish(false)
	held, release := c.holdRowsForCapture(ctx, targets)
	if c.testWarmHeld != nil {
		c.testWarmHeld()
	}
	for _, h := range held {
		c.completePartsHeld(ctx, h.row, reader, h.run)
	}
	if c.testWarmCaptured != nil {
		c.testWarmCaptured()
	}
	// Warming is a cache the reply reads only while it still describes an
	// entry's value: a failure to let a target go costs nothing here, as a
	// capture's own failure doesn't.
	_ = release()
}

// mergeAttachmentWaitLocked returns the attachment to wait on when an entry
// the merge lands on, or a held row's entry, is still attaching: merge changes
// nothing until every one is settled. Requires egraphMu.
func (c *Cache) mergeAttachmentWaitLocked(commit *valueMergeCommit) (*sharedResult, <-chan struct{}) {
	for _, row := range commit.rows {
		if res := row.target; res != nil && res.attachmentState() == resultAttachmentOpen {
			wait, _ := res.attachmentWait()
			return res, wait
		}
	}
	prep := commit.prep
	for id := range prep.held {
		if commit.byOrdinal[id] != nil {
			continue
		}
		res := c.preparedHeldEntryLocked(prep, id)
		if res != nil && res.attachmentState() == resultAttachmentOpen {
			wait, _ := res.attachmentWait()
			return res, wait
		}
	}
	return nil, nil
}

// mergeAction is what merge does with one record.
type mergeAction uint8

const (
	// mergeCreate: the recipe has no current entry; a new entry stores the
	// record.
	mergeCreate mergeAction = iota
	// mergeKeep: the current entry keeps its value.
	mergeKeep
	// mergeReplace: the current entry's value has expired, and the record
	// replaces it in place.
	mergeReplace
	// mergeRetire: the current entry's expired value is in use, or it has
	// another V than the record; the entry is retired and a new entry stores
	// the record.
	mergeRetire
)

// installs reports whether the action stores the record as a value.
func (a mergeAction) installs() bool {
	return a != mergeKeep
}

// mergeRow is one record's decision.
type mergeRow struct {
	ordinal uint64
	value   *TransferredValue
	plan    transferIdentityPlan
	action  mergeAction
	// key is the record's K over the names of the entries the rows below it
	// land on, inputs its term's inputs over them, and v the V of the entry
	// it lands on (cache_merge_landing.go). canDiffer is whether its step
	// can differ.
	key, v    digest.Digest
	inputs    []digest.Digest
	canDiffer bool
	// recipe is, on a row that installs, the recipe digest of its frame as
	// installed: its own over the recipes of those entries, which another
	// record may have given another than the sender's.
	recipe digest.Digest
	// lands is the row whose entry this one lands on, when another row
	// decided it.
	lands *mergeRow
	// group is the records of the row's value, nil for a held row, and
	// decided marks the row that has been decided for them
	// (landMergeRowsLocked).
	group   *mergeGroup
	decided bool
	// target is the recipe's entry before the merge, if any.
	target *sharedResult
	// res is the entry that holds the record's value after the merge: the
	// target, or a new entry.
	res *sharedResult
	// expired marks an incoming record that had expired when merge decided.
	expired bool
	// keptExpired marks a kept value that had expired.
	keptExpired bool
	// unchanged marks a kept record of the Cloud's that its entry merged
	// already at the same change stamp, unchanged here since: its identity
	// and the Cloud's copy aren't taught again (unchangedCloudRowLocked).
	unchanged bool
	// runOfImage says that the run the row's record names is an engine
	// image's.
	runOfImage bool
	// rec and deps are the record relocated to the final numbers, for an
	// action that installs it. firstUse is set for a record installed with
	// its payload unprepared (relocateUnpreparedRow).
	rec      PersistedRecord
	deps     []sharedResultID
	firstUse *mergedFirstUse
	// offers are the record's incoming offers, and admitted those this row's
	// selection admitted, in commit order: a later row can still supersede
	// one for the same part. The final set per entry and part key is
	// commit.finalOffers (selectMergedOffersLocked).
	offers   []PersistedPartOffer
	admitted []layeredOffer
}

// valueMergeCommit is a merge decided and checked, ready to change the cache.
type valueMergeCommit struct {
	prep      *valueMergePrep
	from      CacheID
	rows      []*mergeRow
	byOrdinal map[uint64]*mergeRow
	// heldAt has the entry each held row lands on, by ordinal,
	// for a held row whose entry holds a value that hasn't expired
	// (keptHeldEntryLocked): merge keeps that value, and nothing of
	// the row installs or changes, so the row has no mergeRow. It is nil
	// until a row is so kept, and kept counts them. Any other held row has a
	// mergeRow, as a record has.
	heldAt []*sharedResult
	kept   int
	// byNumber maps each row's entry number to the entry it lands on, and
	// installed each entry that takes a record to the row it takes.
	byNumber  map[sharedResultID]*sharedResult
	installed map[*sharedResult]*mergeRow
	// finalOffers holds, for each entry a row admits offers to, its offer
	// per part key as the commit leaves it, and newOffers the keys whose
	// final offer is an admitted one (selectMergedOffersLocked).
	finalOffers map[*sharedResult]map[string]layeredOffer
	newOffers   map[*sharedResult]map[string]bool

	// hold has the commit hold every entry it lands on (RestoreValues).
	hold  bool
	roots []MergedRoot
	now   int64
	// steps times the steps of the commit's own work under the hold, when a
	// recording asks for it; nil otherwise (beginMergeSteps).
	steps *mergeSteps
}

// entryOf returns the entry the row of ordinal lands on, nil when the commit
// decided no such row: a record's, or a held row's.
func (commit *valueMergeCommit) entryOf(ordinal uint64) *sharedResult {
	if row := commit.byOrdinal[ordinal]; row != nil {
		return row.res
	}
	return commit.keptHeldEntry(ordinal)
}

// keptHeldEntry returns the entry of the held row of ordinal that merge only
// keeps (valueMergeCommit.heldAt), nil for any other row.
func (commit *valueMergeCommit) keptHeldEntry(ordinal uint64) *sharedResult {
	if ordinal < uint64(len(commit.heldAt)) {
		return commit.heldAt[ordinal]
	}
	return nil
}

// planValueMergeLocked runs every check of commit's merge that can fail,
// without changing the cache, over its decided rows: decided is what deciding
// them returned. Requires egraphMu for writing. It ends a step of steps, which
// may be nil, as each of its parts is done: they replace one step for the
// whole plan, so that a recording says which part takes the time.
func (c *Cache) planValueMergeLocked(ctx context.Context, commit *valueMergeCommit, decided error, steps *mergeSteps) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	prep, now := commit.prep, commit.now

	// A held row holds when merge would keep the value of the entry it names
	// for a record with the row's expiry, as the cache stands before the
	// merge.
	if stale, why := c.staleHeldRowsLocked(prep, now); len(stale) > 0 {
		return &mergeStaleError{ordinals: stale, why: why}
	}
	steps.done("plan.stale")

	if decided != nil {
		return decided
	}
	// Everything after the decisions reads the payloads and parts of the
	// records merge installs, which a light record doesn't have: the cache
	// changed since the preparation.
	if commit.installsLight() {
		return errMergeNeedsFullPrep
	}
	commit.byNumber = make(map[sharedResultID]*sharedResult, len(commit.rows))
	commit.installed = map[*sharedResult]*mergeRow{}
	for _, row := range commit.rows {
		commit.byNumber[row.res.id] = row.res
		if row.action.installs() {
			commit.installed[row.res] = row
		}
	}
	steps.done("plan.maps")

	if err := c.relocateMergeRowsLocked(commit); err != nil {
		return err
	}
	steps.done("plan.relocate")
	if err := c.selectMergedOffersLocked(commit); err != nil {
		return err
	}
	steps.done("plan.offers")
	if err := c.checkMergeGraphLocked(ctx, commit); err != nil {
		return err
	}
	steps.done("plan.check")
	return nil
}

// decideMergeRowsLocked decides what commit's merge does with each record of
// its prepared bundle as the cache stands, by commit's clock: the rows of the
// unexpired roots' closure, each with its action and the entry it lands on
// (landMergeRowsLocked). It reads the cache and changes nothing: egraphMu is
// held for reading at least.
func (c *Cache) decideMergeRowsLocked(commit *valueMergeCommit) error {
	prep, now := commit.prep, commit.now
	// An expired root is skipped, with whatever only it needs, unless the
	// bundle is a part of a set file (valueMergePrep.restore).
	var merged map[uint64]bool
	merged, commit.roots = prep.liveClosure(now)

	for _, id := range prep.order {
		if !merged[id] {
			continue
		}
		value := prep.index[id]
		if res := c.keptHeldEntryLocked(commit, id); res != nil {
			if commit.heldAt == nil {
				commit.heldAt = make([]*sharedResult, len(prep.bundle.Rows)+1)
			}
			commit.heldAt[id] = res
			commit.kept++
			continue
		}
		row := &mergeRow{ordinal: id, value: value, plan: prep.planOf(id)}
		// A run that the image's own bundle names is the image's, as is one a
		// record says is (TransferredValue.RunOfImage).
		row.runOfImage = value.Run != nil && (prep.from == imageCacheID || value.RunOfImage)
		row.expired = value.ExpiresAtUnix != 0 && value.ExpiresAtUnix <= now
		commit.rows = append(commit.rows, row)
		commit.byOrdinal[id] = row
	}
	return c.landMergeRowsLocked(commit)
}

// keptHeldEntryLocked returns the entry the held row of ordinal id lands on
// when merge only keeps it: the entry the preparation found the row to stand
// for, if its value hasn't expired at commit's clock. Any other held row, with
// no entry or one that has expired, is decided as a record is
// (decideMergeRowLocked). A held row that is kept has no record to relocate, no
// identity to teach its entry and no parts to admit: only its entry matters.
// Requires egraphMu.
func (c *Cache) keptHeldEntryLocked(commit *valueMergeCommit, id uint64) *sharedResult {
	if !commit.prep.held[id] {
		return nil
	}
	cur := c.preparedHeldEntryLocked(commit.prep, id)
	if cur == nil || c.resultExpiredAtLocked(cur, commit.now) {
		return nil
	}
	return cur
}

// liveClosure returns the rows the bundle's unexpired roots need, judged at
// now, and each root, in order, marked expired or not: an expired root is
// skipped, with whatever only it needs. It reads the prepared bundle alone.
//
// A part of a set file (valueMergePrep.restore) is one bundle cut into parts,
// so it skips nothing. The bundle merged whole lands an expired record when
// an unexpired root's closure needs it, and the cache keeps such a record
// for as long as that root does, though no lookup hits it. A part can't
// tell whether a root of a later part needs one of its expired roots, which
// that part names as a held row, so every root lands, an expired one
// unretained (MergedRoot.Expired), and the restore's hold keeps it until the
// file ends. Then the entries nothing retains or depends on are released:
// those the bundle merged whole would not have landed.
func (prep *valueMergePrep) liveClosure(now int64) (map[uint64]bool, []MergedRoot) {
	merged := map[uint64]bool{}
	var roots []MergedRoot
	var need func(uint64)
	need = func(id uint64) {
		if merged[id] {
			return
		}
		merged[id] = true
		row := prep.index[id]
		for _, dep := range row.Deps {
			need(uint64(dep))
		}
		for _, offer := range row.Record.Envelope.PendingOffers {
			for _, dep := range offer.Owner.DependencyIDs {
				need(dep)
			}
		}
	}
	for _, root := range prep.bundle.Roots {
		expiry := prep.index[uint64(root.Ordinal)].ExpiresAtUnix
		expired := root.ExpiresAtUnix != 0 && root.ExpiresAtUnix <= now || expiry != 0 && expiry <= now
		roots = append(roots, MergedRoot{Ordinal: root.Ordinal, Expired: expired})
		if !expired || prep.restore {
			need(uint64(root.Ordinal))
		}
	}
	return merged, roots
}

// staleHeldRowsLocked returns, sorted, the held rows that don't hold as the
// cache stands (heldRowStaleWhyLocked), and each one's reason in the same order,
// with expiries judged at now. Requires egraphMu.
func (c *Cache) staleHeldRowsLocked(prep *valueMergePrep, now int64) ([]TransferOrdinal, []string) {
	why := map[TransferOrdinal]string{}
	for _, id := range prep.order {
		if !prep.held[id] {
			continue
		}
		row := prep.index[id]
		if reason := c.heldRowStaleWhyLocked(c.preparedHeldEntryLocked(prep, id), row.ExpiresAtUnix, now); reason != "" {
			why[TransferOrdinal(id)] = reason
		}
	}
	if len(why) == 0 {
		return nil, nil
	}
	stale := slices.Sorted(maps.Keys(why))
	reasons := make([]string, len(stale))
	for i, ordinal := range stale {
		reasons[i] = why[ordinal]
	}
	return stale, reasons
}

// installsLight reports whether the commit installs a light record.
func (commit *valueMergeCommit) installsLight() bool {
	for _, row := range commit.rows {
		if row.action.installs() && commit.prep.light[row.ordinal] {
			return true
		}
	}
	return false
}

// decideMergeRowLocked decides what a record does on the entry it lands on,
// cur, or on a new one. other says that cur has a V that isn't the record's:
// the record isn't installed on it. fresh is the number a new entry takes.
// Requires egraphMu.
func (c *Cache) decideMergeRowLocked(row *mergeRow, cur *sharedResult, other bool, now int64, fresh sharedResultID) {
	row.target = cur
	switch {
	case cur == nil:
		row.action, row.res = mergeCreate, &sharedResult{id: fresh}
	case !c.resultExpiredAtLocked(cur, now):
		row.action, row.res = mergeKeep, cur
	case row.expired:
		row.action, row.res, row.keptExpired = mergeKeep, cur, true
	case !other && !c.resultInUseLocked(cur):
		row.action, row.res = mergeReplace, cur
	default:
		row.action, row.res = mergeRetire, &sharedResult{id: fresh}
	}
}

// prerelocatedRecord is a record a merge relocated before its commit took
// egraphMu (prerelocateMergeRows), with the final number it gave each
// provisional number it renumbered.
//
// A record relocated as it was prepared (earlyNumbers) is the only form of
// the record the merge keeps, so from gives back the provisional number of
// each final number it was given, for a commit whose numbers differ to
// relocate it from those; it is nil for any other.
type prerelocatedRecord struct {
	rec     PersistedRecord
	numbers map[uint64]sharedResultID
	from    map[uint64]uint64
	// firstUse and deps are, for a record left unprepared
	// (relocateUnpreparedRow), what its row takes with it: what preparing
	// the record at its first use takes, and its direct dependencies.
	firstUse *mergedFirstUse
	deps     []sharedResultID
}

// holds reports whether final, the commit's numbering, gives every number the
// relocation renumbered the number the relocation gave it. Relocating a
// record reads nothing but its own encoding and those numbers, so then the
// relocated record is the one the commit would relocate.
func (p *prerelocatedRecord) holds(final func(uint64) (sharedResultID, error)) bool {
	for provisional, n := range p.numbers {
		if got, err := final(provisional); err != nil || got != n {
			return false
		}
	}
	return true
}

// prerelocateMergeRows relocates, before the commit takes egraphMu for
// writing, each record the commit would relocate as the cache stands now:
// under the read lock it decides every row as the commit does
// (decideMergeRowsLocked), and with no lock held it renumbers each moved
// record's references, and relocates each record left unprepared
// (relocateUnpreparedRow), the records in parallel. The commit uses a
// relocated record only when every number it gave still holds
// (relocateMergeRowsLocked); any other is relocated under the lock, as
// before. Decoding and encoding a record's payload is most of a commit's
// hold of the lock on an engine taking a stream of merges, whose records
// mostly reference entries earlier merges made; a restore's set, whose
// records are all left unprepared, has every record it installs relocated.
// A merge that prepares no record with its payload and leaves none
// unprepared relocates nothing here, and doesn't decide its rows before its
// commit.
func (c *Cache) prerelocateMergeRows(ctx context.Context, prep *valueMergePrep) {
	if c.testNoPrerelocation || len(prep.stale) > 0 || len(prep.unprepared) == 0 && !prep.preparesPayloads() {
		return
	}
	commit := c.prerelocationDecision(ctx, prep)
	if commit == nil {
		return
	}
	final := func(provisional uint64) (sharedResultID, bool) {
		res := commit.entryOf(provisional - prep.firstID + 1)
		if res == nil {
			return 0, false
		}
		return res.id, true
	}
	// A record relocated as it was prepared is relocated again here, from
	// its numbers, when this decision gives it others: another merge
	// committed since the early decision, as a whole set merging on a lane
	// beside this one's does.
	finalErr := func(provisional uint64) (sharedResultID, error) {
		n, ok := final(provisional)
		if !ok {
			return 0, errMergeRowOutsideClosure
		}
		return n, nil
	}
	var moved, again []uint64
	var unprepared []*mergeRow
	for _, row := range commit.rows {
		if !row.action.installs() {
			continue
		}
		if prep.unprepared[row.ordinal] {
			unprepared = append(unprepared, row)
			continue
		}
		if pre := prep.prerelocated[row.ordinal]; pre != nil {
			if pre.from != nil && !pre.holds(finalErr) {
				again = append(again, row.ordinal)
			}
			continue
		}
		for _, provisional := range prep.refs[row.ordinal] {
			if n, ok := final(provisional); !ok || uint64(n) != provisional {
				moved = append(moved, row.ordinal)
				break
			}
		}
	}
	relocated := make([]*prerelocatedRecord, len(moved))
	_ = forEachIndexParallel(len(moved), func(i int) error {
		numbers := map[uint64]sharedResultID{}
		rec, err := VisitEncodedReferences(prep.records[moved[i]], func(ref *PersistedRef) error {
			if ref.RecipeID != nil || ref.ResultID == 0 {
				return nil
			}
			n, ok := final(ref.ResultID)
			if !ok {
				return errMergeRowOutsideClosure
			}
			numbers[ref.ResultID] = n
			ref.ResultID = uint64(n)
			return nil
		})
		// A record that doesn't relocate here is left to the commit, which
		// relocates it under the lock and answers its error.
		if err == nil {
			relocated[i] = &prerelocatedRecord{rec: rec, numbers: numbers}
		}
		return nil
	})
	// A record relocated again stays the merge's only form of it, so it is
	// taken only at numbers that each name one provisional number; any other
	// is left to the commit, which relocates it from the numbers it has.
	relocatedAgain := make([]*prerelocatedRecord, len(again))
	_ = forEachIndexParallel(len(again), func(i int) error {
		pre := prep.prerelocated[again[i]]
		rec, numbers, err := pre.relocateFrom(again[i], finalErr)
		if err == nil {
			relocatedAgain[i] = newPreparedRelocation(rec, numbers)
		}
		return nil
	})
	relocatedUnprepared := make([]*prerelocatedRecord, len(unprepared))
	_ = forEachIndexParallel(len(unprepared), func(i int) error {
		relocatedUnprepared[i] = prerelocateUnpreparedRow(prep, unprepared[i], final)
		return nil
	})
	if prep.prerelocated == nil {
		prep.prerelocated = make(map[uint64]*prerelocatedRecord, len(moved)+len(unprepared))
	}
	for i, ordinal := range moved {
		if relocated[i] != nil {
			prep.prerelocated[ordinal] = relocated[i]
		}
	}
	for i, row := range unprepared {
		if relocatedUnprepared[i] != nil {
			prep.prerelocated[row.ordinal] = relocatedUnprepared[i]
		}
	}
	for i, ordinal := range again {
		if relocatedAgain[i] != nil {
			prep.prerelocated[ordinal] = relocatedAgain[i]
		}
	}
	c.notePrerelocated(prep)
}

// prerelocationDecision is the decision prerelocateMergeRows relocates by, made
// now under the read lock, as the commit would decide, or nil when that installs
// a light record, which the commit prepares in full again first.
//
// A restore that prepared no record with its payload doesn't decide again
// here: its decision is the one its preparation made (early), since only the
// warming of its targets came between the two. A merge that commits meanwhile
// can cost it a relocation under the lock, and nothing else.
func (c *Cache) prerelocationDecision(ctx context.Context, prep *valueMergePrep) *valueMergeCommit {
	if prep.early != nil && !prep.preparesPayloads() {
		return prep.early
	}
	commit := &valueMergeCommit{prep: prep, byOrdinal: map[uint64]*mergeRow{}, now: c.clockNow().Unix()}
	read := c.readLockGraphGathered(ctx, workMerge)
	err := c.decideMergeRowsLocked(commit)
	read.Unlock()
	if err != nil {
		// The commit decides again, and answers it.
		return nil
	}
	if commit.installsLight() {
		return nil
	}
	return commit
}

// prerelocateUnpreparedRow relocates a record left unprepared as the commit
// would relocate it (relocateUnpreparedRow), at the numbers final gives, and
// notes each number it gives, the record's own among them, for the commit to
// check (prerelocatedRecord.holds). A record that doesn't relocate here is
// left to the commit, which relocates it under the lock and answers its
// error: it returns nil.
func prerelocateUnpreparedRow(prep *valueMergePrep, row *mergeRow, final func(uint64) (sharedResultID, bool)) *prerelocatedRecord {
	numbers := map[uint64]sharedResultID{prep.firstID + row.ordinal - 1: row.res.id}
	number := func(ordinal uint64) (sharedResultID, error) {
		n, ok := final(prep.firstID + ordinal - 1)
		if !ok {
			return 0, errMergeRowOutsideClosure
		}
		numbers[prep.firstID+ordinal-1] = n
		return n, nil
	}
	relocate := func(ref *PersistedRef) error {
		if ref.RecipeID != nil || ref.ResultID == 0 {
			return nil
		}
		n, ok := final(ref.ResultID)
		if !ok {
			return errMergeRowOutsideClosure
		}
		numbers[ref.ResultID] = n
		ref.ResultID = uint64(n)
		return nil
	}
	relocated := &mergeRow{ordinal: row.ordinal, value: row.value, res: row.res}
	if err := relocateUnpreparedRow(prep, relocated, prep.records[row.ordinal], number, relocate); err != nil {
		return nil
	}
	return &prerelocatedRecord{rec: relocated.rec, numbers: numbers, firstUse: relocated.firstUse, deps: relocated.deps}
}

// notePrerelocated tells a test the numbers each record relocated before the
// commit was given (testPrerelocated).
func (c *Cache) notePrerelocated(prep *valueMergePrep) {
	if c.testPrerelocated != nil {
		used := make(map[uint64]map[uint64]sharedResultID, len(prep.prerelocated))
		for ordinal, pre := range prep.prerelocated {
			used[ordinal] = pre.numbers
		}
		c.testPrerelocated(used)
	}
}

// relocateUnpreparedRow relocates an installed record that a merge leaves
// unprepared (valueMergePrep.unprepared): its identity, call and offers go
// to the final numbers, which number and relocate give, as
// relocateMergeRowsLocked relocates any record, and its payload stays as the
// Cloud sent it. The row keeps what preparing it at its first use takes
// (mergedFirstUse): the entry of each number its payload can have, that of one
// of its direct dependencies, which are the row's dependencies too, and its
// complete parts as the bundle carried them, and the merge's origin as the
// preparation has it, which the commit gives a record relocated before it.
// It reads only the preparation, the record and the numbers, so it runs
// before the commit's lock (prerelocateMergeRows) as under it.
func relocateUnpreparedRow(prep *valueMergePrep, row *mergeRow, source PersistedRecord, number func(uint64) (sharedResultID, error), relocate PersistedRefVisitor) error {
	rec := source
	rec.ResultID = uint64(row.res.id)
	rec.Envelope.ResultID = rec.ResultID
	rec.Call = source.Call.clone()
	if err := visitResultCallReferences(rec.Call, relocate); err != nil {
		return err
	}
	offers, err := clonePartOffers(source.Envelope.PendingOffers)
	if err != nil {
		return err
	}
	for i := range offers {
		if err := visitPersistedPartOffer(&offers[i], nil, relocate); err != nil {
			return err
		}
	}
	compactOfferOwners(offers)
	rec.Envelope.PendingOffers = offers
	use := &mergedFirstUse{numbers: make(map[uint64]sharedResultID, len(row.value.Deps)), complete: sharedPartKeys(prep.completeParts[row.ordinal]), origin: prep.origin}
	seen := map[sharedResultID]bool{}
	for i, dep := range row.value.Deps {
		n, err := number(uint64(dep))
		if err != nil {
			return err
		}
		if named := row.value.DepNumbers[i]; named != 0 {
			use.numbers[named] = n
		}
		if !seen[n] {
			seen[n] = true
			row.deps = append(row.deps, n)
			use.deps = append(use.deps, uint64(n))
		}
	}
	row.rec = rec
	row.offers = rec.Envelope.PendingOffers
	row.firstUse = use
	return nil
}

// errMergeRowOutsideClosure stops a relocation before the lock at a
// reference outside the rows the merge decides.
var errMergeRowOutsideClosure = errors.New("merge values: reference outside the merged closure")

// relocateMergeRowsLocked relocates each decided record from its provisional
// numbers to the final ones; each row's incoming offers are relocated too. A
// new entry keeps its provisional number, so a record whose own number and
// references all keep their provisional numbers is already at its final ones
// and is installed as it is. An installed record whose own number or any
// reference changes is walked; references can move to existing entries or
// when records of one recipe coalesce. A row that keeps its value relocates
// only its offers. Requires egraphMu.
func (c *Cache) relocateMergeRowsLocked(commit *valueMergeCommit) error {
	prep := commit.prep
	number := func(ordinal uint64) (sharedResultID, error) {
		res := commit.entryOf(ordinal)
		if res == nil {
			return 0, fmt.Errorf("merge values: reference to ordinal %d outside the merged closure", ordinal)
		}
		return res.id, nil
	}
	final := func(provisional uint64) (sharedResultID, error) {
		return number(provisional - prep.firstID + 1)
	}
	relocate := func(ref *PersistedRef) error {
		if ref.RecipeID != nil || ref.ResultID == 0 {
			return nil
		}
		n, err := final(ref.ResultID)
		ref.ResultID = uint64(n)
		return err
	}
	for _, row := range commit.rows {
		source := prep.records[row.ordinal]
		if !row.action.installs() {
			offers, err := clonePartOffers(source.Envelope.PendingOffers)
			if err != nil {
				return err
			}
			for i := range offers {
				if err := visitPersistedPartOffer(&offers[i], nil, relocate); err != nil {
					return err
				}
			}
			compactOfferOwners(offers)
			row.offers = offers
			continue
		}
		if prep.unprepared[row.ordinal] {
			if err := c.relocateUnpreparedRowLocked(prep, row, source, final, number, relocate); err != nil {
				return err
			}
			continue
		}
		moved := false
		for _, provisional := range prep.refs[row.ordinal] {
			n, err := final(provisional)
			if err != nil {
				return err
			}
			moved = moved || uint64(n) != provisional
		}
		rec := source
		if pre := prep.prerelocated[row.ordinal]; pre != nil && pre.from != nil {
			delete(prep.prerelocated, row.ordinal)
			var err error
			if rec, err = c.relocatePreparedRecordLocked(row.ordinal, pre, final); err != nil {
				return err
			}
		} else if moved {
			if pre, ok := prep.prerelocated[row.ordinal]; ok && pre.holds(final) {
				// Relocated before the lock with the numbers the commit
				// decides: the same record relocation here would give.
				rec = pre.rec
				delete(prep.prerelocated, row.ordinal)
			} else {
				if c.testRelocatedUnderLock != nil {
					c.testRelocatedUnderLock(row.ordinal)
				}
				var err error
				if rec, err = VisitEncodedReferences(source, relocate); err != nil {
					return err
				}
			}
		} else {
			// The record is shared with the preparation: copy what the
			// commit changes.
			rec.Call = source.Call.clone()
			offers, err := clonePartOffers(source.Envelope.PendingOffers)
			if err != nil {
				return err
			}
			rec.Envelope.PendingOffers = offers
		}
		compactOfferOwners(rec.Envelope.PendingOffers)
		seen := map[sharedResultID]bool{}
		for _, dep := range row.value.Deps {
			n, err := number(uint64(dep))
			if err != nil {
				return err
			}
			if !seen[n] {
				seen[n] = true
				row.deps = append(row.deps, n)
			}
		}
		// The preparation validated the record at its ordinals
		// (validateTransferRecord). Relocation maps each ordinal to one
		// nonzero number and applies that map to references and
		// dependencies alike, and it lists each dependency once as it maps
		// them (seen, above), though two records of one recipe map to one
		// entry. So every child or call reference is still a direct
		// dependency, none is zero and none is listed twice: the payload's
		// checks aren't repeated here. The offers, every row's, are checked
		// at the final numbers with the graph (checkMergeGraphLocked).
		row.rec = rec
		row.offers = rec.Envelope.PendingOffers
	}
	return nil
}

// relocateUnpreparedRowLocked relocates, for the commit, an installed record
// left unprepared: it takes the record relocated before the lock when every
// number that relocation gave still holds (prerelocateUnpreparedRow), with
// the merge's origin, and relocates it here otherwise. Requires egraphMu.
func (c *Cache) relocateUnpreparedRowLocked(prep *valueMergePrep, row *mergeRow, source PersistedRecord, final, number func(uint64) (sharedResultID, error), relocate PersistedRefVisitor) error {
	pre := prep.prerelocated[row.ordinal]
	delete(prep.prerelocated, row.ordinal)
	if pre != nil && pre.holds(final) {
		row.rec, row.offers, row.firstUse, row.deps = pre.rec, pre.rec.Envelope.PendingOffers, pre.firstUse, pre.deps
		row.firstUse.origin = prep.origin
		return nil
	}
	if c.testRelocatedUnderLock != nil {
		c.testRelocatedUnderLock(row.ordinal)
	}
	return relocateUnpreparedRow(prep, row, source, number, relocate)
}

// relocatePreparedRecordLocked returns a record relocated as it was prepared
// (earlyNumbers) at the commit's numbers, final: as it is when those are the
// numbers it was given, and otherwise relocated from those, each of which
// names one provisional number (prerelocatedRecord.from). Requires egraphMu.
func (c *Cache) relocatePreparedRecordLocked(ordinal uint64, pre *prerelocatedRecord, final func(uint64) (sharedResultID, error)) (PersistedRecord, error) {
	if pre.holds(final) {
		return pre.rec, nil
	}
	if c.testRelocatedUnderLock != nil {
		c.testRelocatedUnderLock(ordinal)
	}
	rec, _, err := pre.relocateFrom(ordinal, final)
	return rec, err
}

// relocateFrom returns a record relocated as it was prepared, of ordinal, at
// the number final gives the provisional number each of its numbers names
// (from), with those numbers by provisional number.
func (p *prerelocatedRecord) relocateFrom(ordinal uint64, final func(uint64) (sharedResultID, error)) (PersistedRecord, map[uint64]sharedResultID, error) {
	numbers := map[uint64]sharedResultID{}
	rec, err := VisitEncodedReferences(p.rec, func(ref *PersistedRef) error {
		if ref.RecipeID != nil || ref.ResultID == 0 {
			return nil
		}
		provisional, ok := p.from[ref.ResultID]
		if !ok {
			return fmt.Errorf("merge values: row %d's reference %d names no row", ordinal, ref.ResultID)
		}
		n, err := final(provisional)
		numbers[provisional] = n
		ref.ResultID = uint64(n)
		return err
	})
	return rec, numbers, err
}

// newPreparedRelocation is a record relocated as it was prepared at numbers,
// by provisional number, with their inverse (prerelocatedRecord.from), or
// nil when two provisional numbers have one number.
func newPreparedRelocation(rec PersistedRecord, numbers map[uint64]sharedResultID) *prerelocatedRecord {
	from := make(map[uint64]uint64, len(numbers))
	for provisional, n := range numbers {
		if _, ok := from[uint64(n)]; ok {
			return nil
		}
		from[uint64(n)] = provisional
	}
	return &prerelocatedRecord{rec: rec, numbers: numbers, from: from}
}

// compactOfferOwners lists each offer owner's dependencies once, sorted. Two
// records of one recipe land on one entry, so an owner that lists both names
// that entry once, as offerPart lists the owners of the offers it receives.
func compactOfferOwners(offers []PersistedPartOffer) {
	for i := range offers {
		owner := &offers[i].Owner
		slices.Sort(owner.DependencyIDs)
		owner.DependencyIDs = slices.Compact(owner.DependencyIDs)
	}
}

// checkMergeGraphLocked checks, before anything changes, the ownership graph
// the merge would leave: every offer's owner names entries the merge leaves,
// and no cycle closes through an entry that takes a record or an offer. The
// graph is each entry's dependencies, the installed record's new ones for an
// entry that takes one, and the owners of each entry's offers as the commit
// leaves them (selectMergedOffersLocked): an offer admission discards, or one
// an admitted offer replaces, adds no edge. Nor does what a row keeps
// (cache_row_holds.go), which gives way to an offer (giveWayLocked). Each bundle's own graph is
// acyclic, but a kept entry's edges and a new record's can close a cycle when
// two caches' values of the same recipes depend on each other differently
// through explicit dependencies. A bundle that would close one is refused,
// like any failed check. Requires egraphMu.
func (c *Cache) checkMergeGraphLocked(ctx context.Context, commit *valueMergeCommit) error {
	installed := commit.installed
	// An entry's children are its dependencies, the installed record's for
	// an entry that takes one, and the owners of its offers as the commit
	// leaves them: an entry that takes a record starts with none, and one a
	// row admits offers to has selectMergedOffersLocked's final set.
	children := func(res *sharedResult) []*sharedResult {
		var out []*sharedResult
		if row := installed[res]; row != nil {
			for _, dep := range row.deps {
				out = append(out, c.mergeEntryLocked(commit, dep))
			}
		} else {
			for _, id := range res.deps {
				out = append(out, c.resultsByID[id])
			}
		}
		if offers, ok := commit.finalOffers[res]; ok {
			for _, offer := range offers {
				for _, dep := range offer.held.Owner.DependencyIDs {
					out = append(out, c.mergeEntryLocked(commit, sharedResultID(dep)))
				}
			}
		} else if installed[res] == nil {
			for _, offer := range res.partOffersLocked() {
				out = append(out, slices.Collect(offerOwnershipChildrenLocked(offer.owner))...)
			}
		}
		return out
	}
	// Every changed entry is checked for an owner that names a missing
	// entry, and the graph is searched for a cycle from the changed entries
	// only: the cache's graph and the bundle's were each acyclic, so a new
	// cycle runs through one of them.
	var changed []*sharedResult
	for _, row := range commit.rows {
		for _, offer := range row.offers {
			if _, err := partAddressKey(offer.Address); err != nil {
				return err
			}
			if err := validateOfferReferences(offer); err != nil {
				return fmt.Errorf("merge values: row %d: %w", row.ordinal, err)
			}
			for _, dep := range offer.Owner.DependencyIDs {
				if c.mergeEntryLocked(commit, sharedResultID(dep)) == nil {
					return fmt.Errorf("merge values: row %d: offer owner names missing entry %d", row.ordinal, dep)
				}
			}
		}
		if len(row.admitted) > 0 || installed[row.res] == row {
			changed = append(changed, row.res)
		}
	}
	judge := mergeGraphJudge.Load()
	if judge == nil {
		_, err := c.searchMergeGraphLocked(changed, children, true)
		return err
	}
	start := time.Now()
	narrow, err := c.searchMergeGraphLocked(changed, children, true)
	narrowTime := time.Since(start)
	start = time.Now()
	whole, wholeErr := c.searchMergeGraphLocked(changed, children, false)
	(*judge)(ctx, MergeGraphJudgement{
		From:   commit.from,
		Narrow: err, Whole: wholeErr,
		NarrowVisits: narrow.visits, NarrowReach: narrow.reach, WholeVisits: whole.visits,
		NarrowTime: narrowTime, WholeTime: time.Since(start),
	})
	return err
}

// mergeGraphSearch is what one search of a merge's graph visited: the
// entries it followed, and the stored ancestors it walked up to first.
type mergeGraphSearch struct {
	visits, reach int
}

// searchMergeGraphLocked searches depth-first for a cycle from the changed
// entries, over the graph children gives. Narrowed, it follows a child only
// if the merge changes it, or it already existed and the stored graph has a
// path from it to an existing changed entry (mergeReachLocked); whole, it
// follows every child, as the check did before it was narrowed, and judges
// the narrowed one in tests and judging builds (JudgeMergeGraphs).
//
// The two refuse the same merges while the stored graph is acyclic, as every
// merge's check keeps it. An unchanged entry's children are its stored
// ones, so every edge the merge adds starts at a changed entry and every
// cycle runs through one. From one changed entry to the next, a cycle runs
// only through unchanged entries, by stored edges, so the last of them
// points at an existing changed entry and each is a stored ancestor of it.
// Every entry of a cycle is changed or such an ancestor, and the narrowed
// search, from the changed entries over just those, finds it. An entry the
// merge creates has nothing stored pointing at it: when every changed entry
// is new, the search visits only them. Requires egraphMu.
func (c *Cache) searchMergeGraphLocked(changed []*sharedResult, children func(*sharedResult) []*sharedResult, narrow bool) (mergeGraphSearch, error) {
	var (
		isChanged map[*sharedResult]bool
		reach     map[*sharedResult]bool
		search    mergeGraphSearch
	)
	if narrow {
		isChanged = make(map[*sharedResult]bool, len(changed))
		for _, res := range changed {
			isChanged[res] = true
		}
		reach = c.mergeReachLocked(changed)
		search.reach = len(reach)
	}
	const (
		visiting = 1
		done     = 2
	)
	state := map[*sharedResult]int{}
	var visit func(*sharedResult) *sharedResult
	visit = func(res *sharedResult) *sharedResult {
		switch state[res] {
		case visiting:
			return res
		case done:
			return nil
		}
		state[res] = visiting
		if narrow && c.testMergeGraphVisited != nil {
			c.testMergeGraphVisited(res.id)
		}
		for _, child := range children(res) {
			if child == nil || narrow && !isChanged[child] && !reach[child] {
				continue
			}
			if cycle := visit(child); cycle != nil {
				return cycle
			}
		}
		state[res] = done
		return nil
	}
	for _, res := range changed {
		if cycle := visit(res); cycle != nil {
			search.visits = len(state)
			return search, fmt.Errorf("merge values: the merge would close a dependency cycle through entry %d", cycle.id)
		}
	}
	search.visits = len(state)
	return search, nil
}

// mergeReachLocked returns the stored ancestors of the changed entries that
// already exist: every entry with a stored path to one, walked up through
// each entry's dependents (depParents) and through the entries whose offers
// it owns (entryOffers.parents, to the entry holding the owner's offer). An entry
// the merge creates isn't registered yet, and nothing stored points at it.
// Requires egraphMu.
func (c *Cache) mergeReachLocked(changed []*sharedResult) map[*sharedResult]bool {
	reach := map[*sharedResult]bool{}
	var queue []*sharedResult
	for _, res := range changed {
		if res.id != 0 && c.resultsByID[res.id] == res {
			queue = append(queue, res)
		}
	}
	add := func(res *sharedResult) {
		if res != nil && !reach[res] {
			reach[res] = true
			queue = append(queue, res)
		}
	}
	for len(queue) > 0 {
		res := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		if res.depParents != nil {
			for _, id := range res.depParents {
				add(c.resultsByID[id])
			}
		}
		if res.offers != nil {
			for id := range res.offers.parents {
				add(c.offerHolderLocked(c.offerOwners[id]))
			}
		}
	}
	return reach
}

// offerHolderLocked returns the entry whose offer owner holds, or nil for an
// owner that holds none: one prepared and not attached, or released.
// Requires egraphMu.
func (c *Cache) offerHolderLocked(owner *offerOwner) *sharedResult {
	if owner == nil || owner.slots == 0 {
		return nil
	}
	holder := c.resultsByID[owner.origin]
	if holder == nil {
		return nil
	}
	key, err := partAddressKey(owner.address)
	if err != nil {
		return nil
	}
	if offer := holder.partOfferLocked(key); offer == nil || offer.owner != owner {
		return nil
	}
	return holder
}

// MergeGraphJudgement is one merge's cycle check decided both ways: by the
// narrowed search that decides it, and by the whole search it replaced, with
// what each visited and how long it took. NarrowReach is how many stored
// ancestors the narrowed search walked up to first.
type MergeGraphJudgement struct {
	From                                   CacheID
	Narrow, Whole                          error
	NarrowVisits, NarrowReach, WholeVisits int
	NarrowTime, WholeTime                  time.Duration
}

// Disagrees reports that the two searches decided the merge differently.
func (j MergeGraphJudgement) Disagrees() bool {
	return (j.Narrow == nil) != (j.Whole == nil)
}

var mergeGraphJudge atomic.Pointer[func(context.Context, MergeGraphJudgement)]

// JudgeMergeGraphs has every merge's cycle check from now on also decided by
// the whole search the narrowed one replaced, and gives judge each merge's
// two decisions; nil stops it. Only tests and judging builds call it: the
// narrowed search alone decides a merge either way.
func JudgeMergeGraphs(judge func(context.Context, MergeGraphJudgement)) {
	if judge == nil {
		mergeGraphJudge.Store(nil)
		return
	}
	mergeGraphJudge.Store(&judge)
}

// installedInDependencyOrder returns the rows that install a record,
// dependencies before dependents over their final dependencies.
func (commit *valueMergeCommit) installedInDependencyOrder() []*mergeRow {
	var order []*mergeRow
	visited := map[*mergeRow]bool{}
	var visit func(*mergeRow)
	visit = func(row *mergeRow) {
		if visited[row] {
			return
		}
		visited[row] = true
		for _, dep := range row.deps {
			if depRow := commit.installed[commit.byNumber[dep]]; depRow != nil {
				visit(depRow)
			}
		}
		order = append(order, row)
	}
	for _, row := range commit.rows {
		if commit.installed[row.res] == row {
			visit(row)
		}
	}
	return order
}

// mergeEntryLocked returns the entry a merge leaves under number: one it
// creates, or one the cache has. Requires egraphMu.
func (c *Cache) mergeEntryLocked(commit *valueMergeCommit, number sharedResultID) *sharedResult {
	if res := commit.byNumber[number]; res != nil {
		return res
	}
	return c.resultsByID[number]
}

// commitValueMergeLocked changes the cache as the merge decided, and reads
// the reply. Nothing it does can fail short of an invariant violation: an entry
// that meets one is taken back as a failed replacement is. It returns the
// work that runs after the lock is released. Requires egraphMu for writing.
func (c *Cache) commitValueMergeLocked(ctx context.Context, commit *valueMergeCommit) (MergeReply, []mergeReplyParts, func(context.Context) error) {
	c.initEgraphLocked()
	if c.offerOwners == nil {
		c.offerOwners = map[offerOwnerID]*offerOwner{}
	}
	var (
		queue    collectionQueue
		errs     error
		replaced []mergeReplacement
		created  collectionQueue
	)
	// The merge's origin commits now, before any entry names it.
	origin := commit.prep.origin
	origin.committedAt = time.Now().UnixNano()

	// The values.
	for _, row := range commit.rows {
		switch row.action {
		case mergeKeep:
			continue
		case mergeRetire:
			c.retireResultLocked(row.target)
			fallthrough
		case mergeCreate:
			c.installMergedRecordLocked(row.res, row, origin)
			c.putResultLocked(row.res)
			row.res.onRelease = c.resultSnapshotLeaseCleanup(row.res)
			c.landRunLocked(commit.prep, row)
			created = append(created, row.res)
		case mergeReplace:
			fresh := &sharedResult{}
			c.installMergedRecordLocked(fresh, row, origin)
			old, more, err := c.replaceResultValueInPlaceLocked(ctx, row.res, fresh, row.value.ExpiresAtUnix)
			queue = append(queue, more...)
			errs = errors.Join(errs, err)
			row.res.expiresAtUnix = row.value.ExpiresAtUnix
			c.landRunLocked(commit.prep, row)
			// The old value's release runs after the lock; until it has,
			// readers wait on the entry's attachment.
			// A merge has no span of its own to target.
			row.res.openAttachment(newAttachHolder(wcprof.CurrentOpID(ctx), nil))
			replaced = append(replaced, mergeReplacement{res: row.res, old: old})
		}
	}
	for _, row := range commit.rowsByEntry() {
		if row.action.installs() {
			c.indexLandedLocked(row)
		}
	}
	commit.steps.done("values")
	for _, row := range commit.rows {
		if !row.action.installs() {
			continue
		}
		res := row.res
		res.deps = slices.Grow(res.deps, len(row.deps))
		for _, depID := range row.deps {
			dep := c.resultsByID[depID]
			if dep == nil {
				errs = errors.Join(errs, fmt.Errorf("merge values: missing dependency %d of %d", depID, res.id))
				continue
			}
			res.deps.add(depID)
			c.rememberDependencyEdgeLocked(res, dep)
			c.incrementIncomingOwnershipLocked(ctx, dep)
		}
		res.dependencyOwnershipRevision++
		if err := c.bindMergedFrameLocked(res, row.action == mergeReplace); err != nil {
			errs = errors.Join(errs, err)
		}
	}
	commit.steps.done("dependencies")
	// Requirements are recomputed one level deep, so dependencies first: in
	// the final graph's order, which a recipe's best record can change from
	// the bundle's. checkMergeGraphLocked refused any cycle.
	for _, row := range commit.installedInDependencyOrder() {
		if _, err := c.recomputeRequiredSessionResourcesLocked(row.res); err != nil {
			errs = errors.Join(errs, err)
		}
	}
	commit.steps.done("requirements")

	// Identity, and the sender's holdings.
	c.applyMergedIdentitiesLocked(ctx, commit)
	c.recordMergedAnswersLocked(commit)
	commit.steps.done("identities")

	// Retention, but for a root the caller left unretained (Unretained).
	for i, root := range commit.prep.bundle.Roots {
		if commit.roots[i].Expired || commit.prep.unretained[root.Ordinal] {
			continue
		}
		c.upsertPersistedEdgeLocked(ctx, commit.entryOf(uint64(root.Ordinal)), root.ExpiresAtUnix, false)
	}
	commit.steps.done("retention")

	// Parts: the incoming offers are admitted by what each target kept.
	released, err := c.applyMergedOffersLocked(ctx, commit)
	queue = append(queue, released...)
	errs = errors.Join(errs, err)
	for _, r := range replaced {
		more, err := c.releaseReplacedDependenciesLocked(ctx, r.old, nil)
		queue = append(queue, more...)
		errs = errors.Join(errs, err)
	}
	if errs != nil {
		// Only an invariant violation gets here.
		for _, row := range commit.rows {
			if row.action.installs() {
				queue = c.failMergedEntryLocked(ctx, row.res, queue)
			}
		}
	}
	for _, row := range commit.rows {
		if len(commit.newOffers[row.res]) > 0 {
			c.completeLandedRunLocked(ctx, row.res)
		}
		// The row may have installed a run whose files aren't offered, a
		// dependency on one, or the image's holding.
		c.noteAwaitingLocked(row.res)
	}
	commit.steps.done("parts")
	var held []*sharedResult
	if commit.hold && errs == nil {
		held = c.holdMergedEntriesLocked(ctx, commit)
	}
	commit.steps.done("hold")
	// An entry the merge created that nothing owns, such as a dependency
	// only a kept record's bundle needed, is collected now; the reply leaves
	// it out. Roots are retained, and an installed record owns its
	// dependencies.
	releases, collectErr := c.collectUnownedResultsLocked(context.WithoutCancel(ctx), created)
	errs = errors.Join(errs, collectErr)
	more, collectErr := c.collectUnownedResultsLocked(context.WithoutCancel(ctx), queue)
	releases = append(releases, more...)
	errs = errors.Join(errs, collectErr)
	commit.steps.done("collect")

	reply, parts := c.mergeReplyLocked(commit)
	if commit.hold {
		reply.Release = c.releaseHeld(held)
	}
	commit.steps.done("reply")
	finish := func(ctx context.Context) error {
		cleanupCtx := context.WithoutCancel(ctx)
		err := errors.Join(errs, runOnReleaseFuncs(cleanupCtx, releases))
		for _, r := range replaced {
			err = errors.Join(err, c.finishMergedReplacement(cleanupCtx, r))
		}
		return err
	}
	return reply, parts, finish
}

// holdMergedEntriesLocked holds every entry that commit lands on, once each, and
// returns them. A restore's commit does so before anything unowned is collected: a
// root it leaves unretained lives through the hold alone. Requires egraphMu for
// writing.
func (c *Cache) holdMergedEntriesLocked(ctx context.Context, commit *valueMergeCommit) []*sharedResult {
	var held []*sharedResult
	seen := map[*sharedResult]bool{}
	hold := func(res *sharedResult) {
		if res == nil || seen[res] {
			return
		}
		seen[res] = true
		c.incrementIncomingOwnershipLocked(ctx, res)
		held = append(held, res)
	}
	for _, row := range commit.rows {
		hold(row.res)
	}
	for _, res := range commit.heldAt {
		hold(res)
	}
	return held
}

// teachMergedRowLocked gives the entry of row, a record of commit, the
// identity of its record, and the value and term of the run a record it
// installs brings. Requires egraphMu for writing.
func (c *Cache) teachMergedRowLocked(ctx context.Context, row *mergeRow) {
	frame := row.plan.frame
	if row.action.installs() {
		frame = row.res.loadResultCall()
	}
	taught := graphCall(row.key, frame.ExtraDigests, row.plan.self, row.inputs, row.plan.provenance, callCanDifferLocked(frame, row.res, nil))
	if row.action.installs() {
		taught.Own, taught.Value = true, row.v
	}
	c.teachGraphLocked(ctx, row.res, taught)
	// A record that names no run is of a step that hasn't run, whatever it
	// says was written.
	if row.value.Wrote != "" && row.value.Run != nil && row.plan.frame.canDiffer() {
		c.teachGraphLocked(ctx, row.res, graphCall("", nil, protocol.WroteSelf(row.plan.self, row.value.Wrote), row.inputs, row.plan.provenance, false))
	}
}

// rowsByEntry are the commit's rows in the order of their entries' numbers, once
// each has its entry. The records' calls are answered in that order: where two
// answer one call, the lowest numbered is first, and is the call's current entry.
func (commit *valueMergeCommit) rowsByEntry() []*mergeRow {
	rows := commit.rows
	if byEntry := func(a, b *mergeRow) int { return cmp.Compare(a.res.id, b.res.id) }; !slices.IsSortedFunc(rows, byEntry) {
		rows = slices.Clone(rows)
		slices.SortStableFunc(rows, byEntry)
	}
	return rows
}

// applyMergedIdentitiesLocked gives every row's entry the record's identity,
// and notes the sender's copy, as its Cloud or image holding. A held row teaches
// its entry nothing but the sender's copy. Requires egraphMu for writing.
func (c *Cache) applyMergedIdentitiesLocked(ctx context.Context, commit *valueMergeCommit) {
	// A held row that merge only keeps teaches its entry nothing but the
	// sender's holding, and what the calls that returned it read. Held rows of
	// one value land on one entry, whose one holding takes the number of the
	// row noted last, so the rows go in the order of the bundle's closure, as
	// the rows that merge decides do below. Where both land on one entry,
	// noteKeptHeldAfterRecordsLocked restores that order between them.
	if commit.kept > 0 {
		for _, id := range commit.prep.order {
			if res := commit.keptHeldEntry(id); res != nil {
				value := commit.prep.index[id]
				c.takeReturnedReadsLocked(ctx, res, commit.prep.returned[id], value.ExpiresAtUnix, commit.now)
				res.noteSenderCopyLocked(commit.from, value.Number, value.ExpiresAtUnix)
				c.noteSavedEntryLocked(res.id)
			}
		}
	}
	rows := commit.rowsByEntry()
	for _, row := range rows {
		// What the calls that returned the entry read is indexed for every
		// row, held and unchanged ones too, as the calls are taught for every
		// row: these records change while the entry's record doesn't.
		c.takeReturnedReadsLocked(ctx, row.res, commit.prep.returned[row.ordinal], row.value.ExpiresAtUnix, commit.now)
		if commit.prep.held[row.ordinal] {
			// A held row teaches its entry nothing else: it is the entry's own
			// value.
			row.res.noteSenderCopyLocked(commit.from, row.value.Number, row.value.ExpiresAtUnix)
			c.noteSavedEntryLocked(row.res.id)
			continue
		}
		if c.unchangedCloudRowLocked(commit, row) {
			// The record and its expiry are those the entry merged, and
			// nothing changed the entry since: its identity and the Cloud's
			// copy are what the record would teach it. Its calls are taught
			// below all the same: two sets' files carry the calls of their
			// own checks' runs, so the same record can come with others.
			row.unchanged = true
			continue
		}
		c.teachMergedRowLocked(ctx, row)
		// The entry's reads come before the note of the merge: they move
		// the entry's transfer revision, which the note keeps.
		if !row.expired && !row.keptExpired {
			for _, read := range commit.prep.reads[row.ordinal] {
				c.indexMergedReadLocked(ctx, row.res, read, true)
			}
		}
		// The sender's entry stores the record: the Cloud's, with the
		// record's expiry, or the engine image's.
		row.res.noteSenderCopyLocked(commit.from, row.value.Number, row.value.ExpiresAtUnix)
		// An expired record can be of an older run than a value that hasn't
		// expired, so it says nothing of the value's operation. Nor does a
		// record say anything of a value that this engine computed.
		if row.value.Completed && !row.action.installs() && !row.expired && row.res.imported {
			row.res.completeElsewhere()
		}
		c.noteSavedEntryLocked(row.res.id)
		c.noteCloudMergeLocked(commit, row)
	}
	c.noteKeptHeldAfterRecordsLocked(commit)
	// Unrun entries take the runs the records bring, and the records that
	// haven't run take the runs their calls' entries hold.
	for _, row := range rows {
		if row.canDiffer && row.action.installs() {
			c.joinRunsOfLocked(ctx, row.res)
		}
	}
	// Whether each list of the inputs' digests is one class yet, by place. Each
	// class stays until the calls that take it are told of.
	joined := make([]bool, len(commit.prep.bundle.InputDigests))
	var pins []egraph.PinID
	defer func() { c.unpinLocked(pins...) }()
	for _, merged := range commit.prep.calls {
		res, value, ok := c.mergedCallValueLocked(commit, merged)
		if !ok {
			continue
		}
		// The row's expiry is the earliest of its calls', the Cloud's
		// value's own included. Once it has passed, the call has expired:
		// as a local engine runs such a call again rather than hit, the
		// engine isn't taught it, whatever value it holds.
		if expires := value.ExpiresAtUnix; expires != 0 && expires <= commit.now {
			continue
		}
		c.takeMergedExpiryLocked(res, value.ExpiresAtUnix)
		// The digests of each input are one class, as they are on the
		// Cloud, before the call's term is derived over its inputs'
		// classes: an entry here under any of them is the input.
		for _, place := range merged.inputs {
			if !joined[place-1] {
				joined[place-1] = true
				pins = append(pins, c.pinEqualDigestsLocked(ctx, commit.prep.bundle.InputDigests[place-1]))
			}
		}
		c.teachCallIdentityLocked(ctx, res, merged.id)
	}
}

// takeReturnedReadsLocked indexes on res reads, what the calls that returned it
// read, brought by a row that expires at expiresAtUnix. As for a call, a row
// past its expiry at now brings none. A record is a call's, and can come
// without its call, so it brings res the row's expiry as a call does
// (takeMergedExpiryLocked). Requires egraphMu for writing.
func (c *Cache) takeReturnedReadsLocked(ctx context.Context, res *sharedResult, reads []*decodedRead, expiresAtUnix, now int64) {
	if len(reads) == 0 || expiresAtUnix != 0 && expiresAtUnix <= now {
		return
	}
	if expiresAtUnix != 0 {
		c.takeMergedExpiryLocked(res, expiresAtUnix)
	}
	for _, read := range reads {
		c.indexMergedReadLocked(ctx, res, read, false)
	}
}

// takeMergedExpiryLocked gives res the expiry of a row that brings a call
// that returned its entry, or the record of one: as a local cache does when a
// call returns an existing entry, the entry takes the earliest expiry of its
// calls, though the entry was here before. Requires egraphMu for writing.
func (c *Cache) takeMergedExpiryLocked(res *sharedResult, expiresAtUnix int64) {
	res.expiresAtUnix = mergeSharedResultExpiryUnix(res.expiresAtUnix, expiresAtUnix)
	c.noteSavedEntryLocked(res.id)
}

// mergedCallValueLocked returns the entry merged's value lands on, the one the
// commit gives its row or keeps for its held row, and the value. It reports
// false when the value landed nowhere: the call goes untaught. Requires
// egraphMu.
func (c *Cache) mergedCallValueLocked(commit *valueMergeCommit, merged mergedCall) (*sharedResult, *TransferredValue, bool) {
	if row := commit.byOrdinal[merged.value]; row != nil {
		return row.res, row.value, row.res != nil
	}
	res := commit.keptHeldEntry(merged.value)
	return res, commit.prep.index[merged.value], res != nil
}

// unchangedCloudRowLocked reports whether row, a record of the Cloud's kept on
// an entry the engine has, would teach the entry nothing again: the entry's
// Cloud holding is the row's Cloud entry, storing a record at the row's expiry,
// and the engine last merged it from the same start of the Cloud's store at the
// change stamp the row carries (cloudMergeNote), with the entry's own transfer
// revision unchanged since, so that neither side changed what the record
// teaches; and neither the row nor the value it lands on has expired. A
// pruned entry isn't kept, a replaced or re-run one has moved its revision,
// and a Cloud change has moved the stamp: each takes the commit's whole path.
// Requires egraphMu.
func (c *Cache) unchangedCloudRowLocked(commit *valueMergeCommit, row *mergeRow) bool {
	if c.testNoUnchangedRows || commit.from != cloudCacheID || row.action != mergeKeep || row.expired || row.keptExpired {
		return false
	}
	h := row.res.cloudHoldingLocked()
	if h == nil || h.merged == nil || h.number != row.value.Number || h.unstored || h.expiresAtUnix != row.value.ExpiresAtUnix {
		return false
	}
	note := h.merged
	return commit.prep.bundle.Store != "" && note.cache == commit.prep.bundle.Store && note.stamp == row.value.Stamp && note.revision == row.res.transferRevision
}

// noteCloudMergeLocked records what row merged of its Cloud entry onto the
// entry's Cloud holding (cloudMergeNote), once its identity and the Cloud's copy
// are taught. Requires egraphMu for writing.
func (c *Cache) noteCloudMergeLocked(commit *valueMergeCommit, row *mergeRow) {
	if commit.from != cloudCacheID {
		return
	}
	h := row.res.cloudHoldingLocked()
	if h == nil || h.number != row.value.Number {
		return
	}
	if commit.prep.bundle.Store == "" {
		// The bundle names no store: its stamps compare with none.
		h.merged = nil
		return
	}
	h.merged = &cloudMergeNote{cache: commit.prep.bundle.Store, stamp: row.value.Stamp, revision: row.res.transferRevision}
}

// A call that returns an existing entry, such as a module function returning
// a container its body built, makes no entry of its own: the cache that runs
// it teaches the entry the call's recipe digest and term
// (indexWaitResultInEgraphLocked). A record carries only its entry's own call,
// so another engine that gets the entry wouldn't know the call returned it.
//
// The remote cache learns the call from its span, keeps it on the entry, and
// sends it with the entry, naming the call's inputs by digests of their classes
// (TransferredCall). The receiving engine teaches the entry the call
// (teachCallIdentityLocked), as its own cache would have when the call
// completed. It knows the call's inputs by their digests alone: a call brings no
// record of an input.

// callIdentity is the identity a cache gives a call that returned an
// existing entry: the call's K, and its structural term's self
// digest and input digests, as indexWaitResultInEgraphLocked derives them
// from the call's frame when it completes.
type callIdentity struct {
	key    digest.Digest
	self   digest.Digest
	inputs []digest.Digest
	extras []call.ExtraDigest
}

// teachCallIdentityLocked teaches res a call that returned it, as
// indexWaitResultInEgraphLocked does when the call completes: the call's K
// finds res, and the call's term, over its inputs' classes, outputs res's class.
// The call's inputs are known by digest only. Nothing says whether the call can
// give another value each time it runs, whatever the step that made res does: a
// module function can return a directory that follows from the text the function
// made up. So it is taken as a call that can, and joins res with nothing that
// another run of it returned.
// Requires egraphMu for writing.
func (c *Cache) teachCallIdentityLocked(ctx context.Context, res *sharedResult, id callIdentity) {
	c.teachGraphLocked(ctx, res, graphCall(id.key, id.extras, id.self, id.inputs, nil, true))
}

// mergeReplacement is a replacement in place that a merge made, for the work
// after the lock: releasing the old value.
type mergeReplacement struct {
	res *sharedResult
	old replacedValue
}

// completeElsewhere notes that the operation of res's value has completed
// (completedElsewhere).
func (res *sharedResult) completeElsewhere() {
	res.payloadMu.Lock()
	defer res.payloadMu.Unlock()
	res.completedElsewhere = true
}

// installMergedRecordLocked gives res the row's relocated record as its
// value: stored and not decoded, from the merge of origin. res is a new entry,
// or the fresh value of a replacement. Requires egraphMu for writing.
func (c *Cache) installMergedRecordLocked(res *sharedResult, row *mergeRow, origin *mergeOrigin) {
	rec := row.rec
	// The entry keeps the run a record of a step that can differ names, which
	// its own records name in turn.
	res.run, res.runOfImage = nil, false
	if row.canDiffer && row.value.Run != nil {
		run := *row.value.Run
		res.run, res.runOfImage = &run, row.runOfImage
	}
	// The entry's V is what the merge landed it by (cache_merge_landing.go).
	if row.v == row.recipe {
		res.setValue("")
	} else {
		res.setValue(row.v)
	}
	// The record's own parts and offers decide its value's sources now.
	res.unavailableParts = nil
	res.merged = origin
	res.expiresAtUnix = row.value.ExpiresAtUnix
	// A capture reads these with the value (loadPayloadState).
	res.payloadMu.Lock()
	res.imported, res.completedElsewhere = true, row.value.Completed
	res.sessionResourceHandle = rec.Envelope.SessionResourceHandle
	res.boundSession = rec.Envelope.BoundSession
	res.payloadMu.Unlock()
	res.description = row.plan.description
	res.recordType = row.plan.recordType
	// The frame's recipe is the one the merge derived over the entries the
	// record's inputs landed on (recipeOf). The relocated frame is a copy
	// without it, and deriving it again reads each input's entry under
	// egraphMu.
	rec.Call.knowRecipeDigest(row.recipe)
	c.storeResultCallLocked(res, rec.Call)
	res.payloadMu.Lock()
	res.isObject = rec.Envelope.Kind == persistedResultKindObject
	res.hasValue = false
	res.self = nil
	// The record's offers are the entry's once the commit attaches those it
	// admits (applyMergedOffersLocked), which saves and captures read
	// (attachedOffersLocked): the envelope the entry keeps holds none.
	rec.Envelope.PendingOffers = nil
	res.persistedEnvelope = &rec.Envelope
	res.firstUse = row.firstUse
	res.payloadRevision++
	c.setResultPayloadBytesLocked(res, persistedEnvelopePayloadBytes(&rec.Envelope))
	if res.createdAtUnixNano == 0 {
		res.createdAtUnixNano = time.Now().UnixNano()
	}
	res.payloadMu.Unlock()
	res.transferRevision++
	if c.resultsByID[res.id] == res {
		c.noteSavedEntryLocked(res.id)
	}
}

// noteKeptHeldAfterRecordsLocked notes again the sender's copy of a held row
// merge only keeps that is, in the bundle's closure, the last row of an entry
// that records land on too: theirs are noted after all the kept rows'.
// Requires egraphMu for writing.
func (c *Cache) noteKeptHeldAfterRecordsLocked(commit *valueMergeCommit) {
	if commit.kept == 0 || len(commit.rows) == 0 {
		return
	}
	// The entries whose last row is still to be found: going through the
	// closure backwards meets it first.
	landed := make(map[*sharedResult]bool, len(commit.rows))
	for _, row := range commit.rows {
		landed[row.res] = true
	}
	for _, id := range slices.Backward(commit.prep.order) {
		if row := commit.byOrdinal[id]; row != nil {
			delete(landed, row.res)
		} else if res := commit.keptHeldEntry(id); res != nil && landed[res] {
			delete(landed, res)
			value := commit.prep.index[id]
			res.noteSenderCopyLocked(commit.from, value.Number, value.ExpiresAtUnix)
		}
	}
}

// selectMergedOffersLocked decides, before anything changes, which offers
// each entry is left with, by section 5.1 point 3, against the offers and
// complete parts each entry has as the commit leaves it: a record the entry
// now stores keeps its parts; an unexpired record gives its parts to
// whichever value the entry keeps; an expired record gives an expired kept
// value only the parts it lacks, and an unexpired kept value none. A new or
// replaced entry starts with no offer, and a kept one with its own. A part
// complete there takes no offer, and an offer that means the same as the one
// already there changes nothing. Selection takes the rows in commit order, so
// a later row's admitted offer supersedes an earlier one for the same part.
// applyMergedOffersLocked then attaches the final set, in two steps.
// Requires egraphMu.
func (c *Cache) selectMergedOffersLocked(commit *valueMergeCommit) error {
	held := map[*sharedResult]map[string]layeredOffer{}
	commit.finalOffers = held
	commit.newOffers = map[*sharedResult]map[string]bool{}
	heldOffers := func(res *sharedResult) map[string]layeredOffer {
		if offers := held[res]; offers != nil {
			return offers
		}
		offers := map[string]layeredOffer{}
		if commit.installed[res] == nil {
			for key, offer := range res.partOffersLocked() {
				offers[key] = offer.layeredOffer
			}
		}
		held[res] = offers
		return offers
	}
	for _, row := range commit.rows {
		row.admitted = nil
		if len(row.offers) == 0 || !row.action.installs() && row.expired && !row.keptExpired {
			continue
		}
		complete := map[string]bool{}
		for _, key := range c.mergedCompletePartKeysLocked(commit, row.res) {
			complete[key] = true
		}
		offers := heldOffers(row.res)
		for _, offer := range row.offers {
			key, err := partAddressKey(offer.Address)
			if err != nil {
				return err
			}
			if complete[key] {
				continue
			}
			layered, err := mergedOfferLocked(commit.prep, row.ordinal, key, offer)
			if err != nil {
				return err
			}
			if existing, ok := offers[key]; ok && (row.expired || existing.sameMeaning(layered)) {
				continue
			}
			offers[key] = layered
			row.admitted = append(row.admitted, layered)
			if commit.newOffers[row.res] == nil {
				commit.newOffers[row.res] = map[string]bool{}
			}
			commit.newOffers[row.res][key] = true
		}
	}
	return nil
}

// mergedOfferLocked returns offer, one a merge's row of ordinal offers at the
// part key, as the cache holds it: its chain's layers those the preparation
// took from the table for the row's output (valueMergePrep.chains), which
// relocating the offer leaves as they were. Requires egraphMu.
func mergedOfferLocked(prep *valueMergePrep, ordinal uint64, key string, offer PersistedPartOffer) (layeredOffer, error) {
	layers, ok := prep.chains[ordinal][key]
	if !ok {
		return layeredOffer{}, fmt.Errorf("merge values: row %d's offer of part %s has no chain prepared", ordinal, key)
	}
	if len(offer.Chain.Layers) > 0 {
		offer.Chain.Layers, offer.Chain.Packs = nil, nil
	}
	return layeredOffer{held: offer, layers: layers}, nil
}

// applyMergedOffersLocked applies the offers selectMergedOffersLocked chose,
// after the dependency edges are in place, in two steps. It retires every
// offer an entry holds that its final set replaces or drops, then attaches
// each final offer the entry doesn't already hold: one per part key, however
// many rows admitted one there. Removing an offer can't close a cycle, and
// while it attaches, every graph is part of the final one checkMergeGraphLocked
// accepted, so no attachment's own check can refuse it. What the retired
// offers' owners release is collected with the rest of the commit, at its
// end, after the final offers hold their owners. Requires egraphMu for
// writing.
func (c *Cache) applyMergedOffersLocked(ctx context.Context, commit *valueMergeCommit) (collectionQueue, error) {
	var (
		entries []*sharedResult
		queue   collectionQueue
		errs    error
	)
	seen := map[*sharedResult]bool{}
	for _, row := range commit.rows {
		if commit.from == cloudCacheID && row.res.imageSuppliesLocked() {
			// The image supplies the entry's parts: its Cloud offers are
			// left out. A record the image ships without a part takes them.
			continue
		}
		if !seen[row.res] && len(commit.newOffers[row.res]) > 0 {
			seen[row.res] = true
			entries = append(entries, row.res)
		}
	}
	for _, res := range entries {
		final, fresh := commit.finalOffers[res], commit.newOffers[res]
		var retired []PersistedPartAddress
		for key, offer := range res.partOffersLocked() {
			if _, kept := final[key]; !kept || fresh[key] {
				retired = append(retired, offer.held.Address)
			}
		}
		for _, address := range retired {
			more, err := c.retirePartOfferLocked(ctx, res, address)
			queue = append(queue, more...)
			errs = errors.Join(errs, err)
		}
	}
	for _, res := range entries {
		final := commit.finalOffers[res]
		keys := slices.Sorted(maps.Keys(commit.newOffers[res]))
		for _, key := range keys {
			offer := final[key]
			owner, err := c.newOfferOwnerLocked(ctx, offer.held.Owner)
			if err != nil {
				errs = errors.Join(errs, err)
				continue
			}
			offer.held.Owner = owner.record
			freed, err := c.attachPartOfferLocked(ctx, res, commit.from, offer.held.Address, &partOffer{layeredOffer: offer, owner: owner})
			queue = append(queue, freed...)
			if err != nil {
				more, releaseErr := c.releaseOfferOwnerLocked(ctx, owner)
				queue = append(queue, more...)
				errs = errors.Join(errs, err, releaseErr)
				continue
			}
		}
	}
	return queue, errs
}

// mergedCompletePartKeysLocked returns the complete parts of res as the merge
// leaves it. For an entry that takes a record, they are what the record
// proves, the part probe's LocalComplete over it, as the entry's own spans
// report them, read outside the lock (valueMergePrep.completeParts). For an
// entry that keeps its value, they are completePartKeysLocked's. Requires
// egraphMu.
func (c *Cache) mergedCompletePartKeysLocked(commit *valueMergeCommit, res *sharedResult) []string {
	row := commit.installed[res]
	if row == nil {
		return completePartKeysLocked(res)
	}
	return commit.prep.completeParts[row.ordinal]
}

// memoRecordPartKeys returns the part keys record proves complete: the part
// probe's LocalComplete over it, sorted, or none if the record doesn't describe
// its parts. copied are the keys of the parts that record's step doesn't make, and
// only copies (PartProbe.Copies).
func memoRecordPartKeys(record PersistedRecord, memos payloadMemos) (complete []string, copied map[string]bool) {
	probes, err := describeMemoPartRecord(record, memos)
	if err != nil {
		return nil, nil
	}
	for _, probe := range probes {
		if !probe.LocalComplete && !probe.Copies {
			continue
		}
		key, err := partAddressKey(probe.Descriptor.Address)
		if err != nil {
			continue
		}
		if probe.LocalComplete {
			complete = append(complete, key)
		}
		if probe.Copies {
			if copied == nil {
				copied = map[string]bool{}
			}
			copied[key] = true
		}
	}
	slices.Sort(complete)
	return slices.Compact(complete), copied
}

// completePartKeysLocked returns res's complete parts as far as they are known
// under the lock: those its value's last captured record reports, while that
// capture still describes the value, and those its part gate has settled.
func completePartKeysLocked(res *sharedResult) []string {
	keys, _ := completePartKeysCoverageLocked(res)
	return keys
}

// completePartKeysCoverageLocked is completePartKeysLocked, also reporting
// whether a current capture of the value's record was among its sources:
// without one, the keys are only the settled subset.
func completePartKeysCoverageLocked(res *sharedResult) ([]string, bool) {
	keys := res.settledPartKeys()
	res.payloadMu.RLock()
	carried, unprepared := res.firstUseCompletePartsLocked()
	res.payloadMu.RUnlock()
	if unprepared {
		// A record merged unprepared proves the parts its bundle carried,
		// as describing it once prepared finds them.
		keys = append(keys, carried...)
		slices.Sort(keys)
		return slices.Compact(keys), true
	}
	cached := res.completeParts.Load()
	current := cached != nil && cached.stamp.current(res)
	if current {
		keys = append(keys, cached.keys...)
	}
	slices.Sort(keys)
	return slices.Compact(keys), current
}

// failMergedEntryLocked takes back an entry whose merged value met an
// invariant violation. The entry leaves the recipe index and loses its
// retention edge, as a failed replacement does, and is collected once nothing
// owns it: an entry with no value would read as a cached nil result. Requires
// egraphMu for writing.
func (c *Cache) failMergedEntryLocked(ctx context.Context, res *sharedResult, queue collectionQueue) collectionQueue {
	c.unindexRecipesLocked(res)
	if _, retained := c.persistedEdgesByResult[res.id]; retained {
		deleteCounted(c.persistedEdgesByResult, res.id, &c.graphSlack.persistedEdgesByResult)
		c.noteSavedEntryLocked(res.id)
		queue, _ = c.decrementIncomingOwnershipLocked(ctx, res, queue)
	}
	return append(queue, res)
}

// finishMergedReplacement releases the value a merge replaced, resets the
// per-value state the stored record starts without, and then lets readers
// in. If the release fails, the entry is taken back as a failed replacement
// is.
func (c *Cache) finishMergedReplacement(ctx context.Context, r mergeReplacement) error {
	err := c.finishValueReplacement(ctx, r.res, r.old.release)
	if err != nil {
		c.lockGraphForCtx(ctx, workMerge)
		queue := c.failMergedEntryLocked(ctx, r.res, nil)
		releases, collectErr := c.collectUnownedResultsLocked(ctx, queue)
		c.egraphMu.Unlock()
		err = errors.Join(err, collectErr, runOnReleaseFuncs(ctx, releases))
	}
	// The attachment kept the row busy for a capture (BusyRows).
	if r.res.endAttachment(err) {
		c.busyEnded(r.res.id)
	}
	if err == nil {
		// The old value's state is gone and the new one is attached: the
		// entry can take the run its record brought, and give it.
		c.lockGraphForCtx(ctx, workMerge)
		c.completeLandedRunLocked(ctx, r.res)
		c.joinRunsOfLocked(ctx, r.res)

		c.egraphMu.Unlock()
	}
	return err
}

// bindMergedFrameLocked binds the references of the frame a merge installed
// on res to the entries they name. published says whether res was in the
// cache before the merge: an entry whose value the merge replaced in place.
// Such an entry's frame is already published, and a capture outside egraphMu, a
// prepared merge's warming, can be cloning it: the references are bound on a
// copy, which then replaces it. Requires egraphMu for writing.
func (c *Cache) bindMergedFrameLocked(res *sharedResult, published bool) error {
	frame := res.loadResultCall()
	if published && frame != nil {
		// Binding changes no recipe: the copy keeps the one the frame was
		// given (installMergedRecordLocked) before it is published, so that
		// no reader derives it again.
		bound := frame.clone()
		if recipe, derived, err := frame.derivedRecipeDigest(); derived && err == nil {
			bound.knowRecipeDigest(recipe)
		}
		frame = bound
	}
	err := walkTransferCalls(frame, func(*ResultCall) error { return nil }, func(ref *ResultCallRef) error {
		ref.shared = c.resultsByID[sharedResultID(ref.ResultID)]
		return nil
	})
	if published && frame != nil {
		c.storeResultCallLocked(res, frame)
	}
	return err
}

// mergeReplyLocked reads every target as the commit left it, with each
// value's part keys beside the reply, for finishMergeReply to finish it once
// egraphMu is let go. Requires egraphMu.
func (c *Cache) mergeReplyLocked(commit *valueMergeCommit) (MergeReply, []mergeReplyParts) {
	reply := MergeReply{Generation: c.identity.Generation, EngineTimeUnixNano: time.Now().UnixNano()}
	// The reply has a value for each row but one an entry's collection took,
	// so the values and their parts are made once, at the size they have.
	var parts []mergeReplyParts
	if rows := len(commit.rows) + commit.kept; rows > 0 {
		reply.Values = make([]MergedValue, 0, rows)
		parts = make([]mergeReplyParts, 0, rows)
	}
	others := map[uint64]bool{}
	add := func(row *TransferredValue, res *sharedResult, stored bool) {
		if c.resultsByID[res.id] != res {
			// The commit's collection removed an entry the merge created
			// that nothing owns: there is no target to report.
			return
		}
		value := MergedValue{Ordinal: row.Ordinal, Number: uint64(res.id), Replacements: res.replacements, Revision: RowRevision{Replacements: res.replacements, Transfer: res.transferRevision, Dependencies: res.dependencyOwnershipRevision}, ExpiresAtUnix: res.expiresAtUnix, Stored: stored}
		if len(res.deps) > 0 {
			value.Deps = make([]uint64, 0, len(res.deps))
			for _, dep := range res.deps {
				value.Deps = append(value.Deps, uint64(dep))
			}
		}
		// Where the commit had an entry take a run, the steps above it are named
		// again once renamed (nameAdopted).
		value.Name = c.nameLocked(res)
		value.Held = row.Held != nil
		if commit.otherValue(row, value.Name, others) {
			others[uint64(row.Ordinal)] = true
			value.setOtherLocked(res)
		}
		read := mergeReplyParts{complete: c.mergedCompletePartKeysLocked(commit, res)}
		for key := range res.partOffersLocked() {
			read.offered = append(read.offered, key)
		}
		parts = append(parts, read)
		reply.Values = append(reply.Values, value)
	}
	stored := func(row *mergeRow) bool {
		return row.value.Held == nil && row.action.installs()
	}
	if commit.kept == 0 {
		for _, row := range commit.rows {
			reply.Rows.count(row)
			add(row.value, row.res, stored(row))
		}
	} else {
		// The values are in the bundle's order, the rows that merge only
		// keeps among them.
		for _, id := range commit.prep.order {
			if row := commit.byOrdinal[id]; row != nil {
				reply.Rows.count(row)
				add(row.value, row.res, stored(row))
			} else if res := commit.keptHeldEntry(id); res != nil {
				reply.Rows.Held++
				add(commit.prep.index[id], res, false)
			}
		}
	}
	if len(reply.Values) == 0 {
		reply.Values = nil
	}
	if len(parts) == 0 {
		parts = nil
	}
	for _, root := range commit.roots {
		if !root.Expired {
			res := commit.entryOf(uint64(root.Ordinal))
			root.Number = uint64(res.id)
			if edge, ok := c.persistedEdgesByResult[res.id]; ok {
				root.Retained, root.RetentionExpiresAtUnix = true, edge.expiresAtUnix
			}
		}
		reply.Roots = append(reply.Roots, root)
	}
	return reply, parts
}

// otherValue reports whether the target of row, which name calls, may not hold
// the value of row's record (MergedValue.Other). others are the ordinals of
// the rows below it that are reported so.
func (commit *valueMergeCommit) otherValue(row *TransferredValue, name RowName, others map[uint64]bool) bool {
	switch {
	case row.Held != nil:
		return commit.prep.heldOther[uint64(row.Ordinal)]
	case name.Unbound || name.Mixed:
		return true
	}
	if merged := commit.byOrdinal[uint64(row.Ordinal)]; merged != nil && merged.canDiffer {
		return row.Run == nil || name.Value != merged.plan.runValue
	}
	return slices.ContainsFunc(row.Deps, func(dep TransferOrdinal) bool {
		return others[uint64(dep)] || commit.prep.heldOther[uint64(dep)]
	})
}

// setOtherLocked marks value, which res is the target of, as reported to hold
// another value than its record's may be. Requires egraphMu.
func (value *MergedValue) setOtherLocked(res *sharedResult) {
	value.Other, value.V = true, ""
	if !value.Name.Unbound {
		value.V = namedValueDigest(res)
	}
}

// mergeReplyParts are a reply value's part keys as its commit read them under
// egraphMu: the parts its entry has complete, and the parts it is offered.
type mergeReplyParts struct {
	complete, offered []string
}

// finishMergeReply finishes a reply its commit read under egraphMu
// (mergeReplyLocked), with no lock held: it sorts each value's dependencies,
// and gives it its parts from parts, read beside it: the complete ones, then
// the offered ones that aren't complete, sorted by key.
func (c *Cache) finishMergeReply(reply *MergeReply, parts []mergeReplyParts) {
	for i := range reply.Values {
		slices.Sort(reply.Values[i].Deps)
	}
	if parts == nil {
		return
	}
	if c.testMergeReplyPartsDecoding != nil {
		c.testMergeReplyPartsDecoding()
	}
	for i, read := range parts {
		value := &reply.Values[i]
		complete := make(map[string]bool, len(read.complete))
		for _, key := range read.complete {
			complete[key] = true
			value.Parts = appendPartAddress(value.Parts, key)
		}
		offered := slices.DeleteFunc(read.offered, func(key string) bool { return complete[key] })
		// A part's key is its address's encoding (partAddressKey).
		slices.Sort(offered)
		for _, key := range offered {
			value.OfferedParts = appendPartAddress(value.OfferedParts, key)
		}
	}
}

func appendPartAddress(addresses []PersistedPartAddress, key string) []PersistedPartAddress {
	var address PersistedPartAddress
	if err := json.Unmarshal([]byte(key), &address); err != nil {
		return addresses
	}
	return append(addresses, address)
}

// markUnprepared marks each record whose value carries its parts
// (TransferredValue.Parts) unprepared, with the complete parts it carries
// (valueMergePrep.unprepared).
func (prep *valueMergePrep) markUnprepared() {
	for i := range prep.bundle.Rows {
		row := &prep.bundle.Rows[i]
		if row.Parts == nil || row.Held != nil {
			continue
		}
		if prep.unprepared == nil {
			prep.unprepared = map[uint64]bool{}
		}
		prep.unprepared[uint64(row.Ordinal)] = true
		prep.completeParts[uint64(row.Ordinal)] = partAddressKeys(row.Parts.Complete)
		prep.landed[uint64(row.Ordinal)] = carriedLandedParts(row)
	}
}

// carriedDeclaredParts returns the parts each row of bundle declares, for the
// rows whose values carry their parts
// (TransferredValue.Parts): the bundle's outputs are checked against those,
// without mapping them from the payloads. A row whose carried part has no
// valid address is left out, and checked by mapping its payload, which
// refuses the address as a merge always has. Nil for a bundle whose values carry
// none.
func carriedDeclaredParts(bundle ValueBundle) map[uint64][]declaredPart {
	var declared map[uint64][]declaredPart
	for _, value := range bundle.Rows {
		if value.Parts == nil || value.Held != nil {
			continue
		}
		parts, ok := carriedDeclared(value.Parts.Declared)
		if !ok {
			continue
		}
		if declared == nil {
			declared = map[uint64][]declaredPart{}
		}
		declared[uint64(value.Ordinal)] = parts
	}
	return declared
}

// carriedDeclared returns the declared parts a value carries with their
// keys, and false if one has no valid address.
func carriedDeclared(carried []TransferredDeclaredPart) ([]declaredPart, bool) {
	parts := make([]declaredPart, 0, len(carried))
	for _, part := range carried {
		key, err := partAddressKey(part.Address)
		if err != nil {
			return nil, false
		}
		parts = append(parts, declaredPart{key: key, address: part.Address, state: part.State, kind: part.Kind})
	}
	return parts, true
}
