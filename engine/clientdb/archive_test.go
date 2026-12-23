package clientdb

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql/call/callpbv1"
	"github.com/dagger/dagger/engine/agentcontrol"
	"github.com/dagger/dagger/engine/telemetryattrs"
	telemetry "github.com/dagger/otel-go"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	"google.golang.org/protobuf/proto"
)

func TestArchiveCheckpointFsyncFailureAndReopen(t *testing.T) {
	root := t.TempDir()
	db, err := openStore(t.Context(), root, "client", telemetryTailBudget)
	require.NoError(t, err)
	_, err = db.AppendLogs([]Log{{Body: []byte("first")}})
	require.NoError(t, err)
	syncErr := errors.New("fsync unavailable")
	db.logs.spill.testSyncHook = func() error { return syncErr }
	_, err = db.Checkpoint(t.Context())
	require.ErrorIs(t, err, syncErr)
	// A failed fsync is not persistence success, but the next barrier can retry.
	db.logs.spill.testSyncHook = nil
	cut, err := db.Checkpoint(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 1, cut.Logs)
	_, err = db.AppendLogs([]Log{{Body: []byte("after cut")}})
	require.NoError(t, err)
	rows, err := db.SelectLogsRange(t.Context(), SelectLogsRangeParams{ThroughID: cut.Logs, Limit: 100})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.NoError(t, db.Close())
	reopened, err := openStore(t.Context(), root, "client", telemetryTailBudget)
	require.NoError(t, err)
	defer reopened.Close()
	rows, err = reopened.SelectLogsRange(t.Context(), SelectLogsRangeParams{ThroughID: cut.Logs, Limit: 100})
	require.NoError(t, err)
	require.Equal(t, []byte("first"), rows[0].Body)
}

func TestArchiveIndexRevisionAndReopening(t *testing.T) {
	const traceID = "01000000000000000000000000000000"
	root := t.TempDir()
	db, err := openStore(t.Context(), root, "client", telemetryTailBudget)
	require.NoError(t, err)
	a := agentcontrol.Agent{Key: agentcontrol.Key{Namespace: agentcontrol.Namespace{Session: "session", Trace: traceID, Incarnation: "incarnation"}, Handle: "worker"}, Revision: 9, State: "IDLE", Digest: "recipe"}
	appendAgent := func(a agentcontrol.Agent) {
		var attrs []*commonpb.KeyValue
		r := a.Record()
		r.WalkAttributes(func(kv attribute.KeyValue) bool {
			attrs = append(attrs, &commonpb.KeyValue{Key: string(kv.Key), Value: telemetry.LogValueToPB(kv.Value)})
			return true
		})
		encoded, err := MarshalProtoList(attrs)
		require.NoError(t, err)
		body, err := proto.Marshal(telemetry.LogValueToPB(r.Body()))
		require.NoError(t, err)
		_, err = db.AppendLogs([]Log{{TraceID: sql.NullString{String: traceID, Valid: true}, Attributes: encoded, Body: body}})
		require.NoError(t, err)
	}
	appendAgent(a)
	old := a
	old.Revision = 2
	old.Digest = "obsolete"
	appendAgent(old)
	// Display reads the newest revision, unverified.
	latest, err := db.AgentControlRows(t.Context())
	require.NoError(t, err)
	require.Len(t, latest, 1)
	require.EqualValues(t, 1, latest[0].ID)
	want := agentcontrol.Expectation{Agents: map[agentcontrol.Key]int64{a.Key: 9}}
	cut, err := db.Checkpoint(t.Context())
	require.NoError(t, err)
	rows, err := db.ControlRows(t.Context(), traceID, cut.Logs, want)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.EqualValues(t, 1, rows[0].ID)
	require.NoError(t, db.Close())
	db, err = openStore(t.Context(), root, "client", telemetryTailBudget)
	require.NoError(t, err)
	defer db.Close()
	rows, err = db.ControlRows(t.Context(), traceID, cut.Logs, want)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	want.Agents[a.Key] = 10
	_, err = db.ControlRows(t.Context(), traceID, cut.Logs, want)
	require.Error(t, err, "latest received state is not evidence of producer completeness")
}

