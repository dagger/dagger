package dagql

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql/call"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// callRecordTest is an engine cache, cache-a, whose call "outer" returned an
// entry it already had, "inner", and a Cloud that stored inner from cache-a's
// export.
type callRecordTest struct {
	ctx      context.Context
	producer *Cache
	frame    *ResultCall
	inner    AnyResult
	cloud    *Cache
	// number is the Cloud's number for inner.
	number uint64
}

// callRecordTestFrame is a call of field returning a transferred test value,
// which has a part a Cloud can store.
func callRecordTestFrame(field string) *ResultCall {
	return &ResultCall{Kind: ResultCallKindField, Field: field, Type: NewResultCallType((&transferTestValue{}).Type())}
}

func newCallRecordTest(t *testing.T, cloudCtx context.Context, cloud *Cache) *callRecordTest {
	t.Helper()
	return newCallRecordTestOf(t, cloudCtx, cloud, callRecordTestFrame("outer"))
}

// newCallRecordTestOf is newCallRecordTest with the call frame.
func newCallRecordTestOf(t *testing.T, cloudCtx context.Context, cloud *Cache, frame *ResultCall) *callRecordTest {
	t.Helper()
	ctx, producer, srv := transferTestCache(t)
	test := &callRecordTest{ctx: ctx, producer: producer, frame: frame, cloud: cloud}
	test.inner = persistedListTestResult(t, ctx, producer, srv, "inner", &transferTestValue{Text: "inner"})
	got, err := producer.GetOrInitCall(ctx, "test-session", srv,
		&CallRequest{ResultCall: test.frame, IsPersistable: true},
		func(context.Context) (AnyResult, error) { return test.inner, nil })
	require.NoError(t, err)
	require.Equal(t, test.inner.cacheSharedResult().id, got.cacheSharedResult().id, "outer returned inner's entry")
	numbers := storedPersistenceTestMerge(t, cloudCtx, cloud, exportTestBundle(t, ctx, producer, test.inner))
	require.Len(t, numbers, 1)
	test.number = numbers[0]
	return test
}

// span is the holding cache-a's span of the outer call reports: the call's
// request, its term and its encoding, on inner's entry, with expiry.
func (test *callRecordTest) span(t *testing.T, withCall bool, expiresAtUnix int64) RemoteHolding {
	t.Helper()
	recipe, err := test.inner.cacheSharedResult().loadResultCall().deriveRecipeDigest(test.producer)
	require.NoError(t, err)
	request, err := test.frame.deriveRecipeDigest(test.producer)
	require.NoError(t, err)
	self, _, err := test.frame.selfDigestAndInputRefs(test.producer)
	require.NoError(t, err)
	desc := RemoteHolding{Recipe: recipe, Request: request, Field: "outer", Term: &RemoteTerm{Self: self}, ExpiresAtUnix: expiresAtUnix}
	if withCall {
		pb, err := test.frame.callPB(test.producer)
		require.NoError(t, err)
		desc.Call, err = pb.Encode()
		require.NoError(t, err)
	}
	return desc
}

func (test *callRecordTest) attach(t *testing.T, cloudCtx context.Context, desc RemoteHolding) {
	t.Helper()
	key := HolderKey{Cache: "cache-a", Number: uint64(test.inner.cacheSharedResult().id)}
	_, err := test.cloud.AttachRemoteHolding(cloudCtx, key, desc)
	require.NoError(t, err)
}

// freshHits merges the bundle into a new engine cache and reports whether the
// outer call hits there.
func (test *callRecordTest) freshHits(t *testing.T, bundle ValueBundle) bool {
	t.Helper()
	ctx, fresh, srv := transferTestCache(t)
	_, err := fresh.MergeValues(ctx, CloudCacheID, bundle)
	require.NoError(t, err)
	inner, err := fresh.GetOrInitCall(ctx, "test-session", srv,
		&CallRequest{ResultCall: callRecordTestFrame("inner"), IsPersistable: true},
		func(context.Context) (AnyResult, error) {
			t.Fatal("the returned entry itself was not merged")
			return nil, nil
		})
	require.NoError(t, err)
	require.True(t, inner.HitCache())
	ran := false
	_, err = fresh.GetOrInitCall(ctx, "test-session", srv,
		&CallRequest{ResultCall: test.frame.clone(), IsPersistable: true},
		func(context.Context) (AnyResult, error) {
			ran = true
			return NewResultForCall(&transferTestValue{Text: "ran again"}, test.frame)
		})
	require.NoError(t, err)
	return !ran
}

// A call that returned an existing entry hits on a fresh engine when the
// Cloud sends the call its span reported with the entry; without the call,
// the entry arrives and the call misses.
func TestCallRecordHitsOnAFreshEngine(t *testing.T) {
	t.Parallel()
	for name, withCall := range map[string]bool{"with the call": true, "without it": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cloud := storedPartTestCache(t, WithBlobStore())
			test := newCallRecordTest(t, ctx, cloud)
			test.attach(t, ctx, test.span(t, withCall, 0))
			built, err := cloud.StoredBundle(ctx, []uint64{test.number}, time.Now().Unix(), nil)
			require.NoError(t, err)
			if withCall {
				require.Len(t, built.Bundle.Calls, 1)
			} else {
				require.Empty(t, built.Bundle.Calls)
			}
			require.Equal(t, withCall, test.freshHits(t, built.Bundle))
		})
	}
}

// The call is the stored entry's, not the producing engine's: it is still
// sent once the engine is gone.
func TestCallRecordOutlivesItsEngine(t *testing.T) {
	t.Parallel()
	ctx, cloud := storedPartTestCache(t, WithBlobStore())
	test := newCallRecordTest(t, ctx, cloud)
	test.attach(t, ctx, test.span(t, true, 0))
	candidates := cloud.ReleaseRemoteCache(ctx, "cache-a").Candidates
	_, _, err := cloud.CollectRemoteHoldings(ctx, candidates, nil)
	require.NoError(t, err)
	built, err := cloud.StoredBundle(ctx, []uint64{test.number}, time.Now().Unix(), nil)
	require.NoError(t, err)
	require.Len(t, built.Bundle.Calls, 1)
	require.True(t, test.freshHits(t, built.Bundle))
}

// The call is saved with the Cloud's pool and sent after a restore, as it was
// sent before.
func TestCallRecordSurvivesARestore(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "cloud.db")
	ctx, cloud := storedPersistenceTestCloud(t, path)
	frame := callRecordTestFrame("outer")
	frame.ExtraDigests = []call.ExtraDigest{{Digest: digest.FromString("outer content"), Label: call.ExtraDigestLabelContent}}
	test := newCallRecordTestOf(t, ctx, cloud, frame)
	test.attach(t, ctx, test.span(t, true, 0))
	stored, _, err := cloud.SetStoredPart(ctx, test.number, storedBenchPart(1), 0)
	require.NoError(t, err)
	require.True(t, stored)
	before, err := cloud.StoredBundle(ctx, []uint64{test.number}, time.Now().Unix(), nil)
	require.NoError(t, err)
	require.Len(t, before.Bundle.Calls, 1)
	require.Equal(t, frame.ExtraDigests, before.Bundle.Calls[0].Extras)
	require.NoError(t, cloud.Close(ctx))

	ctx, cloud = storedPersistenceTestCloud(t, path)
	defer func() { require.NoError(t, cloud.Close(ctx)) }()
	built, err := cloud.StoredBundle(ctx, []uint64{test.number}, time.Now().Unix(), nil)
	require.NoError(t, err)
	require.Equal(t, before.Bundle.Calls, built.Bundle.Calls)
	test.cloud = cloud
	require.True(t, test.freshHits(t, built.Bundle))
}

// A stored entry that never expires takes the expiry of a call that returned
// it, as a local cache gives an entry the earliest expiry of its calls, and
// the bundle carries that expiry: a fresh engine doesn't keep the call past
// it.
func TestCallRecordGivesTheEntryItsExpiry(t *testing.T) {
	t.Parallel()
	ctx, cloud := storedPartTestCache(t, WithBlobStore())
	test := newCallRecordTest(t, ctx, cloud)
	expires := time.Now().Add(time.Hour).Unix()
	test.attach(t, ctx, test.span(t, true, expires))
	built, err := cloud.StoredBundle(ctx, []uint64{test.number}, time.Now().Unix(), nil)
	require.NoError(t, err)
	var got int64
	for _, value := range built.Bundle.Values {
		if value.SenderNumber == test.number {
			got = value.ExpiresAtUnix
		}
	}
	require.Equal(t, expires, got)
}

// A call row from before the save the Cloud was restored from adds its
// holding to a stored entry and leaves the entry as the save has it: the
// entry's expiry, kept calls and terms may have changed since the row
// applied, and the row would bring them back. The same row, from after the
// save, teaches them. (The content digest is a union, never undone: the
// holding's own teaching of it is the same either way.)
func TestACallRowFromBeforeTheLastSaveLeavesAStoredEntryAsTheSaveHasIt(t *testing.T) {
	t.Parallel()
	ctx, cloud := storedPartTestCache(t, WithBlobStore())
	test := newCallRecordTest(t, ctx, cloud)
	key := HolderKey{Cache: "cache-a", Number: uint64(test.inner.cacheSharedResult().id)}
	expires := time.Now().Add(time.Hour).Unix()
	desc := test.span(t, true, expires)

	desc.AppliedBeforeSave = true
	test.attach(t, ctx, desc)
	info, ok := cloud.RemoteEntryInfo(key)
	require.True(t, ok, "the row's holding is attached")
	require.True(t, info.Stored)
	require.Zero(t, info.StoredExpiresAtUnix, "the entry's expiry is the save's")
	require.Zero(t, keptCallCount(cloud, test.number), "no call is kept")
	terms := len(info.Terms)

	desc.AppliedBeforeSave = false
	test.attach(t, ctx, desc)
	info, ok = cloud.RemoteEntryInfo(key)
	require.True(t, ok)
	require.Equal(t, expires, info.StoredExpiresAtUnix)
	require.Equal(t, 1, keptCallCount(cloud, test.number))
	require.Greater(t, len(info.Terms), terms)
}

// A call row from before the save teaches an entry the Cloud holds no record
// of: the save lacks what it says of it.
func TestACallRowFromBeforeTheLastSaveTeachesAnEntryWithNoRecord(t *testing.T) {
	t.Parallel()
	ctx, cloud := storedPartTestCache(t, WithBlobStore())
	key := HolderKey{Cache: "cache-a", Number: 7}
	desc := RemoteHolding{Recipe: digest.FromString("recipe"), Request: digest.FromString("request"), Field: "outer",
		Term: &RemoteTerm{Self: digest.FromString("self")}, AppliedBeforeSave: true}
	_, err := cloud.AttachRemoteHolding(ctx, key, desc)
	require.NoError(t, err)
	info, ok := cloud.RemoteEntryInfo(key)
	require.True(t, ok)
	require.False(t, info.Stored)
	require.NotEmpty(t, info.Terms)
}

