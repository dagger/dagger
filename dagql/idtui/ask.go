package idtui

import (
	"context"
	"strconv"
	"strings"
	"unicode"

	"github.com/charmbracelet/bubbles/key"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"

	"github.com/dagger/dagger/engine/session/prompt"
)

// Asks are questions the engine or a module puts to the user (see
// prompt.AskRequest): a yes/no answer, some text, a choice, or a secret.
// They live where approvals do, and behave the same way (see approval.go):
// inline beneath the call that asked, taking focus with that row (and only
// that row) or a jump with the approval key, left with esc for the row's own
// keys, answered with keys of their own, and cued and notified while they
// wait.
//
// What differs is the input:
//
//   - A yes/no ask or a selection is a list of choices like an approval's,
//     starting on the request's default: ↑↓ (j/k) move, enter confirms, and
//     y/n (yes/no) or 1-9 (a selection) answer straight away. A selection
//     shows each choice's description beneath it and marks the recommended
//     one. Where it allows them, o types an answer of one's own (also the
//     last row, Other), and n types notes, which enter confirms with the
//     highlighted choice; esc goes back to the choices, keeping either
//     draft, which a later answer still carries. The keys are single
//     letters and digits, stable whatever is asked, so a multiplexer client
//     answers by sending keystrokes.
//   - A text or secret ask is a one-line editor (several lines when asked
//     for, alt+enter or ctrl+j adding one): what is typed goes in, enter
//     submits, backspace and ctrl+u edit, ↑↓ leave for the rows. Taking
//     focus with its row, it takes letters too: j/k type rather than move,
//     so ↑↓ or esc are the ways off it. A secret shows only a mask, and its
//     keys are never echoed to the keymap.

var _ prompt.AskHandler = (*frontendPretty)(nil)

// HandleAsk implements prompt.AskHandler: it shows the question inline under
// the call that asked and blocks until the user answers or ctx is canceled.
// Several may be pending at once, beside approvals.
func (fe *frontendPretty) HandleAsk(ctx context.Context, req *prompt.AskRequest) (*prompt.AskResponse, error) {
	if fe.reportOnly {
		return nil, ErrNonInteractive
	}
	a := &pendingApproval{
		req:  askHeader(req),
		ask:  req,
		done: make(chan struct{}),
	}
	a.choices, a.defaultChoice = askChoices(req)
	a.selected = a.defaultChoice
	if text := req.GetText(); text != nil {
		a.input = []rune(text.GetDefault())
	}
	a.view = &ApprovalView{fe: fe, approval: a}
	requester := req.GetRequester().GetAgentName()
	if requester == "" {
		requester = req.GetRequester().GetModule()
	}
	fe.notifyPrompt(requester, askQuestion(req))
	if err := fe.awaitApproval(ctx, a); err != nil {
		return nil, err
	}
	return a.answer, nil
}

// askHeader is what an ask shares with an approval, for everything that
// treats the two alike: who asks, and the call it is anchored to.
func askHeader(req *prompt.AskRequest) *prompt.ApprovalRequest {
	question := askQuestion(req)
	return &prompt.ApprovalRequest{
		Kind:      req.GetKind(),
		Prompt:    question,
		Question:  question,
		Requester: req.GetRequester(),
		TraceId:   req.GetTraceId(),
		SpanId:    req.GetSpanId(),
	}
}

// askQuestion is the one line an ask is headed by: its title, else the
// first line of its message.
func askQuestion(req *prompt.AskRequest) string {
	if title := strings.TrimSpace(req.GetTitle()); title != "" {
		return title
	}
	first, _, _ := strings.Cut(strings.TrimSpace(req.GetMessage()), "\n")
	return strings.TrimSpace(first)
}

// askChoices lists a yes/no ask's or a selection's answers, and which one is
// selected by default. Other asks have none.
func askChoices(req *prompt.AskRequest) ([]approvalChoice, int) {
	switch {
	case req.GetBoolean() != nil:
		choices := []approvalChoice{
			{key: "y", label: "Yes", id: "yes"},
			{key: "n", label: "No", id: "no"},
		}
		if req.GetBoolean().GetDefault() {
			return choices, 0
		}
		return choices, 1
	case req.GetSelect() != nil:
		sel := req.GetSelect()
		var choices []approvalChoice
		def := 0
		for i, c := range sel.GetChoices() {
			k := ""
			if i < 9 {
				k = strconv.Itoa(i + 1)
			}
			choices = append(choices, approvalChoice{
				key:         k,
				label:       c.GetLabel(),
				id:          c.GetId(),
				description: c.GetDescription(),
				recommended: c.GetId() == sel.GetRecommended(),
			})
			if c.GetId() == sel.GetDefaultChoice() {
				def = i
			}
		}
		if sel.GetAllowOther() {
			choices = append(choices, approvalChoice{key: askOtherKey, label: "Other", other: true})
		}
		return choices, def
	}
	return nil, 0
}

