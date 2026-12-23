package dagql

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dagger/dagger/engine/wcprof"
	"github.com/opencontainers/go-digest"
)

// StoredBundleResult is StoredBundle's answer.
type StoredBundleResult struct {
	// Bundle has the records of the roots' closure and outputs for its parts,
	// without addresses or renewal keys.
	Bundle ValueBundle
	// Donors has, for each of Bundle.Outputs, its storing entry: the Cloud
	// entry whose stored parts hold it, the closure entry itself or, for a
	// part borrowed from its class, the donor. The service names that entry
	// in the output's RenewalKey.
	Donors []uint64
	// Gone are the roots the cache has no entry for, and NoValue the roots
	// known only through holdings.
	Gone    []uint64
	NoValue []uint64
	// Held are the numbers of the entries the bundle carries as held rows.
	Held []uint64
	// NotWhole are, with HeldBy.Whole, the numbers of the entries the
	// recipient holds but not whole, which the bundle carries in full, in
	// the order the build found them (HeldBy.Whole).
	NotWhole []uint64
	// Changed are, sorted, the numbers of the entries HeldBy.Also names
	// that the bundle carries in full because a write since the position
	// Also gives changed them: those the recipient would hold but for that
	// write.
	Changed []uint64
	// Position is the cache's write count when the build read it, under the
	// same hold: ChangedSince tells, for each entry it carries, whether a
	// write since changed it.
	Position uint64
	// Partial are, sorted, the numbers of the entries whose record the
	// bundle carries without something a later build could carry once what
	// it waits on is stored or joined, which no write to the entry itself
	// marks: a kept call sent with an input no entry places, since no entry
	// of its class is stored yet (placeableCallLocked), or a
	// part of its class left out for a service the closure has no row of.
	// A reader that keeps the bundle can't tell from ChangedSince alone
	// whether these changed.
	Partial []uint64
	// CallInputs are the numbers of the entries the bundle carries as
	// roots only because a call it sends has them as inputs, and
	// UnplacedCalls counts the terms of its entries' kept calls it sends
	// with an input no entry places, which goes as 0 and which the recipient
	// knows by its digest alone (TransferredCall.Inputs).
	CallInputs    []uint64
	UnplacedCalls int
	// RootOwners has, for each of Bundle.Roots, the index among the roots it
	// was asked for of the one it travels with: itself, or, for an entry a
	// call's input needs, the first root whose call needs it. StoredSizes
	// prices each root with what travels with it.
	RootOwners []int
	// stored has, by ordinal, the declared parts of each value the bundle
	// carries compressed, as held, which its check reads in place of the
	// value's envelope (checkValueBundle).
	stored map[uint64][]declaredPart
}

// HeldBy names the entries of a blob-backed cache whose values a recipient
// engine cache already holds, for StoredBundle to carry as held rows and
// StoredSizes to price as such. An entry is held when it isn't in Not, by
// number: the values the recipient answered stale; and it has a holding of
// Cache that hasn't expired at the read's clock, or Also names it, its value
// hasn't expired then, and no write since the position Also gives with it
// changed what a stored bundle carries of it (ChangedSince): an entry the
// recipient holds with no holding yet, such as a record of a file of the
// cache's bundles it merged, which it holds as the file's build carried it,
// at the build's position (StoredBundleResult.Position). Also gives an entry
// the recipient holds whatever has changed at the largest position. Only an
// entry with a call frame can be held: its recipe names it to the
// recipient. Also is called under the cache's lock, from builds that may
// run at once, so it reads only what doesn't change under it.
//
// With Whole, StoredBundle carries as held rows only entries the recipient
// holds whole: an entry it would carry as a held row, one of Cache's
// holdings on which has a closure, over Cache's holdings' dependencies,
// that names a dependency no holding of Cache has and ByFile doesn't name,
// goes in full instead
// (StoredBundleResult.NotWhole), and what is below it is walked. The build
// is then the one a caller gets by building, adding the held rows of its
// bundle that aren't whole to Not, and building again until none is left:
// each pass's walk alone is made again, under the same hold, and its
// records, outputs and check once. StoredSizes prices without Whole.
type HeldBy struct {
	Cache CacheID
	Not   map[uint64]bool
	Also  func(number uint64) (position uint64, ok bool)
	Whole bool
	// ByFile names, by the number Cache's holdings give it, an entry the
	// recipient holds with no holding of Cache yet, as Also does by the
	// entry's own number: a holding's dependency on it leaves the
	// holding's closure whole (Whole). It is called under the cache's lock,
	// as Also is.
	ByFile func(number uint64) bool
	// Calls, if set, names by request digest the calls of the check the
	// recipient will run, and so the terms a bundle for it may send: a term
	// one of whose kept calls Calls names is one its cache would hold had
	// it run the check itself, and no other term of another check's run on
	// an entry both carry. The bundle sends such a term as whichever of its
	// calls the recipient can place, the check's own or another run's: the
	// calls of one term are one call to the cache, and a check's own call
	// names its inputs by its own recipes, keyed to its client, which the
	// Cloud may store no record of when another client's equivalent input
	// is the one it stores. A term none of whose calls it names, and that
	// Terms doesn't name, is left out before its call is chosen: it isn't
	// counted unplaced, marks nothing partial, and adds none of its
	// inputs. Without it, every term may go.
	// It is called under the cache's lock, as Also is.
	Calls func(request digest.Digest) bool
	// Terms, with Calls, names more terms a bundle for the recipient may
	// send, each by its self digest and its inputs as the engine reported
	// them: those its check's runs made by a call that returned another
	// entry, whose own kept call may not be the one the Cloud keeps. A term
	// matches a kept call's over the classes their inputs have when they are
	// compared.
	Terms []RemoteTerm
	// Parts, if set, names the roots a bundle carries as parts of another
	// root's merge, as a split sends them ahead of it: a walk of such a root
	// places a call kept on what it reaches only on inputs the bundle's
	// ordinary closures carry or the recipient holds, and adds no input of
	// its own. A call it can't place so waits for that root's own merge,
	// which walks through the parts (Through) and sends it. It is called
	// under the cache's lock, as Also is.
	Parts func(root uint64) bool
	// Through, if set, names entries the recipient holds that a walk goes
	// through rather than stopping at, as the merge of a split root walks
	// the parts that went ahead of it: the walk reaches the dependencies the
	// recipient holds, going on below those Through names and stopping at
	// the others, as at a held row, so that the calls kept on all it reaches
	// go, placed on what the bundle carries or the recipient holds. Such an entry goes as a held row only when a record
	// the bundle carries depends on it, or a call names it, as its value or
	// an input: then the call alone names it, outside the roots' closure.
	// One the recipient doesn't hold goes as any entry does. It is called
	// under the cache's lock, as Also is.
	Through func(number uint64) bool

	// named indexes Terms by self digest, built once for every walk of
	// the recipient's bundles, prices and closures (heldTerms), and
	// namedBuilds counts the indexes built.
	namedOnce   sync.Once
	named       map[digest.Digest][]RemoteTerm
	namedBuilds atomic.Int32
}

// heldTerms returns h's terms by self digest, which a term's key begins
// with (keptCallTermKeyLocked); nil when h names none. It is built once for
// h: a walk takes it for each root, and a set's file names thousands of
// terms over thousands of roots.
func heldTerms(h *HeldBy) map[digest.Digest][]RemoteTerm {
	if h == nil || h.Calls == nil || len(h.Terms) == 0 {
		return nil
	}
	h.namedOnce.Do(func() {
		h.namedBuilds.Add(1)
		h.named = make(map[digest.Digest][]RemoteTerm, len(h.Terms))
		for _, term := range h.Terms {
			h.named[term.Self] = append(h.named[term.Self], term)
		}
	})
	return h.named
}

