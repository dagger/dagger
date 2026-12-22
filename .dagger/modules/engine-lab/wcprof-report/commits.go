package main

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// ---- merge commits ---------------------------------------------------------
//
// A restore commits a part's rows to the graph while it holds the graph lock
// (dagql CommitValueMerge). With recording on, the commit is one op of class
// commitClass from the moment it took the lock to the end of its hold, whose
// ident counts its rows ("rows=N installs=M": the rows of the merge, and those
// that install a record), and each step of the commit is an op under it
// (commitClass + "." + the step's name); the steps follow one another, so
// together they are the hold. The commits view says which step takes the time
// of the commits that held the lock long, and whether the hold grows with the
// rows.

// commitClass is the class of the op of one merge's commit under the lock.
const commitClass = "remotecache.merge.commit"

var commitRows = regexp.MustCompile(`^rows=(\d+) installs=(\d+)$`)

// commit is one commit under the graph lock.
type commit struct {
	op             *Op
	rows, installs int64
	// steps are its steps, in time order.
	steps []*Op
}

// stepName is the name of the step an op records.
func stepName(op *Op) string { return strings.TrimPrefix(op.Class, commitClass+".") }

// commitsOf are the commits of the recording, by start, and how many of them
// said no rows (an engine from before the ident counted them).
func commitsOf(g *Graph) (commits []*commit, unparsed int) {
	for _, op := range g.Ops {
		if op.Class != commitClass {
			continue
		}
		c := &commit{op: op}
		if m := commitRows.FindStringSubmatch(op.Ident); m != nil {
			fmt.Sscan(m[1], &c.rows)
			fmt.Sscan(m[2], &c.installs)
		} else {
			unparsed++
		}
		for _, ch := range op.Children {
			if strings.HasPrefix(ch.Class, commitClass+".") {
				c.steps = append(c.steps, ch)
			}
		}
		commits = append(commits, c)
	}
	return commits, unparsed
}

// rowBuckets are the sizes of a merge, by its rows, the commits view tells
// apart.
var rowBuckets = [...]struct {
	name  string
	below int64
}{
	{"under 100", 100},
	{"100 to 1000", 1_000},
	{"1000 to 10000", 10_000},
	{"10000 to 100000", 100_000},
	{"100000 and over", 1 << 62},
}

// fitLine is the least-squares line y = a + b*x, and how much of the variance
// of y it explains (r2); ok is false when x doesn't vary or there are fewer
// than 3 points.
func fitLine(x, y []float64) (a, b, r2 float64, ok bool) {
	n := float64(len(x))
	if len(x) < 3 {
		return 0, 0, 0, false
	}
	var sx, sy float64
	for i := range x {
		sx += x[i]
		sy += y[i]
	}
	mx, my := sx/n, sy/n
	var sxx, sxy, syy float64
	for i := range x {
		sxx += (x[i] - mx) * (x[i] - mx)
		sxy += (x[i] - mx) * (y[i] - my)
		syy += (y[i] - my) * (y[i] - my)
	}
	if sxx == 0 {
		return 0, 0, 0, false
	}
	b = sxy / sxx
	a = my - b*mx
	if syy > 0 {
		r2 = sxy * sxy / (sxx * syy)
	}
	return a, b, r2, true
}

// commitsView says what the commits that held the graph lock for at least
// opts.MinMS did with the time: per step, how much of the commits' time, and
// how it scales with the rows of the merge.
func commitsView(o *out, g *Graph, opts Options) {
	all, unparsed := commitsOf(g)
	if len(all) == 0 {
		o.printf("commits: the dump records no %s op (an engine from before the commits were recorded?)", commitClass)
		return
	}
	atLeast := int64(opts.MinMS * 1e6)
	var long []*commit
	var allTotal, longTotal int64
	for _, c := range all {
		allTotal += c.op.Dur()
		if c.op.Dur() >= atLeast {
			long = append(long, c)
			longTotal += c.op.Dur()
		}
	}
	durs := make([]int64, len(all))
	for i, c := range all {
		durs[i] = c.op.Dur()
	}
	o.printf("commits of merges (%s): %d in the recording, %s held in all: p50 %s p99 %s max %s",
		commitClass, len(all), fmtDur(allTotal), fmtDur(quantile(slices.Clone(durs), 0.5)), fmtDur(quantile(slices.Clone(durs), 0.99)), fmtDur(slices.Max(durs)))
	if unparsed > 0 {
		o.printf("  %d of them have no rows in their ident, and count as 0 rows", unparsed)
	}
	var restoreHeld int64
	var restoreN int
	for _, h := range g.holdsOn(graphLock) {
		if h.Kind == "restore" && h.Dur() >= atLeast {
			restoreHeld += h.Dur()
			restoreN++
		}
	}
	o.printf("%d commits held the lock for %s or longer, %s in all (%.1f%% of the commits' time); the recording's holds of kind restore of that length are %d, %s",
		len(long), fmtDur(atLeast), fmtDur(longTotal), pct(longTotal, allTotal), restoreN, fmtDur(restoreHeld))

	if len(long) > 0 {
		commitSteps(o, long, longTotal)
	}
	commitScaling(o, all)

	// The longest commits, with the step that took most of each.
	order := slices.Clone(all)
	slices.SortFunc(order, func(a, b *commit) int {
		return cmp.Or(cmpInt64(b.op.Dur(), a.op.Dur()), cmpInt64(a.op.Start, b.op.Start))
	})
	o.printf("")
	o.printf("the longest commits (offsets from the dump's start; the step that took most of each):")
	o.printf("  %10s %10s %8s %8s  %s", "at", "held", "rows", "installs", "longest step")
	for i, c := range order {
		if i == longestCommits {
			break
		}
		var top *Op
		for _, s := range c.steps {
			if top == nil || s.Dur() > top.Dur() {
				top = s
			}
		}
		step := "(no steps recorded)"
		if top != nil {
			step = fmt.Sprintf("%s %s (%.1f%%)", stepName(top), fmtDur(top.Dur()), pct(top.Dur(), c.op.Dur()))
		}
		o.printf("  %10s %10s %8d %8d  %s", fmtRel(c.op.Start-g.Start), fmtDur(c.op.Dur()), c.rows, c.installs, step)
	}
}

