//go:build linux

package layercopy

import (
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/dagger/dagger/util/patternmatcher"
	"github.com/stretchr/testify/require"
)

// TestFiltersCopyWhatTheLastMatchSelects takes every list of up to three
// patterns of a few forms and their negations, as an include list and as an
// exclude list. The matcher must select a path just when the last pattern that
// matches it or a directory above it does, and skip a directory only when
// nothing beneath it is selected.
func TestFiltersCopyWhatTheLastMatchSelects(t *testing.T) {
	t.Parallel()

	var patterns []string
	for _, form := range []string{"a", "a/b", "a/**", "a/*", "**", "**/b", "*/b/**", "a/?|b"} {
		patterns = append(patterns, form, "!"+form)
	}
	// A newline is a name no "." in a pattern's regexp matches.
	names := []string{"a", "b", "n\nl"}
	const depth = 3

	var skipped, skippedWithNegation int
	check := func(list []string, filter Filter) {
		m, err := newMatcher("", "", filter)
		require.NoError(t, err)
		pm, err := patternmatcher.New(list)
		require.NoError(t, err)
		negated := slices.ContainsFunc(list, func(p string) bool { return strings.HasPrefix(p, "!") })

		failed := false
		var walk func(dir, skippedDir string, level int, parent matchState)
		walk = func(dir, skippedDir string, level int, parent matchState) {
			for _, name := range names {
				rel := path.Join(dir, name)
				include, state, err := m.includePath(rel, "", level < depth, parent)
				require.NoError(t, err)
				matched, err := pm.MatchesOrParentMatches(rel)
				require.NoError(t, err)
				if !failed && include != (matched == (filter.Include != nil)) {
					failed = true
					t.Errorf("%+v: %q is copied: %v", filter, rel, include)
				}
				if !failed && include && skippedDir != "" {
					failed = true
					t.Errorf("%+v: %q is copied, but %q is skipped", filter, rel, skippedDir)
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
			check(list, Filter{Exclude: list})
			check(list, Filter{Include: list})
			if len(list) < 3 {
				lists(list)
			}
		}
	}
	lists(nil)

	require.NotZero(t, skipped)
	require.NotZero(t, skippedWithNegation)
}
