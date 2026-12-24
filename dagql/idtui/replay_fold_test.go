package idtui

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	telemetry "github.com/dagger/otel-go"
	"github.com/stretchr/testify/require"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/dagger/dagger/dagql/call/callpbv1"
	"github.com/dagger/dagger/dagql/dagui"
	enginetel "github.com/dagger/dagger/engine/telemetry"
	"github.com/dagger/dagger/engine/telemetryattrs"
	"github.com/dagger/dagger/util/cleanups"
)

// A frontend that folds its DB while it reads a trace back prints, byte for
// byte, what it prints holding every span: whatever order the spans and logs
// arrive in.
func TestReplayFoldPrintsWhatAFullDBPrints(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	spansHeldFull, spansHeldFolding := map[string]int{}, map[string]int{}
	copies := map[string]int{}
	for seed := range 100 {
		frames := randomReplayTrace(t, uint64(seed))
		// from ShowInternalVerbosity nothing folds
		opts := dagui.FrontendOpts{Verbosity: seed % dagui.ShowInternalVerbosity}
		for name, newFrontend := range map[string]func(io.Writer) Frontend{"logs": NewLogs, "dots": NewDots} {
			want, held := replayPrint(t, newFrontend, opts, frames, false)
			got, heldFolding := replayPrint(t, newFrontend, opts, frames, true)
			require.Equal(t, want, got, "seed %d, %s", seed, name)
			spansHeldFull[name] += held
			spansHeldFolding[name] += heldFolding
			copies[name] += strings.Count(want, "run span")
		}
	}
	for name, full := range spansHeldFull {
		t.Logf("%s: folding held %d spans of %d", name, spansHeldFolding[name], full)
		// identical output means nothing unless spans folded
		require.Less(t, spansHeldFolding[name], full, "%s folded nothing", name)
		require.NotZero(t, copies[name], "%s printed no copy", name)
	}
}

// A view that shows internal and encapsulated spans prints nearly every span,
// so logs and dots don't fold for it.
func TestReplayFoldIsSkippedWhereNearlyEverySpanShows(t *testing.T) {
	traceID := dagui.TraceID{}
	copy(traceID.TraceID[:], replayTraceID)
	opts := dagui.FrontendOpts{Verbosity: dagui.ShowInternalVerbosity}
	for name, newFrontend := range map[string]func(io.Writer) Frontend{"logs": NewLogs, "dots": NewDots} {
		fe := newFrontend(io.Discard)
		skipped := false
		require.NoError(t, fe.Run(t.Context(), opts, func(context.Context) (cleanups.CleanupF, error) {
			skipped = fe.(ReplayFrontend).FoldReplay(traceID) == nil
			return nil, nil
		}))
		require.True(t, skipped, name)
	}
}

// replayRunningFor matches the duration of a span still running, counted from
// replayBase to the clock, which a second render may round differently.
var replayRunningFor = regexp.MustCompile(`\d+d\d+h\d+m\d+s`)

// The plain frontend does the same, the time breakdown of each finished row
// included, though it reads back what a breakdown draws on only as the row
// ends. It renders after every frame, so what it prints doesn't depend on the
// clock.
func TestReplayFoldPlainPrintsWhatAFullDBPrints(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	held, heldFolding, waited, waitedSession, copies := 0, 0, 0, 0, 0
	for seed := range 100 {
		frames := randomReplayTrace(t, uint64(seed))
		if seed%2 == 1 {
			frames = randomWaitingReplayTrace(t, uint64(seed))
		}
		// from ShowInternalVerbosity plain folds nothing
		opts := dagui.FrontendOpts{Verbosity: seed / 2 % dagui.ShowInternalVerbosity}
		want, full := replayPrint(t, NewPlain, opts, frames, false)
		got, folded := replayPrint(t, NewPlain, opts, frames, true)
		require.Equal(t,
			replayRunningFor.ReplaceAllString(want, "running"),
			replayRunningFor.ReplaceAllString(got, "running"),
			"seed %d", seed)
		held += full
		heldFolding += folded
		waited += strings.Count(want, "waited on")
		waitedSession += strings.Count(want, "waited on another session")
		copies += strings.Count(want, "run span")
	}
	t.Logf("folding held %d spans of %d; %d rows waited, %d on another session", heldFolding, held, waited, waitedSession)
	// identical output means nothing unless spans folded, rows waited, on
	// other sessions too, and copies printed
	require.Less(t, heldFolding, held)
	require.NotZero(t, waited)
	require.NotZero(t, waitedSession)
	require.NotZero(t, copies)
}

