package dagql

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/snapshots/config"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// readTransferTest is an engine cache with an entry that a call made, and a
// plan the calls of a function read by, which the test indexes terms of.
type readTransferTest struct {
	t     *testing.T
	ctx   context.Context
	a     *Cache
	srv   *Server
	value AnyResult
	// input is an entry that stands as the call's one non-revision input, and
	// inputDigest the digest of its class: its recipe's.
	input       AnyResult
	inputDigest string
	base        digest.Digest
	plan        *ReadPlan
}

func newReadTransferTest(t *testing.T) *readTransferTest {
	t.Helper()
	ctx, a, srv := transferTestCache(t)
	h := &readTransferTest{t: t, ctx: ctx, a: a, srv: srv, base: digest.FromString("function")}
	h.value = persistedListTestResult(t, ctx, a, srv, "reader", &transferTestValue{Text: "reader"})
	h.input = persistedListTestResult(t, ctx, a, srv, "input", &transferTestValue{Text: "input"})
	recipe, err := recipeDigestForCachedResult(a, h.input.cacheSharedResult().id, map[sharedResultID]struct{}{})
	require.NoError(t, err)
	h.inputDigest = recipe.String()
	plan, err := NewReadPlan([]ReadStep{readFileStep(ReadStepRef{Kind: ReadRefSlot}, "a.md")}, a.readRefDigest)
	require.NoError(t, err)
	h.plan = plan
	return h
}

func (h *readTransferTest) target() *sharedResult { return h.value.cacheSharedResult() }

func readTransferAnswer(name string) string { return digest.FromString("answer-" + name).String() }

// index indexes a term of the entry that read the file and answered answer,
// of the calls that made the entry if own.
func (h *readTransferTest) index(own bool, answer string, edit ...func(*ReadRecord)) *ReadTerm {
	h.t.Helper()
	h.a.egraphMu.Lock()
	defer h.a.egraphMu.Unlock()
	rec := ReadRecord{
		BaseSelfDigest:   h.base,
		Plan:             h.plan,
		NonRevInputEqIDs: []eqClassID{h.a.ensureEqClassForDigestLocked(h.ctx, h.inputDigest)},
		AnswerEqIDs:      []eqClassID{h.a.ensureEqClassForDigestLocked(h.ctx, readTransferAnswer(answer))},
		OwnCall:          own,
	}
	for _, e := range edit {
		e(&rec)
	}
	term, _, err := h.a.indexReadRecordLocked(rec, h.target(), time.Now().UnixNano())
	require.NoError(h.t, err)
	require.NotNil(h.t, term)
	return term
}

// find returns the terms of cache c for the function's plan, with the input
// and the answer, as a call being checked finds them.
func (h *readTransferTest) find(c *Cache, answer string) []*ReadTerm {
	h.t.Helper()
	c.egraphMu.RLock()
	defer c.egraphMu.RUnlock()
	return c.readTermsForDigestsLocked(h.base, h.plan.Digest, []string{h.inputDigest}, []string{readTransferAnswer(answer)})
}

// merge sends the bundle as JSON, as it travels, into a new engine cache, and
// returns that cache and the number of the entry it merged.
func (h *readTransferTest) merge(bundle ValueBundle) (*Cache, uint64) {
	h.t.Helper()
	raw, err := json.Marshal(bundle)
	require.NoError(h.t, err)
	var sent ValueBundle
	require.NoError(h.t, json.Unmarshal(raw, &sent))
	ctx, b, _ := transferTestCache(h.t)
	reply, err := b.MergeValues(ctx, cloudCacheID, sent)
	require.NoError(h.t, err)
	merged := reply.Imported()
	require.Len(h.t, merged, 1)
	return b, merged[0].ResultID
}

