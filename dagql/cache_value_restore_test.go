package dagql

import (
	"bytes"
	"context"
	"testing"

	"github.com/dagger/dagger/engine/remotecache/protocoltest"
	"github.com/stretchr/testify/require"
)

// A restore's part merges as a merge from the Cloud does: the same records
// land, and the reply says the same.
func TestRestoreValuesMergesAsMergeValues(t *testing.T) {
	t.Parallel()
	bundle := mergeTestSource(t, "root", "value")
	mctx, m, _ := transferTestCache(t)
	merged, err := m.MergeValues(mctx, cloudCacheID, protocoltest.Download(bundle))
	require.NoError(t, err)
	rctx, r, _ := transferTestCache(t)
	restored, err := r.RestoreValues(rctx, protocoltest.Download(bundle), nil, "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, restored.Release(context.Background())) })
	require.True(t, restored.Committed)
	require.Equal(t, merged.Rows, restored.Rows)
	require.Len(t, restored.Imported(), len(merged.Imported()))
	require.Len(t, restored.Values, len(merged.Values))
	r.egraphMu.RLock()
	defer r.egraphMu.RUnlock()
	for _, value := range restored.Imported() {
		require.NotNil(t, r.resultsByID[sharedResultID(value.ResultID)], "the restored record has its entry")
	}
}

// A restore checks a file's next part while the part before it merges
// (CheckRestoreValues), and merges it after that part has committed
// (RestoreCheckedValues), as RestoreValues would have merged it then: a held
// row naming the earlier part's record holds, since the rest of the
// preparation reads the cache as it stands when the part merges. A checked
// part merges once.
func TestRestoreCheckedValuesMergesAsRestoreValues(t *testing.T) {
	t.Parallel()
	store, r, p := storeTestPair(t, "root")
	// The second part holds the first's record.
	first, second := store.bundle(p), store.bundleFor([]uint64{p}, r)

	wctx, w, _ := transferTestCache(t)
	want1, err := w.RestoreValues(wctx, first, nil, "")
	require.NoError(t, err)
	want2, err := w.RestoreValues(wctx, second, nil, "")
	require.NoError(t, err)
	require.True(t, want2.Committed)

	gctx, g, _ := transferTestCache(t)
	checked, err := g.CheckRestoreValues(second)
	require.NoError(t, err)
	require.Positive(t, checked.Took())
	got1, err := g.RestoreValues(gctx, first, nil, "")
	require.NoError(t, err)
	got2, err := g.RestoreCheckedValues(gctx, checked, nil, "")
	require.NoError(t, err)
	require.True(t, got2.Committed)
	require.Empty(t, got2.Stale)
	require.Equal(t, want1.Rows, got1.Rows)
	require.Equal(t, want2.Rows, got2.Rows)
	require.Equal(t, 1, got2.Rows.Held, "the held row holds on the first part's record")
	require.Len(t, got2.Imported(), len(want2.Imported()))
	for _, reply := range []MergeReply{want1, want2, got1, got2} {
		require.NoError(t, reply.Release(context.Background()))
	}

	_, err = g.RestoreCheckedValues(gctx, checked, nil, "")
	require.ErrorContains(t, err, "merged already")
	octx, other, _ := transferTestCache(t)
	again, err := g.CheckRestoreValues(second)
	require.NoError(t, err)
	_, err = other.RestoreCheckedValues(octx, again, nil, "")
	require.ErrorContains(t, err, "another cache")
}

// A part of a set file is a closed bundle: each row a record references is a
// row of the part, or a held row, which the cache checks against what it
// holds and refuses the part whole for, committing nothing. So the parts of a
// file after a refused part merge on their own: one that references only its
// own rows lands exactly them, as on a cache that was never sent the refused
// part, and one whose held row names a record of the refused part is refused
// in its turn. Here the refused part B holds A's record, which the cache
// never got; D carries one record and nothing else; C holds B's record.
func TestRestoreValuesMergesAPartAfterARefusedPart(t *testing.T) {
	t.Parallel()
	actx, a, asrv := transferTestCache(t)
	ra := persistedListTestResult(t, actx, a, asrv, "closed-a", &transferTestValue{Text: "a"})
	rb := persistedListTestResult(t, actx, a, asrv, "closed-b", &transferTestValue{Text: "b"})
	rc := persistedListTestResult(t, actx, a, asrv, "closed-c", &transferTestValue{Text: "c"})
	rd := persistedListTestResult(t, actx, a, asrv, "closed-d", &transferTestValue{Text: "d"})
	transferTestDependency(a, actx, rb, ra)
	transferTestDependency(a, actx, rc, rb)
	store := newTestStore(t)
	store.merge(uploadTestBundle(t, actx, a, rc, rd))
	na, nb, nc, nd := store.numberOf(a, ra), store.numberOf(a, rb), store.numberOf(a, rc), store.numberOf(a, rd)
	// B holds A's record, C holds B's, and D holds nothing.
	partB, partC, partD := store.bundleFor([]uint64{na}, nb), store.bundleFor([]uint64{nb}, nc), store.bundle(nd)
	recipeB := store.entry(nb).about.Recipe

	ectx, engine, _ := transferTestCache(t)
	entries := func() int {
		engine.egraphMu.RLock()
		defer engine.egraphMu.RUnlock()
		return len(engine.resultsByID)
	}
	holdsB := func() bool {
		engine.egraphMu.RLock()
		defer engine.egraphMu.RUnlock()
		return engine.currentEntryForRecipeLocked(recipeB) != nil
	}
	before := entries()

	refused, err := engine.RestoreValues(ectx, partB, nil, "b")
	require.NoError(t, err)
	require.False(t, refused.Committed)
	require.NotEmpty(t, refused.Stale, "B names a record the cache doesn't hold")
	require.Equal(t, before, entries(), "a refused part commits nothing")

	landed, err := engine.RestoreValues(ectx, partD, nil, "d")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, landed.Release(context.Background())) })
	require.True(t, landed.Committed)
	require.Empty(t, landed.Stale)
	require.Equal(t, before+len(partD.Rows), entries(), "D lands its own rows, and nothing of B")
	require.False(t, holdsB())

	octx, other, _ := transferTestCache(t)
	alone, err := other.RestoreValues(octx, partD, nil, "d")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, alone.Release(context.Background())) })
	require.Equal(t, alone.Rows, landed.Rows, "as on a cache that was never sent B")
	require.Len(t, landed.Imported(), len(alone.Imported()))

	again, err := engine.RestoreValues(ectx, partC, nil, "c")
	require.NoError(t, err)
	require.False(t, again.Committed)
	require.NotEmpty(t, again.Stale, "C names B's record, which the refused part would have landed")
	require.Equal(t, before+len(partD.Rows), entries(), "and commits nothing")
	require.False(t, holdsB())
}

