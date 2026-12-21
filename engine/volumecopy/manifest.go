// Package volumecopy saves a cache volume's files as a copy that another
// engine can fill a volume from, and fills volumes from copies.
//
// A copy is a manifest and a set of data objects. A data object is a run of
// packs, one after another, so that an engine uploads it as one blob and
// downloads the packs it needs with range requests. A pack is up to PackRawMax
// bytes of file contents, compressed with zstd. The manifest lists every file,
// directory and link of the volume: its path, mode, owner, modification time
// to the nanosecond, extended attributes, and, for a file, where its contents
// are in the packs.
//
// A copy builds on the one before it: a save keeps the packs that still hold
// live contents and adds packs for what changed, so a copy's manifest names old
// objects and new ones. Every file's contents are hashed, so a file that was
// only touched keeps its packs, and a file of DedupMin bytes or more is stored
// once, however many files have its contents.
//
// Saving needs the state of the copy it builds on, which holds that copy's
// manifest and each file's inode and change time, so that a save finds what
// changed by statting the files, without reading them. Filling returns the
// state of the volume it filled.
package volumecopy

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"
	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/util/compressutil"
)

const (
	// FormatVersion is the format of the manifests this package writes. It
	// reads no other.
	FormatVersion = 1

	// PackRawMax is the most file contents a pack holds before it is
	// compressed. A file larger than that is cut in extents of that size.
	PackRawMax = 4 << 20

	// ObjectMax is the size at which a save starts a new data object: an
	// object is the packs of one run, up to this size and the pack that
	// crosses it.
	ObjectMax = 64 << 20

	// DedupMin is the smallest file that is stored once however many files
	// have its contents. Smaller files cost less to store twice than to look
	// up, and the engine's own listing draws the same line
	// (snapshots.ListingInlineMax). A save reads such a file before it packs
	// it, to find out whether another file has its contents; it reads a
	// smaller file first only when the file has the size of its entry in the
	// copy before, and so may have its contents.
	DedupMin = 256 << 10

	// SmallObject is the size under which an object counts as small, and
	// MaxSmallObjects the number of small objects a copy may carry on from
	// the one before it: when it would carry more, a save packs their live
	// contents again, with what it adds, in objects of up to ObjectMax.
	SmallObject     = 16 << 20
	MaxSmallObjects = 8

	// A save packs an object's live contents again once more than
	// DeadNumerator/DeadDenominator of its bytes are dead, so a copy's
	// objects hold at most as many dead bytes as live ones.
	DeadNumerator   = 1
	DeadDenominator = 2

	// maxManifest bounds the manifest a reader accepts, decompressed.
	maxManifest = 1 << 30
)

// Kind is what an entry of a manifest is.
type Kind uint8

const (
	KindDir Kind = iota + 1
	KindFile
	KindSymlink
	// KindHardlink is a path that has the same inode as an earlier file of
	// the manifest, its Target.
	KindHardlink
)

// Extent is a stretch of a file's contents in one pack: Len bytes at Off of
// the pack's uncompressed bytes. A file's extents are in file order and add up
// to its size. Files with the same contents share extents.
type Extent struct {
	Pack uint32
	Off  uint32
	Len  uint32
}

// Xattr is an extended attribute.
type Xattr struct {
	Name  string
	Value []byte
}

// Entry is a file, directory or link of a volume.
type Entry struct {
	// Path is relative to the volume's root, with slashes, and empty for the
	// root.
	Path string
	Kind Kind
	// Mode holds the permission bits and setuid, setgid and sticky.
	Mode uint32
	UID  uint32
	GID  uint32
	// Mtime is the modification time, in nanoseconds since the epoch.
	Mtime int64
	// Size is a file's size.
	Size int64
	// Target is a symlink's target, or a hard link's first path.
	Target string
	Xattrs []Xattr
	// Hash is the xxh3-128 of a file's contents. Every file that has contents
	// has one, so that a save can tell a file that was only touched from one
	// that changed, and files that share contents.
	Hash    [16]byte
	Extents []Extent
}

// Pack is where a pack is in an object.
type Pack struct {
	Object uint32
	Off    int64
	// Size is the pack's compressed size, and Raw its size uncompressed.
	Size int64
	Raw  int64
	// Sum is the SHA-256 of the compressed bytes.
	Sum [32]byte
}

// Object is a blob of a copy: its digest and size.
type Object struct {
	Digest digest.Digest
	Size   int64
}

// Manifest describes a copy of a volume. Its entries are sorted by path, and
// the first is the root.
type Manifest struct {
	// Name is whatever names the volume to the caller; this package keeps it.
	Name string
	// Objects are the copy's data objects.
	Objects []Object
	Packs   []Pack
	Entries []Entry
}

