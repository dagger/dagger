// Command wcprof-report turns an engine wcprof dump (see engine/wcprof) into
// small, agent-sized reports: per-class self time, per-parent child
// breakdowns grouped into shapes, per-client activity over time, one op's
// subtree or direct-children table, its critical path, the holds of a lock
// that its critical paths waited behind, the commits of merges under the
// graph lock, aggregated waits, a per-class comparison against a baseline
// dump, or name-resolved NDJSON events for jq.
//
// It lives in the engine-lab module rather than the repo (the offline
// analyzer moved out of tree in #13588); engine-lab builds it at tool-call
// time against the workspace's engine/wcprof package, so it always reads the
// current dump format.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"regexp"
	"strings"
)

func main() {
	var (
		opts         Options
		class        string
		excludeClass string
	)
	flag.StringVar(&opts.View, "view", "summary", "report view: "+strings.Join(Views, ", "))
	flag.StringVar(&class, "class", "", "regexp over op classes (e.g. '^Query\\.node$')")
	flag.StringVar(&excludeClass, "exclude-class", "", "regexp over op classes to leave out (e.g. '^Query\\.')")
	flag.StringVar(&opts.Filter.Client, "client", "", "substring of the client ID, or several separated by commas")
	flag.StringVar(&opts.Filter.Kind, "kind", "", "exact op kind (call, call_exec, lazy, exec, ...)")
	flag.Uint64Var(&opts.Op, "op", 0, "tree/children/critpath/window views: root op ID (default: slowest matching op; critpath: every outermost matching op; window: required)")
	flag.BoolVar(&opts.Chain, "chain", false, "critpath view only: walk one path across every outermost matching op, for ops with no common parent such as a command's requests.\n"+
		"Filter to those ops with -class (e.g. '^session[.]serveQuery$'): unfiltered, the session op spans them and takes nearly the whole path.\n"+
		"Nothing records which op waited for which, so each is taken to have waited for the one that had last ended when it began, even if the client was waiting for another.\n"+
		"When many ops run in parallel, the ops listed are often not the ones waited for: don't treat an op ID on the path as the cause, and use the split by class, as an estimate.\n"+
		"The total is the span from the first start to the last end, whichever ops are picked, so it confirms nothing. Time with no op on the path can still be time in which something ran.")
	flag.IntVar(&opts.Depth, "depth", 6, "tree/critpath views: levels to print below the root")
	flag.IntVar(&opts.Top, "top", 30, "rows per ranking")
	flag.StringVar(&opts.Sort, "sort", "", "classes view: self (default), count or dur; children view: start (default), dur or self")
	flag.IntVar(&opts.Buckets, "buckets", 10, "clients and occupancy views: number of time buckets")
	flag.IntVar(&opts.Collapse, "collapse", 4, "tree view: aggregate same-class siblings from this many")
	flag.IntVar(&opts.Limit, "limit", 0, "maximum output lines (0 = unlimited; not applied to events)")
	against := flag.String("against", "", "compare view: the baseline dump to compare <dump> against")
	flag.StringVar(&opts.Name, "name", "", "compare view: label for <dump>")
	flag.StringVar(&opts.AgainstName, "against-name", "", "compare view: label for the -against dump")
	label := flag.String("label", "", "regexp over each exec's command (argv joined by spaces) whose first submatch labels the op and the ancestors only it is under (e.g. '\\n# ([^\\n]+)\\n'); critpath, and window's critical chain, also split a container's phases by it")
	flag.StringVar(&opts.By, "by", "class", "occupancy and compare views: group by class or label (needs -label)")
	flag.IntVar(&opts.Levels, "levels", 3, "ancestors view: ancestor classes to key on")
	flag.Float64Var(&opts.FromMS, "from", -1, "window view: start, ms from the dump's start (default: the op's start); holds view: with -to, only the time of the waits inside the window")
	flag.Float64Var(&opts.ToMS, "to", -1, "window view: end, ms from the dump's start (default: the op's end); holds view: with -from, only the time of the waits inside the window")
	flag.StringVar(&opts.Lock, "lock", "", "holds view, critpath -holds: ident of the lock (default: dagql.egraph, the cache's graph lock)")
	flag.BoolVar(&opts.Holds, "holds", false, "critpath view: split each wait on the lock by the kind of work of the holds it waited behind (see the holds view)")
	cgroup := flag.String("cgroup", "", "holds view: the engine's cgroup file of the run (a line of counters a sample), to tell the time no hold for writing covered by the engine's CPU use")
	cgroupField := flag.String("cgroup-field", defaultCPUField, "holds view with -cgroup: the counter, in microseconds, that is the engine's CPU use (engine_usec: the engine process; usage_usec: the whole container)")
	flag.BoolVar(&opts.Seconds, "seconds", false, "holds view with -cgroup: also print the figures of each second, as tab-separated lines")
	flag.Float64Var(&opts.MinMS, "min", 10, "commits view: the step-by-step account is of the commits that held the lock at least this many ms")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "usage: wcprof-report [flags] <dump>\n")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() != 1 {
		flag.Usage()
		os.Exit(2)
	}
	if class != "" {
		re, err := regexp.Compile(class)
		if err != nil {
			fatal(fmt.Errorf("bad -class: %w", err))
		}
		opts.Filter.Class = re
	}
	if excludeClass != "" {
		re, err := regexp.Compile(excludeClass)
		if err != nil {
			fatal(fmt.Errorf("bad -exclude-class: %w", err))
		}
		opts.Filter.ExcludeClass = re
	}

	g, err := loadFile(flag.Arg(0))
	if err != nil {
		fatal(err)
	}
	if *cgroup != "" {
		if opts.CPU, err = loadCPUFile(*cgroup, *cgroupField, g.Header.EpochUnixNano); err != nil {
			fatal(err)
		}
	}
	if *against != "" {
		if opts.Against, err = loadFile(*against); err != nil {
			fatal(err)
		}
	}
	if opts.By != "class" && opts.By != "label" {
		fatal(fmt.Errorf("bad -by %q (want class or label)", opts.By))
	}
	if *label != "" {
		re, err := regexp.Compile(*label)
		if err != nil {
			fatal(fmt.Errorf("bad -label: %w", err))
		}
		g.LabelBy(re)
		if opts.Against != nil {
			opts.Against.LabelBy(re)
		}
	} else if opts.By == "label" {
		fatal(fmt.Errorf("-by label needs -label"))
	}
	w := bufio.NewWriter(os.Stdout)
	if err := Report(w, g, opts); err != nil {
		w.Flush()
		fatal(err)
	}
	if err := w.Flush(); err != nil {
		fatal(err)
	}
}

func loadFile(path string) (*Graph, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	g, err := Load(bufio.NewReaderSize(f, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return g, nil
}

// loadCPUFile reads the cgroup file at path for a dump whose recorder began at
// epoch, in unix nanoseconds.
func loadCPUFile(path, field string, epoch int64) (*cpuSeries, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	c, err := parseCPUSeries(bufio.NewReaderSize(f, 1<<20), field)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	c.epoch = epoch
	return c, nil
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "wcprof-report:", err)
	os.Exit(1)
}