// Plain names what a view moves up, and what a row waited on, from spans
// beneath ones it shows nothing of.
func TestReplayFoldPlainReadsBeneathWhatItDoesNotShow(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	span := func(id, parent int, name string, attrs ...*commonpb.KeyValue) *tracepb.Span {
		s := &tracepb.Span{
			TraceId:           replayTraceID,
			SpanId:            replaySpanID(id),
			Name:              name,
			StartTimeUnixNano: replayBase,
			EndTimeUnixNano:   replayBase + 10_000_000_000,
			Status:            &tracepb.Status{Code: tracepb.Status_STATUS_CODE_OK},
			Attributes:        attrs,
		}
		if parent != 0 {
			s.ParentSpanId = replaySpanID(parent)
		}
		return s
	}

	// A view zoomed on a passthrough root lists the spans revealed to it, and
	// one of those may itself be passthrough: what it holds takes its place,
	// though nothing above it in the view shows.
	revealed := []replayFrame{
		replaySpans(span(1, 0, "shell", replayFlag(telemetry.UIPassthroughAttr))),
		replaySpans(
			span(2, 1, "outer"),
			span(3, 2, "revealed", replayFlag(telemetry.UIRevealAttr), replayFlag(telemetry.UIPassthroughAttr)),
			span(4, 3, "moved up")),
	}

	// A row that waited on an internal operation names the call the view
	// shows for it, by the command its process ran, two levels down.
	waiter := span(6, 1, "waiter")
	waiter.Links = []*tracepb.Span_Link{replayWait(3, "singleflight", replayBase, replayBase+10_000_000_000)}
	argv := []replayFrame{
		replaySpans(span(1, 0, "run")),
		replaySpans(
			span(2, 1, "Container.withExec", replayFlag(telemetry.UIEncapsulatedAttr)),
			span(3, 2, "load", replayFlag(telemetry.UIInternalAttr)),
			span(4, 2, "exec.run", replayFlag(telemetry.UIPassthroughAttr)),
			span(5, 4, "exec.processRun", replayFlag(telemetry.UIPassthroughAttr),
				replayStr(telemetryattrs.WcprofExecArgvAttr, `["go","build"]`)),
			waiter),
	}

	for _, tc := range []struct {
		name   string
		frames []replayFrame
		shows  string
	}{
		{"revealed", revealed, "moved up"},
		{"argv", argv, "waited on go build"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want, _ := replayPrint(t, NewPlain, dagui.FrontendOpts{}, tc.frames, false)
			require.Contains(t, want, tc.shows)
			got, _ := replayPrint(t, NewPlain, dagui.FrontendOpts{}, tc.frames, true)
			require.Equal(t, want, got)
		})
	}
}

// A span that runs past its root's end marks the span that caused it as
// canceled, and the mark outlives the span's own end. The report of a fetch
// that then fails shows it.
func TestReplayFoldKeepsACauseCanceled(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	span := func(id, parent int, name string, code tracepb.Status_StatusCode, attrs ...*commonpb.KeyValue) *tracepb.Span {
		s := &tracepb.Span{
			TraceId:           replayTraceID,
			SpanId:            replaySpanID(id),
			Name:              name,
			StartTimeUnixNano: replayBase,
			EndTimeUnixNano:   replayBase + 1_000_000_000,
			Status:            &tracepb.Status{Code: code},
			Attributes:        attrs,
		}
		if parent != 0 {
			s.ParentSpanId = replaySpanID(parent)
		}
		return s
	}
	const unset, ok, failed = tracepb.Status_STATUS_CODE_UNSET, tracepb.Status_STATUS_CODE_OK, tracepb.Status_STATUS_CODE_ERROR
	work := func(code tracepb.Status_StatusCode) *tracepb.Span {
		s := span(5, 3, "work", code)
		s.Links = []*tracepb.Span_Link{replayLink(2)}
		return s
	}
	running := work(unset)
	running.EndTimeUnixNano = 0
	frames := []replayFrame{
		replaySpans(span(1, 0, "run", ok)),
		replaySpans(span(2, 1, "cause", ok), span(4, 2, "step", ok),
			span(3, 1, "setup", ok, replayFlag(telemetry.UIInternalAttr))),
		replaySpans(running),
		replaySpans(work(failed)),
		{fetchError: errors.New("fetch failed")},
	}

	want, _ := replayPrint(t, NewDots, dagui.FrontendOpts{}, frames, false)
	require.Contains(t, want, "step")
	got, _ := replayPrint(t, NewDots, dagui.FrontendOpts{}, frames, true)
	require.Equal(t, want, got)
}

