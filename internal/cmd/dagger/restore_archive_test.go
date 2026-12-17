package daggercmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/charmbracelet/huh"
	"github.com/dagger/dagger/dagql/call/callpbv1"
	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/dagql/idtui"
	"github.com/dagger/dagger/engine/agentcontrol"
	"github.com/dagger/dagger/engine/archive"
	enginetel "github.com/dagger/dagger/engine/telemetry"
	"github.com/dagger/dagger/engine/telemetryattrs"
	telemetry "github.com/dagger/otel-go"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

type restoreTestFrontend struct {
	*idtui.FrontendMock
	db      *dagui.DB
	barrier func(context.Context) error
}

func newRestoreTestFrontend() *restoreTestFrontend {
	return &restoreTestFrontend{FrontendMock: &idtui.FrontendMock{}, db: dagui.NewDB()}
}
func (f *restoreTestFrontend) WaitForEventLoop(ctx context.Context) error {
	if f.barrier != nil {
		return f.barrier(ctx)
	}
	return ctx.Err()
}
func (f *restoreTestFrontend) AgentControl() ([]agentcontrol.Agent, []agentcontrol.Subscription, error) {
	return f.db.AgentControl()
}
func (f *restoreTestFrontend) AgentRestorePlan() []dagui.AgentRestore { return f.db.RestorePlan() }
func (f *restoreTestFrontend) EncodedIDForCallDigest(d string) (string, error) {
	return "snapshot:" + d, nil
}
func (f *restoreTestFrontend) AgentHandlesNamedBy(d string) ([]string, error) {
	return f.db.AgentHandlesNamedBy(d)
}
func (f *restoreTestFrontend) SpanExporter() sdktrace.SpanExporter { return f.db }
func (f *restoreTestFrontend) LogExporter() sdklog.Exporter        { return f.db.LogExporter() }
func (f *restoreTestFrontend) MetricExporter() sdkmetric.Exporter  { return f.db.MetricExporter() }

type restoreTestArchive struct {
	header       archive.BootstrapHeader
	logs         *collogspb.ExportLogsServiceRequest
	bootstrapErr error
	history      chan string

	// An unsealed archive: Unsealed returns unsealed (or unsealedErr), and
	// unsealed streams deliver unsealedLogs.
	unsealed     *archive.UnsealedArchive
	unsealedErr  error
	unsealedLogs *collogspb.ExportLogsServiceRequest
}

func (s *restoreTestArchive) Unsealed(context.Context, string) (archive.UnsealedArchive, error) {
	if s.unsealedErr != nil {
		return archive.UnsealedArchive{}, s.unsealedErr
	}
	if s.unsealed == nil {
		return archive.UnsealedArchive{}, &archive.RequestError{Kind: archive.ErrorState, State: archive.StateClosed}
	}
	return *s.unsealed, nil
}
func (s *restoreTestArchive) Bootstrap(_ context.Context, _ string, consume func(archive.BootstrapHeader, archive.BootstrapBatch) error) (archive.BootstrapResult, error) {
	if s.bootstrapErr != nil {
		return archive.BootstrapResult{}, s.bootstrapErr
	}
	err := consume(s.header, archive.BootstrapBatch{Logs: s.logs})
	return archive.BootstrapResult{Header: s.header}, err
}
func (s *restoreTestArchive) Traces(ctx context.Context, _ string, opts archive.StreamOptions, _ func(int64, *coltracepb.ExportTraceServiceRequest) error) (int64, error) {
	if opts.Unsealed {
		return opts.HighWater, nil
	}
	s.history <- "spans"
	<-ctx.Done()
	return 0, ctx.Err()
}
func (s *restoreTestArchive) Logs(ctx context.Context, _ string, opts archive.StreamOptions, consume func(int64, *collogspb.ExportLogsServiceRequest) error) (int64, error) {
	if opts.Unsealed {
		if s.unsealedLogs != nil {
			if err := consume(opts.HighWater, s.unsealedLogs); err != nil {
				return 0, err
			}
		}
		return opts.HighWater, nil
	}
	s.history <- "logs"
	<-ctx.Done()
	return 0, ctx.Err()
}
func (s *restoreTestArchive) Metrics(ctx context.Context, _ string, opts archive.StreamOptions, _ func(int64, *colmetricspb.ExportMetricsServiceRequest) error) (int64, error) {
	if opts.Unsealed {
		return opts.HighWater, nil
	}
	s.history <- "metrics"
	<-ctx.Done()
	return 0, ctx.Err()
}

func controlLogs(records ...log.Record) *collogspb.ExportLogsServiceRequest {
	var logs []*logspb.LogRecord
	var value func(attribute.Value) *commonpb.AnyValue
	value = func(v attribute.Value) *commonpb.AnyValue {
		switch v.Type() {
		case attribute.BYTESLICE:
			return &commonpb.AnyValue{Value: &commonpb.AnyValue_BytesValue{BytesValue: v.AsByteSlice()}}
		case attribute.STRING:
			return &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v.AsString()}}
		case attribute.INT64:
			return &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: v.AsInt64()}}
		case attribute.BOOL:
			return &commonpb.AnyValue{Value: &commonpb.AnyValue_BoolValue{BoolValue: v.AsBool()}}
		case attribute.SLICE:
			var vals []*commonpb.AnyValue
			for _, item := range v.AsSlice() {
				vals = append(vals, value(item))
			}
			return &commonpb.AnyValue{Value: &commonpb.AnyValue_ArrayValue{ArrayValue: &commonpb.ArrayValue{Values: vals}}}
		default:
			panic("unexpected control value")
		}
	}
	for _, rec := range records {
		entry := &logspb.LogRecord{TimeUnixNano: uint64(rec.Timestamp().UnixNano()), Body: value(rec.Body())}
		rec.WalkAttributes(func(kv attribute.KeyValue) bool {
			entry.Attributes = append(entry.Attributes, &commonpb.KeyValue{Key: string(kv.Key), Value: value(kv.Value)})
			return true
		})
		logs = append(logs, entry)
	}
	return &collogspb.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{Resource: &resourcepb.Resource{}, ScopeLogs: []*logspb.ScopeLogs{{LogRecords: logs}}}}}
}

