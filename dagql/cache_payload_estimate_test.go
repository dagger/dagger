package dagql

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"gotest.tools/v3/assert"
)

func cacheTestStringCall(field string) *ResultCall {
	return &ResultCall{
		Kind:  ResultCallKindField,
		Type:  NewResultCallType(String("").Type()),
		Field: field,
	}
}

func cacheTestPublishString(t *testing.T, ctx context.Context, c *Cache, field string, size int, persistable bool) AnyResult {
	t.Helper()
	frame := cacheTestStringCall(field)
	res, err := c.GetOrInitCall(ctx, "test-session", noopTypeResolver{}, &CallRequest{
		ResultCall:    frame,
		IsPersistable: persistable,
	}, func(context.Context) (AnyResult, error) {
		return NewResultForCall(NewString(strings.Repeat("x", size)), frame)
	})
	assert.NilError(t, err)
	return res
}

// cacheTestSizedResult is an unregistered result numbered id whose payload
// is n bytes.
func cacheTestSizedResult(id sharedResultID, n int64) *sharedResult {
	res := &sharedResult{id: id}
	res.payloadBytes.Store(n)
	return res
}

func TestCacheMetadataEstimateCountsPayloadBytes(t *testing.T) {
	t.Parallel()

	c := &Cache{resultsByID: map[sharedResultID]*sharedResult{}}
	c.putResultLocked(cacheTestSizedResult(1, 1000))
	c.putResultLocked(cacheTestSizedResult(2, 24))

	estimate := c.cacheMetadataEstimateLocked(0)
	assert.Equal(t, int64(1024), estimate.PayloadBytes)
	assert.Equal(t, 2*cacheMetadataResultEstimatedBytes+1024, estimate.EstimatedBytes)
}

func TestCacheResultPayloadBytesTrackRegistration(t *testing.T) {
	t.Parallel()

	c := &Cache{resultsByID: map[sharedResultID]*sharedResult{}}
	a := cacheTestSizedResult(1, 100)
	c.putResultLocked(a)
	c.putResultLocked(a)
	assert.Equal(t, int64(100), c.resultPayloadBytes.Load())

	// Replacing the registered result under its ID swaps its contribution.
	b := cacheTestSizedResult(1, 7)
	c.putResultLocked(b)
	assert.Equal(t, int64(7), c.resultPayloadBytes.Load())

	// Neither a stale pointer nor an unregistered result moves the total.
	c.deleteResultLocked(a)
	c.setResultPayloadBytesLocked(a, 50)
	assert.Equal(t, int64(7), c.resultPayloadBytes.Load())
	assert.Equal(t, int64(50), a.payloadBytes.Load())

	c.setResultPayloadBytesLocked(b, 30)
	assert.Equal(t, int64(30), c.resultPayloadBytes.Load())
	c.deleteResultLocked(b)
	assert.Equal(t, int64(0), c.resultPayloadBytes.Load())
	assert.Equal(t, 0, len(c.resultsByID))
}

func TestCachePayloadBytesFollowPublishAndRelease(t *testing.T) {
	t.Parallel()

	ctx := cacheTestContext(t.Context())
	c, err := NewCache(ctx, "", nil, nil)
	assert.NilError(t, err)

	const size = 256 << 10
	cacheTestPublishString(t, ctx, c, "payload-publish", size, false)
	estimate := c.MetadataEstimate()
	assert.Equal(t, int64(size), estimate.PayloadBytes)
	assert.Equal(t, 1, estimate.ResultCount)
	assert.Assert(t, estimate.EstimatedBytes > int64(size))

	cacheTestReleaseSession(t, c, ctx)
	assert.DeepEqual(t, c.MetadataEstimate(), CacheMetadataEstimate{})
}

