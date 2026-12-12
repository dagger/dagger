//go:build linux

package main

import (
	"errors"
	"io"
	"net"
	"os"
	"syscall"
	"time"

	"github.com/dagger/dagger/engine/distconsts"
)

// dialUnixTimeout is how long dialUnix waits for the socket to exist and
// accept connections. A service is ready before its daemon creates its
// socket: only its ports are checked.
const dialUnixTimeout = 30 * time.Second

// dialUnix connects to a unix socket, and copies stdin to the connection and
// the connection to stdout. The end of stdin closes the write direction of
// the connection. It returns when the connection has no more data to read:
// its exit is how the engine sees the end of the stdout.
func dialUnix(path string) error {
	conn, err := dialUnixRetry(path)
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

func dialUnixRetry(path string) (*net.UnixConn, error) {
	deadline := time.Now().Add(dialUnixTimeout)
	for {
		conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
		if err == nil {
			return conn, nil
		}
		if time.Now().After(deadline) ||
			!(errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED)) {
			return nil, err
		}
		time.Sleep(100 * time.Millisecond)
	}
}