func canonicalArchive() (*restoreTestArchive, agentcontrol.Agent, agentcontrol.Agent, agentcontrol.Subscription) {
	ns := agentcontrol.Namespace{Session: "source", Trace: restoreRequest().traceID, Incarnation: "old"}
	chief := agentcontrol.Agent{Key: agentcontrol.Key{Namespace: ns, Handle: "chief"}, Revision: 4, Name: "chief", State: "IDLE", Digest: "xxh3:chief", Activity: time.Unix(10, 0)}
	worker := agentcontrol.Agent{Key: agentcontrol.Key{Namespace: ns, Handle: "worker"}, Revision: 7, Name: "worker", Parent: "chief", State: "FAILED", Failure: "original failure", Digest: "xxh3:worker", Activity: time.Unix(9, 0)}
	edge := agentcontrol.Subscription{EdgeKey: agentcontrol.EdgeKey{Namespace: ns, Watched: "worker", Subscriber: "chief"}, Revision: 3, States: []string{"IDLE", "FAILED"}}
	want := agentcontrol.Expectation{Agents: map[agentcontrol.Key]int64{chief.Key: chief.Revision, worker.Key: worker.Revision}, Subscriptions: map[agentcontrol.EdgeKey]int64{edge.EdgeKey: edge.Revision}}
	return &restoreTestArchive{
		header: archive.BootstrapHeader{TraceID: ns.Trace, SealAt: time.Unix(20, 0).UTC().Format(time.RFC3339Nano), Completion: archive.Witness(want)},
		logs:   controlLogs(chief.Record(), worker.Record(), edge.Record()), history: make(chan string, 3),
	}, chief, worker, edge
}

func TestRestorePlansOnlyPassErrorsForFailedAgents(t *testing.T) {
	for _, sourceKind := range []string{"archive", "cloud"} {
		for _, tc := range []struct {
			name, state, stopReason, preTeardownState, restoredState, restoredError string
		}{
			{name: "failed", state: "FAILED", restoredState: "FAILED", restoredError: "original failure"},
			{name: "explicitly stopped failure", state: "STOPPED", stopReason: "EXPLICIT", restoredState: "STOPPED"},
			{name: "session stopped failure", state: "STOPPED", stopReason: "SESSION", preTeardownState: "FAILED", restoredState: "FAILED", restoredError: "original failure"},
		} {
			t.Run(sourceKind+"/"+tc.name, func(t *testing.T) {
				source, chief, worker, edge := canonicalArchive()
				// Stopping a failed runtime seals its tombstone without clearing
				// its recorded failure. That diagnostic is not always a spawn arg.
				worker.State, worker.StopReason, worker.PreTeardownState = tc.state, tc.stopReason, tc.preTeardownState
				fe := newRestoreTestFrontend()
				importer := enginetel.NewTraceImporter(enginetel.TraceImportSinks{Logs: fe.LogExporter()})
				require.NoError(t, importer.ImportLogs(t.Context(), controlLogs(chief.Record(), worker.Record(), edge.Record())))

				var plan appliedRestorePlan
				var err error
				if sourceKind == "archive" {
					plan, _, err = appliedArchivePlan(fe, source.header.Completion)
				} else {
					plan, _, err = observedRestorePlan(fe, restoreRequest(), nil)
				}
				require.NoError(t, err)
				require.Len(t, plan.plan, 2)
				found := false
				for _, entry := range plan.plan {
					if entry.ID == worker.Handle {
						found = true
						require.Equal(t, tc.restoredState, entry.State)
						require.Equal(t, tc.restoredError, entry.Error, "spawn only accepts an error for FAILED")
					}
				}
				require.True(t, found, "stopped agents must still be restored")
			})
		}
	}
}

func TestArchiveSelectionFlags(t *testing.T) {
	for _, tc := range []struct {
		name, trace, focus       string
		listArchives, listAgents bool
		args                     []string
		invalid                  bool
	}{
		{name: "compose"},
		{name: "restore", trace: "trace"},
		{name: "restore and focus", trace: "trace", focus: "chief"},
		{name: "list all", listArchives: true},
		{name: "focus without trace", focus: "chief", invalid: true},
		{name: "list agents and trace", listAgents: true, trace: "trace", invalid: true},
		{name: "list and names", listArchives: true, args: []string{"editor"}, invalid: true},
		{name: "list and list", listArchives: true, listAgents: true, invalid: true},
		{name: "list and focus", listArchives: true, focus: "chief", invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateArchiveFlags(tc.trace, tc.focus, tc.listArchives, tc.listAgents, tc.args)
			if tc.invalid {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestArchiveDiscoveryIsReadOnlyAndPaginated(t *testing.T) {
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodGet, r.Method)
		require.Equal(t, "/v1/telemetry/archives", r.URL.Path)
		requests = append(requests, r.URL.Query().Get("after"))
		page := archive.Page{Archives: []archive.Manifest{{TraceID: "first", State: archive.StateClosed, Title: "title\n\x1b[31m"}}, Next: "next"}
		if r.URL.Query().Get("after") == "next" {
			page = archive.Page{Archives: []archive.Manifest{
				{TraceID: "other"},
				{TraceID: "second", State: archive.StateIncomplete},
			}}
		}
		w.Header().Set("Content-Type", "application/json")
		require.NoError(t, json.NewEncoder(w).Encode(page))
	}))
	defer server.Close()
	source, err := archive.NewClientWithURL(server.Client(), server.URL)
	require.NoError(t, err)
	var out bytes.Buffer
	require.NoError(t, listAgentArchives(t.Context(), source, &out))
	require.Equal(t, []string{"", "next"}, requests)
	require.Contains(t, out.String(), "first")
	require.Contains(t, out.String(), "second")
	require.Contains(t, out.String(), "incomplete")
	require.Contains(t, out.String(), "other", "a bare -r lists every retained archive")
	require.NotContains(t, out.String(), "\x1b")
	require.Contains(t, out.String(), `title\n\x1b[31m`)
}

type fakeArchiveLister []archive.Manifest

func (f fakeArchiveLister) ListAll(context.Context, archive.ListOptions) ([]archive.Manifest, error) {
	return slices.Clone(f), nil
}

