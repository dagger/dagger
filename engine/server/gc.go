package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/config"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	bkclient "github.com/dagger/dagger/internal/buildkit/client"
	bkconfig "github.com/dagger/dagger/internal/buildkit/cmd/buildkitd/config"
	"github.com/dagger/dagger/internal/buildkit/util/bklog"
	"github.com/dagger/dagger/internal/buildkit/util/disk"

	"github.com/dagger/dagger/core"
)

type dagqlCachePrunePolicy = dagql.CachePrunePolicy

const (
	localCacheSessionGCThrottle                 = time.Minute
	localCachePressureCheckEvery                = 5 * time.Second
	localCachePressureGCThrottle                = 30 * time.Second
	dagqlCacheDefaultMaxEstimatedBytes    int64 = 4 << 30
	dagqlCacheDefaultTargetEstimatedBytes int64 = 3 << 30
)

type localCacheGCReason uint8

const (
	localCacheGCScheduled localCacheGCReason = iota
	localCacheGCMonitor
	localCacheGCGracefulShutdown
)

// resolveDagqlCacheGCConfig resolves the ceiling of the dagql cache's memory
// estimate, and the size a prune brings it down to. An operator's value is
// used as it is. A field the operator left unset takes the fixed default, so
// that every configuration that is valid with the fixed defaults stays so.
// Only when the operator set neither field are the limits shares of memory,
// the engine's memory (engineMemory), and only when it is known (not 0).
func resolveDagqlCacheGCConfig(gcCfg config.GCConfig, bkCfg bkconfig.GCConfig, memory int64) (enabled bool, maximumBytes, targetBytes int64, _ error) {
	defaultMaximum, defaultTarget := dagqlCacheDefaultMaxEstimatedBytes, dagqlCacheDefaultTargetEstimatedBytes
	if memory > 0 && gcCfg.DagqlCache.MaxEstimatedBytes == 0 && gcCfg.DagqlCache.TargetEstimatedBytes == 0 {
		defaultMaximum = percentOf(memory, dagqlCacheMaxMemoryPercent)
		defaultTarget = percentOf(memory, dagqlCacheTargetMemoryPercent)
	}
	maximumBytes = gcCfg.DagqlCache.MaxEstimatedBytes
	if maximumBytes == 0 {
		maximumBytes = defaultMaximum
	}
	targetBytes = gcCfg.DagqlCache.TargetEstimatedBytes
	if targetBytes == 0 {
		targetBytes = defaultTarget
	}
	if maximumBytes <= 0 {
		return false, 0, 0, fmt.Errorf(
			"gc.dagqlCache.maxEstimatedBytes must be positive (resolved maxEstimatedBytes=%d, targetEstimatedBytes=%d)",
			maximumBytes,
			targetBytes,
		)
	}
	if targetBytes <= 0 || targetBytes >= maximumBytes {
		return false, 0, 0, fmt.Errorf(
			"gc.dagqlCache.targetEstimatedBytes must be positive and lower than maxEstimatedBytes (resolved maxEstimatedBytes=%d, targetEstimatedBytes=%d)",
			maximumBytes,
			targetBytes,
		)
	}
	enabled = true
	if gcCfg.Enabled != nil && !*gcCfg.Enabled {
		enabled = false
	}
	if bkCfg.GC != nil && !*bkCfg.GC {
		enabled = false
	}
	return enabled, maximumBytes, targetBytes, nil
}

func (srv *Server) EngineLocalCachePolicy() *dagqlCachePrunePolicy {
	return srv.workerDefaultGCPolicy
}

// Return all the cache entries in the local cache. No support for filtering yet.
func (srv *Server) EngineLocalCacheEntries(ctx context.Context) (*core.EngineCacheEntrySet, error) {
	entries := srv.engineCache.UsageEntriesAll(ctx)
	set := engineCacheEntrySetFromUsage(entries)
	dirEntries, err := srv.cacheVolumeDirEntries(ctx)
	if err != nil {
		return nil, err
	}
	addEngineCacheEntries(set, dirEntries)
	return set, nil
}

