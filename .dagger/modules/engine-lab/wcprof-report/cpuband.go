package main

import (
	"bufio"
	"io"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// ---- the engine's CPU use ----------------------------------------------------
//
// A run samples the engine's cgroup once a second, a line of counters
// that start at zero when the container starts ("at=<unix second> usage_usec=...
// engine_usec=..."). The CPU the engine used in a second is the growth of one
// counter between two samples over the time between them, so it is known to
// whole seconds, and the sampler's clock can differ from the recorder's by up
// to a second. The holds view uses it to say whether the time the waits on the
// graph lock spent behind no hold for writing lies in the seconds when the
// engine's CPUs are full: a goroutine that is handed the lock, or woken when it
// came free, still has to wait for a CPU, and the recording books that as a wait
// on the lock with no hold over it.
//
// The seconds are told apart in bands of CPUs used (cpuBandEdges), as the
// engine's CPU limit is (a run's engine is pinned to a set of CPUs), and a last
// band holds the time no sample covers.

// defaultCPUField is the counter that is the engine's CPU: the engine process
// alone. "usage_usec" is the whole container's (the engine and its execs).
const defaultCPUField = "engine_usec"

// cpuBandEdges are the CPUs used that begin each band after the first: under
// the first edge, from it to the next, and so on, and from the last edge up.
var cpuBandEdges = []float64{3, 3.5}

// cpuBands is the number of bands: one for each range of CPUs used, and a last
// for the time no sample covers.
func cpuBands() int { return len(cpuBandEdges) + 2 }

// noSampleBand is the band of the time no sample covers.
func noSampleBand() int { return len(cpuBandEdges) + 1 }

func edgeName(e float64) string { return strconv.FormatFloat(e, 'f', -1, 64) }

// cpuBandName is how a band is called: "under 3 CPUs", "3 to 3.5", "3.5 and above", "no sample".
func cpuBandName(band int) string {
	switch {
	case band == noSampleBand():
		return "no sample"
	case band == 0:
		return "under " + edgeName(cpuBandEdges[0]) + " CPUs"
	case band == len(cpuBandEdges):
		return edgeName(cpuBandEdges[band-1]) + " and above"
	default:
		return edgeName(cpuBandEdges[band-1]) + " to " + edgeName(cpuBandEdges[band])
	}
}

// bandOfCPUs is the band of a use of cpus CPUs.
func bandOfCPUs(cpus float64) int {
	for i, e := range cpuBandEdges {
		if cpus < e {
			return i
		}
	}
	return len(cpuBandEdges)
}

// cpuInterval is one interval between two samples of a lifetime of a container,
// in unix nanoseconds, with the CPUs the engine used over it, and the share of
// the interval in which some task of its cgroup stalled waiting for a CPU
// (stall, from the cgroup's CPU pressure counter), -1 when the samples have no
// such counter.
type cpuInterval struct {
	from, to int64
	cpus     float64
	band     int
	stall    float64
}

// stallField is the pressure counter, in microseconds, that goes with a CPU
// counter: the engine's own cgroup's for the engine's, the container's for the
// container's.
func stallField(field string) string {
	if strings.HasPrefix(field, "engine_") {
		return "engine_psi_cpu_some_us"
	}
	return "psi_cpu_some_us"
}

// cpuSeries is the CPU the engine used, by interval between samples, in
// wall-clock time. epoch is the unix time of the recorder's zero, with which a
// recorder-relative time becomes one of the series'.
type cpuSeries struct {
	field string
	epoch int64
	ivs   []cpuInterval // by from, not overlapping
}

// parseCPUSeries reads the cgroup file of a run's engine (one line of counters
// a sample) and returns the CPU that field, a counter in microseconds, used
// per interval. A header line ("sampler:", "unavailable:") starts a lifetime of
// a container, and so does a counter that went back; no interval spans two
// lifetimes. A sample with no value for the field, as the first samples of an
// engine whose cgroup is not made yet, is left out.
func parseCPUSeries(r io.Reader, field string) (*cpuSeries, error) {
	type sample struct {
		at, usec, stall int64
		haveStall       bool
	}
	stallName := stallField(field)
	var (
		life []sample
		ivs  []cpuInterval
	)
	flush := func() {
		slices.SortStableFunc(life, func(a, b sample) int { return cmpInt64(a.at, b.at) })
		for i := 1; i < len(life); i++ {
			prev, cur := life[i-1], life[i]
			if cur.at <= prev.at {
				continue
			}
			secs := float64(cur.at - prev.at)
			cpus := float64(cur.usec-prev.usec) / 1e6 / secs
			stall := -1.0
			if prev.haveStall && cur.haveStall && cur.stall >= prev.stall {
				stall = float64(cur.stall-prev.stall) / 1e6 / secs
			}
			ivs = append(ivs, cpuInterval{from: prev.at * 1e9, to: cur.at * 1e9, cpus: cpus, band: bandOfCPUs(cpus), stall: stall})
		}
		life = nil
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "sampler:") || strings.HasPrefix(line, "unavailable:") {
			flush()
			continue
		}
		if !strings.HasPrefix(line, "at=") {
			continue
		}
		var at, usec, stall int64
		var haveAt, haveField, haveStall, failed bool
		for _, tok := range strings.Fields(line) {
			k, v, ok := strings.Cut(tok, "=")
			if !ok {
				continue
			}
			switch k {
			case "error":
				failed = true
			case "at":
				if n, err := strconv.ParseInt(v, 10, 64); err == nil {
					at, haveAt = n, true
				}
			case field:
				if n, err := strconv.ParseInt(v, 10, 64); err == nil {
					usec, haveField = n, true
				}
			case stallName:
				if n, err := strconv.ParseInt(v, 10, 64); err == nil {
					stall, haveStall = n, true
				}
			}
		}
		if failed || !haveAt || !haveField {
			continue
		}
		if len(life) > 0 && usec < life[len(life)-1].usec {
			flush()
		}
		life = append(life, sample{at: at, usec: usec, stall: stall, haveStall: haveStall})
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	flush()
	slices.SortStableFunc(ivs, func(a, b cpuInterval) int { return cmpInt64(a.from, b.from) })
	// Lifetimes follow one another; clip what overlaps by a sample's rounding.
	out := ivs[:0]
	for _, iv := range ivs {
		if n := len(out); n > 0 && iv.from < out[n-1].to {
			iv.from = out[n-1].to
		}
		if iv.to > iv.from {
			out = append(out, iv)
		}
	}
	return &cpuSeries{field: field, ivs: out}, nil
}

// walk calls f with each interval that [a, b), recorder-relative nanoseconds,
// lies in, and for how long; with a nil interval for the time no interval
// covers.
func (c *cpuSeries) walk(a, b int64, f func(iv *cpuInterval, ns int64)) {
	c.walkIndexed(a, b, func(i int, ns int64) {
		if i < 0 {
			f(nil, ns)
		} else {
			f(&c.ivs[i], ns)
		}
	})
}

// walkIndexed is walk with the index of each interval in c.ivs, -1 for the
// time no interval covers.
func (c *cpuSeries) walkIndexed(a, b int64, f func(i int, ns int64)) {
	if b <= a {
		return
	}
	wa, wb := c.epoch+a, c.epoch+b
	i := sort.Search(len(c.ivs), func(i int) bool { return c.ivs[i].to > wa })
	cursor := wa
	for cursor < wb {
		if i == len(c.ivs) || c.ivs[i].from >= wb {
			f(-1, wb-cursor)
			return
		}
		iv := &c.ivs[i]
		if iv.from > cursor {
			f(-1, iv.from-cursor)
			cursor = iv.from
		}
		end := min(iv.to, wb)
		f(i, end-cursor)
		cursor = end
		i++
	}
}

// split calls f with each band that [a, b) lies in, and for how long. The time
// of no sample is the last band's.
func (c *cpuSeries) split(a, b int64, f func(band int, ns int64)) {
	c.walk(a, b, func(iv *cpuInterval, ns int64) {
		if iv == nil {
			f(noSampleBand(), ns)
		} else {
			f(iv.band, ns)
		}
	})
}

// indexAt is the index of the interval the instant t, recorder-relative, lies
// in; -1 when none does.
func (c *cpuSeries) indexAt(t int64) int {
	w := c.epoch + t
	i := sort.Search(len(c.ivs), func(i int) bool { return c.ivs[i].to > w })
	if i < len(c.ivs) && c.ivs[i].from <= w {
		return i
	}
	return -1
}

// bandAt is the band of the instant t, recorder-relative.
func (c *cpuSeries) bandAt(t int64) int {
	if i := c.indexAt(t); i >= 0 {
		return c.ivs[i].band
	}
	return noSampleBand()
}

// What the time no hold for writing covered was, for the account by band: the
// named reads; the hand-off of a hold for writing; an unknown stretch between
// the end of a hold for writing and the start of a read; an unknown stretch
// between the end of a hold for writing and the end of the wait; and the rest of
// the unknown. The two stretches are told by what was recorded beside them. That
// a goroutine was waiting to run in them is a candidate reading, not a record: a
// read shorter than the minimum that is recorded, or a reader that came later,
// leaves the same stretch.
const (
	timeNamed = iota
	timeHandoff
	timeWriteToRead
	timeWriteToEnd
	timeOther
	timeKinds
)

// bandAcct is what the account of the time no hold for writing covered adds up
// to inside one band of CPU use.
type bandAcct struct {
	// paths is the time of the critical paths inside the band, wait the part of
	// it that waited on the lock, noHold the part of that no hold for writing
	// covered, and by what that was, by the kinds above.
	paths, wait, noHold int64
	by                  [timeKinds]int64
	// segments are the wait segments that began in the band, each with the
	// noHold time it had (0 when it had none).
	segments []int64
}

// kindOfSides is the kind of time of a stretch of unknown time, by what lay on
// either side of it.
func kindOfSides(side [2]string) int {
	switch {
	case side[0] == afterWrite && side[1] == beforeRead:
		return timeWriteToRead
	case side[0] == afterWrite && side[1] == beforeWait:
		return timeWriteToEnd
	}
	return timeOther
}

// secondAcct is the time of the critical paths, of their waits on the lock and
// of the part of those no hold for writing covered, that lay in one interval
// between two samples.
type secondAcct struct {
	paths, wait, noHold int64
}

// bandAccount is the account of the time no hold for writing covered, by band
// of the engine's CPU use, and by interval between two samples.
type bandAccount struct {
	cpu   *cpuSeries
	bands []bandAcct
	// secs is the time by interval, as cpu.ivs.
	secs []secondAcct
	// takes are the takes of the lock for writing by interval, as cpu.ivs, by
	// the label of what took it (takeLabel).
	takes map[string][]int
}

func newBandAccount(cpu *cpuSeries) *bandAccount {
	return &bandAccount{cpu: cpu, bands: make([]bandAcct, cpuBands()), secs: make([]secondAcct, len(cpu.ivs)), takes: map[string][]int{}}
}

// bandOf is the band of the interval i, the last band for -1.
func (c *bandAccount) bandOf(i int) int {
	if i < 0 {
		return noSampleBand()
	}
	return c.cpu.ivs[i].band
}

// addPath adds the time [a, b) of a critical path.
func (c *bandAccount) addPath(a, b int64) {
	c.cpu.walkIndexed(a, b, func(i int, ns int64) {
		c.bands[c.bandOf(i)].paths += ns
		if i >= 0 {
			c.secs[i].paths += ns
		}
	})
}

// addWait adds the time [a, b) of a wait on the lock.
func (c *bandAccount) addWait(a, b int64) {
	c.cpu.walkIndexed(a, b, func(i int, ns int64) {
		c.bands[c.bandOf(i)].wait += ns
		if i >= 0 {
			c.secs[i].wait += ns
		}
	})
}

// add adds the time [a, b), which no hold for writing covered, and which was
// of the given kind (timeNamed and the others).
func (c *bandAccount) add(a, b int64, kind int) {
	c.cpu.walkIndexed(a, b, func(i int, ns int64) {
		band := c.bandOf(i)
		c.bands[band].noHold += ns
		c.bands[band].by[kind] += ns
		if i >= 0 {
			c.secs[i].noHold += ns
		}
	})
}

// addTakes counts the takes of the lock for writing in the interval each began
// in, by label.
func (c *bandAccount) addTakes(holds []*Hold) {
	for _, h := range holds {
		i := c.cpu.indexAt(h.Start)
		if i < 0 {
			continue
		}
		label := takeLabel(h)
		v := c.takes[label]
		if v == nil {
			v = make([]int, len(c.cpu.ivs))
			c.takes[label] = v
		}
		v[i]++
	}
}

// addSegment adds a wait segment that began at from and had noHold of the time
// no hold for writing covered.
func (c *bandAccount) addSegment(from, noHold int64) {
	b := c.cpu.bandAt(from)
	c.bands[b].segments = append(c.bands[b].segments, noHold)
}

// print says, for each band, how much of the critical paths, of the waits on
// the lock and of the time no hold for writing covered lay in it, and what that
// time was. span is the time the account is of, the recording's or the window's,
// to say how long each band lasted in it.
func (c *bandAccount) print(o *out, span [2]int64, lock string) {
	seconds := make([]int64, cpuBands())
	c.cpu.split(span[0], span[1], func(band int, ns int64) { seconds[band] += ns })
	var tot bandAcct
	for _, b := range c.bands {
		tot.paths += b.paths
		tot.wait += b.wait
		tot.noHold += b.noHold
		for k := range b.by {
			tot.by[k] += b.by[k]
		}
	}
	length := span[1] - span[0]
	o.printf("")
	o.printf("by the engine's CPU use (%s of the cgroup file, CPUs used between two samples, in bands; read to whole seconds) in the second each stretch of time lay in:", c.cpu.field)
	if len(c.cpu.ivs) == 0 {
		o.printf("  the cgroup file has no interval between two samples with that counter")
		return
	}
	o.printf("  where the time lay: the recording's seconds, the critical paths' time, their waits on %s, and the time of those no hold for writing covered:", lock)
	o.printf("  %-14s %9s %6s | %10s %10s %6s | %10s %6s %7s | %10s", "band", "seconds", "%", "paths", "lock wait", "%paths", "no hold", "%all", "%wait", "per second")
	for band := range c.bands {
		b := c.bands[band]
		if band == noSampleBand() && b.paths == 0 && b.wait == 0 && seconds[band] == 0 {
			continue
		}
		perSecond := "-"
		if seconds[band] > 0 {
			perSecond = fmtDur(int64(float64(b.noHold) * 1e9 / float64(seconds[band])))
		}
		o.printf("  %-14s %9s %5.1f%% | %10s %10s %5.1f%% | %10s %5.1f%% %6.1f%% | %10s", cpuBandName(band), fmtDur(seconds[band]), pct(seconds[band], length),
			fmtDur(b.paths), fmtDur(b.wait), pct(b.wait, b.paths), fmtDur(b.noHold), pct(b.noHold, tot.noHold), pct(b.noHold, b.wait), perSecond)
	}
	o.printf("  %-14s %9s %6s | %10s %10s %5.1f%% | %10s %6s %6.1f%% |", "all", fmtDur(length), "", fmtDur(tot.paths), fmtDur(tot.wait), pct(tot.wait, tot.paths), fmtDur(tot.noHold), "", pct(tot.noHold, tot.wait))
	o.printf("  (%%paths: the share of the paths' time in the band that waited on the lock; %%all: the share of all the time no hold covered; %%wait: the share of the band's waits that no hold covered; per second: that time for each second the band lasted)")

	// The pressure: how much of each band's seconds some task of the cgroup
	// stalled waiting for a CPU.
	stalled := make([]int64, cpuBands())
	measured := make([]int64, cpuBands())
	c.cpu.walk(span[0], span[1], func(iv *cpuInterval, ns int64) {
		if iv != nil && iv.stall >= 0 {
			stalled[iv.band] += int64(iv.stall * float64(ns))
			measured[iv.band] += ns
		}
	})
	o.printf("  the CPU pressure of the same seconds (%s: the share of the time in which some task of the cgroup stalled waiting for a CPU):", stallField(c.cpu.field))
	o.printf("  %-14s %9s %9s", "band", "measured", "stalled")
	for band := range c.bands {
		if measured[band] > 0 {
			o.printf("  %-14s %9s %8.1f%%", cpuBandName(band), fmtDur(measured[band]), pct(stalled[band], measured[band]))
		}
	}

	o.printf("  what the time no hold for writing covered was, in each band (the share of the band's): named reads; the hand-off of a hold for writing; the unknown stretches between the end of a hold for writing and the start of a read (w->read), and between the end of one and the end of the wait (w->end); other unknown. The last column adds the hand-off and those two stretches: a candidate for the time goroutines spent waiting to run once the lock was free, not a measurement of it, because a read shorter than the recorded minimum or a reader that came later leaves the same stretches:")
	o.printf("  %-14s %10s | %7s %9s %9s %9s %9s | %9s", "band", "no hold", "named", "hand-off", "w->read", "w->end", "other", "candidate")
	row := func(name string, b bandAcct) {
		o.printf("  %-14s %10s | %6.1f%% %8.1f%% %8.1f%% %8.1f%% %8.1f%% | %8.1f%%", name, fmtDur(b.noHold),
			pct(b.by[timeNamed], b.noHold), pct(b.by[timeHandoff], b.noHold), pct(b.by[timeWriteToRead], b.noHold), pct(b.by[timeWriteToEnd], b.noHold), pct(b.by[timeOther], b.noHold),
			pct(b.by[timeHandoff]+b.by[timeWriteToRead]+b.by[timeWriteToEnd], b.noHold))
	}
	for band := range c.bands {
		if c.bands[band].noHold > 0 {
			row(cpuBandName(band), c.bands[band])
		}
	}
	row("all", tot)

	o.printf("  the wait segments by the band their time began in: how many, how many had time no hold for writing covered, and that time per segment:")
	o.printf("  %-14s %9s %9s | %10s %10s %10s %10s", "band", "segments", "with some", "mean", "p50", "p99", "max")
	for band := range c.bands {
		segs := c.bands[band].segments
		if len(segs) == 0 {
			continue
		}
		var some []int64
		var sum int64
		for _, ns := range segs {
			if ns > 0 {
				some = append(some, ns)
				sum += ns
			}
		}
		if len(some) == 0 {
			o.printf("  %-14s %9d %9d |", cpuBandName(band), len(segs), 0)
			continue
		}
		o.printf("  %-14s %9d %9d | %10s %10s %10s %10s", cpuBandName(band), len(segs), len(some), fmtDur(sum/int64(len(some))),
			fmtDur(quantile(slices.Clone(some), 0.5)), fmtDur(quantile(slices.Clone(some), 0.99)), fmtDur(slices.Max(some)))
	}
}

// printHandoffBands says how long the holds for writing that waited took to
// get the lock once it was free, by the band of CPU use in the second the lock
// came free, over the whole recording.
func printHandoffBands(o *out, holds []*Hold, cpu *cpuSeries) {
	by := make([][]int64, cpuBands())
	for _, h := range holds {
		if h.Handoff > 0 {
			band := cpu.bandAt(h.Start - h.Handoff)
			by[band] = append(by[band], h.Handoff)
		}
	}
	var any bool
	for _, v := range by {
		any = any || len(v) > 0
	}
	if !any {
		return
	}
	o.printf("hand-offs of holds for writing by the band of the engine's CPU use in the second the lock came free (over the whole recording):")
	o.printf("  %-14s %8s %10s %10s %10s %10s %10s", "band", "hand-offs", "total", "mean", "p50", "p99", "max")
	for band, v := range by {
		if len(v) == 0 {
			continue
		}
		var sum int64
		for _, ns := range v {
			sum += ns
		}
		o.printf("  %-14s %8d %10s %10s %10s %10s %10s", cpuBandName(band), len(v), fmtDur(sum), fmtDur(sum/int64(len(v))),
			fmtDur(quantile(slices.Clone(v), 0.5)), fmtDur(quantile(slices.Clone(v), 0.99)), fmtDur(slices.Max(v)))
	}
}
