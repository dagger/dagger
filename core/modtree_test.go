package core

import (
	"context"
	"testing"

	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

type ModTreePathTestSuite struct {
	suite.Suite
}

func TestModTreePath(t *testing.T) {
	testctx.New(t).RunTests(ModTreePathTestSuite{})
}

// Matching a workspace's module tree against include and exclude patterns runs
// a glob and an equality test per node and pattern, tens of thousands per
// session. The tests are not work worth tracing: they open no spans.
func TestModTreeMatchingOpensNoSpans(t *testing.T) {
	t.Parallel()
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	_, span := tp.Tracer("test").Start(t.Context(), "check")

	root := &ModTreeNode{}
	mod := &ModTreeNode{Parent: root, Name: "goTests"}
	leaf := &ModTreeNode{Parent: mod, Name: "unitTests"}
	for _, node := range []*ModTreeNode{mod, leaf} {
		_, err := node.Match([]string{"go-tests:unit-tests", "lint", "**:lint"})
		require.NoError(t, err)
	}
	_, err := leaf.Path().Glob(LatestNamer, "other:*")
	require.NoError(t, err)
	NewModTreePath("goTests:integration").Contains(LatestNamer, leaf.Path())
	leaf.Path().Equals(LatestNamer, NewModTreePath("go-tests:lint"))
	span.End()

	ended := rec.Ended()
	require.Len(t, ended, 1, "only the caller's own span")
	require.Equal(t, "check", ended[0].Name())
}

func TestModTreeCommandNamePreservesQualifiedPath(t *testing.T) {
	root := &ModTreeNode{
		Parent:        &ModTreeNode{},
		Name:          "myProjectDev",
		WorkspaceMain: true,
	}
	node := &ModTreeNode{Parent: &ModTreeNode{Parent: root, Name: "unitTests"}, Name: "verify"}
	require.Equal(t, "unit-tests:verify", node.CommandName())
	require.Equal(t, "my-project-dev:unit-tests:verify", node.PathString())
	require.Equal(t, "unit-tests:verify", node.Clone().CommandName())
	root.WorkspaceMain = false
	require.Equal(t, "my-project-dev:unit-tests:verify", node.CommandName())
}

func (s *ModTreePathTestSuite) TestIsParentOf(ctx context.Context, t *testctx.T) {
	testCases := []struct {
		name     string
		parent   ModTreePath
		child    ModTreePath
		expected bool
	}{
		{
			name:     "direct parent",
			parent:   ModTreePath{"foo"},
			child:    ModTreePath{"foo", "bar"},
			expected: true,
		},
		{
			name:     "grandparent",
			parent:   ModTreePath{"foo"},
			child:    ModTreePath{"foo", "bar", "baz"},
			expected: true,
		},
		{
			name:     "same path",
			parent:   ModTreePath{"foo", "bar"},
			child:    ModTreePath{"foo", "bar"},
			expected: true,
		},
		{
			name:     "child is shorter - not parent",
			parent:   ModTreePath{"foo", "bar"},
			child:    ModTreePath{"foo"},
			expected: false,
		},
		{
			name:     "different root - not parent",
			parent:   ModTreePath{"foo"},
			child:    ModTreePath{"bar", "baz"},
			expected: false,
		},
		{
			name:     "different middle segment - not parent",
			parent:   ModTreePath{"foo", "bar"},
			child:    ModTreePath{"foo", "baz", "qux"},
			expected: false,
		},
		{
			name:     "empty parent of non-empty",
			parent:   ModTreePath{},
			child:    ModTreePath{"foo"},
			expected: true,
		},
		{
			name:     "empty contains empty",
			parent:   ModTreePath{},
			child:    ModTreePath{},
			expected: true,
		},
		{
			name:     "api case parent with cli case child",
			parent:   ModTreePath{"fooBar"},
			child:    ModTreePath{"foo-bar", "baz"},
			expected: true,
		},
		{
			name:     "cli case parent with api case child",
			parent:   ModTreePath{"foo-bar"},
			child:    ModTreePath{"fooBar", "baz"},
			expected: true,
		},
		{
			name:     "mixed case - api parent segments with cli child segments",
			parent:   ModTreePath{"myService", "getUserInfo"},
			child:    ModTreePath{"my-service", "get-user-info", "by-id"},
			expected: true,
		},
		{
			name:     "mixed case - cli parent segments with api child segments",
			parent:   ModTreePath{"my-service", "get-user-info"},
			child:    ModTreePath{"myService", "getUserInfo", "byId"},
			expected: true,
		},
		{
			name:     "complex mixed case matching",
			parent:   ModTreePath{"fooBar", "bazQux"},
			child:    ModTreePath{"foo-bar", "baz-qux", "test-case"},
			expected: true,
		},
		{
			name:     "complex mixed case matching reversed",
			parent:   ModTreePath{"foo-bar", "baz-qux"},
			child:    ModTreePath{"fooBar", "bazQux", "testCase"},
			expected: true,
		},
		{
			name:     "case mismatch but same structure",
			parent:   ModTreePath{"FooBar"},
			child:    ModTreePath{"fooBar", "child"},
			expected: true,
		},
		{
			name:     "case mismatch cli case",
			parent:   ModTreePath{"FooBar"},
			child:    ModTreePath{"foo-bar", "child"},
			expected: true,
		},
		{
			name:     "deeply nested with mixed cases",
			parent:   ModTreePath{"api"},
			child:    ModTreePath{"api", "myService", "get-user-info", "byId"},
			expected: true,
		},
		{
			name:     "mixed case mismatch - not parent",
			parent:   ModTreePath{"fooBar", "wrongSegment"},
			child:    ModTreePath{"foo-bar", "baz-qux", "test"},
			expected: false,
		},
	}

	for _, tc := range testCases {
		for _, namer := range []Namer{LegacyNamer, LatestNamer} {
			s.Run(tc.name, func() {
				result := tc.parent.Contains(namer, tc.child)
				require.Equal(s.T(), tc.expected, result, "parent: %v, child: %v, legacy: %v", tc.parent, tc.child, namer.Legacy())
			})
		}
	}
}

func (s *ModTreePathTestSuite) TestGlob(ctx context.Context, t *testctx.T) {
	testCases := []struct {
		name     string
		path     ModTreePath
		pattern  string
		expected bool
	}{
		{
			name:     "exact match api case",
			path:     ModTreePath{"foo", "bar", "baz"},
			pattern:  "foo:bar:baz",
			expected: true,
		},
		{
			name:     "exact match cli case",
			path:     ModTreePath{"fooBar", "bazQux"},
			pattern:  "foo-bar:baz-qux",
			expected: true,
		},
		{
			name:     "api case path with cli case pattern",
			path:     ModTreePath{"fooBar", "bazQux"},
			pattern:  "foo-bar:baz-qux",
			expected: true,
		},
		{
			name:     "cli case path with api case pattern",
			path:     ModTreePath{"foo-bar", "baz-qux"},
			pattern:  "fooBar:bazQux",
			expected: true,
		},
		{
			name:     "mixed case - api path segment with cli pattern segment",
			path:     ModTreePath{"fooBar", "baz"},
			pattern:  "foo-bar:baz",
			expected: true,
		},
		{
			name:     "mixed case - cli path segment with api pattern segment",
			path:     ModTreePath{"foo-bar", "qux"},
			pattern:  "fooBar:qux",
			expected: true,
		},
		{
			name:     "complex mixed case matching",
			path:     ModTreePath{"myService", "getUserInfo", "byId"},
			pattern:  "my-service:get-user-info:by-id",
			expected: true,
		},
		{
			name:     "complex mixed case matching reversed",
			path:     ModTreePath{"my-service", "get-user-info", "by-id"},
			pattern:  "myService:getUserInfo:byId",
			expected: true,
		},
		{
			name:     "wildcard single segment",
			path:     ModTreePath{"foo", "bar", "baz"},
			pattern:  "foo:*:baz",
			expected: true,
		},
		{
			name:     "wildcard multiple segments",
			path:     ModTreePath{"foo", "bar", "baz", "qux"},
			pattern:  "foo:**:qux",
			expected: true,
		},
		{
			name:     "wildcard at end",
			path:     ModTreePath{"foo", "bar", "baz"},
			pattern:  "foo:bar:*",
			expected: true,
		},
		{
			name:     "wildcard at beginning",
			path:     ModTreePath{"foo", "bar", "baz"},
			pattern:  "*:bar:baz",
			expected: true,
		},
		{
			name:     "double wildcard matches zero segments",
			path:     ModTreePath{"foo", "bar"},
			pattern:  "foo:**:bar",
			expected: true,
		},
		{
			name:     "double wildcard matches multiple segments",
			path:     ModTreePath{"foo", "a", "b", "c", "bar"},
			pattern:  "foo:**:bar",
			expected: true,
		},
		{
			name:     "wildcard with cli case path and api case pattern",
			path:     ModTreePath{"foo-bar", "baz-qux", "test"},
			pattern:  "fooBar:*:test",
			expected: true,
		},
		{
			name:     "wildcard with api case path and cli case pattern",
			path:     ModTreePath{"fooBar", "bazQux", "test"},
			pattern:  "foo-bar:*:test",
			expected: true,
		},
		{
			name:     "no match - different segment",
			path:     ModTreePath{"foo", "bar", "baz"},
			pattern:  "foo:wrong:baz",
			expected: false,
		},
		{
			name:     "no match - too few segments",
			path:     ModTreePath{"foo", "bar"},
			pattern:  "foo:bar:baz",
			expected: false,
		},
		{
			name:     "no match - too many segments",
			path:     ModTreePath{"foo", "bar", "baz", "extra"},
			pattern:  "foo:bar:baz",
			expected: false,
		},
		{
			name:     "wildcard with partial match",
			path:     ModTreePath{"fooBar", "bazQux"},
			pattern:  "foo*:*qux",
			expected: true,
		},
		{
			name:     "wildcard with partial match cli case",
			path:     ModTreePath{"foo-bar", "baz-qux"},
			pattern:  "foo*:*qux",
			expected: true,
		},
		{
			name:     "question mark wildcard",
			path:     ModTreePath{"foo", "bar"},
			pattern:  "fo?:ba?",
			expected: true,
		},
		{
			name:     "complex pattern with multiple wildcards",
			path:     ModTreePath{"service", "api", "v1", "users", "list"},
			pattern:  "service:**:users:*",
			expected: true,
		},
		{
			name:     "complex pattern with mixed cases",
			path:     ModTreePath{"myService", "api", "v1", "userInfo", "list"},
			pattern:  "my-service:**:user-info:*",
			expected: true,
		},
		{
			name:     "empty path with empty pattern",
			path:     ModTreePath{},
			pattern:  "",
			expected: true,
		},
		{
			name:     "single segment path",
			path:     ModTreePath{"foo"},
			pattern:  "foo",
			expected: true,
		},
		{
			name:     "single segment path cli case with api pattern",
			path:     ModTreePath{"foo-bar"},
			pattern:  "fooBar",
			expected: true,
		},
		{
			name:     "single segment path api case with cli pattern",
			path:     ModTreePath{"fooBar"},
			pattern:  "foo-bar",
			expected: true,
		},
		{
			name:     "case insensitive through api case conversion",
			path:     ModTreePath{"FooBar"},
			pattern:  "fooBar",
			expected: true,
		},
		{
			name:     "case insensitive through cli case conversion",
			path:     ModTreePath{"FooBar"},
			pattern:  "foo-bar",
			expected: true,
		},
	}

	for _, tc := range testCases {
		for _, namer := range []Namer{LegacyNamer, LatestNamer} {
			s.Run(tc.name, func() {
				result, err := tc.path.Glob(namer, tc.pattern)
				require.NoError(s.T(), err)
				require.Equal(s.T(), tc.expected, result, "path: %v, pattern: %s, legacy: %v", tc.path, tc.pattern, namer.Legacy())
			})
		}
	}
}

// referencePath is Path as it was written: recursive, one new slice per level.
func referencePath(node *ModTreeNode) ModTreePath {
	if node.Parent == nil {
		return nil
	}
	if node.CollectionDimension != nil {
		return referencePath(node.Parent)
	}
	var path ModTreePath
	path = append(path, referencePath(node.Parent)...)
	path = append(path, node.Name)
	return path
}

// Path and the CLI paths made from it are the same for every chain of plain
// and collection-item nodes, a module's workspace-main flag included.
func TestModTreeNodePathsMatchTheRecursiveDefinition(t *testing.T) {
	item := &ArtifactDimension{Identifier: "GoModules", CollectionType: "GoModules"}
	// every chain of up to six nodes below the root, each plain or an item
	for length := range 7 {
		for shape := range 1 << length {
			for _, workspaceMain := range []bool{false, true} {
				node := &ModTreeNode{}
				for i := range length {
					child := &ModTreeNode{Name: []string{"fooBar", "baz", "HTTPServer", "get", "x_y", "last"}[i], Parent: node}
					if shape&(1<<i) != 0 {
						child.CollectionDimension = item
					}
					if i == 0 {
						child.WorkspaceMain = workspaceMain
					}
					node = child
				}
				want := referencePath(node)
				require.Equal(t, want, node.Path(), "length %d shape %b", length, shape)
				require.Equal(t, len(want), node.pathLen())
				wantCLI := want.CliCase(LatestNamer)
				wantCommand := wantCLI
				if workspaceMain && len(want) > 0 {
					wantCommand = node.CommandPath().CliCase(LatestNamer)
				}
				cli, command := node.cliPaths()
				require.Equal(t, node.CLIPath(), cli)
				require.Equal(t, node.CommandCLIPath(), command)
				require.Equal(t, wantCLI, cli)
				require.Equal(t, wantCommand, command)
			}
		}
	}
}