// Whether a span shows can depend on the call that produced its receiver: the
// logs of a Module.withDescription call are hidden. Its creator may be folded.
func TestReplayFoldHidesWhatAFoldedCreatorHides(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	const loadCall, describeCall, module = "xxh3:000000000000000a", "xxh3:000000000000000b", "xxh3:000000000000000d"
	span := func(id, parent int, name string, attrs ...*commonpb.KeyValue) *tracepb.Span {
		s := &tracepb.Span{
			TraceId:           replayTraceID,
			SpanId:            replaySpanID(id),
			Name:              name,
			StartTimeUnixNano: replayBase,
			EndTimeUnixNano:   replayBase + 1_000_000_000,
			Status:            &tracepb.Status{Code: tracepb.Status_STATUS_CODE_OK},
			Attributes:        attrs,
		}
		if parent != 0 {
			s.ParentSpanId = replaySpanID(parent)
		}
		return s
	}
	call := func(digest, field, receiver string) []*commonpb.KeyValue {
		payload, err := (&callpbv1.Call{
			Digest:         digest,
			Field:          field,
			ReceiverDigest: receiver,
			Type:           &callpbv1.Type{NamedType: "Module"},
		}).Encode()
		require.NoError(t, err)
		return []*commonpb.KeyValue{replayStr(telemetry.DagDigestAttr, digest), replayStr(telemetry.DagCallAttr, payload)}
	}
	frames := []replayFrame{
		replaySpans(span(1, 0, "run")),
		replaySpans(span(2, 1, "setup", replayFlag(telemetry.UIInternalAttr)),
			span(3, 2, "load", append(call(loadCall, "load", ""), replayStr(telemetry.DagOutputAttr, module))...)),
		replaySpans(span(4, 1, "Module.withDescription", call(describeCall, "withDescription", module)...)),
		{logs: &collogspb.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{ScopeLogs: []*logspb.ScopeLogs{{
			Scope: &commonpb.InstrumentationScope{Name: "test"},
			LogRecords: []*logspb.LogRecord{{
				TraceId:      replayTraceID,
				SpanId:       replaySpanID(4),
				TimeUnixNano: replayBase,
				Body:         &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "described\n"}},
			}},
		}}}}}},
	}

	for name, frontend := range map[string]func(io.Writer) Frontend{"logs": NewLogs, "dots": NewDots} {
		t.Run(name, func(t *testing.T) {
			want, _ := replayPrint(t, frontend, dagui.FrontendOpts{}, frames, false)
			require.NotContains(t, want, "described")
			got, _ := replayPrint(t, frontend, dagui.FrontendOpts{}, frames, true)
			require.Equal(t, want, got)
		})
	}
}

// Dots folds nothing until the run has succeeded, so what it reports of a
// failed one is what it reports holding every span.
func TestReplayFoldKeepsTheFailedRunReport(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	span := func(id, parent int, name string, code tracepb.Status_StatusCode, attrs ...*commonpb.KeyValue) *tracepb.Span {
		s := &tracepb.Span{
			TraceId:           replayTraceID,
			SpanId:            replaySpanID(id),
			Name:              name,
			StartTimeUnixNano: replayBase,
			EndTimeUnixNano:   replayBase + 10_000_000_000,
			Status:            &tracepb.Status{Code: code},
			Attributes:        attrs,
		}
		if parent != 0 {
			s.ParentSpanId = replaySpanID(parent)
		}
		return s
	}
	const ok, failed = tracepb.Status_STATUS_CODE_OK, tracepb.Status_STATUS_CODE_ERROR

	waiter := span(4, 1, "waiter", failed)
	waiter.Links = []*tracepb.Span_Link{replayWait(5, "lock", replayBase, replayBase+9_000_000_000)}
	lost := span(6, 1, "waiter of a lost span", failed)
	lost.Links = []*tracepb.Span_Link{replayWait(7, "lock", replayBase, replayBase+9_000_000_000)} // 7 never arrives
	frames := []replayFrame{
		// A message arrives before anything else is known: nothing above it
		// that would contain it, and no span naming the root as its parent.
		replaySpans(span(3, 2, "message", ok, replayStr(telemetry.LLMRoleAttr, "assistant"))),
		replaySpans(span(1, 0, "run", failed),
			span(2, 1, "setup", ok, replayFlag(telemetry.UIBoundaryAttr)),
			waiter, span(5, 1, "holder", ok), lost),
	}

	want, _ := replayPrint(t, NewDots, dagui.FrontendOpts{}, frames, false)
	require.Contains(t, want, "waited")
	got, _ := replayPrint(t, NewDots, dagui.FrontendOpts{}, frames, true)
	require.Equal(t, want, got)

	// The fetch fails after the run succeeded: the waiter was read while
	// folding, which drops waits.
	cut := []replayFrame{
		replaySpans(span(1, 0, "run", ok)),
		replaySpans(lost),
		{fetchError: errors.New("fetch failed")},
	}
	want, _ = replayPrint(t, NewDots, dagui.FrontendOpts{}, cut, false)
	require.Contains(t, want, "waiter of a lost span")
	got, _ = replayPrint(t, NewDots, dagui.FrontendOpts{}, cut, true)
	require.Equal(t, want, got)
}