// namedTerms is a walk's view of its recipient's terms, under one read of
// egraphMu: by self digest (heldTerms), and, for each self digest the walk
// has matched a kept call of since the read last let egraphMu go, the keys
// of the recipient's terms of it (keptCallTermKeyLocked), so that matching a
// kept call takes one key and one lookup, as a cache looks a term up by its
// digest. A key names the roots of its inputs' classes, which a union moves,
// so the keys are those of one hold: they are taken again once the read has
// let egraphMu go (readPieces.yields). A view is one walk's, on one
// goroutine, and a read under another hold takes a view of its own.
type namedTerms struct {
	bySelf map[digest.Digest][]RemoteTerm
	// read is the walk's read in pieces, nil for one that holds egraphMu
	// throughout, and keys the keys of bySelf's terms by self digest, taken
	// after read had let egraphMu go yields times.
	read   *readPieces
	yields int
	keys   map[digest.Digest]map[string]struct{}
}

// newNamedTerms returns a view of h's terms for a walk under read, nil when
// h names none.
func newNamedTerms(h *HeldBy, read *readPieces) *namedTerms {
	bySelf := heldTerms(h)
	if bySelf == nil {
		return nil
	}
	return &namedTerms{bySelf: bySelf, read: read}
}

// namedTermLocked reports whether kept's term is one of terms, a walk's view
// of its recipient's terms. Both keys are taken over the classes the inputs
// have in the walk's present hold of egraphMu: a walk that lets egraphMu go
// between entries sees classes merged meanwhile, which move a class's root,
// and a key taken before would name the old one. Requires egraphMu.
func (c *Cache) namedTermLocked(terms *namedTerms, kept *keptCall) bool {
	if terms == nil {
		return false
	}
	candidates := terms.bySelf[kept.id.self]
	if len(candidates) == 0 {
		return false
	}
	if yields := terms.read.yields(); terms.keys == nil || terms.yields != yields {
		terms.keys, terms.yields = map[digest.Digest]map[string]struct{}{}, yields
	}
	keys, ok := terms.keys[kept.id.self]
	if !ok {
		keys = make(map[string]struct{}, len(candidates))
		for _, term := range candidates {
			keys[c.keptCallTermKeyLocked(&keptCall{id: callIdentity{self: term.Self, inputs: term.Inputs}})] = struct{}{}
		}
		terms.keys[kept.id.self] = keys
	}
	_, ok = keys[c.keptCallTermKeyLocked(kept)]
	return ok
}

// sendableCallsLocked returns group, the kept calls of one term, when a
// bundle for the recipient h may send that term: h names no calls, Calls
// names one of the group's, or the term is one of h's Terms (terms, the
// walk's view of them: namedTermLocked). Otherwise it returns nil. Requires
// egraphMu.
func (c *Cache) sendableCallsLocked(h *HeldBy, terms *namedTerms, group []*keptCall) []*keptCall {
	if h == nil || h.Calls == nil {
		return group
	}
	for _, kept := range group {
		if h.Calls(kept.id.recipe) {
			return group
		}
	}
	if len(group) > 0 && c.namedTermLocked(terms, group[0]) {
		return group
	}
	return nil
}

// partLocked reports whether root goes as a part of another root's merge
// (Parts). Requires egraphMu.
func (h *HeldBy) partLocked(root sharedResultID) bool {
	return h != nil && h.Parts != nil && h.Parts(uint64(root))
}

// throughLocked reports whether a walk goes through res, if the recipient
// holds it (Through). Requires egraphMu.
func (h *HeldBy) throughLocked(res *sharedResult) bool {
	return h != nil && h.Through != nil && h.Through(uint64(res.id))
}

// heldLocked reports whether the recipient holds res at nowUnix. A nil
// HeldBy holds nothing. Requires egraphMu.
func (h *HeldBy) heldLocked(res *sharedResult, nowUnix int64) bool {
	held, _ := h.heldOrChangedLocked(res, nowUnix)
	return held
}

// heldOrChangedLocked is heldLocked, and reports too, of an entry it doesn't
// hold, whether a write alone keeps it from holding it: Also names res
// unexpired, at a position the write came after (changedSinceLocked), and
// no holding of Cache holds it. Requires egraphMu.
func (h *HeldBy) heldOrChangedLocked(res *sharedResult, nowUnix int64) (held, changed bool) {
	if h == nil || !res.hasCallFrameLocked() {
		return false, false
	}
	if h.Not[uint64(res.id)] {
		return false, false
	}
	if h.Also != nil && (res.expiresAtUnix == 0 || res.expiresAtUnix > nowUnix) {
		if position, ok := h.Also(uint64(res.id)); ok {
			if !res.changedSinceLocked(position) {
				return true, false
			}
			changed = true
		}
	}
	if h.holdsLocked(res, nowUnix) {
		return true, false
	}
	return false, changed
}

// holdsLocked reports whether res has a holding of h.Cache that hasn't
// expired at nowUnix: among its holdings of that cache only
// (cacheHolderRefsLocked), each judged by its own expiry. Requires egraphMu.
func (h *HeldBy) holdsLocked(res *sharedResult, nowUnix int64) bool {
	for _, ref := range res.cacheHolderRefsLocked(h.Cache) {
		if held := ref.h; held.expiresAtUnix == 0 || held.expiresAtUnix > nowUnix {
			return true
		}
	}
	return false
}

// StoredBundle builds a bundle from the entries of a blob-backed cache, the
// Cloud's, for a merge into an engine (design 7.5). Under egraphMu held for
// reading it walks the closure of the roots, over their dependencies and the
// entries that the owners and services of their own stored parts name, and
// copies every record, each in one hold: a replacement of a stored record,
// which takes the lock for writing, never mixes into it. Each record goes as
// stored, naming itself and its references by the Cloud's entry numbers, with
// the entry's number as SenderNumber and its replacement count; the rest of
// the bundle names rows by ordinal.
//
// The build gives way to what waits for egraphMu between its steps, each
// entry it walks and each it copies (storedBundle), so a writer that comes
// waits for one piece of it, not the whole build. Each record is copied
// with its outputs in one hold, as it stands then, and whatever else the
// build reads, as it stands when the build reads it. A build that a write
// between two pieces left with what it can't carry is built again in one
// hold: one whose walk broke, one that finds an entry it walked no longer
// the cache's or without its stored record, one whose bundle no longer
// checks out by its shape, as when a replacement dropped a dependency the
// walk had followed, and one that copied a record a write has changed since,
// replaced or dropped and filled again. Position
// is taken as the build begins, so a write during it reads as one since
// (ChangedSince). With no write during it, the bundle is the one a single
// hold builds.
//
// Outputs follow section 5.1 point 3:
//   - an entry's own stored parts travel with its record, expired or not, as
//     they belong to that value, with their owners and services;
//   - a part the entry's record declares and it doesn't store is borrowed
//     from an unexpired entry of its class, the lowest number first, through
//     the placement rule, with its services mapped to rows of this closure of
//     the same class. A part whose services can't be mapped is left out.
//
// An entry held says the recipient holds, a root or not, becomes a held row:
// its recipe and sending facts, with no record, no outputs, and nothing
// below it walked. Each held row's recipe is derived from the entry's call
// frame after egraphMu is released, or read from the stored body that holds
// the frame: a replacement keeps the recipe, and deriving can read the
// cache. A nil held is a bundle with no held rows.
//
// Expiry, of a donor of its class and of a holding of held's cache, is
// judged at nowUnix, the reader's clock, so a bundle agrees with what its
// reader judged of the cache at that moment.
func (c *Cache) StoredBundle(ctx context.Context, roots []uint64, nowUnix int64, held *HeldBy, opts ...StoredBundleOption) (StoredBundleResult, error) {
	var out StoredBundleResult
	if !c.blobBacked {
		return out, fmt.Errorf("stored bundle: the cache has no blob store")
	}
	if err := context.Cause(ctx); err != nil {
		return out, err
	}
	var o storedBundleOptions
	for _, opt := range opts {
		opt(&o)
	}
	kind := c.graphReader(ctx, workExport)
	out, gaveWay, err := c.storedBundle(kind, roots, nowUnix, held, o, true)
	if err != nil && gaveWay {
		// A write while the build gave way left it with what it can't
		// carry: built again in one hold, as the cache then stands, the
		// bundle is that build's, or its error.
		c.storedBundlesBuiltAgain.Add(1)
		out, _, err = c.storedBundle(kind, roots, nowUnix, held, o, false)
	}
	return out, err
}

