package tracesource

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/dagger/dagger/engine/archive"
	"github.com/dagger/dagger/internal/cloud"
	"github.com/stretchr/testify/require"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
)

type archiveReader struct {
	spans, logs, metrics []archive.StreamOptions
	failure              error
}

func (r *archiveReader) Traces(_ context.Context, _ string, opts archive.StreamOptions, cb func(int64, *coltracepb.ExportTraceServiceRequest) error) (int64, error) {
	r.spans = append(r.spans, opts)
	if r.failure != nil {
		return 0, r.failure
	}
	return opts.HighWater, cb(opts.HighWater, &coltracepb.ExportTraceServiceRequest{})
}
func (r *archiveReader) Logs(_ context.Context, _ string, opts archive.StreamOptions, cb func(int64, *collogspb.ExportLogsServiceRequest) error) (int64, error) {
	r.logs = append(r.logs, opts)
	return opts.HighWater, cb(opts.HighWater, &collogspb.ExportLogsServiceRequest{})
}
func (r *archiveReader) Metrics(_ context.Context, _ string, opts archive.StreamOptions, cb func(int64, *colmetricspb.ExportMetricsServiceRequest) error) (int64, error) {
	r.metrics = append(r.metrics, opts)
	return opts.HighWater, cb(opts.HighWater, &colmetricspb.ExportMetricsServiceRequest{})
}

type importSink struct{ seals int }

func (*importSink) ImportSpans(context.Context, *coltracepb.ExportTraceServiceRequest) error {
	return nil
}
func (*importSink) ImportLogs(context.Context, *collogspb.ExportLogsServiceRequest) error { return nil }
func (*importSink) ImportMetrics(context.Context, *colmetricspb.ExportMetricsServiceRequest) error {
	return nil
}
func (s *importSink) Seal(context.Context) error { s.seals++; return nil }

func TestStoreSelectionsStayPinned(t *testing.T) {
	r := &archiveReader{}
	seal := time.Unix(123, 0)
	s := NewStore(r, archive.Manifest{TraceID: "trace", SealAt: &seal, HighWater: archive.HighWater{Spans: 10, Logs: 20, Metrics: 30}})
	require.Equal(t, seal, s.SealTime())
	cb := func(context.Context, *coltracepb.ExportTraceServiceRequest) error { return nil }
	require.NoError(t, s.FetchSpans(t.Context(), "trace", cloud.SpanSelection{Incremental: true, DagUIView: true}, cb))
	require.Empty(t, r.logs, "priority load must not download log history")
	require.NoError(t, s.FetchSpans(t.Context(), "trace", cloud.SpanSelection{NoRoot: true, Listen: []string{"span"}, DagUIView: true}, cb))
	require.Equal(t, &archive.SpanSelection{NoRoot: true, Listen: []string{"span"}, DagUIView: true}, r.spans[1].Spans)
	for _, opts := range r.spans {
		require.False(t, opts.Unsealed)
		require.EqualValues(t, 10, opts.HighWater)
	}
	require.NoError(t, s.FetchLogs(t.Context(), "trace", cloud.LogSelection{SpanID: "span", Descendants: true, Records: cloud.LogRecordsLogs}, func(context.Context, *collogspb.ExportLogsServiceRequest) error { return nil }))
	require.Equal(t, &archive.LogSelection{SpanID: "span", Descendants: true, Records: archive.LogRecordsLogs}, r.logs[0].Logs)
	require.EqualValues(t, 20, r.logs[0].HighWater)
	require.ErrorContains(t, s.FetchSpans(t.Context(), "other", cloud.SpanSelection{}, cb), "pinned")
	require.Len(t, r.spans, 2)
}

