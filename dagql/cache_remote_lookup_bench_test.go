package dagql

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/telemetryattrs"
	"github.com/dagger/dagger/engine/wcprof"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// BenchmarkLateRemoteMisses times one restored part's late count
// (LateRemoteMisses) on a connection that logged n misses, none of which the
// part lands, as most of a long-lived connection's misses are for most
// parts: each call missed, ran and was stored, and the part's entries are
// others. The calls come in chains of eight, so each but the first names a
// term over the call before it, and every fourth carries a content digest.
// With a writer, a goroutine holds the graph lock for writing for 200 µs of
// every 500 µs meanwhile, standing in for the engine's own calls and merges.
// It reports the graph lock's holds for reading that one count takes.
//
// With one field, every logged miss is a call of one field on a receiver of
// its own, so every one has the same self digest, and the part lands an
// entry of that field too: every miss is one the part's terms could find,
// the most a count can be asked to check by term.
func BenchmarkLateRemoteMisses(b *testing.B) {
	const partEntries = 4000
	for _, n := range []int{1000, 4000, remoteLookupLogCapacity} {
		for _, shape := range []string{"writer false", "writer true", "one field"} {
			writer, oneField := shape == "writer true", shape == "one field"
			b.Run(fmt.Sprintf("%d misses logged, %s", n, shape), func(b *testing.B) {
				ctx := cacheTestContext(b.Context())
				c, err := NewCache(ctx, "", nil, nil)
				require.NoError(b, err)
				ctx = ContextWithCache(ctx, c)
				bridge, _, err := c.AttachRemoteCacheBridge()
				require.NoError(b, err)
				store := func(frame *ResultCall, v int, reported bool) AnyResult {
					res, err := c.GetOrInitCall(ctx, "test-session", noopTypeResolver{}, &CallRequest{ResultCall: frame, CacheReported: reported}, func(context.Context) (AnyResult, error) {
						return cacheTestIntResult(frame, v), nil
					})
					require.NoError(b, err)
					return res
				}
				// The part's entries, made before the connection serves
				// lookups, so none of them is a logged miss.
				landed := make(map[uint64]struct{}, partEntries)
				var receivers []AnyResult
				for i := range partEntries {
					res := store(cacheTestIntCall(fmt.Sprint("landed-", i)), i, false)
					landed[uint64(res.cacheSharedResult().id)] = struct{}{}
					receivers = append(receivers, res)
				}
				if oneField {
					res := store(&ResultCall{Kind: ResultCallKindField, Type: NewResultCallType(Int(0).Type()), Field: "missed", Receiver: &ResultCallRef{ResultID: uint64(receivers[0].cacheSharedResult().id)}}, 0, false)
					landed[uint64(res.cacheSharedResult().id)] = struct{}{}
					for i := partEntries; i < n+1; i++ {
						receivers = append(receivers, store(cacheTestIntCall(fmt.Sprint("receiver-", i)), i, false))
					}
				}
				bridge.StartRemoteLookups()
				var prev AnyResult
				for i := range n {
					frame := &ResultCall{Kind: ResultCallKindField, Type: NewResultCallType(Int(0).Type()), Field: fmt.Sprint("missed-", i)}
					switch {
					case oneField:
						frame.Field = "missed"
						frame.Receiver = &ResultCallRef{ResultID: uint64(receivers[i+1].cacheSharedResult().id)}
					case i%8 != 0:
						frame.Receiver = &ResultCallRef{ResultID: uint64(prev.cacheSharedResult().id)}
					}
					if i%4 == 0 {
						frame.ExtraDigests = []call.ExtraDigest{{Label: call.ExtraDigestLabelContent, Digest: digest.FromString(fmt.Sprint("content-", i))}}
					}
					prev = store(frame, i, true)
					// Keep the queue from refusing misses: only the log is
					// under test.
					bridge.lookups.mu.Lock()
					bridge.lookups.queue = bridge.lookups.queue[:0]
					bridge.lookups.mu.Unlock()
				}
				bridge.lookups.mu.Lock()
				logged := len(bridge.lookups.missed)
				bridge.lookups.mu.Unlock()
				require.Equal(b, n, logged)

				var holds atomic.Int64
				stopObserving := c.egraphMu.ObserveReadHolds(func(wcprof.LockHolder, time.Duration, time.Duration) { holds.Add(1) })
				require.Empty(b, c.LateRemoteMisses(time.Now(), landed))
				stopObserving()

				done := make(chan struct{})
				var writers sync.WaitGroup
				if writer {
					writers.Go(func() {
						for {
							select {
							case <-done:
								return
							default:
							}
							c.egraphMu.Lock()
							time.Sleep(200 * time.Microsecond)
							c.egraphMu.Unlock()
							time.Sleep(300 * time.Microsecond)
						}
					})
				}
				b.ResetTimer()
				for b.Loop() {
					if late := c.LateRemoteMisses(time.Now(), landed); len(late) != 0 {
						b.Fatalf("%d late misses, want none", len(late))
					}
				}
				b.StopTimer()
				close(done)
				writers.Wait()
				b.ReportMetric(float64(holds.Load()), "graph-read-holds/op")
			})
		}
	}
}

