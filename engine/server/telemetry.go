package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	telemetry "github.com/dagger/otel-go"

	"github.com/dagger/dagger/dagql/call/callpbv1"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdkresource "go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	otlpcommonv1 "go.opentelemetry.io/proto/otlp/common/v1"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/agentcontrol"
	"github.com/dagger/dagger/engine/clientdb"
	"github.com/dagger/dagger/engine/slog"
	enginetel "github.com/dagger/dagger/engine/telemetry"
	"github.com/dagger/dagger/engine/telemetryattrs"
	"github.com/dagger/dagger/engine/wcprof"
	"github.com/vito/go-sse/sse"
)

type Topic struct {
	TraceID  trace.TraceID
	ClientID string
}

func (t Topic) String() string {
	return fmt.Sprintf("Topic{traceID=%s, clientID=%s}", t.TraceID, t.ClientID)
}

func telemetryOriginClientID(ctx context.Context, sessionID string) string {
	// Host routing may rebind metadata to an ancestor while the operation
	// still belongs to the scoped client. Identity also survives lease release
	// so final telemetry can be emitted without acquiring execution authority.
	if scope, ok := engine.ClientScopeFromContext(ctx); ok {
		if scope.SessionID() != sessionID {
			return ""
		}
		return scope.ClientID()
	}
	md, err := engine.ClientMetadataFromContext(ctx)
	if err != nil || md.SessionID != sessionID {
		return ""
	}
	return md.ClientID
}

type telemetryOriginSpanProcessor struct {
	sessionID string
}

func (p telemetryOriginSpanProcessor) OnStart(ctx context.Context, span sdktrace.ReadWriteSpan) {
	if origin := telemetryOriginClientID(ctx, p.sessionID); origin != "" {
		span.SetAttributes(attribute.String(telemetryattrs.TelemetryOriginClientIDAttr, origin))
	}
}
func (telemetryOriginSpanProcessor) OnEnd(sdktrace.ReadOnlySpan)      {}
func (telemetryOriginSpanProcessor) Shutdown(context.Context) error   { return nil }
func (telemetryOriginSpanProcessor) ForceFlush(context.Context) error { return nil }

// sessionTracerResource is the resource of a session's spans: the engine's
// own resource (base, as for the session's logs) plus the session's own
// attributes (sessionResourceAttrs), and the Cloud engine marker on Cloud
// engines.
func sessionTracerResource(base *sdkresource.Resource, attrs []attribute.KeyValue, cloudEngine bool) (*sdkresource.Resource, error) {
	if cloudEngine {
		attrs = append(slices.Clip(attrs), attribute.Bool(telemetryattrs.CloudEngineAttr, true))
	}
	return withSessionResource(base, attrs)
}

// withSessionResource adds a session's own attributes to base.
func withSessionResource(base *sdkresource.Resource, attrs []attribute.KeyValue) (*sdkresource.Resource, error) {
	if len(attrs) == 0 {
		return base, nil
	}
	return sdkresource.Merge(base, sdkresource.NewSchemaless(attrs...))
}

// sessionResourceAttrs names, on every span and log record a session emits,
// the engine process (service.instance.id), the session, the engine's cache
// with its generation, and whether the engine runs with the remote cache. A
// span's dagger.io/cache.result.id then names one entry of one cache, sessions
// that share a trace stay apart, and a reader can tell the engines that report
// their cache to the remote cache from those that don't.
func (srv *Server) sessionResourceAttrs(sessionID string) []attribute.KeyValue {
	var attrs []attribute.KeyValue
	if srv.engineInstanceID != "" {
		attrs = append(attrs, semconv.ServiceInstanceID(srv.engineInstanceID))
	}
	if sessionID != "" {
		attrs = append(attrs, attribute.String(telemetryattrs.EngineSessionAttr, sessionID))
	}
	if srv.engineCache != nil {
		if identity := srv.engineCache.Identity(); identity.ID != "" {
			attrs = append(attrs, attribute.String(telemetryattrs.EngineCacheAttr, identity.String()))
		}
	}
	// The integration attaches before the server takes any request, so every
	// session of an engine with the remote cache names it, also one that
	// starts before the engine has connected to the service.
	if srv.remoteCacheAdapter != nil {
		attrs = append(attrs, attribute.Bool(telemetryattrs.EngineRemoteCacheAttr, true))
	}
	return attrs
}

type telemetryOriginLogProcessor struct {
	sessionID string
}

func (p telemetryOriginLogProcessor) OnEmit(ctx context.Context, rec *sdklog.Record) error {
	if origin := telemetryOriginClientID(ctx, p.sessionID); origin != "" {
		rec.AddAttributes(attribute.String(telemetryattrs.TelemetryOriginClientIDAttr, origin))
	}
	return nil
}
func (telemetryOriginLogProcessor) Shutdown(context.Context) error   { return nil }
func (telemetryOriginLogProcessor) ForceFlush(context.Context) error { return nil }
func (telemetryOriginLogProcessor) Enabled(context.Context, sdklog.EnabledParameters) bool {
	return true
}

func spanOriginClientID(span sdktrace.ReadOnlySpan) string {
	return originClientID(span.Attributes())
}

// originClientID is the telemetry origin client ID among a span's
// attributes.
func originClientID(attrs []attribute.KeyValue) string {
	for _, attr := range attrs {
		if string(attr.Key) == telemetryattrs.TelemetryOriginClientIDAttr && attr.Value.Type() == attribute.STRING {
			return attr.Value.AsString()
		}
	}
	return ""
}

func logOriginClientID(rec sdklog.Record) string {
	var origin string
	rec.WalkAttributes(func(attr attribute.KeyValue) bool {
		if attr.Key == telemetryattrs.TelemetryOriginClientIDAttr && attr.Value.Type() == attribute.STRING {
			origin = attr.Value.AsString()
			return false
		}
		return true
	})
	return origin
}

func withoutLogOrigin(rec sdklog.Record) sdklog.Record {
	clean := rec.Clone()
	attrs := make([]attribute.KeyValue, 0, rec.AttributesLen())
	rec.WalkAttributes(func(attr attribute.KeyValue) bool {
		if attr.Key != telemetryattrs.TelemetryOriginClientIDAttr {
			attrs = append(attrs, attr)
		}
		return true
	})
	clean.SetAttributes(attrs...)
	return clean
}

// classifyCallPayloadRecord identifies the call-payload log channel and
// returns the payload's recipe digest. Any record whose content type declares
// an encoded call belongs to this channel, even when malformed, so it can never
// fall through as an ordinary log record.
//
// The digest is read from the attribute the producer stamps alongside the
// body (telemetryattrs.CallPayloadDigestAttr) precisely so this hot path does
// not decode every body; the body is only decoded for records that lack it.
func classifyCallPayloadRecord(rec sdklog.Record) (digest string, payload bool, err error) {
	claimed := false
	rec.WalkAttributes(func(attr attribute.KeyValue) bool {
		switch attr.Key {
		case telemetry.ContentTypeAttr:
			claimed = attr.Value.Type() == attribute.STRING &&
				attr.Value.AsString() == telemetryattrs.CallPayloadContentType
		case telemetryattrs.CallPayloadDigestAttr:
			if attr.Value.Type() == attribute.STRING {
				digest = attr.Value.AsString()
			}
		}
		return true
	})
	if !claimed {
		return "", false, nil
	}
	if rec.Body().Type() != attribute.BYTESLICE {
		return "", true, fmt.Errorf("body must be bytes, got %s", rec.Body().Type())
	}
	if digest != "" {
		return digest, true, nil
	}
	decoded := new(callpbv1.Call)
	if err := proto.Unmarshal(rec.Body().AsByteSlice(), decoded); err != nil {
		return "", true, fmt.Errorf("decode call payload: %w", err)
	}
	if decoded.GetDigest() == "" {
		return "", true, fmt.Errorf("missing embedded digest")
	}
	return decoded.GetDigest(), true, nil
}

// controlPayloadKeyPrefix keys revisioned control records in the call payload
// delivery state, in a key space disjoint from recipe digests.
const controlPayloadKeyPrefix = "control:"

type sessionSpanExporter struct {
	sess *daggerSession
	ps   *PubSub
}

