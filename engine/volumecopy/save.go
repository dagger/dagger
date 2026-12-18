package volumecopy

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/opencontainers/go-digest"
	"github.com/zeebo/xxh3"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"
)

// SaveOptions configures Save.
type SaveOptions struct {
	// Name goes in the manifest, to name the volume.
	Name string
	// Dir is where Save writes the objects it makes, as files named by their
	// digests. It exists, and belongs to this save.
	Dir string
	// Workers is how many packs are compressed at once, and sets how many
	// directories the scan lists at once; the number of CPUs when zero.
	Workers int
	// Reads is how many files are read at once: by the hash pass, and by the
	// readers that fill the buffers of the packs ahead of the workers, so that
	// the disk has reads queued while the workers compress. DefaultReads when
	// zero.
	Reads int
	// Window is how many pack buffers of PackRawMax bytes the readers fill
	// ahead of the workers, and so the most memory the save holds for them. The
	// workers compress some of the packs in it, so a window of fewer than two
	// for each worker leaves workers waiting for reads. The greater of
	// DefaultWindow and two for each worker when zero.
	Window int
	// Level is the zstd level of the packs; 3 when zero.
	Level int
	// Progress, when set, counts how far the save has got while it runs, so
	// that a caller can say so when the save ends in an error.
	Progress *Progress

	// objectMax and smallObject replace ObjectMax and SmallObject when set; a
	// test sets them to make objects with little data.
	objectMax   int64
	smallObject int64
	// readHook is called by a reader with the path of the file, before it reads
	// it, and hashHook by the hash pass with the path of the file and the
	// context it reads in, before each read of a buffer; a test sets them to
	// stop a save, or change a file, while it reads.
	readHook func(path string)
	hashHook func(ctx context.Context, path string)
	// outHook is called by the writer with each pack's compressed bytes, before
	// their buffer goes back to be compressed into again; a test counts the
	// buffers.
	outHook func(comp []byte)
}

// DefaultReads is how many files a save reads at once when SaveOptions.Reads is
// zero.
const DefaultReads = 32

// DefaultWindow is how many pack buffers a save has when SaveOptions.Window is
// zero and it has few workers: the ones the workers compress, and the ones the
// readers have filled or are filling. A save with more than DefaultWindow/2
// workers has two for each.
const DefaultWindow = 16

// Progress counts how far a save has got. Save adds to it as it works, so it
// can be read while the save runs and after it fails, when Save returns no
// stats. A save that ends well has counted what its SaveStats say.
type Progress struct {
	// Entries counts the entries the scan has listed, the root among them.
	Entries atomic.Int64
	// HashedBytes counts the bytes read to hash files.
	HashedBytes atomic.Int64
	// PackedRawBytes counts the bytes read to pack files, and PackedBytes what
	// the packs made from them came to compressed.
	PackedRawBytes, PackedBytes atomic.Int64

	// whole is what Whole reports: 0 until Save has chosen the copy to build
	// on, then 1 for a copy of the whole volume and 2 for one built on a state.
	whole atomic.Int32
}

// Whole says whether the save makes a copy of the whole volume: it was given
// no state to build on, or the state is of another device. known is false until
// the scan has ended and Save has chosen the state to build on, which a save
// that fails in its scan never does.
func (p *Progress) Whole() (whole, known bool) {
	switch p.whole.Load() {
	case 1:
		return true, true
	case 2:
		return false, true
	}
	return false, false
}

func (p *Progress) setWhole(whole bool) {
	if p == nil {
		return
	}
	if whole {
		p.whole.Store(1)
	} else {
		p.whole.Store(2)
	}
}

// NewObject is an object a save wrote.
type NewObject struct {
	Object
	// Path is its file, in SaveOptions.Dir.
	Path string
}

// SaveStats says what a save did.
type SaveStats struct {
	// Entries counts the volume's entries, and Files the regular files
	// among them, a hard link to a file counting once. Changed is the files
	// whose contents the save had to find out, because they are new or their
	// stat differs from the state's, and Unchanged the others. Touched counts
	// the changed files that turned out to have the contents they had, and
	// Deduped those that share contents with another file.
	Entries, Files, Changed, Unchanged, Touched, Deduped int
	// Skipped counts the sockets, pipes and devices the copy leaves out.
	Skipped int
	// HashedBytes and PackedRawBytes are the bytes the save read to hash
	// files and to pack them; PackedBytes is what the new packs came to
	// compressed.
	HashedBytes, PackedRawBytes, PackedBytes int64
	// NewPacks and NewObjects count what the save wrote, and Dropped the
	// objects of the copy before that this copy does not keep: it packed
	// their live contents again, or they had none.
	NewPacks, NewObjects, Dropped int
	// Scan, Hash and Pack are the time each stage took.
	Scan, Hash, Pack time.Duration
}

