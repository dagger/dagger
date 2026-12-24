package schema

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	enginetel "github.com/dagger/dagger/engine/telemetry"
	"github.com/dagger/dagger/engine/telemetryattrs"
	telemetry "github.com/dagger/otel-go"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// compactionTrace records what the engine's live span processor exports: a
// snapshot of each span as it started, then the finished span.
type compactionTrace struct {
	tp   *sdktrace.TracerProvider
	live sdktrace.SpanProcessor
	exp  *tracetest.InMemoryExporter

	// afterReply runs once the summary has arrived, before it is recorded,
	// with the context of its request.
	afterReply func(context.Context)
	mu         sync.Mutex
	replies    map[trace.SpanID]context.Context
}

type compactionSpan struct {
	start, end map[string]any
	status     sdktrace.Status
}

func traceCompactions(t *testing.T, ctx context.Context) (context.Context, *compactionTrace) {
	t.Helper()
	ct := &compactionTrace{exp: tracetest.NewInMemoryExporter(), replies: map[trace.SpanID]context.Context{}}
	ct.live = enginetel.NewLargeQueueLiveSpanProcessor(ct.exp)
	ct.tp = sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(ct.live), sdktrace.WithSpanProcessor(ct))
	t.Cleanup(func() { require.NoError(t, ct.tp.Shutdown(context.Background())) })
	ctx, root := ct.tp.Tracer("test").Start(ctx, "test")
	t.Cleanup(func() { root.End() })
	return ctx, ct
}

func (ct *compactionTrace) OnStart(ctx context.Context, span sdktrace.ReadWriteSpan) {
	if span.Name() == "compact LLM history" {
		// Both exports of a quick span could land in one batch, which keeps
		// only the last.
		_ = ct.live.ForceFlush(context.Background())
	}
	parent, ok := trace.SpanFromContext(ctx).(sdktrace.ReadOnlySpan)
	if ok && span.Name() == "LLM response" && parent.Name() == "compact LLM history" {
		ct.mu.Lock()
		ct.replies[span.SpanContext().SpanID()] = ctx
		ct.mu.Unlock()
	}
}

func (ct *compactionTrace) OnEnd(span sdktrace.ReadOnlySpan) {
	ct.mu.Lock()
	ctx := ct.replies[span.SpanContext().SpanID()]
	ct.mu.Unlock()
	if ctx != nil && ct.afterReply != nil {
		ct.afterReply(ctx)
	}
}

func (*compactionTrace) Shutdown(context.Context) error   { return nil }
func (*compactionTrace) ForceFlush(context.Context) error { return nil }

// finished waits for n compactions, and requires that there are no more.
func (ct *compactionTrace) finished(t *testing.T, n int) []compactionSpan {
	t.Helper()
	var spans []compactionSpan
	require.Eventually(t, func() bool {
		if err := ct.tp.ForceFlush(context.Background()); err != nil {
			return false
		}
		index := map[trace.SpanID]int{}
		ended := 0
		spans = nil
		for _, stub := range ct.exp.GetSpans() {
			if stub.Name != "compact LLM history" {
				continue
			}
			attrs := map[string]any{}
			for _, attr := range stub.Attributes {
				attrs[string(attr.Key)] = attr.Value.AsInterface()
			}
			id := stub.SpanContext.SpanID()
			if stub.EndTime.IsZero() {
				index[id] = len(spans)
				spans = append(spans, compactionSpan{start: attrs})
				continue
			}
			i, live := index[id]
			if !live {
				return false // not exported at start
			}
			spans[i].end, spans[i].status = attrs, stub.Status
			ended++
		}
		return ended >= n && ended == len(spans)
	}, 5*time.Second, time.Millisecond)
	require.Len(t, spans, n)
	return spans
}

