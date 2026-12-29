package dagql

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/dagger/dagger/engine/remotecache/protocoltest"
)

const observedTestKey = digest.Digest("observed-test-key")

func observedTestRecord(read string) *ObservedRecord {
	return &ObservedRecord{Key: observedTestKey, Reads: []ObservedReads{{
		Mount: "/src", Source: "source", Complete: true,
		Looked: []string{read}, Digest: digest.FromString(read),
	}}}
}

// observedTestRun runs the persistable call named field, whose resolver gives
// its result the record.
func observedTestRun(t *testing.T, ctx context.Context, c *Cache, srv *Server, session, field string, record *ObservedRecord) AnyResult {
	t.Helper()
	frame := &ResultCall{Kind: ResultCallKindField, Field: field, Type: NewResultCallType(String("").Type())}
	res, err := c.GetOrInitCall(ctx, session, srv, &CallRequest{ResultCall: frame, IsPersistable: true}, func(ctx context.Context) (AnyResult, error) {
		SetObservedRecord(ctx, record)
		return NewResultForCall(String(field), frame)
	})
	require.NoError(t, err)
	return res
}

func observedTestIDs(ctx context.Context, c *Cache) []uint64 {
	var ids []uint64
	for _, candidate := range c.ObservedCandidates(ctx, observedTestKey) {
		ids = append(ids, candidate.ResultID)
	}
	return ids
}

// A record outlives the engine that made it, and goes when its result does.
func TestCacheObservedRecordSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache.db")
	ctx, c, srv := persistedListTestCache(t, path)
	record := observedTestRecord("go.mod")

	s1 := currentEntryTestSession(ctx, c, "session-1")
	res := observedTestRun(t, s1, c, srv, "session-1", "observed", record)
	id := res.cacheSharedResult().id
	require.Equal(t, []uint64{uint64(id)}, observedTestIDs(s1, c))
	require.NoError(t, c.ReleaseSession(s1, "session-1"))
	require.NoError(t, c.WaitSessionRelease(s1, "session-1"))
	require.NoError(t, c.Close(ctx))

	ctx, c, srv = persistedListTestCache(t, path)
	candidates := c.ObservedCandidates(ctx, observedTestKey)
	require.Len(t, candidates, 1)
	require.Equal(t, uint64(id), candidates[0].ResultID)
	require.Equal(t, record, candidates[0].Record)
	s2 := currentEntryTestSession(ctx, c, "session-2")
	loaded, ok, err := c.LoadObserved(s2, "session-2", srv, candidates[0])
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, String("observed"), loaded.Unwrap())
	require.Equal(t, record, c.ObservedRecordOf(s2, loaded))
	require.NoError(t, c.ReleaseSession(s2, "session-2"))
	require.NoError(t, c.WaitSessionRelease(s2, "session-2"))

	_, removed, err := c.removePersistedEdge(ctx, id)
	require.NoError(t, err)
	require.True(t, removed)
	require.Empty(t, observedTestIDs(ctx, c))
}

// A result whose work read what a module's context holds says so, and so does
// every call that is handed it, though it ran no work of its own. No lookup by
// the record's key finds it. All of it outlives the engine.
func TestCacheObservedReadsContextIsKept(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache.db")
	ctx, c, srv := persistedListTestCache(t, path)
	session := currentEntryTestSession(ctx, c, "session")
	get := func(ctx context.Context, field string, work func(context.Context)) AnyResult {
		t.Helper()
		frame := &ResultCall{Kind: ResultCallKindField, Field: field, Type: NewResultCallType(String("").Type())}
		res, err := c.GetOrInitCall(ctx, "session", srv, &CallRequest{ResultCall: frame, IsPersistable: true}, func(ctx context.Context) (AnyResult, error) {
			if work != nil {
				work(ctx)
			}
			return NewResultForCall(String(field), frame)
		})
		require.NoError(t, err)
		return res
	}
	// takes reports whether a call that is handed the result of field reads
	// context, when that result is cached already and so runs no work.
	takes := func(ctx context.Context, field string) bool {
		t.Helper()
		collector := NewObservedCollector(ctx, nil)
		get(WithObservedCollector(ctx, collector), field, func(context.Context) {
			t.Errorf("%s ran again", field)
		})
		_, _, err := c.HandedObservedReads(ctx, collector, nil)
		require.NoError(t, err)
		return collector.ReadsContext()
	}

	// A call says that its work read context, with a record of reads or none.
	get(session, "says so", func(ctx context.Context) { MarkResultReadsContext(ctx) })
	get(session, "says so with a record", func(ctx context.Context) {
		SetObservedRecord(ctx, observedTestRecord("go.mod"))
		MarkResultReadsContext(ctx)
	})
	get(session, "reads nothing", nil)
	// A record that says it is not found by its key, which another does.
	get(session, "keyed and says so", func(ctx context.Context) {
		record := observedTestRecord("go.mod")
		record.ReadsContext = true
		SetObservedRecord(ctx, record)
	})
	other := get(session, "keyed", func(ctx context.Context) { SetObservedRecord(ctx, observedTestRecord("other")) })
	require.Equal(t, []uint64{uint64(other.cacheSharedResult().id)}, observedTestIDs(session, c))

	check := func(ctx context.Context) {
		t.Helper()
		require.True(t, takes(ctx, "says so"))
		require.True(t, takes(ctx, "says so with a record"))
		require.True(t, takes(ctx, "keyed and says so"))
		require.False(t, takes(ctx, "keyed"))
		require.False(t, takes(ctx, "reads nothing"))
	}
	check(session)

	require.NoError(t, c.ReleaseSession(session, "session"))
	require.NoError(t, c.WaitSessionRelease(session, "session"))
	require.NoError(t, c.Close(ctx))
	ctx, c, srv = persistedListTestCache(t, path)
	session = currentEntryTestSession(ctx, c, "session")
	check(session)
	require.Len(t, observedTestIDs(session, c), 1, "the record that doesn't say so is found, and no other")
}

