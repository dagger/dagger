package dagui

import (
	"cmp"
	"slices"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// A lazy evaluation is counted where its time goes: on the call it
// evaluates and the spans that call's counts reach, and on its own
// ancestors, but not on the sites its result was only installed at.
func TestRollUpCountsSkipInstallSites(t *testing.T) {
	db, w, h, f := buildInstallSitesDB(t, "ok")
	req, e, r := testID(2), testID(4), testID(8)

	if got := rollUpCounts(db.Spans.Map[h]); got != (RollUpState{}) {
		t.Errorf("a call the result was handed to counts the evaluation: %+v", got)
	}
	if got := rollUpCounts(db.Spans.Map[req]); got != (RollUpState{}) {
		t.Errorf("a request the result was installed at counts the evaluation: %+v", got)
	}
	// the evaluated call counts its exec and its evaluation
	if got := rollUpCounts(db.Spans.Map[w]); got != (RollUpState{SuccessCount: 2}) {
		t.Errorf("the evaluated call counts %+v, want its exec %s and evaluation %s", got, e, r)
	}
	// the forcing op counts its twin and the evaluation beneath it
	if got := rollUpCounts(db.Spans.Map[f]); got != (RollUpState{SuccessCount: 2}) {
		t.Errorf("the forcing op counts %+v, want its twin and the evaluation", got)
	}
	checkClosureRollUps(t, db)
}

// installSiteSpans returns a small suite as installSiteRun receives it, in
// the order the engine made the spans.
func installSiteSpans(run *installSiteRun) []sdktrace.ReadOnlySpan {
	spans := make([]sdktrace.ReadOnlySpan, 0, len(run.store))
	for _, s := range run.store {
		spans = append(spans, s)
	}
	slices.SortFunc(spans, func(a, b sdktrace.ReadOnlySpan) int {
		x, y := a.SpanContext().SpanID(), b.SpanContext().SpanID()
		return cmp.Compare(string(x[:]), string(y[:]))
	})
	return spans
}

// The spans a folding DB reads back arrive after the evaluations beneath
// them, whose results were installed at calls all over the trace: their
// counts end up as a DB that received every span in order has them.
func TestLateInstallSiteRollUpCounts(t *testing.T) {
	run := newInstallSiteRun()
	run.receive(120, 6, 4, 16)
	if run.loaded == 0 {
		t.Fatal("nothing was read back: the suite arrived in order")
	}
	spans := installSiteSpans(run)

	full := NewDB()
	if err := full.ExportSpans(t.Context(), spans); err != nil {
		t.Fatal(err)
	}
	checkClosureRollUps(t, full)
	checkFold(t, run.db, full, true)
	check := SpanID{SpanID: run.check.SpanContext().SpanID()}
	if got, want := rollUpCounts(run.db.Spans.Map[check]), rollUpCounts(full.Spans.Map[check]); got != want {
		t.Errorf("the folding DB counts %+v beneath the check, the full DB %+v", got, want)
	}

	// every span after the spans beneath it, one at a time
	late := NewDB()
	for i := len(spans) - 1; i >= 0; i-- {
		if err := late.ExportSpans(t.Context(), spans[i:i+1]); err != nil {
			t.Fatal(err)
		}
	}
	checkClosureRollUps(t, late)
	for _, want := range full.Spans.Order {
		if got := late.Spans.Map[want.ID]; rollUpCounts(got) != rollUpCounts(want) {
			t.Errorf("span %s (%s) arriving late counts %+v, in order %+v", want.ID, want.Name, rollUpCounts(got), rollUpCounts(want))
			break
		}
	}
}
