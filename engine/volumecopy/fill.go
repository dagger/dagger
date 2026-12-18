package volumecopy

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/klauspost/compress/zstd"
	"github.com/opencontainers/go-digest"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"
	"golang.org/x/sys/unix"
)

// Fetcher reads the bytes of a copy's objects.
type Fetcher interface {
	// Fetch fills p with the bytes of obj that start at off, or returns an
	// error. It stops when ctx ends.
	Fetch(ctx context.Context, obj Object, off int64, p []byte) error
}

const (
	// DefaultConnections is how many objects' ranges a pool downloads at once.
	// The packs are about a megabyte, so a download is mostly the store's
	// latency before its first byte, and many at once keep the link busy.
	DefaultConnections = 64
	// DefaultInFlight is the most packed bytes a pool holds that are
	// downloaded and not yet unpacked, or are being downloaded. Each pack is
	// downloaded into a buffer of its own size, so these are the bytes the pool
	// holds for its packs, and it keeps no buffer for the packs after them. The
	// zstd decoder a worker unpacks a pack with may still point into it until
	// the pool drops the decoder (scratch).
	DefaultInFlight = 128 << 20
	// DefaultIdle is how long a fill may go without receiving a pack.
	DefaultIdle = time.Minute

	fetchAttempts = 3
)

// PoolOptions configures a Pool. Zero values mean the defaults.
type PoolOptions struct {
	Connections int
	Workers     int
	InFlight    int64
	Idle        time.Duration
}

// Pool is the downloads, the workers and the memory that all the fills of an
// engine share, so that five fills at once take no more of them than one.
type Pool struct {
	conns     *semaphore.Weighted
	workers   *semaphore.Weighted
	budget    *semaphore.Weighted
	budgetMax int64
	idle      time.Duration
	nworkers  int
	// start is the instant the fills measure their idle time from, on the
	// monotonic clock.
	start   time.Time
	scratch sync.Pool
	// writeHook is called by a worker with the path of each file of a pack,
	// before it writes it; a test sets it to stop a fill while it writes.
	writeHook func(path string)
}

// NewPool returns a pool.
func NewPool(opts PoolOptions) *Pool {
	if opts.Connections <= 0 {
		opts.Connections = DefaultConnections
	}
	if opts.Workers <= 0 {
		opts.Workers = runtime.NumCPU()
	}
	if opts.InFlight <= 0 {
		opts.InFlight = DefaultInFlight
	}
	if opts.Idle <= 0 {
		opts.Idle = DefaultIdle
	}
	return &Pool{
		conns:     semaphore.NewWeighted(int64(opts.Connections)),
		workers:   semaphore.NewWeighted(int64(opts.Workers)),
		budget:    semaphore.NewWeighted(opts.InFlight),
		budgetMax: opts.InFlight,
		idle:      opts.Idle,
		nworkers:  opts.Workers,
		start:     time.Now(),
	}
}

// charge is what a pack of size bytes takes of the pool's budget while it is
// held: its size, which is the size of the buffer it is downloaded into. A
// pack larger than the budget is charged all of it and goes once nothing else
// is held.
func (p *Pool) charge(size int64) int64 {
	return min(size, p.budgetMax)
}

// scratch is what a worker unpacks with.
type scratch struct {
	dec *zstd.Decoder
	raw []byte
}

// FillStats says what a fill did.
type FillStats struct {
	Entries, Files, Packs int
	ManifestBytes         int64
	PackedBytes, RawBytes int64
	// XattrErrors counts the extended attributes that could not be set.
	XattrErrors int64
	// The time each stage took: the manifest's download, the directories and
	// the files made empty, the packs, and what is done last.
	ManifestTime, DirsTime, PacksTime, FinishTime time.Duration
	// Merged counts the copies after the first that were merged into it, and
	// Merge says what they added (FillMerged).
	Merged int
	Merge  MergeStats
}

// Filled is a fill's result.
type Filled struct {
	// State is what a save of the filled volume builds on.
	State *State
	Stats FillStats
	// Unmerged says why each copy after the first that was left out of the
	// merge was, by its place in the copies given to FillMerged: its manifest
	// could not be read.
	Unmerged map[int]error
}

var errIdle = errors.New("fill of a volume stalled")