// ExportSpans fans spans out to the per-client DBs on each span's route.
// Each span is encoded into a DB row once, and that row is written to every
// target on its route.
//
// A call span (one carrying its frame as dagger.io/dag.call) is also the
// delivery of that frame's payload, so it settles the same per-(digest,
// target) state the log exporter does: the targets it takes are marked
// delivered once their DB appended the span, or released when the write
// failed, so the protected span processor's retry — or a later closure walk
// over the log lane — can still deliver the frame. Unlike payload logs, the
// span itself is written to every target on its route regardless: it is
// also the span, and a repeated snapshot is harmless.
func (exp sessionSpanExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	// A span that cannot be routed is skipped, not fatal: a missing or
	// unknown origin never resolves on retry, and failing the batch would
	// have the protected call span processor retry it and then drop its
	// routable siblings too. Only store writes, which can succeed on retry,
	// fail the batch.
	if wcprof.GloballyEnabled() || exp.sess.wcprofEnabled {
		rctx := ctx
		if exp.sess.wcprofEnabled {
			rctx = wcprof.ContextWithProfiling(ctx)
		}
		recordReportedSpans(rctx, spans)
	}
	// A span's attributes are read once: each read copies them.
	type routedSpan struct {
		span  sdktrace.ReadOnlySpan
		attrs []attribute.KeyValue
	}
	routed := make([]routedSpan, 0, len(spans))
	routes := make([][]string, 0, len(spans))
	payloadsByTarget := map[string][]string{}
	spansPerTarget := map[string]int{}
	for _, span := range spans {
		attrs := span.Attributes()
		origin := originClientID(attrs)
		if origin == "" {
			slog.Warn("dropping span without telemetry origin client ID", "span", span.SpanContext().SpanID(), "name", span.Name())
			continue
		}
		route, err := exp.sess.telemetryRouteOriginClientID(origin)
		if err != nil {
			slog.Warn("dropping unroutable span", "origin", origin, "span", span.SpanContext().SpanID(), "name", span.Name(), "err", err)
			continue
		}
		if digest, ok := enginetel.CallAttrsDigest(attrs); ok && digest != "" {
			// Taking is also the in-batch dedupe: a second snapshot of the
			// same call finds its targets already owned by the first.
			for _, target := range exp.sess.takeCallPayloadForWrite(digest, route) {
				payloadsByTarget[target] = append(payloadsByTarget[target], digest)
			}
		}
		routed = append(routed, routedSpan{span: span, attrs: attrs})
		routes = append(routes, route)
		for _, target := range route {
			spansPerTarget[target]++
		}
	}
	// Each target gets its own slice: appending assigns row IDs in place.
	// The rows' encoded fields are shared, and never modified once written.
	// Every target on a route gets an entry, even with no rows, so the
	// payloads taken for it are settled.
	// Each slice is sized once, for all its target's spans: rows are large,
	// and regrowing copies them.
	enc := newSpanRowEncoder()
	byTarget := make(map[string][]clientdb.Span, len(spansPerTarget))
	for target, n := range spansPerTarget {
		byTarget[target] = make([]clientdb.Span, 0, n)
	}
	errByTarget := map[string]error{}
	for i, r := range routed {
		encoded := enc.encode(r.span, r.attrs)
		for _, target := range routes[i] {
			targetRows := byTarget[target]
			switch {
			case encoded.err != nil:
				if errByTarget[target] == nil {
					errByTarget[target] = encoded.err
				}
			case encoded.ok:
				targetRows = append(targetRows, encoded.row)
			}
			byTarget[target] = targetRows
		}
	}
	final := enginetel.IsFinalExportAttempt(ctx)
	var eg errgroup.Group
	for target, targetRows := range byTarget {
		eg.Go(func() error {
			err := errByTarget[target]
			if err == nil {
				err = exp.ps.appendSpans(ctx, target, targetRows)
			}
			for _, digest := range payloadsByTarget[target] {
				exp.sess.settleCallPayload(digest, []string{target}, err == nil, final)
			}
			if err != nil {
				return fmt.Errorf("export spans to %s: %w", target, err)
			}
			return nil
		})
	}
	return eg.Wait()
}

func (sessionSpanExporter) ForceFlush(context.Context) error { return nil }
func (sessionSpanExporter) Shutdown(context.Context) error   { return nil }

type sessionLogExporter struct {
	sess *daggerSession
	ps   *PubSub
}

// routedLogRow is one record's row, encoded without its origin stamp, with
// the record's delivery route resolved, ready to fan out.
type routedLogRow struct {
	row     clientdb.Log
	err     error // the row's encoding failed: its targets' writes fail
	route   []string
	digest  string // non-empty for call payload records
	control bool
}

// Export fans records out to the per-client DBs on each record's route.
//
// Call payloads are the exception to plain fan-out: each (digest, target) is
// written at most once per session. The exporter takes exclusive ownership of
// the targets that still need a digest under the session's callPayloadMu —
// atomic per digest, never held across I/O, so exports from the payload
// processor, the ordinary processor and nested clients' /v1/logs POSTs all
// proceed in parallel — writes, then settles: delivered on success, released
// on failure so the payload processor's retry (or a later closure walk) can
// fill the gap without ever duplicating a row that did land.
func (exp sessionLogExporter) Export(ctx context.Context, records []sdklog.Record) error {
	// A record that cannot be classified or routed is skipped, not fatal: a
	// missing or unknown origin never resolves on retry, and failing the whole
	// batch would have the payload processor retry it for seconds and then
	// drop its routable siblings too — with their producer claims still held,
	// so no later walk could re-emit them either. The same holds for a
	// malformed control record: failing its batch would drop other agents'
	// revisions with it. Only store writes, which can succeed on retry, fail
	// the batch.
	enc := newLogRowEncoder()
	routed := make([]routedLogRow, 0, len(records))
	for i := range records {
		rec := &records[i]
		digest, payload, err := classifyCallPayloadRecord(*rec)
		if err != nil {
			slog.Warn("dropping malformed call payload record", "err", err)
			continue
		}
		control := agentcontrol.IsRecord(*rec)
		origin := logOriginClientID(*rec)
		if origin == "" {
			slog.Warn("dropping log record without telemetry origin client ID", "payload", payload, "control", control, "digest", digest)
			continue
		}
		route, err := exp.sess.telemetryRouteOriginClientID(origin)
		if err != nil {
			slog.Warn("dropping unroutable log record", "origin", origin, "payload", payload, "control", control, "digest", digest, "err", err)
			continue
		}
		if control {
			a, edge, err := agentcontrol.Decode(*rec)
			if err != nil {
				slog.Warn("dropping malformed control record", "origin", origin, "err", err)
				continue
			}
			var ns agentcontrol.Namespace
			var projection any
			if a != nil {
				ns, projection = a.Namespace, a
			} else {
				ns, projection = edge.Namespace, edge
			}
			if ns.Session != exp.sess.sessionID || ns.Trace != rec.TraceID().String() {
				slog.Warn("dropping control record outside its emission session/trace",
					"origin", origin,
					"session", ns.Session, "trace", ns.Trace,
					"emissionSession", exp.sess.sessionID, "emissionTrace", rec.TraceID().String())
				continue
			}
			if err := exp.sess.ensureArchive(ns.Trace); err != nil {
				// Archive availability is not authority to suppress the live roster.
				// The registration failure is retained separately for finalization.
				slog.Warn("register agent archive", "err", err)
			}
			encoded, err := json.Marshal(projection)
			if err != nil {
				slog.Warn("dropping unencodable control record", "origin", origin, "err", err)
				continue
			}
			digest = fmt.Sprintf("%s%x", controlPayloadKeyPrefix, sha256.Sum256(encoded))
			payload = true // reuse post-persistence per-target settlement, in a disjoint key space
		}
		if !payload {
			digest = ""
		}
		// The row is written to every target on the route: encode it once,
		// without the origin, which the stores are already routed by.
		clean := withoutLogOrigin(*rec)
		row, err := enc.row(&clean)
		if err != nil {
			err = fmt.Errorf("prepare log record %v: %w", clean, err)
		}
		routed = append(routed, routedLogRow{row: row, err: err, route: route, digest: digest, control: control})
	}

	for i := range routed {
		if r := &routed[i]; r.digest != "" {
			// Taking is also the in-batch dedupe: a second copy of the same
			// digest finds its targets already owned by the first.
			r.route = exp.sess.takeCallPayloadForWrite(r.digest, r.route)
		}
	}
	// Each target gets its own slice, sized once: appending assigns row IDs
	// in place. The rows' encoded fields are shared, and never modified once
	// written.
	rowsPerTarget := map[string]int{}
	for _, r := range routed {
		for _, target := range r.route {
			rowsPerTarget[target]++
		}
	}
	byTarget := make(map[string][]clientdb.Log, len(rowsPerTarget))
	for target, n := range rowsPerTarget {
		byTarget[target] = make([]clientdb.Log, 0, n)
	}
	payloadsByTarget := map[string][]string{}
	controlTargets := map[string]bool{}
	errByTarget := map[string]error{}
	for _, r := range routed {
		for _, target := range r.route {
			switch {
			case r.err != nil:
				if errByTarget[target] == nil {
					errByTarget[target] = r.err
				}
			default:
				byTarget[target] = append(byTarget[target], r.row)
			}
			if r.digest != "" {
				payloadsByTarget[target] = append(payloadsByTarget[target], r.digest)
			}
			if r.control {
				controlTargets[target] = true
			}
		}
	}

	final := enginetel.IsFinalExportAttempt(ctx)
	var eg errgroup.Group
	for target, targetRows := range byTarget {
		eg.Go(func() error {
			err := errByTarget[target]
			if err == nil {
				err = exp.ps.appendLogs(ctx, target, targetRows, controlTargets[target])
			}
			for _, digest := range payloadsByTarget[target] {
				exp.sess.settleCallPayload(digest, []string{target}, err == nil, final)
			}
			if err != nil {
				return fmt.Errorf("export logs to %s: %w", target, err)
			}
			return nil
		})
	}
	return eg.Wait()
}

