//go:build linux

package layercopy

import (
	"path"
	"slices"
	"strings"
	"testing"

	mobypatternmatcher "github.com/moby/patternmatcher"

	"github.com/dagger/dagger/util/patternmatcher"
	"github.com/stretchr/testify/require"
)

// TestFiltersCopyWhatTheLastMatchSelects walks a tree the way copyEntry does,
// for every short list of patterns and in both matching modes: the copy selects
// what the last matching pattern says, or with DockerMatching what moby's
// matcher selects in a walk, and no directory it skips holds a selected path.
func TestFiltersCopyWhatTheLastMatchSelects(t *testing.T) {
	t.Parallel()

	var patterns []string
	for _, form := range []string{"a", "a/b", "a/**", "a/*", "**", "**/b", "*/b/**", "a/?|b"} {
		patterns = append(patterns, form, "!"+form)
	}
	// A newline is a name no "." in a pattern's regexp matches.
	names := []string{"a", "b", "n\nl"}
	const depth = 3

	// Counted apart for the two matching modes.
	var skipped, skippedWithNegation [2]int
	var modesDiffer int
	check := func(list []string, filter Filter) {
		m, err := newMatcher("", "", filter)
		require.NoError(t, err)
		pm, err := patternmatcher.New(list)
		require.NoError(t, err)
		moby, err := mobypatternmatcher.New(list)
		require.NoError(t, err)
		mode := 0
		if filter.DockerMatching {
			mode = 1
		}
		negated := slices.ContainsFunc(list, func(p string) bool { return strings.HasPrefix(p, "!") })

		failed := false
		var walk func(dir, skippedDir string, level int, parent matchState, mobyParent mobypatternmatcher.MatchInfo)
		walk = func(dir, skippedDir string, level int, parent matchState, mobyParent mobypatternmatcher.MatchInfo) {
			for _, name := range names {
				rel := path.Join(dir, name)
				include, state, err := m.includePath(rel, "", level < depth, parent)
				require.NoError(t, err)
				matched, err := pm.MatchesOrParentMatches(rel)
				require.NoError(t, err)
				mobyMatched, mobyInfo, err := moby.MatchesUsingParentResults(rel, mobyParent)
				require.NoError(t, err)
				if matched != mobyMatched {
					modesDiffer++
				}
				if filter.DockerMatching {
					matched = mobyMatched
				}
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
					skipped[mode]++
					if negated {
						skippedWithNegation[mode]++
					}
				}
				walk(rel, childSkipped, level+1, state, mobyInfo)
			}
		}
		walk("", "", 1, matchState{}, mobypatternmatcher.MatchInfo{})
	}

	var lists func(list []string)
	lists = func(list []string) {
		for _, p := range patterns {
			list := append(slices.Clone(list), p)
			for _, docker := range []bool{false, true} {
				check(list, Filter{Exclude: list, DockerMatching: docker})
				check(list, Filter{Include: list, DockerMatching: docker})
			}
			if len(list) < 3 {
				lists(list)
			}
		}
	}
	lists(nil)

	for mode := range skipped {
		require.NotZero(t, skipped[mode])
		require.NotZero(t, skippedWithNegation[mode])
	}
	// The lists tell the two modes apart, so one used for the other fails.
	require.NotZero(t, modesDiffer)
}
