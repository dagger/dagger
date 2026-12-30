package snapshots

import (
	"archive/tar"
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"io"
	"log/slog"
	"math/bits"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/pkg/labels"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/dagger/dagger/internal/buildkit/util/compression"
	"github.com/dagger/dagger/util/compressutil"
	digest "github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/pkg/errors"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"
)

// A layer the remote cache carries is a listing and its contents, where an
// image carries a tar. The listing is the layer's tar with the body of every
// regular file of at least ListingInlineMax bytes left out: such an entry
// keeps its header, with its size set to zero and PAX records naming the
// content blob that holds its bytes. Smaller files keep their bodies in the
// listing. A content blob is one file's bytes, compressed as a layer is, so
// the same file makes the same blob on every engine and the store keeps it
// once, however many layers hold it. A chain carries each of a layer's
// content blobs before the layer's listing, the first time the chain needs
// it, so every prefix of the chain carries what its layers need.
//
// Importing a listing rebuilds the layer's tar from it and its contents and
// applies that, so a layer comes back exactly as its tar would have.
const (
	MediaTypeListing     = protocol.MediaTypeListing
	MediaTypeListingZstd = protocol.MediaTypeListingZstd
	MediaTypeContent     = protocol.MediaTypeContent
	MediaTypeContentZstd = protocol.MediaTypeContentZstd

	// ListingInlineMax is the smallest file whose bytes go in a content blob
	// of their own. A content blob costs an engine a content commit and a
	// lease entry under its metadata store's one writer, an entry in every
	// chain that carries it, and that entry in every message and stored part
	// that names the chain, while what storing a file's bytes once saves sits
	// in few large files. Measured on real layers, files of 64 KiB to 256 KiB
	// were four fifths of chains' content blobs and a tenth of that saving.
	ListingInlineMax = 256 << 10

	// The PAX records of an entry whose body is a content blob: the blob's
	// digest and size, and the file's size. Its tar entry's format and the
	// standard PAX records it had, which the listing's own PAX header may add
	// to, are recorded too: the rebuilt entry is the tar's, byte for byte.
	paxContentDigest = "DAGGER.content.digest"
	paxContentSize   = "DAGGER.content.size"
	paxContentRaw    = "DAGGER.content.raw"
	paxContentFormat = "DAGGER.content.format"
	paxContentKeys   = "DAGGER.content.keys"
	paxContentPrefix = "DAGGER.content."
	// paxContentUncompressed is the digest of the file's bytes, which the
	// blob compresses: an engine that holds the blob from this listing knows
	// the blob for a file with that digest, and compresses no such file
	// again (contentMemo).
	paxContentUncompressed = "DAGGER.content.uncompressed"
)

// paxBasicKeys are the PAX records archive/tar writes from a header's own
// fields when they need one, as its writer names them.
var paxBasicKeys = map[string]bool{
	"path": true, "linkpath": true, "size": true, "uid": true, "gid": true,
	"uname": true, "gname": true, "mtime": true, "atime": true, "ctime": true,
}

// IsListing reports whether desc is a listing.
func IsListing(desc ocispecs.Descriptor) bool {
	return protocol.IsListing(desc)
}

// IsContent reports whether desc is a content blob.
func IsContent(desc ocispecs.Descriptor) bool {
	return protocol.IsContent(desc)
}

// listingMediaType returns the media types of a listing and its content
// blobs compressed as t, and false for a compression a listing doesn't come
// in: only zstd, whose writer makes the same blob of the same bytes on every
// engine, or none.
func listingMediaType(t compression.Type) (listing, content string, ok bool) {
	switch t {
	case compression.Uncompressed:
		return MediaTypeListing, MediaTypeContent, true
	case compression.Zstd:
		return MediaTypeListingZstd, MediaTypeContentZstd, true
	}
	return "", "", false
}

// listingCompressor turns compress into the compressor of a layer's
// listing. What a differ writes through it is the layer's tar; what reaches
// the differ's blob is the listing, compressed by compress, and the body of
// each file of at least ListingInlineMax bytes goes into a content blob of
// its own in sink's store, compressed by compress as well, unless the sink's
// memo holds the blob already. The differ labels the listing with the digest
// of the tar it wrote, which is the layer's diff ID whether it travels as a
// tar or as a listing. result returns what the split of the last listing
// written made of the layer, after its writer has closed.
func listingCompressor(ctx context.Context, compress compression.Compressor, sink listingSink) (_ compression.Compressor, result func() splitResult) {
	var res splitResult
	return func(dest io.Writer, mediaType string) (io.WriteCloser, error) {
		listing, err := compress(dest, mediaType)
		if err != nil {
			return nil, err
		}
		buf := newSplitBuffer(splitBuffered)
		w := &listingWriter{buf: buf, done: make(chan struct{})}
		go func() {
			defer close(w.done)
			split, err := splitLayerTar(ctx, buf, listing, sink.with(compress))
			if err == nil {
				// The tar reader stops at the archive's end; what the
				// differ writes after it is read, so its writes end.
				_, err = io.Copy(io.Discard, buf)
			}
			if cerr := listing.Close(); err == nil {
				err = cerr
			}
			buf.CloseWithError(err)
			res, w.err = split, err
		}()
		return w, nil
	}, func() splitResult { return res }
}