// The Cloud keeps one call per request digest: a second report of the same
// call adds nothing.
func TestCallRecordIsKeptOnce(t *testing.T) {
	t.Parallel()
	ctx, cloud := storedPartTestCache(t, WithBlobStore())
	test := newCallRecordTest(t, ctx, cloud)
	test.attach(t, ctx, test.span(t, true, 0))
	test.attach(t, ctx, test.span(t, true, 0))
	entry := storedBundleTestEntry(cloud, test.number)
	cloud.egraphMu.RLock()
	calls := len(entry.keptCallsLocked())
	cloud.egraphMu.RUnlock()
	require.Equal(t, 1, calls)
}

// perClientTestFrame is the call "outer" as client makes it: keyed to the
// client, as a call with cachePerClient is, and with no extra digest.
func perClientTestFrame(client string) *ResultCall {
	frame := callRecordTestFrame("outer")
	frame.ImplicitInputs = []*ResultCallArg{{Name: PerClientInput.Name, Value: &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: client}}}
	return frame
}

// keptCallCount is how many calls the Cloud keeps on its entry number.
func keptCallCount(cloud *Cache, number uint64) int {
	entry := storedBundleTestEntry(cloud, number)
	cloud.egraphMu.RLock()
	defer cloud.egraphMu.RUnlock()
	return len(entry.keptCallsLocked())
}

// A call keyed to the client that made it names its client in its recipe and
// in its term, so no other client can match it: the Cloud doesn't keep it,
// and no bundle sends it. The entry still takes the call's expiry, as a
// local cache's entry takes the earliest of its calls'.
func TestCallRecordKeyedToItsClientIsNotKept(t *testing.T) {
	t.Parallel()
	ctx, cloud := storedPartTestCache(t, WithBlobStore())
	test := newCallRecordTestOf(t, ctx, cloud, perClientTestFrame("a"))
	expires := time.Now().Add(time.Hour).Unix()
	desc := test.span(t, true, expires)
	desc.Reads, _ = callReadsTestRecord(t, "answer")
	test.attach(t, ctx, desc)
	require.Zero(t, keptCallCount(cloud, test.number))
	require.Empty(t, keptReadsTestState(t, cloud), "nor what it read")
	built, err := cloud.StoredBundle(ctx, []uint64{test.number}, time.Now().Unix(), nil)
	require.NoError(t, err)
	require.Empty(t, built.Bundle.Calls)
	require.Empty(t, built.Partial)
	var got int64
	for _, value := range built.Bundle.Values {
		if value.SenderNumber == test.number {
			got = value.ExpiresAtUnix
		}
	}
	require.Equal(t, expires, got)
}

// A span whose encoded call isn't the call it reports attaches its holding,
// with the call left out.
func TestCallRecordLeavesOutAMismatchedCall(t *testing.T) {
	t.Parallel()
	ctx, cloud := storedPartTestCache(t, WithBlobStore())
	test := newCallRecordTest(t, ctx, cloud)
	desc := test.span(t, true, 0)
	desc.Request = digest.FromString("another request")
	key := HolderKey{Cache: "cache-b", Number: 7}
	_, err := cloud.AttachRemoteHolding(ctx, key, desc)
	require.NoError(t, err)
	info, ok := cloud.RemoteEntryInfo(key)
	require.True(t, ok, "the holding attached")
	require.Equal(t, test.number, info.Number)
	entry := storedBundleTestEntry(cloud, test.number)
	cloud.egraphMu.RLock()
	calls := len(entry.keptCallsLocked())
	cloud.egraphMu.RUnlock()
	require.Zero(t, calls)
}

// A call whose input is a digest-witnessed string's digest, which no entry
// stands for, is sent, and names the input by a list as any other.
func TestCallRecordWithAWitnessInputIsSent(t *testing.T) {
	t.Parallel()
	frame := callRecordTestFrame("outer")
	frame.Args = []*ResultCallArg{{Name: "execMD", Value: &ResultCallLiteral{
		Kind:                 ResultCallLiteralKindDigestedString,
		DigestedStringValue:  `{"clientID":"a"}`,
		DigestedStringDigest: digest.FromString("exec metadata"),
	}}}
	ctx, cloud := storedPartTestCache(t, WithBlobStore())
	test := newCallRecordTestOf(t, ctx, cloud, frame)
	test.attach(t, ctx, test.span(t, true, 0))
	built, err := cloud.StoredBundle(ctx, []uint64{test.number}, time.Now().Unix(), nil)
	require.NoError(t, err)
	require.Len(t, built.Bundle.Calls, 1)
	require.Equal(t, []int{1}, built.Bundle.Calls[0].Inputs)
	require.Equal(t, [][]string{{digest.FromString("exec metadata").String()}}, built.Bundle.InputDigests)
	require.True(t, test.freshHits(t, built.Bundle))
}

// receiverTestFrame is a receiver's call as client makes it: its recipe is
// the client's own, and its content is the same for every client, as a
// module's _implementationScoped is.
func receiverTestFrame(client string) *ResultCall {
	frame := callRecordTestFrame("receiver")
	frame.ImplicitInputs = []*ResultCallArg{{Name: "cachePerClient", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: client}}}
	frame.ExtraDigests = []call.ExtraDigest{{Digest: digest.FromString("receiver content"), Label: call.ExtraDigestLabelContent}}
	return frame
}

// receiverTestCall is the call "outer" on the receiver of client.
func receiverTestCall(client string) *ResultCall {
	frame := callRecordTestFrame("outer")
	frame.Receiver = &ResultCallRef{Call: receiverTestFrame(client)}
	return frame
}

// receiverCallTest is cache-a's call outer on its own receiver A, returning
// inner, and a Cloud that stored inner and A and kept the call.
type receiverCallTest struct {
	*callRecordTest
	// srv is cache-a's server.
	srv      *Server
	receiver AnyResult
	// receiverNumber is the Cloud's number for A.
	receiverNumber uint64
	// reads is what cache-b's span of its call reports of what it read
	// (RemoteHolding.Reads), if anything.
	reads string
}

func newReceiverCallTest(t *testing.T) *receiverCallTest {
	t.Helper()
	return newReceiverCallTestKeeping(t, true)
}

// newReceiverCallTestKeeping is newReceiverCallTest, with the Cloud keeping
// cache-a's call on A only with keepCall.
func newReceiverCallTestKeeping(t *testing.T, keepCall bool) *receiverCallTest {
	t.Helper()
	cloudCtx, cloud := storedPartTestCache(t, WithBlobStore())
	ctx, producer, srv := transferTestCache(t)
	test := &receiverCallTest{callRecordTest: &callRecordTest{ctx: ctx, producer: producer, frame: receiverTestCall("a"), cloud: cloud}, srv: srv}
	test.inner = persistedListTestResult(t, ctx, producer, srv, "inner", &transferTestValue{Text: "inner"})
	receiver, err := producer.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: receiverTestFrame("a"), IsPersistable: true},
		func(context.Context) (AnyResult, error) {
			return NewResultForCall(&transferTestValue{Text: "receiver"}, receiverTestFrame("a"))
		})
	require.NoError(t, err)
	test.receiver = receiver
	_, err = producer.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: test.frame, IsPersistable: true},
		func(context.Context) (AnyResult, error) { return test.inner, nil })
	require.NoError(t, err)
	numbers := storedPersistenceTestMerge(t, cloudCtx, cloud, exportTestBundle(t, ctx, producer, test.inner, receiver))
	require.Len(t, numbers, 2)
	for _, number := range numbers {
		if storedTestFrame(t, cloud, storedBundleTestEntry(cloud, number)).Field == "receiver" {
			test.receiverNumber = number
		} else {
			test.number = number
		}
	}
	if keepCall {
		test.attach(t, cloudCtx, test.span(t, true, 0))
	}
	return test
}

// freshReceiverHits merges the bundle into a new engine cache whose client
// "b" makes its own receiver, and reports whether b's call on it hits.
func (test *receiverCallTest) freshReceiverHits(t *testing.T, bundle ValueBundle) bool {
	t.Helper()
	ctx, fresh, srv := transferTestCache(t)
	_, err := fresh.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: receiverTestFrame("b"), IsPersistable: true},
		func(context.Context) (AnyResult, error) {
			return NewResultForCall(&transferTestValue{Text: "receiver"}, receiverTestFrame("b"))
		})
	require.NoError(t, err)
	_, err = fresh.MergeValues(ctx, CloudCacheID, bundle)
	require.NoError(t, err)
	ran := false
	_, err = fresh.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: receiverTestCall("b"), IsPersistable: true},
		func(context.Context) (AnyResult, error) {
			ran = true
			return NewResultForCall(&transferTestValue{Text: "ran again"}, receiverTestCall("b"))
		})
	require.NoError(t, err)
	return !ran
}

