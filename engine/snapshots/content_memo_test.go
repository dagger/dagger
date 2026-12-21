package snapshots

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/pkg/labels"
	"github.com/containerd/containerd/v2/plugins/content/local"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/dagger/dagger/internal/buildkit/util/compression"
	"github.com/dagger/dagger/util/compressutil"
	digest "github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

// memoStore is a content store and the memo over it that a manager has.
type memoStore struct {
	content.Store
	memo *contentMemo
}

func newMemoStore(t *testing.T) *memoStore {
	t.Helper()
	cs, err := local.NewStore(t.TempDir())
	require.NoError(t, err)
	return &memoStore{Store: cs, memo: newContentMemo(func(ctx context.Context, dgst digest.Digest) (int64, bool, error) {
		info, err := cs.Info(ctx, dgst)
		if cerrdefs.IsNotFound(err) {
			return 0, false, nil
		}
		return info.Size, err == nil, err
	})}
}

// snapshotWith is the files of a snapshot that holds files, by their names in
// the layer's tar.
func snapshotWith(t *testing.T, files map[string]string) *snapshotFiles {
	t.Helper()
	root := t.TempDir()
	for name, body := range files {
		path := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
	}
	f := &snapshotFiles{mount: func(context.Context) (string, func(), error) { return root, func() {}, nil }}
	t.Cleanup(f.close)
	return f
}

// splitLayer writes layer through listingCompressor, as a differ does, to the
// store cs, and returns what the split made of it with the listing it wrote,
// stored in cs. n counts the content blobs it compressed. The listing must
// rebuild layer's tar.
func splitLayer(t *testing.T, cs content.Store, layer []byte, sink listingSink, n *atomic.Int64) (splitResult, ocispecs.Descriptor) {
	t.Helper()
	ctx := context.Background()
	compress, _ := compression.Zstd.Compress(ctx, compression.New(compression.Zstd))
	counting := func(dest io.Writer, mediaType string) (io.WriteCloser, error) {
		if mediaType == MediaTypeContentZstd {
			n.Add(1)
		}
		return compress(dest, mediaType)
	}
	sink.cs, sink.contentType, sink.ref = cs, MediaTypeContentZstd, "memo-test"
	listingCompress, result := listingCompressor(ctx, counting, sink)
	var blob bytes.Buffer
	w, err := listingCompress(&blob, MediaTypeListingZstd)
	require.NoError(t, err)
	_, err = w.Write(layer)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	listing := storeListing(t, cs, blob.Bytes())
	requireRebuilds(t, cs, listing, layer)
	return result(), listing
}

func storeListing(t *testing.T, cs content.Store, blob []byte) ocispecs.Descriptor {
	t.Helper()
	listing := ocispecs.Descriptor{MediaType: MediaTypeListingZstd, Digest: digest.FromBytes(blob), Size: int64(len(blob))}
	require.NoError(t, content.WriteBlob(context.Background(), cs, "listing-"+listing.Digest.Encoded(), bytes.NewReader(blob), listing))
	return listing
}

func requireRebuilds(t *testing.T, cs content.Store, listing ocispecs.Descriptor, layer []byte) {
	t.Helper()
	rebuilt, err := openListingTar(context.Background(), cs, listing)
	require.NoError(t, err)
	got, err := io.ReadAll(rebuilt)
	rebuilt.Close()
	require.NoError(t, err)
	require.Equal(t, digest.FromBytes(layer), digest.FromBytes(got), "the rebuilt tar is the layer's tar")
}

// oneFileTar is a layer's tar of the one file name, holding body.
func oneFileTar(t *testing.T, name, body string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body)), Format: tar.FormatPAX}))
	_, err := io.WriteString(tw, body)
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	return buf.Bytes()
}