// listingSink is where a layer's split puts the content blobs of its files,
// and what it knows of them before it compresses a file.
type listingSink struct {
	cs          content.Store
	compress    compression.Compressor
	contentType string
	// ref names the blobs' writers.
	ref string
	// memo, when set, holds the blobs the engine has already (contentMemo).
	memo *contentMemo
	// files, when set, opens the files of the layer's snapshot, to hash a
	// file that the split streams before it compresses.
	files *snapshotFiles
}

func (k listingSink) with(compress compression.Compressor) listingSink {
	k.compress = compress
	return k
}

// splitResult is what a layer's split made of the layer.
type splitResult struct {
	// contents are the content blobs the listing names, in the order it
	// first names them, each once.
	contents []ocispecs.Descriptor
	// compressed holds those of contents that some file of the layer was
	// compressed to.
	compressed map[digest.Digest]bool
	// recompressed is what the split compressed of the content blobs the
	// store already held.
	recompressed contentsRecompressed
	// memoized is what the split found in the memo instead of compressing.
	memoized contentsMemoized
	// hash is the layer's hash (layerHasher), or none where a file's digest
	// isn't known.
	hash digest.Digest
}

// contentsRecompressed counts the content blobs a layer's split compressed
// whose blob the store already held when the split committed it, so that the
// commit kept the stored blob and the compression's work was not needed: how
// many, their blobs' size and the size of the files they hold.
type contentsRecompressed struct {
	Contents  int
	BlobBytes int64
	RawBytes  int64
}

// contentsMemoized counts the files whose content blob the split took from
// the memo, and did not compress: how many, their blobs' size and the size of
// the files. A streamed file's digest is taken before it is compressed, from
// its file in the snapshot: Unopened counts the streamed files that could not
// be. Checked counts the streamed files that were compressed after they were
// hashed from the snapshot, and Mismatch those of them whose digest, taken as
// they were compressed, was not the one taken from the snapshot.
type contentsMemoized struct {
	Contents  int
	BlobBytes int64
	RawBytes  int64
	Unopened  int
	Checked   int
	Mismatch  int
}

// listingWriter is a listing compressor's writer: the layer's tar goes
// through it to the split, and Close waits for the split to end.
type listingWriter struct {
	buf  *splitBuffer
	done chan struct{}
	err  error
}

func (w *listingWriter) Write(p []byte) (int, error) { return w.buf.Write(p) }

func (w *listingWriter) Close() error {
	w.buf.Close()
	<-w.done
	return w.err
}

// splitBuffered is how much memory a layer's tar may take between its
// differ and its split. The differ walks the layer and reads its files one at
// a time, and the split stops reading the tar while it writes a file too
// large to hold or waits for room to hold one: tied by a pipe, each waits for
// the other. 16 MiB lets the differ read on through most of such a wait, and
// is half what the split already holds of a layer's files (splitHeld).
const splitBuffered = 16 << 20

// splitBuffer carries a layer's tar from its differ to its split, as a pipe
// does, in at most its size of pieces from layerDigestPieceBuffers: a Write
// returns once its bytes are held, and waits only for room. A piece is taken
// as a write needs it and given back once it is read, so a small layer's tar
// takes one piece, and what a layer holds, read or not, never passes its
// size.
// Close ends the writes: reads take what is held, then io.EOF.
// CloseWithError ends the reads: a write waiting or made after it returns
// its error.
type splitBuffer struct {
	mu   sync.Mutex
	cond *sync.Cond
	// maxPieces is how many pieces it may hold at once.
	maxPieces int
	// pieces are what is held, oldest first: off bytes of the first are
	// read, and held counts the rest of them all.
	pieces [][]byte
	off    int
	held   int
	closed bool
	err    error
}

// newSplitBuffer returns a split buffer of size bytes, a whole number of
// layerDigestPiece.
func newSplitBuffer(size int) *splitBuffer {
	b := &splitBuffer{maxPieces: max(size/layerDigestPiece, 1)}
	b.cond = sync.NewCond(&b.mu)
	return b
}

// room reports whether a write can go on: its last piece isn't full, or it
// can take another.
func (b *splitBuffer) room() bool {
	last := len(b.pieces) - 1
	return (last >= 0 && len(b.pieces[last]) < cap(b.pieces[last])) || len(b.pieces) < b.maxPieces
}

