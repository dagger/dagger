package dagql

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/dagger/dagger/engine/remotecache/protocoltest"
	"github.com/stretchr/testify/require"
)

// splitTestSource publishes a root with a dependency in a sending cache and
// exports it: two records.
func splitTestSource(t *testing.T) ValueBundle {
	t.Helper()
	ctx, c, srv := transferTestCache(t)
	root := persistedListTestResult(t, ctx, c, srv, "split-root", &transferTestValue{Text: "sent"})
	transferTestDependency(c, ctx, root, persistedListTestResult(t, ctx, c, srv, "split-dep", String("dep")))
	bundle := exportTestBundle(t, ctx, c, root)
	require.Len(t, bundle.Rows, 2)
	return bundle
}

// splitTestReply returns reply without what differs between two equal
// commits: the clock, and the lengths of the hold, of the wait for it and of
// the warming.
func splitTestReply(reply MergeReply) MergeReply {
	reply.CommitHold, reply.LockWait, reply.Warm, reply.EngineTimeUnixNano = 0, 0, 0, 0
	return reply
}

// splitTestEntries returns the number of entries c holds.
func splitTestEntries(c *Cache) int {
	c.egraphMu.RLock()
	defer c.egraphMu.RUnlock()
	return len(c.resultsByID)
}

// A prepared merge that is committed does what MergeValues does: into equal
// caches, the replies and the entries are the same. A record
// whose entry holds a value merge keeps is prepared light, as MergeValues
// prepares it.
func TestPreparedValueMergeCommitsAsMergeValues(t *testing.T) {
	t.Parallel()
	for _, kept := range []bool{false, true} {
		t.Run(fmt.Sprint("kept=", kept), func(t *testing.T) {
			t.Parallel()
			bundle := splitTestSource(t)
			newTarget := func() (context.Context, *Cache) {
				ctx, c, srv := transferTestCache(t)
				if kept {
					persistedListTestResult(t, ctx, c, srv, "split-root", &transferTestValue{Text: "local"})
				}
				return ctx, c
			}

			mctx, merged := newTarget()
			want, err := merged.MergeValues(mctx, cloudCacheID, protocoltest.Download(bundle))
			require.NoError(t, err)
			require.True(t, want.Committed)

			sctx, split := newTarget()
			prepared := 0
			split.testTransferPlanPrepared = func(i int) error {
				if i == 1 {
					prepared++
				}
				return nil
			}
			p, err := split.PrepareValueMerge(sctx, cloudCacheID, protocoltest.Download(bundle))
			require.NoError(t, err)
			got, err := split.CommitValueMerge(sctx, p)
			require.NoError(t, err)
			require.True(t, got.Committed)
			require.Equal(t, 1, prepared, "prepared once")
			require.Equal(t, splitTestReply(want), splitTestReply(got))
			require.Equal(t, splitTestEntries(merged), splitTestEntries(split))
			total, sum := cacheTestPayloadTotalConsistent(split)
			require.Equal(t, sum, total)
		})
	}
}

// A prepared merge holds a cache operation, which Release ends: a Close
// waits for it, and returns once it is released. Release changes nothing in
// the cache, and the numbers the preparation reserved stay unused. A
// preparation that fails returns no prepared merge and holds no operation.
func TestPreparedValueMergeReleaseEndsItsOperation(t *testing.T) {
	t.Parallel()
	bundle := splitTestSource(t)
	ctx, engine := bareTestCache(t)
	reserved := engine.nextSharedResultID.Load()

	p, err := engine.PrepareValueMerge(ctx, cloudCacheID, protocoltest.Download(bundle))
	require.NoError(t, err)
	require.EqualValues(t, 1, engine.activeGlobalOperations.Load(), "the prepared merge holds an operation")
	require.Zero(t, splitTestEntries(engine), "preparing changes nothing")
	p.Release()
	require.Zero(t, engine.activeGlobalOperations.Load(), "Release ends it")
	require.Zero(t, splitTestEntries(engine), "Release changes nothing")
	total, sum := cacheTestPayloadTotalConsistent(engine)
	require.Equal(t, sum, total)

	reply, err := engine.MergeValues(ctx, cloudCacheID, protocoltest.Download(bundle))
	require.NoError(t, err)
	for _, value := range reply.Values {
		require.GreaterOrEqual(t, value.Number, reserved+uint64(len(bundle.Rows)), "the released numbers are not reused")
	}

	bad := mergeTestSource(t, "bad-root", "sent")
	mergeTestBadPayload(t, bad)
	failed, err := engine.PrepareValueMerge(ctx, cloudCacheID, protocoltest.Download(bad))
	require.ErrorContains(t, err, "codec dagql_test.Transfer")
	require.Nil(t, failed)
	require.Zero(t, engine.activeGlobalOperations.Load(), "a failed preparation holds nothing")

	p, err = engine.PrepareValueMerge(ctx, cloudCacheID, protocoltest.Download(bundle))
	require.NoError(t, err)
	closing, closed := make(chan struct{}), make(chan error, 1)
	engine.testAfterCacheClosing = func() { close(closing) }
	go func() { closed <- engine.Close(context.Background()) }()
	<-closing
	require.False(t, engine.operationsQuiescent(), "the prepared merge keeps the cache from quiescence")
	select {
	case err := <-closed:
		t.Fatalf("Close finished with a prepared merge open: %v", err)
	default:
	}
	p.Release()
	require.NoError(t, <-closed)
	require.Zero(t, engine.activeGlobalOperations.Load())
}