// BenchmarkRemoteMissLogTrim times the miss that finds the miss log full
// (noteRemoteMiss): it trims the log, dropping the misses a part returned,
// and indexes again the misses it keeps. Every other logged miss was
// returned, so the trim drops that half and not the oldest quarter. Each
// miss names a recipe and a term, and every fourth an extra digest.
func BenchmarkRemoteMissLogTrim(b *testing.B) {
	ctx := cacheTestContext(b.Context())
	c, err := NewCache(ctx, "", nil, nil)
	require.NoError(b, err)
	bridge, _, err := c.AttachRemoteCacheBridge()
	require.NoError(b, err)
	bridge.StartRemoteLookups()
	l := &bridge.lookups
	next := 0
	miss := func() RemoteMiss {
		next++
		m := RemoteMiss{Recipe: digest.FromString(fmt.Sprint("recipe-", next)), Self: digest.FromString(fmt.Sprint("self-", next%64)), Inputs: []digest.Digest{digest.FromString(fmt.Sprint("input-", next))}, At: time.Now()}
		if next%4 == 0 {
			m.Extra = []digest.Digest{digest.FromString(fmt.Sprint("content-", next))}
		}
		return m
	}
	fill := func() {
		for {
			l.mu.Lock()
			full := len(l.missed) >= remoteLookupLogCapacity
			l.queue = l.queue[:0]
			l.mu.Unlock()
			if full {
				break
			}
			bridge.noteRemoteMiss(miss())
		}
		l.mu.Lock()
		for i := range l.missed {
			l.missed[i].found = i%2 == 0
		}
		l.mu.Unlock()
	}
	for b.Loop() {
		b.StopTimer()
		fill()
		m := miss()
		b.StartTimer()
		bridge.noteRemoteMiss(m)
	}
}

