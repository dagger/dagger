package idtui

import (
	"bytes"
	"testing"

	"github.com/dagger/dagger/dagql/dagui"
	telemetry "github.com/dagger/otel-go"
	"github.com/muesli/termenv"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestRenderCallCPUTime(t *testing.T) {
	db := dagui.NewDB()
	span := &dagui.Span{}
	span.CallDigest = "xxh3:mac-build"
	db.MetricsByCall = map[string]map[string][]metricdata.DataPoint[int64]{
		span.CallDigest: {telemetry.CPUStatUsage: {{Value: 1_500_000}}},
	}
	r := renderer{db: db}
	var buf bytes.Buffer
	out := NewOutput(&buf, termenv.WithProfile(termenv.Ascii))
	r.renderMetrics(out, span)
	require.Empty(t, buf.String())
	r.Verbosity = 3
	r.renderMetrics(out, span)
	require.Contains(t, buf.String(), "CPU time: 1.5s")
}
