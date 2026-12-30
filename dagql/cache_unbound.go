package dagql

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"

	"github.com/opencontainers/go-digest"
	"go.opentelemetry.io/otel/attribute"

	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/dagger/dagger/engine/telemetryattrs"
	"github.com/dagger/dagger/engine/wcprof"
)

// An entry is unbound while nothing says which run its value is of: its step
// can differ and none of it has run, or it follows from such an entry. Its V
// names a run that only this engine knows of, which hasn't happened, so outside
// the engine it goes by O instead: its call hashed as K is, with each unbound
// input's O in place of its V. O is the call's recipe digest where nothing
// bound that can differ lies below.
//
// O is derived when it is asked for, for a row or a miss, by walking down
// through unbound inputs only: a bound one ends the walk with its V. What was
// derived is kept until an entry next runs or takes a run, which is what can
// bind an entry or change a V below it.

// openNames are the Os derived since the last change.
type openNames struct {
	// changes counts the changes that can bind an entry, or give one another V.
	changes atomic.Uint64

	// mu guards at and names. It is a leaf.
	mu sync.Mutex
	// at is the count of changes that names was derived at.
	at uint64
	// names holds, by entry, its O, or "" where it is bound.
	names map[sharedResultID]digest.Digest
}

// get returns what was derived of the entry id at the count at.
func (o *openNames) get(id sharedResultID, at uint64) (digest.Digest, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.at != at {
		return "", false
	}
	name, ok := o.names[id]
	return name, ok
}

// put keeps what was derived of the entry id at the count at, unless a change
// has come since.
func (o *openNames) put(id sharedResultID, at uint64, name digest.Digest) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.changes.Load() != at {
		return
	}
	if o.at != at || o.names == nil {
		o.at, o.names = at, map[sharedResultID]digest.Digest{}
	}
	o.names[id] = name
}

// openWalk is what one naming has derived, by entry: each entry's O, or ""
// where it is bound. It lasts the naming, so that an entry reached by several
// paths is derived once even while changes keep clearing what is kept. Shared
// open-name reads and writes are pinned to the generation at which the walk
// started, so a walk that kept a pre-change entry locally cannot publish a
// mixed result under a later generation.
type openWalk struct {
	at    uint64
	names map[sharedResultID]digest.Digest
}

func (c *Cache) newOpenWalk() *openWalk {
	return &openWalk{
		at:    c.open.changes.Load(),
		names: map[sharedResultID]digest.Digest{},
	}
}

// openName returns res's O where res is unbound, and "" where it is bound.
// walk is what the naming it is part of has derived, or nil at its start. It
// takes egraphMu, so the caller holds no lock of the cache.
func (c *Cache) openName(res *sharedResult, walk *openWalk) (digest.Digest, error) {
	if walk != nil {
		if name, ok := walk.names[res.id]; ok {
			return name, nil
		}
	}
	at := c.open.changes.Load()
	if walk != nil {
		at = walk.at
	}
	if name, ok := c.open.get(res.id, at); ok {
		if walk != nil {
			walk.names[res.id] = name
		}
		return name, nil
	}
	read := c.readGraphAs(workOther)
	curAt := c.open.changes.Load()
	if walk == nil {
		at = curAt
	}
	state, frame := res.runState, res.loadResultCall()
	// When this walk is still on the generation it started at, unboundLocked
	// can short-circuit bound subtrees in O(1). If open.changes advanced
	// mid-walk, fall back to the original eligibility check so a following
	// entry still derives over any pre-change O already saved in walk.names.
	var eligible bool
	if frame != nil {
		if walk != nil && walk.at != curAt {
			eligible = state == entryUnrun || (res.storedValue() != "" && res.followsLocked())
		} else {
			eligible = c.unboundLocked(res)
		}
	}
	read.Unlock()
	if !eligible {
		if walk != nil {
			walk.names[res.id] = ""
		}
		return "", nil
	}
	if walk == nil {
		walk = &openWalk{
			at:    at,
			names: map[sharedResultID]digest.Digest{},
		}
	}
	derivation := &keyDerivation{c: c, open: true, walk: walk}
	name, err := derivation.of(frame)
	if err != nil {
		return "", err
	}
	if state != entryUnrun && !derivation.unbound {
		name = ""
	}
	walk.names[res.id] = name
	c.open.put(res.id, walk.at, name)
	return name, nil
}

// openNameOfRef is openName of the entry ref names by ID.
func (c *Cache) openNameOfRef(ref *ResultCallRef, walk *openWalk) (digest.Digest, error) {
	res := c.resultOfRef(ref)
	if res == nil {
		return "", nil
	}
	return c.openName(res, walk)
}

