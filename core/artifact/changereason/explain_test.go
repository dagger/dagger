package changereason

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql/recipediff"
)

// testAnswer is what the engine says of one pair of recipes that part.
type testAnswer struct {
	Differences []recipediff.Difference
	Truncated   bool
}

func TestExplain(t *testing.T) {
	dir := func(a, b string) recipediff.Difference {
		return recipediff.Difference{Kind: "objects", Type: "Directory!", A: a, B: b}
	}
	file := func(a, b string) recipediff.Difference {
		return recipediff.Difference{Kind: "objects", Type: "File!", A: a, B: b}
	}
	observed := func(a, b string, unread bool) recipediff.Difference {
		return recipediff.Difference{Kind: "objects", Type: "ObservedDirectory!", A: a, B: b, Unread: unread}
	}
	for _, tc := range []struct {
		name    string
		answer  testAnswer
		facts   map[[2]string]Facts
		changed []string
		want    string
	}{
		{
			name:    "one file, named from the workspace's root",
			answer:  testAnswer{Differences: []recipediff.Difference{dir("a", "b")}},
			facts:   map[[2]string]Facts{{"a", "b"}: {Paths: []string{"git.go"}}},
			changed: []string{"core/git.go"},
			want:    "depends on `core/git.go`",
		},
		{
			name:    "a path that no file of the change is says that a directory changed, and what in it",
			answer:  testAnswer{Differences: []recipediff.Difference{dir("a", "b")}},
			facts:   map[[2]string]Facts{{"a", "b"}: {Paths: []string{"x/y.go"}}},
			changed: []string{"docs/x.md"},
			want:    "depends on a directory whose `x/y.go` changed",
		},
		{
			name:    "a file of the change and a path that is none",
			answer:  testAnswer{Differences: []recipediff.Difference{dir("a", "b")}},
			facts:   map[[2]string]Facts{{"a", "b"}: {Paths: []string{"git.go", "_headers_.gohdr"}}},
			changed: []string{"core/git.go", "docs/x.md"},
			want:    "depends on `core/git.go`; depends on a directory whose `_headers_.gohdr` changed",
		},
		{
			name:   "the first few and how many more",
			answer: testAnswer{Differences: []recipediff.Difference{dir("a", "b")}},
			facts:  map[[2]string]Facts{{"a", "b"}: {Paths: []string{"a.go", "b.go", "c.go", "d.go", "e.go"}}},
			want:   "depends on `a.go`, `b.go`, `c.go` and 2 more",
		},
		{
			name:   "two directories give one list",
			answer: testAnswer{Differences: []recipediff.Difference{dir("a", "b"), dir("c", "d")}},
			facts: map[[2]string]Facts{
				{"a", "b"}: {Paths: []string{"one.go"}},
				{"c", "d"}: {Paths: []string{"two.go"}},
			},
			want: "depends on `one.go`, `two.go`",
		},
		{
			name:   "an observed directory the engine could not read what the check reads of",
			answer: testAnswer{Differences: []recipediff.Difference{observed("a", "b", true)}},
			want:   "no recorded reads are available for this comparison",
		},
		{
			name:    "unread reads beside a file that another difference names",
			answer:  testAnswer{Differences: []recipediff.Difference{dir("a", "b"), observed("c", "d", true)}},
			facts:   map[[2]string]Facts{{"a", "b"}: {Paths: []string{"git.go"}}},
			changed: []string{"core/git.go"},
			want:    "depends on `core/git.go`; no recorded reads are available for this comparison",
		},
		{
			name: "an observed directory with the paths the check reads",
			answer: testAnswer{Differences: []recipediff.Difference{
				func() recipediff.Difference {
					d := observed("a", "b", false)
					d.Paths = []string{"git.go"}
					return d
				}(),
			}},
			changed: []string{"core/git.go"},
			want:    "depends on `core/git.go`",
		},
		{
			name: "a check that takes the commit",
			answer: testAnswer{Differences: []recipediff.Difference{
				{Kind: "objects", Type: "GitRef!", A: "a", B: "b"},
				{Kind: "objects", Type: "GitRepository!", A: "c", B: "d"},
				{Kind: "objects", Type: "GitCommit!", A: "e", B: "f"},
			}},
			want: "takes the commit",
		},
		{
			name:   "a directory that could not be read",
			answer: testAnswer{Differences: []recipediff.Difference{dir("a", "b")}},
			want:   "depends on a directory that changed",
		},
		{
			name:    "a file is named from the workspace's root",
			answer:  testAnswer{Differences: []recipediff.Difference{file("a", "b")}},
			facts:   map[[2]string]Facts{{"a", "b"}: {Paths: []string{"nginx.conf"}}},
			changed: []string{"docs/nginx.conf", "README.md"},
			want:    "depends on `docs/nginx.conf`",
		},
		{
			name:    "a file that two changed files go by is either",
			answer:  testAnswer{Differences: []recipediff.Difference{file("a", "b")}},
			facts:   map[[2]string]Facts{{"a", "b"}: {Paths: []string{"config.yaml"}}},
			changed: []string{"app/config.yaml", "docs/config.yaml"},
			want:    "depends on `app/config.yaml` or `docs/config.yaml`",
		},
		{
			name:    "a path of a directory that two changed files go by is either",
			answer:  testAnswer{Differences: []recipediff.Difference{dir("a", "b")}},
			facts:   map[[2]string]Facts{{"a", "b"}: {Paths: []string{"config.yaml"}}},
			changed: []string{"app/config.yaml", "docs/config.yaml"},
			want:    "depends on `app/config.yaml` or `docs/config.yaml`",
		},
		{
			name:   "three or more that a path goes by",
			answer: testAnswer{Differences: []recipediff.Difference{file("a", "b")}},
			facts:  map[[2]string]Facts{{"a", "b"}: {Paths: []string{"config.yaml"}}},
			changed: []string{
				"a/config.yaml", "b/config.yaml", "c/config.yaml", "d/config.yaml", "e/config.yaml",
			},
			want: "depends on `a/config.yaml`, `b/config.yaml`, `c/config.yaml` or 2 more",
		},
		{
			name:   "paths that fit one file each next to one that fits two",
			answer: testAnswer{Differences: []recipediff.Difference{dir("a", "b"), file("c", "d")}},
			facts: map[[2]string]Facts{
				{"a", "b"}: {Paths: []string{"main.go"}},
				{"c", "d"}: {Paths: []string{"config.yaml"}},
			},
			changed: []string{"core/main.go", "app/config.yaml", "docs/config.yaml"},
			want:    "depends on `core/main.go`; depends on `app/config.yaml` or `docs/config.yaml`",
		},
		{
			name:    "a file under a directory the change names",
			answer:  testAnswer{Differences: []recipediff.Difference{file("a", "b")}},
			facts:   map[[2]string]Facts{{"a", "b"}: {Paths: []string{"nginx.conf"}}},
			changed: []string{"docs/"},
			want:    "depends on `docs/`",
		},
		{
			name:    "a file that nothing in the change goes by",
			answer:  testAnswer{Differences: []recipediff.Difference{file("a", "b")}},
			facts:   map[[2]string]Facts{{"a", "b"}: {Paths: []string{"nginx.conf"}}},
			changed: []string{"other.txt"},
			want:    "depends on file `nginx.conf`, which changed",
		},
		{
			name:   "a file and a directory give one list",
			answer: testAnswer{Differences: []recipediff.Difference{dir("a", "b"), file("c", "d")}},
			facts: map[[2]string]Facts{
				{"a", "b"}: {Paths: []string{"one.go"}},
				{"c", "d"}: {Paths: []string{"nginx.conf"}},
			},
			changed: []string{"one.go", "conf/nginx.conf"},
			want:    "depends on `one.go`, `conf/nginx.conf`",
		},
		{
			name:   "a file that could not be read",
			answer: testAnswer{Differences: []recipediff.Difference{file("a", "b")}},
			want:   "depends on a file that changed",
		},
		{
			name:   "a module",
			answer: testAnswer{Differences: []recipediff.Difference{{Kind: "objects", Type: "Module!", A: "m1", B: "m2"}}},
			facts:  map[[2]string]Facts{{"m1", "m2"}: {Module: "engine-dev"}},
			want:   "module `engine-dev` changed",
		},
		{
			name:    "a module whose source changed",
			answer:  testAnswer{Differences: []recipediff.Difference{{Kind: "objects", Type: "Module!", A: "m1", B: "m2"}}},
			facts:   map[[2]string]Facts{{"m1", "m2"}: {Module: "app", Sources: []string{"app"}}},
			changed: []string{"app/main.dang", "dagger.toml"},
			want:    "module `app` changed in `app/main.dang`",
		},
		{
			name:    "a module that depends on a module whose source changed",
			answer:  testAnswer{Differences: []recipediff.Difference{{Kind: "objects", Type: "Module!", A: "m1", B: "m2"}}},
			facts:   map[[2]string]Facts{{"m1", "m2"}: {Module: "app", Sources: []string{"app", "libs/util"}}},
			changed: []string{"libs/util/main.dang", "libs/other/main.dang"},
			want:    "module `app` changed in `libs/util/main.dang`",
		},
		{
			name:    "a module when the whole workspace is named",
			answer:  testAnswer{Differences: []recipediff.Difference{{Kind: "objects", Type: "Module!", A: "m1", B: "m2"}}},
			facts:   map[[2]string]Facts{{"m1", "m2"}: {Module: "app", Sources: []string{"app"}}},
			changed: []string{"./"},
			want:    "module `app` changed in `./`",
		},
		{
			name:    "a module whose settings changed",
			answer:  testAnswer{Differences: []recipediff.Difference{{Kind: "objects", Type: "Module!", A: "m1", B: "m2"}}},
			facts:   map[[2]string]Facts{{"m1", "m2"}: {Module: "app", Sources: []string{"app"}}},
			changed: []string{"dagger.toml", "docs/readme.md"},
			want:    "settings of module `app` in `dagger.toml`",
		},
		{
			name:    "a module nothing says why changed",
			answer:  testAnswer{Differences: []recipediff.Difference{{Kind: "objects", Type: "Module!", A: "m1", B: "m2"}}},
			facts:   map[[2]string]Facts{{"m1", "m2"}: {Module: "app", Sources: []string{"app"}}},
			changed: []string{"docs/readme.md"},
			want:    "module `app` changed",
		},
		{
			name:    "a module at the root of the workspace holds no file by its place",
			answer:  testAnswer{Differences: []recipediff.Difference{{Kind: "objects", Type: "Module!", A: "m1", B: "m2"}}},
			facts:   map[[2]string]Facts{{"m1", "m2"}: {Module: "app", Sources: []string{"."}}},
			changed: []string{"docs/readme.md"},
			want:    "module `app` changed",
		},
		{
			name:    "a module whose source is inside a directory the change names",
			answer:  testAnswer{Differences: []recipediff.Difference{{Kind: "objects", Type: "Module!", A: "m1", B: "m2"}}},
			facts:   map[[2]string]Facts{{"m1", "m2"}: {Module: "app", Sources: []string{"tools/app"}}},
			changed: []string{"tools/"},
			want:    "module `app` changed in `tools/`",
		},
		{
			name:   "a workspace",
			answer: testAnswer{Differences: []recipediff.Difference{{Kind: "objects", Type: "Workspace!", A: "w1", B: "w2"}}},
			want:   "takes the whole workspace",
		},
		{
			name: "a setting",
			answer: testAnswer{Differences: []recipediff.Difference{{
				Kind: "value", Arg: "greeting", KindA: "string", KindB: "string",
				Path: []recipediff.Step{{Call: "Query.app", Module: "app"}},
			}}},
			want: "`greeting` of `Query.app` changed",
		},
		{
			name: "a field of a module's object that is gone",
			answer: testAnswer{Differences: []recipediff.Difference{{
				Kind: "value", Arg: "platform", KindA: "string", KindB: "absent", Field: true,
				Path: []recipediff.Step{{Call: "Query.app", Module: "app"}},
			}}},
			want: "field `platform` of `Query.app` changed",
		},
		{
			name: "an argument that is new",
			answer: testAnswer{Differences: []recipediff.Difference{{
				Kind: "value", Arg: "platform", KindA: "absent", KindB: "string",
				Path: []recipediff.Step{{Call: "Query.app", Module: "app"}},
			}}},
			want: "`Query.app` now takes `platform`",
		},
		{
			name:   "a check that could not be loaded before the change",
			answer: testAnswer{Differences: []recipediff.Difference{{Kind: "call", CallA: "Artifact.__failedCheck", CallB: "Fragile.verifyFragile"}}},
			want:   "cannot be compared: it could not be loaded before the change",
		},
		{
			name:   "a check that could not be loaded with the change",
			answer: testAnswer{Differences: []recipediff.Difference{{Kind: "call", CallA: "Fragile.verifyFragile", CallB: "Artifact.__failedCheck"}}},
			want:   "cannot be compared: it could not be loaded with the change",
		},
		{
			name: "a check that could not be loaded is an object of the type of one that could",
			answer: testAnswer{Differences: []recipediff.Difference{{
				Kind: "objects", Type: "Check!", A: "c1", B: "c2", CallA: "Artifact.__failedCheck", CallB: "Fragile.verifyFragile",
			}}},
			want: "cannot be compared: it could not be loaded before the change",
		},
		{
			name: "a check that could not be loaded with the change, as objects",
			answer: testAnswer{Differences: []recipediff.Difference{{
				Kind: "objects", Type: "Check!", A: "c1", B: "c2", CallA: "Fragile.verifyFragile", CallB: "Artifact.__failedCheck",
			}}},
			want: "cannot be compared: it could not be loaded with the change",
		},
		{
			name: "workspaces that different calls made",
			answer: testAnswer{Differences: []recipediff.Difference{{
				Kind: "objects", Type: "Workspace!", A: "w1", B: "w2", CallA: "Workspace.withoutDirectory", CallB: "Workspace.withDirectory",
			}}},
			want: "takes the whole workspace",
		},
		{
			name: "directories that different calls made are told by what differs in them",
			answer: testAnswer{Differences: []recipediff.Difference{{
				Kind: "objects", Type: "Directory!", A: "a", B: "b", CallA: "Workspace.directory", CallB: "Directory.withNewFile",
			}}},
			facts:   map[[2]string]Facts{{"a", "b"}: {Paths: []string{"new.go"}}},
			changed: []string{"src/new.go"},
			want:    "depends on `src/new.go`",
		},
		{
			name: "something nobody can name is left out when something is named",
			answer: testAnswer{Differences: []recipediff.Difference{
				{Kind: "objects", Type: "Module!", A: "m1", B: "m2"},
				{Kind: "value", Arg: "cachePerCall", KindA: "bool", KindB: "bool", Path: []recipediff.Step{{Call: "Query.currentWorkspace"}}},
				{Kind: "call", CallA: "Artifact.items[975]", CallB: "Artifact.items[967]"},
			}},
			facts:   map[[2]string]Facts{{"m1", "m2"}: {Module: "golang", Sources: []string{"golang"}}},
			changed: []string{"dagger.toml"},
			want:    "settings of module `golang` in `dagger.toml`",
		},
		{
			name: "something nobody can name is what is said when nothing is",
			answer: testAnswer{Differences: []recipediff.Difference{
				{Kind: "value", Arg: "cachePerCall", KindA: "bool", KindB: "bool", Path: []recipediff.Step{{Call: "Query.currentWorkspace"}}},
			}},
			want: "depends on something that changed",
		},
		{
			name: "the function that plans a generation is said as the function",
			answer: testAnswer{Differences: []recipediff.Difference{{
				Kind: "value", Arg: "mode", KindA: "string", KindB: "string",
				Path: []recipediff.Step{{Call: "Gen.__generator_clean", Module: "gen"}},
			}}},
			want: "`mode` of `Gen.clean` changed",
		},
		{
			name: "a hidden field of the engine is never named",
			answer: testAnswer{Differences: []recipediff.Difference{{
				Kind: "value", Arg: "mode", KindA: "string", KindB: "string",
				Path: []recipediff.Step{{Call: "Gen.clean", Module: "gen"}, {Call: "Gen.__hidden", Module: "gen"}},
			}}},
			want: "depends on something that changed, reached through `Gen.clean`",
		},
		{
			name: "an input the engine gives a call is never named",
			answer: testAnswer{Differences: []recipediff.Difference{{
				Kind: "value", Arg: "declaredClients", KindA: "string", KindB: "string", Implicit: true,
				Path: []recipediff.Step{{Call: "Query.docs", Module: "docs"}},
			}}},
			want: "depends on something that changed, reached through `Query.docs`",
		},
		{
			name: "a module that changed is the reason for what differs in the calls to it",
			answer: testAnswer{Differences: []recipediff.Difference{
				{Kind: "objects", Type: "Module!", A: "m1", B: "m2"},
				{Kind: "value", Arg: "ws", KindA: "object", KindB: "absent", Path: []recipediff.Step{{Call: "Query.app", Module: "app"}}},
				{Kind: "value", Arg: "declaredClients", KindA: "string", KindB: "string", Implicit: true, Path: []recipediff.Step{{Call: "Query.app", Module: "app"}}},
				{Kind: "call", CallA: "Query.a", CallB: "Query.b", Path: []recipediff.Step{{Call: "Query.app", Module: "app"}}},
				{Kind: "objects", Type: "File!", A: "f1", B: "f2"},
			}},
			facts: map[[2]string]Facts{
				{"m1", "m2"}: {Module: "app", Sources: []string{"app"}},
				{"f1", "f2"}: {Paths: []string{"nginx.conf"}},
			},
			changed: []string{"app/main.dang"},
			want:    "module `app` changed in `app/main.dang`",
		},
		{
			name: "files stay beside a module that changed, and what takes the workspace",
			answer: testAnswer{Differences: []recipediff.Difference{
				{Kind: "objects", Type: "Module!", A: "m1", B: "m2"},
				dir("a", "b"),
				{Kind: "objects", Type: "Workspace!", A: "w1", B: "w2"},
				{Kind: "value", Arg: "ws", KindA: "object", KindB: "absent", Path: []recipediff.Step{{Call: "Query.app", Module: "app"}}},
			}},
			facts: map[[2]string]Facts{
				{"m1", "m2"}: {Module: "app", Sources: []string{"app"}},
				{"a", "b"}:   {Paths: []string{"src/a.txt"}},
			},
			changed: []string{"app/main.dang", "src/a.txt"},
			want:    "depends on `src/a.txt`; module `app` changed in `app/main.dang`; takes the whole workspace",
		},
		{
			name: "a check that cannot be compared is not outweighed by a module",
			answer: testAnswer{Differences: []recipediff.Difference{
				{Kind: "objects", Type: "Module!", A: "m1", B: "m2"},
				{Kind: "call", CallA: "Artifact.__failedCheck", CallB: "Fragile.verifyFragile"},
			}},
			facts:   map[[2]string]Facts{{"m1", "m2"}: {Module: "fragile", Sources: []string{"fragile"}}},
			changed: []string{"fragile/main.dang"},
			want:    "module `fragile` changed in `fragile/main.dang`; cannot be compared: it could not be loaded before the change",
		},
		{
			name:   "a call only one side makes names no call of the engine",
			answer: testAnswer{Differences: []recipediff.Difference{{Kind: "call", CallA: "", CallB: "Directory.withFile"}}},
			want:   "depends on something that changed",
		},
		{
			name: "an item at another position of a list",
			answer: testAnswer{Differences: []recipediff.Difference{{
				Kind: "call", CallA: "Artifact.items[975]", CallB: "Artifact.items[967]",
				Path: []recipediff.Step{{Call: "Query.checks"}},
			}}},
			want: "depends on something that changed",
		},
		{
			name: "an argument of the engine's API, reached through a function of a module",
			answer: testAnswer{Differences: []recipediff.Difference{{
				Kind: "value", Arg: "refString", KindA: "string", KindB: "string",
				Path: []recipediff.Step{{Call: "Golang.test", Module: "golang"}, {Call: "Query.moduleSource", Via: "argument \"source\""}},
			}}},
			want: "depends on something that changed, reached through `Golang.test`",
		},
		{
			name: "the nearest function of a module is the one named",
			answer: testAnswer{Differences: []recipediff.Difference{{
				Kind: "call", CallA: "Query.a", CallB: "Query.b",
				Path: []recipediff.Step{{Call: "Go.test", Module: "go"}, {Call: "Go.base", Module: "go"}, {Call: "Query.container"}},
			}}},
			want: "depends on something that changed, reached through `Go.base`",
		},
		{
			name:   "files first, then the rest",
			answer: testAnswer{Differences: []recipediff.Difference{{Kind: "value", Arg: "mode", KindA: "string", KindB: "string", Path: []recipediff.Step{{Call: "Query.app", Module: "app"}}}, dir("a", "b")}},
			facts:  map[[2]string]Facts{{"a", "b"}: {Paths: []string{"a.go"}}},
			want:   "depends on `a.go`; `mode` of `Query.app` changed",
		},
		{
			name:   "more differences than are kept",
			answer: testAnswer{Truncated: true, Differences: []recipediff.Difference{dir("a", "b")}},
			facts:  map[[2]string]Facts{{"a", "b"}: {Paths: []string{"a.go"}}},
			want:   "depends on `a.go`; and more",
		},
		{
			name:   "nothing named",
			answer: testAnswer{Differences: []recipediff.Difference{{Kind: "objects", Type: "Container!", A: "c1", B: "c2", Note: "n"}}},
			want:   "depends on a changed Container",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Explain(tc.answer.Differences, tc.answer.Truncated, func(d recipediff.Difference) Facts {
				return tc.facts[[2]string{d.A, d.B}]
			}, tc.changed)
			require.Equal(t, tc.want, got)
			// A reason is about the check: it names no identity, and no call or
			// position of the engine.
			require.NotContains(t, got, "sha256:")
			require.NotContains(t, got, "__")
			require.NotContains(t, got, "[975]")
		})
	}
}

