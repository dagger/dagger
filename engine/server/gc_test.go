package server

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/config"
	"github.com/dagger/dagger/engine/remotecache/protocol"
	bkconfig "github.com/dagger/dagger/internal/buildkit/cmd/buildkitd/config"
	"github.com/dagger/dagger/internal/buildkit/util/disk"
	"github.com/stretchr/testify/require"
)

type gcTestTypeResolver struct{}

func (gcTestTypeResolver) ObjectType(string) (dagql.ObjectType, bool) {
	return nil, false
}

func (gcTestTypeResolver) ScalarType(string) (dagql.ScalarType, bool) {
	return nil, false
}

type gcTestSizedInt struct {
	dagql.Int
	sizeBytes int64
	identity  string
}

func (v gcTestSizedInt) CacheUsageIdentities() []string {
	return []string{v.identity}
}

func (v gcTestSizedInt) CacheUsageSize(context.Context, dagql.CacheUsageSizeProvider, string) (int64, bool, error) {
	return v.sizeBytes, true, nil
}

type gcTestTrackedInt struct {
	dagql.Int
	sizeBytes  int64
	identity   string
	sizeCalls  *atomic.Int32
	releaseErr error
}

func (v gcTestTrackedInt) CacheUsageIdentities() []string {
	return []string{v.identity}
}

func (v gcTestTrackedInt) CacheUsageSize(context.Context, dagql.CacheUsageSizeProvider, string) (int64, bool, error) {
	if v.sizeCalls != nil {
		v.sizeCalls.Add(1)
	}
	return v.sizeBytes, true, nil
}

func (v gcTestTrackedInt) OnRelease(context.Context) error {
	return v.releaseErr
}

func addGCTestPersistable(t *testing.T, cache *dagql.Cache, sessionID, name string, value dagql.Typed) context.Context {
	t.Helper()
	ctx, _ := addGCTestPersistableResult(t, cache, sessionID, name, value)
	return ctx
}

func addGCTestPersistableResult(t *testing.T, cache *dagql.Cache, sessionID, name string, value dagql.Typed) (context.Context, dagql.AnyResult) {
	t.Helper()
	ctx := engine.ContextWithClientMetadata(t.Context(), &engine.ClientMetadata{
		ClientID:  sessionID,
		SessionID: sessionID,
	})
	// The value is a constant of its field.
	frame := &dagql.ResultCall{
		Kind:              dagql.ResultCallKindField,
		Type:              dagql.NewResultCallType(value.Type()),
		Field:             name,
		FollowsFromInputs: true,
	}
	res, err := cache.GetOrInitCall(ctx, sessionID, gcTestTypeResolver{}, &dagql.CallRequest{
		ResultCall:    frame,
		IsPersistable: true,
	}, func(context.Context) (dagql.AnyResult, error) {
		return dagql.NewResultForCall(value, frame)
	})
	require.NoError(t, err)
	return ctx, res
}

func newGCTestCache(t *testing.T) *dagql.Cache {
	t.Helper()
	cache, err := dagql.NewCache(t.Context(), "", nil, nil)
	require.NoError(t, err)
	return cache
}

func TestResolveEngineLocalCachePrunePoliciesUseDefaultPolicyFalse(t *testing.T) {
	dstat := disk.DiskStat{Total: 100 * 1e9}
	defaultPolicy := []dagqlCachePrunePolicy{
		{
			All:           false,
			MaxUsedSpace:  11,
			ReservedSpace: 22,
			MinFreeSpace:  33,
			TargetSpace:   44,
		},
	}

	opts := core.EngineCachePruneOptions{
		UseDefaultPolicy: false,
		MaxUsedSpace:     "3GB",
		ReservedSpace:    "500MB",
		MinFreeSpace:     "10%",
		TargetSpace:      "2GB",
	}

	prunePolicies, err := resolveEngineLocalCachePrunePolicies(defaultPolicy, opts, dstat)
	require.NoError(t, err)
	require.Len(t, prunePolicies, 1)
	require.True(t, prunePolicies[0].All)
	require.Equal(t, mustParseDiskSpace(t, opts.MaxUsedSpace, dstat), prunePolicies[0].MaxUsedSpace)
	require.Equal(t, mustParseDiskSpace(t, opts.ReservedSpace, dstat), prunePolicies[0].ReservedSpace)
	require.Equal(t, mustParseDiskSpace(t, opts.MinFreeSpace, dstat), prunePolicies[0].MinFreeSpace)
	require.Equal(t, mustParseDiskSpace(t, opts.TargetSpace, dstat), prunePolicies[0].TargetSpace)
}

func TestResolveEngineLocalCachePrunePoliciesOverridesReservedAndMinFree(t *testing.T) {
	dstat := disk.DiskStat{Total: 50 * 1e9}
	defaultPolicy := []dagqlCachePrunePolicy{
		{
			All:           false,
			MaxUsedSpace:  100,
			ReservedSpace: 200,
			MinFreeSpace:  300,
			TargetSpace:   400,
		},
		{
			All:           true,
			MaxUsedSpace:  500,
			ReservedSpace: 600,
			MinFreeSpace:  700,
			TargetSpace:   800,
		},
	}
	originalPolicy := cloneDagqlCachePrunePolicies(defaultPolicy)

	opts := core.EngineCachePruneOptions{
		UseDefaultPolicy: true,
		ReservedSpace:    "123MB",
		MinFreeSpace:     "5%",
	}

	prunePolicies, err := resolveEngineLocalCachePrunePolicies(defaultPolicy, opts, dstat)
	require.NoError(t, err)
	require.Len(t, prunePolicies, len(defaultPolicy))

	wantReserved := mustParseDiskSpace(t, opts.ReservedSpace, dstat)
	wantMinFree := mustParseDiskSpace(t, opts.MinFreeSpace, dstat)
	for i := range prunePolicies {
		require.Equal(t, wantReserved, prunePolicies[i].ReservedSpace)
		require.Equal(t, wantMinFree, prunePolicies[i].MinFreeSpace)
		require.Equal(t, defaultPolicy[i].MaxUsedSpace, prunePolicies[i].MaxUsedSpace)
		require.Equal(t, defaultPolicy[i].TargetSpace, prunePolicies[i].TargetSpace)
	}

	// Ensure default policy was not mutated by per-call overrides.
	require.Equal(t, originalPolicy, defaultPolicy)
}

func TestResolveEngineLocalCachePrunePoliciesUsesAvailableSpaceForMinFree(t *testing.T) {
	dstat := disk.DiskStat{
		Total:     100 * 1e9,
		Free:      25 * 1e9,
		Available: 15 * 1e9,
	}
	defaultPolicy := []dagqlCachePrunePolicy{
		{
			All:           true,
			ReservedSpace: 10 * 1e9,
			MaxUsedSpace:  75 * 1e9,
			MinFreeSpace:  20 * 1e9,
		},
	}

	prunePolicies, err := resolveEngineLocalCachePrunePolicies(defaultPolicy, core.EngineCachePruneOptions{
		UseDefaultPolicy: true,
	}, dstat)
	require.NoError(t, err)
	require.Len(t, prunePolicies, 1)
	require.Equal(t, dstat.Available, prunePolicies[0].CurrentFreeSpace)
	require.Less(t, prunePolicies[0].CurrentFreeSpace, prunePolicies[0].MinFreeSpace)
	require.GreaterOrEqual(t, dstat.Free, prunePolicies[0].MinFreeSpace)
}

