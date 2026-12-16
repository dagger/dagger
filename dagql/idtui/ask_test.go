package idtui

import (
	"context"
	"strings"
	"testing"
	"time"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/engine/session/prompt"
)

// Asks live where approvals do: inline under the call that asked, reached by
// navigation, answered with keys of their own.

func testAsk(spanID dagui.SpanID, input any) *prompt.AskRequest {
	req := &prompt.AskRequest{
		Kind:    "test",
		Title:   "Deploy to production?",
		Message: "This **ships** the build.",
		Requester: &prompt.ApprovalRequester{
			AgentName:   "chief",
			AgentHandle: "agent-chief",
			Module:      "deployer",
			Function:    "Deployer.ship",
		},
		TraceId: prettyTestTraceID().String(),
		SpanId:  spanID.String(),
	}
	switch in := input.(type) {
	case *prompt.AskBoolean:
		req.Input = &prompt.AskRequest_Boolean{Boolean: in}
	case *prompt.AskText:
		req.Input = &prompt.AskRequest_Text{Text: in}
	case *prompt.AskSelect:
		req.Input = &prompt.AskRequest_Select{Select: in}
	case *prompt.AskSecret:
		req.Input = &prompt.AskRequest_Secret{Secret: in}
	}
	return req
}

type askResult struct {
	resp *prompt.AskResponse
	err  error
}

func startAsk(t *testing.T, fe *frontendPretty, ctx context.Context, req *prompt.AskRequest) (*pendingApproval, <-chan askResult) {
	t.Helper()
	results := make(chan askResult, 1)
	go func() {
		resp, err := fe.HandleAsk(ctx, req)
		results <- askResult{resp, err}
	}()
	var pending *pendingApproval
	require.Eventually(t, func() bool {
		fe.tui.Step()
		for _, a := range fe.approvals {
			if a.ask == req {
				pending = a
				return true
			}
		}
		return false
	}, 5*time.Second, 5*time.Millisecond, "the ask should become pending")
	return pending, results
}

func awaitAsk(t *testing.T, fe *frontendPretty, results <-chan askResult) askResult {
	t.Helper()
	var res askResult
	require.Eventually(t, func() bool {
		fe.tui.Step()
		select {
		case res = <-results:
			return true
		default:
			return false
		}
	}, 5*time.Second, 5*time.Millisecond, "HandleAsk should return")
	return res
}

// typeText types s one key at a time, as a user would.
func typeText(fe *frontendPretty, s string) []string {
	for _, r := range s {
		fe.tui.Inject(uv.KeyPressEvent{Code: r, Text: string(r)})
	}
	return fe.tui.Step()
}

func TestAskAttachesUnderToolCall(t *testing.T) {
	fe := approvalTestFrontend(t)
	before := fe.tui.Focused()
	a, results := startAsk(t, fe, t.Context(), testAsk(approvalPushID, &prompt.AskBoolean{}))
	require.Equal(t, approvalToolID, a.anchor)
	require.Same(t, before, fe.tui.Focused(), "an arriving ask must not move focus")

	frame := fe.tui.Step()
	header := lineIndex(t, frame, "◆ Deploy to production?")
	require.Less(t, lineIndex(t, frame, "Push"), header, "the ask sits beneath its tool call")
	require.Contains(t, frame[header+1], "deployer · a to answer", "unfolded only when focused")
	require.Equal(t, header+2, lineIndex(t, frame, "Publish"))
	require.NotContains(t, frameText(frame), "ships", "the message only shows once focused")

	pressKeys(fe, "k", "k")
	require.Equal(t, approvalToolID, fe.FocusedSpan)
	require.True(t, fe.tui.IsFocused(a.view), "navigating onto the ask's row focuses it")
	frame = fe.tui.Step()
	header = lineIndex(t, frame, "◆ Deploy to production?")
	require.Contains(t, frame[header+1], "deployer · Deployer.ship")
	require.Contains(t, frameText(frame), "This ships the build.", "the message renders as Markdown")
	require.Contains(t, frameText(frame), "y  Yes")
	require.Contains(t, frameText(frame), "▶ n  No", "the default is selected")
	require.Contains(t, frameText(frame), "enter confirm")

	pressKeys(fe, "y")
	res := awaitAsk(t, fe, results)
	require.NoError(t, res.err)
	require.Equal(t, &prompt.AskResponse{Answer: &prompt.AskResponse_Boolean{Boolean: true}}, res.resp)
	require.Same(t, fe.spanTrees[approvalToolID], fe.tui.Focused(), "focus returns to the row")
	require.Empty(t, fe.approvals)
}

