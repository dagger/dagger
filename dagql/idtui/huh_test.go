package idtui

import (
	"context"
	"io"
	"testing"

	"github.com/charmbracelet/huh"
	"github.com/stretchr/testify/require"
)

func TestStreamFrontendsHandleFormWithoutTTY(t *testing.T) {
	for name, fe := range map[string]Frontend{
		"plain":  NewPlain(io.Discard),
		"logs":   NewLogs(io.Discard),
		"dots":   NewDots(io.Discard),
		"silent": NewSilent(io.Discard, false),
	} {
		t.Run(name, func(t *testing.T) {
			prev := hasPromptTTY
			t.Cleanup(func() { hasPromptTTY = prev })

			// Without a terminal the form is refused before it runs.
			hasPromptTTY = func() bool { return false }
			err := fe.HandleForm(context.Background(), NewForm(huh.NewGroup(huh.NewConfirm().Title("Apply?"))))
			require.ErrorIs(t, err, ErrNonInteractive)

			// With one the form runs: a cancelled context ends it with its own error.
			hasPromptTTY = func() bool { return true }
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			err = fe.HandleForm(ctx, NewForm(huh.NewGroup(huh.NewConfirm().Title("Apply?"))))
			require.Error(t, err)
			require.NotErrorIs(t, err, ErrNonInteractive)
		})
	}
}
