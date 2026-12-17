package dagql

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// A restore's part merges as a merge from the Cloud does: the same records
// land, and the reply says the same.
func TestRestoreValuesMergesAsMergeValues(t *testing.T) {
	t.Parallel()
	bundle, _ := mergeTestSource(t, "root", "value")
	mctx, m, _ := transferTestCache(t)
	merged, err := m.MergeValues(mctx, cloudCacheID, bundle)
	require.NoError(t, err)
	rctx, r, _ := transferTestCache(t)
	restored, err := r.RestoreValues(rctx, bundle, nil, "")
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
	ctx, cloud, r, p := storedBundleTestCloud(t, "root")
	now := time.Now().Unix()
	first, err := cloud.StoredBundle(ctx, []uint64{p}, now, &HeldBy{Cache: "cache-fresh"})
	require.NoError(t, err)
	second, err := cloud.StoredBundle(ctx, []uint64{r}, now, &HeldBy{Cache: "cache-fresh", Also: heldWhateverChanged(p)})
	require.NoError(t, err)
	require.Equal(t, map[uint64]bool{p: true}, heldByAlsoTestHeld(second.Bundle), "the second part holds the first's record")

	wctx, w, _ := transferTestCache(t)
	want1, err := w.RestoreValues(wctx, first.Bundle, nil, "")
	require.NoError(t, err)
	want2, err := w.RestoreValues(wctx, second.Bundle, nil, "")
	require.NoError(t, err)
	require.True(t, want2.Committed)

	gctx, g, _ := transferTestCache(t)
	checked, err := g.CheckRestoreValues(second.Bundle)
	require.NoError(t, err)
	require.Positive(t, checked.Took())
	got1, err := g.RestoreValues(gctx, first.Bundle, nil, "")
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
	again, err := g.CheckRestoreValues(second.Bundle)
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
	bundle := exportTestBundle(t, actx, a, rc, rd)
	ctx, cloud := storedPartTestCache(t, WithBlobStore())
	merged, err := cloud.MergeValues(ctx, "cache-a", bundle)
	require.NoError(t, err)
	numberOf := func(res AnyResult) uint64 {
		t.Helper()
		for _, value := range merged.Values {
			for _, sent := range bundle.Values {
				if sent.Ordinal == value.Ordinal && sent.SenderNumber == uint64(res.cacheSharedResult().id) {
					return value.Number
				}
			}
		}
		t.Fatal("the Cloud has no entry for the result")
		return 0
	}
	na, nb, nc, nd := numberOf(ra), numberOf(rb), numberOf(rc), numberOf(rd)

	now := time.Now().Unix()
	partB, err := cloud.StoredBundle(ctx, []uint64{nb}, now, &HeldBy{Cache: "cache-fresh", Also: heldWhateverChanged(na)})
	require.NoError(t, err)
	require.Equal(t, map[uint64]bool{na: true}, heldByAlsoTestHeld(partB.Bundle), "B holds A's record")
	partD, err := cloud.StoredBundle(ctx, []uint64{nd}, now, &HeldBy{Cache: "cache-fresh"})
	require.NoError(t, err)
	require.Empty(t, heldByAlsoTestHeld(partD.Bundle), "D holds nothing")
	partC, err := cloud.StoredBundle(ctx, []uint64{nc}, now, &HeldBy{Cache: "cache-fresh", Also: heldWhateverChanged(nb)})
	require.NoError(t, err)
	require.Equal(t, map[uint64]bool{nb: true}, heldByAlsoTestHeld(partC.Bundle), "C holds B's record")
	var recipeB digest.Digest
	for _, value := range partC.Bundle.Values {
		if value.Held != "" {
			recipeB = value.Held
		}
	}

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

	refused, err := engine.RestoreValues(ectx, partB.Bundle, nil, "b")
	require.NoError(t, err)
	require.False(t, refused.Committed)
	require.NotEmpty(t, refused.Stale, "B names a record the cache doesn't hold")
	require.Equal(t, before, entries(), "a refused part commits nothing")

	landed, err := engine.RestoreValues(ectx, partD.Bundle, nil, "d")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, landed.Release(context.Background())) })
	require.True(t, landed.Committed)
	require.Empty(t, landed.Stale)
	require.Equal(t, before+len(partD.Bundle.Values), entries(), "D lands its own rows, and nothing of B")
	require.False(t, holdsB())

	octx, other, _ := transferTestCache(t)
	alone, err := other.RestoreValues(octx, partD.Bundle, nil, "d")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, alone.Release(context.Background())) })
	require.Equal(t, alone.Rows, landed.Rows, "as on a cache that was never sent B")
	require.Len(t, landed.Imported(), len(alone.Imported()))

	again, err := engine.RestoreValues(ectx, partC.Bundle, nil, "c")
	require.NoError(t, err)
	require.False(t, again.Committed)
	require.NotEmpty(t, again.Stale, "C names B's record, which the refused part would have landed")
	require.Equal(t, before+len(partD.Bundle.Values), entries(), "and commits nothing")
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
	for _, value := range bundle.Values {
		walk(value.Record.Envelope)
	}
	return copies
}

// sharesBytes reports whether a and b are the same bytes in memory.
func sharesBytes(a, b []byte) bool {
	return len(a) > 0 && len(a) == len(b) && &a[0] == &b[0]
}

// restoreTestSet is a set a Cloud sends: an object, whose payload is in its
// record's ObjectJSON, that depends on a string, whose payload is in
// ScalarJSON. Each record carries its parts, as a restore's set files' do, so
// a restore leaves the records unprepared.
func restoreTestSet(t *testing.T) ValueBundle {
	t.Helper()
	actx, a, asrv := transferTestCache(t)
	root := persistedListTestResult(t, actx, a, asrv, "set-object", &transferTestValue{Text: "object"})
	transferTestDependency(a, actx, root, persistedListTestResult(t, actx, a, asrv, "set-dep", String("dep")))
	exported := exportTestBundle(t, actx, a, root)
	require.Len(t, exported.Values, 2)

	ctx, cloud := storedPartTestCache(t, WithBlobStore())
	reply, err := cloud.MergeValues(ctx, "cache-a", exported)
	require.NoError(t, err)
	var number uint64
	for _, value := range reply.Values {
		for _, sent := range exported.Values {
			if sent.Ordinal == value.Ordinal && sent.SenderNumber == uint64(root.cacheSharedResult().id) {
				number = value.Number
			}
		}
	}
	require.NotZero(t, number)
	got, err := cloud.StoredBundle(ctx, []uint64{number}, time.Now().Unix(), nil)
	require.NoError(t, err)
	bundle, err := cloneValueBundle(got.Bundle)
	require.NoError(t, err)
	require.Len(t, bundle.Values, 2)
	var objects, scalars int
	for _, value := range bundle.Values {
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
// because its caller may change or reuse its input. The part is a set a Cloud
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
		for i, value := range bundle.Values {
			sent := value.Record.Envelope
			for _, pair := range []struct {
				sent, restored, merged []byte
				count                  *int
			}{
				{sent.ObjectJSON, checked.prep.bundle.Values[i].Record.Envelope.ObjectJSON, merged.bundle.Values[i].Record.Envelope.ObjectJSON, &objects},
				{sent.ScalarJSON, checked.prep.bundle.Values[i].Record.Envelope.ScalarJSON, merged.bundle.Values[i].Record.Envelope.ScalarJSON, &scalars},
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
				for _, sent := range bundle.Values {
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
