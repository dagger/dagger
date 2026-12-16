package core

// These tests cover a module served from a private Git repository by a module
// of a Git workspace, when the workspace has a new commit: a call on the
// private module that takes nothing the commit changed must be reused, as
// the calls of a module from a repository that needs no credentials are.
//
// See also:
// - module_serve_git_trust_test.go: which clients a module's serveModule may
//   use the session's Git credentials for.
// - checks_caching_test.go: the nested engine and fake Cloud these tests
//   read cache outcomes from.

import (
	"context"
	"crypto/rand"
	"fmt"
	"regexp"
	"strings"

	"dagger.io/dagger/core"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql/call/callpbv1"
)

// privateCommitsProbeSource is a module whose stamp is the time its code ran
// at, so equal stamps from two sessions come from one execution of the call.
// Nothing a nested call could return from the cache can stand in for it.
const privateCommitsProbeSource = `package main

import (
	"strconv"
	"time"
)

type Probe struct{}

func (m *Probe) Stamp(key string) string {
	return key + ":" + strconv.FormatInt(time.Now().UnixNano(), 10)
}
`

const privateCommitsProbeManifest = `{"name":"probe","engineVersion":"latest","sdk":{"source":"go"},"source":"."}`

// privateCommitsCallerSource is the module of the workspace that serves the
// private module from its address and calls it with a fixed key. A generated
// module client does the same: it serves the address when first used. Its
// round argument takes no part in the call: it only makes this call differ
// from the last session's, so that it is executed in each session and reaches
// the private module.
const privateCommitsCallerSource = `package main

import "context"

type Caller struct{}

func (m *Caller) Stamp(ctx context.Context, address string, round string) (string, error) {
	if err := dag.ServeModule(ctx, address); err != nil {
		return "", err
	}
	var stamp string
	q := dag.QueryBuilder().Select("probe").Select("stamp").Arg("key", "fixed").Bind(&stamp)
	return stamp, q.Execute(ctx)
}
`

// privateCommitsSpan is a span the fake Cloud received: the engine session it
// belongs to, its parent, and its string attributes, among them the cache
// outcome of the call it records.
type privateCommitsSpan struct {
	Session  string            `json:"session"`
	SpanID   string            `json:"spanID"`
	ParentID string            `json:"parentID"`
	Name     string            `json:"name"`
	Attrs    map[string]string `json:"attrs"`
}

// outcome is the cache outcome of the call the span records, with a mark
// when the call found earlier results and refused them for a secret or socket
// its session had not loaded.
func (s privateCommitsSpan) outcome() string {
	outcome := s.Attrs["dagger.io/cache.outcome"]
	if s.Attrs["dagger.io/cache.miss.incompatible_candidates"] == "true" {
		outcome += "+incompatible_candidates"
	}
	return outcome
}

// privateCommitsNewSpans returns each span of the engine sessions the fake
// Cloud has received since the sessions in seen, and adds those sessions to
// seen. A span is exported when it starts and again when it ends, so each is
// the merge of its exports, the later one's attributes winning.
func privateCommitsNewSpans(ctx context.Context, t *testctx.T, cloud telemetrySplitCloud, seen map[string]bool) []privateCommitsSpan {
	t.Helper()
	var spans []privateCommitsSpan
	byID := map[string]int{}
	sessions := map[string]bool{}
	for _, line := range readTelemetrySplitLines[privateCommitsSpan](ctx, t, cloud, "v1/traces.json.spans") {
		if line.Session == "" || seen[line.Session] {
			continue
		}
		sessions[line.Session] = true
		i, ok := byID[line.SpanID]
		if !ok {
			byID[line.SpanID] = len(spans)
			if line.Attrs == nil {
				line.Attrs = map[string]string{}
			}
			spans = append(spans, line)
			continue
		}
		for k, v := range line.Attrs {
			spans[i].Attrs[k] = v
		}
	}
	for session := range sessions {
		seen[session] = true
	}
	return spans
}

