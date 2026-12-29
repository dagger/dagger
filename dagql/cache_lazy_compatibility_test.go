package dagql

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLazyOperationCompatibilityCut(t *testing.T) {
	_, err := decodePersistedResultEnvelope(t.Context(), nil, PersistedResultEnvelope{Version: 4}, true)
	require.ErrorContains(t, err, "unsupported version 4")
}
