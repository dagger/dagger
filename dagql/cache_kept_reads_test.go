package dagql

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// keptReadsTestState is each record the Cloud keeps, as a bundle sends it, by
// the entry it is kept on, and by the entry and the request of the call it is
// kept for, each list sorted.
func keptReadsTestState(t *testing.T, c *Cache) map[string][]string {
	t.Helper()
	c.egraphMu.RLock()
	defer c.egraphMu.RUnlock()
	out := map[string][]string{}
	plans := map[digest.Digest]json.RawMessage{}
	add := func(label string, reads []*keptRead) {
		for _, r := range reads {
			sent, err := r.transferred(plans)
			require.NoError(t, err)
			raw, err := json.Marshal(sent)
			require.NoError(t, err)
			out[label] = append(out[label], string(raw))
		}
		slices.Sort(out[label])
	}
	for id, reads := range c.keptReads {
		add(fmt.Sprint(id), reads)
	}
	for id, res := range c.resultsByID {
		for request, call := range res.keptCallsLocked() {
			add(fmt.Sprintf("%d/%s", id, request), call.reads)
		}
	}
	return out
}

// keptReadsTestBytes is what the Cloud's records and plans should come to by a
// walk of them: each plan once, and each record.
func keptReadsTestBytes(c *Cache) int64 {
	c.egraphMu.RLock()
	defer c.egraphMu.RUnlock()
	var bytes int64
	for _, plan := range c.keptReadPlans {
		bytes += plan.bytes
	}
	add := func(reads []*keptRead) {
		for _, r := range reads {
			bytes += r.bytes
		}
	}
	for _, reads := range c.keptReads {
		add(reads)
	}
	for _, res := range c.resultsByID {
		for _, call := range res.keptCallsLocked() {
			add(call.reads)
		}
	}
	return bytes
}

// keptReadsTestMerge merges a bundle into the Cloud as the engine "cache-h"
// sends it, and returns the Cloud's number of its root.
func keptReadsTestMerge(t *testing.T, ctx context.Context, cloud *Cache, bundle ValueBundle) uint64 {
	t.Helper()
	reply, err := cloud.MergeValues(ctx, "cache-h", bundle)
	require.NoError(t, err)
	return reply.Imported()[0].ResultID
}

// keptReadsTestEstimate is the read index's bytes as the Cloud reports them.
func keptReadsTestEstimate(c *Cache) int64 {
	c.egraphMu.RLock()
	defer c.egraphMu.RUnlock()
	return c.cacheMetadataEstimateLocked(0).ReadIndexBytes
}

// keptReadsTestPrepared makes the record of a bundle as the Cloud keeps it.
func keptReadsTestPrepared(t *testing.T, c *Cache, read TransferredRead) *preparedKeptRead {
	t.Helper()
	decoded, err := c.decodeTransferredRead(read, map[digest.Digest]*ReadPlan{})
	require.NoError(t, err)
	prepared, err := prepareKeptRead(decoded.sent(), map[digest.Digest][]byte{})
	require.NoError(t, err)
	return prepared
}

// keptReadsTestPlanRefs is how many records read by each plan the Cloud keeps.
func keptReadsTestPlanRefs(c *Cache) map[digest.Digest]int {
	c.egraphMu.RLock()
	defer c.egraphMu.RUnlock()
	out := map[digest.Digest]int{}
	for dig, plan := range c.keptReadPlans {
		out[dig] = plan.refs
	}
	return out
}

// keptReadsTestRows is how many rows of the Cloud's database hold records, and
// plans.
func keptReadsTestRows(t *testing.T, ctx context.Context, c *Cache) (reads, plans int) {
	t.Helper()
	readRows, err := c.pdb.ListMirrorResultReads(ctx)
	require.NoError(t, err)
	planRows, err := c.pdb.ListMirrorReadPlans(ctx)
	require.NoError(t, err)
	return len(readRows), len(planRows)
}

