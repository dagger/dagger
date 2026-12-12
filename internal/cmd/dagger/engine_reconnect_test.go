package daggercmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"dagger.io/dagger"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/dagql/idtui"
	"github.com/dagger/dagger/engine/archive"
	"github.com/dagger/dagger/engine/client"
	"github.com/dagger/dagger/engine/clientdb"
	enginetel "github.com/dagger/dagger/engine/telemetry"
)

// The session's host services keep the context it was opened with, so it
// must outlive the connection attempt, and the asker's own context.
func TestCommandEngineConnectKeepsSessionContext(t *testing.T) {
	var sessCtx context.Context
	eng := &commandEngine{
		ctx: t.Context(),
		open: func(ctx context.Context, _ client.Params, _ engineSessionOpts) (*engineSession, error) {
			sessCtx = ctx
			return &engineSession{}, nil
		},
	}
	askCtx, cancel := context.WithCancel(t.Context())
	_, err := eng.Connect(askCtx)
	require.NoError(t, err)
	require.NoError(t, sessCtx.Err())
	cancel()
	require.NoError(t, sessCtx.Err())
}

// The asker bounds the connection attempt.
func TestCommandEngineConnectCanceledByAsker(t *testing.T) {
	cause := errors.New("asker gave up")
	askCtx, cancel := context.WithCancelCause(t.Context())
	eng := &commandEngine{
		ctx: t.Context(),
		open: func(ctx context.Context, _ client.Params, _ engineSessionOpts) (*engineSession, error) {
			cancel(cause)
			<-ctx.Done()
			return nil, context.Cause(ctx)
		},
	}
	_, err := eng.Connect(askCtx)
	require.ErrorIs(t, err, cause)
	require.Nil(t, eng.sess)
}

// fakeSessionReads is a session's store: its span query answers one span
// named after the session.
type fakeSessionReads struct {
	name string
	// gone makes its reads fail as a session that went away does.
	gone atomic.Bool
	// noContinuation is an engine that starts a fresh store for each
	// session.
	noContinuation bool
	// fresh is a session that did not continue the earlier sessions'
	// store; the first session never does.
	fresh bool
}

func (f *fakeSessionReads) SupportsTelemetryFeature(feature string) bool {
	return feature != enginetel.LiveFeatureStoreContinuation || !f.noContinuation
}

func (f *fakeSessionReads) ContinuedStore() (enginetel.LiveStoreBase, bool) {
	return enginetel.LiveStoreBase{}, !f.fresh
}

func (f *fakeSessionReads) QuerySpans(_ context.Context, _ clientdb.SpanQuery, consume func(*coltracepb.ExportTraceServiceRequest) error) (int64, error) {
	if f.gone.Load() {
		return 0, fmt.Errorf("query spans: %w", client.ErrLiveSessionGone)
	}
	return 1, consume(&coltracepb.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{
		ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{{
			TraceId: []byte{15: 1},
			SpanId:  []byte{7: 1},
			Name:    f.name,
		}}}},
	}}})
}

func (f *fakeSessionReads) QueryLogs(_ context.Context, _ archive.LogQuery, cursor int64, _ func(int64, *collogspb.ExportLogsServiceRequest) error) (int64, error) {
	return cursor, nil
}

func (f *fakeSessionReads) SearchLogs(context.Context, archive.LogSearch) (archive.LogSearchResult, error) {
	return archive.LogSearchResult{}, nil
}

func (f *fakeSessionReads) LogsPresence() bool { return false }

// captureFold is a frontend that folds, keeping the span query it is given.
type captureFold struct {
	*idtui.FrontendMock
	query idtui.SpanQueryFunc
	gone  atomic.Bool
}

func (f *captureFold) SetSpanQuery(_ dagui.TraceID, query idtui.SpanQueryFunc) { f.query = query }
func (f *captureFold) SettleFold(context.Context)                              {}
func (f *captureFold) SpanStoreGone(string)                                    { f.gone.Store(true) }

// reconnectHarness is a reconnectable commandEngine over fake sessions, with
// a gate that, like agentParker.enter, connects a session closed while idle
// and counts the reads it holds it open for.
type reconnectHarness struct {
	eng  *commandEngine
	fold *captureFold

	mu       sync.Mutex
	sessions []*fakeSessionReads
	opts     []engineSessionOpts

	enters, leaves atomic.Int32
}

