package server

import (
	"context"
	"log/slog"
	"maps"
	"path/filepath"
	"runtime/debug"
	"slices"
	"time"

	"github.com/dagger/dagger/engine/engineutil/resources"
)

// An engine that stops logging for seconds says nothing about why. The stall
// detector is a goroutine that ticks every engineStallInterval, and when a
// tick comes more than engineStallLate late it logs one line, "engine stall",
// with how late it was, and what the engine's process, its cgroups and the
// host counted while it waited: CPU time, GC pauses, and the totals of time
// that tasks stalled for CPU, I/O and memory, with the limit, throttling and
// reclaim counters beside them. Each of those is the difference between two
// readings, one taken when the tick came late and a baseline taken before it,
// as the counters only grow; a size is its value now. The baseline is read
// every engineStallBaselineTicks ticks and after each line, so it was taken up
// to that many ticks before the stall began, and a growth covers since_ms,
// which is longer than late_ms.
//
// A late tick means the goroutine was not running when it should have been:
// the process was stopped, throttled or not given a CPU, its processors were
// all busy with other goroutines, or the detector itself was held up in a read
// or a log write. The line does not tell which. The growth of the process's CPU
// time over since_ms is evidence: little growth over a long since_ms points at
// a process that did not run, but a process that was busy before the stall
// began and stopped in it shows that earlier work too.

const (
	engineStallInterval      = 100 * time.Millisecond
	engineStallLate          = time.Second
	engineStallBaselineTicks = 10
)

// Where the stall line's readings come from: the engine's own cgroup, and the
// root of its cgroup namespace, which holds the whole container with what
// the engine runs. An engine that is the root of its namespace has just one,
// named stallScopeCgroup.
const (
	stallScopeProcess      = "process"
	stallScopeHost         = "host"
	stallScopeCgroup       = "cgroup"
	stallScopeEngineCgroup = "engine_cgroup"
	stallScopeNSCgroup     = "ns_cgroup"

	hostPressureDir = "/proc/pressure"
)

// stallReading is one reading of what the stall line reports, with the time
// it was taken. The names of counters and sizes are the scope's and the
// reading's, as in "engine_cgroup.mem_some_us". errs says why a scope's
// readings are missing or partial, by the scope.
type stallReading struct {
	at       time.Time
	counters map[string]int64
	sizes    map[string]int64
	errs     map[string]string
}

func newStallReading(at time.Time) stallReading {
	return stallReading{at: at, counters: map[string]int64{}, sizes: map[string]int64{}, errs: map[string]string{}}
}

func (r stallReading) add(scope string, counters, sizes map[string]int64, err error) {
	for name, v := range counters {
		r.counters[scope+"."+name] = v
	}
	for name, v := range sizes {
		r.sizes[scope+"."+name] = v
	}
	if err != nil {
		r.errs[scope] = err.Error()
	}
}

// stallSource reads a stallReading from the process, the host and the
// cgroups. Only the detector's goroutine calls it.
type stallSource struct {
	pressureDir string
	cgroups     []stallCgroup
	// cgroupErr is why there are no cgroups to read: the engine's own is
	// unknown, as with cgroup v1.
	cgroupErr error
	gc        debug.GCStats
}

type stallCgroup struct{ scope, dir string }

func newStallSource() *stallSource {
	return newStallSourceAt(hostPressureDir, defaultCgroupRoot, engineCgroupDir)
}

func newStallSourceAt(pressureDir, cgroupRoot string, engineDir func() (string, error)) *stallSource {
	s := &stallSource{pressureDir: pressureDir}
	dir, err := engineDir()
	switch {
	case err != nil:
		s.cgroupErr = err
	case filepath.Clean(dir) == filepath.Clean(cgroupRoot):
		s.cgroups = []stallCgroup{{stallScopeCgroup, dir}}
	default:
		s.cgroups = []stallCgroup{{stallScopeEngineCgroup, dir}, {stallScopeNSCgroup, cgroupRoot}}
	}
	return s
}