// The Cloud keeps the read records an engine sends with an entry: what a
// bundle of the Cloud sends again is what the engine sent, the plans the
// records read by are kept once, and what the Cloud counts of the read index is
// what it keeps.
func TestTheCloudKeepsTheReadRecordsOfTheEntriesItMerges(t *testing.T) {
	t.Parallel()
	h := newReadTransferTest(t)
	ret := ReadReturn{Reusable: true, Rebind: true, Refs: []ReadStepRef{{Kind: ReadRefStep, Index: 0}}, Binding: []byte("where it goes")}
	h.index(true, "one", func(rec *ReadRecord) { rec.Return = ret })
	h.index(true, "two")
	bundle := exportTestBundle(t, h.ctx, h.a, h.value)
	require.Len(t, bundle.Values[0].Reads, 2)

	ctx, cloud := storedPersistenceTestCloud(t, filepath.Join(t.TempDir(), "cloud.db"))
	t.Cleanup(func() { require.NoError(t, cloud.CloseDiscardingPersistence()) })
	empty, err := cloud.BlobCacheUsage()
	require.NoError(t, err)
	require.Zero(t, empty.ReadIndexBytes)
	number := storedPersistenceTestMerge(t, ctx, cloud, bundle)[0]

	state := keptReadsTestState(t, cloud)
	var sent []string
	for _, read := range bundle.Values[0].Reads {
		raw, err := json.Marshal(read)
		require.NoError(t, err)
		sent = append(sent, string(raw))
	}
	slices.Sort(sent)
	require.Equal(t, map[string][]string{fmt.Sprint(number): sent}, state, "the Cloud sends what it was sent")
	require.Equal(t, map[digest.Digest]int{h.plan.Digest: 2}, keptReadsTestPlanRefs(cloud), "the plan is kept once, for both records")
	estimate := keptReadsTestEstimate(cloud)
	require.Positive(t, estimate)
	require.Equal(t, keptReadsTestBytes(cloud), estimate)
	usage, err := cloud.BlobCacheUsage()
	require.NoError(t, err)
	require.Equal(t, estimate, usage.ReadIndexBytes, "the usage the service reads says what the cache keeps of records")

	// The same entry again has the same records.
	storedPersistenceTestMerge(t, ctx, cloud, bundle)
	require.Equal(t, state, keptReadsTestState(t, cloud))
	require.Equal(t, map[digest.Digest]int{h.plan.Digest: 2}, keptReadsTestPlanRefs(cloud))
	require.Equal(t, keptReadsTestBytes(cloud), estimate)
}

// A record the Cloud keeps once is kept once: a record of the call it has
// changes nothing, so its entry is not stamped, and a record past the most a
// call may have is left out.
func TestTheCloudKeepsEachReadRecordOnceAndNoMoreThanACallMayHave(t *testing.T) {
	t.Parallel()
	h := newReadTransferTest(t)
	h.index(true, "one")
	bundle := exportTestBundle(t, h.ctx, h.a, h.value)
	ctx, cloud := storedPersistenceTestCloud(t, filepath.Join(t.TempDir(), "cloud.db"))
	t.Cleanup(func() { require.NoError(t, cloud.CloseDiscardingPersistence()) })
	number := storedPersistenceTestMerge(t, ctx, cloud, bundle)[0]
	entry := storedBundleTestEntry(cloud, number)

	cloud.egraphMu.Lock()
	defer cloud.egraphMu.Unlock()
	base := bundle.Values[0].Reads[0]
	for i := range maxKeptReadsPerCall - 1 {
		read := base
		read.Answers = [][]string{{readTransferAnswer(fmt.Sprint("another ", i))}}
		before := entry.changedAt
		require.True(t, cloud.keepReadLocked(entry, nil, keptReadsTestPrepared(t, cloud, read)), "a record the call hasn't")
		require.Greater(t, entry.changedAt, before, "a record stamps the entry")
		require.Equal(t, StampKeptReads, entry.stampCause)
	}
	require.Len(t, cloud.keptReads[entry.id], maxKeptReadsPerCall)

	before := entry.changedAt
	require.False(t, cloud.keepReadLocked(entry, nil, keptReadsTestPrepared(t, cloud, base)), "a record the call has")
	past := base
	past.Answers = [][]string{{readTransferAnswer("past the most")}}
	require.False(t, cloud.keepReadLocked(entry, nil, keptReadsTestPrepared(t, cloud, past)), "a record past the most")
	require.Equal(t, before, entry.changedAt, "neither stamps the entry")
	require.Len(t, cloud.keptReads[entry.id], maxKeptReadsPerCall)
	require.Equal(t, maxKeptReadsPerCall, cloud.keptReadPlans[h.plan.Digest].refs)
}

