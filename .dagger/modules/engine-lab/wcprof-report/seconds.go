package main

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
)

// ---- what the time no hold for writing covered follows, second by second ------
//
// The account by band says how much of the time no hold for writing covered lay
// in seconds of each band of the engine's CPU use. It cannot say what that time
// followed: the takes of the lock for writing in the same second, which make the
// lock change hands and which the engine could make fewer of, or only the CPU.
// This view sets, for each interval between two samples of the cgroup file, the
// time no hold covered against the takes of the lock for writing that began in
// it, by kind of work, and fits one on the other within each band of CPU use,
// so that the band, which drives both, is not what the fit finds.
//
// The takes are counted over the whole recording; the time is that of the
// critical paths the view is of. An interval counts when it lies inside the
// recording (or the window) and a critical path ran in it. Both are rates per
// second of the interval, whatever its length: an interval is usually one
// second, but one after a sample that has no value or an error is longer. A
// line is fitted over one pair of rates per interval. The sums, means and shares
// of a band are of the time that elapsed: its intervals' rates weighted by
// their lengths, so that a long interval counts for its length.

// takeLabel is what a take of the lock for writing is counted as: its kind of
// work, and for a part the step of the part machinery that took the lock.
func takeLabel(h *Hold) string {
	if h.Kind != "part" {
		return h.Kind
	}
	step := partStep(h.Stack)
	if strings.HasPrefix(step, unmappedStep) {
		return "part: (unmapped)"
	}
	return "part: " + step
}

// secondRow is one interval between two samples that a critical path ran in.
type secondRow struct {
	i    int
	from int64 // recorder-relative
	secs float64
	band int
	cpus float64
	// paths, in seconds of path per second, is how many critical paths ran; wait
	// and noHold are in ms per second.
	paths, wait, noHold float64
	// takes is all the takes of the lock for writing, per second.
	takes float64
}

// secondRows are the intervals inside span that a critical path ran in.
func (c *bandAccount) secondRows(span [2]int64) []secondRow {
	var rows []secondRow
	for i := range c.cpu.ivs {
		iv := &c.cpu.ivs[i]
		a, b := iv.from-c.cpu.epoch, iv.to-c.cpu.epoch
		if a < span[0] || b > span[1] || c.secs[i].paths == 0 {
			continue
		}
		secs := float64(iv.to-iv.from) / 1e9
		var takes int
		for _, v := range c.takes {
			takes += v[i]
		}
		rows = append(rows, secondRow{
			i: i, from: a, secs: secs, band: iv.band, cpus: iv.cpus,
			paths:  float64(c.secs[i].paths) / 1e9 / secs,
			wait:   float64(c.secs[i].wait) / 1e6 / secs,
			noHold: float64(c.secs[i].noHold) / 1e6 / secs,
			takes:  float64(takes) / secs,
		})
	}
	return rows
}

// minFit is the fewest intervals a line is fitted over.
const minFit = 5

// fitSeconds is fitLine's line over the intervals, intercept first, as NaNs
// when there are fewer than minFit of them or x doesn't vary.
func fitSeconds(x, y []float64) (intercept, slope, r2 float64) {
	if len(x) < minFit {
		return math.NaN(), math.NaN(), math.NaN()
	}
	intercept, slope, r2, ok := fitLine(x, y)
	if !ok {
		return math.NaN(), math.NaN(), math.NaN()
	}
	return intercept, slope, r2
}

// pearson is the correlation of x and y, NaN when either does not vary or
// there are fewer than minFit points.
func pearson(x, y []float64) float64 {
	if len(x) < minFit {
		return math.NaN()
	}
	mx, my := mean(x), mean(y)
	var sxx, sxy, syy float64
	for i := range x {
		dx, dy := x[i]-mx, y[i]-my
		sxx += dx * dx
		sxy += dx * dy
		syy += dy * dy
	}
	if sxx == 0 || syy == 0 {
		return math.NaN()
	}
	return sxy / math.Sqrt(sxx*syy)
}

