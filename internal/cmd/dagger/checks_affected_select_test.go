package daggercmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func items(uris ...string) []artifactExecutionItem {
	out := make([]artifactExecutionItem, len(uris))
	for i, uri := range uris {
		out[i] = artifactExecutionItem{URI: uri, Path: []string{uri}}
	}
	return out
}

// keyed makes the checks of the live workspace that each have the key they are
// called by.
func keyed(keys ...string) []liveCheck {
	out := make([]liveCheck, len(keys))
	for i, item := range items(keys...) {
		out[i] = liveCheck{Item: item, Key: item.URI}
	}
	return out
}

func affectedURIs(verdicts []verdict) []string {
	var out []string
	for _, v := range verdicts {
		if v.Affected {
			out = append(out, v.Item.URI)
		}
	}
	return out
}

func TestDecide(t *testing.T) {
	before := checkPlan{
		"same":       {ID: "h1"},
		"differs":    {ID: "h2"},
		"broken":     {ID: "h3"},
		"brokenThen": {Error: "constructor failed"},
		"onlyBefore": {ID: "h4"},
		"gone":       {ID: "h5"},
	}
	after := checkPlan{
		"same":       {ID: "h1"},
		"differs":    {ID: "h2b"},
		"broken":     {Error: "constructor failed\nin line 3"},
		"brokenThen": {ID: "h6"},
		"new":        {ID: "h7"},
		"onlyAfter":  {ID: "h8"},
	}
	live := keyed("same", "differs", "broken", "brokenThen", "new", "neither", "gone")
	verdicts := decide(live, before, after, "new check")
	byURI := map[string]verdict{}
	for _, v := range verdicts {
		byURI[v.Item.URI] = v
	}

	require.False(t, byURI["same"].Affected, "the same object on both sides is not affected")
	require.Nil(t, byURI["same"].pair)

	require.True(t, byURI["differs"].Affected, "another object is left to the engine")
	require.Equal(t, &handlePair{before: "h2", after: "h2b"}, byURI["differs"].pair)

	require.True(t, byURI["broken"].Affected)
	require.Equal(t, "cannot be compared: constructor failed", byURI["broken"].Reason, "an error on the changed side")
	require.Equal(t, "cannot be compared: constructor failed", byURI["brokenThen"].Reason, "an error on the base side")

	require.Equal(t, "new check", byURI["new"].Reason, "a check only the changed side plans")
	require.Equal(t, "cannot be compared: it is in neither plan", byURI["neither"].Reason, "a check no side plans is never skipped")
	require.Equal(t, "cannot be compared: it is only in the base plan", byURI["gone"].Reason)

	require.Equal(t, []handlePair{{before: "h2", after: "h2b"}}, pendingPairs(verdicts))
}

// Where both sides say what a check reads, that is what is compared, not the
// checks.
func TestDecideByWhatChecksRead(t *testing.T) {
	before := checkPlan{
		"reads the same": {ID: "h1", Reads: "r1"},
		"reads another":  {ID: "h2", Reads: "r2"},
		"said by one":    {ID: "h3", Reads: "r3"},
		"same check":     {ID: "h4"},
	}
	after := checkPlan{
		"reads the same": {ID: "h1b", Reads: "r1"},
		"reads another":  {ID: "h2b", Reads: "r2b"},
		"said by one":    {ID: "h3b"},
		"same check":     {ID: "h4", Reads: "r4"},
	}
	verdicts := decide(keyed("reads the same", "reads another", "said by one", "same check"), before, after, "new check")

	require.Equal(t, []string{"reads another", "said by one"}, affectedURIs(verdicts))
	require.Equal(t, []handlePair{{before: "r2", after: "r2b"}, {before: "h3", after: "h3b"}}, pendingPairs(verdicts))
}

