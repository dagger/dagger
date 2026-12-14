package snapshots_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/leases"
	"github.com/containerd/containerd/v2/pkg/labels"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	"github.com/dagger/dagger/internal/buildkit/client"
	"github.com/moby/sys/userns"
	digest "github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

// tarEntry is one entry of a hand-written layer: a directory (name ending in
// "/"), a symlink (link set) or a regular file, whiteouts included. Its owner
// is root unless uid and gid say otherwise, and xattrs are its extended
// attributes.
type tarEntry struct {
	name   string
	mode   int64
	body   string
	link   string
	uid    int
	gid    int
	xattrs map[string]string
}

// tarChain writes each layer as a gzipped tar blob to store's content and
// returns the chain of them, with store's content as its provider.
func tarChain(t *testing.T, store *testutil.Store, layers ...[]tarEntry) *bkcache.ExportChain {
	t.Helper()
	ctx := context.Background()
	chain := &bkcache.ExportChain{Provider: store.Content}
	for i, entries := range layers {
		var raw bytes.Buffer
		tw := tar.NewWriter(&raw)
		for _, e := range entries {
			hdr := &tar.Header{Name: e.name, Mode: e.mode, Uid: e.uid, Gid: e.gid, ModTime: testutil.FileTime, Typeflag: tar.TypeReg, Size: int64(len(e.body))}
			for name, value := range e.xattrs {
				if hdr.PAXRecords == nil {
					hdr.PAXRecords = map[string]string{}
				}
				hdr.PAXRecords["SCHILY.xattr."+name] = value
			}
			switch {
			case e.link != "":
				hdr.Typeflag, hdr.Linkname, hdr.Size = tar.TypeSymlink, e.link, 0
			case e.name[len(e.name)-1] == '/':
				hdr.Typeflag, hdr.Size = tar.TypeDir, 0
			}
			require.NoError(t, tw.WriteHeader(hdr))
			_, err := tw.Write([]byte(e.body))
			require.NoError(t, err)
		}
		require.NoError(t, tw.Close())
		var blob bytes.Buffer
		gz := gzip.NewWriter(&blob)
		_, err := gz.Write(raw.Bytes())
		require.NoError(t, err)
		require.NoError(t, gz.Close())
		desc := ocispecs.Descriptor{
			MediaType:   ocispecs.MediaTypeImageLayerGzip,
			Digest:      digest.FromBytes(blob.Bytes()),
			Size:        int64(blob.Len()),
			Annotations: map[string]string{labels.LabelUncompressed: digest.FromBytes(raw.Bytes()).String()},
		}
		require.NoError(t, content.WriteBlob(ctx, store.Content, fmt.Sprintf("tar-layer-%d", i), bytes.NewReader(blob.Bytes()), desc))
		chain.Layers = append(chain.Layers, bkcache.ExportLayer{Descriptor: desc})
	}
	return chain
}

// requireParents checks that ref's snapshot has n layers: itself and its
// parents.
func requireParents(t *testing.T, store *testutil.Store, ref bkcache.ImmutableRef, n int) {
	t.Helper()
	depth := 0
	for id := ref.SnapshotID(); id != ""; depth++ {
		var err error
		id, err = store.Manager.SnapshotParent(context.Background(), id)
		require.NoError(t, err)
	}
	require.Equal(t, n, depth, "one snapshot per layer, each on its parent")
}

