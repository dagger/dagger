package dagui

import (
	"encoding/binary"
	"strconv"
	"time"

	"github.com/zeebo/xxh3"
	"google.golang.org/protobuf/proto"

	"github.com/dagger/dagger/dagql/call/callpbv1"
)

// Same-shape collapse (FrontendOpts.CollapseSameShape) folds sibling call
// spans that make the same call on different receivers into one row: the 12
// Artifact.value calls a collection check makes, one per item, read as
// Artifact.value ×12. The row expands to its members, which render as the
// rows they'd be without it.
//
// A group forms within one sibling list as the walk builds it (see
// spanWalker.collapse), after passthrough spans are flattened: the 12 calls
// each sit under a passthrough "POST /query" of their own, but share the
// list their parent's tree holds. Its members needn't be adjacent: the group
// takes the first member's place, and the members keep their order within
// it.
//
// A span is a member candidate when it reports a call on a receiver and is
// nothing else the tree treats specially: see collapsible. Its shape is the
// receiver's type, the field, and the arguments, compared by value (see
// DB.shapeOf), so calls differing in an argument never share a row.
//
// The group's row is anchored on a span of its own: a synthetic span that
// isn't in the DB, whose ID derives from the parent the list belongs to and
// the shape. Everything a frontend keys by span ID -- expansion, focus, the
// rows' BySpan -- then works for the group as for any row, and keeps working
// as live members join it, since they don't change its ID. Its status
// aggregates its members' (see fillGroupSpan), and a member's failure always
// shows: the group fails with it, opens by itself (see TraceTree.IsExpanded),
// and carries the failed members' error origins.
//
// A live group can still dissolve: a call that a later call chains onto
// isn't a candidate (see collapsible), so the item runs a collection check
// makes may read as one row until each item's Check.pass arrives and
// chains onto its run. The runs then show on their own, and the passes
// form a group of their own, under another ID: whatever was opened or
// focused on the first group stays with its ID, which no row has anymore.

// SameShapeThreshold is how many siblings of a shape it takes to collapse
// them: a pair stays two rows, since a ×2 row saves one line and hides a
// name.
const SameShapeThreshold = 3

// SpanGroup is a group of same-shape sibling spans collapsed into one row
// (see FrontendOpts.CollapseSameShape). Its tree's Span is the group's own
// synthetic span; its members' trees are the tree's Children.
type SpanGroup struct {
	// Call is the call the members share the shape of: the first member's.
	Call *callpbv1.Call
	// Members are the grouped spans, in sibling order.
	Members []*Span
	// Counts tally the members by status.
	Counts GroupCounts
}

// GroupCounts tally a group's members by the status their own rows show,
// each member counted once, in the precedence of a row's status icon:
// running, cached, canceled, failed, pending, then succeeded.
type GroupCounts struct {
	Running, Cached, Canceled, Failed, Pending, Succeeded int
}

// Done is the number of members that are no longer running or pending.
func (counts GroupCounts) Done() int {
	return counts.Cached + counts.Canceled + counts.Failed + counts.Succeeded
}

// memberStatus is a member's status, as GroupCounts tallies it.
type memberStatus uint8

const (
	memberSucceeded memberStatus = iota
	memberRunning
	memberCached
	memberCanceled
	memberFailed
	memberPending
)

func statusOf(span *Span) memberStatus {
	switch {
	case span.IsRunningOrEffectsRunning():
		return memberRunning
	case span.IsCached():
		return memberCached
	case span.IsCanceled():
		return memberCanceled
	case span.IsFailedOrCausedFailure():
		return memberFailed
	case span.IsPending():
		return memberPending
	default:
		return memberSucceeded
	}
}

func (counts *GroupCounts) add(status memberStatus) {
	switch status {
	case memberRunning:
		counts.Running++
	case memberCached:
		counts.Cached++
	case memberCanceled:
		counts.Canceled++
	case memberFailed:
		counts.Failed++
	case memberPending:
		counts.Pending++
	default:
		counts.Succeeded++
	}
}

