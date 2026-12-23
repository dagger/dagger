package dagql

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// sentCallsTestReceiver has the Cloud store the receiver that another engine
// made for client, of the class of cache-a's, and returns its number. With
// held, the Cloud also learns that cache-a holds it.
func sentCallsTestReceiver(t *testing.T, cloudCtx context.Context, test *receiverCallTest, client string, held bool) uint64 {
	t.Helper()
	ctx, other, srv := transferTestCache(t)
	frame := receiverTestFrame(client)
	made, _ := inputTestRun(t, ctx, other, srv, frame, "receiver "+client)
	reply, err := test.cloud.MergeValues(cloudCtx, "cache-b", exportTestBundle(t, ctx, other, made))
	require.NoError(t, err)
	require.Len(t, reply.Imported(), 1)
	if held {
		recipe, err := frame.deriveRecipeDigest(other)
		require.NoError(t, err)
		// cache-a's number for it is none of those it made.
		_, err = test.cloud.AttachRemoteHolding(cloudCtx, HolderKey{Cache: "cache-a", Number: 1000 + uint64(client[0])},
			RemoteHolding{Recipe: recipe, Request: recipe, Field: frame.Field, ContentDigest: digest.FromString("receiver content")})
		require.NoError(t, err)
	}
	return reply.Imported()[0].ResultID
}

// A held row carries no call, list or returned read once the recipient was sent
// them and until it has something new to learn from them. Another engine's
// result of an input's class is nothing new. A price counts none of them once
// they were sent under a holding the recipient still has.
func TestAHeldRowLeavesOutTheCallsTheRecipientWasSent(t *testing.T) {
	t.Parallel()
	type change func(t *testing.T, cloudCtx context.Context, test *receiverCallTest, sent *SentCalls)
	for name, tc := range map[string]struct {
		change change
		again  bool
		// unrecorded is set where the calls go with no hash of them kept.
		unrecorded bool
		// priced is set where the price counts them: the record of what was
		// sent no longer stands.
		priced bool
	}{
		"nothing changed": {},
		"a result of the input's class the recipient doesn't hold": {
			change: func(t *testing.T, cloudCtx context.Context, test *receiverCallTest, _ *SentCalls) {
				sentCallsTestReceiver(t, cloudCtx, test, "b", false)
			},
		},
		"a result of the input's class the recipient holds": {
			again: true,
			change: func(t *testing.T, cloudCtx context.Context, test *receiverCallTest, _ *SentCalls) {
				sentCallsTestReceiver(t, cloudCtx, test, "b", true)
			},
		},
		"the input's class has another content digest": {
			again: true,
			change: func(t *testing.T, cloudCtx context.Context, test *receiverCallTest, _ *SentCalls) {
				entry := storedBundleTestEntry(test.cloud, test.receiverNumber)
				require.NoError(t, test.cloud.TeachContentDigest(cloudCtx, Result[Typed]{shared: entry}, digest.FromString("learned")))
			},
		},
		"another call kept": {
			again: true,
			change: func(t *testing.T, cloudCtx context.Context, test *receiverCallTest, _ *SentCalls) {
				other := *test.callRecordTest
				other.frame = callRecordTestFrame("other")
				other.attach(t, cloudCtx, other.span(t, true, 0))
			},
		},
		"a record kept": {
			again: true,
			change: func(t *testing.T, cloudCtx context.Context, test *receiverCallTest, _ *SentCalls) {
				desc := test.span(t, false, 0)
				desc.Reads, _ = callReadsTestRecord(t, "answer")
				test.attach(t, cloudCtx, desc)
			},
		},
		"the recipient's holding is another": {
			again:  true,
			priced: true,
			change: func(_ *testing.T, _ context.Context, _ *receiverCallTest, sent *SentCalls) {
				sent.Holder++
			},
		},
		"the holding they were sent under has expired": {
			again:  true,
			priced: true,
			change: func(t *testing.T, cloudCtx context.Context, test *receiverCallTest, _ *SentCalls) {
				expired := test.span(t, false, time.Now().Add(-time.Hour).Unix())
				test.attach(t, cloudCtx, expired)
				// cache-a computed the entry again, under another number.
				expired.ExpiresAtUnix = 0
				_, err := test.cloud.AttachRemoteHolding(cloudCtx, HolderKey{Cache: "cache-a", Number: 1001}, expired)
				require.NoError(t, err)
			},
		},
		"an entry that expires": {
			again:      true,
			unrecorded: true,
			priced:     true,
			change: func(t *testing.T, cloudCtx context.Context, test *receiverCallTest, _ *SentCalls) {
				test.attach(t, cloudCtx, test.span(t, true, time.Now().Add(time.Hour).Unix()))
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			test := newReceiverCallTest(t)
			cloudCtx := test.ctx
			cloud := test.cloud
			roots := []uint64{test.number}
			var sent *SentCalls
			held := &HeldBy{Cache: "cache-a", CallsSent: func(number uint64) (SentCalls, bool) {
				if sent == nil || number != test.number {
					return SentCalls{}, false
				}
				return *sent, true
			}}
			first, err := cloud.StoredBundle(cloudCtx, roots, time.Now().Unix(), held)
			require.NoError(t, err)
			require.Equal(t, roots, first.Held)
			require.Len(t, first.Bundle.Calls, 1, "never sent")
			require.Contains(t, first.CallHashes, test.number)
			sent = &SentCalls{Hash: first.CallHashes[test.number], Holder: uint64(test.inner.cacheSharedResult().id)}
			if tc.change != nil {
				tc.change(t, cloudCtx, test, sent)
			}

			built, err := cloud.StoredBundle(cloudCtx, roots, time.Now().Unix(), held)
			require.NoError(t, err)
			require.Equal(t, roots, built.Held)
			sizes, err := cloud.StoredSizes(cloudCtx, roots, time.Now().Unix(), held)
			require.NoError(t, err)
			alone, err := cloud.StoredSizesAlone(cloudCtx, roots, time.Now().Unix(), held)
			require.NoError(t, err)
			require.Equal(t, sizes, alone)
			require.Equal(t, tc.priced, sizes[0].CallBytes != 0, "priced")
			calls, err := cloud.StoredCalls(cloudCtx, roots, time.Now().Unix(), held)
			require.NoError(t, err)
			if tc.again {
				_, recorded := built.CallHashes[test.number]
				require.Equal(t, !tc.unrecorded, recorded)
				require.NotEmpty(t, built.Bundle.Calls)
				require.Equal(t, roots, calls.Sent)
				return
			}
			require.Empty(t, built.Bundle.Calls)
			require.Empty(t, built.Bundle.InputDigests)
			require.Empty(t, built.Bundle.Values[0].ReturnedReads)
			require.NotContains(t, built.CallHashes, test.number)
			require.Empty(t, calls.Sent)
		})
	}
}