func TestCachePruneMetadataEstimateCreditsPayloadBytes(t *testing.T) {
	t.Parallel()

	ctx := cacheTestContext(t.Context())
	c, err := NewCache(ctx, "", nil, nil)
	assert.NilError(t, err)

	const size = 1 << 20
	large := cacheTestPublishString(t, ctx, c, "payload-prune-large", size, true)
	small := cacheTestPublishString(t, ctx, c, "payload-prune-small", 1, true)
	cacheTestReleaseSession(t, c, ctx)

	// Make the large result the coldest candidate.
	c.egraphMu.Lock()
	large.cacheSharedResult().lastUsedAtUnixNano = 1
	large.cacheSharedResult().createdAtUnixNano = 1
	c.egraphMu.Unlock()

	before := c.MetadataEstimate()
	assert.Equal(t, int64(size+1), before.PayloadBytes)
	directBytes := metadataDirectResultBytes(before)
	snapshot := c.snapshotPruneState(pruneSnapshotMetadata, directBytes)
	// A result frees what it pays for in its frame, with its payload.
	largeFrame := large.cacheSharedResult().paidFrameBytes()
	smallFrame := small.cacheSharedResult().paidFrameBytes()
	assert.Assert(t, largeFrame > 0 && smallFrame > 0)
	assert.Equal(t, directBytes+size+largeFrame, snapshot.results[large.cacheSharedResult().id].directResultBytes)
	assert.Equal(t, directBytes+1+smallFrame, snapshot.results[small.cacheSharedResult().id].directResultBytes)

	// Removing the large root alone reaches a target below the structural
	// share of both results.
	report, err := c.PruneMetadataEstimate(ctx, before.EstimatedBytes-1, before.EstimatedBytes-size)
	assert.NilError(t, err)
	assert.Assert(t, report.Triggered)
	assert.Equal(t, 1, report.PlannedRootCount)
	assert.Equal(t, directBytes+size+largeFrame, report.SimulatedStructuralBytes)
	assert.Equal(t, int64(1), report.AfterPrune.PayloadBytes)
	assert.Equal(t, 1, report.AfterPrune.ResultCount)
}

func TestCacheUpdateDecodedPayloadBytesRespectsRevision(t *testing.T) {
	t.Parallel()

	env := &PersistedResultEnvelope{ScalarJSON: json.RawMessage(`"` + strings.Repeat("y", 98) + `"`)}
	c := &Cache{resultsByID: map[sharedResultID]*sharedResult{}}
	res := cacheTestSizedResult(1, persistedEnvelopePayloadBytes(env))
	res.payloadRevision = 3
	c.putResultLocked(res)
	assert.Equal(t, int64(100), c.resultPayloadBytes.Load())

	// A later payload change wins over a stale decode measurement.
	c.updateDecodedPayloadBytes(t.Context(), res, NewString("stale"), 2)
	assert.Equal(t, int64(100), c.resultPayloadBytes.Load())

	c.updateDecodedPayloadBytes(t.Context(), res, NewString(strings.Repeat("y", 98)), 3)
	assert.Equal(t, int64(98), c.resultPayloadBytes.Load())
}

func TestPersistedEnvelopePayloadBytesCountsItems(t *testing.T) {
	t.Parallel()

	env := &PersistedResultEnvelope{
		ObjectJSON: json.RawMessage(`{"a":1}`),
		Items: []PersistedResultEnvelope{
			{ScalarJSON: json.RawMessage(`"abc"`)},
			{Items: []PersistedResultEnvelope{{ObjectJSON: json.RawMessage(`{}`)}}},
		},
	}
	assert.Equal(t, int64(7+5+2), persistedEnvelopePayloadBytes(env))
	assert.Equal(t, int64(0), persistedEnvelopePayloadBytes(nil))
}

func TestCachePayloadBytesUnwrapsNullable(t *testing.T) {
	t.Parallel()

	assert.Equal(t, int64(3), cachePayloadBytes(NonNull(NewString("abc"))))
	assert.Equal(t, int64(0), cachePayloadBytes(Null[String]()))
	assert.Equal(t, int64(0), cachePayloadBytes(NewInt(1)))
	assert.Equal(t, int64(0), cachePayloadBytes(nil))
}

