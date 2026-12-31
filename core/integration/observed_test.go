package core

// These tests cover observed directories: ones a container can only mount, so
// that what an exec reads of them can be recorded.

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"

	"dagger.io/dagger"
	sdkcore "dagger.io/dagger/core"
)

type ObservedSuite struct{}

func TestObserved(t *testing.T) {
	testctx.New(t, Middleware()...).RunTests(ObservedSuite{})
}

// A read of an observed mount by anything but an exec's processes would be in
// no record, so it fails, before and after an exec.
func (ObservedSuite) TestOnlyAnExecReadsTheMount(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	query := sdkcore.NewQuery(c)
	src := query.Directory().
		WithNewFile("go.mod", "module m\n").
		WithNewFile("sub/file", "")
	mounted := query.Container().From(alpineImage).
		WithSymlink("/src/go.mod", "/link/go.mod").
		WithMountedObservedDirectory("/src/", src.Observed())
	executed := mounted.WithExec([]string{"sh", "-c", "cat /src/go.mod; echo written > /src/new"})

	out, err := executed.Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "module m\n", out)
	// What the exec wrote there is discarded.
	out, err = executed.WithExec([]string{"ls", "/src"}).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "go.mod\nsub\n", out)

	// A mount nested in an observed one is read as usual, however the path to
	// it is spelled.
	nested := mounted.WithMountedDirectory("/src/sub", query.Directory().WithNewFile("file", "nested"))
	out, err = nested.File("/src/./sub/file").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "nested", out)

	_, err = query.Container().From(alpineImage).WithMountedObservedDirectory("/", src.Observed()).Sync(ctx)
	requireErrOut(t, err, "cannot mount an observed directory at the container's root")

	const refused = "cannot retrieve path from an observed directory mount"
	for _, ctr := range []*sdkcore.Container{mounted, executed} {
		_, err := ctr.File("/src/go.mod").Contents(ctx)
		requireErrOut(t, err, refused)
		_, err = ctr.File("/etc/../src/go.mod").Contents(ctx)
		requireErrOut(t, err, refused)
		_, err = ctr.Directory("/src").Entries(ctx)
		requireErrOut(t, err, refused)
		_, err = ctr.Directory("/src/sub").Entries(ctx)
		requireErrOut(t, err, refused)
		_, err = ctr.Exists(ctx, "/src/go.mod")
		requireErrOut(t, err, refused)
		_, err = ctr.Stat(ctx, "/src/go.mod")
		requireErrOut(t, err, refused)
		_, err = ctr.WithNewFile("/src/other", "").Sync(ctx)
		requireErrOut(t, err, refused)
		_, err = ctr.WithoutFile("/src/go.mod").Sync(ctx)
		requireErrOut(t, err, refused)
		// Copying a link from outside the mount follows it into the mount.
		_, err = ctr.Directory("/link", sdkcore.ContainerDirectoryOpts{ResolveBrokenSymlinks: true}).Entries(ctx)
		requireErrOut(t, err, refused)
		// A service would hand what it reads to its clients.
		_, err = ctr.AsService(sdkcore.ContainerAsServiceOpts{Args: []string{"sleep", "60"}}).Start(ctx)
		requireErrOut(t, err, "a service cannot run with an observed directory mount")
	}
}

