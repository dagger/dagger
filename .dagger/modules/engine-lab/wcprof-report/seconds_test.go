package main

import (
	"math"
	"strings"
	"testing"

	"github.com/dagger/dagger/engine/wcprof"
)

// secondsDump is a check of 8 seconds (a unit of 1000ms) with one wait on the
// graph lock in each, that no hold for writing or reading covered, and takes of
// the lock for writing that began in each second, after its wait:
//
//	second  band         wait    takes: publication, part install, part unmapped
//	0-5     under 3      30+10i  i+1, i+1, 1
//	6, 7    3.5 and up   70, 80  1, 1, 1
//
// so that in the first band, a second's takes are 2i + 3 and the time no hold
// covered 30 + 10i ms, a line of 5 ms for each take and 15 ms besides, over the
// 6 seconds a line is fitted to; the second band has too few.
func secondsDump(t *testing.T) (*Graph, *cpuSeries) {
	t.Helper()
	b := newDump(t)
	const lock = "dagql.egraph"
	b.op(1, 0, "session_phase", "session.serveQuery", "main", "ok", 0, 8000)
	b.call(2, 1, "Query.slow", "main", 0, 8000) // exec op 3
	id := uint64(100)
	take := func(second int64, n int, kind, stack string, at int64) {
		for j := range n {
			id++
			b.hold(id, 0, kind, lock, stack, second*1000+at+int64(j), second*1000+at+int64(j)+1)
		}
	}
	for i := range int64(8) {
		wait := 30 + 10*i
		if i >= 6 {
			wait = 70 + 10*(i-6)
		}
		b.lockWaitBehind(3, lock, wcprof.HolderReaders, "other", i*1000, i*1000+wait)
		n := int(i + 1)
		if i >= 6 {
			n = 1
		}
		take(i, n, "publication", "dagql.(*Cache).initCompletedResult", 500)
		take(i, n, "part", "dagql.(*Cache).settlePart", 520)
		take(i, 1, "part", "dagql.(*Cache).somethingElse", 540)
	}
	g := b.graph()
	epoch := g.Header.EpochUnixNano
	series := &cpuSeries{field: "usage_usec", epoch: epoch}
	for i := range int64(8) {
		cpus, band := 2.0, 0
		if i >= 6 {
			cpus, band = 3.8, 2
		}
		series.ivs = append(series.ivs, cpuInterval{from: epoch + i*1000*msNS, to: epoch + (i+1)*1000*msNS, cpus: cpus, band: band, stall: -1})
	}
	return g, series
}

// A line is fitted to the time no hold for writing covered per second, on the
// takes per second, in each band.
func TestHoldsViewFitsTheTimeNoWriteHoldCoveredToTheTakesPerSecond(t *testing.T) {
	g, series := secondsDump(t)
	out := fields(report(t, g, Options{View: "holds", Op: 1, FromMS: -1, ToMS: -1, CPU: series}))
	assertContains(t, out,
		"the time no hold for writing covered, second by second, against the takes of the lock for writing in the same second (usage_usec",
		// intervals, seconds, mean takes per second (2i + 3 for i from 0 to 5: 8), paths
		// running (one path all the time), no hold ms per second (55), and its
		// share of the paths' time
		"under 3 CPUs 6 6.0 | 8 1.0 55.0 5.50%",
		"3.5 and above 2 2.0 | 3 1.0 75.0 7.50%",
		// each take added 5 ms of the time no hold covered, and 15 ms were there at
		// no takes: the takes in second i are x = 2i + 3, and the wait 30 + 10i =
		// 5x + 15.
		"under 3 CPUs 6 | 5000.0 15.0 1.000 -",
		// 2 seconds are too few to fit a line to
		"3.5 and above 2 | - - - -",
		// the share of the paths' time: 100 * wait / 1000ms
		"under 3 CPUs 6 | 500.00 1.50 1.000",
		// the kinds in the first band's seconds: 21 + 21 + 6 takes, 6 seconds
		"under 3 CPUs part: install 21 43.8% 3.5 | 1.00 10000.0",
		"under 3 CPUs publication 21 43.8% 3.5 | 1.00 10000.0",
		"under 3 CPUs part: (unmapped) 6 12.5% 1.0 | - -",
	)
}

