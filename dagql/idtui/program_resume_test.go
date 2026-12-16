package idtui

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql/dagui"
)

// specResumeToken is the token of the spec's worked examples.
const specResumeToken = "dummy-token-replace-me"

// TestEncodeProgramResumeSpecExamples checks every valid report the spec
// gives, mac included.
func TestEncodeProgramResumeSpecExamples(t *testing.T) {
	at := time.Unix(1795543200, 0)
	for _, tc := range []struct {
		name  string
		pid   int
		argv  []string
		cwd   string
		clear bool
		want  string
	}{
		{
			name: "neovim",
			pid:  74877,
			argv: []string{"nvim", "-S", "/home/user/.local/state/nvim/sessions/8f2c1d.vim"},
			want: "pid=74877:time=1795543200:argv=bnZpbQ==,LVM=,L2hvbWUvdXNlci8ubG9jYWwvc3RhdGUvbnZpbS9zZXNzaW9ucy84ZjJjMWQudmlt:mac=9dbb99bfb856749a87563839d7ce9062818d78cf25909db93f309e0cd3b1909b",
		},
		{
			name:  "neovim clears",
			pid:   74877,
			clear: true,
			want:  "pid=74877:time=1795543200:clear=1:mac=c30603369f98fef581a4098be889175b0c74f0641e49f8b25f4326cb38f97c93",
		},
		{
			name: "lazygit with cwd",
			pid:  74877,
			argv: []string{"lazygit"},
			cwd:  "/home/user/src/project",
			want: "pid=74877:time=1795543200:argv=bGF6eWdpdA==:cwd=L2hvbWUvdXNlci9zcmMvcHJvamVjdA==:mac=35cb909805c380336efd3689a125acc774a9dec8422a1d21492ebec06ca758e1",
		},
		{
			name: "resume-wrap",
			pid:  90412,
			argv: []string{"resume-wrap", "ssh", "devbox"},
			want: "pid=90412:time=1795543200:argv=cmVzdW1lLXdyYXA=,c3No,ZGV2Ym94:mac=e76149d0ba54a83570ffab0583867dacdfa23928ba9d18604f0badea88b62b65",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seq, err := encodeProgramResume(specResumeToken, tc.pid, at, tc.argv, tc.cwd, tc.clear)
			require.NoError(t, err)
			require.Equal(t, "\x1b]7577;"+tc.want+"\x1b\\", seq)
			require.NotContains(t, seq, specResumeToken, "the token is never sent")
		})
	}
}

func TestEncodeProgramResumeRefuses(t *testing.T) {
	at := time.Unix(1795543200, 0)
	for name, tc := range map[string]struct {
		token string
		pid   int
		at    time.Time
		argv  []string
		cwd   string
	}{
		"no token":            {"", 1, at, []string{"dagger"}, ""},
		"no pid":              {specResumeToken, 0, at, []string{"dagger"}, ""},
		"no time":             {specResumeToken, 1, time.Unix(0, 0), []string{"dagger"}, ""},
		"empty argv":          {specResumeToken, 1, at, nil, ""},
		"empty name":          {specResumeToken, 1, at, []string{""}, ""},
		"name like a flag":    {specResumeToken, 1, at, []string{"-dagger"}, ""},
		"relative path":       {specResumeToken, 1, at, []string{"bin/dagger"}, ""},
		"newline in argument": {specResumeToken, 1, at, []string{"dagger", "a\nb"}, ""},
		"C1 in argument":      {specResumeToken, 1, at, []string{"dagger", "a\u0085b"}, ""},
		"invalid UTF-8":       {specResumeToken, 1, at, []string{"dagger", "a\xffb"}, ""},
		"relative cwd":        {specResumeToken, 1, at, []string{"dagger"}, "src"},
		"tab in cwd":          {specResumeToken, 1, at, []string{"dagger"}, "/a\tb"},
		"too many arguments":  {specResumeToken, 1, at, make([]string, maxResumeArgv+1), ""},
		"too long":            {specResumeToken, 1, at, []string{"dagger", strings.Repeat("x", maxResumeReport)}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			if name == "too many arguments" {
				tc.argv[0] = "dagger"
			}
			_, err := encodeProgramResume(tc.token, tc.pid, tc.at, tc.argv, tc.cwd, false)
			require.Error(t, err)
		})
	}

	// Allowed: an absolute command, empty arguments after the first, and
	// characters outside ASCII that are not controls.
	_, err := encodeProgramResume(specResumeToken, 1, at, []string{"/usr/local/bin/dagger", "", "--resume=ünï"}, "/home/ü", false)
	require.NoError(t, err)
}

