package core

import (
	"context"
	"crypto/rand"
	"fmt"
	"slices"
	"strings"

	"dagger.io/dagger"
	"dagger.io/dagger/core"

	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGitWorkspaceCommitMetadataNeedsNoFetch asserts that the metadata of the
// commit a Git workspace was loaded from is read from what loading it fetched,
// without fetching the commit's files, and that a caller who can't read the
// repository isn't given it from there.
func (WorkspaceSuite) TestGitWorkspaceCommitMetadataNeedsNoFetch(ctx context.Context, t *testctx.T) {
	sink := newAgentTraceSink(t)
	c := connect(ctx, t, sink.clientOpts()...)

	srv := core.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"apk", "add", "git"}).
		WithNewFile("/repo/data/file.txt", rand.Text()+"\n").
		WithWorkdir("/repo").
		WithEnvVariable("GIT_AUTHOR_NAME", "Author").
		WithEnvVariable("GIT_AUTHOR_EMAIL", "author@localhost").
		WithEnvVariable("GIT_COMMITTER_NAME", "Committer").
		WithEnvVariable("GIT_COMMITTER_EMAIL", "committer@localhost").
		WithEnvVariable("GIT_AUTHOR_DATE", "2024-02-03T04:05:06Z").
		WithEnvVariable("GIT_COMMITTER_DATE", "2024-02-03T04:05:06Z").
		WithExec([]string{"sh", "-c", `set -e
git init -q -b main
git add -A
git commit -qm "parent subject"
echo changed >> data/file.txt
git commit -qam "head subject"
git clone -q --bare /repo /served/repo.git
git -C /served/repo.git config uploadpack.allowFilter true
git -C /served/repo.git config uploadpack.allowAnySHA1InWant true
git -C /served/repo.git update-server-info
git rev-parse HEAD > /head
git rev-parse HEAD~1 > /parent
`})
	sha := func(path string) string {
		out, err := srv.File(path).Contents(ctx)
		require.NoError(t, err)
		return strings.TrimSpace(out)
	}
	head, parent := sha("/head"), sha("/parent")

	token := "token-" + rand.Text()
	gitSrv, _ := gitSmartHTTPServiceDirAuth(ctx, t, c, "", srv.Directory("/served"), "", core.NewQuery(c).SetSecret("metadata-token-"+rand.Text(), token))
	gitSrv, err := gitSrv.Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = gitSrv.Stop(ctx) })
	host, err := gitSrv.Hostname(ctx)
	require.NoError(t, err)
	out, err := core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"getent", "hosts", host}).
		Stdout(ctx)
	require.NoError(t, err)
	fields := strings.Fields(out)
	require.NotEmpty(t, fields, "unexpected getent output: %q", out)
	repo := "http://" + fields[0] + "/repo.git"

	// gitQuery reads selection from a commit of the repository, in a session of
	// its own.
	gitQuery := func(token, commit, selection string) (map[string]any, error) {
		other := connect(ctx, t)
		auth := ""
		if token != "" {
			id, err := core.NewQuery(other).SetSecret("metadata-read-"+rand.Text(), token).ID(ctx)
			require.NoError(t, err)
			auth = fmt.Sprintf(", httpAuthToken: %q", id)
		}
		var res map[string]any
		err := other.Do(ctx, &dagger.Request{Query: fmt.Sprintf(
			`query{git(url: %q%s){commit(id: %q){%s}}}`, repo, auth, commit, selection,
		)}, &dagger.Response{Data: &res})
		return res, err
	}
	// workspaceQuery loads the workspace at the head commit by its SHA, and
	// runs query against it.
	workspaceQuery := func(query string) string {
		out, err := core.NewQuery(c).Container().From(alpineImage).
			WithExec([]string{"apk", "add", "git"}).
			WithExec([]string{"git", "config", "--global", "credential.helper",
				"!f() { echo username=x-access-token; echo password=" + token + "; }; f"}).
			WithMountedFile(testCLIBinPath, daggerCliFile(t, c)).
			WithWorkdir("/empty").
			// A server can get the address of an earlier run's, and that
			// run's exec of this query must not stand in for this one.
			WithEnvVariable("CACHEBUSTER", rand.Text()).
			With(workspaceSelectionDaggerQuery(query, "-W", repo+"@"+head)).
			Stdout(ctx)
		require.NoError(t, err)
		return out
	}
	const metadata = `parentShas messageHeadline committedDate authorName`

	// A commit that no workspace load fetched is read as it always was.
	res, err := gitQuery(token, parent, `messageHeadline`)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"git": map[string]any{"commit": map[string]any{"messageHeadline": "parent subject"}}}, res)

	// Neither read fetches the commit again: a directory read with an include
	// takes the files it needs into the blobless mirror, and the metadata is in
	// the commit object that loading fetched.
	require.JSONEq(t, `{"currentWorkspace": {
		"directory": {"entries": ["file.txt"]},
		"git": {"head": {"targetCommit": {
			"parentShas": ["`+parent+`"],
			"messageHeadline": "head subject",
			"committedDate": "2024-02-03T04:05:06Z",
			"authorName": "Author"
		}}}
	}}`, workspaceQuery(`{currentWorkspace{
		directory(path: "/data", include: ["**"]){entries}
		git{head{targetCommit{`+metadata+`}}}
	}}`))

	// Loading the workspace left the head commit in the engine's blobless
	// mirror. It is served from there only to a caller who can list the remote,
	// which one with a wrong token, or none, cannot.
	for _, wrong := range []string{token + "-wrong", ""} {
		res, err := gitQuery(wrong, head, metadata)
		assert.ErrorContains(t, err, "git authentication failed", "token %q was served %v", wrong, res)
	}

	// Reading the tree is what fetches the commit's files.
	require.JSONEq(t, `{"currentWorkspace": {"git": {"head": {"targetCommit": {"tree": {"entries": [".git/", "data/"]}}}}}}`,
		workspaceQuery(`{currentWorkspace{git{head{targetCommit{tree{entries}}}}}}`))

	// The sessions' spans have all arrived once this client's has ended.
	require.NoError(t, c.Close())
	var fetches, listings []string
	sink.read(func(db *dagui.DB) {
		for _, span := range db.Spans.Order {
			switch {
			case span.Name == "fetching "+repo:
				fetches = append(fetches, spanCallers(span))
			case strings.HasPrefix(span.Name, "git ls-remote ") && strings.Contains(span.Name, repo):
				listings = append(listings, spanCallers(span))
			case span.Name == "read mirrored git commit":
				t.Logf("read of a commit from the blobless mirror took %s, under %s", span.EndTime.Sub(span.StartTime), spanCallers(span))
			}
		}
	})
	t.Logf("fetches of the repository:\n%s", strings.Join(fetches, "\n"))
	t.Logf("listings of the repository:\n%s", strings.Join(listings, "\n"))

	underMetadata := func(callers string) bool {
		return slices.ContainsFunc(strings.Fields(metadata), func(field string) bool {
			return strings.Contains(callers, "GitCommit."+field)
		})
	}
	require.Len(t, fetches, 2, "one fetch to load the workspace, and one for its commit's tree")
	require.False(t, slices.ContainsFunc(fetches, underMetadata), "reading metadata fetched the commit again")
	// A directory read that fetched every file would leave this read nothing to
	// fetch.
	require.True(t, slices.ContainsFunc(fetches, func(callers string) bool {
		return strings.Contains(callers, "GitCommit.tree")
	}), "no fetch for the commit's tree")
	require.NotEmpty(t, listings, "the trace shows no listing of the repository, even for loading it")
	require.False(t, slices.ContainsFunc(listings, underMetadata), "reading metadata listed the repository again")
}

// spanCallers names the spans a span ran under, the nearest first.
func spanCallers(span *dagui.Span) string {
	var names []string
	for p := span.ParentSpan; p != nil; p = p.ParentSpan {
		names = append(names, p.Name)
	}
	return strings.Join(names, " < ")
}