// With the seconds asked for, each second's figures follow as tab-separated
// lines.
func TestHoldsViewPrintsTheSecondsItFittedTo(t *testing.T) {
	g, series := secondsDump(t)
	out := fields(report(t, g, Options{View: "holds", Op: 1, FromMS: -1, ToMS: -1, CPU: series, Seconds: true}))
	assertContains(t, out,
		"#second from_s secs band cpus paths wait_ms_s nohold_ms_s takes_s part: (unmapped) part: install publication",
		"0 0.000 1.000 under 3 CPUs 2.00 1.000 30.00 30.00 3.0 1.0 1.0 1.0",
		"5 5.000 1.000 under 3 CPUs 2.00 1.000 80.00 80.00 13.0 1.0 6.0 6.0",
		"7 7.000 1.000 3.5 and above 3.80 1.000 80.00 80.00 3.0 1.0 1.0 1.0",
	)
	if plain := report(t, g, Options{View: "holds", Op: 1, FromMS: -1, ToMS: -1, CPU: series}); strings.Contains(plain, "#second") {
		t.Errorf("the seconds are printed without being asked for:\n%s", plain)
	}
}

// An interval after a sample that has no value is longer than a second, and the
// figures of a band are of the time that elapsed. Here a band has two intervals
// of one path running throughout: 1 s with a wait of 100 ms no hold covered and
// 4 takes, then 3 s with no wait and no take. That is 4 seconds in 2 intervals, 1
// take per second, 25 ms per second, and 2.5% of the paths' time, where counting
// the intervals' rates alike gives 2 seconds, 2 takes per second and 5%.
func TestHoldsViewTellsTheBandsOfUnequalIntervalsByTheTimeThatElapsed(t *testing.T) {
	b := newDump(t)
	const lock = "dagql.egraph"
	b.op(1, 0, "session_phase", "session.serveQuery", "main", "ok", 0, 4000)
	b.call(2, 1, "Query.slow", "main", 0, 4000) // exec op 3
	b.lockWaitBehind(3, lock, wcprof.HolderReaders, "other", 0, 100)
	for j := range int64(4) {
		b.hold(100+uint64(j), 0, "publication", lock, "dagql.(*Cache).initCompletedResult", 500+j, 501+j)
	}
	g := b.graph()
	epoch := g.Header.EpochUnixNano
	series := &cpuSeries{field: "usage_usec", epoch: epoch, ivs: []cpuInterval{
		{from: epoch, to: epoch + 1000*msNS, cpus: 2, band: 0, stall: -1},
		{from: epoch + 1000*msNS, to: epoch + 4000*msNS, cpus: 2, band: 0, stall: -1},
	}}
	out := fields(report(t, g, Options{View: "holds", Op: 1, FromMS: -1, ToMS: -1, CPU: series, Seconds: true}))
	assertContains(t, out,
		"under 3 CPUs 2 4.0 | 1 1.0 25.0 2.50%",
		// the kinds' rate is over the same 4 seconds
		"under 3 CPUs publication 4 100.0% 1.0 |",
		// the lengths of the intervals are in the lines of each
		"0 0.000 1.000 under 3 CPUs 2.00 1.000 100.00 100.00 4.0 4.0",
		"1 1.000 3.000 under 3 CPUs 2.00 1.000 0.00 0.00 0.0 0.0",
	)
}

// A line is fitted over at least minFit intervals, and the correlation of two
// series is known only if both vary.
func TestFitSecondsAndPearson(t *testing.T) {
	x := []float64{1, 2, 3, 4, 5, 6}
	y := make([]float64, len(x))
	for i, v := range x {
		y[i] = 3*v + 7
	}
	if a, b, r2 := fitSeconds(x, y); math.Abs(a-7) > 1e-9 || math.Abs(b-3) > 1e-9 || math.Abs(r2-1) > 1e-9 {
		t.Errorf("fit of y = 3x + 7: intercept %v slope %v R² %v", a, b, r2)
	}
	// A noisy line explains part of the variance: 64% of y's here.
	noisy, ys := []float64{1, 2, 3, 4, 5}, []float64{2, 1, 4, 3, 5}
	if a, b, r2 := fitSeconds(noisy, ys); math.Abs(a-0.6) > 1e-9 || math.Abs(b-0.8) > 1e-9 || math.Abs(r2-0.64) > 1e-9 {
		t.Errorf("fit of 2 1 4 3 5 on 1 to 5: intercept %v slope %v R² %v, want 0.6, 0.8, 0.64", a, b, r2)
	}
	if r := pearson(noisy, ys); math.Abs(r-0.8) > 1e-9 {
		t.Errorf("pearson of the same: %v, want 0.8", r)
	}
	// Too few points, or a constant x, give no figure; nor does a constant y give
	// a correlation.
	if _, b, _ := fitSeconds(x[:4], y[:4]); !math.IsNaN(b) {
		t.Errorf("fit of 4 points has a slope %v", b)
	}
	if _, b, _ := fitSeconds([]float64{1, 1, 1, 1, 1}, ys); !math.IsNaN(b) {
		t.Errorf("fit with a constant x has a slope %v", b)
	}
	if r := pearson(x, []float64{2, 2, 2, 2, 2, 2}); !math.IsNaN(r) {
		t.Errorf("pearson with a constant y: %v, want NaN", r)
	}
}
