package dagui

import (
	"fmt"
	"testing"
	"time"

	"github.com/dagger/dagger/engine/telemetryattrs"
	telemetry "github.com/dagger/otel-go"
	"go.opentelemetry.io/otel/attribute"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/trace"
)

func presenceRecord(traceID trace.TraceID, spanID trace.SpanID, attrs ...attribute.KeyValue) sdklog.Record {
	attrs = append(attrs, attribute.String(telemetryattrs.LogRoleAttr, telemetryattrs.LogRolePresence))
	return newTestLogRecord(traceID, spanID, "", attrs...)
}

// A presence record says its span has display text, routed like that text
// would be, without being text itself.
func TestLogPresenceFlagsHasLogs(t *testing.T) {
	db := NewDB()
	traceID := trace.TraceID{1}
	span := SpanID{SpanID: trace.SpanID{1}}
	db.PrimarySpan = span

	renderable := db.IngestLogs([]sdklog.Record{presenceRecord(traceID, span.SpanID)})
	if len(renderable) != 0 {
		t.Fatalf("presence rendered as text: %d records", len(renderable))
	}
	if !db.SpanHasLogs(span) {
		t.Fatal("presence did not flag the span as having logs")
	}
	if db.Spans.Map[span] != nil {
		t.Fatal("presence for a span not received yet made a placeholder for it")
	}
	db.ImportSnapshots([]SpanSnapshot{{ID: span, StartTime: time.Unix(1, 0), EndTime: time.Unix(2, 0)}})
	if !db.Spans.Map[span].HasLogs {
		t.Fatal("presence did not flag the span once it arrived")
	}
	if len(db.PrimaryLogs[span]) != 0 {
		t.Fatal("presence buffered as primary output")
	}
}

func TestLogPresenceRoutesByDigest(t *testing.T) {
	db := NewDB()
	traceID := TraceID{TraceID: trace.TraceID{1}}
	creator := SpanID{SpanID: trace.SpanID{2}}
	outputDig := "xxh3:service-output"
	// Before the creator arrives, the presence waits for it, as its text
	// would.
	db.IngestLogs([]sdklog.Record{presenceRecord(traceID.TraceID, trace.SpanID{9},
		attribute.String(telemetry.DagDigestAttr, outputDig))})
	db.ImportSnapshots([]SpanSnapshot{{
		ID:         creator,
		TraceID:    traceID,
		StartTime:  time.Unix(1, 0),
		EndTime:    time.Unix(2, 0),
		CallDigest: "xxh3:call",
		Output:     outputDig,
	}})
	if !db.Spans.Map[creator].HasLogs {
		t.Fatal("parked presence did not flag its creator")
	}
	if got := db.DrainResolvedLogs(creator); len(got) != 0 {
		t.Fatalf("parked presence resolved as text: %d records", len(got))
	}
	if span := db.Spans.Map[SpanID{SpanID: trace.SpanID{9}}]; span != nil && span.HasLogs {
		t.Fatal("presence flagged the emitting span instead of the creator")
	}
}

// The creator of a digest that text was parked for stays the span its snapshot
// describes: flagging it as having the text must not stand a placeholder in
// its place.
func TestParkedLogsKeepTheCreatorsSnapshot(t *testing.T) {
	db := NewDB()
	traceID := TraceID{TraceID: trace.TraceID{1}}
	creator := SpanID{SpanID: trace.SpanID{2}}
	outputDig := "xxh3:output"
	db.IngestLogs([]sdklog.Record{newTestLogRecord(traceID.TraceID, trace.SpanID{9}, "parked",
		attribute.String(telemetry.DagDigestAttr, outputDig))})
	db.ImportSnapshots([]SpanSnapshot{{
		ID:         creator,
		TraceID:    traceID,
		Name:       "creator",
		StartTime:  time.Unix(1, 0),
		EndTime:    time.Unix(2, 0),
		CallDigest: "xxh3:call",
		Output:     outputDig,
	}})
	span := db.Spans.Map[creator]
	if span == nil {
		t.Fatal("the creator is not in the DB")
	}
	if !span.Received || span.Name != "creator" || span.Output != outputDig {
		t.Fatalf("the creator is not the span its snapshot describes: received %v, name %q, output %q",
			span.Received, span.Name, span.Output)
	}
	if !span.HasLogs {
		t.Fatal("the creator was not flagged as having the parked text")
	}
	if got := db.DrainResolvedLogs(creator); len(got) != 1 {
		t.Fatalf("creator received %d parked records, want 1", len(got))
	}
}

