package dagql

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// storedReadsTestRead is a record an engine sends of a call that read one file
// and answered name, with extra more digests in its answer's class (up to
// seven): the more it has, the larger the record.
func storedReadsTestRead(t *testing.T, name string, extra int) TransferredRead {
	t.Helper()
	read := keptReadsTestRead(t, name)
	for i := range extra {
		read.Answers[0] = append(read.Answers[0], digest.FromString(fmt.Sprint(name, i)).String())
	}
	return read
}

// storedReadsTestReadReturning is storedReadsTestRead for a call that is given
// an entry at another commit: its record has a return.
func storedReadsTestReadReturning(t *testing.T, name string) TransferredRead {
	t.Helper()
	h := newReadTransferTest(t)
	ret := ReadReturn{Reusable: true, Rebind: true, Refs: []ReadStepRef{{Kind: ReadRefStep, Index: 0}}, Binding: []byte("where it goes")}
	h.index(true, name, func(rec *ReadRecord) { rec.Return = ret })
	read := exportTestBundle(t, h.ctx, h.a, h.value).Values[0].Reads[0]
	require.NotEmpty(t, read.Return)
	return read
}

// storedReadsTestKeep keeps reads on entry for the calls that made it, or for
// call, a call that returned it.
func storedReadsTestKeep(t *testing.T, cloud *Cache, entry *sharedResult, call *keptCall, reads ...TransferredRead) {
	t.Helper()
	for _, read := range reads {
		prepared := keptReadsTestPrepared(t, cloud, read)
		cloud.egraphMu.Lock()
		kept := cloud.keepReadLocked(entry, call, prepared)
		cloud.egraphMu.Unlock()
		require.True(t, kept)
	}
}

// storedReadsTestCloud is a Cloud with a database that holds an entry an
// engine sent, with no records, and the entry's number.
func storedReadsTestCloud(t *testing.T) (context.Context, *Cache, *readTransferTest, uint64) {
	t.Helper()
	h := newReadTransferTest(t)
	ctx, cloud := storedPersistenceTestCloud(t, filepath.Join(t.TempDir(), "cloud.db"))
	t.Cleanup(func() { require.NoError(t, cloud.CloseDiscardingPersistence()) })
	return ctx, cloud, h, keptReadsTestMerge(t, ctx, cloud, exportTestBundle(t, h.ctx, h.a, h.value))
}

// storedReadsTestJSON is each of reads as it is sent.
func storedReadsTestJSON(t *testing.T, reads []TransferredRead) []string {
	t.Helper()
	var out []string
	for _, read := range reads {
		raw, err := json.Marshal(read)
		require.NoError(t, err)
		out = append(out, string(raw))
	}
	return out
}

// storedReadsTestOnlyCall is the one call kept on the entry of number.
func storedReadsTestOnlyCall(t *testing.T, cloud *Cache, number uint64) *keptCall {
	t.Helper()
	entry := storedBundleTestEntry(cloud, number)
	cloud.egraphMu.RLock()
	defer cloud.egraphMu.RUnlock()
	require.Len(t, entry.keptCallsLocked(), 1)
	for _, call := range entry.keptCallsLocked() {
		return call
	}
	return nil
}

