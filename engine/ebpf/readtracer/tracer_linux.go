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
	"os"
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

// Load loads and attaches the programs, which are kprobes. A kprobe program
// runs with preemption disabled. An fentry program doesn't, and the kernel
// guards it against running inside itself with a flag for each program and
// CPU: when a task is preempted inside the program, the flag stays set until
// the task runs again, and the program is skipped for every task that enters it
// on that CPU meanwhile. A kernel that preempts tasks inside kernel code does
// that often under load, and since the skips of the whole machine count against
// every open observation (see misses), a large share of them came out
// incomplete.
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
	t, err := load()
	if err != nil {
		return nil, err
	}
	t.marker = ".dagger-observed-" + hex.EncodeToString(nonce) + "-"
	t.live = map[uint64]*observation{}
	// Without the count of the runs a program skipped, a missed read would go
	// unnoticed.
	if _, err := t.misses(); err != nil {
		t.Close()
		return nil, err
	}
	release, preemption, from, param := kernelFacts()
	logged := []any{"kernel", release, "preemption", preemption, "preemptionFrom", from}
	if param != "" {
		logged = append(logged, "preemptParam", param)
	}
	slog.Info("readtracer: loaded", logged...)
	go t.read()
	return t, nil
}

// kernelFacts reads what the kernel is and how it preempts: its release, the
// preemption kernelPreemption found and where it read that, and the preempt=
// parameter of its command line, if it has one.
func kernelFacts() (release, preemption, from, param string) {
	release = kernelRelease()
	preemption, from = kernelPreemption()
	if cmdline, err := os.ReadFile("/proc/cmdline"); err == nil {
		param = preemptParam(string(cmdline))
	}
	return release, preemption, from, param
}

// currentKernel describes the kernel as it is when it is asked, because the
// mode of a kernel built with PREEMPT_DYNAMIC can change while the engine
// runs, and an error must not give the mode of the engine's start for the
// mode of the failure.
func currentKernel() string {
	return describeKernel(kernelFacts())
}

// kernelRelease is the kernel's release, as uname -r says it.
func kernelRelease() string {
	release, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(release))
}

// kernelPreemption says how the kernel preempts a task that runs kernel code,
// and where it read that. It is logged because the skipped events that
// observations counted (see misses) came only from kernels that preempt such
// tasks. The mode in force is in debugfs, where that is mounted; the flags in
// the kernel's version string name only the build's.
func kernelPreemption() (model, from string) {
	const debugfs = "/sys/kernel/debug/sched/preempt"
	if modes, err := os.ReadFile(debugfs); err == nil {
		if model := preemptionInForce(string(modes)); model != "" {
			return model, debugfs
		}
	}
	version, _ := os.ReadFile("/proc/sys/kernel/version")
	return preemptionOfBuild(string(version)), "uname -v"
}

// describeKernel says what the kernel is and how it preempts, in the words of
// an error: the release, the preemption that kernelPreemption found and where
// it read that, and the preempt= parameter of the kernel's command line, if it
// has one. A reader of a trace needs it where the engine's log, with the same
// facts, isn't.
func describeKernel(release, preemption, from, param string) string {
	described := fmt.Sprintf("kernel %s, preemption %s (from %s)", release, preemption, from)
	if param != "" {
		described += ", preempt=" + param + " on its command line"
	}
	return described
}

// withKernel adds to an incomplete observation's error the kernel it happened
// on, as describe says it when the error is made, since whether a kernel
// preempts inside kernel code decides whether the programs can skip events.
// Other errors are left as they are, and describe is not asked for them.
func withKernel(err error, describe func() string) error {
	if !errors.Is(err, observer.ErrIncomplete) {
		return err
	}
	return fmt.Errorf("%w; %s", err, describe())
}

// preemptParam is the value of the preempt= parameter on the kernel's command
// line, which sets the mode a kernel built with PREEMPT_DYNAMIC boots in. It is
// "" when there is none. It is logged because debugfs, where the mode in force
// is, is often not mounted where the engine runs, and the flags of the build
// don't give the mode.
func preemptParam(cmdline string) string {
	var value string
	for _, field := range strings.Fields(cmdline) {
		if v, ok := strings.CutPrefix(field, "preempt="); ok {
			value = v
		}
	}
	return value
}

// preemptionInForce reads the modes of a kernel built with PREEMPT_DYNAMIC,
// which lists them and puts the one in force in parentheses: "none (voluntary)
// full". It returns "" for anything else.
func preemptionInForce(modes string) string {
	start := strings.IndexByte(modes, '(')
	end := strings.IndexByte(modes, ')')
	if start < 0 || end < start {
		return ""
	}
	return modes[start+1 : end]
}