func (s *stallSource) read(at time.Time) stallReading {
	r := newStallReading(at)
	if cpu, ok := readProcessCPU(); ok {
		r.counters[stallScopeProcess+".cpu_us"] = cpu.CPUUserUS + cpu.CPUSystemUS
	}
	debug.ReadGCStats(&s.gc)
	r.counters[stallScopeProcess+".gc_count"] = s.gc.NumGC
	r.counters[stallScopeProcess+".gc_pause_us"] = s.gc.PauseTotal.Microseconds()

	counters, err := resources.ReadHostPressure(s.pressureDir)
	r.add(stallScopeHost, counters, nil, err)
	if s.cgroupErr != nil {
		r.errs[stallScopeCgroup] = s.cgroupErr.Error()
	}
	for _, cg := range s.cgroups {
		counters, sizes, err := resources.ReadCgroupStall(cg.dir)
		r.add(cg.scope, counters, sizes, err)
	}
	return r
}

// engineStall is what the stall line reports: how late the tick was, how old
// the baseline was, each counter's growth since the baseline, the sizes now,
// and why readings are missing. A counter that either reading lacks has no
// growth.
type engineStall struct {
	Late, Since time.Duration
	Deltas      map[string]int64
	Sizes       map[string]int64
	Errors      map[string]string
}

func newEngineStall(late time.Duration, baseline, now stallReading) engineStall {
	s := engineStall{
		Late:   late,
		Since:  now.at.Sub(baseline.at),
		Deltas: map[string]int64{},
		Sizes:  now.sizes,
		Errors: maps.Clone(now.errs),
	}
	for name, v := range now.counters {
		if before, ok := baseline.counters[name]; ok {
			s.Deltas[name] = v - before
		}
	}
	// a scope that failed at the baseline lacks its growth as well, and what
	// failed then is shown unless it is what fails now
	for scope, err := range baseline.errs {
		if now.errs[scope] != err {
			s.Errors[scope+"_at_baseline"] = err
		}
	}
	return s
}

// attrs lists the line's attributes: the lateness and age in milliseconds,
// then each growth, size and error, by name.
func (s engineStall) attrs() []any {
	args := []any{"late_ms", s.Late.Milliseconds(), "since_ms", s.Since.Milliseconds()}
	for _, name := range slices.Sorted(maps.Keys(s.Deltas)) {
		args = append(args, name, s.Deltas[name])
	}
	for _, name := range slices.Sorted(maps.Keys(s.Sizes)) {
		args = append(args, name, s.Sizes[name])
	}
	for _, scope := range slices.Sorted(maps.Keys(s.Errors)) {
		args = append(args, scope+"_error", s.Errors[scope])
	}
	return args
}

func logEngineStall(s engineStall) {
	slog.Info("engine stall", s.attrs()...)
}

// stallDetector ticks on ticks, and reports a tick that comes more than
// lateAfter later than every after the one before. A test supplies the ticks,
// the clock and the readings.
type stallDetector struct {
	every, lateAfter time.Duration
	baselineTicks    int
	ticks            <-chan time.Time
	now              func() time.Time
	read             func(at time.Time) stallReading
	report           func(engineStall)

	prev          time.Time
	baseline      stallReading
	sinceBaseline int
}

func (d *stallDetector) start() {
	d.prev = d.now()
	d.baseline, d.sinceBaseline = d.read(d.prev), 0
}

// step handles the tick that came at now.
func (d *stallDetector) step(now time.Time) {
	late := now.Sub(d.prev) - d.every
	d.prev = now
	if late > d.lateAfter {
		reading := d.read(now)
		d.report(newEngineStall(late, d.baseline, reading))
		d.baseline, d.sinceBaseline = reading, 0
		return
	}
	if d.sinceBaseline++; d.sinceBaseline >= d.baselineTicks {
		d.baseline, d.sinceBaseline = d.read(now), 0
	}
}

func (d *stallDetector) run(ctx context.Context) {
	d.start()
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.ticks:
			d.step(d.now())
		}
	}
}

// startEngineStall runs the stall detector until ctx ends, and returns a func
// that waits for it to stop.
func startEngineStall(ctx context.Context) (wait func()) {
	ticker := time.NewTicker(engineStallInterval)
	d := &stallDetector{
		every:         engineStallInterval,
		lateAfter:     engineStallLate,
		baselineTicks: engineStallBaselineTicks,
		ticks:         ticker.C,
		now:           time.Now,
		read:          newStallSource().read,
		report:        logEngineStall,
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer ticker.Stop()
		d.run(ctx)
	}()
	return func() { <-done }
}