// A bundle for a recipient whose check made a term sends the call the entry
// keeps of the term, though another check's run made it. Check A made outer on
// its receiver, which the Cloud stores. Check B made outer on its own
// receiver, equal in content: the Cloud knows B's receiver's recipe, in the
// same class as A's by their content, but stores no record of it, as it
// stores one record of a class. The two calls are one term, of which the entry
// keeps A's call alone. B's bundle, naming B's call and its term, sends A's
// call with the digests of A's receiver's class and no row of it, and a fresh
// engine whose client makes a receiver of its own, under a recipe no run made
// before, hits outer by its term and runs nothing.
func TestACallOfATermItsCheckMadeIsSentAsTheCallTheEntryKeeps(t *testing.T) {
	t.Parallel()
	test := newReceiverCallTest(t)
	cloudCtx := context.Background()
	inner, err := test.inner.cacheSharedResult().loadResultCall().deriveRecipeDigest(test.producer)
	require.NoError(t, err)
	receiverB, err := receiverTestFrame("b").deriveRecipeDigest(test.producer)
	require.NoError(t, err)
	callB := receiverTestCall("b")
	requestB, err := callB.deriveRecipeDigest(test.producer)
	require.NoError(t, err)
	selfB, _, err := callB.selfDigestAndInputRefs(test.producer)
	require.NoError(t, err)
	pb, err := callB.callPB(test.producer)
	require.NoError(t, err)
	encodedB, err := pb.Encode()
	require.NoError(t, err)
	// B's receiver, reported by its engine with its content, never stored.
	_, err = test.cloud.AttachRemoteHolding(cloudCtx, HolderKey{Cache: "cache-b", Number: 1},
		RemoteHolding{Recipe: receiverB, Field: "receiver", ContentDigest: digest.FromString("receiver content")})
	require.NoError(t, err)
	// B's call, which returned inner.
	_, err = test.cloud.AttachRemoteHolding(cloudCtx, HolderKey{Cache: "cache-b", Number: 2},
		RemoteHolding{Recipe: inner, Request: requestB, Field: "outer", Call: encodedB, Term: &RemoteTerm{Self: selfB}})
	require.NoError(t, err)
	entry := storedBundleTestEntry(test.cloud, test.number)
	test.cloud.egraphMu.RLock()
	kept := len(entry.keptCallsLocked())
	keys := map[string]int{}
	for _, call := range entry.keptCallsLocked() {
		keys[test.cloud.keptCallTermKeyLocked(call)]++
	}
	test.cloud.egraphMu.RUnlock()
	require.Equal(t, 1, kept, "the Cloud keeps one call of the term on inner, A's")
	require.Len(t, keys, 1)

	held := &HeldBy{Calls: func(r digest.Digest) bool { return r == requestB }, Terms: []RemoteTerm{{Self: selfB, Inputs: []digest.Digest{receiverB}}}}
	built, err := test.cloud.StoredBundle(test.ctx, []uint64{test.number}, time.Now().Unix(), held)
	require.NoError(t, err)
	sizes, err := test.cloud.StoredSizes(test.ctx, []uint64{test.number}, time.Now().Unix(), held)
	require.NoError(t, err)
	require.Equal(t, len(built.Bundle.Values), sizes[0].Records, "priced as built")
	require.Len(t, built.Bundle.Calls, 1, "one call of B's term")
	require.Len(t, built.Bundle.Values, 1, "no row of a receiver")
	require.Equal(t, []int{1}, built.Bundle.Calls[0].Inputs)
	require.Contains(t, built.Bundle.InputDigests[0], digest.FromString("receiver content").String())

	ctx, fresh, srv := transferTestCache(t)
	_, err = fresh.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: receiverTestFrame("c"), IsPersistable: true},
		func(context.Context) (AnyResult, error) {
			return NewResultForCall(&transferTestValue{Text: "receiver"}, receiverTestFrame("c"))
		})
	require.NoError(t, err)
	_, err = fresh.MergeValues(ctx, CloudCacheID, built.Bundle)
	require.NoError(t, err)
	ran := false
	_, err = fresh.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: receiverTestCall("c"), IsPersistable: true},
		func(context.Context) (AnyResult, error) {
			ran = true
			return NewResultForCall(&transferTestValue{Text: "ran again"}, receiverTestCall("c"))
		})
	require.NoError(t, err)
	require.False(t, ran, "a fresh engine's client hits outer on its own receiver by its term")
}

// A call whose input the Cloud knows only by its class is sent with that
// class's digests. Check A made its receiver, which the Cloud stores, and no
// call on it. Check B made outer on its own receiver, equal in content: the
// Cloud knows B's receiver's recipe, in the same class as A's by their
// content, but stores no record of it, and keeps B's call alone on inner. B's
// bundle sends B's call, naming its input by B's receiver's recipe, A's and
// their content, and a fresh engine whose client makes a receiver of its own,
// under a recipe no run made before, puts it in that class, hits outer by its
// term and runs nothing. A workspace derived in every session, which takes its
// content's identity, is such a receiver: the Cloud stores one of a class, and
// every other session's read on it was carried without its call.
func TestACallWhoseInputTheCloudKnowsOnlyByItsClassIsSent(t *testing.T) {
	t.Parallel()
	test := newReceiverCallTestKeeping(t, false)
	cloudCtx := context.Background()
	inner, err := test.inner.cacheSharedResult().loadResultCall().deriveRecipeDigest(test.producer)
	require.NoError(t, err)
	receiverB, err := receiverTestFrame("b").deriveRecipeDigest(test.producer)
	require.NoError(t, err)
	callB := receiverTestCall("b")
	requestB, err := callB.deriveRecipeDigest(test.producer)
	require.NoError(t, err)
	selfB, _, err := callB.selfDigestAndInputRefs(test.producer)
	require.NoError(t, err)
	pb, err := callB.callPB(test.producer)
	require.NoError(t, err)
	encodedB, err := pb.Encode()
	require.NoError(t, err)
	// B's receiver, reported by its engine with its content, never stored.
	_, err = test.cloud.AttachRemoteHolding(cloudCtx, HolderKey{Cache: "cache-b", Number: 1},
		RemoteHolding{Recipe: receiverB, Field: "receiver", ContentDigest: digest.FromString("receiver content")})
	require.NoError(t, err)
	// B's call, which returned inner.
	_, err = test.cloud.AttachRemoteHolding(cloudCtx, HolderKey{Cache: "cache-b", Number: 2},
		RemoteHolding{Recipe: inner, Request: requestB, Field: "outer", Call: encodedB, Term: &RemoteTerm{Self: selfB}})
	require.NoError(t, err)
	entry := storedBundleTestEntry(test.cloud, test.number)
	test.cloud.egraphMu.RLock()
	kept := len(entry.keptCallsLocked())
	test.cloud.egraphMu.RUnlock()
	require.Equal(t, 1, kept, "the Cloud keeps B's call alone on inner")

	held := &HeldBy{Calls: func(r digest.Digest) bool { return r == requestB }}
	built, err := test.cloud.StoredBundle(test.ctx, []uint64{test.number}, time.Now().Unix(), held)
	require.NoError(t, err)
	sizes, err := test.cloud.StoredSizes(test.ctx, []uint64{test.number}, time.Now().Unix(), held)
	require.NoError(t, err)
	require.Equal(t, len(built.Bundle.Values), sizes[0].Records, "priced as built")
	require.Empty(t, built.Partial, "inner goes with its call")
	require.Len(t, built.Bundle.Calls, 1)
	require.Equal(t, requestB, built.Bundle.Calls[0].Recipe, "B's own call")
	require.Len(t, built.Bundle.Values, 1, "no row of a receiver")
	require.Equal(t, []int{1}, built.Bundle.Calls[0].Inputs)
	recipeA, err := receiverTestFrame("a").deriveRecipeDigest(test.producer)
	require.NoError(t, err)
	require.Equal(t, receiverB.String(), built.Bundle.InputDigests[0][0], "the digest B's call names its input by")
	require.Subset(t, built.Bundle.InputDigests[0], []string{recipeA.String(), digest.FromString("receiver content").String()})

	ctx, fresh, srv := transferTestCache(t)
	_, err = fresh.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: receiverTestFrame("c"), IsPersistable: true},
		func(context.Context) (AnyResult, error) {
			return NewResultForCall(&transferTestValue{Text: "receiver"}, receiverTestFrame("c"))
		})
	require.NoError(t, err)
	_, err = fresh.MergeValues(ctx, CloudCacheID, built.Bundle)
	require.NoError(t, err)
	ran := false
	_, err = fresh.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: receiverTestCall("c"), IsPersistable: true},
		func(context.Context) (AnyResult, error) {
			ran = true
			return NewResultForCall(&transferTestValue{Text: "ran again"}, receiverTestCall("c"))
		})
	require.NoError(t, err)
	require.False(t, ran, "a fresh engine's client hits outer on its own receiver by its term")
}

// attachCallOnB has cache-b report outer on its own receiver B, equal in
// content to A's, returning inner, with the expiry its span reports. With
// stored, the Cloud stores B's receiver from cache-b's export; without, it
// only knows B's receiver's recipe, in A's class by their content. It
// returns B's call's request digest and its encoding.
func (test *receiverCallTest) attachCallOnB(t *testing.T, stored bool, expiresAtUnix int64) (digest.Digest, string) {
	t.Helper()
	cloud := test.cloud
	bctx, b, bsrv := transferTestCache(t)
	callB := receiverTestCall("b")
	requestB, err := callB.deriveRecipeDigest(b)
	require.NoError(t, err)
	pb, err := callB.callPB(b)
	require.NoError(t, err)
	encodedB, err := pb.Encode()
	require.NoError(t, err)
	if stored {
		inner := persistedListTestResult(t, bctx, b, bsrv, "inner", &transferTestValue{Text: "inner"})
		receiverB, err := b.GetOrInitCall(bctx, "test-session", bsrv, &CallRequest{ResultCall: receiverTestFrame("b"), IsPersistable: true},
			func(context.Context) (AnyResult, error) {
				return NewResultForCall(&transferTestValue{Text: "receiver"}, receiverTestFrame("b"))
			})
		require.NoError(t, err)
		_, err = b.GetOrInitCall(bctx, "test-session", bsrv, &CallRequest{ResultCall: callB, IsPersistable: true},
			func(context.Context) (AnyResult, error) { return inner, nil })
		require.NoError(t, err)
		_, err = cloud.MergeValues(test.ctx, "cache-b", exportTestBundle(t, bctx, b, inner, receiverB))
		require.NoError(t, err)
		bTest := &callRecordTest{ctx: bctx, producer: b, frame: callB, inner: inner, cloud: cloud}
		span := bTest.span(t, true, expiresAtUnix)
		span.Reads = test.reads
		_, err = cloud.AttachRemoteHolding(test.ctx, HolderKey{Cache: "cache-b", Number: uint64(inner.cacheSharedResult().id)}, span)
		require.NoError(t, err)
		return requestB, encodedB
	}
	inner, err := test.inner.cacheSharedResult().loadResultCall().deriveRecipeDigest(test.producer)
	require.NoError(t, err)
	receiverB, err := receiverTestFrame("b").deriveRecipeDigest(b)
	require.NoError(t, err)
	selfB, _, err := callB.selfDigestAndInputRefs(b)
	require.NoError(t, err)
	_, err = cloud.AttachRemoteHolding(test.ctx, HolderKey{Cache: "cache-b", Number: 1},
		RemoteHolding{Recipe: receiverB, Field: "receiver", ContentDigest: digest.FromString("receiver content")})
	require.NoError(t, err)
	_, err = cloud.AttachRemoteHolding(test.ctx, HolderKey{Cache: "cache-b", Number: 2},
		RemoteHolding{Recipe: inner, Request: requestB, Field: "outer", Call: encodedB, Term: &RemoteTerm{Self: selfB}, ExpiresAtUnix: expiresAtUnix, Reads: test.reads})
	require.NoError(t, err)
	return requestB, encodedB
}

