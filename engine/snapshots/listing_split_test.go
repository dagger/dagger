package snapshots

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/plugins/content/local"
	"github.com/dagger/dagger/internal/buildkit/util/compression"
	digest "github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

// fileBytes is n bytes of text that compresses, different for each seed.
func fileBytes(seed string, n int) string {
	var b strings.Builder
	for i := 0; b.Len() < n; i++ {
		fmt.Fprintf(&b, "%s line %d of a file that is long enough to keep\n", seed, i*7919%104729)
	}
	return b.String()[:n]
}

// splitTestTar is a layer's tar as the engine's differs write one, with
// every kind of entry a listing has to carry: directories, files on both
// sides of ListingInlineMax and two with the same bytes, a file too large to
// be held while it compresses, a name too long for a ustar header, PAX
// records the tar keeps, a time with nanoseconds, a symlink, a hard link to
// a file whose body left the listing, and a whiteout.
func splitTestTar(t *testing.T) []byte {
	t.Helper()
	mtime := time.Unix(1700000000, 0).UTC()
	shared := fileBytes("shared", ListingInlineMax+36<<10)
	long := strings.Repeat("deep/", 30) + "big.bin"
	files := map[string]string{
		"dir/small.txt":    "small bytes",
		"dir/shared-a.bin": shared,
		"dir/shared-b.bin": shared,
		"dir/at-max.bin":   fileBytes("at max", ListingInlineMax),
		"dir/under.bin":    fileBytes("under max", ListingInlineMax-1),
		"dir/empty":        "",
		long:               fileBytes("long name", ListingInlineMax+6<<10),
		"xattr.bin":        fileBytes("xattr", ListingInlineMax+16<<10),
		"nanos.bin":        fileBytes("nanos", ListingInlineMax+26<<10),
		"large.bin":        fileBytes("large", splitHeldLarge+1),
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	write := func(hdr *tar.Header, body string) {
		require.NoError(t, tw.WriteHeader(hdr))
		_, err := io.WriteString(tw, body)
		require.NoError(t, err)
	}
	dir := func(name string) {
		write(&tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0o755, ModTime: mtime, Format: tar.FormatPAX}, "")
	}
	file := func(name string, hdr tar.Header) {
		hdr.Name, hdr.Typeflag, hdr.Size = name, tar.TypeReg, int64(len(files[name]))
		if hdr.Mode == 0 {
			hdr.Mode = 0o644
		}
		if hdr.ModTime.IsZero() {
			hdr.ModTime = mtime
		}
		write(&hdr, files[name])
	}
	dir("dir/")
	file("dir/small.txt", tar.Header{Format: tar.FormatPAX})
	file("dir/shared-a.bin", tar.Header{Format: tar.FormatPAX, Uid: 1000, Gid: 1000, Uname: "auser", Gname: "agroup"})
	file("dir/shared-b.bin", tar.Header{Format: tar.FormatPAX, Mode: 0o600})
	file("dir/at-max.bin", tar.Header{})
	file("dir/under.bin", tar.Header{})
	file("dir/empty", tar.Header{Format: tar.FormatPAX})
	file(long, tar.Header{Format: tar.FormatPAX})
	file("xattr.bin", tar.Header{Format: tar.FormatPAX, PAXRecords: map[string]string{"SCHILY.xattr.user.note": "kept"}})
	file("nanos.bin", tar.Header{Format: tar.FormatPAX, ModTime: mtime.Add(123456789)})
	file("large.bin", tar.Header{Format: tar.FormatPAX})
	write(&tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "dir/small.txt", ModTime: mtime, Format: tar.FormatPAX}, "")
	write(&tar.Header{Name: "hard.bin", Typeflag: tar.TypeLink, Linkname: "dir/shared-a.bin", ModTime: mtime, Format: tar.FormatPAX}, "")
	write(&tar.Header{Name: ".wh.gone", Typeflag: tar.TypeChar, ModTime: mtime, Format: tar.FormatPAX}, "")
	require.NoError(t, tw.Close())
	return buf.Bytes()
}

