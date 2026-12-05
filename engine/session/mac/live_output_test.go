package mac

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWatchBuildbarnOutputBeforeCompletion(t *testing.T) {
	perl, err := exec.LookPath("perl")
	if err != nil {
		t.Skip("requires Perl")
	}
	dir := t.TempDir()
	cmd := exec.CommandContext(t.Context(), perl, "-e", watchOutputScript, "--", dir, "stdout")
	control, err := cmd.StdinPipe()
	require.NoError(t, err)
	t.Cleanup(func() { _ = control.Close() })
	output, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	defer func() {
		_ = control.Close()
		_ = cmd.Wait()
	}()

	lines := make(chan string, 2)
	go func() {
		scanner := bufio.NewScanner(output)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
		close(lines)
	}()
	job := filepath.Join(dir, "build", "1")
	require.NoError(t, os.MkdirAll(job, 0700))
	f, err := os.Create(filepath.Join(job, "stdout"))
	require.NoError(t, err)
	defer f.Close()
	for _, want := range []string{"first while executing", "second while executing"} {
		_, err := f.WriteString(want + "\n")
		require.NoError(t, err)
		select {
		case line := <-lines:
			require.Equal(t, want, line)
		case <-time.After(3 * time.Second):
			t.Fatal("Buildbarn output was not delivered while the writer was still open")
		}
	}
	require.NoError(t, control.Close())
}

func TestLiveOutputDoesNotOpenForSecretOrSharedLeases(t *testing.T) {
	require.True(t, allowsLiveOutput(&LeaseRequest{PrivateMachine: true}))
	require.False(t, allowsLiveOutput(&LeaseRequest{PrivateMachine: true, Secrets: map[string]string{"TOKEN": "secret"}}))
	require.False(t, allowsLiveOutput(&LeaseRequest{}))
}
