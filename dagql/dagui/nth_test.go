package dagui

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql/call/callpbv1"
)

func nthNamed(name string) *callpbv1.Type {
	return &callpbv1.Type{NamedType: name, NonNull: true}
}

func nthListOf(elem *callpbv1.Type) *callpbv1.Type {
	return &callpbv1.Type{Elem: elem, NonNull: true}
}

func nthStringArg(name, value string) *callpbv1.Argument {
	return &callpbv1.Argument{Name: name, Value: &callpbv1.Literal{Value: &callpbv1.Literal_String_{String_: value}}}
}

// nthChainDB holds a chain selecting a check,
// currentWorkspace.artifacts.filterTypes(types: ["Check"]).items#26.value,
// beside directory.entries(path: "x")#3, a list of lists, matrix#2#3, an
// nth frame on an element with the same field, and one whose list call is
// unknown.
func nthChainDB() *DB {
	db := NewDB()
	for _, c := range []*callpbv1.Call{
		{Digest: "xxh3:ws", Field: "currentWorkspace", Type: nthNamed("Workspace")},
		{Digest: "xxh3:artifacts", ReceiverDigest: "xxh3:ws", Field: "artifacts", Type: nthNamed("Artifacts")},
		{Digest: "xxh3:filter", ReceiverDigest: "xxh3:artifacts", Field: "filterTypes", Type: nthNamed("Artifacts"),
			Args: []*callpbv1.Argument{{Name: "types", Value: &callpbv1.Literal{Value: &callpbv1.Literal_List{List: &callpbv1.List{
				Values: []*callpbv1.Literal{{Value: &callpbv1.Literal_String_{String_: "Check"}}},
			}}}}}},
		{Digest: "xxh3:items", ReceiverDigest: "xxh3:filter", Field: "items", Type: nthListOf(nthNamed("Artifact"))},
		{Digest: "xxh3:item26", ReceiverDigest: "xxh3:items", Field: "items", Nth: 26, Type: nthNamed("Artifact")},
		{Digest: "xxh3:value", ReceiverDigest: "xxh3:item26", Field: "value", Type: nthNamed("Check")},

		// a list call with arguments: its nth frame carries them too
		{Digest: "xxh3:dir", Field: "directory", Type: nthNamed("Directory")},
		{Digest: "xxh3:entries", ReceiverDigest: "xxh3:dir", Field: "entries", Type: nthListOf(nthNamed("String")),
			Args: []*callpbv1.Argument{nthStringArg("path", "x")}},
		{Digest: "xxh3:entry3", ReceiverDigest: "xxh3:entries", Field: "entries", Nth: 3, Type: nthNamed("String"),
			Args: []*callpbv1.Argument{nthStringArg("path", "x")}},

		// a list of lists
		{Digest: "xxh3:matrix", Field: "matrix", Type: nthListOf(nthListOf(nthNamed("Int")))},
		{Digest: "xxh3:row2", ReceiverDigest: "xxh3:matrix", Field: "matrix", Nth: 2, Type: nthListOf(nthNamed("Int"))},
		{Digest: "xxh3:cell", ReceiverDigest: "xxh3:row2", Field: "matrix", Nth: 3, Type: nthNamed("Int")},

		// an nth frame carrying its list call's selector itself, on an
		// element with the same field: children#1 of children#2's element
		{Digest: "xxh3:node", Field: "node", Type: nthNamed("Node")},
		{Digest: "xxh3:child2", ReceiverDigest: "xxh3:node", Field: "children", Nth: 2, Type: nthNamed("Node")},
		{Digest: "xxh3:child1", ReceiverDigest: "xxh3:child2", Field: "children", Nth: 1, Type: nthNamed("Node")},

		// an nth frame whose list call never reached this client
		{Digest: "xxh3:orphan", ReceiverDigest: "xxh3:missing", Field: "items", Nth: 4, Type: nthNamed("Artifact")},
	} {
		db.Calls[c.Digest] = c
	}
	return db
}

