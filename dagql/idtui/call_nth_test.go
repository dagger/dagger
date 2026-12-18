package idtui

import (
	"strings"
	"testing"

	"github.com/muesli/termenv"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/dagger/dagger/dagql/call"
	callpbv1 "github.com/dagger/dagger/dagql/call/callpbv1"
	"github.com/dagger/dagger/dagql/dagui"
)

func nthTestNamed(name string) *callpbv1.Type {
	return &callpbv1.Type{NamedType: name, NonNull: true}
}

func nthTestList(elem *callpbv1.Type) *callpbv1.Type {
	return &callpbv1.Type{Elem: elem, NonNull: true}
}

// nthTestDB holds a chain selecting an artifact,
// currentWorkspace.artifacts.items#26.value, beside
// directory.entries(path: "x")#3, a list of lists, matrix#2#3, and an nth
// frame on an element with the same field, children#1 on children#2.
func nthTestDB() *dagui.DB {
	db := dagui.NewDB()
	for _, c := range []*callpbv1.Call{
		{Digest: "xxh3:ws", Field: "currentWorkspace", Type: nthTestNamed("Workspace")},
		{Digest: "xxh3:artifacts", ReceiverDigest: "xxh3:ws", Field: "artifacts", Type: nthTestNamed("Artifacts")},
		{Digest: "xxh3:items", ReceiverDigest: "xxh3:artifacts", Field: "items", Type: nthTestList(nthTestNamed("Artifact"))},
		{Digest: "xxh3:item26", ReceiverDigest: "xxh3:items", Field: "items", Nth: 26, Type: nthTestNamed("Artifact")},
		{Digest: "xxh3:value", ReceiverDigest: "xxh3:item26", Field: "value", Type: nthTestNamed("Check")},

		{Digest: "xxh3:dir", Field: "directory", Type: nthTestNamed("Directory")},
		{Digest: "xxh3:entries", ReceiverDigest: "xxh3:dir", Field: "entries", Type: nthTestList(nthTestNamed("String")),
			Args: []*callpbv1.Argument{widthTestString("path", "x")}},
		{Digest: "xxh3:entry3", ReceiverDigest: "xxh3:entries", Field: "entries", Nth: 3, Type: nthTestNamed("String"),
			Args: []*callpbv1.Argument{widthTestString("path", "x")}},

		{Digest: "xxh3:matrix", Field: "matrix", Type: nthTestList(nthTestList(nthTestNamed("Int")))},
		{Digest: "xxh3:row2", ReceiverDigest: "xxh3:matrix", Field: "matrix", Nth: 2, Type: nthTestList(nthTestNamed("Int"))},
		{Digest: "xxh3:cell", ReceiverDigest: "xxh3:row2", Field: "matrix", Nth: 3, Type: nthTestNamed("Int")},

		{Digest: "xxh3:node", Field: "node", Type: nthTestNamed("Node")},
		{Digest: "xxh3:child2", ReceiverDigest: "xxh3:node", Field: "children", Nth: 2, Type: nthTestNamed("Node")},
		{Digest: "xxh3:child1", ReceiverDigest: "xxh3:child2", Field: "children", Nth: 1, Type: nthTestNamed("Node")},

		// takes an element of a list as an argument
		{Digest: "xxh3:use", Field: "use", Type: nthTestNamed("Result"),
			Args: []*callpbv1.Argument{widthTestRef("entry", &callpbv1.Call{Digest: "xxh3:entry3"})}},
	} {
		db.Calls[c.Digest] = c
	}
	return db
}

func renderNthTestCall(t *testing.T, db *dagui.DB, call *callpbv1.Call, chained, abridged bool) string {
	t.Helper()
	r := newRenderer(db, -1, dagui.FrontendOpts{}, true)
	r.compactIDs = true // render call-valued arguments inline
	var buf strings.Builder
	out := termenv.NewOutput(&buf, termenv.WithProfile(termenv.Ascii))
	require.NoError(t, r.renderCall(out, nil, call, "", chained, 0, false, nil, abridged))
	return buf.String()
}

