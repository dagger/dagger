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
	t.Run("private", func(t *testing.T) { testWatchBuildbarnOutput(t, perl, false) })
	t.Run("shared", func(t *testing.T) { testWatchBuildbarnOutput(t, perl, true) })
}

func testWatchBuildbarnOutput(t *testing.T, perl string, shared bool) {
	dir := t.TempDir()
	mode := ""
	if shared {
		mode = "1"
	}
	cmd := exec.CommandContext(t.Context(), perl, "-e", watchOutputScript, "--", dir, "stdout", mode)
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
	if shared {
		neighbor := filepath.Join(dir, "build", "other")
		require.NoError(t, os.MkdirAll(neighbor, 0700))
		require.NoError(t, os.WriteFile(filepath.Join(neighbor, "stdout"), []byte("other action\n"), 0600))
		job = t.TempDir()
		require.NoError(t, os.Symlink(job, filepath.Join(dir, "live")))
	}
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

func TestWatchMacCPURejectsNonSampleData(t *testing.T) {
	perl, err := exec.LookPath("perl")
	if err != nil {
		t.Skip("requires Perl")
	}
	dir := t.TempDir()
	const cpu = `{"time_unix_nano":1000000,"user_us":20,"system_us":10}`
	const cpuAndRSS = `{"time_unix_nano":2000000,"user_us":40,"system_us":20,"rss_bytes":33554432}`
	const invalid = `{"time_unix_nano":3000000,"user_us":60,"system_us":30,"rss_bytes":"unrelated data"}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "command-cpu"), []byte(cpu+"\n"+cpuAndRSS+"\n"+invalid+"\n"), 0600))
	cmd := exec.CommandContext(t.Context(), perl, "-e", watchOutputScript, "--", dir, "cpu", "")
	control, err := cmd.StdinPipe()
	require.NoError(t, err)
	defer control.Close()
	output, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	defer func() {
		_ = control.Close()
		_ = cmd.Wait()
	}()
	lines := make(chan string, 4)
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(output)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
	}()
	select {
	case line := <-lines:
		require.Regexp(t, `^\{"clock_unix_nano":[1-9][0-9]+\}$`, line)
	case <-time.After(3 * time.Second):
		t.Fatal("Mac VM clock was not delivered")
	}
	for _, want := range []string{cpu, cpuAndRSS} {
		select {
		case line := <-lines:
			require.Equal(t, want, line)
		case <-time.After(3 * time.Second):
			t.Fatal("Mac usage sample was not delivered")
		}
	}
	require.NoError(t, control.Close())
	for line := range lines {
		t.Errorf("unexpected line from CPU stream %q", line)
	}
}
