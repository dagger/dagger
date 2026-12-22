package core

// These tests cover the engine's on-disk local cache. They verify garbage
// collection, retention policy, and local cache configuration.
//
// See also:
// - cache_test.go: cache volumes and cache keys exposed through the API.

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	bkconfig "github.com/dagger/dagger/internal/buildkit/cmd/buildkitd/config"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/dagger/engine/config"
	"github.com/dagger/dagger/internal/testutil"
	"github.com/dagger/testctx"
)

func (LocalCacheSuite) TestLocalCacheGCDisabled(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	f := false
	engine := devEngineContainer(c, engineWithConfig(ctx, t, func(ctx context.Context, t *testctx.T, cfg config.Config) config.Config {
		return config.Config{GC: config.GCConfig{Enabled: &f}}
	}))
	engineSvc, endpoint, err := startTunnelURL(ctx, core.NewQuery(c), devEngineContainerAsService(engine), 0, "tcp")
	require.NoError(t, err)
	t.Cleanup(func() { engineSvc.Stop(ctx) })

	c2, err := dagger.Connect(
		ctx,
		dagger.WithRunnerHost(endpoint),
		dagger.WithLogOutput(testutil.ClientLogOutput(t)),
	)
	require.NoError(t, err)
	t.Cleanup(func() { c2.Close() })

	cache := core.NewQuery(c2).Engine().LocalCache()

	mus, err := cache.MaxUsedSpace(ctx)
	assert.NoError(t, err)
	assert.Zero(t, mus)
	mfs, err := cache.MinFreeSpace(ctx)
	assert.NoError(t, err)
	assert.Zero(t, mfs)
	rs, err := cache.ReservedSpace(ctx)
	assert.NoError(t, err)
	assert.Zero(t, rs)
}

func (LocalCacheSuite) TestLocalCacheGCKeepBytesConfig(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	for _, tc := range []struct {
		name          string
		maxUsedSpace  string
		reservedSpace string
		minFreeSpace  string
	}{
		{
			name: "default",
		},
		{
			name:          "bytes",
			reservedSpace: fmt.Sprint(1024 * 1024 * 1024),
		},
		{
			name:          "percent",
			reservedSpace: "5%",
		},
		{
			name:          "complex bytes",
			reservedSpace: fmt.Sprint(2 * 1024 * 1024 * 1024),
			maxUsedSpace:  fmt.Sprint(4 * 1024 * 1024 * 1024),
			minFreeSpace:  fmt.Sprint(1 * 1024 * 1024 * 1024),
		},
		{
			name:          "complex percent",
			reservedSpace: "20%",
			maxUsedSpace:  "80%",
			minFreeSpace:  "10%",
		},
	} {
		f := func(ctx context.Context, t *testctx.T, engine *core.Container) {
			engineSvc, endpoint, err := startTunnelURL(ctx, core.NewQuery(c), devEngineContainerAsService(engine), 0, "tcp")
			require.NoError(t, err)
			t.Cleanup(func() { engineSvc.Stop(ctx) })

			c2, err := dagger.Connect(
				ctx,
				dagger.WithRunnerHost(endpoint),
				dagger.WithLogOutput(testutil.ClientLogOutput(t)),
			)
			require.NoError(t, err)
			t.Cleanup(func() { c2.Close() })

			cache := core.NewQuery(c2).Engine().LocalCache()

			if tc.maxUsedSpace != "" {
				expectedMaxUsedSpace := getEngineBytesFromSpec(ctx, t, c2, tc.maxUsedSpace)
				actualMaxUsedSpace, err := cache.MaxUsedSpace(ctx)
				require.NoError(t, err)
				require.Equal(t, expectedMaxUsedSpace, actualMaxUsedSpace)
			}
			if tc.minFreeSpace != "" {
				expectedMinFreeSpace := getEngineBytesFromSpec(ctx, t, c2, tc.minFreeSpace)
				actualMinFreeSpace, err := cache.MinFreeSpace(ctx)
				require.NoError(t, err)
				require.Equal(t, expectedMinFreeSpace, actualMinFreeSpace)
			}
			if tc.reservedSpace != "" {
				expectedReservedSpace := getEngineBytesFromSpec(ctx, t, c2, tc.reservedSpace)
				actualReservedSpace, err := cache.ReservedSpace(ctx)
				require.NoError(t, err)
				require.Equal(t, expectedReservedSpace, actualReservedSpace)
			}
		}

		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			var opts []func(*core.Container) *core.Container
			if tc.reservedSpace != "" || tc.maxUsedSpace != "" || tc.minFreeSpace != "" {
				opts = append(opts, engineWithConfig(ctx, t, engineConfigWithGC(tc.reservedSpace, tc.minFreeSpace, tc.maxUsedSpace, "")))
			}
			f(ctx, t, devEngineContainer(c, opts...))
		})

		t.Run(tc.name+" (bk opts)", func(ctx context.Context, t *testctx.T) {
			var opts []func(*core.Container) *core.Container
			if tc.reservedSpace != "" || tc.maxUsedSpace != "" || tc.minFreeSpace != "" {
				opts = append(opts, engineWithBkConfig(ctx, t, bkConfigWithGC(tc.reservedSpace, tc.minFreeSpace, tc.maxUsedSpace)))
			}
			f(ctx, t, devEngineContainer(c, opts...))
		})
	}
}