func (b *splitBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for len(p) > 0 {
		for !b.room() && b.err == nil {
			b.cond.Wait()
		}
		if b.err != nil {
			return n, b.err
		}
		last := len(b.pieces) - 1
		if last < 0 || len(b.pieces[last]) == cap(b.pieces[last]) {
			b.pieces = append(b.pieces, (*layerDigestPieceBuffers.Get().(*[]byte))[:0])
			last++
		}
		piece := b.pieces[last]
		take := min(len(p), cap(piece)-len(piece))
		b.pieces[last] = append(piece, p[:take]...)
		p = p[take:]
		n += take
		b.held += take
		b.cond.Broadcast()
	}
	return n, nil
}

func (b *splitBuffer) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for b.held == 0 && !b.closed && b.err == nil {
		b.cond.Wait()
	}
	if b.err != nil {
		return 0, b.err
	}
	if b.held == 0 {
		return 0, io.EOF
	}
	n := 0
	for n < len(p) && b.held > 0 {
		piece := b.pieces[0]
		c := copy(p[n:], piece[b.off:])
		n += c
		b.off += c
		b.held -= c
		if b.off == len(piece) && (len(b.pieces) > 1 || len(piece) == cap(piece)) {
			b.release()
		}
	}
	b.cond.Broadcast()
	return n, nil
}

// release gives the first piece back, once all of it is read.
func (b *splitBuffer) release() {
	piece := b.pieces[0][:0]
	layerDigestPieceBuffers.Put(&piece)
	b.pieces[0] = nil
	b.pieces = b.pieces[1:]
	b.off = 0
}

// Close ends the writes.
func (b *splitBuffer) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	b.cond.Broadcast()
}