func TestAgentSpanIDs(t *testing.T) {
	db, err := openStore(t.Context(), t.TempDir(), "client", telemetryTailBudget)
	require.NoError(t, err)
	defer db.Close()
	agentAttrs, err := MarshalProtoList([]*commonpb.KeyValue{{Key: telemetryattrs.AgentIDAttr, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "worker"}}}})
	require.NoError(t, err)
	_, err = db.AppendSpans([]Span{
		{TraceID: "t", SpanID: "loop"},
		{TraceID: "t", SpanID: "work"},
		// The agent attributes may arrive on a later snapshot.
		{TraceID: "t", SpanID: "loop", Attributes: agentAttrs},
	})
	require.NoError(t, err)
	require.Equal(t, map[string]struct{}{"loop": {}}, db.AgentSpanIDs())
}

func TestArchiveCallPayload(t *testing.T) {
	const traceID = "01000000000000000000000000000000"
	db, err := openStore(t.Context(), t.TempDir(), "client", telemetryTailBudget)
	require.NoError(t, err)
	defer db.Close()
	inTrace := func(row Log, trace string) Log {
		row.TraceID = sql.NullString{String: trace, Valid: true}
		return row
	}
	malformed := callPayloadLog(t, &callpbv1.Call{Digest: "xxh3:bad"})
	malformed.Body = []byte("not a proto")
	_, err = db.AppendLogs([]Log{
		inTrace(callPayloadLog(t, &callpbv1.Call{Digest: "xxh3:aaaa", Field: "first"}), traceID),
		inTrace(callPayloadLog(t, &callpbv1.Call{Digest: "xxh3:aaaa", Field: "again"}), traceID),
		inTrace(callPayloadLog(t, &callpbv1.Call{Digest: "xxh3:other"}), "02000000000000000000000000000000"),
		inTrace(malformed, traceID),
	})
	require.NoError(t, err)

	cut := HighWater{Logs: 4}
	row, err := db.CallPayload(t.Context(), traceID, "xxh3:aaaa", cut)
	require.NoError(t, err)
	require.EqualValues(t, 1, row.ID, "the first publication wins")
	_, err = db.CallPayload(t.Context(), traceID, "xxh3:aaaa", HighWater{})
	require.Error(t, err, "a row beyond the cut is not persisted")
	_, err = db.CallPayload(t.Context(), traceID, "xxh3:other", cut)
	require.Error(t, err, "a payload from another trace is not this archive's")
	_, err = db.CallPayload(t.Context(), traceID, "xxh3:bad", cut)
	require.Error(t, err)

	// A malformed payload fails only its own lookup, not the trace's control rows.
	_, err = db.ControlRows(t.Context(), traceID, 4, agentcontrol.Expectation{})
	require.NoError(t, err)
}