// A stored bundle carries the read records the Cloud keeps of an entry with
// the entry, and those it keeps of a call that returned an entry with the call,
// as an engine sent them and in the order an engine's export has: a bundle of
// records an engine sent is the bundle that engine's export was. A record that
// can't be read is left out with the others sent, and what the bundle is
// priced at has no more than they.
func TestAStoredBundleCarriesTheReadRecordsTheCloudKeeps(t *testing.T) {
	t.Parallel()
	h := newReadTransferTest(t)
	ret := ReadReturn{Reusable: true, Rebind: true, Refs: []ReadStepRef{{Kind: ReadRefStep, Index: 0}}, Binding: []byte("where it goes")}
	h.index(true, "one", func(rec *ReadRecord) { rec.Return = ret })
	h.index(true, "two")
	h.index(true, "three")
	exported := exportTestBundle(t, h.ctx, h.a, h.value)
	require.Len(t, exported.Values[0].Reads, 3)
	ctx, cloud := storedPersistenceTestCloud(t, filepath.Join(t.TempDir(), "cloud.db"))
	t.Cleanup(func() { require.NoError(t, cloud.CloseDiscardingPersistence()) })
	number := keptReadsTestMerge(t, ctx, cloud, exported)
	now := time.Now().Unix()

	built, err := cloud.StoredBundle(ctx, []uint64{number}, now, nil)
	require.NoError(t, err)
	require.Len(t, built.Bundle.Values, 1)
	require.Equal(t, storedReadsTestJSON(t, exported.Values[0].Reads), storedReadsTestJSON(t, built.Bundle.Values[0].Reads), "the records the engine sent, in its export's order")

	// A call that returned an entry has the records of its own, which go with
	// the call and not the entry.
	test := newCallRecordTest(t, ctx, cloud)
	test.attach(t, ctx, test.span(t, true, 0))
	// They are kept in the reverse of the order a bundle sends them in.
	callReads := []TransferredRead{storedReadsTestRead(t, "of the call", 0), storedReadsTestRead(t, "of the call, too", 0), storedReadsTestRead(t, "of the call, as well", 0)}
	sortTransferredReads(callReads)
	for i := len(callReads) - 1; i >= 0; i-- {
		storedReadsTestKeep(t, cloud, storedBundleTestEntry(cloud, test.number), storedReadsTestOnlyCall(t, cloud, test.number), callReads[i])
	}
	builtCall, err := cloud.StoredBundle(ctx, []uint64{test.number}, now, nil)
	require.NoError(t, err)
	require.Len(t, builtCall.Bundle.Calls, 1)
	require.Equal(t, storedReadsTestJSON(t, callReads), storedReadsTestJSON(t, builtCall.Bundle.Calls[0].Reads), "in one order, whatever order they were kept in")
	require.Empty(t, builtCall.Bundle.Values[0].Reads, "the entry's own calls read nothing: the call's record is the call's")

	// A record that can't be read is left out, with the others.
	cloud.egraphMu.Lock()
	reads := cloud.keptReads[sharedResultID(number)]
	cloud.keptReads[sharedResultID(number)] = []*keptRead{reads[0], {key: reads[1].key, plan: reads[1].plan, record: nil, bytes: reads[1].bytes}, reads[2]}
	cloud.egraphMu.Unlock()
	broken, err := cloud.StoredBundle(ctx, []uint64{number}, now, nil)
	require.NoError(t, err)
	require.Equal(t, storedReadsTestJSON(t, []TransferredRead{exported.Values[0].Reads[0], exported.Values[0].Reads[2]}), storedReadsTestJSON(t, broken.Bundle.Values[0].Reads))
	sizes, err := cloud.StoredSizes(ctx, []uint64{number}, now, nil)
	require.NoError(t, err)
	storedSizesTestClose(t, storedSizesTestMeasure(t, broken.Bundle), sizes)
	cloud.egraphMu.RLock()
	kept := cloud.keptReads[sharedResultID(number)]
	cloud.egraphMu.RUnlock()
	value := broken.Bundle.Values[0]
	with, err := json.Marshal(value)
	require.NoError(t, err)
	value.Reads = nil
	without, err := json.Marshal(value)
	require.NoError(t, err)
	require.Equal(t, int64(len(with)-len(without)), storedReadsSize(kept), "the record left out adds nothing, not even a separator")
}