// The keys of a selection's other answer and notes, beside its choices' 1-9.
const (
	askOtherKey = "o"
	askNotesKey = "n"
)

// askField is the field of a selection being typed into.
type askField int

const (
	askFieldNone askField = iota
	// askFieldOther is the answer in one's own words.
	askFieldOther
	// askFieldNotes are the notes attached to the answer.
	askFieldNotes
)

// askTakesText reports whether an ask is answered by typing.
func askTakesText(req *prompt.AskRequest) bool {
	return req.GetText() != nil || req.GetSecret() != nil
}

// askTyping reports whether keys type into a focused ask: a text or secret
// ask's input, or a selection's other answer or notes being edited.
func askTyping(a *pendingApproval) bool {
	return askTakesText(a.ask) || a.editing != askFieldNone
}

// askBuffer is what typing into a goes to.
func askBuffer(a *pendingApproval) *[]rune {
	switch a.editing {
	case askFieldOther:
		return &a.other
	case askFieldNotes:
		return &a.notes
	}
	return &a.input
}

// editAsk starts typing into one of a selection's fields, if it allows it.
func (fe *frontendPretty) editAsk(a *pendingApproval, field askField) {
	sel := a.ask.GetSelect()
	switch {
	case field == askFieldOther && sel.GetAllowOther():
		a.selected = len(a.choices) - 1 // the Other row
	case field == askFieldNotes && sel.GetAllowNotes():
	default:
		return
	}
	a.editing = field
	a.view.Update()
}

// answerOther answers a selection with what was typed as one's own answer,
// unless nothing was.
func (fe *frontendPretty) answerOther(a *pendingApproval) {
	other := strings.TrimSpace(string(a.other))
	if other == "" {
		fe.editAsk(a, askFieldOther)
		return
	}
	fe.finishAsk(a, prompt.NewChoiceAnswer("", other, strings.TrimSpace(string(a.notes))))
	a.other, a.notes = nil, nil
}

func askMultiline(req *prompt.AskRequest) bool {
	return req.GetText().GetMultiline() || req.GetSecret().GetMultiline()
}

// waitingFor names what an approval or ask is waiting for, in its cue.
func waitingFor(a *pendingApproval) string {
	if a.ask != nil {
		return "an answer"
	}
	return "approval"
}

// finishAsk answers an ask and tears it down. Must run on the UI goroutine.
func (fe *frontendPretty) finishAsk(a *pendingApproval, answer *prompt.AskResponse) {
	if a.finished {
		return
	}
	a.answer = answer
	fe.finishApproval(a, prompt.APPROVAL_DENY, nil)
}

// pickAskChoice answers a yes/no ask or a selection with its i'th choice.
func (fe *frontendPretty) pickAskChoice(a *pendingApproval, i int) {
	if i < 0 || i >= len(a.choices) {
		return
	}
	c := a.choices[i]
	if a.ask.GetBoolean() != nil {
		fe.finishAsk(a, &prompt.AskResponse{Answer: &prompt.AskResponse_Boolean{Boolean: c.id == "yes"}})
		return
	}
	if c.other {
		a.selected = i
		fe.answerOther(a)
		return
	}
	// Notes typed earlier go with whichever choice is made.
	fe.finishAsk(a, prompt.NewChoiceAnswer(c.id, "", strings.TrimSpace(string(a.notes))))
	a.other, a.notes = nil, nil
}

// submitAsk answers a text or secret ask with what was typed.
func (fe *frontendPretty) submitAsk(a *pendingApproval) {
	value := string(a.input)
	if a.ask.GetSecret() != nil {
		fe.finishAsk(a, &prompt.AskResponse{Answer: &prompt.AskResponse_Secret{Secret: []byte(value)}})
	} else {
		fe.finishAsk(a, &prompt.AskResponse{Answer: &prompt.AskResponse_Text{Text: value}})
	}
	a.input = nil
}