func archiveListFixture() fakeArchiveLister {
	base := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	return fakeArchiveLister{
		{TraceID: "a0", State: archive.StateClosed, Title: "oldest", StartedAt: base},
		{TraceID: "a1", State: archive.StateActive, Title: "live", StartedAt: base.Add(4 * time.Hour)},
		{TraceID: "a2", State: archive.StateInterrupted, Title: "crashed", StartedAt: base.Add(3 * time.Hour)},
		{TraceID: "a3", State: archive.StateFinalizing, Title: "closing", StartedAt: base.Add(5 * time.Hour)},
		{TraceID: "a4", State: archive.StateClosed, Title: "middle\n\x1b[31m", StartedAt: base.Add(time.Hour)},
		{TraceID: "a5", State: archive.StateClosed, StartedAt: base.Add(2 * time.Hour)},
	}
}

func TestArchiveListIsMostRecentFirst(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, listAgentArchives(t.Context(), archiveListFixture(), &out))
	var order []string
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n")[1:] {
		order = append(order, strings.Fields(line)[0])
	}
	require.Equal(t, []string{"a3", "a1", "a2", "a5", "a4", "a0"}, order)
}

func TestArchivePickerOffersResumableSessionsNewestFirst(t *testing.T) {
	var offered []huh.Option[string]
	picked, err := pickAgentArchive(t.Context(), archiveListFixture(), func(_ context.Context, options []huh.Option[string]) (string, error) {
		offered = options
		return options[1].Value, nil
	})
	require.NoError(t, err)
	require.Equal(t, "a5", picked)
	var values []string
	for _, option := range offered {
		values = append(values, option.Value)
	}
	require.Equal(t, []string{"a2", "a5", "a4", "a0"}, values, "running sessions are not offered")
	require.Contains(t, offered[0].Key, "crashed [interrupted]")
	require.Contains(t, offered[1].Key, "(untitled)")
	require.Contains(t, offered[2].Key, "middle [31m")
	require.NotContains(t, offered[2].Key, "\x1b")
	require.NotContains(t, offered[2].Key, "\n")
	require.True(t, strings.HasSuffix(offered[3].Key, "  a0"), "the trace ID is filterable")
}

func TestArchivePickerDismissedOrEmpty(t *testing.T) {
	picked, err := pickAgentArchive(t.Context(), archiveListFixture(), func(context.Context, []huh.Option[string]) (string, error) {
		return "", nil
	})
	require.NoError(t, err)
	require.Empty(t, picked)

	_, err = pickAgentArchive(t.Context(), fakeArchiveLister{{TraceID: "a1", State: archive.StateActive}}, func(context.Context, []huh.Option[string]) (string, error) {
		t.Fatal("no picker without resumable sessions")
		return "", nil
	})
	require.ErrorContains(t, err, "no agent sessions to resume")
}

func TestArchiveLabelTruncatesLongTitles(t *testing.T) {
	label := archiveLabel(archive.Manifest{TraceID: "t", Title: strings.Repeat("x", 100), StartedAt: time.Date(2026, 9, 1, 12, 34, 0, 0, time.UTC)}, time.UTC)
	require.Equal(t, "2026-09-01 12:34  "+strings.Repeat("x", archiveLabelTitleMax-1)+"…  t", label)
}

// backfillRequest is restoreRequest with --backfill: the whole history
// imports in the background.
func backfillRequest() traceRestore {
	req := restoreRequest()
	req.backfill = true
	return req
}

func TestArchivePromptDoesNotWaitForHistory(t *testing.T) {
	source, _, _, _ := canonicalArchive() //nolint:dogsled // Only the transport fixture is needed here.
	fe, target := newRestoreTestFrontend(), newFakeRestoreTarget()
	cleanup, err := restoreArchive(t.Context(), source, fe, target, backfillRequest())
	require.NoError(t, err)
	require.Equal(t, "chief", target.focused)
	for range 3 {
		select {
		case <-source.history:
		case <-time.After(time.Second):
			t.Fatal("history did not start")
		}
	}
	cleanup()
}

