package core

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/telemetryattrs"
)

// A call that declined reuse of its result while it ran says so on its span,
// whichever span reports it: a shown call's, a hidden call's, and the span no
// view shows that a call with no span of its own reports on. The call tells
// its span when it returns (dagql.CallReport), whatever the cache decided, and
// no other call's span says it.
func TestACallThatDeclinedReuseSaysSoOnItsSpan(t *testing.T) {
	for _, tc := range []struct {
		name        string
		hidden      bool
		noTelemetry bool
	}{
		{name: "a shown call"},
		{name: "a hidden call", hidden: true},
		{name: "a call that shows no span of its own", noTelemetry: true},
	} {
		for _, declines := range []bool{true, false} {
			name := tc.name + ", that keeps its result reusable"
			if declines {
				name = tc.name + ", that declines reuse"
			}
			t.Run(name, func(t *testing.T) {
				ctx, srv := declineReuseTestServer(t)
				srv.Around(AroundFunc)
				asks := dagql.NodeFunc("asks", func(ctx context.Context, _ dagql.ObjectResult[*Query], _ struct{}) (dagql.String, error) {
					if declines {
						dagql.DeclineReuse(ctx)
					}
					return "answer", nil
				})
				asks.Spec.NoTelemetry = tc.noTelemetry
				dagql.Fields[*Query]{asks}.Install(srv)

				sr, span := evidenceTestRecordingSpan(t)
				ctx = trace.ContextWithSpan(ctx, span)
				if tc.hidden {
					ctx = dagql.WithSkip(ctx)
				}
				var res dagql.String
				require.NoError(t, srv.Select(ctx, srv.Root(), &res, dagql.Selector{Field: "asks"}))
				span.End()

				var names []string
				var spans, declined int
				for _, ended := range sr.Ended() {
					names = append(names, ended.Name())
					if !strings.HasSuffix(ended.Name(), "asks") {
						continue
					}
					spans++
					for _, kv := range ended.Attributes() {
						if string(kv.Key) == telemetryattrs.CacheReuseDeclinedAttr {
							require.Equal(t, "true", kv.Value.AsString())
							declined++
						}
					}
				}
				require.NotZero(t, spans, "the call is reported on a span, among %v", names)
				require.Equal(t, declines, declined == 1, "one span says the call declined reuse, exactly when it did")
			})
		}
	}
}
