package idtui

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/engine/telemetryattrs"
	"github.com/dagger/dagger/util/cleanups"
	telemetry "github.com/dagger/otel-go"
)

// silentSpan is a span of a session fed to a silent frontend.
type silentSpan struct {
	id, parent int
	failed     bool
	// causes are the spans it links to as causes, bare those it links to
	// with no purpose, which counts as a cause link too.
	causes, bare []int
	// output is the digest of what the span produced, as a call's is.
	output string
	// resume is the output of another span it resumes, which the DB links
	// it to as to a cause.
	resume string
}

var silentTraceID = trace.TraceID{1}

func silentSpanContext(id int) trace.SpanContext {
	var sid trace.SpanID
	binary.BigEndian.PutUint64(sid[:], uint64(id))
	return trace.NewSpanContext(trace.SpanContextConfig{TraceID: silentTraceID, SpanID: sid})
}

func silentSpanID(id int) dagui.SpanID {
	return dagui.SpanID{SpanID: silentSpanContext(id).SpanID()}
}

// snapshot is the span as it streams: running, or ended.
func (s silentSpan) snapshot(ended bool) sdktrace.ReadOnlySpan {
	start := time.Unix(100, 0).Add(time.Duration(s.id) * time.Millisecond)
	stub := tracetest.SpanStub{
		Name:        fmt.Sprintf("span %d", s.id),
		SpanContext: silentSpanContext(s.id),
		StartTime:   start,
	}
	if s.parent != 0 {
		stub.Parent = silentSpanContext(s.parent)
	}
	for _, to := range s.causes {
		stub.Links = append(stub.Links, sdktrace.Link{
			SpanContext: silentSpanContext(to),
			Attributes:  []attribute.KeyValue{attribute.String(telemetry.LinkPurposeAttr, telemetry.LinkPurposeCause)},
		})
	}
	for _, to := range s.bare {
		stub.Links = append(stub.Links, sdktrace.Link{SpanContext: silentSpanContext(to)})
	}
	if s.output != "" {
		// a call carries its digest from the start, and names its output
		// once it ended
		stub.Attributes = append(stub.Attributes, attribute.String(telemetry.DagDigestAttr, "xxh3:call-"+s.output))
		if ended {
			stub.Attributes = append(stub.Attributes, attribute.String(telemetry.DagOutputAttr, s.output))
		}
	}
	if s.resume != "" {
		stub.Attributes = append(stub.Attributes, attribute.String(telemetryattrs.UIResumeOutputAttr, s.resume))
	}
	if ended {
		stub.EndTime = start.Add(time.Second)
		if s.failed {
			stub.Status = sdktrace.Status{Code: codes.Error, Description: "boom"}
		}
	}
	return stub.Snapshot()
}

// silentSnapshots lists the snapshots of spans in an order of arrival: each
// span's running one before its ended one.
func silentSnapshots(spans []silentSpan, primary int, order string) []sdktrace.ReadOnlySpan {
	type step struct {
		span  silentSpan
		ended bool
	}
	var steps []step
	both := func(list []silentSpan) {
		for _, s := range list {
			steps = append(steps, step{s, false})
		}
		for _, s := range list {
			steps = append(steps, step{s, true})
		}
	}
	switch order {
	case "forward":
		both(spans)
	case "reverse":
		reversed := make([]silentSpan, len(spans))
		for i, s := range spans {
			reversed[len(spans)-1-i] = s
		}
		both(reversed)
	case "primary last", "creators last":
		var rest, last []silentSpan
		for _, s := range spans {
			if (order == "primary last" && s.id == primary) || (order == "creators last" && s.output != "") {
				last = append(last, s)
			} else {
				rest = append(rest, s)
			}
		}
		both(rest)
		both(last)
	case "shuffled":
		rng := rand.New(rand.NewSource(1))
		pending := make([]int, len(spans))
		for i := range pending {
			pending[i] = i
		}
		sent := make([]int, len(spans))
		for len(pending) > 0 {
			k := rng.Intn(len(pending))
			i := pending[k]
			steps = append(steps, step{spans[i], sent[i] == 1})
			if sent[i]++; sent[i] == 2 {
				pending = append(pending[:k], pending[k+1:]...)
			}
		}
	default:
		panic("unknown order " + order)
	}
	snaps := make([]sdktrace.ReadOnlySpan, len(steps))
	for i, s := range steps {
		snaps[i] = s.span.snapshot(s.ended)
	}
	return snaps
}

