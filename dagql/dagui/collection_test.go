package dagui

import (
	"fmt"
	"slices"
	"testing"
)

const testMatrix = "dag://#GolangTest.test"

func collectionDB(items ...string) *DB {
	group := testSnapshot(1, testMatrix, SpanID{}, TestStatusUnset)
	group.CheckCollectionGroup = true
	group.CheckName, group.TestCaseName = group.Name, ""
	spans := []SpanSnapshot{group}
	for i, name := range items {
		item := testSnapshot(byte(i+2), name, group.ID, TestStatusUnset)
		item.CheckName, item.TestCaseName = name, ""
		spans = append(spans, item)
	}
	db := NewDB()
	db.ImportSnapshots(spans)
	db.SetPrimarySpan(group.ID)
	return db
}

func TestCollectionTable(t *testing.T) {
	const (
		left  = testMatrix + "&module=app&test=A&test=B&pkg=left"
		right = testMatrix + "&module=app&test=C&test=D&pkg=right"
	)
	db := collectionDB(left, right)
	check := func(want ...string) *CollectionTable {
		t.Helper()
		group := db.SurfacedChecks()[0]
		table := db.CollectionTable(group)
		if table == nil || !slices.Equal(table.Columns, want) {
			t.Fatalf("table = %+v, want columns %v", table, want)
		}
		if table != db.CollectionTable(group) {
			t.Fatal("table was rebuilt without a DB mutation")
		}
		return table
	}
	initial := check("test", "pkg")
	if got := initial.Rows[left].Label; got != "test=A test=B pkg=left" {
		t.Fatal(got)
	}
	// C in the wrong item doesn't cover C in the right one. No package
	// is covered yet, so the incomplete test column must remain too.
	db.ImportSnapshots([]SpanSnapshot{
		testSnapshot(4, "A", testID(2), TestStatusSuccess),
		testSnapshot(5, "B", testID(2), TestStatusSuccess),
		testSnapshot(6, "C", testID(2), TestStatusSuccess),
		testSnapshot(7, "D", testID(3), TestStatusSuccess),
	})
	check("test", "pkg")
	db.ImportSnapshots([]SpanSnapshot{testSnapshot(8, "suite/C", testID(3), TestStatusSuccess)})
	check("pkg")
	// Both columns covered: the shorter one comes back first, even
	// though the test selectors came first in the address.
	l := testSnapshot(9, "E", testID(2), TestStatusSuccess)
	r := testSnapshot(10, "F", testID(3), TestStatusSuccess)
	l.TestSuiteName, r.TestSuiteName = "example.com/left", "example.com/right"
	db.ImportSnapshots([]SpanSnapshot{l, r})
	table := check("pkg")
	if row := table.Rows[right]; row.Label != "pkg=right" || len(row.Cells) != 1 || row.Cells[0].Dimension != "pkg" {
		t.Fatalf("row = %+v", row)
	}
}

func TestCollectionTableRestoresCoveredColumn(t *testing.T) {
	db := collectionDB(testMatrix+"&pkg=a&test=A", testMatrix+"&pkg=a&test=B", testMatrix+"&pkg=b&test=C")
	db.ImportSnapshots([]SpanSnapshot{
		testSnapshot(5, "A", testID(2), TestStatusSuccess),
		testSnapshot(6, "B", testID(3), TestStatusSuccess),
		testSnapshot(7, "C", testID(4), TestStatusSuccess),
	})
	table := db.CollectionTable(db.SurfacedChecks()[0])
	if table == nil || !slices.Equal(table.Columns, []string{"pkg", "test"}) {
		t.Fatalf("pkg alone cannot distinguish A and B: %+v", table)
	}
}

func TestCollectionTableNestedSuiteMetadata(t *testing.T) {
	db := collectionDB(testMatrix+"&module=app&pkg=a", testMatrix+"&module=lib&pkg=b")
	for i, pkg := range []string{"a", "b"} {
		parent := testSnapshot(byte(4+i), "TestParent", testID(byte(2+i)), TestStatusSuccess)
		child := testSnapshot(byte(6+i), "TestParent/sub", parent.ID, TestStatusSuccess)
		child.TestSuiteName = pkg
		db.ImportSnapshots([]SpanSnapshot{parent, child})
	}
	table := db.CollectionTable(db.SurfacedChecks()[0])
	if table == nil || !slices.Equal(table.Columns, []string{"module", "pkg"}) {
		t.Fatalf("no suite in the tree covers pkg: %+v", table)
	}
}

