package daggercmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"

	"dagger.io/dagger/core"

	"dagger.io/dagger"
	"github.com/charmbracelet/bubbles/key"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/dagger/dagger/dagql/idtui"
	"github.com/dagger/dagger/engine/client"
	"github.com/dagger/dagger/engine/slog"
	telemetry "github.com/dagger/otel-go"
	"github.com/mattn/go-isatty"
	"github.com/muesli/termenv"
	"github.com/spf13/cobra"
	"github.com/vito/tuist"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/trace"
	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/interp"
	"mvdan.cc/sh/v3/syntax"
)

// shellCode is the code to be executed in the shell command
var (
	shellCode string

	llmModel string
)

func shellAddFlags(cmd *cobra.Command) {
	// -c stays ungated: on the root command it is how a user reaches the shell
	// at all, so the root usage message must keep naming it.
	cmd.Flags().StringVarP(&shellCode, "command", "c", "", "Execute a Dagger script")

	// The model is an engine session parameter.
	cmd.Flags().StringVar(&llmModel, "model", "", "LLM model to use (e.g., 'claude-sonnet-4-5', 'gpt-4.1')")
	setFlagCapabilities(cmd.Flags().Lookup("model"), mayCallEngine)
}

var scriptCmd = &cobra.Command{
	Use:   "script [options] [file...]",
	Short: "Run Dagger scripts or start the interactive interpreter",
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SetContext(idtui.WithPrintTraceLink(cmd.Context(), true))
		return withEngine(cmd.Context(), initModuleParams(args), func(ctx context.Context, engineClient *client.Client) error {
			dag := engineClient.Dagger()
			handler := newShellCallHandler(dag, Frontend)

			err := handler.RunAll(ctx, args)

			// Wrap exit status in ExitError so the TUI preserves the exit code
			// and doesn't print a redundant error message. Non-TTY runs keep
			// the raw error: main prints it (and derives the exit code from
			// interp.ExitStatus) unless the frontend already rendered it, in
			// which case FinalRender preserves the code (see hasShownRootError).
			var es interp.ExitStatus
			if handler.tty && errors.As(err, &es) {
				return idtui.ExitError{OriginalCode: int(es), Original: err}
			}

			return err
		})
	},
	Hidden: true,
	Annotations: map[string]string{
		showFinalProgressKey: "true",
	},
}

// shellEnvironment keeps the runner's initial process environment while letting
// asynchronous snapshot refreshes update $agent without running the interpreter.
type shellEnvironment struct {
	base expand.Environ

	mu            sync.RWMutex
	agent         expand.Variable
	agentAssigned bool
}

func newShellEnvironment() *shellEnvironment {
	return &shellEnvironment{base: expand.ListEnviron(os.Environ()...)}
}