func (sessionLogExporter) ForceFlush(context.Context) error { return nil }
func (sessionLogExporter) Shutdown(context.Context) error   { return nil }

// controlAfterCallsExporter persists the call frames queued before a batch of
// agent control records ahead of the records themselves. A control record
// names a committed recipe whose frames ride other lanes — call spans and
// payload logs, each on its own protected processor — and nothing else orders
// those lanes against the control lane. Draining them first means a control
// row never lands before the frames that preceded it, so the tail flush its
// write triggers (clientLogs.Export) also puts them on file: an engine killed
// right after cannot leave an unsealed archive naming a conversation it never
// persisted. Control records are rare, so the extra drains are cheap.
type controlAfterCallsExporter struct {
	next  sdklog.Exporter
	calls []func(context.Context) error
}

func (exp controlAfterCallsExporter) Export(ctx context.Context, records []sdklog.Record) error {
	for _, flush := range exp.calls {
		if err := flush(ctx); err != nil {
			// The control records still go out: withholding them would lose
			// the roster too. Whatever this drain could not deliver stays
			// with its protected processor, retried or, once dropped,
			// reported by its Shutdown.
			slog.Warn("call telemetry not persisted ahead of agent control records", "err", err)
		}
	}
	return exp.next.Export(ctx, records)
}

func (exp controlAfterCallsExporter) ForceFlush(ctx context.Context) error {
	return exp.next.ForceFlush(ctx)
}

func (exp controlAfterCallsExporter) Shutdown(ctx context.Context) error {
	return exp.next.Shutdown(ctx)
}

// clientMetricExporter binds one live client's metric stream to its immutable
// record. Measurements therefore need no routing attribute: each provider
// aggregates one client's work, and export resolves that record's current
// origin-to-ancestor route without retaining any ancestor runtime.
type clientMetricExporter struct {
	record *clientRecord
	ps     *PubSub
}

func (exp clientMetricExporter) Temporality(sdkmetric.InstrumentKind) metricdata.Temporality {
	return metricdata.DeltaTemporality
}

func (exp clientMetricExporter) Aggregation(sdkmetric.InstrumentKind) sdkmetric.Aggregation {
	return sdkmetric.AggregationDefault{}
}

func (exp clientMetricExporter) Export(ctx context.Context, metrics *metricdata.ResourceMetrics) error {
	if metrics == nil || len(metrics.ScopeMetrics) == 0 {
		return nil
	}
	route, err := exp.record.daggerSession.telemetryRouteClientIDs(exp.record)
	if err != nil {
		return err
	}
	var eg errgroup.Group
	for _, target := range route {
		eg.Go(func() error {
			if err := exp.ps.Metrics(target).Export(ctx, metrics); err != nil {
				return fmt.Errorf("export metrics to %s: %w", target, err)
			}
			return nil
		})
	}
	return eg.Wait()
}

func (clientMetricExporter) ForceFlush(context.Context) error { return nil }
func (clientMetricExporter) Shutdown(context.Context) error   { return nil }

// originSpanExporter and originLogExporter adapt telemetry delivered without an
// emission context (incoming OTLP and cloud scale-out) into the same stamped,
// session-owned routing path.
type originSpanExporter struct {
	origin string
	next   sdktrace.SpanExporter
}

type originReadOnlySpan struct {
	sdktrace.ReadOnlySpan
	attrs []attribute.KeyValue
}

func (span originReadOnlySpan) Attributes() []attribute.KeyValue { return span.attrs }

func withSpanOrigin(span sdktrace.ReadOnlySpan, origin string) sdktrace.ReadOnlySpan {
	attrs := make([]attribute.KeyValue, 0, len(span.Attributes())+1)
	for _, attr := range span.Attributes() {
		if string(attr.Key) != telemetryattrs.TelemetryOriginClientIDAttr {
			attrs = append(attrs, attr)
		}
	}
	attrs = append(attrs, attribute.String(telemetryattrs.TelemetryOriginClientIDAttr, origin))
	return originReadOnlySpan{ReadOnlySpan: span, attrs: attrs}
}

func (exp originSpanExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	stamped := make([]sdktrace.ReadOnlySpan, len(spans))
	for i, span := range spans {
		stamped[i] = withSpanOrigin(span, exp.origin)
	}
	return exp.next.ExportSpans(ctx, stamped)
}
func (originSpanExporter) ForceFlush(context.Context) error       { return nil }
func (exp originSpanExporter) Shutdown(ctx context.Context) error { return exp.next.Shutdown(ctx) }

type originLogExporter struct {
	origin string
	next   sdklog.Exporter
}

func (exp originLogExporter) Export(ctx context.Context, records []sdklog.Record) error {
	stamped := make([]sdklog.Record, len(records))
	for i := range records {
		stamped[i] = records[i].Clone()
		stamped[i].AddAttributes(attribute.String(telemetryattrs.TelemetryOriginClientIDAttr, exp.origin))
	}
	return exp.next.Export(ctx, stamped)
}
func (exp originLogExporter) ForceFlush(ctx context.Context) error { return exp.next.ForceFlush(ctx) }
func (exp originLogExporter) Shutdown(ctx context.Context) error   { return exp.next.Shutdown(ctx) }

type PubSub struct {
	srv *Server
	mux http.Handler
}

func NewPubSub(srv *Server) *PubSub {
	mux := http.NewServeMux()
	ps := &PubSub{
		srv: srv,
		mux: mux,
	}
	mux.HandleFunc("POST /v1/traces", ps.TracesHandler)
	mux.HandleFunc("POST /v1/logs", ps.LogsHandler)
	mux.HandleFunc("POST /v1/metrics", ps.MetricsHandler)
	return ps
}

func (ps *PubSub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ps.mux.ServeHTTP(w, r)
}

func (ps *PubSub) TracesHandler(rw http.ResponseWriter, r *http.Request) {
	sessionID := r.Header.Get("X-Dagger-Session-ID")
	clientID := r.Header.Get("X-Dagger-Client-ID")
	record, err := ps.srv.clientRecordFromIDs(sessionID, clientID)
	if err != nil {
		slog.Warn("error getting client", "err", err)
		http.Error(rw, err.Error(), http.StatusBadRequest)
		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		slog.Warn("error reading body", "err", err)
		http.Error(rw, err.Error(), http.StatusBadRequest)
		return
	}

	var req coltracepb.ExportTraceServiceRequest
	if err := proto.Unmarshal(body, &req); err != nil {
		slog.Error("error unmarshalling trace request", "payload", string(body), "error", err)
		http.Error(rw, err.Error(), http.StatusBadRequest)
		return
	}

	// Foreign OTLP: fill in the optional fields otel-go's conversion would
	// dereference (see engine/telemetry/otlpnormalize.go).
	enginetel.NormalizeTraceRequest(&req)
	if host := r.Header.Get(enginetel.WcprofHostHeader); host != "" {
		enginetel.StampWcprofHost(&req, host)
	}
	spans := telemetry.SpansFromPB(req.ResourceSpans)
	slog.Debug("exporting spans", "spans", len(spans), "origin", clientID)

	start := time.Now()
	exporter := record.daggerSession.postedSpanExporter(clientID)
	if err := exporter.ExportSpans(r.Context(), spans); err != nil {
		slog.Error("error exporting spans", "err", err, "duration", time.Since(start))
		http.Error(rw, err.Error(), http.StatusInternalServerError)
		return
	}
	if elapsed := time.Since(start); elapsed > slowTelemetryOp {
		slog.Warn("slow span fan-out", "from", record.clientID, "spans", len(spans), "duration", elapsed)
	}

	rw.WriteHeader(http.StatusCreated)
}