func TestEngineLocalCachePruneModes(t *testing.T) {
	maximum := int64(100)
	target := int64(50)

	for _, tc := range []struct {
		name         string
		opts         core.EngineCachePruneOptions
		automaticGC  bool
		wantDisk     bool
		wantMetadata bool
	}{
		{name: "no options", wantDisk: true},
		{
			name:     "disk only",
			opts:     core.EngineCachePruneOptions{MaxUsedSpace: "1GB"},
			wantDisk: true,
		},
		{
			name: "metadata only",
			opts: core.EngineCachePruneOptions{
				MaxEstimatedBytes:    &maximum,
				TargetEstimatedBytes: &target,
			},
			wantMetadata: true,
		},
		{
			name: "combined",
			opts: core.EngineCachePruneOptions{
				MaxUsedSpace:         "1GB",
				MaxEstimatedBytes:    &maximum,
				TargetEstimatedBytes: &target,
			},
			wantDisk:     true,
			wantMetadata: true,
		},
		{
			name:         "enabled default policy",
			opts:         core.EngineCachePruneOptions{UseDefaultPolicy: true},
			automaticGC:  true,
			wantDisk:     true,
			wantMetadata: true,
		},
		{
			name:     "disabled default policy",
			opts:     core.EngineCachePruneOptions{UseDefaultPolicy: true},
			wantDisk: true,
		},
		{
			name: "disabled default policy with explicit metadata",
			opts: core.EngineCachePruneOptions{
				UseDefaultPolicy:     true,
				MaxEstimatedBytes:    &maximum,
				TargetEstimatedBytes: &target,
			},
			wantDisk:     true,
			wantMetadata: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			disk, metadata := engineLocalCachePruneModes(tc.opts, tc.automaticGC)
			require.Equal(t, tc.wantDisk, disk)
			require.Equal(t, tc.wantMetadata, metadata)
		})
	}
}

func TestResolveEngineLocalCacheMetadataPruneOptions(t *testing.T) {
	const (
		defaultMaximum = int64(1000)
		defaultTarget  = int64(700)
	)

	maximumOverride := int64(1200)
	targetOverride := int64(600)
	zero := int64(0)
	negative := int64(-1)
	conflictingMaximum := int64(600)
	conflictingTarget := int64(1000)

	for _, tc := range []struct {
		name        string
		opts        core.EngineCachePruneOptions
		wantMaximum int64
		wantTarget  int64
		wantError   string
	}{
		{
			name:        "default policy",
			opts:        core.EngineCachePruneOptions{UseDefaultPolicy: true},
			wantMaximum: defaultMaximum,
			wantTarget:  defaultTarget,
		},
		{
			name:        "maximum only inherits target",
			opts:        core.EngineCachePruneOptions{MaxEstimatedBytes: &maximumOverride},
			wantMaximum: maximumOverride,
			wantTarget:  defaultTarget,
		},
		{
			name:        "target only inherits maximum",
			opts:        core.EngineCachePruneOptions{TargetEstimatedBytes: &targetOverride},
			wantMaximum: defaultMaximum,
			wantTarget:  targetOverride,
		},
		{
			name: "explicit pair overrides defaults",
			opts: core.EngineCachePruneOptions{
				MaxEstimatedBytes:    &maximumOverride,
				TargetEstimatedBytes: &targetOverride,
			},
			wantMaximum: maximumOverride,
			wantTarget:  targetOverride,
		},
		{
			name:      "zero maximum",
			opts:      core.EngineCachePruneOptions{MaxEstimatedBytes: &zero},
			wantError: "maxEstimatedBytes must be positive",
		},
		{
			name:      "zero target",
			opts:      core.EngineCachePruneOptions{TargetEstimatedBytes: &zero},
			wantError: "targetEstimatedBytes must be positive and lower",
		},
		{
			name:      "negative maximum",
			opts:      core.EngineCachePruneOptions{MaxEstimatedBytes: &negative},
			wantError: "maxEstimatedBytes must be positive",
		},
		{
			name:      "negative target",
			opts:      core.EngineCachePruneOptions{TargetEstimatedBytes: &negative},
			wantError: "targetEstimatedBytes must be positive and lower",
		},
		{
			name:      "partial maximum conflicts with inherited target",
			opts:      core.EngineCachePruneOptions{MaxEstimatedBytes: &conflictingMaximum},
			wantError: "targetEstimatedBytes must be positive and lower",
		},
		{
			name:      "partial target conflicts with inherited maximum",
			opts:      core.EngineCachePruneOptions{TargetEstimatedBytes: &conflictingTarget},
			wantError: "targetEstimatedBytes must be positive and lower",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			maximum, target, err := resolveEngineLocalCacheMetadataPruneOptions(
				defaultMaximum,
				defaultTarget,
				tc.opts,
			)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantMaximum, maximum)
			require.Equal(t, tc.wantTarget, target)
		})
	}
}

func TestManualMetadataPruneOnlySkipsDiskAndProtectsRoots(t *testing.T) {
	cache := newGCTestCache(t)
	sizeCalls := &atomic.Int32{}
	activeCtx := addGCTestPersistable(t, cache, "manual-metadata-active", "manualMetadataActive", gcTestTrackedInt{
		Int:       dagql.NewInt(1),
		sizeBytes: 100,
		identity:  "manual-metadata-active",
		sizeCalls: sizeCalls,
	})
	coldCtx := addGCTestPersistable(t, cache, "manual-metadata-cold", "manualMetadataCold", dagql.NewInt(2))
	require.NoError(t, cache.ReleaseSession(coldCtx, "manual-metadata-cold"))
	unpruneableCtx, unpruneable := addGCTestPersistableResult(t, cache, "manual-metadata-unpruneable", "manualMetadataUnpruneable", dagql.NewInt(3))
	require.NoError(t, cache.MakeResultUnpruneable(unpruneableCtx, unpruneable))
	require.NoError(t, cache.ReleaseSession(unpruneableCtx, "manual-metadata-unpruneable"))

	before := cache.MetadataEstimate()
	maximum := before.EstimatedBytes - 1
	target := int64(1)
	srv := &Server{
		rootDir:                        t.TempDir(),
		engineCache:                    cache,
		localCacheGCEnabled:            false,
		dagqlCacheMaxEstimatedBytes:    1000,
		dagqlCacheTargetEstimatedBytes: 700,
	}
	set, err := srv.PruneEngineLocalCacheEntries(t.Context(), core.EngineCachePruneOptions{
		MaxEstimatedBytes:    &maximum,
		TargetEstimatedBytes: &target,
	})
	require.NoError(t, err)
	require.Zero(t, set.EntryCount)
	require.Zero(t, sizeCalls.Load(), "metadata-only pruning must not measure physical disk usage")
	require.Equal(t, 2, cache.EntryStats().RetainedCalls, "active and unpruneable roots must survive while the cold root is removed")
	require.Less(t, cache.MetadataEstimate().EstimatedBytes, before.EstimatedBytes)
	require.NoError(t, cache.ReleaseSession(activeCtx, "manual-metadata-active"))
}

func TestManualMetadataPruneBelowMaximumIsNoOp(t *testing.T) {
	cache := newGCTestCache(t)
	sizeCalls := &atomic.Int32{}
	ctx := addGCTestPersistable(t, cache, "manual-metadata-below-maximum", "manualMetadataBelowMaximum", gcTestTrackedInt{
		Int:       dagql.NewInt(1),
		sizeBytes: 100,
		identity:  "manual-metadata-below-maximum",
		sizeCalls: sizeCalls,
	})
	require.NoError(t, cache.ReleaseSession(ctx, "manual-metadata-below-maximum"))

	before := cache.MetadataEstimate()
	target := int64(1)
	srv := &Server{rootDir: t.TempDir(), engineCache: cache}
	// A maximum that the estimate is under, but within the room that the results'
	// structures could still fill, makes the pass visit the results to charge
	// them. It removes nothing, and the estimate stays what it was, as the visit
	// finds the results have made no structures; the second pass visits, and so
	// records the time of its visit. The first maximum is far above the estimate:
	// four kilobytes for each result are several times all that a result could be
	// charged for its structures and their parts (dagql tests the boundary itself).
	for _, nearer := range []bool{false, true} {
		maximum := before.EstimatedBytes + 1
		if !nearer {
			maximum += int64(before.ResultCount) * 4096
		}
		set, err := srv.PruneEngineLocalCacheEntries(t.Context(), core.EngineCachePruneOptions{
			MaxEstimatedBytes:    &maximum,
			TargetEstimatedBytes: &target,
		})
		require.NoError(t, err)
		require.Zero(t, set.EntryCount)
		require.Zero(t, sizeCalls.Load(), "metadata-only pruning must not measure physical disk usage")
		require.Equal(t, 1, cache.EntryStats().RetainedCalls, "an estimate below the maximum must not be pruned toward the target")
		after := cache.MetadataEstimate()
		if !nearer {
			require.Equal(t, before, after, "an estimate that no structures could put over the maximum is not visited")
		}
		after.StateRefreshedUnixNano = 0
		require.Equal(t, before, after)
	}
}