func TestDecideChecksThatShareAKey(t *testing.T) {
	plan := checkPlan{"twin": {Item: "i1", Error: notToldApart}, "other": {ID: "h1"}}
	verdicts := decide(append(keyed("twin", "other"), keyed("twin")...), plan, plan, "new check")
	require.Equal(t, "cannot be compared: it cannot be told apart from another check", verdicts[0].Reason, "two live checks of one key")
	require.Equal(t, verdicts[0].Reason, verdicts[2].Reason)
	require.True(t, verdicts[0].Affected)
	require.False(t, verdicts[1].Affected, "the other check is left alone")

	// A key two checks of a side share has no value: it is selected, with the reason.
	single := decide(keyed("twin"), plan, plan, "new check")
	require.True(t, single[0].Affected)
	require.Equal(t, "cannot be compared: "+notToldApart, single[0].Reason)
}

func TestCheckKeyIsWhatMakesACheckTheSameCheck(t *testing.T) {
	keys := func(module string, path string, c ...coordinate) string {
		return checkKey(module, strings.Split(path, "/"), c)
	}
	name := coordinate{"name", "verifyApp"}
	require.Equal(t, keys("app", "verify-app", name), keys("app", "verify-app", name), "the same check on two sides")
	require.NotEqual(t, keys("app", "verify-app", name), keys("docs", "verify-app", name), "a module of another name has another check")
	require.NotEqual(t, keys("app", "verify-app", name), keys("app", "verify-docs", name))
	require.NotEqual(t, keys("app", "tests/check", coordinate{"case", "a"}), keys("app", "tests/check", coordinate{"case", "b"}), "an item of a collection")
	require.Equal(t, keys("app", "tests/check", coordinate{"case", "a"}, coordinate{"os", "linux"}), keys("app", "tests/check", coordinate{"os", "linux"}, coordinate{"case", "a"}), "whatever the order of the coordinates")
	require.NotEqual(t, keys("a", "b/c"), keys("a/b", "c"), "the module and the path do not run together")
}

func TestWithoutDuplicates(t *testing.T) {
	checks := []keyedCheck{
		{ID: "1", ModuleName: "app", Path: []string{"verify"}},
		{ID: "2", ModuleName: "docs", Path: []string{"verify"}},
		{ID: "3", ModuleName: "app", Path: []string{"verify"}},
	}
	unique, plan := withoutDuplicates(checks)
	require.Equal(t, []keyedCheck{checks[1]}, unique, "only the check of its own key is left to build")
	require.Equal(t, notToldApart, plan[checks[0].key()].Error)
	require.NotContains(t, plan, checks[1].key())
}

func TestRemovedChecks(t *testing.T) {
	before := checkPlan{"a": {}, "b": {}, "c": {}, "d": {}}
	after := checkPlan{"a": {}}
	// c is not in the changed plan but is in the live workspace, as when a filter hides it.
	require.Equal(t, []string{"b", "d"}, removedChecks(before, after, keyed("a", "c")))
	require.Empty(t, removedChecks(before, before, nil))
	require.Equal(t, "The change removes 8 checks: `dag://a`, `dag://b`, `dag://c` and 5 more", removedNote(8, []string{"dag://a", "dag://b", "dag://c"}))
	require.Equal(t, "The change removes 1 check: `dag://a`", removedNote(1, []string{"dag://a"}))
}

func TestPendingPairsAreListedOnce(t *testing.T) {
	verdicts := []verdict{
		{pair: &handlePair{"a", "b"}},
		{pair: &handlePair{"c", "d"}},
		{pair: &handlePair{"a", "b"}},
		{},
	}
	require.Equal(t, []handlePair{{"a", "b"}, {"c", "d"}}, pendingPairs(verdicts))
}