// CloseWithError ends the reads with err, io.ErrClosedPipe if nil, and gives
// back what is held.
func (b *splitBuffer) CloseWithError(err error) {
	if err == nil {
		err = io.ErrClosedPipe
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err == nil {
		b.err = err
	}
	for len(b.pieces) > 0 {
		b.release()
	}
	b.held = 0
	b.cond.Broadcast()
}

const (
	// splitWorkers is how many of a layer's content blobs it writes at once,
	// each with a content store writer open, its buffer and its digester:
	// one after another, a layer of many files of at most one frame, 8 MiB,
	// would take several times its tar's time. How many frames compress at
	// once is the engine's budget of them (compression's zstdFrames), across
	// all its layers; this bounds only the blobs a layer has open.
	splitWorkers = 4
	// splitHeld bounds the bytes of a layer's files read ahead of its
	// listing, while their content blobs are written or earlier ones finish.
	// Each file is held in a buffer of splitBodies, and its buffer's size
	// counts. A file larger than one frame isn't held: it compresses as it is
	// read.
	splitHeld      = 32 << 20
	splitHeldLarge = splitHeld / splitWorkers
)

// splitBodies keeps the buffers the split reads files' bodies into, between
// files and between layers, no more than splitHeld bytes of them idle: the
// split reads the body of every file of up to splitHeldLarge bytes of a layer
// ahead of the listing, and each body's buffer is kept for the next, not made
// new. The body of an entry that isn't a regular file may have more bytes than
// that, since only a regular file that large streams: it is a plain
// allocation, as one of no bytes is.
var splitBodies = compressutil.NewBuffers(splitBodyMinShift, bits.Len(splitHeldLarge-1), splitHeld)

// splitBodyMinShift is the size of the smallest body buffer, 4 KiB, as a
// power of two.
const splitBodyMinShift = 12

// splitBodyTaken is told by a test of each buffer the split takes for a
// file's body, and whether it was kept from an earlier file.
var splitBodyTaken = func(reused bool) {}

// getSplitBody returns a buffer for a body of n bytes.
func getSplitBody(n int64) []byte {
	body, reused := splitBodies.Get(int(n))
	splitBodyTaken(reused)
	return body
}

// writeSplitBody writes a body to w, and gives its buffer back once it is
// written: a writer doesn't keep what it's given.
func writeSplitBody(w io.Writer, body []byte) error {
	if _, err := w.Write(body); err != nil {
		return err
	}
	splitBodies.Put(body)
	return nil
}

// splitBodyWeight is what a body of n bytes takes of splitHeld: what its buffer
// holds, so that the bytes held are no more than splitHeld, and at least one.
func splitBodyWeight(n int64) int64 {
	return max(int64(splitBodies.Size(int(n))), 1)
}

// splitEntry is one entry of a layer's tar on its way into the listing: its
// body when the listing keeps it, or its content blob, done once known.
type splitEntry struct {
	hdr  *tar.Header
	body []byte
	held int64
	// sum is the SHA-256 of body, for the layer's hash.
	sum contentSum
	// For a content blob: closed once desc or err is set. existed says
	// whether the store already held the blob when the split compressed and
	// committed it (writeCompressedBlob), and memoized that the split did not
	// compress the file, because the memo held its blob.
	done     chan struct{}
	desc     ocispecs.Descriptor
	existed  bool
	memoized bool
	err      error
}

// splitter writes the content blobs of one layer's files.
type splitter struct {
	listingSink
	// unopened, checked and mismatch count what contentsMemoized does.
	unopened, checked, mismatch atomic.Int64
}

// memoOn reports whether the split looks for a file's blob before it
// compresses the file: for zstd, whose blob a file's bytes make the same on
// every engine.
func (s *splitter) memoOn() bool {
	return s.memo != nil && s.contentType == MediaTypeContentZstd
}

// compressInto compresses what body writes into e's content blob. known, when
// set, is the digest of the bytes body writes, so that they are not hashed
// again.
func (s *splitter) compressInto(ctx context.Context, e *splitEntry, body func(io.Writer) error, known digest.Digest) {
	e.desc, e.existed, e.err = writeCompressedBlob(ctx, s.cs, s.ref+"-content-"+rand.Text(), s.contentType, s.compress, body, known)
	if e.err != nil {
		e.err = errors.Wrapf(e.err, "content of %s", e.hdr.Name)
	}
}

// remember ends the compression of e's file that lead was held for, or that
// went with no lead: e's blob, if it was made, is what the file's bytes
// compress to.
func (s *splitter) remember(lead *memoLead, e *splitEntry) {
	var desc *ocispecs.Descriptor
	if e.err == nil {
		desc = &e.desc
	}
	switch {
	case lead != nil:
		lead.finish(desc)
	case desc != nil:
		s.memo.note(*desc)
	}
}

// writeHeld sets the content blob of a file whose body the split holds, and
// gives the body back. It runs on one of the layer's workers, which hash the
// body and look for its blob before they compress it.
func (s *splitter) writeHeld(ctx context.Context, e *splitEntry, body []byte) {
	defer close(e.done)
	write := func(w io.Writer) error { return writeSplitBody(w, body) }
	if !s.memoOn() {
		s.compressInto(ctx, e, write, "")
		return
	}
	sum := contentSum(sha256.Sum256(body))
	desc, hit, lead := s.memo.acquire(ctx, sum, s.contentType)
	if hit {
		splitBodies.Put(body)
		e.desc, e.memoized = desc, true
		return
	}
	s.compressInto(ctx, e, write, sum.digest())
	s.remember(lead, e)
}

// writeStreamed sets the content blob of a file too large to hold, which the
// tar reader tr holds the bytes of. Its digest is taken from its file in the
// layer's snapshot, so that its blob is found before the file is compressed
// from the tar. A blob the memo holds is found without reading the tar's
// bytes of the file, which its reader skips. A file that can't be hashed that
// way is compressed from the tar, as it is without a memo.
func (s *splitter) writeStreamed(ctx context.Context, e *splitEntry, tr *tar.Reader) {
	defer close(e.done)
	stream := func(w io.Writer) error {
		_, err := io.CopyN(w, tr, e.hdr.Size)
		return err
	}
	if !s.memoOn() {
		s.compressInto(ctx, e, stream, "")
		return
	}
	if s.files == nil {
		s.compressInto(ctx, e, stream, "")
		s.remember(nil, e)
		return
	}
	sum, err := s.hashSnapshotFile(ctx, e.hdr)
	if err != nil {
		s.unopened.Add(1)
		slog.Debug("content memo: streamed file not hashed from its snapshot", "file", e.hdr.Name, "error", err)
		s.compressInto(ctx, e, stream, "")
		s.remember(nil, e)
		return
	}
	desc, hit, lead := s.memo.acquire(ctx, sum, s.contentType)
	if hit {
		e.desc, e.memoized = desc, true
		return
	}
	// The digest of the tar's bytes is taken as they are compressed, as
	// without a memo: it is the one the blob is remembered under.
	s.compressInto(ctx, e, stream, "")
	if e.err == nil {
		s.checked.Add(1)
		if got, ok := uncompressedOf(e.desc); !ok || got != sum {
			s.mismatch.Add(1)
		}
	}
	s.remember(lead, e)
}

func (s *splitter) hashSnapshotFile(ctx context.Context, hdr *tar.Header) (contentSum, error) {
	f, err := s.files.open(ctx, hdr.Name)
	if err != nil {
		return contentSum{}, err
	}
	defer f.Close()
	return hashFile(f, hdr.Size)
}

// splitLayerTar reads a layer's tar from r and writes its listing to listing
// and the content blobs of its larger files into sink's store, compressed as
// its contentType, up to splitWorkers at once, those the sink's memo doesn't
// hold already. The listing is written in the tar's order, each content's
// entry once its blob is known. It returns the content blobs in the order the
// listing first names them, each once, and what the split made of them.
func splitLayerTar(ctx context.Context, r io.Reader, listing io.Writer, sink listingSink) (splitResult, error) {
	s := &splitter{listingSink: sink}
	eg, ctx := errgroup.WithContext(ctx)
	held := semaphore.NewWeighted(splitHeld)
	workers := make(chan struct{}, splitWorkers)
	entries := make(chan *splitEntry, 256)
	eg.Go(func() error {
		defer close(entries)
		tr := tar.NewReader(r)
		for {
			hdr, err := tr.Next()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return errors.Wrap(err, "read layer tar")
			}
			e := &splitEntry{hdr: hdr}
			isContent := hdr.Typeflag == tar.TypeReg && hdr.Size >= ListingInlineMax
			if isContent && hdr.Size > splitHeldLarge {
				e.done = make(chan struct{})
				select {
				case workers <- struct{}{}:
				case <-ctx.Done():
					return context.Cause(ctx)
				}
				s.writeStreamed(ctx, e, tr)
				<-workers
				if e.err != nil {
					return e.err
				}
			} else {
				e.held = splitBodyWeight(hdr.Size)
				if err := held.Acquire(ctx, e.held); err != nil {
					return err
				}
				e.body = getSplitBody(hdr.Size)
				if _, err := io.ReadFull(tr, e.body); err != nil {
					held.Release(e.held)
					return errors.Wrapf(err, "read %s", hdr.Name)
				}
				// Taken here rather than where the listing is written, whose
				// compression is the slower of the two.
				if !isContent {
					e.sum = sha256.Sum256(e.body)
				}
				if isContent {
					e.done = make(chan struct{})
					select {
					case workers <- struct{}{}:
					case <-ctx.Done():
						held.Release(e.held)
						return context.Cause(ctx)
					}
					body := e.body
					e.body = nil
					eg.Go(func() error {
						defer func() { <-workers }()
						s.writeHeld(ctx, e, body)
						held.Release(e.held)
						return e.err
					})
				}
			}
			select {
			case entries <- e:
			case <-ctx.Done():
				return context.Cause(ctx)
			}
		}
	})
	var res splitResult
	eg.Go(func() (err error) {
		res, err = writeListing(ctx, listing, entries, held)
		return err
	})
	if err := eg.Wait(); err != nil {
		return splitResult{}, err
	}
	res.memoized.Unopened = int(s.unopened.Load())
	res.memoized.Checked = int(s.checked.Load())
	res.memoized.Mismatch = int(s.mismatch.Load())
	return res, nil
}