// A commit decides by the cache as it stands when it commits, not as it stood
// when the merge was prepared.
func TestCommitValueMergeDecidesByTheCacheAtCommit(t *testing.T) {
	t.Parallel()

	// An entry merge would have kept expires after the preparation: the
	// commit prepares the bundle in full and installs its record.
	t.Run("kept-entry-expired", func(t *testing.T) {
		t.Parallel()
		bundle := splitTestSource(t)
		ctx, c, srv := transferTestCache(t)
		local := persistedListTestResult(t, ctx, c, srv, "split-root", &transferTestValue{Text: "local"})
		prepared := 0
		c.testTransferPlanPrepared = func(i int) error {
			if i == 1 {
				prepared++
			}
			return nil
		}
		p, err := c.PrepareValueMerge(ctx, cloudCacheID, protocoltest.Download(bundle))
		require.NoError(t, err)
		mergeTestExpire(c, local.cacheSharedResult())
		reply, err := c.CommitValueMerge(ctx, p)
		require.NoError(t, err)
		require.True(t, reply.Committed)
		require.Equal(t, 2, prepared, "prepared light, then in full")
		c.egraphMu.RLock()
		res := c.resultsByID[sharedResultID(reply.Imported()[0].ResultID)]
		imported, envelope := res.imported, res.persistedEnvelope
		c.egraphMu.RUnlock()
		require.True(t, imported, "the record replaced the expired value")
		require.JSONEq(t, `{"text":"sent"}`, string(envelope.ObjectJSON))
	})

	// An entry of the root's recipe is published after the preparation: the
	// commit keeps its value instead of creating an entry.
	t.Run("entry-published", func(t *testing.T) {
		t.Parallel()
		bundle := splitTestSource(t)
		ctx, c, srv := transferTestCache(t)
		p, err := c.PrepareValueMerge(ctx, cloudCacheID, protocoltest.Download(bundle))
		require.NoError(t, err)
		local := persistedListTestResult(t, ctx, c, srv, "split-root", &transferTestValue{Text: "local"})
		reply, err := c.CommitValueMerge(ctx, p)
		require.NoError(t, err)
		require.Equal(t, uint64(local.cacheSharedResult().id), reply.Imported()[0].ResultID, "the published entry keeps its value")
		c.egraphMu.RLock()
		imported := local.cacheSharedResult().imported
		c.egraphMu.RUnlock()
		require.False(t, imported)
	})

	// Another merge of the same records commits after the preparation: the
	// commit lands on the entries it created.
	t.Run("merged-meanwhile", func(t *testing.T) {
		t.Parallel()
		bundle := splitTestSource(t)
		ctx, engine := bareTestCache(t)
		p, err := engine.PrepareValueMerge(ctx, cloudCacheID, protocoltest.Download(bundle))
		require.NoError(t, err)
		first, err := engine.MergeValues(ctx, cloudCacheID, protocoltest.Download(bundle))
		require.NoError(t, err)
		entries := splitTestEntries(engine)
		reply, err := engine.CommitValueMerge(ctx, p)
		require.NoError(t, err)
		require.True(t, reply.Committed)
		require.Equal(t, first.Imported(), reply.Imported(), "the same entries")
		require.Equal(t, entries, splitTestEntries(engine), "the commit creates nothing")
		require.Zero(t, engine.activeGlobalOperations.Load())
	})
}

