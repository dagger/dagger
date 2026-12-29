package core

// These tests cover fetching files and directories over HTTP/HTTPS through the
// Dagger API.
//
// See also:
// - services_test.go: service networking behavior.

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dagger/dagger/internal/testutil"
	"github.com/dagger/testctx"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
)

type HTTPSuite struct{}

func TestHTTP(t *testing.T) {
	testctx.New(t, Middleware()...).RunTests(HTTPSuite{})
}

func (HTTPSuite) TestHTTP(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	// do two in a row to ensure each gets downloaded correctly
	url := "https://raw.githubusercontent.com/dagger/dagger/main/LICENSE"
	contents, err := core.NewQuery(c).HTTP(url).Contents(ctx)
	require.NoError(t, err)
	require.Contains(t, contents, "copyright")

	url = "https://raw.githubusercontent.com/dagger/dagger/main/README.md"
	contents, err = core.NewQuery(c).HTTP(url).Contents(ctx)
	require.NoError(t, err)
	require.Contains(t, contents, "Dagger")
}

func (HTTPSuite) TestHTTPName(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	url := "https://raw.githubusercontent.com/dagger/dagger/main/README.md"

	filename, err := core.NewQuery(c).HTTP(url).Name(ctx)
	require.NoError(t, err)
	require.Equal(t, "README.md", filename)

	filename, err = core.NewQuery(c).HTTP(url, core.HTTPOpts{Name: "FooBar.md"}).Name(ctx)
	require.NoError(t, err)
	require.Equal(t, "FooBar.md", filename)

	filename, err = core.NewQuery(c).HTTP(url, core.HTTPOpts{Name: "FooBar.md.x"}).Name(ctx)
	require.NoError(t, err)
	require.Equal(t, "FooBar.md.x", filename)
}

func (HTTPSuite) TestHTTPPermissions(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	url := "https://raw.githubusercontent.com/dagger/dagger/main/README.md"

	f := core.NewQuery(c).HTTP(url, core.HTTPOpts{Permissions: 0765})
	stat, err := core.NewQuery(c).Container().From(alpineImage).
		WithFile("/target", f).
		WithExec([]string{"stat", "-c", "%a", "/target"}).
		Stdout(ctx)
	require.NoError(t, err)
	stat = strings.TrimSpace(stat)
	require.Equal(t, "765", stat)

	f2 := core.NewQuery(c).HTTP(url, core.HTTPOpts{Permissions: 0764})
	stat, err = core.NewQuery(c).Container().From(alpineImage).
		WithFile("/target", f2).
		WithExec([]string{"stat", "-c", "%a", "/target"}).
		Stdout(ctx)
	require.NoError(t, err)
	stat = strings.TrimSpace(stat)
	require.Equal(t, "764", stat)
}

func (HTTPSuite) TestHTTPChecksum(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	content := "Hello, checksum world!"
	svc, url := httpService(ctx, t, c, content)
	expected := digest.FromString(content).String()

	contents, err := core.NewQuery(c).HTTP(url, core.HTTPOpts{
		ExperimentalServiceHost: svc,
		Checksum:                expected,
	}).Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, content, contents)
}

func (HTTPSuite) TestHTTPChecksumMismatch(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	content := "Hello, checksum world!"
	svc, url := httpService(ctx, t, c, content)
	wrong := digest.FromString("something-else").String()

	_, err := core.NewQuery(c).HTTP(url, core.HTTPOpts{
		ExperimentalServiceHost: svc,
		Checksum:                wrong,
	}).Contents(ctx)
	require.ErrorContains(t, err, "http checksum mismatch")
	require.ErrorContains(t, err, "expected "+wrong)
}

func (HTTPSuite) TestHTTPChecksumInvalid(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	_, err := core.NewQuery(c).HTTP("https://example.com", core.HTTPOpts{
		Checksum: "not-a-digest",
	}).Contents(ctx)
	require.ErrorContains(t, err, `invalid checksum "not-a-digest"`)
}

func (HTTPSuite) TestHTTPService(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	svc, url := httpService(ctx, t, c, "Hello, world!")

	contents, err := core.NewQuery(c).HTTP(url, core.HTTPOpts{
		ExperimentalServiceHost: svc,
	}).Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, contents, "Hello, world!")
}

