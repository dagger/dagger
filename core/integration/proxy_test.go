package core

// These tests cover HTTP proxy settings passed from the client environment into
// Dagger network operations.
//
// See also:
// - http_test.go: HTTP resource fetching.

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/dagger/dagger/internal/testutil"
	"github.com/dagger/testctx"
	"github.com/goproxy/goproxy"
	"github.com/stretchr/testify/require"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
)

type proxyTest struct {
	name         string
	run          func(*testctx.T, *dagger.Client, proxyTestFixtures)
	proxyLogTest func(*testctx.T, *dagger.Client, getProxyLogsFunc)
}

type getProxyLogsFunc func(context.Context) (string, error)

type proxyTestFixtures struct {
	caCert *core.File

	httpProxyURL  url.URL
	httpsProxyURL url.URL

	httpServerURL  url.URL
	httpsServerURL url.URL

	noproxyHTTPServerURL url.URL
}

func proxyTestClient(ctx context.Context, t *testctx.T) *dagger.Client {
	t.Helper()

	// The outer proxy-test client only orchestrates services and launches a
	// nested test run from a repo source snapshot. It is not exercising the
	// checkout as a workspace, so keep it bound to an empty temp workdir instead
	// of the repo root.
	return connect(ctx, t, dagger.WithWorkdir(t.TempDir()))
}

