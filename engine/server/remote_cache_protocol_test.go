package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/remotecache"
	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/dagger/dagger/engine/remotecache/protocoltest"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/config"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	"github.com/dagger/dagger/engine/wcprof"
	"github.com/dagger/dagger/internal/buildkit/util/compression"
)

func newTestRemoteCacheAdapter(t *testing.T, cache *dagql.Cache) *RemoteCacheAdapter {
	t.Helper()
	bridge, _, err := cache.AttachRemoteCacheBridge()
	require.NoError(t, err)
	adapter := newRemoteCacheAdapter(cache, bridge)
	t.Cleanup(func() { adapter.close(errors.New("test done")) })
	return adapter
}

// A bundle captured from one engine cache merges into another through the
// adapter, which answers with the entry each record landed on and the roots
// it retains.
func TestRemoteCacheAdapterMergesABundle(t *testing.T) {
	source := newGCTestCache(t)
	ctx, res := addGCTestPersistableResult(t, source, "source", "merged", dagql.NewInt(7))
	var bundle dagql.ValueBundle
	require.NoError(t, source.WithExportedValues(ctx, dagql.ValueSelection{Roots: []dagql.AnyResult{res}}, config.RefConfig{}, func(_ context.Context, exp *dagql.ExportedValues) error {
		bundle = exp.Bundle
		return nil
	}))
	require.Len(t, bundle.Rows, 1)

	target := newGCTestCache(t)
	adapter := newTestRemoteCacheAdapter(t, target)
	merged, err := adapter.Merge(t.Context(), 1, protocol.Merge[dagql.PersistedRecord]{Bundle: protocoltest.Download(bundle)}, nil)
	require.NoError(t, err)
	require.Equal(t, target.Identity().Generation, merged.Generation)
	require.NotZero(t, merged.EngineTime)
	require.Len(t, merged.Values, 1)
	value := merged.Values[0]
	require.Equal(t, bundle.Rows[0].Ordinal, value.Ordinal)
	require.NotZero(t, value.Number)
	require.NotNil(t, value.Deps)
	require.NotNil(t, value.Complete)
	require.NotNil(t, value.Offered)
	require.Equal(t, []protocol.RetainedRoot{{Ordinal: bundle.Roots[0].Ordinal, ExpiresAtUnix: bundle.Roots[0].ExpiresAtUnix}}, merged.Retained)
	require.Empty(t, merged.Skipped)
}

// The identity the integration says in hello is the cache's, with its pool. A
// cache without persistence has no identity, and says none.
func TestRemoteCacheAdapterSaysTheCachesPool(t *testing.T) {
	t.Parallel()
	cache, err := dagql.NewCache(t.Context(), filepath.Join(t.TempDir(), "cache.db"), nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.CloseDiscardingPersistence()) })
	require.NotEmpty(t, cache.Identity().ID)

	cacheID, generation := newTestRemoteCacheAdapter(t, cache).CacheIdentity()
	require.Equal(t, reportedID(cache), cacheID)
	require.Equal(t, uint64(1), generation)
	// What the cache itself keys on stays the ID alone.
	input, err := dagql.PerEngineCacheInput.Resolver(dagql.ContextWithCache(t.Context(), cache), nil)
	require.NoError(t, err)
	require.Equal(t, dagql.NewString(cache.Identity().ID), input)

	cacheID, generation = newTestRemoteCacheAdapter(t, newGCTestCache(t)).CacheIdentity()
	require.Empty(t, cacheID)
	require.Zero(t, generation)
}

// The reply to a merge gives the V of an entry that may not hold the value of the row that
// landed on it, also where the V is only the recipe digest of the entry's call, which the
// engine leaves out elsewhere. An entry that is unbound has none, and one that holds the
// row's value needs none.
func TestMergedReplyNamesWhatEachRowLandedOn(t *testing.T) {
	t.Parallel()
	v, was := digest.FromString("v"), digest.FromString("was")
	adopted := []dagql.Adoption{{Number: 4, Value: v, Was: was}}
	reply := mergedReply(dagql.MergeReply{
		Values: []dagql.MergedValue{
			{Ordinal: 1, Number: 1},
			{Ordinal: 2, Number: 2, Other: true, V: v},
			{Ordinal: 3, Number: 3, Other: true, Name: dagql.RowName{EntryName: protocol.EntryName{Unbound: true}}},
			{Ordinal: 4, Number: 4, Other: true, V: v, Name: dagql.RowName{EntryName: protocol.EntryName{Value: v, Was: was}}},
		},
		Adopted: adopted,
	})
	names := map[uint64]protocol.EntryName{}
	for _, value := range reply.Values {
		names[value.Number] = value.EntryName
	}
	require.Equal(t, map[uint64]protocol.EntryName{1: {}, 2: {Value: v}, 3: {Unbound: true}, 4: {Value: v, Was: was}}, names)
	require.Equal(t, adopted, reply.Adopted)
}

// The rows a committed merge from the service lands on become known to the
// connection, at their revisions as merged: the service holds the records it
// sent, so a later export sends them as held rows. A merge given no known set
// marks nothing.
func TestRemoteCacheAdapterKnowsTheRowsAMergeLands(t *testing.T) {
	source := newGCTestCache(t)
	ctx, res := addGCTestPersistableResult(t, source, "source", "merged", dagql.NewInt(7))
	var bundle dagql.ValueBundle
	require.NoError(t, source.WithExportedValues(ctx, dagql.ValueSelection{Roots: []dagql.AnyResult{res}}, config.RefConfig{}, func(_ context.Context, exp *dagql.ExportedValues) error {
		bundle = exp.Bundle
		return nil
	}))

	target := newGCTestCache(t)
	adapter := newTestRemoteCacheAdapter(t, target)
	known := dagql.NewKnownRows()
	merged, err := adapter.Merge(t.Context(), 1, protocol.Merge[dagql.PersistedRecord]{Bundle: protocoltest.Download(bundle)}, known)
	require.NoError(t, err)
	require.Len(t, merged.Values, 1)
	number := merged.Values[0].Number
	require.Equal(t, 1, known.Len(), "the row the merge landed on is known")

	var exp remotecache.Export
	require.NoError(t, adapter.Export(t.Context(), protocol.Export{Roots: []uint64{number}}, known, func(_ context.Context, e remotecache.Export) error {
		exp = e
		return nil
	}))
	require.NotNil(t, exp.Bundle)
	require.Equal(t, []uint64{number}, exp.Rows.Held, "an export sends it as a held row")

	other := newTestRemoteCacheAdapter(t, newGCTestCache(t))
	_, err = other.Merge(t.Context(), 1, protocol.Merge[dagql.PersistedRecord]{Bundle: protocoltest.Download(bundle)}, nil)
	require.NoError(t, err)
}

// An engine starts with the entries its image ships, and the service holds
// records of the same recipes, which other engines running the same image
// exported. A merge of the service's records that lands on an image entry
// keeps the image's value there, and makes the row known: the service holds a
// record of the recipe, so an export of a result built over the entry sends
// the entry as a held row, not in full.
func TestRemoteCacheAdapterKnowsAnImageEntryAMergeKeeps(t *testing.T) {
	src := newAdapterTestEngine(t)
	dir, image := exportImageEntries(t, src, imageRefConfig, nil, "shipped")
	var records dagql.ValueBundle
	require.NoError(t, src.cache.WithExportedValues(src.ctx, dagql.ValueSelection{Roots: []dagql.AnyResult{src.file(t, "shipped")}}, config.RefConfig{}, func(_ context.Context, exp *dagql.ExportedValues) error {
		records = exp.Bundle
		return nil
	}))

	e := newAdapterTestEngine(t)
	require.NoError(t, e.cache.SetImageContent(dir))
	imaged, err := e.cache.MergeValues(e.ctx, dagql.ImageCacheID, image)
	require.NoError(t, err)
	require.Len(t, imaged.Roots, 1)
	shipped := imaged.Roots[0].Number
	hit := e.file(t, "shipped")
	require.Equal(t, shipped, entryNumber(t, hit))

	known := dagql.NewKnownRows()
	merged, err := e.adapter.Merge(e.ctx, 1, protocol.Merge[dagql.PersistedRecord]{Bundle: protocoltest.Download(records)}, known)
	require.NoError(t, err)
	require.Len(t, merged.Values, 1)
	require.Equal(t, shipped, merged.Values[0].Number, "the service's record landed on the image's entry")
	require.True(t, e.cache.FromImage(hit), "the entry keeps the image's value")

	made, _ := e.publishFile(t, "made", hit)
	var exp remotecache.Export
	require.NoError(t, e.adapter.Export(e.ctx, protocol.Export{Roots: []uint64{entryNumber(t, made)}}, known, func(_ context.Context, got remotecache.Export) error {
		exp = got
		return nil
	}))
	require.NotNil(t, exp.Bundle)
	require.Equal(t, []uint64{shipped}, exp.Rows.Held, "the image's entry goes as a held row")
	require.NotContains(t, exp.Rows.Full, shipped)
}

