package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"dagger/engine-tests/internal/dagger"
)

// macosPackages are the packages that MacosBuild compiles for macOS.
var macosPackages = []string{"./core/schema", "./engine/server"}

// core/schema and engine/server compile for macOS (arm64, without cgo), so
// that a program on macOS can import them. Linux-specific code in them, or in
// a package that they import, goes in a _linux.go file, with a stub for other
// systems. Test files are not compiled.
// +check
func (t *EngineTests) MacosBuild(ctx context.Context) error {
	env, err := t.GoEnv(ctx, nil, false)
	if err != nil {
		return err
	}
	// Build the Go environment first: only a failure of the macOS build gets
	// the message about Linux-specific code.
	env, err = env.Sync(ctx)
	if err != nil {
		return err
	}
	_, err = env.
		WithEnvVariable("GOOS", "darwin").
		WithEnvVariable("GOARCH", "arm64").
		WithExec(append([]string{"go", "build"}, macosPackages...)).
		Sync(ctx)
	var execErr *dagger.ExecError
	if errors.As(err, &execErr) {
		return fmt.Errorf("%v must compile for darwin/arm64: put Linux-specific code in a _linux.go file, with a stub for other systems\n%s",
			macosPackages, strings.TrimSpace(execErr.Stderr))
	}
	return err
}