// privateCommitsNamed returns the spans of spans named name.
func privateCommitsNamed(spans []privateCommitsSpan, name string) []privateCommitsSpan {
	var named []privateCommitsSpan
	for _, s := range spans {
		if s.Name == name {
			named = append(named, s)
		}
	}
	return named
}

// privateCommitsUnder returns the spans of spans that are one of roots, or
// have one as an ancestor.
func privateCommitsUnder(spans, roots []privateCommitsSpan) []privateCommitsSpan {
	inside := map[string]bool{}
	for _, s := range roots {
		inside[s.SpanID] = true
	}
	// A span's parent may be exported after it, so settle the set by passes.
	for grown := true; grown; {
		grown = false
		for _, s := range spans {
			if !inside[s.SpanID] && inside[s.ParentID] {
				inside[s.SpanID] = true
				grown = true
			}
		}
	}
	var under []privateCommitsSpan
	for _, s := range spans {
		if inside[s.SpanID] {
			under = append(under, s)
		}
	}
	return under
}

// privateCommitsLoads returns the calls that load the module serveModule
// serves: the asModule calls whose nearest ancestor that reports a cache
// outcome is a serveModule call. Another asModule call is made while the
// module source is resolved, which can hit though the load does not, and
// the span of a call has a twin that reports no outcome, which does not
// count as an ancestor.
func privateCommitsLoads(spans []privateCommitsSpan) []privateCommitsSpan {
	byID := map[string]privateCommitsSpan{}
	for _, s := range spans {
		byID[s.SpanID] = s
	}
	var loads []privateCommitsSpan
	for _, s := range privateCommitsNamed(spans, "ModuleSource.asModule") {
		if s.Attrs["dagger.io/cache.outcome"] == "" {
			continue
		}
		for p, ok := byID[s.ParentID]; ok; p, ok = byID[p.ParentID] {
			if p.Attrs["dagger.io/cache.outcome"] != "" {
				if p.Name == "Query.serveModule" {
					loads = append(loads, s)
				}
				break
			}
		}
	}
	return loads
}

// privateCommitsServedModule returns the spans of a session that load the
// module the workspace's module served, and call it: everything under the
// load, and the stamp call.
func privateCommitsServedModule(spans []privateCommitsSpan) []privateCommitsSpan {
	return append(privateCommitsUnder(spans, privateCommitsLoads(spans)), privateCommitsNamed(spans, "Probe.stamp")...)
}

// privateCommitsSecretLabel names a Query.setSecret call by what it makes: the
// secret named after the repository, by that name, or the one that has a name
// per token, which is named after a hash of the token, as "(named by the
// token)". It is empty for a span without the call's frame.
func privateCommitsSecretLabel(s privateCommitsSpan) string {
	var frame callpbv1.Call
	if err := frame.Decode(s.Attrs["dagger.io/dag.call"]); err != nil {
		return ""
	}
	for _, arg := range frame.GetArgs() {
		if arg.GetName() != "name" {
			continue
		}
		if name := arg.GetValue().GetString_(); strings.HasPrefix(name, "git-credential:") {
			return name
		}
		return "(named by the token)"
	}
	return ""
}

// privateCommitsHandles returns the handle of each secret that a session's
// serveModule made, by the label of the secret.
func privateCommitsHandles(spans []privateCommitsSpan) map[string]string {
	handles := map[string]string{}
	for _, s := range privateCommitsUnder(spans, privateCommitsNamed(spans, "Query.serveModule")) {
		handle := s.Attrs["dagger.io/dag.content_preferred_digest"]
		if s.Name != "Query.setSecret" || handle == "" {
			continue
		}
		if label := privateCommitsSecretLabel(s); label != "" {
			handles[label] = handle
		}
	}
	return handles
}