func TestManualCombinedDiskAndMetadataPrune(t *testing.T) {
	cache := newGCTestCache(t)
	sizeCalls := &atomic.Int32{}
	diskCtx := addGCTestPersistable(t, cache, "manual-combined-disk", "manualCombinedDisk", gcTestTrackedInt{
		Int:       dagql.NewInt(1),
		sizeBytes: 100,
		identity:  "manual-combined-disk",
		sizeCalls: sizeCalls,
	})
	require.NoError(t, cache.ReleaseSession(diskCtx, "manual-combined-disk"))
	metadataCtx := addGCTestPersistable(t, cache, "manual-combined-metadata", "manualCombinedMetadata", dagql.NewInt(2))
	require.NoError(t, cache.ReleaseSession(metadataCtx, "manual-combined-metadata"))

	maximum := int64(2)
	target := int64(1)
	srv := &Server{rootDir: t.TempDir(), engineCache: cache}
	set, err := srv.PruneEngineLocalCacheEntries(t.Context(), core.EngineCachePruneOptions{
		MaxUsedSpace:         "1",
		TargetSpace:          "1",
		MaxEstimatedBytes:    &maximum,
		TargetEstimatedBytes: &target,
	})
	require.NoError(t, err)
	require.Equal(t, 1, set.EntryCount, "the detailed response contains only the disk-stage removal")
	require.Greater(t, sizeCalls.Load(), int32(0), "the combined request must run the disk stage")
	// The disk report contains the physically sized root while no roots remain,
	// proving that disk pruning ran before structural pruning removed the
	// zero-disk root left behind by the disk stage.
	require.Zero(t, cache.EntryStats().RetainedCalls, "both stages must complete before the manual call returns")
}

func TestManualUseDefaultPolicyIncludesMetadata(t *testing.T) {
	cache := newGCTestCache(t)
	ctx := addGCTestPersistable(t, cache, "manual-default-metadata", "manualDefaultMetadata", dagql.NewInt(1))
	require.NoError(t, cache.ReleaseSession(ctx, "manual-default-metadata"))

	srv := &Server{
		rootDir:                        t.TempDir(),
		engineCache:                    cache,
		workerGCPolicies:               []dagqlCachePrunePolicy{{All: true, MaxUsedSpace: 1 << 40}},
		localCacheGCEnabled:            true,
		dagqlCacheMaxEstimatedBytes:    2,
		dagqlCacheTargetEstimatedBytes: 1,
	}
	_, err := srv.PruneEngineLocalCacheEntries(t.Context(), core.EngineCachePruneOptions{UseDefaultPolicy: true})
	require.NoError(t, err)
	require.Zero(t, cache.EntryStats().RetainedCalls, "configured structural pruning must occur in the same manual call")
}

func TestManualNoOptionPrunePreservesDiskPruneAll(t *testing.T) {
	cache := newGCTestCache(t)
	sizeCalls := &atomic.Int32{}
	ctx := addGCTestPersistable(t, cache, "manual-no-options", "manualNoOptions", gcTestTrackedInt{
		Int:       dagql.NewInt(1),
		sizeBytes: 100,
		identity:  "manual-no-options",
		sizeCalls: sizeCalls,
	})
	require.NoError(t, cache.ReleaseSession(ctx, "manual-no-options"))

	srv := &Server{rootDir: t.TempDir(), engineCache: cache}
	set, err := srv.PruneEngineLocalCacheEntries(t.Context(), core.EngineCachePruneOptions{})
	require.NoError(t, err)
	require.Equal(t, 1, set.EntryCount)
	require.Greater(t, sizeCalls.Load(), int32(0))
	require.Zero(t, cache.EntryStats().RetainedCalls)
}

func TestManualMetadataPruneCancellationAndReleaseError(t *testing.T) {
	t.Run("cancellation", func(t *testing.T) {
		cache := newGCTestCache(t)
		ctx := addGCTestPersistable(t, cache, "manual-metadata-canceled", "manualMetadataCanceled", dagql.NewInt(1))
		require.NoError(t, cache.ReleaseSession(ctx, "manual-metadata-canceled"))
		maximum := cache.MetadataEstimate().EstimatedBytes - 1
		target := int64(1)
		canceled, cancel := context.WithCancel(t.Context())
		cancel()

		srv := &Server{rootDir: t.TempDir(), engineCache: cache}
		_, err := srv.PruneEngineLocalCacheEntries(canceled, core.EngineCachePruneOptions{
			MaxEstimatedBytes:    &maximum,
			TargetEstimatedBytes: &target,
		})
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, 1, cache.EntryStats().RetainedCalls)
	})

	t.Run("release error", func(t *testing.T) {
		cache := newGCTestCache(t)
		releaseErr := errors.New("manual metadata release failed")
		ctx := addGCTestPersistable(t, cache, "manual-metadata-release-error", "manualMetadataReleaseError", gcTestTrackedInt{
			Int:        dagql.NewInt(1),
			identity:   "manual-metadata-release-error",
			releaseErr: releaseErr,
		})
		require.NoError(t, cache.ReleaseSession(ctx, "manual-metadata-release-error"))
		maximum := cache.MetadataEstimate().EstimatedBytes - 1
		target := int64(1)

		srv := &Server{rootDir: t.TempDir(), engineCache: cache}
		_, err := srv.PruneEngineLocalCacheEntries(t.Context(), core.EngineCachePruneOptions{
			MaxEstimatedBytes:    &maximum,
			TargetEstimatedBytes: &target,
		})
		require.ErrorIs(t, err, releaseErr)
		require.Zero(t, cache.EntryStats().RetainedCalls, "the underlying release error must be returned after the root is cut")
	})
}

func TestManualCombinedPruneValidatesBeforeMutation(t *testing.T) {
	t.Run("disk options before metadata mutation", func(t *testing.T) {
		cache := newGCTestCache(t)
		ctx := addGCTestPersistable(t, cache, "manual-combined-invalid-disk", "manualCombinedInvalidDisk", dagql.NewInt(1))
		require.NoError(t, cache.ReleaseSession(ctx, "manual-combined-invalid-disk"))
		maximum := cache.MetadataEstimate().EstimatedBytes - 1
		target := int64(1)

		srv := &Server{rootDir: t.TempDir(), engineCache: cache}
		_, err := srv.PruneEngineLocalCacheEntries(t.Context(), core.EngineCachePruneOptions{
			MaxUsedSpace:         "not-a-size",
			MaxEstimatedBytes:    &maximum,
			TargetEstimatedBytes: &target,
		})
		require.ErrorContains(t, err, "invalid maxUsedSpace value")
		require.Equal(t, 1, cache.EntryStats().RetainedCalls, "neither stage may mutate before the complete request validates")
	})

	t.Run("metadata options before disk mutation", func(t *testing.T) {
		cache := newGCTestCache(t)
		sizeCalls := &atomic.Int32{}
		ctx := addGCTestPersistable(t, cache, "manual-combined-invalid-metadata", "manualCombinedInvalidMetadata", gcTestTrackedInt{
			Int:       dagql.NewInt(1),
			sizeBytes: 100,
			identity:  "manual-combined-invalid-metadata",
			sizeCalls: sizeCalls,
		})
		require.NoError(t, cache.ReleaseSession(ctx, "manual-combined-invalid-metadata"))
		maximum := int64(0)
		target := int64(1)

		srv := &Server{rootDir: t.TempDir(), engineCache: cache}
		_, err := srv.PruneEngineLocalCacheEntries(t.Context(), core.EngineCachePruneOptions{
			MaxUsedSpace:         "1",
			TargetSpace:          "1",
			MaxEstimatedBytes:    &maximum,
			TargetEstimatedBytes: &target,
		})
		require.ErrorContains(t, err, "maxEstimatedBytes must be positive")
		require.Zero(t, sizeCalls.Load(), "disk pruning must not measure physical usage before metadata options validate")
		require.Equal(t, 1, cache.EntryStats().RetainedCalls, "neither stage may mutate before the complete request validates")
	})
}