// A layer's tar splits into a listing and a content blob for each distinct
// body of ListingInlineMax bytes or more, and the listing with its contents
// rebuilds the tar byte for byte: the diff ID the layer is recorded under is
// the rebuilt tar's.
func TestListingSplitRebuildsTheTar(t *testing.T) {
	t.Parallel()
	layer := splitTestTar(t)
	for _, comp := range []compression.Type{compression.Uncompressed, compression.Zstd} {
		t.Run(comp.String(), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			cs, err := local.NewStore(t.TempDir())
			require.NoError(t, err)
			listingType, contentType, ok := listingMediaType(comp)
			require.True(t, ok)
			compress, _ := comp.Compress(ctx, compression.New(comp))
			listingCompress, result := listingCompressor(ctx, compress, listingSink{cs: cs, contentType: contentType, ref: "split-test"})

			var listingBlob bytes.Buffer
			w, err := listingCompress(&listingBlob, listingType)
			require.NoError(t, err)
			// A differ may write past the archive's end.
			_, err = w.Write(append(append([]byte(nil), layer...), make([]byte, 4096)...))
			require.NoError(t, err)
			require.NoError(t, w.Close())

			// shared-a and shared-b are one content; at-max, the long name,
			// xattr, nanos and large are one each; under is in the listing.
			listed := result().contents
			require.Len(t, listed, 6)
			for _, c := range listed {
				require.Equal(t, contentType, c.MediaType)
				info, err := cs.Info(ctx, c.Digest)
				require.NoError(t, err)
				require.Equal(t, c.Size, info.Size)
			}

			listing := ocispecs.Descriptor{MediaType: listingType, Digest: digest.FromBytes(listingBlob.Bytes()), Size: int64(listingBlob.Len())}
			require.NoError(t, content.WriteBlob(ctx, cs, "listing", bytes.NewReader(listingBlob.Bytes()), listing))
			named, err := listingContents(ctx, cs, listing)
			require.NoError(t, err)
			require.Equal(t, digests(listed), digests(named), "the listing names the contents the split wrote, in its order")

			rebuilt, err := openListingTar(ctx, cs, listing)
			require.NoError(t, err)
			got, err := io.ReadAll(rebuilt)
			rebuilt.Close()
			require.NoError(t, err)
			require.Equal(t, digest.FromBytes(layer), digest.FromBytes(got), "the rebuilt tar is the layer's tar")
			require.Less(t, listingBlob.Len(), 2*ListingInlineMax, "no body of ListingInlineMax bytes or more is in the listing")
		})
	}
}

// A listing whose content is missing from the store fails to rebuild: a
// layer is never applied without its bytes.
func TestListingRebuildFailsWithoutItsContent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	layer := splitTestTar(t)
	cs, err := local.NewStore(t.TempDir())
	require.NoError(t, err)
	compress, _ := compression.Uncompressed.Compress(ctx, compression.New(compression.Uncompressed))
	listingCompress, result := listingCompressor(ctx, compress, listingSink{cs: cs, contentType: MediaTypeContent, ref: "missing-test"})
	var listingBlob bytes.Buffer
	w, err := listingCompress(&listingBlob, MediaTypeListing)
	require.NoError(t, err)
	_, err = w.Write(layer)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	require.NoError(t, cs.Delete(ctx, result().contents[0].Digest))

	listing := ocispecs.Descriptor{MediaType: MediaTypeListing, Digest: digest.FromBytes(listingBlob.Bytes()), Size: int64(listingBlob.Len())}
	require.NoError(t, content.WriteBlob(ctx, cs, "listing", bytes.NewReader(listingBlob.Bytes()), listing))
	rebuilt, err := openListingTar(ctx, cs, listing)
	require.NoError(t, err)
	_, err = io.ReadAll(rebuilt)
	rebuilt.Close()
	require.Error(t, err)
}