func TestWorkspacePaths(t *testing.T) {
	require.Equal(t, [][]string{{"core/git.go"}}, workspacePaths([]string{"git.go"}, []string{"core/git.go", "docs/x.md"}))
	require.Equal(t, [][]string{{"x.go"}}, workspacePaths([]string{"./x.go"}, nil))
	require.Equal(t, [][]string{{"core/git.go"}}, workspacePaths([]string{"core/git.go"}, []string{"core/git.go"}))
	// A second path decides which of two files alike is the input.
	require.Equal(t, [][]string{{"docs/README.md"}, {"docs/api.md"}},
		workspacePaths([]string{"README.md", "api.md"}, []string{"README.md", "docs/README.md", "docs/api.md"}))
	require.Equal(t, [][]string{{"README.md"}, {"api.md"}},
		workspacePaths([]string{"README.md", "api.md"}, []string{"README.md", "api.md", "docs/README.md"}), "the root fits, and docs does not")
	// A path that fits several changed files is each of them: nothing says which.
	require.Equal(t, [][]string{{"a/x.go", "b/x.go"}}, workspacePaths([]string{"x.go"}, []string{"a/x.go", "b/x.go"}))
	require.Equal(t, [][]string{{"README.md", "docs/README.md"}},
		workspacePaths([]string{"README.md"}, []string{"README.md", "docs/README.md"}))
	require.Equal(t, [][]string{{"a/docs/README.md", "b/docs/README.md"}},
		workspacePaths([]string{"docs/README.md"}, []string{"a/docs/README.md", "b/docs/README.md", "README.md"}))
	// Two paths that both fit two bases are each of the two, path by path.
	require.Equal(t, [][]string{{"a/one.go", "b/one.go"}, {"a/two.go", "b/two.go"}},
		workspacePaths([]string{"one.go", "two.go"}, []string{"a/one.go", "a/two.go", "b/one.go", "b/two.go"}))
	// A path no changed file fits does not hide the ones that do.
	require.Equal(t, [][]string{{"_headers_.gohdr"}, {"core/git.go"}},
		workspacePaths([]string{"git.go", "_headers_.gohdr"}, []string{"core/git.go", "docs/x.md"}))
	require.Equal(t, [][]string{{"_headers_.gohdr"}, {"core/git.go"}},
		workspacePaths([]string{"_headers_.gohdr", "git.go"}, []string{"core/git.go", "docs/x.md"}), "whichever it is listed first")
	require.Equal(t, [][]string{{"docs/"}, {"docs/a.md"}, {"docs/b.md"}},
		workspacePaths([]string{"a.md", "docs/c.md", "b.md"}, []string{"docs/a.md", "docs/b.md", "docs/"}), "a path under a directory the change names is that directory")
	// A directory the change names stands for what is under it.
	require.Equal(t, [][]string{{"docs/"}}, workspacePaths([]string{"docs/a.md", "docs/b/c.md"}, []string{"docs/", "src/a.txt"}))
	require.Equal(t, [][]string{{"src/"}}, workspacePaths([]string{"a.txt", "b.txt"}, []string{"src/"}), "the only directory named holds whatever differs")
	require.Equal(t, [][]string{{"a.txt"}, {"b.txt"}}, workspacePaths([]string{"a.txt", "b.txt"}, []string{"src/", "docs/"}), "with two directories named, a path under neither is left as it was")
	// The whole workspace holds every path.
	require.Equal(t, [][]string{{"./"}}, workspacePaths([]string{"a.txt", "docs/b.md"}, []string{"./"}))
	// Where it is under two directories the change names, it is either.
	require.Equal(t, [][]string{{"a/", "a/b/"}}, workspacePaths([]string{"a/b/x.go"}, []string{"a/", "a/b/"}))
}

func TestFirstLineDropsTheTraceOfAnEnginesError(t *testing.T) {
	require.Equal(t, "only the main client can call this function", FirstLine("only the main client can call this function [traceparent:7a57b72d66de430356d211052023b07d-7bd46c51c3edb77b]"))
	require.Equal(t, "a", FirstLine("\n  a  \nb"))
	require.Equal(t, "", FirstLine(""))
}