// longestCommits is how many of the longest commits the view lists.
const longestCommits = 10

// commitSteps tells the time of the commits that held the lock long by step.
func commitSteps(o *out, long []*commit, total int64) {
	type stepAgg struct {
		name string
		durs []int64
		sum  int64
	}
	steps := map[string]*stepAgg{}
	var order []string
	var rows, inSteps int64
	for _, c := range long {
		rows += c.rows
		for _, s := range c.steps {
			a := steps[stepName(s)]
			if a == nil {
				a = &stepAgg{name: stepName(s)}
				steps[a.name] = a
				order = append(order, a.name)
			}
			a.durs = append(a.durs, s.Dur())
			a.sum += s.Dur()
			inSteps += s.Dur()
		}
	}
	o.printf("")
	o.printf("by step, over those %d commits (%d rows in all); the time of the commits outside any step is on the last line:", len(long), rows)
	o.printf("  %-14s %10s %6s %10s %10s %10s %10s", "step", "total", "%", "p50", "p99", "max", "per row")
	slices.SortStableFunc(order, func(a, b string) int { return cmpInt64(steps[b].sum, steps[a].sum) })
	for _, name := range order {
		a := steps[name]
		perRow := "-"
		if rows > 0 {
			perRow = fmtDur(a.sum / rows)
		}
		o.printf("  %-14s %10s %5.1f%% %10s %10s %10s %10s", a.name, fmtDur(a.sum), pct(a.sum, total),
			fmtDur(quantile(slices.Clone(a.durs), 0.5)), fmtDur(quantile(slices.Clone(a.durs), 0.99)), fmtDur(slices.Max(a.durs)), perRow)
	}
	o.printf("  %-14s %10s %5.1f%%", "(outside)", fmtDur(total-inSteps), pct(total-inSteps, total))
}

// commitScaling says whether the time a commit held the lock grows with its
// rows: by size of merge, and as a fitted line over all the commits.
func commitScaling(o *out, all []*commit) {
	type bucket struct {
		n          int
		held, most int64
		rows       int64
	}
	var buckets [len(rowBuckets)]bucket
	for _, c := range all {
		for i, b := range rowBuckets {
			if c.rows < b.below {
				buckets[i].n++
				buckets[i].held += c.op.Dur()
				buckets[i].most = max(buckets[i].most, c.op.Dur())
				buckets[i].rows += c.rows
				break
			}
		}
	}
	o.printf("")
	o.printf("the hold against the rows of the merge, over all %d commits:", len(all))
	o.printf("  %-16s %8s %10s %10s %10s %12s", "rows", "commits", "held", "mean", "max", "per row")
	for i, b := range rowBuckets {
		if buckets[i].n == 0 {
			continue
		}
		perRow := "-"
		if buckets[i].rows > 0 {
			perRow = fmtDur(buckets[i].held / buckets[i].rows)
		}
		o.printf("  %-16s %8d %10s %10s %10s %12s", b.name, buckets[i].n, fmtDur(buckets[i].held), fmtDur(buckets[i].held/int64(buckets[i].n)), fmtDur(buckets[i].most), perRow)
	}
	held := make([]float64, len(all))
	rows := make([]float64, len(all))
	installs := make([]float64, len(all))
	for i, c := range all {
		held[i], rows[i], installs[i] = float64(c.op.Dur()), float64(c.rows), float64(c.installs)
	}
	for _, f := range []struct {
		name string
		x    []float64
	}{{"rows", rows}, {"installs", installs}} {
		if a, b, r2, ok := fitLine(f.x, held); ok {
			o.printf("  held = %s + %s per %s of the merge, a line that explains %.0f%% of the variance of the hold (R²)", fmtDur(int64(a)), fmtDur(int64(b)), strings.TrimSuffix(f.name, "s"), 100*r2)
		}
	}
}
