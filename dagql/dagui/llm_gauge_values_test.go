package dagui

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestLLMGaugeValuesBounded: a long session makes a series per request, so
// the remembered values must stay bounded, while a series still being
// updated is never forgotten.
func TestLLMGaugeValuesBounded(t *testing.T) {
	var g llmGaugeValues
	live := "live"
	for i := range 10 * llmGaugeSeriesLimit {
		_, seen := g.swap(fmt.Sprintf("req-%d", i), int64(i))
		require.False(t, seen)
		if i%(llmGaugeSeriesLimit/2) == 0 {
			prev, seen := g.swap(live, int64(i))
			require.Equal(t, i > 0, seen, "a series updated within a generation is kept")
			if seen {
				require.Equal(t, int64(i-llmGaugeSeriesLimit/2), prev)
			}
		}
		require.LessOrEqual(t, len(g.current)+len(g.previous), 2*llmGaugeSeriesLimit)
	}
	_, seen := g.swap("req-0", 0)
	require.False(t, seen, "a series left alone for a whole generation is forgotten")
}
