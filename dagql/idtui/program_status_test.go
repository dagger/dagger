package idtui

import (
	"encoding/base64"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/huh"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/engine/agentcontrol"
	"github.com/dagger/dagger/engine/session/prompt"
)

func TestDetectProgramStatusMode(t *testing.T) {
	for _, tc := range []struct {
		env  map[string]string
		want programStatusMode
	}{
		{nil, statusModeAuto},
		{map[string]string{"TERM": "xterm-256color"}, statusModeAuto},
		{map[string]string{"TERM": "dumb"}, statusModeOff},
		{map[string]string{programStatusEnvVar: "auto"}, statusModeAuto},
		{map[string]string{programStatusEnvVar: " ON "}, statusModeOn},
		{map[string]string{programStatusEnvVar: "1", "TERM": "dumb"}, statusModeOn},
		{map[string]string{programStatusEnvVar: "off"}, statusModeOff},
		{map[string]string{programStatusEnvVar: "false"}, statusModeOff},
		{map[string]string{programStatusEnvVar: "typo"}, statusModeAuto},
	} {
		require.Equal(t, tc.want, detectProgramStatusMode(envFrom(tc.env)), "%v", tc.env)
	}
}

func TestNewProgramStatusMux(t *testing.T) {
	write := func(string) {}
	require.NotNil(t, newProgramStatus(envFrom(nil), muxNone, write))
	require.Nil(t, newProgramStatus(envFrom(map[string]string{programStatusEnvVar: "off"}), muxNone, write))
	require.Nil(t, newProgramStatus(envFrom(nil), muxTmux, write),
		"inside tmux the probe's reply never comes back")
	require.Nil(t, newProgramStatus(envFrom(nil), muxScreen, write))
	s := newProgramStatus(envFrom(map[string]string{programStatusEnvVar: "on"}), muxTmux, write)
	require.NotNil(t, s, "on reports through the passthrough")
	require.Equal(t, statusModeOn, s.mode)
}

// statusValueChars is the spec's value alphabet.
var statusValueChars = regexp.MustCompile(`^[A-Za-z0-9_.,+/=-]*$`)

// decodeStatusBody splits a report body into its pairs, checking each value
// against the spec's alphabet and decoding the free-text ones.
func decodeStatusBody(t *testing.T, body string) map[string]string {
	t.Helper()
	pairs := map[string]string{}
	for _, pair := range strings.Split(body, ":") {
		key, value, ok := strings.Cut(pair, "=")
		require.True(t, ok, "pair %q", pair)
		require.Regexp(t, `^[a-z]+$`, key)
		require.Regexp(t, statusValueChars, value, "value of %s", key)
		if key == "title" || key == "msg" {
			decoded, err := base64.StdEncoding.DecodeString(value)
			require.NoError(t, err)
			for _, r := range string(decoded) {
				require.False(t, r < 0x20 || (r >= 0x7f && r <= 0x9f), "control character %U in %s", r, key)
			}
			value = string(decoded)
		}
		pairs[key] = value
	}
	return pairs
}

func TestStatusRecordBody(t *testing.T) {
	require.Equal(t, "state=working:app=dagger",
		statusRecord{State: statusWorking}.body())
	require.Equal(t, "state=blocked:kind=permission:app=dagger:title=Y2hpZWY=:msg=UHVzaCB0byBtYWluPw==",
		statusRecord{State: statusBlocked, Kind: statusKindPermission, Title: "chief", Msg: "Push to main?"}.body())
	require.Equal(t, "state=done:id=agent-scout:app=dagger:title=c2NvdXQ=",
		statusRecord{ID: "agent-scout", State: statusDone, Kind: statusKindQuestion, Title: "scout"}.body(),
		"kind only goes with blocked")
	require.Equal(t, "state=clear", clearStatusBody(""))
	require.Equal(t, "state=clear:id=a/b", clearStatusBody("a/b"))

	// Hostile text: no control or format characters, one line.
	hostile := "evil\x07\x1b]0;pwned\x1b\\\x9c\r\nnext\u202eline\t"
	pairs := decodeStatusBody(t, statusRecord{State: statusError, Title: hostile, Msg: hostile}.body())
	require.Equal(t, "evil]0;pwned\\ nextline", pairs["msg"])
	require.Equal(t, pairs["msg"], pairs["title"])
	require.Equal(t, "dagger", pairs["app"])

	// Empty text is left out rather than sent empty.
	require.Equal(t, "state=idle:app=dagger", statusRecord{State: statusIdle, Title: " \n", Msg: "\x1b"}.body())
}