// privateCommitsReport describes what a session did with the private module,
// for the test log: the cache outcome of the calls that serveModule makes and
// of the module's own call, the credential secrets it made, each with its
// handle. It counts the calls under the module's load, and does not list them.
func privateCommitsReport(label, stamp string, spans []privateCommitsSpan) string {
	var report strings.Builder
	fmt.Fprintf(&report, "%s: stamp %q\n", label, stamp)

	children := map[string][]privateCommitsSpan{}
	for _, s := range spans {
		children[s.ParentID] = append(children[s.ParentID], s)
	}
	// Spans that report no outcome are the twins of calls, which don't count
	// as a level.
	var walk func(s privateCommitsSpan, depth int)
	walk = func(s privateCommitsSpan, depth int) {
		if outcome := s.outcome(); outcome != "" {
			if depth <= 2 {
				fmt.Fprintf(&report, "  %s%s: %s\n", strings.Repeat("  ", depth), s.Name, outcome)
			}
			depth++
		}
		for _, child := range children[s.SpanID] {
			walk(child, depth)
		}
	}
	serves := privateCommitsUnder(spans, privateCommitsNamed(spans, "Query.serveModule"))
	for _, s := range privateCommitsNamed(spans, "Query.serveModule") {
		walk(s, 0)
	}
	for _, s := range privateCommitsNamed(spans, "Probe.stamp") {
		fmt.Fprintf(&report, "  %s: %s\n", s.Name, s.outcome())
	}

	var calls, hit, executed, refused int
	for _, s := range privateCommitsUnder(spans, privateCommitsLoads(spans)) {
		switch s.Attrs["dagger.io/cache.outcome"] {
		case "hit":
			hit++
		case "executed":
			executed++
			if s.Attrs["dagger.io/cache.miss.incompatible_candidates"] == "true" {
				refused++
			}
		default:
			continue
		}
		calls++
	}
	fmt.Fprintf(&report, "  calls of the load: %d, %d hit, %d executed, %d of those after refusing earlier results\n", calls, hit, executed, refused)

	// The call's own span carries the secret's handle, as its content digest.
	for _, s := range serves {
		if s.Name != "Query.setSecret" {
			continue
		}
		if handle := s.Attrs["dagger.io/dag.content_preferred_digest"]; handle != "" {
			fmt.Fprintf(&report, "  setSecret %s: handle %s\n", privateCommitsSecretLabel(s), handle)
		}
	}
	return report.String()
}

// privateCommitsRefused returns the spans of a session that loaded or called
// the private module and found earlier results that its session could not use
// for lack of a secret or socket.
func privateCommitsRefused(spans []privateCommitsSpan) []string {
	var refused []string
	for _, s := range privateCommitsServedModule(spans) {
		if s.Attrs["dagger.io/cache.miss.incompatible_candidates"] == "true" {
			refused = append(refused, s.Name)
		}
	}
	return refused
}

