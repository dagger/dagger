package dagui

import (
	"slices"
	"strings"
)

// A collection check runs as items: `dagger check` splits it across the keys
// of its collections -- a Go package and the tests in it, say -- and runs
// each item as a check of its own, named by the address that selects it,
// beneath one span for the whole check (see Span.CheckCollectionGroup). The
// items are one check, so a frontend can list them as the rows of a table,
// labeled by what tells them apart.

// CollectionTable lays a collection check's items out as a table, as
// dagger's artifact tables do (dagger/dagger#15177): each dimension of their
// addresses is a column, and only the columns that tell the items apart
// show. A column whose keys are all among the tests and suites an item
// reported -- the tests it ran, as `go-test` lists them -- says what the
// item's tests already show, so it shows only if the items need it to tell
// them apart.
type CollectionTable struct {
	// Columns are the dimensions that label the items, in address order.
	Columns []string
	// Items maps each item's check name to its address.
	Items map[string]*Address
}

// RowDimensions returns an item's row as its dimensions, one per column: a
// column the item's address lacks is Absent. It returns false if the table
// has no such item.
func (t *CollectionTable) RowDimensions(checkName string) ([]AddressDimension, bool) {
	if t == nil {
		return nil, false
	}
	addr, ok := t.Items[checkName]
	if !ok {
		return nil, false
	}
	dims := make([]AddressDimension, 0, len(t.Columns))
	for _, name := range t.Columns {
		dim, ok := addr.Dimension(name)
		if !ok {
			dim = AddressDimension{Name: name, Absent: true}
		}
		dims = append(dims, dim)
	}
	return dims, true
}

// CheckCollection returns the collection group check span is, or sits
// beneath, or nil. It walks the span's ancestors, so it holds whatever the
// view is zoomed to.
func (span *Span) CheckCollection() *Span {
	for ; span != nil; span = span.ParentSpan {
		if span.CheckCollectionGroup {
			return span
		}
	}
	return nil
}

// CollectionItemDimensions returns the row of span, an item of a collection
// check, in its collection's table, as its dimensions (see
// CollectionTable.RowDimensions), or false if it isn't one or the items'
// addresses don't make a table.
func (db *DB) CollectionItemDimensions(span *Span) ([]AddressDimension, bool) {
	if span == nil || span.CheckName == "" || span.CheckCollectionGroup {
		return nil, false
	}
	group := span.CheckCollection()
	if group == nil {
		return nil, false
	}
	return db.CollectionTable(group).RowDimensions(span.CheckName)
}

// CollectionTable returns the table of the items beneath group, a collection
// check's span, or nil if it isn't one or their addresses don't make one:
// they must all be addresses of the same artifact path.
//
// The items are the checks surfaced beneath the group; their tests are
// those TestViewForSpan reports beneath each. The result is cached per DB
// mutation; callers must treat it as read-only.
func (db *DB) CollectionTable(group *Span) *CollectionTable {
	if group == nil || !group.CheckCollectionGroup {
		return nil
	}
	if db.collectionTables == nil || db.collectionTablesAt != db.mutations {
		db.collectionTables = map[SpanID]*CollectionTable{}
		db.collectionTablesAt = db.mutations
	}
	if table, ok := db.collectionTables[group.ID]; ok {
		return table
	}
	table := db.buildCollectionTable(group)
	db.collectionTables[group.ID] = table
	return table
}

func (db *DB) buildCollectionTable(group *Span) *CollectionTable {
	nodes := db.collectionItems(group)
	items := make([]collectionItem, len(nodes))
	for i, node := range nodes {
		addr, ok := db.parseAddress(node.Name)
		if !ok {
			// Not items of one check after all.
			return nil
		}
		span := node.Span
		items[i] = collectionItem{
			name:  node.Name,
			addr:  addr,
			tests: func() *TestView { return db.TestViewForSpan(span) },
		}
	}
	return buildCollectionTable(items)
}

// parseAddress is ParseAddress, memoized per name: names don't change, and
// a live collection check's table is rebuilt from its items' names on every
// DB mutation. Callers must treat the result as read-only.
func (db *DB) parseAddress(name string) (*Address, bool) {
	if addr, ok := db.addresses[name]; ok {
		return addr, addr != nil
	}
	addr, ok := ParseAddress(name)
	if !ok {
		addr = nil
	}
	if db.addresses == nil {
		db.addresses = map[string]*Address{}
	}
	db.addresses[name] = addr
	return addr, ok
}

// collectionItems returns the checks surfaced beneath group: a check
// surfaces beneath itself, with its sub-checks -- the items -- beneath that.
func (db *DB) collectionItems(group *Span) []*CheckNode {
	var items []*CheckNode
	for _, node := range db.SurfacedChecksForSpan(group) {
		if node.Name == group.CheckName {
			items = append(items, node.Children...)
		} else {
			items = append(items, node)
		}
	}
	return items
}

// collectionItem is an item of a collection check: its check name, its
// address if already parsed, and the tests it reported, fetched only if a
// column needs them (see coverKeys).
type collectionItem struct {
	name  string
	addr  *Address
	tests func() *TestView
}

