//go:build linux

package core

import (
	"os"

	"golang.org/x/sys/unix"
)

// openSelectionPath opens name in root as an O_PATH descriptor. It does not
// follow a final link.
func openSelectionPath(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, unix.O_PATH|unix.O_NOFOLLOW, 0)
}