// An exec takes the result of an earlier one that differs from it only in its
// observed directories, when what that run read holds in them, and runs
// otherwise.
//
// The test relies on the record of four of its execs: first, second, through
// and after, which an exec that differs only in what the run did not read takes
// the result of. Where the engine reports one of them as observed incompletely
// it has no record, so the test starts again (see observationSink.settle).
func (ObservedSuite) TestExecReusedWhileWhatItReadHolds(ctx context.Context, t *testctx.T) {
	c, traces := connectWithTrace(ctx, t)
	sink := observationSinkOf(traces, c)
	query := sdkcore.NewQuery(c)
	src := query.Directory().
		WithNewFile("read", "one").
		WithNewFile("unread", "one").
		WithNewFile("stdin", "one").
		WithNewFile("listed/a", "").
		WithNewFile("other/a", "")
	// The output is random, so two equal outputs are one run's.
	const script = `cat /src/read; ls /src/listed; test -e /src/missing; cat; head -c 16 /dev/urandom | od -An -tx1; exit "$0"`
	sink.settle(ctx, t, func(a *observationAttempt) bool {
		base := query.Container().From(alpineImage).WithEnvVariable("ONCE", a.nonce)
		run := func(src *sdkcore.Directory, exit int) string {
			out, err := base.
				WithMountedObservedDirectory("/src", src.Observed()).
				WithExec([]string{"sh", "-c", script, strconv.Itoa(exit)}, sdkcore.ContainerWithExecOpts{
					RedirectStdin: "/src/stdin",
					Expect:        sdkcore.ReturnTypeAny,
				}).
				Stdout(ctx)
			require.NoError(t, err)
			return out
		}

		first := run(src, 0)
		if !a.complete() {
			return false
		}
		require.Equal(t, first, run(src.WithNewFile("unread", "two"), 0), "an unread file")
		require.Equal(t, first, run(src.WithNewFile("other/b", ""), 0), "a new name in a directory it didn't list")
		require.Equal(t, first, run(src.WithoutFile("unread"), 0), "an unread file gone")

		require.NotEqual(t, first, run(src.WithNewFile("stdin", "two"), 0), "its standard input")
		require.NotEqual(t, first, run(src.WithNewFile("listed/b", ""), 0), "a directory it listed")
		require.NotEqual(t, first, run(src.WithNewFile("missing", ""), 0), "a name it found missing")
		// A file written over keeps its mode, so it is removed first.
		require.NotEqual(t, first, run(src.WithoutFile("read").WithNewFile("read", "one", sdkcore.DirectoryWithNewFileOpts{Permissions: 0o755}), 0), "a read file's mode")
		a.skip()
		second := run(src.WithNewFile("read", "two"), 0)
		if !a.complete() {
			return false
		}
		require.NotEqual(t, first, second, "a read file")
		require.Equal(t, second, run(src.WithNewFile("read", "two").WithNewFile("unread", "two"), 0), "the newer run's result")

		// The mount follows a link on the way to the directory selected, and the
		// run reads where it leads.
		linked := func(read, unread string) *sdkcore.Directory {
			return query.Directory().
				WithNewFile("real/sub/read", read).
				WithNewFile("real/sub/unread", unread).
				WithNewFile("real/sub/stdin", "").
				WithNewFile("real/sub/listed/a", "").
				WithSymlink("real", "link").
				Directory("link/sub")
		}
		through := run(linked("one", "one"), 0)
		if !a.complete() {
			return false
		}
		require.Equal(t, through, run(linked("one", "two"), 0), "an unread file behind a link")
		require.Contains(t, run(linked("two", "one"), 0), "two", "a read file behind a link")

		// A run that failed is never taken.
		failed := run(src, 3)
		require.NotEqual(t, failed, run(src.WithNewFile("unread", "two"), 3))

		// While a service of the session runs, a run may be told what it didn't
		// read, so its result is not taken for another, and neither is that of a
		// run from before it.
		quiet := src.WithNewFile("stdin", "quiet")
		before := run(quiet, 0)
		listening, err := query.Container().From(alpineImage).
			WithEnvVariable("ONCE", rand.Text()).
			WithExposedPort(8080).
			AsService(sdkcore.ContainerAsServiceOpts{Args: []string{"sh", "-c", "while true; do nc -l -p 8080 </dev/null; done"}}).
			Start(ctx)
		require.NoError(t, err)
		require.NotEqual(t, before, run(quiet.WithNewFile("unread", "two"), 0), "a run from before the service")
		third := src.WithNewFile("stdin", "three")
		beside := run(third, 0)
		require.NotEqual(t, beside, run(third.WithNewFile("unread", "two"), 0), "beside a service")

		_, err = listening.Stop(ctx, sdkcore.ServiceStopOpts{Kill: true})
		require.NoError(t, err)
		fourth := src.WithNewFile("stdin", "four")
		a.skip()
		after := run(fourth, 0)
		if !a.complete() {
			return false
		}
		require.Equal(t, after, run(fourth.WithNewFile("unread", "two"), 0), "once the service is gone")
		return true
	})
}

// What a nested session reads of the mount, the exec's own processes read for
// it, so it is recorded like any other read.
func (ObservedSuite) TestNestedSessionReadsAreRecorded(ctx context.Context, t *testctx.T) {
	c, traces := connectWithTrace(ctx, t)
	sink := observationSinkOf(traces, c)
	src := sdkcore.NewQuery(c).Directory().
		WithNewFile("read", "one").
		WithNewFile("unread", "one")
	sink.settle(ctx, t, func(a *observationAttempt) bool {
		base := daggerCliBase(t, c).WithEnvVariable("ONCE", a.nonce)
		run := func(src *sdkcore.Directory) string {
			out, err := base.
				WithMountedObservedDirectory("/src", src.Observed()).
				WithExec([]string{"sh", "-c", `dagger query; head -c 16 /dev/urandom | od -An -tx1`}, sdkcore.ContainerWithExecOpts{
					Stdin: `{host{file(path:"/src/read"){contents}}}`,
				}).
				Stdout(ctx)
			require.NoError(t, err)
			return out
		}

		first := run(src)
		if !a.complete() {
			return false
		}
		require.Contains(t, first, "one")
		require.Equal(t, first, run(src.WithNewFile("unread", "two")))
		require.Contains(t, run(src.WithNewFile("read", "two")), "two")
		return true
	})
}