// collapsible reports whether tree can join a same-shape group. Rows that
// mean something on their own, or render specially, never do: checks,
// generators, tests, services, agents and conversation messages (each
// surfaced on its own), spans that encapsulate, reveal, or roll up what's
// beneath them, progress rows, and calls a later call chains onto (which
// would break its chain). The end of a chain can: Check.pass on the item's
// Check, say, which then ends its own chain (see group). Spans with logs of
// their own can too: open the group, then a member, to see its logs.
func collapsible(tree *TraceTree) bool {
	span := tree.Span
	if span.CallDigest == "" || tree.revealedCopy || !tree.Final ||
		tree.RevealedChildren || span.Reveal || span.Encapsulate ||
		span.RollUpSpans || span.RollUpLogs || span.Message != "" ||
		span.IsSurfacedKind() || span.HasProgress() || span.ProgressSpans.Len() > 0 {
		return false
	}
	return true
}

// shapeOf returns the shape of the call span reports, and false if it has
// none: no call, or a call without a receiver. Shapes are memoized by call
// digest, which pins the call down.
//
// A receiver this client hasn't seen -- a trace loaded from Cloud holds the
// calls with spans of their own, not the list elements they're called on --
// is typed from the span's Type.field name. That shape is memoized until
// the exact receiver payload arrives.
func (db *DB) shapeOf(span *Span) (uint64, bool) {
	if shape, ok := db.shapes[span.CallDigest]; ok {
		return shape, shape != 0
	}
	// A creator can stand in for a missing payload in Span.Call, but
	// its field and arguments needn't match the call that will arrive.
	call := db.Calls[span.CallDigest]
	if call == nil {
		return 0, false
	}
	if call.ReceiverDigest == "" {
		// nothing to differ in: same-shape calls without a receiver are
		// the same call
		db.memoShape(span.CallDigest, 0)
		return 0, false
	}
	if recv := db.Calls[call.ReceiverDigest]; recv != nil {
		shape := callShape(recv.GetType(), call)
		db.memoShape(span.CallDigest, shape)
		return shape, true
	}
	base := span.baseFromName(call)
	if base == nil || base.GetType().GetNamedType() == "" {
		return 0, false
	}
	shape := callShape(base.GetType(), call)
	// provisional: addCall forgets it when the receiver arrives
	db.memoShape(span.CallDigest, shape)
	if db.shapesOnName == nil {
		db.shapesOnName = map[string][]string{}
	}
	db.shapesOnName[call.ReceiverDigest] = append(db.shapesOnName[call.ReceiverDigest], span.CallDigest)
	return shape, true
}

// forgetNamedShapes forgets the shapes typed from span names for the calls
// on receiver, which has arrived (see shapeOf).
func (db *DB) forgetNamedShapes(receiver string) {
	calls, ok := db.shapesOnName[receiver]
	if !ok {
		return
	}
	for _, call := range calls {
		delete(db.shapes, call)
	}
	delete(db.shapesOnName, receiver)
}

func (db *DB) memoShape(digest string, shape uint64) {
	if db.shapes == nil {
		db.shapes = map[string]uint64{}
	}
	db.shapes[digest] = shape
}