// The merge line carries the reply's generation and the engine's clock at the
// commit, so a merge orders against the lookups the engine's spans time on
// the same clock. Not parallel: it swaps the default logger.
func TestRemoteCacheAdapterMergeLogsItsClock(t *testing.T) {
	source := newGCTestCache(t)
	ctx, res := addGCTestPersistableResult(t, source, "source", "merged", dagql.NewInt(7))
	var bundle dagql.ValueBundle
	require.NoError(t, source.WithExportedValues(ctx, dagql.ValueSelection{Roots: []dagql.AnyResult{res}}, config.RefConfig{}, func(_ context.Context, exp *dagql.ExportedValues) error {
		bundle = exp.Bundle
		return nil
	}))
	target := newGCTestCache(t)
	adapter := newTestRemoteCacheAdapter(t, target)

	logs := &lockedLog{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	merged, err := adapter.Merge(t.Context(), 1, protocol.Merge[dagql.PersistedRecord]{Bundle: protocoltest.Download(bundle)}, nil)
	require.NoError(t, err)

	var lines []map[string]any
	dec := json.NewDecoder(strings.NewReader(logs.String()))
	dec.UseNumber()
	for dec.More() {
		var line map[string]any
		require.NoError(t, dec.Decode(&line))
		if line["msg"] == "remote cache merge" {
			lines = append(lines, line)
		}
	}
	require.Len(t, lines, 1)
	require.Equal(t, json.Number(fmt.Sprint(merged.Generation)), lines[0]["generation"])
	require.Equal(t, json.Number(fmt.Sprint(merged.EngineTime)), lines[0]["engine_time"])
	require.Equal(t, "INFO", lines[0]["level"])
}

// A merge that committed and then failed to release something is still
// answered with what it committed: the cache changed, and the service must
// learn how. The injected result is the one MergeValues returns when a
// release after its commit fails.
func TestRemoteCacheAdapterAnswersACommittedMergeDespiteAReleaseError(t *testing.T) {
	adapter := newTestRemoteCacheAdapter(t, newGCTestCache(t))
	adapter.mergeValues = func(context.Context, dagql.ValueBundle, dagql.MergeSource) (dagql.MergeReply, error) {
		return dagql.MergeReply{
			Committed:          true,
			Generation:         4,
			EngineTimeUnixNano: 42,
			Values:             []dagql.MergedValue{{Ordinal: 1, Number: 40, Replacements: 1, ExpiresAtUnix: 99, Deps: []uint64{3}}},
			Roots: []dagql.MergedRoot{
				{Ordinal: 1, Number: 40, Retained: true, RetentionExpiresAtUnix: 99},
				{Ordinal: 2, Expired: true},
			},
		}, errors.New("release failed")
	}
	merged, err := adapter.Merge(t.Context(), 1, protocol.Merge[dagql.PersistedRecord]{}, nil)
	require.NoError(t, err, "a committed merge is answered merged")
	require.Equal(t, protocol.Merged{
		Generation: 4,
		EngineTime: 42,
		Values:     []protocol.MergedValue{{Ordinal: 1, Number: 40, Replacements: 1, ExpiresAtUnix: 99, Deps: []uint64{3}, Complete: []dagql.PersistedPartAddress{}, Offered: []dagql.PersistedPartAddress{}}},
		Retained:   []protocol.RetainedRoot{{Ordinal: 1, ExpiresAtUnix: 99}},
		Skipped:    []protocol.SkippedValue{{Ordinal: 2, Reason: protocol.SkipExpired}},
	}, merged)
}

// A merge names its route to the cache by whether it answers a lookup, with
// the service's number for it: a lookup's merge is the lookup's route, and
// any other merge a placement.
func TestRemoteCacheAdapterMergeNamesItsRoute(t *testing.T) {
	adapter := newTestRemoteCacheAdapter(t, newGCTestCache(t))
	var got []dagql.MergeSource
	adapter.mergeValues = func(_ context.Context, _ dagql.ValueBundle, source dagql.MergeSource) (dagql.MergeReply, error) {
		got = append(got, source)
		return dagql.MergeReply{}, errors.New("refused")
	}
	_, err := adapter.Merge(t.Context(), 21, protocol.Merge[dagql.PersistedRecord]{}, nil)
	require.Error(t, err)
	_, err = adapter.Merge(t.Context(), 22, protocol.Merge[dagql.PersistedRecord]{Lookup: 5}, nil)
	require.Error(t, err)
	require.Equal(t, []dagql.MergeSource{
		{Route: dagql.MergeRouteDeferred, Merge: 21},
		{Route: dagql.MergeRouteLookup, Merge: 22},
	}, got)
}

// A merge refused for stale held rows committed nothing, and is answered
// with them, so the service resends their records.
func TestRemoteCacheAdapterAnswersAStaleMerge(t *testing.T) {
	adapter := newTestRemoteCacheAdapter(t, newGCTestCache(t))
	adapter.mergeValues = func(context.Context, dagql.ValueBundle, dagql.MergeSource) (dagql.MergeReply, error) {
		return dagql.MergeReply{Generation: 4, EngineTimeUnixNano: 42, Stale: []dagql.TransferOrdinal{2, 5}}, nil
	}
	merged, err := adapter.Merge(t.Context(), 1, protocol.Merge[dagql.PersistedRecord]{}, nil)
	require.NoError(t, err, "a stale merge is answered merged")
	require.Equal(t, protocol.Merged{
		Generation: 4,
		EngineTime: 42,
		Values:     []protocol.MergedValue{},
		Retained:   []protocol.RetainedRoot{},
		Stale:      []dagql.TransferOrdinal{2, 5},
	}, merged)
}

// A merge that changed nothing is answered with its error.
func TestRemoteCacheAdapterMergeRefused(t *testing.T) {
	adapter := newTestRemoteCacheAdapter(t, newGCTestCache(t))
	adapter.mergeValues = func(context.Context, dagql.ValueBundle, dagql.MergeSource) (dagql.MergeReply, error) {
		return dagql.MergeReply{}, errors.New("the bundle would close a cycle")
	}
	_, err := adapter.Merge(t.Context(), 1, protocol.Merge[dagql.PersistedRecord]{}, nil)
	require.ErrorContains(t, err, "cycle")
}

// A merge that answers a lookup goes first: a placement merge that arrives
// while one is in progress waits until it ends, and placement merges don't
// wait for each other.
func TestRemoteCacheAdapterLookupMergesGoFirst(t *testing.T) {
	adapter := newTestRemoteCacheAdapter(t, newGCTestCache(t))
	const lookupStore, placementStore = "lookup", "placement"
	entered := make(chan string, 4)
	release := map[string]chan struct{}{lookupStore: make(chan struct{}), placementStore: make(chan struct{})}
	adapter.mergeValues = func(_ context.Context, bundle dagql.ValueBundle, _ dagql.MergeSource) (dagql.MergeReply, error) {
		entered <- bundle.Store
		<-release[bundle.Store]
		return dagql.MergeReply{}, errors.New("refused")
	}
	merge := func(ctx context.Context, id, lookup uint64, store string) <-chan error {
		done := make(chan error, 1)
		go func() {
			_, err := adapter.Merge(ctx, id, protocol.Merge[dagql.PersistedRecord]{Bundle: dagql.ValueBundle{Store: store}, Lookup: lookup}, nil)
			done <- err
		}()
		return done
	}
	lookup := merge(t.Context(), 10, 3, lookupStore)
	require.Equal(t, lookupStore, <-entered)
	placement := merge(t.Context(), 11, 0, placementStore)
	canceledCtx, cancel := context.WithCancel(t.Context())
	canceled := merge(canceledCtx, 12, 0, placementStore)
	select {
	case v := <-entered:
		t.Fatalf("a %s merge went while a lookup's merge was in progress", v)
	case <-time.After(100 * time.Millisecond):
	}
	cancel()
	require.ErrorIs(t, <-canceled, context.Canceled, "a waiting merge ends with its context")

	close(release[lookupStore])
	require.ErrorContains(t, <-lookup, "refused")
	require.Equal(t, placementStore, <-entered)
	second := merge(t.Context(), 13, 0, placementStore)
	require.Equal(t, placementStore, <-entered, "placement merges don't wait for each other")
	close(release[placementStore])
	require.ErrorContains(t, <-placement, "refused")
	require.ErrorContains(t, <-second, "refused")
}

// A restore's part merges as a service's merge does: into the cache, with
// the rows it lands on known to the connection, and its reply as the commit
// left it.
func TestRemoteCacheAdapterRestoresAPart(t *testing.T) {
	source := newGCTestCache(t)
	ctx, res := addGCTestPersistableResult(t, source, "source", "restored", dagql.NewInt(7))
	var bundle dagql.ValueBundle
	require.NoError(t, source.WithExportedValues(ctx, dagql.ValueSelection{Roots: []dagql.AnyResult{res}}, config.RefConfig{}, func(_ context.Context, exp *dagql.ExportedValues) error {
		bundle = exp.Bundle
		return nil
	}))

	target := newGCTestCache(t)
	adapter := newTestRemoteCacheAdapter(t, target)
	known := dagql.NewKnownRows()
	checked, err := adapter.CheckRestorePart(bundle)
	require.NoError(t, err)
	reply, _, err := adapter.RestorePart(t.Context(), bundle, checked, nil, known, "")
	require.NoError(t, err)
	require.NotNil(t, reply.Release, "a restore's part holds what it landed")
	defer func() { require.NoError(t, reply.Release(t.Context())) }()
	require.True(t, reply.Committed)
	require.Len(t, reply.Values, 1)
	require.Equal(t, 1, reply.Rows.Created)
	require.NotZero(t, reply.EngineTimeUnixNano)
	require.Equal(t, 1, known.Len(), "the row the part landed on is known")
	_, release, err := target.HoldEntry(t.Context(), reply.Values[0].Number)
	require.NoError(t, err, "the part's record is in the cache")
	require.NoError(t, release(t.Context()))

	checked, err = adapter.CheckRestorePart(bundle)
	require.NoError(t, err)
	again, _, err := adapter.RestorePart(t.Context(), bundle, checked, nil, known, "")
	require.NoError(t, err)
	require.NoError(t, again.Release(t.Context()))
	require.Equal(t, 1, again.Rows.Kept, "a record the cache holds is kept")
}

// A restore's part refused for a stale held row says which row, the recipe
// the part holds it for, and why it is stale: the row names an entry the
// engine never had, or no longer has, and a count of rows says neither.
func TestRemoteCacheAdapterRestoreNamesAStaleRow(t *testing.T) {
	e := newAdapterTestEngine(t)
	shared := e.file(t, "shared")
	first, _ := e.publishFile(t, "first", shared)
	second, _ := e.publishFile(t, "second", shared)
	known := dagql.NewKnownRows()
	export := func(root dagql.AnyResult) remotecache.Export {
		t.Helper()
		var got remotecache.Export
		require.NoError(t, e.adapter.Export(e.ctx, protocol.Export{Roots: []uint64{entryNumber(t, root)}}, known, func(_ context.Context, exp remotecache.Export) error {
			got = exp
			return nil
		}))
		require.NotNil(t, got.Bundle)
		return got
	}
	known.Merged(export(first).Rows)
	part := export(second)
	require.Equal(t, []uint64{entryNumber(t, shared)}, part.Rows.Held, "the part holds the row its known set knows")
	var held dagql.TransferredValue
	for _, value := range part.Bundle.Rows {
		if value.Held != nil {
			held = value
		}
	}
	require.NotEmpty(t, held.Held)

	// An engine that never had the shared row refuses the part.
	target := newTestRemoteCacheAdapter(t, newGCTestCache(t))
	bundle := protocoltest.Download(*part.Bundle)
	checked, err := target.CheckRestorePart(bundle)
	require.NoError(t, err)
	reply, _, err := target.RestorePart(t.Context(), bundle, checked, nil, dagql.NewKnownRows(), "")
	var refused *remotecache.RefusedError
	require.ErrorAs(t, err, &refused, "a part refused whole commits nothing, which its restore goes on past")
	require.False(t, reply.Committed)
	require.Positive(t, reply.Prepare, "the refused part's preparation took time, which its file's total counts")
	require.Positive(t, reply.Commit, "and so did the commit that found its row stale")
	require.ErrorContains(t, err, "1 held rows are stale")
	require.ErrorContains(t, err, fmt.Sprintf("row %d, value %s: no entry", held.Ordinal, held.Held.V))
}

// A restore's part refused for stale held rows names the first few and counts
// the rest, whatever their number: an error can't carry a part's every row.
func TestRemoteCacheAdapterRestoreBoundsTheStaleRowsItNames(t *testing.T) {
	adapter := newTestRemoteCacheAdapter(t, newGCTestCache(t))
	var part dagql.ValueBundle
	reply := dagql.MergeReply{}
	for i := range 5 {
		ordinal := dagql.TransferOrdinal(10 + i)
		part.Rows = append(part.Rows, dagql.TransferredValue{Ordinal: ordinal, Held: &dagql.HeldRow{V: digest.FromString(fmt.Sprintf("value-%d", i))}})
		reply.Stale = append(reply.Stale, ordinal)
		reply.StaleWhy = append(reply.StaleWhy, fmt.Sprintf("why-%d", i))
	}
	adapter.restoreValues = func(context.Context, *dagql.CheckedValues, []dagql.TransferOrdinal, string) (dagql.MergeReply, error) {
		return reply, nil
	}
	_, _, err := adapter.RestorePart(t.Context(), part, nil, nil, nil, "")
	require.EqualError(t, err, fmt.Sprintf("5 held rows are stale: row 10, value %s: why-0; row 11, value %s: why-1; row 12, value %s: why-2; and 2 more",
		part.Rows[0].Held.V, part.Rows[1].Held.V, part.Rows[2].Held.V))
}

// A restore's part waits behind a merge that answers a lookup, as a
// placement merge does, and a part the merge refuses is an error.
func TestRemoteCacheAdapterRestoreWaitsForLookupMerges(t *testing.T) {
	adapter := newTestRemoteCacheAdapter(t, newGCTestCache(t))
	entered := make(chan string, 2)
	release := make(chan struct{})
	adapter.mergeValues = func(context.Context, dagql.ValueBundle, dagql.MergeSource) (dagql.MergeReply, error) {
		entered <- "lookup"
		<-release
		return dagql.MergeReply{}, errors.New("refused")
	}
	adapter.restoreValues = func(context.Context, *dagql.CheckedValues, []dagql.TransferOrdinal, string) (dagql.MergeReply, error) {
		entered <- "restore"
		return dagql.MergeReply{}, errors.New("refused")
	}
	lookup := make(chan error, 1)
	go func() {
		_, err := adapter.Merge(t.Context(), 1, protocol.Merge[dagql.PersistedRecord]{Lookup: 2}, nil)
		lookup <- err
	}()
	require.Equal(t, "lookup", <-entered)
	restored := make(chan error, 1)
	go func() {
		_, _, err := adapter.RestorePart(t.Context(), dagql.ValueBundle{}, nil, nil, nil, "")
		restored <- err
	}()
	select {
	case <-entered:
		t.Fatal("a restore's part went while a lookup's merge was in progress")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	require.ErrorContains(t, <-lookup, "refused")
	require.Equal(t, "restore", <-entered)
	require.ErrorContains(t, <-restored, "refused")
}

// Each file a restore ended is kept for the engine's stop event, in order.
func TestRemoteCacheAdapterKeepsRestoreReports(t *testing.T) {
	adapter := newTestRemoteCacheAdapter(t, newGCTestCache(t))
	adapter.Restored(remotecache.RestoreReport{Kind: "head", Complete: true})
	adapter.Restored(remotecache.RestoreReport{Kind: "whole", Error: "fetch: 404 Not Found"})
	reports := adapter.restoreReports()
	require.Len(t, reports, 2)
	require.Equal(t, "head", reports[0].Kind)
	require.Equal(t, "fetch: 404 Not Found", reports[1].Error)
}

// adapterTestServer gives the core query the one server facility a file
// blob's body uses: the snapshot manager.
type adapterTestServer struct {
	coreServer
	manager bkcache.SnapshotManager
}

// coreServer names the embedded interface apart from its Server method.
type coreServer = core.Server

func (s adapterTestServer) SnapshotManager() bkcache.SnapshotManager { return s.manager }

// pausingManager holds the next body that creates a snapshot, once armed,
// until released.
type pausingManager struct {
	bkcache.SnapshotManager
	armed       atomic.Bool
	entered     chan struct{}
	release     chan struct{}
	releaseOnce sync.Once
}

// unpause lets a held body continue. It may be called more than once.
func (m *pausingManager) unpause() {
	m.releaseOnce.Do(func() { close(m.release) })
}

func (m *pausingManager) New(ctx context.Context, parent bkcache.ImmutableRef, opts ...bkcache.RefOption) (bkcache.MutableRef, error) {
	if m.armed.CompareAndSwap(true, false) {
		close(m.entered)
		select {
		case <-m.release:
		case <-ctx.Done():
		}
	}
	return m.SnapshotManager.New(ctx, parent, opts...)
}

// adapterTestEngine is an engine cache on a real snapshot store, holding
// core files, with its remote cache adapter.
type adapterTestEngine struct {
	ctx     context.Context
	cache   *dagql.Cache
	srv     *dagql.Server
	adapter *RemoteCacheAdapter
	bodies  *pausingManager
}

func newAdapterTestEngine(t *testing.T) *adapterTestEngine {
	t.Helper()
	store := testutil.NewStore(t)
	ctx := engine.ContextWithClientMetadata(t.Context(), &engine.ClientMetadata{ClientID: "adapter", SessionID: "adapter"})
	cache, err := dagql.NewCache(ctx, "", store.Manager, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.CloseDiscardingPersistence()) })
	bodies := &pausingManager{SnapshotManager: store.Manager, entered: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(bodies.unpause)
	query := &core.Query{Server: adapterTestServer{manager: bodies}}
	ctx = core.ContextWithQuery(dagql.ContextWithCache(ctx, cache), query)
	srv, err := dagql.NewServer(ctx, query)
	require.NoError(t, err)
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*core.File]{}))
	return &adapterTestEngine{ctx: ctx, cache: cache, srv: srv, adapter: newTestRemoteCacheAdapter(t, cache), bodies: bodies}
}

