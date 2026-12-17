package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/dagger/dagger/dagql"
	"github.com/vektah/gqlparser/v2/ast"
)

// PromptRequest is a question the engine asks the user on behalf of the
// calling code (see Server.Prompt): a yes/no answer, some text, a choice
// among a few, or a secret. Exactly one of Boolean, Text, Select and Secret
// is set.
//
// Who asks is never part of the request: the engine resolves it from the
// calling client (the agent, module and function), and asks the trusted
// client that owns the call, showing the question where the calling span
// is rendered.
type PromptRequest struct {
	// Kind names what is asked, e.g. "llm-help" or "workspace-checkpoint".
	// Frontends may style by it.
	Kind string
	// Title is a (very) brief title, as plain text; may be empty.
	Title string
	// Message is the question, as Markdown.
	Message string

	Boolean *PromptBoolean
	Text    *PromptText
	Select  *PromptSelect
	Secret  *PromptSecret

	// Remember remembers the answer for the session, per owner, asking
	// module, message, answer kind (with a selection's choices) and Key:
	// the same question from the same module is answered once. It also
	// marks the calling function call as
	// depending on the answer, so its result is never reused for another
	// call (see FunctionCall.MarkPrompted).
	Remember bool
	// Key, with Remember, lets the owner's client remember the answer
	// beyond the session, under a key the engine namespaces by the asking
	// module's git source, so no module reads or plants another's answers.
	// Only modules loaded from git are identified well enough; others, and
	// secrets, are only remembered for the session.
	Key string
}

// Prompt is a question for the user, asked with Query.prompt; its fields ask
// for an answer of one kind.
type Prompt struct {
	// Message is the question, as Markdown.
	Message string
	// Key, if set, remembers answers beyond the session (see
	// PromptRequest.Key).
	Key string
	// Choices are the choices Prompt.choice offers, in order, added with
	// Prompt.withChoice.
	Choices []PromptOption
}

// PromptOption is one of the choices a Prompt offers.
type PromptOption struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	Recommended bool   `json:"recommended,omitempty"`
}

// WithChoice returns a copy of p offering one more choice, after checking it
// can be told apart from the others.
func (p *Prompt) WithChoice(opt PromptOption) (*Prompt, error) {
	if opt.ID == "" {
		return nil, errors.New("a choice needs an ID")
	}
	if opt.Label == "" {
		return nil, fmt.Errorf("choice %q needs a label", opt.ID)
	}
	for _, c := range p.Choices {
		if c.ID == opt.ID {
			return nil, fmt.Errorf("choice %q is already offered", opt.ID)
		}
		if opt.Recommended && c.Recommended {
			return nil, fmt.Errorf("choice %q is already recommended: only one choice may be", c.ID)
		}
	}
	cp := *p
	cp.Choices = append(append([]PromptOption(nil), p.Choices...), opt)
	return &cp, nil
}

// Question completes req, which sets the kind of answer wanted, into the
// whole question p asks: its message, and how its answer is remembered. It
// only defines the question; Query.prompt's fields ask it with Server.Prompt
// and wait for the answer.
func (p *Prompt) Question(req *PromptRequest) *PromptRequest {
	req.Kind = "prompt"
	req.Message = p.Message
	req.Remember = true
	req.Key = p.Key
	return req
}

// ChoiceQuestion is the question asking for one of p's choices (see
// Question), or an error when p offers fewer than two.
//
// The choice selected to begin with is the recommended one, else the first,
// which is not recommended for it: only a recommended choice answers when
// nobody can be asked.
func (p *Prompt) ChoiceQuestion(allowOther, allowNotes bool) (*PromptRequest, error) {
	if len(p.Choices) < 2 {
		return nil, fmt.Errorf("asking for a choice needs at least two choices, offered with Prompt.withChoice; %d are", len(p.Choices))
	}
	sel := &PromptSelect{
		Default:     p.Choices[0].ID,
		Recommended: p.Recommended(),
		AllowOther:  allowOther,
		AllowNotes:  allowNotes,
	}
	if sel.Recommended != "" {
		sel.Default = sel.Recommended
	}
	for _, c := range p.Choices {
		sel.Choices = append(sel.Choices, PromptChoice{ID: c.ID, Label: c.Label, Description: c.Description})
	}
	return p.Question(&PromptRequest{Select: sel}), nil
}

// Recommended is the ID of the choice recommended, or "" when none is.
func (p *Prompt) Recommended() string {
	for _, c := range p.Choices {
		if c.Recommended {
			return c.ID
		}
	}
	return ""
}

