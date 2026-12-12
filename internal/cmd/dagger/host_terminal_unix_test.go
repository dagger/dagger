//go:build unix

package daggercmd

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/dagql/idtui"
	"github.com/dagger/dagger/util/cleanups"
	"github.com/stretchr/testify/require"
)

func TestHostTerminalWithTUI(t *testing.T) {
	const helperEnv = "TEST_DAGGER_HOST_TERMINAL"
	const password = "host-terminal-test-password"
	if os.Getenv(helperEnv) == "1" {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		fe := idtui.NewWithDB(os.Stderr, dagui.NewDB())
		Frontend = fe
		err := fe.Run(ctx, dagui.FrontendOpts{}, func(ctx context.Context) (cleanups.CleanupF, error) {
			terminalMu.Lock()
			busyErr := withHostTerminal(ctx, nil)
			terminalMu.Unlock()
			if busyErr == nil || busyErr.Error() != "the terminal is in use" {
				return fe.Close, fmt.Errorf("unexpected error for a busy terminal: %v", busyErr)
			}

			cmd := exec.CommandContext(ctx, "/bin/sh", "-ec", `
				test -t 0
				test -t 1
				test -t 2
				stty -echo < /dev/tty
				echo 'Host terminal password:'
				IFS= read -r answer < /dev/tty
				test "$answer" = "$1"
			`, "sh", password)
			return fe.Close, withHostTerminal(ctx, cmd)
		})
		require.NoError(t, err)
		return
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHostTerminalWithTUI$")
	cmd.Env = append(cmd.Environ(), helperEnv+"=1", "DAGGER_TUI_CONSOLE=")
	master, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 24, Cols: 80})
	require.NoError(t, err)
	defer master.Close()

	var output strings.Builder
	var writeErr error
	scanner := bufio.NewScanner(master)
	for scanner.Scan() {
		line := scanner.Text()
		output.WriteString(line + "\n")
		if strings.Contains(line, "Host terminal password:") {
			_, writeErr = master.WriteString(password + "\r")
		}
	}
	require.NoError(t, cmd.Wait(), output.String())
	require.NoError(t, writeErr)
	if err := scanner.Err(); err != nil {
		require.ErrorIs(t, err, syscall.EIO)
	}
	require.Contains(t, output.String(), "Host terminal password:")
	require.NotContains(t, output.String(), password)
}
