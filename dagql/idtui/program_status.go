package idtui

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"os"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/vito/tuist"

	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/engine/session/prompt"
)

// Program status (OSC 7501, https://www.superlogical.com/rex/docs/build/program-status):
// the TUI tells the terminal what its agents are doing -- working, blocked on
// the user, done or failed -- so a terminal (or a multiplexer like Rex and its
// clients) can show every agent on a board without scraping the screen. Claude
// Code reports the same records as app=claude-code; Dagger reports app=dagger.
//
// Records, one per id, each report replacing its record whole:
//
//   - The root record (no id) is the session: its primary agent (the first
//     top-level agent of the live session), unless something needs the user
//     -- a pending approval anywhere, or a prompt or form -- in which case it
//     is blocked on that. Its title is the session title, once there is one.
//   - Every other live agent gets a record whose id is its path from the
//     primary agent: a staff worker of the primary is "<worker>", a worker of
//     that worker "<worker>/<sub-worker>", and another top-level agent and
//     its workers hang off the root the same way. Segments are the agents'
//     runtime handles, sanitized (and hashed when that is not enough) to the
//     spec's [A-Za-z0-9_.+-] alphabet and kept short enough for 8 levels to
//     fit the 128-byte id limit.
//
// Agent states map to records as RUNNING -> working, WAITING_INPUT -> blocked
// (permission when the agent has an approval pending, question otherwise),
// IDLE -> done after a turn this session watched end (idle otherwise),
// FAILED -> error, PAUSED -> idle; a STOPPED agent's record is cleared. A
// session without live agents reports nothing, and the session's end clears
// every record (state=clear with no id).
//
// DAGGER_TUI_PROGRAM_STATUS selects whether to report:
//
//	auto (default)  ask the terminal first (OSC 7501 ; ?, then DA1), once
//	                there is an agent to report: report only if it answers
//	                the query before DA1. Inside tmux or screen the answer
//	                cannot come back, so auto never reports there.
//	on              report without asking (through tmux/screen passthrough)
//	off             never report
//
// Like desktop notifications, records are only written to a real terminal,
// never in report, plain, console or trace-replay mode.
const programStatusEnvVar = "DAGGER_TUI_PROGRAM_STATUS"

// programStatusApp identifies Dagger's records (the spec's `app` key).
const programStatusApp = "dagger"

const (
	// Text limits. The spec caps title at 192 and msg at 2048 decoded bytes;
	// both are also kept to a short line, like notifications.
	maxStatusTitleRunes = maxNotifyTitleRunes
	maxStatusTitleBytes = 192
	maxStatusMsgRunes   = maxNotifyBodyRunes
	maxStatusMsgBytes   = 2048

	// maxStatusSegment keeps 8 id levels within the spec's 128 bytes:
	// 8*15 + 7 separators = 127.
	maxStatusSegment = 15
	maxStatusDepth   = 8
)

type programStatusMode int

const (
	statusModeOff programStatusMode = iota
	statusModeAuto
	statusModeOn
)

func detectProgramStatusMode(getenv func(string) string) programStatusMode {
	switch strings.ToLower(strings.TrimSpace(getenv(programStatusEnvVar))) {
	case "on", "always", "1", "true", "yes":
		return statusModeOn
	case "off", "never", "none", "disabled", "0", "false", "no":
		return statusModeOff
	default:
		if getenv("TERM") == "dumb" {
			return statusModeOff
		}
		return statusModeAuto
	}
}

// Program status states and blocked kinds, as the spec spells them.
const (
	statusIdle    = "idle"
	statusWorking = "working"
	statusDone    = "done"
	statusBlocked = "blocked"
	statusError   = "error"

	statusKindPermission = "permission"
	statusKindQuestion   = "question"
	statusKindAuth       = "auth"
)

// statusRecord is one record to report.
type statusRecord struct {
	// ID is the record's path; empty for the root record.
	ID    string
	State string
	// Kind is what a blocked record waits for; ignored otherwise.
	Kind  string
	Title string
	Msg   string
}

// body renders the record as the report's body: key=value pairs, free text
// sanitized (no control or format characters, one line), capped and base64
// encoded. app is repeated in every report, since a report replaces its
// record whole.
func (r statusRecord) body() string {
	pairs := []string{"state=" + r.State}
	if r.State == statusBlocked && r.Kind != "" {
		pairs = append(pairs, "kind="+r.Kind)
	}
	if r.ID != "" {
		pairs = append(pairs, "id="+r.ID)
	}
	pairs = append(pairs, "app="+programStatusApp)
	if title := capStatusText(r.Title, maxStatusTitleRunes, maxStatusTitleBytes); title != "" {
		pairs = append(pairs, "title="+base64.StdEncoding.EncodeToString([]byte(title)))
	}
	if msg := capStatusText(r.Msg, maxStatusMsgRunes, maxStatusMsgBytes); msg != "" {
		pairs = append(pairs, "msg="+base64.StdEncoding.EncodeToString([]byte(msg)))
	}
	return strings.Join(pairs, ":")
}

