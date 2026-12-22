package dagql

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/vektah/gqlparser/v2/ast"
	"gotest.tools/v3/assert"

	"github.com/dagger/dagger/dagql/call"
)

// runWhileEgraphReadLocked runs f while another goroutine holds egraphMu for
// reading, and fails if f does not finish: a path that takes the write lock
// waits for the reader and never does.
func runWhileEgraphReadLocked(t *testing.T, c *Cache, f func() error) {
	t.Helper()
	c.egraphMu.RLock()
	defer c.egraphMu.RUnlock()
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		assert.NilError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("waited for the egraph write lock behind a reader")
	}
}

// The per-call paths that only read the e-graph share egraphMu: a cache hit
// that teaches nothing, a miss, session result tracking and a session's ID
// load. Under hundreds of concurrent calls, write-locking them queued every
// call behind every other.
func TestCacheReadPathsShareEgraphLock(t *testing.T) {
	ctx := t.Context()
	c, err := NewCache(ctx, "", nil, nil)
	assert.NilError(t, err)
	call := cacheTestIntCall("shared-lock")
	seeded, err := c.GetOrInitCall(ctx, "seed", noopTypeResolver{}, &CallRequest{ResultCall: call}, func(context.Context) (AnyResult, error) {
		return cacheTestIntResult(call, 1), nil
	})
	assert.NilError(t, err)
	seededID := seeded.cacheSharedResult().id

	t.Run("hit", func(t *testing.T) {
		runWhileEgraphReadLocked(t, c, func() error {
			res, err := c.GetOrInitCall(ctx, "hit", noopTypeResolver{}, &CallRequest{ResultCall: cacheTestIntCall("shared-lock")}, func(context.Context) (AnyResult, error) {
				return nil, fmt.Errorf("hit executed the call")
			})
			if err != nil {
				return err
			}
			if !res.HitCache() || res.cacheSharedResult().id != seededID {
				return fmt.Errorf("expected a hit on result %d, got hit=%v result %d", seededID, res.HitCache(), res.cacheSharedResult().id)
			}
			return nil
		})
	})

	t.Run("miss", func(t *testing.T) {
		runWhileEgraphReadLocked(t, c, func() error {
			_, hit, err := c.lookupCallRequest(ctx, "miss", noopTypeResolver{}, &CallRequest{ResultCall: cacheTestIntCall("shared-lock-unknown")})
			if err != nil {
				return err
			}
			if hit {
				return fmt.Errorf("unknown call hit")
			}
			return nil
		})
	})

	t.Run("track", func(t *testing.T) {
		runWhileEgraphReadLocked(t, c, func() error {
			return c.trackSessionResult(ctx, "track", seeded, true)
		})
	})

	t.Run("id load", func(t *testing.T) {
		runWhileEgraphReadLocked(t, c, func() error {
			lookup, err := c.sharedResultByResultID(ctx, "load", seededID, sharedResultLookupCanonicalEquivalentForSession)
			if err != nil {
				return err
			}
			if lookup.res.id != seededID {
				return fmt.Errorf("expected result %d, got %d", seededID, lookup.res.id)
			}
			return nil
		})
	})

	t.Run("result ID", func(t *testing.T) {
		runWhileEgraphReadLocked(t, c, func() error {
			id, err := c.resultIDForCall(ctx, "test-session", cacheTestIntCall("shared-lock"))
			if err != nil {
				return err
			}
			if id != seededID {
				return fmt.Errorf("expected result %d, got %d", seededID, id)
			}
			return nil
		})
	})

	// The first persistable hit records a retention edge, so it still takes
	// the write lock, and still hits.
	res, err := c.GetOrInitCall(ctx, "persistable", noopTypeResolver{}, &CallRequest{ResultCall: cacheTestIntCall("shared-lock"), IsPersistable: true}, func(context.Context) (AnyResult, error) {
		return nil, fmt.Errorf("persistable hit executed the call")
	})
	assert.NilError(t, err)
	assert.Assert(t, res.HitCache())
	assert.Equal(t, res.cacheSharedResult().id, seededID)
	c.egraphMu.RLock()
	_, retained := c.persistedEdgesByResult[seededID]
	c.egraphMu.RUnlock()
	assert.Assert(t, retained)

	// A repeat persistable hit finds its identity taught and its edge in
	// place: it changes nothing, so it stays under the read lock.
	t.Run("repeat persistable hit", func(t *testing.T) {
		runWhileEgraphReadLocked(t, c, func() error {
			res, err := c.GetOrInitCall(ctx, "persistable-again", noopTypeResolver{}, &CallRequest{ResultCall: cacheTestIntCall("shared-lock"), IsPersistable: true}, func(context.Context) (AnyResult, error) {
				return nil, fmt.Errorf("repeat persistable hit executed the call")
			})
			if err != nil {
				return err
			}
			if !res.HitCache() || res.cacheSharedResult().id != seededID {
				return fmt.Errorf("expected a hit on result %d, got hit=%v result %d", seededID, res.HitCache(), res.cacheSharedResult().id)
			}
			return nil
		})
	})

	assertCacheOwnershipExact(t, c)
	for _, sessionID := range []string{"seed", "hit", "miss", "track", "load", "persistable", "persistable-again"} {
		assert.NilError(t, c.ReleaseSession(ctx, sessionID))
	}
	assertCacheOwnershipExact(t, c)
}

