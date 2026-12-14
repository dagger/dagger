package main

import (
	"context"
	"crypto/rand"
	"strings"

	"dagger/dep/internal/dagger"
)

// Dep is a module the probe calls. Its result changes whenever its body runs.
type Dep struct{}

// Pure reads nothing of the commit its module is loaded from.
func (m *Dep) Pure() string {
	return rand.Text()
}

// Fingerprint is the digest of a directory it is given. Its result changes
// whenever its body runs.
func (m *Dep) Fingerprint(ctx context.Context, dir *dagger.Directory) (string, error) {
	digest, err := dir.Digest(ctx)
	if err != nil {
		return "", err
	}
	return rand.Text() + ":" + digest, nil
}

// Note reads a file of the workspace its module is loaded from, which the
// commit decides, without being given the workspace. Its result changes
// whenever its body runs.
func (m *Dep) Note(ctx context.Context) (string, error) {
	var note string
	q := dag.QueryBuilder().Select("currentWorkspace").Select("file").Arg("path", "notes/unrelated.md").Select("contents").Bind(&note)
	if err := q.Execute(ctx); err != nil {
		return "", err
	}
	return rand.Text() + ":" + strings.TrimSpace(note), nil
}
