package daggercmd

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/dagql/idtui"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/archive"
	"github.com/dagger/dagger/engine/client"
	"github.com/dagger/dagger/engine/clientdb"
	"github.com/dagger/dagger/engine/slog"
	enginetel "github.com/dagger/dagger/engine/telemetry"
	"github.com/dagger/dagger/internal/tracesource"
	"github.com/dagger/dagger/util/cleanups"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
)

// commandEngine is a command's engine connection. A reconnectable one may be
// closed while the command goes on and connected again later, as many times
// as the command likes: every session it opens connects under the command's
// span, so they all present that span and publish into one trace.
//
// `dagger agent` closes its session while idle (see agentParker), so that the
// engine can release everything the session held, and connects a new one
// when the user comes back.
//
// What the frontend reads on demand -- its folded spans, its spans' display
// text, a resumed session's history -- it reads through the command, from
// whichever session is connected (acquire): a read while the session is
// closed connects one first, through the same gate as the command's own work
// (setGate), and holds it open until the read is over.
type commandEngine struct {
	// ctx is the command's context, under its span.
	ctx context.Context
	// params are the command's resolved connection params. The LLM routing
	// configuration follows UpdateLLMConfig, so that a later session starts
	// with the configuration the last one had.
	params client.Params
	// reconnectable is set for a connection opened to be closed and
	// connected again; see engineSessionOpts.detachable.
	reconnectable bool
	// reads are the frontend's on-demand reads, kept across the sessions of
	// a reconnectable connection; nil otherwise.
	reads *commandReads

	// open opens a session; nil is openEngineSession. shut closes one; nil
	// is engineSession.close. Tests replace them.
	open func(context.Context, client.Params, engineSessionOpts) (*engineSession, error)
	shut func(*engineSession, func()) error

	mu sync.Mutex
	// sess is the open session; nil while disconnected.
	sess *engineSession
	// endSess ends the context sess was opened with, once it has closed.
	endSess context.CancelCauseFunc
	// fixed is the session the command runs in when it did not open it (an
	// open session, see takeOpenSession), which it must not close.
	fixed *client.Client
	// resumable is whether the trace can be resumed from what the last
	// session closed early left, as decided before closing it.
	resumable bool
	// ending is set once the command's connection is ending for good
	// (close): no session is connected or closed early from then on, and
	// once the last one has closed, no read is served.
	ending bool

	gateMu sync.Mutex
	// gate, when set, is entered by every read through acquire: it connects
	// a session closed while idle, and keeps the session open until the
	// returned func is called (agentParker.enter).
	gate func(context.Context) (func(), error)
	// gateFailed is when a read last failed to connect a session through the
	// gate, gateErr why, and gateFailures how many times in a row: for a
	// while after (gateCooldownLocked), reads fail the same way rather than
	// each start connecting again.
	gateFailed   time.Time
	gateErr      error
	gateFailures int
}

// gateRetry is how long reads fail fast after one failed to connect a
// session (see commandEngine.gateFailed), doubling with each failure in a
// row up to gateRetryMax.
var (
	gateRetry    = 5 * time.Second
	gateRetryMax = 5 * time.Minute
)

// gateCooldownLocked is how long after the last failure to connect a
// session reads fail fast. The caller holds gateMu.
func (e *commandEngine) gateCooldownLocked() time.Duration {
	if e.gateFailures == 0 {
		return 0
	}
	d := gateRetry
	for i := 1; i < e.gateFailures && d < gateRetryMax; i++ {
		d *= 2
	}
	return min(d, gateRetryMax)
}

// gateWait is how long until reads try connecting a session again.
func (e *commandEngine) gateWait() time.Duration {
	e.gateMu.Lock()
	defer e.gateMu.Unlock()
	return max(0, e.gateCooldownLocked()-time.Since(e.gateFailed))
}

// noteResumable records, for a session about to be closed early, whether its
// trace can be resumed from what it leaves (see resumeServable): once closed,
// there is no engine to ask.
func (e *commandEngine) noteResumable(resumable bool) {
	e.mu.Lock()
	e.resumable = resumable
	e.mu.Unlock()
}

// Resumable reports what noteResumable recorded.
func (e *commandEngine) Resumable() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.resumable
}