func TestRenderCallNthFrameAsIndex(t *testing.T) {
	db := nthTestDB()
	for _, tc := range []struct {
		name     string
		digest   string
		chained  bool
		abridged bool
		want     string
	}{
		// on what the list call is on, not the list's element type
		{"no args", "xxh3:item26", false, false, "Artifacts.items[26]: Artifact!"},
		{"no args, chained", "xxh3:item26", true, false, ".items[26]: Artifact!"},
		{"no args, abridged", "xxh3:item26", false, true, "Artifacts.items[26]"},
		// the index follows the arguments
		{"args", "xxh3:entry3", false, false, `Directory.entries(path: "x")[3]: String!`},
		{"args, chained", "xxh3:entry3", true, false, `.entries(path: "x")[3]: String!`},
		{"nested", "xxh3:cell", false, false, "matrix[2][3]: Int!"},
		{"nested, outer", "xxh3:row2", false, false, "matrix[2]: [Int!]!"},
		// its receiver is an element, not the list: it keeps it
		{"same-field element", "xxh3:child1", false, false, "Node.children[1]: Node!"},
		{"call on an element", "xxh3:value", false, false, "Artifact.value: Check!"},
		{"list", "xxh3:items", false, false, "Artifacts.items: [Artifact!]!"},
		{"element argument", "xxh3:use", false, false, `use(entry: Directory.entries(path: "x")[3]: String!): Result!`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := renderNthTestCall(t, db, db.Calls[tc.digest], tc.chained, tc.abridged)
			require.Equal(t, tc.want, got)
		})
	}

	// frontendPlain renders a copy of a step's call without its arguments
	// once the step is done
	entry := db.Calls["xxh3:entry3"]
	done := &callpbv1.Call{Field: entry.Field, ReceiverDigest: entry.ReceiverDigest, Nth: entry.Nth}
	require.Equal(t, "Directory.entries[3]", renderNthTestCall(t, db, done, false, false))
}

// An nth frame whose list call never reached the client keeps its index,
// and its span's name still stands in for the receiver it can't show.
func TestRenderCallNthFrameWithUnknownList(t *testing.T) {
	db := nthTestDB()
	db.Calls["xxh3:orphan"] = &callpbv1.Call{Digest: "xxh3:orphan", ReceiverDigest: "xxh3:missing",
		Field: "items", Nth: 4, Type: nthTestNamed("Artifact")}
	db.ImportSnapshots([]dagui.SpanSnapshot{
		{ID: prettyTestSpanID(1), Name: "Artifacts.items", CallDigest: "xxh3:orphan"},
	})
	r := newRenderer(db, -1, dagui.FrontendOpts{}, true)
	var buf strings.Builder
	out := termenv.NewOutput(&buf, termenv.WithProfile(termenv.Ascii))
	require.NoError(t, r.renderCall(out, db.Spans.Map[prettyTestSpanID(1)], db.Calls["xxh3:orphan"], "", false, 0, false, nil, false))
	require.Equal(t, "Artifacts.items[4]: Artifact!", buf.String())
}

func TestRenderCallNthFrameLateReceiver(t *testing.T) {
	calls := nthTestDB().Calls
	db := dagui.NewDB()
	r := newRenderer(db, -1, dagui.FrontendOpts{}, true)
	for i, digest := range []string{"xxh3:item26", "xxh3:items", "xxh3:artifacts"} {
		payload, err := calls[digest].Encode()
		require.NoError(t, err)
		db.ImportSnapshots([]dagui.SpanSnapshot{{
			ID: prettyTestSpanID(byte(i + 1)), Name: "Artifacts.items", CallDigest: digest, CallPayload: payload,
		}})
		var buf strings.Builder
		out := termenv.NewOutput(&buf, termenv.WithProfile(termenv.Ascii))
		span := db.Spans.Map[prettyTestSpanID(1)]
		require.NoError(t, r.renderCall(out, span, span.Call(), "", false, 0, false, nil, false))
		require.Equal(t, "Artifacts.items[26]: Artifact!", buf.String(), "after %s", digest)
	}
}

func TestRenderCallNthFrameMissingType(t *testing.T) {
	db := nthTestDB()
	delete(db.Calls, "xxh3:artifacts")
	untyped := &callpbv1.Call{Digest: "xxh3:artifacts", Field: "artifacts"}
	payload, err := untyped.Encode()
	require.NoError(t, err)
	db.ImportSnapshots([]dagui.SpanSnapshot{{ID: prettyTestSpanID(2), CallDigest: untyped.Digest, CallPayload: payload}})
	item := db.Calls["xxh3:item26"]
	require.Equal(t, "Missing.items[26]: Artifact!", renderNthTestCall(t, db, item, false, false))

	// Only the element's span is available to identify the list receiver.
	id := prettyTestSpanID(1)
	db.ImportSnapshots([]dagui.SpanSnapshot{{ID: id, Name: "Artifacts.items", CallDigest: item.Digest}})
	use := widthTestCall(db, "take", "take", widthTestRef("item", item))
	for _, width := range []int{8, 200} {
		r := newRenderer(db, -1, dagui.FrontendOpts{}, true)
		r.enableCallSimplification(width)
		var buf strings.Builder
		out := termenv.NewOutput(&buf, termenv.WithProfile(termenv.Ascii))
		require.NoError(t, r.renderCall(out, nil, use, "", false, 0, false, nil, false))
		require.Contains(t, buf.String(), "Artifacts.items[26]")
	}
	var buf strings.Builder
	fe := newPlain(&buf, db)
	defer fe.ticker.Stop()
	fe.output = termenv.NewOutput(&buf, termenv.WithProfile(termenv.Ascii))
	fe.Verbosity = dagui.ShowDigestsVerbosity + 1
	fe.data[id] = &spanData{}
	for _, done := range []bool{false, true} {
		buf.Reset()
		fe.renderStep(db.Spans.Map[id], 0, done)
		require.Contains(t, buf.String(), "Artifacts@xxh3:artifacts.items[26]")
		require.Contains(t, buf.String(), " = xxh3:item26")
	}
}