// waitingWriterStore is a content store whose writers open only once
// release is closed.
type waitingWriterStore struct {
	content.Store
	release chan struct{}
}

func (s *waitingWriterStore) Writer(ctx context.Context, opts ...content.WriterOpt) (content.Writer, error) {
	select {
	case <-s.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return s.Store.Writer(ctx, opts...)
}

// A differ writes a layer's tar ahead of its split: while the split waits for
// the content store to write the layer's content blobs, the differ's writes
// of the rest of the tar don't wait, and the listing that ends up written
// rebuilds the tar as it would have.
func TestListingSplitDoesNotHoldTheDiffer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	layer := splitTestTar(t)
	store, err := local.NewStore(t.TempDir())
	require.NoError(t, err)
	cs := &waitingWriterStore{Store: store, release: make(chan struct{})}
	listingType, contentType, ok := listingMediaType(compression.Zstd)
	require.True(t, ok)
	compress, _ := compression.Zstd.Compress(ctx, compression.New(compression.Zstd))
	listingCompress, result := listingCompressor(ctx, compress, listingSink{cs: cs, contentType: contentType, ref: "ahead-test"})
	var listingBlob bytes.Buffer
	w, err := listingCompress(&listingBlob, listingType)
	require.NoError(t, err)

	wrote := make(chan error, 1)
	go func() {
		_, err := w.Write(layer)
		wrote <- err
	}()
	select {
	case err := <-wrote:
		close(cs.release)
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		select {
		case err := <-wrote:
			// It returned as the timer fired.
			close(cs.release)
			require.NoError(t, err)
		default:
			close(cs.release)
			require.NoError(t, <-wrote)
			require.NoError(t, w.Close())
			t.Fatal("the differ's write of the layer's tar waited for the split's content blobs")
		}
	}
	require.NoError(t, w.Close())

	listed := result().contents
	require.Len(t, listed, 6)
	listing := ocispecs.Descriptor{MediaType: listingType, Digest: digest.FromBytes(listingBlob.Bytes()), Size: int64(listingBlob.Len())}
	require.NoError(t, content.WriteBlob(ctx, store, "listing", bytes.NewReader(listingBlob.Bytes()), listing))
	rebuilt, err := openListingTar(ctx, store, listing)
	require.NoError(t, err)
	got, err := io.ReadAll(rebuilt)
	rebuilt.Close()
	require.NoError(t, err)
	require.Equal(t, digest.FromBytes(layer), digest.FromBytes(got), "the rebuilt tar is the layer's tar")
}

// A split buffer holds what its writer writes in at most its size of pieces
// and hands it to its reader in order: a write returns once its bytes are
// held, and one that needs a piece past the size waits for a read to give
// one back, even with less than the size unread. The reader gets io.EOF once
// the writer has closed and everything is read, and a reader's error ends a
// waiting write with that error.
func TestSplitBuffer(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		data := []byte(fileBytes("buffer", 5<<20+12345))
		b := newSplitBuffer(3 << 20)
		n, err := b.Write(data[:3<<20])
		require.NoError(t, err)
		require.Equal(t, 3<<20, n)
		// A byte read leaves its piece held, so the next byte has no room.
		got := make([]byte, 1, len(data))
		_, err = io.ReadFull(b, got)
		require.NoError(t, err)

		held := make(chan struct{})
		wrote := make(chan error, 1)
		go func() {
			_, err := b.Write(data[3<<20 : 3<<20+1])
			close(held)
			if err == nil {
				_, err = b.Write(data[3<<20+1:])
			}
			if err == nil {
				b.Close()
			}
			wrote <- err
		}()
		synctest.Wait()
		select {
		case <-held:
			t.Error("a byte past the buffer's pieces was held before a read gave one back")
		default:
		}
		rest, err := io.ReadAll(b)
		require.NoError(t, err)
		require.NoError(t, <-wrote)
		require.Equal(t, data, append(got, rest...))
		n, err = b.Read(make([]byte, 1))
		require.Equal(t, 0, n)
		require.ErrorIs(t, err, io.EOF)

		failed := errors.New("the split failed")
		b = newSplitBuffer(1 << 20)
		_, err = b.Write(data[:1<<20])
		require.NoError(t, err)
		go func() {
			_, err := b.Write(data[1<<20 : 2<<20])
			wrote <- err
		}()
		synctest.Wait()
		b.CloseWithError(failed)
		require.ErrorIs(t, <-wrote, failed)
		_, err = b.Write(data[:1])
		require.ErrorIs(t, err, failed)
	})
}