// silentBatches lists what the exporter is called with, in an order of
// arrival. "one batch" sends the spans of batch last, running and then
// ended, the ended ones in a single call in the order given.
func silentBatches(spans []silentSpan, primary int, batch []int, order string) [][]sdktrace.ReadOnlySpan {
	chunk := func(snaps []sdktrace.ReadOnlySpan) (batches [][]sdktrace.ReadOnlySpan) {
		for i := 0; i < len(snaps); i += 7 {
			batches = append(batches, snaps[i:min(i+7, len(snaps))])
		}
		return batches
	}
	if order != "one batch" {
		return chunk(silentSnapshots(spans, primary, order))
	}
	var rest []silentSpan
	byID := map[int]silentSpan{}
	for _, s := range spans {
		byID[s.id] = s
		if !slices.Contains(batch, s.id) {
			rest = append(rest, s)
		}
	}
	batches := chunk(silentSnapshots(rest, primary, "forward"))
	var running, ended []sdktrace.ReadOnlySpan
	for _, id := range batch {
		running = append(running, byID[id].snapshot(false))
		ended = append(ended, byID[id].snapshot(true))
	}
	return append(batches, running, ended)
}

func silentLog(span int, body string, attrs ...attribute.KeyValue) sdklog.Record {
	record := frontendTestLogRecord(silentSpanContext(span).SpanID(), attribute.StringValue(body), attrs...)
	record.SetTraceID(silentTraceID)
	return record
}

type silentScenario struct {
	name    string
	spans   []silentSpan
	primary int
	// runErr is what the command's run returns.
	runErr error
	// wantExit is how the command ends: "nil", "exit 1", or an error's text.
	wantExit string
	// wantOut is what it prints, if it isn't the primary span's output.
	wantOut string
	// replay is a trace replayed from its store (`dagger trace`), not a live
	// session: the primary span is the creator of a digest that text arrives
	// for before the span does, wantContains is what it prints too, and
	// everything is retained.
	replay       bool
	wantContains string
	// orderDependent says the exit depends on the order of arrival, as when
	// a span that resumes an output links to the creator of it that
	// arrived last by then: only the two frontends are compared. batch is
	// the spans whose ended snapshots are sent in a single call, last.
	orderDependent bool
	batch          []int
}

// silentSessionSpans is a session's spans: a root, the primary span under
// it, a call the command made with the creator of a digest beneath it, an
// engine-side span elsewhere, and spans beneath those. The spans extra gives
// replace those of their ID, or are added.
func silentSessionSpans(extra ...silentSpan) []silentSpan {
	spans := []silentSpan{
		{id: 1},
		{id: 2, parent: 1},
		{id: 3, parent: 2},
		{id: 4, parent: 3, output: "xxh3:creator"},
		{id: 5, parent: 1},
	}
	parents := []int{5, 3, 4, 5}
	for i := range 60 {
		spans = append(spans, silentSpan{id: 100 + i, parent: parents[i%len(parents)]})
	}
	for _, e := range extra {
		replaced := false
		for i := range spans {
			if spans[i].id == e.id {
				spans[i], replaced = e, true
			}
		}
		if !replaced {
			spans = append(spans, e)
		}
	}
	return spans
}

