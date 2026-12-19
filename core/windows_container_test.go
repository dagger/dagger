package core

import (
	"github.com/stretchr/testify/require"
	"testing"
)

func TestWindowsOutputRedaction(t *testing.T) {
	for _, values := range [][]string{{"abc", "abcdef", "efg"}, {"efg", "abcdef", "abc"}} {
		require.Equal(t, "start *** end", redactWindowsOutput("start abcdefg end", values))
	}
}