// A module call may read what a module's context holds, which no input of it
// says, so work that is handed its result counts as having read it unless the
// cache has evidence that the call executed here and read none. A result
// another cache sent, and a call the cache learned as another way to get a
// result, have none, however they are reached.
func TestCacheObservedModuleCallNeedsEvidence(t *testing.T) {
	t.Parallel()

	type env struct {
		ctx context.Context
		c   *Cache
		srv *Server
	}
	setup := func(t *testing.T) (env, uint64) {
		t.Helper()
		ctx, c, srv := transferTestCache(t)
		module := persistedListTestResult(t, ctx, c, srv, "module", String("module"))
		return env{currentEntryTestSession(ctx, c, "test-session"), c, srv}, uint64(module.cacheSharedResult().id)
	}
	moduleCall := func(moduleID uint64, field string) *ResultCall {
		return &ResultCall{
			Kind: ResultCallKindField, Field: field, Type: NewResultCallType(String("").Type()), FollowsFromInputs: true,
			Module: &ResultCallModule{Name: "helper", ResultRef: &ResultCallRef{ResultID: moduleID}},
		}
	}
	// get answers frame in e's cache, with the work run when it has to. Each
	// takes the test t that is using it, as the subtests run in parallel.
	get := func(t *testing.T, e env, frame *ResultCall, work func(context.Context)) AnyResult {
		t.Helper()
		res, err := e.c.GetOrInitCall(e.ctx, "test-session", e.srv, &CallRequest{ResultCall: frame, IsPersistable: true}, func(ctx context.Context) (AnyResult, error) {
			if work == nil {
				t.Errorf("%s ran again", frame.Field)
			} else {
				work(ctx)
			}
			return NewResultForCall(String(frame.Field), frame)
		})
		require.NoError(t, err)
		return res
	}
	// takes reports whether work handed the result that frame answers with,
	// which is cached and so runs nothing, reads context.
	takes := func(t *testing.T, e env, frame *ResultCall) bool {
		t.Helper()
		collector := NewObservedCollector(e.ctx, nil)
		get(t, env{WithObservedCollector(e.ctx, collector), e.c, e.srv}, frame, nil)
		_, _, err := e.c.HandedObservedReads(e.ctx, collector, nil)
		require.NoError(t, err)
		return collector.ReadsContext()
	}
	// export sends res to a cache of its own, as the remote cache does, and
	// returns it there with the frame its call has in that cache.
	export := func(t *testing.T, from env, res AnyResult) (env, AnyResult, *ResultCall) {
		t.Helper()
		bctx, b, bsrv := transferTestCache(t)
		reply, err := b.MergeValues(bctx, cloudCacheID, protocoltest.Download(exportTestBundle(t, from.ctx, from.c, res)))
		require.NoError(t, err)
		require.True(t, reply.Committed)
		imported := reply.Imported()
		require.Len(t, imported, 1)
		got, err := b.LoadResultByResultID(bctx, "test-session", bsrv, imported[0].ResultID)
		require.NoError(t, err)
		require.True(t, IsImportedResult(got))
		return env{currentEntryTestSession(bctx, b, "test-session"), b, bsrv}, got, got.cacheSharedResult().loadResultCall().clone()
	}

	t.Run("a call that executed here and read nothing", func(t *testing.T) {
		t.Parallel()
		e, moduleID := setup(t)
		clean := moduleCall(moduleID, "clean")
		get(t, e, clean, func(context.Context) {})
		require.False(t, takes(t, e, clean.clone()), "answered from the cache, with the evidence of its own run")
	})

	t.Run("a call that executed here and read context", func(t *testing.T) {
		t.Parallel()
		e, moduleID := setup(t)
		reads := moduleCall(moduleID, "reads")
		get(t, e, reads, func(ctx context.Context) { MarkResultReadsContext(ctx) })
		require.True(t, takes(t, e, reads.clone()))
	})

	t.Run("a result another cache sent", func(t *testing.T) {
		t.Parallel()
		a, moduleID := setup(t)
		clean := moduleCall(moduleID, "clean")
		sent := get(t, a, clean, func(context.Context) {})
		require.False(t, takes(t, a, clean.clone()), "the cache that ran it has the evidence")

		b, _, frame := export(t, a, sent)
		require.True(t, takes(t, b, frame), "asked for directly")
	})

	t.Run("a call that depends on a result another cache sent", func(t *testing.T) {
		t.Parallel()
		a, moduleID := setup(t)
		sent := get(t, a, moduleCall(moduleID, "sent"), func(context.Context) {})
		b, imported, _ := export(t, a, sent)
		// Nothing asks the module call: the work is handed an object made from
		// its result.
		uses := &ResultCall{Kind: ResultCallKindField, Field: "uses", Type: NewResultCallType(String("").Type()), Receiver: &ResultCallRef{ResultID: uint64(imported.cacheSharedResult().id)}}
		get(t, b, uses, func(context.Context) {})
		require.True(t, takes(t, b, uses.clone()), "reached through the call that depends on it")
	})

	t.Run("a call the cache learned for a result it ran", func(t *testing.T) {
		t.Parallel()
		e, moduleID := setup(t)
		own := moduleCall(moduleID, "own")
		res := get(t, e, own, func(context.Context) {})
		learned := moduleCall(moduleID, "learned")
		require.NoError(t, e.c.TeachCallEquivalentToResult(e.ctx, "test-session", learned, res))
		require.True(t, takes(t, e, learned.clone()), "the call that no run here answered")
		require.False(t, takes(t, e, own.clone()), "the call that ran here, still")
	})

	t.Run("a call learned for a result that was sent", func(t *testing.T) {
		t.Parallel()
		a, moduleID := setup(t)
		sent := get(t, a, moduleCall(moduleID, "sent"), func(context.Context) {})
		b, imported, _ := export(t, a, sent)
		learned := moduleCall(imported.cacheSharedResult().loadResultCall().Module.ResultRef.ResultID, "learned")
		require.NoError(t, b.c.TeachCallEquivalentToResult(b.ctx, "test-session", learned, imported))
		require.True(t, takes(t, b, learned.clone()))
	})

	// result makes a result of the content its argument names, which another
	// result of the same content is equal to.
	result := func(t *testing.T, e env, field, content string) uint64 {
		t.Helper()
		frame := &ResultCall{Kind: ResultCallKindField, Field: field, Type: NewResultCallType(String("").Type()), FollowsFromInputs: true}
		res, err := e.c.GetOrInitCall(e.ctx, "test-session", e.srv, &CallRequest{ResultCall: frame, IsPersistable: true}, func(ctx context.Context) (AnyResult, error) {
			made, err := NewResultForCall(String(field), frame)
			if err != nil {
				return nil, err
			}
			return made.WithContentDigest(ctx, digest.FromString(content))
		})
		require.NoError(t, err)
		return uint64(res.cacheSharedResult().id)
	}
	// taking is the module call on the result with the ID id.
	taking := func(moduleID, id uint64) *ResultCall {
		frame := moduleCall(moduleID, "helper")
		frame.Receiver = &ResultCallRef{ResultID: id}
		return frame
	}
	// inKind is the module call of a module whose context is of kind.
	inKind := func(moduleID uint64, kind string) *ResultCall {
		frame := moduleCall(moduleID, "helper")
		frame.ImplicitInputs = []*ResultCallArg{{Name: "contextKind", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: kind}}}
		return frame
	}

	// The session that asks again takes results of its own, made another way
	// from the first session's and of equal content, so the cache answers the
	// call with the result it made before. That is the same call, and it
	// executed here.
	t.Run("a call asked again with other results that are equal to its inputs", func(t *testing.T) {
		t.Parallel()
		e, moduleID := setup(t)
		first, second := result(t, e, "first", "the same content"), result(t, e, "second", "the same content")
		require.NotEqual(t, first, second)
		get(t, e, taking(moduleID, first), func(context.Context) {})
		require.False(t, takes(t, e, taking(moduleID, second)), "answered with the result of the call that executed")
	})

	// A call on a receiver of other content than the one that executed is
	// another call, though its field, arguments and kind are the same. The
	// remote cache teaches a call it is sent as another way to get a result
	// that the other cache made, which says nothing of the receivers.
	t.Run("a call learned for a result, on a receiver of other content", func(t *testing.T) {
		t.Parallel()
		e, moduleID := setup(t)
		one, other := result(t, e, "one", "content one"), result(t, e, "other", "content two")
		res := get(t, e, taking(moduleID, one), func(context.Context) {})
		require.NoError(t, e.c.TeachCallEquivalentToResult(e.ctx, "test-session", taking(moduleID, other), res))
		require.True(t, takes(t, e, taking(moduleID, other)), "the call that no run here answered")
		require.False(t, takes(t, e, taking(moduleID, one)), "the call that ran here, still")
	})

	// A call of a module whose context is of another kind reads other files.
	t.Run("a call learned for a result, of another kind", func(t *testing.T) {
		t.Parallel()
		e, moduleID := setup(t)
		res := get(t, e, inKind(moduleID, "git-local"), func(context.Context) {})
		require.NoError(t, e.c.TeachCallEquivalentToResult(e.ctx, "test-session", inKind(moduleID, "host"), res))
		require.True(t, takes(t, e, inKind(moduleID, "host")), "the call of the other kind")
		require.False(t, takes(t, e, inKind(moduleID, "git-local")), "the call that ran here, still")
	})

	t.Run("evidence outlives the engine", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "cache.db")
		ctx, c, srv := persistedListTestCache(t, path)
		srv.InstallObject(NewClass(srv, ClassOpts[*transferTestValue]{}))
		module := persistedListTestResult(t, ctx, c, srv, "module", String("module"))
		clean := moduleCall(uint64(module.cacheSharedResult().id), "clean")
		e := env{currentEntryTestSession(ctx, c, "test-session"), c, srv}
		get(t, e, clean, func(context.Context) {})
		require.False(t, takes(t, e, clean.clone()))
		require.NoError(t, c.ReleaseSession(e.ctx, "test-session"))
		require.NoError(t, c.WaitSessionRelease(e.ctx, "test-session"))
		require.NoError(t, c.Close(ctx))

		ctx, c, srv = persistedListTestCache(t, path)
		srv.InstallObject(NewClass(srv, ClassOpts[*transferTestValue]{}))
		e = env{currentEntryTestSession(ctx, c, "test-session"), c, srv}
		require.False(t, takes(t, e, clean.clone()), "answered from what the earlier engine saved")
	})
}