// writeListing writes a layer's listing from its split entries, which come in
// the tar's order, each content's once its blob is known. It lets go of what
// an entry holds of held once it has written it, and returns what the split
// made, but for the memo's counts.
func writeListing(ctx context.Context, listing io.Writer, entries <-chan *splitEntry, held *semaphore.Weighted) (splitResult, error) {
	res := splitResult{compressed: map[digest.Digest]bool{}}
	seen := map[digest.Digest]bool{}
	tw := tar.NewWriter(listing)
	layer, unhashed := newLayerHasher(), false
	for e := range entries {
		if e.done == nil {
			layer.add(e.hdr, e.sum)
			err := tw.WriteHeader(e.hdr)
			if err == nil {
				err = writeSplitBody(tw, e.body)
			}
			held.Release(e.held)
			if err != nil {
				return splitResult{}, err
			}
			continue
		}
		select {
		case <-e.done:
		case <-ctx.Done():
			return splitResult{}, context.Cause(ctx)
		}
		if e.err != nil {
			return splitResult{}, e.err
		}
		if sum, ok := uncompressedOf(e.desc); ok {
			layer.add(e.hdr, sum)
		} else {
			unhashed = true
		}
		switch {
		case e.memoized:
			res.memoized.Contents++
			res.memoized.BlobBytes += e.desc.Size
			res.memoized.RawBytes += e.hdr.Size
		case e.existed:
			res.compressed[e.desc.Digest] = true
			res.recompressed.Contents++
			res.recompressed.BlobBytes += e.desc.Size
			res.recompressed.RawBytes += e.hdr.Size
		default:
			res.compressed[e.desc.Digest] = true
		}
		if !seen[e.desc.Digest] {
			seen[e.desc.Digest] = true
			res.contents = append(res.contents, e.desc)
		}
		if err := tw.WriteHeader(contentHeader(e.hdr, e.desc)); err != nil {
			return splitResult{}, err
		}
	}
	if err := context.Cause(ctx); err != nil {
		return splitResult{}, err
	}
	if !unhashed {
		res.hash = layer.digest()
	}
	return res, tw.Close()
}