func newReconnectHarness(t *testing.T) *reconnectHarness {
	prev := Frontend
	t.Cleanup(func() { Frontend = prev })
	Frontend = &idtui.FrontendMock{SetClientFunc: func(*dagger.Client) {}}
	h := &reconnectHarness{fold: &captureFold{FrontendMock: &idtui.FrontendMock{}}}
	h.eng = &commandEngine{ctx: t.Context(), reconnectable: true}
	h.eng.open = func(_ context.Context, _ client.Params, opts engineSessionOpts) (*engineSession, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		reads := &fakeSessionReads{name: fmt.Sprintf("session %d", len(h.sessions)+1)}
		h.sessions = append(h.sessions, reads)
		h.opts = append(h.opts, opts)
		return &engineSession{
			reads: reads,
			httpDo: func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(reads.name))}, nil
			},
		}, nil
	}
	h.eng.shut = func(_ *engineSession, endCommand func()) error {
		if endCommand != nil {
			endCommand()
		}
		return nil
	}
	h.eng.reads = newCommandReads(h.eng, h.fold, dagui.TraceID{TraceID: trace.TraceID{15: 1}})
	h.eng.setGate(func(ctx context.Context) (func(), error) {
		h.enters.Add(1)
		if !h.connected() {
			if _, err := h.eng.Connect(ctx); err != nil {
				return nil, err
			}
		}
		return func() { h.leaves.Add(1) }, nil
	})
	return h
}

func (h *reconnectHarness) connected() bool {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	return h.eng.sess != nil
}

func (h *reconnectHarness) sessionCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.sessions)
}

func spanNames(spans []sdktrace.ReadOnlySpan) []string {
	names := make([]string, len(spans))
	for i, s := range spans {
		names[i] = s.Name()
	}
	return names
}

// TestCommandReadsFoldAcrossSessions: the fold is armed once, with the first
// session, and reads folded spans back from whichever session is connected:
// one closed while idle is connected again through the gate, which holds it
// for the read. A session closed while the command goes on never makes the
// fold give up; only the command's end does.
func TestCommandReadsFoldAcrossSessions(t *testing.T) {
	h := newReconnectHarness(t)
	_, err := h.eng.Connect(t.Context())
	require.NoError(t, err)
	query := h.fold.query
	require.NotNil(t, query, "the first session arms the fold")
	ids := []dagui.SpanID{{SpanID: trace.SpanID{7: 1}}}

	spans, err := query(t.Context(), ids)
	require.NoError(t, err)
	require.Equal(t, []string{"session 1"}, spanNames(spans))

	require.NoError(t, h.eng.Disconnect())
	require.False(t, h.connected())
	spans, err = query(t.Context(), ids)
	require.NoError(t, err)
	require.Equal(t, []string{"session 2"}, spanNames(spans), "a read while parked rejoins")
	require.Equal(t, 2, h.sessionCount())
	require.Equal(t, h.enters.Load(), h.leaves.Load(), "every read lets the session close again")

	// The session going away under a read is not the end of the fold.
	h.mu.Lock()
	h.sessions[1].gone.Store(true)
	h.mu.Unlock()
	_, err = query(t.Context(), ids)
	require.Error(t, err)
	require.NotErrorIs(t, err, idtui.ErrSpanStoreGone)

	require.NoError(t, h.eng.close(func() {}))
	_, err = query(t.Context(), ids)
	require.ErrorIs(t, err, idtui.ErrSpanStoreGone, "the command's end is")
	require.Equal(t, 2, h.sessionCount(), "nothing connects after the end")
}

// TestCommandReadsLogsPresenceFollowsFirstSession: a session after the
// first pushes its display text whole when the first did, the frontend not
// reading it on demand.
func TestCommandReadsLogsPresenceFollowsFirstSession(t *testing.T) {
	h := newReconnectHarness(t)
	_, err := h.eng.Connect(t.Context())
	require.NoError(t, err)
	require.NoError(t, h.eng.Disconnect())
	_, err = h.eng.Connect(t.Context())
	require.NoError(t, err)
	require.False(t, h.opts[0].noLogsPresence)
	require.True(t, h.opts[0].detachable)
	require.True(t, h.opts[1].noLogsPresence, "the first session did not read display text on demand")
}

// TestCommandEngineNeedsStoreContinuation: an engine that would start the
// next session with a fresh store, where nothing read so far can be read
// back, keeps the session open.
func TestCommandEngineNeedsStoreContinuation(t *testing.T) {
	h := newReconnectHarness(t)
	open := h.eng.open
	h.eng.open = func(ctx context.Context, params client.Params, opts engineSessionOpts) (*engineSession, error) {
		es, err := open(ctx, params, opts)
		if err == nil {
			es.reads.(*fakeSessionReads).noContinuation = true
		}
		return es, err
	}
	require.True(t, h.eng.Reconnectable())
	_, err := h.eng.Connect(t.Context())
	require.NoError(t, err)
	require.False(t, h.eng.Reconnectable())
	require.Error(t, h.eng.Disconnect())
	require.True(t, h.connected())
}