func (e *shellEnvironment) Get(name string) expand.Variable {
	if name != agentVar {
		return e.base.Get(name)
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.agentAssigned {
		return e.agent
	}
	return e.base.Get(name)
}

func (e *shellEnvironment) Each(yield func(string, expand.Variable) bool) {
	e.mu.RLock()
	agent, assigned := e.agent, e.agentAssigned
	e.mu.RUnlock()

	keepGoing := true
	e.base.Each(func(name string, value expand.Variable) bool {
		if assigned && name == agentVar {
			return true
		}
		keepGoing = yield(name, value)
		return keepGoing
	})
	if keepGoing && assigned {
		yield(agentVar, agent)
	}
}

func (e *shellEnvironment) setAgent(value string) {
	e.mu.Lock()
	e.agent = expand.Variable{Set: true, Kind: expand.String, Str: value}
	e.agentAssigned = true
	e.mu.Unlock()
}

type shellCallHandler struct {
	dag      *dagger.Client
	runner   *interp.Runner
	shellEnv *shellEnvironment

	// don't detect + load a module, just stick to dagger core
	noModule bool
	// a module ref to load
	moduleURL string

	// frontend to integrate with
	frontend idtui.Frontend

	// tty is set to true when running the TUI (pretty frontend)
	tty bool

	// repl is set to true when running in interactive mode
	repl bool

	// stdoutWriter is used to call withTerminal on each write the runner makes to stdout
	stdoutWriter *terminalWriter

	// stderrWriter is used to call withTerminal on each write the runner makes to stderr
	stderrWriter *terminalWriter

	// builtins is the list of Dagger Shell builtin commands
	builtins []*ShellCommand

	// state stores the pipeline state between commands in a chain
	state *ShellStateStore

	// modDefs has the cached module definitions, after loading, and
	// keyed by module digest
	modDefs sync.Map

	// initwd is used to return to the initial context
	initwd shellWorkdir

	// wd is the current working directory
	wd shellWorkdir

	// oldpwd is used to return to the previous working directory
	oldwd shellWorkdir

	// lastResult is the last result from the shell
	lastResult *Result

	// llm is the LLM session for the shell
	llmSession *LLMSession
	llmErr     error // error initializing LLM
	llmModel   string
	llmL       sync.Mutex // synchronizing LLM init status

	// historyBackfill imports a resumed session's whole history after a
	// restore that loaded only its conversations (/backfill); nil otherwise.
	historyBackfill func() error

	// debug mode toggle
	debug bool

	// debugServer is the hidden, hotkey-controlled local pprof server.
	debugServer     *http.Server
	debugListener   net.Listener
	debugServerStop func() bool
	debugServerL    sync.Mutex

	// mu is used to synchronize access between the global handler and interpreter runs
	mu sync.RWMutex

	// interpreter mode (shell or prompt)
	mode      interpreterMode
	savedMode interpreterMode // for coming back from history

	// initialPrompt seeds the trace's display title. promptL guards it and
	// llmModel because multiple conversations can be stepping at once.
	initialPrompt string
	promptL       sync.Mutex

	// generateSessionTitle is set only by `dagger agent`. Generic shell prompt
	// mode and function-returned LLMs retain their command span names.
	generateSessionTitle bool

	// queuedMsg carries a message the user submitted while a non-prompt turn
	// (e.g. a shell command or a prompt-mode /command) was running, to be run
	// as a new turn once the current one finishes. Messages submitted while a
	// PROMPT turn runs bypass this entirely: they are sent straight to the
	// agent runtime (see Interject).
	// queuedCommands is FIFO and independent of the one recallable text draft.
	// Submitted commands must never overwrite each other or become LLM input.
	queuedCommands []idtui.PromptInput
	queuedMsg      idtui.PromptInput
	queuedMsgMu    sync.Mutex

	// cancel interrupts the entire shell session
	cancel func()

	// parker closes the engine session while the prompt is idle and
	// reconnects when it is used again; nil when the session stays connected.
	parker *agentParker
}

// enterEngine marks the start of work that needs the engine, reconnecting a
// session closed while idle first. Call the returned func when the work ends.
func (h *shellCallHandler) enterEngine(ctx context.Context) (func(), error) {
	if h.parker == nil {
		return func() {}, nil
	}
	return h.parker.enter(ctx)
}

// engineParked reports whether the engine session is closed while idle.
func (h *shellCallHandler) engineParked() bool {
	return h.parker != nil && h.parker.isParked()
}

// liveConversation maps a conversation captured before the engine session
// was replaced to the one that took its place, by the agent it drives. A
// conversation of the current session is returned as is.
//
// A captured conversation the new session did not restore (its agent was a
// stopped tombstone, say) is an error: the action it was captured for must
// not land on whichever conversation is focused now. The one exception is
// the focused conversation of the replaced session that never started an
// agent: there is nothing to restore it from, and the new session's focus
// took its place.
func (h *shellCallHandler) liveConversation(a *sessionAgent) (*sessionAgent, error) {
	if a == nil || a.session == nil || !a.session.retired.Load() {
		return a, nil
	}
	s, _ := h.llmMaybe()
	if s == nil {
		return a, nil
	}
	a.agentL.Lock()
	handle := a.agentHandle
	a.agentL.Unlock()
	if current := s.agentByHandle(handle); current != nil {
		return current, nil
	}
	if handle == "" && a.isTarget() {
		return s.Target(), nil
	}
	return nil, fmt.Errorf("conversation %s was not restored after reconnecting to the engine", a.name)
}

// SubmitToTarget hands a submitted message to the FOCUSED conversation's
// in-flight turn, reporting whether there was one to absorb it. The send is
// fire-and-forget: the engine records it immediately (joining the in-flight
// turn at the next step boundary or queuing behind a pause) and its reply
// arrives within the same turn's response.
//
// Routing asks the target, never "whichever turn is running": with a roster
// the busy agent and the focused agent are routinely different agents, and
// delivering to the busy one would put the user's words in a conversation
// they were not looking at (hack/designs/async-agents.md §5.1).
func (h *shellCallHandler) SubmitToTarget(msg string) bool {
	return h.SubmitPromptToTarget(idtui.PromptInput{Text: msg})
}

func (h *shellCallHandler) SubmitPromptToTarget(input idtui.PromptInput) bool {
	// Commands (known or unknown), exit, and shell input are never messages.
	// This gate must precede the fast path to an agent's running mailbox.
	if h.SerialPrompt(input) {
		return false
	}
	// Rejected inputs must go through HandlePrompt to surface the error, never
	// bypass command/attachment validation by joining an in-flight turn.
	if h.validatePromptInput(input) != nil {
		return false
	}
	s, err := h.llmMaybe()
	if err != nil || s == nil {
		return false
	}
	return s.SubmitPromptToTarget(input)
}

// InterruptTarget preempts the focused conversation -- Ctrl-C. It reports
// whether there was anything to preempt, so the frontend can fall back to
// cancelling a serial (shell) turn.
func (h *shellCallHandler) InterruptTarget() bool {
	if h.engineParked() {
		// A session closed while idle has nothing running to preempt.
		return false
	}
	s, err := h.llmMaybe()
	if err != nil || s == nil {
		return false
	}
	return s.InterruptTarget()
}

// Serial reports whether handling input would occupy the handler's single
// interpreter: a shell line, or a prompt-mode "/command" rewritten to a
// builtin. Prompt turns are not serial -- they run server-side in an agent
// runtime -- so two agents can hold turns at once, which is the whole point of
// a roster.
func (h *shellCallHandler) Serial(input string) bool {
	return h.SerialPrompt(idtui.PromptInput{Text: input})
}

func (h *shellCallHandler) SerialPrompt(input idtui.PromptInput) bool {
	line := strings.TrimSpace(input.Text)
	return h.promptInputMode(input) != modePrompt || line == "exit" || strings.HasPrefix(line, "/")
}

// commandSubmission freezes the mode and focused conversation before a command
// waits for the interpreter or a picker. Only commands carry this metadata.
type commandSubmission struct {
	mode   interpreterMode
	target *sessionAgent
}

type commandSubmissionKey struct{}

// commandMode is the mode a queued command was submitted in. Presentation
// commands such as help must not adopt a mode selected after submission.
func (h *shellCallHandler) commandMode(ctx context.Context) interpreterMode {
	if submission, ok := ctx.Value(commandSubmissionKey{}).(*commandSubmission); ok {
		return submission.mode
	}
	return h.mode
}

func (h *shellCallHandler) promptInputMode(input idtui.PromptInput) interpreterMode {
	if mode, ok := input.SubmissionMode.(interpreterMode); ok {
		return mode
	}
	return h.mode
}

func (h *shellCallHandler) PreparePrompt(input idtui.PromptInput) idtui.PromptInput {
	if input.SubmissionMode != nil {
		return input
	}
	input.SubmissionMode = h.mode
	if h.SerialPrompt(input) {
		// A setup command ahead of this one may repair failed initialization.
		// Capture an existing conversation, not a transient startup error.
		target, _ := h.focusedConversation()
		input.CommandTarget = &commandSubmission{mode: h.mode, target: target}
	}
	return input
}

// commandTarget resolves a command's submission-time target, not the agent that
// happens to be focused when an asynchronous picker or queued command resumes.
func (h *shellCallHandler) commandTarget(ctx context.Context) (*sessionAgent, error) {
	submission, captured := ctx.Value(commandSubmissionKey{}).(*commandSubmission)
	if captured && submission.target != nil {
		return h.liveConversation(submission.target)
	}
	s, err := h.llm(ctx)
	if err != nil {
		return nil, err
	}
	if captured {
		// Submitted before session initialization: the original conversation,
		// not an agent focused after initialization, owns this command.
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.agents[0], nil
	}
	return s.Target(), nil
}

// TargetAgentID is the runtime handle of the runtime the prompt addresses, which
// the roster marks as focused. Empty until the target has spawned or attached
// to one.
func (h *shellCallHandler) TargetAgentID() string {
	s, err := h.llmMaybe()
	if err != nil || s == nil {
		return ""
	}
	return s.TargetAgentID()
}

// FocusAgent points subsequent prompts at the agent with the given instance
// ID, attaching to it -- via a handle the client rebuilt from the trace --
// when the session is not already driving it. Focus moves only by keypress,
// and a failed attach leaves it where it was.
func (h *shellCallHandler) FocusAgent(ctx context.Context, agentID, name, encodedID string) error {
	leave, err := h.enterEngine(ctx)
	if err != nil {
		return err
	}
	defer leave()
	s, err := h.llm(ctx)
	if err != nil {
		return err
	}
	if err := s.Focus(ctx, agentID, name, encodedID); err != nil {
		return err
	}
	// Talking to an agent means being in prompt mode; a focus switch that
	// dropped the user's next line into the shell would be a nasty surprise.
	h.mode = modePrompt
	return nil
}

// AgentStepped relays a step boundary the frontend observed in the trace (an
// agent committed its conversation) to the LLM session, which refreshes the
// focused conversation's UI surfaces from the new snapshot. Called from
// telemetry ingestion, so it must stay cheap; the engine round-trips happen
// on a refresh goroutine.
func (h *shellCallHandler) AgentStepped(agentHandle string) {
	if h.engineParked() {
		// A late record of the closed session: nothing to refresh from.
		return
	}
	s, err := h.llmMaybe()
	if err != nil || s == nil {
		return
	}
	s.AgentStepped(agentHandle)
}

// notePrompt records the first prompt for trace title generation.
func (h *shellCallHandler) notePrompt(line string) {
	h.promptL.Lock()
	defer h.promptL.Unlock()
	if h.initialPrompt == "" {
		h.initialPrompt = line
	}
}

// noteModel records the model a turn resolved to, so later commands (.effort's
// picker, a fresh conversation) default to it.
func (h *shellCallHandler) noteModel(model string) {
	h.promptL.Lock()
	defer h.promptL.Unlock()
	h.llmModel = model
}

// resetPromptTitle lets a branch derive a new display title.
func (h *shellCallHandler) resetPromptTitle() {
	h.promptL.Lock()
	h.initialPrompt = ""
	h.promptL.Unlock()
	if h.generateSessionTitle && h.llmSession != nil {
		h.llmSession.resetTitle()
	}
}

// QueueMessage stores a message submitted while a non-prompt turn was running,
// to be run as a new turn once the current one finishes (see
// frontendPretty.handleShellDone).
func (h *shellCallHandler) QueueMessage(msg string) {
	h.QueuePrompt(idtui.PromptInput{Text: msg})
}

func (h *shellCallHandler) QueuePrompt(input idtui.PromptInput) {
	input = h.PreparePrompt(input)
	h.queuedMsgMu.Lock()
	defer h.queuedMsgMu.Unlock()
	if h.SerialPrompt(input) {
		h.queuedCommands = append(h.queuedCommands, input.Clone())
	} else {
		h.queuedMsg = input.Clone()
	}
}

// DequeueMessage returns and clears any queued text-only message. Multimodal
// callers use DequeuePrompt to retain attachments when recalling the draft.
func (h *shellCallHandler) DequeueMessage() string {
	return h.DequeuePrompt().Text
}

func (h *shellCallHandler) DequeuePrompt() idtui.PromptInput {
	h.queuedMsgMu.Lock()
	defer h.queuedMsgMu.Unlock()
	if len(h.queuedCommands) > 0 {
		input := h.queuedCommands[0]
		h.queuedCommands[0] = idtui.PromptInput{}
		h.queuedCommands = h.queuedCommands[1:]
		return input
	}
	msg := h.queuedMsg
	h.queuedMsg = idtui.PromptInput{}
	return msg
}

func (h *shellCallHandler) RecallQueuedPrompt() idtui.PromptInput {
	h.queuedMsgMu.Lock()
	defer h.queuedMsgMu.Unlock()
	msg := h.queuedMsg
	h.queuedMsg = idtui.PromptInput{}
	return msg
}

func (h *shellCallHandler) ClearQueuedPrompts() {
	h.queuedMsgMu.Lock()
	defer h.queuedMsgMu.Unlock()
	h.queuedCommands = nil
	h.queuedMsg = idtui.PromptInput{}
}

func (h *shellCallHandler) QueuedPromptSummary() string {
	h.queuedMsgMu.Lock()
	defer h.queuedMsgMu.Unlock()
	if len(h.queuedCommands) == 0 {
		return h.queuedMsg.Summary()
	}
	label := fmt.Sprintf("%d command(s) queued", len(h.queuedCommands))
	if !h.queuedMsg.Empty() {
		label += "; " + h.queuedMsg.Summary()
	}
	return label
}

// BranchFromID branches the focused conversation to the state identified by the
// encoded DAG ID (an LLM.withPrompt/withResponse call, located by the TUI from
// a span's LLMCallDigest). When summary.Summarize is set, the conversation
// being abandoned is summarized first and the summary injected into the branch
// target so context carries forward.
//
// Like EditFromID, the target is captured before the work goes async, and the
// branch goes through the same turn-synchronizing path as rewind
// (sessionAgent.Branch): a turn in flight is stopped before the agent is
// reseeded in place, since the engine refuses to reseed a running agent. A
// nil error means the frontend may load the branched-from prompt's text.
func (h *shellCallHandler) BranchFromID(ctx context.Context, encodedID string, summary idtui.BranchSummary) func() error {
	target, err := h.focusedConversation()
	return func() error {
		leave, enterErr := h.enterEngine(ctx)
		if enterErr != nil {
			return enterErr
		}
		defer leave()
		live, liveErr := h.liveConversation(target)
		if liveErr != nil {
			return liveErr
		}
		target = live
		if target == nil && err == nil {
			// No session yet (nothing was ever prompted): initialize one; there
			// is no focus to have preserved.
			var s *LLMSession
			if s, err = h.llm(ctx); err == nil {
				target = s.Target()
			}
		}
		if err != nil {
			slog.Error("failed to initialize LLM for branch", "error", err)
			return err
		}
		loadedLLM := core.Ref[*core.LLM](core.NewQuery(h.dag), core.ID(encodedID))
		if err := target.Branch(ctx, loadedLLM, summary); err != nil {
			slog.Error("failed to branch", "error", err)
			var detached *agentDetachedError
			if !errors.As(err, &detached) {
				return err
			}
			// The branch was adopted locally even though the runtime was
			// left behind; the error above says so.
		}
		// A branch may derive a new title from its next prompt.
		h.resetPromptTitle()
		h.mode = modePrompt
		return nil
	}
}

// focusedConversation is the conversation the prompt currently addresses, or
// nil when no session has been initialized yet. It never initializes one.
func (h *shellCallHandler) focusedConversation() (*sessionAgent, error) {
	s, err := h.llmMaybe()
	if err != nil || s == nil {
		return nil, err
	}
	return s.Target(), nil
}

// EditFromID captures the currently focused conversation, then returns the
// asynchronous rewind operation used by the TUI's inline editor. Capturing the
// target before the goroutine starts preserves focus routing even if the user
// switches agents while the interrupt is landing.
func (h *shellCallHandler) EditFromID(ctx context.Context, encodedID string) func() error {
	target, err := h.focusedConversation()
	if err != nil {
		return func() error { return err }
	}
	if target == nil {
		return func() error { return fmt.Errorf("no LLM session active") }
	}
	return func() error {
		leave, err := h.enterEngine(ctx)
		if err != nil {
			return err
		}
		defer leave()
		target, err := h.liveConversation(target)
		if err != nil {
			return err
		}
		base := core.Ref[*core.LLM](core.NewQuery(h.dag), core.ID(encodedID))
		if err := target.Rewind(ctx, base); err != nil {
			return err
		}
		h.mode = modePrompt
		return nil
	}
}

func newShellCallHandler(dag *dagger.Client, fe idtui.Frontend) *shellCallHandler {
	ref, _ := getExplicitModuleSourceRef()
	coreMode := isCoreModuleRef(ref)
	if ref == "" || coreMode {
		ref = moduleURLDefault
	}
	return &shellCallHandler{
		dag:       dag,
		llmModel:  llmModel,
		mode:      modeShell,
		noModule:  moduleNoURL || coreMode,
		moduleURL: ref,
		frontend:  fe,
	}
}

// Debug prints to stderr internal command handler state and workflow that
// can be helpful while developing the shell or even troubhleshooting, and
// is toggled with the hidden builtin .debug
func (h *shellCallHandler) Debug() bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.debug
}

