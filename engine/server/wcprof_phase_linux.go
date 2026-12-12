//go:build linux

package server

import "golang.org/x/sys/unix"

// timevalMicros returns tv in microseconds.
func timevalMicros(tv unix.Timeval) int64 { return tv.Sec*1_000_000 + tv.Usec }