// A layer with one body in two files is split without compressing it twice,
// whether the two files' workers go one after the other or together, and the
// listing it writes is the layer's.
func TestSplitCompressesAFileOnceThatALayerHoldsTwice(t *testing.T) {
	t.Parallel()
	layer := splitTestTar(t)
	shared := fileBytes("shared", ListingInlineMax+36<<10)

	var without atomic.Int64
	plain := newMemoStore(t)
	splitLayer(t, plain, layer, listingSink{}, &without)
	// Seven files of 256 KiB or more: six held in memory, one streamed.
	require.EqualValues(t, 7, without.Load(), "each file is compressed without a memo")

	var with atomic.Int64
	s := newMemoStore(t)
	res, _ := splitLayer(t, s, layer, listingSink{memo: s.memo}, &with)
	require.EqualValues(t, 6, with.Load(), "the body of two files was compressed once")
	require.Equal(t, 1, res.memoized.Contents)
	require.EqualValues(t, len(shared), res.memoized.RawBytes)
	require.Positive(t, res.memoized.BlobBytes)
	require.Zero(t, res.recompressed.Contents)
	require.Len(t, res.contents, 6)
	require.Len(t, res.compressed, 6, "each of the blobs was made by a compression")
}

// A later split takes every blob the memo holds, held in memory or streamed,
// and writes the listing the compressions wrote.
func TestSplitTakesTheBlobsAnEarlierSplitMade(t *testing.T) {
	t.Parallel()
	layer := splitTestTar(t)
	s := newMemoStore(t)
	files := snapshotWith(t, map[string]string{"large.bin": fileBytes("large", splitHeldLarge+1)})
	var first, second atomic.Int64
	one, listing1 := splitLayer(t, s, layer, listingSink{memo: s.memo, files: files}, &first)
	require.EqualValues(t, 6, first.Load())
	require.Equal(t, 1, one.memoized.Contents)
	require.Zero(t, one.memoized.Unopened)
	require.Zero(t, one.memoized.Mismatch, "the file of the snapshot is the tar's")

	two, listing2 := splitLayer(t, s, layer, listingSink{memo: s.memo, files: files}, &second)
	require.Zero(t, second.Load(), "no file was compressed")
	require.Equal(t, 7, two.memoized.Contents, "each of the files that has a blob")
	require.Zero(t, two.memoized.Unopened)
	require.Zero(t, two.memoized.Mismatch)
	require.Zero(t, two.recompressed.Contents)
	require.Empty(t, two.compressed)
	require.Equal(t, digests(one.contents), digests(two.contents))
	require.Equal(t, listing1.Digest, listing2.Digest, "the listing is the one the compressions wrote")
	for _, c := range two.contents {
		require.Contains(t, c.Annotations, labels.LabelUncompressed)
	}
}

// A streamed file is hashed from its file in the layer's snapshot, so that its
// blob is found before it is compressed. When the file cannot be read from
// the snapshot, or is not the file in the tar, the split compresses it from
// the tar as it does without a memo, and remembers the blob under the digest
// of the bytes it compressed: the memo never holds a blob under another file's
// digest.
func TestSplitStreamsAFileItCannotHashFromItsSnapshot(t *testing.T) {
	t.Parallel()
	body := fileBytes("streamed", splitHeldLarge+1)
	other := string(bytes.Repeat([]byte{'x'}, len(body)))
	layer := oneFileTar(t, "dir/streamed.bin", body)
	for _, c := range []struct {
		name               string
		files              map[string]string
		unopened, mismatch int
	}{
		{"no such file", map[string]string{}, 1, 0},
		{"a file of another size", map[string]string{"dir/streamed.bin": body[:10]}, 1, 0},
		{"a file of other bytes", map[string]string{"dir/streamed.bin": other}, 0, 1},
		{"the file", map[string]string{"dir/streamed.bin": body}, 0, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s := newMemoStore(t)
			var n atomic.Int64
			res, _ := splitLayer(t, s, layer, listingSink{memo: s.memo, files: snapshotWith(t, c.files)}, &n)
			require.EqualValues(t, 1, n.Load(), "the file was compressed from the layer's tar")
			require.Equal(t, c.unopened, res.memoized.Unopened)
			require.Equal(t, c.mismatch, res.memoized.Mismatch)
			require.Zero(t, res.memoized.Contents)
			require.Len(t, res.contents, 1)

			ctx := context.Background()
			bodySum := contentSum(sha256.Sum256([]byte(body)))
			desc, hit, lead := s.memo.acquire(ctx, bodySum, MediaTypeContentZstd)
			require.True(t, hit, "the blob is remembered under the digest of the tar's bytes")
			require.Nil(t, lead)
			require.Equal(t, res.contents[0].Digest, desc.Digest)
			require.Equal(t, digest.FromBytes([]byte(body)).String(), desc.Annotations[labels.LabelUncompressed])
			if c.mismatch > 0 {
				_, hit, lead := s.memo.acquire(ctx, contentSum(sha256.Sum256([]byte(other))), MediaTypeContentZstd)
				require.False(t, hit, "and not under the digest of the snapshot's file")
				require.NotNil(t, lead)
				lead.finish(nil)
			}
		})
	}
}