// The reads of the calls that made an entry travel with it: the plan, the
// classes of the input and of each answer, and how a call at another commit is
// given the entry. A call that another call's entry answered has its own
// record, which the entry that answers it doesn't carry.
func TestReadsTravelWithTheEntryTheirCallsMade(t *testing.T) {
	t.Parallel()
	h := newReadTransferTest(t)
	ret := ReadReturn{Reusable: true, Rebind: true, Refs: []ReadStepRef{{Kind: ReadRefStep, Index: 0}}, Binding: []byte("where it goes")}
	h.index(true, "one", func(rec *ReadRecord) { rec.Return = ret })
	h.index(true, "two")
	h.index(false, "another call's")

	bundle := exportTestBundle(t, h.ctx, h.a, h.value)
	require.Len(t, bundle.Values, 1)
	require.Len(t, bundle.Values[0].Reads, 2, "the entry carries the reads of the calls that made it, not of a call it answered")

	b, number := h.merge(bundle)
	for answer, own := range map[string]bool{"one": true, "two": true, "another call's": false} {
		terms := h.find(b, answer)
		if !own {
			require.Empty(t, terms, "the record of %s stays with its call", answer)
			continue
		}
		require.Len(t, terms, 1, "a call that read %s is answered", answer)
		require.Equal(t, sharedResultID(number), terms[0].targetID)
		require.True(t, terms[0].ownCall)
		require.Equal(t, h.base, terms[0].baseSelfDigest)
		require.Equal(t, h.plan.Digest, terms[0].slot.plan.Digest)
		if answer == "one" {
			require.Equal(t, &ret, terms[0].rebuild)
		} else {
			require.Nil(t, terms[0].rebuild)
		}
	}
	b.egraphMu.RLock()
	defer b.egraphMu.RUnlock()
	require.Empty(t, b.readIndexErrorsLocked())
}

// The records of the calls that returned an entry travel with the entry, apart
// from those of the calls that made it: a merge indexes them as terms the
// engine sends nowhere.
func TestTheReadsOfCallsThatReturnedAnEntryTravelWithIt(t *testing.T) {
	t.Parallel()
	h := newReadTransferTest(t)
	frame := callRecordTestFrame("outer")
	_, err := h.a.GetOrInitCall(h.ctx, "test-session", h.srv, &CallRequest{ResultCall: frame, IsPersistable: true},
		func(context.Context) (AnyResult, error) { return h.value, nil })
	require.NoError(t, err)
	pb, err := frame.callPB(h.a)
	require.NoError(t, err)
	id, err := callIdentityFromPB(pb)
	require.NoError(t, err)
	h.index(true, "own")
	bundle := exportTestBundle(t, h.ctx, h.a, h.value)
	steps, err := encodeReadPlan(h.plan)
	require.NoError(t, err)
	sent := id.transferred(bundle.Values[0].Ordinal)
	for _, in := range id.inputs {
		bundle.InputDigests = append(bundle.InputDigests, []string{in.String()})
		sent.Inputs = append(sent.Inputs, len(bundle.InputDigests))
	}
	bundle.Values[0].ReturnedReads = []TransferredRead{{
		Base:    h.base,
		Plan:    h.plan.Digest,
		Steps:   steps,
		NonRev:  [][]string{{h.inputDigest}},
		Answers: [][]string{{readTransferAnswer("the call's")}},
	}}
	bundle.Calls = []TransferredCall{sent}

	b, number := h.merge(bundle)
	own, call := h.find(b, "own"), h.find(b, "the call's")
	require.Len(t, own, 1)
	require.Len(t, call, 1)
	require.True(t, own[0].ownCall)
	require.False(t, call[0].ownCall, "the call's record is not of the calls that made the entry")
	require.Equal(t, sharedResultID(number), call[0].targetID)
	require.Same(t, own[0].slot, call[0].slot, "the two records read by one plan")
	b.egraphMu.RLock()
	defer b.egraphMu.RUnlock()
	require.Empty(t, b.readIndexErrorsLocked())
}

