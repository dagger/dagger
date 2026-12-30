package schema

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/remotecache/protocoltest"
	"github.com/dagger/dagger/engine/snapshots/config"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	enginetelemetry "github.com/dagger/dagger/engine/telemetry"
	"github.com/dagger/dagger/engine/telemetryattrs"
	"github.com/dagger/dagger/internal/buildkit/util/compression"
)

const httpChecksumBody = "pinned body"

// httpChecksumOrigin serves httpChecksumBody with an ETag, and counts what it
// is asked.
type httpChecksumOrigin struct {
	url      string
	requests atomic.Int64
	// notModified counts the conditional requests answered with a 304.
	notModified atomic.Int64
	// down fails every request.
	down atomic.Bool
	// authorization, when set, is the Authorization header a request needs.
	authorization atomic.Value
	// query, when set, is the query a request needs, as one signed for a URL does.
	query atomic.Value
}

func newHTTPChecksumOrigin(t *testing.T) *httpChecksumOrigin {
	t.Helper()
	origin := &httpChecksumOrigin{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin.requests.Add(1)
		if origin.down.Load() {
			http.NotFound(w, r)
			return
		}
		if want, _ := origin.authorization.Load().(string); want != "" && r.Header.Get("Authorization") != want {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if want, _ := origin.query.Load().(string); want != "" && r.URL.RawQuery != want {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("ETag", "v1")
		if r.Header.Get("If-None-Match") == "v1" {
			origin.notModified.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		fmt.Fprint(w, httpChecksumBody)
	}))
	t.Cleanup(srv.Close)
	origin.url = srv.URL + "/pinned"
	return origin
}

func httpChecksumArg(value string) dagql.NamedInput {
	return dagql.NamedInput{Name: "checksum", Value: dagql.Optional[dagql.String]{Valid: true, Value: dagql.String(value)}}
}

func httpNameArg(name string) dagql.NamedInput {
	return dagql.NamedInput{Name: "name", Value: dagql.Optional[dagql.String]{Valid: true, Value: dagql.String(name)}}
}

// httpSelect selects http(url, args...) in ctx's session.
func httpSelect(e *transferTestEngine, ctx context.Context, url string, args ...dagql.NamedInput) (dagql.ObjectResult[*core.File], error) {
	var file dagql.ObjectResult[*core.File]
	err := e.dag.Select(ctx, e.dag.Root(), &file, dagql.Selector{
		Field: "http",
		Args:  append([]dagql.NamedInput{{Name: "url", Value: dagql.String(url)}}, args...),
	})
	return file, err
}

// httpRead reads the file, and returns its name and mode.
func httpRead(t *testing.T, ctx context.Context, file dagql.ObjectResult[*core.File]) (string, os.FileMode) {
	t.Helper()
	require.Equal(t, httpChecksumBody, string(demandedFileContents(t, ctx, file)))
	snapshot, ok := file.Self().Snapshot.Peek()
	require.True(t, ok)
	name, ok := file.Self().File.Peek()
	require.True(t, ok)
	info, err := os.Stat(filepath.Join(testutil.Root(t, snapshot), name))
	require.NoError(t, err)
	return filepath.Base(name), info.Mode().Perm()
}

// httpSession is a new session of the engine, in which a call can be evaluated.
func httpSession(t *testing.T, e *transferTestEngine, name string) context.Context {
	t.Helper()
	return dagql.ContextWithServer(e.session(t, name), e.dag)
}

// A call with the checksum of the body the engine already holds is served from
// it, however that body was fetched: nothing is asked of the origin, and no
// input is recorded as received.
func TestHTTPChecksumStoredBody(t *testing.T) {
	t.Parallel()
	e := newTransferTestEngine(t, transferTestSalt(t))
	origin := newHTTPChecksumOrigin(t)
	recorder := tracetest.NewSpanRecorder()
	workload := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	session := func(name string) context.Context {
		return enginetelemetry.WithWorkloadTracer(httpSession(t, e, name), workload)
	}
	inputs := func() (count int) {
		for _, span := range recorder.Ended() {
			if span.Name() == telemetryattrs.WorkloadInputSpan {
				count++
			}
		}
		return count
	}

	// The first call names no checksum.
	first := session("first")
	file, err := httpSelect(e, first, origin.url)
	require.NoError(t, err)
	httpRead(t, first, file)
	require.EqualValues(t, 1, origin.requests.Load())
	require.Equal(t, 1, inputs())
	require.NoError(t, e.cache.ReleaseSession(first, "first-session"))

	origin.down.Store(true)
	checksum := httpChecksumArg(digest.FromString(httpChecksumBody).String())
	for _, call := range []struct {
		session, name string
		mode          os.FileMode
		args          []dagql.NamedInput
	}{
		{session: "default", name: "pinned", mode: 0o600},
		{session: "named", name: "other", mode: 0o600, args: []dagql.NamedInput{httpNameArg("other")}},
		{session: "moded", name: "pinned", mode: 0o640, args: []dagql.NamedInput{{Name: "permissions", Value: dagql.Optional[dagql.Int]{Valid: true, Value: 0o640}}}},
	} {
		ctx := session(call.session)
		file, err := httpSelect(e, ctx, origin.url, append(call.args, checksum)...)
		require.NoError(t, err, call.session)
		name, mode := httpRead(t, ctx, file)
		require.Equal(t, call.name, name, call.session)
		require.Equal(t, call.mode, mode, call.session)
	}
	require.EqualValues(t, 1, origin.requests.Load(), "the stored body needs no request")
	require.Equal(t, 1, inputs(), "a stored body is not a received input")

	// Another checksum is not answered by the body stored for the URL.
	origin.down.Store(false)
	other := digest.FromString("another body")
	_, err = httpSelect(e, session("mismatch"), origin.url, httpChecksumArg(other.String()))
	require.ErrorContains(t, err, fmt.Sprintf("http checksum mismatch: expected %s, got %s", other, digest.FromString(httpChecksumBody)))
	require.EqualValues(t, 2, origin.requests.Load())
}

// Without a checksum the URL may serve other bytes by now, so each session asks
// the origin again. An empty checksum is no checksum.
func TestHTTPWithoutChecksumRevalidates(t *testing.T) {
	t.Parallel()
	for name, args := range map[string][]dagql.NamedInput{
		"absent": nil,
		"empty":  {httpChecksumArg("")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newTransferTestEngine(t, transferTestSalt(t))
			origin := newHTTPChecksumOrigin(t)
			for i, session := range []string{"first", "second", "third"} {
				ctx := httpSession(t, e, session)
				file, err := httpSelect(e, ctx, origin.url, args...)
				require.NoError(t, err)
				httpRead(t, ctx, file)
				require.EqualValues(t, i+1, origin.requests.Load(), "session %s asks", session)
			}
		})
	}
}