// A merge leaves out a record that can't be made again, with the entry and the
// records that can: an entry the Cloud keeps with none of them is no worse than
// one it keeps with some.
func TestTheCloudLeavesOutAReadRecordItCannotMakeAgain(t *testing.T) {
	t.Parallel()
	h := newReadTransferTest(t)
	h.index(true, "bad")
	h.index(true, "good")
	bundle := exportTestBundle(t, h.ctx, h.a, h.value)
	require.Len(t, bundle.Values[0].Reads, 2)
	for i, read := range bundle.Values[0].Reads {
		if read.Answers[0][0] == readTransferAnswer("bad") {
			bundle.Values[0].Reads[i].Plan = digest.FromString("another plan")
		}
	}
	ctx, cloud := storedPersistenceTestCloud(t, filepath.Join(t.TempDir(), "cloud.db"))
	t.Cleanup(func() { require.NoError(t, cloud.CloseDiscardingPersistence()) })
	number := storedPersistenceTestMerge(t, ctx, cloud, bundle)[0]

	state := keptReadsTestState(t, cloud)
	require.Len(t, state[fmt.Sprint(number)], 1, "the record that is whole")
	require.Equal(t, map[digest.Digest]int{h.plan.Digest: 1}, keptReadsTestPlanRefs(cloud))
}

// A record kept for a call that is dropped goes with it, and the call that
// stays of its term takes the records of the call that goes, once.
func TestAKeptCallsRecordsGoWithItOrToTheCallOfItsTerm(t *testing.T) {
	t.Parallel()
	h := newReadTransferTest(t)
	h.index(true, "one")
	h.index(true, "two")
	h.index(true, "three")
	reads := exportTestBundle(t, h.ctx, h.a, h.value).Values[0].Reads
	require.Len(t, reads, 3)
	ctx, cloud := storedPersistenceTestCloud(t, filepath.Join(t.TempDir(), "cloud.db"))
	t.Cleanup(func() { require.NoError(t, cloud.CloseDiscardingPersistence()) })
	test := newCallRecordTest(t, ctx, cloud)
	test.attach(t, ctx, test.span(t, true, 0))
	entry := storedBundleTestEntry(cloud, test.number)

	cloud.egraphMu.Lock()
	defer cloud.egraphMu.Unlock()
	require.Len(t, entry.keptCallsLocked(), 1)
	var call *keptCall
	for _, kept := range entry.keptCallsLocked() {
		call = kept
	}
	for _, read := range reads[:2] {
		require.True(t, cloud.keepReadLocked(entry, call, keptReadsTestPrepared(t, cloud, read)))
	}
	other := &keptCall{}
	for _, read := range reads[1:] {
		require.True(t, cloud.keepReadLocked(entry, other, keptReadsTestPrepared(t, cloud, read)))
	}
	require.Equal(t, 4, cloud.keptReadPlans[h.plan.Digest].refs)

	// reads[1] is the call's and the other's: it is kept once, and the other's
	// second is taken.
	cloud.moveKeptReadsLocked(other, call)
	require.Empty(t, other.reads)
	require.Len(t, call.reads, 3)
	require.Equal(t, 3, cloud.keptReadPlans[h.plan.Digest].refs, "the record the call had is released")

	cloud.dropKeptCallLocked(entry, call)
	require.Empty(t, call.reads)
	require.Empty(t, cloud.keptReadPlans, "no record reads by the plan now")
}