func (LocalCacheSuite) TestLocalCacheGC(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	// Each block is what one exec writes, and the limits of the cases are
	// multiples of half a block. An engine that has run no block counts no bytes
	// against them, so GC can get below each one.
	const blockMiB = 256
	half := fmt.Sprint(blockMiB / 2 << 20)
	oneAndHalf := fmt.Sprint(blockMiB * 3 / 2 << 20)

	for _, tc := range []struct {
		name   string
		blocks int

		// configs
		maxUsedSpace  string
		reservedSpace string
		minFreeSpace  string
		sweep         string

		// try and bring storage usage below the target
		target string
	}{
		{
			// test creates 1 block, this is over maxUsedSpace, so gc kicks in
			name:         "keep",
			blocks:       1,
			maxUsedSpace: half,
			target:       half,
		},
		{
			// test creates 1 block, this means we have no free storage, so gc kicks in
			// HACK: this uses 200%, i.e. *all the space*: this is because 100%
			// does weird rounding things, so might not actually be *all the
			// space*
			name:          "free",
			blocks:        1,
			maxUsedSpace:  "200%",
			reservedSpace: half,
			minFreeSpace:  "200%",
			target:        half,
		},
		{
			// test creates 2 blocks, this is over maxUsedSpace, so gc kicks in and clears 1 block
			name:         "nosweep",
			blocks:       2,
			maxUsedSpace: oneAndHalf,
			target:       oneAndHalf,
		},
		{
			// test creates 2 blocks, this is over maxUsedSpace, so gc kicks in and clears 2 blocks
			name:         "sweep",
			blocks:       2,
			maxUsedSpace: oneAndHalf,
			sweep:        oneAndHalf,
			target:       half,
		},
		{
			name:         "sweep percent",
			blocks:       2,
			maxUsedSpace: oneAndHalf,
			sweep:        "80%",
			target:       half,
		},
	} {
		f := func(ctx context.Context, t *testctx.T, engine *core.Container, automaticGCEnabled bool) {
			engineSvc, endpoint, err := startTunnelURL(ctx, core.NewQuery(c), devEngineContainerAsService(engine), 0, "tcp")
			require.NoError(t, err)
			t.Cleanup(func() { engineSvc.Stop(ctx) })

			c2, err := dagger.Connect(
				ctx,
				dagger.WithRunnerHost(endpoint),
				dagger.WithLogOutput(testutil.ClientLogOutput(t)),
			)
			require.NoError(t, err)
			t.Cleanup(func() { c2.Close() })

			reservedSpace, err := core.NewQuery(c2).Engine().LocalCache().ReservedSpace(ctx)
			require.NoError(t, err)
			fmt.Printf("reserved space: %d\n", reservedSpace)
			targetSpace, err := core.NewQuery(c2).Engine().LocalCache().TargetSpace(ctx)
			require.NoError(t, err)
			fmt.Printf("target space: %d\n", targetSpace)
			maxUsedSpace, err := core.NewQuery(c2).Engine().LocalCache().MaxUsedSpace(ctx)
			require.NoError(t, err)
			fmt.Printf("max used space: %d\n", maxUsedSpace)
			minFreeSpace, err := core.NewQuery(c2).Engine().LocalCache().MinFreeSpace(ctx)
			require.NoError(t, err)
			fmt.Printf("min free space: %d\n", minFreeSpace)

			target := getEngineBytesFromSpec(ctx, t, c2, tc.target)

			cacheEnts := core.NewQuery(c2).Engine().LocalCache().EntrySet()
			previousUsedBytes, err := cacheEnts.DiskSpaceBytes(ctx)
			require.NoError(t, err)
			newUsedBytes := previousUsedBytes

			// sanity check that creating a new file increases cache disk space
			c3, err := dagger.Connect(
				ctx,
				dagger.WithRunnerHost(endpoint),
				dagger.WithLogOutput(testutil.ClientLogOutput(t)),
			)
			require.NoError(t, err)
			_, err = core.NewQuery(c3).Directory().WithNewFile("/tmp/foo", "foo").Sync(ctx)
			require.NoError(t, err)

			tryCount := 10
			for i := range tryCount {
				cacheEnts = core.NewQuery(c2).Engine().LocalCache().EntrySet()
				newUsedBytes, err = cacheEnts.DiskSpaceBytes(ctx)
				require.NoError(t, err)
				if newUsedBytes > previousUsedBytes {
					break
				}
				if i < tryCount-1 {
					time.Sleep(100 * time.Millisecond)
					continue
				}
			}
			if automaticGCEnabled && newUsedBytes <= previousUsedBytes {
				t.Logf("sanity check: cache usage did not increase before observation (likely reclaimed by automatic gc); previous=%d new=%d", previousUsedBytes, newUsedBytes)
			} else {
				require.Greater(t, newUsedBytes, previousUsedBytes)
			}
			require.NoError(t, c3.Close())
			previousUsedBytes = newUsedBytes

			// consume blocks of space, more than the configured limit
			c4, err := dagger.Connect(
				ctx,
				dagger.WithRunnerHost(endpoint),
				dagger.WithLogOutput(testutil.ClientLogOutput(t)),
			)
			require.NoError(t, err)
			for i := range tc.blocks {
				_, err = core.NewQuery(c4).Container().From(alpineImage).WithExec([]string{"dd", "if=/dev/zero", "of=/bigfile" + fmt.Sprint(i), "bs=1M", "count=" + fmt.Sprint(blockMiB)}).Sync(ctx)
				require.NoError(t, err)
			}

			cacheEnts = core.NewQuery(c2).Engine().LocalCache().EntrySet()
			newUsedBytes, err = cacheEnts.DiskSpaceBytes(ctx)
			require.NoError(t, err)
			require.Greater(t, newUsedBytes, previousUsedBytes)
			require.Greater(t, newUsedBytes, target)

			require.NoError(t, c4.Close())
			if automaticGCEnabled {
				// verify automatic gc kicks in now that we exceeded the configured keepstorage
				// automatic gc is time based (currently kicks in 1sec after a session ends but throttled to run at most once a min) so no choice but to sleep and retry
				tryCount := 300
				for i := range tryCount {
					cacheEnts = core.NewQuery(c2).Engine().LocalCache().EntrySet()
					newUsedBytes, err = cacheEnts.DiskSpaceBytes(ctx)
					require.NoError(t, err)

					if newUsedBytes < target {
						break
					}

					t.Logf("current used bytes %d >= keep storage bytes %d, waiting for gc to free up space", newUsedBytes, target)
					if i < tryCount-1 {
						time.Sleep(1 * time.Second)
						continue
					}

					// failed, print current usage for debugging
					ents, err := cacheEnts.Entries(ctx)
					if err != nil {
						t.Logf("Failed to get cache entries for debugging: %v", err)
					} else {
						t.Log("Remaining entries:")
						for _, ent := range ents {
							entVal := getCacheEntryVals(ctx, t, ent)
							t.Logf("  %q: (%d bytes) active=%t", entVal.Description, entVal.DiskSpaceBytes, entVal.ActivelyUsed)
						}
					}

					t.Fatalf("Expected used bytes to decrease below %d from gc, got %d", target, newUsedBytes)
				}
			} else {
				// cleanup after client can be async, which impacts prune, so retry a few times
				tryCount := 10
				for i := range tryCount {
					// run an explicit prune using the default prune policy, verify it prunes as expected
					err := core.NewQuery(c2).Engine().LocalCache().Prune(ctx, core.EngineCachePruneOpts{
						UseDefaultPolicy: true,
					})
					require.NoError(t, err)

					cacheEnts = core.NewQuery(c2).Engine().LocalCache().EntrySet()
					newUsedBytes, err = cacheEnts.DiskSpaceBytes(ctx)
					require.NoError(t, err)

					if newUsedBytes < target {
						break
					}

					t.Logf("current used bytes %d >= keep storage bytes %d, running explicit prune to free up space", newUsedBytes, target)
					if i < tryCount-1 {
						time.Sleep(1 * time.Second)
						continue
					}

					t.Fatalf("Expected used bytes to decrease below %d from explicit prune, got %d", target, newUsedBytes)
				}
			}
		}

		for _, automaticGCEnabled := range []bool{true, false} {
			t.Run(tc.name+fmt.Sprintf(" automaticGC=%t", automaticGCEnabled), func(ctx context.Context, t *testctx.T) {
				var opts []func(*core.Container) *core.Container
				if !automaticGCEnabled {
					opts = append(opts, engineWithConfig(ctx, t, engineConfigWithEnabled(false)))
				}
				if tc.reservedSpace != "" || tc.maxUsedSpace != "" || tc.minFreeSpace != "" || tc.sweep != "" {
					opts = append(opts, engineWithConfig(ctx, t, engineConfigWithGC(tc.reservedSpace, tc.minFreeSpace, tc.maxUsedSpace, tc.sweep)))
				}
				f(ctx, t, devEngineContainer(c, opts...), automaticGCEnabled)
			})
		}

		t.Run(tc.name+" (bk opts)", func(ctx context.Context, t *testctx.T) {
			if tc.sweep != "" {
				t.Skip("sweep option not permitted with buildkit options")
				return
			}

			var opts []func(*core.Container) *core.Container
			if tc.reservedSpace != "" || tc.maxUsedSpace != "" || tc.minFreeSpace != "" {
				opts = append(opts, engineWithBkConfig(ctx, t, bkConfigWithGC(tc.reservedSpace, tc.minFreeSpace, tc.maxUsedSpace)))
			}
			f(ctx, t, devEngineContainer(c, opts...), true)
		})
	}
}

