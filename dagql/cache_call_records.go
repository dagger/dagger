package dagql

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/dagql/call/callpbv1"
	persistdb "github.com/dagger/dagger/dagql/persistdb"
	"github.com/opencontainers/go-digest"
)

// A call that returns an existing entry, such as a module function returning
// a container its body built, makes no entry of its own: the cache that runs
// it teaches the entry the call's recipe digest and term
// (indexWaitResultInEgraphLocked). A record carries only its entry's own call,
// so another engine that gets the entry wouldn't know the call returned it.
//
// The Cloud derives the identity of a call its engines' spans report returning
// one of its entries, from the call as the span encodes it (decodeKeptCall),
// and keeps the identity on that entry, one call of each term
// (keepTermCallLocked). StoredBundle sends the calls with the entry, each
// naming its inputs by digests of their classes (TransferredCall). The
// receiving engine teaches each identity onto the entry
// (teachCallIdentityLocked), as its own cache would have when the call
// completed, which knows the call's inputs by their digests alone: a
// call brings no record of an input. A call no other session can ever match
// (ResultCall.onlyItsSessionMatches), such as one keyed to the client that
// made it, isn't kept: no receiving engine could use it.

// An entry keeps at most maxKeptCallsPerEntry calls. A call past it takes the
// place of the one a span reported longest ago: a call with a commit or a
// branch in its arguments is new on every push, and no engine asks for the old
// ones again, while a call an engine still makes, or hits, is reported again.
// The records of what the calls read are not a call's but the entry's
// (entryCalls.reads), so they outlast a call that is dropped.
const maxKeptCallsPerEntry = 4000

// keptCall is a call the Cloud keeps on the entry it returned: its identity.
type keptCall struct {
	id callIdentity
	// saved is the identity as the Cloud's store holds it (savedCall), and
	// size what the call adds to a bundle's message but for the places of its
	// inputs' lists and its reads (storedCallSize). Both are made once, with
	// no lock held.
	saved string
	size  int64
	// reported is when a span last reported the call, in Unix nanoseconds.
	// Guarded by egraphMu. Persisted.
	reported int64
}

// keptCallRow is what of a saved call fingerprints it: a report of it changes
// the fingerprint once an hour (reportedLocked).
type keptCallRow struct {
	ResultID      int64
	RequestDigest string
	Call          string
	Hour          int64
}

func keptCallRowOf(row persistdb.MirrorResultCall) keptCallRow {
	return keptCallRow{ResultID: row.ResultID, RequestDigest: row.RequestDigest, Call: row.Call, Hour: reportedHour(row.Reported)}
}

// savedCall is a kept call as the Cloud's store holds it, under its recipe
// (result_calls).
type savedCall struct {
	Field  string             `json:"field,omitempty"`
	Self   digest.Digest      `json:"self"`
	Inputs []digest.Digest    `json:"inputs,omitempty"`
	Extras []call.ExtraDigest `json:"extras,omitempty"`
}

// newIdentifiedCall is the call of identity id, as the Cloud keeps it.
func newIdentifiedCall(id callIdentity) (*keptCall, error) {
	saved, err := json.Marshal(savedCall{Field: id.field, Self: id.self, Inputs: id.inputs, Extras: id.extras})
	if err != nil {
		return nil, fmt.Errorf("call %s: %w", id.recipe, err)
	}
	sent, err := json.Marshal(id.transferred(storedWireReference))
	if err != nil {
		return nil, fmt.Errorf("call %s: %w", id.recipe, err)
	}
	// The one byte more is the separator before the next call.
	return &keptCall{id: id, saved: string(saved), size: int64(len(sent)) + 1}, nil
}

// loadKeptCall is the call a store holds under recipe (savedCall).
func loadKeptCall(saved string, recipe digest.Digest) (*keptCall, error) {
	var stored savedCall
	if err := json.Unmarshal([]byte(saved), &stored); err != nil {
		return nil, fmt.Errorf("call %s: %w", recipe, err)
	}
	return newIdentifiedCall(callIdentity{field: stored.Field, recipe: recipe, self: stored.Self, inputs: stored.Inputs, extras: stored.Extras})
}

