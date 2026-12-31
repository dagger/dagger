package core

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/snapshots"
	digest "github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/dagger/dagger/dagql"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	bkconfig "github.com/dagger/dagger/engine/snapshots/config"
	"github.com/dagger/dagger/engine/telemetryattrs"
	"github.com/dagger/dagger/internal/buildkit/client"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
)

type cacheVolumeTestQueryServer struct {
	*mockServer
	cacheManager bkcache.SnapshotManager
}

func (s *cacheVolumeTestQueryServer) SnapshotManager() bkcache.SnapshotManager {
	return s.cacheManager
}

type cacheVolumeTestSnapshotManager struct {
	immutableBySnapshotID map[string]bkcache.ImmutableRef
	mutableBySnapshotID   map[string]bkcache.MutableRef
	newResult             bkcache.MutableRef
	snapshotSizes         map[string]int64
	lockMutableSnapshotID bool
	mutableSnapshotOpen   map[string]bool
	loadedRows            bkcache.PersistentMetadataRows
	// leaseMu guards attachCalls and removeCalls: the cache attaches owner
	// leases concurrently.
	leaseMu     sync.Mutex
	attachCalls []struct{ leaseID, snapshotID string }
	removeCalls []string

	getBySnapshotIDCalls        []string
	getMutableBySnapshotIDCalls []string
	snapshotSizeCalls           []string
	newCalls                    []bkcache.ImmutableRef
}

func (*cacheVolumeTestSnapshotManager) Search(context.Context, string, bool) ([]bkcache.RefMetadata, error) {
	panic("unexpected Search call")
}

func (*cacheVolumeTestSnapshotManager) GetByBlob(context.Context, ocispecs.Descriptor, bkcache.ImmutableRef, ...bkcache.RefOption) (bkcache.ImmutableRef, error) {
	panic("unexpected GetByBlob call")
}

func (*cacheVolumeTestSnapshotManager) Get(context.Context, string, ...bkcache.RefOption) (bkcache.ImmutableRef, error) {
	panic("unexpected Get call")
}

func (m *cacheVolumeTestSnapshotManager) GetBySnapshotID(ctx context.Context, snapshotID string, _ ...bkcache.RefOption) (bkcache.ImmutableRef, error) {
	_ = ctx
	m.getBySnapshotIDCalls = append(m.getBySnapshotIDCalls, snapshotID)
	ref, ok := m.immutableBySnapshotID[snapshotID]
	if !ok {
		return nil, context.Canceled
	}
	return ref, nil
}

func (*cacheVolumeTestSnapshotManager) Scratch(context.Context) (bkcache.ImmutableRef, error) {
	panic("unexpected Scratch call")
}

func (m *cacheVolumeTestSnapshotManager) SnapshotSize(ctx context.Context, snapshotID string) (int64, error) {
	_ = ctx
	m.snapshotSizeCalls = append(m.snapshotSizeCalls, snapshotID)
	size, ok := m.snapshotSizes[snapshotID]
	if !ok {
		return 0, context.Canceled
	}
	return size, nil
}

func (*cacheVolumeTestSnapshotManager) LayerHash(context.Context, string) (digest.Digest, bool, error) {
	panic("unexpected LayerHash call")
}

func (*cacheVolumeTestSnapshotManager) SnapshotParent(context.Context, string) (string, error) {
	return "", nil
}

func (*cacheVolumeTestSnapshotManager) SnapshotRecordMetadata(context.Context, string) (bkcache.SnapshotRecordMetadata, bool, error) {
	panic("unexpected SnapshotRecordMetadata call")
}

func (m *cacheVolumeTestSnapshotManager) New(_ context.Context, parent bkcache.ImmutableRef, _ ...bkcache.RefOption) (bkcache.MutableRef, error) {
	m.newCalls = append(m.newCalls, parent)
	if m.newResult == nil {
		return nil, context.Canceled
	}
	return m.newResult, nil
}

func (*cacheVolumeTestSnapshotManager) GetMutable(context.Context, string, ...bkcache.RefOption) (bkcache.MutableRef, error) {
	panic("unexpected GetMutable call")
}