func TestRenderCallNthFrameBaseDigest(t *testing.T) {
	db := nthTestDB()
	r := newRenderer(db, -1, dagui.FrontendOpts{Verbosity: dagui.ShowDigestsVerbosity + 1}, true)
	for digest, want := range map[string]string{
		"xxh3:item26": "Artifacts@xxh3:artifacts.items[26]: Artifact! = xxh3:item26",
		"xxh3:entry3": `Directory@xxh3:dir.entries(path: "x")[3]: String! = xxh3:entry3`,
	} {
		var buf strings.Builder
		out := termenv.NewOutput(&buf, termenv.WithProfile(termenv.Ascii))
		require.NoError(t, r.renderCall(out, nil, db.Calls[digest], "", false, 0, false, nil, false))
		require.Equal(t, want, buf.String())
	}
}

func TestRenderCallNthFrameIndexIsFaint(t *testing.T) {
	db := nthTestDB()
	r := newRenderer(db, -1, dagui.FrontendOpts{}, true)
	var buf strings.Builder
	out := termenv.NewOutput(&buf, termenv.WithProfile(termenv.ANSI))
	require.NoError(t, r.renderCall(out, nil, db.Calls["xxh3:item26"], "", true, 0, false, nil, true))
	require.Contains(t, buf.String(), out.String("[26]").Faint().String())
}

func TestCallWidthOfNthFrame(t *testing.T) {
	db := nthTestDB()
	for _, digest := range []string{"xxh3:item26", "xxh3:entry3", "xxh3:cell", "xxh3:child1", "xxh3:use"} {
		call := db.Calls[digest]
		r := newRenderer(db, -1, dagui.FrontendOpts{}, true)
		r.enableCallSimplification(10000)
		for _, chained := range []bool{false, true} {
			for _, abridged := range []bool{false, true} {
				inline := widthTestInline(t, r, nil, call, chained, abridged, termenv.ANSI)
				require.Equal(t, len(renderNthTestCall(t, db, call, chained, abridged)),
					r.compactRenderedLen(nil, call, "", chained, 0, false, nil, abridged),
					"call=%s chained=%t abridged=%t inline=%q", digest, chained, abridged, inline)
			}
		}
	}
}

func TestLogPrefixOfNthFrame(t *testing.T) {
	db := nthTestDB()
	db.ImportSnapshots([]dagui.SpanSnapshot{
		{ID: prettyTestSpanID(1), Name: "item", CallDigest: "xxh3:item26"},
		{ID: prettyTestSpanID(2), Name: "value", CallDigest: "xxh3:value"},
	})
	logs := &prettyLogs{DB: db}
	require.Equal(t, "items[26]", logs.extractSpanContext(db.Spans.Map[prettyTestSpanID(1)]))
	require.Equal(t, "value", logs.extractSpanContext(db.Spans.Map[prettyTestSpanID(2)]))
}

func TestDumpNthFrameAsIndex(t *testing.T) {
	path := call.WithArgs(call.NewArgument("path", call.NewLiteralString("x"), false))
	entries := call.New().
		Append(dumpTestType("Directory"), "directory").
		Append(&ast.Type{Elem: dumpTestType("Directory"), NonNull: true}, "entries", path)
	id := entries.
		Append(dumpTestType("Directory"), "entries", path, call.WithNth(3)).
		Append(dumpTestType("File"), "file")
	require.Equal(t, strings.Join([]string{
		"directory: Directory!",
		`.entries(path: "x")[3]: Directory!`,
		".file: File!",
		"",
	}, "\n"), renderDump(t, id, Dump{}))
}
