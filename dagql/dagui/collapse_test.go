package dagui

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/dagger/dagger/dagql/call/callpbv1"
)

// collapseTrace builds traces shaped like a collection check's: a check
// span whose children are passthrough "POST /query" spans, each holding a
// call.
type collapseTrace struct {
	t     *testing.T
	db    *DB
	snaps []SpanSnapshot
	next  int
	start time.Time
}

// collapseCheckID is the check span's snapshot index.
const collapseCheckID = 0

var collapseCheckSpanID = walkTestSpanID(1)

func newCollapseTrace(t *testing.T) *collapseTrace {
	ct := &collapseTrace{t: t, db: NewDB(), next: 100, start: time.Unix(100, 0)}
	for _, c := range []*callpbv1.Call{
		{Digest: "ws", Field: "currentWorkspace", Type: nthNamed("Workspace")},
		{Digest: "items", ReceiverDigest: "ws", Field: "__evaluationItems", Type: nthListOf(nthNamed("Artifact"))},
		{Digest: "other", Field: "other", Type: nthNamed("Other")},
	} {
		ct.db.addCall(c.Digest, c)
	}
	ct.snaps = append(ct.snaps, SpanSnapshot{
		ID: collapseCheckSpanID, TraceID: TraceID{TraceID: trace.TraceID{1}},
		Name: "check", StartTime: ct.start, EndTime: ct.start.Add(time.Hour),
	})
	return ct
}

// item adds the nth element of the items list, returning its digest.
func (ct *collapseTrace) item(n int) string {
	digest := fmt.Sprintf("item%d", n)
	ct.db.addCall(digest, &callpbv1.Call{
		Digest: digest, ReceiverDigest: "items", Field: "__evaluationItems",
		Nth: int64(n), Type: nthNamed("Artifact"),
	})
	return digest
}

// call adds a call span under a passthrough "POST /query" beneath the span
// at snapshot index parent, returning its snapshot's index.
func (ct *collapseTrace) call(parent int, receiver, field string, args ...*callpbv1.Argument) int {
	query := ct.span(parent, "POST /query")
	ct.snaps[query].Passthrough = true
	idx := ct.span(query, "Artifact."+field)
	digest := fmt.Sprintf("call%d", idx)
	ct.db.addCall(digest, &callpbv1.Call{
		Digest: digest, ReceiverDigest: receiver, Field: field, Args: args, Type: nthNamed("Node"),
	})
	ct.snaps[idx].CallDigest = digest
	return idx
}

// callIn adds a call span named Type.field right beneath the span at
// snapshot index parent, returning its snapshot's index.
func (ct *collapseTrace) callIn(parent int, name, receiver, field string) int {
	idx := ct.span(parent, name)
	digest := fmt.Sprintf("call%d", idx)
	ct.db.addCall(digest, &callpbv1.Call{
		Digest: digest, ReceiverDigest: receiver, Field: field, Type: nthNamed("Check"),
	})
	ct.snaps[idx].CallDigest = digest
	return idx
}

// span adds a plain span beneath the span at snapshot index parent,
// returning its snapshot's index.
func (ct *collapseTrace) span(parent int, name string) int {
	ct.next++
	at := ct.start.Add(time.Duration(ct.next) * time.Millisecond)
	ct.snaps = append(ct.snaps, SpanSnapshot{
		ID: walkTestSpanID(ct.next), TraceID: TraceID{TraceID: trace.TraceID{1}},
		ParentID: ct.snaps[parent].ID, Name: name,
		StartTime: at, EndTime: at.Add(time.Second),
	})
	return len(ct.snaps) - 1
}

func (ct *collapseTrace) importAll() *DB {
	ct.db.ImportSnapshots(ct.snaps)
	ct.db.SetPrimarySpan(collapseCheckSpanID)
	return ct.db
}

func collapseOpts() FrontendOpts {
	return FrontendOpts{
		ZoomedSpan:        collapseCheckSpanID,
		Verbosity:         ShowCompletedVerbosity,
		GCThreshold:       time.Hour,
		CollapseSameShape: true,
	}
}