func (HTTPSuite) TestHTTPAuth(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	svc, svcURL := httpServiceAuth(ctx, t, c, "Hello, secret world!", "", core.NewQuery(c).SetSecret("SECRET", "personalsecret"))
	_, err := core.NewQuery(c).HTTP(svcURL, core.HTTPOpts{
		ExperimentalServiceHost: svc,
	}).Contents(ctx)
	require.ErrorContains(t, err, "401 Unauthorized")

	contents, err := core.NewQuery(c).HTTP(svcURL, core.HTTPOpts{
		ExperimentalServiceHost: svc,
		AuthHeader:              core.NewQuery(c).SetSecret("AUTH_TOKEN", basicAuthHeader(url.UserPassword("x-access-token", "personalsecret"))),
	}).Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, contents, "Hello, secret world!")
}

func basicAuthHeader(info *url.Userinfo) string {
	username := info.Username()
	password, _ := info.Password()
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))
}

func (HTTPSuite) TestHTTPTimestamp(ctx context.Context, t *testctx.T) {
	// checks that the file timestamp is set to the last-modified header

	c := connect(ctx, t)

	dir := core.NewQuery(c).Container().
		From(alpineImage).
		WithWorkdir("/src").
		WithNewFile("index.html", "Hello, world!").
		WithExec([]string{"touch", "-m", "--date=@0", "index.html"}).
		Directory(".")
	svc, url := httpServiceDir(ctx, t, c, dir)

	file := core.NewQuery(c).HTTP(url, core.HTTPOpts{ExperimentalServiceHost: svc})
	require.Equal(t, 0, getFileTimestamp(ctx, t, c, file)) // httpService sets mtime to the unix epoch
}

func (HTTPSuite) TestHTTPCachePerSessions(ctx context.Context, t *testctx.T) {
	port := counterService(ctx, t, false)

	c := connect(ctx, t)
	svc := core.NewQuery(c).Host().Service([]core.PortForward{{
		Backend:  port,
		Frontend: port,
	}})
	hostname, err := svc.Hostname(ctx)
	require.NoError(t, err)
	url := fmt.Sprintf("http://%s:%d?add=true", hostname, port)

	f := core.NewQuery(c).HTTP(url, core.HTTPOpts{ExperimentalServiceHost: svc})
	contents, err := f.Contents(ctx)
	baseTimestamp := getFileTimestamp(ctx, t, c, f)
	require.NoError(t, err)
	require.Equal(t, contents, "count: 1")

	// avoid making requests more than once per session
	f = core.NewQuery(c).HTTP(url, core.HTTPOpts{ExperimentalServiceHost: svc})
	contents, err = f.Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, contents, "count: 1")
	require.Equal(t, baseTimestamp, getFileTimestamp(ctx, t, c, f))

	time.Sleep(5 * time.Second) // wait so that the timestamp can get bigger

	// but if we create a new session, then we should be making another request
	c2 := connect(ctx, t)
	svc2 := core.NewQuery(c2).Host().Service([]core.PortForward{{
		Backend:  port,
		Frontend: port,
	}})
	hostname2, err := svc2.Hostname(ctx)
	require.NoError(t, err)
	url2 := fmt.Sprintf("http://%s:%d?add=true", hostname2, port)

	f2 := core.NewQuery(c2).HTTP(url2, core.HTTPOpts{ExperimentalServiceHost: svc2})
	contents, err = f2.Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, contents, "count: 2")

	require.NotEqual(t, baseTimestamp, getFileTimestamp(ctx, t, c2, f2))
}