// transferred is the call of identity id as a bundle sends it with the row
// numbered value, but for the places of its inputs' lists and its reads.
func (id callIdentity) transferred(value TransferOrdinal) TransferredCall {
	// A bundle's receiver owns what it is sent: the Cloud keeps id's list.
	return TransferredCall{Value: value, Self: id.self, Recipe: id.recipe, Extras: slices.Clone(id.extras), Field: id.field}
}

// inputDigest is the digest a bundle names kept's input i by first
// (TransferredCall.Inputs), over which the recipient derives the call's term:
// the input's digest in the call's identity (callIdentityFromPB).
func (kept *keptCall) inputDigest(i int) digest.Digest {
	return kept.id.inputs[i]
}

// newKeptCall derives the call a span reports returning an entry of another
// recipe, or returns nil when it reports none or one the Cloud doesn't keep
// (decodeKeptCall). An error is the call's alone: the span's holding
// attaches without it.
func newKeptCall(desc RemoteHolding) (*keptCall, error) {
	if desc.Call == "" || desc.Request == "" || desc.Request == desc.Recipe {
		return nil, nil
	}
	return decodeKeptCall(desc.Call, desc.Request)
}

// decodeKeptCall derives an encoded call's identity, which must have the
// request digest the call is known by. It returns nil for a call no other
// session can ever match (ResultCall.onlyItsSessionMatches): the Cloud
// keeps none.
func decodeKeptCall(encoded string, request digest.Digest) (*keptCall, error) {
	var pb callpbv1.Call
	if err := pb.Decode(encoded); err != nil {
		return nil, fmt.Errorf("call %s: %w", request, err)
	}
	id, err := callIdentityFromPB(&pb)
	if err != nil {
		return nil, err
	}
	if id.recipe != request {
		return nil, fmt.Errorf("call %s: encodes call %s", request, id.recipe)
	}
	if id.onlyItsSession {
		return nil, nil
	}
	return newIdentifiedCall(id)
}

// entryCalls are, on the Cloud, the calls its engines reported returning an
// entry other than its own. An entry has them only once one is kept on it
// (sharedResult.callsStateLocked), and keeps them from then on. Guarded by
// egraphMu.
type entryCalls struct {
	// byRequest are the calls, by request digest, which StoredBundle sends
	// with the entry. They own nothing and go with the entry. Persisted.
	byRequest map[digest.Digest]*keptCall
	// price is what byRequest's calls add to a bundle's message, the sum of
	// their storedCallPrice. Not persisted.
	price int64
	// reads are what the calls that returned the entry read
	// (cache_kept_reads.go), which StoredBundle sends on the entry's row.
	// Persisted.
	reads []returnedRead
	// terms is byRequest grouped by the term each derives, as
	// keptCallTermsLocked groups them, or nil until it does: kept until the
	// calls change or an input's class does (forgetCallTermsLocked). A
	// reader holding egraphMu for reading may store it; a writer clears it.
	terms atomic.Pointer[[][]*keptCall]
	// termIndex is the call kept of each term the entry's calls derive, by
	// term key (keptCallTermKeyLocked), so that keeping one more call takes
	// its own key and one lookup (keepTermCallLocked). While it is set, the
	// entry keeps one call of each term. It is nil until the entry keeps a
	// call after a change to an input's class, which changes keys
	// (forgetCallTermsLocked). Not persisted.
	termIndex map[string]*keptCall
}

// callsStateLocked returns res's kept calls, making them if it has none.
// Requires egraphMu for writing.
func (res *sharedResult) callsStateLocked() *entryCalls {
	if res.calls == nil {
		res.calls = &entryCalls{}
	}
	return res.calls
}

