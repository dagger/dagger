package core

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
)

func gitSparseReadFixture(dir string, include []string, files []string, dirs ...string) *GitSparseRead {
	return &GitSparseRead{Dir: dir, Include: include, Files: files, Dirs: dirs}
}

// A read's own directory is the one its source's directory call selects, ":"
// and ".." included.
func TestGitSparseReadOfCallDir(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = dagql.ContextWithCache(ctx, cache)

	text := func(s string) *dagql.ResultCallLiteral {
		return &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindString, StringValue: s}
	}
	list := func(items ...string) *dagql.ResultCallLiteral {
		lit := &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindList}
		for _, item := range items {
			lit.ListItems = append(lit.ListItems, text(item))
		}
		return lit
	}
	ref := func(call *dagql.ResultCall) *dagql.ResultCallRef {
		return &dagql.ResultCallRef{Call: call}
	}
	tree := &dagql.ResultCall{
		Field:    gitSparseFilesField,
		Receiver: ref(&dagql.ResultCall{Field: "git"}),
		Args:     []*dagql.ResultCallArg{{Name: "files", Value: list()}, {Name: "dirs", Value: list()}},
	}
	readOf := func(source *dagql.ResultCall) *dagql.ResultCall {
		return &dagql.ResultCall{
			Field:    "withDirectory",
			Receiver: ref(&dagql.ResultCall{Field: "directory"}),
			Args: []*dagql.ResultCallArg{
				{Name: "path", Value: text("/")},
				{Name: "source", Value: &dagql.ResultCallLiteral{
					Kind: dagql.ResultCallLiteralKindResultRef, ResultRef: ref(source),
				}},
			},
		}
	}

	read, err := GitSparseReadOfCall(ctx, readOf(tree))
	require.NoError(t, err)
	require.NotNil(t, read)
	require.Empty(t, read.Dir)
	require.Same(t, tree, read.Tree.Call)
	for path, dir := range map[string]string{"a": "a", "/a/b/": "a/b", "a/..": "", ".": "", ":": ""} {
		read, err := GitSparseReadOfCall(ctx, readOf(&dagql.ResultCall{
			Field:    "directory",
			Receiver: ref(tree),
			Args:     []*dagql.ResultCallArg{{Name: "path", Value: text(path)}},
		}))
		require.NoError(t, err, path)
		require.NotNil(t, read, path)
		require.Equal(t, dir, read.Dir, path)
		require.Same(t, tree, read.Tree.Call, path)
	}
}

