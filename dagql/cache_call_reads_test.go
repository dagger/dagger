package dagql

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql/call"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// callReadsTestEncode is the attribute that reports read: its JSON, compressed
// and base64 encoded, as encodeCallReads writes it.
func callReadsTestEncode(t *testing.T, read TransferredRead) string {
	t.Helper()
	raw, err := json.Marshal(read)
	require.NoError(t, err)
	codecs, err := recordJSONCodec()
	require.NoError(t, err)
	return base64.StdEncoding.EncodeToString(codecs.encoder.EncodeAll(raw, nil))
}

// callReadsTestReport is what a call that returned the entry of the harness
// would report of term: a call of a request that is not its entry's recipe.
func callReadsTestReport(h *readTransferTest, term *ReadTerm) callReadReport {
	h.a.egraphMu.RLock()
	defer h.a.egraphMu.RUnlock()
	return callReadReport{
		read:    h.a.captureReadTermLocked(term, time.Now().Unix()),
		request: digest.FromString("a call that returned the entry"),
		entry:   h.target().loadResultCall(),
	}
}

// callReadsTestRecord is the record a span reports of a call that returned an
// entry of another call, as an engine makes it: the attribute that carries
// it, and the record as a bundle carries it.
func callReadsTestRecord(t *testing.T, answer string) (string, TransferredRead) {
	t.Helper()
	h := newReadTransferTest(t)
	term := h.index(false, answer)
	report := callReadsTestReport(h, term)
	payload, omitted := h.a.encodeCallReads(report)
	require.Zero(t, omitted)
	sent := h.a.transferredReads([]capturedRead{report.read}, map[*ReadPlan]json.RawMessage{})
	require.Len(t, sent, 1)
	return payload, sent[0]
}

// A call of a module function that returned the entry of another call reports
// the record of what it read, as a bundle carries it, digests for classes. The
// entry doesn't carry it: the record is the call's. A call that made its own
// entry reports none, since its entry carries the record, and neither does one
// that read the same and returned that entry.
func TestACallThatReturnedAnotherCallsEntryReportsWhatItRead(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	other := h.published("other", 2)
	hook := newReadHook("fn", ws)
	reads := func(ctx context.Context) {
		h.call(ctx, h.request("contents", ws, strArg("path", "ok")), 7)
	}

	made, own := h.functionDecided(hook, "own", func(ctx context.Context) AnyResult {
		reads(ctx)
		return nil
	})
	require.Empty(t, own.CallReads, "the entry carries the record")
	require.Zero(t, own.CallReadsOmittedBytes)

	// A call of another request that read the same, and returned that entry,
	// has the record the entry carries.
	again, same := h.functionDecided(hook, "same", func(ctx context.Context) AnyResult {
		reads(ctx)
		return made
	})
	require.Equal(t, resultID(made), resultID(again))
	require.Empty(t, same.CallReads, "the entry carries the record")
	require.Zero(t, same.CallReadsOmittedBytes)

	res, foreign := h.functionDecided(hook, "foreign", func(ctx context.Context) AnyResult {
		reads(ctx)
		return other
	})
	require.Equal(t, resultID(other), resultID(res))
	require.NotEmpty(t, foreign.CallReads)
	require.Zero(t, foreign.CallReadsOmittedBytes)
	read, err := decodeCallReads(foreign.CallReads)
	require.NoError(t, err)
	plan := h.onlyPlan(hook)
	require.Equal(t, hook.base, read.Base)
	require.Equal(t, plan.Digest, read.Plan)
	require.Len(t, read.Answers, 1)
	require.Contains(t, read.Answers[0], h.answer(7), "the answer is found by its digest")
	_, err = h.c.decodeTransferredRead(read, map[digest.Digest]*ReadPlan{})
	require.NoError(t, err, "a merge makes the record again")

	h.c.egraphMu.RLock()
	defer h.c.egraphMu.RUnlock()
	require.Empty(t, h.c.captureOwnReadsLocked(resultID(other), time.Now().Unix()), "the entry another call made carries none of this call's record")
}