// Saved is a save's result.
type Saved struct {
	// Objects are all the objects of the copy, the manifest first: the ones
	// the copy before it has that this one keeps, and the new ones.
	Objects []Object
	// New are the objects the save wrote, the manifest first. It is empty
	// when Unchanged.
	New []NewObject
	// Unchanged says the copy is the one before it.
	Unchanged bool
	// State is what the next save builds on, once the copy is stored.
	State *State
	Stats SaveStats
}

// Save makes a copy of the volume at root, which nothing may write while it
// runs. It builds on prev, the state of the copy before it, when prev is not
// nil: it reads only the files that differ from what prev describes, and keeps
// the packs of prev that still hold live contents.
//
// A save packs again, from the volume's files, the live contents of an object
// of prev when more than DeadNumerator/DeadDenominator of its bytes are dead,
// and those of all the small objects of prev when there are more than
// MaxSmallObjects. So a copy's objects never hold more dead bytes than live
// ones, and it has few small objects.
func Save(ctx context.Context, root string, prev *State, opts SaveOptions) (_ *Saved, rerr error) {
	if opts.Dir == "" {
		return nil, errors.New("save a volume copy: no directory for its objects")
	}
	if opts.Workers <= 0 {
		opts.Workers = runtime.NumCPU()
	}
	if opts.Reads <= 0 {
		opts.Reads = DefaultReads
	}
	if opts.Level == 0 {
		opts.Level = 3
	}
	if opts.objectMax == 0 {
		opts.objectMax = ObjectMax
	}
	if opts.smallObject == 0 {
		opts.smallObject = SmallObject
	}
	t0 := time.Now()
	sc, err := scan(ctx, root, opts.Workers, opts.Progress)
	if err != nil {
		return nil, err
	}
	sv := &saver{root: root, opts: opts, prev: prev, scanStart: t0.UnixNano(), dev: sc.dev}
	if prev != nil && prev.Dev != sc.dev {
		// Another device: its inode numbers say nothing here.
		sv.prev = nil
	}
	opts.Progress.setWhole(sv.prev == nil)
	sv.stats.Scan = time.Since(t0)
	sv.stats.Skipped = sc.skipped
	defer func() {
		if rerr != nil {
			sv.cleanup()
		}
	}()
	if err := sv.classify(ctx, sc.nodes); err != nil {
		return nil, err
	}
	return sv.finish(ctx)
}

type saver struct {
	root      string
	opts      SaveOptions
	prev      *State
	scanStart int64
	dev       uint64
	stats     SaveStats

	entries []Entry
	fstats  []FileStat
	// prevIdx are the indexes of the previous copy's entries, by path.
	prevIdx map[string]int
	// hashed says which entries have their hash: the unchanged ones and those
	// the hash pass read. The others get theirs as they are packed.
	hashed []bool

	// Where the save's changed files are: indexes into entries. A file of
	// toHash is read first, to learn whether its contents are held already;
	// one of toPack that is not in toHash is hashed as it is packed.
	toHash []int
	toPack []int
	// waiters are files with the same contents as an earlier one of toPack,
	// by that file's index; they take its extents once it has them.
	waiters map[int][]int

	written []string
}

func abs(root, path string) string {
	if path == "" {
		return root
	}
	return root + "/" + path
}