// A module call that fails may have read what a module's context holds before
// it did, and the work that catches the error can't tell. That holds as well
// for a caller that joined the call another was making, which gets the error
// though what the call read was marked on the other's collector alone.
func TestCacheObservedFailedModuleCallMarksEveryCaller(t *testing.T) {
	t.Parallel()

	ctx, c, srv := transferTestCache(t)
	module := persistedListTestResult(t, ctx, c, srv, "module", String("module"))
	session := currentEntryTestSession(ctx, c, "test-session")
	const concurrencyKey = "test-session"
	frame := &ResultCall{
		Kind: ResultCallKindField, Field: "helper", Type: NewResultCallType(String("").Type()), FollowsFromInputs: true,
		Module: &ResultCallModule{Name: "helper", ResultRef: &ResultCallRef{ResultID: uint64(module.cacheSharedResult().id)}},
	}

	type caller struct {
		collector *ObservedCollector
		done      chan error
	}
	// start makes the call of frame under a collector of its own, as the work
	// of one check does.
	start := func(frame *ResultCall, work func(context.Context) error) *caller {
		started := &caller{collector: NewObservedCollector(session, nil), done: make(chan error, 1)}
		go func() {
			_, err := c.GetOrInitCall(WithObservedCollector(session, started.collector), "test-session", srv, &CallRequest{ResultCall: frame, ConcurrencyKey: concurrencyKey},
				func(ctx context.Context) (AnyResult, error) { return nil, work(ctx) })
			started.done <- err
		}()
		return started
	}

	// The maker's callback waits for release, which the cleanup gives too, so a
	// failed assertion never leaves it parked.
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	releaseMaker := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseMaker)
	// outcome is what a caller returned, once it has returned, within a time
	// that a failure of the cache to answer at all does not outlast.
	outcome := func(who *caller) error {
		select {
		case err := <-who.done:
			return err
		case <-time.After(10 * time.Second):
			return errors.New("the call did not return")
		}
	}
	maker := start(frame, func(ctx context.Context) error {
		close(entered)
		// The helper calls a dependency that reads a file through a +defaultPath
		// argument, and then fails on what it read.
		MarkReadsContext(ctx)
		<-release
		return errors.New("the flag is one")
	})
	select {
	case <-entered:
	case err := <-maker.done:
		require.FailNow(t, "the call returned before its callback ran", "%v", err)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "the call's callback did not run")
	}
	joiner := start(frame.clone(), func(context.Context) error {
		t.Error("the call that the joiner asked for ran again")
		return errors.New("ran again")
	})
	// Whether the second caller joined is told once both callers have
	// returned, so that a caller that did not still lets the first go.
	joined := false
	for deadline := time.Now().Add(10 * time.Second); !joined && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		c.callsMu.Lock()
		for keys, ongoing := range c.ongoingCalls {
			if keys.concurrencyKey == concurrencyKey && ongoing.waiters == 2 {
				joined = true
			}
		}
		c.callsMu.Unlock()
		if len(joiner.done) > 0 {
			break
		}
	}
	releaseMaker()
	makerErr, joinerErr := outcome(maker), outcome(joiner)
	require.True(t, joined, "the second caller joined the call")
	require.ErrorContains(t, makerErr, "the flag is one")
	require.ErrorContains(t, joinerErr, "the flag is one")

	for name, caller := range map[string]*caller{"the caller that made the call": maker, "the caller that joined it": joiner} {
		_, _, err := c.HandedObservedReads(session, caller.collector, nil)
		require.NoError(t, err)
		require.True(t, caller.collector.ReadsContext(), name)
	}
}

// What a call reads of a module's context marks the work it is made under, up
// to the outermost, and no other work. A call made with no work collecting
// marks none.
func TestMarkReadsContext(t *testing.T) {
	outer := &ObservedCollector{}
	inner := &ObservedCollector{parent: outer}
	sibling := &ObservedCollector{parent: outer}

	MarkReadsContext(t.Context())
	require.False(t, outer.ReadsContext())

	MarkReadsContext(WithObservedCollector(t.Context(), inner))
	require.True(t, inner.ReadsContext())
	require.True(t, outer.ReadsContext())
	require.False(t, sibling.ReadsContext())

	// A collector that its owner released keeps nothing, but the work above it
	// still has what was read.
	other := &ObservedCollector{}
	released := &ObservedCollector{parent: other}
	released.Release()
	MarkReadsContext(WithObservedCollector(t.Context(), released))
	require.False(t, released.ReadsContext())
	require.True(t, other.ReadsContext())

	var none *ObservedCollector
	require.False(t, none.ReadsContext())
}

// Work that was told what no record holds, as by a user's answer to a question
// it asked, reports unknown with no result handed to it that says so, as does
// the work of every call it is made under, up to the outermost, and no other
// work. A call made with no work collecting marks none.
func TestCacheObservedWorkTold(t *testing.T) {
	t.Parallel()

	ctx, c, _ := transferTestCache(t)
	outer := NewObservedCollector(ctx, nil)
	inner := NewObservedCollector(WithObservedCollector(ctx, outer), nil)
	sibling := NewObservedCollector(WithObservedCollector(ctx, outer), nil)
	// unknown reports what both ways to collect the reads of the work say.
	unknown := func(collector *ObservedCollector) (handed, collected bool) {
		t.Helper()
		_, handed, err := c.HandedObservedReads(ctx, collector, nil)
		require.NoError(t, err)
		_, collected, err = c.CollectObservedReads(ctx, collector, nil)
		require.NoError(t, err)
		return handed, collected
	}
	requireUnknown := func(want bool, collectors ...*ObservedCollector) {
		t.Helper()
		for _, collector := range collectors {
			handed, collected := unknown(collector)
			require.Equal(t, want, handed, "HandedObservedReads")
			require.Equal(t, want, collected, "CollectObservedReads")
		}
	}

	MarkWorkTold(ctx)
	requireUnknown(false, outer, inner, sibling)

	MarkWorkTold(WithObservedCollector(ctx, inner))
	requireUnknown(true, inner, outer)
	requireUnknown(false, sibling)

	// A collector that its owner released keeps nothing, but the work above it
	// was told all the same.
	other := NewObservedCollector(ctx, nil)
	released := NewObservedCollector(WithObservedCollector(ctx, other), nil)
	released.Release()
	MarkWorkTold(WithObservedCollector(ctx, released))
	requireUnknown(false, released)
	requireUnknown(true, other)
}

// A lookup finds one result for each distinct record, in at most
// maxObservedRecords of them, and the ones least recently used drop out of it,
// however many results share one. Every result keeps its record: what its run
// read stays true.
func TestCacheObservedRecordsPerKeyAreBounded(t *testing.T) {
	ctx, c, srv := persistedListTestCache(t, filepath.Join(t.TempDir(), "cache.db"))
	ctx = currentEntryTestSession(ctx, c, "session")
	var results []AnyResult
	var ids []uint64
	run := func(field, read string) {
		res := observedTestRun(t, ctx, c, srv, "session", field, observedTestRecord(read))
		results = append(results, res)
		ids = append(ids, uint64(res.cacheSharedResult().id))
	}
	for i := range maxObservedRecords {
		run(fmt.Sprintf("run%d", i), fmt.Sprintf("file%d", i))
	}
	// The same record again: the lookup finds it once, at its newer result.
	run("again", "file0")
	found := observedTestIDs(ctx, c)
	require.Len(t, found, maxObservedRecords)
	require.Equal(t, ids[maxObservedRecords], found[0])
	require.NotContains(t, found, ids[0])

	// file1 was used since file2 was, so one more record takes file2's place.
	for _, candidate := range c.ObservedCandidates(ctx, observedTestKey) {
		if candidate.ResultID == ids[1] {
			_, ok, err := c.LoadObserved(ctx, "session", srv, candidate)
			require.NoError(t, err)
			require.True(t, ok)
		}
	}
	run("more", "another")
	found = observedTestIDs(ctx, c)
	require.Len(t, found, maxObservedRecords)
	require.Contains(t, found, ids[1])
	require.NotContains(t, found, ids[2])
	require.Equal(t, observedTestRecord("file2"), c.ObservedRecordOf(ctx, results[2]))

	for i := range 3 * maxObservedRecords {
		run(fmt.Sprintf("same%d", i), "another")
	}
	require.Len(t, c.observedByKey[observedTestKey], maxObservedRecords)
	require.Equal(t, ids[len(ids)-1], observedTestIDs(ctx, c)[0])
}