// check requires exactly these attributes, so nothing else can leak into them.
func (span compactionSpan) check(t *testing.T, mode, outcome string, agent *core.Agent) {
	t.Helper()
	want := map[string]any{
		telemetry.UIEncapsulateAttr:            true,
		telemetryattrs.LLMCompactionAttr:       true,
		telemetryattrs.LLMCompactionModeAttr:   mode,
		telemetryattrs.LLMCompactionBeforeAttr: span.start[telemetryattrs.LLMCompactionBeforeAttr],
	}
	require.Positive(t, want[telemetryattrs.LLMCompactionBeforeAttr])
	if mode == "auto" {
		want[telemetryattrs.LLMCompactionThresholdAttr] = int64(1000)
		require.GreaterOrEqual(t, want[telemetryattrs.LLMCompactionBeforeAttr], int64(1000))
	}
	if agent != nil {
		want[telemetryattrs.GenAIAgentIDAttr] = agent.Handle
		want[telemetryattrs.GenAIAgentNameAttr] = agent.Name
	}
	require.Equal(t, want, span.start)
	want[telemetryattrs.LLMCompactionOutcomeAttr] = outcome
	if outcome == "applied" {
		after := span.end[telemetryattrs.LLMCompactionAfterAttr]
		require.Positive(t, after)
		require.Less(t, after, want[telemetryattrs.LLMCompactionBeforeAttr])
		want[telemetryattrs.LLMCompactionAfterAttr] = after
	}
	require.Equal(t, want, span.end)
	if outcome == "failed" || outcome == "cancelled" {
		require.Equal(t, codes.Error, span.status.Code)
	}
}

func waitCanceled(ctx context.Context) {
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
	}
}

func TestAutoCompactionTelemetry(t *testing.T) {
	handoff := func(w http.ResponseWriter) { compactionReply(w, "secret handoff", "") }
	for _, tc := range []struct {
		name      string
		reply     func(http.ResponseWriter)
		interrupt string // "request" or "reply"
		outcome   string
		requests  int
		charged   int // tokens for the handoff
	}{
		{name: "applied", reply: handoff, outcome: "applied", requests: 4, charged: 999},
		{name: "not smaller", reply: func(w http.ResponseWriter) { compactionReply(w, strings.Repeat("x", 5000), "") }, outcome: "discarded", requests: 4, charged: 999},
		{name: "rejected", reply: func(w http.ResponseWriter) { http.Error(w, "no", http.StatusBadRequest) }, outcome: "failed", requests: 3},
		{name: "truncated", reply: providerReply{text: "secret", input: 998, output: 4096, stop: "max_tokens"}.write, outcome: "discarded", requests: 4, charged: 998 + 4096},
		{name: "interrupted request", interrupt: "request", outcome: "cancelled", requests: 3},
		// The loop commits what the step returned, so the summary counts.
		{name: "interrupted after reply", reply: handoff, interrupt: "reply", outcome: "applied", requests: 3, charged: 999},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rt *core.AgentRuntime
			config, env, requests := compactionProvider(t, func(n int, w http.ResponseWriter, r *http.Request) {
				switch n {
				case 1, 2:
					compactionReply(w, "", "tool-"+strings.Repeat("i", n))
				case 3:
					if tc.interrupt == "request" {
						if err := rt.Interrupt(); err != nil {
							t.Error(err)
						}
						waitCanceled(r.Context())
						return
					}
					tc.reply(w)
				default:
					compactionReply(w, "done", "")
				}
			})
			ctx, srv, agents, _ := compactionSession(t, config, env)
			ctx, spans := traceCompactions(t, ctx)
			if tc.interrupt == "reply" {
				spans.afterReply = func(ctx context.Context) {
					if err := rt.Interrupt(); err != nil {
						t.Error(err)
					}
					waitCanceled(ctx)
				}
			}
			var base dagql.ObjectResult[*core.LLM]
			require.NoError(t, srv.Select(ctx, srv.Root(), &base, compactionSeed()...))
			agent, err := spawnIdentityAgent(ctx, srv, base, dagql.NamedInput{Name: "name", Value: dagql.Opt(dagql.String("worker"))})
			require.NoError(t, err)
			rt, err = agents.Require(ctx, agent)
			require.NoError(t, err)
			_, err = agents.Send(ctx, agent, "secret request", "")
			require.NoError(t, err)

			spans.finished(t, 1)[0].check(t, "auto", tc.outcome, agent.Self())
			want := core.AgentStateIdle
			switch {
			case tc.interrupt != "":
				want = core.AgentStatePaused
			case tc.outcome == "failed":
				want = core.AgentStateFailed
			}
			require.Eventually(t, func() bool { return rt.State() == want }, 5*time.Second, time.Millisecond)
			require.Len(t, requests(), tc.requests)
			spans.finished(t, 1) // the task request adds none
			conversation := rt.Snapshot().Self()
			require.Equal(t, tc.outcome == "applied", conversation.Messages[1].Role == core.LLMMessageRoleSummary)
			usage, err := conversation.TokenUsage(ctx, srv)
			require.NoError(t, err)
			tasks := 2
			if tc.requests == 4 {
				tasks++
			}
			require.EqualValues(t, tasks*999+tc.charged, usage.TotalTokens)
		})
	}
}

