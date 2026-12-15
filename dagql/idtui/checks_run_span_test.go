package idtui

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	callpbv1 "github.com/dagger/dagger/dagql/call/callpbv1"
	"github.com/dagger/dagger/dagql/dagui"
)

// checkRunTestDB is the spans of a session that runs one check, as the engine
// emits them: the check's own span, which Check.sync starts and which rolls
// up its work; beneath it the hidden field the check's body runs through
// (View.__check_failing, internal and passthrough, core/object.go); and the
// module process and the exec that body runs. When withRun is set, Check.__run,
// which Check.sync selects, is also reported, as the engine reports a cached
// call that shows no span of its own (AroundFunc, CallRequest.NoTelemetry): on
// an internal, passthrough leaf beside the hidden field, which parents none of
// the body's spans.
//
// A failing check fails its exec and every span above it that carries the
// error, but not Check.__run: it returns the check's result, and the failure
// is in the result.
func checkRunTestDB(withRun, failing bool) *dagui.DB {
	const (
		checkName = "dag://?check=failing"
		bodyError = "check body failed"
	)
	var (
		rootID    = prettyTestSpanID(1)
		checkID   = prettyTestSpanID(2)
		runID     = prettyTestSpanID(3)
		hiddenID  = prettyTestSpanID(4)
		processID = prettyTestSpanID(5)
		execID    = prettyTestSpanID(6)
	)
	start := time.Unix(100, 0)
	status := func(description string) sdktrace.Status {
		if !failing {
			return sdktrace.Status{}
		}
		return sdktrace.Status{Code: codes.Error, Description: description}
	}
	span := func(id, parent dagui.SpanID, name string, with func(*dagui.SpanSnapshot)) dagui.SpanSnapshot {
		snapshot := dagui.SpanSnapshot{
			ID:        id,
			TraceID:   prettyTestTraceID(),
			ParentID:  parent,
			Name:      name,
			StartTime: start,
			EndTime:   start.Add(10 * time.Second),
			Final:     true,
		}
		if with != nil {
			with(&snapshot)
		}
		return snapshot
	}
	spans := []dagui.SpanSnapshot{
		span(rootID, dagui.SpanID{}, "check", func(s *dagui.SpanSnapshot) { s.Status = status(bodyError) }),
		span(checkID, rootID, checkName, func(s *dagui.SpanSnapshot) {
			s.CheckName = checkName
			s.CheckPassed = !failing
			s.RollUpLogs = true
			s.RollUpSpans = true
			s.Status = status(bodyError)
		}),
		span(hiddenID, checkID, "View.__check_failing", func(s *dagui.SpanSnapshot) {
			s.CallDigest = "hidden-call"
			s.Internal = true
			s.Passthrough = true
			s.Status = status(bodyError)
		}),
		span(processID, hiddenID, "view:View.failing", func(s *dagui.SpanSnapshot) {
			s.Passthrough = true
			s.Status = status(bodyError)
		}),
		span(execID, processID, "exec sh -c ./check.sh", func(s *dagui.SpanSnapshot) {
			s.Status = status("exit code: 1")
		}),
	}
	if withRun {
		spans = append(spans, span(runID, checkID, "Check.__run", func(s *dagui.SpanSnapshot) {
			s.CallDigest = "run-call"
			s.Internal = true
			s.Passthrough = true
		}))
	}
	db := dagui.NewDB()
	db.Calls["view-call"] = &callpbv1.Call{Digest: "view-call", Field: "view", Type: &callpbv1.Type{NamedType: "View"}}
	db.Calls["hidden-call"] = &callpbv1.Call{Digest: "hidden-call", Field: "__check_failing", ReceiverDigest: "view-call", Type: &callpbv1.Type{NamedType: "Void"}}
	db.Calls["check-call"] = &callpbv1.Call{Digest: "check-call", Field: "__withAddress", ReceiverDigest: "view-call", Type: &callpbv1.Type{NamedType: "Check"}}
	db.Calls["run-call"] = &callpbv1.Call{Digest: "run-call", Field: "__run", ReceiverDigest: "check-call", Type: &callpbv1.Type{NamedType: "Check"}}
	db.ImportSnapshots(spans)
	if failing {
		// The check span links to the work that failed, as a failed check's
		// span does (core.Error's origin).
		db.Spans.Map[checkID].AddErrorOrigin(db.Spans.Map[execID])
	}
	db.SetPrimarySpan(rootID)
	return db
}