// StoredBundlesBuiltAgain counts the bundles StoredBundle built again in one
// hold, as a write while the first build gave way left it with what it
// can't carry (storedBundle).
func (c *Cache) StoredBundlesBuiltAgain() uint64 {
	return c.storedBundlesBuiltAgain.Load()
}

// storedBundle builds StoredBundle's answer, as kind of work: in pieces
// that give way to what waits for egraphMu (readGivingWay), or in one hold.
// Once egraphMu is let go, it derives each held row's recipe and checks the
// bundle by its shape. It reports whether the build gave way: a build that
// did and then fails, whether its walk broke on an entry a write removed
// or the bundle isn't whole, as when a replacement dropped a dependency the
// walk had followed, isn't the cache's answer.
func (c *Cache) storedBundle(kind wcprof.LockHolder, roots []uint64, nowUnix int64, held *HeldBy, opts storedBundleOptions, pieces bool) (StoredBundleResult, bool, error) {
	var out StoredBundleResult
	var frames map[TransferOrdinal]entryFrame
	var err error
	gaveWay := false
	// The lock is let go however the build ends, a panic in it too.
	if pieces {
		func() {
			read := c.readGivingWay(kind, storedBundlePieceHold)
			defer read.done()
			out, frames, err = c.storedBundleLocked(read, roots, nowUnix, held, opts)
			gaveWay = read.yields() > 0
		}()
	} else {
		func() {
			hold := c.egraphMu.RLockAs(kind)
			defer hold.Unlock()
			out, frames, err = c.storedBundleLocked(nil, roots, nowUnix, held, opts)
		}()
	}
	if err != nil || len(out.Bundle.Values) == 0 {
		return out, gaveWay, err
	}
	for i := range out.Bundle.Values {
		value := &out.Bundle.Values[i]
		frame, ok := frames[value.Ordinal]
		if !ok {
			continue
		}
		if value.Held, err = frame.recipeDigest(c); err != nil {
			return StoredBundleResult{}, gaveWay, fmt.Errorf("stored bundle: held entry %d recipe: %w", value.SenderNumber, err)
		}
	}
	if err := validateStoredBundle(out.Bundle, out.stored); err != nil {
		return StoredBundleResult{}, gaveWay, fmt.Errorf("stored bundle: %w", err)
	}
	return out, gaveWay, nil
}

// StoredBundleOption sets how StoredBundle builds a bundle.
type StoredBundleOption func(*storedBundleOptions)

type storedBundleOptions struct {
	alsoRoots func(number uint64) bool
}

// StoredBundleAlsoRoots has StoredBundle carry as roots too the entries it
// carries in full that alsoRoot names, of those it wasn't asked for as
// roots. The bundle is the one StoredBundle builds when asked for those
// entries as roots after the others, in the bundle's order: the same
// records, outputs and calls, each of those entries a root with the expiry
// a root travels with, and a call's input among them no longer a root for
// the call alone (StoredBundleResult.CallInputs). So a caller that needs as
// roots whichever of some entries a bundle carries builds it once, not once
// to find them and again with them. alsoRoot is called under egraphMu, from
// builds that may run at once, so it reads only what doesn't change under
// it.
func StoredBundleAlsoRoots(alsoRoot func(number uint64) bool) StoredBundleOption {
	return func(o *storedBundleOptions) {
		o.alsoRoots = alsoRoot
	}
}

// StoredBundleBuilds counts the bundles StoredBundle has built.
func (c *Cache) StoredBundleBuilds() uint64 {
	return c.storedBundleBuilds.Load()
}

// storedBundlePieceHold is how long a stored bundle's build holds egraphMu
// for reading before it gives way to what waits for it (readGivingWay):
// about as long as a pricing walk's pieces of readPieceSteps steps, which
// the builds of a set file's parts go with. A writer that comes during a
// build waits for at most this and one step of it, and so does every reader
// queued behind that writer. When writers always wait, each piece costs the
// build one writer's hold.
const storedBundlePieceHold = 2 * time.Millisecond

// errStoredBundleMoved ends a build that gave way and then found an entry
// it walked that is no longer the cache's, or no longer has a stored record
// (storedBundleStandsLocked), or a record it copied changed since
// (storedBundleCopiesChangedLocked).
var errStoredBundleMoved = errors.New("stored bundle: an entry the build walked changed while it gave way")

