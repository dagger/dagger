package layercopy

import (
	"path/filepath"
	"strings"

	"github.com/dagger/dagger/util/fsxutil"
	"github.com/moby/patternmatcher"
)

type matcher struct {
	only        map[string]struct{}
	onlyParents map[string]struct{}
	include     *patternmatcher.PatternMatcher
	exclude     *patternmatcher.PatternMatcher
	gitignore   *fsxutil.GitignoreMatcher
	// gitignoreRoot is the directory the gitignore rules are read in: the
	// source's boundary, so rules above it don't apply.
	gitignoreRoot string

	// onlyPrefixIncludes is true when every include pattern is a literal path,
	// optionally followed by a trailing glob. Then a directory that matches no
	// include pattern and is not a prefix of one cannot contain a match, so it
	// does not need to be walked. This mirrors internal/fsutil's filterFS.
	onlyPrefixIncludes bool

	// includeHeads holds the literal directories each include pattern starts
	// with, up to its first component with a pattern character, or is nil when
	// a pattern can match anywhere. Only PathTree walks by them; see
	// mayHoldIncluded.
	includeHeads []string

	// reincludes describes where each "!" exclude pattern can match. See
	// excludesAllBeneath.
	reincludes []reinclude
	// excludedTrees holds the X of each "X/**" exclude pattern with a literal
	// X, when no exclude pattern is a "!" one. See excludesAllBeneath.
	excludedTrees map[string]struct{}
}

type matchState struct {
	include patternmatcher.MatchInfo
	exclude patternmatcher.MatchInfo

	// includeMatched is whether the include patterns alone matched the path.
	includeMatched bool
	// excluded is whether the exclude patterns rejected the path.
	excluded bool
}

// reinclude is where one "!" exclude pattern can match: the path head alone if
// the pattern is literal, and otherwise only paths on the branch of head, its
// literal leading directories ("" when it can match anywhere).
type reinclude struct {
	head    string
	literal bool
}

