package daggercmd

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"syscall"

	"github.com/creack/pty"
)

func withHostTerminal(ctx context.Context, cmd *exec.Cmd) error {
	if !terminalMu.TryLock() {
		return errors.New("the terminal is in use")
	}
	defer terminalMu.Unlock()

	// The TUI keeps its stdin reader while suspended. Relay its raw input to
	// the child PTY, which controls line editing and password echo.
	return Frontend.Background(&terminalSession{
		fn: func(stdin io.Reader, _, _ io.Writer) error {
			size, _ := pty.GetsizeFull(os.Stderr)
			return runHostTerminal(ctx, cmd, stdin, os.Stderr, size)
		},
	}, true)
}

func runHostTerminal(ctx context.Context, cmd *exec.Cmd, stdin io.Reader, stderr io.Writer, size *pty.Winsize) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	master, err := pty.StartWithSize(cmd, size)
	if err != nil {
		return err
	}
	defer master.Close()

	// Background closes the input pipe when this function returns.
	go func() { _, _ = io.Copy(master, stdin) }()
	_, outputErr := io.Copy(stderr, master)
	if errors.Is(outputErr, syscall.EIO) {
		// The PTY returns EIO when its last slave descriptor closes.
		outputErr = nil
	}
	if outputErr != nil {
		_ = cmd.Process.Kill()
	}
	return errors.Join(outputErr, cmd.Wait())
}