// storedBundleLocked builds StoredBundle's answer under read, a read in
// pieces that holds egraphMu, giving way between the build's steps, or,
// nil, under one hold its caller has taken (storedBundle), with held rows'
// recipes left empty, and returns the call frame of each held row by
// ordinal. Requires egraphMu, by read or by the caller's hold.
func (c *Cache) storedBundleLocked(read *readPieces, roots []uint64, nowUnix int64, held *HeldBy, opts storedBundleOptions) (StoredBundleResult, map[TransferOrdinal]entryFrame, error) {
	var out StoredBundleResult
	// A write while the build gives way changes what it has read: read as
	// the build begins, the position names every such write as one since.
	position := c.writes

	var rootEntries []*sharedResult
	seenRoot := map[sharedResultID]bool{}
	for _, number := range roots {
		res := c.resultsByID[sharedResultID(number)]
		switch {
		case res == nil:
			out.Gone = append(out.Gone, number)
		case res.noValueLocked():
			out.NoValue = append(out.NoValue, number)
		case !seenRoot[res.id]:
			seenRoot[res.id] = true
			rootEntries = append(rootEntries, res)
		}
	}
	if len(rootEntries) == 0 {
		return out, nil, nil
	}
	c.storedBundleBuilds.Add(1)
	build, notWhole, err := c.storedBundleWholeWalkLocked(rootEntries, nowUnix, held, read)
	if err != nil {
		return StoredBundleResult{}, nil, err
	}
	out.NotWhole = notWhole
	if opts.alsoRoots != nil {
		rootEntries = build.alsoRoots(rootEntries, opts.alsoRoots)
	}
	rootEntries = append(rootEntries, build.callRoots...)
	var frames map[TransferOrdinal]entryFrame
	waiting := false
	// A row for each entry, and at least an output for each stored part of
	// those that go in full.
	build.bundle.Values = make([]TransferredValue, 0, len(build.order))
	parts := 0
	for _, res := range build.order {
		if !build.held[res.id] {
			parts += len(res.storedParts)
		}
	}
	if parts > 0 {
		build.bundle.Outputs = make([]TransferredOutput, 0, parts)
		build.donors = make([]uint64, 0, parts)
	}
	// Each entry's record and its outputs are copied in one step, so in one
	// hold: what the record declares and the outputs it has agree. The
	// outputs go in a list of their own, so they are in the order of the
	// entries as ever, and each borrowed part is placed over the whole
	// closure the walk found.
	build.copied = make([]uint64, len(build.order))
	for i, res := range build.order {
		build.step()
		waiting = waiting || res.waitsForTaughtContentLocked()
		if build.held[res.id] {
			ordinal := build.ordinals[res.id]
			build.bundle.Values = append(build.bundle.Values, TransferredValue{Ordinal: ordinal, SenderNumber: uint64(res.id), SenderReplacements: res.replacements, Record: PersistedRecord{ResultID: uint64(res.id)}, ExpiresAtUnix: res.expiresAtUnix})
			if frames == nil {
				frames = map[TransferOrdinal]entryFrame{}
			}
			frames[ordinal] = res.entryFrameLocked()
			out.Held = append(out.Held, uint64(res.id))
			continue
		}
		if build.read.yields() > 0 && !c.storedBundleStandsLocked(res) {
			return StoredBundleResult{}, nil, errStoredBundleMoved
		}
		build.copied[i] = res.transferRevision
		if err := c.storedBundleValueLocked(build, res); err != nil {
			return StoredBundleResult{}, nil, err
		}
		if err := c.storedBundleOutputsLocked(build, res); err != nil {
			return StoredBundleResult{}, nil, err
		}
	}
	if build.read.yields() > 0 && c.storedBundleCopiesChangedLocked(build) {
		return StoredBundleResult{}, nil, errStoredBundleMoved
	}
	if waiting {
		c.taughtContentBundlesWaiting.Add(1)
	}
	for _, res := range rootEntries {
		expiry := res.expiresAtUnix
		if edge, ok := c.persistedEdgesByResult[res.id]; ok {
			expiry = edge.expiresAtUnix
		}
		build.bundle.Roots = append(build.bundle.Roots, TransferredRoot{Ordinal: build.ordinals[res.id], ExpiresAtUnix: expiry})
	}
	out.Bundle, out.Donors, out.stored = build.bundle, build.donors, build.stored
	out.Position = position
	// Those the build carries: a call's input it was asked of may have
	// placed none.
	for id := range build.changed {
		if build.ordinals[id] != 0 && !build.held[id] {
			out.Changed = append(out.Changed, uint64(id))
		}
	}
	slices.Sort(out.Changed)
	for id := range build.partial {
		out.Partial = append(out.Partial, uint64(id))
	}
	slices.Sort(out.Partial)
	out.CallInputs, out.UnplacedCalls = build.callInputs, build.unplacedCalls
	for _, res := range rootEntries {
		out.RootOwners = append(out.RootOwners, build.owners[res.id])
	}
	return out, frames, nil
}

// storedBundleStandsLocked reports whether res, an entry the build carries
// in full, can be copied now that the build has given way since it walked
// res: res is still the cache's entry, with a stored record. Its record is
// copied as it stands, with what it names as it now stands. A write while
// the build gave way may have changed what res names, beyond the rows the
// walk placed or leaving one of them with nothing that names it: the
// bundle's check of its shape after the build, which every row's
// dependencies, outputs and place in the roots' closure must pass, finds
// that (storedBundle). Requires egraphMu.
func (c *Cache) storedBundleStandsLocked(res *sharedResult) bool {
	return c.resultsByID[res.id] == res && !res.noValueLocked() && res.persistedEnvelope != nil
}

// storedBundleCopiesChangedLocked reports whether a write while the build
// gave way changed the record or value of an entry the build had already
// copied in full: a merge that replaced it in place, or a prune that dropped
// its value and a merge that filled it again, each of which moves the
// entry's transfer revision. A record copied after it may name the entry
// for its new value, as a part stored meanwhile binds a service to it, and
// the bundle would carry the old one. It is asked once every record is
// copied, in the build's last hold, of each entry's revision as the build
// copied it. Requires egraphMu.
func (c *Cache) storedBundleCopiesChangedLocked(build *storedBundleBuild) bool {
	for i, res := range build.order {
		if !build.held[res.id] && (c.resultsByID[res.id] != res || res.transferRevision != build.copied[i]) {
			return true
		}
	}
	return false
}

// storedBundleWalkLocked walks the closures of a stored bundle's roots into
// a new build under read (storedBundleLocked), root by root, as StoredSizes
// prices them: each root's closure, then the calls kept on what it added,
// with their inputs' closures. The entries of notWhole aren't held. Requires
// egraphMu.
func (c *Cache) storedBundleWalkLocked(rootEntries []*sharedResult, nowUnix int64, held *HeldBy, notWhole map[sharedResultID]bool, read *readPieces) (*storedBundleBuild, error) {
	seenRoot := make(map[sharedResultID]bool, len(rootEntries))
	for _, res := range rootEntries {
		seenRoot[res.id] = true
	}
	build := &storedBundleBuild{now: nowUnix, read: read, ordinals: map[sharedResultID]TransferOrdinal{}, heldBy: held, terms: newNamedTerms(held, read), notWhole: notWhole, held: map[sharedResultID]bool{},
		owners: map[sharedResultID]int{}, ordinary: map[sharedResultID]bool{}, rootSeen: seenRoot, passedSeen: map[sharedResultID]bool{}}
	build.bundle.Version = ValueBundleVersion
	if c.identity.ID != "" {
		build.bundle.SenderCache = c.identity.String()
	}
	visiting := map[sharedResultID]bool{}
	for i, res := range rootEntries {
		build.current = i
		build.part = held.partLocked(res.id)
		start, passedStart := len(build.order), len(build.passed)
		if err := c.storedBundleVisitLocked(build, res, visiting); err != nil {
			return nil, err
		}
		for _, entry := range build.order[start:] {
			build.ordinary[entry.id] = true
		}
		if err := c.storedBundleCallsLocked(build, start, passedStart); err != nil {
			return nil, fmt.Errorf("stored bundle: %w", err)
		}
	}
	return build, nil
}

// storedBundleWholeWalkLocked walks the roots' closures into a build
// (storedBundleWalkLocked) and, with held.Whole, walks them again while the
// build holds a held row the recipient doesn't hold whole, which then goes
// in full, as a caller building again would walk it. It returns the last
// build and those rows, in the order found. Each held row's check is a step
// of read. Requires egraphMu.
func (c *Cache) storedBundleWholeWalkLocked(rootEntries []*sharedResult, nowUnix int64, held *HeldBy, read *readPieces) (*storedBundleBuild, []uint64, error) {
	build, err := c.storedBundleWalkLocked(rootEntries, nowUnix, held, nil, read)
	if err != nil || held == nil || !held.Whole {
		return build, nil, err
	}
	whole := &wholeHolds{cache: held.Cache, byFile: held.ByFile, read: read, known: map[uint64]bool{}}
	var all []uint64
	var notWhole map[sharedResultID]bool
	for {
		var found []uint64
		for _, res := range build.order {
			if !build.held[res.id] {
				continue
			}
			build.step()
			if !c.holdsWholeLocked(whole, res) {
				found = append(found, uint64(res.id))
			}
		}
		if len(found) == 0 {
			return build, all, nil
		}
		if notWhole == nil {
			notWhole = map[sharedResultID]bool{}
		}
		for _, number := range found {
			notWhole[sharedResultID(number)] = true
		}
		all = append(all, found...)
		if build, err = c.storedBundleWalkLocked(rootEntries, nowUnix, held, notWhole, read); err != nil {
			return nil, nil, err
		}
	}
}

