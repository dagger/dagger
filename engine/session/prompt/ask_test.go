package prompt

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/huh"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// useTempConfig points the remembered approvals and answers at a temporary
// directory, so tests never touch the user's.
func useTempConfig(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	oldRoot, oldConfirmations, oldAnswers := configRoot, promptConfirmationsFile, promptAnswersFile
	configRoot = dir
	promptConfirmationsFile = filepath.Join(dir, "prompt-confirmations.json")
	promptAnswersFile = filepath.Join(dir, "prompt-answers.json")
	t.Cleanup(func() {
		configRoot, promptConfirmationsFile, promptAnswersFile = oldRoot, oldConfirmations, oldAnswers
	})
	return dir
}

// textHandler is a frontend with only plain prompts and forms, like plain and
// dots: one-line text through HandlePrompt, the rest through forms.
type textHandler struct {
	answer any
	// answers, if any, answer the prompts one by one before answer does
	answers []any
	typed   string
	prompts []string
	forms   int
	views   []string
}

func (h *textHandler) HandlePrompt(_ context.Context, _, prompt string, dest any) error {
	h.prompts = append(h.prompts, prompt)
	answer := h.answer
	if len(h.answers) > 0 {
		answer, h.answers = h.answers[0], h.answers[1:]
	}
	switch d := dest.(type) {
	case *bool:
		*d = answer.(bool)
	case *string:
		if answer != nil { // nil: just enter, keeping the default
			*d = answer.(string)
		}
	}
	return nil
}

func (h *textHandler) HandleForm(_ context.Context, form *huh.Form) error {
	h.forms++
	form.Init()
	field := form.GetFocusedField()
	field.Focus()
	field.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(h.typed)})
	h.views = append(h.views, field.View())
	return nil
}

type askHandler struct {
	textHandler
	resp  *AskResponse
	err   error
	asked []*AskRequest
}

func (h *askHandler) HandleAsk(_ context.Context, req *AskRequest) (*AskResponse, error) {
	h.asked = append(h.asked, req)
	return h.resp, h.err
}

func boolAsk(key string) *AskRequest {
	return &AskRequest{
		Kind:          "test",
		Title:         "Proceed?",
		Message:       "Shall **we**?",
		Requester:     &ApprovalRequester{AgentName: "worker", Module: "keeper", Function: "Keeper.go"},
		PersistentKey: key,
		Input:         &AskRequest_Boolean{Boolean: &AskBoolean{Default: true}},
	}
}

func TestPromptAskFallback(t *testing.T) {
	useTempConfig(t)
	t.Run("boolean", func(t *testing.T) {
		h := &textHandler{answer: false}
		res, err := NewPromptAttachable(h).PromptAsk(t.Context(), boolAsk(""))
		require.NoError(t, err)
		require.Equal(t, &AskResponse{Answer: &AskResponse_Boolean{Boolean: false}}, res)
		// Plain frontends show only the prompt: it names who asks.
		require.Equal(t, []string{"Proceed?\n\nShall **we**?\n\n" + `(requested by agent "worker", module "keeper", function "Keeper.go")`}, h.prompts,
			"plain prompts have no title of their own: it heads the text")
	})
	t.Run("text", func(t *testing.T) {
		h := &textHandler{answer: "hello"}
		req := &AskRequest{Title: "Name?", Input: &AskRequest_Text{Text: &AskText{}}}
		res, err := NewPromptAttachable(h).PromptAsk(t.Context(), req)
		require.NoError(t, err)
		require.Equal(t, "hello", res.GetText())
		require.Equal(t, []string{"Name?"}, h.prompts)
	})
	t.Run("multiline text uses a form", func(t *testing.T) {
		h := &textHandler{typed: "abc"}
		req := &AskRequest{Message: "Notes?", Input: &AskRequest_Text{Text: &AskText{Multiline: true}}}
		res, err := NewPromptAttachable(h).PromptAsk(t.Context(), req)
		require.NoError(t, err)
		require.Equal(t, "abc", res.GetText())
		require.Equal(t, 1, h.forms)
		require.Empty(t, h.prompts)
	})
	t.Run("secret is masked", func(t *testing.T) {
		h := &textHandler{typed: "hunter2"}
		req := &AskRequest{Message: "Token?", Input: &AskRequest_Secret{Secret: &AskSecret{}}}
		res, err := NewPromptAttachable(h).PromptAsk(t.Context(), req)
		require.NoError(t, err)
		require.Equal(t, []byte("hunter2"), res.GetSecret())
		require.Empty(t, h.prompts, "a secret must never be asked through a plain prompt")
		require.Len(t, h.views, 1)
		require.NotContains(t, h.views[0], "hunter2")
	})
	t.Run("select", func(t *testing.T) {
		h := &textHandler{}
		req := &AskRequest{Message: "Which?", Input: &AskRequest_Select{Select: &AskSelect{
			Choices:       []*SelectChoice{{Id: "a", Label: "A"}, {Id: "b", Label: "B"}},
			DefaultChoice: "b",
		}}}
		res, err := NewPromptAttachable(h).PromptAsk(t.Context(), req)
		require.NoError(t, err)
		require.Equal(t, "b", res.GetChoice(), "just enter answers the default")
		require.Zero(t, h.forms, "a numbered list, answered by typing")
	})
}

