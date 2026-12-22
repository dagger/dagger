package main

import (
	"strings"
	"testing"
)

// A cgroup file's samples become the CPUs used between each two of them, per
// lifetime of a container: no interval spans a header line, a counter that went
// back, or a sample that has no value.
func TestParseCPUSeries(t *testing.T) {
	const file = `sampler: wait_ended_by=subtree_control cgroup-v2=yes
at=100 usage_usec=1000000 engine_usec= psi_cpu_some_us=100000
at=101 usage_usec=4000000 engine_usec=3000000 psi_cpu_some_us=600000 engine_psi_cpu_some_us=200000
at=102 usage_usec=7500000 engine_usec=6200000 psi_cpu_some_us=600000 engine_psi_cpu_some_us=1200000
at=103 usage_usec=9000000 engine_usec=9700000 psi_cpu_some_us=1000000 engine_psi_cpu_some_us=1700000
at=105 error=cgroup unreadable
at=106 usage_usec=9900000 engine_usec=13300000
sampler: wait_ended_by=bound
at=200 usage_usec=100000 engine_usec=50000
at=201 usage_usec=700000 engine_usec=450000
at=202 usage_usec=100 engine_usec=100
at=203 usage_usec=2100100 engine_usec=2000100
`
	type iv struct {
		from, to int64
		cpus     float64
		band     int
		stall    float64 // -1: the samples have no pressure counter
	}
	for _, c := range []struct {
		field string
		want  []iv
	}{{
		// The engine process: its first sample has no value, and the sample at
		// 105 is an error, so the interval from 103 to 106 spans three seconds.
		// The counter at 202 is lower than the one before: a new lifetime.
		"engine_usec", []iv{
			{101, 102, 3.2, 1, 1.0}, {102, 103, 3.5, 2, 0.5}, {103, 106, 1.2, 0, -1},
			{200, 201, 0.4, 0, -1}, {202, 203, 2.0, 0, -1},
		},
	}, {
		// The whole container.
		"usage_usec", []iv{
			{100, 101, 3.0, 1, 0.5}, {101, 102, 3.5, 2, 0}, {102, 103, 1.5, 0, 0.4}, {103, 106, 0.3, 0, -1},
			{200, 201, 0.6, 0, -1}, {202, 203, 2.1, 0, -1},
		},
	}} {
		series, err := parseCPUSeries(strings.NewReader(file), c.field)
		if err != nil {
			t.Fatal(err)
		}
		if len(series.ivs) != len(c.want) {
			t.Fatalf("%s: %d intervals %+v, want %d", c.field, len(series.ivs), series.ivs, len(c.want))
		}
		for i, w := range c.want {
			got := series.ivs[i]
			if got.from != w.from*1e9 || got.to != w.to*1e9 || got.band != w.band || got.cpus < w.cpus-1e-9 || got.cpus > w.cpus+1e-9 ||
				got.stall < w.stall-1e-9 || got.stall > w.stall+1e-9 {
				t.Errorf("%s: interval %d is %+v, want %d to %d s at %.1f CPUs, band %d, stalled %.1f", c.field, i, got, w.from, w.to, w.cpus, w.band, w.stall)
			}
		}
	}
}

// The bands are the engine's CPUs used under 3, from 3 to under 3.5, and 3.5
// and more, and a last for the time no sample covers.
func TestCPUBands(t *testing.T) {
	for _, c := range []struct {
		cpus float64
		band int
		name string
	}{{0, 0, "under 3 CPUs"}, {2.99, 0, "under 3 CPUs"}, {3, 1, "3 to 3.5"}, {3.49, 1, "3 to 3.5"}, {3.5, 2, "3.5 and above"}, {4, 2, "3.5 and above"}} {
		if got := bandOfCPUs(c.cpus); got != c.band || cpuBandName(got) != c.name {
			t.Errorf("%.2f CPUs: band %d %q, want %d %q", c.cpus, got, cpuBandName(got), c.band, c.name)
		}
	}
	if got := cpuBandName(noSampleBand()); got != "no sample" {
		t.Errorf("the last band is %q, want no sample", got)
	}
}

