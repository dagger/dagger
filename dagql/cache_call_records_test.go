package dagql

import (
	"context"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql/call"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// callRecordTest is an engine cache whose call "outer" returned an entry it already had,
// "inner", and a store that has inner from its export.
type callRecordTest struct {
	ctx      context.Context
	producer *Cache
	frame    *ResultCall
	inner    AnyResult
	store    *testStore
	// number is the store's number for inner.
	number uint64
}

// callRecordTestFrame is a call of field returning a transferred test value,
// which has a part that a store can have the layers of.
func callRecordTestFrame(field string) *ResultCall {
	return &ResultCall{Kind: ResultCallKindField, Field: field, Type: NewResultCallType((&transferTestValue{}).Type())}
}

func newCallRecordTest(t *testing.T) *callRecordTest {
	t.Helper()
	return newCallRecordTestOf(t, callRecordTestFrame("outer"))
}

// newCallRecordTestOf is newCallRecordTest with the call frame.
func newCallRecordTestOf(t *testing.T, frame *ResultCall) *callRecordTest {
	t.Helper()
	ctx, producer, srv := transferTestCache(t)
	test := &callRecordTest{ctx: ctx, producer: producer, frame: frame, store: newTestStore(t)}
	test.inner = persistedListTestResult(t, ctx, producer, srv, "inner", &transferTestValue{Text: "inner"})
	got, err := producer.GetOrInitCall(ctx, "test-session", srv,
		&CallRequest{ResultCall: test.frame, IsPersistable: true},
		func(context.Context) (AnyResult, error) { return test.inner, nil })
	require.NoError(t, err)
	require.Equal(t, test.inner.cacheSharedResult().id, got.cacheSharedResult().id, "outer returned inner's entry")
	numbers := test.store.merge(exportTestBundle(t, ctx, producer, test.inner))
	require.Len(t, numbers, 1)
	test.number = numbers[0]
	return test
}

// span is the row that the engine's span of the outer call is: the call's request, its
// term and its encoding, on inner's entry, with expiry.
func (test *callRecordTest) span(t *testing.T, withCall bool, expiresAtUnix int64) Observation {
	t.Helper()
	recipe, err := test.inner.cacheSharedResult().loadResultCall().deriveRecipeDigest(test.producer)
	require.NoError(t, err)
	request, err := test.frame.deriveRecipeDigest(test.producer)
	require.NoError(t, err)
	self, _, err := test.frame.selfDigestAndInputRefs(test.producer)
	require.NoError(t, err)
	desc := Observation{Recipe: recipe, Request: request, Field: "outer", Term: &RemoteTerm{Self: self}, ExpiresAtUnix: expiresAtUnix}
	if withCall {
		pb, err := test.frame.callPB(test.producer)
		require.NoError(t, err)
		desc.Call, err = pb.Encode()
		require.NoError(t, err)
	}
	return desc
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

// A call that returned an existing entry hits on a fresh engine that is sent the call
// its span reported with the entry; without the call, the entry arrives and the call
// misses.
func TestCallRecordHitsOnAFreshEngine(t *testing.T) {
	t.Parallel()
	for name, withCall := range map[string]bool{"with the call": true, "without it": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			test := newCallRecordTest(t)
			test.store.observe(test.span(t, withCall, 0))
			bundle := test.store.bundle(test.number)
			if withCall {
				require.Len(t, bundle.Calls, 1)
			} else {
				require.Empty(t, bundle.Calls)
			}
			require.Equal(t, withCall, test.freshHits(t, bundle))
		})
	}
}

// perClientTestFrame is the call "outer" as client makes it: keyed to the
// client, as a call with cachePerClient is, and with no extra digest.
func perClientTestFrame(client string) *ResultCall {
	frame := callRecordTestFrame("outer")
	frame.ImplicitInputs = []*ResultCallArg{{Name: PerClientInput.Name, Value: &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: client}}}
	return frame
}