// Client is the connected session's client, nil while disconnected.
func (e *commandEngine) Client() *client.Client {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.fixed != nil {
		return e.fixed
	}
	if e.sess == nil {
		return nil
	}
	return e.sess.Client
}

// Reconnectable reports whether the command may Disconnect and Connect again:
// it asked to, and its engine continues a closed session's store in the next
// one (see commandReads.continues).
func (e *commandEngine) Reconnectable() bool {
	return e.reconnectable && e.fixed == nil && (e.reads == nil || !e.reads.armed || e.reads.continues)
}

// errSessionClosed ends the context of a session the command closed.
var errSessionClosed = errors.New("engine session closed")

// errPreviousSessionArchiving refuses a session the engine started with a
// fresh store because the command's closed session was still archiving (see
// Connect). It is retryable: the next input or read connects again, after
// the gate's backoff for reads.
var errPreviousSessionArchiving = errors.New("the engine is still archiving the previous session; try again shortly")

// Connect connects a session unless one is open, returning its client. ctx
// bounds the connection; the session itself belongs to the command.
func (e *commandEngine) Connect(ctx context.Context) (*client.Client, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.fixed != nil {
		return e.fixed, nil
	}
	if e.sess != nil {
		return e.sess.Client, nil
	}
	if e.ending {
		return nil, errEngineClosed
	}
	open := e.open
	if open == nil {
		open = openEngineSession
	}
	// Connect under the command's span, whoever asks. The context the session
	// is opened with lives as long as the session: its host services (git
	// credentials and SSH, tunnels, terminals, ...) keep it and run their
	// work under it, so it must not end with the connection attempt. The
	// asker bounds only the attempt.
	sessCtx, endSess := context.WithCancelCause(e.ctx)
	stop := context.AfterFunc(ctx, func() { endSess(context.Cause(ctx)) })
	opts := engineSessionOpts{detachable: e.reconnectable}
	if e.reads != nil {
		opts.noLogsPresence = e.reads.noLogsPresence()
	}
	sess, err := open(sessCtx, e.params, opts)
	if !stop() && err == nil {
		// The asker gave up just as the session came up, ending the
		// session's context with it: the session is of no use.
		Frontend.SetClient(nil)
		err = errors.Join(context.Cause(ctx), e.shutSession(sess, nil))
	}
	if err != nil {
		endSess(err)
		return nil, err
	}
	if e.reads != nil && e.reads.armed && e.reads.continues {
		if _, continued := sess.reads.ContinuedStore(); !continued {
			// The engine gave up waiting for the closed session to finish
			// archiving and started this one with a fresh store. Restoring
			// the agents into it would continue the trace's archive with
			// that store, and the engine would collect the earlier one,
			// with everything recorded before the session closed. Close it
			// before anything is restored into it: a later attempt waits
			// for the archiving again.
			Frontend.SetClient(nil)
			err := errors.Join(errPreviousSessionArchiving, e.shutSession(sess, nil))
			endSess(err)
			return nil, err
		}
	}
	e.sess = sess
	e.endSess = endSess
	if e.reads != nil {
		e.reads.attach(sessCtx, sess)
	}
	return sess.Client, nil
}

// closeSession closes the open session, then ends its context.
func (e *commandEngine) closeSession(endCommand func()) error {
	sess, endSess := e.sess, e.endSess
	e.sess, e.endSess = nil, nil
	defer endSess(errSessionClosed)
	return e.shutSession(sess, endCommand)
}

// shutSession closes a session of the command; see engineSession.close.
func (e *commandEngine) shutSession(sess *engineSession, endCommand func()) error {
	if e.shut != nil {
		return e.shut(sess, endCommand)
	}
	return sess.close(e.ctx, endCommand)
}

// Disconnect closes the open session, if any, while the command goes on.
func (e *commandEngine) Disconnect() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.Reconnectable() {
		return errors.New("this command's engine session cannot be closed while it runs")
	}
	if e.sess == nil || e.ending {
		// Nothing to close, or close is closing it.
		return nil
	}
	// Nothing may reach the closed session through the frontend.
	Frontend.SetClient(nil)
	if e.reads != nil {
		e.reads.detach(e.sess)
	}
	return e.closeSession(nil)
}