// CallRows names the rows CallPayload reads for a digest, within the cut, and
// they change only when the store gains a row that carries the frame: a newer
// snapshot of the span, or the payload log.
func TestCallRowsFollowTheRowsThatCarryAFrame(t *testing.T) {
	const traceID = "01000000000000000000000000000000"
	db, err := openStore(t.Context(), t.TempDir(), "client", telemetryTailBudget)
	require.NoError(t, err)
	defer db.Close()
	spanRow := func(spanID string) Span {
		return Span{TraceID: traceID, SpanID: spanID, Attributes: stringAttrsList(t,
			telemetry.DagDigestAttr, "xxh3:call", telemetry.DagCallAttr, "frame")}
	}
	rows := func(cut HighWater) [2]int64 {
		spanID, logID := db.CallRows("xxh3:call", cut)
		return [2]int64{spanID, logID}
	}
	all := HighWater{Spans: 100, Logs: 100}

	require.Equal(t, [2]int64{}, rows(all), "a store that holds no frame of the call")
	_, err = db.AppendSpans([]Span{{TraceID: traceID, SpanID: "0000000000000009"}})
	require.NoError(t, err)
	require.Equal(t, [2]int64{}, rows(all), "a span of another call is no carrier")

	_, err = db.AppendSpans([]Span{spanRow("0000000000000001")})
	require.NoError(t, err)
	first := rows(all)
	require.NotZero(t, first[0])
	require.Zero(t, first[1])
	_, err = db.AppendSpans([]Span{spanRow("0000000000000001")})
	require.NoError(t, err)
	second := rows(all)
	require.Greater(t, second[0], first[0], "a newer snapshot of the span is the carrier")
	require.Equal(t, [2]int64{}, rows(HighWater{Spans: second[0] - 1}), "the index holds the newest snapshot only, which a cut before it does not hold")
	require.Equal(t, second, rows(HighWater{Spans: second[0]}), "the newest snapshot, when the cut holds it")

	_, err = db.AppendLogs([]Log{callPayloadLog(t, &callpbv1.Call{Digest: "xxh3:call", Field: "first"})})
	require.NoError(t, err)
	third := rows(all)
	require.Equal(t, second[0], third[0])
	require.NotZero(t, third[1], "the payload log is a carrier")
}

// A spanned call's frame rides its span alone. CallPayload serves it as the
// payload record the producer would have logged, within the span cut.
func TestArchiveCallPayloadFromSpan(t *testing.T) {
	const traceID = "01000000000000000000000000000000"
	db, err := openStore(t.Context(), t.TempDir(), "client", telemetryTailBudget)
	require.NoError(t, err)
	defer db.Close()
	frame := &callpbv1.Call{Digest: "xxh3:span", Field: "withExec"}
	payload, err := proto.MarshalOptions{Deterministic: true}.Marshal(frame)
	require.NoError(t, err)
	encoded := base64.StdEncoding.EncodeToString(payload)
	spanRow := func(trace, spanID, digest string) Span {
		return Span{TraceID: trace, SpanID: spanID, StartTime: 42, Attributes: stringAttrsList(t,
			telemetry.DagDigestAttr, digest, telemetry.DagCallAttr, encoded)}
	}
	_, err = db.AppendSpans([]Span{
		spanRow(traceID, "0000000000000001", "xxh3:span"),
		spanRow("02000000000000000000000000000000", "0000000000000002", "xxh3:foreign"),
		// A frame filed under a digest it does not carry is refused.
		spanRow(traceID, "0000000000000003", "xxh3:mislabeled"),
	})
	require.NoError(t, err)

	row, err := db.CallPayload(t.Context(), traceID, "xxh3:span", HighWater{Spans: 3})
	require.NoError(t, err)
	require.Zero(t, row.ID, "a synthesized row has no log row ID")
	require.Equal(t, traceID, row.TraceID.String)
	require.Equal(t, "0000000000000001", row.SpanID.String)
	require.EqualValues(t, 42, row.Timestamp)
	rec, err := DecodeLogRecord(row)
	require.NoError(t, err)
	var contentType, digest string
	rec.WalkAttributes(func(kv attribute.KeyValue) bool {
		switch kv.Key {
		case telemetry.ContentTypeAttr:
			contentType = kv.Value.AsString()
		case telemetryattrs.CallPayloadDigestAttr:
			digest = kv.Value.AsString()
		}
		return true
	})
	require.Equal(t, telemetryattrs.CallPayloadContentType, contentType)
	require.Equal(t, "xxh3:span", digest)
	require.Equal(t, payload, rec.Body().AsByteSlice(), "the body is the producer's encoded call")
	decoded, err := CallPayloadBody(row)
	require.NoError(t, err)
	require.Equal(t, "withExec", decoded.GetField())

	_, err = db.CallPayload(t.Context(), traceID, "xxh3:span", HighWater{Logs: 3})
	require.Error(t, err, "a span beyond the span cut is not persisted")
	_, err = db.CallPayload(t.Context(), traceID, "xxh3:foreign", HighWater{Spans: 3})
	require.Error(t, err, "a span from another trace is not this archive's")
	_, err = db.CallPayload(t.Context(), traceID, "xxh3:mislabeled", HighWater{Spans: 3})
	require.Error(t, err)

	// A payload log row, when there is one, is preferred.
	logged := callPayloadLog(t, frame)
	logged.TraceID = sql.NullString{String: traceID, Valid: true}
	_, err = db.AppendLogs([]Log{logged})
	require.NoError(t, err)
	row, err = db.CallPayload(t.Context(), traceID, "xxh3:span", HighWater{Spans: 3, Logs: 1})
	require.NoError(t, err)
	require.EqualValues(t, 1, row.ID)
}

