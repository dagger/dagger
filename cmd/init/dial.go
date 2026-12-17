//go:build linux

package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"syscall"
	"time"

	"github.com/dagger/dagger/engine/distconsts"
)

// dialUnix connects to a unix socket, and copies stdin to the connection and
// the connection to stdout. The end of stdin closes the write direction of
// the connection. A zero-length frame ends stdout while stdin stays open.
func dialUnix(path string) error {
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := os.Stdout.Write([]byte{distconsts.InitDialUnixReady}); err != nil {
		return err
	}
	sent := make(chan error, 1)
	go func() {
		_, err := io.Copy(conn, os.Stdin)
		if err == nil {
			err = conn.CloseWrite()
		}
		if err != nil {
			conn.Close()
		}
		sent <- err
	}()

	buf := make([]byte, 4+32*1024)
	for {
		n, err := conn.Read(buf[4:])
		if n > 0 {
			binary.BigEndian.PutUint32(buf, uint32(n))
			if _, writeErr := os.Stdout.Write(buf[:4+n]); writeErr != nil {
				return writeErr
			}
		}
		if errors.Is(err, io.EOF) {
			if _, err := os.Stdout.Write([]byte{0, 0, 0, 0}); err != nil {
				return err
			}
			return <-sent
		}
		if err != nil {
			return err
		}
	}
}

// probeUnix returns nil when the unix socket at path accepts a connection.
// It retries while the socket does not exist or refuses connections, and
// writes the error to stderr at most every 10 seconds. It returns any other
// error at once. The engine stops it when the health check ends.
func probeUnix(path string) error {
	var lastWarned time.Time
	for {
		conn, err := net.Dial("unix", path)
		if err == nil {
			conn.Close()
			return nil
		}
		if !errors.Is(err, syscall.ENOENT) && !errors.Is(err, syscall.ECONNREFUSED) {
			return err
		}
		if time.Since(lastWarned) >= 10*time.Second {
			fmt.Fprintf(os.Stderr, "unix socket not ready: %v\n", err)
			lastWarned = time.Now()
		}
		time.Sleep(100 * time.Millisecond)
	}
}