// TestStoreListenIsChunked: the engine refuses more than MaxListenSpans
// listened subtrees per request, so a large backfill (e.g. every surfaced
// failed check of a big run) is split, with the roots asked for only once.
func TestStoreListenIsChunked(t *testing.T) {
	r := &archiveReader{}
	seal := time.Unix(123, 0)
	s := NewStore(r, archive.Manifest{TraceID: "trace", SealAt: &seal, HighWater: archive.HighWater{Spans: 10}})
	ids := make([]string, 2*archive.MaxListenSpans+88)
	for i := range ids {
		ids[i] = fmt.Sprintf("%016x", i+1)
	}
	batches := 0
	require.NoError(t, s.FetchSpans(t.Context(), "trace", cloud.SpanSelection{Listen: ids, Incremental: true, DagUIView: true}, func(context.Context, *coltracepb.ExportTraceServiceRequest) error {
		batches++
		return nil
	}))
	require.Len(t, r.spans, 3)
	require.Equal(t, 3, batches)
	var got []string
	for i, opts := range r.spans {
		require.LessOrEqual(t, len(opts.Spans.Listen), archive.MaxListenSpans)
		require.Equal(t, i > 0, opts.Spans.NoRoot, "only the first request includes the roots")
		require.False(t, opts.Spans.Full)
		require.True(t, opts.Spans.DagUIView)
		_, err := opts.SelectionQuery("traces")
		require.NoError(t, err, "every chunk is a valid archive request")
		got = append(got, opts.Spans.Listen...)
	}
	require.Equal(t, ids, got)
}

// TestStoreConversationOnly: a conversation-only store narrows the priority
// roots to the agents' conversations; listens and full reads are unchanged.
func TestStoreConversationOnly(t *testing.T) {
	r := &archiveReader{}
	seal := time.Unix(123, 0)
	s := NewStore(r, archive.Manifest{TraceID: "trace", SealAt: &seal, HighWater: archive.HighWater{Spans: 10}}).ConversationOnly()
	cb := func(context.Context, *coltracepb.ExportTraceServiceRequest) error { return nil }
	listen := []string{fmt.Sprintf("%016x", 1)}
	require.NoError(t, s.FetchSpans(t.Context(), "trace", cloud.SpanSelection{Incremental: true, DagUIView: true}, cb))
	require.NoError(t, s.FetchSpans(t.Context(), "trace", cloud.SpanSelection{NoRoot: true, Listen: listen, Incremental: true, DagUIView: true}, cb))
	require.NoError(t, s.FetchSpans(t.Context(), "trace", cloud.SpanSelection{DagUIView: true}, cb))
	require.Equal(t, []*archive.SpanSelection{
		{Conversation: true, DagUIView: true},
		{NoRoot: true, Listen: listen, DagUIView: true},
		{Full: true, DagUIView: true},
	}, []*archive.SpanSelection{r.spans[0].Spans, r.spans[1].Spans, r.spans[2].Spans})
	for _, opts := range r.spans {
		_, err := opts.SelectionQuery("traces")
		require.NoError(t, err, "every read is a valid archive request")
	}
}

type bootstrapReader struct {
	archiveReader
	header archive.BootstrapHeader
	err    error
}

func (r *bootstrapReader) Bootstrap(_ context.Context, _ string, cb func(archive.BootstrapHeader, archive.BootstrapBatch) error) (archive.BootstrapResult, error) {
	if r.err != nil {
		return archive.BootstrapResult{}, r.err
	}
	return archive.BootstrapResult{}, cb(r.header, archive.BootstrapBatch{Logs: &collogspb.ExportLogsServiceRequest{}})
}

type bootstrapSink struct {
	importSink
	imported bool
}

func (s *bootstrapSink) ImportLogs(context.Context, *collogspb.ExportLogsServiceRequest) error {
	s.imported = true
	return nil
}

func TestStoreBootstrapUsesSelectedCut(t *testing.T) {
	seal := time.Unix(123, 0).UTC()
	r := &bootstrapReader{header: archive.BootstrapHeader{TraceID: "trace", SealAt: seal.Format(time.RFC3339Nano), HighWater: archive.HighWater{Logs: 42}}}
	s := NewStore(r, archive.Manifest{TraceID: "trace", SealAt: &seal, HighWater: r.header.HighWater})
	sink := &bootstrapSink{}
	require.NoError(t, s.FetchBootstrap(t.Context(), sink))
	require.True(t, sink.imported, "agent control must be imported for trace inspection")
	require.Empty(t, r.logs, "bootstrap must not download ordinary log history")
	sink.imported = false
	r.header.HighWater.Logs++
	require.ErrorIs(t, s.FetchBootstrap(t.Context(), sink), archive.ErrCorrupt)
	require.False(t, sink.imported)
	r.err = archive.ErrCleanMiss
	require.ErrorIs(t, s.FetchBootstrap(t.Context(), sink), archive.ErrCleanMiss)
	require.False(t, sink.imported)
}