func TestLocalCacheDiskPressureGCNeeded(t *testing.T) {
	dstat := disk.DiskStat{Available: 100}

	require.False(t, localCacheDiskPressureGCNeeded(nil, dstat))
	require.False(t, localCacheDiskPressureGCNeeded([]dagqlCachePrunePolicy{
		{MinFreeSpace: 100},
	}, dstat))
	require.True(t, localCacheDiskPressureGCNeeded([]dagqlCachePrunePolicy{
		{MinFreeSpace: 101},
	}, dstat))
	require.True(t, localCacheDiskPressureGCNeeded([]dagqlCachePrunePolicy{
		{MinFreeSpace: 0},
		{MinFreeSpace: 101},
	}, dstat))
	require.False(t, localCacheDiskPressureGCNeeded([]dagqlCachePrunePolicy{
		{MaxUsedSpace: 1},
	}, dstat))
}

func TestResolveDagqlCacheGCConfig(t *testing.T) {
	t.Parallel()

	enabled, maximum, target, err := resolveDagqlCacheGCConfig(config.GCConfig{}, bkconfig.GCConfig{}, 0)
	require.NoError(t, err)
	require.True(t, enabled)
	require.Equal(t, int64(4<<30), maximum)
	require.Equal(t, int64(3<<30), target)

	enabled, maximum, target, err = resolveDagqlCacheGCConfig(config.GCConfig{
		DagqlCache: config.DagqlCacheGCConfig{
			MaxEstimatedBytes:    1000,
			TargetEstimatedBytes: 700,
		},
	}, bkconfig.GCConfig{}, 0)
	require.NoError(t, err)
	require.True(t, enabled)
	require.Equal(t, int64(1000), maximum)
	require.Equal(t, int64(700), target)

	disabled := false
	enabled, _, _, err = resolveDagqlCacheGCConfig(config.GCConfig{Enabled: &disabled}, bkconfig.GCConfig{}, 0)
	require.NoError(t, err)
	require.False(t, enabled)

	enabled, maximum, target, err = resolveDagqlCacheGCConfig(config.GCConfig{
		DagqlCache: config.DagqlCacheGCConfig{MaxEstimatedBytes: -1},
	}, bkconfig.GCConfig{}, 0)
	require.ErrorContains(t, err, "maxEstimatedBytes must be positive")
	require.ErrorContains(t, err, "resolved maxEstimatedBytes=-1, targetEstimatedBytes=3221225472")
	require.False(t, enabled)
	require.Zero(t, maximum)
	require.Zero(t, target)

	enabled, maximum, target, err = resolveDagqlCacheGCConfig(config.GCConfig{
		DagqlCache: config.DagqlCacheGCConfig{MaxEstimatedBytes: 100, TargetEstimatedBytes: 100},
	}, bkconfig.GCConfig{}, 0)
	require.ErrorContains(t, err, "targetEstimatedBytes must be positive and lower")
	require.ErrorContains(t, err, "resolved maxEstimatedBytes=100, targetEstimatedBytes=100")
	require.False(t, enabled)
	require.Zero(t, maximum)
	require.Zero(t, target)

	enabled, maximum, target, err = resolveDagqlCacheGCConfig(config.GCConfig{
		DagqlCache: config.DagqlCacheGCConfig{MaxEstimatedBytes: 2 << 30},
	}, bkconfig.GCConfig{}, 0)
	require.ErrorContains(t, err, "targetEstimatedBytes must be positive and lower")
	require.ErrorContains(t, err, "resolved maxEstimatedBytes=2147483648, targetEstimatedBytes=3221225472")
	require.False(t, enabled)
	require.Zero(t, maximum)
	require.Zero(t, target)
}

func TestGCLockedPrunesMetadataWithoutWorkerDiskPolicies(t *testing.T) {
	t.Parallel()

	cache := newGCTestCache(t)
	ctx := addGCTestPersistable(t, cache, "metadata-no-disk-policies", "metadataNoDiskPolicies", dagql.NewInt(1))
	require.NoError(t, cache.ReleaseSession(ctx, "metadata-no-disk-policies"))
	estimate := cache.MetadataEstimate()

	srv := &Server{
		rootDir:                        t.TempDir(),
		engineCache:                    cache,
		localCacheGCEnabled:            true,
		dagqlCacheMaxEstimatedBytes:    estimate.EstimatedBytes - 1,
		dagqlCacheTargetEstimatedBytes: 1,
	}
	require.NoError(t, srv.gcLocked(t.Context(), localCacheGCScheduled))
	require.Zero(t, cache.EntryStats().RetainedCalls)
}

// withoutGraphMapLengths is the estimate without the length of each map of the
// graph and the keys deleted from it, which the estimate reports and does not
// charge. A cache that was restored holds them differently from the one it was
// saved from: its maps are not the same lengths, though it holds the same
// results and is charged the same bytes.
func withoutGraphMapLengths(e dagql.CacheMetadataEstimate) dagql.CacheMetadataEstimate {
	e.GraphMapEntries = [dagql.GraphMapCount]int64{}
	e.GraphMapRemoved = [dagql.GraphMapCount]int64{}
	return e
}

func TestScheduledGCTrimsImportedMetadataWithoutPersistenceReset(t *testing.T) {
	t.Parallel()

	dbPath := filepath.Join(t.TempDir(), "dagql-cache.db")
	cacheBeforeRestart, err := dagql.NewCache(t.Context(), dbPath, nil, nil)
	require.NoError(t, err)
	for i := range 4 {
		ctx := addGCTestPersistable(
			t,
			cacheBeforeRestart,
			"metadata-restart",
			fmt.Sprintf("metadataRestart%d", i),
			dagql.NewInt(i),
		)
		if i == 3 {
			require.NoError(t, cacheBeforeRestart.ReleaseSession(ctx, "metadata-restart"))
		}
	}
	beforeRestart := cacheBeforeRestart.MetadataEstimate()
	require.Equal(t, 4, cacheBeforeRestart.EntryStats().RetainedCalls)
	require.NoError(t, cacheBeforeRestart.Close(t.Context()))

	cacheAfterRestart, err := dagql.NewCache(t.Context(), dbPath, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cacheAfterRestart.Close(context.Background())) })
	require.Equal(t, dagql.CachePersistenceResetNone, cacheAfterRestart.PersistenceResetReason())
	require.Equal(t, withoutGraphMapLengths(beforeRestart), withoutGraphMapLengths(cacheAfterRestart.MetadataEstimate()))
	require.Equal(t, 4, cacheAfterRestart.EntryStats().RetainedCalls)

	// NewServer schedules this exact callback one second after startup. Calling
	// it directly keeps this composition test deterministic while covering the
	// imported current-schema graph and scheduled structural pass together.
	srv := &Server{
		rootDir:                        t.TempDir(),
		engineCache:                    cacheAfterRestart,
		localCacheGCEnabled:            true,
		dagqlCacheMaxEstimatedBytes:    beforeRestart.EstimatedBytes - 1,
		dagqlCacheTargetEstimatedBytes: 1,
	}
	srv.gc()
	require.Zero(t, cacheAfterRestart.EntryStats().RetainedCalls)
	require.Less(t, cacheAfterRestart.MetadataEstimate().EstimatedBytes, beforeRestart.EstimatedBytes)
}

func TestGCLockedDiskStatFailureDoesNotSuppressMetadataPrune(t *testing.T) {
	t.Parallel()

	cache := newGCTestCache(t)
	ctx := addGCTestPersistable(t, cache, "metadata-disk-stat-error", "metadataDiskStatError", dagql.NewInt(1))
	require.NoError(t, cache.ReleaseSession(ctx, "metadata-disk-stat-error"))
	estimate := cache.MetadataEstimate()

	srv := &Server{
		rootDir:                        "/path/that/does/not/exist/dagger-metadata-prune-test",
		engineCache:                    cache,
		workerGCPolicies:               []dagqlCachePrunePolicy{{All: true}},
		localCacheGCEnabled:            true,
		dagqlCacheMaxEstimatedBytes:    estimate.EstimatedBytes - 1,
		dagqlCacheTargetEstimatedBytes: 1,
	}
	err := srv.gcLocked(t.Context(), localCacheGCScheduled)
	require.ErrorContains(t, err, "get disk stats for gc")
	require.Zero(t, cache.EntryStats().RetainedCalls)
}

