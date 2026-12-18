package mac

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestMacNestedSessionTokenRedactionAcrossWrites(t *testing.T) {
	var output bytes.Buffer
	redact := NewSessionTokenWriter(&output, "nested-session-token")
	for _, chunk := range []string{
		"before nested-ses", "sion-token middle nested-session-token n", "ot after nested",
	} {
		n, err := io.WriteString(redact, chunk)
		require.NoError(t, err)
		require.Equal(t, len(chunk), n)
	}
	require.NoError(t, redact.Close())
	require.Equal(t, "before *** middle *** not after nested", output.String())
}

func TestMacNestedRelayRunsWithoutSudo(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("requires the macOS guest runtime layout")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	dir := "/private/tmp/dagger-mac-" + rand.Text()
	require.NoError(t, os.Mkdir(dir, 0700))
	defer os.RemoveAll(dir)
	cmd := exec.CommandContext(ctx, "/usr/bin/perl", "-e", serviceRelayScript, "--", "start", dir, "--nested")
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	control, err := cmd.StdinPipe()
	require.NoError(t, err)
	var logs bytes.Buffer
	cmd.Stderr = &logs
	require.NoError(t, cmd.Start())
	defer func() {
		cancel()
		_ = cmd.Wait()
	}()
	scanner := bufio.NewScanner(stdout)
	require.True(t, scanner.Scan())
	port, ok := strings.CutPrefix(scanner.Text(), "READY ")
	require.True(t, ok)
	number, err := strconv.Atoi(port)
	require.NoError(t, err)
	require.Positive(t, number)

	dialer := &net.Dialer{}
	guest, err := dialer.DialContext(ctx, "tcp4", net.JoinHostPort("127.0.0.1", port))
	require.NoError(t, err)
	defer guest.Close()
	require.NoError(t, guest.SetDeadline(time.Now().Add(3*time.Second)))
	require.True(t, scanner.Scan())
	socketID, ok := strings.CutPrefix(scanner.Text(), "0 ")
	require.True(t, ok)
	require.Len(t, socketID, 16)
	bridge, err := dialer.DialContext(ctx, "unix", filepath.Join(dir, "service"))
	require.NoError(t, err)
	defer bridge.Close()
	require.NoError(t, bridge.SetDeadline(time.Now().Add(3*time.Second)))
	_, err = io.WriteString(bridge, socketID)
	require.NoError(t, err)
	_, err = io.WriteString(guest, "ping")
	require.NoError(t, err)
	buf := make([]byte, 4)
	_, err = io.ReadFull(bridge, buf)
	require.NoError(t, err)
	require.Equal(t, "ping", string(buf))
	_, err = io.WriteString(bridge, "pong")
	require.NoError(t, err)
	_, err = io.ReadFull(guest, buf)
	require.NoError(t, err)
	require.Equal(t, "pong", string(buf))
	require.NoError(t, control.Close())
	require.False(t, scanner.Scan())
	err = cmd.Wait()
	require.NoError(t, err, "%s", logs.Bytes())
	_, err = os.Stat(filepath.Join(dir, "service"))
	require.ErrorIs(t, err, os.ErrNotExist)
}
