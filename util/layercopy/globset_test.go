package layercopy

import (
	"math/rand"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// referenceMatcher is the matcher for filter that asks patternmatcher alone,
// which a globSet has to answer as.
func referenceMatcher(t testing.TB, filter Filter) *matcher {
	m, err := newMatcher("", "", filter)
	require.NoError(t, err)
	m.includeSet, m.excludeSet = nil, nil
	return m
}

// requireSameAnswers requires newMatcher's matcher for filter to answer as
// patternmatcher does, for a tree with the entries (a name with a slash after
// it is a directory), and returns the matcher. It compares what each selects
// of the tree, which is every path asked with its parent's result, and each
// path asked without one. It returns nil when filter is not valid.
func requireSameAnswers(t testing.TB, filter Filter, entries []string) *matcher {
	m, err := newMatcher("", "", filter)
	if err != nil {
		return nil
	}
	ref := referenceMatcher(t, filter)

	// patternmatcher compiles a pattern when it first matches a path, so a
	// pattern it can't compile is an error of the selection, for both.
	tree := NewPathTree(entries)
	wantFiles, wantDirs, wantErr := tree.selectedBy(ref, "")
	files, dirs, err := tree.selectedBy(m, "")
	require.Equal(t, wantErr, err, "error of the selection by %+v", filter)
	require.Equal(t, wantFiles, files, "files selected by %+v", filter)
	require.Equal(t, wantDirs, dirs, "directories selected by %+v", filter)

	for _, e := range entries {
		rel, isDir := strings.CutSuffix(e, "/")
		want, _, wantErr := ref.includePath(rel, "", isDir, matchState{})
		got, _, err := m.includePath(rel, "", isDir, matchState{})
		require.Equal(t, wantErr, err)
		require.Equal(t, want, got, "%q without the result of its parent, for %+v", rel, filter)
	}
	return m
}

var globSetTree = []string{
	"go.mod", "go.sum", "main.go", "main_test.go", "README.md", "default.pgo",
	"vendor/modules.txt", "vendor/modules.txt.orig", "vendor/x/y.go",
	"pkg/x/x.go", "pkg/x/x_test.go", "pkg/x/x.syso", "pkg/x/default.pgo", "pkg/x/go.mod",
	"pkg/x/testdata/data.go", "pkg/x/gen.go/inner.txt", "pkg/x/gen.go/inner.go",
	"pkg/y/y.go", "pkg/y/sub/z.go", "pkg/y/sub/z_test.go", "pkg/y/empty/",
	"mod/go.mod", "mod/go.sum", "mod/vendor/modules.txt", "mod/main.go",
	"a b/c d.go", "d+e/(x).go", "a$/b.go", "x{1}/y|z.go",
	"dir/a\nb.go", "dir/\xff.go", "dir/é.go", "dir/plain.go",
	"a/b/c/d.go", "a/b.go", "a/c.txt",
	".hidden/x.go", ".hidden.go",
}

// TestGlobSet checks that globSet answers as patternmatcher does, on pattern
// lists of each form it takes and each it leaves to patternmatcher.
func TestGlobSet(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name                     string
		include, exclude         []string
		includeFast, excludeFast bool
		entries                  []string
	}{
		{name: "a literal path", include: []string{"go.mod"}, includeFast: true},
		{name: "literal paths below directories", include: []string{"go.mod", "pkg/x/default.pgo", "pkg/y"}, includeFast: true},
		{name: "a glob in a directory", include: []string{"pkg/x/*.go"}, exclude: []string{"pkg/x/*_test.go"}, includeFast: true, excludeFast: true},
		{
			name: "the lists of a Go module's closure",
			include: []string{
				"**/go.mod", "**/go.sum", "**/go.work", "**/go.work.sum", "**/vendor/modules.txt",
				"pkg/x/*.go", "pkg/x/*.syso", "pkg/x/default.pgo", "pkg/y/**",
			},
			exclude:     []string{"pkg/x/*_test.go", "pkg/y/sub/*_test.go"},
			includeFast: true, excludeFast: true,
		},
		{name: "everything below a directory", include: []string{"pkg/y/**"}, exclude: []string{"pkg/y/sub/**"}, includeFast: true, excludeFast: true},
		{name: "a path at the end", include: []string{"**/modules.txt", "**/x/y.go", "**/pkg"}, includeFast: true},
		{name: "stars in a name", include: []string{"pkg/x/x*", "pkg/x/*.go", "pkg/x/*_test*", "pkg/x/*x*.s*", "*.md", "pkg/y/*", "dir/*"}, includeFast: true},
		{name: "stars at the root", include: []string{"*.go", "*"}, exclude: []string{"*_test.go", ".*"}, includeFast: true, excludeFast: true},
		{name: "a directory the glob matches", include: []string{"pkg/x/*.go"}, includeFast: true},
		{name: "patterns that are cleaned", include: []string{"./go.mod", "pkg//x/*.go", "pkg/x/../y/*.go", "pkg/y/", " go.sum ", "mod/./vendor/**"}, includeFast: true},
		{name: "characters that are regexp syntax", include: []string{"d+e/*.go", "d+e/(x).go", "a$/*", "x{1}/y|z.go", "a b/*.go"}, includeFast: true},
		{name: "names with a newline, a byte that is not UTF-8 and a rune above ASCII", include: []string{"dir/*.go"}, includeFast: true},
		{name: "duplicates", include: []string{"go.mod", "go.mod", "pkg/x/*.go", "pkg/x/*.go", "**/go.sum", "**/go.sum"}, includeFast: true},
		{name: "a pattern that is blank", include: []string{" "}, includeFast: true},
		{name: "an exclusion only", exclude: []string{"pkg/x/*.go", "**/go.sum", "mod/**", "go.mod"}, excludeFast: true},

		{name: "a glob of any depth", include: []string{"**/*.go"}},
		{name: "a glob of any depth in the excludes", include: []string{"pkg/x/*.go", "**/go.mod"}, exclude: []string{"**/*_test.go"}, includeFast: true},
		{name: "a ** in the middle", include: []string{"pkg/**/z.go"}},
		{name: "a bare **", include: []string{"**"}},
		{name: "a ** that ends a name", include: []string{"pkg/x/x**", "pkg/y/**.go"}},
		{name: "a star in a directory", include: []string{"pkg/*/x.go", "*/go.mod"}},
		{name: "a question mark", include: []string{"pkg/x/?.go"}},
		{name: "a class", include: []string{"pkg/x/[xy].go", "dir/[[]x]"}},
		{name: "an escape", include: []string{`a\$/*`, `d\+e/*`}},
		{name: "a caret", include: []string{"a^b/*", "^go.mod"}},
		{name: "an exclusion in the includes", include: []string{"pkg/**", "!pkg/x/**"}},
		{name: "an exclusion after a match", include: []string{"pkg/x/*.go", "!pkg/x/x.go", "pkg/x/x.go"}},
		{name: "a leading slash", include: []string{"/pkg/x/*.go", "/go.mod"}},
		{name: "a leading slash and a glob in the root", include: []string{"/*.go"}},
		{name: "a leading slash and a glob in the root, excluded", include: []string{"*.go", "pkg/x/*.go"}, exclude: []string{"/*.go"}, includeFast: true},
		{name: "a leading slash and a star", include: []string{"/*"}},
		{name: "a pattern patternmatcher can't compile", include: []string{"*[z-a]"}},
		{name: "a dot", include: []string{"."}, exclude: []string{"a/.."}},
		{name: "a name above ASCII", include: []string{"dir/é*", "dir/é.go"}},
		{name: "a ** after **/", include: []string{"**/**", "**/pkg/**"}},
		{name: "nothing", include: []string{"missing/*.go", "missing", "missing/**", "**/missing"}, includeFast: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entries := tc.entries
			if entries == nil {
				entries = globSetTree
			}
			m := requireSameAnswers(t, Filter{Include: tc.include, Exclude: tc.exclude}, entries)
			require.NotNil(t, m)
			require.Equal(t, tc.includeFast, m.includeSet != nil, "include list on the fast path")
			require.Equal(t, tc.excludeFast, m.excludeSet != nil, "exclude list on the fast path")
		})
	}
}