// What a stored bundle carries of the Cloud's read records is what
// StoredSizes, StoredSizesAlone and StoredLowerPart price: each record's JSON
// is counted exactly, whatever its size, and a list of them as the value or
// the call carries it. A price that left them out would be far below what the
// bundle is (the records here are over a kilobyte), and a price is never less
// than the bundle: the splitting of a message goes by it.
func TestStoredSizesPriceTheReadRecordsAStoredBundleCarries(t *testing.T) {
	t.Parallel()
	ctx, cloud, _, number := storedReadsTestCloud(t)
	now := time.Now().Unix()
	reads := []TransferredRead{storedReadsTestRead(t, "small", 0), storedReadsTestRead(t, "wide", 7), storedReadsTestReadReturning(t, "returns")}
	storedReadsTestKeep(t, cloud, storedBundleTestEntry(cloud, number), nil, reads...)

	built, err := cloud.StoredBundle(ctx, []uint64{number}, now, nil)
	require.NoError(t, err)
	value := built.Bundle.Values[0]
	require.Len(t, value.Reads, 3)

	cloud.egraphMu.RLock()
	kept := cloud.keptReads[sharedResultID(number)]
	cloud.egraphMu.RUnlock()
	plans := map[digest.Digest]json.RawMessage{}
	var wire int64
	for _, r := range kept {
		sent, err := r.transferred(plans)
		require.NoError(t, err)
		raw, err := json.Marshal(sent)
		require.NoError(t, err)
		require.Equal(t, int64(len(raw)), r.wireBytes(), "a record's size is its JSON's, whether or not it is short enough for zstd to leave its length out")
		wire += int64(len(raw))
	}
	require.Greater(t, wire, int64(1500))
	with, err := json.Marshal(value)
	require.NoError(t, err)
	value.Reads = nil
	without, err := json.Marshal(value)
	require.NoError(t, err)
	require.Equal(t, int64(len(with)-len(without)), storedReadsSize(kept), "a value's list of records")

	// The sizes: priced cold, when the record's size is measured, and warm;
	// and alone.
	want := storedSizesTestMeasure(t, built.Bundle)
	for _, warm := range []string{"cold", "warm"} {
		sizes, err := cloud.StoredSizes(ctx, []uint64{number}, now, nil)
		require.NoError(t, err, warm)
		storedSizesTestClose(t, want, sizes)
		alone, err := cloud.StoredSizesAlone(ctx, []uint64{number}, now, nil)
		require.NoError(t, err, warm)
		storedSizesTestClose(t, want, alone)
	}
	require.Greater(t, want[0].Bytes, wire, "the bundle carries the records")

	// A call's records are priced with the call, as the split of a message
	// counts it.
	test := newCallRecordTest(t, ctx, cloud)
	test.attach(t, ctx, test.span(t, true, 0))
	call := storedReadsTestOnlyCall(t, cloud, test.number)
	storedReadsTestKeep(t, cloud, storedBundleTestEntry(cloud, test.number), call, reads...)
	builtCall, err := cloud.StoredBundle(ctx, []uint64{test.number}, now, nil)
	require.NoError(t, err)
	require.Len(t, builtCall.Bundle.Calls, 1)
	sent := builtCall.Bundle.Calls[0]
	require.Len(t, sent.Reads, 3)
	withCall, err := json.Marshal(sent)
	require.NoError(t, err)
	sent.Reads = nil
	withoutCall, err := json.Marshal(sent)
	require.NoError(t, err)
	cloud.egraphMu.RLock()
	callReads := call.reads
	cloud.egraphMu.RUnlock()
	require.Equal(t, int64(len(withCall)-len(withoutCall)), storedReadsSize(callReads), "a call's list of records")
	lower, err := cloud.StoredLowerPart(ctx, test.number, now, nil, 1<<30)
	require.NoError(t, err)
	require.InDelta(t, len(withCall), lower.CallBytes, 12, "the call and its records, with the digits of the rows it names")
	require.Greater(t, lower.CallBytes-int64(len(withoutCall)), wire)
}

