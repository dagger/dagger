// A module that reads an observed directory in an exec of its own.
package main

import (
	"context"

	"dagger/reader/internal/dagger"
)

type Reader struct{}

// Read returns the contents of the file named read in src.
func (m *Reader) Read(ctx context.Context, src *dagger.ObservedDirectory) (string, error) {
	return dag.Container().
		From("alpine:3").
		WithMountedObservedDirectory("/src", src).
		WithExec([]string{"cat", "/src/read"}).
		Stdout(ctx)
}
