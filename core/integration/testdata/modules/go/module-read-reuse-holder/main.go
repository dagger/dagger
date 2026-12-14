package main

import (
	"context"
	"crypto/rand"

	"dagger/holder/internal/dagger"
)

// Holder keeps an object of a module it depends on, which its constructor
// makes.
type Holder struct {
	Dep *dagger.Dep // +private
}

func New() *Holder {
	return &Holder{Dep: dag.Dep()}
}

// Pure reads nothing of the commit its module is loaded from. Its result
// changes whenever its body runs.
func (m *Holder) Pure() string {
	return rand.Text()
}

// Call is the result of a function of the object the module holds.
func (m *Holder) Call(ctx context.Context) (string, error) {
	return m.Dep.Pure(ctx)
}

// CallNote is the result of a function of the object the module holds that
// reads a file of the workspace its module is loaded from.
func (m *Holder) CallNote(ctx context.Context) (string, error) {
	return m.Dep.Note(ctx)
}
