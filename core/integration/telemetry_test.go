package core

// These tests cover progress telemetry written to a client's log output. They
// verify that internal BuildKit/DagQL vertices are filtered from user-visible
// logs.
//
// See also:
// - cloud_test.go: cloud trace and reporting integration.

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"dagger.io/dagger/core"

	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"

	"dagger.io/dagger"

	"github.com/dagger/dagger/engine/telemetryattrs"
)

type TelemetrySuite struct{}

func TestTelemetry(t *testing.T) {
	testctx.New(t, Middleware()...).RunTests(TelemetrySuite{})
}

func (TelemetrySuite) TestInternalVertexes(ctx context.Context, t *testctx.T) {
	cacheBuster := fmt.Sprintf("%d", time.Now().UTC().UnixNano())

	t.Run("merge pipeline", func(ctx context.Context, t *testctx.T) {
		var logs safeBuffer
		c := connect(ctx, t, dagger.WithLogOutput(&logs))

		dirA := core.NewQuery(c).Directory().WithNewFile("/foo", "foo")
		dirB := core.NewQuery(c).Directory().WithNewFile("/bar", "bar")

		_, err := core.NewQuery(c).
			Container().
			From(alpineImage).
			WithDirectory("/foo", dirA).
			WithDirectory("/bar", dirB).
			WithExec([]string{"echo", cacheBuster}).
			Sync(ctx)

		require.NoError(t, err)

		require.NoError(t, c.Close()) // close + flush logs
		require.NotContains(t, logs.String(), "merge (")
	})
}

// TestSetSessionTitle: an SDK client's `dagger session` names itself with one
// API call. The engine publishes the rename as a span-name record on the
// session CLI's command span (the primary span it declared at connect); the
// CLI forwards that record like any engine telemetry, and applies it to its
// own live span, so the span it exports carries the title too.
func (TelemetrySuite) TestSetSessionTitle(ctx context.Context, t *testctx.T) {
	const title = "Deploy the docs"
	c, sink := connectWithTrace(ctx, t)
	require.NoError(t, core.NewQuery(c).SetSessionTitle(ctx, title))
	require.NoError(t, c.Close()) // close + flush the session CLI's telemetry

	traces, logs := sink.capture()
	var primary []byte
	for _, req := range logs {
		for _, rl := range req.GetResourceLogs() {
			for _, sl := range rl.GetScopeLogs() {
				for _, rec := range sl.GetLogRecords() {
					if rec.GetBody().GetStringValue() != title {
						continue
					}
					for _, kv := range rec.GetAttributes() {
						if kv.GetKey() == telemetryattrs.LogRoleAttr && kv.GetValue().GetStringValue() == telemetryattrs.LogRoleSpanName {
							primary = rec.GetSpanId()
						}
					}
				}
			}
		}
	}
	require.NotEmpty(t, primary, "the engine publishes the title as a span-name record")

	var names []string
	for _, req := range traces {
		for _, rs := range req.GetResourceSpans() {
			for _, ss := range rs.GetScopeSpans() {
				for _, span := range ss.GetSpans() {
					if bytes.Equal(span.GetSpanId(), primary) {
						names = append(names, span.GetName())
					}
				}
			}
		}
	}
	require.NotEmpty(t, names, "the record targets the session CLI's own command span")
	require.Equal(t, title, names[len(names)-1], "the CLI's exported command span carries the title")
}

// TestSetSessionTitleSilentSession: the SDKs run a silent session when their
// program takes no log output. With no collector either, nothing in that CLI
// reads the engine's telemetry, and the engine publishes the CLI's command span
// under the session's title all the same.
func (TelemetrySuite) TestSetSessionTitleSilentSession(ctx context.Context, t *testctx.T) {
	const title = "Deploy the docs"
	c := connect(ctx, t)
	cloud := newTelemetrySplitCloud(t, c)
	engine, err := devEngineContainerAsService(telemetrySplitEngine(c, devEngineContainer(c), cloud)).Start(ctx)
	require.NoError(t, err)

	// `dagger session` serves until its stdin closes. The engine points every
	// exec's OTEL_* at itself, which to this CLI is a collector: unset them.
	const script = `set -e
unset $(env | sed -n 's/^\(OTEL_[A-Z_]*\)=.*/\1/p')
mkfifo /tmp/stdin /tmp/params
dagger session --silent < /tmp/stdin > /tmp/params &
session=$!
exec 3> /tmp/stdin
read -r params < /tmp/params
port=$(echo "$params" | sed -n 's/.*"port":\([0-9]*\).*/\1/p')
token=$(echo "$params" | sed -n 's/.*"session_token":"\([^"]*\)".*/\1/p')
wget -q -O- \
	--header "Authorization: Basic $(printf '%s:' "$token" | base64)" \
	--header 'Content-Type: application/json' \
	--post-data "$(cat /title.json)" \
	"http://127.0.0.1:$port/query"
exec 3>&-
wait "$session"
`
	out, err := telemetrySplitClient(ctx, t, c, daggerCliFile(t, c), engine, cloud).
		WithNewFile("/title.json", fmt.Sprintf(`{"query":"{ setSessionTitle(title: \"%s\") }"}`, title)).
		WithNewFile("/session.sh", script).
		WithExec([]string{"sh", "/session.sh"}, core.ContainerWithExecOpts{DisableDaggerInDagger: true}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Contains(t, out, `"setSessionTitle":null`)

	// The engine can still be publishing after the session has exited.
	require.Eventually(t, func() bool {
		return slices.ContainsFunc(readTelemetrySplit(ctx, t, cloud).spans, func(span telemetrySplitSpan) bool {
			return span.Service == "dagger-cli" && span.Ingested != "" && span.Name == title
		})
	}, time.Minute, time.Second, "the engine publishes the CLI's command span under the title")
}