// RunAll is the entry point for the shell command
//
// It creates the runner and dispatches the execution to different modes:
// - Interactive: when no arguments are provided
// - File: when a file path is provided as an argument
// - Code: when code is passed inline using the `-c,--code` flag or via stdin
func (h *shellCallHandler) RunAll(ctx context.Context, args []string) error {
	h.tty = !silent && (hasTTY && progress == "auto" || progress == "tty")

	if err := h.Initialize(ctx); err != nil {
		return err
	}

	// Example: `dagger script -c 'container | workdir'`
	if shellCode != "" {
		return h.run(ctx, strings.NewReader(shellCode), "")
	}

	// Use stdin only when no file paths are provided
	if len(args) == 0 {
		// Example: `dagger script`
		//
		// Go interactive when stdin is a terminal, or when the TUI console
		// (DAGGER_TUI_CONSOLE) is serving the prompt over HTTP -- there the
		// input arrives via injected keys, not stdin, so there's no stdin tty
		// to detect, but the REPL/prompt is exactly what we want to drive.
		if isatty.IsTerminal(os.Stdin.Fd()) || os.Getenv("DAGGER_TUI_CONSOLE") != "" {
			return h.runInteractive(ctx)
		}
		// Example: `echo 'container | workdir' | dagger script`
		return h.run(ctx, os.Stdin, "-")
	}

	// Example: `dagger script job1.dsh job2.dsh`
	for _, path := range args {
		if err := h.runPath(ctx, path); err != nil {
			return err
		}
	}

	return nil
}

