package dagui

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// lateEvaluationDB holds a row with evaluations lazy evaluations beneath it.
// Each evaluates a call of its own and was installed at installs sites that
// all started before that call, as the calls its result's ancestors were
// installed at do.
func lateEvaluationDB(evaluations, installs int) (db *DB, row *Span, calls []*Span) {
	run := newInstallSiteRun()
	run.db = NewDB()
	start := time.Unix(1700000000, 0)
	root := run.span("dagger call", nil)
	rootSpan := root.Snapshot()
	spans := []sdktrace.ReadOnlySpan{rootSpan}
	sites := make([]sdktrace.ReadOnlySpan, installs)
	for i := range sites {
		sites[i] = run.span("Container.withExec", rootSpan).Snapshot()
	}
	spans = append(spans, sites...)
	rowStub := run.span("check", rootSpan, attribute.Bool("test.row", true))
	rowSpan := rowStub.Snapshot()
	spans = append(spans, rowSpan)
	var callIDs []SpanID
	for i := range evaluations {
		call := run.span(fmt.Sprintf("Container.stdout %d", i), rootSpan)
		call.StartTime = start.Add(time.Duration(i+1) * time.Millisecond)
		callSpan := call.Snapshot()
		resume := run.span("resume stdout", rowSpan)
		resume.StartTime = call.StartTime
		resume.Links = []sdktrace.Link{{SpanContext: callSpan.SpanContext()}}
		for _, site := range sites {
			resume.Links = append(resume.Links, installCause(site))
		}
		spans = append(spans, callSpan, resume.Snapshot())
		callIDs = append(callIDs, SpanID{SpanID: callSpan.SpanContext().SpanID()})
	}
	_ = run.db.ExportSpans(context.Background(), spans)
	for _, id := range callIDs {
		calls = append(calls, run.db.Spans.Map[id])
	}
	return run.db, run.db.Spans.Map[SpanID{SpanID: rowSpan.SpanContext().SpanID()}], calls
}

// A lazy evaluation resolves to the call it evaluates, however many install
// sites started before that call.
func TestResolveBlockerPastInstallSites(t *testing.T) {
	_, row, calls := lateEvaluationDB(3, 32)
	var resumes int
	for _, child := range row.ChildSpans.Spans() {
		if !child.isLazyEvaluation() {
			continue
		}
		require.Equal(t, 32, child.installSites.Len())
		require.Equal(t, 1, child.directCauses.Len())
		require.Same(t, calls[resumes], resolveBlocker(child))
		resumes++
	}
	require.Equal(t, 3, resumes)
}

// BenchmarkRowWaitsInstallSites measures a row's time breakdown by how many
// sites the lazy evaluations beneath it were installed at.
func BenchmarkRowWaitsInstallSites(b *testing.B) {
	for _, installs := range []int{0, 128, 4096, 16384} {
		b.Run(fmt.Sprintf("installs=%d", installs), func(b *testing.B) {
			db, row, _ := lateEvaluationDB(64, installs)
			now := time.Unix(1700000002, 0)
			for b.Loop() {
				row.TimeBreakdown(now)
			}
			_ = db
		})
	}
}