// A row the recipient holds goes as a held row, which carries no records: an
// engine that holds an entry keeps the records it was taught, and is not
// taught them again. The same entry goes with its records to a recipient that
// doesn't hold it, and the prices say the same.
func TestAStoredBundleDoesNotTeachAHeldRowItsReadsAgain(t *testing.T) {
	t.Parallel()
	ctx, cloud, h, number := storedReadsTestCloud(t)
	now := time.Now().Unix()
	storedReadsTestKeep(t, cloud, storedBundleTestEntry(cloud, number), nil, storedReadsTestRead(t, "one", 0), storedReadsTestRead(t, "two", 3))

	full, err := cloud.StoredBundle(ctx, []uint64{number}, now, &HeldBy{Cache: "someone else"})
	require.NoError(t, err)
	require.Empty(t, full.Held)
	require.Len(t, full.Bundle.Values[0].Reads, 2)

	// cache-h sent the entry: it holds it.
	holds := &HeldBy{Cache: "cache-h"}
	held, err := cloud.StoredBundle(ctx, []uint64{number}, now, holds)
	require.NoError(t, err)
	require.Equal(t, []uint64{number}, held.Held)
	require.NotEmpty(t, held.Bundle.Values[0].Held)
	require.Empty(t, held.Bundle.Values[0].Reads)

	sizes, err := cloud.StoredSizes(ctx, []uint64{number}, now, holds)
	require.NoError(t, err)
	storedSizesTestClose(t, storedSizesTestMeasure(t, held.Bundle), sizes)
	unheld, err := cloud.StoredSizes(ctx, []uint64{number}, now, nil)
	require.NoError(t, err)
	require.Greater(t, unheld[0].Bytes, sizes[0].Bytes+500, "the held row is priced with no records")

	// An engine that merged the entry with its records and is sent it as a
	// held row has the records it had, once.
	raw, err := json.Marshal(full.Bundle)
	require.NoError(t, err)
	var sent ValueBundle
	require.NoError(t, json.Unmarshal(raw, &sent))
	bctx, b, _ := transferTestCache(t)
	_, err = b.MergeValues(bctx, cloudCacheID, sent)
	require.NoError(t, err)
	count := func() int {
		b.egraphMu.RLock()
		defer b.egraphMu.RUnlock()
		return len(b.readTermsForDigestsLocked(h.base, h.plan.Digest, []string{h.inputDigest}, []string{readTransferAnswer("one")}))
	}
	require.Equal(t, 1, count())
	raw, err = json.Marshal(held.Bundle)
	require.NoError(t, err)
	var heldSent ValueBundle
	require.NoError(t, json.Unmarshal(raw, &heldSent))
	reply, err := b.MergeValues(bctx, cloudCacheID, heldSent)
	require.NoError(t, err)
	require.Empty(t, reply.Stale)
	require.Equal(t, 1, count(), "its record is not taught again")
}