func (h *shellCallHandler) Initialize(ctx context.Context) error {
	h.shellEnv = newShellEnvironment()
	r, err := interp.New(
		interp.Params("-e", "-u", "-o", "pipefail"),
		interp.Env(h.shellEnv),
		interp.CallHandler(h.Call),
		interp.ExecHandlers(h.Exec),

		// The "Interactive" option is useful even when not running dagger script
		// in interactive mode. It expands aliases and maybe more in the future.
		interp.Interactive(true),
	)
	if err != nil {
		return err
	}
	h.runner = r

	// collect initial env + vars
	h.runner.Reset()

	h.state = NewStateStore(h.runner)

	if err := h.loadInitialDefs(ctx, true); err != nil {
		return err
	}
	if err := h.registerCommands(); err != nil {
		return err
	}
	return nil
}

// loadInitialDefs loads the module (or, without withModule, only the core)
// definitions the shell starts with, and sets the working directory to the
// initial context.
func (h *shellCallHandler) loadInitialDefs(ctx context.Context, withModule bool) error {
	// TODO: use `--workdir` and `--no-workdir` flags
	var def *moduleDef
	var err error
	var cfg *configuredModule

	if !h.noModule && withModule {
		def, cfg, err = h.maybeLoadModule(ctx, h.moduleURL, initModuleOpts{main: true})
		if err != nil {
			return err
		}
	}

	// Could be `--no-load-module` or module not found from current dir
	if def == nil {
		def, err = initializeCore(ctx, h.dag)
		if err != nil {
			return err
		}
		h.modDefs.Store("", def)
	}

	subpath := h.moduleURL
	if cfg != nil {
		subpath = cfg.Subpath
	}

	wd, err := h.newWorkdir(ctx, def, subpath)
	if err != nil {
		return fmt.Errorf("initial context: %w", err)
	}

	h.initwd = *wd
	h.wd = h.initwd

	// not h.Debug() on purpose because it's only set from within an interpreter run
	if debugFlag {
		slog := slog.SpanLogger(ctx, InstrumentationLibrary)
		slog.Debug("initial workdir",
			"context", h.initwd.Context,
			"path", h.initwd.Path,
			"module", h.initwd.Module,
			"loaded modules", h.debugLoadedModules(),
		)
	}
	return nil
}

