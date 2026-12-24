package daggercmd

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestScaleOutFlagScopedToCheck(t *testing.T) {
	flag := checksCmd.Flags().Lookup("scale-out")
	require.NotNil(t, flag)
	require.True(t, flag.Hidden)
	require.Nil(t, rootCmd.PersistentFlags().Lookup("scale-out"))
	version, _, err := rootCmd.Find([]string{"version"})
	require.NoError(t, err)
	require.Nil(t, version.Flags().Lookup("scale-out"))
}

func TestValidateCheckSelection(t *testing.T) {
	t.Run("empty selection fails even without a positional link", func(t *testing.T) {
		require.ErrorContains(t, validateCheckSelection(nil, 0, nil), "no checks selected")
	})

	t.Run("non-empty selection is allowed", func(t *testing.T) {
		require.NoError(t, validateCheckSelection([]string{"lint"}, 1, nil))
	})

	t.Run("single unmatched pattern fails", func(t *testing.T) {
		require.EqualError(t,
			validateCheckSelection([]string{"missing"}, 0, nil),
			`no checks matched pattern "missing"`,
		)
	})

	t.Run("multiple unmatched patterns fail", func(t *testing.T) {
		require.EqualError(t,
			validateCheckSelection([]string{"missing-one", "missing-two"}, 0, nil),
			`no checks matched any of the patterns: "missing-one", "missing-two"`,
		)
	})

	t.Run("one unmatched pattern among several fails", func(t *testing.T) {
		require.EqualError(t,
			validateCheckSelection([]string{"lint", "missing"}, 1, []int{1, 0}),
			`no checks matched pattern "missing"`,
		)
	})

	t.Run("several unmatched patterns among matches fail", func(t *testing.T) {
		require.EqualError(t,
			validateCheckSelection([]string{"lint", "missing-one", "test", "missing-two"}, 2, []int{1, 0, 1, 0}),
			`no checks matched any of the patterns: "missing-one", "missing-two"`,
		)
	})
}