// A merge makes the plan and the return of a record again and checks its
// classes, and leaves out a record that fails, with the entry and the other
// records merged: what a function read is a cache of what it does.
func TestAMergeLeavesOutReadsItCannotMake(t *testing.T) {
	t.Parallel()
	for name, fault := range map[string]func(*TransferredRead){
		"a plan of another digest": func(r *TransferredRead) { r.Plan = digest.FromString("another plan") },
		"steps that are no steps":  func(r *TransferredRead) { r.Steps = json.RawMessage(`[1]`) },
		"no base":                  func(r *TransferredRead) { r.Base = "" },
		"a class with no digest":   func(r *TransferredRead) { r.Answers = [][]string{{}} },
		"a digest that is none":    func(r *TransferredRead) { r.Answers = [][]string{{"not a digest"}} },
		"too many digests": func(r *TransferredRead) {
			digests := make([]string, maxClassDigests+1)
			for i := range digests {
				digests[i] = digest.FromString(string(rune('a' + i))).String()
			}
			r.Answers = [][]string{digests}
		},
		"fewer answers than the plan has": func(r *TransferredRead) { r.Answers = nil },
		"a return that names a step the plan doesn't have": func(r *TransferredRead) {
			ret, err := encodeReadReturn(&ReadReturn{Rebind: true, Refs: []ReadStepRef{{Kind: ReadRefStep, Index: 5}}})
			require.NoError(t, err)
			r.Return = ret
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newReadTransferTest(t)
			h.index(true, "bad")
			h.index(true, "good")
			bundle := exportTestBundle(t, h.ctx, h.a, h.value)
			require.Len(t, bundle.Values[0].Reads, 2)
			// the record of "bad" is the one the fault is given to
			bad := 0
			for i, read := range bundle.Values[0].Reads {
				if read.Answers[0][0] == readTransferAnswer("bad") {
					bad = i
				}
			}
			fault(&bundle.Values[0].Reads[bad])

			b, _ := h.merge(bundle)
			require.Len(t, h.find(b, "good"), 1, "the record that is whole is indexed")
			// Not found by the answer of "bad", which a fault may have changed:
			// the merge indexed one record, and the index is whole.
			b.egraphMu.RLock()
			defer b.egraphMu.RUnlock()
			require.Len(t, b.reads.terms, 1, "the record that isn't whole is left out")
			require.Empty(t, b.readIndexErrorsLocked())
		})
	}
}

// A row that has expired when a bundle is merged brings no records: the entry
// it lands on answers no call, and a call at another commit is not given an
// entry that has expired. The reads of a row that hasn't expired, a root's
// dependency here, are indexed.
func TestAnExpiredRowBringsNoReads(t *testing.T) {
	t.Parallel()
	for name, expired := range map[string]bool{"a live row": false, "an expired row": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newReadTransferTest(t)
			h.index(true, "one")
			root := persistedListTestResult(t, h.ctx, h.a, h.srv, "root", &transferTestValue{Text: "root"})
			transferTestDependency(h.a, h.ctx, root, h.value)
			bundle := exportTestBundle(t, h.ctx, h.a, root)
			carried := 0
			for i := range bundle.Values {
				if bundle.Values[i].SenderNumber != uint64(h.target().id) {
					continue
				}
				carried = len(bundle.Values[i].Reads)
				if expired {
					bundle.Values[i].ExpiresAtUnix = time.Now().Add(-time.Hour).Unix()
				}
			}
			require.Equal(t, 1, carried, "the dependency carries its reads whether or not it has expired")

			b, _ := h.merge(bundle)
			if expired {
				require.Empty(t, h.find(b, "one"))
			} else {
				require.Len(t, h.find(b, "one"), 1)
			}
		})
	}
}

// The records of an entry are sent in one order, whatever order its calls were
// recorded in: the same reads make the same bundle.
func TestAnEntrysReadsAreSentInOneOrder(t *testing.T) {
	t.Parallel()
	sent := func(names ...string) [][][]string {
		h := newReadTransferTest(t)
		for _, name := range names {
			h.index(true, name)
		}
		bundle := exportTestBundle(t, h.ctx, h.a, h.value)
		var answers [][][]string
		for _, read := range bundle.Values[0].Reads {
			answers = append(answers, read.Answers)
		}
		return answers
	}
	first := sent("a", "b", "c")
	require.Len(t, first, 3)
	require.Equal(t, first, sent("c", "a", "b"))
}

// An engine takes the note of a merge of a Cloud entry after the entry's reads
// are indexed: they move the entry's transfer revision, so a note taken before
// them is of a revision the entry has already left, and the next merge of the
// same record would teach the entry again as if something had changed it.
func TestAnEntryMergedWithItsReadsIsUnchangedAtTheNextMerge(t *testing.T) {
	t.Parallel()
	h := newReadTransferTest(t)
	h.index(true, "one")
	bundle := exportTestBundle(t, h.ctx, h.a, h.value)
	// The Cloud sends a record at a stamp of its cache.
	bundle.SenderCache = "cache-a"
	bundle.Values[0].SenderStamp = 1

	ctx, b, _ := transferTestCache(t)
	first := unchangedRowsTestLand(t, ctx, b, bundle)
	require.Equal(t, 1, first.Rows.Created)
	require.Len(t, h.find(b, "one"), 1, "the entry's reads are indexed")
	again := unchangedRowsTestLand(t, ctx, b, bundle)
	require.Equal(t, 1, again.Rows.Kept)
	require.Equal(t, 1, again.Rows.Unchanged, "the same record at the same stamp teaches nothing again")
}

