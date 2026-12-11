//go:build !darwin

package mac

import (
	"context"
	"errors"
)

func RunSharedMacWorkerGate(context.Context, string, string) error {
	return errors.New("the Mac worker gate requires macOS")
}
