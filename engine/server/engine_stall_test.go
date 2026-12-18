package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// stallScript drives a stallDetector without a clock or ticker: its tests
// call step with the times of the ticks, and each reading is the next of
// readings. The detector's counters are made of one counter, "x", and one
// size, "s".
type stallScript struct {
	d        *stallDetector
	readings []stallReading
	reads    []time.Time
	reports  []engineStall
}

func newStallScript(start time.Time, readings ...stallReading) *stallScript {
	s := &stallScript{readings: readings}
	s.d = &stallDetector{
		every:         100 * time.Millisecond,
		lateAfter:     time.Second,
		baselineTicks: 10,
		now:           func() time.Time { return start },
		read: func(at time.Time) stallReading {
			s.reads = append(s.reads, at)
			r := s.readings[0]
			s.readings = s.readings[1:]
			r.at = at
			return r
		},
		report: func(st engineStall) { s.reports = append(s.reports, st) },
	}
	s.d.start()
	return s
}

func reading(x, size int64) stallReading {
	r := newStallReading(time.Time{})
	r.counters["x"], r.sizes["s"] = x, size
	return r
}

// A tick more than a second late logs one line, with how late it was, how old
// the baseline was, the growth of each counter since the baseline, and each
// size now. On-time ticks log nothing, and the baseline is read again every
// tenth tick and after each line, so that the growth is that of the stall.
func TestEngineStallReportsALateTick(t *testing.T) {
	t0 := time.Unix(1000, 0)
	tick := func(n int) time.Time { return t0.Add(time.Duration(n) * 100 * time.Millisecond) }
	s := newStallScript(t0,
		reading(100, 5), // the baseline at the start
		reading(150, 6), // the baseline of the tenth tick
		reading(400, 7), // the reading of the late tick
		reading(410, 8), // the baseline of the tenth tick after the line
	)

	for n := 1; n <= 10; n++ {
		s.d.step(tick(n))
	}
	require.Empty(t, s.reports, "ticks on time are not stalls")
	require.Equal(t, []time.Time{t0, tick(10)}, s.reads, "the baseline is read at the start and at the tenth tick")

	// 3 s late: the tick of 1.1 s comes at 4.1 s
	late := t0.Add(4100 * time.Millisecond)
	s.d.step(late)
	require.Equal(t, []engineStall{{
		Late:   3 * time.Second,
		Since:  3100 * time.Millisecond,
		Deltas: map[string]int64{"x": 250},
		Sizes:  map[string]int64{"s": 7},
		Errors: map[string]string{},
	}}, s.reports)
	require.Equal(t, []any{"late_ms", int64(3000), "since_ms", int64(3100), "x", int64(250), "s", int64(7)}, s.reports[0].attrs())

	// the line made its reading the baseline: ten more ticks, the last of
	// which reads a new one, and nothing is reported
	for n := 1; n <= 10; n++ {
		s.d.step(late.Add(time.Duration(n) * 100 * time.Millisecond))
	}
	require.Len(t, s.reports, 1)
	require.Equal(t, []time.Time{t0, tick(10), late, late.Add(time.Second)}, s.reads)
}

// A tick is a stall only when it is more than a second late.
func TestEngineStallThreshold(t *testing.T) {
	t0 := time.Unix(1000, 0)
	s := newStallScript(t0, reading(1, 1), reading(2, 2))

	// 1 s late exactly
	s.d.step(t0.Add(1100 * time.Millisecond))
	require.Empty(t, s.reports)

	// 1 ms more than 1 s late
	s.d.step(t0.Add(1100*time.Millisecond + 100*time.Millisecond + time.Second + time.Millisecond))
	require.Len(t, s.reports, 1)
	require.Equal(t, time.Second+time.Millisecond, s.reports[0].Late)
}

// A reading that is missing a source still logs the line. The counters that
// either reading lacks have no growth, and the errors say which sources
// failed, at the late reading and at the baseline: a scope that failed with
// one error then and another now shows both, and one that failed with the same
// error shows it once.
func TestEngineStallWithMissingReadings(t *testing.T) {
	t0 := time.Unix(1000, 0)

	baseline := newStallReading(time.Time{})
	baseline.counters["host.mem_some_us"] = 100
	baseline.counters["cgroup.mem_some_us"] = 10
	baseline.errs["cgroup"] = "cpu.pressure: no such file or directory"
	baseline.errs["engine_cgroup"] = "cpu.pressure: no such file or directory"
	baseline.errs["host"] = "io: no such file or directory"

	now := newStallReading(time.Time{})
	now.counters["host.mem_some_us"] = 350
	now.counters["cgroup.mem_some_us"] = 40
	now.counters["cgroup.cpu_some_us"] = 7
	now.errs["host"] = "io: no such file or directory"
	now.errs["engine_cgroup"] = "memory.events: no such file or directory"

	s := newStallScript(t0, baseline, now)
	s.d.step(t0.Add(5 * time.Second))
	require.Len(t, s.reports, 1)
	require.Equal(t, map[string]int64{"host.mem_some_us": 250, "cgroup.mem_some_us": 30}, s.reports[0].Deltas)
	require.Equal(t, []any{
		"late_ms", int64(4900), "since_ms", int64(5000),
		"cgroup.mem_some_us", int64(30), "host.mem_some_us", int64(250),
		"cgroup_at_baseline_error", "cpu.pressure: no such file or directory",
		"engine_cgroup_error", "memory.events: no such file or directory",
		"engine_cgroup_at_baseline_error", "cpu.pressure: no such file or directory",
		"host_error", "io: no such file or directory",
	}, s.reports[0].attrs())
}