// close ends the command's connection for good, ending the command with
// endCommand once the open session has its telemetry. Disconnected, the
// command ends without one: no engine stores the end of its span, which
// reaches Cloud directly when Cloud is configured (see localTelemetry); the
// engine's archive of the trace holds what the last session stored.
//
// The session's closing reads -- the folded spans and the logs the final
// render shows -- go through acquire, which finds the session still open,
// and connects none once it is closed.
func (e *commandEngine) close(endCommand func()) error {
	e.setGate(nil)
	e.mu.Lock()
	e.ending = true
	sess, endSess := e.sess, e.endSess
	e.mu.Unlock()
	if sess == nil {
		endCommand()
		return nil
	}
	defer endSess(errSessionClosed)
	err := e.shutSession(sess, endCommand)
	e.mu.Lock()
	e.sess, e.endSess = nil, nil
	e.mu.Unlock()
	return err
}

// setGate sets the gate reads go through (see commandEngine.gate); nil reads
// from whatever session is open.
func (e *commandEngine) setGate(gate func(context.Context) (func(), error)) {
	e.gateMu.Lock()
	e.gate = gate
	e.gateMu.Unlock()
}

// errEngineClosed reports a read after the command's connection ended for
// good: as for a session that went away, nothing can answer it anymore.
var errEngineClosed = fmt.Errorf("the command's engine connection is closed: %w", client.ErrLiveSessionGone)

type engineHeldKey struct{}

// withEngineHeld marks ctx as that of work that holds the command's session
// already, and its connection lock with it: a rejoin. Its reads must not
// enter the gate again, which would wait for the lock it holds.
func withEngineHeld(ctx context.Context) context.Context {
	return context.WithValue(ctx, engineHeldKey{}, true)
}

// acquire returns the session to read from, connecting one through the gate
// when the command closed it while idle, and the func to call once the read
// is over, which lets it close again.
//
// The gate connects a session under the command's context, not the read's:
// a read gives up on its own deadline, but the session it connects is the
// command's, and a connection cut short would be torn down half restored.
func (e *commandEngine) acquire(ctx context.Context) (*engineSession, func(), error) {
	e.mu.Lock()
	fixed, ending := e.fixed, e.ending
	e.mu.Unlock()
	if fixed != nil {
		return &engineSession{Client: fixed, reads: fixed}, func() {}, nil
	}
	release := func() {}
	if held, _ := ctx.Value(engineHeldKey{}).(bool); !ending && !held {
		leave, err := e.enterGate(ctx)
		if err != nil {
			return nil, nil, err
		}
		release = leave
	}
	e.mu.Lock()
	sess, ending := e.sess, e.ending
	e.mu.Unlock()
	if sess == nil {
		release()
		if ending {
			return nil, nil, errEngineClosed
		}
		return nil, nil, errors.New("not connected to the engine")
	}
	return sess, release, nil
}

// enterGate enters the gate, if any, for a read; see acquire. The read stops
// waiting when ctx ends; the entry it gave up on is left once it is made.
func (e *commandEngine) enterGate(ctx context.Context) (func(), error) {
	e.mu.Lock()
	connected := e.sess != nil
	e.mu.Unlock()
	e.gateMu.Lock()
	gate := e.gate
	if gate == nil {
		e.gateMu.Unlock()
		return func() {}, nil
	}
	if !connected && e.gateFailures > 0 && time.Since(e.gateFailed) < e.gateCooldownLocked() {
		err := e.gateErr
		e.gateMu.Unlock()
		return nil, err
	}
	e.gateMu.Unlock()
	type entry struct {
		leave func()
		err   error
	}
	entered := make(chan entry, 1)
	go func() {
		leave, err := gate(e.ctx)
		e.gateMu.Lock()
		if err != nil {
			e.gateFailures++
			e.gateFailed, e.gateErr = time.Now(), err
		} else {
			e.gateFailures = 0
			e.gateFailed, e.gateErr = time.Time{}, nil
		}
		e.gateMu.Unlock()
		entered <- entry{leave, err}
	}()
	select {
	case got := <-entered:
		return got.leave, got.err
	case <-ctx.Done():
		go func() {
			if got := <-entered; got.err == nil {
				got.leave()
			}
		}()
		return nil, context.Cause(ctx)
	}
}

