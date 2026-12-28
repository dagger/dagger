package idtui

import (
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"
	"github.com/vito/tuist"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/dagger/dagger/dagql/call/callpbv1"
	"github.com/dagger/dagger/dagql/dagui"
)

// newCollapseFrontend renders a check calling Artifact.value on each of n
// elements of a list, each call under a passthrough "POST /query" of its
// own, as a collection check's CLI does; the failed'th call (1-based, 0 for
// none) fails.
func newCollapseFrontend(t *testing.T, n, failed int, collapse bool) (*frontendPretty, []dagui.SpanID) {
	t.Helper()
	t.Setenv("NO_COLOR", "1")
	named := func(name string) *callpbv1.Type { return &callpbv1.Type{NamedType: name, NonNull: true} }
	db := dagui.NewDB()
	for _, c := range []*callpbv1.Call{
		{Digest: "ws", Field: "currentWorkspace", Type: named("Workspace")},
		{Digest: "items", ReceiverDigest: "ws", Field: "__evaluationItems", Type: &callpbv1.Type{Elem: named("Artifact"), NonNull: true}},
	} {
		db.Calls[c.Digest] = c
	}
	rootID := prettyTestSpanID(1)
	start := time.Unix(100, 0)
	snaps := []dagui.SpanSnapshot{{
		ID: rootID, TraceID: prettyTestTraceID(), Name: "check",
		StartTime: start, EndTime: start.Add(time.Minute), Final: true,
	}, {
		// a row of another kind before them, as an item's check row is
		ID: prettyTestSpanID(2), TraceID: prettyTestTraceID(), ParentID: rootID, Name: "item",
		StartTime: start, EndTime: start.Add(time.Second), Final: true,
	}}
	var members []dagui.SpanID
	for i := 1; i <= n; i++ {
		item, value := fmt.Sprintf("item%d", i), fmt.Sprintf("value%d", i)
		db.Calls[item] = &callpbv1.Call{Digest: item, ReceiverDigest: "items", Field: "__evaluationItems", Nth: int64(i), Type: named("Artifact")}
		db.Calls[value] = &callpbv1.Call{Digest: value, ReceiverDigest: item, Field: "value", Type: named("Node")}
		queryID, valueID := prettyTestSpanID(byte(10*i)), prettyTestSpanID(byte(10*i+1))
		at := start.Add(time.Duration(i) * time.Second)
		snaps = append(snaps,
			dagui.SpanSnapshot{
				ID: queryID, TraceID: prettyTestTraceID(), ParentID: rootID, Name: "POST /query",
				Passthrough: true, StartTime: at, EndTime: at.Add(2 * time.Second), Final: true,
			},
			dagui.SpanSnapshot{
				ID: valueID, TraceID: prettyTestTraceID(), ParentID: queryID, Name: "Artifact.value",
				CallDigest: value, StartTime: at, EndTime: at.Add(2 * time.Second), Final: true,
			})
		if i == failed {
			snaps[len(snaps)-1].Status = sdktrace.Status{Code: codes.Error, Description: "boom"}
		}
		members = append(members, valueID)
	}
	db.ImportSnapshots(snaps)
	db.SetPrimarySpan(rootID)

	fe := newWithTerminal(io.Discard, db, tuist.NewHeadlessTerminal(120, 40))
	fe.FrontendOpts.Verbosity = dagui.ShowCompletedVerbosity
	fe.FrontendOpts.GCThreshold = time.Hour
	fe.FrontendOpts.CollapseSameShape = collapse
	fe.ZoomedSpan = rootID
	fe.recalculateViewLocked()
	return fe, members
}

func collapseFrame(fe *frontendPretty) string {
	fe.recalculateViewLocked()
	return ansi.Strip(strings.Join(fe.tui.Frame(), "\n"))
}

func TestCollapseRendersGroupRow(t *testing.T) {
	fe, members := newCollapseFrontend(t, 4, 0, true)
	frame := collapseFrame(fe)
	require.Contains(t, frame, "Artifact.value: Node! ×4 of __evaluationItems[*] 5.0s  ✔ 4")
	require.Equal(t, 1, strings.Count(frame, "Artifact.value"), "the members are collapsed:\n%s", frame)
	require.Len(t, fe.rows.Order, 2)
	group := fe.rows.Order[1]
	require.NotNil(t, group.Group)
	// spaced like the call rows it stands for
	require.Contains(t, frame, "item 1.0s\n\n▶ ✔ Artifact.value")

	// enter opens the group, rather than zooming into a span that isn't in
	// the DB
	fe.FocusedSpan = group.Span.ID
	fe.handleNavKeyUV(uv.KeyPressEvent(uv.Key{Code: uv.KeyEnter}))
	require.Equal(t, prettyTestSpanID(1), fe.ZoomedSpan)
	frame = collapseFrame(fe)
	require.Equal(t, 5, strings.Count(frame, "Artifact.value"), "the members show:\n%s", frame)
	require.NotNil(t, fe.rows.BySpan[members[2]])
	fe.handleNavKeyUV(uv.KeyPressEvent(uv.Key{Code: uv.KeyEnter}))
	require.Equal(t, 1, strings.Count(collapseFrame(fe), "Artifact.value"))

	// without the option, every call has a row of its own
	fe, _ = newCollapseFrontend(t, 4, 0, false)
	frame = collapseFrame(fe)
	require.Equal(t, 4, strings.Count(frame, "Artifact.value"), frame)
	require.NotContains(t, frame, "×")
}