func litWord(s string) *syntax.Word {
	return &syntax.Word{Parts: []syntax.WordPart{&syntax.Lit{Value: s}}}
}

func (h *shellCallHandler) Eval(ctx context.Context, code string) error {
	return h.run(ctx, strings.NewReader(code), "")
}

// run parses code and executes the interpreter's Runner
func (h *shellCallHandler) run(ctx context.Context, reader io.Reader, name string) error {
	file, err := parseShell(reader, name)
	if err != nil {
		return err
	}

	stdio := telemetry.SpanStdio(ctx, InstrumentationLibrary)
	h.stdoutWriter = newTerminalWriter(stdio.Stdout.Write)
	h.stderrWriter = newTerminalWriter(stdio.Stderr.Write)
	interp.StdIO(nil, h.stdoutWriter, h.stderrWriter)(h.runner)
	h.stdoutWriter.SetProcessFunc(h.stateResolver(ctx))

	return h.runner.Run(ctx, file)
}

func parseShell(reader io.Reader, name string, opts ...syntax.ParserOption) (*syntax.File, error) {
	opts = append([]syntax.ParserOption{syntax.Variant(syntax.LangPOSIX)}, opts...)
	file, err := syntax.NewParser(opts...).Parse(reader, name)
	if err != nil {
		return nil, err
	}

	syntax.Walk(file, func(node syntax.Node) bool {
		if node, ok := node.(*syntax.CmdSubst); ok {
			if len(node.Stmts) > 0 {
				// Rewrite command substitutions from $(foo; bar) to $(exec <&-; foo; bar)
				// so that all the original commands run with a closed (nil) standard input.
				node.Stmts = append([]*syntax.Stmt{{
					Cmd: &syntax.CallExpr{Args: []*syntax.Word{litWord(shellInterpBuiltinPrefix + "exec")}},
					Redirs: []*syntax.Redirect{{
						Op:   syntax.DplIn,
						Word: litWord("-"),
					}},
				}}, node.Stmts...)
			}
		}
		return true
	})
	return file, nil
}

// runPath executes code from a file
func (h *shellCallHandler) runPath(ctx context.Context, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h.runner.Reset()
	return h.run(ctx, f, path)
}

// runInteractive executes the runner on a REPL (Read-Eval-Print Loop)
func (h *shellCallHandler) runInteractive(ctx context.Context) error {
	h.repl = true

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	h.cancel = cancel

	// The REPL's spans (and any LLM conversation) parent directly under the run's
	// root span and surface at the top level on their own: an LLM conversation via
	// promoteConversationLocked (the message analog of promoteChecksLocked). There
	// used to be a passthrough `shell` span here that we manually zoomed into for a
	// blank slate; that's obsolete now, so it's gone.
	slog.SetDefault(slog.SpanLogger(ctx, InstrumentationLibrary))

	// Start the shell loop (either in LLM mode or normal shell mode)
	Frontend.Shell(ctx, h)

	return nil
}

var _ idtui.ShellHandler = (*shellCallHandler)(nil)
var _ idtui.PromptInputHandler = (*shellCallHandler)(nil)

func (h *shellCallHandler) Handle(ctx context.Context, line string) error {
	return h.HandlePrompt(ctx, idtui.PromptInput{Text: line})
}

// ValidatePrompt is called before the frontend clears the submitted draft.
func (h *shellCallHandler) ValidatePrompt(input idtui.PromptInput) error {
	return h.validatePromptInput(input)
}

func (h *shellCallHandler) validatePromptInput(input idtui.PromptInput) error {
	line := strings.TrimSpace(input.Text)
	mode := h.promptInputMode(input)
	if mode == modePrompt && strings.HasPrefix(line, "/") && line != "/exit" {
		if _, known := h.slashCommand(line); !known {
			return fmt.Errorf("unknown agent command %q; use /help for available commands", strings.Fields(line)[0])
		}
	}
	if len(input.Images) == 0 {
		return nil
	}
	if mode != modePrompt {
		return fmt.Errorf("image attachments are only supported in prompt mode")
	}
	if line == "exit" || strings.HasPrefix(line, "/") {
		return fmt.Errorf("image attachments cannot be used with commands")
	}
	return nil
}