func TestResolve(t *testing.T) {
	same, differs, failed, missing := handlePair{"s1", "s2"}, handlePair{"d1", "d2"}, handlePair{"f1", "f2"}, handlePair{"m1", "m2"}
	verdicts := []verdict{
		{Item: items("same")[0], Affected: true, pair: &same},
		{Item: items("differs")[0], Affected: true, pair: &differs},
		{Item: items("failed")[0], Affected: true, pair: &failed},
		{Item: items("missing")[0], Affected: true, pair: &missing},
		{Item: items("settled")[0], Affected: true, Reason: "new check"},
	}
	answers := map[handlePair]recipeAnswer{
		same:    {Same: true},
		differs: {Differences: []recipeDifference{{Kind: "objects", Type: "Directory!", A: "da", B: "db"}}},
		failed:  {Error: "result 4 is no longer in the cache"},
	}
	facts := map[handlePair]objectFacts{{"da", "db"}: {Paths: []string{"git.go"}}}
	resolve(verdicts, answers, facts, []string{"core/git.go", "docs/readme.md"})

	require.Equal(t, []string{"differs", "failed", "missing", "settled"}, affectedURIs(verdicts))
	byURI := map[string]verdict{}
	for _, v := range verdicts {
		byURI[v.Item.URI] = v
		require.Nil(t, v.pair)
	}
	require.Equal(t, "depends on `core/git.go`", byURI["differs"].Reason)
	require.Equal(t, "cannot be compared: result 4 is no longer in the cache", byURI["failed"].Reason)
	require.Equal(t, "cannot be compared: the engine gave no answer", byURI["missing"].Reason)
	require.Equal(t, "new check", byURI["settled"].Reason)
}