// classify makes the entries from what the walk found, and sorts the files
// into those the state says are unchanged and those to read.
func (sv *saver) classify(ctx context.Context, nodes []node) error {
	sv.entries = make([]Entry, len(nodes))
	sv.fstats = make([]FileStat, len(nodes))
	sv.hashed = make([]bool, len(nodes))
	racy := int64(0)
	if sv.prev != nil {
		sv.prevIdx = make(map[string]int, len(sv.prev.Manifest.Entries))
		for i := range sv.prev.Manifest.Entries {
			sv.prevIdx[sv.prev.Manifest.Entries[i].Path] = i
		}
		racy = sv.prev.ScanStart - racyWindow
	}
	firstLink := map[[2]uint64]string{}
	var needXattrs []int
	for i := range nodes {
		n := &nodes[i]
		e := &sv.entries[i]
		*e = Entry{Path: n.path, Kind: n.kind, Mode: n.mode, UID: n.uid, GID: n.gid, Mtime: n.mtime}
		sv.stats.Entries++
		switch n.kind {
		case KindDir:
			needXattrs = append(needXattrs, i)
		case KindSymlink:
			e.Target = n.target
			needXattrs = append(needXattrs, i)
		case KindFile:
			e.Size = n.size
			if n.nlink > 1 {
				k := [2]uint64{n.dev, n.ino}
				if first, ok := firstLink[k]; ok {
					e.Kind, e.Size, e.Target = KindHardlink, 0, first
					continue
				}
				firstLink[k] = n.path
			}
			sv.stats.Files++
			sv.fstats[i] = FileStat{Ino: n.ino, Ctime: n.ctime}
			// A file that has the size its entry in the copy before has may
			// have its contents, whatever else changed: many tools touch the
			// files they use.
			var sameSize bool
			if pi, ok := sv.prevIdx[n.path]; ok {
				pe, ps := &sv.prev.Manifest.Entries[pi], sv.prev.Stats[pi]
				if pe.Kind == KindFile && ps.Ino == n.ino && pe.Size == n.size && pe.Mtime == n.mtime && ps.Ctime == n.ctime && n.ctime < racy {
					e.Xattrs = pe.Xattrs
					e.Hash = pe.Hash
					sv.hashed[i] = true
					e.Extents = slices.Clone(pe.Extents)
					sv.stats.Unchanged++
					continue
				}
				sameSize = pe.Kind == KindFile && pe.Size == n.size
			}
			sv.stats.Changed++
			needXattrs = append(needXattrs, i)
			switch {
			case n.size == 0:
			case n.size >= DedupMin || sameSize:
				sv.toHash = append(sv.toHash, i)
			default:
				sv.toPack = append(sv.toPack, i)
			}
		}
	}
	// The extended attributes of what could have changed.
	err := forEach(ctx, len(needXattrs), sv.opts.Workers, func(_ context.Context, k int) error {
		i := needXattrs[k]
		x, err := readXattrs(abs(sv.root, sv.entries[i].Path))
		sv.entries[i].Xattrs = x
		return err
	})
	if err != nil {
		return err
	}
	return sv.hash(ctx)
}

// hash reads the changed files that may have contents the copy holds already:
// those of DedupMin bytes or more, and those that have the size they had. A
// file that has the contents it had keeps its extents, and one that has the
// contents of another file takes that file's. The others are packed.
func (sv *saver) hash(ctx context.Context) error {
	t0 := time.Now()
	defer func() { sv.stats.Hash = time.Since(t0) }()
	var hashed atomic.Int64
	bufs := sync.Pool{New: func() any { b := make([]byte, 1<<20); return &b }}
	err := forEach(ctx, len(sv.toHash), sv.opts.Reads, func(ctx context.Context, k int) error {
		e := &sv.entries[sv.toHash[k]]
		bp := bufs.Get().(*[]byte)
		defer bufs.Put(bp)
		sum, err := sv.hashFile(ctx, abs(sv.root, e.Path), e.Size, *bp)
		if err != nil {
			return err
		}
		e.Hash = sum
		sv.hashed[sv.toHash[k]] = true
		hashed.Add(e.Size)
		if sv.opts.Progress != nil {
			sv.opts.Progress.HashedBytes.Add(e.Size)
		}
		return nil
	})
	sv.stats.HashedBytes = hashed.Load()
	if err != nil {
		return err
	}

	type key struct {
		hash [16]byte
		size int64
	}
	known := map[key][]Extent{}
	if sv.prev != nil {
		for i := range sv.prev.Manifest.Entries {
			pe := &sv.prev.Manifest.Entries[i]
			if pe.Kind == KindFile && pe.Size > 0 {
				if _, ok := known[key{pe.Hash, pe.Size}]; !ok {
					known[key{pe.Hash, pe.Size}] = pe.Extents
				}
			}
		}
	}
	owners := map[key]int{}
	sv.waiters = map[int][]int{}
	for _, i := range sv.toHash {
		e := &sv.entries[i]
		k := key{e.Hash, e.Size}
		if pi, ok := sv.prevIdx[e.Path]; ok {
			if pe := &sv.prev.Manifest.Entries[pi]; pe.Kind == KindFile && pe.Size == e.Size && pe.Hash == e.Hash {
				e.Extents = slices.Clone(pe.Extents)
				sv.stats.Touched++
				continue
			}
		}
		switch owner, ok := owners[k]; {
		case ok:
			sv.waiters[owner] = append(sv.waiters[owner], i)
			sv.stats.Deduped++
		case known[k] != nil:
			e.Extents = slices.Clone(known[k])
			sv.stats.Deduped++
		default:
			owners[k] = i
			sv.toPack = append(sv.toPack, i)
		}
	}
	slices.Sort(sv.toPack)
	return nil
}