// An entry the Cloud collects takes its records and the plans only they read by
// with it, from memory and from the database.
func TestAnEntryTheCloudCollectsTakesItsReadRecordsWithIt(t *testing.T) {
	t.Parallel()
	h := newReadTransferTest(t)
	h.index(true, "one")
	h.index(true, "two")
	bundle := exportTestBundle(t, h.ctx, h.a, h.value)
	path := filepath.Join(t.TempDir(), "cloud.db")
	ctx, cloud := storedPersistenceTestCloud(t, path)
	number := storedPersistenceTestMerge(t, ctx, cloud, bundle)[0]
	require.NoError(t, cloud.Close(ctx))

	ctx, cloud = storedPersistenceTestCloud(t, path)
	reads, plans := keptReadsTestRows(t, ctx, cloud)
	require.Equal(t, 2, reads, "the records are in the database")
	require.Equal(t, 1, plans, "and their plan")

	report, err := cloud.PruneMetadataEstimate(ctx, 2, 1)
	require.NoError(t, err)
	require.Equal(t, 1, report.RemovedPersistedRootCount)
	_, _, err = cloud.CollectRemoteHoldings(ctx, cloud.ReleaseRemoteCache(ctx, "cache-a").Candidates, nil)
	require.NoError(t, err)
	cloud.egraphMu.RLock()
	gone := storedBundleTestEntryLocked(cloud, number) == nil
	cloud.egraphMu.RUnlock()
	require.True(t, gone, "the entry is collected")
	require.Empty(t, keptReadsTestState(t, cloud))
	require.Empty(t, keptReadsTestPlanRefs(cloud))
	require.Zero(t, keptReadsTestBytes(cloud))
	require.NoError(t, cloud.Close(ctx))

	ctx, cloud = storedPersistenceTestCloud(t, path)
	defer func() { require.NoError(t, cloud.Close(ctx)) }()
	reads, plans = keptReadsTestRows(t, ctx, cloud)
	require.Zero(t, reads, "the save deleted the records of the entry that is gone")
	require.Zero(t, plans, "and the plan nothing reads by")
}

// An entry whose expired value the Cloud replaces keeps none of the records
// of the value it replaces, as an engine's entry keeps none of its read terms.
func TestACloudEntryReplacedInPlaceKeepsNoReadRecordsOfTheValueItReplaced(t *testing.T) {
	t.Parallel()
	old := newReadTransferTest(t)
	old.index(true, "old")
	fresh := newReadTransferTest(t)
	fresh.index(true, "new")
	ctx, cloud := storedPersistenceTestCloud(t, filepath.Join(t.TempDir(), "cloud.db"))
	t.Cleanup(func() { require.NoError(t, cloud.CloseDiscardingPersistence()) })
	number := storedPersistenceTestMerge(t, ctx, cloud, exportTestBundle(t, old.ctx, old.a, old.value))[0]
	require.Len(t, keptReadsTestState(t, cloud)[fmt.Sprint(number)], 1)
	mergeTestExpire(cloud, storedBundleTestEntry(cloud, number))

	reply, err := cloud.MergeValues(ctx, "cache-a", exportTestBundle(t, fresh.ctx, fresh.a, fresh.value))
	require.NoError(t, err)
	require.Equal(t, 1, reply.Rows.Replaced)
	state := keptReadsTestState(t, cloud)
	require.Len(t, state[fmt.Sprint(number)], 1, "the record of the new value")
	sent, err := json.Marshal(exportTestBundle(t, fresh.ctx, fresh.a, fresh.value).Values[0].Reads[0])
	require.NoError(t, err)
	require.Equal(t, []string{string(sent)}, state[fmt.Sprint(number)])
	require.Equal(t, map[digest.Digest]int{old.plan.Digest: 1}, keptReadsTestPlanRefs(cloud))
	require.Equal(t, keptReadsTestBytes(cloud), keptReadsTestEstimate(cloud))
}

