package core

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/stretchr/testify/require"
)

func TestDaggerGetEligible(t *testing.T) {
	for _, tc := range []struct {
		ref  string
		want bool
	}{
		{"www.marcosnils.com/go", true},
		{"https://www.marcosnils.com/go", true},
		{"github.com/dagger/dagger", true},
		{"www.marcosnils.com/go@v1.2.3", true},
		{"http://example.com/mod", false},
		{"ssh://git@github.com/foo/bar", false},
		{"git://example.com/foo", false},
		{"git@github.com:foo/bar", false},
		{"./local/path", false},
		{"/abs/path", false},
		{"nodot/path", false},
		{"", false},
	} {
		t.Run(tc.ref, func(t *testing.T) {
			require.Equal(t, tc.want, daggerGetEligible(tc.ref))
		})
	}
}

func TestDaggerGetProbe(t *testing.T) {
	// Server redirects only the exact dagger-get probe and echoes the flag back
	// in Location to verify it gets stripped.
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get(daggerGetQueryParam) == "1" && r.URL.Path == "/go" {
			http.Redirect(w, r, "https://github.com/dagger/dagger?dagger-get=1", http.StatusTemporaryRedirect)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	oldClient := daggerGetClient
	daggerGetClient = srv.Client()
	daggerGetClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	defer func() { daggerGetClient = oldClient }()

	host := srv.Listener.Addr().String()

	t.Run("redirect strips dagger-get and preserves version", func(t *testing.T) {
		got := daggerGetProbe(t.Context(), "https://"+host+"/go@v1.2.3")
		require.Equal(t, "https://github.com/dagger/dagger@v1.2.3", got)
	})

	t.Run("redirect without version", func(t *testing.T) {
		got := daggerGetProbe(t.Context(), "https://"+host+"/go")
		require.Equal(t, "https://github.com/dagger/dagger", got)
	})

	t.Run("no redirect falls back to original", func(t *testing.T) {
		ref := "https://" + host + "/other"
		require.Equal(t, ref, daggerGetProbe(t.Context(), ref))
	})
}

func TestDaggerGetProbeRejectsNonHTTPSLocation(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://github.com/dagger/dagger", http.StatusFound)
	}))
	defer srv.Close()

	oldClient := daggerGetClient
	daggerGetClient = srv.Client()
	daggerGetClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	defer func() { daggerGetClient = oldClient }()

	ref := "https://" + srv.Listener.Addr().String() + "/go"
	require.Equal(t, ref, daggerGetProbe(t.Context(), ref))
}

func TestDaggerGetProbeIgnoresCanonicalizationRedirects(t *testing.T) {
	// GitHub (and other hosts) 301 "repo.git" -> "repo", "www." -> apex, etc.
	// for the same repository. These must not be treated as dagger-get
	// redirects: the user's ref must stay untouched.
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		switch {
		case strings.HasSuffix(r.URL.Path, ".git"):
			http.Redirect(w, r,
				"https://"+host+strings.TrimSuffix(r.URL.Path, ".git")+"?"+r.URL.RawQuery,
				http.StatusMovedPermanently)
		case strings.HasSuffix(r.URL.Path, "/slash/"):
			http.Redirect(w, r, "https://"+host+strings.TrimSuffix(r.URL.Path, "/"), http.StatusMovedPermanently)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	oldClient := daggerGetClient
	daggerGetClient = srv.Client()
	daggerGetClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	defer func() { daggerGetClient = oldClient }()

	host := srv.Listener.Addr().String()

	t.Run("dot-git canonicalization is ignored", func(t *testing.T) {
		ref := "https://" + host + "/dagger/dagger.git"
		require.Equal(t, ref, daggerGetProbe(t.Context(), ref))
	})

	t.Run("dot-git canonicalization with version is ignored", func(t *testing.T) {
		ref := "https://" + host + "/dagger/dagger.git@v0.16.2"
		require.Equal(t, ref, daggerGetProbe(t.Context(), ref))
	})

	t.Run("trailing-slash canonicalization is ignored", func(t *testing.T) {
		ref := "https://" + host + "/foo/slash/"
		require.Equal(t, ref, daggerGetProbe(t.Context(), ref))
	})
}

func TestDaggerGetProbeIgnoresAuthWallRedirects(t *testing.T) {
	// GitLab 302s unauthenticated repo paths to /users/sign_in and drops the
	// query string. Without the dagger-get marker in Location, the redirect
	// must be ignored.
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://"+r.Host+"/users/sign_in", http.StatusFound)
	}))
	defer srv.Close()

	oldClient := daggerGetClient
	daggerGetClient = srv.Client()
	daggerGetClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	defer func() { daggerGetClient = oldClient }()

	host := srv.Listener.Addr().String()
	ref := "https://" + host + "/dagger-modules/test/more/dagger-test-modules-public/top-level@d730fb3af8757e1ca293e01aa4fcfd510a6e40e5"
	require.Equal(t, ref, daggerGetProbe(t.Context(), ref))
}