// TestGlobSetClosureSelection pins what a Go module's closure lists select, so
// that the tests above can't be agreeing about a wrong answer: patternmatcher
// is the reference, and this is what it says.
func TestGlobSetClosureSelection(t *testing.T) {
	t.Parallel()

	files, dirs, err := NewPathTree(globSetTree).SelectedPaths("", Filter{
		Include: []string{
			"**/go.mod", "**/go.sum", "**/vendor/modules.txt",
			"pkg/x/*.go", "pkg/x/*.syso", "pkg/x/default.pgo", "pkg/y/**",
		},
		Exclude: []string{"pkg/x/*_test.go", "pkg/y/sub/*_test.go"},
	})
	require.NoError(t, err)
	// pkg/x/gen.go is a directory the glob matches, so what is in it is
	// selected as well.
	require.Equal(t, []string{
		"go.mod", "go.sum",
		"mod/go.mod", "mod/go.sum", "mod/vendor/modules.txt",
		"pkg/x/default.pgo", "pkg/x/gen.go/inner.go", "pkg/x/gen.go/inner.txt", "pkg/x/go.mod", "pkg/x/x.go", "pkg/x/x.syso",
		"pkg/y/sub/z.go", "pkg/y/y.go",
		"vendor/modules.txt",
	}, files)
	require.Equal(t, []string{"pkg/x/gen.go", "pkg/y/empty", "pkg/y/sub"}, dirs)
}

// randomPatterns makes pattern lists and trees out of a few names, so that
// patterns and paths meet often.
type randomPatterns struct{ rng *rand.Rand }