func (HTTPSuite) TestHTTPUsedInCache(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	port := counterService(ctx, t, false)
	svc := core.NewQuery(c).Host().Service([]core.PortForward{{
		Backend:  port,
		Frontend: port,
	}})
	hostname, err := svc.Hostname(ctx)
	require.NoError(t, err)
	url := fmt.Sprintf("http://%s:%d", hostname, port)

	// request two different urls, but with the same content + timestamp

	out, err := core.NewQuery(c).Container().
		From(alpineImage).
		WithMountedFile("/index.html", core.NewQuery(c).HTTP(url+"/test?query=1", core.HTTPOpts{ExperimentalServiceHost: svc})).
		WithExec([]string{"sh", "-c", "cat /index.html && head -c 128 /dev/random | sha256sum"}).
		Stdout(ctx)
	require.Contains(t, out, "count: 0")
	require.NoError(t, err)

	out2, err := core.NewQuery(c).Container().
		From(alpineImage).
		WithMountedFile("/index.html", core.NewQuery(c).HTTP(url+"/test?query=2", core.HTTPOpts{ExperimentalServiceHost: svc})).
		WithExec([]string{"sh", "-c", "cat /index.html && head -c 128 /dev/random | sha256sum"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Contains(t, out2, "count: 0")
	require.Equal(t, out, out2)

	out3, err := core.NewQuery(c).Container().
		From(alpineImage).
		WithMountedFile("/index.html", core.NewQuery(c).HTTP(url+"/test?add=3", core.HTTPOpts{ExperimentalServiceHost: svc})).
		WithExec([]string{"sh", "-c", "cat /index.html && head -c 128 /dev/random | sha256sum"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Contains(t, out3, "count: 1")
	require.NotEqual(t, out, out3)
}

func (HTTPSuite) TestHTTPETag(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	const hostname = "testhttpetag"
	port := counterService(ctx, t, true)
	svc := core.NewQuery(c).Host().Service([]core.PortForward{{
		Backend:  port,
		Frontend: port,
	}}).WithHostname(hostname)

	devEngine := devEngineContainer(c, func(ctr *core.Container) *core.Container {
		return ctr.WithServiceBinding(hostname, svc)
	})
	engineSvc, endpoint, err := startTunnelURL(ctx, core.NewQuery(c), devEngineContainerAsService(devEngine), 0, "tcp")
	require.NoError(t, err)
	t.Cleanup(func() { _ = engineSvc.Stop(ctx) })

	c1, err := dagger.Connect(
		ctx,
		dagger.WithRunnerHost(endpoint),
		dagger.WithLogOutput(testutil.ClientLogOutput(t)),
	)
	require.NoError(t, err)
	t.Cleanup(func() { c1.Close() })

	c2, err := dagger.Connect(
		ctx,
		dagger.WithRunnerHost(endpoint),
		dagger.WithLogOutput(testutil.ClientLogOutput(t)),
	)
	require.NoError(t, err)
	t.Cleanup(func() { c2.Close() })

	url := fmt.Sprintf("http://%s:%d", hostname, port)

	f := core.NewQuery(c1).HTTP(url + "?query=1")
	contents, err := f.Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "count: 0", contents)

	// query in second session, the http client should present If-None-Match using the etag
	f2 := core.NewQuery(c2).HTTP(url + "?query=1")
	contents, err = f2.Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "count: 0", contents)

	// check that we did actually hit the cache!
	cacheF := core.NewQuery(c1).HTTP(url + "?cache=1")
	contents, err = cacheF.Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "cache: 1", contents)

	// part2! we bump now
	bumpF := core.NewQuery(c1).HTTP(url + "?add=2")
	contents, err = bumpF.Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "count: 1", contents)

	// query in second session, the http client should present, but there shouldn't be an ETag match
	f2 = core.NewQuery(c2).HTTP(url + "?query=2")
	contents, err = f2.Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "count: 1", contents)

	// check that the cache wasn't hit
	cacheF = core.NewQuery(c1).HTTP(url + "?cache=2")
	contents, err = cacheF.Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "cache: 1", contents)
}

// A call that names a checksum is answered from the bytes the engine already
// holds: later sessions, and the engine after a restart, never ask the origin.
func (HTTPSuite) TestHTTPChecksumReuse(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	const body = "pinned body\n"
	var requests atomic.Int64
	var pruned atomic.Bool
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if pruned.Load() {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, body)
	}))
	t.Cleanup(origin.Close)

	const hostname = "testhttpchecksumreuse"
	port := origin.Listener.Addr().(*net.TCPAddr).Port
	source := core.NewQuery(c).Host().Service([]core.PortForward{{Backend: port, Frontend: port}}).WithHostname(hostname)
	url := fmt.Sprintf("http://%s:%d/pinned", hostname, port)
	opts := core.HTTPOpts{Checksum: digest.FromString(body).String()}

	stateKey := "http-checksum-reuse-" + rand.Text()
	startEngine := func() (*core.Service, *core.HostTunnel, string) {
		ctr := devEngineContainerWithStateKey(c, stateKey, func(ctr *core.Container) *core.Container {
			return ctr.WithServiceBinding(hostname, source)
		})
		engineSvc := devEngineContainerAsService(ctr)
		tunnel, endpoint, err := startTunnelURL(ctx, core.NewQuery(c), engineSvc, 0, "tcp")
		require.NoError(t, err)
		return engineSvc, tunnel, endpoint
	}
	stopEngine := func(engineSvc *core.Service, tunnel *core.HostTunnel) {
		_, err := engineSvc.Stop(ctx)
		require.NoError(t, err)
		require.NoError(t, tunnel.Stop(ctx))
	}
	fetchInNewSession := func(endpoint string) {
		t.Helper()
		session, err := dagger.Connect(ctx,
			dagger.WithRunnerHost(endpoint),
			dagger.WithLogOutput(testutil.ClientLogOutput(t)),
		)
		require.NoError(t, err)
		defer session.Close()
		contents, err := core.NewQuery(session).HTTP(url, opts).Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, body, contents)
	}

	engineSvc, tunnel, endpoint := startEngine()
	fetchInNewSession(endpoint)
	require.EqualValues(t, 1, requests.Load())

	pruned.Store(true)
	fetchInNewSession(endpoint)
	require.EqualValues(t, 1, requests.Load(), "a later session asked the origin")

	stopEngine(engineSvc, tunnel)
	engineSvc, tunnel, endpoint = startEngine()
	t.Cleanup(func() { stopEngine(engineSvc, tunnel) })
	fetchInNewSession(endpoint)
	require.EqualValues(t, 1, requests.Load(), "the restarted engine asked the origin")
}