// Fill fills the empty directory root, which exists, with the files of the
// copy that objects name: its manifest first, then the data objects. It
// returns once every file is there, with its owner, mode, times and extended
// attributes. It fails if no pack arrives for the pool's idle time.
func (p *Pool) Fill(ctx context.Context, f Fetcher, objects []Object, root string) (*Filled, error) {
	return p.FillMerged(ctx, f, [][]Object{objects}, root)
}

// FillMerged fills root from the first copy, as Fill does, with the files of
// each of the other copies whose paths the volume lacks (Merge). The manifests
// are merged first and the volume is filled once, so that the state the fill
// returns, which the next save builds on, names the objects of all the copies.
// A copy after the first whose manifest cannot be read is left out, and
// reported in the result.
func (p *Pool) FillMerged(ctx context.Context, f Fetcher, copies [][]Object, root string) (*Filled, error) {
	if len(copies) == 0 || len(copies[0]) == 0 {
		return nil, errors.New("fill a volume: the copy has no manifest")
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	fl := &fill{p: p, f: f, root: root, cancel: cancel, umask: currentUmask(), uid: uint32(os.Getuid()), gid: uint32(os.Getgid())}
	fl.touch()
	stop := fl.watch(ctx)
	defer stop()
	res, err := fl.run(ctx, copies)
	if err != nil {
		if cause := context.Cause(ctx); errors.Is(cause, errIdle) {
			return nil, cause
		}
		return nil, err
	}
	return res, nil
}

type fill struct {
	p      *Pool
	f      Fetcher
	root   string
	rootfd int
	umask  uint32
	uid    uint32
	gid    uint32
	m      *Manifest
	fstats []FileStat
	cancel context.CancelCauseFunc
	// last is when the fill last made progress, as the time since the pool's
	// start. busy counts what the fill is doing that holds a connection, a
	// worker or a file system call, and not what it waits to start for.
	last        atomic.Int64
	busy        atomic.Int32
	packed, raw atomic.Int64
	files       atomic.Int64
	xattrErrs   atomic.Int64
}

func (fl *fill) touch() { fl.last.Store(int64(time.Since(fl.p.start))) }

// begin and end bracket a piece of work the fill is doing: a download, the
// writing of a pack, a step of finishing the files. The fill is idle only
// while it works and makes no progress; a fill that waits for the pool's
// connections or memory, behind the fills that have them, is not idle.
func (fl *fill) begin() {
	fl.touch()
	fl.busy.Add(1)
}

func (fl *fill) end() {
	fl.touch()
	fl.busy.Add(-1)
}

// watch fails the fill when it is working and has made no progress for the
// pool's idle time.
func (fl *fill) watch(ctx context.Context) (stop func()) {
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(max(fl.p.idle/4, time.Millisecond))
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-t.C:
				if fl.busy.Load() > 0 && int64(time.Since(fl.p.start))-fl.last.Load() > int64(fl.p.idle) {
					fl.cancel(fmt.Errorf("%w: no progress for %s", errIdle, fl.p.idle))
					return
				}
			}
		}
	}()
	return func() { close(done) }
}

// currentUmask reads this process's umask, which new files' modes are
// reduced by.
func currentUmask() uint32 {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0o777
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "Umask:"); ok {
			if n, err := strconv.ParseUint(strings.TrimSpace(v), 8, 32); err == nil {
				return uint32(n)
			}
		}
	}
	return 0o777
}