// describeCollapsed describes a view's top level, groups with their
// members.
func describeCollapsed(view *RowsView) string {
	var out []string
	for _, tree := range view.Body {
		if tree.Group == nil {
			out = append(out, tree.Span.Name)
			continue
		}
		var members []string
		for _, child := range tree.Children {
			members = append(members, child.Span.Name+"@"+child.Span.CallDigest)
		}
		out = append(out, fmt.Sprintf("%s×%d[%s]", tree.Span.Name, len(tree.Children), strings.Join(members, " ")))
	}
	return strings.Join(out, ", ")
}

func mustShape(t *testing.T, db *DB, id SpanID) uint64 {
	t.Helper()
	shape, ok := db.shapeOf(db.Spans.Map[id])
	require.True(t, ok)
	return shape
}

func strArg(name, value string) *callpbv1.Argument {
	return nthStringArg(name, value)
}

func TestCollapseShapeKeys(t *testing.T) {
	ct := newCollapseTrace(t)
	item1, item2 := ct.item(1), ct.item(2)
	same1 := ct.call(collapseCheckID, item1, "value", strArg("x", "a"))
	same2 := ct.call(collapseCheckID, item2, "value", strArg("x", "a"))
	otherArg := ct.call(collapseCheckID, item1, "value", strArg("x", "b"))
	otherField := ct.call(collapseCheckID, item1, "other")
	otherType := ct.call(collapseCheckID, "other", "value", strArg("x", "a"))
	noReceiver := ct.call(collapseCheckID, "", "value", strArg("x", "a"))
	unknownReceiver := ct.call(collapseCheckID, "missing", "value", strArg("x", "a"))
	db := ct.importAll()
	shape := func(i int) (uint64, bool) {
		return db.shapeOf(db.Spans.Map[ct.snaps[i].ID])
	}

	s1, ok := shape(same1)
	require.True(t, ok)
	s2, ok := shape(same2)
	require.True(t, ok)
	require.Equal(t, s1, s2, "same call on another receiver of the same type: same shape")
	for name, i := range map[string]int{"arg": otherArg, "field": otherField, "receiver type": otherType} {
		s, ok := shape(i)
		require.True(t, ok, name)
		require.NotEqual(t, s1, s, "a different %s is a different shape", name)
	}
	_, ok = shape(noReceiver)
	require.False(t, ok, "a call without a receiver has no shape")
	s, ok := shape(unknownReceiver)
	require.True(t, ok, "a call on an unknown receiver is typed from its name")
	require.Equal(t, s1, s, "Artifact.value on an unknown receiver")
	// memoized until the receiver arrives, then typed by it
	require.Contains(t, db.shapes, ct.snaps[unknownReceiver].CallDigest)
	db.addCall("missing", &callpbv1.Call{Digest: "missing", Field: "missing", Type: nthNamed("Other")})
	require.NotContains(t, db.shapes, ct.snaps[unknownReceiver].CallDigest)
	s, ok = shape(unknownReceiver)
	require.True(t, ok)
	require.Equal(t, mustShape(t, db, ct.snaps[otherType].ID), s, "Artifact.value on an Other")

	// args compare by value, not by message identity
	a := callShape(nthNamed("T"), &callpbv1.Call{Field: "f", Args: []*callpbv1.Argument{strArg("x", "a"), strArg("y", "b")}})
	b := callShape(nthNamed("T"), &callpbv1.Call{Field: "f", Args: []*callpbv1.Argument{strArg("x", "a"), strArg("y", "b")}})
	c := callShape(nthNamed("T"), &callpbv1.Call{Field: "f", Args: []*callpbv1.Argument{strArg("x", "ab")}})
	d := callShape(nthNamed("T"), &callpbv1.Call{Field: "f", Args: []*callpbv1.Argument{strArg("x", "a"), strArg("y", "")}})
	require.Equal(t, a, b)
	require.NotEqual(t, a, c)
	require.NotEqual(t, a, d)
	require.NotEqual(t,
		callShape(nthNamed("T"), &callpbv1.Call{Field: "f", Nth: 1}),
		callShape(nthNamed("T"), &callpbv1.Call{Field: "f", Nth: 2}),
		"an element's index is part of its shape")
	require.NotEqual(t,
		callShape(nthListOf(nthNamed("T")), &callpbv1.Call{Field: "f"}),
		callShape(nthNamed("T"), &callpbv1.Call{Field: "f"}))
}