// State is what a save needs of the copy it builds on: the manifest, and for
// each of its files the inode and change time it had when the copy was made or
// filled. A file that still has that inode and change time, and its size and
// modification time, has not changed.
type State struct {
	Manifest *Manifest
	// ManifestDigest is the digest of the manifest's object.
	ManifestDigest digest.Digest
	// Stats has one element for each entry of the manifest. Only files' count.
	Stats []FileStat
	// Dev is the device the volume was on. Inode numbers mean nothing on
	// another.
	Dev uint64
	// ScanStart is when the walk that made the manifest began, in nanoseconds
	// since the epoch. A file changed within racyWindow of it can have the
	// same change time as the file the state describes, so a save reads such
	// a file again, as Git does with a file as new as its index. For a state
	// that a fill made it is racyWindow after the instant at which the clock
	// for the files' times passed the last of their change times, so that no
	// file the fill wrote is read again.
	ScanStart int64
}

// FileStat is the identity of a file's contents on this engine.
type FileStat struct {
	Ino   uint64
	Ctime int64
}

var errCorrupt = errors.New("volume copy manifest is corrupt")

const (
	manifestMagic = "DVCM"
	stateMagic    = "DVCS"
)

// encode returns the manifest's bytes, uncompressed.
func (m *Manifest) encode() []byte {
	b := make([]byte, 0, 64+len(m.Entries)*48)
	b = append(b, manifestMagic...)
	b = binary.AppendUvarint(b, FormatVersion)
	b = appendString(b, m.Name)
	b = binary.AppendUvarint(b, uint64(len(m.Objects)))
	for _, o := range m.Objects {
		b = appendString(b, string(o.Digest))
		b = binary.AppendUvarint(b, uint64(o.Size))
	}
	b = binary.AppendUvarint(b, uint64(len(m.Packs)))
	for _, p := range m.Packs {
		b = binary.AppendUvarint(b, uint64(p.Object))
		b = binary.AppendUvarint(b, uint64(p.Off))
		b = binary.AppendUvarint(b, uint64(p.Size))
		b = binary.AppendUvarint(b, uint64(p.Raw))
		b = append(b, p.Sum[:]...)
	}
	b = binary.AppendUvarint(b, uint64(len(m.Entries)))
	prev := ""
	for i := range m.Entries {
		b = appendEntry(b, &m.Entries[i], prev)
		prev = m.Entries[i].Path
	}
	return b
}

func appendString(b []byte, s string) []byte {
	b = binary.AppendUvarint(b, uint64(len(s)))
	return append(b, s...)
}

func appendEntry(b []byte, e *Entry, prev string) []byte {
	var flags byte
	if len(e.Xattrs) > 0 {
		flags |= 2
	}
	b = append(b, byte(e.Kind), flags)
	pre := 0
	for pre < len(prev) && pre < len(e.Path) && prev[pre] == e.Path[pre] {
		pre++
	}
	b = binary.AppendUvarint(b, uint64(pre))
	b = appendString(b, e.Path[pre:])
	b = binary.AppendUvarint(b, uint64(e.Mode))
	b = binary.AppendUvarint(b, uint64(e.UID))
	b = binary.AppendUvarint(b, uint64(e.GID))
	b = binary.AppendVarint(b, e.Mtime)
	switch e.Kind {
	case KindFile:
		b = binary.AppendUvarint(b, uint64(e.Size))
		if e.Size > 0 {
			b = append(b, e.Hash[:]...)
		}
		b = binary.AppendUvarint(b, uint64(len(e.Extents)))
		for _, x := range e.Extents {
			b = binary.AppendUvarint(b, uint64(x.Pack))
			b = binary.AppendUvarint(b, uint64(x.Off))
			b = binary.AppendUvarint(b, uint64(x.Len))
		}
	case KindSymlink, KindHardlink:
		b = appendString(b, e.Target)
	}
	if flags&2 != 0 {
		b = binary.AppendUvarint(b, uint64(len(e.Xattrs)))
		for _, x := range e.Xattrs {
			b = appendString(b, x.Name)
			b = appendString(b, string(x.Value))
		}
	}
	return b
}

type reader struct {
	b   []byte
	err error
}

func (r *reader) fail() {
	if r.err == nil {
		r.err = errCorrupt
	}
}

func (r *reader) uvarint() uint64 {
	if r.err != nil {
		return 0
	}
	v, n := binary.Uvarint(r.b)
	if n <= 0 {
		r.fail()
		return 0
	}
	r.b = r.b[n:]
	return v
}

func (r *reader) varint() int64 {
	if r.err != nil {
		return 0
	}
	v, n := binary.Varint(r.b)
	if n <= 0 {
		r.fail()
		return 0
	}
	r.b = r.b[n:]
	return v
}

