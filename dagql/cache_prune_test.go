package dagql

import (
	"context"
	"testing"

	"github.com/dagger/dagger/dagql/call"
	"github.com/stretchr/testify/require"
)

func TestCachePrunePolicyMatchesLegacyRecordTypeListFilter(t *testing.T) {
	policy := CachePrunePolicy{
		Filters: []string{"type==source.local,type==exec.cachemount,type==source.git.checkout"},
	}

	for _, recordType := range []string{"source.local", "exec.cachemount", "source.git.checkout"} {
		require.True(t, cachePrunePolicyMatchesEntry(policy, CacheUsageEntry{
			RecordTypes: []string{recordType},
		}))
	}

	require.False(t, cachePrunePolicyMatchesEntry(policy, CacheUsageEntry{
		RecordTypes: []string{"regular"},
	}))
	require.True(t, cachePrunePolicyMatchesEntry(policy, CacheUsageEntry{
		RecordType:  "mixed",
		RecordTypes: []string{"regular", "exec.cachemount"},
	}))
}

func TestCachePrunePolicyMatchesExistingScalarFilters(t *testing.T) {
	entry := CacheUsageEntry{
		ID:           "entry-id",
		Description:  "entry description",
		RecordType:   "regular",
		ActivelyUsed: true,
	}

	require.True(t, cachePrunePolicyMatchesEntry(CachePrunePolicy{Filters: []string{
		"id==entry-id",
		"description==entry description",
		"recordtype==regular",
		"inuse==true",
	}}, entry))

	require.False(t, cachePrunePolicyMatchesEntry(CachePrunePolicy{Filters: []string{"inuse==false"}}, entry))
	require.False(t, cachePrunePolicyMatchesEntry(CachePrunePolicy{Filters: []string{"type==source.local"}}, entry))
}

func TestPruneLogLiteralValueRendersBytesOpaque(t *testing.T) {
	contents := []byte("binary contents must stay opaque")

	got := pruneLogLiteralValue(nil, &ResultCallLiteral{
		Kind:       ResultCallLiteralKindBytes,
		BytesValue: contents,
	}, 1)

	require.Equal(t, call.DisplayBytes(contents), got)
	require.NotContains(t, got, string(contents))
}

// cancelledPruneValue records its sizing and its release, each its own
// usage identity.
type cancelledPruneValue struct {
	Int
	identity string
	size     func(context.Context)
	release  func(context.Context)
}

func (v *cancelledPruneValue) CacheUsageIdentities() []string { return []string{v.identity} }

func (v *cancelledPruneValue) CacheUsageSize(ctx context.Context, _ CacheUsageSizeProvider, _ string) (int64, bool, error) {
	v.size(ctx)
	return 1, true, ctx.Err()
}

func (v *cancelledPruneValue) OnRelease(ctx context.Context) error {
	v.release(ctx)
	return ctx.Err()
}

// A cancelled prune sizes nothing further, removes no further entry and
// leaves snapshot garbage uncollected; what it already removed it releases
// whole.
func TestCachePruneCancelled(t *testing.T) {
	t.Parallel()

	for _, cancelIn := range []string{"sizing", "removal"} {
		t.Run(cancelIn, func(t *testing.T) {
			t.Parallel()
			collections := 0
			c, err := NewCache(t.Context(), "", nil, func(context.Context) error {
				collections++
				return nil
			})
			require.NoError(t, err)
			pruneCtx, cancel := context.WithCancel(t.Context())
			defer cancel()

			sizings := 0
			var releases []error
			ctx := cacheTestContext(t.Context())
			for _, field := range []string{"cancelled-prune-a", "cancelled-prune-b"} {
				frame := cacheTestIntCall(field)
				value := &cancelledPruneValue{
					Int:      NewInt(1),
					identity: field,
					size: func(context.Context) {
						sizings++
						if cancelIn == "sizing" {
							cancel()
						}
					},
					release: func(ctx context.Context) { releases = append(releases, ctx.Err()) },
				}
				_, err := c.GetOrInitCall(ctx, "test-session", noopTypeResolver{}, &CallRequest{
					ResultCall:    frame,
					IsPersistable: true,
				}, func(context.Context) (AnyResult, error) {
					return cacheTestDetachedResult(frame, value), nil
				})
				require.NoError(t, err)
			}
			cacheTestReleaseSession(t, c, ctx)
			if cancelIn == "removal" {
				c.testAfterRetentionDrop = func(sharedResultID) { cancel() }
			}

			report, err := c.Prune(pruneCtx, []CachePrunePolicy{{All: true}})
			require.ErrorIs(t, err, context.Canceled)
			require.Zero(t, collections)
			if cancelIn == "sizing" {
				require.Equal(t, 1, sizings)
				require.Equal(t, 2, c.EntryStats().RetainedCalls)
				require.Empty(t, releases)
				return
			}
			require.Len(t, report.Entries, 1)
			require.Equal(t, 1, c.EntryStats().RetainedCalls)
			require.Equal(t, []error{nil}, releases)
		})
	}
}

// The metadata pass plans with gcmu held, so each step that visits every
// result or every planned entry ends with the pass's context.
func TestMetadataPrunePlanningStepsEndWhenCancelled(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	// a checker reads its context on its first check and then only at intervals,
	// so each step gets its own
	snapshot := pruneSnapshot{results: map[sharedResultID]pruneSnapshotResult{
		1: {resultID: 1, ownsSnapshots: true},
		2: {resultID: 2, ownsSnapshots: true},
	}}
	require.ErrorIs(t, snapshot.prorateExternalBytesCancelable(1000, newPruneCancellationChecker(ctx)), context.Canceled)

	kept, _, _, err := prunePlanPrefixCancelable([]prunePlanEntry{{reclaimBytes: 1}}, 1, newPruneCancellationChecker(ctx))
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, kept)
}