// Run starts the detector, steps for each tick it receives with the clock at
// that moment, and stops when its context ends. The test runs in a synctest
// bubble, so a detector that stops too early, or that ignores its context,
// fails at once instead of waiting for the package's timeout.
func TestEngineStallRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t0 := time.Unix(1000, 0)
		// the readings of newStallScript's start, of run's own start, and of the
		// late tick
		s := newStallScript(t0, reading(1, 1), reading(2, 2), reading(9, 3))
		// the clock at run's start, at a tick on time, and at a tick 3 s late
		times := []time.Time{t0, t0.Add(100 * time.Millisecond), t0.Add(3200 * time.Millisecond)}
		ticks := make(chan time.Time)
		s.d.ticks = ticks
		s.d.now = func() time.Time {
			now := times[0]
			times = times[1:]
			return now
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.d.run(ctx)
		}()
		for range 2 {
			select {
			case ticks <- time.Time{}:
			case <-done:
				t.Fatal("run returned before it received its ticks")
			}
		}
		cancel()
		<-done

		require.Len(t, s.reports, 1)
		require.Equal(t, 3*time.Second, s.reports[0].Late)
		require.Equal(t, map[string]int64{"x": 7}, s.reports[0].Deltas)
	})
}

// The source reads the process, the host and the engine's cgroups: its own,
// and the root of its cgroup namespace. A cgroup file that is missing costs
// only its own readings, and an engine that has no cgroup of its own gets the
// process and the host.
func TestStallSource(t *testing.T) {
	write := func(dir, name, content string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	}
	host, root := t.TempDir(), t.TempDir()
	engine := filepath.Join(root, "engine")
	require.NoError(t, os.Mkdir(engine, 0o755))
	write(host, "cpu", "some avg10=0.00 avg60=0.00 avg300=0.00 total=1\n")
	write(host, "io", "some avg10=0.00 avg60=0.00 avg300=0.00 total=2\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=3\n")
	write(host, "memory", "some avg10=0.00 avg60=0.00 avg300=0.00 total=4\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=5\n")
	write(engine, "memory.pressure", "some avg10=0.00 avg60=0.00 avg300=0.00 total=60\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=6\n")
	write(engine, "memory.current", "700\n")
	write(root, "memory.pressure", "some avg10=0.00 avg60=0.00 avg300=0.00 total=80\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=8\n")
	write(root, "memory.max", "max\n")

	at := time.Unix(1000, 0)
	r := newStallSourceAt(host, root, func() (string, error) { return engine, nil }).read(at)
	require.Equal(t, at, r.at)
	for _, name := range []string{"process.cpu_us", "process.gc_count", "process.gc_pause_us"} {
		require.Contains(t, r.counters, name)
	}
	require.Subset(t, r.counters, map[string]int64{
		"host.cpu_some_us":          1,
		"host.io_some_us":           2,
		"host.io_full_us":           3,
		"host.mem_some_us":          4,
		"host.mem_full_us":          5,
		"engine_cgroup.mem_some_us": 60,
		"engine_cgroup.mem_full_us": 6,
		"ns_cgroup.mem_some_us":     80,
		"ns_cgroup.mem_full_us":     8,
	})
	require.Equal(t, map[string]int64{"engine_cgroup.mem_current_bytes": 700}, r.sizes)
	require.Contains(t, r.errs["engine_cgroup"], "cpu.pressure: no such file or directory")
	require.Contains(t, r.errs["ns_cgroup"], "memory.events: no such file or directory")
	require.NotContains(t, r.errs["ns_cgroup"], "memory.max")
	require.NotContains(t, r.errs, "host")
	require.NotContains(t, r.errs, "cgroup")

	// an engine at the root of its namespace has one cgroup
	r = newStallSourceAt(host, root, func() (string, error) { return root, nil }).read(at)
	require.Contains(t, r.counters, "cgroup.mem_some_us")
	require.NotContains(t, r.counters, "engine_cgroup.mem_some_us")
	require.NotContains(t, r.counters, "ns_cgroup.mem_some_us")

	// an engine with no cgroup of its own
	r = newStallSourceAt(host, root, func() (string, error) { return "", errors.New("unified cgroup v2 entry not found") }).read(at)
	require.Equal(t, "unified cgroup v2 entry not found", r.errs["cgroup"])
	require.Contains(t, r.counters, "host.mem_some_us")
	require.Contains(t, r.counters, "process.cpu_us")
	for name := range r.counters {
		require.NotContains(t, name, "cgroup.")
	}
}