// PromptChoiceAnswer is the answer to Prompt.choice (PromptAnswer in the
// API): the choice made, or the user's own answer instead, and their notes.
type PromptChoiceAnswer struct {
	Choice string `field:"true" experimental:"Prompt APIs are likely to change." doc:"The ID of the choice made, or an empty string when the user answered in their own words (other)."`
	Other  string `field:"true" experimental:"Prompt APIs are likely to change." doc:"The user's answer in their own words, instead of a choice; an empty string when they made one."`
	Notes  string `field:"true" experimental:"Prompt APIs are likely to change." doc:"Notes the user attached to their answer; may be empty."`
}

func (PromptChoiceAnswer) Type() *ast.Type {
	return &ast.Type{
		NamedType: "PromptAnswer",
		NonNull:   true,
	}
}

func (PromptChoiceAnswer) TypeDescription() string {
	return "The user's answer to a question with choices."
}

var _ dagql.PersistedObject = PromptChoiceAnswer{}
var _ dagql.PersistedObjectDecoder = PromptChoiceAnswer{}

type persistedPromptChoiceAnswerPayload struct {
	Choice string `json:"choice,omitempty"`
	Other  string `json:"other,omitempty"`
	Notes  string `json:"notes,omitempty"`
}

func (a PromptChoiceAnswer) EncodePersistedObject(context.Context, *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	return encodePersistedObjectPayload(persistedPromptChoiceAnswerPayload(a))
}

func (PromptChoiceAnswer) DecodePersistedObject(_ context.Context, _ *dagql.PersistDecodeContext, payload json.RawMessage) (dagql.Typed, error) {
	var persisted persistedPromptChoiceAnswerPayload
	if err := json.Unmarshal(payload, &persisted); err != nil {
		return nil, fmt.Errorf("decode persisted prompt answer payload: %w", err)
	}
	return PromptChoiceAnswer(persisted), nil
}

func (*Prompt) Type() *ast.Type {
	return &ast.Type{
		NamedType: "Prompt",
		NonNull:   true,
	}
}

func (*Prompt) TypeDescription() string {
	return dagql.FormatDescription(
		`A question for the user, answered in the terminal of the client running the session.`,
		`Select the kind of answer wanted to ask it: each selection asks, unless the answer is remembered.`,
	)
}

var _ dagql.PersistedObject = (*Prompt)(nil)
var _ dagql.PersistedObjectDecoder = (*Prompt)(nil)

type persistedPromptPayload struct {
	Message string         `json:"message"`
	Key     string         `json:"key,omitempty"`
	Choices []PromptOption `json:"choices,omitempty"`
}

func (p *Prompt) EncodePersistedObject(ctx context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	if p == nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("encode persisted prompt: nil prompt")
	}
	return encodePersistedObjectPayload(persistedPromptPayload{Message: p.Message, Key: p.Key, Choices: p.Choices})
}

func (*Prompt) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (dagql.Typed, error) {
	var persisted persistedPromptPayload
	if err := json.Unmarshal(payload, &persisted); err != nil {
		return nil, fmt.Errorf("decode persisted prompt payload: %w", err)
	}
	return &Prompt{Message: persisted.Message, Key: persisted.Key, Choices: persisted.Choices}, nil
}

type PromptBoolean struct {
	// Default is the answer preselected for the user.
	Default bool
}

type PromptText struct {
	// Default is the text the input starts with.
	Default   string
	Multiline bool
}

type PromptSelect struct {
	Choices []PromptChoice
	// Default names the choice preselected for the user; required.
	Default string
	// Recommended names the choice the asker recommends, if any, which
	// frontends mark. It need not be Default, though it usually is.
	Recommended string
	// AllowOther lets the user answer with text of their own instead of a
	// choice (PromptAnswer.Other).
	AllowOther bool
	// AllowNotes lets the user attach notes to their answer
	// (PromptAnswer.Notes).
	AllowNotes bool
	// BoolFallback, if set, lets a client predating selections answer
	// yes/no instead: yes picks the first choice, no the second.
	BoolFallback *[2]string
}

type PromptChoice struct {
	ID    string
	Label string
	// Description says what choosing it means, as plain text; may be
	// empty.
	Description string
}

type PromptSecret struct {
	Multiline bool
}

// PromptAnswer is the answer to a PromptRequest, of the kind it asked for.
type PromptAnswer struct {
	Boolean bool
	Text    string
	// Choice is the ID of the choice made, or empty when a selection was
	// answered with Other.
	Choice string
	// Other is a selection's answer in the user's own words, if it allows
	// one; Notes, notes the user attached to it, if it allows them.
	Other  string
	Notes  string
	Secret []byte
}

// ErrPromptNotInteractive is returned (wrapped) by Server.Prompt when the
// owning client cannot ask the user: it has no terminal, or predates the
// kind of question asked.
var ErrPromptNotInteractive = errors.New("owning client cannot prompt (not interactive)")