// patternChars are the characters that keep a pattern component from matching
// only itself.
var patternChars = func() string {
	if filepath.Separator == '\\' {
		return "*[]?^"
	}
	return `*[]?^\`
}()

// newMatcher returns the matcher for a copy out of the source mounted at
// root, whose boundary (see BoundedRootPath) is the directory its gitignore
// rules are read in.
func newMatcher(root, boundary string, filter Filter) (*matcher, error) {
	m := &matcher{}
	if filter.Only != nil {
		m.only = map[string]struct{}{}
		m.onlyParents = map[string]struct{}{
			"": {},
		}
		for p := range filter.Only {
			p = filepath.ToSlash(cleanRel(p))
			m.only[p] = struct{}{}
			for parent := filepath.Dir(p); parent != "." && parent != string(filepath.Separator); parent = filepath.Dir(parent) {
				parent = filepath.ToSlash(cleanRel(parent))
				m.onlyParents[parent] = struct{}{}
			}
		}
	}
	if len(filter.Include) > 0 {
		pm, err := patternmatcher.New(filter.Include)
		if err != nil {
			return nil, err
		}
		m.include = pm

		m.onlyPrefixIncludes = true
		for _, p := range pm.Patterns() {
			if !p.Exclusion() && strings.ContainsAny(patternWithoutTrailingGlob(p), patternChars) {
				m.onlyPrefixIncludes = false
				break
			}
		}
		m.includeHeads = includeHeads(pm.Patterns())
	}
	if len(filter.Exclude) > 0 {
		pm, err := patternmatcher.New(filter.Exclude)
		if err != nil {
			return nil, err
		}
		m.exclude = pm
		for _, p := range pm.Patterns() {
			if p.Exclusion() {
				m.reincludes = append(m.reincludes, newReinclude(p.String()))
			}
		}
		// What a "!" pattern brings back beneath X can depend on whether it
		// matched X, or a directory above it, so these are kept only without one.
		if !pm.Exclusions() {
			m.excludedTrees = map[string]struct{}{}
			for _, p := range pm.Patterns() {
				dir, ok := strings.CutSuffix(filepath.ToSlash(p.String()), "/**")
				if _, literal := literalHead(dir); ok && literal {
					m.excludedTrees[dir] = struct{}{}
				}
			}
		}
	}
	if filter.Gitignore {
		m.gitignoreRoot = filepath.Join(root, boundary)
		gitignore, err := fsxutil.NewGitIgnoreMatcherInRoot(m.gitignoreRoot)
		if err != nil {
			return nil, err
		}
		m.gitignore = gitignore
	}
	return m, nil
}

// newReinclude describes where the "!" pattern can match.
func newReinclude(pattern string) reinclude {
	head, literal := literalHead(pattern)
	// A pattern that isn't literal can become a regexp that matches paths not
	// starting with head: moby leaves "{" and "|" unescaped, drops a leading
	// byte order mark, and U+FFFD matches any byte that isn't UTF-8.
	if !literal && strings.ContainsAny(pattern, "{|\ufeff\ufffd") {
		head = ""
	}
	return reinclude{head: head, literal: literal}
}

// literalHead returns the components of pattern before the first one with a
// pattern character, and whether those are all of it.
func literalHead(pattern string) (head string, whole bool) {
	parts := strings.Split(filepath.ToSlash(pattern), "/")
	for i, part := range parts {
		if part == "" || part == "." || part == ".." || strings.ContainsAny(part, patternChars) {
			return strings.Join(parts[:i], "/"), false
		}
	}
	return strings.Join(parts, "/"), true
}

// includeHeads returns the literal leading directories of the include
// patterns. It's nil when a pattern has no such directory, so it can match
// anywhere.
func includeHeads(patterns []*patternmatcher.Pattern) []string {
	var heads []string
	for _, p := range patterns {
		if p.Exclusion() {
			continue
		}
		head, _ := literalHead(p.String())
		if head == "" {
			return nil
		}
		heads = append(heads, head)
	}
	return heads
}

// excludesAllBeneath reports whether the exclude patterns reject every path
// beneath the directory rel, which matched as state.
//
// "X/**" doesn't match X, but rejects every path beneath a literal X, so X
// needn't be read even when it is copied itself. A wildcard X doesn't allow
// that: the pattern is then a regexp, whose "." matches no newline in a name.
//
// Otherwise, the matcher carries each pattern a directory matched down to
// everything beneath it, so an excluded directory's descendants stay excluded
// unless a "!" pattern newly matches one of them. A "!" pattern counts wherever
// it stands in the list: the matcher skips, and doesn't carry down, an exclude
// pattern that follows one already matched, so an earlier "!" pattern can still
// win below.
func (m *matcher) excludesAllBeneath(rel string, state matchState) bool {
	if _, ok := m.excludedTrees[rel]; ok {
		return true
	}
	if !state.excluded {
		return false
	}
	for _, r := range m.reincludes {
		if strings.HasPrefix(r.head, rel+"/") {
			return false
		}
		if !r.literal && (r.head == "" || r.head == rel || strings.HasPrefix(rel, r.head+"/")) {
			return false
		}
	}
	return true
}

// mayHoldIncluded reports whether the directory rel can hold a path the
// include patterns select: it lies on the way to one of their literal leading
// directories or under one, or a pattern already matched it. A pattern can
// only match below its literal leading directory, so no other directory can.
// The copy itself walks by shouldDescend alone; PathTree adds this, so a
// selection over a large tree visits only the directories a glob pattern can
// reach, and still selects what the copy does.
func (m *matcher) mayHoldIncluded(rel string, state matchState) bool {
	if m.includeHeads == nil || state.includeMatched {
		return true
	}
	rel = filepath.ToSlash(cleanRel(rel))
	for _, head := range m.includeHeads {
		if rel == head || strings.HasPrefix(head, rel+"/") || strings.HasPrefix(rel, head+"/") {
			return true
		}
	}
	return false
}

func (m *matcher) shouldDescend(rel string, state matchState) bool {
	rel = cleanRel(rel)
	if m.only != nil {
		if _, ok := m.onlyParents[rel]; !ok {
			return false
		}
	}
	if rel == "" {
		return true
	}
	if m.excludesAllBeneath(filepath.ToSlash(rel), state) {
		return false
	}
	if m.include == nil || !m.onlyPrefixIncludes || state.includeMatched {
		return true
	}
	// Same rule as internal/fsutil's filterFS: skip the directory unless some
	// include pattern lies beneath it.
	dirSlash := filepath.ToSlash(rel) + "/"
	for _, pat := range m.include.Patterns() {
		if pat.Exclusion() {
			continue
		}
		patStr := filepath.ToSlash(patternWithoutTrailingGlob(pat)) + "/"
		if strings.HasPrefix(patStr, dirSlash) {
			return true
		}
	}
	return false
}

// patternWithoutTrailingGlob is from internal/fsutil, except that it strips
// only one trailing glob. Stripping both would turn "a/*/**" into "a", a
// literal prefix that does not cover a/b.
func patternWithoutTrailingGlob(p *patternmatcher.Pattern) string {
	patStr := p.String()
	// We use filepath.Separator here because patternmatcher.Pattern patterns
	// get transformed to use the native path separator:
	// https://github.com/moby/patternmatcher/blob/130b41bafc16209dc1b52a103fdac1decad04f1a/patternmatcher.go#L52
	if trimmed, ok := strings.CutSuffix(patStr, string(filepath.Separator)+"**"); ok {
		return trimmed
	}
	return strings.TrimSuffix(patStr, string(filepath.Separator)+"*")
}

func (m *matcher) includePath(rel string, abs string, isDir bool, parent matchState) (bool, matchState, error) {
	if rel == "" {
		return true, parent, nil
	}
	rel = filepath.ToSlash(cleanRel(rel))

	include := true
	state := parent
	if m.only != nil {
		_, include = m.only[rel]
	}
	if m.include != nil {
		matched, includeInfo, err := m.include.MatchesUsingParentResults(rel, parent.include)
		if err != nil {
			return false, state, err
		}
		state.include = includeInfo
		state.includeMatched = matched
		include = include && matched
	}
	if m.exclude != nil {
		excluded, excludeInfo, err := m.exclude.MatchesUsingParentResults(rel, parent.exclude)
		state.exclude = excludeInfo
		state.excluded = excluded
		if err != nil {
			return false, state, err
		}
		if excluded {
			include = false
		}
	}
	if m.gitignore != nil {
		within, err := filepath.Rel(m.gitignoreRoot, abs)
		if err != nil {
			return false, state, err
		}
		ignored, err := m.gitignore.Matches(within, isDir)
		if err != nil {
			return false, state, err
		}
		if ignored {
			include = false
		}
	}
	return include, state, nil
}