func silentScenarios() []silentScenario {
	return []silentScenario{
		{
			name:     "passes",
			spans:    silentSessionSpans(),
			primary:  2,
			wantExit: "nil",
		},
		{
			name:     "primary fails itself",
			spans:    silentSessionSpans(silentSpan{id: 2, parent: 1, failed: true}),
			primary:  2,
			wantExit: "exit 1",
		},
		{
			name:     "failure through a cause link",
			spans:    silentSessionSpans(silentSpan{id: 20, parent: 5, failed: true, causes: []int{2}}),
			primary:  2,
			wantExit: "exit 1",
		},
		{
			name:     "failure through a link with no purpose",
			spans:    silentSessionSpans(silentSpan{id: 20, parent: 5, failed: true, bare: []int{2}}),
			primary:  2,
			wantExit: "exit 1",
		},
		{
			name: "failure through a chain of cause links",
			spans: silentSessionSpans(
				silentSpan{id: 20, parent: 5, failed: true, causes: []int{21}},
				silentSpan{id: 21, parent: 3, causes: []int{22}},
				silentSpan{id: 22, parent: 5, bare: []int{2}},
			),
			primary:  2,
			wantExit: "exit 1",
		},
		{
			name: "failure through a chain that stops short of the primary",
			spans: silentSessionSpans(
				silentSpan{id: 20, parent: 5, failed: true, causes: []int{21}},
				silentSpan{id: 21, parent: 3, causes: []int{22}},
				silentSpan{id: 22, parent: 5},
			),
			primary:  2,
			wantExit: "nil",
		},
		{
			name:     "failed spans with no cause link",
			spans:    silentSessionSpans(silentSpan{id: 20, parent: 5, failed: true}, silentSpan{id: 21, parent: 3, failed: true}),
			primary:  2,
			wantExit: "nil",
		},
		{
			name: "failure through a resumed output",
			spans: silentSessionSpans(
				silentSpan{id: 30, parent: 5, output: "xxh3:resumed", causes: []int{2}},
				silentSpan{id: 31, parent: 5, failed: true, resume: "xxh3:resumed"},
			),
			primary:  2,
			wantExit: "exit 1",
		},
		{
			name: "a resumed output whose creator doesn't reach the primary",
			spans: silentSessionSpans(
				silentSpan{id: 30, parent: 5, output: "xxh3:resumed"},
				silentSpan{id: 31, parent: 5, failed: true, resume: "xxh3:resumed"},
			),
			primary:  2,
			wantExit: "nil",
		},
		{
			name:         "the primary span is the creator of a digest",
			spans:        silentSessionSpans(silentSpan{id: 2, parent: 1, output: "xxh3:primary"}),
			primary:      2,
			wantExit:     "nil",
			replay:       true,
			wantContains: "replayed\n",
		},
		{
			// the earlier creator leads to the primary, the later one, deep
			// and with no links, would fold: the failure stops at it if the
			// resumer comes after both
			name: "two creators of a resumed output, the later one with no links",
			spans: silentSessionSpans(
				silentSpan{id: 30, parent: 5, output: "xxh3:resumed", causes: []int{2}},
				silentSpan{id: 31, parent: 101, output: "xxh3:resumed"},
				silentSpan{id: 32, parent: 5, failed: true, resume: "xxh3:resumed"},
			),
			primary:        2,
			orderDependent: true,
			batch:          []int{30, 32, 31},
		},
		{
			name: "two creators of a resumed output, the earlier one with no links",
			spans: silentSessionSpans(
				silentSpan{id: 30, parent: 101, output: "xxh3:resumed"},
				silentSpan{id: 31, parent: 5, output: "xxh3:resumed", causes: []int{2}},
				silentSpan{id: 32, parent: 5, failed: true, resume: "xxh3:resumed"},
			),
			primary:        2,
			orderDependent: true,
			batch:          []int{30, 32, 31},
		},
		{
			name: "three creators of a resumed output",
			spans: silentSessionSpans(
				silentSpan{id: 30, parent: 5, output: "xxh3:resumed", causes: []int{2}},
				silentSpan{id: 31, parent: 101, output: "xxh3:resumed"},
				silentSpan{id: 32, parent: 5, output: "xxh3:resumed", bare: []int{2}},
				silentSpan{id: 33, parent: 5, failed: true, resume: "xxh3:resumed"},
				silentSpan{id: 34, parent: 102, failed: true, resume: "xxh3:resumed"},
			),
			primary:        2,
			orderDependent: true,
			batch:          []int{30, 33, 31, 34, 32},
		},
		{
			name:     "the command's error",
			spans:    silentSessionSpans(),
			primary:  2,
			runErr:   errors.New("command failed"),
			wantExit: "command failed",
		},
		{
			name:     "a quiet error",
			spans:    silentSessionSpans(),
			primary:  2,
			runErr:   quietTestError{},
			wantExit: "exit 1",
			wantOut:  "clean message\n",
		},
	}
}