func TestStatusRecordLimits(t *testing.T) {
	// 4-byte runes: the rune cap alone would let a title reach 256 bytes.
	wide := strings.Repeat("𝄞", 100)
	pairs := decodeStatusBody(t, statusRecord{State: statusWorking, Title: wide, Msg: strings.Repeat("x", 5000)}.body())
	require.LessOrEqual(t, len(pairs["title"]), maxStatusTitleBytes)
	require.True(t, strings.HasSuffix(pairs["title"], "…"))
	require.LessOrEqual(t, len(base64.StdEncoding.EncodeToString([]byte(pairs["title"]))), 256)
	require.Len(t, []rune(pairs["msg"]), maxStatusMsgRunes)
	require.LessOrEqual(t, len(pairs["msg"]), maxStatusMsgBytes)

	require.Equal(t, "ab…", capStatusText("abcdef", 10, 5))
	require.Equal(t, "…", capStatusText("𝄞𝄞", 10, 5), "never splits a rune")
	require.Equal(t, "héllo", capStatusText("héllo", 10, 6))

	// The largest report we can produce stays far within the whole-sequence
	// limit, even wrapped for tmux.
	big := statusRecord{
		ID:    strings.TrimSuffix(strings.Repeat("abcdefghijklmno/", maxStatusDepth), "/"),
		State: statusBlocked, Kind: statusKindPermission,
		Title: wide, Msg: strings.Repeat("𝄞", 5000),
	}
	require.LessOrEqual(t, len(big.ID), 128)
	require.Less(t, len(wrapForMux(muxTmux, encodeProgramStatus(big.body()))), 4096)
}

var statusSegmentRE = regexp.MustCompile(`^[A-Za-z0-9_.+-]{1,15}$`)

func TestStatusIDSegment(t *testing.T) {
	require.Equal(t, "agent-scout", statusIDSegment("agent-scout"))
	require.Equal(t, "x.y+z_1", statusIDSegment("x.y+z_1"))
	seen := map[string]string{}
	for _, handle := range []string{
		"", "agent/scout", "agent scout", "agent-scout-with-a-long-handle",
		"agent-scout-with-a-long-handlf", "ünïcödé", "-", "a:b;c",
	} {
		seg := statusIDSegment(handle)
		require.Regexp(t, statusSegmentRE, seg, "handle %q", handle)
		if other, dup := seen[seg]; dup {
			t.Fatalf("%q and %q share segment %q", handle, other, seg)
		}
		seen[seg] = handle
		require.Equal(t, seg, statusIDSegment(handle), "stable")
	}
	require.True(t, strings.HasPrefix(statusIDSegment("agent-scout-with-a-long-handle"), "agent-"),
		"a hashed segment keeps a readable prefix")
}

func TestStatusAgentPath(t *testing.T) {
	byHandle := map[string]*dagui.AgentNode{}
	node := func(handle, parent string) *dagui.AgentNode {
		n := &dagui.AgentNode{ID: handle, Control: &agentcontrol.Agent{Parent: parent}}
		byHandle[handle] = n
		return n
	}
	chief := node("chief", "")
	worker := node("worker", "chief")
	sub := node("sub", "worker")
	other := node("other", "")
	require.Equal(t, "worker", statusAgentPath(worker, chief, byHandle))
	require.Equal(t, "worker/sub", statusAgentPath(sub, chief, byHandle))
	require.Equal(t, "other", statusAgentPath(other, chief, byHandle))

	// Too deep: the top levels and the agent itself, within the id limit.
	parent := "chief"
	var deepest *dagui.AgentNode
	for i := range 12 {
		handle := "level-" + strings.Repeat("x", 20) + string(rune('a'+i))
		deepest = node(handle, parent)
		parent = handle
	}
	id := statusAgentPath(deepest, chief, byHandle)
	segs := strings.Split(id, "/")
	require.Len(t, segs, maxStatusDepth)
	require.LessOrEqual(t, len(id), 128)
	require.Equal(t, statusIDSegment(deepest.ID), segs[len(segs)-1])

	// A parent cycle terminates.
	a := node("a", "b")
	node("b", "a")
	require.NotEmpty(t, statusAgentPath(a, chief, byHandle))
}