// clearStatusBody removes the record at id and every record beneath it; with
// no id, every record on the terminal.
func clearStatusBody(id string) string {
	if id == "" {
		return "state=clear"
	}
	return "state=clear:id=" + id
}

// programStatusQuery asks a terminal whether it supports program status.
const programStatusQuery = "\x1b]7501;?\x1b\\"

// encodeProgramStatus frames a report body as an OSC 7501 sequence.
func encodeProgramStatus(body string) string {
	return "\x1b]7501;" + body + "\x1b\\"
}

// isProgramStatusReply reports whether an OSC Ultraviolet could not decode
// is a terminal's answer to programStatusQuery ("OSC 7501 ; ? ..." ).
func isProgramStatusReply(raw string) bool {
	raw = strings.TrimPrefix(raw, "\x1b]")
	raw = strings.TrimPrefix(raw, "\x9d")
	return strings.HasPrefix(raw, "7501;?")
}

// capStatusText sanitizes free text like a notification (dropping control
// and format characters, which the spec refuses, and collapsing whitespace
// to keep one line), then caps it at maxBytes of UTF-8 as well as maxRunes.
func capStatusText(s string, maxRunes, maxBytes int) string {
	s = sanitizeNotifyText(s, maxRunes)
	if len(s) <= maxBytes {
		return s
	}
	const ellipsis = "…"
	cut := maxBytes - len(ellipsis)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.TrimRight(s[:cut], " ") + ellipsis
}

// statusIDSegment turns an agent's runtime handle into an id segment: the
// handle itself when it already fits the spec's alphabet and our length cap,
// else a sanitized prefix and a hash of the whole handle, so distinct handles
// stay distinct.
func statusIDSegment(handle string) string {
	var clean strings.Builder
	for _, r := range handle {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '_', r == '.', r == '+', r == '-':
			clean.WriteRune(r)
		}
	}
	seg := clean.String()
	if seg == handle && seg != "" && len(seg) <= maxStatusSegment {
		return seg
	}
	sum := sha256.Sum256([]byte(handle))
	hash := hex.EncodeToString(sum[:])[:8]
	// prefix + "-" + 8 hex characters fits maxStatusSegment.
	prefix := strings.Trim(seg[:min(len(seg), maxStatusSegment-len(hash)-1)], "-.")
	if prefix == "" {
		return hash
	}
	return prefix + "-" + hash
}

// statusProbe is where feature detection stands.
type statusProbe int

const (
	probeNotSent statusProbe = iota
	probePending
	probeSupported
	probeUnsupported
)

// programStatus reports records to the terminal. Reports come from the UI
// goroutine, but the terminal's Start (which re-asserts them after a
// foreground command had the terminal) runs elsewhere, so it is guarded by mu.
type programStatus struct {
	mu    sync.Mutex
	mode  programStatusMode
	mux   notifyMux
	write func(string)

	// owned is set while the TUI has the terminal: only then can a probe's
	// reply reach us rather than a foreground command.
	owned bool
	probe statusProbe
	// da1Pending counts DA1 replies still to come for our probes, which
	// are swallowed rather than handed to the UI.
	da1Pending int

	// want is every record the session should have, by id (the root at "");
	// sent is what the terminal was last told. Bodies are compared, so an
	// unchanged record is never re-sent.
	want map[string]string
	sent map[string]string
	// ended stops reporting once the session's records have been cleared.
	ended bool

	// agentStates and turnEnded track each agent (by handle) across
	// rosters, to tell a turn that just ended (done) from an agent that was
	// already idle when first seen. UI goroutine only.
	agentStates map[string]string
	turnEnded   map[string]bool
}

// newProgramStatus returns nil when the environment disables program status
// reports.
func newProgramStatus(getenv func(string) string, mux notifyMux, write func(string)) *programStatus {
	mode := detectProgramStatusMode(getenv)
	if mode == statusModeAuto && mux != muxNone {
		// The probe's reply would go to the multiplexer, never to us.
		mode = statusModeOff
	}
	if mode == statusModeOff {
		return nil
	}
	return &programStatus{
		mode:        mode,
		mux:         mux,
		write:       write,
		want:        map[string]string{},
		sent:        map[string]string{},
		agentStates: map[string]string{},
		turnEnded:   map[string]bool{},
	}
}