// A plain session's archive has no agent roster to show, and its engine
// refuses the agent bootstrap; displaying it must not ask.
func TestStoreSkipsTelemetryOnlyBootstrap(t *testing.T) {
	seal := time.Unix(123, 0).UTC()
	r := &bootstrapReader{err: archive.ErrCleanMiss}
	s := NewStore(r, archive.Manifest{TraceID: "trace", TelemetryOnly: true, SealAt: &seal})
	sink := &bootstrapSink{}
	require.NoError(t, s.FetchBootstrap(t.Context(), sink))
	require.False(t, sink.imported)
}

type spansAndLogsSink struct{ importSink }

func (*spansAndLogsSink) DiscardsMetrics() bool { return true }

// A sink that discards metrics doesn't have them read.
func TestStoreWholeTraceSkipsDiscardedMetrics(t *testing.T) {
	r := &archiveReader{}
	s := NewStore(r, archive.Manifest{TraceID: "trace", HighWater: archive.HighWater{Spans: 10, Logs: 20, Metrics: 30}})
	sink := &spansAndLogsSink{}
	require.NoError(t, s.FetchTrace(t.Context(), "trace", sink))
	require.Len(t, r.spans, 1)
	require.Len(t, r.logs, 1)
	require.Empty(t, r.metrics)
	require.Equal(t, 1, sink.seals)
}

func TestStoreWholeTraceAndFailure(t *testing.T) {
	r := &archiveReader{}
	s := NewStore(r, archive.Manifest{TraceID: "trace", HighWater: archive.HighWater{Spans: 10, Logs: 20, Metrics: 30}})
	sink := &importSink{}
	require.NoError(t, s.FetchTrace(t.Context(), "trace", sink))
	require.Nil(t, r.spans[0].Spans)
	require.Nil(t, r.logs[0].Logs)
	require.EqualValues(t, 30, r.metrics[0].HighWater)
	require.Equal(t, 1, sink.seals)
	r.failure = errors.New("corrupt data after source selection")
	require.ErrorIs(t, s.FetchTrace(t.Context(), "trace", sink), r.failure)
	require.Equal(t, 2, sink.seals, "failed display imports seal partial spans without hiding the error")
}

type searchReader struct {
	archiveReader
	unsealed bool
	search   archive.LogSearch
}

func (r *searchReader) SearchLogs(_ context.Context, _ string, unsealed bool, search archive.LogSearch) (archive.LogSearchResult, error) {
	r.unsealed, r.search = unsealed, search
	return archive.LogSearchResult{Matches: []archive.LogMatch{{SpanID: "span"}}}, nil
}

// TestStoreSearchLogs: a store searches its trace's archive, and only it.
func TestStoreSearchLogs(t *testing.T) {
	r := &searchReader{}
	s := &Store{reader: r, manifest: archive.Manifest{TraceID: "trace"}, unsealed: true}
	result, err := s.SearchLogs(t.Context(), "trace", archive.LogSearch{Pattern: "boom"})
	require.NoError(t, err)
	require.Len(t, result.Matches, 1)
	require.True(t, r.unsealed)
	require.Equal(t, "boom", r.search.Pattern)
	_, err = s.SearchLogs(t.Context(), "other", archive.LogSearch{Pattern: "boom"})
	require.ErrorContains(t, err, "pinned")
	_, err = NewStore(&archiveReader{}, archive.Manifest{TraceID: "trace"}).SearchLogs(t.Context(), "trace", archive.LogSearch{Pattern: "boom"})
	require.ErrorContains(t, err, "does not support log search")
}