func buildCollectionTable(items []collectionItem) *CollectionTable {
	if len(items) == 0 {
		return nil
	}
	table := &CollectionTable{Items: map[string]*Address{}}
	addrs := make([]*Address, len(items))
	var order []string
	seen := map[string]bool{}
	for i, item := range items {
		addr, ok := item.addr, item.addr != nil
		if !ok {
			addr, ok = ParseAddress(item.name)
		}
		if !ok || (i > 0 && addr.Path != addrs[0].Path) {
			// Not items of one check after all.
			return nil
		}
		addrs[i] = addr
		table.Items[item.name] = addr
		for _, dim := range addr.Dimensions {
			if !seen[dim.Name] {
				seen[dim.Name] = true
				order = append(order, dim.Name)
			}
		}
	}
	keysOf := func(i int, name string) []string {
		dim, _ := addrs[i].Dimension(name)
		return dim.Keys
	}
	varies := func(name string) bool {
		first, _ := addrs[0].Dimension(name)
		for i := 1; i < len(items); i++ {
			if dim, _ := addrs[i].Dimension(name); !sameSelection(dim, first) {
				return true
			}
		}
		return false
	}
	keyed := func(name string) bool {
		for i := range items {
			if len(keysOf(i, name)) > 0 {
				return true
			}
		}
		return false
	}
	distinct := func(columns []string) bool {
		rows := map[string]bool{}
		for i := range items {
			row := make([]string, 0, len(columns))
			for _, name := range columns {
				row = append(row, strings.Join(keysOf(i, name), "\x00"))
			}
			key := strings.Join(row, "\x01")
			if rows[key] {
				return false
			}
			rows[key] = true
		}
		return true
	}
	// The columns that vary show, but for those the items' tests may
	// cover: the ones with keys.
	var columns, checked []string
	for _, name := range order {
		switch {
		case !varies(name):
		case keyed(name):
			checked = append(checked, name)
		default:
			columns = append(columns, name)
		}
	}
	// A column the rows need, not telling apart without it, shows whether
	// the tests cover it or not: if it were hidden, so would be the rest
	// of the columns that leave it out, and they don't tell the rows apart
	// (adding columns can only tell rows further apart). If the rows need
	// every column the tests could cover, all show, and their tests aren't
	// consulted: a collection that varies only by Go package, say.
	needsAll := true
	for i := range checked {
		if distinct(slices.Concat(columns, checked[:i], checked[i+1:])) {
			needsAll = false
			break
		}
	}
	var hidden []string
	if needsAll {
		columns = append(columns, checked...)
	} else {
		// uncovered holds, per item, which of its keys in the checked
		// columns none of its tests and suites names, worked out when
		// first asked.
		uncovered := make([]map[string]bool, len(items))
		reported := func(i int, key string) bool {
			if uncovered[i] == nil {
				pending := map[string]bool{}
				for _, name := range checked {
					for _, key := range keysOf(i, name) {
						pending[key] = true
					}
				}
				if len(pending) > 0 && items[i].tests != nil {
					coverKeys(items[i].tests(), pending)
				}
				uncovered[i] = pending
			}
			return !uncovered[i][key]
		}
		// covered reports whether every key of a column is a test or suite
		// the item it labels reported.
		covered := func(name string) bool {
			some := false
			for i := range items {
				for _, key := range keysOf(i, name) {
					if !reported(i, key) {
						return false
					}
					some = true
				}
			}
			return some
		}
		for _, name := range checked {
			if covered(name) {
				hidden = append(hidden, name)
			} else {
				columns = append(columns, name)
			}
		}
	}
	maxKeys := func(name string) int {
		most := 0
		for i := range items {
			most = max(most, len(keysOf(i, name)))
		}
		return most
	}
	// Bring back what the tests cover only as needed to tell the items
	// apart, the column with the fewest keys per item first: a package,
	// before the tests in it.
	slices.SortStableFunc(hidden, func(a, b string) int {
		return maxKeys(a) - maxKeys(b)
	})
	for len(hidden) > 0 && !distinct(columns) {
		columns = append(columns, hidden[0])
		hidden = hidden[1:]
	}
	// in address order
	slices.SortStableFunc(columns, func(a, b string) int {
		return slices.Index(order, a) - slices.Index(order, b)
	})
	table.Columns = columns
	return table
}

// coverKeys deletes from keys those a test view reports: its tests' names
// and full names, and its suites', each also by every trailing part of it
// after a "/", so a key names a test or suite whichever way it's qualified
// (pkg/dang names github.com/vito/dang/pkg/dang). It stops once none are
// left.
//
// It looks up only the item's own keys, a handful, rather than gathering
// every name the view reports: a live collection check rebuilds its table
// on every update, for items with hundreds of tests each.
func coverKeys(view *TestView, keys map[string]bool) {
	if view == nil || len(keys) == 0 {
		return
	}
	// cover deletes name and its trailing parts from keys, and reports
	// whether that leaves none.
	cover := func(name string) bool {
		for name != "" {
			if keys[name] {
				delete(keys, name)
				if len(keys) == 0 {
					return true
				}
			}
			_, rest, ok := strings.Cut(name, "/")
			if !ok {
				break
			}
			name = rest
		}
		return false
	}
	// A name covers nothing the second time: skip a full name that is the
	// name, and a suite's name repeated across its tests.
	var suite string
	for _, node := range view.BySpan {
		if cover(node.Name) || (node.FullName != node.Name && cover(node.FullName)) {
			return
		}
		if node.Span != nil && node.Span.TestSuiteName != suite {
			suite = node.Span.TestSuiteName
			if cover(suite) {
				return
			}
		}
	}
}