func (fl *fill) run(ctx context.Context, copies [][]Object) (*Filled, error) {
	var stats FillStats
	t0 := time.Now()

	// The manifests, at once. A copy after the first that fails to download
	// or to parse is left out: it adds files, and a volume without them is as
	// the first copy left it.
	manifests := make([]*Manifest, len(copies))
	failures := make([]error, len(copies))
	// A manifest's fetch counts as work once it has its connection, as the
	// fetch of a pack does, and not while it waits for one. The first copy's
	// failure ends the fetches of the others.
	eg, egCtx := errgroup.WithContext(ctx)
	eg.SetLimit(max(2*fl.p.nworkers, 1))
	for i := range copies {
		eg.Go(func() error {
			m, err := fl.manifest(egCtx, copies[i])
			if err != nil && i > 0 && egCtx.Err() == nil {
				failures[i] = err
				return nil
			}
			manifests[i] = m
			return err
		})
	}
	if err := eg.Wait(); err != nil {
		return nil, err
	}
	m, mo := manifests[0], copies[0][0]
	stats.ManifestBytes = mo.Size
	var unmerged map[int]error
	var others []*Manifest
	for i := 1; i < len(copies); i++ {
		if failures[i] != nil {
			if unmerged == nil {
				unmerged = map[int]error{}
			}
			unmerged[i] = failures[i]
			continue
		}
		others = append(others, manifests[i])
		stats.ManifestBytes += copies[i][0].Size
	}
	manifestDigest := mo.Digest
	if len(others) > 0 {
		// No object holds the merged manifest.
		m, stats.Merge = Merge(m, others...)
		stats.Merged = len(others)
		manifestDigest = ""
	}
	fl.m = m
	fl.fstats = make([]FileStat, len(m.Entries))
	stats.Entries, stats.Packs = len(m.Entries), len(m.Packs)
	stats.ManifestTime = time.Since(t0)

	rootfd, err := unix.Open(fl.root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", fl.root, err)
	}
	defer unix.Close(rootfd)
	fl.rootfd = rootfd
	var rst unix.Stat_t
	if err := unix.Fstat(rootfd, &rst); err != nil {
		return nil, fmt.Errorf("stat %s: %w", fl.root, err)
	}

	// The directories, and the files that are not written by one worker with
	// one write.
	t0 = time.Now()
	if err := fl.makeDirs(ctx); err != nil {
		return nil, err
	}
	if err := fl.precreate(ctx); err != nil {
		return nil, err
	}
	stats.DirsTime = time.Since(t0)

	// The packs.
	t0 = time.Now()
	if err := fl.unpackAll(ctx); err != nil {
		return nil, err
	}
	stats.PacksTime = time.Since(t0)

	// What can only be done once every file is there.
	t0 = time.Now()
	if err := fl.finish(ctx); err != nil {
		return nil, err
	}
	stats.FinishTime = time.Since(t0)

	stats.Files = int(fl.files.Load())
	stats.PackedBytes, stats.RawBytes = fl.packed.Load(), fl.raw.Load()
	stats.XattrErrors = fl.xattrErrs.Load()
	// The state says every file is as the fill left it, and none is racy: the
	// clock that stamps changes is past all of the files' change times, so a
	// write after this has another one, and the next save reads only the files
	// whose stat differs.
	var latest int64
	for _, st := range fl.fstats {
		latest = max(latest, st.Ctime)
	}
	st := &State{Manifest: m, ManifestDigest: manifestDigest, Stats: fl.fstats, Dev: uint64(rst.Dev), ScanStart: fileClockAfter(latest) + racyWindow} //nolint:unconvert // types differ by platform
	return &Filled{State: st, Stats: stats, Unmerged: unmerged}, nil
}

// manifest downloads and parses the manifest of a copy, and checks that the
// copy has the objects it names.
func (fl *fill) manifest(ctx context.Context, objects []Object) (*Manifest, error) {
	if len(objects) == 0 {
		return nil, errors.New("fill a volume: the copy has no manifest")
	}
	mo := objects[0]
	if mo.Size <= 0 || mo.Size > maxManifest {
		return nil, fmt.Errorf("fill a volume: its manifest has %d bytes", mo.Size)
	}
	body := make([]byte, mo.Size)
	if err := fl.p.conns.Acquire(ctx, 1); err != nil {
		return nil, context.Cause(ctx)
	}
	fl.begin()
	err := fl.fetch(ctx, mo, 0, body, func(b []byte) error {
		if got := digest.FromBytes(b); got != mo.Digest {
			return fmt.Errorf("the manifest's digest is %s, and not %s", got, mo.Digest)
		}
		return nil
	})
	fl.end()
	fl.p.conns.Release(1)
	if err != nil {
		return nil, err
	}
	m, err := ParseManifest(body)
	if err != nil {
		return nil, err
	}
	have := map[digest.Digest]Object{}
	for _, o := range objects[1:] {
		have[o.Digest] = o
	}
	for _, o := range m.Objects {
		if h, ok := have[o.Digest]; !ok || h.Size != o.Size {
			return nil, fmt.Errorf("fill a volume: its manifest names the object %s, which the copy does not have", o.Digest)
		}
	}
	return m, nil
}

