package layercopy

import (
	"path/filepath"
	"strings"

	"github.com/dagger/dagger/util/fsxutil"
)

type matcher struct {
	only        map[string]struct{}
	onlyParents map[string]struct{}
	include     *patternList
	exclude     *patternList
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
	// excludedTrees maps the X of each "X/**" exclude pattern with a literal X
	// to the pattern's index. See excludesAllBeneath.
	excludedTrees map[string]int
}

type matchState struct {
	include patternInfo
	exclude patternInfo

	// includeMatched is whether the include patterns alone matched the path.
	includeMatched bool
}

// reinclude is where the "!" exclude pattern at index can match: the path head
// alone if the pattern is literal, and otherwise only paths on the branch of
// head, its literal leading directories ("" when it can match anywhere).
type reinclude struct {
	index   int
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
		list, err := newPatternList(filter.Include, filter.DockerMatching)
		if err != nil {
			return nil, err
		}
		m.include = list

		m.onlyPrefixIncludes = true
		for _, p := range list.patterns {
			if !p.Exclusion() && strings.ContainsAny(patternWithoutTrailingGlob(p), patternChars) {
				m.onlyPrefixIncludes = false
				break
			}
		}
		m.includeHeads = includeHeads(list.patterns)
	}
	if len(filter.Exclude) > 0 {
		list, err := newPatternList(filter.Exclude, filter.DockerMatching)
		if err != nil {
			return nil, err
		}
		m.exclude = list
		m.excludedTrees = map[string]int{}
		for i, p := range list.patterns {
			if p.Exclusion() {
				m.reincludes = append(m.reincludes, newReinclude(i, p.String()))
				continue
			}
			dir, ok := strings.CutSuffix(filepath.ToSlash(p.String()), "/**")
			if _, literal := literalHead(dir); ok && literal {
				m.excludedTrees[dir] = i
			}
		}
		// moby's matcher doesn't say which pattern decided, so with it an
		// "X/**" counts for X only when no "!" pattern could be a later one.
		if filter.DockerMatching && len(m.reincludes) > 0 {
			m.excludedTrees = nil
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

// newReinclude describes where the "!" pattern at index can match.
func newReinclude(index int, pattern string) reinclude {
	head, literal := literalHead(pattern)
	return reinclude{index: index, head: head, literal: literal}
}

// literalHead returns the components of pattern before the first one with a
// pattern character, and whether those are all of it. A head that isn't all of
// its pattern is where the paths the pattern matches start, and is "" when they
// can start anywhere.
func literalHead(pattern string) (head string, whole bool) {
	parts := strings.Split(filepath.ToSlash(pattern), "/")
	for i, part := range parts {
		if part == "" || part == "." || part == ".." || strings.ContainsAny(part, patternChars) {
			// Such a pattern can become a regexp that matches paths not
			// starting with the text before: "{" and "|" are left unescaped, a
			// leading byte order mark is dropped, and U+FFFD matches any byte
			// that isn't UTF-8.
			if strings.ContainsAny(pattern, "{|\ufeff\ufffd") {
				return "", false
			}
			return strings.Join(parts[:i], "/"), false
		}
	}
	return strings.Join(parts, "/"), true
}

// includeHeads returns the literal leading directories of the include
// patterns. It's nil when a pattern has no such directory, so it can match
// anywhere.
func includeHeads(patterns []pattern) []string {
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
// The last pattern that matches a path or a directory above it decides. The
// last one to match rel matches everything beneath it too, so only a later "!"
// pattern that matches there can bring a path back. With moby's matcher
// (Filter.DockerMatching) every "!" pattern counts as later (see
// patternList.decision).
//
// "X/**" doesn't match X, but matches every path beneath a literal X, so it
// counts for X too, and X needn't be read even when it is copied itself. A
// wildcard X doesn't allow that: the pattern is then a regexp, whose "."
// matches no newline in a name.
func (m *matcher) excludesAllBeneath(rel string, state matchState) bool {
	if m.exclude == nil {
		return false
	}
	last, excluded := m.exclude.decision(state.exclude)
	if i, ok := m.excludedTrees[rel]; ok && i > last {
		last, excluded = i, true
	}
	if !excluded {
		return false
	}
	for _, r := range m.reincludes {
		if r.index < last {
			continue
		}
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
	for _, pat := range m.include.patterns {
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
func patternWithoutTrailingGlob(p pattern) string {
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
		matched, includeInfo, err := m.include.match(rel, parent.include)
		if err != nil {
			return false, state, err
		}
		state.include = includeInfo
		state.includeMatched = matched
		include = include && matched
	}
	if m.exclude != nil {
		excluded, excludeInfo, err := m.exclude.match(rel, parent.exclude)
		state.exclude = excludeInfo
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
