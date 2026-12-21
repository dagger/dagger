package capture

import (
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOutputLimit(t *testing.T) {
	b := New(4)
	for i, s := range []string{"ab", "cd", "ef", "gh"} {
		n, err := io.WriteString(b, s)
		require.NoError(t, err)
		require.Equal(t, 2, n)
		require.Equal(t, i >= 2, b.Overflow)
	}
	require.Equal(t, "abcd", b.String())
	require.Equal(t, []byte("abcd"), b.Bytes())
}