// wholeHolds is what a build has found of which holdings of one engine
// cache have closures it holds whole (holdsWholeLocked): known has a
// holding's answer once its whole closure was read, since the build's read
// last let egraphMu go, yields times: holdings change only under egraphMu
// held for writing.
type wholeHolds struct {
	cache  CacheID
	byFile func(number uint64) bool
	read   *readPieces
	yields int
	known  map[uint64]bool
}

// holdsWholeLocked reports whether no holding of whole's cache on res has a
// closure, over that cache's holdings' dependencies, that names a
// dependency no holding of the cache has and the recipient doesn't hold by
// file (HeldBy.Whole). Requires egraphMu.
func (c *Cache) holdsWholeLocked(whole *wholeHolds, res *sharedResult) bool {
	if yields := whole.read.yields(); yields != whole.yields {
		whole.known, whole.yields = map[uint64]bool{}, yields
	}
	for _, ref := range res.cacheHolderRefsLocked(whole.cache) {
		if unknown, _ := c.unknownBelowLocked(whole, ref.key.Number, map[uint64]bool{}); unknown {
			return false
		}
	}
	return true
}

// unknownBelowLocked reports whether the closure of whole's cache's holding
// numbered number names a dependency no holding of the cache has, walking
// its dependencies that are holdings, each once a call (reached), and
// whether the answer is whole. A holding reached again before its answer is
// known adds nothing to the walk that reaches it but leaves that walk's
// false answer partial, as a cycle of holdings can for a while; known keeps
// only whole answers. A dependency with no holding names nothing below it,
// and one the recipient holds by file (HeldBy.ByFile) is whole. Requires
// egraphMu.
func (c *Cache) unknownBelowLocked(whole *wholeHolds, number uint64, reached map[uint64]bool) (unknown, final bool) {
	if unknown, ok := whole.known[number]; ok {
		return unknown, true
	}
	if reached[number] {
		return false, false
	}
	reached[number] = true
	_, h := c.holdingLocked(HolderKey{Cache: whole.cache, Number: number})
	if h == nil {
		whole.known[number] = false
		return false, true
	}
	unknown, final = slices.ContainsFunc(h.unknownDepsLocked(), func(dep uint64) bool {
		return whole.byFile == nil || !whole.byFile(dep)
	}), true
	for _, dep := range h.deps {
		if unknown {
			break
		}
		var depFinal bool
		unknown, depFinal = c.unknownBelowLocked(whole, dep, reached)
		final = final && depFinal
	}
	if unknown || final {
		whole.known[number] = unknown
	}
	return unknown, unknown || final
}

// storedBundleBuild is a stored bundle under construction: the closure in
// dependency order, each entry's ordinal, and the outputs' storing entries.
type storedBundleBuild struct {
	now int64
	// read is the build's read in pieces, which gives way to what waits for
	// egraphMu between the build's steps (step), or nil for a build in one
	// hold.
	read     *readPieces
	order    []*sharedResult
	ordinals map[sharedResultID]TransferOrdinal
	bundle   ValueBundle
	donors   []uint64
	// heldBy says which entries the recipient holds, but those of notWhole
	// (HeldBy.Whole), and held are the closure's entries that become held
	// rows.
	heldBy *HeldBy
	// terms is the build's view of the recipient's named terms, under the
	// build's one hold (newNamedTerms).
	terms    *namedTerms
	notWhole map[sharedResultID]bool
	held     map[sharedResultID]bool
	// changed are the entries heldBy's Also names that it doesn't hold, as
	// a write changed them since the position Also gives
	// (heldOrChangedLocked).
	changed map[sharedResultID]bool
	// rootSeen are the roots' entries, and callRoots the entries added as
	// roots for the inputs of calls the bundle sends, callInputs their
	// numbers, and unplacedCalls the terms it sends with an input no entry
	// places (storedBundleCallsLocked).
	rootSeen      map[sharedResultID]bool
	callRoots     []*sharedResult
	callInputs    []uint64
	unplacedCalls int
	// partial are the entries whose record the build carries without
	// something a later build could carry: a kept call it sends with an input
	// no entry places (storedBundleCallsLocked), or a part of its class it couldn't place
	// (storedBundleOutputsLocked).
	partial map[sharedResultID]bool
	// classDonors are, by class root, the lowest-numbered unexpired entry of
	// the class storing each part key (classDonorsLocked), each class read
	// once since the build's read last let egraphMu go, donorYields times.
	classDonors map[eqClassID]map[string]*sharedResult
	donorYields int
	// owners has, for each entry the build added, the index of the root it
	// was asked for that added it, or whose call's input it is (current, as
	// it's added); ordinary are those the roots' closures added, not their
	// calls' inputs.
	owners   map[sharedResultID]int
	current  int
	ordinary map[sharedResultID]bool
	// passed are the entries the recipient holds that the build went
	// through (HeldBy.Through), and those it reached below them, in the
	// order it reached them, each in passedSeen: one a record or a call
	// names goes as a held row (nameLocked). part marks the root the build walks as a part of
	// another root's merge (HeldBy.Parts).
	passed     []*sharedResult
	passedSeen map[sharedResultID]bool
	part       bool
	// copied has, by place in order, the transfer revision of each entry
	// the build copied in full as it copied it
	// (storedBundleCopiesChangedLocked).
	copied []uint64
	// stored has, by ordinal, the declared parts of each value the build
	// carries compressed (addStoredValue).
	stored map[uint64][]declaredPart
	// listed has the place of each stored layer the bundle's outputs name in
	// its list of layers (listLayer), and listedByKey the places of the
	// layers listed under each key (storedLayer.key).
	listed      map[*storedLayer]int
	listedByKey map[uint64][]int
	// readPlans are the steps of the plans the records the build carries read
	// by, each decompressed once (keptRead.transferred).
	readPlans map[digest.Digest]json.RawMessage
}

// step is a step of the build's read (readPieces.step): between two of them
// the build may give way to what waits for egraphMu. A build in one hold
// takes none. Requires egraphMu.
func (build *storedBundleBuild) step() {
	if build.read != nil {
		build.read.step()
	}
}

// listLayer returns the place of a stored layer in the bundle's list of
// layers (ValueBundle.Layers), listing it if it isn't yet. The bundle lists
// each layer once, as the wire does (ShareChainLayers): each output names
// its chain's layers by place, and none carries a copy of them. The wire
// tells layers apart by their encoding, and the cache by reflect.DeepEqual,
// so the cache can hold apart two layers that encode alike, as one whose
// annotations are an empty map and one with none: such layers share a key,
// and are listed once. The listed layer is a copy of the cache's.
func (build *storedBundleBuild) listLayer(layer *storedLayer) int {
	if place, ok := build.listed[layer]; ok {
		return place
	}
	if build.listed == nil {
		build.listed, build.listedByKey = map[*storedLayer]int{}, map[uint64][]int{}
	}
	place := -1
	if alike := build.listedByKey[layer.key]; len(alike) > 0 {
		if encoded := storedLayerEncoding(layer.layer, layer.pack); encoded != nil {
			for _, other := range alike {
				listed := build.bundle.Layers[other]
				if bytes.Equal(encoded, storedLayerEncoding(listed.Layer, listed.Pack)) {
					place = other
					break
				}
			}
		}
	}
	if place < 0 {
		place = len(build.bundle.Layers)
		build.bundle.Layers = append(build.bundle.Layers, BundleLayer{Layer: cloneExportLayer(layer.layer), Pack: layer.pack})
		build.listedByKey[layer.key] = append(build.listedByKey[layer.key], place)
	}
	build.listed[layer] = place
	return place
}