// withoutContentSums is listing rewritten without the records that name the
// digest of a content blob's file, as a listing written before they were is.
func withoutContentSums(t *testing.T, cs content.Store, listing ocispecs.Descriptor) ocispecs.Descriptor {
	t.Helper()
	ctx := context.Background()
	ra, err := cs.ReaderAt(ctx, listing)
	require.NoError(t, err)
	defer ra.Close()
	rc, err := compressutil.DecompressStream(content.NewReader(ra))
	require.NoError(t, err)
	defer rc.Close()
	compress, _ := compression.Zstd.Compress(ctx, compression.New(compression.Zstd))
	var out bytes.Buffer
	zw, err := compress(&out, MediaTypeListingZstd)
	require.NoError(t, err)
	tr, tw := tar.NewReader(rc), tar.NewWriter(zw)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		delete(hdr.PAXRecords, paxContentUncompressed)
		require.NoError(t, tw.WriteHeader(hdr))
		_, err = io.Copy(tw, tr)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, zw.Close())
	return storeListing(t, cs, out.Bytes())
}

// A listing without the record of a content blob's file digest imports as
// before: it rebuilds the layer's tar, and names the blobs, without the digest
// the memo remembers them by. An engine that has only such listings has no
// entries, and compresses.
func TestListingWithoutContentSumsGivesTheMemoNoEntries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	layer := splitTestTar(t)
	s := newMemoStore(t)
	var n atomic.Int64
	res, listing := splitLayer(t, s, layer, listingSink{memo: s.memo}, &n)

	old := withoutContentSums(t, s, listing)
	require.NotEqual(t, listing.Digest, old.Digest)
	requireRebuilds(t, s, old, layer)
	named, err := listingContents(ctx, s, old)
	require.NoError(t, err)
	require.Equal(t, digests(res.contents), digests(named), "it names the same blobs")
	for _, c := range named {
		require.NotContains(t, c.Annotations, labels.LabelUncompressed)
	}

	fresh := newContentMemo(s.memo.pin)
	fresh.noteAll(named)
	require.Empty(t, fresh.cur, "a blob that is named without its file's digest is not remembered")
	current, err := listingContents(ctx, s, listing)
	require.NoError(t, err)
	fresh.noteAll(current)
	require.Len(t, fresh.cur, 6)

	var again atomic.Int64
	empty := newContentMemo(s.memo.pin)
	got, _ := splitLayer(t, s, layer, listingSink{memo: empty}, &again)
	require.EqualValues(t, 6, again.Load(), "it compresses")
	require.Equal(t, 6, got.recompressed.Contents, "and the store held the blobs")
	require.Equal(t, 1, got.memoized.Contents, "the second of the two files with one body takes the blob the first made")
}

// A digest names a sum only if it is a SHA-256 digest: a descriptor with no
// annotation, a digest of another algorithm and one that is cut short name
// none, and none of them panics.
func TestSumOfNamesOnlySHA256Digests(t *testing.T) {
	t.Parallel()
	good := digest.FromString("a file")
	sum, ok := sumOf(good)
	require.True(t, ok)
	require.Equal(t, good, sum.digest())
	for name, d := range map[string]digest.Digest{
		"empty":         "",
		"no separator":  "sha256",
		"short":         digest.Digest("sha256:" + good.Encoded()[:60]),
		"not hex":       digest.Digest("sha256:" + strings.Repeat("z", 64)),
		"other digest":  digest.SHA512.FromString("a file"),
		"other no sum":  "md5:abc",
		"uppercase hex": digest.Digest("sha256:" + strings.ToUpper(good.Encoded())),
	} {
		_, ok := sumOf(d)
		require.False(t, ok, name)
	}
}