// The Cloud's read records come back from a save: those of an entry's calls and
// of a call that returned it, each plan once, as they were, and a save that
// writes only what changed leaves the database as a whole save would (the
// package's full-save check). A record added after the open is saved by the
// next save beside those that were restored.
func TestTheCloudKeepsItsReadRecordsAcrossARestart(t *testing.T) {
	t.Parallel()
	h := newReadTransferTest(t)
	ret := ReadReturn{Reusable: true, Rebind: true, Refs: []ReadStepRef{{Kind: ReadRefStep, Index: 0}}, Binding: []byte("where it goes")}
	h.index(true, "one", func(rec *ReadRecord) { rec.Return = ret })
	h.index(true, "two")
	bundle := exportTestBundle(t, h.ctx, h.a, h.value)
	path := filepath.Join(t.TempDir(), "cloud.db")
	ctx, cloud := storedPersistenceTestCloud(t, path)
	// The entries come from an engine of their own: another engine's entry
	// with the same number is another entry (a holding is its cache's and
	// number).
	number := keptReadsTestMerge(t, ctx, cloud, bundle)

	// A call that returned another entry, with a record of its own.
	test := newCallRecordTest(t, ctx, cloud)
	test.attach(t, ctx, test.span(t, true, 0))
	called := storedBundleTestEntry(cloud, test.number)
	foreign := bundle.Values[0].Reads[0]
	foreign.Answers = [][]string{{readTransferAnswer("the call's")}}
	var request digest.Digest
	cloud.egraphMu.Lock()
	for dig, call := range called.keptCallsLocked() {
		request = dig
		require.True(t, cloud.keepReadLocked(called, call, keptReadsTestPrepared(t, cloud, foreign)))
	}
	cloud.egraphMu.Unlock()
	require.NotEmpty(t, request)

	before := keptReadsTestState(t, cloud)
	require.Len(t, before, 2)
	require.Len(t, before[fmt.Sprint(number)], 2)
	require.Len(t, before[fmt.Sprintf("%d/%s", test.number, request)], 1)
	plans := keptReadsTestPlanRefs(cloud)
	bytes := keptReadsTestBytes(cloud)
	require.NoError(t, cloud.Close(ctx))

	ctx, cloud = storedPersistenceTestCloud(t, path)
	require.Equal(t, CachePersistenceResetNone, cloud.PersistenceResetReason())
	require.Equal(t, before, keptReadsTestState(t, cloud), "the records come back as they were, on the entries and the call")
	require.Equal(t, plans, keptReadsTestPlanRefs(cloud), "each plan once, with a record for each that reads by it")
	require.Equal(t, bytes, keptReadsTestBytes(cloud))
	reads, planRows := keptReadsTestRows(t, ctx, cloud)
	require.Equal(t, 3, reads)
	require.Equal(t, 1, planRows)

	// Another entry's records, and one more of the first's, are saved beside
	// those that came back.
	other := *h
	other.value = persistedListTestResult(t, h.ctx, h.a, h.srv, "other", &transferTestValue{Text: "other"})
	other.index(true, "of the other")
	otherNumber := keptReadsTestMerge(t, ctx, cloud, exportTestBundle(t, h.ctx, h.a, other.value))
	more := bundle.Values[0].Reads[0]
	more.Answers = [][]string{{readTransferAnswer("one more")}}
	cloud.egraphMu.Lock()
	require.True(t, cloud.keepReadLocked(storedBundleTestEntryLocked(cloud, number), nil, keptReadsTestPrepared(t, cloud, more)))
	cloud.egraphMu.Unlock()
	after := keptReadsTestState(t, cloud)
	require.Len(t, after[fmt.Sprint(number)], 3)
	require.Len(t, after[fmt.Sprint(otherNumber)], 1)
	require.NoError(t, cloud.Close(ctx))

	ctx, cloud = storedPersistenceTestCloud(t, path)
	defer func() { require.NoError(t, cloud.Close(ctx)) }()
	require.Equal(t, after, keptReadsTestState(t, cloud))
	reads, planRows = keptReadsTestRows(t, ctx, cloud)
	require.Equal(t, 5, reads)
	require.Equal(t, 1, planRows, "the plan is saved once, whatever number of records read by it")
}