// keptCallRequests are the request digests of the calls the Cloud keeps on
// its entry number.
func keptCallRequests(cloud *Cache, number uint64) []digest.Digest {
	entry := storedBundleTestEntry(cloud, number)
	cloud.egraphMu.RLock()
	defer cloud.egraphMu.RUnlock()
	return slices.Sorted(maps.Keys(entry.keptCallsLocked()))
}

// A call of a term its entry keeps a call of adds nothing a bundle sends: a
// bundle sends one call of a term, and the cache matches the term, as a
// local cache adds no second term of a term it has. A's call, whose receiver
// the Cloud stores, is kept; B's call of the same term on its own receiver,
// which the Cloud knows in A's class but stores no record of, is not. The
// entry still takes B's call's expiry, the earlier, as a local cache's entry
// takes the earliest of its calls'.
func TestACallOfAKeptTermIsNotKeptAgain(t *testing.T) {
	t.Parallel()
	test := newReceiverCallTest(t)
	requestA, err := test.frame.deriveRecipeDigest(test.producer)
	require.NoError(t, err)
	expires := time.Now().Add(time.Hour).Unix()
	test.attachCallOnB(t, false, expires)
	require.Equal(t, []digest.Digest{requestA}, keptCallRequests(test.cloud, test.number), "one call of the term: A's")
	built, err := test.cloud.StoredBundle(test.ctx, []uint64{test.number}, time.Now().Unix(), nil)
	require.NoError(t, err)
	var got int64
	for _, value := range built.Bundle.Values {
		if value.SenderNumber == test.number {
			got = value.ExpiresAtUnix
		}
	}
	require.Equal(t, expires, got, "the entry takes B's call's expiry")
}

// Two calls kept on an entry as two terms become one term when their inputs'
// classes are joined: B's call was kept while the Cloud knew no class of B's
// receiver, and B's receiver then joined A's class by its content. The next
// call kept on the entry leaves one call of the joined term, the first by
// request digest.
func TestAKeptCallLeavesOneCallOfATermAUnionJoined(t *testing.T) {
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
	require.ElementsMatch(t, []digest.Digest{requestA, requestB}, keptCallRequests(cloud, test.number), "B's call, its own term")

	receiverB, err := receiverTestFrame("b").deriveRecipeDigest(test.producer)
	require.NoError(t, err)
	_, err = cloud.AttachRemoteHolding(test.ctx, HolderKey{Cache: "cache-b", Number: 1},
		RemoteHolding{Recipe: receiverB, Field: "receiver", ContentDigest: digest.FromString("receiver content")})
	require.NoError(t, err)
	cloud.egraphMu.RLock()
	groups := len(cloud.keptCallTermsLocked(storedBundleTestEntryLocked(cloud, test.number)))
	cloud.egraphMu.RUnlock()
	require.Equal(t, 1, groups, "B's receiver joined A's class: one term")

	// Another call on A's receiver, of another term, returning inner.
	other := callRecordTestFrame("other")
	other.Receiver = &ResultCallRef{Call: receiverTestFrame("a")}
	requestOther, selfOther, encodedOther := encode(other)
	_, err = cloud.AttachRemoteHolding(test.ctx, HolderKey{Cache: "cache-a", Number: 99},
		RemoteHolding{Recipe: inner, Request: requestOther, Field: "other", Call: encodedOther, Term: &RemoteTerm{Self: selfOther}})
	require.NoError(t, err)
	require.ElementsMatch(t, []digest.Digest{min(requestA, requestB), requestOther}, keptCallRequests(cloud, test.number), "one call of the joined term")
}

// A bundle for a recipient that names a term none of whose kept calls is
// one its check made, as when the Cloud keeps another run's call of a term
// the check made, sends that term's call, and a fresh engine with a receiver
// of its own hits it. A recipient that names neither the term nor any of its
// calls gets no call of it.
func TestABundleSendsATermItsRecipientNamed(t *testing.T) {
	t.Parallel()
	test := newReceiverCallTest(t)
	cloudCtx := context.Background()
	receiverB, err := receiverTestFrame("b").deriveRecipeDigest(test.producer)
	require.NoError(t, err)
	selfB, _, err := receiverTestCall("b").selfDigestAndInputRefs(test.producer)
	require.NoError(t, err)
	// B's receiver, reported by its engine with its content, never stored:
	// the Cloud knows its recipe, in the class of A's.
	_, err = test.cloud.AttachRemoteHolding(cloudCtx, HolderKey{Cache: "cache-b", Number: 1},
		RemoteHolding{Recipe: receiverB, Field: "receiver", ContentDigest: digest.FromString("receiver content")})
	require.NoError(t, err)
	none := func(digest.Digest) bool { return false }
	for name, terms := range map[string][]RemoteTerm{
		"named":     {{Self: selfB, Inputs: []digest.Digest{receiverB}}},
		"not named": nil,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			held := &HeldBy{Calls: none, Terms: terms}
			built, err := test.cloud.StoredBundle(test.ctx, []uint64{test.number}, time.Now().Unix(), held)
			require.NoError(t, err)
			sizes, err := test.cloud.StoredSizes(test.ctx, []uint64{test.number}, time.Now().Unix(), held)
			require.NoError(t, err)
			require.Equal(t, len(built.Bundle.Values), sizes[0].Records, "priced as built")
			closure, err := test.cloud.StoredClosure(test.ctx, []uint64{test.number}, time.Now().Unix(), held)
			require.NoError(t, err)
			require.Equal(t, storedClosureTestOf(built.Bundle), closure.Entries, "listed as built")
			if terms == nil {
				require.Empty(t, built.Bundle.Calls)
				require.Empty(t, built.Bundle.InputDigests)
				return
			}
			require.Len(t, built.Bundle.Calls, 1, "the named term's call")
			require.Len(t, built.Bundle.Calls[0].Inputs, 1)
			require.True(t, test.freshReceiverHits(t, built.Bundle))
		})
	}
}

// Pricing builds the index of a recipient's named terms once, whatever the
// roots it prices: a set's file prices thousands of roots and names
// thousands of terms, and an index built for each root made each of its
// price reads take 6 to 13 s, against 0.2 to 0.3 s for a file that names
// none. Pricing two roots, building their bundle, listing their closure and
// asking which of them it sends a call on for one recipient builds its index
// once.
func TestPricingBuildsARecipientsNamedTermsOnce(t *testing.T) {
	t.Parallel()
	test := newReceiverCallTest(t)
	selfB, _, err := receiverTestCall("b").selfDigestAndInputRefs(test.producer)
	require.NoError(t, err)
	receiverB, err := receiverTestFrame("b").deriveRecipeDigest(test.producer)
	require.NoError(t, err)
	held := &HeldBy{Calls: func(digest.Digest) bool { return false }, Terms: []RemoteTerm{{Self: selfB, Inputs: []digest.Digest{receiverB}}}}
	roots := []uint64{test.number, test.receiverNumber}
	_, err = test.cloud.StoredSizes(test.ctx, roots, time.Now().Unix(), held)
	require.NoError(t, err)
	_, err = test.cloud.StoredBundle(test.ctx, roots, time.Now().Unix(), held)
	require.NoError(t, err)
	_, err = test.cloud.StoredClosure(test.ctx, roots, time.Now().Unix(), held)
	require.NoError(t, err)
	_, err = test.cloud.StoredCalls(test.ctx, roots, time.Now().Unix(), held)
	require.NoError(t, err)
	require.Equal(t, int32(1), held.namedBuilds.Load(), "one index for the recipient")
}

// Matching kept calls' terms against a recipient's terms keys each of the
// recipient's terms once in a hold of egraphMu, not once for each kept call
// it is compared with: a set's file names thousands of terms of one self
// digest, an entry keeps calls of that self digest from many runs, and keys
// taken at each comparison held a single read of the lock for seconds. A
// bundle reads in one hold, so building one for a recipient naming n terms
// of one self digest, over an entry that keeps calls of that self digest as
// groups terms, none of which the recipient names, takes at most n+groups
// keys.
func TestABundleKeysARecipientsTermsOnceInAHold(t *testing.T) {
	t.Parallel()
	test := newReceiverCallTest(t)
	cloudCtx := context.Background()
	inner, err := test.inner.cacheSharedResult().loadResultCall().deriveRecipeDigest(test.producer)
	require.NoError(t, err)
	// More calls of outer that returned inner, each on a receiver of its own
	// that the Cloud has no class for: each a term of its own, all of one
	// self digest.
	const calls, n = 8, 16
	var self digest.Digest
	for i := range calls {
		call := receiverTestCall(fmt.Sprintf("k%d", i))
		request, err := call.deriveRecipeDigest(test.producer)
		require.NoError(t, err)
		self, _, err = call.selfDigestAndInputRefs(test.producer)
		require.NoError(t, err)
		pb, err := call.callPB(test.producer)
		require.NoError(t, err)
		encoded, err := pb.Encode()
		require.NoError(t, err)
		_, err = test.cloud.AttachRemoteHolding(cloudCtx, HolderKey{Cache: "cache-k", Number: uint64(i + 1)},
			RemoteHolding{Recipe: inner, Request: request, Field: "outer", Call: encoded, Term: &RemoteTerm{Self: self}})
		require.NoError(t, err)
	}
	entry := storedBundleTestEntry(test.cloud, test.number)
	test.cloud.egraphMu.RLock()
	groups := len(test.cloud.keptCallTermsLocked(entry))
	test.cloud.egraphMu.RUnlock()
	require.Equal(t, calls+1, groups, "inner keeps a call of each term")

	// n terms of that self digest, over inputs no kept call takes.
	terms := make([]RemoteTerm, n)
	for i := range terms {
		terms[i] = RemoteTerm{Self: self, Inputs: []digest.Digest{digest.FromString(fmt.Sprintf("another input %d", i))}}
	}
	none := func(digest.Digest) bool { return false }
	held := &HeldBy{Calls: none, Terms: terms}
	keyed := 0
	test.cloud.testCallTermKeyed = func() { keyed++ }
	// What a bundle keys for a recipient naming no terms: this package's
	// tests check each grouping of an entry's kept calls against one built
	// fresh (verifyKeptCallTerms), which keys each kept call.
	_, err = test.cloud.StoredBundle(test.ctx, []uint64{test.number}, time.Now().Unix(), &HeldBy{Calls: none})
	require.NoError(t, err)
	checked := keyed
	keyed = 0
	built, err := test.cloud.StoredBundle(test.ctx, []uint64{test.number}, time.Now().Unix(), held)
	require.NoError(t, err)
	require.Empty(t, built.Bundle.Calls, "the recipient names none of inner's terms")
	require.LessOrEqual(t, keyed-checked, n+groups, "each of the recipient's terms keyed once, and each kept term once")
}

