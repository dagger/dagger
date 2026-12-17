package dagql

import (
	"context"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// taughtDigestsForTest returns the content digests the Cloud's entry number
// was taught, in order.
func taughtDigestsForTest(cloud *Cache, number uint64) []digest.Digest {
	cloud.egraphMu.RLock()
	defer cloud.egraphMu.RUnlock()
	entry := storedBundleTestEntryLocked(cloud, number)
	if entry.taughtContent == nil {
		return nil
	}
	return append([]digest.Digest(nil), entry.taughtContent.digests...)
}

// reportContent reports a content digest of the call test's entry as one row
// of holder: a call span, or a lazy span when lazy.
func (test *callRecordTest) reportContent(t *testing.T, ctx context.Context, holder HolderKey, lazy, applied bool, content digest.Digest) {
	t.Helper()
	if lazy {
		_, found, err := test.cloud.UpdateRemoteHolding(ctx, holder, RemoteHoldingUpdate{ContentDigest: content, AppliedBeforeSave: applied})
		require.NoError(t, err)
		require.True(t, found, "the holding exists")
		return
	}
	desc := test.span(t, true, 0)
	desc.ContentDigest, desc.AppliedBeforeSave = content, applied
	_, err := test.cloud.AttachRemoteHolding(ctx, holder, desc)
	require.NoError(t, err)
}

// An entry's taught content digests are an ordered list, not a union: a digest
// taught after another is appended, as the engine's frame takes it. A restart
// reads the rows of its sessions again, which taught the entry A and then B
// before the save: a second application would leave the list A, B, A, B, and
// the entry's frame takes each of them again. A row applied before the save
// teaches an entry that holds a record nothing, a call row and a lazy row alike.
func TestRowsAppliedBeforeTheSaveLeaveAStoredEntrysTaughtContentDigests(t *testing.T) {
	t.Parallel()
	for _, lazy := range []bool{false, true} {
		t.Run(map[bool]string{false: "call", true: "lazy"}[lazy], func(t *testing.T) {
			t.Parallel()
			ctx, cloud := storedPartTestCache(t, WithBlobStore())
			test := newCallRecordTest(t, ctx, cloud)
			a, b := testDigest("content-a"), testDigest("content-b")
			live := HolderKey{Cache: "cache-a", Number: uint64(test.inner.cacheSharedResult().id)}
			test.reportContent(t, ctx, live, false, false, a)
			test.reportContent(t, ctx, live, lazy, false, b)
			saved := taughtDigestsForTest(cloud, test.number)
			require.Equal(t, []digest.Digest{a, b}, saved, "the live rows taught both, in order")

			// A new process's holding, which no save has: the rows apply
			// again for it.
			replay := HolderKey{Cache: "cache-b", Number: 9}
			test.reportContent(t, ctx, replay, false, true, a)
			test.reportContent(t, ctx, replay, lazy, true, b)
			require.Equal(t, saved, taughtDigestsForTest(cloud, test.number), "rows applied before the save teach nothing")
			h := requireHolding(t, cloud, replay)
			require.Equal(t, b, h.ContentDigest, "the holding has the row's content digest")

			// The same rows, not applied before: the live path teaches them.
			again := HolderKey{Cache: "cache-c", Number: 11}
			test.reportContent(t, ctx, again, false, false, a)
			test.reportContent(t, ctx, again, lazy, false, b)
			require.Equal(t, []digest.Digest{a, b, a, b}, taughtDigestsForTest(cloud, test.number), "the live path is as it was")
		})
	}
}

// An entry no record stands for has no taught digests of its own to protect:
// a row applied before the save teaches it, so that the class joins the
// entries that share the content digest.
func TestRowsAppliedBeforeTheSaveTeachAnEntryWithNoRecordItsContentDigest(t *testing.T) {
	t.Parallel()
	for _, lazy := range []bool{false, true} {
		t.Run(map[bool]string{false: "call", true: "lazy"}[lazy], func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			cloud := newCloudCache(t)
			r, x := HolderKey{Cache: "a", Number: 1}, HolderKey{Cache: "a", Number: 2}
			other := holdingOf("x")
			other.ContentDigest = testDigest("shared-content")
			_, err := cloud.AttachRemoteHolding(ctx, x, other)
			require.NoError(t, err)
			first := holdingOf("r")
			first.AppliedBeforeSave = true
			_, err = cloud.AttachRemoteHolding(ctx, r, first)
			require.NoError(t, err)
			if lazy {
				_, _, err = cloud.UpdateRemoteHolding(ctx, r, RemoteHoldingUpdate{ContentDigest: other.ContentDigest, AppliedBeforeSave: true})
			} else {
				again := holdingOf("r")
				again.ContentDigest, again.AppliedBeforeSave = other.ContentDigest, true
				_, err = cloud.AttachRemoteHolding(ctx, r, again)
			}
			require.NoError(t, err)
			require.Equal(t, []HolderKey{r, x}, cloud.equivalentHoldersForTest(first.Recipe.String()), "R's class learned the content digest")
		})
	}
}