func customProxyTests(
	ctx context.Context,
	t *testctx.T,
	c *dagger.Client,
	useAuth bool,
	tests ...proxyTest,
) {
	t.Helper()

	const httpServerAlias = "whatup"
	const noproxyHTTPServerAlias = "whatupnoproxy"
	const squidAlias = "squid"

	executeTestEnvName := fmt.Sprintf("DAGGER_TEST_%s", strings.ToUpper(t.Name()))

	certGen := newGeneratedCerts(c, squidAlias)

	httpServerCert, httpServerKey := certGen.newServerCerts(httpServerAlias)
	httpServer := nginxWithCerts(c, nginxWithCertsOpts{
		serverCert: httpServerCert,
		serverKey:  httpServerKey,
		dnsName:    httpServerAlias,
		msg:        "whatup",
	})
	httpServerURL := url.URL{
		Scheme: "http",
		Host:   net.JoinHostPort(httpServerAlias, "80"),
	}
	httpsServerURL := url.URL{
		Scheme: "https",
		Host:   net.JoinHostPort(httpServerAlias, "443"),
	}

	noproxyHTTPServerCert, noproxyHTTPServerKey := certGen.newServerCerts(noproxyHTTPServerAlias)
	noproxyHTTPServer := nginxWithCerts(c, nginxWithCertsOpts{
		serverCert: noproxyHTTPServerCert,
		serverKey:  noproxyHTTPServerKey,
		dnsName:    noproxyHTTPServerAlias,
		msg:        "whatup",
	})
	noproxyHTTPServerURL := url.URL{
		Scheme: "http",
		Host:   net.JoinHostPort(noproxyHTTPServerAlias, "80"),
	}

	// NOTE(jedevc): if you end up here needing to add new functionality, it
	// might be just faster to convert some of this to go. squid is not very
	// fun to configure.
	squidConf := `
acl localnet src 0.0.0.1-0.255.255.255  # RFC 1122 "this" network (LAN)
acl localnet src 10.0.0.0/8             # RFC 1918 local private network (LAN)
acl localnet src 100.64.0.0/10          # RFC 6598 shared address space (CGN)
acl localnet src 169.254.0.0/16         # RFC 3927 link-local (directly plugged) machines
acl localnet src 172.16.0.0/12          # RFC 1918 local private network (LAN)
acl localnet src 192.168.0.0/16         # RFC 1918 local private network (LAN)
acl localnet src fc00::/7               # RFC 4193 local private network range
acl localnet src fe80::/10              # RFC 4291 link-local (directly plugged) machines

acl SSL_ports port 443
acl Safe_ports port 80          # http
acl Safe_ports port 443         # https

sslpassword_program /usr/local/bin/printpass
auth_param basic program /usr/lib/squid/basic_getpwnam_auth
auth_param basic children 1

coredump_dir /var/cache/squid
access_log stdio:/var/log/squidaccess/access.log

#
# Add any of your own refresh_pattern entries above these.
#
refresh_pattern ^ftp:           1440    20%     10080
refresh_pattern ^gopher:        1440    0%      1440
refresh_pattern -i (/cgi-bin/|\?) 0     0%      0
refresh_pattern .               0       20%     4320

http_port 3128
ssl_bump bump all
https_port 3129 generate-host-certificates=on tls-cert=/etc/squid/server.pem tls-key=/etc/squid/serverkey.pem

http_access deny !Safe_ports
http_access deny CONNECT !SSL_ports
http_access allow localhost manager
http_access deny manager
http_access allow localhost

url_rewrite_program /usr/local/bin/squid-urlrewrite
url_rewrite_children 20 startup=1 idle=1 concurrency=10000
`

	// NOTE: for some reason this doesn't redirect https URLs
	squidURLRewriteConf := `
loglevel debug

# redirect ^([^/]*).example:(\d+)$			$1:$2
redirect ^(https?://)(.*).example(/.*)$		$1$2$3
	`

	squidCert, squidKey := certGen.newServerCerts(squidAlias)
	squidLogsVolume := core.NewQuery(c).CacheVolume("squid-logs-" + rand.Text())
	squid := core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"apk", "add", "squid", "ca-certificates", "go"}).
		WithExec([]string{"go", "install", "github.com/rchunping/squid-urlrewrite@latest"}).
		WithExec([]string{"mv", "/root/go/bin/squid-urlrewrite", "/usr/local/bin/"}).
		WithMountedFile("/usr/local/bin/printpass", certGen.printPasswordScript).
		WithMountedFile("/etc/ssl/certs/myCA.pem", certGen.caRootCert).
		WithExec([]string{"update-ca-certificates"}).
		WithMountedFile("/etc/squid/server.pem", squidCert).
		WithMountedFile("/etc/squid/serverkey.pem", squidKey).
		WithExec([]string{"chmod", "u+s", "/usr/lib/squid/basic_getpwnam_auth"}).
		WithMountedCache("/var/log/squidaccess", squidLogsVolume).
		WithExposedPort(3128).
		WithExposedPort(3129)

	squidHTTPURL := url.URL{
		Scheme: "http",
		Host:   net.JoinHostPort(squidAlias, "3128"),
	}
	squidHTTPSURL := url.URL{
		Scheme: "https",
		Host:   net.JoinHostPort(squidAlias, "3129"),
	}

	if useAuth {
		const username = "cooluser"
		const password = "hunter2"
		squid = squid.WithExec([]string{"adduser", username}, core.ContainerWithExecOpts{
			Stdin: password + "\n" + password + "\n",
		})

		userPass := url.UserPassword(username, password)
		squidHTTPURL.User = userPass
		squidHTTPSURL.User = userPass

		squidConf += "acl auth proxy_auth REQUIRED\n"
		squidConf += "http_access allow localnet auth\n"
	} else {
		squidConf += "http_access allow localnet\n"
	}

	squidConf += "http_access deny all\n"

	squidSvc := squid.
		WithNewFile("/etc/squid/squid.conf", squidConf).
		WithNewFile("/etc/squid-urlrewrite.conf", squidURLRewriteConf).
		WithServiceBinding(httpServerAlias, httpServer.AsService()).
		WithServiceBinding(noproxyHTTPServerAlias, noproxyHTTPServer.AsService()).
		WithDefaultArgs([]string{"sh", "-c", "chmod -R a+rw /var/log/squidaccess && exec squid --foreground"}).
		AsService()

	if os.Getenv(executeTestEnvName) == "" {
		squidSvc, err := squidSvc.Start(ctx)
		require.NoError(t, err)
		stopCtx := context.WithoutCancel(ctx)
		t.Cleanup(func() {
			squidSvc.Stop(stopCtx, core.ServiceStopOpts{Kill: true})
		})

		devEngine := devEngineContainer(c, func(ctr *core.Container) *core.Container {
			return ctr.
				WithMountedFile("/usr/local/share/ca-certificates/myCA.pem", certGen.caRootCert).
				WithExec([]string{"update-ca-certificates"}).
				WithEnvVariable("HTTP_PROXY", squidHTTPURL.String()).
				WithEnvVariable("HTTPS_PROXY", squidHTTPSURL.String()).
				WithEnvVariable("NO_PROXY", noproxyHTTPServerAlias).
				WithServiceBinding(httpServerAlias, httpServer.AsService()).
				WithServiceBinding(noproxyHTTPServerAlias, noproxyHTTPServer.AsService()).
				WithServiceBinding(squidAlias, squidSvc)
		})

		thisRepoPath, err := filepath.Abs("../..")
		require.NoError(t, err)
		thisRepo := core.NewQuery(c).Host().Directory(thisRepoPath)

		nameParts := strings.Split(t.Name(), "/")
		for i, namePart := range nameParts {
			nameParts[i] = "^" + namePart + "$"
		}
		exactName := strings.Join(nameParts, "/")

		_, err = core.NewQuery(c).Container().From(golangImage).
			With(goCache(c)).
			WithMountedDirectory("/src", thisRepo).
			WithWorkdir("/src").
			WithExec([]string{
				"go", "test",
				"-c",
				"-o", "./test",
				"./core/integration",
			}).
			WithMountedFile("/ca.pem", certGen.caRootCert).
			WithServiceBinding("engine", devEngineContainerAsService(devEngine)).
			WithMountedFile("/bin/dagger", daggerCliFile(t, c)).
			WithEnvVariable("_EXPERIMENTAL_DAGGER_CLI_BIN", "/bin/dagger").
			WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", "tcp://engine:1234").
			WithEnvVariable(executeTestEnvName, "ya").
			WithExec([]string{
				"./test",
				"-test.v",
				"-test.timeout", "20m",
				"-test.count", "1",
				"-test.run", exactName,
			}, core.ContainerWithExecOpts{DisableDaggerInDagger: true}).Sync(ctx)
		require.NoError(t, err)

		require.NoError(t, err)
		for _, test := range tests {
			if test.proxyLogTest != nil {
				t.Run(test.name+"-proxy-logs", func(ctx context.Context, t *testctx.T) {
					test.proxyLogTest(t, c, func(ctx context.Context) (string, error) {
						return core.NewQuery(c).Container().From(alpineImage).
							WithMountedCache("/var/log/squidaccess", squidLogsVolume).
							WithEnvVariable("CACHEBUSTER", rand.Text()).
							WithExec([]string{"cat", "/var/log/squidaccess/access.log"}).
							Stdout(ctx)
					})
				})
			}
		}

		return
	}

	// we're in the container depending on the custom engine, run the actual tests

	for _, test := range tests {
		t.Run(test.name, func(ctx context.Context, t *testctx.T) {
			test.run(t, c, proxyTestFixtures{
				caCert: core.NewQuery(c).Host().File("/ca.pem"),

				httpProxyURL:  squidHTTPURL,
				httpsProxyURL: squidHTTPSURL,

				httpServerURL:  httpServerURL,
				httpsServerURL: httpsServerURL,

				noproxyHTTPServerURL: noproxyHTTPServerURL,
			})
		})
	}
}

