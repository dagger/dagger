package dagql

import (
	"context"
	"fmt"

	"github.com/opencontainers/go-digest"
)

// The cache tells apart what was asked from the value that answers it, and
// gives each a digest.
//
//   - A call's recipe digest names the call as it was asked. IDs, telemetry and
//     read records go by it.
//   - K, the call's key, is the call hashed as its recipe is, with each result
//     it refers to replaced by that result's V. The cache looks a call up,
//     joins the calls that run together and keeps one current entry by K. The
//     calls of one session join only if their recipes are equal too
//     (callConcurrencyKeys).
//   - V, an entry's value digest, names what the entry holds. It is the K of
//     the call that made it, for a step that follows from its inputs
//     (FieldSpec.FollowsFromInputs), and names the run that made the value
//     for any other (cache_runs.go).
//
// The module a call runs is the call's code, not a value the call reads, so K
// takes it by its implementation digest where it has one (codeOfRef). It is the
// call's Module, or an argument declared to be one (InputSpec.Code).
//
// Where no entry at or below a call names a value apart from its recipe, the
// call's recipe digest, K and V are one digest. An entry stores its V only
// where it is not the recipe digest of its frame (sharedResult.value).
//
// An entry that takes another's run (cache_run_adoption.go) holds that run's V,
// and so do the following steps above it. Each keeps the V it was made with as
// its own name. A call has a key over those names too, and a lookup tries it
// first (callKeys): what was asked over an entry before it took a run is found
// by the same key after.

// entryName is the V of an entry, and the V it was made with where that is
// another. The two are read together.
type entryName struct {
	// v is the V, or "" where it is the recipe digest of the entry's frame.
	v digest.Digest
	// own is the V the entry was made with, or "" where it still holds it.
	// It is not saved: after a restart no session holds an answer found by it.
	own digest.Digest
}

// storedValue is the V res stores, or "" where its V is the recipe digest of
// its frame.
func (res *sharedResult) storedValue() digest.Digest {
	if name := res.value.Load(); name != nil {
		return name.v
	}
	return ""
}

// ownName is the V res was made with, or "" where that is the recipe digest of
// its frame.
func (res *sharedResult) ownName() digest.Digest {
	name := res.value.Load()
	switch {
	case name == nil:
		return ""
	case name.own != "":
		return name.own
	}
	return name.v
}

// wasName is the V res was made with where it holds another, and "" where it
// holds that one.
func (res *sharedResult) wasName() digest.Digest {
	if name := res.value.Load(); name != nil && name.own != name.v {
		return name.own
	}
	return ""
}

// setValue gives res the V of a new value, or "" where that is the recipe
// digest of its frame.
func (res *sharedResult) setValue(v digest.Digest) {
	if v == "" {
		res.value.Store(nil)
		return
	}
	res.value.Store(&entryName{v: v})
}

// renameValue gives res another V, v, for the value it holds, and keeps the
// name it was made with. was is the V it held, the recipe digest included.
func (res *sharedResult) renameValue(v, was digest.Digest) {
	own := was
	if name := res.value.Load(); name != nil && name.own != "" {
		own = name.own
	}
	res.value.Store(&entryName{v: v, own: own})
}

// callKey derives the K of the call frame names. It can take egraphMu to
// resolve a result the frame refers to by ID, so no caller holds it.
func (c *Cache) callKey(frame *ResultCall) (digest.Digest, error) {
	return (&keyDerivation{c: c}).of(frame)
}

// callKeys derives the K of the call frame names, and its key over the names
// its inputs were made with, which is "" where that is K. It takes egraphMu as
// callKey does.
func (c *Cache) callKeys(frame *ResultCall) (key, own digest.Digest, _ error) {
	derivation := &keyDerivation{c: c}
	key, err := derivation.of(frame)
	if err != nil || !derivation.renamed {
		return key, "", err
	}
	own, err = (&keyDerivation{c: c, own: true}).of(frame)
	if err != nil || own == key {
		return key, "", err
	}
	return key, own, nil
}

// A keyDerivation derives the K of one call, and of the calls written inline in
// it. A recipe that reaches a result in more than one way shares that result's
// frame, so each frame is derived once, however many paths reach it.
type keyDerivation struct {
	c *Cache
	// own takes each result by the name it was made with rather than its V.
	own bool
	// open takes each unbound result by its O (cache_unbound.go), and unbound
	// is then set once the derivation has taken one.
	open, unbound bool
	// walk is what the naming this derivation is part of has derived of
	// unbound entries, or nil while it has derived none.
	walk *openWalk
	// renamed is set once the derivation has taken a result that holds another
	// V than it was made with.
	renamed bool
	// inline holds the K of each inline frame derived so far. It is nil until
	// the first, as on a call that refers to results by their IDs alone.
	inline map[*ResultCall]digest.Digest
}