// hashFile reads the file, of size bytes, a buffer at a time, and returns its
// hash. It stops between two reads once ctx has ended, so that a save that is
// cancelled, or one of whose files failed, does not read the big files it is
// hashing to the end.
func (sv *saver) hashFile(ctx context.Context, path string, size int64, buf []byte) ([16]byte, error) {
	var sum [16]byte
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return sum, fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()
	h := xxh3.New128()
	var n int64
	for {
		if err := ctx.Err(); err != nil {
			return sum, context.Cause(ctx)
		}
		if sv.opts.hashHook != nil {
			sv.opts.hashHook(ctx, path)
		}
		m, err := f.Read(buf)
		_, _ = h.Write(buf[:m])
		n += int64(m)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return sum, fmt.Errorf("read %s: %w", path, err)
		}
	}
	if n != size {
		return sum, fmt.Errorf("%s changed while it was read: it has %d bytes, and it had %d", path, n, size)
	}
	return h.Sum128().Bytes(), nil
}

// forEach calls fn for each index below n, workers at once, and stops at the
// first error. fn gets the context of the group, which ends when the first
// error comes, or ctx ends. Once that context has ended forEach starts no
// more goroutines, and runs no call that has not begun, and it returns the
// cause of the end if no call failed. A pass of hundreds of thousands of
// calls, as a fill makes of its directories, would otherwise be held until
// its producer had gone through the rest of them.
func forEach(ctx context.Context, n, workers int, fn func(ctx context.Context, i int) error) error {
	eg, ctx := errgroup.WithContext(ctx)
	eg.SetLimit(max(workers, 1))
	var cut error
	for i := range n {
		if ctx.Err() != nil {
			cut = context.Cause(ctx)
			break
		}
		eg.Go(func() error {
			// The producer may have waited for a worker while the context
			// ended, and fn may not look at the context.
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			return fn(ctx, i)
		})
	}
	// Wait ends the group's context, so the cause is taken before it.
	if err := eg.Wait(); err != nil {
		return err
	}
	return cut
}

// seg is a stretch of a file, to go in a pack: a chunk of a changed file, or
// the extent of a copy's object that the save packs again.
type seg struct {
	entry int
	off   int64
	n     uint32
	// chunk is the index in the entry's extents, for a changed file's.
	chunk int
	// sum says the entry has no hash yet: the file is in this one segment, and
	// the pack sets its hash from what it reads.
	sum bool
	// old is the extent this replaces, when rewrite.
	old     Extent
	rewrite bool
	// ext is where the pack put it.
	ext Extent
}

type packPlan struct {
	first, end int // the segs
	raw        int
}

type packed struct {
	comp []byte
	raw  int
	sum  [32]byte
}

