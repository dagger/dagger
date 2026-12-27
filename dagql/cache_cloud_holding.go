package dagql

import (
	"cmp"
	"iter"
	"slices"
	"unique"
)

// An engine's Cloud holding is what one of its entries knows about its
// counterpart in the Cloud cache: the Cloud entry the latest message named,
// whether it stores a record and that record's expiry, and the offers that
// download the parts the Cloud has. Its image holding is the same of the copy
// that the engine's image ships. An engine keeps at most one of each for an
// entry.
//
// A holding owns nothing: it adds no ownership unit to its entry, and goes with
// it. Sessions, retention edges and dependents own the entry as they do any.

// holding is what an engine knows about a sender's copy of an entry, the Cloud's
// or its image's. Guarded by egraphMu.
type holding struct {
	// number is the copy's number in the sender's cache.
	number uint64
	// expiresAtUnix is the expiry of the record the copy stores (0: none).
	expiresAtUnix int64
	// offers are the sender's offers of the entry's parts, sorted by part
	// address key. A write replaces the slice, never changes it in place, so a
	// walk of it may write (partOffersLocked).
	offers []offeredPart
	// merged is, of a Cloud holding, what the engine last merged of the Cloud
	// entry's record, nil until a merge notes it (noteCloudMergeLocked).
	merged *cloudMergeNote
	// unstored marks a Cloud holding whose Cloud entry stores no record: the
	// Cloud offers parts it keeps for another entry of the class. That copy has
	// no value, so it keeps no terms (hasUnexpiredHoldingLocked).
	unstored bool
}

// offeredPart is a sender's offer of one part: its copy of the part, with its
// download addresses, renewal key and owner.
type offeredPart struct {
	// key is the part's address key (partAddressKey).
	key   unique.Handle[string]
	offer *partOffer
}

// offerIndex finds the offer of the part at address key in the sorted offers.
func offerIndex(offers []offeredPart, key string) (int, bool) {
	return slices.BinarySearchFunc(offers, key, func(p offeredPart, key string) int {
		return cmp.Compare(handleString(p.key), key)
	})
}

// offerLocked returns h's offer of the part at address key, or nil. Requires
// egraphMu.
func (h *holding) offerLocked(key string) *partOffer {
	if i, found := offerIndex(h.offers, key); found {
		return h.offers[i].offer
	}
	return nil
}

// setOfferLocked sets h's offer of the part at address key. Requires egraphMu
// for writing.
func (h *holding) setOfferLocked(key string, offer *partOffer) {
	i, found := offerIndex(h.offers, key)
	if found {
		h.offers = slices.Clone(h.offers)
		h.offers[i].offer = offer
		return
	}
	offers := make([]offeredPart, len(h.offers)+1)
	copy(offers, h.offers[:i])
	offers[i] = offeredPart{key: internString(key), offer: offer}
	copy(offers[i+1:], h.offers[i:])
	h.offers = offers
}

// deleteOfferLocked removes h's offer of the part at address key. Requires
// egraphMu for writing.
func (h *holding) deleteOfferLocked(key string) {
	i, found := offerIndex(h.offers, key)
	switch {
	case !found:
	case len(h.offers) == 1:
		h.offers = nil
	default:
		h.offers = slices.Concat(h.offers[:i], h.offers[i+1:])
	}
}

// cloudHoldingLocked returns res's Cloud holding, or nil. Requires egraphMu.
func (res *sharedResult) cloudHoldingLocked() *holding {
	if res.holders == nil {
		return nil
	}
	return res.holders.cloud
}

// imageHoldingLocked returns res's image holding, or nil: the engine image
// ships res, and the holding carries the image's offers of its parts. Requires
// egraphMu.
func (res *sharedResult) imageHoldingLocked() *holding {
	if res.holders == nil {
		return nil
	}
	return res.holders.image
}

// hasUnexpiredHoldingLocked reports whether the Cloud or the image has a copy of
// res that has a value and has not expired at nowUnix. Requires egraphMu.
func (res *sharedResult) hasUnexpiredHoldingLocked(nowUnix int64) bool {
	unexpired := func(h *holding) bool {
		return h != nil && !h.unstored && (h.expiresAtUnix == 0 || nowUnix < h.expiresAtUnix)
	}
	return unexpired(res.cloudHoldingLocked()) || unexpired(res.imageHoldingLocked())
}

// imageSuppliesLocked reports whether the engine image supplies res's parts:
// its image holding carries the image's offer of one. The image ships parts
// for the results it was built from, and the records of their closures
// without any. Such a record has no content of its own on the engine, and
// takes its parts as any other entry does. Requires egraphMu.
func (res *sharedResult) imageSuppliesLocked() bool {
	image := res.imageHoldingLocked()
	return image != nil && len(image.offers) > 0
}

