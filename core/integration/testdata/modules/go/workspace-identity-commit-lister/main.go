// A module that takes a GitCommit, which the views of older engine versions
// don't have: so no module depending on an older one can depend on this one.
package main

import (
	"crypto/rand"

	"dagger/commit-lister/internal/dagger"
)

type CommitLister struct{}

// OfCommit takes a commit and returns a value that changes whenever its body
// runs, as workspace-identity-lister's functions do of other values.
func (m *CommitLister) OfCommit(commit *dagger.GitCommit) string {
	return rand.Text()
}