// A call keyed to the client that made it names its client in its recipe and in its
// term, so no other client can match it: a store has nothing of it to keep, nor of what
// it read.
func TestCallRecordKeyedToItsClientIsNotRead(t *testing.T) {
	t.Parallel()
	test := newCallRecordTestOf(t, perClientTestFrame("a"))
	row := test.span(t, true, 0)
	row.Reads, _ = callReadsTestRecord(t, "answer")
	sent, read := ReadSentCall(row)
	require.Nil(t, sent)
	require.Nil(t, read)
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
	test := newCallRecordTestOf(t, frame)
	test.store.observe(test.span(t, true, 0))
	bundle := test.store.bundle(test.number)
	require.Len(t, bundle.Calls, 1)
	require.Equal(t, []int{1}, bundle.Calls[0].Inputs)
	require.Equal(t, [][]string{{digest.FromString("exec metadata").String()}}, bundle.InputDigests)
	require.True(t, test.freshHits(t, bundle))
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

// receiverCallTest is an engine's call outer on its own receiver A, returning inner, and
// a store that has inner and A, and the call.
type receiverCallTest struct {
	*callRecordTest
	// receiverNumber is the store's number for A.
	receiverNumber uint64
}

func newReceiverCallTest(t *testing.T) *receiverCallTest {
	t.Helper()
	ctx, producer, srv := transferTestCache(t)
	test := &receiverCallTest{callRecordTest: &callRecordTest{ctx: ctx, producer: producer, frame: receiverTestCall("a"), store: newTestStore(t)}}
	test.inner = persistedListTestResult(t, ctx, producer, srv, "inner", &transferTestValue{Text: "inner"})
	receiver, err := producer.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: receiverTestFrame("a"), IsPersistable: true},
		func(context.Context) (AnyResult, error) {
			return NewResultForCall(&transferTestValue{Text: "receiver"}, receiverTestFrame("a"))
		})
	require.NoError(t, err)
	_, err = producer.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: test.frame, IsPersistable: true},
		func(context.Context) (AnyResult, error) { return test.inner, nil })
	require.NoError(t, err)
	numbers := test.store.merge(exportTestBundle(t, ctx, producer, test.inner, receiver))
	require.Len(t, numbers, 2)
	test.number, test.receiverNumber = numbers[0], numbers[1]
	test.store.observe(test.span(t, true, 0))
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
			bundle := test.store.bundle(roots(test)...)
			require.Len(t, bundle.Calls, 1)
			require.Len(t, bundle.Values, len(roots(test)))
			require.True(t, test.freshReceiverHits(t, bundle))
		})
	}
}