// nameUnbound gives name, res's as nameLocked read it, res's O where it
// says res is unbound. An O that can't be derived is left out, since a row is
// best effort. It takes egraphMu, so the caller holds no lock of the cache.
func (c *Cache) nameUnbound(ctx context.Context, res *sharedResult, name *RowName) {
	if !name.Unbound {
		return
	}
	var named RowName
	err := c.whileRenamed(ctx, func() error {
		named = *name
		open, err := c.openName(res, nil)
		if err != nil {
			return err
		}
		read := c.readGraphAs(workOther)
		if open == "" {
			// Nothing it is derived from is unbound, or it has been bound since.
			named.Unbound, named.Value, named.Was, named.Run = false, res.storedValue(), res.wasName(), res.run
			read.Unlock()
			return nil
		}
		frame := res.loadResultCall()
		read.Unlock()
		recipe, err := frame.deriveRecipeDigest(c)
		if err != nil {
			return err
		}
		if open != recipe {
			named.UnboundCall = open
		}
		return nil
	})
	if err != nil {
		slog.WarnContext(ctx, "derive the name of an unbound cache entry", "entry", uint64(res.id), "error", err)
		return
	}
	*name = named
}

// whileRenamed runs derive, which derives names from the Vs entries hold with
// no lock of the cache held, until no step waited to be renamed when it
// started and no entry took another V while it ran (renameAboveAdopted): a
// step above an entry that took a run holds until then a V that only this
// engine derives. derive starts anew each time. No caller holds a lock of the
// cache.
func (c *Cache) whileRenamed(ctx context.Context, derive func() error) error {
	for {
		c.renameAboveAdopted(ctx)
		renames := c.renames.Load()
		if err := derive(); err != nil {
			return err
		}
		// Under the graph lock, which an adoption holds from giving an entry
		// another V to counting it and queueing the rename.
		read := c.readGraphAs(workOther)
		stable := !c.renamesPending.Load() && c.renames.Load() == renames
		read.Unlock()
		if stable {
			return nil
		}
	}
}

// unboundLocked reports whether res is unbound, going by its dependencies: it
// hasn't run, or it follows from its inputs and one of them is unbound. It
// derives nothing, so a merge can ask it of every entry it reports under its
// commit's hold. Results are memoized per generation of c.open.changes on
// sharedResult.unboundMemo. Requires egraphMu.
func (c *Cache) unboundLocked(res *sharedResult) bool {
	if res.runState == entryUnrun {
		return true
	}
	// Above an unbound entry, a step that follows stores a V (openName).
	if res.storedValue() == "" || !res.followsLocked() {
		return false
	}
	tag := (c.open.changes.Load() + 1) << 1
	if tag != 0 {
		if packed := res.unboundMemo.Load(); packed&^1 == tag {
			return packed&1 != 0
		}
	}
	// Fast path: if every direct dependency is already decided (fast base case
	// or memoized at tag), decide without allocating a visiting map.
	allDecided := true
	for _, id := range res.deps {
		dep := c.resultsByID[id]
		if dep == nil {
			continue
		}
		if dep.runState == entryUnrun {
			if tag != 0 {
				res.unboundMemo.Store(tag | 1)
			}
			return true
		}
		if dep.storedValue() == "" || !dep.followsLocked() {
			continue
		}
		if tag != 0 {
			if packed := dep.unboundMemo.Load(); packed&^1 == tag {
				if packed&1 != 0 {
					res.unboundMemo.Store(tag | 1)
					return true
				}
				continue
			}
		}
		allDecided = false
	}
	if allDecided {
		if tag != 0 {
			res.unboundMemo.Store(tag)
		}
		return false
	}
	visiting := map[sharedResultID]uint8{}
	unbound, _ := c.unboundWalkLocked(res, tag, visiting)
	return unbound
}

// unboundWalkLocked resolves res's unbound state recursively when the direct
// fast path missed, memoizing acyclic nodes on sharedResult.unboundMemo at tag.
// visiting states: 1 = active on stack, 2 = finished acyclic bound,
// 3 = finished unbound, 4 = finished cyclic (depends on an active ancestor).
func (c *Cache) unboundWalkLocked(res *sharedResult, tag uint64, visiting map[sharedResultID]uint8) (unbound, cyclic bool) {
	if res.runState == entryUnrun {
		return true, false
	}
	if res.storedValue() == "" || !res.followsLocked() {
		return false, false
	}
	if tag != 0 {
		if packed := res.unboundMemo.Load(); packed&^1 == tag {
			return packed&1 != 0, false
		}
	}
	switch visiting[res.id] {
	case 1, 4:
		return false, true
	case 2:
		return false, false
	case 3:
		return true, false
	}
	visiting[res.id] = 1
	for _, id := range res.deps {
		dep := c.resultsByID[id]
		if dep == nil {
			continue
		}
		depUnbound, depCyclic := c.unboundWalkLocked(dep, tag, visiting)
		if depUnbound {
			visiting[res.id] = 3
			if tag != 0 {
				res.unboundMemo.Store(tag | 1)
			}
			return true, false
		}
		if depCyclic {
			cyclic = true
		}
	}
	if cyclic {
		visiting[res.id] = 4
		return false, true
	}
	visiting[res.id] = 2
	if tag != 0 {
		res.unboundMemo.Store(tag)
	}
	return false, false
}

