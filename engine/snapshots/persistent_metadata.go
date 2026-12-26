package snapshots

import (
	"bytes"
	"context"
	stderrors "errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/containerd/containerd/v2/core/leases"
	"github.com/containerd/containerd/v2/core/metadata/boltutil"
	"github.com/containerd/containerd/v2/core/snapshots"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/dagger/dagger/engine/wcprof"
	"github.com/dagger/dagger/internal/buildkit/util/bklog"
	digest "github.com/opencontainers/go-digest"
	pkgerrors "github.com/pkg/errors"
	bolt "go.etcd.io/bbolt"
)

const dagqlResultLeasePrefix = "dagql/result/"

// ContentHashMetadataKey stores the serialized per-path hash tree. Imported
// hashes must survive a restart: rescanning uses a different file hash format.
//
// Persisted rows record neither this key nor an encoding version, and unopened
// rows are carried forward on shutdown. Changes to this key or the record
// format require a dagql cachePersistenceSchemaVersion bump: incompatible
// records make Checksum fail rather than trigger a filesystem rescan.
const ContentHashMetadataKey = "buildkit.contenthash.v0"

type PersistentMetadataRows struct {
	SnapshotContent []SnapshotContentRow
	ImportedByBlob  []ImportedLayerBlobRow
	ImportedByDiff  []ImportedLayerDiffRow
	ContentHashes   []SnapshotContentHashRow
}

type SnapshotContentHashRow struct {
	SnapshotID string
	Data       []byte
}

type SnapshotContentRow struct {
	SnapshotID string
	Digest     digest.Digest
}

type ImportedLayerBlobRow struct {
	ParentSnapshotID string
	BlobDigest       digest.Digest
	SnapshotID       string
}

type ImportedLayerDiffRow struct {
	ParentSnapshotID string
	DiffID           digest.Digest
	SnapshotID       string
}

type ImportedLayerBlobKey struct {
	ParentSnapshotID string
	BlobDigest       digest.Digest
}

type ImportedLayerDiffKey struct {
	ParentSnapshotID string
	DiffID           digest.Digest
}

// LoadPersistentMetadata takes ownership of the content-hash data buffers.
// Callers must not modify them after loading.
func (cm *snapshotManager) LoadPersistentMetadata(rows PersistentMetadataRows) error {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	// Each map starts again, and its counter with it.
	// The maps are made with no size, and grow by the inserts, as the count of
	// their bytes (heapmodel.MapLayout) assumes: a size from the number of rows
	// would give a map the tables of every row, where the rows of a snapshot are
	// one entry of this map, and the rows that no map keeps are none.
	cm.snapshotContentDigests = make(map[string]map[digest.Digest]struct{})
	cm.mem.content.Store(0)
	// The loaded blobs are attached to the owners again as they are
	// recorded, before any is known to be attached to every one.
	cm.snapshotContentOwned = make(map[string]map[digest.Digest]struct{})
	cm.mem.owned.Store(0)
	for _, row := range rows.SnapshotContent {
		if row.SnapshotID == "" || row.Digest == "" {
			continue
		}
		cm.recordContentLocked(row.SnapshotID, row.Digest)
	}

	cm.importedLayerByBlob = make(map[ImportedLayerBlobKey]string)
	cm.importedLayerByDiff = make(map[ImportedLayerDiffKey]string)
	cm.mem.imported.Store(0)
	for _, row := range rows.ImportedByBlob {
		if row.SnapshotID == "" || row.BlobDigest == "" {
			continue
		}
		cm.setImportedByBlobLocked(ImportedLayerBlobKey{
			ParentSnapshotID: row.ParentSnapshotID,
			BlobDigest:       row.BlobDigest,
		}, row.SnapshotID)
	}
	for _, row := range rows.ImportedByDiff {
		if row.SnapshotID == "" || row.DiffID == "" {
			continue
		}
		cm.setImportedByDiffLocked(ImportedLayerDiffKey{
			ParentSnapshotID: row.ParentSnapshotID,
			DiffID:           row.DiffID,
		}, row.SnapshotID)
	}

	if cm.snapshotOwnerLeases == nil {
		cm.snapshotOwnerLeases = make(map[string]map[string]struct{})
	}
	if files := cm.metadataStore.hashFiles; files != nil {
		cm.loadContentHashFiles(files, rows.ContentHashes)
		return nil
	}
	cm.metadataStore.mu.Lock()
	defer cm.metadataStore.mu.Unlock()
	cm.metadataStore.bytes.Add(-cm.metadataStore.pendingBytes)
	cm.metadataStore.pendingBytes = 0
	// No size, as above: a hash for metadata that exists is not kept here.
	cm.metadataStore.pendingContentHashes = make(map[string][]byte)
	for _, row := range rows.ContentHashes {
		if row.SnapshotID == "" || len(row.Data) == 0 {
			continue
		}
		if md, ok := cm.metadataStore.refs[row.SnapshotID]; ok {
			md.setExternalLocked(ContentHashMetadataKey, row.Data)
		} else {
			cm.metadataStore.setPendingLocked(row.SnapshotID, row.Data)
		}
	}

	return nil
}