func TestCollapseWaitsForExactCall(t *testing.T) {
	ct := newCollapseTrace(t)
	item := ct.item(1)
	creator := ct.call(collapseCheckID, item, "value", strArg("x", "a"))
	ct.snaps[creator].Output = "late"
	idx := ct.span(collapseCheckID, "Artifact.value")
	ct.snaps[idx].CallDigest = "late"
	db := ct.importAll()
	span := db.Spans.Map[ct.snaps[idx].ID]
	require.Equal(t, ct.snaps[creator].CallDigest, span.Call().GetDigest())
	_, ok := db.shapeOf(span)
	require.False(t, ok, "a creator's arguments aren't necessarily the call's")
	db.addCall("late", &callpbv1.Call{Digest: "late", ReceiverDigest: item, Field: "value", Args: []*callpbv1.Argument{strArg("x", "b")}})
	require.NotEqual(t, mustShape(t, db, ct.snaps[creator].ID), mustShape(t, db, span.ID))
}

func TestCollapseThreshold(t *testing.T) {
	for n := 1; n <= 4; n++ {
		ct := newCollapseTrace(t)
		for i := range n {
			ct.call(collapseCheckID, ct.item(i+1), "value")
		}
		db := ct.importAll()
		view := db.RowsView(collapseOpts())
		groups := 0
		for _, tree := range view.Body {
			if tree.Group != nil {
				groups++
				require.Len(t, tree.Children, n)
			}
		}
		if n < SameShapeThreshold {
			require.Zero(t, groups, "%d siblings stay separate", n)
			require.Len(t, view.Body, n)
		} else {
			require.Equal(t, 1, groups, "%d siblings collapse", n)
			require.Len(t, view.Body, 1)
		}
	}
}

func TestCollapseNonAdjacent(t *testing.T) {
	ct := newCollapseTrace(t)
	ct.span(collapseCheckID, "first")
	v1 := ct.call(collapseCheckID, ct.item(1), "value")
	ct.span(collapseCheckID, "item a")
	p1 := ct.call(collapseCheckID, ct.item(1), "pass")
	v2 := ct.call(collapseCheckID, ct.item(2), "value")
	ct.span(collapseCheckID, "item b")
	p2 := ct.call(collapseCheckID, ct.item(2), "pass")
	v3 := ct.call(collapseCheckID, ct.item(3), "value")
	ct.span(collapseCheckID, "item c")
	p3 := ct.call(collapseCheckID, ct.item(3), "pass")
	db := ct.importAll()
	digest := func(i int) string { return ct.snaps[i].CallDigest }
	require.Equal(t,
		fmt.Sprintf("first, Artifact.value×3[Artifact.value@%s Artifact.value@%s Artifact.value@%s], item a, Artifact.pass×3[Artifact.pass@%s Artifact.pass@%s Artifact.pass@%s], item b, item c",
			digest(v1), digest(v2), digest(v3), digest(p1), digest(p2), digest(p3)),
		describeCollapsed(db.RowsView(collapseOpts())))

	// the members' trees are their home trees, beneath the group
	view := db.RowsView(collapseOpts())
	member := db.Spans.Map[ct.snaps[v2].ID]
	home := view.HomeTree(member)
	require.NotNil(t, home)
	require.Equal(t, member, home.Span)
	require.NotNil(t, home.Parent.Group)
	require.Equal(t, home, view.BySpan[member.ID])

	// collapsed by default, even where completed rows expand
	opts := collapseOpts()
	opts.Verbosity = ExpandCompletedVerbosity
	rows := db.RowsView(opts).Rows(opts)
	require.Len(t, rows.Order, 6)
	group := rows.Order[1]
	require.NotNil(t, group.Group)
	require.True(t, group.HasChildren)
	require.False(t, group.Expanded)
	require.Equal(t, 3, group.Group.Counts.Succeeded)

	// expanding it shows the members as rows of their own
	opts.SpanExpanded = map[SpanID]bool{group.Span.ID: true}
	rows = db.RowsView(opts).Rows(opts)
	require.Len(t, rows.Order, 9)
	require.Equal(t, member.ID, rows.Order[3].Span.ID)
	require.Equal(t, 1, rows.Order[3].Depth)
	require.Equal(t, group.Span.ID, rows.Order[3].Parent.Span.ID)
	require.Equal(t, rows.Order[3], rows.BySpan[member.ID])
	require.Equal(t, rows.Order[1], rows.BySpan[group.Span.ID])
}

