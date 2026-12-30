package dagql

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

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
	payload, omitted := h.a.encodeCallReads([]*callReadReport{&report})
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
	read := onlyCallRead(t, foreign.CallReads)
	plan := h.onlyPlan(hook)
	require.Equal(t, hook.base, read.Base)
	require.Equal(t, plan.Digest, read.Plan)
	require.Len(t, read.Answers, 1)
	require.Contains(t, read.Answers[0], h.answer(7), "the answer is found by its digest")
	_, err := h.c.decodeTransferredRead(read, map[digest.Digest]*ReadPlan{})
	require.NoError(t, err, "a merge makes the record again")

	h.c.egraphMu.RLock()
	defer h.c.egraphMu.RUnlock()
	require.Empty(t, h.c.captureOwnReadsLocked(resultID(other), time.Now().Unix()), "the entry another call made carries none of this call's record")
}

// A record too large to report is left out, and the span says how large it was:
// a span is exported whole, and the call's classes can be many. What binds a call to the
// entry for a time is reported beside its record, and without it.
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
	read := func(n int, ttl int64) (*CacheDecision, []TransferredRead) {
		req := h.request(fmt.Sprint("fn-", n, "-", ttl), nil)
		req.ReadMetadata.PlanHook, req.TTL, req.CacheEvidence = hook, ttl, NewCacheDecision()
		_, err := h.callWith(h.ctx, req, func(ctx context.Context) (AnyResult, error) {
			for i := range n {
				classed(ctx, i)
			}
			return other, nil
		})
		require.NoError(t, err)
		if req.CacheEvidence.CallReads == "" {
			return req.CacheEvidence, nil
		}
		require.LessOrEqual(t, base64.StdEncoding.DecodedLen(len(req.CacheEvidence.CallReads)), maxCallReadsBytes)
		reads, err := protocol.DecodeCallReads(req.CacheEvidence.CallReads)
		require.NoError(t, err)
		return req.CacheEvidence, reads
	}

	few, reads := read(3, 0)
	require.Len(t, reads, 1)
	require.Zero(t, few.CallReadsOmittedBytes)
	require.True(t, few.ReuseRecorded)
	plan := reads[0].Plan

	many, reads := read(100, 0)
	require.Empty(t, reads)
	require.Greater(t, many.CallReadsOmittedBytes, maxCallReadsBytes)
	require.False(t, many.ReuseRecorded, "nothing says how a later call finds the entry")

	few, reads = read(3, 3600)
	require.Len(t, reads, 2)
	require.Equal(t, bindingPlan().Digest, reads[0].Plan)
	require.Equal(t, plan, reads[1].Plan)
	require.NotZero(t, reads[0].ExpiresAtUnix)
	require.Zero(t, few.CallReadsOmittedBytes)
	require.True(t, few.ReuseRecorded)

	many, reads = read(100, 3600)
	require.Len(t, reads, 1)
	require.Equal(t, bindingPlan().Digest, reads[0].Plan)
	require.Greater(t, many.CallReadsOmittedBytes, maxCallReadsBytes)
	require.True(t, many.ReuseRecorded)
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
	ran := onlyCallRead(t, w.evidence.CallReads)

	w.evidence = NewCacheDecision()
	served, err := w.call(2, "fnForeign", "t")
	require.NoError(t, err)
	require.True(t, served.HitCache())
	require.Equal(t, CacheHitRouteReadRecord, w.evidence.HitRoute)
	require.Equal(t, resultID(made), resultID(served), "the entry the function returned at commit 1")
	require.NotEmpty(t, w.evidence.CallReads, "the call that was answered reports it too")
	require.Equal(t, ran, onlyCallRead(t, w.evidence.CallReads))
}

// A call whose request is the recipe of the entry it returned reports none: it
// made an entry beside another entry of its recipe, no store keeps a call for it,
// and the record would have none to go with.
func TestACallOfTheRecipeOfItsEntryReportsNone(t *testing.T) {
	t.Parallel()
	h := newReadTransferTest(t)
	term := h.index(false, "a")
	report := callReadsTestReport(h, term)

	payload, omitted := h.a.encodeCallReads([]*callReadReport{&report})
	require.NotEmpty(t, payload, "a call of another recipe reports")
	require.Zero(t, omitted)

	recipe, err := report.entry.deriveRecipeDigest(h.a)
	require.NoError(t, err)
	report.request = recipe
	payload, omitted = h.a.encodeCallReads([]*callReadReport{&report})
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
	report := callReadsTestReport(h, term)
	payload, omitted := h.a.encodeCallReads([]*callReadReport{&report})
	require.NotEmpty(t, payload, "a plan of no steps is reported")
	require.Zero(t, omitted)
	read := onlyCallRead(t, payload)
	require.JSONEq(t, "[]", string(read.Steps), "no steps is an empty list, and not null")

	test := newCallRecordTest(t)
	row := test.span(t, true, 0)
	row.Reads = payload
	test.store.observe(row)
	file := test.store.bundle(test.number)
	require.Len(t, file.Calls, 1)
	require.Len(t, file.Rows[0].ReturnedReads, 1, "the store has the record")

	engineCtx, engine, _ := transferTestCache(t)
	unchangedRowsTestLand(t, engineCtx, engine, file)
	engine.egraphMu.RLock()
	defer engine.egraphMu.RUnlock()
	require.Len(t, engine.readTermsForDigestsLocked(h.base, none.Digest, []string{h.inputDigest}, nil), 1, "the engine answers by it")
	require.Empty(t, engine.readIndexErrorsLocked())
}

// A record can reach an engine without the call that read it. It answers no longer than
// the row that brings it is good, and the engine's entry, which other calls return too,
// is as good as it was.
func TestAReturnedReadSentWithoutItsCallExpiresWithItsRow(t *testing.T) {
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
			require.Zero(t, entry.expiresAtUnix)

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
			require.Len(t, later.Rows, 1)
			require.Equal(t, held, later.Rows[0].Held != nil)
			require.Len(t, later.Rows[0].ReturnedReads, 1)
			reply, err = b.MergeValues(ctx, cloudCacheID, later)
			require.NoError(t, err)
			require.Empty(t, reply.Stale)
			b.egraphMu.RLock()
			defer b.egraphMu.RUnlock()
			require.Zero(t, entry.expiresAtUnix)
			require.Len(t, b.reads.terms, 1)
			for _, term := range b.reads.terms {
				require.Equal(t, expires, term.expiresAtUnix)
			}
		})
	}
}

// onlyCallRead is the one record that payload has, as a call's span reports it.
func onlyCallRead(t *testing.T, payload string) TransferredRead {
	t.Helper()
	reads, err := protocol.DecodeCallReads(payload)
	require.NoError(t, err)
	require.Len(t, reads, 1)
	return reads[0]
}
