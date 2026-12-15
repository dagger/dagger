package dagql

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/dagger/dagger/engine/wcprof"
	"github.com/stretchr/testify/require"
)

// remoteWriteOps are the operations a RemoteWrites applies in its hold, as
// the Cache applies them in holds of their own.
type remoteWriteOps interface {
	AttachRemoteHolding(context.Context, HolderKey, RemoteHolding) (RemoteChange, error)
	UpdateRemoteHolding(context.Context, HolderKey, RemoteHoldingUpdate) (RemoteChange, bool, error)
	AddRemoteHold(context.Context, HolderKey, string) (RemoteChange, error)
	ObserveRemoteRetention(context.Context, HolderKey, RetentionObservation) (RemoteChange, error)
	ApplyHeldValueState(context.Context, HolderKey, HeldValueState) (RemoteChange, bool, error)
	ApplyMergedReply(context.Context, CacheID, SentBundle, MergeReply) (RemoteChange, error)
	ReleaseRemoteSession(context.Context, CacheID, string) RemoteChange
	ReleaseRemoteCache(context.Context, CacheID) RemoteChange
	CollectRemoteHoldings(context.Context, []HolderKey, func(HolderKey) bool) ([]HolderKey, RemoteChange, error)
	RemoteHoldingInfo(HolderKey) (RemoteHeldEntry, bool)
	HolderClosure(HolderKey) []HolderKey
	HolderGraph(CacheID, []uint64) map[uint64][]uint64
	EntryClassEntries(uint64) (EntryClass, bool)
}

var (
	_ remoteWriteOps = (*Cache)(nil)
	_ remoteWriteOps = (*RemoteWrites)(nil)
)

