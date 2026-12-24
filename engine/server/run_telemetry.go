package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	telemetry "github.com/dagger/otel-go"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/clientdb"
	"github.com/dagger/dagger/engine/slog"
	enginetel "github.com/dagger/dagger/engine/telemetry"
	"github.com/dagger/dagger/engine/telemetryattrs"
)

// Copies of a run's telemetry (dagql.RunTelemetry).
//
// A call that waits on the run of another session shows the call running, and
// beneath it a copy of the spans and logs that the run emits. While it waits, a
// goroutine reads the store of the run's client for what is beneath the run's
// call span (clientdb.SubtreeTail), rewrites it for the waiter (engine/telemetry
// CopySpans and CopyLogs), and posts it through the waiter's session as the
// waiter's own client would. The session routes it, delivers the frames of the
// calls in it, and publishes it to Cloud as it does anything its client
// emitted. A session with no waiter of another session does nothing of this.
//
// A check function's output hangs beneath the check's own span, not beneath the
// call that runs the function (dagql.RunSpans). When the call's span and the
// waiter's both have such a span, the copy follows the run's as well, and puts
// what hangs directly beneath it directly beneath the waiter's.

// A copy holds at most this many spans and this many bytes of log rows, as its
// waiter's share of what the run emits. Past either, it stops, says so with a
// span, and ends what it holds open. A test lowers them.
//
// What a copy costs grows in proportion to what it holds, and to the number of
// waiters of the run. Measured with spans of about 2.3 KiB of attributes, a
// call frame among them, and lines of about 120 bytes, one waiter's copy of a
// run at these limits took 1 to 2 CPU seconds and 70 to 100 MiB of heap while
// it ran, and posted 40 to 60 MiB of telemetry to the waiter's session. A run
// whose copied calls name frames that never reach its store costs no more: the
// copy asks for such a frame once, and again only when the rows that could
// carry it change (postFrames).
var (
	runCopyMaxSpans    = 20_000
	runCopyMaxLogBytes = int64(16 << 20)
)

const (
	// runCopySpanBatch is how many span snapshots a copy reads at a time.
	runCopySpanBatch = 512
	// runCopyStopBound bounds how long a waiter waits for its copy to end.
	runCopyStopBound = 2 * sessionTelemetryFlushTimeout
)

var errRunCopyCut = errors.New("the copy of the run's telemetry was cut")

// runTelemetry is the cache's hook for copies of a run's telemetry.
type runTelemetry struct {
	srv *Server
}

// BeginRun records where the run's telemetry is: the client that made the call,
// and the spans of the call. It reads nothing of any store, since the cache
// calls it with its lock held.
func (rt runTelemetry) BeginRun(ctx context.Context, spans dagql.RunSpans) dagql.RunTelemetrySource {
	md, err := engine.ClientMetadataFromContext(ctx)
	if err != nil || md.SessionID == "" {
		return nil
	}
	origin := telemetryOriginClientID(ctx, md.SessionID)
	if origin == "" {
		return nil
	}
	return &runSource{srv: rt.srv, sessionID: md.SessionID, origin: origin, span: spans.Call, attribution: spans.Attribution}
}

// runSource is the telemetry of one run.
type runSource struct {
	srv       *Server
	sessionID string
	origin    string
	span      trace.SpanContext
	// attribution is the span that the run's output hangs beneath, when that
	// span is the run's alone (dagql.RunSpans.Attribution), and is invalid
	// when the output hangs beneath the call's own span.
	attribution trace.SpanContext

	// flushOnce flushes the run's session once for all the waiters that
	// receive the end of the run.
	flushOnce sync.Once
}

// flush has the run's session store the spans and logs its providers hold, so
// a waiter that reads to the end of the run finds them. The waiters that wake
// at the run's end share one flush: the others wait for it.
func (s *runSource) flush(ctx context.Context) {
	s.flushOnce.Do(func() {
		sess := s.srv.daggerSessionByID(s.sessionID)
		if sess == nil {
			return
		}
		if err := sess.FlushTracesAndLogs(ctx, "copy of a run's telemetry"); err != nil {
			slog.Warn("flushing the telemetry of a run for the calls that wait on it", "session", s.sessionID, "err", err)
		}
	})
}