func TestCollapseChainEnds(t *testing.T) {
	// Each item's Check.pass chains onto the item's run, beside it under a
	// "POST /query" of their own, as a collection check's CLI reads each
	// item's verdict.
	ct := newCollapseTrace(t)
	for i := range 3 {
		query := ct.span(collapseCheckID, "POST /query")
		ct.snaps[query].Passthrough = true
		run := ct.callIn(query, "Artifact.run", ct.item(i+1), "run")
		ct.callIn(query, "Check.pass", ct.snaps[run].CallDigest, "pass")
	}
	db := ct.importAll()

	// without collapse: run, then .pass chained onto it, for each item
	opts := collapseOpts()
	opts.CollapseSameShape = false
	require.Equal(t,
		"Artifact.run chained=false final=false, Check.pass chained=true final=true, "+
			"Artifact.run chained=false final=false, Check.pass chained=true final=true, "+
			"Artifact.run chained=false final=false, Check.pass chained=true final=true",
		describeSiblings(db.RowsView(opts).Body))

	// with it: the runs, which a chain continues from, stay as they are,
	// and end their chains now; the .pass calls that ended them collapse
	view := db.RowsView(collapseOpts())
	require.Equal(t,
		"Artifact.run chained=false final=true, Check.pass chained=false final=true, "+
			"Artifact.run chained=false final=true, Artifact.run chained=false final=true",
		describeSiblings(view.Body))
	group := view.Body[1]
	require.NotNil(t, group.Group)
	require.Len(t, group.Children, 3)
	for _, member := range group.Children {
		require.False(t, member.Chained)
		require.True(t, member.Final)
	}
}

func TestCollapseNotCandidates(t *testing.T) {
	for name, mark := range map[string]func(*SpanSnapshot){
		"check":       func(s *SpanSnapshot) { s.CheckName = "c" },
		"generator":   func(s *SpanSnapshot) { s.GeneratorName = "g" },
		"test":        func(s *SpanSnapshot) { s.TestCaseName = "t" },
		"message":     func(s *SpanSnapshot) { s.Message = "hi" },
		"encapsulate": func(s *SpanSnapshot) { s.Encapsulate = true },
		"rollup":      func(s *SpanSnapshot) { s.RollUpSpans = true },
		"no call":     func(s *SpanSnapshot) { s.CallDigest = "" },
	} {
		t.Run(name, func(t *testing.T) {
			ct := newCollapseTrace(t)
			for i := range 4 {
				idx := ct.call(collapseCheckID, ct.item(i+1), "value")
				if i > 0 {
					mark(&ct.snaps[idx])
				}
			}
			db := ct.importAll()
			for _, tree := range db.RowsView(collapseOpts()).Body {
				require.Nil(t, tree.Group)
			}
		})
	}
}

func TestCollapsePreservesProgressRollup(t *testing.T) {
	ct := newCollapseTrace(t)
	for i := range 3 {
		idx := ct.call(collapseCheckID, ct.item(i+1), "value")
		ct.span(idx, "transfer")
	}
	db := ct.importAll()
	db.IngestProgress(ct.snaps[len(ct.snaps)-1].ID, "download", 42, 100, "B")
	require.Len(t, db.RowsView(collapseOpts()).Body, 3)
}