// callShape hashes what makes a call's shape: its receiver's type, its field,
// view and index, and its arguments by value, but not the receiver itself.
// It's never 0, which shapeOf memoizes for "no shape".
func callShape(recvType *callpbv1.Type, call *callpbv1.Call) uint64 {
	buf := make([]byte, 0, 128)
	buf = appendType(buf, recvType)
	buf = append(buf, 0)
	buf = append(buf, call.GetField()...)
	buf = append(buf, 0)
	buf = append(buf, call.GetView()...)
	buf = append(buf, 0)
	buf = strconv.AppendInt(buf, call.GetNth(), 10)
	marshal := proto.MarshalOptions{Deterministic: true}
	for _, arg := range call.GetArgs() {
		buf = append(buf, 0)
		buf = append(buf, arg.GetName()...)
		buf = append(buf, '=')
		lit, err := marshal.Marshal(arg.GetValue())
		if err != nil {
			// can't compare it: no two calls share the shape then
			lit = []byte(call.GetDigest())
		}
		buf = binary.AppendUvarint(buf, uint64(len(lit)))
		buf = append(buf, lit...)
	}
	shape := xxh3.Hash(buf)
	if shape == 0 {
		shape = 1
	}
	return shape
}

func appendType(buf []byte, t *callpbv1.Type) []byte {
	if t == nil {
		return buf
	}
	if elem := t.GetElem(); elem != nil {
		buf = append(buf, '[')
		buf = appendType(buf, elem)
		buf = append(buf, ']')
	} else {
		buf = append(buf, t.GetNamedType()...)
	}
	// nullability isn't part of a shape: a receiver typed from a span's
	// name doesn't know it
	return buf
}

// groupSpanID derives a group's span ID from the span whose list it's in
// (none at the top level) and its shape, so a group keeps its ID, and
// whatever a frontend keyed by it, across rebuilds and as members join.
func groupSpanID(parent *Span, shape uint64) SpanID {
	var buf [17]byte
	buf[0] = 'g'
	if parent != nil {
		copy(buf[1:9], parent.ID.SpanID[:])
	}
	binary.BigEndian.PutUint64(buf[9:], shape)
	var id SpanID
	binary.BigEndian.PutUint64(id.SpanID[:], xxh3.Hash(buf[:])|1)
	return id
}

// collapses reports whether the walk collapses same-shape siblings in list:
// not in a probe, which builds nothing, nor among revealed copies.
func (w *spanWalker) collapses(list *treeList) bool {
	return w.opts.CollapseSameShape && !w.opts.Debug && !list.probe && !list.revealed
}

// collapse folds the same-shape trees of a sibling list into groups, once
// the list is filled (see SameShapeThreshold), then builds beneath the
// trees a lazy walk left unbuilt for it (see emitLazy) that show expanded:
// not those in a collapsed group.
func (w *spanWalker) collapse(list *treeList, parent *Span) {
	if !w.collapses(list) {
		return
	}
	w.group(list, parent)
	for _, tree := range list.unbuilt {
		if p := tree.Parent; p != nil && p.Group != nil && !p.IsExpanded(w.opts) {
			continue
		}
		w.buildLazy(tree)
	}
	list.unbuilt = nil
}