// callsPriceLocked returns what res's kept calls add to a bundle's message.
// Requires egraphMu.
func (res *sharedResult) callsPriceLocked() int64 {
	if res.calls == nil {
		return 0
	}
	return res.calls.price
}

// keptCallsLocked returns the calls kept on res, by request digest, or nil.
// Requires egraphMu.
func (res *sharedResult) keptCallsLocked() map[digest.Digest]*keptCall {
	if res.calls == nil {
		return nil
	}
	return res.calls.byRequest
}

// keepCallLocked keeps kept, a call that returned entry, on entry, unless
// the entry keeps a call of its term (keepTermCallLocked), and read, the
// record of what the call read when its span reports one, on the entry
// (keepReturnedReadLocked), and gives the entry the expiry the span reports: as
// a local cache does when a call completes returning an existing entry, the
// entry's expiry is the earliest of its calls'. A span that carries no call, as
// a hidden call's doesn't, still reports the call the entry keeps of it
// (reportKeptCallLocked), and its record. A request digest names a
// computation, not a completion, so a call already kept can still report a
// new one. A completion expires after it, so a span whose expiry has passed
// reports a call that has expired, which no engine may hit: it is read again,
// or read late, and neither its call nor its expiry is kept. It reports
// whether it changed a stored entry, which a save writes. Requires egraphMu
// for writing.
func (c *Cache) keepCallLocked(entry *sharedResult, desc RemoteHolding, kept *keptCall, read *preparedKeptRead) bool {
	if desc.Request == "" || desc.Request == desc.Recipe {
		return false
	}
	if desc.ExpiresAtUnix != 0 && desc.ExpiresAtUnix <= c.clockNow().Unix() {
		return false
	}
	changed := false
	if expires := mergeSharedResultExpiryUnix(entry.expiresAtUnix, desc.ExpiresAtUnix); expires != entry.expiresAtUnix {
		c.setExpiryLocked(entry, expires)
		c.markEntryClassLocked(entry.id, StampCallExpiry)
		changed = true
	}
	if kept == nil {
		if c.reportKeptCallLocked(entry, desc) {
			changed = true
		}
	} else {
		// The call of kept's term the entry keeps after this, which is the
		// one that stays whether kept or another: the cache matches a call by
		// its term.
		call := entry.keptCallsLocked()[kept.id.recipe]
		if call == nil {
			var termChanged bool
			if call, termChanged = c.keepTermCallLocked(entry, kept); termChanged {
				changed = true
			}
		}
		c.reportedLocked(entry, &call.reported)
	}
	if read != nil && c.keepReturnedReadLocked(entry, read) {
		changed = true
	}
	return changed && !entry.noValueLocked() && entry.persistedEnvelope != nil
}

// reportKeptCallLocked notes that a span which carries no call reported one
// entry keeps: under its request digest or, when the report is of a call under
// a recipe of its own, under its term. It reports whether finding it changed
// the entry's calls (callTermIndexLocked). Requires egraphMu for writing.
func (c *Cache) reportKeptCallLocked(entry *sharedResult, desc RemoteHolding) bool {
	if len(entry.keptCallsLocked()) == 0 {
		return false
	}
	call, changed := entry.keptCallsLocked()[desc.Request], false
	if call == nil && desc.Term != nil {
		var terms map[string]*keptCall
		terms, changed = c.callTermIndexLocked(entry)
		call = terms[c.termKeyLocked(desc.Term.Self, desc.Term.Inputs)]
	}
	if call != nil {
		c.reportedLocked(entry, &call.reported)
	}
	return changed
}

// reportedLocked notes that a span reports now what entry keeps and dates by
// reported, a call or a record, by which an entry at its limit drops what was
// reported longest ago. A save writes the time once an hour at most, so that
// the reports of what engines keep hitting don't each write the entry.
// Requires egraphMu for writing.
func (c *Cache) reportedLocked(entry *sharedResult, reported *int64) {
	now := c.clockNow().UnixNano()
	if reportedHour(now) != reportedHour(*reported) {
		c.noteSavedEntryLocked(entry.id)
	}
	*reported = max(*reported, now)
}