func (ContainerSuite) TestSystemProxies(ctx context.Context, t *testctx.T) {
	t.Run("basic", func(ctx context.Context, t *testctx.T) {
		c := proxyTestClient(ctx, t)

		customProxyTests(ctx, t, c, false,
			proxyTest{name: "http", run: func(t *testctx.T, c *dagger.Client, f proxyTestFixtures) {
				out, err := core.NewQuery(c).Container().From(alpineImage).
					WithExec([]string{"apk", "add", "curl"}).
					WithExec([]string{"curl", "-v", "--connect-timeout", "10", "--max-time", "30", f.httpServerURL.String()}).
					Stderr(ctx)
				require.NoError(t, err, "HTTP route: client resolves/connects proxy %s; proxy forwards to origin %s", f.httpProxyURL.Host, f.httpServerURL.Host)
				require.Regexp(t, `.*< HTTP/1\.1 200 OK.*`, out)
				require.Regexp(t, `.*< Via: .* \(squid/.*\).*`, out)
			}},

			proxyTest{name: "https", run: func(t *testctx.T, c *dagger.Client, f proxyTestFixtures) {
				out, err := core.NewQuery(c).Container().From(alpineImage).
					WithExec([]string{"apk", "add", "curl", "ca-certificates"}).
					WithMountedFile("/etc/ssl/certs/myCA.pem", f.caCert).
					WithExec([]string{"update-ca-certificates"}).
					WithExec([]string{"curl", "-v", "--connect-timeout", "10", "--max-time", "30", f.httpsServerURL.String()}).
					Stderr(ctx)
				require.NoError(t, err, "HTTPS route: client resolves/connects proxy %s; proxy tunnels to origin %s", f.httpsProxyURL.Host, f.httpsServerURL.Host)
				require.Regexp(t, `.*< HTTP/1\.1 200 Connection established.*`, out)
				require.Regexp(t, fmt.Sprintf(`.*Establish HTTP proxy tunnel to %s.*`, f.httpsServerURL.Host), out)
			}},

			proxyTest{name: "noproxy http", run: func(t *testctx.T, c *dagger.Client, f proxyTestFixtures) {
				out, err := core.NewQuery(c).Container().From(alpineImage).
					WithExec([]string{"apk", "add", "curl"}).
					WithExec([]string{"curl", "-v", "--connect-timeout", "10", "--max-time", "30", f.noproxyHTTPServerURL.String()}).
					Stderr(ctx)
				require.NoError(t, err, "NO_PROXY route: client resolves/connects origin %s directly", f.noproxyHTTPServerURL.Host)
				require.Regexp(t, `.*< HTTP/1\.1 200 OK.*`, out)
				require.NotRegexp(t, `.*< Via: .*`, out)
			}},
		)
	})

	t.Run("auth", func(ctx context.Context, t *testctx.T) {
		c := proxyTestClient(ctx, t)

		customProxyTests(ctx, t, c, true,
			proxyTest{name: "http", run: func(t *testctx.T, c *dagger.Client, f proxyTestFixtures) {
				base := core.NewQuery(c).Container().From(alpineImage).
					WithExec([]string{"apk", "add", "curl"})

				out, err := base.
					WithExec([]string{"curl", "-v", "--connect-timeout", "10", "--max-time", "30", f.httpServerURL.String()}).
					Stderr(ctx)
				require.NoError(t, err, "authenticated HTTP route: client resolves/connects proxy %s; proxy forwards to origin %s", f.httpProxyURL.Host, f.httpServerURL.Host)
				require.Regexp(t, `.*< HTTP/1\.1 200 OK.*`, out)
				require.Regexp(t, `.*< Via: .* \(squid/.*\).*`, out)

				// verify we fail if we override the proxy with a bad password
				u := f.httpProxyURL
				u.User = url.UserPassword("cooluser", "badpass")
				out, err = base.
					WithEnvVariable("HTTP_PROXY", u.String()).
					WithExec([]string{"curl", "-v", "--connect-timeout", "10", "--max-time", "30", f.httpServerURL.String()}).
					Stderr(ctx)
				// curl will exit 0 if it gets a 407 on plain HTTP, so don't expect an error
				require.NoError(t, err, "HTTP bad-password route: client resolves/connects proxy %s for origin %s; expecting HTTP 407", u.Host, f.httpServerURL.Host)
				require.Contains(t, out, "< HTTP/1.1 407 Proxy Authentication Required")
			}},

			proxyTest{name: "https", run: func(t *testctx.T, c *dagger.Client, f proxyTestFixtures) {
				base := core.NewQuery(c).Container().From(alpineImage).
					WithExec([]string{"apk", "add", "curl", "ca-certificates"}).
					WithMountedFile("/etc/ssl/certs/myCA.pem", f.caCert).
					WithExec([]string{"update-ca-certificates"})

				out, err := base.
					WithExec([]string{"curl", "-v", "--connect-timeout", "10", "--max-time", "30", f.httpsServerURL.String()}).
					Stderr(ctx)
				require.NoError(t, err, "authenticated HTTPS route: client resolves/connects proxy %s; proxy tunnels to origin %s", f.httpsProxyURL.Host, f.httpsServerURL.Host)
				require.Regexp(t, `.*< HTTP/1\.1 200 Connection established.*`, out)
				require.Regexp(t, fmt.Sprintf(`.*Establish HTTP proxy tunnel to %s.*`, f.httpsServerURL.Host), out)

				// verify we fail if we override the proxy with a bad password
				u := f.httpsProxyURL
				u.User = url.UserPassword("cooluser", "badpass")
				_, err = base.
					WithEnvVariable("HTTPS_PROXY", u.String()).
					WithExec([]string{"curl", "-v", "--connect-timeout", "10", "--max-time", "30", f.httpsServerURL.String()}).
					Stderr(ctx)
				// curl WON'T exit 0 if it gets a 407 when using TLS, so DO expect an error
				requireErrOut(t, err, "< HTTP/1.1 407 Proxy Authentication Required", "HTTPS bad-password route: client resolves/connects proxy %s for origin %s; expecting HTTP 407", u.Host, f.httpsServerURL.Host)
			}},
		)
	})

	t.Run("git", func(ctx context.Context, t *testctx.T) {
		testOnMultipleVCS(t, func(ctx context.Context, t *testctx.T, tc vcsTestCase) {
			if tc.skipProxyTest {
				t.Skip("test explicitly not supported")
				return
			}

			c := proxyTestClient(ctx, t)

			customProxyTests(ctx, t, c, false,
				proxyTest{
					name: "git",
					run: func(t *testctx.T, c *dagger.Client, _ proxyTestFixtures) {
						opts := core.GitOpts{}
						if token := tc.token(); token != "" {
							opts.HTTPAuthUsername = tc.httpAuthUsername
							opts.HTTPAuthToken = core.NewQuery(c).SetSecret("TOKEN", token)
						}
						gitURL := "https://" + strings.TrimPrefix(tc.gitTestRepoRef, "https://")
						git := core.NewQuery(c).Git(gitURL, opts)
						_, err := git.Ref(tc.gitTestRepoCommit).Tree().Sync(ctx)
						require.NoError(t, err)
					},
					proxyLogTest: func(t *testctx.T, _ *dagger.Client, getProxyLogs getProxyLogsFunc) {
						// retry a few times in case logs haven't been flushed yet
						var proxyLogs string
						for range 5 {
							var err error
							proxyLogs, err = getProxyLogs(ctx)
							require.NoError(t, err)
							if strings.Contains(proxyLogs, fmt.Sprintf("CONNECT %s:443", tc.expectedHost)) {
								return
							}
							time.Sleep(1 * time.Second)
						}
						require.Fail(t, fmt.Sprintf("expected CONNECT to %s in proxy logs", tc.expectedHost), proxyLogs)
					},
				},
			)
		})
	})

	t.Run("git-redirected", func(ctx context.Context, t *testctx.T) {
		testOnMultipleVCS(t, func(ctx context.Context, t *testctx.T, tc vcsTestCase) {
			if tc.skipProxyTest {
				t.Skip("test explicitly not supported")
				return
			}

			c := proxyTestClient(ctx, t)

			customProxyTests(ctx, t, c, false,
				proxyTest{
					name: "git",
					run: func(t *testctx.T, c *dagger.Client, _ proxyTestFixtures) {
						opts := core.GitOpts{}
						if token := tc.token(); token != "" {
							opts.HTTPAuthUsername = tc.httpAuthUsername
							opts.HTTPAuthToken = core.NewQuery(c).SetSecret("TOKEN", token)
						}

						// HACK: squid won't redirect a https url
						gitURL := "http://" + strings.TrimPrefix(tc.gitTestRepoRef, "https://")
						{
							u, err := url.Parse(gitURL)
							require.NoError(t, err)
							u.Host += ".example"
							gitURL = u.String()
						}
						git := core.NewQuery(c).Git(gitURL, opts)
						_, err := git.Ref(tc.gitTestRepoCommit).Tree().Sync(ctx)
						require.NoError(t, err)
					},
					proxyLogTest: func(t *testctx.T, _ *dagger.Client, getProxyLogs getProxyLogsFunc) {
						// retry a few times in case logs haven't been flushed yet
						var proxyLogs string
						for range 5 {
							var err error
							proxyLogs, err = getProxyLogs(ctx)
							require.NoError(t, err)
							if strings.Contains(proxyLogs, fmt.Sprintf("CONNECT %s:443", tc.expectedHost)) {
								return
							}
							time.Sleep(1 * time.Second)
						}
						require.Fail(t, fmt.Sprintf("expected CONNECT to %s in proxy logs", tc.expectedHost), proxyLogs)
					},
				},
			)
		})
	})
}