// A build that lets egraphMu go between entries sends the call of a term the
// recipient names though the class of the call's input is merged into another
// while the build has let the lock go: the term's key and the call's are both
// taken over the classes as they stand.
func TestANamedTermsCallIsSentThoughItsInputsClassMergesDuringTheBuild(t *testing.T) {
	t.Parallel()
	test := newReceiverCallTest(t)
	cloud := test.cloud
	entry := storedBundleTestEntry(cloud, test.number)
	cloud.egraphMu.RLock()
	var term RemoteTerm
	for _, kept := range entry.keptCallsLocked() {
		term = RemoteTerm{Self: kept.id.self, Inputs: slices.Clone(kept.id.inputs)}
	}
	cloud.egraphMu.RUnlock()
	require.Len(t, term.Inputs, 1)
	held := &HeldBy{Calls: func(digest.Digest) bool { return false }, Terms: []RemoteTerm{term}}
	built, err := cloud.StoredBundle(test.ctx, []uint64{test.number}, time.Now().Unix(), held)
	require.NoError(t, err)
	require.Len(t, built.Bundle.Calls, 1)

	// Each time the build lets the lock go, the input's class is merged into
	// another class of a higher rank, which keeps its own root: the input's
	// class root moves, as it does when a write unions it with a larger class.
	cloud.readPieceSize = 1
	merges := 0
	cloud.testReadPieceYielded = func() {
		cloud.egraphMu.Lock()
		defer cloud.egraphMu.Unlock()
		input := cloud.egraphDigestToClass[term.Inputs[0].String()]
		before := cloud.eqClassRootLocked(input)
		other := cloud.ensureEqClassForDigestLocked(test.ctx, fmt.Sprintf("sha256:other-%d", merges))
		cloud.egraphRanks[other] = cloud.egraphRanks[before] + 1
		cloud.mergeEqClassesLocked(test.ctx, before, other)
		if cloud.eqClassRootLocked(input) != before {
			merges++
		}
	}
	built, err = cloud.StoredBundle(test.ctx, []uint64{test.number}, time.Now().Unix(), held)
	require.NoError(t, err)
	require.Positive(t, merges, "the input's class root moved while the build had let the lock go")
	require.Zero(t, cloud.StoredBundlesBuiltAgain(), "built in pieces")
	require.Len(t, built.Bundle.Calls, 1)
}

// A build in pieces takes its recipient's term keys again once it has let
// egraphMu go, as a key taken before a union names a class root that has
// moved. Inner keeps a call of outer on receiver A and other one on receiver C,
// of two classes, and the recipient names both terms, which share outer's self
// digest. Building in pieces of one step, with each receiver's class merged
// into a new one each time the build lets the lock go, matches inner's term,
// lets the lock go before other's entry and then matches its term: it sends
// both calls, as a build in one hold does.
func TestANamedTermsKeysAreTakenAgainOnceABuildLetsTheLockGo(t *testing.T) {
	t.Parallel()
	test := newReceiverCallTest(t)
	cloud := test.cloud
	// cache-c's outer on its own receiver C, of other content than A's,
	// returning other: a second term of outer's self digest, on an entry of
	// its own.
	cctx, c, csrv := transferTestCache(t)
	frameC := receiverTestFrame("c")
	frameC.ExtraDigests = []call.ExtraDigest{{Digest: digest.FromString("other receiver content"), Label: call.ExtraDigestLabelContent}}
	callC := callRecordTestFrame("outer")
	callC.Receiver = &ResultCallRef{Call: frameC}
	other := persistedListTestResult(t, cctx, c, csrv, "other", &transferTestValue{Text: "other"})
	receiverC, err := c.GetOrInitCall(cctx, "test-session", csrv, &CallRequest{ResultCall: frameC, IsPersistable: true},
		func(context.Context) (AnyResult, error) {
			return NewResultForCall(&transferTestValue{Text: "other receiver"}, frameC)
		})
	require.NoError(t, err)
	_, err = c.GetOrInitCall(cctx, "test-session", csrv, &CallRequest{ResultCall: callC, IsPersistable: true},
		func(context.Context) (AnyResult, error) { return other, nil })
	require.NoError(t, err)
	var numberC uint64
	for _, number := range storedPersistenceTestMerge(t, test.ctx, cloud, exportTestBundle(t, cctx, c, other, receiverC)) {
		if storedTestFrame(t, cloud, storedBundleTestEntry(cloud, number)).Field == "other" {
			numberC = number
		}
	}
	require.NotZero(t, numberC)
	cTest := &callRecordTest{ctx: cctx, producer: c, frame: callC, inner: other, cloud: cloud}
	_, err = cloud.AttachRemoteHolding(test.ctx, HolderKey{Cache: "cache-c", Number: uint64(other.cacheSharedResult().id)}, cTest.span(t, true, 0))
	require.NoError(t, err)

	roots := []uint64{test.number, numberC}
	var terms []RemoteTerm
	cloud.egraphMu.RLock()
	for _, number := range roots {
		for _, kept := range storedBundleTestEntryLocked(cloud, number).keptCallsLocked() {
			terms = append(terms, RemoteTerm{Self: kept.id.self, Inputs: slices.Clone(kept.id.inputs)})
		}
	}
	cloud.egraphMu.RUnlock()
	require.Len(t, terms, 2, "a call kept on each entry")
	require.Equal(t, terms[0].Self, terms[1].Self, "of one self digest")
	held := &HeldBy{Calls: func(digest.Digest) bool { return false }, Terms: terms}
	built, err := cloud.StoredBundle(test.ctx, roots, time.Now().Unix(), held)
	require.NoError(t, err)
	require.Len(t, built.Bundle.Calls, 2, "both named terms' calls")

	// Each time the build lets the lock go, each receiver's class is merged
	// into another of a higher rank, which keeps its own root.
	cloud.readPieceSize = 1
	merges := 0
	cloud.testReadPieceYielded = func() {
		cloud.egraphMu.Lock()
		defer cloud.egraphMu.Unlock()
		for _, term := range terms {
			input := cloud.egraphDigestToClass[term.Inputs[0].String()]
			before := cloud.eqClassRootLocked(input)
			other := cloud.ensureEqClassForDigestLocked(test.ctx, fmt.Sprintf("sha256:other-%d", merges))
			cloud.egraphRanks[other] = cloud.egraphRanks[before] + 1
			cloud.mergeEqClassesLocked(test.ctx, before, other)
			if cloud.eqClassRootLocked(input) != before {
				merges++
			}
		}
	}
	built, err = cloud.StoredBundle(test.ctx, roots, time.Now().Unix(), held)
	require.NoError(t, err)
	require.Positive(t, merges, "the receivers' class roots moved while the build had let the lock go")
	require.Zero(t, cloud.StoredBundlesBuiltAgain(), "built in pieces")
	require.Len(t, built.Bundle.Calls, 2)
}

// A call on a receiver whose recipe is per client hits on a fresh engine with
// a receiver of its own, by its term: the bundle carries the call with the
// digests of the producer's receiver's class, whose content joins the fresh
// engine's, whether or not it carries the receiver's record.
func TestCallRecordHitsOverAnEquivalentReceiver(t *testing.T) {
	t.Parallel()
	for name, roots := range map[string]func(*receiverCallTest) []uint64{
		// The bundle carries the receiver already.
		"carried": func(test *receiverCallTest) []uint64 { return []uint64{test.number, test.receiverNumber} },
		// The bundle carries no row of the receiver.
		"named only": func(test *receiverCallTest) []uint64 { return []uint64{test.number} },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			test := newReceiverCallTest(t)
			built, err := test.cloud.StoredBundle(test.ctx, roots(test), time.Now().Unix(), nil)
			require.NoError(t, err)
			require.Len(t, built.Bundle.Calls, 1)
			require.Len(t, built.Bundle.Values, len(roots(test)))
			require.True(t, test.freshReceiverHits(t, built.Bundle))
		})
	}
}

// A bundle for a recipient whose check didn't make a kept call sends neither
// the call nor its input's digests: an engine that ran the check itself would
// not hold the call. For one whose check made it, both go, and it hits.
// StoredSizes prices each as it is built.
func TestCallRecordOfAnotherCheckIsNotSent(t *testing.T) {
	t.Parallel()
	test := newReceiverCallTest(t)
	request, err := test.frame.deriveRecipeDigest(test.producer)
	require.NoError(t, err)
	for name, made := range map[string]bool{"made by another check": false, "made by its check": true} {
		t.Run(name, func(t *testing.T) {
			held := &HeldBy{Calls: func(r digest.Digest) bool { return made && r == request }}
			built, err := test.cloud.StoredBundle(test.ctx, []uint64{test.number}, time.Now().Unix(), held)
			require.NoError(t, err)
			sizes, err := test.cloud.StoredSizes(test.ctx, []uint64{test.number}, time.Now().Unix(), held)
			require.NoError(t, err)
			require.Equal(t, len(built.Bundle.Values), sizes[0].Records, "priced as built")
			require.Empty(t, built.Partial)
			require.Len(t, built.Bundle.Values, 1)
			if !made {
				require.Empty(t, built.Bundle.Calls)
				require.Empty(t, built.Bundle.InputDigests)
				return
			}
			require.Len(t, built.Bundle.Calls, 1)
			require.Len(t, built.Bundle.Calls[0].Inputs, 1)
			require.True(t, test.freshReceiverHits(t, built.Bundle))
		})
	}
}

// newUnexportedReceiverCallTest is a fill engine's call outer, on receiver,
// that returned an entry it already had, inner, and a Cloud that stored inner
// and kept the call. The fill never exported receiver, as a
// Directory.asWorkspace result is never exported, so the Cloud has no entry of
// its recipe or of its class.
func newUnexportedReceiverCallTest(t *testing.T, receiver, outer *ResultCall) *callRecordTest {
	t.Helper()
	cloudCtx, cloud := storedPartTestCache(t, WithBlobStore())
	ctx, producer, srv := transferTestCache(t)
	test := &callRecordTest{ctx: ctx, producer: producer, frame: outer, cloud: cloud}
	test.inner = persistedListTestResult(t, ctx, producer, srv, "inner", &transferTestValue{Text: "inner"})
	_, err := producer.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: receiver.clone()},
		func(context.Context) (AnyResult, error) {
			return NewResultForCall(&transferTestValue{Text: "receiver"}, receiver)
		})
	require.NoError(t, err)
	got, err := producer.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: outer.clone(), IsPersistable: true},
		func(context.Context) (AnyResult, error) { return test.inner, nil })
	require.NoError(t, err)
	require.Equal(t, test.inner.cacheSharedResult().id, got.cacheSharedResult().id, "outer returned inner's entry")
	numbers := storedPersistenceTestMerge(t, cloudCtx, cloud, exportTestBundle(t, ctx, producer, test.inner))
	require.Len(t, numbers, 1, "the receiver is not exported")
	test.number = numbers[0]
	test.attach(t, cloudCtx, test.span(t, true, 0))
	require.Equal(t, 1, keptCallCount(cloud, test.number), "the Cloud keeps the call")
	return test
}

