package dagui

import (
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/dagger/dagger/core/dagaddress"
)

// CollectionTable describes the items of a collection check. Columns are
// selector names in first-seen order. Rows are keyed by the original check
// names, never by their display labels.
type CollectionTable struct {
	Columns []string
	Rows    map[string]CollectionRow
}

type CollectionRow struct {
	// Cells correspond to Columns. The zero value is a missing selector,
	// distinct from an explicit !dimension or a selector with an empty key.
	Cells []dagaddress.DimensionFilter
	// Label includes the dimension names for views without column headings.
	Label string
}

// CollectionTable returns a read-only table for a surfaced collection group,
// or nil if it has no comparable matrix items. Use the actual surfaced
// children: repeated runs can contribute items from different group spans.
// Intended for views showing each item's full test tree: keys named in that
// tree may be omitted, even if another item reported the same tests. Rows
// distinguish items, not reconstruct their original selector lists.
func (db *DB) CollectionTable(group *CheckNode) *CollectionTable {
	if group == nil || group.Span == nil || !group.Span.CheckCollectionGroup || len(group.Children) < 2 {
		return nil
	}
	if db.collectionTables == nil || db.collectionTablesAt != db.mutations {
		db.collectionTables = map[*CheckNode]*CollectionTable{}
		db.collectionTablesAt = db.mutations
	}
	if table, ok := db.collectionTables[group]; ok {
		return table
	}
	table := db.buildCollectionTable(group)
	db.collectionTables[group] = table
	return table
}

type collectionColumn struct {
	name    string
	cells   []dagaddress.DimensionFilter
	maxKeys int
	covered bool
}

func (db *DB) buildCollectionTable(group *CheckNode) *CollectionTable {
	matrix, err := dagaddress.Parse(group.Name)
	if err != nil || matrix.Matrix == "" || len(matrix.Query) != 0 {
		return nil
	}
	items := group.Children
	var columns []*collectionColumn
	byName := map[string]*collectionColumn{}
	var first *dagaddress.Address
	for i, item := range items {
		addr, err := dagaddress.Parse(item.Name)
		if err != nil || addr.Matrix != matrix.Matrix || len(addr.Query) == 0 {
			return nil
		}
		// The CLI group names only the matrix, even for absolute items.
		if first == nil {
			first = addr
		} else if addr.Workspace != first.Workspace || addr.Version != first.Version || !slices.Equal(addr.Types, first.Types) {
			return nil
		}
		for _, dim := range addr.DimensionFilters() {
			col := byName[dim.Dimension]
			if col == nil {
				col = &collectionColumn{name: dim.Dimension, cells: make([]dagaddress.DimensionFilter, len(items))}
				columns = append(columns, col)
				byName[dim.Dimension] = col
			}
			if col.cells[i].Dimension != "" {
				return nil // both present and absent
			}
			col.cells[i] = dim
			col.maxKeys = max(col.maxKeys, len(dim.Keys))
		}
	}
	columns = slices.DeleteFunc(columns, constantColumn)
	// With only one varying column, no test rollup can replace it.
	if len(columns) > 1 {
		db.markCoveredColumns(items, columns)
	}
	return distinctCollectionRows(items, columns)
}

func constantColumn(col *collectionColumn) bool {
	first := col.cells[0]
	for _, dim := range col.cells[1:] {
		if dim.Dimension != first.Dimension || dim.Absent != first.Absent || !slices.Equal(dim.Keys, first.Keys) {
			return false
		}
	}
	return true
}

// Once an item fails to report even one of a column's keys, no subsequent
// test can hide that column. Look up only the remaining candidates' keys,
// rather than indexing all names and suffixes of potentially thousands of tests.
func (db *DB) markCoveredColumns(items []*CheckNode, columns []*collectionColumn) {
	for _, col := range columns {
		// No reported test name represents an explicit absence or wildcard.
		col.covered = col.maxKeys > 0 && !slices.ContainsFunc(col.cells, func(cell dagaddress.DimensionFilter) bool {
			return cell.Dimension != "" && len(cell.Keys) == 0
		})
	}
	for i, item := range items {
		pending := map[string]bool{}
		for _, col := range columns {
			if col.covered {
				for _, key := range col.cells[i].Keys {
					pending[key] = true
				}
			}
		}
		if len(pending) == 0 {
			continue
		}
		coverKeys(db.TestViewForSpan(item.Span), pending)
		for _, col := range columns {
			for _, key := range col.cells[i].Keys {
				if pending[key] {
					col.covered = false
					break
				}
			}
		}
	}
}

// A suite named github.com/acme/app/pkg/one also covers the key pkg/one.
func coverKeys(view *TestView, pending map[string]bool) {
	cover := func(name string) {
		for name != "" {
			delete(pending, name)
			_, name, _ = strings.Cut(name, "/")
		}
	}
	// ByID includes the virtual suites that the test tree actually shows.
	// A nested case's suite attribute alone does not create a suite.
	for _, test := range view.ByID {
		cover(test.Name)
		if test.FullName != test.Name {
			cover(test.FullName)
		}
		if len(pending) == 0 {
			return
		}
	}
}

// Restore test-covered columns until the displayed rows are distinct,
// preferring shorter columns (a package before the list of tests in it).
func distinctCollectionRows(items []*CheckNode, columns []*collectionColumn) *CollectionTable {
	var hidden []*collectionColumn
	for _, col := range columns {
		if col.covered {
			hidden = append(hidden, col)
		}
	}
	slices.SortStableFunc(hidden, func(a, b *collectionColumn) int { return a.maxKeys - b.maxKeys })
	for {
		table := &CollectionTable{Rows: make(map[string]CollectionRow, len(items))}
		for _, col := range columns {
			if !col.covered {
				table.Columns = append(table.Columns, col.name)
			}
		}
		seen := map[string]bool{}
		for i, item := range items {
			var row CollectionRow
			var parts []string
			for _, col := range columns {
				if !col.covered {
					cell := col.cells[i]
					row.Cells = append(row.Cells, cell)
					parts = appendCellLabel(parts, cell)
				}
			}
			row.Label = strings.Join(parts, " ")
			if row.Label == "" || seen[row.Label] {
				break
			}
			seen[row.Label] = true
			table.Rows[item.Name] = row
		}
		if len(table.Rows) == len(items) {
			return table
		}
		if len(hidden) == 0 {
			// Different addresses with the same selectors: only the
			// original identities can safely tell them apart.
			for _, item := range items {
				table.Rows[item.Name] = CollectionRow{Label: item.Name}
			}
			table.Columns = nil
			return table
		}
		hidden[0].covered = false
		hidden = hidden[1:]
	}
}

func appendCellLabel(parts []string, cell dagaddress.DimensionFilter) []string {
	if cell.Dimension == "" {
		return parts
	}
	name := selectorLabel(cell.Dimension)
	switch {
	case cell.Absent:
		return append(parts, "!"+name)
	case len(cell.Keys) == 0:
		return append(parts, name)
	default:
		for _, key := range cell.Keys {
			parts = append(parts, name+"="+selectorLabel(key))
		}
		return parts
	}
}

func selectorLabel(s string) string {
	if s == "" || strings.ContainsAny(s, "!=\"\\") || strings.IndexFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || !unicode.IsPrint(r)
	}) >= 0 {
		return strconv.Quote(s)
	}
	return s
}