// restoreTestPayloads are copies of the bytes of every payload of bundle's
// records, to compare with what a restore leaves of them.
func restoreTestPayloads(bundle ValueBundle) [][]byte {
	var copies [][]byte
	var walk func(env PersistedResultEnvelope)
	walk = func(env PersistedResultEnvelope) {
		copies = append(copies, bytes.Clone(env.ObjectJSON), bytes.Clone(env.ScalarJSON))
		for _, item := range env.Items {
			walk(item)
		}
	}
	for _, value := range bundle.Rows {
		walk(value.Record.Envelope)
	}
	return copies
}

// sharesBytes reports whether a and b are the same bytes in memory.
func sharesBytes(a, b []byte) bool {
	return len(a) > 0 && len(a) == len(b) && &a[0] == &b[0]
}

// restoreTestSet is a set a store sends: an object, whose payload is in its
// record's ObjectJSON, that depends on a string, whose payload is in
// ScalarJSON. Each record carries its parts, as a restore's set files' do, so
// a restore leaves the records unprepared.
func restoreTestSet(t *testing.T) ValueBundle {
	t.Helper()
	actx, a, asrv := transferTestCache(t)
	root := persistedListTestResult(t, actx, a, asrv, "set-object", &transferTestValue{Text: "object"})
	transferTestDependency(a, actx, root, persistedListTestResult(t, actx, a, asrv, "set-dep", String("dep")))
	exported := uploadTestBundle(t, actx, a, root)
	require.Len(t, exported.Rows, 2)

	store := newTestStore(t)
	bundle := store.bundle(store.merge(exported)...)
	require.Len(t, bundle.Rows, 2)
	var objects, scalars int
	for _, value := range bundle.Rows {
		require.NotNil(t, value.Parts, "the record carries its parts")
		if len(value.Record.Envelope.ObjectJSON) > 0 {
			objects++
		}
		if len(value.Record.Envelope.ScalarJSON) > 0 {
			scalars++
		}
	}
	require.Equal(t, 1, objects)
	require.Equal(t, 1, scalars)
	return bundle
}