func (ps *PubSub) LogsHandler(rw http.ResponseWriter, r *http.Request) {
	sessionID := r.Header.Get("X-Dagger-Session-ID")
	clientID := r.Header.Get("X-Dagger-Client-ID")
	record, err := ps.srv.clientRecordFromIDs(sessionID, clientID)
	if err != nil {
		slog.Warn("error getting client", "err", err)
		http.Error(rw, err.Error(), http.StatusBadRequest)
		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		slog.Warn("error reading body", "err", err)
		http.Error(rw, err.Error(), http.StatusBadRequest)
		return
	}

	var req collogspb.ExportLogsServiceRequest
	if err := proto.Unmarshal(body, &req); err != nil {
		slog.Error("error unmarshalling logs request", "payload", string(body), "error", err)
		http.Error(rw, err.Error(), http.StatusBadRequest)
		return
	}

	slog.Debug("exporting logs", "origin", clientID)

	enginetel.NormalizeLogsRequest(&req) // foreign OTLP, as for traces
	start := time.Now()
	exporter := record.daggerSession.postedLogExporter(clientID)
	if err := telemetry.ReexportLogsFromPB(r.Context(), exporter, req.GetResourceLogs()); err != nil {
		slog.Error("error exporting logs", "err", err, "duration", time.Since(start))
		http.Error(rw, err.Error(), http.StatusInternalServerError)
		return
	}
	if elapsed := time.Since(start); elapsed > slowTelemetryOp {
		slog.Warn("slow log fan-out", "from", record.clientID, "duration", elapsed)
	}

	rw.WriteHeader(http.StatusCreated)
}

func (ps *PubSub) MetricsHandler(rw http.ResponseWriter, r *http.Request) {
	sessionID := r.Header.Get("X-Dagger-Session-ID")
	clientID := r.Header.Get("X-Dagger-Client-ID")
	record, err := ps.srv.clientRecordFromIDs(sessionID, clientID)
	if err != nil {
		slog.Warn("error getting client", "err", err)
		http.Error(rw, err.Error(), http.StatusBadRequest)
		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		slog.Warn("error reading body", "err", err)
		http.Error(rw, err.Error(), http.StatusBadRequest)
		return
	}

	var req colmetricspb.ExportMetricsServiceRequest
	if err := proto.Unmarshal(body, &req); err != nil {
		slog.Error("error unmarshalling metrics request", "payload", string(body), "error", err)
		http.Error(rw, err.Error(), http.StatusBadRequest)
		return
	}

	slog.Debug("exporting metrics", "origin", clientID)

	enginetel.NormalizeMetricsRequest(&req) // foreign OTLP, as for traces
	start := time.Now()
	exporters := record.daggerSession.postedMetricExporters(clientMetricExporter{record: record, ps: ps})
	if err := enginetel.ReexportMetricsFromPB(r.Context(), exporters, &req); err != nil {
		slog.Error("error exporting metrics", "err", err, "duration", time.Since(start))
		http.Error(rw, err.Error(), http.StatusInternalServerError)
		return
	}
	if elapsed := time.Since(start); elapsed > slowTelemetryOp {
		slog.Warn("slow metric fan-out", "from", record.clientID, "duration", elapsed)
	}

	rw.WriteHeader(http.StatusCreated)
}

const otlpBatchSize = 1000

// slowTelemetryOp flags telemetry DB operations slow enough to threaten a
// client's shutdown budget (the CLI allows 10s for the whole shutdown drain).
const slowTelemetryOp = 1 * time.Second

// logTelemetryWrite records how a client-DB write batch of N rows spent its
// time. open says where opening the client's store went. appendDuration is the
// in-memory append including any hard-cap wait, and flushDuration the write of
// the tails to their files that agent control rows ask for, which is zero for
// any other write. capWaitDuration isolates the append's backpressure, while
// spillLag reports the tail waiting for the background spiller when Append
// returned. A slow write also reports where its time went: the open's waits,
// the append's wait for the stream's mutex and its index, and the spiller's
// appends to its file, as of when Append returned (a long one does not say the
// disk was slow: it also encodes the rows and indexes them).
func logTelemetryWrite(clientID, what string, rows int, totalStart time.Time, open clientdb.OpenTimings, appendDuration, flushDuration time.Duration, stats clientdb.AppendStats, err error) {
	total := time.Since(totalStart)
	lg := slog.With(
		"client", clientID,
		"what", what,
		"rows", rows,
		"duration", total,
		"appendDuration", appendDuration,
		"capWaitDuration", stats.CapWaitDuration,
		"capWaitEngaged", stats.CapWaitDuration > 0,
		"spillLagRows", stats.SpillLagRows,
		"spillLagBytes", stats.SpillLagBytes,
		"error", err,
	)
	switch {
	case total > slowTelemetryOp:
		lg.With(
			"openLockWait", open.LockWait,
			"openDuration", open.Open,
			"streamLockWait", stats.LockWait,
			"indexDuration", stats.IndexDuration,
			"flushDuration", flushDuration,
			"spillAppendRunning", stats.SpillAppendRunning,
			"spillLastAppend", stats.SpillLastAppend,
		).Warn("slow client DB telemetry write")
	case total > 100*time.Millisecond || rows >= 100:
		lg.Debug("client DB telemetry write")
	default:
		lg.ExtraDebug("client DB telemetry write")
	}
}

// fetchSpanBatch reads up to limit span rows after the since cursor as one
// OTLP request. rows counts every row read and next is the last one's ID, so
// the caller advances past all of them; keep, when set, selects the rows the
// request carries. With no rows left it returns since, no request and 0.
func fetchSpanBatch(ctx context.Context, db *clientdb.DB, since int64, limit int, keep func(*clientdb.Span) bool) (next int64, req *coltracepb.ExportTraceServiceRequest, rows int, err error) {
	next, kept, rows, err := fetchSpanRows(ctx, db, since, limit, keep)
	if err != nil || rows == 0 {
		return next, nil, rows, err
	}
	return next, &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: clientdb.SpansToPB(kept),
	}, rows, nil
}

// fetchSpanRows is fetchSpanBatch with the kept rows themselves in place of
// their OTLP request.
func fetchSpanRows(ctx context.Context, db *clientdb.DB, since int64, limit int, keep func(*clientdb.Span) bool) (next int64, kept []clientdb.Span, rows int, err error) {
	spans, err := db.Read().SelectSpansSince(ctx, clientdb.SelectSpansSinceParams{
		ID:    since,
		Limit: int64(limit),
	})
	if err != nil {
		return 0, nil, 0, fmt.Errorf("select spans: %w", err)
	}
	if len(spans) == 0 {
		return since, nil, 0, nil
	}
	return spans[len(spans)-1].ID, keptRows(spans, keep), len(spans), nil
}

// keptRows returns the rows keep selects, or all of them when keep is nil.
func keptRows[Row any](rows []Row, keep func(*Row) bool) []Row {
	if keep == nil {
		return rows
	}
	kept := make([]Row, 0, len(rows))
	for i := range rows {
		if keep(&rows[i]) {
			kept = append(kept, rows[i])
		}
	}
	return kept
}

// fetchLogBatch is fetchSpanBatch for log records.
func fetchLogBatch(ctx context.Context, db *clientdb.DB, since int64, limit int, keep func(*clientdb.Log) bool) (next int64, req *collogspb.ExportLogsServiceRequest, rows int, err error) {
	next, kept, rows, err := fetchLogRows(ctx, db, since, limit, keep)
	if err != nil || rows == 0 {
		return next, nil, rows, err
	}
	return next, &collogspb.ExportLogsServiceRequest{
		ResourceLogs: clientdb.LogsToPB(kept),
	}, rows, nil
}

// fetchLogRows is fetchSpanRows for log records.
func fetchLogRows(ctx context.Context, db *clientdb.DB, since int64, limit int, keep func(*clientdb.Log) bool) (next int64, kept []clientdb.Log, rows int, err error) {
	logs, err := db.Read().SelectLogsSince(ctx, clientdb.SelectLogsSinceParams{
		ID:    since,
		Limit: int64(limit),
	})
	if err != nil {
		return 0, nil, 0, fmt.Errorf("select logs: %w", err)
	}
	if len(logs) == 0 {
		return since, nil, 0, nil
	}
	return logs[len(logs)-1].ID, keptRows(logs, keep), len(logs), nil
}

