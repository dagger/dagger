package core

// Two sessions on one engine that ask for the same work at the same time run
// it once: the second session's call joins the run of the first and is served
// the result. These tests run each shape twice, once with the first session
// staying until the work ends, and once with it ending while the work goes
// on. Each runs on an engine of its own, so what the engine reports about its
// shared runs (the debug snapshot and the metrics) belongs to the test.

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"dagger.io/dagger/core"

	"dagger.io/dagger"
	bkconfig "github.com/dagger/dagger/internal/buildkit/cmd/buildkitd/config"
	"github.com/dagger/dagger/internal/testutil"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

// sharedCallEngine is a dev engine that the sessions of one test connect to.
type sharedCallEngine struct {
	// c is the test's own client, which reads what the engine reports.
	c         *dagger.Client
	devEngine *core.Service
	endpoint  string
	// logs is the volume that holds the engine's own log.
	logs *core.CacheVolume
}

func newSharedCallEngine(ctx context.Context, t *testctx.T, c *dagger.Client) *sharedCallEngine {
	logs := core.NewQuery(c).CacheVolume("shared-call-engine-log-" + rand.Text())
	devEngine := devEngineContainerAsService(devEngineContainer(c,
		engineWithBkConfig(ctx, t, func(_ context.Context, _ *testctx.T, cfg bkconfig.Config) bkconfig.Config {
			cfg.GRPC.DebugAddress = "0.0.0.0:6060"
			return cfg
		}),
		func(ctr *core.Container) *core.Container {
			return ctr.
				WithEnvVariable("_EXPERIMENTAL_DAGGER_METRICS_ADDR", "0.0.0.0:9090").
				WithExposedPort(9090, core.ContainerWithExposedPortOpts{Protocol: core.NetworkProtocolTcp}).
				// The engine's own log, on a volume the test reads.
				WithMountedCache("/log", logs).
				WithEntrypoint([]string{"sh", "-c", `exec /usr/local/bin/dagger-entrypoint.sh "$@" 2>>/log/engine.log`, "dagger-engine"})
		},
	))
	tunnel, endpoint, err := startTunnelURL(ctx, core.NewQuery(c), devEngine, 0, "tcp")
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = tunnel.Stop(context.Background())
		_, _ = devEngine.Stop(context.Background())
	})
	e := &sharedCallEngine{c: c, devEngine: devEngine, endpoint: endpoint, logs: logs}
	// When the test fails, what the engine logged about the work that outlived
	// its producer is what says why.
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("engine log, the lines about shared work:\n%s", e.logLines(context.Background(), "shared work", "shared call"))
		}
	})
	return e
}

// logLines returns the lines of the engine's log that contain any of the
// substrings.
func (e *sharedCallEngine) logLines(ctx context.Context, substrings ...string) string {
	log, err := core.NewQuery(e.c).Container().From(alpineImage).WithMountedCache("/log", e.logs).
		WithEnvVariable("READ", rand.Text()).
		WithExec([]string{"cat", "/log/engine.log"}).Stdout(ctx)
	if err != nil {
		return fmt.Sprintf("reading the engine's log: %v", err)
	}
	var lines []string
	for _, line := range strings.Split(log, "\n") {
		for _, substring := range substrings {
			if strings.Contains(line, substring) {
				lines = append(lines, line)
				break
			}
		}
	}
	return strings.Join(lines, "\n")
}

