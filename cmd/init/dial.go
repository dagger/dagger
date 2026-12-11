//go:build linux

package main

import (
	"io"
	"net"
	"os"
	"time"

	"github.com/dagger/dagger/engine/distconsts"
)

// dialUnix connects to a unix socket, and copies stdin to the connection and
// the connection to stdout. The end of stdin closes the write direction of
// the connection. It returns when the connection has no more data to read:
// its exit is how the engine sees the end of the stdout.
func dialUnix(path string) error {
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := os.Stdout.Write([]byte{distconsts.InitDialUnixReady}); err != nil {
		return err
	}
	go func() {
		if _, err := io.Copy(conn, os.Stdin); err == nil {
			conn.CloseWrite()
		}
	}()
	_, err = io.Copy(os.Stdout, conn)
	return err
}

// probeUnix returns when the unix socket at path accepts a connection. The
// engine stops it when the health check ends.
func probeUnix(path string) {
	for {
		conn, err := net.Dial("unix", path)
		if err == nil {
			conn.Close()
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}