func TestCollapseFailureSurfaces(t *testing.T) {
	ct := newCollapseTrace(t)
	var members []int
	for i := range 4 {
		members = append(members, ct.call(collapseCheckID, ct.item(i+1), "value"))
	}
	failed := members[2]
	origin := ct.span(failed, "withExec")
	ct.snaps[failed].Status = sdktrace.Status{Code: codes.Error, Description: "boom"}
	ct.snaps[origin].Status = sdktrace.Status{Code: codes.Error, Description: "exit code: 1"}
	db := ct.importAll()
	failedSpan := db.Spans.Map[ct.snaps[failed].ID]
	originSpan := db.Spans.Map[ct.snaps[origin].ID]
	failedSpan.AddErrorOrigin(originSpan)

	opts := collapseOpts()
	view := db.RowsView(opts)
	require.Len(t, view.Body, 1)
	group := view.Body[0]
	require.NotNil(t, group.Group)
	require.Equal(t, GroupCounts{Failed: 1, Succeeded: 3}, group.Group.Counts)
	require.True(t, group.Span.IsFailedOrCausedFailure(), "a failed member fails the group")
	require.False(t, group.Span.IsFailed(), "the group didn't fail itself")
	require.Equal(t, []*Span{originSpan}, group.Span.ErrorOrigins.Spans(), "the group leads to its members' error origins")

	// the group opens by itself, showing the failed member and its origin
	rows := view.Rows(opts)
	require.True(t, rows.BySpan[group.Span.ID].Expanded)
	require.NotNil(t, rows.BySpan[failedSpan.ID], "the failed member shows")
	require.NotNil(t, view.HomeTree(originSpan), "its error origin has a home")

	// While another effect is running, count the member once but keep
	// showing the failure and its cause.
	failedSpan.Activity.EarliestRunning = failedSpan.StartTime
	group = db.RowsView(opts).Body[0]
	require.Equal(t, GroupCounts{Running: 1, Succeeded: 3}, group.Group.Counts)
	require.True(t, group.IsExpanded(opts))
	require.True(t, group.Span.ErrorOrigins.Has(originSpan.ID))

	// collapsed by hand, it still leads to the origin
	opts.SpanExpanded = map[SpanID]bool{group.Span.ID: false}
	rows = db.RowsView(opts).Rows(opts)
	require.False(t, rows.BySpan[group.Span.ID].Expanded)
	require.Nil(t, rows.BySpan[failedSpan.ID])
	require.True(t, rows.BySpan[group.Span.ID].Span.ErrorOrigins.Has(originSpan.ID))

	// a failed member without origins of its own is the origin
	ct = newCollapseTrace(t)
	for i := range 3 {
		idx := ct.call(collapseCheckID, ct.item(i+1), "value")
		if i == 1 {
			ct.snaps[idx].Status = sdktrace.Status{Code: codes.Error}
			failed = idx
		}
	}
	db = ct.importAll()
	group = db.RowsView(collapseOpts()).Body[0]
	require.Equal(t, []*Span{db.Spans.Map[ct.snaps[failed].ID]}, group.Span.ErrorOrigins.Spans())
}

