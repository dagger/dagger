package main

import (
	"context"
	"crypto/rand"
	"strings"

	"dagger/ctor/internal/dagger"
)

// Ctor is constructed from a directory of the repository its module is
// loaded from, outside the module's own files.
type Ctor struct {
	Notes *dagger.Directory
}

func New(
	// +defaultPath="/notes"
	notes *dagger.Directory,
) *Ctor {
	return &Ctor{Notes: notes}
}

// Read reads the note it was constructed with. Its result changes whenever
// its body runs.
func (m *Ctor) Read(ctx context.Context) (string, error) {
	note, err := m.Notes.File("unrelated.md").Contents(ctx)
	if err != nil {
		return "", err
	}
	return rand.Text() + ":" + strings.TrimSpace(note), nil
}