// A time is split across the intervals it lies in, and what no interval covers
// is the band of no sample. Times are the recorder's, from its epoch.
func TestCPUSeriesSplit(t *testing.T) {
	const epoch = 1_000 * msNS
	s := &cpuSeries{field: "engine_usec", epoch: epoch, ivs: []cpuInterval{
		{from: epoch + 10*msNS, to: epoch + 20*msNS, cpus: 1, band: 0},
		{from: epoch + 20*msNS, to: epoch + 30*msNS, cpus: 3.8, band: 2},
		{from: epoch + 40*msNS, to: epoch + 50*msNS, cpus: 3.2, band: 1},
	}}
	got := map[int]int64{}
	s.split(5*msNS, 45*msNS, func(band int, ns int64) { got[band] += ns })
	want := map[int]int64{noSampleBand(): 5*msNS + 10*msNS, 0: 10 * msNS, 2: 10 * msNS, 1: 5 * msNS}
	if len(got) != len(want) {
		t.Fatalf("split 5-45ms: %v, want %v", got, want)
	}
	for band, ns := range want {
		if got[band] != ns {
			t.Errorf("split 5-45ms: band %d has %d ns, want %d (%v)", band, got[band], ns, got)
		}
	}
	for _, c := range []struct {
		at   int64
		band int
	}{{9 * msNS, noSampleBand()}, {10 * msNS, 0}, {19 * msNS, 0}, {20 * msNS, 2}, {35 * msNS, noSampleBand()}, {45 * msNS, 1}, {50 * msNS, noSampleBand()}} {
		if got := s.bandAt(c.at); got != c.band {
			t.Errorf("band at %d ms: %d, want %d", c.at/msNS, got, c.band)
		}
	}
}

// With the CPU the engine used, the holds view tells the time no hold for
// writing covered by band: noHoldDump's wait from 10 to 60ms lies in a second
// of 2 CPUs until 30ms and in one of 3.8 after it.
//
//	under 3 CPUs, 10-30: 20ms of wait, of which the write hold 20-25 covers 5; the 15 left are
//	         10-18 and 27-30 named reads (8 + 3), the hand-off 19-20 (1), 18-19 unknown
//	         between a read and a hand-off (1), and 25-27 unknown between a write hold and
//	         a read (2)
//	3.8 CPUs, 30-60: 30ms of wait, no hold for writing: 30-50 named reads (20), 50-56
//	         unknown between a read and a hand-off (6), and the hand-off 56-60 (4)
func TestHoldsViewTellsTheTimeNoWriteHoldCoveredByCPUUse(t *testing.T) {
	g := noHoldDump(t)
	epoch := g.Header.EpochUnixNano
	series := &cpuSeries{field: "engine_usec", epoch: epoch, ivs: []cpuInterval{
		{from: epoch, to: epoch + 30*msNS, cpus: 2, band: 0, stall: 0.5},
		{from: epoch + 30*msNS, to: epoch + 100*msNS, cpus: 3.8, band: 2, stall: 0.25},
	}}
	out := fields(report(t, g, Options{View: "holds", Op: 1, FromMS: -1, ToMS: -1, CPU: series}))
	assertContains(t, out,
		"by the engine's CPU use (engine_usec of the cgroup file",
		// seconds, paths, lock wait, no hold for writing (of all of it, and of the band's waits), and per second
		"under 3 CPUs 30.00ms 30.0% | 30.00ms 20.00ms 66.7% | 15.00ms 33.3% 75.0% | 500.00ms",
		"3 to 3.5 0ns 0.0% | 0ns 0ns 0.0% | 0ns 0.0% 0.0% | -",
		"3.5 and above 70.00ms 70.0% | 70.00ms 30.00ms 42.9% | 30.00ms 66.7% 100.0% | 428.57ms",
		"all 100.00ms | 100.00ms 50.00ms 50.0% | 45.00ms 90.0% |",
		// the CPU pressure of the seconds: half of the first band's, a quarter of the last's
		"the CPU pressure of the same seconds (engine_psi_cpu_some_us:",
		"under 3 CPUs 30.00ms 50.0%",
		"3.5 and above 70.00ms 25.0%",
		// what it was: named, hand-off, the stretches from a write hold's end to a
		// read's start and to the wait's end, other, and the candidate for start latency
		"under 3 CPUs 15.00ms | 73.3% 6.7% 13.3% 0.0% 6.7% | 20.0%",
		"3.5 and above 30.00ms | 66.7% 13.3% 0.0% 0.0% 20.0% | 13.3%",
		"all 45.00ms | 68.9% 11.1% 4.4% 0.0% 15.6% | 15.6%",
		// the one wait segment began in the first band, and had 45ms of it
		"under 3 CPUs 1 1 | 45.00ms 45.00ms 45.00ms 45.00ms",
		// the two hand-offs of holds for writing: the lock came free at 19 and at 56
		"hand-offs of holds for writing by the band of the engine's CPU use in the second the lock came free (over the whole recording):",
		"under 3 CPUs 1 1.00ms 1.00ms 1.00ms 1.00ms 1.00ms",
		"3.5 and above 1 4.00ms 4.00ms 4.00ms 4.00ms 4.00ms",
	)
	// Without the series the view says nothing of CPU use.
	if plain := report(t, g, Options{View: "holds", Op: 1, FromMS: -1, ToMS: -1}); strings.Contains(plain, "CPU use") {
		t.Errorf("a holds view with no cgroup file speaks of CPU use:\n%s", plain)
	}
}