func TestSelectorOf(t *testing.T) {
	db := nthChainDB()
	for _, tc := range []struct {
		digest   string
		call     string // the call whose field and args show
		nth      []int64
		receiver string
		index    string
		label    string
	}{
		{"xxh3:value", "xxh3:value", nil, "xxh3:item26", "", "value"},
		{"xxh3:items", "xxh3:items", nil, "xxh3:filter", "", "items"},
		{"xxh3:item26", "xxh3:items", []int64{26}, "xxh3:filter", "[26]", "items[26]"},
		{"xxh3:entry3", "xxh3:entries", []int64{3}, "xxh3:dir", "[3]", "entries[3]"},
		{"xxh3:row2", "xxh3:matrix", []int64{2}, "", "[2]", "matrix[2]"},
		{"xxh3:cell", "xxh3:matrix", []int64{2, 3}, "", "[2][3]", "matrix[2][3]"},
		{"xxh3:child1", "xxh3:child1", []int64{1}, "xxh3:child2", "[1]", "children[1]"},
		{"xxh3:child2", "xxh3:child2", []int64{2}, "xxh3:node", "[2]", "children[2]"},
		{"xxh3:orphan", "xxh3:orphan", []int64{4}, "xxh3:missing", "[4]", "items[4]"},
		{"xxh3:ws", "xxh3:ws", nil, "", "", "currentWorkspace"},
	} {
		t.Run(tc.digest, func(t *testing.T) {
			sel := db.SelectorOf(db.Calls[tc.digest])
			require.Equal(t, tc.call, sel.Call.Digest)
			require.Equal(t, tc.nth, sel.Nth)
			require.Equal(t, tc.receiver, sel.Receiver)
			require.Equal(t, tc.nth != nil, sel.Indexed())
			require.Equal(t, tc.index, sel.Index())
			require.Equal(t, tc.label, sel.Label())
		})
	}

	sel := db.SelectorOf(nil)
	require.Nil(t, sel.Call)
	require.Empty(t, sel.Label())
}

func TestSelectorOfCyclicNthFrames(t *testing.T) {
	db := NewDB()
	for i, c := range []*callpbv1.Call{
		{Digest: "self", ReceiverDigest: "self", Field: "rows", Nth: 1, Type: nthListOf(nthNamed("Int"))},
		{Digest: "a", ReceiverDigest: "b", Field: "rows", Nth: 2, Type: nthListOf(nthNamed("Int"))},
		{Digest: "b", ReceiverDigest: "a", Field: "rows", Nth: 3, Type: nthListOf(nthNamed("Int"))},
	} {
		payload, err := c.Encode()
		require.NoError(t, err)
		db.ImportSnapshots([]SpanSnapshot{{ID: spanID(byte(i + 1)), CallDigest: c.Digest, CallPayload: payload}})
	}
	require.Equal(t, "rows[1]", db.SelectorOf(db.Call("self")).Label())
	require.Equal(t, "rows[3][2]", db.SelectorOf(db.Call("a")).Label())
}

func TestNthList(t *testing.T) {
	db := nthChainDB()
	for digest, want := range map[string]string{
		"xxh3:item26": "xxh3:items",
		"xxh3:entry3": "xxh3:entries",
		"xxh3:row2":   "xxh3:matrix",
		"xxh3:cell":   "xxh3:row2",
		"xxh3:items":  "", // the list itself
		"xxh3:value":  "", // a call on an element
		"xxh3:child1": "", // its receiver is an element, not the list
		"xxh3:child2": "", // its receiver has another field
		"xxh3:orphan": "", // its receiver is unknown
	} {
		var got string
		if list := db.NthList(db.Calls[digest]); list != nil {
			got = list.Digest
		}
		require.Equal(t, want, got, "NthList(%s)", digest)
	}
	require.Nil(t, db.NthList(nil))
}