// A call with an authHeader is the origin's to authorize every time, and what it
// returns is not what a call without the header gets.
func TestHTTPChecksumWithAuthHeader(t *testing.T) {
	t.Parallel()
	e := newTransferTestEngine(t, transferTestSalt(t))
	origin := newHTTPChecksumOrigin(t)
	// The value every session's env://TRANSFER_SECRET holds.
	origin.authorization.Store("transfer-plaintext")
	checksum := httpChecksumArg(digest.FromString(httpChecksumBody).String())
	authorized := func(ctx context.Context) (dagql.ObjectResult[*core.File], error) {
		var secret dagql.ObjectResult[*core.Secret]
		require.NoError(t, e.dag.Select(ctx, e.dag.Root(), &secret, dagql.Selector{
			Field: "secret",
			Args:  []dagql.NamedInput{{Name: "uri", Value: dagql.NewString("env://TRANSFER_SECRET")}},
		}))
		id, err := secret.ID()
		require.NoError(t, err)
		return httpSelect(e, ctx, origin.url, checksum,
			dagql.NamedInput{Name: "authHeader", Value: dagql.Optional[core.SecretID]{Valid: true, Value: dagql.NewID[*core.Secret](id)}})
	}

	ctx := httpSession(t, e, "authorized")
	file, err := authorized(ctx)
	require.NoError(t, err)
	httpRead(t, ctx, file)
	require.EqualValues(t, 1, origin.requests.Load())

	_, err = httpSelect(e, httpSession(t, e, "anonymous"), origin.url, checksum)
	require.ErrorContains(t, err, "401 Unauthorized")
	require.EqualValues(t, 2, origin.requests.Load())

	// The same call after the credential stopped working.
	origin.authorization.Store("rotated")
	_, err = authorized(httpSession(t, e, "revoked"))
	require.ErrorContains(t, err, "401 Unauthorized")
	require.EqualValues(t, 3, origin.requests.Load())

	// Nor does a public call's stored body answer a call with a bad header.
	origin.authorization.Store("")
	public := httpSession(t, e, "public")
	file, err = httpSelect(e, public, origin.url, checksum)
	require.NoError(t, err)
	httpRead(t, public, file)
	origin.authorization.Store("rotated")
	_, err = authorized(httpSession(t, e, "after-public"))
	require.ErrorContains(t, err, "401 Unauthorized")
}