// TestCommandReadsStoreLost: a rejoin the engine gave a fresh store, rather
// than the earlier sessions' (they were still archiving past the engine's
// wait), is refused before anything is restored into it, with a retryable
// error: the reads keep what they read, and a later rejoin that continues the
// store serves them. A rejoin that continued the store keeps both.
func TestCommandReadsStoreLost(t *testing.T) {
	h := newReconnectHarness(t)
	var fresh atomic.Bool
	open := h.eng.open
	h.eng.open = func(ctx context.Context, params client.Params, opts engineSessionOpts) (*engineSession, error) {
		es, err := open(ctx, params, opts)
		if err == nil {
			es.reads.(*fakeSessionReads).fresh = fresh.Load()
		}
		return es, err
	}
	_, err := h.eng.Connect(t.Context())
	require.NoError(t, err)
	live := newLiveLogs(nil, "trace", &bodyCollector{}, false)
	h.eng.reads.live = live
	live.mu.Lock()
	live.cursor = "40"
	live.retired["r"] = retiredLogSpan{cursor: "30"}
	live.mu.Unlock()

	require.NoError(t, h.eng.Disconnect())
	_, err = h.eng.Connect(t.Context())
	require.NoError(t, err)
	require.False(t, h.fold.gone.Load(), "a continued store keeps what was folded")
	require.Equal(t, "40", live.cursor)

	require.NoError(t, h.eng.Disconnect())
	fresh.Store(true)
	_, err = h.eng.Connect(t.Context())
	require.ErrorIs(t, err, errPreviousSessionArchiving)
	require.False(t, h.connected(), "a session with a fresh store is closed, not kept")
	require.False(t, h.fold.gone.Load(), "the fold keeps what was folded")
	live.mu.Lock()
	require.Equal(t, "40", live.cursor)
	require.Equal(t, "30", live.retired["r"].cursor)
	live.mu.Unlock()

	fresh.Store(false)
	_, err = h.eng.Connect(t.Context())
	require.NoError(t, err, "a later attempt that continues the store connects")
	require.True(t, h.connected())
	require.False(t, h.fold.gone.Load())
	live.mu.Lock()
	require.Equal(t, "40", live.cursor)
	require.Equal(t, "30", live.retired["r"].cursor)
	live.mu.Unlock()

	// The backstop, should a fresh-store session reach the reads anyway:
	// the fold is told so, and the display text is read on from the new
	// store's start.
	h.eng.reads.attach(t.Context(), &engineSession{reads: &fakeSessionReads{name: "fresh", fresh: true}})
	require.True(t, h.fold.gone.Load(), "a fresh store can't read back what was folded")
	live.mu.Lock()
	defer live.mu.Unlock()
	require.Empty(t, live.cursor)
	require.Empty(t, live.retired["r"].cursor)
}

// TestCommandEngineArchiveConn: an archive read through the command
// rejoins a parked session and holds it open until the response's body is
// closed.
func TestCommandEngineArchiveConn(t *testing.T) {
	h := newReconnectHarness(t)
	_, err := h.eng.Connect(t.Context())
	require.NoError(t, err)
	require.NoError(t, h.eng.Disconnect())

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://dagger/v1/telemetry/archives", nil)
	require.NoError(t, err)
	resp, err := h.eng.archiveConn().Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, "session 2", string(body))
	require.Equal(t, int32(1), h.enters.Load())
	require.Zero(t, h.leaves.Load(), "held while the body is read")
	require.NoError(t, resp.Body.Close())
	require.NoError(t, resp.Body.Close())
	require.Equal(t, int32(1), h.leaves.Load(), "released once")
}

