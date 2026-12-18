package idtui

import (
	"bytes"
	"io"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/dagger/dagger/dagql/dagui"
)

func TestRerunFailedGeneratorItem(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	db := dagui.NewDB()
	start := time.Unix(100, 0)
	root := prettyTestSpanID(1)
	group := prettyTestSpanID(4)
	item := func(id byte, key string, status codes.Code) dagui.SpanSnapshot {
		return dagui.SpanSnapshot{
			ID: prettyTestSpanID(id), TraceID: prettyTestTraceID(), ParentID: group,
			Name: key, GeneratorName: "dag://#Docs.generate&docs=" + key,
			StartTime: start, EndTime: start.Add(time.Second), Final: true,
			Status: sdktrace.Status{Code: status},
		}
	}
	db.ImportSnapshots([]dagui.SpanSnapshot{
		{ID: root, TraceID: prettyTestTraceID(), Name: "generate", StartTime: start, EndTime: start.Add(time.Second), Final: true},
		{ID: group, TraceID: prettyTestTraceID(), ParentID: root, Name: "Docs.generate", GeneratorName: "dag://#Docs.generate",
			StartTime: start, EndTime: start.Add(time.Second), Final: true, Status: sdktrace.Status{Code: codes.Error}},
		item(2, "ok", codes.Ok),
		item(3, "a%2Fb", codes.Error),
	})
	db.SetPrimarySpan(root)
	fe := NewWithDB(io.Discard, db)
	fe.recalculateViewLocked()
	got := strings.Join(fe.renderRerunSection(nil), "\n")
	if want := "RUN LOCALLY\n  dagger generate 'dag://#Docs.generate&docs=a%2Fb'"; got != want {
		t.Fatalf("want %q, got %q", want, got)
	}
	fe.AgentStyle = true
	if got := strings.Join(fe.renderRerunSection(nil), "\n"); got != "== RUN LOCALLY ==\ndagger generate -y 'dag://#Docs.generate&docs=a%2Fb'" {
		t.Fatalf("agent rerun must only apply the failed item, got %q", got)
	}
	fe.RerunSuggestion = func([]string) (string, []string) { return "", nil }
	if lines := fe.renderRerunSection(nil); len(lines) != 0 {
		t.Fatalf("a headless report must respect the rerun override, got %q", lines)
	}
}

// TestGeneratorsReportSurfacesRuns covers the reveal-independent GENERATORS
// section: a `dagger generate` run's generator spans surface in the final
// report -- failed ones with a red row sorted first -- without any span setting
// the deprecated `reveal` attribute. The successful generator persists too (the
// live tree collapses on exit 0), mirroring the checks section.
func TestGeneratorsReportSurfacesRuns(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	db := dagui.NewDB()
	rootID := prettyTestSpanID(1)
	okGenID := prettyTestSpanID(2)
	failGenID := prettyTestSpanID(3)
	start := time.Unix(100, 0)
	db.ImportSnapshots([]dagui.SpanSnapshot{
		{
			ID:        rootID,
			TraceID:   prettyTestTraceID(),
			Name:      "generate",
			StartTime: start,
			EndTime:   start.Add(2 * time.Second),
			Final:     true,
		},
		{
			ID:            okGenID,
			TraceID:       prettyTestTraceID(),
			Name:          "viztest:gen-docs",
			GeneratorName: "viztest:gen-docs",
			StartTime:     start.Add(time.Second),
			EndTime:       start.Add(2 * time.Second),
			ParentID:      rootID,
			Final:         true,
		},
		{
			ID:            failGenID,
			TraceID:       prettyTestTraceID(),
			Name:          "viztest:gen-fail",
			GeneratorName: "viztest:gen-fail",
			StartTime:     start.Add(time.Second),
			EndTime:       start.Add(2 * time.Second),
			ParentID:      rootID,
			Status:        sdktrace.Status{Code: codes.Error, Description: "exit code: 3"},
			Final:         true,
		},
	})
	db.SetPrimarySpan(rootID)

	fe := NewWithDB(io.Discard, db)
	fe.recalculateViewLocked()

	var buf bytes.Buffer
	if err := fe.FinalRender(&buf); err != nil {
		t.Fatalf("FinalRender: %v", err)
	}
	got := buf.String()
	if !strings.Contains(got, "GENERATORS") {
		t.Fatalf("final render missing GENERATORS section:\n%s", got)
	}
	if !strings.Contains(got, "viztest:gen-fail") || !strings.Contains(got, "viztest:gen-docs") {
		t.Fatalf("final render missing generator rows:\n%s", got)
	}
	if strings.Index(got, "viztest:gen-fail") > strings.Index(got, "viztest:gen-docs") {
		t.Fatalf("failed generator must sort before passing one:\n%s", got)
	}
}