// contentHeader is the listing's entry for a file whose body is desc: the
// file's header, sized zero, with the PAX records that name desc and keep
// what the rebuilt entry needs to be the tar's.
func contentHeader(hdr *tar.Header, desc ocispecs.Descriptor) *tar.Header {
	entry := *hdr
	entry.Size = 0
	entry.PAXRecords = clonePAX(hdr.PAXRecords)
	entry.PAXRecords[paxContentDigest] = desc.Digest.String()
	entry.PAXRecords[paxContentSize] = strconv.FormatInt(desc.Size, 10)
	entry.PAXRecords[paxContentRaw] = strconv.FormatInt(hdr.Size, 10)
	entry.PAXRecords[paxContentFormat] = strconv.Itoa(int(hdr.Format))
	if uncompressed := desc.Annotations[labels.LabelUncompressed]; uncompressed != "" {
		entry.PAXRecords[paxContentUncompressed] = uncompressed
	}
	var basic []string
	for k := range hdr.PAXRecords {
		if paxBasicKeys[k] {
			basic = append(basic, k)
		}
	}
	if len(basic) > 0 {
		slices.Sort(basic)
		entry.PAXRecords[paxContentKeys] = strings.Join(basic, ",")
	}
	entry.Format = tar.FormatPAX
	return &entry
}

func clonePAX(in map[string]string) map[string]string {
	out := make(map[string]string, len(in)+5)
	for k, v := range in {
		out[k] = v
	}
	return out
}

// writeCompressedBlob writes what write produces, compressed by compress,
// into the content store as one blob of mediaType, and returns its
// descriptor, with the uncompressed digest as its annotation, as a layer's
// has. A blob the store already has is that blob, and existed says the store
// had it: the compression made a blob the store held, and its commit kept the
// stored one. known, when set, is the digest of the bytes write produces, taken
// ahead by the caller, and they are not hashed again.
func writeCompressedBlob(ctx context.Context, cs content.Store, ref, mediaType string, compress compression.Compressor, write func(io.Writer) error, known digest.Digest) (_ ocispecs.Descriptor, existed bool, rerr error) {
	cw, err := content.OpenWriter(ctx, cs, content.WithRef(ref), content.WithDescriptor(ocispecs.Descriptor{MediaType: mediaType}))
	if err != nil {
		return ocispecs.Descriptor{}, false, errors.Wrap(err, "open content writer")
	}
	defer func() {
		if cw != nil {
			ctx := context.WithoutCancel(ctx)
			_ = cs.Abort(ctx, ref)
			_ = cw.Close()
		}
	}()
	if err := cw.Truncate(0); err != nil {
		return ocispecs.Descriptor{}, false, err
	}
	buf := bufio.NewWriterSize(cw, 128<<10)
	// The contents' uncompressed digest, taken beside their compression
	// (layerDigester), unless the caller took it.
	var raw *layerDigester
	var dest io.WriteCloser = nopWriteCloser{buf}
	if compress != nil {
		if dest, err = compress(buf, mediaType); err != nil {
			return ocispecs.Descriptor{}, false, errors.Wrap(err, "compress")
		}
	}
	var out io.Writer = dest
	if known == "" {
		raw = newLayerDigester()
		defer raw.Close()
		out = io.MultiWriter(dest, raw)
	}
	if err := write(out); err != nil {
		_ = dest.Close()
		return ocispecs.Descriptor{}, false, err
	}
	if err := dest.Close(); err != nil {
		return ocispecs.Descriptor{}, false, err
	}
	if err := buf.Flush(); err != nil {
		return ocispecs.Descriptor{}, false, err
	}
	dgst := cw.Digest()
	uncompressed := known
	if raw != nil {
		uncompressed = raw.Digest()
	}
	lbls := map[string]string{labels.LabelUncompressed: uncompressed.String()}
	if err := cw.Commit(ctx, 0, dgst, content.WithLabels(lbls)); err != nil {
		if !cerrdefs.IsAlreadyExists(err) {
			return ocispecs.Descriptor{}, false, errors.Wrap(err, "commit")
		}
		existed = true
	}
	_ = cw.Close()
	cw = nil
	info, err := cs.Info(ctx, dgst)
	if err != nil {
		return ocispecs.Descriptor{}, false, err
	}
	return ocispecs.Descriptor{
		MediaType:   mediaType,
		Digest:      dgst,
		Size:        info.Size,
		Annotations: map[string]string{labels.LabelUncompressed: uncompressed.String()},
	}, existed, nil
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

// listingContents returns the content blobs a listing names, in the order it
// first names them, each once.
func listingContents(ctx context.Context, cs content.Provider, listing ocispecs.Descriptor) ([]ocispecs.Descriptor, error) {
	rc, err := openListing(ctx, cs, listing)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	contentType := listingContentType(listing)
	var named namedContents
	tr := tar.NewReader(rc)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return named.descs, nil
		}
		if err != nil {
			return nil, errors.Wrapf(err, "read listing %s", listing.Digest)
		}
		desc, ok, err := contentOf(hdr, contentType)
		if err != nil {
			return nil, errors.Wrapf(err, "listing %s", listing.Digest)
		}
		if ok {
			named.add(desc)
		}
	}
}

