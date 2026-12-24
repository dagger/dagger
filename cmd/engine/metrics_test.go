package main

import (
	"sync/atomic"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/server"
	"github.com/dagger/dagger/engine/snapshots"
)

// The metrics of the dagql cache's memory estimate show the estimate and each
// term it is built from, and each gather of them reads the estimate once, so the
// terms of a response are those of the estimate it shows.
func TestDagqlCacheMetadataCollectorShowsTheTermsOfOneReading(t *testing.T) {
	t.Parallel()

	var reads atomic.Int64
	collector := newDagqlCacheMetadataCollector(func() dagql.CacheMetadataEstimate {
		n := reads.Add(1)
		// Each reading has its own values, so a response that mixed two readings
		// would show terms that no single reading has.
		estimate := dagql.CacheMetadataEstimate{
			ResultCount:     int(100*n + 1),
			TermCount:       int(100*n + 2),
			ClassSlotCount:  int(100*n + 3),
			DigestCount:     int(100*n + 4),
			EdgeCount:       int(100*n + 10),
			OfferOwnerBytes: 100*n + 5,
			PayloadBytes:    100*n + 6,
			FrameBytes:      100*n + 7,
			ExternalBytes:   100*n + 8,
			EstimatedBytes:  100*n + 9,
			StateBytes:      100*n + 11,
			UsageBytes:      100*n + 12,
			UsageChainBytes: 100*n + 13,
			ObservedBytes:   100*n + 14,
			// The structures of the last pass add up to less than the term by
			// what the results that joined since hold.
			StateByStructure:       [dagql.StateStructureCount]int64{100*n + 20, 100*n + 30, 100*n + 40},
			StateRefreshedUnixNano: (1000 + n) * 1e9,
		}
		for i := range dagql.GraphMapCount {
			estimate.GraphMapEntries[i] = 1000*n + int64(i)
			estimate.GraphMapRemoved[i] = 2000*n + int64(i)
		}
		return estimate
	})
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(collector)

	gather := func() map[string]float64 {
		families, err := registry.Gather()
		require.NoError(t, err)
		got := map[string]float64{}
		for _, family := range families {
			if name := family.GetName(); name == "dagger_dagql_cache_metadata_state_structure_bytes" ||
				name == "dagger_dagql_cache_graph_map_entries" || name == "dagger_dagql_cache_graph_map_removed" {
				// One metric for each structure or map, by its label.
				for _, metric := range family.GetMetric() {
					require.Len(t, metric.GetLabel(), 1)
					got[family.GetName()+"/"+metric.GetLabel()[0].GetValue()] = metric.GetGauge().GetValue()
				}
				continue
			}
			require.Len(t, family.GetMetric(), 1, family.GetName())
			got[family.GetName()] = family.GetMetric()[0].GetGauge().GetValue()
		}
		return got
	}
	want := func(n float64) map[string]float64 {
		maps := map[string]float64{
			"dagger_dagql_cache_metadata_estimated_bytes":   100*n + 9,
			"dagger_dagql_cache_metadata_results":           100*n + 1,
			"dagger_dagql_cache_metadata_terms":             100*n + 2,
			"dagger_dagql_cache_metadata_class_slots":       100*n + 3,
			"dagger_dagql_cache_metadata_digests":           100*n + 4,
			"dagger_dagql_cache_metadata_edges":             100*n + 10,
			"dagger_dagql_cache_metadata_offer_owner_bytes": 100*n + 5,
			"dagger_dagql_cache_metadata_payload_bytes":     100*n + 6,
			"dagger_dagql_cache_metadata_frame_bytes":       100*n + 7,
			"dagger_dagql_cache_metadata_external_bytes":    100*n + 8,
			"dagger_dagql_cache_metadata_state_bytes":       100*n + 11,
			"dagger_dagql_cache_metadata_usage_bytes":       100*n + 12,
			"dagger_dagql_cache_metadata_usage_chain_bytes": 100*n + 13,
			"dagger_dagql_cache_metadata_observed_bytes":    100*n + 14,

			"dagger_dagql_cache_metadata_state_structure_bytes/result_snapshots":   100*n + 20,
			"dagger_dagql_cache_metadata_state_structure_bytes/result_lazy":        100*n + 30,
			"dagger_dagql_cache_metadata_state_structure_bytes/row_complete_parts": 100*n + 40,
			"dagger_dagql_cache_metadata_state_refresh_unix_seconds":               1000 + n,
			// The term less its structures: 100n+11 less 300n+90.
			"dagger_dagql_cache_metadata_state_bytes_since_refresh": (100*n + 11) - (300*n + 90),
		}
		// Each map of the graph shows its length and its count of deleted keys.
		for i := range dagql.GraphMapCount {
			name := dagql.GraphMapName(i)
			maps["dagger_dagql_cache_graph_map_entries/"+name] = 1000*n + float64(i)
			maps["dagger_dagql_cache_graph_map_removed/"+name] = 2000*n + float64(i)
		}
		return maps
	}

	// Registering the collector reads nothing; each gather reads once.
	require.Zero(t, reads.Load())
	require.Equal(t, want(1), gather())
	require.EqualValues(t, 1, reads.Load())
	require.Equal(t, want(2), gather())
	require.EqualValues(t, 2, reads.Load())
}