// A prepared merge honours cancellation: a preparation whose context is
// cancelled returns its cause and no prepared merge, and a commit whose
// context is cancelled, before it decides or while it waits on an
// attachment, returns its cause, changes nothing, and ends the prepared
// merge.
func TestPreparedValueMergeCancellation(t *testing.T) {
	t.Parallel()

	t.Run("preparing", func(t *testing.T) {
		t.Parallel()
		bundle := splitTestSource(t)
		ctx, engine := bareTestCache(t)
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		engine.testTransferPlanPrepared = func(i int) error {
			if i == 1 {
				cancel()
			}
			return nil
		}
		p, err := engine.PrepareValueMerge(ctx, cloudCacheID, protocoltest.Download(bundle))
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, p)
		require.Zero(t, engine.activeGlobalOperations.Load())
		require.Zero(t, splitTestEntries(engine))
	})

	// An engine that holds every record prepares them all light, with no
	// payload to check cancellation before.
	t.Run("preparing-all-light", func(t *testing.T) {
		t.Parallel()
		bundle := splitTestSource(t)
		ctx, c, srv := transferTestCache(t)
		persistedListTestResult(t, ctx, c, srv, "split-root", &transferTestValue{Text: "local"})
		persistedListTestResult(t, ctx, c, srv, "split-dep", String("local"))
		entries := splitTestEntries(c)
		cancelled, cancel := context.WithCancel(ctx)
		c.testTransferPlanPrepared = func(i int) error {
			if i == len(bundle.Rows) {
				cancel()
			}
			return nil
		}
		p, err := c.PrepareValueMerge(cancelled, cloudCacheID, protocoltest.Download(bundle))
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, p)
		require.Zero(t, c.activeGlobalOperations.Load())
		require.Equal(t, entries, splitTestEntries(c))

		c.testTransferPlanPrepared = nil
		p, err = c.PrepareValueMerge(ctx, cloudCacheID, protocoltest.Download(bundle))
		require.NoError(t, err)
		light := p.prep.light
		p.Release()
		require.Len(t, light, len(bundle.Rows), "every record is prepared light")
	})

	t.Run("committing", func(t *testing.T) {
		t.Parallel()
		bundle := splitTestSource(t)
		ctx, engine := bareTestCache(t)
		p, err := engine.PrepareValueMerge(ctx, cloudCacheID, protocoltest.Download(bundle))
		require.NoError(t, err)
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		reply, err := engine.CommitValueMerge(cancelled, p)
		require.ErrorIs(t, err, context.Canceled)
		require.False(t, reply.Committed)
		require.Zero(t, splitTestEntries(engine), "a cancelled commit changes nothing")
		require.Zero(t, engine.activeGlobalOperations.Load(), "and ends the prepared merge")
		_, err = engine.CommitValueMerge(ctx, p)
		require.ErrorIs(t, err, errValueMergeEnded)
	})

	t.Run("waiting-on-an-attachment", func(t *testing.T) {
		t.Parallel()
		actx, a := bareTestCache(t)
		bundle := exportTestBundle(t, actx, a, captureTestPublish(t, actx, a, "a", "split-attach", &captureTestValue{text: "sent"}))

		bctx, b := bareTestCache(t)
		frame := &ResultCall{Kind: ResultCallKindField, Field: "split-attach", Type: NewResultCallType((&captureTestValue{}).Type()), FollowsFromInputs: true}
		attachStarted, attachRelease := make(chan struct{}), make(chan struct{})
		local := &captureTestValue{text: "local", attach: func(context.Context) error {
			close(attachStarted)
			<-attachRelease
			return nil
		}}
		published := make(chan error, 1)
		go func() {
			_, err := b.GetOrInitCall(bctx, "b", noopTypeResolver{}, &CallRequest{ResultCall: frame, IsPersistable: true}, func(context.Context) (AnyResult, error) {
				return NewResultForCall(local, frame.clone())
			})
			published <- err
		}()
		<-attachStarted
		p, err := b.PrepareValueMerge(bctx, cloudCacheID, protocoltest.Download(bundle))
		require.NoError(t, err)
		waited := make(chan sharedResultID, 1)
		b.testMergeWaitsOnAttachment = func(res *sharedResult) { waited <- res.id }
		ctx, cancel := context.WithCancel(bctx)
		committed := make(chan error, 1)
		go func() {
			_, err := b.CommitValueMerge(ctx, p)
			committed <- err
		}()
		localID := <-waited
		cancel()
		require.ErrorIs(t, <-committed, context.Canceled)
		require.Zero(t, b.activeGlobalOperations.Load(), "the commit ended the prepared merge")
		close(attachRelease)
		require.NoError(t, <-published)
		b.egraphMu.RLock()
		holding := b.resultsByID[localID].cloudHoldingLocked()
		b.egraphMu.RUnlock()
		require.Nil(t, holding, "the cancelled commit changed nothing")
	})
}