func TestAskBooleanAnswers(t *testing.T) {
	for _, tc := range []struct {
		name string
		def  bool
		keys []string
		want bool
	}{
		{"default no", false, []string{"enter"}, false},
		{"default yes", true, []string{"enter"}, true},
		{"yes", false, []string{"y"}, true},
		{"no", true, []string{"n"}, false},
		{"choose yes", false, []string{"k", "enter"}, true},
		{"sideways keys do nothing", false, []string{"l", "h", "a", "enter"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fe := approvalTestFrontend(t)
			a, results := startAsk(t, fe, t.Context(), testAsk(approvalPushID, &prompt.AskBoolean{Default: tc.def}))
			pressKeys(fe, "a")
			require.True(t, fe.tui.IsFocused(a.view))
			pressKeys(fe, tc.keys...)
			res := awaitAsk(t, fe, results)
			require.NoError(t, res.err)
			require.Equal(t, tc.want, res.resp.GetBoolean())
		})
	}
}

func TestAskSelect(t *testing.T) {
	sel := &prompt.AskSelect{
		Choices:       []*prompt.SelectChoice{{Id: "include", Label: "Include"}, {Id: "drop", Label: "Drop"}, {Id: "cancel", Label: "Cancel"}},
		DefaultChoice: "cancel",
	}
	for _, tc := range []struct {
		name string
		keys []string
		want string
	}{
		{"default", []string{"enter"}, "cancel"},
		{"by number", []string{"2"}, "drop"},
		{"by moving", []string{"k", "k", "enter"}, "include"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fe := approvalTestFrontend(t)
			a, results := startAsk(t, fe, t.Context(), testAsk(approvalPushID, sel))
			pressKeys(fe, "a")
			require.True(t, fe.tui.IsFocused(a.view))
			text := frameText(fe.tui.Step())
			require.Contains(t, text, "1  Include")
			require.Contains(t, text, "▶ 3  Cancel")
			pressKeys(fe, tc.keys...)
			res := awaitAsk(t, fe, results)
			require.NoError(t, res.err)
			require.Equal(t, tc.want, res.resp.GetChoice())
		})
	}
}

func testChoiceAsk(allowOther, allowNotes bool) *prompt.AskSelect {
	return &prompt.AskSelect{
		Choices: []*prompt.SelectChoice{
			{Id: "pg", Label: "Postgres", Description: "Relational.\nBattle-tested."},
			{Id: "sqlite", Label: "SQLite", Description: "Embedded."},
			{Id: "none", Label: "None"},
		},
		DefaultChoice: "sqlite",
		Recommended:   "sqlite",
		AllowOther:    allowOther,
		AllowNotes:    allowNotes,
	}
}