// session connects a new session to the engine.
func (e *sharedCallEngine) session(ctx context.Context, t *testctx.T) *dagger.Client {
	s, err := dagger.Connect(ctx, dagger.WithRunnerHost(e.endpoint), dagger.WithLogOutput(testutil.ClientLogOutput(t)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// fetch reads a path of one of the engine's debug and metrics ports.
func (e *sharedCallEngine) fetch(ctx context.Context, t *testctx.T, url string) string {
	out, err := core.NewQuery(e.c).Container().From(alpineImage).
		WithServiceBinding("dev-engine", e.devEngine).
		WithEnvVariable("READ", rand.Text()).
		WithExec([]string{"wget", "-qO-", "http://dev-engine:" + url}).
		Stdout(ctx)
	require.NoError(t, err)
	return out
}

// cacheSnapshot is what the engine's debug endpoint reports about its cache,
// as far as these tests read it.
type cacheSnapshot struct {
	OngoingCalls []struct {
		CallKey         string `json:"call_key"`
		ConcurrencyKey  string `json:"concurrency_key"`
		ProducerSession string `json:"producer_session"`
		Shared          bool   `json:"shared"`
		ForeignWaiters  int    `json:"foreign_waiters"`
		Completed       bool   `json:"completed"`
	} `json:"ongoing_calls"`
	Results []struct {
		ID      uint64          `json:"shared_result_id"`
		Recipe  string          `json:"result_call_recipe_digest"`
		Indexed bool            `json:"indexed"`
		Frame   json.RawMessage `json:"result_call"`
	} `json:"results"`
}

func (e *sharedCallEngine) snapshot(ctx context.Context, t *testctx.T) cacheSnapshot {
	var snap cacheSnapshot
	require.NoError(t, json.Unmarshal([]byte(e.fetch(ctx, t, "6060/debug/dagql/cache")), &snap))
	return snap
}

// sharedMetrics reads the engine's counters of shared runs, by the name the
// engine reports each under (with its label for a release).
func (e *sharedCallEngine) sharedMetrics(ctx context.Context, t *testctx.T) map[string]float64 {
	metrics := map[string]float64{}
	for _, line := range strings.Split(e.fetch(ctx, t, "9090/metrics"), "\n") {
		if !strings.HasPrefix(line, "dagger_shared_call_") {
			continue
		}
		name, value, ok := strings.Cut(strings.TrimSpace(line), " ")
		require.True(t, ok, "metric line %q", line)
		n, err := strconv.ParseFloat(value, 64)
		require.NoError(t, err)
		metrics[name] = n
	}
	return metrics
}

// waitForForeignWaiter polls until the engine reports a run with a waiter of
// another session, and returns the key of the run's call.
func (e *sharedCallEngine) waitForForeignWaiter(ctx context.Context, t *testctx.T) string {
	var last cacheSnapshot
	for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(time.Second) {
		last = e.snapshot(ctx, t)
		for _, call := range last.OngoingCalls {
			if call.Shared && call.ForeignWaiters > 0 && !call.Completed {
				require.Equal(t, 1, call.ForeignWaiters, "one session joined")
				return call.CallKey
			}
		}
	}
	require.Failf(t, "no call joined a run of another session", "ongoing calls: %+v", last.OngoingCalls)
	return ""
}

// waitForClosingRun polls until the engine reports the run of a call as taking
// no more joins, which it does once the session of the run's producer is
// closing, and checks that the waiter that joined before stays on the run.
func (e *sharedCallEngine) waitForClosingRun(ctx context.Context, t *testctx.T, callKey string) {
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		for _, call := range e.snapshot(ctx, t).OngoingCalls {
			if call.CallKey == callKey && !call.Completed && !call.Shared {
				require.Equal(t, 1, call.ForeignWaiters, "the waiter that joined stays on the run of the closing session")
				return
			}
		}
	}
	require.Fail(t, "the run of the closing producer still takes joins")
}

// releasesOf returns the calls the engine released to run themselves, by
// reason.
func releasesOf(metrics map[string]float64) map[string]float64 {
	releases := map[string]float64{}
	for name, n := range metrics {
		if reason, ok := strings.CutPrefix(name, `dagger_shared_call_releases_total{reason="`); ok && n > 0 {
			releases[strings.TrimSuffix(reason, `"}`)] = n
		}
	}
	return releases
}

// S1: two sessions read the stdout of one exec that waits on a barrier. The
// second session's stdout call joins the first's: one run is in flight with
// one waiter of another session, the exec starts once, and the engine ends
// with one entry for the stdout call.
func (LocalCacheSuite) TestConcurrentSessionsShareOneRun(ctx context.Context, t *testctx.T) {
	testSharedStdout(ctx, t, false)
}

// S1, with the first session ending while the exec runs. The exec goes on and
// ends, and it runs once. The second session gets the exec's output whichever
// call produces it: the first session's stdout run, if that run ends with the
// output, or else the second session's own stdout call, which reads the
// finished exec.
func (LocalCacheSuite) TestConcurrentSessionsShareOneRunWhenTheProducerEnds(ctx context.Context, t *testctx.T) {
	testSharedStdout(ctx, t, true)
}

func testSharedStdout(ctx context.Context, t *testctx.T, producerEnds bool) {
	c := connect(ctx, t)
	// A tag is resolved once per session; a digest is not.
	image, err := core.NewQuery(c).Container().From(alpineImage).ImageRef(ctx)
	require.NoError(t, err)
	engine := newSharedCallEngine(ctx, t, c)
	control, producer, waiter := engine.session(ctx, t), engine.session(ctx, t), engine.session(ctx, t)

	barrier := "shared-call-barrier-" + rand.Text()
	withBarrier := func(s *dagger.Client) *core.Container {
		return core.NewQuery(s).Container().From(image).WithMountedCache("/barrier", core.NewQuery(s).CacheVolume(barrier))
	}
	// The exec records each start, and gives up after two minutes, so the test
	// cannot hang on it.
	// The first line names the run, so that the engine's entries for this exec
	// can be told from the test's other calls.
	script := "# " + barrier + `
echo started >> /barrier/starts
for i in $(seq 1200); do [ -e /barrier/open ] && break; sleep 0.1; done
[ -e /barrier/open ] || exit 1
head -c 16 /dev/urandom | base64`
	execStarts := func() int {
		out, err := withBarrier(control).
			WithEnvVariable("READ", rand.Text()).
			WithExec([]string{"sh", "-c", "cat /barrier/starts 2>/dev/null || true"}).
			Stdout(ctx)
		require.NoError(t, err)
		return len(strings.Fields(out))
	}

	type outcome struct {
		out string
		err error
	}
	outcomes := make([]outcome, 2)
	var wg sync.WaitGroup
	stdout := func(i int, ctr *core.Container) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, err := ctr.Stdout(ctx)
			outcomes[i] = outcome{out: out, err: err}
		}()
	}

	// The chain's calls are published first, so that once stdout is asked for,
	// the only call in flight is the stdout call.
	producerExec := withBarrier(producer).WithExec([]string{"sh", "-c", script})
	waiterExec := withBarrier(waiter).WithExec([]string{"sh", "-c", script})
	_, err = producerExec.ID(ctx)
	require.NoError(t, err)
	_, err = waiterExec.ID(ctx)
	require.NoError(t, err)

	stdout(0, producerExec)
	for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(time.Second) {
		require.True(t, time.Now().Before(deadline), "the producer's stdout call never ran")
		if execStarts() == 1 {
			break
		}
	}
	stdout(1, waiterExec)
	raceKey := engine.waitForForeignWaiter(ctx, t)
	for _, call := range engine.snapshot(ctx, t).OngoingCalls {
		if !call.Completed && call.CallKey == raceKey {
			require.True(t, call.Shared)
			require.NotEmpty(t, call.ProducerSession)
		}
	}
	require.EqualValues(t, 1, engine.sharedMetrics(ctx, t)["dagger_shared_call_joins_total"], "one session joined a run of another")
	require.Equal(t, 1, execStarts(), "the second session started no exec of its own")

	if producerEnds {
		require.NoError(t, producer.Close())
		engine.waitForClosingRun(ctx, t, raceKey)
	}
	_, err = withBarrier(control).
		WithEnvVariable("OPEN", rand.Text()).
		WithExec([]string{"touch", "/barrier/open"}).
		Sync(ctx)
	require.NoError(t, err)
	wg.Wait()

	require.NoError(t, outcomes[1].err, "the waiting session gets the run's result whether the first session stays or not")
	require.NotEmpty(t, outcomes[1].out)
	if !producerEnds {
		require.NoError(t, outcomes[0].err)
		require.Equal(t, outcomes[0].out, outcomes[1].out, "both sessions read the same bytes")
	}
	require.Equal(t, 1, execStarts(), "the exec ran once")
	releases := releasesOf(engine.sharedMetrics(ctx, t))
	if producerEnds {
		// The stdout run evaluates the exec's container, and a cache operation
		// that ends after its session was released is refused, so when the
		// first session's release comes before the evaluation ends, the run
		// fails with the release. The waiting session then runs stdout itself,
		// which reads the finished exec: the exec still ran once. The release
		// of the closed producer is the one release a run may end with.
		if len(releases) > 0 {
			require.Equal(t, map[string]float64{"producer_closed": 1}, releases)
		}
	} else {
		require.Empty(t, releases, "no call had to run itself")
	}

	type entry struct {
		id       uint64
		field    string
		receiver uint64
		marked   bool
	}
	var entries []entry
	for _, row := range engine.snapshot(ctx, t).Results {
		var call struct {
			Field    string `json:"field"`
			Receiver *struct {
				ResultID uint64 `json:"resultID"`
			} `json:"receiver"`
		}
		if len(row.Frame) > 0 {
			require.NoError(t, json.Unmarshal(row.Frame, &call))
		}
		e := entry{id: row.ID, field: call.Field, marked: strings.Contains(string(row.Frame), barrier)}
		if call.Receiver != nil {
			e.receiver = call.Receiver.ResultID
		}
		entries = append(entries, e)
	}
	var execIDs []uint64
	for _, e := range entries {
		if e.field == "withExec" && e.marked {
			execIDs = append(execIDs, e.id)
		}
	}
	require.Len(t, execIDs, 1, "one entry for withExec")
	var stdoutEntries int
	for _, e := range entries {
		if e.field == "stdout" && e.receiver == execIDs[0] {
			stdoutEntries++
		}
	}
	require.Equal(t, 1, stdoutEntries, "one entry for stdout, which both sessions asked for")
}