// streamViewerID returns the client a telemetry stream is for. The stream
// leaves out the rows ingested from that client, which it has already. It is
// the client of record, except in a session telemetry stream, which reads the
// main client's store for whichever client subscribed: that client's own
// ingested rows are in the main client's store too, and so are the main
// client's, which the subscriber has not seen.
func streamViewerID(r *http.Request, record *clientRecord) string {
	if r.Header.Get(engine.SessionTelemetryHeader) == "true" {
		if md, err := engine.ClientMetadataFromHTTPHeaders(r.Header); err == nil && md.ClientID != "" {
			return md.ClientID
		}
	}
	return record.clientID
}

func (ps *PubSub) TracesSubscribeHandler(w http.ResponseWriter, r *http.Request, record *clientRecord) error {
	keep := streamedSpanRow(streamViewerID(r, record))
	return ps.streamHandler(w, r, record, func(ctx context.Context, db *clientdb.DB, since int64, limit int) (int64, streamEncoder, int, error) {
		return fetchTraceStreamBatchFiltered(ctx, db, since, limit, keep)
	})
}

// fetchTraceStreamBatch is the trace stream's streamFetcher. Its binary
// frames are written from the stored rows, without building the request's
// messages first.
func fetchTraceStreamBatch(ctx context.Context, db *clientdb.DB, since int64, limit int) (int64, streamEncoder, int, error) {
	return fetchTraceStreamBatchFiltered(ctx, db, since, limit, nil)
}

func fetchTraceStreamBatchFiltered(ctx context.Context, db *clientdb.DB, since int64, limit int, keep func(*clientdb.Span) bool) (int64, streamEncoder, int, error) {
	next, spans, rows, err := fetchSpanRows(ctx, db, since, limit, keep)
	if err != nil || rows == 0 {
		return next, nil, rows, err
	}
	return next, func(buf []byte, binary bool) ([]byte, error) {
		if binary {
			return clientdb.AppendTraceRequestPB(buf, spans)
		}
		return protojson.MarshalOptions{}.MarshalAppend(buf, &coltracepb.ExportTraceServiceRequest{
			ResourceSpans: clientdb.SpansToPB(spans),
		})
	}, rows, nil
}

func (ps *PubSub) LogsSubscribeHandler(w http.ResponseWriter, r *http.Request, record *clientRecord) error {
	keep := streamedLogRow(streamViewerID(r, record))
	if r.URL.Query().Get(enginetel.LiveDisplayParam) == enginetel.LiveDisplayPresence {
		return ps.serveLiveStream(w, r, record, presenceLogFetcher(keep), enginetel.MaxLivePayloadSize, liveStreamOptions{indexed: true})
	}
	return ps.streamHandler(w, r, record, func(ctx context.Context, db *clientdb.DB, since int64, limit int) (int64, streamEncoder, int, error) {
		return fetchLogStreamBatchFiltered(ctx, db, since, limit, keep)
	})
}

// fetchLogStreamBatchFiltered is fetchTraceStreamBatch for the log records
// keep accepts.
func fetchLogStreamBatchFiltered(ctx context.Context, db *clientdb.DB, since int64, limit int, keep func(*clientdb.Log) bool) (int64, streamEncoder, int, error) {
	next, logs, rows, err := fetchLogRows(ctx, db, since, limit, keep)
	if err != nil || rows == 0 {
		return next, nil, rows, err
	}
	return next, func(buf []byte, binary bool) ([]byte, error) {
		if binary {
			return clientdb.AppendLogsRequestPB(buf, logs)
		}
		return protojson.MarshalOptions{}.MarshalAppend(buf, &collogspb.ExportLogsServiceRequest{
			ResourceLogs: clientdb.LogsToPB(logs),
		})
	}, rows, nil
}

func (ps *PubSub) MetricsSubscribeHandler(w http.ResponseWriter, r *http.Request, record *clientRecord) error {
	keep := streamedMetricRow(streamViewerID(r, record))
	return ps.streamHandler(w, r, record, func(ctx context.Context, db *clientdb.DB, since int64, limit int) (int64, streamEncoder, int, error) {
		metrics, err := db.Read().SelectMetricsSince(ctx, clientdb.SelectMetricsSinceParams{
			ID:    since,
			Limit: int64(limit),
		})
		if err != nil {
			return 0, nil, 0, fmt.Errorf("select metrics: %w", err)
		}
		if len(metrics) == 0 {
			return since, nil, 0, nil
		}
		since = metrics[len(metrics)-1].ID
		kept := make([]clientdb.Metric, 0, len(metrics))
		for i := range metrics {
			if keep(&metrics[i]) {
				kept = append(kept, metrics[i])
			}
		}
		return since, encodeMessage(&colmetricspb.ExportMetricsServiceRequest{
			ResourceMetrics: clientdb.MetricsToPB(kept),
		}), len(metrics), nil
	})
}

// encodedSpanRow is one span encoded as a client DB row. ok is false when
// the span could not be encoded and is skipped; err is set when encoding it
// panicked, which fails the export to every client the span goes to.
type encodedSpanRow struct {
	row clientdb.Span
	ok  bool
	err error
}

// spanRowEncoder encodes spans as client DB rows. A session's spans mostly
// share one trace, one resource and a few instrumentation scopes, so it
// encodes each distinct one once and shares it between the rows that carry
// it.
type spanRowEncoder struct {
	traceIDs map[trace.TraceID]string
	// A resource's encoding is its attributes alone.
	resources map[attribute.Distinct][]byte
	scopes    map[instrumentation.Scope][]byte
}

func newSpanRowEncoder() *spanRowEncoder {
	return &spanRowEncoder{
		traceIDs:  map[trace.TraceID]string{},
		resources: map[attribute.Distinct][]byte{},
		scopes:    map[instrumentation.Scope][]byte{},
	}
}

// encode encodes span as a DB row, turning a panic into an error. Spans
// posted over OTLP are decoded lazily (otel.SpansFromPB), so a malformed
// field only blows up when encoding reads it -- here, on the span
// processor's goroutine, outside the HTTP handler's recovery, where a panic
// would take the whole engine down. The payload is normalized first
// (enginetel.NormalizeTraceRequest); this is the backstop for whatever that
// does not anticipate, failing just the exports that carry the span.
func (enc *spanRowEncoder) encode(span sdktrace.ReadOnlySpan, attrs []attribute.KeyValue) (encoded encodedSpanRow) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("panic exporting span", "panic", r, "stack", string(debug.Stack()))
			encoded = encodedSpanRow{err: fmt.Errorf("panic exporting span: %v", r)}
		}
	}()
	row, ok := enc.row(span, attrs)
	return encodedSpanRow{row: row, ok: ok}
}