func TestArchiveRestoreWaitsForFrontendApplication(t *testing.T) {
	source, _, _, _ := canonicalArchive() //nolint:dogsled // Only the transport fixture is needed here.
	fe, target := newRestoreTestFrontend(), newFakeRestoreTarget()
	entered, apply := make(chan struct{}, 1), make(chan struct{})
	fe.barrier = func(ctx context.Context) error {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-apply:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	type result struct {
		cleanup func()
		err     error
	}
	done := make(chan result, 1)
	go func() {
		cleanup, err := restoreArchive(t.Context(), source, fe, target, restoreRequest())
		done <- result{cleanup, err}
	}()
	<-entered
	require.Empty(t, target.calls, "enqueue must not permit runtime creation")
	select {
	case <-done:
		t.Fatal("restore crossed blocked application barrier")
	default:
	}
	close(apply)
	res := <-done
	require.NoError(t, res.err)
	res.cleanup()
}

func TestArchiveBootstrapFailureNeverCreatesRuntime(t *testing.T) {
	for _, fail := range []error{archive.ErrCorrupt, archive.ErrState, archive.ErrTransient, archive.ErrCleanMiss} {
		t.Run(fail.Error(), func(t *testing.T) {
			source, _, _, _ := canonicalArchive()
			source.bootstrapErr = fail
			target := newFakeRestoreTarget()
			cleanup, err := restoreArchive(t.Context(), source, newRestoreTestFrontend(), target, restoreRequest())
			require.ErrorIs(t, err, fail)
			require.Nil(t, cleanup)
			require.Empty(t, target.calls)
			if errors.Is(fail, archive.ErrCleanMiss) {
				require.ErrorContains(t, err, "no retained engine archive")
			}
		})
	}
}

func TestAppliedArchivePlanUsesWitnessNamespace(t *testing.T) {
	source, chief, worker, edge := canonicalArchive()
	fe := newRestoreTestFrontend()
	importer := enginetel.NewTraceImporter(enginetel.TraceImportSinks{Logs: fe.LogExporter()})
	require.NoError(t, importer.ImportLogs(t.Context(), source.logs))
	// A destination incarnation with the same handle is a different revision
	// domain, even if its revision number is lower than historical telemetry.
	live := chief
	live.Namespace = agentcontrol.Namespace{Session: "destination", Trace: "live", Incarnation: "new"}
	live.Revision, live.Digest = 1, "xxh3:live"
	require.NoError(t, importer.ImportLogs(t.Context(), controlLogs(live.Record())))
	plan, edges, err := appliedArchivePlan(fe, source.header.Completion)
	require.NoError(t, err)
	require.Len(t, plan.plan, 2)
	require.Equal(t, chief.Key, plan.plan[0].Source)
	require.Equal(t, chief.Digest, plan.plan[0].SnapshotDigest)
	require.Equal(t, worker.Failure, plan.plan[1].Error)
	require.Len(t, edges, 1)
	require.Equal(t, edge.EdgeKey, edges[0].EdgeKey)
}

// TestArchiveRestoreSkipsCaptureFailure: an archive seals an agent whose
// final revision recorded a capture failure (it has no recipe closure to
// verify). Restore warns about it and restores the rest without it or its
// subscriptions.
func TestArchiveRestoreSkipsCaptureFailure(t *testing.T) {
	warnings := captureRestoreWarnings(t)
	source, chief, worker, edge := canonicalArchive()
	worker.Revision++
	worker.Digest, worker.CaptureError = "", "no committed conversation"
	want := agentcontrol.Expectation{
		Agents:        map[agentcontrol.Key]int64{chief.Key: chief.Revision, worker.Key: worker.Revision},
		Subscriptions: map[agentcontrol.EdgeKey]int64{edge.EdgeKey: edge.Revision},
	}
	source.header.Completion = archive.Witness(want)
	source.logs = controlLogs(chief.Record(), worker.Record(), edge.Record())

	fe, target := newRestoreTestFrontend(), newFakeRestoreTarget()
	cleanup, err := restoreArchive(t.Context(), source, fe, target, restoreRequest())
	require.NoError(t, err)
	defer cleanup()
	require.Equal(t, []string{"rehydrate:chief", "adopt:chief", "focus:chief"}, target.calls,
		"restore skips the failed capture and drops its subscription")
	require.Contains(t, warnings.String(), "worker (worker)")
	require.Contains(t, warnings.String(), "capture failed: no committed conversation")
	require.Contains(t, warnings.String(), "dropped subscription")
}

func TestHistoricalFailureWarnsWithoutBreakingPrompt(t *testing.T) {
	failure := errors.New("history unavailable")
	warning := make(chan error, 1)
	cleanup := startHistoricalImport(t.Context(), func(context.Context) error { return failure }, func(err error) { warning <- err })
	defer cleanup()
	select {
	case err := <-warning:
		require.ErrorIs(t, err, failure)
	case <-time.After(time.Second):
		t.Fatal("historical import failure was not surfaced")
	}
}

// historyTestArchive serves a finite history whose log stream re-delivers
// rows the bootstrap already applied, as history from cursor 0 does.
type historyTestArchive struct {
	*restoreTestArchive
	historyLogs *collogspb.ExportLogsServiceRequest
}

func (s historyTestArchive) Traces(_ context.Context, _ string, opts archive.StreamOptions, _ func(int64, *coltracepb.ExportTraceServiceRequest) error) (int64, error) {
	return opts.HighWater, nil
}
func (s historyTestArchive) Logs(_ context.Context, _ string, opts archive.StreamOptions, consume func(int64, *collogspb.ExportLogsServiceRequest) error) (int64, error) {
	return opts.HighWater, consume(opts.HighWater, s.historyLogs)
}
func (s historyTestArchive) Metrics(_ context.Context, _ string, opts archive.StreamOptions, _ func(int64, *colmetricspb.ExportMetricsServiceRequest) error) (int64, error) {
	return opts.HighWater, nil
}

// TestArchiveHistoryRedeliveryIsIdempotent: history streams from cursor 0, so
// it re-delivers the bootstrap's call payloads. Re-applying them (and, though
// sealed history filters them, its control records) changes nothing the
// restore depends on.
func TestArchiveHistoryRedeliveryIsIdempotent(t *testing.T) {
	chief, worker, edge, payloads := cloudControlFixture(t)
	source, _, _, _ := canonicalArchive() //nolint:dogsled // The fixture's digests come from cloudControlFixture.
	source.logs = controlLogs(append(payloads, chief.Record(), worker.Record(), edge.Record())...)
	source.header.HighWater = archive.HighWater{Logs: int64(len(payloads) + 3)}
	fe := cloudTestFrontend{newRestoreTestFrontend()}
	cut, err := archiveCut(source.header)
	require.NoError(t, err)
	importer, err := enginetel.NewArchiveTraceImporter(enginetel.TraceImportSinks{
		Spans: fe.SpanExporter(), Logs: fe.LogExporter(), Metrics: fe.MetricExporter(), Barrier: fe,
	}, cut)
	require.NoError(t, err)
	require.NoError(t, importer.ImportAndWait(t.Context(), enginetel.ArchiveImportBatch{Logs: source.logs}))
	before, beforeEdges, err := appliedArchivePlan(fe, source.header.Completion)
	require.NoError(t, err)
	calls := map[string]*callpbv1.Call{}
	for digest, call := range fe.db.Calls {
		calls[digest] = call
	}
	mutations := fe.db.MutationCount()

	history := historyTestArchive{restoreTestArchive: source, historyLogs: source.logs}
	require.NoError(t, importArchiveRemainder(t.Context(), history, source.header.TraceID, importer, cut, false))

	after, afterEdges, err := appliedArchivePlan(fe, source.header.Completion)
	require.NoError(t, err)
	require.Equal(t, before.plan, after.plan)
	require.Equal(t, beforeEdges, afterEdges)
	require.Len(t, fe.db.Calls, len(calls))
	for digest, call := range calls {
		require.Same(t, call, fe.db.Calls[digest], "a re-delivered payload must not replace the applied call")
	}
	require.Equal(t, mutations, fe.db.MutationCount(), "re-delivery must not invalidate frontend views")
	for _, entry := range after.plan {
		_, err := fe.EncodedIDForCallDigest(entry.SnapshotDigest)
		require.NoError(t, err)
	}
}

// lazyRestoreFrontend is an interactive frontend: it takes the restored
// trace's log provider.
type lazyRestoreFrontend struct {
	*restoreTestFrontend
	idtui.TraceFrontend
	traceID  dagui.TraceID
	provider func(dagui.SpanID, bool)
	spans    func(dagui.SpanID)
	wait     func()
	calls    func(digests, known []string) error
}

func (fe *lazyRestoreFrontend) SetTraceLogProvider(traceID dagui.TraceID, f func(dagui.SpanID, bool)) {
	fe.traceID, fe.provider = traceID, f
}
func (fe *lazyRestoreFrontend) SetSpanProvider(f func(dagui.SpanID))                  { fe.spans = f }
func (fe *lazyRestoreFrontend) SetFetchWaiter(f func())                               { fe.wait = f }
func (fe *lazyRestoreFrontend) SetCallProvider(f func(digests, known []string) error) { fe.calls = f }

// lazyRestoreArchive reports every history and selected read.
type lazyRestoreArchive struct {
	*restoreTestArchive
	spans chan archive.StreamOptions
	logs  chan archive.StreamOptions
	// blockSelected makes selected (per-span) log reads block until
	// cancelled.
	blockSelected bool
}

func newLazyRestoreArchive() *lazyRestoreArchive {
	base, _, _, _ := canonicalArchive() //nolint:dogsled // Only the transport fixture is needed here.
	base.header.HighWater = archive.HighWater{Spans: 10, Logs: 20, Metrics: 30}
	return &lazyRestoreArchive{restoreTestArchive: base, spans: make(chan archive.StreamOptions, 1), logs: make(chan archive.StreamOptions, 64)}
}

func (s *lazyRestoreArchive) Traces(_ context.Context, _ string, opts archive.StreamOptions, _ func(int64, *coltracepb.ExportTraceServiceRequest) error) (int64, error) {
	s.spans <- opts
	return opts.HighWater, nil
}
func (s *lazyRestoreArchive) Metrics(_ context.Context, _ string, opts archive.StreamOptions, _ func(int64, *colmetricspb.ExportMetricsServiceRequest) error) (int64, error) {
	return opts.HighWater, nil
}
func (s *lazyRestoreArchive) Logs(ctx context.Context, _ string, opts archive.StreamOptions, _ func(int64, *collogspb.ExportLogsServiceRequest) error) (int64, error) {
	s.logs <- opts
	if s.blockSelected && opts.Logs != nil && opts.Logs.SpanID != "" {
		<-ctx.Done()
		return 0, ctx.Err()
	}
	return opts.HighWater, nil
}

func receiveOpts(t *testing.T, ch chan archive.StreamOptions, what string) archive.StreamOptions {
	t.Helper()
	select {
	case opts := <-ch:
		return opts
	case <-time.After(5 * time.Second):
		t.Fatalf("%s was not read", what)
		return archive.StreamOptions{}
	}
}

// TestArchiveRestoreLoadsDisplayLogsOnDemand: with --backfill, an interactive
// frontend gets the history's whole span tree, with the dagui view's hints,
// and only its semantic log records in the background; display logs are read
// per span on request, pinned to the cut, from the provider for the restored
// trace.
func TestArchiveRestoreLoadsDisplayLogsOnDemand(t *testing.T) {
	source := newLazyRestoreArchive()
	fe := &lazyRestoreFrontend{restoreTestFrontend: newRestoreTestFrontend()}
	target := newFakeRestoreTarget()
	cleanup, err := restoreArchive(t.Context(), source, fe, target, backfillRequest())
	require.NoError(t, err)
	defer cleanup()
	require.Equal(t, "chief", target.focused, "verified bootstrap still restores before history")
	require.Equal(t, restoreRequest().traceID, fe.traceID.String(), "the provider serves the restored trace only")

	spans := receiveOpts(t, source.spans, "span history")
	require.Equal(t, &archive.SpanSelection{Full: true, DagUIView: true}, spans.Spans)
	require.EqualValues(t, 10, spans.HighWater)
	metadata := receiveOpts(t, source.logs, "log history")
	require.Equal(t, &archive.LogSelection{Records: archive.LogRecordsMetadata}, metadata.Logs)
	require.EqualValues(t, 20, metadata.HighWater)

	id := dagui.SpanID{SpanID: [8]byte{1}}
	fe.provider(id, false)
	fe.provider(id, false)
	fe.wait()
	own := receiveOpts(t, source.logs, "the span's logs")
	require.Equal(t, &archive.LogSelection{SpanID: id.String()}, own.Logs, "every record class of the span")
	require.EqualValues(t, 20, own.HighWater)
	select {
	case opts := <-source.logs:
		t.Fatalf("eager or duplicate log read: %+v", opts.Logs)
	default:
	}
}

// TestArchiveRestoreCleanupCancelsLazyFetches: exit cancels lazy log fetches
// both in flight and queued behind the loader's concurrency limit.
func TestArchiveRestoreCleanupCancelsLazyFetches(t *testing.T) {
	source := newLazyRestoreArchive()
	source.blockSelected = true
	fe := &lazyRestoreFrontend{restoreTestFrontend: newRestoreTestFrontend()}
	cleanup, err := restoreArchive(t.Context(), source, fe, newFakeRestoreTarget(), backfillRequest())
	require.NoError(t, err)
	receiveOpts(t, source.logs, "log history")
	for i := range 20 {
		fe.provider(dagui.SpanID{SpanID: [8]byte{byte(i + 1)}}, false)
	}
	// Wait for the in-flight fetches to occupy the loader's limit, leaving
	// the rest queued.
	for range cap(newTraceLoaderFor(t.Context(), nil, "", fe).logSem) {
		receiveOpts(t, source.logs, "a lazy fetch")
	}
	done := make(chan struct{})
	go func() {
		cleanup()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cleanup did not cancel queued lazy fetches")
	}
}

// noBackfillArchive serves a conversation view (the imported root and a
// message span that has an unloaded child) and that child on request,
// recording every stream it is asked for.
type noBackfillArchive struct {
	*restoreTestArchive
	root, message, child dagui.SpanID
	traces, logs         chan archive.StreamOptions
	// served is signaled once each span read has delivered its batch.
	served  chan struct{}
	metrics chan archive.StreamOptions
	// fail ends the initial view with this error, after delivering its
	// spans still running.
	fail error
	// metricsErr fails metric reads, after delivering nothing.
	metricsErr error
	// metricBatches counts the metric batches applied.
	metricBatches atomic.Int32
	// noMetricSelection refuses metric selections, as an older engine's
	// reads are.
	noMetricSelection bool
	// holdFull, when set, keeps a whole-history span read from returning
	// until it is closed, and so the import that made it from finishing.
	holdFull chan struct{}
	// calls records the call closures asked for, and serves closure.
	calls   chan archive.CallClosureQuery
	closure *collogspb.ExportLogsServiceRequest
}

func (s *noBackfillArchive) CallClosure(_ context.Context, _ string, unsealed bool, digests, known []string, consume func(*collogspb.ExportLogsServiceRequest) error) error {
	if unsealed {
		return errors.New("a sealed archive's closure was read unsealed")
	}
	s.calls <- archive.CallClosureQuery{Digests: digests, Known: known}
	if s.closure == nil {
		return archive.ErrCallClosureUnsupported
	}
	return consume(s.closure)
}

func newNoBackfillArchive() *noBackfillArchive {
	base, _, _, _ := canonicalArchive() //nolint:dogsled // Only the transport fixture is needed here.
	base.header.HighWater = archive.HighWater{Spans: 10, Logs: 20, Metrics: 30}
	return &noBackfillArchive{
		restoreTestArchive: base,
		root:               dagui.SpanID{SpanID: trace.SpanID{1}},
		message:            dagui.SpanID{SpanID: trace.SpanID{2}},
		child:              dagui.SpanID{SpanID: trace.SpanID{3}},
		traces:             make(chan archive.StreamOptions, 8),
		logs:               make(chan archive.StreamOptions, 8),
		served:             make(chan struct{}, 8),
		metrics:            make(chan archive.StreamOptions, 8),
		calls:              make(chan archive.CallClosureQuery, 8),
	}
}

// tokenMetrics is one LLM input-token gauge series on span, recorded as a
// streaming provider does: half the tokens, then all of them.
func tokenMetrics(span dagui.SpanID, tokens int64) *colmetricspb.ExportMetricsServiceRequest {
	str := func(key, val string) *commonpb.KeyValue {
		return &commonpb.KeyValue{Key: key, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: val}}}
	}
	point := func(at, value int64) *metricspb.NumberDataPoint {
		return &metricspb.NumberDataPoint{
			Attributes:   []*commonpb.KeyValue{str("model", "test-model"), str(telemetry.MetricsSpanIDAttr, span.String())},
			TimeUnixNano: uint64(time.Unix(at, 0).UnixNano()),
			Value:        &metricspb.NumberDataPoint_AsInt{AsInt: value},
		}
	}
	return &colmetricspb.ExportMetricsServiceRequest{ResourceMetrics: []*metricspb.ResourceMetrics{{
		Resource: &resourcepb.Resource{},
		ScopeMetrics: []*metricspb.ScopeMetrics{{Metrics: []*metricspb.Metric{{
			Name: telemetry.LLMInputTokens,
			Data: &metricspb.Metric_Gauge{Gauge: &metricspb.Gauge{DataPoints: []*metricspb.NumberDataPoint{
				point(10, tokens/2), point(11, tokens),
			}}},
		}}}},
	}}}
}

