package dagql

import "github.com/opencontainers/go-digest"

// The cache tells apart what was asked from the value that answers it, and
// gives each a digest.
//
//   - A call's recipe digest names the call as it was asked. IDs, telemetry and
//     read records go by it.
//   - K, the call's key, is the call hashed as its recipe is, with each result
//     it refers to replaced by that result's V. The cache looks a call up,
//     joins the calls that run together and keeps one current entry by K.
//   - V, an entry's value digest, names what the entry holds. It is the K of
//     the call that made it, for a step that follows from its inputs
//     (FieldSpec.FollowsFromInputs).
//
// Where no entry at or below a call names a value apart from its recipe, the
// call's recipe digest, K and V are one digest. An entry stores its V only
// where it is not the recipe digest of its frame (sharedResult.value).

// callKey derives the K of the call frame names. It can take egraphMu to
// resolve a result the frame refers to by ID, so no caller holds it.
func (c *Cache) callKey(frame *ResultCall) (digest.Digest, error) {
	return (&keyDerivation{c: c}).of(frame)
}

// A keyDerivation derives the K of one call, and of the calls written inline in
// it. A recipe that reaches a result in more than one way shares that result's
// frame, so each frame is derived once, however many paths reach it.
type keyDerivation struct {
	c *Cache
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
	return frame.DigestWithInputs(d.ofRef)
}

// ofRef is the V of the result ref names, or, for a call written inline, that
// call's K.
func (d *keyDerivation) ofRef(ref *ResultCallRef) (digest.Digest, error) {
	if err := ref.Validate(); err != nil {
		return "", err
	}
	if ref.Call == nil {
		if value := d.c.valueApartOfRef(ref); value != nil {
			return *value, nil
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
	if frame.Module != nil {
		if apart, err := d.refApart(frame.Module.ResultRef); err != nil || apart {
			return apart, err
		}
	}
	for _, args := range [...][]*ResultCallArg{frame.Args, frame.ImplicitInputs} {
		for _, arg := range args {
			if arg == nil {
				continue
			}
			if apart, err := d.literalApart(arg.Value); err != nil || apart {
				return apart, err
			}
		}
	}
	return false, nil
}

func (d *keyDerivation) refApart(ref *ResultCallRef) (bool, error) {
	switch {
	case ref == nil:
		return false, nil
	case ref.Call == nil:
		return d.c.valueApartOfRef(ref) != nil, nil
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

// nameEntry gives a new entry, made by the call frame names, its V: that
// call's K. It returns it.
func (c *Cache) nameEntry(res *sharedResult, frame *ResultCall) (digest.Digest, error) {
	key, err := c.callKey(frame)
	if err != nil {
		return "", err
	}
	recipe, err := frame.deriveRecipeDigest(c)
	if err != nil {
		return "", err
	}
	if key != recipe {
		res.value.Store(&key)
	}
	return key, nil
}

// entryValue is the V of an entry that holds frame.
func (c *Cache) entryValue(res *sharedResult, frame *ResultCall) (digest.Digest, error) {
	if value := res.value.Load(); value != nil {
		return *value, nil
	}
	return frame.deriveRecipeDigest(c)
}

// valueDigestOfRef is the V of the result ref names. A ref to a call that is
// no entry's yet names that call's K.
func (c *Cache) valueDigestOfRef(ref *ResultCallRef) (digest.Digest, error) {
	return (&keyDerivation{c: c}).ofRef(ref)
}

// valueApartOfRef is the V that the entry ref names by ID stores, or nil
// where its V is its recipe digest.
func (c *Cache) valueApartOfRef(ref *ResultCallRef) *digest.Digest {
	res := ref.shared
	if res == nil {
		if c == nil {
			return nil
		}
		read := c.readGraphAs(workOther)
		res = c.resultsByID[sharedResultID(ref.ResultID)]
		read.Unlock()
	}
	if res == nil {
		return nil
	}
	return res.value.Load()
}
