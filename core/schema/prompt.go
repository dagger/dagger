package schema

import (
	"context"
	"errors"
	"fmt"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/opencontainers/go-digest"
)

type promptSchema struct{}

var _ SchemaResolvers = &promptSchema{}

// promptVersion is the first engine version with the prompt API.
const promptVersion = "v1.0.0-beta.33"

// promptReuseVersion is the first engine version whose description of
// Query.prompt says that a function that asks is not reused, nor what it
// returns.
const promptReuseVersion = "v1.0.0-beta.34"

// promptExperimental marks every entry point of the prompt API, so codegen
// flags them all.
const promptExperimental = "Prompt APIs are likely to change."

func (s *promptSchema) Install(srv *dagql.Server) {
	view := AfterVersion(promptVersion)

	srv.InstallObject(dagql.NewClass[*core.Prompt](srv).View(view))
	srv.InstallObject(dagql.NewClass[core.PromptChoiceAnswer](srv).View(view))
	dagql.Fields[core.PromptChoiceAnswer]{}.Install(srv)

	dagql.Fields[*core.Query]{
		// Views before promptReuseVersion retain the original field description.
		dagql.Func("prompt", s.prompt).FollowsFromInputs().
			View(core.ViewIntersection{view, BeforeVersion(promptReuseVersion)}).
			Experimental(promptExperimental).
			Doc(`Ask the user a question.`,
				`Nothing is asked until an answer is selected from the returned Prompt, in the terminal of the client running the session, which shows who asks: the agent, module and function, as the engine knows them.`,
				`Answers are remembered for the session, per asking module, message and kind of answer (and, for a choice, the choices offered).`,
				`A module function that asks is never reused for another call. Calls on an object it returns are cached by the function call, though: a function returning an object built from an answer should declare a per-session (or never) cache policy, so another session gets its own.`).
			Args(
				dagql.Arg("message").Doc(`The question, as Markdown.`),
				dagql.Arg("key").Doc(
					`Remember answers beyond the session under this key, in the user's configuration (prompt-answers.json in Dagger's configuration directory, where they can be removed), for the asking module only. The user is told so when asked.`,
					`Only modules loaded from git are remembered so; secrets never are.`,
				),
			),

		dagql.Func("prompt", s.prompt).FollowsFromInputs().
			View(AfterVersion(promptReuseVersion)).
			Experimental(promptExperimental).
			Doc(`Ask the user a question.`,
				`Nothing is asked until an answer is selected from the returned Prompt, in the terminal of the client running the session, which shows who asks: the agent, module and function, as the engine knows them.`,
				`Answers are remembered for the session, per asking module, message and kind of answer (and, for a choice, the choices offered).`,
				`A module function that asks is never reused for another call, and neither is what it returns: calls on an object it returns are made again for each call of the function.`).
			Args(
				dagql.Arg("message").Doc(`The question, as Markdown.`),
				dagql.Arg("key").Doc(
					`Remember answers beyond the session under this key, in the user's configuration (prompt-answers.json in Dagger's configuration directory, where they can be removed), for the asking module only. The user is told so when asked.`,
					`Only modules loaded from git are remembered so; secrets never are.`,
				),
			),
	}.Install(srv)

	dagql.Fields[*core.Prompt]{
		dagql.NodeFunc("boolean", s.boolean).
			WithInput(dagql.PerCallInput).World(dagql.WorldUnverifiable).
			Experimental(promptExperimental).
			Doc(`Ask for a yes or no answer.`).
			Args(
				dagql.Arg("default").Doc(
					`The answer selected to begin with, and the answer when nobody can be asked (the client is not interactive).`,
				),
			),
		dagql.NodeFunc("string", s.string).
			WithInput(dagql.PerCallInput).World(dagql.WorldUnverifiable).
			Experimental(promptExperimental).
			Doc(`Ask for a text answer.`).
			Args(
				dagql.Arg("default").Doc(
					`The text the answer starts with, and the answer when nobody can be asked (the client is not interactive).`,
				),
				dagql.Arg("multiline").Doc(`Accept several lines.`),
			),
		dagql.NodeFunc("secret", s.secret).
			WithInput(dagql.PerCallInput).World(dagql.WorldUnverifiable).
			Experimental(promptExperimental).
			Doc(`Ask for a secret value, masking the user's input.`,
				`The answer is never remembered beyond the session. When nobody can be asked (the client is not interactive), this is an error.`).
			Args(
				dagql.Arg("multiline").Doc(`Accept several lines.`),
			),
		dagql.Func("withChoice", s.withChoice).FollowsFromInputs().
			Experimental(promptExperimental).
			Doc(`Offer one more choice to answer with, after those already offered.`,
				`The choices are only asked for by choice: the other kinds of answer take none.`).
			Args(
				dagql.Arg("id").Doc(`What identifies the choice in the answer; unique among the choices.`),
				dagql.Arg("label").Doc(`The choice, as shown to the user.`),
				dagql.Arg("description").Doc(`What choosing it means, shown beneath the label.`),
				dagql.Arg("recommended").Doc(
					`Recommend this choice, which is marked so and selected to begin with. At most one choice is recommended.`,
					`It is the answer when nobody can be asked (the client is not interactive).`,
				),
			),
		dagql.NodeFunc("choice", s.choice).
			WithInput(dagql.PerCallInput).World(dagql.WorldUnverifiable).
			Experimental(promptExperimental).
			Doc(`Ask for one of the choices offered with withChoice; at least two are needed.`,
				`The answers are remembered per set of choices: another set of choices is another question.`,
				`When nobody can be asked (the client is not interactive), the recommended choice is the answer; without one, this is an error.`).
			Args(
				dagql.Arg("allowOther").Doc(`Let the user answer in their own words instead of making a choice.`),
				dagql.Arg("allowNotes").Doc(`Let the user attach notes to their answer.`),
			),
	}.Install(srv)
}

