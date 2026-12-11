//go:build !unix

package mac

import (
	"errors"
	"os"
	"os/exec"
)

const terminalPTYAvailable = false

func startTerminalPTY(*exec.Cmd, *TerminalSize) (*os.File, error) {
	return nil, errors.New("terminal PTY is unavailable")
}
