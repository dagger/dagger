package core

// A session that joins the run of a check in another session shows the run's
// telemetry beneath its own check span. A check function's output hangs beneath
// the check's span, not beneath the call that runs the function, so the copy of
// the run follows the check's span as well as the call's.

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"
	"time"

	"dagger.io/dagger"
	sdkcore "dagger.io/dagger/core"

	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/engine/telemetryattrs"
)

// sharedCheckBodySeconds is how long the check's function runs. The second
// client has to reach the run while it goes on, which takes a few seconds after
// the first client's output shows.
const sharedCheckBodySeconds = 30

// sharedCheckModule is a module with one check, whose function prints a line,
// waits, and prints another.
func sharedCheckModule(c *dagger.Client, marker string) *sdkcore.Directory {
	return sdkcore.NewQuery(c).Host().Directory("./testdata/checks/hello-with-checks", sdkcore.HostDirectoryOpts{
		Include: []string{"dagger.json", "go.mod", "go.sum"},
	}).WithNewFile("main.go", fmt.Sprintf(`// A module with one slow check
package main

import "context"

type HelloWithChecks struct{}

// A check that prints a line, waits, and prints another
// +check
func (m *HelloWithChecks) SlowCheck(ctx context.Context) error {
	_, err := dag.Container().From(%[1]q).WithExec([]string{"sh", "-c", "echo %[2]s-start; sleep %[3]d; echo %[2]s-end"}).Sync(ctx)
	return err
}
`, alpineImage, marker, sharedCheckBodySeconds))
}

type sharedCheckSpan struct {
	TraceID  string            `json:"traceID"`
	SpanID   string            `json:"spanID"`
	ParentID string            `json:"parentID"`
	Name     string            `json:"name"`
	Attrs    map[string]string `json:"attrs"`
}

type sharedCheckRecord struct {
	Body    string `json:"body"`
	TraceID string `json:"traceID"`
	SpanID  string `json:"spanID"`
	EOF     bool   `json:"eof"`
}

// sharedCheckTree is the spans that Cloud received of one client's run of the
// check: those beneath its root, which the client's own session emitted, and
// those that its session copied from another's.
type sharedCheckTree struct {
	root  sharedCheckSpan
	check sharedCheckSpan
	spans map[string]sharedCheckSpan
}

// copies are the spans of the tree that copy those of another session's run.
func (tr sharedCheckTree) copies() []sharedCheckSpan {
	var copies []sharedCheckSpan
	for _, s := range tr.spans {
		if s.Attrs[telemetryattrs.TelemetryCopyOfAttr] != "" {
			copies = append(copies, s)
		}
	}
	return copies
}

// beneathCheck reports whether the span is beneath the tree's check span.
func (tr sharedCheckTree) beneathCheck(spanID string) bool {
	for id, steps := spanID, 0; id != "" && steps < 1000; steps++ {
		s, ok := tr.spans[id]
		if !ok {
			return false
		}
		if s.ParentID == tr.check.SpanID {
			return true
		}
		id = s.ParentID
	}
	return false
}

// holds reports whether the log records hold a line with text that is of a span
// beneath the tree's check span.
func (tr sharedCheckTree) holds(recs []sharedCheckRecord, text string) bool {
	for _, r := range recs {
		if _, ours := tr.spans[r.SpanID]; ours && strings.Contains(r.Body, text) && tr.beneathCheck(r.SpanID) {
			return true
		}
	}
	return false
}

// sharedCheckTrees groups the spans that Cloud received by the root they hang
// beneath, and keeps the trees of the `dagger check` of the slow check, with
// the check span of each. A client's root span is not told by its trace: the
// clients may run in one trace, and their roots may have a parent that Cloud
// never received.
func sharedCheckTrees(spans []sharedCheckSpan) []sharedCheckTree {
	byID := map[string]sharedCheckSpan{}
	for _, s := range spans {
		byID[s.SpanID] = s
	}
	rootOf := func(id string) string {
		for steps := 0; steps < 1000; steps++ {
			parent, ok := byID[byID[id].ParentID]
			if !ok {
				return id
			}
			id = parent.SpanID
		}
		return id
	}
	trees := map[string]*sharedCheckTree{}
	for id, s := range byID {
		root := byID[rootOf(id)]
		if !strings.Contains(root.Name, "check slow-check") {
			continue
		}
		tr := trees[root.SpanID]
		if tr == nil {
			tr = &sharedCheckTree{root: root, spans: map[string]sharedCheckSpan{}}
			trees[root.SpanID] = tr
		}
		tr.spans[id] = s
		if s.Name == "HelloWithChecks.slowCheck" {
			tr.check = s
		}
	}
	var out []sharedCheckTree
	for _, tr := range trees {
		if tr.check.SpanID != "" {
			out = append(out, *tr)
		}
	}
	return out
}

