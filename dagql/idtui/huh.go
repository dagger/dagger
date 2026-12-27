package idtui

import (
	"context"
	"os"
	"runtime"

	"github.com/charmbracelet/huh"
	"golang.org/x/term"
)

func NewForm(groups ...*huh.Group) *huh.Form {
	return huh.NewForm(groups...)
}

// hasPromptTTY reports whether a form can read keys: stdin is a terminal, or
// there is a controlling one to open, as huh does when stdin is not.
var hasPromptTTY = func() bool {
	if term.IsTerminal(int(os.Stdin.Fd())) {
		return true
	}
	name, flag := "/dev/tty", os.O_RDONLY
	if runtime.GOOS == "windows" {
		name, flag = "CONIN$", os.O_RDWR
	}
	tty, err := os.OpenFile(name, flag, 0)
	if err != nil {
		return false
	}
	_ = tty.Close()
	return true
}

// runStreamForm runs form on the terminal for the frontends that stream, or
// fails with ErrNonInteractive when there is no terminal to prompt on.
func runStreamForm(ctx context.Context, form *huh.Form) error {
	if !hasPromptTTY() {
		return ErrNonInteractive
	}
	return form.WithTheme(huh.ThemeBase16()).RunWithContext(ctx)
}