func (m *cacheVolumeTestSnapshotManager) GetMutableBySnapshotID(ctx context.Context, snapshotID string, _ ...bkcache.RefOption) (bkcache.MutableRef, error) {
	m.getMutableBySnapshotIDCalls = append(m.getMutableBySnapshotIDCalls, snapshotID)
	ref, ok := m.mutableBySnapshotID[snapshotID]
	if !ok {
		return nil, context.Canceled
	}
	if m.lockMutableSnapshotID {
		if m.mutableSnapshotOpen == nil {
			m.mutableSnapshotOpen = map[string]bool{}
		}
		if m.mutableSnapshotOpen[snapshotID] {
			return nil, errors.New("locked")
		}
		m.mutableSnapshotOpen[snapshotID] = true

		size, err := ref.Size(ctx)
		if err != nil {
			return nil, err
		}
		ref = &cacheVolumeTestMutableRef{
			cacheVolumeTestImmutableRef: cacheVolumeTestImmutableRef{
				id:         ref.ID(),
				snapshotID: ref.SnapshotID(),
				size:       size,
				release: func(context.Context) error {
					m.mutableSnapshotOpen[snapshotID] = false
					return nil
				},
			},
		}
	}
	return ref, nil
}

func (*cacheVolumeTestSnapshotManager) ImportChain(context.Context, *bkcache.ExportChain) (bkcache.ImmutableRef, error) {
	panic("unexpected ImportChain call")
}

func (*cacheVolumeTestSnapshotManager) ImportImage(context.Context, *bkcache.ImportedImage, bkcache.ImportImageOpts) (bkcache.ImmutableRef, error) {
	panic("unexpected ImportImage call")
}

func (*cacheVolumeTestSnapshotManager) ApplySnapshotDiff(context.Context, bkcache.ImmutableRef, bkcache.ImmutableRef, ...bkcache.RefOption) (bkcache.ImmutableRef, error) {
	panic("unexpected ApplySnapshotDiff call")
}

func (*cacheVolumeTestSnapshotManager) Merge(context.Context, []bkcache.ImmutableRef, ...bkcache.RefOption) (bkcache.ImmutableRef, error) {
	panic("unexpected Merge call")
}

func (*cacheVolumeTestSnapshotManager) Diff(context.Context, bkcache.ImmutableRef, bkcache.ImmutableRef, ...bkcache.RefOption) (bkcache.ImmutableRef, error) {
	panic("unexpected Diff call")
}

func (m *cacheVolumeTestSnapshotManager) AttachLease(ctx context.Context, leaseID, snapshotID string) error {
	_ = ctx
	m.leaseMu.Lock()
	defer m.leaseMu.Unlock()
	m.attachCalls = append(m.attachCalls, struct{ leaseID, snapshotID string }{
		leaseID:    leaseID,
		snapshotID: snapshotID,
	})
	return nil
}

func (m *cacheVolumeTestSnapshotManager) RemoveLease(ctx context.Context, leaseID string) error {
	_ = ctx
	m.leaseMu.Lock()
	defer m.leaseMu.Unlock()
	m.removeCalls = append(m.removeCalls, leaseID)
	return nil
}

func (m *cacheVolumeTestSnapshotManager) LoadPersistentMetadata(rows bkcache.PersistentMetadataRows) error {
	m.loadedRows = rows
	return nil
}

func (*cacheVolumeTestSnapshotManager) PersistentMetadataRows() bkcache.PersistentMetadataRows {
	return bkcache.PersistentMetadataRows{}
}

func (*cacheVolumeTestSnapshotManager) MemoryBytes() int64 { return 0 }

func (*cacheVolumeTestSnapshotManager) RestoreOwnerLeases(_ context.Context, owners []bkcache.OwnerLease) ([]bkcache.OwnerLease, []string, error) {
	return owners, nil, nil
}

func (*cacheVolumeTestSnapshotManager) RemoveLeases(context.Context, []string) error {
	return nil
}

func (*cacheVolumeTestSnapshotManager) Close() error {
	return nil
}

type cacheVolumeTestImmutableRef struct {
	id         string
	snapshotID string
	size       int64
	release    func(context.Context) error
}

func (r *cacheVolumeTestImmutableRef) Mount(context.Context, bool) (bkcache.MountableRef, error) {
	panic("unexpected Mount call")
}

func (r *cacheVolumeTestImmutableRef) ID() string {
	return r.id
}