func (d *keyDerivation) of(frame *ResultCall) (digest.Digest, error) {
	recipe, err := frame.deriveRecipeDigest(d.c)
	if err != nil || frame == nil {
		return recipe, err
	}
	apart, err := d.frameApart(frame)
	if err != nil || !apart {
		return recipe, err
	}
	return frame.digestWithInputsAndModule(d.ofRef, d.codeOfRef)
}

// codeOfRef is the digest a call takes the module it runs, which ref names,
// by: its content digest, which for a module built for one caller names its
// implementation (call.ExtraDigestLabelLookupOnly), or else its V. It decides
// only which calls answer each other: the run a call of module code makes is
// still its own.
func (d *keyDerivation) codeOfRef(ref *ResultCallRef) (digest.Digest, error) {
	if err := ref.Validate(); err != nil {
		return "", err
	}
	if content := d.c.contentOfRef(ref); content != "" {
		return content, nil
	}
	return d.ofRef(ref)
}

// contentOfRef is the content digest of the frame of the result ref names, or
// of the call written inline, or none.
func (c *Cache) contentOfRef(ref *ResultCallRef) digest.Digest {
	if ref.Call != nil {
		return ref.Call.ContentDigest()
	}
	return c.resultOfRef(ref).loadResultCall().ContentDigest()
}

// resultOfRef is the entry that ref names by ID, or nil where the cache has
// none. It can take egraphMu, so the caller doesn't hold it.
func (c *Cache) resultOfRef(ref *ResultCallRef) *sharedResult {
	if ref.shared != nil || c == nil {
		return ref.shared
	}
	read := c.readGraphAs(workOther)
	defer read.Unlock()
	return c.resultsByID[sharedResultID(ref.ResultID)]
}

// namedValueDigest is the V of res, or "" where res's frame has not had its
// recipe digest derived. Requires egraphMu, under which none is derived.
func namedValueDigest(res *sharedResult) digest.Digest {
	if value := res.storedValue(); value != "" {
		return value
	}
	recipe, derived, err := res.loadResultCall().derivedRecipeDigest()
	if !derived || err != nil {
		return ""
	}
	return recipe
}

// ofRef is the V of the result ref names, or the V it was made with where the
// derivation takes own names. A call written inline is taken by its key.
func (d *keyDerivation) ofRef(ref *ResultCallRef) (digest.Digest, error) {
	if err := ref.Validate(); err != nil {
		return "", err
	}
	if ref.Call == nil {
		name := d.c.nameOfRef(ref)
		if name != nil && d.open {
			switch o, err := d.c.openNameOfRef(ref, d.walk); {
			case err != nil:
				return "", err
			case o != "":
				d.unbound = true
				return o, nil
			}
			// Read again now that the entry is seen bound: one that took a run
			// in between holds another V.
			name = d.c.nameOfRef(ref)
		}
		if name != nil {
			if name.own != "" {
				d.renamed = true
				if d.own {
					return name.own, nil
				}
			}
			if name.v != "" {
				return name.v, nil
			}
		}
		return recipeDigestForResultCallRef(d.c, ref, map[sharedResultID]struct{}{})
	}
	if key, ok := d.inline[ref.Call]; ok {
		return key, nil
	}
	key, err := d.of(ref.Call)
	if err != nil {
		return "", err
	}
	if d.inline == nil {
		d.inline = make(map[*ResultCall]digest.Digest)
	}
	d.inline[ref.Call] = key
	return key, nil
}

// frameApart reports whether frame refers to a result, or an inline call, that
// is named apart from its recipe, so that the frame's K is not its recipe
// digest.
func (d *keyDerivation) frameApart(frame *ResultCall) (bool, error) {
	if apart, err := d.refApart(frame.Receiver); err != nil || apart {
		return apart, err
	}
	if frame.Module != nil && frame.Module.ResultRef != nil {
		if apart, err := d.codeApart(frame.Module.ResultRef); err != nil || apart {
			return apart, err
		}
	}
	for _, args := range [...][]*ResultCallArg{frame.Args, frame.ImplicitInputs} {
		for _, arg := range args {
			if arg == nil {
				continue
			}
			if arg.Code {
				if apart, err := d.codeApart(arg.Value.ResultRef); err != nil || apart {
					return apart, err
				}
				continue
			}
			if apart, err := d.literalApart(arg.Value); err != nil || apart {
				return apart, err
			}
		}
	}
	return false, nil
}