// row encodes span as a DB row, with attrs, its attributes, written without
// its origin: the store's rows are already routed by it.
func (enc *spanRowEncoder) row(span sdktrace.ReadOnlySpan, attrs []attribute.KeyValue) (clientdb.Span, bool) {
	tid := span.SpanContext().TraceID()
	traceID, ok := enc.traceIDs[tid]
	if !ok {
		traceID = tid.String()
		enc.traceIDs[tid] = traceID
	}
	spanID := span.SpanContext().SpanID().String()
	traceState := span.SpanContext().TraceState().String()
	parentSpanID := span.Parent().SpanID().String()
	flags := int64(span.SpanContext().TraceFlags())
	name := span.Name()
	kind := span.SpanKind().String()
	startTime := span.StartTime().UnixNano()
	endTime := sql.NullInt64{
		Int64: span.EndTime().UnixNano(),
		Valid: !span.EndTime().IsZero(),
	}
	if span.EndTime().Before(span.StartTime()) {
		endTime.Int64 = 0
		endTime.Valid = false
	}
	attributes, err := clientdb.MarshalKeyValueList(attrs, telemetryattrs.TelemetryOriginClientIDAttr)
	if err != nil {
		slog.Warn("failed to marshal attributes", "error", err)
		return clientdb.Span{}, false
	}
	droppedAttributesCount := int64(span.DroppedAttributes())
	events, err := clientdb.MarshalEventList(span.Events())
	if err != nil {
		slog.Warn("failed to marshal events", "error", err)
		return clientdb.Span{}, false
	}
	droppedEventsCount := int64(span.DroppedEvents())
	links, err := clientdb.MarshalProtoList(telemetry.SpanLinksToPB(span.Links()))
	if err != nil {
		slog.Warn("failed to marshal links", "error", err)
		return clientdb.Span{}, false
	}
	droppedLinksCount := int64(span.DroppedLinks())
	statusCode := int64(span.Status().Code)
	statusMessage := span.Status().Description
	scope := span.InstrumentationScope()
	instrumentationScope, ok := enc.scopes[scope]
	if !ok {
		instrumentationScope, err = proto.Marshal(telemetry.InstrumentationScopeToPB(scope))
		if err != nil {
			slog.Warn("failed to marshal instrumentation scope", "error", err)
			return clientdb.Span{}, false
		}
		enc.scopes[scope] = instrumentationScope
	}
	res := span.Resource()
	resource, ok := enc.resources[res.Equivalent()]
	if !ok {
		resource, err = proto.Marshal(telemetry.ResourcePtrToPB(res))
		if err != nil {
			slog.Warn("failed to marshal resource", "error", err)
			return clientdb.Span{}, false
		}
		enc.resources[res.Equivalent()] = resource
	}

	return clientdb.Span{
		TraceID:    traceID,
		SpanID:     spanID,
		TraceState: traceState,
		ParentSpanID: sql.NullString{
			String: parentSpanID,
			Valid:  span.Parent().IsValid(),
		},
		Flags:                  flags,
		Name:                   name,
		Kind:                   kind,
		StartTime:              startTime,
		EndTime:                endTime,
		Attributes:             attributes,
		DroppedAttributesCount: droppedAttributesCount,
		Events:                 events,
		DroppedEventsCount:     droppedEventsCount,
		Links:                  links,
		DroppedLinksCount:      droppedLinksCount,
		StatusCode:             statusCode,
		StatusMessage:          statusMessage,
		InstrumentationScope:   instrumentationScope,
		Resource:               resource,
	}, true
}

// appendSpans writes span rows to a client's DB.
func (ps *PubSub) appendSpans(ctx context.Context, clientID string, rows []clientdb.Span) error {
	slog.ExtraDebug("pubsub exporting spans", "client", clientID, "count", len(rows))
	start := time.Now()

	db, open, err := ps.srv.clientDBs.OpenForAppendTimed(ctx, clientID)
	if err != nil {
		return fmt.Errorf("get telemetry db: %w", err)
	}
	defer db.Close()

	appendStart := time.Now()
	stats, appendErr := db.AppendSpans(rows)
	logTelemetryWrite(clientID, "spans", len(rows), start, open, time.Since(appendStart), 0, stats, appendErr)
	if appendErr != nil {
		return appendErr
	}

	return nil
}

func (ps *PubSub) Logs(clientID string) sdklog.Exporter {
	return clientLogs{
		PubSub:   ps,
		clientID: clientID,
	}
}

type clientLogs struct {
	*PubSub
	clientID string
}

var _ sdklog.Exporter = clientLogs{}

func (ps clientLogs) Export(ctx context.Context, logs []sdklog.Record) error {
	enc := newLogRowEncoder()
	inserts := make([]clientdb.Log, 0, len(logs))
	for i := range logs {
		insert, err := enc.row(&logs[i])
		if err != nil {
			return fmt.Errorf("prepare log record %v: %w", logs[i], err)
		}
		inserts = append(inserts, insert)
	}
	return ps.appendLogs(ctx, ps.clientID, inserts, hasControlRecord(logs))
}

// appendLogs writes log rows to a client's DB. control reports that they
// include agent control rows, which are put on file right away.
func (ps *PubSub) appendLogs(ctx context.Context, clientID string, rows []clientdb.Log, control bool) error {
	slog.ExtraDebug("pubsub exporting logs", "client", clientID, "count", len(rows))
	start := time.Now()

	db, open, err := ps.srv.clientDBs.OpenForAppendTimed(ctx, clientID)
	if err != nil {
		return fmt.Errorf("get telemetry db: %w", err)
	}
	defer db.Close()

	appendStart := time.Now()
	stats, appendErr := db.AppendLogs(rows)
	appendDuration := time.Since(appendStart)
	var flushDuration time.Duration
	if appendErr == nil && control {
		// Agent control rows must reach the file before the engine can be
		// killed, or an unsealed archive has no roster to restore from. A
		// write is enough for that; fsync is left to the session-end seal.
		//
		// Only control rows (rare, agent sessions only) pay for this: every
		// call emits payloads, and flushing for them would drain the
		// in-memory tail on nearly every batch, pushing live readers onto
		// file scans. Payloads and call spans spill with the ordinary tails,
		// and any already appended ahead of a control row are written by its
		// flush too — the span tail included, since a spanned call's frame
		// (a snapshot's committed leaf, typically) rides its call span alone.
		flushStart := time.Now()
		appendErr = errors.Join(db.FlushSpans(ctx), db.FlushLogs(ctx))
		flushDuration = time.Since(flushStart)
	}
	logTelemetryWrite(clientID, "logs", len(rows), start, open, appendDuration, flushDuration, stats, appendErr)
	return appendErr
}

func hasControlRecord(logs []sdklog.Record) bool {
	for _, rec := range logs {
		if agentcontrol.IsRecord(rec) {
			return true
		}
	}
	return false
}

func (ps clientLogs) ForceFlush(ctx context.Context) error { return nil }
func (ps clientLogs) Shutdown(context.Context) error       { return nil }

func logRecordRow(rec *sdklog.Record) (clientdb.Log, error) {
	return newLogRowEncoder().row(rec)
}

// logRowEncoder encodes log records as client DB rows. A batch's records
// mostly share one resource and a few instrumentation scopes, so it encodes
// each distinct one once and shares it between the rows that carry it.
type logRowEncoder struct {
	// A resource's encoding is its attributes alone.
	resources map[attribute.Distinct][]byte
	scopes    map[instrumentation.Scope][]byte
}

func newLogRowEncoder() *logRowEncoder {
	return &logRowEncoder{
		resources: map[attribute.Distinct][]byte{},
		scopes:    map[instrumentation.Scope][]byte{},
	}
}

// row encodes rec as a DB row.
func (enc *logRowEncoder) row(rec *sdklog.Record) (clientdb.Log, error) {
	traceID := rec.TraceID().String()
	spanID := rec.SpanID().String()
	timestamp := rec.Timestamp().UnixNano()
	severity := int64(rec.Severity())

	var body []byte
	if rec.Body().Type() != attribute.EMPTY {
		var err error
		body, err = proto.Marshal(telemetry.LogValueToPB(validUTF8LogValue(rec.Body())))
		if err != nil {
			return clientdb.Log{}, fmt.Errorf("marshal log record body: %w", err)
		}
	}

	attrs := make([]*otlpcommonv1.KeyValue, 0, rec.AttributesLen())
	rec.WalkAttributes(func(kv attribute.KeyValue) bool {
		attrs = append(attrs, &otlpcommonv1.KeyValue{
			Key:   strings.ToValidUTF8(string(kv.Key), string(utf8.RuneError)),
			Value: telemetry.LogValueToPB(validUTF8LogValue(kv.Value)),
		})
		return true
	})
	attributes, err := clientdb.MarshalProtoList(attrs)
	if err != nil {
		return clientdb.Log{}, fmt.Errorf("marshal log record attributes: %w", err)
	}

	scopeKey := rec.InstrumentationScope()
	scope, ok := enc.scopes[scopeKey]
	if !ok {
		scope, err = proto.Marshal(telemetry.InstrumentationScopeToPB(scopeKey))
		if err != nil {
			return clientdb.Log{}, fmt.Errorf("marshal log record instrumentation scope: %w", err)
		}
		enc.scopes[scopeKey] = scope
	}

	res := rec.Resource()
	resource, ok := enc.resources[res.Equivalent()]
	if !ok {
		resource, err = proto.Marshal(telemetry.ResourcePtrToPB(res))
		if err != nil {
			return clientdb.Log{}, fmt.Errorf("marshal log record resource: %w", err)
		}
		enc.resources[res.Equivalent()] = resource
	}

	return clientdb.Log{
		TraceID: sql.NullString{
			String: traceID,
			Valid:  rec.TraceID().IsValid(),
		},
		SpanID: sql.NullString{
			String: spanID,
			Valid:  rec.SpanID().IsValid(),
		},
		Timestamp:            timestamp,
		SeverityNumber:       severity,
		SeverityText:         rec.SeverityText(),
		Body:                 body,
		Attributes:           attributes,
		InstrumentationScope: scope,
		Resource:             resource,
		ResourceSchemaURL:    res.SchemaURL(),
	}, nil
}