func choiceAsk(allowOther, allowNotes bool) *AskRequest {
	return &AskRequest{
		Kind:      "prompt",
		Message:   "Which database?",
		Requester: &ApprovalRequester{Module: "keeper"},
		Input: &AskRequest_Select{Select: &AskSelect{
			Choices: []*SelectChoice{
				{Id: "pg", Label: "Postgres", Description: "Relational.\nBattle-tested."},
				{Id: "sqlite", Label: "SQLite", Description: "Embedded."},
				{Id: "none", Label: "None"},
			},
			DefaultChoice: "sqlite",
			Recommended:   "sqlite",
			AllowOther:    allowOther,
			AllowNotes:    allowNotes,
		}},
	}
}

func TestPromptAskChoiceFallback(t *testing.T) {
	useTempConfig(t)
	for _, tc := range []struct {
		name       string
		other      bool
		notes      bool
		answers    []any
		want       *AskResponse
		wantAsked  int
		wantPrompt string
	}{
		{name: "default", answers: []any{nil}, want: NewChoiceAnswer("sqlite", "", ""), wantAsked: 1},
		{name: "by number", answers: []any{"1"}, want: NewChoiceAnswer("pg", "", ""), wantAsked: 1},
		{name: "by label", answers: []any{" postgres "}, want: NewChoiceAnswer("pg", "", ""), wantAsked: 1},
		{
			name: "not a choice asks again", answers: []any{"7", "mongo", "pg", "3"},
			want: NewChoiceAnswer("none", "", ""), wantAsked: 4, wantPrompt: `"mongo" is not one of the choices. Answer with a number from 1 to 3`,
		},
		{name: "other", other: true, answers: []any{"MySQL"}, want: NewChoiceAnswer("", "MySQL", ""), wantAsked: 1},
		{name: "a number past the choices is other", other: true, answers: []any{"5432"}, want: NewChoiceAnswer("", "5432", ""), wantAsked: 1},
		{name: "an ID is other", other: true, answers: []any{"pg"}, want: NewChoiceAnswer("", "pg", ""), wantAsked: 1},
		{name: "notes", notes: true, answers: []any{"1", "keep it small "}, want: NewChoiceAnswer("pg", "", "keep it small"), wantAsked: 2},
		{name: "no notes", notes: true, answers: []any{"1", nil}, want: NewChoiceAnswer("pg", "", ""), wantAsked: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &textHandler{answers: tc.answers}
			res, err := NewPromptAttachable(h).PromptAsk(t.Context(), choiceAsk(tc.other, tc.notes))
			require.NoError(t, err)
			require.Equal(t, tc.want, res)
			require.Len(t, h.prompts, tc.wantAsked)
			if tc.wantPrompt != "" {
				require.Contains(t, h.prompts, tc.wantPrompt)
			}
		})
	}

	h := &textHandler{answers: []any{nil}}
	titled := choiceAsk(true, false)
	titled.Title = "Pick a database"
	_, err := NewPromptAttachable(h).PromptAsk(t.Context(), titled)
	require.NoError(t, err)
	require.Equal(t, "Pick a database\n\nWhich database?\n\n"+`(requested by module "keeper")`+"\n\n"+
		"  1. Postgres\n"+
		"     Relational.\n"+
		"     Battle-tested.\n"+
		"  2. SQLite (recommended)\n"+
		"     Embedded.\n"+
		"  3. None\n"+
		"Answer with a number from 1 to 3, or with an answer of your own", h.prompts[0])
}

