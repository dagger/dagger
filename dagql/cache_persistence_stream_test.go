package dagql

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"runtime/metrics"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"
)

// streamSaveTestValue is a value whose saved encoding is large and made
// afresh at each encode, as a container's or a directory's is, so the heap
// during a save shows how many rows' encodings the save holds at once.
type streamSaveTestValue struct {
	size     int
	onEncode func()
	err      error
}

func (*streamSaveTestValue) Type() *ast.Type {
	return &ast.Type{NamedType: "StreamSaveTestValue", NonNull: true}
}

func (v *streamSaveTestValue) EncodePersistedObject(context.Context, *PersistEncodeContext) (PersistedObjectEncoding, error) {
	if v.onEncode != nil {
		v.onEncode()
	}
	if v.err != nil {
		return PersistedObjectEncoding{}, v.err
	}
	return PersistedObjectEncoding{JSON: json.RawMessage(`"` + strings.Repeat("s", v.size) + `"`)}, nil
}

func init() {
	RegisterPersistedObjectFamily(PersistedObjectFamily{
		Name: "dagql_test.StreamSaveTestValue", Typed: (*streamSaveTestValue)(nil), Visitor: PersistedNoReferences{},
	})
}

// A save writes each row as it encodes it, so while it encodes one row it
// holds no earlier row's encoding: its live heap rises by about one row, not
// by every row it has written so far.
//
// Not parallel: the live heap is the whole process's, and Go starts parallel
// tests only once every sequential one has finished, so nothing else
// allocates while this measures. Nor is the save checked against a full one
// (TestMain), which encodes every row again.
func TestCachePersistenceSaveHoldsOneRowEncodingAtATime(t *testing.T) {
	const rows = 32
	const rowSize = 2 << 20
	check := testPersistFullSave
	testPersistFullSave = nil
	defer func() { testPersistFullSave = check }()

	ctx, cache, srv := persistedListTestCache(t, filepath.Join(t.TempDir(), "cache.db"))
	values := make([]*streamSaveTestValue, rows)
	for i := range values {
		values[i] = &streamSaveTestValue{size: rowSize}
		persistedListTestResult(t, ctx, cache, srv, fmt.Sprintf("stream-save-%d", i), values[i])
	}

	liveHeap := func() int64 {
		runtime.GC()
		sample := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
		metrics.Read(sample)
		return int64(sample[0].Value.Uint64())
	}
	var encodes int
	var peak int64
	for _, value := range values {
		value.onEncode = func() {
			encodes++
			peak = max(peak, liveHeap())
		}
	}

	before := liveHeap()
	require.NoError(t, cache.persistCurrentState(ctx))
	require.Equal(t, rows, encodes, "the save encodes each row once")
	rise := peak - before
	t.Logf("live heap %d MiB before the save, rising at most %d MiB while it encoded %d rows of %d MiB", before>>20, rise>>20, rows, rowSize>>20)
	require.Less(t, rise, int64(rows*rowSize/4), "the save held earlier rows' encodings while encoding a later one")

	saved, err := cache.pdb.ListMirrorResults(ctx)
	require.NoError(t, err)
	var full int
	for _, row := range saved {
		if len(row.SelfPayload) > rowSize {
			full++
		}
	}
	require.Equal(t, rows, full, "every row is saved whole")
}

