package core

import (
	"context"
	"fmt"
	"testing"

	telemetry "github.com/dagger/otel-go"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
)

func TestAroundFuncMarksTrivialFieldsInternal(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := trace.NewTracerProvider(
		trace.WithSampler(trace.AlwaysSample()),
		trace.WithSpanProcessor(recorder),
	)
	ctx, root := provider.Tracer("test").Start(context.Background(), "root")
	defer root.End()

	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = dagql.ContextWithCache(ctx, cache)
	ctx = dagql.ContextWithTrivialField(ctx)

	req := &dagql.CallRequest{
		ResultCall:       testResultCall("value", dagql.String(""), nil),
		ReceiverTypeName: "Value",
	}
	_, done := AroundFunc(ctx, req)
	var callErr error
	done(nil, false, &callErr)

	spans := recorder.Ended()
	require.Len(t, spans, 1)
	require.True(t, otelprofAttrBool(spans[0], telemetry.UIInternalAttr))
}

func TestAroundFuncDeduplicatesUncachedScalarGetters(t *testing.T) {
	for _, tc := range []struct {
		field string
		spans int
	}{
		{field: "name", spans: 1},
		{field: "read", spans: 3},
	} {
		t.Run(tc.field, func(t *testing.T) {
			recorder := tracetest.NewSpanRecorder()
			provider := trace.NewTracerProvider(
				trace.WithSampler(trace.AlwaysSample()),
				trace.WithSpanProcessor(recorder),
			)
			ctx, root := provider.Tracer("test").Start(t.Context(), "root")
			defer func() {
				root.End()
				require.NoError(t, provider.Shutdown(context.Background()))
			}()
			ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{
				ClientID: "getter-test", SessionID: "getter-test",
			})
			cache, err := dagql.NewCache(ctx, "", nil, nil)
			require.NoError(t, err)
			ctx = dagql.ContextWithCache(ctx, cache)
			defer func() {
				require.NoError(t, cache.ReleaseSession(ctx, "getter-test"))
				require.NoError(t, cache.Close(ctx))
			}()
			ctx = ContextWithQuery(ctx, &Query{Server: &payloadRoutingTestServer{
				mockServer:   &mockServer{},
				payloadStore: &testSeenKeys{},
				spanStore:    &testSpanSeenKeys{},
			}})
			srv, err := dagql.NewServer(ctx, &Query{})
			require.NoError(t, err)
			dagql.Fields[EnvVariable]{
				dagql.Func("read", func(context.Context, EnvVariable, struct{}) (dagql.String, error) {
					return "example", nil
				}).DoNotCache("Read current state"),
			}.Install(srv)
			dagql.Fields[*Query]{
				dagql.Func("envVariable", func(context.Context, *Query, struct{}) (EnvVariable, error) {
					return EnvVariable{Name: "example"}, nil
				}),
			}.Install(srv)
			ctx = dagql.ContextWithServer(ctx, srv)
			var item dagql.ObjectResult[EnvVariable]
			err = srv.Select(ctx, srv.Root(), &item, dagql.Selector{Field: "envVariable"})
			require.NoError(t, err)
			srv.Around(AroundFunc)
			read := func(ctx context.Context) {
				for range 3 {
					res, err := item.Select(ctx, srv, dagql.Selector{Field: tc.field})
					require.NoError(t, err)
					require.Equal(t, dagql.String("example"), res.Unwrap())
					require.False(t, res.HitCache())
				}
			}
			spanCount := func() int {
				count := 0
				for _, span := range recorder.Ended() {
					if span.Name() == "EnvVariable."+tc.field {
						count++
					}
				}
				return count
			}
			read(ctx)
			require.Equal(t, tc.spans, spanCount())
			read(dagql.WithRepeatedTelemetry(ctx))
			require.Equal(t, 2*tc.spans, spanCount())
		})
	}
}

func TestSocketServerStopSpan(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := trace.NewTracerProvider(trace.WithSpanProcessor(recorder))
	for _, cause := range []error{errSocketServerStopped, errSocketListenerLost} {
		ctx, cancel := context.WithCancelCause(t.Context())
		ctx, span := provider.Tracer("test").Start(ctx, "web.serve")
		cancel(cause)
		err := context.Cause(ctx)
		EndCallSpan(ctx, span, &err)
		require.ErrorIs(t, err, cause)
	}
	spans := recorder.Ended()
	require.Len(t, spans, 2)
	require.NotEqual(t, codes.Error, spans[0].Status().Code)
	require.True(t, otelprofAttrBool(spans[0], telemetry.CanceledAttr))
	require.Equal(t, codes.Error, spans[1].Status().Code)
}