// fakeStatus records what a programStatus writes.
type fakeStatus struct {
	*programStatus
	out []string
}

func newFakeStatus(mode programStatusMode) *fakeStatus {
	f := &fakeStatus{}
	f.programStatus = &programStatus{
		mode:        mode,
		write:       func(s string) { f.out = append(f.out, s) },
		want:        map[string]string{},
		sent:        map[string]string{},
		agentStates: map[string]string{},
		turnEnded:   map[string]bool{},
	}
	return f
}

func (f *fakeStatus) take() []string {
	out := f.out
	f.out = nil
	return out
}

func osc7501(body string) string { return "\x1b]7501;" + body + "\x1b\\" }

func TestProgramStatusProbeSupported(t *testing.T) {
	f := newFakeStatus(statusModeAuto)
	f.set([]statusRecord{{State: statusWorking}})
	require.Empty(t, f.take(), "no probe before the TUI has the terminal")
	f.set(nil)
	f.started()
	require.Empty(t, f.take(), "no probe while there is nothing to report")

	f.set([]statusRecord{{State: statusWorking}})
	require.Equal(t, []string{"\x1b]7501;?\x1b\\" + ansi.RequestPrimaryDeviceAttributes}, f.take(),
		"the first record probes, and is held back until the terminal answers")
	f.set([]statusRecord{{State: statusWorking}})
	require.Empty(t, f.take(), "one probe at a time")

	require.True(t, f.handleReply(uv.UnknownOscEvent("\x1b]7501;?:states=idle,working,done,blocked,error\x1b\\")))
	require.Equal(t, []string{osc7501("state=working:app=dagger")}, f.take(), "flushed once supported")
	require.True(t, f.handleReply(uv.PrimaryDeviceAttributesEvent{62, 22}), "our DA1's reply is swallowed")
	require.False(t, f.handleReply(uv.PrimaryDeviceAttributesEvent{62, 22}), "someone else's is not")
	require.False(t, f.handleReply(uv.UnknownOscEvent("\x1b]1337;foo\x07")))

	// Back from a foreground command: no second probe, records re-asserted.
	f.started()
	require.Equal(t, []string{osc7501("state=working:app=dagger")}, f.take())
}

func TestProgramStatusProbeUnsupported(t *testing.T) {
	f := newFakeStatus(statusModeAuto)
	f.started()
	f.set([]statusRecord{{State: statusWorking}})
	require.Len(t, f.take(), 1, "the probe")
	require.True(t, f.handleReply(uv.PrimaryDeviceAttributesEvent{1}), "DA1 first: unsupported")
	require.True(t, f.handleReply(uv.UnknownOscEvent("\x1b]7501;?\x1b\\")), "a late answer is still swallowed")
	f.set([]statusRecord{{State: statusDone}})
	f.stopped()
	f.started()
	f.end()
	require.Empty(t, f.take(), "an unsupported terminal is never written to again")
}

// TestProgramStatusNoProbeDuringForeground: a probe's reply would reach the
// foreground command instead of the TUI.
func TestProgramStatusNoProbeDuringForeground(t *testing.T) {
	f := newFakeStatus(statusModeAuto)
	f.started()
	f.stopped()
	f.set([]statusRecord{{State: statusWorking}})
	require.Empty(t, f.take())
	f.started()
	require.Len(t, f.take(), 1, "probes once the TUI is back")
}