//nolint:gocyclo // builds the new manifest in steps that each use the one before, from the kept objects to the write
func (sv *saver) finish(ctx context.Context) (*Saved, error) {
	var prevM *Manifest
	if sv.prev != nil {
		prevM = sv.prev.Manifest
	}

	// What of the copy before is still live, and which of its objects to
	// keep: an object is kept when it is mostly live.
	var (
		keepObject []bool
		keepPack   []bool
		rewritten  map[Extent]bool
		srcs       []seg
	)
	if prevM != nil {
		keepObject, keepPack, rewritten, srcs = sv.planKeep(prevM)
	}

	// The segments to pack: the changed files' chunks, and the live extents of
	// the objects that aren't kept, in the order of the files they are in.
	segs := srcs
	for _, i := range sv.toPack {
		e := &sv.entries[i]
		chunks := 0
		for off := int64(0); off < e.Size; off += PackRawMax {
			// A file the hash pass did not read is smaller than DedupMin, so
			// it is a single segment.
			segs = append(segs, seg{entry: i, off: off, n: uint32(min(PackRawMax, e.Size-off)), chunk: chunks, sum: !sv.hashed[i]})
			chunks++
		}
	}
	slices.SortStableFunc(segs, func(a, b seg) int {
		if a.entry != b.entry {
			return a.entry - b.entry
		}
		if a.off != b.off {
			if a.off < b.off {
				return -1
			}
			return 1
		}
		return 0
	})
	plans := planPacks(segs)

	// The kept objects and packs come first in the new manifest.
	m := &Manifest{Name: sv.opts.Name}
	var oldObj, oldPack []int
	if prevM != nil {
		oldObj = make([]int, len(prevM.Objects))
		for i, o := range prevM.Objects {
			oldObj[i] = -1
			if keepObject[i] {
				oldObj[i] = len(m.Objects)
				m.Objects = append(m.Objects, o)
			}
		}
		oldPack = make([]int, len(prevM.Packs))
		for i, p := range prevM.Packs {
			oldPack[i] = -1
			if keepPack[i] {
				oldPack[i] = len(m.Packs)
				p.Object = uint32(oldObj[p.Object])
				m.Packs = append(m.Packs, p)
			}
		}
		for i := range prevM.Objects {
			if !keepObject[i] {
				sv.stats.Dropped++
			}
		}
	}
	packBase, objBase := len(m.Packs), len(m.Objects)

	t0 := time.Now()
	newPacks, newObjs, err := sv.pack(ctx, segs, plans, packBase, objBase)
	sv.stats.Pack = time.Since(t0)
	if err != nil {
		return nil, err
	}
	// An object the save made is the same as one the copy has when the bytes
	// are: it names that one, and is not new.
	have := map[digest.Digest]int{}
	for i, o := range m.Objects {
		have[o.Digest] = i
	}
	objAt := make([]int, len(newObjs))
	var fresh []NewObject
	for i, o := range newObjs {
		j, ok := have[o.Digest]
		if !ok {
			j = len(m.Objects)
			have[o.Digest] = j
			m.Objects = append(m.Objects, o.Object)
			fresh = append(fresh, o)
		}
		objAt[i] = j
	}
	newObjs = fresh
	for _, p := range newPacks {
		p.Object = uint32(objAt[int(p.Object)-objBase])
		m.Packs = append(m.Packs, p)
	}
	sv.stats.NewPacks, sv.stats.NewObjects = len(newPacks), len(newObjs)
	for _, p := range newPacks {
		sv.stats.PackedBytes += p.Size
		sv.stats.PackedRawBytes += p.Raw
	}

	// The extents of the entries: the old ones where their packs are now, the
	// new ones where the save put them.
	rewrittenTo := map[Extent]Extent{}
	for i := range segs {
		if segs[i].rewrite {
			rewrittenTo[segs[i].old] = segs[i].ext
		}
	}
	for i := range sv.entries {
		xs := sv.entries[i].Extents
		for j, x := range xs {
			if rewritten[x] {
				xs[j] = rewrittenTo[x]
				continue
			}
			if oldPack[x.Pack] < 0 {
				return nil, fmt.Errorf("volume copy of %s: the packs of %s were dropped while a file still has them", sv.opts.Name, sv.entries[i].Path)
			}
			xs[j].Pack = uint32(oldPack[x.Pack])
		}
	}
	for i := range segs {
		if s := &segs[i]; !s.rewrite {
			e := &sv.entries[s.entry]
			if e.Extents == nil {
				e.Extents = make([]Extent, (e.Size+PackRawMax-1)/PackRawMax)
			}
			e.Extents[s.chunk] = s.ext
		}
	}
	for owner, ws := range sv.waiters {
		for _, w := range ws {
			sv.entries[w].Extents = slices.Clone(sv.entries[owner].Extents)
		}
	}
	m.Entries = sv.entries

	body := m.Marshal()
	dgst := digest.FromBytes(body)
	st := &State{Manifest: m, ManifestDigest: dgst, Stats: sv.fstats, Dev: sv.dev, ScanStart: sv.scanStart}
	res := &Saved{State: st, Stats: sv.stats}
	res.Objects = append(res.Objects, Object{Digest: dgst, Size: int64(len(body))})
	res.Objects = append(res.Objects, m.Objects...)
	if sv.prev != nil && sv.prev.ManifestDigest == dgst {
		res.Unchanged = true
		sv.cleanup()
		return res, nil
	}
	path := filepath.Join(sv.opts.Dir, dgst.Encoded())
	if err := os.WriteFile(path, body, 0o600); err != nil {
		return nil, fmt.Errorf("write the manifest of a volume copy: %w", err)
	}
	sv.written = append(sv.written, path)
	res.New = append(res.New, NewObject{Object: Object{Digest: dgst, Size: int64(len(body))}, Path: path})
	res.New = append(res.New, newObjs...)
	return res, nil
}

// cleanup removes the objects a save wrote.
func (sv *saver) cleanup() {
	for _, p := range sv.written {
		os.Remove(p)
	}
	sv.written = nil
}