func (s *programStatus) reporting() bool {
	return !s.ended && (s.mode == statusModeOn || s.probe == probeSupported)
}

func (s *programStatus) writeBody(body string) {
	s.write(wrapForMux(s.mux, encodeProgramStatus(body)))
}

// started runs whenever the TUI (re)takes the terminal. Back from a
// foreground command, it re-asserts every record, since that command may
// have reported over them.
func (s *programStatus) started() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.owned = true
	if s.probeLocked() || !s.reporting() {
		return
	}
	s.sent = map[string]string{}
	s.flushLocked()
}

// stopped runs before the TUI hands the terminal to a foreground command.
func (s *programStatus) stopped() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.owned = false
}

// probeLocked asks the terminal whether it supports program status, the
// first time there is something to report (so a session without agents
// never sends a thing) and the TUI has the terminal. Reports whether it
// asked.
func (s *programStatus) probeLocked() bool {
	if s.mode != statusModeAuto || s.probe != probeNotSent || !s.owned || len(s.want) == 0 {
		return false
	}
	s.probe = probePending
	s.da1Pending++
	s.write(programStatusQuery + ansi.RequestPrimaryDeviceAttributes)
	return true
}

// handleReply consumes the replies to the probe, reporting whether ev was
// one.
func (s *programStatus) handleReply(ev uv.Event) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch ev := ev.(type) {
	case uv.UnknownOscEvent:
		if !isProgramStatusReply(string(ev)) {
			return false
		}
		if s.probe == probePending {
			s.probe = probeSupported
			s.flushLocked()
		}
		return true
	case uv.PrimaryDeviceAttributesEvent:
		if s.da1Pending == 0 {
			return false
		}
		s.da1Pending--
		if s.probe == probePending {
			// DA1 came first: every terminal answers it, so one that
			// supported the query would have answered that before.
			s.probe = probeUnsupported
		}
		return true
	}
	return false
}

// set makes records the session's records, reporting what changed.
func (s *programStatus) set(records []statusRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return
	}
	want := make(map[string]string, len(records))
	for _, r := range records {
		want[r.ID] = r.body()
	}
	s.want = want
	if !s.probeLocked() {
		s.flushLocked()
	}
}

// flushLocked brings the terminal's records in line with want.
func (s *programStatus) flushLocked() {
	if !s.reporting() {
		return
	}
	if len(s.want) == 0 {
		if len(s.sent) > 0 {
			s.writeBody(clearStatusBody(""))
			s.sent = map[string]string{}
		}
		return
	}
	// Clears first, so that what is sent next stays. Clearing a record also
	// removes the records beneath it: forget those too, so any still wanted
	// are sent again.
	var gone []string
	for id := range s.sent {
		if _, ok := s.want[id]; !ok {
			gone = append(gone, id)
		}
	}
	sortStatusIDs(gone)
	for _, id := range gone {
		if _, ok := s.sent[id]; !ok {
			continue // already cleared with its parent
		}
		s.writeBody(clearStatusBody(id))
		for sent := range s.sent {
			if sent == id || strings.HasPrefix(sent, id+"/") {
				delete(s.sent, sent)
			}
		}
	}
	ids := make([]string, 0, len(s.want))
	for id := range s.want {
		ids = append(ids, id)
	}
	sortStatusIDs(ids)
	for _, id := range ids {
		body := s.want[id]
		if s.sent[id] == body {
			continue
		}
		s.writeBody(body)
		s.sent[id] = body
	}
}

// sortStatusIDs orders ids parents first (the root, "", sorts first).
func sortStatusIDs(ids []string) {
	slices.SortFunc(ids, func(a, b string) int {
		if da, db := strings.Count(a, "/"), strings.Count(b, "/"); da != db {
			return da - db
		}
		return strings.Compare(a, b)
	})
}

// end clears every record the session reported, once it is over.
func (s *programStatus) end() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return
	}
	if s.reporting() && len(s.sent) > 0 {
		s.writeBody(clearStatusBody(""))
	}
	s.ended = true
	s.want, s.sent = nil, nil
}

// newTerminalProgramStatus sets up program status for a frontend's terminal:
// like notifications, only a real terminal attached to a TTY gets it.
func newTerminalProgramStatus(term tuist.Terminal, realTerminal bool) *programStatus {
	if !realTerminal {
		return nil
	}
	if _, out := findTTYs(); out == nil {
		return nil
	}
	return newProgramStatus(os.Getenv, detectNotifyMux(os.Getenv), term.WriteString)
}