// addEngineCacheEntries adds entries to set, keeping its totals.
func addEngineCacheEntries(set *core.EngineCacheEntrySet, entries []*core.EngineCacheEntry) {
	for _, entry := range entries {
		set.EntriesList = append(set.EntriesList, entry)
		set.DiskSpaceBytes += entry.DiskSpaceBytes
	}
	set.EntryCount = len(set.EntriesList)
}

// Prune the local cache of releaseable entries. With no options, preserve the
// legacy behavior of pruning all releasable disk cache entries. Explicit disk
// and structural controls run only their respective stages; UseDefaultPolicy
// runs both configured stages when automatic GC is enabled.
func (srv *Server) PruneEngineLocalCacheEntries(ctx context.Context, opts core.EngineCachePruneOptions) (*core.EngineCacheEntrySet, error) {
	srv.gcmu.Lock()
	defer srv.gcmu.Unlock()
	srv.metadataPruneMonitorBlocked.Store(false)
	srv.releaseIdleSharedMounts(ctx)

	pruneDisk, pruneMetadata := engineLocalCachePruneModes(opts, srv.localCacheGCEnabled)
	var maximumEstimatedBytes, targetEstimatedBytes int64
	if pruneMetadata {
		var err error
		maximumEstimatedBytes, targetEstimatedBytes, err = resolveEngineLocalCacheMetadataPruneOptions(
			srv.dagqlCacheMaxEstimatedBytes,
			srv.dagqlCacheTargetEstimatedBytes,
			opts,
		)
		if err != nil {
			return nil, err
		}
	}

	var (
		report     dagql.CachePruneReport
		dirRemoved []*core.EngineCacheEntry
		rerr       error
	)
	if pruneDisk {
		dstat, _ := disk.GetDiskStat(srv.rootDir)
		prunePolicies, err := resolveEngineLocalCachePrunePolicies(
			srv.workerGCPolicies,
			opts,
			dstat,
		)
		if err != nil {
			return nil, err
		}
		report, err = srv.engineCache.Prune(ctx, prunePolicies)
		srv.emitPruneEvent(report.DroppedEdges)
		if err != nil {
			rerr = errors.Join(rerr, fmt.Errorf("failed to prune dagql cache: %w", err))
		}

		// The cache volume directory has its own space limits, so explicit
		// space overrides, which are about the engine's state disk, leave it
		// alone. With no options, a prune empties it of every volume not in
		// use; with the default policy, it applies the directory's own.
		if maxUsed, reserved, minFree, target := trimmedPruneOpts(opts); maxUsed == "" && reserved == "" && minFree == "" && target == "" {
			dirReport, err := srv.collectCacheVolumeDir(ctx, !opts.UseDefaultPolicy)
			rerr = errors.Join(rerr, err)
			for _, e := range dirReport.Removed {
				dirRemoved = append(dirRemoved, cacheVolumeDirEntry(e))
			}
		}
	}

	if pruneMetadata {
		metadataReport, err := srv.engineCache.PruneMetadataEstimate(ctx, maximumEstimatedBytes, targetEstimatedBytes)
		srv.emitPruneEvent(metadataReport.DroppedEdges)
		if metadataReport.RemovedPersistedRootCount > 0 {
			// The caller doesn't wait for the return, which starts once
			// the call is over, the snapshot cleanup and the response
			// built, and whether it ended in an error or not.
			defer srv.memoryReturner.returnLater()
		}
		if err != nil {
			rerr = errors.Join(rerr, fmt.Errorf("failed to prune dagql cache metadata: %w", err))
		}
	}
	// Like a GC pass, an explicit prune also reclaims data released outside
	// any prune, even when it removes no entries itself.
	if err := srv.snapshotGarbage.CollectIfPending(ctx); err != nil {
		rerr = errors.Join(rerr, fmt.Errorf("collect snapshot garbage: %w", err))
	}
	if rerr != nil {
		return nil, rerr
	}
	set := &core.EngineCacheEntrySet{}
	if len(report.Entries) > 0 {
		set = engineCacheEntrySetFromUsage(report.Entries)
	}
	addEngineCacheEntries(set, dirRemoved)
	return set, nil
}

