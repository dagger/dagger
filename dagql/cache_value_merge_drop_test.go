package dagql

import (
	"encoding/json"
	"fmt"
	"runtime"
	"slices"
	"testing"
	"weak"

	"github.com/dagger/dagger/engine/remotecache/protocoltest"
	"github.com/stretchr/testify/require"
)

// mergeTestDropStreams are bundle streams that exercise what a prepared merge
// lets go of: a record renumbered before its commit (a root whose child
// landed first), a root sent with an offer (an output with its owner), and a
// root sent above a held row.
func mergeTestDropStreams(t *testing.T) map[string][]ValueBundle {
	t.Helper()
	child, root := mergeTestMovingStream(t)
	heldChild, heldRoot := mergeTestHeldStream(t)
	ctx, source, srv := transferTestCache(t)
	owner := persistedListTestResult(t, ctx, source, srv, "drop-offer-owner", String("owner"))
	offered := persistedListTestResult(t, ctx, source, srv, "drop-offered-root", &transferTestValue{Text: "offered"})
	mergeTestOfferOn(t, ctx, source, offered, "/offered", owner)
	withOffer := cloudTestBundle(t, ctx, source, offered)
	require.Len(t, withOffer.Rows, 2, "the offered root and its offer's owner")
	require.Len(t, withOffer.Outputs, 1, "the offered root goes with its offer")
	return map[string][]ValueBundle{
		"moved":   {child, root},
		"offered": {withOffer},
		"held":    {heldChild, heldRoot},
	}
}

// mergeTestHeldStream is an engine's export of a child, and then of a root
// above it that sends the child as a held row.
func mergeTestHeldStream(t *testing.T) (child, root ValueBundle) {
	t.Helper()
	ctx, engine, srv := transferTestCache(t)
	c := persistedListTestResult(t, ctx, engine, srv, "drop-held-child", String("child"))
	r := persistedListTestResult(t, ctx, engine, srv, "drop-held-root", String("root"))
	transferTestDependency(engine, ctx, r, c)
	child = exportTestBundle(t, ctx, engine, c)
	root = engineHeldTestBundle(t, engine, exportTestBundle(t, ctx, engine, r), c)
	require.Len(t, root.Rows, 2, "the root and its held child")
	return child, root
}

// mergeTestSentOffers counts the offers the bundle sends for the row at
// ordinal: its record's and its outputs with chains, which an engine embeds
// in the record as offers (embedMergedParts).
func mergeTestSentOffers(bundle ValueBundle, ordinal TransferOrdinal) int {
	n := len(mergeTestBundleRow(bundle, ordinal).Record.Envelope.PendingOffers)
	for _, output := range bundle.Outputs {
		if output.Ordinal == ordinal && output.Chain != nil {
			n++
		}
	}
	return n
}

// A prepared merge waiting for its commit holds no copy of its bundle's
// payloads or call frames: of each row, only its own fields and its offers,
// which the commit's closure reads, and of each record's entry in the
// private cache it derived identities in, only the frame its plan keeps. The
// commit reads each record as prepared, and commits.
func TestPreparedMergeHoldsNoCopyOfItsRecords(t *testing.T) {
	t.Parallel()
	for streamName, bundles := range mergeTestDropStreams(t) {
		t.Run(streamName, func(t *testing.T) {
			t.Parallel()
			ctx, c, _ := transferTestCache(t)
			for _, bundle := range bundles {
				p, err := c.PrepareValueMerge(ctx, cloudCacheID, protocoltest.Download(bundle))
				require.NoError(t, err)
				require.NotEmpty(t, p.prep.bundle.Rows)
				for _, row := range p.prep.bundle.Rows {
					require.Equal(t, PersistedRecord{Envelope: PersistedResultEnvelope{PendingOffers: row.Record.Envelope.PendingOffers}}, row.Record,
						"row %d holds no copy of its record", row.Ordinal)
					require.Equal(t, mergeTestSentOffers(bundle, row.Ordinal), len(row.Record.Envelope.PendingOffers),
						"an engine's row keeps its offers")
				}
				for id, plan := range p.prep.plans {
					if p.prep.held[id] {
						continue
					}
					require.NotNil(t, plan.frame, "row %d's plan keeps its frame", id)
				}
				reply, err := c.CommitValueMerge(ctx, p)
				require.NoError(t, err)
				require.True(t, reply.Committed)
			}
		})
	}
}

