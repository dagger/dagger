package dagui

import (
	"encoding/binary"
	"fmt"
	"testing"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/dagger/dagger/dagql/call/callpbv1"
)

// newLargeDB builds a DB of fanout^1 + ... + fanout^depth completed spans
// under a running root, returning the DB and the root's ID.
func newLargeDB(tb testing.TB, fanout, depth int) (*DB, SpanID) {
	return newLargeLinkedDB(tb, fanout, depth, 0)
}

// newLargeLinkedDB is newLargeDB with a cause link on every linkEvery'th
// span (none if 0), to the span created linkEvery spans before it -- usually
// in another subtree, like a resumed span linking to the call that created
// it. Every other linked span is a passthrough, like a lazy resume.
func newLargeLinkedDB(tb testing.TB, fanout, depth, linkEvery int) (*DB, SpanID) {
	tb.Helper()
	db := NewDB()
	traceID := TraceID{TraceID: trace.TraceID{1}}
	start := time.Unix(100, 0)
	var next uint64
	newID := func() SpanID {
		next++
		var id trace.SpanID
		binary.BigEndian.PutUint64(id[:], next)
		return SpanID{SpanID: id}
	}
	rootID := newID()
	snaps := []SpanSnapshot{{ID: rootID, TraceID: traceID, Name: "root", StartTime: start}}
	var ids []SpanID
	var grow func(parent SpanID, level int)
	grow = func(parent SpanID, level int) {
		for range fanout {
			id := newID()
			snap := SpanSnapshot{
				ID: id, TraceID: traceID, ParentID: parent, Name: "step",
				StartTime: start, EndTime: start.Add(time.Second),
			}
			if linkEvery > 0 && len(ids)%linkEvery == linkEvery-1 {
				snap.Links = []SpanLink{causeLink(ids[len(ids)-linkEvery+1])}
				snap.Passthrough = len(ids)%(2*linkEvery) == linkEvery-1
			}
			ids = append(ids, id)
			snaps = append(snaps, snap)
			if level+1 < depth {
				grow(id, level+1)
			}
		}
	}
	grow(rootID, 0)
	db.ImportSnapshots(snaps)
	db.SetPrimarySpan(rootID)
	return db, rootID
}

// newAgentDB builds the shape of a long `dagger agent` session as the TUI
// sees it: a running host span with `turns` conversation turns, each a user
// prompt and an assistant reply, with a tool call parented under the reply
// that hides fanout^1 + ... + fanout^depth completed spans of work. The
// conversation is promoted onto the host, which is marked passthrough, as
// frontendPretty.promoteConversationLocked does, so a view zoomed to the host
// lists the revealed turns.
func newAgentDB(tb testing.TB, turns, fanout, depth int) (*DB, SpanID) {
	tb.Helper()
	db := NewDB()
	traceID := TraceID{TraceID: trace.TraceID{1}}
	start := time.Unix(100, 0)
	var next uint64
	newID := func() SpanID {
		next++
		var id trace.SpanID
		binary.BigEndian.PutUint64(id[:], next)
		return SpanID{SpanID: id}
	}
	at := func() time.Time {
		return start.Add(time.Duration(next) * time.Microsecond)
	}
	hostID := newID()
	snaps := []SpanSnapshot{{ID: hostID, TraceID: traceID, Name: "agent", StartTime: start}}
	var grow func(parent SpanID, level int)
	grow = func(parent SpanID, level int) {
		for range fanout {
			id := newID()
			snaps = append(snaps, SpanSnapshot{
				ID: id, TraceID: traceID, ParentID: parent, Name: "step",
				StartTime: at(), EndTime: at().Add(time.Second),
			})
			if level+1 < depth {
				grow(id, level+1)
			}
		}
	}
	for range turns {
		promptID := newID()
		snaps = append(snaps, SpanSnapshot{
			ID: promptID, TraceID: traceID, ParentID: hostID, Name: "prompt",
			LLMRole: "user", Message: "do the thing",
			StartTime: at(), EndTime: at(),
		})
		replyID := newID()
		snaps = append(snaps, SpanSnapshot{
			ID: replyID, TraceID: traceID, ParentID: hostID, Name: "reply",
			LLMRole: "assistant", Message: "on it",
			StartTime: at(), EndTime: at().Add(time.Minute),
		})
		toolID := newID()
		snaps = append(snaps, SpanSnapshot{
			ID: toolID, TraceID: traceID, ParentID: replyID, Name: "tool",
			LLMRole: "assistant", LLMTool: "run",
			StartTime: at(), EndTime: at().Add(time.Minute),
		})
		grow(toolID, 0)
	}
	db.ImportSnapshots(snaps)
	db.SetPrimarySpan(hostID)
	host := db.Spans.Map[hostID]
	db.PromoteConversationTo(host)
	host.Passthrough = true
	return db, hostID
}

