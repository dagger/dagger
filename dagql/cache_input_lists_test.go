package dagql

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql/call"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// The chain of these tests is src, mid on src, and a call on mid. src's recipe
// is its client's own and its content is every client's. mid has no content of
// its own, so two clients know it by different digests.

func inputTestSrc(client string) *ResultCall {
	frame := callRecordTestFrame("src")
	frame.ImplicitInputs = []*ResultCallArg{{Name: "cachePerClient", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: client}}}
	frame.ExtraDigests = []call.ExtraDigest{{Digest: digest.FromString("src content"), Label: call.ExtraDigestLabelContent}}
	return frame
}

// inputTestOn is the call of field on receiver.
func inputTestOn(field string, receiver AnyResult) *ResultCall {
	frame := callRecordTestFrame(field)
	frame.Receiver = &ResultCallRef{ResultID: uint64(receiver.cacheSharedResult().id)}
	return frame
}

// inputTestRun makes the call frame on c, answering text if it has to execute,
// and reports whether it did.
func inputTestRun(t *testing.T, ctx context.Context, c *Cache, srv *Server, frame *ResultCall, text string) (AnyResult, bool) {
	t.Helper()
	ran := false
	res, err := c.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: frame, IsPersistable: true},
		func(context.Context) (AnyResult, error) {
			ran = true
			return NewResultForCall(&transferTestValue{Text: text}, frame)
		})
	require.NoError(t, err)
	return res, ran
}

// inputTestChain makes client's src and the call mid on it.
func inputTestChain(t *testing.T, ctx context.Context, c *Cache, srv *Server, client string) AnyResult {
	t.Helper()
	src, _ := inputTestRun(t, ctx, c, srv, inputTestSrc(client), "src")
	mid, _ := inputTestRun(t, ctx, c, srv, inputTestOn("mid", src), "mid")
	return mid
}

// inputTestStored makes the call of field on receiver on producer, has cloud
// store the entry it returned, with also, and keeps the call on it. It returns
// the entry's number on the Cloud.
func inputTestStored(t *testing.T, cloudCtx context.Context, cloud *Cache, ctx context.Context, producer *Cache, srv *Server, field string, receiver AnyResult, also ...AnyResult) uint64 {
	t.Helper()
	test := &callRecordTest{ctx: ctx, producer: producer, frame: inputTestOn(field, receiver), cloud: cloud}
	test.inner = persistedListTestResult(t, ctx, producer, srv, field+"-inner", &transferTestValue{Text: field})
	_, err := producer.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: test.frame, IsPersistable: true},
		func(context.Context) (AnyResult, error) { return test.inner, nil })
	require.NoError(t, err)
	exported := exportTestBundle(t, ctx, producer, append([]AnyResult{test.inner}, also...)...)
	for _, number := range storedPersistenceTestMerge(t, cloudCtx, cloud, exported) {
		if storedTestFrame(t, cloud, storedBundleTestEntry(cloud, number)).Field == field+"-inner" {
			test.number = number
		}
	}
	require.NotZero(t, test.number)
	test.attach(t, cloudCtx, test.span(t, true, 0))
	return test.number
}

// inputTestHold gives cloud the holding of res on the engine cache id, as the
// span of the call frame, over inputs, reports it, and returns its recipe.
func inputTestHold(t *testing.T, cloudCtx context.Context, cloud, engine *Cache, id CacheID, res AnyResult, frame *ResultCall, content digest.Digest, inputs ...digest.Digest) digest.Digest {
	t.Helper()
	recipe, err := res.cacheSharedResult().loadResultCall().deriveRecipeDigest(engine)
	require.NoError(t, err)
	self, _, err := frame.selfDigestAndInputRefs(engine)
	require.NoError(t, err)
	pb, err := frame.callPB(engine)
	require.NoError(t, err)
	encoded, err := pb.Encode()
	require.NoError(t, err)
	_, err = cloud.AttachRemoteHolding(cloudCtx, HolderKey{Cache: id, Number: uint64(res.cacheSharedResult().id)},
		RemoteHolding{Recipe: recipe, Request: recipe, Field: frame.Field, Term: &RemoteTerm{Self: self, Inputs: inputs}, ContentDigest: content, Call: encoded})
	require.NoError(t, err)
	return recipe
}