func TestLocalCachePressureCheckUsesMetadataWhenDiskStatFails(t *testing.T) {
	t.Parallel()

	cache := newGCTestCache(t)
	ctx := addGCTestPersistable(t, cache, "metadata-pressure-check", "metadataPressureCheck", dagql.NewInt(1))
	t.Cleanup(func() { require.NoError(t, cache.ReleaseSession(ctx, "metadata-pressure-check")) })
	estimate := cache.MetadataEstimate()
	srv := &Server{
		rootDir:                        "/path/that/does/not/exist/dagger-metadata-pressure-test",
		engineCache:                    cache,
		workerGCPolicies:               []dagqlCachePrunePolicy{{MinFreeSpace: 1}},
		localCacheGCEnabled:            true,
		dagqlCacheMaxEstimatedBytes:    estimate.EstimatedBytes - 1,
		dagqlCacheTargetEstimatedBytes: 1,
	}
	require.True(t, srv.localCachePressureGCNeeded(t.Context()))

	srv.metadataPruneMonitorBlocked.Store(true)
	require.False(t, srv.localCachePressureGCNeeded(t.Context()))
}

func TestMetadataPruneMonitorBlockOutcome(t *testing.T) {
	t.Parallel()

	srv := &Server{dagqlCacheMaxEstimatedBytes: 100}

	srv.updateMetadataPruneMonitorBlocked(localCacheGCMonitor, dagql.CacheMetadataPruneReport{
		Triggered:  true,
		AfterPrune: dagql.CacheMetadataEstimate{EstimatedBytes: 101},
	})
	require.True(t, srv.metadataPruneMonitorBlocked.Load())

	// Compact-only recovery ends at the maximum and clears rather than blocks.
	srv.updateMetadataPruneMonitorBlocked(localCacheGCMonitor, dagql.CacheMetadataPruneReport{
		Triggered:  true,
		AfterPrune: dagql.CacheMetadataEstimate{EstimatedBytes: 100},
	})
	require.False(t, srv.metadataPruneMonitorBlocked.Load())

	srv.metadataPruneMonitorBlocked.Store(true)
	srv.updateMetadataPruneMonitorBlocked(localCacheGCMonitor, dagql.CacheMetadataPruneReport{
		Triggered:                 true,
		RemovedPersistedRootCount: 1,
		AfterPrune:                dagql.CacheMetadataEstimate{EstimatedBytes: 101},
	})
	require.False(t, srv.metadataPruneMonitorBlocked.Load())

	// Non-monitor passes never introduce the monitor-only block.
	srv.updateMetadataPruneMonitorBlocked(localCacheGCScheduled, dagql.CacheMetadataPruneReport{
		Triggered:  true,
		AfterPrune: dagql.CacheMetadataEstimate{EstimatedBytes: 101},
	})
	require.False(t, srv.metadataPruneMonitorBlocked.Load())
}

func TestMonitorMetadataPruneBlocksAfterProtectedNoProgress(t *testing.T) {
	t.Parallel()

	cache := newGCTestCache(t)
	activeCtx := addGCTestPersistable(t, cache, "metadata-protected", "metadataProtected", dagql.NewInt(1))
	estimate := cache.MetadataEstimate()
	srv := &Server{
		rootDir:                        t.TempDir(),
		engineCache:                    cache,
		localCacheGCEnabled:            true,
		dagqlCacheMaxEstimatedBytes:    estimate.EstimatedBytes - 1,
		dagqlCacheTargetEstimatedBytes: 1,
	}

	require.NoError(t, srv.gcLocked(t.Context(), localCacheGCMonitor))
	require.True(t, srv.metadataPruneMonitorBlocked.Load())

	coldCtx := addGCTestPersistable(t, cache, "metadata-later-cold", "metadataLaterCold", dagql.NewInt(2))
	require.NoError(t, cache.ReleaseSession(coldCtx, "metadata-later-cold"))
	require.Greater(t, cache.MetadataEstimate().EstimatedBytes, srv.dagqlCacheMaxEstimatedBytes)
	require.NoError(t, srv.gcLocked(t.Context(), localCacheGCMonitor))
	require.Equal(t, 2, cache.EntryStats().RetainedCalls, "blocked monitor stage must be skipped despite an over-maximum cold root")

	require.NoError(t, cache.ReleaseSession(activeCtx, "metadata-protected"))
	require.NoError(t, srv.gcLocked(t.Context(), localCacheGCScheduled))
	require.Zero(t, cache.EntryStats().RetainedCalls)
}

func TestMetadataPruneMonitorBlockSuppressesOnlyStructuralStage(t *testing.T) {
	t.Parallel()

	cache := newGCTestCache(t)
	activeCtx := addGCTestPersistable(t, cache, "metadata-active", "metadataActive", dagql.NewInt(1))
	coldCtx := addGCTestPersistable(t, cache, "metadata-disk-prunable", "metadataDiskPrunable", gcTestSizedInt{
		Int:       dagql.NewInt(2),
		sizeBytes: 100,
		identity:  "metadata-disk-prunable",
	})
	require.NoError(t, cache.ReleaseSession(coldCtx, "metadata-disk-prunable"))

	srv := &Server{
		rootDir:                        t.TempDir(),
		engineCache:                    cache,
		workerGCPolicies:               []dagqlCachePrunePolicy{{All: true, MaxUsedSpace: 1}},
		localCacheGCEnabled:            true,
		dagqlCacheMaxEstimatedBytes:    2,
		dagqlCacheTargetEstimatedBytes: 1,
	}
	srv.metadataPruneMonitorBlocked.Store(true)
	require.NoError(t, srv.gcLocked(t.Context(), localCacheGCMonitor))
	// Disk pruning still removed its cold persisted root. The active metadata
	// root remains, and the over-maximum structural stage stayed blocked.
	require.Equal(t, 1, cache.EntryStats().RetainedCalls)
	require.True(t, srv.metadataPruneMonitorBlocked.Load())
	require.NoError(t, cache.ReleaseSession(activeCtx, "metadata-active"))
}

func TestLifecycleGCIgnoresMetadataPruneBlock(t *testing.T) {
	cache := newGCTestCache(t)
	ctx := addGCTestPersistable(t, cache, "metadata-lifecycle", "metadataLifecycle", dagql.NewInt(1))
	require.NoError(t, cache.ReleaseSession(ctx, "metadata-lifecycle"))
	estimate := cache.MetadataEstimate()
	srv := &Server{
		rootDir:                        t.TempDir(),
		engineCache:                    cache,
		localCacheGCEnabled:            true,
		dagqlCacheMaxEstimatedBytes:    estimate.EstimatedBytes - 1,
		dagqlCacheTargetEstimatedBytes: 1,
	}
	srv.metadataPruneMonitorBlocked.Store(true)
	require.NoError(t, srv.gcLocked(t.Context(), localCacheGCScheduled))
	require.Zero(t, cache.EntryStats().RetainedCalls)
	require.False(t, srv.metadataPruneMonitorBlocked.Load())
}

func TestGCSessionCompletionClearsMetadataPruneBlock(t *testing.T) {
	t.Parallel()

	cache := newGCTestCache(t)
	ctx := addGCTestPersistable(t, cache, "metadata-session-complete", "metadataSessionComplete", dagql.NewInt(1))
	require.NoError(t, cache.ReleaseSession(ctx, "metadata-session-complete"))
	estimate := cache.MetadataEstimate()
	srv := &Server{
		rootDir:                        t.TempDir(),
		engineCache:                    cache,
		localCacheGCEnabled:            true,
		dagqlCacheMaxEstimatedBytes:    estimate.EstimatedBytes - 1,
		dagqlCacheTargetEstimatedBytes: 1,
	}
	srv.metadataPruneMonitorBlocked.Store(true)
	srv.gcAfterSessionCompletion()
	require.False(t, srv.metadataPruneMonitorBlocked.Load())
	require.Zero(t, cache.EntryStats().RetainedCalls)
}