func engineLocalCachePruneModes(opts core.EngineCachePruneOptions, automaticGCEnabled bool) (disk, metadata bool) {
	explicitMetadata := opts.MaxEstimatedBytes != nil || opts.TargetEstimatedBytes != nil
	metadata = explicitMetadata || (opts.UseDefaultPolicy && automaticGCEnabled)
	maxUsedSpace, reservedSpace, minFreeSpace, targetSpace := trimmedPruneOpts(opts)
	hasDiskOptions := maxUsedSpace != "" || reservedSpace != "" || minFreeSpace != "" || targetSpace != ""

	// Preserve the legacy no-option prune-all behavior, while ensuring that a
	// structural-only request does not run that implicit disk stage first.
	disk = opts.UseDefaultPolicy || hasDiskOptions || !explicitMetadata
	return disk, metadata
}

func resolveEngineLocalCacheMetadataPruneOptions(
	defaultMaximumBytes,
	defaultTargetBytes int64,
	opts core.EngineCachePruneOptions,
) (maximumBytes, targetBytes int64, _ error) {
	maximumBytes = defaultMaximumBytes
	targetBytes = defaultTargetBytes
	if opts.MaxEstimatedBytes != nil {
		maximumBytes = *opts.MaxEstimatedBytes
	}
	if opts.TargetEstimatedBytes != nil {
		targetBytes = *opts.TargetEstimatedBytes
	}

	if maximumBytes <= 0 {
		return 0, 0, fmt.Errorf(
			"maxEstimatedBytes must be positive (resolved maxEstimatedBytes=%d, targetEstimatedBytes=%d)",
			maximumBytes,
			targetBytes,
		)
	}
	if targetBytes <= 0 || targetBytes >= maximumBytes {
		return 0, 0, fmt.Errorf(
			"targetEstimatedBytes must be positive and lower than maxEstimatedBytes (resolved maxEstimatedBytes=%d, targetEstimatedBytes=%d)",
			maximumBytes,
			targetBytes,
		)
	}
	return maximumBytes, targetBytes, nil
}

func trimmedPruneOpts(opts core.EngineCachePruneOptions) (maxUsedSpace, reservedSpace, minFreeSpace, targetSpace string) {
	return strings.TrimSpace(opts.MaxUsedSpace),
		strings.TrimSpace(opts.ReservedSpace),
		strings.TrimSpace(opts.MinFreeSpace),
		strings.TrimSpace(opts.TargetSpace)
}

func engineCacheEntrySetFromUsage(entries []dagql.CacheUsageEntry) *core.EngineCacheEntrySet {
	set := &core.EngineCacheEntrySet{}
	for _, entry := range entries {
		ent := &core.EngineCacheEntry{
			Description:               entry.Description,
			DiskSpaceBytes:            int(entry.SizeBytes),
			CreatedTimeUnixNano:       int(entry.CreatedTimeUnixNano),
			MostRecentUseTimeUnixNano: int(entry.MostRecentUseTimeUnixNano),
			ActivelyUsed:              entry.ActivelyUsed,
			RecordType:                entry.RecordType,
			RecordTypes:               entry.RecordTypes,
			DagqlCall:                 entry.DagqlCall,
		}
		set.EntriesList = append(set.EntriesList, ent)
		set.DiskSpaceBytes += int(entry.SizeBytes)
	}
	set.EntryCount = len(set.EntriesList)
	return set
}