// reportedHour is the hour of a time reportedLocked keeps, the part of it that
// makes a save write it again.
func reportedHour(unixNano int64) int64 { return unixNano / int64(time.Hour) }

// keepTermCallLocked keeps kept on entry as the one call of its term, in the
// place of the call reported longest ago if the entry is at its limit, and
// reports whether it did. The calls of one term are one call to the cache,
// which matches a call by its term, and a bundle sends one call of a term: a
// local cache adds no second term of a term it has
// (indexWaitResultInEgraphLocked). So a call of a term the entry keeps a call
// of adds nothing. The entry finds the call of kept's term in its index
// (callTermIndex), so that keeping a call on an entry of thousands takes one
// key, under the cache's write hold. Two calls the entry kept as two terms
// are one term once their inputs' classes are joined, which drops the index,
// and the entry keeps them both until a call is next kept on it, which leaves
// one of each term of its calls (joinedTermCallsLocked) and indexes them
// again. A stored bundle of the entry carries its kept calls, so a change to
// them stamps the entry. It returns the call the entry keeps of kept's term,
// kept or the call it had, and reports whether it changed the entry's calls.
// Requires egraphMu for writing.
func (c *Cache) keepTermCallLocked(entry *sharedResult, kept *keptCall) (*keptCall, bool) {
	c.noteSavedEntryLocked(entry.id)
	calls := entry.callsStateLocked()
	terms, joined := c.callTermIndexLocked(entry)
	key := c.keptCallTermKeyLocked(kept)
	if other := terms[key]; other != nil {
		c.verifyCallTermIndexLocked(entry)
		return other, joined
	}
	if len(calls.byRequest) >= maxKeptCallsPerEntry {
		c.dropKeptCallLocked(entry, oldestCall(calls.byRequest))
	}
	if calls.byRequest == nil {
		calls.byRequest = make(map[digest.Digest]*keptCall)
	}
	calls.byRequest[kept.id.recipe] = kept
	terms[key] = kept
	c.stampEntryLocked(entry, StampKeptCallNewTerm)
	c.indexKeptCallLocked(entry, kept)
	c.verifyCallTermIndexLocked(entry)
	return kept, true
}

// callTermIndexLocked returns the call entry keeps of each term its calls
// derive (entryCalls.termIndex), building it if a change to an input's class
// dropped it: the calls kept as two terms that are one term now are left as
// the one reported last. It reports whether it dropped any. Requires egraphMu
// for writing.
func (c *Cache) callTermIndexLocked(entry *sharedResult) (map[string]*keptCall, bool) {
	calls := entry.callsStateLocked()
	if calls.termIndex != nil {
		return calls.termIndex, false
	}
	terms, joined := c.joinedTermCallsLocked(entry)
	for _, call := range joined {
		c.dropKeptCallLocked(entry, call)
	}
	if len(joined) > 0 {
		c.stampEntryLocked(entry, StampKeptCallsJoined)
	}
	calls.termIndex = terms
	return terms, len(joined) > 0
}

// oldestCall is the call of calls reported longest ago, and of those reported
// at once the lowest by request digest.
func oldestCall(calls map[digest.Digest]*keptCall) *keptCall {
	var oldest *keptCall
	for _, call := range calls {
		if oldest == nil || cmp.Or(cmp.Compare(call.reported, oldest.reported), cmp.Compare(call.id.recipe, oldest.id.recipe)) < 0 {
			oldest = call
		}
	}
	return oldest
}