// namedContents is the content blobs a listing's entries name, in the order
// it first names them, each once.
type namedContents struct {
	descs []ocispecs.Descriptor
	seen  map[digest.Digest]bool
}

func (n *namedContents) add(desc ocispecs.Descriptor) {
	if n.seen[desc.Digest] {
		return
	}
	if n.seen == nil {
		n.seen = map[digest.Digest]bool{}
	}
	n.seen[desc.Digest] = true
	n.descs = append(n.descs, desc)
}

// contentOf returns the content blob an entry of a listing names, if any.
func contentOf(hdr *tar.Header, contentType string) (ocispecs.Descriptor, bool, error) {
	ds, ok := hdr.PAXRecords[paxContentDigest]
	if !ok {
		return ocispecs.Descriptor{}, false, nil
	}
	dgst, err := digest.Parse(ds)
	if err != nil {
		return ocispecs.Descriptor{}, false, errors.Wrapf(err, "entry %s names an invalid content", hdr.Name)
	}
	size, err := strconv.ParseInt(hdr.PAXRecords[paxContentSize], 10, 64)
	if err != nil {
		return ocispecs.Descriptor{}, false, errors.Wrapf(err, "entry %s has an invalid content size", hdr.Name)
	}
	desc := ocispecs.Descriptor{MediaType: contentType, Digest: dgst, Size: size}
	// A listing written without the record, or with one that isn't a digest,
	// names the blob alone: the engine has no digest to remember it under.
	if u := digest.Digest(hdr.PAXRecords[paxContentUncompressed]); u.Validate() == nil {
		desc.Annotations = map[string]string{labels.LabelUncompressed: u.String()}
	}
	return desc, true, nil
}

func openListing(ctx context.Context, cs content.Provider, listing ocispecs.Descriptor) (io.ReadCloser, error) {
	ra, err := cs.ReaderAt(ctx, listing)
	if err != nil {
		return nil, errors.Wrapf(err, "open listing %s", listing.Digest)
	}
	r := content.NewReader(ra)
	if listing.MediaType == MediaTypeListing {
		return struct {
			io.Reader
			io.Closer
		}{r, ra}, nil
	}
	ds, err := compressutil.DecompressStream(r)
	if err != nil {
		_ = ra.Close()
		return nil, errors.Wrapf(err, "decompress listing %s", listing.Digest)
	}
	return struct {
		io.Reader
		io.Closer
	}{ds, closers{ds, ra}}, nil
}

type closers []io.Closer

func (c closers) Close() error {
	var err error
	for _, x := range c {
		if e := x.Close(); e != nil && err == nil {
			err = e
		}
	}
	return err
}

// listingTar is the layer's tar a listing stands for, rebuilt on a goroutine
// of its own as it is read (writeExpandedListing).
type listingTar struct {
	r    *io.PipeReader
	done chan struct{}
	// read counts the listing's blob bytes read so far.
	read atomic.Int64
	// files and fileBytes count the regular files the rebuilt tar has held
	// so far, and their bytes (writeExpandedListing).
	files, fileBytes atomic.Int64
	// named is the content blobs the rebuild has read an entry for. It is
	// the listing's, whole, once the whole tar has been read; read it only
	// after Close.
	named namedContents
}

// errListingTarClosed stops a rebuild nothing reads any more.
var errListingTarClosed = errors.New("listing tar closed")

// openListingTar starts rebuilding the layer's tar of listing, which must be
// in cs with every content blob it names. The caller closes it.
func openListingTar(ctx context.Context, cs content.Provider, listing ocispecs.Descriptor) (*listingTar, error) {
	ra, err := cs.ReaderAt(ctx, listing)
	if err != nil {
		return nil, errors.Wrapf(err, "open listing %s", listing.Digest)
	}
	l := &listingTar{done: make(chan struct{})}
	var r io.Reader = &countingSectionReader{r: io.NewSectionReader(ra, 0, ra.Size()), n: &l.read}
	var ds io.ReadCloser
	if listing.MediaType == MediaTypeListingZstd {
		if ds, err = compressutil.DecompressStream(r); err != nil {
			_ = ra.Close()
			return nil, errors.Wrapf(err, "decompress listing %s", listing.Digest)
		}
		r = ds
	}
	pr, pw := io.Pipe()
	l.r = pr
	go func() {
		defer close(l.done)
		defer ra.Close()
		if ds != nil {
			defer ds.Close()
		}
		pw.CloseWithError(writeExpandedListing(ctx, pw, r, cs, listingContentType(listing), l))
	}()
	return l, nil
}