func TestPrimaryLogsOnDemand(t *testing.T) {
	db := NewDB()
	span := SpanID{SpanID: trace.SpanID{1}}
	db.PrimarySpan = span
	db.PrimaryLogsOnDemand = true
	renderable := db.IngestLogs([]sdklog.Record{newTestLogRecord(trace.TraceID{1}, span.SpanID, "out")})
	if len(renderable) != 1 {
		t.Fatalf("display text not renderable: %d", len(renderable))
	}
	if len(db.PrimaryLogs[span]) != 0 {
		t.Fatal("primary output buffered while read on demand")
	}
	if !db.SpanHasLogs(span) {
		t.Fatal("display text did not flag its span")
	}
}

// A frontend that prints only the primary span's output keeps only that
// text: the rest is dropped as it arrives, including text parked for a digest
// whose creator hasn't arrived, which would wait for it forever. That is
// exact when the primary span is the CLI's own, never the creator of a digest.
func TestPrimaryLogsOnly(t *testing.T) {
	traceID := TraceID{TraceID: trace.TraceID{1}}
	primary := SpanID{SpanID: trace.SpanID{1}}
	other := SpanID{SpanID: trace.SpanID{2}}
	creator := SpanID{SpanID: trace.SpanID{3}}
	outputDig := "xxh3:output"
	records := func() []sdklog.Record {
		return []sdklog.Record{
			newTestLogRecord(traceID.TraceID, primary.SpanID, "first "),
			newTestLogRecord(traceID.TraceID, other.SpanID, "elsewhere"),
			newTestLogRecord(traceID.TraceID, other.SpanID, "parked",
				attribute.String(telemetry.DagDigestAttr, outputDig)),
			newTestLogRecord(traceID.TraceID, primary.SpanID, "second"),
			newTestLogRecord(traceID.TraceID, other.SpanID, "renamed",
				attribute.String(telemetryattrs.LogRoleAttr, telemetryattrs.LogRoleSpanName)),
		}
	}
	primaryText := func(db *DB) (text []string) {
		for _, record := range db.PrimaryLogs[primary] {
			body, _ := LogBodyString(record)
			text = append(text, body)
		}
		return text
	}
	// a DB as a silent frontend builds it: it folds, retaining the creator,
	// or (for a run that draws the spans) it does not
	newDB := func(fold bool) *DB {
		var opts []DBOption
		if fold {
			opts = append(opts, WithFold(FoldOptions{Retain: func(span FoldSpan) bool { return span.ID() == creator }}))
		}
		db := NewDB(opts...)
		db.SetPrimarySpan(primary)
		db.PrimaryLogsOnly = true
		return db
	}
	arrive := func(db *DB, snapshot SpanSnapshot) {
		snapshot.TraceID = traceID
		snapshot.StartTime, snapshot.EndTime = time.Unix(1, 0), time.Unix(2, 0)
		db.ImportSnapshots([]SpanSnapshot{snapshot})
	}

	t.Run("by default every span's text is kept", func(t *testing.T) {
		db := NewDB()
		db.PrimarySpan = primary
		db.IngestLogs(records())
		if len(db.pendingLogsByOutput) != 1 || !db.SpanHasLogs(other) {
			t.Fatalf("control: parked %d digests, other span has logs %v", len(db.pendingLogsByOutput), db.SpanHasLogs(other))
		}
	})

	for _, fold := range []bool{true, false} {
		t.Run(fmt.Sprintf("fold=%v", fold), func(t *testing.T) {
			t.Run("only the primary's", func(t *testing.T) {
				db := newDB(fold)
				// the primary span, started by the command, is not the creator of
				// a digest
				arrive(db, SpanSnapshot{ID: primary})
				db.IngestLogs(records())
				if got := primaryText(db); len(got) != 2 || got[0] != "first " || got[1] != "second" {
					t.Fatalf("primary output = %q, want [\"first \" \"second\"]", got)
				}
				if len(db.pendingLogsByOutput) != 0 {
					t.Fatalf("text parked for a digest: %d", len(db.pendingLogsByOutput))
				}
				if db.SpanHasLogs(other) {
					t.Fatal("dropped text flagged its span as having logs")
				}
				// semantic records are not text: they still apply
				if got := db.namesFromLog[other]; got != "renamed" {
					t.Fatalf("span name record ignored: %q", got)
				}
				// the creator arrives: nothing waits for it
				arrive(db, SpanSnapshot{ID: creator, CallDigest: "xxh3:call", Output: outputDig})
				if got := db.DrainResolvedLogs(creator); len(got) != 0 {
					t.Fatalf("creator received %d parked records", len(got))
				}
				if db.Spans.Map[creator].HasLogs {
					t.Fatal("creator flagged as having logs by dropped text")
				}
			})
		})
	}
}
