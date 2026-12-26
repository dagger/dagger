// Package testutil builds real local snapshot and content stores for transfer
// tests. The stores need no privileges: see inplace.go for what that costs.
package testutil

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/diff"
	"github.com/containerd/containerd/v2/core/diff/apply"
	"github.com/containerd/containerd/v2/core/leases"
	"github.com/containerd/containerd/v2/core/metadata"
	"github.com/containerd/containerd/v2/core/mount"
	ctdsnapshots "github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/plugins/snapshots/native"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/blobstore"
	containerdsnapshot "github.com/dagger/dagger/engine/snapshots/containerd"
	digest "github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

const Namespace = "snapshot-transfer-test"

type Store struct {
	Manager   bkcache.SnapshotManager
	Content   *containerdsnapshot.Store
	Snapshots bkcache.Snapshotter
	Leases    leases.Manager
	DB        *metadata.DB
	Applies   atomic.Int64
	// ContentRead counts the bytes read from the content store.
	ContentRead atomic.Int64
	Diffs       atomic.Int64
	BeforeWrite func([]byte) error
	// BeforeWriter runs before each content writer the manager and its
	// differ open, with the descriptor they open it for: the media type of a
	// diff's blob, whichever differ computes it.
	BeforeWriter func(ctx context.Context, desc ocispecs.Descriptor) error
	// AfterCommit runs after each content write commits, on the writer's
	// goroutine and with its context, before the commit returns.
	AfterCommit func(ctx context.Context, dgst digest.Digest)
	BeforeApply func(context.Context, ocispecs.Descriptor) error
	// AfterApply runs when each apply that BeforeApply let start returns.
	AfterApply func(context.Context, ocispecs.Descriptor)
	BeforeDiff func(context.Context) error
	// BeforeSnapshotUpdate runs before each snapshot label update.
	BeforeSnapshotUpdate func(context.Context, ctdsnapshots.Info) error
	// BeforeStat runs before each snapshot Stat the manager makes.
	BeforeStat func(ctx context.Context, key string)
	// AfterUsage runs after each snapshot usage walk the manager makes, before
	// the manager gets the result.
	AfterUsage func(ctx context.Context, key string)
	// AfterInfo runs after each content Info the manager makes, with its
	// digest and its error.
	AfterInfo func(ctx context.Context, dgst digest.Digest, err error)
	// BeforeReaderAt runs before each content reader the manager opens.
	BeforeReaderAt func(ctx context.Context, desc ocispecs.Descriptor)
	// LeaseCommitErr, when set, rolls back each transaction the manager
	// makes through SnapshotManagerOpt.MetadataDB and returns it.
	LeaseCommitErr error
	BeforeAdd      func(context.Context, leases.Lease, leases.Resource) error
	AfterAdd       func(context.Context, leases.Lease, leases.Resource)
	AfterCreate    func(leases.Lease)
	root           string
	rawContent     *blobstore.Store
	// engineApplier makes the manager unpack with the engine's own applier.
	engineApplier bool

	// DecodeSlots, when set before the manager is (re)opened, is how many
	// layers it decodes at once (SnapshotManagerOpt.DecodeSlots). Unset, it
	// is more than a test's layers wait for one another at once, not a count
	// of the machine's cores.
	DecodeSlots int

	// SharedMountLinger and MaxIdleSharedMounts, when set before the manager
	// is (re)opened, bound its idle shared read-only mounts.
	SharedMountLinger   time.Duration
	MaxIdleSharedMounts int
	// LocalMounts and LocalUnmounts count the shared read-only mounts made
	// and unmounted; they are made in place, without privileges.
	LocalMounts   atomic.Int64
	LocalUnmounts atomic.Int64
	// BeforeLocalUnmount runs before each of those unmounts.
	BeforeLocalUnmount func()

	// snapshotter names the store's snapshotter: native or overlayfs.
	snapshotter string
	// memoryContentHashes makes the manager keep content-hash trees in
	// memory rather than in files.
	memoryContentHashes bool
}

func NewStore(t testing.TB) *Store {
	t.Helper()
	return newStore(t, t.TempDir(), "native", native.NewSnapshotter)
}

// NewStoreWithMemoryContentHashes is NewStore with a manager that keeps the
// content-hash trees in memory, as one without a ContentHashDir does.
func NewStoreWithMemoryContentHashes(t testing.TB) *Store {
	t.Helper()
	s := &Store{memoryContentHashes: true}
	return s.init(t, t.TempDir(), "native", native.NewSnapshotter)
}

// NewStoreWithImageBlobs is NewStore with a content store that holds the
// blobs under dir in place, as the engine holds its image's.
func NewStoreWithImageBlobs(t testing.TB, dir string) *Store {
	t.Helper()
	return newStore(t, t.TempDir(), "native", native.NewSnapshotter, blobstore.WithImageBlobs(dir))
}