func (s *noBackfillArchive) span(id, parent dagui.SpanID, attrs ...*commonpb.KeyValue) *tracepb.Span {
	traceID, err := trace.TraceIDFromHex(restoreRequest().traceID)
	if err != nil {
		panic(err)
	}
	span := &tracepb.Span{
		TraceId: traceID[:], SpanId: id.SpanID[:], Name: "archived", Attributes: attrs,
		StartTimeUnixNano: uint64(time.Unix(10, 0).UnixNano()), EndTimeUnixNano: uint64(time.Unix(11, 0).UnixNano()),
	}
	if s.fail != nil {
		span.EndTimeUnixNano = 0
	}
	if parent.IsValid() {
		span.ParentSpanId = parent.SpanID[:]
	}
	return span
}

func (s *noBackfillArchive) Traces(ctx context.Context, _ string, opts archive.StreamOptions, consume func(int64, *coltracepb.ExportTraceServiceRequest) error) (int64, error) {
	s.traces <- opts
	if s.holdFull != nil && opts.Spans != nil && opts.Spans.Full {
		select {
		case <-s.holdFull:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	partial := boolAttr(telemetryattrs.UIPartialAttr, true)
	var spans []*tracepb.Span
	if opts.Spans != nil && len(opts.Spans.Listen) > 0 {
		spans = append(spans, s.span(s.child, s.message, partial))
	} else {
		spans = append(spans, s.span(s.root, dagui.SpanID{}, partial), s.span(s.message, s.root, partial, intAttr(telemetryattrs.UIChildCountAttr, 1)))
	}
	batch := &coltracepb.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{
		Resource: &resourcepb.Resource{}, ScopeSpans: []*tracepb.ScopeSpans{{Spans: spans}},
	}}}
	if err := consume(opts.HighWater, batch); err != nil {
		return 0, err
	}
	s.served <- struct{}{}
	if opts.Spans != nil && len(opts.Spans.Listen) > 0 {
		return opts.HighWater, nil
	}
	return opts.HighWater, s.fail
}

