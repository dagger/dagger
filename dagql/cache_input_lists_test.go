package dagql

import (
	"context"
	"testing"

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

// inputTestStored makes the call of field on receiver, which returns an entry of
// another call, has store keep that entry, with also, and the call on it, and returns
// the entry's number there.
func inputTestStored(t *testing.T, store *testStore, ctx context.Context, producer *Cache, srv *Server, field string, receiver AnyResult, also ...AnyResult) uint64 {
	t.Helper()
	test := &callRecordTest{producer: producer, frame: inputTestOn(field, receiver)}
	test.inner = persistedListTestResult(t, ctx, producer, srv, field+"-inner", &transferTestValue{Text: field})
	_, err := producer.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: test.frame, IsPersistable: true},
		func(context.Context) (AnyResult, error) { return test.inner, nil })
	require.NoError(t, err)
	store.merge(uploadTestBundle(t, ctx, producer, append([]AnyResult{test.inner}, also...)...))
	return store.observe(test.span(t, true, 0)).number
}

// An engine that has its own mid, and doesn't know it to be the one that the call is
// over, hits: the call's list names mid by the engine's recipe too.
func TestInputListsNameTheResultTheRecipientHolds(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	producerCtx, producer, producerSrv := transferTestCache(t)
	theirs := inputTestChain(t, producerCtx, producer, producerSrv, "a")
	wanted := inputTestStored(t, store, producerCtx, producer, producerSrv, "outer", theirs, theirs)

	ctx, fresh, srv := transferTestCache(t)
	mid := inputTestChain(t, ctx, fresh, srv, "b")
	// The store learns from the engine's mid that the two are one value: the same
	// call on receivers of one content.
	store.merge(uploadTestBundle(t, ctx, fresh, mid))
	store.join(foldedTestRecipe(t, producer, theirs), foldedTestRecipe(t, fresh, mid))

	_, err := fresh.MergeValues(ctx, CloudCacheID, store.bundle(wanted))
	require.NoError(t, err)
	_, ran := inputTestRun(t, ctx, fresh, srv, inputTestOn("outer", mid), "ran again")
	require.False(t, ran)
}

// An engine that gets its mid from the bundle hits the call kept over another client's
// mid, in either order of the roots.
func TestInputListsNameTheResultALaterRootCarries(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	ctxA, a, srvA := transferTestCache(t)
	midA := inputTestChain(t, ctxA, a, srvA, "a")
	outer := inputTestStored(t, store, ctxA, a, srvA, "outer", midA, midA)
	ctxB, b, srvB := transferTestCache(t)
	midB := inputTestChain(t, ctxB, b, srvB, "b")
	stored := store.merge(uploadTestBundle(t, ctxB, b, midB))[0]
	store.join(foldedTestRecipe(t, a, midA), foldedTestRecipe(t, b, midB))

	for _, roots := range [][]uint64{{stored, outer}, {outer, stored}} {
		ctx, fresh, srv := transferTestCache(t)
		_, err := fresh.MergeValues(ctx, CloudCacheID, store.bundle(roots...))
		require.NoError(t, err)
		mid := inputTestChain(t, ctx, fresh, srv, "b")
		_, ran := inputTestRun(t, ctx, fresh, srv, inputTestOn("outer", mid), "ran again")
		require.False(t, ran, "roots %v, mid %d", roots, stored)
	}
}