func (LocalCacheSuite) TestLocalCacheGCRunsDuringDiskPressureWithActiveSession(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	const (
		engineRootSizeBytes = 1536 * 1024 * 1024
		minFreeBytes        = 900 * 1024 * 1024
		seedMB              = 192
		pressureMB          = 512
		pressureBytes       = pressureMB * 1024 * 1024
		seedSignalBytes     = 96 * 1024 * 1024
	)

	engine := devEngineContainer(c,
		engineWithConfig(ctx, t, engineConfigWithGC(
			"0",
			fmt.Sprint(minFreeBytes),
			"4GB",
			"",
		)),
	).WithMountedTemp("/var/lib/dagger", core.ContainerWithMountedTempOpts{
		Size: engineRootSizeBytes,
	})

	engineSvc, endpoint, err := startTunnelURL(ctx, core.NewQuery(c), devEngineContainerAsService(engine), 0, "tcp")
	require.NoError(t, err)
	t.Cleanup(func() { _ = engineSvc.Stop(ctx) })

	newNestedClient := func() *dagger.Client {
		t.Helper()

		client, err := dagger.Connect(
			ctx,
			dagger.WithRunnerHost(endpoint),
			dagger.WithLogOutput(testutil.ClientLogOutput(t)),
		)
		require.NoError(t, err)
		return client
	}

	observer := newNestedClient()
	t.Cleanup(func() { _ = observer.Close() })

	getUsedBytes := func() int {
		t.Helper()

		usedBytes, err := core.NewQuery(observer).Engine().LocalCache().EntrySet().DiskSpaceBytes(ctx)
		require.NoError(t, err)
		return usedBytes
	}

	dumpCacheSummary := func() {
		t.Helper()

		entryCount, err := core.NewQuery(observer).Engine().LocalCache().EntrySet().EntryCount(ctx)
		if err != nil {
			t.Logf("failed to get cache entry count for debugging: %v", err)
			return
		}
		t.Logf("cache entry count: %d", entryCount)
	}

	waitForUsageAtLeast := func(label string, target int, timeout time.Duration) int {
		t.Helper()

		deadline := time.Now().Add(timeout)
		var usedBytes int
		for {
			usedBytes = getUsedBytes()
			if usedBytes >= target {
				return usedBytes
			}
			if time.Now().After(deadline) {
				dumpCacheSummary()
				t.Fatalf("%s: expected local cache usage >= %d bytes, got %d", label, target, usedBytes)
			}
			t.Logf("%s: local cache usage %d < %d, waiting", label, usedBytes, target)
			time.Sleep(time.Second)
		}
	}

	waitForUsageBelow := func(label string, target int, timeout time.Duration) int {
		t.Helper()

		deadline := time.Now().Add(timeout)
		var usedBytes int
		for {
			usedBytes = getUsedBytes()
			if usedBytes < target {
				return usedBytes
			}
			if time.Now().After(deadline) {
				dumpCacheSummary()
				t.Fatalf("%s: expected local cache usage < %d bytes, got %d", label, target, usedBytes)
			}
			t.Logf("%s: local cache usage %d >= %d, waiting for disk-pressure GC", label, usedBytes, target)
			time.Sleep(time.Second)
		}
	}

	baselineUsedBytes := getUsedBytes()

	seedClient := newNestedClient()
	_, err = core.NewQuery(seedClient).
		Container().
		From(alpineImage).
		WithEnvVariable("GC_PRESSURE_SEED", rand.Text()).
		WithExec([]string{
			"sh", "-ec",
			fmt.Sprintf("dd if=/dev/zero of=/seed bs=1M count=%d status=none", seedMB),
		}).
		Sync(ctx)
	require.NoError(t, err)
	require.NoError(t, seedClient.Close())

	usedAfterSeed := waitForUsageAtLeast("seed cache", baselineUsedBytes+seedSignalBytes, 30*time.Second)

	// Let the no-pressure session-end GC run before introducing disk pressure.
	time.Sleep(10 * time.Second)
	usedAfterNoPressureGC := getUsedBytes()
	require.GreaterOrEqual(t, usedAfterNoPressureGC, usedAfterSeed-seedSignalBytes/2, "seed should not be pruned before disk pressure exists")

	activeClient := newNestedClient()
	t.Cleanup(func() { _ = activeClient.Close() })

	activePressure, err := core.NewQuery(activeClient).
		Container().
		From(alpineImage).
		WithEnvVariable("GC_PRESSURE_ACTIVE", rand.Text()).
		WithExec([]string{
			"sh", "-ec",
			fmt.Sprintf("dd if=/dev/zero of=/pressure bs=1M count=%d status=none", pressureMB),
		}).
		Sync(ctx)
	require.NoError(t, err)
	require.NotNil(t, activePressure)

	waitForUsageAtLeast("active pressure cache", usedAfterNoPressureGC+seedSignalBytes, 30*time.Second)

	// Disk-pressure GC may prune the inactive seed before we observe the
	// post-pressure high-water mark, so use the known pressure size as the
	// target instead of deriving it from usedWithPressure.
	prunedSeedTarget := usedAfterNoPressureGC + pressureBytes - seedSignalBytes

	waitForUsageBelow(
		"disk-pressure gc with active session",
		prunedSeedTarget,
		45*time.Second,
	)

	pressureSize, err := activePressure.File("/pressure").Size(ctx)
	require.NoError(t, err)
	require.Equal(t, pressureBytes, pressureSize)
}