// replayFrame is one frame of a trace's span or log stream.
type replayFrame struct {
	spans *coltracepb.ExportTraceServiceRequest
	logs  *collogspb.ExportLogsServiceRequest
	// fetchError ends the fetch: what arrived is sealed, and it is returned,
	// as cloud.FetchTrace does.
	fetchError error
}

func replayStr(k, v string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}}}
}

func replayFlag(k string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_BoolValue{BoolValue: true}}}
}

func replayNum(k string, v int64) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: v}}}
}

func replayLink(span int, attrs ...*commonpb.KeyValue) *tracepb.Span_Link {
	return &tracepb.Span_Link{TraceId: replayTraceID, SpanId: replaySpanID(span), Attributes: attrs}
}

// replayWait is the link of a span blocked on span target from start to end.
func replayWait(target int, reason string, start, end uint64) *tracepb.Span_Link {
	return replayLink(target,
		replayStr(telemetry.LinkPurposeAttr, telemetryattrs.LinkPurposeWait),
		replayStr(telemetryattrs.WcprofWaitReasonAttr, reason),
		replayStr(telemetryattrs.WcprofWaitStartUnixNanoAttr, fmt.Sprint(start)),
		replayStr(telemetryattrs.WcprofWaitEndUnixNanoAttr, fmt.Sprint(end)))
}

func replaySpans(spans ...*tracepb.Span) replayFrame {
	return replayFrame{spans: &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{
			Scope: &commonpb.InstrumentationScope{Name: "test"},
			Spans: spans,
		}}}},
	}}
}

const replayBase = uint64(1_700_000_000_000_000_000)

var replayTraceID = []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}

// replayRunTraceID is the trace of the run of another session.
var replayRunTraceID = []byte{16, 15, 14, 13, 12, 11, 10, 9, 8, 7, 6, 5, 4, 3, 2, 1}

func replaySpanID(n int) []byte {
	return binary.BigEndian.AppendUint64(nil, uint64(n))
}

// replayPrint reads frames into a new frontend, the way `dagger trace` does,
// returning what it printed and how many spans its DB ended up holding.
func replayPrint(t *testing.T, newFrontend func(io.Writer) Frontend, opts dagui.FrontendOpts, frames []replayFrame, fold bool) (string, int) {
	t.Helper()
	var out bytes.Buffer
	fe := newFrontend(&out)
	// ends plain's render loop, which would otherwise keep every run's spans
	// until the test ends
	runCtx, stop := context.WithCancel(t.Context())
	defer stop()
	var db *dagui.DB
	// render is the frame a frontend that draws on a timer is given after
	// each one it reads
	render := func() {}
	switch fe := fe.(type) {
	case *frontendLogs:
		db = fe.db
	case *frontendDots:
		db = fe.db
	case *frontendPlain:
		db = fe.db
		fe.ticker.Stop()
		// no span holds the output by the clock
		fe.contextHold, fe.contextHoldMax = 0, time.Hour
		render = func() { fe.render() }
		// its render loop draws once more as it ends
		defer func() {
			fe.mu.Lock()
			fe.changed = false
			fe.mu.Unlock()
		}()
	}
	root := dagui.SpanID{}
	copy(root.SpanID[:], replaySpanID(1))
	runErr := fe.Run(runCtx, opts, func(ctx context.Context) (cleanups.CleanupF, error) {
		importer := enginetel.NewTraceImporter(enginetel.TraceImportSinks{
			Spans: fe.SpanExporter(),
			Logs:  fe.LogExporter(),
		})
		importer.KeepRoots = true
		if fold {
			traceID := dagui.TraceID{}
			copy(traceID.TraceID[:], replayTraceID)
			importer.Observe = fe.(ReplayFrontend).FoldReplay(traceID)
		}
		primary := false
		for _, frame := range frames {
			if frame.fetchError != nil {
				if err := importer.Seal(ctx); err != nil {
					return nil, err
				}
				return nil, frame.fetchError
			}
			if frame.logs != nil {
				req := proto.Clone(frame.logs).(*collogspb.ExportLogsServiceRequest)
				if err := importer.ImportLogs(ctx, req); err != nil {
					return nil, err
				}
				render()
				continue
			}
			req := proto.Clone(frame.spans).(*coltracepb.ExportTraceServiceRequest)
			for _, span := range req.ResourceSpans[0].ScopeSpans[0].Spans {
				if !primary && len(span.ParentSpanId) == 0 {
					fe.SetPrimary(root)
					primary = true
				}
			}
			if err := importer.ImportSpans(ctx, req); err != nil {
				return nil, err
			}
			render()
		}
		return nil, importer.Seal(ctx)
	})
	// a failed trace is an error, printed or returned
	return fmt.Sprintf("%s\nerror: %v", out.String(), runErr), len(db.Spans.Map)
}

