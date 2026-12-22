package core

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
)

// describedContent collects what fill collects twice, plainly and describing
// it, and returns the digest, which is the same both ways, and the
// description, as the fields of an object of type T.
func describedContent(t *testing.T, fill func(*CollectedContent) error) (digest.Digest, *dagql.ResultCall) {
	t.Helper()
	plain := NewCollectedContent(new(dagql.HeldDigests))
	require.NoError(t, fill(plain))
	described := NewCollectedContent(new(dagql.HeldDigests))
	described.describer = &contentDescriber{}
	described.describer.open = &described.describer.root
	described.describer.object("T", "m", 0)
	require.NoError(t, fill(described))
	require.Equal(t, plain.Digest(), described.Digest(), "describing changes no digest")
	return described.Digest(), described.describer.root.object
}

// unknownField collects v, a value as a private field holds it, under the
// name f.
func unknownField(ctx context.Context, f string, v any) func(*CollectedContent) error {
	return func(content *CollectedContent) error {
		return content.CollectKeyed(f, func() error { return content.CollectUnknown(ctx, v) })
	}
}

func encodeArgs(t *testing.T, call *dagql.ResultCall) string {
	t.Helper()
	enc, err := json.Marshal(call.Args)
	require.NoError(t, err)
	return string(enc)
}

// Two values have one digest exactly where they have one description, so the
// walk that compares descriptions tells apart what the cache does.
func TestDescriptionTellsApartWhatTheDigestDoes(t *testing.T) {
	ctx := context.Background()
	values := map[string]any{
		"string":          "x",
		"other string":    "y",
		"int":             json.Number("5"),
		"float":           json.Number("5.5"),
		"same float":      5.5,
		"true":            true,
		"null":            nil,
		"empty list":      []any{},
		"empty map":       map[string]any{},
		"list":            []any{"a", json.Number("1")},
		"list with null":  []any{nil, "a"},
		"other list":      []any{"a"},
		"map":             map[string]any{"k": []any{"a"}},
		"other map key":   map[string]any{"j": []any{"a"}},
		"other map value": map[string]any{"k": []any{"b"}},
		"empty key":       map[string]any{"": "a"},
		"other empty key": map[string]any{"": "b"},
		"float spelled":   json.Number("5.0"),
		"float spelled 2": json.Number("5.00"),
		"beyond int64":    json.Number("9223372036854775808"),
		"beyond int64 2":  json.Number("9223372036854775809"),
		"zero":            json.Number("0"),
		"negative zero":   json.Number("-0"),
		"string of 5.0":   "5.0",
	}
	digests := map[string]digest.Digest{}
	descriptions := map[string]string{}
	for name, v := range values {
		dgst, call := describedContent(t, unknownField(ctx, "f", v))
		require.Len(t, call.Args, 1, name)
		require.Equal(t, "f", call.Args[0].Name, name)
		digests[name], descriptions[name] = dgst, encodeArgs(t, call)
	}
	for a := range values {
		for b := range values {
			require.Equal(t, digests[a] == digests[b], descriptions[a] == descriptions[b], "%s and %s", a, b)
		}
	}
	require.Equal(t, digests["float"], digests["same float"], "the JSON of the two is the same")
}

// A null a typed list leaves out keeps its place, as the digest hashes the
// items after it by their places.
func TestDescriptionKeepsPlacesOfSkippedItems(t *testing.T) {
	item := func(content *CollectedContent, i int) error {
		return content.CollectIndexed(i, func() error { return content.CollectJSONable("a") })
	}
	withNull := func(content *CollectedContent) error {
		return content.CollectKeyed("f", func() error {
			return content.collectList(func() error {
				content.describer.skipped()
				return item(content, 2)
			})
		})
	}
	without := func(content *CollectedContent) error {
		return content.CollectKeyed("f", func() error {
			return content.collectList(func() error { return item(content, 1) })
		})
	}
	dgstA, a := describedContent(t, withNull)
	dgstB, b := describedContent(t, without)
	require.NotEqual(t, dgstA, dgstB)
	require.Len(t, a.Args[0].Value.ListItems, 2)
	require.Equal(t, dagql.ResultCallLiteralKindNull, a.Args[0].Value.ListItems[0].Kind)
	require.Len(t, b.Args[0].Value.ListItems, 1)
}

// A keyed value the walk does not describe is hashed and left out of the
// description.
func TestDescriptionLeavesOutUnnamedValues(t *testing.T) {
	dgstA, a := describedContent(t, func(content *CollectedContent) error {
		return content.collectKeyed("hidden", "", false, func() error { return content.CollectJSONable("a") })
	})
	dgstB, _ := describedContent(t, func(content *CollectedContent) error {
		return content.collectKeyed("hidden", "", false, func() error { return content.CollectJSONable("b") })
	})
	require.NotEqual(t, dgstA, dgstB)
	require.Empty(t, a.Args)
}

// A walk that describes nothing makes nothing for the description. The values
// that it would record, an optional that is absent and a string, are the ones
// a module's fields hold in numbers.
func TestAWalkThatDescribesNothingAllocatesNothingForIt(t *testing.T) {
	// not parallel, since it counts allocations
	ctx := t.Context()
	content := NewCollectedContent(new(dagql.HeldDigests))
	require.Nil(t, content.describer)
	optional := &NullableType{}
	for name, collect := range map[string]func() error{
		"an SDK's absent optional": func() error { return content.collectSDKResult(ctx, optional, nil) },
		"an absent optional":       func() error { return optional.CollectContent(ctx, nil, content) },
		"a plain string":           func() error { return content.CollectJSONable("a") },
	} {
		t.Run(name, func(t *testing.T) {
			require.Zero(t, testing.AllocsPerRun(100, func() {
				if err := collect(); err != nil {
					t.Error(err)
				}
			}))
		})
	}

	var none *contentDescriber
	require.Zero(t, testing.AllocsPerRun(100, func() {
		none.list()
		none.mapping()
		none.result(1)
		none.standIn("sha256:a")
		none.skipped()
		none.null()
	}), "the methods that make a value check for no describer first")
}