// freshOuterRuns merges the bundle into a new engine cache, whose client then
// makes receiver and outer, and reports whether outer's function ran.
func freshOuterRuns(t *testing.T, bundle ValueBundle, receiver, outer *ResultCall) bool {
	t.Helper()
	ctx, fresh, srv := transferTestCache(t)
	_, err := fresh.MergeValues(ctx, CloudCacheID, bundle)
	require.NoError(t, err)
	_, err = fresh.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: receiver.clone()},
		func(context.Context) (AnyResult, error) {
			return NewResultForCall(&transferTestValue{Text: "receiver"}, receiver)
		})
	require.NoError(t, err)
	ran := false
	_, err = fresh.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: outer.clone(), IsPersistable: true},
		func(context.Context) (AnyResult, error) {
			ran = true
			return NewResultForCall(&transferTestValue{Text: "ran again"}, outer)
		})
	require.NoError(t, err)
	return ran
}

// A call whose receiver the Cloud stores no record of is sent with the
// digests of the receiver's class, and its recipient is taught it by them
// alone. Check A made outer on a receiver of a call that every engine makes
// (Directory.asWorkspace) and that no engine exports, and outer returned an
// entry that existed. A fresh engine merges A's bundle, makes the same
// receiver and hits outer by its recipe, as an engine restarted on A's state
// does.
func TestAFreshEngineHitsACallOnAReceiverNoEntryPlaces(t *testing.T) {
	t.Parallel()
	receiver := callRecordTestFrame("asWorkspace")
	outer := callRecordTestFrame("outer")
	outer.Receiver = &ResultCallRef{Call: receiver}
	test := newUnexportedReceiverCallTest(t, receiver, outer)
	now := time.Now().Unix()
	built, err := test.cloud.StoredBundle(test.ctx, []uint64{test.number}, now, nil)
	require.NoError(t, err)
	require.Len(t, built.Bundle.Calls, 1, "the call is sent")
	require.Len(t, built.Bundle.Calls[0].Inputs, 1)
	receiverRecipe, err := receiver.deriveRecipeDigest(test.producer)
	require.NoError(t, err)
	require.Contains(t, built.Bundle.InputDigests[built.Bundle.Calls[0].Inputs[0]-1], receiverRecipe.String(), "its receiver is named by its digests")
	require.Empty(t, built.Partial, "a later build would add nothing")
	sizes, err := test.cloud.StoredSizes(test.ctx, []uint64{test.number}, now, nil)
	require.NoError(t, err)
	require.Equal(t, len(built.Bundle.Values), sizes[0].Records, "priced as built")
	require.False(t, freshOuterRuns(t, built.Bundle, receiver, outer), "outer hits on the fresh engine")
}

// The same, for a call keyed to the client that made it, whose receiver is
// keyed to it too (a Git workspace read of a client's workspace), and which
// carries the extra digest that names the files it read. The fresh engine's
// client is another, so the receiver's digest and the call's recipe are not
// A's, and the term over A's receiver never matches. The call hits by its
// extra digest, as the cache's own rule says, and a call of the other client
// with no such digest runs.
func TestAFreshEnginesCallKeyedToItsClientHitsByItsExtraDigest(t *testing.T) {
	t.Parallel()
	manifest := []call.ExtraDigest{{Digest: digest.FromString("files the call read"), Label: call.ExtraDigestLabelManifest}}
	clientFrames := func(client string, extras []call.ExtraDigest) (receiver, outer *ResultCall) {
		receiver = callRecordTestFrame("withWorkdir")
		receiver.ImplicitInputs = []*ResultCallArg{{Name: PerClientInput.Name, Value: &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: client}}}
		outer = callRecordTestFrame("outer")
		outer.Receiver = &ResultCallRef{Call: receiver}
		outer.ImplicitInputs = receiver.ImplicitInputs
		outer.ExtraDigests = extras
		return receiver, outer
	}
	receiverA, outerA := clientFrames("a", manifest)
	test := newUnexportedReceiverCallTest(t, receiverA, outerA)
	built, err := test.cloud.StoredBundle(test.ctx, []uint64{test.number}, time.Now().Unix(), nil)
	require.NoError(t, err)
	require.Len(t, built.Bundle.Calls, 1, "the call is sent")
	require.Len(t, built.Bundle.Calls[0].Inputs, 1)
	require.Empty(t, built.Partial)

	t.Run("another client's call with the extra digest", func(t *testing.T) {
		t.Parallel()
		receiverB, outerB := clientFrames("b", manifest)
		require.False(t, freshOuterRuns(t, built.Bundle, receiverB, outerB))
	})
	t.Run("another client's call with none", func(t *testing.T) {
		t.Parallel()
		receiverB, outerB := clientFrames("b", nil)
		require.True(t, freshOuterRuns(t, built.Bundle, receiverB, outerB))
	})
}

// A call whose receiver's value a prune took, the only entry of its class, is
// still sent with the digests of the receiver's class. Another client's
// receiver of equal content is in that class, so a fresh engine whose client
// makes one hits.
func TestCallRecordWithAPrunedInputIsSent(t *testing.T) {
	t.Parallel()
	test := newReceiverCallTest(t)
	cloud := test.cloud
	// The receiver's value goes, as a prune takes it: the only entry of its
	// class stores no record any more.
	cloud.egraphMu.Lock()
	receiver := cloud.resultsByID[sharedResultID(test.receiverNumber)]
	_, err := cloud.dropValueLocked(test.ctx, receiver)
	cloud.egraphMu.Unlock()
	require.NoError(t, err)
	built, err := cloud.StoredBundle(test.ctx, []uint64{test.number}, time.Now().Unix(), nil)
	require.NoError(t, err)
	require.Len(t, built.Bundle.Calls, 1)
	require.Len(t, built.Bundle.Calls[0].Inputs, 1)
	require.Len(t, built.Bundle.Values, 1, "the receiver isn't carried")
	require.Empty(t, built.Partial)
	require.True(t, test.freshReceiverHits(t, built.Bundle), "another client's receiver of that content hits")
}

// A call whose input the Cloud stores no record of, under its recipe or in
// its class, is sent with the digests of its input's class, which is all a
// local cache knows of a call's input: a fresh engine whose client makes a
// receiver of that content hits outer. Check B made outer on its own receiver,
// which the Cloud knows only as B's engine reported it, in a class no entry
// holds.
func TestACallWhoseInputHasNoStoredEntryIsSent(t *testing.T) {
	t.Parallel()
	test := newReceiverCallTestKeeping(t, false)
	cloudCtx := context.Background()
	other := func(client string) *ResultCall {
		frame := receiverTestFrame(client)
		frame.ExtraDigests = []call.ExtraDigest{{Digest: digest.FromString("other content"), Label: call.ExtraDigestLabelContent}}
		return frame
	}
	otherCall := func(client string) *ResultCall {
		frame := callRecordTestFrame("outer")
		frame.Receiver = &ResultCallRef{Call: other(client)}
		return frame
	}
	inner, err := test.inner.cacheSharedResult().loadResultCall().deriveRecipeDigest(test.producer)
	require.NoError(t, err)
	receiverB, err := other("b").deriveRecipeDigest(test.producer)
	require.NoError(t, err)
	callB := otherCall("b")
	requestB, err := callB.deriveRecipeDigest(test.producer)
	require.NoError(t, err)
	selfB, _, err := callB.selfDigestAndInputRefs(test.producer)
	require.NoError(t, err)
	pb, err := callB.callPB(test.producer)
	require.NoError(t, err)
	encodedB, err := pb.Encode()
	require.NoError(t, err)
	_, err = test.cloud.AttachRemoteHolding(cloudCtx, HolderKey{Cache: "cache-b", Number: 1},
		RemoteHolding{Recipe: receiverB, Field: "receiver", ContentDigest: digest.FromString("other content")})
	require.NoError(t, err)
	_, err = test.cloud.AttachRemoteHolding(cloudCtx, HolderKey{Cache: "cache-b", Number: 2},
		RemoteHolding{Recipe: inner, Request: requestB, Field: "outer", Call: encodedB, Term: &RemoteTerm{Self: selfB}})
	require.NoError(t, err)

	held := &HeldBy{Calls: func(r digest.Digest) bool { return r == requestB }}
	built, err := test.cloud.StoredBundle(test.ctx, []uint64{test.number}, time.Now().Unix(), held)
	require.NoError(t, err)
	require.Len(t, built.Bundle.Calls, 1)
	require.Len(t, built.Bundle.Values, 1, "no row of a receiver")
	require.Empty(t, built.Partial)

	ctx, fresh, srv := transferTestCache(t)
	_, err = fresh.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: other("c"), IsPersistable: true},
		func(context.Context) (AnyResult, error) {
			return NewResultForCall(&transferTestValue{Text: "other receiver"}, other("c"))
		})
	require.NoError(t, err)
	_, err = fresh.MergeValues(ctx, CloudCacheID, built.Bundle)
	require.NoError(t, err)
	_, err = fresh.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: otherCall("c"), IsPersistable: true},
		func(context.Context) (AnyResult, error) {
			t.Fatal("outer ran")
			return nil, nil
		})
	require.NoError(t, err)
}