// verifyCallTermIndexLocked, with verifyKeptCallTerms, checks entry's index
// against its calls' terms taken fresh (joinedTermCallsLocked), and its
// calls' price against their sum, and panics if they differ. Requires
// egraphMu.
func (c *Cache) verifyCallTermIndexLocked(entry *sharedResult) {
	if !verifyKeptCallTerms || entry.calls == nil || entry.calls.termIndex == nil {
		return
	}
	// The keys taken here are the check's, not the keeping's.
	keyed := c.testCallTermKeyed
	c.testCallTermKeyed = nil
	defer func() { c.testCallTermKeyed = keyed }()
	fresh, joined := c.joinedTermCallsLocked(entry)
	if len(joined) > 0 || !maps.Equal(fresh, entry.calls.termIndex) {
		panic(fmt.Sprintf("entry %d: call term index %v, taken fresh %v and %d joined", entry.id, entry.calls.termIndex, fresh, len(joined)))
	}
	var price int64
	for _, call := range entry.calls.byRequest {
		price += storedCallPrice(call)
	}
	if price != entry.calls.price {
		panic(fmt.Sprintf("entry %d: calls priced %d, their sum %d", entry.id, entry.calls.price, price))
	}
}

// joinedTermCallsLocked returns the call entry keeps of each term its calls
// derive now, by term key, and the calls beyond those: calls kept as two terms
// whose inputs' classes have since been joined. Of the calls of one term it
// keeps the one reported last, and of those reported at once the first by
// request digest. Requires egraphMu.
func (c *Cache) joinedTermCallsLocked(entry *sharedResult) (map[string]*keptCall, []*keptCall) {
	byRequest := entry.keptCallsLocked()
	terms := make(map[string]*keptCall, len(byRequest))
	var joined []*keptCall
	for _, recipe := range slices.SortedFunc(maps.Keys(byRequest), func(a, b digest.Digest) int {
		return cmp.Or(cmp.Compare(byRequest[b].reported, byRequest[a].reported), cmp.Compare(a, b))
	}) {
		call := byRequest[recipe]
		key := c.keptCallTermKeyLocked(call)
		if _, ok := terms[key]; ok {
			joined = append(joined, call)
			continue
		}
		terms[key] = call
	}
	return terms, joined
}

// dropKeptCallLocked forgets kept, a call entry keeps, under its term in
// the entry's index, and under each of its inputs. Requires egraphMu for
// writing.
func (c *Cache) dropKeptCallLocked(entry *sharedResult, kept *keptCall) {
	c.noteSavedEntryLocked(entry.id)
	calls := entry.callsStateLocked()
	delete(calls.byRequest, kept.id.recipe)
	calls.price -= storedCallPrice(kept)
	if calls.termIndex != nil {
		delete(calls.termIndex, c.keptCallTermKeyLocked(kept))
	}
	for _, input := range kept.id.inputs {
		entries := c.callInputEntries[input.String()]
		entries[entry.id]--
		if entries[entry.id] > 0 {
			continue
		}
		delete(entries, entry.id)
		if len(entries) == 0 {
			delete(c.callInputEntries, input.String())
		}
	}
	calls.terms.Store(nil)
}

// storedBundleCallsLocked adds to the build, for each of its entries from
// start, those a root's closure added, the call kept on it for each term its
// calls derive on the Cloud, naming each input by digests of its class
// (storedBundleInputLocked): an input needs no row. Only the terms the
// recipient's check made are candidates (HeldBy.Calls): a term with none of
// the check's calls sends nothing. Nor does a held row whose calls and
// returned reads the recipient was sent (callsSent). Requires egraphMu.
func (c *Cache) storedBundleCallsLocked(build *storedBundleBuild, start int) {
	for _, res := range build.order[start:] {
		reads := len(res.returnedReadsLocked()) > 0
		if len(res.keptCallsLocked()) == 0 && !reads {
			continue
		}
		build.step()
		calls := c.sendableKeptLocked(build.heldBy, build.terms, res)
		if build.callsSent != nil && (len(calls) > 0 || reads) {
			hash := build.callsSent.hashLocked(res, calls)
			if sent, ok := build.heldBy.sentLocked(res, build.now); ok && build.held[res.id] && sent.Hash == hash {
				if build.sent == nil {
					build.sent = map[sharedResultID]bool{}
				}
				build.sent[res.id] = true
				continue
			}
			if build.callHashes == nil {
				build.callHashes = map[uint64]uint64{}
			}
			build.callHashes[uint64(res.id)] = hash
		}
		for _, kept := range calls {
			sent := kept.id.transferred(build.ordinals[res.id])
			sent.Inputs = make([]int, len(kept.id.inputs))
			for k := range sent.Inputs {
				sent.Inputs[k] = c.storedBundleInputLocked(build, kept.inputDigest(k))
			}
			build.bundle.Calls = append(build.bundle.Calls, sent)
		}
	}
}