func (r *cacheVolumeTestImmutableRef) SnapshotID() string {
	return r.snapshotID
}

func (r *cacheVolumeTestImmutableRef) Release(ctx context.Context) error {
	if r.release != nil {
		return r.release(ctx)
	}
	return nil
}

func (r *cacheVolumeTestImmutableRef) Size(context.Context) (int64, error) {
	return r.size, nil
}

func (*cacheVolumeTestImmutableRef) Clone() bkcache.ImmutableRef {
	panic("unexpected Clone call")
}

func (*cacheVolumeTestImmutableRef) ExportChain(context.Context, bkconfig.RefConfig) (*bkcache.ExportChain, error) {
	panic("unexpected ExportChain call")
}

func (*cacheVolumeTestImmutableRef) ChainSnapshotIDs(context.Context) ([]string, error) {
	panic("unexpected ChainSnapshotIDs call")
}

func (*cacheVolumeTestImmutableRef) ExportFileChain(context.Context, bkconfig.RefConfig, string) (*bkcache.ExportChain, error) {
	panic("unexpected ExportFileChain call")
}

func (*cacheVolumeTestImmutableRef) Finalize(context.Context) error {
	panic("unexpected Finalize call")
}

func (*cacheVolumeTestImmutableRef) GetDescription() string {
	return ""
}

func (*cacheVolumeTestImmutableRef) SetDescription(string) error {
	return nil
}

func (*cacheVolumeTestImmutableRef) GetCreatedAt() time.Time {
	return time.Time{}
}

func (*cacheVolumeTestImmutableRef) SetCreatedAt(time.Time) error {
	return nil
}

func (*cacheVolumeTestImmutableRef) HasCachePolicyDefault() bool {
	return false
}

func (*cacheVolumeTestImmutableRef) SetCachePolicyDefault() error {
	return nil
}

func (*cacheVolumeTestImmutableRef) HasCachePolicyRetain() bool {
	return false
}

func (*cacheVolumeTestImmutableRef) SetCachePolicyRetain() error {
	return nil
}

func (*cacheVolumeTestImmutableRef) GetLayerType() string {
	return ""
}

func (*cacheVolumeTestImmutableRef) SetLayerType(string) error {
	return nil
}

func (*cacheVolumeTestImmutableRef) GetRecordType() client.UsageRecordType {
	return ""
}

func (*cacheVolumeTestImmutableRef) SetRecordType(client.UsageRecordType) error {
	return nil
}

func (*cacheVolumeTestImmutableRef) GetEqualMutable() (bkcache.RefMetadata, bool) {
	return nil, false
}

func (*cacheVolumeTestImmutableRef) GetString(string) string {
	return ""
}

func (*cacheVolumeTestImmutableRef) Get(string) *bkcache.Value {
	return nil
}

func (*cacheVolumeTestImmutableRef) SetString(string, string, string) error {
	return nil
}

func (*cacheVolumeTestImmutableRef) GetExternal(string) ([]byte, error) {
	return nil, nil
}

func (*cacheVolumeTestImmutableRef) SetExternal(string, []byte) error {
	return nil
}

func (*cacheVolumeTestImmutableRef) ClearValueAndIndex(string, string) error {
	return nil
}

type cacheVolumeTestMutableRef struct {
	cacheVolumeTestImmutableRef
}

func (*cacheVolumeTestMutableRef) Commit(context.Context) (bkcache.ImmutableRef, error) {
	panic("unexpected Commit call")
}

func (*cacheVolumeTestMutableRef) CommitWithUsage(context.Context, snapshots.Usage) (bkcache.ImmutableRef, error) {
	panic("unexpected CommitWithUsage call")
}

func (*cacheVolumeTestMutableRef) StampUpper(context.Context) error {
	return nil
}

func (*cacheVolumeTestMutableRef) UpperStatus(context.Context) (bkcache.UpperStatus, error) {
	return bkcache.UpperUnknown, nil
}

type cacheVolumeTestPersistedObjectCache struct {
	resultID uint64
	seen     []dagql.AnyResult
}

func (c *cacheVolumeTestPersistedObjectCache) PersistedResultID(res dagql.AnyResult) (uint64, error) {
	c.seen = append(c.seen, res)
	return c.resultID, nil
}