// Calls on the same input share one list of its digests. An engine refuses a
// bundle that names an input of a call by no list.
func TestCallsOnOneInputShareItsList(t *testing.T) {
	t.Parallel()
	test := newReceiverCallTest(t)
	inner, err := test.inner.cacheSharedResult().loadResultCall().deriveRecipeDigest(test.producer)
	require.NoError(t, err)
	second := callRecordTestFrame("second")
	second.Receiver = &ResultCallRef{Call: receiverTestFrame("a")}
	request, err := second.deriveRecipeDigest(test.producer)
	require.NoError(t, err)
	self, _, err := second.selfDigestAndInputRefs(test.producer)
	require.NoError(t, err)
	pb, err := second.callPB(test.producer)
	require.NoError(t, err)
	encoded, err := pb.Encode()
	require.NoError(t, err)
	_, err = test.cloud.AttachRemoteHolding(test.ctx, HolderKey{Cache: "cache-a", Number: 99},
		RemoteHolding{Recipe: inner, Request: request, Field: "second", Call: encoded, Term: &RemoteTerm{Self: self}})
	require.NoError(t, err)

	built, err := test.cloud.StoredBundle(test.ctx, []uint64{test.number}, time.Now().Unix(), nil)
	require.NoError(t, err)
	require.Len(t, built.Bundle.Calls, 2)
	require.Equal(t, []int{1}, built.Bundle.Calls[0].Inputs)
	require.Equal(t, []int{1}, built.Bundle.Calls[1].Inputs)
	require.True(t, test.freshReceiverHits(t, built.Bundle))

	unnamed := built.Bundle
	unnamed.Calls = slices.Clone(unnamed.Calls)
	unnamed.Calls[1].Inputs = []int{0}
	ctx, fresh, _ := transferTestCache(t)
	_, err = fresh.MergeValues(ctx, CloudCacheID, unnamed)
	require.ErrorContains(t, err, "call 1: input 0's list 0 is no list")
}

// Keeping a call on a stored entry, or giving it a call's expiry, is a change
// a save writes; a second report of the same call is not.
func TestCallRecordReportsWhatASaveWrites(t *testing.T) {
	t.Parallel()
	ctx, cloud := storedPartTestCache(t, WithBlobStore())
	test := newCallRecordTest(t, ctx, cloud)
	key := HolderKey{Cache: "cache-a", Number: uint64(test.inner.cacheSharedResult().id)}
	change, err := cloud.AttachRemoteHolding(ctx, key, test.span(t, true, 0))
	require.NoError(t, err)
	require.True(t, change.Saved, "a new call")
	change, err = cloud.AttachRemoteHolding(ctx, key, test.span(t, true, 0))
	require.NoError(t, err)
	require.False(t, change.Saved, "the same call again")
}

// A call span with an expiry already past reports a call that has expired:
// read again, or read late from a client the Cloud hasn't seen, it neither
// keeps its call nor moves back the expiry of a fresh value a later export
// stored. A completion with an expiry to come still gives the entry its
// expiry.
func TestCallRecordPastExpiriesLeaveAReplacementAlone(t *testing.T) {
	t.Parallel()
	ctx, cloud := storedPartTestCache(t, WithBlobStore())
	test := newCallRecordTest(t, ctx, cloud)
	old := test.span(t, true, time.Now().Add(-time.Hour).Unix())
	test.attach(t, ctx, old)
	entry := storedBundleTestEntry(cloud, test.number)
	// The value expires, and another engine exports a fresh one.
	cloud.egraphMu.Lock()
	entry.expiresAtUnix = time.Now().Add(-time.Minute).Unix()
	cloud.egraphMu.Unlock()
	bctx, b, srv := transferTestCache(t)
	frame := callRecordTestFrame("inner")
	refreshed, err := b.GetOrInitCall(bctx, "test-session", srv,
		&CallRequest{ResultCall: frame, IsPersistable: true, TTL: 3600},
		func(context.Context) (AnyResult, error) {
			return NewResultForCall(&transferTestValue{Text: "refreshed"}, frame)
		})
	require.NoError(t, err)
	_, err = cloud.MergeValues(ctx, "cache-b", exportTestBundle(t, bctx, b, refreshed))
	require.NoError(t, err)
	expiry := func() int64 {
		cloud.egraphMu.RLock()
		defer cloud.egraphMu.RUnlock()
		return entry.expiresAtUnix
	}
	expires := expiry()
	require.Greater(t, expires, time.Now().Unix(), "the fresh value")

	// The reader reads the old span again.
	test.attach(t, ctx, old)
	require.Equal(t, expires, expiry())

	// A client the Cloud hasn't seen reports, late, a call of the old value.
	other := callRecordTestFrame("outer")
	other.ImplicitInputs = []*ResultCallArg{{Name: "cachePerClient", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: "late-client"}}}
	late := test.span(t, true, time.Now().Add(-time.Hour).Unix())
	pb, err := other.callPB(b)
	require.NoError(t, err)
	late.Request = digest.Digest(pb.Digest)
	late.Call, err = pb.Encode()
	require.NoError(t, err)
	test.attach(t, ctx, late)
	cloud.egraphMu.RLock()
	kept := len(entry.keptCallsLocked())
	cloud.egraphMu.RUnlock()
	require.Zero(t, kept, "neither expired call is kept")
	require.Equal(t, expires, expiry(), "its past expiry says nothing of the fresh value")

	// The first client completes the call again, with an earlier expiry.
	renewed := time.Now().Add(time.Minute).Unix()
	test.attach(t, ctx, test.span(t, true, renewed))
	require.Equal(t, renewed, expiry(), "a new completion")
	// And once more, sooner: a call already kept still reports completions.
	sooner := time.Now().Add(30 * time.Second).Unix()
	test.attach(t, ctx, test.span(t, true, sooner))
	require.Equal(t, sooner, expiry(), "a new completion of a kept call")
}

// The first span of a call that has already expired, read late, gives no
// engine the call: a fresh engine runs it.
func TestCallRecordLateFirstCallStaysExpired(t *testing.T) {
	t.Parallel()
	ctx, cloud := storedPartTestCache(t, WithBlobStore())
	test := newCallRecordTest(t, ctx, cloud)
	test.attach(t, ctx, test.span(t, true, time.Now().Add(-time.Second).Unix()))
	built, err := cloud.StoredBundle(ctx, []uint64{test.number}, time.Now().Unix(), nil)
	require.NoError(t, err)
	require.Empty(t, built.Bundle.Calls)
	require.False(t, test.freshHits(t, built.Bundle))
}

// A call that reaches an engine which already has the entry, in full or as a
// held row, gives the entry its expiry there too: once that passes, the call
// runs again, as it would where it was made.
func TestCallRecordExpiresOnAnEntryTheEngineHad(t *testing.T) {
	t.Parallel()
	for name, held := range map[string]bool{"full row": false, "held row": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cloud := storedPartTestCache(t, WithBlobStore())
			test := newCallRecordTest(t, ctx, cloud)
			initial, err := cloud.StoredBundle(ctx, []uint64{test.number}, time.Now().Unix(), nil)
			require.NoError(t, err)
			freshCtx, fresh, srv := transferTestCache(t)
			_, err = fresh.MergeValues(freshCtx, CloudCacheID, initial.Bundle)
			require.NoError(t, err)
			var heldBy *HeldBy
			if held {
				own := test.span(t, false, 0)
				own.Request = own.Recipe
				_, err = cloud.AttachRemoteHolding(ctx, HolderKey{Cache: "fresh", Number: 1}, own)
				require.NoError(t, err)
				heldBy = &HeldBy{Cache: "fresh"}
			}
			expires := time.Now().Add(2 * time.Second).Unix()
			test.attach(t, ctx, test.span(t, true, expires))
			built, err := cloud.StoredBundle(ctx, []uint64{test.number}, time.Now().Unix(), heldBy)
			require.NoError(t, err)
			require.Len(t, built.Bundle.Calls, 1)
			if held {
				require.Len(t, built.Held, 1)
			}
			_, err = fresh.MergeValues(freshCtx, CloudCacheID, built.Bundle)
			require.NoError(t, err)
			before, err := fresh.GetOrInitCall(freshCtx, "test-session", srv,
				&CallRequest{ResultCall: test.frame.clone(), IsPersistable: true},
				func(context.Context) (AnyResult, error) {
					t.Fatal("the call was not taught")
					return nil, nil
				})
			require.NoError(t, err)
			require.True(t, before.HitCache())
			time.Sleep(time.Until(time.Unix(expires+1, 0)))
			ran := false
			_, err = fresh.GetOrInitCall(freshCtx, "test-session", srv,
				&CallRequest{ResultCall: test.frame.clone(), IsPersistable: true},
				func(context.Context) (AnyResult, error) {
					ran = true
					return NewResultForCall(&transferTestValue{Text: "ran again"}, test.frame)
				})
			require.NoError(t, err)
			require.True(t, ran, "the call runs again once its expiry passes")
		})
	}
}

// A bundle can carry, below a live root, a row whose Cloud value has expired,
// with its calls. An engine that has its own unexpired value of that recipe
// keeps it, with its own expiry, and isn't taught the calls, which have
// expired: it runs the call again, as a local engine does after its TTL.
func TestCallRecordOnAnExpiredRowLeavesTheEnginesValueAlone(t *testing.T) {
	t.Parallel()
	cloudCtx, cloud := storedPartTestCache(t, WithBlobStore())
	ctx, producer, srv := transferTestCache(t)
	frame := callRecordTestFrame("outer")
	inner := persistedListTestResult(t, ctx, producer, srv, "inner", &transferTestValue{Text: "inner"})
	_, err := producer.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: frame, IsPersistable: true},
		func(context.Context) (AnyResult, error) { return inner, nil })
	require.NoError(t, err)
	parent := persistedListTestResult(t, ctx, producer, srv, "parent", &transferTestValue{Text: "parent"})
	transferTestDependency(producer, ctx, parent, inner)
	numbers := storedPersistenceTestMerge(t, cloudCtx, cloud, exportTestBundle(t, ctx, producer, parent))
	require.Len(t, numbers, 1)
	test := &callRecordTest{ctx: ctx, producer: producer, frame: frame, inner: inner, cloud: cloud}
	test.attach(t, cloudCtx, test.span(t, true, 0))
	// The Cloud's inner expires; its live parent still carries it.
	var innerNumber uint64
	cloud.egraphMu.Lock()
	for id, res := range cloud.resultsByID {
		if call, _ := res.entryFrameLocked().decode(); call != nil && call.Field == "inner" {
			res.expiresAtUnix = time.Now().Add(-time.Minute).Unix()
			innerNumber = uint64(id)
		}
	}
	cloud.egraphMu.Unlock()
	require.NotZero(t, innerNumber)
	built, err := cloud.StoredBundle(cloudCtx, numbers, time.Now().Unix(), nil)
	require.NoError(t, err)
	require.Len(t, built.Bundle.Calls, 1)

	// A fresh engine made its own inner minutes ago.
	freshCtx, fresh, freshSrv := transferTestCache(t)
	own := persistedListTestResult(t, freshCtx, fresh, freshSrv, "inner", &transferTestValue{Text: "inner"})
	fresh.egraphMu.RLock()
	before := own.cacheSharedResult().expiresAtUnix
	fresh.egraphMu.RUnlock()
	_, err = fresh.MergeValues(freshCtx, CloudCacheID, built.Bundle)
	require.NoError(t, err)
	fresh.egraphMu.RLock()
	after := own.cacheSharedResult().expiresAtUnix
	fresh.egraphMu.RUnlock()
	require.Equal(t, before, after, "the engine's own value keeps its expiry")
	ran := false
	_, err = fresh.GetOrInitCall(freshCtx, "test-session", freshSrv, &CallRequest{ResultCall: frame.clone(), IsPersistable: true},
		func(context.Context) (AnyResult, error) {
			ran = true
			return own, nil
		})
	require.NoError(t, err)
	require.True(t, ran, "the expired call isn't taught")
	ownHit, err := fresh.GetOrInitCall(freshCtx, "test-session", freshSrv, &CallRequest{ResultCall: callRecordTestFrame("inner"), IsPersistable: true},
		func(context.Context) (AnyResult, error) {
			t.Fatal("the engine's own value expired")
			return nil, nil
		})
	require.NoError(t, err)
	require.True(t, ownHit.HitCache())
}