// preemptionOfBuild reads the PREEMPT flags in the kernel's version string, as
// in "#1 SMP PREEMPT_DYNAMIC Debian 6.12.121-1". A build without one is
// non-preemptible or voluntary, which the string doesn't tell apart, and with
// PREEMPT_DYNAMIC the mode is set when the kernel boots. An empty string, which
// is what an unreadable file gives, says nothing, so the mode is unknown.
func preemptionOfBuild(version string) string {
	if strings.TrimSpace(version) == "" {
		return "unknown"
	}
	var flags []string
	for _, field := range strings.Fields(version) {
		if strings.HasPrefix(field, "PREEMPT") {
			flags = append(flags, field)
		}
	}
	switch {
	case len(flags) == 0:
		return "none or voluntary (no PREEMPT flag)"
	case slices.Contains(flags, "PREEMPT_DYNAMIC"):
		return strings.Join(flags, " ") + " (the mode is set at boot)"
	}
	return strings.Join(flags, " ")
}

// load attaches the programs.
func load() (_ *Tracer, rerr error) {
	spec, err := loadReadtracer()
	if err != nil {
		return nil, fmt.Errorf("load spec: %w", err)
	}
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
		attached, err := link.Kprobe(spec.Programs[name].AttachTo, prog, nil)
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

// misses counts, for each program, the events the kernel skipped it for. It
// skips a kprobe program for an event that arrives while its CPU is already
// running a program of a trace event.
func (t *Tracer) misses() (map[string]uint64, error) {
	counts := make(map[string]uint64, len(t.coll.Programs))
	for name, prog := range t.coll.Programs {
		stats, err := prog.Stats()
		if err != nil {
			return nil, fmt.Errorf("statistics of %s: %w", name, err)
		}
		counts[name] = stats.RecursionMisses
	}
	return counts, nil
}

// missedSince says how many events each program skipped since before: "" when
// none.
func missedSince(before, now map[string]uint64) string {
	var parts []string
	for _, name := range slices.Sorted(maps.Keys(now)) {
		if skipped := now[name] - before[name]; skipped != 0 {
			parts = append(parts, fmt.Sprintf("%s %d", name, skipped))
		}
	}
	return strings.Join(parts, ", ")
}

type observation struct {
	t      *Tracer
	id     uint64
	dev    uint32
	root   string
	marker string
	misses map[string]uint64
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

// skipped says which programs skipped events of the machine since the
// observation began, and how many each: "" when none did.
func (o *observation) skipped() (string, error) {
	misses, err := o.t.misses()
	if err != nil {
		return "", err
	}
	return missedSince(o.misses, misses), nil
}

// notDrained is the error for an observation of root whose events didn't all
// arrive in time. The lookup of the end marker, if a program skipped it, leaves
// no other trace, so the error lists the programs that skipped events, as
// missedSince does, when any did.
func notDrained(root, skipped string) error {
	if skipped == "" {
		return fmt.Errorf("%w: events of %s didn't drain", observer.ErrIncomplete, root)
	}
	return fmt.Errorf("%w: events of %s didn't drain, and programs skipped events of the machine meanwhile: %s", observer.ErrIncomplete, root, skipped)
}

// checkLost fails with ErrIncomplete if a program marked the observation lost,
// which it does when it can't report a read or the mount's directory is renamed.
func (o *observation) checkLost() error {
	var value observationValue
	if err := o.t.coll.Maps["observations"].Lookup(o.dev, &value); err != nil {
		return fmt.Errorf("%w: lost flag of %s: %w", observer.ErrIncomplete, o.root, err)
	}
	if value.Lost != 0 {
		return fmt.Errorf("%w: a program marked the observation of %s lost", observer.ErrIncomplete, o.root)
	}
	return nil
}

// Stop ends the observation. It looks up a name of its own in the mount: the
// ring buffer keeps events in order, so once that lookup's event is read,
// every event before it is too.
func (o *observation) Stop(ctx context.Context) (_ observer.Reads, rerr error) {
	// It runs last, so it names the kernel in whichever error ends Stop.
	defer func() { rerr = withKernel(rerr, currentKernel) }()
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
			if err := o.checkLost(); err != nil {
				return observer.Reads{}, err
			}
		case <-timeout:
			// The marker's lookup, skipped, ends here too.
			skipped, _ := o.skipped()
			return observer.Reads{}, notDrained(o.root, skipped)
		case <-ctx.Done():
			return observer.Reads{}, context.Cause(ctx)
		}
	}

	if err := o.checkLost(); err != nil {
		return observer.Reads{}, err
	}
	skipped, err := o.skipped()
	if err != nil {
		return observer.Reads{}, fmt.Errorf("%w: %w", observer.ErrIncomplete, err)
	}
	if skipped != "" {
		return observer.Reads{}, fmt.Errorf("%w: programs skipped events of the machine while %s was observed: %s", observer.ErrIncomplete, o.root, skipped)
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
