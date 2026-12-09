package dagui

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

// collectionGroupSnapshot is a collection check's group span, as `dagger
// check` reports it: named by its path, beneath parent.
func collectionGroupSnapshot(id byte, path string, parent byte) SpanSnapshot {
	s := checkSnapshot(id, path, testID(parent), path)
	s.CheckCollectionGroup = true
	return s
}

// suiteTestSnapshot is a test case reported in a Go package's suite.
func suiteTestSnapshot(id byte, name string, parent byte, pkg string) SpanSnapshot {
	s := testSnapshot(id, name, testID(parent), TestStatusSuccess)
	s.TestSuiteName = "github.com/acme/app/" + pkg
	return s
}

func goTestItem(pkg string, tests ...string) string {
	a := "dag://?check=go/test&go-package=" + pkg
	for _, test := range tests {
		a += "&go-test=" + test
	}
	return a
}

func spanOf(db *DB, id byte) *Span {
	return db.Spans.Map[testID(id)]
}

// compactRow prints a row's dimensions compactly (see
// AddressDimension.Compact).
func compactRow(dims []AddressDimension) []string {
	row := make([]string, len(dims))
	for i, dim := range dims {
		row[i] = dim.Compact()
	}
	return row
}

// A collection check's items are labeled by what tells them apart: the
// tests they ran are their tests' to show, so the package labels them.
func TestCollectionTable(t *testing.T) {
	a, b, c := goTestItem("pkg/a", "TestA"), goTestItem("pkg/b"), goTestItem("pkg/c", "TestC")
	db := NewDB()
	db.ImportSnapshots([]SpanSnapshot{
		checkSnapshot(1, "dagger check", SpanID{}, ""),
		collectionGroupSnapshot(2, "go/test", 1),
		checkSnapshot(3, a, testID(2), a),
		checkSnapshot(4, "exec go test", testID(3), ""),
		suiteTestSnapshot(5, "TestA", 4, "pkg/a"),
		checkSnapshot(6, b, testID(2), b),
		checkSnapshot(7, "exec go build", testID(6), ""),
		checkSnapshot(8, c, testID(2), c),
		checkSnapshot(9, "exec go test", testID(8), ""),
		suiteTestSnapshot(10, "TestC", 9, "pkg/c"),
	})
	group, itemA := spanOf(db, 2), spanOf(db, 3)

	table := db.CollectionTable(group)
	if table == nil {
		t.Fatal("no table for the collection")
	}
	if len(table.Items) != 3 {
		t.Errorf("items = %d, want 3", len(table.Items))
	}
	if !slices.Equal(table.Columns, []string{"go-package"}) {
		t.Errorf("columns = %v, want [go-package]", table.Columns)
	}
	if dims, ok := db.CollectionItemDimensions(itemA); !ok || !slices.Equal(compactRow(dims), []string{"go-package=pkg/a"}) {
		t.Errorf("item row = %v, %v; want [go-package=pkg/a]", dims, ok)
	}
	if itemA.CheckCollection() != group || group.CheckCollection() != group {
		t.Error("an item and its group belong to the group")
	}
	if _, ok := db.CollectionItemDimensions(group); ok {
		t.Error("the collection itself isn't one of its items")
	}
	if db.CollectionTable(itemA) != nil {
		t.Error("an item isn't a collection")
	}
}

// When the items' packages are all a test rollup shows too, the items still
// need a column to tell them apart: the one with the fewest keys.
func TestCollectionTableKeepsAColumn(t *testing.T) {
	a, b := goTestItem("pkg/a", "TestA"), goTestItem("pkg/b", "TestB")
	db := NewDB()
	db.ImportSnapshots([]SpanSnapshot{
		checkSnapshot(1, "dagger check", SpanID{}, ""),
		collectionGroupSnapshot(2, "go/test", 1),
		checkSnapshot(3, a, testID(2), a),
		suiteTestSnapshot(4, "TestA", 3, "pkg/a"),
		checkSnapshot(5, b, testID(2), b),
		suiteTestSnapshot(6, "TestB", 5, "pkg/b"),
	})
	if dims, _ := db.CollectionItemDimensions(spanOf(db, 3)); !slices.Equal(compactRow(dims), []string{"go-package=pkg/a"}) {
		t.Errorf("item row = %v, want [go-package=pkg/a]", dims)
	}
}