// On overlayfs a chain's layers apply at once: every layer's apply is in
// progress together, which an applier that lets none finish until all have
// started checks. The tree is the chain's, one snapshot per layer.
func TestImportChainOverlayAppliesLayersAtOnce(t *testing.T) {
	t.Parallel()
	const layers = 4
	producer, consumer := testutil.NewStore(t), testutil.NewOverlayStore(t)
	chain := layeredChain(t, producer, "layer", layers)
	var entered atomic.Int64
	all := make(chan struct{})
	consumer.BeforeApply = func(ctx context.Context, _ ocispecs.Descriptor) error {
		if entered.Add(1) == layers {
			close(all)
		}
		select {
		case <-all:
			return nil
		case <-time.After(10 * time.Second):
			return errors.New("the chain's layers did not all apply at once")
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
	ref := importChain(t, consumer, supplied(chain, chain.Provider))
	want := map[string]string{}
	for i := range layers {
		want[fmt.Sprintf("layer-%02d.txt", i)] = fmt.Sprintf("file 640 layer %d", i)
	}
	require.Equal(t, want, testutil.OverlayTree(t, ref))
	requireParents(t, consumer, ref, layers)
	require.EqualValues(t, layers, consumer.Applies.Load())
}

// A chain whose blobs arrive by Await applies each layer as soon as its own
// blob is in: a later layer applies while an earlier one's blob is still
// awaited. The tree is the chain's, one snapshot per layer.
func TestImportChainOverlayAppliesEachLayerAsItsBlobArrives(t *testing.T) {
	t.Parallel()
	producer, consumer := testutil.NewStore(t), testutil.NewOverlayStore(t)
	chain := layeredChain(t, producer, "layer", 2)
	first, last := chain.Layers[0].Descriptor, chain.Layers[1].Descriptor
	lastApplied := make(chan struct{})
	consumer.BeforeApply = func(_ context.Context, desc ocispecs.Descriptor) error {
		if desc.Digest == last.Digest {
			close(lastApplied)
		}
		return nil
	}
	await := func(ctx context.Context, desc ocispecs.Descriptor) error {
		if desc.Digest == first.Digest {
			select {
			case <-lastApplied:
			case <-time.After(10 * time.Second):
				return errors.New("the last layer did not apply while the first one's blob was awaited")
			case <-ctx.Done():
				return context.Cause(ctx)
			}
		}
		data, err := content.ReadBlob(ctx, chain.Provider, desc)
		if err != nil {
			return err
		}
		return content.WriteBlob(ctx, consumer.Content, "awaited-"+desc.Digest.Encoded(), bytes.NewReader(data), desc)
	}
	ref := importChain(t, consumer, &bkcache.ExportChain{Layers: chain.Layers, Await: await})
	require.Equal(t, map[string]string{"layer-00.txt": "file 640 layer 0", "layer-01.txt": "file 640 layer 1"}, testutil.OverlayTree(t, ref))
	requireParents(t, consumer, ref, 2)
	require.EqualValues(t, 2, consumer.Applies.Load())
}

// A layer that waits for its blob stops waiting once another import of the
// chain has imported it. That import never waits behind the later layers
// the waiting import applied and holds until their ordered commit: both
// finish, and each layer is applied once.
func TestImportChainOverlayAwaitEndsOnceAnotherImportHasTheLayer(t *testing.T) {
	t.Parallel()
	producer, consumer := testutil.NewStore(t), testutil.NewOverlayStore(t)
	chain := layeredChain(t, producer, "layer", 2)
	first, last := chain.Layers[0].Descriptor, chain.Layers[1].Descriptor
	lastApplied := make(chan struct{})
	var once sync.Once
	consumer.BeforeApply = func(_ context.Context, desc ocispecs.Descriptor) error {
		if desc.Digest == last.Digest {
			once.Do(func() { close(lastApplied) })
		}
		return nil
	}
	// The first layer's blob never arrives by Await.
	firstAwaited := make(chan struct{})
	await := func(ctx context.Context, desc ocispecs.Descriptor) error {
		if desc.Digest == first.Digest {
			close(firstAwaited)
			<-ctx.Done()
			return context.Cause(ctx)
		}
		data, err := content.ReadBlob(ctx, chain.Provider, desc)
		if err != nil {
			return err
		}
		return content.WriteBlob(ctx, consumer.Content, "awaited-"+desc.Digest.Encoded(), bytes.NewReader(data), desc)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type imported struct {
		ref bkcache.ImmutableRef
		err error
	}
	waiting := make(chan imported, 1)
	go func() {
		ref, err := consumer.Manager.ImportChain(ctx, &bkcache.ExportChain{Layers: chain.Layers, Await: await})
		waiting <- imported{ref, err}
	}()
	// The supplied import starts once the first layer waits and the last
	// is applied.
	for name, ch := range map[string]chan struct{}{"the first layer's wait": firstAwaited, "the last layer's apply": lastApplied} {
		select {
		case <-ch:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s did not start", name)
		}
	}
	supplying := make(chan imported, 1)
	go func() {
		ref, err := consumer.Manager.ImportChain(ctx, supplied(chain, chain.Provider))
		supplying <- imported{ref, err}
	}()
	for name, ch := range map[string]chan imported{"the supplied import": supplying, "the waiting import": waiting} {
		select {
		case got := <-ch:
			require.NoError(t, got.err, name)
			t.Cleanup(func() { require.NoError(t, got.ref.Release(context.Background())) })
			require.Equal(t, map[string]string{"layer-00.txt": "file 640 layer 0", "layer-01.txt": "file 640 layer 1"}, testutil.OverlayTree(t, got.ref), name)
		case <-time.After(10 * time.Second):
			t.Fatalf("%s did not finish", name)
		}
	}
	require.EqualValues(t, 2, consumer.Applies.Load(), "each layer is applied once")
}

// Layers applied apart give the tree overlayfs shows for the chain applied
// in order: a whiteout hides a file and a directory of the layers below it,
// and an opaque directory everything below it; a file replaced keeps the
// upper layer's bytes and mode.
func TestImportChainOverlayTree(t *testing.T) {
	t.Parallel()
	base := []tarEntry{
		{name: "a/", mode: 0o755},
		{name: "a/keep.txt", mode: 0o644, body: "keep"},
		{name: "a/gone.txt", mode: 0o644, body: "gone"},
		{name: "d/", mode: 0o755},
		{name: "d/old.txt", mode: 0o644, body: "old"},
		{name: "d/sub/", mode: 0o755},
		{name: "d/sub/x", mode: 0o644, body: "x"},
		{name: "r/", mode: 0o755},
		{name: "r/y", mode: 0o644, body: "y"},
		{name: "top.txt", mode: 0o644, body: "v1"},
		{name: "link", link: "a/keep.txt"},
	}
	whiteouts := []tarEntry{
		{name: "a/", mode: 0o755},
		{name: "a/.wh.gone.txt"},
		{name: ".wh.r"},
		{name: "top.txt", mode: 0o600, body: "v2"},
		{name: "n/", mode: 0o750},
		{name: "n/new.txt", mode: 0o644, body: "new"},
	}
	opaque := []tarEntry{
		{name: "d/", mode: 0o755},
		{name: "d/.wh..wh..opq"},
		{name: "d/fresh.txt", mode: 0o644, body: "fresh"},
	}
	added := []tarEntry{
		{name: "a/", mode: 0o755},
		{name: "a/added.txt", mode: 0o644, body: "added"},
	}
	want := map[string]string{
		"a":           "dir 755",
		"a/keep.txt":  "file 644 keep",
		"a/added.txt": "file 644 added",
		"d":           "dir 755",
		"d/old.txt":   "file 644 old",
		"d/sub":       "dir 755",
		"d/sub/x":     "file 644 x",
		"top.txt":     "file 600 v2",
		"link":        "symlink a/keep.txt",
		"n":           "dir 750",
		"n/new.txt":   "file 644 new",
	}
	t.Run("whiteouts", func(t *testing.T) {
		t.Parallel()
		producer, consumer := testutil.NewStore(t), testutil.NewOverlayStore(t)
		if err := consumer.CanMakeWhiteouts(); err != nil {
			t.Skipf("the store can't hold overlay whiteouts, which are device nodes: %v", err)
		}
		ref := importChain(t, consumer, tarChain(t, producer, base, whiteouts, added))
		require.Equal(t, want, testutil.OverlayTree(t, ref))
		requireParents(t, consumer, ref, 3)
	})
	t.Run("opaque directory", func(t *testing.T) {
		t.Parallel()
		producer, consumer := testutil.NewStore(t), testutil.NewOverlayStore(t)
		if err := consumer.CanMakeWhiteouts(); err != nil {
			t.Skipf("the store can't hold overlay whiteouts, which are device nodes: %v", err)
		}
		if err := consumer.CanMakeOpaque(); err != nil {
			t.Skipf("an opaque directory is marked by a trusted xattr, which takes CAP_SYS_ADMIN: %v", err)
		}
		ref := importChain(t, consumer, tarChain(t, producer, base, whiteouts, opaque, added))
		want := wantWithout(want, "d/")
		want["d/fresh.txt"] = "file 644 fresh"
		require.Equal(t, want, testutil.OverlayTree(t, ref))
		requireParents(t, consumer, ref, 4)
	})
}

// pullChain imports chain's layers in order, each onto its parent, as an
// image pull does: the blobs are in the store before the import.
func pullChain(t *testing.T, store *testutil.Store, chain *bkcache.ExportChain) bkcache.ImmutableRef {
	t.Helper()
	ctx := context.Background()
	owner, err := store.Leases.Create(ctx, leases.WithRandomID())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Leases.Delete(context.Background(), owner)) })
	fetchCtx := leases.WithLease(ctx, owner.ID)
	layers := make([]ocispecs.Descriptor, 0, len(chain.Layers))
	for _, layer := range chain.Layers {
		data, err := content.ReadBlob(ctx, chain.Provider, layer.Descriptor)
		require.NoError(t, err)
		require.NoError(t, content.WriteBlob(fetchCtx, store.Content, layer.Descriptor.Digest.String(), bytes.NewReader(data), layer.Descriptor))
		layers = append(layers, layer.Descriptor)
	}
	ref, err := store.Manager.ImportImage(ctx, &bkcache.ImportedImage{Ref: "local/pulled", Layers: layers}, bkcache.ImportImageOpts{ImageRef: "local/pulled", RecordType: client.UsageRecordTypeRegular})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ref.Release(context.Background())) })
	return ref
}