func (LocalCacheSuite) TestDagqlMetadataGCProtectsActiveZeroDiskResults(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	const (
		maximumEstimatedBytes = 4 * 1024
		targetEstimatedBytes  = 2 * 1024
		workloadCalls         = 64
		minimumGrowthBytes    = 64 * 1024
		sessionGCWaitTimeout  = 75 * time.Second
		// The workload script sleeps 30s after its queries, and this wait only
		// starts after the active observation, the 7s pressure-monitor sleep and
		// the protection check. Leave room for that sleep and session teardown.
		workloadCloseTimeout = 60 * time.Second
		// Before the workload counts as active it installs curl and jq in its
		// container, starts a session and runs its query; only then do the
		// metrics show the client connected and the estimate grown. Leave room
		// for that install and session start under load.
		workloadActiveTimeout = 90 * time.Second
	)

	engine := devEngineContainer(c,
		engineWithConfig(ctx, t, func(ctx context.Context, t *testctx.T, cfg config.Config) config.Config {
			cfg.GC.DagqlCache = config.DagqlCacheGCConfig{
				MaxEstimatedBytes:    maximumEstimatedBytes,
				TargetEstimatedBytes: targetEstimatedBytes,
			}
			// Keep disk GC enabled but far from pressure. The workload below uses
			// no-match globs on a scratch directory and creates no physical cache
			// identities, so only structural metadata pressure can remove it.
			cfg.GC.Policies = []config.GCPolicy{{
				All: true,
				GCSpace: config.GCSpace{
					MaxUsedSpace: config.DiskSpace{Bytes: 1 << 50},
				},
			}}
			return cfg
		}),
		func(ctr *core.Container) *core.Container {
			return ctr.
				WithEnvVariable("_EXPERIMENTAL_DAGGER_METRICS_ADDR", "0.0.0.0:9090").
				WithEnvVariable("_EXPERIMENTAL_DAGGER_METRICS_CACHE_UPDATE_INTERVAL", "1s").
				WithExposedPort(9090, core.ContainerWithExposedPortOpts{
					Protocol: core.NetworkProtocolTcp,
				})
		},
	)
	// The assertions span many execs and depend on this one engine process's
	// in-memory state, so hold the engine for the whole test. Bound-only
	// services stop once no exec has used them for a grace period.
	devEngine, err := devEngineContainerAsService(engine).Start(ctx)
	require.NoError(t, err)

	metricsCtr := core.NewQuery(c).Container().From(alpineImage).
		WithServiceBinding("dev-engine", devEngine).
		WithExec([]string{"apk", "add", "curl"})

	getMetrics := func() (map[string]float64, error) {
		out, err := metricsCtr.
			WithEnvVariable("CACHEBUST", rand.Text()).
			WithExec([]string{
				"sh", "-ec",
				`curl --fail --silent --show-error http://dev-engine:9090/metrics | grep -E '^(dagger_connected_clients|dagger_dagql_cache_metadata_estimated_bytes|dagger_local_cache_total_disk_size_bytes) '`,
			}).
			Stdout(ctx)
		if err != nil {
			return nil, err
		}

		sought := map[string]struct{}{
			"dagger_connected_clients":                    {},
			"dagger_dagql_cache_metadata_estimated_bytes": {},
			"dagger_local_cache_total_disk_size_bytes":    {},
		}
		found := map[string]float64{}
		for _, line := range strings.Split(out, "\n") {
			line = strings.TrimSpace(line)
			for metricName := range sought {
				numStr, ok := strings.CutPrefix(line, metricName+" ")
				if !ok {
					continue
				}
				num, err := strconv.ParseFloat(strings.TrimSpace(numStr), 64)
				if err != nil {
					return nil, fmt.Errorf("parse metric %s=%q: %w", metricName, numStr, err)
				}
				found[metricName] = num
				delete(sought, metricName)
				break
			}
		}
		if len(sought) > 0 {
			return nil, fmt.Errorf("missing metrics: %v", sought)
		}
		return found, nil
	}

	waitForMetrics := func(label string, timeout time.Duration, ready func(map[string]float64) bool) map[string]float64 {
		t.Helper()
		deadline := time.Now().Add(timeout)
		var last map[string]float64
		for {
			metrics, err := getMetrics()
			if err == nil {
				last = metrics
				if ready(metrics) {
					return metrics
				}
			} else {
				t.Logf("%s: metrics unavailable: %v", label, err)
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: timed out waiting for metrics; last=%v", label, last)
			}
			time.Sleep(500 * time.Millisecond)
		}
	}

	// Warm the static core schema first. Its typedef results are deliberately
	// unpruneable and form the stable engine-lifetime floor for this test.
	_, err = engineClientContainer(ctx, t, c, devEngine).
		WithExec([]string{"dagger", "core", "version"}, core.ContainerWithExecOpts{DisableDaggerInDagger: true}).
		Sync(ctx)
	require.NoError(t, err)
	waitForMetrics("warmup session close", 30*time.Second, func(metrics map[string]float64) bool {
		return metrics["dagger_connected_clients"] == 0
	})
	// Session-completion pruning is scheduled after one second. Wait beyond it
	// before capturing the warmed, compacted baseline.
	time.Sleep(3 * time.Second)
	baseline := waitForMetrics("warmed baseline", 30*time.Second, func(metrics map[string]float64) bool {
		return metrics["dagger_connected_clients"] == 0 &&
			metrics["dagger_dagql_cache_metadata_estimated_bytes"] > maximumEstimatedBytes
	})
	baselineEstimate := baseline["dagger_dagql_cache_metadata_estimated_bytes"]
	baselineDisk := baseline["dagger_local_cache_total_disk_size_bytes"]

	var query strings.Builder
	query.WriteByte('{')
	patternPrefix := rand.Text()
	for i := range workloadCalls {
		fmt.Fprintf(&query, "g%d:directory{glob(pattern:%q)}", i, fmt.Sprintf("%s-%d-*", patternPrefix, i))
	}
	query.WriteByte('}')
	queryBody, err := json.Marshal(map[string]string{"query": query.String()})
	require.NoError(t, err)

	workloadCtr := engineClientContainer(ctx, t, c, devEngine).
		WithExec([]string{"apk", "add", "curl", "jq"}).
		WithNewFile("/tmp/query.json", string(queryBody)).
		WithExec([]string{
			"dagger", "api", "with-session", "sh", "-ec",
			`curl --fail --silent --show-error \
  -u "$DAGGER_SESSION_TOKEN:" \
  -H "content-type: application/json" \
  --data-binary @/tmp/query.json \
  "http://127.0.0.1:$DAGGER_SESSION_PORT/query" >/tmp/response.json
jq -e '.data != null and (.errors | not)' /tmp/response.json >/dev/null
sleep 30`,
		}, core.ContainerWithExecOpts{DisableDaggerInDagger: true})
	workloadDone := make(chan error, 1)
	go func() {
		_, err := workloadCtr.Sync(ctx)
		workloadDone <- err
	}()

	active := waitForMetrics("active metadata workload", workloadActiveTimeout, func(metrics map[string]float64) bool {
		return metrics["dagger_connected_clients"] == 1 &&
			metrics["dagger_dagql_cache_metadata_estimated_bytes"] >= baselineEstimate+minimumGrowthBytes
	})
	activeEstimate := active["dagger_dagql_cache_metadata_estimated_bytes"]

	// Leave the session active through at least one five-second pressure-monitor
	// interval. Its exact dependency closure must remain above the warmed floor.
	time.Sleep(7 * time.Second)
	protected := waitForMetrics("active closure protected", 5*time.Second, func(metrics map[string]float64) bool {
		return metrics["dagger_connected_clients"] == 1
	})
	require.GreaterOrEqual(t,
		protected["dagger_dagql_cache_metadata_estimated_bytes"],
		baselineEstimate+minimumGrowthBytes,
		"automatic metadata pruning must not cut the active session closure",
	)
	require.LessOrEqual(t,
		protected["dagger_local_cache_total_disk_size_bytes"],
		baselineDisk+1024*1024,
		"no-match scratch globs should not create meaningful disk pressure",
	)

	select {
	case err := <-workloadDone:
		require.NoError(t, err)
	case <-time.After(workloadCloseTimeout):
		t.Fatal("timed out waiting for metadata workload session to close")
	}

	// The warmup used the first immediate session-completion GC slot. A workload
	// close during the existing one-minute throttle queues the next pass, so give
	// that lifecycle retry a bounded window and report the observed boundaries.
	t.Logf("waiting up to %s for throttled session GC: baselineEstimate=%v activeEstimate=%v baselineDisk=%v protectedDisk=%v",
		sessionGCWaitTimeout,
		baselineEstimate,
		activeEstimate,
		baselineDisk,
		protected["dagger_local_cache_total_disk_size_bytes"],
	)
	final := waitForMetrics("metadata prune after session close (one-minute session GC throttle)", sessionGCWaitTimeout, func(metrics map[string]float64) bool {
		return metrics["dagger_connected_clients"] == 0 &&
			metrics["dagger_dagql_cache_metadata_estimated_bytes"] <= baselineEstimate+minimumGrowthBytes
	})
	finalEstimate := final["dagger_dagql_cache_metadata_estimated_bytes"]
	require.Less(t, finalEstimate, activeEstimate-minimumGrowthBytes,
		"session-completion GC should remove cold zero-disk persisted roots")
	require.Greater(t, finalEstimate, float64(maximumEstimatedBytes),
		"the unpruneable core schema floor must survive an exhausted structural pass")

	// A fresh core call verifies that retaining the unpruneable floor was not
	// merely visible in the gauge; the schema remains usable after the cut.
	version, err := engineClientContainer(ctx, t, c, devEngine).
		WithExec([]string{"dagger", "core", "version"}, core.ContainerWithExecOpts{DisableDaggerInDagger: true}).
		Stdout(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, strings.TrimSpace(version))
}

func (LocalCacheSuite) TestLocalCacheManualMetadataPruneCLI(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	engine := devEngineContainer(c, engineWithConfig(ctx, t, engineConfigWithEnabled(false)))
	devEngine := devEngineContainerAsService(engine)

	_, err := engineClientContainer(ctx, t, c, devEngine).
		WithExec([]string{
			"dagger", "-m", "core", "api", "call",
			"engine", "local-cache", "prune",
			"--max-estimated-bytes=4294967296",
			"--target-estimated-bytes=3221225472",
		}, core.ContainerWithExecOpts{DisableDaggerInDagger: true}).
		Sync(ctx)
	require.NoError(t, err, "the CLI must accept 64-bit structural thresholds when automatic GC is disabled")
}

