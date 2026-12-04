package mac

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCuaWorkerVerifiesCachedAndTransferredFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the installer requires sh")
	}
	if _, err := exec.LookPath("shasum"); err != nil {
		t.Skip("the installer requires shasum")
	}
	const contents = "test worker executable"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(contents)))
	log := filepath.Join(t.TempDir(), "downloads")
	// Substitute test digests and a local source, while exercising the real
	// installer and letting it define which files are required.
	stubCommands := `uname() { printf '%s\n' arm64; }
curl() {
  for output do :; done
  printf '%s' ` + quote(contents) + ` > "$output"
  printf '%s\n' "${output##*/}" >> ` + quote(log) + `
}
`
	installer := stubCommands + regexp.MustCompile(`[0-9a-f]{64}`).ReplaceAllString(installWorker, digest)
	binaries := regexp.MustCompile(`(?m)^install_binary (\S+) `).FindAllStringSubmatch(installer, -1)
	require.NotEmpty(t, binaries)
	cache := t.TempDir()

	populate := func() string {
		t.Helper()
		stage := ""
		if runtime.GOOS == "darwin" {
			stage = t.TempDir() // The Cua host uses Darwin cp -c for APFS clones.
		}
		_, err := run(t.Context(), strings.NewReader(installer), "/bin/sh", "-s", "--", cache, "", stage)
		require.NoError(t, err)
		if stage == "" {
			return cache
		}
		return stage
	}
	populate()
	stage := populate()
	downloads, err := os.ReadFile(log)
	require.NoError(t, err)
	require.Equal(t, len(binaries), strings.Count(string(downloads), "\n"))

	guest := t.TempDir()
	_, err = run(t.Context(), strings.NewReader(installer), "/bin/sh", "-s", "--", guest, stage)
	require.NoError(t, err)
	for _, binary := range binaries {
		path := filepath.Join(guest, binary[1])
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, contents, string(got))
		info, err := os.Stat(path)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0700), info.Mode().Perm())
	}

	name := binaries[0][1]
	require.NoError(t, os.WriteFile(filepath.Join(stage, name), []byte("changed"), 0600))
	freshGuest := t.TempDir()
	_, err = run(t.Context(), strings.NewReader(installer), "/bin/sh", "-s", "--", freshGuest, stage)
	require.ErrorContains(t, err, "SHA-256 verification failed for "+name)
	require.NoFileExists(t, filepath.Join(freshGuest, name))
	after, err := os.ReadFile(log)
	require.NoError(t, err)
	require.Equal(t, downloads, after)
}