// handleAskKey answers or steers a focused yes/no ask or selection. Keys it
// does not claim bubble on to navigation.
func (fe *frontendPretty) handleAskKey(a *pendingApproval, keyStr string) bool {
	switch keyStr {
	case "up", "k":
		if a.selected == 0 {
			return false // past the top: on to the row above
		}
		a.selected--
		a.view.Update()
		return true
	case "down", "j":
		if a.selected == len(a.choices)-1 {
			return false // past the bottom: on to the row below
		}
		a.selected++
		a.view.Update()
		return true
	case "left", "right", "h", "l":
		// Would collapse or expand the row underneath.
		return true
	case "enter":
		fe.pickAskChoice(a, a.selected)
		return true
	case "esc", "alt+esc":
		fe.restoreApprovalFocus(a)
		return true
	case approvalNavKey:
		// Not an answer, but on an ask it never jumps elsewhere either, as
		// on an approval.
		return true
	case askOtherKey, askNotesKey:
		if a.ask.GetSelect() == nil {
			break
		}
		field := askFieldOther
		if keyStr == askNotesKey {
			field = askFieldNotes
		}
		// Claimed even when not allowed: a selection's keys never fall
		// through to navigation.
		fe.editAsk(a, field)
		return true
	}
	for i, c := range a.choices {
		if c.key != "" && c.key == keyStr {
			fe.pickAskChoice(a, i)
			return true
		}
	}
	return false
}

// handleAskTextKey edits or submits a focused text or secret ask. Keys it
// does not claim (↑↓, tab, alt+a, ...) bubble on to navigation.
func (fe *frontendPretty) handleAskTextKey(a *pendingApproval, k uv.Key) bool {
	if a.finished {
		return false
	}
	keyStr := k.String()
	buf := askBuffer(a)
	editing := a.editing != askFieldNone
	switch {
	case editing && (keyStr == "esc" || keyStr == "alt+esc" || k.Code == uv.KeyUp || k.Code == uv.KeyDown):
		// Back to the choices, keeping the draft.
		a.editing = askFieldNone
		a.view.Update()
		fe.recordKeyPress(keyStr)
		return true
	case keyStr == "esc" || keyStr == "alt+esc":
		fe.restoreApprovalFocus(a)
		fe.recordKeyPress(keyStr)
		return true
	case k.Code == uv.KeyEnter && (k.Mod.Contains(uv.ModShift) || k.Mod.Contains(uv.ModAlt)),
		k.Code == 'j' && k.Mod == uv.ModCtrl:
		if !editing && askMultiline(a.ask) {
			*buf = append(*buf, '\n')
			a.view.Update()
		}
		return true
	case k.Code == uv.KeyEnter && k.Mod == 0:
		fe.recordKeyPress(keyStr)
		switch a.editing {
		case askFieldOther:
			fe.answerOther(a)
		case askFieldNotes:
			// The notes go with the highlighted choice.
			a.editing = askFieldNone
			fe.pickAskChoice(a, a.selected)
		default:
			fe.submitAsk(a)
		}
		return true
	case k.Code == uv.KeyBackspace:
		if len(*buf) > 0 {
			*buf = (*buf)[:len(*buf)-1]
			a.view.Update()
		}
		return true
	case k.Code == 'u' && k.Mod == uv.ModCtrl:
		*buf = nil
		a.view.Update()
		return true
	case k.Code == uv.KeyLeft, k.Code == uv.KeyRight:
		// No cursor to move: the input only grows at its end. Claimed, or
		// they would collapse or expand the row underneath.
		return true
	case k.Text != "" && !k.Mod.Contains(uv.ModCtrl) && !k.Mod.Contains(uv.ModAlt):
		*buf = append(*buf, []rune(k.Text)...)
		a.view.Update()
		return true
	}
	return false
}

// pasteAsk appends pasted text to a text or secret ask, or the field of a
// selection being typed into, flattened to one line unless it takes several.
func (fe *frontendPretty) pasteAsk(a *pendingApproval, content string) {
	content = strings.ReplaceAll(content, "\r\n", "\n")
	if a.editing != askFieldNone || !askMultiline(a.ask) {
		content = strings.ReplaceAll(content, "\n", " ")
	}
	buf := askBuffer(a)
	*buf = append(*buf, []rune(content)...)
	a.view.Update()
}