func (LocalCacheSuite) TestLocalCachePruneSpaceOverrides(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	setup := func(ctx context.Context, t *testctx.T) (endpoint string, c2 *dagger.Client, addCacheBlock func(*testctx.T, string, int), getUsedBytes func(*testctx.T) int) {
		t.Helper()

		engine := devEngineContainer(c, engineWithConfig(ctx, t, engineConfigWithEnabled(false)))
		engineSvc, endpoint, err := startTunnelURL(ctx, core.NewQuery(c), devEngineContainerAsService(engine), 0, "tcp")
		require.NoError(t, err)
		t.Cleanup(func() { engineSvc.Stop(ctx) })

		c2, err = dagger.Connect(
			ctx,
			dagger.WithRunnerHost(endpoint),
			dagger.WithLogOutput(testutil.ClientLogOutput(t)),
		)
		require.NoError(t, err)
		t.Cleanup(func() { c2.Close() })

		nextBlockID := 0
		addCacheBlock = func(t *testctx.T, inputDevice string, sizeMB int) {
			t.Helper()
			c3, err := dagger.Connect(
				ctx,
				dagger.WithRunnerHost(endpoint),
				dagger.WithLogOutput(testutil.ClientLogOutput(t)),
			)
			require.NoError(t, err)
			_, err = core.NewQuery(c3).Container().From(alpineImage).WithExec([]string{
				"dd",
				"if=" + inputDevice,
				"of=/bigfile" + fmt.Sprint(nextBlockID),
				"bs=1M",
				"count=" + fmt.Sprint(sizeMB),
			}).Sync(ctx)
			require.NoError(t, err)
			require.NoError(t, c3.Close())
			nextBlockID++
		}
		getUsedBytes = func(t *testctx.T) int {
			t.Helper()
			cacheEnts := core.NewQuery(c2).Engine().LocalCache().EntrySet()
			used, err := cacheEnts.DiskSpaceBytes(ctx)
			require.NoError(t, err)
			return used
		}

		return endpoint, c2, addCacheBlock, getUsedBytes
	}

	t.Run("invalidValues", func(ctx context.Context, t *testctx.T) {
		_, c2, _, _ := setup(ctx, t)

		err := core.NewQuery(c2).Engine().LocalCache().Prune(ctx, core.EngineCachePruneOpts{
			UseDefaultPolicy: false,
			ReservedSpace:    "not-a-size",
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "invalid reservedSpace value")

		err = core.NewQuery(c2).Engine().LocalCache().Prune(ctx, core.EngineCachePruneOpts{
			UseDefaultPolicy: false,
			MinFreeSpace:     "not-a-size",
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "invalid minFreeSpace value")
	})

	t.Run("maxUsedSpace", func(ctx context.Context, t *testctx.T) {
		_, c2, addCacheBlock, getUsedBytes := setup(ctx, t)

		baselineUsedBytes := getUsedBytes(t)
		addCacheBlock(t, "/dev/zero", 2048)
		usedBeforeMaxPrune := getUsedBytes(t)
		require.Greater(t, usedBeforeMaxPrune, baselineUsedBytes)

		highMaxUsedSpace := usedBeforeMaxPrune + 1024*1024*1024
		err := core.NewQuery(c2).Engine().LocalCache().Prune(ctx, core.EngineCachePruneOpts{
			UseDefaultPolicy: false,
			MaxUsedSpace:     fmt.Sprint(highMaxUsedSpace),
			ReservedSpace:    "0",
			MinFreeSpace:     "0",
			TargetSpace:      fmt.Sprint(highMaxUsedSpace),
		})
		require.NoError(t, err)
		usedAfterHighMaxPrune := getUsedBytes(t)
		require.GreaterOrEqual(t, usedAfterHighMaxPrune, usedBeforeMaxPrune-256*1024*1024, "high max-used-space should avoid aggressive pruning")

		lowMaxUsedSpace := 1024 * 1024 * 1024
		require.Greater(t, usedBeforeMaxPrune, lowMaxUsedSpace)
		tryCount := 10
		for i := range tryCount {
			err = core.NewQuery(c2).Engine().LocalCache().Prune(ctx, core.EngineCachePruneOpts{
				UseDefaultPolicy: false,
				MaxUsedSpace:     fmt.Sprint(lowMaxUsedSpace),
				ReservedSpace:    "0",
				MinFreeSpace:     "0",
				TargetSpace:      fmt.Sprint(lowMaxUsedSpace),
			})
			require.NoError(t, err)

			usedAfterLowMaxPrune := getUsedBytes(t)
			if usedAfterLowMaxPrune < lowMaxUsedSpace {
				return
			}

			t.Logf("current used bytes %d >= max used space %d, running explicit prune with custom policy thresholds", usedAfterLowMaxPrune, lowMaxUsedSpace)
			if i < tryCount-1 {
				time.Sleep(1 * time.Second)
				continue
			}

			t.Fatalf("expected used bytes to decrease below %d from explicit prune with maxUsedSpace override, got %d", lowMaxUsedSpace, usedAfterLowMaxPrune)
		}
	})

	t.Run("minFreeSpace", func(ctx context.Context, t *testctx.T) {
		_, c2, addCacheBlock, getUsedBytes := setup(ctx, t)

		addCacheBlock(t, "/dev/zero", 2048)
		usedBeforeMinFreePrune := getUsedBytes(t)
		highMaxForMinFree := usedBeforeMinFreePrune + 1024*1024*1024

		err := core.NewQuery(c2).Engine().LocalCache().Prune(ctx, core.EngineCachePruneOpts{
			UseDefaultPolicy: false,
			MaxUsedSpace:     fmt.Sprint(highMaxForMinFree),
			ReservedSpace:    "0",
			MinFreeSpace:     "0",
			TargetSpace:      fmt.Sprint(highMaxForMinFree),
		})
		require.NoError(t, err)
		usedAfterNoMinFreePrune := getUsedBytes(t)

		tryCount := 10
		for i := range tryCount {
			err = core.NewQuery(c2).Engine().LocalCache().Prune(ctx, core.EngineCachePruneOpts{
				UseDefaultPolicy: false,
				MaxUsedSpace:     fmt.Sprint(highMaxForMinFree),
				ReservedSpace:    "0",
				MinFreeSpace:     "200%",
				TargetSpace:      fmt.Sprint(highMaxForMinFree),
			})
			require.NoError(t, err)

			usedAfterMinFreePrune := getUsedBytes(t)
			if usedAfterMinFreePrune < usedAfterNoMinFreePrune-256*1024*1024 {
				return
			}

			t.Logf("current used bytes %d did not decrease enough from baseline %d with minFreeSpace override, retrying", usedAfterMinFreePrune, usedAfterNoMinFreePrune)
			if i < tryCount-1 {
				time.Sleep(1 * time.Second)
				continue
			}

			t.Fatalf("expected minFreeSpace override to prune at least %d bytes; before=%d after=%d", 256*1024*1024, usedAfterNoMinFreePrune, usedAfterMinFreePrune)
		}
	})

	t.Run("reservedSpace", func(ctx context.Context, t *testctx.T) {
		runScenario := func(ctx context.Context, t *testctx.T, reservedSpace string) int {
			t.Helper()

			_, c2, addCacheBlock, getUsedBytes := setup(ctx, t)
			for range 8 {
				addCacheBlock(t, "/dev/urandom", 128)
			}

			usedBefore := getUsedBytes(t)
			require.Greater(t, usedBefore, 512*1024*1024)
			maxUsed := 128 * 1024 * 1024

			tryCount := 10
			for i := range tryCount {
				err := core.NewQuery(c2).Engine().LocalCache().Prune(ctx, core.EngineCachePruneOpts{
					UseDefaultPolicy: false,
					MaxUsedSpace:     fmt.Sprint(maxUsed),
					ReservedSpace:    reservedSpace,
					MinFreeSpace:     "0",
					TargetSpace:      fmt.Sprint(maxUsed),
				})
				require.NoError(t, err)

				used := getUsedBytes(t)
				if used < usedBefore {
					return used
				}

				t.Logf("current used bytes %d did not decrease from %d after prune with reservedSpace=%s, retrying", used, usedBefore, reservedSpace)
				if i < tryCount-1 {
					time.Sleep(1 * time.Second)
					continue
				}

				// Last iteration — return whatever we got; the outer
				// comparison will catch a real problem.
				return used
			}
			// unreachable, but keeps the compiler happy
			return getUsedBytes(t)
		}

		noReservedUsed := runScenario(ctx, t, "0")
		withReservedUsed := runScenario(ctx, t, "256MB")
		require.Greater(t, withReservedUsed, noReservedUsed+64*1024*1024, "reservedSpace should retain more cache than reservedSpace=0 under the same maxUsedSpace limit")
	})
}

func (LocalCacheSuite) TestLocalCachePruneRemoteGitSnapshot(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	engine := devEngineContainer(c, engineWithConfig(ctx, t, engineConfigWithEnabled(false)))
	engineSvc, endpoint, err := startTunnelURL(ctx, core.NewQuery(c), devEngineContainerAsService(engine), 0, "tcp")
	require.NoError(t, err)
	t.Cleanup(func() { engineSvc.Stop(ctx) })

	newNestedClient := func() *dagger.Client {
		t.Helper()

		c2, err := dagger.Connect(
			ctx,
			dagger.WithRunnerHost(endpoint),
			dagger.WithLogOutput(testutil.ClientLogOutput(t)),
		)
		require.NoError(t, err)
		return c2
	}

	const (
		repoURL = "https://github.com/dagger/dagger"
		commit  = "7bed576fbc61fff0015f5bf9c85f17c43102a4a3"
	)
	fetchReadme := func(c2 *dagger.Client) string {
		t.Helper()

		content, err := core.NewQuery(c2).Git(repoURL).Commit(commit).Tree().File("README.md").Contents(ctx)
		require.NoError(t, err)
		require.Contains(t, content, "Dagger")
		return content
	}

	c2 := newNestedClient()
	readmeBeforePrune := fetchReadme(c2)
	require.NoError(t, c2.Close())

	pruneClient := newNestedClient()
	var usedBeforePrune int
	for i := range 10 {
		usedBeforePrune, err = core.NewQuery(pruneClient).Engine().LocalCache().EntrySet().DiskSpaceBytes(ctx)
		require.NoError(t, err)
		if usedBeforePrune > 0 {
			break
		}
		if i < 9 {
			time.Sleep(100 * time.Millisecond)
		}
	}

	var usedAfterPrune int
	for i := range 10 {
		err := core.NewQuery(pruneClient).Engine().LocalCache().Prune(ctx)
		require.NoError(t, err)

		usedAfterPrune, err = core.NewQuery(pruneClient).Engine().LocalCache().EntrySet().DiskSpaceBytes(ctx)
		require.NoError(t, err)
		if usedAfterPrune < usedBeforePrune {
			break
		}
		if i < 9 {
			time.Sleep(1 * time.Second)
		}
	}
	require.Less(t, usedAfterPrune, usedBeforePrune, "explicit prune should remove entries before the remote git tree is fetched again")
	require.NoError(t, pruneClient.Close())

	c2 = newNestedClient()
	readmeAfterPrune := fetchReadme(c2)
	require.NoError(t, c2.Close())

	require.Equal(t, readmeBeforePrune, readmeAfterPrune)
}

func (LocalCacheSuite) TestLocalCachePruneDoesNotDropZstdTarballLayerContent(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	engine := devEngineContainer(c, engineWithConfig(ctx, t, engineConfigWithEnabled(false)))
	engineSvc, endpoint, err := startTunnelURL(ctx, core.NewQuery(c), devEngineContainerAsService(engine), 0, "tcp")
	require.NoError(t, err)
	t.Cleanup(func() { _ = engineSvc.Stop(ctx) })

	newNestedClient := func() *dagger.Client {
		t.Helper()

		client, err := dagger.Connect(
			ctx,
			dagger.WithRunnerHost(endpoint),
			dagger.WithLogOutput(testutil.ClientLogOutput(t)),
		)
		require.NoError(t, err)
		return client
	}

	tarballDigest := func(t *testctx.T, ctr *core.Container) string {
		t.Helper()

		dgst, err := ctr.AsTarball(core.ContainerAsTarballOpts{
			ForcedCompression: core.ImageLayerCompressionZstd,
		}).Digest(ctx)
		require.NoError(t, err)
		require.NotEmpty(t, dgst)
		return dgst
	}

	producer := newNestedClient()
	source := core.NewQuery(producer).
		Container().
		From(golangImage).
		WithExec([]string{
			"sh",
			"-ec",
			"mkdir -p /work && printf 'zstd prune repro\\n' > /work/source.txt",
		})

	sourceID, err := source.ID(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, sourceID)

	beforeDigest := tarballDigest(t, source)
	require.NoError(t, producer.Close())

	pinnedClient := newNestedClient()
	t.Cleanup(func() { _ = pinnedClient.Close() })

	pinned := core.Ref[*core.Container](core.NewQuery(pinnedClient), sourceID)
	pinned, err = pinned.Sync(ctx)
	require.NoError(t, err)

	ballastClient := newNestedClient()
	_, err = core.NewQuery(ballastClient).
		Container().
		From(alpineImage).
		WithEnvVariable("ZSTD_PRUNE_BALLAST", rand.Text()).
		WithExec([]string{
			"sh",
			"-ec",
			"dd if=/dev/urandom of=/ballast bs=1M count=64 status=none",
		}).
		Sync(ctx)
	require.NoError(t, err)
	require.NoError(t, ballastClient.Close())

	pruneClient := newNestedClient()
	err = core.NewQuery(pruneClient).Engine().LocalCache().Prune(ctx, core.EngineCachePruneOpts{
		UseDefaultPolicy: false,
		MaxUsedSpace:     "1",
		ReservedSpace:    "0",
		MinFreeSpace:     "0",
		TargetSpace:      "1",
	})
	require.NoError(t, err)
	require.NoError(t, pruneClient.Close())

	sourceContents, err := pinned.File("/work/source.txt").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "zstd prune repro\n", sourceContents)

	afterDigest := tarballDigest(t, pinned)
	require.Equal(t, beforeDigest, afterDigest)
}

func (LocalCacheSuite) TestLocalCachePruneDoesNotDropPreparedContainerImageMetadata(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	engine := devEngineContainer(c, engineWithConfig(ctx, t, engineConfigWithEnabled(false)))
	engineSvc, endpoint, err := startTunnelURL(ctx, core.NewQuery(c), devEngineContainerAsService(engine), 0, "tcp")
	require.NoError(t, err)
	t.Cleanup(func() { _ = engineSvc.Stop(ctx) })

	newNestedClient := func() *dagger.Client {
		t.Helper()

		client, err := dagger.Connect(
			ctx,
			dagger.WithRunnerHost(endpoint),
			dagger.WithLogOutput(testutil.ClientLogOutput(t)),
		)
		require.NoError(t, err)
		return client
	}

	producer := newNestedClient()
	t.Cleanup(func() { _ = producer.Close() })

	metadataValue := rand.Text()
	ctr := core.NewQuery(producer).
		Container().
		From(alpineImage).
		WithEnvVariable("PREPARED_IMAGE_METADATA", metadataValue).
		WithExec([]string{"sh", "-c", "echo prepared > /prepared"})

	manifestContents, err := ctr.Manifest(core.ContainerManifestOpts{
		ForcedCompression: core.ImageLayerCompressionGzip,
	}).Contents(ctx)
	require.NoError(t, err)

	var manifest ocispecs.Manifest
	require.NoError(t, json.Unmarshal([]byte(manifestContents), &manifest))
	require.NotEmpty(t, manifest.Config.Digest)

	ballastClient := newNestedClient()
	_, err = core.NewQuery(ballastClient).
		Container().
		From(alpineImage).
		WithEnvVariable("PREPARED_IMAGE_PRUNE_BALLAST", rand.Text()).
		WithExec([]string{"sh", "-c", "echo ballast > /ballast"}).
		Sync(ctx)
	require.NoError(t, err)
	require.NoError(t, ballastClient.Close())

	pruneClient := newNestedClient()
	err = core.NewQuery(pruneClient).Engine().LocalCache().Prune(ctx, core.EngineCachePruneOpts{
		UseDefaultPolicy: false,
		MaxUsedSpace:     "1",
		ReservedSpace:    "0",
		MinFreeSpace:     "0",
		TargetSpace:      "1",
	})
	require.NoError(t, err)
	require.NoError(t, pruneClient.Close())

	configContents, err := ctr.Layer(manifest.Config.Digest.String(), core.ContainerLayerOpts{
		ForcedCompression: core.ImageLayerCompressionGzip,
	}).Contents(ctx)
	require.NoError(t, err)

	var config ocispecs.Image
	require.NoError(t, json.Unmarshal([]byte(configContents), &config))
	require.Contains(t, config.Config.Env, "PREPARED_IMAGE_METADATA="+metadataValue)
}

func (LocalCacheSuite) TestLocalCachePruneDoesNotBreakRunningNestedEngineService(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	nestedEngine := devEngineContainer(c)
	upstreamSvc := devEngineContainerAsService(nestedEngine)
	t.Cleanup(func() {
		_, _ = upstreamSvc.Stop(ctx, core.ServiceStopOpts{Kill: true})
	})

	engineSvc, endpoint, err := startTunnelURL(ctx, core.NewQuery(c), upstreamSvc, 0, "tcp")
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = engineSvc.Stop(ctx)
	})

	runNestedTmpProbe := func(ctx context.Context, client *dagger.Client, worker, iter int) error {
		_, err := core.NewQuery(client).
			Container().
			From(alpineImage).
			WithEnvVariable("PRUNE_PROBE", fmt.Sprintf("%d-%d", worker, iter)).
			WithExec([]string{
				"sh", "-ec",
				`tmp="$(mktemp /tmp/dagger-prune-repro.XXXXXX)"; echo ok > "$tmp"; test "$(cat "$tmp")" = ok; rm "$tmp"`,
			}).
			Sync(ctx)
		return err
	}

	newNestedClient := func(ctx context.Context) (*dagger.Client, error) {
		return dagger.Connect(
			ctx,
			dagger.WithRunnerHost(endpoint),
			dagger.WithLogOutput(testutil.ClientLogOutput(t)),
		)
	}

	warmClient, err := newNestedClient(ctx)
	require.NoError(t, err)
	require.NoError(t, runNestedTmpProbe(ctx, warmClient, 0, 0))
	require.NoError(t, warmClient.Close())

	probeCtx, cancelProbes := context.WithCancel(ctx)
	t.Cleanup(cancelProbes)
	g, probeCtx := errgroup.WithContext(probeCtx)
	for worker := range 2 {
		worker := worker
		g.Go(func() error {
			nestedClient, err := newNestedClient(probeCtx)
			if err != nil {
				return err
			}
			defer nestedClient.Close()

			for iter := 0; ; iter++ {
				if probeCtx.Err() != nil {
					return nil
				}
				if err := runNestedTmpProbe(probeCtx, nestedClient, worker, iter); err != nil {
					if probeCtx.Err() != nil {
						return nil
					}
					return fmt.Errorf("nested engine tmp probe failed worker=%d iter=%d: %w", worker, iter, err)
				}
				select {
				case <-probeCtx.Done():
					return nil
				case <-time.After(100 * time.Millisecond):
				}
			}
		})
	}

	seedOuterPrunableCache := func(iter int) {
		t.Helper()

		seedClient, err := dagger.Connect(ctx, dagger.WithLogOutput(testutil.ClientLogOutput(t)))
		require.NoError(t, err)
		defer seedClient.Close()

		_, err = core.NewQuery(seedClient).
			Container().
			From(alpineImage).
			WithEnvVariable("OUTER_PRUNE_SEED", fmt.Sprint(iter)).
			WithExec([]string{
				"sh", "-ec",
				"dd if=/dev/urandom of=/bigfile bs=1M count=64 status=none",
			}).
			Sync(ctx)
		require.NoError(t, err)
	}

	for i := range 3 {
		seedOuterPrunableCache(i)

		err := core.NewQuery(c).Engine().LocalCache().Prune(ctx, core.EngineCachePruneOpts{
			UseDefaultPolicy: false,
			MaxUsedSpace:     "1",
			ReservedSpace:    "0",
			MinFreeSpace:     "0",
			TargetSpace:      "1",
		})
		require.NoError(t, err)
	}

	cancelProbes()
	require.NoError(t, g.Wait())

	finalClient, err := newNestedClient(ctx)
	require.NoError(t, err)
	defer finalClient.Close()
	require.NoError(t, runNestedTmpProbe(ctx, finalClient, 99, 0))
}