func (h *shellCallHandler) HandlePrompt(ctx context.Context, input idtui.PromptInput) (rerr error) {
	// Validate before interpreting commands, including exit: never execute a
	// command or silently drop attachments from an image-bearing draft.
	if err := h.validatePromptInput(input); err != nil {
		return err
	}
	input = input.Clone()
	input.Text = strings.TrimSpace(input.Text)
	line := input.Text
	mode := h.promptInputMode(input)
	if submission, ok := input.CommandTarget.(*commandSubmission); ok {
		ctx = context.WithValue(ctx, commandSubmissionKey{}, submission)
	}

	// If in exit command
	if line == "exit" || line == "/exit" {
		h.cancel()
		return nil
	}

	// Empty input (an image-only prompt is valid).
	if input.Empty() {
		return nil
	}

	// Whatever the input is, it runs against the engine: reconnect a session
	// closed while idle, and keep it from closing until the input is handled.
	leave, err := h.enterEngine(ctx)
	if err != nil {
		return err
	}
	defer leave()

	// shellLine is the shell script actually executed below. In shell mode it
	// is the line as typed; in prompt mode a "/command" is rewritten to its
	// builtin equivalent (".command") so it runs through the same path. The
	// span's content type follows suit so a command renders as a command rather
	// than as markdown.
	shellLine := line
	contentType := mode.ContentType()

	// Handle based on the mode captured when the command was submitted.
	if mode == modePrompt {
		if cmd, ok := h.slashCommand(line); ok {
			// A prompt-mode "/command" invokes the matching builtin without
			// leaving prompt mode, so session commands (e.g. /clear, /compact)
			// are available natively in the agent prompt.
			shellLine = cmd
			contentType = modeShell.ContentType()
		} else {
			// NB: no span in this case, just let the LLM APIs create the user/assistant
			// message spans

			llm, err := h.llm(ctx)
			if err != nil {
				return err
			}
			h.notePrompt(input.Summary())
			// The turn runs on whichever conversation the roster has
			// focused; Target is the one place that resolves.
			target := llm.Target()
			if err := target.WithPromptInput(ctx, input); err != nil {
				if errors.Is(err, errAgentRewound) {
					return nil
				}
				return err
			}
			_, selected := target.llmSnapshot()
			h.noteModel(selected.Model)
			return nil
		}
	}

	// Ensure we always see new telemetry for shell commands, rather than
	// "resurrecting" the same telemetry from previous commands
	if bag, err := baggage.Parse("repeat-telemetry=true"); err == nil {
		ctx = baggage.ContextWithBaggage(ctx, bag)
	}

	// Create a new span for this command
	var span trace.Span
	ctx, span = Tracer().Start(ctx, line,
		telemetry.Reveal(),
		trace.WithAttributes(
			attribute.String(telemetry.ContentTypeAttr, contentType),
		))
	var telemetryErr error
	defer telemetry.EndWithCause(span, &telemetryErr)
	defer func() {
		if errors.Is(rerr, context.Canceled) {
			span.SetAttributes(attribute.Bool(telemetry.CanceledAttr, true))
		} else {
			telemetryErr = rerr
		}
	}()

	// redirect stdio to the current span
	stdio := telemetry.SpanStdio(ctx, InstrumentationLibrary)
	defer stdio.Close() // ensure we send EOF this regardless so TUI can flush

	stdoutW := newTerminalWriter(stdio.Stdout.Write)
	// handle shell state
	stdoutW.SetProcessFunc(h.stateResolver(ctx))
	stderrW := newTerminalWriter(stdio.Stderr.Write)
	interp.StdIO(nil, stdoutW, stderrW)(h.runner)

	// Try to prevent the state store from chugging memory on possibly
	// long interactive sessions.
	// Note: This may not be worth it as items will already be pruned
	// when last used. We should only have orphans at this point if
	// there's a variable that gets reset with a different value and
	// that should hardly cause memory issues.
	defer h.state.Prune(ctx)

	if debugFlag {
		// requires `--debug -vvvv` and .debug` for full dump
		defer h.state.debug(ctx, h.Debug())
	}

	// Run shell command
	return h.run(ctx, strings.NewReader(shellLine), "")
}

// PromptMode reports whether the handler is currently in LLM prompt mode, so
// the frontend can frame the input to mirror the shaded user-message styling in
// scrollback. It satisfies the optional interface the pretty frontend probes.
func (h *shellCallHandler) PromptMode() bool {
	return h.mode == modePrompt
}

// slashCommand maps the curated agent commands to their shell implementations.
// Shell-only builtins remain available after /shell, not as accidental agent
// commands. Unknown input is handled by the caller.
func (h *shellCallHandler) slashCommand(line string) (string, bool) {
	name, ok := strings.CutPrefix(line, "/")
	if !ok {
		return "", false
	}
	if i := strings.IndexAny(name, " \t"); i >= 0 {
		name = name[:i]
	}
	if _, ok := agentCommandDescription(name); !ok {
		return "", false
	}
	if cmd, _ := h.BuiltinCommand("." + name); cmd == nil {
		return "", false
	}
	return "." + line[1:], true
}

func (h *shellCallHandler) Prompt(ctx context.Context, out idtui.TermOutput, fg termenv.Color) (string, func()) {
	sb := new(strings.Builder)

	sb.WriteString(termenv.CSI + termenv.ResetSeq + "m") // clear background

	var init func()

	switch h.mode {
	case modeShell:
		if def := h.GetDef(nil); def.HasModule() {
			sb.WriteString(out.String(def.Name).Bold().Foreground(termenv.ANSICyan).String())
			sb.WriteString(out.String(" ").String())
		}

		sb.WriteString(out.String(idtui.ShellPrompt).Bold().Foreground(fg).String())
		sb.WriteString(out.String(out.String(" ").String()).String())
	case modePrompt:
		// initialize LLM session if not already initialized. The prompt is empty
		// in this mode: the framed prompt input (see PromptFrame) frames the input
		// with over/underline rules and keeps it flush to the edge, and the model
		// is shown on the status line.
		llm, err := h.llmMaybe()
		if err != nil {
			sb.WriteString(out.String("error").Bold().Foreground(termenv.ANSIRed).String())
			sb.WriteString(out.String(" ").String())
		} else if llm == nil {
			init = func() {
				h.llm(ctx) //nolint:errcheck
			}
		}
	}

	return sb.String(), init
}

func (*shellCallHandler) Print(ctx context.Context, args ...any) error {
	hc := interp.HandlerCtx(ctx)
	_, err := fmt.Fprintln(hc.Stdout, args...)
	return err
}