// A call asked to be answered from the cache alone (ReadVerifyNoExec) runs
// nothing, and the call of the same digest that the function makes next runs:
// the second reports as every call does. The probe is the cache's question, so
// its span is one the view does not show, and its miss is an answer, not a
// failure of the call that asked.
func TestAroundFuncReportsACallAskedForFromTheCacheAloneApartFromTheCallThatRuns(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := trace.NewTracerProvider(
		trace.WithSampler(trace.AlwaysSample()),
		trace.WithSpanProcessor(recorder),
	)
	ctx, root := provider.Tracer("test").Start(t.Context(), "root")
	defer func() {
		root.End()
		require.NoError(t, provider.Shutdown(context.Background()))
	}()
	ctx = dagql.ContextWithCache(ctx, nil)
	ctx = ContextWithQuery(ctx, &Query{Server: &payloadRoutingTestServer{
		mockServer:   &mockServer{},
		payloadStore: &testSeenKeys{},
		spanStore:    &testSpanSeenKeys{},
	}})

	probe := func(field string, ended error) {
		_, done := AroundFunc(ctx, &dagql.CallRequest{
			ResultCall:       testResultCall(field, &Void{}, nil),
			ReadVerifyNoExec: true,
		})
		done(nil, false, &ended)
	}
	run := func(field string) {
		_, done := AroundFunc(ctx, &dagql.CallRequest{ResultCall: testResultCall(field, &Void{}, nil)})
		var none error
		done(nil, false, &none)
	}
	endedSpans := func(name string) []trace.ReadOnlySpan {
		var found []trace.ReadOnlySpan
		for _, span := range recorder.Ended() {
			if span.Name() == name {
				found = append(found, span)
			}
		}
		return found
	}

	miss := fmt.Errorf("verifying the plan: %w", dagql.ErrReadVerifyMiss)
	probe("note", miss)
	probe("note", miss)
	run("note")
	run("note")

	spans := endedSpans("Query.note")
	require.Len(t, spans, 2, "one span for the probes, and one for the calls that run")
	probeSpan, runSpan := spans[0], spans[1]
	require.True(t, otelprofAttrBool(probeSpan, telemetry.UIInternalAttr), "the view does not show a probe")
	require.True(t, otelprofAttrBool(probeSpan, telemetry.UIPassthroughAttr), "a probe's span is never a row of its own")
	require.NotEqual(t, codes.Error, probeSpan.Status().Code, "a miss is an answer, not a failure")
	require.False(t, otelprofAttrBool(runSpan, telemetry.UIInternalAttr))
	require.False(t, otelprofAttrBool(runSpan, telemetry.UIPassthroughAttr))
	require.NotEqual(t, codes.Error, runSpan.Status().Code)

	// What fails a probe is not its miss: the failure of a call that was
	// answered from the cache alone stays one.
	probe("failing", fmt.Errorf("the record is unreadable"))
	failed := endedSpans("Query.failing")
	require.Len(t, failed, 1)
	require.Equal(t, codes.Error, failed[0].Status().Code)

	// A call that runs first leaves the probe of its digest its own report.
	run("late")
	probe("late", miss)
	late := endedSpans("Query.late")
	require.Len(t, late, 2)
	require.False(t, otelprofAttrBool(late[0], telemetry.UIInternalAttr))
	require.True(t, otelprofAttrBool(late[1], telemetry.UIInternalAttr))

	// Under a call the view hides, a probe is reported as hidden calls are, and
	// its miss is no failure either.
	_, hiddenDone := AroundFunc(dagql.WithSkip(ctx), &dagql.CallRequest{
		ResultCall:       testResultCall("hidden", &Void{}, nil),
		ReadVerifyNoExec: true,
	})
	hiddenDone(nil, false, &miss)
	hidden := endedSpans("hidden")
	require.Len(t, hidden, 1)
	require.NotEqual(t, codes.Error, hidden[0].Status().Code)
}
