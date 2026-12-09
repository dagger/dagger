//go:build !linux

package server

import "golang.org/x/sys/unix"

// timevalMicros returns tv in microseconds. The fields of unix.Timeval are
// not int64 on every system.
func timevalMicros(tv unix.Timeval) int64 { return int64(tv.Sec)*1_000_000 + int64(tv.Usec) }