// sharedCheckRun is one run of the test: two clients that run the slow check on
// one engine, and the Cloud that receives what their sessions emit.
type sharedCheckRun struct {
	ctx    context.Context
	t      *testctx.T
	cloud  telemetrySplitCloud
	marker string
}

func (r sharedCheckRun) records() []sharedCheckRecord {
	return readTelemetrySplitLines[sharedCheckRecord](r.ctx, r.t, r.cloud, "v1/logs.json.records")
}

// check runs the slow check in the client's container, and sends the error that
// ends it, or nil, on the channel it returns.
func (r sharedCheckRun) check(ctr *sdkcore.Container) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, err := ctr.
			WithExec([]string{"/bin/dagger", "--progress=plain", "check", "slow-check"}, sdkcore.ContainerWithExecOpts{DisableDaggerInDagger: true}).
			Sync(r.ctx)
		done <- err
	}()
	return done
}

// ended waits for the check that done reports on to end, and returns its error.
func (r sharedCheckRun) ended(who string, done <-chan error) error {
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Minute):
		r.t.Fatalf("the %s client's check did not end", who)
		return nil
	}
}

// printed reports whether Cloud holds the function's first line.
func (r sharedCheckRun) printed() bool {
	for _, rec := range r.records() {
		if strings.Contains(rec.Body, r.marker+"-start") {
			return true
		}
	}
	return false
}

// runClients starts the first client's check, starts the second client's once
// the first's function has printed, so that the second reaches the run while it
// goes on, and waits for both to end.
func (r sharedCheckRun) runClients(firstClient, secondClient *sdkcore.Container) {
	first := r.check(firstClient)
	for deadline := time.Now().Add(6 * time.Minute); !r.printed(); {
		require.True(r.t, time.Now().Before(deadline), "the first client's function never printed")
		select {
		case err := <-first:
			r.t.Fatalf("the first client's check ended before its function printed: %v", err)
		case <-time.After(3 * time.Second):
		}
	}
	second := r.check(secondClient)
	require.NoError(r.t, r.ended("first", first))
	require.NoError(r.t, r.ended("second", second))
}

// snapshot reads what Cloud received. The engine publishes what its sessions
// emitted a moment after they end, so it reads until each client's trace holds
// both lines of the function beneath its check span, and returns the one
// snapshot that holds them.
func (r sharedCheckRun) snapshot() ([]sharedCheckTree, []sharedCheckRecord) {
	var trees []sharedCheckTree
	var recs []sharedCheckRecord
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(3 * time.Second) {
		trees = sharedCheckTrees(readTelemetrySplitLines[sharedCheckSpan](r.ctx, r.t, r.cloud, "v1/traces.json.spans"))
		recs = r.records()
		complete := len(trees) == 2
		for i := range trees {
			complete = complete && trees[i].holds(recs, r.marker+"-start") && trees[i].holds(recs, r.marker+"-end")
		}
		if complete || time.Now().After(deadline) {
			return trees, recs
		}
	}
}

// producerAndWaiter tells the client that ran the check from the one that
// copied the other's run.
func producerAndWaiter(t *testctx.T, trees []sharedCheckTree) (producer, waiter *sharedCheckTree) {
	require.Len(t, trees, 2, "Cloud received the check span of each client")
	for i := range trees {
		if len(trees[i].copies()) > 0 {
			require.Nil(t, waiter, "one client copied the other's run")
			waiter = &trees[i]
		} else {
			require.Nil(t, producer, "one client ran the check")
			producer = &trees[i]
		}
	}
	require.NotNil(t, waiter, "the second client did not copy the first's run: it did not join it")
	require.NotNil(t, producer)
	return producer, waiter
}

// requireReportsOfTheRun checks that what the producer's session reports of its
// own calls of the check's run hangs beneath its check span, under the name
// that the copy leaves out.
func requireReportsOfTheRun(t *testctx.T, producer *sharedCheckTree) {
	reports := 0
	for _, s := range producer.spans {
		if s.ParentID == producer.check.SpanID && s.Name == core.CheckRunSpanName {
			reports++
		}
	}
	require.NotZero(t, reports, "the check span of the run holds the reports of its calls of %s", core.CheckRunSpanName)
}