func digests(descs []ocispecs.Descriptor) []digest.Digest {
	out := make([]digest.Digest, len(descs))
	for i, d := range descs {
		out[i] = d.Digest
	}
	return out
}

// inlineFilesTar is a layer's tar of files files of size bytes each, which
// the listing keeps whole, each with other bytes.
func inlineFilesTar(t *testing.T, files, size int) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for i := range files {
		body := fileBytes(fmt.Sprintf("inline %d", i), size)
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: fmt.Sprintf("dir/file%02d", i), Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body)), Format: tar.FormatPAX}))
		_, err := io.WriteString(tw, body)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	return buf.Bytes()
}

// gatedWriter is a listing that writes nothing until its gate is closed.
type gatedWriter struct {
	gate chan struct{}
	w    io.Writer
}

func (g *gatedWriter) Write(p []byte) (int, error) {
	<-g.gate
	return g.w.Write(p)
}

// The split reads the bodies of a layer's files into buffers it keeps for the
// next file and the next layer: a layer whose files' bodies are all held at
// once reads them into the buffers the layer before took, and takes no other.
// The bodies are held at once while the listing waits to write the first, for
// the files the listing keeps, and while the content store waits to open the
// writers of the blobs, for the files that go to content blobs, up to the
// five of them the split reads ahead of its four writers. Before, each file's
// body was a new buffer, which made a layer's bytes of garbage whatever the
// layers before it had held.
//
// It doesn't run in parallel with the other tests, because it stops the
// collector, which frees what the split keeps idle, and sets the hook.
func TestSplitReadsBodiesIntoBuffersItKeeps(t *testing.T) {
	ctx := context.Background()
	store, err := local.NewStore(t.TempDir())
	require.NoError(t, err)
	_, contentType, ok := listingMediaType(compression.Uncompressed)
	require.True(t, ok)
	compress, _ := compression.Uncompressed.Compress(ctx, compression.New(compression.Uncompressed))
	defer debug.SetGCPercent(debug.SetGCPercent(-1))

	for _, c := range []struct {
		name        string
		files, size int
		// held makes the store and the listing that hold the bodies, until gate closes.
		held func(gate chan struct{}) (content.Store, io.Writer)
	}{
		{"files the listing keeps", 20, 100 << 10, func(gate chan struct{}) (content.Store, io.Writer) {
			return store, &gatedWriter{gate: gate, w: io.Discard}
		}},
		{"files in content blobs", 5, 300 << 10, func(gate chan struct{}) (content.Store, io.Writer) {
			return &waitingWriterStore{Store: store, release: gate}, io.Discard
		}},
	} {
		layer := inlineFilesTar(t, c.files, c.size)
		// split splits the layer, and returns how many of its bodies were new buffers.
		split := func() int64 {
			gate := make(chan struct{})
			var taken, made atomic.Int64
			defer func(old func(bool)) { splitBodyTaken = old }(splitBodyTaken)
			splitBodyTaken = func(reused bool) {
				if !reused {
					made.Add(1)
				}
				if taken.Add(1) == int64(c.files) {
					close(gate)
				}
			}
			cs, listing := c.held(gate)
			_, err := splitLayerTar(ctx, bytes.NewReader(layer), listing, listingSink{cs: cs, compress: compress, contentType: contentType, ref: "kept"})
			require.NoError(t, err)
			require.EqualValues(t, c.files, taken.Load())
			return made.Load()
		}
		split()
		require.Zero(t, split(), "%s: a layer's bodies are the buffers the layer before it kept", c.name)
	}
}