func (fe *frontendPretty) askKeys(a *pendingApproval) []key.Binding {
	next := key.NewBinding(key.WithKeys(approvalJumpKey), key.WithHelp(approvalJumpKey, "next question"),
		KeyEnabled(len(fe.approvals) > 1))
	leave := key.NewBinding(key.WithKeys("esc", "alt+esc"), key.WithHelp("esc", "leave"))
	if a.editing != askFieldNone {
		return []key.Binding{
			key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "confirm")),
			key.NewBinding(key.WithKeys("esc", "alt+esc"), key.WithHelp("esc", "back to choices")),
			next,
		}
	}
	if askTakesText(a.ask) {
		return []key.Binding{
			key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "submit")),
			key.NewBinding(key.WithKeys("alt+enter", "ctrl+j"), key.WithHelp("alt+enter", "new line"),
				KeyEnabled(askMultiline(a.ask))),
			leave,
			next,
		}
	}
	binds := []key.Binding{
		key.NewBinding(key.WithKeys("↑↓", "up", "down", "j", "k"), key.WithHelp("↑↓", "choose")),
		key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "confirm")),
	}
	if a.ask.GetBoolean() != nil {
		binds = append(binds,
			key.NewBinding(key.WithKeys("y"), key.WithHelp("y", "yes")),
			key.NewBinding(key.WithKeys("n"), key.WithHelp("n", "no")))
	}
	if sel := a.ask.GetSelect(); sel != nil {
		binds = append(binds,
			key.NewBinding(key.WithKeys("1", "2", "3", "4", "5", "6", "7", "8", "9"), key.WithHelp("1-9", "pick")),
			key.NewBinding(key.WithKeys(askOtherKey), key.WithHelp(askOtherKey, "other answer"),
				KeyEnabled(sel.GetAllowOther())),
			key.NewBinding(key.WithKeys(askNotesKey), key.WithHelp(askNotesKey, "add notes"),
				KeyEnabled(sel.GetAllowNotes())))
	}
	return append(binds, leave, next)
}

