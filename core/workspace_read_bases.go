package core

import (
	"sync"

	"github.com/opencontainers/go-digest"
)

// WorkspaceReadBases is what a session knows of the trees that filtered reads of
// a workspace can be made from in place of its own tree. Artifacts.changes
// records the baseline's tree for the compared one: a read that selects none of
// the files in which the two differ holds the same files from either, and from
// the baseline's it is found where the baseline read it.
type WorkspaceReadBases struct {
	mu sync.Mutex
	// changes holds, by the value digest (dagql.ValueDigest) of a tree, its
	// changes from its base. Each finds the paths that differ once.
	changes map[digest.Digest]*Changeset
}

// Add records that reads of the tree can be made from what changes were made to.
// A tree has one base, the last one added.
func (bases *WorkspaceReadBases) Add(tree digest.Digest, changes *Changeset) {
	bases.mu.Lock()
	defer bases.mu.Unlock()
	if bases.changes == nil {
		bases.changes = map[digest.Digest]*Changeset{}
	}
	bases.changes[tree] = changes
}

// Empty reports whether no tree has a base.
func (bases *WorkspaceReadBases) Empty() bool {
	bases.mu.Lock()
	defer bases.mu.Unlock()
	return len(bases.changes) == 0
}

// Of returns the changes of the tree from its base, if it has one.
func (bases *WorkspaceReadBases) Of(tree digest.Digest) (*Changeset, bool) {
	bases.mu.Lock()
	defer bases.mu.Unlock()
	changes, ok := bases.changes[tree]
	return changes, ok
}
