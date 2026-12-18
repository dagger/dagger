//go:build unix

package mac

import (
	"os"
	"os/exec"

	"github.com/creack/pty"
)

const terminalPTYAvailable = true

func startTerminalPTY(cmd *exec.Cmd, size *TerminalSize) (*os.File, error) {
	return pty.StartWithSize(cmd, terminalWinsize(size))
}
