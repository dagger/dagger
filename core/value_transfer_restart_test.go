package core

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/remotecache/protocoltest"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/config"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	"github.com/dagger/dagger/internal/buildkit/util/compression"
	"github.com/dagger/dagger/internal/testutil/cachetest"
	"github.com/stretchr/testify/require"
)

func TestValueTransferPersistenceFinalOfferRestart(t *testing.T) {
	aStore, bStore := testutil.NewStore(t), testutil.NewStore(t)
	source, _ := aStore.Build(t, nil, "value.txt", "durable bytes")
	aCtx, a, aServer := transferCache(t, aStore, filepath.Join(t.TempDir(), "a.db"), "a")
	file := &File{Platform: Platform{OS: "linux", Architecture: "amd64"}, File: new(LazyAccessor[string, *File]), Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *File])}
	file.SetPath("/value.txt")
	file.SetSnapshot(source)
	root := attachTransferObject(t, aCtx, a, aServer, "a", "value", file)
	var bundle dagql.ValueBundle
	var acquired bkcache.ImmutableRef
	require.NoError(t, a.WithExportedValues(aCtx, dagql.ValueSelection{Roots: []dagql.AnyResult{root}, Outputs: []dagql.SelectedValueOutput{{Result: root, Address: dagql.PersistedPartAddress{Part: "snapshot"}}}}, config.RefConfig{Compression: compression.New(compression.Uncompressed)}, func(ctx context.Context, values *dagql.ExportedValues) error {
		bundle = values.Bundle
		chain := values.Chains.Entries[0]
		var err error
		acquired, err = bStore.Manager.ImportChain(ctx, &bkcache.ExportChain{Layers: chain.Layers, Provider: chain.Provider})
		return err
	}))
	path := filepath.Join(t.TempDir(), "b.db")
	bCtx, b, bServer := transferCache(t, bStore, path, "b")
	valuesReply, err := b.MergeValues(bCtx, dagql.CloudCacheID, protocoltest.Download(bundle))
	values := valuesReply.Imported()
	require.NoError(t, err)
	loaded, err := b.LoadResultByResultID(bCtx, "b", bServer, values[0].ResultID)
	require.NoError(t, err)
	installed := loaded.(dagql.ObjectResult[*File])
	// Model the locally completed checkpoint boundary before its redundant
	// offer is retired. This writes a test value; it adds no acquisition route.
	installed.Self().outputMu.Lock()
	installed.Self().transferPending = nil
	installed.Self().OutputRev++
	installed.Self().outputMu.Unlock()
	installed.Self().SetPath("/value.txt")
	installed.Self().SetSnapshot(acquired)
	require.NoError(t, b.SyncResultSnapshotOwnerLeases(bCtx, installed))
	record, err := b.CapturePersistedRecord(bCtx, installed)
	require.NoError(t, err)
	require.Len(t, record.Envelope.PendingOffers, 1)
	require.Len(t, b.DebugEGraphSnapshot().OfferOwners, 1)
	require.Len(t, record.SnapshotLinks, 1)
	assertTypedSnapshotOwners(t, bStore, acquired.SnapshotID(), 1)
	require.NoError(t, b.ReleaseSession(bCtx, "b"))
	require.NoError(t, b.Close(bCtx))
	bStore.Reload(t)
	// The new cache restores durable snapshot owners before ending the offer.
	bCtx, b, bServer = transferCache(t, bStore, path, "restarted")
	// Opening the restored snapshot runs no recipe: the merged File isn't
	// logged as run again for want of an offer.
	var logs partSourceLogs
	bCtx = logs.into(bCtx)
	require.Equal(t, dagql.CachePersistenceResetNone, b.PersistenceResetReason())
	require.Empty(t, b.DebugEGraphSnapshot().OfferOwners, "the restart ended the final offer")
	probeCtx := engine.ContextWithClientMetadata(bCtx, &engine.ClientMetadata{ClientID: "probe", SessionID: "probe"})
	probe, err := b.LoadResultByResultID(probeCtx, "probe", bServer, values[0].ResultID)
	require.NoError(t, err)
	record, err = b.CapturePersistedRecord(probeCtx, probe)
	require.NoError(t, err)
	require.Empty(t, record.Envelope.PendingOffers, "the restart ended the final offer")
	cachetest.ReleaseSessionAndWait(t, probeCtx, b, "probe")
	assertTypedSnapshotOwners(t, bStore, acquired.SnapshotID(), 1)
	require.NoError(t, bkcache.ReleaseLeasesAfterRestart(bCtx, bStore.Leases))
	bStore.GC(t)
	loaded, err = b.LoadResultByResultID(bCtx, "restarted", bServer, values[0].ResultID)
	require.NoError(t, err)
	restored := loaded.(dagql.ObjectResult[*File])
	contents := demandedFileContents(t, bCtx, restored)
	require.Equal(t, "durable bytes", string(contents))
	require.Empty(t, logs.ranAgain(t), "opening a stored snapshot is no run of its recipe")
	require.Zero(t, b.RecordRerunsNoOffers(), "and counts nothing")
}

// A restore maps a saved record that offers no part only once, in its
// reference check, so that check is what fails the import of a malformed one.
func TestRestartRejectsMalformedContainerRecordWithoutOffer(t *testing.T) {
	t.Parallel()
	store := testutil.NewStore(t)
	ref, _ := store.Build(t, nil, "value.txt", "rootfs bytes")
	path := filepath.Join(t.TempDir(), "cache.db")
	ctx, cache, srv := transferCache(t, store, path, "save")
	platform := Platform{OS: "linux", Architecture: "amd64"}
	root := &Directory{Dir: new(LazyAccessor[string, *Directory]), Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *Directory]), Platform: platform}
	root.Dir.setValue("/")
	root.Snapshot.setValue(ref)
	container := NewContainer(platform)
	container.FS.setValue(root)
	attachTransferObject(t, ctx, cache, srv, "save", "container", container)
	require.NoError(t, cache.ReleaseSession(ctx, "save"))
	require.NoError(t, cache.Close(ctx))

	// As saved, the record restores.
	store.Reload(t)
	ctx, cache, _ = transferCache(t, store, path, "intact")
	require.Equal(t, dagql.CachePersistenceResetNone, cache.PersistenceResetReason())
	require.NoError(t, cache.Close(ctx))

	// A field its payload doesn't have, which only a strict decode refuses.
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	updated, err := db.Exec(`UPDATE result_records SET self_payload = CAST(REPLACE(CAST(self_payload AS TEXT), '"metadata":{', '"unknownField":1,"metadata":{') AS BLOB) WHERE INSTR(CAST(self_payload AS TEXT), '"metadata":{') > 0`)
	require.NoError(t, err)
	rows, err := updated.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 1, rows)
	require.NoError(t, db.Close())

	store.Reload(t)
	_, cache, _ = transferCache(t, store, path, "malformed")
	require.Equal(t, dagql.CachePersistenceResetImportFailure, cache.PersistenceResetReason())
}
