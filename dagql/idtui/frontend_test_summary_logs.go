package idtui

import (
	"fmt"

	"github.com/dagger/dagger/dagql/dagui"
	telemetry "github.com/dagger/otel-go"
	"github.com/muesli/termenv"
	"go.opentelemetry.io/otel/attribute"
	sdklog "go.opentelemetry.io/otel/sdk/log"
)

// testSummaryMayShow reports whether the test summary may show a span's logs.
// It shows test spans' own, and a span whose own end hasn't arrived may yet
// turn out to be a test: one left running when the root ended is given the
// root's end, and its final snapshot may still come.
func testSummaryMayShow(db *dagui.DB, spanID dagui.SpanID) bool {
	span := db.Spans.Map[spanID]
	return span == nil || !span.Received || span.IsRunning() || span.LeftRunning ||
		span.TestCaseName != "" || span.TestSuiteName != ""
}

func appendTestSummaryLogRecords(logs map[dagui.SpanID]*Vterm, profile termenv.Profile, spanID dagui.SpanID, records []sdklog.Record) {
	if logs == nil || !spanID.IsValid() {
		return
	}
	for _, record := range records {
		if write, ok := newTestLogWrite(spanID, record); ok {
			write.apply(logs, profile)
		}
	}
}

// testLogWrite is what one log record writes to its span's buffer.
type testLogWrite struct {
	Span        [8]byte
	ContentType string
	Media       *dagui.MediaRecord
	Body        string
}

// newTestLogWrite returns what a record writes to a span's buffer, if it
// writes anything.
func newTestLogWrite(spanID dagui.SpanID, record sdklog.Record) (testLogWrite, bool) {
	contentType, skip := testSummaryLogRecordInfo(record)
	if skip {
		return testLogWrite{}, false
	}
	body, ok := dagui.LogBodyString(record)
	if !ok || body == "" {
		return testLogWrite{}, false
	}
	write := testLogWrite{Span: spanID.SpanID, ContentType: contentType, Body: body}
	if media, ok := dagui.ParseMediaRecord(record); ok {
		write.Media = &media
	}
	return write, true
}

func (w testLogWrite) apply(logs map[dagui.SpanID]*Vterm, profile termenv.Profile) {
	spanID := dagui.SpanID{SpanID: w.Span}
	vt := logs[spanID]
	if vt == nil {
		vt = NewVterm(profile)
		logs[spanID] = vt
	}
	if w.Media != nil {
		vt.WriteMedia(*w.Media, w.Body)
	} else if w.ContentType == "text/markdown" {
		_, _ = vt.WriteMarkdown([]byte(w.Body))
	} else {
		_, _ = fmt.Fprint(vt, w.Body)
	}
}

func testSummaryLogRecordInfo(record sdklog.Record) (contentType string, skip bool) {
	record.WalkAttributes(func(kv attribute.KeyValue) bool {
		switch kv.Key {
		case telemetry.ContentTypeAttr:
			contentType, _ = dagui.LogValueString(kv.Value)
		case telemetry.StdioEOFAttr, telemetry.LogsVerboseAttr:
			value, valid := dagui.LogValueBool(kv.Value)
			if valid && value {
				skip = true
				return false
			}
		}
		return true
	})
	return contentType, skip
}