// randomReplayTrace makes up a trace holding what decides which spans print:
// spans nested under hidden and encapsulating ones, parents that arrive late
// or never, failures, cause, wait and output links, waits on the runs of other
// sessions and the copies of what those did, tests, progress, and logs that
// arrive before and after their span.
func randomReplayTrace(t *testing.T, seed uint64) []replayFrame {
	t.Helper()
	g := &replayGen{t: t, rng: rand.New(rand.NewPCG(seed, 1))}
	return g.trace()
}

// randomWaitingReplayTrace is randomReplayTrace with long spans that wait on
// each other, and on deferred work that resolves to what caused it.
func randomWaitingReplayTrace(t *testing.T, seed uint64) []replayFrame {
	t.Helper()
	g := &replayGen{t: t, rng: rand.New(rand.NewPCG(seed, 1)), waits: true}
	return g.trace()
}

func (g *replayGen) trace() []replayFrame {
	g.n = 10 + g.rng.IntN(40)
	g.jitter = []int{1, 4, 12}[g.rng.IntN(3)]
	for i := 1; i <= g.n; i++ {
		span, at := g.start(i)
		final := g.end(span, i)
		if i > 1 && g.chance(8) {
			g.sessionWait(final, i, at)
		}
		g.snapshots(span, final, at)
		g.logs(i, at)
	}
	slices.SortStableFunc(g.events, func(a, b replayEvent) int { return cmp.Compare(a.at, b.at) })

	var frames []replayFrame
	var batch []*tracepb.Span
	flush := func() {
		if len(batch) > 0 {
			frames = append(frames, replaySpans(batch...))
			batch = nil
		}
	}
	for _, e := range g.events {
		if e.logs != nil {
			flush()
			frames = append(frames, replayFrame{logs: e.logs})
			continue
		}
		batch = append(batch, e.span)
		if g.chance(60) {
			flush()
		}
	}
	flush()
	return frames
}

// replayEvent is something a frame of a made-up trace holds, ordered by at.
type replayEvent struct {
	at   int
	span *tracepb.Span
	logs *collogspb.ExportLogsServiceRequest
}

type replayGen struct {
	t   *testing.T
	rng *rand.Rand
	// n is how many spans there are, and jitter how far out of order they
	// arrive.
	n, jitter int
	// waits makes spans long, and many of them wait.
	waits bool
	// digests are those of the calls made so far.
	digests []string
	events  []replayEvent
	// extra counts the spans made up beyond the n.
	extra int
}

func (g *replayGen) chance(percent int) bool { return g.rng.IntN(100) < percent }

func (g *replayGen) output() string { return fmt.Sprintf("xxh3:00000000000000b%d", g.rng.IntN(4)) }

// start makes up span i as it starts, and when it arrives.
func (g *replayGen) start(i int) (*tracepb.Span, int) {
	span := &tracepb.Span{
		TraceId:           replayTraceID,
		SpanId:            replaySpanID(i),
		Name:              fmt.Sprintf("span %d", i),
		StartTimeUnixNano: replayBase + uint64(i)*1_000_000,
		Status:            &tracepb.Status{},
	}
	if i == 1 {
		// a shell's root shows what is revealed to it in place of what it holds
		if g.chance(20) {
			span.Attributes = append(span.Attributes, replayFlag(telemetry.UIPassthroughAttr))
		}
		// the root arrives first, last, or in between
		return span, []int{0, 0, g.n * 4, g.rng.IntN(g.n * 3)}[g.rng.IntN(4)]
	}
	at := i*3 + g.rng.IntN(g.jitter*3)
	parent := max(1, i-1-g.rng.IntN(5))
	if g.chance(30) {
		parent = 1 + g.rng.IntN(i-1)
	}
	if g.chance(5) {
		parent = 1000 + g.rng.IntN(3) // never arrives
	}
	span.ParentSpanId = replaySpanID(parent)
	if g.chance(4) {
		at = g.n*3 + g.rng.IntN(20)
	}
	g.attributes(span, i)
	if g.waits && i > 2 && g.chance(20) {
		// deferred work, run for what caused it
		span.Name = fmt.Sprintf("resume span %d", i)
		span.Links = append(span.Links, replayLink(2+g.rng.IntN(i-2),
			replayStr(telemetry.LinkPurposeAttr, telemetry.LinkPurposeCause)))
	}
	return span, at
}

