package dagql

import "fmt"

// ScheduledEnumerable is an Enumerable that names the order its elements
// start resolving in when a query selects into them. Results keep the list's
// own order, and every list resolves at most maxConcurrentResolvers elements
// at once. Lists that don't name an order start in index order.
type ScheduledEnumerable interface {
	Enumerable
	// ResolveStartOrder lists the 0-based indexes of the list's elements in
	// the order they start. It names every element exactly once. Nil starts
	// them in index order.
	ResolveStartOrder() []int
}

// ScheduledObjectResultArray is an ObjectResultArray that names the order
// its elements start in.
type ScheduledObjectResultArray[T Typed] struct {
	ObjectResultArray[T]
	// StartOrder is the list's start order (see ScheduledEnumerable).
	StartOrder []int
}

var _ ScheduledEnumerable = ScheduledObjectResultArray[Typed]{}

func (arr ScheduledObjectResultArray[T]) ResolveStartOrder() []int {
	return arr.StartOrder
}

// startOrder returns the 1-based positions of a list of n elements in the
// order they start.
func startOrder(enum Enumerable, n int) ([]int, error) {
	order := make([]int, n)
	var named []int
	if scheduled, ok := enum.(ScheduledEnumerable); ok {
		named = scheduled.ResolveStartOrder()
	}
	if named == nil {
		for i := range order {
			order[i] = i + 1
		}
		return order, nil
	}
	if len(named) != n {
		return nil, fmt.Errorf("list start order names %d elements of %d", len(named), n)
	}
	seen := make([]bool, n)
	for i, index := range named {
		if index < 0 || index >= n || seen[index] {
			return nil, fmt.Errorf("list start order is not a permutation of the list's %d elements: %d at position %d", n, index, i)
		}
		seen[index] = true
		order[i] = index + 1
	}
	return order, nil
}