func newStore(t testing.TB, root, snapshotter string, newSnapshotter func(root string) (ctdsnapshots.Snapshotter, error), contentOpts ...blobstore.Option) *Store {
	t.Helper()
	return (&Store{}).init(t, root, snapshotter, newSnapshotter, contentOpts...)
}

func (s *Store) init(t testing.TB, root, snapshotter string, newSnapshotter func(root string) (ctdsnapshots.Snapshotter, error), contentOpts ...blobstore.Option) *Store {
	t.Helper()
	s.root, s.snapshotter = root, snapshotter
	rawContent, err := blobstore.New(filepath.Join(s.root, "content"), contentOpts...)
	require.NoError(t, err)
	s.rawContent = rawContent
	rawSnapshots, err := newSnapshotter(filepath.Join(s.root, "snapshots"))
	require.NoError(t, err)
	db, err := bolt.Open(filepath.Join(s.root, "metadata.db"), 0600, nil)
	require.NoError(t, err)
	s.DB = metadata.NewDB(db, rawContent, map[string]ctdsnapshots.Snapshotter{snapshotter: rawSnapshots})
	require.NoError(t, s.DB.Init(context.Background()))
	s.StartImage(t)
	s.Leases = bkcache.NewLeaseManager(metadata.NewLeaseManager(s.DB), Namespace)
	s.Content = containerdsnapshot.NewContentStore(s.DB.ContentStore(), Namespace)
	s.Snapshots = containerdsnapshot.NewSnapshotter(snapshotter, s.DB.Snapshotter(snapshotter), Namespace)
	s.openManager(t)
	t.Cleanup(func() {
		require.NoError(t, s.Manager.Close())
		require.NoError(t, rawSnapshots.Close())
		require.NoError(t, db.Close())
	})
	return s
}

func (s *Store) openManager(t testing.TB) {
	t.Helper()
	var err error
	contentHashDir := filepath.Join(s.root, "contenthash")
	if s.memoryContentHashes {
		contentHashDir = ""
	}
	// The in-place applier and differ read and write through the same
	// observed wrapper the manager uses, so BeforeWrite sees a fallback
	// diff's blob writes as it sees the manager's own.
	observed := observedContent{Store: s.Content, owner: s}
	applierFrom := func(provider content.Provider) diff.Applier {
		if s.engineApplier {
			return &observedApplier{Applier: bkcache.NewLayerApplier(provider), store: s}
		}
		if s.snapshotter == "overlayfs" {
			return &observedApplier{Applier: apply.NewFileSystemApplier(provider), store: s}
		}
		return &observedApplier{Applier: inPlaceApplier{store: provider}, store: s}
	}
	s.Manager, err = bkcache.NewSnapshotManager(bkcache.SnapshotManagerOpt{
		Snapshotter: &observedSnapshotter{Snapshotter: s.Snapshots, store: s}, ContentStore: observed,
		LeaseManager:   &observedLeases{Manager: s.Leases, store: s},
		Applier:        applierFrom(observed),
		ApplyFrom:      applierFrom,
		Differ:         &observedDiffer{Comparer: inPlaceDiffer{store: observed}, store: s},
		MountPoolRoot:  filepath.Join(s.root, "mounts"),
		MetadataDB:     observedTransactor{DB: s.DB, store: s},
		InPlaceContent: s.rawContent.InPlace,
		LocalMounter: func(ms []mount.Mount) bkcache.Mounter {
			return &inPlaceMounter{store: s, mounts: ms}
		},
		SharedMountLinger:   s.SharedMountLinger,
		MaxIdleSharedMounts: s.MaxIdleSharedMounts,
		ContentHashDir:      contentHashDir,
		DecodeSlots:         cmp.Or(s.DecodeSlots, 64),
	})
	require.NoError(t, err)
}

// WithSharedMounts reopens the manager with the given bounds on its idle
// shared read-only mounts, keeping the persistent metadata.
func (s *Store) WithSharedMounts(t testing.TB, linger time.Duration, maxIdle int) {
	t.Helper()
	s.SharedMountLinger, s.MaxIdleSharedMounts = linger, maxIdle
	s.Reload(t)
}

func (s *Store) Reload(t testing.TB) {
	t.Helper()
	rows := s.Manager.PersistentMetadataRows()
	require.NoError(t, s.Manager.Close())
	s.openManager(t)
	require.NoError(t, s.Manager.LoadPersistentMetadata(rows))
}

// UseEngineApplier reopens the manager unpacking layers with the engine's
// own applier, keeping the persistent metadata.
func (s *Store) UseEngineApplier(t testing.TB) {
	t.Helper()
	s.engineApplier = true
	s.Reload(t)
}