// A prepared merge waiting for its commit holds nothing that only its
// preparation read: no early decision of its rows, no record for a held row,
// and nothing of the private cache it derived identities in, which a
// collection then frees. The commit reads each row's plan and record as
// prepared, and commits.
func TestPreparedMergeHoldsNoPrivateCache(t *testing.T) {
	t.Parallel()
	for streamName, bundles := range mergeTestDropStreams(t) {
		t.Run(streamName, func(t *testing.T) {
			t.Parallel()
			ctx, c, _ := transferTestCache(t)
			for _, bundle := range bundles {
				var private []weak.Pointer[sharedResult]
				c.testPrivateMergeCache = func(p *Cache) {
					for _, res := range p.resultsByID {
						private = append(private, weak.Make(res))
					}
				}
				p, err := c.PrepareValueMerge(ctx, cloudCacheID, protocoltest.Download(bundle))
				require.NoError(t, err)
				require.NotEmpty(t, private)
				require.Nil(t, p.prep.early, "the early decision of the rows is the preparation's")
				for id := range p.prep.held {
					_, ok := p.prep.records[id]
					require.False(t, ok, "held row %d keeps no record", id)
				}
				runtime.GC()
				for _, entry := range private {
					require.Nil(t, entry.Value(), "the prepared merge holds no entry of its private cache")
				}
				reply, err := c.CommitValueMerge(ctx, p)
				require.NoError(t, err)
				require.True(t, reply.Committed)
				require.Empty(t, reply.Stale)
			}
		})
	}
}

func mergeTestBundleRow(bundle ValueBundle, ordinal TransferOrdinal) TransferredValue {
	for _, row := range bundle.Rows {
		if row.Ordinal == ordinal {
			return row
		}
	}
	return TransferredValue{}
}

// A merge whose prepared merge let go of its record copies commits the same
// as one that kept them: the same reply, and the same entries, record for
// record.
func TestPreparedMergeCommitsTheSameWithoutItsRecordCopies(t *testing.T) {
	t.Parallel()
	for streamName, bundles := range mergeTestDropStreams(t) {
		t.Run(streamName, func(t *testing.T) {
			t.Parallel()
			merge := func(keep bool) ([]MergeReply, []string) {
				ctx, c, _ := transferTestCache(t)
				c.testKeepRecordCopies = keep
				var replies []MergeReply
				for _, bundle := range bundles {
					p, err := c.PrepareValueMerge(ctx, cloudCacheID, protocoltest.Download(bundle))
					require.NoError(t, err)
					reply, err := c.CommitValueMerge(ctx, p)
					require.NoError(t, err)
					require.True(t, reply.Committed)
					replies = append(replies, MergeReply{Values: reply.Values, Roots: reply.Roots, Stale: reply.Stale, Rows: reply.Rows})
				}
				return replies, mergeTestWholeState(t, c)
			}
			keptReplies, keptState := merge(true)
			droppedReplies, droppedState := merge(false)
			require.NotEmpty(t, keptState)
			require.Equal(t, keptReplies, droppedReplies)
			require.Equal(t, keptState, droppedState)
		})
	}
}

