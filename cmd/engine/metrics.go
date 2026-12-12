package main

import (
	"context"
	"net/http"
	"os"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/server"
	"github.com/dagger/dagger/engine/slog"
)

var (
	connectedClientsGauge = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "dagger_connected_clients",
		Help: "Number of currently connected clients",
	})

	dagqlCacheEntriesGauge = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "dagger_dagql_cache_entries",
		Help: "Number of entries in the dagql cache",
	})

	localCacheTotalDiskSizeGauge = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "dagger_local_cache_total_disk_size_bytes",
		Help: "Total disk space consumed by the local cache in bytes",
	})

	localCacheEntriesGauge = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "dagger_local_cache_entries",
		Help: "Number of entries in the local cache",
	})

	localCacheCorruptDBResetGauge = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "dagger_local_cache_corrupt_db_reset",
		Help: "If set, the local cache database was found to be corrupt and reset",
	})
)

// execOutputCounters count what became of the outputs of the execs the engine
// ran, by what the process did to the mount (outcome: kept the mount's input,
// wrote to it, left a root that differs from the input's, or unknown) and the kind of mount (core.ExecOutputStats).
func execOutputCounters() []prometheus.Collector {
	var counters []prometheus.Collector
	for _, outcome := range []struct {
		name  string
		count func(core.ExecOutputStats) []uint64
	}{
		{"kept", func(s core.ExecOutputStats) []uint64 { return s.Kept[:] }},
		{"written", func(s core.ExecOutputStats) []uint64 { return s.Written[:] }},
		{"root_differs", func(s core.ExecOutputStats) []uint64 { return s.RootDiffers[:] }},
		{"unknown", func(s core.ExecOutputStats) []uint64 { return s.Unknown[:] }},
	} {
		for i, kind := range core.ExecOutputKindNames {
			counters = append(counters, prometheus.NewCounterFunc(prometheus.CounterOpts{
				Name:        "dagger_exec_outputs_total",
				Help:        "Outputs of writable mounts of execs, by what the process did to the mount",
				ConstLabels: prometheus.Labels{"outcome": outcome.name, "mount": kind},
			}, func() float64 {
				return float64(outcome.count(core.ReadExecOutputStats())[i])
			}))
		}
	}
	return counters
}

// setupMetricsServer starts an HTTP server to expose Prometheus metrics
func setupMetricsServer(ctx context.Context, srv *server.Server, addr string) error {
	if err := prometheus.Register(connectedClientsGauge); err != nil {
		return err
	}
	if err := prometheus.Register(dagqlCacheEntriesGauge); err != nil {
		return err
	}
	if err := prometheus.Register(newDagqlCacheMetadataCollector(srv.DagqlCacheMetadataEstimate)); err != nil {
		return err
	}
	if err := prometheus.Register(newExternalMemoryCollector(srv.ExternalMemory)); err != nil {
		return err
	}
	if err := prometheus.Register(newSharedCallCollector(srv.DagqlSharedCallStats)); err != nil {
		return err
	}
	if err := prometheus.Register(localCacheTotalDiskSizeGauge); err != nil {
		return err
	}
	if err := prometheus.Register(localCacheEntriesGauge); err != nil {
		return err
	}
	if err := prometheus.Register(localCacheCorruptDBResetGauge); err != nil {
		return err
	}
	for _, counter := range execOutputCounters() {
		if err := prometheus.Register(counter); err != nil {
			return err
		}
	}

	// Only update local cache metrics at most every 5 minutes to avoid excessive holding
	// of buildkit's DiskUsage lock.
	// Support an override of the default 5 minute interval; mainly used now so integ tests
	// don't have to wait 5 minutes for the metrics to be updated.
	cacheMetricsInterval := 5 * time.Minute
	if intervalStr, ok := os.LookupEnv("_EXPERIMENTAL_DAGGER_METRICS_CACHE_UPDATE_INTERVAL"); ok {
		if interval, err := time.ParseDuration(intervalStr); err == nil {
			cacheMetricsInterval = interval
		} else {
			slog.Warn("invalid _EXPERIMENTAL_DAGGER_METRICS_CACHE_UPDATE_INTERVAL value, using default 5 minutes", "error", err)
		}
	}
	go func() {
		updateMetrics := func() {
			entrySet, err := srv.EngineLocalCacheEntries(ctx)
			if err == nil {
				localCacheTotalDiskSizeGauge.Set(float64(entrySet.DiskSpaceBytes))
				localCacheEntriesGauge.Set(float64(entrySet.EntryCount))
			} else {
				slog.Error("failed to get local cache entries for prometheus metrics", "error", err)
			}
		}

		// do an initial update immediately
		updateMetrics()

		ticker := time.NewTicker(cacheMetricsInterval)
		for {
			select {
			case <-ctx.Done():
				slog.Info("metrics server context done, stopping cache metrics updates")
				return
			case <-ticker.C:
				updateMetrics()
			}
		}
	}()

	// Set up HTTP server
	http.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		connectedClientsGauge.Set(float64(srv.ConnectedClients()))
		dagqlCacheEntriesGauge.Set(float64(srv.DagqlCacheEntries()))

		var dbReset float64
		if srv.CorruptDBReset() {
			dbReset = 1
		}
		localCacheCorruptDBResetGauge.Set(dbReset)

		promhttp.Handler().ServeHTTP(w, r)
	})

	// Start server in a goroutine
	go func() {
		if err := http.ListenAndServe(addr, nil); err != nil {
			slog.Error("metrics server failed", "error", err)
		}
	}()

	slog.Info("metrics server started", "address", addr)
	return nil
}