func TestExplain(t *testing.T) {
	dir := func(a, b string) recipeDifference {
		return recipeDifference{Kind: "objects", Type: "Directory!", A: a, B: b}
	}
	file := func(a, b string) recipeDifference {
		return recipeDifference{Kind: "objects", Type: "File!", A: a, B: b}
	}
	for _, tc := range []struct {
		name    string
		answer  recipeAnswer
		facts   map[handlePair]objectFacts
		changed []string
		want    string
	}{
		{
			name:    "one file, named from the workspace's root",
			answer:  recipeAnswer{Differences: []recipeDifference{dir("a", "b")}},
			facts:   map[handlePair]objectFacts{{"a", "b"}: {Paths: []string{"git.go"}}},
			changed: []string{"core/git.go"},
			want:    "depends on `core/git.go`",
		},
		{
			name:    "a path that no file of the change is says that a directory changed, and what in it",
			answer:  recipeAnswer{Differences: []recipeDifference{dir("a", "b")}},
			facts:   map[handlePair]objectFacts{{"a", "b"}: {Paths: []string{"x/y.go"}}},
			changed: []string{"docs/x.md"},
			want:    "depends on a directory whose `x/y.go` changed",
		},
		{
			name:    "a file of the change and a path that is none",
			answer:  recipeAnswer{Differences: []recipeDifference{dir("a", "b")}},
			facts:   map[handlePair]objectFacts{{"a", "b"}: {Paths: []string{"git.go", "_headers_.gohdr"}}},
			changed: []string{"core/git.go", "docs/x.md"},
			want:    "depends on `core/git.go`; depends on a directory whose `_headers_.gohdr` changed",
		},
		{
			name:   "the first few and how many more",
			answer: recipeAnswer{Differences: []recipeDifference{dir("a", "b")}},
			facts:  map[handlePair]objectFacts{{"a", "b"}: {Paths: []string{"a.go", "b.go", "c.go", "d.go", "e.go"}}},
			want:   "depends on `a.go`, `b.go`, `c.go` and 2 more",
		},
		{
			name:   "two directories give one list",
			answer: recipeAnswer{Differences: []recipeDifference{dir("a", "b"), dir("c", "d")}},
			facts: map[handlePair]objectFacts{
				{"a", "b"}: {Paths: []string{"one.go"}},
				{"c", "d"}: {Paths: []string{"two.go"}},
			},
			want: "depends on `one.go`, `two.go`",
		},
		{
			name: "a check that takes the commit",
			answer: recipeAnswer{Differences: []recipeDifference{
				{Kind: "objects", Type: "GitRef!", A: "a", B: "b"},
				{Kind: "objects", Type: "GitRepository!", A: "c", B: "d"},
				{Kind: "objects", Type: "GitCommit!", A: "e", B: "f"},
			}},
			want: "takes the commit",
		},
		{
			name:   "a directory that could not be read",
			answer: recipeAnswer{Differences: []recipeDifference{dir("a", "b")}},
			want:   "depends on a directory that changed",
		},
		{
			name:    "a file is named from the workspace's root",
			answer:  recipeAnswer{Differences: []recipeDifference{file("a", "b")}},
			facts:   map[handlePair]objectFacts{{"a", "b"}: {Paths: []string{"nginx.conf"}}},
			changed: []string{"docs/nginx.conf", "README.md"},
			want:    "depends on `docs/nginx.conf`",
		},
		{
			name:    "a file that two changed files go by is either",
			answer:  recipeAnswer{Differences: []recipeDifference{file("a", "b")}},
			facts:   map[handlePair]objectFacts{{"a", "b"}: {Paths: []string{"config.yaml"}}},
			changed: []string{"app/config.yaml", "docs/config.yaml"},
			want:    "depends on `app/config.yaml` or `docs/config.yaml`",
		},
		{
			name:    "a path of a directory that two changed files go by is either",
			answer:  recipeAnswer{Differences: []recipeDifference{dir("a", "b")}},
			facts:   map[handlePair]objectFacts{{"a", "b"}: {Paths: []string{"config.yaml"}}},
			changed: []string{"app/config.yaml", "docs/config.yaml"},
			want:    "depends on `app/config.yaml` or `docs/config.yaml`",
		},
		{
			name:   "three or more that a path goes by",
			answer: recipeAnswer{Differences: []recipeDifference{file("a", "b")}},
			facts:  map[handlePair]objectFacts{{"a", "b"}: {Paths: []string{"config.yaml"}}},
			changed: []string{
				"a/config.yaml", "b/config.yaml", "c/config.yaml", "d/config.yaml", "e/config.yaml",
			},
			want: "depends on `a/config.yaml`, `b/config.yaml`, `c/config.yaml` or 2 more",
		},
		{
			name:   "paths that fit one file each next to one that fits two",
			answer: recipeAnswer{Differences: []recipeDifference{dir("a", "b"), file("c", "d")}},
			facts: map[handlePair]objectFacts{
				{"a", "b"}: {Paths: []string{"main.go"}},
				{"c", "d"}: {Paths: []string{"config.yaml"}},
			},
			changed: []string{"core/main.go", "app/config.yaml", "docs/config.yaml"},
			want:    "depends on `core/main.go`; depends on `app/config.yaml` or `docs/config.yaml`",
		},
		{
			name:    "a file under a directory the change names",
			answer:  recipeAnswer{Differences: []recipeDifference{file("a", "b")}},
			facts:   map[handlePair]objectFacts{{"a", "b"}: {Paths: []string{"nginx.conf"}}},
			changed: []string{"docs/"},
			want:    "depends on `docs/`",
		},
		{
			name:    "a file that nothing in the change goes by",
			answer:  recipeAnswer{Differences: []recipeDifference{file("a", "b")}},
			facts:   map[handlePair]objectFacts{{"a", "b"}: {Paths: []string{"nginx.conf"}}},
			changed: []string{"other.txt"},
			want:    "depends on file `nginx.conf`, which changed",
		},
		{
			name:   "a file and a directory give one list",
			answer: recipeAnswer{Differences: []recipeDifference{dir("a", "b"), file("c", "d")}},
			facts: map[handlePair]objectFacts{
				{"a", "b"}: {Paths: []string{"one.go"}},
				{"c", "d"}: {Paths: []string{"nginx.conf"}},
			},
			changed: []string{"one.go", "conf/nginx.conf"},
			want:    "depends on `one.go`, `conf/nginx.conf`",
		},
		{
			name:   "a file that could not be read",
			answer: recipeAnswer{Differences: []recipeDifference{file("a", "b")}},
			want:   "depends on a file that changed",
		},
		{
			name:   "a module",
			answer: recipeAnswer{Differences: []recipeDifference{{Kind: "objects", Type: "Module!", A: "m1", B: "m2"}}},
			facts:  map[handlePair]objectFacts{{"m1", "m2"}: {Module: "engine-dev"}},
			want:   "module `engine-dev` changed",
		},
		{
			name:    "a module whose source changed",
			answer:  recipeAnswer{Differences: []recipeDifference{{Kind: "objects", Type: "Module!", A: "m1", B: "m2"}}},
			facts:   map[handlePair]objectFacts{{"m1", "m2"}: {Module: "app", Sources: []string{"app"}}},
			changed: []string{"app/main.dang", "dagger.toml"},
			want:    "module `app` changed in `app/main.dang`",
		},
		{
			name:    "a module that depends on a module whose source changed",
			answer:  recipeAnswer{Differences: []recipeDifference{{Kind: "objects", Type: "Module!", A: "m1", B: "m2"}}},
			facts:   map[handlePair]objectFacts{{"m1", "m2"}: {Module: "app", Sources: []string{"app", "libs/util"}}},
			changed: []string{"libs/util/main.dang", "libs/other/main.dang"},
			want:    "module `app` changed in `libs/util/main.dang`",
		},
		{
			name:    "a module when the whole workspace is named",
			answer:  recipeAnswer{Differences: []recipeDifference{{Kind: "objects", Type: "Module!", A: "m1", B: "m2"}}},
			facts:   map[handlePair]objectFacts{{"m1", "m2"}: {Module: "app", Sources: []string{"app"}}},
			changed: []string{"./"},
			want:    "module `app` changed in `./`",
		},
		{
			name:    "a module whose settings changed",
			answer:  recipeAnswer{Differences: []recipeDifference{{Kind: "objects", Type: "Module!", A: "m1", B: "m2"}}},
			facts:   map[handlePair]objectFacts{{"m1", "m2"}: {Module: "app", Sources: []string{"app"}}},
			changed: []string{"dagger.toml", "docs/readme.md"},
			want:    "settings of module `app` in `dagger.toml`",
		},
		{
			name:    "a module nothing says why changed",
			answer:  recipeAnswer{Differences: []recipeDifference{{Kind: "objects", Type: "Module!", A: "m1", B: "m2"}}},
			facts:   map[handlePair]objectFacts{{"m1", "m2"}: {Module: "app", Sources: []string{"app"}}},
			changed: []string{"docs/readme.md"},
			want:    "module `app` changed",
		},
		{
			name:    "a module at the root of the workspace holds no file by its place",
			answer:  recipeAnswer{Differences: []recipeDifference{{Kind: "objects", Type: "Module!", A: "m1", B: "m2"}}},
			facts:   map[handlePair]objectFacts{{"m1", "m2"}: {Module: "app", Sources: []string{"."}}},
			changed: []string{"docs/readme.md"},
			want:    "module `app` changed",
		},
		{
			name:    "a module whose source is inside a directory the change names",
			answer:  recipeAnswer{Differences: []recipeDifference{{Kind: "objects", Type: "Module!", A: "m1", B: "m2"}}},
			facts:   map[handlePair]objectFacts{{"m1", "m2"}: {Module: "app", Sources: []string{"tools/app"}}},
			changed: []string{"tools/"},
			want:    "module `app` changed in `tools/`",
		},
		{
			name:   "a secret",
			answer: recipeAnswer{Differences: []recipeDifference{{Kind: "objects", Type: "Secret!"}}},
			want:   "a secret it uses changed",
		},
		{
			name:   "a secret on one side of two types",
			answer: recipeAnswer{Differences: []recipeDifference{{Kind: "objects", Type: "Directory! / Secret!"}}},
			want:   "a secret it uses changed",
		},
		{
			name:   "a secret on the other side of two types",
			answer: recipeAnswer{Differences: []recipeDifference{{Kind: "objects", Type: "Secret! / Directory!"}}},
			want:   "a secret it uses changed",
		},
		{
			name:   "a workspace",
			answer: recipeAnswer{Differences: []recipeDifference{{Kind: "objects", Type: "Workspace!", A: "w1", B: "w2"}}},
			want:   "takes the whole workspace",
		},
		{
			name: "a setting",
			answer: recipeAnswer{Differences: []recipeDifference{{
				Kind: "value", Arg: "greeting", KindA: "string", KindB: "string",
				Path: []recipeStep{{Call: "Query.app", Module: "app"}},
			}}},
			want: "`greeting` of `Query.app` changed",
		},
		{
			name: "a secret",
			answer: recipeAnswer{Differences: []recipeDifference{{
				Kind: "value", Arg: "token", KindA: "secret", KindB: "secret",
				Path: []recipeStep{{Call: "Query.app", Module: "app"}},
			}}},
			want: "a secret `token` of `Query.app` changed",
		},
		{
			name: "a field of a module's object that is gone",
			answer: recipeAnswer{Differences: []recipeDifference{{
				Kind: "value", Arg: "platform", KindA: "string", KindB: "absent", Field: true,
				Path: []recipeStep{{Call: "Query.app", Module: "app"}},
			}}},
			want: "field `platform` of `Query.app` changed",
		},
		{
			name: "a field of a module's object that holds a secret",
			answer: recipeAnswer{Differences: []recipeDifference{{
				Kind: "value", Arg: "token", KindA: "secret", KindB: "secret", Field: true,
				Path: []recipeStep{{Call: "Query.app", Module: "app"}},
			}}},
			want: "a secret field `token` of `Query.app` changed",
		},
		{
			name: "an argument that is new",
			answer: recipeAnswer{Differences: []recipeDifference{{
				Kind: "value", Arg: "platform", KindA: "absent", KindB: "string",
				Path: []recipeStep{{Call: "Query.app", Module: "app"}},
			}}},
			want: "`Query.app` now takes `platform`",
		},
		{
			name:   "a check that could not be loaded before the change",
			answer: recipeAnswer{Differences: []recipeDifference{{Kind: "call", CallA: "Artifact.__failedCheck", CallB: "Fragile.verifyFragile"}}},
			want:   "cannot be compared: it could not be loaded before the change",
		},
		{
			name:   "a check that could not be loaded with the change",
			answer: recipeAnswer{Differences: []recipeDifference{{Kind: "call", CallA: "Fragile.verifyFragile", CallB: "Artifact.__failedCheck"}}},
			want:   "cannot be compared: it could not be loaded with the change",
		},
		{
			name: "a check that could not be loaded is an object of the type of one that could",
			answer: recipeAnswer{Differences: []recipeDifference{{
				Kind: "objects", Type: "Check!", A: "c1", B: "c2", CallA: "Artifact.__failedCheck", CallB: "Fragile.verifyFragile",
			}}},
			want: "cannot be compared: it could not be loaded before the change",
		},
		{
			name: "a check that could not be loaded with the change, as objects",
			answer: recipeAnswer{Differences: []recipeDifference{{
				Kind: "objects", Type: "Check!", A: "c1", B: "c2", CallA: "Fragile.verifyFragile", CallB: "Artifact.__failedCheck",
			}}},
			want: "cannot be compared: it could not be loaded with the change",
		},
		{
			name: "workspaces that different calls made",
			answer: recipeAnswer{Differences: []recipeDifference{{
				Kind: "objects", Type: "Workspace!", A: "w1", B: "w2", CallA: "Workspace.withoutDirectory", CallB: "Workspace.withDirectory",
			}}},
			want: "takes the whole workspace",
		},
		{
			name: "directories that different calls made are told by what differs in them",
			answer: recipeAnswer{Differences: []recipeDifference{{
				Kind: "objects", Type: "Directory!", A: "a", B: "b", CallA: "Workspace.directory", CallB: "Directory.withNewFile",
			}}},
			facts:   map[handlePair]objectFacts{{"a", "b"}: {Paths: []string{"new.go"}}},
			changed: []string{"src/new.go"},
			want:    "depends on `src/new.go`",
		},
		{
			name: "something nobody can name is left out when something is named",
			answer: recipeAnswer{Differences: []recipeDifference{
				{Kind: "objects", Type: "Module!", A: "m1", B: "m2"},
				{Kind: "value", Arg: "cachePerCall", KindA: "bool", KindB: "bool", Path: []recipeStep{{Call: "Query.currentWorkspace"}}},
				{Kind: "call", CallA: "Artifact.__evaluationItems[975]", CallB: "Artifact.__evaluationItems[967]"},
			}},
			facts:   map[handlePair]objectFacts{{"m1", "m2"}: {Module: "golang", Sources: []string{"golang"}}},
			changed: []string{"dagger.toml"},
			want:    "settings of module `golang` in `dagger.toml`",
		},
		{
			name: "something nobody can name is what is said when nothing is",
			answer: recipeAnswer{Differences: []recipeDifference{
				{Kind: "value", Arg: "cachePerCall", KindA: "bool", KindB: "bool", Path: []recipeStep{{Call: "Query.currentWorkspace"}}},
			}},
			want: "depends on something that changed",
		},
		{
			name: "the function that plans a generation is said as the function",
			answer: recipeAnswer{Differences: []recipeDifference{{
				Kind: "value", Arg: "mode", KindA: "string", KindB: "string",
				Path: []recipeStep{{Call: "Gen.__generator_clean", Module: "gen"}},
			}}},
			want: "`mode` of `Gen.clean` changed",
		},
		{
			name: "a hidden field of the engine is never named",
			answer: recipeAnswer{Differences: []recipeDifference{{
				Kind: "value", Arg: "mode", KindA: "string", KindB: "string",
				Path: []recipeStep{{Call: "Gen.clean", Module: "gen"}, {Call: "Gen.__hidden", Module: "gen"}},
			}}},
			want: "depends on something that changed, reached through `Gen.clean`",
		},
		{
			name: "an input the engine gives a call is never named",
			answer: recipeAnswer{Differences: []recipeDifference{{
				Kind: "value", Arg: "declaredClients", KindA: "string", KindB: "string", Implicit: true,
				Path: []recipeStep{{Call: "Query.docs", Module: "docs"}},
			}}},
			want: "depends on something that changed, reached through `Query.docs`",
		},
		{
			name: "a module that changed is the reason for what differs in the calls to it",
			answer: recipeAnswer{Differences: []recipeDifference{
				{Kind: "objects", Type: "Module!", A: "m1", B: "m2"},
				{Kind: "value", Arg: "ws", KindA: "object", KindB: "absent", Path: []recipeStep{{Call: "Query.app", Module: "app"}}},
				{Kind: "value", Arg: "declaredClients", KindA: "string", KindB: "string", Implicit: true, Path: []recipeStep{{Call: "Query.app", Module: "app"}}},
				{Kind: "call", CallA: "Query.a", CallB: "Query.b", Path: []recipeStep{{Call: "Query.app", Module: "app"}}},
				{Kind: "objects", Type: "File!", A: "f1", B: "f2"},
			}},
			facts: map[handlePair]objectFacts{
				{"m1", "m2"}: {Module: "app", Sources: []string{"app"}},
				{"f1", "f2"}: {Paths: []string{"nginx.conf"}},
			},
			changed: []string{"app/main.dang"},
			want:    "module `app` changed in `app/main.dang`",
		},
		{
			name: "files stay beside a module that changed, and what takes the workspace",
			answer: recipeAnswer{Differences: []recipeDifference{
				{Kind: "objects", Type: "Module!", A: "m1", B: "m2"},
				dir("a", "b"),
				{Kind: "objects", Type: "Workspace!", A: "w1", B: "w2"},
				{Kind: "value", Arg: "ws", KindA: "object", KindB: "absent", Path: []recipeStep{{Call: "Query.app", Module: "app"}}},
			}},
			facts: map[handlePair]objectFacts{
				{"m1", "m2"}: {Module: "app", Sources: []string{"app"}},
				{"a", "b"}:   {Paths: []string{"src/a.txt"}},
			},
			changed: []string{"app/main.dang", "src/a.txt"},
			want:    "depends on `src/a.txt`; module `app` changed in `app/main.dang`; takes the whole workspace",
		},
		{
			name: "a check that cannot be compared is not outweighed by a module",
			answer: recipeAnswer{Differences: []recipeDifference{
				{Kind: "objects", Type: "Module!", A: "m1", B: "m2"},
				{Kind: "call", CallA: "Artifact.__failedCheck", CallB: "Fragile.verifyFragile"},
			}},
			facts:   map[handlePair]objectFacts{{"m1", "m2"}: {Module: "fragile", Sources: []string{"fragile"}}},
			changed: []string{"fragile/main.dang"},
			want:    "module `fragile` changed in `fragile/main.dang`; cannot be compared: it could not be loaded before the change",
		},
		{
			name:   "a call only one side makes names no call of the engine",
			answer: recipeAnswer{Differences: []recipeDifference{{Kind: "call", CallA: "", CallB: "Directory.withFile"}}},
			want:   "depends on something that changed",
		},
		{
			name: "an item at another position of a list",
			answer: recipeAnswer{Differences: []recipeDifference{{
				Kind: "call", CallA: "Artifact.__evaluationItems[975]", CallB: "Artifact.__evaluationItems[967]",
				Path: []recipeStep{{Call: "Query.checks"}},
			}}},
			want: "depends on something that changed",
		},
		{
			name: "an argument of the engine's API, reached through a function of a module",
			answer: recipeAnswer{Differences: []recipeDifference{{
				Kind: "value", Arg: "refString", KindA: "string", KindB: "string",
				Path: []recipeStep{{Call: "Golang.test", Module: "golang"}, {Call: "Query.moduleSource", Via: "argument \"source\""}},
			}}},
			want: "depends on something that changed, reached through `Golang.test`",
		},
		{
			name: "the nearest function of a module is the one named",
			answer: recipeAnswer{Differences: []recipeDifference{{
				Kind: "call", CallA: "Query.a", CallB: "Query.b",
				Path: []recipeStep{{Call: "Go.test", Module: "go"}, {Call: "Go.base", Module: "go"}, {Call: "Query.container"}},
			}}},
			want: "depends on something that changed, reached through `Go.base`",
		},
		{
			name:   "files first, then the rest",
			answer: recipeAnswer{Differences: []recipeDifference{{Kind: "value", Arg: "mode", KindA: "string", KindB: "string", Path: []recipeStep{{Call: "Query.app", Module: "app"}}}, dir("a", "b")}},
			facts:  map[handlePair]objectFacts{{"a", "b"}: {Paths: []string{"a.go"}}},
			want:   "depends on `a.go`; `mode` of `Query.app` changed",
		},
		{
			name:   "more differences than are kept",
			answer: recipeAnswer{Truncated: true, Differences: []recipeDifference{dir("a", "b")}},
			facts:  map[handlePair]objectFacts{{"a", "b"}: {Paths: []string{"a.go"}}},
			want:   "depends on `a.go`; and more",
		},
		{
			name:   "nothing named",
			answer: recipeAnswer{Differences: []recipeDifference{{Kind: "objects", Type: "Container!", A: "c1", B: "c2", Note: "n"}}},
			want:   "depends on a changed Container",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := explain(tc.answer, tc.facts, tc.changed)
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

func TestSummary(t *testing.T) {
	require.Equal(t, "12 of 1,011 checks are affected by 3 changed files", summary(12, 1011, changeDescription(affectedSince, []string{"a", "b", "c"})))
	require.Equal(t, "1 of 5 checks are affected by 1 changed file", summary(1, 5, changeDescription(affectedUncommitted, []string{"a"})))
	require.Equal(t, "0 of 1 check is affected by 2 named paths", summary(0, 1, changeDescription(affectedChanged, []string{"a", "b/"})))
	// A directory added or removed as a whole is listed by its own path as well.
	require.Equal(t, "1 of 3 checks are affected by 3 changed files", summary(1, 3, changeDescription(affectedUncommitted, []string{"dagger.toml", "extra/", "extra/main.dang", "extra/dagger-module.toml"})))
	require.Equal(t, "1 of 3 checks are affected by 1 changed file", summary(1, 3, changeDescription(affectedUncommitted, []string{"docs/"})), "a directory with no file listed under it counts")
	require.Equal(t, "1,234,567", thousands(1234567))
	require.Equal(t, "999", thousands(999))
}

func TestFirstLineDropsTheTraceOfAnEnginesError(t *testing.T) {
	require.Equal(t, "only the main client can call this function", firstLine("only the main client can call this function [traceparent:7a57b72d66de430356d211052023b07d-7bd46c51c3edb77b]"))
	require.Equal(t, "a", firstLine("\n  a  \nb"))
	require.Equal(t, "", firstLine(""))
}