// A caller whose preparation keeps no light record's input may let its input go once PrepareValueMerge
// returns: the commit is the same, reply and entries record for record, as
// when the caller keeps it, even with every byte of the input's payloads
// overwritten. The moved stream's child is kept, a light record, so that stream
// is left out.
func TestPreparedMergeCommitsTheSameWithItsInputLetGo(t *testing.T) {
	t.Parallel()
	for streamName, bundles := range mergeTestDropStreams(t) {
		if streamName == "moved" {
			continue
		}
		t.Run(streamName, func(t *testing.T) {
			t.Parallel()
			merge := func(letGo bool) ([]MergeReply, []string) {
				ctx, c, _ := transferTestCache(t)
				var replies []MergeReply
				for _, bundle := range bundles {
					input, err := cloneValueBundle(bundle)
					require.NoError(t, err)
					p, err := c.PrepareValueMerge(ctx, cloudCacheID, protocoltest.Download(input))
					require.NoError(t, err)
					require.Nil(t, p.input.Rows, "no light record keeps the input")
					if letGo {
						for i := range input.Rows {
							mergeTestOverwritePayloads(&input.Rows[i].Record.Envelope)
							input.Rows[i].Record = PersistedRecord{}
						}
					}
					reply, err := c.CommitValueMerge(ctx, p)
					require.NoError(t, err)
					require.True(t, reply.Committed)
					replies = append(replies, MergeReply{Values: reply.Values, Roots: reply.Roots, Stale: reply.Stale, Rows: reply.Rows})
				}
				return replies, mergeTestWholeState(t, c)
			}
			keptReplies, keptState := merge(false)
			goneReplies, goneState := merge(true)
			require.NotEmpty(t, keptState)
			require.Equal(t, keptReplies, goneReplies)
			require.Equal(t, keptState, goneState)
		})
	}
}

// mergeTestOverwritePayloads overwrites every byte of an envelope's payloads,
// its items' included.
func mergeTestOverwritePayloads(env *PersistedResultEnvelope) {
	for _, payload := range [][]byte{env.ObjectJSON, env.ScalarJSON} {
		for j := range payload {
			payload[j] = 'x'
		}
	}
	for i := range env.Items {
		mergeTestOverwritePayloads(&env.Items[i])
	}
}

// mergeTestWholeState is a cache's entries as merge leaves them:
// each entry's number, dependencies, call frame and whole envelope, in number
// order.
func mergeTestWholeState(t *testing.T, c *Cache) []string {
	t.Helper()
	c.egraphMu.RLock()
	defer c.egraphMu.RUnlock()
	var out []string
	for id, res := range c.resultsByID {
		var deps []uint64
		for _, dep := range res.deps {
			deps = append(deps, uint64(dep))
		}
		slices.Sort(deps)
		call, err := json.Marshal(res.loadResultCall())
		require.NoError(t, err)
		envelope, err := json.Marshal(res.persistedEnvelope)
		require.NoError(t, err)
		out = append(out, fmt.Sprintf("%d deps=%v call=%s envelope=%s", id, deps, call, envelope))
	}
	slices.Sort(out)
	return out
}

// engineHeldTestBundle is bundle with the row of each of held sent as a held
// row: its recipe and sending facts, with no record and no dependencies.
func engineHeldTestBundle(t *testing.T, c *Cache, bundle ValueBundle, held ...AnyResult) ValueBundle {
	t.Helper()
	out := bundle
	out.Rows = append([]TransferredValue(nil), bundle.Rows...)
	for _, res := range held {
		shared := res.cacheSharedResult()
		recipe, err := shared.loadResultCall().deriveRecipeDigest(c)
		require.NoError(t, err)
		found := false
		for i, row := range out.Rows {
			if row.Number != uint64(shared.id) {
				continue
			}
			out.Rows[i] = TransferredValue{Ordinal: row.Ordinal, Number: row.Number, Replacements: row.Replacements, ExpiresAtUnix: row.ExpiresAtUnix, Held: recipe}
			found = true
		}
		require.True(t, found, "the bundle carries entry %d", shared.id)
	}
	return out
}