func (w *spanWalker) group(list *treeList, parent *Span) {
	if len(list.trees) < SameShapeThreshold {
		return
	}
	// Each tree's shape slot, 1-based (0: no shape), and each shape's
	// member count, in order of first appearance, in scratch space the
	// walker reuses from list to list: group is done with it before it
	// builds anything beneath (see collapse).
	sc := &w.collapseScratch
	sc.slots = sc.slots[:0]
	if len(sc.index) > 0 {
		clear(sc.index)
	}
	var slotOf []int32 // allocated once a tree has a shape: most lists hold no calls
	grouped := false
	for i, tree := range list.trees {
		if !collapsible(tree) {
			continue
		}
		shape, ok := w.db.shapeOf(tree.Span)
		if !ok {
			continue
		}
		if slotOf == nil {
			if cap(sc.slotOf) < len(list.trees) {
				sc.slotOf = make([]int32, len(list.trees))
			}
			slotOf = sc.slotOf[:len(list.trees)]
			clear(slotOf)
		}
		slot := sc.slot(shape)
		slotOf[i] = slot
		sc.slots[slot-1].members++
		if sc.slots[slot-1].members >= SameShapeThreshold {
			grouped = true
		}
	}
	if !grouped {
		return
	}
	slots := sc.slots

	// One allocation each for every group's tree, span and SpanGroup, and
	// for the members' trees and spans.
	groups, members := 0, 0
	for _, slot := range slots {
		if slot.members >= SameShapeThreshold {
			groups++
			members += slot.members
		}
	}
	allocs := make([]groupAlloc, groups)
	childTrees := make([]*TraceTree, members)
	memberSpans := make([]*Span, members)

	out := list.trees[:0]
	// the last call tree, which the next call tree may chain onto (see emit)
	var lastCall *TraceTree
	for i, tree := range list.trees {
		var slot *shapeSlot
		if s := slotOf[i]; s > 0 {
			slot = &slots[s-1]
		}
		prev := lastCall
		if tree.Span.CallDigest != "" {
			lastCall = tree
		}
		if slot == nil || slot.members < SameShapeThreshold {
			out = append(out, tree)
			continue
		}
		if tree.Chained {
			// A member leaves the chain it ended: the call it chained onto
			// ends its own now. It's the end of the chain, and nothing
			// else chains onto a call but the next one.
			tree.Chained = false
			prev.Final = true
		}
		if slot.alloc == nil {
			slot.alloc = &allocs[0]
			allocs = allocs[1:]
		}
		alloc := slot.alloc
		group := &alloc.tree
		if group.Span == nil {
			*group = TraceTree{
				Span:          &alloc.span,
				Group:         &alloc.group,
				Parent:        list.parent,
				Final:         true,
				Children:      childTrees[:0:slot.members],
				childrenBuilt: true,
				revealedBuilt: true,
			}
			alloc.group.Members = memberSpans[:0:slot.members]
			childTrees, memberSpans = childTrees[slot.members:], memberSpans[slot.members:]
			out = append(out, group)
		}
		tree.Parent = group
		group.Children = append(group.Children, tree)
		group.Group.Members = append(group.Group.Members, tree.Span)
		if tree.IsRunningOrChildRunning {
			group.IsRunningOrChildRunning = true
		}
	}
	clear(list.trees[len(out):])
	list.trees = out
	for _, slot := range slots {
		if alloc := slot.alloc; alloc != nil {
			alloc.group.Call = alloc.group.Members[0].Call()
			fillGroupSpan(&alloc.span, groupSpanID(parent, slot.shape), parent, &alloc.group, alloc.interval[:0])
			if w.emitted != nil {
				w.emitted(&alloc.tree, false)
			}
		}
	}
	clear(slots)
}

// groupAlloc holds what a group allocates, allocated together.
type groupAlloc struct {
	tree     TraceTree
	group    SpanGroup
	span     Span
	interval [1]Interval
}

// shapeSlot is a shape among a sibling list's trees, as group gathers them.
type shapeSlot struct {
	shape   uint64
	members int
	alloc   *groupAlloc
}

// collapseScratch is the scratch space group reuses from list to list.
type collapseScratch struct {
	slotOf []int32
	slots  []shapeSlot
	// index finds a shape's slot once there are too many to search.
	index map[uint64]int32
}

// slot returns shape's 1-based slot, adding it if it's new.
func (sc *collapseScratch) slot(shape uint64) int32 {
	const searchable = 16
	if len(sc.slots) <= searchable {
		for i := range sc.slots {
			if sc.slots[i].shape == shape {
				return int32(i + 1)
			}
		}
	} else {
		if len(sc.index) == 0 {
			if sc.index == nil {
				sc.index = map[uint64]int32{}
			}
			for i, slot := range sc.slots {
				sc.index[slot.shape] = int32(i + 1)
			}
		}
		if slot, ok := sc.index[shape]; ok {
			return slot
		}
	}
	sc.slots = append(sc.slots, shapeSlot{shape: shape})
	slot := int32(len(sc.slots))
	if len(sc.index) > 0 {
		sc.index[shape] = slot
	}
	return slot
}