// Rows appended durably, such as agent control records, are on file before any
// reader sees them, along with the span rows appended before them. Rows
// appended while they are written don't wait for the write, and readers see
// them only after.
func TestAppendLogsDurablyShowsRowsOnlyOnceWritten(t *testing.T) {
	ctx := t.Context()
	store, err := openStore(ctx, t.TempDir(), "client", telemetryTailBudget)
	require.NoError(t, err)
	defer func() { require.NoError(t, store.closeStreams()) }()

	_, err = store.AppendSpans([]Span{{TraceID: "trace", SpanID: "call"}})
	require.NoError(t, err)
	_, err = store.AppendLogs([]Log{{Body: []byte("before")}})
	require.NoError(t, err)

	writing, allowWrite := holdLogWrites(t, store)
	defer allowWrite() // before closing the streams, which waits for the write
	appended := make(chan error, 1)
	go func() {
		_, err := store.AppendLogsDurably(ctx, []Log{{Body: []byte("control")}})
		appended <- err
	}()
	<-writing

	_, err = store.AppendLogs([]Log{{Body: []byte("after")}})
	require.NoError(t, err, "an append doesn't wait for the durable write")
	require.Equal(t, []string{"before"}, logBodies(t, store))
	require.EqualValues(t, 1, store.HighWater().Logs)
	require.EqualValues(t, 1, store.spans.spill.lastID, "span rows appended earlier are on file first")

	allowWrite()
	require.NoError(t, <-appended)
	require.Equal(t, []string{"before", "control", "after"}, logBodies(t, store))
	require.GreaterOrEqual(t, store.logs.spill.lastID, int64(2), "the durable rows are on file")
}

// A caller that stops waiting doesn't stop the write: the rows stay hidden
// until they are on file, and are shown then.
func TestAppendLogsDurablyShowsRowsOnlyOnceWrittenAfterCancel(t *testing.T) {
	store, err := openStore(t.Context(), t.TempDir(), "client", telemetryTailBudget)
	require.NoError(t, err)
	defer func() { require.NoError(t, store.closeStreams()) }()

	writing, allowWrite := holdLogWrites(t, store)
	defer allowWrite()
	ctx, cancel := context.WithCancel(t.Context())
	appended := make(chan error, 1)
	go func() {
		_, err := store.AppendLogsDurably(ctx, []Log{{Body: []byte("control")}})
		appended <- err
	}()
	<-writing
	cancel()
	require.ErrorIs(t, <-appended, context.Canceled)
	require.Empty(t, logBodies(t, store), "rows the write hasn't finished stay hidden")

	allowWrite()
	require.Eventually(t, func() bool {
		return slices.Equal([]string{"control"}, logBodies(t, store))
	}, 10*time.Second, time.Millisecond)
	require.EqualValues(t, 1, store.logs.spill.lastID)
}