func TestResolveDaggerGetRedirectCachesPerSession(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Redirect(w, r, "https://github.com/dagger/dagger?dagger-get=1", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()

	oldClient := daggerGetClient
	daggerGetClient = srv.Client()
	daggerGetClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	defer func() { daggerGetClient = oldClient }()

	cache, err := dagql.NewCache(t.Context(), "", nil, nil)
	require.NoError(t, err)

	ctxForSession := func(sessionID string) context.Context {
		ctx := engine.ContextWithClientMetadata(t.Context(), &engine.ClientMetadata{SessionID: sessionID})
		return dagql.ContextWithCache(ctx, cache)
	}

	ref := "https://" + srv.Listener.Addr().String() + "/go"
	ctxA := ctxForSession("session-a")
	ctxB := ctxForSession("session-b")

	resolved, err := ResolveDaggerGetRedirect(ctxA, ref)
	require.NoError(t, err)
	require.Equal(t, "https://github.com/dagger/dagger", resolved)
	resolved, err = ResolveDaggerGetRedirect(ctxA, ref)
	require.NoError(t, err)
	require.Equal(t, "https://github.com/dagger/dagger", resolved)
	require.EqualValues(t, 1, requests.Load(), "same-session lookup should hit the cache")

	resolved, err = ResolveDaggerGetRedirect(ctxB, ref)
	require.NoError(t, err)
	require.Equal(t, "https://github.com/dagger/dagger", resolved)
	require.EqualValues(t, 2, requests.Load(), "different sessions should not share redirect results")
}

func TestResolveDaggerGetRedirectSkipsKnownCodeHosts(t *testing.T) {
	// Answer every probe the way GitHub answers one for a renamed repository:
	// a redirect to another repository that keeps the query. A probe that
	// reached a known code host would rewrite the ref.
	var requests atomic.Int32
	daggerGetClientForTest(t, func(r *http.Request) (*http.Response, error) {
		requests.Add(1)
		return &http.Response{
			StatusCode: http.StatusMovedPermanently,
			Header:     http.Header{"Location": {"https://github.com/new-owner/repo?" + r.URL.RawQuery}},
			Body:       http.NoBody,
			Request:    r,
		}, nil
	})

	cache, err := dagql.NewCache(t.Context(), "", nil, nil)
	require.NoError(t, err)
	ctx := engine.ContextWithClientMetadata(t.Context(), &engine.ClientMetadata{SessionID: "session"})
	ctx = dagql.ContextWithCache(ctx, cache)

	for _, ref := range []string{
		"github.com/old-owner/repo",
		"github.com/old-owner/repo/sub@v1.0.0",
		"https://github.com/old-owner/repo@main",
		"https://git@github.com/old-owner/repo",
		"bitbucket.org/old-owner/repo",
		"codeberg.org/old-owner/repo/sub",
	} {
		resolved, err := ResolveDaggerGetRedirect(ctx, ref)
		require.NoError(t, err)
		require.Equal(t, ref, resolved)
	}
	require.Zero(t, requests.Load(), "known code hosts must not be probed")

	resolved, err := ResolveDaggerGetRedirect(ctx, "example.com/go@v1.0.0")
	require.NoError(t, err)
	require.Equal(t, "https://github.com/new-owner/repo@v1.0.0", resolved)
	require.EqualValues(t, 1, requests.Load(), "other hosts are still probed")
}

// daggerGetClientForTest answers every redirect probe with respond for the
// rest of the test.
func daggerGetClientForTest(t *testing.T, respond func(*http.Request) (*http.Response, error)) {
	t.Helper()
	oldClient := daggerGetClient
	daggerGetClient = &http.Client{
		Transport:     roundTripFunc(respond),
		CheckRedirect: oldClient.CheckRedirect,
	}
	t.Cleanup(func() { daggerGetClient = oldClient })
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestResolveDaggerGetRedirectRequiresSessionInfrastructure(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Redirect(w, r, "https://github.com/dagger/dagger", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()

	oldClient := daggerGetClient
	daggerGetClient = srv.Client()
	daggerGetClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	defer func() { daggerGetClient = oldClient }()

	cache, err := dagql.NewCache(t.Context(), "", nil, nil)
	require.NoError(t, err)

	ref := "https://" + srv.Listener.Addr().String() + "/go"
	for name, ctx := range map[string]context.Context{
		"no session infrastructure": t.Context(),
		"cache without metadata":    dagql.ContextWithCache(t.Context(), cache),
		"metadata without cache": engine.ContextWithClientMetadata(t.Context(), &engine.ClientMetadata{
			SessionID: "session-a",
		}),
	} {
		t.Run(name, func(t *testing.T) {
			resolved, err := ResolveDaggerGetRedirect(ctx, ref)
			require.NoError(t, err)
			require.Equal(t, ref, resolved)
		})
	}
	require.Zero(t, requests.Load())
}

func TestResolveDaggerGetRedirectUsesWorkspaceLock(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Redirect(w, r, "https://github.com/dagger/dagger?dagger-get=1", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()

	oldClient := daggerGetClient
	daggerGetClient = srv.Client()
	daggerGetClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	defer func() { daggerGetClient = oldClient }()

	lock := workspace.NewLock()
	ref := "https://127.0.0.1/go"
	require.NoError(t, lock.SetLookup(
		workspace.CoreLockNamespace,
		workspace.LockOperationVanityURL,
		[]any{ref},
		"https://github.com/dagger/dagger",
	))
	ctx := ContextWithQuery(t.Context(), &Query{Server: &mockServer{workspaceLock: lock}})

	for _, input := range []string{ref + "@main", strings.TrimPrefix(ref, "https://") + "@main"} {
		resolved, err := ResolveDaggerGetRedirect(ctx, input)
		require.NoError(t, err)
		require.Equal(t, "https://github.com/dagger/dagger@main", resolved)
	}
	require.Zero(t, requests.Load(), "lock hit should avoid the HTTP probe")
}

func TestResolveDaggerGetRedirectWritesWorkspaceLock(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Redirect(w, r, "https://github.com/dagger/dagger?dagger-get=1", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()

	oldClient := daggerGetClient
	daggerGetClient = srv.Client()
	// Use a port-free vanity URL; schemeless host:port refs are SSH-like.
	daggerGetClient.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	daggerGetClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	defer func() { daggerGetClient = oldClient }()

	lock := workspace.NewLock()
	cache, err := dagql.NewCache(t.Context(), "", nil, nil)
	require.NoError(t, err)
	ctx := ContextWithQuery(t.Context(), &Query{Server: &mockServer{workspaceLock: lock, lockWritable: true}})
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{SessionID: "session-a"})
	ctx = dagql.ContextWithCache(ctx, cache)
	ref := "https://127.0.0.1/go"

	resolved, err := ResolveDaggerGetRedirect(ctx, strings.TrimPrefix(ref, "https://")+"@main")
	require.NoError(t, err)
	require.Equal(t, "https://github.com/dagger/dagger@main", resolved)
	require.EqualValues(t, 1, requests.Load())
	locked, ok := lock.GetLookup(
		workspace.CoreLockNamespace,
		workspace.LockOperationVanityURL,
		[]any{ref},
	)
	require.True(t, ok)
	require.Equal(t, "https://github.com/dagger/dagger", locked)
	_, ok = lock.GetLookup(
		workspace.CoreLockNamespace,
		workspace.LockOperationVanityURL,
		[]any{strings.TrimPrefix(ref, "https://")},
	)
	require.False(t, ok, "must not write a schemeless lockfile key")

	// A different spelling and version must reuse the lock, not the session cache.
	resolved, err = ResolveDaggerGetRedirect(ctx, ref+"@other")
	require.NoError(t, err)
	require.Equal(t, "https://github.com/dagger/dagger@other", resolved)
	require.EqualValues(t, 1, requests.Load(), "HTTPS lookup should reuse the schemeless lookup's lock entry")
}

func TestSourceURLWithVersionOverridesDestinationVersion(t *testing.T) {
	for _, destination := range []string{
		"https://github.com/dagger/dagger@v1.2.3?other=1",
		"https://github.com/dagger/dagger?other=1#v1.2.3",
	} {
		require.Equal(t, destination, sourceURLWithVersion(destination, ""))
		require.Equal(t, "https://github.com/dagger/dagger@main?other=1", sourceURLWithVersion(destination, "main"))
	}
}

func TestResolveDaggerGetRedirectPreservesDestinationVersion(t *testing.T) {
	for _, destinationSuffix := range []string{"", "@v1.2.3", "#v1.2.3"} {
		for _, inputSuffix := range []string{"", "@main"} {
			t.Run(destinationSuffix+"/input="+inputSuffix, func(t *testing.T) {
				const repo = "https://github.com/dagger/dagger"
				destination := repo + destinationSuffix
				var requests atomic.Int32
				srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					require.Equal(t, "/go", r.URL.Path)
					location := repo + "?dagger-get=1"
					if strings.HasPrefix(destinationSuffix, "#") {
						location += destinationSuffix
					} else {
						location = destination + "?dagger-get=1"
					}
					http.Redirect(w, r, location, http.StatusTemporaryRedirect)
				}))
				defer srv.Close()
				oldClient := daggerGetClient
				daggerGetClient = srv.Client()
				daggerGetClient.CheckRedirect = func(*http.Request, []*http.Request) error {
					return http.ErrUseLastResponse
				}
				defer func() { daggerGetClient = oldClient }()

				lock := workspace.NewLock()
				ctx := ContextWithVanityURLLookupLock(t.Context(), lock)
				cache, err := dagql.NewCache(t.Context(), "", nil, nil)
				require.NoError(t, err)
				probeCtx := dagql.ContextWithCache(ctx, cache)
				probeCtx = engine.ContextWithClientMetadata(probeCtx, &engine.ClientMetadata{SessionID: "first"})
				ref := srv.URL + "/go"
				resolved, err := ResolveDaggerGetRedirect(probeCtx, ref+inputSuffix)
				require.NoError(t, err)
				want := destination
				if inputSuffix != "" {
					want = repo + inputSuffix
				}
				require.Equal(t, want, resolved)
				locked, ok := lock.GetLookup(workspace.CoreLockNamespace, workspace.LockOperationVanityURL, []any{ref})
				require.True(t, ok)
				require.Equal(t, destination, locked)

				// Replay without session infrastructure: only the lock can resolve it.
				resolved, err = ResolveDaggerGetRedirect(ctx, ref)
				require.NoError(t, err)
				require.Equal(t, destination, resolved)
				resolved, err = ResolveDaggerGetRedirect(ctx, ref+"@other")
				require.NoError(t, err)
				require.Equal(t, repo+"@other", resolved)
				require.EqualValues(t, 1, requests.Load())

				require.NoError(t, UpdateWorkspaceLock(ctx, nil, lock))
				locked, ok = lock.GetLookup(workspace.CoreLockNamespace, workspace.LockOperationVanityURL, []any{ref})
				require.True(t, ok)
				require.Equal(t, destination, locked, "refresh must use the same destination format as creation")
				require.EqualValues(t, 2, requests.Load())
			})
		}
	}
}

func TestDaggerGetProbeConfigured(t *testing.T) {
	// Configured vanity URLs resolve without any request: point the probe
	// client at a server that fails the test if it is reached.
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected probe request: %s", r.URL)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	oldClient := daggerGetClient
	daggerGetClient = srv.Client()
	defer func() { daggerGetClient = oldClient }()

	require.NoError(t, SetModuleRedirects(map[string]string{
		"dagger.io/sdk/helpers":   "github.com/dagger/sdk-helpers",
		"dagger.io/sdk/python":    "github.com/dagger/python-sdk",
		"Dagger.io/linux/alpine/": "github.com/dagger/alpine",
	}))
	defer SetModuleRedirects(nil)

	for _, tc := range []struct {
		ref  string
		want string
	}{
		{"https://dagger.io/sdk/helpers", "https://github.com/dagger/sdk-helpers"},
		{"dagger.io/sdk/helpers@v1", "https://github.com/dagger/sdk-helpers@v1"},
		{"dagger.io/sdk/python/runtime", "https://github.com/dagger/python-sdk/runtime"},
		{"https://dagger.io/linux/alpine/", "https://github.com/dagger/alpine"},
	} {
		t.Run(tc.ref, func(t *testing.T) {
			require.Equal(t, tc.want, daggerGetProbe(context.Background(), tc.ref))
		})
	}

	for _, ref := range []string{
		"https://dagger.io/sdk/helpersx",
		"https://dagger.io:8443/sdk/helpers",
		"https://user@dagger.io/sdk/helpers",
	} {
		_, ok := configuredModuleRedirect(mustParseURL(t, ref))
		require.False(t, ok, ref)
	}
}

func TestSetModuleRedirectsInvalid(t *testing.T) {
	for _, tc := range []map[string]string{
		{"https://dagger.io/sdk/go": "github.com/dagger/go-sdk"},
		{"dagger.io/sdk/go": "https://github.com/dagger/go-sdk"},
		{"dagger.io/sdk/go@v1": "github.com/dagger/go-sdk"},
		{"dagger.io/sdk/go": ""},
	} {
		require.Error(t, SetModuleRedirects(tc), tc)
	}
}

func TestResolveDaggerGetRedirectConfiguredChain(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected probe request: %s", r.URL)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	oldClient := daggerGetClient
	daggerGetClient = srv.Client()
	defer func() { daggerGetClient = oldClient }()

	require.NoError(t, SetModuleRedirects(map[string]string{
		"dagger.io/sdk/python":         "github.com/dagger/python-sdk",
		"github.com/dagger/python-sdk": "git.example.com/mirrors/python-sdk",
	}))
	defer SetModuleRedirects(nil)

	// The lock's entry is what dagger.io redirects to outside this engine's
	// network; the configured redirects still apply to it.
	lock := workspace.NewLock()
	require.NoError(t, lock.SetLookup(
		workspace.CoreLockNamespace,
		workspace.LockOperationVanityURL,
		[]any{"https://dagger.io/sdk/helpers"},
		"https://github.com/dagger/python-sdk/helpers",
	))
	ctx := ContextWithQuery(t.Context(), &Query{Server: &mockServer{workspaceLock: lock, lockWritable: true}})

	for _, tc := range []struct {
		ref  string
		want string
	}{
		{"dagger.io/sdk/python@v1.1.1", "https://git.example.com/mirrors/python-sdk@v1.1.1"},
		{"dagger.io/sdk/python/runtime", "https://git.example.com/mirrors/python-sdk/runtime"},
		{"github.com/dagger/python-sdk@v1.1.1", "https://git.example.com/mirrors/python-sdk@v1.1.1"},
		{"https://github.com/dagger/python-sdk", "https://git.example.com/mirrors/python-sdk"},
		{"dagger.io/sdk/helpers@v1", "https://git.example.com/mirrors/python-sdk/helpers@v1"},
	} {
		t.Run(tc.ref, func(t *testing.T) {
			resolved, err := ResolveDaggerGetRedirect(ctx, tc.ref)
			require.NoError(t, err)
			require.Equal(t, tc.want, resolved)
		})
	}

	entries := lock.Entries()
	require.Len(t, entries, 1, "configured redirects must not be written to the lock")
}

func TestSetModuleRedirectsLoop(t *testing.T) {
	for _, tc := range []map[string]string{
		{"github.com/dagger/go-sdk": "github.com/dagger/go-sdk"},
		{"github.com/dagger/go-sdk": "github.com/dagger/go-sdk/sub"},
		{"dagger.io/sdk/go": "github.com/dagger/go-sdk", "github.com/dagger/go-sdk": "dagger.io/sdk/go"},
	} {
		require.ErrorContains(t, SetModuleRedirects(tc), "loop", tc)
	}
	require.Empty(t, configuredModuleRedirects, "a rejected config must not apply")
}

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	require.NoError(t, err)
	return u
}
