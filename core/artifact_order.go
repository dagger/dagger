package core

import "slices"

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
	root := &artifactOrderNode{}
	for i, a := range artifacts {
		node := root
		for _, segment := range a.orderAddress() {
			node = node.child(segment)
		}
		// An artifact's own items are a child of their address, so an
		// address that also has children below it takes its turn among
		// them at the position it first appeared.
		leaf := node.child(artifactOrderSegment{kind: artifactOrderLeaf})
		leaf.items = append(leaf.items, i)
	}
	return root.order()
}

type artifactOrderSegmentKind int

const (
	artifactOrderField artifactOrderSegmentKind = iota
	artifactOrderKey
	artifactOrderLeaf
)

// artifactOrderSegment is one level of an artifact's address. Its kind keeps
// a collection key from matching a field of the same name.
type artifactOrderSegment struct {
	kind artifactOrderSegmentKind
	name string
}

type artifactOrderNode struct {
	children []*artifactOrderNode
	index    map[artifactOrderSegment]int
	items    []int
}

func (n *artifactOrderNode) child(segment artifactOrderSegment) *artifactOrderNode {
	if i, ok := n.index[segment]; ok {
		return n.children[i]
	}
	if n.index == nil {
		n.index = map[artifactOrderSegment]int{}
	}
	child := &artifactOrderNode{}
	n.index[segment] = len(n.children)
	n.children = append(n.children, child)
	return child
}

func (n *artifactOrderNode) order() []int {
	if len(n.children) == 0 {
		return n.items
	}
	lists := make([][]int, len(n.children))
	total := 0
	for i, child := range n.children {
		lists[i] = child.order()
		total += len(lists[i])
	}
	order := make([]int, 0, total)
	for round := 0; len(order) < total; round++ {
		for _, list := range lists {
			if round < len(list) {
				order = append(order, list[round])
			}
		}
	}
	return order
}

// orderAddress is the artifact's address for ArtifactTreeOrder: its module,
// then each node of its module tree from the root, a field by its name and a
// collection item by its key. Without a module tree, such as for a module
// that failed to load, it is the module and the artifact's path.
func (a *Artifact) orderAddress() []artifactOrderSegment {
	address := []artifactOrderSegment{{kind: artifactOrderField, name: a.ModuleName}}
	if a.Node == nil {
		for _, field := range a.Path {
			address = append(address, artifactOrderSegment{kind: artifactOrderField, name: field})
		}
		return address
	}
	var chain []artifactOrderSegment
	for node := a.Node; node != nil; node = node.Parent {
		if node.CollectionDimension != nil && node.CollectionKey != nil {
			chain = append(chain, artifactOrderSegment{kind: artifactOrderKey, name: *node.CollectionKey})
		} else {
			chain = append(chain, artifactOrderSegment{kind: artifactOrderField, name: node.Name})
		}
	}
	slices.Reverse(chain)
	return append(address, chain...)
}