func (HTTPSuite) TestHTTPServiceStableDigest(ctx context.Context, t *testctx.T) {
	content := rand.Text()
	hostname := func(c *dagger.Client) string {
		svc, url := httpService(ctx, t, c, content)

		hn, err := core.NewQuery(c).Container().
			From(alpineImage).
			WithMountedFile("/index.html", core.NewQuery(c).HTTP(url, core.HTTPOpts{
				ExperimentalServiceHost: svc,
			})).
			WithDefaultArgs([]string{"sleep"}).
			AsService().
			Hostname(ctx)
		require.NoError(t, err)
		return hn
	}

	c1 := connect(ctx, t)
	c2 := connect(ctx, t)
	require.Equal(t, hostname(c1), hostname(c2))
}

func getFileTimestamp(ctx context.Context, t *testctx.T, c *dagger.Client, f *core.File) int {
	t.Helper()

	out, err := core.NewQuery(c).Container().From(alpineImage).
		WithMountedFile("/index.html", f).
		WithExec([]string{"stat", "/index.html", "-c", "%Y"}).
		Stdout(ctx)
	require.NoError(t, err)
	out = strings.TrimSpace(out)

	i, err := strconv.Atoi(out)
	require.NoError(t, err)
	return i
}

func counterService(ctx context.Context, t *testctx.T, serveEtags bool) (port int) {
	t.Helper()

	l, err := net.Listen("tcp", "localhost:0")
	require.NoError(t, err)
	t.Cleanup(func() {
		l.Close()
	})
	port = l.Addr().(*net.TCPAddr).Port

	counters := make(map[string]int)
	cacheHits := make(map[string]int)
	lastModified := make(map[string]time.Time)
	httpSrv := http.Server{
		BaseContext: func(net.Listener) context.Context { return ctx },
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			path := r.URL.Path
			if path == "/" {
				path = "/index.html"
			}

			w.Header().Set("Content-Type", "text/html")

			switch {
			case r.URL.Query().Get("add") != "":
				counters[path]++
				lastModified[path] = time.Now()
			case r.URL.Query().Get("query") != "":
				if vals := r.Header.Values("If-None-Match"); serveEtags && len(vals) > 0 {
					for _, val := range vals {
						n, err := strconv.Atoi(val)
						if err != nil {
							continue
						}
						if counters[path] != n {
							continue
						}

						cacheHits[path]++
						w.WriteHeader(http.StatusNotModified)
						return
					}
				}
			case r.URL.Query().Get("cache") != "":
				w.WriteHeader(http.StatusOK)
				fmt.Fprintf(w, "cache: %d", cacheHits[path])
				return

			default:
				w.WriteHeader(http.StatusInternalServerError)
				return
			}

			w.Header().Set("Last-Modified", lastModified[path].Format(http.TimeFormat))
			if serveEtags {
				w.Header().Set("ETag", fmt.Sprintf("%d", counters[path]))
			}
			w.WriteHeader(http.StatusOK)
			fmt.Fprintf(w, "count: %d", counters[path])
		}),
	}
	go httpSrv.Serve(l)

	return port
}