var adapterTestPlatform = core.Platform{OS: "linux", Architecture: "amd64"}

// file publishes a pending file whose body writes name's bytes.
func (e *adapterTestEngine) file(t *testing.T, name string) dagql.ObjectResult[*core.File] {
	t.Helper()
	res, _ := e.publishFile(t, name, nil)
	return res
}

// publishFile publishes a pending file whose body writes name's bytes, as a
// field of receiver when one is given. The decision it returns reads the
// file's state in the cache.
func (e *adapterTestEngine) publishFile(t *testing.T, name string, receiver dagql.AnyResult) (dagql.ObjectResult[*core.File], *dagql.CacheDecision) {
	t.Helper()
	return e.publishLazyFile(t, name, receiver, &core.FileBlobLazy{LazyState: core.NewLazyState(), Filename: name + ".txt", Contents: []byte(name + " bytes"), Permissions: 0o644})
}

// publishLazyFile publishes a pending file whose body is lazy, as publishFile
// does.
func (e *adapterTestEngine) publishLazyFile(t *testing.T, name string, receiver dagql.AnyResult, lazy core.Lazy[*core.File]) (dagql.ObjectResult[*core.File], *dagql.CacheDecision) {
	t.Helper()
	file := &core.File{File: new(core.LazyAccessor[string, *core.File]), Snapshot: new(core.LazyAccessor[bkcache.ImmutableRef, *core.File]), Platform: adapterTestPlatform, Lazy: lazy}
	file.SetPath("/pending")
	call := &dagql.ResultCall{Kind: dagql.ResultCallKindField, Field: name, Type: dagql.NewResultCallType(file.Type()), FollowsFromInputs: true}
	if receiver != nil {
		call.Receiver = &dagql.ResultCallRef{ResultID: entryNumber(t, receiver)}
	}
	decision := dagql.NewCacheDecision()
	res, err := e.cache.GetOrInitCall(e.ctx, "adapter", e.srv, &dagql.CallRequest{ResultCall: call, IsPersistable: true, CacheEvidence: decision}, func(context.Context) (dagql.AnyResult, error) {
		return dagql.NewObjectResultForCall(file, e.srv, call)
	})
	require.NoError(t, err)
	return res.(dagql.ObjectResult[*core.File]), decision
}

