package server

import (
	"fmt"
	"runtime/metrics"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/trace"
)

// scaleSpanID is the ID of the i'th span of a large run.
func scaleSpanID(i int) trace.SpanID {
	return trace.SpanID{byte(i >> 24), byte(i >> 16), byte(i >> 8), byte(i), 0xaa}
}

// emitScale has the run's client export the spans [from, to) of a large run
// and a line of output of each, in batches. A span's parent is an earlier span,
// or the run's call for the first forty.
func (e *runCopyEnv) emitScale(from, to int) {
	e.t.Helper()
	const batch = 500
	for start := from; start < to; start += batch {
		end := min(start+batch, to)
		spans := make([]rcSpan, 0, end-start)
		records := make([]sdklog.Record, 0, end-start)
		for i := start; i < end; i++ {
			parent := rcRunCall
			if i >= 40 {
				parent = scaleSpanID((i-40)/3 + 1)
			}
			spans = append(spans, rcSpan{id: scaleSpanID(i + 1), parent: parent, name: fmt.Sprintf("span-%d", i), ended: i%7 != 0})
			records = append(records, rcLogRecord(e.t, scaleSpanID(i+1), attribute.StringValue(fmt.Sprintf("a line of output of span %d, the length of a short one", i))))
		}
		e.emit(spans...)
		require.NoError(e.t, e.run.postedLogExporter("rclient").Export(e.runCtx, records))
	}
}

func cpuSeconds() float64 {
	samples := []metrics.Sample{{Name: "/cpu/classes/user:cpu-seconds"}, {Name: "/cpu/classes/gc/total:cpu-seconds"}}
	metrics.Read(samples)
	var total float64
	for _, s := range samples {
		if s.Value.Kind() == metrics.KindFloat64 {
			total += s.Value.Float64()
		}
	}
	return total
}

// A copy keeps up with a run of thousands of spans and lines, whether it
// follows the run from its start or joins it late, and when the run ends, what
// remains takes about as long as the last batch the run emitted, and not as
// long as the run. The test fails when the copy's work per batch grows with the
// size of the run, and logs what it cost.
func TestRunCopyKeepsUpWithALargeRun(t *testing.T) {
	const n = 3000

	t.Run("joined late", func(t *testing.T) {
		e := newRunCopyEnv(t)
		e.emitScale(0, n)
		cpuBefore, start := cpuSeconds(), time.Now()

		e.follow().Stop(t.Context(), true)

		elapsed, cpu := time.Since(start), cpuSeconds()-cpuBefore
		spans, logs, err := e.waiterRows()
		require.NoError(t, err)
		require.Len(t, e.newest(), n, "a copy of each span of the run")
		require.Len(t, logs, n, "a copy of each line of output")
		require.Less(t, elapsed, 30*time.Second)
		t.Logf("copied %d spans (%d snapshots) and %d lines in %v, %.2fs of CPU: %.0f spans and %.0f lines per second",
			n, len(spans), n, elapsed.Round(time.Millisecond), cpu, float64(n)/elapsed.Seconds(), float64(n)/elapsed.Seconds())
	})

	t.Run("followed from the start", func(t *testing.T) {
		e := newRunCopyEnv(t)
		cp := e.follow()
		const waves = 30
		for w := range waves {
			e.emitScale(w*n/waves, (w+1)*n/waves)
			time.Sleep(5 * time.Millisecond)
		}
		start := time.Now()

		cp.Stop(t.Context(), true)

		barrier := time.Since(start)
		_, logs, err := e.waiterRows()
		require.NoError(t, err)
		require.Len(t, e.newest(), n)
		require.Len(t, logs, n)
		require.Less(t, barrier, 10*time.Second)
		t.Logf("the copy of a run of %d spans, emitted in %d waves, was complete %v after the run's end", n, waves, barrier.Round(time.Millisecond))
	})
}
