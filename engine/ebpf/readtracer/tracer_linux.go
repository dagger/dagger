//go:build linux && (amd64 || arm64)

// Package readtracer records with eBPF what is read of overlay filesystems
// (observer.Observer). Each observed overlay has to be freshly mounted: its
// dentry cache then holds nothing, so every name read of it is looked up once,
// where a program sees it.
package readtracer

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/btf"
	"github.com/cilium/ebpf/link"
	"github.com/cilium/ebpf/ringbuf"
	"golang.org/x/sys/unix"

	"github.com/dagger/dagger/engine/ebpf/internal/ebpfutil"
	"github.com/dagger/dagger/engine/observer"
	"github.com/dagger/dagger/engine/slog"
)

//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -cc clang -cflags "-O2 -g -Wall -Werror -D__TARGET_ARCH_x86 -I../bpf" -target amd64 readtracer ./bpf/readtracer.bpf.c
//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -cc clang -cflags "-O2 -g -Wall -Werror -D__TARGET_ARCH_arm64 -I../bpf" -target arm64 readtracer ./bpf/readtracer.bpf.c

const (
	// maxPaths bounds what one observation records.
	maxPaths = 10_000
	// drainTimeout bounds how long Stop waits for the events before it.
	drainTimeout = 30 * time.Second

	eventHeaderBytes = 16
	kindList         = 1
)

// observationValue is struct observation of the program's map.
type observationValue struct {
	ID   uint64
	Lost uint32
	_    uint32
}

// Tracer is the loaded programs, shared by every observation.
type Tracer struct {
	coll   *ebpf.Collection
	links  []link.Link
	reader *ringbuf.Reader
	// marker begins the names Stop looks up, which no process can guess.
	marker string

	mu     sync.Mutex
	lastID uint64
	live   map[uint64]*observation
}

var _ observer.Observer = (*Tracer)(nil)

// Load loads and attaches the programs, with fentry where the kernel can and
// kprobes elsewhere.
func Load() (*Tracer, error) {
	if err := ebpfutil.Prepare(); err != nil {
		return nil, err
	}
	// Loading reads the kernel's type information, which the library then keeps,
	// about 12 MB. Nothing here reads it again.
	defer btf.FlushKernelSpec()
	nonce := make([]byte, 8)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	t, fentryErr := load("fentry_")
	if fentryErr != nil {
		var kprobeErr error
		t, kprobeErr = load("kprobe_")
		if kprobeErr != nil {
			return nil, errors.Join(fentryErr, kprobeErr)
		}
		slog.Debug("readtracer: using kprobes", "fentryError", fentryErr)
	}
	t.marker = ".dagger-observed-" + hex.EncodeToString(nonce) + "-"
	t.live = map[uint64]*observation{}
	// Without the count of the runs a program skipped, a missed read would go
	// unnoticed.
	if _, err := t.misses(); err != nil {
		t.Close()
		return nil, err
	}
	go t.read()
	return t, nil
}

// load attaches the programs whose names begin with prefix.
func load(prefix string) (_ *Tracer, rerr error) {
	spec, err := loadReadtracer()
	if err != nil {
		return nil, fmt.Errorf("load spec: %w", err)
	}
	maps.DeleteFunc(spec.Programs, func(name string, _ *ebpf.ProgramSpec) bool {
		return !strings.HasPrefix(name, prefix)
	})
	coll, err := ebpf.NewCollection(spec)
	if err != nil {
		return nil, ebpfutil.WrapVerifierError(err, "load programs")
	}
	t := &Tracer{coll: coll}
	defer func() {
		if rerr != nil {
			t.Close()
		}
	}()
	for name, prog := range coll.Programs {
		var attached link.Link
		if prog.Type() == ebpf.Kprobe {
			attached, err = link.Kprobe(spec.Programs[name].AttachTo, prog, nil)
		} else {
			attached, err = link.AttachTracing(link.TracingOptions{Program: prog})
		}
		if err != nil {
			return nil, fmt.Errorf("attach %s: %w", name, err)
		}
		t.links = append(t.links, attached)
	}
	t.reader, err = ringbuf.NewReader(coll.Maps["events"])
	if err != nil {
		return nil, fmt.Errorf("open ring buffer: %w", err)
	}
	return t, nil
}

// Close detaches the programs.
func (t *Tracer) Close() error {
	var errs []error
	if t.reader != nil {
		errs = append(errs, t.reader.Close())
	}
	for _, attached := range t.links {
		errs = append(errs, attached.Close())
	}
	t.coll.Close()
	return errors.Join(errs...)
}

// misses counts the events the kernel ran no program for, as when one program
// would have run inside itself on a CPU.
func (t *Tracer) misses() (uint64, error) {
	var total uint64
	for name, prog := range t.coll.Programs {
		stats, err := prog.Stats()
		if err != nil {
			return 0, fmt.Errorf("statistics of %s: %w", name, err)
		}
		total += stats.RecursionMisses
	}
	return total, nil
}

type observation struct {
	t      *Tracer
	id     uint64
	dev    uint32
	root   string
	marker string
	misses uint64
	// drained is closed once the marker's event is read.
	drained chan struct{}

	mu       sync.Mutex
	looked   map[string]struct{}
	listed   map[string]struct{}
	overflow bool
}