// checkRunTestRows is the rows a view of db shows at a verbosity, one line
// each: its depth and its span's name.
func checkRunTestRows(db *dagui.DB, verbosity int) string {
	opts := dagui.FrontendOpts{Verbosity: verbosity}
	var rows strings.Builder
	for _, row := range db.RowsView(opts).Rows(opts).Order {
		fmt.Fprintf(&rows, "%s%s", strings.Repeat("  ", row.Depth), row.Span.Name)
		if row.Span.IsFailedOrCausedFailure() {
			rows.WriteString(" (failed)")
		}
		if row.Span.ParentSpan != nil {
			fmt.Fprintf(&rows, " [parent: %s]", row.Span.ParentSpan.Name)
		}
		rows.WriteString("\n")
	}
	return rows.String()
}

// checkRunTestReport is the final render of db at a verbosity: the checks
// report when reportOnly is set, and the terminal's own otherwise.
func checkRunTestReport(t *testing.T, db *dagui.DB, verbosity int, reportOnly bool) string {
	t.Helper()
	fe := NewWithDB(io.Discard, db)
	fe.reportOnly = reportOnly
	fe.FrontendOpts.Verbosity = verbosity
	fe.recalculateViewLocked()
	var out bytes.Buffer
	if err := fe.FinalRender(&out); err != nil {
		t.Fatalf("FinalRender: %v", err)
	}
	return out.String()
}

// The Check.__run span, which reports the cached run of a check's body to the
// remote cache, is no part of what a user sees: a check shows the same rows
// and the same report with it as without it. A failing check is the case that
// matters: Check.__run doesn't fail, and the frontend drops the subtree of an
// internal call that didn't fail, so a Check.__run above the body's spans
// would change where the failed body shows (it shows its exec as a row of its
// own, at the default verbosity). It is a leaf beside them, so it changes
// nothing.
func TestChecksShowTheSameWithTheRunSpan(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	for _, failing := range []bool{false, true} {
		for _, verbosity := range []int{dagui.HideErrorsVerbosity, dagui.HideCompletedVerbosity, dagui.ShowCompletedVerbosity, 2, dagui.ShowInternalVerbosity, dagui.ShowSpammyVerbosity} {
			t.Run(fmt.Sprintf("failing=%t/verbosity=%d", failing, verbosity), func(t *testing.T) {
				// Each view is built over a database of its own.
				wantRows := checkRunTestRows(checkRunTestDB(false, failing), verbosity)
				gotRows := checkRunTestRows(checkRunTestDB(true, failing), verbosity)
				if gotRows != wantRows {
					t.Errorf("rows differ with the run span:\nwithout:\n%swith:\n%s", wantRows, gotRows)
				}
				for _, reportOnly := range []bool{true, false} {
					wantReport := checkRunTestReport(t, checkRunTestDB(false, failing), verbosity, reportOnly)
					gotReport := checkRunTestReport(t, checkRunTestDB(true, failing), verbosity, reportOnly)
					if gotReport != wantReport {
						t.Errorf("render (report only: %t) differs with the run span:\nwithout:\n%s\nwith:\n%s", reportOnly, wantReport, gotReport)
					}
					if !strings.Contains(wantReport, "failing") {
						t.Errorf("render (report only: %t) without the run span doesn't show the check:\n%s", reportOnly, wantReport)
					}
				}
			})
		}
	}
}
