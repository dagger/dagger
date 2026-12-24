// package patternmatcher is used for implementing globbing, and is forked from github.com/moby/patternmatcher/
package patternmatcher

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"text/scanner"
	"unicode/utf8"
)

// escapeBytes is a bitmap used to check whether a character should be escaped when creating the regex.
var escapeBytes [8]byte

// shouldEscape reports whether a rune should be escaped as part of the regex.
//
// This only includes characters that require escaping in regex but are also NOT valid filepath pattern characters.
// Additionally, '\' is not excluded because there is specific logic to properly handle this, as it's a path separator
// on Windows.
//
// Adapted from regexp::QuoteMeta in go stdlib.
// See https://cs.opensource.google/go/go/+/refs/tags/go1.17.2:src/regexp/regexp.go;l=703-715;drc=refs%2Ftags%2Fgo1.17.2
func shouldEscape(b rune) bool {
	return b < utf8.RuneSelf && escapeBytes[b%8]&(1<<(b/8)) != 0
}

func init() {
	for _, b := range []byte(`.+()|{}$`) {
		escapeBytes[b%8] |= 1 << (b / 8)
	}
}

// PatternMatcher allows checking paths against a list of patterns
type PatternMatcher struct {
	patterns   []*Pattern
	exclusions bool
}

// New creates a new matcher object for specific patterns that can
// be used later to match against patterns against paths
func New(patterns []string) (*PatternMatcher, error) {
	pm := &PatternMatcher{
		patterns: make([]*Pattern, 0, len(patterns)),
	}
	for _, p := range patterns {
		newp, err := NewPattern(p)
		if err != nil {
			if err == ErrEmptyPattern {
				continue
			}
			return nil, err
		}
		pm.patterns = append(pm.patterns, newp)
		if newp.exclusion {
			pm.exclusions = true
		}
	}
	return pm, nil
}

// Matches returns true if "file" matches any of the patterns
// and isn't excluded by any of the subsequent patterns.
//
// The "file" argument should be a slash-delimited path.
//
// Matches is not safe to call concurrently.
//
// Deprecated: This implementation is buggy (it only checks a single parent dir
// against the pattern) and will be removed soon. Use either
// MatchesOrParentMatches or MatchesUsingParentResults instead.
func (pm *PatternMatcher) Matches(file string) (bool, error) {
	matched := false
	file = filepath.FromSlash(file)
	parentPath := filepath.Dir(file)
	parentPathDirs := strings.Split(parentPath, string(os.PathSeparator))

	for _, pattern := range pm.patterns {
		// Skip evaluation if this is an inclusion and the filename
		// already matched the pattern, or it's an exclusion and it has
		// not matched the pattern yet.
		if pattern.exclusion != matched {
			continue
		}

		match := pattern.match(file)

		if !match && parentPath != "." {
			// Check to see if the pattern matches one of our parent dirs.
			if len(pattern.dirs) <= len(parentPathDirs) {
				match = pattern.match(strings.Join(parentPathDirs[:len(pattern.dirs)], string(os.PathSeparator)))
			}
		}

		if match {
			matched = !pattern.exclusion
		}
	}

	return matched, nil
}

// MatchesOrParentMatches returns true if "file" matches any of the patterns
// and isn't excluded by any of the subsequent patterns.
//
// The "file" argument should be a slash-delimited path.
//
// Matches is not safe to call concurrently.
func (pm *PatternMatcher) MatchesOrParentMatches(file string) (bool, error) {
	matched := false
	file = filepath.FromSlash(file)
	parentPath := filepath.Dir(file)
	parentPathDirs := strings.Split(parentPath, string(os.PathSeparator))

	for _, pattern := range pm.patterns {
		// Skip evaluation if this is an inclusion and the filename
		// already matched the pattern, or it's an exclusion and it has
		// not matched the pattern yet.
		if pattern.exclusion != matched {
			continue
		}

		match := pattern.match(file)

		if !match && parentPath != "." {
			// Check to see if the pattern matches one of our parent dirs.
			for i := range parentPathDirs {
				match = pattern.match(strings.Join(parentPathDirs[:i+1], string(os.PathSeparator)))
				if match {
					break
				}
			}
		}

		if match {
			matched = !pattern.exclusion
		}
	}

	return matched, nil
}