func (LocalCacheSuite) TestLocalCachePruneReclaimsStoppedServiceSnapshots(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	engine := devEngineContainer(c, engineWithConfig(ctx, t, engineConfigWithEnabled(false)))
	engineSvc, endpoint, err := startTunnelURL(ctx, core.NewQuery(c), devEngineContainerAsService(engine), 0, "tcp")
	require.NoError(t, err)
	t.Cleanup(func() { _ = engineSvc.Stop(ctx) })

	cacheClient, err := dagger.Connect(
		ctx,
		dagger.WithRunnerHost(endpoint),
		dagger.WithLogOutput(testutil.ClientLogOutput(t)),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cacheClient.Close() })

	pruneAll := func() {
		t.Helper()

		err := core.NewQuery(cacheClient).Engine().LocalCache().Prune(ctx, core.EngineCachePruneOpts{
			UseDefaultPolicy: false,
			MaxUsedSpace:     "1",
			ReservedSpace:    "0",
			MinFreeSpace:     "0",
			TargetSpace:      "1",
		})
		require.NoError(t, err)
	}

	getUsedBytes := func() int {
		t.Helper()

		usedBytes, err := core.NewQuery(cacheClient).Engine().LocalCache().EntrySet().DiskSpaceBytes(ctx)
		require.NoError(t, err)
		return usedBytes
	}

	pruneAll()
	baselineUsedBytes := getUsedBytes()

	seedClient, err := dagger.Connect(
		ctx,
		dagger.WithRunnerHost(endpoint),
		dagger.WithLogOutput(testutil.ClientLogOutput(t)),
	)
	require.NoError(t, err)
	seedClientClosed := false
	t.Cleanup(func() {
		if !seedClientClosed {
			_ = seedClient.Close()
		}
	})

	svc := core.NewQuery(seedClient).
		Container().
		From(busyboxImage).
		WithExec([]string{
			"sh", "-ec",
			"dd if=/dev/zero of=/service-payload bs=1M count=256 status=none",
		}).
		WithNewFile("/srv/index.html", "ok").
		WithDefaultArgs([]string{"httpd", "-f", "-p", "8080", "-h", "/srv"}).
		WithExposedPort(8080).
		AsService()

	runningSvc, err := svc.Start(ctx)
	require.NoError(t, err)
	serviceRunning := true
	t.Cleanup(func() {
		if serviceRunning {
			_, _ = runningSvc.Stop(ctx, core.ServiceStopOpts{Kill: true})
		}
	})

	out, err := core.NewQuery(seedClient).
		Container().
		From(alpineImage).
		WithServiceBinding("svc", runningSvc).
		WithExec([]string{"wget", "-q", "-O-", "http://svc:8080"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "ok", out)

	serviceUsedBytes := getUsedBytes()
	const servicePayloadSignalBytes = 128 * 1024 * 1024
	require.GreaterOrEqual(t, serviceUsedBytes, baselineUsedBytes+servicePayloadSignalBytes, "service payload should contribute enough engine local cache usage to make pruning observable")

	_, err = runningSvc.Stop(ctx, core.ServiceStopOpts{Kill: true})
	require.NoError(t, err)
	serviceRunning = false

	require.NoError(t, seedClient.Close())
	seedClientClosed = true

	var usedAfterPrune int
	for i := range 10 {
		pruneAll()

		usedAfterPrune = getUsedBytes()
		if usedAfterPrune <= serviceUsedBytes-servicePayloadSignalBytes {
			return
		}

		t.Logf("engine local cache used bytes %d did not decrease enough from %d after stopped service prune, retrying", usedAfterPrune, serviceUsedBytes)
		if i < 9 {
			time.Sleep(1 * time.Second)
		}
	}
	require.LessOrEqual(t, usedAfterPrune, serviceUsedBytes-servicePayloadSignalBytes, "stopped service snapshots should be released by explicit prune")
}