// Items whose addresses don't name one artifact don't make a table.
func TestCollectionTableNeedsOnePath(t *testing.T) {
	db := NewDB()
	db.ImportSnapshots([]SpanSnapshot{
		checkSnapshot(1, "dagger check", SpanID{}, ""),
		collectionGroupSnapshot(2, "go/test", 1),
		checkSnapshot(3, "dag://?check=go/test&go-package=a", testID(2), "dag://?check=go/test&go-package=a"),
		checkSnapshot(4, "dag://?check=go/lint&go-package=b", testID(2), "dag://?check=go/lint&go-package=b"),
	})
	if table := db.CollectionTable(spanOf(db, 2)); table != nil {
		t.Errorf("table = %+v, want none", table)
	}
	if _, ok := db.CollectionItemDimensions(spanOf(db, 3)); ok {
		t.Error("an item of no table has no row")
	}
}

// A row holds an item's dimension in each column: several keys, any key, or
// none, whether the item's address says none or lacks the dimension.
func TestCollectionTableRowDimensions(t *testing.T) {
	table := buildCollectionTable([]collectionItem{
		{name: "dag://?check=verify&view-package=left&view-case=Bar&tag=x&tag=y"},
		{name: "dag://?check=verify&view-package=right&view-case=Baz&tag"},
		{name: "dag://?check=verify&view-package=left&view-case=Foo"},
		{name: "dag://?check=verify&view-package=right&view-case=Qux&!tag"},
	})
	if !slices.Equal(table.Columns, []string{"view-package", "view-case", "tag"}) {
		t.Fatalf("columns = %v", table.Columns)
	}
	for name, want := range map[string][]string{
		"dag://?check=verify&view-package=left&view-case=Bar&tag=x&tag=y": {"view-package=left", "view-case=Bar", "tag×2"},
		"dag://?check=verify&view-package=right&view-case=Baz&tag":        {"view-package=right", "view-case=Baz", "tag=*"},
		"dag://?check=verify&view-package=left&view-case=Foo":             {"view-package=left", "view-case=Foo", "!tag"},
		"dag://?check=verify&view-package=right&view-case=Qux&!tag":       {"view-package=right", "view-case=Qux", "!tag"},
	} {
		if dims, ok := table.RowDimensions(name); !ok || !slices.Equal(compactRow(dims), want) {
			t.Errorf("RowDimensions(%q) = %v, %v; want %v", name, compactRow(dims), ok, want)
		}
	}
	if _, ok := table.RowDimensions("dag://?check=other"); ok {
		t.Error("an address that isn't an item has no row")
	}
}

// testViewOf is a test view reporting tests, named by case and suite.
func testViewOf(tests ...[2]string) *TestView {
	view := &TestView{BySpan: map[SpanID]*TestNode{}}
	for i, test := range tests {
		span := &Span{SpanSnapshot: SpanSnapshot{ID: benchSpanID(i), TestSuiteName: test[1]}}
		view.BySpan[span.ID] = &TestNode{Name: test[0], FullName: test[0], Span: span}
	}
	return view
}

// A key names a test or suite by the whole name, or by any part of it after
// a "/", never by part of a segment.
func TestCoverKeys(t *testing.T) {
	view := testViewOf(
		[2]string{"TestFoo/sub", "github.com/vito/dang/pkg/dang"},
		[2]string{"TestBar", ""},
	)
	keys := map[string]bool{}
	for _, key := range []string{
		"pkg/dang", "dang", "github.com/vito/dang/pkg/dang", "TestFoo/sub", "sub", "TestBar",
		"dang/pkg", "ang/pkg/dang", "TestFoo", "github.com", "", "TestBaz",
	} {
		keys[key] = true
	}
	coverKeys(view, keys)
	var left []string
	for key := range keys {
		left = append(left, key)
	}
	slices.Sort(left)
	if want := []string{"", "TestBaz", "TestFoo", "ang/pkg/dang", "dang/pkg", "github.com"}; !slices.Equal(left, want) {
		t.Errorf("uncovered = %q, want %q", left, want)
	}
	coverKeys(nil, keys)
	if len(keys) != len(left) {
		t.Error("no view covers nothing")
	}
}

