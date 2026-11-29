package idtui

import (
	"fmt"

	"github.com/muesli/termenv"

	"github.com/dagger/dagger/dagql/dagui"
)

// A same-shape group (dagui.FrontendOpts.CollapseSameShape) renders as one
// row: the call its members share, as its first member's row would render
// it, then ×N and its members' status counts, e.g.
//
//	✘ ▶ Artifact.value: Node! ×12 of __evaluationItems[*] 0.0s  ✘ 1  ✔ 11 ERROR
//
// Expanded, its members render as the rows they'd be without it.

// renderGroupTitle renders a group row's title: the members' call, and ×N --
// ×done/N while any member runs or waits -- with what the members are
// called on when that's an element of a list.
func (fe *frontendPretty) renderGroupTitle(out TermOutput, r *renderer, row *dagui.TraceRow, prefix string, abridged bool) error {
	group := row.Group
	first := group.Members[0]
	if group.Call != nil {
		if err := r.renderCall(out, first, group.Call, prefix, false, row.Depth, first.Internal, row, abridged); err != nil {
			return err
		}
	} else if err := r.renderSpan(out, row.Span, row.Span.Name); err != nil {
		return err
	}
	n := len(group.Members)
	label := fmt.Sprintf("×%d", n)
	if counts := group.Counts; counts.Running+counts.Pending > 0 {
		label = fmt.Sprintf("×%d/%d", counts.Done(), n)
	}
	fmt.Fprint(out, " ", out.String(label).Bold().String())
	if recv := fe.db.GroupReceiver(group); recv != "" && !abridged {
		fmt.Fprint(out, out.String(" of "+recv).Faint().String())
	}
	return nil
}

// groupCountOrder is the order a group row lists its members' statuses in:
// failures first, so they're never past the edge of the screen.
var groupCountOrder = []struct {
	icon  string
	color termenv.Color
	count func(dagui.GroupCounts) int
}{
	{IconFailure, termenv.ANSIRed, func(c dagui.GroupCounts) int { return c.Failed }},
	{DotHalf, termenv.ANSIYellow, func(c dagui.GroupCounts) int { return c.Running }},
	{DotEmpty, termenv.ANSIBrightBlack, func(c dagui.GroupCounts) int { return c.Pending }},
	{IconCached, termenv.ANSIBlue, func(c dagui.GroupCounts) int { return c.Cached }},
	{IconSkipped, termenv.ANSIBrightBlack, func(c dagui.GroupCounts) int { return c.Canceled }},
	{IconSuccess, termenv.ANSIGreen, func(c dagui.GroupCounts) int { return c.Succeeded }},
}

// renderGroupCounts renders a group row's member counts by status, as
// "  ✘ 1  ✔ 11".
func renderGroupCounts(out TermOutput, counts dagui.GroupCounts) {
	for _, status := range groupCountOrder {
		if n := status.count(counts); n > 0 {
			fmt.Fprintf(out, "  %s %d", out.String(status.icon).Foreground(status.color), n)
		}
	}
}

// rowIsCall reports whether a row shows a call: a call span's, or a
// same-shape group's, whose own span holds none.
func rowIsCall(row *dagui.TraceRow) bool {
	return row.Group != nil || row.Span.Call() != nil
}

// nearestShownRow returns the row of the nearest tree holding id's home tree
// that the rows show, such as the collapsed group it's a member of, or nil.
func (fe *frontendPretty) nearestShownRow(id dagui.SpanID) *dagui.TraceRow {
	span := fe.db.Spans.Map[id]
	if span == nil || fe.rowsView == nil || fe.rows == nil {
		return nil
	}
	for tree := fe.rowsView.HomeTree(span); tree != nil; tree = tree.Parent {
		if row := fe.rows.BySpan[tree.Span.ID]; row != nil {
			return row
		}
	}
	return nil
}

// focusedRowSpan returns the focused row's span: the span itself, or a
// same-shape group's synthetic span, which isn't in the DB.
func (fe *frontendPretty) focusedRowSpan() *dagui.Span {
	if span := fe.db.Spans.Map[fe.FocusedSpan]; span != nil {
		return span
	}
	if fe.rows != nil {
		if row := fe.rows.BySpan[fe.FocusedSpan]; row != nil {
			return row.Span
		}
	}
	return nil
}

// focusedGroup returns the focused row's group, if it's a same-shape group.
func (fe *frontendPretty) focusedGroup() *dagui.SpanGroup {
	if fe.rows == nil {
		return nil
	}
	if row := fe.rows.BySpan[fe.FocusedSpan]; row != nil {
		return row.Group
	}
	return nil
}