// remoteWritesScript runs a run of telemetry's operations on ops, and
// returns what each answered, in order: holdings attached on their own
// entries and on one another's recipes, joined by content digest and by
// term, a dependency named before its holding, holds and their sessions'
// ends, retention set and dropped, merged replies landing and replacing,
// a replaced value's dropped dependency,
// a whole engine cache released, collections, refused operations, and the
// reads between them.
//
// What it returns is text, and a change's text prints each interned string it
// holds (a unique.Handle) as the address of the string. A string keeps its
// address only while some handle to it lives, so the script keeps every value
// it printed until the test ends: a later script that prints the same string
// then prints the same address, even if a collection ran between the two.
func remoteWritesScript(t *testing.T, ctx context.Context, ops remoteWriteOps) []string {
	t.Helper()
	var out []string
	var printed []any
	t.Cleanup(func() { runtime.KeepAlive(printed) })
	note := func(name string, v ...any) {
		for i, x := range v {
			if change, ok := x.(RemoteChange); ok {
				v[i] = unorderedChange(change)
			}
		}
		printed = append(printed, v...)
		out = append(out, fmt.Sprintf("%s: %+v", name, v))
	}
	attach := func(key HolderKey, desc RemoteHolding) {
		change, err := ops.AttachRemoteHolding(ctx, key, desc)
		note(fmt.Sprintf("attach %v", key), change, err)
	}
	a, b := CacheID("cache-a"), CacheID("cache-b")
	attach(HolderKey{a, 1}, holdingOf("writes-1"))
	attach(HolderKey{a, 2}, holdingOf("writes-2", 1, 3))
	attach(HolderKey{a, 3}, holdingOf("writes-3"))
	// Two holdings of one recipe.
	attach(HolderKey{b, 1}, holdingOf("writes-1"))
	// A content digest and a term that join classes.
	content := holdingOf("writes-4", 1)
	content.ContentDigest = testDigest("writes-content")
	attach(HolderKey{a, 4}, content)
	joined := holdingOf("writes-5")
	joined.ContentDigest = testDigest("writes-content")
	attach(HolderKey{b, 5}, joined)
	congruent := holdingOf("writes-6")
	congruent.Term = &RemoteTerm{Self: testDigest("writes-2-self")}
	attach(HolderKey{b, 6}, congruent)
	// Refused: no recipe, and a sender's cache.
	attach(HolderKey{a, 7}, RemoteHolding{})
	attach(HolderKey{Cache: "cloud", Number: 1}, holdingOf("writes-7"))

	update := func(key HolderKey, u RemoteHoldingUpdate) {
		change, found, err := ops.UpdateRemoteHolding(ctx, key, u)
		note(fmt.Sprintf("update %v", key), change, found, err)
	}
	update(HolderKey{a, 3}, RemoteHoldingUpdate{ContentDigest: testDigest("writes-content"), Parts: []PersistedPartAddress{{Part: "snapshot"}}})
	update(HolderKey{a, 9}, RemoteHoldingUpdate{Deps: []uint64{1}})
	// A replaced value drops a dependency.
	update(HolderKey{a, 2}, RemoteHoldingUpdate{Replacements: 1, Deps: []uint64{1}})

	hold := func(key HolderKey, session string) {
		change, err := ops.AddRemoteHold(ctx, key, session)
		note(fmt.Sprintf("hold %v %s", key, session), change, err)
	}
	hold(HolderKey{a, 1}, "s1")
	hold(HolderKey{a, 2}, "s1")
	hold(HolderKey{a, 2}, "s1")
	hold(HolderKey{b, 5}, "s2")
	hold(HolderKey{a, 9}, "s1")
	hold(HolderKey{a, 1}, "")

	retain := func(key HolderKey, obs RetentionObservation) {
		change, err := ops.ObserveRemoteRetention(ctx, key, obs)
		note(fmt.Sprintf("retain %v", key), change, err)
	}
	retain(HolderKey{a, 4}, RetentionObservation{Retained: true, Generation: 1, EngineTimeUnixNano: 10})
	retain(HolderKey{b, 6}, RetentionObservation{Retained: true, Generation: 1, EngineTimeUnixNano: 10})
	retain(HolderKey{b, 6}, RetentionObservation{Generation: 1, EngineTimeUnixNano: 20})
	retain(HolderKey{a, 9}, RetentionObservation{Retained: true})

	// Merged replies: the Cloud's entries of cache-a's holdings 1 and 2
	// land on new holdings of cache-c, 2 over 1, with a part, 2 retained;
	// then again at a higher count, which drops 2's dependency and its
	// retention; and two refused, onto a sender's cache and with an
	// ordinal that wasn't sent.
	c := CacheID("cache-c")
	merge := func(name string, cache CacheID, sent ValueBundle, reply MergeReply) {
		change, err := ops.ApplyMergedReply(ctx, cache, sent.Sent(), reply)
		note(name, change, err)
	}
	e1, _ := ops.RemoteHoldingInfo(HolderKey{a, 1})
	e2, _ := ops.RemoteHoldingInfo(HolderKey{a, 2})
	sent := ValueBundle{Values: []TransferredValue{{Ordinal: 1, SenderNumber: e1.Number}, {Ordinal: 2, SenderNumber: e2.Number}}}
	merge("merge into cache-c", c, sent, MergeReply{Generation: 1, EngineTimeUnixNano: 30,
		Values: []MergedValue{{Ordinal: 1, Number: 1}, {Ordinal: 2, Number: 2, Deps: []uint64{1}, Parts: []PersistedPartAddress{{Part: "snapshot"}}}},
		Roots:  []MergedRoot{{Ordinal: 2, Number: 2, Retained: true}}})
	merge("merge into cache-c again", c, sent, MergeReply{Generation: 1, EngineTimeUnixNano: 40,
		Values: []MergedValue{{Ordinal: 2, Number: 2, Replacements: 1}},
		Roots:  []MergedRoot{{Ordinal: 2, Number: 2}}})
	merge("merge into a sender's cache", "cloud", sent, MergeReply{Values: []MergedValue{{Ordinal: 1, Number: 1}}})
	merge("merge of an ordinal not sent", c, sent, MergeReply{Values: []MergedValue{{Ordinal: 9, Number: 3}}})

	read := func(name string) {
		for _, key := range []HolderKey{{a, 1}, {a, 2}, {a, 3}, {a, 4}, {b, 1}, {b, 5}, {b, 6}, {c, 1}, {c, 2}} {
			held, ok := ops.RemoteHoldingInfo(key)
			note(fmt.Sprintf("%s info %v", name, key), held, ok)
			note(fmt.Sprintf("%s closure %v", name, key), ops.HolderClosure(key))
			if ok {
				class, ok := ops.EntryClassEntries(held.Number)
				note(fmt.Sprintf("%s class %v", name, key), class, ok)
			}
		}
		for _, cache := range []CacheID{a, b, c} {
			note(fmt.Sprintf("%s graph %v", name, cache), ops.HolderGraph(cache, []uint64{1, 2, 3, 4, 5, 6}))
		}
	}
	read("held")

	// A value state applies to a holding there, offered parts and all, and
	// to none that isn't.
	for _, key := range []HolderKey{{a, 2}, {a, 9}} {
		change, found, err := ops.ApplyHeldValueState(ctx, key, HeldValueState{
			Replacements: 0,
			Deps:         []uint64{1},
			OfferedParts: []PersistedPartAddress{{Part: "offered"}},
		})
		note(fmt.Sprintf("held value state %v", key), change, found, err)
	}
	read("held value state")

	collect := func(candidates ...HolderKey) {
		collected, change, err := ops.CollectRemoteHoldings(ctx, candidates, nil)
		note(fmt.Sprintf("collect %v", candidates), collected, change, err)
	}
	// Owned by a hold, retention or a dependent: nothing goes.
	collect(HolderKey{a, 1}, HolderKey{a, 4}, HolderKey{b, 5})
	// Owned by nothing: the dropped dependency and the dropped retention.
	collect(HolderKey{a, 3}, HolderKey{b, 6})
	change := ops.ReleaseRemoteSession(ctx, a, "s1")
	note("end s1", change)
	collect(unorderedChange(change).Candidates...)
	change = ops.ReleaseRemoteCache(ctx, b)
	note("release cache-b", change)
	collect(unorderedChange(change).Candidates...)
	read("released")
	return out
}