// planKeep decides which objects and packs of the copy before this one keeps.
// It returns, for each object and pack, whether it stays; the extents of the
// objects that don't, which are live, as segments to pack again, and a set of
// them.
func (sv *saver) planKeep(prev *Manifest) (keepObject, keepPack []bool, rewritten map[Extent]bool, srcs []seg) {
	// The live bytes of each pack: its distinct extents that a file has.
	liveRaw := make([]int64, len(prev.Packs))
	seen := map[Extent]struct{}{}
	for i := range sv.entries {
		for _, x := range sv.entries[i].Extents {
			if _, ok := seen[x]; !ok {
				seen[x] = struct{}{}
				liveRaw[x.Pack] += int64(x.Len)
			}
		}
	}
	// An object's live bytes, as the share of each pack's compressed bytes that
	// is live.
	live := make([]int64, len(prev.Objects))
	for i, p := range prev.Packs {
		if liveRaw[i] > 0 {
			live[p.Object] += p.Size * liveRaw[i] / max(p.Raw, 1)
		}
	}
	keepObject = make([]bool, len(prev.Objects))
	var small []int
	for i, o := range prev.Objects {
		dead := o.Size - live[i]
		keepObject[i] = live[i] > 0 && dead*DeadDenominator <= o.Size*DeadNumerator
		if keepObject[i] && o.Size < sv.opts.smallObject {
			small = append(small, i)
		}
	}
	if len(small) > MaxSmallObjects {
		for _, i := range small {
			keepObject[i] = false
		}
	}
	keepPack = make([]bool, len(prev.Packs))
	for i, p := range prev.Packs {
		keepPack[i] = keepObject[p.Object] && liveRaw[i] > 0
	}

	rewritten = map[Extent]bool{}
	for i := range sv.entries {
		off := int64(0)
		for _, x := range sv.entries[i].Extents {
			if !keepPack[x.Pack] && !rewritten[x] {
				rewritten[x] = true
				srcs = append(srcs, seg{entry: i, off: off, n: x.Len, rewrite: true, old: x})
			}
			off += int64(x.Len)
		}
	}
	return keepObject, keepPack, rewritten, srcs
}

// planPacks groups the segments, in order, in packs of up to PackRawMax bytes.
func planPacks(segs []seg) []packPlan {
	var plans []packPlan
	cur := packPlan{}
	for i := range segs {
		n := int(segs[i].n)
		if cur.end > cur.first && cur.raw+n > PackRawMax {
			plans = append(plans, cur)
			cur = packPlan{first: cur.end, end: cur.end}
		}
		cur.end = i + 1
		cur.raw += n
	}
	if cur.end > cur.first {
		plans = append(plans, cur)
	}
	return plans
}

// readTask is the read of one segment of a pack, from its file into the buffer
// of the pack.
type readTask struct {
	path string
	off  int64
	buf  []byte
	pack *packReads
}

// packReads says how many reads of a pack are left, and closes done when none
// is. A read that fails sets err.
type packReads struct {
	left atomic.Int32
	done chan struct{}
	err  atomic.Pointer[error]
}

func (p *packReads) finish(err error) {
	if err != nil {
		p.err.CompareAndSwap(nil, &err)
	}
	if p.left.Add(-1) == 0 {
		close(p.done)
	}
}