// keptReadsTestRead is a record to keep: what an engine sends of a call that
// read one file and answered name.
func keptReadsTestRead(t *testing.T, name string) TransferredRead {
	t.Helper()
	h := newReadTransferTest(t)
	h.index(true, name)
	return exportTestBundle(t, h.ctx, h.a, h.value).Values[0].Reads[0]
}

// A call the entry keeps no more, because another call of its term takes its
// place, hands on the records it has: the cache matches a call by its term, so
// the call that stays is the call the records are of.
func TestAKeptCallsRecordsMoveToTheCallThatTakesItsPlace(t *testing.T) {
	t.Parallel()
	test := newReceiverCallTest(t)
	cloud := test.cloud
	// A's call can't be placed, so B's takes its place
	// (TestAnUnplaceableKeptCallGivesWayToAPlaceableOneOfItsTerm).
	cloud.egraphMu.Lock()
	cloud.unindexRecipesLocked(cloud.resultsByID[sharedResultID(test.receiverNumber)])
	cloud.removeResultOutputEqClassesLocked(sharedResultID(test.receiverNumber))
	entry := cloud.resultsByID[sharedResultID(test.number)]
	require.Len(t, entry.keptCallsLocked(), 1)
	var callA *keptCall
	for _, call := range entry.keptCallsLocked() {
		callA = call
	}
	require.True(t, cloud.keepReadLocked(entry, callA, keptReadsTestPrepared(t, cloud, keptReadsTestRead(t, "of A's call"))))
	cloud.egraphMu.Unlock()

	requestB, _ := test.attachCallOnB(t, true, 0)
	require.Equal(t, []digest.Digest{requestB}, keptCallRequests(cloud, test.number), "B's call replaces A's")
	cloud.egraphMu.RLock()
	defer cloud.egraphMu.RUnlock()
	require.Empty(t, callA.reads)
	require.Len(t, entry.keptCallsLocked()[requestB].reads, 1, "the record is of the call that stays")
	for _, refs := range keptReadsTestPlanRefsLocked(cloud) {
		require.Equal(t, 1, refs)
	}
	require.NotZero(t, cloud.keptReadBytes)
}