// newUnexportedReceiverCallTest is a fill engine's call outer, on receiver, that returned
// an entry it already had, inner, and a store that has inner and the call. The fill never
// exported receiver, as a Directory.asWorkspace result is never exported, so the store
// has no entry of its recipe or of its class.
func newUnexportedReceiverCallTest(t *testing.T, receiver, outer *ResultCall) *callRecordTest {
	t.Helper()
	ctx, producer, srv := transferTestCache(t)
	test := &callRecordTest{ctx: ctx, producer: producer, frame: outer, store: newTestStore(t)}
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
	numbers := test.store.merge(exportTestBundle(t, ctx, producer, test.inner))
	require.Len(t, numbers, 1, "the receiver is not exported")
	test.number = numbers[0]
	test.store.observe(test.span(t, true, 0))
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

// A call whose receiver the store has no record of is sent with the digests that its
// receiver is known by, and its recipient is taught it by them alone. Check A made outer
// on a receiver of a call that every engine makes (Directory.asWorkspace) and that no
// engine exports, and outer returned an entry that existed. A fresh engine merges A's
// bundle, makes the same receiver and hits outer by its recipe, as an engine restarted on
// A's state does.
func TestAFreshEngineHitsACallOnAReceiverNoEntryPlaces(t *testing.T) {
	t.Parallel()
	receiver := callRecordTestFrame("asWorkspace")
	outer := callRecordTestFrame("outer")
	outer.Receiver = &ResultCallRef{Call: receiver}
	test := newUnexportedReceiverCallTest(t, receiver, outer)
	bundle := test.store.bundle(test.number)
	require.Len(t, bundle.Calls, 1, "the call is sent")
	require.Len(t, bundle.Calls[0].Inputs, 1)
	receiverRecipe, err := receiver.deriveRecipeDigest(test.producer)
	require.NoError(t, err)
	require.Contains(t, bundle.InputDigests[bundle.Calls[0].Inputs[0]-1], receiverRecipe.String(), "its receiver is named by its digests")
	require.False(t, freshOuterRuns(t, bundle, receiver, outer), "outer hits on the fresh engine")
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
	bundle := test.store.bundle(test.number)
	require.Len(t, bundle.Calls, 1, "the call is sent")
	require.Len(t, bundle.Calls[0].Inputs, 1)

	t.Run("another client's call with the extra digest", func(t *testing.T) {
		t.Parallel()
		receiverB, outerB := clientFrames("b", manifest)
		require.False(t, freshOuterRuns(t, bundle, receiverB, outerB))
	})
	t.Run("another client's call with none", func(t *testing.T) {
		t.Parallel()
		receiverB, outerB := clientFrames("b", nil)
		require.True(t, freshOuterRuns(t, bundle, receiverB, outerB))
	})
}

// Calls on the same input may share one list of its digests. An engine refuses a bundle
// that names an input of a call by no list.
func TestCallsOnOneInputShareItsList(t *testing.T) {
	t.Parallel()
	test := newReceiverCallTest(t)
	second := callRecordTestFrame("second")
	second.Receiver = &ResultCallRef{Call: receiverTestFrame("a")}
	test.store.observe((&callRecordTest{producer: test.producer, frame: second, inner: test.inner}).span(t, true, 0))

	bundle := test.store.bundle(test.number)
	require.Len(t, bundle.Calls, 2)
	require.Equal(t, []int{1}, bundle.Calls[0].Inputs)
	require.Equal(t, []int{1}, bundle.Calls[1].Inputs)
	require.True(t, test.freshReceiverHits(t, bundle))

	bundle.Calls[1].Inputs = []int{0}
	ctx, fresh, _ := transferTestCache(t)
	_, err := fresh.MergeValues(ctx, CloudCacheID, bundle)
	require.ErrorContains(t, err, "call 1: input 0's list 0 is no list")
}

// A call that reaches an engine which already has the entry, in full or as a
// held row, gives the entry its expiry there too: once that passes, the call
// runs again, as it would where it was made.
func TestCallRecordExpiresOnAnEntryTheEngineHad(t *testing.T) {
	t.Parallel()
	for name, held := range map[string]bool{"full row": false, "held row": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			test := newCallRecordTest(t)
			freshCtx, fresh, srv := transferTestCache(t)
			_, err := fresh.MergeValues(freshCtx, CloudCacheID, test.store.bundle(test.number))
			require.NoError(t, err)
			expires := time.Now().Add(2 * time.Second).Unix()
			test.store.observe(test.span(t, true, expires))
			bundle := test.store.bundle(test.number)
			if held {
				bundle = test.store.bundleFor([]uint64{test.number}, test.number)
			}
			require.Len(t, bundle.Calls, 1)
			require.Equal(t, held, bundle.Values[0].Held != "")
			_, err = fresh.MergeValues(freshCtx, CloudCacheID, bundle)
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

// A bundle can carry, below a live root, a row whose value at the store has expired,
// with its calls. An engine that has its own unexpired value of that recipe
// keeps it, with its own expiry, and isn't taught the calls, which have
// expired: it runs the call again, as a local engine does after its TTL.
func TestCallRecordOnAnExpiredRowLeavesTheEnginesValueAlone(t *testing.T) {
	t.Parallel()
	ctx, producer, srv := transferTestCache(t)
	frame := callRecordTestFrame("outer")
	inner := persistedListTestResult(t, ctx, producer, srv, "inner", &transferTestValue{Text: "inner"})
	_, err := producer.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: frame, IsPersistable: true},
		func(context.Context) (AnyResult, error) { return inner, nil })
	require.NoError(t, err)
	parent := persistedListTestResult(t, ctx, producer, srv, "parent", &transferTestValue{Text: "parent"})
	transferTestDependency(producer, ctx, parent, inner)
	store := newTestStore(t)
	numbers := store.merge(exportTestBundle(t, ctx, producer, parent))
	require.Len(t, numbers, 1)
	test := &callRecordTest{ctx: ctx, producer: producer, frame: frame, inner: inner}
	// The store's inner has expired; its live parent still carries it.
	stored := store.observe(test.span(t, true, 0))
	stored.expiresAtUnix = time.Now().Add(-time.Minute).Unix()
	bundle := store.bundle(numbers...)
	require.Len(t, bundle.Calls, 1)

	// A fresh engine made its own inner minutes ago.
	freshCtx, fresh, freshSrv := transferTestCache(t)
	own := persistedListTestResult(t, freshCtx, fresh, freshSrv, "inner", &transferTestValue{Text: "inner"})
	fresh.egraphMu.RLock()
	before := own.cacheSharedResult().expiresAtUnix
	fresh.egraphMu.RUnlock()
	_, err = fresh.MergeValues(freshCtx, CloudCacheID, bundle)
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
	pctx, producer, producerSrv := transferTestCache(t)
	frame := callRecordTestFrame("outer")
	inner := persistedListTestResult(t, pctx, producer, producerSrv, "inner", &transferTestValue{Text: "inner"})
	_, err := producer.GetOrInitCall(pctx, "test-session", producerSrv,
		&CallRequest{ResultCall: frame, IsPersistable: true},
		func(context.Context) (AnyResult, error) { return inner, nil })
	require.NoError(t, err)
	store := newTestStore(t)
	stored := store.merge(exportTestBundle(t, pctx, producer, inner))
	require.Len(t, stored, 1)
	fctx, fresh, srv := transferTestCache(t)
	_, err = fresh.MergeValues(fctx, CloudCacheID, store.bundle(stored...))
	require.NoError(t, err)
	// A live parent keeps the inner row in its closure after the outer TTL.
	parent := persistedListTestResult(t, pctx, producer, producerSrv, "parent", &transferTestValue{Text: "parent"})
	transferTestDependency(producer, pctx, parent, inner)
	numbers := store.merge(exportTestBundle(t, pctx, producer, parent))
	require.Len(t, numbers, 1)
	expires := time.Now().Add(-time.Second).Unix()
	store.observe((&callRecordTest{producer: producer, frame: frame, inner: inner}).span(t, true, expires))
	bundle := store.bundle(numbers...)
	require.Len(t, bundle.Calls, 1)
	_, err = fresh.MergeValues(fctx, CloudCacheID, bundle)
	require.NoError(t, err)
	ran := false
	_, err = fresh.GetOrInitCall(fctx, "test-session", srv,
		&CallRequest{ResultCall: frame.clone(), IsPersistable: true},
		func(context.Context) (AnyResult, error) {
			ran = true
			return NewResultForCall(&transferTestValue{Text: "reran"}, frame)
		})
	require.NoError(t, err)
	require.True(t, ran, "a call whose TTL passed must not be taught onto the original never-expiring copy")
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
	bundle.Values[0].ReturnedReads = []TransferredRead{sentReadTest(t, "returned")}
	bundle.Values[0].Reads = []TransferredRead{sentReadTest(t, "made")}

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
		require.NotZero(t, b.classOfDigestLocked(dig), dig)
	}
	for _, reused := range []string{"reused extra", "reused input", "reused returned", "reused made"} {
		require.Zero(t, b.classOfDigestLocked(name(reused).String()), reused)
	}
}