// A package column a fully qualified suite name covers hides behind the
// test column when the tests tell the items apart, but not behind a test
// column whose keys only part of a segment matches.
func TestCollectionTableSuffixes(t *testing.T) {
	tests := func(suite string, cases ...string) func() *TestView {
		var tests [][2]string
		for _, c := range cases {
			tests = append(tests, [2]string{c, suite})
		}
		return func() *TestView { return testViewOf(tests...) }
	}
	for _, c := range []struct {
		name    string
		items   []collectionItem
		columns []string
	}{
		{
			name: "qualified suite",
			items: []collectionItem{
				{name: goTestItem("pkg/dang", "TestA"), tests: tests("github.com/vito/dang/pkg/dang", "TestA")},
				{name: goTestItem("pkg/dang", "TestB"), tests: tests("github.com/vito/dang/pkg/dang", "TestB")},
				{name: goTestItem("pkg/sdk", "TestA"), tests: tests("github.com/vito/dang/pkg/sdk", "TestA")},
			},
			// the package doesn't tell TestA from TestB, so the tests show,
			// and they need the package beside them
			columns: []string{"go-package", "go-test"},
		},
		{
			name: "one test each",
			items: []collectionItem{
				{name: goTestItem("pkg/dang", "TestA"), tests: tests("github.com/vito/dang/pkg/dang", "TestA")},
				{name: goTestItem("pkg/sdk", "TestB"), tests: tests("github.com/vito/dang/pkg/sdk", "TestB")},
			},
			columns: []string{"go-package"},
		},
		{
			name: "partial segment",
			items: []collectionItem{
				{name: goTestItem("ang", "TestA"), tests: tests("github.com/vito/dang", "TestA")},
				{name: goTestItem("dk", "TestB"), tests: tests("github.com/vito/sdk", "TestB")},
			},
			// go-package isn't covered, so it shows, and go-test, covered,
			// isn't needed beside it
			columns: []string{"go-package"},
		},
		{
			name: "partial test",
			items: []collectionItem{
				{name: goTestItem("pkg/dang", "estA"), tests: tests("github.com/vito/dang/pkg/dang", "TestA")},
				{name: goTestItem("pkg/sdk", "estB"), tests: tests("github.com/vito/dang/pkg/sdk", "TestB")},
			},
			// go-test isn't covered, so it shows, and go-package, covered,
			// isn't needed beside it
			columns: []string{"go-test"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			table := buildCollectionTable(c.items)
			if table == nil || !slices.Equal(table.Columns, c.columns) {
				t.Fatalf("table = %+v, want columns %v", table, c.columns)
			}
			if want := referenceCollectionColumns(c.items); !slices.Equal(table.Columns, want) {
				t.Errorf("columns = %v, reference = %v", table.Columns, want)
			}
		})
	}
}

// Items' tests are fetched only when a column needs them: not when the rows
// need every column the tests could cover, nor for an item with no keys in
// such a column.
func TestCollectionTableFetchesTestsLazily(t *testing.T) {
	fetched := map[string]int{}
	item := func(name string, tests ...[2]string) collectionItem {
		return collectionItem{name: name, tests: func() *TestView {
			fetched[name]++
			return testViewOf(tests...)
		}}
	}
	a, b, c := goTestItem("pkg/a"), goTestItem("pkg/b"), goTestItem("pkg/c")
	table := buildCollectionTable([]collectionItem{item(a), item(b), item(c)})
	if !slices.Equal(table.Columns, []string{"go-package"}) {
		t.Errorf("columns = %v", table.Columns)
	}
	if len(fetched) > 0 {
		t.Errorf("fetched %v, want none: only the package tells the items apart", fetched)
	}

	noKeys := "dag://?check=go/test&go-package&go-test"
	table = buildCollectionTable([]collectionItem{
		item(goTestItem("pkg/a", "TestA"), [2]string{"TestA", "github.com/acme/app/pkg/a"}),
		item(goTestItem("pkg/b", "TestB"), [2]string{"TestB", "github.com/acme/app/pkg/b"}),
		item(noKeys),
	})
	if !slices.Equal(table.Columns, []string{"go-package"}) {
		t.Errorf("columns = %v", table.Columns)
	}
	if fetched[noKeys] > 0 {
		t.Error("fetched the tests of an item with no keys to cover")
	}
	for _, name := range []string{goTestItem("pkg/a", "TestA"), goTestItem("pkg/b", "TestB")} {
		if fetched[name] != 1 {
			t.Errorf("fetched %s %d times, want once", name, fetched[name])
		}
	}
}

