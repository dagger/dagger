package layercopy

import (
	"path/filepath"
	"strings"

	"github.com/moby/patternmatcher"
)

// globSet matches a list of patterns without a regexp, when every pattern in
// the list is one of these forms:
//   - a literal path, which matches that path;
//   - dir/**, which matches what is below dir;
//   - **/path, which matches path, and what ends with /path;
//   - dir/name, with one or more * in name and none in dir, which matches
//     what is directly in dir and has such a name.
//
// A list with a pattern of another form, or with a pattern that excludes
// (!pattern), is left to patternmatcher, which is what compiles every pattern
// to a regexp and runs each of them on each path of a copy. For a list of
// these forms the two answer alike, for every path and every result of the
// parent's: what matches a path is what matches it, or what matched its
// parent. patternmatcher decides which form a pattern is by what is in it, and
// globSet takes a pattern only when each byte in it is one patternmatcher
// matches as itself, so that it can't take a pattern it reads another way.
// TestGlobSet checks it against patternmatcher.
//
// A globSet is not changed once made, so it can be used by many goroutines.
type globSet struct {
	exact  map[string]struct{}
	prefix map[string]struct{} // "dir/"
	suffix []string            // "/path"
	byDir  map[string][]nameGlob
}

// nameGlob is a name with a * where each of the gaps between parts is.
type nameGlob struct{ parts []string }

// newGlobSet returns the globSet for the patterns of pm, or nil when pm has a
// pattern globSet doesn't take.
func newGlobSet(pm *patternmatcher.PatternMatcher) *globSet {
	if pm.Exclusions() || filepath.Separator != '/' {
		return nil
	}
	g := &globSet{
		exact:  map[string]struct{}{},
		prefix: map[string]struct{}{},
		byDir:  map[string][]nameGlob{},
	}
	for _, p := range pm.Patterns() {
		// A pattern has been cleaned, so it has no empty, "." or ".." parts,
		// no trailing slash and no "//", but it can start with a slash. A
		// path never does, so patternmatcher matches nothing with one that
		// does, and the set leaves it to patternmatcher.
		pattern := p.String()
		if strings.HasPrefix(pattern, "/") {
			return nil
		}
		switch {
		case strings.HasPrefix(pattern, "**/"):
			path := pattern[len("**/"):]
			if !literalPath(path) {
				return nil
			}
			g.suffix = append(g.suffix, "/"+path)
		case strings.HasSuffix(pattern, "/**"):
			dir := pattern[:len(pattern)-len("**")]
			if !literalPath(dir[:len(dir)-1]) {
				return nil
			}
			g.prefix[dir] = struct{}{}
		case strings.Contains(pattern, "*"):
			dir, name := "", pattern
			if i := strings.LastIndexByte(pattern, '/'); i >= 0 {
				dir, name = pattern[:i], pattern[i+1:]
			}
			if (dir != "" && !literalPath(dir)) || strings.Contains(name, "**") || !literalName(strings.ReplaceAll(name, "*", "")) {
				return nil
			}
			g.byDir[dir] = append(g.byDir[dir], nameGlob{parts: strings.Split(name, "*")})
		default:
			if !literalPath(pattern) {
				return nil
			}
			g.exact[pattern] = struct{}{}
		}
	}
	return g
}

// literalPath reports whether s is a path of parts that patternmatcher matches
// as they are written.
func literalPath(s string) bool {
	for _, part := range strings.Split(s, "/") {
		if part == "" || part == "." || part == ".." || !literalName(part) {
			return false
		}
	}
	return true
}

// literalName reports whether every byte of s is one patternmatcher matches as
// itself: a printable ASCII character that is not a slash, and is none of the
// ones that mean something in a pattern or in the regexp it makes, * ? [ ] \
// and ^. A byte above ASCII is left out, because a regexp reads it as part of
// a rune and a path may hold a byte that is not.
func literalName(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c < 0x20 || c > 0x7e || c == '/' || strings.IndexByte(`*?[]\^`, c) >= 0 {
			return false
		}
	}
	return true
}

func (n nameGlob) match(name string) bool {
	first, last := n.parts[0], n.parts[len(n.parts)-1]
	if len(name) < len(first)+len(last) || !strings.HasPrefix(name, first) || !strings.HasSuffix(name, last) {
		return false
	}
	name = name[len(first) : len(name)-len(last)]
	for _, part := range n.parts[1 : len(n.parts)-1] {
		i := strings.Index(name, part)
		if i < 0 {
			return false
		}
		name = name[i+len(part):]
	}
	return true
}

// matchesPath reports whether one of the patterns matches the path p, which is
// slash-separated and clean.
func (g *globSet) matchesPath(p string) bool {
	if _, ok := g.exact[p]; ok {
		return true
	}
	for _, s := range g.suffix {
		if strings.HasSuffix(p, s) || p == s[1:] {
			return true
		}
	}
	dir, name := "", p
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		dir, name = p[:i], p[i+1:]
	}
	for _, n := range g.byDir[dir] {
		if n.match(name) {
			return true
		}
	}
	if len(g.prefix) > 0 {
		for i := 0; i < len(p); i++ {
			if p[i] != '/' {
				continue
			}
			if _, ok := g.prefix[p[:i+1]]; ok {
				return true
			}
		}
	}
	return false
}

// matches is what patternmatcher's MatchesUsingParentResults answers for the
// path p. A path matches when a pattern matches it or its parent was matched.
// When the parent's result is not known, as it is not for the entries of the
// root, the path's ancestors are tried too, as patternmatcher tries them.
func (g *globSet) matches(p string, parentKnown, parentMatched bool) bool {
	if parentMatched || g.matchesPath(p) {
		return true
	}
	if !parentKnown {
		for i := 0; i < len(p); i++ {
			if p[i] == '/' && g.matchesPath(p[:i]) {
				return true
			}
		}
	}
	return false
}