func TestProgramStatusReports(t *testing.T) {
	f := newFakeStatus(statusModeOn)
	f.started()
	require.Empty(t, f.take(), "on: no probe, nothing to report yet")

	root := statusRecord{State: statusWorking}
	scout := statusRecord{ID: "scout", State: statusWorking}
	sub := statusRecord{ID: "scout/sub", State: statusIdle}
	f.set([]statusRecord{sub, root, scout})
	require.Equal(t, []string{
		osc7501(root.body()), osc7501(scout.body()), osc7501(sub.body()),
	}, f.take(), "parents first")

	f.set([]statusRecord{root, scout, sub})
	require.Empty(t, f.take(), "unchanged records are not re-sent")

	scout.State = statusDone
	f.set([]statusRecord{root, scout, sub})
	require.Equal(t, []string{osc7501(scout.body())}, f.take())

	// The scout goes away but its worker stays (re-parented): clearing the
	// scout's record removes the worker's too, so it is sent again.
	moved := statusRecord{ID: "sub", State: statusIdle}
	f.set([]statusRecord{root, moved})
	require.Equal(t, []string{osc7501("state=clear:id=scout"), osc7501(moved.body())}, f.take())
	f.set([]statusRecord{root, sub})
	require.Equal(t, []string{osc7501("state=clear:id=sub"), osc7501(sub.body())}, f.take(),
		"a worker under a parent that no longer reports is still sent")

	f.set(nil)
	require.Equal(t, []string{osc7501("state=clear")}, f.take(), "no agents left: clear everything")
	f.set(nil)
	require.Empty(t, f.take())

	f.set([]statusRecord{root})
	f.take()
	f.end()
	require.Equal(t, []string{osc7501("state=clear")}, f.take(), "the session's end clears its records")
	f.set([]statusRecord{root})
	f.started()
	f.end()
	require.Empty(t, f.take(), "nothing after the end")
}

func TestProgramStatusMuxWrapping(t *testing.T) {
	f := newFakeStatus(statusModeOn)
	f.mux = muxTmux
	f.set([]statusRecord{{State: statusIdle}})
	require.Equal(t, []string{"\x1bPtmux;\x1b\x1b]7501;state=idle:app=dagger\x1b\x1b\\\x1b\\"}, f.take())
}

func TestPromptBlock(t *testing.T) {
	require.Equal(t, programBlock{statusKindPermission, "Allow push?"}, promptBlock(true, "", "Allow push?"))
	require.Equal(t, programBlock{statusKindPermission, "Token: reuse the saved token?"},
		promptBlock(true, "Token", "reuse the saved token?"), "a yes/no is a permission, whatever it mentions")
	require.Equal(t, programBlock{statusKindQuestion, "Name: What should we call it?"},
		promptBlock(false, "Name", "What should we call it?"))
	require.Equal(t, statusKindAuth, promptBlock(false, "", "Enter your GitHub Password").kind)
	require.Equal(t, statusKindAuth, promptBlock(false, "API key", "").kind)
}

// statusTestFrontend is a headless frontend reporting program status to f.
func statusTestFrontend(t *testing.T, db *dagui.DB) (*frontendPretty, *fakeStatus) {
	t.Helper()
	fe, _ := notifyTestFrontend(t, db)
	fe.notifier = nil
	f := newFakeStatus(statusModeOn)
	fe.status = f.programStatus
	return fe, f
}

// records is the session's records by id, as the terminal would hold them.
func (f *fakeStatus) records(t *testing.T) map[string]map[string]string {
	t.Helper()
	got := map[string]map[string]string{}
	for id, body := range f.sent {
		got[id] = decodeStatusBody(t, body)
	}
	return got
}

