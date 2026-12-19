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

	marker := rand.Text()
	client := func(who string) *sdkcore.Container {
		return telemetrySplitClient(ctx, t, c, cli, engine, cloud).
			WithExec([]string{"apk", "add", "git"}).
			WithWorkdir("/work").
			WithExec([]string{"git", "init"}).
			WithDirectory("/work/mod", sharedCheckModule(c, marker)).
			WithWorkdir("/work/mod").
			WithEnvVariable("CLIENT", who)
	}
	check := func(who string) chan error {
		done := make(chan error, 1)
		go func() {
			_, err := client(who).
				WithExec([]string{"/bin/dagger", "--progress=plain", "check", "slow-check"}, sdkcore.ContainerWithExecOpts{DisableDaggerInDagger: true}).
				Sync(ctx)
			done <- err
		}()
		return done
	}
	records := func() []sharedCheckRecord {
		return readTelemetrySplitLines[sharedCheckRecord](ctx, t, cloud, "v1/logs.json.records")
	}
	printed := func(line string) int {
		n := 0
		for _, r := range records() {
			if strings.Contains(r.Body, marker+"-"+line) {
				n++
			}
		}
		return n
	}

	first := check("first")
	for deadline := time.Now().Add(6 * time.Minute); printed("start") == 0; time.Sleep(3 * time.Second) {
		require.True(t, time.Now().Before(deadline), "the first client's function never started")
	}
	second := check("second")
	require.NoError(t, <-first)
	require.NoError(t, <-second)

	// The engine publishes what its sessions emitted a moment after they end.
	var trees []sharedCheckTree
	var recs []sharedCheckRecord
	for deadline := time.Now().Add(45 * time.Second); ; time.Sleep(3 * time.Second) {
		trees = sharedCheckTrees(readTelemetrySplitLines[sharedCheckSpan](ctx, t, cloud, "v1/traces.json.spans"))
		recs = records()
		if len(trees) == 2 && printed("end") >= 2 || time.Now().After(deadline) {
			break
		}
	}
	require.Len(t, trees, 2, "Cloud received the check span of each client")

	var producer, waiter *sharedCheckTree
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

	// What the producer's session reports of its own calls of the check's run
	// hangs beneath its check span, under the name that the copy leaves out.
	reports := 0
	for _, s := range producer.spans {
		if s.ParentID == producer.check.SpanID && s.Name == core.CheckRunSpanName {
			reports++
		}
	}
	require.NotZero(t, reports, "the check span of the run holds the reports of its calls of %s", core.CheckRunSpanName)

	// The function's output is in both traces, beneath each one's own check span.
	for who, tr := range map[string]*sharedCheckTree{"producer": producer, "waiter": waiter} {
		for _, line := range []string{"start", "end"} {
			found := false
			for _, r := range recs {
				if _, ours := tr.spans[r.SpanID]; ours && strings.Contains(r.Body, marker+"-"+line) {
					found = true
					require.True(t, tr.beneathCheck(r.SpanID), "the %s's %q line is beneath its check span", who, line)
				}
			}
			require.True(t, found, "the %s's trace holds the %q line of the function", who, line)
		}
	}

	// The producer's function process ends its output streams on the check span.
	// The copy leaves those ends out: the waiter's span has streams of its own,
	// which it ends itself.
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

	// The waiter's copy hangs the function's requests directly on its own check
	// span, as real children, and holds none of the producer's own reports.
	direct := 0
	for _, s := range waiter.copies() {
		require.NotEqual(t, core.CheckRunSpanName, s.Name, "a report of the producer's own call of the check's run is not copied")
		if s.ParentID == waiter.check.SpanID {
			direct++
		}
	}
	require.NotZero(t, direct, "the copy hangs what the function made directly on the waiter's check span")
}