// alsoRoots returns the roots asked for, rootEntries, with the entries the
// build carries in full that alsoRoot names added after them, in the build's
// order (StoredBundleAlsoRoots), and takes those out of the build's call
// roots: a walk with them as roots would have seen each as a root before
// its call's input, and added no call root for it. Nothing else of the
// build differs from that walk's: its order, its ordinals and each entry's
// owner are the same. Requires egraphMu.
func (build *storedBundleBuild) alsoRoots(rootEntries []*sharedResult, alsoRoot func(uint64) bool) []*sharedResult {
	asked := make(map[sharedResultID]bool, len(rootEntries))
	for _, res := range rootEntries {
		asked[res.id] = true
	}
	added := map[sharedResultID]bool{}
	for _, res := range build.order {
		if build.held[res.id] || asked[res.id] || !alsoRoot(uint64(res.id)) {
			continue
		}
		added[res.id] = true
		rootEntries = append(rootEntries, res)
	}
	if len(added) == 0 {
		return rootEntries
	}
	var callRoots []*sharedResult
	var callInputs []uint64
	for i, res := range build.callRoots {
		if !added[res.id] {
			callRoots = append(callRoots, res)
			callInputs = append(callInputs, build.callInputs[i])
		}
	}
	build.callRoots, build.callInputs = callRoots, callInputs
	return rootEntries
}

// holdsLocked reports whether the recipient holds res, as heldBy says,
// unless notWhole names it, and notes res changed when a write alone keeps
// heldBy from holding it. Requires egraphMu.
func (build *storedBundleBuild) holdsLocked(res *sharedResult) bool {
	if build.notWhole[res.id] {
		return false
	}
	held, changed := build.heldBy.heldOrChangedLocked(res, build.now)
	if changed {
		if build.changed == nil {
			build.changed = map[sharedResultID]bool{}
		}
		build.changed[res.id] = true
	}
	return held
}

// storedBundlePassLocked goes through res, an entry the recipient holds
// that the build goes through (HeldBy.Through), for the calls kept on it
// and below it (storedBundleCallsLocked): res stands for its closure, as a
// held row does. Of its dependencies, those the recipient holds are
// reached, each with no row until a record or a call names it
// (nameLocked), for the calls kept on them; the build goes on below those
// it goes through, and stops at the others, as it stops at a held row.
// Requires egraphMu.
func (build *storedBundleBuild) storedBundlePassLocked(c *Cache, res *sharedResult) {
	build.step()
	build.passedSeen[res.id] = true
	build.passed = append(build.passed, res)
	for _, id := range storedClosureChildrenLocked(res) {
		child := c.resultsByID[id]
		if child == nil || build.ordinals[id] != 0 || build.passedSeen[id] || !build.holdsLocked(child) {
			continue
		}
		if build.heldBy.throughLocked(child) {
			build.storedBundlePassLocked(c, child)
			continue
		}
		build.passedSeen[id] = true
		build.passed = append(build.passed, child)
	}
}

// nameLocked gives res, an entry the build reached through what it goes
// through (storedBundlePassLocked) with no row, a held row the first time a
// record that depends on it, or a call, as its value or an input, names it. A row only a call names is reached by no
// root's closure, so the recipient reads it for the call alone, as it does
// a held input's (TransferredCall). Requires egraphMu.
func (build *storedBundleBuild) nameLocked(res *sharedResult) {
	if !build.passedSeen[res.id] || build.ordinals[res.id] != 0 {
		return
	}
	build.held[res.id] = true
	build.order = append(build.order, res)
	build.ordinals[res.id] = TransferOrdinal(len(build.order))
	build.owners[res.id] = build.current
}

// relocate rewrites a reference to an entry of the closure to its ordinal.
func (build *storedBundleBuild) relocate(ref *PersistedRef) error {
	if ref.RecipeID != nil || ref.ResultID == 0 {
		return nil
	}
	ordinal := build.ordinals[sharedResultID(ref.ResultID)]
	if ordinal == 0 {
		return fmt.Errorf("stored bundle: reference to entry %d outside the closure", ref.ResultID)
	}
	ref.ResultID = uint64(ordinal)
	return nil
}

// storedBundleVisitLocked adds res's closure to the build in dependency
// order: its dependencies, and the entries its own stored parts' owners and
// services name, before it. An entry the recipient holds is added alone, as
// a held row; the build goes through one HeldBy.Through names for the
// calls kept below it (storedBundlePassLocked). Each entry it visits is a
// step of the build's read: what it read of res before giving way below it
// is checked as res is copied (storedBundleStandsLocked). Requires egraphMu.
func (c *Cache) storedBundleVisitLocked(build *storedBundleBuild, res *sharedResult, visiting map[sharedResultID]bool) error {
	if build.ordinals[res.id] != 0 {
		return nil
	}
	build.step()
	if build.passedSeen[res.id] {
		// Gone through with no row, it is reached from a record now, which
		// names its held row.
		build.nameLocked(res)
		return nil
	}
	if visiting[res.id] {
		return fmt.Errorf("stored bundle: dependency cycle through entry %d", res.id)
	}
	if build.holdsLocked(res) {
		build.held[res.id] = true
		build.order = append(build.order, res)
		build.ordinals[res.id] = TransferOrdinal(len(build.order))
		build.owners[res.id] = build.current
		if build.heldBy.throughLocked(res) {
			build.storedBundlePassLocked(c, res)
		}
		return nil
	}
	if res.noValueLocked() || res.persistedEnvelope == nil {
		return fmt.Errorf("stored bundle: entry %d in the closure has no stored record", res.id)
	}
	visiting[res.id] = true
	for _, id := range storedClosureChildrenLocked(res) {
		child := c.resultsByID[id]
		if child == nil {
			return fmt.Errorf("stored bundle: entry %d names missing entry %d", res.id, id)
		}
		if err := c.storedBundleVisitLocked(build, child, visiting); err != nil {
			return err
		}
	}
	delete(visiting, res.id)
	build.order = append(build.order, res)
	build.ordinals[res.id] = TransferOrdinal(len(build.order))
	build.owners[res.id] = build.current
	return nil
}

// storedClosureChildrenLocked returns what a stored bundle walks below res,
// sorted: its dependencies, and the entries its own stored parts' owners and
// services name. Requires egraphMu.
func storedClosureChildrenLocked(res *sharedResult) []sharedResultID {
	var children []sharedResultID
	for _, dep := range res.deps {
		children = append(children, dep)
	}
	for _, part := range res.storedParts {
		for _, dep := range part.held.Owner.DependencyIDs {
			children = append(children, sharedResultID(dep))
		}
		for _, service := range part.held.Value.Services {
			children = append(children, sharedResultID(service.ServiceResultID))
		}
	}
	slices.Sort(children)
	return slices.Compact(children)
}

// storedBundleValueLocked copies res's stored record into the build,
// normalized for transfer, as stored, with the records the Cloud keeps of what
// the calls that made it read (Cache.keptReads), beside it. A row the bundle
// carries as a held row has none (storedBundleLocked). Requires egraphMu.
func (c *Cache) storedBundleValueLocked(build *storedBundleBuild, res *sharedResult) error {
	if err := c.storedBundleRecordLocked(build, res); err != nil {
		return err
	}
	build.bundle.Values[len(build.bundle.Values)-1].Reads = build.transferredKeptReads(c.keptReads[res.id])
	return nil
}