// An entry whose expired value is replaced in place keeps none of the read
// records of the value it replaces: they answered a call at another commit
// with that value, and the entry holds another one. It has those of the calls
// that made or returned the new value, which a merge brings and a call that
// runs again records.
func TestAnEntryReplacedInPlaceKeepsNoReadsOfTheValueItReplaced(t *testing.T) {
	t.Parallel()
	// expired is an entry with the records of a call that made it and of a call
	// that returned it, released and expired, so that nothing uses it.
	expired := func(t *testing.T) *readTransferTest {
		h := newReadTransferTest(t)
		h.index(true, "old")
		h.index(false, "old, of a call that returned it")
		require.NoError(t, h.a.ReleaseSession(h.ctx, "test-session"))
		mergeTestExpire(h.a, h.target())
		return h
	}
	t.Run("a merge replaces it", func(t *testing.T) {
		t.Parallel()
		sender := newReadTransferTest(t)
		sender.index(true, "new")
		bundle := exportTestBundle(t, sender.ctx, sender.a, sender.value)

		h := expired(t)
		reply, err := h.a.MergeValues(h.ctx, cloudCacheID, bundle)
		require.NoError(t, err)
		require.Equal(t, 1, reply.Rows.Replaced)
		require.Len(t, h.find(h.a, "new"), 1, "the records the merge brings")
		require.Empty(t, h.find(h.a, "old"))
		require.Empty(t, h.find(h.a, "old, of a call that returned it"))
		h.a.egraphMu.RLock()
		defer h.a.egraphMu.RUnlock()
		require.Empty(t, h.a.readIndexErrorsLocked())
	})
	t.Run("a call that runs again replaces it", func(t *testing.T) {
		t.Parallel()
		h := expired(t)
		// The call runs again in a session of its own, as the entry's recipe is
		// asked for after its value expired.
		value := &transferTestValue{Text: "run again"}
		frame := &ResultCall{Kind: ResultCallKindField, Field: "reader", Type: NewResultCallType(value.Type()), FollowsFromInputs: true}
		again, err := h.a.GetOrInitCall(h.ctx, "session-b", h.srv, &CallRequest{ResultCall: frame, IsPersistable: true}, func(context.Context) (AnyResult, error) {
			return NewResultForCall(value, frame)
		})
		require.NoError(t, err)
		require.Equal(t, h.target().id, again.cacheSharedResult().id, "the entry is replaced in place")
		require.Empty(t, h.find(h.a, "old"))
		require.Empty(t, h.find(h.a, "old, of a call that returned it"))
		h.index(true, "new")
		require.Len(t, h.find(h.a, "new"), 1)
		h.a.egraphMu.RLock()
		defer h.a.egraphMu.RUnlock()
		require.Empty(t, h.a.readIndexErrorsLocked())
	})
}

// An engine merges only the bundles of its own version: a bundle that is the
// version before, which has no reads, is refused.
func TestAVersionOfAnotherBundleIsRefused(t *testing.T) {
	t.Parallel()
	h := newReadTransferTest(t)
	h.index(true, "one")
	bundle := exportTestBundle(t, h.ctx, h.a, h.value)
	require.Equal(t, ValueBundleVersion, bundle.Version)

	ctx, b, _ := transferTestCache(t)
	bundle.Version = ValueBundleVersion - 1
	_, err := b.MergeValues(ctx, cloudCacheID, bundle)
	require.ErrorContains(t, err, fmt.Sprintf("unsupported value bundle version %d", bundle.Version))
}