// run feeds the scenario's session to fe in an order of arrival, and
// returns what it printed and how it ended.
func (sc silentScenario) run(t *testing.T, fe *frontendPlain, out *strings.Builder, order string) (printed, exit string) {
	t.Helper()
	t.Cleanup(fe.ticker.Stop)
	ctx := context.Background()
	err := fe.Run(ctx, dagui.FrontendOpts{Silent: true}, func(ctx context.Context) (cleanups.CleanupF, error) {
		fe.SetPrimary(silentSpanID(sc.primary))
		export := func(records ...sdklog.Record) {
			require.NoError(t, fe.LogExporter().Export(ctx, records))
		}
		stderr := attribute.Int(telemetry.StdioStreamAttr, 2)
		export(silentLog(sc.primary, "starting\n", stderr))
		if sc.replay {
			export(
				silentLog(3, "replayed\n", stderr, attribute.String(telemetry.DagDigestAttr, "xxh3:primary")),
				silentLog(3, "stranger\n", stderr, attribute.String(telemetry.DagDigestAttr, "xxh3:stranger")),
			)
		}
		for i, batch := range silentBatches(sc.spans, sc.primary, sc.batch, order) {
			require.NoError(t, fe.SpanExporter().ExportSpans(ctx, batch))
			if i == 2 {
				export(
					// another span's output, and the creator's, routed by digest
					silentLog(3, "elsewhere\n", stderr),
					silentLog(5, "parked\n", stderr, attribute.String(telemetry.DagDigestAttr, "xxh3:creator")),
					silentLog(sc.primary, "working\n"),
				)
			}
		}
		export(silentLog(sc.primary, "done\n", stderr))
		return nil, sc.runErr
	})
	switch exitErr := (ExitError{}); {
	case err == nil:
		exit = "nil"
	case errors.As(err, &exitErr):
		exit = fmt.Sprintf("exit %d", exitErr.Code())
	default:
		exit = err.Error()
	}
	return out.String(), exit
}

// A silent frontend prints what a plain one does, and ends the command the
// same way, whatever order the spans arrive in: once it is told the session
// is a live one, its DB keeps the spans a failure travels through to the
// primary, and nothing else; for a trace replayed from its store, which it is
// not told of, it keeps everything.
func TestSilentMatchesFullPlain(t *testing.T) {
	for _, live := range []bool{true, false} {
		for _, sc := range silentScenarios() {
			if live && sc.replay {
				// the primary span of a live session is no creator of a digest
				continue
			}
			orders := []string{"forward", "reverse", "shuffled", "primary last", "creators last"}
			if sc.batch != nil {
				orders = append(orders, "one batch")
			}
			for _, order := range orders {
				mode := "replayed"
				if live {
					mode = "live"
				}
				t.Run(mode+"/"+sc.name+"/"+order, func(t *testing.T) {
					var fullOut, silentOut strings.Builder
					full := NewPlain(&fullOut).(*frontendPlain)
					silent := NewSilent(&silentOut, true).(*frontendSilent)
					require.NotNil(t, silent.db.Fold(), "the silent frontend's DB folds")
					require.Nil(t, full.db.Fold())
					if live {
						silent.SetSpanQuery(dagui.TraceID{TraceID: silentTraceID}, nil)
					}

					fullPrinted, fullExit := sc.run(t, full, &fullOut, order)
					silentPrinted, silentExit := sc.run(t, silent.frontendPlain, &silentOut, order)

					// what the scenario says happens, of a plain frontend first
					if !sc.orderDependent {
						require.Equal(t, sc.wantExit, fullExit)
					}
					if sc.wantContains != "" {
						require.Contains(t, fullPrinted, sc.wantContains)
						require.NotContains(t, fullPrinted, "stranger")
					} else {
						wantPrinted := sc.wantOut
						if wantPrinted == "" {
							wantPrinted = "starting\nworking\ndone\n"
						}
						require.Equal(t, wantPrinted, fullPrinted)
					}
					// and the silent frontend does the same
					require.Equal(t, fullExit, silentExit)
					require.Equal(t, fullPrinted, silentPrinted)
					// having folded, or not
					stats := silent.db.Fold().Stats()
					if live {
						require.Less(t, stats.Retained, stats.Spans)
					} else {
						require.Equal(t, stats.Spans, stats.Retained)
					}
				})
			}
		}
	}
}

