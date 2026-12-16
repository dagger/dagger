package core

// A live sequence for a stop that meets a slow garbage collection, on an
// engine that keeps its state. The collection is made slow by delaying the
// engine's getdents64 calls with strace, so it needs no hook in the engine.
// Whether the collection is running when the stop begins or the stop would
// start one, the engine closes its cache cleanly within its stop budget, and
// the next engine starts from that cache.

import (
	"context"
	"crypto/rand"
	"strings"
	"time"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	bkconfig "github.com/dagger/dagger/internal/buildkit/cmd/buildkitd/config"
	"github.com/dagger/dagger/internal/testutil"
)

func (CachePersistenceSuite) TestStopDuringSlowGC(ctx context.Context, t *testctx.T) {
	const (
		stopBudget = 40 * time.Second
		// two getdents64 calls per directory, each delayed 20ms: a walk of
		// about 80s, twice the stop budget
		directories = "2000"
		tracer      = "/opt/strace/ld --library-path /opt/strace /opt/strace/strace -D -f --seccomp-bpf -qq -o /dev/null -e trace=getdents64 -e inject=getdents64:delay_exit=20000"
		logPath     = "/var/lib/dagger/stop-test.log"
	)

	type engine struct {
		upstream, tunnel *core.Service
		client           *dagger.Client
	}

	start := func(ctx context.Context, t *testctx.T, c *dagger.Client, stateKey string, slow bool) engine {
		t.Helper()
		huge := "1000000000000000"
		ctr := devEngineContainerWithStateKey(c, stateKey,
			engineWithConfig(ctx, t,
				engineConfigWithEnabled(true),
				engineConfigWithGC(huge, "0", huge, "0")),
			engineWithBkConfig(ctx, t, func(_ context.Context, _ *testctx.T, cfg bkconfig.Config) bkconfig.Config {
				cfg.GRPC.DebugAddress = "0.0.0.0:6060"
				return cfg
			}),
			func(ctr *core.Container) *core.Container {
				// the engine image has no package manager: strace and its
				// loader come from alpine
				strace := core.NewQuery(c).Container().From(alpineImage).
					WithExec([]string{"sh", "-ec", "apk add --no-cache strace >/dev/null && mkdir /out && cp /usr/bin/strace /out/strace && cp /lib/ld-musl-*.so.1 /out/ld && ldd /usr/bin/strace | awk '$3 ~ /^\\// {print $3}' | xargs -r -I{} cp {} /out/"}).
					Directory("/out")
				const entrypoint = "/usr/local/bin/dagger-entrypoint.sh"
				script, err := ctr.File(entrypoint).Contents(ctx)
				require.NoError(t, err)
				// log to the state volume, where the test reads it after the stop
				lines := strings.Split(strings.TrimRight(script, "\n"), "\n")
				last := lines[len(lines)-1]
				command, ok := strings.CutPrefix(last, "exec tini -- ")
				require.True(t, ok, "unexpected entrypoint: %s", last)
				// the stop budget goes on the command line: a config.Duration
				// written by Config.Save doesn't load back as itself
				lines[len(lines)-1] = "exec tini -- $STOP_TEST_TRACER " + command + " --debug --graceful-stop-timeout=" + stopBudget.String() + " >>" + logPath + " 2>&1"
				ctr = ctr.
					WithDirectory("/opt/strace", strace).
					WithNewFile(entrypoint, strings.Join(lines, "\n")+"\n", core.ContainerWithNewFileOpts{Permissions: 0o755})
				if slow {
					ctr = ctr.WithEnvVariable("STOP_TEST_TRACER", tracer)
				}
				return ctr
			},
		)
		upstream := devEngineContainerAsService(ctr)
		tunnel, err := core.NewQuery(c).Host().Tunnel(upstream).Start(ctx)
		require.NoError(t, err)
		endpoint, err := tunnel.Endpoint(ctx, core.ServiceEndpointOpts{Scheme: "tcp"})
		require.NoError(t, err)
		client, err := dagger.Connect(ctx,
			dagger.WithRunnerHost(endpoint),
			dagger.WithLogOutput(testutil.ClientLogOutput(t)))
		require.NoError(t, err)
		return engine{upstream, tunnel, client}
	}

	// stop sends the engine its stop signal and returns how long it took to
	// exit and the lines of its log that tell how it started and stopped,
	// which it also logs.
	stop := func(ctx context.Context, t *testctx.T, c *dagger.Client, stateKey string, e engine) (time.Duration, string) {
		t.Helper()
		began := time.Now()
		_, err := e.upstream.Stop(ctx)
		took := time.Since(began)
		require.NoError(t, err)
		_, err = e.tunnel.Stop(ctx, core.ServiceStopOpts{Kill: true})
		require.NoError(t, err)
		lines, err := core.NewQuery(c).Container().From(alpineImage).
			WithMountedCache("/var/lib/dagger", core.NewQuery(c).CacheVolume(stateKey)).
			WithEnvVariable("CACHEBUST", rand.Text()).
			WithExec([]string{"sh", "-c",
				`grep -E 'graceful stop (phase done|done)|graceful stop phase is slow|failed to persist|dagql cache close|clean shutdown|wiping and cold-starting|local cache state invalid|gc abandoned|disk gc error|stopping server|http server did not drain' ` + logPath +
					` | cut -c1-220; : > ` + logPath}).
			Stdout(ctx)
		require.NoError(t, err)
		t.Logf("stop took %s; engine log:\n%s", took, lines)
		return took, lines
	}

	// requireClosedCleanly checks the stop of an engine that kept its state:
	// it finished within its budget, and it saved the cache.
	requireClosedCleanly := func(t *testctx.T, took time.Duration, log string) {
		t.Helper()
		assert.Less(t, took, stopBudget, "the stop overran its budget")
		assert.Contains(t, log, "successfully marked clean shutdown", "the stop didn't close the cache cleanly")
	}

	// requireStartedFromTheCache checks the log of an engine that started from
	// the cache the engine before it saved.
	requireStartedFromTheCache := func(t *testctx.T, log string) {
		t.Helper()
		assert.NotContains(t, log, "wiping and cold-starting", "the start found the cache unusable")
		assert.NotContains(t, log, "local cache state invalid", "the start reset the cache")
	}

	// passOf names what started the garbage collection pass whose goroutine
	// is g, from the engine's functions in its stack. It's empty for a
	// goroutine that runs no pass.
	passOf := func(g string) string {
		switch {
		case !strings.Contains(g, "(*Server).gcLocked("):
			return ""
		case strings.Contains(g, "(*Server).gcAfterSessionCompletion("):
			return "a session's end"
		case strings.Contains(g, "(*Server).gcIfLocalCachePressure("):
			return "the pressure monitor"
		case strings.Contains(g, "(*Server).gc("):
			return "the engine's start"
		}
		return "something else"
	}

	// awaitWalk waits until the engine is sizing a snapshot's directory, and
	// requires that the pass doing so was started by startedBy: two passes can
	// walk the same volume, and the engine runs one at a time.
	awaitWalk := func(ctx context.Context, t *testctx.T, c *dagger.Client, e engine, startedBy string) {
		t.Helper()
		reader := core.NewQuery(c).Container().From(alpineImage).WithServiceBinding("stop-engine", e.upstream)
		var dump string
		for range 30 {
			var err error
			dump, err = reader.
				WithEnvVariable("CACHEBUST", rand.Text()).
				WithExec([]string{"wget", "-qO-", "http://stop-engine:6060/debug/pprof/goroutine?debug=2"}).
				Stdout(ctx)
			require.NoError(t, err)
			if strings.Contains(dump, "(*usageWalker).dir") {
				for _, g := range strings.Split(dump, "\n\n") {
					if pass := passOf(g); pass != "" {
						t.Logf("the pass that %s started is walking:\n%s", pass, g)
						require.Equal(t, startedBy, pass, "the walk belongs to another pass")
						return
					}
				}
			}
			time.Sleep(time.Second)
		}
		for _, g := range strings.Split(dump, "\n\n") {
			if strings.Contains(g, "(*Server).gc") {
				t.Logf("a goroutine of a pass in the last dump:\n%s", g)
			}
		}
		t.Fatal("the engine never walked a snapshot in a pass")
	}

	cached := func(ctx context.Context, t *testctx.T, client *dagger.Client) string {
		t.Helper()
		out, err := core.NewQuery(client).Container().From(alpineImage).
			WithExec([]string{"sh", "-ec", "head -c 32 /dev/urandom | sha256sum | cut -d' ' -f1"}).
			Stdout(ctx)
		require.NoError(t, err)
		return strings.TrimSpace(out)
	}

	fillVolume := func(ctx context.Context, t *testctx.T, client *dagger.Client) {
		t.Helper()
		_, err := core.NewQuery(client).Container().From(alpineImage).
			WithMountedCache("/v", core.NewQuery(client).CacheVolume("stop-gc-directories")).
			WithEnvVariable("CACHEBUST", rand.Text()).
			WithExec([]string{"sh", "-ec", "cd /v && mkdir -p $(seq 1 " + directories + ")"}).
			Sync(ctx)
		require.NoError(t, err)
	}

	t.Run("during the pass a session's end starts", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "stop-gc-session-" + rand.Text()

		a := start(ctx, t, c, stateKey, true)
		before := cached(ctx, t, a.client)
		fillVolume(ctx, t, a.client)
		require.NoError(t, a.client.Close())
		awaitWalk(ctx, t, c, a, "a session's end")
		took, log := stop(ctx, t, c, stateKey, a)
		requireClosedCleanly(t, took, log)

		b := start(ctx, t, c, stateKey, false)
		assert.Equal(t, before, cached(ctx, t, b.client), "the next start didn't read the cache")
		require.NoError(t, b.client.Close())
		_, log = stop(ctx, t, c, stateKey, b)
		requireStartedFromTheCache(t, log)
	})

	// A session's pass starts a second after the session ends, so a stop
	// right after it finds no pass running, and must not walk what the
	// session wrote itself.
	t.Run("before a session's pass starts", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "stop-gc-gap-" + rand.Text()

		a := start(ctx, t, c, stateKey, true)
		before := cached(ctx, t, a.client)
		fillVolume(ctx, t, a.client)
		require.NoError(t, a.client.Close())
		took, log := stop(ctx, t, c, stateKey, a)
		requireClosedCleanly(t, took, log)

		b := start(ctx, t, c, stateKey, false)
		assert.Equal(t, before, cached(ctx, t, b.client), "the next start didn't read the cache")
		require.NoError(t, b.client.Close())
		_, log = stop(ctx, t, c, stateKey, b)
		requireStartedFromTheCache(t, log)
	})

	t.Run("during a fresh engine's first pass", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "stop-gc-fresh-" + rand.Text()

		a := start(ctx, t, c, stateKey, false)
		before := cached(ctx, t, a.client)
		fillVolume(ctx, t, a.client)
		require.NoError(t, a.client.Close())
		_, _ = stop(ctx, t, c, stateKey, a)

		// Nothing writes the volume on b, so the pass that b starts for itself
		// walks it. The session of b ends first, which starts a second pass,
		// and awaitWalk checks that the walk is the first one's.
		b := start(ctx, t, c, stateKey, true)
		require.Equal(t, before, cached(ctx, t, b.client), "the first restart didn't read the cache")
		require.NoError(t, b.client.Close())
		awaitWalk(ctx, t, c, b, "the engine's start")
		took, log := stop(ctx, t, c, stateKey, b)
		requireStartedFromTheCache(t, log)
		requireClosedCleanly(t, took, log)

		d := start(ctx, t, c, stateKey, false)
		assert.Equal(t, before, cached(ctx, t, d.client), "the next start didn't read the cache")
		require.NoError(t, d.client.Close())
		_, log = stop(ctx, t, c, stateKey, d)
		requireStartedFromTheCache(t, log)
	})
}
