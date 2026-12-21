package core

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWindowsOutputRedaction(t *testing.T) {
	for _, values := range [][]string{{"abc", "abcdef", "efg"}, {"efg", "abcdef", "abc"}} {
		require.Equal(t, "start *** end", redactWindowsOutput("start abcdefg end", values))
	}
}