// loadContentHashFiles is LoadPersistentMetadata's loading of hash records
// into files: each record replaces its snapshot's tree, and the trees of
// snapshots whose metadata has not been opened and that have no record are
// dropped, as LoadPersistentMetadata replaces the pending records in memory.
// Requires cm.mu.
func (cm *snapshotManager) loadContentHashFiles(files *contentHashFiles, rows []SnapshotContentHashRow) {
	s := cm.metadataStore
	loaded := make(map[string]struct{}, len(rows))
	for _, row := range rows {
		if row.SnapshotID == "" || len(row.Data) == 0 {
			continue
		}
		loaded[row.SnapshotID] = struct{}{}
		var gone func() bool
		if md, ok := s.get(row.SnapshotID); ok {
			gone = md.contentHashDropped
		}
		// A tree that can't be written is kept in memory: failing the load
		// would make dagql discard the whole cache, and dropping the tree
		// would make an imported snapshot's digests come from a rescan.
		if err := files.store(row.SnapshotID, row.Data, gone); err != nil {
			bklog.G(context.TODO()).WithError(err).WithField("snapshot", row.SnapshotID).
				Error("failed to write content hash records; keeping them in memory")
		}
	}
	for _, id := range files.list() {
		if _, ok := loaded[id]; ok {
			continue
		}
		if _, ok := s.get(id); ok {
			continue
		}
		files.remove(id, nil)
	}
	s.purgeContentHashes()
}

func (cm *snapshotManager) PersistentMetadataRows() PersistentMetadataRows {
	rows, hashIDs := cm.persistentMetadataRows()
	return cm.readContentHashRows(rows, hashIDs)
}

// readContentHashRows adds the trees of hashIDs, kept in files when
// persistentMetadataRows listed them, to rows. They are read without the
// manager's locks: a checkpoint holds every tree, and reading them all takes
// a while.
func (cm *snapshotManager) readContentHashRows(rows PersistentMetadataRows, hashIDs []string) PersistentMetadataRows {
	files := cm.metadataStore.hashFiles
	if files == nil {
		return rows
	}
	for _, snapshotID := range hashIDs {
		data, ok, err := files.read(snapshotID, nil)
		if err != nil {
			// Left out of the checkpoint, unlike Checksum, which fails on a
			// tree it can't read: failing the checkpoint would discard the
			// whole persisted cache. The next process rescans this snapshot
			// when it is hashed, so an imported snapshot's digests then
			// come from a rescan.
			bklog.G(context.TODO()).WithError(err).WithField("snapshot", snapshotID).
				Error("failed to read content hash records for checkpoint; leaving them out")
			continue
		}
		if !ok || len(data) == 0 {
			// Gone with its snapshot since.
			continue
		}
		rows.ContentHashes = append(rows.ContentHashes, SnapshotContentHashRow{
			SnapshotID: snapshotID,
			Data:       data,
		})
	}
	return rows
}