// Credentials in the URL are sent as basic auth, and its query can be a token or a
// signature, so like an authHeader they are the origin's to accept every time. The
// stored body is still revalidated.
func TestHTTPChecksumWithURLCredentials(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		authorize func(*url.URL)
		accept    func(origin *httpChecksumOrigin, revoked bool)
	}{
		"userinfo": {
			authorize: func(u *url.URL) { u.User = url.UserPassword("user", "password") },
			accept: func(origin *httpChecksumOrigin, revoked bool) {
				if revoked {
					origin.authorization.Store("Basic revoked")
					return
				}
				origin.authorization.Store("Basic " + base64.StdEncoding.EncodeToString([]byte("user:password")))
			},
		},
		"query": {
			authorize: func(u *url.URL) { u.RawQuery = "signature=valid" },
			accept: func(origin *httpChecksumOrigin, revoked bool) {
				if revoked {
					origin.query.Store("signature=another")
					return
				}
				origin.query.Store("signature=valid")
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newTransferTestEngine(t, transferTestSalt(t))
			origin := newHTTPChecksumOrigin(t)
			tc.accept(origin, false)
			withCredentials, err := url.Parse(origin.url)
			require.NoError(t, err)
			tc.authorize(withCredentials)
			checksum := httpChecksumArg(digest.FromString(httpChecksumBody).String())

			for i, session := range []string{"first", "second"} {
				ctx := httpSession(t, e, session)
				file, err := httpSelect(e, ctx, withCredentials.String(), checksum)
				require.NoError(t, err, session)
				httpRead(t, ctx, file)
				require.EqualValues(t, i+1, origin.requests.Load(), "session %s asks", session)
			}
			require.EqualValues(t, 1, origin.notModified.Load(), "the second session revalidates the stored body")

			tc.accept(origin, true)
			_, err = httpSelect(e, httpSession(t, e, "revoked"), withCredentials.String(), checksum)
			require.ErrorContains(t, err, "401 Unauthorized")
			require.EqualValues(t, 3, origin.requests.Load())
		})
	}
}

