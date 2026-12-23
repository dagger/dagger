//go:build linux

package layercopy

import (
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestSkippedDirectoriesHoldNothingCopied takes every list of up to three
// exclude patterns of a few forms and their negations, and checks that the
// matcher skips a directory only when the list rejects everything beneath it.
func TestSkippedDirectoriesHoldNothingCopied(t *testing.T) {
	t.Parallel()

	var patterns []string
	for _, form := range []string{"a", "a/b", "a/**", "a/b/**", "a/*", "*", "**", "**/b", "a/**/b", "*/b/**", "a{1}/*", "a*|b"} {
		patterns = append(patterns, form, "!"+form)
	}
	// A newline is a name no "." in a pattern's regexp matches.
	names := []string{"a", "b", "n\nl"}
	const depth = 3

	var skipped, skippedWithNegation int
	check := func(list []string) {
		m, err := newMatcher("", "", Filter{Exclude: list})
		require.NoError(t, err)
		negated := slices.ContainsFunc(list, func(p string) bool { return strings.HasPrefix(p, "!") })

		failed := false
		var walk func(dir, skippedDir string, level int, parent matchState)
		walk = func(dir, skippedDir string, level int, parent matchState) {
			for _, name := range names {
				rel := path.Join(dir, name)
				include, state, err := m.includePath(rel, "", level < depth, parent)
				require.NoError(t, err)
				if include && skippedDir != "" && !failed {
					failed = true
					t.Errorf("exclude %q: %q is copied, but %q is skipped", list, rel, skippedDir)
				}
				if level == depth {
					continue
				}
				childSkipped := skippedDir
				if childSkipped == "" && !m.shouldDescend(rel, state) {
					childSkipped = rel
					skipped++
					if negated {
						skippedWithNegation++
					}
				}
				walk(rel, childSkipped, level+1, state)
			}
		}
		walk("", "", 1, matchState{})
	}

	var lists func(list []string)
	lists = func(list []string) {
		for _, p := range patterns {
			list := append(slices.Clone(list), p)
			check(list)
			if len(list) < 3 {
				lists(list)
			}
		}
	}
	lists(nil)

	require.NotZero(t, skipped)
	require.NotZero(t, skippedWithNegation)
}
