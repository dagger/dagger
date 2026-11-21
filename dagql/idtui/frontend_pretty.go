package idtui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/color"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"charm.land/lipgloss/v2"
	"github.com/adrg/xdg"
	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/huh"
	lipglossv1 "github.com/charmbracelet/lipgloss"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/cellbuf"
	"github.com/muesli/termenv"
	"github.com/pkg/browser"
	"github.com/vito/bubbline/history"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"golang.org/x/term"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/dagger/dagql/call/callpbv1"
	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/dagql/idtui/multiprefixw"
	"github.com/dagger/dagger/engine/agentcontrol"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/util/cleanups"
	telemetry "github.com/dagger/otel-go"

	"github.com/vito/tuist"
	"github.com/vito/tuist/teav1"
)

var historyFile = filepath.Join(xdg.DataHome, "dagger", "histfile")

var (
	ErrShellExited    = errors.New("shell exited")
	ErrInterrupted    = errors.New("interrupted")
	ErrNonInteractive = errors.New("interactive prompts are unavailable in report mode")
)

// windowSize replaces tea.WindowSizeMsg for terminal dimensions.
type windowSize struct {
	Width, Height int
}

// backgroundRequest communicates Background calls to the main run loop.
type backgroundRequest struct {
	cmd  ExecCommand
	raw  bool
	done chan error
}

type frontendPretty struct {
	tuist.Compo

	dagui.FrontendOpts

	// telemetryError records errors from the OTel telemetry pipeline.
	telemetryError atomic.Pointer[error]

	dag *dagger.Client

	// don't show live progress; just print a full report at the end
	reportOnly bool
	reportMu   sync.Mutex // protects state in reportOnly mode (no TUI event loop)

	// console, when set (DAGGER_TUI_CONSOLE=<addr>), serves the TUI over HTTP on
	// a headless terminal instead of attaching to a real one (frontend_console.go).
	console string
	// consoleTerm is the headless terminal backing console mode, kept so the
	// /resize endpoint can change its dimensions live.
	consoleTerm *tuist.HeadlessTerminal
	// consoleMu serializes all TUI access in console mode: the frontend is
	// single-goroutine (no event loop), so HTTP handlers and the background
	// dispatch pump must hold it while they Step and render.
	consoleMu sync.Mutex

	// updated by Run
	term        tuist.Terminal
	termStopped bool
	termStdin   io.Reader
	termStdinPW *io.PipeWriter
	tui         *tuist.TUI
	run         func(context.Context) (cleanups.CleanupF, error)
	runCtx      context.Context
	interrupt   context.CancelCauseFunc
	interrupted bool
	quitting    bool
	done        bool
	err         error
	cleanup     func()

	// ownsTerminal is set while the TUI draws on a real terminal, for
	// OwnsTerminal, which other goroutines call.
	ownsTerminal atomic.Bool

	// notifier raises desktop notifications (desktop_notify.go); nil when
	// disabled or not on a real terminal.
	notifier *desktopNotifier

	// lifecycle channels
	quit          chan struct{}
	backgroundReq chan backgroundRequest

	// updated by Shell
	shell          ShellHandler
	shellCtx       context.Context
	shellInterrupt context.CancelCauseFunc
	ranShell       bool // a shell ran, even once stopShell clears shell (see shellTranscript)
	promptFg       termenv.Color
	promptErr      error
	promptErrLabel *ErrorLabel
	queuedMsgLabel *QueuedMessageLabel
	agentRoster    *AgentRoster
	statusLine     *StatusLine
	statusLineData StatusLineData
	llmCostFn      LLMCostFunc
	llmToolsFn     LLMToolsProvider
	// openedURL is the Cloud URL SetCloudURL last announced, so that the
	// later sessions of one command's trace don't announce it again.
	openedURL      string
	openedURLMu    sync.Mutex
	// engineGate, when set, is what the frontend's own engine work goes
	// through (see SetEngineGate).
	engineGate func(context.Context) (*dagger.Client, func(), error)
	textInput      *tuist.TextInput
	promptFrame    *PromptFrame
	completionMenu *tuist.CompletionMenu
	keymapBar      *KeymapBar
	inputHistory   []string // raw encoded history entries (with mode prefix)
	historyIndex   int      // -1 = not browsing history
	historySaved   string   // saved input when browsing history

	// Measured prompt fills and Markdown rules use extended colors; other UI
	// colors continue to use profile's terminal palette.
	promptColorProfile termenv.Profile
	promptBaseColor    color.Color // OSC 11 may arrive before the capability reply
	terminalForeground color.Color // OSC 10, used for low-contrast Markdown rules
	promptBackground   promptBackground

	// Attachments stay out of text history and are owned by the current draft.
	promptImages     []PromptImage
	historyImages    []PromptImage
	imagePasteSeq    uint64
	imagePasting     bool
	imagePasteCancel context.CancelFunc
	clipboardImage   func(context.Context) (PromptImage, error)
	// turnsRunning counts the handler turns in flight. Prompt turns are no
	// longer serialized -- each runs server-side in its own agent runtime --
	// so several can overlap, and "is anything running" is a count, not a
	// flag.
	turnsRunning int
	// serialRunning marks a turn that occupies the handler's single
	// interpreter (a shell command, or a prompt-mode /command). Only those
	// take shellLock, and only those make a submitted message queue.
	serialRunning bool
	shellLock     sync.Mutex

	// agentDrafts holds the half-typed line of each agent the user has
	// focused, keyed by agent runtime handle: saved on blur, restored on focus,
	// so switching agents mid-sentence does not eat the sentence (§5.1).
	agentDrafts map[string]PromptInput
	// lastFocusedAgent is the agent focused before the current one, for the
	// tmux-style last-agent toggle: the two-agent ping-pong is the common
	// case, and a next/prev cycle is the wrong verb for it.
	lastFocusedAgent string
	// unaddressableAgents remembers agents whose handle could not be rebuilt
	// from the trace, so the roster can render them as read-only rather than
	// letting a failed rebuild look like a working entry.
	unaddressableAgents map[string]bool
	// unaddressableGen bumps whenever unaddressableAgents changes, so the
	// roster can tell its read-only marks are current without re-reading it.
	unaddressableGen uint64
	// pendingFocusAgent is the agent the client BELIEVES it has focused: the
	// destination of the most recent focus keypress, held until the handler
	// confirms it. Focus is retargeted on the shell goroutine, so between a
	// keypress and its completion TargetAgentID() still names the agent being
	// left -- and nav mode's [/] is meant to be tapped, so the next press
	// routinely lands inside that window. Reading the settled target there
	// would step from where focus has BEEN instead of where it is GOING.
	pendingFocusAgent string
	// focusInFlight is true while a FocusAgent request is out. Only one is
	// allowed at a time: the request attaches and re-points the handler's
	// target, so two of them racing could settle wherever finished last
	// rather than where the user walked to. Taps behind it coalesce, and
	// settleFocus issues one catch-up hop when it lands.
	focusInFlight bool
	// agentRosterState is what the strip last rendered, so the trace can push
	// updates into it without re-rendering every frame.
	agentRosterState AgentRosterView
	// agentRosterInputs is what agentRosterState was built from. The roster
	// is pushed on every span and log batch, and rebuilding it per batch
	// just to find it unchanged was most of the UI loop's time (and nearly
	// all of its garbage) once a session held many agents; while these
	// match, the entries cannot have changed and the rebuild is skipped.
	agentRosterInputs agentRosterInputs
	// agentRosterMemo is the roster model as of agentRosterMemoInputs: the
	// strip reads it several times per render, and every roster key reads it
	// too, so it is only rebuilt when an input changes.
	agentRosterMemo       *agentRosterModel
	agentRosterMemoInputs agentRosterInputs
	// lastRosterFocus is the focused agent as of the last roster update, so a
	// change of FOCUS can invalidate the view without the state flags -- which
	// also feed the roster above, and change far more often -- doing so too.
	lastRosterFocus string
	// agentStepsSeen is the roster notifyAgentSteps last walked. db.Agents()
	// returns the same slice until something it is built from changes, so
	// walking the same slice again could not find a new snapshot digest.
	agentStepsSeen []*dagui.AgentNode
	// agentSnapshots remembers the last conversation-snapshot digest seen per
	// agent, so telemetry ingestion can detect step boundaries (a fresh
	// commit) and push a per-step UI refresh to the handler rather than
	// leaving the status line and changes preview a whole turn stale.
	agentSnapshots map[string]string
	// The conversation currently promoted into the live tree, and the agent
	// it is scoped to (empty for the whole trace). Promotion is an ADD into
	// the host's RevealedSpans, so switching agents has to withdraw the
	// previous scope by hand -- these three remember exactly what to
	// withdraw. See promoteConversationLocked.
	promotedConversationAgent string
	promotedConversation      []*dagui.MessageNode
	promotedConversationHost  *dagui.Span

	// logProvider lazily fetches a span's logs on demand (e.g. on expand, or
	// when a failure is surfaced). The bool is whether to roll up descendant
	// logs (span.RollUpLogs). Set by 'dagger trace' to pull recorded logs per
	// span; nil for live runs. requestedLogs dedups so each span is fetched once
	// (until log_cache.go evicts it).
	logProvider   func(dagui.SpanID, bool)
	requestedLogs map[dagui.SpanID]bool
	// traceLogProviders route the requests for one trace's spans
	// (SetTraceLogProvider), ahead of logProvider. A resumed agent session
	// renders its archived trace beside its own live one, whose logs stream
	// in: a span of a trace with no provider is never requested.
	traceLogProviders map[dagui.TraceID]func(dagui.SpanID, bool)
	// deferredLogs holds log requests for spans not received yet -- unloaded,
	// or a placeholder a log record created -- whose roll-up decision (and
	// trace) is unknown until the span arrives.
	deferredLogs map[dagui.SpanID]bool
	// liveLogsTrace is the live session's trace while its display text is
	// read on demand (SetLiveLogs). Display text of its spans arriving on
	// LogExporter -- this process's own, which the store returns too -- is
	// dropped; what is read for it arrives on the exporter SetLiveLogs
	// returns.
	liveLogsTrace dagui.TraceID
	// liveRequests holds the live trace's requested spans, each with
	// whether it rolls up its descendants (LiveLogsCoverage).
	liveRequests map[dagui.SpanID]bool
	// logCache bounds the logs read on demand to what is shown, plus a few
	// recently shown (log_cache.go).
	logCache logCache
	// finalLogs makes the eager surfaced-failure fetch run in interactive
	// mode too, so the final render has what it shows (RequestFinalLogs).
	finalLogs bool

	// spanProvider lazily fetches a span's children on demand when the user
	// expands it (or it's surfaced/zoomed). Set by 'dagger trace' to fetch
	// deeper spans incrementally instead of loading the whole trace up front;
	// nil for live runs. requestedSpans dedups so each span is fetched once.
	spanProvider   func(dagui.SpanID)
	requestedSpans map[dagui.SpanID]bool

	// fold reads back the spans the DB folded (dagui.WithFold) from a live
	// session, once it serves span queries (SetSpanQuery); nil for a DB
	// that doesn't fold.
	fold *liveFold

	// supportProvider fetches spans the view holds only references to that
	// its rows' time breakdowns draw on (dagui.Span.TimeBreakdownSpans): what
	// a row waited on, which a trace loaded in parts may leave out. Without
	// them the row reads as working the whole time. nil for live runs, which
	// receive every span. requestedSupport dedups so each is fetched once.
	supportProvider  func([]dagui.SpanID)
	requestedSupport map[dagui.SpanID]bool

	// callProvider fetches the recipe closures of call digests this client
	// lacks (CallFetcher); nil unless the trace was loaded only in part.
	// requestedCalls dedups so each digest is asked for once, and
	// fetchingCalls holds those still being fetched.
	callProvider   func(digests, known []string) error
	requestedCalls map[string]bool
	fetchingCalls  map[string]bool

	// fetchWaiter, when set, blocks until in-flight background span/log fetches
	// have completed. The console settle calls it so a request reflects fetches
	// a zoom/expand triggered instead of returning mid-round-trip; nil for the
	// live TUI (which re-renders on arrival) and report mode.
	fetchWaiter func()

	// reportNestedLogLimit bounds how many log lines a *nested* row (depth > 0)
	// renders in report mode; 0 means unbounded, the default. Report renders
	// have no screen height to divide by, so an embedded report (a rendered
	// trace handed back as an LLM tool result) would otherwise inline every
	// line of every exec beneath it. The row at depth 0 is the thing the report
	// is *about* -- its own output stays whole -- while everything below it is
	// abridged to a tail, mirroring core's captured-log abridging.
	reportNestedLogLimit int

	// reportHideLogSpans suppresses the inline logs of specific rows in report
	// mode. It exists for one caller: core renders a scoped report ALONGSIDE
	// the target's own printed output (kept verbatim, unabridged), and the
	// report must not repeat what that section already shows. The caller knows
	// exactly which spans it printed, so it names them here rather than the
	// renderer guessing at "the root and its children".
	//
	// The span-tree's inline logs and, when it is one of them, the primary
	// span's output written after the report are suppressed; the roll-up
	// sections (TESTS' failing-case output, surfaced failures) render through
	// their own views and are unaffected.
	reportHideLogSpans map[dagui.SpanID]bool

	// reportScopedSubtree marks a report as scoped to one subtree (e.g. a
	// single LLM tool call) rather than describing the whole run. The
	// surfacing sections no longer need it -- they roll up relative to the
	// zoom (see surfaceRoot) -- so it now controls exactly two things: the TRACE
	// verdict header (the enclosing run's verdict, not the subtree's) and the
	// live-tree promotions, which would reshape the shared, cached DB around
	// the whole run instead of the subtree being reported on.
	reportScopedSubtree bool

	// reportHideSpanTree suppresses the span-tree body of a report: the
	// surfaced sections (CHECKS, TESTS, SERVICES, CONVERSATION, generators)
	// and the target's own output still render, the raw progress rows don't.
	//
	// It exists for the LLM tool-call result, whose reader wants the OUTPUT
	// its tool produced plus what was SURFACED beneath it -- not a rendering
	// of every dagql call the call happened to make.
	reportHideSpanTree bool

	// reportHideConversation lets a caller replace the transcript with a summary.
	reportHideConversation bool

	// reportPrimary overrides the primary span for this render WITHOUT
	// touching the shared DB. A report is scoped by pointing it at a root
	// span; doing that by mutating db.PrimarySpan (as this used to) leaves
	// one render's scope behind on a DB that other renders share. See
	// frontendPretty.primarySpan.
	reportPrimary dagui.SpanID

	// updated as events are written
	db           *dagui.DB
	logs         *prettyLogs
	eof          bool
	backgrounded bool
	autoFocus    bool
	rowsView     *dagui.RowsView
	rows         *dagui.Rows
	pressedKey   string
	pressedKeyAt time.Time

	// set when authenticated to Cloud
	cloudURL string

	// traceID is the trace being rendered, set by 'dagger trace' so surfaced
	// failure logs can point at '<traceCommand> <trace> --log' for the full,
	// untruncated output. Empty for live runs (no follow-up command applies).
	traceID string
	// traceCommand is the command that reads traceID from the source it was
	// opened from ('dagger trace' or 'dagger cloud traces view'); see
	// traceViewCommand.
	traceCommand string

	// ciMeta is the trace's source commit / CI change, set by 'dagger trace' from
	// the Cloud trace metadata so the report can suggest re-run commands scoped to
	// the exact commit. Nil for live/local runs, where only a local 'dagger check'
	// applies.
	ciMeta *ciContext

	// pinnedZoom is an explicitly requested zoom (e.g. 'dagger trace
	// --span/--check/--test') that persists into the final, non-interactive
	// render, where an ordinary zoom is otherwise reset to the primary span.
	pinnedZoom dagui.SpanID

	// TUI state/config
	spinnerEpoch     time.Time // shared epoch so all spinners animate in sync
	profile          termenv.Profile
	window           windowSize // terminal dimensions
	contentWidth     int
	browserBuf       *strings.Builder // logs if browser fails
	finalRender      bool             // whether we're doing the final render
	claims           *renderClaims
	stdin            io.Reader // used by backgroundMsg for running terminal
	writer           io.Writer
	tuiTerm          tuist.Terminal
	terminalTitle    string
	terminalTitleSet bool

	// notification bubbles (single overlay with a Container of bubbles), aka
	// the HUD
	notifications         map[string]*NotificationBubble // keyed by section title
	notificationContainer *tuist.Container
	notificationOverlay   *tuist.OverlayHandle
	notificationsHidden   bool
	// hudWidth is the HUD overlay's current width (see syncHUDWidth).
	hudWidth int
	// keymapBubble lists every available key in the HUD while shown (see
	// toggleKeymap). It is pinned first so taller bubbles can't push it off.
	keymapBubble *NotificationBubble

	// messages to print before the final render
	msgPreFinalRender strings.Builder

	// Prompt forms are serialized through one active request and a FIFO. Each
	// mounted form owns a scoped Tuist focus handle so teardown can restore the
	// exact component that was focused before it was presented.
	activeForm   *activePromptForm
	pendingForms []*promptFormRequest

	// Pending approvals, oldest first. Unlike forms they are not serialized
	// and only take focus with the row they render under: each renders under
	// the call that requested it (see approval.go).
	approvals    []*pendingApproval
	approvalSeq  uint64
	approvalsGen uint64
	// approvalsLeftAt is the row whose approvals the user left with esc (or
	// whose row a search landed on): they stay folded, and the row keeps its
	// own keys, until the cursor moves to another row.
	approvalsLeftAt dagui.SpanID
	// progressWindow is the [start, end) range of the last rendered progress
	// lines that is on screen, and progressTopGaps the gaps between its top
	// trees: together they tell whether an approval's row scrolled away.
	progressWindow  [2]int
	progressTopGaps []int

	// zoomedLogSegments holds the pieces the zoomed span's logs are split
	// into to interleave them with its top-level trees (see
	// renderZoomedLogSegments).
	zoomedLogSegments map[zoomedLogSegmentKey]*zoomedLogSegment
	// interleavedLogs is, for the frame being rendered, the zoomed span's
	// logs that renderProgressLines interleaves with the top-level trees;
	// nil when it doesn't.
	interleavedLogs *Vterm

	// track whether we've already spawned the run function
	spawned bool

	// per-span tree components for incremental rendering
	spanTrees      map[dagui.SpanID]*SpanTreeView
	topTrees       []*SpanTreeView // top-level tree views, ordered
	statusSpinners map[dagui.SpanID]*tuist.Spinner
	durationViews  map[dagui.SpanID]*DurationView
	// testOwnerTrees is the subset of spanTrees whose spans own an inline
	// TESTS rollup (checks and LLM tool calls), which test updates re-render.
	// Kept alongside spanTrees so they don't have to scan the whole session.
	testOwnerTrees map[dagui.SpanID]*SpanTreeView
	// treeSync tracks which of spanTrees the last syncSpanTreeState reached.
	treeSync treeSync

	// per-span inline log components. A LogsView owns the fetch (on mount) and
	// the render of a span's inline logs, so the expensive Vterm.View() is
	// memoized across unrelated parent repaints (spinner ticks, focus moves).
	logsViews     map[logsViewKey]*LogsView
	renderVersion uint64 // bumped on global render config changes (verbosity, zoom)

	// dangHighlightPending is set once a Dang snippet rendered plain while
	// Dang's highlighter warmed up; the rows re-render when it's ready.
	dangHighlightPending bool
	// codeStreams holds the highlights of tool calls' code bodies streaming
	// in, by tool-call span (see streamingHighlight).
	codeStreams map[dagui.SpanID]*codeStreamHighlight

	// rewindsKey fingerprints the set of messages rewinds have abandoned as
	// of the last recalculation, so a change to it can bump renderVersion
	// (see syncRewindsLocked).
	rewindsKey string

	// progressExpanded tracks rows whose completed-transfer roll-up has
	// been expanded into individual rows (the "p" keybind, distinct from
	// regular tree expansion).
	progressExpanded map[dagui.SpanID]bool

	// viewDirty is set when DB data changes (ExportSpans, LogExport) and
	// cleared by recalculateViewLocked in Render. This coalesces multiple
	// data updates into a single recalculate per render frame.
	viewDirty bool

	// testsDirty and testLogSpans defer test view updates to the next frame
	// the way viewDirty defers recalculation: testsDirty when span batches or
	// a resize may have changed any test view (updateTestViews), testLogSpans
	// when log batches only touched the views above those spans
	// (updateTestViewsForLogs). See flushTestViews.
	testsDirty   bool
	testLogSpans map[dagui.SpanID]struct{}

	// search state (Vim-style "/" search)
	searchQuery          string           // confirmed search string
	searchInput          *tuist.TextInput // the "/" prompt input while search is active
	searchFocus          *tuist.FocusHandle
	searchMatches        []searchMatch         // ordered list of all matches
	searchMatchSpans     map[dagui.SpanID]bool // fast lookup: does this span have any match?
	prevSearchMatchSpans map[dagui.SpanID]bool // previous frame's matchSpans for diff-based dirtying
	searchIdx            int                   // current match index (-1 = none)
	// logSearches search the sources of logs read on demand, keyed like the
	// log providers (SetLogSearch); searchRemote holds the spans their
	// search found the query in, for the search searchGen numbers;
	// searchPartial is set when a source's search stopped early, and
	// searchUnplaced counts its hits in spans the view cannot place.
	logSearches    map[dagui.TraceID]LogSearchFunc
	searchRemote   map[dagui.SpanID]bool
	searchGen      uint64
	searchPartial  bool
	searchUnplaced int
	// searchFoldedMore counts the folded spans whose name matches past
	// what the search reads back (foldSearchLimit): while there are any,
	// its match count is a lower bound.
	searchFoldedMore int
	// searchFoldedLost counts the folded spans whose name matches that
	// can't be read back anymore (liveFold.gone).
	searchFoldedLost int
	// searchNames memoizes the spans whose name matches the search, until
	// the query or the DB's spans change (see searchNameMatches).
	searchNames struct {
		query string
		db    *dagui.DB
		at    uint64
		spans []*dagui.Span
	}

	// test view state
	testsMode        bool
	testsReturnSpan  dagui.SpanID
	testsFocus       *tuist.FocusHandle
	fullscreenTests  *TestView
	testViews        map[dagui.SpanID]*TestView
	orphanTests      *TestView
	orphanViewMemo   orphanViewMemo
	testSpanChildren map[dagui.SpanID]*TestSpanChildrenView

	// fullscreen log pager state
	logPager       *LogPagerView
	logPagerFocus  *tuist.FocusHandle
	logSearchInput *tuist.TextInput

	// fullscreen diff viewer state, browsing the Diffs of the HUD section
	// titled diffViewerTitle (see toggleDiffViewer)
	diffViewer      *DiffViewer
	diffViewerFocus *tuist.FocusHandle
	diffViewerTitle string
	// diffViewerFromInput records that the prompt had focus when the viewer
	// opened, to return it there on close.
	diffViewerFromInput bool
	// hudHiddenBeforeDiffs is the HUD preference the viewer overrode, to
	// restore on close.
	hudHiddenBeforeDiffs bool
	// sectionAwaitAgent is the agent focus last moved to, until a section
	// describing it arrives (see sectionStale).
	sectionAwaitAgent string

	// logStream holds logs a caller streams in whole (OpenLogStream), for a
	// span whose rolled-up output the per-span log buffers can't show.
	logStream *logStream

	// commandView replaces the generic trace screen when a command wants to
	// own the semantic layout while embedding reusable trace components.
	commandView       CommandView
	commandViewHandle *commandViewHandle
	spanLists         map[*SpanListView]struct{}
	logSearchFocus    *tuist.FocusHandle
}

// Verify interface compliance at compile time.
var (
	_ tuist.Component   = (*frontendPretty)(nil)
	_ tuist.Interactive = (*frontendPretty)(nil)
	_ tuist.Mounter     = (*frontendPretty)(nil)
)

var _ CommandFrontend = (*frontendPretty)(nil)

var _ TerminalOwner = (*frontendPretty)(nil)

// OwnsTerminal reports whether the TUI is drawing on a real terminal. Report
// mode and the headless console never do.
func (fe *frontendPretty) OwnsTerminal() bool {
	return fe.ownsTerminal.Load()
}

// Live reports whether command components are being rendered interactively.
// Report mode still uses their final rendering, but cannot surface forms or
// transient login instructions.
func (fe *frontendPretty) Live() bool {
	return !fe.reportOnly
}

type commandViewContext struct {
	fe *frontendPretty
}

func (ctx commandViewContext) SpanList(root func() dagui.SpanID, include func() []dagui.SpanID) *SpanListView {
	return newSpanListView(ctx.fe, root, include)
}

type commandViewHandle struct {
	fe *frontendPretty
}

func (h *commandViewHandle) Update(fn func()) {
	if h == nil || h.fe == nil {
		return
	}
	h.fe.dispatch(func() {
		if fn != nil {
			fn()
		}
		if h.fe.commandView != nil {
			h.fe.commandView.Update()
		}
		h.fe.refreshKeymap()
		h.fe.Update()
	})
}

// SetView installs a command-owned body in the pretty frontend. Calls are
// serialized with telemetry updates and rendering by the Tuist event loop.
func (fe *frontendPretty) SetView(factory ViewFactory) ViewHandle {
	handle := &commandViewHandle{fe: fe}
	fe.dispatch(func() {
		fe.commandViewHandle = handle
		if factory == nil {
			fe.commandView = nil
		} else {
			fe.commandView = factory(commandViewContext{fe: fe})
		}
		if fe.commandView != nil {
			if _, interactive := fe.commandView.(tuist.Interactive); interactive {
				fe.tui.SetFocus(fe.commandView)
			}
		}
		fe.Update()
	})
	return handle
}

// treePrefix holds pre-computed prefix strings for a SpanTreeView.
// These are set by the parent SpanTreeView when rendering its children.
// By computing prefixes top-down through the tree, we avoid the stale-prefix
// problem that occurred when each row walked up the TraceRow parent chain
// independently.
type treePrefix struct {
	// step is the prefix for the step title line (ancestor bars + connector).
	// e.g., "│ ├╴" for a non-last child at depth 2.
	step string
	// cont is the prefix for continuation lines (ancestor bars + bar/space).
	// e.g., "│ │ " for a non-last child at depth 2.
	cont string
	// forChildren is the accumulated ancestor bars to pass to this node's
	// children. Equal to cont (the parent's column continues for children).
	forChildren string
	// contWidth is the visual width of cont (for available width calculation).
	contWidth int
}

// SpanTreeView is a tuist component that renders a TraceTree node and its
// children recursively. This is the tree-based replacement for SpanRowView.
//
// The parent SpanTreeView computes and sets the prefix strings for each
// child before calling RenderChild. When a parent's status changes, it
// re-renders, recomputing child prefixes — so prefixes are always fresh.
//
// Children that haven't changed return cached results from RenderChild.
// The parent just concatenates cached child lines, which is O(pointers).
type spanTreeScope struct {
	rowsView  *dagui.RowsView
	rows      *dagui.Rows
	opts      dagui.FrontendOpts
	spanTrees map[dagui.SpanID]*SpanTreeView
	treeSync  treeSync
}

// treeSync tracks which SpanTreeViews in a set of span trees the last sync
// pass reached, so pruneSpanTrees can drop the rest.
type treeSync struct {
	epoch  uint64 // bumped at the start of each pass
	synced int    // trees the pass reached
}

func (ts *treeSync) begin() {
	ts.epoch++
	ts.synced = 0
}

type SpanTreeView struct {
	tuist.Compo
	fe     *frontendPretty
	spanID dagui.SpanID
	scope  *spanTreeScope

	// syncEpoch is the treeSync epoch of the last pass that reached this
	// tree; a tree a pass didn't reach is no longer mounted (see
	// pruneSpanTrees).
	syncEpoch uint64

	// finalRender and renderVersion are synced from frontendPretty before
	// rendering. Render reads these instead of relying on hidden frontend state
	// so Tuist knows when this component's cached output is invalid.
	finalRender   bool
	renderVersion uint64

	// parent points to the parent SpanTreeView (nil for top-level nodes).
	parent *SpanTreeView
	// tree is the TraceTree this view renders, set by whoever syncs it (see
	// syncTreeNodeInScope).
	tree *dagui.TraceTree
	// indexInParent is this node's position in parent.children (or in
	// fe.topTrees for top-level nodes).
	indexInParent int

	// prefix holds the pre-computed indentation from ancestors.
	// Set by the parent before RenderChild is called.
	prefix treePrefix

	// children are the expanded child SpanTreeViews, ordered.
	children []*SpanTreeView
	// childMap indexes children by span ID for reuse across renders.
	childMap map[dagui.SpanID]*SpanTreeView

	// statusSpinners are inline spinner components owned by this rendered
	// occurrence of a span tree. They are keyed by the status span ID because a
	// row can also summarize running effect spans in its title.
	statusSpinners map[dagui.SpanID]*tuist.Spinner

	// durationViews are inline, self-updating duration components owned by this
	// rendered occurrence of a span tree, keyed by span ID (a row can summarize
	// running effect spans in its title). They are only mounted for running rows
	// in viewport-clipped views; flowing output must remain inert in scrollback.
	durationViews map[dagui.SpanID]*DurationView

	// childrenGapPrefix is the prefix for gap lines between this node's
	// children. It shows all ancestor bars + this node's own bar column.
	// Computed by syncTreeNode. Unlike a child's prefix.cont (which omits
	// the parent bar for last children), this always shows the parent bar.
	childrenGapPrefix string

	// focused tracks whether this span is the currently focused span.
	// Synced by tuist's SetFocus → SetFocused callback.
	focused bool

	// debugged tracks whether debug info is shown for this span.
	// Toggled by the "?" key.
	debugged bool

	// Render metadata — set during Render() for focus-line lookup.
	// These are output-derived values, not input state that drives rendering.
	selfLineCount   int   // lines from self content (before children)
	childGapCounts  []int // gap line count before each child
	childLineCounts []int // total line count from each child's RenderChild
	// approvalLines records where each inline approval's first line sits,
	// relative to this tree's first line.
	approvalLines map[*pendingApproval]int
}

var _ tuist.Component = (*SpanTreeView)(nil)
var _ tuist.Focusable = (*SpanTreeView)(nil)
var _ tuist.Dismounter = (*SpanTreeView)(nil)

// SetFocused is called by tuist when this component gains or loses focus.
// This is O(1) — only the old and new focused components are notified.
func (s *SpanTreeView) SetFocused(_ tuist.Context, focused bool) {
	if s.focused != focused {
		s.focused = focused
		s.Update()
	}
}

func (s *SpanTreeView) OnDismount() {
	s.focused = false
}

// Render produces the lines for this span tree node and its children.
// Prefix, child, and focus state is synced by the owning tree renderer before
// RenderChild reaches this component.
func (s *SpanTreeView) Render(ctx tuist.Context) {
	rows := s.rows()
	if rows == nil {
		return
	}
	row := rows.BySpan[s.spanID]
	if row == nil {
		return
	}

	maxLiteralWidth := s.fe.contentWidth / 2
	if s.scope != nil && ctx.Width > 0 {
		maxLiteralWidth = ctx.Width / 2
	}
	r := newRenderer(s.fe.db, maxLiteralWidth, s.frontendOpts(), s.finalRender)
	if !s.finalRender {
		r.enableCallSimplification(ctx.Width)
	}
	visualFocused := s.focused && !s.finalRender

	s.selfLineCount = 0

	// Render the title (renderStep) into a separate buffer so we can
	// apply search highlighting to it without double-highlighting the
	// vterm log output (which handles its own highlighting via
	// SearchQuery/SearchCurrentRow).
	titleBuf := new(strings.Builder)
	titleOut := NewOutput(titleBuf, termenv.WithProfile(s.fe.profile))
	r.indentFunc = s.indentFunc(titleOut)
	s.fe.renderStep(ctx, titleOut, r, row, s, visualFocused)
	titleText := titleBuf.String()
	// A rewind marker and the messages it abandoned are each exactly the one
	// line renderStep produced: no prompt card padding, and none of the
	// extras below.
	rewound := row.Span.AgentRewindMarker() || s.fe.db.SupersededBy(row.Span) != nil
	if titleText != "" {
		titleLines := strings.Split(strings.TrimSuffix(titleText, "\n"), "\n")
		// Highlight search matches in title lines only (not logs).
		if s.fe.searchQuery != "" && s.fe.searchMatchSpans[row.Span.ID] {
			style := matchHighlight
			if s.fe.searchIdx >= 0 && s.fe.searchIdx < len(s.fe.searchMatches) {
				cm := s.fe.searchMatches[s.fe.searchIdx]
				if cm.spanID == row.Span.ID && cm.logRow == -1 {
					style = currentMatchHighlight
				}
			}
			for i, line := range titleLines {
				titleLines[i] = highlightANSI(line, s.fe.searchQuery, style)
			}
		}
		if !rewound {
			titleLines = s.fe.padUserPrompt(row, titleLines)
		}
		s.selfLineCount += len(titleLines)
		ctx.Lines(titleLines...)
	}

	if !rewound {
		// An abandoned message is its one collapsed line: no logs, errors or
		// inline reports beneath it — the model no longer has any of it, and
		// the zoomed view still reaches it for anyone who does. Its subtree
		// still renders (collapsed the same way), so the rows navigation
		// walks are the rows on screen.
		s.renderRowExtras(ctx, r, row, visualFocused)

		// A pending approval this row's call is blocked on sits right
		// beneath it, where the user navigates to answer it.
		if approvals := s.renderInlineApprovals(ctx, r, row, s.selfLineCount); len(approvals) > 0 {
			s.selfLineCount += len(approvals)
			ctx.Lines(approvals...)
		}
	}

	// Render children (already synced by syncSpanTreeState).
	s.childGapCounts = s.childGapCounts[:0]
	s.childLineCounts = s.childLineCounts[:0]
	for _, child := range s.children {
		// Gap line between children — uses parent's gap prefix (which always
		// shows the parent bar), not the child's prefix.cont (which omits
		// the parent bar for the last child).
		var gapCount int
		childRow := rows.BySpan[child.spanID]
		if childRow != nil {
			gaps := s.fe.renderTreeGap(r, childRow, s.childrenGapPrefix)
			gapCount = len(gaps)
			ctx.Lines(gaps...)
		}

		childCtx := ctx
		childCtx.Width = ctx.Width - child.prefix.contWidth
		result := s.RenderChildResult(childCtx, child)
		ctx.Lines(result.Lines...)

		s.childGapCounts = append(s.childGapCounts, gapCount)
		s.childLineCounts = append(s.childLineCounts, len(result.Lines))
	}
}

// renderRowExtras renders what follows a row's title: inline test, check,
// generator and service reports, its own inline logs, and the rest (errors,
// debug).
func (s *SpanTreeView) renderRowExtras(ctx tuist.Context, r *renderer, row *dagui.TraceRow, visualFocused bool) {
	// A tool call's CHECKS rollup nests each check's tests, so render it first,
	// under forked claims, and leave its TESTS rollup just the cases the checks
	// didn't represent -- tests the tool ran outside any check, or under a
	// check condensed away to fit the screen. Tests still print first. A check
	// row keeps its original order: its TESTS rollup claims first.
	var inlineChecks []string
	var testsExclude *renderClaims
	if row.Span.LLMTool != "" {
		testsExclude = s.fe.withForkedClaims(func() {
			inlineChecks = s.renderInlineChecks(ctx, r, row)
		})
		testsExclude.commit()
	}

	// Whether the row rolls up what it ran -- its checks, tests or
	// generators: a tool call's raw result, which reports the same, then
	// stays out of its collapsed row. A SERVICES rollup doesn't: what a call
	// returns of the services it started (an endpoint, say) isn't in it.
	var rolledUp bool
	if inlineTests := s.renderInlineTests(ctx, r, row, testsExclude); len(inlineTests) > 0 {
		rolledUp = true
		s.selfLineCount += len(inlineTests)
		ctx.Lines(inlineTests...)
	}

	if row.Span.LLMTool == "" {
		inlineChecks = s.renderInlineChecks(ctx, r, row)
	}
	if len(inlineChecks) > 0 {
		rolledUp = true
		s.selfLineCount += len(inlineChecks)
		ctx.Lines(inlineChecks...)
	}

	if inlineGenerators := s.renderInlineGenerators(ctx, r, row); len(inlineGenerators) > 0 {
		rolledUp = true
		s.selfLineCount += len(inlineGenerators)
		ctx.Lines(inlineGenerators...)
	}

	if inlineServices := s.renderInlineServices(ctx, r, row); len(inlineServices) > 0 {
		s.selfLineCount += len(inlineServices)
		ctx.Lines(inlineServices...)
	}

	// Render this row's own inline logs via its memoized LogsView child, so the
	// expensive Vterm.View() is skipped on unrelated parent repaints.
	if inlineLogs := s.renderInlineLogs(ctx, r, row, visualFocused, rolledUp); len(inlineLogs) > 0 {
		s.selfLineCount += len(inlineLogs)
		ctx.Lines(inlineLogs...)
	}

	// Render the rest (errors, debug) into a separate buffer.
	// Log highlighting is handled by the Vterm's own SearchQuery state,
	// so we do NOT apply highlightANSI to these lines.
	restBuf := new(strings.Builder)
	restOut := NewOutput(restBuf, termenv.WithProfile(s.fe.profile))
	r.indentFunc = s.indentFunc(restOut)
	s.fe.renderRowContentRest(ctx, restOut, r, row, "", s, visualFocused)
	restText := restBuf.String()
	if restText != "" {
		restLines := strings.Split(strings.TrimSuffix(restText, "\n"), "\n")
		s.selfLineCount += len(restLines)
		ctx.Lines(restLines...)
	}
}

// inlineReportPrefix is the per-line prefix for a row's inline rollups (TESTS,
// CHECKS, GENERATORS): the row's tree indent, then its bold status pipe. In
// shell mode a tool call's title sits two cells in (behind the focus cue
// column, see renderStep), so the pipe shifts over to line up with the faint
// dot in front of the tool name -- the same column its log gutter uses (see
// logLinePrefixes) -- rather than hanging two columns to its left.
func (s *SpanTreeView) inlineReportPrefix(r *renderer, row *dagui.TraceRow) string {
	prefixBuf := new(strings.Builder)
	prefixOut := NewOutput(prefixBuf, termenv.WithProfile(s.fe.profile))
	r.indentFunc = s.indentFunc(prefixOut)
	r.fancyIndent(prefixOut, row, false, false)
	if s.fe.shellToolRow(row) {
		fmt.Fprint(prefixOut, "  ")
	}
	pipe := prefixOut.String(VertBoldBar).Foreground(restrainedStatusColor(row.Span))
	if s.focused {
		pipe = hl(pipe)
	}
	fmt.Fprint(prefixOut, pipe.String())
	fmt.Fprint(prefixOut, " ")
	return prefixBuf.String()
}

// shellToolRow reports whether a row is a tool call drawn by the shell
// transcript, whose title renders as "  • name" (focus cue column, faint dot,
// then the name) rather than the tree's toggler + status icon.
func (fe *frontendPretty) shellToolRow(row *dagui.TraceRow) bool {
	return fe.shellTranscript() && row.Span.LLMTool != ""
}

// shellTranscript reports whether conversation rows take the shell
// transcript's layout: a two-cell cue column, padded prompt cards, and tool
// calls indented under their reply. It holds while a shell is live and for
// the final render after one ran, so the transcript printed on exit matches
// the one the session showed.
func (fe *frontendPretty) shellTranscript() bool {
	if fe.finalRender {
		return fe.ranShell
	}
	return fe.shell != nil
}

func (s *SpanTreeView) rows() *dagui.Rows {
	if s.scope != nil {
		return s.scope.rows
	}
	return s.fe.rows
}

func (s *SpanTreeView) frontendOpts() dagui.FrontendOpts {
	if s.scope != nil {
		return s.scope.opts
	}
	return s.fe.FrontendOpts
}

// indentFunc returns a fancyIndent override that uses the pre-computed prefix.
// It only applies to the SpanTreeView's own span; other rows (e.g., synthetic
// rows from renderErrorCause) return false to fall through to the original
// fancyIndent which walks the row's parent chain.
func (s *SpanTreeView) indentFunc(out TermOutput) func(TermOutput, *dagui.TraceRow, bool, bool) bool {
	return func(o TermOutput, row *dagui.TraceRow, selfBar, selfHoriz bool) bool {
		// Only use tree prefix for our own span. Other rows (synthetic
		// rootCauseRows, etc.) need the original parent-chain walk.
		if row.Span.ID != s.spanID {
			return false
		}
		if selfHoriz {
			fmt.Fprint(o, s.prefix.step)
		} else if selfBar {
			fmt.Fprint(o, s.prefix.cont)
			// Also render self bar (for multi-line call args)
			span := row.Span
			color := restrainedStatusColor(span)
			var symbol string
			if row.ShowingChildren && !row.Span.Reveal {
				symbol = VertBar
			} else {
				symbol = " "
			}
			fmt.Fprint(o, out.String(symbol+" ").Foreground(color).Faint())
		} else {
			fmt.Fprint(o, s.prefix.cont)
		}
		return true
	}
}

// computeChildPrefix computes the prefix for a child at the given position.
func (s *SpanTreeView) computeChildPrefix(out TermOutput, hasNext bool) treePrefix {
	rows := s.rows()
	if rows == nil {
		return treePrefix{}
	}
	row := rows.BySpan[s.spanID]
	if row == nil {
		return treePrefix{}
	}
	span := row.Span
	color := restrainedStatusColor(span)

	var connector, bar string
	if len(span.RevealedSpans.Spans()) > 0 || span.Reveal {
		// Revealed spans are visually indented beneath their parent,
		// not connected with tree lines.
		connector = "  "
		bar = "  "
	} else if hasNext {
		connector = out.String(VertRightBar + HorizHalfLeftBar).Foreground(color).Faint().String()
		bar = out.String(VertBar + " ").Foreground(color).Faint().String()
	} else {
		connector = out.String(CornerBottomLeft + HorizHalfLeftBar).Foreground(color).Faint().String()
		bar = "  "
	}

	return treePrefix{
		step:        s.prefix.forChildren + connector,
		cont:        s.prefix.forChildren + bar,
		forChildren: s.prefix.forChildren + bar,
		contWidth:   s.prefix.contWidth + 2,
	}
}

// getOrCreateSpanTree returns the main SpanTreeView for the given span ID,
// creating one if it doesn't exist.
func (fe *frontendPretty) getOrCreateSpanTree(spanID dagui.SpanID) *SpanTreeView {
	return fe.getOrCreateSpanTreeInScope(spanID, nil)
}

// getOrCreateSpanTreeInScope returns the SpanTreeView for the given span ID in
// the given scope. Each scope owns its own component instances; a Tuist
// component must never be rendered in multiple places at once.
func (fe *frontendPretty) getOrCreateSpanTreeInScope(spanID dagui.SpanID, scope *spanTreeScope) *SpanTreeView {
	spanTrees := fe.spanTrees
	if scope != nil {
		if scope.spanTrees == nil {
			scope.spanTrees = make(map[dagui.SpanID]*SpanTreeView)
		}
		spanTrees = scope.spanTrees
	} else if spanTrees == nil {
		fe.spanTrees = make(map[dagui.SpanID]*SpanTreeView)
		spanTrees = fe.spanTrees
	}

	st, ok := spanTrees[spanID]
	if !ok {
		st = &SpanTreeView{
			fe:     fe,
			spanID: spanID,
			scope:  scope,
		}
		spanTrees[spanID] = st
		if scope == nil {
			fe.trackTestOwnerTree(spanID, st)
		}
	}
	return st
}

// ownsInlineTests reports whether span's row renders an inline TESTS rollup of
// the tests beneath it.
func ownsInlineTests(span *dagui.Span) bool {
	return span != nil && (span.CheckName != "" || span.LLMTool != "")
}

// trackTestOwnerTree records st, the main trace's SpanTreeView for id, in
// testOwnerTrees if its span owns inline tests.
func (fe *frontendPretty) trackTestOwnerTree(id dagui.SpanID, st *SpanTreeView) {
	if fe.db == nil || !ownsInlineTests(fe.db.Spans.Map[id]) {
		return
	}
	if fe.testOwnerTrees == nil {
		fe.testOwnerTrees = make(map[dagui.SpanID]*SpanTreeView)
	}
	fe.testOwnerTrees[id] = st
}

type statusIconHost interface {
	RenderChildInline(tuist.Context, tuist.Component) string
	spinnerForStatus(dagui.SpanID) *tuist.Spinner
	durationForStatus(dagui.SpanID) *DurationView
}

// rowWaitsInterval is how often the live view brings the waiting below rows
// up to date (dagui.DB.UpdateRowWaits). It runs on the event loop, which
// draws and takes input too, so it works in slices of rowWaitsSlice, yielding
// rowWaitsYield between them; the durations ticking meanwhile read the last
// result.
const (
	rowWaitsInterval = time.Second
	rowWaitsSlice    = 20 * time.Millisecond
	rowWaitsYield    = 20 * time.Millisecond
)

// startRowWaits keeps the waiting below rows up to date while the view runs.
func (fe *frontendPretty) startRowWaits() (stop func()) {
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		ticker := time.NewTicker(rowWaitsInterval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
			}
			for {
				more := make(chan bool, 1)
				fe.dispatch(func() { more <- fe.updateRowWaitsLocked(rowWaitsSlice) })
				var left bool
				select {
				case <-done:
					return
				case left = <-more:
				}
				if !left {
					break
				}
				select {
				case <-done:
					return
				case <-time.After(rowWaitsYield):
				}
			}
		}
	})
	return func() {
		close(done)
		wg.Wait()
	}
}

// updateRowWaitsLocked brings the waiting below rows up to date, within
// budget when it's above zero, redraws the rows whose waiting changed, and
// reports whether work is left.
func (fe *frontendPretty) updateRowWaitsLocked(budget time.Duration) bool {
	changed, more := fe.db.UpdateRowWaits(time.Now(), budget)
	if len(changed) > 0 {
		for _, span := range changed {
			if sr, ok := fe.spanTrees[span.ID]; ok {
				sr.Update()
			}
		}
		fe.viewDirty = true
		fe.Update()
	}
	return more
}

// durationTickInterval is how often a running span's DurationView re-renders.
// FormatDuration shows tenths of a second (%.1fs) under a minute, so ~100ms
// keeps the ticking duration visually smooth without excess repaints.
const durationTickInterval = 100 * time.Millisecond

// DurationView is a self-updating component that renders a span's elapsed
// activity duration. It mirrors the status spinner's lifecycle: it is only
// mounted while a span is running in a viewport-clipped view, so its OnMount
// ticker re-renders on an interval and marks itself dirty. Because Compo.Update
// propagates upward, each tick re-runs the owning SpanTreeView's Render --
// rebuilding the title line with a fresh clock -- so the duration stays live.
type DurationView struct {
	tuist.Compo

	profile termenv.Profile

	// span is refreshed by the owner before each render so the view always
	// reads the current activity/running state.
	span *dagui.Span
}

// OnMount starts the tick loop. The goroutine is bounded by ctx.Done(), which
// fires when the view is dismounted -- i.e. when the span stops running and the
// owner falls back to static duration text, stopping the ticks.
func (d *DurationView) OnMount(ctx tuist.Context) {
	ticker := time.NewTicker(durationTickInterval)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				ctx.Dispatch(func() { d.Update() })
			case <-ctx.Done():
				return
			}
		}
	}()
}

func (d *DurationView) Render(ctx tuist.Context) {
	if d.span == nil {
		ctx.Line("")
		return
	}
	buf := new(strings.Builder)
	out := NewOutput(buf, termenv.WithProfile(d.profile))
	// The view only mounts while the span is running (never in the final
	// render), so this is always a live render: show self time when the row
	// is materially blocked, and name the live blocker.
	renderSpanDuration(out, d.span, time.Now(), false)
	ctx.Line(buf.String())
}

func (fe *frontendPretty) newStatusSpinner() *tuist.Spinner {
	sp := tuist.NewSpinner()
	sp.Epoch = fe.spinnerEpoch
	return sp
}

func (fe *frontendPretty) spinnerForStatus(spanID dagui.SpanID) *tuist.Spinner {
	if fe.statusSpinners == nil {
		fe.statusSpinners = make(map[dagui.SpanID]*tuist.Spinner)
	}
	sp, ok := fe.statusSpinners[spanID]
	if !ok {
		sp = fe.newStatusSpinner()
		fe.statusSpinners[spanID] = sp
	}
	return sp
}

func (fe *frontendPretty) durationForStatus(spanID dagui.SpanID) *DurationView {
	if fe.durationViews == nil {
		fe.durationViews = make(map[dagui.SpanID]*DurationView)
	}
	dv, ok := fe.durationViews[spanID]
	if !ok {
		dv = &DurationView{profile: fe.profile}
		fe.durationViews[spanID] = dv
	}
	return dv
}

func (s *SpanTreeView) spinnerForStatus(spanID dagui.SpanID) *tuist.Spinner {
	if s.statusSpinners == nil {
		s.statusSpinners = make(map[dagui.SpanID]*tuist.Spinner)
	}
	sp, ok := s.statusSpinners[spanID]
	if !ok {
		sp = s.fe.newStatusSpinner()
		s.statusSpinners[spanID] = sp
	}
	return sp
}

func (s *SpanTreeView) durationForStatus(spanID dagui.SpanID) *DurationView {
	if s.durationViews == nil {
		s.durationViews = make(map[dagui.SpanID]*DurationView)
	}
	dv, ok := s.durationViews[spanID]
	if !ok {
		dv = &DurationView{profile: s.fe.profile}
		s.durationViews[spanID] = dv
	}
	return dv
}

func (fe *frontendPretty) SetClient(client *dagger.Client) {
	fe.dispatch(func() {
		fe.dag = client
	})
}

func NewPretty(w io.Writer) Frontend {
	return newFolding(w, false)
}

func NewReporter(w io.Writer) Frontend {
	return newFolding(w, true)
}

// dispatch runs fn on the TUI event loop goroutine (when the TUI is running)
// or directly under a mutex (in reportOnly mode where there is no event loop).
func (fe *frontendPretty) dispatch(fn func()) {
	if fe.reportOnly {
		fe.reportMu.Lock()
		defer fe.reportMu.Unlock()
		fn()
	} else {
		fe.tui.Dispatch(fn)
	}
}

// StdTerminal owns a process-lifetime stdin reader. Successive frontends must
// share it so a completed session cannot consume the next session's input.
var processTerminal = tuist.NewStdTerminal()

func NewWithDB(w io.Writer, db *dagui.DB) *frontendPretty {
	if addr := os.Getenv("DAGGER_TUI_CONSOLE"); addr != "" {
		// Console mode: drive the TUI headlessly over HTTP (frontend_console.go)
		// instead of a real terminal, so it works without a tty.
		term := tuist.NewHeadlessTerminal(consoleWidth, consoleHeight)
		fe := newWithTerminal(w, db, term)
		fe.console = addr
		fe.consoleTerm = term
		return fe
	}
	return newWithTerminal(w, db, processTerminal)
}

// NewASCIIReporterWithDB returns a report-only pretty frontend backed by db
// that always renders plain ASCII -- no ANSI escape sequences -- regardless of
// the ambient color profile. Used to embed a rendered final report in an API
// result (e.g. an LLM tool result), where the consumer is reading text.
func NewASCIIReporterWithDB(w io.Writer, db *dagui.DB) *frontendPretty {
	fe := newWithTerminalProfile(w, db, tuist.NewStdTerminal(), termenv.Ascii)
	fe.reportOnly = true
	return fe
}

// newWithTerminal builds a pretty frontend whose TUI is backed by the given
// terminal. Production uses NewWithDB (a real std terminal); the headless test
// harness injects a tuist.HeadlessTerminal so it can drive the frontend
// synchronously, without the event-loop goroutine.
func newWithTerminal(w io.Writer, db *dagui.DB, term tuist.Terminal) *frontendPretty {
	return newWithTerminalProfile(w, db, term, ColorProfile())
}

// newWithTerminalProfile is newWithTerminal with an explicit color profile, so
// callers that need deterministic plain-text output can pin termenv.Ascii
// instead of inheriting the process environment's profile.
func newWithTerminalProfile(w io.Writer, db *dagui.DB, term tuist.Terminal, profile termenv.Profile) *frontendPretty {
	// Graphics belong to the interactive terminal, never to a report writer or
	// the headless console. The manager stays inactive until Terminal.Start and
	// returns to text placeholders on Stop (including the final report).
	_, realTerminal := term.(*tuist.StdTerminal)
	var images *kittyImages
	if realTerminal && profile != termenv.Ascii && kittyImagesEnabled(os.Getenv) {
		if _, out := findTTYs(); out != nil {
			images = newKittyImages()
			term = images.wrapTerminal(term)
		}
	}
	promptProfile := termenv.Ascii
	if realTerminal && profile != termenv.Ascii {
		// The environment supplies an initial capability estimate. Nested
		// terminals may only advertise TERM=xterm, so probe for extended color
		// support as well as the background once Tuist's input reader starts.
		promptProfile = termenv.NewOutput(io.Discard, termenv.WithTTY(true)).EnvColorProfile()
		if promptProfile != termenv.Ascii {
			term = &promptColorTerminal{
				Terminal:          term,
				queryCapabilities: promptProfile != termenv.TrueColor,
			}
		}
	}
	term, notifier := withDesktopNotifications(term, realTerminal)
	tui := tuist.New(term)
	logs := newPrettyLogs(profile, db)
	logs.Images = images
	fe := &frontendPretty{
		db:        db,
		logs:      logs,
		autoFocus: true,

		// set empty initial row state to avoid nil checks
		rowsView: &dagui.RowsView{},
		rows:     &dagui.Rows{BySpan: map[dagui.SpanID]*dagui.TraceRow{}},

		// initial TUI state
		term:               term,
		tui:                tui,
		spinnerEpoch:       time.Now(),
		window:             windowSize{Width: -1, Height: -1}, // be clear that it's not set
		profile:            profile,
		browserBuf:         new(strings.Builder),
		notifications:      make(map[string]*NotificationBubble),
		writer:             w,
		tuiTerm:            term,
		claims:             newRenderClaims(),
		promptColorProfile: promptProfile,
		notifier:           notifier,
	}
	tui.AddInputListener(fe.handleTerminalFocus)

	// Only a shell's primary span interleaves its logs with its rows (see
	// interleavesZoomedLogs), so only its log keeps the times to split it by.
	logs.markTimes = func(id dagui.SpanID) bool {
		return fe.shell != nil && id == fe.primarySpan()
	}
	tui.AddInputListener(fe.handlePromptBackground)
	tui.AddInputListener(fe.handleHUDKey)
	tui.AddChild(fe)
	return fe
}

func (fe *frontendPretty) SetSidebarContent(section SidebarSection) {
	fe.dispatch(func() {
		title := section.Title
		if section.Agent != "" {
			// A conversation-scoped section describes the agent it names. A
			// paint from an agent focus has left -- a refresh still in flight
			// when the switch happened, e.g. at the end of its turn -- would
			// otherwise land over the focused agent's, and stay there for as
			// long as the focused agent has nothing new to paint.
			if focused := fe.focusedAgentID(); focused != "" && section.Agent != focused {
				return
			}
			if section.Agent == fe.sectionAwaitAgent {
				fe.sectionAwaitAgent = ""
			}
		}

		if bubble, ok := fe.notifications[title]; ok {
			// Update existing bubble
			bubble.section = section
			bubble.Update()
		} else {
			// Create new bubble
			bubble := newNotificationBubble(fe, section)
			fe.notifications[title] = bubble
			fe.ensureHUD()

			// Untitled goes first (after the pinned keymap), titled appends
			if title == "" {
				at := 0
				if fe.keymapBubble != nil {
					at = 1
				}
				fe.notificationContainer.Children = slices.Insert(
					fe.notificationContainer.Children, at, tuist.Component(bubble))
				fe.notificationContainer.Update()
			} else {
				fe.notificationContainer.AddChild(bubble)
			}
		}
		fe.updateDiffViewer(title)
		// Whether there are diffs to view changes the available keys.
		fe.refreshKeymap()

		fe.Update()
	})
}

// ensureHUD lazily creates the HUD: the overlay stacking bubbles at the top
// right of the screen.
func (fe *frontendPretty) ensureHUD() {
	if fe.notificationContainer != nil {
		return
	}
	fe.notificationContainer = &tuist.Container{}
	fe.hudWidth = fe.desiredHUDWidth()
	fe.notificationOverlay = fe.tui.ShowOverlay(fe.notificationContainer, fe.hudOptions())
	fe.notificationOverlay.SetHidden(fe.notificationsHidden)
}

// keymapHUDMaxWidth caps how far the HUD widens for the keymap bubble: enough
// for its two columns in any mode.
const keymapHUDMaxWidth = 64

// desiredHUDWidth sizes the HUD to the window. The keymap bubble widens it
// to fit the keymap's two columns (up to half the window, or
// keymapHUDMaxWidth).
func (fe *frontendPretty) desiredHUDWidth() int {
	width := notificationWidth(fe.window.Width)
	if fe.keymapBubble != nil {
		limit := max(width, min(keymapHUDMaxWidth, fe.window.Width/2))
		width = max(width, fe.keymapBubbleWidth(limit))
	}
	return width
}

// keymapBubbleWidth is the width the keymap bubble needs within limit:
// its widest line plus the borders and padding either side.
func (fe *frontendPretty) keymapBubbleWidth(limit int) int {
	const chrome = 4 // "│ " + " │"
	width := 0
	for _, line := range fe.keymapBubbleLines(limit - chrome) {
		width = max(width, ansi.StringWidth(line))
	}
	return width + chrome
}

func (fe *frontendPretty) hudOptions() *tuist.OverlayOptions {
	return &tuist.OverlayOptions{
		Width:  tuist.SizeAbs(fe.hudWidth),
		Anchor: tuist.AnchorTopRight,
		Margin: tuist.OverlayMargin{Right: 1},
	}
}

// syncHUDWidth resizes the HUD after the window or its bubbles change.
func (fe *frontendPretty) syncHUDWidth() {
	if fe.notificationOverlay == nil {
		return
	}
	if width := fe.desiredHUDWidth(); width != fe.hudWidth {
		fe.hudWidth = width
		fe.notificationOverlay.SetOptions(fe.hudOptions())
	}
}

// toggleNotifications hides the HUD's bubbles without discarding their
// content, so updates received while hidden are visible when they are shown
// again.
func (fe *frontendPretty) toggleNotifications() {
	fe.setNotificationsHidden(!fe.notificationsHidden)
}

// setNotificationsHidden shows or hides the HUD, and relabels the keys that
// say which it is (see hudBinding).
func (fe *frontendPretty) setNotificationsHidden(hidden bool) {
	fe.notificationsHidden = hidden
	if fe.notificationOverlay != nil {
		fe.notificationOverlay.SetHidden(hidden)
	}
	fe.refreshHUDKeys()
}

// refreshHUDKeys re-renders everything labelling the HUD keys after the HUD
// or its keymap bubble is shown or hidden: the hint above the prompt, and the
// keymap bar and bubble.
func (fe *frontendPretty) refreshHUDKeys() {
	if fe.promptFrame != nil {
		fe.promptFrame.Update()
	}
	fe.refreshKeymap()
}

// toggleKeymap shows or dismisses the keymap bubble: every key available
// right now, pinned at the top of the HUD. Showing it reveals a hidden HUD,
// since asking for the keymap is asking to see it.
func (fe *frontendPretty) toggleKeymap() {
	defer fe.refreshHUDKeys()
	if fe.keymapShown() {
		fe.notificationContainer.RemoveChild(fe.keymapBubble)
		fe.keymapBubble = nil
		fe.syncHUDWidth()
		return
	}
	if fe.keymapBubble == nil {
		fe.ensureHUD()
		fe.keymapBubble = newNotificationBubble(fe, SidebarSection{
			Title:       "Keymap",
			ContentFunc: fe.keymapBubbleBody,
		})
		fe.notificationContainer.Children = slices.Insert(
			fe.notificationContainer.Children, 0, tuist.Component(fe.keymapBubble))
		fe.notificationContainer.Update()
		fe.syncHUDWidth()
	}
	if fe.notificationsHidden {
		fe.toggleNotifications()
	}
}

// keymapBubbleBody lists the keys for the current focus, in two columns when
// they fit.
func (fe *frontendPretty) keymapBubbleBody(width int) string {
	return strings.Join(fe.keymapBubbleLines(width), "\n")
}

// keymapBubbleLines renders the keys for the current focus, along with the
// HUD's own keys wherever the focused view leaves them out.
func (fe *frontendPretty) keymapBubbleLines(width int) []string {
	out := NewOutput(new(strings.Builder), termenv.WithProfile(fe.profile))
	keys := fe.keys(out)
	for _, hudKey := range fe.hudKeys() {
		if !slices.ContainsFunc(keys, func(k key.Binding) bool {
			return k.Help().Key == hudKey.Help().Key
		}) {
			keys = append(keys, hudKey)
		}
	}
	return RenderKeymapLines(KeymapStyle, keys, fe.pressedKey, fe.pressedKeyAt, width)
}

// Keys toggling the keymap bubble. Terminals disagree on ctrl+?: with the
// kitty protocol it arrives as ctrl+shift+/, and legacy encodings fold it
// (and ctrl+/) into ctrl+_.
var keymapToggleKeys = []string{"ctrl+?", "ctrl+shift+/", "ctrl+shift+?", "ctrl+/", "ctrl+_"}

// hudToggleKey shows and hides the HUD.
const hudToggleKey = "ctrl+h"

// hudKeys are the keys governing the HUD, advertised by the shell's hint in
// place of a full keymap.
func (fe *frontendPretty) hudKeys() []key.Binding {
	return []key.Binding{fe.keymapBinding(), fe.hudBinding()}
}

// keymapShown reports whether the keymap bubble is on screen.
func (fe *frontendPretty) keymapShown() bool {
	return fe.keymapBubble != nil && !fe.notificationsHidden
}

// keymapBinding is the keymap bubble's key, labelled with what pressing it
// does now -- which also tells whether the bubble is showing.
func (fe *frontendPretty) keymapBinding() key.Binding {
	help := "show keymap"
	if fe.keymapShown() {
		help = "hide keymap"
	}
	return key.NewBinding(key.WithKeys(keymapToggleKeys...), key.WithHelp("ctrl+?", help))
}

// hudBinding is the HUD's key, labelled with what pressing it does now.
func (fe *frontendPretty) hudBinding(opts ...key.BindingOpt) key.Binding {
	help := "hide hud"
	if fe.notificationsHidden {
		help = "show hud"
	}
	return key.NewBinding(append([]key.BindingOpt{key.WithKeys(hudToggleKey), key.WithHelp(hudToggleKey, help)}, opts...)...)
}

// keymapHint renders the shell's compact key hint, shown above the prompt.
func (fe *frontendPretty) keymapHint() string {
	if view, ok := fe.commandView.(interface{ HideKeymap() bool }); ok && view.HideKeymap() {
		return ""
	}
	var hint strings.Builder
	RenderKeymap(&hint, KeymapStyle, fe.hudKeys(), fe.pressedKey, fe.pressedKeyAt)
	return hint.String()
}

// handleHUDKey toggles the HUD and its keymap from anywhere -- the prompt,
// nav mode, a form, a pager -- before the focused component sees the key.
func (fe *frontendPretty) handleHUDKey(_ tuist.Context, event uv.Event) bool {
	ev, ok := event.(uv.KeyPressEvent)
	if !ok || fe.backgrounded || fe.quitting {
		return false
	}
	keyStr := uv.Key(ev).String()
	switch {
	case keyStr == hudToggleKey:
		fe.recordKeyPress(keyStr)
		fe.toggleNotifications()
	case slices.Contains(keymapToggleKeys, keyStr):
		fe.recordKeyPress(keyStr)
		fe.toggleKeymap()
	default:
		return false
	}
	fe.Update()
	return true
}

// refreshKeymap re-renders everything listing the current keys: the keymap
// bar and the keymap bubble, resizing the HUD to fit the latter. (The shell's
// hint is fixed; only a key press re-renders it, to light the key up.)
func (fe *frontendPretty) refreshKeymap() {
	if fe.keymapBar != nil {
		fe.keymapBar.Update()
	}
	if fe.keymapBubble != nil {
		fe.keymapBubble.Update()
		fe.syncHUDWidth()
	}
	if fe.diffViewer != nil {
		fe.diffViewer.Update() // its key hint
	}
}

// SetStatusLine updates the compact status line with LLM token/cost/context
// data. The data is retained and re-applied when a shell (re)starts, so an
// update pushed before the status line exists — e.g. on resume — isn't lost.
func (fe *frontendPretty) SetStatusLine(data StatusLineData) {
	fe.dispatch(func() {
		// Remember the latest data even when the status line isn't up yet: on
		// resume, the restored conversation's stats are pushed before the
		// shell (and its status line) is created, so startShell seeds the new
		// status line from here rather than dropping the update.
		fe.statusLineData = data
		if fe.statusLine != nil {
			fe.statusLine.SetData(data)
			if fe.promptFrame != nil {
				fe.promptFrame.Update() // the context meter can shift a truncated roster's tab
			}
			fe.Update()
		}
	})
}

// GetLLMTokenMetrics returns the DB's aggregated LLM token metrics.
func (fe *frontendPretty) GetLLMTokenMetrics() *dagui.LLMTokenMetrics {
	return fe.db.LLMTokenMetrics
}

// SetLLMCostFunc registers the pricing function used to cost the live metric
// rollup at render time. Called once by the CLI.
func (fe *frontendPretty) SetLLMCostFunc(fn LLMCostFunc) {
	fe.dispatch(func() {
		fe.llmCostFn = fn
	})
}

// llmLiveStats rolls up token usage across all models/sub-agents from the live
// metrics and prices it via the registered cost function. Returns false until a
// cost function is set and at least one metric has arrived, so the status line
// falls back to the last per-step data during the first turn.
func (fe *frontendPretty) llmLiveStats() (StatusLineLive, bool) {
	if fe.llmCostFn == nil || fe.db.LLMTokenMetrics == nil {
		return StatusLineLive{}, false
	}
	var live StatusLineLive
	var any bool
	for _, m := range fe.db.LLMTokenMetrics.Snapshot() {
		any = true
		live.InputTokens += int(m.InputTokens)
		live.OutputTokens += int(m.OutputTokens)
		live.CacheReads += int(m.CachedTokenReads)
		live.CacheWrites += int(m.CachedTokenWrites)
		live.TotalCost += fe.llmCostFn(m.Provider, m.Model,
			m.InputTokens, m.OutputTokens, m.CachedTokenReads, m.CachedTokenWrites)
	}
	return live, any
}

func (fe *frontendPretty) Shell(ctx context.Context, handler ShellHandler) {
	fe.dispatch(func() {
		fe.startShell(ctx, handler)
		fe.Update()
	})
	<-ctx.Done()
	fe.dispatch(func() {
		fe.stopShell()
		fe.Update()
	})
}

func (fe *frontendPretty) startShell(ctx context.Context, handler ShellHandler) {
	fe.shell = handler
	fe.ranShell = true
	fe.shellCtx = ctx
	fe.promptFg = termenv.ANSIGreen

	fe.initTextInput()

	// restore history — store raw encoded entries to preserve mode prefixes
	if hist, err := history.LoadHistory(historyFile); err == nil {
		fe.inputHistory = hist
	}
	fe.historyIndex = -1

	// wire up auto completion
	fe.completionMenu = tuist.NewCompletionMenu(fe.textInput, func(input string, cursorPos int) tuist.CompletionResult {
		return handler.AutoComplete(input, cursorPos)
	})

	// Intercept special keys before TextInput processes them.
	fe.textInput.KeyInterceptor = fe.interceptEditlineKey

	// Insert errorLabel + queuedMsg + promptFrame + statusLine before keymapBar:
	// output → error → queued → prompt → statusLine (with agent roster) → keymap
	fe.promptErrLabel = NewErrorLabel()
	fe.queuedMsgLabel = NewQueuedMessageLabel(fe.profile)
	fe.agentRoster = NewAgentRoster(fe.profile, fe.agentRosterView)
	// The focused agent's tab takes the prompt card's shade and border, so it
	// reads as part of the prompt addressing that agent -- only while the card
	// itself is shaded (prompt mode), not beneath a bare shell input.
	fe.agentRoster.SetTabColorSource(func() (color.Color, color.Color) {
		if fe.promptFrame == nil || !fe.promptFrame.enabled {
			return nil, nil
		}
		return fe.promptBackground.cell, fe.promptBackground.border
	})
	fe.statusLine = &StatusLine{
		profile:   fe.profile,
		data:      fe.statusLineData, // seed from the last SetStatusLine (e.g. a resumed session)
		roster:    fe.agentRoster,
		liveStats: fe.llmLiveStats,
	}
	fe.tui.RemoveChild(fe.keymapBar)
	fe.promptFrame = NewPromptFrame(fe.textInput, fe.profile)
	fe.promptFrame.SetBackground(fe.promptBackground.cell)
	fe.promptFrame.SetBorder(fe.promptBackground.border)
	fe.promptFrame.SetKeyHandler(fe.handlePromptFrameKey)
	fe.promptFrame.SetFocusSource(fe.tui.IsFocused)
	// The status line sits directly beneath the card, so the card's bottom
	// edge can open over the focused agent's tab.
	fe.promptFrame.SetTabSource(func(width int) (int, int, bool) {
		if fe.statusLine == nil {
			return 0, 0, false
		}
		return fe.statusLine.FocusedTab(width)
	})
	// The keymap bar is hidden in the shell; the line above the prompt
	// carries a hint to the keymap bubble instead.
	fe.promptFrame.SetHintSource(fe.keymapHint)
	// The diff viewer takes the keyboard, so the prompt and its queued
	// message make way for it. The status line stays: the agents' activity
	// is what moves the diffs.
	fe.promptFrame.SetHiddenSource(fe.promptHidden)
	fe.queuedMsgLabel.SetHiddenSource(fe.promptHidden)
	fe.tui.AddChild(fe.promptErrLabel)
	fe.tui.AddChild(fe.queuedMsgLabel)
	fe.tui.AddChild(fe.promptFrame)
	fe.tui.AddChild(fe.statusLine)
	fe.tui.AddChild(fe.keymapBar)

	// put the bowtie on
	fe.syncPrompt()
	fe.tui.SetFocus(fe.textInput)
	fe.syncHardwareCursor()
	fe.refreshKeymap()
}

func (fe *frontendPretty) stopShell() {
	// The viewer browses a HUD bubble, which goes away with the shell.
	fe.closeDiffViewer()
	fe.cancelImagePaste()
	fe.promptImages = nil
	fe.historyImages = nil
	fe.agentDrafts = nil
	// save history before clearing shell state
	fe.saveHistory()

	if fe.promptErrLabel != nil {
		fe.tui.RemoveChild(fe.promptErrLabel)
		fe.promptErrLabel = nil
	}
	if fe.queuedMsgLabel != nil {
		fe.tui.RemoveChild(fe.queuedMsgLabel)
		fe.queuedMsgLabel = nil
	}
	fe.agentRoster = nil
	if fe.statusLine != nil {
		fe.tui.RemoveChild(fe.statusLine)
		fe.statusLine = nil
	}
	if fe.textInput != nil {
		fe.tui.RemoveChild(fe.promptFrame)
		fe.promptFrame = nil
		fe.textInput = nil
	}
	if fe.notificationOverlay != nil {
		fe.notificationOverlay.Remove()
		fe.notificationOverlay = nil
		fe.notificationContainer = nil
		fe.notifications = make(map[string]*NotificationBubble)
		fe.keymapBubble = nil
	}
	fe.shell = nil
	fe.shellCtx = nil
	fe.completionMenu = nil
	fe.syncHardwareCursor()
	fe.refreshKeymap() // the keymap bar returns without the shell
}

func (fe *frontendPretty) SetCloudURL(ctx context.Context, url string, msg string, logged bool) {
	fe.openedURLMu.Lock()
	opened := url != "" && fe.openedURL == url
	fe.openedURL = url
	fe.openedURLMu.Unlock()
	if fe.OpenWeb && !opened {
		if err := browser.OpenURL(url); err != nil {
			slog.Warn("failed to open URL", "url", url, "err", err)
		}
	}
	fe.dispatch(func() {
		if opened {
			// Another session of the same trace (a reconnect after the
			// command closed its session while idle): said already.
			return
		}
		fe.cloudURL = url
		if msg != "" {
			slog.Warn(msg)
		}

		if cmdContext, ok := FromCmdContext(ctx); ok && cmdContext.printTraceLink {
			if logged {
				fe.msgPreFinalRender.WriteString(traceMessage(fe.profile, url, msg))
			} else if !skipLoggedOutTraceMsg() {
				fe.msgPreFinalRender.WriteString(loggedOutTraceMsg)
			}
		}
		fe.Update()
	})
}

// SetTraceID records the trace being rendered, and the command that can read it
// again, so surfaced failure logs and drill-in suggestions can point at
// '<command> <trace> --log' for the full output. Called by 'dagger trace' and
// 'dagger cloud traces view'; never for live runs.
func (fe *frontendPretty) SetTraceID(traceID, command string) {
	fe.dispatch(func() {
		fe.traceID = traceID
		fe.traceCommand = command
	})
}

// defaultTraceCommand reads a trace from Dagger Cloud, which is where a trace
// is found when the caller did not say otherwise.
const defaultTraceCommand = "dagger cloud traces view"

// traceViewCommand is the copy-paste prefix of the follow-up commands that
// address the rendered trace, e.g. 'dagger trace <trace>', or empty when no
// trace was set (live runs).
func (fe *frontendPretty) traceViewCommand() string {
	if fe.traceID == "" {
		return ""
	}
	command := fe.traceCommand
	if command == "" {
		command = defaultTraceCommand
	}
	return command + " " + fe.traceID
}

// ciContext is the trace's source git/CI context: the commit it ran on. It
// drives the report's re-run suggestions.
type ciContext struct {
	commit     string // git ref / commit SHA the trace ran on
	isNativeCI bool   // ran in Dagger Cloud native CI (so 'dagger cloud checks rerun' applies)
}

// SetCIContext records the trace's source commit / CI change so the report can
// suggest commit-scoped re-run commands. Called by 'dagger trace' for Cloud
// traces; no-op for live/local runs.
func (fe *frontendPretty) SetCIContext(commit string, isNativeCI bool) {
	fe.dispatch(func() {
		fe.ciMeta = &ciContext{
			commit:     commit,
			isNativeCI: isNativeCI,
		}
	})
}

func traceMessage(profile termenv.Profile, url string, msg string) string {
	buffer := &bytes.Buffer{}
	out := NewOutput(buffer, termenv.WithProfile(profile))

	fmt.Fprint(buffer, out.String("Full trace at ").Bold().String())
	fmt.Fprint(buffer, url)
	if msg != "" {
		fmt.Fprintf(buffer, " (%s)", msg)
	}

	return buffer.String()
}

// Run starts the TUI, calls the run function, stops the TUI, and finally
// prints the primary output to the appropriate stdout/stderr streams.
func (fe *frontendPretty) Run(ctx context.Context, opts dagui.FrontendOpts, run func(context.Context) (cleanups.CleanupF, error)) error {
	if opts.TooFastThreshold == 0 {
		opts.TooFastThreshold = 100 * time.Millisecond
	}
	if opts.GCThreshold == 0 {
		opts.GCThreshold = 1 * time.Second
	}
	fe.FrontendOpts = opts

	if fe.reportOnly {
		stopHeartbeat := fe.startReportHeartbeat()
		cleanup, err := run(ctx)
		stopHeartbeat()
		if cleanup != nil {
			err = errors.Join(err, cleanup())
		}
		fe.err = err
	} else if fe.console != "" {
		// serve the TUI over HTTP instead of attaching to a terminal
		stopRowWaits := fe.startRowWaits()
		fe.err = fe.runWithConsole(ctx, run)
		stopRowWaits()
	} else {
		// run the function wrapped in the TUI
		stopRowWaits := fe.startRowWaits()
		fe.err = fe.runWithTUI(ctx, run)
		stopRowWaits()
	}

	if failure := outputDrainFailure(fe.err); failure != nil {
		return failure
	}

	// Print the final report. Normally it goes to stderr so a redirected stdout
	// stays the command's result. But `dagger trace` (fe.traceID is only set by
	// its SetTraceID) driven by an agent has no separate result stream -- the
	// report *is* the output -- so route it to stdout there, letting `dagger
	// trace X > out.txt` capture the report instead of an empty file. Scoped to
	// the trace command specifically: under an agent EVERY command defaults to
	// report mode, and e.g. `dagger call ... stdout > f` must keep its stdout
	// clean.
	reportOut := io.Writer(os.Stderr)
	if fe.reportOnly && fe.traceID != "" && fe.agentStyle() {
		reportOut = os.Stdout
	}
	if renderErr := fe.FinalRender(reportOut); renderErr != nil {
		return renderErr
	}

	fe.db.WriteDot(opts.DotOutputFilePath, opts.DotFocusField, opts.DotShowInternal)

	// return original err
	return normalizeFrontendExit(fe.err, fe.db)
}

// reportHeartbeatInterval is how often report mode prints a one-line
// progress summary while work runs. Report mode is otherwise silent until
// the final report, which leaves non-interactive consumers (e.g. coding
// agents) with no liveness signal during long runs. Override with
// DAGGER_REPORT_HEARTBEAT (a Go duration; 0 disables).
const reportHeartbeatInterval = 30 * time.Second

func (fe *frontendPretty) startReportHeartbeat() func() {
	interval := reportHeartbeatInterval
	if v := os.Getenv("DAGGER_REPORT_HEARTBEAT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			interval = d
		}
	}
	if interval <= 0 || fe.Silent {
		return func() {}
	}

	done := make(chan struct{})
	var once sync.Once
	var wg sync.WaitGroup
	start := time.Now()
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				fmt.Fprintln(fe.writer, fe.reportHeartbeatLine(time.Since(start)))
			}
		}
	}()
	return func() {
		once.Do(func() { close(done) })
		wg.Wait()
	}
}

// reportHeartbeatLine summarizes in-flight work in a single line. Checks get
// first-class treatment since `dagger check` over a large repo is the
// longest-running everyday command.
func (fe *frontendPretty) reportHeartbeatLine(elapsed time.Duration) string {
	fe.reportMu.Lock()
	defer fe.reportMu.Unlock()

	now := time.Now()
	var checksDone, checksFailed int
	var runningChecks []string
	var runningSteps int
	for _, span := range fe.db.Spans.Order {
		running := span.IsRunningOrEffectsRunning()
		if running {
			// only count leaves to approximate "things actually executing"
			leaf := true
			for _, child := range span.ChildSpans.Spans() {
				if child.IsRunningOrEffectsRunning() {
					leaf = false
					break
				}
			}
			if leaf {
				runningSteps++
			}
		}
		if span.CheckName == "" {
			continue
		}
		switch {
		case running:
			runningChecks = append(runningChecks,
				fmt.Sprintf("%s (%s)", span.CheckName, dagui.FormatDuration(displayDuration(span, now))))
		case span.IsFailed():
			checksDone++
			checksFailed++
		default:
			checksDone++
		}
	}

	line := fmt.Sprintf("[dagger] %s elapsed", dagui.FormatDuration(elapsed))
	if total := checksDone + len(runningChecks); total > 0 {
		line += fmt.Sprintf(" · checks: %d/%d done", checksDone, total)
		if checksFailed > 0 {
			line += fmt.Sprintf(" (%d failed)", checksFailed)
		}
		if len(runningChecks) > 0 {
			const maxListed = 4
			listed := runningChecks
			if len(listed) > maxListed {
				listed = listed[:maxListed]
			}
			line += " · running: " + strings.Join(listed, ", ")
			if extra := len(runningChecks) - maxListed; extra > 0 {
				line += fmt.Sprintf(" (+%d more)", extra)
			}
		}
	} else if runningSteps > 0 {
		line += fmt.Sprintf(" · %d steps running", runningSteps)
	}
	return line
}

func (fe *frontendPretty) HandlePrompt(ctx context.Context, title, prompt string, dest any) error {
	switch x := dest.(type) {
	case *bool:
		fe.notifyPrompt(title, prompt)
		return fe.handlePromptBool(ctx, title, prompt, x)
	case *string:
		fe.notifyPrompt(title, prompt)
		return fe.handlePromptString(ctx, title, prompt, x)
	default:
		return fmt.Errorf("unsupported prompt destination type: %T", dest)
	}
}

func (fe *frontendPretty) HandleForm(ctx context.Context, form *huh.Form) error {
	fe.notifyPrompt("", "")
	return fe.handleForm(ctx, func() *huh.Form { return form })
}

// Build on the UI goroutine when the form needs current terminal dimensions.
func (fe *frontendPretty) handleForm(ctx context.Context, create func() *huh.Form) error {
	if fe.reportOnly {
		return ErrNonInteractive
	}

	req := fe.newPromptFormRequest(ctx, nil, nil)
	fe.dispatch(func() {
		req.model = create()
		fe.enqueuePromptForm(req)
		fe.Update()
	})

	select {
	case <-ctx.Done():
		fe.dispatch(func() {
			fe.cancelPromptForm(req)
		})
		return ctx.Err()
	case <-req.done:
		return req.err
	}
}

type promptFormRequest struct {
	ctx      context.Context
	model    *huh.Form
	result   func(*huh.Form)
	done     chan struct{}
	err      error
	finished bool
}

type activePromptForm struct {
	request *promptFormRequest
	model   *huh.Form
	wrap    *teav1.Wrap
	spacer  *blankLine
	trailer *blankLine
	focus   *tuist.FocusHandle
}

func (fe *frontendPretty) newPromptFormRequest(ctx context.Context, form *huh.Form, result func(*huh.Form)) *promptFormRequest {
	if ctx == nil {
		ctx = context.Background()
	}
	return &promptFormRequest{
		ctx:    ctx,
		model:  form,
		result: result,
		done:   make(chan struct{}),
	}
}

// handlePromptForm queues an internal form. External callers should use
// HandleForm so cancellation participates in the same lifecycle.
func (fe *frontendPretty) handlePromptForm(form *huh.Form, result func(*huh.Form)) {
	req := fe.newPromptFormRequest(context.Background(), form, result)
	fe.enqueuePromptForm(req)
}

// enqueuePromptForm serializes prompt forms in FIFO order. Must run on the UI
// goroutine.
func (fe *frontendPretty) enqueuePromptForm(req *promptFormRequest) {
	if req == nil || req.finished {
		return
	}
	fe.pendingForms = append(fe.pendingForms, req)
	fe.activateNextPromptForm()
}

func (fe *frontendPretty) activateNextPromptForm() {
	if fe.activeForm != nil {
		return
	}
	for len(fe.pendingForms) > 0 {
		req := fe.pendingForms[0]
		fe.pendingForms = fe.pendingForms[1:]
		if req == nil || req.finished {
			continue
		}
		if req.ctx.Err() != nil {
			fe.finishPromptFormRequest(req, req.ctx.Err())
			continue
		}
		fe.presentPromptForm(req)
		return
	}
}

func formCompletionError(form *huh.Form) error {
	if form.State == huh.StateAborted {
		return errors.Join(ErrInterrupted, huh.ErrUserAborted)
	}
	return nil
}

func frontendFormKeyMap() *huh.KeyMap {
	keymap := huh.NewDefaultKeyMap()
	keymap.MultiSelect.Toggle.SetHelp("space", "toggle")
	return keymap
}

func frontendFormTheme() *huh.Theme {
	theme := huh.ThemeBase16()
	theme.Focused.Base = theme.Focused.Base.BorderLeft(false).PaddingLeft(0)
	theme.Blurred.Base = theme.Blurred.Base.BorderLeft(false).PaddingLeft(0)
	theme.Focused.SelectSelector = theme.Focused.SelectSelector.SetString("▶ ")
	theme.Focused.MultiSelectSelector = theme.Focused.MultiSelectSelector.SetString("▶ ")
	// ThemeBase16 copies its focused selectors into the blurred field styles,
	// which leaves a stale caret behind after focus moves to another field.
	theme.Blurred.SelectSelector = theme.Blurred.SelectSelector.SetString("  ")
	theme.Blurred.MultiSelectSelector = theme.Blurred.MultiSelectSelector.SetString("  ")
	// Give both choices the same strong treatment. ExplicitConfirm supplies the
	// structural focus marker, so color and background carry no meaning here.
	button := theme.Focused.FocusedButton.
		UnsetBackground().
		Foreground(lipglossv1.Color("8")).
		Padding(0).
		MarginRight(0).
		Bold(false).
		Faint(false)
	theme.Focused.FocusedButton = button.Bold(true)
	theme.Focused.BlurredButton = button
	theme.Blurred.FocusedButton = button
	theme.Blurred.BlurredButton = button
	return theme
}

func (fe *frontendPretty) presentPromptForm(req *promptFormRequest) {
	req.model.SubmitCmd = tea.Quit
	req.model.CancelCmd = tea.Quit
	model := req.model.
		WithTheme(frontendFormTheme()).
		WithKeyMap(frontendFormKeyMap()).
		WithWidth(fe.window.Width).
		WithShowHelp(false)
	// Cap the form at half the screen so a tall field (e.g. a long Select)
	// stays scrollable instead of dominating the terminal.
	// A form that already fits keeps its natural height: forcing the cap would
	// pad compact confirmations with blank rows.
	if h := fe.window.Height; h > 0 {
		if natural := strings.Count(model.View(), "\n") + 1; natural > h/2 {
			model = model.WithHeight(max(h/2, 3))
		}
	}
	active := &activePromptForm{
		request: req,
		model:   model,
		wrap:    teav1.New(model),
		spacer:  &blankLine{},
		trailer: &blankLine{when: fe.formNeedsTrailingSpace},
	}
	active.wrap.OnQuit(func() {
		fe.completePromptForm(active, true)
	})

	// Capture the focus scope BEFORE reshuffling children: removing the
	// promptFrame below removes the focused TextInput's ancestor, which
	// clears Tuist focus as a safety measure — so a PushFocus after the
	// reshuffle would record "nothing focused" and its Restore would drop
	// focus instead of returning it to the prompt.
	active.focus = fe.tui.PushFocus(active.wrap)

	// Keep queued permission forms above the draft and preserve scoped focus.
	if fe.promptFrame != nil {
		fe.tui.RemoveChild(fe.promptFrame)
	}
	if fe.statusLine != nil {
		fe.tui.RemoveChild(fe.statusLine)
	}
	fe.tui.RemoveChild(fe.keymapBar)
	// Blank lines above and below separate the form from the output and the
	// draft. The trailer only renders when what follows lacks its own gap.
	fe.tui.AddChild(active.spacer)
	fe.tui.AddChild(active.wrap)
	fe.tui.AddChild(active.trailer)
	if fe.promptFrame != nil {
		fe.tui.AddChild(fe.promptFrame)
	}
	if fe.statusLine != nil {
		fe.tui.AddChild(fe.statusLine)
	}
	fe.tui.AddChild(fe.keymapBar)
	fe.activeForm = active
	fe.syncHardwareCursor()
	fe.refreshKeymap()
}

// completePromptForm tears down exactly one form. Late callbacks and duplicate
// cancellation are harmless because identity and finished state are checked.
func (fe *frontendPretty) completePromptForm(active *activePromptForm, invokeResult bool) {
	if active == nil || fe.activeForm != active || active.request.finished {
		return
	}

	active.focus.Restore()
	fe.tui.RemoveChild(active.wrap)
	fe.tui.RemoveChild(active.spacer)
	fe.tui.RemoveChild(active.trailer)
	fe.activeForm = nil
	// The form may have opened over an approval that has since gone away.
	fe.repairFocus()
	fe.syncHardwareCursor()

	req := active.request
	fe.finishPromptFormRequest(req, formCompletionError(active.model))
	if invokeResult && req.result != nil {
		// Teardown happens before callbacks so chained forms cannot orphan the
		// wrapper that just quit.
		req.result(active.model)
	}
	// Aborting a focused form belongs to its caller, not to the entire
	// frontend session. HandleForm returns the abort error so commands can
	// treat it as cancellation or propagate it (for example during startup).
	// Ctrl+C outside a form still follows the normal interrupt handlers.
	fe.activateNextPromptForm()
	fe.refreshKeymap()
	fe.Update()
}

func (fe *frontendPretty) finishPromptFormRequest(req *promptFormRequest, err error) {
	if req == nil || req.finished {
		return
	}
	req.err = err
	req.finished = true
	close(req.done)
}

func (fe *frontendPretty) cancelPromptForm(req *promptFormRequest) {
	if req == nil || req.finished {
		return
	}
	if fe.activeForm != nil && fe.activeForm.request == req {
		fe.completePromptForm(fe.activeForm, false)
		return
	}
	for i, pending := range fe.pendingForms {
		if pending != req {
			continue
		}
		fe.pendingForms = append(fe.pendingForms[:i], fe.pendingForms[i+1:]...)
		break
	}
	fe.finishPromptFormRequest(req, req.ctx.Err())
	fe.activateNextPromptForm()
}

// PrintAbove satisfies llmconfig.AbovePrinter: it writes text into the terminal
// scrollback above the live TUI, so long content like OAuth URLs isn't
// word-wrapped by the form renderer and stays selectable / Ctrl+Clickable. It
// runs on the UI goroutine (serialized with rendering) because setup calls it
// from a background goroutine.
func (fe *frontendPretty) PrintAbove(text string) {
	fe.dispatch(func() {
		fe.tui.PrintAbove(text)
	})
}

// OpenBrowser satisfies llmconfig.BrowserOpener, opening url in the user's
// browser (e.g. for OAuth). runWithTUI already redirects browser.Stdout/Stderr
// into a buffer, so a failed or noisy opener can't corrupt the TUI.
func (fe *frontendPretty) OpenBrowser(url string) error {
	return browser.OpenURL(url)
}

// blankLine is a trivial component that renders a single empty line, or
// nothing when its optional condition is false.
type blankLine struct {
	tuist.Compo
	when func() bool
}

func (b *blankLine) Render(ctx tuist.Context) {
	if b.when != nil && !b.when() {
		return
	}
	ctx.Line("")
}

// formNeedsTrailingSpace reports whether a blank line must follow an active
// form. The prompt frame opens with its own separator line (the shaded card's,
// or the one carrying the key hint), as does the keymap bar; only a bare
// plain-shell prompt would hug the form.
func (fe *frontendPretty) formNeedsTrailingSpace() bool {
	return fe.promptFrame != nil && !fe.promptFrame.OpensWithSeparator()
}

func (fe *frontendPretty) Opts() *dagui.FrontendOpts {
	return &fe.FrontendOpts
}

func (fe *frontendPretty) SetVerbosity(n int) {
	fe.dispatch(func() {
		fe.Opts().Verbosity = n
		fe.Update()
	})
}

// ReportRenderOpts are the knobs a caller embedding a rendered report (e.g.
// core's scoped trace report) sets per render. They are deliberately separate
// from FrontendOpts' interactive state: a report is rendered once, for a
// reader who cannot expand a row or press '+'.
type ReportRenderOpts struct {
	// Verbosity is the render verbosity (dagui.ShowCompletedVerbosity and up).
	Verbosity int

	// ExpandCompleted leaves completed steps expanded.
	ExpandCompleted bool

	// ExpandSpans force-expands specific rows, exactly as if the reader had
	// expanded them by hand -- IsExpanded consults this before anything else,
	// so it punches through the roll-up/tool-call boundaries that would
	// otherwise collapse a row to a bare status line and hide its output.
	//
	// This is deliberately *not* "crank Verbosity to ExpandCompletedVerbosity":
	// that threshold also clears ShowInternalVerbosity and
	// ShowEncapsulatedVerbosity, which would surface internal and encapsulated
	// spans the report is meant to hide.
	ExpandSpans map[dagui.SpanID]bool

	// Filter prunes spans from the tree (dagui.WalkSkip skips the subtree).
	Filter func(*dagui.Span) dagui.WalkDecision

	// NestedLogLimit bounds the log lines rendered for rows below the top
	// level; 0 leaves them unbounded. See frontendPretty.reportNestedLogLimit.
	NestedLogLimit int

	// HideLogSpans suppresses the inline logs of these spans in the span tree,
	// for a caller that renders their output itself (see
	// frontendPretty.reportHideLogSpans).
	HideLogSpans map[dagui.SpanID]bool

	// ScopedSubtree marks the report as being about one subtree rather than the
	// whole run: it drops the TRACE verdict header, skips the live-tree
	// promotions, and confines every part of the report -- the span tree AND
	// the surfaced sections -- to Root's real subtree. See
	// frontendPretty.reportScopedSubtree and dagui.FrontendOpts.StrictSubtree.
	ScopedSubtree bool

	// Root is the span the report is about: its primary and zoom span. It is
	// applied to this render only; the shared DB is never mutated. An invalid
	// Root means the whole trace (the DB's own primary span).
	Root dagui.SpanID

	// HideSpanTree drops the span-tree body from the report, leaving the
	// surfaced sections (CHECKS, TESTS, SERVICES, CONVERSATION, generators)
	// and the target's own output. See frontendPretty.reportHideSpanTree.
	HideSpanTree bool

	// HideConversation omits the surfaced conversation, for callers rendering a summary.
	HideConversation bool

	// RerunSuggestion replaces the "RUN LOCALLY" section's heading and body,
	// for a reader that has no `dagger` CLI to run. See
	// dagui.FrontendOpts.RerunSuggestion; nil keeps the default CLI commands.
	RerunSuggestion func(checkNames []string) (heading string, body []string)

	// AgentStyle renders the report for an AI agent rather than a human at a
	// terminal: greppable "== TITLE ==" headings, unindented section bodies, no
	// decorative roll-up dots, span IDs surfaced as handles. See
	// dagui.FrontendOpts.AgentStyle.
	//
	// A caller rendering inside the engine sets this unconditionally: there is
	// no agent env var to sniff there, but the reader of every report it
	// assembles is an LLM.
	AgentStyle bool
}

// SetReportRenderOpts applies opts to this frontend ahead of a FinalRender.
//
// A report frontend is constructed fresh per render (see ReportSession), so
// this is the whole of its render configuration: nothing carries over from a
// previous report.
func (fe *frontendPretty) SetReportRenderOpts(opts ReportRenderOpts) {
	fe.dispatch(func() {
		feOpts := fe.Opts()
		feOpts.Verbosity = opts.Verbosity
		feOpts.ExpandCompleted = opts.ExpandCompleted
		if opts.ExpandSpans != nil {
			feOpts.SpanExpanded = opts.ExpandSpans
		} else {
			// Never leave it nil: the interactive expand path writes to it.
			feOpts.SpanExpanded = map[dagui.SpanID]bool{}
		}
		feOpts.Filter = opts.Filter
		feOpts.RerunSuggestion = opts.RerunSuggestion
		feOpts.AgentStyle = opts.AgentStyle
		// A scoped report renders exactly the root span's real subtree: no
		// cause-linked or otherwise foreign span may appear in it.
		feOpts.StrictSubtree = opts.ScopedSubtree
		fe.reportNestedLogLimit = opts.NestedLogLimit
		fe.reportHideLogSpans = opts.HideLogSpans
		fe.reportScopedSubtree = opts.ScopedSubtree
		fe.reportHideSpanTree = opts.HideSpanTree
		fe.reportHideConversation = opts.HideConversation
		fe.reportPrimary = opts.Root
		fe.renderVersion++
		fe.Update()
	})
}

// primarySpan is the span this render is *about*: the report's own root when
// one was given (see ReportRenderOpts.Root), otherwise the DB's primary span.
//
// Reports go through the override so a render never has to mutate the shared
// DB to scope itself -- which is what used to let one report's scope leak into
// the next render over the same (cached) DB.
func (fe *frontendPretty) primarySpan() dagui.SpanID {
	if fe.reportPrimary.IsValid() {
		return fe.reportPrimary
	}
	return fe.db.PrimarySpan
}

// syncTerminalTitle keeps the terminal's OSC 2 title aligned with the span the
// live frontend is scoped to. It runs from Render on the UI goroutine, so its
// direct terminal write is serialized with Tuist's frame writes without
// smuggling OSC into the rendered line model.
func (fe *frontendPretty) syncTerminalTitle() {
	if fe.reportOnly || fe.tuiTerm == nil || fe.db == nil {
		return
	}
	spanID := fe.ZoomedSpan
	if !spanID.IsValid() {
		spanID = fe.primarySpan()
	}
	span := fe.db.Spans.Map[spanID]
	if span == nil {
		return
	}

	title := sanitizeTerminalTitle(span.Name)
	if fe.terminalTitleSet && title == fe.terminalTitle {
		return
	}
	fe.tuiTerm.WriteString(ansi.SetWindowTitle(title))
	fe.terminalTitle = title
	fe.terminalTitleSet = true
}

// sanitizeTerminalTitle prevents a telemetry-provided name from terminating
// OSC 2 early or injecting other terminal controls.
func sanitizeTerminalTitle(title string) string {
	title = ansi.Strip(title)
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, title)
}

func (fe *frontendPretty) SetTelemetryError(err error) {
	fe.telemetryError.Store(&err)
}

func (fe *frontendPretty) SetPrimary(spanID dagui.SpanID) {
	fe.dispatch(func() {
		fe.db.SetPrimarySpan(spanID)
		fe.ZoomedSpan = spanID
		fe.FocusedSpan = spanID
		fe.recalculateViewLocked()
		fe.Update()
	})
}

// SetLogProvider registers a callback that lazily supplies a span's logs. The
// frontend calls it when a span's logs become relevant: the user expands the
// span, or a failed span is surfaced in the view. The bool argument is whether
// to roll up descendant logs (the span's RollUpLogs). The provider should fetch
// asynchronously and feed results back through LogExporter. Used by 'dagger
// trace' to fetch recorded logs per span on demand instead of streaming the
// whole trace.
func (fe *frontendPretty) SetLogProvider(provider func(dagui.SpanID, bool)) {
	fe.dispatch(func() {
		fe.logProvider = provider
	})
}

// SetTraceLogProvider registers the log provider for the spans of one trace
// only, ahead of any SetLogProvider provider. `dagger agent -r` uses it for
// the restored trace, so the resumed session's own live spans, whose logs
// stream in, are never requested from the archive.
func (fe *frontendPretty) SetTraceLogProvider(traceID dagui.TraceID, provider func(dagui.SpanID, bool)) {
	fe.dispatch(func() {
		if fe.traceLogProviders == nil {
			fe.traceLogProviders = make(map[dagui.TraceID]func(dagui.SpanID, bool))
		}
		fe.traceLogProviders[traceID] = provider
	})
}

// hasLogProvider reports whether any span's logs are fetched lazily.
func (fe *frontendPretty) hasLogProvider() bool {
	return fe.logProvider != nil || len(fe.traceLogProviders) > 0
}

// logProviderFor is the provider for a span's trace, else the provider for
// every trace; nil when the span's logs are not fetched.
func (fe *frontendPretty) logProviderFor(id dagui.SpanID) func(dagui.SpanID, bool) {
	if span, ok := fe.db.Spans.Map[id]; ok && span.Received {
		if provider := fe.traceLogProviders[span.TraceID]; provider != nil {
			return provider
		}
	}
	return fe.logProvider
}

// RequestSurfacedLogs asks the log provider for the logs of every failed span
// currently visible in the view. It's used by non-interactive ('report') mode,
// which renders only once: the caller invokes this after the spans are loaded,
// waits for the fetches it triggers, then the final render includes the
// surfaced failures' detail. Interactive mode surfaces these during its normal
// recalc loop, but calling this is harmless (requestLogs dedups).
//
// Blocks until the recalculation (and so the provider calls it makes) has
// actually run: in TTY mode dispatch only enqueues onto the event loop, and
// returning before the fetches were even issued would let the caller's
// subsequent drain observe an idle fetch group and skip them.
func (fe *frontendPretty) RequestSurfacedLogs() {
	done := make(chan struct{})
	fe.dispatch(func() {
		defer close(done)
		fe.recalculateViewLocked()
	})
	<-done
}

// RequestZoomLogs eagerly requests the zoom target's logs, honoring the
// roll-up decision the zoom selector resolved (--check/--test roll up their
// subtree). Unlike setExpanded's lazy request it fires even when the span
// hasn't been loaded yet: a --span target outside the priority window is
// fetched asynchronously, and report mode renders only once with no later
// chance to request. Call before ZoomToSpan so this request wins the
// requestedLogs dedup over setExpanded's own-logs-only request.
func (fe *frontendPretty) RequestZoomLogs(id dagui.SpanID, descendants bool) {
	fe.dispatch(func() {
		if !descendants {
			descendants = fe.logDescendants(id)
		}
		fe.requestLogsWith(id, descendants)
	})
}

// ResolveSpanTarget resolves a --check/--test name against the loaded trace
// using the selection rules the report itself renders with -- SurfacedChecks'
// failed representative for a check, the (failing-preferred) case for a test
// -- so the drill-in commands the report suggests land on the span it
// described, rather than an arbitrary same-named span (a passing retry, a
// boundary-contained fixture). Names the surfaced view hides (e.g. a
// boundary-contained fixture's check) fall back to a raw scan of every loaded
// span. Returns false when the name isn't in the trace at all.
func (fe *frontendPretty) ResolveSpanTarget(check, test string) (dagui.SpanID, bool) {
	var id dagui.SpanID
	var found bool
	done := make(chan struct{})
	fe.dispatch(func() {
		defer close(done)
		switch {
		case check != "":
			var find func(ns []*dagui.CheckNode) *dagui.CheckNode
			find = func(ns []*dagui.CheckNode) *dagui.CheckNode {
				for _, n := range ns {
					if n.Name == check {
						return n
					}
					if c := find(n.Children); c != nil {
						return c
					}
				}
				return nil
			}
			if node := find(fe.db.SurfacedChecks()); node != nil && node.Span != nil {
				id = node.Span.ID
				found = true
				return
			}
			if span := fe.db.FindCheckSpan(check); span != nil {
				id, found = span.ID, true
			}
		case test != "":
			tv := fe.db.TestView()
			if tv != nil {
				var candidate *dagui.TestNode
				for _, node := range tv.CasesByName[test] {
					if node == nil || node.Span == nil {
						continue
					}
					// Prefer a failing case, so the hint a failing report prints
					// resolves to the failure the user is chasing.
					if node.Category == dagui.TestCategoryFailing {
						candidate = node
						break
					}
					if candidate == nil {
						candidate = node
					}
				}
				if candidate != nil {
					id = candidate.Span.ID
					found = true
					return
				}
			}
			if span := fe.db.FindTestSpan(test); span != nil {
				id, found = span.ID, true
			}
		}
	})
	<-done
	return id, found
}

// setupFinalRenderLocked puts the frontend into final-render state: mark the
// render final, unfocus, reset per-pass claims, zoom to the pinned subtree (or
// the primary span), and rebuild the view. Shared by FinalRender and the
// report-mode discovery render so both mount the same component tree.
func (fe *frontendPretty) setupFinalRenderLocked() {
	// Hint for future rendering that this is the final, non-interactive render
	// (so don't show key hints etc.). syncSpanTreeState copies this into each
	// SpanTreeView and marks any changed tree dirty.
	fe.finalRender = true
	// Final reports write to arbitrary io.Writers, outside the terminal
	// wrapper that resolves image references. Always render textual media
	// placeholders here, even if called before the interactive terminal stops.
	fe.logs.Images = nil
	for _, logs := range fe.logs.Logs {
		logs.images = nil
	}
	// Always mark the tree dirty, even on a repeat FinalRender: nothing
	// downstream should serve lines memoized under a previous render's
	// configuration.
	if fe.commandView != nil {
		fe.commandView.SetFinal(true)
		fe.commandView.Update()
	}
	fe.Update()

	// Unfocus for the final render.
	fe.focus(nil)

	// Render the full trace, or the pinned subtree when one was explicitly
	// requested (e.g. 'dagger trace --span/--check/--test').
	fe.claims = newRenderClaims()
	if fe.pinnedZoom.IsValid() {
		fe.ZoomedSpan = fe.pinnedZoom
	} else {
		fe.ZoomedSpan = fe.primarySpan()
	}
	fe.viewDirty = false
	fe.recalculateViewLocked()
}

// requestLogsOnRender is the interactive lazy-fetch hook: a render site calls it
// as it renders a span's logs, so we fetch exactly what's on screen. It is a
// no-op in report mode, whose single render can't wait for a mid-render fetch --
// report pre-fetches its surfaced failures eagerly (recalculateViewLocked) and a
// late render-site request would only waste a round-trip.
func (fe *frontendPretty) requestLogsOnRender(id dagui.SpanID) {
	if fe.reportOnly {
		return
	}
	fe.touchLogs(id)
	fe.requestLogs(id)
}

// requestLogs asks the log provider for a span's logs, once. It rolls up
// descendant logs when the span is marked RollUpLogs (e.g. a check or test
// whose real output lives in a sub-operation), mirroring the web UI.
//
// A span not received yet -- unloaded, or only a placeholder a log record
// created -- doesn't carry the metadata that decision (or its trace's
// provider) needs, so the request is deferred until the span arrives
// (requestArrivedSpanLogs) instead of latching an own-logs-only fetch the
// roll-up could never replace.
func (fe *frontendPretty) requestLogs(id dagui.SpanID) {
	if !fe.hasLogProvider() || !id.IsValid() || fe.requestedLogs[id] {
		return
	}
	if span, ok := fe.db.Spans.Map[id]; !ok || !span.Received {
		if fe.deferredLogs == nil {
			fe.deferredLogs = make(map[dagui.SpanID]bool)
		}
		fe.deferredLogs[id] = true
		return
	}
	fe.requestLogsWith(id, fe.logDescendants(id))
}

// requestArrivedSpanLogs finishes a log request that waited for its span to
// arrive. Called by every path that imports spans (ExportSpans,
// ImportSnapshots).
func (fe *frontendPretty) requestArrivedSpanLogs(id dagui.SpanID) {
	if fe.deferredLogs[id] || fe.SpanExpanded[id] {
		delete(fe.deferredLogs, id)
		fe.requestLogs(id)
	}
}

// logDescendants decides whether a span's log fetch should roll up its
// descendants' logs. Centralised so every entry point -- expand, zoom,
// surfaced failures, the LogsView mount -- agrees, so an early
// descendants=false fetch can't dedupe a later roll-up.
func (fe *frontendPretty) logDescendants(id dagui.SpanID) bool {
	span, ok := fe.db.Spans.Map[id]
	if !ok {
		return false
	}
	// Roll up descendants for spans marked RollUpLogs and for failed leaf test
	// cases, whose real output lives in a sub-operation even though the test span
	// isn't flagged.
	descendants := span.RollUpLogs || fe.isFailingLeafTestSpan(id)
	// ...except a check whose failures are test cases: the report renders them
	// per-test (each test rolls up its own logs), never the check's own
	// rolled-up dump. Rolling up here would fetch the check's entire subtree --
	// every test's output, tens of MB -- that nothing renders.
	if span.CheckName != "" && fe.checkDefersToTests(span) {
		descendants = false
	}
	return descendants
}

// isFailingLeafTestSpan reports whether id is the span of a failing leaf test
// case, whose descendant logs should roll up onto it.
func (fe *frontendPretty) isFailingLeafTestSpan(id dagui.SpanID) bool {
	tv := fe.db.TestView()
	if tv == nil {
		return false
	}
	return isFailingLeafTestCase(tv.BySpan[id])
}

// requestLogsWith asks the log provider for a span's logs once, forcing whether
// to roll up descendant logs. Used to roll up failed leaf test cases, whose real
// output lives in a sub-operation even though the test span isn't marked
// RollUpLogs.
//
// The request goes to the provider for the span's trace; a span whose trace
// has none (a resumed session's live spans) is not requested, nor latched.
func (fe *frontendPretty) requestLogsWith(id dagui.SpanID, descendants bool) {
	if !id.IsValid() || fe.requestedLogs[id] {
		return
	}
	provider := fe.logProviderFor(id)
	if provider == nil {
		return
	}
	if fe.requestedLogs == nil {
		fe.requestedLogs = make(map[dagui.SpanID]bool)
	}
	fe.requestedLogs[id] = true
	delete(fe.deferredLogs, id)
	if descendants {
		fe.logCache.init()
		fe.logCache.rollUps[id] = true
	}
	fe.touchLogs(id)
	fe.scheduleLogSweep()
	provider(id, descendants)
}

// SetSpanProvider registers a callback that lazily supplies a span's children.
// The frontend calls it when a span's subtree becomes relevant: the user
// expands the span, or it's surfaced/zoomed. The provider should fetch
// asynchronously and feed results back through ImportSnapshots. Used by 'dagger
// trace' to fetch deeper spans on demand instead of streaming the whole trace.
func (fe *frontendPretty) SetSpanProvider(provider func(dagui.SpanID)) {
	fe.dispatch(func() {
		fe.spanProvider = provider
	})
}

// SetSupportProvider registers the fetcher for spans the rows' time
// breakdowns draw on that the view holds only references to.
func (fe *frontendPretty) SetSupportProvider(provider func([]dagui.SpanID)) {
	fe.dispatch(func() {
		fe.supportProvider = provider
	})
}

// RequestBreakdownSpans recalculates the view, which requests the spans its
// rows' time breakdowns draw on that it hasn't loaded, and reports whether
// it requested any.
func (fe *frontendPretty) RequestBreakdownSpans() bool {
	var requested bool
	done := make(chan struct{})
	fe.dispatch(func() {
		defer close(done)
		before := len(fe.requestedSupport)
		fe.recalculateViewLocked()
		requested = len(fe.requestedSupport) > before
	})
	<-done
	return requested
}

// requestBreakdownSpansLocked asks the support provider for the spans the
// rows' time breakdowns draw on that the view holds only references to,
// each once.
func (fe *frontendPretty) requestBreakdownSpansLocked() {
	if fe.supportProvider == nil {
		return
	}
	var ids []dagui.SpanID
	for _, row := range fe.rows.Order {
		if row.Span == nil {
			continue
		}
		row.Span.TimeBreakdownSpans(func(dep *dagui.Span) {
			if dep.Received || fe.requestedSupport[dep.ID] {
				return
			}
			if fe.requestedSupport == nil {
				fe.requestedSupport = make(map[dagui.SpanID]bool)
			}
			fe.requestedSupport[dep.ID] = true
			ids = append(ids, dep.ID)
		})
	}
	if len(ids) > 0 {
		fe.supportProvider(ids)
	}
}

// SetCallProvider registers the fetcher for call payloads this client lacks
// (CallFetcher).
func (fe *frontendPretty) SetCallProvider(provider func(digests, known []string) error) {
	fe.dispatch(func() {
		fe.callProvider = provider
	})
}

// requestCalls asks the call provider, off the event loop, for the recipe
// closures of the digests not asked for before (leaving out those of known
// calls, which this client holds), then runs then on the event loop with the
// fetch's error. It reports true while any of the digests is still being
// fetched: an action repeated meanwhile waits for the first fetch's
// continuation rather than failing. It reports false, running nothing, when
// there is no provider or every digest's fetch has finished: whatever failed
// for want of the payloads stands as it is.
func (fe *frontendPretty) requestCalls(digests, known []string, then func(error)) bool {
	if fe.callProvider == nil {
		return false
	}
	var fresh []string
	var inflight bool
	for _, digest := range digests {
		if digest == "" {
			continue
		}
		if fe.requestedCalls[digest] {
			inflight = inflight || fe.fetchingCalls[digest]
			continue
		}
		if fe.requestedCalls == nil {
			fe.requestedCalls = make(map[string]bool)
			fe.fetchingCalls = make(map[string]bool)
		}
		fe.requestedCalls[digest] = true
		fe.fetchingCalls[digest] = true
		fresh = append(fresh, digest)
	}
	if len(fresh) == 0 {
		return inflight
	}
	provider := fe.callProvider
	go func() {
		err := provider(fresh, known)
		fe.dispatch(func() {
			for _, digest := range fresh {
				delete(fe.fetchingCalls, digest)
			}
			if then != nil {
				then(err)
			}
			fe.Update()
		})
	}()
	return true
}

// messageCallDigests are the digests whose recipe closures an action on a
// conversation row needs: the LLM state the row carries, and the abandoned
// conversations of the rewinds not placed yet, through which alone a message
// they abandoned reaches its neighbors; and the calls whose closures bound
// those (see unplacedRewindDigests). The row's state is left out when this
// client can already rebuild it.
func (fe *frontendPretty) messageCallDigests(span *dagui.Span) (digests, known []string) {
	if fe.callHistoryMissing(span) {
		digests = append(digests, dagui.LLMCallCarrier(span).LLMCallDigest)
	}
	abandoned, adopted := fe.unplacedRewindDigests()
	return append(digests, abandoned...), adopted
}

// callHistoryMissing reports whether this client lacks part of the recipe
// of the LLM state span's row carries, so an action on the row that failed
// may succeed once it is fetched -- and one that failed for another reason
// (an image prompt, which the editor cannot hold) fetches nothing.
func (fe *frontendPretty) callHistoryMissing(span *dagui.Span) bool {
	carrier := dagui.LLMCallCarrier(span)
	if carrier == nil {
		return false
	}
	_, err := fe.db.CallIDForDigest(carrier.LLMCallDigest)
	return err != nil
}

// retryOnSpan continues an action on the row id once the call payloads it
// asked for have been fetched: a failed fetch says why; otherwise, while the
// row is still focused, the action runs again if check now passes, or says
// why it still cannot.
func (fe *frontendPretty) retryOnSpan(id dagui.SpanID, what string, action func(), check func() error) func(error) {
	return func(err error) {
		if err != nil {
			fe.setPromptError(callHistoryError("cannot "+what+" from here", err))
			return
		}
		if fe.FocusedSpan != id {
			return
		}
		if err := check(); err != nil {
			fe.setPromptError(fmt.Errorf("cannot %s from here: %w", what, err))
			return
		}
		action()
	}
}

// callHistoryError explains a failed fetch of the call payloads an action
// needed, and how to get them.
func callHistoryError(what string, err error) error {
	return fmt.Errorf("%s: the call history it needs could not be loaded (%w); /backfill loads all of it", what, err)
}

// SetFetchWaiter registers a callback that blocks until in-flight background
// fetches (issued via the span/log providers) have completed. The console uses
// it so a single HTTP request reflects the result of fetches a zoom/expand
// triggered, instead of returning before the async network round-trip lands.
// The live TUI doesn't need it -- it re-renders when results arrive -- so only
// the console settle calls it.
func (fe *frontendPretty) SetFetchWaiter(wait func()) {
	fe.dispatch(func() {
		fe.fetchWaiter = wait
	})
}

// requestSpans asks the span provider for a span's children, once. The provider
// only needs to be asked when the server reported children we haven't loaded
// yet (ChildCount exceeds the children we actually have); otherwise the subtree
// is already present and expanding it is purely local.
func (fe *frontendPretty) requestSpans(id dagui.SpanID) {
	span, ok := fe.db.Spans.Map[id]
	if !ok {
		// Span not loaded yet; it'll be requested once it's surfaced.
		return
	}
	if span.ChildCount == 0 {
		// Leaf span: nothing deeper to fetch.
		return
	}
	fe.requestSubtree(id)
}

// requestSubtree asks the span provider for a span's children even when its
// reported ChildCount is 0. ChildCount is unreliable for spans loaded outside
// the priority window -- e.g. external traces, whose priority MV is empty, so
// the spans arrive via the root-spans path carrying no child count -- which
// makes requestSpans treat them as leaves and never fetch. An explicit zoom is
// the user asking to see exactly this subtree, so fetch it regardless, mirroring
// what `dagger trace --span` does (it calls loader.listen directly, bypassing
// the child-count check). The requestedSpans dedup still prevents repeat fetches.
func (fe *frontendPretty) requestSubtree(id dagui.SpanID) {
	if fe.spanProvider == nil || !id.IsValid() {
		return
	}
	if fe.requestedSpans[id] {
		return
	}
	if _, ok := fe.db.Spans.Map[id]; !ok {
		// Span not loaded yet; it'll be requested once it's surfaced.
		return
	}
	if fe.requestedSpans == nil {
		fe.requestedSpans = make(map[dagui.SpanID]bool)
	}
	fe.requestedSpans[id] = true
	fe.spanProvider(id)
}

// ImportSnapshots folds a batch of span snapshots into the DB and refreshes the
// view. It's the snapshot-based counterpart to the OTLP ExportSpans path, for
// callers that already hold dagui snapshots (a remote frontend, tests).
// Mirrors the post-import bookkeeping ExportSpans does so logs and test views
// stay in sync.
func (fe *frontendPretty) ImportSnapshots(snapshots []dagui.SpanSnapshot) {
	if len(snapshots) == 0 {
		return
	}
	ids := make([]dagui.SpanID, len(snapshots))
	for i, s := range snapshots {
		ids[i] = s.ID
	}
	fe.dispatch(func() {
		fe.db.ImportSnapshots(snapshots)
		for _, id := range ids {
			fe.requestArrivedSpanLogs(id)
			if fe.logs.flushResolvedLogsForSpan(id) {
				fe.updateSpanTreesForLogs(id)
				fe.updateLogPagerForLogs(id)
			}
			if sr, ok := fe.spanTrees[id]; ok {
				// An update can carry attributes the span didn't start with.
				fe.trackTestOwnerTree(id, sr)
				sr.Update()
			}
		}
		fe.testsDirty = true
		// Don't recalculate here — set dirty flag so Render coalesces
		// multiple batches into one recalculate per frame.
		fe.viewDirty = true
		fe.Update()
	})
}

func (fe *frontendPretty) RevealAllSpans() {
	fe.dispatch(func() {
		fe.ZoomedSpan = dagui.SpanID{}
		fe.Update()
	})
}

// ZoomToSpan scopes the view to a span and treats it as expanded, mirroring the
// web UI's ?span= deep link. It pulls the span's logs and children on demand
// (via the registered providers) so 'dagger trace --span' can focus a subtree
// without loading the whole trace.
func (fe *frontendPretty) ZoomToSpan(id dagui.SpanID) {
	fe.dispatch(func() {
		if !id.IsValid() {
			return
		}
		fe.ZoomedSpan = id
		fe.pinnedZoom = id
		fe.FocusedSpan = id
		fe.autoFocus = false
		fe.setExpanded(id, true)
		fe.recalculateViewLocked()
		fe.Update()
	})
}

func (fe *frontendPretty) runWithTUI(ctx context.Context, run func(context.Context) (cleanups.CleanupF, error)) (rerr error) {
	// wire up the run so we can call it asynchronously with the TUI running
	fe.run = run
	// set up ctx cancellation so the TUI can interrupt via keypresses
	fe.runCtx, fe.interrupt = context.WithCancelCause(ctx)

	fe.quit = make(chan struct{})
	fe.backgroundReq = make(chan backgroundRequest)

	in, _ := findTTYs()
	if in == nil {
		tty, err := openInputTTY()
		if err != nil {
			return err
		}
		if tty != nil {
			in = tty
			defer tty.Close()
		}
	}
	// store in fe to use in Background processing
	fe.stdin = in

	// prevent browser.OpenURL from breaking the TUI if it fails
	browser.Stdout = fe.browserBuf
	browser.Stderr = fe.browserBuf

	// Create and start the TUI
	fe.ownsTerminal.Store(true)
	fe.startTUI()

	// Main loop: wait for quit or background requests
	for {
		select {
		case <-fe.quit:
			fe.tui.Stop()
			fe.termStopped = true
			fe.ownsTerminal.Store(false)

			if isOutputDrainError(fe.err) {
				return fe.err
			}
			// if the ctx was canceled, we don't need to return whatever random garbage
			// error string we got back; just return the ctx err.
			if fe.runCtx.Err() != nil {
				return context.Cause(fe.runCtx)
			}
			return fe.err

		case req := <-fe.backgroundReq:
			req.done <- fe.tui.Exec(func(in io.Reader, out io.Writer, errOut io.Writer) error {
				req.cmd.SetStdin(in)
				req.cmd.SetStdout(out)
				req.cmd.SetStderr(errOut)

				if req.raw {
					if stdin, ok := fe.stdin.(*os.File); ok {
						oldState, rawErr := term.MakeRaw(int(stdin.Fd()))
						if rawErr != nil {
							return rawErr
						}
						defer func() {
							if oldState != nil {
								term.Restore(int(stdin.Fd()), oldState)
							}
						}()
					}
				}
				return req.cmd.Run()
			})
		}
	}
}

func (fe *frontendPretty) startTUI() {
	if p := os.Getenv("TUIST_LOG"); p != "" {
		if f, err := os.Create(p); err == nil {
			fe.tui.SetDebugWriter(f)
		}
	}
	fe.setupTUI()
	fe.tui.Start()
}

// setupTUI installs the keymap bar and gives the frontend input focus. It is
// the non-goroutine portion of TUI bring-up, shared by the interactive
// startTUI and the headless test driver (which advances the TUI by hand via
// tui.Step instead of running the event loop).
func (fe *frontendPretty) setupTUI() {
	fe.keymapBar = &KeymapBar{
		Profile:          fe.profile,
		UsingCloudEngine: fe.UsingCloudEngine,
		Keys:             fe.keys,
		Hidden:           fe.keymapBarHidden,
	}
	fe.tui.AddChild(fe.keymapBar)
	fe.tui.SetFocus(fe)
}

func (fe *frontendPretty) inputFocused() bool {
	return fe.tui != nil && fe.textInput != nil && fe.tui.IsFocused(fe.textInput)
}

func (fe *frontendPretty) formFocused() bool {
	return fe.tui != nil && fe.activeForm != nil && fe.tui.IsFocused(fe.activeForm.wrap)
}

func (fe *frontendPretty) searchFocused() bool {
	return fe.tui != nil && fe.searchInput != nil && fe.tui.IsFocused(fe.searchInput)
}

func (fe *frontendPretty) logSearchFocused() bool {
	return fe.tui != nil && fe.logSearchInput != nil && fe.tui.IsFocused(fe.logSearchInput)
}

func (fe *frontendPretty) logPagerFocused() bool {
	return fe.tui != nil && fe.logPager != nil && fe.tui.IsFocused(fe.logPager)
}

func (fe *frontendPretty) testsFocusTarget() tuist.Component {
	if fe.fullscreenTests == nil {
		return nil
	}
	if children := fe.fullscreenTests.focusedChildren; children != nil && children.focusedSpan.IsValid() && children.sync() {
		if children.scope.rows != nil && children.scope.rows.BySpan[children.focusedSpan] != nil {
			if tree := children.scope.spanTrees[children.focusedSpan]; tree != nil {
				return tree
			}
		}
	}
	return fe.fullscreenTests
}

func (fe *frontendPretty) testsFocused() bool {
	if fe.tui == nil || !fe.testsMode || fe.fullscreenTests == nil {
		return false
	}
	focused := fe.tui.Focused()
	if focused == fe.fullscreenTests {
		return true
	}
	for _, children := range fe.testSpanChildren {
		for _, tree := range children.scope.spanTrees {
			if focused == tree {
				return true
			}
		}
	}
	return false
}

func (fe *frontendPretty) navigationFocused() bool {
	if fe.tui == nil {
		return false
	}
	focused := fe.tui.Focused()
	if focused == fe {
		return true
	}
	if v, ok := focused.(*ApprovalView); ok && !v.approval.finished {
		// An approval holds focus only while navigating onto it.
		return true
	}
	for _, tree := range fe.spanTrees {
		if focused == tree {
			return true
		}
	}
	return false
}

// navigationTarget is the component navigation hands keyboard focus to: the
// approval on the cursor's row, if any -- which it arms, as focus is about to
// land on it -- else the row.
func (fe *frontendPretty) navigationTarget() tuist.Component {
	if a := fe.focusableApproval(); a != nil {
		if !a.armed {
			fe.armApproval(a)
		}
		return a.view
	}
	if fe.FocusedSpan.IsValid() {
		if tree := fe.spanTrees[fe.FocusedSpan]; tree != nil {
			return tree
		}
	}
	return fe
}

func (fe *frontendPretty) focusNavigationTarget() {
	fe.tui.SetFocus(fe.navigationTarget())
	fe.syncHardwareCursor()
}

// syncHardwareCursor keeps terminal cursor visibility as a rendering side
// effect of Tuist focus. It is never consulted to decide who receives input.
func (fe *frontendPretty) syncHardwareCursor() {
	if fe.tui == nil {
		return
	}
	focused := fe.tui.Focused()
	show := focused != nil && (focused == fe.textInput || focused == fe.searchInput ||
		focused == fe.logSearchInput || (fe.activeForm != nil && focused == fe.activeForm.wrap))
	fe.tui.SetShowHardwareCursor(show)
}

// OnMount is called by tuist when the component is mounted into the TUI tree.
// It starts the frame ticker and, on the first mount, spawns the run function.
func (fe *frontendPretty) OnMount(ctx tuist.Context) {
	if !fe.spawned && fe.run != nil {
		fe.spawned = true
		// Spawn the run function
		go fe.spawnRun()
	}
}

// recordKeyPress updates the pressed-key state on both the frontend and the
// keymapBar component, then schedules a clear after the highlight fades.
func (fe *frontendPretty) recordKeyPress(keyStr string) {
	fe.pressedKey = keyStr
	fe.pressedKeyAt = time.Now()
	if fe.keymapBar != nil {
		fe.keymapBar.PressedKey = keyStr
		fe.keymapBar.PressedKeyAt = fe.pressedKeyAt
	}
	fe.refreshPressedKey()
	fe.scheduleKeypressClear()
}

// refreshPressedKey re-renders whatever lights up the pressed key: the keymap
// bar and bubble, and the shell's hint when the key is one it names.
func (fe *frontendPretty) refreshPressedKey() {
	fe.refreshKeymap()
	if fe.promptFrame != nil && (fe.pressedKey == hudToggleKey || slices.Contains(keymapToggleKeys, fe.pressedKey)) {
		fe.promptFrame.Update()
	}
}

// scheduleKeypressClear starts a one-shot timer that re-renders the keymap
// after the keypress highlight fades. Replaces the old polling frameLoop.
func (fe *frontendPretty) scheduleKeypressClear() {
	go func() {
		time.Sleep(keypressDuration + 50*time.Millisecond)
		fe.dispatch(fe.refreshPressedKey)
	}()
}

func (fe *frontendPretty) spawnRun() {
	cleanup, err := fe.run(fe.runCtx)
	fe.dispatch(func() {
		if !fe.NoExit || fe.interrupted {
			if cleanup != nil {
				go func() {
					resultErr := errors.Join(err, cleanup())
					fe.dispatch(func() {
						fe.handleDone(resultErr)
					})
				}()
			} else {
				fe.handleDone(err)
			}
		} else {
			fe.cleanup = func() {
				if cleanup != nil {
					if cleanErr := cleanup(); cleanErr != nil {
						fe.dispatch(func() { fe.err = errors.Join(fe.err, cleanErr) })
					}
				}
			}
			fe.handleDone(err)
		}
	})
}

func (fe *frontendPretty) handleDone(err error) {
	slog.Debug("run finished", "err", err)
	fe.notifyRunDone(err)
	fe.done = true
	fe.err = err
	if isOutputDrainError(err) {
		// A failed log drain may never deliver exporter EOF.
		fe.quitting = true
		fe.doQuit()
		return
	}
	if fe.eof && (!fe.NoExit || fe.interrupted) {
		fe.quitting = true
		fe.doQuit()
	}
	fe.Update()
}

func (fe *frontendPretty) handleEOF() {
	slog.Debug("got EOF")
	fe.eof = true
	if fe.done && (!fe.NoExit || fe.interrupted) {
		fe.quitting = true
		fe.doQuit()
	}
	fe.Update()
}

func (fe *frontendPretty) doQuit() {
	// Mark the frontend dirty so the final live frame observes fe.quitting and
	// renders blank instead of reusing cached progress rows. Without this, the
	// TUI can leave stale live output above the final render when NoExit exits
	// via q after the run has already completed.
	fe.Update()

	// Remove the keymap bar so it doesn't appear in the final frame.
	if fe.keymapBar != nil {
		fe.tui.RemoveChild(fe.keymapBar)
	}
	select {
	case <-fe.quit:
		// already closed
	default:
		close(fe.quit)
	}
}

// FinalRender is called after the program has finished running and prints the
// final output after the TUI has exited.
func (fe *frontendPretty) FinalRender(w io.Writer) error {
	if exitCode, ok := renderQuietError(w, fe.err); ok {
		return ExitError{OriginalCode: exitCode, Original: fe.err}
	}

	// the final report's rows read the waiting below them as of the end
	fe.updateRowWaitsLocked(0)
	fe.setupFinalRenderLocked()

	out := NewOutput(w, termenv.WithProfile(fe.profile))

	// Only separate the primary output from a report actually rendered above it.
	var rendered bool
	if fe.commandView != nil || fe.Debug || fe.Verbosity >= dagui.ShowCompletedVerbosity || fe.err != nil || fe.db.HasTests() || fe.db.HasChecks() || fe.db.HasGenerators() || fe.db.HasConversation() || fe.db.HasGenerateReport() {
		for _, line := range fe.tui.RenderLines() {
			fmt.Fprintln(w, line)
			rendered = true
		}

		if fe.msgPreFinalRender.Len() > 0 {
			defer func() {
				fmt.Fprintln(w)
				var telemetryErr error
				if p := fe.telemetryError.Load(); p != nil {
					telemetryErr = *p
				}
				handleTelemetryErrorOutput(w, out, telemetryErr)
				fmt.Fprintln(os.Stderr, fe.msgPreFinalRender.String())
			}()
		}
	}

	if fe.err != nil && fe.shell == nil {
		if fe.hasShownRootError() {
			// If we've already shown the root cause error for the command, we can
			// skip displaying the primary output and error, since it's just a poorer
			// representation of the same error (`Error: input: ...`)
			if fe.reportOnly {
				// Only the error re-print is redundant, though: the stdout
				// stream is the command's own result (e.g. a shell script's
				// output from before it failed), so still write it.
				if err := writePrimaryOutput(w, fe.db, fe.primarySpan(), false, rendered); err != nil {
					return err
				}
			}
			var exitErr ExitError
			if errors.As(fe.err, &exitErr) {
				return exitErr
			}
			// Keep the failed command's exit code (e.g. a shell script's failed
			// exec must exit with the exec's own code) instead of flattening
			// every rendered error to 1.
			var execErr *core.ExecError
			if errors.As(fe.err, &execErr) {
				return ExitError{OriginalCode: execErr.ExitCode, Original: fe.err}
			}
			return ExitError{OriginalCode: 1, Original: fe.err}
		}
	}

	// Write the primary output log to stdout/stderr, unless the report's
	// caller prints the primary span's output itself (reportHideLogSpans).
	if fe.reportOnly && fe.reportHideLogSpans[fe.primarySpan()] {
		return nil
	}
	if fe.reportOnly {
		// In report mode a failed run's root cause is already rendered above
		// (renderRootCauseSection); the primary span's stderr stream is that
		// same output wrapped by the engine as `Error: ... Stdout: ... Stderr:
		// ...`. Writing it here would duplicate the root cause (and reprint
		// the raw, un-vterm'd stream). But the stdout stream is the command's
		// own result — e.g. a shell script's output from before it failed —
		// so write that, matching the streaming frontends. A passing run
		// still writes both streams.
		//
		// Only drop stderr when the root cause actually rendered, though:
		// client-side failures carry no span origins (e.g. cobra usage
		// errors, whose "Run '... --help' for usage." hint lives on the
		// primary span's stderr), so nothing above covered that stream and
		// dropping it here would lose it entirely.
		if primary := fe.db.Spans.Map[fe.primarySpan()]; primary != nil && primary.IsFailedOrCausedFailure() {
			return writePrimaryOutput(w, fe.db, fe.primarySpan(), !fe.hasShownRootError(), rendered)
		}
	}
	return renderPrimaryOutputFor(w, fe.db, fe.primarySpan(), rendered)
}

func (fe *frontendPretty) SpanExporter() sdktrace.SpanExporter {
	return prettySpanExporter{fe}
}

type prettySpanExporter struct {
	*frontendPretty
}

func (fe prettySpanExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	// Copy the slice — the OTel SDK reuses it after ExportSpans returns,
	// and Dispatch runs asynchronously on the UI goroutine.
	spansCopy := make([]sdktrace.ReadOnlySpan, len(spans))
	copy(spansCopy, spans)
	fe.dispatch(func() {
		fe.exportSpansLocked(context.Background(), spansCopy)
	})
	return nil
}

// exportSpansLocked ingests spans and brings the view's state up to date
// with them. ctx is passed on to the DB (e.g. dagui.FoldFill).
func (fe *frontendPretty) exportSpansLocked(ctx context.Context, spans []sdktrace.ReadOnlySpan) {
	fe.db.ExportSpans(ctx, spans)
	for _, s := range spans {
		id := dagui.SpanID{SpanID: s.SpanContext().SpanID()}
		fe.requestArrivedSpanLogs(id)
		if fe.logs.flushResolvedLogsForSpan(id) {
			fe.updateSpanTreesForLogs(id)
			fe.updateLogPagerForLogs(id)
		}
		if sr, ok := fe.spanTrees[id]; ok {
			// An update can carry attributes the span didn't start with.
			fe.trackTestOwnerTree(id, sr)
			sr.Update()
		}
	}
	fe.testsDirty = true
	for view := range fe.spanLists {
		view.UpdateAll()
	}
	if fe.commandView != nil {
		fe.commandView.Update()
	}
	fe.updateAgentRoster()
	fe.notifyAgentSteps()
	// Don't recalculate here — set dirty flag so Render coalesces
	// multiple ExportSpans batches into one recalculate per frame.
	fe.viewDirty = true
	fe.Update()
}

func (fe *frontendPretty) updateSpanTreesForLogs(spanID dagui.SpanID) {
	if !spanID.IsValid() {
		return
	}
	if sr, ok := fe.spanTrees[spanID]; ok {
		sr.Update()
	}
	// The inline LogsView memoizes Vterm.View(); its content isn't an input the
	// owner's sync() compares, so push an Update when logs arrive. Look up the
	// span's views directly: scanning every LogsView in the session, once per
	// log record, grew with the session.
	for _, toolArgs := range []bool{false, true} {
		if lv, ok := fe.logsViews[logsViewKey{spanID: spanID, toolArgs: toolArgs}]; ok {
			lv.Update()
		}
	}
	if _, _, rolledUp := fe.logs.findRollUpSpan(spanID); rolledUp {
		for id := spanID; ; {
			span := fe.db.Spans.Map[id]
			if span == nil || span.Boundary || span.Encapsulate || span.Internal {
				break
			}
			if span.RollUpLogs {
				if sr, ok := fe.spanTrees[id]; ok {
					sr.Update()
				}
				// The rolled-up lines land in the roll-up span's own Vterm, so
				// its memoized LogsView must be invalidated too — an *expanded*
				// roll-up row (a promoted `dagger start` service) renders through
				// it and would otherwise freeze at its first-paint content.
				if lv, ok := fe.logsViews[logsViewKey{spanID: id}]; ok {
					lv.Update()
				}
				break
			}
			if !span.ParentID.IsValid() {
				break
			}
			id = span.ParentID
		}
	}
}

func (fe *frontendPretty) Shutdown(ctx context.Context) error {
	if err := fe.db.Shutdown(ctx); err != nil {
		return err
	}
	return fe.Close()
}

func (fe *frontendPretty) LogExporter() sdklog.Exporter {
	return prettyLogExporter{frontendPretty: fe}
}

type prettyLogExporter struct {
	*frontendPretty
	// read is set for the exporter display text read on demand arrives on
	// (SetLiveLogs), which the live trace's own display text must reach.
	read bool
}

func (fe prettyLogExporter) Export(ctx context.Context, logs []sdklog.Record) error {
	// Copy the slice — the OTel SDK reuses it after Export returns.
	logsCopy := make([]sdklog.Record, len(logs))
	copy(logsCopy, logs)
	filter := LiveLogsFilter(ctx)
	fe.dispatch(func() {
		if fe.read && filter != nil {
			logsCopy = filter(logsCopy, fe.logs.placement)
		}
		logSpanIDs := make(map[dagui.SpanID]struct{})
		for _, log := range logsCopy {
			spanID := fe.db.LogTargetSpanID(log)
			logSpanIDs[spanID] = struct{}{}
			fe.updateSpanTreesForLogs(spanID)
		}
		logsCopy = fe.db.IngestLogs(logsCopy)
		if live := fe.liveLogsTrace; live.IsValid() && !fe.read {
			// This process's own display text: the store returns it to
			// the spans that read it, so rendering it here would show it
			// twice.
			logsCopy = slices.DeleteFunc(logsCopy, func(log sdklog.Record) bool {
				return log.TraceID() == live.TraceID
			})
		}
		fe.logs.Export(context.Background(), logsCopy)
		for spanID := range logSpanIDs {
			fe.updateLogPagerForLogs(spanID)
		}
		if fe.testLogSpans == nil {
			fe.testLogSpans = make(map[dagui.SpanID]struct{})
		}
		maps.Copy(fe.testLogSpans, logSpanIDs)
		for view := range fe.spanLists {
			view.UpdateAll()
		}
		if fe.commandView != nil {
			fe.commandView.Update()
		}
		// Agent state rides control records on the log stream, so a state
		// change arrives here rather than on a span.
		fe.updateAgentRoster()
		// So do conversation commits: a control revision with a new
		// snapshot digest marks a step boundary, which is the cue to refresh
		// the focused conversation's UI surfaces.
		fe.notifyAgentSteps()
		fe.Update()
	})
	return nil
}

func (fe *frontendPretty) ForceFlush(context.Context) error {
	return nil
}

func (fe *frontendPretty) Close() error {
	if fe.tui != nil {
		fe.dispatch(func() {
			fe.handleEOF()
		})
	}
	return nil
}

func (fe *frontendPretty) MetricExporter() sdkmetric.Exporter {
	return FrontendMetricExporter{fe}
}

type FrontendMetricExporter struct {
	*frontendPretty
}

func (fe FrontendMetricExporter) Export(ctx context.Context, resourceMetrics *metricdata.ResourceMetrics) error {
	// Copy the data — the OTel SDK reuses the ResourceMetrics after Export
	// returns (via a sync.Pool in PeriodicReader), and dispatch runs
	// asynchronously on the UI goroutine.
	metricsCopy := cloneResourceMetrics(resourceMetrics)
	fe.dispatch(func() {
		fe.db.MetricExporter().Export(ctx, metricsCopy)
		fe.Update()
	})
	return nil
}

// cloneResourceMetrics returns a shallow-enough copy of rm so that the
// caller can safely read it after the original is recycled by the SDK.
func cloneResourceMetrics(rm *metricdata.ResourceMetrics) *metricdata.ResourceMetrics {
	out := &metricdata.ResourceMetrics{
		Resource: rm.Resource,
	}
	if len(rm.ScopeMetrics) > 0 {
		out.ScopeMetrics = make([]metricdata.ScopeMetrics, len(rm.ScopeMetrics))
		for i, sm := range rm.ScopeMetrics {
			out.ScopeMetrics[i].Scope = sm.Scope
			if len(sm.Metrics) > 0 {
				out.ScopeMetrics[i].Metrics = make([]metricdata.Metrics, len(sm.Metrics))
				copy(out.ScopeMetrics[i].Metrics, sm.Metrics)
			}
		}
	}
	return out
}

func (fe FrontendMetricExporter) Temporality(ik sdkmetric.InstrumentKind) metricdata.Temporality {
	return fe.db.Temporality(ik)
}

func (fe FrontendMetricExporter) Aggregation(ik sdkmetric.InstrumentKind) sdkmetric.Aggregation {
	return fe.db.Aggregation(ik)
}

func (fe FrontendMetricExporter) ForceFlush(context.Context) error {
	return nil
}

// TerminalStdin is implemented by frontends whose terminal keeps the only
// reader on stdin after they stop.
type TerminalStdin interface {
	Stdin() io.Reader
}

// Stdin returns the input the terminal reader forwards. tuist's reader lives
// for the process and discards input once the TUI stops, so a prompt reading
// os.Stdin after Run never sees a key.
func (fe *frontendPretty) Stdin() io.Reader {
	if !fe.termStopped {
		return os.Stdin
	}
	if fe.termStdin == nil {
		pr, pw := io.Pipe()
		fe.term.SetInputPassthrough(pw)
		fe.termStdin = pr
		fe.termStdinPW = pw
	}
	return fe.termStdin
}

// StandaloneFormInput hands the terminal's input stream to one standalone
// prompt at a time. Each prompt gets a fresh pipe so a reader goroutine its
// program fails to shut down blocks on a closed pipe instead of stealing a
// later prompt's keystrokes; restore re-routes input to the long-lived prompt
// reader (if Stdin was handed out) or back to discard.
func (fe *frontendPretty) StandaloneFormInput() (io.Reader, func(), bool) {
	if !fe.termStopped {
		// The terminal never ran (or is still running): os.Stdin has no
		// competing reader from us, so the form can own it directly.
		return nil, nil, false
	}
	pr, pw := io.Pipe()
	fe.term.SetInputPassthrough(pw)
	restore := func() {
		if fe.termStdinPW != nil {
			fe.term.SetInputPassthrough(fe.termStdinPW)
		} else {
			fe.term.SetInputPassthrough(nil)
		}
		pw.Close()
	}
	return pr, restore, true
}

func (fe *frontendPretty) Background(cmd ExecCommand, raw bool) error {
	if fe.backgroundReq == nil {
		// Only the interactive TUI (runWithTUI) can hand the screen to a
		// terminal session; in report and console modes the channel is never
		// created and sending would block forever.
		return fmt.Errorf("running a terminal without the TUI is not supported")
	}
	errs := make(chan error, 1)
	fe.backgroundReq <- backgroundRequest{
		cmd:  cmd,
		raw:  raw,
		done: errs,
	}
	return <-errs
}

func (fe *frontendPretty) keys(out *termenv.Output) []key.Binding { //nolint:gocyclo
	if fe.formFocused() {
		return fe.activeForm.model.KeyBinds()
	}
	if binds := fe.approvalKeys(); binds != nil {
		return binds
	}
	if view, ok := fe.commandView.(interface{ HideKeymap() bool }); ok && view.HideKeymap() {
		return nil
	}

	var quitMsg string
	if fe.interrupted {
		quitMsg = "quit!"
	} else if fe.shell != nil {
		quitMsg = "interrupt"
	} else {
		quitMsg = "quit"
	}

	noExitHelp := "no exit"
	if fe.NoExit {
		color := termenv.ANSIYellow
		if fe.done || fe.interrupted {
			color = termenv.ANSIRed
		}
		noExitHelp = out.String(noExitHelp).Foreground(color).String()
	}
	if fe.searchFocused() || fe.logSearchFocused() {
		return []key.Binding{
			key.NewBinding(key.WithKeys("enter"),
				key.WithHelp("enter", "search")),
			key.NewBinding(key.WithKeys("esc", "alt+esc"),
				key.WithHelp("esc", "cancel")),
		}
	}
	if fe.logPagerFocused() {
		return []key.Binding{
			key.NewBinding(key.WithKeys("↑↓", "up", "down", "j", "k"),
				key.WithHelp("↑↓", "scroll")),
			key.NewBinding(key.WithKeys("pgup", "pgdown", "space"),
				key.WithHelp("pgup", "page")),
			key.NewBinding(key.WithKeys("home"),
				key.WithHelp("home", "top")),
			key.NewBinding(key.WithKeys("end"),
				key.WithHelp("end", "bottom")),
			key.NewBinding(key.WithKeys("/"),
				key.WithHelp("/", "search")),
			key.NewBinding(key.WithKeys("n"),
				key.WithHelp("n", "next"),
				KeyEnabled(fe.logPager.SearchQuery != "")),
			key.NewBinding(key.WithKeys("N"),
				key.WithHelp("N", "prev"),
				KeyEnabled(fe.logPager.SearchQuery != "")),
			key.NewBinding(key.WithKeys("esc", "alt+esc"),
				key.WithHelp("esc", "back")),
			key.NewBinding(key.WithKeys("q"),
				key.WithHelp("q", "back")),
			key.NewBinding(key.WithKeys("ctrl+c"),
				key.WithHelp("ctrl+c", quitMsg)),
		}
	}
	if fe.diffViewerFocused() {
		return fe.diffViewerKeys(quitMsg)
	}
	var focused *dagui.Span
	if fe.testsFocused() {
		enterHelp := "detail"
		enterEnabled := false
		if fe.fullscreenTests != nil {
			focused = fe.currentLogSpan()
			enterEnabled = fe.fullscreenTests.FocusedNodeCanFocusDetail()
			if expanded, isGroup := fe.fullscreenTests.FocusedPassedGroupExpanded(); isGroup {
				enterEnabled = true
				enterHelp = "expand"
				if expanded {
					enterHelp = "collapse"
				}
			}
		}
		logSpan := fe.currentLogSpan()
		return []key.Binding{
			key.NewBinding(key.WithKeys("T"),
				key.WithHelp("T", "trace")),
			key.NewBinding(key.WithKeys("↑↓", "up", "down", "j", "k"),
				key.WithHelp("↑↓", "select")),
			key.NewBinding(key.WithKeys("home"),
				key.WithHelp("home", "first")),
			key.NewBinding(key.WithKeys("end", "space"),
				key.WithHelp("end", "last")),
			key.NewBinding(key.WithKeys("enter", "right", "l"),
				key.WithHelp("enter", enterHelp),
				KeyEnabled(enterEnabled)),
			key.NewBinding(key.WithKeys("t"),
				key.WithHelp("t", "start terminal"),
				KeyEnabled(focused != nil && fe.terminalCallback(focused) != nil)),
			key.NewBinding(key.WithKeys("L"),
				key.WithHelp("L", "logs"),
				KeyEnabled(fe.spanHasLogs(logSpan))),
			key.NewBinding(key.WithKeys("esc", "alt+esc"),
				key.WithHelp("esc", "trace")),
			key.NewBinding(key.WithKeys("q"),
				key.WithHelp("q", "trace")),
			key.NewBinding(key.WithKeys("ctrl+c"),
				key.WithHelp("ctrl+c", quitMsg)),
		}
	}
	if fe.inputFocused() {
		bnds := []key.Binding{
			key.NewBinding(key.WithKeys("esc", "alt+esc"), key.WithHelp("esc", "nav mode")),
			fe.hudBinding(),
			key.NewBinding(key.WithKeys(diffViewerKey), key.WithHelp(diffViewerKey, "view diff"),
				KeyEnabled(fe.hasDiffs())),
		}
		if fe.queuedMsgLabel != nil && fe.queuedMsgLabel.Message() != "" && !fe.queuedMsgLabel.Sent() {
			bnds = append(bnds,
				key.NewBinding(key.WithKeys("alt+up"), key.WithHelp("alt+↑", "edit queued")),
			)
		}
		// Roster focus is shown only once there is more than one agent to
		// switch between. A single-agent roster remains a state display.
		bnds = append(bnds, fe.promptAgentBindings()...)
		if len(fe.approvals) > 0 {
			// First, so a truncated keymap still names it.
			bnds = append([]key.Binding{key.NewBinding(key.WithKeys(approvalJumpKey),
				key.WithHelp("alt+a", "answer approval"))}, bnds...)
		}
		if fe.acceptsPromptImages() {
			bnds = append(bnds, key.NewBinding(key.WithKeys("ctrl+v"), key.WithHelp("ctrl+v", "paste image")))
		}
		if len(fe.promptImages) > 0 && fe.textInput.Value() == "" {
			bnds = append(bnds, key.NewBinding(key.WithKeys("backspace"), key.WithHelp("backspace", "remove image")))
		}
		if fe.shell != nil {
			bnds = append(bnds, fe.shell.KeyBindings(out)...)
		}
		return bnds
	}
	if fe.FocusedSpan.IsValid() {
		focused = fe.db.Spans.Map[fe.FocusedSpan]
	}
	binds := []key.Binding{
		key.NewBinding(key.WithKeys("i", "tab"),
			key.WithHelp("i", "input mode"),
			KeyEnabled(fe.shell != nil)),
		fe.hudBinding(KeyEnabled(fe.shell != nil || fe.notificationOverlay != nil)),
		key.NewBinding(key.WithKeys("w"),
			key.WithHelp("w", out.Hyperlink(fe.cloudURL, "web")),
			KeyEnabled(fe.cloudURL != "")),
		key.NewBinding(key.WithKeys("T"),
			key.WithHelp("T", "tests"),
			KeyEnabled(fe.hasTestsForFocus())),
		key.NewBinding(key.WithKeys(diffViewerKey),
			key.WithHelp(diffViewerKey, "view diff"),
			KeyEnabled(fe.hasDiffs())),
		key.NewBinding(key.WithKeys("←↑↓→", "up", "down", "left", "right", "h", "j", "k", "l"),
			key.WithHelp("←↑↓→", "move")),
		key.NewBinding(key.WithKeys("home"),
			key.WithHelp("home", "first")),
		key.NewBinding(key.WithKeys("end", "space"),
			key.WithHelp("end", "last")),
		key.NewBinding(key.WithKeys("+/-", "+", "-"),
			key.WithHelp("+/-", fmt.Sprintf("verbosity=%d", fe.Verbosity))),
		key.NewBinding(key.WithKeys("E"),
			key.WithHelp("E", noExitHelp)),
		key.NewBinding(key.WithKeys("C"),
			key.WithHelp("C", onlyRunningHelp(fe.OnlyRunning))),
		key.NewBinding(key.WithKeys("q", "ctrl+c"),
			key.WithHelp("q", quitMsg)),
		key.NewBinding(key.WithKeys("esc", "alt+esc"),
			key.WithHelp("esc", fe.escHelp()),
			KeyEnabled(fe.searchQuery != "" || (fe.ZoomedSpan.IsValid() && fe.ZoomedSpan != fe.db.PrimarySpan))),
		key.NewBinding(key.WithKeys("r"),
			key.WithHelp("r", "go to error"),
			KeyEnabled(focused != nil && len(focused.ErrorOrigins.Spans()) > 0)),
		key.NewBinding(key.WithKeys("p"),
			key.WithHelp("p", progressToggleHelp(fe.progressExpanded[fe.FocusedSpan])),
			KeyEnabled(focused != nil && fe.spanHasProgressRollup(fe.FocusedSpan))),
		key.NewBinding(key.WithKeys("t"),
			key.WithHelp("t", "start terminal"),
			KeyEnabled(focused != nil && fe.terminalCallback(focused) != nil),
		),
		key.NewBinding(key.WithKeys("b"),
			key.WithHelp("b", "branch"),
			KeyEnabled(focused != nil && spanLLMCallDigest(focused) != "" && fe.shell != nil),
		),
		key.NewBinding(key.WithKeys("e"),
			key.WithHelp("e", "edit prompt"),
			KeyEnabled(fe.editablePrompt(focused)),
		),
		key.NewBinding(key.WithKeys("L"),
			key.WithHelp("L", "logs"),
			KeyEnabled(fe.spanHasLogs(focused) || fe.logStream != nil),
		),
		key.NewBinding(key.WithKeys("/"),
			key.WithHelp("/", "search")),
		key.NewBinding(key.WithKeys("n"),
			key.WithHelp("n", fe.searchCountHint()),
			KeyEnabled(fe.searchQuery != "")),
		key.NewBinding(key.WithKeys("N"),
			key.WithHelp("N", "prev"),
			KeyEnabled(fe.searchQuery != "")),
	}
	if len(fe.approvals) > 0 {
		// First, so a truncated keymap still says how to reach a blocked
		// agent's approval.
		binds = append([]key.Binding{key.NewBinding(key.WithKeys(approvalNavKey, approvalJumpKey),
			key.WithHelp(approvalNavKey, "answer approval"))}, binds...)
	}
	// Roster focus uses unmodified keys because nav mode is the one place they
	// are free, and is shown only once there is more than one agent to switch.
	if fe.agentRoster != nil && fe.agentRoster.Switchable() {
		binds = append(binds,
			key.NewBinding(key.WithKeys("1…9", "1", "2", "3", "4", "5", "6", "7", "8", "9"),
				key.WithHelp("1…9", "focus agent")),
			key.NewBinding(key.WithKeys("`"),
				key.WithHelp("`", "last agent"),
				KeyEnabled(fe.lastFocusedAgent != "")),
			key.NewBinding(key.WithKeys("[/]", "[", "]"),
				key.WithHelp("[/]", "prev/next agent"),
				KeyEnabled(fe.addressableAgentCount() > 1)),
		)
	}
	return binds
}

// keymapBarHidden reports whether the keymap bar at the bottom of the screen
// is hidden: in the shell it is, so the agent tabs anchor the bottom, and the
// hint above the prompt points at the keymap bubble instead.
func (fe *frontendPretty) keymapBarHidden() bool {
	return fe.promptFrame != nil
}

func (fe *frontendPretty) keymapHeight() int {
	if fe.keymapBarHidden() {
		return 0
	}
	return 2
}

// promptAgentBindings are prompt mode's roster focus keys, shared by the diff
// viewer, which also leaves bare digits and brackets to its own use. They are
// shown only once there is more than one agent to switch between.
func (fe *frontendPretty) promptAgentBindings() []key.Binding {
	if fe.agentRoster == nil || !fe.agentRoster.Switchable() {
		return nil
	}
	return []key.Binding{
		key.NewBinding(key.WithKeys("ctrl+1"), key.WithHelp("ctrl+1…9", "focus agent")),
		key.NewBinding(key.WithKeys(agentLastKey), key.WithHelp("alt+l", "last agent"),
			KeyEnabled(fe.lastFocusedAgent != "")),
		key.NewBinding(key.WithKeys("alt+[", "alt+]"), key.WithHelp("alt+[/]", "prev/next agent"),
			KeyEnabled(fe.addressableAgentCount() > 1)),
	}
}

func (fe *frontendPretty) escHelp() string {
	if fe.searchQuery != "" {
		return "clear search"
	}
	return "unzoom"
}

// searchCountHint is the "n" key's help: "next", with the match count.
func (fe *frontendPretty) searchCountHint() string {
	// Logs not loaded may be left out of what was searched.
	scope := fe.searchScope()
	// Past the read-back cap the count is a lower bound: more spans match.
	var more string
	if fe.searchFoldedMore > 0 || fe.searchFoldedLost > 0 {
		more = "+"
	}
	if len(fe.searchMatches) == 0 {
		return "next (0" + more + scope + ")"
	}
	return fmt.Sprintf("next (%d/%d%s%s)", fe.searchIdx+1, len(fe.searchMatches), more, scope)
}

func KeyEnabled(enabled bool) key.BindingOpt {
	return func(b *key.Binding) {
		b.SetEnabled(enabled)
	}
}

func isEscapeKey(keyStr string) bool {
	return keyStr == "esc" || keyStr == "alt+esc"
}

// ---------- tuist.Component -------------------------------------------------

// Render implements tuist.Component. It produces the full TUI output as lines.
func (fe *frontendPretty) Render(ctx tuist.Context) {
	if fe.fold != nil {
		fe.fold.frameRendering()
	}
	if !fe.finalRender && (fe.backgrounded || fe.quitting) {
		return
	}
	fe.claims = newRenderClaims()
	fe.interleavedLogs = nil
	if !fe.finalRender {
		// Update window dimensions before choosing the screen body. Command-owned
		// views embed the same trace renderers, which depend on this state for
		// wrapping, log sizing, and resize handling.
		fe.setWindowSizeLocked(windowSize{Width: ctx.Width, Height: ctx.ScreenHeight()})
	} else if fe.contentWidth <= 0 {
		// Final render without a live TUI (report mode). Set to 0
		// so the renderer doesn't truncate (maxLiteralLen = 0).
		fe.contentWidth = 0
	}
	// Coalesce the test view updates of every batch since the last frame,
	// before any view (command-owned ones included) renders.
	fe.flushTestViews()
	if fe.commandView != nil {
		fe.RenderChild(ctx, fe.commandView)
		return
	}

	// Coalesce deferred view updates. Multiple ExportSpans batches may
	// have set viewDirty since the last frame — recalculate once now.
	if fe.viewDirty {
		fe.viewDirty = false
		fe.recalculateViewLocked()
	}
	fe.syncTerminalTitle()

	// Refresh search on every frame — picks up new log output via
	// midterm's incremental search (only re-scans changed rows).
	if fe.searchQuery != "" {
		fe.refreshSearchMatches()
	}

	r := newRenderer(fe.db, fe.contentWidth/2, fe.FrontendOpts, fe.finalRender)
	if !fe.finalRender {
		r.enableCallSimplification(ctx.Width)
	}

	if fe.finalRender {
		fe.renderFinalReport(ctx, r)
		return
	}

	if fe.logPager != nil {
		fe.logPager.RefreshSearch()
		fe.renderLogPager(ctx)
		return
	}

	if fe.diffViewer != nil {
		fe.renderDiffViewer(ctx)
		return
	}

	if fe.testsMode {
		fe.renderTestsView(ctx)
		return
	}

	// Capture the zoom header so its height can be reserved out of the body crop.
	zoomHeader := fe.renderZoomHeader(ctx, r)

	// Seed test-case claims for the checks whose inline rollups render below, so
	// the global tests section (rendered first, just below) subtracts them
	// instead of repeating every check's tests. See claimInlineTestCases.
	fe.claimInlineTestCases()

	// Pre-render chrome below progress. Global tests are rendered before
	// progress so their claims can suppress duplicate test logs in the trace
	// rows above them.
	globalTestLines := fe.renderGlobalTests(ctx, false)
	// The zoomed span's own logs read as part of what happened beneath it:
	// where they can, they go between its rows, in the order they were
	// logged, rather than piling up beneath them all.
	var logsLines []string
	if logs := fe.zoomedLogs(); logs != nil {
		if fe.interleavesZoomedLogs(logs) {
			fe.interleavedLogs = logs
		} else {
			logsLines = fe.renderLogsLines(logs, "")
		}
	}

	// Lines the TUI renders as siblings outside this component, which are
	// always shown and so must be reserved out of the screen height: the keymap
	// bar, error label, text input, form, and search input.
	reserved := fe.keymapHeight()
	reserved += fe.errorLabelHeight()
	reserved += fe.queuedMessageHeight() // queuedMsgLabel is a sibling, not rendered here
	reserved += fe.statusLineHeight()    // statusLine is a sibling, not rendered here
	reserved += fe.editlineHeight()
	reserved += fe.formHeight()
	if fe.searchInput != nil {
		reserved++
	}

	// Assemble progress + chrome, then crop the bottom to what fits. The focused
	// progress rows are anchored at the focused row's header by
	// renderProgressLines (passed the reserved + zoom-header height so they get
	// exactly the body area), and the chrome below (logs, then the global tests
	// summary) sits beneath them -- so cropping the bottom makes the chrome, not
	// the focused header, what scrolls offscreen. This is the "main content wins"
	// rule: reserving the chrome's FULL height up front -- the old behaviour --
	// let a tall global TESTS block squeeze progress until the focused row's own
	// header scrolled off the top.
	//
	// The chrome still gets a bounded reservation (up to half the body): its
	// render above already registered claims that suppress the same logs in the
	// progress rows, so cropping it away entirely would leave a failing test's
	// detail rendered nowhere -- suppressed in the tree by a section that never
	// appears.
	chrome := joinSections(logsLines, globalTestLines)
	chromeReserve := 0
	if h := ctx.ScreenHeight(); h > 0 && len(chrome) > 0 {
		if avail := h - reserved - len(zoomHeader); avail > 0 {
			// +1 for the gap line after progress.
			chromeReserve = min(len(chrome)+1, avail/2)
		}
	}
	// Approvals with no row to sit under yet render right below the rows,
	// ahead of the chrome, so cropping never hides them.
	floating := fe.renderFloatingApprovals(ctx)
	progressReserve := reserved + len(zoomHeader) + chromeReserve + len(floating)
	progressLines := fe.renderProgressLines(r, ctx, progressReserve)
	// An approval whose row the window left off screen gets a one-line cue
	// in the same place, so nothing blocked goes unseen. The cues take room
	// from the rows, so render them again around it.
	if cues := fe.renderApprovalCues(); len(cues) > 0 {
		progressLines = fe.renderProgressLines(r, ctx, progressReserve+len(cues)+1)
	}
	// The keymap supplies its own leading gap; content sections only need
	// separators between them, not a trailing blank line.
	body := joinSections(
		progressLines,
		joinSections(fe.renderApprovalCues(), floating),
		chrome,
	)

	// Crop the bottom to the rows available for the body: the screen minus the
	// always-shown siblings and the pinned zoom header. A non-positive
	// ScreenHeight means the height is unknown (RenderLines / the report discovery
	// render, before a frame sizes the terminal) -- render everything, like the
	// old behaviour.
	//
	// In flowing (shell/prompt) mode we also render everything: tuist pushes the
	// overflow into the terminal's native scrollback (see flowingMode), so old
	// output scrolls off the top like a normal REPL while the pinned live region
	// -- rendered as siblings below -- stays at the bottom of the frame.
	if h := ctx.ScreenHeight(); h > 0 && !fe.flowingMode() {
		if avail := h - reserved - len(zoomHeader); avail > 0 && len(body) > avail {
			body = body[:avail]
		}
	}

	// The zoom header is pinned above the body so the zoomed span stays in view.
	ctx.Lines(zoomHeader...)
	ctx.Lines(body...)
	// NOTE: textInput, active forms, and keymapBar are rendered as siblings in the
	// TUI container, not here (accounted for in reserved above). Their cursors
	// propagate through tuist automatically.
}

// joinSections joins the non-empty sections in order, separated by one blank
// line each.
func joinSections(sections ...[]string) []string {
	var out []string
	for _, section := range sections {
		if len(section) == 0 {
			continue
		}
		if len(out) > 0 {
			out = append(out, "")
		}
		out = append(out, section...)
	}
	return out
}

// renderZoomHeader renders the zoomed span as a full-width title bar, matching
// the log pager's title (frontend_log_pager.go). The rich row's colours are
// flattened to plain text so the bar stays uniform and legible on the background.
func (fe *frontendPretty) renderZoomHeader(ctx tuist.Context, r *renderer) []string {
	if fe.rowsView == nil || fe.rowsView.Zoomed == nil || fe.rowsView.Zoomed.ID == fe.db.PrimarySpan {
		return nil
	}

	zoomBuf := new(strings.Builder)
	zoomOut := NewOutput(zoomBuf, termenv.WithProfile(fe.profile))
	span := fe.rowsView.Zoomed
	if span.Message != "" {
		// The zoom body owns this span's logs. A message's normal step title
		// embeds those logs, which would repeat (and clip) its text and media
		// in the pinned bar. Title the span itself here instead.
		_ = r.renderSpan(zoomOut, span, span.Name)
		fe.renderDurationDynamic(ctx, zoomOut, r, span, fe, true)
		fe.renderStatus(zoomOut, span)
	} else {
		fe.renderStep(ctx, zoomOut, r, &dagui.TraceRow{
			Span:     span,
			Expanded: true,
		}, fe, false)
	}
	titleOut := NewOutput(io.Discard, termenv.WithProfile(fe.profile))
	var zoomHeader []string
	for _, line := range strings.Split(strings.TrimSuffix(zoomBuf.String(), "\n"), "\n") {
		if ctx.Width > 0 && !isKittyImageLine(line) {
			line = titleOut.String(padANSI(clipPlain(ansi.Strip(line), ctx.Width), ctx.Width)).
				Foreground(termenv.ANSIWhite).Background(testSidebarRowBG).Bold().String()
		}
		zoomHeader = append(zoomHeader, line)
	}
	return append(zoomHeader, "") // blank line separating the bar from the content
}

// renderFinalReport renders the whole-trace report for the final
// (non-interactive) render: the overall verdict header, the root cause, the
// checks breakdown, tests, and re-run suggestions -- no live-TUI chrome or
// truncation. r is the renderer Render already built for this frame.
//
//nolint:gocyclo // one section per report concern; splitting obscures the layout
func (fe *frontendPretty) renderFinalReport(ctx tuist.Context, r *renderer) {
	// Final render: emit progress rows and any unscoped tests, no chrome or truncation.
	pol := fe.renderPolicy()
	zoomed := fe.rowsView != nil && fe.rowsView.Zoomed != nil &&
		fe.rowsView.Zoomed.ID != fe.primarySpan()

	// Lead the whole-trace report with the overall verdict -- did it pass or
	// fail, what command ran, and the top-level error -- the one-glance summary
	// the server-computed summary used to provide. A zoom titles itself below.
	// A subtree-scoped report skips it: the verdict is the enclosing run's, not
	// the subtree's.
	if !zoomed && !fe.reportScopedSubtree {
		if hdr := fe.renderTraceHeader(r); len(hdr) > 0 {
			ctx.Lines(hdr...)
			ctx.Line("")
		}
	}

	// When scoped to a span (e.g. --test/--span/--check), title the subtree
	// with the zoomed span so it isn't a headless, mysteriously indented tree.
	if zoomed {
		zoomBuf := new(strings.Builder)
		zoomOut := NewOutput(zoomBuf, termenv.WithProfile(fe.profile))
		fe.renderStep(ctx, zoomOut, r, &dagui.TraceRow{
			Span:     fe.rowsView.Zoomed,
			Expanded: true,
		}, fe, false)
		linesFromView(ctx, zoomBuf.String())
		ctx.Line("") // separate the header from its content
	}

	rootCauseRendered := false
	if pol.showRootCause {
		// XXX: we always render the root cause for now, even when the same
		// failing span also shows up under a test below (the cause often
		// lives in a test, which already prints it -- so this can repeat the
		// test's logs). This is where a dedupe conditional would go, e.g.
		// skip an origin already covered by a rendered test. Compare both
		// cases on the litmus trace (a0d14706d2b326f778989c181585e9df):
		//   with root cause (current):
		//     dagger trace a0d14706d2b326f778989c181585e9df --full --check "test-split:test-container"
		//   without it (tests carry the cause):
		//     DAGGER_TRACE_RENDER=root dagger trace a0d14706d2b326f778989c181585e9df --full --check "test-split:test-container"
		if rcLines := fe.renderRootCauseSection(ctx, r, false); len(rcLines) > 0 {
			ctx.Lines(rcLines...)
			ctx.Line("")
			rootCauseRendered = true
		}
	}

	// At the root, render the checks reveal-independently: a CHECKS heading
	// with the pass/fail breakdown, then every surfaced check nested under
	// its parent (renderChecksSection). This replaces the reveal-based
	// progress rows, which miss checks nested under another check and drop
	// passing ones. Fall back to the progress tree when there are no surfaced
	// checks (e.g. a plain trace, or one whose only checks are test fixtures).
	var renderedRows bool
	if fe.RootFilter != nil && !zoomed {
		lines := fe.renderProgressLines(r, ctx, 0)
		ctx.Lines(lines...)
		renderedRows = len(lines) > 0
	} else if checkLines := fe.checksReport(ctx, r, zoomed); len(checkLines) > 0 {
		ctx.Lines(checkLines...)
		renderedRows = true
	} else if genRows := fe.generatorsReport(ctx, r, zoomed); len(genRows) > 0 {
		// A `dagger generate` run: surface the generators reveal-independently,
		// the generator analog of the checks section.
		ctx.Lines(genRows...)
		renderedRows = true
		// Skipped unloadable modules can accompany the generators that did run.
		if skipLines := fe.generateReport(ctx, r, zoomed); len(skipLines) > 0 {
			ctx.Line("")
			ctx.Lines(skipLines...)
		}
	} else if genLines := fe.generateReport(ctx, r, zoomed); len(genLines) > 0 {
		// A successful `dagger generate` that skipped an unloadable module:
		// surface the skips in their own persisted section instead of the raw
		// progress tree, which collapses on exit 0.
		ctx.Lines(genLines...)
		renderedRows = true
	}
	// At the root, render the LLM conversation reveal-independently: a
	// CONVERSATION heading then every surfaced message nested under the tool call
	// that spawned it (renderConversationSection). This is the message analog of
	// the checks section -- it surfaces the transcript at the top level of any
	// trace that ran an LLM, without the reveal bubbling or the shell's manual
	// zoom. When both checks and a conversation surface (rare), the conversation
	// follows the checks with a blank line between.
	//
	// A shell session instead reprints the transcript it showed live, with the
	// same layout (see shellTranscript), so exiting doesn't reflow the
	// conversation into the report's style.
	if fe.ranShell && !zoomed {
		if lines := fe.renderProgressLines(r, ctx, 0); len(lines) > 0 {
			if renderedRows {
				ctx.Line("")
			}
			ctx.Lines(lines...)
			renderedRows = true
		}
	} else if convLines := fe.conversationReport(ctx, r, zoomed); len(convLines) > 0 {
		if renderedRows {
			ctx.Line("")
		}
		ctx.Lines(convLines...)
		renderedRows = true
	}
	if !renderedRows && !fe.reportHideSpanTree &&
		(!rootCauseRendered || fe.Verbosity >= dagui.ShowCompletedVerbosity) {
		// Only fall back to the raw progress tree when there's nothing better.
		// A plain `dagger call` failure renders its root cause above; dumping
		// the bootstrap spans (connect / load workspace / parsing args) under
		// it would just be noise. At -v the tree renders anyway: it carries
		// context the cause section alone can't -- which module call owns the
		// failure, and which downstream calls stayed pending rather than
		// cascading the error.
		progressLines := fe.renderProgressLines(r, ctx, 0)
		ctx.Lines(progressLines...)
		renderedRows = len(progressLines) > 0
	}

	// List every surfaced service instance (running or exited, with its
	// command line and span handle) after the main rows, never in place of
	// them -- services are easy to lose in the raw tree (their exec spans are
	// passthrough-hidden), and their logs are often the first thing a
	// debugging session needs. Agent runs only: an agent may see nothing but
	// this report, while a human already watched the service run in the tree
	// above, where the install span carries its logs and health checks.
	if fe.agentStyle() {
		if svcLines := fe.servicesReport(ctx, r, zoomed); len(svcLines) > 0 {
			if renderedRows {
				ctx.Line("")
			}
			ctx.Lines(svcLines...)
			renderedRows = true
		}
	}

	if zoomed && pol.showOwnDescendantLogs {
		// Surface the scoped span's own rolled-up failure logs, the same
		// error-anchored window and '--log' hint the summary uses.
		logOut := NewOutput(io.Discard, termenv.WithProfile(fe.profile))
		if logLines := fe.renderZoomedFinalLogs(logOut, ""); len(logLines) > 0 {
			ctx.Line("")
			ctx.Lines(logLines...)
		}
	} else if zoomed && pol.showSubtests {
		// Zoomed to a check: show the tests beneath it (with their logs)
		// instead of the check's own rolled-up descendant log dump.
		if testLines := fe.renderZoomedCheckTests(ctx, fe.rowsView.Zoomed); len(testLines) > 0 {
			ctx.Line("")
			ctx.Lines(testLines...)
		}
	} else if !zoomed && pol.showSubtests {
		if testLines := fe.renderGlobalTests(ctx, true); len(testLines) > 0 {
			if renderedRows {
				ctx.Line("")
			}
			ctx.Lines(testLines...)
		}
	}

	if pol.showRootCauseLast {
		// After the tree, so claims are populated: only origins the tree didn't
		// already tell in full (error AND logs) render here.
		if rcLines := fe.renderRootCauseSection(ctx, r, true); len(rcLines) > 0 {
			if renderedRows {
				ctx.Line("")
			}
			ctx.Lines(rcLines...)
		}
	}

	if pol.showSuggestions {
		var zoomSpan *dagui.Span
		if zoomed {
			zoomSpan = fe.rowsView.Zoomed
		}
		if rerunLines := fe.renderRerunSection(zoomSpan); len(rerunLines) > 0 {
			ctx.Line("")
			ctx.Lines(rerunLines...)
		}
		if suggLines := fe.renderSuggestionsSection(zoomSpan); len(suggLines) > 0 {
			ctx.Line("")
			ctx.Lines(suggLines...)
		}
	}
}

// linesFromView splits a string view into lines and emits them via ctx.
func linesFromView(ctx tuist.Context, view string) {
	if view == "" {
		return
	}
	ctx.Lines(strings.Split(strings.TrimSuffix(view, "\n"), "\n")...)
}

// renderTraceHeader renders the trace's overall verdict at the top of the
// whole-trace report: the invoked command, whether it passed or failed, and the
// top-level error. The sections below explain the failure in detail; this is the
// one-glance outcome the server-computed summary used to lead with.
func (fe *frontendPretty) renderTraceHeader(r *renderer) []string {
	root := fe.db.RootSpan
	if root == nil {
		return nil
	}
	out := NewOutput(io.Discard, termenv.WithProfile(fe.profile))

	icon, word, color := IconSuccess, "PASSED", termenv.ANSIGreen
	switch {
	case root.IsFailed():
		icon, word, color = IconFailure, "FAILED", termenv.ANSIRed
	case root.IsRunning():
		icon, word, color = Diamond, "RUNNING", termenv.ANSIYellow
	}
	status := out.String(fmt.Sprintf("%s %s", icon, word)).Foreground(color).String()
	lines := []string{reportHeadingLine(out, fe.agentStyle(), "TRACE") + "  " + status}

	name := root.Name
	if name == "" {
		name = "-"
	}
	dur := out.String(dagui.FormatDuration(root.Activity.Duration(r.now))).Faint().String()
	lines = append(lines, fmt.Sprintf("%s  %s", name, dur))

	// Top-level error, traceparent markers stripped (they're cross-SDK plumbing,
	// not part of the message). The detailed cause is rendered below.
	if root.IsFailed() {
		if msg := stripTraceparent(root.Status.Description); strings.TrimSpace(msg) != "" {
			for _, ln := range strings.Split(strings.TrimRight(msg, "\n"), "\n") {
				if strings.TrimSpace(ln) == "" {
					continue
				}
				lines = append(lines, out.String("! "+ln).Foreground(termenv.ANSIRed).String())
			}
		}
	}
	return lines
}

// stripTraceparent removes the cross-SDK "[traceparent:<trace>-<span>]" error
// markers (and any whitespace before them) from a message. It applies the same
// regex otel-go itself cleans messages with, so the two can't disagree about
// the marker format.
func stripTraceparent(s string) string {
	return telemetry.ErrorOriginRegex.ReplaceAllString(s, "")
}

// renderZoomedFinalLogs renders the zoomed span's rolled-up logs for the final
// report -- the same error-anchored window and '--log' hint the test
// summary uses -- so 'dagger trace --test X' surfaces X's failure output
// (its descendants having been fetched and re-keyed onto it).
func (fe *frontendPretty) renderZoomedFinalLogs(out TermOutput, indent string) []string {
	span, ok := fe.db.Spans.Map[fe.ZoomedSpan]
	if !ok {
		return nil
	}
	fe.requestLogsOnRender(fe.ZoomedSpan)
	logs := fe.logs.Logs[fe.ZoomedSpan]
	if logs == nil || logs.UsedHeight() == 0 {
		return nil
	}
	var buf strings.Builder
	if err := logs.PrintRaw(&buf); err != nil {
		return nil
	}
	rawLines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	return errorWindowLines(out, rawLines, indent, fe.traceViewCommand(), traceLogsHintTarget(span))
}

// renderZoomedCheckTests renders the tests beneath a zoomed check as inline
// summaries -- the same way they appear under the check in the unscoped report.
// When zoomed to a check the check is rendered as the (headerized) zoom root, so
// the normal renderInlineTests path doesn't fire; this surfaces them explicitly.
func (fe *frontendPretty) renderZoomedCheckTests(ctx tuist.Context, span *dagui.Span) []string {
	if span == nil || span.CheckName == "" {
		return nil
	}
	view := fe.db.TestViewForSpan(span)
	if !view.HasTests() {
		return nil
	}
	tv := &TestView{
		Profile:         fe.profile,
		AgentStyle:      fe.agentStyle(),
		Logs:            fe.logs.Logs,
		RequestLogs:     fe.requestLogsOnRender,
		SummaryIndent:   2,
		SummaryLogLines: -1,
		TraceCommand:    fe.traceViewCommand(),
		// On screen, and in a rollup a shell's transcript frames, its log
		// windows fit the width they're given.
		FitWidth: fe.framesRollups(),
	}
	width := ctx.Width
	if width <= 0 {
		width = finalRenderTestsWidth
	}
	if !tv.FitWidth {
		width = max(width, finalRenderTestsWidth)
	}
	out := NewOutput(new(strings.Builder), termenv.WithProfile(fe.profile))
	lines := tv.renderTestSummaryLines(out, view, width, finalTestViewHeight(tv))
	if len(lines) == 0 {
		return nil
	}
	fe.claims.claimTestReport(span, view)
	return lines
}

// agentStyle reports whether opts should render for an AI agent rather than a
// human at a terminal: either the caller said so explicitly
// (FrontendOpts.AgentStyle -- the engine-side report path, which has no
// environment to sniff) or the CLI's environment detection says so.
//
// This is the single place the two halves are combined; render code asks for
// it via frontendPretty.agentStyle (or a component's own AgentStyle field).
func agentStyle(opts *dagui.FrontendOpts) bool {
	return opts.AgentStyle || RunningInAgent()
}

// agentStyle reports whether this frontend is rendering for an AI agent.
func (fe *frontendPretty) agentStyle() bool {
	return agentStyle(fe.Opts())
}

// reportHeadingLine renders a section title in the failure summary's style
// (daggercmd.section, which idtui can't import without a cycle): a flat,
// greppable "== TITLE ==" marker under an AI agent, or a bold heading for
// humans.
func reportHeadingLine(out TermOutput, agent bool, title string) string {
	if agent {
		return fmt.Sprintf("== %s ==", title)
	}
	return out.String(title).Bold().String()
}

// reportSectionLines renders a titled block: the heading from reportHeadingLine
// with the body left at the margin under an agent or indented two spaces for
// humans. body lines are pre-rendered and may already carry styling.
func reportSectionLines(out TermOutput, agent bool, title string, body []string) []string {
	if len(body) == 0 {
		return nil
	}
	lines := make([]string, 0, len(body)+1)
	lines = append(lines, reportHeadingLine(out, agent, title))
	for _, b := range body {
		switch {
		case agent, b == "":
			lines = append(lines, b)
		default:
			lines = append(lines, "  "+b)
		}
	}
	return lines
}

// renderSuggestionsSection prints copy-paste trace view commands (prefixed by
// traceViewCommand: 'dagger trace' or 'dagger cloud traces view', whichever
// reads the trace from where it was found) that
// scope the report to a single failure, so the reader learns how to drill in
// with --check/--test. At the root it points at failed checks (and any failed
// tests not under a check); zoomed to a check it points at that check's failed
// tests. Returns nil when there's nothing to drill into or no trace ID to build
// a command from. Controlled by traceRenderPolicy.showSuggestions at the call site.
func (fe *frontendPretty) renderSuggestionsSection(zoomed *dagui.Span) []string {
	if fe.db == nil || fe.traceID == "" {
		return nil
	}

	var targets []string
	seen := map[string]bool{}
	add := func(span *dagui.Span) {
		if span == nil {
			return
		}
		sel := traceSpanTarget(span)
		if sel == "" || seen[sel] {
			return
		}
		seen[sel] = true
		targets = append(targets, sel)
	}

	if zoomed != nil && zoomed.CheckName != "" {
		for _, node := range failingLeafTestCases(fe.db.TestViewForSpan(zoomed)) {
			add(node.Span)
		}
	} else {
		// Root: surface the failed checks (broad) and the failing tests beneath
		// them (specific), so the reader can jump straight to either level. Use
		// the boundary-respecting check set so checks a test intentionally runs as
		// fixtures aren't suggested -- matching the CHECKS section and count.
		var walkChecks func(ns []*dagui.CheckNode)
		walkChecks = func(ns []*dagui.CheckNode) {
			for _, n := range ns {
				if n.Failed() {
					add(n.Span)
				}
				walkChecks(n.Children)
			}
		}
		walkChecks(fe.reportChecks())
		for _, node := range failingLeafTestCases(fe.db.TestView()) {
			add(node.Span)
		}
		// Plain call (no checks, no tests) that failed: point at the root-cause
		// origin span(s) so the reader has a span id and a command to pull the
		// failure's full logs. Without this a checkless/testless failure renders
		// no drill-in footer at all -- the one thing the summary always provided.
		// Mirror renderPolicy's showRootCause guard so a *passing* trace with
		// boundary-contained fixture failures doesn't surface those as drill-ins.
		root := fe.db.RootSpan
		if len(targets) == 0 && root != nil && root.IsFailed() &&
			len(fe.reportChecks()) == 0 {
			if tv := fe.db.TestView(); tv == nil || !tv.HasTests() {
				for _, origin := range fe.checkRootCauses(root) {
					add(origin)
				}
			}
		}
	}

	if len(targets) == 0 {
		return nil
	}

	out := NewOutput(io.Discard, termenv.WithProfile(fe.profile))
	traceCommand := fe.traceViewCommand()
	body := make([]string, 0, len(targets))
	for _, sel := range targets {
		body = append(body, traceCommand+" "+sel)
	}
	return reportSectionLines(out, fe.agentStyle(), "MORE DETAILS", body)
}

// renderRerunSection prints copy-paste commands to re-run the failed checks,
// split by intent so the two very different actions read distinctly. For a Cloud
// trace that ran in Dagger native CI it emits a "RE-RUN IN CI" section ('dagger
// cloud checks rerun' scoped to the trace's commit) followed by "RUN LOCALLY" ('dagger
// check'); otherwise it emits just "RUN LOCALLY". The "RUN LOCALLY" section can
// be overridden by FrontendOpts.RerunSuggestion, for consumers that don't have
// a CLI to run. Only outermost
// checks are re-runnable, so sub-checks roll up to their root; a collection
// group is the exception, since each of its items is re-runnable locally. A failed
// staleness check also gets a "REGENERATE" section ('dagger generate' for its
// generator), since running the generator is what fixes it. Returns nil when
// no failed check applies. Controlled by showSuggestions at the call site.
//
//nolint:gocyclo // one section per rerun kind; splitting obscures the layout
func (fe *frontendPretty) renderRerunSection(zoomed *dagui.Span) []string {
	if fe.db == nil {
		return nil
	}
	roots := fe.reportChecks()

	var names []string
	seen := map[string]bool{}
	// A failed staleness check is fixed by running its generator, so the
	// re-runnable checks' failed generator checks get a `dagger generate` too.
	var generators []string
	seenGenerator := map[string]bool{}
	var addGenerators func(n *dagui.CheckNode)
	addGenerators = func(n *dagui.CheckNode) {
		if !n.Failed() {
			return
		}
		if gen := n.Span.CheckGenerator; gen != "" && !seenGenerator[gen] {
			seenGenerator[gen] = true
			generators = append(generators, gen)
		}
		for _, child := range n.Children {
			addGenerators(child)
		}
	}
	addLocal := func(n *dagui.CheckNode) {
		if seen[n.Name] {
			return
		}
		seen[n.Name] = true
		names = append(names, n.Name)
		addGenerators(n)
	}
	// Native CI reports a collection as its group check, so a CI re-run
	// targets the group. Locally, each failed item is its own re-runnable
	// check, named by the address that selects it; the group itself is only
	// suggested when no item failed (e.g. it was cancelled before any ran).
	var ciNames []string
	seenCI := map[string]bool{}
	add := func(n *dagui.CheckNode) {
		if n.Name == "" {
			return
		}
		ciName := n.Name
		if group := collectionGroupOf(n.Span); group != nil {
			ciName = group.CheckName
		}
		if !seenCI[ciName] {
			seenCI[ciName] = true
			ciNames = append(ciNames, ciName)
		}
		if n.Span.CheckCollectionGroup {
			var failedItem bool
			for _, item := range n.Children {
				if item.Name != "" && item.Failed() {
					failedItem = true
					addLocal(item)
				}
			}
			if failedItem {
				return
			}
		}
		addLocal(n)
	}

	switch {
	case zoomed != nil && zoomed.CheckName != "":
		// Zoomed to a check: re-run its outermost surfaced check (the re-runnable
		// unit), if that check failed. Within a collection, the unit is the
		// zoomed item.
		root := outermostSurfacedCheck(roots, zoomed.CheckName)
		if root != nil && root.Span.CheckCollectionGroup && root.Name != zoomed.CheckName {
			root = outermostSurfacedCheck(root.Children, zoomed.CheckName)
		}
		if root != nil && root.Failed() {
			add(root)
		}
	case zoomed == nil:
		// Whole trace: re-run every failed outermost check.
		for _, n := range roots {
			if n.Failed() {
				add(n)
			}
		}
	}

	if len(names) == 0 {
		return nil
	}

	out := NewOutput(io.Discard, termenv.WithProfile(fe.profile))
	var lines []string

	// Re-run the check in CI (Dagger native CI only, scoped to the trace's
	// commit). A distinct section from the local reproduce: it kicks off a fresh
	// Cloud run, it doesn't run anything here.
	if fe.ciMeta != nil && fe.ciMeta.isNativeCI && fe.ciMeta.commit != "" {
		body := make([]string, 0, len(ciNames))
		for _, name := range ciNames {
			body = append(body, fmt.Sprintf("dagger cloud checks rerun --commit %s --check %q", fe.ciMeta.commit, name))
		}
		lines = append(lines, reportSectionLines(out, fe.agentStyle(), "RE-RUN IN CI", body)...)
	}

	// Run the check locally to reproduce (and then fix) the failure against your
	// working tree. A caller may inject its own vocabulary here (e.g. a tool
	// call instead of a CLI command) via FrontendOpts.RerunSuggestion.
	heading := "RUN LOCALLY"
	body := make([]string, 0, len(names))
	for _, name := range names {
		body = append(body, fmt.Sprintf("dagger check %q", name))
	}
	if hook := fe.RerunSuggestion; hook != nil {
		hookHeading, hookBody := hook(names)
		if hookHeading != "" {
			heading = hookHeading
		}
		body = hookBody
		// The hook owns the vocabulary; a CLI command would be noise to it.
		generators = nil
	}
	if len(body) > 0 {
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, reportSectionLines(out, fe.agentStyle(), heading, body)...)
	}

	// Run the generators whose staleness checks failed, to fix them. An agent
	// must choose what to do with the changeset up front (see
	// generateChangesetDisposition), so spell out applying it.
	if len(generators) > 0 {
		cmd := "dagger generate"
		if fe.agentStyle() {
			cmd += " -y"
		}
		body := make([]string, 0, len(generators))
		for _, gen := range generators {
			body = append(body, fmt.Sprintf("%s %q", cmd, gen))
		}
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, reportSectionLines(out, fe.agentStyle(), "REGENERATE", body)...)
	}

	return lines
}

// collectionGroupOf returns the collection group check span is, or sits
// beneath, or nil. It walks the span's ancestors rather than the surfaced
// tree, which a zoom into one item scopes to that item.
func collectionGroupOf(span *dagui.Span) *dagui.Span {
	for ; span != nil; span = span.ParentSpan {
		if span.CheckCollectionGroup {
			return span
		}
	}
	return nil
}

// outermostSurfacedCheck returns the top-level surfaced check whose subtree
// contains checkName (itself included), or nil. It maps a (possibly nested)
// check to the outermost unit that 'dagger cloud checks rerun'/'dagger check' can target.
func outermostSurfacedCheck(roots []*dagui.CheckNode, checkName string) *dagui.CheckNode {
	var contains func(n *dagui.CheckNode) bool
	contains = func(n *dagui.CheckNode) bool {
		if n.Name == checkName {
			return true
		}
		for _, c := range n.Children {
			if contains(c) {
				return true
			}
		}
		return false
	}
	for _, root := range roots {
		if contains(root) {
			return root
		}
	}
	return nil
}

// renderChecksHeader renders the top-level "CHECKS" heading -- the tally of the
// trace's root checks -- to sit above the root-level check rows (which carry
// their own tree indentation, so they're left unwrapped). Each parent check
// nests its own CHECKS header for its sub-checks (see renderChecksSection), the
// way a check nests a TESTS header for its tests, so this top tally counts the
// roots only; the per-level tallies live on the nested headers.
func (fe *frontendPretty) renderChecksHeader() []string {
	out := NewOutput(io.Discard, termenv.WithProfile(fe.profile))
	return []string{checksHeaderLine(out, fe.agentStyle(), fe.reportChecks())}
}

// checksHeaderLine renders a "CHECKS" heading with the failed/passed tally for
// the given checks joined onto the same line (mirroring the TESTS header). The
// nodes are the checks listed directly beneath this header -- a level -- so the
// tally agrees with what's rendered right under it.
func checksHeaderLine(out TermOutput, agent bool, nodes []*dagui.CheckNode) string {
	line := reportHeadingLine(out, agent, "CHECKS")
	for _, part := range checkBreakdownPartsFor(out, nodes) {
		line += "  " + part
	}
	return line
}

// checkBreakdownPartsFor renders the failed/passed tallies as "✘ N failed" /
// "✔ N passed" parts (via the test summary's renderer, so the two headers stay
// in visual lockstep) for the given checks, counted directly rather than
// recursively: each CHECKS header tallies the checks listed directly beneath
// it. A collection group counts as its items, the checks that ran, so the
// tally reads as it did before items were grouped. Boundaries are already
// honored by SurfacedChecks, so checks a test intentionally runs aren't among
// the nodes. NB: with incremental --full loading the passed tally only covers
// checks already fetched.
func checkBreakdownPartsFor(out TermOutput, nodes []*dagui.CheckNode) []string {
	spans := make([]*dagui.Span, 0, len(nodes))
	for _, n := range nodes {
		if n.Span.CheckCollectionGroup && len(n.Children) > 0 {
			for _, item := range n.Children {
				spans = append(spans, item.Span)
			}
			continue
		}
		spans = append(spans, n.Span)
	}
	return renderTestCountParts(out, surfacedSpanCounts(spans))
}

// zoomedLogs returns the zoomed span's logs, when the live view shows them
// with its rows: nil when it has none, or when something else shows them.
func (fe *frontendPretty) zoomedLogs() *Vterm {
	fe.requestLogsOnRender(fe.ZoomedSpan)
	logs := fe.logs.Logs[fe.ZoomedSpan]
	if logs == nil || fe.claims.hasLog(fe.ZoomedSpan) || fe.hasShownRootError() {
		return nil
	}
	return logs
}

// interleavesZoomedLogs reports whether the zoomed span's logs, which
// zoomedLogs returned, render between its top-level trees in the order they
// were logged (see renderZoomedLogSegments) rather than in a region of their
// own beneath them all.
//
// Only flowing mode interleaves: there the logs flow into scrollback with
// the rows around them, as they would in a terminal. A viewport-clipped
// view crops its rows around the focused one, which would crop away the
// newest logs; beneath the rows they keep the room reserved for them.
//
// Logs that can't be split by time (see Vterm.TimeRows) keep to the region
// beneath the rows, all of them, even once some showed between the rows:
// the zoomed span of a live session logs plain text, so this is rare.
func (fe *frontendPretty) interleavesZoomedLogs(logs *Vterm) bool {
	if !fe.flowingMode() || fe.rowsView == nil {
		return false
	}
	_, _, ok := logs.TimeRows(nil)
	return ok
}

// zoomedLogSegmentKey names a piece of a log: the log, and the rows of its
// screen the piece spans.
type zoomedLogSegmentKey struct {
	src      *Vterm
	from, to int
}

// zoomedLogSegment is a rendered piece of a log, as of stamp.
type zoomedLogSegment struct {
	stamp VtermRowsStamp
	lines []string
	used  bool
}

// renderZoomedLogSegments splits logs at the start time of each of trees and
// renders the pieces: the lines logged before trees[i] started, for each i,
// then those logged after the last one did. It returns nil for nil logs.
func (fe *frontendPretty) renderZoomedLogSegments(logs *Vterm, trees []*SpanTreeView) [][]string {
	if logs == nil {
		clear(fe.zoomedLogSegments)
		return nil
	}
	starts := make([]time.Time, len(trees))
	for i, tree := range trees {
		if span := fe.db.Spans.Map[tree.spanID]; span != nil {
			starts[i] = span.StartTime
		}
	}
	// Prefix first: the screen is laid out at the width the prefix leaves.
	logs.SetPrefix("")
	rows, used, ok := logs.TimeRows(starts)
	if !ok {
		return nil
	}
	if fe.zoomedLogSegments == nil {
		fe.zoomedLogSegments = make(map[zoomedLogSegmentKey]*zoomedLogSegment)
	}
	// Only pieces reaching down to a row written since they rendered render
	// again: a log mostly grows at its end, into its last piece.
	stamp := logs.RowsStamp()
	touchedRow, touched := logs.TakeTouchedRow()
	segments := make([][]string, len(trees)+1)
	from := 0
	for i := range segments {
		to := used
		if i < len(rows) {
			to = rows[i]
		}
		if to > from {
			key := zoomedLogSegmentKey{src: logs, from: from, to: to}
			seg := fe.zoomedLogSegments[key]
			if seg == nil {
				seg = &zoomedLogSegment{}
				fe.zoomedLogSegments[key] = seg
			}
			if seg.lines == nil || seg.stamp != stamp || touched && to > touchedRow {
				seg.lines = trimBlankTail(logs.RenderRows(from, to))
				seg.stamp = stamp
			}
			seg.used = true
			segments[i] = seg.lines
		}
		from = to
	}
	// Forget the pieces this split no longer makes.
	for key, seg := range fe.zoomedLogSegments {
		if !seg.used {
			delete(fe.zoomedLogSegments, key)
		}
		seg.used = false
	}
	return segments
}

// trimBlankTail drops the blank lines ending lines: a piece of a log ends
// with its last line's newline, not a blank line.
func trimBlankTail(lines []string) []string {
	for len(lines) > 0 && strings.TrimSpace(ansi.Strip(lines[len(lines)-1])) == "" {
		lines = lines[:len(lines)-1]
	}
	if lines == nil {
		return []string{}
	}
	return lines
}

// renderLogsLines returns the zoomed span's log output as lines, the tail
// of it that fits a third of the screen, for logs that aren't interleaved
// with the rows (see interleavesZoomedLogs).
func (fe *frontendPretty) renderLogsLines(logs *Vterm, prefix string) []string {
	// Prefix first: the screen is laid out at the width the prefix leaves.
	logs.SetPrefix(prefix)
	if logs.UsedHeight() == 0 {
		return nil
	}
	logs.SetHeight(fe.window.Height / 3)
	view := logs.View()
	if view == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(view, "\n"), "\n")
}

// errorLabelHeight returns the line count of the error label for chrome-height budgeting.
func (fe *frontendPretty) errorLabelHeight() int {
	if fe.promptErrLabel == nil || fe.promptErr == nil {
		return 0
	}
	return 1
}

// flowingMode reports whether the frontend should let completed history flow
// into the terminal's native scrollback instead of clamping/cropping it to the
// viewport. This is the shell/prompt REPL behaviour: old output scrolls off the
// top like a normal terminal, while the pinned live region (spinners, status
// line, editline/prompt, keymap) -- rendered as tuist siblings below this
// component -- stays at the bottom of the frame and so remains visible.
//
// tuist enables this naturally: with sync output it renders over-tall frames
// against the terminal's scrollback (see TUI.doRender/applyFrame), showing the
// bottom `height` lines and pushing the top into scrollback -- provided nothing
// mounts a mouse handler (which forces the alt-screen/viewport-clipped model).
// No mouse-handling component is mounted in plain shell mode (the only one,
// testSidebarView, belongs to the tests view).
//
// It is scoped to live, un-zoomed shell rendering: the final report, the log
// pager, the tests view, and an explicitly zoomed span all keep the
// viewport-clipped behaviour, which is correct for those focused views.
func (fe *frontendPretty) flowingMode() bool {
	if fe.shell == nil || fe.finalRender {
		return false
	}
	// A zoomed span (user pressed enter to inspect one row) keeps the
	// viewport-clipped, top-anchored behaviour so its header stays pinned.
	if fe.rowsView != nil && fe.rowsView.Zoomed != nil &&
		fe.rowsView.Zoomed.ID != fe.db.PrimarySpan {
		return false
	}
	return true
}

// queuedMessageHeight returns the line count of the queued message label. The
// label always renders as a single line (see QueuedMessageLabel.Render).
func (fe *frontendPretty) queuedMessageHeight() int {
	if fe.queuedMsgLabel == nil || fe.queuedMsgLabel.Hidden() {
		return 0
	}
	return 1
}

// statusLineHeight returns the line count of the status line. It renders a
// single line while a model or agent roster is present, and nothing otherwise.
func (fe *frontendPretty) statusLineHeight() int {
	if fe.statusLine == nil {
		return 0
	}
	if fe.statusLine.data.Model == "" &&
		(fe.statusLine.roster == nil || !fe.statusLine.roster.Visible()) {
		return 0
	}
	return 1
}

// editlineHeight returns the estimated line count of the text input
// for chrome-height budgeting. The actual rendering is handled by tuist's
// container (textInput is a sibling, not rendered here).
func (fe *frontendPretty) editlineHeight() int {
	if fe.textInput == nil || fe.promptFrame != nil && fe.promptFrame.Hidden() {
		return 0
	}
	// Count newlines in current value + 1 for the input line itself
	val := fe.textInput.Value()
	height := strings.Count(val, "\n") + 1
	// PromptFrame owns the separator and the shaded prompt's two padding rows.
	if fe.promptFrame != nil {
		height += fe.promptFrame.ChromeHeight()
	}
	return height
}

// formHeight returns the estimated line count of the active form wrapper for
// chrome-height budgeting. The actual rendering is handled by Tuist.
func (fe *frontendPretty) formHeight() int {
	if fe.activeForm == nil {
		return 0
	}
	view := fe.activeForm.model.View()
	if view == "" {
		return 0
	}
	height := strings.Count(view, "\n") + 2 // +1 for the view line, +1 for the spacer
	if fe.formNeedsTrailingSpace() {
		height++
	}
	return height
}

//nolint:gocyclo // sequential view-rebuild steps; splitting obscures the order dependencies
func (fe *frontendPretty) recalculateViewLocked() {
	fe.viewDirty = false // clear in case called directly from event handlers
	// The rows (and their trees) decide where each pending approval renders.
	defer fe.resolveApprovals()
	if !fe.reportScopedSubtree && fe.RootFilter == nil {
		// Promotion reshapes the trace around what the whole run was about: it
		// hangs the surfaced checks/conversation/generators off the zoomed span
		// as revealed spans and marks it passthrough, so RowsView iterates
		// those instead of its real children. A subtree-scoped report wants
		// exactly the opposite -- the subtree it was scoped to -- and, since
		// promotion mutates the (cached, reused) DB's spans, it would also
		// leave that reshaping behind for every later render.
		fe.promoteChecksLocked()
		fe.promoteConversationLocked()
		fe.promoteGeneratorsLocked()
	}
	fe.syncRewindsLocked()
	fe.rowsView = fe.db.RowsView(fe.liveTreeOpts())
	fe.rows = fe.rowsView.Rows(fe.FrontendOpts)

	// Interactive zoom: force-fetch the zoomed span's subtree so navigating
	// straight to a failure shows its detail. ChildCount is unreliable for
	// externally-loaded spans, so the ChildCount-dependent requestSpans (via
	// setExpanded) silently no-ops on them, leaving the zoomed view empty.
	// Report mode already fetches the pinned subtree up front (trace.go --span),
	// so this is interactive-only; requestSubtree dedups against that.
	if !fe.reportOnly && fe.ZoomedSpan.IsValid() && fe.ZoomedSpan != fe.primarySpan() {
		fe.requestSubtree(fe.ZoomedSpan)
	}
	// A DB that folds holds no folded span for a row to show: read back
	// those beneath what's shown expanded.
	fe.readFoldedRowsLocked()

	// The rows' time breakdowns may draw on spans a trace loaded in parts
	// left out, such as what a row waited on: fetch them, so the row's time
	// reads as the waiting it was.
	fe.requestBreakdownSpansLocked()

	if fe.hasLogProvider() {
		// The primary output is written at end of run from OUTSIDE the render
		// tree (renderPrimaryOutput reads db.PrimaryLogs), so no view fetches it
		// on render -- request it eagerly in both modes. It's a single span
		// (descendants=false), not the rolled-up build log, so it isn't the
		// over-fetch interactive cares about.
		if fe.zoomKind() == zoomRoot && len(fe.reportChecks()) == 0 {
			if tv := fe.reportTestView(); tv == nil || !tv.HasTests() {
				// A live session reading on demand fetches the primary
				// output once, at exit (SetPrimaryOutput).
				if prim := fe.primarySpan(); prim.IsValid() && !fe.primaryOutputOnDemand() {
					fe.requestLogsWith(prim, false)
				}
			}
		}

		// Surfaced LLM conversation: NOT report-only, unlike the failure fetches
		// below. The final report's conversation section (renderMessageNode)
		// renders in interactive mode too -- on exit, in a single pass with no
		// lazy re-render to fill it -- so both the interactive Pretty TUI and the
		// report frontend need these logs pre-fetched, or the transcript degrades
		// to a bare list of tool-call names. 'dagger trace' drains this fetch
		// (RequestSurfacedLogs then logFg.Wait, both modes) before the final
		// render. Each message's content -- a prompt/thinking/response's text, a
		// tool call's arguments and its execution output -- lives in span logs,
		// not an attribute. (A live shell has no provider but streams its logs in,
		// so they're already present.)
		//
		// This runs BEFORE the failure fetch: a failed tool-call display span is
		// also a failed row, and the failure fetch would requestLogs it with the
		// roll-up its RollUpLogs implies (descendants=true) -- which Cloud returns
		// empty for (see below) -- latching the requestLogs dedup and losing the
		// arguments. Fetching descendants=false here first wins that dedup.
		var reqConversationLogs func(nodes []*dagui.MessageNode)
		reqConversationLogs = func(nodes []*dagui.MessageNode) {
			for _, n := range nodes {
				if n.Span != nil {
					// Fetch each message span's OWN logs (descendants=false), not its
					// roll-up. A prompt/thinking/response's text and a tool call's
					// arguments stream into the span itself; a tool call's execution
					// output lives in a nested exec span whose logs Cloud's descendant
					// roll-up won't return here (they cross a RollUpLogs boundary), so
					// a descendants=true fetch comes back empty and the call renders
					// bare. So fetch the exec span's own logs directly too -- that's
					// the result (or error) the LLM saw (see renderMessageLogs).
					fe.requestLogsWith(n.Span.ID, false)
					fe.logInView(n.Span.ID)
					if exec := toolCallExecSpan(n.Span); exec != nil {
						fe.requestLogsWith(exec.ID, false)
						fe.logInView(exec.ID)
					}
				}
				reqConversationLogs(n.Children)
			}
		}
		fe.markLogsInView()
		if !fe.reportHideConversation {
			reqConversationLogs(fe.reportConversation())
		}

		// Eager failure-detail fetch is REPORT-ONLY. The non-interactive report
		// renders once and can't wait for a fetch dispatched mid-render, so it
		// pre-fetches every surfaced failure's logs here -- failed rows, failed
		// test cases, root-cause origins, surfaced checks' causes -- and the
		// logs of message rows, which are the message itself. Interactive
		// must NOT do this: it re-renders on arrival, so it fetches lazily from
		// each view as it actually renders (LogsView.OnMount for inline logs,
		// TestView.RequestLogs for test cases, renderErrorCause / renderCauseDetail
		// for root causes). Fetching here would pull logs for collapsed/off-screen
		// failures the user never opened -- the over-fetch we're eliminating.
		// A live session reading on demand runs it for the interactive final
		// render too, at exit (RequestFinalLogs), which has no later pass.
		if fe.reportOnly || fe.finalLogs {
			for _, row := range fe.rows.Order {
				if row.Span != nil && (row.Span.IsFailed() || row.Span.Message != "") {
					fe.requestLogs(row.Span.ID)
				}
			}
			if tv := fe.db.TestView(); tv != nil {
				for _, node := range tv.BySpan {
					if node != nil && node.Kind == dagui.TestNodeCase &&
						node.SelfCategory == dagui.TestCategoryFailing && node.Span != nil {
						// requestLogs rolls up a failed leaf test's descendants (its real
						// output lives in a sub-operation it ran, not the test span itself).
						fe.requestLogs(node.Span.ID)
					}
				}
			}
			if pol := fe.renderPolicy(); pol.showRootCause || pol.showRootCauseLast {
				if zoomSpan := fe.db.Spans.Map[fe.ZoomedSpan]; zoomSpan != nil {
					for _, origin := range fe.checkRootCauses(zoomSpan) {
						fe.requestLogs(origin.ID)
					}
				}
			}
			eachFailedLeafCheck(fe.reportChecks(), func(n *dagui.CheckNode) {
				for _, origin := range fe.checkRootCauses(n.Span) {
					fe.requestLogs(origin.ID)
				}
			})
			eachFailedLeafGenerator(fe.reportGenerators(), func(n *dagui.GeneratorNode) {
				// The generator span's own rolled-up logs carry the exec failure
				// (renderSpanFailureDetail); explicit origins render like a
				// check's causes.
				fe.requestLogs(n.Span.ID)
				for _, origin := range n.Span.ErrorOrigins.Spans() {
					fe.requestLogs(origin.ID)
				}
			})
		}
	}

	if len(fe.rows.Order) == 0 {
		fe.focus(nil)
		fe.topTrees = nil
		return
	}

	if fe.focusedIndex() < 0 {
		// durability: focused span disappeared from view
		fe.autoFocus = true
	}
	// The re-render moves the cursor, not the user: a floating approval the
	// user jumped to keeps focus (see moveFocus).
	if fe.autoFocus {
		fe.moveFocus(fe.rows.Order[len(fe.rows.Order)-1], false)
	} else if row := fe.rows.BySpan[fe.FocusedSpan]; row != nil {
		fe.moveFocus(row, false)
	} else {
		// lost focus somehow
		fe.autoFocus = true
		fe.recalculateViewLocked()
		return
	}

	// Sync the SpanTreeView component tree with the current rowsView.
	// This is where ALL component state mutations happen — prefix,
	// children, focus, spinners. Render() is then a pure read.
	fe.syncSpanTreeState()

	// If navigation was waiting on the stable frontend fallback while the
	// selected SpanTreeView was created, transfer focus to that view now. Never
	// steal focus from an input, form, pager, or tests view.
	if fe.tui.IsFocused(fe) {
		if target := fe.navigationTarget(); target != fe {
			fe.tui.SetFocus(target)
		}
	}
}

// surfaceRoot returns the span the reveal-independent surfacing (checks,
// conversation, services, generators) should roll up beneath for this render:
// the currently ZOOMED span, or nil -- meaning the whole trace -- when the
// zoom IS the DB root or isn't loaded.
//
// Surfacing is zoom-relative (see DB.surfaceRoot): "what ran beneath what I'm
// looking at". The unzoomed interactive case resolves to nil and is therefore
// byte-for-byte what it always was, while a subtree-scoped report -- an LLM
// tool result, whose primary/zoom is the tool-call display span -- gets the
// checks that tool ran, even though the display span is itself a Boundary.
//
// The two families read nil slightly differently, deliberately: checks,
// services and generators resolve it to db.RootSpan, while the conversation
// reads it as every message span in the DB, so an imported trace's transcript
// surfaces alongside the live one (DB.SurfacedConversation).
func (fe *frontendPretty) surfaceRoot() *dagui.Span {
	if fe.db == nil {
		return nil
	}
	if !fe.ZoomedSpan.IsValid() {
		return nil
	}
	span := fe.db.Spans.Map[fe.ZoomedSpan]
	if span == nil || span == fe.db.RootSpan {
		return nil
	}
	return span
}

// reportChecks returns the surfaced checks this render is *about*: the checks
// that ran beneath the zoomed span (the whole trace when unzoomed). See
// frontendPretty.surfaceRoot.
func (fe *frontendPretty) reportChecks() []*dagui.CheckNode {
	if fe.db == nil {
		return nil
	}
	return fe.db.SurfacedChecksForSpan(fe.surfaceRoot())
}

// reportGenerators is reportChecks for `dagger generate` generator runs.
func (fe *frontendPretty) reportGenerators() []*dagui.GeneratorNode {
	if fe.db == nil {
		return nil
	}
	return fe.db.SurfacedGeneratorsForSpan(fe.surfaceRoot())
}

// reportConversation is reportChecks for the LLM transcript.
func (fe *frontendPretty) reportConversation() []*dagui.MessageNode {
	if fe.db == nil {
		return nil
	}
	return fe.db.SurfacedConversationForSpan(fe.surfaceRoot())
}

// reportServices is reportChecks for surfaced service instances.
func (fe *frontendPretty) reportServices() []*dagui.ServiceNode {
	if fe.db == nil {
		return nil
	}
	return fe.db.SurfacedServicesForSpan(fe.surfaceRoot())
}

// agentRosterEntries is the roster strip's tabs: the agents it shows, in the
// order jump numbers address them. See buildAgentRosterModel for which those
// are.
func (fe *frontendPretty) agentRosterEntries() []AgentRosterEntry {
	return fe.agentRosterView().Tabs
}

// agentRosterView is what the roster strip shows.
func (fe *frontendPretty) agentRosterView() AgentRosterView {
	return fe.rosterModel().view
}

// agentRosterOrder is every agent on the roster, tabs or not, in tree order:
// what [/] walks, and where an agent named by ID is looked up.
func (fe *frontendPretty) agentRosterOrder() []AgentRosterEntry {
	return fe.rosterModel().order
}

// rosterModel sources the roster from the session's published agents. Unlike
// the surfaced views above it is NOT relative to the zoom root: the roster
// answers "who is in this session", a question the current zoom has no
// bearing on — and an agent spawned deep inside a module call is exactly the
// one worth surfacing. It is relative to FOCUS instead (see
// buildAgentRosterModel).
//
// The strip reads it several times per render, so it is memoized on
// everything it is built from.
func (fe *frontendPretty) rosterModel() *agentRosterModel {
	inputs := fe.currentAgentRosterInputs()
	if fe.agentRosterMemo != nil && inputs.same(fe.agentRosterMemoInputs) {
		return fe.agentRosterMemo
	}
	// Tabs stay put while focus does: whatever had one under this focus
	// keeps it if it stops, and folds when focus next moves.
	var keep map[string]bool
	if prev := fe.agentRosterMemo; prev != nil && fe.agentRosterMemoInputs.focused == inputs.focused {
		keep = make(map[string]bool, len(prev.view.Tabs))
		for _, tab := range prev.view.Tabs {
			keep[tab.ID] = true
		}
	}
	awaiting := fe.approvalAgents()
	model := buildAgentRosterModel(inputs.agents, inputs.focused, keep, func(agent *dagui.AgentNode) AgentRosterEntry {
		name := agent.Name
		if name == "" {
			name = "agent"
		}
		return AgentRosterEntry{
			ID:    agent.ID,
			Name:  name,
			State: agent.State,
			// An agent whose loop span carries no call digest was never
			// addressable, and one whose handle failed to rebuild has been
			// proven not to be. Either way the entry is watch-only, and says
			// so rather than pretending it can be spoken to.
			ReadOnly:         agent.CallDigest == "" || fe.unaddressableAgents[agent.ID],
			AwaitingApproval: agent.ID != "" && awaiting[agent.ID],
		}
	})
	fe.agentRosterMemo, fe.agentRosterMemoInputs = &model, inputs
	return fe.agentRosterMemo
}

// currentAgentRosterInputs is what the roster would be built from now.
func (fe *frontendPretty) currentAgentRosterInputs() agentRosterInputs {
	inputs := agentRosterInputs{
		init:          true,
		focused:       fe.focusedAgentID(),
		unaddressable: fe.unaddressableGen,
		approvals:     fe.approvalsGen,
	}
	if fe.db != nil {
		inputs.agents = fe.db.Agents()
	}
	return inputs
}

// targetAgentID is the runtime handle of the agent the prompt addresses, as
// reported by the handler -- the single source of truth for focus, so the
// strip and the routing can never disagree.
func (fe *frontendPretty) targetAgentID() string {
	if fe.shell == nil {
		return ""
	}
	if t, ok := fe.shell.(interface{ TargetAgentID() string }); ok {
		return t.TargetAgentID()
	}
	return ""
}

// focusedAgentID is the agent the CLIENT believes the prompt addresses: the
// destination of a focus request still in flight, or the handler's settled
// target when there is none.
//
// The handler remains the single source of truth; this is the client's belief
// about where that truth is heading, and it exists because focus is retargeted
// asynchronously. Everything a keypress computes from "where focus is" reads
// this instead of targetAgentID: the roster's own * marker (so the strip moves
// on the press rather than a round-trip later -- the only feedback [/] has,
// now that it stays in nav mode), which agent a draft is parked against, and
// where the next cycle step counts from.
func (fe *frontendPretty) focusedAgentID() string {
	if fe.pendingFocusAgent != "" {
		return fe.pendingFocusAgent
	}
	return fe.targetAgentID()
}

// focusAgentIndex moves focus to the nth roster entry (0-based), the
// tmux-style numbered jump behind prompt mode's ctrl+<digit>. Reports whether
// the key was handled.
func (fe *frontendPretty) focusAgentIndex(n int) bool {
	entries := fe.agentRosterEntries()
	if n < 0 || n >= len(entries) {
		return false
	}
	claimed, _ := fe.focusAgent(entries[n])
	return claimed
}

// focusLastAgent toggles back to the previously focused agent -- tmux's
// last-window, because the two-agent ping-pong is the common case and a
// next/prev cycle is the wrong verb for it. (Nav mode does bind a cycle as
// well; see cycleAgent for why that does not make this key redundant.)
// The previous agent need not have a tab: focusing it gives it one.
// Returns focusAgent's (claimed, moved) pair.
func (fe *frontendPretty) focusLastAgent() (claimed, moved bool) {
	return fe.focusLastAgentThen(nil)
}

// focusLastAgentThen is focusLastAgent with focusAgentThen's onMoved.
func (fe *frontendPretty) focusLastAgentThen(onMoved func()) (claimed, moved bool) {
	if fe.lastFocusedAgent == "" {
		return false, false
	}
	for _, entry := range fe.agentRosterOrder() {
		if entry.ID == fe.lastFocusedAgent {
			return fe.focusAgentThen(entry, onMoved)
		}
	}
	return false, false
}

// navRosterEntries returns the strip's tabs only when the roster can switch
// focus. The single-agent roster stays visible as state but must not claim
// nav keys.
func (fe *frontendPretty) navRosterEntries() []AgentRosterEntry {
	if fe.agentRoster == nil || !fe.agentRoster.Switchable() {
		return nil
	}
	return fe.agentRoster.Entries()
}

// navRosterOrder is navRosterEntries for the cycle: every agent, tabs or
// not, in tree order.
func (fe *frontendPretty) navRosterOrder() []AgentRosterEntry {
	if fe.agentRoster == nil || !fe.agentRoster.Switchable() {
		return nil
	}
	return fe.agentRosterOrder()
}

// addressableAgentCount is how many agents focus can actually move between.
// An entry the client holds no handle for can be watched but not spoken to,
// so it is not a cycle target; the count is what tells the help line whether
// [/] has anywhere to go.
func (fe *frontendPretty) addressableAgentCount() int {
	var n int
	for _, entry := range fe.navRosterOrder() {
		if entry.ID != "" && !entry.ReadOnly {
			n++
		}
	}
	return n
}

// navFocusAgent is nav mode's numbered jump: prompt mode's ctrl+<digit> on the
// bare digit (0-based here). Reports whether the digit named a roster entry
// at all -- a digit past the end of the strip names nothing, and nav mode
// leaves it unclaimed rather than swallowing it.
//
// The key is claimed even when focus does not move (the named agent was
// already focused, or is read-only and says so): the user pointed at an entry
// that is right there on the strip, so "take me to that agent's prompt" is
// answered either way. The prompt is only handed back when focus actually
// MOVED, though: a failed focus leaves the user in nav mode, where their
// fingers are -- flipping to insert on the error path would type every
// subsequent nav key into the draft.
func (fe *frontendPretty) navFocusAgent(n int) bool {
	entries := fe.navRosterEntries()
	if n < 0 || n >= len(entries) {
		return false
	}
	claimed, moved := fe.focusAgentThen(entries[n], fe.returnToPromptAfterFocus)
	if moved {
		fe.returnToPromptAfterFocus()
	}
	return claimed
}

// cycleAgent moves focus one step along the roster -- delta +1 for the
// next entry, -1 for the previous -- wrapping around at the ends. Reports
// whether there was anywhere to go, so a session with nobody else to talk to
// leaves the key unclaimed instead of miming a switch that never happened.
//
// cycleAgent preserves the current input mode: [/] stays in navigation,
// while alt+[/] stays in insert mode. Repeated presses can walk the roster
// without either switching modes or typing brackets into the draft.
//
// §5.1 argues a next/prev cycle is the wrong verb for the two-agent
// ping-pong, and it still is: the last-focused toggle answers that, and nav
// mode binds it too. The cycle earns its place for the other case -- a roster
// long enough that finding an agent's number is itself the work -- where
// stepping along the strip beats counting it.
//
// Read-only entries are stepped OVER, never onto. focusAgent answers "focus
// THIS one" for an unaddressable entry with a prompt error, which is the
// honest reply when the user named it by number; a cycle names nobody in
// particular, so stopping there would answer "next agent" with an error about
// an agent the user never asked for -- once per press, all the way along. An
// entry is only PROVEN unaddressable by a rebuild that failed, so the cycle
// can still walk onto one the first time and report it; from then on the
// strip has it marked and the cycle passes it by -- until the payloads it
// was missing arrive and its handle rebuilds, when the cycle takes it again.
// That matters for a STOPPED agent the strip has folded: with no tab there is
// no number to retry it by, so the cycle is the way back to it.
func (fe *frontendPretty) cycleAgent(delta int) bool {
	// The whole roster in tree order, not just the strip's tabs: the strip
	// shows only the neighborhood of focus, and the cycle is how the rest is
	// reached -- landing on an agent focuses it, which gives it a tab.
	entries := fe.navRosterOrder()
	n := len(entries)
	if n == 0 {
		return false
	}
	start := -1
	for i, entry := range entries {
		if entry.Focused {
			start = i
			break
		}
	}
	if start < 0 {
		// Nothing focused yet: start just off the near end, so ] lands on
		// the first entry and [ on the last.
		if delta > 0 {
			start = -1
		} else {
			start = 0
		}
	}
	for i := 1; i <= n; i++ {
		entry := entries[((start+i*delta)%n+n)%n]
		if entry.Focused || entry.ID == "" || (entry.ReadOnly && !fe.agentRebuilds(entry.ID)) {
			continue
		}
		// Nothing left for focusAgent to refuse but a handler that cannot
		// retarget at all, and then there is no cycle to run.
		claimed, _ := fe.focusAgent(entry)
		return claimed
	}
	// One agent, or every other entry watch-only: the roster key is a no-op
	// and must not pretend otherwise by consuming the press.
	return false
}

// navFocusLastAgent is nav mode's last-focused toggle -- prompt mode's alt+l,
// which §5.1 calls the right verb for the two-agent ping-pong that is the
// common case. Nav mode would be strictly weaker without it.
//
// Like the digits, and unlike the cycle, this names a destination rather than
// surveying, so it hands the prompt back -- but only when focus actually
// moved (see navFocusAgent).
func (fe *frontendPretty) navFocusLastAgent() bool {
	if len(fe.navRosterEntries()) == 0 {
		return false
	}
	claimed, moved := fe.focusLastAgentThen(fe.returnToPromptAfterFocus)
	if !claimed {
		return false
	}
	if moved {
		fe.returnToPromptAfterFocus()
	}
	return true
}

// returnToPromptAfterFocus hands the prompt back after a roster key NAMED an
// agent from nav mode -- a digit or the last-focused toggle, never the cycle
// (see cycleAgent).
//
// Naming an agent is a prelude to typing at it -- that is the entire point of
// the per-agent draft, saved on blur and restored on focus (§5.1), which only
// pays off if the next keystroke is the message. Staying in nav mode would
// cost an `i` every single time and buy nothing: the tree nav mode browses is
// the whole trace, and focus does not change it. doBranch ends the same way,
// for the same reason.
func (fe *frontendPretty) returnToPromptAfterFocus() {
	fe.enterInsertMode()
}

// focusAgent points the prompt at one roster entry: the draft in the input is
// saved against the agent being left and the new agent's draft restored, the
// client's own belief about focus moves at once, and then the handler is asked
// to make it true -- attaching to the agent through a handle rebuilt from the
// trace when the session is not already driving it.
//
// Returns (claimed, moved): claimed when the keypress was answered at all --
// including by an error naming the entry -- and moved only when the client's
// belief actually switched to the entry. Callers that hand the prompt back
// after a focus must key on moved, not claimed: flipping to insert on an
// error path types the user's next nav keys into the draft.
//
// Focus moves only by a keypress -- never by an event -- so this is only ever
// called from a key handler, or from settleFocus finishing what one started.
func (fe *frontendPretty) focusAgent(entry AgentRosterEntry) (claimed, moved bool) {
	return fe.focusAgentThen(entry, nil)
}

// focusAgentThen is focusAgent for a key that does more once focus moves
// (returnToPromptAfterFocus): when the move waits for call history to be
// fetched, onMoved runs once it happens, as the caller would have run it on a
// move reported at once.
func (fe *frontendPretty) focusAgentThen(entry AgentRosterEntry, onMoved func()) (claimed, moved bool) {
	if entry.ID == "" || entry.Focused {
		return false, false
	}
	if _, ok := fe.shell.(interface {
		FocusAgent(ctx context.Context, agentID, name, encodedID string) error
	}); !ok {
		return false, false
	}
	if entry.ReadOnly && fe.agentCallDigest(entry.ID) == "" {
		// Nothing to rebuild from: the trace never advertised the call that
		// produced this agent. An entry that is read-only merely because an
		// EARLIER rebuild failed falls through instead: payloads keep
		// arriving as the trace streams, so naming the entry by key is an
		// explicit retry, and a success below clears the mark.
		fe.setPromptError(fmt.Errorf("agent %q cannot be addressed from this trace", entry.Name))
		return true, false
	}

	// The handle is rebuilt from the trace the client already ingests: the
	// loop span advertises the digest of the call that produced the agent
	// value, and that call's payload is on a span like any other (§9).
	encodedID, err := encodedIDForCallDigest(fe.db, fe.agentCallDigest(entry.ID))
	if err != nil {
		// A partly loaded trace may lack the agent's recipe: fetch it, then
		// try again, unless focus has moved on meanwhile.
		from := fe.focusedAgentID()
		if fe.requestCalls([]string{fe.agentCallDigest(entry.ID)}, nil, func(err error) {
			if err != nil {
				fe.markAgentUnaddressable(entry.ID)
				fe.setPromptError(callHistoryError(fmt.Sprintf("agent %q cannot be addressed", entry.Name), err))
				return
			}
			if fe.focusedAgentID() != from {
				return
			}
			// The requested agent may be outside the visible tabs.
			for _, retry := range fe.agentRosterOrder() {
				if retry.ID == entry.ID {
					if _, moved := fe.focusAgentThen(retry, onMoved); moved && onMoved != nil {
						onMoved()
					}
					fe.updateAgentRoster()
					return
				}
			}
		}) {
			return true, false
		}
		// A frame whose span never reached this client cannot be rebuilt; the
		// entry is read-only from here on, and says so.
		fe.markAgentUnaddressable(entry.ID)
		fe.setPromptError(fmt.Errorf("agent %q cannot be addressed: %w", entry.Name, err))
		return true, false
	}
	// The rebuild closed, so any earlier verdict is stale: the payloads it
	// was missing have arrived since. Clear the mark, and any error still
	// naming the failure -- a successful focus must not leave a red line
	// about it on screen.
	fe.clearAgentUnaddressable(entry.ID)
	fe.clearPromptError()

	fe.saveAgentDraft()
	// An interject hint describes a message sent to the agent being LEFT;
	// carrying it across the switch would pin another agent's queue above
	// this one's prompt.
	fe.clearInterjectHint()
	previous := fe.focusedAgentID()
	// Believe the switch now and ask the handler to make it true after: the
	// request is answered on the shell goroutine, so anything that read the
	// settled target in the meantime would see a focus that has not moved
	// yet. See focusedAgentID.
	fe.pendingFocusAgent = entry.ID
	// Until the new agent's changes arrive, the ones on screen are stale.
	fe.sectionAwaitAgent = entry.ID
	fe.restoreAgentDraft(entry.ID)
	fe.updateAgentRoster()

	if fe.focusInFlight {
		// A request is already out. This press rides along on the belief
		// above, and settleFocus sends the catch-up request when that one
		// lands; firing a second now would race the first at the handler.
		return true, true
	}
	fe.sendFocusRequest(entry, encodedID, previous)
	return true, true
}

// sendFocusRequest asks the handler to retarget at one entry. The client's
// belief and the drafts have already been moved by the keypress, so this is
// only the part that has to reach the handler: the completion either confirms
// the belief or rolls it back.
func (fe *frontendPretty) sendFocusRequest(entry AgentRosterEntry, encodedID, previous string) {
	targeter, ok := fe.shell.(interface {
		FocusAgent(ctx context.Context, agentID, name, encodedID string) error
	})
	if !ok {
		return
	}
	fe.focusInFlight = true
	fe.runShellAsync(func() {
		err := targeter.FocusAgent(fe.shellCtx, entry.ID, entry.Name, encodedID)
		fe.dispatch(func() {
			if err != nil {
				if fe.pendingFocusAgent == entry.ID {
					// Focus did not move, so neither may the draft: put the
					// line the user was typing back where they were typing
					// it. Only when nothing was pressed since -- otherwise
					// the drafts already belong to wherever the keys walked.
					fe.saveDraftFor(entry.ID)
					fe.restoreAgentDraft(previous)
				}
				fe.markAgentUnaddressable(entry.ID)
				fe.setPromptError(fmt.Errorf("focus %q: %w", entry.Name, err))
			} else {
				fe.lastFocusedAgent = previous
			}
			fe.settleFocus(entry.ID)
			fe.updateAgentRoster()
			fe.Update()
		})
	})
}

// settleFocus runs when a focus request finishes. It releases the in-flight
// slot and, when the roster keys walked on while that request was out, sends
// one more request for wherever they ended up.
//
// Coalescing rather than queueing every press is deliberate: a burst of [ ]
// taps is a survey, and the agents passed over are precisely the ones the
// user decided NOT to talk to -- attaching to each in turn would be work done
// on their behalf that they never asked for. It costs one extra round-trip
// per burst instead of one per tap.
func (fe *frontendPretty) settleFocus(requested string) {
	fe.focusInFlight = false
	if fe.pendingFocusAgent == "" || fe.pendingFocusAgent == requested {
		// Nothing pressed since this request went out: the handler has
		// caught up with the client's belief, or -- on failure -- the belief
		// has been rolled back to where the handler still is.
		fe.pendingFocusAgent = ""
		return
	}
	for _, entry := range fe.agentRosterOrder() {
		if entry.ID != fe.pendingFocusAgent {
			continue
		}
		encodedID, err := encodedIDForCallDigest(fe.db, fe.agentCallDigest(entry.ID))
		if err != nil {
			// It rebuilt when the key was pressed; if it no longer does,
			// the belief has to come back to where the handler actually is.
			fe.markAgentUnaddressable(entry.ID)
			fe.setPromptError(fmt.Errorf("agent %q cannot be addressed: %w", entry.Name, err))
			fe.pendingFocusAgent = ""
			fe.restoreAgentDraft(fe.targetAgentID())
			return
		}
		fe.sendFocusRequest(entry, encodedID, requested)
		return
	}
	// The agent left the roster while the request was out.
	fe.pendingFocusAgent = ""
}

// agentRebuilds reports whether an agent marked unaddressable by a failed
// rebuild would rebuild now: its handle's payloads may have arrived since.
// An agent with no call digest never does.
func (fe *frontendPretty) agentRebuilds(agentID string) bool {
	if !fe.unaddressableAgents[agentID] {
		return false
	}
	digest := fe.agentCallDigest(agentID)
	if digest == "" {
		return false
	}
	_, err := encodedIDForCallDigest(fe.db, digest)
	return err == nil
}

// agentCallDigest is the digest the engine advertised for an agent's value.
func (fe *frontendPretty) agentCallDigest(agentID string) string {
	if fe.db == nil {
		return ""
	}
	for _, agent := range fe.db.Agents() {
		if agent.ID == agentID {
			return agent.CallDigest
		}
	}
	return ""
}

func (fe *frontendPretty) markAgentUnaddressable(agentID string) {
	if fe.unaddressableAgents == nil {
		fe.unaddressableAgents = map[string]bool{}
	}
	if !fe.unaddressableAgents[agentID] {
		fe.unaddressableAgents[agentID] = true
		fe.unaddressableGen++
	}
}

func (fe *frontendPretty) clearAgentUnaddressable(agentID string) {
	if fe.unaddressableAgents[agentID] {
		delete(fe.unaddressableAgents, agentID)
		fe.unaddressableGen++
	}
}

// saveAgentDraft parks the half-typed line against the agent it was being
// typed at, so a switch mid-sentence does not eat the sentence. It is the
// agent the client BELIEVES it is on: with a focus request still in flight
// the handler's target still names the agent already left, and saving there
// would overwrite that agent's real draft with the one being carried away
// from it.
func (fe *frontendPretty) saveAgentDraft() {
	fe.saveDraftFor(fe.focusedAgentID())
}

// saveDraftFor parks the input's current line against a specific agent.
func (fe *frontendPretty) saveDraftFor(agentID string) {
	if fe.textInput == nil || agentID == "" {
		return
	}
	if fe.agentDrafts == nil {
		fe.agentDrafts = map[string]PromptInput{}
	}
	draft := PromptInput{Text: fe.textInput.Value(), Images: fe.promptImages}
	if fe.historyIndex >= 0 && len(fe.historyImages) > 0 && len(fe.promptImages) == 0 {
		// History browsing temporarily hides attachments; park the original
		// draft unless images have been attached to the displayed history entry.
		draft = PromptInput{Text: fe.historySaved, Images: fe.historyImages}
	}
	fe.agentDrafts[agentID] = draft.Clone()
}

// restoreAgentDraft puts the newly focused agent's parked line back in the
// input.
func (fe *frontendPretty) restoreAgentDraft(agentID string) {
	if fe.textInput == nil {
		return
	}
	fe.cancelImagePaste()
	fe.historyIndex = -1
	fe.historySaved = ""
	fe.historyImages = nil
	// Transfer ownership out of the parked draft so removing or submitting an
	// image does not leave another copy retained until the next focus change.
	draft := fe.agentDrafts[agentID]
	delete(fe.agentDrafts, agentID)
	fe.textInput.SetValue(draft.Text)
	fe.promptImages = draft.Images
	fe.syncPrompt()
}

// setPromptError surfaces an error above the prompt, the same place a failed
// turn reports.
func (fe *frontendPretty) setPromptError(err error) {
	fe.promptErr = err
	if fe.promptErrLabel != nil {
		fe.promptErrLabel.SetError(err)
	}
}

// clearPromptError removes the error line above the prompt. Called when the
// action the error described has since succeeded (a focus that rebuilt, a
// submitted prompt): a stale red line outlives its moment otherwise, since
// nothing else repaints it away until the next submit.
func (fe *frontendPretty) clearPromptError() {
	fe.promptErr = nil
	if fe.promptErrLabel != nil {
		fe.promptErrLabel.SetError(nil)
	}
}

// updateAgentRoster re-renders the status line when the published roster has
// changed. Components render only when marked dirty, and the roster's content
// comes from the trace rather than from a setter, so this is where the trace
// pushes it: on span batches (an agent appearing) and on log records (an
// agent's state changing), plus whenever focus moves.
func (fe *frontendPretty) updateAgentRoster() {
	if fe.agentRoster == nil {
		return
	}
	// The strip is no longer the only thing focus drives: the live tree is
	// promoted per focused agent (see promoteConversationLocked), so a focus
	// change has to invalidate the view too. Checked ahead of the roster
	// comparison below, and against focus alone: this is the one place every
	// focus path converges on -- focusAgent believing a switch, and the
	// handler's completion confirming or rolling it back -- while the roster
	// also covers state flags, which change often and do not move the
	// transcript.
	focused := fe.focusedAgentID()
	if focused != fe.lastRosterFocus {
		fe.lastRosterFocus = focused
		fe.viewDirty = true
		// Sections describing an agent (the Changes bubble, and the diff
		// viewer browsing it) must not show the previous agent's content
		// while the new one's loads; see sectionStale.
		for _, bubble := range fe.notifications {
			if bubble.section.Agent != "" {
				bubble.Update()
			}
		}
		if fe.diffViewer != nil {
			fe.diffViewer.Update()
		}
	}
	// This runs on every span and log batch, almost always with nothing new
	// for the strip: skip the rebuild unless something the roster model
	// reads has changed.
	inputs := fe.currentAgentRosterInputs()
	if inputs.same(fe.agentRosterInputs) {
		return
	}
	fe.agentRosterInputs = inputs
	view := fe.agentRosterView()
	if view.Done == fe.agentRosterState.Done &&
		view.Total == fe.agentRosterState.Total &&
		slices.Equal(view.Tabs, fe.agentRosterState.Tabs) {
		return
	}
	fe.agentRosterState = view
	if fe.statusLine != nil {
		fe.statusLine.Update()
	}
	if fe.promptFrame != nil {
		fe.promptFrame.Update() // its bottom edge opens over the focused tab
	}
}

// agentRosterInputs is everything the roster model reads: the published
// agents, the focused agent, and the read-only marks.
type agentRosterInputs struct {
	init bool
	// agents is compared by identity, not content: db.Agents() returns the
	// same slice until something it is built from changes, and never
	// mutates the nodes of a slice it has handed out.
	agents        []*dagui.AgentNode
	focused       string
	unaddressable uint64
	approvals     uint64
}

func (in agentRosterInputs) same(other agentRosterInputs) bool {
	return in.init == other.init &&
		sameAgentNodes(in.agents, other.agents) &&
		in.focused == other.focused &&
		in.unaddressable == other.unaddressable &&
		in.approvals == other.approvals
}

// sameAgentNodes reports whether two db.Agents() results are the same
// slice. Two empty rosters count as the same: there is nothing to render
// either way.
func sameAgentNodes(a, b []*dagui.AgentNode) bool {
	return len(a) == len(b) && (len(a) == 0 || &a[0] == &b[0])
}

// notifyAgentSteps detects step boundaries in the ingested trace -- an
// agent's conversation-snapshot digest changing, which the engine publishes
// on every commit -- and relays them to the shell handler, which refreshes
// the focused conversation's status line and changes preview from the new
// snapshot. This is what makes those surfaces track a working agent step by
// step rather than turn by turn.
//
// It also retires the interject hint when the focused agent commits: the
// mailbox drains at step boundaries, so the first commit after a mid-turn
// submit is the moment the message is on the record (and visible in the
// transcript), and the hint has served its purpose.
func (fe *frontendPretty) notifyAgentSteps() {
	if fe.db == nil {
		return
	}
	stepper, _ := fe.shell.(interface{ AgentStepped(instanceID string) })
	if fe.agentSnapshots == nil {
		fe.agentSnapshots = map[string]string{}
	}
	agents := fe.db.Agents()
	if fe.agentStepsSeen != nil && sameAgentNodes(agents, fe.agentStepsSeen) {
		// Every digest in this roster was recorded by the walk that saw it.
		return
	}
	fe.agentStepsSeen = agents
	fe.notifyAgentTurns(agents)
	for _, agent := range agents {
		if agent.ID == "" || agent.SnapshotDigest == "" {
			continue
		}
		if fe.agentSnapshots[agent.ID] == agent.SnapshotDigest {
			continue
		}
		fe.agentSnapshots[agent.ID] = agent.SnapshotDigest
		if agent.ID == fe.focusedAgentID() {
			fe.clearInterjectHint()
		}
		if stepper != nil {
			// Cheap by contract: the handler defers its engine round-trips
			// to a coalescing refresh goroutine, so telemetry ingestion --
			// this runs on the UI event loop -- is never blocked on the
			// engine.
			stepper.AgentStepped(agent.ID)
		}
	}
}

// setInterjectHint shows a mid-turn submit above the prompt: the message was
// handed to the engine (it is on the record, absorbed at the agent's next
// step boundary), so without a hint the submit would look like the input
// simply ate it. Unlike a queued serial-turn message it cannot be recalled
// for editing -- it has already been sent.
func (fe *frontendPretty) setInterjectHint(msg string) {
	if fe.queuedMsgLabel != nil {
		fe.queuedMsgLabel.SetSentMessage(msg)
	}
}

// clearInterjectHint retires the interject hint, if one is showing. Recallable
// queued messages (serial turns) are left alone: they clear through
// clearQueuedMessage, which also drains the handler's queue slot.
func (fe *frontendPretty) clearInterjectHint() {
	if fe.queuedMsgLabel != nil && fe.queuedMsgLabel.Sent() {
		fe.queuedMsgLabel.SetMessage("")
	}
}

// reportTestRoot is surfaceRoot for the TESTS section.
//
// The test index is trace-global, so asking it for "the tests" hands back
// every test span in the session -- which is how a report scoped to a tool
// call that ran no tests at all could still close with a TESTS section
// belonging to a DIFFERENT call minutes earlier. A scoped report asks about
// its own subtree instead; unscoped renders (the CLI's end-of-run report,
// the live TUI) keep the whole-trace view they always had.
func (fe *frontendPretty) reportTestRoot() *dagui.Span {
	if !fe.reportScopedSubtree {
		return nil
	}
	return fe.surfaceRoot()
}

// reportTestView is the test view this render is *about*: the whole trace,
// or -- for a scoped report -- only the tests beneath its root span.
func (fe *frontendPretty) reportTestView() *dagui.TestView {
	if fe.db == nil {
		return nil
	}
	if root := fe.reportTestRoot(); root != nil {
		return fe.db.TestViewForSpan(root)
	}
	return fe.db.TestView()
}

// promoteChecksLocked mirrors the web UI (cloud/components/trace.go): when a
// trace has checks, mark the root span passthrough so RowsView surfaces the
// revealed check spans -- all of them -- at the top level instead of the
// root's setup children (the session and per-module loads). Checks bubble up
// to the root via the reveal mechanism, so this reuses the existing tree/row
// rendering and navigation without constructing a synthetic tree. The
// passthrough branch in RowsView only fires when the root is the zoomed span,
// so default the zoom to the primary (root) span when nothing else has zoomed.
func (fe *frontendPretty) promoteChecksLocked() {
	if fe.db == nil || fe.db.RootSpan == nil || !fe.db.HasChecks() {
		return
	}
	if fe.db.RootSpan.CheckName != "" {
		// The root span is itself a check: there's no setup noise above it to
		// hide, and passing it through would reparent its children (the tests) to
		// the top level, breaking the inline tests-under-check view. Nothing to
		// promote.
		return
	}
	fe.db.RootSpan.Passthrough = true
	if !fe.ZoomedSpan.IsValid() {
		fe.ZoomedSpan = fe.db.PrimarySpan
	}
}

// promoteConversationLocked is the LLM-message analog of promoteChecksLocked:
// when a trace ran an LLM, surface the conversation at the top level instead of
// the root's setup children (session connect, workspace load). This is what
// replaces `dagger shell`'s old manual zoom -- and, now that LLM messages no
// longer set `reveal`, it also wires the surfaced transcript into the host's
// RevealedSpans (via DB.PromoteConversationTo) so the live tree has something to
// surface. That derives from the reveal-independent SurfacedConversation tree:
// top-level turns land under the host and a sub-agent's turns nest under the
// tool-call span that spawned them, exactly as reveal bubbling used to. Marking
// the host Passthrough then makes RowsView iterate those revealed spans.
func (fe *frontendPretty) promoteConversationLocked() {
	if fe.db == nil {
		return
	}
	// SetPrimary explicitly zooms interactive commands to the CLI root, while
	// RootSpan is merely the first parentless span received and may be a remote
	// query root. Promote the span RowsView is actually zoomed to, and ask the
	// surfacing question about that same span: relative to the trace root it
	// may be unanswerable when the primary is a sibling parentless span.
	host := fe.db.RootSpan
	if primary := fe.db.Spans.Map[fe.db.PrimarySpan]; primary != nil {
		host = primary
	}
	if host == nil || host.LLMRole != "" {
		// The host is itself a message: there is no setup noise above it to hide.
		return
	}
	// Gate on what would actually be promoted, not on the host's own subtree:
	// a restored session's transcript hangs off the IMPORTED root, so until
	// this session says something the host's subtree holds no message and the
	// restored scrollback would stay hidden behind the setup rows.
	scope, nodes := fe.conversationToPromote()
	if len(nodes) == 0 {
		return
	}
	// Withdraw the previous scope before wiring the new one: promotion only
	// adds, so a switch that skipped this would reveal both agents' transcripts
	// at once (see DB.DemoteConversationNodesFrom).
	if fe.promotedConversationHost != nil &&
		(fe.promotedConversationAgent != scope || fe.promotedConversationHost != host) {
		fe.db.DemoteConversationNodesFrom(fe.promotedConversationHost, fe.promotedConversation)
	} else if fe.promotedConversationHost != nil {
		// Same scope, but the tree may have changed shape: a message filed
		// at the top while the chain above it hadn't arrived (as a folding
		// DB's ancestors read back) nests beneath its message once it has.
		// Withdraw the placements the new tree no longer makes.
		withdrawStaleConversation(host, fe.promotedConversation, nodes)
	}
	fe.db.PromoteConversationNodesTo(host, nodes)
	fe.promotedConversationAgent = scope
	fe.promotedConversation = nodes
	fe.promotedConversationHost = host
	host.Passthrough = true
	if !fe.ZoomedSpan.IsValid() {
		fe.ZoomedSpan = fe.db.PrimarySpan
	}
}

// withdrawStaleConversation removes the placements (a message revealed
// beneath the host or beneath another message) that promoting old under host
// made and promoting nodes doesn't.
func withdrawStaleConversation(host *dagui.Span, old, nodes []*dagui.MessageNode) {
	if len(old) == 0 || (len(old) == len(nodes) && &old[0] == &nodes[0]) {
		// the same tree
		return
	}
	type placement struct{ parent, span *dagui.Span }
	placements := func(nodes []*dagui.MessageNode) map[placement]bool {
		set := map[placement]bool{}
		var walk func(parent *dagui.Span, nodes []*dagui.MessageNode)
		walk = func(parent *dagui.Span, nodes []*dagui.MessageNode) {
			for _, node := range nodes {
				set[placement{parent, node.Span}] = true
				walk(node.Span, node.Children)
			}
		}
		walk(host, nodes)
		return set
	}
	current := placements(nodes)
	for p := range placements(old) {
		if !current[p] {
			p.parent.RemoveRevealedSpan(p.span)
		}
	}
}

// liveTreeOpts is fe.FrontendOpts for walking the live tree: while the
// promoted conversation is scoped to one agent, it keeps every OTHER agent's
// revealed work off the host's top level.
//
// Promotion scopes only the messages it wires in. The host's revealed set
// also holds whatever reveal bubbling carried up -- an agent's /compact or
// save, a span revealed inside its loop -- and that bubbles regardless of
// whose it is, so without this every such span lingered in every agent's
// transcript. It filters at walk time rather than withdrawing those spans
// from the host: bubbling re-adds a span on each of its updates, and spans
// belonging to no agent keep showing whatever is focused.
func (fe *frontendPretty) liveTreeOpts() dagui.FrontendOpts {
	opts := fe.FrontendOpts
	scope, host := fe.promotedConversationAgent, fe.promotedConversationHost
	if scope == "" || host == nil || opts.RootFilter != nil {
		return opts
	}
	opts.RootFilter = func(db *dagui.DB, zoomed *dagui.Span) []*dagui.Span {
		if zoomed != host || !host.Passthrough {
			return nil
		}
		var roots []*dagui.Span
		for _, span := range host.RevealedSpans.Spans() {
			// Messages are already the scope's: promotion put them there.
			if span.LLMRole == "" && ownedByOtherAgent(db, span, scope) {
				continue
			}
			roots = append(roots, span)
		}
		return roots
	}
	return opts
}

// ownedByOtherAgent reports whether span is the work of an agent other than
// scope: some agent owns it -- a loop span encloses it, or it is stamped with
// the agent it was done for (client-side work such as a /compact, which runs
// outside any loop span; see telemetryattrs.AgentOwnerAttr) -- and scope's
// loop encloses neither it nor, for a stamped span, its agent's loop. A
// worker's work beneath the chief's loop is the chief's too, just as the
// worker's turns are in the chief's conversation.
func ownedByOtherAgent(db *dagui.DB, span *dagui.Span, scope string) bool {
	owned := false
	var loops map[string][]*dagui.Span
	walked := map[string]bool{}
	var enclosedByScope func(*dagui.Span) bool
	enclosedByScope = func(span *dagui.Span) bool {
		for cur := span; cur != nil; cur = cur.ParentSpan {
			owner := cur.AgentOwner
			if cur.Agent {
				owner = cur.AgentID
			}
			if owner == "" {
				continue
			}
			if owner == scope {
				return true
			}
			owned = true
			if cur.Agent || walked[owner] {
				continue
			}
			// A stamp names its agent but not where that agent runs: carry
			// on from its loop spans, which a chief's worker lives beneath.
			walked[owner] = true
			if loops == nil {
				loops = map[string][]*dagui.Span{}
				for _, agent := range db.Agents() {
					loops[agent.ID] = agent.Spans
				}
			}
			for _, loop := range loops[owner] {
				if enclosedByScope(loop) {
					return true
				}
			}
		}
		return false
	}
	return !enclosedByScope(span) && owned
}

// syncRewindsLocked forces every row to re-render when the set of messages
// rewinds have abandoned changes. A row's SpanTreeView is memoized on its
// own span's state, and a rewind changes nothing about the spans it
// abandons — the marker is a NEW span, and the walk that ties it to the old
// ones runs over call payloads — so without this the abandoned prompt kept
// its cached prompt-card render while only rows that happened to repaint
// for other reasons (a reply still streaming) picked up the collapse.
func (fe *frontendPretty) syncRewindsLocked() {
	if fe.db == nil {
		return
	}
	var key strings.Builder
	for _, rewind := range fe.db.Rewinds() {
		key.WriteString(rewind.Span.ID.String())
		key.WriteByte(':')
		for _, span := range rewind.Abandoned {
			key.WriteString(span.ID.String())
			key.WriteByte(',')
		}
		key.WriteByte(';')
	}
	if fingerprint := key.String(); fingerprint != fe.rewindsKey {
		fe.rewindsKey = fingerprint
		fe.renderVersion++
	}
	// A marker whose abandoned conversation this client cannot walk -- its
	// payloads were never loaded -- asks for them; once they apply, the
	// rewinds rebuild and the fingerprint above repaints the rows.
	abandoned, adopted := fe.unplacedRewindDigests()
	fe.requestCalls(abandoned, adopted, func(err error) {
		if err != nil {
			slog.Debug("could not load the calls a rewind abandoned", "err", err)
		}
	})
}

// unplacedRewindDigests are the abandoned conversations of the rewind
// markers this client could not walk yet -- an action on a message they may
// have abandoned needs their payloads too -- and the adopted states it holds,
// which bound those conversations from the prefix they share.
func (fe *frontendPretty) unplacedRewindDigests() (abandoned, adopted []string) {
	for _, rewind := range fe.db.Rewinds() {
		if len(rewind.Abandoned) == 0 && rewind.Span.AgentRewindFrom != "" {
			abandoned = append(abandoned, rewind.Span.AgentRewindFrom)
			if to := rewind.Span.AgentRewindTo; to != "" && fe.db.Call(to) != nil {
				adopted = append(adopted, to)
			}
		}
	}
	return abandoned, adopted
}

// conversationToPromote is the transcript the live tree should show, and the
// agent it is scoped to ("" for the whole trace).
//
// This is the read side of "the tree follows focus". It deliberately moves the
// PROMOTION axis and not the zoom axis: zoom is navigation the user drives with
// enter/esc, so focusing an agent by writing ZoomedSpan would make esc silently
// un-follow the agent it is still routing messages to, and would discard
// whatever the user had zoomed to before they switched.
//
// Two cases fall back to the whole trace rather than narrowing:
//
//   - The roster cannot switch focus. A single-agent session's one agent IS
//     the whole conversation, so scoping buys nothing and would change what
//     existing single-agent sessions render.
//   - The focused agent has surfaced nothing yet -- freshly spawned, or its
//     first turn has not reached this client. Promoting an empty set marks the
//     host Passthrough with nothing revealed, i.e. a blank screen; showing the
//     session until it speaks is the honest reading of "no transcript yet".
func (fe *frontendPretty) conversationToPromote() (string, []*dagui.MessageNode) {
	whole := func() (string, []*dagui.MessageNode) {
		return "", fe.db.SurfacedConversation()
	}
	if fe.agentRoster == nil || !fe.agentRoster.Switchable() {
		return whole()
	}
	focused := fe.focusedAgentID()
	if focused == "" {
		return whole()
	}
	for _, agent := range fe.db.Agents() {
		if agent.ID != focused {
			continue
		}
		if nodes := fe.db.SurfacedConversationForAgent(agent); len(nodes) > 0 {
			return focused, nodes
		}
		return whole()
	}
	// Focused on an agent the trace no longer lists.
	return whole()
}

// promoteGeneratorsLocked is the `dagger generate` analog of
// promoteChecksLocked: when a trace ran generators, surface them at the top
// level instead of the root's setup children (session connect, workspace
// load). Generator spans no longer set `reveal`, so this wires the
// reveal-independent SurfacedGenerators tree into the host's RevealedSpans
// (via DB.PromoteGeneratorsTo) and marks the host Passthrough so RowsView
// iterates those revealed spans.
func (fe *frontendPretty) promoteGeneratorsLocked() {
	if fe.db == nil {
		return
	}
	// SetPrimary explicitly zooms interactive commands to the CLI root, while
	// RootSpan is merely the first parentless span received and may be a remote
	// query root. Promote the span RowsView is actually zoomed to, and ask the
	// surfacing question about that same span: relative to the trace root it
	// may be unanswerable when the primary is a sibling parentless span.
	host := fe.db.RootSpan
	if primary := fe.db.Spans.Map[fe.db.PrimarySpan]; primary != nil {
		host = primary
	}
	if host == nil || !fe.db.HasGeneratorsForSpan(host) {
		return
	}
	if host.GeneratorName != "" {
		// The host is itself a generator: there is no setup noise above it to hide.
		return
	}
	fe.db.PromoteGeneratorsTo(host)
	// Passthrough hides everything but revealed spans, so keep best-effort
	// generate's skipped-module rows visible mid-run alongside the generators
	// (the final report persists them via the SKIPPED MODULES section).
	for _, skip := range fe.db.SkippedModuleSpans() {
		host.AddRevealedSpan(skip)
	}
	for _, regen := range fe.db.RegeneratedModuleSpans() {
		host.AddRevealedSpan(regen)
	}
	host.Passthrough = true
	if !fe.ZoomedSpan.IsValid() {
		fe.ZoomedSpan = fe.db.PrimarySpan
	}
}

// syncSpanTreeState synchronizes the main trace SpanTreeView component tree
// with the current rowsView and rows. Called from recalculateViewLocked()
// (i.e., from event handlers and Dispatch callbacks, never from Render).
// Scoped span tree renderers use syncTreeNodeInScope with their own rows.
//
// It walks the TraceTree top-down, creating/reusing SpanTreeViews,
// computing prefixes, and calling Update() on components whose
// visible state changed.
func (fe *frontendPretty) syncSpanTreeState() {
	if fe.spanTrees == nil {
		fe.spanTrees = make(map[dagui.SpanID]*SpanTreeView)
	}
	fe.treeSync.begin()

	// A zoomed subtree renders at the margin: its root is split off as a header
	// (see Render), so the content below isn't indented under it.
	body := fe.rowsView.Body
	newTops := make([]*SpanTreeView, 0, len(body))
	// Tool calls whose turn opened with a thinking/response nest under that
	// reply, because their spans are parented beneath it (see
	// core/llm_display.go's toolAnchorCtx). But when the model answers a round
	// with tool calls alone -- no commentary -- those calls parent under the LLM
	// step instead, so they surface as top-level conversation rows: the first
	// call sits indented under its reply while every subsequent chained call
	// hugs the margin. Track whether the current turn has surfaced an assistant
	// reply and give these orphan tool-call rows the same one-level reveal
	// indent, so a chain of tool calls reads consistently even with a response
	// between them. A user prompt starts a fresh turn and clears the anchor.
	revealIndent := treePrefix{step: "  ", cont: "  ", forChildren: "  ", contWidth: 2}
	indentToolCalls := false
	for i, tree := range body {
		span := tree.Span
		isToolCall := span.LLMTool != ""
		prefix := treePrefix{}
		if isToolCall && indentToolCalls {
			prefix = revealIndent
		}
		st := fe.getOrCreateSpanTree(span.ID)
		st.parent = nil
		st.tree = tree
		st.indexInParent = i
		fe.syncTreeNode(st, prefix)
		newTops = append(newTops, st)

		switch {
		case span.LLMRole == telemetry.LLMRoleUser:
			indentToolCalls = false
		case span.LLMRole == telemetry.LLMRoleAssistant && !isToolCall:
			indentToolCalls = true
		}
	}
	fe.topTrees = newTops
	pruneSpanTrees(fe.spanTrees, &fe.treeSync, fe.testOwnerTrees)
}

// pruneSpanTrees drops the trees that the sync pass tracked by ts didn't
// reach: rows that left the view (a zoom, a filter, a collapsed parent), whose
// components are no longer mounted. Nothing renders them anymore, but keeping
// them would grow the maps with the whole session, and passes over the trees
// (updateTestViews) would keep paying for rows nobody can see. A pruned tree
// is also dropped from its parent's childMap, so a row that comes back gets a
// fresh tree rather than one whose cached render missed updates while it was
// gone. When the pass reached as many trees as there are, none are stale and
// this costs nothing.
func pruneSpanTrees(trees map[dagui.SpanID]*SpanTreeView, ts *treeSync, owners map[dagui.SpanID]*SpanTreeView) {
	if ts.synced >= len(trees) {
		return
	}
	for id, st := range trees {
		if st.syncEpoch == ts.epoch {
			continue
		}
		delete(trees, id)
		if owners[id] == st {
			delete(owners, id)
		}
		if p := st.parent; p != nil && p.childMap[id] == st {
			delete(p.childMap, id)
		}
		st.release()
	}
}

// release lets go of what a pruned tree rendered from. Nothing renders it
// again (a row that comes back gets a fresh tree), but it can outlive the
// prune: tuist keeps a dismounted child's parent pointer, and children the
// frontend keeps by span (LogsViews, inline TestViews) are dismounted with
// their parent still set to it. Its TraceTree would keep the walk that built
// it alive, memos and all: one per frame that pruned a tree, on a live
// session whose completed rows keep leaving the view.
func (s *SpanTreeView) release() {
	s.tree = nil
	s.parent = nil
	s.children = nil
	s.childMap = nil
}

// syncTreeNode recursively syncs a SpanTreeView and its children with
// the current trace data. Updates prefix, render mode, and children. Calls
// Update() on any SpanTreeView whose visible state changed.
func (fe *frontendPretty) syncTreeNode(st *SpanTreeView, newPrefix treePrefix) {
	fe.syncTreeNodeInScope(st, newPrefix, nil)
}

func (fe *frontendPretty) syncTreeNodeInScope(st *SpanTreeView, newPrefix treePrefix, scope *spanTreeScope) {
	changed := false

	ts := &fe.treeSync
	if scope != nil {
		ts = &scope.treeSync
	}
	st.syncEpoch = ts.epoch
	ts.synced++

	// Sync scope
	if st.scope != scope {
		st.scope = scope
		changed = true
	}

	// Sync prefix
	if st.prefix != newPrefix {
		st.prefix = newPrefix
		changed = true
	}

	// Sync render mode and global render config version.
	if st.finalRender != fe.finalRender {
		st.finalRender = fe.finalRender
		changed = true
	}
	if st.renderVersion != fe.renderVersion {
		st.renderVersion = fe.renderVersion
		changed = true
	}

	if changed {
		st.Update()
	}

	rowsView := fe.rowsView
	opts := fe.FrontendOpts
	spanTrees := fe.spanTrees
	if scope != nil {
		rowsView = scope.rowsView
		opts = scope.opts
		if scope.spanTrees == nil {
			scope.spanTrees = make(map[dagui.SpanID]*SpanTreeView)
		}
		spanTrees = scope.spanTrees
	}

	// Sync children for expanded nodes
	tree := st.tree
	if tree == nil && rowsView != nil {
		tree = rowsView.BySpan[st.spanID]
	}
	if tree == nil || !tree.IsExpanded(opts) {
		// Collapsed: clear children so they get dismounted on next render
		if len(st.children) > 0 {
			st.children = nil
			st.Update()
		}
		return
	}

	// Determine visible children
	childTrees := tree.VisibleChildren(opts)

	// Compute the gap prefix for lines between this node's children.
	// This is the ancestor bars + this node's own bar column (always
	// shown, since we're between children that both exist).
	out := NewOutput(io.Discard, termenv.WithProfile(fe.profile))
	span := tree.Span
	color := restrainedStatusColor(span)
	if !span.Reveal && len(span.RevealedSpans.Spans()) == 0 {
		st.childrenGapPrefix = st.prefix.forChildren + out.String(VertBar+" ").Foreground(color).Faint().String()
	} else {
		st.childrenGapPrefix = st.prefix.forChildren + "  "
	}

	// Reconcile child SpanTreeViews
	if st.childMap == nil {
		st.childMap = make(map[dagui.SpanID]*SpanTreeView)
	}
	newChildren := make([]*SpanTreeView, 0, len(childTrees))
	seen := make(map[dagui.SpanID]bool, len(childTrees))
	for i, childTree := range childTrees {
		id := childTree.Span.ID
		seen[id] = true
		child, ok := st.childMap[id]
		if !ok {
			child = &SpanTreeView{
				fe:     fe,
				spanID: id,
				scope:  scope,
			}
			st.childMap[id] = child
			spanTrees[id] = child
			if scope == nil {
				fe.trackTestOwnerTree(id, child)
			}
		}
		child.parent = st
		child.tree = childTree
		child.indexInParent = i

		// Compute child prefix
		hasNext := i < len(childTrees)-1
		childPrefix := st.computeChildPrefix(out, hasNext)

		// Recurse
		fe.syncTreeNodeInScope(child, childPrefix, scope)
		newChildren = append(newChildren, child)
	}
	for id := range st.childMap {
		if !seen[id] {
			delete(st.childMap, id)
		}
	}

	// Detect children changes (added, removed, or reordered).
	childrenChanged := len(newChildren) != len(st.children)
	if !childrenChanged {
		for i := range newChildren {
			if newChildren[i] != st.children[i] {
				childrenChanged = true
				break
			}
		}
	}
	st.children = newChildren
	if childrenChanged {
		st.Update()
	}
}

// renderProgressLines renders progress using the tree-based SpanTreeView
// components and returns the output as lines. Truncates below the focused
// item so it stays onscreen.
func (fe *frontendPretty) renderProgressLines(r *renderer, ctx tuist.Context, chromeHeight int) []string {
	fe.progressTopGaps = nil
	if fe.rowsView == nil {
		return nil
	}

	// topTrees was synced by syncSpanTreeState() in recalculateViewLocked().

	// The zoomed span's own logs, split at the start of each top-level tree:
	// segment i goes before tree i, the last after them all.
	logSegments := fe.renderZoomedLogSegments(fe.interleavedLogs, fe.topTrees)
	// pendingLogs holds the logs to show before the next tree with lines.
	var pendingLogs []string
	// logBlock sets a block of logs apart from what's around it.
	logBlock := func(before bool, logs []string, after bool) []string {
		var block []string
		if before {
			block = append(block, "")
		}
		block = append(block, logs...)
		if after {
			block = append(block, "")
		}
		return block
	}

	// Render all top-level trees via RenderChild, assembling into allLines.
	// We render everything (for caching), then truncate below the focused
	// item so it stays onscreen. Content above scrolls into scrollback.
	var allLines []string
	topGapCounts := make([]int, len(fe.topTrees))
	for i, treeView := range fe.topTrees {
		childCtx := ctx
		childCtx.Width = fe.contentWidth
		result := fe.RenderChildResult(childCtx, treeView)
		if i < len(logSegments) {
			pendingLogs = append(pendingLogs, logSegments[i]...)
		}

		if len(pendingLogs) > 0 && len(result.Lines) > 0 {
			// Logs from before this tree started, in place of its gap: they
			// count as the gap for working out where the tree is. A tree
			// that opens with a blank line (an assistant reply) brings its
			// own separation; a shaded prompt card's padding isn't blank.
			opensBlank := strings.TrimSpace(result.Lines[0]) == ""
			block := logBlock(len(allLines) > 0, pendingLogs, !opensBlank)
			pendingLogs = nil
			topGapCounts[i] = len(block)
			allLines = append(allLines, block...)
		} else if i > 0 && len(result.Lines) > 0 {
			// Gap between top-level trees
			row := fe.rows.BySpan[treeView.spanID]
			if row != nil {
				gaps := fe.renderTreeGap(r, row, treeView.prefix.cont)
				topGapCounts[i] = len(gaps)
				allLines = append(allLines, gaps...)
			}
		}

		allLines = append(allLines, result.Lines...)
	}
	if len(logSegments) > len(fe.topTrees) {
		pendingLogs = append(pendingLogs, logSegments[len(fe.topTrees)]...)
	}
	if len(pendingLogs) > 0 {
		allLines = append(allLines, logBlock(len(allLines) > 0, pendingLogs, false)...)
	}

	if len(allLines) == 0 {
		return nil
	}
	// Until a crop below says otherwise, every line is on screen. The window
	// is what lets an approval whose row scrolled away be cued (see
	// offscreenApprovals).
	fe.progressTopGaps = topGapCounts
	fe.progressWindow = [2]int{0, len(allLines)}

	// Find the focused line by walking up from the focused node.
	focusLine := -1
	if fe.FocusedSpan.IsValid() {
		focusLine = fe.findFocusLine(topGapCounts)
	}

	if fe.finalRender {
		return allLines
	}

	// In flowing (shell/prompt) mode, don't crop: return every line and let
	// tuist push the overflow into the terminal's native scrollback, so old
	// output scrolls off the top like a normal REPL while the newest lines and
	// the pinned live region below stay onscreen.
	if fe.flowingMode() {
		// While following the newest output (autoFocus) the focus tracks the
		// bottom, so it's always onscreen and letting the overflow flow into
		// scrollback is exactly right. But once the user navigates up into the
		// history (nav mode), the focused item can sit anywhere above the
		// bottom of the frame -- and since tuist only shows the bottom `height`
		// lines, it would scroll offscreen. Crop everything below the focused
		// item so it becomes the bottom of the flowing region (just above the
		// pinned chrome) and stays onscreen; content above it still scrolls
		// into scrollback as usual.
		if !fe.autoFocus && focusLine >= 0 && ctx.ScreenHeight() > 0 {
			viewportHeight := max(ctx.ScreenHeight()-chromeHeight, 1)
			// Only crop when the focused item would actually scroll offscreen.
			// In the uncropped flowing output tuist shows the bottom
			// viewportHeight lines, so the focus is already fully onscreen while
			// its header sits within that window (focusLine >=
			// len-viewportHeight). Cropping then would be jarring -- moving up a
			// row or two shouldn't suddenly hide the newest output.
			if focusLine < len(allLines)-viewportHeight {
				// The focus is above the fold: crop everything below it so it
				// stays onscreen, reserving a line for the "… N lines below …"
				// hint so the user can tell content was cropped and notice new
				// lines arriving while scrolled up. There's always content below
				// here, since the focus sits more than a viewport above the end.
				end := flowingCropEnd(fe, focusLine, max(viewportHeight-1, 1), len(allLines))
				below := len(allLines) - end
				fe.progressWindow = [2]int{max(0, end-(viewportHeight-1)), end}
				return append(allLines[:end:end], fe.cropHintLine(below))
			}
		}
		if h := ctx.ScreenHeight(); h > 0 {
			// Tuist shows the bottom of the flowing output; the rest has
			// scrolled into the terminal's scrollback.
			fe.progressWindow[0] = max(0, len(allLines)-max(h-chromeHeight, 1))
		}
		return allLines
	}

	// Crop to the visible window so the focused span stays onscreen. The
	// caller composes progress + chrome and the result must fit the screen
	// exactly: returning more than the viewport (relying on the terminal to
	// clip the overflow) scrolls the top — including the focused row's own
	// header — offscreen when the focused content is tall.
	// A non-positive ScreenHeight means the height is unknown (RenderLines / the
	// report discovery render, before a frame sizes the terminal) -- don't crop.
	if ctx.ScreenHeight() <= 0 {
		return allLines
	}
	viewportHeight := max(ctx.ScreenHeight()-chromeHeight, 1)
	if focusLine < 0 || len(allLines) <= viewportHeight {
		return allLines
	}

	// Use the root span's own rendered height (selfLineCount), not the entire
	// tree height. Children may extend below the viewport, but the root's own
	// content must stay in view.
	focusHeight := 1
	if focused, ok := fe.spanTrees[fe.FocusedSpan]; ok {
		focusHeight = focused.selfLineCount
	}
	end := cropEnd(len(allLines), viewportHeight, focusLine, focusHeight)
	fe.progressWindow = [2]int{max(0, end-viewportHeight), end}
	return allLines[max(0, end-viewportHeight):end]
}

// cropEnd computes the end index for the visible window [end-viewportHeight,
// end) so that the focused span's own content [focusLine, focusLine+focusHeight)
// stays visible. When the focus root fits, remaining viewport space is split
// evenly above and below it; when it is taller than the viewport, its top is
// anchored so the header survives and its tail is cropped. The caller slices
// allLines[end-viewportHeight:end].
func cropEnd(totalLines, viewportHeight, focusLine, focusHeight int) int {
	focusEnd := min(focusLine+focusHeight, totalLines)

	// When the focus root's own content is taller than the viewport, anchor
	// its TOP: the visible window is [end-viewportHeight, end), so end =
	// focusLine+viewportHeight makes the focus root's header the first visible
	// line and crops its overflowing tail. Anchoring the bottom (focusEnd)
	// instead would scroll the header offscreen, so the row you are focused on
	// loses its header — its identity, status, and duration.
	if focusHeight >= viewportHeight {
		return min(focusLine+viewportHeight, totalLines)
	}

	// Split remaining viewport space evenly above and below the focus root.
	remaining := viewportHeight - focusHeight
	below := remaining / 2

	end := focusEnd + below

	// Ensure the focus root stays fully visible: the visible window is
	// [end-viewportHeight, end), so cap end so focusLine >= end-viewportHeight.
	if end > focusLine+viewportHeight {
		end = focusLine + viewportHeight
	}

	// Never crop to less than a full viewport when there's enough content.
	if end < viewportHeight && viewportHeight < totalLines {
		end = viewportHeight
	}

	if end > totalLines {
		end = totalLines
	}

	return end
}

// flowingCropEnd computes the end index for the flowing (shell/prompt) nav
// crop: the caller returns allLines[:end] and lets tuist show the bottom of it,
// so `end` is chosen to pin the focused item to the bottom of the flowing
// region while its content still fits onscreen. The whole focused subtree is
// kept when it fits; when it is taller than the viewport its top is anchored so
// the header survives (its tail overflows into scrollback), matching cropEnd's
// tall-focus handling.
func flowingCropEnd(fe *frontendPretty, focusLine, viewportHeight, totalLines int) int {
	focusHeight := 1
	if focused, ok := fe.spanTrees[fe.FocusedSpan]; ok {
		focusHeight = focused.totalLineCount()
	}
	end := min(focusLine+focusHeight, totalLines)
	// Keep the focused header within the bottom viewport window: the visible
	// region is [end-viewportHeight, end), so cap end so focusLine stays >=
	// end-viewportHeight.
	if end > focusLine+viewportHeight {
		end = focusLine + viewportHeight
	}
	return min(end, totalLines)
}

// cropHintLine renders the faint "… N lines below …" marker shown at the bottom
// of the flowing region when nav-mode cropping hides newer content below the
// focused item. It lets the user tell the conversation was cropped -- and, since
// the count grows as output streams in, notice new lines arriving while they're
// scrolled up in the history.
func (fe *frontendPretty) cropHintLine(below int) string {
	out := NewOutput(io.Discard, termenv.WithProfile(fe.profile))
	noun := "lines"
	if below == 1 {
		noun = "line"
	}
	label := fmt.Sprintf("… %d %s below …", below, noun)
	return "  " + out.String(label).Foreground(termenv.ANSIBrightBlack).Faint().String()
}

// totalLineCount returns the total number of rendered lines for a SpanTreeView,
// including self content, gap lines, and all children.
func (s *SpanTreeView) totalLineCount() int {
	n := s.selfLineCount
	if len(s.childGapCounts) != len(s.children) || len(s.childLineCounts) != len(s.children) {
		return n
	}
	for i := range s.children {
		n += s.childGapCounts[i] + s.childLineCounts[i]
	}
	return n
}

// findFocusLine returns the line offset of the focused span within the
// rendered output, or -1 if not found. Instead of searching top-down
// through the entire tree (O(nodes)), it walks up from the focused
// SpanTreeView to the root, accumulating offsets (O(depth × siblings)).
func (fe *frontendPretty) findFocusLine(topGapCounts []int) int {
	return fe.findSpanLine(fe.FocusedSpan, topGapCounts)
}

// findSpanLine returns the line offset of a rendered span's tree within the
// rendered progress output, or -1 if not found.
func (fe *frontendPretty) findSpanLine(spanID dagui.SpanID, topGapCounts []int) int {
	focused, ok := fe.spanTrees[spanID]
	if !ok {
		return -1
	}

	// Walk up from focused node to root, collecting the path.
	// We need the path so we can compute offsets top-down.
	var path []*SpanTreeView
	for cur := focused; cur != nil; cur = cur.parent {
		path = append(path, cur)
	}

	// The last element is a top-level node. Compute its base offset.
	root := path[len(path)-1]
	offset := 0
	for i, tree := range fe.topTrees {
		if tree == root {
			offset += topGapCounts[i]
			break
		}
		offset += topGapCounts[i] + tree.totalLineCount()
	}

	// Walk down the path (reverse order), adding offsets for preceding
	// siblings at each level.
	for j := len(path) - 1; j >= 0; j-- {
		node := path[j]
		if j < len(path)-1 {
			// Add self lines of the parent (the node above us in the path).
			parent := path[j+1]
			offset += parent.selfLineCount

			// Add lines from siblings before this node.
			idx := node.indexInParent
			if len(parent.childGapCounts) != len(parent.children) ||
				len(parent.childLineCounts) != len(parent.children) ||
				idx >= len(parent.children) || parent.children[idx] != node {
				// Stale: the node isn't among its parent's children
				// anymore, e.g. since the parent collapsed.
				return -1
			}
			for s := range idx {
				offset += parent.childGapCounts[s] + parent.childLineCounts[s]
			}
			// Add the gap before this node itself.
			offset += parent.childGapCounts[idx]
		}
	}

	return offset
}

// padUserPrompt wraps a user prompt's rendered lines in a shaded blank line
// above and below, extending its theme-relative background by one row each way so
// the prompt reads as a padded card set apart from the transcript. Only applies
// to the shell transcript (see shellTranscript); other rows, reports, and plain
// mode are unchanged. Event-origin messages render as bare one-liners, not
// cards, so they get no shaded padding either.
func (fe *frontendPretty) padUserPrompt(row *dagui.TraceRow, lines []string) []string {
	if !fe.shellTranscript() || row.Span.LLMRole != telemetry.LLMRoleUser ||
		row.Span.LLMEventOriginMessage() {
		return lines
	}
	width := fe.contentWidth
	if width <= 0 {
		width = fe.window.Width
	}
	if width <= 0 {
		return lines
	}
	out := NewOutput(io.Discard, termenv.WithProfile(fe.profile))
	shaded := out.String(strings.Repeat(" ", width)).Background(fe.promptBackground.term).String()
	padded := make([]string, 0, len(lines)+2)
	padded = append(padded, shaded)
	padded = append(padded, lines...)
	padded = append(padded, shaded)
	return padded
}

// renderTreeGap renders the gap line(s) that precede a row in tree rendering,
// using the tree prefix instead of calling fancyIndent.
func (fe *frontendPretty) renderTreeGap(_ *renderer, row *dagui.TraceRow, gapPrefix string) []string {
	trimmedPrefix := strings.TrimRight(gapPrefix, " ")
	if fe.shellTranscript() {
		// Messages a rewind abandoned read as one block of collapsed lines:
		// the first gets the separating line a turn would, the rest sit
		// flush beneath it.
		if fe.db.SupersededBy(row.Span) != nil {
			if row.Depth == 0 && row.Previous != nil && fe.db.SupersededBy(row.Previous.Span) == nil {
				return []string{""}
			}
			return nil
		}
		// Conversation turns get one separating line. Tool calls and ordinary
		// trace spans stay attached to their parent/preceding message so an agent
		// session does not become a double-spaced list of implementation details.
		if row.Depth == 0 && row.Previous != nil && row.Span.LLMRole == telemetry.LLMRoleUser {
			return []string{""}
		}
		// A tool call that opens a turn carries no leading blank of its own (an
		// assistant reply does), so it would sit flush beneath the user's prompt
		// above it. Add a separating blank so the prompt's shaded card stays
		// distinct -- a gap we deliberately don't add between a reply and its
		// tools.
		if row.Span.LLMTool != "" && row.PreviousVisual != nil &&
			row.PreviousVisual.Span.LLMRole == telemetry.LLMRoleUser {
			return []string{""}
		}
		return nil
	}
	if row.PreviousVisual != nil &&
		row.PreviousVisual.Depth >= row.Depth &&
		!row.Chained &&
		(row.PreviousVisual.Depth > row.Depth ||
			row.Span.Call() != nil ||
			row.Span.CheckName != "" ||
			row.Span.GeneratorName != "" ||
			(row.PreviousVisual.Span.Call() != nil && row.Span.Call() == nil) ||
			(row.PreviousVisual.Span.Message != "" && row.Span.Message != "") ||
			(row.PreviousVisual.Span.Message == "" && row.Span.Message != "")) {
		return []string{trimmedPrefix}
	}
	return nil
}

// focusedIndex returns the current index of the focused span in rows.Order,
// or -1 if nothing is focused or the span is not in the current row list.
func (fe *frontendPretty) focusedIndex() int {
	if !fe.FocusedSpan.IsValid() || fe.rows == nil {
		return -1
	}
	if row := fe.rows.BySpan[fe.FocusedSpan]; row != nil {
		return row.Index
	}
	return -1
}

func (fe *frontendPretty) focus(row *dagui.TraceRow) {
	fe.moveFocus(row, true)
}

// moveFocus moves the cursor to row. leaveFloating says the move leaves a
// floating approval the user is on, as any move the user makes does (a
// search jump, say); a re-render moving the cursor along with the rows
// (following output, or off a row that went away) does not, or a floating
// approval would lose focus to rows changing beneath it.
func (fe *frontendPretty) moveFocus(row *dagui.TraceRow, leaveFloating bool) {
	moveKeyboard := fe.navigationFocused()
	oldSpan := fe.FocusedSpan
	var newSpan dagui.SpanID
	if row == nil {
		fe.FocusedSpan = dagui.SpanID{}
	} else {
		newSpan = row.Span.ID
		fe.FocusedSpan = newSpan
	}
	if newSpan != fe.approvalsLeftAt {
		// The cursor left the row whose approvals were left: coming back
		// unfolds them again.
		fe.approvalsLeftAt = dagui.SpanID{}
	}
	// An approval holds focus only while the cursor is on its row: one under
	// another row loses it, and so does a floating one once the cursor moves
	// at all (a search jump, say).
	fe.disarmApprovals(newSpan, leaveFloating && oldSpan != newSpan)
	if oldSpan != newSpan {
		// Folded approvals say how to reach them from where the cursor is.
		fe.updateApprovalViews()
	}
	if moveKeyboard {
		fe.focusNavigationTarget()
	}
	// Invalidate the render caches of old and new SpanTreeViews when the
	// selected span changes. Tuist SetFocus handles visual focus invalidation;
	// this covers any remaining selected-span-dependent rendering.
	if oldSpan != newSpan {
		if st, ok := fe.spanTrees[oldSpan]; ok {
			st.Update()
		}
		if st, ok := fe.spanTrees[newSpan]; ok {
			st.Update()
		}
	}
}

// manualFocus is like focus but also deselects the current search match
// so that n/N seek relative to the new position.
func (fe *frontendPretty) manualFocus(row *dagui.TraceRow) {
	// Navigating to a row leaves any approval the cursor was on; one under
	// the new row takes focus afresh, on its default choice.
	for _, a := range fe.approvals {
		fe.disarmApproval(a)
	}
	fe.focus(row)
	if fe.searchQuery != "" {
		fe.searchIdx = -1
	}
}

// ---------- tuist.Interactive -----------------------------------------------

// HandleKeyPress implements tuist.Interactive. It dispatches key events to the
// navigation handler. Focused inputs and forms receive keys directly through
// Tuist's focus routing.
func (fe *frontendPretty) HandleKeyPress(_ tuist.Context, ev uv.KeyPressEvent) bool {
	fe.handleNavKeyUV(ev)

	// Schedule a re-render after the keypress highlight fades
	fe.scheduleKeypressClear()

	fe.Update()
	return true
}

// interceptEditlineKey is the TextInput's KeyInterceptor. It handles
// special keys before TextInput processes them. Returns true if consumed.
func (fe *frontendPretty) interceptEditlineKey(ctx tuist.Context, ev uv.KeyPressEvent) bool {
	k := uv.Key(ev)
	keyStr := k.String()
	fe.recordKeyPress(keyStr)

	// Let the completion menu handle keys when visible (up/down/esc/tab).
	if fe.completionMenu != nil && fe.completionMenu.HandleKeyPress(ctx, ev) {
		return true
	}

	// Answering an approval is a detour: focus returns here after. Only
	// claimed while one is pending.
	if keyStr == approvalJumpKey && fe.jumpToApproval() {
		return true
	}

	switch keyStr {
	case "ctrl+v":
		if fe.acceptsPromptImages() {
			fe.pastePromptImage()
			return true
		}
		return false
	case "backspace":
		if fe.textInput.Value() == "" && len(fe.promptImages) > 0 {
			last := len(fe.promptImages) - 1
			fe.promptImages[last] = PromptImage{}
			fe.promptImages = fe.promptImages[:last]
			fe.clearPromptError()
			fe.syncPrompt()
			return true
		}
		return false
	case "ctrl+d":
		if fe.textInput.Value() == "" && len(fe.promptImages) == 0 && !fe.imagePasting {
			fe.quitAction(ErrShellExited)
			return true
		}
		return false // let TextInput handle ctrl+d (delete char) when input non-empty
	case "ctrl+c":
		fe.interruptCurrent()
		fe.cancelImagePaste()
		fe.promptImages = nil
		fe.historyIndex = -1
		fe.historySaved = ""
		fe.historyImages = nil
		fe.clearPromptError()
		fe.textInput.SetValue("")
		fe.syncPrompt()
		return true
	case "ctrl+l":
		fe.tui.RequestRender(true)
		fe.syncPrompt()
		return true
	case "esc", "alt+esc":
		fe.enterNavMode()
		fe.syncPrompt()
		return true
	case "alt+[", "alt+]":
		// Match nav mode's brackets without leaving insert mode. Use Alt:
		// Ctrl+[ is indistinguishable from Esc on legacy terminals.
		delta := 1
		if keyStr == "alt+[" {
			delta = -1
		}
		return fe.cycleAgent(delta)
	case "alt++", "alt+=":
		fe.Verbosity++
		fe.renderVersion++
		fe.recalculateViewLocked()
		fe.syncPrompt()
		return true
	case "alt+-":
		fe.Verbosity--
		fe.renderVersion++
		fe.recalculateViewLocked()
		fe.syncPrompt()
		return true
	case "alt+up":
		return fe.recallQueuedPrompt()
	case diffViewerKey:
		// Reviewing the agent's work doesn't need a detour through nav mode.
		// The draft stays in the input for when the viewer closes.
		return fe.toggleDiffViewer()
	case "up", "down":
		// Let TextInput move within multiline or wrapped input. At the visual
		// boundary it bubbles the key to PromptFrame for history navigation.
		return false
	default:
		if fe.handleAgentFocusShortcut(keyStr) {
			return true
		}
		if fe.shell != nil {
			if work := fe.shell.ReactToInput(fe.shellCtx, ev, fe.textInput.Value(), true); work != nil {
				fe.runShellAsync(work)
				return true
			}
		}
	}

	return false // let TextInput handle it
}

// recallQueuedPrompt pulls a queued message (one submitted while a non-prompt
// turn was running; see handleInputComplete) back into the input for editing.
// It returns whether the key was consumed.
func (fe *frontendPretty) recallQueuedPrompt() bool {
	// Slightly racy: if the turn just finished, handleShellDone already
	// consumed the message to start it as a new turn. Legacy text handlers
	// can fall back to the label; typed queues must not recreate attachments
	// from their payload-free summary.
	// Prompt-turn interjections never land here: they are sent to the
	// agent immediately, with nothing left client-side to recall -- the
	// Sent check below keeps alt+up from "recalling" a message the agent
	// is already going to read.
	if fe.queuedMsgLabel != nil && fe.queuedMsgLabel.Message() != "" && !fe.queuedMsgLabel.Sent() {
		shown := PromptInput{Text: fe.queuedMsgLabel.Message()}
		var input PromptInput
		if queue, ok := fe.shell.(PromptQueueControl); ok {
			input = queue.RecallQueuedPrompt()
			fe.refreshQueuedPromptLabel()
		} else {
			input = fe.clearQueuedPrompt()
		}
		if !input.Empty() {
			shown = input
		} else if _, typed := fe.shell.(PromptInputHandler); typed {
			// The typed queue already drained. Its payload-free label cannot
			// reconstruct an image-bearing prompt or safely duplicate a send.
			return true
		}
		fe.cancelImagePaste()
		fe.historyIndex = -1
		fe.historySaved = ""
		fe.historyImages = nil
		fe.textInput.SetValue(shown.Text)
		fe.promptImages = shown.Images
		fe.syncPrompt()
		return true
	}
	return false
}

// handlePromptFrameKey handles editor keys that TextInput bubbled at a visual
// boundary. PromptFrame is the input's parent in the component tree.
func (fe *frontendPretty) handlePromptFrameKey(_ tuist.Context, ev uv.KeyPressEvent) bool {
	switch uv.Key(ev).String() {
	case "up":
		return fe.historyUp()
	case "down":
		return fe.historyDown()
	default:
		return false
	}
}

// handleAgentFocusShortcut handles prompt mode's numbered jumps and
// last-focused toggle. Returns whether the shortcut was consumed.
//
// Tuist requests Kitty keyboard disambiguation, so capable terminals encode
// modified digits distinctly. Nav mode's bare digits remain the fallback for
// legacy terminals and terminal shortcuts that consume Ctrl+digits.
func (fe *frontendPretty) handleAgentFocusShortcut(keyStr string) bool {
	if n, ok := agentJumpKey(keyStr); ok {
		return fe.focusAgentIndex(n)
	}
	if keyStr == agentLastKey {
		claimed, _ := fe.focusLastAgent()
		return claimed
	}
	return false
}

// agentLastKey toggles back to the previously focused agent (tmux's
// last-window, prefix+l). Prompt mode only; nav mode's roster keys are the
// bare digits and [/] (see handleNavKeyUV).
const agentLastKey = "alt+l"

// agentJumpKey maps prompt mode's ctrl+1..ctrl+9 to a 0-based roster index.
// Nav mode reaches the same jumps without the modifier.
func agentJumpKey(keyStr string) (int, bool) {
	rest, ok := strings.CutPrefix(keyStr, "ctrl+")
	if !ok || len(rest) != 1 || rest[0] < '1' || rest[0] > '9' {
		return 0, false
	}
	return int(rest[0] - '1'), true
}

// handleNavKeyUV handles key events in navigation mode.
//
//nolint:gocyclo // splitting this up doesn't feel more readable
func (fe *frontendPretty) handleNavKeyUV(ev uv.KeyPressEvent) {
	k := uv.Key(ev)
	keyStr := k.String()
	lastKey := fe.pressedKey
	fe.recordKeyPress(keyStr)
	if fe.logPager != nil {
		switch keyStr {
		case "q", "esc", "alt+esc":
			fe.closeLogPager()
		case "ctrl+c":
			if fe.shell != nil {
				fe.interruptCurrent()
			} else {
				fe.quitAction(ErrInterrupted)
			}
		case "down", "j":
			fe.logPager.ScrollBy(1)
		case "up", "k":
			fe.logPager.ScrollBy(-1)
		case "pgdown", "ctrl+f", "space":
			fe.logPager.ScrollPage(1)
		case "pgup", "ctrl+b":
			fe.logPager.ScrollPage(-1)
		case "home", "g":
			fe.logPager.ScrollToTop()
		case "end", "G":
			fe.logPager.ScrollToBottom()
		case "/":
			fe.enterLogPagerSearchMode()
		case "n":
			fe.logPager.SearchNext()
		case "N":
			fe.logPager.SearchPrev()
		}
		return
	}

	if fe.diffViewer != nil {
		fe.handleDiffViewerKey(ev, keyStr)
		return
	}

	if fe.testsMode {
		switch keyStr {
		case "q", "T", "esc", "alt+esc":
			fe.closeTestsMode()
		case "ctrl+c":
			if fe.shell != nil {
				fe.interruptCurrent()
			} else {
				fe.quitAction(ErrInterrupted)
			}
		case "left", "h":
			fe.testFocusLeft()
		case "down", "j":
			fe.goTestDown()
		case "up", "k":
			fe.goTestUp()
		case "home":
			fe.goTestStart()
		case "end", "G", "space":
			fe.goTestEnd()
		case "enter", "right", "l":
			fe.focusFocusedTestDetail()
		case "L":
			fe.openFocusedLogs()
		case "t":
			if span := fe.currentLogSpan(); span != nil {
				fe.FocusedSpan = span.ID
				fe.terminal()
			}
		}
		return
	}

	if (keyStr == approvalNavKey || keyStr == approvalJumpKey) && fe.jumpToApproval() {
		// Only claimed while an approval is pending; otherwise the key
		// falls through to the shell like any unbound one.
		return
	}

	switch keyStr {
	case "q", "ctrl+c":
		if fe.shell != nil {
			fe.interruptCurrent()
		} else {
			fe.quitAction(ErrInterrupted)
		}
	case "ctrl+\\": // SIGQUIT
		// Note: can't release terminal mid-render in tuist the way bubbletea can.
		// Just send the signal.
		sigquit()
		return
	case "E":
		fe.NoExit = !fe.NoExit
		return
	case "C":
		fe.OnlyRunning = !fe.OnlyRunning
		fe.renderVersion++
		fe.recalculateViewLocked()
		return
	case "down", "j":
		fe.goDown()
		return
	case "up", "k":
		fe.goUp()
		return
	case "left", "h":
		fe.closeOrGoOut()
		return
	case "right", "l":
		fe.openOrGoIn()
		return
	case "home":
		fe.goStart()
		return
	case "end", "G", "space":
		fe.goEnd()
		fe.recordKeyPress("end")
		return
	case "r":
		fe.goErrorOrigin()
		return
	case "esc", "alt+esc":
		if fe.searchQuery != "" {
			fe.clearSearch()
			fe.renderVersion++
			fe.recalculateViewLocked()
			return
		}
		fe.ZoomedSpan = fe.db.PrimarySpan
		fe.renderVersion++
		fe.recalculateViewLocked()
		return
	case "+", "=":
		fe.FrontendOpts.Verbosity++
		fe.renderVersion++
		fe.recalculateViewLocked()
		return
	case "-":
		fe.FrontendOpts.Verbosity--
		if fe.FrontendOpts.Verbosity < -1 {
			fe.FrontendOpts.Verbosity = -1
		}
		fe.renderVersion++
		fe.recalculateViewLocked()
		return
	case "T":
		fe.toggleTestsMode()
		return
	case diffViewerKey:
		fe.toggleDiffViewer()
		return
	case "w":
		if fe.cloudURL == "" {
			return
		}
		url := fe.cloudURL
		if fe.ZoomedSpan.IsValid() && fe.ZoomedSpan != fe.db.PrimarySpan {
			url += "?span=" + fe.ZoomedSpan.String()
		}
		if fe.FocusedSpan.IsValid() && fe.FocusedSpan != fe.db.PrimarySpan {
			url += "#" + fe.FocusedSpan.String()
		}
		go func() {
			if err := browser.OpenURL(url); err != nil {
				slog.Warn("failed to open URL",
					"url", url,
					"err", err,
					"output", fe.browserBuf.String())
			}
		}()
		return
	case "?":
		if st, ok := fe.spanTrees[fe.FocusedSpan]; ok {
			st.debugged = !st.debugged
			st.Update()
		}
		return
	case "p":
		// toggle the focused row's completed-transfer roll-up between the
		// merged summary line and individual rows (distinct from regular
		// tree expansion)
		if fe.FocusedSpan.IsValid() && fe.spanHasProgressRollup(fe.FocusedSpan) {
			if fe.progressExpanded == nil {
				fe.progressExpanded = make(map[dagui.SpanID]bool)
			}
			fe.progressExpanded[fe.FocusedSpan] = !fe.progressExpanded[fe.FocusedSpan]
			if st, ok := fe.spanTrees[fe.FocusedSpan]; ok {
				st.Update()
			}
		}
		return
	case "enter":
		fe.ZoomedSpan = fe.FocusedSpan
		fe.renderVersion++
		fe.recalculateViewLocked()
		return
	case "tab", "i":
		fe.enterInsertMode()
		return
	case "1", "2", "3", "4", "5", "6", "7", "8", "9":
		// Roster focus on bare digits. Prompt mode hides the same jump behind
		// Ctrl so the digits keep typing. Tuist requests the Kitty keyboard
		// protocol's disambiguate mode, under which Ctrl+digits arrive as
		// distinct CSI u sequences, but legacy terminals cannot represent every
		// chord and terminal shortcuts can still consume them before they reach
		// us. Nav mode is a modal context where unmodified keys are the
		// vocabulary, so it can offer the jump on a key that always arrives
		// (§5.1). The Ctrl bindings stay: this adds a universal fallback rather
		// than replacing the prompt shortcut.
		//
		// Accepted cost: nav mode is otherwise vim-flavoured (hjkl, gg, G,
		// /, n/N), and spending the digits here forecloses ever adding vim's
		// count prefixes (5j). Deliberate -- there is no motion here long
		// enough to want counting, and a switcher you can reach is worth
		// more than one you might one day want to repeat.
		if fe.navFocusAgent(int(keyStr[0] - '1')) {
			return
		}
	case "`":
		// Last-focused toggle: nav mode's alt+l, and by §5.1 the RIGHT verb
		// for the two-agent ping-pong that is the common case -- without it
		// nav mode would be strictly weaker than the prompt. tmux's own `l`
		// is taken here (nav l = expand), so: ` is free, sits next to 1, and
		// reads as "the other one". (`\` is free too, but neighbours ctrl+\'s
		// SIGQUIT -- bad company for a key you tap.)
		if fe.navFocusLastAgent() {
			return
		}
	case "[", "]":
		// Previous/next agent -- and NOT ctrl+[, the obvious pairing. Not
		// because it cannot be read: tuist turns on the Kitty keyboard
		// protocol's disambiguate mode unconditionally (tuist's
		// terminal_unix.go / terminal_windows.go), and under it esc arrives
		// as CSI 27 u while ctrl+[ arrives as CSI 91;5u -- two genuinely
		// distinct keys. The problem is that it is AMBIGUOUS: on every
		// terminal without that protocol (Terminal.app, older xterm,
		// tmux/screen, conhost) ctrl+[ is the bare 0x1B byte and decodes as
		// plain "esc", and nothing here consults tuist's HasKittyKeyboard to
		// tell the two worlds apart. It would be a real key for some users
		// and a silent Esc for the rest. And even where it works it is
		// muscle memory for Esc, so taking it would break Esc for exactly
		// the users whose terminal is good enough to let us have it.
		delta := 1
		if keyStr == "[" {
			delta = -1
		}
		if fe.cycleAgent(delta) {
			return
		}
	case "t":
		fe.terminal()
		return
	case "b":
		fe.branch()
		return
	case "e":
		fe.editPrompt()
		return
	case "L":
		fe.openFocusedLogs()
		return
	case "/":
		fe.enterSearchMode()
		return
	case "n":
		if fe.searchQuery != "" {
			fe.searchNext()
			return
		}
	case "N":
		if fe.searchQuery != "" {
			fe.searchPrev()
			return
		}
	default:
		if fe.shell != nil {
			inputVal := ""
			if fe.textInput != nil {
				inputVal = fe.textInput.Value()
			}
			if work := fe.shell.ReactToInput(fe.shellCtx, ev, inputVal, false); work != nil {
				fe.runShellAsync(work)
				return
			}
		}
	}

	switch lastKey { //nolint:gocritic
	case "g":
		switch keyStr { //nolint:gocritic
		case "g":
			fe.goStart()
			fe.recordKeyPress("home")
			return
		}
	}
}

// ---------- editline input completion ---------------------------------------

// handleInputComplete is called when the editline signals that input is
// complete (user pressed Enter on a complete line). Its return value tells the
// input widget whether submission was accepted and the draft may be cleared.
func (fe *frontendPretty) handleInputComplete() bool {
	// TextInput.OnSubmit is only reached through Tuist's focused input routing.
	// reset prompt error state
	if err := fe.validatePromptInput(); err != nil {
		fe.setPromptError(err)
		return false
	}
	fe.clearPromptError()

	value := fe.textInput.Value()
	input := PromptInput{Text: value, Images: fe.promptImages}.Clone()
	if validator, ok := fe.shell.(interface{ ValidatePrompt(PromptInput) error }); ok {
		if err := validator.ValidatePrompt(input); err != nil {
			fe.setPromptError(err)
			return false
		}
	}
	if preparer, ok := fe.shell.(PromptPreparer); ok {
		input = preparer.PreparePrompt(input)
	}
	fe.promptImages = nil
	fe.historyImages = nil
	// Add to history (encoded with mode prefix for round-trip fidelity)
	if value != "" {
		encoded := value
		if fe.shell != nil {
			encoded = fe.shell.EncodeHistory(value)
		}
		fe.inputHistory = append(fe.inputHistory, encoded)
	}
	fe.historyIndex = -1
	fe.promptFg = termenv.ANSIYellow
	fe.syncPrompt()

	// reset now that we've accepted input
	fe.textInput.SetValue("")

	// Route the message. WHO gets it is the handler's business -- the focused
	// conversation -- and never an inference from what happens to be running:
	// with a roster, the busy agent and the focused agent are routinely
	// different agents (§5.1). The target's own in-flight turn absorbs the
	// message if it has one (the engine records it immediately and its reply
	// arrives within that turn, so nothing stays pending client-side).
	if fe.submitPromptToTarget(input) {
		// Absorbed mid-turn: the engine holds it until the agent's next step
		// boundary, so show it queued above the prompt until that boundary
		// lands -- without the hint, the submit looks like the input ate it.
		fe.setInterjectHint(input.Summary())
		return true
	}
	// Otherwise it opens a new turn -- unless the handler's one interpreter is
	// busy with a shell command or a /command, which can't absorb input, so
	// the message is queued and replayed when that turn finishes (see
	// handleShellDone).
	if fe.serialRunning {
		_, textQueue := fe.shell.(interface{ QueueMessage(string) })
		_, promptQueue := fe.shell.(PromptInputHandler)
		if textQueue || promptQueue {
			fe.setQueuedPrompt(input)
			return true
		}
	}

	fe.startPromptHandle(input)
	return true
}

// submitPromptToTarget offers the message to the focused conversation's in-flight
// turn, reporting whether it was absorbed.
func (fe *frontendPretty) submitPromptToTarget(input PromptInput) bool {
	if handler, ok := fe.shell.(PromptInputHandler); ok {
		return handler.SubmitPromptToTarget(input)
	}
	if fe.shell == nil || len(input.Images) > 0 {
		return false
	}
	sub, ok := fe.shell.(interface{ SubmitToTarget(string) bool })
	return ok && sub.SubmitToTarget(input.Text)
}

// interruptCurrent is Ctrl-C. A serial turn (a shell command or a /command)
// is cancelled client-side, since that turn IS the client. Otherwise the
// FOCUSED agent's runtime is interrupted server-side -- explicitly, by
// address, rather than by re-pointing a cancel at whichever turn happens to
// hold the handler: an agent that is running but is not the one blocking the
// client would otherwise be unreachable, and the agent the user is looking at
// is the only one Ctrl-C may touch (§5.1).
func (fe *frontendPretty) interruptCurrent() {
	// Ctrl-C abandons anything waiting behind the interrupted work. Clear both
	// the client-side serial queue and the sent interject hint; the engine's
	// interrupt drops its still-unconsumed mailbox entries in parallel.
	fe.clearQueuedMessage()
	if !fe.serialRunning && fe.shell != nil {
		if it, ok := fe.shell.(interface{ InterruptTarget() bool }); ok && it.InterruptTarget() {
			return
		}
	}
	if fe.shellInterrupt != nil {
		fe.shellInterrupt(errors.New("interrupted"))
	}
}

// setQueuedMessage stores a message on the shell handler to be run as a new
// turn once the current (non-prompt) one finishes, and shows the pending
// indicator above the prompt.
func (fe *frontendPretty) setQueuedMessage(msg string) {
	fe.setQueuedPrompt(PromptInput{Text: msg})
}

func (fe *frontendPretty) setQueuedPrompt(input PromptInput) {
	if handler, ok := fe.shell.(PromptInputHandler); ok {
		handler.QueuePrompt(input)
	} else if qh, ok := fe.shell.(interface{ QueueMessage(string) }); ok {
		qh.QueueMessage(input.Text)
	}
	if fe.queuedMsgLabel != nil {
		if queue, ok := fe.shell.(PromptQueueControl); ok {
			fe.queuedMsgLabel.SetMessage(queue.QueuedPromptSummary())
		} else {
			fe.queuedMsgLabel.SetMessage(input.Summary())
		}
	}
}

// clearQueuedMessage removes the queued message from the shell handler and
// the indicator. Used by callers that discard the queue.
func (fe *frontendPretty) clearQueuedMessage() {
	if queue, ok := fe.shell.(PromptQueueControl); ok {
		queue.ClearQueuedPrompts()
		if fe.queuedMsgLabel != nil {
			fe.queuedMsgLabel.SetMessage("")
		}
		return
	}
	fe.clearQueuedPrompt()
}

func (fe *frontendPretty) clearQueuedPrompt() PromptInput {
	var input PromptInput
	if handler, ok := fe.shell.(PromptInputHandler); ok {
		input = handler.DequeuePrompt()
	} else if qh, ok := fe.shell.(interface{ DequeueMessage() string }); ok {
		input.Text = qh.DequeueMessage()
	}
	fe.refreshQueuedPromptLabel()
	return input
}

func (fe *frontendPretty) refreshQueuedPromptLabel() {
	if fe.queuedMsgLabel == nil {
		return
	}
	if queue, ok := fe.shell.(PromptQueueControl); ok {
		fe.queuedMsgLabel.SetMessage(queue.QueuedPromptSummary())
	} else {
		fe.queuedMsgLabel.SetMessage("")
	}
}

// startPromptHandle runs a shell turn for input in the background. It is used
// both for freshly submitted input and to drain a message that was queued
// after the previous turn's prompt loop finished consuming interjects.
//
// A SERIAL turn -- a shell command or a prompt-mode /command -- occupies the
// handler's single mvdan/sh interpreter, so those are still serialized behind
// shellLock. A prompt turn is not: it runs server-side in its own agent
// runtime, and holding the lock would mean an agent that is running blocks
// every other agent from being spoken to.
func (fe *frontendPretty) startPromptHandle(input PromptInput) {
	if fe.shell == nil {
		return
	}
	serial := true
	if sh, ok := fe.shell.(interface{ SerialPrompt(PromptInput) bool }); ok {
		serial = sh.SerialPrompt(input)
	} else if sh, ok := fe.shell.(interface{ Serial(string) bool }); ok {
		serial = sh.Serial(input.Text)
	}
	ctx, cancel := context.WithCancelCause(fe.shellCtx)
	fe.shellInterrupt = cancel
	fe.turnsRunning++
	if serial {
		fe.serialRunning = true
	}

	// A prompt submission may resume following new output, but a queued turn
	// starting after the user moved elsewhere must not retarget navigation.
	if fe.inputFocused() {
		fe.goEnd()
	}

	go func() {
		if serial {
			fe.shellLock.Lock()
			defer fe.shellLock.Unlock()
		}
		var err error
		if handler, ok := fe.shell.(PromptInputHandler); ok {
			err = handler.HandlePrompt(ctx, input)
		} else if len(input.Images) > 0 {
			err = fmt.Errorf("this prompt does not support image attachments")
		} else {
			err = fe.shell.Handle(ctx, input.Text)
		}
		fe.dispatch(func() {
			fe.handleShellDone(err, serial)
			fe.Update()
		})
	}()
}

func (fe *frontendPretty) handleShellDone(err error, serial bool) {
	fe.promptErr = err
	if fe.promptErrLabel != nil {
		fe.promptErrLabel.SetError(err)
	}
	if err == nil {
		fe.promptFg = termenv.ANSIGreen
	} else {
		fe.promptFg = termenv.ANSIRed
	}
	fe.syncPrompt()
	if fe.turnsRunning > 0 {
		fe.turnsRunning--
	}
	if serial {
		fe.serialRunning = false
	}

	// The turn is done: if a message was queued behind it (submitted while a
	// serial turn ran), run it now as a new turn so it is not left stale.
	if !fe.serialRunning {
		if queued := fe.clearQueuedPrompt(); !queued.Empty() {
			fe.startPromptHandle(queued)
		}
	}
}

// ---------- mode switching --------------------------------------------------

func (fe *frontendPretty) enterNavMode() {
	fe.focusNavigationTarget()
	fe.refreshKeymap()
}

func (fe *frontendPretty) enterSearchMode() {
	if fe.searchInput != nil {
		return
	}
	fe.searchInput = tuist.NewTextInput("")
	fe.searchInput.Prompt = "/"
	fe.searchInput.OnSubmit = func(ctx tuist.Context, value string) bool {
		fe.confirmSearch(value)
		return true
	}
	fe.searchInput.KeyInterceptor = fe.interceptSearchKey

	// Insert before keymapBar and temporarily own focus.
	fe.tui.RemoveChild(fe.keymapBar)
	fe.tui.AddChild(fe.searchInput)
	fe.tui.AddChild(fe.keymapBar)
	fe.searchFocus = fe.tui.PushFocus(fe.searchInput)
	fe.syncHardwareCursor()
	fe.refreshKeymap()
}

func (fe *frontendPretty) exitSearchMode() {
	if fe.searchInput == nil {
		return
	}
	fe.searchFocus.Restore()
	fe.tui.RemoveChild(fe.searchInput)
	fe.searchInput = nil
	fe.searchFocus = nil
	// Search may have opened over an approval that has since gone away.
	fe.repairFocus()
	fe.syncHardwareCursor()
	fe.refreshKeymap()
}

func (fe *frontendPretty) confirmSearch(query string) {
	fe.exitSearchMode()
	query = strings.TrimSpace(query)
	if query == "" {
		fe.clearSearch()
		return
	}
	fe.searchQuery = query
	fe.searchIdx = -1
	fe.searchFoldedMore, fe.searchFoldedLost = fe.readFoldedMatchesLocked(query)
	fe.startLogSearch(query)
	// Push query to all vterms (triggers midterm Search), read results,
	// navigate to first match, then update highlights + dirty trees.
	fe.syncVtermSearchHighlights()
	fe.buildSearchMatches()
	fe.searchFirstForward()
	fe.dirtySearchTrees()
	fe.Update()
}

func (fe *frontendPretty) interceptSearchKey(_ tuist.Context, ev uv.KeyPressEvent) bool {
	k := uv.Key(ev)
	keyStr := k.String()
	if isEscapeKey(keyStr) {
		fe.exitSearchMode()
		fe.Update()
		return true
	}
	return false
}

func (fe *frontendPretty) enterInsertMode() {
	if fe.textInput != nil {
		// Leaving for the prompt leaves any approval the cursor was on.
		for _, a := range fe.approvals {
			if a.armed {
				fe.leaveApproval(a)
			}
		}
		fe.syncPrompt()
		fe.tui.SetFocus(fe.textInput)
		fe.syncHardwareCursor()
		fe.refreshKeymap()
	}
}

// editablePrompt reports whether span is a user prompt row of the focused
// agent whose LLM recipe can be traced back to an addressable withPrompt call.
// Only prompt rows qualify: `e` is a bare, unconfirmed key that rewinds the
// conversation, and accepting reply or tool rows too meant that a stray
// keypress with the newest reply focused — where focus usually rests —
// silently threw away the whole turn.
func (fe *frontendPretty) editablePrompt(span *dagui.Span) bool {
	promptCall := fe.promptEditCall(span)
	return promptCall != nil && promptCall.ReceiverDigest != ""
}

// promptEditCall locates the withPrompt call represented by span. It stays
// payload-only so the key-help hot path does not rebuild and encode a full ID on
// every render; promptEditTarget pays for that only after e is pressed.
func (fe *frontendPretty) promptEditCall(span *dagui.Span) *callpbv1.Call {
	if !fe.promptEditCandidate(span) {
		return nil
	}
	promptCall := fe.db.LLMMessageCall(span)
	if promptCall == nil || promptCall.Field != "withPrompt" {
		// withContent (images) cannot round-trip through the text editor.
		return nil
	}
	return promptCall
}

// promptEditCandidate reports whether span is a prompt the user submitted to
// the focused agent, which e may edit once its call is known.
func (fe *frontendPretty) promptEditCandidate(span *dagui.Span) bool {
	if fe.shell == nil || fe.serialRunning || span == nil || !fe.spanBelongsToFocusedAgent(span) {
		return false
	}
	// Not a prompt the user submitted: a reply, a tool call, the system
	// prompt, or an engine event (a rewind marker included).
	return span.LLMRole == telemetry.LLMRoleUser && !span.Internal && !span.LLMEventOriginMessage()
}

// promptEditTarget returns the originating submitted prompt and the encoded LLM
// state just before it. Message spans carry the post-withPrompt digest. For the
// uncommon case where several messages drained at one step boundary and share
// that final digest, explicitly selected user rows are mapped by StartTime onto
// the consecutive withPrompt receiver chain.
func (fe *frontendPretty) promptEditTarget(span *dagui.Span) (string, string, bool) {
	promptCall := fe.promptEditCall(span)
	if promptCall == nil || promptCall.ReceiverDigest == "" {
		return "", "", false
	}
	encoded, err := encodedIDForCallDigest(fe.db, promptCall.ReceiverDigest)
	if err != nil {
		return "", "", false
	}
	return dagui.LLMMessageText(promptCall), encoded, true
}

func nearestAgent(span *dagui.Span) *dagui.Span {
	for cur := span; cur != nil; cur = cur.ParentSpan {
		if cur.Agent {
			return cur
		}
	}
	return nil
}

// spanBelongsToFocusedAgent prevents a nested worker's surfaced message from
// rewinding the chief merely because it appears in the chief's tree. Traces
// predating agent spans remain editable: without an owning ancestor there is no
// contrary routing evidence.
func (fe *frontendPretty) spanBelongsToFocusedAgent(span *dagui.Span) bool {
	owner := nearestAgent(span)
	if owner == nil {
		return true
	}
	focused := fe.focusedAgentID()
	return focused != "" && owner.AgentID == focused
}

// editPrompt implements rewind, reword, resume. Rewind runs off the UI thread
// because it may interrupt an in-flight engine step. Only after that succeeds do
// we expose the old text in insert mode; submitting it then continues the same
// agent from the pre-message state selected above.
func (fe *frontendPretty) editPrompt() {
	if !fe.FocusedSpan.IsValid() || fe.shell == nil {
		return
	}
	focused := fe.db.Spans.Map[fe.FocusedSpan]
	prompt, encoded, ok := fe.promptEditTarget(focused)
	if !ok {
		if fe.promptEditCandidate(focused) && fe.callHistoryMissing(focused) {
			// A partly loaded trace may lack the prompt's payloads: fetch
			// them, then try again from the same row.
			_, known := fe.unplacedRewindDigests()
			fe.requestCalls([]string{dagui.LLMCallCarrier(focused).LLMCallDigest}, known, fe.retryOnSpan(focused.ID, "edit", fe.editPrompt, func() error {
				if _, _, ok := fe.promptEditTarget(fe.db.Spans.Map[focused.ID]); !ok {
					return errors.New("the prompt's call history is incomplete")
				}
				return nil
			}))
		}
		return
	}
	work := fe.shell.EditFromID(fe.shellCtx, encoded)
	if work == nil {
		return
	}
	fe.clearQueuedMessage()
	fe.runRewind(work, prompt, true)
}

// runRewind runs a rewind (inline edit, or a branch) off the UI thread — it
// may interrupt an in-flight engine step — and, once it holds, enters insert
// mode at the bottom with prompt loaded for rewording: always for an inline
// edit (replace), only into an empty input for a branch, so a draft the user
// was typing is never clobbered. An empty prompt (a branch from a reply)
// loads nothing. Nothing is submitted: the user decides what runs next.
func (fe *frontendPretty) runRewind(work func() error, prompt string, replace bool) {
	go func() {
		if err := work(); err != nil {
			slog.Error("failed to rewind the conversation", "error", err)
			fe.dispatch(func() {
				fe.setPromptError(err)
				fe.promptFg = termenv.ANSIRed
				fe.syncPrompt()
				fe.Update()
			})
			return
		}
		fe.dispatch(func() {
			fe.clearPromptError()
			if prompt != "" && (replace || fe.textInput.Value() == "") {
				fe.textInput.SetValue(prompt)
			}
			fe.goEnd()
			fe.enterInsertMode()
			fe.syncPrompt()
			fe.Update()
		})
	}()
}

// branchTarget is where `b` takes the conversation: the encoded LLM state to
// rewind to and, for a branch from a message, that message's text to load
// back into the input.
type branchTarget struct {
	encodedID  string
	prompt     string
	fromPrompt bool
}

// branchTargetFor resolves the branch target for a transcript row (see
// dagui.DB.LLMBranchDigest): just before a message (any user-role row, the
// user's own or another agent's), or just after a reply and its tool results.
func (fe *frontendPretty) branchTargetFor(span *dagui.Span) (branchTarget, error) {
	digest, err := fe.db.LLMBranchDigest(span)
	if err != nil {
		return branchTarget{}, err
	}
	encoded, err := encodedIDForCallDigest(fe.db, digest)
	if err != nil {
		return branchTarget{}, err
	}
	target := branchTarget{encodedID: encoded}
	if carrier := dagui.LLMCallCarrier(span); carrier != nil && carrier.LLMRole == telemetry.LLMRoleUser {
		target.fromPrompt = true
		target.prompt = dagui.LLMMessageText(fe.db.LLMMessageCall(carrier))
	}
	return target, nil
}

// branch prompts the user for a summarization choice, then branches the LLM
// conversation from the focused row, the way Pi's /tree and Claude Code's
// /rewind do: from a message, back to just before it with its text returned
// to an empty input; from a reply, to just after it. No turn is started.
// Available in nav mode when the focused span (or an ancestor) carries an
// LLMCallDigest.
func (fe *frontendPretty) branch() {
	if !fe.FocusedSpan.IsValid() || fe.shell == nil {
		return
	}
	focused := fe.db.Spans.Map[fe.FocusedSpan]
	if focused == nil || spanLLMCallDigest(focused) == "" {
		return
	}

	target, err := fe.branchTargetFor(focused)
	if err != nil {
		// A partly loaded trace may lack the payloads: fetch them, then try
		// again from the same row.
		digests, known := fe.messageCallDigests(focused)
		if fe.requestCalls(digests, known, fe.retryOnSpan(focused.ID, "branch", fe.branch, func() error {
			_, err := fe.branchTargetFor(fe.db.Spans.Map[focused.ID])
			return err
		})) {
			return
		}
		slog.Warn("could not resolve the LLM state to branch to", "digest", focused.LLMCallDigest, "err", err)
		return
	}

	// Offer a summary choice: no summary, summarize, or summarize with a
	// custom prompt.
	const (
		choiceNoSummary    = "No summary"
		choiceSummarize    = "Summarize"
		choiceCustomPrompt = "Summarize with custom prompt"
	)
	var choice string
	fe.handlePromptForm(
		NewForm(
			huh.NewGroup(
				huh.NewSelect[string]().
					Title("Branch from this point").
					Options(
						huh.NewOption(choiceNoSummary, choiceNoSummary),
						huh.NewOption(choiceSummarize, choiceSummarize),
						huh.NewOption(choiceCustomPrompt, choiceCustomPrompt),
					).
					Value(&choice),
			),
		),
		func(f *huh.Form) {
			if f.State == huh.StateAborted || choice == "" {
				return
			}
			switch choice {
			case choiceCustomPrompt:
				// Follow up with a form for the custom prompt.
				var customPrompt string
				fe.handlePromptForm(
					NewForm(
						huh.NewGroup(
							huh.NewText().
								Title("Custom summarization instructions").
								Value(&customPrompt),
						),
					),
					func(f *huh.Form) {
						if f.State == huh.StateAborted {
							return
						}
						fe.doBranch(target, BranchSummary{
							Summarize:    true,
							CustomPrompt: customPrompt,
						})
					},
				)
			case choiceSummarize:
				fe.doBranch(target, BranchSummary{Summarize: true})
			default:
				fe.doBranch(target, BranchSummary{})
			}
		},
	)
	fe.Update()
}

// doBranch performs the branch asynchronously. A plain branch from a message
// IS the inline-edit rewind (EditFromID): back to just before the message,
// its text returned to the input. Everything else — a summary to attach, or
// a branch from a reply — goes through BranchFromID. Either way the input is
// filled (if empty) only for a branch from a message, and no turn starts.
func (fe *frontendPretty) doBranch(target branchTarget, summary BranchSummary) {
	var work func() error
	if target.fromPrompt && !summary.Summarize {
		work = fe.shell.EditFromID(fe.shellCtx, target.encodedID)
	} else {
		work = fe.shell.BranchFromID(fe.shellCtx, target.encodedID, summary)
	}
	if work == nil {
		return
	}
	fe.runRewind(work, target.prompt, false)
}

func (fe *frontendPretty) terminal() {
	if !fe.FocusedSpan.IsValid() {
		return
	}
	focused := fe.db.Spans.Map[fe.FocusedSpan]
	if focused == nil {
		return
	}

	callback := fe.terminalCallback(focused)
	if callback != nil {
		if _, err := focused.CallID(); err != nil {
			// A partly loaded trace may lack the call's recipe: fetch it,
			// then try again from the same row.
			if fe.requestCalls([]string{focused.CallDigest}, nil, fe.retryOnSpan(focused.ID, "open a terminal", fe.terminal, func() error {
				span := fe.db.Spans.Map[focused.ID]
				if span == nil {
					return errors.New("the span is gone")
				}
				_, err := span.CallID()
				return err
			})) {
				return
			}
		}
		go func() {
			err := callback()
			if err != nil {
				slog.Error("failed to open terminal for span", err)
			}
		}()
	}
}

// SetEngineGate makes work the frontend starts against the engine on its own,
// such as a span's terminal, go through gate: it returns the client to use,
// reconnecting a session the command closed while idle, and keeps the session
// open until the returned release is called.
func (fe *frontendPretty) SetEngineGate(gate func(context.Context) (*dagger.Client, func(), error)) {
	fe.dispatch(func() {
		fe.engineGate = gate
	})
}

// engineClient returns the client to start engine work with and the func to
// call once it ends.
func (fe *frontendPretty) engineClient(ctx context.Context, dag *dagger.Client, gate func(context.Context) (*dagger.Client, func(), error)) (*dagger.Client, func(), error) {
	if gate == nil {
		return dag, func() {}, nil
	}
	return gate(ctx)
}

func (fe *frontendPretty) terminalCallback(span *dagui.Span) func() error {
	dag, gate := fe.dag, fe.engineGate
	if dag == nil && gate == nil {
		// we haven't got a dag client, so can't open a terminal
		return nil
	}
	terminal := func(open func(*dagger.Client) error) error {
		dag, release, err := fe.engineClient(fe.runCtx, dag, gate)
		if err != nil {
			return err
		}
		defer release()
		return open(dag)
	}

	// NOTE: this func is in the hot-path, so just use the call info to
	// determine if we can create a callback - the actual callback can do the
	// expensive id reconstruction
	call := span.Call()
	if call == nil {
		return nil
	}

	switch call.Type.NamedType {
	case "Container":
		if span.IsRunning() {
			break
		}
		return func() error {
			id, err := loadIDFromSpan(span)
			if err != nil {
				return err
			}
			return terminal(func(dag *dagger.Client) error {
				_, err := core.Ref[*core.Container](core.NewQuery(dag), core.ID(id)).Terminal().Sync(fe.runCtx)
				return err
			})
		}
	case "Directory":
		if span.IsRunning() {
			break
		}
		return func() error {
			id, err := loadIDFromSpan(span)
			if err != nil {
				return err
			}
			return terminal(func(dag *dagger.Client) error {
				_, err := core.Ref[*core.Directory](core.NewQuery(dag), core.ID(id)).Terminal().Sync(fe.runCtx)
				return err
			})
		}
	case "Service":
		return func() error {
			id, err := loadIDFromSpan(span)
			if err != nil {
				return err
			}
			return terminal(func(dag *dagger.Client) error {
				_, err := core.Ref[*core.Service](core.NewQuery(dag), core.ID(id)).Terminal().Sync(fe.runCtx)
				return err
			})
		}
	}

	return nil
}

// spanLLMCallDigest returns the LLMCallDigest for the given span, walking up
// the parent chain if the span itself doesn't have one. This allows branching
// from tool result spans, tool execution spans, and other children of LLM
// conversation spans.
func spanLLMCallDigest(span *dagui.Span) string {
	for s := span; s != nil; s = s.ParentSpan {
		if s.LLMCallDigest != "" {
			return s.LLMCallDigest
		}
	}
	return ""
}

// encodedIDForCallDigest rebuilds the ID of the dagql call with the given
// digest from the call payloads this client has ingested, and encodes it.
//
// This is the one proven digest→handle path, shared by branch-from-message
// (which finds an LLM.withPrompt/withResponse call), roster addressing (which
// finds the pinned agent(handle:, name:) lookup a loop span advertises) and
// resume (which finds an agent's committed conversation). It fails loudly
// when a frame's payload never reached this client -- DB.CallIDForDigest
// names the frame that referenced it -- which is the read-only signal a
// caller must surface rather than treat as a working handle.
//
// It resolves through the payloads rather than by scanning for a span that
// carries the digest, because a payload can reach a client with no span at
// all: span emission dedupes per session by call digest, while the closure
// still rides the log channel.
func encodedIDForCallDigest(db *dagui.DB, digest string) (string, error) {
	if db == nil {
		return "", fmt.Errorf("no trace to rebuild from")
	}
	id, err := db.CallIDForDigest(digest)
	if err != nil {
		return "", err
	}
	return id.Encode()
}

// WaitForEventLoop is an application barrier, rather than an exporter flush. The
// marker uses the same ordered dispatch queue as spans, logs, and metrics; when
// it runs their DB mutations are visible to subsequent restore-plan reads.
func (fe *frontendPretty) WaitForEventLoop(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	done := make(chan struct{})
	fe.dispatch(func() { close(done) })
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (fe *frontendPretty) AgentControl() (agents []agentcontrol.Agent, subscriptions []agentcontrol.Subscription, err error) {
	done := make(chan struct{})
	fe.dispatch(func() {
		defer close(done)
		agents, subscriptions, err = fe.db.AgentControl()
	})
	<-done
	return
}

// SetSessionParked notes whether the CLI closed an engine session while idle
// and has yet to replace it (dagui.DB.SetSessionParked).
func (fe *frontendPretty) SetSessionParked(sessionID string, parked bool) {
	fe.dispatch(func() {
		fe.db.SetSessionParked(sessionID, parked)
		fe.updateAgentRoster()
		fe.Update()
	})
}

// HasRunningService reports whether a service of the live trace is still
// running (dagui.DB.HasRunningService), read on the event loop.
func (fe *frontendPretty) HasRunningService() bool {
	var running bool
	done := make(chan struct{})
	fe.dispatch(func() {
		defer close(done)
		running = fe.db.HasRunningService()
	})
	<-done
	return running
}

// AgentRestorePlan projects the imported trace's agents into a restore plan
// (AgentRestorer, design §5.1's "Reading the DB back").
//
// It runs on the event loop and blocks for the result, like every other DB
// read a run-goroutine caller makes: `dagger agent -r` calls this
// immediately after a fetch whose exports are still being dispatched onto
// this same goroutine, and RestorePlan walks every span in the DB.
func (fe *frontendPretty) AgentRestorePlan() []dagui.AgentRestore {
	var plan []dagui.AgentRestore
	done := make(chan struct{})
	fe.dispatch(func() {
		defer close(done)
		plan = fe.db.RestorePlan()
	})
	<-done
	return plan
}

// EncodedIDForCallDigest rebuilds and encodes the ID of the call with the
// given digest, on the event loop for the same reason AgentRestorePlan is.
//
// This is the one proven digest->handle path (see encodedIDForCallDigest);
// exposing it on the frontend rather than exporting the package-level
// function is what keeps that read under the DB's owner.
func (fe *frontendPretty) EncodedIDForCallDigest(digest string) (string, error) {
	var (
		encoded string
		err     error
	)
	done := make(chan struct{})
	fe.dispatch(func() {
		defer close(done)
		encoded, err = encodedIDForCallDigest(fe.db, digest)
	})
	<-done
	return encoded, err
}

func loadIDFromSpan(span *dagui.Span) (string, error) {
	callID, err := span.CallID()
	if err != nil {
		return "", err
	}
	id, err := callID.Encode()
	if err != nil {
		return "", err
	}
	return id, nil
}

// saveHistory persists the in-memory history to disk.
func (fe *frontendPretty) saveHistory() {
	if len(fe.inputHistory) == 0 {
		return
	}
	if err := os.MkdirAll(filepath.Dir(historyFile), 0755); err != nil {
		slog.Error("failed to create history directory", "err", err)
		return
	}
	if err := history.SaveHistory(fe.inputHistory, historyFile); err != nil {
		slog.Error("failed to save history", "err", err)
	}
}

// historyUp navigates to the previous history entry. Returns true if handled.
func (fe *frontendPretty) historyUp() bool {
	if len(fe.inputHistory) == 0 {
		return false
	}
	if fe.historyIndex == -1 {
		// Start browsing: save current input and mode
		fe.historySaved = fe.textInput.Value()
		fe.historyImages = PromptInput{Images: fe.promptImages}.Clone().Images
		if fe.shell != nil {
			fe.shell.SaveBeforeHistory()
		}
		fe.historyIndex = len(fe.inputHistory) - 1
	} else if fe.historyIndex > 0 {
		fe.historyIndex--
	} else {
		return true // at oldest entry
	}
	fe.setHistoryEntry(fe.historyIndex)
	return true
}

// historyDown navigates to the next history entry. Returns true if handled.
func (fe *frontendPretty) historyDown() bool {
	if fe.historyIndex == -1 {
		return false // not browsing history
	}
	if fe.historyIndex < len(fe.inputHistory)-1 {
		fe.historyIndex++
		fe.setHistoryEntry(fe.historyIndex)
	} else {
		// Restore saved input and mode
		fe.historyIndex = -1
		fe.textInput.SetValue(fe.historySaved)
		fe.cancelImagePaste()
		fe.promptImages = fe.historyImages
		fe.historyImages = nil
		if fe.shell != nil {
			fe.shell.RestoreAfterHistory()
		}
		fe.syncPrompt()
	}
	return true
}

// setHistoryEntry decodes the history entry at idx and sets it as the
// TextInput value. If the shell handler is available, DecodeHistory is
// used to strip mode prefixes.
func (fe *frontendPretty) setHistoryEntry(idx int) {
	fe.cancelImagePaste()
	fe.promptImages = nil // persisted command history contains text only
	entry := fe.inputHistory[idx]
	if fe.shell != nil {
		entry = fe.shell.DecodeHistory(entry)
	}
	fe.textInput.SetValue(entry)
	fe.syncPrompt()
}

func (fe *frontendPretty) initTextInput() {
	fe.textInput = tuist.NewTextInput("")
	fe.textInput.OnSubmit = func(ctx tuist.Context, value string) bool {
		if err := fe.validatePromptInput(); err != nil {
			fe.setPromptError(err)
			return false
		}
		// Check if the shell considers this a complete command.
		// If not, insert a newline for multiline editing.
		if fe.shell != nil && !fe.shell.IsComplete(value) {
			// Insert a newline at cursor for multiline editing.
			fe.textInput.InsertRune('\n')
			return false // don't clear
		}
		return fe.handleInputComplete()
	}
}

// syncPrompt refreshes the text input prompt from the shell handler.
// If the handler returns an async init function (e.g. for LLM setup),
// it is run in a background goroutine that refreshes the prompt on
// completion.
func (fe *frontendPretty) syncPrompt() {
	if fe.shell != nil && fe.textInput != nil {
		promptOut := NewOutput(io.Discard, termenv.WithProfile(fe.profile))
		// Use the shell span's context, not the frontend run loop's, so that a
		// lazy LLM session init (which allocates the long-lived "LLM plumbing"
		// span) parents under the shell trace instead of starting an orphaned
		// root trace. fe.runCtx is an ancestor of the whole render loop and
		// carries no shell/command span. Matches ReactToInput's use of shellCtx.
		ctx := fe.shellCtx
		if ctx == nil {
			ctx = fe.runCtx
		}
		prompt, init := fe.shell.Prompt(ctx, promptOut, fe.promptFg)
		fe.textInput.Prompt = prompt
		fe.textInput.Update()
		// Shade and indent the input when the handler reports LLM prompt mode,
		// matching a submitted user message in scrollback (styleLLMMessageView).
		// Handlers that don't distinguish modes (plain shell) leave it bare.
		if fe.promptFrame != nil {
			previousHeight := fe.promptFrame.ChromeHeight()
			wasEnabled := fe.promptFrame.enabled
			promptMode := false
			if pm, ok := fe.shell.(interface{ PromptMode() bool }); ok {
				promptMode = pm.PromptMode()
			}
			fe.promptFrame.SetEnabled(promptMode)
			if promptMode != wasEnabled && fe.statusLine != nil {
				fe.statusLine.Update() // the focused agent tab is shaded only in prompt mode
			}
			if fe.activeForm != nil {
				fe.activeForm.trailer.Update() // depends on the frame's mode
			}
			fe.promptFrame.SetAttachments(fe.promptImages, fe.imagePasting)
			if fe.promptFrame.ChromeHeight() != previousHeight {
				fe.Update() // attachment rows change the transcript's height budget
			}
		}
		fe.refreshKeymap()
		if init != nil {
			fe.runShellAsync(init)
		}
	}
}

// runShellAsync runs a shell handler function in a background goroutine,
// then dispatches a prompt refresh + re-render back to the UI thread.
func (fe *frontendPretty) runShellAsync(work func()) {
	go func() {
		work()
		fe.dispatch(func() {
			fe.syncPrompt()
			fe.Update()
		})
	}()
}

func (fe *frontendPretty) quitAction(interruptErr error) {
	if fe.cleanup != nil {
		cleanup := fe.cleanup
		fe.cleanup = nil // prevent double cleanup
		go func() {
			cleanup()
			fe.dispatch(func() {
				fe.quitting = true
				fe.doQuit()
			})
		}()
	} else if fe.interrupted {
		slog.Warn("exiting immediately")
		fe.quitting = true
		if fe.OnInterrupt != nil && !errors.Is(interruptErr, ErrShellExited) {
			// tell the engine to kill what is still stopping before we go
			go func() {
				fe.OnInterrupt()
				fe.dispatch(fe.doQuit)
			}()
			return
		}
		fe.doQuit()
	} else {
		// Ctrl+D on an empty prompt is an ordinary exit, not an interrupt:
		// tearing the session down is the expected outcome, so don't warn
		// about it. A second press still exits immediately.
		fe.interrupted = true
		if errors.Is(interruptErr, ErrShellExited) || fe.OnInterrupt == nil {
			if !errors.Is(interruptErr, ErrShellExited) {
				slog.Warn("canceling... (press again to exit immediately)")
			}
			fe.interrupt(interruptErr)
			return
		}
		slog.Warn("canceling... (press again to exit immediately)")
		// Tell the engine to stop the run's work gracefully before cancelling
		// it, so the execs the cancellation leaves get SIGTERM, not SIGKILL.
		go func() {
			fe.OnInterrupt()
			fe.interrupt(interruptErr)
		}()
	}
}

func (fe *frontendPretty) goStart() {
	fe.autoFocus = false
	if len(fe.rows.Order) > 0 {
		fe.manualFocus(fe.rows.Order[0])
	}
}

func (fe *frontendPretty) goEnd() {
	fe.autoFocus = true
	if len(fe.rows.Order) > 0 {
		fe.manualFocus(fe.rows.Order[len(fe.rows.Order)-1])
	}
}

func (fe *frontendPretty) goUp() {
	fe.autoFocus = false
	if fe.stepApproval(-1) {
		return
	}
	newIdx := fe.focusedIndex() - 1
	if newIdx < 0 || newIdx >= len(fe.rows.Order) {
		return
	}
	fe.manualFocus(fe.rows.Order[newIdx])
}

func (fe *frontendPretty) goDown() {
	fe.autoFocus = false
	if fe.stepApproval(1) {
		return
	}
	newIdx := fe.focusedIndex() + 1
	if newIdx >= len(fe.rows.Order) {
		// at bottom
		return
	}
	fe.manualFocus(fe.rows.Order[newIdx])
}

func (fe *frontendPretty) goOut() {
	fe.autoFocus = false
	focused := fe.rows.BySpan[fe.FocusedSpan]
	if focused == nil {
		return
	}
	fe.manualFocus(focused.Parent)
}

func (fe *frontendPretty) goIn() {
	fe.autoFocus = false
	curIdx := fe.focusedIndex()
	newIdx := curIdx + 1
	if curIdx < 0 || newIdx >= len(fe.rows.Order) {
		// at bottom
		return
	}
	cur := fe.rows.Order[curIdx]
	next := fe.rows.Order[newIdx]
	if next.Depth <= cur.Depth {
		// has no children
		return
	}
	fe.manualFocus(next)
}

func (fe *frontendPretty) closeOrGoOut() {
	if !fe.FocusedSpan.IsValid() {
		return
	}
	row := fe.rows.BySpan[fe.FocusedSpan]
	if row == nil || !row.Expanded {
		// already closed; move up
		fe.goOut()
		return
	}
	fe.setExpanded(fe.FocusedSpan, false)
	fe.syncAfterExpandToggle(fe.FocusedSpan)
}

func (fe *frontendPretty) openOrGoIn() {
	if !fe.FocusedSpan.IsValid() {
		return
	}
	if row := fe.rows.BySpan[fe.FocusedSpan]; row != nil && row.Expanded {
		// Already expanded; go in. A row the view opened by itself -- a
		// canceled span, or any at a verbosity that expands completed ones
		// -- was never toggled open (setExpanded), so a lazy view has not
		// fetched its children yet: expanding it asks for them, as opening
		// it would have. Fetching every such row as it renders instead would
		// walk the whole trace a span at a time.
		fe.requestSpans(fe.FocusedSpan)
		fe.goIn()
		return
	}
	fe.setExpanded(fe.FocusedSpan, true)
	fe.syncAfterExpandToggle(fe.FocusedSpan)
	fe.recalculateViewLocked()
}

func (fe *frontendPretty) goErrorOrigin() {
	fe.autoFocus = false
	focused := fe.db.Spans.Map[fe.FocusedSpan]
	if focused == nil {
		return
	}
	if len(focused.ErrorOrigins.Spans()) == 0 {
		return
	}
	var earliest *dagui.Span
	for _, span := range focused.ErrorOrigins.Spans() {
		if earliest == nil || span.StartTime.Before(earliest.StartTime) {
			earliest = span
		}
	}
	focusedRow := fe.rows.BySpan[earliest.ID]
	if focusedRow == nil {
		return
	}
	fe.manualFocus(focusedRow)
	for cur := focusedRow.Parent; cur != nil; cur = cur.Parent {
		// expand parents of target span
		fe.setExpanded(cur.Span.ID, true)
	}
	fe.recalculateViewLocked()
}

func (fe *frontendPretty) setWindowSizeLocked(msg windowSize) {
	old := fe.window
	fe.window = msg
	if fe.activeForm != nil {
		// Huh fixes its width at 80 under TERM=dumb, including headless
		// consoles. The pretty frontend owns layout and must override it.
		fe.activeForm.model.WithWidth(msg.Width)
	}
	fe.contentWidth = msg.Width
	fe.logs.SetWidth(fe.contentWidth)
	if old != msg {
		fe.testsDirty = true
	}
	if old.Width != msg.Width {
		fe.syncHUDWidth()
	}
	if fe.textInput != nil {
		fe.textInput.Update()
	}
}

func (fe *frontendPretty) setExpanded(id dagui.SpanID, expanded bool) {
	if fe.SpanExpanded == nil {
		fe.SpanExpanded = make(map[dagui.SpanID]bool)
	}
	fe.SpanExpanded[id] = expanded
	if expanded {
		// Lazily pull this span's logs and children the first time it's opened.
		fe.requestLogs(id)
		fe.requestSpans(id)
	}
}

// syncAfterExpandToggle rebuilds the flat row list from the existing
// rowsView (cheap — no RowsView rebuild) and syncs the affected subtree.
// Use this after setExpanded for local expand/collapse operations.
func (fe *frontendPretty) syncAfterExpandToggle(id dagui.SpanID) {
	// Rebuild flat rows from existing tree. This is O(visible nodes)
	// and skips the expensive RowsView rebuild (WalkSpans + ShouldShow).
	fe.rows = fe.rowsView.Rows(fe.FrontendOpts)
	// Sync just the affected subtree's SpanTreeView children.
	if st, ok := fe.spanTrees[id]; ok {
		fe.syncTreeNode(st, st.prefix)
		// Always mark the toggled span dirty — even if syncTreeNode
		// found no structural changes (e.g. no children), the span's
		// own rendering may change (logs are shown/hidden based on
		// row.Expanded).
		st.Update()
	}
}

// renderRowContentRest renders everything after the step title: logs, errors,
// and debug output. Split out so SpanTreeView.Render can apply search
// highlighting to the title separately from the log content (which handles
// its own highlighting via Vterm.SearchQuery).
func (fe *frontendPretty) renderRowContentRest(ctx tuist.Context, out TermOutput, r *renderer, row *dagui.TraceRow, prefix string, statusHost statusIconHost, focused bool) {
	span := row.Span

	// Expanded command and tool logs use the memoized LogsView. Message logs
	// already form the step title, regardless of expansion; neither kind
	// belongs in the additional shell/rollup block below.
	if span.Message == "" && span.LLMTool == "" &&
		(span.RollUpLogs || fe.shellTranscript()) && row.Depth == 0 && !row.Expanded &&
		!fe.shouldRenderInlineTests(row) && !fe.rollsUpSubChecks(row) {
		// in shell mode, we print top-level command logs unindented, like shells
		// usually does
		if fe.shellTranscript() {
			// Collapsed, so no LogsView asks for them: a restored history's
			// command output is fetched as the row renders.
			fe.requestLogsOnRender(row.Span.ID)
		} else if row.Span.RollUpLogs && (row.IsRunningOrChildRunning || row.Span.IsFailedOrCausedFailure()) {
			// Likewise the rolled-up logs shown below, read on demand.
			fe.requestLogsOnRender(row.Span.ID)
		}
		if logs := fe.logs.Logs[row.Span.ID]; logs != nil && logs.UsedHeight() > 0 {
			if fe.shellTranscript() {
				unindent := *row
				unindent.Depth = -1
				fe.renderLogs(out, r, &unindent, logs, logs.UsedHeight(), prefix, false)
			} else if row.Span.RollUpLogs && (row.IsRunningOrChildRunning || row.Span.IsFailedOrCausedFailure()) {
				// Show rolled-up logs while the span is running, and keep them on
				// failure so the reason survives in the final report -- otherwise a
				// failed rolled-up span (e.g. a generator whose exec failed)
				// collapses to a bare status with its stderr hidden.
				fe.renderStepLogs(ctx, out, r, row, prefix, focused)
			}
		}
	}
	if len(span.ProgressSpans.Spans()) > 0 && (!row.Expanded || !row.HasChildren) {
		fe.renderProgressRollup(ctx, out, r, row, prefix, statusHost)
	}
	fe.renderFoldGone(out, r, row, prefix)
	fe.renderOwnRootCauseLogs(out, row)
	if fe.rollsUpSubChecks(row) {
		// A check deferring to its inline CHECKS rollup: the failure is explained
		// by the failed sub-checks rendered in the rollup above, so don't also dump
		// this check's own orchestrating command error here.
	} else if len(row.Span.ErrorOrigins.Spans()) > 0 && (!row.Expanded || !row.HasChildren) {
		origins := fe.renderableErrorOrigins(row.Span)
		sortErrorOrigins(origins)
		multi := len(origins) > 1
		for _, cause := range origins {
			if multi {
				var gapBuf strings.Builder
				gapOut := NewOutput(&gapBuf, termenv.WithProfile(fe.profile))
				r.fancyIndent(gapOut, row, false, false)
				fmt.Fprint(&gapBuf, prefix)
				fmt.Fprintln(out, strings.TrimRight(gapBuf.String(), " "))
			}
			fe.renderErrorCause(ctx, out, r, row, prefix, cause, statusHost)
		}
		if len(origins) == 0 {
			fe.renderStepError(out, r, row, prefix)
		}
	} else {
		fe.renderStepError(out, r, row, prefix)
	}
	fe.renderDebug(out, row.Span, prefix+Block25+" ", false)
}

// renderOwnRootCauseLogs renders, below a collapsed row of the final report,
// the logs of the row's own span when that span is a root cause the report
// appends below the tree (showRootCauseLast), such as a function call that
// failed with an error of its own. The row's error follows them, as an
// origin's does in its block, and the root-cause section then has nothing
// left to add: without this, the row printed a bare error and the section
// repeated the span, title and error, to show its logs.
func (fe *frontendPretty) renderOwnRootCauseLogs(out TermOutput, row *dagui.TraceRow) {
	span := row.Span
	// A top-level row only, whose logs print unindented, as a top-level
	// origin block's do.
	if !fe.finalRender || row.Expanded || row.Depth != 0 || !span.IsFailed() || fe.claims.hasLog(span.ID) {
		return
	}
	if span.RollUpLogs || fe.shellTranscript() {
		// The row printed its logs already (see renderRowContentRest).
		return
	}
	logs := fe.logs.Logs[span.ID]
	if logs == nil || logs.UsedHeight() == 0 {
		return
	}
	if !fe.renderPolicy().showRootCauseLast {
		return
	}
	zoomSpan := fe.db.Spans.Map[fe.ZoomedSpan]
	if zoomSpan == nil || !slices.Contains(fe.checkRootCauses(zoomSpan), span) {
		return
	}
	logs.SetPrefix("")
	logs.SetHeight(logs.UsedHeight())
	fmt.Fprint(out, logs.View())
	fe.claims.claimLog(span)
}

// renderableErrorOrigins filters a failed span's tracked origins down to the
// ones worth rendering as inline "↳ ..." cause blocks: a span propagated as
// its own error origin should never be rendered as the cause of itself, a
// cause already shown as a primary row doesn't need a redundant block, and a
// cause whose span data never arrived (e.g. an origin linked across a nested
// session) would render as an empty stub while suppressing the only copy of
// the message.
func (fe *frontendPretty) renderableErrorOrigins(span *dagui.Span) []*dagui.Span {
	origins := make([]*dagui.Span, 0, len(span.ErrorOrigins.Spans()))
	for _, cause := range span.ErrorOrigins.Spans() {
		if cause.ID == span.ID {
			continue
		}
		if !cause.Received || !hasSpanErrorMessage(cause) {
			continue
		}
		if fe.claims.hasError(cause.ID) {
			continue
		}
		origins = append(origins, cause)
	}
	return origins
}

func sortErrorOrigins(origins []*dagui.Span) {
	// Error origins can be linked before their referenced spans have arrived.
	// In that case their StartTime is still zero when they are inserted into the
	// SpanSet, and mutating StartTime later won't re-sort the set. Sort a copy at
	// render time using the current span data so final output is deterministic.
	sort.SliceStable(origins, func(i, j int) bool {
		return compareErrorOrigins(origins[i], origins[j]) < 0
	})
}

func compareErrorOrigins(a, b *dagui.Span) int {
	if a == b {
		return 0
	}
	if a == nil {
		return 1
	}
	if b == nil {
		return -1
	}
	if !a.StartTime.IsZero() && !b.StartTime.IsZero() && !a.StartTime.Equal(b.StartTime) {
		if a.StartTime.Before(b.StartTime) {
			return -1
		}
		return 1
	}
	if a.StartTime.IsZero() != b.StartTime.IsZero() {
		if a.StartTime.IsZero() {
			return 1
		}
		return -1
	}
	if c := strings.Compare(spanPath(a), spanPath(b)); c != 0 {
		return c
	}
	return strings.Compare(a.ID.String(), b.ID.String())
}

func spanPath(span *dagui.Span) string {
	var parts []string
	for cur := span; cur != nil; cur = cur.ParentSpan {
		parts = append(parts, cur.Name)
	}
	slices.Reverse(parts)
	return strings.Join(parts, "\x00")
}

func (fe *frontendPretty) renderDebug(out TermOutput, span *dagui.Span, prefix string, force bool) {
	if !force {
		st, ok := fe.spanTrees[span.ID]
		if !ok || !st.debugged {
			return
		}
	}
	vt := NewVterm(fe.profile)
	vt.WriteMarkdown([]byte("## Span\n"))
	vt.SetPrefix(prefix)
	var buf strings.Builder
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	enc.Encode(span.Snapshot())
	vt.WriteMarkdown([]byte("```json\n" + strings.TrimSpace(buf.String()) + "\n```"))
	var continuations []*dagui.Span
	for continuation := range span.EffectSpans {
		continuations = append(continuations, continuation)
	}
	if len(continuations) > 0 {
		vt.WriteMarkdown([]byte("\n\n## Causal continuations\n\n"))
		for _, effect := range continuations {
			vt.WriteMarkdown([]byte("- " + effect.Name + "\n"))
		}
	}
	if len(span.RevealedSpans.Spans()) > 0 {
		vt.WriteMarkdown([]byte("\n\n## Revealed spans\n\n"))
		for _, revealed := range span.RevealedSpans.Spans() {
			vt.WriteMarkdown([]byte("- " + revealed.Name + "\n"))
		}
	}
	if len(span.ErrorOrigins.Spans()) > 0 {
		vt.WriteMarkdown([]byte("\n\n## Error origins\n\n"))
		for _, span := range span.ErrorOrigins.Spans() {
			vt.WriteMarkdown([]byte("- " + span.Name + "\n"))
		}
	}
	fmt.Fprint(out, prefix+vt.View())
}

// sync this with core.llmLogsLastLines to ensure user and LLM sees the same
// thing
const llmLogsLastLines = 8

func (fe *frontendPretty) renderStepLogs(ctx tuist.Context, out TermOutput, r *renderer, row *dagui.TraceRow, prefix string, focused bool) bool {
	if fe.claims.hasLog(row.Span.ID) {
		return false
	}
	if fe.reportHideLogSpans[row.Span.ID] {
		// The report's caller prints this span's output itself, verbatim.
		return false
	}
	// Structural lazy fetch: this row renders its own logs (message/rollup
	// spans), so request them when it renders -- the interactive path no longer
	// pre-fetches. (Inline expanded-step logs go through LogsView instead.)
	fe.requestLogsOnRender(row.Span.ID)
	// A third of the screen, read off ScreenHeight (not the cached
	// fe.window.Height) so this in-tree log window tracks a resize. See
	// renderInlineLogs.
	limit := fe.window.Height / 3
	if !fe.finalRender {
		if sh := ctx.ScreenHeight(); sh > 0 {
			limit = sh / 3
		}
	}
	// See renderInlineLogs: nested rows are abridged in an embedded report.
	if fe.reportNestedLogLimit > 0 && row.Depth > 0 {
		limit = fe.reportNestedLogLimit
	}
	if row.Span.LLMTool != "" && !row.Expanded {
		limit = llmLogsLastLines
	}
	// Flowing conversation messages are transcript content, not a command's
	// tail window. Keep the complete message (including media) in scrollback.
	if fe.flowingMode() && row.Span.Message != "" && row.Span.LLMRole != "" && row.Span.LLMTool == "" {
		limit = 0
	}
	if logs := fe.logs.Logs[row.Span.ID]; logs != nil {
		return fe.renderLogs(out, r, row, logs, limit, prefix, focused)
	}
	return false
}

// transferKinds maps the leading verb of a transfer span's name — the
// engine's progress emitters all follow "<verb> <subject>", e.g.
// "pulling nginx:latest", "fetching <url>" — to singular/plural nouns for
// the merged summary line.
var transferKinds = map[string][2]string{
	"pulling":     {"pull", "pulls"},
	"pushing":     {"push", "pushes"},
	"unpacking":   {"unpack", "unpacks"},
	"fetching":    {"fetch", "fetches"},
	"uploading":   {"upload", "uploads"},
	"downloading": {"download", "downloads"},
}

// transferSummary counts the given transfer spans by kind in order of
// first appearance, e.g. "3 pulls, 38 fetches, 1 upload".
func transferSummary(srcs []*dagui.Span) string {
	counts := map[[2]string]int{}
	var order [][2]string
	for _, src := range srcs {
		verb, _, _ := strings.Cut(src.Name, " ")
		kind, ok := transferKinds[verb]
		if !ok {
			kind = [2]string{"transfer", "transfers"}
		}
		if counts[kind] == 0 {
			order = append(order, kind)
		}
		counts[kind]++
	}
	parts := make([]string, len(order))
	for i, kind := range order {
		n := counts[kind]
		noun := kind[0]
		if n != 1 {
			noun = kind[1]
		}
		parts[i] = fmt.Sprintf("%d %s", n, noun)
	}
	return strings.Join(parts, ", ")
}

// renderMergedProgressRow folds completed transfers into one summary line
// beneath the given row: labeled as transfers, so it doesn't read as a
// breakdown of the row's own time, a count by kind and the merged
// wall-clock duration of their activity. The interval union means parallel transfers
// don't double-count, and byte totals are deliberately omitted — fetch and
// unpack read the same bytes, so summing would double the apparent size.
// The "p" keybind expands the fold into individual rows.
func (fe *frontendPretty) renderMergedProgressRow(out TermOutput, r *renderer, row *dagui.TraceRow, prefix string, srcs []*dagui.Span) {
	fmt.Fprint(out, prefix)
	r.fancyIndent(out, row, false, false)
	// indent past the parent's icon column so the line reads as its detail
	fmt.Fprint(out, "  ")
	fmt.Fprint(out, out.String(IconSuccess).Foreground(termenv.ANSIGreen))
	fmt.Fprint(out, out.String(" transfers: "+transferSummary(srcs)).Faint())
	var activity dagui.Activity
	for _, src := range srcs {
		activity.Add(src)
	}
	fmt.Fprint(out, out.String(" "+dagui.FormatDuration(activity.Duration(r.now))).Faint())
	if fe.FocusedSpan == row.Span.ID && !fe.reportOnly && !fe.finalRender {
		// discoverability hint, like the error origins' "r jump ↴"
		color := termenv.ANSIBrightBlack
		if time.Since(fe.pressedKeyAt) < keypressDuration {
			color = termenv.ANSIWhite
		}
		fmt.Fprintf(out, " %s %s",
			out.String("p").Foreground(color).Bold(),
			out.String("expand").Foreground(color),
		)
	}
	fmt.Fprintln(out)
}

// foldableProgressSource reports whether a transfer belongs in the merged
// completed-transfer summary: finished, and neither failed nor canceled —
// those must stay visible as their own rows rather than disappear into a
// green checkmark.
func foldableProgressSource(src *dagui.Span) bool {
	return !src.IsRunningOrEffectsRunning() &&
		!src.IsFailedOrCausedFailure() &&
		!src.IsCanceled()
}

// renderProgressRollup surfaces a collapsed row's descendant transfers,
// like error origins: when the row is expanded they render in their
// natural tree position instead (carrying progress reveals an encapsulated
// span). In-flight, failed, and canceled transfers each get their own row;
// successfully completed ones always fold into a single merged summary
// line — a module fetching dozens of packages would otherwise drown the
// view. The "p" keybind (progressExpanded), debug, and high verbosity
// expand the fold into individual rows.
func (fe *frontendPretty) renderProgressRollup(ctx tuist.Context, out TermOutput, r *renderer, row *dagui.TraceRow, prefix string, statusHost statusIconHost) {
	span := row.Span
	showAll := fe.progressExpanded[span.ID] || r.Debug ||
		r.Verbosity >= dagui.ShowSpammyVerbosity
	var done []*dagui.Span
	for _, src := range span.ProgressSpans.Spans() {
		if src == span || !src.HasProgress() {
			continue
		}
		if !showAll && foldableProgressSource(src) {
			done = append(done, src)
			continue
		}
		fe.renderProgressSpanRow(ctx, out, r, row, prefix, src, statusHost)
	}
	if len(done) == 1 {
		// a single completed transfer is already its own summary
		fe.renderProgressSpanRow(ctx, out, r, row, prefix, done[0], statusHost)
	} else if len(done) > 1 {
		fe.renderMergedProgressRow(out, r, row, prefix, done)
	}
}

func progressToggleHelp(expanded bool) string {
	if expanded {
		return "collapse transfers"
	}
	return "expand transfers"
}

func onlyRunningHelp(onlyRunning bool) string {
	if onlyRunning {
		return "show completed"
	}
	return "hide completed"
}

// spanHasProgressRollup reports whether the span currently folds completed
// descendant transfers into a merged line (or has it expanded), i.e.
// whether the "p" toggle applies to it.
func (fe *frontendPretty) spanHasProgressRollup(id dagui.SpanID) bool {
	span := fe.db.Spans.Map[id]
	if span == nil {
		return false
	}
	if fe.rows != nil {
		if row := fe.rows.BySpan[id]; row != nil && row.Expanded && row.HasChildren {
			// the roll-up only renders beneath collapsed rows
			return false
		}
	}
	var done int
	for _, src := range span.ProgressSpans.Spans() {
		if src == span || !src.HasProgress() || !foldableProgressSource(src) {
			continue
		}
		done++
		if done > 1 {
			return true
		}
	}
	return false
}

// renderProgressSpanRow renders one hidden/collapsed descendant's streaming
// progress as a labeled bar-first line beneath the given row.
func (fe *frontendPretty) renderProgressSpanRow(ctx tuist.Context, out TermOutput, r *renderer, row *dagui.TraceRow, prefix string, src *dagui.Span, statusHost statusIconHost) {
	fmt.Fprint(out, prefix)
	r.fancyIndent(out, row, false, false)
	// indent past the parent's icon column so the bar reads as its detail
	fmt.Fprint(out, "  ")
	syntheticRow := &dagui.TraceRow{
		Span:     src,
		Depth:    row.Depth,
		Expanded: true,
	}
	fe.renderStepTitle(ctx, out, r, syntheticRow, prefix, statusHost, false, false)
	fmt.Fprintln(out)
}

// checkRootCauses returns the failing origin span(s) for a zoom target -- the
// span-derived equivalent of the summary's "root cause". It prefers the
// ErrorOrigins already propagated onto the span via causal links, and otherwise
// walks the subtree for failed leaves (a failed span with no failed child).
func (fe *frontendPretty) checkRootCauses(root *dagui.Span) []*dagui.Span {
	return CheckRootCauses(root)
}

// CheckRootCauses returns causal error origins, falling back to failed leaves.
// It is shared by the interactive frontend and bounded inspection reports.
func CheckRootCauses(root *dagui.Span) []*dagui.Span {
	if root == nil {
		return nil
	}
	var origins []*dagui.Span
	seen := map[dagui.SpanID]bool{}
	add := func(s *dagui.Span) {
		if s == nil || seen[s.ID] {
			return
		}
		seen[s.ID] = true
		origins = append(origins, s)
	}
	for _, o := range root.ErrorOrigins.Spans() {
		add(o)
	}
	if len(origins) > 0 {
		return origins
	}
	visited := map[dagui.SpanID]bool{}
	var walk func(s *dagui.Span)
	walk = func(s *dagui.Span) {
		if visited[s.ID] {
			return
		}
		visited[s.ID] = true
		if s.IsFailed() {
			for _, o := range s.ErrorOrigins.Spans() {
				add(o)
			}
			failedChild := false
			for _, c := range s.ChildSpans.Spans() {
				if c.IsFailedOrCausedFailure() {
					failedChild = true
				}
			}
			if !failedChild && len(s.ErrorOrigins.Spans()) == 0 {
				add(s)
			}
		}
		for _, c := range s.ChildSpans.Spans() {
			walk(c)
		}
	}
	walk(root)
	return origins
}

// renderRootCauseSection renders the zoom target's root-cause origin span(s)
// with the same `› parent context › failed span` breadcrumb, logs, and error
// the live tree uses. It reuses renderErrorCause, whose logs.View() preserves
// the user program's own ANSI colour (UI chrome is handled by the agent/ASCII
// profile elsewhere -- we must not strip the user's output here).
//
// afterTree marks the showRootCauseLast placement (below the tree): origins
// the tree already told in full are skipped, so the section adds only the
// detail the tree couldn't carry.
func (fe *frontendPretty) renderRootCauseSection(ctx tuist.Context, r *renderer, afterTree bool) []string {
	zoomSpan := fe.db.Spans.Map[fe.ZoomedSpan]
	if zoomSpan == nil {
		return nil
	}
	origins := fe.checkRootCauses(zoomSpan)
	if len(origins) == 0 {
		return nil
	}
	zoomRow := &dagui.TraceRow{Span: zoomSpan, Expanded: true}
	buf := new(strings.Builder)
	out := NewOutput(buf, termenv.WithProfile(fe.profile))
	rendered := false
	for _, origin := range origins {
		if !origin.Received {
			// Incremental --full may not have loaded the origin span (or its
			// logs) yet; skip rather than render an empty stub.
			continue
		}
		if afterTree {
			if row := fe.rows.BySpan[origin.ID]; row != nil && row.Expanded {
				// The origin rendered as its own expanded row in the tree
				// above -- title, inline logs, and error all told in place.
				continue
			}
		}
		if fe.claims.hasError(origin.ID) {
			// The tree already rendered this origin's error (an inline origin
			// block, or the origin's own row). Only repeat it here if it has
			// logs the tree didn't show -- a row that printed a bare error
			// with its logs collapsed still needs its detail surfaced.
			logs := fe.logs.Logs[origin.ID]
			if logs == nil || logs.UsedHeight() == 0 || fe.claims.hasLog(origin.ID) {
				continue
			}
		}
		fe.renderErrorCause(ctx, out, r, zoomRow, "", origin, fe)
		rendered = true
	}
	if !rendered {
		return nil
	}
	return strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
}

func (fe *frontendPretty) renderErrorCause(ctx tuist.Context, out TermOutput, r *renderer, row *dagui.TraceRow, prefix string, rootCause *dagui.Span, statusHost statusIconHost) {
	rootCauseRow := &dagui.TraceRow{
		Span:     rootCause,
		Chained:  false,
		Expanded: true,
		Depth:    row.Depth,
	}

	// The breadcrumb follows the origin's home tree, which the view may not
	// have built yet, e.g. beneath a collapsed row; with no tree, likely due
	// to internal or hidden spans, it follows the origin's parent spans.
	var parents []*dagui.TraceRow
	crumb := func(span *dagui.Span, chained bool) {
		parents = append(parents, &dagui.TraceRow{
			Span:     span,
			Chained:  chained,
			Depth:    row.Depth,
			Expanded: true,
		})
	}
	if rootCauseTree := fe.rowsView.HomeTree(rootCause); rootCauseTree != nil {
		for _, p := range rootCauseTree.ErrorCauseBreadcrumb(row.Span.ID) {
			crumb(p.Span, p.Chained)
		}
	} else {
		for _, p := range rootCause.ErrorCauseBreadcrumb(row.Span.ID) {
			crumb(p, false)
		}
	}

	indent := strings.Repeat("  ", row.Depth)
	if !fe.finalRender {
		indent += "  "
	}

	indentBuf := new(strings.Builder)
	fmt.Fprint(indentBuf, prefix)
	indentOut := NewOutput(indentBuf, termenv.WithProfile(fe.profile))
	r.fancyIndent(indentOut, row, false, false)
	if !fe.finalRender {
		fmt.Fprint(indentOut, "  ")
	}

	if len(parents) > 0 {
		r.fancyIndent(out, row, false, false)
		if !fe.finalRender {
			fmt.Fprint(out, "  ")
		}
		slices.Reverse(parents)
		context := new(strings.Builder)
		noColorOut := termenv.NewOutput(context, termenv.WithProfile(termenv.Ascii))
		fmt.Fprint(noColorOut, VertBoldDash3+" ")
		for _, p := range parents {
			fe.renderStepTitle(ctx, noColorOut, r, p, prefix+indent, statusHost, false, true)
			fmt.Fprintf(noColorOut, " › ")
		}
		fmt.Fprint(out, out.String(context.String()).Foreground(termenv.ANSIBrightBlack).Faint())
		fmt.Fprintln(out)
	}
	r.fancyIndent(out, row, false, false)
	if !fe.finalRender {
		fmt.Fprint(out, "  ")
	}
	fe.renderStepTitle(ctx, out, r, rootCauseRow, prefix+indent, statusHost, false, false)
	fmt.Fprintln(out)
	fe.requestLogsOnRender(rootCauseRow.Span.ID)
	if logs := fe.logs.Logs[rootCauseRow.Span.ID]; logs != nil && !fe.claims.hasLog(rootCauseRow.Span.ID) {
		if row.Depth == 0 && fe.finalRender {
			logs.SetPrefix("")
		} else {
			pipe := out.String(VertBoldBar).Foreground(restrainedStatusColor(rootCauseRow.Span)).String()
			logs.SetPrefix(indentBuf.String() + pipe + " ")
		}
		if fe.finalRender {
			logs.SetHeight(logs.UsedHeight())
		} else {
			// Read ScreenHeight (not the cached fe.window.Height) so this row's
			// render is height-dependent and the cause log window tracks a resize
			// instead of sticking at its first-paint height. See renderInlineLogs.
			height := fe.window.Height / 3
			if sh := ctx.ScreenHeight(); sh > 0 {
				height = sh / 3
			}
			logs.SetHeight(height)
		}
		fmt.Fprint(out, logs.View())
		fe.claims.claimLog(rootCauseRow.Span)
	}
	fe.renderStepError(out, r, rootCauseRow, indentBuf.String())
}

func (fe *frontendPretty) hasShownRootError() bool {
	return fe.claims.hasRootError(fe.err)
}

// A nested session's error may arrive before its origin's final span. Until
// that span carries a message, keep the error on the propagating span visible.
func hasSpanErrorMessage(span *dagui.Span) bool {
	for _, failed := range span.Errors().Spans() {
		if strings.TrimSpace(failed.Status.Description) != "" {
			return true
		}
	}
	return false
}

// errorShownElsewhere reports whether a failed span's error message is carried
// by some other output this render pass, so the span's own row can stay terse.
// The span's tracked error origins normally carry the message — but only if an
// origin actually renders: as its own row in the current view, as an
// already-claimed block (root-cause sections render before the tree), or as a
// root cause the render policy will append after the tree. An origin no output
// shows — an internal span, or one whose data never arrived — must not
// suppress the message, or the error would vanish from the report entirely.
func (fe *frontendPretty) errorShownElsewhere(span *dagui.Span) bool {
	if len(span.ErrorOrigins.Spans()) == 0 {
		return false
	}
	var sectionOrigins []*dagui.Span
	sectionsComputed := false
	for _, origin := range span.ErrorOrigins.Spans() {
		if origin == nil || origin.ID == span.ID || !origin.Received {
			continue
		}
		if fe.claims.hasError(origin.ID) {
			return true
		}
		if !hasSpanErrorMessage(origin) {
			continue
		}
		if fe.rows != nil && fe.rows.BySpan[origin.ID] != nil {
			return true
		}
		if !sectionsComputed {
			sectionsComputed = true
			if pol := fe.renderPolicy(); pol.showRootCause || pol.showRootCauseLast {
				if zoomSpan := fe.db.Spans.Map[fe.ZoomedSpan]; zoomSpan != nil {
					sectionOrigins = fe.checkRootCauses(zoomSpan)
				}
			}
		}
		for _, sectionOrigin := range sectionOrigins {
			if sectionOrigin.ID == origin.ID {
				return true
			}
		}
	}
	return false
}

func (fe *frontendPretty) renderStepError(out TermOutput, r *renderer, row *dagui.TraceRow, prefix string) {
	if !hasSpanErrorMessage(row.Span) {
		return
	}
	if fe.errorShownElsewhere(row.Span) {
		// span's error originated elsewhere and that origin is visible this
		// pass; don't repeat the message, the ERROR status links to its origin
		return
	}
	fe.renderSpanErrorMessage(out, r, row, prefix)
}

// renderSpanErrorMessage prints a failed span's error message, whether or not
// its origins show it too.
func (fe *frontendPretty) renderSpanErrorMessage(out TermOutput, r *renderer, row *dagui.TraceRow, prefix string) {
	fe.claims.claimError(row.Span)
	// This span's message embeds its origins' messages (error wrapping), so
	// printing it here also represents them: claim the origins so the
	// root-cause sections and the CLI's trailing Error: line don't repeat
	// what was just shown.
	for _, origin := range row.Span.ErrorOrigins.Spans() {
		if origin != nil && origin.ID != row.Span.ID {
			fe.claims.claimErrorID(origin.ID)
		}
	}
	errorCounts := map[string]int{}
	for _, span := range row.Span.Errors().Spans() {
		errText := span.Status.Description
		if errText == "" {
			continue
		}
		errorCounts[errText]++
	}
	type errWithCount struct {
		text  string
		count int
	}
	var counts []errWithCount
	for errText, count := range errorCounts {
		counts = append(counts, errWithCount{errText, count})
	}
	sort.Slice(counts, func(i, j int) bool {
		if counts[i].count == counts[j].count {
			return counts[i].text < counts[j].text
		}
		return counts[i].count > counts[j].count
	})
	for _, c := range counts {
		errText, count := c.text, c.count
		// Calculate available width for text
		prefixWidth := lipgloss.Width(prefix)
		indentWidth := row.Depth * 2 // Assuming indent is 2 spaces per depth level
		markerWidth := 2             // "! " prefix
		availableWidth := fe.contentWidth - prefixWidth - indentWidth - markerWidth
		if availableWidth > 0 {
			errText = cellbuf.Wrap(errText, availableWidth, "")
		}

		if count > 1 {
			errText = fmt.Sprintf("%dx ", count) + errText
		}

		// Print each wrapped line with proper indentation
		first := true
		for line := range strings.SplitSeq(strings.TrimSpace(errText), "\n") {
			fmt.Fprint(out, prefix)
			r.fancyIndent(out, row, false, false)
			var symbol string
			if first {
				symbol = "!"
			} else {
				symbol = " "
			}
			fmt.Fprintf(out,
				out.String("%s %s").Foreground(termenv.ANSIRed).String(),
				symbol,
				line,
			)
			fmt.Fprintln(out)
			first = false
		}
	}
}

func (fe *frontendPretty) renderToolOutputSummary(out TermOutput, span *dagui.Span) {
	if !isToolCallDisplay(span) {
		return
	}
	tool := span.LLMTool
	if dagui.RendersToolArgs(tool) {
		// a Timeout summarizes as the call it wraps
		tool = fe.db.ToolCallView(span).Tool
	}
	grep := dagui.ToolNameIs(tool, "grep")
	dangCheck := dagui.ToolNameIs(tool, "DangCheck")
	if !grep && !dangCheck {
		return
	}
	logs := fe.logs.Logs[span.ID]
	if exec := toolCallExecSpan(span); (logs == nil || logs.UsedHeight() == 0) && exec != nil {
		logs = fe.logs.Logs[exec.ID]
	}
	if logs == nil {
		return
	}
	if dangCheck {
		renderDangCheckStatus(out, logs)
		return
	}
	summary := dagui.SanitizeInline(strings.TrimSpace(ansi.Strip(logs.LastLine())))
	if summary != "" {
		fmt.Fprint(out, out.String(" - "+summary).Faint())
	}
}

// renderDangCheckStatus renders a DangCheck's status in its header, from its
// report's footer (e.g. "1 error · workspace scope · nothing ran"), so a
// check that failed shows while its row is collapsed: its errors in red,
// else its warnings in yellow. A check that passed says nothing more.
func renderDangCheckStatus(out TermOutput, logs *Vterm) {
	status := dangCheckStatus(logs)
	if status == "" || status == "ok" {
		return
	}
	color := termenv.ANSIYellow
	if strings.Contains(status, "error") {
		color = termenv.ANSIRed
	}
	fmt.Fprint(out, out.String(" - ").Faint().String()+out.String(dagui.SanitizeInline(status)).Foreground(color).String())
}

// dangCheckStatus returns the status a DangCheck's report ends with: its
// footer's first field, "ok", "1 error" or "2 errors, 1 warning". The footer
// is among the report's last lines (a nudge to read the Dang skill can
// follow it), read as written: a footer naming a long scope can be wider
// than the log's rows. "" when there's none.
func dangCheckStatus(logs *Vterm) string {
	lines := logs.RawTail(4)
	for i := len(lines) - 1; i >= 0; i-- {
		fields := strings.Split(strings.TrimSpace(lines[i]), " · ")
		if len(fields) >= 2 && fields[len(fields)-1] == "nothing ran" {
			return fields[0]
		}
	}
	return ""
}

func (fe *frontendPretty) renderStepTitle(ctx tuist.Context, out TermOutput, r *renderer, row *dagui.TraceRow, prefix string, statusHost statusIconHost, focused bool, abridged bool) error {
	span := row.Span
	chained := row.Chained
	depth := row.Depth

	// Progress rows (e.g. "pulling nginx:latest") render their name faintly,
	// as a label for the trailing bar rather than a step of its own.
	progressRow := span.HasProgress() && span.Call() == nil && span.Message == ""

	if !abridged && row.Span.LLMRole == "" {
		fe.renderStatusIcon(ctx, out, row, statusHost)
		fmt.Fprint(out, " ")
	}

	if r.Debug {
		fmt.Fprintf(out, out.String("%s ").Foreground(termenv.ANSIBrightBlack).String(), span.ID)
	}

	var empty bool
	if span.Message != "" {
		// when a span represents a message, we don't need to print its name
		//
		// NOTE: arguably this should be opt-in, but it's not clear how the
		// span name relates to the message in all cases; is it the
		// subject? or author? better to be explicit with attributes.
		if fe.renderStepLogs(ctx, out, r, row, prefix, focused) {
			if span.LLMRole == telemetry.LLMRoleUser {
				// Bail early if we printed a user message span; these don't have any
				// further information to show. Duration is always 0, metrics are empty,
				// status is always OK.
				return nil
			}
			if span.LLMRole == "" {
				// Non-conversation message spans keep the bold-pipe chrome before
				// their trailing duration/status. Conversation turns read as a
				// transcript, so they skip the pipe and let the reply flow into the
				// duration directly.
				r.fancyIndent(out, row, false, false)
				bar := out.String(VertBoldBar).Foreground(restrainedStatusColor(span))
				if focused {
					bar = hl(bar)
				}
				fmt.Fprint(out, bar)
			} else {
				// Conversation turns read as a transcript, so they skip the pipe and
				// let the reply flow into the duration directly. Align the duration
				// with the message body's two-column gutter (renderDuration adds one
				// leading space of its own).
				r.fancyIndent(out, row, false, false)
				fmt.Fprint(out, " ")
			}
		} else {
			empty = true
		}
	} else if call := span.Call(); call != nil {
		if err := r.renderCall(out, span, call, prefix, chained, depth, span.Internal, row, abridged); err != nil {
			return err
		}
	} else if span != nil {
		if span.Name == "" {
			empty = true
		}
		if progressRow {
			// keep the focus on the bar; the name is a label
			fmt.Fprint(out, out.String(span.Name).Faint())
		} else if err := r.renderSpan(out, span, span.Name); err != nil {
			return err
		}
	}

	if span != nil && !abridged {
		// TODO: when a span has child spans that have progress, do 2-d progress
		// fe.renderVertexTasks(out, span, depth)
		fe.renderDurationDynamic(ctx, out, r, span, statusHost, !empty)
		fe.renderToolOutputSummary(out, span)

		// Flag how many tokens a tool call's result added to the model's
		// context, so an outsized one stands out at a glance.
		r.renderToolResultTokens(out, span)

		// Show where a ready service is reachable, right on its own row.
		r.renderServiceURLs(out, span)

		// Render RollUp dots after status/duration for collapsed RollUp spans
		if span.RollUpSpans {
			dots := fe.renderRollUpDots(out, span, row, prefix, fe.FrontendOpts)
			if dots != "" {
				fmt.Fprint(out, " ")
				fmt.Fprint(out, dots)
			}
		}

		// Render streaming progress (e.g. image layer downloads)
		if bars := fe.renderProgressBars(out, span); bars != "" {
			fmt.Fprint(out, " ")
			fmt.Fprint(out, bars)
		}

		fe.renderStatus(out, span)
		r.renderMetrics(out, span)

		summary := map[string]int{}
		for effect := range span.EffectSpans {
			if effect.Passthrough {
				// Don't show spans which are aggressively hidden.
				continue
			}
			icon, isInteresting := fe.statusIcon(ctx, statusHost, effect)
			if !isInteresting {
				// summarize boring statuses, rather than showing them in full
				summary[icon]++
				continue
			}
			fmt.Fprintf(out, " %s ", out.String(icon).Foreground(statusColor(effect)))
			r.renderSpan(out, effect, effect.Name)
		}

		for _, icon := range statusOrder {
			count := summary[icon]
			if count > 0 {
				color := statusColors[icon]
				fmt.Fprintf(out, " %s %s",
					out.String(icon).Foreground(color).Faint(),
					out.String(strconv.Itoa(count)).Faint())
			}
		}
	}

	return nil
}

func (fe *frontendPretty) renderStep(ctx tuist.Context, out TermOutput, r *renderer, row *dagui.TraceRow, statusHost statusIconHost, focused bool) error {
	// A rewind fork in the transcript: the marker row where the conversation
	// resumed, and the messages it abandoned. Both are rendered on their own
	// terms so the visible transcript matches the model's actual history.
	if row.Span.AgentRewindMarker() {
		fe.renderRewindMarker(out, r, row, focused)
		return nil
	}
	if fe.db.SupersededBy(row.Span) != nil {
		fe.renderSupersededStep(out, r, row, focused)
		return nil
	}

	// Message span names are implementation labels; their logs are the actual
	// content. Until content arrives, omit the row entirely and let the status
	// line carry the in-flight cue instead of rendering an empty bubble.
	if row.Span.LLMRole != "" && row.Span.LLMTool == "" {
		fe.requestLogsOnRender(row.Span.ID)
		logs := fe.logs.Logs[row.Span.ID]
		// Media has layout rows even before its viewport height is set. An
		// empty View at that point does not mean the message has no content.
		if logs == nil || (logs.UsedHeight() == 0 && strings.TrimSpace(logs.View()) == "") {
			return nil
		}
	}

	r.fancyIndent(out, row, false, true)

	if fe.shellTranscript() {
		switch {
		case row.Span.LLMRole == telemetry.LLMRoleUser && !row.Span.LLMEventOriginMessage():
			// The user's prompt sits on a shaded block; its leading gutter -- or
			// the focus cue ("❯ ") that stands in for it -- must be shaded too so
			// line 0 matches the continuation lines, which carry the gutter inside
			// their background (styleLLMMessageView). Otherwise the cue punches an
			// unshaded hole in the block. The block is padded to the full content
			// width, so its right edge is clipped and stays flush. Agent-origin
			// messages keep the shaded block (under their attribution header);
			// event one-liners have no block, so they fall through to the plain
			// cue below.
			cue := out.String("  ")
			if focused {
				cue = out.String(LLMPrompt + " ").Bold()
			}
			fmt.Fprint(out, cue.Background(fe.promptBackground.term))
		case row.Span.LLMRole == telemetry.LLMRoleAssistant && row.Span.LLMTool == "":
			// The assistant's reply/thinking opens with a blank separator line and
			// re-emits its own indent + focus cue on the content line below (see
			// the LLMRoleAssistant case in the next switch). Emitting the cue here
			// too would strand a second, lone "❯ " on that blank separator line, so
			// leave line 0 bare and let the content line carry the sole cue.
		case focused:
			fmt.Fprint(out, out.String(LLMPrompt+" ").Bold())
		default:
			fmt.Fprint(out, "  ")
		}
	}

	if row.Span.LLMRole != "" {
		// Conversation turns are distinguished by subtle content styling rather
		// than a role label (see styleLLMMessageView): the user's message sits on
		// a shaded background, thinking is dim italic, and the assistant's reply
		// gets no chrome at all -- just plain prose flush to the margin. Tool
		// calls keep a quiet leading cue since their body is a call, not a
		// message.
		switch {
		case row.Span.LLMTool != "":
			// Tool calls remain fully interactive; a faint dot marks them without
			// shouting "tool" on every row.
			fmt.Fprint(out, out.String("• ").Foreground(termenv.ANSIBrightBlack).Faint())
		case row.Span.LLMRole == telemetry.LLMRoleAssistant:
			// The assistant's reply and its thinking both get a blank line ahead so
			// they read as distinct paragraphs in the transcript, and no leading
			// chrome at all -- just prose flush to the margin. Thinking's dim italic
			// look is applied to the content in styleLLMMessageView, whose first
			// line stays flush to match this.
			fmt.Fprintln(out)
			r.fancyIndent(out, row, false, true)
			if fe.shellTranscript() {
				if focused {
					fmt.Fprint(out, out.String(LLMPrompt+" ").Bold())
				} else {
					fmt.Fprint(out, "  ")
				}
			}
		default:
			// The user's prompt renders flush too: its shaded background (applied
			// in styleLLMMessageView) is the only cue it needs, so it takes no extra
			// leading space.
		}
	} else if !fe.finalRender {
		if fe.activeForm != nil {
			// The form owns input focus, so don't imply that its host span is also
			// selected. Preserve the column so the title doesn't jump sideways.
			fmt.Fprint(out, " ")
		} else {
			fe.renderToggler(out, row, focused)
		}
		fmt.Fprint(out, " ")
	}

	if err := fe.renderStepTitle(ctx, out, r, row, "", statusHost, focused, false); err != nil {
		return err
	}

	// User prompts already have a trailing newline from renderLogs,
	// so skip the extra newline to avoid a blank gap.
	if row.Span.LLMRole != telemetry.LLMRoleUser {
		fmt.Fprintln(out)
	}

	return nil
}

// RewindMarker leads the row at which a conversation resumed after a rewind;
// SupersededMarker leads each message the rewind abandoned.
const (
	RewindMarker     = "↶"
	SupersededMarker = "⊘"
)

// renderRowCue writes the leading focus cue a shell-mode conversation row
// carries ("❯ " when focused, two spaces otherwise), after the tree indent.
func (fe *frontendPretty) renderRowCue(out TermOutput, r *renderer, row *dagui.TraceRow, focused bool) {
	r.fancyIndent(out, row, false, true)
	if !fe.shellTranscript() {
		return
	}
	if focused {
		fmt.Fprint(out, out.String(LLMPrompt+" ").Bold())
	} else {
		fmt.Fprint(out, "  ")
	}
}

// renderRewindMarker renders the row where a conversation forked away from
// the messages above it: a loud one-liner saying how many of them the model
// no longer remembers, so the abandoned turn reads as abandoned at a glance
// and not as the turn the next prompt continues.
func (fe *frontendPretty) renderRewindMarker(out TermOutput, r *renderer, row *dagui.TraceRow, focused bool) {
	fe.renderRowCue(out, r, row, focused)
	var text string
	var abandoned int
	if rewind := fe.db.RewindFor(row.Span); rewind != nil {
		abandoned = len(rewind.Abandoned)
	}
	switch abandoned {
	case 0:
		// The chain could not be walked with the payloads at hand: the
		// engine still recorded a rewind, so say so without a count.
		text = "rewound: the messages above are no longer part of the conversation"
	case 1:
		text = "rewound: 1 message above abandoned; the conversation resumes here"
	default:
		text = fmt.Sprintf("rewound: %d messages above abandoned; the conversation resumes here", abandoned)
	}
	fmt.Fprint(out, out.String(RewindMarker+" ").Foreground(termenv.ANSIYellow).Bold())
	fmt.Fprint(out, out.String(text).Foreground(termenv.ANSIYellow))
	fmt.Fprintln(out)
}

// renderSupersededStep collapses a message a rewind abandoned to a single
// struck, dimmed line: a marker, the message's first line (a prompt's or
// reply's text, a tool call's name and arguments), and how many lines are
// elided. The full content stays in the span's logs for the zoomed view;
// the transcript only needs to make unmistakable that the model no longer
// has it.
func (fe *frontendPretty) renderSupersededStep(out TermOutput, r *renderer, row *dagui.TraceRow, focused bool) {
	span := row.Span
	first, extra := fe.supersededSummary(r, span)
	if first == "" {
		// A message whose content has not arrived is omitted, as it is
		// when live; a nested span with nothing to say is not worth a row.
		return
	}
	fe.renderRowCue(out, r, row, focused)
	width := fe.contentWidth
	if width <= 0 {
		width = fe.window.Width
	}
	if width > 0 {
		// Leave room for the marker and the elision tail.
		first = clipPlain(first, max(width-2-len(" (+9999 lines)"), 1))
	}
	fmt.Fprint(out, out.String(SupersededMarker+" ").Foreground(termenv.ANSIBrightBlack))
	fmt.Fprint(out, out.String(first).Foreground(termenv.ANSIBrightBlack).CrossOut())
	if extra > 0 {
		fmt.Fprint(out, out.String(fmt.Sprintf(" (+%d lines)", extra)).Faint())
	}
	fmt.Fprintln(out)
}

// supersededSummary returns the plain first line of an abandoned span and
// the number of content lines elided after it. Tool calls summarize as their
// title; every other span summarizes as the first line of its logs, read
// from the rendered view so Markdown content (what prompts and replies
// stream) counts the same as terminal output.
func (fe *frontendPretty) supersededSummary(r *renderer, span *dagui.Span) (string, int) {
	if span.LLMTool != "" && span.LLMRole != "" {
		buf := new(strings.Builder)
		title := NewOutput(buf, termenv.WithProfile(termenv.Ascii))
		_ = r.renderSpan(title, span, span.Name)
		return strings.TrimSpace(buf.String()), 0
	}
	fe.requestLogsOnRender(span.ID)
	logs := fe.logs.Logs[span.ID]
	if logs == nil {
		if span.LLMRole == "" {
			return span.Name, 0
		}
		return "", 0
	}
	// Size the view to its content, as renderLogs does for an unbounded
	// row: terminal content renders nothing until it has a height.
	logs.SetHeight(logs.UsedHeight())
	prefix := ansi.Strip(logs.Prefix)
	lines := strings.Split(strings.TrimRight(logs.View(), "\n"), "\n")
	for i, line := range lines {
		plain := ansi.Strip(line)
		if i > 0 {
			plain = strings.TrimPrefix(plain, prefix)
		}
		if plain = strings.TrimSpace(plain); plain != "" {
			return plain, len(lines) - i - 1
		}
	}
	return "", 0
}

var statusOrder = []string{
	DotFilled,
	IconSuccess,
	IconCached,
	IconSkipped,
	DotEmpty,
}

var statusColors = map[string]termenv.Color{
	DotHalf:     termenv.ANSIYellow,
	IconCached:  termenv.ANSIBlue,
	IconSkipped: termenv.ANSIBrightBlack,
	IconFailure: termenv.ANSIRed,
	DotEmpty:    termenv.ANSIBrightBlack,
	DotFilled:   termenv.ANSIGreen,
	IconSuccess: termenv.ANSIGreen,
}

// brailleDots maps a count (0-8) to a Braille unicode character showing that many dots
// Braille patterns "pile up" from bottom to top, left to right
var brailleDots = []rune{
	' ',      // 0 dots: empty space
	'\u2840', // 1 dot:  ⡀ (bottom-left)
	'\u2844', // 2 dots: ⡄ (bottom-left, top-left)
	'\u2846', // 3 dots: ⡆ (bottom-left, top-left, middle-left)
	'\u2847', // 4 dots: ⡇ (left column full)
	'\u28C7', // 5 dots: ⣇ (left column + bottom-right)
	'\u28E7', // 6 dots: ⣧ (left column + bottom-right, top-right)
	'\u28F7', // 7 dots: ⣷ (left column + bottom-right, top-right, middle-right)
	'\u28FF', // 8 dots: ⣿ (all dots filled)
}

// renderRollUpDots renders a visual summary of child span states using pre-computed state
func (fe *frontendPretty) renderRollUpDots(out TermOutput, span *dagui.Span, row *dagui.TraceRow, prefix string, _ dagui.FrontendOpts) string {
	if !span.RollUpSpans {
		return ""
	}

	// The braille rollup is a visual density cue; an agent reading the output as
	// text gets nothing from it but noise, so skip it entirely.
	if fe.agentStyle() {
		return ""
	}

	// Use pre-computed state instead of computing on every frame
	state := span.RollUpState()
	if state == nil {
		return ""
	}

	// Calculate available width for dots
	// Account for: prefix + indent (2 spaces per depth) + toggler + space + span name (rough estimate)
	prefixWidth := lipgloss.Width(prefix)
	indentWidth := row.Depth * 2
	togglerWidth := 2 // toggler icon + space
	nameWidth := lipgloss.Width(span.Name)

	// Estimate width used by duration, metrics, status, effect summary
	// This is a rough estimate - duration ~10 chars, status ~10 chars
	extraWidth := 25

	usedWidth := prefixWidth + indentWidth + togglerWidth + nameWidth + extraWidth
	// Need at least some space for dots (minimum 5 characters for " " + 1 braille char)
	availableWidth := max(fe.contentWidth-usedWidth, 5)

	// Calculate total spans across all statuses
	totalSpans := state.SuccessCount + state.CachedCount + state.FailedCount +
		state.CanceledCount + state.RunningCount + state.PendingCount

	if totalSpans == 0 {
		return ""
	}

	// Each Braille char packs 8 dots. Calculate how many chars we can fit.
	// Reserve 1 char for spacing between groups.
	maxChars := availableWidth
	maxDots := maxChars * 8

	// Calculate scale factor: how many spans per dot
	// Start at 1:1, then scale up as needed (1:1, 2:1, 3:1, 4:1, 5:1, 10:1, etc.)
	scale := 1
	for totalSpans/scale > maxDots {
		if scale < 5 {
			scale++
		} else {
			scale = (scale/5 + 1) * 5 // Jump by 5s after reaching 5
		}
	}

	var result strings.Builder

	// Helper to render a group of dots with a given count and color
	renderGroup := func(count int, color termenv.Color) {
		if count == 0 {
			return
		}
		// Scale down the count
		dotCount := (count + scale - 1) / scale // Round up
		for i := 0; i < dotCount; i += 8 {
			dotsInChar := min(dotCount-i, 8)
			braille := string(brailleDots[dotsInChar])
			styled := out.String(braille).Foreground(color)
			result.WriteString(styled.String())
		}
	}

	// Show scale indicator if we're not at 1:1
	if scale > 1 {
		scaleIndicator := fmt.Sprintf("%d×", scale)
		styled := out.String(scaleIndicator).Foreground(termenv.ANSIBrightBlack).Faint()
		result.WriteString(styled.String())
	}

	// Render in order: success, cached, failed, canceled, running, pending
	// This creates a "settling" effect from right to left as tasks start and complete
	renderGroup(state.SuccessCount, termenv.ANSIGreen)
	renderGroup(state.CachedCount, termenv.ANSIBlue)
	renderGroup(state.FailedCount, termenv.ANSIRed)
	renderGroup(state.CanceledCount, termenv.ANSIBrightBlack)
	renderGroup(state.RunningCount, termenv.ANSIYellow)
	renderGroup(state.PendingCount, termenv.ANSIBrightBlack)

	return result.String()
}

// maxProgressItems caps how many per-item cells a single row may render
// before summarizing the remainder.
const maxProgressItems = 40

// progressTrackWidth is the fixed cell width of a single-item (1-D)
// progress track.
const progressTrackWidth = 12

// verticalEighths maps a fill level (1-8) to a block element rising from
// the bottom of the cell. Progress uses block elements rather than braille
// so the braille glyphs keep one meaning in the UI: span status (the
// spinner and roll-up dots).
var verticalEighths = []rune{
	' ', // 0: empty (unused; untouched items render level 1)
	'▁', // 1: ▁
	'▂', // 2: ▂
	'▃', // 3: ▃
	'▄', // 4: ▄
	'▅', // 5: ▅
	'▆', // 6: ▆
	'▇', // 7: ▇
	'█', // 8: █
}

// horizontalEighths maps a fill level (1-8) to a block element extending
// from the left of the cell.
var horizontalEighths = []rune{
	' ', // 0: empty
	'▏', // 1: ▏
	'▎', // 2: ▎
	'▍', // 3: ▍
	'▌', // 4: ▌
	'▋', // 5: ▋
	'▊', // 6: ▊
	'▉', // 7: ▉
	'█', // 8: █
}

// renderProgressBars renders the span's own streaming-progress state, plus
// an aggregate byte count. Multiple items render 2-D: one cell per item,
// filling bottom-up like a bar chart. A single item renders 1-D: a fixed
// track filling left-to-right, or just a climbing count when the total is
// unknown (e.g. a filesync's streaming diff). Descendants' progress is
// never merged in: each progress-carrying span renders as its own labeled
// row (revealed in the tree, or rolled up under a collapsed ancestor).
func (fe *frontendPretty) renderProgressBars(out TermOutput, span *dagui.Span) string {
	if !span.HasProgress() {
		return ""
	}
	items := span.Progress.Order

	var sb strings.Builder
	switch {
	case len(items) == 1 && items[0].Total > 0:
		fe.renderProgressTrack(out, &sb, items[0])
	case len(items) == 1:
		// indeterminate: only the climbing count below
	default:
		fe.renderProgressCells(out, &sb, items)
	}

	current, total := span.Progress.Totals()
	if unit := items[0].Unit; unit != "" && current > 0 {
		var summary string
		if unit == "bytes" {
			summary = humanizeBytes(current)
			if current < total {
				summary += "/" + humanizeBytes(total)
			}
		} else {
			summary = strconv.FormatInt(current, 10)
			if current < total {
				summary += "/" + strconv.FormatInt(total, 10)
			}
			summary += " " + unit
		}
		if sb.Len() > 0 {
			sb.WriteString(" ")
		}
		sb.WriteString(out.String(summary).String())
	}
	return sb.String()
}

// renderProgressCells renders one bottom-up filling cell per item.
func (fe *frontendPretty) renderProgressCells(out TermOutput, sb *strings.Builder, items []*dagui.ProgressItem) {
	shown := items
	if len(shown) > maxProgressItems {
		shown = shown[:maxProgressItems]
	}
	for _, item := range shown {
		level := 1
		if item.Total > 0 {
			level = int((item.Current*8 + item.Total - 1) / item.Total) // ceil
			level = max(min(level, 8), 1)
		}
		color := termenv.ANSIYellow
		switch {
		case item.Complete():
			color = termenv.ANSIGreen
		case item.Current == 0:
			color = termenv.ANSIBrightBlack
		}
		sb.WriteString(out.String(string(verticalEighths[level])).Foreground(color).String())
	}
	if rest := len(items) - len(shown); rest > 0 {
		sb.WriteString(out.String(fmt.Sprintf("+%d", rest)).String())
	}
}

// renderProgressTrack renders a single item as a fixed-width left-to-right
// track with eighth-cell resolution, in yellow (running) or green (complete).
func (fe *frontendPretty) renderProgressTrack(out TermOutput, sb *strings.Builder, item *dagui.ProgressItem) {
	eighths := int(item.Current * progressTrackWidth * 8 / item.Total)
	color := termenv.ANSIYellow
	if item.Complete() {
		color = termenv.ANSIGreen
	}
	sb.WriteString(progressTrack(out, progressTrackWidth, eighths, color, termenv.ANSIBrightBlack))
}

// progressTrack renders a fixed-width, left-to-right progress track with
// eighth-cell resolution: a track of width cells with eighths of them filled
// (0..width*8), drawn in the fill color over a solid track background.
//
// Painting the whole track as a background is what lets a partial boundary cell
// sit flush against the empty portion: its eighth-block is drawn in the fill
// color on the track background, so the block's unfilled remainder blends into
// the track instead of leaving a variable-width gap. Where color is unavailable
// the empty portion still renders as ░.
func progressTrack(out TermOutput, width, eighths int, fill, track termenv.Color) string {
	eighths = max(min(eighths, width*8), 0)
	full, rem := eighths/8, eighths%8
	var sb strings.Builder
	if full > 0 {
		sb.WriteString(out.String(strings.Repeat(string(horizontalEighths[8]), full)).Foreground(fill).Background(track).String())
	}
	if rem > 0 {
		sb.WriteString(out.String(string(horizontalEighths[rem])).Foreground(fill).Background(track).String())
	}
	if empty := width - full - min(rem, 1); empty > 0 {
		sb.WriteString(out.String(strings.Repeat("░", empty)).Foreground(track).Background(track).String())
	}
	return sb.String()
}

// statusIcon returns an icon indicating the span's status, and a bool
// indicating whether it's interesting enough to reveal at a summary level.
func (fe *frontendPretty) statusIcon(ctx tuist.Context, host statusIconHost, span *dagui.Span) (string, bool) {
	if span.IsRunningOrEffectsRunning() {
		if host == nil || fe.flowingMode() {
			return DotHalf, true
		}
		return host.RenderChildInline(ctx, host.spinnerForStatus(span.ID)), true
	} else if span.IsCached() {
		return IconCached, false
	} else if span.IsCanceled() {
		return IconSkipped, false
	} else if span.IsFailedOrCausedFailure() {
		return IconFailure, true
	} else if span.IsPending() {
		return DotEmpty, false
	} else {
		return IconSuccess, false
	}
}

func (fe *frontendPretty) renderToggler(out TermOutput, row *dagui.TraceRow, isFocused bool) {
	var icon termenv.Style
	if row.HasChildren || row.Span.ChildCount > 0 || row.Span.HasLogs {
		if row.Expanded {
			icon = out.String(CaretDownFilled).Foreground(termenv.ANSIBrightBlack)
		} else {
			icon = out.String(CaretRightFilled).Foreground(termenv.ANSIBrightBlack)
		}
	} else {
		// Use a placeholder symbol for items without children
		icon = out.String(DotFilled).Foreground(termenv.ANSIBrightBlack)
	}

	// Apply focus highlighting to chevron only
	if isFocused {
		icon = hl(icon.Foreground(statusColor(row.Span)))
	}
	fmt.Fprint(out, icon.String())
}

func (fe *frontendPretty) renderStatusIcon(ctx tuist.Context, out TermOutput, row *dagui.TraceRow, host statusIconHost) {
	// Then render the status icon (without focus highlighting)
	icon, _ := fe.statusIcon(ctx, host, row.Span)
	statusIcon := out.String(icon).Foreground(statusColor(row.Span))
	fmt.Fprint(out, statusIcon.String())
}

// renderDurationDynamic renders a span's duration. Running rows in flowing mode
// are deliberately inert: the whole over-tall frame flows into native terminal
// scrollback, where a ticking duration would force Tuist to redraw even when the
// row is off-screen. Viewport-clipped views keep using a self-updating
// DurationView; once a span stops, every view falls back to its static final
// duration.
func (fe *frontendPretty) renderDurationDynamic(ctx tuist.Context, out TermOutput, r *renderer, span *dagui.Span, host statusIconHost, space bool) {
	if fe.flowingMode() && span.IsRunningOrEffectsRunning() {
		return
	}
	if !fe.finalRender && host != nil && span.IsRunningOrEffectsRunning() {
		if space {
			fmt.Fprint(out, out.String(" "))
		}
		dv := host.durationForStatus(span.ID)
		dv.span = span
		fmt.Fprint(out, host.RenderChildInline(ctx, dv))
		return
	}
	r.renderDuration(out, span, space)
}

func (fe *frontendPretty) renderStatus(out TermOutput, span *dagui.Span) {
	if fe.flowingMode() && span.IsRunningOrEffectsRunning() {
		fmt.Fprint(out, out.String(" "))
		fmt.Fprint(out, out.String("RUNNING").Foreground(termenv.ANSIYellow))
	} else if span.CheckPassed {
		fmt.Fprint(out, out.String(" "))
		fmt.Fprint(out, out.String("OK").Foreground(termenv.ANSIGreen))
	} else if span.IsFailedOrCausedFailure() && !span.IsCanceled() {
		fmt.Fprint(out, out.String(" "))
		fmt.Fprint(out, out.String("ERROR").Foreground(termenv.ANSIRed))
		if len(span.ErrorOrigins.Spans()) > 0 && !fe.reportOnly && !fe.finalRender {
			color := termenv.ANSIBrightBlack
			focusedAnyOrigin := span.ErrorOrigins.Has(fe.FocusedSpan)
			if time.Since(fe.pressedKeyAt) < keypressDuration && focusedAnyOrigin {
				color = termenv.ANSIWhite
			}
			fmt.Fprintf(out, " %s %s",
				out.String("r").Foreground(color).Bold(),
				out.String("jump ↴").Foreground(color),
			)
		}
	} else if !span.IsRunningOrEffectsRunning() && span.IsCached() {
		fmt.Fprint(out, out.String(" "))
		fmt.Fprint(out, out.String("CACHED").Foreground(termenv.ANSIBlue))
	}
}

func (fe *frontendPretty) renderLogs(out TermOutput, r *renderer, row *dagui.TraceRow, logs *Vterm, height int, prefix string, focused bool) bool {
	logPrefix, trimPrefix := fe.logLinePrefixes(out, r, row, prefix, focused)
	logs.SetPrefix(logPrefix)
	if height <= 0 {
		height = logs.UsedHeight()
	}
	trimmed := logs.UsedHeight() - height
	if trimmed > 0 {
		fe.writeLogTrimHeader(out, trimPrefix, trimmed)
	}
	logs.SetHeight(height)
	view := logs.View()
	if view == "" {
		return false
	}
	// Give conversation turns their subtle content styling: the user's prompt
	// on a shaded background, thinking as dim italic, and failures in red. Plain
	// assistant replies and tool output are left untouched (no chrome at all).
	if styled, ok := fe.styleLLMMessageView(out, row.Span, logPrefix, view); ok {
		view = styled
	}
	fmt.Fprint(out, view)
	return true
}

// styleLLMMessageView applies pi-style per-role content styling to a rendered
// message Vterm view, returning the restyled view (and true) for the roles it
// handles. Failed messages render in red so a terminal agent failure remains
// visible in the conversation above the prompt. Otherwise the user's prompt is
// drawn on a theme-relative background padded to the content width;
// a message another agent sent renders as the same shaded block under a
// sender-attribution header; an engine lifecycle event collapses to a compact
// faint one-liner; and thinking is drawn dim and italic. Other roles -- the
// assistant's reply, tool calls -- are left verbatim, so this returns false
// for them.
func (fe *frontendPretty) styleLLMMessageView(out TermOutput, span *dagui.Span, logPrefix, view string) (string, bool) {
	if span.LLMRole == "" || span.LLMTool != "" {
		return "", false
	}
	failed := span.IsFailed() && !span.IsCanceled()
	user := span.LLMRole == telemetry.LLMRoleUser
	if !failed && !user && !span.LLMThinking {
		return "", false
	}

	width := fe.contentWidth
	if width <= 0 {
		width = fe.window.Width
	}
	// Line 0 renders inline after the row's shell cue column (renderStep), so
	// it has that much less room than the continuation lines, which carry the
	// same-width gutter inside the view. Padding it to the full width would
	// overflow the terminal by the cue: invisible while the live frame clips
	// it, but the exit render's unclipped lines would wrap.
	firstWidth := width
	if width > 0 && fe.shellTranscript() {
		firstWidth = max(width-ansi.StringWidth(logPrefix), 1)
	}

	if user && !failed {
		// Origin-carrying messages (hack/designs/agent-messaging.md §4.1) do
		// not read as the user's own words: an agent's message renders under
		// its sender's name, and an engine lifecycle event collapses to a
		// one-liner instead of a prompt bubble.
		switch {
		case span.LLMEventOriginMessage() && !isKittyImageLine(view):
			return fe.styleLLMEventView(out, view), true
		case span.LLMAgentOriginMessage():
			return fe.styleLLMAgentMessageView(out, span, logPrefix, view, width, firstWidth), true
		}
	}

	lines := strings.Split(strings.TrimSuffix(view, "\n"), "\n")
	var b strings.Builder
	for i, line := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		// Kitty placeholder foreground colors encode image IDs, not prose
		// styling. Keep those and their upload markers intact, though a user
		// prompt's image still sits on the prompt's shade.
		if isKittyImageLine(line) {
			if user && !failed {
				lineWidth := width
				if i == 0 {
					lineWidth = firstWidth
				}
				line = shadeKittyImageLine(line, fe.promptBackground.term, lineWidth)
			}
			b.WriteString(line)
			continue
		}
		// Strip existing SGR so the role styling owns the line. These messages
		// are prose, not richly formatted output, so nothing of value is lost.
		plain := ansi.Strip(line)
		switch {
		case failed:
			// Like thinking, a failed message's first line renders inline on the
			// already-indented title line. Continuations retain the plain message
			// gutter while only the error text itself is red.
			body := plain
			if i > 0 {
				body = strings.TrimPrefix(plain, ansi.Strip(logPrefix))
				b.WriteString(logPrefix)
			}
			b.WriteString(out.String(body).Foreground(termenv.ANSIRed).String())
		case user:
			padded := plain
			if lineWidth := width; lineWidth > 0 {
				if i == 0 {
					lineWidth = firstWidth
				}
				padded = padANSI(clipPlain(plain, lineWidth), lineWidth)
			}
			b.WriteString(out.String(padded).Background(fe.promptBackground.term).String())
		default:
			// Thinking: dim italic foreground, no background. The first line renders
			// inline on the already-indented title line (redraw omits the gutter on
			// line 0), so keep it flush -- only continuation lines carry the gutter.
			body := plain
			if i > 0 {
				body = strings.TrimPrefix(plain, ansi.Strip(logPrefix))
				b.WriteString(logPrefix)
			}
			b.WriteString(out.String(body).Foreground(termenv.ANSIBrightBlack).Italic().String())
		}
	}
	if strings.HasSuffix(view, "\n") {
		b.WriteByte('\n')
	}
	return b.String(), true
}

// styleLLMEventView collapses an engine lifecycle event message (EVENT
// origin) to a compact one-liner: the event's first line, faint, with a
// "(+N lines)" tail when the payload beneath it -- e.g. an idle worker's
// final reply -- is elided. The full text stays in the span's logs, so the
// zoomed view and ReadLogs remain the discovery path for the rest. The first
// line renders inline on the already-indented title line, like thinking.
func (fe *frontendPretty) styleLLMEventView(out TermOutput, view string) string {
	lines := strings.Split(strings.TrimSuffix(view, "\n"), "\n")
	first := strings.TrimRight(ansi.Strip(lines[0]), " ")
	var b strings.Builder
	b.WriteString(out.String(first).Foreground(termenv.ANSIBrightBlack).String())
	if extra := len(lines) - 1; extra > 0 {
		b.WriteString(out.String(fmt.Sprintf(" (+%d lines)", extra)).Faint().String())
	}
	if strings.HasSuffix(view, "\n") {
		b.WriteByte('\n')
	}
	return b.String()
}

// styleLLMAgentMessageView renders a message another agent sent (AGENT
// origin) as a sender-attributed block: an attribution header naming the
// sender (plus the message's ref, or the ref it replies to), above the
// message body on the same shaded background as a user prompt. The shading
// still says "this steered the turn"; the header stops it from reading as
// something the user typed (the P3 pitfall in
// hack/designs/agent-messaging.md).
//
// The header takes the inline position on the title line, so the body's
// first line -- which rendered inline for plain user prompts -- moves down a
// row and gains the message gutter the continuation lines already carry.
// headerWidth is the room left on that title line (see styleLLMMessageView).
func (fe *frontendPretty) styleLLMAgentMessageView(out TermOutput, span *dagui.Span, logPrefix, view string, width, headerWidth int) string {
	shade := fe.promptBackground.term
	name := span.LLMOriginAgentName
	if name == "" {
		name = "agent"
	}
	detail := span.LLMOriginRef
	if span.LLMOriginReplyTo != "" {
		detail = "↩ " + span.LLMOriginReplyTo
	}

	var b strings.Builder
	plainHeader := name
	if detail != "" {
		plainHeader += " " + detail
	}
	if headerWidth > 0 && lipgloss.Width(plainHeader) > headerWidth {
		// Too narrow for the styled split: fall back to one clipped segment.
		b.WriteString(out.String(padANSI(clipPlain(plainHeader, headerWidth), headerWidth)).Faint().Background(shade).String())
	} else {
		rest := ""
		if detail != "" {
			rest = " " + detail
		}
		if headerWidth > 0 {
			rest = padANSI(rest, headerWidth-lipgloss.Width(name))
		}
		b.WriteString(out.String(name).Bold().Foreground(termenv.ANSICyan).Background(shade).String())
		b.WriteString(out.String(rest).Faint().Background(shade).String())
	}

	gutter := ansi.Strip(logPrefix)
	lines := strings.Split(strings.TrimSuffix(view, "\n"), "\n")
	for i, line := range lines {
		b.WriteByte('\n')
		if isKittyImageLine(line) {
			if i == 0 {
				line = logPrefix + line
			}
			b.WriteString(shadeKittyImageLine(line, shade, width))
			continue
		}
		// Strip existing SGR so the role styling owns the line, as for user
		// prompts.
		plain := ansi.Strip(line)
		if i == 0 {
			// The body's first line rendered inline for plain user prompts and
			// so carries no gutter; demoted beneath the header it needs one to
			// line up with its continuations.
			plain = gutter + plain
		}
		if width > 0 {
			plain = padANSI(clipPlain(plain, width), width)
		}
		b.WriteString(out.String(plain).Background(shade).String())
	}
	if strings.HasSuffix(view, "\n") {
		b.WriteByte('\n')
	}
	return b.String()
}

// logLinePrefixes builds the per-line prefix applied to a row's inline log
// Vterm (logPrefix) and the prefix for its "N lines hidden" trim header
// (trimPrefix). Returned as plain strings so a LogsView can be cached on them:
// the strings encode the row's indent, status colour, and focus, so any change
// that would alter the rendered logs shows up as a different prefix.
func (fe *frontendPretty) logLinePrefixes(out TermOutput, r *renderer, row *dagui.TraceRow, prefix string, focused bool) (logPrefix, trimPrefix string) {
	span := row.Span
	pipe := out.String(VertBoldBar).Foreground(restrainedStatusColor(span))
	dashed := out.String(VertBoldDash3).Foreground(restrainedStatusColor(span))
	if focused {
		pipe = hl(pipe)
		dashed = hl(dashed)
	}

	// Conversation messages read as a transcript, not a span tree: drop the
	// bold pipe gutter in favour of a plain indent so the body sits flush like
	// prose. Only LLM message rows are affected; the regular tree keeps its
	// pipe. Tool-call output keeps a quiet gutter so its result stays visually
	// attached to the call.
	llmMessage := span.LLMRole != ""
	if llmMessage {
		gutter := "  "
		if span.LLMTool != "" {
			gutter = out.String(VertDash3 + " ").Foreground(termenv.ANSIBrightBlack).Faint().String()
		}
		pipe = out.String(gutter)
		dashed = out.String(gutter)
	}

	// In shell mode the step title is drawn with a two-cell indent after
	// fancyIndent (the focus prompt "❯ ", or two spaces when unfocused; see
	// renderStep). A tool call's output is a separate block beneath the title,
	// so its gutter has to match that indent to line up under the faint dot
	// printed in front of the tool name, rather than sitting two columns to its
	// left. Plain messages (the assistant's reply, thinking, the user's prompt)
	// render their first line inline on the already-indented title line and
	// flow their continuation lines through this same gutter, so they must NOT
	// get the extra indent -- otherwise every line but the first shifts right.
	shellIndent := ""
	if fe.shellToolRow(row) {
		shellIndent = "  "
	}

	if row.Depth == -1 {
		// clear prefix when zoomed
		logPrefix = prefix
	} else {
		pipeBuf := new(strings.Builder)
		fmt.Fprint(pipeBuf, prefix)
		indentOut := NewOutput(pipeBuf, termenv.WithProfile(fe.profile))
		r.fancyIndent(indentOut, row, false, false)
		fmt.Fprint(indentOut, shellIndent)
		fmt.Fprint(indentOut, pipe)
		if !llmMessage {
			fmt.Fprint(indentOut, out.String(" "))
		}
		logPrefix = pipeBuf.String()
	}

	trimBuf := new(strings.Builder)
	fmt.Fprint(trimBuf, prefix)
	trimOut := NewOutput(trimBuf, termenv.WithProfile(fe.profile))
	r.fancyIndent(trimOut, row, false, false)
	fmt.Fprint(trimOut, shellIndent)
	fmt.Fprint(trimOut, dashed)
	if !llmMessage {
		fmt.Fprint(trimOut, out.String(" "))
	}
	trimPrefix = trimBuf.String()
	return logPrefix, trimPrefix
}

// writeLogTrimHeader writes the "...N lines hidden..." marker shown above a
// truncated inline log Vterm.
func (fe *frontendPretty) writeLogTrimHeader(out TermOutput, trimPrefix string, trimmed int) {
	fmt.Fprint(out, trimPrefix)
	fmt.Fprint(out, out.String("...").Foreground(termenv.ANSIBrightBlack))
	fmt.Fprintf(out, out.String("%d").Foreground(termenv.ANSIBrightBlack).Bold().String(), trimmed)
	fmt.Fprintln(out, out.String(" lines hidden...").Foreground(termenv.ANSIBrightBlack))
}

// ---------- pretty logs (unchanged) -----------------------------------------

type prettyLogs struct {
	DB             *dagui.DB
	Logs           map[dagui.SpanID]*Vterm
	ToolArgs       map[dagui.SpanID]*Vterm
	PrefixWriters  map[dagui.SpanID]*multiprefixw.Writer
	LogWidth       int
	SawEOF         map[dagui.SpanID]bool
	Profile        termenv.Profile
	Output         TermOutput
	Images         *kittyImages
	tableRuleColor termenv.Color
	// markTimes reports whether a span's log notes when each line was
	// written, to be split by time (Vterm.MarkTime); nil for none.
	markTimes func(dagui.SpanID) bool
}

// markTime notes, if the span's log keeps times, that what is written to it
// next was logged when rec was.
func (l *prettyLogs) markTime(spanID dagui.SpanID, rec sdklog.Record) {
	if l.markTimes != nil && l.markTimes(spanID) {
		l.spanLogs(spanID).MarkTime(logRecordTime(rec))
	}
}

func newPrettyLogs(profile termenv.Profile, db *dagui.DB) *prettyLogs {
	return &prettyLogs{
		DB:            db,
		Logs:          make(map[dagui.SpanID]*Vterm),
		ToolArgs:      make(map[dagui.SpanID]*Vterm),
		PrefixWriters: make(map[dagui.SpanID]*multiprefixw.Writer),
		LogWidth:      -1,
		Profile:       profile,
		SawEOF:        make(map[dagui.SpanID]bool),
		Output:        termenv.NewOutput(io.Discard, termenv.WithProfile(profile)),
	}
}

func (l *prettyLogs) Export(ctx context.Context, logs []sdklog.Record) error {
	for _, log := range logs {
		body, isText := dagui.LogBodyString(log)
		if !isText {
			continue
		}
		// Check for Markdown content type
		contentType := ""
		eof := false
		verbose := false
		global := false
		for attr := range log.WalkAttributes {
			switch attr.Key {
			case telemetry.ContentTypeAttr:
				contentType, _ = dagui.LogValueString(attr.Value)
			case telemetry.StdioEOFAttr:
				eof, _ = dagui.LogValueBool(attr.Value)
			case telemetry.LogsGlobalAttr:
				global, _ = dagui.LogValueBool(attr.Value)
			case telemetry.LogsVerboseAttr:
				verbose, _ = dagui.LogValueBool(attr.Value)
			}
		}

		spanID := l.DB.LogTargetSpanID(log)
		if !spanID.IsValid() {
			continue
		}
		if eof && spanID.IsValid() {
			l.SawEOF[spanID] = true
			continue
		}

		media, isMedia := dagui.ParseMediaRecord(log)
		pw, rollUpID, rolledUp := l.findRollUpSpan(spanID)
		// Skip the prefixed roll-up copy when the record is keyed to the
		// roll-up span itself -- e.g. 'dagger trace' re-keys descendant
		// fetches onto the span they were fetched for -- since the raw write
		// below already lands in that same span's vterm; prefixing a second
		// copy would double every line.
		if rolledUp && rollUpID != spanID && !verbose && !global {
			var context string
			span, ok := l.DB.Spans.Map[spanID]
			if ok {
				context = l.extractSpanContext(span)
			} else {
				context = spanID.String()
			}
			pw.Prefix = l.Output.String("["+context+"]").Foreground(termenv.ANSICyan).String() + " "
			if isMedia {
				l.spanLogs(rollUpID).WriteMedia(media, pw.Prefix+body)
			} else {
				l.markTime(rollUpID, log)
				fmt.Fprint(pw, body)
			}
		}

		l.markTime(spanID, log)
		vterm := l.spanLogs(spanID)
		if isMedia {
			vterm.WriteMedia(media, body)
			continue
		}
		if contentType == "application/json" {
			if span := l.DB.Spans.Map[spanID]; span != nil && span.LLMRole != "" && span.LLMTool != "" {
				vterm = l.spanToolArgs(spanID)
			}
		}
		switch contentType {
		case "text/markdown":
			_, _ = vterm.WriteMarkdown([]byte(body))
		case "text/x-diff":
			_, _ = vterm.WriteDiff([]byte(body))
		default:
			_, _ = fmt.Fprint(vterm, body)
		}
	}
	return nil
}

// logRecordTime is when a log record was emitted, or failing that observed.
func logRecordTime(rec sdklog.Record) time.Time {
	if t := rec.Timestamp(); !t.IsZero() {
		return t
	}
	return rec.ObservedTimestamp()
}

func (l *prettyLogs) flushResolvedLogsForSpan(spanID dagui.SpanID) bool {
	logs := l.DB.DrainResolvedLogs(spanID)
	if len(logs) == 0 {
		return false
	}
	_ = l.Export(context.Background(), logs)
	return true
}

// extractSpanContext extracts a meaningful context label from a span
func (l *prettyLogs) extractSpanContext(span *dagui.Span) string {
	call := span.Call()
	if call == nil {
		return span.Name
	}

	// Handle withExec: extract first argument (the command)
	if call.Field == "withExec" {
		if len(call.Args) > 0 && call.Args[0].Name == "args" {
			// The args value is a list literal
			if argList := call.Args[0].Value.GetList(); argList != nil {
				if len(argList.Values) > 0 {
					// Extract just the command name (first element of the list)
					cmd := argList.Values[0].GetString_()
					if cmd != "" {
						return cmd
					}
				}
			}
		}
		return "exec"
	}

	// For function calls, use the function name
	if call.Field != "" {
		return call.Field
	}

	// Fallback to span name
	return span.Name
}

func (l *prettyLogs) findRollUpSpan(origID dagui.SpanID) (*multiprefixw.Writer, dagui.SpanID, bool) {
	id, ok := l.rollUpSpanOf(origID)
	if !ok {
		return nil, dagui.SpanID{}, false
	}
	// Found a roll-up span; find-or-create a prefixed writer for it.
	pw, found := l.PrefixWriters[id]
	if !found {
		vterm := l.spanLogs(id)
		pw = multiprefixw.New(vterm)
		l.PrefixWriters[id] = pw
	}
	return pw, id, true
}

// rollUpSpanOf finds the span rolling up origID's logs, if any: origID or
// its nearest RollUpLogs ancestor, short of a boundary, an encapsulating or
// internal span, or a span it does not know yet.
func (l *prettyLogs) rollUpSpanOf(origID dagui.SpanID) (dagui.SpanID, bool) {
	id := origID
	for {
		span := l.DB.Spans.Map[id]
		if span == nil {
			break
		}
		if span.Boundary || span.Encapsulate || span.Internal {
			break
		}
		if span.RollUpLogs {
			return id, true
		}
		if span.ParentID.IsValid() {
			// Keep walking upward
			id = span.ParentID
		} else {
			break
		}
	}
	return dagui.SpanID{}, false
}

// placement is where Export renders rec (see LogPlacement).
func (l *prettyLogs) placement(rec sdklog.Record) LogPlacement {
	spanID := l.DB.LogTargetSpanID(rec)
	if !spanID.IsValid() {
		return LogPlacement{}
	}
	p := LogPlacement{Span: spanID}
	var verbose, global bool
	var contentType string
	for attr := range rec.WalkAttributes {
		switch attr.Key {
		case telemetry.ContentTypeAttr:
			contentType, _ = dagui.LogValueString(attr.Value)
		case telemetry.LogsGlobalAttr:
			global, _ = dagui.LogValueBool(attr.Value)
		case telemetry.LogsVerboseAttr:
			verbose, _ = dagui.LogValueBool(attr.Value)
		}
	}
	if rollUp, ok := l.rollUpSpanOf(spanID); ok && rollUp != spanID && !verbose && !global {
		p.RollUp = rollUp
	}
	if contentType == "application/json" {
		if span := l.DB.Spans.Map[spanID]; span != nil && span.LLMRole != "" && span.LLMTool != "" {
			_, isMedia := dagui.ParseMediaRecord(rec)
			p.ToolArgs = !isMedia
		}
	}
	return p
}

func (l *prettyLogs) spanLogs(spanID dagui.SpanID) *Vterm {
	term, found := l.Logs[spanID]
	if !found {
		term = NewVterm(l.Profile)
		term.setMarkdownTableRuleColor(l.tableRuleColor)
		term.images = l.Images
		if l.LogWidth > -1 {
			term.SetWidth(l.LogWidth)
		}
		l.Logs[spanID] = term
	}
	return term
}

func (l *prettyLogs) spanToolArgs(spanID dagui.SpanID) *Vterm {
	term, found := l.ToolArgs[spanID]
	if !found {
		term = NewVterm(l.Profile)
		term.setMarkdownTableRuleColor(l.tableRuleColor)
		if l.LogWidth > -1 {
			term.SetWidth(l.LogWidth)
		}
		l.ToolArgs[spanID] = term
	}
	return term
}

func (l *prettyLogs) setTableRuleColor(color termenv.Color) {
	if color == l.tableRuleColor {
		return
	}
	l.tableRuleColor = color
	for _, vt := range l.Logs {
		vt.setMarkdownTableRuleColor(color)
	}
	for _, vt := range l.ToolArgs {
		vt.setMarkdownTableRuleColor(color)
	}
}

func (l *prettyLogs) SetWidth(width int) {
	l.LogWidth = width
	for _, vt := range l.Logs {
		vt.SetWidth(width)
	}
	for _, vt := range l.ToolArgs {
		vt.SetWidth(width)
	}
}

func (l *prettyLogs) Shutdown(ctx context.Context) error {
	return nil
}

func findTTYs() (in io.Reader, out io.Writer) {
	if term.IsTerminal(int(os.Stdin.Fd())) {
		in = os.Stdin
	}
	for _, f := range []*os.File{os.Stderr, os.Stdout} {
		if term.IsTerminal(int(f.Fd())) {
			out = f
			break
		}
	}
	return
}

// TermOutput is an interface that captures the methods we need from termenv.Output
type TermOutput interface {
	io.Writer
	String(...string) termenv.Style
	ColorProfile() termenv.Profile
}

// The engine's git push approval (engine/server/git_push.go) asks "Allow
// force-push to <remote> @ <ref>?" for forced updates, and its bare question
// (what approvals render) reads "Force-push to <remote> @ <ref>?". Matching
// only the prefix keeps a remote or ref that happens to contain the phrase
// unflagged.
const (
	forcePushPhrase       = "force-push"
	forcePushPromptPrefix = "Allow " + forcePushPhrase + " "
	forcePushAction       = "Force-push"
)

func (fe *frontendPretty) handlePromptBool(ctx context.Context, title, message string, dest *bool) error {
	return fe.handleForm(ctx, func() *huh.Form {
		field := NewExplicitConfirm("Yes", "No", dest).Title(title)
		if title == "" {
			// A self-contained question needs no separate Markdown description.
			field.Title(message).Inline(true)
			if strings.HasPrefix(message, forcePushPromptPrefix) {
				field.Danger(forcePushPhrase)
			}
		} else if message == "" {
			field.Inline(true)
		} else {
			field.Description(strings.TrimSpace((&Markdown{Content: message, Width: fe.window.Width, TableRuleColor: fe.logs.tableRuleColor}).View()))
		}
		return huh.NewForm(huh.NewGroup(field))
	})
}

func (fe *frontendPretty) handlePromptString(ctx context.Context, title, message string, dest *string) error {
	form := NewForm(
		huh.NewGroup(
			huh.NewInput().
				Title(title).
				Description(strings.TrimSpace((&Markdown{
					Content:        message,
					TableRuleColor: fe.logs.tableRuleColor,
					Width:          fe.window.Width,
				}).View())).
				Value(dest),
		),
	)
	// Not HandleForm: HandlePrompt has already notified with the prompt text.
	return fe.handleForm(ctx, func() *huh.Form { return form })
}

func handleTelemetryErrorOutput(w io.Writer, to TermOutput, err error) {
	if err != nil {
		fmt.Fprintf(w, "%s - %s\n(%s)\n", to.String("WARN").Foreground(termenv.ANSIYellow), "failures detected while emitting telemetry. trace information incomplete", err.Error())
		fmt.Fprintln(w)
	}
}

var (
	ANSIBlack         = lipgloss.Black
	ANSIRed           = lipgloss.Red
	ANSIGreen         = lipgloss.Green
	ANSIYellow        = lipgloss.Yellow
	ANSIBlue          = lipgloss.Blue
	ANSIMagenta       = lipgloss.Magenta
	ANSICyan          = lipgloss.Cyan
	ANSIWhite         = lipgloss.White
	ANSIBrightBlack   = lipgloss.BrightBlack
	ANSIBrightRed     = lipgloss.BrightRed
	ANSIBrightGreen   = lipgloss.BrightGreen
	ANSIBrightYellow  = lipgloss.BrightYellow
	ANSIBrightBlue    = lipgloss.BrightBlue
	ANSIBrightMagenta = lipgloss.BrightMagenta
	ANSIBrightCyan    = lipgloss.BrightCyan
	ANSIBrightWhite   = lipgloss.BrightWhite
)