// Follow starts the copy that a waiter holds. It does nothing that waits.
func (s *runSource) Follow(ctx context.Context, spans dagql.RunSpans) dagql.RunTelemetryCopy {
	md, err := engine.ClientMetadataFromContext(ctx)
	if err != nil || md.SessionID == "" || s.srv.clientDBs == nil {
		return nil
	}
	origin := telemetryOriginClientID(ctx, md.SessionID)
	if origin == "" {
		return nil
	}
	c := &runCopy{
		src:               s,
		waiterSession:     md.SessionID,
		waiterOrigin:      origin,
		waiterSpan:        spans.Call,
		waiterAttribution: spans.Attribution,
		stopCh:            make(chan struct{}),
		done:              make(chan struct{}),
	}
	// The copy outlives the call's context by the little it takes to end: Stop
	// is what ends it.
	c.ctx, c.cancel = context.WithCancel(context.WithoutCancel(ctx))
	go c.run()
	return c
}

// runCopy is one waiter's copy of a run's telemetry.
type runCopy struct {
	src           *runSource
	waiterSession string
	waiterOrigin  string
	waiterSpan    trace.SpanContext
	// waiterAttribution is the waiter's span that its own output hangs beneath,
	// when it has one (dagql.RunSpans.Attribution).
	waiterAttribution trace.SpanContext

	ctx    context.Context
	cancel context.CancelFunc

	// cut is set, from any goroutine, when the run excludes the waiter: the
	// copy posts nothing more that it read after that.
	cut atomic.Bool
	// drain is set when the waiter stops with the run's end reached.
	drain    atomic.Bool
	stopOnce sync.Once
	stopCh   chan struct{}
	done     chan struct{}
}

// Cut ends the copy where it is. It only records the cut.
func (c *runCopy) Cut() { c.cut.Store(true) }

// Stop ends the copy, and returns when it has ended, or when the waiter's
// context or the bound says it must not wait any longer.
func (c *runCopy) Stop(ctx context.Context, drain bool) {
	c.drain.Store(drain)
	c.stopOnce.Do(func() { close(c.stopCh) })
	timer := time.NewTimer(runCopyStopBound)
	defer timer.Stop()
	select {
	case <-c.done:
	case <-ctx.Done():
	case <-timer.C:
		slog.Warn("the copy of a run's telemetry did not end in time", "waiterSession", c.waiterSession, "runSession", c.src.sessionID)
	}
}

func (c *runCopy) run() {
	defer close(c.done)
	defer c.cancel()
	cp, err := c.open()
	if err != nil {
		slog.Warn("not copying the telemetry of a run", "waiterSession", c.waiterSession, "runSession", c.src.sessionID, "err", err)
		return
	}
	defer cp.db.Close()
	cut := cp.loop(c.ctx)
	cp.end(c.ctx, cut)
	cp.report(cut)
}

// report logs what the copy held when it ended. A copy that ended with frames
// still pending, or at its limit, is logged as a notice, since it shows less
// than the run did.
func (cp *runCopier) report(cut bool) {
	args := []any{
		"waiterSession", cp.c.waiterSession, "runSession", cp.c.src.sessionID,
		"spans", cp.nSpans, "logBytes", cp.nLogBytes,
		"framesDelivered", len(cp.delivered), "framesPending", len(cp.pending), "framesAsked", cp.framesAsked,
		"capped", cp.capped, "cut", cut,
	}
	if len(cp.pending) > 0 || cp.capped {
		slog.Info("the copy of a run's telemetry ended short of the run", args...)
		return
	}
	slog.Debug("the copy of a run's telemetry ended", args...)
}

// runCopier is what a copy reads, rewrites and posts with.
type runCopier struct {
	c      *runCopy
	db     *clientdb.DB
	tail   *clientdb.SubtreeTail
	trace  string
	target enginetel.CopyTarget
	spans  sdktrace.SpanExporter
	logs   sdklog.Exporter

	// open holds the latest snapshot of each copied span that is still open,
	// by its ID, to end it where the copy ends.
	open map[string]openCopy

	// frames are the call frames the copied spans name: pending are those not
	// delivered yet, and delivered those that were. A frame is asked of the
	// run's store again only if a frame was newly wanted since the last time,
	// or the store has changed since (lastFrameHW), because a frame can reach
	// the store after the span that names it, or after the frame that
	// references it.
	pending      map[string]struct{}
	delivered    map[string]struct{}
	pendingAdded bool
	lastFrameHW  clientdb.HighWater
	// asked holds, for each frame the store could not serve when the copy asked
	// for it, the rows that carried it then (clientdb.DB.CallRows). The store
	// answers from those rows alone, so the copy asks for the frame again only
	// when they have changed, and not at each step for as long as the frame is
	// missing. framesAsked counts the frames the copy asked for.
	asked       map[string][2]int64
	framesAsked int

	// waiterStores is the view of the waiter's payload claims that a producer
	// of the waiter's client has. It says which frames the waiter's stores hold
	// already, such as those that another copy delivered, which this copy then
	// does not read (holds).
	waiterStores *callPayloadDeliveryStore
	// epoch is the release epoch that delivered rests on, and uncovered are
	// the frames of delivered that are not yet recorded as covered.
	epoch     uint64
	uncovered []string
	// unsettled says that the last post left a frame that another export is
	// still writing.
	unsettled bool

	nSpans    int
	nLogBytes int64
	capped    bool
}