func TestAskChoiceRenders(t *testing.T) {
	fe := approvalTestFrontend(t)
	a, _ := startAsk(t, fe, t.Context(), testAsk(approvalPushID, testChoiceAsk(true, true)))
	pressKeys(fe, "a")
	require.True(t, fe.tui.IsFocused(a.view))
	frame := fe.tui.Step()
	pg := lineIndex(t, frame, "1  Postgres")
	require.Contains(t, frame[pg+1], "Relational.", "descriptions show beneath their choice")
	require.Contains(t, frame[pg+2], "Battle-tested.", "keeping their lines")
	text := frameText(frame)
	require.Contains(t, text, "▶ 2  SQLite (recommended)", "the recommended choice is marked and selected")
	require.Contains(t, text, "3  None")
	require.NotContains(t, text, "None (recommended)")
	require.Contains(t, text, "o  Other…", "an answer of one's own is the last row")
	require.Contains(t, text, "o other answer · n add notes")

	// Without them, neither is offered.
	fe = approvalTestFrontend(t)
	sel := testChoiceAsk(false, false)
	sel.Recommended = ""
	sel.DefaultChoice = "pg"
	b, _ := startAsk(t, fe, t.Context(), testAsk(approvalPushID, sel))
	pressKeys(fe, "a")
	require.True(t, fe.tui.IsFocused(b.view))
	text = frameText(fe.tui.Step())
	require.Contains(t, text, "▶ 1  Postgres")
	require.NotContains(t, text, "recommended")
	require.NotContains(t, text, "o  Other")
	require.NotContains(t, text, "add notes")
	pressKeys(fe, "o", "n")
	require.Equal(t, askFieldNone, b.editing, "o and n type nothing where not allowed")
	require.False(t, b.finished)
}

func TestAskChoiceAnswers(t *testing.T) {
	for _, tc := range []struct {
		name         string
		other, notes bool
		keys         []string
		text         []string // typed after keys, then enter
		want         *prompt.AskResponse
	}{
		{name: "the recommended choice", keys: []string{"enter"}, want: prompt.NewChoiceAnswer("sqlite", "", "")},
		{name: "by digit", keys: []string{"1"}, want: prompt.NewChoiceAnswer("pg", "", "")},
		{name: "by moving", keys: []string{"j", "enter"}, want: prompt.NewChoiceAnswer("none", "", "")},
		{name: "digits past the choices do nothing", keys: []string{"7", "enter"}, want: prompt.NewChoiceAnswer("sqlite", "", "")},
		{name: "other", other: true, keys: []string{"o"}, text: []string{"MySQL"}, want: prompt.NewChoiceAnswer("", "MySQL", "")},
		{name: "other by its row", other: true, keys: []string{"j", "j", "enter"}, text: []string{"MySQL"}, want: prompt.NewChoiceAnswer("", "MySQL", "")},
		{name: "notes confirm the highlighted choice", notes: true, keys: []string{"k", "n"}, text: []string{"keep it small"}, want: prompt.NewChoiceAnswer("pg", "", "keep it small")},
		{name: "notes kept for a digit", notes: true, keys: []string{"n", "f", "a", "s", "t", "esc", "3"}, want: prompt.NewChoiceAnswer("none", "", "fast")},
		{name: "notes with other", other: true, notes: true, keys: []string{"n", "o", "k", "esc", "o"}, text: []string{"MySQL"}, want: prompt.NewChoiceAnswer("", "MySQL", "ok")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fe := approvalTestFrontend(t)
			a, results := startAsk(t, fe, t.Context(), testAsk(approvalPushID, testChoiceAsk(tc.other, tc.notes)))
			pressKeys(fe, "a")
			require.True(t, fe.tui.IsFocused(a.view))
			pressKeys(fe, tc.keys...)
			for _, s := range tc.text {
				typeText(fe, s)
				pressKeys(fe, "enter")
			}
			res := awaitAsk(t, fe, results)
			require.NoError(t, res.err)
			require.Equal(t, tc.want, res.resp)
		})
	}
}