// TestCommandReadsLogRequestRejoins: display text requested while parked
// connects a session through the gate, which holds it until the request is
// read, then lets it close again.
func TestCommandReadsLogRequestRejoins(t *testing.T) {
	h := newReconnectHarness(t)
	_, err := h.eng.Connect(t.Context())
	require.NoError(t, err)
	// As armLiveLogs would have, for a frontend reading on demand.
	live := newLiveLogs(nil, "trace", &bodyCollector{}, true)
	live.demand = h.eng.reads.wake
	h.eng.reads.live = live
	h.eng.reads.attach(t.Context(), h.eng.sess)
	require.NoError(t, h.eng.Disconnect())
	require.True(t, live.isSuspended())

	live.subscribe(idtui.LogRequest{Span: liveTestSpan(1)})
	require.Eventually(t, func() bool { return h.leaves.Load() == 1 }, 5*time.Second, time.Millisecond)
	require.Equal(t, int32(1), h.enters.Load())
	require.Equal(t, 2, h.sessionCount())
	require.False(t, live.isSuspended())
	live.mu.Lock()
	require.Empty(t, live.pending)
	require.Contains(t, live.spans, liveTestSpan(1).String())
	live.mu.Unlock()
	require.NoError(t, h.eng.close(func() {}))
}

// TestCommandEngineNoSessionAfterClose: a read that entered the gate before
// the command ended connects no session after it.
func TestCommandEngineNoSessionAfterClose(t *testing.T) {
	h := newReconnectHarness(t)
	_, err := h.eng.Connect(t.Context())
	require.NoError(t, err)
	require.NoError(t, h.eng.Disconnect())
	entered, proceed := make(chan struct{}), make(chan struct{})
	h.eng.setGate(func(ctx context.Context) (func(), error) {
		close(entered)
		<-proceed
		if _, err := h.eng.Connect(ctx); err != nil {
			return nil, err
		}
		return func() {}, nil
	})
	result := make(chan error, 1)
	go func() {
		_, err := h.fold.query(t.Context(), []dagui.SpanID{{SpanID: trace.SpanID{7: 1}}})
		result <- err
	}()
	<-entered
	require.NoError(t, h.eng.close(func() {}))
	close(proceed)
	require.ErrorIs(t, <-result, idtui.ErrSpanStoreGone)
	require.Equal(t, 1, h.sessionCount())
	require.False(t, h.connected())
}

// TestCommandEngineGateRetry: once a read failed to connect a session, reads
// fail the same way for a while rather than each try again.
func TestCommandEngineGateRetry(t *testing.T) {
	h := newReconnectHarness(t)
	_, err := h.eng.Connect(t.Context())
	require.NoError(t, err)
	require.NoError(t, h.eng.Disconnect())
	failure := errors.New("engine unreachable")
	var tries atomic.Int32
	h.eng.setGate(func(context.Context) (func(), error) {
		tries.Add(1)
		return nil, failure
	})
	for range 3 {
		_, _, err := h.eng.acquire(t.Context())
		require.ErrorIs(t, err, failure)
	}
	require.Equal(t, int32(1), tries.Load())

	// Each failure in a row doubles the wait, up to a bound.
	h.eng.gateMu.Lock()
	h.eng.gateFailures = 3
	require.Equal(t, 4*gateRetry, h.eng.gateCooldownLocked())
	h.eng.gateFailures = 100
	require.Equal(t, gateRetryMax, h.eng.gateCooldownLocked())
	h.eng.gateMu.Unlock()
}

// TestCommandEngineReadGivesUpOnRejoin: a read whose context ends stops
// waiting for the rejoin it started; the rejoin goes on, and the read's
// hold on the session is let go once it is made.
func TestCommandEngineReadGivesUpOnRejoin(t *testing.T) {
	h := newReconnectHarness(t)
	_, err := h.eng.Connect(t.Context())
	require.NoError(t, err)
	require.NoError(t, h.eng.Disconnect())
	proceed := make(chan struct{})
	var left atomic.Int32
	h.eng.setGate(func(ctx context.Context) (func(), error) {
		<-proceed
		if _, err := h.eng.Connect(ctx); err != nil {
			return nil, err
		}
		return func() { left.Add(1) }, nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	_, _, err = h.eng.acquire(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	close(proceed)
	require.Eventually(t, func() bool { return left.Load() == 1 }, 5*time.Second, time.Millisecond)
	require.True(t, h.connected(), "the rejoin went on")
}

// TestCommandEngineHeldReadsSkipGate: a rejoin holds the gate's lock, so
// its own reads use the session it is connecting rather than enter again.
func TestCommandEngineHeldReadsSkipGate(t *testing.T) {
	h := newReconnectHarness(t)
	_, err := h.eng.Connect(t.Context())
	require.NoError(t, err)
	h.eng.setGate(func(context.Context) (func(), error) {
		t.Fatal("a held read entered the gate")
		return nil, nil
	})
	sess, release, err := h.eng.acquire(withEngineHeld(t.Context()))
	require.NoError(t, err)
	release()
	require.Equal(t, "session 1", sess.reads.(*fakeSessionReads).name)
}
