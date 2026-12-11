package dagql

import (
	"math"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

// plainListFrame is the call of a list that has a list argument of its own,
// as the calls of the lists of a plan do: copying it costs more than the list
// item it is copied for.
func plainListFrame(list Typed) *ResultCall {
	frame := persistCodecFrame("inline", list)
	items := make([]*ResultCallLiteral, 32)
	for i := range items {
		items[i] = &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: strconv.Itoa(i)}
	}
	frame.Args = []*ResultCallArg{{Name: "names", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindList, ListItems: items}}}
	return frame
}

type inlineVisit struct {
	path  string
	value Typed
}

// inlineVisits is what walkInlineValues visits in self, recorded under the
// call of a list.
func inlineVisits(t *testing.T, self Typed) []inlineVisit {
	t.Helper()
	frame := plainListFrame(self)
	var visits []inlineVisit
	err := walkInlineValues(newDetachedResult(frame, self), frame, nil, true, func(value AnyResult, path PersistedRefPath) error {
		visits = append(visits, inlineVisit{path.String(), value.Unwrap()})
		return nil
	})
	require.NoError(t, err)
	return visits
}

func requireInlineVisits(t *testing.T, got []inlineVisit, want []inlineVisit) {
	t.Helper()
	require.Len(t, got, len(want))
	for i := range want {
		require.Equal(t, want[i].path, got[i].path)
		if _, isPointer := want[i].value.(*describedPartValue); isPointer {
			require.Same(t, want[i].value, got[i].value, want[i].path)
		} else {
			require.Equal(t, want[i].value, got[i].value, want[i].path)
		}
	}
}

func TestPlainValueList(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name string
		list Enumerable
		want bool
	}{
		{"strings", Array[String]{"a"}, true},
		{"no strings", Array[String]{}, true},
		{"integers", Array[Int]{1}, true},
		{"floats", Array[Float]{1.5}, false},
		{"booleans", Array[Boolean]{true}, true},
		{"nullable strings", Array[Nullable[String]]{NonNull(String("a"))}, false},
		{"optional strings", Array[Optional[String]]{Opt(String("a"))}, false},
		{"lists of strings", Array[Array[String]]{{"a"}}, false},
		{"objects", Array[*describedPartValue]{{}}, false},
		{"strings of a declared element type", DynamicArrayOutput{Elem: String(""), Values: []Typed{String("a")}}, false},
		{"results", DynamicResultArrayOutput{Elem: String(""), Values: []AnyResult{newDetachedResult(nil, String("a"))}}, false},
		{"string results", ResultArray[String]{newDetachedResult(nil, String("a"))}, false},
	} {
		require.Equal(t, test.want, plainValueList(test.list), test.name)
	}
}

// TestInlineValuesOfListsAreWalked is what the walk visits of the lists that
// are not lists of plain values: each inline item, at its path.
func TestInlineValuesOfListsAreWalked(t *testing.T) {
	t.Parallel()

	a, b, c := &describedPartValue{}, &describedPartValue{done: true}, &describedPartValue{done: true}
	items := func(i ...int) PersistedRefPath {
		path := PersistedRefPath{}
		for _, index := range i {
			path = path.Field("items").Index(index)
		}
		return path
	}
	for _, test := range []struct {
		name string
		list Typed
		want []inlineVisit
	}{
		{"objects", Array[*describedPartValue]{a, b}, []inlineVisit{{items(0).String(), a}, {items(1).String(), b}}},
		{"lists of objects", Array[Array[*describedPartValue]]{{a}, {b, c}}, []inlineVisit{
			{items(0, 0).String(), a}, {items(1, 0).String(), b}, {items(1, 1).String(), c},
		}},
		{"nullable strings", Array[Nullable[String]]{NonNull(String("a")), Null[String](), NonNull(String("c"))}, []inlineVisit{
			{items(0).String(), String("a")}, {items(2).String(), String("c")},
		}},
		{"nullable objects", Array[Nullable[*describedPartValue]]{Null[*describedPartValue](), NonNull(a)}, []inlineVisit{
			{items(1).String(), a},
		}},
		{"floats", Array[Float]{1.5, 2}, []inlineVisit{{items(0).String(), Float(1.5)}, {items(1).String(), Float(2)}}},
		{"strings of a declared element type", DynamicArrayOutput{Elem: String(""), Values: []Typed{String("a"), String("b")}}, []inlineVisit{
			{items(0).String(), String("a")}, {items(1).String(), String("b")},
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			requireInlineVisits(t, inlineVisits(t, test.list), test.want)
		})
	}
}

// TestInlineValuesOfPlainListsAreNotWalked: nothing a walk looks for is in a
// plain value, so it visits none, however deep the list is.
func TestInlineValuesOfPlainListsAreNotWalked(t *testing.T) {
	t.Parallel()

	for name, list := range map[string]Typed{
		"strings":          Array[String]{"a", "b"},
		"integers":         Array[Int]{1, 2},
		"booleans":         Array[Boolean]{true},
		"no strings":       Array[String]{},
		"lists of strings": Array[Array[String]]{{"a"}, {"b", "c"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.Empty(t, inlineVisits(t, list))
		})
	}

	// A list is still checked against its call.
	list := Array[String]{"a"}
	frame := persistCodecFrame("inline", list)
	frame.Type = &ResultCallType{NamedType: "String", NonNull: true}
	err := walkInlineValues(newDetachedResult(frame, list), frame, nil, true, func(AnyResult, PersistedRefPath) error { return nil })
	require.ErrorContains(t, err, "missing authoritative list call")
}