// Observe records what is read of the overlay mounted at root.
func (t *Tracer) Observe(root string) (observer.Observation, error) {
	var fs unix.Statfs_t
	if err := unix.Statfs(root, &fs); err != nil {
		return nil, fmt.Errorf("statfs %s: %w", root, err)
	}
	if fs.Type != unix.OVERLAYFS_SUPER_MAGIC {
		return nil, fmt.Errorf("%s is not an overlay", root)
	}
	var st unix.Stat_t
	if err := unix.Stat(root, &st); err != nil {
		return nil, fmt.Errorf("stat %s: %w", root, err)
	}
	misses, err := t.misses()
	if err != nil {
		return nil, err
	}

	t.mu.Lock()
	t.lastID++
	o := &observation{
		t:    t,
		id:   t.lastID,
		root: root,
		// The kernel's own encoding of a device number.
		dev:     unix.Major(st.Dev)<<20 | unix.Minor(st.Dev),
		marker:  fmt.Sprintf("%s%d", t.marker, t.lastID),
		misses:  misses,
		drained: make(chan struct{}),
		looked:  map[string]struct{}{},
		listed:  map[string]struct{}{},
	}
	t.live[o.id] = o
	t.mu.Unlock()

	// A filesystem already observed is refused: two recordings would each
	// miss what the other got.
	if err := t.coll.Maps["observations"].Update(o.dev, observationValue{ID: o.id}, ebpf.UpdateNoExist); err != nil {
		o.forget()
		return nil, fmt.Errorf("observe %s: %w", root, err)
	}
	return o, nil
}

func (o *observation) forget() {
	o.t.mu.Lock()
	defer o.t.mu.Unlock()
	delete(o.t.live, o.id)
}

func (o *observation) lost() (bool, error) {
	var value observationValue
	if err := o.t.coll.Maps["observations"].Lookup(o.dev, &value); err != nil {
		return false, err
	}
	return value.Lost != 0, nil
}

// Stop ends the observation. It looks up a name of its own in the mount: the
// ring buffer keeps events in order, so once that lookup's event is read,
// every event before it is too.
func (o *observation) Stop(ctx context.Context) (_ observer.Reads, rerr error) {
	defer o.forget()
	defer func() {
		if err := o.t.coll.Maps["observations"].Delete(o.dev); err != nil {
			rerr = errors.Join(rerr, fmt.Errorf("stop observing %s: %w", o.root, err))
		}
	}()

	var st unix.Stat_t
	switch err := unix.Lstat(filepath.Join(o.root, o.marker), &st); {
	case err == nil:
		return observer.Reads{}, fmt.Errorf("%w: %s holds the end marker %s", observer.ErrIncomplete, o.root, o.marker)
	case !errors.Is(err, unix.ENOENT):
		return observer.Reads{}, fmt.Errorf("%w: end of %s: %w", observer.ErrIncomplete, o.root, err)
	}
	timeout := time.After(drainTimeout)
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for drained := false; !drained; {
		select {
		case <-o.drained:
			drained = true
		case <-poll.C:
			// A marker whose event was dropped never arrives.
			if lost, err := o.lost(); err != nil || lost {
				return observer.Reads{}, errors.Join(observer.ErrIncomplete, err)
			}
		case <-timeout:
			return observer.Reads{}, fmt.Errorf("%w: events of %s didn't drain", observer.ErrIncomplete, o.root)
		case <-ctx.Done():
			return observer.Reads{}, context.Cause(ctx)
		}
	}

	lost, err := o.lost()
	if err != nil || lost {
		return observer.Reads{}, errors.Join(observer.ErrIncomplete, err)
	}
	misses, err := o.t.misses()
	if err != nil || misses != o.misses {
		return observer.Reads{}, errors.Join(observer.ErrIncomplete, err)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.overflow {
		return observer.Reads{}, fmt.Errorf("%w: more than %d paths of %s", observer.ErrIncomplete, maxPaths, o.root)
	}
	return observer.Reads{
		Looked: slices.Sorted(maps.Keys(o.looked)),
		Listed: slices.Sorted(maps.Keys(o.listed)),
	}, nil
}

func (t *Tracer) read() {
	var record ringbuf.Record
	for {
		if err := t.reader.ReadInto(&record); err != nil {
			if errors.Is(err, ringbuf.ErrClosed) || errors.Is(err, io.EOF) {
				return
			}
			slog.Warn("readtracer: read event", "error", err)
			continue
		}
		t.handle(record.RawSample)
	}
}

func (t *Tracer) handle(raw []byte) {
	if len(raw) < eventHeaderBytes {
		return
	}
	id := binary.NativeEndian.Uint64(raw)
	kind := binary.NativeEndian.Uint32(raw[8:])
	n := int(binary.NativeEndian.Uint32(raw[12:]))
	if n > len(raw)-eventHeaderBytes {
		return
	}
	t.mu.Lock()
	o := t.live[id]
	t.mu.Unlock()
	if o == nil {
		return
	}
	o.record(kind, eventPath(raw[eventHeaderBytes:eventHeaderBytes+n]))
}

// eventPath joins an event's names, which come the last first.
func eventPath(names []byte) string {
	parts := strings.Split(strings.TrimSuffix(string(names), "\x00"), "\x00")
	slices.Reverse(parts)
	return path.Join(".", path.Join(parts...))
}

func (o *observation) record(kind uint32, p string) {
	if path.Base(p) == o.marker {
		close(o.drained)
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	paths := o.looked
	if kind == kindList {
		paths = o.listed
	}
	if _, ok := paths[p]; !ok && len(o.looked)+len(o.listed) >= maxPaths {
		o.overflow = true
		return
	}
	paths[p] = struct{}{}
}