func cacheVolumeTestDirectoryResult(t *testing.T, srv *dagql.Server, op string) dagql.ObjectResult[*Directory] {
	t.Helper()
	res, err := dagql.NewObjectResultForCall(&Directory{}, srv, &dagql.ResultCall{
		Kind:        dagql.ResultCallKindSynthetic,
		SyntheticOp: op,
		Type:        dagql.NewResultCallType((&Directory{}).Type()),
	})
	require.NoError(t, err)
	return res
}

func TestCacheVolumeUsageIdentityUsesLiveSnapshotID(t *testing.T) {
	t.Parallel()

	ref := &cacheVolumeTestMutableRef{
		cacheVolumeTestImmutableRef: cacheVolumeTestImmutableRef{
			id:         "mutable-1",
			snapshotID: "snapshot-123",
		},
	}
	cache := NewCache("cache-key", "ns", dagql.Null[dagql.ObjectResult[*Directory]](), CacheSharingModeShared, "")
	cache.snapshot = ref

	require.Equal(t, []string{"snapshot-123"}, cache.CacheUsageIdentities())
}

func TestCacheVolumeUsageSizeUsesLiveSnapshotID(t *testing.T) {
	t.Parallel()

	ref := &cacheVolumeTestImmutableRef{
		id:         "immutable-1",
		snapshotID: "snapshot-123",
		size:       42,
	}
	cache := NewCache("cache-key", "ns", dagql.Null[dagql.ObjectResult[*Directory]](), CacheSharingModeShared, "")
	cache.snapshot = &cacheVolumeTestMutableRef{cacheVolumeTestImmutableRef: *ref}

	size, ok, err := cache.CacheUsageSize(context.Background(), nil, "snapshot-123")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, int64(42), size)
}

func TestCacheVolumeUsageSizeUsesPersistedSnapshotID(t *testing.T) {
	t.Parallel()

	manager := &cacheVolumeTestSnapshotManager{
		snapshotSizes: map[string]int64{
			"snapshot-123": 42,
		},
	}
	cache := NewCache("cache-key", "ns", dagql.Null[dagql.ObjectResult[*Directory]](), CacheSharingModeShared, "")
	cache.snapshotID = "snapshot-123"

	size, ok, err := cache.CacheUsageSize(context.Background(), manager, "snapshot-123")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, int64(42), size)
	require.Equal(t, []string{"snapshot-123"}, manager.snapshotSizeCalls)
}

func TestHTTPStateUsageSizeUsesPersistedSnapshotID(t *testing.T) {
	t.Parallel()

	manager := &cacheVolumeTestSnapshotManager{
		snapshotSizes: map[string]int64{
			"snapshot-123": 42,
		},
	}
	state := &HTTPState{
		snapshotID: "snapshot-123",
	}

	size, ok, err := state.CacheUsageSize(context.Background(), manager, "snapshot-123")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, int64(42), size)
	require.Empty(t, manager.getBySnapshotIDCalls)
	require.Equal(t, []string{"snapshot-123"}, manager.snapshotSizeCalls)
}

func TestCacheVolumeEncodePersistsSourceResultID(t *testing.T) {
	t.Parallel()

	query := &Query{Server: &cacheVolumeTestQueryServer{mockServer: &mockServer{}}}
	srv := newCoreDagqlServerForTest(t, query)
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*Directory]{}))
	source := cacheVolumeTestDirectoryResult(t, srv, "cache-volume-source")
	persisted := &cacheVolumeTestPersistedObjectCache{resultID: 17}

	cache := NewCache(
		"cache-key",
		"ns",
		dagql.NonNull(source),
		CacheSharingModeLocked,
		"1000:1000",
	)

	payload, err := cache.EncodePersistedObject(context.Background(), dagql.NewPersistEncodeContext(persisted, 0, nil))
	require.NoError(t, err)

	var raw persistedCacheVolumePayload
	require.NoError(t, json.Unmarshal(payload.JSON, &raw))
	require.Equal(t, uint64(17), raw.SourceResultID)
	require.Len(t, persisted.seen, 1)

	seenSource, ok := persisted.seen[0].(dagql.ObjectResult[*Directory])
	require.True(t, ok)
	require.Same(t, source.Self(), seenSource.Self())
}