func (h *shellCallHandler) AutoComplete(input string, cursorPos int) tuist.CompletionResult {
	if h.mode == modePrompt {
		// Find the word at the cursor for variable completion
		before := input[:cursorPos]
		wordStart := strings.LastIndexAny(before, " \t\n") + 1
		word := before[wordStart:]
		// Slash-command completion: a leading "/" at the very start of the line
		// offers the session builtins, shown without their "." prefix (e.g.
		// "/compact"), mirroring how they run in prompt mode.
		if wordStart == 0 && strings.HasPrefix(word, "/") {
			prefix := word[1:]
			var items []tuist.Completion
			for _, command := range agentCommandHelp {
				if strings.HasPrefix(command.name, prefix) {
					items = append(items, tuist.Completion{
						Label:  "/" + command.name,
						Detail: command.description,
					})
				}
			}
			slices.SortFunc(items, func(a, b tuist.Completion) int {
				return cmp.Compare(a.Label, b.Label)
			})
			return tuist.CompletionResult{
				Items:       items,
				ReplaceFrom: wordStart,
			}
		}
		if after, ok := strings.CutPrefix(word, "$"); ok {
			vars := h.runner.Vars
			var items []tuist.Completion
			for k := range vars {
				if strings.HasPrefix(k, after) {
					items = append(items, tuist.Completion{
						Label:  "$" + k,
						Detail: "variable",
					})
				}
			}
			return tuist.CompletionResult{
				Items:       items,
				ReplaceFrom: wordStart,
			}
		}
		// Path completion: a word starting with "@" references a host path to
		// hand to the agent (see attachReferences). Complete it against the host
		// filesystem, expanding a leading "~".
		if strings.HasPrefix(word, "@") {
			return tuist.CompletionResult{
				Items:       completeReferencePath(word[1:]),
				ReplaceFrom: wordStart,
			}
		}
		return tuist.CompletionResult{}
	}

	return (&shellAutoComplete{h}).Complete(input, cursorPos)
}

func (h *shellCallHandler) IsComplete(input string) bool {
	if h.mode == modePrompt {
		return true // LLM prompt mode always considers input complete
	}

	// Regular shell mode
	_, err := syntax.NewParser().Parse(strings.NewReader(input), "")
	if err != nil {
		if syntax.IsIncomplete(err) {
			// only return false here if it's incomplete
			return false
		}
	}
	return true
}

func (h *shellCallHandler) llmMaybe() (*LLMSession, error) {
	h.llmL.Lock()
	defer h.llmL.Unlock()
	return h.llmSession, h.llmErr
}

func (h *shellCallHandler) llm(ctx context.Context) (*LLMSession, error) {
	return h.initLLM(ctx, nil)
}

func (h *shellCallHandler) initLLM(ctx context.Context, initial *core.LLM) (*LLMSession, error) {
	return h.initLLMSession(ctx, initial, false)
}

func (h *shellCallHandler) initLLMSession(ctx context.Context, initial *core.LLM, restoring bool) (*LLMSession, error) {
	if s, e := h.llmMaybe(); s != nil || e != nil {
		return s, e
	}

	// initialize without the lock held
	var s *LLMSession
	var err error
	if restoring {
		s, err = newRestoringLLMSession(ctx, h.dag, h, h.frontend)
	} else {
		s, err = NewLLMSession(ctx, h.dag, h.llmModel, h, h.frontend, initial)
	}

	h.llmL.Lock()
	defer h.llmL.Unlock()

	if err != nil {
		slog.Error("failed to initialize LLM", "error", err)
		h.llmErr = err
		return nil, err
	}
	h.llmSession = s
	_, selected := s.Target().llmSnapshot()
	h.llmModel = selected.Model
	// Title generation is presentation only; persistence belongs to the trace.
	if h.generateSessionTitle {
		s.onStep = func(a *sessionAgent) {
			h.promptL.Lock()
			initialPrompt := h.initialPrompt
			h.promptL.Unlock()
			s.ensureTitle(a, initialPrompt)
		}
	}
	return h.llmSession, h.llmErr
}

func (h *shellCallHandler) KeyBindings(out idtui.TermOutput) []key.Binding {
	autoCompactHelp := "auto-compact"
	if h.llmSession != nil && h.llmSession.Target().ShouldAutocompact() {
		autoCompactHelp = out.String(autoCompactHelp).Foreground(termenv.ANSIGreen).String()
	}
	return []key.Binding{
		key.NewBinding(
			key.WithKeys("!"),
			key.WithHelp("!", "run shell"),
			idtui.KeyEnabled(h.mode == modePrompt),
		),
		key.NewBinding(
			key.WithKeys(">"),
			key.WithHelp(">", "run prompt"),
			idtui.KeyEnabled(h.mode == modeShell),
		),
		key.NewBinding(
			key.WithKeys("ctrl+t"),
			key.WithHelp("ctrl+t", "context"),
			idtui.KeyEnabled(h.llmSession != nil),
		),
		key.NewBinding(
			key.WithKeys("ctrl+x"),
			key.WithHelp("ctrl+x", autoCompactHelp),
			idtui.KeyEnabled(h.llmSession != nil),
		),
	}
}

func (h *shellCallHandler) ReactToInput(ctx context.Context, ev uv.KeyPressEvent, inputValue string, editing bool) func() {
	key := uv.Key(ev)
	switch {
	// A leading ">" / "!" switches mode, but only into a different one: in
	// the mode it would select, the key is just text, so a prompt can open
	// with a quote ("> ...") and a command with "!".
	case key.MatchString(">"):
		if inputValue == "" && h.mode != modePrompt {
			h.mode = modePrompt
			return func() {
				h.llm(ctx) // initialize LLM
			}
		}
	case key.MatchString("!"):
		if inputValue == "" && h.mode != modeShell {
			h.mode = modeShell
			return noop // handled, no async work
		}
	case key.MatchString("ctrl+t"):
		if h.llmSession != nil {
			// Run async: starting the server and querying the engine for the
			// sidebar/browser handoff must not block the input goroutine.
			return h.withEngine(ctx, func() {
				h.llmSession.ShowContextViz()
			})
		}
	case key.MatchString(debugServerHotkey):
		if h.llmSession != nil {
			// Run async, like ctrl+t: binding and shutting down the HTTP server
			// must not block the input goroutine.
			return func() {
				h.toggleDebugServer(ctx)
			}
		}
	case key.MatchString("ctrl+x"):
		if h.llmSession != nil {
			// Run async: ToggleAutocompact refreshes the status line, which
			// makes engine round-trips we don't want on the input goroutine.
			return h.withEngine(ctx, func() {
				h.llmSession.Target().ToggleAutocompact()
			})
		}
	case key.MatchString("ctrl+s"):
		if h.llmSession != nil {
			return h.withEngine(ctx, func() {
				// Export takes long enough to look like a hang; acknowledge the
				// keypress immediately, before the engine round-trips begin. On
				// success the post-sync UI refresh repaints (or clears) the
				// bubble; on failure the error below replaces it.
				h.frontend.SetSidebarContent(idtui.SidebarSection{
					Title:   "Changes",
					Content: termenv.String("saving to checkout...").Faint().String(),
				})
				if err := h.llmSession.Target().ExportChanges(ctx); err != nil {
					slog.Error("failed to export changes to local filesystem", "error", err.Error())
					h.frontend.SetSidebarContent(idtui.SidebarSection{
						Title:   "Changes",
						Content: termenv.String("SAVE ERROR: " + err.Error()).Foreground(termenv.ANSIRed).String(),
					})
				}
			})
		}
	case key.MatchString("ctrl+u"):
		if h.llmSession != nil {
			return h.withEngine(ctx, func() {
				// Same acknowledgment as ctrl+s: re-capturing the checkout is
				// slow, and the user needs to see the key registered.
				h.frontend.SetSidebarContent(idtui.SidebarSection{
					Title:   "Changes",
					Content: termenv.String("reloading from checkout...").Faint().String(),
				})
				if err := h.llmSession.Target().ResetWorkspace(ctx); err != nil {
					slog.Error("failed to reset agent workspace", "error", err.Error())
					h.frontend.SetSidebarContent(idtui.SidebarSection{
						Title:   "Changes",
						Content: termenv.String("RESET ERROR: " + err.Error()).Foreground(termenv.ANSIRed).String(),
					})
				}
			})
		}
	}
	return nil
}