// Results that hold one record are found by it for as long as any of them
// lives: the lookup finds one of them, and when that one goes, another takes its
// place, as it does when the cache is made of what a restart reads back. Two
// sessions that run one call before either has a record make such results, and
// so does a record that the first lookup declined to use.
func TestCacheObservedRecordOutlivesTheResultIndexedForIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache.db")
	ctx, c, srv := persistedListTestCache(t, path)
	s1 := currentEntryTestSession(ctx, c, "session-1")
	var all []uint64
	for _, field := range []string{"first", "second", "third"} {
		res := observedTestRun(t, s1, c, srv, "session-1", field, observedTestRecord("go.mod"))
		all = append(all, uint64(res.cacheSharedResult().id))
	}
	require.NoError(t, c.ReleaseSession(s1, "session-1"))
	require.NoError(t, c.WaitSessionRelease(s1, "session-1"))

	// dropIndexed removes the result that the lookup finds, and returns it.
	dropIndexed := func(c *Cache) uint64 {
		t.Helper()
		found := observedTestIDs(ctx, c)
		require.Len(t, found, 1, "one record is found once")
		_, removed, err := c.removePersistedEdge(ctx, sharedResultID(found[0]))
		require.NoError(t, err)
		require.True(t, removed)
		return found[0]
	}

	dropped := dropIndexed(c)
	require.NotContains(t, observedTestIDs(ctx, c), dropped)
	require.Len(t, observedTestIDs(ctx, c), 1, "one of the two left finds the record")
	require.Contains(t, all, observedTestIDs(ctx, c)[0])
	require.NoError(t, c.Close(ctx))

	ctx, c, _ = persistedListTestCache(t, path)
	left := observedTestIDs(ctx, c)
	require.Len(t, left, 1, "a restart finds the record of what is left")
	require.NotContains(t, left, dropped)
	next := dropIndexed(c)
	require.Len(t, observedTestIDs(ctx, c), 1, "the last of them is found after the restart took the one before")
	require.NotContains(t, observedTestIDs(ctx, c), next)
	require.NotContains(t, observedTestIDs(ctx, c), dropped)

	dropIndexed(c)
	require.Empty(t, observedTestIDs(ctx, c))
	require.Empty(t, c.observedByKey)
}

// Results that hold one record and are not the one a lookup finds are bounded,
// with the ones least recently used going first, so a call that runs again and
// again adds no more than maxObservedRecords of them to its record.
func TestCacheObservedSparesOfARecordAreBounded(t *testing.T) {
	ctx, c, srv := persistedListTestCache(t, filepath.Join(t.TempDir(), "cache.db"))
	ctx = currentEntryTestSession(ctx, c, "session")
	var ids []uint64
	for i := range 3 * maxObservedRecords {
		res := observedTestRun(t, ctx, c, srv, "session", fmt.Sprintf("same%d", i), observedTestRecord("go.mod"))
		ids = append(ids, uint64(res.cacheSharedResult().id))
	}
	slots := c.observedByKey[observedTestKey]
	require.Len(t, slots, 1)
	require.Equal(t, ids[len(ids)-1], uint64(slots[0].res.id))
	require.Len(t, slots[0].spares, maxObservedRecords)
	var kept []uint64
	for _, spare := range slots[0].spares {
		kept = append(kept, uint64(spare.id))
	}
	require.ElementsMatch(t, ids[len(ids)-1-maxObservedRecords:len(ids)-1], kept)
	// Every result keeps its record, spare or not.
	for _, id := range ids {
		require.NotNil(t, c.observedByResult[sharedResultID(id)], "result %d", id)
	}
}

// Records that don't hold all that was read of a directory are told apart by
// the directory, which they alone hold for.
func TestCacheObservedIncompleteRecordsKeptByDirectory(t *testing.T) {
	ctx, c, srv := persistedListTestCache(t, filepath.Join(t.TempDir(), "cache.db"))
	ctx = currentEntryTestSession(ctx, c, "session")
	record := func(source digest.Digest, complete bool) *ObservedRecord {
		return &ObservedRecord{Key: observedTestKey, Reads: []ObservedReads{{Mount: "0", Source: source, Complete: complete}}}
	}
	observedTestRun(t, ctx, c, srv, "session", "read nothing", record("one", true))
	observedTestRun(t, ctx, c, srv, "session", "not known of one", record("one", false))
	observedTestRun(t, ctx, c, srv, "session", "not known of another", record("two", false))
	require.Len(t, observedTestIDs(ctx, c), 3)
}

// A candidate loads only while its result holds the value its record is of.
func TestCacheObservedCandidateReplacedBeforeItsLoad(t *testing.T) {
	ctx, c, srv := persistedListTestCache(t, filepath.Join(t.TempDir(), "cache.db"))
	s1 := currentEntryTestSession(ctx, c, "session-1")
	res := observedTestRun(t, s1, c, srv, "session-1", "observed", observedTestRecord("go.mod"))
	require.NoError(t, c.ReleaseSession(s1, "session-1"))
	require.NoError(t, c.WaitSessionRelease(s1, "session-1"))
	listed := c.ObservedCandidates(ctx, observedTestKey)
	require.Len(t, listed, 1)

	// The idle result expires, and the call's next run replaces its value.
	currentEntryTestExpire(c, res)
	s2 := currentEntryTestSession(ctx, c, "session-2")
	again := observedTestRun(t, s2, c, srv, "session-2", "observed", observedTestRecord("go.sum"))
	require.Equal(t, res.cacheSharedResult().id, again.cacheSharedResult().id)

	_, ok, err := c.LoadObserved(s2, "session-2", srv, listed[0])
	require.NoError(t, err)
	require.False(t, ok)
	listed = c.ObservedCandidates(ctx, observedTestKey)
	require.Len(t, listed, 1)
	_, ok, err = c.LoadObserved(s2, "session-2", srv, listed[0])
	require.NoError(t, err)
	require.True(t, ok)
}

// The key of a call leaves out only what replaced names: another directory
// there keeps the key, and anything else different on the chain changes it.
func TestCacheObservedKey(t *testing.T) {
	c := &Cache{}
	typ := NewResultCallType(String("").Type())
	field := func(name string, receiver *ResultCall, args ...*ResultCallArg) *ResultCall {
		frame := &ResultCall{Kind: ResultCallKindField, Field: name, Type: typ, Args: args}
		if receiver != nil {
			frame.Receiver = &ResultCallRef{Call: receiver}
		}
		return frame
	}
	arg := func(name, value string) *ResultCallArg {
		return &ResultCallArg{Name: name, Value: &ResultCallLiteral{Kind: ResultCallLiteralKindResultRef, ResultRef: &ResultCallRef{Call: field(value, nil)}}}
	}
	follow := func(frame *ResultCall) bool { return frame.Field != "exec" }
	replaced := func(frame *ResultCall) string {
		if frame.Field == "observe" {
			return "source"
		}
		return ""
	}
	key := func(base, source, other string) digest.Digest {
		observed := field("observe", field(base, nil), arg("source", source), arg("owner", "someone"))
		got, err := c.ObservedKey(field("exec", field("env", observed, arg("value", other))), follow, replaced)
		require.NoError(t, err)
		require.NotEmpty(t, got)
		return got
	}
	want := key("base", "one", "x")
	require.Equal(t, want, key("base", "two", "x"))
	require.NotEqual(t, want, key("another", "one", "x"))
	require.NotEqual(t, want, key("base", "one", "y"))

	// An observe below an exec is not on the chain.
	below := field("exec", field("observe", nil, arg("source", "one")))
	got, err := c.ObservedKey(field("exec", below), follow, replaced)
	require.NoError(t, err)
	require.Empty(t, got)
}

