//go:build unix

package macexec

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSharedMacWorkspaceStopsCommandGroup(t *testing.T) {
	perl, err := exec.LookPath("perl")
	if err != nil {
		t.Skip("Perl is required to test Mac action supervision")
	}
	script, err := filepath.Abs("workspace.pl")
	require.NoError(t, err)
	const run = `
		require shift @ARGV;
		my ($status) = run_shared_command(undef, undef, undef, "", @ARGV);
		exit($status & 127 ? 128 + ($status & 127) : $status >> 8);
	`
	for _, tc := range []struct {
		name, exit string
	}{
		{name: "success", exit: "0"},
		{name: "command error", exit: "7"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "daemon-wrote-file")
			cmd := exec.CommandContext(t.Context(), perl, "-e", run, script, "/bin/sh", "-c", `
				( /bin/sleep 1; /usr/bin/touch "$1" ) </dev/null >/dev/null 2>&1 &
				exit "$2"
			`, "shared-test", marker, tc.exit)
			out, err := cmd.CombinedOutput()
			if tc.exit == "0" {
				require.NoError(t, err, string(out))
			} else {
				var exit *exec.ExitError
				require.True(t, errors.As(err, &exit), string(out))
				require.Equal(t, 7, exit.ExitCode(), string(out))
			}
			time.Sleep(1100 * time.Millisecond)
			require.NoFileExists(t, marker)
		})
	}
	t.Run("launcher cancellation", func(t *testing.T) {
		dir := t.TempDir()
		started := filepath.Join(dir, "started")
		marker := filepath.Join(dir, "finished")
		cmd := exec.CommandContext(t.Context(), perl, "-e", run, script, "/bin/sh", "-c", `
			/usr/bin/touch "$1"
			/bin/sleep 1
			/usr/bin/touch "$2"
		`, "shared-test", started, marker)
		require.NoError(t, cmd.Start())
		defer func() {
			if cmd.ProcessState == nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
		}()
		require.Eventually(t, func() bool {
			_, err := os.Stat(started)
			return err == nil
		}, 3*time.Second, 10*time.Millisecond)
		require.NoError(t, cmd.Process.Kill())
		require.Error(t, cmd.Wait())
		time.Sleep(1100 * time.Millisecond)
		require.NoFileExists(t, marker)
	})
}