// persistentMetadataRows returns the rows, and, when the trees are kept on
// disk, the snapshots whose trees belong in them, to be read.
func (cm *snapshotManager) persistentMetadataRows() (PersistentMetadataRows, []string) {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	rows := PersistentMetadataRows{
		SnapshotContent: make([]SnapshotContentRow, 0, len(cm.snapshotContentDigests)),
		ImportedByBlob:  make([]ImportedLayerBlobRow, 0, len(cm.importedLayerByBlob)),
		ImportedByDiff:  make([]ImportedLayerDiffRow, 0, len(cm.importedLayerByDiff)),
	}

	for snapshotID, digests := range cm.snapshotContentDigests {
		for dgst := range digests {
			rows.SnapshotContent = append(rows.SnapshotContent, SnapshotContentRow{
				SnapshotID: snapshotID,
				Digest:     dgst,
			})
		}
	}

	for key, snapshotID := range cm.importedLayerByBlob {
		rows.ImportedByBlob = append(rows.ImportedByBlob, ImportedLayerBlobRow{
			ParentSnapshotID: key.ParentSnapshotID,
			BlobDigest:       key.BlobDigest,
			SnapshotID:       snapshotID,
		})
	}

	for key, snapshotID := range cm.importedLayerByDiff {
		rows.ImportedByDiff = append(rows.ImportedByDiff, ImportedLayerDiffRow{
			ParentSnapshotID: key.ParentSnapshotID,
			DiffID:           key.DiffID,
			SnapshotID:       snapshotID,
		})
	}

	// Keep hash records only for owned immutable snapshots. Mutable mirrors
	// and snapshots without owners do not belong in the durable checkpoint.
	files := cm.metadataStore.hashFiles
	var hashIDs []string
	cm.metadataStore.mu.RLock()
	defer cm.metadataStore.mu.RUnlock()
	for snapshotID, owners := range cm.snapshotOwnerLeases {
		if len(owners) == 0 {
			continue
		}
		if rec, ok := cm.records[snapshotID]; ok && rec.mutable {
			continue
		}
		if files != nil {
			if files.has(snapshotID) {
				hashIDs = append(hashIDs, snapshotID)
			}
			continue
		}
		data := cm.metadataStore.pendingContentHashes[snapshotID]
		if md, ok := cm.metadataStore.refs[snapshotID]; ok {
			data = md.external[ContentHashMetadataKey]
		}
		if len(data) == 0 {
			continue
		}
		rows.ContentHashes = append(rows.ContentHashes, SnapshotContentHashRow{
			SnapshotID: snapshotID,
			Data:       bytes.Clone(data),
		})
	}

	return rows, hashIDs
}