// The table hides exactly the columns it did when it gathered every name
// the items' tests reported, over random items.
func TestCollectionTableMatchesReference(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	dims := []string{"pkg", "case", "tag"}
	keys := []string{"a", "b", "x/a", "y/x/a", "TestA", "TestA/sub"}
	names := []string{"a", "x/a", "w/y/x/a", "TestA", "TestA/sub", "b/TestA", "c"}
	for n := range 2000 {
		items := make([]collectionItem, 1+rng.IntN(5))
		for i := range items {
			addr := "dag://?check=verify"
			for _, dim := range dims {
				switch rng.IntN(6) {
				case 0:
				case 1:
					addr += "&" + dim
				case 2:
					addr += "&!" + dim
				case 3:
					addr += "&" + dim + "=" + keys[rng.IntN(len(keys))] + "&" + dim + "=" + keys[rng.IntN(len(keys))]
				default:
					addr += "&" + dim + "=" + keys[rng.IntN(len(keys))]
				}
			}
			var tests [][2]string
			for range rng.IntN(4) {
				tests = append(tests, [2]string{names[rng.IntN(len(names))], names[rng.IntN(len(names))]})
			}
			items[i] = collectionItem{name: fmt.Sprintf("%s&n=%d", addr, i)}
			if rng.IntN(4) > 0 {
				items[i].tests = func() *TestView { return testViewOf(tests...) }
			}
		}
		// an index tells every item apart; leave it off half the time
		if rng.IntN(2) == 0 {
			for i := range items {
				items[i].name = items[i].name[:strings.LastIndex(items[i].name, "&n=")]
			}
		}
		got := buildCollectionTable(items)
		want := referenceCollectionColumns(items)
		if got == nil || !slices.Equal(got.Columns, want) {
			var names []string
			for _, item := range items {
				names = append(names, item.name)
			}
			t.Fatalf("case %d: columns = %v, reference = %v, items %q", n, got, want, names)
		}
	}
}

// referenceCollectionColumns is buildCollectionTable's columns as it found
// them before it looked up just the keys it needed: from every name each
// item's tests reported, by every trailing part after a "/".
func referenceCollectionColumns(items []collectionItem) []string {
	reported := make([]map[string]bool, len(items))
	for i, item := range items {
		names := map[string]bool{}
		add := func(name string) {
			for name != "" {
				names[name] = true
				_, rest, ok := strings.Cut(name, "/")
				if !ok {
					break
				}
				name = rest
			}
		}
		if item.tests != nil {
			if view := item.tests(); view != nil {
				for _, node := range view.BySpan {
					add(node.Name)
					add(node.FullName)
					if node.Span != nil {
						add(node.Span.TestSuiteName)
					}
				}
			}
		}
		reported[i] = names
	}
	addrs := make([]*Address, len(items))
	var order []string
	seen := map[string]bool{}
	for i, item := range items {
		addr, _ := ParseAddress(item.name)
		addrs[i] = addr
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
	covered := func(name string) bool {
		some := false
		for i := range items {
			for _, key := range keysOf(i, name) {
				if !reported[i][key] {
					return false
				}
				some = true
			}
		}
		return some
	}
	var columns, hidden []string
	for _, name := range order {
		switch {
		case !varies(name):
		case covered(name):
			hidden = append(hidden, name)
		default:
			columns = append(columns, name)
		}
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
	maxKeys := func(name string) int {
		most := 0
		for i := range items {
			most = max(most, len(keysOf(i, name)))
		}
		return most
	}
	slices.SortStableFunc(hidden, func(a, b string) int {
		return maxKeys(a) - maxKeys(b)
	})
	for len(hidden) > 0 && !distinct(columns) {
		columns = append(columns, hidden[0])
		hidden = hidden[1:]
	}
	slices.SortStableFunc(columns, func(a, b string) int {
		return slices.Index(order, a) - slices.Index(order, b)
	})
	return columns
}