// SettleStepInput has input run, or take a run, before the host's value runs a
// step that copies from input without evaluating it, where the step can differ
// and input is unbound. Such a step's V is its own run from before it runs,
// which names one result only over settled inputs. An input that is bound is
// left as it is, so nothing is run or downloaded for it.
func (host *PartHost) SettleStepInput(ctx context.Context, input AnyResult) error {
	// An inline value's step is not followed: no entry holds its run.
	if len(host.path) != 0 {
		return nil
	}
	return host.cache.settleStepInput(ctx, host.row, input)
}

// settleStepInput is SettleStepInput for the step of row.
func (c *Cache) settleStepInput(ctx context.Context, row *sharedResult, input AnyResult) error {
	res := input.cacheSharedResult()
	if res == nil || res.id == 0 {
		return nil
	}
	read := c.readGraphAs(workPart)
	unsettled := row.loadResultCall().canDiffer() && c.unboundLocked(res)
	read.Unlock()
	if !unsettled {
		return nil
	}
	return c.Evaluate(ctx, input)
}

// nameLocked is what res is called where the engine reports it, less an unbound
// entry's O, which is derived with no lock held (nameUnbound). A merge reply
// carries no O. A step above an entry that took a run is renamed before it is
// named to anything outside (renameAboveAdopted), since until then its V is one
// only this engine can derive: the caller has seen to that. Requires egraphMu.
func (c *Cache) nameLocked(res *sharedResult) RowName {
	var name RowName
	name.Mixed = mixedBeyond(res, nil)
	if c.unboundLocked(res) {
		name.Unbound = true
	} else {
		name.Value, name.Was, name.Run = res.storedValue(), res.wasName(), res.run
	}
	return name
}

// readRenamed takes the graph lock for reading, with lock, once no step waits
// to be renamed, so that what is named under the hold is as nameLocked requires:
// an entry can take a run between a rename and the lock. No caller holds a lock
// of the cache.
func (c *Cache) readRenamed(ctx context.Context, lock func(context.Context, cacheWork) wcprof.ReadHold) wcprof.ReadHold {
	for {
		c.renameAboveAdopted(ctx)
		hold := lock(ctx, workOther)
		if !c.renamesPending.Load() {
			return hold
		}
		hold.Unlock()
	}
}

// nameAdopted names again the reply's values that the entries of
// reply.Adopted renamed: those entries, and the steps that follow from them,
// once renamed, until when their V is one only this engine can derive. It takes
// egraphMu, so the caller holds no lock of the cache.
func (c *Cache) nameAdopted(ctx context.Context, reply *MergeReply) {
	adopters := make([]sharedResultID, len(reply.Adopted))
	for i, adoption := range reply.Adopted {
		adopters[i] = sharedResultID(adoption.Number)
	}
	for {
		c.renameAboveAdopted(ctx)
		if c.nameRenamedValues(reply, adopters) {
			return
		}
	}
}

// nameRenamedValues names again the reply's values of the adopters and of the
// steps that follow from them, unless a step waits to be renamed again, and
// reports whether it did.
func (c *Cache) nameRenamedValues(reply *MergeReply, adopters []sharedResultID) bool {
	read := c.readGraphAs(workOther)
	defer read.Unlock()
	if c.renamesPending.Load() {
		return false
	}
	renamed := make(map[sharedResultID]bool, len(adopters))
	for _, id := range adopters {
		renamed[id] = true
	}
	for _, res := range c.followingAboveLocked(adopters) {
		renamed[res.id] = true
	}
	for i := range reply.Values {
		value := &reply.Values[i]
		if !renamed[sharedResultID(value.Number)] {
			continue
		}
		res := c.resultsByID[sharedResultID(value.Number)]
		if res == nil || res.replacements != value.Replacements {
			// Gone, or another value since: the reply names no run of it.
			value.Name = RowName{EntryName: protocol.EntryName{Unbound: true}}
			value.Other, value.V = true, ""
			continue
		}
		// It holds another run's value than the merge landed it by.
		value.Name = c.nameLocked(res)
		value.setOtherLocked(res)
	}
	return true
}

// Attrs are the span attributes that carry name (engine/telemetryattrs).
func (name RowName) Attrs() []attribute.KeyValue {
	var attrs []attribute.KeyValue
	if name.Value != "" {
		attrs = append(attrs, attribute.String(telemetryattrs.CacheValueAttr, name.Value.String()))
	}
	if name.Was != "" {
		attrs = append(attrs, attribute.String(telemetryattrs.CacheValueWasAttr, name.Was.String()))
	}
	if name.Run != nil {
		attrs = append(attrs, attribute.String(telemetryattrs.CacheValueRunAttr, name.Run.String()))
	}
	if name.Unbound {
		attrs = append(attrs, attribute.String(telemetryattrs.CacheUnboundAttr, "true"))
	}
	if name.UnboundCall != "" {
		attrs = append(attrs, attribute.String(telemetryattrs.CacheUnboundCallAttr, name.UnboundCall.String()))
	}
	if name.Mixed {
		attrs = append(attrs, attribute.String(telemetryattrs.CacheMixedAttr, "true"))
	}
	return attrs
}
