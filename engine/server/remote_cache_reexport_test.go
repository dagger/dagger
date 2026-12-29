package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/remotecache"
	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/dagger/dagger/engine/remotecache/protocoltest"
	bkcache "github.com/dagger/dagger/engine/snapshots"
)

// reexportTestRows and reexportTestLayers are a large refused export's
// size, 2,206 records, and its chains' length, about 23 base layers under a
// row's own.
const (
	reexportTestRows   = 2206
	reexportTestLayers = 24
)

// reexportTestChain is row i's part as the Cloud stores it: a chain of the
// base layers every row shares, then the row's own.
func reexportTestChain(i int) dagql.OfferedChain {
	layer := func(name string) bkcache.ExportLayer {
		created := time.Date(2026, 11, 11, 4, 0, 0, 0, time.UTC)
		return bkcache.ExportLayer{
			Descriptor: ocispecs.Descriptor{
				MediaType:   ocispecs.MediaTypeImageLayerGzip,
				Digest:      digest.FromString(name),
				Size:        int64(1000 + len(name)),
				Annotations: map[string]string{"containerd.io/uncompressed": digest.FromString("raw " + name).String()},
			},
			Description: "exec /usr/local/go/bin/go build -o /out " + name,
			CreatedAt:   &created,
		}
	}
	var chain dagql.OfferedChain
	for j := range reexportTestLayers - 1 {
		chain.Layers = append(chain.Layers, layer(fmt.Sprint("base-", j)))
	}
	chain.Layers = append(chain.Layers, layer(fmt.Sprint("own-", i)))
	return chain
}

// reexportTestNumber is a number for the value of a recipe.
func reexportTestNumber(t *testing.T, recipe digest.Digest) uint64 {
	t.Helper()
	number, err := strconv.ParseUint(recipe.Encoded()[:15], 16, 64)
	require.NoError(t, err)
	return number
}

// reexportTestRecords has the rows of a bundle that an engine sent, by the recipes of their
// values. In place of the engine's numbers, the records have those of reexportTestNumber, so
// that the records of two engines compare.
func reexportTestRecords(t *testing.T, bundle *dagql.ValueBundle) map[digest.Digest]dagql.TransferredValue {
	t.Helper()
	numbers := map[uint64]uint64{}
	for _, row := range bundle.Rows {
		numbers[row.Number] = reexportTestNumber(t, row.About.Recipe)
	}
	rows := map[digest.Digest]dagql.TransferredValue{}
	for _, row := range bundle.Rows {
		record, err := dagql.VisitEncodedReferences(row.Record, func(ref *dagql.PersistedRef) error {
			if ref.RecipeID == nil && ref.ResultID != 0 {
				require.Contains(t, numbers, ref.ResultID)
				ref.ResultID = numbers[ref.ResultID]
			}
			return nil
		})
		require.NoError(t, err)
		row.Record = record
		rows[row.About.Recipe] = row
	}
	return rows
}

// reexportTestBundle is the bundle that a store sends of all values of one that an
// engine sent, as an engine receives it: each value's record as the engine sent it, and
// its part with what the service gives it, a signed download address for each layer, and a
// renewal key naming the storing entry. The addresses are padded to the length of a
// store's, so the message is the size an engine sends.
func reexportTestBundle(t *testing.T, sent *dagql.ValueBundle) dagql.ValueBundle {
	t.Helper()
	bundle := protocoltest.Download(*sent)
	bundle.Store = "store"
	value := dagql.WirePartValue(dagql.SnapshotValue{Kind: "file", Path: "/pending"})
	for i, row := range bundle.Rows {
		chain := reexportTestChain(i)
		chain.Addresses = map[digest.Digest]dagql.BlobAddress{}
		for _, l := range chain.Layers {
			d := l.Descriptor.Digest.Encoded()
			chain.Addresses[l.Descriptor.Digest] = dagql.BlobAddress{
				URL:           "https://storage.example.com/cache/" + strings.Repeat("x", 74) + "/blobs/sha256/" + d + "?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAEXAMPLEEXAMPLE%2F20261111%2Feu-west-1%2Fs3%2Faws4_request&X-Amz-Date=20261111T040000Z&X-Amz-Expires=3600&X-Amz-SignedHeaders=host&X-Amz-Signature=" + d,
				ExpiresAtUnix: 1794372000,
			}
		}
		chain.RenewalKey = fmt.Sprintf("%d/%s", row.Number, snapshotPart.Part)
		bundle.Outputs = append(bundle.Outputs, dagql.TransferredOutput{
			Ordinal: row.Ordinal, Address: snapshotPart, State: "completed",
			Value: &value, Chain: &chain, Owner: &dagql.PersistedOfferOwner{},
		})
	}
	bundle, err := protocol.ShareChainLayers(bundle)
	require.NoError(t, err)
	data, err := json.Marshal(bundle)
	require.NoError(t, err)
	var received dagql.ValueBundle
	require.NoError(t, json.Unmarshal(data, &received))
	return received
}

