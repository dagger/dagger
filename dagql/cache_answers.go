package dagql

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/dagql/egraph"
)

// An engine can hold several runs of a call that can differ, as two checks of a
// repository leave on an engine that ran both. A check that is answered with
// another check's run misses what it cached over its own, and does that work
// again. So the files of a check's set record what they answered each call with
// (CheckedValues.RecordAnswers), and a session of the check is answered as they
// were (PreferAnswers). A session also keeps the answers it was given, so that a
// file that arrives while it runs doesn't change them.
//
// An answer that was recorded or given only orders what the graph answers the
// call with now (callAnswers). So whatever keeps the graph from saying that an
// entry answers a call, such as DeclineReuse, NoteOverMixedRun or a hit that
// teaches nothing, keeps an earlier answer from saying so too. It is also an
// answer with the value that the entry had (answeredValue): an entry can take
// another, which answers the call as any new run does.

// AnswerIndex is what the files of one set answered each call that can differ
// with first. Its fields are under egraphMu.
type AnswerIndex struct {
	// byKey has the answers by the call's keys, and byTerm by each term of the
	// call, of which there is one for each of the values that it gave.
	byKey  map[digest.Digest]recordedAnswer
	byTerm map[egraph.TermID]recordedAnswer
	// ranks is the rank of the next answer.
	ranks uint64
}

// answeredValue is a value that a call was answered with: an entry's, as it was
// then.
type answeredValue struct {
	entry sharedResultID
	// replacements is the entry's replacement count then.
	replacements uint64
}

// answeredWith is the value that res has. The caller holds egraphMu, or a
// session holds res, either of which keeps the value in place.
func answeredWith(res *sharedResult) answeredValue {
	return answeredValue{entry: res.id, replacements: res.replacements}
}

// recordedAnswer is what a set's files answered a call with.
type recordedAnswer struct {
	answeredValue
	// built is when the file was built: what a later build of the set
	// answers takes the place of what an earlier one did.
	built int64
	// rank orders the answers of one build as its files had them.
	rank uint64
}

// NewAnswerIndex returns an index with no answers, for the files of one set
// that are merged into c.
func (c *Cache) NewAnswerIndex() *AnswerIndex {
	return &AnswerIndex{byKey: map[digest.Digest]recordedAnswer{}, byTerm: map[egraph.TermID]recordedAnswer{}}
}

// sessionAnswers is how a session is answered the calls that can differ.
type sessionAnswers struct {
	// indexes are of the sets that the session prefers, the first first.
	indexes atomic.Pointer[[]*AnswerIndex]

	mu sync.Mutex
	// given is what the session was answered each call with last, by the call's
	// key over the names that its inputs were made with.
	given map[digest.Digest]answeredValue
}

// PreferAnswers has sessionID answered the calls that can differ as the files of
// indexes answered them, from the first of the indexes that has an answer the
// session can be served. From the first call of it, whatever indexes it names,
// the session is answered each such call as it was before. A session that is
// released takes none.
func (c *Cache) PreferAnswers(sessionID string, indexes ...*AnswerIndex) {
	state := c.sessionLifecycle(sessionID)
	if state == nil {
		return
	}
	state.releaseMu.Lock()
	defer state.releaseMu.Unlock()
	if state.lifecycle.Load()&cacheSessionReleasedBit != 0 {
		return
	}
	answers := state.answers.Load()
	if answers == nil {
		answers = &sessionAnswers{given: map[digest.Digest]answeredValue{}}
	}
	preferred := slices.Clone(indexes)
	answers.indexes.Store(&preferred)
	state.answers.Store(answers)
}

// sessionAnswersOf returns how sessionID is answered, or nil where it is
// answered as any session is.
func (c *Cache) sessionAnswersOf(sessionID string) *sessionAnswers {
	state, ok := c.sessionLifecycles.Load(sessionID)
	if !ok {
		return nil
	}
	return state.(*cacheSessionLifecycle).answers.Load()
}

// noteSessionAnswer records that sessionID was answered the call of key with
// res, a hit or the result of a run. The session holds res, or the caller holds
// egraphMu.
func (c *Cache) noteSessionAnswer(sessionID string, key digest.Digest, res *sharedResult) {
	if key == "" || res == nil || res.id == 0 {
		return
	}
	answers := c.sessionAnswersOf(sessionID)
	if answers == nil {
		return
	}
	answers.mu.Lock()
	defer answers.mu.Unlock()
	answers.given[key] = answeredWith(res)
}