func TestCollectionTableExplicitAbsence(t *testing.T) {
	db := collectionDB(testMatrix+"&pkg=a&!os", testMatrix+"&pkg=b&os=linux")
	db.ImportSnapshots([]SpanSnapshot{testSnapshot(5, "TestOS/linux", testID(3), TestStatusSuccess)})
	table := db.CollectionTable(db.SurfacedChecks()[0])
	if table == nil || !slices.Equal(table.Columns, []string{"pkg", "os"}) {
		t.Fatalf("test cannot cover explicit !os: %+v", table)
	}
}

func TestCollectionTableLabels(t *testing.T) {
	cases := map[string]string{
		"&!cell":             "!cell",
		"&cell":              "cell",
		"&cell=":             `cell=""`,
		"&cell=a%0Ab":        `cell="a\nb"`,
		"&cell=a%20cell%3Db": `cell="a cell=b"`,
		"&cell=a&cell=b":     "cell=a cell=b",
		"&other=a":           "other=a",
	}
	var items []string
	for query := range cases {
		items = append(items, testMatrix+query)
	}
	db := collectionDB(items...)
	table := db.CollectionTable(db.SurfacedChecks()[0])
	for query, want := range cases {
		if got := table.Rows[testMatrix+query].Label; got != want {
			t.Errorf("%s: got %q, want %q", query, got, want)
		}
	}
}

func TestCollectionTableFallbacks(t *testing.T) {
	const a = testMatrix + "&pkg=a"
	for _, other := range []string{"not a matrix", "dag://#Other.test&pkg=b", testMatrix + "&pkg=%", "dag://org/app@v1#GolangTest.test&pkg=b"} {
		db := collectionDB(a, other)
		if table := db.CollectionTable(db.SurfacedChecks()[0]); table != nil {
			t.Fatalf("unexpected table for %q: %+v", other, table)
		}
	}
	const alias = testMatrix + "&pkg=%61"
	db := collectionDB(a, alias)
	group := db.SurfacedChecks()[0]
	table := db.CollectionTable(group)
	if table.Rows[a].Label != a || table.Rows[alias].Label != alias {
		t.Fatalf("ambiguous rows must retain their identities: %+v", table)
	}
	if db.CollectionTable(group.Children[0]) != nil {
		t.Fatal("non-group check got a table")
	}
}

// Model a live group of 50 packages with 200 tests each. Rebuild on every
// update, with and without a second column needing test coverage checks.
func BenchmarkCollectionTable(b *testing.B) {
	for _, selected := range []bool{false, true} {
		b.Run(fmt.Sprintf("test=%t", selected), func(b *testing.B) {
			var items []string
			var tests []SpanSnapshot
			for i := range 50 {
				pkg := fmt.Sprintf("pkg/p%d", i)
				name := testMatrix + "&pkg=" + pkg
				if selected {
					name += fmt.Sprintf("&test=Test%d_199", i)
				}
				items = append(items, name)
				for j := range 200 {
					test := testSnapshot(99, fmt.Sprintf("Test%d_%d", i, j), testID(byte(i+2)), TestStatusSuccess)
					test.ID = walkTestSpanID(len(tests) + 100)
					test.TestSuiteName = "example.com/" + pkg
					tests = append(tests, test)
				}
			}
			db := collectionDB(items...)
			db.ImportSnapshots(tests)
			if table := db.CollectionTable(db.SurfacedChecks()[0]); len(table.Rows) != len(items) || !slices.Equal(table.Columns, []string{"pkg"}) {
				b.Fatalf("table = %+v", table)
			}
			b.ReportAllocs()
			for b.Loop() {
				db.ImportSnapshots(tests[:1])
				db.CollectionTable(db.SurfacedChecks()[0])
			}
		})
	}
}