// pack reads the segments' bytes from the volume's files, compresses them in
// packs as planned, and writes the packs, in order, into objects of up to
// ObjectMax. packBase and objBase are the numbers the first new pack and the
// first new object have in the manifest.
//
// The reads run ahead of the compression, so that the disk has many reads
// queued while the workers compress. A dispatcher takes a buffer for each pack,
// in order, and queues the reads of the pack's segments for Reads readers. A
// worker takes the next pack, waits until its reads are done, compresses it and
// gives the buffer back. The buffers are the window of packs that are read
// ahead; the dispatcher waits when they are all taken.
//
// When the save is cancelled, or a step fails, each goroutine stops at its next
// step, and pack returns once all of them have: a reader finishes the read it
// is in, and reads nothing more.
func (sv *saver) pack(ctx context.Context, segs []seg, plans []packPlan, packBase, objBase int) ([]Pack, []NewObject, error) {
	if len(plans) == 0 {
		return nil, nil, nil
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	eg, ectx := errgroup.WithContext(ctx)
	workers := min(sv.opts.Workers, len(plans))
	pk := &packer{
		sv: sv, ctx: ectx, cancel: cancel, segs: segs, plans: plans, packBase: packBase,
		results: make([]chan packed, len(plans)),
		reads:   make([]packReads, len(plans)),
		bufs:    make([][]byte, len(plans)),
		tasks:   make(chan readTask, 4*sv.opts.Reads),
		outs:    make(chan []byte, 2*workers),
	}
	for i, p := range plans {
		pk.results[i] = make(chan packed, 1)
		pk.reads[i].done = make(chan struct{})
		pk.reads[i].left.Store(int32(p.end - p.first))
	}
	// The buffers are nil until the dispatcher allocates them, so that a save of
	// few packs holds few.
	window := sv.opts.Window
	if window <= 0 {
		window = max(DefaultWindow, 2*workers)
	}
	pk.free = make(chan []byte, min(window, len(plans)))
	for range cap(pk.free) {
		pk.free <- nil
	}
	for range cap(pk.outs) {
		pk.outs <- nil
	}

	eg.Go(pk.dispatch)
	for range min(sv.opts.Reads, len(segs)) {
		eg.Go(pk.read)
	}
	for range workers {
		eg.Go(pk.compress)
	}
	w := &objectWriter{dir: sv.opts.Dir, max: sv.opts.objectMax}
	var packs []Pack
	eg.Go(func() error {
		for i := range plans {
			var r packed
			select {
			case r = <-pk.results[i]:
			case <-ectx.Done():
				return context.Cause(ectx)
			}
			obj, off, err := w.add(r.comp)
			if err != nil {
				return err
			}
			packs = append(packs, Pack{Object: uint32(objBase + obj), Off: off, Size: int64(len(r.comp)), Raw: int64(r.raw), Sum: r.sum})
			if sv.opts.outHook != nil {
				sv.opts.outHook(r.comp)
			}
			// It never waits: no more buffers are made than there is room for.
			pk.outs <- r.comp[:0]
		}
		return w.finish()
	})
	err := eg.Wait()
	sv.written = append(sv.written, w.paths()...)
	if err != nil {
		return nil, nil, err
	}
	return packs, w.out, nil
}

// packer is one run of pack. ctx ends when the save is cancelled or a step
// fails, and cancel ends it with a cause.
type packer struct {
	sv       *saver
	ctx      context.Context
	cancel   context.CancelCauseFunc
	segs     []seg
	plans    []packPlan
	packBase int

	// results[i] is plan i's pack, and reads[i] says how far its reads are.
	results []chan packed
	reads   []packReads
	// bufs[i] is the buffer plan i is read into, from the dispatcher to the
	// worker that compresses the plan. free holds the buffers that are not in
	// use, and the ones not yet allocated as nil.
	bufs [][]byte
	free chan []byte
	// tasks are the reads queued for the readers. outs holds the buffers that
	// the workers compress packs into and that are not in use, and the ones not
	// yet made as nil. A worker takes one before it takes a plan, and the writer
	// gives it back once it has written the pack, so no more than 2*workers
	// packs wait to be written, and the save makes no more buffers than that.
	tasks chan readTask
	outs  chan []byte
	next  atomic.Int64
}

// dispatch takes a buffer for each plan, in order, and queues the reads of its
// segments. It ends the queue when it has queued all of them, or when it stops.
func (pk *packer) dispatch() error {
	defer close(pk.tasks)
	for i, p := range pk.plans {
		var buf []byte
		select {
		case buf = <-pk.free:
		case <-pk.ctx.Done():
			return context.Cause(pk.ctx)
		}
		if buf == nil {
			buf = make([]byte, 0, PackRawMax)
		}
		pk.bufs[i] = buf[:p.raw]
		pos := 0
		for j := p.first; j < p.end; j++ {
			s := &pk.segs[j]
			s.ext = Extent{Pack: uint32(pk.packBase + i), Off: uint32(pos), Len: s.n}
			t := readTask{path: pk.sv.entries[s.entry].Path, off: s.off, buf: pk.bufs[i][pos : pos+int(s.n)], pack: &pk.reads[i]}
			select {
			case pk.tasks <- t:
			case <-pk.ctx.Done():
				return context.Cause(pk.ctx)
			}
			pos += int(s.n)
		}
	}
	return nil
}

// read does the queued reads. After the save stops it does none, but still
// counts each as done.
func (pk *packer) read() error {
	for t := range pk.tasks {
		err := pk.ctx.Err()
		if err == nil {
			if pk.sv.opts.readHook != nil {
				pk.sv.opts.readHook(t.path)
			}
			if err = readSeg(pk.sv.root, t.path, t.off, t.buf); err != nil {
				pk.cancel(err)
			}
		} else {
			err = context.Cause(pk.ctx)
		}
		t.pack.finish(err)
	}
	return nil
}

// compress takes plans, in order, as they are read, and compresses them.
func (pk *packer) compress() error {
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(pk.sv.opts.Level)),
		zstd.WithEncoderConcurrency(1), zstd.WithEncoderCRC(false))
	if err != nil {
		return err
	}
	defer enc.Close()
	for {
		var out []byte
		select {
		case out = <-pk.outs:
		case <-pk.ctx.Done():
			return context.Cause(pk.ctx)
		}
		i := int(pk.next.Add(1) - 1)
		if i >= len(pk.plans) {
			pk.outs <- out
			return nil
		}
		select {
		case <-pk.reads[i].done:
		case <-pk.ctx.Done():
			return context.Cause(pk.ctx)
		}
		if e := pk.reads[i].err.Load(); e != nil {
			return *e
		}
		p, raw := pk.plans[i], pk.bufs[i]
		for j := p.first; j < p.end; j++ {
			if s := &pk.segs[j]; s.sum {
				pk.sv.entries[s.entry].Hash = xxh3.Hash128(raw[s.ext.Off : s.ext.Off+s.ext.Len]).Bytes()
			}
		}
		// EncodeAll appends to the buffer, which grows when this pack
		// compresses to more than the ones before it, and the writer keeps it
		// at that size.
		comp := enc.EncodeAll(raw, out)
		if pg := pk.sv.opts.Progress; pg != nil {
			pg.PackedRawBytes.Add(int64(len(raw)))
			pg.PackedBytes.Add(int64(len(comp)))
		}
		n := len(raw)
		pk.bufs[i] = nil
		pk.free <- raw[:0]
		pk.results[i] <- packed{comp: comp, raw: n, sum: sha256.Sum256(comp)}
	}
}