// A silent frontend holds a stub of the spans it receives, and in full only
// those a failure may travel through to the primary span, and the spans
// folding keeps whatever the policy (the trace's roots, the primary span and
// their children, the ancestors of what is retained).
func TestSilentFolds(t *testing.T) {
	const groups, perGroup = 10, 500
	spans := []silentSpan{
		{id: 1},
		{id: 2, parent: 1},
		{id: 3, parent: 1},
	}
	for g := range groups {
		spans = append(spans, silentSpan{id: 10 + g, parent: 3})
		for i := range perGroup {
			spans = append(spans, silentSpan{id: 1000 + g*perGroup + i, parent: 10 + g})
		}
	}
	// four spans with cause links, in the first group
	for i := range 4 {
		spans = append(spans, silentSpan{id: 100000 + i, parent: 10, causes: []int{2}})
	}
	feed := func(t *testing.T, fe *frontendPlain) {
		t.Helper()
		t.Cleanup(fe.ticker.Stop)
		ctx := context.Background()
		fe.SetPrimary(silentSpanID(2))
		snaps := silentSnapshots(spans, 2, "forward")
		for i := 0; i < len(snaps); i += 512 {
			require.NoError(t, fe.SpanExporter().ExportSpans(ctx, snaps[i:min(i+512, len(snaps))]))
		}
		require.NoError(t, fe.LogExporter().Export(ctx, []sdklog.Record{
			silentLog(1000, "a span's output\n"),
			silentLog(5000, "another's\n", attribute.String(telemetry.DagDigestAttr, "xxh3:nobody")),
		}))
	}

	t.Run("plain frontend, for contrast", func(t *testing.T) {
		fe := NewPlain(&strings.Builder{}).(*frontendPlain)
		feed(t, fe)
		require.Len(t, fe.db.Spans.Order, len(spans))
		require.Len(t, fe.data, len(spans))
	})

	t.Run("silent frontend", func(t *testing.T) {
		silent := NewSilent(&strings.Builder{}, true).(*frontendSilent)
		silent.SetSpanQuery(dagui.TraceID{TraceID: silentTraceID}, nil)
		fe := silent.frontendPlain
		feed(t, fe)
		stats := fe.db.Fold().Stats()
		require.Equal(t, len(spans), stats.Spans, "every span is received")
		// the root, the primary span, span 3 (a child of the root), group 10
		// (the ancestor of what has cause links) and the four with them
		require.Equal(t, 3+1+4, stats.Retained)
		require.Len(t, fe.db.Spans.Order, stats.Retained)
		require.Empty(t, fe.data, "nothing is kept to print per span")
		require.Empty(t, fe.testLogs)
	})

	t.Run("a silent frontend keeps every span until it's told the live trace", func(t *testing.T) {
		silent := NewSilent(&strings.Builder{}, true).(*frontendSilent)
		fe := silent.frontendPlain
		feed(t, fe)
		stats := fe.db.Fold().Stats()
		require.Equal(t, len(spans), stats.Retained)
		require.Len(t, fe.db.Spans.Order, len(spans))
		require.False(t, fe.db.PrimaryLogsOnly)
		require.Empty(t, fe.data, "and still nothing to print per span")
	})

	t.Run("and of no other trace", func(t *testing.T) {
		silent := NewSilent(&strings.Builder{}, true).(*frontendSilent)
		silent.SetSpanQuery(dagui.TraceID{TraceID: trace.TraceID{2}}, nil)
		feed(t, silent.frontendPlain)
		require.Len(t, silent.db.Spans.Order, len(spans))
	})

	t.Run("a silent frontend that draws the spans keeps every one, and no printing data", func(t *testing.T) {
		silent := NewSilent(&strings.Builder{}, false).(*frontendSilent)
		silent.SetSpanQuery(dagui.TraceID{TraceID: silentTraceID}, nil)
		fe := silent.frontendPlain
		require.Nil(t, fe.db.Fold())
		feed(t, fe)
		require.Len(t, fe.db.Spans.Order, len(spans))
		require.True(t, fe.db.PrimaryLogsOnly)
		require.Empty(t, fe.data)
		require.Empty(t, fe.testLogs)
	})

	t.Run("NoFoldEnv keeps every span, and still no printing data", func(t *testing.T) {
		t.Setenv(NoFoldEnv, "1")
		silent := NewSilent(&strings.Builder{}, true).(*frontendSilent)
		silent.SetSpanQuery(dagui.TraceID{TraceID: silentTraceID}, nil)
		fe := silent.frontendPlain
		require.Nil(t, fe.db.Fold())
		feed(t, fe)
		require.Len(t, fe.db.Spans.Order, len(spans))
		require.Empty(t, fe.data)
	})
}