// collectInternedStrings runs the collections that drop an interned string no
// handle holds, as any collection of the process may between two scripts.
func collectInternedStrings() {
	runtime.GC()
	runtime.GC()
}

// unorderedChange is change with its Candidates sorted: a change lists them
// in no order of its own, such as a session's holdings, which it releases
// in its map's order.
func unorderedChange(change RemoteChange) RemoteChange {
	change.Candidates = slices.Clone(change.Candidates)
	slices.SortFunc(change.Candidates, compareHolderKeys)
	return change
}

// A run of operations in one hold answers, and leaves the cache, as the
// same operations do through the Cache one by one: each returns the same
// change, its marks of what it changed included, and every read after
// answers alike.
func TestRemoteWritesApplyAsTheCacheDoes(t *testing.T) {
	t.Parallel()
	ctx, each := storedPartTestCache(t, WithBlobStore())
	_, held := storedPartTestCache(t, WithBlobStore())

	want := remoteWritesScript(t, ctx, each)
	collectInternedStrings()
	w := held.HoldRemoteWrites()
	got := remoteWritesScript(t, ctx, w)
	require.NoError(t, w.Release(ctx))
	require.Equal(t, want, got)

	// After the hold, the Cache reads the same of both.
	require.Equal(t, remoteWritesReads(each), remoteWritesReads(held))
}

// preparedWrites applies a hold's attaches and updates as a holder that
// prepares each before its hold does (PrepareRemoteHolding,
// PrepareRemoteHoldingUpdate): what was prepared is left out of the
// description it then writes, so the write can only take it from the
// preparation.
type preparedWrites struct {
	*RemoteWrites
}

func (w preparedWrites) AttachRemoteHolding(ctx context.Context, key HolderKey, desc RemoteHolding) (RemoteChange, error) {
	prepared := PrepareRemoteHolding(key, desc)
	desc.Call, desc.Parts, desc.Reads = "", nil, ""
	return w.AttachPreparedRemoteHolding(ctx, key, desc, prepared)
}

func (w preparedWrites) UpdateRemoteHolding(ctx context.Context, key HolderKey, update RemoteHoldingUpdate) (RemoteChange, bool, error) {
	prepared := PrepareRemoteHoldingUpdate(key, update)
	update.Parts = nil
	return w.UpdatePreparedRemoteHolding(ctx, key, update, prepared)
}

