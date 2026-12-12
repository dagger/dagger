package core

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"time"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

// exhaustModule makes results inside its function calls: some it returns,
// most it does not.
const exhaustModule = `
type Exhaust {
  """
  Makes and reads a few intermediate results, and returns none of them.
  """
  pub churn(tag: String!): String! {
    directory
      .withNewFile("a.txt", "a-" + tag)
      .withNewFile("b.txt", "b-" + tag)
      .withNewDirectory("sub-" + tag)
      .file("b.txt")
      .contents
  }

  """
  A directory built inside the call and returned without being read.
  """
  pub tree(tag: String!): Directory! {
    directory.withNewFile("tree.txt", "tree-" + tag).withNewFile("more.txt", "more-" + tag)
  }

  """
  An object holding results built inside the call.
  """
  pub bundle(tag: String!): Bundle! {
    let dir = directory.withNewFile("one.txt", "one-" + tag).withNewFile("two.txt", "two-" + tag)
    Bundle(dir, [dir.file("one.txt"), dir.file("two.txt")], tag)
  }
}

type Bundle {
  pub dir: Directory!
  pub files: [File!]!
  pub tag: String!

  """
  Reads what the bundle holds, in a later call.
  """
  pub read: String! {
    files.map { f => f.contents }.join(",") + ":" + dir.entries.join(",")
  }
}
`