// askInputDisplay escapes controls only for display. The default can come
// from a module, but Enter must still submit the original text if unedited.
func askInputDisplay(a *pendingApproval) string {
	secret := a.ask.GetSecret() != nil
	multiline := askMultiline(a.ask)
	var b strings.Builder
	for _, r := range a.input {
		switch {
		case r == '\n' && multiline:
			b.WriteRune(r)
		case secret:
			b.WriteRune('•')
		case unicode.IsControl(r), unicode.Is(unicode.Bidi_Control, r):
			quoted := strconv.QuoteRuneToASCII(r)
			b.WriteString(quoted[1 : len(quoted)-1])
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// askLines renders an ask: its question headed like an approval's, who asks,
// then -- when focused -- the message and the input, or a fold to two lines
// when not.
//
// The title and requester arrive as literal text, and the message as
// Markdown, all escaped by the engine (prompt.AskRequest).
func (fe *frontendPretty) askLines(a *pendingApproval, focused bool, width int) []string {
	out := NewOutput(new(strings.Builder), termenv.WithProfile(fe.profile))
	req := a.ask
	faint := func(s string) string { return out.String(s).Faint().String() }
	bold := func(s string) string { return out.String(s).Bold().String() }

	var lines []string
	add := func(line string) {
		lines = appendAskWrapped(lines, line, width)
	}

	question := askQuestion(req)
	add(out.String(IconApproval).Foreground(termenv.ANSIYellow).Bold().String() + " " + bold(question))

	var agent string
	if !a.anchor.IsValid() {
		agent = req.GetRequester().GetAgentName()
	}
	if !focused {
		add("  " + faint(joinNonEmpty(agent, approvalModule(a.req), fe.approvalUnfocusedHint(a))))
		return lines
	}
	who := approvalRequester(a.req, false)
	if full := approvalRequester(a.req, true); width <= 0 || ansi.StringWidth(full)+2 <= width {
		who = full
	}
	if who = joinNonEmpty(agent, who); who != "" {
		add("  " + faint(who))
	}
	if note := prompt.RememberedNote(req); note != "" {
		add("  " + faint(note))
	}

	// The message, unless it is all the header said.
	if msg := strings.TrimSpace(req.GetMessage()); msg != "" && msg != question {
		mdWidth := width - 2
		if mdWidth <= 0 {
			mdWidth = 80
		}
		rendered := strings.TrimSpace((&Markdown{
			Content:        msg,
			Width:          mdWidth,
			TableRuleColor: fe.logs.tableRuleColor,
		}).View())
		for _, l := range strings.Split(rendered, "\n") {
			lines = append(lines, "  "+l)
		}
	}

	lines = append(lines, "")
	if askTakesText(req) {
		return askTextInputLines(out, a, width, lines)
	}
	return askChoiceLines(out, a, width, lines)
}

// appendAskWrapped appends line to lines, wrapped to width with its
// continuation lines indented.
func appendAskWrapped(lines []string, line string, width int) []string {
	if width > 2 {
		line = ansi.Wrap(line, width, "")
	}
	for i, l := range strings.Split(line, "\n") {
		if i > 0 {
			l = "  " + l
		}
		lines = append(lines, l)
	}
	return lines
}

// askTextInputLines appends a focused text or secret ask's input and hint
// to lines.
func askTextInputLines(out *termenv.Output, a *pendingApproval, width int, lines []string) []string {
	req := a.ask
	faint := func(s string) string { return out.String(s).Faint().String() }
	bold := func(s string) string { return out.String(s).Bold().String() }
	value := askInputDisplay(a)
	cursor := out.String(" ").Reverse().String()
	for i, l := range strings.Split(value, "\n") {
		prefix := "  "
		if i == 0 {
			prefix = bold(CaretRightFilled) + " "
		}
		// Show the end of a line too long for the width, where the
		// typing (and the cursor) is, rather than cropping it off.
		if width > 0 {
			if excess := ansi.StringWidth(l) + 3 - width; excess > 0 {
				l = ansi.TruncateLeft(l, excess+1, "…")
			}
		}
		lines = append(lines, prefix+l)
	}
	lines[len(lines)-1] += cursor
	hint := "enter submit · esc leave"
	if askMultiline(req) {
		hint = "enter submit · alt+enter new line · esc leave"
	}
	return appendAskWrapped(lines, faint(hint), width)
}

// askChoiceLines appends a focused yes/no ask's or selection's choices,
// notes and hint to lines.
func askChoiceLines(out *termenv.Output, a *pendingApproval, width int, lines []string) []string {
	faint := func(s string) string { return out.String(s).Faint().String() }
	bold := func(s string) string { return out.String(s).Bold().String() }
	add := func(line string) {
		lines = appendAskWrapped(lines, line, width)
	}
	cursor := out.String(" ").Reverse().String()
	// typed is a field being typed into, its end kept in view.
	typed := func(prefix string, value []rune) string {
		l := string(value)
		if width > 0 {
			if excess := ansi.StringWidth(prefix) + ansi.StringWidth(l) + 1 - width; excess > 0 {
				l = ansi.TruncateLeft(l, excess+1, "…")
			}
		}
		return prefix + l + cursor
	}
	for i, c := range a.choices {
		label := c.label
		if c.recommended {
			label += " " + faint("(recommended)")
		}
		if c.other {
			label += "…"
			if a.editing == askFieldOther {
				lines = append(lines, typed(bold(CaretRightFilled+" "+c.key+"  "+c.label+": "), a.other))
				continue
			}
			if len(a.other) > 0 {
				label = c.label + ": " + string(a.other)
			}
		}
		if c.key != "" {
			label = c.key + "  " + label
		} else {
			label = "   " + label
		}
		if i == a.selected {
			add(bold(CaretRightFilled+" ") + bold(label))
		} else {
			add("  " + label)
		}
		if desc := strings.TrimSpace(c.description); desc != "" {
			for _, l := range strings.Split(desc, "\n") {
				add("     " + faint(l))
			}
		}
	}
	switch {
	case a.editing == askFieldNotes:
		lines = append(lines, typed("  "+bold("Notes: "), a.notes))
	case len(a.notes) > 0:
		add("  " + faint("Notes: ") + string(a.notes))
	}
	add(faint(askChoiceHint(a)))
	return lines
}

// askChoiceHint says which keys a focused yes/no ask or selection takes.
func askChoiceHint(a *pendingApproval) string {
	sel := a.ask.GetSelect()
	var hint string
	switch a.editing {
	case askFieldOther:
		hint = "enter submit · esc back to choices"
	case askFieldNotes:
		hint = "enter confirm · esc back to choices"
	default:
		hint = "↑↓ choose · enter confirm"
		if sel.GetAllowOther() {
			hint += " · " + askOtherKey + " other answer"
		}
		if sel.GetAllowNotes() {
			hint += " · " + askNotesKey + " add notes"
		}
		hint += " · esc leave"
	}
	return hint
}