// newGCSessionTestServer is a server whose post-session pass has a released
// entry to prune, and whose ledger has seen session sess-a of client a end.
// With remote, the remote cache is attached, with a bound that doesn't pass
// during the test, so the engine is settling.
func newGCSessionTestServer(t *testing.T, remote bool) (*Server, *dagql.Cache) {
	t.Helper()
	cache := newGCTestCache(t)
	ctx := addGCTestPersistable(t, cache, "gc-session-complete", "gcSessionComplete", dagql.NewInt(1))
	require.NoError(t, cache.ReleaseSession(ctx, "gc-session-complete"))
	estimate := cache.MetadataEstimate()
	srv := &Server{
		rootDir:                        t.TempDir(),
		engineCache:                    cache,
		localCacheGCEnabled:            true,
		dagqlCacheMaxEstimatedBytes:    estimate.EstimatedBytes - 1,
		dagqlCacheTargetEstimatedBytes: 1,
	}
	if remote {
		srv.sessionLedger.attachRemote(func() int { return 0 }, func() {}, func() {})
		srv.sessionLedger.remote.bound = time.Hour
	}
	srv.sessionLedger.sessionStarted("sess-a", "a", "")
	srv.sessionLedger.sessionEnded("sess-a", "a", "", true)
	require.NotZero(t, cache.EntryStats().RetainedCalls)
	return srv, cache
}

// With the remote cache, the pass after a session ends waits while the
// engine settles: the stop's last exports build their layers then, and a
// collection holds the locks those builds need. It runs once the settle ends,
// whichever way it ends.
func TestGCSessionCompletionWaitsForTheSettle(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		end  func(l *sessionLedger)
	}{
		{"settled", func(l *sessionLedger) {
			l.settledFor(1, []protocol.SettleSession{{ID: "sess-a", Marker: true}})
		}},
		{"timed out", func(l *sessionLedger) { l.settleTimedOut(l.remote, 1) }},
		{"a session started", func(l *sessionLedger) { l.sessionStarted("sess-b", "b", "") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv, cache := newGCSessionTestServer(t, true)
			done := make(chan struct{})
			go func() {
				defer close(done)
				srv.gcAfterSessionCompletion()
			}()
			select {
			case <-done:
				t.Fatal("the pass ran while the engine was settling")
			case <-time.After(100 * time.Millisecond):
			}
			require.NotZero(t, cache.EntryStats().RetainedCalls, "nothing pruned while settling")

			tc.end(&srv.sessionLedger)
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the pass didn't run once the settle ended")
			}
			require.Zero(t, cache.EntryStats().RetainedCalls)
		})
	}
}

// The pass runs at once when there's no settle to wait for: on an engine
// without the remote cache, and on one that has already settled.
func TestGCSessionCompletionRunsAtOnceWithoutASettle(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		remote bool
	}{
		{"without the remote cache", false},
		{"already settled", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv, cache := newGCSessionTestServer(t, tc.remote)
			if tc.remote {
				srv.sessionLedger.settledFor(1, []protocol.SettleSession{{ID: "sess-a", Marker: true}})
			}
			srv.gcAfterSessionCompletion()
			require.Zero(t, cache.EntryStats().RetainedCalls)
		})
	}
}

func TestExplicitPruneClearsMetadataPruneBlock(t *testing.T) {
	t.Parallel()

	srv := &Server{rootDir: t.TempDir(), engineCache: newGCTestCache(t)}
	srv.metadataPruneMonitorBlocked.Store(true)
	_, err := srv.PruneEngineLocalCacheEntries(t.Context(), core.EngineCachePruneOptions{})
	require.NoError(t, err)
	require.False(t, srv.metadataPruneMonitorBlocked.Load())
}

func TestCanceledMonitorMetadataPruneDoesNotSetBlock(t *testing.T) {
	t.Parallel()

	cache := newGCTestCache(t)
	ctx := addGCTestPersistable(t, cache, "metadata-canceled", "metadataCanceled", dagql.NewInt(1))
	t.Cleanup(func() { require.NoError(t, cache.ReleaseSession(ctx, "metadata-canceled")) })
	estimate := cache.MetadataEstimate()
	srv := &Server{
		engineCache:                    cache,
		localCacheGCEnabled:            true,
		dagqlCacheMaxEstimatedBytes:    estimate.EstimatedBytes - 1,
		dagqlCacheTargetEstimatedBytes: 1,
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	err := srv.gcLocked(canceled, localCacheGCMonitor)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, srv.metadataPruneMonitorBlocked.Load())
}

func TestResolveEngineLocalCachePrunePoliciesInvalidSpaceValue(t *testing.T) {
	dstat := disk.DiskStat{Total: 100 * 1e9}

	_, err := resolveEngineLocalCachePrunePolicies(nil, core.EngineCachePruneOptions{
		UseDefaultPolicy: false,
		ReservedSpace:    "not-a-size",
	}, dstat)
	require.Error(t, err)
	require.ErrorContains(t, err, "invalid reservedSpace value")
}

func TestGetDagqlGCPolicyFromConfiguredPolicies(t *testing.T) {
	cfg := config.Config{
		GC: config.GCConfig{
			Policies: []config.GCPolicy{
				{
					All:          true,
					Filters:      []string{"type==source.local", "id==abc"},
					KeepDuration: config.Duration{Duration: 2 * time.Hour},
					GCSpace: config.GCSpace{
						ReservedSpace: config.DiskSpace{Bytes: 100},
						MaxUsedSpace:  config.DiskSpace{Bytes: 1000},
						MinFreeSpace:  config.DiskSpace{Bytes: 200},
						SweepSize:     config.DiskSpace{Bytes: 300},
					},
				},
			},
		},
	}

	policies := getDagqlGCPolicy(cfg, bkconfig.GCConfig{}, t.TempDir())
	require.Len(t, policies, 1)
	require.Equal(t, dagqlCachePrunePolicy{
		All:           true,
		Filters:       []string{"type==source.local", "id==abc"},
		KeepDuration:  2 * time.Hour,
		ReservedSpace: 100,
		MaxUsedSpace:  1000,
		MinFreeSpace:  200,
		TargetSpace:   700,
	}, policies[0])
}

func TestGetDagqlGCPolicyFallsBackToBuildkitGCPolicy(t *testing.T) {
	bkcfg := bkconfig.GCConfig{
		GCPolicy: []bkconfig.GCPolicy{
			{
				All:          true,
				Filters:      []string{"type==source.git.checkout"},
				KeepDuration: bkconfig.Duration{Duration: 3 * time.Hour},
				ReservedSpace: bkconfig.DiskSpace{
					Bytes: 400,
				},
				MaxUsedSpace: bkconfig.DiskSpace{
					Bytes: 500,
				},
				MinFreeSpace: bkconfig.DiskSpace{
					Bytes: 200,
				},
			},
		},
	}

	policies := getDagqlGCPolicy(config.Config{}, bkcfg, t.TempDir())
	require.Len(t, policies, 1)
	require.Equal(t, dagqlCachePrunePolicy{
		All:           true,
		Filters:       []string{"type==source.git.checkout"},
		KeepDuration:  3 * time.Hour,
		ReservedSpace: 400,
		MaxUsedSpace:  500,
		MinFreeSpace:  200,
		TargetSpace:   0,
	}, policies[0])
}

func TestGetDagqlGCPolicyDefaultPolicies(t *testing.T) {
	cfg := config.Config{
		GC: config.GCConfig{
			GCSpace: config.GCSpace{
				ReservedSpace: config.DiskSpace{Bytes: 100},
				MaxUsedSpace:  config.DiskSpace{Bytes: 1000},
				MinFreeSpace:  config.DiskSpace{Bytes: 200},
			},
		},
	}

	policies := getDagqlGCPolicy(cfg, bkconfig.GCConfig{}, t.TempDir())
	require.Equal(t, []dagqlCachePrunePolicy{
		{
			Filters:      []string{"type==source.local,type==exec.cachemount,type==source.git.checkout"},
			KeepDuration: 48 * time.Hour,
			MaxUsedSpace: 512 * 1e6,
		},
		{
			KeepDuration:  60 * 24 * time.Hour,
			ReservedSpace: 100,
			MaxUsedSpace:  1000,
			MinFreeSpace:  200,
		},
		{
			All:           true,
			ReservedSpace: 100,
			MaxUsedSpace:  1000,
			MinFreeSpace:  200,
		},
	}, policies)
}

