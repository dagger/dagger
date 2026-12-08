package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	telemetry "github.com/dagger/otel-go"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"golang.org/x/sync/errgroup"

	"github.com/dagger/dagger/engine"
	enginetel "github.com/dagger/dagger/engine/telemetry"
)

// ObserveClient streams the telemetry of the main client of another session
// to this client's exporters (Params.EngineTrace and Params.EngineLogs), from
// its start, so a frontend shows the whole of that session's work. It only
// reads: this client does not join the session. The returned func ends the
// stream.
func (c *Client) ObserveClient(ctx context.Context, sessionID, clientID string) (stop func(), rerr error) {
	hc := c.newTelemetryHTTPClient()
	hc.headers = engine.ClientMetadata{
		ClientID:       clientID,
		SessionID:      sessionID,
		ClientHostname: c.hostname,
		ClientVersion:  engine.Version,
	}.AppendToHTTPHeaders(http.Header{})
	observerQuery := url.Values{enginetel.LiveObserverParam: {"1"}}.Encode()

	// The stream outlives the caller's cancellation, like the client's own
	// telemetry, and ends with stop or with the client.
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	stopWithClient := context.AfterFunc(c.internalCtx, func() {
		cancel(context.Cause(c.internalCtx))
	})
	eg := new(errgroup.Group)
	stop = func() {
		stopWithClient()
		cancel(errors.New("observation stopped"))
		_ = eg.Wait()
		_ = hc.Close()
	}
	defer func() {
		if rerr != nil {
			stop()
		}
	}()

	if c.EngineTrace != nil {
		traces := &otlpConsumer{path: "/v1/traces", query: observerQuery, clientID: clientID, httpClient: hc, eg: eg}
		if err := traces.Consume(ctx, func(data []byte, encoding liveTelemetryEncoding) error {
			c.telemetryFrameAt.Store(time.Now().UnixNano())
			var req coltracepb.ExportTraceServiceRequest
			if err := unmarshalLiveTelemetry(data, encoding, &req); err != nil {
				return fmt.Errorf("unmarshal: %w", err)
			}
			enginetel.NormalizeTraceRequest(&req)
			return c.EngineTrace.ExportSpans(ctx, telemetry.SpansFromPB(req.GetResourceSpans()))
		}); err != nil {
			return nil, fmt.Errorf("observe traces of session %s: %w", sessionID, err)
		}
	}
	if c.EngineLogs != nil {
		logs := &otlpConsumer{path: "/v1/logs", query: observerQuery, clientID: clientID, httpClient: hc, eg: eg}
		if err := logs.Consume(ctx, func(data []byte, encoding liveTelemetryEncoding) error {
			c.telemetryFrameAt.Store(time.Now().UnixNano())
			var req collogspb.ExportLogsServiceRequest
			if err := unmarshalLiveTelemetry(data, encoding, &req); err != nil {
				return fmt.Errorf("unmarshal: %w", err)
			}
			enginetel.NormalizeLogsRequest(&req)
			return telemetry.ReexportLogsFromPB(ctx, c.EngineLogs, req.GetResourceLogs())
		}); err != nil {
			return nil, fmt.Errorf("observe logs of session %s: %w", sessionID, err)
		}
	}
	return stop, nil
}