// A record of a run over an input that can differ from one run to the next is
// found for calls over that run alone. When the input's value is replaced, as
// after it expired, a call over it still has the recipe it had, but not what
// the first run read: the record is not found for it, and the names records
// know the call by are other too.
func TestCacheObservedKeyNamesTheRunOfAnInput(t *testing.T) {
	ctx, c, srv := persistedListTestCache(t, filepath.Join(t.TempDir(), "cache.db"))
	s1 := currentEntryTestSession(ctx, c, "session-1")
	typ := NewResultCallType(String("").Type())
	// A call that is not declared to follow from its inputs can differ.
	input := observedTestRun(t, s1, c, srv, "session-1", "input", nil)
	over := func(input AnyResult) *ResultCall {
		source := &ResultCallRef{Call: &ResultCall{Kind: ResultCallKindField, Field: "source", Type: typ}}
		observe := &ResultCall{
			Kind: ResultCallKindField, Field: "observe", Type: typ,
			Receiver: &ResultCallRef{ResultID: uint64(input.cacheSharedResult().id)},
			Args:     []*ResultCallArg{{Name: "source", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindResultRef, ResultRef: source}}},
		}
		return &ResultCall{Kind: ResultCallKindField, Field: "exec", Type: typ, Receiver: &ResultCallRef{Call: observe}}
	}
	keys := func(input AnyResult) (key, name digest.Digest) {
		t.Helper()
		call := over(input)
		key, err := c.ObservedKey(call,
			func(frame *ResultCall) bool { return frame.Field != "exec" },
			func(frame *ResultCall) string {
				if frame.Field == "observe" {
					return "source"
				}
				return ""
			})
		require.NoError(t, err)
		require.NotEmpty(t, key)
		name, err = c.CallDigestReplacing(call, func(*ResultCallRef) (digest.Digest, bool, error) { return "", false, nil })
		require.NoError(t, err)
		return key, name
	}

	first, firstName := keys(input)
	record := observedTestRecord("go.mod")
	record.Key = first
	observedTestRun(t, s1, c, srv, "session-1", "exec", record)
	require.Len(t, c.ObservedCandidates(ctx, first), 1)
	require.NoError(t, c.ReleaseSession(s1, "session-1"))
	require.NoError(t, c.WaitSessionRelease(s1, "session-1"))

	// The input expires, and its next run replaces its value.
	currentEntryTestExpire(c, input)
	s2 := currentEntryTestSession(ctx, c, "session-2")
	again := observedTestRun(t, s2, c, srv, "session-2", "input", nil)
	require.Equal(t, input.cacheSharedResult().id, again.cacheSharedResult().id)

	second, secondName := keys(again)
	require.NotEqual(t, first, second)
	require.NotEqual(t, firstName, secondName)
	require.Empty(t, c.ObservedCandidates(ctx, second))
	require.Len(t, c.ObservedCandidates(ctx, first), 1, "the record still holds for the run it is of")
}

// An implicit input declared by LeaveOutOfRecords is in a call's identity, but
// not in the names records know a run by: not in the call's own, nor in an
// input counted by its recipe. Anything else that differs still is.
func TestCacheRecordNamesLeaveOutInputs(t *testing.T) {
	const input = "testRecordLeftOut"
	LeaveOutOfRecords(input)
	c := &Cache{}
	typ := NewResultCallType(String("").Type())
	str := func(name, value string) *ResultCallArg {
		return &ResultCallArg{Name: name, Value: &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: value}}
	}
	// field is a call that has the input when kind is set.
	field := func(name, kind string, receiver *ResultCall, args ...*ResultCallArg) *ResultCall {
		frame := &ResultCall{Kind: ResultCallKindField, Field: name, Type: typ, Args: args}
		if kind != "" {
			frame.ImplicitInputs = []*ResultCallArg{str(input, kind)}
		}
		if receiver != nil {
			frame.Receiver = &ResultCallRef{Call: receiver}
		}
		return frame
	}
	// run is a call on a receiver of its own, given another call as an argument:
	// each counts by its recipe, which has the input where kind is set.
	run := func(kind, path string) *ResultCall {
		given := &ResultCallArg{Name: "given", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindResultRef, ResultRef: &ResultCallRef{Call: field("given", kind, nil)}}}
		return field("run", kind, field("recv", kind, nil, str("path", path)), given)
	}
	keep := func(*ResultCallRef) (digest.Digest, bool, error) { return "", false, nil }
	named := func(frame *ResultCall) digest.Digest {
		got, err := c.CallDigestReplacing(frame, keep)
		require.NoError(t, err)
		return got
	}
	identity := func(frame *ResultCall) digest.Digest {
		got, err := (&contentPreferredDigestTraversal{cache: c, noMemos: true}).digest(frame)
		require.NoError(t, err)
		return got
	}

	t.Run("the name of a call", func(t *testing.T) {
		want := named(run("host", "a"))
		require.Equal(t, want, named(run("git", "a")))
		require.Equal(t, want, named(run("", "a")), "a call that has none is named as one that has")
		require.NotEqual(t, want, named(run("host", "b")))
		require.NotEqual(t, identity(run("host", "a")), identity(run("git", "a")), "the identity of a call keeps the input")
	})

	t.Run("the operation of a call", func(t *testing.T) {
		// What the collector takes two calls to do alike, where one answers with
		// the result of the other.
		want, _ := run("host", "a").operation()
		require.NotEmpty(t, want)
		got, _ := run("git", "a").operation()
		require.Equal(t, want, got)
		got, _ = run("", "a").operation()
		require.Equal(t, want, got)
		got, _ = run("host", "b").operation()
		require.NotEqual(t, want, got)
	})

	t.Run("a name counts a call without the input as it was before", func(t *testing.T) {
		frame := run("", "a")
		require.Equal(t, identity(frame), named(frame))
	})

	t.Run("the observed key of a call", func(t *testing.T) {
		follow := func(frame *ResultCall) bool { return frame.Field != "exec" }
		replaced := func(frame *ResultCall) string {
			if frame.Field == "observe" {
				return "source"
			}
			return ""
		}
		key := func(kind, path string) digest.Digest {
			observe := field("observe", kind, field("base", kind, nil), str("owner", path), &ResultCallArg{
				Name: "source", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindResultRef, ResultRef: &ResultCallRef{Call: field("source", kind, nil)}},
			})
			got, err := c.ObservedKey(field("exec", kind, field("env", kind, observe, str("path", path))), follow, replaced)
			require.NoError(t, err)
			require.NotEmpty(t, got)
			return got
		}
		want := key("host", "a")
		require.Equal(t, want, key("git", "a"))
		require.Equal(t, want, key("", "a"))
		require.NotEqual(t, want, key("host", "b"))
	})
}

const observedTestType = "ObservedTestDirectory"