// fillGroupSpan builds a group's synthetic span: named for its first member,
// lasting from the first member's start to the last one's end, running while
// any member is, and failing with any member that fails, even one whose
// other effects are still running. It carries the failed members' origins
// (a failed member without any is an origin itself). It's cached, canceled
// or pending only when every member is.
//
// It holds no call and no DB: what renders a group reads its SpanGroup.
// intervals is room for its activity's one interval.
func fillGroupSpan(span *Span, id SpanID, parent *Span, group *SpanGroup, intervals []Interval) {
	first := group.Members[0]
	*span = Span{
		SpanSnapshot: SpanSnapshot{
			ID:         id,
			TraceID:    first.TraceID,
			Name:       first.Name,
			Internal:   true,
			ChildCount: len(group.Members),
		},
		ParentSpan: parent,
		Received:   true,
	}
	if parent != nil {
		span.ParentID = parent.ID
	}
	var start time.Time
	var failed []*Span
	for _, member := range group.Members {
		status := statusOf(member)
		group.Counts.add(status)
		if member.IsFailedOrCausedFailure() {
			failed = append(failed, member)
		}
		if start.IsZero() || member.StartTime.Before(start) {
			start = member.StartTime
		}
		if status != memberRunning {
			// a member's activity runs on through its deferred evaluations
			end := member.Activity.EndTimeOrFallback(member.EndTime)
			if member.EndTime.After(end) {
				end = member.EndTime
			}
			if end.After(span.EndTime) {
				span.EndTime = end
			}
		}
		if !member.Internal {
			span.Internal = false
		}
	}
	counts, n := group.Counts, len(group.Members)
	span.Cached = counts.Cached == n
	span.Canceled = counts.Canceled == n
	span.Pending = counts.Pending == n
	span.StartTime = start
	if counts.Running > 0 {
		span.EndTime = time.Time{}
		span.Activity.EarliestRunning = start
	} else {
		intervals = append(intervals, Interval{Start: start, End: span.EndTime})
		span.Activity.CompletedIntervals = intervals
	}
	if len(failed) > 0 {
		span.FailedLinks = NewSpanSet(failed...)
		for _, member := range failed {
			if member.ErrorOrigins.Len() == 0 {
				span.AddErrorOrigin(member)
				continue
			}
			for _, origin := range member.ErrorOrigins.Spans() {
				span.AddErrorOrigin(origin)
			}
		}
	}
}

// GroupReceiver describes what a group's members are called on, as a receiver
// chain renders it: "__evaluationItems[*]" when they're elements of the same
// list (see DB.SelectorOf), an index that's the same for every member
// rendering as itself. It's "" when the members' receivers have nothing in
// common to show. Members whose receivers this client hasn't seen are left
// out, but then no index is known to be the same for every member.
func (db *DB) GroupReceiver(group *SpanGroup) string {
	var list *callpbv1.Call
	var nth []int64
	var varies []bool
	unknown := false
	for _, member := range group.Members {
		call := member.Call()
		if call == nil {
			return ""
		}
		recv := db.Call(call.ReceiverDigest)
		if recv == nil {
			unknown = true
			continue
		}
		sel := db.SelectorOf(recv)
		if !sel.Indexed() {
			return ""
		}
		if list == nil {
			list, nth, varies = sel.Call, sel.Nth, make([]bool, len(sel.Nth))
			continue
		}
		if sel.Call.Digest != list.Digest || len(sel.Nth) != len(nth) {
			return ""
		}
		for i, n := range sel.Nth {
			if n != nth[i] {
				varies[i] = true
			}
		}
	}
	if list == nil {
		return ""
	}
	label := list.Field
	for i, n := range nth {
		if varies[i] || unknown {
			label += "[*]"
		} else {
			label += "[" + strconv.FormatInt(n, 10) + "]"
		}
	}
	return label
}
