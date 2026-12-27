package dagql

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/opencontainers/go-digest"
)

// readIndexErrorsLocked checks the index against itself: every slot held is
// held once, in the bucket of its base and inputs, within the bound, and has a
// term; every term is in each table that names it, names the classes that its
// pin has stay, and has the inputs of its slot; every plan is held for as many slots as read by
// it; no table has more than the terms give it; and the bytes are the sum of
// what is held. Requires egraphMu.
//
//nolint:gocyclo // One check for each rule of the index; splitting them would hide that together they say what the index holds.
func (c *Cache) readIndexErrorsLocked() []error {
	r := &c.reads
	var errs []error
	bad := func(format string, args ...any) {
		if len(errs) < 10 {
			errs = append(errs, fmt.Errorf("read index: "+format, args...))
		}
	}
	var bytes int64
	slots := 0
	refs := map[digest.Digest]int{}
	for key, members := range r.plansByBucket {
		if len(members) == 0 || len(members) > maxReadPlansPerInputs {
			bad("a bucket holds %d plans", len(members))
		}
		seen := map[digest.Digest]bool{}
		for _, slot := range members {
			slots++
			bytes += readSlotBytes(slot)
			refs[slot.plan.Digest]++
			held := r.plans[slot.plan.Digest]
			switch {
			case !slot.held || slot.bucket != key || readPlansKey(slot.base, slot.nonRev) != key:
				bad("a bucket of base %s holds a plan it does not claim", slot.base)
			case seen[slot.plan.Digest]:
				bad("a bucket of base %s holds plan %s twice", slot.base, slot.plan.Digest)
			case r.termsBySlot.Size(slot) == 0:
				bad("a bucket of base %s holds plan %s with no term", slot.base, slot.plan.Digest)
			case held == nil || held.plan != slot.plan:
				bad("a bucket of base %s holds plan %s, which is not the one the index holds", slot.base, slot.plan.Digest)
			}
			for _, in := range slot.nonRev {
				if !c.graph.Has(in) {
					bad("a bucket of base %s names class %d, which is not a class", slot.base, in)
				}
			}
			seen[slot.plan.Digest] = true
		}
	}
	for dig, held := range r.plans {
		bytes += held.plan.bytes
		if held.plan.Digest != dig || held.refs != refs[dig] {
			bad("plan %s is held for %d slots, %d read by it", dig, held.refs, refs[dig])
		}
	}
	if n := len(r.termsBySlot.one) + len(r.termsBySlot.many); n != slots {
		bad("%d plans have terms, %d are held", n, slots)
	}
	var keyEntries int
	for id, term := range r.terms {
		bytes += readTermBytes(term)
		if term.id != id || !term.slot.held || term.baseSelfDigest != term.slot.base || !slices.Contains(r.plansByBucket[term.slot.bucket], term.slot) {
			bad("term %d is not under a plan its base holds", id)
		}
		if term.nonRev != len(term.slot.nonRev) || term.nonRev > len(term.inputEqIDs) || !slices.Equal(term.inputEqIDs[:term.nonRev], term.slot.nonRev) {
			bad("term %d has other inputs than its plan's", id)
		}
		if c.resultsByID[term.targetID] == nil {
			bad("term %d's target %d is not in the cache", id, term.targetID)
		}
		if !indexHas(&r.termsByResult, term.targetID, id) || !indexHas(&r.termsBySlot, term.slot, id) {
			bad("term %d is not under its target and its plan", id)
		}
		for _, key := range term.keys() {
			keyEntries++
			if !indexHas(&r.termsByKey, key, id) {
				bad("term %d is not under one of its keys", id)
			}
		}
		if r.termOfPin(term.pin) != term {
			bad("term %d is not under its pin", id)
		} else if classes := c.graph.Pinned(term.pin, nil); !slices.Equal(classes, term.inputEqIDs) {
			bad("term %d names classes %v, its pin has %v stay", id, term.inputEqIDs, classes)
		}
	}
	if got := indexEntries(&r.termsByKey); got != keyEntries {
		bad("the keys table has %d entries, the terms' keys are %d", got, keyEntries)
	}
	if got := indexEntries(&r.termsByResult); got != len(r.terms) {
		bad("the results table has %d entries for %d terms", got, len(r.terms))
	}
	if got := indexEntries(&r.termsBySlot); got != len(r.terms) {
		bad("the plans table has %d entries for %d terms", got, len(r.terms))
	}
	pinned := 0
	for _, id := range r.termsByPin {
		if id != 0 {
			pinned++
		}
	}
	if pinned != len(r.terms) {
		bad("%d pins are of a term, there are %d terms", pinned, len(r.terms))
	}
	if bytes != r.bytes {
		bad("counted %d bytes, held %d", r.bytes, bytes)
	}
	return errs
}

// indexEntries is how many members the keys of table have in all.
func indexEntries[K comparable, V cmp.Ordered](table *idSetIndex[K, V]) (n int) {
	n = len(table.one)
	for _, set := range table.many {
		n += set.Size()
	}
	return n
}

// indexHas reports whether key k of table has v.
func indexHas[K comparable, V cmp.Ordered](table *idSetIndex[K, V], k K, v V) bool {
	return slices.Contains(slices.Collect(table.All(k)), v)
}
