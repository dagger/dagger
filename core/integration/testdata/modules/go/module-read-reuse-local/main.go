package main

import (
	"context"
	"crypto/rand"
	"strings"

	"dagger/probe/internal/dagger"
)

// Probe is a module that is loaded from a directory of the client, and has no
// dependency, which a directory outside the module's repository cannot have.
// Its functions return a random value, so two calls return the same one only
// when the second was answered without running the function.
type Probe struct{}

// Builder returns an object that is given a workspace, and keeps it.
func (m *Probe) Builder() *Builder {
	return &Builder{}
}

// Builder keeps the workspace it is given.
type Builder struct {
	// Ws is the workspace the builder keeps.
	Ws *dagger.Workspace // +private
}

// WithWorkspace keeps the workspace it is given, and reads nothing of it.
func (m *Builder) WithWorkspace(ws *dagger.Workspace) *Builder {
	return &Builder{Ws: ws}
}

// Note reads a file of the workspace the builder keeps.
func (m *Builder) Note(ctx context.Context) (string, error) {
	note, err := m.Ws.File("notes/unrelated.md").Contents(ctx)
	if err != nil {
		return "", err
	}
	return rand.Text() + ":" + strings.TrimSpace(note), nil
}

// ServeSibling serves the module in a directory of this one on the client's
// disk, and returns a value that changes whenever its body runs.
func (m *Probe) ServeSibling(ctx context.Context) (string, error) {
	if err := dag.QueryBuilder().Select("serveModule").Arg("address", "./sibling").Execute(ctx); err != nil {
		return "", err
	}
	return rand.Text(), nil
}