// askerModule is a Dang module whose function runs an exec over an observed
// directory.
const askerModule = `type Asker {
  ask(source: Directory!, image: String!, script: String!): String! {
    container.from(address: image).withMountedObservedDirectory(path: "/src", source: source.observed).withExec(args: ["sh", "-c", script], experimentalPrivilegedNesting: true).stdout
  }
}
`

// askingScript reads a file of the observed directory at /src, and prints the
// answer to a question that a Dagger client in the exec asks the user.
const askingScript = `set -e
cat /src/read
auth=$(printf '%s:' "$DAGGER_SESSION_TOKEN" | base64 | tr -d '\n')
wget -qO- --header "Authorization: Basic $auth" --header 'Content-Type: application/json' \
	--post-data '{"query": "{ prompt(message: \"Which one?\") { string } }"}' "http://127.0.0.1:$DAGGER_SESSION_PORT/query"
`

// A Dagger client in an exec of a module may ask the user a question
// (Query.prompt), and what the exec then does may depend on the answer. No
// record holds that, as it holds no read of the mount, so an exec that was
// answered a question is taken for no other run: another one that differs from
// it only in a file it didn't read asks again, and gets its own answer.
func (ObservedSuite) TestExecAnsweredAPromptIsNotReused(ctx context.Context, t *testctx.T) {
	script := "# " + rand.Text() + "\n" + askingScript
	// Each run is a session of its own, whose owner answers over its queue.
	run := func(unread, answer string) (stdout string, asked int) {
		queue := startQueueSession(ctx, t, t.TempDir())
		c := connect(ctx, t, dagger.WithConn(queue))
		query := sdkcore.NewQuery(c)
		require.NoError(t, query.Directory().
			WithNewFile("dagger.json", `{"name":"asker","sdk":"dang","engineVersion":"v1.0.2"}`).
			WithNewFile("main.dang", askerModule).
			AsModule().Serve(ctx))
		source, err := query.Directory().
			WithNewFile("read", "one").
			WithNewFile("unread", unread).
			ID(ctx)
		require.NoError(t, err)

		// The wait for the query is bounded as the wait for a question is
		// (queueSession.awaitPrompt), and a failure of it cancels the query and
		// waits for it to return.
		waitCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		done := make(chan struct{})
		var response struct{ Asker struct{ Ask string } }
		var asking error
		go func() {
			defer close(done)
			asking = c.Do(waitCtx, &dagger.Request{
				Query:     `query($source: ID!, $image: String!, $script: String!) { asker { ask(source: $source, image: $image, script: $script) } }`,
				Variables: map[string]any{"source": source, "image": alpineImage, "script": script},
			}, &dagger.Response{Data: &response})
		}()
		asked, err = queue.answerStringsUntil(waitCtx, done, answer)
		if err != nil {
			cancel()
			<-done
			require.NoError(t, err)
		}
		require.NoError(t, asking)
		return response.Asker.Ask, asked
	}

	first, asked := run("one", "first")
	require.Contains(t, first, "first")
	require.Equal(t, 1, asked, "the first run asks once")

	second, asked := run("two", "second")
	require.Contains(t, second, "second", "an unread file changed: the answer is the second session's")
	require.NotContains(t, second, "first")
	require.Equal(t, 1, asked, "the second run asks once")
}

// answerStringsUntil answers the questions of the session for a text, with
// each of answers in turn, as they are queued, until done is closed. It
// returns how many it answered, and fails on a question of another kind, on
// one more than answers has, and when ctx ends first.
func (s *queueSession) answerStringsUntil(ctx context.Context, done <-chan struct{}, answers ...string) (int, error) {
	answered := map[any]bool{}
	call := func(method, path, body string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, "http://"+s.Host()+path, strings.NewReader(body))
		if err != nil {
			return nil, err
		}
		return s.Do(req)
	}
	for {
		select {
		case <-done:
			return len(answered), nil
		case <-ctx.Done():
			return len(answered), fmt.Errorf("the query did not return: %w", context.Cause(ctx))
		case <-time.After(100 * time.Millisecond):
		}
		resp, err := call(http.MethodGet, "/v1/prompts", "")
		if err != nil {
			return len(answered), err
		}
		var queued struct {
			Prompts []map[string]any `json:"prompts"`
		}
		err = json.NewDecoder(resp.Body).Decode(&queued)
		resp.Body.Close()
		if err != nil {
			return len(answered), err
		}
		for _, p := range queued.Prompts {
			if answered[p["id"]] {
				continue
			}
			if p["type"] != "string" {
				return len(answered), fmt.Errorf("asked a question of kind %v: %v", p["type"], p["message"])
			}
			if len(answered) == len(answers) {
				return len(answered), fmt.Errorf("asked again: %v", p["message"])
			}
			answer, err := json.Marshal(answers[len(answered)])
			if err != nil {
				return len(answered), err
			}
			resp, err := call(http.MethodPost, fmt.Sprintf("/v1/prompts/%s", p["id"]), `{"string":`+string(answer)+`}`)
			if err != nil {
				return len(answered), err
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent {
				return len(answered), fmt.Errorf("answering %v: status %d", p["message"], resp.StatusCode)
			}
			answered[p["id"]] = true
		}
	}
}