func TestCacheVolumeAttachDependencyResultsAttachesSource(t *testing.T) {
	t.Parallel()

	query := &Query{Server: &cacheVolumeTestQueryServer{mockServer: &mockServer{}}}
	srv := newCoreDagqlServerForTest(t, query)
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*Directory]{}))
	source := cacheVolumeTestDirectoryResult(t, srv, "cache-volume-source")
	attachedSource := cacheVolumeTestDirectoryResult(t, srv, "cache-volume-attached-source")
	cache := NewCache("cache-key", "ns", dagql.NonNull(source), CacheSharingModeShared, "")

	deps, err := cache.AttachDependencyResults(context.Background(), nil, func(res dagql.AnyResult) (dagql.AnyResult, error) {
		seenSource, ok := res.(dagql.ObjectResult[*Directory])
		require.True(t, ok)
		require.Same(t, source.Self(), seenSource.Self())
		return attachedSource, nil
	})
	require.NoError(t, err)
	require.Len(t, deps, 1)
	require.Same(t, attachedSource.Self(), deps[0].(dagql.ObjectResult[*Directory]).Self())
	require.Same(t, attachedSource.Self(), cache.Source.Value.Self())
}

func TestCacheVolumeLockKeyUsesSourceID(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	query := &Query{Server: &cacheVolumeTestQueryServer{mockServer: &mockServer{}}}
	srv := newCoreDagqlServerForTest(t, query)
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*Directory]{}))
	dagCache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, dagCache.Close(context.Background()))
	})
	ctx = ContextWithQuery(dagql.ContextWithCache(ctx, dagCache), query)

	sourceCall := &dagql.ResultCall{
		Kind:        dagql.ResultCallKindSynthetic,
		SyntheticOp: "cache-volume-source",
		Type:        dagql.NewResultCallType((&Directory{}).Type()),
	}
	initialSource := cacheVolumeTestDirectoryResult(t, srv, "cache-volume-source")
	sourceAny, err := dagCache.GetOrInitCall(ctx, "session", srv, &dagql.CallRequest{
		ResultCall: sourceCall,
	}, dagql.ValueFunc(initialSource))
	require.NoError(t, err)
	source, ok := sourceAny.(dagql.ObjectResult[*Directory])
	require.True(t, ok)
	sourceID, err := source.ID()
	require.NoError(t, err)
	encodedSourceID, err := sourceID.Encode()
	require.NoError(t, err)

	cache := NewCache("cache-key", "ns", dagql.NonNull(source), CacheSharingModeLocked, "")
	lockKey, err := cache.lockKey()
	require.NoError(t, err)
	require.Contains(t, lockKey, encodedSourceID)
}

// A volume marked mergeable and the volume with the same key without the mark
// are two volumes, in the cache volume directory and for the locks, as two with
// another sharing mode are. A volume that is not marked has the lock key it had
// before the mark existed.
func TestCacheVolumeMergeableNamesTheVolume(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	none := dagql.Null[dagql.ObjectResult[*Directory]]()
	plain := NewCache("cache-key", "ns", none, CacheSharingModeLocked, "")
	marked := NewCache("cache-key", "ns", none, CacheSharingModeLocked, "")
	marked.Mergeable = true

	plainIdent, err := plain.dirIdentity(ctx)
	require.NoError(t, err)
	markedIdent, err := marked.dirIdentity(ctx)
	require.NoError(t, err)
	require.False(t, plainIdent.Mergeable)
	require.True(t, markedIdent.Mergeable)
	require.NotEqual(t, plainIdent.ID(), markedIdent.ID())

	plainLock, err := plain.lockKey()
	require.NoError(t, err)
	markedLock, err := marked.lockKey()
	require.NoError(t, err)
	require.NotEqual(t, plainLock, markedLock)
	require.NotContains(t, plainLock, "mergeable")
}