func mustParseDiskSpace(t *testing.T, value string, dstat disk.DiskStat) int64 {
	t.Helper()
	var parsed bkconfig.DiskSpace
	require.NoError(t, parsed.UnmarshalText([]byte(value)))
	return parsed.AsBytes(dstat)
}

// countMemoryReturns makes srv count its returns of freed memory to the
// operating system instead of making them.
func countMemoryReturns(srv *Server) *atomic.Int32 {
	var returns atomic.Int32
	srv.memoryReturner.free = func() { returns.Add(1) }
	return &returns
}

// newMetadataPressureServer is a server over a cache with coldRoots released
// persisted roots and, if hold, one root a running session holds. The server's
// maximum is a byte under the cache's estimate, so a pass is triggered, and
// its target is 1.
func newMetadataPressureServer(t *testing.T, coldRoots int, hold bool) (*Server, *dagql.Cache) {
	t.Helper()
	cache := newGCTestCache(t)
	if hold {
		heldCtx := addGCTestPersistable(t, cache, "pressure-held", "pressureHeld", dagql.NewInt(0))
		t.Cleanup(func() { require.NoError(t, cache.ReleaseSession(heldCtx, "pressure-held")) })
	}
	for i := range coldRoots {
		session := fmt.Sprintf("pressure-cold-%d", i)
		ctx := addGCTestPersistable(t, cache, session, fmt.Sprintf("pressureCold%d", i), dagql.NewInt(i+1))
		require.NoError(t, cache.ReleaseSession(ctx, session))
	}
	return &Server{
		rootDir:                        t.TempDir(),
		engineCache:                    cache,
		localCacheGCEnabled:            true,
		dagqlCacheMaxEstimatedBytes:    cache.MetadataEstimate().EstimatedBytes - 1,
		dagqlCacheTargetEstimatedBytes: 1,
	}, cache
}

// What a running session holds is in the estimate but can't be removed. When
// the roots a pass could remove are under the maximum, the pass removes none
// of them, returns no memory, and blocks the monitor until a session ends.
func TestAutomaticMetadataPruneLeavesColdRootsThatFitUnderTheMaximum(t *testing.T) {
	t.Parallel()

	srv, cache := newMetadataPressureServer(t, 4, true)
	returns := countMemoryReturns(srv)

	require.NoError(t, srv.gcLocked(t.Context(), localCacheGCMonitor))
	require.Equal(t, 5, cache.EntryStats().RetainedCalls, "the cold roots fit under the maximum, and must stay")
	require.True(t, srv.metadataPruneMonitorBlocked.Load())
	require.Zero(t, returns.Load())

	// The post-session pass runs the same rule, and finds the same.
	require.NoError(t, srv.gcLocked(t.Context(), localCacheGCScheduled))
	require.Equal(t, 5, cache.EntryStats().RetainedCalls)
	require.Zero(t, returns.Load())
}

// The same server with its maximum under what the cold roots alone weigh
// prunes them, down to the target, and leaves the root a session holds.
func TestAutomaticMetadataPruneRemovesColdRootsOverTheMaximumAndReturnsMemory(t *testing.T) {
	t.Parallel()

	srv, cache := newMetadataPressureServer(t, 4, true)
	returns := countMemoryReturns(srv)
	// Under what the cold roots weigh, and over the target of 1.
	srv.dagqlCacheMaxEstimatedBytes = 2

	require.NoError(t, srv.gcLocked(t.Context(), localCacheGCMonitor))
	require.Equal(t, 1, cache.EntryStats().RetainedCalls, "only the root a session holds remains")
	require.False(t, srv.metadataPruneMonitorBlocked.Load())
	require.Equal(t, int32(1), returns.Load())
}

func TestAutomaticMetadataPruneReturnsMemoryOnlyAfterRemovingRoots(t *testing.T) {
	t.Parallel()

	t.Run("under the maximum", func(t *testing.T) {
		t.Parallel()
		srv, cache := newMetadataPressureServer(t, 2, false)
		returns := countMemoryReturns(srv)
		srv.dagqlCacheMaxEstimatedBytes = cache.MetadataEstimate().EstimatedBytes
		require.NoError(t, srv.gcLocked(t.Context(), localCacheGCScheduled))
		require.Equal(t, 2, cache.EntryStats().RetainedCalls)
		require.Zero(t, returns.Load())
	})

	t.Run("over the maximum", func(t *testing.T) {
		t.Parallel()
		srv, cache := newMetadataPressureServer(t, 2, false)
		returns := countMemoryReturns(srv)
		require.NoError(t, srv.gcLocked(t.Context(), localCacheGCScheduled))
		require.Zero(t, cache.EntryStats().RetainedCalls)
		require.Equal(t, int32(1), returns.Load())
	})
}

// An explicit prune's caller doesn't wait for the return of memory, which
// still happens. The prune runs on its own goroutine, so that a regression
// that makes it wait fails the test at the timeout instead of hanging it: the
// hook is released only by the test's own goroutine.
func TestExplicitMetadataPruneDoesNotWaitForTheMemoryReturn(t *testing.T) {
	t.Parallel()

	srv, cache := newMetadataPressureServer(t, 2, false)
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	srv.memoryReturner.free = func() {
		close(started)
		<-release
		close(done)
	}

	maximum, target := int64(2), int64(1)
	pruned := make(chan error, 1)
	go func() {
		_, err := srv.PruneEngineLocalCacheEntries(t.Context(), core.EngineCachePruneOptions{
			MaxEstimatedBytes:    &maximum,
			TargetEstimatedBytes: &target,
		})
		pruned <- err
	}()
	select {
	case err := <-pruned:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		close(release)
		t.Fatal("the prune waited for the memory return")
	}
	require.Zero(t, cache.EntryStats().RetainedCalls)

	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the memory return never started")
	}
	select {
	case <-done:
		t.Fatal("the memory return finished before it was released")
	default:
	}
	close(release)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the memory return never finished")
	}
}

// The memory return starts once the call is over, which includes the cleanup
// of the snapshots the prune released, and also when the call ends in an error
// after it removed roots: here the cleanup is what fails.
func TestExplicitMetadataPruneReturnsMemoryAfterAPartialFailure(t *testing.T) {
	t.Parallel()

	var cleanups atomic.Int32
	cache, err := dagql.NewCache(t.Context(), "", nil, func(context.Context) error {
		cleanups.Add(1)
		return errors.New("snapshot cleanup failed")
	})
	require.NoError(t, err)
	for i := range 2 {
		session := fmt.Sprintf("partial-%d", i)
		ctx := addGCTestPersistable(t, cache, session, fmt.Sprintf("partial%d", i), dagql.NewInt(i))
		require.NoError(t, cache.ReleaseSession(ctx, session))
	}
	srv := &Server{rootDir: t.TempDir(), engineCache: cache}
	returned := make(chan struct{})
	srv.memoryReturner.free = func() { close(returned) }

	maximum, target := int64(2), int64(1)
	_, err = srv.PruneEngineLocalCacheEntries(t.Context(), core.EngineCachePruneOptions{
		MaxEstimatedBytes:    &maximum,
		TargetEstimatedBytes: &target,
	})
	require.ErrorContains(t, err, "snapshot cleanup failed")
	require.Greater(t, cleanups.Load(), int32(0), "the prune removed roots and ran the cleanup that failed")
	require.Zero(t, cache.EntryStats().RetainedCalls)
	select {
	case <-returned:
	case <-time.After(10 * time.Second):
		t.Fatal("the memory return never ran after the failed call")
	}
}