// A prepared merge has one terminal action, CommitValueMerge or Release:
// whichever comes first ends it, and every later one does nothing. A commit
// into another cache than the one that prepared it is refused, and leaves
// the prepared merge to its owner.
func TestPreparedValueMergeHasOneTerminalAction(t *testing.T) {
	t.Parallel()
	bundle := splitTestSource(t)
	prepare := func(t *testing.T) (context.Context, *Cache, *PreparedValueMerge) {
		t.Helper()
		ctx, engine := bareTestCache(t)
		p, err := engine.PrepareValueMerge(ctx, cloudCacheID, protocoltest.Download(bundle))
		require.NoError(t, err)
		return ctx, engine, p
	}

	t.Run("commit-twice", func(t *testing.T) {
		t.Parallel()
		ctx, engine, p := prepare(t)
		_, err := engine.CommitValueMerge(ctx, p)
		require.NoError(t, err)
		entries := splitTestEntries(engine)
		reply, err := engine.CommitValueMerge(ctx, p)
		require.ErrorIs(t, err, errValueMergeEnded)
		require.False(t, reply.Committed)
		require.Equal(t, entries, splitTestEntries(engine))
		require.Zero(t, engine.activeGlobalOperations.Load())
	})

	t.Run("commit-then-release", func(t *testing.T) {
		t.Parallel()
		ctx, engine, p := prepare(t)
		_, err := engine.CommitValueMerge(ctx, p)
		require.NoError(t, err)
		p.Release()
		require.Zero(t, engine.activeGlobalOperations.Load(), "the release after a commit ends nothing more")
	})

	t.Run("release-then-commit", func(t *testing.T) {
		t.Parallel()
		ctx, engine, p := prepare(t)
		p.Release()
		p.Release()
		require.Zero(t, engine.activeGlobalOperations.Load())
		_, err := engine.CommitValueMerge(ctx, p)
		require.ErrorIs(t, err, errValueMergeEnded)
		require.Zero(t, splitTestEntries(engine), "a released merge commits nothing")
		require.Zero(t, engine.activeGlobalOperations.Load())
	})

	t.Run("nil", func(t *testing.T) {
		t.Parallel()
		var p *PreparedValueMerge
		p.Release()
		ctx, engine := bareTestCache(t)
		_, err := engine.CommitValueMerge(ctx, p)
		require.Error(t, err)
	})

	t.Run("another-cache", func(t *testing.T) {
		t.Parallel()
		_, engine, p := prepare(t)
		octx, other := bareTestCache(t)
		_, err := other.CommitValueMerge(octx, p)
		require.Error(t, err)
		require.NotErrorIs(t, err, errValueMergeEnded)
		require.Zero(t, splitTestEntries(other))
		require.Zero(t, other.activeGlobalOperations.Load())
		require.EqualValues(t, 1, engine.activeGlobalOperations.Load(), "the prepared merge is still its owner's")
		p.Release()
		require.Zero(t, engine.activeGlobalOperations.Load())
	})

	// A commit and a release racing: exactly one is the terminal action.
	t.Run("commit-and-release-race", func(t *testing.T) {
		t.Parallel()
		for range 20 {
			ctx, engine, p := prepare(t)
			var wg sync.WaitGroup
			var reply MergeReply
			var err error
			start := make(chan struct{})
			wg.Go(func() {
				<-start
				reply, err = engine.CommitValueMerge(ctx, p)
			})
			wg.Go(func() {
				<-start
				p.Release()
			})
			close(start)
			wg.Wait()
			require.Zero(t, engine.activeGlobalOperations.Load())
			if err != nil {
				require.True(t, errors.Is(err, errValueMergeEnded), "unexpected error: %v", err)
				require.Zero(t, splitTestEntries(engine))
				continue
			}
			require.True(t, reply.Committed)
			require.Equal(t, len(bundle.Rows), splitTestEntries(engine))
		}
	})
}
