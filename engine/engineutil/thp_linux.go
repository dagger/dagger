//go:build linux

package engineutil

import (
	"errors"

	"golang.org/x/sys/unix"
)

const prTHPDisableExceptAdvised = 1 << 1

// getTHPMode reads the engine's mode (PR_GET_THP_DISABLE).
func getTHPMode() (int, error) {
	return unix.PrctlRetInt(unix.PR_GET_THP_DISABLE, 0, 0, 0, 0)
}

// setTHPMode sets the engine's mode, as PR_GET_THP_DISABLE reads it.
func setTHPMode(mode int) error {
	switch mode {
	case 0:
		return unix.Prctl(unix.PR_SET_THP_DISABLE, 0, 0, 0, 0)
	case 1:
		return unix.Prctl(unix.PR_SET_THP_DISABLE, 1, 0, 0, 0)
	case 3:
		return unix.Prctl(unix.PR_SET_THP_DISABLE, 1, prTHPDisableExceptAdvised, 0, 0)
	}
	return errors.New("unknown transparent huge page mode")
}