func (ContainerSuite) TestSystemGoProxy(ctx context.Context, t *testctx.T) {
	c := proxyTestClient(ctx, t)

	executeTestEnvName := fmt.Sprintf("DAGGER_TEST_%s", strings.ToUpper(t.Name()))
	if os.Getenv(executeTestEnvName) == "" {
		const goProxyAlias = "goproxy"
		const goProxyPort = 8080
		goProxySetting := fmt.Sprintf("http://%s:%d", goProxyAlias, goProxyPort)

		fetcher := &goProxyFetcher{dlPaths: make(map[string]struct{})}
		proxy := &goproxy.Goproxy{Fetcher: fetcher}

		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() {
			l.Close()
		})
		port := l.Addr().(*net.TCPAddr).Port

		goProxyCtx, cancelGoProxy := context.WithCancel(ctx)
		t.Cleanup(cancelGoProxy)
		srv := http.Server{
			Handler:           proxy,
			ReadHeaderTimeout: 30 * time.Second,
			BaseContext: func(net.Listener) context.Context {
				return goProxyCtx
			},
		}
		t.Cleanup(func() {
			srv.Shutdown(context.Background())
		})

		goProxyDone := make(chan error, 1)
		go func() {
			goProxyDone <- srv.Serve(l)
		}()

		goProxySvc := core.NewQuery(c).Host().Service([]core.PortForward{{
			Backend:  port,
			Frontend: goProxyPort,
		}})

		devEngine := devEngineContainer(c, func(ctr *core.Container) *core.Container {
			return ctr.
				WithServiceBinding(goProxyAlias, goProxySvc).
				WithEnvVariable("_DAGGER_ENGINE_SYSTEMENV_GOPROXY", goProxySetting)
		})

		thisRepoPath, err := filepath.Abs("../..")
		require.NoError(t, err)
		thisRepo := core.NewQuery(c).Host().Directory(thisRepoPath)

		_, err = core.NewQuery(c).Container().From(golangImage).
			With(goCache(c)).
			WithMountedDirectory("/src", thisRepo).
			WithWorkdir("/src").
			WithExec([]string{
				"go", "test",
				"-c",
				"-o", "./test",
				"./core/integration",
			}).
			WithServiceBinding("engine", devEngineContainerAsService(devEngine)).
			WithMountedFile("/bin/dagger", daggerCliFile(t, c)).
			WithEnvVariable("_EXPERIMENTAL_DAGGER_CLI_BIN", "/bin/dagger").
			WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", "tcp://engine:1234").
			WithEnvVariable(executeTestEnvName, "ya").
			WithExec([]string{
				"./test",
				"-test.v",
				"-test.timeout", "20m",
				"-test.count", "1",
				"-test.run", fmt.Sprintf("^%s$", t.Name()),
			}, core.ContainerWithExecOpts{DisableDaggerInDagger: true}).
			Sync(ctx)
		require.NoError(t, err)

		select {
		case err := <-goProxyDone:
			require.NoError(t, err)
		default:
		}

		fetcher.mu.Lock()
		defer fetcher.mu.Unlock()
		// The engine pre-caches what Go SDK modules commonly need, and
		// codegen reads that cache first, so which modules go through the
		// proxy depends on what testGitModuleRef needs beyond it. Just check
		// that downloads went through the proxy.
		require.NotEmpty(t, fetcher.dlPaths)

		return
	}

	// we're in the container depending on the custom engine, run the actual tests
	ctr := goGitBase(t, c).
		WithMountedFile(testCLIBinPath, daggerCliFile(t, c))

	testOnMultipleVCS(t, func(ctx context.Context, t *testctx.T, tc vcsTestCase) {
		if tc.skipProxyTest {
			t.Skip("test explicitly not supported")
			return
		}
		if tc.encodedToken != "" {
			t.Skip("testing goproxy with creds is not supported")
			return
		}

		out, err := ctr.
			With(daggerCallAt(testGitModuleRef(tc, "top-level"), "fn")).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "hi from top level hi from dep hi from dep2", strings.TrimSpace(out))
	})
}