// The memo answers a file whose blob the store holds, and only that one: an
// entry whose blob was collected is forgotten and the file compresses, a store
// that fails to answer is no memo, and what is not zstd is never looked up.
func TestContentMemoAcquire(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newMemoStore(t)
	raw := []byte("the bytes of a file")
	rawSum := contentSum(sha256.Sum256(raw))
	blob := []byte("the blob they compress to")
	desc := ocispecs.Descriptor{
		MediaType:   MediaTypeContentZstd,
		Digest:      digest.FromBytes(blob),
		Size:        int64(len(blob)),
		Annotations: map[string]string{labels.LabelUncompressed: digest.FromBytes(raw).String()},
	}
	require.NoError(t, content.WriteBlob(ctx, s, "blob", bytes.NewReader(blob), desc))
	s.memo.note(desc)

	got, hit, lead := s.memo.acquire(ctx, rawSum, MediaTypeContentZstd)
	require.True(t, hit)
	require.Nil(t, lead)
	require.Equal(t, desc, got)

	_, hit, lead = s.memo.acquire(ctx, rawSum, MediaTypeContent)
	require.False(t, hit, "a blob that is not zstd is not looked up")
	require.Nil(t, lead)
	var none *contentMemo
	_, hit, lead = none.acquire(ctx, rawSum, MediaTypeContentZstd)
	require.False(t, hit, "no memo")
	require.Nil(t, lead)
	none.noteAll([]ocispecs.Descriptor{desc})

	failing := newContentMemo(func(context.Context, digest.Digest) (int64, bool, error) {
		return 0, false, context.DeadlineExceeded
	})
	failing.note(desc)
	_, hit, lead = failing.acquire(ctx, rawSum, MediaTypeContentZstd)
	require.False(t, hit)
	require.Nil(t, lead, "an error is a miss that no other file waits for")

	gone := newContentMemo(func(context.Context, digest.Digest) (int64, bool, error) { return 0, false, nil })
	gone.note(desc)
	_, hit, lead = gone.acquire(ctx, rawSum, MediaTypeContentZstd)
	require.False(t, hit, "the store no longer has the blob")
	require.NotNil(t, lead)
	require.Empty(t, gone.cur, "the entry is forgotten")
	lead.finish(nil)
	require.Empty(t, gone.flights)
}

// A file whose body another file is compressing waits for it and takes its
// blob, and one whose compression failed is the next to compress.
func TestContentMemoAFileWaitsForTheCompressionOfItsBody(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		s := newMemoStore(t)
		raw := []byte("the bytes of a file")
		rawSum := contentSum(sha256.Sum256(raw))
		blob := []byte("the blob they compress to")
		desc := ocispecs.Descriptor{
			MediaType:   MediaTypeContentZstd,
			Digest:      digest.FromBytes(blob),
			Size:        int64(len(blob)),
			Annotations: map[string]string{labels.LabelUncompressed: digest.FromBytes(raw).String()},
		}
		require.NoError(t, content.WriteBlob(ctx, s, "blob", bytes.NewReader(blob), desc))

		_, hit, lead := s.memo.acquire(ctx, rawSum, MediaTypeContentZstd)
		require.False(t, hit)
		require.NotNil(t, lead)

		type answer struct {
			hit  bool
			lead *memoLead
		}
		waiter := func(ctx context.Context) chan answer {
			out := make(chan answer, 1)
			go func() {
				_, hit, lead := s.memo.acquire(ctx, rawSum, MediaTypeContentZstd)
				out <- answer{hit, lead}
			}()
			return out
		}
		first := waiter(ctx)
		synctest.Wait()
		require.Empty(t, first, "the file waits for the compression")

		// A file that stops waiting compresses without a lead.
		cancelCtx, cancel := context.WithCancel(ctx)
		stopped := waiter(cancelCtx)
		synctest.Wait()
		cancel()
		synctest.Wait()
		require.Equal(t, answer{}, <-stopped)

		lead.finish(&desc)
		synctest.Wait()
		require.Equal(t, answer{hit: true}, <-first, "it takes the blob")

		// A compression that fails leaves the next file to compress.
		otherSum := contentSum(sha256.Sum256([]byte("another file")))
		_, _, failed := s.memo.acquire(ctx, otherSum, MediaTypeContentZstd)
		require.NotNil(t, failed)
		next := make(chan answer, 1)
		go func() {
			_, hit, lead := s.memo.acquire(ctx, otherSum, MediaTypeContentZstd)
			next <- answer{hit, lead}
		}()
		synctest.Wait()
		require.Empty(t, next)
		failed.finish(nil)
		synctest.Wait()
		got := <-next
		require.False(t, got.hit)
		require.NotNil(t, got.lead, "the next file compresses")
		got.lead.finish(nil)
	})
}