func (l *listingTar) Read(p []byte) (int, error) { return l.r.Read(p) }

// names is the content blobs the listing names, once its whole tar has been
// read and it is closed. A layer with no listing, a nil l, names none.
func (l *listingTar) names() []ocispecs.Descriptor {
	if l == nil {
		return nil
	}
	return l.named.descs
}

// Close stops the rebuild and waits for it to end.
func (l *listingTar) Close() {
	l.r.CloseWithError(errListingTarClosed)
	<-l.done
}

// listingContentType is the media type of the content blobs listing names.
func listingContentType(listing ocispecs.Descriptor) string {
	if listing.MediaType == MediaTypeListingZstd {
		return MediaTypeContentZstd
	}
	return MediaTypeContent
}

// writeExpandedListing writes the layer's tar a decompressed listing stands
// for: each entry whose body is a content blob gets its size back and its
// body from the blob, which must be in cs, and loses the PAX records that
// named it. Every other entry is the listing's. It counts each regular file
// it writes, and its bytes, in l, and collects there the blobs it names.
func writeExpandedListing(ctx context.Context, w io.Writer, listing io.Reader, cs content.Provider, contentType string, l *listingTar) error {
	tr := tar.NewReader(listing)
	tw := tar.NewWriter(w)
	buf := fileCopyBuffers.Get().(*[]byte)
	defer fileCopyBuffers.Put(buf)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return errors.Wrap(err, "read listing")
		}
		desc, ok, err := contentOf(hdr, contentType)
		if err != nil {
			return err
		}
		if !ok {
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			if err := copyN(tw, tr, hdr.Size, *buf); err != nil {
				return err
			}
			if hdr.Typeflag == tar.TypeReg {
				l.files.Add(1)
				l.fileBytes.Add(hdr.Size)
			}
			continue
		}
		l.named.add(desc)
		raw, err := strconv.ParseInt(hdr.PAXRecords[paxContentRaw], 10, 64)
		if err != nil {
			return errors.Wrapf(err, "entry %s has an invalid size", hdr.Name)
		}
		l.files.Add(1)
		l.fileBytes.Add(raw)
		format, err := strconv.Atoi(hdr.PAXRecords[paxContentFormat])
		if err != nil {
			return errors.Wrapf(err, "entry %s has an invalid format", hdr.Name)
		}
		kept := map[string]bool{}
		if keys := hdr.PAXRecords[paxContentKeys]; keys != "" {
			for _, k := range strings.Split(keys, ",") {
				kept[k] = true
			}
		}
		out := *hdr
		out.Size = raw
		out.Format = tar.Format(format)
		out.PAXRecords = clonePAX(hdr.PAXRecords)
		for k := range out.PAXRecords {
			if strings.HasPrefix(k, paxContentPrefix) || paxBasicKeys[k] && !kept[k] {
				delete(out.PAXRecords, k)
			}
		}
		if err := tw.WriteHeader(&out); err != nil {
			return err
		}
		if err := copyContent(ctx, tw, cs, desc, raw, *buf); err != nil {
			return errors.Wrapf(err, "content of %s", hdr.Name)
		}
	}
	return tw.Close()
}

// copyN is io.CopyN through buf.
func copyN(dst io.Writer, src io.Reader, n int64, buf []byte) error {
	written, err := io.CopyBuffer(dst, io.LimitReader(src, n), buf)
	if written == n {
		return nil
	}
	if err == nil {
		err = io.EOF
	}
	return err
}

// copyContent writes a content blob's file bytes to w through buf, checking
// the file against its size. The content store checked the blob against its
// digest when it was written, as it does every blob.
func copyContent(ctx context.Context, w io.Writer, cs content.Provider, desc ocispecs.Descriptor, raw int64, buf []byte) error {
	ra, err := cs.ReaderAt(ctx, desc)
	if err != nil {
		return err
	}
	defer ra.Close()
	var r io.Reader = io.NewSectionReader(ra, 0, desc.Size)
	if desc.MediaType == MediaTypeContentZstd {
		ds, err := compressutil.DecompressStream(r)
		if err != nil {
			return err
		}
		defer ds.Close()
		r = ds
	}
	// One byte past the file's size shows a blob holding more than its file.
	n, err := io.CopyBuffer(w, io.LimitReader(r, raw+1), buf)
	if err != nil {
		return err
	}
	if n != raw {
		return fmt.Errorf("content %s has %d bytes, its entry says %d", desc.Digest, n, raw)
	}
	return nil
}
