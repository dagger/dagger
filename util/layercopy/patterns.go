package layercopy

import (
	mobypatternmatcher "github.com/moby/patternmatcher"

	"github.com/dagger/dagger/util/patternmatcher"
)

// pattern is what the walk reads of one include or exclude pattern.
type pattern interface {
	String() string
	Exclusion() bool
}

// patternList is a copy's include or exclude patterns, matched along a walk by
// one of two matchers: the engine's, where the last matching pattern decides,
// or moby's, as "docker build" matches (Filter.DockerMatching). Exactly one of
// engine and docker is set.
type patternList struct {
	engine   *patternmatcher.PatternMatcher
	docker   *mobypatternmatcher.PatternMatcher
	patterns []pattern
}

// patternInfo is what matching a path against a patternList tells the matching
// of the paths below it. Its zero value is the root's.
type patternInfo struct {
	engine patternmatcher.MatchInfo
	docker *dockerPatternInfo // nil unless moby's matcher matched
}

type dockerPatternInfo struct {
	info    mobypatternmatcher.MatchInfo
	matched bool
}

func newPatternList(patterns []string, dockerMatching bool) (*patternList, error) {
	l := &patternList{}
	if dockerMatching {
		pm, err := mobypatternmatcher.New(patterns)
		if err != nil {
			return nil, err
		}
		l.docker = pm
		for _, p := range pm.Patterns() {
			l.patterns = append(l.patterns, p)
		}
		return l, nil
	}
	pm, err := patternmatcher.New(patterns)
	if err != nil {
		return nil, err
	}
	l.engine = pm
	for _, p := range pm.Patterns() {
		l.patterns = append(l.patterns, p)
	}
	return l, nil
}

// match reports whether the patterns match the path rel, given what matching
// its parent directory told.
func (l *patternList) match(rel string, parent patternInfo) (bool, patternInfo, error) {
	if l.docker != nil {
		var parentInfo mobypatternmatcher.MatchInfo
		if parent.docker != nil {
			parentInfo = parent.docker.info
		}
		matched, info, err := l.docker.MatchesUsingParentResults(rel, parentInfo)
		return matched, patternInfo{docker: &dockerPatternInfo{info: info, matched: matched}}, err
	}
	matched, info, err := l.engine.MatchesUsingParentResults(rel, parent.engine)
	return matched, patternInfo{engine: info}, err
}

// decision returns whether the patterns match the path that told info, and the
// index of the pattern that decided it, or -1 if none did. moby's matcher
// doesn't say which pattern decided, so for a path it matches the index is 0:
// any "!" pattern may be a later one.
func (l *patternList) decision(info patternInfo) (last int, matched bool) {
	if l.docker != nil {
		if info.docker == nil || !info.docker.matched {
			return -1, false
		}
		return 0, true
	}
	last = info.engine.LastMatch()
	return last, last >= 0 && !l.patterns[last].Exclusion()
}