func TestPromptAskChoiceAnswers(t *testing.T) {
	useTempConfig(t)
	for _, tc := range []struct {
		name         string
		other, notes bool
		resp         *AskResponse
		ok           bool
	}{
		{"a choice", false, false, NewChoiceAnswer("pg", "", ""), true},
		{"a choice, structured", false, false, &AskResponse{Answer: &AskResponse_ChoiceAnswer{ChoiceAnswer: &AskChoiceAnswer{Choice: "pg"}}}, true},
		{"not a choice", false, false, NewChoiceAnswer("mongo", "", ""), false},
		{"other, not allowed", false, false, NewChoiceAnswer("", "MySQL", ""), false},
		{"other", true, false, NewChoiceAnswer("", "MySQL", ""), true},
		{"other and a choice", true, false, &AskResponse{Answer: &AskResponse_ChoiceAnswer{ChoiceAnswer: &AskChoiceAnswer{Choice: "pg", Other: "MySQL"}}}, false},
		{"nothing", true, true, &AskResponse{Answer: &AskResponse_ChoiceAnswer{ChoiceAnswer: &AskChoiceAnswer{Notes: "hm"}}}, false},
		{"notes, not allowed", false, false, NewChoiceAnswer("pg", "", "fast"), false},
		{"notes", false, true, NewChoiceAnswer("pg", "", "fast"), true},
		{"other with notes", true, true, NewChoiceAnswer("", "MySQL", "fast"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &askHandler{resp: tc.resp}
			res, err := NewPromptAttachable(h).PromptAsk(t.Context(), choiceAsk(tc.other, tc.notes))
			if !tc.ok {
				require.Equal(t, codes.Internal, status.Code(err))
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.resp, res)
		})
	}
}

// Rewriting the remembered answers keeps what this client does not know: a
// later client's fields, and its entries.
func TestPromptAskRememberedKeepsUnknown(t *testing.T) {
	dir := useTempConfig(t)
	file := filepath.Join(dir, "prompt-answers.json")
	require.NoError(t, os.WriteFile(file, []byte(`{"answers":{"later":{"choice":"pg","future":[1,2]},"odd":{"novel":true}}}`), 0600))
	h := &askHandler{resp: &AskResponse{Answer: &AskResponse_Boolean{Boolean: true}}}
	_, err := NewPromptAttachable(h).PromptAsk(t.Context(), boolAsk("mine"))
	require.NoError(t, err)
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	require.JSONEq(t, `{"answers":{"later":{"choice":"pg","future":[1,2]},"odd":{"novel":true},"mine":{"boolean":true}}}`, string(data))

	// An entry this client cannot read asks.
	odd := boolAsk("odd")
	_, err = NewPromptAttachable(h).PromptAsk(t.Context(), odd)
	require.NoError(t, err)
	require.Len(t, h.asked, 2)
}