// programBlock is what a prompt or form blocks the session on.
type programBlock struct {
	kind string
	msg  string
}

// promptBlock classifies a prompt: a yes/no question asks permission, a
// string prompt asks a question, unless it is clearly after a credential.
func promptBlock(isBool bool, title, prompt string) programBlock {
	block := programBlock{kind: statusKindQuestion, msg: promptNotifyBody(title, prompt)}
	switch {
	case isBool:
		block.kind = statusKindPermission
	case looksLikeCredentialPrompt(title + " " + prompt):
		block.kind = statusKindAuth
	}
	return block
}

// formInitHook runs onInit once huh has initialized a form, which it does
// on the form's first render: only then does the form render its fields.
type formInitHook struct {
	tea.Model
	onInit func()
}

func (m *formInitHook) Init() tea.Cmd {
	cmd := m.Model.Init()
	m.onInit()
	return cmd
}

func (m *formInitHook) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd
	m.Model, cmd = m.Model.Update(msg)
	return m, cmd
}

// formBlock classifies a form nothing said anything about (HandleForm's: an
// SSH passphrase, an LLM API key, a selection, ...) from its rendered text: a
// question, unless it is clearly after a credential, with its first line
// (normally its title) as the message. The form must be initialized.
func formBlock(form interface{ View() string }) programBlock {
	return formTextBlock(formViewText(form))
}

// formViewText renders a form for formBlock. A form huh cannot render (one
// without groups panics) just reads as an unnamed question.
func formViewText(form interface{ View() string }) (text string) {
	defer func() {
		if recover() != nil {
			text = ""
		}
	}()
	return form.View()
}

func formTextBlock(view string) programBlock {
	text := ansi.Strip(view)
	block := programBlock{kind: statusKindQuestion, msg: promptNotifyBody("", "")}
	if looksLikeCredentialPrompt(text) {
		block.kind = statusKindAuth
	}
	for line := range strings.SplitSeq(text, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			block.msg = line
			break
		}
	}
	return block
}

// credentialWords mark a prompt that asks for a secret.
var credentialWords = []string{
	"password", "passphrase", "passcode", "token", "secret", "api key", "apikey",
	"credential", "one-time code", "otp", "2fa", "pin code",
}

func looksLikeCredentialPrompt(text string) bool {
	text = strings.ToLower(text)
	for _, word := range credentialWords {
		if strings.Contains(text, word) {
			return true
		}
	}
	return false
}

// programStatusEnabled reports whether this frontend may report program
// status at all: the same gate as notifications.
func (fe *frontendPretty) programStatusEnabled() bool {
	return fe.status != nil && !fe.reportOnly && fe.console == "" && fe.traceID == ""
}

// handleProgramStatusReply swallows the terminal's replies to the program
// status probe. Runs on Tuist's event loop ahead of input dispatch.
func (fe *frontendPretty) handleProgramStatusReply(_ tuist.Context, ev uv.Event) bool {
	if fe.status == nil {
		return false
	}
	return fe.status.handleReply(ev)
}

// syncProgramStatus reports the session's current records. Called on the UI
// goroutine whenever something they are made of changes: the roster, the
// pending approvals, the active prompt or form.
func (fe *frontendPretty) syncProgramStatus() {
	if !fe.programStatusEnabled() || fe.db == nil {
		return
	}
	fe.status.set(fe.programStatusRecords())
}

// endProgramStatus clears the session's records as it ends.
func (fe *frontendPretty) endProgramStatus() {
	if fe.status != nil {
		fe.status.end()
	}
}