// TestGeneratorsPromoteLive covers the live-tree half: recalculateViewLocked
// promotes a trace with generator spans by wiring them into the host's
// RevealedSpans and marking it Passthrough, so RowsView leads with the
// generator rows instead of the session/load noise -- the structural
// replacement for the generator spans' old `reveal` attribute.
func TestGeneratorsPromoteLive(t *testing.T) {
	db := dagui.NewDB()
	rootID := prettyTestSpanID(1)
	genID := prettyTestSpanID(2)
	start := time.Unix(100, 0)
	db.ImportSnapshots([]dagui.SpanSnapshot{
		{
			ID:        rootID,
			TraceID:   prettyTestTraceID(),
			Name:      "generate",
			StartTime: start,
			EndTime:   start.Add(2 * time.Second),
			Final:     true,
		},
		{
			ID:            genID,
			TraceID:       prettyTestTraceID(),
			Name:          "viztest:gen",
			GeneratorName: "viztest:gen",
			StartTime:     start.Add(time.Second),
			EndTime:       start.Add(2 * time.Second),
			ParentID:      rootID,
			Final:         true,
		},
	})
	db.SetPrimarySpan(rootID)

	fe := NewWithDB(io.Discard, db)
	fe.recalculateViewLocked()

	host := db.Spans.Map[rootID]
	if host == nil {
		t.Fatal("missing root span")
	}
	if !host.Passthrough {
		t.Fatal("host must be marked Passthrough so RowsView surfaces the generators")
	}
	found := false
	for _, revealed := range host.RevealedSpans.Spans() {
		if revealed.GeneratorName == "viztest:gen" {
			found = true
		}
	}
	if !found {
		t.Fatalf("generator span missing from host.RevealedSpans: %+v", host.RevealedSpans.Spans())
	}
}

// A transport can succeed while the GraphQL operation fails. Its origin link
// must not hide the generator's error or display a success row as its cause.
func TestGeneratorReportKeepsErrorWithSuccessfulOrigin(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	db := dagui.NewDB()
	id := prettyTestSpanID
	start := time.Unix(100, 0)
	end := start.Add(time.Second)
	db.ImportSnapshots([]dagui.SpanSnapshot{
		{ID: id(1), TraceID: prettyTestTraceID(), Name: "generate", StartTime: start, EndTime: end, Final: true},
		{ID: id(2), TraceID: prettyTestTraceID(), ParentID: id(1), Name: "generate-fail", GeneratorName: "generate-fail", StartTime: start, EndTime: end, Final: true, Status: sdktrace.Status{Code: codes.Error, Description: "exit code: 3"}},
		{ID: id(3), TraceID: prettyTestTraceID(), ParentID: id(2), Name: "POST /query", StartTime: start, EndTime: end, Final: true, Status: sdktrace.Status{Code: codes.Ok}},
	})
	db.Spans.Map[id(2)].AddErrorOrigin(db.Spans.Map[id(3)])
	db.SetPrimarySpan(id(1))
	fe := NewWithDB(io.Discard, db)
	fe.recalculateViewLocked()
	var output bytes.Buffer
	if err := fe.FinalRender(&output); err != nil {
		t.Fatal(err)
	}
	got := output.String()
	if !strings.Contains(got, "exit code: 3") || strings.Contains(got, "POST /query") {
		t.Fatalf("report lost the generator's own error: %s", got)
	}
}