// answerKey is the key that a session's answer to the call of frame is kept by:
// its key over the names its inputs were made with, which a run that one of
// them takes later doesn't change. It is "" for a call that follows from its
// inputs, whose answers are one value.
func answerKey(frame *ResultCall, key, ownKey digest.Digest) digest.Digest {
	if !frame.canDiffer() {
		return ""
	}
	return cmp.Or(ownKey, key)
}

// callAnswers is what the graph answers a call with at a moment: the entries
// that one of the call's keys or of the request's extra digests finds, and those
// in the class of what a call like it over equal inputs gave.
type callAnswers struct {
	key, ownKey digest.Digest
	extras      []call.ExtraDigest
	classes     []eqClassID
	nowUnix     int64
}

// callAnswersLocked returns what the graph answers the call of frame with now.
// Requires egraphMu.
func (c *Cache) callAnswersLocked(frame *ResultCall, key, ownKey, self digest.Digest, inputs []digest.Digest, nowUnix int64) callAnswers {
	answering := callAnswers{key: key, ownKey: ownKey, extras: frame.ExtraDigests, nowUnix: nowUnix}
	for _, class := range c.graph.TermsOfCall(self, inputs) {
		answering.classes = append(answering.classes, class)
	}
	return answering
}

// answerRoute is how the graph answers a call with an entry.
type answerRoute struct {
	hit CacheHitRoute
	// ownKey is set where the call's key over own names finds the entry.
	ownKey bool
}

// answerRouteLocked returns how the graph answers a call with the entry, by the
// way that a lookup for any session comes to first: the call's key over own
// names, its key, an extra digest of the request, or a term of the call. It is
// false where the graph doesn't answer the call with the entry. Requires
// egraphMu.
func (c *Cache) answerRouteLocked(answering callAnswers, id sharedResultID) (answerRoute, bool) {
	finds := func(dig digest.Digest) bool { return c.digestFindsLocked(dig, id, answering.nowUnix) }
	if finds(answering.ownKey) {
		return answerRoute{hit: CacheHitRouteRecipe, ownKey: true}, true
	}
	if finds(answering.key) {
		return answerRoute{hit: CacheHitRouteRecipe}, true
	}
	if slices.ContainsFunc(answering.extras, func(extra call.ExtraDigest) bool { return finds(extra.Digest) }) {
		return answerRoute{hit: CacheHitRouteDigest}, true
	}
	if class := c.classOfEntryLocked(id); class != 0 && slices.Contains(answering.classes, class) {
		return answerRoute{hit: CacheHitRouteStructural}, true
	}
	return answerRoute{}, false
}

// preferAnswerLocked has match, the match of a call that can differ for any
// session, take the answer that is sessionID's instead: the one that it was
// given before, or else the one of the first set it prefers that has one. Only
// an answer that the graph gives the call now counts (callAnswers), with the
// value that it was given or recorded with. An entry that is bound to the
// session stands (lookupPick). So does the match where the answer of a set is
// equal to it, so that the engine gets no second copy of a value. It only reads
// the e-graph: the caller holds egraphMu.
func (c *Cache) preferAnswerLocked(match *lookupMatch, sessionID string, frame *ResultCall, key, ownKey, self digest.Digest, inputs []digest.Digest, nowUnix int64) {
	answers := c.sessionAnswersOf(sessionID)
	if answers == nil || match.hit != nil && match.hit.boundSession != "" {
		return
	}
	lost := c.lostClassesLocked(match.passed)
	answering := c.callAnswersLocked(frame, key, ownKey, self, inputs, nowUnix)

	answers.mu.Lock()
	given, ok := answers.given[cmp.Or(ownKey, key)]
	answers.mu.Unlock()
	if ok && !c.answerGoneLocked(given) && !slices.Contains(lost, c.classOfEntryLocked(given.entry)) {
		if route, ok := c.answerRouteLocked(answering, given.entry); ok {
			pick := lookupPick{c: c, sessionID: sessionID, nowUnix: nowUnix}
			pick.offerLocked(given.entry)
			if pick.best != nil {
				match.prefer(pick.best, route)
				return
			}
		}
	}

	indexes := answers.indexes.Load()
	for _, index := range *indexes {
		res, route := c.indexedAnswerLocked(index, sessionID, answering, self, inputs, lost)
		if res == nil {
			continue
		}
		if match.hit == nil || !c.sharesClassLocked(match.hit.id, res.id) {
			match.prefer(res, route)
		}
		return
	}
}

