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
