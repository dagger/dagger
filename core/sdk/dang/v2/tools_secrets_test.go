package dangv2

import (
	"context"
	"strings"
	"testing"

	telemetry "github.com/dagger/otel-go"
	"github.com/stretchr/testify/require"
	sdklog "go.opentelemetry.io/otel/sdk/log"

	"github.com/dagger/dagger/core"
)

// coreServer names the embedded interface: embedded as core.Server, its
// field would shadow the interface's own Server method.
type coreServer = core.Server

// secretsServer serves the session's resolved secrets and nothing else.
type secretsServer struct {
	coreServer
	secrets *core.SessionSecrets
}

func (s secretsServer) SessionSecrets(context.Context) (*core.SessionSecrets, error) {
	return s.secrets, nil
}

// A Dang tool's report is logged to the tool call's span scrubbed of the
// secrets the session resolved.
func TestLogDangReportScrubsSessionSecrets(t *testing.T) {
	t.Parallel()
	logs := &recordedLogs{}
	lp := sdklog.NewLoggerProvider(sdklog.WithProcessor(sdklog.NewSimpleProcessor(logs)))
	ctx := telemetry.WithLoggerProvider(t.Context(), lp)
	ctx = core.ContextWithQuery(ctx, &core.Query{Server: secretsServer{secrets: core.NewSessionSecrets()}})
	core.RecordSessionSecret(ctx, []byte("hunter2"))

	logDangReport(ctx, "output:\nhunter2\nString! = \"hunter2\"\n")

	var bodies strings.Builder
	for _, rec := range logs.all() {
		bodies.WriteString(rec.body)
	}
	require.Contains(t, bodies.String(), "output:\n***\n")
	require.NotContains(t, bodies.String(), "hunter2")
}