// newCallsDB builds a trace of call spans for same-shape collapse: under a
// running root, a tree fanout wide and depth deep, each span a call beneath
// a passthrough "POST /query" of its own (as the CLI's calls are), on a
// receiver of its own. Siblings take shapes fields at a time, round robin,
// so a list of n siblings holds n/shapes members of each shape.
func newCallsDB(tb testing.TB, fanout, depth, shapes int) (*DB, SpanID) {
	tb.Helper()
	db := NewDB()
	traceID := TraceID{TraceID: trace.TraceID{1}}
	start := time.Unix(100, 0)
	var next uint64
	newID := func() SpanID {
		next++
		var id trace.SpanID
		binary.BigEndian.PutUint64(id[:], next)
		return SpanID{SpanID: id}
	}
	db.addCall("list", &callpbv1.Call{Digest: "list", Field: "items", Type: &callpbv1.Type{Elem: &callpbv1.Type{NamedType: "Item"}}})
	rootID := newID()
	snaps := []SpanSnapshot{{ID: rootID, TraceID: traceID, Name: "root", StartTime: start}}
	var grow func(parent SpanID, level int)
	grow = func(parent SpanID, level int) {
		for i := range fanout {
			queryID := newID()
			snaps = append(snaps, SpanSnapshot{
				ID: queryID, TraceID: traceID, ParentID: parent, Name: "POST /query",
				StartTime: start, EndTime: start.Add(time.Second), Passthrough: true,
			})
			id := newID()
			item := fmt.Sprintf("item%d", next)
			db.addCall(item, &callpbv1.Call{Digest: item, ReceiverDigest: "list", Field: "items", Nth: int64(i + 1), Type: &callpbv1.Type{NamedType: "Item"}})
			digest := fmt.Sprintf("call%d", next)
			field := fmt.Sprintf("f%d", i%shapes)
			db.addCall(digest, &callpbv1.Call{Digest: digest, ReceiverDigest: item, Field: field, Type: &callpbv1.Type{NamedType: "Item"}})
			snaps = append(snaps, SpanSnapshot{
				ID: id, TraceID: traceID, ParentID: queryID, Name: "Item." + field, CallDigest: digest,
				StartTime: start, EndTime: start.Add(time.Second),
			})
			if level+1 < depth {
				grow(id, level+1)
			}
		}
	}
	grow(rootID, 0)
	db.ImportSnapshots(snaps)
	db.SetPrimarySpan(rootID)
	return db, rootID
}

// BenchmarkCollapseRowsView measures a view rebuild over large sibling lists
// of calls and a deep tree of them, without same-shape collapse ("off") and
// with it ("on"). expanded expands every completed row, so the rebuild
// builds (and collapses) every list.
func BenchmarkCollapseRowsView(b *testing.B) {
	for _, shape := range []struct {
		name                  string
		fanout, depth, shapes int
	}{
		{"wide", 10000, 1, 1000}, // 10k siblings, 1k shapes of 10
		{"wide-1shape", 10000, 1, 1},
		{"deep", 10, 5, 2}, // ~111k calls, lists of 10 in 2 shapes
	} {
		db, rootID := newCallsDB(b, shape.fanout, shape.depth, shape.shapes)
		for _, expanded := range []bool{false, true} {
			for _, mode := range []string{"off", "on", "on-open"} {
				if mode == "on-open" && !expanded {
					continue
				}
				name := shape.name
				if expanded {
					name += "/expanded"
				}
				name += "/" + mode
				b.Run(name, func(b *testing.B) {
					opts := FrontendOpts{
						ZoomedSpan:        rootID,
						Verbosity:         ShowCompletedVerbosity,
						GCThreshold:       time.Hour,
						ExpandCompleted:   expanded,
						CollapseSameShape: mode != "off",
					}
					if mode == "on-open" {
						// every group open too: the rows "off" shows, and
						// the groups'
						opts.SpanExpanded = map[SpanID]bool{}
						var open func([]*TraceTree)
						open = func(trees []*TraceTree) {
							for _, tree := range trees {
								if tree.Group != nil {
									opts.SpanExpanded[tree.Span.ID] = true
								}
								open(tree.Children)
							}
						}
						open(db.rowsView(opts, false).Body)
					}
					for b.Loop() {
						db.RowsView(opts).Rows(opts)
					}
					view := db.RowsView(opts)
					b.ReportMetric(float64(len(view.BySpan)), "trees/op")
					b.ReportMetric(float64(len(view.Rows(opts).Order)), "rows/op")
				})
			}
		}
	}
}

// BenchmarkRowsView measures a view rebuild: RowsView and its Rows. It
// reports how many trees the rebuild builds against how many rows it shows.
func BenchmarkRowsView(b *testing.B) {
	db, rootID := newLargeDB(b, 10, 5) // ~111k spans
	opts := FrontendOpts{Verbosity: ShowCompletedVerbosity, GCThreshold: time.Hour}
	run := func(b *testing.B, db *DB, opts FrontendOpts) {
		for b.Loop() {
			db.RowsView(opts).Rows(opts)
		}
		view := db.RowsView(opts)
		b.ReportMetric(float64(len(view.BySpan)), "trees/op")
		b.ReportMetric(float64(len(view.Rows(opts).Order)), "rows/op")
	}
	b.Run("all", func(b *testing.B) {
		run(b, db, opts)
	})
	b.Run("zoomed", func(b *testing.B) {
		opts := opts
		opts.ZoomedSpan = rootID
		run(b, db, opts)
	})
	b.Run("linked", func(b *testing.B) {
		db, rootID := newLargeLinkedDB(b, 10, 5, 20)
		opts := opts
		opts.ZoomedSpan = rootID
		run(b, db, opts)
	})
	b.Run("agent", func(b *testing.B) {
		db, hostID := newAgentDB(b, 100, 10, 3) // ~111k spans
		opts := opts
		opts.ZoomedSpan = hostID
		run(b, db, opts)
	})
}
