package snapshots

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path"
	"sync"

	"github.com/containerd/containerd/v2/pkg/labels"
	digest "github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/pkg/errors"
)

// memoGeneration is how many entries the content memo's newer generation
// holds before it becomes the older one, so the memo holds at most twice that.
// An entry is two SHA-256 sums, 64 bytes, and a content blob's file is at
// least ListingInlineMax: the cap covers the files of 16 GiB of content.
const memoGeneration = 32 << 10

// contentSum is a SHA-256 sum, the key and value of a contentMemo's entries,
// without the 7 bytes of algorithm and the string a digest.Digest is.
type contentSum [sha256.Size]byte

// sumOf returns the SHA-256 sum d names, if d is one: a digest of another
// algorithm, or one that isn't a digest, such as the empty string of a
// descriptor with no annotation, names none.
func sumOf(d digest.Digest) (contentSum, bool) {
	var s contentSum
	if d.Validate() != nil || d.Algorithm() != digest.SHA256 {
		return s, false
	}
	enc := d.Encoded()
	if len(enc) != hex.EncodedLen(len(s)) {
		return s, false
	}
	if _, err := hex.Decode(s[:], []byte(enc)); err != nil {
		return s, false
	}
	return s, true
}

func (s contentSum) digest() digest.Digest {
	return digest.NewDigestFromEncoded(digest.SHA256, hex.EncodeToString(s[:]))
}

// contentMemo finds the zstd content blob a file's bytes already have in the
// engine's content store, by the file's own SHA-256, so that an export that
// holds the file need not compress it again. The zstd writer makes the same
// blob of the same bytes on every engine (listingMediaType), so the stored
// blob is the blob compressing would make.
//
// It remembers what the engine compressed and what it imported or reused in
// a listing, in two generations: a bounded, in-memory index, empty at an
// engine's start, that the engine fills as it works. An entry is a belief,
// checked at its use: the blob it names may have been collected since.
type contentMemo struct {
	// pin links the blob to ctx's lease, then returns its size and whether
	// the store has it.
	pin func(ctx context.Context, dgst digest.Digest) (size int64, present bool, err error)

	mu       sync.Mutex
	cur, old map[contentSum]contentSum
	// flights are the compressions in progress, by the file's sum: a file
	// with a sum that one compresses waits for it, and finds its blob.
	flights map[contentSum]*memoFlight
}

type memoFlight struct{ done chan struct{} }

func newContentMemo(pin func(context.Context, digest.Digest) (int64, bool, error)) *contentMemo {
	return &contentMemo{
		pin:     pin,
		cur:     map[contentSum]contentSum{},
		flights: map[contentSum]*memoFlight{},
	}
}

// memoLead is the right to compress one sum's file, held by the one file that
// compresses it while others with the sum wait.
type memoLead struct {
	m   *contentMemo
	key contentSum
	f   *memoFlight
}

// acquire answers a file whose sum is key and whose blob would be of
// contentType. When the memo holds the blob, and the store still has it, it
// returns the blob's descriptor, pinned to ctx's lease, and hit. Otherwise it
// returns the lead of the file's compression, which the caller finishes
// whatever happens to it, or none: an error means the file is compressed as
// without a memo, with no lead. A file with the sum of one compressing now
// waits for it.
func (m *contentMemo) acquire(ctx context.Context, key contentSum, contentType string) (_ ocispecs.Descriptor, hit bool, _ *memoLead) {
	if m == nil || contentType != MediaTypeContentZstd {
		return ocispecs.Descriptor{}, false, nil
	}
	for {
		m.mu.Lock()
		blob, ok := m.getLocked(key)
		if ok {
			m.mu.Unlock()
			size, present, err := m.pin(ctx, blob.digest())
			if err != nil {
				return ocispecs.Descriptor{}, false, nil
			}
			if present {
				return contentDescriptor(contentType, blob.digest(), size, key), true, nil
			}
			m.mu.Lock()
			m.dropLocked(key, blob)
			m.mu.Unlock()
			continue
		}
		if f := m.flights[key]; f != nil {
			m.mu.Unlock()
			select {
			case <-f.done:
				continue
			case <-ctx.Done():
				return ocispecs.Descriptor{}, false, nil
			}
		}
		f := &memoFlight{done: make(chan struct{})}
		m.flights[key] = f
		m.mu.Unlock()
		return ocispecs.Descriptor{}, false, &memoLead{m: m, key: key, f: f}
	}
}

// finish ends the lead's compression: desc, when the file was compressed to
// a blob the store holds, is remembered under the sum it carries, which is the
// lead's key unless the file changed since the lead hashed it. The files that
// wait go on.
func (l *memoLead) finish(desc *ocispecs.Descriptor) {
	if l == nil {
		return
	}
	if desc != nil {
		l.m.note(*desc)
	}
	l.m.mu.Lock()
	delete(l.m.flights, l.key)
	l.m.mu.Unlock()
	close(l.f.done)
}