// StartImage does what an engine does with its image's blobs at start: it
// forgets the records of those a previous image held and this one doesn't.
func (s *Store) StartImage(t testing.TB) {
	t.Helper()
	require.NoError(t, s.rawContent.ForgetLostImageBlobs(namespaces.WithNamespace(context.Background(), Namespace), s.DB.ContentStore()))
}

func (s *Store) GC(t testing.TB) {
	t.Helper()
	_, err := s.DB.GarbageCollect(namespaces.WithNamespace(context.Background(), Namespace))
	require.NoError(t, err)
}

// Build writes through an ordinary mutable ref, commits, and keeps an ordinary
// owner lease. The caller can release that owner independently of returned refs.
func (s *Store) Build(t testing.TB, parent bkcache.ImmutableRef, name, value string) (bkcache.ImmutableRef, string) {
	t.Helper()
	if name == "" {
		return s.BuildWith(t, parent, nil)
	}
	return s.BuildWith(t, parent, func(root string) {
		path := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0755))
		require.NoError(t, os.WriteFile(path, []byte(value), 0640))
		require.NoError(t, os.Chtimes(path, FileTime, FileTime))
	})
}

// BuildWith is Build with write making the layer's changes under its root. A
// nil write makes no changes.
func (s *Store) BuildWith(t testing.TB, parent bkcache.ImmutableRef, write func(root string)) (bkcache.ImmutableRef, string) {
	t.Helper()
	ctx := context.Background()
	owner, err := s.Leases.Create(ctx, leases.WithRandomID())
	require.NoError(t, err)
	ctx = leases.WithLease(ctx, owner.ID)
	mut, err := s.Manager.New(ctx, parent)
	require.NoError(t, err)
	mounted, err := mut.Mount(ctx, false)
	require.NoError(t, err)
	mounter := bkcache.LocalMounter(mounted)
	root, err := mounter.Mount()
	require.NoError(t, err)
	if write != nil {
		write(root)
	}
	require.NoError(t, mounter.Unmount())
	var ref bkcache.ImmutableRef
	if write == nil {
		// No filesystem changes were made. Exercise the ordinary commit path
		// with known empty usage, as snapshot diff application can supply.
		ref, err = mut.CommitWithUsage(ctx, ctdsnapshots.Usage{})
	} else {
		ref, err = mut.Commit(ctx)
	}
	require.NoError(t, err)
	require.NoError(t, s.Manager.AttachLease(ctx, owner.ID, ref.SnapshotID()))
	t.Cleanup(func() {
		require.NoError(t, ref.Release(context.Background()))
		require.NoError(t, s.Manager.RemoveLease(context.Background(), owner.ID))
	})
	return ref, owner.ID
}

var FileTime = time.Unix(1700000000, 0).UTC()

func CheckFile(t testing.TB, ref bkcache.ImmutableRef, name, want string) {
	t.Helper()
	root := Root(t, ref)
	data, err := os.ReadFile(filepath.Join(root, name))
	require.NoError(t, err)
	require.Equal(t, want, string(data))
	info, err := os.Stat(filepath.Join(root, name))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0640), info.Mode().Perm())
	require.Equal(t, FileTime, info.ModTime().UTC())
}

type Provider struct {
	content.InfoReaderProvider
	Reads      atomic.Int64
	BeforeRead func(context.Context, ocispecs.Descriptor) error
}

func (p *Provider) ReaderAt(ctx context.Context, desc ocispecs.Descriptor) (content.ReaderAt, error) {
	p.Reads.Add(1)
	if p.BeforeRead != nil {
		if err := p.BeforeRead(ctx, desc); err != nil {
			return nil, err
		}
	}
	return p.InfoReaderProvider.ReaderAt(ctx, desc)
}

type observedTransactor struct {
	*metadata.DB
	store *Store
}

func (t observedTransactor) Update(fn func(*bolt.Tx) error) error {
	return t.DB.Update(func(tx *bolt.Tx) error {
		if err := fn(tx); err != nil {
			return err
		}
		return t.store.LeaseCommitErr
	})
}

type observedSnapshotter struct {
	bkcache.Snapshotter
	store *Store
}

func (s *observedSnapshotter) Stat(ctx context.Context, key string) (ctdsnapshots.Info, error) {
	if s.store.BeforeStat != nil {
		s.store.BeforeStat(ctx, key)
	}
	return s.Snapshotter.Stat(ctx, key)
}

func (s *observedSnapshotter) Usage(ctx context.Context, key string) (ctdsnapshots.Usage, error) {
	usage, err := s.Snapshotter.Usage(ctx, key)
	if s.store.AfterUsage != nil {
		s.store.AfterUsage(ctx, key)
	}
	return usage, err
}