// Every exec gets the Go module settings of its engine, as it gets the
// engine's HTTP proxies: a module that builds Go code downloads from the
// engine's GOPROXY without knowing of it.
func (ContainerSuite) TestSystemGoModuleEnv(ctx context.Context, t *testctx.T) {
	c := proxyTestClient(ctx, t)

	// A module that only this proxy has, and no checksum database knows.
	const mod, version = "example.com/only-in-proxy", "v1.0.0"
	proxySvc := core.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"apk", "add", "zip", "busybox-extras"}).
		WithWorkdir("/z/"+mod+"@"+version).
		WithNewFile("go.mod", "module "+mod+"\n\ngo 1.20\n").
		WithNewFile("p.go", "package p\n\nconst Value = \"from the engine's proxy\"\n").
		WithWorkdir("/z").
		WithExec([]string{"sh", "-c", `set -e
v=/proxy/$1/@v; mkdir -p "$v"
zip -qr "$v/$2.zip" "$1@$2"
cp "$1@$2/go.mod" "$v/$2.mod"
echo "{\"Version\":\"$2\"}" > "$v/$2.info"
echo "$2" > "$v/list"`, "sh", mod, version}).
		WithExposedPort(8080).
		WithDefaultArgs([]string{"busybox-extras", "httpd", "-f", "-p", "8080", "-h", "/proxy"}).
		AsService()

	settings := map[string]string{
		"GOPROXY":   "http://goproxy:8080",
		"GOPRIVATE": "private.example.com",
		"GONOPROXY": "none",
		"GOSUMDB":   "sum.golang.org",
		"GONOSUMDB": "example.com",
	}
	devEngine := devEngineContainerAsService(devEngineContainer(c, func(ctr *core.Container) *core.Container {
		ctr = ctr.WithServiceBinding("goproxy", proxySvc)
		for name, value := range settings {
			ctr = ctr.WithEnvVariable("_DAGGER_ENGINE_SYSTEMENV_"+name, value)
		}
		// Only the Go module settings reach an exec that doesn't ask for one.
		return ctr.WithEnvVariable("_DAGGER_ENGINE_SYSTEMENV_NOT_A_GO_SETTING", "leaked")
	}))
	tunnel, endpoint, err := startTunnelURL(ctx, core.NewQuery(c), devEngine, 0, "tcp")
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = tunnel.Stop(ctx)
		_, _ = devEngine.Stop(ctx)
	})
	inner, err := dagger.Connect(ctx,
		dagger.WithRunnerHost(endpoint),
		dagger.WithWorkdir(t.TempDir()),
		dagger.WithLogOutput(testutil.ClientLogOutput(t)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = inner.Close() })

	t.Run("a go build downloads from the engine's proxy", func(ctx context.Context, t *testctx.T) {
		out, err := core.NewQuery(inner).Container().From(golangImage).
			WithWorkdir("/src").
			WithNewFile("go.mod", "module main\n\ngo 1.20\n\nrequire "+mod+" "+version+"\n").
			WithNewFile("main.go", "package main\n\nimport p \""+mod+"\"\n\nfunc main() { print(p.Value) }\n").
			WithExec([]string{"sh", "-c", "go mod tidy && go run . 2>&1"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "from the engine's proxy", strings.TrimSpace(out))
	})

	t.Run("each setting reaches an exec", func(ctx context.Context, t *testctx.T) {
		out, err := core.NewQuery(inner).Container().From(alpineImage).
			WithExec([]string{"env"}).
			Stdout(ctx)
		require.NoError(t, err)
		lines := strings.Split(strings.TrimSpace(out), "\n")
		for name, value := range settings {
			require.Contains(t, lines, name+"="+value)
		}
		require.NotContains(t, out, "leaked")
	})

	// The go command defaults GONOPROXY and GONOSUMDB to GOPRIVATE. The
	// engine's would send the container's private modules to its proxy and
	// their names to a public checksum database.
	t.Run("the container's GOPRIVATE keeps its effect", func(ctx context.Context, t *testctx.T) {
		const private = "github.com/acme/*"
		out, err := core.NewQuery(inner).Container().From(golangImage).
			WithEnvVariable("GOPRIVATE", private).
			WithExec([]string{"go", "env", "GOPRIVATE", "GONOPROXY", "GONOSUMDB", "GOPROXY"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{private, private, private, settings["GOPROXY"]}, strings.Fields(out))
	})

	t.Run("the container's own setting wins", func(ctx context.Context, t *testctx.T) {
		out, err := core.NewQuery(inner).Container().From(alpineImage).
			WithEnvVariable("GOPROXY", "mine").
			WithEnvVariable("GOPRIVATE", "").
			WithExec([]string{"sh", "-c", `echo "$GOPROXY,$GOPRIVATE,$GONOSUMDB"`}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "mine,,example.com", strings.TrimSpace(out))
	})
}

type goProxyFetcher struct {
	goproxy.GoFetcher
	mu      sync.Mutex
	dlPaths map[string]struct{}
}

func (f *goProxyFetcher) Download(ctx context.Context, path, version string) (info, mod, zip io.ReadSeekCloser, err error) {
	f.mu.Lock()
	f.dlPaths[path] = struct{}{}
	f.mu.Unlock()
	return f.GoFetcher.Download(ctx, path, version)
}