// cacheTestPayloadTotalConsistent reports whether the maintained payload
// total equals the sum over the registered results.
func cacheTestPayloadTotalConsistent(c *Cache) (int64, int64) {
	c.egraphMu.RLock()
	defer c.egraphMu.RUnlock()
	var sum int64
	for _, res := range c.resultsByID {
		sum += res.payloadBytes.Load()
	}
	return c.resultPayloadBytes.Load(), sum
}

func TestCachePayloadBytesFollowInPlaceReplacement(t *testing.T) {
	t.Parallel()

	ctx := cacheTestContext(t.Context())
	c, err := NewCache(ctx, "", nil, nil)
	assert.NilError(t, err)

	frame := cacheTestStringCall("payload-replace")
	publish := func(session, value string) AnyResult {
		res, err := c.GetOrInitCall(ctx, session, noopTypeResolver{}, &CallRequest{ResultCall: frame, IsPersistable: true}, func(context.Context) (AnyResult, error) {
			return NewResultForCall(NewString(value), frame)
		})
		assert.NilError(t, err)
		return res
	}
	old := publish("session-a", strings.Repeat("o", 1000))
	assert.NilError(t, c.ReleaseSession(ctx, "session-a"))
	assert.Equal(t, int64(1000), c.MetadataEstimate().PayloadBytes)
	currentEntryTestExpire(c, old)

	res := publish("session-b", "new")
	assert.Equal(t, old.cacheSharedResult().id, res.cacheSharedResult().id, "replaced in place")
	assert.Equal(t, int64(3), c.MetadataEstimate().PayloadBytes)
	total, sum := cacheTestPayloadTotalConsistent(c)
	assert.Equal(t, total, sum)
	assert.NilError(t, c.ReleaseSession(ctx, "session-b"))
}

func TestCachePayloadBytesAcrossRestart(t *testing.T) {
	t.Parallel()

	ctx := cacheTestContext(t.Context())
	dbPath := filepath.Join(t.TempDir(), "cache.db")
	value := strings.Repeat("p", 1000)
	frame := cacheTestStringCall("payload-restart")

	cA, err := NewCache(ctx, dbPath, nil, nil)
	assert.NilError(t, err)
	_, err = cA.GetOrInitCall(ctx, "test-session", noopTypeResolver{}, &CallRequest{ResultCall: frame, IsPersistable: true}, func(context.Context) (AnyResult, error) {
		return NewResultForCall(NewString(value), frame)
	})
	assert.NilError(t, err)
	cacheTestReleaseSession(t, cA, ctx)
	assert.NilError(t, cA.persistCurrentState(ctx))
	assert.NilError(t, cA.Close(context.Background()))

	cB, err := NewCache(ctx, dbPath, nil, nil)
	assert.NilError(t, err)
	defer func() {
		assert.NilError(t, cB.Close(context.Background()))
	}()
	// Imported, the row counts its encoded envelope or, once decoded, its
	// value.
	imported := cB.MetadataEstimate().PayloadBytes
	assert.Assert(t, imported == int64(len(value)) || imported == int64(len(value)+2), "imported payload %d", imported)

	res, err := cB.GetOrInitCall(ctx, "test-session", noopTypeResolver{}, &CallRequest{ResultCall: frame, IsPersistable: true}, func(context.Context) (AnyResult, error) {
		return nil, errors.New("unexpected initializer call")
	})
	assert.NilError(t, err)
	assert.Assert(t, res.HitCache())
	assert.Equal(t, int64(len(value)), cB.MetadataEstimate().PayloadBytes)
	total, sum := cacheTestPayloadTotalConsistent(cB)
	assert.Equal(t, total, sum)
	cacheTestReleaseSession(t, cB, ctx)
}