// An engine's save that cannot encode a row leaves that row out, with the
// stored roots that own it, and saves everything else: one row must not cost
// the engine its whole store, which a failed save does (a store left dirty is
// discarded at the next start). The row comes back with the next save that
// can encode it.
func TestCachePersistenceSaveLeavesOutUnencodableRow(t *testing.T) {
	t.Parallel()

	ctx, cache, srv := persistedListTestCache(t, filepath.Join(t.TempDir(), "cache.db"))
	values := make([]*streamSaveTestValue, 3)
	ids := make([]uint64, len(values))
	for i := range values {
		values[i] = &streamSaveTestValue{size: 16}
		res := persistedListTestResult(t, ctx, cache, srv, fmt.Sprintf("failed-save-%d", i), values[i])
		id, err := cache.PersistedResultID(res)
		require.NoError(t, err)
		ids[i] = id
	}
	rowIDs := func() map[int64]int {
		t.Helper()
		rows, err := cache.pdb.ListMirrorResults(ctx)
		require.NoError(t, err)
		sizes := make(map[int64]int, len(rows))
		for _, row := range rows {
			sizes[row.ID] = len(row.SelfPayload)
		}
		return sizes
	}
	require.NoError(t, cache.persistCurrentState(ctx))
	saved := rowIDs()
	require.GreaterOrEqual(t, len(saved), len(values))

	// The save writes rows in their results' order, so the last result's
	// row fails after the others' new encodings are written.
	last := 0
	for i, id := range ids {
		if id > ids[last] {
			last = i
		}
	}
	for _, value := range values {
		value.size = 32
	}
	values[last].err = errors.New("stream save test: encode failed")
	require.NoError(t, cache.persistCurrentState(ctx))

	after := rowIDs()
	require.Len(t, after, len(saved)-1, "only the row that cannot be encoded is left out")
	for i, id := range ids {
		size, found := after[int64(id)]
		if i == last {
			require.False(t, found, "the row that cannot be encoded is not saved, in any earlier form")
			continue
		}
		require.True(t, found, "a row that encodes is saved beside one that does not")
		require.Greater(t, size, saved[int64(id)], "and saved as it is now")
	}
	require.Nil(t, cache.persistRefused, "a save's refusals do not outlive it")

	// The next save compares with the store as that one left it, and writes
	// what it left out.
	values[last].err = nil
	require.NoError(t, cache.persistCurrentState(ctx))
	fixed := rowIDs()
	require.Len(t, fixed, len(saved))
	require.Contains(t, fixed, int64(ids[last]))
}

// A stored root that owns a row the save cannot encode is left out with it,
// while a root that shares another of its dependencies is saved with that
// dependency.
func TestCachePersistenceSaveLeavesOutOwnersOfUnencodableRow(t *testing.T) {
	t.Parallel()

	ctx, cache, srv := persistedListTestCache(t, filepath.Join(t.TempDir(), "cache.db"))
	bad := &streamSaveTestValue{size: 16, err: errors.New("stream save test: encode failed")}
	badRes := persistedListTestResult(t, ctx, cache, srv, "owned-bad", bad)
	sharedRes := persistedListTestResult(t, ctx, cache, srv, "owned-shared", &streamSaveTestValue{size: 16})
	owner := persistedListTestResult(t, ctx, cache, srv, "owner", &streamSaveTestValue{size: 16})
	other := persistedListTestResult(t, ctx, cache, srv, "other", &streamSaveTestValue{size: 16})
	require.NoError(t, cache.AddExplicitDependency(ctx, owner, badRes, "test"))
	require.NoError(t, cache.AddExplicitDependency(ctx, owner, sharedRes, "test"))
	require.NoError(t, cache.AddExplicitDependency(ctx, other, sharedRes, "test"))
	id := func(res AnyResult) int64 {
		t.Helper()
		id, err := cache.PersistedResultID(res)
		require.NoError(t, err)
		return int64(id)
	}

	require.NoError(t, cache.persistCurrentState(ctx))
	rows, err := cache.pdb.ListMirrorResults(ctx)
	require.NoError(t, err)
	saved := map[int64]bool{}
	for _, row := range rows {
		saved[row.ID] = true
	}
	require.False(t, saved[id(badRes)])
	require.False(t, saved[id(owner)], "a root that owns the row is left out with it")
	require.True(t, saved[id(other)])
	require.True(t, saved[id(sharedRes)], "what another root owns too is saved for it")
}