func (g *replayGen) attributes(span *tracepb.Span, i int) {
	for _, a := range []struct {
		percent int
		key     string
	}{
		{14, telemetry.UIInternalAttr},
		{10, telemetry.UIEncapsulateAttr},
		{9, telemetry.UIEncapsulatedAttr},
		{4, telemetry.UIPassthroughAttr},
		{5, telemetry.UIRevealAttr},
		{6, telemetry.UIBoundaryAttr},
		{7, telemetry.UIRollUpSpansAttr},
		{7, telemetry.UIRollUpLogsAttr},
	} {
		if g.chance(a.percent) {
			span.Attributes = append(span.Attributes, replayFlag(a.key))
		}
	}
	// Links all point to earlier spans, resumed outputs included, as a
	// trace's do: a cycle of causes wouldn't end.
	if i <= g.n/2 && g.chance(50) {
		g.call(span, i)
	}
	if i > g.n/2 && g.chance(9) {
		span.Attributes = append(span.Attributes, replayStr(telemetryattrs.UIResumeOutputAttr, g.output()))
	}
	if g.chance(3) {
		span.Attributes = append(span.Attributes, replayStr(telemetry.LLMRoleAttr, "assistant"))
	}
	// what a wait on the span, or on one above it, is named by
	if g.chance(8) {
		span.Attributes = append(span.Attributes,
			replayStr(telemetryattrs.WcprofExecArgvAttr, fmt.Sprintf(`["run","%d"]`, i)))
	}
	// nothing is caused by the run itself
	if i > 2 && g.chance(7) {
		span.Links = append(span.Links, replayLink(2+g.rng.IntN(i-2),
			replayStr(telemetry.LinkPurposeAttr, telemetry.LinkPurposeCause)))
	}
}

func (g *replayGen) call(span *tracepb.Span, i int) {
	digest := fmt.Sprintf("xxh3:%016x", 0xa000+i)
	call := &callpbv1.Call{Field: "from", Digest: digest, Type: &callpbv1.Type{NamedType: "Container"}}
	if g.chance(20) {
		call.Field = "_hidden"
	}
	if len(g.digests) > 0 && g.chance(60) {
		call.ReceiverDigest = g.digests[g.rng.IntN(len(g.digests))]
	}
	g.digests = append(g.digests, digest)
	payload, err := call.Encode()
	require.NoError(g.t, err)
	span.Attributes = append(span.Attributes,
		replayStr(telemetry.DagDigestAttr, digest), replayStr(telemetry.DagCallAttr, payload))
	if g.chance(50) {
		span.Attributes = append(span.Attributes, replayStr(telemetry.DagOutputAttr, g.output()))
	}
}

// end makes up how span i ends, which may add to how it started.
func (g *replayGen) end(span *tracepb.Span, i int) *tracepb.Span {
	final := proto.Clone(span).(*tracepb.Span)
	final.EndTimeUnixNano = final.StartTimeUnixNano + uint64(1+g.rng.IntN(3000))*1_000_000
	if g.waits {
		final.EndTimeUnixNano = final.StartTimeUnixNano + uint64(1+g.rng.IntN(20_000))*1_000_000
		for i > 1 && g.chance(35) {
			// on any span, one still to come included
			if target := 2 + g.rng.IntN(g.n-1); target != i {
				final.Links = append(final.Links, replayWait(target,
					[]string{"call_exec", "lock", "lazy", "singleflight"}[g.rng.IntN(4)],
					final.StartTimeUnixNano, final.EndTimeUnixNano))
			}
		}
	}
	if i > 2 && g.chance(8) {
		// it was blocked on an earlier span
		final.Links = append(final.Links, replayWait(2+g.rng.IntN(i-2),
			[]string{"call_exec", "lock"}[g.rng.IntN(2)], final.StartTimeUnixNano, final.EndTimeUnixNano))
	}
	for _, a := range []struct {
		percent int
		key     string
	}{
		{4, telemetry.CanceledAttr},
		// what's left of deferred work, which its effects resolve
		{8, telemetry.PendingAttr},
		{3, telemetryattrs.DagPartialAttr},
		{3, telemetryattrs.DagBlockedAttr},
	} {
		if g.chance(a.percent) {
			final.Attributes = append(final.Attributes, replayFlag(a.key))
		}
	}
	if g.chance(12) {
		final.Status = &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR, Message: "boom"}
	}
	if i > 1 && g.chance(10) {
		status := "pass"
		if g.chance(60) {
			status = "fail"
		}
		final.Attributes = append(final.Attributes,
			replayStr(string(semconv.TestCaseNameKey), fmt.Sprintf("Test%d", i)),
			replayStr(string(semconv.TestCaseResultStatusKey), status))
	}
	return final
}