type promptArgs struct {
	Message string
	Key     dagql.Optional[dagql.String]
}

func (s *promptSchema) prompt(ctx context.Context, parent *core.Query, args promptArgs) (*core.Prompt, error) {
	if args.Message == "" {
		return nil, errors.New("prompt requires a message")
	}
	p := &core.Prompt{Message: args.Message}
	if args.Key.Valid {
		p.Key = args.Key.Value.String()
	}
	return p, nil
}

// ask asks the user p, with the answer kind req carries, through the
// engine's prompt broker (see Server.Prompt).
func ask(ctx context.Context, p *core.Prompt, req *core.PromptRequest) (*core.PromptAnswer, error) {
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	return query.Prompt(ctx, p.Question(req))
}

// notAsked is the error for a secret prompt nobody could answer: a secret
// has no default to fall back to.
func notAsked(err error) error {
	if errors.Is(err, core.ErrPromptNotInteractive) {
		return fmt.Errorf("prompting for a secret needs an interactive client: %w", err)
	}
	return err
}

// noChoices refuses to ask p for an answer of another kind than a choice when
// it offers choices: they would go unasked.
func noChoices(p *core.Prompt, field string) error {
	if len(p.Choices) > 0 {
		return fmt.Errorf("this prompt offers choices, which Prompt.%s would not ask: ask for one with Prompt.choice", field)
	}
	return nil
}

type promptWithChoiceArgs struct {
	ID          string
	Label       string
	Description string `default:""`
	Recommended bool   `default:"false"`
}

func (s *promptSchema) withChoice(ctx context.Context, parent *core.Prompt, args promptWithChoiceArgs) (*core.Prompt, error) {
	return parent.WithChoice(core.PromptOption{
		ID:          args.ID,
		Label:       args.Label,
		Description: args.Description,
		Recommended: args.Recommended,
	})
}

type promptChoiceArgs struct {
	AllowOther bool `default:"false"`
	AllowNotes bool `default:"false"`
}