// dagqlCacheMetadataCollector reports the dagql cache's memory estimate and
// each term it is built from. It reads the estimate once for each scrape and
// emits every metric from that one reading, so the terms of a response are
// those of the estimate it shows, however many scrapes overlap.
type dagqlCacheMetadataCollector struct {
	read  func() dagql.CacheMetadataEstimate
	descs []*prometheus.Desc
	// structureDesc, refreshDesc and sinceRefreshDesc report the estimate's state
	// term by structure, when the pass that found those completed, and the part
	// of the term that the results that joined or left since it hold.
	structureDesc, refreshDesc, sinceRefreshDesc *prometheus.Desc
	// graphMapEntriesDesc and graphMapRemovedDesc report, for each map of the
	// graph that a prune may rebuild, its length and the keys deleted from it
	// since it was made.
	graphMapEntriesDesc, graphMapRemovedDesc *prometheus.Desc
}

// The metrics of the collector, in the order it emits them.
var dagqlCacheMetadataMetrics = []struct{ name, help string }{
	{"dagger_dagql_cache_metadata_estimated_bytes", "Memory estimate for the dagql cache in bytes: the counts below, each weighed by its bytes, added to the byte terms"},
	{"dagger_dagql_cache_metadata_results", "Number of results the dagql cache holds, a term of its memory estimate"},
	{"dagger_dagql_cache_metadata_terms", "Number of terms in the dagql cache's equivalence graph, a term of its memory estimate"},
	{"dagger_dagql_cache_metadata_class_slots", "Number of equivalence class slots in the dagql cache, a term of its memory estimate"},
	{"dagger_dagql_cache_metadata_digests", "Number of digests in the dagql cache's digest index, a term of its memory estimate"},
	{"dagger_dagql_cache_metadata_edges", "Number of dependency edges between the dagql cache's results, a term of its memory estimate"},
	{"dagger_dagql_cache_metadata_offer_owner_bytes", "Bytes the dagql cache's offer owners hold, a term of its memory estimate"},
	{"dagger_dagql_cache_metadata_payload_bytes", "Bytes the values of the dagql cache's results hold, a term of its memory estimate"},
	{"dagger_dagql_cache_metadata_frame_bytes", "Bytes the call frames of the dagql cache's results hold, a term of its memory estimate"},
	{"dagger_dagql_cache_metadata_state_bytes", "Bytes the dagql cache charges for its results' snapshot, lazy evaluation and complete-part state, a term of its memory estimate. A result is charged for a structure it makes after it joins the cache when the next metadata prune snapshot or usage measurement reaches it, so the term can be short of what the results hold until then"},
	{"dagger_dagql_cache_metadata_usage_bytes", "Bytes the dagql cache charges for the usage maps of its results (the sizes and record types published for the identities each owns), a term of its memory estimate"},
	{"dagger_dagql_cache_metadata_usage_chain_bytes", "Bytes the dagql cache's memo of snapshot chains takes, kept from one usage pass to the next and not freed by removing results, a term of its memory estimate"},
	{"dagger_dagql_cache_metadata_observed_bytes", "Bytes the dagql cache's observed records take: each record and each list of paths that records share, and the maps that hold them, a term of its memory estimate"},
	{"dagger_dagql_cache_metadata_external_bytes", "Bytes the engine holds in memory for the snapshots the dagql cache's results own, a term of its memory estimate"},
}