func (r *reader) take(n uint64) []byte {
	if r.err != nil {
		return nil
	}
	if n > uint64(len(r.b)) {
		r.fail()
		return nil
	}
	v := r.b[:n]
	r.b = r.b[n:]
	return v
}

func (r *reader) str() string {
	return string(r.take(r.uvarint()))
}

// count reads a number of items that each take at least min bytes of what is
// left, so that a corrupt count can't ask for more memory than the data could
// fill.
func (r *reader) count(min uint64) int {
	n := r.uvarint()
	if r.err == nil && n > uint64(len(r.b))/min {
		r.fail()
		return 0
	}
	return int(n)
}

func (r *reader) u32() uint32 {
	v := r.uvarint()
	if v > math.MaxUint32 {
		r.fail()
		return 0
	}
	return uint32(v)
}

// validPath reports whether p is a path the engine may create under a
// volume's root: relative, without empty, "." or ".." components.
func validPath(p string) bool {
	if p == "" || strings.IndexByte(p, 0) >= 0 {
		return false
	}
	for _, c := range strings.Split(p, "/") {
		if c == "" || c == "." || c == ".." {
			return false
		}
	}
	return true
}

// decodeManifest parses what encode wrote, and checks that it is consistent:
// entries sorted by unique, safe paths from the root, and each file's extents
// in packs and adding up to its size.
//
//nolint:gocyclo // reads each field in the order encode writes it, and checks it where it is read
func decodeManifest(data []byte) (*Manifest, error) {
	r := &reader{b: data}
	if !bytes.HasPrefix(r.b, []byte(manifestMagic)) {
		return nil, fmt.Errorf("%w: not a manifest", errCorrupt)
	}
	r.b = r.b[len(manifestMagic):]
	if v := r.uvarint(); r.err == nil && v != FormatVersion {
		return nil, fmt.Errorf("volume copy manifest has format %d, and this engine reads format %d", v, FormatVersion)
	}
	m := &Manifest{Name: r.str()}
	m.Objects = make([]Object, r.count(2))
	for i := range m.Objects {
		d := r.str()
		m.Objects[i] = Object{Digest: digest.Digest(d), Size: int64(r.uvarint())}
		if r.err == nil && (m.Objects[i].Size < 0 || digest.Digest(d).Validate() != nil) {
			r.fail()
		}
	}
	m.Packs = make([]Pack, r.count(36))
	for i := range m.Packs {
		p := &m.Packs[i]
		p.Object = r.u32()
		p.Off = int64(r.uvarint())
		p.Size = int64(r.uvarint())
		p.Raw = int64(r.uvarint())
		copy(p.Sum[:], r.take(32))
		if r.err == nil && (int(p.Object) >= len(m.Objects) || p.Off < 0 || p.Size < 0 || p.Raw < 0 ||
			p.Raw > PackRawMax || p.Off+p.Size > m.Objects[p.Object].Size) {
			r.fail()
		}
	}
	m.Entries = make([]Entry, r.count(8))
	prev := ""
	for i := range m.Entries {
		e := &m.Entries[i]
		hdr := r.take(2)
		if r.err != nil {
			break
		}
		e.Kind = Kind(hdr[0])
		flags := hdr[1]
		if flags&^2 != 0 {
			r.fail()
			break
		}
		pre := r.uvarint()
		if r.err == nil && pre > uint64(len(prev)) {
			r.fail()
		}
		if r.err != nil {
			break
		}
		e.Path = prev[:pre] + r.str()
		e.Mode, e.UID, e.GID, e.Mtime = r.u32(), r.u32(), r.u32(), r.varint()
		switch e.Kind {
		case KindDir:
		case KindFile:
			size := r.uvarint()
			if size > math.MaxInt64 {
				r.fail()
			}
			e.Size = int64(size)
			if e.Size > 0 {
				copy(e.Hash[:], r.take(16))
			}
			e.Extents = make([]Extent, r.count(3))
			var sum int64
			for j := range e.Extents {
				x := &e.Extents[j]
				x.Pack, x.Off, x.Len = r.u32(), r.u32(), r.u32()
				if r.err == nil && (int(x.Pack) >= len(m.Packs) || int64(x.Off)+int64(x.Len) > m.Packs[x.Pack].Raw || x.Len == 0) {
					r.fail()
				}
				sum += int64(x.Len)
			}
			if r.err == nil && sum != e.Size {
				r.fail()
			}
		case KindSymlink:
			e.Target = r.str()
		case KindHardlink:
			e.Target = r.str()
			if r.err == nil && !validPath(e.Target) {
				r.fail()
			}
		default:
			r.fail()
		}
		if flags&2 != 0 {
			e.Xattrs = make([]Xattr, r.count(2))
			for j := range e.Xattrs {
				e.Xattrs[j] = Xattr{Name: r.str()}
				e.Xattrs[j].Value = []byte(r.str())
				if r.err == nil && e.Xattrs[j].Name == "" {
					r.fail()
				}
			}
		}
		if r.err == nil {
			switch {
			case e.Mode > 0o7777:
				r.fail()
			case i == 0 && (e.Path != "" || e.Kind != KindDir):
				r.fail()
			case i > 0 && (!validPath(e.Path) || e.Path <= prev):
				r.fail()
			}
		}
		prev = e.Path
	}
	if r.err == nil && (len(m.Entries) == 0 || len(r.b) != 0) {
		r.fail()
	}
	if r.err != nil {
		return nil, r.err
	}
	return m, nil
}

