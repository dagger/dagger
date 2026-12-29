package dagql

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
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
	enc, _, err := storedBodyCodec()
	require.NoError(t, err)
	return base64.StdEncoding.EncodeToString(enc.EncodeAll(raw, nil))
}

// callReadsTestReport is what a call that returned the entry of the harness
// would report of term: a call of a request that is not its entry's recipe.
func callReadsTestReport(h *readTransferTest, term *ReadTerm) callReadReport {
	h.a.egraphMu.RLock()
	defer h.a.egraphMu.RUnlock()
	return callReadReport{
		read:    h.a.captureReadTermLocked(term, time.Now().Unix()),
		request: digest.FromString("a call that returned the entry"),
		entry:   h.target().entryFrameLocked(),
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
	require.Equal(t, storedReadsTestJSON(t, []TransferredRead{ran}), storedReadsTestJSON(t, []TransferredRead{answered}))
}

// A call whose request is the recipe of the entry it returned reports none: it
// made an entry beside another entry of its recipe, the Cloud keeps no call for
// it (newKeptCall), and the record would have none to go with.
func TestACallOfTheRecipeOfItsEntryReportsNone(t *testing.T) {
	t.Parallel()
	h := newReadTransferTest(t)
	term := h.index(false, "a")
	report := callReadsTestReport(h, term)

	payload, omitted := h.a.encodeCallReads(report)
	require.NotEmpty(t, payload, "a call of another recipe reports")
	require.Zero(t, omitted)

	recipe, err := report.entry.recipeDigest(h.a)
	require.NoError(t, err)
	report.request = recipe
	payload, omitted = h.a.encodeCallReads(report)
	require.Empty(t, payload)
	require.Zero(t, omitted)
}

// The Cloud keeps the record a call's span reports with the call, on the entry
// the call returned, apart from the records of the calls that made the entry.
func TestTheCloudKeepsTheRecordASpanReportsWithACall(t *testing.T) {
	t.Parallel()
	ctx, cloud := storedPartTestCache(t, WithBlobStore())
	test := newCallRecordTest(t, ctx, cloud)
	payload, want := callReadsTestRecord(t, "answer")
	desc := test.span(t, true, 0)
	desc.Reads = payload
	test.attach(t, ctx, desc)

	built, err := cloud.StoredBundle(ctx, []uint64{test.number}, time.Now().Unix(), nil)
	require.NoError(t, err)
	require.Len(t, built.Bundle.Calls, 1)
	require.Equal(t, storedReadsTestJSON(t, []TransferredRead{want}), storedReadsTestJSON(t, built.Bundle.Values[0].ReturnedReads))
	require.Empty(t, built.Bundle.Values[0].Reads)
	require.NotZero(t, keptReadsTestEstimate(cloud))

	// The same record, reported again, is kept once.
	test.attach(t, ctx, desc)
	again, err := cloud.StoredBundle(ctx, []uint64{test.number}, time.Now().Unix(), nil)
	require.NoError(t, err)
	require.Len(t, again.Bundle.Values[0].ReturnedReads, 1)
}

// The record of a call the entry doesn't keep, because it keeps a call of its
// term, is kept all the same.
func TestASpansRecordIsKeptWhenItsCallIsNot(t *testing.T) {
	t.Parallel()
	test := newReceiverCallTest(t)
	requestA, err := test.frame.deriveRecipeDigest(test.producer)
	require.NoError(t, err)
	payload, want := callReadsTestRecord(t, "of b")
	test.reads = payload
	test.attachCallOnB(t, false, 0)
	require.Equal(t, []digest.Digest{requestA}, keptCallRequests(test.cloud, test.number), "B's call is not kept")
	built, err := test.cloud.StoredBundle(test.ctx, []uint64{test.number}, time.Now().Unix(), nil)
	require.NoError(t, err)
	require.Len(t, built.Bundle.Calls, 1)
	returned := 0
	for _, value := range built.Bundle.Values {
		if len(value.ReturnedReads) > 0 {
			returned++
			require.Equal(t, storedReadsTestJSON(t, []TransferredRead{want}), storedReadsTestJSON(t, value.ReturnedReads), "what B's call reported")
		}
	}
	require.Equal(t, 1, returned)
}

// A record that can't be kept is left out with a log, and the holding and the
// call it came with are kept: what a function read is a cache of what it does.
// So is the record of a call that expired, which no engine may hit.
func TestARecordASpanReportsThatCanNotBeKeptLeavesTheHoldingAndItsCall(t *testing.T) {
	t.Parallel()
	_, good := callReadsTestRecord(t, "answer")
	noBase, noSteps, noPlan := good, good, good
	noBase.Base, noSteps.Steps, noPlan.Plan = "", nil, ""
	emptyClass, notDigest := good, good
	emptyClass.Answers = [][]string{{}}
	notDigest.Answers = [][]string{{"nonsense"}}
	enc, _, err := storedBodyCodec()
	require.NoError(t, err)
	for _, tc := range []struct {
		name    string
		payload string
		// withCall is whether the span carries the call; expires, an expiry
		// that has passed
		withCall, expired bool
		// kept is whether the call is kept
		kept bool
	}{
		{name: "not base64", payload: "not base64!", withCall: true, kept: true},
		{name: "not compressed", payload: base64.StdEncoding.EncodeToString([]byte("not compressed")), withCall: true, kept: true},
		{name: "not a record", payload: base64.StdEncoding.EncodeToString(enc.EncodeAll([]byte("not a record"), nil)), withCall: true, kept: true},
		{name: "no base", payload: callReadsTestEncode(t, noBase), withCall: true, kept: true},
		{name: "no plan", payload: callReadsTestEncode(t, noPlan), withCall: true, kept: true},
		{name: "no steps", payload: callReadsTestEncode(t, noSteps), withCall: true, kept: true},
		{name: "a class of no digests", payload: callReadsTestEncode(t, emptyClass), withCall: true, kept: true},
		{name: "a digest that is not one", payload: callReadsTestEncode(t, notDigest), withCall: true, kept: true},
		{name: "an expired call", payload: callReadsTestEncode(t, good), withCall: true, expired: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cloud := storedPartTestCache(t, WithBlobStore())
			test := newCallRecordTest(t, ctx, cloud)
			expires := int64(0)
			if tc.expired {
				expires = time.Now().Add(-time.Hour).Unix()
			}
			desc := test.span(t, tc.withCall, expires)
			desc.Reads = tc.payload
			test.attach(t, ctx, desc)
			require.Equal(t, tc.kept, len(keptCallRequests(cloud, test.number)) == 1, "the call")
			require.Empty(t, keptReadsTestState(t, cloud), "no record")
			require.Zero(t, keptReadsTestEstimate(cloud))
			_, err := cloud.StoredBundle(ctx, []uint64{test.number}, time.Now().Unix(), nil)
			require.NoError(t, err, "the holding is kept")
		})
	}
}