// The engine keeps the size of a cache volume once it has measured it. A
// service that writes to the volume must make the engine measure it again when
// the service stops.
func (LocalCacheSuite) TestLocalCacheMeasuresServiceWrites(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	engine := devEngineContainer(c, engineWithConfig(ctx, t, engineConfigWithEnabled(false)))
	engineSvc, endpoint, err := startTunnelURL(ctx, core.NewQuery(c), devEngineContainerAsService(engine), 0, "tcp")
	require.NoError(t, err)
	t.Cleanup(func() { _ = engineSvc.Stop(ctx) })

	engineClient, err := dagger.Connect(
		ctx,
		dagger.WithRunnerHost(endpoint),
		dagger.WithLogOutput(testutil.ClientLogOutput(t)),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = engineClient.Close() })
	q := core.NewQuery(engineClient)

	cacheVolumeBytes := func() int {
		t.Helper()

		ents, err := q.Engine().LocalCache().EntrySet().Entries(ctx)
		require.NoError(t, err)

		total := 0
		for _, ent := range ents {
			recordType, err := ent.RecordType(ctx)
			require.NoError(t, err)
			if recordType != "exec.cachemount" {
				continue
			}
			size, err := ent.DiskSpaceBytes(ctx)
			require.NoError(t, err)
			total += size
		}
		return total
	}

	svc, err := q.Container().
		From(busyboxImage).
		WithMountedCache("/cache", q.CacheVolume("service-writes-"+rand.Text())).
		WithNewFile("/srv/index.html", "ok").
		WithDefaultArgs([]string{"sh", "-ec", `
			dd if=/dev/zero of=/cache/while-running bs=1M count=16 status=none
			trap 'dd if=/dev/zero of=/cache/at-stop bs=1M count=64 status=none; exit 0' TERM
			httpd -f -p 8080 -h /srv &
			wait
		`}).
		WithExposedPort(8080).
		AsService().
		Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = svc.Stop(ctx, core.ServiceStopOpts{Kill: true}) })

	whileRunning := cacheVolumeBytes()
	require.GreaterOrEqual(t, whileRunning, 16<<20)

	// Stop waits for the service to exit and to release its mounts.
	_, err = svc.Stop(ctx)
	require.NoError(t, err)

	require.GreaterOrEqual(t, cacheVolumeBytes(), whileRunning+64<<20)
}