// usesPartAcquisition answers under the read lock whenever its answer needs no
// write: no part state, an unmanaged gate with no part state, or a managed
// gate. Only starting to manage a gate needs the write lock.
func TestCachePartAcquisitionAnswersUnderReadLock(t *testing.T) {
	ctx, c, srv := persistedListTestCache(t, "")
	srv.InstallObject(NewClass(srv, ClassOpts[*inlineCaptureTestValue]{}))
	value := &inlineCaptureTestValue{}
	frame := persistCodecFrame("part-acquisition", value)
	res, err := c.GetOrInitCall(ctx, "part-acquisition", noopTypeResolver{}, &CallRequest{ResultCall: frame}, func(context.Context) (AnyResult, error) {
		r, err := NewResultForCall(value, frame)
		return r, err
	})
	assert.NilError(t, err)
	row := res.cacheSharedResult()

	runWhileEgraphReadLocked(t, c, func() error {
		if c.usesPartAcquisition(ctx, res, row) {
			return fmt.Errorf("part acquisition for a result with no part state")
		}
		return nil
	})

	// A gate that exists but is not managed, on a row with no part state,
	// still answers false without the write lock.
	c.egraphMu.Lock()
	gate := row.partGateCell().loadOrCreate()
	c.egraphMu.Unlock()
	runWhileEgraphReadLocked(t, c, func() error {
		if c.usesPartAcquisition(ctx, res, row) {
			return fmt.Errorf("part acquisition for an unmanaged gate with no part state")
		}
		return nil
	})

	c.egraphMu.Lock()
	gate.mu.Lock()
	gate.managed = true
	row.partGateCell().active.Store(true)
	gate.mu.Unlock()
	c.egraphMu.Unlock()
	runWhileEgraphReadLocked(t, c, func() error {
		if !c.usesPartAcquisition(ctx, res, row) {
			return fmt.Errorf("no part acquisition for a result whose gate is managed")
		}
		return nil
	})
	assert.NilError(t, c.ReleaseSession(ctx, "part-acquisition"))
}

// partShellTestValue is a part host that tells whether it decoded from another
// engine's record as a shell, as a File, a Directory and a Container do.
type partShellTestValue struct {
	inlineCaptureTestValue
	shell bool
}

func (*partShellTestValue) Type() *ast.Type {
	return &ast.Type{NamedType: "PartShellTestValue", NonNull: true}
}

func (v *partShellTestValue) PartTransferShell() bool { return v.shell }

// partTestRow is a row of a partShellTestValue, as another engine's record
// leaves it when imported, with its lazy evaluation complete or not.
func partTestRow(t *testing.T, ctx context.Context, c *Cache, field string, shell, imported, complete bool) (AnyResult, *sharedResult) {
	t.Helper()
	value := &partShellTestValue{shell: shell}
	frame := persistCodecFrame(field, value)
	res, err := c.GetOrInitCall(ctx, field, noopTypeResolver{}, &CallRequest{ResultCall: frame}, func(context.Context) (AnyResult, error) {
		return NewResultForCall(value, frame)
	})
	assert.NilError(t, err)
	row := res.cacheSharedResult()
	c.egraphMu.Lock()
	row.imported = imported
	c.egraphMu.Unlock()
	if complete {
		lz := row.lazyState()
		lz.mu.Lock()
		lz.evalComplete = true
		lz.mu.Unlock()
	}
	return res, row
}