// An entry's reads are part of what an export carries of it, so that a
// recipient that merged the entry before a call of it was recorded is sent the
// reads: indexing a term of the calls that made the entry moves the entry's
// transfer revision, and a term of another call, which no bundle carries with
// the entry, doesn't.
func TestAnEntrysReadsMoveItsTransferRevision(t *testing.T) {
	t.Parallel()
	h := newReadTransferTest(t)
	revision := func() uint64 {
		h.a.egraphMu.RLock()
		defer h.a.egraphMu.RUnlock()
		return h.target().transferRevision
	}
	start := revision()
	foreign := h.index(false, "foreign")
	require.Equal(t, start, revision(), "a record of another call is not carried with the entry")
	own := h.index(true, "own")
	require.Equal(t, start+1, revision())
	h.index(true, "foreign")
	require.Equal(t, start+2, revision(), "the call that made the entry read what another call did: its record is the entry's now")
	require.True(t, foreign.ownCall)

	h.a.egraphMu.Lock()
	h.a.removeReadTermLocked(own)
	h.a.egraphMu.Unlock()
	require.Equal(t, start+3, revision(), "the entry no longer carries the record")
}

// A recipient that knows an entry as it was sent gets it held, and gets its
// reads in full once a call of the entry has recorded one.
func TestAnEntryKnownBeforeItsReadsIsSentThemInFull(t *testing.T) {
	t.Parallel()
	h := newReadTransferTest(t)
	known := NewKnownRows()
	export := func() ExportedValues {
		var out ExportedValues
		require.NoError(t, h.a.WithExportedValues(h.ctx, ValueSelection{Roots: []AnyResult{h.value}, Known: known}, config.RefConfig{}, func(_ context.Context, values *ExportedValues) error {
			out = *values
			return nil
		}))
		return out
	}
	first := export()
	require.Empty(t, first.Bundle.Values[0].Held)
	require.Empty(t, first.Bundle.Values[0].Reads)
	known.Merged(first.Rows)

	require.NotEmpty(t, export().Bundle.Values[0].Held, "an entry the recipient merged, unchanged, is sent held")

	h.index(true, "one")
	again := export()
	require.Empty(t, again.Bundle.Values[0].Held, "an entry whose reads came after is sent in full")
	require.Len(t, again.Bundle.Values[0].Reads, 1)
}

// A class travels as the digests of the answer's entry, in the order a call
// finds it by, with the labeled digests of the class: a manifest digest names a
// workspace read by its files before its content is known, so it is never
// dropped for another.
func TestAReadClassTravelsAsItsDigests(t *testing.T) {
	t.Parallel()
	h := newReadTransferTest(t)
	manifest := call.ExtraDigest{Digest: digest.FromString("manifest"), Label: call.ExtraDigestLabelManifest}
	content := call.ExtraDigest{Digest: digest.FromString("content"), Label: call.ExtraDigestLabelContent}
	now := time.Now().Unix()

	// a class no entry holds has its digests, those with a label first
	var scalar, noMember, member capturedClass
	recipe, err := recipeDigestForCachedResult(h.a, h.input.cacheSharedResult().id, map[sharedResultID]struct{}{})
	require.NoError(t, err)
	h.a.egraphMu.Lock()
	scalarClass := h.a.ensureEqClassForDigestLocked(h.ctx, readTransferAnswer("scalar"))
	scalar = h.a.captureReadClassLocked(scalarClass, now)
	class := h.a.ensureEqClassForDigestLocked(h.ctx, digest.FromString("recipe-0").String())
	for i := 1; i < 20; i++ {
		h.a.mergeEqClassesLocked(h.ctx, class, h.a.ensureEqClassForDigestLocked(h.ctx, digest.FromString("recipe-"+string(rune('a'+i))).String()))
	}
	root := h.a.eqClassRootLocked(class)
	h.a.eqClassExtraDigests[root] = withExtraDigests(h.a.eqClassExtraDigests[root], content, manifest)
	noMember = h.a.captureReadClassLocked(root, now)
	// the class of an entry has its recipe's digest and the labeled digests
	inputClass := h.a.eqClassRootLocked(h.a.egraphDigestToClass[recipe.String()])
	h.a.eqClassExtraDigests[inputClass] = withExtraDigests(h.a.eqClassExtraDigests[inputClass], content, manifest)
	member = h.a.captureReadClassLocked(inputClass, now)
	h.a.egraphMu.Unlock()

	digestsOf := func(class capturedClass, first string) ([]string, int) { return class.digests(h.a, first) }
	digests, left := digestsOf(scalar, "")
	require.Equal(t, []string{readTransferAnswer("scalar")}, digests)
	require.Zero(t, left)
	// The class has twenty digests and two labeled ones.
	digests, left = digestsOf(noMember, "")
	require.Len(t, digests, maxClassDigests)
	require.Equal(t, []string{manifest.Digest.String(), content.Digest.String()}, digests[:2], "the manifest digest first, then the content digest")
	require.Equal(t, 22-maxClassDigests, left)
	named := readTransferAnswer("the input's own")
	digests, left = digestsOf(noMember, named)
	require.Len(t, digests, maxClassDigests)
	require.Equal(t, []string{named, manifest.Digest.String()}, digests[:2], "the digest a call names its input by goes first")
	require.Equal(t, 23-maxClassDigests, left)

	digests, left = digestsOf(member, "")
	require.Equal(t, []string{recipe.String(), manifest.Digest.String(), content.Digest.String()}, digests,
		"the recipe digest, which names the entry as an answer, then the manifest digest and the content digest")
	require.Zero(t, left)
}

