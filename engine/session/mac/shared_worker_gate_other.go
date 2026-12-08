//go:build !darwin

package mac

import (
	"context"
	"errors"
	"io"
)

func RunSharedMacWorkerGate(context.Context, string, string) error {
	return errors.New("the Mac worker gate requires macOS")
}

func InvokeSharedMacWorkerGate(context.Context, string, string, io.Writer) error {
	return errors.New("the Mac worker gate requires macOS")
}