// tookTheWriteLock reports whether usesPartAcquisition took the graph lock
// for writing, from lockTakers' takes.
func tookTheWriteLock(takers map[string][]uint64) bool {
	for name := range takers {
		if strings.HasPrefix(name, "usesPartAcquisition") {
			return true
		}
	}
	return false
}

// The same function decides usesPartAcquisition's answer under the read lock
// and under the write lock, so a row answers under the read lock whenever the
// write path would answer without changing anything. That includes an imported
// row that is no shell, has no part offered and no restored delegation, and has
// completed its lazy evaluation: it has nothing to acquire. A row that may have
// an equivalent result, which the scan under the write lock finds, or that is a
// shell, or has an offer, still reaches the write path and becomes managed.
func TestCachePartAcquisitionOfImportedRowsAnswersUnderReadLock(t *testing.T) {
	ctx, c, _ := transferTestCache(t)
	underReadLock := func(t *testing.T, res AnyResult, row *sharedResult, want bool) {
		t.Helper()
		runWhileEgraphReadLocked(t, c, func() error {
			if got := c.usesPartAcquisition(ctx, res, row); got != want {
				return fmt.Errorf("usesPartAcquisition is %v under the read lock, want %v", got, want)
			}
			return nil
		})
	}

	t.Run("complete and no shell and no offer", func(t *testing.T) {
		res, row := partTestRow(t, ctx, c, "imported-complete", false, true, true)
		underReadLock(t, res, row, false)

		// A part offered to it afterwards moves it to part acquisition at its
		// next demand.
		dependency, _ := partTestRow(t, ctx, c, "imported-complete-dependency", false, false, true)
		transferTestOffer(t, c, ctx, res, dependency)
		takers := lockTakers(t, c)
		assert.Assert(t, c.usesPartAcquisition(ctx, res, row), "an offered part is acquired")
		assert.Assert(t, tookTheWriteLock(takers()), "it started managing the gate under the write lock")
		assert.Assert(t, row.partGateActive())
		underReadLock(t, res, row, true)
	})

	t.Run("not complete is decided under the write lock", func(t *testing.T) {
		res, row := partTestRow(t, ctx, c, "imported-incomplete", false, true, false)
		takers := lockTakers(t, c)
		assert.Assert(t, !c.usesPartAcquisition(ctx, res, row), "no equivalent result, no part to acquire")
		assert.Assert(t, tookTheWriteLock(takers()), "the scan for an equivalent result needs the write lock")
		assert.Assert(t, !row.partGateActive())

		// With an equivalent result recorded, part acquisition takes its contents
		// from that result.
		donor, _ := partTestRow(t, ctx, c, "imported-incomplete-donor", false, false, true)
		partTestEquivalent(t, c, res, donor)
		assert.Assert(t, c.usesPartAcquisition(ctx, res, row), "an equivalent result is recorded")
		assert.Assert(t, row.partGateActive())
		underReadLock(t, res, row, true)
	})

	// A row whose lazy evaluation completes while the call waits for the graph
	// lock is a complete row to the write pass, which looks for no equivalent
	// result for it: the gate is not managed, as when the call finds it complete.
	t.Run("completes while the call waits for the lock", func(t *testing.T) {
		res, row := partTestRow(t, ctx, c, "imported-completes-meanwhile", false, true, false)
		donor, _ := partTestRow(t, ctx, c, "imported-completes-meanwhile-donor", false, false, true)
		partTestEquivalent(t, c, res, donor)
		c.egraphMu.Lock()
		done := make(chan bool, 1)
		go func() { done <- c.usesPartAcquisition(ctx, res, row) }()
		for deadline := time.Now().Add(10 * time.Second); !c.egraphMu.Waiting(); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				c.egraphMu.Unlock()
				t.Fatal("the call did not wait for the graph lock")
			}
		}
		lz := row.lazyState()
		lz.mu.Lock()
		lz.evalComplete = true
		lz.mu.Unlock()
		c.egraphMu.Unlock()
		select {
		case uses := <-done:
			assert.Assert(t, !uses, "a row that completed while the call waited acquires no parts")
		case <-time.After(10 * time.Second):
			t.Fatal("the call did not finish")
		}
		assert.Assert(t, !row.partGateActive(), "its gate is not managed")
	})

	for _, complete := range []bool{true, false} {
		t.Run(fmt.Sprintf("shell, complete %v", complete), func(t *testing.T) {
			res, row := partTestRow(t, ctx, c, fmt.Sprintf("imported-shell-%v", complete), true, true, complete)
			takers := lockTakers(t, c)
			assert.Assert(t, c.usesPartAcquisition(ctx, res, row), "a shell acquires its parts")
			assert.Assert(t, tookTheWriteLock(takers()), "it started managing the gate under the write lock")
			assert.Assert(t, row.partGateActive())
			underReadLock(t, res, row, true)
		})
	}

	t.Run("not imported", func(t *testing.T) {
		res, row := partTestRow(t, ctx, c, "local", false, false, false)
		underReadLock(t, res, row, false)
	})
}