// readErr is the error of a read from a session acquire returned. Under a
// gate, a session closed while idle is connected again by the next read, so
// a read that lost its session is retried then, rather than end the reads
// for good. Without one, or once the command's connection is ending, a lost
// session is the end of them.
func (e *commandEngine) readErr(err error) error {
	if err == nil || !errors.Is(err, client.ErrLiveSessionGone) {
		return err
	}
	e.mu.Lock()
	ending := e.ending
	e.mu.Unlock()
	e.gateMu.Lock()
	gated := e.gate != nil
	e.gateMu.Unlock()
	if ending || !gated {
		return err
	}
	// Without the sentinel: a later session may answer.
	return fmt.Errorf("the engine session closed during the read: %s", err.Error())
}

// archiveConn is an engine transport for archive reads (archive.NewClient)
// that reaches the command's session through acquire, holding it open until
// the response's body is closed.
func (e *commandEngine) archiveConn() archive.HTTPDoer {
	return client.DirectConn(func(req *http.Request) (*http.Response, error) {
		sess, release, err := e.acquire(req.Context())
		if err != nil {
			return nil, err
		}
		resp, err := sess.do(req)
		if err != nil {
			release()
			return nil, e.readErr(err)
		}
		resp.Body = &releasingBody{ReadCloser: resp.Body, release: sync.OnceFunc(release)}
		return resp, nil
	})
}

// do sends an HTTP request to the engine through the session.
func (es *engineSession) do(req *http.Request) (*http.Response, error) {
	if es.httpDo != nil {
		return es.httpDo(req)
	}
	return client.EngineConn(es.Client).Do(req)
}

// releasingBody releases the session a response came from once it is
// closed.
type releasingBody struct {
	io.ReadCloser
	release func()
}

func (b *releasingBody) Close() error {
	defer b.release()
	return b.ReadCloser.Close()
}

// commandReads are a reconnectable command's on-demand reads: the spans the
// frontend folds, read back as it shows them, and its spans' display text.
// They are armed once, with the command's first session -- the frontend
// switches to them for good -- and read from each session the command
// connects after. A session that continues the trace's archive serves the
// spans and display text the earlier ones stored, under the same row IDs,
// so the cursors and claims of the display text read so far hold; see
// liveLogs.attach.
//
// Closing the session while the command goes on (detach) loses neither:
// folded spans stay folded, and the reads asked meanwhile connect a session
// that serves them. Only the command's end makes them unreadable.
type commandReads struct {
	eng     *commandEngine
	fe      idtui.Frontend
	traceID dagui.TraceID

	// armed is set once the first session armed the reads; fold and live
	// are what it armed, each nil when the frontend or the engine does not
	// read that on demand. The command's connection lock guards them.
	armed bool
	fold  idtui.FoldFrontend
	live  *liveLogs
	// continues is whether the engine continues a closed session's store in
	// the next session of the command, as the first session reported
	// (enginetel.LiveFeatureStoreContinuation). An engine that does not
	// would start the next one with an empty store, where the reads'
	// cursors mean nothing and the folded spans aren't: the command then
	// never closes its session early.
	continues bool
	// waking is set while a request made with no session connected is
	// connecting one (wake).
	waking atomic.Bool
	// demandWait bounds how long a session connected for requests is held
	// open for them to be read.
	demandWait time.Duration
}

// liveLogsDetachTimeout bounds how long a session closing while the command
// goes on waits for the display text read under way.
const liveLogsDetachTimeout = 5 * time.Second

// wakeAttempts bounds the attempts to connect a session for display text
// requested while none is connected (commandReads.wake).
const wakeAttempts = 3

// liveLogsDemandWait bounds how long a session connected for display text
// is held open for it to be read; the idle rules apply after.
const liveLogsDemandWait = 30 * time.Second

func newCommandReads(eng *commandEngine, fe idtui.Frontend, traceID dagui.TraceID) *commandReads {
	return &commandReads{eng: eng, fe: fe, traceID: traceID, demandWait: liveLogsDemandWait}
}

// noLogsPresence reports whether a session must push its display text: the
// first one did, so the frontend does not read it on demand.
func (r *commandReads) noLogsPresence() bool {
	return r.armed && r.live == nil
}