type openCopy struct {
	scope     *commonpb.InstrumentationScope
	schemaURL string
	span      *tracepb.Span
}

// open finds the store of the run and the exporters of the waiter, and starts
// following the run's subtree.
func (c *runCopy) open() (*runCopier, error) {
	srv := c.src.srv
	runSess := srv.daggerSessionByID(c.src.sessionID)
	if runSess == nil {
		return nil, errors.New("the run's session is gone")
	}
	waiterSess := srv.daggerSessionByID(c.waiterSession)
	if waiterSess == nil {
		return nil, errors.New("the waiter's session is gone")
	}
	waiterRoute, err := waiterSess.telemetryRouteOriginClientID(c.waiterOrigin)
	if err != nil {
		return nil, fmt.Errorf("route the waiter's telemetry: %w", err)
	}
	// The run's own client's store, or the nearest ancestor's that something
	// reads, holds everything beneath its call: spans of nested clients are
	// routed to their ancestors.
	route, err := runSess.telemetryRouteOriginClientID(c.src.origin)
	if err != nil {
		return nil, fmt.Errorf("route the run's telemetry: %w", err)
	}
	if len(route) == 0 {
		return nil, errors.New("no store holds the run's telemetry")
	}
	db, err := srv.clientDBs.Open(c.ctx, route[0])
	if err != nil {
		return nil, fmt.Errorf("open the store of the run's telemetry: %w", err)
	}
	// The copies carry the waiter's own resource, never the run's.
	resource, err := withSessionResource(telemetry.Resource, srv.sessionResourceAttrs(c.waiterSession))
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("the waiter's telemetry resource: %w", err)
	}
	runTrace, runCall := c.src.span.TraceID(), c.src.span.SpanID()
	waiterTrace, waiterCall := c.waiterSpan.TraceID(), c.waiterSpan.SpanID()
	target := enginetel.CopyTarget{
		TraceID:          waiterTrace[:],
		CallSpanID:       waiterCall[:],
		SourceCallSpanID: runCall[:],
		Resource:         telemetry.ResourcePtrToPB(resource),
	}
	var opts []clientdb.TailOption
	// The run's output has a span of the waiter's to hang beneath only if the
	// waiter's call has one as well. Otherwise the copy follows the call alone.
	if c.src.attribution.IsValid() && c.waiterAttribution.IsValid() {
		// A check function's output hangs beneath the check's own span, not
		// beneath the span of the call that runs the function, so the copy follows
		// that span too, and puts what hangs there beneath the waiter's check span.
		// The reports of the run's session's own calls of the check's run hang
		// there as well. The waiter's session makes those calls itself, so they
		// are not copied.
		runAttribution, waiterAttribution := c.src.attribution.SpanID(), c.waiterAttribution.SpanID()
		target.SourceAttributionSpanID, target.AttributionSpanID = runAttribution[:], waiterAttribution[:]
		opts = append(opts, clientdb.TailAlso(runAttribution.String(), isCheckRunSpan))
	}
	return &runCopier{
		c:            c,
		db:           db,
		tail:         db.TailSubtree(runCall.String(), opts...),
		trace:        runTrace.String(),
		target:       target,
		spans:        waiterSess.postedSpanExporter(c.waiterOrigin),
		logs:         waiterSess.postedLogExporter(c.waiterOrigin),
		waiterStores: &callPayloadDeliveryStore{session: waiterSess, targets: waiterRoute},
		open:         map[string]openCopy{},
		pending:      map[string]struct{}{},
		delivered:    map[string]struct{}{},
	}, nil
}