// exportedBytes is the size of the Exported message an export's bundle goes
// in: what the engine checks against protocol.MaxMessageBytes.
func exportedBytes(t *testing.T, bundle *dagql.ValueBundle) int {
	t.Helper()
	env, err := protocol.NewEnvelope(1, 1, protocol.TypeExported, protocol.Exported[dagql.PersistedRecord]{ExportID: "export", Bundle: bundle})
	require.NoError(t, err)
	data, err := json.Marshal(env)
	require.NoError(t, err)
	return len(data)
}

// An engine that imported rows from the Cloud, and then sends them in full,
// as it does after the Cloud refused them as stale held rows or on a new
// connection, sends records the size of those the Cloud first had from the
// engine that made them: not the Cloud's offers of their parts, which the
// Cloud drops from a bundle, since the upload decides what it
// stores. And the Cloud then keeps of them what it kept before.
//
// The seed engine makes a large refused export's rows, and a store keeps
// each row's part as a chain of that export's length. A second
// engine imports the rows from the store's bundle, with an address for every
// layer, and exports them all in full to a store that has lost them.
func TestRemoteCacheAdapterReexportLeavesOutTheCloudsOffers(t *testing.T) {
	t.Parallel()
	seed := newAdapterTestEngine(t)
	var root dagql.AnyResult
	for i := range reexportTestRows {
		row, _ := seed.publishFile(t, fmt.Sprint("row-", i), root)
		// The Cloud stores a part only of a step that ran.
		require.NoError(t, seed.cache.Evaluate(seed.ctx, row))
		root = row
	}
	export := func(adapter *RemoteCacheAdapter, number uint64) *dagql.ValueBundle {
		t.Helper()
		var got remotecache.Export
		require.NoError(t, adapter.Export(t.Context(), protocol.Export{Roots: []uint64{number}}, nil, func(_ context.Context, exp remotecache.Export) error {
			got = exp
			return nil
		}))
		require.Empty(t, got.Skipped)
		require.NotNil(t, got.Bundle)
		require.Len(t, got.Bundle.Rows, reexportTestRows)
		return got.Bundle
	}
	first := export(seed.adapter, entryNumber(t, root))
	firstBytes := exportedBytes(t, first)

	// A store has the seed's records and every row's part. A fresh engine imports the
	// rows, each with its part's offer.
	bundle := reexportTestBundle(t, first)
	fresh := newAdapterTestEngine(t)
	imported, err := fresh.adapter.Merge(t.Context(), 1, protocol.Merge[dagql.PersistedRecord]{Bundle: bundle}, nil)
	require.NoError(t, err)
	var freshRoot uint64
	for _, value := range imported.Values {
		if value.Ordinal == bundle.Roots[0].Ordinal {
			freshRoot = value.Number
		}
		require.Len(t, value.Offered, 1, "the imported row holds the Cloud's offer of its part")
	}
	require.NotZero(t, freshRoot)

	// It sends them all in full.
	again := export(fresh.adapter, freshRoot)
	withOffers := 0
	for _, value := range again.Rows {
		require.Empty(t, value.Held)
		if len(value.Record.Envelope.PendingOffers) > 0 {
			withOffers++
		}
	}
	againBytes := exportedBytes(t, again)
	assert.Zero(t, withOffers, "rows carrying the Cloud's offers back to it")
	assert.Less(t, againBytes, protocol.MaxMessageBytes, "the import's export is %s", mib(againBytes))
	require.LessOrEqual(t, againBytes, firstBytes*5/4, "the import's export is %s against the seed's %s", mib(againBytes), mib(firstBytes))

	// A store that lost the rows has the same records once it has these, and is told the
	// same of them, but that the engine got them.
	records, resent := reexportTestRecords(t, first), reexportTestRecords(t, again)
	require.Len(t, records, reexportTestRows)
	require.Len(t, resent, len(records))
	for recipe, want := range records {
		require.Contains(t, resent, recipe)
		got := resent[recipe]
		require.False(t, want.About.Imported)
		want.About.Imported, want.Record.Envelope.Imported = true, true
		require.Equal(t, want.About, got.About)
		require.Equal(t, want.Parts, got.Parts)
		require.Equal(t, want.Record, got.Record)
	}
}

func mib(n int) string {
	return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.2f", float64(n)/(1<<20)), "0"), ".") + " MiB"
}