// attach arms the reads with the command's first session, then points them
// at each session it connects. ctx is the session's.
func (r *commandReads) attach(ctx context.Context, es *engineSession) {
	if !r.armed {
		r.armed = true
		r.continues = es.reads.SupportsTelemetryFeature(enginetel.LiveFeatureStoreContinuation)
		r.fold = startLiveFold(r.fe, gatedSpanQuerier{eng: r.eng, first: es.reads}, r.traceID)
		r.live = armLiveLogs(r.eng.ctx, r.fe, es.reads.LogsPresence(), r.traceID, gatedLogSearcher{eng: r.eng})
		if r.live != nil {
			r.live.demand = r.wake
		}
	} else if _, continued := es.reads.ContinuedStore(); !continued {
		r.storeLost()
	}
	// The session's close at the command's end settles them.
	es.fold = r.fold
	if r.live != nil {
		es.live = r.live
		r.live.attach(ctx, tracesource.Live{Client: es.reads})
	}
}

// storeLost handles a session that did not continue the earlier sessions'
// store, although the engine continues stores: it fell back to a fresh one
// (the earlier session was still archiving past the engine's wait, say).
// Connect refuses such a session before it gets here; this is the backstop.
// Nothing the earlier sessions recorded can be read from it, so the fold
// says what it can't show and folds nothing more, and the display text
// is read on from the new store's start: the spans requested so far keep
// what was read of them.
func (r *commandReads) storeLost() {
	slog.Warn("the engine started this session with a new telemetry store: what earlier sessions recorded and was not loaded yet can't be read back")
	if r.fold != nil {
		r.fold.SpanStoreGone("the engine started a new telemetry store")
	}
	if r.live != nil {
		r.live.storeRestarted()
	}
}

// detach takes the reads off a session the command is closing while it goes
// on: its close neither settles the fold nor finishes the display text,
// which carry on with the next session.
func (r *commandReads) detach(es *engineSession) {
	es.fold, es.live = nil, nil
	if r.live == nil {
		return
	}
	ctx, cancel := context.WithTimeout(r.eng.ctx, liveLogsDetachTimeout)
	defer cancel()
	r.live.detach(ctx)
}

// wake connects a session for the display text requested while none is,
// and holds it open until that is read. It never blocks.
func (r *commandReads) wake() {
	if !r.waking.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer r.waking.Store(false)
		var release func()
		for attempt := 1; ; attempt++ {
			var err error
			_, release, err = r.eng.acquire(r.eng.ctx)
			if err == nil {
				break
			}
			if errors.Is(err, client.ErrLiveSessionGone) || r.eng.ctx.Err() != nil {
				return
			}
			slog.Warn("could not reconnect to the engine to read logs", "error", err, "attempt", attempt)
			if attempt >= wakeAttempts {
				// The requests stay pending: the next session reads them.
				return
			}
			select {
			case <-r.eng.ctx.Done():
				return
			case <-time.After(max(r.eng.gateWait(), 100*time.Millisecond)):
			}
			if !r.live.isSuspended() {
				// Something else connected a session, which reads them.
				return
			}
		}
		defer release()
		ctx, cancel := context.WithTimeout(r.eng.ctx, r.demandWait)
		defer cancel()
		r.live.caughtUp(ctx)
	}()
}

// gatedSpanQuerier reads folded spans back from the command's session
// through acquire. first is the first session, which tells the features.
type gatedSpanQuerier struct {
	eng   *commandEngine
	first liveSpanQuerier
}

func (q gatedSpanQuerier) SupportsTelemetryFeature(feature string) bool {
	return q.first.SupportsTelemetryFeature(feature)
}

func (q gatedSpanQuerier) QuerySpans(ctx context.Context, query clientdb.SpanQuery, consume func(*coltracepb.ExportTraceServiceRequest) error) (int64, error) {
	sess, release, err := q.eng.acquire(ctx)
	if err != nil {
		return 0, err
	}
	defer release()
	n, err := sess.reads.QuerySpans(ctx, query, consume)
	return n, q.eng.readErr(err)
}

// gatedLogSearcher searches the command's session's display text through
// acquire.
type gatedLogSearcher struct {
	eng *commandEngine
}