// isCheckRunSpan reports whether row is the report of a call of a check's run
// (core.CheckRunSpanName): the run's session's own, and not a part of the
// output that the waiter's session is shown.
func isCheckRunSpan(row clientdb.Span) bool {
	return row.Name == core.CheckRunSpanName
}

// loop copies what the run emits until the waiter stops, the copy is cut, it
// reaches its limit or it fails. It reports whether it ended before the run's
// end was reached.
func (cp *runCopier) loop(ctx context.Context) (cut bool) {
	ticker := time.NewTicker(telemetry.NearlyImmediate)
	defer ticker.Stop()
	for {
		select {
		case <-cp.c.stopCh:
			return cp.stopped(ctx)
		default:
		}
		_, more, err := cp.step(ctx)
		switch {
		case err != nil:
			cp.fail(err)
			return true
		case cp.capped:
			return true
		case more:
			continue
		}
		select {
		case <-ticker.C:
		case <-cp.c.stopCh:
			return cp.stopped(ctx)
		case <-ctx.Done():
			return true
		}
	}
}

// stopped finishes a copy that its waiter stopped. A waiter that left before
// the run's end, or whose copy was cut, leaves the copy as it is. One that
// received the run's end first has the copy brought to that end: the run's
// session stores what its providers hold, and the copy reads what is left.
func (cp *runCopier) stopped(ctx context.Context) (cut bool) {
	if cp.c.cut.Load() || !cp.c.drain.Load() {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, sessionTelemetryFlushTimeout)
	defer cancel()
	cp.c.src.flush(ctx)
	for {
		posted, more, err := cp.step(ctx)
		switch {
		case err != nil:
			cp.fail(err)
			return true
		case cp.capped:
			return true
		case posted || more:
			continue
		// A frame that another export is writing, or a write that failed since
		// the frames were read, is not settled: look again, while there is time.
		case cp.unsettled || cp.waiterStores.CallPayloadReleaseEpoch() != cp.epoch:
			select {
			case <-time.After(telemetry.NearlyImmediate):
				continue
			case <-ctx.Done():
			}
		}
		return false
	}
}

func (cp *runCopier) fail(err error) {
	if errors.Is(err, errRunCopyCut) {
		return
	}
	slog.Warn("the copy of a run's telemetry stopped", "waiterSession", cp.c.waiterSession, "runSession", cp.c.src.sessionID, "err", err)
}

// step reads what the run emitted since the last step and posts it, copied. It
// reports whether it posted anything, and whether more is waiting.
func (cp *runCopier) step(ctx context.Context) (posted, more bool, err error) {
	batch, err := cp.tail.Next(ctx, runCopySpanBatch)
	if err != nil {
		return false, false, err
	}
	// Whether the copy was cut is read after the read and before the post: a
	// batch that passes this was read before the run excluded the waiter, so
	// nothing in it was emitted after.
	if cp.c.cut.Load() {
		return false, false, errRunCopyCut
	}
	if len(batch.Spans) > 0 {
		in := clientdb.SpansToPB(batch.Spans)
		out := enginetel.CopySpans(in, cp.target)
		cp.track(out)
		if spans := telemetry.SpansFromPB(out); len(spans) > 0 {
			if err := cp.spans.ExportSpans(ctx, spans); err != nil {
				return false, false, fmt.Errorf("post copied spans: %w", err)
			}
		}
		cp.nSpans += len(batch.Spans)
		cp.want(in)
	}
	if len(batch.Logs) > 0 {
		out := enginetel.CopyLogs(clientdb.LogsToPB(batch.Logs), cp.target)
		if err := telemetry.ReexportLogsFromPB(ctx, cp.logs, out); err != nil {
			return false, false, fmt.Errorf("post copied logs: %w", err)
		}
		for i := range batch.Logs {
			cp.nLogBytes += int64(len(batch.Logs[i].Body) + len(batch.Logs[i].Attributes))
		}
	}
	if err := cp.postFrames(ctx); err != nil {
		return false, false, err
	}
	cp.capped = cp.nSpans >= runCopyMaxSpans || cp.nLogBytes >= runCopyMaxLogBytes
	return len(batch.Spans)+len(batch.Logs) > 0, batch.More, nil
}