func mean(x []float64) float64 {
	if len(x) == 0 {
		return math.NaN()
	}
	var sum float64
	for _, v := range x {
		sum += v
	}
	return sum / float64(len(x))
}

// num formats v with format, or "-" when it is not a number.
func num(format string, v float64) string {
	if math.IsNaN(v) {
		return "-"
	}
	return fmt.Sprintf(format, v)
}

// printSeconds says, by band of the engine's CPU use, how the time no hold for
// writing covered per second followed the takes of the lock for writing per
// second, and what kinds of work took them. With rows, it prints every
// interval's figures as tab-separated lines after.
func (c *bandAccount) printSeconds(o *out, span [2]int64, top int, tsv bool) {
	rows := c.secondRows(span)
	o.printf("")
	o.printf("the time no hold for writing covered, second by second, against the takes of the lock for writing in the same second (%s of the cgroup file; an interval between two samples is a second, or more after a sample with no value; read to ±1 s against the recording; only the intervals inside the recording or window that a critical path ran in):", c.cpu.field)
	if len(rows) == 0 {
		o.printf("  no interval between two samples lies inside the recording with a critical path running in it")
		return
	}
	byBand := make([][]secondRow, cpuBands())
	for _, r := range rows {
		byBand[r.band] = append(byBand[r.band], r)
	}
	bandOrder := make([]int, 0, len(byBand)+1)
	for band, rs := range byBand {
		if len(rs) > 0 {
			bandOrder = append(bandOrder, band)
		}
	}
	const all = -1
	groups := map[int][]secondRow{all: rows}
	for _, band := range bandOrder {
		groups[band] = byBand[band]
	}
	name := func(band int) string {
		if band == all {
			return "all"
		}
		return cpuBandName(band)
	}
	order := append(slices.Clone(bandOrder), all)
	column := func(rs []secondRow, f func(secondRow) float64) []float64 {
		v := make([]float64, len(rs))
		for i, r := range rs {
			v[i] = f(r)
		}
		return v
	}
	elapsed := func(rs []secondRow) float64 {
		var secs float64
		for _, r := range rs {
			secs += r.secs
		}
		return secs
	}
	// rate is f, a rate per second of each interval, over the time that elapsed
	// in rs: its sum, over the intervals' lengths.
	rate := func(rs []secondRow, f func(secondRow) float64) float64 {
		var sum float64
		for _, r := range rs {
			sum += f(r) * r.secs
		}
		return sum / elapsed(rs)
	}

	o.printf("  the intervals: how many, and the seconds that elapsed in them; the takes per second, the paths running (seconds of path per second: how many critical paths ran), and the time no hold covered (ms per second, and as a share of the paths' time), each over the time that elapsed:")
	o.printf("  %-14s %9s %8s | %10s %10s %12s %9s", "band", "intervals", "seconds", "takes/s", "paths", "no hold ms/s", "% paths")
	for _, band := range order {
		rs := groups[band]
		noHold := rate(rs, func(r secondRow) float64 { return r.noHold })
		paths := rate(rs, func(r secondRow) float64 { return r.paths })
		o.printf("  %-14s %9d %8.1f | %10.0f %10.1f %12.1f %8.2f%%", name(band), len(rs), elapsed(rs),
			rate(rs, func(r secondRow) float64 { return r.takes }), paths, noHold, 100*noHold/(paths*1e3))
	}

	o.printf("  the line fitted to the time no hold covered (ms per second) on the takes per second, in each band, one point per interval: what each take added (µs of time no hold covered), what was there at no takes (ms per second), the share of the variance the line explains (R²), and the correlation of the takes with the paths running (r paths), which both follow. Fitted over %d or more intervals:", minFit)
	o.printf("  %-14s %9s | %10s %10s %7s %8s", "band", "intervals", "µs/take", "at 0 ms/s", "R²", "r paths")
	for _, band := range order {
		rs := groups[band]
		x := column(rs, func(r secondRow) float64 { return r.takes })
		intercept, slope, r2 := fitSeconds(x, column(rs, func(r secondRow) float64 { return r.noHold }))
		o.printf("  %-14s %9d | %10s %10s %7s %8s", name(band), len(rs), num("%.1f", slope*1e3), num("%.1f", intercept), num("%.3f", r2),
			num("%.2f", pearson(x, column(rs, func(r secondRow) float64 { return r.paths }))))
	}
	o.printf("  the same on the time no hold covered as a share of the critical paths' time in the interval, which leaves out how many paths ran: percentage points added by 1000 takes per second, the share at no takes, R²:")
	o.printf("  %-14s %9s | %10s %10s %7s", "band", "intervals", "pp/1000", "at 0 %", "R²")
	for _, band := range order {
		rs := groups[band]
		x := column(rs, func(r secondRow) float64 { return r.takes })
		intercept, slope, r2 := fitSeconds(x, column(rs, func(r secondRow) float64 { return 100 * r.noHold / (r.paths * 1e3) }))
		o.printf("  %-14s %9d | %10s %10s %7s", name(band), len(rs), num("%.2f", slope*1e3), num("%.2f", intercept), num("%.3f", r2))
	}

	// The kinds of the takes in each band's seconds.
	o.printf("  the takes of the lock for writing in each band's seconds, by kind of work (a part by the step that took the lock): how many, their share of the band's takes, per second, and for each kind the correlation (r) and the fitted µs per take of its takes per second with the time no hold covered per second in the band's seconds:")
	o.printf("  %-14s %-26s %9s %7s %9s | %7s %9s", "band", "kind", "takes", "share", "per s", "r", "µs/take")
	labels := make([]string, 0, len(c.takes))
	for l := range c.takes {
		labels = append(labels, l)
	}
	for _, band := range order {
		rs := groups[band]
		counts := map[string]int{}
		var total int
		for _, r := range rs {
			for _, l := range labels {
				n := c.takes[l][r.i]
				counts[l] += n
				total += n
			}
		}
		ranked := slices.Clone(labels)
		slices.SortFunc(ranked, func(a, b string) int { return cmp.Or(cmp.Compare(counts[b], counts[a]), cmp.Compare(a, b)) })
		y := column(rs, func(r secondRow) float64 { return r.noHold })
		secs := elapsed(rs)
		for i, l := range ranked {
			if i == top {
				o.printf("  %-14s … %d more kinds (raise `top`)", name(band), len(ranked)-top)
				break
			}
			if counts[l] == 0 {
				break
			}
			x := make([]float64, len(rs))
			for j, r := range rs {
				x[j] = float64(c.takes[l][r.i]) / r.secs
			}
			_, slope, _ := fitSeconds(x, y)
			o.printf("  %-14s %-26s %9d %6.1f%% %9.1f | %7s %9s", name(band), l, counts[l], pct(int64(counts[l]), int64(total)),
				float64(counts[l])/secs, num("%.2f", pearson(x, y)), num("%.1f", slope*1e3))
		}
	}

	if !tsv {
		return
	}
	slices.Sort(labels)
	o.printf("  per interval (tab-separated; secs is its length, the rest are rates per second of it; takes per second by kind):")
	o.printf("%s", strings.Join(append([]string{"#second", "from_s", "secs", "band", "cpus", "paths", "wait_ms_s", "nohold_ms_s", "takes_s"}, labels...), "\t"))
	for _, r := range rows {
		f := []string{
			fmt.Sprint(r.i), fmt.Sprintf("%.3f", float64(r.from)/1e9), fmt.Sprintf("%.3f", r.secs), cpuBandName(r.band), fmt.Sprintf("%.2f", r.cpus),
			fmt.Sprintf("%.3f", r.paths), fmt.Sprintf("%.2f", r.wait), fmt.Sprintf("%.2f", r.noHold), fmt.Sprintf("%.1f", r.takes),
		}
		for _, l := range labels {
			f = append(f, fmt.Sprintf("%.1f", float64(c.takes[l][r.i])/r.secs))
		}
		o.printf("%s", strings.Join(f, "\t"))
	}
}