var (
	randomNames = []string{"a", "b", "c", "a.go", "b.go", "x_test.go", "go.mod", "go.sum", "vendor", "modules.txt", "dir", "A.go", "a b", "é.go", "d+e", "(x)", "a$", "x.go"}
	randomDirs  = []string{"a", "b", "dir", "vendor", "x.go", "a/b", "d+e"}
	randomGlobs = []string{"*.go", "*_test.go", "a*", "*", "a*b*", "*a*", "x*.go", "*.syso", "default.pgo", "**", "?.go", "[ab].go", "a^b", `a\*`, "é*", "*é", "a**", "**.go"}
	randomOdd   = []string{"/a", "/*.go", "/*", "*[z-a]", "./a", "a/", "a//b", "a/../b", "", " a ", "a/**/b", "**/*.go", "**/a/**", ".", "..", "*/a", "a/*/b", "a/b/"}
)

func (r randomPatterns) pick(from []string) string { return from[r.rng.Intn(len(from))] }

func (r randomPatterns) dir() string {
	if r.rng.Intn(4) == 0 {
		return r.pick(randomDirs) + "/" + r.pick(randomDirs)
	}
	return r.pick(randomDirs)
}

func (r randomPatterns) pattern() string {
	switch r.rng.Intn(14) {
	case 0, 1, 2:
		return r.dir() + "/" + r.pick(randomGlobs)
	case 3:
		return r.dir() + "/" + r.pick(randomNames)
	case 4:
		return "**/" + r.pick(randomNames)
	case 5:
		return "**/vendor/modules.txt"
	case 6:
		return r.dir() + "/**"
	case 7:
		return r.pick(randomGlobs)
	case 8:
		return r.pick(randomNames)
	case 9:
		return "!" + r.dir() + "/" + r.pick(randomNames)
	case 10:
		return r.pick(randomOdd)
	case 11:
		return r.dir() + "/" + r.pick(randomNames) + "/" + r.pick(randomGlobs)
	default:
		return r.dir() + "/" + r.pick(randomNames)
	}
}

func (r randomPatterns) list(max int) []string {
	var l []string
	for i, n := 0, r.rng.Intn(max+1); i < n; i++ {
		l = append(l, r.pattern())
	}
	return l
}

func (r randomPatterns) tree() []string {
	var e []string
	for i, n := 0, 5+r.rng.Intn(30); i < n; i++ {
		p := r.dir()
		if r.rng.Intn(3) == 0 {
			p += "/" + r.pick(randomDirs)
		}
		if r.rng.Intn(5) == 0 {
			e = append(e, p+"/")
			continue
		}
		e = append(e, p+"/"+r.pick(randomNames))
		if r.rng.Intn(6) == 0 {
			e = append(e, r.pick(randomNames))
		}
	}
	return e
}

// TestGlobSetRandom compares globSet with patternmatcher on pattern lists and
// trees made at random with a fixed seed. FuzzGlobSet takes it further.
func TestGlobSetRandom(t *testing.T) {
	t.Parallel()

	r := randomPatterns{rand.New(rand.NewSource(1))}
	onSets := 0
	const filters = 2000
	for range filters {
		filter := Filter{Include: r.list(8), Exclude: r.list(4)}
		if r.rng.Intn(3) == 0 {
			filter.Include = nil
		}
		m := requireSameAnswers(t, filter, r.tree())
		if m != nil && (m.includeSet != nil || m.excludeSet != nil) {
			onSets++
		}
	}
	// The lists on a globSet are what this tests.
	require.Greater(t, onSets, filters/4)
}

// FuzzGlobSet compares globSet with patternmatcher on lists of patterns and a
// tree that the fuzzer makes, a pattern or an entry to a line.
func FuzzGlobSet(f *testing.F) {
	f.Add("pkg/x/*.go\n**/go.mod\npkg/y/**", "pkg/x/*_test.go", strings.Join(globSetTree, "\n"))
	f.Add("a/*\n!a/b", "", "a/b\na/c\nb/")
	f.Add("**/a\na/**", "*.go", "a\nb/a\na/b/c\nb.go")
	f.Add("*.go", "/*.go", "main.go\nx.go/\nx.go/y")
	f.Add("*[z-a]", "", "a")
	f.Fuzz(func(t *testing.T, include, exclude, entries string) {
		lines := func(s string) []string {
			if s == "" {
				return nil
			}
			return strings.Split(s, "\n")
		}
		var tree []string
		for _, e := range lines(entries) {
			// A path is clean, and has no empty name.
			if e == "" || e == "/" || path.Clean(strings.TrimSuffix(e, "/")) != strings.TrimSuffix(e, "/") || strings.HasPrefix(e, "/") || strings.HasPrefix(e, "../") || e == ".." || e == "." {
				continue
			}
			tree = append(tree, e)
		}
		slices.Sort(tree)
		requireSameAnswers(t, Filter{Include: lines(include), Exclude: lines(exclude)}, tree)
	})
}
