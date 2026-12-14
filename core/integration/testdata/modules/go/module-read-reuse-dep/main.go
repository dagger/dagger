package main

import (
	"context"
	"crypto/rand"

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