// busyFile publishes a file whose body is running, held until the test ends.
func (e *adapterTestEngine) busyFile(t *testing.T, name string) dagql.ObjectResult[*core.File] {
	t.Helper()
	busy := e.file(t, name)
	e.bodies.armed.Store(true)
	evaluated := make(chan error, 1)
	go func() { evaluated <- e.cache.Evaluate(e.ctx, busy) }()
	within(t, e.bodies.entered)
	// The body runs in the cache's own task, so it outlives its caller once
	// the test's context ends. Let it finish, and wait for it, before the
	// cache and the snapshot store close.
	t.Cleanup(func() {
		e.bodies.unpause()
		within(t, evaluated)
		ctx, cancel := context.WithTimeout(context.WithoutCancel(e.ctx), 10*time.Second)
		defer cancel()
		require.NoError(t, e.cache.Evaluate(ctx, busy))
	})
	return busy
}

// unencodableFileLazy is a pending file body that the persisted file codec
// has no kind for, so every capture that holds the file fails, and not as
// busy: the engine refuses to transfer the root.
type unencodableFileLazy struct {
	core.LazyState
}

func (*unencodableFileLazy) Evaluate(context.Context, *core.File) error {
	return errors.New("unencodable file body: not evaluated in this test")
}

func (*unencodableFileLazy) AttachDependencies(context.Context, func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	return nil, nil
}

func (*unencodableFileLazy) EncodePersisted(context.Context, *dagql.PersistEncodeContext) (json.RawMessage, error) {
	return nil, errors.New("unencodable file body")
}

// refusedFile publishes a pending file that every capture holding it
// refuses.
func (e *adapterTestEngine) refusedFile(t *testing.T, name string) dagql.ObjectResult[*core.File] {
	t.Helper()
	res, _ := e.publishLazyFile(t, name, nil, &unencodableFileLazy{LazyState: core.NewLazyState()})
	return res
}

func entryNumber(t *testing.T, res dagql.AnyResult) uint64 {
	t.Helper()
	number, ok := dagql.CacheResultNumber(res)
	require.True(t, ok)
	return number
}

var snapshotPart = dagql.PersistedPartAddress{Part: "snapshot"}

// goneNumber is a number the cache never registered.
const goneNumber = 1 << 40

// bundleRoots are the sender numbers of a bundle's roots.
func bundleRoots(bundle *dagql.ValueBundle) []uint64 {
	var roots []uint64
	for _, root := range bundle.Roots {
		for _, value := range bundle.Rows {
			if value.Ordinal == root.Ordinal {
				roots = append(roots, value.Number)
			}
		}
	}
	return roots
}