// A layer's listing is the same whatever buffers its files were read into:
// the layers are split one after another, each into the buffers the one
// before kept, and each rebuilds its tar byte for byte. The bodies of the
// files that the listing keeps and of those that go to content blobs both go
// back to be read into again once written.
func TestListingSplitWithKeptBuffersRebuildsTheTar(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs, err := local.NewStore(t.TempDir())
	require.NoError(t, err)
	listingType, contentType, ok := listingMediaType(compression.Zstd)
	require.True(t, ok)
	compress, _ := compression.Zstd.Compress(ctx, compression.New(compression.Zstd))
	for round, layer := range [][]byte{splitTestTar(t), inlineFilesTar(t, 40, 100<<10), splitTestTar(t), mixedFilesTar(t)} {
		listingCompress, _ := listingCompressor(ctx, compress, listingSink{cs: cs, contentType: contentType, ref: fmt.Sprintf("kept-%d", round)})
		var listingBlob bytes.Buffer
		w, err := listingCompress(&listingBlob, listingType)
		require.NoError(t, err)
		_, err = w.Write(layer)
		require.NoError(t, err)
		require.NoError(t, w.Close())
		listing := ocispecs.Descriptor{MediaType: listingType, Digest: digest.FromBytes(listingBlob.Bytes()), Size: int64(listingBlob.Len())}
		require.NoError(t, content.WriteBlob(ctx, cs, fmt.Sprintf("listing-%d", round), bytes.NewReader(listingBlob.Bytes()), listing))
		rebuilt, err := openListingTar(ctx, cs, listing)
		require.NoError(t, err)
		got, err := io.ReadAll(rebuilt)
		rebuilt.Close()
		require.NoError(t, err)
		require.Equal(t, digest.FromBytes(layer), digest.FromBytes(got), "round %d: the rebuilt tar is the layer's tar", round)
	}
}

// mixedFilesTar is a layer's tar of files of the sizes the split reads into
// a buffer: none, the largest it holds, and on both sides of each power of
// two from 1 KiB to 1 MiB, those from 256 KiB in content blobs, with other
// bytes each.
func mixedFilesTar(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	sizes := []int{0, 1, splitHeldLarge}
	for shift := 10; shift <= 20; shift++ {
		sizes = append(sizes, 1<<shift-1, 1<<shift, 1<<shift+1)
	}
	for i, size := range sizes {
		body := fileBytes(fmt.Sprintf("mixed %d", i), size)
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: fmt.Sprintf("mixed/file%02d", i), Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body)), Format: tar.FormatPAX}))
		_, err := io.WriteString(tw, body)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	return buf.Bytes()
}

// A file's body takes of splitHeld what its buffer holds, a power of two from
// 4 KiB, so that the bytes held are at most splitHeld: up to the largest file
// the split holds, which is the largest buffer, and one byte for a body of
// none, as before the buffers were kept.
func TestSplitBodyWeight(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ n, weight int64 }{
		{0, 1},
		{1, 4 << 10},
		{100, 4 << 10},
		{4<<10 + 1, 8 << 10},
		{ListingInlineMax - 1, ListingInlineMax},
		{5 << 20, splitHeldLarge},
		{splitHeldLarge, splitHeldLarge},
		{splitHeldLarge + 5, splitHeldLarge + 5},
	} {
		require.Equal(t, c.weight, splitBodyWeight(c.n), "a body of %d bytes", c.n)
	}
}