// What a call's work read of the observed directories among its inputs is what
// the records of the results it was handed say. Its own result depends on none
// of them, so it keeps that for a caller whose work is handed only it.
func TestCacheObservedReadsCollected(t *testing.T) {
	ObservedType(observedTestType)
	ObservedRun("String", "observedTestExec", nil)
	ObservedRun("String", "observedTestUnrecorded", nil)
	ObservedRun("String", "observedTestPending", func(AnyResult) bool { return true })
	path := filepath.Join(t.TempDir(), "cache.db")
	ctx, c, srv := persistedListTestCache(t, path)

	// session is the work of one engine's session over c.
	var session context.Context
	get := func(ctx context.Context, frame *ResultCall, resolve func(context.Context) error) (AnyResult, error) {
		return c.GetOrInitCall(ctx, "session", srv, &CallRequest{ResultCall: frame, IsPersistable: true}, func(ctx context.Context) (AnyResult, error) {
			if resolve != nil {
				if err := resolve(ctx); err != nil {
					return nil, err
				}
			}
			return NewResultForCall(String(frame.Field), frame)
		})
	}
	frameOn := func(field string, receiver AnyResult) *ResultCall {
		frame := &ResultCall{Kind: ResultCallKindField, Field: field, Type: NewResultCallType(String("").Type())}
		if receiver != nil {
			frame.Receiver = &ResultCallRef{ResultID: uint64(receiver.cacheSharedResult().id)}
		}
		return frame
	}
	sourceFrame := frameOn("source", nil)
	sourceFrame.Type = &ResultCallType{NamedType: observedTestType, NonNull: true}

	var source, exec AnyResult
	var sources []digest.Digest
	start := func() {
		session = currentEntryTestSession(ctx, c, "session")
		var err error
		source, err = get(session, sourceFrame.clone(), nil)
		require.NoError(t, err)
		sources, err = c.ObservedInputs(session, frameOn("function", source))
		require.NoError(t, err)
		require.Len(t, sources, 1)
	}
	start()
	read := []ObservedReads{{Source: sources[0], Complete: true, Looked: []string{"a"}}}
	exec, err := get(session, frameOn("observedTestExec", source), func(ctx context.Context) error {
		SetObservedRecord(ctx, &ObservedRecord{Reads: read})
		return nil
	})
	require.NoError(t, err)

	// function runs the call named field over the source as a module function
	// does, doing work, and returns what was read.
	function := func(field string, work func(context.Context) error) []ObservedReads {
		res, err := get(session, frameOn(field, source), func(ctx context.Context) error {
			collector := NewObservedCollector(ctx, nil)
			if err := work(WithObservedCollector(ctx, collector)); err != nil {
				return err
			}
			reads, unknown, err := c.CollectObservedReads(ctx, collector, sources)
			if err != nil {
				return err
			}
			AddObservedReads(ctx, reads)
			if unknown {
				MarkReadsUnknown(ctx)
			}
			return nil
		})
		require.NoError(t, err)
		record := c.ObservedRecordOf(session, res)
		require.NotNil(t, record)
		return record.Also
	}

	require.Equal(t, read, function("inner", func(ctx context.Context) error {
		_, err := get(ctx, frameOn("observedTestExec", source), nil)
		return err
	}))
	callInner := func(ctx context.Context) error {
		_, err := get(ctx, frameOn("inner", source), func(context.Context) error {
			return errors.New("the inner function ran again")
		})
		return err
	}
	require.Equal(t, read, function("outer", callInner))

	require.Equal(t, []ObservedReads{{Source: sources[0], Complete: true}}, function("reads nothing", func(context.Context) error {
		return nil
	}))
	// A run that left no record, as of a value from the remote cache, may have
	// read anything.
	require.Equal(t, []ObservedReads{{Source: sources[0]}}, function("takes an unrecorded run", func(ctx context.Context) error {
		other := frameOn("observedTestUnrecorded", source)
		other.Args = []*ResultCallArg{{Name: "other", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindBool, BoolValue: true}}}
		_, err := get(ctx, other, nil)
		return err
	}))
	// A part of a value, a field of it or an item of a list, is made by no run
	// of its own.
	for name, part := range map[string]func(*ResultCall){
		"takes a field": func(frame *ResultCall) { frame.Trivial = true },
		"takes an item": func(frame *ResultCall) { frame.Nth = 1 },
	} {
		require.Equal(t, []ObservedReads{{Source: sources[0], Complete: true}}, function(name, func(ctx context.Context) error {
			frame := frameOn("observedTestUnrecorded", source)
			part(frame)
			_, err := get(ctx, frame, nil)
			return err
		}))
	}
	// In one collection, a run with no record counts only against what it took.
	otherFrame := frameOn("other source", nil)
	otherFrame.Type = sourceFrame.Type
	other, err := get(session, otherFrame, nil)
	require.NoError(t, err)
	otherSources, err := c.ObservedInputs(session, frameOn("function", other))
	require.NoError(t, err)
	both := NewObservedCollector(session, nil)
	mixed := WithObservedCollector(session, both)
	for _, frame := range []*ResultCall{
		frameOn("observedTestExec", source),
		frameOn("observedTestUnrecorded", other),
		frameOn("observedTestPending", other),
	} {
		_, err := get(mixed, frame, nil)
		require.NoError(t, err)
	}
	reads, _, err := c.CollectObservedReads(session, both, []digest.Digest{sources[0], otherSources[0]})
	require.NoError(t, err)
	require.Equal(t, []ObservedReads{read[0], {Source: otherSources[0]}}, reads)
	// A run still to come has read nothing.
	require.Equal(t, []ObservedReads{{Source: sources[0], Complete: true}}, function("takes a run still to come", func(ctx context.Context) error {
		_, err := get(ctx, frameOn("observedTestPending", source), nil)
		return err
	}))
	// A function can return a result that depends on no observed directory, such
	// as one it chose by what it read. What it read stays with that result.
	plain, err := get(session, frameOn("plain", nil), nil)
	require.NoError(t, err)
	chooses := func(ctx context.Context) error {
		_, err := c.GetOrInitCall(ctx, "session", srv, &CallRequest{ResultCall: frameOn("chooses", source), IsPersistable: true}, func(ctx context.Context) (AnyResult, error) {
			collector := NewObservedCollector(ctx, nil)
			if _, err := get(WithObservedCollector(ctx, collector), frameOn("observedTestExec", source), nil); err != nil {
				return nil, err
			}
			reads, _, err := c.CollectObservedReads(ctx, collector, sources)
			if err != nil {
				return nil, err
			}
			AddObservedReads(ctx, reads)
			return plain, nil
		})
		return err
	}
	require.NoError(t, chooses(session))
	require.Equal(t, read, function("takes what chooses returned", func(ctx context.Context) error {
		_, err := get(ctx, frameOn("sync", plain), nil)
		return err
	}))
	// A call can be answered with a result another call made, with no record of
	// what it read itself, as from the remote cache.
	require.Equal(t, []ObservedReads{{Source: sources[0]}}, function("answered without its reads", func(ctx context.Context) error {
		_, err := c.GetOrInitCall(ctx, "session", srv, &CallRequest{ResultCall: frameOn("observedTestUnrecorded", source), IsPersistable: true}, func(context.Context) (AnyResult, error) {
			return plain, nil
		})
		return err
	}))
	// A call that fails may have run an exec whose reads no record holds, and
	// the work may carry on after it.
	require.Equal(t, []ObservedReads{{Source: sources[0]}}, function("rescues", func(ctx context.Context) error {
		_, err := get(ctx, frameOn("sync", exec), func(context.Context) error {
			return errors.New("exit code 1")
		})
		require.Error(t, err)
		return nil
	}))

	// A function given only a name of what to read has what the records it was
	// answered with say, though it was handed no observed directory.
	answered, err := get(session, frameOn("reads by a name", nil), func(ctx context.Context) error {
		AddObservedReads(ctx, read)
		return nil
	})
	require.NoError(t, err)
	require.NotNil(t, answered)
	collector := NewObservedCollector(session, nil)
	_, err = get(WithObservedCollector(session, collector), frameOn("reads by a name", nil), nil)
	require.NoError(t, err)
	handed, unknown, err := c.HandedObservedReads(session, collector, nil)
	require.NoError(t, err)
	require.False(t, unknown)
	require.Equal(t, []ObservedReads{{Source: sources[0], Complete: true, ByID: true, Looked: []string{"a"}}}, handed)

	// A result whose reads are unknown, as one a service told what it holds,
	// makes them so for all that takes it, though it names no directory.
	_, err = get(session, frameOn("asks a service", nil), func(ctx context.Context) error {
		MarkReadsUnknown(ctx)
		return nil
	})
	require.NoError(t, err)
	asked := func(ctx context.Context) error {
		_, err := get(ctx, frameOn("asks a service", nil), nil)
		return err
	}
	require.Equal(t, []ObservedReads{{Source: sources[0]}}, function("takes what asked", asked))
	collector = NewObservedCollector(session, nil)
	require.NoError(t, asked(WithObservedCollector(session, collector)))
	handed, unknown, err = c.HandedObservedReads(session, collector, nil)
	require.NoError(t, err)
	require.True(t, unknown)
	require.Empty(t, handed)

	// Both outlive the engine.
	require.NoError(t, c.ReleaseSession(session, "session"))
	require.NoError(t, c.WaitSessionRelease(session, "session"))
	require.NoError(t, c.Close(ctx))
	ctx, c, srv = persistedListTestCache(t, path)
	start()
	require.Equal(t, read, function("after a restart", callInner))
	require.Equal(t, []ObservedReads{{Source: sources[0]}}, function("takes what asked, after a restart", asked))
	require.Equal(t, []ObservedReads{{Source: sources[0]}}, function("takes what took it", func(ctx context.Context) error {
		_, err := get(ctx, frameOn("takes what asked", source), nil)
		return err
	}))
}

// A result that many calls are answered with, such as an empty directory,
// names only so many of them.
func TestCacheObservedCallsBounded(t *testing.T) {
	ctx, c, srv := persistedListTestCache(t, filepath.Join(t.TempDir(), "cache.db"))
	session := currentEntryTestSession(ctx, c, "session")
	frame := &ResultCall{Kind: ResultCallKindField, Field: "shared", Type: NewResultCallType(String("").Type())}
	res, err := c.GetOrInitCall(session, "session", srv, &CallRequest{ResultCall: frame}, func(context.Context) (AnyResult, error) {
		return NewResultForCall(String("shared"), frame)
	})
	require.NoError(t, err)

	// What was read by ID stays: no call is counted for it once forgotten.
	byID := ObservedReads{Source: "by ID", Complete: true, ByID: true}
	c.egraphMu.Lock()
	c.setObservedLocked(res.cacheSharedResult(), nil, []ObservedReads{byID}, nil, true, false, nil, false)
	c.egraphMu.Unlock()
	var named []digest.Digest
	var read []ObservedReads
	for i := range maxObservedCalls + 1 {
		call := digest.FromString(strconv.Itoa(i))
		named, read = []digest.Digest{call}, []ObservedReads{{Source: call, Complete: true}}
		c.egraphMu.Lock()
		c.setObservedLocked(res.cacheSharedResult(), nil, read, named, false, false, nil, false)
		c.egraphMu.Unlock()
	}
	record := c.ObservedRecordOf(session, res)
	require.Equal(t, named, record.Of)
	require.ElementsMatch(t, append(read, byID), record.Also)
	require.True(t, record.ReadsUnknown)
}