func cloneDagqlCachePrunePolicies(in []dagqlCachePrunePolicy) []dagqlCachePrunePolicy {
	out := make([]dagqlCachePrunePolicy, 0, len(in))
	for _, policy := range in {
		policy.Filters = slices.Clone(policy.Filters)
		out = append(out, policy)
	}
	return out
}

func resolveEngineLocalCachePrunePolicies(defaultPolicy []dagqlCachePrunePolicy, opts core.EngineCachePruneOptions, dstat disk.DiskStat) ([]dagqlCachePrunePolicy, error) {
	prunePolicies := []dagqlCachePrunePolicy{{All: true}}
	if opts.UseDefaultPolicy && len(defaultPolicy) > 0 {
		// Copy to avoid mutating the default policy if per-call overrides are set.
		prunePolicies = cloneDagqlCachePrunePolicies(defaultPolicy)
	}

	maxUsedSpace, reservedSpace, minFreeSpace, targetSpace := trimmedPruneOpts(opts)
	if maxUsedSpace != "" || reservedSpace != "" || minFreeSpace != "" || targetSpace != "" {
		if err := applyEngineCachePruneSpaceOverrides(prunePolicies, dstat, maxUsedSpace, reservedSpace, minFreeSpace, targetSpace); err != nil {
			return nil, err
		}
	}
	for i := range prunePolicies {
		prunePolicies[i].CurrentFreeSpace = dstat.Available
	}
	return prunePolicies, nil
}

func applyEngineCachePruneSpaceOverrides(prunePolicies []dagqlCachePrunePolicy, dstat disk.DiskStat, maxUsedSpace, reservedSpace, minFreeSpace, targetSpace string) error {
	var (
		maxUsedSpaceBytes  int64
		hasMaxUsedSpace    bool
		reservedSpaceBytes int64
		hasReservedSpace   bool
		minFreeSpaceBytes  int64
		hasMinFreeSpace    bool
		targetSpaceBytes   int64
		hasTargetSpace     bool
		err                error
	)

	if maxUsedSpace != "" {
		maxUsedSpaceBytes, err = parseEngineCacheDiskSpace("maxUsedSpace", maxUsedSpace, dstat)
		if err != nil {
			return err
		}
		hasMaxUsedSpace = true
	}
	if reservedSpace != "" {
		reservedSpaceBytes, err = parseEngineCacheDiskSpace("reservedSpace", reservedSpace, dstat)
		if err != nil {
			return err
		}
		hasReservedSpace = true
	}
	if minFreeSpace != "" {
		minFreeSpaceBytes, err = parseEngineCacheDiskSpace("minFreeSpace", minFreeSpace, dstat)
		if err != nil {
			return err
		}
		hasMinFreeSpace = true
	}
	if targetSpace != "" {
		targetSpaceBytes, err = parseEngineCacheDiskSpace("targetSpace", targetSpace, dstat)
		if err != nil {
			return err
		}
		hasTargetSpace = true
	}

	for i := range prunePolicies {
		if hasMaxUsedSpace {
			prunePolicies[i].MaxUsedSpace = maxUsedSpaceBytes
		}
		if hasReservedSpace {
			prunePolicies[i].ReservedSpace = reservedSpaceBytes
		}
		if hasMinFreeSpace {
			prunePolicies[i].MinFreeSpace = minFreeSpaceBytes
		}
		if hasTargetSpace {
			prunePolicies[i].TargetSpace = targetSpaceBytes
		}
	}

	return nil
}

func parseEngineCacheDiskSpace(argName, argValue string, dstat disk.DiskStat) (int64, error) {
	var diskSpace bkconfig.DiskSpace
	if err := diskSpace.UnmarshalText([]byte(argValue)); err != nil {
		return 0, fmt.Errorf("invalid %s value %q: %w", argName, argValue, err)
	}
	return diskSpace.AsBytes(dstat), nil
}