// An engine imported a value before a call gave it a TTL; once the TTL has
// passed, a bundle that carries the value below a live root, with the call,
// doesn't teach the engine the call over the value it kept: it runs the call.
func TestCallRecordExpiredCallIsNotTaughtOnAValueTheEngineKept(t *testing.T) {
	t.Parallel()
	ctx, cloud := storedPartTestCache(t, WithBlobStore())
	pctx, producer, producerSrv := transferTestCache(t)
	frame := callRecordTestFrame("outer")
	inner := persistedListTestResult(t, pctx, producer, producerSrv, "inner", &transferTestValue{Text: "inner"})
	_, err := producer.GetOrInitCall(pctx, "test-session", producerSrv,
		&CallRequest{ResultCall: frame, IsPersistable: true},
		func(context.Context) (AnyResult, error) { return inner, nil })
	require.NoError(t, err)
	stored := storedPersistenceTestMerge(t, ctx, cloud, exportTestBundle(t, pctx, producer, inner))
	require.Len(t, stored, 1)
	test := &callRecordTest{ctx: pctx, producer: producer, frame: frame, inner: inner, cloud: cloud, number: stored[0]}
	initial, err := cloud.StoredBundle(ctx, []uint64{test.number}, time.Now().Unix(), nil)
	require.NoError(t, err)
	fctx, fresh, srv := transferTestCache(t)
	_, err = fresh.MergeValues(fctx, CloudCacheID, initial.Bundle)
	require.NoError(t, err)
	// A live parent keeps the inner row in its closure after the outer TTL.
	parent := persistedListTestResult(t, test.ctx, test.producer, producerSrv, "parent", &transferTestValue{Text: "parent"})
	transferTestDependency(test.producer, test.ctx, parent, test.inner)
	numbers := storedPersistenceTestMerge(t, ctx, cloud, exportTestBundle(t, test.ctx, test.producer, parent))
	require.Len(t, numbers, 1)
	expires := time.Now().Add(2 * time.Second).Unix()
	test.attach(t, ctx, test.span(t, true, expires))
	time.Sleep(time.Until(time.Unix(expires+1, 0)))
	built, err := cloud.StoredBundle(ctx, numbers, time.Now().Unix(), nil)
	require.NoError(t, err)
	require.Len(t, built.Bundle.Calls, 1)
	_, err = fresh.MergeValues(fctx, CloudCacheID, built.Bundle)
	require.NoError(t, err)
	ran := false
	_, err = fresh.GetOrInitCall(fctx, "test-session", srv,
		&CallRequest{ResultCall: test.frame.clone(), IsPersistable: true},
		func(context.Context) (AnyResult, error) {
			ran = true
			return NewResultForCall(&transferTestValue{Text: "reran"}, test.frame)
		})
	require.NoError(t, err)
	require.True(t, ran, "a call whose TTL passed must not be taught onto the original never-expiring copy")
}

// An entry keeps no more calls than its limit, and drops the one reported
// longest ago. Every report of a call that returned the entry counts: a span
// that carries the call, a span that carries none (a hit), and a hit of the
// same term under a recipe of its own.
func TestAnEntryDropsTheCallReportedLongestAgo(t *testing.T) {
	t.Parallel()
	for name, refresh := range map[string]func(t *testing.T, a *callRecordTest) RemoteHolding{
		"not reported again": nil,
		"a span with the call": func(t *testing.T, a *callRecordTest) RemoteHolding {
			return a.span(t, true, 0)
		},
		"a span without the call": func(t *testing.T, a *callRecordTest) RemoteHolding {
			return a.span(t, false, 0)
		},
		"a span of the term under another recipe": func(t *testing.T, a *callRecordTest) RemoteHolding {
			desc := a.span(t, false, 0)
			desc.Request = digest.FromString("another recipe")
			return desc
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cloud := storedPartTestCache(t, WithBlobStore())
			now := time.Now()
			cloud.clock = func() time.Time { return now }
			a := newCallRecordTestOf(t, ctx, cloud, callRecordTestFrame("outer-a"))
			b := newCallRecordTestOf(t, ctx, cloud, callRecordTestFrame("outer-b"))
			require.Equal(t, a.number, b.number, "both calls return the one Cloud entry")
			a.attach(t, ctx, a.span(t, true, 0))
			now = now.Add(time.Second)
			_, err := cloud.AttachRemoteHolding(ctx, HolderKey{Cache: "cache-b", Number: uint64(b.inner.cacheSharedResult().id)}, b.span(t, true, 0))
			require.NoError(t, err)
			requestA, err := a.frame.deriveRecipeDigest(a.producer)
			require.NoError(t, err)
			requestB, err := b.frame.deriveRecipeDigest(b.producer)
			require.NoError(t, err)

			entry := storedBundleTestEntry(cloud, a.number)
			filler := func(i int) callIdentity {
				return callIdentity{field: "f", recipe: digest.FromString(fmt.Sprint("filler ", i)), self: digest.FromString(fmt.Sprint("self ", i))}
			}
			// Fill the entry to its limit directly: keeping thousands of calls
			// one by one would check the grouping of them all after each
			// (verifyKeptCallTerms).
			cloud.egraphMu.Lock()
			calls := entry.callsStateLocked()
			for i := range maxKeptCallsPerEntry - 2 {
				now = now.Add(time.Second)
				calls.byRequest[filler(i).recipe] = &keptCall{id: filler(i), reported: now.UnixNano()}
			}
			calls.termIndex = nil
			cloud.egraphMu.Unlock()
			require.Len(t, keptCallRequests(cloud, a.number), maxKeptCallsPerEntry)

			if refresh != nil {
				now = now.Add(time.Second)
				a.attach(t, ctx, refresh(t, a))
			}
			one := filler(maxKeptCallsPerEntry)
			cloud.egraphMu.Lock()
			now = now.Add(time.Second)
			cloud.keepCallLocked(entry, RemoteHolding{Recipe: digest.FromString("entry"), Request: one.recipe}, &keptCall{id: one}, nil)
			cloud.egraphMu.Unlock()
			kept := keptCallRequests(cloud, a.number)
			require.Len(t, kept, maxKeptCallsPerEntry)
			dropped, stays := requestA, requestB
			if refresh != nil {
				dropped, stays = requestB, requestA
			}
			require.NotContains(t, kept, dropped)
			require.Contains(t, kept, stays)
		})
	}
}

// A prepared merge keeps no list of its input's: a caller that writes into the
// input once the merge is prepared changes no class the commit joins.
func TestAPreparedMergeKeepsNoListOfItsInput(t *testing.T) {
	t.Parallel()
	h := newReadTransferTest(t)
	bundle := exportTestBundle(t, h.ctx, h.a, h.value)
	name := digest.FromString
	bundle.Calls = []TransferredCall{{
		Value:  bundle.Values[0].Ordinal,
		Self:   name("self"),
		Recipe: name("recipe"),
		Inputs: []int{1},
		Extras: []call.ExtraDigest{{Digest: name("extra"), Label: call.ExtraDigestLabelContent}},
	}}
	bundle.InputDigests = [][]string{{name("input").String()}}
	bundle.Values[0].ReturnedReads = []TransferredRead{storedReadsTestRead(t, "returned", 0)}
	bundle.Values[0].Reads = []TransferredRead{storedReadsTestRead(t, "made", 0)}

	ctx, b, _ := transferTestCache(t)
	prepared, err := b.PrepareValueMerge(ctx, cloudCacheID, bundle)
	require.NoError(t, err)
	bundle.Calls[0].Extras[0].Digest = name("reused extra")
	bundle.InputDigests[0][0] = name("reused input").String()
	bundle.Values[0].ReturnedReads[0].Answers[0][0] = name("reused returned").String()
	bundle.Values[0].Reads[0].Answers[0][0] = name("reused made").String()
	_, err = b.CommitValueMerge(ctx, prepared)
	require.NoError(t, err)

	b.egraphMu.RLock()
	defer b.egraphMu.RUnlock()
	for _, dig := range []string{name("extra").String(), name("input").String(), readTransferAnswer("returned"), readTransferAnswer("made")} {
		require.NotZero(t, b.egraphDigestToClass[dig], dig)
	}
	for _, reused := range []string{"reused extra", "reused input", "reused returned", "reused made"} {
		require.Zero(t, b.egraphDigestToClass[name(reused).String()], reused)
	}
}

// A built bundle owns its calls' extra digests: writing into one leaves what
// the Cloud keeps and sends.
func TestABundlesExtraDigestsAreItsOwn(t *testing.T) {
	t.Parallel()
	ctx, cloud := storedPartTestCache(t, WithBlobStore())
	frame := callRecordTestFrame("outer")
	content := digest.FromString("content")
	frame.ExtraDigests = []call.ExtraDigest{{Digest: content, Label: call.ExtraDigestLabelContent}}
	test := newCallRecordTestOf(t, ctx, cloud, frame)
	test.attach(t, ctx, test.span(t, true, 0))
	extras := func() []call.ExtraDigest {
		built, err := cloud.StoredBundle(ctx, []uint64{test.number}, time.Now().Unix(), nil)
		require.NoError(t, err)
		require.Len(t, built.Bundle.Calls, 1)
		return built.Bundle.Calls[0].Extras
	}
	first := extras()
	require.Len(t, first, 1)
	first[0].Digest = digest.FromString("written into")
	require.Equal(t, content, extras()[0].Digest)
}