// BenchmarkRemoteMiss times what a miss of a call made over many results
// pays for its remote lookup: the cache's lookup, which names the call's
// inputs for the service under the graph lock it holds, and the queuing of
// the miss, on a connection whose queue, log and indexes have their room. A
// link of a large binary takes about 1,200. Each input's class has no labeled
// digest, one, as a file's has its content digest, or as many as a miss names
// an input by. It reports the graph lock's hold, the heap a logged miss keeps,
// and the JSON a lookup sends for its inputs.
func BenchmarkRemoteMiss(b *testing.B) {
	for _, n := range []int{10, 200, 1200} {
		for _, labels := range []int{0, 1, 7} {
			b.Run(fmt.Sprintf("%d inputs, %d labeled", n, labels), func(b *testing.B) {
				ctx := cacheTestContext(b.Context())
				c, err := NewCache(ctx, "", nil, nil)
				require.NoError(b, err)
				ctx = ContextWithCache(ctx, c)
				bridge, _, err := c.AttachRemoteCacheBridge()
				require.NoError(b, err)
				items := make([]*ResultCallLiteral, n)
				for i := range items {
					frame := cacheTestIntCall(fmt.Sprint("input-", i))
					for e := range labels {
						label := call.ExtraDigestLabelContent
						if e > 0 {
							label = fmt.Sprint("label-", e)
						}
						frame.ExtraDigests = append(frame.ExtraDigests, call.ExtraDigest{Label: label, Digest: digest.FromString(fmt.Sprint("extra-", i, "-", e))})
					}
					res, err := c.GetOrInitCall(ctx, "test-session", noopTypeResolver{}, &CallRequest{ResultCall: frame}, func(context.Context) (AnyResult, error) {
						return cacheTestIntResult(frame, i), nil
					})
					require.NoError(b, err)
					items[i] = &ResultCallLiteral{Kind: ResultCallLiteralKindResultRef, ResultRef: &ResultCallRef{ResultID: uint64(res.cacheSharedResult().id)}}
				}
				// The calls missed, each with a key of its own: a call is asked
				// for once. They are made over the same inputs.
				type call struct {
					req          *CallRequest
					recipe, self digest.Digest
				}
				calls := make([]call, 256)
				var refs []ResultCallStructuralInputRef
				for i := range calls {
					req := &CallRequest{CacheReported: true, ResultCall: &ResultCall{
						Kind: ResultCallKindField, Type: NewResultCallType(Int(0).Type()), Field: "link",
						Args: []*ResultCallArg{
							{Name: "objects", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindList, ListItems: items}},
							{Name: "output", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: fmt.Sprint(i)}},
						},
					}}
					recipe, err := req.deriveRecipeDigest(c)
					require.NoError(b, err)
					var self digest.Digest
					self, refs, err = req.selfDigestAndInputRefs(c)
					require.NoError(b, err)
					calls[i] = call{req: req, recipe: recipe, self: self}
				}
				inputs := make([]digest.Digest, len(refs))
				for i, ref := range refs {
					inputs[i], err = ref.inputValue(c)
					require.NoError(b, err)
				}
				require.Len(b, inputs, n)
				lookups := &bridge.lookups
				miss := func(i int, inputs []digest.Digest) {
					m := calls[i]
					if did := benchRemoteMiss(b, c, ctx, m.req, m.recipe, m.self, inputs, refs); did != telemetryattrs.CacheMissRemoteLookupQueued {
						b.Fatal(did)
					}
				}

				// The heap a logged miss keeps, each miss over inputs of its
				// own, as each call derives them, once the queue is taken.
				const kept = 200
				bridge.StartRemoteLookups()
				heap := func() int64 {
					runtime.GC()
					runtime.GC()
					var stats runtime.MemStats
					runtime.ReadMemStats(&stats)
					return int64(stats.HeapAlloc)
				}
				before := heap()
				for i := range kept {
					miss(i, slices.Clone(inputs))
				}
				lookups.mu.Lock()
				first := lookups.queue[0]
				lookups.queue = nil
				lookups.mu.Unlock()
				perMiss := float64(heap()-before) / kept
				wire, err := json.Marshal(first.Named)
				require.NoError(b, err)

				// Misses in batches: between batches the connection forgets
				// them and keeps its room.
				forget := func() {
					lookups.mu.Lock()
					defer lookups.mu.Unlock()
					clear(lookups.asked)
					lookups.queue = lookups.queue[:0]
					lookups.missed = lookups.missed[:0]
					clear(lookups.missedByDigest)
					clear(lookups.missedBySelf)
				}
				bridge.StartRemoteLookups()
				for i := range calls {
					miss(i, inputs)
				}
				forget()

				next := 0
				for b.Loop() {
					if next == len(calls) {
						b.StopTimer()
						forget()
						next = 0
						b.StartTimer()
					}
					miss(next, inputs)
					next++
				}
				// The lock's hold is taken from a batch of its own, so that
				// the loop times a miss with no observer on the lock.
				forget()
				var held atomic.Int64
				stopObserving := c.egraphMu.ObserveReadHolds(func(_ wcprof.LockHolder, _, hold time.Duration) { held.Add(int64(hold)) })
				for i := range calls {
					miss(i, inputs)
				}
				stopObserving()
				b.ReportMetric(float64(held.Load())/float64(len(calls)), "lock-ns/op")
				b.ReportMetric(perMiss, "kept-B/miss")
				b.ReportMetric(float64(len(wire)), "wire-B/miss")
			})
		}
	}
}

// benchRemoteMiss looks a call up that misses and queues its miss, as
// getOrInitCall does, and returns what the miss did.
func benchRemoteMiss(tb testing.TB, c *Cache, ctx context.Context, req *CallRequest, recipe, self digest.Digest, inputs []digest.Digest, refs []ResultCallStructuralInputRef) string {
	var classes [][]digest.Digest
	_, hit, err := c.lookupCacheForRequest(ctx, "test-session", noopTypeResolver{}, req, recipe, "", self, inputs, refs, &classes, nil)
	if err != nil || hit {
		tb.Fatalf("lookup: hit %v, err %v, want a miss", hit, err)
	}
	return c.noteRemoteMiss(ctx, req, recipe, self, inputs, refs, classes, 0)
}
