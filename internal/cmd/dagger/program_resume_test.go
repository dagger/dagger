package daggercmd

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql/idtui"
)

const testResumeToken = "dummy-token-replace-me"

func TestTakeResumeToken(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  string
	}{
		{"", ""},
		{testResumeToken, testResumeToken},
		{strings.Repeat("A", 64), strings.Repeat("A", 64)},
		{"too-short", ""},
		{strings.Repeat("A", 65), ""},
		{"dummy-token-replace-me;rm -rf", ""},
	} {
		env := map[string]string{resumeTokenEnv: tc.value, "OTHER": "kept"}
		got := takeResumeToken(
			func(k string) string { return env[k] },
			func(k string) error { delete(env, k); return nil })
		require.Equal(t, tc.want, got, "token %q", tc.value)
		_, present := env[resumeTokenEnv]
		require.False(t, present, "the token is unset whether or not it is used")
		require.Equal(t, "kept", env["OTHER"])
	}
}

// TestTakeResumeTokenHidesItFromChildren: once taken, nothing the CLI
// starts inherits the token.
func TestTakeResumeTokenHidesItFromChildren(t *testing.T) {
	t.Setenv(resumeTokenEnv, testResumeToken)
	require.Equal(t, testResumeToken, takeResumeToken(os.Getenv, os.Unsetenv))
	_, present := os.LookupEnv(resumeTokenEnv)
	require.False(t, present)
	for _, kv := range os.Environ() {
		require.NotContains(t, kv, testResumeToken)
	}
	if _, err := exec.LookPath("env"); err == nil {
		out, err := exec.Command("env").Output()
		require.NoError(t, err)
		require.NotContains(t, string(out), testResumeToken)
	}
}

func TestResumeExecutable(t *testing.T) {
	dir := t.TempDir()
	self := filepath.Join(dir, "dagger")
	other := filepath.Join(dir, "other-dagger")
	link := filepath.Join(dir, "link-to-dagger")
	require.NoError(t, os.WriteFile(self, []byte("self"), 0o755))
	require.NoError(t, os.WriteFile(other, []byte("other"), 0o755))
	require.NoError(t, os.Symlink(self, link))

	executable := func(path string, err error) func() (string, error) {
		return func() (string, error) { return path, err }
	}
	lookPath := func(path string, err error) func(string) (string, error) {
		return func(name string) (string, error) {
			require.Equal(t, "dagger", name)
			return path, err
		}
	}

	require.Equal(t, "dagger", resumeExecutable(executable(self, nil), lookPath(self, nil), os.Stat),
		"PATH finds this dagger: the bare name survives upgrades that move it")
	require.Equal(t, "dagger", resumeExecutable(executable(self, nil), lookPath(link, nil), os.Stat),
		"a symlink to this dagger is this dagger")
	require.Equal(t, self, resumeExecutable(executable(self, nil), lookPath(other, nil), os.Stat),
		"PATH finds another dagger: name this one")
	require.Equal(t, self, resumeExecutable(executable(self, nil), lookPath("", exec.ErrNotFound), os.Stat))
	require.Equal(t, self, resumeExecutable(executable(self, nil), lookPath(filepath.Join(dir, "missing"), nil), os.Stat))
	require.Empty(t, resumeExecutable(executable("", errors.New("no")), lookPath(self, nil), os.Stat))
}

func TestResumeArgv(t *testing.T) {
	const traceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	require.Equal(t, []string{"dagger", "agent", "--resume=" + traceID}, resumeArgv("dagger", traceID))
	require.Equal(t, []string{"/opt/dagger/bin/dagger", "agent", "--resume=" + traceID}, resumeArgv("/opt/dagger/bin/dagger", traceID))

	// The command parses back to a resume of exactly that trace, through the
	// flag's own definition (a bare -r takes no value, so -r <id> would
	// leave the ID positional).
	parse := func(args ...string) (agentResumeFlag, []string) {
		fs := pflag.NewFlagSet("agent", pflag.ContinueOnError)
		var resume agentResumeFlag
		fs.VarP(&resume, "resume", "r", "")
		fs.Lookup("resume").NoOptDefVal = agentCmd.Flags().Lookup("resume").NoOptDefVal
		require.NoError(t, fs.Parse(args))
		return resume, fs.Args()
	}
	resume, positional := parse(resumeArgv("dagger", traceID)[2:]...)
	require.Equal(t, agentResumeFlag(traceID), resume)
	require.Empty(t, positional)
	resume, positional = parse("-r", traceID)
	require.Equal(t, agentResumeList, resume, "the quirk --resume= avoids")
	require.Equal(t, []string{traceID}, positional)

	resolved, list, rest, err := resolveResumeFlags(agentResumeFlag(traceID), true, "", false, nil)
	require.NoError(t, err)
	require.Equal(t, traceID, resolved)
	require.False(t, list)
	require.Empty(t, rest)
}

// fakeResumer records what a resumeReporter asks the frontend to report.
type fakeResumer struct {
	idtui.Frontend
	mu       sync.Mutex
	reported []idtui.ProgramResume
	clears   int
}

func (f *fakeResumer) ReportProgramResume(cmd idtui.ProgramResume) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reported = append(f.reported, cmd)
}

func (f *fakeResumer) ClearProgramResume() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clears++
}

func (f *fakeResumer) snapshot() ([]idtui.ProgramResume, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]idtui.ProgramResume(nil), f.reported...), f.clears
}