// requireOutputBeneathEachCheck checks that the function's output is in both
// traces, beneath each one's own check span.
func requireOutputBeneathEachCheck(t *testctx.T, marker string, recs []sharedCheckRecord, producer, waiter *sharedCheckTree) {
	for who, tr := range map[string]*sharedCheckTree{"producer": producer, "waiter": waiter} {
		for _, line := range []string{"start", "end"} {
			require.True(t, tr.holds(recs, marker+"-"+line), "the %s's trace holds the %q line of the function beneath its check span", who, line)
		}
	}
}

// requireOnlyTheProducerEndsTheOutput checks that the producer's function
// process ends its output streams on the check span, and that the copy leaves
// those ends out: the waiter's span has streams of its own, which it ends itself.
func requireOnlyTheProducerEndsTheOutput(t *testctx.T, recs []sharedCheckRecord, producer, waiter *sharedCheckTree) {
	ends := func(tr *sharedCheckTree) int {
		n := 0
		for _, r := range recs {
			if r.EOF && r.SpanID == tr.check.SpanID {
				n++
			}
		}
		return n
	}
	require.NotZero(t, ends(producer), "the producer's function ends its output on the check span")
	require.Zero(t, ends(waiter), "the end of the producer's output is not the end of the waiter's")
}

// requireCopyHangsOnTheCheck checks that the waiter's copy hangs the function's
// requests directly on its own check span, as real children, and holds none of
// the producer's own reports.
func requireCopyHangsOnTheCheck(t *testctx.T, waiter *sharedCheckTree) {
	direct := 0
	for _, s := range waiter.copies() {
		require.NotEqual(t, core.CheckRunSpanName, s.Name, "a report of the producer's own call of the check's run is not copied")
		if s.ParentID == waiter.check.SpanID {
			direct++
		}
	}
	require.NotZero(t, direct, "the copy hangs what the function made directly on the waiter's check span")
}

// requireWaiterJoined checks that the waiter joined the producer's run: its own
// call of the function says so, and holds a span that says it waited on another
// session.
func requireWaiterJoined(t *testctx.T, waiter *sharedCheckTree) {
	var call sharedCheckSpan
	for _, s := range waiter.spans {
		if s.Name == "HelloWithChecks.__check_slowCheck" && s.Attrs[telemetryattrs.TelemetryCopyOfAttr] == "" {
			call = s
		}
	}
	require.NotEmpty(t, call.SpanID, "the waiter's trace holds its own call of the function")
	require.Equal(t, telemetryattrs.CacheOutcomeJoined, call.Attrs[telemetryattrs.CacheOutcomeAttr], "the waiter's call joined the run")
	waits := 0
	for _, s := range waiter.spans {
		if s.ParentID == call.SpanID && s.Name == "waiting on another session" {
			waits++
		}
	}
	require.NotZero(t, waits, "the waiter's call holds a span that says it waited on another session")
}

// TestSharedCheckBodyOutputReachesTheSessionThatJoinsIt has two clients run the
// same slow check on one engine, the second while the first's function runs.
// The second shares the first's run. Its trace holds the function's output
// beneath its own check span, as copies, and none of the first session's own
// reports of the check's run.
func (ClientSuite) TestSharedCheckBodyOutputReachesTheSessionThatJoinsIt(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	cli := daggerCliFile(t, c)
	cloud := newTelemetrySplitCloud(t, c)
	engine, err := devEngineContainerAsService(telemetrySplitEngine(c, devEngineContainer(c), cloud)).Start(ctx)
	require.NoError(t, err)

	run := sharedCheckRun{ctx: ctx, t: t, cloud: cloud, marker: rand.Text()}
	// The containers of the clients are built here, on the test goroutine: building
	// one can fail the test, which only this goroutine may do.
	client := func(who string) *sdkcore.Container {
		return telemetrySplitClient(ctx, t, c, cli, engine, cloud).
			WithExec([]string{"apk", "add", "git"}).
			WithWorkdir("/work").
			WithExec([]string{"git", "init"}).
			WithDirectory("/work/mod", sharedCheckModule(c, run.marker)).
			WithWorkdir("/work/mod").
			WithEnvVariable("CLIENT", who)
	}
	run.runClients(client("first"), client("second"))

	trees, recs := run.snapshot()
	producer, waiter := producerAndWaiter(t, trees)
	requireReportsOfTheRun(t, producer)
	requireOutputBeneathEachCheck(t, run.marker, recs, producer, waiter)
	requireOnlyTheProducerEndsTheOutput(t, recs, producer, waiter)
	requireCopyHangsOnTheCheck(t, waiter)
	requireWaiterJoined(t, waiter)
}
