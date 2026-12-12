package core

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Prompt.withChoice builds the set of choices Prompt.choice asks for, one
// choice at a time, refusing what would make two choices indistinguishable.
func TestPromptWithChoice(t *testing.T) {
	base := &Prompt{Message: "Which database?", Key: "db"}
	p, err := base.WithChoice(PromptOption{ID: "pg", Label: "Postgres", Description: "Relational."})
	require.NoError(t, err)
	p, err = p.WithChoice(PromptOption{ID: "sqlite", Label: "SQLite", Recommended: true})
	require.NoError(t, err)
	require.Empty(t, base.Choices, "each choice builds a new prompt")
	require.Equal(t, "sqlite", p.Recommended())

	for _, tc := range []struct {
		name string
		opt  PromptOption
		msg  string
	}{
		{"no ID", PromptOption{Label: "X"}, "needs an ID"},
		{"no label", PromptOption{ID: "x"}, "needs a label"},
		{"same ID", PromptOption{ID: "pg", Label: "Postgres again"}, `"pg" is already offered`},
		{"two recommended", PromptOption{ID: "x", Label: "X", Recommended: true}, `"sqlite" is already recommended`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := p.WithChoice(tc.opt)
			require.ErrorContains(t, err, tc.msg)
		})
	}
}

func TestPromptChoiceQuestion(t *testing.T) {
	one, err := (&Prompt{Message: "Which?"}).WithChoice(PromptOption{ID: "a", Label: "A"})
	require.NoError(t, err)
	_, err = one.ChoiceQuestion(false, false)
	require.ErrorContains(t, err, "at least two choices")

	two, err := one.WithChoice(PromptOption{ID: "b", Label: "B", Description: "the second"})
	require.NoError(t, err)
	req, err := two.ChoiceQuestion(true, false)
	require.NoError(t, err)
	require.Equal(t, &PromptRequest{
		Kind:    "prompt",
		Message: "Which?",
		Select: &PromptSelect{
			Choices:    []PromptChoice{{ID: "a", Label: "A"}, {ID: "b", Label: "B", Description: "the second"}},
			Default:    "a",
			AllowOther: true,
		},
		Remember: true,
	}, req, "without a recommendation, the first is selected to begin with, but recommended for nothing")

	rec, err := one.WithChoice(PromptOption{ID: "b", Label: "B", Recommended: true})
	require.NoError(t, err)
	req, err = rec.ChoiceQuestion(false, true)
	require.NoError(t, err)
	require.Equal(t, "b", req.Select.Default, "the recommended choice is selected to begin with")
	require.Equal(t, "b", req.Select.Recommended)
	require.True(t, req.Select.AllowNotes)
}