func TestExplicitMetadataPruneThatRemovesNothingReturnsNoMemory(t *testing.T) {
	t.Parallel()

	srv, _ := newMetadataPressureServer(t, 2, false)
	returns := countMemoryReturns(srv)

	maximum, target := int64(1<<40), int64(1<<30)
	_, err := srv.PruneEngineLocalCacheEntries(t.Context(), core.EngineCachePruneOptions{
		MaxEstimatedBytes:    &maximum,
		TargetEstimatedBytes: &target,
	})
	require.NoError(t, err)
	require.Zero(t, returns.Load())
}

func TestMemoryReturnerCoalescesRequestsMadeWhileItRuns(t *testing.T) {
	t.Parallel()

	var (
		runs    atomic.Int32
		started = make(chan struct{}, 8)
		release = make(chan struct{}, 8)
		idle    = make(chan struct{})
	)
	returner := &memoryReturner{free: func() {
		runs.Add(1)
		started <- struct{}{}
		<-release
	}}

	returner.returnLater()
	<-started // the first run is in progress
	for range 5 {
		returner.returnLater()
	}
	require.Equal(t, int32(1), runs.Load(), "requests made while a run is in progress don't start another")

	release <- struct{}{} // the first run ends, and the five requests are answered by one more
	<-started
	require.Equal(t, int32(2), runs.Load())
	release <- struct{}{}

	go func() {
		// Wait for the runner to become idle: a fresh request then starts a
		// third run, which means the second left it not running.
		for {
			returner.mu.Lock()
			running := returner.running
			returner.mu.Unlock()
			if !running {
				close(idle)
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	select {
	case <-idle:
	case <-time.After(10 * time.Second):
		t.Fatal("the memory returner never went idle")
	}
	require.Equal(t, int32(2), runs.Load(), "five requests are one run")

	returner.returnLater()
	<-started
	require.Equal(t, int32(3), runs.Load())
	release <- struct{}{}
}

// The return of the memory copies the metadata databases that the prune left
// holding a part of their entries before it frees the heap: the copy is what
// lets the free return the spans that the survivors held.
func TestMemoryReturnerCopiesTheDatabasesBeforeItFrees(t *testing.T) {
	t.Parallel()

	var order []string
	returner := &memoryReturner{
		copyDatabases: func() { order = append(order, "copy") },
		free:          func() { order = append(order, "free") },
	}
	returner.returnNow()
	require.Equal(t, []string{"copy", "free"}, order)
}

// memoryReturnerIdle waits until no run of returner is going.
func memoryReturnerIdle(t *testing.T, returner *memoryReturner) {
	t.Helper()
	require.Eventually(t, func() bool {
		returner.mu.Lock()
		defer returner.mu.Unlock()
		return !returner.running
	}, 10*time.Second, time.Millisecond, "the memory returner never went idle")
}

// The return that the end of a burst of restores asks for only frees the
// memory: a database is due after any writes that replaced enough of its
// entries, and its copy holds its writer lock while sessions run.
func TestMemoryReturnerFreeLaterDoesNotCopyTheDatabases(t *testing.T) {
	t.Parallel()

	var copies, frees atomic.Int32
	returner := &memoryReturner{
		copyDatabases: func() { copies.Add(1) },
		free:          func() { frees.Add(1) },
	}
	returner.freeLater()
	memoryReturnerIdle(t, returner)
	require.Equal(t, int32(1), frees.Load())
	require.Zero(t, copies.Load(), "the databases were copied")
}

// Requests for a free that come while one runs are one more run, as a prune's
// are.
func TestMemoryReturnerCoalescesFreeRequestsMadeWhileItRuns(t *testing.T) {
	t.Parallel()

	var (
		runs    atomic.Int32
		started = make(chan struct{}, 8)
		release = make(chan struct{}, 8)
	)
	returner := &memoryReturner{free: func() {
		runs.Add(1)
		started <- struct{}{}
		<-release
	}}

	returner.freeLater()
	<-started // the first run is in progress
	for range 5 {
		returner.freeLater()
	}
	require.Equal(t, int32(1), runs.Load(), "requests made while a run is in progress don't start another")

	release <- struct{}{} // the first run ends, and the five requests are answered by one more
	<-started
	require.Equal(t, int32(2), runs.Load())
	release <- struct{}{}
	memoryReturnerIdle(t, returner)
	require.Equal(t, int32(2), runs.Load(), "five requests are one run")
}

// A prune's request that comes while a free runs is answered by a run that
// copies the databases, as it asked, and a free's request that comes while a
// prune's return runs is answered by one that doesn't copy them again.
func TestMemoryReturnerCopiesTheDatabasesOnlyWhenAPruneAsked(t *testing.T) {
	t.Parallel()

	setup := func() (returner *memoryReturner, copies *atomic.Int32, started, release chan struct{}) {
		copies = &atomic.Int32{}
		started, release = make(chan struct{}, 8), make(chan struct{}, 8)
		return &memoryReturner{
			copyDatabases: func() { copies.Add(1) },
			free: func() {
				started <- struct{}{}
				<-release
			},
		}, copies, started, release
	}

	t.Run("a prune asks while a free runs", func(t *testing.T) {
		t.Parallel()
		returner, copies, started, release := setup()
		returner.freeLater()
		<-started
		require.Zero(t, copies.Load())
		returner.returnLater()
		returner.freeLater()
		release <- struct{}{}
		<-started
		require.Equal(t, int32(1), copies.Load(), "the one more run copies the databases")
		release <- struct{}{}
		memoryReturnerIdle(t, returner)
		require.Equal(t, int32(1), copies.Load())
	})

	t.Run("a free asks while a prune's return runs", func(t *testing.T) {
		t.Parallel()
		returner, copies, started, release := setup()
		returner.returnLater()
		<-started
		require.Equal(t, int32(1), copies.Load())
		returner.freeLater()
		release <- struct{}{}
		<-started
		release <- struct{}{}
		memoryReturnerIdle(t, returner)
		require.Equal(t, int32(1), copies.Load(), "the one more run doesn't copy them again")
	})
}

// openMetadataDBThatLostMostOfItsKeys opens a database like the engine's
// metadata, as a prune that removed most of the results leaves it: of 2,000
// keys, one in ten remains.
func openMetadataDBThatLostMostOfItsKeys(t *testing.T) *bolt.DB {
	t.Helper()
	db, err := bolt.Open(filepath.Join(t.TempDir(), "meta.db"), 0o600, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	key := func(i int) []byte { return []byte(fmt.Sprintf("snapshot-%04d", i)) }
	require.NoError(t, db.Update(func(tx *bolt.Tx) error {
		snapshots, err := tx.CreateBucket([]byte("snapshots"))
		if err != nil {
			return err
		}
		for i := range 2000 {
			if err := snapshots.Put(key(i), []byte("a value of a few dozen bytes, as a label is")); err != nil {
				return err
			}
		}
		return nil
	}))
	require.NoError(t, db.Update(func(tx *bolt.Tx) error {
		snapshots := tx.Bucket([]byte("snapshots"))
		for i := range 2000 {
			if i%10 == 0 {
				continue
			}
			if err := snapshots.Delete(key(i)); err != nil {
				return err
			}
		}
		return nil
	}))
	return db
}

func copiesOf(copies []bolt.Compaction, db *bolt.DB) int {
	return len(slices.DeleteFunc(slices.Clone(copies), func(c bolt.Compaction) bool { return c.Path != db.Path() }))
}

// Without a hook, the return copies the databases that are due, and leaves none
// of them due.
func TestMemoryReturnerCopiesAMetadataDatabaseThatLostMostOfItsKeys(t *testing.T) {
	// Not parallel: bolt.CompactDue copies every database that is open and due, so
	// the return of a parallel test could copy a database before this one looks.
	first := openMetadataDBThatLostMostOfItsKeys(t)
	require.Equal(t, 1, copiesOf(bolt.CompactDue(), first), "a database that lost nine tenths of its keys is due")

	second := openMetadataDBThatLostMostOfItsKeys(t)
	(&memoryReturner{free: func() {}}).returnNow()
	require.Zero(t, copiesOf(bolt.CompactDue(), second), "the return left a database that was due")
}