// fetch reads a range of an object, and checks it with verify, trying again a
// few times.
func (fl *fill) fetch(ctx context.Context, obj Object, off int64, buf []byte, verify func([]byte) error) error {
	var err error
	for attempt := 0; attempt < fetchAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(time.Duration(attempt) * 250 * time.Millisecond):
			case <-ctx.Done():
				return context.Cause(ctx)
			}
		}
		if err = fl.f.Fetch(ctx, obj, off, buf); err == nil {
			err = verify(buf)
		}
		if err == nil {
			fl.touch()
			return nil
		}
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
	}
	return fmt.Errorf("fetch %d bytes at %d of object %s: %w", len(buf), off, obj.Digest, err)
}

// parallel calls fn for each index below n, as many at once as the pool has
// workers, twice over: these are mostly waits for the file system.
func (fl *fill) parallel(ctx context.Context, n int, fn func(i int) error) error {
	return forEach(ctx, n, 2*fl.p.nworkers, func(_ context.Context, i int) error {
		fl.begin()
		defer fl.end()
		return fn(i)
	})
}

// fileClockAfter waits until the kernel's clock for the times of files is past
// t, and returns its time then. That clock ticks every few milliseconds, so
// a file written after t can have the time it had.
func fileClockAfter(t int64) int64 {
	deadline := time.Now().Add(100 * time.Millisecond)
	for {
		var ts unix.Timespec
		if err := unix.ClockGettime(unix.CLOCK_REALTIME_COARSE, &ts); err != nil {
			return max(time.Now().UnixNano(), t+1)
		}
		if now := ts.Nano(); now > t || time.Now().After(deadline) {
			return max(now, t+1)
		}
		time.Sleep(time.Millisecond)
	}
}

func depthOf(p string) int { return strings.Count(p, "/") }