// programStatusRecords computes the session's records; see the top of this
// file for the mapping.
func (fe *frontendPretty) programStatusRecords() []statusRecord {
	s := fe.status
	live := fe.db.LiveTraceID().String()
	var agents []*dagui.AgentNode
	byHandle := map[string]*dagui.AgentNode{}
	for _, agent := range fe.db.Agents() {
		if agent.ID == "" || agent.Control == nil || agent.Control.Trace != live {
			continue // not this session's: imported, or no lifecycle yet
		}
		prev := s.agentStates[agent.ID]
		s.agentStates[agent.ID] = agent.State
		switch agent.State {
		case "IDLE":
			if prev == "RUNNING" || prev == "WAITING_INPUT" {
				s.turnEnded[agent.ID] = true
			}
		default:
			delete(s.turnEnded, agent.ID)
		}
		if agent.State == "STOPPED" {
			continue
		}
		agents = append(agents, agent)
		byHandle[agent.ID] = agent
	}
	if len(agents) == 0 {
		return nil
	}

	var primary *dagui.AgentNode
	for _, agent := range agents {
		if byHandle[agent.Control.Parent] == nil {
			primary = agent
			break
		}
	}
	if primary == nil {
		primary = agents[0] // a parent cycle; any agent will do
	}

	approvals := map[string]*pendingApproval{}
	for _, a := range fe.approvals {
		if a.agentID != "" && approvals[a.agentID] == nil {
			approvals[a.agentID] = a
		}
	}

	records := make([]statusRecord, 0, len(agents))
	for _, agent := range agents {
		rec := fe.agentStatusRecord(agent, approvals[agent.ID])
		if agent == primary {
			rec.Title = fe.db.SessionTitle()
			switch {
			case fe.activeForm != nil:
				block := fe.activeForm.request.block
				if block.kind == "" {
					// Not classified until it renders.
					block = formTextBlock("")
				}
				rec.State, rec.Kind, rec.Msg = statusBlocked, block.kind, block.msg
			case approvals[agent.ID] != nil:
				// The root's message is read outside the conversation, so
				// it names who asks, like the notification.
				rec.Msg = approvalNotifyBody(agentDisplayName(agent), rec.Msg)
			case len(fe.approvals) > 0:
				// Approvals are answered in this terminal, whoever asked.
				a := fe.approvals[0]
				rec.State, rec.Kind = statusBlocked, statusKindPermission
				rec.Msg = approvalNotifyBody(approvalAgentName(a, byHandle), approvalQuestion(a.req))
			}
		} else {
			rec.ID = statusAgentPath(agent, primary, byHandle)
		}
		records = append(records, rec)
	}
	return records
}

// agentStatusRecord maps one agent's state to its record (without an id).
func (fe *frontendPretty) agentStatusRecord(agent *dagui.AgentNode, approval *pendingApproval) statusRecord {
	name := agentDisplayName(agent)
	rec := statusRecord{Title: name}
	switch {
	case approval != nil:
		rec.State, rec.Kind = statusBlocked, statusKindPermission
		rec.Msg = approvalQuestion(approval.req)
	case agent.State == "RUNNING":
		rec.State = statusWorking
	case agent.State == "WAITING_INPUT":
		rec.State, rec.Kind = statusBlocked, statusKindQuestion
		rec.Msg = name + " is waiting for input"
	case agent.State == "FAILED":
		rec.State = statusError
		rec.Msg = name + " failed"
		if failure := strings.TrimSpace(agent.Control.Failure); failure != "" {
			rec.Msg += ": " + failure
		}
	case agent.State == "IDLE" && fe.status.turnEnded[agent.ID]:
		rec.State = statusDone
		rec.Msg = name + " finished its turn"
	default: // IDLE, PAUSED
		rec.State = statusIdle
	}
	return rec
}

// statusAgentPath is an agent's record id: its handle's segment under its
// ancestors', up to (not including) the primary agent, which is the root
// record. Too deep a chain keeps its top levels and the agent itself.
func statusAgentPath(agent, primary *dagui.AgentNode, byHandle map[string]*dagui.AgentNode) string {
	var chain []string
	seen := map[string]bool{}
	for a := agent; a != nil && a != primary && !seen[a.ID]; a = byHandle[a.Control.Parent] {
		seen[a.ID] = true
		chain = append(chain, statusIDSegment(a.ID))
	}
	// chain runs from the agent up; reverse it to run from the top down.
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}
	if len(chain) > maxStatusDepth {
		chain = append(chain[:maxStatusDepth-1], chain[len(chain)-1])
	}
	return strings.Join(chain, "/")
}

func agentDisplayName(agent *dagui.AgentNode) string {
	if agent.Name != "" {
		return agent.Name
	}
	return "Agent"
}

// approvalQuestion is what an approval asks.
func approvalQuestion(req *prompt.ApprovalRequest) string {
	if q := req.GetQuestion(); q != "" {
		return q
	}
	return req.GetPrompt()
}

// approvalAgentName names the agent an approval blocks, else the module
// asking.
func approvalAgentName(a *pendingApproval, byHandle map[string]*dagui.AgentNode) string {
	if name := a.req.GetRequester().GetAgentName(); name != "" {
		return name
	}
	if agent := byHandle[a.agentID]; agent != nil && agent.Name != "" {
		return agent.Name
	}
	return a.req.GetRequester().GetModule()
}