func (s *promptSchema) choice(ctx context.Context, parent dagql.ObjectResult[*core.Prompt], args promptChoiceArgs) (core.PromptChoiceAnswer, error) {
	req, err := parent.Self().ChoiceQuestion(args.AllowOther, args.AllowNotes)
	if err != nil {
		return core.PromptChoiceAnswer{}, err
	}
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return core.PromptChoiceAnswer{}, err
	}
	answer, err := query.Prompt(ctx, req)
	if err != nil {
		if errors.Is(err, core.ErrPromptNotInteractive) {
			// The recommended choice is the answer nobody gave, but never
			// the first by default: one must be recommended to be.
			if recommended := req.Select.Recommended; recommended != "" {
				return core.PromptChoiceAnswer{Choice: recommended}, nil
			}
			return core.PromptChoiceAnswer{}, fmt.Errorf("prompting for a choice needs an interactive client, or a recommended choice to answer with: %w", err)
		}
		return core.PromptChoiceAnswer{}, err
	}
	return core.PromptChoiceAnswer{Choice: answer.Choice, Other: answer.Other, Notes: answer.Notes}, nil
}

type promptBooleanArgs struct {
	Default bool `default:"false"`
}

func (s *promptSchema) boolean(ctx context.Context, parent dagql.ObjectResult[*core.Prompt], args promptBooleanArgs) (dagql.Boolean, error) {
	if err := noChoices(parent.Self(), "boolean"); err != nil {
		return false, err
	}
	answer, err := ask(ctx, parent.Self(), &core.PromptRequest{
		Boolean: &core.PromptBoolean{Default: args.Default},
	})
	if err != nil {
		if errors.Is(err, core.ErrPromptNotInteractive) {
			// A yes/no question always has an answer to fall back to: no,
			// unless the caller says otherwise.
			return dagql.NewBoolean(args.Default), nil
		}
		return false, err
	}
	return dagql.NewBoolean(answer.Boolean), nil
}

type promptStringArgs struct {
	Default   string `default:""`
	Multiline bool   `default:"false"`
}

func (s *promptSchema) string(ctx context.Context, parent dagql.ObjectResult[*core.Prompt], args promptStringArgs) (dagql.String, error) {
	if err := noChoices(parent.Self(), "string"); err != nil {
		return "", err
	}
	answer, err := ask(ctx, parent.Self(), &core.PromptRequest{
		Text: &core.PromptText{Default: args.Default, Multiline: args.Multiline},
	})
	if err != nil {
		if errors.Is(err, core.ErrPromptNotInteractive) {
			// Like a yes/no question, text always has an answer to fall
			// back to: the default, empty unless the caller says otherwise.
			return dagql.NewString(args.Default), nil
		}
		return "", err
	}
	return dagql.NewString(answer.Text), nil
}

type promptSecretArgs struct {
	Multiline bool `default:"false"`
}

// secret asks for a secret and mints it from the answer, held in the engine
// like a secret the owner approved reading from its host (see
// Query.secret): its plaintext is never asked of a client again, and its
// handle derives from the value, so nothing else shares its cache entries.
func (s *promptSchema) secret(ctx context.Context, parent dagql.ObjectResult[*core.Prompt], args promptSecretArgs) (inst dagql.ObjectResult[*core.Secret], _ error) {
	if err := noChoices(parent.Self(), "secret"); err != nil {
		return inst, err
	}
	answer, err := ask(ctx, parent.Self(), &core.PromptRequest{
		Secret: &core.PromptSecret{Multiline: args.Multiline},
	})
	if err != nil {
		return inst, notAsked(err)
	}
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return inst, err
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get dagql server: %w", err)
	}
	clientMetadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get client metadata from context: %w", err)
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get dagql cache: %w", err)
	}
	handle := core.SecretHandleFromPlaintext(query.SecretSalt(), answer.Secret)
	if handle == "" {
		return inst, fmt.Errorf("secret must have a session resource handle")
	}
	res, err := dagql.NewObjectResultForCurrentCall(ctx, srv, &core.Secret{Handle: handle})
	if err != nil {
		return inst, err
	}
	res, err = res.WithContentDigest(ctx, digest.Digest(handle))
	if err != nil {
		return inst, err
	}
	res, err = res.WithSessionResourceHandle(ctx, handle)
	if err != nil {
		return inst, err
	}
	held := &core.Secret{PlaintextVal: answer.Secret, PlaintextHeld: true}
	if err := cache.BindSessionResource(ctx, clientMetadata.SessionID, clientMetadata.ClientID, handle, held); err != nil {
		return inst, fmt.Errorf("failed to bind prompted secret: %w", err)
	}
	return res, nil
}