// S2: two sessions call one module function, whose process waits on a barrier
// and records each run's start and end in a cache volume. The second session
// joins the first's run: the function's process starts once, and both
// sessions get the name of that run.
func (ModuleSuite) TestConcurrentSessionsShareOneFunctionRun(ctx context.Context, t *testctx.T) {
	testSharedFunction(ctx, t, false)
}

// S2, with the first session ending while the function runs. Its module
// runtime stops with the session, so the run fails, and the second session
// runs the function itself: a second process starts after the first session
// began to close, and the second session gets the name of its own run. The
// engine counts one release of a call that waited, for the closed producer.
func (ModuleSuite) TestConcurrentSessionsRunTheFunctionAgainWhenTheProducerEnds(ctx context.Context, t *testctx.T) {
	testSharedFunction(ctx, t, true)
}

func testSharedFunction(ctx context.Context, t *testctx.T, producerEnds bool) {
	c := connect(ctx, t)
	image, err := core.NewQuery(c).Container().From(alpineImage).ImageRef(ctx)
	require.NoError(t, err)
	engine := newSharedCallEngine(ctx, t, c)

	volume := "shared-call-" + rand.Text()
	load := func(s *dagger.Client) {
		dir := t.TempDir()
		copyTestdataFixture(ctx, t, dir, "modules", "go", "shared-call")
		mod, err := core.NewQuery(s).ModuleSource(dir).AsModule().Sync(ctx)
		require.NoError(t, err)
		require.NoError(t, mod.Serve(ctx))
	}
	// The module namespaces its cache volumes, so the control session reads and
	// opens the volume through the module's own functions.
	control := engine.session(ctx, t)
	load(control)
	volumeFiles := func(file string) []string {
		res, err := testutil.QueryWithClient[struct{ Test struct{ Read string } }](control, t,
			`{test{read(volume: "`+volume+`", image: "`+image+`", file: "`+file+`", nonce: "`+rand.Text()+`")}}`, nil)
		require.NoError(t, err)
		return strings.Fields(res.Test.Read)
	}
	producer, waiter := engine.session(ctx, t), engine.session(ctx, t)
	load(producer)
	load(waiter)

	query := `{test{fn(volume: "` + volume + `", image: "` + image + `")}}`
	type result struct {
		Test struct{ Fn string }
	}
	type outcome struct {
		run string
		err error
	}
	outcomes := make([]outcome, 2)
	var wg sync.WaitGroup
	call := func(i int, s *dagger.Client) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := testutil.QueryWithClient[result](s, t, query, nil)
			outcomes[i].err = err
			if err == nil {
				outcomes[i].run = res.Test.Fn
			}
		}()
	}
	waitForStarts := func(n int) []string {
		var starts []string
		for deadline := time.Now().Add(3 * time.Minute); len(starts) < n; time.Sleep(time.Second) {
			require.True(t, time.Now().Before(deadline), "%d function runs started, want %d", len(starts), n)
			starts = volumeFiles("starts")
		}
		return starts
	}

	// The sessions' module loads and the function's own calls join runs of
	// other sessions too, so the test counts the joins from here on.
	joinsBefore := engine.sharedMetrics(ctx, t)["dagger_shared_call_joins_total"]
	call(0, producer)
	require.Len(t, waitForStarts(1), 1)
	call(1, waiter)
	engine.waitForForeignWaiter(ctx, t)
	require.Positive(t, engine.sharedMetrics(ctx, t)["dagger_shared_call_joins_total"]-joinsBefore, "the second session joined a run of the first")
	require.Len(t, volumeFiles("starts"), 1, "the second session started no process of its own")

	open := func() {
		_, err := testutil.QueryWithClient[struct{ Test struct{ Open string } }](control, t,
			`{test{open(volume: "`+volume+`", image: "`+image+`", nonce: "`+rand.Text()+`")}}`, nil)
		require.NoError(t, err)
	}
	if !producerEnds {
		open()
		wg.Wait()
		require.NoError(t, outcomes[0].err)
		require.NoError(t, outcomes[1].err)
		require.NotEmpty(t, outcomes[1].run)
		require.Equal(t, outcomes[0].run, outcomes[1].run, "both sessions got the one run's name")
		starts, ends := volumeFiles("starts"), volumeFiles("ends")
		require.Equal(t, []string{outcomes[0].run}, starts)
		require.Equal(t, []string{outcomes[0].run}, ends)
		require.Empty(t, releasesOf(engine.sharedMetrics(ctx, t)), "no call had to run itself")
		return
	}

	require.NoError(t, producer.Close())
	// The producer's runtime stops with its session, and the waiter runs the
	// function itself, in a process of its own.
	starts := waitForStarts(2)
	require.Len(t, starts, 2, "a second process started")
	open()
	wg.Wait()
	require.NoError(t, outcomes[1].err, "the waiting session always gets its result")
	require.Equal(t, starts[1], outcomes[1].run, "its result is the name of its own run, the one that started second")
	require.Equal(t, []string{starts[1]}, volumeFiles("ends"), "the first run was stopped before it ended, so only the second run ended")
	releases := releasesOf(engine.sharedMetrics(ctx, t))
	require.Equal(t, map[string]float64{"producer_closed": 1}, releases)
	require.Positive(t, engine.sharedMetrics(ctx, t)["dagger_shared_call_release_wait_seconds_total"], fmt.Sprintf("the release carries the wait: %v", releases))
}