// The class of an answer that is an entry of a call with a manifest digest and
// no content digest, whose receiver has a content digest, travels as the
// digests the class has: the manifest digest is among them, so an engine that
// holds none of the entries of the class finds the record by the manifest digest
// of a call it has not run. Such an entry is named by its recipe digest, which
// is not the content-preferred digest of its frame: the class holds only the
// first of them.
func TestTheManifestDigestOfAnAnswerWithNoContentDigestTravelsWithTheRecord(t *testing.T) {
	t.Parallel()
	h := newReadTransferTest(t)
	receiver := persistedListTestResult(t, h.ctx, h.a, h.srv, "receiver", &transferTestValue{Text: "the receiver"})
	require.NoError(t, h.a.TeachContentDigest(h.ctx, receiver, digest.FromString("the receiver's content")))
	manifest := digest.FromString("files")
	value := &transferTestValue{Text: "the file"}
	frame := &ResultCall{
		Kind:              ResultCallKindField,
		Field:             "file",
		Receiver:          &ResultCallRef{ResultID: uint64(resultID(receiver))},
		Type:              NewResultCallType(value.Type()),
		FollowsFromInputs: true,
		ExtraDigests:      []call.ExtraDigest{{Label: call.ExtraDigestLabelManifest, Digest: manifest}},
	}
	read, err := h.a.GetOrInitCall(h.ctx, "test-session", h.srv, &CallRequest{ResultCall: frame, IsPersistable: true}, func(context.Context) (AnyResult, error) {
		return NewResultForCall(value, frame)
	})
	require.NoError(t, err)
	recipe, err := recipeDigestForCachedResult(h.a, resultID(read), map[sharedResultID]struct{}{})
	require.NoError(t, err)
	contentPreferred, err := contentPreferredDigestForCachedResult(h.a, resultID(read), map[sharedResultID]struct{}{})
	require.NoError(t, err)
	require.NotEqual(t, recipe, contentPreferred, "the frame has no content digest of its own, so its content-preferred digest is not its recipe digest")

	// What the collector records of a read that returns the entry: the class
	// its answer names.
	answer, err := h.a.readAnswer(h.ctx, read)
	require.NoError(t, err)
	require.Equal(t, recipe.String(), answer)
	h.index(true, "unused", func(rec *ReadRecord) {
		rec.AnswerEqIDs = []eqClassID{h.a.ensureEqClassForDigestLocked(h.ctx, answer)}
	})

	bundle := exportTestBundle(t, h.ctx, h.a, h.value)
	require.Len(t, bundle.Values[0].Reads, 1)
	require.Len(t, bundle.Values[0].Reads[0].Answers, 1)
	require.Equal(t, []string{recipe.String(), manifest.String()}, bundle.Values[0].Reads[0].Answers[0], "the recipe digest of the entry, then the manifest digest")

	b, number := h.merge(bundle)
	b.egraphMu.RLock()
	defer b.egraphMu.RUnlock()
	terms := b.readTermsForDigestsLocked(h.base, h.plan.Digest, []string{h.inputDigest}, []string{manifest.String()})
	require.Len(t, terms, 1, "the record is found by a manifest digest, with no entry of the class here")
	require.Equal(t, sharedResultID(number), terms[0].targetID)
}