func TestManualCompactionTelemetry(t *testing.T) {
	handoff := func(w http.ResponseWriter) { compactionReply(w, "secret handoff", "") }
	for _, tc := range []struct {
		name    string
		reply   func(http.ResponseWriter)
		stop    string // "request" or "reply" to cancel then, "close" to end the session after the reply
		outcome string
		charged int
	}{
		{name: "applied", reply: handoff, outcome: "applied", charged: 999},
		{name: "unusable", reply: func(w http.ResponseWriter) { compactionReply(w, "", "not-run") }, outcome: "discarded", charged: 999},
		{name: "truncated", reply: providerReply{text: "secret", input: 998, output: 4096, stop: "max_tokens"}.write, outcome: "discarded", charged: 998 + 4096},
		{name: "rejected", reply: func(w http.ResponseWriter) { http.Error(w, "no", http.StatusBadRequest) }, outcome: "failed"},
		{name: "canceled request", stop: "request", outcome: "cancelled"},
		// Generated and charged, but never the agent's conversation.
		{name: "canceled after reply", reply: handoff, stop: "reply", outcome: "cancelled", charged: 999},
		{name: "edit refused", reply: handoff, stop: "close", outcome: "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cancel context.CancelFunc
			config, env, requests := compactionProvider(t, func(n int, w http.ResponseWriter, r *http.Request) {
				switch {
				case n == 1:
					compactionReply(w, "answer", "")
				case tc.stop == "request":
					cancel()
					waitCanceled(r.Context())
				default:
					tc.reply(w)
				}
			})
			ctx, srv, agents, _ := compactionSession(t, config, env)
			ctx, spans := traceCompactions(t, ctx)
			var base dagql.ObjectResult[*core.LLM]
			require.NoError(t, srv.Select(ctx, srv.Root(), &base, compactionSeed()...))
			chief, err := spawnIdentityAgent(ctx, srv, base, dagql.NamedInput{Name: "name", Value: dagql.Opt(dagql.String("chief"))})
			require.NoError(t, err)
			worker, err := spawnIdentityAgent(ctx, srv, base, dagql.NamedInput{Name: "name", Value: dagql.Opt(dagql.String("worker"))})
			require.NoError(t, err)
			rt, err := agents.Require(ctx, worker)
			require.NoError(t, err)
			msg, err := agents.Send(ctx, worker, "secret request", "")
			require.NoError(t, err)
			_, err = agents.MessageResponse(ctx, msg)
			require.NoError(t, err)
			before, err := rt.Snapshot().Self().ContextTokens(ctx, srv)
			require.NoError(t, err)
			spans.finished(t, 0)

			switch tc.stop {
			case "reply":
				spans.afterReply = func(ctx context.Context) {
					cancel()
					waitCanceled(ctx)
				}
			case "close":
				spans.afterReply = func(context.Context) {
					if err := agents.KillAll(context.Background(), errors.New("session closed")); err != nil {
						t.Error(err)
					}
				}
			}
			// One agent compacts another: the span names whose conversation
			// it is, not who asked.
			callCtx, cancelCall := context.WithCancel(core.AgentToContext(ctx, chief))
			defer cancelCall()
			cancel = cancelCall
			var id core.AgentID
			err = srv.Select(callCtx, worker, &id, dagql.Selector{Field: "compact"})
			require.Equal(t, tc.outcome == "applied", err == nil, err)

			span := spans.finished(t, 1)[0]
			span.check(t, "manual", tc.outcome, worker.Self())
			require.EqualValues(t, before, span.start[telemetryattrs.LLMCompactionBeforeAttr])
			require.Len(t, requests(), 2)
			conversation := rt.Snapshot().Self()
			require.Equal(t, tc.outcome == "applied", conversation.Messages[1].Role == core.LLMMessageRoleSummary)
			usage, err := conversation.TokenUsage(ctx, srv)
			require.NoError(t, err)
			require.EqualValues(t, 999+tc.charged, usage.TotalTokens)
			if tc.outcome != "applied" {
				return
			}
			after, err := conversation.ContextTokens(ctx, srv)
			require.NoError(t, err)
			require.EqualValues(t, after, span.end[telemetryattrs.LLMCompactionAfterAttr])
			// Nothing left to summarize.
			require.NoError(t, srv.Select(ctx, worker, &id, dagql.Selector{Field: "compact"}))
			spans.finished(t, 1)
		})
	}
}