// MatchesUsingParentResult returns true if "file" matches any of the patterns
// and isn't excluded by any of the subsequent patterns. The functionality is
// the same as Matches, but as an optimization, the caller keeps track of
// whether the parent directory matched.
//
// The "file" argument should be a slash-delimited path.
//
// MatchesUsingParentResult is not safe to call concurrently.
//
// Deprecated: this function does behave correctly in some cases (see
// https://github.com/docker/buildx/issues/850).
//
// Use MatchesUsingParentResults instead.
func (pm *PatternMatcher) MatchesUsingParentResult(file string, parentMatched bool) (bool, error) {
	matched := parentMatched
	file = filepath.FromSlash(file)

	for _, pattern := range pm.patterns {
		// Skip evaluation if this is an inclusion and the filename
		// already matched the pattern, or it's an exclusion and it has
		// not matched the pattern yet.
		if pattern.exclusion != matched {
			continue
		}

		match := pattern.match(file)

		if match {
			matched = !pattern.exclusion
		}
	}
	return matched, nil
}

// MatchInfo tracks information about parent dir matches while traversing a
// filesystem. The zero value means nothing is known about the parents, so
// matching with it checks them too.
type MatchInfo struct {
	// last counts, from 1, the last pattern that matched the path or one of
	// its parent directories, and is 0 if none did.
	last int
	// known tells a path no pattern matched from the zero value.
	known bool
}

// LastMatch returns the index in Patterns of the last pattern that matched the
// path or one of its parent directories, or -1 if none did. When no pattern is
// a "!" one, it may be an earlier pattern that matched, as they all decide the
// same.
func (mi MatchInfo) LastMatch() int {
	return mi.last - 1
}

// MatchesUsingParentResults returns true if "file" matches any of the patterns
// and isn't excluded by any of the subsequent patterns. The functionality is
// the same as MatchesOrParentMatches, but as an optimization, the caller passes
// in the result of matching the parent directory.
//
// The "file" argument should be a slash-delimited path.
//
// MatchesUsingParentResults is not safe to call concurrently.
func (pm *PatternMatcher) MatchesUsingParentResults(file string, parentMatchInfo MatchInfo) (bool, MatchInfo, error) {
	if parentMatchInfo.last > len(pm.patterns) {
		return false, MatchInfo{}, errors.New("parent match info is from another matcher")
	}

	file = filepath.FromSlash(file)

	// The last pattern that matches the path or a parent directory decides.
	// The parents' patterns match here too, so only a later one can take over.
	info := MatchInfo{last: parentMatchInfo.last, known: true}
	if pm.exclusions || info.last == 0 {
		for i := len(pm.patterns); i > info.last; i-- {
			pattern := pm.patterns[i-1]
			if pattern.match(file) || (!parentMatchInfo.known && pattern.matchesParent(file)) {
				info.last = i
				break
			}
		}
	}
	matched := info.last > 0 && !pm.patterns[info.last-1].exclusion
	return matched, info, nil
}

// Exclusions returns true if any of the patterns define exclusions
func (pm *PatternMatcher) Exclusions() bool {
	return pm.exclusions
}

// Patterns returns array of active patterns
func (pm *PatternMatcher) Patterns() []*Pattern {
	return pm.patterns
}

// Pattern defines a single regexp used to filter file paths.
type Pattern struct {
	matchType      matchType
	cleanedPattern string
	dirs           []string
	regexp         *regexp.Regexp
	exclusion      bool

	// For globSuffixMatch: the literal text before and after the last "*",
	// and whether "**/" comes before that "*".
	globPrefix    string
	globSuffix    string
	globRecursive bool
}

var ErrEmptyPattern = errors.New("empty pattern")

