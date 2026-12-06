package dagui

import (
	"context"
	"encoding/binary"
	"fmt"
	"testing"
	"time"

	telemetry "github.com/dagger/otel-go"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"
)

// installSiteRun is a live folding DB receiving a test suite as the engine
// tells it: runners that fold, then their tests, each with a few calls and
// the lazy evaluation of the last. The evaluation links the call it
// evaluates, and as causes the calls its result was installed at, which are
// other tests' (see lazyResumeLinks in dagql/cache.go). The spans the DB
// retains beneath what it folded are read back and arrive late, a step at a
// time, as the live frontend ingests them.
type installSiteRun struct {
	db      *DB
	store   map[SpanID]sdktrace.ReadOnlySpan
	pending []SpanID
	next    uint64

	check sdktrace.ReadOnlySpan

	fill, worstFill, ingest time.Duration
	loaded                  int
}

const installSiteFillStep = 256

func newInstallSiteRun() *installSiteRun {
	run := &installSiteRun{store: map[SpanID]sdktrace.ReadOnlySpan{}}
	run.db = NewDB(WithFold(FoldOptions{
		Load: func(ids []SpanID) { run.pending = append(run.pending, ids...) },
	}))
	return run
}

func (run *installSiteRun) span(name string, parent sdktrace.ReadOnlySpan, attrs ...attribute.KeyValue) tracetest.SpanStub {
	run.next++
	var id trace.SpanID
	binary.BigEndian.PutUint64(id[:], run.next)
	stub := tracetest.SpanStub{
		SpanContext: trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{7}, SpanID: id}),
		Name:        name,
		StartTime:   time.Unix(1700000000, 0),
		EndTime:     time.Unix(1700000001, 0),
		Attributes:  attrs,
	}
	if parent != nil {
		stub.Parent = parent.SpanContext()
	}
	return stub
}

func (run *installSiteRun) emit(spans ...sdktrace.ReadOnlySpan) {
	for _, s := range spans {
		run.store[SpanID{SpanID: s.SpanContext().SpanID()}] = s
	}
	started := time.Now()
	_ = run.db.ExportSpans(context.Background(), spans)
	run.ingest += time.Since(started)
}

// drain answers the DB's reads until it asks for nothing more.
func (run *installSiteRun) drain() {
	var fills []sdktrace.ReadOnlySpan
	for len(run.pending) > 0 || len(fills) > 0 {
		for _, id := range run.pending {
			fills = append(fills, run.store[id])
			run.loaded++
		}
		run.pending = nil
		n := min(len(fills), installSiteFillStep)
		started := time.Now()
		_ = run.db.ExportSpans(FoldFill(context.Background()), fills[:n])
		elapsed := time.Since(started)
		run.fill += elapsed
		run.worstFill = max(run.worstFill, elapsed)
		fills = fills[n:]
	}
}

// installCause links a span to an install site, as a lazy evaluation does.
func installCause(site sdktrace.ReadOnlySpan) sdktrace.Link {
	return sdktrace.Link{
		SpanContext: site.SpanContext(),
		Attributes: []attribute.KeyValue{
			attribute.String(telemetry.LinkPurposeAttr, telemetry.LinkPurposeCause),
		},
	}
}

// receive delivers the suite: tests tests over runners runners, each with
// calls calls and an evaluation installed at installs earlier calls.
func (run *installSiteRun) receive(tests, runners, calls, installs int) {
	root := run.span("dagger call", nil)
	root.EndTime = time.Time{}
	rootSpan := root.Snapshot()
	run.emit(rootSpan)
	run.check = run.span("check", rootSpan, attribute.Bool(telemetry.UIBoundaryAttr, true)).Snapshot()
	run.emit(run.check)
	parents := make([]sdktrace.ReadOnlySpan, runners)
	for i := range parents {
		parents[i] = run.span(fmt.Sprintf("runner %d", i), run.check).Snapshot()
	}
	run.emit(parents...)
	run.drain()
	run.fill, run.worstFill, run.ingest, run.loaded = 0, 0, 0, 0

	var sites []sdktrace.ReadOnlySpan
	for i := range tests {
		test := run.span(fmt.Sprintf("TestCorpus/case_%d", i), parents[i%runners],
			semconv.TestCaseName(fmt.Sprintf("case_%d", i)),
			semconv.TestSuiteName("TestCorpus"),
			semconv.TestCaseResultStatusPass,
		).Snapshot()
		var batch, mine []sdktrace.ReadOnlySpan
		for range calls {
			call := run.span("Container.withExec", test).Snapshot()
			mine = append(mine, call)
			batch = append(batch, call)
		}
		if len(mine) > 0 {
			resume := run.span("resume withExec", mine[len(mine)-1])
			resume.Links = []sdktrace.Link{{SpanContext: mine[0].SpanContext()}}
			for k := 0; k < installs && len(sites) > 0; k++ {
				resume.Links = append(resume.Links, installCause(sites[(i*7919+k*104729)%len(sites)]))
			}
			batch = append(batch, resume.Snapshot())
		}
		batch = append(batch, test)
		sites = append(sites, mine...)
		run.emit(batch...)
		if i%runners == runners-1 {
			run.drain()
		}
	}
	run.drain()
}

// BenchmarkFoldInstallSites measures a suite's arrival in a folding DB by
// how many sites each lazy evaluation's result was installed at.
func BenchmarkFoldInstallSites(b *testing.B) {
	const tests, runners, calls = 6615, 256, 4
	for _, installs := range []int{0, 8, 32, 128} {
		b.Run(fmt.Sprintf("installs=%d", installs), func(b *testing.B) {
			var run *installSiteRun
			var rowWaits, worstSlice time.Duration
			for b.Loop() {
				run = newInstallSiteRun()
				run.receive(tests, runners, calls, installs)
				rowWaits, worstSlice = 0, 0
				for {
					started := time.Now()
					_, more := run.db.UpdateRowWaits(time.Now(), 20*time.Millisecond)
					elapsed := time.Since(started)
					rowWaits += elapsed
					worstSlice = max(worstSlice, elapsed)
					if !more {
						break
					}
				}
			}
			ms := func(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
			b.ReportMetric(ms(run.ingest), "ingest-ms")
			b.ReportMetric(ms(run.fill), "fill-ms")
			b.ReportMetric(ms(run.worstFill), "worst-fill-ms")
			b.ReportMetric(float64(run.loaded), "read-back")
			b.ReportMetric(float64(run.db.Fold().Stats().Retained), "retained")
			b.ReportMetric(ms(rowWaits), "rowwaits-ms")
			b.ReportMetric(ms(worstSlice), "worst-rowwaits-slice-ms")
		})
	}
}