// A standalone conversation has no agent, even when an agent's tool runs it.
func TestStandaloneCompactionTelemetry(t *testing.T) {
	config, env, _ := compactionProvider(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
		compactionReply(w, "secret handoff", "")
	})
	ctx, srv, _, _ := compactionSession(t, config, env)
	ctx, spans := traceCompactions(t, ctx)
	var base, llm, result dagql.ObjectResult[*core.LLM]
	require.NoError(t, srv.Select(ctx, srv.Root(), &base, compactionSeed()...))
	caller, err := spawnIdentityAgent(ctx, srv, base)
	require.NoError(t, err)
	ctx = core.AgentToContext(ctx, caller)
	threshold := func(tokens int) dagql.Selector {
		return dagql.Selector{Field: "withAutoCompaction", Args: []dagql.NamedInput{
			{Name: "enabled", Value: dagql.Boolean(true)}, {Name: "threshold", Value: dagql.Opt(dagql.Int(tokens))},
		}}
	}
	step := dagql.Selector{Field: "step"}
	require.NoError(t, srv.Select(ctx, base, &llm, promptSelector("first"+strings.Repeat(" detail", 100)), step, promptSelector("second")))
	require.NoError(t, srv.Select(ctx, llm, &result, threshold(100_000), step))
	require.NoError(t, srv.Select(ctx, llm, &result, dagql.Selector{Field: "withCompaction", Args: []dagql.NamedInput{{Name: "summary", Value: dagql.String("supplied")}}}))
	spans.finished(t, 0) // below the threshold, and nothing generated

	require.NoError(t, srv.Select(ctx, llm, &result, step))
	require.NoError(t, srv.Select(ctx, llm, &result, dagql.Selector{Field: "loop"}))
	require.NoError(t, srv.Select(ctx, llm, &result, dagql.Selector{Field: "compact"}))
	got := spans.finished(t, 3)
	got[0].check(t, "auto", "applied", nil)
	got[1].check(t, "auto", "applied", nil)
	got[2].check(t, "manual", "applied", nil)

	// Canceled between the summary and the task request: no one gets it.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	spans.afterReply = func(ctx context.Context) {
		cancel()
		waitCanceled(ctx)
	}
	require.Error(t, srv.Select(ctx, llm, &result, threshold(1000), promptSelector("third"), step))
	spans.finished(t, 4)[3].check(t, "auto", "cancelled", nil)
}