// track keeps the copied spans that are still open.
func (cp *runCopier) track(out []*tracepb.ResourceSpans) {
	for _, rs := range out {
		for _, ss := range rs.GetScopeSpans() {
			for _, span := range ss.GetSpans() {
				id := string(span.GetSpanId())
				if enginetel.SpanOpen(span) {
					cp.open[id] = openCopy{scope: ss.GetScope(), schemaURL: ss.GetSchemaUrl(), span: span}
				} else {
					delete(cp.open, id)
				}
			}
		}
	}
}

// want notes the call frames that the run's spans name, which the waiter's
// stores need to draw the copies of those spans. A span names its call by
// dagger.io/dag.digest, whether it also carries the frame (dagger.io/dag.call)
// or, as a call whose frame is too large for a span does, carries only the
// digest and has the frame sent as a payload log. It reads the run's spans as
// the store holds them, because the copies leave out the profile's marks. It
// asks for neither the run's own call, which is not copied, nor a span of the
// profile, which carries the ID of an operation under the same key.
func (cp *runCopier) want(in []*tracepb.ResourceSpans) {
	for _, rs := range in {
		for _, ss := range rs.GetScopeSpans() {
			for _, span := range ss.GetSpans() {
				if bytes.Equal(span.GetSpanId(), cp.target.SourceCallSpanID) {
					continue
				}
				var (
					digest  string
					profile bool
				)
				for _, kv := range span.GetAttributes() {
					switch kv.GetKey() {
					case telemetry.DagDigestAttr:
						digest = kv.GetValue().GetStringValue()
					case telemetryattrs.WcprofOpKindAttr:
						profile = true
					}
				}
				if digest == "" || profile {
					continue
				}
				if _, done := cp.delivered[digest]; done {
					continue
				}
				if _, wanted := cp.pending[digest]; !wanted {
					cp.pending[digest] = struct{}{}
					cp.pendingAdded = true
				}
			}
		}
	}
}

// postFrames posts the frames, and the frames they reference, that the copied
// spans need and that the run's store holds. The store holds a frame's payload
// as the record the run's session emitted for it, or as the span that carries
// it. The waiter's session claims and delivers each once per store, as it does
// a payload its own client emitted. A frame that the store does not hold yet,
// whether a copied span names it or a frame that is delivered references it,
// stays pending, and is asked for again once the store has changed.
//
// A frame that the waiter's stores hold with all that it references is not read
// (holds, settle).
func (cp *runCopier) postFrames(ctx context.Context) (rerr error) {
	defer func() {
		if rerr == nil {
			cp.settle()
		}
	}()
	cp.unsettled = false
	if epoch := cp.waiterStores.CallPayloadReleaseEpoch(); epoch != cp.epoch {
		// A write failed, and released a claim: a frame that the copy posted,
		// or left to the waiter's stores, may be missing from them.
		for digest := range cp.delivered {
			cp.pending[digest] = struct{}{}
		}
		clear(cp.delivered)
		cp.epoch, cp.uncovered, cp.pendingAdded = epoch, nil, true
	}
	if len(cp.pending) == 0 {
		return nil
	}
	hw := cp.db.HighWater()
	if !cp.pendingAdded && hw == cp.lastFrameHW {
		return nil
	}
	roots := make([]string, 0, len(cp.pending))
	for digest := range cp.pending {
		if rows, tried := cp.asked[digest]; tried && rows == cp.frameRows(digest, hw) {
			continue
		}
		roots = append(roots, digest)
	}
	rows, missing, err := cp.db.CallClosure(ctx, cp.trace, roots, cp.holds, hw)
	if err != nil {
		return fmt.Errorf("read the frames of copied calls: %w", err)
	}
	// As in step, whether the copy was cut is read after the read and before the
	// post: the high-water mark above is taken after step's check, so a frame
	// that the run emitted after it excluded the waiter can be among the rows.
	if cp.c.cut.Load() {
		return errRunCopyCut
	}
	cp.pendingAdded, cp.lastFrameHW = false, hw
	cp.framesAsked += len(roots)
	for _, digest := range missing {
		if _, done := cp.delivered[digest]; !done {
			cp.pending[digest] = struct{}{}
			if cp.asked == nil {
				cp.asked = map[string][2]int64{}
			}
			cp.asked[digest] = cp.frameRows(digest, hw)
		}
	}
	if len(rows) == 0 {
		return nil
	}
	out := enginetel.CopyCallPayloads(clientdb.LogsToPB(rows), cp.target)
	if err := telemetry.ReexportLogsFromPB(ctx, cp.logs, out); err != nil {
		return fmt.Errorf("post the frames of copied calls: %w", err)
	}
	for _, digest := range payloadDigests(out) {
		delivered, writing := cp.waiterStores.frameState(digest)
		if !delivered {
			// The waiter's session drops a record of a frame that another
			// export is writing, and that write may fail.
			cp.pending[digest] = struct{}{}
			if writing {
				cp.pendingAdded, cp.unsettled = true, true
			}
			continue
		}
		cp.delivered[digest] = struct{}{}
		cp.uncovered = append(cp.uncovered, digest)
		delete(cp.pending, digest)
	}
	return nil
}