// A value the cache drops takes the reads of its run with it, so the record no
// longer covers that call, though the entry stays for what else returned it. A
// check that takes an earlier run's pass has its reads there and nowhere else.
// What was read by ID, and that reads are unknown, stay with the entry.
func TestCacheObservedDroppedRunNotCovered(t *testing.T) {
	ObservedType(observedTestType)
	ctx, c, srv := persistedListTestCache(t, filepath.Join(t.TempDir(), "cache.db"))
	session := currentEntryTestSession(ctx, c, "session")
	get := func(frame *ResultCall, record *ObservedRecord) AnyResult {
		res, err := c.GetOrInitCall(session, "session", srv, &CallRequest{ResultCall: frame, IsPersistable: true}, func(ctx context.Context) (AnyResult, error) {
			if record != nil {
				SetObservedRecord(ctx, record)
			}
			return NewResultForCall(String(frame.Field), frame)
		})
		require.NoError(t, err)
		return res
	}
	field := func(name string) *ResultCall {
		return &ResultCall{Kind: ResultCallKindField, Field: name, Type: NewResultCallType(String("").Type())}
	}
	ref := func(res AnyResult) *ResultCallRef {
		return &ResultCallRef{ResultID: uint64(res.cacheSharedResult().id)}
	}
	sourceFrame := field("source")
	sourceFrame.Type = &ResultCallType{NamedType: observedTestType, NonNull: true}
	pass := field("pass")
	pass.Receiver = ref(get(sourceFrame, nil))
	pass.Module = &ResultCallModule{Name: "checks", ResultRef: ref(get(field("module"), nil))}
	byID := []ObservedReads{{Source: "by ID", Complete: true, ByID: true}}
	res := get(pass.clone(), &ObservedRecord{Reads: []ObservedReads{{Source: "source", Complete: true}}, Also: byID, ReadsUnknown: true})
	run, _, err := c.observedRun(session, pass)
	require.NoError(t, err)
	require.True(t, c.ObservedRecordOf(session, res).covers(run))

	c.egraphMu.Lock()
	c.dropObservedRunLocked(res.cacheSharedResult())
	c.egraphMu.Unlock()
	record := c.ObservedRecordOf(session, res)
	require.False(t, record.covers(run))
	require.Equal(t, byID, record.Also)
	require.True(t, record.ReadsUnknown)
}

// A collector its owner released holds nothing, and what reaches it still
// reaches the one above.
func TestCacheObservedCollectorRelease(t *testing.T) {
	outer := &ObservedCollector{}
	inner := &ObservedCollector{parent: outer}
	inner.hand(&sharedResult{id: 1})
	inner.readAll([]sharedResultID{2})
	inner.Release()
	inner.hand(&sharedResult{id: 3})
	require.Equal(t, observedWork{}, inner.collected())
	work := outer.collected()
	require.ElementsMatch(t, []sharedResultID{1, 3}, work.handed)
	require.Equal(t, []sharedResultID{2}, work.failed)
}

// The walk of a work keeps only the results it holds that it was asked about.
func TestAmong(t *testing.T) {
	require.Empty(t, among(nil, []sharedResultID{1}))
	require.Empty(t, among([]sharedResultID{1}, nil))
	require.Equal(t, []sharedResultID{5, 2, 5}, among([]sharedResultID{5, 9, 2, 5, 7}, []sharedResultID{2, 3, 5}),
		"those of subset in ids stay in subset's order, as many times as subset has them")
	require.Empty(t, among([]sharedResultID{4, 6}, []sharedResultID{1, 2, 3}))
}

// BenchmarkAmong keeps the held results of a work that it was asked about, as
// its walk does under the egraph lock: half of the results held are among those
// asked about. The time grows with the two lengths together. Looking each held
// result up in the list asked about, as the walk once did, takes the product:
// seconds at 200,000.
func BenchmarkAmong(b *testing.B) {
	for _, n := range []int{2_000, 200_000} {
		b.Run("results="+strconv.Itoa(n), func(b *testing.B) {
			ids := make([]sharedResultID, n)
			held := make([]sharedResultID, n)
			for i := range ids {
				ids[i] = sharedResultID(i)
				held[i] = sharedResultID(i + n/2)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if found := among(held, ids); len(found) != n/2 {
					b.Fatalf("found %d, want %d", len(found), n/2)
				}
			}
		})
	}
}

const observedTestFileType = "ObservedTestFile"

// observedTestFile holds the result it was taken from through an edge that is
// not part of its value, as a File that Directory.file returns holds its
// directory.
type observedTestFile struct{ from AnyResult }

func (*observedTestFile) Type() *ast.Type {
	return &ast.Type{NamedType: observedTestFileType, NonNull: true}
}

func (f *observedTestFile) AttachDependencyResultsKinds(_ context.Context, _ AnyResult, attach func(AnyResult) (AnyResult, error)) ([]DependencyResult, error) {
	from, err := attach(f.from)
	if err != nil {
		return nil, err
	}
	f.from = from
	return []DependencyResult{{Result: from}}, nil
}