func (s *observedSnapshotter) Update(ctx context.Context, info ctdsnapshots.Info, fieldpaths ...string) (ctdsnapshots.Info, error) {
	if s.store.BeforeSnapshotUpdate != nil {
		if err := s.store.BeforeSnapshotUpdate(ctx, info); err != nil {
			return ctdsnapshots.Info{}, err
		}
	}
	return s.Snapshotter.Update(ctx, info, fieldpaths...)
}

type observedApplier struct {
	diff.Applier
	store *Store
}

func (a *observedApplier) Apply(ctx context.Context, desc ocispecs.Descriptor, mounts []mount.Mount, opts ...diff.ApplyOpt) (ocispecs.Descriptor, error) {
	a.store.Applies.Add(1)
	if a.store.BeforeApply != nil {
		if err := a.store.BeforeApply(ctx, desc); err != nil {
			return ocispecs.Descriptor{}, err
		}
	}
	if a.store.AfterApply != nil {
		defer a.store.AfterApply(ctx, desc)
	}
	return a.Applier.Apply(ctx, desc, mounts, opts...)
}

type observedDiffer struct {
	diff.Comparer
	store *Store
}

func (d *observedDiffer) Compare(ctx context.Context, lower, upper []mount.Mount, opts ...diff.Opt) (ocispecs.Descriptor, error) {
	d.store.Diffs.Add(1)
	if d.store.BeforeDiff != nil {
		if err := d.store.BeforeDiff(ctx); err != nil {
			return ocispecs.Descriptor{}, err
		}
	}
	return d.Comparer.Compare(ctx, lower, upper, opts...)
}

type observedLeases struct {
	leases.Manager
	store *Store
}

func (l *observedLeases) AddResource(ctx context.Context, lease leases.Lease, resource leases.Resource) error {
	if l.store.BeforeAdd != nil {
		if err := l.store.BeforeAdd(ctx, lease, resource); err != nil {
			return err
		}
	}
	if err := l.Manager.AddResource(ctx, lease, resource); err != nil {
		return err
	}
	if l.store.AfterAdd != nil {
		l.store.AfterAdd(ctx, lease, resource)
	}
	return nil
}

func (l *observedLeases) Create(ctx context.Context, opts ...leases.Opt) (leases.Lease, error) {
	lease, err := l.Manager.Create(ctx, opts...)
	if err == nil && l.store.AfterCreate != nil {
		l.store.AfterCreate(lease)
	}
	return lease, err
}

// observedContent retains the actual content store and injects only a writer
// boundary failure, so import tests exercise the real copy and cleanup path.
type observedContent struct {
	content.Store
	owner *Store
}

// Info runs the owner's AfterInfo.
func (s observedContent) Info(ctx context.Context, dgst digest.Digest) (content.Info, error) {
	info, err := s.Store.Info(ctx, dgst)
	if s.owner.AfterInfo != nil {
		s.owner.AfterInfo(ctx, dgst, err)
	}
	return info, err
}

// ReaderAt counts the bytes read from the content store in ContentRead.
func (s observedContent) ReaderAt(ctx context.Context, desc ocispecs.Descriptor) (content.ReaderAt, error) {
	if s.owner.BeforeReaderAt != nil {
		s.owner.BeforeReaderAt(ctx, desc)
	}
	ra, err := s.Store.ReaderAt(ctx, desc)
	if err != nil {
		return nil, err
	}
	return observedReaderAt{ReaderAt: ra, owner: s.owner}, nil
}

type observedReaderAt struct {
	content.ReaderAt
	owner *Store
}

func (r observedReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := r.ReaderAt.ReadAt(p, off)
	r.owner.ContentRead.Add(int64(n))
	return n, err
}

func (s observedContent) Writer(ctx context.Context, opts ...content.WriterOpt) (content.Writer, error) {
	if s.owner.BeforeWriter != nil {
		var wo content.WriterOpts
		for _, opt := range opts {
			if err := opt(&wo); err != nil {
				return nil, err
			}
		}
		if err := s.owner.BeforeWriter(ctx, wo.Desc); err != nil {
			return nil, err
		}
	}
	writer, err := s.Store.Writer(ctx, opts...)
	if err != nil {
		return nil, err
	}
	return observedWriter{Writer: writer, owner: s.owner}, nil
}

type observedWriter struct {
	content.Writer
	owner *Store
}

func (w observedWriter) Write(p []byte) (int, error) {
	if w.owner.BeforeWrite != nil {
		if err := w.owner.BeforeWrite(p); err != nil {
			return 0, err
		}
	}
	return w.Writer.Write(p)
}

func (w observedWriter) Commit(ctx context.Context, size int64, expected digest.Digest, opts ...content.Opt) error {
	if err := w.Writer.Commit(ctx, size, expected, opts...); err != nil {
		return err
	}
	if w.owner.AfterCommit != nil {
		w.owner.AfterCommit(ctx, expected)
	}
	return nil
}