func (cm *snapshotManager) AttachLease(ctx context.Context, leaseID, snapshotID string) error {
	ctx = cm.withLeaseNamespace(ctx)
	if leaseID == "" {
		return stderrors.New("attach lease: empty lease ID")
	}
	if snapshotID == "" {
		return stderrors.New("attach lease: empty snapshot ID")
	}

	// ownerLeaseLocker serializes AttachLease and RemoveLease for one lease.
	// The containerd calls below run outside cm.mu: holding the manager lock
	// across them stalls every unrelated Get and GetBySnapshotID.
	cm.ownerLeaseLocker.Lock(leaseID)
	defer cm.ownerLeaseLocker.Unlock(leaseID)

	snapshotIDs := []string{}
	labeledBlobs := map[string]digest.Digest{}
	for currentSnapshotID := snapshotID; currentSnapshotID != ""; {
		info, err := cm.Snapshotter.Stat(ctx, currentSnapshotID)
		if err != nil {
			if cerrdefs.IsNotFound(err) {
				err = pkgerrors.Wrap(errNotFound, currentSnapshotID)
			} else {
				err = pkgerrors.Wrapf(err, "stat snapshot %s for owner lease %s", currentSnapshotID, leaseID)
			}
			// The lease is created even when the walk fails, and a failure
			// to create it is the error, as when it was created before the
			// walk.
			if _, createErr := cm.writeLease(ctx, func(ctx context.Context) error {
				return cm.createOwnerLease(ctx, leaseID)
			}); createErr != nil {
				return createErr
			}
			return err
		}
		snapshotIDs = append(snapshotIDs, currentSnapshotID)
		if blob := info.Labels[snapshotBlobGCLabel]; blob != "" {
			labeledBlobs[currentSnapshotID] = digest.Digest(blob)
		}
		currentSnapshotID = info.Parent
	}

	// The lease, the chain and its blobs are written in one transaction. The
	// lease becomes an owner of a snapshot only after the transaction, once
	// the snapshot's blobs are attached, rechecking for blobs recorded
	// meanwhile; see addSnapshotOwner.
	blobs := cm.snapshotBlobs(ctx, snapshotIDs, labeledBlobs)
	attachedSnapshots := 0
	committed, err := cm.writeLease(ctx, func(ctx context.Context) error {
		if err := cm.createOwnerLease(ctx, leaseID); err != nil {
			return err
		}
		for _, currentSnapshotID := range snapshotIDs {
			err := cm.LeaseManager.AddResource(ctx, leases.Lease{ID: leaseID}, leases.Resource{
				ID:   currentSnapshotID,
				Type: "snapshots/" + cm.Snapshotter.Name(),
			})
			if err != nil && !cerrdefs.IsAlreadyExists(err) {
				return pkgerrors.Wrapf(err, "attach snapshot %s to owner lease %s", currentSnapshotID, leaseID)
			}
			for _, dgst := range blobs[currentSnapshotID] {
				if err := cm.attachOwnerContent(ctx, leaseID, currentSnapshotID, dgst); err != nil {
					return err
				}
			}
			attachedSnapshots++
		}
		return nil
	})
	if !committed {
		attachedSnapshots = 0
	}

	// Each snapshot whose writes committed gets its owner recorded, as when
	// each snapshot was attached and recorded in turn, even after a later
	// snapshot's write failed. A snapshot whose blobs recorded meanwhile fail
	// to attach is left without the owner; the first error is returned.
	for _, currentSnapshotID := range snapshotIDs[:attachedSnapshots] {
		attached := make(map[digest.Digest]struct{}, len(blobs[currentSnapshotID]))
		for _, dgst := range blobs[currentSnapshotID] {
			attached[dgst] = struct{}{}
		}
		for {
			pending := cm.addSnapshotOwner(ctx, currentSnapshotID, leaseID, attached)
			if len(pending) == 0 {
				break
			}
			var added []digest.Digest
			committed, attachErr := cm.writeLease(ctx, func(ctx context.Context) error {
				for _, dgst := range pending {
					if err := cm.attachOwnerContent(ctx, leaseID, currentSnapshotID, dgst); err != nil {
						return err
					}
					added = append(added, dgst)
				}
				return nil
			})
			if committed {
				for _, dgst := range added {
					attached[dgst] = struct{}{}
				}
			}
			if attachErr != nil {
				if err == nil {
					err = attachErr
				}
				break
			}
		}
	}
	if err != nil {
		return err
	}

	// AddResource does not check whether a target still exists. GC can finish
	// between the ancestry walk and attachment. Once attached, surviving
	// resources cannot be reclaimed by a later GC while this lease exists.
	for _, currentSnapshotID := range snapshotIDs {
		if _, err := cm.Snapshotter.Stat(ctx, currentSnapshotID); err != nil {
			if cerrdefs.IsNotFound(err) {
				return pkgerrors.Wrap(errNotFound, currentSnapshotID)
			}
			return pkgerrors.Wrapf(err, "validate snapshot %s for owner lease %s", currentSnapshotID, leaseID)
		}
	}

	return nil
}

// writeLease runs the lease writes fn makes in one metadata transaction,
// rather than one transaction per write, when the manager has the metadata
// database. The writes made before fn fails are committed, as separate writes
// would have been. committed reports whether they were: false only when the
// transaction itself failed and rolled back. fn must not take cm.mu: holders
// of cm.mu wait on metadata writes.
func (cm *snapshotManager) writeLease(ctx context.Context, fn func(context.Context) error) (committed bool, _ error) {
	if cm.metadataDB == nil {
		return true, fn(ctx)
	}
	var fnErr error
	err := cm.profiledUpdate(ctx, func(tx *bolt.Tx) error {
		fnErr = fn(boltutil.WithTransaction(ctx, tx))
		return nil
	})
	if err != nil {
		return false, stderrors.Join(fnErr, pkgerrors.Wrap(err, "commit owner lease writes"))
	}
	return true, fnErr
}

