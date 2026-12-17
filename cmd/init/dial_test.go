//go:build linux

package main

import (
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestProbeUnixWaitsForTheSocket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "late.sock")
	go func() {
		time.Sleep(300 * time.Millisecond)
		l, err := net.Listen("unix", path)
		if err != nil {
			return
		}
		t.Cleanup(func() { l.Close() })
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()
	done := make(chan error, 1)
	go func() { done <- probeUnix(path) }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("probeUnix did not return when the socket appeared")
	}
}

func TestProbeUnixFailsAtOnceOnOtherErrors(t *testing.T) {
	// A path under a regular file gives ENOTDIR: probeUnix does not retry.
	file := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	done := make(chan error, 1)
	go func() { done <- probeUnix(filepath.Join(file, "x.sock")) }()
	select {
	case err := <-done:
		require.ErrorIs(t, err, syscall.ENOTDIR)
	case <-time.After(5 * time.Second):
		t.Fatal("probeUnix retried an error that is not ENOENT or ECONNREFUSED")
	}
}