// A window gives the account by band the time of the waits, and the paths and
// seconds, inside it.
func TestHoldsViewTellsTheWindowByCPUUse(t *testing.T) {
	g := noHoldDump(t)
	epoch := g.Header.EpochUnixNano
	series := &cpuSeries{field: "usage_usec", epoch: epoch, ivs: []cpuInterval{
		{from: epoch, to: epoch + 30*msNS, cpus: 2, band: 0, stall: -1},
		{from: epoch + 30*msNS, to: epoch + 100*msNS, cpus: 3.8, band: 2, stall: -1},
	}}
	// 12-58: 6 + 3 of named reads, 1 hand-off and 1 + 2 unknown before 30; and
	// 30-58: 20 named, 4 - 2 = 2 of the hand-off, 6 unknown.
	out := fields(report(t, g, Options{View: "holds", Op: 1, FromMS: 12, ToMS: 58, CPU: series}))
	assertContains(t, out,
		"by the engine's CPU use (usage_usec of the cgroup file",
		"under 3 CPUs 18.00ms 39.1% | 18.00ms 18.00ms 100.0% | 13.00ms 31.7% 72.2% |",
		"3.5 and above 28.00ms 60.9% | 28.00ms 28.00ms 100.0% | 28.00ms 68.3% 100.0% |",
	)
}

// The account by band is told for a window in which no hold for writing left
// any time to account for, as for one that did: here the whole window, 21 to
// 24ms, lies in the write hold 20-25.
func TestHoldsViewTellsTheBandsOfAWindowNoWriteHoldCovers(t *testing.T) {
	g := noHoldDump(t)
	epoch := g.Header.EpochUnixNano
	series := &cpuSeries{field: "engine_usec", epoch: epoch, ivs: []cpuInterval{
		{from: epoch, to: epoch + 30*msNS, cpus: 2, band: 0, stall: -1},
		{from: epoch + 30*msNS, to: epoch + 100*msNS, cpus: 3.8, band: 2, stall: -1},
	}}
	out := fields(report(t, g, Options{View: "holds", Op: 1, FromMS: 21, ToMS: 24, CPU: series}))
	assertContains(t, out,
		"by the engine's CPU use (engine_usec of the cgroup file",
		"under 3 CPUs 3.00ms 100.0% | 3.00ms 3.00ms 100.0% | 0ns 0.0% 0.0% |",
	)
}