func TestProgramStatusRecords(t *testing.T) {
	db := rosterDB(t) // chief and scout
	fe, f := statusTestFrontend(t, db)
	sync := func() map[string]map[string]string {
		fe.syncProgramStatus()
		return f.records(t)
	}
	require.Empty(t, sync(), "no lifecycle yet: nothing to report")

	publishAgentControl(t, db, "agent-chief", func(a *agentcontrol.Agent) { a.State = "IDLE" })
	publishAgentControl(t, db, "agent-scout", func(a *agentcontrol.Agent) {
		a.State = "IDLE"
		a.Parent = "agent-chief"
	})
	recs := sync()
	require.Equal(t, map[string]string{"state": "idle", "app": "dagger"}, recs[""],
		"the root is the chief, untitled until the session has a title")
	require.Equal(t, map[string]string{"state": "idle", "id": "agent-scout", "app": "dagger", "title": "scout"}, recs["agent-scout"])
	require.Len(t, recs, 2)

	publishAgentControl(t, db, "agent-chief", func(a *agentcontrol.Agent) { a.State = "RUNNING" })
	require.Equal(t, "working", sync()[""]["state"])
	publishAgentControl(t, db, "agent-chief", func(a *agentcontrol.Agent) { a.State = "IDLE" })
	recs = sync()
	require.Equal(t, "done", recs[""]["state"], "a turn that ended is done")
	require.Equal(t, "chief finished its turn", recs[""]["msg"])
	publishAgentControl(t, db, "agent-chief", func(a *agentcontrol.Agent) { a.State = "RUNNING" })
	require.Equal(t, "working", sync()[""]["state"])

	// The scout asks for approval: blocked, and so is the session.
	approval := &pendingApproval{
		req: &prompt.ApprovalRequest{
			Prompt:    "scout wants to push",
			Question:  "Push to main?",
			Requester: &prompt.ApprovalRequester{AgentName: "scout", AgentHandle: "agent-scout"},
		},
		agentID: "agent-scout",
	}
	fe.approvals = append(fe.approvals, approval)
	recs = sync()
	require.Equal(t, map[string]string{"state": "blocked", "kind": "permission", "app": "dagger", "msg": "scout needs approval: Push to main?"}, recs[""])
	require.Equal(t, "blocked", recs["agent-scout"]["state"])
	require.Equal(t, "permission", recs["agent-scout"]["kind"])
	require.Equal(t, "Push to main?", recs["agent-scout"]["msg"])

	// A prompt outranks it at the root: it holds the keyboard.
	fe.activeForm = &activePromptForm{request: &promptFormRequest{block: promptBlock(false, "", "GitHub token")}}
	recs = sync()
	require.Equal(t, "blocked", recs[""]["state"])
	require.Equal(t, "auth", recs[""]["kind"])
	require.Equal(t, "GitHub token", recs[""]["msg"])
	fe.activeForm = nil
	fe.approvals = nil

	publishAgentControl(t, db, "agent-scout", func(a *agentcontrol.Agent) {
		a.State = "FAILED"
		a.Failure = "boom\nwith a trace"
	})
	recs = sync()
	require.Equal(t, "working", recs[""]["state"])
	require.Equal(t, "error", recs["agent-scout"]["state"])
	require.Equal(t, "scout failed: boom with a trace", recs["agent-scout"]["msg"])

	publishAgentControl(t, db, "agent-scout", func(a *agentcontrol.Agent) { a.State = "WAITING_INPUT" })
	recs = sync()
	require.Equal(t, "blocked", recs["agent-scout"]["state"])
	require.Equal(t, "question", recs["agent-scout"]["kind"])

	publishAgentControl(t, db, "agent-scout", func(a *agentcontrol.Agent) {
		a.State = "STOPPED"
		a.StopReason = "EXPLICIT"
	})
	recs = sync()
	require.Len(t, recs, 1, "a stopped agent leaves the board")
	require.Equal(t, osc7501("state=clear:id=agent-scout"), f.out[len(f.out)-1])

	// Pausing is the user's own doing.
	publishAgentControl(t, db, "agent-chief", func(a *agentcontrol.Agent) { a.State = "PAUSED" })
	require.Equal(t, "idle", sync()[""]["state"])
}

