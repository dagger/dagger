// A module that other modules call with the workspace, so a test can reuse
// the same function from clients that loaded different modules.
package main

import (
	"context"
	"crypto/rand"

	"dagger/lister/internal/dagger"
)

type Lister struct{}

// Verify is a check, so artifact discovery lists this module when it's
// served as a listed module rather than only as a dependency's types.
// +check
func (m *Lister) Verify() error {
	return nil
}

// List lists the modules artifact discovery finds through ws. Calls with the
// same inputs are reused.
func (m *Lister) List(ctx context.Context, ws *dagger.Workspace) ([]string, error) {
	mods, err := ws.Artifacts().Modules(ctx)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(mods))
	for _, mod := range mods {
		name, err := mod.Name(ctx)
		if err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, nil
}

// Token takes ws and returns a value that changes whenever its body runs, so
// two calls return the same value only when the second was a cache hit.
func (m *Lister) Token(ws *dagger.Workspace) string {
	return rand.Text()
}

// Read returns a file of ws, and a value that changes whenever its body runs.
func (m *Lister) Read(ctx context.Context, ws *dagger.Workspace, path string) ([]string, error) {
	contents, err := ws.File(path).Contents(ctx)
	if err != nil {
		return nil, err
	}
	return []string{contents, rand.Text()}, nil
}

// OfRepository and OfDirectory take a value and return one that changes
// whenever their body runs, as Token does of a workspace.
func (m *Lister) OfRepository(repo *dagger.GitRepository) string {
	return rand.Text()
}

func (m *Lister) OfDirectory(dir *dagger.Directory) string {
	return rand.Text()
}

// UncommittedFile returns a file as repo's working tree has it. Calls with the
// same inputs are reused, so what it returns must follow from repo.
func (m *Lister) UncommittedFile(ctx context.Context, repo *dagger.GitRepository, path string) (string, error) {
	return repo.Uncommitted().After().File(path).Contents(ctx)
}