// A blob is remembered under the digest it carries of its file, and not
// under the key its compression was held for: a file that changed since its
// digest was taken does not leave a blob in the memo under the digest it was
// not compressed from.
func TestContentMemoRemembersABlobUnderTheDigestItCarries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newMemoStore(t)
	raw, changed := []byte("the bytes of a file"), []byte("the bytes of the same file, changed")
	blob := []byte("the blob they compress to")
	desc := ocispecs.Descriptor{
		MediaType:   MediaTypeContentZstd,
		Digest:      digest.FromBytes(blob),
		Size:        int64(len(blob)),
		Annotations: map[string]string{labels.LabelUncompressed: digest.FromBytes(changed).String()},
	}
	require.NoError(t, content.WriteBlob(ctx, s, "blob", bytes.NewReader(blob), desc))
	_, _, lead := s.memo.acquire(ctx, contentSum(sha256.Sum256(raw)), MediaTypeContentZstd)
	require.NotNil(t, lead)
	lead.finish(&desc)

	_, hit, other := s.memo.acquire(ctx, contentSum(sha256.Sum256(raw)), MediaTypeContentZstd)
	require.False(t, hit, "the blob is not the digest's the lead was held for")
	other.finish(nil)
	_, hit, _ = s.memo.acquire(ctx, contentSum(sha256.Sum256(changed)), MediaTypeContentZstd)
	require.True(t, hit)
}

// The memo holds at most two generations of entries and forgets the oldest
// first, and a blob used since is kept. It also reports what it takes at its
// cap, when it holds the most.
func TestContentMemoHoldsNoMoreThanTwoGenerations(t *testing.T) {
	key := func(i int) contentSum { return contentSum(sha256.Sum256([]byte(strconv.Itoa(i)))) }
	blob := func(i int) contentSum { return contentSum(sha256.Sum256([]byte("blob" + strconv.Itoa(i)))) }

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	m := newContentMemo(nil)
	for i := 0; i < 2*memoGeneration-1; i++ {
		m.mu.Lock()
		m.putLocked(key(i), blob(i))
		m.mu.Unlock()
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	require.Equal(t, 2*memoGeneration-1, len(m.cur)+len(m.old), "the memo at its cap")
	t.Logf("the memo at its cap holds %d entries in %d bytes of heap (%.1f bytes an entry)",
		len(m.cur)+len(m.old), after.HeapAlloc-before.HeapAlloc, float64(after.HeapAlloc-before.HeapAlloc)/float64(len(m.cur)+len(m.old)))
	runtime.KeepAlive(m)

	// An entry used since the last rotation outlives the ones it was put with.
	m = newContentMemo(nil)
	for i := 0; i < memoGeneration; i++ {
		m.mu.Lock()
		m.putLocked(key(i), blob(i))
		m.mu.Unlock()
	}
	require.Empty(t, m.cur)
	require.Len(t, m.old, memoGeneration)
	m.mu.Lock()
	got, ok := m.getLocked(key(0))
	m.mu.Unlock()
	require.True(t, ok)
	require.Equal(t, blob(0), got)
	for i := memoGeneration; i < 2*memoGeneration-1; i++ {
		m.mu.Lock()
		m.putLocked(key(i), blob(i))
		m.mu.Unlock()
	}
	m.mu.Lock()
	_, ok0 := m.getLocked(key(0))
	_, ok1 := m.getLocked(key(1))
	m.mu.Unlock()
	require.True(t, ok0, "the entry that was used")
	require.False(t, ok1, "the entry that was not")
	require.LessOrEqual(t, len(m.cur)+len(m.old), 2*memoGeneration)
}