// A restore checks a part without copying the bytes of its records' payloads,
// so that each record's JSON is in memory once: a merge's check copies them,
// because its caller may change or reuse its input. The part is a set a store
// sends (restoreTestSet), as a restore's set files are: its records, an
// object's and a string's, carry their parts, so the entries the commit
// creates keep the part's own bytes, unprepared until their first use. Nothing
// writes into the bytes while the part is checked, prepared and committed,
// which a commit that prepares the part in full a second time does again: the
// part's bytes are the same after, as the restore's caller, which leaves them
// to the entries that keep them, needs them to be.
func TestRestoreCheckSharesPayloadBytes(t *testing.T) {
	t.Parallel()
	bundle := restoreTestSet(t)
	want := restoreTestPayloads(bundle)

	t.Run("a restore's check shares and a merge's check copies", func(t *testing.T) {
		t.Parallel()
		_, c, _ := transferTestCache(t)
		checked, err := c.CheckRestoreValues(bundle)
		require.NoError(t, err)
		merged, err := c.checkValueMerge(cloudCacheID, bundle, false)
		require.NoError(t, err)
		var objects, scalars int
		for i, value := range bundle.Rows {
			sent := value.Record.Envelope
			for _, pair := range []struct {
				sent, restored, merged []byte
				count                  *int
			}{
				{sent.ObjectJSON, checked.prep.bundle.Rows[i].Record.Envelope.ObjectJSON, merged.bundle.Rows[i].Record.Envelope.ObjectJSON, &objects},
				{sent.ScalarJSON, checked.prep.bundle.Rows[i].Record.Envelope.ScalarJSON, merged.bundle.Rows[i].Record.Envelope.ScalarJSON, &scalars},
			} {
				if len(pair.sent) == 0 {
					continue
				}
				*pair.count++
				require.True(t, sharesBytes(pair.sent, pair.restored), "the restore's check carries the part's bytes")
				require.False(t, sharesBytes(pair.sent, pair.merged), "a merge's check copies them")
				require.Equal(t, pair.sent, pair.merged)
			}
		}
		require.NotZero(t, objects, "an object's payload")
		require.NotZero(t, scalars, "a scalar's payload")
	})

	for _, test := range []struct {
		name string
		// full is whether the commit prepares the part in full a second time:
		// the engine holds an entry of a record's recipe, which the first
		// preparation keeps, and it expires before the commit.
		full bool
	}{{name: "prepared once"}, {name: "prepared in full again", full: true}} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx, c, srv := transferTestCache(t)
			var local AnyResult
			if test.full {
				local = persistedListTestResult(t, ctx, c, srv, "set-dep", String("dep"))
			}
			prepared := 0
			c.testTransferPlanPrepared = func(i int) error {
				if i == 1 {
					prepared++
				}
				return nil
			}
			checked, err := c.CheckRestoreValues(bundle)
			require.NoError(t, err)
			mctx := withCacheWork(ctx, workRestore)
			p, err := c.prepareCheckedMerge(mctx, cloudCacheID, checked.input, checked.prep)
			require.NoError(t, err)
			p.restore, p.hold = true, true
			if test.full {
				mergeTestExpire(c, local.cacheSharedResult())
			}
			reply, err := c.CommitValueMerge(mctx, p)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reply.Release(context.Background())) })
			require.True(t, reply.Committed)
			if test.full {
				require.Equal(t, 2, prepared, "prepared light, then in full")
			}
			require.Equal(t, want, restoreTestPayloads(bundle), "the part's bytes are as they were sent")

			// Every entry the commit installed keeps the part's own bytes.
			c.egraphMu.RLock()
			defer c.egraphMu.RUnlock()
			var objects, scalars int
			for _, landed := range reply.Values {
				for _, sent := range bundle.Rows {
					if sent.Ordinal != landed.Ordinal {
						continue
					}
					res := c.resultsByID[sharedResultID(landed.Number)]
					require.NotNil(t, res)
					require.NotNil(t, res.persistedEnvelope, "the record is installed unprepared")
					for _, pair := range []struct {
						sent, kept []byte
						count      *int
					}{
						{sent.Record.Envelope.ObjectJSON, res.persistedEnvelope.ObjectJSON, &objects},
						{sent.Record.Envelope.ScalarJSON, res.persistedEnvelope.ScalarJSON, &scalars},
					} {
						if len(pair.sent) == 0 {
							continue
						}
						*pair.count++
						require.True(t, sharesBytes(pair.sent, pair.kept), "the entry keeps the part's bytes")
					}
				}
			}
			require.NotZero(t, objects, "an object's payload")
			require.NotZero(t, scalars, "a scalar's payload")
		})
	}
}
