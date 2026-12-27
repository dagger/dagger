package schema

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/remotecache/protocoltest"
	"github.com/stretchr/testify/require"
)

// An engine that has another's record of a read of a Git workspace's files, and
// none of the files, loads the read without asking the remote: the record
// answers what it can, and what needs a file fetches the files then. An
// engine's git commands make mount namespaces, so it runs privileged, in
// test-split's testEbpf.
func TestGitFilesLoaderAsksNothingForAnotherEnginesRead(t *testing.T) {
	t.Parallel()
	if err := gitMountNamespaces(); err != nil {
		t.Skipf("an engine's git commands make mount namespaces, which takes CAP_SYS_ADMIN; testEbpf runs this privileged: %v", err)
	}
	originURL, _, files := gitFollowsOrigin(t)
	origin, err := url.Parse(originURL)
	require.NoError(t, err)
	// The remote both engines reach, which can be made to answer nothing.
	var down atomic.Bool
	forward := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
		r.SetURL(&url.URL{Scheme: origin.Scheme, Host: origin.Host})
	}}
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			http.Error(w, "the remote is down", http.StatusServiceUnavailable)
			return
		}
		forward.ServeHTTP(w, r)
	}))
	t.Cleanup(remote.Close)

	salt := transferTestSalt(t)
	load := func(e *transferTestEngine, session string) (context.Context, dagql.ObjectResult[*core.GitRepository], dagql.ObjectResult[*core.Directory]) {
		ctx := dagql.ContextWithServer(e.session(t, session), e.dag)
		var repo dagql.ObjectResult[*core.GitRepository]
		require.NoError(t, e.dag.Select(ctx, e.dag.Root(), &repo, dagql.Selector{
			Field: "__gitRepository",
			Args:  []dagql.NamedInput{{Name: "url", Value: dagql.NewString(remote.URL + origin.Path)}},
		}))
		read, err := core.LoadGitSparseFiles(ctx, e.dag, repo, &core.GitSparseReadFiles{Files: files})
		require.NoError(t, err)
		return ctx, repo, read
	}

	a := newTransferTestEngine(t, salt)
	a1, _, readA := load(a, "a1")
	require.NoError(t, a.cache.Evaluate(a1, readA))
	recordsOnly := a.export(t, a1, readA)

	b := newTransferTestEngine(t, salt)
	_, err = b.cache.MergeValues(dagql.ContextWithServer(b.session(t, "merge"), b.dag), dagql.CloudCacheID, protocoltest.Download(recordsOnly))
	require.NoError(t, err)
	down.Store(true)
	b1, repoB, readB := load(b, "b1")
	require.True(t, readB.HitCache(), "the other engine's record is hit")

	reader, err := core.GitFilesLoaderOf(b.dag, repoB)(b1, files)
	require.NoError(t, err, "loading a read another engine made must not ask the remote")
	require.True(t, dagql.HasPendingLazyComputation(readB), "the load fetched nothing")

	// The record has no answer for a file's contents, so reading one fetches.
	down.Store(false)
	contents, err := reader(b1, "d0/f00.txt")
	require.NoError(t, err)
	require.Equal(t, "file 0\n", string(contents))
	require.False(t, dagql.HasPendingLazyComputation(readB))
}