// A list takes only maxClassDigests of a class's digests, so of a class with
// more recipes than that, a held row's calls go again once others go first.
func TestAHeldRowSendsItsCallsAgainWhenAListTakesOtherRecipes(t *testing.T) {
	t.Parallel()
	test := newReceiverCallTest(t)
	cloudCtx, cloud := test.ctx, test.cloud
	now := time.Now().Unix()
	// cache-a holds more receivers of its own one's class than a list takes.
	var receivers []uint64
	for i := range maxClassDigests {
		receivers = append(receivers, sentCallsTestReceiver(t, cloudCtx, test, string(rune('b'+i)), true))
	}
	oldest, err := receiverTestFrame("b").deriveRecipeDigest(test.producer)
	require.NoError(t, err)
	listed := func(bundle ValueBundle) bool {
		return slices.ContainsFunc(bundle.InputDigests, func(list []string) bool { return slices.Contains(list, oldest.String()) })
	}
	var sent *SentCalls
	held := &HeldBy{Cache: "cache-a", CallsSent: func(number uint64) (SentCalls, bool) {
		if sent == nil || number != test.number {
			return SentCalls{}, false
		}
		return *sent, true
	}}
	first, err := cloud.StoredBundle(cloudCtx, []uint64{test.number}, now, held)
	require.NoError(t, err)
	require.Len(t, first.Bundle.Calls, 1)
	require.False(t, listed(first.Bundle), "the list has no room for the oldest")
	sent = &SentCalls{Hash: first.CallHashes[test.number], Holder: uint64(test.inner.cacheSharedResult().id)}

	// cache-a drops all but the oldest, and a bundle carries it the others.
	held.Not = map[uint64]bool{}
	for _, number := range receivers[1:] {
		held.Not[number] = true
	}
	built, err := cloud.StoredBundle(cloudCtx, append(slices.Clone(receivers[1:]), test.number), now, held)
	require.NoError(t, err)
	require.Contains(t, built.Held, test.number)
	require.True(t, listed(built.Bundle), "cache-a knows its receiver by no other digest")
}