// Two functions that return one entry each keep their own records: the
// records of the function that made the entry go with the entry, and those of
// each function that returned it with its call, so a bundle for the calls of
// one function carries nothing of the other's reads, and an engine that lands
// the bundles of both answers each function's calls by its own.
func TestTwoFunctionsReturningTheSameContainerKeepSeparateReads(t *testing.T) {
	t.Parallel()
	ctx, cloud := storedPersistenceTestCloud(t, filepath.Join(t.TempDir(), "cloud.db"))
	t.Cleanup(func() { require.NoError(t, cloud.CloseDiscardingPersistence()) })
	a := newCallRecordTestOf(t, ctx, cloud, callRecordTestFrame("outer-a"))
	b := newCallRecordTestOf(t, ctx, cloud, callRecordTestFrame("outer-b"))
	require.Equal(t, a.number, b.number, "both calls return the one Cloud entry")
	a.attach(t, ctx, a.span(t, true, 0))
	_, err := cloud.AttachRemoteHolding(ctx, HolderKey{Cache: "cache-b", Number: uint64(b.inner.cacheSharedResult().id)}, b.span(t, true, 0))
	require.NoError(t, err)
	requestA, err := a.frame.deriveRecipeDigest(a.producer)
	require.NoError(t, err)
	requestB, err := b.frame.deriveRecipeDigest(b.producer)
	require.NoError(t, err)

	entry := storedBundleTestEntry(cloud, a.number)
	cloud.egraphMu.RLock()
	callA, callB := entry.keptCallsLocked()[requestA], entry.keptCallsLocked()[requestB]
	cloud.egraphMu.RUnlock()
	require.NotNil(t, callA)
	require.NotNil(t, callB)
	made, readA, readB := storedReadsTestRead(t, "of the function that made it", 0), storedReadsTestRead(t, "of a", 0), storedReadsTestRead(t, "of b", 0)
	storedReadsTestKeep(t, cloud, entry, nil, made)
	storedReadsTestKeep(t, cloud, entry, callA, readA)
	storedReadsTestKeep(t, cloud, entry, callB, readB)

	only := func(request digest.Digest) *HeldBy {
		return &HeldBy{Calls: func(r digest.Digest) bool { return r == request }}
	}
	fileA := unchangedRowsTestBuild(t, ctx, cloud, only(requestA), a.number)
	fileB := unchangedRowsTestBuild(t, ctx, cloud, only(requestB), a.number)
	require.Len(t, fileA.Calls, 1)
	require.Len(t, fileB.Calls, 1)
	require.Equal(t, storedReadsTestJSON(t, []TransferredRead{readA}), storedReadsTestJSON(t, fileA.Calls[0].Reads))
	require.Equal(t, storedReadsTestJSON(t, []TransferredRead{readB}), storedReadsTestJSON(t, fileB.Calls[0].Reads))
	require.Equal(t, storedReadsTestJSON(t, []TransferredRead{made}), storedReadsTestJSON(t, fileA.Values[0].Reads))
	require.Equal(t, storedReadsTestJSON(t, []TransferredRead{made}), storedReadsTestJSON(t, fileB.Values[0].Reads))

	engineCtx, engine, _ := transferTestCache(t)
	unchangedRowsTestLand(t, engineCtx, engine, fileA)
	second := unchangedRowsTestLand(t, engineCtx, engine, fileB)
	require.Equal(t, 1, second.Rows.Unchanged, "the second file's record is the one the engine merged, and its call still brings its records")
	h := newReadTransferTest(t)
	var target sharedResultID
	for answer, own := range map[string]bool{"of the function that made it": true, "of a": false, "of b": false} {
		terms := h.find(engine, answer)
		require.Len(t, terms, 1, answer)
		require.Equal(t, own, terms[0].ownCall, answer)
		if target == 0 {
			target = terms[0].targetID
		}
		require.Equal(t, target, terms[0].targetID, "the three are of one entry")
	}
	engine.egraphMu.RLock()
	defer engine.egraphMu.RUnlock()
	require.Empty(t, engine.readIndexErrorsLocked())
}