func TestCollapseLiveArrival(t *testing.T) {
	ct := newCollapseTrace(t)
	ct.snaps[collapseCheckID].EndTime = time.Time{} // still running
	for i := range 3 {
		ct.call(collapseCheckID, ct.item(i+1), "value")
	}
	db := ct.importAll()
	opts := collapseOpts()
	view := db.RowsView(opts)
	require.Len(t, view.Body, 1)
	group := view.Body[0]
	id := group.Span.ID
	require.False(t, group.IsRunningOrChildRunning)
	start, end := group.Span.StartTime, group.Span.EndTime
	require.True(t, end.After(start))
	require.Equal(t, end.Sub(start), group.Span.Activity.Duration(time.Now()),
		"a group lasts from its first member's start to its last one's end")

	// a fourth member arrives, still running, then another span
	n := len(ct.snaps)
	member := ct.call(collapseCheckID, ct.item(4), "value")
	ct.snaps[member].EndTime = time.Time{}
	ct.span(collapseCheckID, "item")
	db.ImportSnapshots(ct.snaps[n:])
	opts.SpanExpanded = map[SpanID]bool{id: true}
	view = db.RowsView(opts)
	require.Len(t, view.Body, 2)
	group = view.Body[0]
	require.Equal(t, id, group.Span.ID, "the group keeps its identity as members join")
	require.Len(t, group.Children, 4)
	require.Equal(t, GroupCounts{Running: 1, Succeeded: 3}, group.Group.Counts)
	require.True(t, group.IsRunningOrChildRunning)
	require.True(t, group.Span.IsRunning())
	rows := view.Rows(opts)
	require.True(t, rows.BySpan[id].Expanded, "its expansion carries over")
	require.Len(t, rows.Order, 6)

	// it finishes
	ct.snaps[member].EndTime = ct.snaps[member].StartTime.Add(time.Minute)
	db.ImportSnapshots([]SpanSnapshot{ct.snaps[member]})
	group = db.RowsView(opts).Body[0]
	require.Equal(t, id, group.Span.ID)
	require.False(t, group.Span.IsRunning())
	require.Equal(t, ct.snaps[member].EndTime, group.Span.EndTime)
	require.Equal(t, GroupCounts{Succeeded: 4}, group.Group.Counts)
}

func TestCollapseOptOut(t *testing.T) {
	ct := newCollapseTrace(t)
	for i := range 5 {
		ct.call(collapseCheckID, ct.item(i+1), "value")
	}
	db := ct.importAll()
	opts := collapseOpts()
	opts.CollapseSameShape = false
	view := db.RowsView(opts)
	require.Len(t, view.Body, 5)
	for _, tree := range view.Body {
		require.Nil(t, tree.Group)
	}
	require.Empty(t, db.shapes, "nothing is keyed without the option")

	// nor in debug mode, which shows everything as it is
	opts = collapseOpts()
	opts.Debug = true
	for _, tree := range db.RowsView(opts).Body {
		require.Nil(t, tree.Group)
	}
}

func TestCollapseNested(t *testing.T) {
	// groups form in any sibling list, top level or beneath a group's
	// member
	ct := newCollapseTrace(t)
	var parents []int
	for i := range 3 {
		parents = append(parents, ct.call(collapseCheckID, ct.item(i+1), "value"))
	}
	for _, parent := range parents {
		for i := range 3 {
			ct.call(parent, ct.item(10+i), "pass")
		}
	}
	db := ct.importAll()
	opts := collapseOpts()
	view := db.RowsView(opts)
	require.Len(t, view.Body, 1)
	var ids []SpanID
	for _, member := range view.Body[0].ChildTrees() {
		children := member.ChildTrees()
		require.Len(t, children, 1)
		require.NotNil(t, children[0].Group)
		require.Equal(t, member, children[0].Parent)
		ids = append(ids, children[0].Span.ID)
	}
	require.NotEqual(t, ids[0], ids[1], "a group's ID is its parent's too")
}

func TestGroupReceiver(t *testing.T) {
	ct := newCollapseTrace(t)
	for i := range 3 {
		ct.call(collapseCheckID, ct.item(i+1), "value")
	}
	for range 3 {
		ct.call(collapseCheckID, ct.item(7), "pass")
	}
	for range 3 {
		ct.call(collapseCheckID, "other", "other")
	}
	db := ct.importAll()
	var got []string
	for _, tree := range db.RowsView(collapseOpts()).Body {
		require.NotNil(t, tree.Group)
		got = append(got, db.GroupReceiver(tree.Group))
	}
	require.Equal(t, []string{"__evaluationItems[*]", "__evaluationItems[7]", ""}, got)
}
