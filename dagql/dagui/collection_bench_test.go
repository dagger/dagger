package dagui

import (
	"encoding/binary"
	"fmt"
	"testing"
	"time"

	"go.opentelemetry.io/otel/trace"
)

// benchSpanID numbers spans past the 256 testID can.
func benchSpanID(n int) SpanID {
	var id trace.SpanID
	binary.BigEndian.PutUint64(id[:], uint64(n)+1)
	return SpanID{SpanID: id}
}

// collectionBenchSnapshots is a live `dagger check` of a Go test collection:
// items Go packages, each reporting tests beneath an exec and, with
// selectTest, selecting the last of them, plus a span outside the collection
// whose updates touch nothing in it.
func collectionBenchSnapshots(items, tests int, selectTest bool) (snapshots []SpanSnapshot, group, unrelated, test SpanID) {
	next := 0
	alloc := func() SpanID {
		next++
		return benchSpanID(next)
	}
	span := func(id, parent SpanID, name string) SpanSnapshot {
		start := time.Unix(int64(len(snapshots)), 0)
		return SpanSnapshot{
			ID:        id,
			TraceID:   TraceID{TraceID: trace.TraceID{1}},
			Name:      name,
			StartTime: start,
			EndTime:   start.Add(time.Second),
			ParentID:  parent,
		}
	}
	root := alloc()
	s := span(root, SpanID{}, "dagger check")
	s.CheckName = "dagger check"
	snapshots = append(snapshots, s)
	group = alloc()
	s = span(group, root, "go/test")
	s.CheckName = "go/test"
	s.CheckCollectionGroup = true
	snapshots = append(snapshots, s)
	unrelated = alloc()
	snapshots = append(snapshots, span(unrelated, root, "unrelated"))
	for i := range items {
		pkg := fmt.Sprintf("pkg/p%d", i)
		addr := goTestItem(pkg)
		if selectTest {
			addr = goTestItem(pkg, fmt.Sprintf("TestP%d_%d", i, tests-1))
		}
		item := alloc()
		s := span(item, group, addr)
		s.CheckName = addr
		snapshots = append(snapshots, s)
		exec := alloc()
		snapshots = append(snapshots, span(exec, item, "exec go test"))
		for j := range tests {
			id := alloc()
			s := span(id, exec, fmt.Sprintf("TestP%d_%d", i, j))
			s.TestCaseName = s.Name
			s.TestSuiteName = "github.com/acme/app/" + pkg
			s.TestStatus = TestStatusSuccess
			snapshots = append(snapshots, s)
			test = id
		}
	}
	return snapshots, group, unrelated, test
}

// BenchmarkCollectionTable rebuilds a collection check's table after each
// DB mutation, as a live frontend does on every render: after one to a span
// outside the collection, and after one to a test in it. Its items select a
// package each, and with "test" one of its tests too, which the tests are
// consulted to hide.
func BenchmarkCollectionTable(b *testing.B) {
	const items, tests = 50, 200
	for _, shape := range []struct {
		name       string
		selectTest bool
	}{
		{"package", false},
		{"test", true},
	} {
		snapshots, groupID, unrelatedID, testID := collectionBenchSnapshots(items, tests, shape.selectTest)
		byID := map[SpanID]SpanSnapshot{}
		for _, s := range snapshots {
			byID[s.ID] = s
		}
		for _, bench := range []struct {
			name    string
			updated SpanID
		}{
			{"unrelated-update", unrelatedID},
			{"test-update", testID},
		} {
			b.Run(shape.name+"/"+bench.name, func(b *testing.B) {
				db := NewDB()
				db.ImportSnapshots(snapshots)
				group := db.Spans.Map[groupID]
				table := db.CollectionTable(group)
				if table == nil || len(table.Items) != items || len(table.Columns) != 1 || table.Columns[0] != "go-package" {
					b.Fatalf("table = %+v", table)
				}
				update := []SpanSnapshot{byID[bench.updated]}
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					b.StopTimer()
					db.ImportSnapshots(update)
					b.StartTimer()
					db.CollectionTable(group)
				}
			})
		}
	}
}