// An engine that has its own mid, and doesn't know it to be the one the call
// kept on the Cloud is over, hits: the call's list names mid by the engine's
// recipe too.
func TestInputListsNameTheResultTheRecipientHolds(t *testing.T) {
	t.Parallel()
	cloudCtx, cloud := storedPartTestCache(t, WithBlobStore())
	producerCtx, producer, producerSrv := transferTestCache(t)
	mid := inputTestChain(t, producerCtx, producer, producerSrv, "a")
	wanted := inputTestStored(t, cloudCtx, cloud, producerCtx, producer, producerSrv, "outer", mid, mid)

	ctx, fresh, srv := transferTestCache(t)
	srcFrame := inputTestSrc("b")
	src, _ := inputTestRun(t, ctx, fresh, srv, srcFrame, "src")
	midFrame := inputTestOn("mid", src)
	mid, ran := inputTestRun(t, ctx, fresh, srv, midFrame, "mid")
	require.True(t, ran)
	// The Cloud stores the two, as the engine's export brings them, and
	// learns from their spans that the engine holds them.
	storedPersistenceTestMerge(t, cloudCtx, cloud, exportTestBundle(t, ctx, fresh, mid))
	srcRecipe := inputTestHold(t, cloudCtx, cloud, fresh, "cache-b", src, srcFrame, digest.FromString("src content"))
	inputTestHold(t, cloudCtx, cloud, fresh, "cache-b", mid, midFrame, "", srcRecipe)

	built, err := cloud.StoredBundle(cloudCtx, []uint64{wanted}, time.Now().Unix(), &HeldBy{Cache: "cache-b"})
	require.NoError(t, err)
	_, err = fresh.MergeValues(ctx, CloudCacheID, built.Bundle)
	require.NoError(t, err)
	_, ran = inputTestRun(t, ctx, fresh, srv, inputTestOn("outer", mid), "ran again")
	require.False(t, ran)
}

// A bundle's lists name an input by the recipes of the class's entries it
// carries, a later root's as well as an earlier one's: an engine that gets its
// mid from the bundle hits the call kept over another client's mid, in either
// order of the roots.
func TestInputListsNameTheResultALaterRootCarries(t *testing.T) {
	t.Parallel()
	cloudCtx, cloud := storedPartTestCache(t, WithBlobStore())
	ctxA, a, srvA := transferTestCache(t)
	midA := inputTestChain(t, ctxA, a, srvA, "a")
	outer := inputTestStored(t, cloudCtx, cloud, ctxA, a, srvA, "outer", midA, midA)
	ctxB, b, srvB := transferTestCache(t)
	midB := inputTestChain(t, ctxB, b, srvB, "b")
	var stored uint64
	for _, number := range storedPersistenceTestMerge(t, cloudCtx, cloud, exportTestBundle(t, ctxB, b, midB)) {
		if storedTestFrame(t, cloud, storedBundleTestEntry(cloud, number)).Field == "mid" {
			stored = number
		}
	}
	require.NotZero(t, stored)

	for _, roots := range [][]uint64{{stored, outer}, {outer, stored}} {
		built, err := cloud.StoredBundle(cloudCtx, roots, time.Now().Unix(), nil)
		require.NoError(t, err)
		ctx, fresh, srv := transferTestCache(t)
		_, err = fresh.MergeValues(ctx, CloudCacheID, built.Bundle)
		require.NoError(t, err)
		mid := inputTestChain(t, ctx, fresh, srv, "b")
		_, ran := inputTestRun(t, ctx, fresh, srv, inputTestOn("outer", mid), "ran again")
		require.False(t, ran, "roots %v, mid %d", roots, stored)
	}
}

// A class's lowest-numbered entry may be one a span alone made known, with no
// call of its own, and a class with no content has no other digest every list
// of it takes: the lists of two calls that name the class differently still
// share one, and an engine that makes either of the two inputs hits both.
func TestInputListsOfOneClassShareADigest(t *testing.T) {
	t.Parallel()
	cloudCtx, cloud := storedPartTestCache(t, WithBlobStore())
	ctxA, a, srvA := transferTestCache(t)
	srcFrame := inputTestSrc("a")
	src, _ := inputTestRun(t, ctxA, a, srvA, srcFrame, "src")
	midFrame := inputTestOn("mid", src)
	mid, _ := inputTestRun(t, ctxA, a, srvA, midFrame, "mid")
	srcRecipe := inputTestHold(t, cloudCtx, cloud, a, "cache-c", src, srcFrame, digest.FromString("src content"))
	inputTestHold(t, cloudCtx, cloud, a, "cache-c", mid, midFrame, "", srcRecipe)

	// The same engine stores a call on its mid, which names mid by the recipe
	// the span reported, and another engine a call on its own.
	other := inputTestStored(t, cloudCtx, cloud, ctxA, a, srvA, "other", mid)
	producerCtx, producer, producerSrv := transferTestCache(t)
	midB := inputTestChain(t, producerCtx, producer, producerSrv, "b")
	outer := inputTestStored(t, cloudCtx, cloud, producerCtx, producer, producerSrv, "outer", midB, midB)

	built, err := cloud.StoredBundle(cloudCtx, []uint64{other, outer}, time.Now().Unix(), nil)
	require.NoError(t, err)
	ctx, fresh, srv := transferTestCache(t)
	_, err = fresh.MergeValues(ctx, CloudCacheID, built.Bundle)
	require.NoError(t, err)
	mid = inputTestChain(t, ctx, fresh, srv, "a")
	_, ran := inputTestRun(t, ctx, fresh, srv, inputTestOn("other", mid), "ran again")
	require.False(t, ran, "the call kept over this mid")
	_, ran = inputTestRun(t, ctx, fresh, srv, inputTestOn("outer", mid), "ran again")
	require.False(t, ran, "the call kept over the other mid of the class")
}