func (s gatedLogSearcher) SearchLogs(ctx context.Context, search archive.LogSearch) (archive.LogSearchResult, error) {
	sess, release, err := s.eng.acquire(ctx)
	if err != nil {
		return archive.LogSearchResult{}, err
	}
	defer release()
	result, err := sess.reads.SearchLogs(ctx, search)
	return result, s.eng.readErr(err)
}

// UpdateLLMConfig replaces the open session's LLM routing configuration, and
// the configuration later sessions start with.
func (e *commandEngine) UpdateLLMConfig(ctx context.Context, cfg *engine.LLMConfig) error {
	sess := e.Client()
	if sess == nil {
		return errors.New("not connected to the engine")
	}
	if err := sess.UpdateLLMConfig(ctx, cfg); err != nil {
		return err
	}
	e.mu.Lock()
	e.params.LLMConfig = cfg
	e.mu.Unlock()
	return nil
}

// LLMModelConfig reads the open session's effective model configuration.
func (e *commandEngine) LLMModelConfig(ctx context.Context) (*engine.LLMConfig, error) {
	sess := e.Client()
	if sess == nil {
		return nil, errors.New("not connected to the engine")
	}
	return sess.LLMModelConfig(ctx)
}

// withEngineAccess makes ctx reach the command's current session for LLM
// configuration, whichever session that is when it is asked.
func (e *commandEngine) withEngineAccess(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, llmConfigUpdaterKey{}, llmConfigUpdater(e.UpdateLLMConfig))
	return context.WithValue(ctx, llmModelConfigKey{}, llmModelConfigReader(e.LLMModelConfig))
}

// canReconnectEngine reports whether this process can connect more than one
// session for a command. A nested client joins the session of the exec or
// CLI that started it, and a client ID pinned by the environment would name
// every session's main client the same; neither can start a session of its
// own later.
func canReconnectEngine() bool {
	return !client.NestedSession() && os.Getenv("DAGGER_SESSION_CLIENT_ID") == ""
}

// withReconnectableEngine is withEngine for a command that may close its
// engine session while it runs and connect another later (see
// commandEngine). Unless reconnectable is set and this process can
// reconnect, the connection is an ordinary one that is never closed early.
func withReconnectableEngine(
	ctx context.Context,
	params client.Params,
	reconnectable bool,
	fn func(context.Context, *commandEngine) error,
) error {
	params, err := engineClientParams(params)
	if err != nil {
		return err
	}
	if open := takeOpenSession(ctx); open != nil {
		return open.run(ctx, "", params, func(ctx context.Context, sess *client.Client) error {
			eng := &commandEngine{ctx: ctx, params: params, fixed: sess}
			return fn(eng.withEngineAccess(ctx), eng)
		})
	}
	reconnectable = reconnectable && canReconnectEngine()
	if reconnectable {
		// The token proves to the engine that a later session is this same
		// command, so that it continues the trace's archive (rather than a
		// nested session that inherited the trace taking it over).
		params.ArchiveContinuationToken = rand.Text()
	}
	var collectorSpans *enginetel.SpanQueueCounts
	// After the frontend has given the terminal back.
	defer func() { reportCollectorSpanDrops(os.Stderr, collectorSpans) }()
	return Frontend.Run(ctx, opts, func(ctx context.Context) (_ cleanups.CleanupF, rerr error) {
		var cleanup cleanups.Cleanups

		// As withEngineAction: telemetry first, ended after the command.
		ctx, endCommand, cleanupTelemetry, spans := initEngineTelemetry(ctx)
		collectorSpans = spans
		otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
			if opts.Debug {
				slog.Error("failed to emit telemetry", "error", err)
			}
			Frontend.SetTelemetryError(err)
		}))
		cleanup.Add("close telemetry", func() error {
			return cleanupTelemetry(rerr)
		})

		eng := &commandEngine{ctx: ctx, params: params, reconnectable: reconnectable}
		if reconnectable {
			traceID := dagui.TraceID{TraceID: trace.SpanContextFromContext(ctx).TraceID()}
			eng.reads = newCommandReads(eng, Frontend, traceID)
		}
		if _, err := eng.Connect(ctx); err != nil {
			return cleanup.Run, err
		}
		cleanup.Add("close dagger session", func() error {
			return eng.close(func() { endCommand(rerr) })
		})
		return cleanup.Run, fn(eng.withEngineAccess(ctx), eng)
	})
}