// A holding prepared before the hold attaches, and an update prepared before
// it applies, exactly as the Cache's own operations do, refusals included:
// the hold reads what was prepared from the preparation.
func TestPreparedRemoteWritesApplyAsTheCacheDoes(t *testing.T) {
	t.Parallel()
	ctx, each := storedPartTestCache(t, WithBlobStore())
	_, held := storedPartTestCache(t, WithBlobStore())

	want := remoteWritesScript(t, ctx, each)
	collectInternedStrings()
	w := held.HoldRemoteWrites()
	got := remoteWritesScript(t, ctx, preparedWrites{w})
	require.NoError(t, w.Release(ctx))
	require.Equal(t, want, got)
	require.Equal(t, remoteWritesReads(each), remoteWritesReads(held))
}

// A call a span reports returning another recipe's entry is kept from its
// preparation: decoded before the hold, not in it.
func TestPreparedRemoteHoldingKeepsItsCall(t *testing.T) {
	t.Parallel()
	ctx, cloud := storedPartTestCache(t, WithBlobStore())
	test := newCallRecordTest(t, ctx, cloud)
	key := HolderKey{Cache: "cache-a", Number: uint64(test.inner.cacheSharedResult().id)}
	desc := test.span(t, true, 0)
	prepared := PrepareRemoteHolding(key, desc)
	desc.Call = ""
	w := cloud.HoldRemoteWrites()
	_, err := w.AttachPreparedRemoteHolding(ctx, key, desc, prepared)
	require.NoError(t, err)
	require.NoError(t, w.Release(ctx))
	entry := storedBundleTestEntry(cloud, test.number)
	cloud.egraphMu.RLock()
	calls := len(entry.keptCallsLocked())
	cloud.egraphMu.RUnlock()
	require.Equal(t, 1, calls)
}

// remoteWritesReads is what the script's holdings read through the Cache.
func remoteWritesReads(c *Cache) []string {
	var out []string
	for _, key := range []HolderKey{{"cache-a", 1}, {"cache-a", 2}, {"cache-a", 4}, {"cache-a", 9}} {
		held, ok := c.RemoteHoldingInfo(key)
		out = append(out, fmt.Sprintf("%v: %+v %v %v", key, held, ok, c.HolderClosure(key)))
	}
	return out
}

// A hold keeps the cache's readers out until its Release.
func TestRemoteWritesHoldTheCache(t *testing.T) {
	t.Parallel()
	ctx, c := storedPartTestCache(t, WithBlobStore())
	key := HolderKey{"cache-a", 1}
	_, err := c.AttachRemoteHolding(ctx, key, holdingOf("hold-1"))
	require.NoError(t, err)

	w := c.HoldRemoteWrites()
	read := make(chan bool)
	go func() {
		_, ok := c.RemoteHoldingInfo(key)
		read <- ok
	}()
	_, err = w.AddRemoteHold(ctx, key, "s1")
	require.NoError(t, err)
	select {
	case <-read:
		t.Fatal("a reader read the cache during a hold")
	case <-time.After(100 * time.Millisecond):
	}
	require.NoError(t, w.Release(ctx))
	require.True(t, <-read)
	held, ok := c.RemoteHoldingInfo(key)
	require.True(t, ok)
	require.Equal(t, []string{"s1"}, held.Holding.Sessions)
}

// A hold tells its holder when a reader of the cache waits for it, so a
// run of writes can let the reader in between two of them, and not before.
func TestRemoteWritesTellWhenAReaderWaits(t *testing.T) {
	t.Parallel()
	ctx, c := storedPartTestCache(t, WithBlobStore())
	key := HolderKey{"cache-a", 1}
	_, err := c.AttachRemoteHolding(ctx, key, holdingOf("hold-1"))
	require.NoError(t, err)

	w := c.HoldRemoteWrites()
	require.False(t, w.Contended(), "contended with no one waiting")
	read := make(chan bool)
	go func() {
		_, ok := c.RemoteHoldingInfo(key)
		read <- ok
	}()
	// The hold is let go whatever it saw: a test that failed holding it would
	// keep the reader, and the cache's close, waiting.
	deadline := time.Now().Add(10 * time.Second)
	for !w.Contended() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	saw := w.Contended()
	require.NoError(t, w.Release(ctx))
	require.True(t, <-read)
	require.True(t, saw, "the hold never saw the reader wait")
}