// TestPlainListsAreEncodedAsBefore: the encoding of a list of plain values
// has each item, with its type and value, and is checked against the list's
// call.
func TestPlainListsAreEncodedAsBefore(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	list := Array[String]{"a", "b"}
	res := newDetachedResult(plainListFrame(list), list)
	encoding, err := DefaultPersistedSelfCodec.EncodeResult(ctx, nil, res)
	require.NoError(t, err)
	item := func(value string) PersistedResultEnvelope {
		return PersistedResultEnvelope{
			Version:    persistedResultEnvelopeVersion,
			Kind:       persistedResultKindScalar,
			TypeName:   "String",
			ScalarJSON: []byte(strconv.Quote(value)),
		}
	}
	require.Equal(t, PersistedResultEnvelope{
		Version:  persistedResultEnvelopeVersion,
		Kind:     persistedResultKindList,
		TypeName: "String",
		Items:    []PersistedResultEnvelope{item("a"), item("b")},
	}, encoding.Envelope)
	require.Empty(t, encoding.SnapshotLinks)

	// A description of the parts is checked against it too.
	wrong := newDetachedResult(&ResultCall{Kind: ResultCallKindField, Field: "inline", Type: &ResultCallType{NamedType: "String", NonNull: true}}, list)
	_, err = encodePersistedResult(ctx, nil, wrong, &partDescription{})
	require.ErrorContains(t, err, "does not declare a list")
}

// TestPlainListsHaveNoPartsToDescribe: describing the parts of a list of
// plain values builds no encoding, as describing any other value does not.
func TestPlainListsHaveNoPartsToDescribe(t *testing.T) {
	t.Parallel()

	for name, list := range map[string]Typed{
		"strings":  Array[String]{"a", "b"},
		"integers": Array[Int]{1, 2},
		"booleans": Array[Boolean]{true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			res := newDetachedResult(plainListFrame(list), list)
			description := &partDescription{}
			encoding, err := encodePersistedResult(t.Context(), nil, res, description)
			require.NoError(t, err)
			require.Equal(t, PersistedResultEncoding{}, encoding)
			require.Empty(t, description.complete)
		})
	}
}

// TestFloatListsAreDescribedAsBefore: a float that cannot be encoded fails the
// description of a list's parts, as it fails the encoding.
func TestFloatListsAreDescribedAsBefore(t *testing.T) {
	t.Parallel()

	list := Array[Float]{1, Float(math.NaN())}
	res := newDetachedResult(plainListFrame(list), list)
	_, err := encodePersistedResult(t.Context(), nil, res, &partDescription{})
	require.ErrorContains(t, err, "NaN")
	_, err = DefaultPersistedSelfCodec.EncodeResult(t.Context(), nil, res)
	require.ErrorContains(t, err, "NaN")
}

// TestPlainListsAreHandledPerList: a list of 10,000 strings is walked,
// collected for snapshot owners and described with the work of the list, not
// of its items (each of which was a copy of the list's call and a result).
func TestPlainListsAreHandledPerList(t *testing.T) {
	const items = 10_000
	list := make(Array[String], items)
	for i := range list {
		list[i] = String(strconv.Itoa(i))
	}
	frame := persistCodecFrame("inline", list)
	res := newDetachedResult(frame, list)

	for name, run := range map[string]func() error{
		"walking": func() error {
			return walkInlineValues(res, frame, nil, true, func(AnyResult, PersistedRefPath) error {
				return nil
			})
		},
		"collecting snapshot owners": func() error {
			links, err := collectSnapshotOwnerLinks(t.Context(), list, frame, false)
			require.Empty(t, links)
			return err
		},
		"describing parts": func() error {
			_, err := encodePersistedResult(t.Context(), nil, res, &partDescription{})
			return err
		},
	} {
		var err error
		allocs := testing.AllocsPerRun(3, func() { err = run() })
		require.NoError(t, err, name)
		require.Less(t, allocs, 100.0, "%s allocates per item: %.0f allocations for %d items", name, allocs, items)
	}
}

// TestListItemsHoldOneCopyOfTheCall: an item of a list holds the one copy of
// the list's call made for it, set to its position and type, which changing
// leaves the list's call as it was.
func TestListItemsHoldOneCopyOfTheCall(t *testing.T) {
	// AllocsPerRun counts every goroutine's allocations: no test runs in
	// parallel with it.
	for _, test := range []struct {
		name string
		list interface {
			Typed
			Enumerable
		}
	}{
		{"array", Array[String]{"a", "b", "c"}},
		{"dynamic array", DynamicArrayOutput{Elem: String(""), Values: []Typed{String("a"), String("b"), String("c")}}},
		{"dynamic input array", DynamicArrayInput{Elem: String(""), Values: []Input{String("a"), String("b"), String("c")}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			frame := plainListFrame(test.list)
			recipe := frame.clone()

			item, err := test.list.NthValue(2, frame)
			require.NoError(t, err)
			itemFrame := item.cacheSharedResult().loadResultCall()
			require.NotSame(t, frame, itemFrame)
			require.EqualValues(t, 2, itemFrame.Nth)
			require.Equal(t, frame.Type.Elem, itemFrame.Type)
			require.Equal(t, frame.Args, itemFrame.Args)
			require.NotSame(t, frame.Args[0], itemFrame.Args[0], "the item's call is a copy")

			itemFrame.Args[0].Value.ListItems[0].StringValue = "changed"
			itemFrame.Field = "changed"
			require.Equal(t, recipe.Args, frame.Args)
			require.Equal(t, recipe.Field, frame.Field)
			require.Zero(t, frame.Nth)

			one := testing.AllocsPerRun(10, func() { _ = frame.clone() })
			nth := testing.AllocsPerRun(10, func() { _, _ = test.list.NthValue(2, frame) })
			require.Less(t, nth, one*3/2, "an item makes one copy of the call (%.0f allocations to copy it, %.0f for the item)", one, nth)
		})
	}
}