func TestCacheVolumeInitializeSnapshotCreatesMutableSnapshot(t *testing.T) {
	t.Parallel()

	ref := &cacheVolumeTestMutableRef{
		cacheVolumeTestImmutableRef: cacheVolumeTestImmutableRef{
			id:         "mutable-1",
			snapshotID: "snapshot-123",
		},
	}
	manager := &cacheVolumeTestSnapshotManager{
		newResult: ref,
	}
	query := &Query{
		Server: &cacheVolumeTestQueryServer{
			mockServer:   &mockServer{},
			cacheManager: manager,
		},
	}
	ctx := ContextWithQuery(context.Background(), query)

	cache := NewCache("cache-key", "ns", dagql.Null[dagql.ObjectResult[*Directory]](), CacheSharingModeShared, "")

	require.NoError(t, cache.InitializeSnapshot(ctx))
	require.Len(t, manager.newCalls, 1)
	require.Nil(t, manager.newCalls[0])
	require.Equal(t, ref, cache.getSnapshot())
	require.Equal(t, "/", cache.getSnapshotSelector())
}

func TestCacheVolumeDecodeDistinctPersistedResultsSharingSnapshot(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "cache.db")
	const snapshotID = "cache-volume-snapshot"

	cacheCall := func(field string) *dagql.ResultCall {
		return &dagql.ResultCall{
			Kind:  dagql.ResultCallKindField,
			Type:  dagql.NewResultCallType((&CacheVolume{}).Type()),
			Field: field,
		}
	}
	cacheResult := func(t *testing.T, srv *dagql.Server, call *dagql.ResultCall, key string) dagql.ObjectResult[*CacheVolume] {
		t.Helper()
		cache := NewCache(key, "ns", dagql.Null[dagql.ObjectResult[*Directory]](), CacheSharingModeLocked, "")
		cache.Mergeable = key == "cache-a"
		cache.snapshot = &cacheVolumeTestMutableRef{
			cacheVolumeTestImmutableRef: cacheVolumeTestImmutableRef{
				id:         key + "-mutable",
				snapshotID: snapshotID,
			},
		}
		res, err := dagql.NewObjectResultForCall(cache, srv, call)
		require.NoError(t, err)
		return res
	}
	cacheServer := func(manager bkcache.SnapshotManager) (*dagql.Server, *Query) {
		query := &Query{
			Server: &cacheVolumeTestQueryServer{
				mockServer:   &mockServer{},
				cacheManager: manager,
			},
		}
		srv := newCoreDagqlServerForTest(t, query)
		srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*CacheVolume]{}))
		return srv, query
	}

	callA := cacheCall("cache-volume-a")
	callB := cacheCall("cache-volume-b")

	cacheA, err := dagql.NewCache(ctx, dbPath, nil, nil)
	require.NoError(t, err)
	srvA, _ := cacheServer(nil)
	ctxA := dagql.ContextWithCache(ctx, cacheA)

	resA, err := cacheA.GetOrInitCall(ctxA, "session-a", srvA, &dagql.CallRequest{
		ResultCall:    callA,
		IsPersistable: true,
	}, dagql.ValueFunc(cacheResult(t, srvA, callA, "cache-a")))
	require.NoError(t, err)
	resB, err := cacheA.GetOrInitCall(ctxA, "session-a", srvA, &dagql.CallRequest{
		ResultCall:    callB,
		IsPersistable: true,
	}, dagql.ValueFunc(cacheResult(t, srvA, callB, "cache-b")))
	require.NoError(t, err)

	resultIDA, err := cacheA.PersistedResultID(resA)
	require.NoError(t, err)
	resultIDB, err := cacheA.PersistedResultID(resB)
	require.NoError(t, err)
	require.NotEqual(t, resultIDA, resultIDB)

	require.NoError(t, cacheA.ReleaseSession(ctxA, "session-a"))
	require.NoError(t, cacheA.Close(ctx))

	managerB := &cacheVolumeTestSnapshotManager{
		mutableBySnapshotID: map[string]bkcache.MutableRef{
			snapshotID: &cacheVolumeTestMutableRef{
				cacheVolumeTestImmutableRef: cacheVolumeTestImmutableRef{
					id:         "cache-volume-mutable",
					snapshotID: snapshotID,
				},
			},
		},
		lockMutableSnapshotID: true,
	}
	cacheB, err := dagql.NewCache(ctx, dbPath, managerB, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, cacheB.Close(context.Background()))
	})
	srvB, queryB := cacheServer(managerB)
	ctxB := ContextWithQuery(dagql.ContextWithCache(ctx, cacheB), queryB)

	loadedA, err := cacheB.GetOrInitCall(ctxB, "session-b", srvB, &dagql.CallRequest{
		ResultCall:    callA,
		IsPersistable: true,
	}, func(context.Context) (dagql.AnyResult, error) {
		return nil, errors.New("unexpected initializer for first persisted cache volume")
	})
	require.NoError(t, err)

	loadedB, err := cacheB.GetOrInitCall(ctxB, "session-b", srvB, &dagql.CallRequest{
		ResultCall:    callB,
		IsPersistable: true,
	}, func(context.Context) (dagql.AnyResult, error) {
		return nil, errors.New("unexpected initializer for second persisted cache volume")
	})
	require.NoError(t, err)
	require.Empty(t, managerB.getMutableBySnapshotIDCalls)

	loadedCacheA, ok := loadedA.(dagql.ObjectResult[*CacheVolume])
	require.True(t, ok)
	loadedCacheB, ok := loadedB.(dagql.ObjectResult[*CacheVolume])
	require.True(t, ok)

	// Whether a volume was marked mergeable survives the restart, for the
	// volume that was and the one that was not.
	require.True(t, loadedCacheA.Self().Mergeable)
	require.False(t, loadedCacheB.Self().Mergeable)

	require.NoError(t, loadedCacheA.Self().InitializeSnapshot(ctxB))
	require.NoError(t, loadedCacheB.Self().InitializeSnapshot(ctxB))
	require.Equal(t, []string{snapshotID}, managerB.getMutableBySnapshotIDCalls)
	require.True(t, managerB.mutableSnapshotOpen[snapshotID])

	// After the restart, the volume that opened the snapshot from disk reports
	// it reopened, and the one that found it already open reports that.
	require.Equal(t, telemetryattrs.CacheVolumeStateReopened, loadedCacheA.Self().noteMount().state)
	require.Equal(t, telemetryattrs.CacheVolumeStateOpen, loadedCacheB.Self().noteMount().state)
	require.Equal(t, telemetryattrs.CacheVolumeStateReused, loadedCacheA.Self().noteMount().state)

	require.NoError(t, loadedCacheA.Self().OnRelease(ctxB))
	require.True(t, managerB.mutableSnapshotOpen[snapshotID])
	require.NoError(t, loadedCacheB.Self().OnRelease(ctxB))
	require.False(t, managerB.mutableSnapshotOpen[snapshotID])

	// A released volume's bookkeeping goes with its snapshot: reacquired, it
	// reports the snapshot reopened again. This checks the bookkeeping, not
	// when the engine releases a volume.
	require.NoError(t, loadedCacheA.Self().InitializeSnapshot(ctxB))
	require.Equal(t, telemetryattrs.CacheVolumeStateReopened, loadedCacheA.Self().noteMount().state)
	require.NoError(t, loadedCacheA.Self().OnRelease(ctxB))
}