// inputListKey is what a bundle lists an input's digests once by: the digest
// the input is named by first, and its class.
type inputListKey struct {
	first digest.Digest
	class eqClassID
}

// capturedInput is a list of digests a bundle's calls name an input by, as a
// build copies it under the graph lock: deriving the class's digests reads the
// cache, and so is done with no lock held (digests).
type capturedInput struct {
	first string
	class capturedClass
}

func (input capturedInput) digests(c *Cache) ([]string, int) {
	return input.class.digests(c, input.first)
}

// captureInputLocked copies what the list of an input named first by first is
// made from, of the class rooted at class, or of first alone with no class.
// Requires egraphMu, for reading or writing.
func (c *Cache) captureInputLocked(key inputListKey, nowUnix int64) capturedInput {
	input := capturedInput{first: key.first.String()}
	if key.class != 0 {
		input.class = c.captureReadClassLocked(key.class, nowUnix)
	}
	return input
}

// inputListKeyLocked is the key of the list of an input named first by first.
// Requires egraphMu.
func (c *Cache) inputListKeyLocked(first digest.Digest) inputListKey {
	return inputListKey{first: first, class: c.eqClassRootLocked(c.egraphDigestToClass[first.String()])}
}

// storedBundleInputLocked returns the place, counted from 1, of the list the
// build's calls name the input of the digest first by (TransferredCall.Inputs),
// and lists it the first time. Requires egraphMu.
func (c *Cache) storedBundleInputLocked(build *storedBundleBuild, first digest.Digest) int {
	key := c.inputListKeyLocked(first)
	if place, ok := build.inputPlaces[key]; ok {
		return place
	}
	if build.inputPlaces == nil {
		build.inputPlaces = map[inputListKey]int{}
	}
	input := c.captureInputLocked(key, build.now)
	if key.class != 0 {
		input.class.anchor, input.class.has = c.recipientRecipesLocked(build, key)
	}
	build.inputs = append(build.inputs, input)
	build.inputPlaces[key] = len(build.inputs)
	return len(build.inputs)
}

// listedClass is what a build found of a class it listed an input of.
type listedClass struct {
	// by is the digest the class was looked at under. While by is still in
	// the class of that number, the number is that class's: a write made
	// between two of the build's pieces can free a number, and another class
	// takes it.
	by digest.Digest
	// anchor and has are the class's capturedClass.anchor and capturedClass.has.
	anchor string
	has    []string
}

// recipientRecipesLocked returns the recipes by which the list of key names
// its class to the recipient: the class's anchor, and has, those the recipient
// holds or the bundle carries, since the recipient knows its own entry by no
// other digest of the class (classEntriesLocked). Requires egraphMu.
func (c *Cache) recipientRecipesLocked(build *storedBundleBuild, key inputListKey) (anchor string, has []string) {
	seen, ok := build.classes[key.class]
	if ok && c.eqClassRootLocked(c.egraphDigestToClass[seen.by.String()]) == key.class {
		return seen.anchor, seen.has
	}
	anchor, has = c.classEntriesLocked(key.class, build.now, build.holdsLocked,
		func(id sharedResultID) bool { return build.ordinals[id] != 0 })
	if build.classes == nil {
		build.classes = map[eqClassID]listedClass{}
	}
	build.classes[key.class] = listedClass{by: key.first, anchor: anchor, has: has}
	return anchor, has
}

