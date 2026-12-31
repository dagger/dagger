package idtui

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/util/cleanups"
)

func plainTestSpan(id, parent int, name string, start, end time.Time) sdktrace.ReadOnlySpan {
	spanID := func(i int) trace.SpanID {
		var sid trace.SpanID
		binary.BigEndian.PutUint64(sid[:], uint64(i))
		return sid
	}
	traceID := trace.TraceID{1}
	stub := tracetest.SpanStub{
		Name:        name,
		SpanContext: trace.NewSpanContext(trace.SpanContextConfig{TraceID: traceID, SpanID: spanID(id)}),
		StartTime:   start,
		EndTime:     end,
	}
	if parent != 0 {
		stub.Parent = trace.NewSpanContext(trace.SpanContextConfig{TraceID: traceID, SpanID: spanID(parent)})
	}
	return stub.Snapshot()
}

// A frame with no new telemetry prints nothing, so it must cost next to
// nothing: a session holding a large trace renders 20 frames a second for as
// long as it waits, and each used to walk every span.
func TestPlainIdleFramesDontWalkSpans(t *testing.T) {
	const n = 20_000
	start := time.Unix(100, 0)
	spans := []sdktrace.ReadOnlySpan{plainTestSpan(1, 0, "root", start, time.Time{})}
	for i := 2; i <= n; i++ {
		at := start.Add(time.Duration(i) * time.Millisecond)
		spans = append(spans, plainTestSpan(i, 1+i/100, fmt.Sprintf("span %d", i), at, at.Add(time.Millisecond)))
	}
	fe := NewPlain(io.Discard).(*frontendPlain)
	t.Cleanup(fe.ticker.Stop)
	fe.FrontendOpts.Verbosity = dagui.ShowCompletedVerbosity
	require.NoError(t, fe.SpanExporter().ExportSpans(context.Background(), spans))

	// The first frame walks and prints everything.
	began := time.Now()
	fe.render()
	full := time.Since(began)

	fastIdle := time.Duration(math.MaxInt64)
	for range 5 {
		began = time.Now()
		for range 100 {
			fe.render()
		}
		fastIdle = min(fastIdle, time.Since(began))
	}
	// Walking made each idle frame cost most of a full frame.
	require.Less(t, fastIdle, full, "100 idle frames over %d spans took %s; one full frame took %s", n, fastIdle, full)
}

// A span held back in one frame, because another span's context held the
// output, prints on a later frame with no new telemetry to prompt it.
func TestPlainHeldSpanPrintsOnALaterFrame(t *testing.T) {
	var out strings.Builder
	fe := NewPlain(&out).(*frontendPlain)
	t.Cleanup(fe.ticker.Stop)
	fe.FrontendOpts.Verbosity = dagui.ShowCompletedVerbosity
	start := time.Unix(100, 0)
	// Two unrelated running spans: printing the first takes the output for
	// its context, which holds the second back for the rest of the frame.
	require.NoError(t, fe.SpanExporter().ExportSpans(context.Background(), []sdktrace.ReadOnlySpan{
		plainTestSpan(1, 0, "first", start, time.Time{}),
		plainTestSpan(2, 0, "second", start.Add(time.Second), time.Time{}),
	}))
	fe.render()
	require.Contains(t, out.String(), "first")
	require.NotContains(t, out.String(), "second", "held back by first's context")

	fe.render()
	require.Contains(t, out.String(), "second", "printed on the next frame")
}

// A virtual log, such as the Cloud trace URL, prints on the next frame, with
// no telemetry after it to prompt that frame.
func TestPlainVirtualLogPrintsOnNextFrame(t *testing.T) {
	var out strings.Builder
	fe := NewPlain(&out).(*frontendPlain)
	t.Cleanup(fe.ticker.Stop)
	fe.FrontendOpts.Verbosity = dagui.ShowCompletedVerbosity
	span := plainTestSpan(1, 0, "connect", time.Unix(100, 0), time.Time{})
	require.NoError(t, fe.SpanExporter().ExportSpans(context.Background(), []sdktrace.ReadOnlySpan{span}))
	fe.render()
	require.Contains(t, out.String(), "connect")

	ctx := trace.ContextWithSpanContext(context.Background(), span.SpanContext())
	fe.SetCloudURL(ctx, "https://dagger.cloud/traces/example", "", true)
	fe.render()
	require.Contains(t, out.String(), "https://dagger.cloud/traces/example")
}