// fakeResume records what a programResume writes, on a controllable clock.
type fakeResume struct {
	*programResume
	out   []string
	clock time.Time
}

func newFakeResume() *fakeResume {
	f := &fakeResume{clock: time.Unix(1795543200, 0)}
	f.programResume = &programResume{
		write: func(s string) { f.out = append(f.out, s) },
		now:   func() time.Time { return f.clock },
		pid:   74877,
	}
	return f
}

func (f *fakeResume) take() []string {
	out := f.out
	f.out = nil
	return out
}

func TestProgramResumeReports(t *testing.T) {
	f := newFakeResume()
	f.started()
	require.Empty(t, f.take(), "nothing reported, nothing to repeat")

	cmd := ProgramResume{Token: specResumeToken, Argv: []string{"nvim", "-S", "/home/user/.local/state/nvim/sessions/8f2c1d.vim"}}
	f.report(cmd)
	require.Equal(t, []string{"\x1b]7577;pid=74877:time=1795543200:argv=bnZpbQ==,LVM=,L2hvbWUvdXNlci8ubG9jYWwvc3RhdGUvbnZpbS9zZXNzaW9ucy84ZjJjMWQudmlt:mac=9dbb99bfb856749a87563839d7ce9062818d78cf25909db93f309e0cd3b1909b\x1b\\"}, f.take())

	// Back from a foreground command: the same command, at the current time.
	f.clock = f.clock.Add(time.Hour)
	f.started()
	out := f.take()
	require.Len(t, out, 1)
	require.Contains(t, out[0], ":time=1795546800:argv=bnZpbQ==,")

	// A command that cannot be reported withdraws the earlier one.
	f.report(ProgramResume{Token: specResumeToken, Argv: []string{"nvim", "line\nbreak"}})
	out = f.take()
	require.Len(t, out, 1)
	require.Contains(t, out[0], ":clear=1:mac=")
	f.started()
	require.Empty(t, f.take())

	f.clock = time.Unix(1795543200, 0)
	f.report(cmd)
	f.take()
	f.withdraw()
	require.Equal(t, []string{"\x1b]7577;pid=74877:time=1795543200:clear=1:mac=c30603369f98fef581a4098be889175b0c74f0641e49f8b25f4326cb38f97c93\x1b\\"}, f.take())
	f.withdraw()
	require.Empty(t, f.take(), "cleared once")
	f.report(cmd)
	f.started()
	require.Empty(t, f.take(), "nothing is reported once the user has left")
}

// TestProgramResumeWithdrawnOnCtrlD: a second Ctrl+D quits the TUI without
// waiting for the CLI to withdraw the report, so the TUI does it as it quits.
func TestProgramResumeWithdrawnOnCtrlD(t *testing.T) {
	fe, _ := notifyTestFrontend(t, dagui.NewDB())
	f := newFakeResume()
	fe.resume = f.programResume
	fe.ReportProgramResume(ProgramResume{Token: specResumeToken, Argv: []string{"dagger"}})
	f.take()

	var cancel context.CancelCauseFunc
	fe.runCtx, cancel = context.WithCancelCause(context.Background())
	fe.withdrawProgramResumeOnExit()
	require.Empty(t, f.take(), "still running")
	cancel(ErrInterrupted)
	fe.withdrawProgramResumeOnExit()
	require.Empty(t, f.take(), "Ctrl+C is not leaving")

	fe.runCtx, cancel = context.WithCancelCause(context.Background())
	cancel(ErrShellExited)
	fe.withdrawProgramResumeOnExit()
	out := f.take()
	require.Len(t, out, 1)
	require.Contains(t, out[0], ":clear=1:mac=")
}

func TestProgramResumeGating(t *testing.T) {
	fe, _ := notifyTestFrontend(t, dagui.NewDB())
	f := newFakeResume()
	fe.resume = f.programResume
	cmd := ProgramResume{Token: specResumeToken, Argv: []string{"dagger"}}

	fe.reportOnly = true
	fe.ReportProgramResume(cmd)
	fe.reportOnly = false
	fe.traceID = "replay"
	fe.ReportProgramResume(cmd)
	fe.traceID = ""
	fe.console = "localhost:0"
	fe.ReportProgramResume(cmd)
	require.Empty(t, f.take(), "only the interactive TUI reports")

	fe.console = ""
	fe.ReportProgramResume(cmd)
	require.Len(t, f.take(), 1)
	fe.terminalStarted()
	require.Len(t, f.take(), 1, "re-reported when the TUI takes the terminal back")
	fe.ClearProgramResume()
	require.Len(t, f.take(), 1)

	fe.resume = nil
	fe.ReportProgramResume(cmd)
	fe.ClearProgramResume()
}