func newDagqlCacheMetadataCollector(read func() dagql.CacheMetadataEstimate) *dagqlCacheMetadataCollector {
	c := &dagqlCacheMetadataCollector{read: read}
	for _, m := range dagqlCacheMetadataMetrics {
		c.descs = append(c.descs, prometheus.NewDesc(m.name, m.help, nil, nil))
	}
	c.structureDesc = prometheus.NewDesc("dagger_dagql_cache_metadata_state_structure_bytes",
		"Bytes of the state term for a structure, as the last pass that visited every result of the dagql cache (a metadata prune snapshot or a usage measurement) found them", []string{"structure"}, nil)
	c.refreshDesc = prometheus.NewDesc("dagger_dagql_cache_metadata_state_refresh_unix_seconds",
		"When the last pass that visited every result of the dagql cache and charged it for its state completed, in Unix seconds; 0 before the first. The state term does not follow structures that results make after this until the next such pass", nil, nil)
	c.sinceRefreshDesc = prometheus.NewDesc("dagger_dagql_cache_metadata_state_bytes_since_refresh",
		"Bytes of the state term that the results that joined or left the dagql cache since the last such pass hold, and what passes that stopped charged: the term less the sum of its structures", nil, nil)
	c.graphMapEntriesDesc = prometheus.NewDesc("dagger_dagql_cache_graph_map_entries",
		"Entries a map of the dagql cache's graph holds. The estimate does not charge the maps by this: a profile of the engine's heap is read against it, since the tables a map holds depend on how many entries it has held", []string{"map"}, nil)
	c.graphMapRemovedDesc = prometheus.NewDesc("dagger_dagql_cache_graph_map_removed",
		"Keys deleted from a map of the dagql cache's graph since it was made, at the cache's start or at its last rebuild after a prune. The map held at most its length plus this many entries since then, and a prune rebuilds it when the tables of that number reach twice the tables of its length; the tables it actually holds can differ from those of this count", []string{"map"}, nil)
	return c
}

func (c *dagqlCacheMetadataCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, desc := range c.descs {
		ch <- desc
	}
	ch <- c.structureDesc
	ch <- c.refreshDesc
	ch <- c.sinceRefreshDesc
	ch <- c.graphMapEntriesDesc
	ch <- c.graphMapRemovedDesc
}

func (c *dagqlCacheMetadataCollector) Collect(ch chan<- prometheus.Metric) {
	estimate := c.read()
	// In the order of dagqlCacheMetadataMetrics.
	for i, value := range []float64{
		float64(estimate.EstimatedBytes),
		float64(estimate.ResultCount),
		float64(estimate.TermCount),
		float64(estimate.ClassSlotCount),
		float64(estimate.DigestCount),
		float64(estimate.EdgeCount),
		float64(estimate.OfferOwnerBytes),
		float64(estimate.PayloadBytes),
		float64(estimate.FrameBytes),
		float64(estimate.StateBytes),
		float64(estimate.UsageBytes),
		float64(estimate.UsageChainBytes),
		float64(estimate.ObservedBytes),
		float64(estimate.ExternalBytes),
	} {
		ch <- prometheus.MustNewConstMetric(c.descs[i], prometheus.GaugeValue, value)
	}
	byStructure := int64(0)
	for i, bytes := range estimate.StateByStructure {
		byStructure += bytes
		ch <- prometheus.MustNewConstMetric(c.structureDesc, prometheus.GaugeValue, float64(bytes), dagql.StateStructureName(i))
	}
	ch <- prometheus.MustNewConstMetric(c.refreshDesc, prometheus.GaugeValue, float64(estimate.StateRefreshedUnixNano)/1e9)
	ch <- prometheus.MustNewConstMetric(c.sinceRefreshDesc, prometheus.GaugeValue, float64(estimate.StateBytes-byStructure))
	for i := range dagql.GraphMapCount {
		name := dagql.GraphMapName(i)
		ch <- prometheus.MustNewConstMetric(c.graphMapEntriesDesc, prometheus.GaugeValue, float64(estimate.GraphMapEntries[i]), name)
		ch <- prometheus.MustNewConstMetric(c.graphMapRemovedDesc, prometheus.GaugeValue, float64(estimate.GraphMapRemoved[i]), name)
	}
}

// sharedCallCollector reports how calls shared runs across sessions: the calls
// that waited on a run of another session, those of them that had to run the
// call themselves afterwards by reason, and how long those had waited.
type sharedCallCollector struct {
	read                                                                     func() dagql.SharedCallStats
	joinsDesc, releasesDesc, releaseWaitDesc, runningDesc, cycleRefusalsDesc *prometheus.Desc
}

