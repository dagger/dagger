//go:build linux

package main

import (
	"fmt"
	"io"
	"net"
	"os"

	"github.com/dagger/dagger/engine/distconsts"
)

// dialUnix connects to a unix socket, and copies stdin to the connection and
// the connection to stdout. The end of each side closes the write direction
// of the other. It returns when both directions are done.
func dialUnix(path string) error {
	conn, err := net.Dial("unix", path)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := os.Stdout.Write([]byte{distconsts.InitDialUnixReady}); err != nil {
		return err
	}
	errs := make(chan error, 2)
	go func() {
		_, err := io.Copy(conn, os.Stdin)
		if err == nil {
			err = conn.(*net.UnixConn).CloseWrite()
		}
		errs <- err
	}()
	go func() {
		_, err := io.Copy(os.Stdout, conn)
		if err == nil {
			err = os.Stdout.Close()
		}
		errs <- err
	}()
	for range 2 {
		if err := <-errs; err != nil {
			return fmt.Errorf("unix socket %s: %w", path, err)
		}
	}
	return nil
}