// An engine's reads cross the Cloud, a save and a restore of it, and another
// engine: for an entry the calls that made it were of, and for an entry a call
// returned, the records the engine that sent them found are the ones the
// engine that is sent them answers calls by.
func TestTheReadsOfAnEngineReachAnotherEngineThroughARestartedCloud(t *testing.T) {
	t.Parallel()
	h := newReadTransferTest(t)
	ret := ReadReturn{Reusable: true, Rebind: true, Refs: []ReadStepRef{{Kind: ReadRefStep, Index: 0}}, Binding: []byte("where it goes")}
	h.index(true, "one", func(rec *ReadRecord) { rec.Return = ret })
	h.index(true, "two")
	exported := exportTestBundle(t, h.ctx, h.a, h.value)
	path := filepath.Join(t.TempDir(), "cloud.db")
	ctx, cloud := storedPersistenceTestCloud(t, path)
	number := keptReadsTestMerge(t, ctx, cloud, exported)

	// The Cloud keeps, for a call that returned another entry, the records of
	// what the call read.
	test := newCallRecordTest(t, ctx, cloud)
	test.attach(t, ctx, test.span(t, true, 0))
	callReads := []TransferredRead{storedReadsTestRead(t, "of the call", 0), storedReadsTestReadReturning(t, "of the call, returning")}
	storedReadsTestKeep(t, cloud, storedBundleTestEntry(cloud, test.number), storedReadsTestOnlyCall(t, cloud, test.number), callReads...)
	require.NoError(t, cloud.Close(ctx))

	ctx, cloud = storedPersistenceTestCloud(t, path)
	defer func() { require.NoError(t, cloud.Close(ctx)) }()
	built, err := cloud.StoredBundle(ctx, []uint64{number, test.number}, time.Now().Unix(), nil)
	require.NoError(t, err)
	require.Len(t, built.Bundle.Calls, 1)
	require.Len(t, built.Bundle.Calls[0].Reads, 2)

	raw, err := json.Marshal(built.Bundle)
	require.NoError(t, err)
	var sent ValueBundle
	require.NoError(t, json.Unmarshal(raw, &sent))
	bctx, b, bsrv := transferTestCache(t)
	reply, err := b.MergeValues(bctx, cloudCacheID, sent)
	require.NoError(t, err)
	landed := func(senderNumber uint64) sharedResultID {
		t.Helper()
		for _, value := range built.Bundle.Values {
			if value.SenderNumber != senderNumber {
				continue
			}
			for _, imported := range reply.Imported() {
				if imported.Ordinal == value.Ordinal {
					return sharedResultID(imported.ResultID)
				}
			}
		}
		t.Fatalf("entry %d did not land", senderNumber)
		return 0
	}

	for answer, want := range map[string]struct {
		own    bool
		entry  sharedResultID
		rebind bool
	}{
		"one":                    {own: true, entry: landed(number), rebind: true},
		"two":                    {own: true, entry: landed(number)},
		"of the call":            {entry: landed(test.number)},
		"of the call, returning": {entry: landed(test.number), rebind: true},
	} {
		terms := h.find(b, answer)
		require.Len(t, terms, 1, "a call that read as %q is answered", answer)
		require.Equal(t, want.own, terms[0].ownCall, answer)
		require.Equal(t, want.entry, terms[0].targetID, answer)
		require.Equal(t, want.rebind, terms[0].rebuild != nil, answer)
	}
	// The call hits, by the entry it returned.
	ran := false
	got, err := b.GetOrInitCall(bctx, "test-session", bsrv, &CallRequest{ResultCall: test.frame.clone(), IsPersistable: true}, func(context.Context) (AnyResult, error) {
		ran = true
		return NewResultForCall(&transferTestValue{Text: "ran again"}, test.frame)
	})
	require.NoError(t, err)
	require.False(t, ran)
	require.Equal(t, landed(test.number), got.cacheSharedResult().id)
	b.egraphMu.RLock()
	defer b.egraphMu.RUnlock()
	require.Empty(t, b.readIndexErrorsLocked())
}

// The plan the records of a bundle read by is decompressed once for the
// bundle: the records of a function at a hundred commits share it, and a
// bundle of them carries it in each, as the same bytes.
func TestAStoredBundleDecompressesAPlanOnce(t *testing.T) {
	t.Parallel()
	_, cloud, _, number := storedReadsTestCloud(t)
	reads := []TransferredRead{storedReadsTestRead(t, "one", 0), storedReadsTestRead(t, "two", 0)}
	storedReadsTestKeep(t, cloud, storedBundleTestEntry(cloud, number), nil, reads...)
	require.Len(t, keptReadsTestPlanRefs(cloud), 1, "the two records read by one plan")

	cloud.egraphMu.RLock()
	defer cloud.egraphMu.RUnlock()
	build := &storedBundleBuild{}
	sent := build.transferredKeptReads(cloud.keptReads[sharedResultID(number)])
	require.Len(t, sent, 2)
	require.Len(t, build.readPlans, 1)
	require.Same(t, &sent[0].Steps[0], &sent[1].Steps[0], "the two carry one decompressed plan")
}