func NewPattern(p string) (*Pattern, error) {
	// Eliminate leading and trailing whitespace.
	p = strings.TrimSpace(p)
	if p == "" {
		return nil, ErrEmptyPattern
	}
	p = filepath.Clean(p)
	newp := &Pattern{}
	if p[0] == '!' {
		if len(p) == 1 {
			return nil, errors.New("illegal exclusion pattern: \"!\"")
		}
		newp.exclusion = true
		p = p[1:]
	}
	// Do some syntax checking on the pattern.
	// filepath's Match() has some really weird rules that are inconsistent
	// so instead of trying to dup their logic, just call Match() for its
	// error state and if there is an error in the pattern return it.
	// If this becomes an issue we can remove this since its really only
	// needed in the error (syntax) case - which isn't really critical.
	if _, err := filepath.Match(p, "."); err != nil {
		return nil, err
	}
	newp.cleanedPattern = p
	newp.dirs = strings.Split(p, string(os.PathSeparator))
	// Compile now, so matching never writes to the pattern: walks match
	// against one pattern from several goroutines at once.
	if err := newp.compile(string(os.PathSeparator)); err != nil {
		return nil, filepath.ErrBadPattern
	}

	return newp, nil
}

type matchType int

const (
	unknownMatch matchType = iota
	exactMatch
	prefixMatch
	suffixMatch
	// globSuffixMatch is a pattern that would otherwise be a regexp, made of
	// literal text, one "*" or "**/*", then literal text within one path
	// element, such as "*.go", "dir/*.go" or "dir/**/*.go". Walks match every
	// path against every pattern, and comparing strings costs far less than
	// running a regexp.
	globSuffixMatch
	regexpMatch
)

func (p *Pattern) String() string {
	return p.cleanedPattern
}

// Exclusion returns true if this pattern defines exclusion
func (p *Pattern) Exclusion() bool {
	return p.exclusion
}

func (p *Pattern) Match(path string) (bool, error) {
	if p.match(path) {
		return !p.exclusion, nil
	}
	return false, nil
}

// matchesParent reports whether the pattern matches a parent directory of file.
func (p *Pattern) matchesParent(file string) bool {
	parentPath := filepath.Dir(file)
	if parentPath == "." {
		return false
	}
	parentPathDirs := strings.Split(parentPath, string(os.PathSeparator))
	for i := range parentPathDirs {
		if p.match(strings.Join(parentPathDirs[:i+1], string(os.PathSeparator))) {
			return true
		}
	}
	return false
}

func (p *Pattern) match(path string) bool {
	switch p.matchType {
	case exactMatch:
		return path == p.cleanedPattern
	case prefixMatch:
		// strip trailing **
		return strings.HasPrefix(path, p.cleanedPattern[:len(p.cleanedPattern)-2])
	case suffixMatch:
		// strip leading **
		suffix := p.cleanedPattern[2:]
		if strings.HasSuffix(path, suffix) {
			return true
		}
		// **/foo matches "foo"
		return suffix[0] == os.PathSeparator && path == suffix[1:]
	case globSuffixMatch:
		if len(path) < len(p.globPrefix)+len(p.globSuffix) ||
			!strings.HasPrefix(path, p.globPrefix) ||
			!strings.HasSuffix(path, p.globSuffix) {
			return false
		}
		middle := path[len(p.globPrefix) : len(path)-len(p.globSuffix)]
		lastSep := strings.LastIndexByte(middle, os.PathSeparator)
		if !p.globRecursive {
			// "*" stays within one path element
			return lastSep < 0
		}
		// "**/" matches whole path elements, as its regexp "(.*/)?" does,
		// whose "." matches anything but a newline
		return strings.IndexByte(middle[:lastSep+1], '\n') < 0
	case regexpMatch:
		return p.regexp.MatchString(path)
	}

	return false
}