func TestResumeReporter(t *testing.T) {
	target := &fakeResumer{}
	var mu sync.Mutex
	servable := map[string]bool{"trace-a": true}
	var checks []string
	r := &resumeReporter{
		target:     target,
		token:      testResumeToken,
		executable: "dagger",
		cwd:        "/home/user/src/project",
		servable: func(_ context.Context, traceID string) bool {
			mu.Lock()
			defer mu.Unlock()
			checks = append(checks, traceID)
			return servable[traceID]
		},
	}
	awaitReports := func(n int) []idtui.ProgramResume {
		t.Helper()
		var got []idtui.ProgramResume
		require.Eventually(t, func() bool {
			got, _ = target.snapshot()
			return len(got) == n
		}, 5*time.Second, time.Millisecond)
		return got
	}

	r.resumable(t.Context(), "trace-a")
	got := awaitReports(1)
	require.Equal(t, idtui.ProgramResume{
		Token: testResumeToken,
		Argv:  []string{"dagger", "agent", "--resume=trace-a"},
		Cwd:   "/home/user/src/project",
	}, got[0])

	// Asking again about the same trace is free: no engine round trip.
	r.resumable(t.Context(), "trace-a")
	mu.Lock()
	require.Equal(t, []string{"trace-a"}, checks)
	mu.Unlock()

	// A trace nothing can serve yet is not reported, but asked about again
	// next time, until it can be.
	r.resumable(t.Context(), "trace-b-later")
	require.Eventually(t, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.asked == ""
	}, 5*time.Second, time.Millisecond)
	mu.Lock()
	servable["trace-b-later"] = true
	mu.Unlock()
	r.resumable(t.Context(), "trace-b-later")
	got = awaitReports(2)
	require.Equal(t, "--resume=trace-b-later", got[1].Argv[2])
	mu.Lock()
	require.Equal(t, []string{"trace-a", "trace-b-later", "trace-b-later"}, checks)
	mu.Unlock()

	// Only a deliberate exit withdraws it.
	r.exited(false)
	_, clears := target.snapshot()
	require.Zero(t, clears, "SIGHUP, SIGTERM, a lost terminal: the record is what brings the session back")
	r.exited(true)
	_, clears = target.snapshot()
	require.Equal(t, 1, clears)

	// Nothing is reported after the user left.
	r.resumable(t.Context(), "trace-c")
	time.Sleep(10 * time.Millisecond)
	got, _ = target.snapshot()
	require.Len(t, got, 2)

	// A nil reporter (nothing to report to) is inert.
	var none *resumeReporter
	none.resumable(t.Context(), "trace-a")
	none.exited(true)
}

func TestNewResumeReporterGating(t *testing.T) {
	saveEngine, saveCloud, saveCloudEnv := engineFlag, cloudFlag, cloudEngineEnvSet
	t.Cleanup(func() { engineFlag, cloudFlag, cloudEngineEnvSet = saveEngine, saveCloud, saveCloudEnv })
	engineFlag, cloudFlag, cloudEngineEnvSet = "", false, false
	t.Setenv(engineEnv, "")
	t.Setenv(RunnerHostEnv, "")
	servable := func(context.Context, string) bool { return true }
	ctx := t.Context()

	require.Nil(t, newResumeReporter(ctx, &fakeResumer{}, "", servable), "no token")
	require.Nil(t, newResumeReporter(ctx, &idtui.FrontendMock{}, testResumeToken, servable),
		"a frontend that cannot report")

	r := newResumeReporter(ctx, &fakeResumer{}, testResumeToken, servable)
	require.NotNil(t, r)
	cwd, err := os.Getwd()
	require.NoError(t, err)
	require.Equal(t, cwd, r.cwd)
	require.NotEmpty(t, r.executable)

	// An engine picked for this run alone may not be the one a fresh shell
	// reaches; without Cloud to fall back on, nothing could resume.
	t.Setenv(RunnerHostEnv, "tcp://127.0.0.1:1234")
	require.Nil(t, newResumeReporter(ctx, &fakeResumer{}, testResumeToken, servable))
	t.Setenv(RunnerHostEnv, "")
	engineFlag = "tcp://127.0.0.1:1234"
	require.Nil(t, newResumeReporter(ctx, &fakeResumer{}, testResumeToken, servable))
}

// TestExitCommandIsDeliberate: exit and /exit mark the session as left on
// purpose, which is what withdraws its resume command.
func TestExitCommandIsDeliberate(t *testing.T) {
	for _, line := range []string{"exit", "/exit"} {
		cancelled := false
		h := &shellCallHandler{mode: modePrompt, cancel: func() { cancelled = true }}
		require.NoError(t, h.HandlePrompt(t.Context(), idtui.PromptInput{Text: line}))
		require.True(t, cancelled)
		require.True(t, h.exitRequested.Load(), line)
	}
	h := &shellCallHandler{mode: modePrompt, cancel: func() {}}
	require.False(t, exitedDeliberately(t.Context(), h))
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(idtui.ErrInterrupted)
	require.False(t, exitedDeliberately(ctx, h), "Ctrl+C is not leaving")
	// The run's context, with the command's own beneath it.
	ctx, cancel = context.WithCancelCause(t.Context())
	child, stop := context.WithCancel(ctx)
	defer stop()
	cancel(idtui.ErrShellExited)
	require.True(t, exitedDeliberately(child, h), "Ctrl+D on an empty prompt ends the run with ErrShellExited")

	ran := 0
	h.afterPrompt = func() { ran++ }
	require.NoError(t, h.HandlePrompt(t.Context(), idtui.PromptInput{}))
	require.False(t, h.exitRequested.Load())
	require.Equal(t, 1, ran, "after each handled prompt")
}