func (srv *Server) gc() {
	srv.gcmu.Lock()
	defer srv.gcmu.Unlock()

	ctx := srv.backgroundGCContext()
	if err := srv.gcLocked(ctx, localCacheGCScheduled); err != nil {
		if ctx.Err() != nil {
			bklog.G(ctx).Infof("gc abandoned by the engine's stop: %v", err)
			return
		}
		bklog.G(ctx).Errorf("gc error: %+v", err)
	}
}

// backgroundGCContext is the context of the passes the engine starts on its
// own: at startup, after sessions end, and under disk pressure. It ends when
// the stop begins, so the stop abandons a running pass: a pass can take longer
// than the stop's whole budget, which a stop that keeps its state needs for
// saving the cache.
func (srv *Server) backgroundGCContext() context.Context {
	if srv.shutdownCtx != nil {
		return srv.shutdownCtx
	}
	return context.Background()
}

func (srv *Server) gcAfterSessionCompletion() {
	srv.metadataPruneMonitorBlocked.Store(false)
	// While the engine settles with the remote cache service, its last
	// exports build their layers, and a collection holds containerd's
	// metadata and snapshotter locks, which those builds need, for as long as
	// it removes what the session released: after a long session, seconds of
	// a stop's export. So the pass waits for the settle to end, which the
	// settle's bound guarantees, and then runs. A stop that begins meanwhile
	// abandons it, as it does a running pass.
	srv.sessionLedger.awaitSettle(srv.backgroundGCContext())
	srv.gc()
}

func (srv *Server) gcIfLocalCachePressure() {
	ctx := srv.backgroundGCContext()

	srv.gcmu.Lock()
	defer srv.gcmu.Unlock()

	if !srv.localCachePressureGCNeeded(ctx) {
		return
	}

	if err := srv.gcLocked(ctx, localCacheGCMonitor); err != nil {
		if ctx.Err() != nil {
			bklog.G(ctx).Infof("local cache pressure gc abandoned by the engine's stop: %v", err)
			return
		}
		bklog.G(ctx).Errorf("local cache pressure gc error: %+v", err)
	}
}

func (srv *Server) gcLocked(ctx context.Context, reason localCacheGCReason) error {
	if srv.isShuttingDown() && reason != localCacheGCGracefulShutdown {
		return nil
	}

	var rerr error
	if reason == localCacheGCGracefulShutdown {
		// The directory goes first at shutdown: it's cheap, and it decides
		// whether the directory handed to the next engine stays under its
		// cap.
		rerr = srv.collectCacheVolumeDirAtShutdown(ctx)
	}

	srv.releaseIdleSharedMounts(ctx)
	rerr = errors.Join(rerr, srv.pruneLocalCacheLocked(ctx, reason))
	if reason != localCacheGCGracefulShutdown && srv.localCacheGCEnabled {
		if _, err := srv.collectCacheVolumeDir(ctx, false); err != nil {
			bklog.G(ctx).Errorf("cache volume directory gc error: %+v", err)
			rerr = errors.Join(rerr, err)
		}
	}

	// An abandoned pass, or a stop out of time, doesn't start collecting
	// garbage: containerd removes directories to the end once it starts,
	// whatever the context.
	if err := ctx.Err(); err != nil {
		return errors.Join(rerr, err)
	}

	// A prune collects garbage itself when it removes entries, but leases
	// are also released outside any prune. Collect whatever is still
	// pending regardless of what the policies decided, or that data would
	// stay on disk until some later prune happened to remove an entry.
	// This runs with GC disabled too: disabling GC stops the engine from
	// choosing entries to drop, but nothing references this data anymore.
	if err := srv.snapshotGarbage.CollectIfPending(ctx); err != nil {
		bklog.G(ctx).Errorf("snapshot garbage collection error: %+v", err)
		rerr = errors.Join(rerr, fmt.Errorf("collect snapshot garbage: %w", err))
	}
	return rerr
}