// Concurrent sessions hitting, tracking and loading the same results under
// the read lock, interleaved with releases under the write lock, keep the
// ownership counts exact.
func TestCacheConcurrentSharedClaimsKeepOwnershipExact(t *testing.T) {
	ctx := t.Context()
	c, err := NewCache(ctx, "", nil, nil)
	assert.NilError(t, err)
	const results = 8
	seeded := make([]AnyResult, results)
	for i := range seeded {
		call := cacheTestIntCall(fmt.Sprintf("shared-claims-%d", i))
		seeded[i], err = c.GetOrInitCall(ctx, "seed", noopTypeResolver{}, &CallRequest{ResultCall: call}, func(context.Context) (AnyResult, error) {
			return cacheTestIntResult(call, i), nil
		})
		assert.NilError(t, err)
	}

	const sessions = 32
	var wg sync.WaitGroup
	errs := make(chan error, sessions)
	for s := range sessions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sessionID := fmt.Sprintf("claimer-%d", s)
			for round := range 4 {
				for i := range results {
					switch (s + round + i) % 3 {
					case 0:
						res, err := c.GetOrInitCall(ctx, sessionID, noopTypeResolver{}, &CallRequest{ResultCall: cacheTestIntCall(fmt.Sprintf("shared-claims-%d", i))}, func(context.Context) (AnyResult, error) {
							return nil, fmt.Errorf("hit executed the call")
						})
						if err != nil {
							errs <- err
							return
						}
						if !res.HitCache() {
							errs <- fmt.Errorf("expected a hit")
							return
						}
					case 1:
						if err := c.trackSessionResult(ctx, sessionID, seeded[i], true); err != nil {
							errs <- err
							return
						}
					case 2:
						if _, err := c.sharedResultByResultID(ctx, sessionID, seeded[i].cacheSharedResult().id, sharedResultLookupCanonicalEquivalentForSession); err != nil {
							errs <- err
							return
						}
					}
				}
			}
			if s%2 == 0 {
				if err := c.ReleaseSession(ctx, sessionID); err != nil {
					errs <- err
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		assert.NilError(t, err)
	}

	assertCacheOwnershipExact(t, c)
	for s := range sessions {
		if s%2 != 0 {
			assert.NilError(t, c.ReleaseSession(ctx, fmt.Sprintf("claimer-%d", s)))
		}
	}
	assert.NilError(t, c.ReleaseSession(ctx, "seed"))
	assertCacheOwnershipExact(t, c)
	c.egraphMu.RLock()
	remaining := len(c.resultsByID)
	c.egraphMu.RUnlock()
	assert.Equal(t, remaining, 0)
}

// Concurrent result ID lookups under the read lock, each through the
// structural route that reads eq-class roots, interleaved with publications
// that create and merge eq-classes under the write lock, all resolve the
// attached result. Run with -race, a lookup that wrote the e-graph or read it
// without the lock fails the test.
func TestCacheConcurrentResultIDsBesideEgraphMerges(t *testing.T) {
	ctx := t.Context()
	c, err := NewCache(ctx, "", nil, nil)
	assert.NilError(t, err)
	opOver := func(src digest.Digest) *ResultCall {
		frame := cacheTestIntCall("result-id-merges-op")
		frame.Args = []*ResultCallArg{{
			Name: "src",
			Value: &ResultCallLiteral{
				Kind:                 ResultCallLiteralKindDigestedString,
				DigestedStringValue:  "witnessed",
				DigestedStringDigest: src,
			},
		}}
		return frame
	}
	inputDigest := func(i int) digest.Digest {
		return digest.FromString(fmt.Sprintf("result-id-merges-input-%d", i))
	}
	teach := func(sessionID, field string, a, b digest.Digest) error {
		teacher := cacheTestIntCall(field,
			call.ExtraDigest{Label: call.ExtraDigestLabelContent, Digest: a},
			call.ExtraDigest{Label: call.ExtraDigestLabelContent, Digest: b},
		)
		_, err := c.GetOrInitCall(ctx, sessionID, noopTypeResolver{}, &CallRequest{ResultCall: teacher}, func(context.Context) (AnyResult, error) {
			return cacheTestIntResult(teacher, 0), nil
		})
		return err
	}

	seedFrame := opOver(inputDigest(0))
	seeded, err := c.GetOrInitCall(ctx, "seed", noopTypeResolver{}, &CallRequest{ResultCall: seedFrame}, func(context.Context) (AnyResult, error) {
		return cacheTestIntResult(seedFrame, 1), nil
	})
	assert.NilError(t, err)
	seededID := seeded.cacheSharedResult().id
	assert.NilError(t, teach("seed", "result-id-merges-teacher-1", inputDigest(0), inputDigest(1)))

	// Each writer chains new input digests onto the seeded input's class, so
	// the classes' parents change while the readers walk them.
	const writers, merges = 4, 16
	const readers, lookups = 16, 64
	var wg sync.WaitGroup
	errs := make(chan error, writers+readers)
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			prev := inputDigest(0)
			for m := range merges {
				n := 2 + w*merges + m
				if err := teach("writer", fmt.Sprintf("result-id-merges-teacher-%d", n), prev, inputDigest(n)); err != nil {
					errs <- err
					return
				}
				prev = inputDigest(n)
			}
		}()
	}
	for range readers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range lookups {
				id, err := c.resultIDForCall(ctx, "test-session", opOver(inputDigest(1)))
				if err != nil {
					errs <- err
					return
				}
				if id != seededID {
					errs <- fmt.Errorf("expected result %d, got %d", seededID, id)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		assert.NilError(t, err)
	}

	// The merges joined every writer's inputs to the seeded input's class.
	for w := range writers {
		id, err := c.resultIDForCall(ctx, "test-session", opOver(inputDigest(1+(w+1)*merges)))
		assert.NilError(t, err)
		assert.Equal(t, id, seededID)
	}
	assert.NilError(t, c.ReleaseSession(ctx, "writer"))
	assert.NilError(t, c.ReleaseSession(ctx, "seed"))
}