func newCacheVolumeMountTest(t *testing.T) (context.Context, *CacheVolume, *cacheVolumeTestSnapshotManager) {
	t.Helper()
	manager := &cacheVolumeTestSnapshotManager{
		newResult: &cacheVolumeTestMutableRef{
			cacheVolumeTestImmutableRef: cacheVolumeTestImmutableRef{
				id:         "mutable-1",
				snapshotID: "snapshot-123",
			},
		},
	}
	query := &Query{
		Server: &cacheVolumeTestQueryServer{
			mockServer:   &mockServer{},
			cacheManager: manager,
		},
	}
	ctx := ContextWithQuery(context.Background(), query)
	cache := NewCache("cache-key", "ns", dagql.Null[dagql.ObjectResult[*Directory]](), CacheSharingModeShared, "")
	return ctx, cache, manager
}

func TestCacheVolumeMountReportsNewThenReused(t *testing.T) {
	t.Parallel()
	ctx, cache, _ := newCacheVolumeMountTest(t)

	require.NoError(t, cache.InitializeSnapshot(ctx))
	first := cache.noteMount()
	require.Equal(t, telemetryattrs.CacheVolumeStateNew, first.state)
	require.Equal(t, "snapshot-123", first.snapshot)
	require.Equal(t, telemetryattrs.CacheVolumeStateReused, cache.noteMount().state)
	require.Equal(t, telemetryattrs.CacheVolumeStateReused, cache.noteMount().state)
}