// prefer has the match return res, a session's own answer, in the place of what
// it returned. route is how the graph answers the call with it.
func (m *lookupMatch) prefer(res *sharedResult, route answerRoute) {
	if m.hit == res {
		return
	}
	m.hit, m.route, m.preferred = res, route.hit, true
	m.hitRecipeDigest, m.hitOwnKey = false, route.ownKey
}

// indexedAnswerLocked returns what index's files answered a call with that the
// graph still answers it with and sessionID can be served, and how the graph
// does: by the call's keys, and else by its terms, the first of the latest build
// first. nil where they have none. Requires egraphMu.
func (c *Cache) indexedAnswerLocked(
	index *AnswerIndex,
	sessionID string,
	answering callAnswers,
	self digest.Digest,
	inputs []digest.Digest,
	lost []eqClassID,
) (*sharedResult, answerRoute) {
	served := func(answer recordedAnswer) (*sharedResult, answerRoute) {
		if c.answerGoneLocked(answer.answeredValue) {
			return nil, answerRoute{}
		}
		route, ok := c.answerRouteLocked(answering, answer.entry)
		if !ok {
			return nil, answerRoute{}
		}
		return c.servedAnswerLocked(answer.entry, sessionID, lost, answering.nowUnix), route
	}
	for _, key := range [...]digest.Digest{answering.ownKey, answering.key} {
		if answer, ok := index.byKey[key]; ok && key != "" {
			if res, route := served(answer); res != nil {
				return res, route
			}
		}
	}
	var answers []recordedAnswer
	for term, out := range c.graph.TermsOfCall(self, inputs) {
		// The entry's class being the term's is what makes it an answer of the
		// call: a term that is gone leaves its number to another.
		if answer, ok := index.byTerm[term]; ok && c.classOfEntryLocked(answer.entry) == out {
			answers = append(answers, answer)
		}
	}
	slices.SortFunc(answers, func(a, b recordedAnswer) int {
		return cmp.Or(cmp.Compare(b.built, a.built), cmp.Compare(a.rank, b.rank))
	})
	for _, answer := range answers {
		if res, route := served(answer); res != nil {
			return res, route
		}
	}
	return nil, answerRoute{}
}

// servedAnswerLocked returns the entry that sessionID is served for a recorded
// answer: the entry, or one equal to it where the session can't be served it.
// nil where there is neither, or where the value lost a part that no source
// supplies (lostClassesLocked). Requires egraphMu.
func (c *Cache) servedAnswerLocked(id sharedResultID, sessionID string, lost []eqClassID, nowUnix int64) *sharedResult {
	class := c.classOfEntryLocked(id)
	if class == 0 || slices.Contains(lost, class) {
		return nil
	}
	pick := lookupPick{c: c, sessionID: sessionID, nowUnix: nowUnix}
	pick.offerLocked(id)
	if pick.best == nil && len(c.lostClassesLocked(pick.passed)) == 0 {
		pick.place = 1
		for member := range c.classMembersLocked(id) {
			pick.offerLocked(member)
		}
	}
	return pick.best
}