func TestAskChoiceEditing(t *testing.T) {
	fe := approvalTestFrontend(t)
	a, results := startAsk(t, fe, t.Context(), testAsk(approvalPushID, testChoiceAsk(true, true)))
	pressKeys(fe, "k", "k")
	require.True(t, fe.tui.IsFocused(a.view))

	// Typing other: letters that navigate or answer elsewhere are text.
	pressKeys(fe, "o")
	frame := typeText(fe, "jk1n")
	require.Contains(t, frameText(frame), "▶ o  Other: jk1n")
	require.Contains(t, frameText(frame), "enter submit · esc back to choices")
	require.False(t, a.finished)
	pressKeys(fe, "esc")
	require.Equal(t, askFieldNone, a.editing, "esc goes back to the choices")
	require.True(t, fe.tui.IsFocused(a.view), "staying on the ask")
	require.Contains(t, frameText(fe.tui.Step()), "o  Other: jk1n", "keeping the draft")

	// Empty other text is no answer.
	pressKeys(fe, "o", "ctrl+u", "enter")
	require.False(t, a.finished)
	require.Equal(t, askFieldOther, a.editing)

	// Notes show beneath the choices.
	pressKeys(fe, "down")
	require.Equal(t, askFieldNone, a.editing, "↓ goes back to the choices too")
	pressKeys(fe, "n")
	fe.tui.Inject(uv.PasteEvent{Content: "line\nbreak"})
	frame = fe.tui.Step()
	require.Contains(t, frameText(frame), "Notes: line break", "a paste is one line")
	pressKeys(fe, "esc", "esc")
	require.False(t, a.finished, "esc from the choices leaves the ask unanswered")
	require.Same(t, fe.spanTrees[approvalToolID], fe.tui.Focused())

	// Coming back starts on the choices, with the notes kept.
	pressKeys(fe, "j")
	require.True(t, fe.tui.IsFocused(a.view))
	require.Equal(t, askFieldNone, a.editing)
	require.Contains(t, frameText(fe.tui.Step()), "Notes: line break")
	pressKeys(fe, "2")
	res := awaitAsk(t, fe, results)
	require.NoError(t, res.err)
	require.Equal(t, prompt.NewChoiceAnswer("sqlite", "", "line break"), res.resp)
}

func TestAskText(t *testing.T) {
	fe := approvalTestFrontend(t)
	a, results := startAsk(t, fe, t.Context(), testAsk(approvalPushID, &prompt.AskText{Default: "v1"}))
	pressKeys(fe, "a")
	require.True(t, fe.tui.IsFocused(a.view))
	require.Contains(t, frameText(fe.tui.Step()), "▶ v1", "the input starts with the default")

	// Letters that navigate elsewhere are text here.
	frame := typeText(fe, ".2 jka")
	require.Contains(t, frameText(frame), "▶ v1.2 jka")
	require.True(t, fe.tui.IsFocused(a.view))
	pressKeys(fe, "backspace", "backspace")
	require.Contains(t, frameText(fe.tui.Step()), "▶ v1.2 j")
	pressKeys(fe, "alt+enter")
	require.NotContains(t, string(a.input), "\n", "a one-line ask takes no new line")
	fe.tui.Inject(uv.PasteEvent{Content: "x\ny"})
	fe.tui.Step()
	require.Equal(t, "v1.2 jx y", string(a.input), "a paste is flattened to one line")
	pressKeys(fe, "enter")
	res := awaitAsk(t, fe, results)
	require.NoError(t, res.err)
	require.Equal(t, "v1.2 jx y", res.resp.GetText())
}

func TestAskTextEscapesDefaultOnlyForDisplay(t *testing.T) {
	fe := approvalTestFrontend(t)
	const def = "hé\x1b[31m\u202e\u0085\nend"
	_, results := startAsk(t, fe, t.Context(), testAsk(approvalPushID, &prompt.AskText{Default: def}))
	pressKeys(fe, "a")
	require.Contains(t, frameText(fe.tui.Step()), `▶ hé\x1b[31m\u202e\u0085\nend`)

	pressKeys(fe, "enter")
	res := awaitAsk(t, fe, results)
	require.NoError(t, res.err)
	require.Equal(t, def, res.resp.GetText())
}