func TestCacheVolumeConcurrentFirstMountsReportNewOnce(t *testing.T) {
	t.Parallel()
	ctx, cache, _ := newCacheVolumeMountTest(t)
	require.NoError(t, cache.InitializeSnapshot(ctx))

	const mounts = 16
	states := make(chan string, mounts)
	var wg sync.WaitGroup
	for range mounts {
		wg.Go(func() {
			states <- cache.noteMount().state
		})
	}
	wg.Wait()
	close(states)
	counts := map[string]int{}
	for state := range states {
		counts[state]++
	}
	require.Equal(t, map[string]int{
		telemetryattrs.CacheVolumeStateNew:    1,
		telemetryattrs.CacheVolumeStateReused: mounts - 1,
	}, counts)
}

// A mount is reported as an event on the span that mounts the volume, not as
// a span or log line of its own, which the CLI and Dagger Cloud would show.
func TestCacheVolumeMountReportsAnEventOnTheMountingSpan(t *testing.T) {
	t.Parallel()
	ctx, cache, _ := newCacheVolumeMountTest(t)
	require.NoError(t, cache.InitializeSnapshot(ctx))

	spans := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithSpanProcessor(spans),
	)
	ctx, exec := tp.Tracer("test").Start(ctx, "exec")
	mount := cache.noteMount()
	reportCacheVolumeMount(ctx, cache, "/cache", mount.state, telemetryattrs.CacheVolumeSnapshotAttr, mount.snapshot)
	exec.End()

	ended := spans.Ended()
	require.Len(t, ended, 1, "the report must not start a span of its own")
	events := ended[0].Events()
	require.Len(t, events, 1)
	require.Equal(t, telemetryattrs.CacheVolumeMountEvent, events[0].Name)
	require.ElementsMatch(t, []attribute.KeyValue{
		attribute.String(telemetryattrs.CacheVolumeKeyAttr, "cache-key"),
		attribute.String(telemetryattrs.CacheVolumeNamespaceAttr, "ns"),
		attribute.String(telemetryattrs.CacheVolumeSharingAttr, "SHARED"),
		attribute.String(telemetryattrs.CacheVolumeTargetAttr, "/cache"),
		attribute.String(telemetryattrs.CacheVolumeSnapshotAttr, "snapshot-123"),
		attribute.String(telemetryattrs.CacheVolumeStateAttr, telemetryattrs.CacheVolumeStateNew),
	}, events[0].Attributes)
}

// A snapshot discarded after a failed lease sync takes its bookkeeping with
// it: the next one starts over.
func TestCacheVolumeMountAfterDiscardReportsNew(t *testing.T) {
	t.Parallel()
	ctx, cache, manager := newCacheVolumeMountTest(t)

	syncOwed, discard, err := cache.ensureBackingSnapshot(ctx)
	require.NoError(t, err)
	require.True(t, syncOwed, "a new snapshot owes a lease sync")
	require.NotNil(t, discard)
	require.Equal(t, telemetryattrs.CacheVolumeStateNew, cache.noteMount().state)
	require.NoError(t, discard(ctx))

	_, _, err = cache.ensureBackingSnapshot(ctx)
	require.NoError(t, err)
	require.Len(t, manager.newCalls, 2)
	require.Equal(t, telemetryattrs.CacheVolumeStateNew, cache.noteMount().state)
	require.Equal(t, telemetryattrs.CacheVolumeStateReused, cache.noteMount().state)
}

var _ bkcache.ImmutableRef = (*cacheVolumeTestImmutableRef)(nil)
var _ bkcache.MutableRef = (*cacheVolumeTestMutableRef)(nil)
var _ bkcache.SnapshotManager = (*cacheVolumeTestSnapshotManager)(nil)
var _ dagql.PersistedObject = (*CacheVolume)(nil)

func (*cacheVolumeTestSnapshotManager) PinSnapshot(context.Context, string) (bkcache.ImmutableRef, error) {
	panic("unexpected PinSnapshot")
}

func (*cacheVolumeTestSnapshotManager) LeaseExistingSnapshot(context.Context, string) (bkcache.ImmutableRef, error) {
	panic("unexpected LeaseExistingSnapshot")
}