// A nested CLI in an exec of a module asks its own console what to do with the
// untracked files of a workspace checkpoint (see
// WorkspaceSuite.TestNestedCLISnapshotApprovalUnderModule), and the answer
// decides what the exec prints. That question is not remembered, but it is
// asked of the user all the same, so the exec is taken for no other run: one
// that differs from it only in a file it didn't read runs again.
func (ObservedSuite) TestExecAnsweredACheckpointIsNotReused(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	query := sdkcore.NewQuery(c)
	ctr, err := nestedCLISnapshotApproval(ctx, t, c).ID(ctx)
	require.NoError(t, err)
	require.NoError(t, query.Directory().
		WithNewFile("dagger.json", `{"name":"runner","engineVersion":"latest","sdk":{"source":"dang"}}`).
		WithNewFile("main.dang", `
type Runner {
  pub run(ctr: Container!, source: Directory!): String! {
    ctr.withMountedObservedDirectory(path: "/src", source: source.observed).withExec(["sh", "-ec", "cat /src/read; python3 /drive-console.py; head -c 16 /dev/urandom | od -An -tx1"], experimentalPrivilegedNesting: true).stdout
  }
}
`).
		AsModule().Serve(ctx))

	// The output ends with random bytes, so two equal outputs are one run's. The
	// exec stops at the first command that fails: the bytes are no sign that the
	// console driver succeeded.
	run := func(unread string) string {
		t.Helper()
		source, err := query.Directory().
			WithNewFile("read", "one").
			WithNewFile("unread", unread).
			ID(ctx)
		require.NoError(t, err)
		var res struct{ Runner struct{ Run string } }
		require.NoError(t, c.Do(ctx, &dagger.Request{
			Query:     `query($ctr: ID!, $source: ID!) { runner { run(ctr: $ctr, source: $source) } }`,
			Variables: map[string]any{"ctr": ctr, "source": source},
		}, &dagger.Response{Data: &res}))
		require.Contains(t, res.Runner.Run, `"contents": "approved"`)
		return res.Runner.Run
	}
	first := run("one")
	require.NotEqual(t, first, run("two"), "an unread file changed, and the exec was answered a question")
}

// preemptWord is a format of one argument, the path of a kernel command line.
// It prints the value of the last preempt= word of the line, and nothing else
// of it, which holds words that nobody asked for. Any whitespace separates the
// words, as the kernel reads the line.
const preemptWord = `tr -s '[:space:]' '\n' <%s | sed -n 's/^preempt=//p' | tail -n 1`

// The tracer that records an exec's reads skips events on a kernel that
// preempts tasks inside kernel code (see engine/ebpf/readtracer), so a failure
// of this suite that comes from the machine is read against the kernel it ran
// on. This test runs an exec that prints the kernel's release and build, the
// preempt= parameter of its command line, and the mode in force, which only
// debugfs shows and which the exec mounts for that. The output of an exec is
// in the trace of the run, which the log of a passing test is not, and a
// container shares its host's kernel.
func (ObservedSuite) TestKernelPreemptionIsInTheTrace(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	// Only the value is printed, though other words follow it, separated by a
	// tab or a space.
	out, err := sdkcore.NewQuery(c).Container().From(alpineImage).
		WithNewFile("/cmdline", "ro preempt=voluntary\tsecond=marker preempt=full\tthird=marker\n").
		WithExec([]string{"sh", "-c", fmt.Sprintf(preemptWord, "/cmdline")}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "full\n", out)

	script := `echo "kernel: $(uname -rv)"
echo "preempt parameter: $(` + fmt.Sprintf(preemptWord, "/proc/cmdline") + `)"
mount -t debugfs none /sys/kernel/debug 2>/dev/null
if [ -r /sys/kernel/debug/sched/preempt ]; then
  echo "preempt in force: $(cat /sys/kernel/debug/sched/preempt)"
else
  echo "preempt in force: unavailable"
fi`
	out, err = sdkcore.NewQuery(c).Container().From(alpineImage).
		WithEnvVariable("ONCE", rand.Text()).
		WithExec([]string{"sh", "-c", script}, sdkcore.ContainerWithExecOpts{InsecureRootCapabilities: true}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Regexp(t, `(?m)^kernel: \S`, out)
	require.Contains(t, out, "\npreempt parameter:")
	require.Contains(t, out, "\npreempt in force:")
}