// TestServeModulePrivateGitAcrossWorkspaceCommits asserts that a module of a
// Git workspace that serves a module from a private Git repository gets its
// calls on that module reused at the next commit of the workspace. The
// workspace declares the private module as the calling module's Git client,
// and the session's Git credentials reach the engine through the client's
// credential helper.
//
// The private module's stamp is the time its code ran at, so a stamp equal
// to the last one is a call reused. Sessions run in turn on one engine:
//
//   - commit 1 of the workspace, twice, as a control for the commit;
//   - commit 2, which adds a file the call does not take;
//   - the main client, which serves the same module itself, at each commit,
//     as a control for the module that serves it.
//
// The log of the test says, for each session, the cache outcome of the calls
// that load and call the private module, and the handle of the credential
// secret the engine made for it.
func (ModuleLoadingSuite) TestServeModulePrivateGitAcrossWorkspaceCommits(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	// The private repository requires a token. The module is pinned to its
	// commit, as a customer's module is.
	privateGit := makeGitDir(c, core.NewQuery(c).Directory().
		WithNewFile("probe/dagger.json", privateCommitsProbeManifest).
		WithNewFile("probe/main.go", privateCommitsProbeSource), "main")
	head, err := core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		WithMountedDirectory("/srv", privateGit).
		WithExec([]string{"git", "-C", "/srv/repo.git", "rev-parse", "main"}).
		Stdout(ctx)
	require.NoError(t, err)
	repoURL := serveGitTrustGitDir(ctx, t, c, privateGit, core.NewQuery(c).SetSecret("private-commits-token", serveGitTrustToken))
	address := repoURL + "/probe@" + strings.TrimSpace(head)

	// The workspace has two commits. The second adds a file that neither
	// module takes.
	workspace := core.NewQuery(c).Directory().
		WithNewFile("dagger.toml", serveGitTrustWorkspaceConfig(address)).
		WithNewFile("modules/caller/dagger.json", serveTreeCallerManifest).
		WithNewFile("modules/caller/main.go", privateCommitsCallerSource)
	history := core.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		WithDirectory("/repo", workspace).
		WithWorkdir("/repo").
		WithExec([]string{"sh", "-c", `set -e
git config --global user.email "root@localhost"
git config --global user.name "Test User"
git init -q -b main
git add -A && git commit -qm first && git tag first
echo notes > NOTES.md
git add -A && git commit -qm second && git tag second
`}).
		Directory("/repo")
	workspaceURL := workspaceSelectionRemoteRepo(ctx, t, c, makeGitDir(c, history, "main"))

	// An engine of its own, which reports to a fake Cloud, so that each
	// call's cache outcome can be read. The client's credential helper
	// answers for the private repository only.
	cloud := newTelemetrySplitCloud(t, c)
	engine, err := devEngineContainerAsService(telemetrySplitEngineWithoutCloud(c, devEngineContainer(c))).Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = engine.Stop(ctx) })
	host := strings.TrimSuffix(repoURL, "/repo.git")
	helper := fmt.Sprintf(`!f() { test "$1" = get && printf 'username=x-access-token\npassword=%s\n'; }; f`, serveGitTrustToken)
	setup := core.ContainerWithExecOpts{DisableDaggerInDagger: true}
	client := telemetrySplitClient(ctx, t, c, daggerCliFile(t, c), engine, cloud).
		WithExec([]string{"apk", "add", "git", "curl"}, setup).
		WithExec([]string{"git", "config", "--global", "credential." + host + ".helper", helper}, setup)

	seen := map[string]bool{}
	type session struct {
		stamp string
		spans []privateCommitsSpan
	}
	run := func(label string, args ...string) (string, []privateCommitsSpan) {
		t.Helper()
		out, err := client.
			WithEnvVariable("CACHEBUSTER", rand.Text()).
			WithExec(append([]string{"/bin/dagger"}, args...), core.ContainerWithExecOpts{DisableDaggerInDagger: true}).
			Stdout(ctx)
		require.NoError(t, err, label)
		return out, privateCommitsNewSpans(ctx, t, cloud, seen)
	}
	// calledAt is a session at tag whose workspace module serves the private
	// module and calls it.
	calledAt := func(label, tag, round string) session {
		t.Helper()
		out, spans := run(label, "--progress=report", "-W", workspaceURL+"@"+tag, "call", "caller", "stamp", "--address="+address, "--round="+round)
		stamp := strings.TrimSpace(out)
		require.Regexp(t, `^fixed:[0-9]+$`, stamp, label)
		t.Log(privateCommitsReport(label, stamp, spans))
		return session{stamp, spans}
	}
	// servedAt is a session at tag in which the main client serves the
	// private module and calls it, through the session's API, as a program a
	// user runs does.
	servedAt := func(label, tag string) session {
		t.Helper()
		script := fmt.Sprintf(`q() { curl -s -u "$DAGGER_SESSION_TOKEN:" -H 'Content-Type: application/json' -d "$1" "http://127.0.0.1:$DAGGER_SESSION_PORT/query"; echo; }
q '{"query":"{serveModule(address: \"%s\")}"}'
q '{"query":"{probe{stamp(key: \"fixed\")}}"}'
`, address)
		out, spans := run(label, "--progress=report", "-W", workspaceURL+"@"+tag, "run", "sh", "-c", script)
		match := regexp.MustCompile(`"stamp":"(fixed:[0-9]+)"`).FindStringSubmatch(out)
		if match == nil {
			// Say so without ending the test, which still has the sessions
			// of the workspace's module to report on.
			t.Errorf("%s: the main client's call on the private module gave: %s", label, out)
			return session{spans: spans}
		}
		t.Log(privateCommitsReport(label, match[1], spans))
		return session{match[1], spans}
	}

	first := calledAt("commit 1", "first", "1")
	sameCommit := calledAt("commit 1 again", "first", "2")
	nextCommit := calledAt("commit 2", "second", "3")
	mainFirst := servedAt("main client, commit 1", "first")
	mainNext := servedAt("main client, commit 2", "second")

	// loadOutcome is the cache outcome of the call that loads the private
	// module in a session, which must be the one call that serveModule makes
	// to load it.
	loadOutcome := func(t *testctx.T, s session) string {
		t.Helper()
		loads := privateCommitsLoads(s.spans)
		require.Len(t, loads, 1, "the session's spans must show the one call that loads the private module")
		return loads[0].Attrs["dagger.io/cache.outcome"]
	}

	t.Run("a call on the private module is reused in another session of the same commit", func(ctx context.Context, t *testctx.T) {
		require.Equal(t, first.stamp, sameCommit.stamp)
		require.Equal(t, "hit", loadOutcome(t, sameCommit), "the load must be a hit when its session can be served the earlier result")
	})

	t.Run("a call on the private module is reused at the next commit of the workspace", func(ctx context.Context, t *testctx.T) {
		require.Equal(t, first.stamp, nextCommit.stamp)
	})

	t.Run("the private module's load is reused at the next commit of the workspace", func(ctx context.Context, t *testctx.T) {
		require.Equal(t, "hit", loadOutcome(t, nextCommit))
	})

	t.Run("loading and calling the private module at the next commit refuses no earlier result", func(ctx context.Context, t *testctx.T) {
		loadOutcome(t, nextCommit)
		refused := privateCommitsRefused(nextCommit.spans)
		require.Empty(t, refused, "%d calls of the private module's load and call found earlier results and refused them, such as %v", len(refused), refused[:min(len(refused), 5)])
	})

	t.Run("a call on the private module is shared between the workspace's module and the main client at the same commit", func(ctx context.Context, t *testctx.T) {
		require.NotEmpty(t, mainFirst.stamp)
		require.Equal(t, first.stamp, mainFirst.stamp)
		require.Equal(t, "hit", loadOutcome(t, mainFirst), "the main client's load must be served what the workspace's module made")
	})

	t.Run("the credential's secrets have the main client's handles in every session", func(ctx context.Context, t *testctx.T) {
		want := privateCommitsHandles(mainFirst.spans)
		require.Len(t, want, 2, "the main client's serveModule makes the credential's two secrets")
		require.Equal(t, want, privateCommitsHandles(mainNext.spans))
		require.Equal(t, want, privateCommitsHandles(first.spans))
		require.Equal(t, want, privateCommitsHandles(sameCommit.spans))
		require.Equal(t, want, privateCommitsHandles(nextCommit.spans))
	})

	t.Run("a call on the private module the main client serves is reused at the next commit", func(ctx context.Context, t *testctx.T) {
		require.NotEmpty(t, mainFirst.stamp)
		require.Equal(t, mainFirst.stamp, mainNext.stamp)
		require.Equal(t, "hit", loadOutcome(t, mainNext))
	})
}