// updateMetadata runs fn's metadata writes in one transaction, which is rolled
// back when fn fails. Without a metadata DB, fn's writes are made one by one.
// fn must not take cm.mu.
func (cm *snapshotManager) updateMetadata(ctx context.Context, fn func(context.Context) error) error {
	if cm.metadataDB == nil {
		return fn(ctx)
	}
	return cm.profiledUpdate(ctx, func(tx *bolt.Tx) error {
		return fn(boltutil.WithTransaction(ctx, tx))
	})
}

// profiledUpdate runs fn in one metadata write transaction, recorded, when
// ctx is profiled, as one snapshot.metadata.write op, as a containerd
// snapshotter call is: the time from asking for the database's single
// writer to the commit's end.
func (cm *snapshotManager) profiledUpdate(ctx context.Context, fn func(*bolt.Tx) error) error {
	_, op := wcprof.BeginOp(ctx, wcprof.OpKindInternal, "snapshot.metadata.write", wcprof.OpOpts{})
	err := cm.metadataDB.Update(fn)
	op.EndErr(err)
	return err
}

func (cm *snapshotManager) createOwnerLease(ctx context.Context, leaseID string) error {
	_, err := cm.LeaseManager.Create(ctx, func(l *leases.Lease) error {
		l.ID = leaseID
		l.Labels = map[string]string{
			"containerd.io/gc.flat": time.Now().UTC().Format(time.RFC3339Nano),
		}
		return nil
	})
	if err != nil && !cerrdefs.IsAlreadyExists(err) {
		return pkgerrors.Wrapf(err, "create owner lease %s", leaseID)
	}
	return nil
}

func (cm *snapshotManager) attachOwnerContent(ctx context.Context, leaseID, snapshotID string, dgst digest.Digest) error {
	ctx = cm.withLeaseNamespace(ctx)
	err := cm.LeaseManager.AddResource(ctx, leases.Lease{ID: leaseID}, leases.Resource{
		ID:   dgst.String(),
		Type: "content",
	})
	if err != nil && !cerrdefs.IsAlreadyExists(err) {
		return pkgerrors.Wrapf(err, "attach content %s for snapshot %s to owner lease %s", dgst, snapshotID, leaseID)
	}
	return nil
}

// snapshotBlobs returns each snapshot's blobs: those recorded in this
// process, and the one its label names, which survives a restart. The lease
// is flat, so the collector will not follow the label itself; the resource is
// what keeps the blob.
func (cm *snapshotManager) snapshotBlobs(ctx context.Context, snapshotIDs []string, labeledBlobs map[string]digest.Digest) map[string][]digest.Digest {
	wcprof.Lock(ctx, &cm.mu, managerMuProfIdent)
	defer cm.mu.Unlock()

	blobs := make(map[string][]digest.Digest, len(snapshotIDs))
	for _, snapshotID := range snapshotIDs {
		if dgst, ok := labeledBlobs[snapshotID]; ok {
			// Recorded again in memory, so SnapshotSize sees the blob after a
			// restart as it does within the process that wrote it.
			cm.recordContentLocked(snapshotID, dgst)
		}
		for dgst := range cm.snapshotContentDigests[snapshotID] {
			blobs[snapshotID] = append(blobs[snapshotID], dgst)
		}
	}
	return blobs
}

// addSnapshotOwner records leaseID as an owner of snapshotID once every blob
// recorded for the snapshot is in attached, and otherwise returns the blobs
// still to attach.
//
// The check and the record happen under one hold of cm.mu: a blob that
// recordSnapshotContent records concurrently is either returned here, or
// recorded after the owner and attached to it by recordSnapshotContent. As
// when all of AttachLease ran under cm.mu, a lease becomes an owner only once
// the snapshot's blobs are attached to it.
func (cm *snapshotManager) addSnapshotOwner(ctx context.Context, snapshotID, leaseID string, attached map[digest.Digest]struct{}) []digest.Digest {
	wcprof.Lock(ctx, &cm.mu, managerMuProfIdent)
	defer cm.mu.Unlock()

	var pending []digest.Digest
	for dgst := range cm.snapshotContentDigests[snapshotID] {
		if _, ok := attached[dgst]; !ok {
			pending = append(pending, dgst)
		}
	}
	if len(pending) > 0 {
		return pending
	}

	cm.addOwnerLocked(snapshotID, leaseID)
	return nil
}

