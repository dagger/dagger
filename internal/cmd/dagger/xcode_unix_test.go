//go:build unix

package daggercmd

import (
	"context"
	"fmt"
	"io"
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

func TestConfirmXcodeLicenseWithTUI(t *testing.T) {
	const helperEnv = "TEST_DAGGER_XCODE_CONFIRMATION"
	const version = "26.2.0"
	if choice := os.Getenv(helperEnv); choice != "" {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		fe := idtui.NewWithDB(os.Stderr, dagui.NewDB())
		Frontend = fe
		err := fe.Run(ctx, dagui.FrontendOpts{}, func(ctx context.Context) (cleanups.CleanupF, error) {
			terminalMu.Lock()
			accepted, busyErr := confirmXcodeLicense(ctx, version)
			terminalMu.Unlock()
			if accepted || busyErr == nil || busyErr.Error() != "the terminal is in use" {
				return fe.Close, fmt.Errorf("unexpected confirmation for a busy terminal: %t, %v", accepted, busyErr)
			}

			accepted, err := confirmXcodeLicense(ctx, version)
			if err == nil && accepted != (choice == "accept") {
				err = fmt.Errorf("unexpected confirmation for %s: %t", choice, accepted)
			}
			return fe.Close, err
		})
		require.NoError(t, err)
		return
	}

	for _, choice := range []struct {
		name  string
		input string
	}{
		{"default", "\r"},
		{"accept", "y"},
	} {
		t.Run(choice.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestConfirmXcodeLicenseWithTUI$")
			cmd.Env = append(cmd.Environ(), helperEnv+"="+choice.name, "DAGGER_TUI_CONSOLE=")
			master, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 24, Cols: 80})
			require.NoError(t, err)
			defer master.Close()

			var output strings.Builder
			var wroteChoice bool
			buf := make([]byte, 4096)
			for {
				n, readErr := master.Read(buf)
				output.Write(buf[:n])
				if !wroteChoice && strings.Contains(output.String(), "Decline") {
					_, err := master.WriteString(choice.input)
					require.NoError(t, err)
					wroteChoice = true
				}
				if readErr != nil {
					if readErr != io.EOF {
						require.ErrorIs(t, readErr, syscall.EIO)
					}
					break
				}
			}
			require.NoError(t, cmd.Wait(), output.String())
			require.Contains(t, output.String(), "Accept the Xcode "+version+" license?")
			require.Contains(t, output.String(), "https://www.apple.com/legal/sla/docs/xcode.pdf")
			require.Contains(t, output.String(), "Dagger records your acceptance in its virtual machines.")
			require.Contains(t, output.String(), "Xcode "+version+" with the hammer icon")
			require.Contains(t, output.String(), "Select View Details")
			require.Contains(t, output.String(), "Save the .xip file in Downloads")
			require.Contains(t, output.String(), "Leave the file unopened")
		})
	}
}
