package main

import (
	"context"
	"crypto/rand"

	"dagger/holder/internal/dagger"
)

// Holder keeps an object of a module it depends on, which its constructor
// makes, and a string that stays empty, as a field of a module that is not set
// does.
type Holder struct {
	Dep   *dagger.Dep // +private
	Label string      // +private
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

// WithDep returns an object of the module that holds the object this one does,
// as a method that is called in a chain does.
func (m *Holder) WithDep() *Holder {
	return &Holder{Dep: m.Dep}
}

// CallChain is the result of a function of an object that a method of the
// object the module holds returns.
func (m *Holder) CallChain(ctx context.Context) (string, error) {
	return m.Dep.WithNothing().Pure(ctx)
}

// CallKept is the result of a function of an object that a function of the
// held object returns, which keeps the workspace the call is made in.
func (m *Holder) CallKept(ctx context.Context) (string, error) {
	return m.Dep.Kept().KeptNote(ctx)
}

// CallKeptRaw is CallKept for an object that keeps the ID of the workspace,
// which its function did not load.
func (m *Holder) CallKeptRaw(ctx context.Context) (string, error) {
	return m.Dep.KeptRaw().KeptRawNote(ctx)
}

// ServeMarked serves a module of its own tree and calls a function of it, as a
// module that a function of another serves does.
func (m *Holder) ServeMarked(ctx context.Context) (string, error) {
	if err := dag.QueryBuilder().Select("serveModule").Arg("address", "../marked").Execute(ctx); err != nil {
		return "", err
	}
	var out string
	if err := dag.QueryBuilder().Select("marked").Select("pure").Bind(&out).Execute(ctx); err != nil {
		return "", err
	}
	return rand.Text() + ":" + out, nil
}