// TestProgramStatusSkipsImportedAgents: a resumed session holds the old
// trace's agents too, frozen in whatever state they were in; only the live
// session's own agents are reported.
func TestProgramStatusSkipsImportedAgents(t *testing.T) {
	db := rosterDB(t)
	fe, f := statusTestFrontend(t, db)
	ingestAgentControl(t, db, agentcontrol.Agent{
		Key: agentcontrol.Key{
			Namespace: agentcontrol.Namespace{Session: "old-session", Trace: "old-trace", Incarnation: "old"},
			Handle:    "agent-chief",
		},
		Revision: 7, Activity: time.Unix(1, 0).UTC(),
		Name: "chief", State: "RUNNING", Digest: "xxh3:old",
	})
	fe.syncProgramStatus()
	require.Empty(t, f.records(t))

	publishAgentControl(t, db, "agent-chief", func(a *agentcontrol.Agent) {
		a.Namespace = agentcontrol.Namespace{Session: "session", Trace: prettyTestTraceID().String(), Incarnation: "incarnation"}
		a.Revision = 1
		a.State = "IDLE"
	})
	fe.syncProgramStatus()
	require.Equal(t, "idle", f.records(t)[""]["state"], "restored IDLE is idle, not a turn that ended")
}

// TestProgramStatusFollowsForms: presenting and finishing a prompt reports
// the block and lifts it.
func TestProgramStatusFollowsForms(t *testing.T) {
	db := singleAgentDB(t)
	fe, f := statusTestFrontend(t, db)
	publishAgentControl(t, db, "agent-chief", func(a *agentcontrol.Agent) { a.State = "RUNNING" })
	fe.syncProgramStatus()
	require.Equal(t, "working", f.records(t)[""]["state"])

	req := fe.newPromptFormRequest(t.Context(), NewForm(), nil)
	req.block = promptBlock(true, "", "Proceed?")
	fe.enqueuePromptForm(req)
	recs := f.records(t)
	require.Equal(t, "blocked", recs[""]["state"])
	require.Equal(t, "permission", recs[""]["kind"])
	require.Equal(t, "Proceed?", recs[""]["msg"])

	fe.cancelPromptForm(req)
	require.Equal(t, "working", f.records(t)[""]["state"])

	// A form nobody described is read: a passphrase is a credential.
	var passphrase string
	req = fe.newPromptFormRequest(t.Context(), NewForm(huh.NewGroup(
		huh.NewInput().Title("SSH key passphrase").EchoMode(huh.EchoModePassword).Value(&passphrase),
	)), nil)
	fe.enqueuePromptForm(req)
	recs = f.records(t)
	require.Equal(t, "blocked", recs[""]["state"])
	require.Equal(t, "question", recs[""]["kind"], "nothing to read before it renders")
	require.Equal(t, "Input needed", recs[""]["msg"])
	fe.tui.Step()
	recs = f.records(t)
	require.Equal(t, "auth", recs[""]["kind"])
	require.Equal(t, "SSH key passphrase", recs[""]["msg"])
	fe.cancelPromptForm(req)
	require.Equal(t, "working", f.records(t)[""]["state"])
}

func TestFormBlock(t *testing.T) {
	require.Equal(t, programBlock{statusKindQuestion, "Input needed"}, formTextBlock(""))
	require.Equal(t, programBlock{statusKindQuestion, "Pick a model"},
		formTextBlock("\n\x1b[1mPick a model\x1b[0m\n▶ gpt\n  claude\n"))
	require.Equal(t, programBlock{statusKindAuth, "Anthropic API key"},
		formTextBlock("Anthropic API key\n> ********\n"))
	require.Equal(t, programBlock{statusKindQuestion, "Input needed"}, formBlock(NewForm()),
		"a form huh cannot render")
}

func TestProgramStatusDisabledModes(t *testing.T) {
	db := singleAgentDB(t)
	fe, f := statusTestFrontend(t, db)
	publishAgentControl(t, db, "agent-chief", func(a *agentcontrol.Agent) { a.State = "RUNNING" })
	fe.traceID = "replay"
	fe.syncProgramStatus()
	fe.terminalStarted()
	require.Empty(t, f.take(), "a trace replay never reports")
	fe.traceID = ""
	fe.console = "localhost:0"
	fe.syncProgramStatus()
	require.Empty(t, f.take(), "nor does the console")
}
