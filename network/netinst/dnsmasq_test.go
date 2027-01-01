package netinst

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The script exits without writing a pidfile the first attempt, as a dnsmasq
// that fails to bind its port would, and a supervisor retries it until it
// becomes ready.
func TestSuperviseDnsmasqRetriesInitialStart(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pidfile")
	attempts := filepath.Join(dir, "attempts")
	script := filepath.Join(dir, "dnsmasq.sh")
	require.NoError(t, os.WriteFile(script, []byte(`#!/bin/sh
n=0
if [ -f "`+attempts+`" ]; then n=$(cat "`+attempts+`"); fi
n=$((n + 1))
echo "$n" > "`+attempts+`"
if [ "$n" -lt 2 ]; then exit 1; fi
echo $$ > "`+pidFile+`"
trap 'exit 0' TERM INT
while true; do sleep 1; done
`), 0o755))

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, superviseDnsmasq(ctx, script, nil, pidFile))
	got, err := os.ReadFile(attempts)
	require.NoError(t, err)
	require.Equal(t, "2", strings.TrimSpace(string(got)))
}

// A dnsmasq that exits after it was serving is started again, so the engine's
// resolver recovers without the engine being recreated.
func TestSuperviseDnsmasqRestartsAfterExit(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pidfile")
	script := filepath.Join(dir, "dnsmasq.sh")
	require.NoError(t, os.WriteFile(script, []byte(`#!/bin/sh
echo $$ > "`+pidFile+`"
trap 'exit 0' TERM INT
while true; do sleep 1; done
`), 0o755))

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, superviseDnsmasq(ctx, script, nil, pidFile))

	readPID := func() int {
		data, err := os.ReadFile(pidFile)
		require.NoError(t, err)
		pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
		require.NoError(t, err)
		return pid
	}
	first := readPID()
	proc, err := os.FindProcess(first)
	require.NoError(t, err)
	require.NoError(t, proc.Kill())

	require.Eventually(t, func() bool {
		data, err := os.ReadFile(pidFile)
		if err != nil {
			return false
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
		return err == nil && pid != first
	}, 5*time.Second, 20*time.Millisecond)
}

// A start that never becomes ready is retried a bounded number of times and
// then reported, rather than blocking engine startup forever.
func TestSuperviseDnsmasqFailsWhenNeverReady(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "dnsmasq.sh")
	require.NoError(t, os.WriteFile(script, []byte(`#!/bin/sh
exit 1
`), 0o755))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	err := superviseDnsmasq(ctx, script, nil, filepath.Join(dir, "pidfile"))
	require.ErrorContains(t, err, "dnsmasq exited before becoming ready")
}

// Stopping the engine cancels the supervisor's context, which kills the
// dnsmasq it started instead of restarting it.
func TestSuperviseDnsmasqStopsOnCancel(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pidfile")
	script := filepath.Join(dir, "dnsmasq.sh")
	require.NoError(t, os.WriteFile(script, []byte(`#!/bin/sh
echo $$ > "`+pidFile+`"
trap 'exit 0' TERM INT
while true; do sleep 1; done
`), 0o755))

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, superviseDnsmasq(ctx, script, nil, pidFile))
	data, err := os.ReadFile(pidFile)
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	require.NoError(t, err)
	proc, err := os.FindProcess(pid)
	require.NoError(t, err)

	cancel()
	require.Eventually(t, func() bool {
		return proc.Signal(syscall.Signal(0)) != nil
	}, 5*time.Second, 20*time.Millisecond, "dnsmasq still running after cancel")
}

func TestWriteDnsmasqConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dnsmasq.conf")
	require.NoError(t, writeDnsmasqConfig(path, dnsmasqConfig{
		Domain:             "dagger.local",
		NetworkInterface:   "dagger0",
		PidFile:            "/run/dnsmasq.pid",
		AddnHostsFile:      "/hosts",
		UpstreamResolvFile: "/resolv.conf",
	}))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	conf := string(data)
	require.Contains(t, conf, "\nstrict-order\nlocal=/dagger.local/\n")
	require.Contains(t, conf, "resolv-file=/resolv.conf\n")
}
