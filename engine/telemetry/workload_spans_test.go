package telemetry

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"

	"github.com/dagger/dagger/engine/telemetryattrs"
)

// The workload export keeps the OOM counts that exec.run carries.
func TestWorkloadSpanAttributeKeepsExecutionMemoryEvents(t *testing.T) {
	require.True(t, workloadSpanAttribute(attribute.Key(telemetryattrs.ExecutionMemoryOOMKillAttr)))
	require.True(t, workloadSpanAttribute(attribute.Key(telemetryattrs.ExecutionMemoryOOMAttr)))
}

// The workload export keeps the mark of a call that declined reuse of its
// result, as it keeps the other facts a reader of call spans needs.
func TestWorkloadSpanAttributeKeepsReuseDeclined(t *testing.T) {
	require.True(t, workloadSpanAttribute(attribute.Key(telemetryattrs.CacheReuseDeclinedAttr)))
	require.False(t, workloadSpanAttribute(attribute.Key("dagger.io/cache.not_a_workload_attribute")))
}