// managerMuProfIdent names cm.mu in the waits AttachLease and RemoveLease
// record for it: one wait per acquisition another holder blocks, and only
// when the work is profiled. An uncontended acquisition records nothing.
const managerMuProfIdent = "snapshots.snapshotManager.mu"

func (cm *snapshotManager) RemoveLease(ctx context.Context, leaseID string) error {
	if leaseID == "" {
		return nil
	}

	cm.ownerLeaseLocker.Lock(leaseID)
	defer cm.ownerLeaseLocker.Unlock(leaseID)

	err := cm.LeaseManager.Delete(ctx, leases.Lease{ID: leaseID})
	if err != nil && !cerrdefs.IsNotFound(err) {
		return pkgerrors.Wrapf(err, "delete owner lease %s", leaseID)
	}

	wcprof.Lock(ctx, &cm.mu, managerMuProfIdent)
	cm.removeOwnerLeaseLocked(leaseID)
	cm.mu.Unlock()

	return nil
}

// OwnerLease names a durable owner lease and the snapshot it owns.
type OwnerLease struct {
	LeaseID    string
	SnapshotID string
}

// RestoreOwnerLeases takes up, after a restart, the ownership that the durable
// leases of owners give, and writes nothing: a lease that still holds its
// snapshot, that snapshot's ancestors and their blobs is only read. All the
// leases are read in one transaction and the snapshotter is walked once, which
// costs far less than attaching each lease again.
//
// It returns the owners whose lease lacks any of these, which the caller
// attaches with AttachLease, and the dagql result leases that no owner names,
// which the caller removes with RemoveLeases once it has attached. Call it
// before anything else attaches or removes these leases.
func (cm *snapshotManager) RestoreOwnerLeases(ctx context.Context, owners []OwnerLease) (unheld []OwnerLease, stale []string, _ error) {
	ctx = cm.withLeaseNamespace(ctx)
	owned := make(map[string]struct{}, len(owners))
	for _, owner := range owners {
		owned[owner.LeaseID] = struct{}{}
	}

	resources := make(map[string][]leases.Resource, len(owners))
	if err := cm.viewMetadata(ctx, func(ctx context.Context) error {
		list, err := cm.LeaseManager.List(ctx)
		if err != nil {
			return pkgerrors.Wrap(err, "list leases")
		}
		for _, lease := range list {
			if _, ok := owned[lease.ID]; !ok {
				if strings.HasPrefix(lease.ID, dagqlResultLeasePrefix) {
					stale = append(stale, lease.ID)
				}
				continue
			}
			held, err := cm.LeaseManager.ListResources(ctx, lease)
			if err != nil {
				// The owner is left unheld, and AttachLease repairs it.
				slog.Warn("read owner lease; attaching it again", "lease", lease.ID, "err", err)
				continue
			}
			resources[lease.ID] = held
		}
		return nil
	}); err != nil {
		return nil, nil, err
	}
	if len(resources) == 0 {
		return owners, stale, nil
	}

	// Walked after the leases are read: a snapshot a lease already names is
	// kept by it, so one the walk finds stays.
	walked := map[string]walkedSnapshot{}
	if err := cm.Snapshotter.Walk(ctx, func(_ context.Context, info snapshots.Info) error {
		walked[info.Name] = walkedSnapshot{parent: info.Parent, blob: digest.Digest(info.Labels[snapshotBlobGCLabel])}
		return nil
	}); err != nil {
		slog.Warn("walk snapshots; attaching each owner lease again", "err", err)
		return owners, stale, nil
	}

	for _, owner := range owners {
		if !cm.restoreOwner(ctx, owner, resources[owner.LeaseID], walked) {
			unheld = append(unheld, owner)
		}
	}
	return unheld, stale, nil
}

// walkedSnapshot is what RestoreOwnerLeases keeps of each snapshot.
type walkedSnapshot struct {
	parent string
	// blob is the one the snapshot's label names, if any.
	blob digest.Digest
}

