package schema

import (
	"maps"
	"strings"
	"testing"

	"github.com/dagger/dagger/dagql/call"
	"github.com/stretchr/testify/require"
)

func TestLocateRootedPath(t *testing.T) {
	t.Parallel()
	const root, cwd = "/src/workspace", "app"
	for arg, want := range map[string]rootedPath{
		".":                     {path: "app"},
		"main.go":               {path: "app/main.go"},
		"..":                    {path: "."},
		"/src/workspace":        {path: "."},
		"/src/workspace/":       {path: "."},
		"/src/workspace/go.mod": {path: "go.mod"},
		// A path that leaves the project, whichever way it is written.
		"../../lib":              {path: "src/lib", outside: true},
		"/src/workspace/../lib":  {path: "src/lib", outside: true},
		"/tmp/notes.md":          {path: "tmp/notes.md", outside: true},
		"/src/workspace-2/a":     {path: "src/workspace-2/a", outside: true},
		"../../../../../../etc":  {path: "etc", outside: true},
		"/":                      {path: ".", outside: true, above: true},
		"/src":                   {path: "src", outside: true, above: true},
		"../..":                  {path: "src", outside: true, above: true},
		`\src\workspace\a\b.txt`: {path: "a/b.txt"},
	} {
		require.Equal(t, want, locateRootedPath(root, cwd, arg), arg)
	}
}

// TestRootedWorkspaceFields fails when a field that takes an absolute path is
// added or renamed, and a rooted workspace would take it for one without a root.
func TestRootedWorkspaceFields(t *testing.T) {
	t.Parallel()
	handled := maps.Clone(rootedRelativePaths)
	handled["findUp"] = []string{"from"}
	handled["glob"] = []string{"pattern"}
	handled["search"] = []string{"paths"}
	handled["withoutFiles"] = []string{"paths"}
	for field := range rootedFileFields {
		handled[field] = []string{"path"}
	}

	e := newTransferTestEngine(t, nil)
	workspaceType, ok := e.dag.ObjectType("Workspace")
	require.True(t, ok)
	for field, args := range handled {
		view := e.dag.View
		if field == "withSDK" {
			view = call.View("v1.0.0-beta.25")
		}
		spec, ok := workspaceType.FieldSpec(field, view)
		require.True(t, ok, field)
		for _, arg := range args {
			_, ok = spec.Args.Input(arg, view)
			require.True(t, ok, "%s(%s:)", field, arg)
		}
	}
	for _, field := range e.dag.Schema().Types["Workspace"].Fields {
		for _, arg := range field.Arguments {
			if field.Name != "withRoot" && strings.Contains(strings.ToLower(arg.Description), "absolute") {
				require.Contains(t, handled[field.Name], arg.Name, "%s takes an absolute path", field.Name)
			}
		}
	}
}
