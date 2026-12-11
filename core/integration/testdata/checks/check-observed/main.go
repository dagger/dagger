// A module whose checks read an observed directory in different ways and
// record each run of their bodies.
package main

import (
	"context"
	"crypto/rand"
	"strconv"
	"strings"

	"dagger/check-observed/internal/dagger"
)

type CheckObserved struct {
	Data *dagger.ObservedDirectory
}

func New(
	// +defaultPath="/input"
	data *dagger.Directory,
) *CheckObserved {
	return &CheckObserved{Data: data.Observed()}
}

// A check that returns nothing, whose exec reaches it only as a string
// +check
func (m *CheckObserved) Scalar(ctx context.Context) error {
	if _, err := m.exec("cat /src/read").Stdout(ctx); err != nil {
		return err
	}
	return record(ctx, "scalar")
}

// A check that reads the directory only through a function it calls, and has
// another input that can change while that function's stay the same
// +check
func (m *CheckObserved) Inner(
	ctx context.Context,
	// +defaultPath="/other"
	other *dagger.Directory,
) error {
	if _, err := dag.Reader().Read(ctx, m.Data); err != nil {
		return err
	}
	if _, err := other.File("value").Contents(ctx); err != nil {
		return err
	}
	return record(ctx, "inner")
}

// A check that passes although an exec of it failed
// +check
func (m *CheckObserved) Rescue(ctx context.Context) error {
	_, _ = m.exec("cat /src/read; exit 1").Sync(ctx)
	return record(ctx, "rescue")
}

func (m *CheckObserved) exec(script string) *dagger.Container {
	return dag.Container().
		From("alpine:3").
		WithMountedObservedDirectory("/src", m.Data).
		WithExec([]string{"sh", "-c", script})
}

// Runs counts the recorded runs of a check's body.
// +cache="never"
func (m *CheckObserved) Runs(ctx context.Context, name string) (int, error) {
	out, err := runLog().
		WithEnvVariable("NONCE", rand.Text()).
		WithExec([]string{"sh", "-c", "grep -cx '" + name + "' /runs/log || true"}).
		Stdout(ctx)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(out))
}

func runLog() *dagger.Container {
	return dag.Container().
		From("alpine:3").
		WithMountedCache("/runs", dag.CacheVolume("check-observed-runs-"+nonce))
}

// record appends name to the run log. Its exec is keyed by a fresh random
// value, so each call adds exactly one line.
func record(ctx context.Context, name string) error {
	_, err := runLog().
		WithEnvVariable("NONCE", rand.Text()).
		WithExec([]string{"sh", "-c", "echo '" + name + "' >> /runs/log"}).
		Sync(ctx)
	return err
}