func (p *Pattern) compile(sl string) error {
	regStr := "^"
	pattern := p.cleanedPattern
	// Go through the pattern and convert it to a regexp.
	// We use a scanner so we can support utf-8 chars.
	var scan scanner.Scanner
	scan.Init(strings.NewReader(pattern))

	escSL := sl
	if sl == `\` {
		escSL += `\`
	}

	p.matchType = exactMatch
	for i := 0; scan.Peek() != scanner.EOF; i++ {
		ch := scan.Next()

		if ch == '*' {
			if scan.Peek() == '*' {
				// is some flavor of "**"
				scan.Next()

				// Treat **/ as ** so eat the "/"
				if string(scan.Peek()) == sl {
					scan.Next()
				}

				if scan.Peek() == scanner.EOF {
					// is "**EOF" - to align with .gitignore just accept all
					if p.matchType == exactMatch {
						p.matchType = prefixMatch
					} else {
						regStr += ".*"
						p.matchType = regexpMatch
					}
				} else {
					// is "**"
					// Note that this allows for any # of /'s (even 0) because
					// the .* will eat everything, even /'s
					regStr += "(.*" + escSL + ")?"
					p.matchType = regexpMatch
				}

				if i == 0 {
					p.matchType = suffixMatch
				}
			} else {
				// is "*" so map it to anything but "/"
				regStr += "[^" + escSL + "]*"
				p.matchType = regexpMatch
			}
		} else if ch == '?' {
			// "?" is any char except "/"
			regStr += "[^" + escSL + "]"
			p.matchType = regexpMatch
		} else if shouldEscape(ch) {
			// Escape some regexp special chars that have no meaning
			// in golang's filepath.Match
			regStr += `\` + string(ch)
		} else if ch == '\\' {
			// escape next char. Note that a trailing \ in the pattern
			// will be left alone (but need to escape it)
			if sl == `\` {
				// On windows map "\" to "\\", meaning an escaped backslash,
				// and then just continue because filepath.Match on
				// Windows doesn't allow escaping at all
				regStr += escSL
				continue
			}
			if scan.Peek() != scanner.EOF {
				regStr += `\` + string(scan.Next())
				p.matchType = regexpMatch
			} else {
				regStr += `\`
			}
		} else if ch == '[' || ch == ']' {
			regStr += string(ch)
			p.matchType = regexpMatch
		} else {
			regStr += string(ch)
		}
	}

	if p.matchType != regexpMatch {
		return nil
	}
	if prefix, suffix, recursive, ok := globSuffixParts(pattern, sl); ok {
		p.matchType = globSuffixMatch
		p.globPrefix = prefix
		p.globSuffix = suffix
		p.globRecursive = recursive
		return nil
	}

	regStr += "$"

	re, err := regexp.Compile(regStr)
	if err != nil {
		return err
	}

	p.regexp = re
	p.matchType = regexpMatch
	return nil
}

// globSuffixParts splits a pattern of the globSuffixMatch shape into the
// literal text before and after its last "*", reporting whether "**" and a
// separator come right before that "*". ok is false for any other pattern.
func globSuffixParts(pattern, sl string) (prefix, suffix string, recursive, ok bool) {
	star := strings.LastIndexByte(pattern, '*')
	if star < 0 {
		return "", "", false, false
	}
	prefix, suffix = pattern[:star], pattern[star+1:]
	if strings.Contains(suffix, sl) {
		return "", "", false, false
	}
	prefix, recursive = strings.CutSuffix(prefix, "**"+sl)
	if !globLiteral(prefix, sl) || !globLiteral(suffix, sl) {
		return "", "", false, false
	}
	return prefix, suffix, recursive, true
}

// globLiteral reports whether a glob means every character of s as itself, so
// that comparing strings matches it. It doesn't mean "^" that way, which compile
// passes into the regexp unescaped, as an anchor.
//
// The regexp would also read some of the characters accepted here another way:
// "{", "|" and "}" aren't escaped, a leading byte order mark is dropped, and
// U+FFFD matches a byte that isn't UTF-8.
func globLiteral(s, sl string) bool {
	special := "*?[]^"
	if sl != `\` {
		// an escape, except on Windows, where it's the separator
		special += `\`
	}
	return !strings.ContainsAny(s, special)
}

// Matches returns true if file matches any of the patterns
// and isn't excluded by any of the subsequent patterns.
//
// This implementation is buggy (it only checks a single parent dir against the
// pattern) and will be removed soon. Use MatchesOrParentMatches instead.
func Matches(file string, patterns []string) (bool, error) {
	pm, err := New(patterns)
	if err != nil {
		return false, err
	}
	file = filepath.Clean(file)

	if file == "." {
		// Don't let them exclude everything, kind of silly.
		return false, nil
	}

	return pm.Matches(file)
}

// MatchesOrParentMatches returns true if file matches any of the patterns
// and isn't excluded by any of the subsequent patterns.
func MatchesOrParentMatches(file string, patterns []string) (bool, error) {
	pm, err := New(patterns)
	if err != nil {
		return false, err
	}
	file = filepath.Clean(file)

	if file == "." {
		// Don't let them exclude everything, kind of silly.
		return false, nil
	}

	return pm.MatchesOrParentMatches(file)
}