// validUTF8LogValue replaces invalid UTF-8 in a log value's strings -- nested
// ones and map keys included -- with U+FFFD. Protobuf refuses to marshal a
// string field that is not valid UTF-8, and a record that fails to marshal
// fails its whole export batch, silently dropping every other record in it.
// Producers emit arbitrary bytes as strings: raw process output, or a body cut
// at a byte limit in the middle of a character (the LLM HTTP span's capture).
// Values that are already valid are returned unchanged, without copying.
func validUTF8LogValue(v attribute.Value) attribute.Value {
	switch v.Type() {
	case attribute.STRING:
		if s := v.AsString(); !utf8.ValidString(s) {
			return attribute.StringValue(strings.ToValidUTF8(s, string(utf8.RuneError)))
		}
	case attribute.STRINGSLICE:
		vals := v.AsStringSlice()
		var fixed []string
		for i, s := range vals {
			if fixed == nil && !utf8.ValidString(s) {
				fixed = slices.Clone(vals)
			}
			if fixed != nil {
				fixed[i] = strings.ToValidUTF8(s, string(utf8.RuneError))
			}
		}
		if fixed != nil {
			return attribute.StringSliceValue(fixed)
		}
	case attribute.SLICE:
		vals := v.AsSlice()
		var fixed []attribute.Value
		for i, elem := range vals {
			valid := validUTF8LogValue(elem)
			if fixed == nil && valid != elem {
				fixed = slices.Clone(vals)
			}
			if fixed != nil {
				fixed[i] = valid
			}
		}
		if fixed != nil {
			return attribute.SliceValue(fixed...)
		}
	case attribute.MAP:
		kvs := v.AsMap()
		var fixed []attribute.KeyValue
		for i, kv := range kvs {
			valid := attribute.KeyValue{
				Key:   attribute.Key(strings.ToValidUTF8(string(kv.Key), string(utf8.RuneError))),
				Value: validUTF8LogValue(kv.Value),
			}
			if fixed == nil && valid != kv {
				fixed = slices.Clone(kvs)
			}
			if fixed != nil {
				fixed[i] = valid
			}
		}
		if fixed != nil {
			return attribute.MapValue(fixed...)
		}
	}
	return v
}

func (ps *PubSub) Metrics(clientID string) sdkmetric.Exporter {
	return clientMetrics{
		PubSub:   ps,
		clientID: clientID,
	}
}

type clientMetrics struct {
	*PubSub
	clientID string
}

func (ps clientMetrics) Export(ctx context.Context, metrics *metricdata.ResourceMetrics) error {
	if len(metrics.ScopeMetrics) == 0 {
		return nil
	}

	slog.ExtraDebug("pubsub exporting metrics", "client", ps.clientID, "count", len(metrics.ScopeMetrics))
	start := time.Now()

	pbMetrics, err := telemetry.ResourceMetricsToPB(metrics)
	if err != nil {
		return fmt.Errorf("convert metrics to pb: %w", err)
	}

	metricsPBBytes, err := proto.Marshal(pbMetrics)
	if err != nil {
		return fmt.Errorf("marshal metrics to pb: %w", err)
	}

	db, open, err := ps.srv.clientDBs.OpenForAppendTimed(ctx, ps.clientID)
	if err != nil {
		return fmt.Errorf("get telemetry db: %w", err)
	}
	defer db.Close()

	appendStart := time.Now()
	stats, err := db.AppendMetrics([]clientdb.Metric{{Data: metricsPBBytes}})
	logTelemetryWrite(ps.clientID, "metrics", 1, start, open, time.Since(appendStart), 0, stats, err)
	if err != nil {
		return fmt.Errorf("append metrics: %w", err)
	}

	return nil
}

func (ps clientMetrics) Temporality(sdkmetric.InstrumentKind) metricdata.Temporality {
	return metricdata.DeltaTemporality
}

func (ps clientMetrics) Aggregation(sdkmetric.InstrumentKind) sdkmetric.Aggregation {
	return sdkmetric.AggregationDefault{}
}

func (ps clientMetrics) ForceFlush(ctx context.Context) error { return nil }
func (ps clientMetrics) Shutdown(context.Context) error       { return nil }

// mainClientStreamGrace bounds how long the main client's telemetry streams
// wait after its /shutdown for the session's final telemetry. Session teardown
// runs in the background after /shutdown and usually ends within milliseconds;
// the bound keeps a slow one, such as a large cache release, from holding the
// client's exit for its whole drain budget (10s by default).
const mainClientStreamGrace = 5 * time.Second

// telemetryStreamEnd returns a channel that is closed once the record's
// telemetry streams may end when drained: once its client has shut down, and
// for the session's main client, once the session's telemetry has ended too,
// or mainClientStreamGrace after the shutdown, whichever is first. Session
// teardown writes the session-end carrier, and whatever its cleanup emits, to
// the main client's store after that client's /shutdown, so a client that
// forwards the session's telemetry reads them only from a stream that outlasts
// the teardown.
func (record *clientRecord) telemetryStreamEnd(ctx context.Context) <-chan struct{} {
	sess := record.daggerSession
	if sess == nil || record.clientID != sess.mainClientCallerID {
		return record.shutdownCh
	}
	end := make(chan struct{})
	go func() {
		select {
		case <-record.shutdownCh:
		case <-ctx.Done():
			return
		}
		grace := time.NewTimer(mainClientStreamGrace)
		defer grace.Stop()
		select {
		case <-sess.telemetryEnded:
		case <-grace.C:
		case <-ctx.Done():
			return
		}
		close(end)
	}()
	return end
}

// streamFetcher reads the batch after the since cursor. next is the cursor
// after it; next == since with rows == 0 means nothing more for now. rows is
// the batch's size in the units of limit, at most limit: the rows a scanning
// fetcher covered, or the rows an indexed read returned (whose cursor may
// jump past rows it skipped, and may advance with no rows at all, e.g. to
// the end of a one-shot read). A batch too large to send is refetched with a
// limit of rows/2, so rows must shrink with limit.
type streamFetcher func(ctx context.Context, db *clientdb.DB, since int64, limit int) (next int64, encode streamEncoder, rows int, err error)

// streamEncoder appends a fetched batch to buf as one OTLP request: binary
// protobuf, or protojson for the legacy SSE stream.
type streamEncoder func(buf []byte, binary bool) ([]byte, error)

// encodeMessage is the streamEncoder of an OTLP request message.
func encodeMessage(msg proto.Message) streamEncoder {
	return func(buf []byte, binary bool) ([]byte, error) {
		if binary {
			return proto.MarshalOptions{}.MarshalAppend(buf, msg)
		}
		return protojson.MarshalOptions{}.MarshalAppend(buf, msg)
	}
}

func (ps *PubSub) streamHandler(w http.ResponseWriter, r *http.Request, record *clientRecord, fetcher streamFetcher) error {
	return ps.streamHandlerWithPayloadLimit(w, r, record, fetcher, enginetel.MaxLivePayloadSize)
}

// liveTelemetryFeatures is the LiveFeaturesHeader value of every live
// subscription response.
var liveTelemetryFeatures = strings.Join([]string{
	enginetel.LiveFeatureLogQuery,
	enginetel.LiveFeatureLogPresence,
	enginetel.LiveFeatureLogSearch,
	enginetel.LiveFeatureFlush,
	enginetel.LiveFeatureSpanQuery,
}, ",")

// liveStreamOptions vary a live stream.
type liveStreamOptions struct {
	// indexed enables selected reads over the store’s span and log indexes.
	indexed bool
	// oneShot ends the stream with a terminal frame as soon as the fetcher
	// has nothing more, instead of polling until the client's telemetry
	// drains. The fetcher bounds what "more" means.
	oneShot bool
}

func acceptsBinaryTelemetry(accept string) bool {
	for _, value := range strings.Split(accept, ",") {
		mediaType, params, err := mime.ParseMediaType(strings.TrimSpace(value))
		if err != nil || mediaType != enginetel.LiveContentType {
			continue
		}
		if quality, ok := params["q"]; ok {
			q, err := strconv.ParseFloat(quality, 64)
			if err != nil || q <= 0 {
				continue
			}
		}
		return true
	}
	return false
}

