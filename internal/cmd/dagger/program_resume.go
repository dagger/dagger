package daggercmd

import (
	"context"
	"os"
	"os/exec"
	"regexp"
	"sync"

	"github.com/dagger/dagger/dagql/idtui"
)

// resumeTokenEnv is the variable a terminal that supports the program resume
// protocol (OSC 7577) sets, holding the token its reports are keyed with.
const resumeTokenEnv = "OSC7577_TOKEN" //nolint:gosec // variable name, not a credential

// resumeToken is OSC7577_TOKEN as the CLI found it at startup. It is taken
// out of the environment straight away, so that nothing this process starts
// -- the engine, host commands, an agent reading env:// secrets -- can
// register a resume command with the user's terminal; only `dagger agent`
// uses it, to report how to resume itself. It is never written anywhere:
// reports carry a hash keyed with it.
var resumeToken string

// resumeTokenRE is the token format the protocol requires.
var resumeTokenRE = regexp.MustCompile(`^[A-Za-z0-9_-]{22,64}$`)

// takeResumeToken removes OSC7577_TOKEN from the environment, returning it
// if it is a well-formed token.
func takeResumeToken(getenv func(string) string, unsetenv func(string) error) string {
	token := getenv(resumeTokenEnv)
	_ = unsetenv(resumeTokenEnv)
	if !resumeTokenRE.MatchString(token) {
		return ""
	}
	return token
}

// resumeExecutable is how a resume command names this dagger: bare `dagger`
// when that is what PATH finds, so the command survives an upgrade that
// moves the binary, else this executable's absolute path. "" when neither
// is known.
func resumeExecutable(executable func() (string, error), lookPath func(string) (string, error), stat func(string) (os.FileInfo, error)) string {
	self, err := executable()
	if err != nil || self == "" {
		return ""
	}
	if found, err := lookPath("dagger"); err == nil {
		foundInfo, err1 := stat(found)
		selfInfo, err2 := stat(self)
		if err1 == nil && err2 == nil && os.SameFile(foundInfo, selfInfo) {
			return "dagger"
		}
	}
	return self
}

// resumeArgv is the command that resumes a `dagger agent` session from its
// trace. --resume=<id>, not -r <id>: a bare -r takes no value. Nothing else
// of the original command line carries over: agent name filters conflict
// with --resume, and the restore itself brings back the agents and focuses
// the top-level one.
func resumeArgv(executable, traceID string) []string {
	return []string{executable, "agent", "--resume=" + traceID}
}

// resumeReporter reports `dagger agent --resume=<trace>` to the terminal as
// soon as the session is resumable, and again if it ends up under another
// trace.
type resumeReporter struct {
	target     idtui.ProgramResumer
	token      string
	executable string
	cwd        string
	// servable reports whether a trace can be resumed from (resumeServable
	// bound to the session's archive source and Cloud configuration).
	servable func(ctx context.Context, traceID string) bool

	mu sync.Mutex
	// asked is the trace being checked or reported.
	asked string
	// cleared is set once the user ended the session on purpose: a check
	// still in flight must not report after it.
	cleared bool
}

// newResumeReporter returns nil when there is nothing to report to, or
// nothing a resume could reach:
//
//   - no OSC7577_TOKEN, or a frontend that cannot report (not the
//     interactive TUI);
//   - an engine selected for this run (--engine, DAGGER_ENGINE,
//     _EXPERIMENTAL_DAGGER_RUNNER_HOST, ...) without Dagger Cloud: the
//     command runs in a fresh shell, which may well reach another engine,
//     one without the session's archive.
func newResumeReporter(ctx context.Context, frontend idtui.Frontend, token string, servable func(context.Context, string) bool) *resumeReporter {
	if token == "" {
		return nil
	}
	target, ok := frontend.(idtui.ProgramResumer)
	if !ok {
		return nil
	}
	if engineSelectedForRun() && !cloudTraceConfigured(ctx) {
		return nil
	}
	executable := resumeExecutable(os.Executable, exec.LookPath, os.Stat)
	if executable == "" {
		return nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		cwd = ""
	}
	return &resumeReporter{
		target:     target,
		token:      token,
		executable: executable,
		cwd:        cwd,
		servable:   servable,
	}
}

// engineSelectedForRun reports whether something other than the default
// picks this run's engine.
func engineSelectedForRun() bool {
	return selectedEngine() != "" || os.Getenv(RunnerHostEnv) != ""
}

// resumable reports the session's trace once something can resume it. The
// check talks to the engine, so it runs in the background; a trace being
// checked or already reported is not checked again, and one that could not
// be served is checked again next time.
func (r *resumeReporter) resumable(ctx context.Context, traceID string) {
	if r == nil || traceID == "" {
		return
	}
	r.mu.Lock()
	if r.cleared || r.asked == traceID {
		r.mu.Unlock()
		return
	}
	r.asked = traceID
	r.mu.Unlock()
	go func() {
		servable := r.servable(ctx, traceID)
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.cleared || r.asked != traceID {
			return
		}
		if !servable {
			r.asked = "" // ask again after the next prompt
			return
		}
		r.target.ReportProgramResume(idtui.ProgramResume{
			Token: r.token,
			Argv:  resumeArgv(r.executable, traceID),
			Cwd:   r.cwd,
		})
	}()
}

// exited withdraws the report when the user ended the session on purpose
// (Ctrl+D, exit, /exit). Any other ending that gets this far -- an error, an
// interrupt -- keeps it, so a session that crashed can still be brought
// back; a terminal that tracks pids drops a record whose process exited on
// its own anyway. The terminal closing (SIGHUP) or SIGTERM kill the CLI
// before it gets here at all, which keeps the record too: that is when the
// terminal needs it.
func (r *resumeReporter) exited(deliberate bool) {
	if r == nil || !deliberate {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cleared = true
	r.target.ClearProgramResume()
}