// Another engine answers a checksummed call from what the first engine's calls
// returned. A record carries only its entry's own call, __httpFile, so the http
// and _resolve calls have to travel as the bundle's calls, as the Cloud sends
// them from engines' call spans. The Cloud keeps none that only its own session
// can match (ResultCall.onlyItsSessionMatches: session-bound, with no extra
// digest), so neither may be session-bound.
func TestHTTPChecksumHitsOnAnotherEngine(t *testing.T) {
	t.Parallel()
	salt := transferTestSalt(t)
	a, b := newTransferTestEngine(t, salt), newTransferTestEngine(t, salt)
	origin := newHTTPChecksumOrigin(t)
	checksum := httpChecksumArg(digest.FromString(httpChecksumBody).String())

	var mu sync.Mutex
	calls := map[string]*dagql.ResultCall{}
	cached := map[string]bool{}
	record := func(e *transferTestEngine) {
		e.dag.Around(func(ctx context.Context, req *dagql.CallRequest) (context.Context, func(dagql.AnyResult, bool, *error)) {
			return ctx, func(_ dagql.AnyResult, hit bool, _ *error) {
				mu.Lock()
				defer mu.Unlock()
				calls[req.Field] = req.ResultCall
				cached[req.Field] = hit
			}
		})
	}

	record(a)
	a1 := httpSession(t, a, "a1")
	_, err := httpSelect(a, a1, origin.url)
	require.NoError(t, err)
	require.True(t, calls["http"].SessionBound(), "a call with no checksum is made again by each session")
	require.True(t, calls["_resolve"].SessionBound())

	fileA, err := httpSelect(a, a1, origin.url, checksum)
	require.NoError(t, err)
	httpRead(t, a1, fileA)
	httpCall, resolveCall := calls["http"], calls["_resolve"]
	require.False(t, httpCall.SessionBound())
	require.False(t, resolveCall.SessionBound())
	var stateA dagql.ObjectResult[*core.HTTPState]
	require.NoError(t, a.dag.Select(a1, a.dag.Root(), &stateA, dagql.Selector{
		Field: "_httpState",
		Args:  []dagql.NamedInput{{Name: "url", Value: dagql.String(origin.url)}},
	}))
	// sent is a call that returned the entry of value, as the Cloud sends it: its
	// identity, with its one input, its receiver, named by its V in bundle.
	sent := func(bundle *dagql.ValueBundle, frame *dagql.ResultCall, value dagql.TransferOrdinal) dagql.TransferredCall {
		key, err := frame.CallKey(a1)
		require.NoError(t, err)
		self, inputs, err := frame.SelfDigestAndInputRefs(a1)
		require.NoError(t, err)
		call := dagql.TransferredCall{Value: value, Key: key, Self: self}
		if len(inputs) > 0 {
			require.Len(t, inputs, 1)
			receiver, err := frame.ReceiverValueDigest(a1)
			require.NoError(t, err)
			bundle.InputDigests = append(bundle.InputDigests, []string{receiver.String()})
			call.Inputs = []int{len(bundle.InputDigests)}
		}
		return call
	}

	origin.down.Store(true)
	requests := origin.requests.Load()
	selection := dagql.ValueSelection{
		Roots:   []dagql.AnyResult{fileA, stateA},
		Outputs: []dagql.SelectedValueOutput{{Result: fileA, Address: dagql.PersistedPartAddress{Part: "snapshot"}}},
	}
	require.NoError(t, a.cache.WithExportedValues(a1, selection, config.RefConfig{Compression: compression.New(compression.Uncompressed)}, func(_ context.Context, exported *dagql.ExportedValues) error {
		require.Len(t, exported.Chains.Entries, 1, "the body's chain is offered")
		provider := &testutil.Provider{InfoReaderProvider: exported.Chains.Entries[0].Provider}
		b.cache.SetPartContentSource(fileContentsTestSource{provider})
		bundle := exported.Bundle
		file := bundle.Roots[0].Ordinal
		// _resolve's receiver is the HTTP state.
		bundle.Calls = []dagql.TransferredCall{sent(&bundle, httpCall, file), sent(&bundle, resolveCall, file)}
		record(b)
		b1 := httpSession(t, b, "b1")
		_, err := b.cache.MergeValues(b1, dagql.CloudCacheID, protocoltest.Download(bundle))
		require.NoError(t, err)

		fileB, err := httpSelect(b, b1, origin.url, checksum)
		require.NoError(t, err)
		require.True(t, cached["http"], "the other engine matches the http call")
		httpRead(t, b1, fileB)
		require.Positive(t, provider.Reads.Load(), "the body came from the offered chain")

		// Naming the default name makes another http call with the same
		// _resolve under it.
		named, err := httpSelect(b, b1, origin.url, checksum, httpNameArg("pinned"))
		require.NoError(t, err)
		require.False(t, cached["http"])
		require.True(t, cached["_resolve"], "the other engine matches the _resolve call")
		require.True(t, cached["_httpState"], "the other engine has the first one's HTTP state")
		httpRead(t, b1, named)
		require.Equal(t, requests, origin.requests.Load(), "the other engine never asked the origin")

		// The imported state arrived with no body of its own. One that it then
		// fetches is stored like any other.
		origin.down.Store(false)
		_, err = httpSelect(b, httpSession(t, b, "b2"), origin.url)
		require.NoError(t, err)
		require.Equal(t, requests+1, origin.requests.Load())
		origin.down.Store(true)

		b3 := httpSession(t, b, "b3")
		stored, err := httpSelect(b, b3, origin.url, checksum, httpNameArg("other"))
		require.NoError(t, err)
		name, _ := httpRead(t, b3, stored)
		require.Equal(t, "other", name)
		require.Equal(t, requests+1, origin.requests.Load(), "the fetched body is read without the origin")
		return nil
	}))
}