// A merged reply applied in pieces (MergedReplyApply), the hold let go
// between them, leaves the cache as the reply applied whole does. At every
// gap between pieces, a reader sees only holdings the whole reply creates,
// those of the records applied so far, each in its final value state but
// for its dependencies on records still to come, which it names as unknown,
// its dependents, and its retention, observed with the last piece: what a
// half-applied reply shows is less than the engine holds, never other.
func TestRemoteWritesApplyAMergedReplyInPieces(t *testing.T) {
	t.Parallel()
	const records = 12
	a, c := CacheID("cache-a"), CacheID("cache-c")
	setup := func(t *testing.T, cache *Cache) (ValueBundle, MergeReply) {
		ctx := t.Context()
		sent := ValueBundle{}
		reply := MergeReply{Generation: 1, EngineTimeUnixNano: 10}
		for i := range uint64(records) {
			_, err := cache.AttachRemoteHolding(ctx, HolderKey{a, i + 1}, holdingOf(fmt.Sprintf("pieces-%d", i+1)))
			require.NoError(t, err)
			held, ok := cache.RemoteHoldingInfo(HolderKey{a, i + 1})
			require.True(t, ok)
			sent.Values = append(sent.Values, TransferredValue{Ordinal: TransferOrdinal(i + 1), SenderNumber: held.Number})
			// Each record over the one before it, and every third over the
			// one after it too, which a later piece applies.
			var deps []uint64
			if i > 0 {
				deps = append(deps, 100+i)
			}
			if i%3 == 0 && i+1 < records {
				deps = append(deps, 100+i+2)
			}
			reply.Values = append(reply.Values, MergedValue{Ordinal: TransferOrdinal(i + 1), Number: 100 + i + 1, Deps: deps,
				Parts: []PersistedPartAddress{{Part: "snapshot"}}})
		}
		reply.Roots = []MergedRoot{{Ordinal: records, Number: 100 + records, Retained: true}}
		return sent, reply
	}
	keys := make([]HolderKey, records)
	for i := range keys {
		keys[i] = HolderKey{c, 100 + uint64(i) + 1}
	}
	read := func(cache *Cache) map[HolderKey]RemoteHeldEntry {
		out := map[HolderKey]RemoteHeldEntry{}
		for _, key := range keys {
			if held, ok := cache.RemoteHoldingInfo(key); ok {
				// The count of hand-backs differs between a whole reply and
				// its pieces; the holdings don't.
				held.At = 0
				out[key] = held
			}
		}
		return out
	}
	deps := func(h RemoteHoldingInfo) []uint64 {
		return slices.Sorted(slices.Values(slices.Concat(h.Deps, h.UnknownDeps)))
	}

	ctx, whole := storedPartTestCache(t, WithBlobStore())
	sent, reply := setup(t, whole)
	wholeChange, err := whole.ApplyMergedReply(ctx, c, sent.Sent(), reply)
	require.NoError(t, err)
	want := read(whole)
	require.Len(t, want, records)

	_, pieced := storedPartTestCache(t, WithBlobStore())
	sent, reply = setup(t, pieced)
	apply, err := PrepareMergedReply(c, sent.Sent(), reply)
	require.NoError(t, err)
	require.Equal(t, records, apply.Records())
	var candidates []HolderKey
	for applied := 0; ; {
		w := pieced.HoldRemoteWrites()
		change, done := w.ApplyMergedReplyPiece(ctx, apply, func() bool { return true })
		require.NoError(t, w.Release(ctx))
		candidates = append(candidates, change.Candidates...)
		if !done {
			applied++
		}
		got := read(pieced)
		for _, key := range keys {
			held, ok := got[key]
			if int(key.Number-100) > applied && !done {
				require.False(t, ok, "%v, not applied yet, after %d records", key, applied)
				continue
			}
			require.True(t, ok, "%v after %d records", key, applied)
			final := want[key]
			require.Equal(t, final.Number, held.Number, "%v", key)
			require.Equal(t, final.Holding.Parts, held.Holding.Parts, "%v", key)
			require.Equal(t, final.Holding.Replacements, held.Holding.Replacements, "%v", key)
			require.Equal(t, final.Holding.ExpiresAtUnix, held.Holding.ExpiresAtUnix, "%v", key)
			require.Equal(t, deps(final.Holding), deps(held.Holding), "%v's dependencies, known or to come, after %d records", key, applied)
			for _, dep := range held.Holding.Deps {
				require.LessOrEqual(t, int(dep-100), applied, "%v names %d as held before it is", key, dep)
			}
		}
		if done {
			break
		}
	}
	require.Equal(t, want, read(pieced), "pieces leave the cache as the whole reply does")
	set := func(keys []HolderKey) []HolderKey {
		keys = slices.Clone(keys)
		slices.SortFunc(keys, compareHolderKeys)
		return slices.Compact(keys)
	}
	require.Equal(t, set(wholeChange.Candidates), set(candidates), "the same candidates")
}