func TestGitSparseReadNarrow(t *testing.T) {
	t.Parallel()
	const (
		rootAttrs = "100644 0000000000000000000000000000000000000001 .gitattributes"
		aMain     = "100644 0000000000000000000000000000000000000002 a/main.txt"
		aLink     = "120000 0000000000000000000000000000000000000003 a/link"
		bMain     = "100644 0000000000000000000000000000000000000004 b/main.txt"
		bAttrs    = "100644 0000000000000000000000000000000000000005 b/.gitattributes"
		deep      = "100755 0000000000000000000000000000000000000006 b/c/run.sh"
		linkDir   = "120000 0000000000000000000000000000000000000007 lnk"
	)
	read := gitSparseReadFixture("", []string{"a/**", "b/**", "lnk"},
		[]string{rootAttrs, aLink, aMain, bAttrs, deep, bMain, linkDir},
		"a", "b", "b/c", "b/empty")

	for _, test := range []struct {
		path        string
		files, dirs []string
	}{
		{"a", []string{rootAttrs, aLink, aMain}, []string{"a"}},
		// The attributes above a path apply to it.
		{"b/c", []string{rootAttrs, bAttrs, deep}, []string{"b", "b/c"}},
		{"/b/c/", []string{rootAttrs, bAttrs, deep}, []string{"b", "b/c"}},
		{"a/main.txt", []string{rootAttrs, aMain}, []string{"a"}},
		// ".." and a trailing "/" are cleaned away, as the selectors do.
		{"b/../a/", []string{rootAttrs, aLink, aMain}, []string{"a"}},
		{"b/empty", []string{rootAttrs, bAttrs}, []string{"b", "b/empty"}},
		{"missing", []string{rootAttrs}, nil},
	} {
		narrowed, ok := read.Narrow(test.path)
		require.True(t, ok, test.path)
		require.Equal(t, test.files, narrowed.Files, test.path)
		require.Equal(t, test.dirs, narrowed.Dirs, test.path)

		// Narrowing what a path narrowed to leaves it as it is.
		again := gitSparseReadFixture("", read.Include, narrowed.Files, narrowed.Dirs...)
		_, ok = again.Narrow(test.path)
		require.False(t, ok, "%s narrowed again", test.path)
	}

	// The read's own directory, and paths only the whole read answers for:
	// through a link, through a file and a link itself.
	for _, path := range []string{"", ".", "/", "a/..", "lnk", "lnk/x", "a/link", "a/main.txt/x"} {
		_, ok := read.Narrow(path)
		require.False(t, ok, "%q", path)
	}

	// ":" is the directory itself to Directory.directory alone.
	require.True(t, SubdirectoryIsSelf(":"))
	require.False(t, SubdirectoryIsSelf("a"))

	// A read that selects one directory narrows nothing for it.
	_, ok := gitSparseReadFixture("", []string{"a/**"}, []string{aLink, aMain}, "a").Narrow("a")
	require.False(t, ok)

	// A read of a directory narrows within it, keeping the attributes above.
	sub := gitSparseReadFixture("b", []string{"**"}, []string{rootAttrs, bAttrs, deep, bMain}, "b", "b/c")
	narrowed, ok := sub.Narrow("c")
	require.True(t, ok)
	require.Equal(t, []string{rootAttrs, bAttrs, deep}, narrowed.Files)
	require.Equal(t, []string{"b", "b/c"}, narrowed.Dirs)

	// A directory's user names are read from etc at the read's root, which a
	// narrowed read doesn't have.
	for _, entry := range []string{
		"100644 0000000000000000000000000000000000000008 etc/passwd",
		"100644 0000000000000000000000000000000000000009 etc/group",
		"120000 0000000000000000000000000000000000000010 etc",
	} {
		_, ok := gitSparseReadFixture("", []string{"**"}, []string{aMain, entry}, "a").Narrow("a")
		require.False(t, ok, entry)
	}
}

func TestGitSparseReadExists(t *testing.T) {
	t.Parallel()
	read := gitSparseReadFixture("", []string{"a/**/*.go", "b/**"},
		[]string{
			"100644 0000000000000000000000000000000000000001 .gitattributes",
			"100644 0000000000000000000000000000000000000002 a/main.go",
			"100644 0000000000000000000000000000000000000003 b/file",
			"120000 0000000000000000000000000000000000000004 b/link",
		},
		"a", "b", "b/empty")

	for _, test := range []struct {
		path             string
		expected         ExistsType
		exists, answered bool
	}{
		{"a", "", true, true},
		{"/a/main.go", ExistsTypeRegular, true, true},
		{"a/main.go", ExistsTypeDirectory, false, true},
		{"a", ExistsTypeDirectory, true, true},
		{"b/empty", ExistsTypeDirectory, true, true},
		{".", ExistsTypeDirectory, true, true},
		{"", "", false, true},
		// The filter leaves it out of the read.
		{".gitattributes", "", false, true},
		{"b/missing", "", false, true},
		{"missing/x", "", false, true},
		// ".." and a trailing "/" are cleaned away, as Directory.exists does.
		{"a/../b", ExistsTypeDirectory, true, true},
		{"b/file/", ExistsTypeRegular, true, true},
		{"missing/..", ExistsTypeDirectory, true, true},
		{":", "", false, true},
		// Only the files say: through a link or through a file.
		{"b/link", "", false, false},
		{"b/link/x", "", false, false},
		{"b/file/x", "", false, false},
		{"a", "BOGUS_TYPE", false, false},
	} {
		exists, answered, err := read.Exists(test.path, test.expected)
		require.NoError(t, err)
		require.Equal(t, test.answered, answered, "%q %s", test.path, test.expected)
		require.Equal(t, test.exists, exists, "%q %s", test.path, test.expected)
	}
}
