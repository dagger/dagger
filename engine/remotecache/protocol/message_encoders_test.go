package protocol

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// At most as many encoders are kept idle as the pool keeps; a message takes
// one of those first, and makes one only when none is left.
func TestIdleEncodersAreBounded(t *testing.T) {
	t.Parallel()
	encoders := newIdleEncoders(2)
	a, err := encoders.get()
	require.NoError(t, err)
	b, err := encoders.get()
	require.NoError(t, err)
	c, err := encoders.get()
	require.NoError(t, err)
	encoders.put(a)
	encoders.put(b)
	encoders.put(c)
	require.Len(t, encoders.idle, 2, "the third is let go")
	got, err := encoders.get()
	require.NoError(t, err)
	require.Same(t, a, got)
	got, err = encoders.get()
	require.NoError(t, err)
	require.Same(t, b, got)
	got, err = encoders.get()
	require.NoError(t, err)
	require.NotSame(t, c, got, "none kept: a new one")
}