// graphHoldsSeen observes the holds of c's graph lock that c takes itself
// (ObserveGraphHolds) for the test, and returns the names of the kinds of
// work it has seen hold the lock so far, in order.
func graphHoldsSeen(t *testing.T, c *Cache) func() []string {
	t.Helper()
	var (
		mu   sync.Mutex
		seen []string
	)
	stop := c.ObserveGraphHolds(func(work wcprof.LockHolder, _, held time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		if held <= 0 {
			t.Errorf("a hold of %s held the lock for %v", work, held)
		}
		seen = append(seen, work.String())
	})
	t.Cleanup(stop)
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := slices.Clone(seen)
		seen = nil
		return out
	}
}

// The cache's observer of its own holds of the graph lock sees an
// engine's export commit to the Cloud as a merge, and the Cloud's writes of
// holdings and stored parts that take the lock themselves as remote, and
// not the holds of the lock through HoldRemoteWrites, which their holder
// times.
func TestGraphHoldObserverSeesTheCachesOwnWrites(t *testing.T) {
	t.Parallel()
	ctx, cloud, _, _ := storedBundleTestCloud(t, "root")
	all := graphHoldsSeen(t, cloud)
	// The body worker's holds, which a commit queues, come when they come:
	// TestGraphHoldObserverSeesTheBodyWorker sees them.
	seen := func() []string {
		return slices.DeleteFunc(all(), func(work string) bool { return work == "body" })
	}

	bundle, _ := mergeTestSource(t, "observed", "member")
	prepared, err := cloud.PrepareValueMerge(ctx, "cache-b", bundle)
	require.NoError(t, err)
	seen()
	reply, err := cloud.CommitValueMerge(ctx, prepared)
	require.NoError(t, err)
	require.Len(t, reply.Roots, 1)
	require.Contains(t, seen(), "merge", "the commit's hold")

	key := HolderKey{"cache-a", 1}
	_, err = cloud.AttachRemoteHolding(ctx, key, holdingOf("observed-1"))
	require.NoError(t, err)
	_, err = cloud.AddRemoteHold(ctx, key, "s1")
	require.NoError(t, err)
	require.Equal(t, []string{"remote", "remote"}, seen())

	_, _, err = cloud.SetStoredPart(ctx, reply.Roots[0].Number, testLiveOffer(), 0)
	require.NoError(t, err)
	require.Contains(t, seen(), "remote", "the stored part's hold")

	w := cloud.HoldRemoteWrites()
	_, err = w.AddRemoteHold(ctx, key, "s2")
	require.NoError(t, err)
	require.NoError(t, w.Release(ctx))
	require.Empty(t, seen(), "a hold its holder times")
}

// The body worker's holds, which install the stored bodies of the entries an
// export's commit landed on the Cloud, are seen as body.
func TestGraphHoldObserverSeesTheBodyWorker(t *testing.T) {
	t.Parallel()
	ctx, cloud, _, _ := storedBundleTestCloud(t, "root")
	all := graphHoldsSeen(t, cloud)
	var seen []string
	bundle, _ := mergeTestSource(t, "observed-body", "member")
	prepared, err := cloud.PrepareValueMerge(ctx, "cache-b", bundle)
	require.NoError(t, err)
	_, err = cloud.CommitValueMerge(ctx, prepared)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		seen = append(seen, all()...)
		return slices.Contains(seen, "body")
	}, 10*time.Second, time.Millisecond, "the body worker's hold")
	require.NotContains(t, seen, "other", "every hold of the commit and the worker names its kind")
}