// posixACL returns the value of an ACL xattr: owner rwx, user 1234 r, group
// r-x, mask r-x, other r-x.
func posixACL() []byte {
	acl := []byte{2, 0, 0, 0}
	for _, e := range []struct {
		tag, perm uint16
		id        uint32
	}{{0x01, 7, 0xffffffff}, {0x02, 4, 1234}, {0x04, 5, 0xffffffff}, {0x10, 5, 0xffffffff}, {0x20, 5, 0xffffffff}} {
		acl = binary.LittleEndian.AppendUint16(acl, e.tag)
		acl = binary.LittleEndian.AppendUint16(acl, e.perm)
		acl = binary.LittleEndian.AppendUint32(acl, e.id)
	}
	return acl
}

// A directory a layer holds files under but has no entry for, as the OCI
// image spec's own example does, takes the owner, mode and extended
// attributes it has in the layers below, when the layers apply in order, each
// onto its parent, as a pull does, and what the kernel gives the directories
// made under a setgid directory or one with a default ACL. A chain restored
// with its layers applied apart, each with nothing below it, must give the
// whole tree the pull gives: the layer's directory, made with nothing to take
// them from, would hide the lower layer's, whatever it has. It does so by
// applying again, in order, a layer whose directories would differ.
func TestImportChainOverlayDirectoryWithoutEntry(t *testing.T) {
	t.Parallel()
	if userns.RunningInUserNS() {
		t.Skip("layers apply apart only outside a user namespace")
	}
	if os.Geteuid() != 0 {
		t.Skip("the layers' owners are not the test's own, which takes root")
	}
	owned := func(value string) map[string]string { return map[string]string{"user.owner": value} }
	acl := func(name string) map[string]string { return map[string]string{name: string(posixACL())} }
	for _, test := range []struct {
		name   string
		layers [][]tarEntry
		// whiteouts says the chain has whiteouts, and opaque an opaque
		// directory, which the store may not hold.
		whiteouts, opaque bool
		// acl says the chain has ACLs, which the store may not hold.
		acl bool
		// reapplied is the number of layers the import applies again, in
		// order, because their directories would differ applied apart.
		reapplied int
		// pulled is what the chain applied in order shows at some paths,
		// which checks that the pull is what the test says it is.
		pulled map[string]string
		// mtimes are paths whose mtime the pull and the restore share.
		mtimes []string
	}{
		{
			name: "no entry",
			layers: [][]tarEntry{
				{
					{name: "dir/", mode: 0o700, uid: 1000, gid: 1000, xattrs: owned("lower")},
					{name: "tmp/", mode: 0o1777},
				},
				{
					{name: "dir/file", mode: 0o644, body: "file"},
					{name: "tmp/x", mode: 0o644, body: "x"},
				},
			},
			reapplied: 1,
			pulled: map[string]string{
				"dir": "dir uid=1000 gid=1000 mode=0700 user.owner=lower",
				"tmp": "dir uid=0 gid=0 mode=1777",
			},
		},
		{
			name: "entry after its files",
			layers: [][]tarEntry{
				{
					{name: "dir/", mode: 0o700, uid: 1000, gid: 1000, xattrs: owned("lower")},
				},
				{
					{name: "dir/file", mode: 0o644, body: "file"},
					{name: "dir/", mode: 0o750},
				},
			},
			reapplied: 1,
			pulled: map[string]string{
				"dir": "dir uid=0 gid=0 mode=0750 user.owner=lower",
			},
		},
		{
			// A directory below that is root's, 0755 and without extended
			// attributes is what the layer's own directory is, so the
			// layer is not applied again.
			name: "a directory below the layer's own would be",
			layers: [][]tarEntry{
				{
					{name: "dir/", mode: 0o755},
				},
				{
					{name: "dir/file", mode: 0o644, body: "file"},
				},
			},
			pulled: map[string]string{
				"dir": "dir uid=0 gid=0 mode=0755",
			},
		},
		{
			name: "file below",
			layers: [][]tarEntry{
				{
					{name: "dir", mode: 0o644, body: "file", uid: 1000, gid: 1000},
				},
				{
					{name: "dir/file", mode: 0o644, body: "file"},
				},
			},
			pulled: map[string]string{
				"dir": "dir uid=0 gid=0 mode=0755",
			},
		},
		{
			// The lookup in the layers below follows a symlink at the path,
			// so the directory takes the attributes of its target.
			name: "symlink below",
			layers: [][]tarEntry{
				{
					{name: "real/", mode: 0o700, uid: 1000, gid: 1000},
					{name: "link", link: "real"},
				},
				{
					{name: "link/file", mode: 0o644, body: "file"},
				},
			},
			reapplied: 1,
			pulled: map[string]string{
				"link": "dir uid=1000 gid=1000 mode=0700",
				"real": "dir uid=1000 gid=1000 mode=0700",
			},
		},
		{
			name: "nested, where only some levels are below",
			layers: [][]tarEntry{
				{
					{name: "a/", mode: 0o700, uid: 1000, gid: 1000},
					{name: "a/b/", mode: 0o750, uid: 0, gid: 1000, xattrs: owned("b")},
				},
				{
					{name: "a/b/c/d/file", mode: 0o644, body: "file"},
					{name: "fresh/n/file", mode: 0o644, body: "file"},
				},
			},
			reapplied: 1,
			pulled: map[string]string{
				"a":       "dir uid=1000 gid=1000 mode=0700",
				"a/b":     "dir uid=0 gid=1000 mode=0750 user.owner=b",
				"a/b/c":   "dir uid=0 gid=0 mode=0755",
				"a/b/c/d": "dir uid=0 gid=0 mode=0755",
				"fresh":   "dir uid=0 gid=0 mode=0755",
				"fresh/n": "dir uid=0 gid=0 mode=0755",
			},
		},
		{
			// The third layer's directory takes what the second layer's got
			// from the first, which the commits in order make so.
			name: "each layer takes from the one below",
			layers: [][]tarEntry{
				{
					{name: "dir/", mode: 0o700, uid: 1000, gid: 1000, xattrs: owned("first")},
				},
				{
					{name: "dir/second", mode: 0o644, body: "second"},
				},
				{
					{name: "dir/third", mode: 0o644, body: "third"},
					{name: "other/third", mode: 0o644, body: "third"},
				},
			},
			reapplied: 2,
			pulled: map[string]string{
				"dir": "dir uid=1000 gid=1000 mode=0700 user.owner=first",
			},
		},
		{
			name: "whiteout of a file the directory held",
			layers: [][]tarEntry{
				{
					{name: "dir/", mode: 0o710, uid: 1000, gid: 1000},
					{name: "dir/old", mode: 0o644, body: "old"},
				},
				{
					{name: "dir/.wh.old"},
					{name: "dir/new", mode: 0o644, body: "new"},
				},
			},
			whiteouts: true,
			reapplied: 1,
			pulled: map[string]string{
				"dir": "dir uid=1000 gid=1000 mode=0710",
			},
		},
		{
			// A directory made under a setgid directory is in its group
			// and setgid too, when the layer is applied onto it.
			name: "a new directory in a setgid directory below",
			layers: [][]tarEntry{
				{
					{name: "a/", mode: 0o2775, gid: 1000},
				},
				{
					{name: "a/new/file", mode: 0o644, body: "file"},
				},
			},
			reapplied: 1,
			pulled: map[string]string{
				"a": "dir uid=0 gid=1000 mode=2775",
			},
		},
		{
			// The directory below is root's and 0755, as the layer's own
			// is made: but the layer's setgid directory above it makes it
			// group 1000 and setgid, and the layer applied onto its parent
			// gives it the group and mode of the one below.
			name: "a directory below a setgid directory the layer has a header for",
			layers: [][]tarEntry{
				{
					{name: "a/b/", mode: 0o755},
				},
				{
					{name: "a/", mode: 0o2775, gid: 1000},
					{name: "a/b/file", mode: 0o644, body: "file"},
				},
			},
			reapplied: 1,
			pulled: map[string]string{
				"a":   "dir uid=0 gid=1000 mode=2775",
				"a/b": "dir uid=0 gid=0 mode=0755",
			},
		},
		{
			// A chmod after the ACL changes its mask, so the header's
			// mode, which comes last, wins in a pull.
			name: "an access ACL below, and a header after the files",
			layers: [][]tarEntry{
				{
					{name: "d/", mode: 0o755, xattrs: acl("system.posix_acl_access")},
				},
				{
					{name: "d/f", mode: 0o644, body: "f"},
					{name: "d/", mode: 0o700},
				},
			},
			acl:       true,
			reapplied: 1,
		},
		{
			// What is made under a directory with a default ACL has it.
			name: "a default ACL below, and a new directory",
			layers: [][]tarEntry{
				{
					{name: "d/", mode: 0o755, xattrs: acl("system.posix_acl_default")},
				},
				{
					{name: "d/new/f", mode: 0o644, body: "f"},
				},
			},
			acl:       true,
			reapplied: 1,
		},
		{
			// A layer applies onto its snapshot's own directory, so d
			// is made from the layer's header alone, in a pull too, and
			// what is made under it has nothing of the default ACL below.
			name: "a default ACL below a directory the layer has a header for",
			layers: [][]tarEntry{
				{
					{name: "d/", mode: 0o755, xattrs: acl("system.posix_acl_default")},
				},
				{
					{name: "d/", mode: 0o755},
					{name: "d/new/f", mode: 0o644, body: "f"},
				},
			},
			acl: true,
		},
		{
			// The layer removes d/b with what it made in it, and replaces d
			// with a file.
			name: "a subtree the layer replaces by a file",
			layers: [][]tarEntry{
				{
					{name: "a/b/", mode: 0o700, uid: 1000, gid: 1000},
				},
				{
					{name: "a/b/f", mode: 0o644, body: "f"},
					{name: "a", mode: 0o644, body: "file"},
				},
			},
			reapplied: 1,
			pulled: map[string]string{
				"a": "file uid=0 gid=0 mode=0644 file",
			},
		},
		{
			name: "an ancestor the layer replaces by a symlink",
			layers: [][]tarEntry{
				{
					{name: "a/b/", mode: 0o700, uid: 1000, gid: 1000},
				},
				{
					{name: "a/b/f", mode: 0o644, body: "f"},
					{name: "a", link: "elsewhere"},
				},
			},
			reapplied: 1,
		},
		{
			// Only the opaque marker is made in d, which sets no mtime,
			// and a pull gives d the mtime of the d below.
			name: "an opaque marker and nothing else",
			layers: [][]tarEntry{
				{
					{name: "d/", mode: 0o755},
				},
				{
					{name: "d/.wh..wh..opq"},
				},
			},
			opaque:    true,
			reapplied: 1,
			mtimes:    []string{"d"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			producer, restored, pulled := testutil.NewStore(t), testutil.NewOverlayStore(t), testutil.NewOverlayStore(t)
			restored.UseEngineApplier(t)
			pulled.UseEngineApplier(t)
			if err := restored.CanSetXattr("user.probe", []byte("y")); err != nil {
				t.Skipf("the store can't hold a user.* extended attribute: %v", err)
			}
			if test.acl {
				if err := restored.CanSetXattr("system.posix_acl_default", posixACL()); err != nil {
					t.Skipf("the store can't hold an ACL: %v", err)
				}
			}
			if test.whiteouts {
				if err := restored.CanMakeWhiteouts(); err != nil {
					t.Skipf("the store can't hold overlay whiteouts, which are device nodes: %v", err)
				}
			}
			if test.opaque {
				if err := restored.CanMakeOpaque(); err != nil {
					t.Skipf("the store can't mark a directory opaque: %v", err)
				}
			}
			chain := tarChain(t, producer, test.layers...)
			pulledRef := pullChain(t, pulled, chain)
			pulledTree := testutil.OverlayDetailTree(t, pulledRef)
			for path, want := range test.pulled {
				require.Equal(t, want, pulledTree[path], "the chain applied in order, at %s", path)
			}
			imported := supplied(chain, chain.Provider)
			imported.Timing = &bkcache.ImportTiming{}
			restoredRef := importChain(t, restored, imported)
			requireParents(t, restored, restoredRef, len(test.layers))
			require.Equal(t, pulledTree, testutil.OverlayDetailTree(t, restoredRef), "the chain restored, its layers applied apart, as applied in order")
			for _, path := range test.mtimes {
				require.Equal(t, testutil.OverlayModTime(t, pulledRef, path), testutil.OverlayModTime(t, restoredRef, path), "the mtime of %s", path)
			}
			t.Logf("%d layers applied again in order", imported.Timing.Reapplied)
			require.Equal(t, test.reapplied, imported.Timing.Reapplied, "layers applied again in order")
		})
	}
}

