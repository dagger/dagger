package idtui

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/dagger/dagger/engine/slog"
)

// Program resume (OSC 7577, https://www.superlogical.com/rex/docs/build/program-resume):
// the TUI tells the terminal how to bring the program back after the
// terminal restarts -- for `dagger agent`, `dagger agent --resume=<trace>`.
// A terminal that supports it puts OSC7577_TOKEN in the environment of the
// first process on each pseudo-terminal, and only accepts reports whose mac
// proves knowledge of that token.
//
// The token itself never reaches this package's output: the CLI takes it from
// its environment at startup (so neither the engine nor anything it starts
// can register a resume command) and hands it over with each command to
// report. Reports go only to a real terminal (not report, console or replay
// mode) and never through tmux or screen: their panes inherit the token of the
// terminal they run in, which would then resume `dagger` in place of the
// multiplexer.

// ProgramResume is a command that brings this program back, as the frontend
// should report it.
type ProgramResume struct {
	// Token is OSC7577_TOKEN as the CLI found it. It only keys the mac.
	Token string
	// Argv is the command: a bare command name looked up on PATH, or an
	// absolute path, then its arguments.
	Argv []string
	// Cwd is the absolute directory to resume in; empty leaves it out.
	Cwd string
}

// ProgramResumer is a frontend that can report how to resume the program.
type ProgramResumer interface {
	// ReportProgramResume reports cmd, replacing any earlier report. A
	// command the protocol cannot carry clears the earlier report instead,
	// so that one is not resumed in its place.
	ReportProgramResume(cmd ProgramResume)
	// ClearProgramResume withdraws the report for good, when the user ends
	// the program on purpose: nothing is reported after it. It must not be
	// called when the program ends because its terminal is going away.
	ClearProgramResume()
}

const (
	// maxResumeReport is the length every terminal must accept, of the whole
	// sequence including the OSC prefix and terminator.
	maxResumeReport = 2048
	// maxResumeArgv is the number of argv elements every terminal must accept.
	maxResumeArgv = 64
)

// encodeProgramResume renders an OSC 7577 report: argv and cwd for a
// resume command, or clear=1 to withdraw one. The mac is the SHA-256 of the
// body before ":mac=", a ":", and the token.
func encodeProgramResume(token string, pid int, at time.Time, argv []string, cwd string, clear bool) (string, error) {
	if token == "" {
		return "", errors.New("no token")
	}
	if pid <= 0 {
		return "", fmt.Errorf("invalid pid %d", pid)
	}
	unix := at.Unix()
	if unix <= 0 {
		return "", fmt.Errorf("invalid time %v", at)
	}
	body := "pid=" + strconv.Itoa(pid) + ":time=" + strconv.FormatInt(unix, 10)
	if clear {
		body += ":clear=1"
	} else {
		if err := validateResumeArgv(argv); err != nil {
			return "", err
		}
		elems := make([]string, len(argv))
		for i, arg := range argv {
			elems[i] = base64.StdEncoding.EncodeToString([]byte(arg))
		}
		body += ":argv=" + strings.Join(elems, ",")
		if cwd != "" {
			if !strings.HasPrefix(cwd, "/") {
				return "", fmt.Errorf("cwd %q is not absolute", cwd)
			}
			if err := validateResumeText(cwd); err != nil {
				return "", fmt.Errorf("cwd: %w", err)
			}
			body += ":cwd=" + base64.StdEncoding.EncodeToString([]byte(cwd))
		}
	}
	sum := sha256.Sum256([]byte(body + ":" + token))
	seq := "\x1b]7577;" + body + ":mac=" + hex.EncodeToString(sum[:]) + "\x1b\\"
	if len(seq) > maxResumeReport {
		return "", fmt.Errorf("report is %d bytes, over %d", len(seq), maxResumeReport)
	}
	return seq, nil
}