func TestPromptAskChoiceRemembered(t *testing.T) {
	useTempConfig(t)
	for i, resp := range []*AskResponse{
		NewChoiceAnswer("pg", "", ""),
		NewChoiceAnswer("pg", "", "fast"),
		NewChoiceAnswer("", "MySQL", "fast"),
	} {
		h := &askHandler{resp: resp}
		p := NewPromptAttachable(h)
		req := choiceAsk(true, true)
		req.PersistentKey = "choice-" + strconv.Itoa(i)
		for range 2 {
			res, err := p.PromptAsk(t.Context(), req)
			require.NoError(t, err)
			require.Equal(t, resp, res)
		}
		require.Len(t, h.asked, 1, "a remembered answer answers without asking")

		// Remembered notes or an answer of one's own only answer a question
		// that still allows them.
		strict := choiceAsk(false, false)
		strict.PersistentKey = req.PersistentKey
		h.resp = NewChoiceAnswer("none", "", "")
		res, err := p.PromptAsk(t.Context(), strict)
		require.NoError(t, err)
		if resp.GetChoice() == "pg" {
			require.Len(t, h.asked, 1, "a plain choice still answers")
			require.Equal(t, "pg", res.GetChoice())
		} else {
			require.Len(t, h.asked, 2, "asked again")
			require.Equal(t, "none", res.GetChoice())
		}
	}
}

func TestPromptAskHandler(t *testing.T) {
	useTempConfig(t)
	h := &askHandler{resp: &AskResponse{Answer: &AskResponse_Boolean{Boolean: true}}}
	res, err := NewPromptAttachable(h).PromptAsk(t.Context(), boolAsk(""))
	require.NoError(t, err)
	require.True(t, res.GetBoolean())
	require.Len(t, h.asked, 1)
	require.Empty(t, h.prompts, "an AskHandler is not asked through plain prompts")

	// An answer of another kind is refused.
	h = &askHandler{resp: &AskResponse{Answer: &AskResponse_Text{Text: "yes"}}}
	_, err = NewPromptAttachable(h).PromptAsk(t.Context(), boolAsk(""))
	require.Equal(t, codes.Internal, status.Code(err))

	// A choice that was not offered is refused.
	h = &askHandler{resp: &AskResponse{Answer: &AskResponse_Choice{Choice: "c"}}}
	_, err = NewPromptAttachable(h).PromptAsk(t.Context(), &AskRequest{Message: "Which?", Input: &AskRequest_Select{Select: &AskSelect{
		Choices:       []*SelectChoice{{Id: "a", Label: "A"}, {Id: "b", Label: "B"}},
		DefaultChoice: "a",
	}}})
	require.Equal(t, codes.Internal, status.Code(err))

	// A canceled ask is canceled, not failed.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	h = &askHandler{err: context.Canceled}
	_, err = NewPromptAttachable(h).PromptAsk(ctx, boolAsk(""))
	require.Equal(t, codes.Canceled, status.Code(err))

	h = &askHandler{err: errors.New("boom")}
	_, err = NewPromptAttachable(h).PromptAsk(t.Context(), boolAsk(""))
	require.Equal(t, codes.Internal, status.Code(err))

	// Without a frontend nobody can answer.
	_, err = NewPromptAttachable(nil).PromptAsk(t.Context(), boolAsk(""))
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
}

func TestPromptAskInvalid(t *testing.T) {
	for _, req := range []*AskRequest{
		{Input: &AskRequest_Boolean{Boolean: &AskBoolean{}}},
		{Message: "no input"},
		{Message: "one choice", Input: &AskRequest_Select{Select: &AskSelect{
			Choices: []*SelectChoice{{Id: "a", Label: "A"}}, DefaultChoice: "a",
		}}},
		{Message: "no default", Input: &AskRequest_Select{Select: &AskSelect{
			Choices: []*SelectChoice{{Id: "a", Label: "A"}, {Id: "b", Label: "B"}},
		}}},
		{Message: "recommends no choice", Input: &AskRequest_Select{Select: &AskSelect{
			Choices: []*SelectChoice{{Id: "a", Label: "A"}, {Id: "b", Label: "B"}}, DefaultChoice: "a", Recommended: "c",
		}}},
	} {
		_, err := NewPromptAttachable(&askHandler{}).PromptAsk(t.Context(), req)
		require.Equal(t, codes.InvalidArgument, status.Code(err), "%v", req)
	}
}