// snapshots adds what of a span is received.
func (g *replayGen) snapshots(running, final *tracepb.Span, at int) {
	switch {
	case g.chance(6): // never ends
		g.events = append(g.events, replayEvent{at: at, span: running})
	case g.chance(30): // seen running first
		g.events = append(g.events, replayEvent{at: at, span: running},
			replayEvent{at: at + 1 + g.rng.IntN(25), span: final})
	default:
		g.events = append(g.events, replayEvent{at: at, span: final})
	}
}

// extraID is the number of one more span.
func (g *replayGen) extraID() int {
	g.extra++
	return 10_000 + g.extra
}

// sessionWait makes span i, which ends as final, wait on the run of another
// session, as the engine reports it: a span of the wait beneath the call, or
// further down; copies of what the run did beneath the call; and, once the
// wait ends, a wait edge to a span the trace doesn't hold.
func (g *replayGen) sessionWait(final *tracepb.Span, i, at int) {
	start := final.StartTimeUnixNano + uint64(g.rng.IntN(500))*1_000_000
	end := max(start+1_000_000, final.EndTimeUnixNano-uint64(g.rng.IntN(500))*1_000_000)

	// beneath the call, its execution, a span under that, or another child
	parent := i
	under := func(name string) {
		id := g.extraID()
		span := &tracepb.Span{
			TraceId:           replayTraceID,
			SpanId:            replaySpanID(id),
			ParentSpanId:      replaySpanID(parent),
			Name:              name,
			StartTimeUnixNano: start,
			EndTimeUnixNano:   end,
			Status:            &tracepb.Status{},
		}
		g.events = append(g.events, replayEvent{at: at + g.rng.IntN(10), span: span})
		parent = id
	}
	switch g.rng.IntN(5) {
	case 1:
		under(final.Name)
	case 2:
		under(final.Name)
		under(fmt.Sprintf("step of %d", i))
	case 3:
		under(fmt.Sprintf("step of %d", i))
	}
	wait := &tracepb.Span{
		TraceId:           replayTraceID,
		SpanId:            replaySpanID(g.extraID()),
		ParentSpanId:      replaySpanID(parent),
		Name:              "waiting on another session",
		StartTimeUnixNano: start,
		Status:            &tracepb.Status{},
		Attributes: []*commonpb.KeyValue{
			replayFlag(telemetry.UIInternalAttr), replayFlag(telemetryattrs.WaitSessionAttr),
		},
	}
	ended := proto.Clone(wait).(*tracepb.Span)
	ended.EndTimeUnixNano = end
	g.snapshots(wait, ended, at+g.rng.IntN(10))

	if g.chance(75) {
		g.copies(i, at, end)
	}
	if g.chance(80) {
		reason := []string{"call_exec", "singleflight"}[g.rng.IntN(2)]
		// a span of the run's trace, or of this one that never arrives
		edge := replayWait(2000+g.rng.IntN(3), reason, start, end)
		edge.TraceId = replayRunTraceID
		if g.chance(20) {
			edge = replayWait(2100+g.rng.IntN(3), reason, start, end)
		}
		final.Links = append(final.Links, edge)
	}
}

