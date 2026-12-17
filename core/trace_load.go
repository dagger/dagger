package core

import (
	"context"
	"database/sql"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/clientdb"
	enginetel "github.com/dagger/dagger/engine/telemetry"
	"github.com/dagger/dagger/internal/cloud"
	telemetry "github.com/dagger/otel-go"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

func (m *MCP) loadTraceTool(srv *dagql.Server) LLMToolFunc {
	return ToolFunc(srv, func(ctx context.Context, args struct{ Trace string }) (any, error) {
		ref, err := cloud.ParseTraceRef(args.Trace)
		if err != nil {
			return nil, err
		}
		id := ref.TraceID
		query, err := CurrentQuery(ctx)
		if err != nil {
			return nil, err
		}
		meta, err := query.MainClientCallerMetadata(ctx)
		if err != nil {
			return nil, err
		}
		// Credentials belong to the connecting client, never the engine's ambient
		// environment, a tool argument, or the model's conversation.
		if meta.CloudAuth == nil || meta.CloudAuth.Token == nil {
			return nil, fmt.Errorf("LoadTrace needs Dagger Cloud authentication; run 'dagger login' or set DAGGER_CLOUD_TOKEN before starting the session")
		}
		client, err := cloud.NewOTLPClient(ctx, meta.CloudAuth)
		if err != nil {
			return nil, fmt.Errorf("cannot initialize Dagger Cloud trace client; check the session's Cloud authentication")
		}
		store, err := traceReportClientDB(ctx)
		if err != nil {
			return nil, err
		}
		defer store.Close()
		// Don't retain a tool call's values for the life of the session. Only
		// the IDs are needed to bind a new fetch to session shutdown, which
		// can precede the final store close (e.g. a draining forwarder).
		server := query.Server
		identity := &engine.ClientMetadata{SessionID: meta.SessionID, ClientID: meta.ClientID}
		return loadCloudTrace(ctx, store, id, func(storeCtx context.Context, id string, sink cloud.TraceImportSink) error {
			session, err := server.SessionScopedContext(engine.ContextWithClientMetadata(context.Background(), identity))
			if err != nil {
				return err
			}
			fetchCtx, cancel := context.WithCancel(session)
			defer cancel()
			stop := context.AfterFunc(storeCtx, cancel)
			defer stop()
			return client.FetchTrace(fetchCtx, id, sink)
		})
	})
}

type cloudTraceFetch func(context.Context, string, cloud.TraceImportSink) error

func loadCloudTrace(ctx context.Context, store *clientdb.DB, id string, fetch cloudTraceFetch) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	stream, started, err := store.FollowTrace(id, func(ctx context.Context, dst *clientdb.TraceImport) error {
		sink := &inspectionTraceSink{db: dst, traceID: id}
		sink.spans = enginetel.NewTraceImporter(enginetel.TraceImportSinks{Spans: inspectionSpanExporter{dst}})
		// Inspection zooms the imported root, rather than embedding it under
		// live work. Preserve its children instead of promoting only reveals.
		sink.spans.KeepRoots = true
		err := fetch(ctx, id, sink)
		if err == nil {
			err = sink.spans.Seal(ctx)
		}
		if err != nil {
			// Cloud errors may contain response bodies or credential-refresh details.
			// Keep those out of model-visible errors, including nested tool reports.
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("could not load trace %s from Dagger Cloud; check authentication, trace access and network connectivity", id)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if started {
		waitForTrace(ctx, stream)
		if err := ctx.Err(); err != nil {
			return "", err
		}
	}
	return describeTraceImport(id, stream.Status())
}

// Cloud has no caught-up marker. Give an already finished capture (including
// a crashed one with unfinished roots) a chance to reach its terminal frames.
// Bound even the wait for the first span. Only the initiating call waits.
func waitForTrace(ctx context.Context, stream *clientdb.TraceImport) {
	deadline := time.After(3 * time.Second)
	select {
	case <-ctx.Done():
	case <-stream.Done():
	case <-deadline:
	case <-stream.Live():
		select {
		case <-ctx.Done():
		case <-stream.Done():
		case <-deadline:
		case <-time.After(300 * time.Millisecond):
		}
	}
}

func describeTraceImport(id string, status clientdb.TraceImportStatus) (string, error) {
	if status.Err != nil {
		detail := "no data was imported"
		if status.Discarded {
			detail = "partial data was discarded; previous inspection results may be incomplete"
		}
		return "", fmt.Errorf("%w; %s. Call LoadTrace again to retry", status.Err, detail)
	}
	var roots []string
	for span, name := range status.Roots {
		roots = append(roots, fmt.Sprintf("%s  %s", span, name))
	}
	sort.Strings(roots)
	if len(roots) == 0 {
		roots = append(roots, "(none available)")
	}
	var summary string
	if status.Complete {
		summary = fmt.Sprintf("Loaded trace %s (%d spans) for inspection in this session. Historical spans are not live work; no recipes or agents were executed or restored. Repeated loads reuse this snapshot.", id, status.Spans)
	} else {
		state := "Still loading in the background; it is not yet clear whether the trace is running."
		if status.Following {
			state = "Warning: a root span is still running. Following the trace in the background."
		}
		unit := "spans"
		if status.Spans == 1 {
			unit = "span"
		}
		summary = fmt.Sprintf("Trace %s (%d %s so far). %s Inspection results are partial and may change. Call LoadTrace again for status.", id, status.Spans, unit, state)
	}
	return summary + "\nRoots:\n" + strings.Join(roots, "\n") + "\nUse ReadTrace(span: <root>, view: \"report\" | \"inspect\" | \"timings\"), ReadTrace(view: \"agents\") then ReadTrace(agent: <handle>, view: \"transcript\") for agent conversations, ReadLogs, FindSpans, FindCalls, or InspectCall. Searches include live and loaded traces.", nil
}

// Only inspection readers see this sink's store; nothing is sent through live
// session exporters or back to Cloud. The shared importer seals unfinished
// spans. Preserve logs directly as protobuf, especially binary call payloads.
type inspectionTraceSink struct {
	db      *clientdb.TraceImport
	traceID string
	spans   *enginetel.TraceImporter
}

func (s *inspectionTraceSink) ImportSpans(ctx context.Context, req *coltracepb.ExportTraceServiceRequest) error {
	for _, resource := range req.GetResourceSpans() {
		for _, scope := range resource.GetScopeSpans() {
			for _, span := range scope.GetSpans() {
				if hex.EncodeToString(span.GetTraceId()) != s.traceID {
					return fmt.Errorf("unexpected trace ID in Cloud spans")
				}
			}
		}
	}
	return s.spans.ImportSpans(ctx, req)
}

func (s *inspectionTraceSink) ImportLogs(ctx context.Context, req *collogspb.ExportLogsServiceRequest) error {
	var rows []clientdb.Log
	for _, resource := range req.GetResourceLogs() {
		res, err := proto.Marshal(resource.GetResource())
		if err != nil {
			return err
		}
		for _, scope := range resource.GetScopeLogs() {
			instr, err := proto.Marshal(scope.GetScope())
			if err != nil {
				return err
			}
			for _, rec := range scope.GetLogRecords() {
				tid := hex.EncodeToString(rec.GetTraceId())
				if tid != "" && tid != s.traceID {
					return fmt.Errorf("unexpected trace ID in Cloud logs")
				}
				attrs, err := clientdb.MarshalProtoList(rec.GetAttributes())
				if err != nil {
					return err
				}
				body, err := proto.Marshal(rec.GetBody())
				if err != nil {
					return err
				}
				rows = append(rows, clientdb.Log{
					TraceID:              sql.NullString{String: tid, Valid: tid != ""},
					SpanID:               sql.NullString{String: hex.EncodeToString(rec.GetSpanId()), Valid: len(rec.GetSpanId()) > 0},
					Timestamp:            int64(rec.GetTimeUnixNano()),
					SeverityNumber:       int64(rec.GetSeverityNumber()),
					SeverityText:         rec.GetSeverityText(),
					Body:                 body,
					Attributes:           attrs,
					Resource:             res,
					ResourceSchemaURL:    resource.GetSchemaUrl(),
					InstrumentationScope: instr,
				})
			}
		}
	}
	return s.db.AppendLogs(ctx, rows)
}

// The inspection tools do not consume metrics; still drain the stream so a
// fetch has the same completion/error semantics as other Cloud trace readers.
func (s *inspectionTraceSink) ImportMetrics(context.Context, *colmetricspb.ExportMetricsServiceRequest) error {
	return nil
}

// FetchTrace calls Seal even on failure. Defer synthetic ends until the
// caller knows all three streams reached their terminal frames successfully.
func (s *inspectionTraceSink) Seal(context.Context) error { return nil }

type inspectionSpanExporter struct{ db *clientdb.TraceImport }

func (e inspectionSpanExporter) Shutdown(context.Context) error { return nil }
func (e inspectionSpanExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	rows := make([]clientdb.Span, 0, len(spans))
	for _, resource := range telemetry.SpansToPB(spans) {
		res, err := proto.Marshal(resource.GetResource())
		if err != nil {
			return err
		}
		for _, scope := range resource.GetScopeSpans() {
			instr, err := proto.Marshal(scope.GetScope())
			if err != nil {
				return err
			}
			for _, span := range scope.GetSpans() {
				attrs, err := clientdb.MarshalProtoList(span.GetAttributes())
				if err != nil {
					return err
				}
				events, err := clientdb.MarshalProtoList(span.GetEvents())
				if err != nil {
					return err
				}
				links, err := clientdb.MarshalProtoList(span.GetLinks())
				if err != nil {
					return err
				}
				status := codes.Unset
				switch span.GetStatus().GetCode() {
				case tracepb.Status_STATUS_CODE_OK:
					status = codes.Ok
				case tracepb.Status_STATUS_CODE_ERROR:
					status = codes.Error
				}
				rows = append(rows, clientdb.Span{
					TraceID:                hex.EncodeToString(span.GetTraceId()),
					SpanID:                 hex.EncodeToString(span.GetSpanId()),
					TraceState:             span.GetTraceState(),
					ParentSpanID:           sql.NullString{String: hex.EncodeToString(span.GetParentSpanId()), Valid: len(span.GetParentSpanId()) > 0},
					Name:                   span.GetName(),
					Kind:                   trace.SpanKind(span.GetKind()).String(),
					Flags:                  int64(span.GetFlags()),
					StartTime:              int64(span.GetStartTimeUnixNano()),
					EndTime:                sql.NullInt64{Int64: int64(span.GetEndTimeUnixNano()), Valid: int64(span.GetEndTimeUnixNano()) >= int64(span.GetStartTimeUnixNano())},
					Attributes:             attrs,
					Events:                 events,
					Links:                  links,
					Resource:               res,
					InstrumentationScope:   instr,
					StatusCode:             int64(status),
					StatusMessage:          span.GetStatus().GetMessage(),
					DroppedAttributesCount: int64(span.GetDroppedAttributesCount()),
					DroppedEventsCount:     int64(span.GetDroppedEventsCount()),
					DroppedLinksCount:      int64(span.GetDroppedLinksCount()),
				})
			}
		}
	}
	return e.db.AppendSpans(ctx, rows)
}

// Preserve the first received snapshot when a search combines stores: the
// live store is first, then imports in trace ID order. Parent placeholders
// are not received snapshots and must still be filled in.
func ingestInspectionSpanScope(ctx context.Context, primary, read *clientdb.DB, db *dagui.DB, scope map[string]struct{}) error {
	for id := range scope {
		if primary != read && primary.HasSpan(id) {
			delete(scope, id)
			continue
		}
		sid, err := trace.SpanIDFromHex(id)
		if err != nil {
			continue
		}
		if span := db.Spans.Map[dagui.SpanID{SpanID: sid}]; span != nil && span.Received {
			delete(scope, id)
		}
	}
	return ingestSpanScope(ctx, read, db, scope)
}

// Select exact spans without blending parent/link graphs from different
// captures. Live data wins the vanishingly rare collision with a snapshot.
// release ends the use of the store selected; only an imported trace's
// needs it (see clientdb.DB.InspectionStores), and a span of the live store
// opens none.
func inspectionStoreForSpan(ctx context.Context, store *clientdb.DB, span string) (selected *clientdb.DB, release func(), err error) {
	if store.HasSpan(span) || !store.HasImports() {
		return store, func() {}, nil
	}
	// Each import is released on its own: all but the one selected now.
	stores, _, err := store.InspectionStores(ctx)
	if err != nil {
		return nil, nil, err
	}
	selected = storeHolding(stores, span)
	for _, other := range stores[1:] {
		if other != selected {
			other.Close()
		}
	}
	if selected == store {
		return store, func() {}, nil
	}
	return selected, func() { selected.Close() }, nil
}

// storeHolding is the first of stores holding span, else the first.
func storeHolding(stores []*clientdb.DB, span string) *clientdb.DB {
	for _, candidate := range stores {
		if candidate.HasSpan(span) {
			return candidate
		}
	}
	return stores[0]
}