// A function that read nothing of the commit has a plan of no steps, which is a
// record like any other: a call of it that returned another call's entry
// reports it, the Cloud keeps it, and an engine that is sent it answers by it.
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

	ctx, cloud := storedPartTestCache(t, WithBlobStore())
	test := newCallRecordTest(t, ctx, cloud)
	desc := test.span(t, true, 0)
	desc.Reads = payload
	test.attach(t, ctx, desc)
	request, err := test.frame.deriveRecipeDigest(test.producer)
	require.NoError(t, err)
	file := unchangedRowsTestBuild(t, ctx, cloud, &HeldBy{Calls: func(r digest.Digest) bool { return r == request }}, test.number)
	require.Len(t, file.Calls, 1)
	require.Len(t, file.Values[0].ReturnedReads, 1, "the Cloud keeps the record")

	engineCtx, engine, _ := transferTestCache(t)
	unchangedRowsTestLand(t, engineCtx, engine, file)
	engine.egraphMu.RLock()
	defer engine.egraphMu.RUnlock()
	require.Len(t, engine.readTermsForDigestsLocked(h.base, none.Digest, []string{h.inputDigest}, nil), 1, "the engine answers by it")
	require.Empty(t, engine.readIndexErrorsLocked())
}

// A record a call reported while its entry's value was expired goes with the
// old value when the new one arrives, and the call stays: a known limit, which
// the next report of the record repairs.
func TestARecordReportedForAnExpiredValueGoesWhenTheNewValueArrives(t *testing.T) {
	t.Parallel()
	ctx, cloud := storedPartTestCache(t, WithBlobStore())
	test := newCallRecordTest(t, ctx, cloud)
	entry := storedBundleTestEntry(cloud, test.number)
	mergeTestExpire(cloud, entry)
	payload, _ := callReadsTestRecord(t, "answer")
	desc := test.span(t, true, 0)
	desc.Reads = payload
	callReads := func() int {
		cloud.egraphMu.RLock()
		defer cloud.egraphMu.RUnlock()
		n := 0
		n += len(entry.returnedReadsLocked())
		return n
	}
	test.attach(t, ctx, desc)
	require.Equal(t, 1, callReads(), "the record of the call is kept while the value is expired")

	freshCtx, fresh, freshSrv := transferTestCache(t)
	inner := persistedListTestResult(t, freshCtx, fresh, freshSrv, "inner", &transferTestValue{Text: "inner"})
	reply, err := cloud.MergeValues(ctx, "cache-a", exportTestBundle(t, freshCtx, fresh, inner))
	require.NoError(t, err)
	require.Equal(t, 1, reply.Rows.Replaced)
	require.Len(t, keptCallRequests(cloud, test.number), 1, "the call stays")
	require.Zero(t, callReads(), "the record goes with the value it was reported for")

	test.attach(t, ctx, desc)
	require.Equal(t, 1, callReads(), "the call's next report keeps it")
}