func TestAskMultilineText(t *testing.T) {
	fe := approvalTestFrontend(t)
	a, results := startAsk(t, fe, t.Context(), testAsk(approvalPushID, &prompt.AskText{Multiline: true}))
	pressKeys(fe, "a")
	typeText(fe, "one")
	pressKeys(fe, "alt+enter")
	typeText(fe, "two")
	pressKeys(fe, "ctrl+j")
	frame := fe.tui.Step()
	require.Equal(t, "one\ntwo\n", string(a.input))
	require.Less(t, lineIndex(t, frame, "▶ one"), lineIndex(t, frame, "  two"))
	require.Contains(t, frameText(frame), "alt+enter new line")
	pressKeys(fe, "backspace", "enter")
	res := awaitAsk(t, fe, results)
	require.NoError(t, res.err)
	require.Equal(t, "one\ntwo", res.resp.GetText())
}

func TestAskSecretIsMasked(t *testing.T) {
	fe := approvalTestFrontend(t)
	a, results := startAsk(t, fe, t.Context(), testAsk(approvalPushID, &prompt.AskSecret{}))
	pressKeys(fe, "a")
	require.True(t, fe.tui.IsFocused(a.view))
	frame := typeText(fe, "hunter2")
	text := frameText(frame)
	require.NotContains(t, text, "hunter2", "a secret is never shown")
	require.Contains(t, text, "▶ "+strings.Repeat("•", 7))
	require.NotEqual(t, "2", fe.pressedKey, "a secret's keys are never echoed to the keymap")
	fe.tui.Inject(uv.PasteEvent{Content: "!"})
	fe.tui.Step()
	pressKeys(fe, "enter")
	res := awaitAsk(t, fe, results)
	require.NoError(t, res.err)
	require.Equal(t, []byte("hunter2!"), res.resp.GetSecret())
	require.Nil(t, a.input, "the typed secret is dropped once answered")
}

func TestAskTextLeaves(t *testing.T) {
	fe := approvalTestFrontend(t)
	a, _ := startAsk(t, fe, t.Context(), testAsk(approvalPushID, &prompt.AskText{}))
	pressKeys(fe, "k", "k")
	require.True(t, fe.tui.IsFocused(a.view))
	typeText(fe, "draft")
	pressKeys(fe, "esc")
	require.False(t, a.finished, "esc leaves the ask unanswered")
	require.Same(t, fe.spanTrees[approvalToolID], fe.tui.Focused())

	// Left, the row has its own keys: ↓ walks back onto the ask, ↓ again
	// leaves for the next row (j would be text), keeping the draft.
	pressKeys(fe, "j")
	require.True(t, fe.tui.IsFocused(a.view))
	pressKeys(fe, "down")
	require.Equal(t, approvalTool2ID, fe.FocusedSpan)
	require.Equal(t, "draft", string(a.input))
}

// A text ask takes focus with its row like any ask, and then letters are
// text: j and k type, while ↑↓ still leave for the neighbouring rows.
func TestAskTextTakesFocusWithItsRow(t *testing.T) {
	fe := approvalTestFrontend(t)
	a, _ := startAsk(t, fe, t.Context(), testAsk(approvalPush2ID, &prompt.AskText{}))
	require.False(t, fe.tui.IsFocused(a.view))
	pressKeys(fe, "k")
	require.Equal(t, approvalTool2ID, fe.FocusedSpan)
	require.True(t, fe.tui.IsFocused(a.view), "one step onto its row focuses it")
	typeText(fe, "jk")
	require.Equal(t, "jk", string(a.input))
	pressKeys(fe, "up")
	require.Equal(t, approvalToolID, fe.FocusedSpan, "↑ leaves for the row above")
	require.Same(t, fe.spanTrees[approvalToolID], fe.tui.Focused())
	pressKeys(fe, "down")
	require.True(t, fe.tui.IsFocused(a.view), "and coming back focuses it again")
	require.Equal(t, "jk", string(a.input), "keeping the draft")
}

