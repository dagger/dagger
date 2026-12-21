package wcprof

import (
	"math"
	"runtime/metrics"
)

// DumpBucket is one bucket of a histogram in a dump: the values from LoNS up
// to, but not including, HiNS, which is math.MaxInt64 for a last bucket with
// no bound; and how many values fell in it.
type DumpBucket struct {
	LoNS  int64  `json:"lo"`
	HiNS  int64  `json:"hi"`
	Count uint64 `json:"n"`
}

// schedLatencyMetric is the Go runtime's histogram of how long goroutines
// spent runnable before they ran, over the process's life. The runtime counts
// about one in eight of their transitions, so the counts are a sample, and
// the shape of the distribution is what to read from them.
const schedLatencyMetric = "/sched/latencies:seconds"

// readSchedLatencies reads the runtime's histogram of goroutines' scheduling
// latency so far, leaving out the buckets with nothing in them.
func readSchedLatencies() []DumpBucket {
	sample := []metrics.Sample{{Name: schedLatencyMetric}}
	metrics.Read(sample)
	if sample[0].Value.Kind() != metrics.KindFloat64Histogram {
		return nil
	}
	h := sample[0].Value.Float64Histogram()
	var out []DumpBucket
	for i, n := range h.Counts {
		if n == 0 || i+1 >= len(h.Buckets) {
			continue
		}
		out = append(out, DumpBucket{LoNS: secondsToNS(h.Buckets[i]), HiNS: secondsToNS(h.Buckets[i+1]), Count: n})
	}
	return out
}

// secondsToNS is s seconds in nanoseconds: 0 for a negative or infinitely
// negative bound, and math.MaxInt64 for one too large for an int64.
func secondsToNS(s float64) int64 {
	switch ns := s * 1e9; {
	case math.IsNaN(ns) || ns <= 0:
		return 0
	case ns >= math.MaxInt64:
		return math.MaxInt64
	default:
		return int64(ns)
	}
}