// The Cloud keeps a record as the engine sent it, and doesn't make its plan
// again: an engine checks the plan when it indexes the record, and the Cloud
// trusts the engines of its organization.
func TestTheCloudKeepsARecordASpanReportsAsSent(t *testing.T) {
	t.Parallel()
	ctx, cloud := storedPartTestCache(t, WithBlobStore())
	test := newCallRecordTest(t, ctx, cloud)
	_, good := callReadsTestRecord(t, "answer")
	sent := good
	sent.Plan = digest.FromString("a plan its steps do not have")
	desc := test.span(t, true, 0)
	desc.Reads = callReadsTestEncode(t, sent)
	test.attach(t, ctx, desc)

	built, err := cloud.StoredBundle(ctx, []uint64{test.number}, time.Now().Unix(), nil)
	require.NoError(t, err)
	require.Len(t, built.Bundle.Calls, 1)
	require.Equal(t, storedReadsTestJSON(t, []TransferredRead{sent}), storedReadsTestJSON(t, built.Bundle.Values[0].ReturnedReads))
}

// The record is made before the hold, as the call is: the hold takes both from
// the preparation.
func TestPreparedRemoteHoldingKeepsItsRecord(t *testing.T) {
	t.Parallel()
	ctx, cloud := storedPartTestCache(t, WithBlobStore())
	test := newCallRecordTest(t, ctx, cloud)
	key := HolderKey{Cache: "cache-a", Number: uint64(test.inner.cacheSharedResult().id)}
	payload, want := callReadsTestRecord(t, "answer")
	desc := test.span(t, true, 0)
	desc.Reads = payload
	prepared := PrepareRemoteHolding(key, desc)
	desc.Call, desc.Reads = "", ""
	w := cloud.HoldRemoteWrites()
	_, err := w.AttachPreparedRemoteHolding(ctx, key, desc, prepared)
	require.NoError(t, err)
	require.NoError(t, w.Release(ctx))
	built, err := cloud.StoredBundle(ctx, []uint64{test.number}, time.Now().Unix(), nil)
	require.NoError(t, err)
	require.Len(t, built.Bundle.Calls, 1)
	require.Equal(t, storedReadsTestJSON(t, []TransferredRead{want}), storedReadsTestJSON(t, built.Bundle.Values[0].ReturnedReads))
}

// A record is the entry's, so a span that carries no encoding of its call, as
// a hidden call's or a large one's, still reports it, and it is sent with the
// entry.
func TestARecordReportedWithoutItsCallIsKept(t *testing.T) {
	t.Parallel()
	ctx, cloud := storedPartTestCache(t, WithBlobStore())
	test := newCallRecordTest(t, ctx, cloud)
	payload, _ := callReadsTestRecord(t, "answer")
	desc := test.span(t, false, 0)
	desc.Reads = payload
	test.attach(t, ctx, desc)
	require.Zero(t, keptCallCount(cloud, test.number))
	built, err := cloud.StoredBundle(ctx, []uint64{test.number}, time.Now().Unix(), nil)
	require.NoError(t, err)
	require.Empty(t, built.Bundle.Calls)
	require.Len(t, built.Bundle.Values, 1)
	require.Len(t, built.Bundle.Values[0].ReturnedReads, 1)
}

// A record reaches an engine without its call when the engine's check didn't
// make that call. The engine's entry takes the row's expiry all the same, as it
// does with the call, or the record would answer past it.
func TestAReturnedReadSentWithoutItsCallBringsItsExpiry(t *testing.T) {
	t.Parallel()
	for name, held := range map[string]bool{"on a held row": true, "with the record again": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cloud := storedPartTestCache(t, WithBlobStore())
			test := newCallRecordTest(t, ctx, cloud)
			now := time.Now().Unix()

			// An engine has the entry, with no expiry.
			built, err := cloud.StoredBundle(ctx, []uint64{test.number}, now, nil)
			require.NoError(t, err)
			bctx, b, _ := transferTestCache(t)
			reply, err := b.MergeValues(bctx, cloudCacheID, built.Bundle)
			require.NoError(t, err)
			require.Len(t, reply.Imported(), 1)
			number := reply.Imported()[0].ResultID
			expiry := func() int64 {
				entry := storedBundleTestEntry(b, number)
				b.egraphMu.RLock()
				defer b.egraphMu.RUnlock()
				return entry.expiresAtUnix
			}
			require.Zero(t, expiry())

			// A call returns it, with an expiry and what it read.
			expires := now + 3600
			test.attach(t, ctx, test.span(t, true, expires))
			storedReadsTestKeep(t, cloud, storedBundleTestEntry(cloud, test.number), true, storedReadsTestRead(t, "returned", 0))

			heldBy := &HeldBy{Calls: func(digest.Digest) bool { return false }}
			if held {
				heldBy.Also = func(uint64) (uint64, bool) { return math.MaxUint64, true }
			}
			later, err := cloud.StoredBundle(ctx, []uint64{test.number}, now, heldBy)
			require.NoError(t, err)
			require.Empty(t, later.Bundle.Calls)
			require.Len(t, later.Bundle.Values, 1)
			require.Equal(t, held, later.Bundle.Values[0].Held != "")
			require.Len(t, later.Bundle.Values[0].ReturnedReads, 1)
			reply, err = b.MergeValues(bctx, cloudCacheID, later.Bundle)
			require.NoError(t, err)
			require.Empty(t, reply.Stale)
			require.Equal(t, expires, expiry())
		})
	}
}