// The external bytes' sources, and the groups of maps that make the snapshot
// manager's, are read once for each scrape, and each response shows the reading
// it came from: the groups add up to the manager's gauge.
func TestExternalMemoryCollectorShowsOneReadingOfTheParts(t *testing.T) {
	t.Parallel()

	var reads atomic.Int64
	collector := newExternalMemoryCollector(func() server.ExternalMemory {
		n := reads.Add(1)
		return server.ExternalMemory{
			SnapshotManagerParts: []snapshots.MemoryPart{{Name: "leases", Bytes: 1000*n + 1}, {Name: "metadata", Bytes: 1000*n + 2}},
			MetadataDB:           1000*n + 3,
		}
	})
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(collector)

	gather := func() map[string]float64 {
		families, err := registry.Gather()
		require.NoError(t, err)
		got := map[string]float64{}
		for _, family := range families {
			for _, metric := range family.GetMetric() {
				name := family.GetName()
				for _, label := range metric.GetLabel() {
					name += "{" + label.GetName() + "=" + label.GetValue() + "}"
				}
				_, dup := got[name]
				require.False(t, dup, name)
				got[name] = metric.GetGauge().GetValue()
			}
		}
		return got
	}
	want := func(n float64) map[string]float64 {
		return map[string]float64{
			"dagger_dagql_cache_metadata_external_snapshot_manager_bytes":                     2000*n + 3,
			"dagger_dagql_cache_metadata_external_metadata_db_bytes":                          1000*n + 3,
			"dagger_dagql_cache_metadata_external_snapshot_manager_part_bytes{part=leases}":   1000*n + 1,
			"dagger_dagql_cache_metadata_external_snapshot_manager_part_bytes{part=metadata}": 1000*n + 2,
		}
	}
	require.Zero(t, reads.Load())
	require.Equal(t, want(1), gather())
	require.Equal(t, want(2), gather())
	require.EqualValues(t, 2, reads.Load())
}

// The metrics of shared calls show the calls that were refused a join because it
// would have closed a cycle, beside the joins and the releases: those calls
// never joined, so they are neither.
func TestSharedCallCollectorShowsTheRefusalsOfCycles(t *testing.T) {
	t.Parallel()

	collector := newSharedCallCollector(func() dagql.SharedCallStats {
		return dagql.SharedCallStats{
			Joins:         5,
			Releases:      map[string]uint64{"cycle": 2},
			CycleRefusals: 3,
		}
	})
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(collector)

	families, err := registry.Gather()
	require.NoError(t, err)
	got := map[string]float64{}
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			name := family.GetName()
			for _, label := range metric.GetLabel() {
				name += "{" + label.GetName() + "=" + label.GetValue() + "}"
			}
			got[name] = metric.GetCounter().GetValue()
		}
	}
	require.Equal(t, 3.0, got["dagger_shared_call_cycle_refusals_total"])
	require.Equal(t, 5.0, got["dagger_shared_call_joins_total"])
	require.Equal(t, 2.0, got["dagger_shared_call_releases_total{reason=cycle}"])
}
