package server

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/telemetryattrs"
)

// The stop event counts the times the engine's reads of packs resumed after a
// response ended early, so that a store that cuts responses short shows in the
// engine's counters and not only in its logs. The early end is a real HTTP
// server's, that declares a Content-Length and writes half of it.
func TestEngineStopEventCountsPackReads(t *testing.T) {
	t.Parallel()
	ctx := boundedContext(t)
	data := make([]byte, 100<<10)
	for i := range data {
		data[i] = byte(i % 251)
	}
	var requests atomic.Int64
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var start, end int64
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		part := data[start : end+1]
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
		w.Header().Set("Content-Length", strconv.Itoa(len(part)))
		w.WriteHeader(http.StatusPartialContent)
		if requests.Add(1) == 1 {
			part = part[:len(part)/2]
		}
		_, _ = w.Write(part)
	}))
	defer store.Close()

	cache := openEngineEventTestCache(t, "")
	srv, exporter := engineEventTestServer(cache)
	srv.startEngineEvents()
	blob := digest.FromString("a member of the pack")
	offer := dagql.PersistedPartOffer{Chain: dagql.OfferedChain{
		Layers:    []snapshots.ExportLayer{{Descriptor: ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayer, Digest: blob, Size: 1}}},
		Addresses: map[digest.Digest]dagql.BlobAddress{blob: {URL: store.URL + "/pack"}},
		Packs:     map[digest.Digest]digest.Digest{blob: digest.FromString("the pack")},
	}}
	ranges, ok := cache.PartContentSource().Provider(ctx, offer, &dagql.PartDemandState{}).(snapshots.PackRangeProvider)
	require.True(t, ok)
	body, err := ranges.OpenPackRange(ctx, blob, 0, int64(len(data)))
	require.NoError(t, err)
	got, err := io.ReadAll(body)
	require.NoError(t, err)
	require.NoError(t, body.Close())
	require.Equal(t, data, got)
	require.EqualValues(t, 2, requests.Load(), "the request, and its resume")

	require.NoError(t, cache.Close(ctx))
	srv.stopEngineEvents(ctx, true)
	events := exporter.events(t)
	stop := events[len(events)-1]
	require.Equal(t, telemetryattrs.EngineEventStop, stop.kind)
	require.Equal(t, map[string]uint64{"resumed": 1}, decodeEngineEvent[telemetryattrs.EngineStopEvent](t, stop).PackReads)
}

// An engine whose reads of packs ended early nowhere sends no packReads.
func TestEngineStopEventHasNoPackReadsWithNoEarlyEnd(t *testing.T) {
	t.Parallel()
	ctx := boundedContext(t)
	cache := openEngineEventTestCache(t, "")
	srv, exporter := engineEventTestServer(cache)
	srv.startEngineEvents()
	require.NoError(t, cache.Close(ctx))
	srv.stopEngineEvents(ctx, true)
	events := exporter.events(t)
	require.Empty(t, decodeEngineEvent[telemetryattrs.EngineStopEvent](t, events[len(events)-1]).PackReads)
	require.NotContains(t, string(events[len(events)-1].body), "packReads")
}