// A record too large to report is left out, and the span says how large it was:
// a span is exported whole, and the call's classes can be many.
func TestARecordTooLargeToReportIsLeftOutAndSaysHowLarge(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	other := h.published("other", 2)
	hook := newReadHook("fn", ws)
	// Each read is answered by the class of an object that has as many digests
	// as a class travels by, as the class of a directory has its content, its
	// manifest, and every other name the cache knows it by.
	classed := func(ctx context.Context, i int) {
		req := h.request("contents", ws, strArg("path", fmt.Sprint("file-", i)))
		object(req)
		_, err := h.callWith(ctx, req, func(context.Context) (AnyResult, error) {
			frame := req.ResultCall.clone()
			for k := range maxClassDigests {
				label := fmt.Sprint("label-", k)
				switch k {
				case 0:
					label = call.ExtraDigestLabelContent
				case 1:
					label = call.ExtraDigestLabelManifest
				}
				frame.ExtraDigests = append(frame.ExtraDigests, call.ExtraDigest{
					Label:  label,
					Digest: digest.FromString(fmt.Sprint("digest-", i, "-", k)),
				})
			}
			return cacheTestObjectResult(t, h.srv, frame, 1000+i, nil), nil
		})
		require.NoError(t, err)
	}
	read := func(n int) *CacheDecision {
		_, decided := h.functionDecided(hook, fmt.Sprint("fn-", n), func(ctx context.Context) AnyResult {
			for i := range n {
				classed(ctx, i)
			}
			return other
		})
		return decided
	}

	few := read(3)
	require.NotEmpty(t, few.CallReads)
	require.Zero(t, few.CallReadsOmittedBytes)
	require.LessOrEqual(t, base64.StdEncoding.DecodedLen(len(few.CallReads)), maxCallReadsBytes)

	many := read(100)
	require.Empty(t, many.CallReads)
	require.Greater(t, many.CallReadsOmittedBytes, maxCallReadsBytes)
}

// A call answered by the record of the call that made the entry reports none:
// its record is the one the entry carries.
func TestACallAnsweredByTheEntrysOwnRecordReportsNone(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5, "noise": 1})
	w.evidence = NewCacheDecision()
	w.value(1, "fnEvidence", "t")
	require.Equal(t, CacheOutcomeExecuted, w.evidence.Outcome)
	require.Empty(t, w.evidence.CallReads)

	w.evidence = NewCacheDecision()
	res, err := w.call(2, "fnEvidence", "t")
	require.NoError(t, err)
	require.True(t, res.HitCache())
	require.Equal(t, CacheHitRouteReadRecord, w.evidence.HitRoute)
	require.Empty(t, w.evidence.CallReads, "a record the entry carries is not reported again")
	require.Zero(t, w.evidence.CallReadsOmittedBytes)
}

// A call that a record of another commit's call answered reports the record,
// as the call that ran reported it: its entry is the one the function returned
// at the other commit, which carries no record of this call's, so a run that
// only hits holds this call and nothing else would send the record.
func TestACallAnsweredByARecordReportsItWhenItReturnedAnotherCallsEntry(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5, "noise": 1})

	w.evidence = NewCacheDecision()
	made, err := w.call(1, "fnForeign", "t")
	require.NoError(t, err)
	require.Equal(t, CacheOutcomeExecuted, w.evidence.Outcome)
	require.NotEmpty(t, w.evidence.CallReads, "the call that ran reports its record")
	ran, err := decodeCallReads(w.evidence.CallReads)
	require.NoError(t, err)

	w.evidence = NewCacheDecision()
	served, err := w.call(2, "fnForeign", "t")
	require.NoError(t, err)
	require.True(t, served.HitCache())
	require.Equal(t, CacheHitRouteReadRecord, w.evidence.HitRoute)
	require.Equal(t, resultID(made), resultID(served), "the entry the function returned at commit 1")
	require.NotEmpty(t, w.evidence.CallReads, "the call that was answered reports it too")
	answered, err := decodeCallReads(w.evidence.CallReads)
	require.NoError(t, err)
	require.Equal(t, ran, answered)
}

// A call whose request is the recipe of the entry it returned reports none: it
// made an entry beside another entry of its recipe, no store keeps a call for it
// (callToKeep), and the record would have none to go with.
func TestACallOfTheRecipeOfItsEntryReportsNone(t *testing.T) {
	t.Parallel()
	h := newReadTransferTest(t)
	term := h.index(false, "a")
	report := callReadsTestReport(h, term)

	payload, omitted := h.a.encodeCallReads(report)
	require.NotEmpty(t, payload, "a call of another recipe reports")
	require.Zero(t, omitted)

	recipe, err := report.entry.deriveRecipeDigest(h.a)
	require.NoError(t, err)
	report.request = recipe
	payload, omitted = h.a.encodeCallReads(report)
	require.Empty(t, payload)
	require.Zero(t, omitted)
}