// releaseIdleSharedMounts releases the shared read-only mounts nobody is
// using before a collection: their views hold their snapshots, which the
// collection could otherwise not reclaim until the mounts' linger ran out.
func (srv *Server) releaseIdleSharedMounts(ctx context.Context) {
	releaser, ok := srv.workerCache.(bkcache.ReadOnlyMountReleaser)
	if !ok {
		return
	}
	if err := releaser.ReleaseIdleSharedMounts(); err != nil {
		bklog.G(ctx).WithError(err).Error("failed to release idle shared read-only mounts")
	}
}

func (srv *Server) pruneLocalCacheLocked(ctx context.Context, reason localCacheGCReason) error {
	var rerr error
	if len(srv.workerGCPolicies) > 0 {
		dstat, err := disk.GetDiskStat(srv.rootDir)
		if err != nil {
			bklog.G(ctx).Warnf("disk gc skipped: failed to get disk stats: %+v", err)
			rerr = errors.Join(rerr, fmt.Errorf("get disk stats for gc: %w", err))
		} else {
			// Refresh policy free-space inputs per GC pass. The default policy
			// values are static and must not be mutated in place.
			prunePolicies := cloneDagqlCachePrunePolicies(srv.workerGCPolicies)
			for i := range prunePolicies {
				prunePolicies[i].CurrentFreeSpace = dstat.Available
			}

			report, err := srv.engineCache.Prune(ctx, prunePolicies)
			srv.emitPruneEvent(report.DroppedEdges)
			if err != nil {
				bklog.G(ctx).Errorf("disk gc error: %+v", err)
				rerr = errors.Join(rerr, fmt.Errorf("prune disk cache metadata: %w", err))
			} else if report.ReclaimedBytes > 0 {
				bklog.G(ctx).Debugf("gc cleaned up %d bytes", report.ReclaimedBytes)
			}
		}
	}

	if !srv.localCacheGCEnabled || srv.engineCache == nil {
		return rerr
	}

	estimate := srv.engineCache.MetadataEstimate()
	if estimate.EstimatedBytes <= srv.dagqlCacheMaxEstimatedBytes {
		srv.metadataPruneMonitorBlocked.Store(false)
		return rerr
	}
	if reason == localCacheGCMonitor && srv.metadataPruneMonitorBlocked.Load() {
		return rerr
	}

	// Only what the pass can remove counts: what a running session holds is
	// in the estimate but can't be pruned, and removing everything else for
	// it would empty the cache. A pass that finds the removable bytes under
	// the maximum removes nothing and blocks the monitor, as any pass that
	// can't lower the estimate does.
	report, err := srv.engineCache.PruneMetadataEstimate(
		ctx,
		srv.dagqlCacheMaxEstimatedBytes,
		srv.dagqlCacheTargetEstimatedBytes,
		dagql.WithRemovableOnly(),
	)
	srv.emitPruneEvent(report.DroppedEdges)
	if report.RemovedPersistedRootCount > 0 && reason != localCacheGCGracefulShutdown && ctx.Err() == nil {
		// This pass already runs in the background. The engine is about to
		// exit when the pass runs for the shutdown, or when a stop has
		// abandoned it, and the stop waits for gcmu, which the return holds
		// while it copies databases.
		srv.memoryReturner.returnNow()
	}
	if err != nil {
		bklog.G(ctx).Errorf("dagql metadata gc error: %+v", err)
		return errors.Join(rerr, fmt.Errorf("prune dagql cache metadata: %w", err))
	}
	srv.updateMetadataPruneMonitorBlocked(reason, report)
	return rerr
}

func (srv *Server) updateMetadataPruneMonitorBlocked(reason localCacheGCReason, report dagql.CacheMetadataPruneReport) {
	if report.RemovedPersistedRootCount > 0 || report.AfterPrune.EstimatedBytes <= srv.dagqlCacheMaxEstimatedBytes {
		srv.metadataPruneMonitorBlocked.Store(false)
		return
	}
	if reason == localCacheGCMonitor {
		srv.metadataPruneMonitorBlocked.Store(true)
	}
}