// Two imports of chains that share their first layers, at once, apply each
// shared layer once: the one applying it holds the other off until it is
// committed, which the other then reuses.
func TestImportChainOverlaySharedLayersApplyOnce(t *testing.T) {
	t.Parallel()
	const shared = 4
	producer, consumer := testutil.NewStore(t), testutil.NewOverlayStore(t)
	var top bkcache.ImmutableRef
	for i := range shared {
		top, _ = producer.Build(t, top, fmt.Sprintf("shared-%d.txt", i), fmt.Sprintf("shared %d", i))
	}
	longer, _ := producer.Build(t, top, "own.txt", "own")
	chainA, chainB := exportChain(t, top), exportChain(t, longer)
	own := chainB.Layers[shared].Descriptor.Digest
	// No shared layer finishes applying until B's own layer has started:
	// B is importing by then, so both imports want the shared layers at
	// once.
	ownStarted := make(chan struct{})
	consumer.BeforeApply = func(ctx context.Context, desc ocispecs.Descriptor) error {
		if desc.Digest == own {
			close(ownStarted)
			return nil
		}
		select {
		case <-ownStarted:
			return nil
		case <-time.After(10 * time.Second):
			return errors.New("the other import never applied its own layer")
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
	var wg sync.WaitGroup
	refs := make([]bkcache.ImmutableRef, 2)
	errs := make([]error, 2)
	for i, chain := range []*bkcache.ExportChain{chainA, chainB} {
		wg.Go(func() {
			refs[i], errs[i] = consumer.Manager.ImportChain(context.Background(), supplied(chain, chain.Provider))
		})
	}
	wg.Wait()
	for i := range refs {
		require.NoError(t, errs[i])
		t.Cleanup(func() { require.NoError(t, refs[i].Release(context.Background())) })
	}
	require.EqualValues(t, shared+1, consumer.Applies.Load(), "each layer applied once")
	want := map[string]string{}
	for i := range shared {
		want[fmt.Sprintf("shared-%d.txt", i)] = fmt.Sprintf("file 640 shared %d", i)
	}
	require.Equal(t, want, testutil.OverlayTree(t, refs[0]))
	want["own.txt"] = "file 640 own"
	require.Equal(t, want, testutil.OverlayTree(t, refs[1]))
	requireParents(t, consumer, refs[1], shared+1)
}

// An import whose layer fails to apply while the others apply leaves no
// lease or partial content behind, and nothing holds the chain's layers: a
// later import of the chain succeeds, and once it is released nothing is left
// uncommitted.
func TestImportChainOverlayFailureReleasesEverything(t *testing.T) {
	t.Parallel()
	const layers, failing = 6, 2
	producer, consumer := testutil.NewStore(t), testutil.NewOverlayStore(t)
	chain := layeredChain(t, producer, "layer", layers)
	errApply := errors.New("injected apply failure")
	consumer.BeforeApply = func(_ context.Context, desc ocispecs.Descriptor) error {
		if desc.Digest == chain.Layers[failing].Descriptor.Digest {
			return errApply
		}
		return nil
	}
	ref, err := consumer.Manager.ImportChain(context.Background(), supplied(chain, chain.Provider))
	require.Nil(t, ref)
	require.ErrorIs(t, err, errApply)
	owners, err := consumer.Leases.List(context.Background())
	require.NoError(t, err)
	require.Empty(t, owners)
	writes, err := consumer.Content.ListStatuses(context.Background())
	require.NoError(t, err)
	require.Empty(t, writes)

	consumer.BeforeApply = nil
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ref, err = consumer.Manager.ImportChain(ctx, supplied(chain, chain.Provider))
	require.NoError(t, err)
	want := map[string]string{}
	for i := range layers {
		want[fmt.Sprintf("layer-%02d.txt", i)] = fmt.Sprintf("file 640 layer %d", i)
	}
	require.Equal(t, want, testutil.OverlayTree(t, ref))
	requireParents(t, consumer, ref, layers)
	require.NoError(t, ref.Release(context.Background()))
	consumer.GC(t)
	assertNoTemporaryResources(t, consumer)
}

// wantWithout returns tree without path's entries below dir.
func wantWithout(tree map[string]string, dir string) map[string]string {
	out := map[string]string{}
	for path, entry := range tree {
		if len(path) < len(dir) || path[:len(dir)] != dir {
			out[path] = entry
		}
	}
	return out
}

// A chain imported from a pack on overlayfs, whose layers apply apart,
// counts each layer that came with the pack, as an import in order does.
func TestImportChainOverlayFromPackCountsPacked(t *testing.T) {
	t.Parallel()
	producer, consumer := testutil.NewStore(t), testutil.NewOverlayStore(t)
	chain := layeredChain(t, producer, "packed", 3)
	descs := make([]ocispecs.Descriptor, 0, len(chain.Layers))
	for _, layer := range chain.Layers {
		descs = append(descs, layer.Descriptor)
	}
	imported := supplied(chain, newPackProvider(t, chain.Provider, descs...))
	imported.Timing = &bkcache.ImportTiming{}
	importChain(t, consumer, imported)
	require.Equal(t, len(chain.Layers), imported.Timing.Packed)
}

// A real overlay view's topmost layer holds what the snapshot shows: a file it
// changed, not its parent's; not a file only its parent holds; and, for a file it
// deleted, not the parent's file: a whiteout, or a file in place of its directory.
func TestSharedMountTopLayerOfAnOverlayView(t *testing.T) {
	t.Parallel()
	producer, consumer := testutil.NewStore(t), testutil.NewOverlayStore(t)
	parent, _ := producer.BuildWith(t, nil, func(root string) {
		for name, contents := range map[string]string{"changed.txt": "parent", "kept.txt": "parent", "deleted.txt": "parent"} {
			require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(contents), 0o644))
		}
		require.NoError(t, os.Mkdir(filepath.Join(root, "replaced"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, "replaced/under.txt"), []byte("parent"), 0o644))
	})
	child, _ := producer.BuildWith(t, parent, func(root string) {
		require.NoError(t, os.WriteFile(filepath.Join(root, "changed.txt"), []byte("child"), 0o644))
		if consumer.CanMakeWhiteouts() == nil {
			require.NoError(t, os.RemoveAll(filepath.Join(root, "replaced")))
			require.NoError(t, os.WriteFile(filepath.Join(root, "replaced"), []byte("child"), 0o644))
			require.NoError(t, os.Remove(filepath.Join(root, "deleted.txt")))
		}
	})
	ref := importChain(t, consumer, exportChain(t, child))

	mounted, err := ref.Mount(context.Background(), true)
	require.NoError(t, err)
	mounts, release, err := mounted.Mount()
	require.NoError(t, err)
	defer func() { require.NoError(t, release()) }()
	require.Len(t, mounts, 1)
	require.Equal(t, "overlay", mounts[0].Type)
	dir, ok := bkcache.TopLayerDir(mounts[0])
	require.True(t, ok)

	changed, err := os.ReadFile(filepath.Join(dir, "changed.txt"))
	require.NoError(t, err)
	require.Equal(t, "child", string(changed))
	_, err = os.Lstat(filepath.Join(dir, "kept.txt"))
	require.ErrorIs(t, err, os.ErrNotExist)
	if consumer.CanMakeWhiteouts() == nil {
		info, err := os.Lstat(filepath.Join(dir, "deleted.txt"))
		require.NoError(t, err)
		require.False(t, info.Mode().IsRegular())
		_, err = os.Lstat(filepath.Join(dir, "replaced/under.txt"))
		require.Error(t, err)
	}
}