// Indexing reads every appended row, so a store first indexed while a durable
// write is in progress indexes it at once rather than waiting for the write.
func TestAppendLogsDurablyLetsIndexingFinish(t *testing.T) {
	store, err := openStoreStreams(t.Context(), t.TempDir(), "client", telemetryTailBudget, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, store.closeStreams()) }()

	writing, allowWrite := holdLogWrites(t, store)
	defer allowWrite()
	go func() {
		_, _ = store.AppendLogsDurably(t.Context(), []Log{{Body: []byte("control")}})
	}()
	<-writing

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	require.NoError(t, store.ensureIndexed(ctx))
	store.logs.indexMu.Lock()
	defer store.logs.indexMu.Unlock()
	require.EqualValues(t, 1, store.logs.indexedTo)
}

// holdLogWrites makes the store's log file writes wait until allowWrite is
// called. writing receives once a write is waiting.
func holdLogWrites(t *testing.T, store *DB) (writing <-chan struct{}, allowWrite func()) {
	t.Helper()
	spill := store.logs.spill
	waiting := make(chan struct{}, 1)
	write := make(chan struct{})
	spill.testWriteHook = func(buf []byte) (int, error) {
		select {
		case waiting <- struct{}{}:
		default:
		}
		<-write
		return spill.file.Write(buf)
	}
	return waiting, sync.OnceFunc(func() { close(write) })
}

// How long a durable append took to write its rows is reported apart from the
// rest of the append, so that a slow write can be told from a slow append.
func TestAppendLogsDurablyReportsHowLongTheWriteTook(t *testing.T) {
	ctx := t.Context()
	store, err := openStore(ctx, t.TempDir(), "client", telemetryTailBudget)
	require.NoError(t, err)
	defer func() { require.NoError(t, store.closeStreams()) }()

	writing, allowWrite := holdLogWrites(t, store)
	defer allowWrite() // before closing the streams, which waits for the write
	type result struct {
		stats AppendStats
		err   error
	}
	appended := make(chan result, 1)
	go func() {
		stats, err := store.AppendLogsDurably(ctx, []Log{{Body: []byte("control")}})
		appended <- result{stats, err}
	}()
	<-writing
	const held = 50 * time.Millisecond
	time.Sleep(held)
	allowWrite()
	res := <-appended
	require.NoError(t, res.err)
	require.GreaterOrEqual(t, res.stats.FlushDuration, held)

	plain, err := store.AppendLogs([]Log{{Body: []byte("plain")}})
	require.NoError(t, err)
	require.Zero(t, plain.FlushDuration, "an append that doesn't write its rows reports no write time")
}

// A caller that stops waiting for the write is still told how long it waited,
// so that a slow write isn't taken for a slow append.
func TestAppendLogsDurablyReportsHowLongItWaitedAfterCancel(t *testing.T) {
	store, err := openStore(t.Context(), t.TempDir(), "client", telemetryTailBudget)
	require.NoError(t, err)
	defer func() { require.NoError(t, store.closeStreams()) }()

	writing, allowWrite := holdLogWrites(t, store)
	defer allowWrite()
	ctx, cancel := context.WithCancel(t.Context())
	type result struct {
		stats AppendStats
		err   error
	}
	appended := make(chan result, 1)
	go func() {
		stats, err := store.AppendLogsDurably(ctx, []Log{{Body: []byte("control")}})
		appended <- result{stats, err}
	}()
	<-writing
	const waited = 50 * time.Millisecond
	time.Sleep(waited)
	cancel()
	res := <-appended
	require.ErrorIs(t, res.err, context.Canceled)
	require.GreaterOrEqual(t, res.stats.FlushDuration, waited)
}

func logBodies(t *testing.T, store *DB) []string {
	t.Helper()
	rows, err := store.SelectLogsSince(t.Context(), SelectLogsSinceParams{Limit: 100})
	require.NoError(t, err)
	var bodies []string
	for _, row := range rows {
		bodies = append(bodies, string(row.Body))
	}
	return bodies
}