func (fl *fill) makeDirs(ctx context.Context) error {
	byDepth := map[int][]int{}
	maxDepth := 0
	for i := range fl.m.Entries {
		if e := &fl.m.Entries[i]; e.Kind == KindDir && e.Path != "" {
			d := depthOf(e.Path)
			byDepth[d] = append(byDepth[d], i)
			maxDepth = max(maxDepth, d)
		}
	}
	for d := 0; d <= maxDepth; d++ {
		idx := byDepth[d]
		err := fl.parallel(ctx, len(idx), func(k int) error {
			path := fl.m.Entries[idx[k]].Path
			// Owned by this process and open to it until the end, so the files
			// can be written whatever the mode of their directory is.
			if err := unix.Mkdirat(fl.rootfd, path, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
				return fmt.Errorf("make directory %s: %w", path, err)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// precreate makes the empty files, finished, and the files of more than one
// extent, empty and at their size: the workers that write their extents each
// write at an offset.
func (fl *fill) precreate(ctx context.Context) error {
	var idx []int
	for i := range fl.m.Entries {
		if e := &fl.m.Entries[i]; e.Kind == KindFile && len(e.Extents) != 1 {
			idx = append(idx, i)
		}
	}
	return fl.parallel(ctx, len(idx), func(k int) error {
		i := idx[k]
		e := &fl.m.Entries[i]
		if len(e.Extents) == 0 {
			mode, force := creationMode(e)
			fd, err := unix.Openat(fl.rootfd, e.Path, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, mode)
			if err != nil {
				return fmt.Errorf("create %s: %w", e.Path, err)
			}
			defer unix.Close(fd)
			fl.files.Add(1)
			return fl.finishFile(fd, i, force)
		}
		fd, err := unix.Openat(fl.rootfd, e.Path, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
		if err != nil {
			return fmt.Errorf("create %s: %w", e.Path, err)
		}
		defer unix.Close(fd)
		if err := unix.Ftruncate(fd, e.Size); err != nil {
			return fmt.Errorf("size %s: %w", e.Path, err)
		}
		return nil
	})
}

// A ref is an extent of a file that lies in a pack.
type ref struct {
	entry int32
	// off is where the extent starts in the file.
	off int64
	ext int32
}

func (fl *fill) unpackAll(ctx context.Context) error {
	m := fl.m
	refs := make([][]ref, len(m.Packs))
	for i := range m.Entries {
		e := &m.Entries[i]
		if e.Kind != KindFile {
			continue
		}
		off := int64(0)
		for j, x := range e.Extents {
			refs[x.Pack] = append(refs[x.Pack], ref{entry: int32(i), off: off, ext: int32(j)})
			off += int64(x.Len)
		}
	}
	eg, ectx := errgroup.WithContext(ctx)
	var loopErr error
	for i := range m.Packs {
		if len(refs[i]) == 0 {
			continue
		}
		size := fl.p.charge(m.Packs[i].Size)
		if err := fl.p.budget.Acquire(ectx, size); err != nil {
			loopErr = context.Cause(ectx)
			break
		}
		if err := fl.p.conns.Acquire(ectx, 1); err != nil {
			fl.p.budget.Release(size)
			loopErr = context.Cause(ectx)
			break
		}
		eg.Go(func() error {
			defer fl.p.budget.Release(size)
			return fl.unpackOne(ectx, i, refs[i])
		})
	}
	err := eg.Wait()
	if err == nil {
		err = loopErr
	}
	return err
}

// unpackOne downloads a pack, and writes what is in it.
func (fl *fill) unpackOne(ctx context.Context, i int, refs []ref) error {
	pk := fl.m.Packs[i]
	obj := fl.m.Objects[pk.Object]
	// The pack's size is in the manifest, so its buffer is made to it: what
	// the fill holds for the pack is what it charged, and nothing is kept
	// for another pack.
	comp := make([]byte, pk.Size)
	fl.begin()
	err := fl.fetch(ctx, obj, pk.Off, comp, func(b []byte) error {
		if sha256.Sum256(b) != pk.Sum {
			return errors.New("the pack's digest is not the manifest's")
		}
		return nil
	})
	fl.end()
	fl.p.conns.Release(1)
	if err != nil {
		return err
	}
	if err := fl.p.workers.Acquire(ctx, 1); err != nil {
		return context.Cause(ctx)
	}
	defer fl.p.workers.Release(1)
	fl.begin()
	defer fl.end()

	sc, _ := fl.p.scratch.Get().(*scratch)
	if sc == nil {
		dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(4*PackRawMax))
		if err != nil {
			return err
		}
		sc = &scratch{dec: dec, raw: make([]byte, 0, PackRawMax)}
	}
	defer fl.p.scratch.Put(sc)
	raw, err := sc.dec.DecodeAll(comp, sc.raw[:0])
	if err != nil {
		return fmt.Errorf("decompress pack %d: %w", i, err)
	}
	sc.raw = raw[:0]
	if int64(len(raw)) != pk.Raw {
		return fmt.Errorf("pack %d has %d bytes, and the manifest says %d", i, len(raw), pk.Raw)
	}
	fl.packed.Add(pk.Size)
	fl.raw.Add(pk.Raw)
	return fl.write(ctx, raw, refs)
}

// write writes the extents of a pack that refs name, which are in raw. It
// stops before the next file once ctx has ended: a pack of a Go build cache
// holds hundreds of files, and a stop of the engine would otherwise wait for
// the worker to write all of them. The file it is writing is written.
func (fl *fill) write(ctx context.Context, raw []byte, refs []ref) error {
	dirfd, dir := -1, ""
	defer func() {
		if dirfd >= 0 {
			unix.Close(dirfd)
		}
	}()
	for _, r := range refs {
		if err := ctx.Err(); err != nil {
			return context.Cause(ctx)
		}
		e := &fl.m.Entries[r.entry]
		if fl.p.writeHook != nil {
			fl.p.writeHook(e.Path)
		}
		x := e.Extents[r.ext]
		data := raw[x.Off : x.Off+x.Len]
		d, base := "", e.Path
		if i := strings.LastIndexByte(e.Path, '/'); i >= 0 {
			d, base = e.Path[:i], e.Path[i+1:]
		}
		fd := fl.rootfd
		if d != "" {
			if dirfd < 0 || d != dir {
				if dirfd >= 0 {
					unix.Close(dirfd)
					dirfd = -1
				}
				var err error
				dirfd, err = unix.Openat(fl.rootfd, d, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
				if err != nil {
					return fmt.Errorf("open directory %s: %w", d, err)
				}
				dir = strings.Clone(d)
			}
			fd = dirfd
		}
		if len(e.Extents) == 1 {
			mode, force := creationMode(e)
			f, err := unix.Openat(fd, base, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, mode)
			if err != nil {
				return fmt.Errorf("create %s: %w", e.Path, err)
			}
			if err := writeAll(f, data); err != nil {
				unix.Close(f)
				return fmt.Errorf("write %s: %w", e.Path, err)
			}
			err = fl.finishFile(f, int(r.entry), force)
			unix.Close(f)
			if err != nil {
				return err
			}
			fl.files.Add(1)
			continue
		}
		f, err := unix.Openat(fd, base, unix.O_WRONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return fmt.Errorf("open %s: %w", e.Path, err)
		}
		err = pwriteAll(f, data, r.off)
		unix.Close(f)
		if err != nil {
			return fmt.Errorf("write %s: %w", e.Path, err)
		}
	}
	return nil
}

// creationMode is the mode to create a file with, and whether finishFile has
// to set the mode afterwards. A file that its owner can't write is made
// writable first when it has extended attributes, because setting a user
// attribute needs the permission to write.
func creationMode(e *Entry) (mode uint32, force bool) {
	if len(e.Xattrs) > 0 && e.Mode&0o200 == 0 {
		return 0o600, true
	}
	return e.Mode, false
}

func writeAll(fd int, data []byte) error {
	for done := 0; done < len(data); {
		n, err := unix.Write(fd, data[done:])
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		done += n
	}
	return nil
}

func pwriteAll(fd int, data []byte, off int64) error {
	for done := 0; done < len(data); {
		n, err := unix.Pwrite(fd, data[done:], off+int64(done))
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		done += n
	}
	return nil
}

// finishFile gives a file its owner, mode, extended attributes and time, as
// the last things done to it, and records its inode and change time. forceMode
// sets the mode even when creating the file would have: the file was made with
// another.
func (fl *fill) finishFile(fd, i int, forceMode bool) error {
	e := &fl.m.Entries[i]
	if e.UID != fl.uid || e.GID != fl.gid {
		// Before the mode: changing the owner clears setuid and setgid.
		if err := unix.Fchown(fd, int(e.UID), int(e.GID)); err != nil {
			return fmt.Errorf("change the owner of %s: %w", e.Path, err)
		}
	}
	// Before the mode: a file that its owner can't write can't take an
	// attribute.
	for _, x := range e.Xattrs {
		if err := unix.Fsetxattr(fd, x.Name, x.Value, 0); err != nil {
			fl.xattrErrs.Add(1)
		}
	}
	if forceMode || e.Mode&fl.umask != 0 || e.Mode&0o7000 != 0 {
		if err := unix.Fchmod(fd, e.Mode); err != nil {
			return fmt.Errorf("change the mode of %s: %w", e.Path, err)
		}
	}
	if err := futimens(fd, e.Mtime); err != nil {
		return fmt.Errorf("set the time of %s: %w", e.Path, err)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf("stat %s: %w", e.Path, err)
	}
	fl.fstats[i] = FileStat{Ino: st.Ino, Ctime: st.Ctim.Nano()}
	return nil
}

func futimens(fd int, mtime int64) error {
	ts := [2]unix.Timespec{{Nsec: unix.UTIME_OMIT}, unix.NsecToTimespec(mtime)}
	_, _, e := unix.Syscall6(unix.SYS_UTIMENSAT, uintptr(fd), 0, uintptr(unsafe.Pointer(&ts[0])), 0, 0, 0)
	if e != 0 {
		return e
	}
	return nil
}

// finish does what needs every file to be there: finishes the files of more
// than one extent, makes the hard links and the symbolic links, and gives the
// directories their owners, modes, attributes and times, the deepest first.
func (fl *fill) finish(ctx context.Context) error {
	m := fl.m
	var chunked, symlinks, hardlinks []int
	byDepth := map[int][]int{}
	maxDepth := 0
	for i := range m.Entries {
		e := &m.Entries[i]
		switch e.Kind {
		case KindFile:
			if len(e.Extents) > 1 {
				chunked = append(chunked, i)
			}
		case KindSymlink:
			symlinks = append(symlinks, i)
		case KindHardlink:
			hardlinks = append(hardlinks, i)
		case KindDir:
			d := 0
			if e.Path != "" {
				d = depthOf(e.Path) + 1
			}
			byDepth[d] = append(byDepth[d], i)
			maxDepth = max(maxDepth, d)
		}
	}
	err := fl.parallel(ctx, len(chunked), func(k int) error {
		i := chunked[k]
		fd, err := unix.Openat(fl.rootfd, m.Entries[i].Path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return fmt.Errorf("open %s: %w", m.Entries[i].Path, err)
		}
		defer unix.Close(fd)
		fl.files.Add(1)
		return fl.finishFile(fd, i, true)
	})
	if err != nil {
		return err
	}
	err = fl.parallel(ctx, len(hardlinks), func(k int) error {
		e := &m.Entries[hardlinks[k]]
		if err := unix.Linkat(fl.rootfd, e.Target, fl.rootfd, e.Path, 0); err != nil {
			return fmt.Errorf("make the hard link %s to %s: %w", e.Path, e.Target, err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	// A link changes its file's change time: record it again.
	targets := map[string]struct{}{}
	for _, i := range hardlinks {
		targets[m.Entries[i].Target] = struct{}{}
	}
	var tlist []string
	for t := range targets {
		tlist = append(tlist, t)
	}
	err = fl.parallel(ctx, len(tlist), func(k int) error {
		i, ok := slices.BinarySearchFunc(m.Entries, tlist[k], func(e Entry, p string) int { return strings.Compare(e.Path, p) })
		if !ok || m.Entries[i].Kind != KindFile {
			return fmt.Errorf("the hard link target %s is not a file of the copy", tlist[k])
		}
		var st unix.Stat_t
		if err := unix.Fstatat(fl.rootfd, tlist[k], &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return fmt.Errorf("stat %s: %w", tlist[k], err)
		}
		fl.fstats[i] = FileStat{Ino: st.Ino, Ctime: st.Ctim.Nano()}
		return nil
	})
	if err != nil {
		return err
	}
	err = fl.parallel(ctx, len(symlinks), func(k int) error {
		e := &m.Entries[symlinks[k]]
		if err := unix.Symlinkat(e.Target, fl.rootfd, e.Path); err != nil {
			return fmt.Errorf("make the symbolic link %s: %w", e.Path, err)
		}
		if e.UID != fl.uid || e.GID != fl.gid {
			if err := unix.Fchownat(fl.rootfd, e.Path, int(e.UID), int(e.GID), unix.AT_SYMLINK_NOFOLLOW); err != nil {
				return fmt.Errorf("change the owner of %s: %w", e.Path, err)
			}
		}
		fl.setXattrs(abs(fl.root, e.Path), e.Xattrs)
		ts := []unix.Timespec{{Nsec: unix.UTIME_OMIT}, unix.NsecToTimespec(e.Mtime)}
		if err := unix.UtimesNanoAt(fl.rootfd, e.Path, ts, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return fmt.Errorf("set the time of %s: %w", e.Path, err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for d := maxDepth; d >= 0; d-- {
		idx := byDepth[d]
		err := fl.parallel(ctx, len(idx), func(k int) error { return fl.finishDir(idx[k]) })
		if err != nil {
			return err
		}
	}
	return nil
}

func (fl *fill) finishDir(i int) error {
	e := &fl.m.Entries[i]
	fd := fl.rootfd
	if e.Path != "" {
		var err error
		fd, err = unix.Openat(fl.rootfd, e.Path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return fmt.Errorf("open directory %s: %w", e.Path, err)
		}
		defer unix.Close(fd)
	}
	if e.UID != fl.uid || e.GID != fl.gid {
		if err := unix.Fchown(fd, int(e.UID), int(e.GID)); err != nil {
			return fmt.Errorf("change the owner of directory %q: %w", e.Path, err)
		}
	}
	for _, x := range e.Xattrs {
		if err := unix.Fsetxattr(fd, x.Name, x.Value, 0); err != nil {
			fl.xattrErrs.Add(1)
		}
	}
	if err := unix.Fchmod(fd, e.Mode); err != nil {
		return fmt.Errorf("change the mode of directory %q: %w", e.Path, err)
	}
	if err := futimens(fd, e.Mtime); err != nil {
		return fmt.Errorf("set the time of directory %q: %w", e.Path, err)
	}
	return nil
}

// setXattrs sets the extended attributes of a path that is a symbolic link,
// which has no file descriptor to set them through.
func (fl *fill) setXattrs(path string, xs []Xattr) {
	for _, x := range xs {
		if err := unix.Lsetxattr(path, x.Name, x.Value, 0); err != nil {
			fl.xattrErrs.Add(1)
		}
	}
}