// restoreOwner records owner's lease as the owner of its snapshot and that
// snapshot's ancestors, as AttachLease does, and reports whether it could:
// false when the lease's resources lack any of them or of their blobs.
func (cm *snapshotManager) restoreOwner(ctx context.Context, owner OwnerLease, resources []leases.Resource, walked map[string]walkedSnapshot) bool {
	if len(resources) == 0 || owner.SnapshotID == "" {
		return false
	}
	var chain []string
	labeledBlobs := map[string]digest.Digest{}
	for snapshotID := owner.SnapshotID; snapshotID != ""; {
		snapshot, ok := walked[snapshotID]
		if !ok {
			return false
		}
		chain = append(chain, snapshotID)
		if snapshot.blob != "" {
			labeledBlobs[snapshotID] = snapshot.blob
		}
		snapshotID = snapshot.parent
	}

	held := make(map[leases.Resource]struct{}, len(resources))
	for _, resource := range resources {
		held[resource] = struct{}{}
	}
	blobs := cm.snapshotBlobs(ctx, chain, labeledBlobs)
	snapshotType := "snapshots/" + cm.Snapshotter.Name()
	for _, snapshotID := range chain {
		if _, ok := held[leases.Resource{ID: snapshotID, Type: snapshotType}]; !ok {
			return false
		}
		for _, dgst := range blobs[snapshotID] {
			if _, ok := held[leases.Resource{ID: dgst.String(), Type: "content"}]; !ok {
				return false
			}
		}
	}

	for _, snapshotID := range chain {
		attached := make(map[digest.Digest]struct{}, len(blobs[snapshotID]))
		for _, dgst := range blobs[snapshotID] {
			attached[dgst] = struct{}{}
		}
		if len(cm.addSnapshotOwner(ctx, snapshotID, owner.LeaseID, attached)) > 0 {
			return false
		}
	}
	return true
}

// RemoveLeases removes owner leases, as RemoveLease does each, in one metadata
// transaction: a restart can find many that no result owns.
func (cm *snapshotManager) RemoveLeases(ctx context.Context, leaseIDs []string) error {
	if len(leaseIDs) == 0 {
		return nil
	}
	ctx = cm.withLeaseNamespace(ctx)

	// Locked in one order, so that two calls can't wait for each other.
	leaseIDs = slices.Compact(slices.Sorted(slices.Values(leaseIDs)))
	for _, leaseID := range leaseIDs {
		cm.ownerLeaseLocker.Lock(leaseID)
	}
	defer func() {
		for _, leaseID := range leaseIDs {
			cm.ownerLeaseLocker.Unlock(leaseID)
		}
	}()

	removed := make([]string, 0, len(leaseIDs))
	committed, err := cm.writeLease(ctx, func(ctx context.Context) error {
		var rerr error
		for _, leaseID := range leaseIDs {
			err := cm.LeaseManager.Delete(ctx, leases.Lease{ID: leaseID})
			if err != nil && !cerrdefs.IsNotFound(err) {
				rerr = stderrors.Join(rerr, pkgerrors.Wrapf(err, "delete owner lease %s", leaseID))
				continue
			}
			removed = append(removed, leaseID)
		}
		return rerr
	})
	if committed {
		wcprof.Lock(ctx, &cm.mu, managerMuProfIdent)
		for _, leaseID := range removed {
			cm.removeOwnerLeaseLocked(leaseID)
		}
		cm.mu.Unlock()
	}
	return err
}

// viewMetadata runs fn's metadata reads in one transaction, when the manager
// has the metadata database.
func (cm *snapshotManager) viewMetadata(ctx context.Context, fn func(context.Context) error) error {
	if cm.metadataDB == nil {
		return fn(ctx)
	}
	return cm.metadataDB.View(func(tx *bolt.Tx) error {
		return fn(boltutil.WithTransaction(ctx, tx))
	})
}

// withLeaseNamespace attaches the lease manager's namespace to ctx once, for
// a walk that makes a snapshotter or lease call per snapshot and blob: each
// of those would attach it again.
func (cm *snapshotManager) withLeaseNamespace(ctx context.Context) context.Context {
	if lm, ok := cm.LeaseManager.(*LeaseManager); ok {
		return WithNamespace(ctx, lm.ns)
	}
	return ctx
}