func (s *noBackfillArchive) Logs(_ context.Context, _ string, opts archive.StreamOptions, _ func(int64, *collogspb.ExportLogsServiceRequest) error) (int64, error) {
	s.logs <- opts
	return opts.HighWater, nil
}

func (s *noBackfillArchive) Metrics(_ context.Context, _ string, opts archive.StreamOptions, consume func(int64, *colmetricspb.ExportMetricsServiceRequest) error) (int64, error) {
	s.metrics <- opts
	if s.metricsErr != nil {
		return 0, s.metricsErr
	}
	if s.noMetricSelection && opts.Metrics != nil {
		return 0, archive.ErrSelectionUnsupported
	}
	err := consume(opts.HighWater, tokenMetrics(s.message, 42))
	s.metricBatches.Add(1)
	return opts.HighWater, err
}

// noBackfillPrimaries records the global frontend's SetPrimary calls, which
// the trace loader makes when it is allowed to zoom to the imported root.
func noBackfillPrimaries(t *testing.T) func() []dagui.SpanID {
	prev := Frontend
	t.Cleanup(func() { Frontend = prev })
	var mu sync.Mutex
	var primaries []dagui.SpanID
	Frontend = &idtui.FrontendMock{SetPrimaryFunc: func(id dagui.SpanID) {
		mu.Lock()
		defer mu.Unlock()
		primaries = append(primaries, id)
	}}
	return func() []dagui.SpanID {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(primaries)
	}
}