// stallingWriter takes stall over its first write, and notes when that ended
// and when a write first holds then.
type stallingWriter struct {
	stall        time.Duration
	then         string
	stalled, saw time.Time
	first, next  chan struct{}
}

func (w *stallingWriter) Write(p []byte) (int, error) {
	switch {
	case w.stalled.IsZero():
		close(w.first)
		time.Sleep(w.stall)
		w.stalled = time.Now()
	case w.saw.IsZero() && strings.Contains(string(p), w.then):
		w.saw = time.Now()
		close(w.next)
	}
	return len(p), nil
}

// A render that takes a while leaves the reader of telemetry, and the build,
// nine times as long before the next one: rendering again at once, a view that
// takes seconds would let the reader in for one batch at a time, and keep a
// core busy.
func TestPlainSlowRenderLeavesTheReaderItsTurn(t *testing.T) {
	const slow = 40 * time.Millisecond
	out := &stallingWriter{stall: slow, then: "later", first: make(chan struct{}), next: make(chan struct{})}
	fe := NewPlain(out).(*frontendPlain)
	t.Cleanup(fe.ticker.Stop)
	start := time.Unix(100, 0)
	err := fe.Run(t.Context(), dagui.FrontendOpts{Verbosity: dagui.ShowCompletedVerbosity}, func(ctx context.Context) (cleanups.CleanupF, error) {
		export := func(span sdktrace.ReadOnlySpan) error {
			return fe.SpanExporter().ExportSpans(ctx, []sdktrace.ReadOnlySpan{span})
		}
		if err := export(plainTestSpan(1, 0, "sooner", start, start.Add(time.Second))); err != nil {
			return nil, err
		}
		wait := func(rendered chan struct{}) error {
			select {
			case <-rendered:
				return nil
			case <-time.After(10 * time.Second):
				return errors.New("a frame never rendered")
			}
		}
		if err := wait(out.first); err != nil {
			return nil, err
		}
		// taken in as soon as the slow render ends
		if err := export(plainTestSpan(2, 0, "later", start.Add(time.Second), start.Add(2*time.Second))); err != nil {
			return nil, err
		}
		// printed by a frame: the final render hasn't begun
		return nil, wait(out.next)
	})
	require.NoError(t, err)
	require.GreaterOrEqual(t, out.saw.Sub(out.stalled), 9*slow)
}

// However long a render takes, the next one follows within seconds.
func TestPlainPauseIsBounded(t *testing.T) {
	require.Equal(t, 90*time.Millisecond, plainPause(10*time.Millisecond))
	require.Equal(t, 2*time.Second, plainPause(time.Minute))
	require.Less(t, plainPause(time.Millisecond), plainFrame, "a quick render doesn't hold back the next frame")
}

// Only a render's own work makes it slow: one that waited for telemetry to be
// taken in isn't paced as if it had taken that long itself.
func TestPlainRenderDoesNotTimeItsWaitForTheLock(t *testing.T) {
	const held = 200 * time.Millisecond
	fe := NewPlain(io.Discard).(*frontendPlain)
	t.Cleanup(fe.ticker.Stop)
	require.NoError(t, fe.SpanExporter().ExportSpans(t.Context(), []sdktrace.ReadOnlySpan{
		plainTestSpan(1, 0, "span", time.Unix(100, 0), time.Unix(101, 0)),
	}))
	fe.mu.Lock()
	go func() {
		time.Sleep(held)
		fe.mu.Unlock()
	}()
	require.Less(t, fe.render(), held)
}
