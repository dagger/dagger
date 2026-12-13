package core

import (
	"slices"

	"github.com/dagger/dagger/core/artifact"
)

// ArtifactTreeOrder returns the order to start a list of artifacts in, as
// 0-based indexes into the list: round-robin over their address tree.
//
// An artifact's address is a path: its module, then each field along the
// way, with the item's key wherever a field is a collection. At each level
// of the tree formed by those paths, the order takes one artifact from each
// child in turn, the children in the order they first appear in the list,
// and repeats until every child is spent.
//
// The items of a collection usually share their work, such as a package's
// tests run once for all of its test checks, so starting across branches of
// the tree first starts distinct work first: every module starts at once,
// and within a module, each package as early as its share allows. Where
// items don't share work, only the order changes.
func ArtifactTreeOrder(artifacts []*Artifact) []int {
	return artifact.TreeOrder(len(artifacts), func(i int) []artifact.OrderSegment {
		return artifacts[i].orderAddress()
	})
}

// orderAddress is the artifact's address for ArtifactTreeOrder: its module,
// then each node of its module tree from the root, a field by its name and a
// collection item by its key. Without a module tree, such as for a module
// that failed to load, it is the module and the artifact's path.
func (a *Artifact) orderAddress() []artifact.OrderSegment {
	address := []artifact.OrderSegment{{Name: a.ModuleName}}
	if a.Node == nil {
		for _, field := range a.Path {
			address = append(address, artifact.OrderSegment{Name: field})
		}
		return address
	}
	var chain []artifact.OrderSegment
	for node := a.Node; node != nil; node = node.Parent {
		if node.CollectionDimension != nil && node.CollectionKey != nil {
			chain = append(chain, artifact.OrderSegment{Key: true, Name: *node.CollectionKey})
		} else {
			chain = append(chain, artifact.OrderSegment{Name: node.Name})
		}
	}
	slices.Reverse(chain)
	return append(address, chain...)
}