// storedBundleRecordLocked adds res's stored record to the build, without the
// records of what the calls that made it read. Requires egraphMu.
func (c *Cache) storedBundleRecordLocked(build *storedBundleBuild, res *sharedResult) error {
	if body := res.stored; body != nil {
		// A body goes as it is held, compressed, and the bundle's encoding
		// writes it out (TransferredValue.MarshalJSON), with the entry's
		// parts of it.
		refs, parts, complete := body.refs.all(), res.partFacts.declaredParts(), res.partFacts.completeParts()
		if build.stored == nil {
			build.stored = map[uint64][]declaredPart{}
		}
		build.stored[uint64(build.ordinals[res.id])] = parts
		if frame := body.frame(); frame != nil {
			// So does the frame it holds, which is its transfer form.
			if err := build.addStoredValue(res, PersistedRecord{ResultID: uint64(res.id)}, body, refs, transferredRecordParts(parts, complete)); err != nil {
				return err
			}
			value := &build.bundle.Values[len(build.bundle.Values)-1]
			value.storedCall, value.storedCallBytes = frame, int64(body.frameBytes)
			return nil
		}
		call, err := normalizeTransferCall(res.loadResultCall())
		if err != nil {
			return fmt.Errorf("stored bundle: entry %d: %w", res.id, err)
		}
		return build.addStoredValue(res, PersistedRecord{ResultID: uint64(res.id), Call: call}, body, refs, transferredRecordParts(parts, complete))
	}
	kept, err := c.storedTransferLocked(res)
	if err != nil {
		return fmt.Errorf("stored bundle: entry %d: %w", res.id, err)
	}
	// The record goes as stored, naming itself and its references by the
	// Cloud's entry numbers, which the receiver maps (transferSenderNumbers):
	// nothing in it is decoded or rewritten. The bundle is its caller's to
	// change, so it carries a plain copy.
	rec := kept.record
	if rec.Envelope, err = clonePersistedEnvelope(rec.Envelope); err != nil {
		return fmt.Errorf("stored bundle: entry %d: %w", res.id, err)
	}
	rec.Call = rec.Call.clone()
	return build.addStoredValue(res, rec, nil, slices.Values(kept.refs), transferredRecordParts(kept.parts, kept.complete))
}

// transferredRecordParts are a stored record's parts as a bundle carries
// them (TransferredValue.Parts): those it proves complete and those it
// declares absent or pending, each sorted by its key.
func transferredRecordParts(declared []declaredPart, complete *partKeySet) *TransferredRecordParts {
	parts := &TransferredRecordParts{Complete: complete.addresses()}
	sorted := slices.Clone(declared)
	slices.SortStableFunc(sorted, func(a, b declaredPart) int { return strings.Compare(a.key, b.key) })
	for _, part := range sorted {
		parts.Declared = append(parts.Declared, TransferredDeclaredPart{Address: part.address, State: part.state, Kind: part.kind})
	}
	return parts
}

// addStoredValue adds res's record to the build, with its envelope as body
// holds it, compressed, when it is held so (nil when it is not), and its
// parts. The bundle is validated by shape (validateStoredBundle), so each
// reference is checked against the record's dependencies here, from what
// normalizing the record found it names (refs). Requires egraphMu.
func (build *storedBundleBuild) addStoredValue(res *sharedResult, rec PersistedRecord, body *storedBody, refs iter.Seq[uint64], parts *TransferredRecordParts) error {
	for ref := range refs {
		if !res.deps.has(sharedResultID(ref)) {
			return fmt.Errorf("stored bundle: entry %d: reference to %d is not a direct dependency", res.id, ref)
		}
	}
	value := TransferredValue{Ordinal: build.ordinals[res.id], SenderNumber: uint64(res.id), SenderReplacements: res.replacements, SenderStamp: res.changedAt, Record: rec, ExpiresAtUnix: res.expiresAtUnix, Parts: parts}
	if body != nil {
		value.storedEnvelope, value.storedEnvelopeBytes = body.envelope(), int64(body.envelopeBytes)
	}
	// Only the Cloud's records name a run (sharedResult.run).
	if res.run != nil {
		value.served = &servedRun{run: *res.run, ran: res.runRan, known: true}
	}
	for _, dep := range res.deps {
		value.DependencyIDs = append(value.DependencyIDs, uint64(build.ordinals[dep]))
	}
	slices.Sort(value.DependencyIDs)
	build.bundle.Values = append(build.bundle.Values, value)
	return nil
}

// validateStoredBundle checks a stored bundle by its shape
// (validateValueBundleShape): every check of the bundle as a whole, and of
// each record without its payloads, a record it carries compressed by its
// call and declared parts (checkValueBundle's stored). The rest of a record's
// checks are made as the bundle is built: its payloads are validated by
// their codecs and its outputs mapped once for each of its versions, when it
// is normalized (normalizeStoredTransfer) or compressed (newStoredBody), and
// each reference is checked against its dependencies (addStoredValue).
func validateStoredBundle(bundle ValueBundle, stored map[uint64][]declaredPart) error {
	_, err := checkValueBundle(bundle, true, stored, nil)
	return err
}

// storedTransferRecord is an entry's stored record normalized for transfer,
// without offers, and the envelope and call it was normalized from.
type storedTransferRecord struct {
	envelope *PersistedResultEnvelope
	call     *ResultCall
	record   PersistedRecord
	// refs are the entries the record's child and call references name,
	// which a bundle checks against the entry's dependencies, and parts the
	// parts it declares absent or pending.
	refs  []uint64
	parts []declaredPart
	// complete are the parts the record proves complete
	// (storedBody.complete).
	complete *partKeySet
	// size is the entry's value's encoded size in a bundle, once StoredSizes
	// has measured it (measureStoredValue), with what else it read.
	size atomic.Pointer[storedValueSize]
}

// storedValueSize is a measured value size, and the entry's dependency
// revision, replacement count and expiry it was measured at: a value carries
// its dependencies, which a stored part can add to without replacing the
// record, and the other two.
type storedValueSize struct {
	// call is the frame measured with a compressed record (storedBody),
	// whose decoded call can be replaced while its body stays; nil for a
	// body that holds its frame, which is replaced with the body.
	call               *ResultCall
	dependencyRevision uint64
	replacements       uint64
	expiresAtUnix      int64
	bytes              int64
}

// storedTransferRecordLocked returns res's stored record normalized for
// transfer, without offers, and checked as validateStoredBundle relies on.
// Normalizing reads only the record's envelope and
// call, which the cache replaces and never changes in place, so the entry
// keeps the result with them and normalizes again once either is replaced.
// The kept record holds both, so neither can be freed and another take its
// address while it is kept. The result is shared: callers copy what they
// change. Requires egraphMu.
func (c *Cache) storedTransferRecordLocked(res *sharedResult) (PersistedRecord, error) {
	kept, err := c.storedTransferLocked(res)
	if err != nil {
		return PersistedRecord{}, err
	}
	return kept.record, nil
}

// storedTransferLocked is storedTransferRecordLocked's kept record whole,
// with the references it names. Requires egraphMu.
func (c *Cache) storedTransferLocked(res *sharedResult) (*storedTransferRecord, error) {
	normalized, err := normalizeStoredTransfer(res, res.persistedEnvelope, res.loadResultCall())
	if err != nil {
		return nil, err
	}
	if c.testStoredTransferNormalized != nil {
		c.testStoredTransferNormalized()
	}
	return keepStoredTransfer(res, normalized), nil
}