// sentCallsTestKept has the Cloud store an entry of the engine cache id and
// keep on it the call of field on receiver, as producer's span reports it: the
// entry doesn't depend on receiver. It returns the entry's number.
func sentCallsTestKept(t *testing.T, cloudCtx context.Context, cloud *Cache, id CacheID, ctx context.Context, producer *Cache, srv *Server, field string, receiver AnyResult) uint64 {
	t.Helper()
	test := &callRecordTest{ctx: ctx, producer: producer, frame: inputTestOn(field, receiver), cloud: cloud}
	test.inner = persistedListTestResult(t, ctx, producer, srv, field+"-inner", &transferTestValue{Text: field})
	reply, err := cloud.MergeValues(cloudCtx, id, exportTestBundle(t, ctx, producer, test.inner))
	require.NoError(t, err)
	require.Len(t, reply.Imported(), 1)
	_, err = cloud.AttachRemoteHolding(cloudCtx, HolderKey{Cache: id, Number: uint64(test.inner.cacheSharedResult().id)}, test.span(t, true, 0))
	require.NoError(t, err)
	return reply.Imported()[0].ResultID
}

// A recipient still knows an input's class for one when a bundle leaves out a
// call over it: the lists of every bundle name the class by one of the same
// entries (capturedClass.anchor).
func TestACallLeftOutKeepsItsInputsClass(t *testing.T) {
	t.Parallel()
	cloudCtx, cloud := storedPartTestCache(t, WithBlobStore())
	// mid makes client's src and mid on a new engine, whose spans tell the
	// Cloud it holds them: the Cloud knows the two clients' mids for one class,
	// and has neither's value.
	mid := func(client string) (context.Context, *Cache, *Server, AnyResult) {
		ctx, engine, srv := transferTestCache(t)
		srcFrame := inputTestSrc(client)
		src, _ := inputTestRun(t, ctx, engine, srv, srcFrame, "src")
		midFrame := inputTestOn("mid", src)
		mid, _ := inputTestRun(t, ctx, engine, srv, midFrame, "mid")
		id := CacheID("cache-" + client)
		srcRecipe := inputTestHold(t, cloudCtx, cloud, engine, id, src, srcFrame, digest.FromString("src content"))
		inputTestHold(t, cloudCtx, cloud, engine, id, mid, midFrame, "", srcRecipe)
		return ctx, engine, srv, mid
	}
	ctxA, a, srvA, midA := mid("a")
	ctxB, b, srvB, midB := mid("b")
	other := sentCallsTestKept(t, cloudCtx, cloud, "cache-a", ctxA, a, srvA, "other", midA)
	outer := sentCallsTestKept(t, cloudCtx, cloud, "cache-b", ctxB, b, srvB, "outer", midB)
	require.NotEqual(t, other, outer)

	sent := map[uint64]SentCalls{}
	held := &HeldBy{Cache: "cache-x", CallsSent: func(number uint64) (SentCalls, bool) {
		was, ok := sent[number]
		return was, ok
	}}
	first, err := cloud.StoredBundle(cloudCtx, []uint64{outer}, time.Now().Unix(), held)
	require.NoError(t, err)
	ctx, fresh, srv := transferTestCache(t)
	_, err = fresh.MergeValues(ctx, CloudCacheID, first.Bundle)
	require.NoError(t, err)
	// The recipient reports that it holds the entry of outer.
	recipe, ok := cloud.EntryRecipe(outer)
	require.True(t, ok)
	_, err = cloud.AttachRemoteHolding(cloudCtx, HolderKey{Cache: "cache-x", Number: 1000},
		RemoteHolding{Recipe: recipe, Request: recipe, Field: "outer-inner"})
	require.NoError(t, err)
	sent[outer] = SentCalls{Hash: first.CallHashes[outer], Holder: 1000}

	built, err := cloud.StoredBundle(cloudCtx, []uint64{other, outer}, time.Now().Unix(), held)
	require.NoError(t, err)
	require.Equal(t, []uint64{outer}, built.Held)
	require.Len(t, built.Bundle.Calls, 1, "outer's was sent")
	_, err = fresh.MergeValues(ctx, CloudCacheID, built.Bundle)
	require.NoError(t, err)
	mine := inputTestChain(t, ctx, fresh, srv, "a")
	_, ran := inputTestRun(t, ctx, fresh, srv, inputTestOn("other", mine), "ran again")
	require.False(t, ran, "the call kept over this mid")
	_, ran = inputTestRun(t, ctx, fresh, srv, inputTestOn("outer", mine), "ran again")
	require.False(t, ran, "the call kept over the other mid of the class")
}