// manifestEncoders keeps the idle encoder that compresses manifests and
// states, at most one, by a weak pointer: the collector frees it once it sits
// idle. A manifest is compressed when a volume's save or fill ends, one call at
// a time per volume. An encoder made with the default options is a set of one
// encoder for each core, each of which keeps the history of a manifest larger
// than a block, 16 MiB, for as long as the process lives, though a call uses
// one of them.
var manifestEncoders = compressutil.NewKept[zstd.Encoder](1)

// newManifestEncoder makes an encoder of manifests: the default level, with a
// checksum, and one encoder, since EncodeAll uses one at a time. The bytes
// EncodeAll writes don't depend on how many there are.
func newManifestEncoder() *zstd.Encoder {
	e, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithEncoderCRC(true), zstd.WithEncoderConcurrency(1))
	if err != nil {
		panic(err)
	}
	return e
}

// compressManifest compresses raw with the idle encoder of encoders, or with
// a new one when none is idle, and keeps the encoder idle afterwards. Calls at
// once each use an encoder of their own, of which encoders keeps one.
func compressManifest(encoders *compressutil.Kept[zstd.Encoder], raw []byte) []byte {
	enc := encoders.Get()
	if enc == nil {
		enc = newManifestEncoder()
	}
	compressed := enc.EncodeAll(raw, nil)
	encoders.Put(enc)
	return compressed
}

var manifestDecoder = sync.OnceValue(func() *zstd.Decoder {
	d, err := zstd.NewReader(nil, zstd.WithDecoderMaxMemory(maxManifest))
	if err != nil {
		panic(err)
	}
	return d
})

// Marshal returns the manifest as an object stores it: compressed.
func (m *Manifest) Marshal() []byte {
	return compressManifest(manifestEncoders, m.encode())
}

// ParseManifest reads a manifest from the bytes of its object.
func ParseManifest(data []byte) (*Manifest, error) {
	raw, err := manifestDecoder().DecodeAll(data, nil)
	if err != nil {
		return nil, fmt.Errorf("decompress volume copy manifest: %w", err)
	}
	return decodeManifest(raw)
}

// Marshal returns the state as it can be kept in a file: compressed.
func (s *State) Marshal() []byte {
	raw := s.Manifest.encode()
	b := make([]byte, 0, len(raw)+len(raw)/4)
	b = append(b, stateMagic...)
	b = appendString(b, string(s.ManifestDigest))
	b = binary.AppendUvarint(b, s.Dev)
	b = binary.AppendVarint(b, s.ScanStart)
	b = binary.AppendUvarint(b, uint64(len(raw)))
	b = append(b, raw...)
	for i := range s.Manifest.Entries {
		if s.Manifest.Entries[i].Kind != KindFile {
			continue
		}
		b = binary.AppendUvarint(b, s.Stats[i].Ino)
		b = binary.AppendVarint(b, s.Stats[i].Ctime)
	}
	return compressManifest(manifestEncoders, b)
}

// ParseState reads a state that Marshal wrote.
func ParseState(data []byte) (*State, error) {
	raw, err := manifestDecoder().DecodeAll(data, nil)
	if err != nil {
		return nil, fmt.Errorf("decompress volume copy state: %w", err)
	}
	if !bytes.HasPrefix(raw, []byte(stateMagic)) {
		return nil, fmt.Errorf("%w: not a state", errCorrupt)
	}
	r := &reader{b: raw[len(stateMagic):]}
	dgst := digest.Digest(r.str())
	dev := r.uvarint()
	scanStart := r.varint()
	mb := r.take(r.uvarint())
	if r.err != nil {
		return nil, r.err
	}
	m, err := decodeManifest(mb)
	if err != nil {
		return nil, err
	}
	s := &State{Manifest: m, ManifestDigest: dgst, Dev: dev, ScanStart: scanStart, Stats: make([]FileStat, len(m.Entries))}
	for i := range m.Entries {
		if m.Entries[i].Kind != KindFile {
			continue
		}
		s.Stats[i] = FileStat{Ino: r.uvarint(), Ctime: r.varint()}
	}
	if r.err != nil || len(r.b) != 0 {
		return nil, errCorrupt
	}
	return s, nil
}