// classEntriesLocked is what a list of class says of its entries to a
// recipient that holds those holds names and gets those carries names, nil for
// none: anchor is the class's capturedClass.anchor, has its
// capturedClass.has. Requires egraphMu.
func (c *Cache) classEntriesLocked(class eqClassID, nowUnix int64, holds func(*sharedResult) bool, carries func(sharedResultID) bool) (anchor string, has []string) {
	var held, carried []*sharedResult
	var lowest *sharedResult
	for id := range c.outputEqClassResults.All(class) {
		member := c.resultsByID[id]
		if member == nil {
			continue
		}
		lowest = c.listAnchorLocked(lowest, member, nowUnix)
		switch {
		case holds(member):
			held = append(held, member)
		case carries != nil && carries(id):
			carried = append(carried, member)
		}
	}
	if lowest != nil {
		anchor = lowest.recipeKeys[0].String()
	}
	return anchor, recipesNewestFirst(held, carried, anchor)
}

// listAnchorLocked returns which of anchor, nil for none yet, and member, of
// one class, anchors its lists (capturedClass.anchor): the lower-numbered of
// those that have a recipe and haven't expired. Requires egraphMu.
func (c *Cache) listAnchorLocked(anchor, member *sharedResult, nowUnix int64) *sharedResult {
	if len(member.recipeKeys) == 0 || c.resultExpiredAtLocked(member, nowUnix) || anchor != nil && anchor.id < member.id {
		return anchor
	}
	return member
}

// recipesNewestFirst are recipes of the entries other than anchor, those held
// before those carried, the newest entry's first, as many as a list takes.
func recipesNewestFirst(held, carried []*sharedResult, anchor string) (recipes []string) {
	for _, entries := range [][]*sharedResult{held, carried} {
		slices.SortFunc(entries, func(a, b *sharedResult) int { return cmp.Compare(b.id, a.id) })
		for _, res := range entries {
			for _, recipe := range res.recipeKeys {
				if len(recipes) == maxClassDigests {
					return recipes
				}
				if recipe.String() != anchor {
					recipes = append(recipes, recipe.String())
				}
			}
		}
	}
	return recipes
}

// keptCallTermKeyLocked is the term a kept call derives on the Cloud, as
// keptCallTermsLocked groups calls by (termKeyLocked). Requires egraphMu.
func (c *Cache) keptCallTermKeyLocked(kept *keptCall) string {
	if c.testCallTermKeyed != nil {
		c.testCallTermKeyed()
	}
	return c.termKeyLocked(kept.id.self, kept.id.inputs)
}

// termKeyLocked is the key of the term of self digest self over inputs'
// classes. An input the Cloud has no class for stands for itself. Each call
// kept takes one, so it is built in one allocation. Requires egraphMu.
func (c *Cache) termKeyLocked(self digest.Digest, inputs []digest.Digest) string {
	var key strings.Builder
	size := len(self)
	for _, input := range inputs {
		size += 1 + len(input)
	}
	key.Grow(size)
	key.WriteString(self.String())
	for _, input := range inputs {
		key.WriteByte('|')
		if root := c.eqClassRootLocked(c.egraphDigestToClass[input.String()]); root != 0 {
			var number [20]byte
			key.Write(strconv.AppendUint(number[:0], uint64(root), 10))
		} else {
			key.WriteString(input.String())
		}
	}
	return key.String()
}

// verifyKeptCallTerms, set only by tests, checks every kept grouping of an
// entry's calls against one built fresh, and panics if they differ.
var verifyKeptCallTerms bool