// settle takes off pending what the waiter's stores hold, which can change while
// the run's store does not. Once nothing is pending, it records what the copy
// delivered as covered, as a producer's closure walk does, so that later copies
// and walks stop there.
func (cp *runCopier) settle() {
	for digest := range cp.pending {
		if cp.holds(digest) {
			cp.delivered[digest] = struct{}{}
			delete(cp.pending, digest)
		}
	}
	// A copy with a frame pending may have delivered a frame and not one that
	// it references, and a copy that was cut records nothing.
	if len(cp.pending) == 0 && len(cp.uncovered) > 0 && !cp.c.cut.Load() {
		cp.waiterStores.CoverCallPayloadClosures(cp.uncovered, cp.epoch)
		cp.uncovered = cp.uncovered[:0]
	}
}

// holds reports whether the copy need not read a frame: it delivered the frame,
// or the waiter's stores have it and a closure walk or a copy recorded it as
// covered. As for a producer's replay, a covered closure may hold a frame not
// yet written, which the trace lacks if every retry fails after the copy ended.
func (cp *runCopier) holds(digest string) bool {
	if _, done := cp.delivered[digest]; done {
		return true
	}
	delivered, _ := cp.waiterStores.frameState(digest)
	return delivered && cp.waiterStores.CallPayloadClosureCovered(digest)
}

// frameRows is the rows of the run's store that carry a call's frame within the
// cut.
func (cp *runCopier) frameRows(digest string, hw clientdb.HighWater) [2]int64 {
	spanRow, logRow := cp.db.CallRows(digest, hw)
	return [2]int64{spanRow, logRow}
}

func payloadDigests(out []*logspb.ResourceLogs) []string {
	var digests []string
	for _, rl := range out {
		for _, sl := range rl.GetScopeLogs() {
			for _, rec := range sl.GetLogRecords() {
				for _, kv := range rec.GetAttributes() {
					if kv.GetKey() == telemetryattrs.CallPayloadDigestAttr {
						digests = append(digests, kv.GetValue().GetStringValue())
					}
				}
			}
		}
	}
	return digests
}

// end ends the copied spans that are still open, where the copy stops: with the
// mark that the span it copies did not end there when the copy was cut, and
// with none when the run's end was reached, where what is still open ends with
// the run's call.
func (cp *runCopier) end(ctx context.Context, cut bool) {
	now := uint64(time.Now().UnixNano())
	var scopes []*tracepb.ScopeSpans
	if cp.capped {
		scopes = append(scopes, &tracepb.ScopeSpans{
			Scope: &commonpb.InstrumentationScope{Name: "dagger.io/core"},
			Spans: []*tracepb.Span{enginetel.CopyLimitSpan(cp.target, now)},
		})
	}
	for _, o := range cp.open {
		scopes = append(scopes, &tracepb.ScopeSpans{
			Scope:     o.scope,
			SchemaUrl: o.schemaURL,
			Spans:     []*tracepb.Span{enginetel.EndCopy(o.span, now, cut)},
		})
	}
	if len(scopes) == 0 {
		return
	}
	spans := telemetry.SpansFromPB([]*tracepb.ResourceSpans{{Resource: cp.target.Resource, ScopeSpans: scopes}})
	if err := cp.spans.ExportSpans(ctx, spans); err != nil {
		slog.Warn("ending the copy of a run's telemetry", "waiterSession", cp.c.waiterSession, "runSession", cp.c.src.sessionID, "err", err)
	}
}

// daggerSessionByID returns the session, or nil if it is gone.
func (srv *Server) daggerSessionByID(id string) *daggerSession {
	srv.daggerSessionsMu.RLock()
	defer srv.daggerSessionsMu.RUnlock()
	return srv.daggerSessions[id]
}