// A function that read nothing of the commit has a plan of no steps, which is a
// record like any other: a call of it that returned another call's entry
// reports it, a store keeps it, and an engine that is sent it answers by it.
func TestACallThatReadNothingReportsAPlanOfNoSteps(t *testing.T) {
	t.Parallel()
	h := newReadTransferTest(t)
	none, err := NewReadPlan(nil, h.a.readRefDigest)
	require.NoError(t, err)
	term := h.index(false, "unused", func(rec *ReadRecord) {
		rec.Plan = none
		rec.AnswerEqIDs = nil
	})
	payload, omitted := h.a.encodeCallReads(callReadsTestReport(h, term))
	require.NotEmpty(t, payload, "a plan of no steps is reported")
	require.Zero(t, omitted)
	read, err := decodeCallReads(payload)
	require.NoError(t, err)
	require.JSONEq(t, "[]", string(read.Steps), "no steps is an empty list, and not null")

	test := newCallRecordTest(t)
	row := test.span(t, true, 0)
	row.Reads = payload
	test.store.observe(row)
	file := test.store.bundle(test.number)
	require.Len(t, file.Calls, 1)
	require.Len(t, file.Values[0].ReturnedReads, 1, "the store has the record")

	engineCtx, engine, _ := transferTestCache(t)
	unchangedRowsTestLand(t, engineCtx, engine, file)
	engine.egraphMu.RLock()
	defer engine.egraphMu.RUnlock()
	require.Len(t, engine.readTermsForDigestsLocked(h.base, none.Digest, []string{h.inputDigest}, nil), 1, "the engine answers by it")
	require.Empty(t, engine.readIndexErrorsLocked())
}

// A record that can't be read is left out with a log, and the call it came with is taken:
// what a function read is a cache of what it does.
func TestARecordASpanReportsThatCanNotBeReadLeavesItsCall(t *testing.T) {
	t.Parallel()
	_, good := callReadsTestRecord(t, "answer")
	noBase, noSteps, noPlan := good, good, good
	noBase.Base, noSteps.Steps, noPlan.Plan = "", nil, ""
	emptyClass, notDigest := good, good
	emptyClass.Answers = [][]string{{}}
	notDigest.Answers = [][]string{{"nonsense"}}
	codecs, err := recordJSONCodec()
	require.NoError(t, err)
	test := newCallRecordTest(t)
	for name, payload := range map[string]string{
		"not base64":               "not base64!",
		"not compressed":           base64.StdEncoding.EncodeToString([]byte("not compressed")),
		"not a record":             base64.StdEncoding.EncodeToString(codecs.encoder.EncodeAll([]byte("not a record"), nil)),
		"no base":                  callReadsTestEncode(t, noBase),
		"no plan":                  callReadsTestEncode(t, noPlan),
		"no steps":                 callReadsTestEncode(t, noSteps),
		"a class of no digests":    callReadsTestEncode(t, emptyClass),
		"a digest that is not one": callReadsTestEncode(t, notDigest),
	} {
		row := test.span(t, true, 0)
		row.Reads = payload
		sent, read := ReadSentCall(row)
		require.NotNil(t, sent, name)
		require.Nil(t, read, name)
	}
}

// A store keeps a record as the engine sent it, and doesn't make its plan again: an engine
// checks the plan when it indexes the record, and the store trusts the engines of its
// organization.
func TestARecordASpanReportsIsReadAsSent(t *testing.T) {
	t.Parallel()
	_, sent := callReadsTestRecord(t, "answer")
	sent.Plan = digest.FromString("a plan its steps do not have")
	row := newCallRecordTest(t).span(t, true, 0)
	row.Reads = callReadsTestEncode(t, sent)
	_, read := ReadSentCall(row)
	require.Equal(t, &sent, read)
}

// A record can reach an engine without the call that read it. The engine's entry takes
// the row's expiry all the same, as it does with the call, or the record would answer
// past it.
func TestAReturnedReadSentWithoutItsCallBringsItsExpiry(t *testing.T) {
	t.Parallel()
	for name, held := range map[string]bool{"on a held row": true, "with the record again": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			test := newCallRecordTest(t)

			// An engine has the entry, with no expiry.
			ctx, b, _ := transferTestCache(t)
			reply, err := b.MergeValues(ctx, cloudCacheID, test.store.bundle(test.number))
			require.NoError(t, err)
			require.Len(t, reply.Imported(), 1)
			entry := entryForTest(b, reply.Imported()[0].ResultID)
			expiry := func() int64 {
				b.egraphMu.RLock()
				defer b.egraphMu.RUnlock()
				return entry.expiresAtUnix
			}
			require.Zero(t, expiry())

			// A call returns it, with an expiry and what it read.
			expires := time.Now().Add(time.Hour).Unix()
			row := test.span(t, true, expires)
			row.Reads, _ = callReadsTestRecord(t, "returned")
			test.store.observe(row)
			var has []uint64
			if held {
				has = []uint64{test.number}
			}
			later := test.store.bundleFor(has, test.number)
			later.Calls, later.InputDigests = nil, nil
			require.Len(t, later.Values, 1)
			require.Equal(t, held, later.Values[0].Held != "")
			require.Len(t, later.Values[0].ReturnedReads, 1)
			reply, err = b.MergeValues(ctx, cloudCacheID, later)
			require.NoError(t, err)
			require.Empty(t, reply.Stale)
			require.Equal(t, expires, expiry())
		})
	}
}