func (srv *Server) startLocalCachePressureGCMonitor() {
	if srv.engineCache == nil || !srv.localCacheGCEnabled {
		return
	}

	go func() {
		ticker := time.NewTicker(localCachePressureCheckEvery)
		defer ticker.Stop()

		for {
			select {
			case <-srv.shutdownCtx.Done():
				return
			case <-ticker.C:
				if srv.localCachePressureGCNeeded(context.Background()) {
					srv.throttledLocalCachePressureGC()
				}
			}
		}
	}()
}

func (srv *Server) localCachePressureGCNeeded(ctx context.Context) bool {
	if srv.isShuttingDown() {
		return false
	}

	diskPressure := false
	if len(srv.workerGCPolicies) > 0 {
		dstat, err := disk.GetDiskStat(srv.rootDir)
		if err != nil {
			bklog.G(ctx).Warnf("disk pressure check skipped: failed to get disk stats: %+v", err)
		} else {
			diskPressure = localCacheDiskPressureGCNeeded(srv.workerGCPolicies, dstat)
		}
	}

	metadataPressure := false
	if srv.localCacheGCEnabled && srv.engineCache != nil && !srv.metadataPruneMonitorBlocked.Load() {
		metadataPressure = srv.engineCache.MetadataEstimate().EstimatedBytes > srv.dagqlCacheMaxEstimatedBytes
	}
	return diskPressure || metadataPressure || srv.cacheVolumeDirPressure(ctx)
}

func localCacheDiskPressureGCNeeded(policies []dagqlCachePrunePolicy, dstat disk.DiskStat) bool {
	for _, policy := range policies {
		if policy.MinFreeSpace > 0 && dstat.Available < policy.MinFreeSpace {
			return true
		}
	}
	return false
}

func getDagqlGCPolicy(cfg config.Config, bkcfg bkconfig.GCConfig, root string) []dagqlCachePrunePolicy {
	if cfg.GC.Enabled != nil && !*cfg.GC.Enabled {
		return nil
	}
	if bkcfg.GC != nil && !*bkcfg.GC {
		return nil
	}

	dstat, _ := disk.GetDiskStat(root)

	policies := cfg.GC.Policies
	if len(policies) == 0 {
		policies = convertBkPolicies(bkcfg.GCPolicy)
	}
	if len(policies) == 0 {
		policies = defaultGCPolicy(cfg, bkcfg, dstat)
	}

	out := make([]dagqlCachePrunePolicy, 0, len(policies))
	for _, policy := range policies {
		info := dagqlCachePrunePolicy{
			Filters:       slices.Clone(policy.Filters),
			All:           policy.All,
			KeepDuration:  policy.KeepDuration.Duration,
			ReservedSpace: policy.ReservedSpace.AsBytes(dstat),
			MaxUsedSpace:  policy.MaxUsedSpace.AsBytes(dstat),
			MinFreeSpace:  policy.MinFreeSpace.AsBytes(dstat),
		}
		if policy.SweepSize != (config.DiskSpace{}) {
			info.TargetSpace = info.MaxUsedSpace - policy.SweepSize.AsBytes(disk.DiskStat{Total: info.MaxUsedSpace - info.ReservedSpace})
			if info.TargetSpace <= 0 { // 0 is a special value indicating to ignore this value
				info.TargetSpace = 1
			}
		}
		out = append(out, info)
	}
	return out
}

func getDefaultDagqlGCPolicy(cfg config.Config, bkcfg bkconfig.GCConfig, root string) *dagqlCachePrunePolicy {
	// the last policy is the default one
	policies := getDagqlGCPolicy(cfg, bkcfg, root)
	if len(policies) == 0 {
		return nil
	}
	policy := policies[len(policies)-1]
	return &policy
}