// copies adds copies, beneath span i, of what the run it waits on did until
// end, as the engine makes them.
func (g *replayGen) copies(i, at int, end uint64) {
	target := enginetel.CopyTarget{
		TraceID:          replayTraceID,
		CallSpanID:       replaySpanID(i),
		SourceCallSpanID: replaySpanID(20_000 + i),
	}
	sources := [][]byte{target.SourceCallSpanID}
	for range 1 + g.rng.IntN(5) {
		id := g.extraID()
		// the run may have begun before the call waited on it
		start := end - uint64(1+g.rng.IntN(20_000))*1_000_000
		source := &tracepb.Span{
			TraceId:           replayRunTraceID,
			SpanId:            replaySpanID(id),
			ParentSpanId:      sources[g.rng.IntN(len(sources))],
			Name:              fmt.Sprintf("run span %d", id),
			StartTimeUnixNano: start,
			EndTimeUnixNano:   start + uint64(1+g.rng.IntN(15_000))*1_000_000,
			Status:            &tracepb.Status{},
		}
		sources = append(sources, source.SpanId)
		switch {
		case g.chance(10):
			// the run waited on another in turn
			source.Name = "waiting on another session"
			source.Attributes = []*commonpb.KeyValue{
				replayFlag(telemetry.UIInternalAttr), replayFlag(telemetryattrs.WaitSessionAttr),
			}
		default:
			if g.chance(10) {
				source.Name = fmt.Sprintf("resume run span %d", id)
			}
			g.attributes(source, 0x2000+g.extra)
		}
		if g.chance(8) {
			source.Attributes = append(source.Attributes, replayFlag(telemetry.CanceledAttr))
		}
		if g.chance(25) {
			source.Status = &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR, Message: "boom"}
		}
		copied := enginetel.CopySpans([]*tracepb.ResourceSpans{{
			ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{source}}},
		}}, target)[0].ScopeSpans[0].Spans[0]
		if g.chance(12) {
			copied = enginetel.EndCopy(copied, end, true)
		}
		running := proto.Clone(copied).(*tracepb.Span)
		running.EndTimeUnixNano = 0
		// a copy can arrive before the span of the wait
		copiedAt := max(0, at-8+g.rng.IntN(30))
		g.snapshots(running, copied, copiedAt)

		if g.chance(30) {
			logs := enginetel.CopyLogs([]*logspb.ResourceLogs{{ScopeLogs: []*logspb.ScopeLogs{{
				Scope: &commonpb.InstrumentationScope{Name: "test"},
				LogRecords: []*logspb.LogRecord{{
					TraceId:      replayRunTraceID,
					SpanId:       source.SpanId,
					TimeUnixNano: start,
					Body:         &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: fmt.Sprintf("run log %d\n", id)}},
				}},
			}}}}, target)
			g.events = append(g.events, replayEvent{at: max(0, copiedAt-4+g.rng.IntN(12)),
				logs: &collogspb.ExportLogsServiceRequest{ResourceLogs: logs}})
		}
	}
	if g.chance(5) {
		limit := enginetel.CopyLimitSpan(target, end)
		g.events = append(g.events, replayEvent{at: at + g.rng.IntN(30), span: limit})
	}
}

// logs adds span i's logs, each a frame of its own.
func (g *replayGen) logs(i, at int) {
	for l := range []int{0, 0, 1, 1, 2, 4}[g.rng.IntN(6)] {
		record := &logspb.LogRecord{
			TraceId:      replayTraceID,
			SpanId:       replaySpanID(i),
			TimeUnixNano: replayBase + uint64(i)*1_000_000 + uint64(l),
			Body:         &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: fmt.Sprintf("log %d.%d\n", i, l)}},
		}
		if i > 1 {
			g.logAttributes(record)
		}
		// routed to whatever produced a digest, not to its span
		if g.chance(8) {
			digest := g.output()
			if len(g.digests) > 0 && g.chance(30) {
				digest = g.digests[g.rng.IntN(len(g.digests))]
			}
			record.SpanId = replaySpanID(1)
			record.Attributes = append(record.Attributes, replayStr(telemetry.DagDigestAttr, digest))
		}
		g.events = append(g.events, replayEvent{at: max(0, at-6+g.rng.IntN(30)), logs: &collogspb.ExportLogsServiceRequest{
			ResourceLogs: []*logspb.ResourceLogs{{ScopeLogs: []*logspb.ScopeLogs{{
				Scope:      &commonpb.InstrumentationScope{Name: "test"},
				LogRecords: []*logspb.LogRecord{record},
			}}}},
		}})
	}
}

func (g *replayGen) logAttributes(record *logspb.LogRecord) {
	if g.chance(20) {
		record.Attributes = append(record.Attributes, replayNum(telemetry.StdioStreamAttr, int64(1+g.rng.IntN(2))))
	}
	if g.chance(5) {
		record.Attributes = append(record.Attributes, replayFlag(telemetry.LogsVerboseAttr))
	}
	if g.chance(4) {
		record.Body = &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{}}
		record.Attributes = append(record.Attributes,
			replayStr(telemetryattrs.ProgressItemAttr, "layer"),
			replayNum(telemetryattrs.ProgressCurrentAttr, 1),
			replayNum(telemetryattrs.ProgressTotalAttr, 2))
	}
}