// codeApart is refApart for the module a call runs.
func (d *keyDerivation) codeApart(ref *ResultCallRef) (bool, error) {
	code, err := d.codeOfRef(ref)
	if err != nil {
		return false, err
	}
	recipe, err := recipeDigestForResultCallRef(d.c, ref, map[sharedResultID]struct{}{})
	return code != recipe, err
}

func (d *keyDerivation) refApart(ref *ResultCallRef) (bool, error) {
	switch {
	case ref == nil:
		return false, nil
	case ref.Call == nil:
		return d.c.nameOfRef(ref) != nil, nil
	}
	key, err := d.ofRef(ref)
	if err != nil {
		return false, err
	}
	recipe, err := ref.Call.deriveRecipeDigest(d.c)
	return key != recipe, err
}

func (d *keyDerivation) literalApart(lit *ResultCallLiteral) (bool, error) {
	if lit == nil {
		return false, nil
	}
	if apart, err := d.refApart(lit.ResultRef); err != nil || apart {
		return apart, err
	}
	for _, item := range lit.ListItems {
		if apart, err := d.literalApart(item); err != nil || apart {
			return apart, err
		}
	}
	for _, field := range lit.ObjectFields {
		if field == nil {
			continue
		}
		if apart, err := d.literalApart(field.Value); err != nil || apart {
			return apart, err
		}
	}
	return false, nil
}

// nameEntry returns the keys (callKeys) of the call frame names, which made the
// entry res, and gives res its V where that is K: a step that follows from its
// inputs. The V of one that can differ names its run by the entry's number, so
// indexing the entry gives it (indexWaitResultInEgraphLocked).
func (c *Cache) nameEntry(res *sharedResult, frame *ResultCall) (key, own digest.Digest, _ error) {
	key, own, err := c.callKeys(frame)
	if err != nil {
		return "", "", err
	}
	recipe, err := frame.deriveRecipeDigest(c)
	if err != nil {
		return "", "", err
	}
	if key != recipe && !frame.canDiffer() {
		res.setValue(key)
	}
	return key, own, nil
}

// entryValue is the V of an entry that holds frame.
func (c *Cache) entryValue(res *sharedResult, frame *ResultCall) (digest.Digest, error) {
	if value := res.storedValue(); value != "" {
		return value, nil
	}
	return frame.deriveRecipeDigest(c)
}

// ValueDigest is the V of res, which names the value it holds: two runs of one
// call hold two values where they can differ, and have two. It is what tells
// apart what a result holds, where its recipe digest names only how it was
// asked for. A step above an entry that took a run is named over that run
// first, as before a call (renameAboveAdopted). The caller holds no lock of the
// cache.
func ValueDigest(ctx context.Context, res AnyResult) (digest.Digest, error) {
	if c, err := EngineCache(ctx); err == nil {
		c.renameAboveAdopted(ctx)
	}
	frame, err := res.ResultCall()
	if err != nil {
		return "", fmt.Errorf("result call: %w", err)
	}
	if shared := res.cacheSharedResult(); shared != nil {
		if value := shared.storedValue(); value != "" {
			return value, nil
		}
	}
	return frame.RecipeDigest(ctx)
}

// CallKey is K, the key of the call frame names: what the calls the cache takes
// for one call have in common, whatever their recipes.
func (frame *ResultCall) CallKey(ctx context.Context) (digest.Digest, error) {
	c, err := EngineCache(ctx)
	if err != nil {
		return "", err
	}
	return c.callKey(frame)
}

// ReceiverValueDigest is the ValueDigest of the result frame's call was made
// on.
func (frame *ResultCall) ReceiverValueDigest(ctx context.Context) (digest.Digest, error) {
	c, err := EngineCache(ctx)
	if err != nil {
		return "", err
	}
	return c.valueDigestOfRef(frame.Receiver)
}

// valueDigestOfRef is the V of the result ref names. A ref to a call that is
// no entry's yet names that call's K.
func (c *Cache) valueDigestOfRef(ref *ResultCallRef) (digest.Digest, error) {
	return (&keyDerivation{c: c}).ofRef(ref)
}

// nameOfRef is what the entry ref names by ID stores of its V, or nil where its
// V is its recipe digest and was from the start.
func (c *Cache) nameOfRef(ref *ResultCallRef) *entryName {
	res := c.resultOfRef(ref)
	if res == nil {
		return nil
	}
	return res.value.Load()
}