func TestAskCancellation(t *testing.T) {
	fe := approvalTestFrontend(t)
	ctx, cancel := context.WithCancel(t.Context())
	a, results := startAsk(t, fe, ctx, testAsk(approvalPushID, &prompt.AskSecret{}))
	pressKeys(fe, "k", "k")
	require.True(t, fe.tui.IsFocused(a.view))
	cancel()
	res := awaitAsk(t, fe, results)
	require.ErrorIs(t, res.err, context.Canceled)
	require.Nil(t, res.resp)
	require.Eventually(t, func() bool {
		fe.tui.Step()
		return len(fe.approvals) == 0
	}, 5*time.Second, 5*time.Millisecond)
	require.Same(t, fe.spanTrees[approvalToolID], fe.tui.Focused(), "focus returns to the row")
}

func TestAskBesideApproval(t *testing.T) {
	fe := approvalTestFrontend(t)
	approval, approvalResults := startApproval(t, fe, t.Context(), pushApproval(approvalPushID, ""))
	ask, askResults := startAsk(t, fe, t.Context(), testAsk(approvalPush2ID, &prompt.AskBoolean{}))
	frame := frameText(fe.tui.Step())
	require.Contains(t, frame, pushQuestion)
	require.Contains(t, frame, "◆ Deploy to production?")

	pressKeys(fe, "k")
	require.True(t, fe.tui.IsFocused(ask.view), "the nearer one takes focus with its row")
	pressKeys(fe, "y")
	require.True(t, awaitAsk(t, fe, askResults).resp.GetBoolean())
	pressKeys(fe, "a")
	require.True(t, fe.tui.IsFocused(approval.view))
	pressKeys(fe, "n")
	require.Equal(t, prompt.APPROVAL_DENY, awaitApproval(t, fe, approvalResults).decision)
}

func TestAskOffscreenCue(t *testing.T) {
	fe := approvalTestFrontend(t)
	a, _ := startAsk(t, fe, t.Context(), testAsk(approvalPushID, &prompt.AskBoolean{}))
	require.Contains(t, ansiStrip(fe.approvalCueLine(a, "↑")), "chief is waiting for an answer ↑")

	// Without an agent or module, the engine itself asks.
	req := testAsk(approvalPush2ID, &prompt.AskBoolean{})
	req.Requester = nil
	b, _ := startAsk(t, fe, t.Context(), req)
	require.Contains(t, ansiStrip(fe.approvalCueLine(b, "↑")), "Dagger is waiting for an answer ↑")
}

func TestAskSaysItIsRemembered(t *testing.T) {
	fe := approvalTestFrontend(t)
	req := testAsk(approvalPushID, &prompt.AskText{})
	req.PersistentKey = `prompt:v1:"string":"m":"k"`
	a, _ := startAsk(t, fe, t.Context(), req)
	require.Contains(t, ansiStrip(strings.Join(fe.askLines(a, true, 200), "\n")), "Your answer will be remembered in ")

	secret := testAsk(approvalPush2ID, &prompt.AskSecret{})
	secret.PersistentKey = `prompt:v1:"secret":"m":"k"`
	b, _ := startAsk(t, fe, t.Context(), secret)
	require.NotContains(t, ansiStrip(strings.Join(fe.askLines(b, true, 200), "\n")), "remembered", "secrets never are")
}

func TestAskLongInputShowsItsEnd(t *testing.T) {
	fe := approvalTestFrontend(t)
	a, _ := startAsk(t, fe, t.Context(), testAsk(approvalPushID, &prompt.AskText{}))
	pressKeys(fe, "k", "k")
	require.True(t, fe.tui.IsFocused(a.view))
	typeText(fe, strings.Repeat("abcdef", 40)+"ENDMARK")
	lines := fe.askLines(a, true, 60)
	input := lines[lineIndex(t, lines, "ENDMARK")]
	require.Contains(t, ansiStrip(input), "▶ …")
	require.LessOrEqual(t, ansiWidth(input), 60, "the input fits the width")
	require.True(t, strings.HasSuffix(strings.TrimRight(ansiStrip(input), " "), "ENDMARK"),
		"the end of the input, where the typing is, stays in view")
}

func ansiStrip(s string) string { return frameText([]string{s}) }

func ansiWidth(s string) int { return ansi.StringWidth(s) }
