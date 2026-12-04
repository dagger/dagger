package mac

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func runMachineFilesScript(t *testing.T, home, action, source, journal string) (string, error) {
	t.Helper()
	if _, err := os.Stat("/usr/bin/perl"); err != nil {
		t.Skip("/usr/bin/perl is unavailable")
	}
	cmd := exec.CommandContext(t.Context(), "/usr/bin/perl", "-e", machineFilesScript, "--", action, source, home, journal)
	cmd.Env = append(os.Environ(), "HOME="+home)
	output, err := cmd.CombinedOutput()
	return string(output), err
}

func writeGuestFile(t *testing.T, path, contents string, mode os.FileMode) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(contents), mode))
	require.NoError(t, os.Chmod(path, mode))
}

func requireGuestFile(t *testing.T, path, contents string, mode os.FileMode) {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, contents, string(data))
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, mode, info.Mode().Perm())
}

func TestMachineFilesSequentialOverlayAndRestore(t *testing.T) {
	home, state := t.TempDir(), t.TempDir()
	journal := filepath.Join(state, "journal")
	desktop := filepath.Join(home, "Desktop")
	require.NoError(t, os.Mkdir(desktop, 0700))
	original := filepath.Join(desktop, "existing.txt")
	writeGuestFile(t, original, "original", 0600)
	unrelated := filepath.Join(desktop, "unrelated.txt")
	writeGuestFile(t, unrelated, "keep", 0644)
	originalLink := filepath.Join(desktop, "original-link")
	require.NoError(t, os.Symlink("unrelated.txt", originalLink))

	first := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(first, "Desktop", "new"), 0755))
	writeGuestFile(t, filepath.Join(first, "Desktop", "existing.txt"), "first", 0640)
	writeGuestFile(t, filepath.Join(first, "Desktop", "original-link"), "replace symlink", 0600)
	writeGuestFile(t, filepath.Join(first, "Desktop", "new", "target"), "new", 0750)
	require.NoError(t, os.Symlink("target", filepath.Join(first, "Desktop", "new", "link")))
	output, err := runMachineFilesScript(t, home, "apply", first, journal)
	require.NoError(t, err, "%s", output)
	requireGuestFile(t, original, "first", 0640)
	requireGuestFile(t, originalLink, "replace symlink", 0600)
	requireGuestFile(t, unrelated, "keep", 0644)
	requireGuestFile(t, filepath.Join(desktop, "new", "target"), "new", 0750)
	link, err := os.Readlink(filepath.Join(desktop, "new", "link"))
	require.NoError(t, err)
	require.Equal(t, "target", link)
	info, err := os.Stat(desktop)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0700), info.Mode().Perm())

	second := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(second, "Desktop", "new"), 0755))
	writeGuestFile(t, filepath.Join(second, "Desktop", "existing.txt"), "second", 0644)
	writeGuestFile(t, filepath.Join(second, "Desktop", "new", "later"), "later", 0644)
	output, err = runMachineFilesScript(t, home, "apply", second, journal)
	require.NoError(t, err, "%s", output)
	requireGuestFile(t, original, "second", 0644)
	requireGuestFile(t, filepath.Join(desktop, "new", "later"), "later", 0644)

	for range 2 {
		output, err = runMachineFilesScript(t, home, "restore", "", journal)
		require.NoError(t, err, "%s", output)
		requireGuestFile(t, original, "original", 0600)
		requireGuestFile(t, unrelated, "keep", 0644)
		link, err := os.Readlink(originalLink)
		require.NoError(t, err)
		require.Equal(t, "unrelated.txt", link)
		require.NoDirExists(t, filepath.Join(desktop, "new"))
	}
}

func TestMachineFilesReservationRelease(t *testing.T) {
	for _, quarantine := range []bool{false, true} {
		name := "cancel restores an incomplete overlay"
		if quarantine {
			name = "changed rollback parent quarantines the lease"
		}
		t.Run(name, func(t *testing.T) {
			home, pool := t.TempDir(), t.TempDir()
			lease := filepath.Join(pool, "lease")
			id := "ABCD"
			for _, dir := range []string{"active", "workspaces"} {
				require.NoError(t, os.MkdirAll(filepath.Join(lease, dir), 0700))
				writeGuestFile(t, filepath.Join(lease, dir, id), "", 0600)
			}
			writeGuestFile(t, filepath.Join(lease, "ready"), "", 0600)
			workPrefix := filepath.Join(t.TempDir(), "work-")
			require.NoError(t, os.Mkdir(workPrefix+id, 0700))
			desktop := filepath.Join(home, "Desktop")
			require.NoError(t, os.Mkdir(desktop, 0700))
			original := filepath.Join(desktop, "a.txt")
			writeGuestFile(t, original, "original", 0600)
			writeGuestFile(t, filepath.Join(desktop, "z.txt"), "conflict", 0600)

			source := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(source, "Desktop", "z.txt"), 0700))
			writeGuestFile(t, filepath.Join(source, "Desktop", "a.txt"), "overlay", 0644)
			output, err := runMachineFilesScript(t, home, "apply", source, filepath.Join(lease, "machine-files"))
			require.Error(t, err)
			require.Contains(t, output, "destination is not a directory")
			requireGuestFile(t, original, "overlay", 0644)

			resetMarker := filepath.Join(pool, "reset")
			reset := "test \"$(cat " + quote(original) + ")\" = original && touch " + quote(resetMarker)
			if quarantine {
				require.NoError(t, os.Rename(desktop, desktop+".old"))
				other := t.TempDir()
				writeGuestFile(t, filepath.Join(other, "a.txt"), "untouched", 0600)
				require.NoError(t, os.Symlink(other, desktop))
			}
			release := exec.CommandContext(t.Context(), "/bin/sh", "-s", "--", pool, id, "", workPrefix)
			release.Stdin = strings.NewReader(reservationScript(reset, "true", cancelReservation))
			result, err := release.CombinedOutput()
			require.FileExists(t, filepath.Join(pool, "cancelled", id))
			require.NoFileExists(t, filepath.Join(lease, "ready"))
			if quarantine {
				var exit *exec.ExitError
				require.ErrorAs(t, err, &exit, "%s", result)
				require.Equal(t, sshPoolQuarantined, exit.ExitCode())
				require.Contains(t, string(result), "rollback parent changed")
				requireGuestFile(t, original, "untouched", 0600)
				require.NoFileExists(t, resetMarker)
				require.DirExists(t, workPrefix+id)
				require.DirExists(t, filepath.Join(lease, "machine-files"))
			} else {
				require.NoError(t, err, "%s", result)
				requireGuestFile(t, original, "original", 0600)
				require.FileExists(t, resetMarker)
				require.NoDirExists(t, workPrefix+id)
				require.NoDirExists(t, lease)
			}
		})
	}
}