// BenchmarkCacheParallelHits measures concurrent cache hits from many
// sessions, the shape of a cached replay's call storm.
func BenchmarkCacheParallelHits(b *testing.B) {
	ctx := b.Context()
	c, err := NewCache(ctx, "", nil, nil)
	assert.NilError(b, err)
	const results = 64
	for i := range results {
		call := cacheTestIntCall(fmt.Sprintf("parallel-hits-%d", i))
		_, err := c.GetOrInitCall(ctx, "seed", noopTypeResolver{}, &CallRequest{ResultCall: call}, func(context.Context) (AnyResult, error) {
			return cacheTestIntResult(call, i), nil
		})
		assert.NilError(b, err)
	}
	calls := make([]*ResultCall, results)
	for i := range calls {
		calls[i] = cacheTestIntCall(fmt.Sprintf("parallel-hits-%d", i))
	}
	var next sync.Mutex
	session := 0
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		next.Lock()
		sessionID := fmt.Sprintf("bench-%d", session)
		session++
		next.Unlock()
		i := 0
		for pb.Next() {
			res, err := c.GetOrInitCall(ctx, sessionID, noopTypeResolver{}, &CallRequest{ResultCall: calls[i%results]}, func(context.Context) (AnyResult, error) {
				return nil, fmt.Errorf("hit executed the call")
			})
			if err != nil || !res.HitCache() {
				b.Errorf("expected a hit: %v", err)
				return
			}
			i++
		}
	})
}