// TestArchiveRestoreNoBackfill: by default (without --backfill), a restore
// takes the agents from the verified bootstrap as usual, then loads only the
// archive's conversation view instead of the whole history: no full span
// stream, no whole-trace metadata stream, and of the metrics only the LLM
// token metrics the cost totals sum. Children load when
// expanded and own logs when shown, and the live session's root stays
// primary.
func TestArchiveRestoreNoBackfill(t *testing.T) {
	primaries := noBackfillPrimaries(t)
	source := newNoBackfillArchive()
	fe := &lazyRestoreFrontend{restoreTestFrontend: newRestoreTestFrontend()}
	target := newFakeRestoreTarget()
	req := restoreRequest()
	cleanup, err := restoreArchive(t.Context(), source, fe, target, req)
	require.NoError(t, err)
	defer cleanup()
	require.Equal(t, "chief", target.focused, "the verified bootstrap still restores the agents")
	require.Equal(t, req.traceID, fe.traceID.String(), "the log provider serves the restored trace only")

	initial := receiveOpts(t, source.traces, "the conversation view")
	require.Equal(t, &archive.SpanSelection{Conversation: true, DagUIView: true}, initial.Spans,
		"only the conversations, not the whole tree")
	require.EqualValues(t, 10, initial.HighWater)
	<-source.served

	// A shown span's logs load on demand -- only its own, even for a
	// roll-up.
	fe.provider(source.message, true)
	fe.wait()
	own := receiveOpts(t, source.logs, "a shown span's logs")
	require.Equal(t, &archive.LogSelection{SpanID: source.message.String()}, own.Logs,
		"a roll-up does not pull its subtree's output, and there is no whole-trace metadata stream")
	require.EqualValues(t, 20, own.HighWater)
	select {
	case opts := <-source.logs:
		t.Fatalf("follow-up log request: %+v", opts.Logs)
	default:
	}

	// Expanding the message loads its children: one level. (An expand
	// racing the initial load is replayed once it completes.)
	fe.spans(source.message)
	listen := receiveOpts(t, source.traces, "the expanded span's children")
	require.Equal(t, &archive.SpanSelection{NoRoot: true, Listen: []string{source.message.String()}, DagUIView: true}, listen.Spans)
	fe.wait()
	require.NotNil(t, fe.db.Spans.Map[source.child])
	fe.provider(source.child, false)
	fe.wait()
	require.Equal(t, source.child.String(), receiveOpts(t, source.logs, "an expanded span's logs").Logs.SpanID)

	// A live span's children are never read from the archive.
	fe.spans(dagui.SpanID{SpanID: trace.SpanID{9}})
	fe.wait()
	select {
	case opts := <-source.traces:
		t.Fatalf("live span listened in the archive: %+v", opts.Spans)
	default:
	}

	require.Empty(t, primaries(), "the live session's root stays primary")
	root := fe.db.Spans.Map[source.root]
	require.NotNil(t, root)
	require.True(t, root.Passthrough, "the imported root gets out of the way")
	metrics := receiveOpts(t, source.metrics, "the cost metrics")
	require.Equal(t, &archive.MetricSelection{Names: dagui.LLMTokenMetricNames}, metrics.Metrics,
		"only the metrics the cost totals sum")
	require.EqualValues(t, 30, metrics.HighWater)
	require.Eventually(t, func() bool {
		for _, m := range fe.db.LLMTokenMetrics.Snapshot() {
			if m.Model == "test-model" && m.InputTokens == 42 {
				return true
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond, "the restored session's token totals carry over")
	select {
	case opts := <-source.metrics:
		t.Fatalf("a second metric read: %+v", opts.Metrics)
	default:
	}
}

// TestArchiveRestoreNoBackfillFetchesCallClosures: a conversation-only
// restore lets the frontend ask for the call payloads an action needs: the
// recipe closures of the digests it names, from the archive, applied before
// the request returns. An engine that cannot serve them says so.
func TestArchiveRestoreNoBackfillFetchesCallClosures(t *testing.T) {
	noBackfillPrimaries(t)
	source := newNoBackfillArchive()
	frame := &callpbv1.Call{Digest: "xxh3:fetched", Field: "llm", Type: &callpbv1.Type{NamedType: "LLM"}}
	data, err := proto.Marshal(frame)
	require.NoError(t, err)
	var payload log.Record
	payload.SetBody(attribute.ByteSliceValue(data))
	payload.AddAttributes(attribute.String(telemetry.ContentTypeAttr, telemetryattrs.CallPayloadContentType))
	source.closure = controlLogs(payload)
	fe := &lazyRestoreFrontend{restoreTestFrontend: newRestoreTestFrontend()}
	cleanup, err := restoreArchive(t.Context(), source, fe, newFakeRestoreTarget(), restoreRequest())
	require.NoError(t, err)
	defer cleanup()
	require.NotNil(t, fe.calls, "the frontend can ask for call payloads")
	// The test frontend applies imports in the caller's goroutine, not an
	// event loop: let the initial imports finish first.
	receiveOpts(t, source.traces, "the conversation view")
	<-source.served
	receiveOpts(t, source.metrics, "the cost metrics")
	require.Eventually(t, func() bool { return len(fe.db.LLMTokenMetrics.Snapshot()) > 0 }, 5*time.Second, 10*time.Millisecond)
	fe.wait()

	require.NoError(t, fe.calls([]string{frame.Digest}, []string{"xxh3:held"}))
	require.Equal(t, archive.CallClosureQuery{Digests: []string{frame.Digest}, Known: []string{"xxh3:held"}}, <-source.calls)
	require.NotNil(t, fe.db.Call(frame.Digest), "the closure is applied before the request returns")

	source.closure = nil
	err = fe.calls([]string{"xxh3:other"}, nil)
	require.ErrorContains(t, err, "predates")
}

// TestArchiveRestoreNoBackfillOffersBackfill: a conversation-only restore
// offers the whole-history import --backfill would have run, for /backfill:
// once, in the background, with every span, the metadata records and every
// metric -- but the token metrics the restore already summed, which a replay
// would count again. When the engine could not select them, the restore took
// none, and /backfill brings them.
func TestArchiveRestoreNoBackfillOffersBackfill(t *testing.T) {
	for _, selectable := range []bool{true, false} {
		t.Run(fmt.Sprintf("selectable=%t", selectable), func(t *testing.T) {
			noBackfillPrimaries(t)
			source := newNoBackfillArchive()
			source.noMetricSelection = !selectable
			// The fake archive answers at once, so the whole history could
			// finish loading before a second /backfill: hold it until then.
			source.holdFull = make(chan struct{})
			fe := &lazyRestoreFrontend{restoreTestFrontend: newRestoreTestFrontend()}
			req := restoreRequest()
			var backfill func() error
			req.offerBackfill = func(f func() error) { backfill = f }
			cleanup, err := restoreArchive(t.Context(), source, fe, newFakeRestoreTarget(), req)
			require.NoError(t, err)
			defer cleanup()
			require.NotNil(t, backfill)
			receiveOpts(t, source.traces, "the conversation view")
			<-source.served
			receiveOpts(t, source.metrics, "the cost metrics")
			if selectable {
				require.Eventually(t, func() bool { return source.metricBatches.Load() == 1 }, 5*time.Second, 10*time.Millisecond)
			}

			require.NoError(t, backfill())
			require.ErrorContains(t, backfill(), "already loading", "the whole history loads once")
			close(source.holdFull)
			spans := receiveOpts(t, source.traces, "the whole span history")
			require.Equal(t, &archive.SpanSelection{Full: true, DagUIView: true}, spans.Spans)
			require.Equal(t, &archive.LogSelection{Records: archive.LogRecordsMetadata}, receiveOpts(t, source.logs, "the metadata history").Logs)
			require.Nil(t, receiveOpts(t, source.metrics, "the metric history").Metrics, "every metric")
			want := int32(1)
			if selectable {
				want = 2
			}
			require.Eventually(t, func() bool { return source.metricBatches.Load() == want }, 5*time.Second, 10*time.Millisecond)
			snapshot := fe.db.LLMTokenMetrics.Snapshot()
			require.Len(t, snapshot, 1)
			require.EqualValues(t, 42, snapshot[0].InputTokens, "every token counted once")
			require.Eventually(t, func() bool {
				err := backfill()
				return err != nil && strings.Contains(err.Error(), "already loaded")
			}, 5*time.Second, 10*time.Millisecond, "a completed backfill says so")
		})
	}
}

// TestArchiveRestoreBackfillRetriesAfterFailure: a /backfill that failed may
// run again; one that completed says so.
func TestArchiveRestoreBackfillRetriesAfterFailure(t *testing.T) {
	noBackfillPrimaries(t)
	source := newNoBackfillArchive()
	fe := &lazyRestoreFrontend{restoreTestFrontend: newRestoreTestFrontend()}
	req := restoreRequest()
	var backfill func() error
	req.offerBackfill = func(f func() error) { backfill = f }
	cleanup, err := restoreArchive(t.Context(), source, fe, newFakeRestoreTarget(), req)
	require.NoError(t, err)
	defer cleanup()
	receiveOpts(t, source.traces, "the conversation view")
	<-source.served
	receiveOpts(t, source.metrics, "the cost metrics")
	require.Eventually(t, func() bool { return source.metricBatches.Load() == 1 }, 5*time.Second, 10*time.Millisecond)

	source.metricsErr = archive.ErrCorrupt
	require.NoError(t, backfill())
	receiveOpts(t, source.metrics, "the failing metric history")
	require.Eventually(t, func() bool {
		err := backfill()
		return err == nil
	}, 5*time.Second, 10*time.Millisecond, "a failed backfill may run again")
	receiveOpts(t, source.metrics, "the retried metric history")
}

// TestImportLLMTokenMetricsWithoutMetricSelection: an engine that cannot
// select metrics by name would stream all of them; the restore goes without
// the cost totals rather than read that, and does not report it as a failed
// import. Any other failure is reported.
func TestImportLLMTokenMetricsWithoutMetricSelection(t *testing.T) {
	source := newNoBackfillArchive()
	cut, err := archiveCut(source.header)
	require.NoError(t, err)
	fe := newRestoreTestFrontend()
	importer, err := enginetel.NewArchiveTraceImporter(enginetel.TraceImportSinks{
		Spans: fe.SpanExporter(), Logs: fe.LogExporter(), Metrics: fe.MetricExporter(), Barrier: fe,
	}, cut)
	require.NoError(t, err)

	source.metricsErr = fmt.Errorf("%w: metric names", archive.ErrSelectionUnsupported)
	taken, err := importLLMTokenMetrics(t.Context(), source, source.header.TraceID, importer, cut)
	require.NoError(t, err)
	require.False(t, taken)
	receiveOpts(t, source.metrics, "the cost metrics")
	select {
	case opts := <-source.metrics:
		t.Fatalf("an unsupported metric selection was retried: %+v", opts.Metrics)
	default:
	}
	require.Empty(t, fe.db.LLMTokenMetrics.Snapshot())

	source.metricsErr = archive.ErrCorrupt
	taken, err = importLLMTokenMetrics(t.Context(), source, source.header.TraceID, importer, cut)
	require.ErrorIs(t, err, archive.ErrCorrupt)
	require.True(t, taken, "a failure part way may have taken some")
}

// TestArchiveRestoreNoBackfillSealsAfterFailure: a conversation view that
// fails part way, after retrying a transient error, still seals what it
// delivered at the archive's cut, so nothing restored renders as running,
// and what arrived stays expandable.
func TestArchiveRestoreNoBackfillSealsAfterFailure(t *testing.T) {
	noBackfillPrimaries(t)
	source := newNoBackfillArchive()
	source.fail = archive.ErrTransient
	fe := &lazyRestoreFrontend{restoreTestFrontend: newRestoreTestFrontend()}
	cleanup, err := restoreArchive(t.Context(), source, fe, newFakeRestoreTarget(), restoreRequest())
	require.NoError(t, err)
	defer cleanup()

	receiveOpts(t, source.traces, "the conversation view")
	<-source.served
	// Expanded while the view is still failing: the expand is parked until
	// the view gives up.
	fe.spans(source.message)
	for i := range 2 {
		opts := receiveOpts(t, source.traces, "a retried conversation view")
		require.True(t, opts.Spans.Conversation, "retry %d", i)
	}
	listen := receiveOpts(t, source.traces, "an expand after the failure")
	require.Equal(t, []string{source.message.String()}, listen.Spans.Listen, "what arrived stays expandable")
	fe.wait()
	select {
	case opts := <-source.traces:
		t.Fatalf("a transient failure is retried only twice: %+v", opts.Spans)
	default:
	}
	for _, id := range []dagui.SpanID{source.root, source.message, source.child} {
		span := fe.db.Spans.Map[id]
		require.NotNil(t, span)
		require.False(t, span.IsRunning(), "a delivered span is sealed")
	}
}
