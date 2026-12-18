package dagql

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A merge that gives fresh values to some of a class's entries, which expired
// with the rest, names the entries it refreshed and not the class's others.
// The class is of hundreds, all marking a part absent in their own records,
// as an empty directory's record does. Each entry answers absent for itself
// from its own mark, expired or not (heldPartLocked), so the others' answers
// stand as the merge refreshes some. But the rule that finds a member that
// holds the part counts a member only while it has not expired: while the
// merge replaces the entries one after another, the first it replaces finds
// none, and the class is named whole, hundreds of entries for a merge of
// twenty, every one of them read again by every engine that holds it.
func TestChangeReportsAMergeThatRefreshesPartOfAClassNamesOnlyThoseEntries(t *testing.T) {
	t.Parallel()
	const members, refreshed = 300, 20
	ctx, cloud := storedPartTestCache(t, WithBlobStore())
	now := time.Now().Unix()

	bctx, b, bsrv := transferTestCache(t)
	bsrv.InstallObject(NewClass(bsrv, ClassOpts[*inlineCaptureTestValue]{}))
	results := make([]AnyResult, members)
	for i := range results {
		results[i] = persistedListTestResult(t, bctx, b, bsrv, fmt.Sprintf("refresh-member-%d", i), &inlineCaptureTestValue{})
	}
	_, numbers := changeTestMerge(t, ctx, cloud, "cache-b", exportTestBundle(t, bctx, b, results...))
	cloudNumbers := make([]uint64, members)
	for i, res := range results {
		cloudNumbers[i] = numbers[uint64(res.cacheSharedResult().id)]
		require.NotZero(t, cloudNumbers[i])
	}

	// One class of them: cache-c's holdings of all, of one content digest.
	content := testDigest("refresh-content")
	for i, number := range cloudNumbers {
		recipe, field := changeTestRecipe(cloud, number)
		_, err := cloud.AttachRemoteHolding(ctx, HolderKey{"cache-c", uint64(100 + i)}, RemoteHolding{Recipe: recipe, Request: recipe, Field: field, ContentDigest: content})
		require.NoError(t, err)
	}
	class, ok := cloud.EntryClassEntries(cloudNumbers[0])
	require.True(t, ok)
	require.GreaterOrEqual(t, len(class.Entries), members, "every entry is in the class")
	for _, number := range cloudNumbers {
		require.Contains(t, class.Entries, number)
	}

	// The class's values have all expired by the time the merge comes.
	cloud.egraphMu.Lock()
	for _, number := range cloudNumbers {
		cloud.resultsByID[sharedResultID(number)].expiresAtUnix = now - 60
	}
	cloud.egraphMu.Unlock()
	w := newChangeWatch(t, cloud, now)
	for _, number := range []uint64{cloudNumbers[0], cloudNumbers[members-1]} {
		absent := 0
		for _, address := range changeTestAddresses(cloud) {
			av, err := cloud.AvailablePart(number, address, now)
			require.NoError(t, err)
			if av.State == PartAbsent {
				absent++
			}
		}
		require.Positive(t, absent, "entry %d answers absent for a part from its own record, expired", number)
	}

	var change RemoteChange
	w.step("merge the first of them again, over their expired values", func() RemoteChange {
		change, _ = changeTestMerge(t, ctx, cloud, "cache-b", exportTestBundle(t, bctx, b, results[:refreshed]...))
		return change
	})
	named := map[uint64]bool{}
	for _, number := range change.Entries {
		named[number] = true
	}
	for i, number := range cloudNumbers {
		if i < refreshed {
			require.True(t, named[number], "entry %d took a fresh value", number)
		} else {
			require.False(t, named[number], "entry %d took none, and answers as it did", number)
		}
	}
}