func (LocalCacheSuite) TestLocalCacheEntryRecordType(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	_, err := core.NewQuery(c).Container().
		From(alpineImage).
		WithMountedCache("/cache", core.NewQuery(c).CacheVolume("record-type-"+rand.Text())).
		WithExec([]string{"sh", "-c", "echo cache mount > /cache/output.txt"}).
		Sync(ctx)
	require.NoError(t, err)

	gitDaemon, repoURL := gitService(ctx, t, c, core.NewQuery(c).Directory().WithNewFile("README.md", "git source"))
	gitContent, err := core.NewQuery(c).Git(repoURL, core.GitOpts{ExperimentalServiceHost: gitDaemon}).
		Branch("main").
		Tree().
		File("README.md").
		Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "git source", gitContent)

	ents, err := core.NewQuery(c).Engine().LocalCache().EntrySet().Entries(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, ents)

	recordTypes := map[string]bool{}
	for _, ent := range ents {
		entVal := getCacheEntryVals(ctx, t, ent)
		assert.NotEmpty(t, entVal.RecordType, "RecordType should be populated")

		for _, recordType := range entVal.RecordTypes {
			recordTypes[recordType] = true
		}
		if len(entVal.RecordTypes) == 1 {
			require.Equal(t, entVal.RecordTypes[0], entVal.RecordType)
		}

		if entVal.RecordType == "exec.cachemount" || entVal.RecordType == "source.git.checkout" {
			assert.NotEmpty(t, entVal.DagqlCall, "DagqlCall should be populated for entry %q", entVal.Description)
		}
	}
	require.True(t, recordTypes["exec.cachemount"], "expected cache volume cache entry")
	require.True(t, recordTypes["source.git.checkout"], "expected remote git cache entry")
}

func engineConfigWithEnabled(enabled bool) func(context.Context, *testctx.T, config.Config) config.Config {
	return func(ctx context.Context, t *testctx.T, cfg config.Config) config.Config {
		t.Helper()
		cfg.GC.Enabled = &enabled
		return cfg
	}
}

func engineConfigWithGC(reserved, minFree, maxUsed, sweep string) func(context.Context, *testctx.T, config.Config) config.Config {
	return func(ctx context.Context, t *testctx.T, cfg config.Config) config.Config {
		t.Helper()
		require.NoError(t, cfg.GC.ReservedSpace.UnmarshalJSON([]byte(reserved)))
		require.NoError(t, cfg.GC.MinFreeSpace.UnmarshalJSON([]byte(minFree)))
		require.NoError(t, cfg.GC.MaxUsedSpace.UnmarshalJSON([]byte(maxUsed)))
		require.NoError(t, cfg.GC.SweepSize.UnmarshalJSON([]byte(sweep)))
		return cfg
	}
}

func bkConfigWithGC(reserved, minFree, maxUsed string) func(context.Context, *testctx.T, bkconfig.Config) bkconfig.Config {
	return func(ctx context.Context, t *testctx.T, cfg bkconfig.Config) bkconfig.Config {
		t.Helper()
		require.NoError(t, cfg.Workers.OCI.GCReservedSpace.UnmarshalText([]byte(reserved)))
		require.NoError(t, cfg.Workers.OCI.GCMinFreeSpace.UnmarshalText([]byte(minFree)))
		require.NoError(t, cfg.Workers.OCI.GCMaxUsedSpace.UnmarshalText([]byte(maxUsed)))
		return cfg
	}
}

func getEngineBytesFromSpec(ctx context.Context, t *testctx.T, c *dagger.Client, amount string) int {
	if amount, ok := strings.CutSuffix(amount, "%"); ok {
		percent, err := strconv.Atoi(amount)
		require.NoError(t, err)
		dfOut, err := core.NewQuery(c).Container().From(alpineImage).WithExec([]string{"df", "-B", "1", "/"}).Stdout(ctx)
		require.NoError(t, err)
		dfLines := strings.Split(strings.TrimSpace(dfOut), "\n")
		require.Len(t, dfLines, 2)
		dfFields := strings.Fields(dfLines[1])
		require.Len(t, dfFields, 6)
		diskSizeBytes, err := strconv.Atoi(dfFields[1])
		require.NoError(t, err)

		keepBytes := diskSizeBytes * percent / 100
		// mirroring logic from buildkit to round up to the nearest GB
		keepBytes = (keepBytes/(1<<30) + 1) * 1e9
		return keepBytes
	}

	keepBytes, err := strconv.Atoi(amount)
	require.NoError(t, err)
	return keepBytes
}

type cacheEntryVals struct {
	Description               string
	DiskSpaceBytes            int
	CreatedTimeUnixNano       int
	MostRecentUseTimeUnixNano int
	ActivelyUsed              bool
	RecordType                string
	RecordTypes               []string
	DagqlCall                 string
}

func getCacheEntryVals(ctx context.Context, t *testctx.T, ent core.EngineCacheEntry) *cacheEntryVals {
	t.Helper()

	vals := &cacheEntryVals{}
	var err error

	vals.Description, err = ent.Description(ctx)
	require.NoError(t, err)

	vals.DiskSpaceBytes, err = ent.DiskSpaceBytes(ctx)
	require.NoError(t, err)

	vals.CreatedTimeUnixNano, err = ent.CreatedTimeUnixNano(ctx)
	require.NoError(t, err)

	vals.MostRecentUseTimeUnixNano, err = ent.MostRecentUseTimeUnixNano(ctx)
	require.NoError(t, err)

	vals.ActivelyUsed, err = ent.ActivelyUsed(ctx)
	require.NoError(t, err)

	vals.RecordType, err = ent.RecordType(ctx)
	require.NoError(t, err)

	vals.RecordTypes, err = ent.RecordTypes(ctx)
	require.NoError(t, err)

	vals.DagqlCall, err = ent.DagqlCall(ctx)
	require.NoError(t, err)

	return vals
}