func TestCollapseKeepsFocusOnJoiningRow(t *testing.T) {
	// two siblings: no group yet
	fe, members := newCollapseFrontend(t, 2, 0, true)
	collapseFrame(fe)
	require.NotNil(t, fe.rows.BySpan[members[0]])
	fe.autoFocus = false
	fe.focus(fe.rows.BySpan[members[0]])

	// a third arrives, and the focused row joins the group it forms
	at := time.Unix(110, 0)
	fe.db.Calls["item3"] = &callpbv1.Call{Digest: "item3", ReceiverDigest: "items", Field: "__evaluationItems", Nth: 3, Type: &callpbv1.Type{NamedType: "Artifact"}}
	fe.db.Calls["value3"] = &callpbv1.Call{Digest: "value3", ReceiverDigest: "item3", Field: "value", Type: &callpbv1.Type{NamedType: "Node"}}
	fe.db.ImportSnapshots([]dagui.SpanSnapshot{{
		ID: prettyTestSpanID(99), TraceID: prettyTestTraceID(), ParentID: prettyTestSpanID(1), Name: "Artifact.value",
		CallDigest: "value3", StartTime: at, EndTime: at.Add(time.Second), Final: true,
	}})
	collapseFrame(fe)
	group := fe.rows.Order[len(fe.rows.Order)-1]
	require.NotNil(t, group.Group)
	require.Equal(t, group.Span.ID, fe.FocusedSpan, "the cursor stays on the group its row joined")
	require.False(t, fe.autoFocus)
}

func TestCollapseSurfacesFailedMember(t *testing.T) {
	fe, members := newCollapseFrontend(t, 4, 3, true)
	frame := collapseFrame(fe)
	require.Contains(t, frame, "Artifact.value: Node! ×4 of __evaluationItems[*] 5.0s  ✘ 1  ✔ 3 ERROR")
	require.NotNil(t, fe.rows.BySpan[members[2]], "the failed member shows:\n%s", frame)
	require.Contains(t, frame, "boom")

	// r jumps from the group to its failed member
	group := fe.rows.Order[1]
	require.NotNil(t, group.Group)
	fe.FocusedSpan = group.Span.ID
	fe.goErrorOrigin()
	require.Equal(t, members[2], fe.FocusedSpan)

	// closed by hand, the group still leads to the failure
	fe.setExpanded(group.Span.ID, false)
	frame = collapseFrame(fe)
	require.Nil(t, fe.rows.BySpan[members[2]])
	require.Contains(t, frame, "boom", "the collapsed group shows its failure:\n%s", frame)
	fe.FocusedSpan = group.Span.ID
	fe.goErrorOrigin()
	require.Equal(t, members[2], fe.FocusedSpan, "r reopens the closed group")
}

func TestCollapseNestedError(t *testing.T) {
	fe, members := newCollapseFrontend(t, 3, 1, true)
	origin := prettyTestSpanID(99)
	at := time.Unix(102, 0)
	fe.db.ImportSnapshots([]dagui.SpanSnapshot{{
		ID: origin, TraceID: prettyTestTraceID(), ParentID: members[0], Name: "withExec",
		StartTime: at, EndTime: at.Add(time.Second), Final: true,
		Status: sdktrace.Status{Code: codes.Error, Description: "exit code: 1"},
	}})
	fe.db.Spans.Map[members[0]].AddErrorOrigin(fe.db.Spans.Map[origin])
	fe.setExpanded(members[0], false)
	frame := collapseFrame(fe)
	require.Contains(t, frame, "exit code: 1")
	fe.FocusedSpan = fe.rows.Order[1].Span.ID
	fe.goErrorOrigin()
	require.Equal(t, origin, fe.FocusedSpan)
}

func TestCollapseRefreshesLiveCount(t *testing.T) {
	fe, _ := newCollapseFrontend(t, 3, 0, true)
	require.Contains(t, collapseFrame(fe), "×3")
	at := time.Unix(110, 0)
	fe.db.ImportSnapshots([]dagui.SpanSnapshot{{
		ID: prettyTestSpanID(99), TraceID: prettyTestTraceID(), ParentID: prettyTestSpanID(1), Name: "Artifact.value",
		CallDigest: "value1", StartTime: at, EndTime: at.Add(time.Second), Final: true,
	}})
	require.Contains(t, collapseFrame(fe), "×4")
}

func TestCollapseDisabledForFinalReport(t *testing.T) {
	fe, members := newCollapseFrontend(t, 3, 0, true)
	fe.Verbosity = dagui.ExpandCompletedVerbosity
	for _, id := range members {
		fe.logs.Logs[id] = testVterm(t, "member output\n")
	}
	require.Contains(t, collapseFrame(fe), "×3")
	var report strings.Builder
	require.NoError(t, fe.FinalRender(&report))
	require.Equal(t, 3, strings.Count(report.String(), "member output"), report.String())
}