// SweepAnswers drops the answers of index whose entry is gone or holds another
// value than it did. It is called as a file of the index's set starts to record,
// so that an index holds no more than what is live and what one file adds.
func (c *Cache) SweepAnswers(ctx context.Context, index *AnswerIndex) {
	var keys []digest.Digest
	var terms []egraph.TermID
	// The index is read with the merges that write it held off, and the graph
	// lock is taken for writing only to drop what was found.
	read := c.readGraph(ctx, workRestore)
	for key, answer := range index.byKey {
		if c.answerGoneLocked(answer.answeredValue) {
			keys = append(keys, key)
		}
	}
	for term, answer := range index.byTerm {
		if c.answerGoneLocked(answer.answeredValue) {
			terms = append(terms, term)
		}
	}
	read.Unlock()
	if len(keys) == 0 && len(terms) == 0 {
		return
	}
	c.lockGraphFor(ctx, workRestore)
	defer c.egraphMu.Unlock()
	// Another file of the set can have recorded one of them since.
	for _, key := range keys {
		if answer, ok := index.byKey[key]; ok && c.answerGoneLocked(answer.answeredValue) {
			delete(index.byKey, key)
		}
	}
	for _, term := range terms {
		if answer, ok := index.byTerm[term]; ok && c.answerGoneLocked(answer.answeredValue) {
			delete(index.byTerm, term)
		}
	}
}

// answerGoneLocked reports whether the value that a call was answered with is
// gone. Requires egraphMu.
func (c *Cache) answerGoneLocked(answer answeredValue) bool {
	res := c.resultsByID[answer.entry]
	return res == nil || res.replacements != answer.replacements
}

// answersToRecord is where a merge of a part of a set's file records what the
// part answers.
type answersToRecord struct {
	index *AnswerIndex
	built int64
}

// RecordAnswers has the merge of the part record in index what the part answers
// each call that can differ with first. built is when the set's file was built,
// one time for all of the file's parts. It is called before the part is
// merged.
func (v *CheckedValues) RecordAnswers(index *AnswerIndex, built time.Time) {
	if v.prep != nil {
		v.prep.answers = &answersToRecord{index: index, built: built.UnixNano()}
	}
}

// recordMergedAnswersLocked records what a merged part answered: each row's own
// call with the row's entry, in the order of the part's rows, and then each of
// the part's calls with the entry it returned. It comes after the merge's joins,
// so that each entry's class is the class it keeps. Requires egraphMu for
// writing.
func (c *Cache) recordMergedAnswersLocked(commit *valueMergeCommit) {
	to := commit.prep.answers
	if to == nil {
		return
	}
	expired := func(expiresAtUnix int64) bool { return expiresAtUnix != 0 && expiresAtUnix <= commit.now }
	for i := range commit.prep.bundle.Rows {
		value := &commit.prep.bundle.Rows[i]
		ordinal := uint64(value.Ordinal)
		if expired(value.ExpiresAtUnix) {
			continue
		}
		res := commit.entryOf(ordinal)
		if res == nil {
			continue
		}
		if commit.prep.held[ordinal] {
			if term := commit.prep.heldRows[ordinal].term; term != nil {
				c.recordAnswerLocked(to, res, term.self, term.inputs, term.key, term.ownKey)
			}
			continue
		}
		if row := commit.byOrdinal[ordinal]; row != nil && row.canDiffer {
			c.recordAnswerLocked(to, res, row.plan.self, row.inputs, row.key)
		}
	}
	for _, merged := range commit.prep.calls {
		res, value, ok := c.mergedCallValueLocked(commit, merged)
		if ok && !expired(value.ExpiresAtUnix) {
			c.recordAnswerLocked(to, res, merged.id.self, merged.id.inputs, merged.id.key)
		}
	}
}

// recordAnswerLocked records that a set's file answered a call with res: the
// call of keys, and of self over inputs. The first answer of a build stands for
// as long as its value does. Requires egraphMu for writing.
func (c *Cache) recordAnswerLocked(to *answersToRecord, res *sharedResult, self digest.Digest, inputs []digest.Digest, keys ...digest.Digest) {
	index := to.index
	answer := recordedAnswer{answeredValue: answeredWith(res), built: to.built, rank: index.ranks}
	index.ranks++
	gives := func(had recordedAnswer) bool {
		return had.built < to.built || c.answerGoneLocked(had.answeredValue)
	}
	for _, key := range keys {
		if key == "" {
			continue
		}
		if had, ok := index.byKey[key]; !ok || gives(had) {
			index.byKey[key] = answer
		}
	}
	class := c.classOfEntryLocked(res.id)
	for term, out := range c.graph.TermsOfCall(self, inputs) {
		if out != class {
			continue
		}
		if had, ok := index.byTerm[term]; !ok || gives(had) || c.classOfEntryLocked(had.entry) != out {
			index.byTerm[term] = answer
		}
	}
}