// keepStoredTransfer keeps normalized as res's transfer record and returns
// it, unless a record of the same envelope and call is kept already, which it
// returns instead: readers normalize at once under egraphMu.RLock, and a
// record kept first, with its measured size (StoredSizes), stays the one kept.
// The caller has checked, under egraphMu, that the envelope and call are
// res's.
func keepStoredTransfer(res *sharedResult, normalized *storedTransferRecord) *storedTransferRecord {
	for {
		kept := res.storedTransfer.Load()
		if kept != nil && kept.envelope == normalized.envelope && kept.call == normalized.call {
			return kept
		}
		if res.storedTransfer.CompareAndSwap(kept, normalized) {
			return normalized
		}
	}
}

// normalizeStoredTransfer returns res's transfer record of env and call: the
// kept one if it is of them, or a new one, normalized and not kept. It reads
// only env and call, which the cache replaces and never changes in place, so
// it needs no lock: a caller that read them under egraphMu can normalize
// after releasing it, and keeps the record (keepStoredTransfer) under
// egraphMu again only if they are still the entry's (StoredSizes'
// publishStoredSizes).
func normalizeStoredTransfer(res *sharedResult, env *PersistedResultEnvelope, call *ResultCall) (*storedTransferRecord, error) {
	if kept := res.storedTransfer.Load(); kept != nil && kept.envelope == env && kept.call == call {
		return kept, nil
	}
	rec, refs, err := normalizeTransferRecordRefs(PersistedRecord{ResultID: uint64(res.id), Envelope: *env, Call: call})
	if err != nil {
		return nil, err
	}
	rec.Envelope.PendingOffers = nil
	// A build validates its bundle by shape, so the record's payloads are
	// checked by their codecs, its outputs mapped and its complete parts
	// described, here, each from one decode of each payload.
	memos := payloadMemos{}
	if err := validateMemoTransferPayloads(rec, memos); err != nil {
		return nil, err
	}
	outputs, err := mapMemoTransferredOutputs(rec, memos)
	if err != nil {
		return nil, err
	}
	for _, output := range outputs {
		if _, err := partAddressKey(output.Address); err != nil {
			return nil, err
		}
	}
	parts, err := declaredPartsOf(outputs)
	if err != nil {
		return nil, err
	}
	complete := sharedPartKeys(memoRecordCompletePartKeys(rec, memos))
	return &storedTransferRecord{envelope: env, call: call, record: rec, refs: refs, parts: parts, complete: complete}, nil
}

// storedBundleOutputsLocked adds res's outputs to the build: its own stored
// parts, then the declared pending parts it borrows from its class through
// the placement rule. Requires egraphMu.
func (c *Cache) storedBundleOutputsLocked(build *storedBundleBuild, res *sharedResult) error {
	for _, part := range res.storedParts {
		if err := build.addOutput(res, part.heldOffer(), part.layers, res.id); err != nil {
			return err
		}
	}
	for _, part := range res.declaredPartsLocked() {
		key := part.key
		if part.state != "pending" {
			continue
		}
		if res.storedParts.has(key) {
			continue
		}
		donor, part := c.storedPartDonorLocked(build, res, key)
		if donor == nil {
			continue
		}
		placed, ok := placeOwnedPart(part.heldOffer(), func(service uint64) (uint64, bool) {
			row := c.closureRowOfClassLocked(sharedResultID(service), build.ordinals)
			return uint64(row), row != 0
		})
		if !ok {
			build.markPartial(res)
			continue
		}
		if err := build.addOutput(res, placed, part.layers, donor.id); err != nil {
			return err
		}
	}
	return nil
}

// markPartial records that the build carries res's record without
// something a later build could carry (StoredBundleResult.Partial).
func (build *storedBundleBuild) markPartial(res *sharedResult) {
	if build.partial == nil {
		build.partial = map[sharedResultID]bool{}
	}
	build.partial[res.id] = true
}

// addOutput adds a part of res to the bundle, relocated to ordinals and
// without addresses, with donor as its storing entry. The part's chain has
// no layers: the output names the layers by their place in the bundle's
// list (listLayer).
func (build *storedBundleBuild) addOutput(res *sharedResult, part PersistedPartOffer, layers []*storedLayer, donor sharedResultID) error {
	part.Chain.Layers, part.Chain.Addresses, part.Chain.RenewalKey = nil, nil, ""
	if err := visitPersistedPartOffer(&part, nil, build.relocate); err != nil {
		return fmt.Errorf("stored bundle: entry %d part: %w", res.id, err)
	}
	places := make([]int, len(layers))
	for i, layer := range layers {
		places[i] = build.listLayer(layer)
	}
	build.bundle.Outputs = append(build.bundle.Outputs, TransferredOutput{Ordinal: build.ordinals[res.id], Address: part.Address, State: "completed", Value: &part.Value, Chain: &part.Chain, Owner: &part.Owner, Layers: places})
	build.donors = append(build.donors, uint64(donor))
	return nil
}

// storedPartDonorLocked returns the unexpired entry of res's class with the
// lowest number that stores the part, and the part. res stores none under
// key (storedBundleOutputsLocked asks only then), so the entry is another.
// Requires egraphMu, by the build's hold.
func (c *Cache) storedPartDonorLocked(build *storedBundleBuild, res *sharedResult, key string) (*sharedResult, storedPart) {
	var best *sharedResult
	for root := range c.outputEqClassRootsLocked(res.id) {
		if donor := c.classDonorsLocked(build, root)[key]; donor != nil && (best == nil || donor.id < best.id) {
			best = donor
		}
	}
	if best == nil {
		return nil, storedPart{}
	}
	part, _ := best.storedParts.find(key)
	return best, part
}

// classDonorsLocked returns, for each part key an unexpired entry of the
// class root stores, the lowest-numbered such entry, at the build's clock.
// A class's entries, what each stores and the build's clock don't change
// while the build holds egraphMu, so the class is read once in each hold of
// a build, however many of its entries borrow a part: a bundle can carry
// thousands of entries of one class. Requires egraphMu, by the build's hold.
func (c *Cache) classDonorsLocked(build *storedBundleBuild, root eqClassID) map[string]*sharedResult {
	if yields := build.read.yields(); yields != build.donorYields {
		build.classDonors, build.donorYields = nil, yields
	}
	if donors, ok := build.classDonors[root]; ok {
		return donors
	}
	if c.testDonorClassRead != nil {
		c.testDonorClassRead()
	}
	donors := map[string]*sharedResult{}
	for id := range c.outputEqClassResults.All(root) {
		member := c.resultsByID[id]
		if member == nil || c.resultExpiredAtLocked(member, build.now) {
			continue
		}
		for _, part := range member.storedParts {
			if donor := donors[part.key]; donor == nil || member.id < donor.id {
				donors[part.key] = member
			}
		}
	}
	if build.classDonors == nil {
		build.classDonors = map[eqClassID]map[string]*sharedResult{}
	}
	build.classDonors[root] = donors
	return donors
}

// closureRowOfClassLocked maps a service entry to a row of the closure of
// the same class, the lowest number first: the entry itself, if the closure
// holds it, or another entry of its class. It returns 0 when the closure
// holds none; the entry numbers in the returned part are relocated to
// ordinals afterwards. Requires egraphMu.
func (c *Cache) closureRowOfClassLocked(service sharedResultID, ordinals map[sharedResultID]TransferOrdinal) sharedResultID {
	if ordinals[service] != 0 {
		return service
	}
	if c.resultsByID[service] == nil {
		return 0
	}
	var best sharedResultID
	for root := range c.outputEqClassRootsLocked(service) {
		for id := range c.outputEqClassResults.All(root) {
			if ordinals[id] != 0 && (best == 0 || id < best) {
				best = id
			}
		}
	}
	return best
}