// An export holds the numbers it is asked for, skips the gone ones, and hands
// consume the bundle with the selected output's chain open: every layer
// reads back as the blob it names.
func TestRemoteCacheAdapterExport(t *testing.T) {
	e := newAdapterTestEngine(t)
	ready := e.file(t, "ready")
	require.NoError(t, e.cache.Evaluate(e.ctx, ready))
	req := protocol.Export{
		Roots:   []uint64{entryNumber(t, ready), goneNumber},
		Outputs: []protocol.ExportOutput{{Number: entryNumber(t, ready), Address: snapshotPart}, {Number: goneNumber, Address: snapshotPart}},
	}
	calls := 0
	err := e.adapter.Export(e.ctx, req, nil, func(ctx context.Context, exp remotecache.Export) error {
		calls++
		require.Equal(t, []protocol.SkippedRoot{{Number: goneNumber, Reason: protocol.SkipGone}}, exp.Skipped)
		require.NotNil(t, exp.Bundle)
		require.Equal(t, []uint64{entryNumber(t, ready)}, bundleRoots(exp.Bundle))
		require.Len(t, exp.Bundle.Outputs, 1)
		chain := exp.Bundle.Outputs[0].Chain
		require.NotNil(t, chain)
		require.NotEmpty(t, chain.Layers)
		for _, layer := range chain.Layers {
			body, size, err := exp.Blobs.ReadBlob(ctx, layer.Descriptor.Digest)
			require.NoError(t, err)
			data, err := io.ReadAll(body)
			require.NoError(t, err)
			require.NoError(t, body.Close())
			require.Equal(t, layer.Descriptor.Size, size)
			require.Equal(t, layer.Descriptor.Digest, digest.FromBytes(data))
		}
		_, _, err := exp.Blobs.ReadBlob(ctx, digest.FromString("another blob"))
		require.ErrorContains(t, err, "not in the export's chains")
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, 1, calls)
}

// An export sends as held rows the rows its known set knows, and hands on
// the rows it carried; one that selects outputs holds those its parts don't
// need, and sends the same parts as without them.
func TestRemoteCacheAdapterExportHoldsKnownRows(t *testing.T) {
	e := newAdapterTestEngine(t)
	core := e.file(t, "core")
	first, _ := e.publishFile(t, "first", core)
	second, _ := e.publishFile(t, "second", core)
	export := func(req protocol.Export, known *dagql.KnownRows) remotecache.Export {
		t.Helper()
		var got remotecache.Export
		require.NoError(t, e.adapter.Export(e.ctx, req, known, func(_ context.Context, exp remotecache.Export) error {
			got = exp
			return nil
		}))
		require.NotNil(t, got.Bundle)
		return got
	}
	known := dagql.NewKnownRows()
	exp := export(protocol.Export{Roots: []uint64{entryNumber(t, first)}}, known)
	require.Contains(t, exp.Rows.Full, entryNumber(t, core))
	require.Empty(t, exp.Rows.Held)
	known.Merged(exp.Rows)

	exp = export(protocol.Export{Roots: []uint64{entryNumber(t, second)}}, known)
	require.Equal(t, []uint64{entryNumber(t, core)}, exp.Rows.Held)
	var held []uint64
	for _, value := range exp.Bundle.Rows {
		if value.Held != nil {
			held = append(held, value.Number)
		}
	}
	require.Equal(t, []uint64{entryNumber(t, core)}, held)

	content := protocol.Export{Roots: []uint64{entryNumber(t, second)}, Outputs: []protocol.ExportOutput{{Number: entryNumber(t, second), Address: snapshotPart}}}
	whole := export(content, nil)
	require.Empty(t, whole.Rows.Held)
	exp = export(content, known)
	require.Equal(t, []uint64{entryNumber(t, core)}, exp.Rows.Held, "the part doesn't need the shared row")
	require.Equal(t, len(whole.Bundle.Outputs), len(exp.Bundle.Outputs), "the same parts go")
	require.NotEmpty(t, exp.Bundle.Outputs)
}

// A root whose body is running is skipped as busy, and the others go in the
// bundle with only the outputs their closures hold.
func TestRemoteCacheAdapterExportSkipsBusyRoots(t *testing.T) {
	e := newAdapterTestEngine(t)
	ready := e.file(t, "ready")
	require.NoError(t, e.cache.Evaluate(e.ctx, ready))
	busy := e.busyFile(t, "busy")
	req := protocol.Export{
		Roots:   []uint64{entryNumber(t, busy), entryNumber(t, ready)},
		Outputs: []protocol.ExportOutput{{Number: entryNumber(t, busy), Address: snapshotPart}, {Number: entryNumber(t, ready), Address: snapshotPart}},
	}
	calls := 0
	err := e.adapter.Export(e.ctx, req, nil, func(_ context.Context, exp remotecache.Export) error {
		calls++
		require.Len(t, exp.Skipped, 1)
		requireBusySkip(t, entryNumber(t, busy), exp.Skipped[0])
		require.NotNil(t, exp.Bundle)
		require.Equal(t, []uint64{entryNumber(t, ready)}, bundleRoots(exp.Bundle))
		require.Len(t, exp.Bundle.Outputs, 1, "the busy root's output lies outside the closure, and is left out")
		require.Equal(t, exp.Bundle.Roots[0].Ordinal, exp.Bundle.Outputs[0].Ordinal)
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, 1, calls)
}

// An export captures its roots once, content or not. The roots whose
// closure reaches a busy row, two here that share it, are skipped as busy
// with that row's refusal; one whose record the capture refuses is skipped
// as refused; and the others go in the bundle with only their outputs.
// Nothing is probed.
func TestRemoteCacheAdapterExportCapturesOnce(t *testing.T) {
	e := newAdapterTestEngine(t)
	busy := e.busyFile(t, "busy")
	first, _ := e.publishFile(t, "on-busy-first", busy)
	second, _ := e.publishFile(t, "on-busy-second", busy)
	ready := e.file(t, "ready")
	require.NoError(t, e.cache.Evaluate(e.ctx, ready))
	refused := e.refusedFile(t, "refused")
	wcprof.EnsureRecorder()
	export := func(req protocol.Export) (remotecache.Export, map[string]int) {
		t.Helper()
		ctx, root := wcprof.BeginOp(wcprof.ContextWithProfiling(e.ctx), wcprof.OpKindRemoteCache, "test.export", wcprof.OpOpts{})
		calls := 0
		var got remotecache.Export
		require.NoError(t, e.adapter.Export(ctx, req, nil, func(_ context.Context, exp remotecache.Export) error {
			calls++
			got = exp
			return nil
		}))
		root.End(wcprof.OutcomeOK)
		require.Equal(t, 1, calls)
		ops := map[string]int{}
		for _, ev := range profiledUnder(t, root.ID()) {
			if ev.Type == "op" {
				ops[ev.class]++
			}
		}
		return got, ops
	}
	busyMessage := fmt.Sprintf("%s: result %d whole evaluation", dagql.ErrPersistStateNotReady, entryNumber(t, busy))

	exp, ops := export(protocol.Export{
		Roots:   []uint64{entryNumber(t, first), goneNumber, entryNumber(t, refused), entryNumber(t, ready), entryNumber(t, second)},
		Outputs: []protocol.ExportOutput{{Number: entryNumber(t, first), Address: snapshotPart}, {Number: entryNumber(t, ready), Address: snapshotPart}},
	})
	require.Equal(t, 1, ops["remotecache.export.capture"], "the roots are captured once")
	require.Zero(t, ops["remotecache.export.probe"], "no root is probed")
	require.Len(t, exp.Skipped, 4)
	require.Equal(t, protocol.SkippedRoot{Number: goneNumber, Reason: protocol.SkipGone}, exp.Skipped[0])
	require.Equal(t, protocol.SkippedRoot{Number: entryNumber(t, first), Reason: protocol.SkipBusy, Message: busyMessage}, exp.Skipped[1])
	require.Equal(t, entryNumber(t, refused), exp.Skipped[2].Number)
	require.Equal(t, protocol.SkipRefused, exp.Skipped[2].Reason)
	require.Contains(t, exp.Skipped[2].Message, "unsupported lazy type *server.unencodableFileLazy")
	require.Equal(t, protocol.SkippedRoot{Number: entryNumber(t, second), Reason: protocol.SkipBusy, Message: busyMessage}, exp.Skipped[3])
	require.NotNil(t, exp.Bundle)
	require.Equal(t, []uint64{entryNumber(t, ready)}, bundleRoots(exp.Bundle))
	require.Len(t, exp.Bundle.Outputs, 1, "the left-out root's output is left out with it")
	require.Equal(t, exp.Bundle.Roots[0].Ordinal, exp.Bundle.Outputs[0].Ordinal)

	exp, ops = export(protocol.Export{Roots: []uint64{entryNumber(t, first), entryNumber(t, second)}})
	require.Equal(t, 1, ops["remotecache.export.capture"], "the roots are captured once")
	require.Zero(t, ops["remotecache.export.probe"], "no root is probed")
	require.Nil(t, exp.Bundle)
	require.Equal(t, []protocol.SkippedRoot{
		{Number: entryNumber(t, first), Reason: protocol.SkipBusy, Message: busyMessage},
		{Number: entryNumber(t, second), Reason: protocol.SkipBusy, Message: busyMessage},
	}, exp.Skipped)
}

// requireRefused checks that skipped is the one root skipped as refused, with
// the capture's error as its message.
func requireRefused(t *testing.T, number uint64, skipped []protocol.SkippedRoot) {
	t.Helper()
	require.Len(t, skipped, 1)
	require.Equal(t, number, skipped[0].Number)
	require.Equal(t, protocol.SkipRefused, skipped[0].Reason)
	require.Contains(t, skipped[0].Message, "unsupported lazy type *server.unencodableFileLazy")
}

// A root the capture refuses with an error that isn't busy is skipped as
// refused, with its error as the message, and the others go in the bundle
// with only the outputs their closures hold. A request whose roots are all
// refused gets no bundle, only skipped. The request's own cancellation is no
// refusal: it fails the request.
func TestRemoteCacheAdapterExportSkipsRefusedRoots(t *testing.T) {
	e := newAdapterTestEngine(t)
	first := e.file(t, "first")
	require.NoError(t, e.cache.Evaluate(e.ctx, first))
	second := e.file(t, "second")
	require.NoError(t, e.cache.Evaluate(e.ctx, second))
	refused := e.refusedFile(t, "refused")
	req := protocol.Export{
		Roots:   []uint64{entryNumber(t, first), entryNumber(t, refused), entryNumber(t, second)},
		Outputs: []protocol.ExportOutput{{Number: entryNumber(t, first), Address: snapshotPart}, {Number: entryNumber(t, second), Address: snapshotPart}},
	}
	calls := 0
	err := e.adapter.Export(e.ctx, req, nil, func(_ context.Context, exp remotecache.Export) error {
		calls++
		requireRefused(t, entryNumber(t, refused), exp.Skipped)
		require.NotNil(t, exp.Bundle)
		require.ElementsMatch(t, []uint64{entryNumber(t, first), entryNumber(t, second)}, bundleRoots(exp.Bundle))
		require.Len(t, exp.Bundle.Outputs, 2)
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, 1, calls)

	calls = 0
	err = e.adapter.Export(e.ctx, protocol.Export{Roots: []uint64{entryNumber(t, refused)}}, nil, func(_ context.Context, exp remotecache.Export) error {
		calls++
		require.Nil(t, exp.Bundle)
		requireRefused(t, entryNumber(t, refused), exp.Skipped)
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, 1, calls)

	ctx, cancel := context.WithCancel(e.ctx)
	cancel()
	err = e.adapter.Export(ctx, protocol.Export{Roots: []uint64{entryNumber(t, refused)}}, nil, func(context.Context, remotecache.Export) error {
		t.Error("a cancelled request is answered")
		return nil
	})
	require.Error(t, err)
}

// A refused root's skip carries its error cut to maxSkippedMessageBytes, at a
// rune boundary.
func TestSkippedMessageIsBounded(t *testing.T) {
	short := errors.New("refused")
	require.Equal(t, "refused", skippedMessage(short))
	aligned := strings.Repeat("é", maxSkippedMessageBytes)
	require.Equal(t, aligned[:maxSkippedMessageBytes], skippedMessage(errors.New(aligned)))
	// A two-byte rune straddles the limit: the cut leaves it out whole.
	unaligned := "x" + aligned
	got := skippedMessage(errors.New(unaligned))
	require.Len(t, got, maxSkippedMessageBytes-1)
	require.True(t, utf8.ValidString(got))
	require.Equal(t, unaligned[:maxSkippedMessageBytes-1], got)
}

// An export's log line counts its skipped roots by reason, and names them
// with their reasons while there are at most maxLoggedSkippedRoots, then its
// busy rows and the rows no longer busy.
func TestExportLogAttrs(t *testing.T) {
	skipped := []protocol.SkippedRoot{
		{Number: 2, Reason: protocol.SkipGone},
		{Number: 3, Reason: protocol.SkipBusy},
		{Number: 4, Reason: protocol.SkipRefused, Message: "refused"},
	}
	busy := busyReport{rows: 1, named: []string{"3:running:2s:1"}, cleared: 1, freed: []string{"8:bookkeeping:9s"}}
	attrs := logAttrs(exportLogAttrs(protocol.Export{Roots: []uint64{1, 2, 3, 4}}, skipped, nil, time.Second, exportCapture{}, busy))
	require.Equal(t, 4, attrs["roots"])
	require.Equal(t, 3, attrs["skipped"])
	require.Equal(t, 1, attrs["skipped_gone"])
	require.Equal(t, 1, attrs["skipped_busy"])
	require.Equal(t, 1, attrs["skipped_refused"])
	require.Equal(t, []string{"2:gone", "3:busy", "4:refused"}, attrs["skipped_roots"])
	require.Equal(t, 1, attrs["busy_rows"])
	require.Equal(t, []string{"3:running:2s:1"}, attrs["busy_named"])
	require.Equal(t, 1, attrs["busy_cleared"])
	require.Equal(t, []string{"8:bookkeeping:9s"}, attrs["busy_cleared_named"])
	require.Equal(t, time.Second, attrs["capture"])
	for _, outcome := range []string{"kept", "written", "root_differs", "unknown"} {
		for _, kind := range core.ExecOutputKindNames {
			require.Contains(t, attrs, "exec_"+outcome+"_"+kind, "the engine's exec output counts")
		}
	}

	many := make([]protocol.SkippedRoot, maxLoggedSkippedRoots+1)
	for i := range many {
		many[i] = protocol.SkippedRoot{Number: uint64(i + 1), Reason: protocol.SkipBusy}
	}
	attrs = logAttrs(exportLogAttrs(protocol.Export{}, many, nil, 0, exportCapture{}, busyReport{}))
	require.Equal(t, maxLoggedSkippedRoots+1, attrs["skipped_busy"])
	require.Zero(t, attrs["skipped_refused"])
	require.NotContains(t, attrs, "skipped_roots", "past the limit, skipped roots are only counted")
}

// The export line counts the records its bundle carries and those it sent
// as held rows. Its capture phases and chain layers follow the chains' time,
// in order. With no bundle, those of the capture and the chains are 0, and
// the adapter's own are still logged.
func TestExportLogAttrsPhases(t *testing.T) {
	local := exportCapture{hold: time.Millisecond}
	values := &dagql.ExportedValues{
		Bundle:           dagql.ValueBundle{Rows: make([]dagql.TransferredValue, 3)},
		Rows:             dagql.ExportedRows{Held: []uint64{4, 5}},
		ChainTime:        time.Second,
		CopiedRows:       14,
		UnpredictedLinks: 15,
		LateMoved:        16,
		Phases:           dagql.ExportPhases{WalkWait: 6 * time.Microsecond, Walk: 7 * time.Microsecond, Copy: 8 * time.Microsecond, Bundle: 12 * time.Microsecond, BundleKnown: time.Microsecond, BundleCheck: 2 * time.Microsecond, BundleSettle: 3 * time.Microsecond, BundleRecipes: 4 * time.Microsecond, BundleValues: 5 * time.Microsecond, BundleKeep: 13 * time.Microsecond, BundlePasses: 2},
		Chains:           &dagql.SelectedChains{Stats: bkcache.ExportStats{Layers: 3, Listings: 2, Contents: 4, LayersReused: 1, LayersDiffed: 2, FilesBuilt: 5, FilesReused: 6, RawBytes: 900, BlobBytes: 300, DiffTime: 9 * time.Millisecond, CompressTime: 6 * time.Millisecond, LockWait: 10 * time.Microsecond, BuildWait: 11 * time.Microsecond, LayersMerged: 1, MergedRawBytes: 400, MergedBlobBytes: 100, MergedDiffTime: 3 * time.Millisecond, RecompressedContents: 7, RecompressedBlobBytes: 80, RecompressedRawBytes: 240, MemoHitContents: 8, MemoHitBlobBytes: 90, MemoHitRawBytes: 270, MemoUnopened: 2, MemoChecked: 5, MemoMismatch: 1}},
	}
	// One record carries its engine's content-preferred digest, and one is a
	// service's that carries none.
	carried := &dagql.ResultCallContentPreferred{Recipe: digest.FromString("recipe"), Digest: digest.FromString("named")}
	carriedJSON, err := json.Marshal(carried)
	require.NoError(t, err)
	values.Bundle.Rows[0].Record.Call = &dagql.ResultCall{Field: "service", Type: &dagql.ResultCallType{NamedType: "Service"}, ContentPreferred: carried}
	values.Bundle.Rows[1].Record.Call = &dagql.ResultCall{Field: "service", Type: &dagql.ResultCallType{NamedType: "Service"}}
	want := []any{
		"chains", time.Second,
		"hold", time.Millisecond,
		"walk_wait", 6 * time.Microsecond,
		"walk", 7 * time.Microsecond,
		"copy", 8 * time.Microsecond,
		"copied", 14,
		"links_unpredicted", 15,
		"late_moved", 16,
		"bundle", 12 * time.Microsecond,
		"bundle_passes", 2,
		"bundle_known", time.Microsecond,
		"bundle_check", 2 * time.Microsecond,
		"bundle_settle", 3 * time.Microsecond,
		"bundle_recipes", 4 * time.Microsecond,
		"bundle_values", 5 * time.Microsecond,
		"bundle_keep", 13 * time.Microsecond,
		"layers", 3,
		"listings", 2,
		"contents", 4,
		"layers_reused", 1,
		"layers_diffed", 2,
		"files_built", 5,
		"files_reused", 6,
		"raw_bytes", int64(900),
		"blob_bytes", int64(300),
		"diff_time", 9 * time.Millisecond,
		"compress_time", 6 * time.Millisecond,
		"lock_wait", 10 * time.Microsecond,
		"build_wait", 11 * time.Microsecond,
		"layers_merged", 1,
		"merged_raw_bytes", int64(400),
		"merged_blob_bytes", int64(100),
		"merged_diff_time", 3 * time.Millisecond,
		"recompressed_contents", 7,
		"recompressed_blob_bytes", int64(80),
		"recompressed_raw_bytes", int64(240),
		"memo_hit_contents", 8,
		"memo_hit_blob_bytes", int64(90),
		"memo_hit_raw_bytes", int64(270),
		"memo_unopened", 2,
		"memo_checked", 5,
		"memo_mismatch", 1,
		"content_preferred", 1,
		"content_preferred_bytes", len(carriedJSON),
		"services_without_content_preferred", 1,
	}
	attrs := exportLogAttrs(protocol.Export{Roots: []uint64{1}}, nil, values, 2*time.Second, local, busyReport{})
	require.Equal(t, want, attrs[len(attrs)-len(want):], "appended after chains, in order")
	require.Equal(t, 2*time.Second, logAttrs(attrs)["capture"])
	require.Equal(t, 3, logAttrs(attrs)["records"])
	require.Equal(t, 2, logAttrs(attrs)["held"], "the records it sent as held rows")

	attrs = exportLogAttrs(protocol.Export{Roots: []uint64{1}}, nil, nil, time.Second, local, busyReport{})
	require.Equal(t, []any{
		"chains", time.Duration(0),
		"hold", time.Millisecond,
		"walk_wait", time.Duration(0),
		"walk", time.Duration(0),
		"copy", time.Duration(0),
		"copied", 0,
		"links_unpredicted", 0,
		"late_moved", 0,
		"bundle", time.Duration(0),
		"bundle_passes", 0,
		"bundle_known", time.Duration(0),
		"bundle_check", time.Duration(0),
		"bundle_settle", time.Duration(0),
		"bundle_recipes", time.Duration(0),
		"bundle_values", time.Duration(0),
		"bundle_keep", time.Duration(0),
		"layers", 0,
		"listings", 0,
		"contents", 0,
		"layers_reused", 0,
		"layers_diffed", 0,
		"files_built", 0,
		"files_reused", 0,
		"raw_bytes", int64(0),
		"blob_bytes", int64(0),
		"diff_time", time.Duration(0),
		"compress_time", time.Duration(0),
		"lock_wait", time.Duration(0),
		"build_wait", time.Duration(0),
		"layers_merged", 0,
		"merged_raw_bytes", int64(0),
		"merged_blob_bytes", int64(0),
		"merged_diff_time", time.Duration(0),
		"recompressed_contents", 0,
		"recompressed_blob_bytes", int64(0),
		"recompressed_raw_bytes", int64(0),
		"memo_hit_contents", 0,
		"memo_hit_blob_bytes", int64(0),
		"memo_hit_raw_bytes", int64(0),
		"memo_unopened", 0,
		"memo_checked", 0,
		"memo_mismatch", 0,
		"content_preferred", 0,
		"content_preferred_bytes", 0,
		"services_without_content_preferred", 0,
	}, attrs[len(attrs)-len(want):])
}

// An offered part's line names the entry, the row and part its address
// resolved to, the outcome, and the chain's size and earliest expiry, in
// order, and never an address.
func TestOfferLogAttrs(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	l1, l2 := digest.FromString("lower"), digest.FromString("upper")
	offer := protocol.PartOffer{
		Address: dagql.PersistedPartAddress{OutputPath: dagql.PersistedRefPath{}.Field("items").Index(0), Part: "fs"},
		Chain: dagql.OfferedChain{
			Layers: []bkcache.ExportLayer{{Descriptor: ocispecs.Descriptor{Digest: l1, Size: 10}}, {Descriptor: ocispecs.Descriptor{Digest: l2, Size: 32}}},
			Addresses: map[digest.Digest]dagql.BlobAddress{
				l1: {URL: "https://blobs.example/lower?X-Amz-Signature=secret", ExpiresAtUnix: now.Unix() + 60},
				l2: {URL: "https://blobs.example/upper?X-Amz-Signature=secret", ExpiresAtUnix: now.Unix() + 30},
			},
		},
	}
	resolved := dagql.PersistedPartAddress{Part: "fs"}
	disposition := dagql.OfferDisposition{Address: offer.Address, Outcome: dagql.OfferAccepted, Target: 7, TargetAddress: resolved}
	attrs := offerLogAttrs(5, offer, disposition, protocol.OfferAccepted, time.Millisecond, now)
	var keys []string
	for i := 0; i < len(attrs); i += 2 {
		keys = append(keys, attrs[i].(string))
	}
	require.Equal(t, []string{"entry", "target", "output", "part", "outcome", "replaced", "layers", "bytes", "expires_in", "admit"}, keys)
	m := logAttrs(attrs)
	require.Equal(t, uint64(5), m["entry"])
	require.Equal(t, uint64(7), m["target"])
	require.Equal(t, resolved.OutputPath.String(), m["output"], "the resolved row's output")
	require.Equal(t, "fs", m["part"])
	require.Equal(t, "accepted", m["outcome"])
	require.Equal(t, false, m["replaced"])
	require.Equal(t, 2, m["layers"])
	require.Equal(t, int64(42), m["bytes"])
	require.InDelta(t, float64(30*time.Second), float64(m["expires_in"].(time.Duration)), float64(time.Second))
	require.Equal(t, time.Millisecond, m["admit"])
	require.NotContains(t, fmt.Sprint(attrs), "blobs.example")

	refused := dagql.OfferDisposition{Address: offer.Address, Outcome: dagql.OfferInvalid, Err: errors.New("offer: no Cloud entry number")}
	m = logAttrs(offerLogAttrs(5, offer, refused, protocol.OfferInvalid, 0, now))
	require.Equal(t, uint64(0), m["target"])
	require.Equal(t, offer.Address.OutputPath.String(), m["output"], "before resolution, the offered address")
	require.Equal(t, "offer: no Cloud entry number", m["error"])

	expired := offer
	expired.Chain.Addresses = map[digest.Digest]dagql.BlobAddress{l1: {URL: "https://blobs.example/lower", ExpiresAtUnix: now.Unix() - 5}}
	m = logAttrs(offerLogAttrs(5, expired, disposition, protocol.OfferAccepted, 0, now))
	require.Negative(t, m["expires_in"].(time.Duration))
	m = logAttrs(offerLogAttrs(5, protocol.PartOffer{}, disposition, protocol.OfferAccepted, 0, now))
	require.Equal(t, time.Duration(0), m["expires_in"], "no address expires")
}

// requireBusySkip checks that skip leaves out root, a busyFile, as busy,
// saying why: its evaluation is running.
func requireBusySkip(t *testing.T, root uint64, skip protocol.SkippedRoot) {
	t.Helper()
	require.Equal(t, root, skip.Number)
	require.Equal(t, protocol.SkipBusy, skip.Reason)
	require.Equal(t, fmt.Sprintf("%s: result %d whole evaluation", dagql.ErrPersistStateNotReady, root), skip.Message)
}

// logAttrs maps a log line's alternating keys and values.
// The export line counts the held rows nothing in its bundle stands on: no
// root, no output on it, no output's owner or service naming it, and no row
// sent in full depending on it. A held row only a held row depends on is
// one of them: the held row above it stands for its closure.
func TestExportLogCountsHeldRowsNothingStandsOn(t *testing.T) {
	held := func(ordinal dagql.TransferOrdinal, deps ...dagql.TransferOrdinal) dagql.TransferredValue {
		return dagql.TransferredValue{Ordinal: ordinal, Number: uint64(ordinal), Held: &dagql.HeldRow{V: digest.FromString(fmt.Sprint(ordinal))}, Deps: deps}
	}
	values := &dagql.ExportedValues{
		Bundle: dagql.ValueBundle{
			Roots: []dagql.TransferredRoot{{Ordinal: 1}, {Ordinal: 8}},
			Rows: []dagql.TransferredValue{
				// Sent in full, on two held rows.
				{Ordinal: 1, Number: 1, Deps: []dagql.TransferOrdinal{2, 3}},
				held(2),
				// An output is on it, and it keeps its link to the row below.
				held(3, 4),
				// Only the held row above depends on it.
				held(4),
				// An output's owner names it.
				held(5),
				// An output's value binds it as a service.
				held(6),
				// Nothing names it.
				held(7),
				// A root.
				held(8),
			},
			Outputs: []dagql.TransferredOutput{{
				Ordinal: 3,
				Address: dagql.PersistedPartAddress{Part: "snapshot"},
				State:   "completed",
				Value:   &protocol.PartValue{Kind: "directory", Services: []uint64{6}},
				Owner:   &dagql.PersistedOfferOwner{DependencyIDs: []uint64{5}},
			}},
		},
		Rows:        dagql.ExportedRows{Held: []uint64{2, 3, 4, 5, 6, 7, 8}},
		LeftOutHeld: 5,
	}
	attrs := logAttrs(exportLogAttrs(protocol.Export{Roots: []uint64{1, 8}}, nil, values, time.Second, exportCapture{}, busyReport{}))
	require.Equal(t, 7, attrs["held"])
	require.Equal(t, 2, attrs["held_unneeded"], "rows 4 and 7")
	require.Equal(t, 5, attrs["held_left_out"], "the known rows the export left out")
	require.NotContains(t, attrs, "held_kept_every_row", "a reason only when there is one")

	values.KeptEveryRow = "unreached"
	attrs = logAttrs(exportLogAttrs(protocol.Export{Roots: []uint64{1, 8}}, nil, values, time.Second, exportCapture{}, busyReport{}))
	require.Equal(t, "unreached", attrs["held_kept_every_row"], "why the export left out none it could have")

	attrs = logAttrs(exportLogAttrs(protocol.Export{Roots: []uint64{1}}, nil, nil, time.Second, exportCapture{}, busyReport{}))
	require.Equal(t, 0, attrs["held_unneeded"], "no bundle, none")
}

// BenchmarkCountHeldUnneeded is the count's cost on the shape of a stopping
// engine's largest exports, 50,000 rows nearly all held, beside the pass the
// export line already makes over every record (countCarriedContentPreferred),
// each per row.
func BenchmarkCountHeldUnneeded(b *testing.B) {
	const n = 50_000
	bundle := dagql.ValueBundle{Roots: []dagql.TransferredRoot{{Ordinal: 1}}}
	for i := 1; i <= n; i++ {
		value := dagql.TransferredValue{Ordinal: dagql.TransferOrdinal(i), Number: uint64(i)}
		switch i {
		case 1:
			value.Record.Call = &dagql.ResultCall{Field: "root", Type: &dagql.ResultCallType{NamedType: "Directory"}}
			value.Deps = []dagql.TransferOrdinal{2}
		default:
			value.Held = &dagql.HeldRow{V: digest.FromString(fmt.Sprint(i))}
			if i < n {
				value.Deps = []dagql.TransferOrdinal{dagql.TransferOrdinal(i + 1)}
			}
		}
		bundle.Rows = append(bundle.Rows, value)
	}
	for i := 2; i <= n; i += 100 {
		bundle.Outputs = append(bundle.Outputs, dagql.TransferredOutput{Ordinal: dagql.TransferOrdinal(i), Address: dagql.PersistedPartAddress{Part: "snapshot"}, State: "pending"})
	}
	b.Run("held_unneeded", func(b *testing.B) {
		for range b.N {
			if countHeldUnneeded(bundle) == 0 {
				b.Fatal("counted none")
			}
		}
		b.ReportMetric(float64(b.Elapsed())/float64(b.N)/n, "ns/row")
	})
	b.Run("content_preferred", func(b *testing.B) {
		for range b.N {
			_ = countCarriedContentPreferred(bundle.Rows)
		}
		b.ReportMetric(float64(b.Elapsed())/float64(b.N)/n, "ns/row")
	})
}

func logAttrs(attrs []any) map[string]any {
	m := map[string]any{}
	for i := 0; i+1 < len(attrs); i += 2 {
		m[attrs[i].(string)] = attrs[i+1]
	}
	return m
}

// With no root left, consume is called once, with the skipped roots and no
// bundle.
func TestRemoteCacheAdapterExportWithNoSurvivingRoot(t *testing.T) {
	e := newAdapterTestEngine(t)
	busy := e.busyFile(t, "busy")
	calls := 0
	err := e.adapter.Export(e.ctx, protocol.Export{Roots: []uint64{entryNumber(t, busy), goneNumber}}, nil, func(_ context.Context, exp remotecache.Export) error {
		calls++
		require.Nil(t, exp.Bundle)
		require.Len(t, exp.Skipped, 2)
		require.Equal(t, protocol.SkippedRoot{Number: goneNumber, Reason: protocol.SkipGone}, exp.Skipped[0])
		requireBusySkip(t, entryNumber(t, busy), exp.Skipped[1])
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, 1, calls)
}

// Offers go to entries by number: a pending part accepts its offer, a
// complete one is already complete, a missing number is gone, and a part whose
// value the engine can't read is refused alone. An item
// carries its entry's replacement count and dependencies.
func TestRemoteCacheAdapterOfferParts(t *testing.T) {
	e := newAdapterTestEngine(t)
	complete := e.file(t, "complete")
	require.NoError(t, e.cache.Evaluate(e.ctx, complete))
	pending, decision := e.publishFile(t, "pending", complete)
	state, ok := decision.ResultState(e.ctx, pending)
	require.True(t, ok)
	require.Equal(t, []uint64{entryNumber(t, complete)}, state.Deps, "the pending file depends on its receiver")
	other := testutil.NewStore(t)
	ref, _ := other.Build(t, nil, "offered.txt", "offered bytes")
	chain, err := ref.ExportChain(t.Context(), config.RefConfig{Compression: compression.New(compression.Uncompressed)})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, chain.Release(context.Background())) })
	spec := adapterTestPlatform.Spec()
	offer := protocol.CloudPart{
		Offer:       dagql.WirePartOffer(dagql.PersistedPartOffer{Address: snapshotPart, Value: dagql.SnapshotValue{Kind: "file", Path: "/offered.txt", Platform: &spec}, Chain: dagql.OfferedChain{Layers: chain.Layers, RenewalKey: "7/snapshot"}}),
		CloudNumber: 7,
	}
	unread := offer
	unread.Offer.Value.Record = json.RawMessage(`{"path":7}`)
	logs := &lockedLog{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	offered, err := e.adapter.OfferParts(e.ctx, protocol.Offer{Items: []protocol.OfferItem{
		{Number: entryNumber(t, pending), Offers: []protocol.CloudPart{unread}},
		{Number: entryNumber(t, pending), Offers: []protocol.CloudPart{offer}},
		{Number: entryNumber(t, complete), Offers: []protocol.CloudPart{offer}},
		{Number: goneNumber, Offers: []protocol.CloudPart{offer}},
	}})
	require.NoError(t, err)
	require.Contains(t, offered.Items[0].Parts[0].Message, "part value's record")
	offered.Items[0].Parts[0].Message = ""
	require.Equal(t, protocol.Offered{Items: []protocol.OfferedItem{
		{Number: entryNumber(t, pending), Replacements: state.Replacements, Deps: state.Deps, Parts: []protocol.OfferedPart{{Address: snapshotPart, Outcome: protocol.OfferInvalid}}},
		{Number: entryNumber(t, pending), Replacements: state.Replacements, Deps: state.Deps, Parts: []protocol.OfferedPart{{Address: snapshotPart, Outcome: protocol.OfferAccepted}}},
		{Number: entryNumber(t, complete), Parts: []protocol.OfferedPart{{Address: snapshotPart, Outcome: protocol.OfferAlreadyComplete}}},
		{Number: goneNumber, Gone: true},
	}}, offered)
	// One line per offered part, none for the gone entry.
	var lines []map[string]any
	dec := json.NewDecoder(strings.NewReader(logs.String()))
	dec.UseNumber()
	for dec.More() {
		var line map[string]any
		require.NoError(t, dec.Decode(&line))
		if line["msg"] == "remote cache part offered" {
			lines = append(lines, line)
		}
	}
	require.Len(t, lines, 3)
	for i, item := range offered.Items[:3] {
		require.Equal(t, json.Number(fmt.Sprint(item.Number)), lines[i]["entry"])
		require.Equal(t, string(item.Parts[0].Outcome), lines[i]["outcome"])
		admit, err := lines[i]["admit"].(json.Number).Int64()
		require.NoError(t, err)
		require.GreaterOrEqual(t, admit, int64(0))
	}
}

// lockedLog is a log destination concurrent writers can share.
type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// attachBlockedInt is an Int whose dependency attachment waits for release,
// as a publication does while it attaches a value's dependencies.
type attachBlockedInt struct {
	dagql.Int
	attaching chan struct{}
	release   chan struct{}
}

func (v attachBlockedInt) AttachDependencyResults(context.Context, dagql.AnyResult, func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	close(v.attaching)
	<-v.release
	return nil, nil
}

// A merge waiting for a target's attachment to settle returns when its
// context is cancelled, having changed nothing, so the integration's Run can
// return promptly mid-merge.
func TestRemoteCacheAdapterMergeReturnsWhenCancelled(t *testing.T) {
	source := newGCTestCache(t)
	ctx, res := addGCTestPersistableResult(t, source, "source", "merged", dagql.NewInt(7))
	var bundle dagql.ValueBundle
	require.NoError(t, source.WithExportedValues(ctx, dagql.ValueSelection{Roots: []dagql.AnyResult{res}}, config.RefConfig{}, func(_ context.Context, exp *dagql.ExportedValues) error {
		bundle = exp.Bundle
		return nil
	}))

	target := newGCTestCache(t)
	adapter := newTestRemoteCacheAdapter(t, target)
	value := attachBlockedInt{Int: dagql.NewInt(8), attaching: make(chan struct{}), release: make(chan struct{})}
	published := make(chan error, 1)
	go func() {
		ctx := engine.ContextWithClientMetadata(t.Context(), &engine.ClientMetadata{ClientID: "target", SessionID: "target"})
		frame := &dagql.ResultCall{Kind: dagql.ResultCallKindField, Type: dagql.NewResultCallType(value.Type()), Field: "merged", FollowsFromInputs: true}
		_, err := target.GetOrInitCall(ctx, "target", gcTestTypeResolver{}, &dagql.CallRequest{ResultCall: frame, IsPersistable: true}, func(context.Context) (dagql.AnyResult, error) {
			return dagql.NewResultForCall(value, frame)
		})
		published <- err
	}()
	within(t, value.attaching)
	defer func() {
		close(value.release)
		within(t, published)
	}()

	mergeCtx, cancel := context.WithCancel(t.Context())
	merged := make(chan error, 1)
	go func() {
		_, err := adapter.Merge(mergeCtx, 1, protocol.Merge[dagql.PersistedRecord]{Bundle: protocoltest.Download(bundle)}, nil)
		merged <- err
	}()
	select {
	case err := <-merged:
		t.Fatalf("the merge did not wait for the attachment: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-merged:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("the merge did not return when cancelled")
	}
}

// An export's layers build on the engine's cores while no session is live,
// as at a stop, where nothing else runs and the engine has 20 s from its
// last session; with a session live they build 4 at once, beside it.
func TestExportLayerBuildsWhileNoSessionIsLive(t *testing.T) {
	t.Parallel()
	var ledger sessionLedger
	a := &RemoteCacheAdapter{ledger: &ledger}
	idle := a.exportConfig().Builds
	require.Equal(t, runtime.NumCPU(), idle.Workers, "no session: a build on every core")
	require.True(t, idle.Gate.TryAcquire(int64(runtime.NumCPU())), "the gate admits as many")
	idle.Gate.Release(int64(runtime.NumCPU()))

	ledger.sessionStarted("sess-a", "a", "")
	busy := a.exportConfig().Builds
	require.Equal(t, exportLayerWorkers, busy.Workers, "a session live: 4 at once, beside it")

	// The service asks for a stopping engine's last export as its session's
	// calls end, which can be while the session tears down: its clients
	// gone, its services stopping, before the ledger counts it ended.
	ledger.sessionTearingDown("sess-a")
	require.Equal(t, runtime.NumCPU(), a.exportConfig().Builds.Workers, "a session tearing down runs nothing beside the export")

	ledger.sessionStarted("sess-b", "b", "")
	require.Equal(t, exportLayerWorkers, a.exportConfig().Builds.Workers, "another session live: 4 again")
	ledger.sessionEnded("sess-b", "b", "", true)

	ledger.sessionEnded("sess-a", "a", "", true)
	require.Equal(t, runtime.NumCPU(), a.exportConfig().Builds.Workers, "its end frees the cores again")
	require.Equal(t, exportRefConfig.Compression, a.exportConfig().Compression, "the same blobs either way")
}

// Every dagql offer outcome has a wire name.
func TestOfferOutcomeOf(t *testing.T) {
	for outcome, want := range map[dagql.OfferOutcome]protocol.OfferOutcome{
		dagql.OfferAccepted:         protocol.OfferAccepted,
		dagql.OfferAlreadyComplete:  protocol.OfferAlreadyComplete,
		dagql.OfferExecutionStarted: protocol.OfferExecutionStarted,
		dagql.OfferUnavailable:      protocol.OfferUnavailable,
		dagql.OfferInvalid:          protocol.OfferInvalid,
	} {
		got, err := offerOutcomeOf(outcome)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	_, err := offerOutcomeOf(dagql.OfferOutcome(200))
	require.Error(t, err)
}

// A merge can land on an entry that took a run before it, of which the service
// may not have heard: the reply adopts nothing, and the entry's name says which
// run it took.
func TestRemoteCacheAdapterNamesTheRunAMergeTargetTookBefore(t *testing.T) {
	t.Parallel()
	adapter := newTestRemoteCacheAdapter(t, newGCTestCache(t))
	run := dagql.RunName{Cache: "c", Number: 7, Replacements: 1}
	adapter.mergeValues = func(context.Context, dagql.ValueBundle, dagql.MergeSource) (dagql.MergeReply, error) {
		return dagql.MergeReply{Generation: 4, Committed: true, Values: []dagql.MergedValue{{Ordinal: 1, Number: 3,
			Name: dagql.RowName{EntryName: protocol.EntryName{Value: "xxh3:4567", Was: "xxh3:89ab", Run: &run}}}}}, nil
	}
	merged, err := adapter.Merge(t.Context(), 1, protocol.Merge[dagql.PersistedRecord]{}, nil)
	require.NoError(t, err)
	require.Empty(t, merged.Adopted)
	require.Len(t, merged.Values, 1)
	require.Equal(t, digest.Digest("xxh3:4567"), merged.Values[0].Value)
	require.Equal(t, digest.Digest("xxh3:89ab"), merged.Values[0].Was)
	require.Equal(t, &run, merged.Values[0].Run)
}
