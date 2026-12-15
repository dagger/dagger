package idtui

import (
	"context"
	"io"
	"runtime"
	"strconv"
	"strings"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/internal/spanfootprint"
)

var footprintPlain *frontendPlain

// BenchmarkSilentFootprint is BenchmarkFrontendFoldFootprint for the plain
// frontend of a --silent run: its retained heap per span (its DB included)
// after the agent-session trace, with the engine's wait chains, and in the
// nested-engine shape, streams through its span exporter. The plain frontend
// built as before (NewPlain) keeps every span in full and what it would
// print of it; the silent one (NewSilent) folds. It reports, when folding,
// the share of spans it retains:
//
//	go test ./dagql/idtui -run '^$' -bench SilentFootprint -benchtime 1x -footprint.sizes 1000000
func BenchmarkSilentFootprint(b *testing.B) {
	sizes, err := spanfootprint.Sizes(*footprintSizes)
	if err != nil {
		b.Fatal(err)
	}
	for _, shape := range []string{"agent", "nested"} {
		for _, mode := range []string{"plain", "silent"} {
			for _, n := range sizes {
				b.Run(shape+"/"+mode+"/"+strconv.Itoa(n), func(b *testing.B) {
					var bytesPerSpan, retained float64
					for b.Loop() {
						bytesPerSpan, retained = silentFootprint(b, shape, mode, n)
					}
					b.ReportMetric(bytesPerSpan, "B/span")
					if mode == "silent" {
						b.ReportMetric(100*retained, "%retained")
					}
				})
			}
		}
	}
}

func silentFootprint(b testing.TB, shape, mode string, n int) (bytesPerSpan, retained float64) {
	tr := spanfootprint.New(n)
	wrap := func(next sdktrace.SpanExporter) sdktrace.SpanExporter {
		next = tr.WaitChains(next)
		if strings.Contains(shape, "nested") {
			next = spanfootprint.Nested(next)
		}
		return next
	}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	var fe *frontendPlain
	if mode == "silent" {
		silent := NewSilent(io.Discard, true).(*frontendSilent)
		silent.SetSpanQuery(dagui.TraceID{TraceID: tr.Stub(0, false).SpanContext().TraceID()}, nil)
		fe = silent.frontendPlain
	} else {
		fe = NewPlain(io.Discard).(*frontendPlain)
	}
	fe.ticker.Stop()
	fe.SetPrimary(dagui.SpanID{SpanID: tr.SpanID(0)})
	if err := tr.Export(context.Background(), wrap(fe.SpanExporter()), 512, nil); err != nil {
		b.Fatal(err)
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	footprintPlain = fe
	bytesPerSpan = float64(int64(after.HeapAlloc)-int64(before.HeapAlloc)) / float64(n)
	if f := fe.db.Fold(); f != nil {
		stats := f.Stats()
		if stats.Spans != n {
			b.Fatalf("received %d spans, want %d", stats.Spans, n)
		}
		retained = float64(stats.Retained) / float64(stats.Spans)
	} else if got := len(fe.db.Spans.Order); got != n {
		b.Fatalf("ingested %d spans, want %d", got, n)
	}
	return bytesPerSpan, retained
}