// keptCallTermsLocked groups the calls kept on res by the term each derives
// on the Cloud, the call's self digest over its inputs' classes, in a stable
// order: by term, then by request digest. An input the Cloud has no class for
// stands for itself. The grouping is kept with the entry until its calls, or
// an input's class, change (forgetCallTermsLocked): each pricing and bundle
// visits it, and an entry's calls grow with the runs that taught them.
// Requires egraphMu.
func (c *Cache) keptCallTermsLocked(res *sharedResult) [][]*keptCall {
	if res.calls == nil {
		// No call was ever kept on res: it has no terms.
		return nil
	}
	if kept := res.calls.terms.Load(); kept != nil {
		if verifyKeptCallTerms {
			if fresh := c.callTermsLocked(res); !slices.EqualFunc(*kept, fresh, slices.Equal) {
				panic(fmt.Sprintf("entry %d: kept call terms %v, built fresh %v", res.id, *kept, fresh))
			}
		}
		return *kept
	}
	if c.testCallTermsBuilt != nil {
		c.testCallTermsBuilt()
	}
	groups := c.callTermsLocked(res)
	res.calls.terms.Store(&groups)
	return groups
}

// callTermsLocked is keptCallTermsLocked's grouping, built fresh. Requires
// egraphMu.
func (c *Cache) callTermsLocked(res *sharedResult) [][]*keptCall {
	byTerm := map[string][]*keptCall{}
	for _, kept := range res.keptCallsLocked() {
		key := c.keptCallTermKeyLocked(kept)
		byTerm[key] = append(byTerm[key], kept)
	}
	groups := make([][]*keptCall, 0, len(byTerm))
	for _, key := range slices.Sorted(maps.Keys(byTerm)) {
		group := byTerm[key]
		slices.SortFunc(group, func(a, b *keptCall) int { return cmp.Compare(a.id.recipe, b.id.recipe) })
		groups = append(groups, group)
	}
	return groups
}

// indexKeptCallLocked notes kept, newly kept on entry, under each of its
// inputs, adds it to the price of entry's calls, and drops entry's grouping.
// Requires egraphMu for writing.
func (c *Cache) indexKeptCallLocked(entry *sharedResult, kept *keptCall) {
	for _, input := range kept.id.inputs {
		entries := c.callInputEntries[input.String()]
		if entries == nil {
			if c.callInputEntries == nil {
				c.callInputEntries = make(map[string]map[sharedResultID]int)
			}
			entries = make(map[sharedResultID]int)
			c.callInputEntries[input.String()] = entries
		}
		entries[entry.id]++
	}
	calls := entry.callsStateLocked()
	calls.price += storedCallPrice(kept)
	calls.terms.Store(nil)
}

// unindexKeptCallsLocked forgets the inputs of the calls kept on entry, which
// is leaving the cache. Requires egraphMu for writing.
func (c *Cache) unindexKeptCallsLocked(entry *sharedResult) {
	for _, kept := range entry.keptCallsLocked() {
		for _, input := range kept.id.inputs {
			entries := c.callInputEntries[input.String()]
			delete(entries, entry.id)
			if len(entries) == 0 {
				delete(c.callInputEntries, input.String())
			}
		}
	}
}

// forgetCallTermsLocked drops the grouping and the term index of each entry
// with a kept call whose input is dig, whose class has changed, and so the
// key of the call's term. Requires egraphMu for writing.
func (c *Cache) forgetCallTermsLocked(dig string) {
	for id := range c.callInputEntries[dig] {
		if res := c.resultsByID[id]; res != nil && res.calls != nil {
			res.calls.terms.Store(nil)
			res.calls.termIndex = nil
		}
	}
}

// forgetAllCallTermsLocked drops every entry's grouping and term index.
// Requires egraphMu for writing.
func (c *Cache) forgetAllCallTermsLocked() {
	for _, entries := range c.callInputEntries {
		for id := range entries {
			if res := c.resultsByID[id]; res != nil && res.calls != nil {
				res.calls.terms.Store(nil)
				res.calls.termIndex = nil
			}
		}
	}
}