func defaultGCPolicy(cfg config.Config, bkcfg bkconfig.GCConfig, dstat disk.DiskStat) []config.GCPolicy {
	space := cfg.GC.GCSpace
	if space.IsUnset() {
		space = convertBkSpaceFromConfig(bkcfg)
	}
	if space.IsUnset() {
		space = DetectDefaultGCCap(dstat)
	}

	defaultSpace := config.GCSpace{
		ReservedSpace: space.ReservedSpace,
		MaxUsedSpace:  space.MaxUsedSpace,
		MinFreeSpace:  space.MinFreeSpace,
		SweepSize:     space.SweepSize,
	}

	return []config.GCPolicy{
		{
			Filters: []string{fmt.Sprintf(
				"type==%s,type==%s,type==%s",
				bkclient.UsageRecordTypeLocalSource,
				bkclient.UsageRecordTypeCacheMount,
				bkclient.UsageRecordTypeGitCheckout,
			)},
			KeepDuration: config.Duration{Duration: 48 * time.Hour},
			GCSpace: config.GCSpace{
				MaxUsedSpace: config.DiskSpace{Bytes: 512 * 1e6},
				SweepSize:    space.SweepSize,
			},
		},
		{
			KeepDuration: config.Duration{Duration: 60 * 24 * time.Hour},
			GCSpace:      defaultSpace,
		},
		{
			All:     true,
			GCSpace: defaultSpace,
		},
	}
}

func DetectDefaultGCCap(dstat disk.DiskStat) config.GCSpace {
	reserve := config.DiskSpace{Percentage: diskSpaceReservePercentage}
	if reserve.AsBytes(dstat) > diskSpaceReserveBytes {
		reserve = config.DiskSpace{Bytes: diskSpaceReserveBytes}
	}
	return config.GCSpace{
		ReservedSpace: reserve,
		MinFreeSpace:  config.DiskSpace{Percentage: diskSpaceFreePercentage},
		MaxUsedSpace:  config.DiskSpace{Percentage: diskSpaceMaxPercentage},
		// SweepSize is unset by default, to preserve backwards compat
		// SweepSize: config.DiskSpace{},
	}
}

func convertBkPolicies(bkpolicies []bkconfig.GCPolicy) (policies []config.GCPolicy) {
	for _, policy := range bkpolicies {
		policies = append(policies, config.GCPolicy{
			All:          policy.All,
			Filters:      policy.Filters,
			KeepDuration: config.Duration(policy.KeepDuration),
			GCSpace:      convertBkSpaceFromPolicy(policy),
		})
	}
	return policies
}

func convertBkSpaceFromPolicy(policy bkconfig.GCPolicy) config.GCSpace {
	space := config.GCSpace{
		ReservedSpace: config.DiskSpace(policy.ReservedSpace),
		MaxUsedSpace:  config.DiskSpace(policy.MaxUsedSpace),
		MinFreeSpace:  config.DiskSpace(policy.MinFreeSpace),
	}
	//nolint:staticcheck
	if space.ReservedSpace == (config.DiskSpace{}) && policy.KeepBytes != (bkconfig.DiskSpace{}) {
		space.ReservedSpace = config.DiskSpace(policy.KeepBytes)
	}
	return space
}

func convertBkSpaceFromConfig(cfg bkconfig.GCConfig) config.GCSpace {
	space := config.GCSpace{
		ReservedSpace: config.DiskSpace(cfg.GCReservedSpace),
		MaxUsedSpace:  config.DiskSpace(cfg.GCMaxUsedSpace),
		MinFreeSpace:  config.DiskSpace(cfg.GCMinFreeSpace),
	}
	//nolint:staticcheck
	if space.ReservedSpace == (config.DiskSpace{}) && cfg.GCKeepStorage != (bkconfig.DiskSpace{}) {
		space.ReservedSpace = config.DiskSpace(cfg.GCKeepStorage)
	}
	return space
}

const (
	diskSpaceReservePercentage int64 = 10
	diskSpaceReserveBytes      int64 = 10 * 1e9 // 10GB
	diskSpaceFreePercentage    int64 = 20
	diskSpaceMaxPercentage     int64 = 75
)