// validateResumeArgv checks a command against what the protocol can carry.
func validateResumeArgv(argv []string) error {
	switch {
	case len(argv) == 0:
		return errors.New("empty argv")
	case len(argv) > maxResumeArgv:
		return fmt.Errorf("argv has %d elements, over %d", len(argv), maxResumeArgv)
	}
	name := argv[0]
	switch {
	case name == "":
		return errors.New("empty command name")
	case strings.HasPrefix(name, "/"):
		// absolute
	case strings.HasPrefix(name, "-"):
		return fmt.Errorf("command name %q starts with -", name)
	case strings.ContainsRune(name, '/'):
		return fmt.Errorf("command %q is a relative path", name)
	}
	for i, arg := range argv {
		if err := validateResumeText(arg); err != nil {
			return fmt.Errorf("argv[%d]: %w", i, err)
		}
	}
	return nil
}

// validateResumeText refuses what a report's text may not hold: invalid
// UTF-8 and control characters (C0, DEL and C1), newlines included.
func validateResumeText(s string) error {
	if !utf8.ValidString(s) {
		return errors.New("not valid UTF-8")
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return fmt.Errorf("control character %U", r)
		}
	}
	return nil
}

// programResume reports resume commands to the terminal, re-reporting the
// current one with a fresh time whenever the TUI takes the terminal back from
// a foreground command (which may have reported over it). Guarded by mu:
// reports come from the CLI's goroutines, re-reports from the TUI's.
type programResume struct {
	mu    sync.Mutex
	write func(string)
	now   func() time.Time
	pid   int

	// current is the command last reported, if it still stands.
	current *ProgramResume
	// withdrawn is set once the user has left: nothing is reported after.
	withdrawn bool
}

// newTerminalProgramResume sets up resume reports for a frontend's terminal:
// only a real terminal attached to a TTY, outside tmux and screen.
func newTerminalProgramResume(write func(string), realTerminal bool) *programResume {
	if !realTerminal || detectNotifyMux(os.Getenv) != muxNone {
		return nil
	}
	if _, out := findTTYs(); out == nil {
		return nil
	}
	return &programResume{write: write, now: time.Now, pid: os.Getpid()}
}

func (r *programResume) report(cmd ProgramResume) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.withdrawn {
		return
	}
	seq, err := encodeProgramResume(cmd.Token, r.pid, r.now(), cmd.Argv, cmd.Cwd, false)
	if err != nil {
		slog.Debug("cannot report resume command", "error", err)
		// The earlier command must not be resumed in this one's place.
		r.clearLocked()
		return
	}
	r.write(seq)
	r.current = &cmd
}

// withdraw clears the report for good: the user has left.
func (r *programResume) withdraw() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.withdrawn = true
	r.clearLocked()
}

func (r *programResume) clearLocked() {
	if r.current == nil {
		return
	}
	seq, err := encodeProgramResume(r.current.Token, r.pid, r.now(), nil, "", true)
	if err == nil {
		r.write(seq)
	}
	r.current = nil
}

// started re-reports the current command: reports carry the time they were
// made, so a saved one is never sent again.
func (r *programResume) started() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.current == nil {
		return
	}
	seq, err := encodeProgramResume(r.current.Token, r.pid, r.now(), r.current.Argv, r.current.Cwd, false)
	if err == nil {
		r.write(seq)
	}
}

var _ ProgramResumer = (*frontendPretty)(nil)

// programResumeEnabled reports whether this frontend may report resume
// commands at all: the same gate as notifications.
func (fe *frontendPretty) programResumeEnabled() bool {
	return fe.resume != nil && !fe.reportOnly && fe.console == "" && fe.traceID == ""
}

// ReportProgramResume implements ProgramResumer. Safe to call from any
// goroutine.
func (fe *frontendPretty) ReportProgramResume(cmd ProgramResume) {
	if fe.programResumeEnabled() {
		fe.resume.report(cmd)
	}
}

// ClearProgramResume implements ProgramResumer. Safe to call from any
// goroutine.
func (fe *frontendPretty) ClearProgramResume() {
	if fe.programResumeEnabled() {
		fe.resume.withdraw()
	}
}

// withdrawProgramResumeOnExit withdraws the report as the TUI quits, if
// the user left with Ctrl+D. The CLI withdraws it too once the prompt has
// returned, but a second Ctrl+D quits without waiting for that.
func (fe *frontendPretty) withdrawProgramResumeOnExit() {
	if fe.runCtx != nil && errors.Is(context.Cause(fe.runCtx), ErrShellExited) {
		fe.ClearProgramResume()
	}
}
