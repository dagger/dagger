package dagql

import (
	"context"
	"testing"

	"go.opentelemetry.io/otel/trace"
	"gotest.tools/v3/assert"
)

// A result of a field that stands for its receiver (StandsForReceiver) gives
// that one its call's span, also in a session that a hit answers, which runs no
// resolver.
func TestCacheStandFor(t *testing.T) {
	t.Parallel()
	baseCtx := cacheTestContext(t.Context())
	c, err := NewCache(baseCtx, "", nil, nil)
	assert.NilError(t, err)
	ctx := ContextWithCache(baseCtx, c)
	// The calls here are fields of Int. The mark of a field of another type
	// says nothing of one with the same name.
	const standIn, ofAString = "__cacheStandForTest", "__cacheStandForStringTest"
	Field[Int]{Spec: &FieldSpec{Name: standIn}}.StandsForReceiver()
	Field[String]{Spec: &FieldSpec{Name: ofAString}}.StandsForReceiver()

	// get makes the call of a field on the result of another in a session, under
	// a span of the given number.
	get := func(sessionID, field string, receiver AnyResult, span byte) AnyResult {
		t.Helper()
		frame := cacheTestIntCall(field)
		if receiver != nil {
			frame.Receiver = &ResultCallRef{ResultID: uint64(receiver.cacheSharedResult().id)}
		}
		spanned := trace.ContextWithSpanContext(ContextWithCall(ctx, frame), trace.NewSpanContext(trace.SpanContextConfig{
			TraceID: trace.TraceID{9},
			SpanID:  trace.SpanID{span},
		}))
		spanned = withOwnCallSpan(spanned, frame, trace.SpanFromContext(spanned))
		res, err := c.GetOrInitCall(spanned, sessionID, noopTypeResolver{}, &CallRequest{ResultCall: frame}, func(context.Context) (AnyResult, error) {
			return cacheTestIntResult(frame, 1), nil
		})
		assert.NilError(t, err)
		return res
	}
	// spanOf is the span that a session has for a result's pending work.
	spanOf := func(sessionID string, res AnyResult) trace.SpanID {
		t.Helper()
		sc, _ := c.sessionLazySpanContext(ctx, sessionID, res.cacheSharedResult().id)
		return sc.SpanID()
	}

	under := get("first", "under", nil, 1)
	stands := get("first", standIn, under, 2)
	plain := get("first", "plain", under, 3)
	other := get("first", ofAString, under, 4)

	for i, tc := range []struct {
		field  string
		res    AnyResult
		stands bool
	}{
		{standIn, stands, true},
		{"plain", plain, false},
		{ofAString, other, false},
	} {
		sessionID := "hit-" + tc.field
		span := byte(10 + i)
		hit := get(sessionID, tc.field, under, span)
		assert.Assert(t, hit.HitCache(), tc.field)
		assert.Equal(t, spanOf(sessionID, tc.res), trace.SpanID{span}, tc.field)
		installs := c.sessionResultInstallSpanContexts(ctx, sessionID, under.cacheSharedResult().id)
		if tc.stands {
			assert.Equal(t, spanOf(sessionID, under), trace.SpanID{span}, tc.field)
			assert.Equal(t, len(installs), 1, tc.field)
		} else {
			assert.Equal(t, spanOf(sessionID, under), trace.SpanID{}, tc.field)
			assert.Equal(t, len(installs), 0, tc.field)
		}
	}
}

// A call reports that a cache hit answered it when its resolver says so
// (AnsweredBy) of a result that was one.
func TestCacheAnsweredBy(t *testing.T) {
	t.Parallel()
	baseCtx := cacheTestContext(t.Context())
	c, err := NewCache(baseCtx, "", nil, nil)
	assert.NilError(t, err)
	ctx := ContextWithCache(baseCtx, c)
	const sessionID = "answered-by"
	inner := cacheTestIntCall("answeredByInner")

	answered := func(field string) bool {
		t.Helper()
		report := NewCallReport()
		outer := cacheTestIntCall(field)
		_, err := c.GetOrInitCall(ContextWithCallReport(ctx, report), sessionID, noopTypeResolver{}, &CallRequest{ResultCall: outer}, func(ctx context.Context) (AnyResult, error) {
			res, err := c.GetOrInitCall(ctx, sessionID, noopTypeResolver{}, &CallRequest{ResultCall: inner}, func(context.Context) (AnyResult, error) {
				return cacheTestIntResult(inner, 1), nil
			})
			if err != nil {
				return nil, err
			}
			AnsweredBy(ctx, res)
			return cacheTestIntResult(outer, 2), nil
		})
		assert.NilError(t, err)
		return report.AnsweredFromCache()
	}

	assert.Assert(t, !answered("answeredByRun"), "the inner call ran")
	assert.Assert(t, answered("answeredByHit"), "the inner call was a hit")
}