func TestPromptAskRemembers(t *testing.T) {
	dir := useTempConfig(t)
	h := &askHandler{resp: &AskResponse{Answer: &AskResponse_Boolean{Boolean: false}}}
	p := NewPromptAttachable(h)
	for range 2 {
		res, err := p.PromptAsk(t.Context(), boolAsk("k1"))
		require.NoError(t, err)
		require.False(t, res.GetBoolean())
	}
	require.Len(t, h.asked, 1, "a remembered answer answers without asking")

	// A remembered answer of another kind does not answer.
	h.resp = &AskResponse{Answer: &AskResponse_Text{Text: "x"}}
	req := &AskRequest{Message: "Text?", PersistentKey: "k1", Input: &AskRequest_Text{Text: &AskText{}}}
	res, err := p.PromptAsk(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, "x", res.GetText())
	require.Len(t, h.asked, 2)

	// A secret is never remembered, whatever the request says.
	h.resp = &AskResponse{Answer: &AskResponse_Secret{Secret: []byte("hunter2")}}
	secret := &AskRequest{Message: "Token?", PersistentKey: "k2", Input: &AskRequest_Secret{Secret: &AskSecret{}}}
	for range 2 {
		_, err := p.PromptAsk(t.Context(), secret)
		require.NoError(t, err)
	}
	require.Len(t, h.asked, 4)
	data, err := os.ReadFile(filepath.Join(dir, "prompt-answers.json"))
	require.NoError(t, err)
	require.NotContains(t, string(data), "k2")
	require.NotContains(t, string(data), "hunter2")
	info, err := os.Stat(filepath.Join(dir, "prompt-answers.json"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())
}

func TestPromptApprovalLegacyKeys(t *testing.T) {
	useTempConfig(t)
	var p PromptResponses
	promptMutex.Lock()
	require.NoError(t, p.persistResponse("allow_llm:github.com/a/b"))
	promptMutex.Unlock()

	h := &approvalHandler{decision: APPROVAL_DENY}
	req := &ApprovalRequest{
		Kind: "llm", Prompt: "Allow LLM access?", PersistentKey: "approval:v2:llm",
		LegacyPersistentKeys: []string{"allow_llm:github.com/a/b"},
	}
	res, err := NewPromptAttachable(h).PromptApproval(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, APPROVAL_ALLOW_FOREVER, res.Decision, "a grant an older client remembered still holds")

	// Without a key of today's, no forever grant is offered, so none answers.
	req.PersistentKey = ""
	res, err = NewPromptAttachable(h).PromptApproval(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, APPROVAL_DENY, res.Decision)

	// A new forever grant goes under today's key only.
	req = &ApprovalRequest{
		Kind: "llm", Prompt: "Allow LLM access?", PersistentKey: "approval:v2:llm:new",
		LegacyPersistentKeys: []string{"allow_llm:github.com/c/d"},
	}
	h.decision = APPROVAL_ALLOW_FOREVER
	_, err = NewPromptAttachable(h).PromptApproval(t.Context(), req)
	require.NoError(t, err)
	data, err := os.ReadFile(promptConfirmationsFile)
	require.NoError(t, err)
	require.Contains(t, string(data), "approval:v2:llm:new")
	require.False(t, strings.Contains(string(data), "allow_llm:github.com/c/d"))

	// A plain frontend's yes where a yes was always remembered forever still
	// is, under today's key.
	plain := &boolHandler{answer: true}
	req = &ApprovalRequest{
		Kind: "llm", Prompt: "Allow LLM access?", PersistentKey: "approval:v2:llm:plain",
		LegacyPersistentKeys: []string{"allow_llm:github.com/e/f"},
	}
	res, err = NewPromptAttachable(plain).PromptApproval(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, APPROVAL_ALLOW_FOREVER, res.Decision)
	data, err = os.ReadFile(promptConfirmationsFile)
	require.NoError(t, err)
	require.Contains(t, string(data), "approval:v2:llm:plain")
}