// offerHoldingLocked returns the holding whose offers supply res's parts, or
// nil: its image holding when the image supplies them (imageSuppliesLocked),
// whose content is on the engine's own disk, or else its Cloud holding. Requires
// egraphMu.
func (res *sharedResult) offerHoldingLocked() *holding {
	if res.imageSuppliesLocked() {
		return res.imageHoldingLocked()
	}
	return res.cloudHoldingLocked()
}

// senderHoldingLocked returns res's holding of the cache from, the image or
// the Cloud, which an offer from that cache goes into. Requires egraphMu.
func (res *sharedResult) senderHoldingLocked(from CacheID) *holding {
	if from == imageCacheID {
		return res.imageHoldingLocked()
	}
	return res.cloudHoldingLocked()
}

// noteImageCopyLocked records that the engine image ships res, as the image's
// bundle numbers it. The image holding stores a record, which doesn't expire.
// Requires egraphMu.
func (res *sharedResult) noteImageCopyLocked(number uint64) {
	holders := res.holdersLocked()
	if holders.image == nil {
		holders.image = &holding{}
	}
	holders.image.number = number
}

// noteSenderCopyLocked records res's counterpart in the cache a merge is
// from: the Cloud's, or the engine image's. It notes a row of the merge's
// bundle, whose Cloud entry stores a record (never holding.unstored). Requires
// egraphMu.
func (res *sharedResult) noteSenderCopyLocked(from CacheID, number uint64, expiresAtUnix int64) {
	if from == imageCacheID {
		res.noteImageCopyLocked(number)
		return
	}
	res.noteCloudCopyLocked(number, true, expiresAtUnix)
}

// noteCloudCopyLocked records res's Cloud counterpart as the latest message
// about it names it: the Cloud entry number, whether that entry stores a
// record, and the record's expiry (0 for none). Requires egraphMu.
func (res *sharedResult) noteCloudCopyLocked(number uint64, stored bool, expiresAtUnix int64) {
	holders := res.holdersLocked()
	if holders.cloud == nil {
		holders.cloud = &holding{}
	}
	h := holders.cloud
	if h.number != number {
		// A later message names another Cloud entry, as after a service
		// restart: the one holding moves to it, with its offers. What the
		// engine merged was the other entry's.
		h.number, h.merged = number, nil
	}
	if !stored {
		expiresAtUnix = 0
	}
	h.unstored, h.expiresAtUnix = !stored, expiresAtUnix
}

// partOfferLocked returns the offer of res's part at key, the image's or the
// Cloud's (offerHoldingLocked), or nil. Requires egraphMu.
func (res *sharedResult) partOfferLocked(key string) *partOffer {
	h := res.offerHoldingLocked()
	if h == nil {
		return nil
	}
	return h.offerLocked(key)
}

// partOffersLocked yields the offers of res's parts by part address key, the
// image's or the Cloud's (offerHoldingLocked). A caller may retire the offer
// it is given. Requires egraphMu.
func (res *sharedResult) partOffersLocked() iter.Seq2[string, *partOffer] {
	return func(yield func(string, *partOffer) bool) {
		h := res.offerHoldingLocked()
		if h == nil {
			return
		}
		// A caller may retire the offer, which replaces h.offers: this walks
		// the slice it started with.
		for _, part := range h.offers {
			if !yield(handleString(part.key), part.offer) {
				return
			}
		}
	}
}

// hasPartOffersLocked reports whether the image or the Cloud offers res any
// part.
// Requires egraphMu.
func (res *sharedResult) hasPartOffersLocked() bool {
	for range res.partOffersLocked() {
		return true
	}
	return false
}

// HasPartOffer reports whether the image or the Cloud offers res's part: an
// address the part can be fetched from instead of made.
func (c *Cache) HasPartOffer(res AnyResult, part PartKey) bool {
	row := res.cacheSharedResult()
	if row == nil {
		return false
	}
	key, err := partAddressKey(PersistedPartAddress{Part: part})
	if err != nil {
		return false
	}
	read := c.readGraphAs(workOffer)
	defer read.Unlock()
	return row.partOfferLocked(key) != nil
}

// cloudMergeNote is what an engine last merged of its Cloud holding's entry:
// the Cloud cache's identity and the entry's change stamp the merged value
// carried (ValueBundle.SenderCache, TransferredValue.SenderStamp), and the
// engine entry's own transfer revision once the merge left it. A later value
// of the same Cloud entry from the same start of the same cache at the same
// stamp carries the same record and expiry, and while the engine entry's
// revision is unchanged, its identity and the Cloud's copy are what the
// merge taught it then (unchangedCloudRowLocked).
type cloudMergeNote struct {
	cache           string
	stamp, revision uint64
}