// withEngine wraps a key's asynchronous work in enterEngine: work that reaches
// the engine reconnects a session closed while idle, and holds it open.
func (h *shellCallHandler) withEngine(ctx context.Context, work func()) func() {
	return func() {
		leave, err := h.enterEngine(ctx)
		if err != nil {
			slog.Error("could not reconnect to the engine", "error", err)
			return
		}
		defer leave()
		work()
	}
}

// Ctrl+Alt+P is intentionally absent from KeyBindings: it is an obscure debug
// chord, representable both as the legacy Meta-prefixed control byte and by the
// enhanced keyboard protocol understood by the current input stack.
const debugServerHotkey = "ctrl+alt+p"

func (h *shellCallHandler) toggleDebugServer(ctx context.Context) {
	h.debugServerL.Lock()
	defer h.debugServerL.Unlock()

	if h.debugServer != nil {
		if h.debugServerStop != nil {
			h.debugServerStop()
			h.debugServerStop = nil
		}
		if err := h.debugServer.Close(); err != nil {
			slog.Debug("failed to stop debug server", "error", err)
		}
		// Serve may not have registered the listener yet; close it directly.
		h.debugListener.Close()
		h.debugListener = nil
		h.debugServer = nil
		h.frontend.SetSidebarContent(idtui.SidebarSection{Title: "Debug"})
		return
	}

	srv, lis, err := startDebugServer("127.0.0.1:0")
	if err != nil {
		slog.Error("failed to start debug server", "error", err)
		h.frontend.SetSidebarContent(idtui.SidebarSection{
			Title:   "Debug",
			Content: "ERROR: " + err.Error(),
		})
		return
	}
	h.debugServer = srv
	h.debugListener = lis
	h.frontend.SetSidebarContent(idtui.SidebarSection{
		Title:   "Debug",
		Content: fmt.Sprintf("http://%s/debug/pprof/", lis.Addr()),
	})

	// Register cancellation without parking a goroutine for the server's whole
	// lifetime. Manual disable removes the callback before another toggle can
	// register one, so repeated enable/disable cycles do not accumulate waiters.
	h.debugServerStop = context.AfterFunc(ctx, func() {
		h.debugServerL.Lock()
		defer h.debugServerL.Unlock()
		if h.debugServer != srv {
			return
		}
		h.debugServerStop = nil
		if err := srv.Close(); err != nil {
			slog.Debug("failed to stop debug server", "error", err)
		}
		// Serve may not have registered the listener yet; close it directly.
		lis.Close()
		h.debugListener = nil
		h.debugServer = nil
		h.frontend.SetSidebarContent(idtui.SidebarSection{Title: "Debug"})
	})
}

func noop() {}

func (h *shellCallHandler) EncodeHistory(entry string) string {
	switch h.mode {
	case modePrompt:
		return ">" + entry
	case modeShell:
		return "!" + entry
	}
	return entry
}

func (h *shellCallHandler) DecodeHistory(entry string) string {
	if len(entry) > 0 {
		switch entry[0] {
		case '*':
			// Legacy format in history
			h.mode = modePrompt
			return entry[1:]
		case '>':
			h.mode = modePrompt
			return entry[1:]
		case '!':
			h.mode = modeShell
			return entry[1:]
		default:
			h.mode = modeUnset
		}
	}
	return entry
}

func (h *shellCallHandler) SaveBeforeHistory() {
	h.savedMode = h.mode
}

func (h *shellCallHandler) RestoreAfterHistory() {
	h.mode = h.savedMode
	h.savedMode = modeUnset
}

func newTerminalWriter(fn func([]byte) (int, error)) *terminalWriter {
	return &terminalWriter{
		fn: fn,
	}
}

// terminalWriter is a custom io.Writer that synchronously calls the handler's
// withTerminal on each write from the runner
type terminalWriter struct {
	mu sync.Mutex
	fn func([]byte) (int, error)

	// processFn is a function that can be used to process the incoming data
	// before writing to the terminal
	//
	// This can be used to resolve shell state just before printing to screen,
	// and make necessary API requests.
	processFn func([]byte) ([]byte, error)
}

func (o *terminalWriter) Write(p []byte) (n int, err error) {
	if len(p) == 0 {
		return 0, nil
	}
	if o.processFn != nil {
		r, err := o.processFn(p)
		if err != nil {
			return 0, err
		}
		p = r
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.fn(p)
}

// Shell state is piped between exec handlers and only in the end the runner
// writes the final output to the stdoutWriter. We need to check if that
// state needs to be resolved into an API request and handle the response
// appropriately. Note that this can happen in parallel if commands are
// separated with a '&'.
func (o *terminalWriter) SetProcessFunc(fn func([]byte) ([]byte, error)) {
	o.processFn = fn
}