func legacyTelemetryEventName(path string) string {
	if path == "/v1/traces" {
		return "spans"
	}
	return strings.TrimPrefix(path, "/v1/")
}

func (ps *PubSub) streamHandlerWithPayloadLimit(w http.ResponseWriter, r *http.Request, record *clientRecord, fetcher streamFetcher, maxPayloadSize int) error {
	return ps.serveLiveStream(w, r, record, fetcher, maxPayloadSize, liveStreamOptions{})
}

//nolint:gocyclo // Keep framing, cursor advancement, and drain handling in one stream state machine.
func (ps *PubSub) serveLiveStream(w http.ResponseWriter, r *http.Request, record *clientRecord, fetcher streamFetcher, maxPayloadSize int, opts liveStreamOptions) error {
	logger := slog.With("client", record.clientID, "path", r.URL.Path)
	if maxPayloadSize <= 0 || maxPayloadSize > enginetel.MaxLivePayloadSize {
		return fmt.Errorf("invalid live telemetry payload limit %d", maxPayloadSize)
	}
	binary := acceptsBinaryTelemetry(r.Header.Get("Accept"))

	var flush func()
	if flusher, ok := w.(http.Flusher); ok {
		flush = flusher.Flush
	} else {
		flush = func() { logger.Warn("response flushing is not supported") }
	}

	cursorHeader := enginetel.LegacyLiveCursorHeader
	if binary {
		cursorHeader = enginetel.LiveCursorHeader
	}
	cursor := r.Header.Get(cursorHeader)
	if !binary && cursor == "" {
		cursor = r.Header.Get("Last-Event-ID")
	}
	var since int64
	if cursor != "" {
		var err error
		since, err = strconv.ParseInt(cursor, 10, 64)
		if err != nil || since < 0 {
			// A malformed cursor never resolves on retry; a 400 tells the
			// client to give up rather than reconnect every second.
			return httpErr(fmt.Errorf("invalid telemetry cursor %q", cursor), http.StatusBadRequest)
		}
	}

	if record.telemetryUnread {
		// Refused for good, so the client does not retry: its telemetry was
		// never written to a store of its own.
		return httpErr(fmt.Errorf("client %q has no telemetry store to subscribe to", record.clientID), http.StatusForbidden)
	}
	open := record.telemetryStore
	if opts.indexed {
		open = record.TelemetryDB
	}
	db, err := open(r.Context())
	if err != nil {
		return fmt.Errorf("open client db: %w", err)
	}
	defer db.Close()

	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set(enginetel.LiveFeaturesHeader, liveTelemetryFeatures)
	w.Header().Set(engine.ClientTelemetryIngestHeader, engine.ClientTelemetryIngestStore)
	if sess := record.daggerSession; sess != nil && sess.publishesToCloud() {
		w.Header().Set(engine.CloudTelemetryPublisherHeader, engine.CloudTelemetryPublisherEngine)
	}
	if binary {
		w.Header().Set("Content-Type", enginetel.LiveContentType)
	} else {
		w.Header().Set("Content-Type", enginetel.LegacyLiveContentType)
		w.Header().Set("Connection", "keep-alive")
	}
	w.WriteHeader(http.StatusOK)
	// Commit and flush the response before waiting for the first batch so the
	// client can distinguish an attached subscription from pending headers.
	// Both encodings write body bytes rather than relying on a header-only
	// flush, which intermediaries (older CLI proxies, buffering HTTP proxies)
	// may hold back until the first body write.
	if binary {
		if err := enginetel.WriteLiveHello(w, since); err != nil {
			return fmt.Errorf("write hello frame: %w", err)
		}
	} else {
		if err := (sse.Event{Name: "subscribed"}).Write(w); err != nil {
			return fmt.Errorf("write subscribed event: %w", err)
		}
	}
	flush()

	streamCtx, stopStream := context.WithCancel(r.Context())
	defer stopStream()
	// A client's stream ends when the client shuts down; a session stream,
	// when the session does.
	var streamEnd <-chan struct{} = record.daggerSession.shutdownCh
	if r.Header.Get(engine.SessionTelemetryHeader) != "true" {
		streamEnd = record.telemetryStreamEnd(streamCtx)
	}
	terminating := opts.oneShot
	batchLimit := otlpBatchSize
	// Each batch is encoded into the buffer the last written one used: a
	// frame's bytes are written out before the next batch is fetched.
	var payloadBuf []byte
	// failStream ends the stream for good: the client must not reconnect at
	// this cursor. Reserved for protocol violations the next attempt would
	// only repeat (an inconsistent fetcher, an unmarshalable batch).
	failStream := func(streamErr error) error {
		logger.Error("terminating OTLP stream", "cursor", since, "err", streamErr)
		if !binary {
			return streamErr
		}
		if err := enginetel.WriteLiveError(w, since, streamErr); err != nil {
			return fmt.Errorf("%w; write live stream error: %w", streamErr, err)
		}
		flush()
		return nil
	}
	for {
		fetchStart := time.Now()
		next, encode, rows, err := fetcher(r.Context(), db, since, batchLimit)
		if elapsed := time.Since(fetchStart); elapsed > slowTelemetryOp {
			logger.Warn("slow OTLP stream fetch", "duration", elapsed, "rows", rows, "limit", batchLimit, "error", err)
		}
		if err != nil {
			if r.Context().Err() != nil {
				return nil
			}
			// A fetch failure is transient trouble (a busy store, an I/O
			// hiccup) and the cursor is still valid, so end the response
			// without a terminal frame: the client sees a lost connection and
			// reconnects at its cursor. Return nil rather than the error — the
			// headers are already committed, so an error would have
			// httpHandlerFunc write an HTTP error body into the stream, which
			// the client would decode as a bad frame and treat as permanent.
			logger.Warn("interrupting OTLP stream", "cursor", since, "err", err)
			return nil
		}
		if rows == 0 && next <= since {
			if terminating {
				if binary {
					if err := enginetel.WriteLiveTerminal(w, since); err != nil {
						return fmt.Errorf("write terminal frame: %w", err)
					}
					flush()
				}
				return nil
			}
			select {
			case <-time.After(telemetry.NearlyImmediate):
				// Poll at the telemetry batching frequency. Tail reads are cheap,
				// while coupling readers to writers risks blocking shutdown.
			case <-streamEnd:
				logger.ExtraDebug("shutting down")
				terminating = true
			case <-r.Context().Done():
				logger.ExtraDebug("client went away")
				return nil
			}
			continue
		}
		if rows < 0 || rows > batchLimit {
			return failStream(fmt.Errorf("fetch returned invalid row count %d for limit %d", rows, batchLimit))
		}
		if encode == nil {
			return failStream(fmt.Errorf("fetch returned %d rows without an OTLP batch", rows))
		}
		if next <= since {
			return failStream(fmt.Errorf("fetch returned non-increasing cursor %d after %d", next, since))
		}

		payload, err := encode(payloadBuf[:0], binary)
		if err != nil {
			return failStream(fmt.Errorf("marshal OTLP batch: %w", err))
		}
		if binary {
			if payloadSize := len(payload); payloadSize > maxPayloadSize {
				if rows == 1 {
					// The row stays in the DB, so ending the stream here would
					// strand the client behind it on every reconnect. Skip it
					// instead: an empty frame carries the client past the row so
					// its cursor stays in step with ours (a reconnect resumes
					// after it, and the terminal frame's cursor still matches).
					logger.Warn("skipping oversized telemetry row", "cursor", next, "bytes", payloadSize, "maxBytes", maxPayloadSize)
					if err := enginetel.WriteLiveFrame(w, next, nil); err != nil {
						return fmt.Errorf("write OTLP skip frame: %w", err)
					}
					since = next
					batchLimit = otlpBatchSize
					flush()
					continue
				}
				// Refetch a strictly smaller prefix at the same cursor. The row count,
				// rather than the previous query limit, bounds this to logarithmically
				// many attempts even when the tail contains fewer rows than requested.
				batchLimit = max(1, rows/2)
				continue
			}
		}

		if binary {
			if err := enginetel.WriteLiveFrame(w, next, payload); err != nil {
				return fmt.Errorf("write OTLP frame: %w", err)
			}
		} else {
			if err := (sse.Event{
				Name: legacyTelemetryEventName(r.URL.Path),
				ID:   strconv.FormatInt(next, 10),
				Data: payload,
			}).Write(w); err != nil {
				return fmt.Errorf("write SSE event: %w", err)
			}
		}
		payloadBuf = payload
		since = next
		batchLimit = otlpBatchSize
		flush()
	}
}