// The cache answers a call with the result of an equal one made from other
// results. The work it answers read what its own calls took, and nothing of what
// made the other's.
func TestCacheObservedBorrowedResult(t *testing.T) {
	ObservedType(observedTestType)
	ObservedRun("String", "observedTestExec", nil)
	reads := func(source digest.Digest, looked ...string) ObservedReads {
		return ObservedReads{Source: source, Complete: true, Looked: looked}
	}
	for name, other := range map[string]func(source digest.Digest) ObservedReads{
		"another's failed run": func(source digest.Digest) ObservedReads { return ObservedReads{Source: source} },
		"another's passed run": func(source digest.Digest) ObservedReads { return reads(source, "a") },
	} {
		t.Run(name, func(t *testing.T) {
			w := newObservedTestWork(t)
			source, sources := w.source("source")

			// Another's work makes an empty file, and takes its contents.
			execA := w.exec(w.session, source, "a", other(sources))
			contentsA := w.contents(w.session, w.emptyFile(w.session, execA))

			collector := NewObservedCollector(w.session, nil)
			work := WithObservedCollector(w.session, collector)
			execB := w.exec(work, source, "b", reads(sources, "b"))
			contentsB := w.contents(work, w.emptyFile(work, execB))
			require.Equal(t, contentsA.cacheSharedResult().id, contentsB.cacheSharedResult().id,
				"the work was not answered with the other's contents")

			got, unknown, err := w.cache.CollectObservedReads(w.session, collector, []digest.Digest{sources})
			require.NoError(t, err)
			require.False(t, unknown)
			require.Equal(t, []ObservedReads{reads(sources, "b")}, got)
		})
	}

	// What the work was given came with its history, which a borrow of a part of
	// that history does not take away.
	t.Run("given", func(t *testing.T) {
		w := newObservedTestWork(t)
		source, sources := w.source("source")
		execA := w.exec(w.session, source, "a", reads(sources, "a"))
		contentsA := w.contents(w.session, w.emptyFile(w.session, execA))
		uses := observedTestFrame("uses", "String", contentsA)
		given := w.get(w.session, uses, func(context.Context) (AnyResult, error) {
			return NewResultForCall(String("uses"), uses)
		})

		collector := NewObservedCollector(w.session, observedTestFrame("check", "String", given))
		work := WithObservedCollector(w.session, collector)
		w.get(work, observedTestFrame("uses", "String", contentsA), func(context.Context) (AnyResult, error) {
			return nil, errors.New("made what the work was given again")
		})
		execB := w.exec(work, source, "b", reads(sources, "b"))
		contentsB := w.contents(work, w.emptyFile(work, execB))
		require.Equal(t, contentsA.cacheSharedResult().id, contentsB.cacheSharedResult().id)

		got, _, err := w.cache.CollectObservedReads(w.session, collector, []digest.Digest{sources})
		require.NoError(t, err)
		require.Equal(t, []ObservedReads{reads(sources, "a", "b")}, got)
	})

	// What the work gets by the handle of a result, with no call of its own that
	// made it, as a client in an exec does, came with its own history as well.
	t.Run("loaded by its handle", func(t *testing.T) {
		w := newObservedTestWork(t)
		source, sources := w.source("source")
		execA := w.exec(w.session, source, "a", reads(sources, "a"))
		contentsA := w.contents(w.session, w.emptyFile(w.session, execA))
		uses := observedTestFrame("uses", "String", contentsA)
		wrapper := w.get(w.session, uses, func(context.Context) (AnyResult, error) {
			return NewResultForCall(String("uses"), uses)
		})

		collector := NewObservedCollector(w.session, nil)
		work := WithObservedCollector(w.session, collector)
		loaded, err := w.cache.LoadResultByResultID(work, "session", w.srv, uint64(wrapper.cacheSharedResult().id))
		require.NoError(t, err)
		require.Equal(t, wrapper.cacheSharedResult().id, loaded.cacheSharedResult().id)
		execB := w.exec(work, source, "b", reads(sources, "b"))
		contentsB := w.contents(work, w.emptyFile(work, execB))
		require.Equal(t, contentsA.cacheSharedResult().id, contentsB.cacheSharedResult().id)

		got, _, err := w.cache.CollectObservedReads(w.session, collector, []digest.Digest{sources})
		require.NoError(t, err)
		require.Equal(t, []ObservedReads{reads(sources, "a", "b")}, got)
	})

	// A result that the work got by its handle and that one of its calls also
	// answered with came both ways: knowing that a call returned it does not
	// say that every way the work got it was that call. Which came first does
	// not matter.
	for _, handleFirst := range []bool{true, false} {
		name := "loaded by its handle after a call returns it"
		if handleFirst {
			name = "loaded by its handle before a call returns it"
		}
		t.Run(name, func(t *testing.T) {
			w := newObservedTestWork(t)
			source, sources := w.source("source")
			execA := w.exec(w.session, source, "a", reads(sources, "a"))
			contentsA := w.contents(w.session, w.emptyFile(w.session, execA))
			uses := observedTestFrame("uses", "String", contentsA)
			wrapper := w.get(w.session, uses, func(context.Context) (AnyResult, error) {
				return NewResultForCall(String("uses"), uses)
			})
			wrapperID := wrapper.cacheSharedResult().id

			collector := NewObservedCollector(w.session, nil)
			work := WithObservedCollector(w.session, collector)
			load := func() {
				loaded, err := w.cache.LoadResultByResultID(work, "session", w.srv, uint64(wrapperID))
				require.NoError(t, err)
				require.Equal(t, wrapperID, loaded.cacheSharedResult().id)
			}
			call := func() {
				execB := w.exec(work, source, "b", reads(sources, "b"))
				contentsB := w.contents(work, w.emptyFile(work, execB))
				require.Equal(t, contentsA.cacheSharedResult().id, contentsB.cacheSharedResult().id)
				usesB := observedTestFrame("uses", "String", contentsB)
				returned := w.get(work, usesB, func(context.Context) (AnyResult, error) {
					return nil, fmt.Errorf("the call is cached")
				})
				require.Equal(t, wrapperID, returned.cacheSharedResult().id)
			}
			if handleFirst {
				load()
				call()
			} else {
				call()
				load()
			}

			got, _, err := w.cache.CollectObservedReads(w.session, collector, []digest.Digest{sources})
			require.NoError(t, err)
			require.Equal(t, []ObservedReads{reads(sources, "a", "b")}, got)
		})
	}

	// A client in an exec that is answered with a result another made from an
	// observed directory, and took nothing of one itself, has read none: the exec
	// that it is in keeps its identity, with no directory it names.
	t.Run("borrowed from an observed directory", func(t *testing.T) {
		w := newObservedTestWork(t)
		source, sources := w.source("source")
		execA := w.exec(w.session, source, "a", reads(sources, "a"))
		contentsA := w.contents(w.session, w.emptyFile(w.session, execA))

		collector := NewObservedCollector(w.session, nil)
		work := WithObservedCollector(w.session, collector)
		plain := observedTestFrame("plain", "String", nil)
		ordinary := w.get(work, plain, func(context.Context) (AnyResult, error) {
			return NewResultForCall(String("plain"), plain)
		})
		contents := w.contents(work, w.emptyFile(work, ordinary))
		require.Equal(t, contentsA.cacheSharedResult().id, contents.cacheSharedResult().id)

		got, unknown, err := w.cache.HandedObservedReads(w.session, collector, nil)
		require.NoError(t, err)
		require.False(t, unknown)
		require.Empty(t, got)
	})

	// An exec or a function answered with another's run never ran for this work,
	// and its record does not name this call: all of what the call took may have
	// been read.
	t.Run("another's run answers", func(t *testing.T) {
		w := newObservedTestWork(t)
		source, sources := w.source("source")
		otherSource, otherSources := w.source("other")
		execA := w.exec(w.session, source, "a", reads(sources, "a"))

		collector := NewObservedCollector(w.session, nil)
		answered := w.get(WithObservedCollector(w.session, collector), w.execFrame(otherSource, "a"), func(context.Context) (AnyResult, error) {
			return execA, nil
		})
		require.Equal(t, execA.cacheSharedResult().id, answered.cacheSharedResult().id)

		got, _, err := w.cache.CollectObservedReads(w.session, collector, []digest.Digest{sources, otherSources})
		require.NoError(t, err)
		require.Equal(t, []ObservedReads{reads(sources, "a"), {Source: otherSources}}, got)
	})
}

// observedTestWork makes the calls of one session.
type observedTestWork struct {
	t       *testing.T
	cache   *Cache
	srv     *Server
	session context.Context
}

func newObservedTestWork(t *testing.T) observedTestWork {
	ctx := cacheTestContext(t.Context())
	c, err := NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	srv := newDagqlServerForTest(t, &persistCodecRoot{})
	return observedTestWork{t: t, cache: c, srv: srv, session: currentEntryTestSession(ctx, c, "session")}
}

func (w observedTestWork) get(ctx context.Context, frame *ResultCall, resolve func(context.Context) (AnyResult, error)) AnyResult {
	w.t.Helper()
	res, err := w.cache.GetOrInitCall(ctx, "session", noopTypeResolver{}, &CallRequest{ResultCall: frame}, resolve)
	require.NoError(w.t, err)
	return res
}

func observedTestFrame(field, typeName string, receiver AnyResult) *ResultCall {
	frame := &ResultCall{Kind: ResultCallKindField, Field: field, Type: &ResultCallType{NamedType: typeName, NonNull: true}}
	if receiver != nil {
		frame.Receiver = &ResultCallRef{ResultID: uint64(receiver.cacheSharedResult().id)}
	}
	return frame
}

// source returns an observed directory and its content digest.
func (w observedTestWork) source(name string) (AnyResult, digest.Digest) {
	w.t.Helper()
	frame := observedTestFrame(name, observedTestType, nil)
	res := w.get(w.session, frame, func(context.Context) (AnyResult, error) {
		return NewResultForCall(String(name), frame)
	})
	sources, err := w.cache.ObservedInputs(w.session, observedTestFrame("function", "String", res))
	require.NoError(w.t, err)
	require.Len(w.t, sources, 1)
	return res, sources[0]
}

func (w observedTestWork) execFrame(source AnyResult, pkg string) *ResultCall {
	frame := observedTestFrame("observedTestExec", "String", source)
	frame.Args = []*ResultCallArg{{Name: "pkg", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: pkg}}}
	return frame
}

// exec runs the package's tests over source, which read read of it.
func (w observedTestWork) exec(ctx context.Context, source AnyResult, pkg string, read ObservedReads) AnyResult {
	w.t.Helper()
	frame := w.execFrame(source, pkg)
	return w.get(ctx, frame, func(ctx context.Context) (AnyResult, error) {
		SetObservedRecord(ctx, &ObservedRecord{Reads: []ObservedReads{read}})
		return NewResultForCall(String(pkg), frame)
	})
}

// emptyFile takes a file of from whose content any other empty one has too.
func (w observedTestWork) emptyFile(ctx context.Context, from AnyResult) AnyResult {
	w.t.Helper()
	frame := observedTestFrame("file", observedTestFileType, from)
	return w.get(ctx, frame, func(ctx context.Context) (AnyResult, error) {
		res, err := NewResultForCall(&observedTestFile{from: from}, frame)
		if err != nil {
			return nil, err
		}
		return res.WithContentDigest(ctx, digest.FromString("empty file"))
	})
}

func (w observedTestWork) contents(ctx context.Context, file AnyResult) AnyResult {
	w.t.Helper()
	frame := observedTestFrame("contents", "String", file)
	return w.get(ctx, frame, func(context.Context) (AnyResult, error) {
		return NewResultForCall(String(""), frame)
	})
}
