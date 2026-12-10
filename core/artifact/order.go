package artifact

// TreeOrder returns indexes into the input in round-robin order over the
// address paths. Each level takes one item from each child in turn, in the
// order children first appear in the input, until every child is spent.
func TreeOrder(count int, path func(int) []OrderSegment) []int {
	root := &orderNode{}
	for i := range count {
		node := root
		for _, segment := range path(i) {
			node = node.child(orderBranch{segment: segment})
		}
		// An artifact's own items are a child of their address, so an
		// address that also has children below it takes its turn among
		// them at the position it first appeared.
		leaf := node.child(orderBranch{leaf: true})
		leaf.items = append(leaf.items, i)
	}
	return root.order()
}

// OrderSegment is a field or collection key in an artifact address.
type OrderSegment struct {
	Name string
	Key  bool
}

type orderBranch struct {
	segment OrderSegment
	leaf    bool
}

type orderNode struct {
	children []*orderNode
	index    map[orderBranch]int
	items    []int
}

func (n *orderNode) child(segment orderBranch) *orderNode {
	if i, ok := n.index[segment]; ok {
		return n.children[i]
	}
	if n.index == nil {
		n.index = map[orderBranch]int{}
	}
	child := &orderNode{}
	n.index[segment] = len(n.children)
	n.children = append(n.children, child)
	return child
}

func (n *orderNode) order() []int {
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