// note remembers the content blob desc, stored and linked by the caller, under
// the uncompressed digest it carries, if it carries one.
func (m *contentMemo) note(desc ocispecs.Descriptor) {
	if m == nil || desc.MediaType != MediaTypeContentZstd {
		return
	}
	key, ok := sumOf(digest.Digest(desc.Annotations[labels.LabelUncompressed]))
	if !ok {
		return
	}
	blob, ok := sumOf(desc.Digest)
	if !ok {
		return
	}
	m.mu.Lock()
	m.putLocked(key, blob)
	m.mu.Unlock()
}

// noteAll remembers each of the content blobs descs.
func (m *contentMemo) noteAll(descs []ocispecs.Descriptor) {
	for _, desc := range descs {
		m.note(desc)
	}
}

func (m *contentMemo) getLocked(key contentSum) (contentSum, bool) {
	if blob, ok := m.cur[key]; ok {
		return blob, true
	}
	blob, ok := m.old[key]
	if ok {
		m.putLocked(key, blob)
	}
	return blob, ok
}

func (m *contentMemo) putLocked(key, blob contentSum) {
	m.cur[key] = blob
	if len(m.cur) >= memoGeneration {
		m.old, m.cur = m.cur, make(map[contentSum]contentSum, memoGeneration)
	}
}

// dropLocked forgets key's entry if it still names blob.
func (m *contentMemo) dropLocked(key, blob contentSum) {
	if m.cur[key] == blob {
		delete(m.cur, key)
	}
	if m.old[key] == blob {
		delete(m.old, key)
	}
}

// contentDescriptor is the descriptor of a content blob of a file whose
// uncompressed digest is sum, as writeCompressedBlob returns it.
func contentDescriptor(mediaType string, blob digest.Digest, size int64, sum contentSum) ocispecs.Descriptor {
	return ocispecs.Descriptor{
		MediaType:   mediaType,
		Digest:      blob,
		Size:        size,
		Annotations: map[string]string{labels.LabelUncompressed: sum.digest().String()},
	}
}

// snapshotFiles opens files of a snapshot by their paths in its layer's tar,
// mounting the snapshot when the first is asked for: a layer whose split
// reads no large file mounts nothing.
type snapshotFiles struct {
	mount func(ctx context.Context) (root string, release func(), err error)

	mu      sync.Mutex
	tried   bool
	root    *os.Root
	release func()
	err     error
}

// open opens the file a tar entry named name holds in the snapshot.
func (s *snapshotFiles) open(ctx context.Context, name string) (*os.File, error) {
	root, err := s.rootOf(ctx)
	if err != nil {
		return nil, err
	}
	name = path.Clean("/" + name)[1:]
	if name == "" {
		return nil, errors.New("the tar entry has no name")
	}
	return root.Open(name)
}

func (s *snapshotFiles) rootOf(ctx context.Context) (*os.Root, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.tried {
		s.tried = true
		dir, release, err := s.mount(ctx)
		if err == nil {
			s.root, err = os.OpenRoot(dir)
			if err != nil {
				release()
			} else {
				s.release = release
			}
		}
		s.err = err
	}
	return s.root, s.err
}

// close ends the snapshot's mount, if the files made one.
func (s *snapshotFiles) close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.root != nil {
		_ = s.root.Close()
		s.root = nil
		s.release()
	}
}

// fileCopyBuffers keeps the buffers that a file's bytes are copied through,
// to be hashed or written.
var fileCopyBuffers = sync.Pool{New: func() any {
	b := make([]byte, 256<<10)
	return &b
}}

// hashFile returns the SHA-256 of f, which holds exactly size bytes.
func hashFile(f *os.File, size int64) (contentSum, error) {
	var sum contentSum
	info, err := f.Stat()
	if err != nil {
		return sum, err
	}
	if !info.Mode().IsRegular() || info.Size() != size {
		return sum, errors.Errorf("%s is not the regular file of %d bytes that the tar entry is", f.Name(), size)
	}
	h := sha256.New()
	buf := fileCopyBuffers.Get().(*[]byte)
	defer fileCopyBuffers.Put(buf)
	n, err := io.CopyBuffer(h, io.LimitReader(f, size), *buf)
	if err != nil {
		return sum, err
	}
	if n != size {
		return sum, io.ErrUnexpectedEOF
	}
	h.Sum(sum[:0])
	return sum, nil
}

// uncompressedOf returns the sum of the file desc's blob holds, from the
// annotation writeCompressedBlob sets.
func uncompressedOf(desc ocispecs.Descriptor) (contentSum, bool) {
	return sumOf(digest.Digest(desc.Annotations[labels.LabelUncompressed]))
}