// Every module function call runs in an engine client of its own. What that
// client obtained from the cache is released once the client is gone and its
// caller holds what the call returned, rather than when the session ends: a
// session's calls leave it holding their results, not everything each call
// touched on the way. What a call returned stays usable: a value built inside
// the call and evaluated after it, an object's fields, a later call on the
// object. With the release turned off, the same calls leave the session
// holding several results each.
func (EngineSuite) TestFunctionCallClientResultsAreReleased(ctx context.Context, t *testctx.T) {
	outer := connect(ctx, t)
	e := startClientEngine(ctx, t, outer, "result-ownership")

	type sessionOwnership struct {
		Results      int `json:"results"`
		OwnerScopes  int `json:"owner_scopes"`
		InstallSpans int `json:"install_spans"`
		LazySpans    int `json:"lazy_spans"`
	}
	type ownershipSnapshot struct {
		ScopedResultRelease bool               `json:"scoped_result_release"`
		Sessions            []sessionOwnership `json:"sessions"`
	}
	ownership := func(t *testctx.T, query string) ownershipSnapshot {
		t.Helper()
		raw, err := core.NewQuery(outer).Container().From(alpineImage).
			WithServiceBinding("dev-engine", e.service).
			WithEnvVariable("READ", rand.Text()).
			WithExec([]string{"wget", "-qO-", "http://dev-engine:6060/debug/dagql/ownership" + query}).
			Stdout(ctx)
		require.NoError(t, err)
		var snapshot ownershipSnapshot
		require.NoError(t, json.Unmarshal([]byte(raw), &snapshot))
		return snapshot
	}
	// settled is what the engine's one session holds once no function call's
	// client holds anything of its own anymore.
	settled := func(t *testctx.T) sessionOwnership {
		t.Helper()
		var last ownershipSnapshot
		for range 60 {
			last = ownership(t, "")
			if len(last.Sessions) == 1 && last.Sessions[0].OwnerScopes == 0 {
				return last.Sessions[0]
			}
			time.Sleep(time.Second)
		}
		require.FailNow(t, "function call clients still hold results", "%+v", last)
		return sessionOwnership{}
	}

	// session makes calls in a session of its own, and returns how much more
	// the session holds for each, once they are done.
	const calls = 20
	type growth struct{ results, installSpans, lazySpans float64 }
	session := func(t *testctx.T, name string) growth {
		t.Helper()
		client := e.connect(ctx, t, t.TempDir())
		defer func() { require.NoError(t, client.Close()) }()
		mod := core.NewQuery(client).Directory().
			WithNewFile("dagger.json", `{"name":"exhaust","engineVersion":"latest","sdk":{"source":"dang"}}`).
			WithNewFile("main.dang", exhaustModule)
		require.NoError(t, mod.AsModule().Serve(ctx))
		query := func(query string, vars map[string]any, res any) {
			t.Helper()
			require.NoError(t, client.Do(ctx, &dagger.Request{Query: query, Variables: vars}, &dagger.Response{Data: res}))
		}
		churn := func(tag string) {
			t.Helper()
			var res struct{ Exhaust struct{ Churn string } }
			query(`query($tag: String!) { exhaust { churn(tag: $tag) } }`, map[string]any{"tag": tag}, &res)
			require.Equal(t, "b-"+tag, res.Exhaust.Churn)
		}

		churn(name + "-warm")
		before := settled(t)
		for i := range calls {
			churn(fmt.Sprintf("%s-%d", name, i))
		}
		after := settled(t)
		t.Logf("%s: %d calls: the session holds %d results more (%d -> %d), %d install spans more, %d lazy spans more",
			name, calls, after.Results-before.Results, before.Results, after.Results,
			after.InstallSpans-before.InstallSpans, after.LazySpans-before.LazySpans)

		// A directory built inside a call, and read only once the call's
		// client is gone.
		var tree struct {
			Exhaust struct{ Tree struct{ ID string } }
		}
		query(`query($tag: String!) { exhaust { tree(tag: $tag) { id } } }`, map[string]any{"tag": name}, &tree)
		settled(t)
		var entries struct{ Node struct{ Entries []string } }
		query(`query($id: ID!) { node(id: $id) { ... on Directory { entries } } }`, map[string]any{"id": tree.Exhaust.Tree.ID}, &entries)
		require.ElementsMatch(t, []string{"tree.txt", "more.txt"}, entries.Node.Entries)

		// An object whose fields name results built inside the call: read
		// through the object, by a later call on it, and by its ID.
		var bundle struct {
			Exhaust struct{ Bundle struct{ ID string } }
		}
		query(`query($tag: String!) { exhaust { bundle(tag: $tag) { id } } }`, map[string]any{"tag": name}, &bundle)
		settled(t)
		var read struct {
			Node struct {
				Read  string
				Tag   string
				Dir   struct{ Entries []string }
				Files []struct{ Contents string }
			}
		}
		query(`query($id: ID!) { node(id: $id) { ... on ExhaustBundle { read tag dir { entries } files { contents } } } }`,
			map[string]any{"id": bundle.Exhaust.Bundle.ID}, &read)
		require.Equal(t, fmt.Sprintf("one-%[1]s,two-%[1]s:one.txt,two.txt", name), read.Node.Read)
		require.Equal(t, name, read.Node.Tag)
		require.ElementsMatch(t, []string{"one.txt", "two.txt"}, read.Node.Dir.Entries)
		require.Len(t, read.Node.Files, 2)
		require.Equal(t, "one-"+name, read.Node.Files[0].Contents)
		settled(t)

		return growth{
			results:      float64(after.Results-before.Results) / calls,
			installSpans: float64(after.InstallSpans-before.InstallSpans) / calls,
			lazySpans:    float64(after.LazySpans-before.LazySpans) / calls,
		}
	}

	require.True(t, ownership(t, "").ScopedResultRelease, "function call clients release their results by default")
	released := session(t, "released")
	require.False(t, ownership(t, "?scoped_release=off").ScopedResultRelease)
	kept := session(t, "kept")
	t.Logf("per call, released: %+v; kept for the session: %+v", released, kept)

	// A call leaves the session holding its own result, which its caller
	// holds, and the records of that result.
	require.LessOrEqual(t, released.results, 2.0, "a call leaves the session holding its result, not what it touched")
	require.LessOrEqual(t, released.lazySpans, 2.0)
	// Without the release, it leaves the session holding what it touched.
	require.Greater(t, kept.results, 2*released.results)
	require.Greater(t, kept.lazySpans, 2*released.lazySpans)
	// A call's own spans still record that they returned the long-lived
	// results every call returns, the module's object for one: fewer install
	// spans are kept per call, not none.
	require.Greater(t, kept.installSpans, released.installSpans)
}