// readSeg reads len(buf) bytes of the file at off.
func readSeg(root, path string, off int64, buf []byte) error {
	fd, err := unix.Open(abs(root, path), unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer unix.Close(fd)
	for done := 0; done < len(buf); {
		n, err := unix.Pread(fd, buf[done:], off+int64(done))
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return fmt.Errorf("read %s: %w", path, err)
		}
		if n == 0 {
			return fmt.Errorf("%s changed while it was read: it ends at %d, and the save needs %d", path, off+int64(done), off+int64(len(buf)))
		}
		done += n
	}
	return nil
}

// objectWriter appends packs to objects, one after another, and starts a new
// object once one has ObjectMax bytes.
type objectWriter struct {
	dir  string
	max  int64
	f    *os.File
	h    hash.Hash
	size int64
	out  []NewObject
	tmps []string
}

// add appends a pack, and returns the index of its object among the objects
// this writer makes, and its offset in it.
func (w *objectWriter) add(pack []byte) (obj int, off int64, _ error) {
	if w.f != nil && w.size >= w.max {
		if err := w.finish(); err != nil {
			return 0, 0, err
		}
	}
	if w.f == nil {
		f, err := os.CreateTemp(w.dir, "object-*")
		if err != nil {
			return 0, 0, fmt.Errorf("create an object of a volume copy: %w", err)
		}
		w.f, w.h, w.size = f, sha256.New(), 0
		w.tmps = append(w.tmps, f.Name())
	}
	off = w.size
	if _, err := w.f.Write(pack); err != nil {
		return 0, 0, fmt.Errorf("write an object of a volume copy: %w", err)
	}
	w.h.Write(pack)
	w.size += int64(len(pack))
	return len(w.out), off, nil
}

// finish ends the object being written, and names its file by its digest.
func (w *objectWriter) finish() error {
	if w.f == nil {
		return nil
	}
	tmp := w.f.Name()
	err := w.f.Close()
	w.f = nil
	if err != nil {
		return fmt.Errorf("write an object of a volume copy: %w", err)
	}
	dgst := digest.NewDigestFromBytes(digest.SHA256, w.h.Sum(nil))
	path := filepath.Join(w.dir, dgst.Encoded())
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("name an object of a volume copy: %w", err)
	}
	w.tmps[len(w.tmps)-1] = path
	w.out = append(w.out, NewObject{Object: Object{Digest: dgst, Size: w.size}, Path: path})
	return nil
}

// paths returns the files the writer made, finished or not.
func (w *objectWriter) paths() []string {
	if w.f != nil {
		w.f.Close()
		w.f = nil
	}
	return w.tmps
}