// Two calls kept as two terms that become one when their inputs' classes join
// leave one call, which has the records of both.
func TestTheCallThatStaysOfAJoinedTermHasTheRecordsOfTheOneThatGoes(t *testing.T) {
	t.Parallel()
	test := newReceiverCallTest(t)
	cloud := test.cloud
	requestA, err := test.frame.deriveRecipeDigest(test.producer)
	require.NoError(t, err)
	inner, err := test.inner.cacheSharedResult().loadResultCall().deriveRecipeDigest(test.producer)
	require.NoError(t, err)
	encode := func(frame *ResultCall) (digest.Digest, digest.Digest, string) {
		t.Helper()
		request, err := frame.deriveRecipeDigest(test.producer)
		require.NoError(t, err)
		self, _, err := frame.selfDigestAndInputRefs(test.producer)
		require.NoError(t, err)
		pb, err := frame.callPB(test.producer)
		require.NoError(t, err)
		encoded, err := pb.Encode()
		require.NoError(t, err)
		return request, self, encoded
	}
	requestB, selfB, encodedB := encode(receiverTestCall("b"))
	_, err = cloud.AttachRemoteHolding(test.ctx, HolderKey{Cache: "cache-b", Number: 2},
		RemoteHolding{Recipe: inner, Request: requestB, Field: "outer", Call: encodedB, Term: &RemoteTerm{Self: selfB}})
	require.NoError(t, err)
	entry := storedBundleTestEntry(cloud, test.number)
	cloud.egraphMu.Lock()
	require.True(t, cloud.keepReadLocked(entry, entry.keptCallsLocked()[requestB], keptReadsTestPrepared(t, cloud, keptReadsTestRead(t, "of B's call"))))
	cloud.egraphMu.Unlock()

	receiverB, err := receiverTestFrame("b").deriveRecipeDigest(test.producer)
	require.NoError(t, err)
	_, err = cloud.AttachRemoteHolding(test.ctx, HolderKey{Cache: "cache-b", Number: 1},
		RemoteHolding{Recipe: receiverB, Field: "receiver", ContentDigest: digest.FromString("receiver content")})
	require.NoError(t, err)
	other := callRecordTestFrame("other")
	other.Receiver = &ResultCallRef{Call: receiverTestFrame("a")}
	requestOther, selfOther, encodedOther := encode(other)
	_, err = cloud.AttachRemoteHolding(test.ctx, HolderKey{Cache: "cache-a", Number: 99},
		RemoteHolding{Recipe: inner, Request: requestOther, Field: "other", Call: encodedOther, Term: &RemoteTerm{Self: selfOther}})
	require.NoError(t, err)
	require.ElementsMatch(t, []digest.Digest{requestA, requestOther}, keptCallRequests(cloud, test.number), "one call of the joined term, A's")

	cloud.egraphMu.RLock()
	defer cloud.egraphMu.RUnlock()
	require.Len(t, entry.keptCallsLocked()[requestA].reads, 1, "A's call has the record of B's")
	require.Empty(t, entry.keptCallsLocked()[requestOther].reads)
}

// A row that has expired when a bundle is merged brings no records to the
// Cloud, as it brings none to an engine: its entry answers no call.
func TestTheCloudKeepsNoReadRecordsOfARowThatHasExpired(t *testing.T) {
	t.Parallel()
	for name, expired := range map[string]bool{"a live row": false, "an expired row": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newReadTransferTest(t)
			h.index(true, "one")
			root := persistedListTestResult(t, h.ctx, h.a, h.srv, "root", &transferTestValue{Text: "root"})
			transferTestDependency(h.a, h.ctx, root, h.value)
			bundle := exportTestBundle(t, h.ctx, h.a, root)
			for i := range bundle.Values {
				if bundle.Values[i].SenderNumber == uint64(h.target().id) && expired {
					bundle.Values[i].ExpiresAtUnix = time.Now().Add(-time.Hour).Unix()
				}
			}
			ctx, cloud := storedPersistenceTestCloud(t, filepath.Join(t.TempDir(), "cloud.db"))
			t.Cleanup(func() { require.NoError(t, cloud.CloseDiscardingPersistence()) })
			_, err := cloud.MergeValues(ctx, "cache-a", bundle)
			require.NoError(t, err)
			kept := 0
			for _, reads := range keptReadsTestState(t, cloud) {
				kept += len(reads)
			}
			if expired {
				require.Zero(t, kept)
			} else {
				require.Equal(t, 1, kept)
			}
		})
	}
}

// keptReadsTestPlanRefsLocked is keptReadsTestPlanRefs for a caller that holds
// the graph lock.
func keptReadsTestPlanRefsLocked(c *Cache) map[digest.Digest]int {
	out := map[digest.Digest]int{}
	for dig, plan := range c.keptReadPlans {
		out[dig] = plan.refs
	}
	return out
}