// A build in pieces lets egraphMu go between the calls it reads, and a write
// made then can free a class's number for another class to take. The Cloud
// keeps a call of outer on receiver A and one on receiver C. Whichever piece
// the build ends at, and whichever receiver it has read by then, that
// receiver's class is joined into another, its number is freed and the other
// receiver's class takes it. No list of the bundle may name both receivers: an
// engine given one would answer the call on one with the call on the other's
// result.
func TestInputListsAClassNumberTakenAgainDuringABuildJoinsNone(t *testing.T) {
	t.Parallel()
	// build builds the two calls' bundle in pieces of one step, giving the
	// number of the class of the from'th receiver to the other's while the
	// lock is let go for the at'th time, and returns how many times it was let
	// go.
	build := func(t *testing.T, from, at int) int {
		test := newReceiverCallTest(t)
		cloud := test.cloud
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
		// The recipient names both calls' terms, so the build sends both.
		var receivers []digest.Digest
		var terms []RemoteTerm
		cloud.egraphMu.RLock()
		for _, number := range roots {
			for _, kept := range storedBundleTestEntryLocked(cloud, number).keptCallsLocked() {
				receivers = append(receivers, kept.id.inputs[0])
				terms = append(terms, RemoteTerm{Self: kept.id.self, Inputs: slices.Clone(kept.id.inputs)})
			}
		}
		cloud.egraphMu.RUnlock()
		require.Len(t, receivers, 2, "a call kept on each entry")
		require.NotEqual(t, receivers[0], receivers[1])

		yields := 0
		cloud.readPieceSize = 1
		cloud.testReadPieceYielded = func() {
			if yields++; yields != at {
				return
			}
			cloud.egraphMu.Lock()
			defer cloud.egraphMu.Unlock()
			first := cloud.eqClassRootLocked(cloud.egraphDigestToClass[receivers[from].String()])
			larger := cloud.ensureEqClassForDigestLocked(test.ctx, "sha256:larger")
			cloud.egraphRanks[larger] = cloud.egraphRanks[first] + 1
			cloud.mergeEqClassesLocked(test.ctx, first, larger)
			cloud.freeEndedEqClassesLocked()
			next := cloud.ensureEqClassForDigestLocked(test.ctx, "sha256:next")
			require.Equal(t, first, next, "the freed number is taken again")
			second := cloud.eqClassRootLocked(cloud.egraphDigestToClass[receivers[1-from].String()])
			cloud.egraphRanks[next] = cloud.egraphRanks[second] + 1
			cloud.mergeEqClassesLocked(test.ctx, next, second)
			require.Equal(t, first, cloud.eqClassRootLocked(cloud.egraphDigestToClass[receivers[1-from].String()]))
		}
		built, err := cloud.StoredBundle(test.ctx, roots, time.Now().Unix(), &HeldBy{Calls: func(digest.Digest) bool { return false }, Terms: terms})
		require.NoError(t, err)
		require.Zero(t, cloud.StoredBundlesBuiltAgain(), "built in pieces")
		require.Len(t, built.Bundle.Calls, 2, "both calls")
		for _, list := range built.Bundle.InputDigests {
			require.False(t, slices.Contains(list, receivers[0].String()) && slices.Contains(list, receivers[1].String()),
				"a list names both receivers after the build let the lock go %d times: %v", at, list)
		}
		return yields
	}
	for from := range 2 {
		for at, yields := 1, 1; at <= yields; at++ {
			yields = build(t, from, at)
			require.Greater(t, yields, 1)
		}
	}
}