func newSharedCallCollector(read func() dagql.SharedCallStats) *sharedCallCollector {
	return &sharedCallCollector{
		read: read,
		joinsDesc: prometheus.NewDesc("dagger_shared_call_joins_total",
			"Calls that waited on a run of another session", nil, nil),
		releasesDesc: prometheus.NewDesc("dagger_shared_call_releases_total",
			"Calls that waited on a run of another session and then had to run the call themselves, by reason", []string{"reason"}, nil),
		releaseWaitDesc: prometheus.NewDesc("dagger_shared_call_release_wait_seconds_total",
			"Seconds that the calls counted as released had waited on the runs they were released from", nil, nil),
		runningDesc: prometheus.NewDesc("dagger_shared_call_running",
			"Runs that take calls of other sessions now", nil, nil),
		cycleRefusalsDesc: prometheus.NewDesc("dagger_shared_call_cycle_refusals_total",
			"Calls that were refused a run of another session because waiting on it would have closed a cycle, and ran the call themselves without waiting", nil, nil),
	}
}

func (c *sharedCallCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.joinsDesc
	ch <- c.releasesDesc
	ch <- c.releaseWaitDesc
	ch <- c.runningDesc
	ch <- c.cycleRefusalsDesc
}

func (c *sharedCallCollector) Collect(ch chan<- prometheus.Metric) {
	stats := c.read()
	ch <- prometheus.MustNewConstMetric(c.joinsDesc, prometheus.CounterValue, float64(stats.Joins))
	for reason, n := range stats.Releases {
		ch <- prometheus.MustNewConstMetric(c.releasesDesc, prometheus.CounterValue, float64(n), reason)
	}
	ch <- prometheus.MustNewConstMetric(c.releaseWaitDesc, prometheus.CounterValue, stats.ReleaseWait.Seconds())
	ch <- prometheus.MustNewConstMetric(c.runningDesc, prometheus.GaugeValue, float64(stats.Running))
	ch <- prometheus.MustNewConstMetric(c.cycleRefusalsDesc, prometheus.CounterValue, float64(stats.CycleRefusals))
}

// externalMemoryCollector reports the two sources of the external bytes of the
// dagql cache's memory estimate, what the snapshot manager's maps hold and what
// containerd's metadata databases hold, and the groups of maps that the first
// adds up. It reads them once for one scrape, so the groups add up to the
// manager's gauge of the same response. The estimate's own external bytes are
// read by the other collector, at another moment of the scrape, so while the
// engine writes they and these gauges can differ by what changed in between.
type externalMemoryCollector struct {
	read                                  func() server.ExternalMemory
	snapshotManagerDesc, dbDesc, partDesc *prometheus.Desc
}

func newExternalMemoryCollector(read func() server.ExternalMemory) *externalMemoryCollector {
	return &externalMemoryCollector{
		read: read,
		snapshotManagerDesc: prometheus.NewDesc("dagger_dagql_cache_metadata_external_snapshot_manager_bytes",
			"Bytes the snapshot manager's maps hold, a part of the external bytes of the dagql cache's memory estimate", nil, nil),
		dbDesc: prometheus.NewDesc("dagger_dagql_cache_metadata_external_metadata_db_bytes",
			"Bytes containerd's in-memory metadata databases hold, a part of the external bytes of the dagql cache's memory estimate", nil, nil),
		partDesc: prometheus.NewDesc("dagger_dagql_cache_metadata_external_snapshot_manager_part_bytes",
			"Bytes a group of the snapshot manager's maps holds, which add up to the snapshot manager's bytes", []string{"part"}, nil),
	}
}

func (c *externalMemoryCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.snapshotManagerDesc
	ch <- c.dbDesc
	ch <- c.partDesc
}

func (c *externalMemoryCollector) Collect(ch chan<- prometheus.Metric) {
	m := c.read()
	ch <- prometheus.MustNewConstMetric(c.snapshotManagerDesc, prometheus.GaugeValue, float64(m.SnapshotManager()))
	ch <- prometheus.MustNewConstMetric(c.dbDesc, prometheus.GaugeValue, float64(m.MetadataDB))
	for _, part := range m.SnapshotManagerParts {
		ch <- prometheus.MustNewConstMetric(c.partDesc, prometheus.GaugeValue, float64(part.Bytes), part.Name)
	}
}
