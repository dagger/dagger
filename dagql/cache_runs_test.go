package dagql

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/go-set/v3"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql/call"
)

// Two loads of a module are two runs of one call that carry one
// implementation digest, which only finds them. Each holds its own value:
// what is read from one is its own, a function of one finds the stored result
// of the same function of the other, since both run the same code, and all of
// it holds after a restart.
func TestCacheRunsSharingALookupOnlyDigestStayApart(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "cache.db")
	ctx, c, srv := persistedListTestCache(t, path)
	implementation := digest.FromString("cache-runs-implementation")
	handle := cacheTestVolatileSessionResourceHandle("CACHE_RUNS")

	type session struct {
		ctx context.Context
		id  string
	}
	open := func(id string) session {
		return session{currentEntryTestSession(ctx, c, id), id}
	}
	bind := func(s session) {
		require.NoError(t, c.BindSessionResource(s.ctx, s.id, s.id+"-client", handle, s.id))
	}
	call1 := func(s session, frame *ResultCall, run func(context.Context) (AnyResult, error)) AnyResult {
		t.Helper()
		res, err := c.GetOrInitCall(s.ctx, s.id, srv, &CallRequest{ResultCall: frame, IsPersistable: true}, run)
		require.NoError(t, err)
		return res
	}
	noRun := func(context.Context) (AnyResult, error) {
		return nil, context.Canceled
	}
	frameOf := func(field string) *ResultCall {
		return &ResultCall{Kind: ResultCallKindField, Field: field, Type: NewResultCallType(String("").Type())}
	}
	// load runs asModule. With guarded, its result requires handle, so that a
	// session without it runs its own.
	load := func(s session, guarded bool) AnyResult {
		t.Helper()
		frame := frameOf("asModule")
		return call1(s, frame, func(ctx context.Context) (AnyResult, error) {
			res, err := NewResultForCall(String("module of "+s.id), frame)
			if err != nil {
				return nil, err
			}
			res, err = res.WithContentDigest(ctx, implementation, call.ExtraDigestLabelLookupOnly)
			if err != nil {
				return nil, err
			}
			if !guarded {
				return res, nil
			}
			return res.WithSessionResourceHandle(ctx, handle)
		})
	}
	// runtime reads a field of a module: it follows from it.
	runtimeFrame := func(mod uint64) *ResultCall {
		frame := frameOf("runtime")
		frame.Receiver = &ResultCallRef{ResultID: mod}
		frame.FollowsFromInputs = true
		return frame
	}
	// fn calls a function of a module.
	fnFrame := func(mod uint64) *ResultCall {
		frame := frameOf("fn")
		frame.Module = &ResultCallModule{Name: "mod", ResultRef: &ResultCallRef{ResultID: mod}}
		return frame
	}
	returning := func(frame *ResultCall, value string) func(context.Context) (AnyResult, error) {
		return func(context.Context) (AnyResult, error) {
			return NewResultForCall(String(value), frame)
		}
	}
	value := func(res AnyResult) string {
		return string(res.Unwrap().(String))
	}

	a, b := open("runs-a"), open("runs-b")
	bind(a)
	first := uint64(load(a, true).cacheSharedResult().id)
	second := uint64(load(b, false).cacheSharedResult().id)
	require.NotEqual(t, first, second, "a session without the handle runs its own")
	bind(b)

	frame := runtimeFrame(first)
	require.Equal(t, "runtime a", value(call1(a, frame, returning(frame, "runtime a"))))
	frame = runtimeFrame(second)
	require.Equal(t, "runtime b", value(call1(b, frame, returning(frame, "runtime b"))),
		"the second module's runtime is its own")

	frame = fnFrame(second)
	require.Equal(t, "from fn", value(call1(b, frame, returning(frame, "from fn"))))
	require.Equal(t, "from fn", value(call1(a, fnFrame(first), noRun)),
		"the same code answers the call through the first module")

	// The service can't tell a digest that only finds from one of equal
	// bytes, so no name of a value read from a module carries it, though the
	// code a call runs is taken by it.
	for _, mod := range []uint64{first, second} {
		miss := namedMiss(t, c, runtimeFrame(mod))
		require.Len(t, miss.Named, 1)
		require.NotContains(t, miss.Named[0].Digests, implementation)
		require.Equal(t, implementation, namedMiss(t, c, fnFrame(mod)).Named[0].Digests[0])

		read := c.readGraphAs(workOther)
		module := c.resultsByID[sharedResultID(mod)]
		read.Unlock()
		require.Empty(t, c.lazySpanCacheState(ctx, module, module.loadResultCall()).contentDigest)
	}

	require.NoError(t, c.ReleaseSession(a.ctx, a.id))
	require.NoError(t, c.ReleaseSession(b.ctx, b.id))
	require.NoError(t, c.Close(ctx))
	ctx, c, srv = persistedListTestCache(t, path)
	a = open("runs-c")
	bind(a)

	require.Equal(t, "runtime a", value(call1(a, runtimeFrame(first), noRun)))
	require.Equal(t, "runtime b", value(call1(a, runtimeFrame(second), noRun)))
	require.Equal(t, "from fn", value(call1(a, fnFrame(first), noRun)))
	// The digest that only finds the modules still finds one.
	frame = frameOf("asModuleElsewhere")
	frame.ExtraDigests = []call.ExtraDigest{
		{Label: call.ExtraDigestLabelContent, Digest: implementation},
		{Label: call.ExtraDigestLabelLookupOnly, Digest: implementation},
	}
	require.Contains(t, value(call1(a, frame, noRun)), "module of runs-")
	require.NoError(t, c.ReleaseSession(a.ctx, a.id))
}

// Two declarations can share a digest that only finds them and hold different
// things. No digest of a value that holds one names it by that digest, however
// deep, neither supplies a part of the other, and a hit that only that digest
// reaches teaches nothing of the call it answers.
func TestCacheDeclarationsSharingALookupOnlyDigest(t *testing.T) {
	t.Parallel()

	ctx := cacheTestContext(t.Context())
	c, err := NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.CloseDiscardingPersistence()) })
	srv := newDagqlServerForTest(t, &persistCodecRoot{})
	ctx = currentEntryTestSession(ctx, c, "declaring")
	declaration := digest.FromString("cache-runs-declaration")
	foundBy := []call.ExtraDigest{
		{Label: call.ExtraDigestLabelContent, Digest: declaration},
		{Label: call.ExtraDigestLabelLookupOnly, Digest: declaration},
	}
	call1 := func(frame *ResultCall, value string, content digest.Digest) AnyResult {
		t.Helper()
		res, err := c.GetOrInitCall(ctx, "declaring", srv, &CallRequest{ResultCall: frame}, func(ctx context.Context) (AnyResult, error) {
			res, err := NewResultForCall(String(value), frame)
			if err != nil || content == "" {
				return res, err
			}
			return res.WithContentDigest(ctx, content, call.ExtraDigestLabelLookupOnly)
		})
		require.NoError(t, err)
		return res
	}
	// frameOf is a call of a field that follows from its inputs.
	frameOf := func(field string) *ResultCall {
		return &ResultCall{Kind: ResultCallKindField, Field: field, Type: NewResultCallType(String("").Type()), FollowsFromInputs: true}
	}
	declare := func(command string) *ResultCall {
		frame := frameOf("declare")
		frame.Args = []*ResultCallArg{{Name: "command", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: command}}}
		return frame
	}
	over := func(res AnyResult) *ResultCall {
		frame := frameOf("child")
		frame.Receiver = &ResultCallRef{ResultID: uint64(res.cacheSharedResult().id)}
		return frame
	}
	held := func(res AnyResult) digest.Digest {
		t.Helper()
		dig, err := HeldDigest(ctx, res)
		require.NoError(t, err)
		return dig
	}

	first := call1(declare("first"), "first", declaration)
	second := call1(declare("second"), "second", declaration)
	require.NotEqual(t, first.cacheSharedResult().id, second.cacheSharedResult().id)
	require.NotEqual(t, held(first), held(second))
	overFirst := call1(over(first), "child of first", "")
	overSecond := call1(over(second), "child of second", "")
	require.NotEqual(t, held(overFirst), held(overSecond))
	require.NotEqual(t, held(call1(over(overFirst), "below first", "")), held(call1(over(overSecond), "below second", "")))
	// A call that carries its input rather than referring to an entry.
	inline := func(command string) AnyResult {
		t.Helper()
		input := declare(command)
		input.ExtraDigests = slices.Clone(foundBy)
		frame := frameOf("child")
		frame.Receiver = &ResultCallRef{Call: input}
		res, err := NewResultForCall(String(command), frame)
		require.NoError(t, err)
		return res
	}
	require.NotEqual(t, held(inline("first")), held(inline("second")))

	receiver := first.cacheSharedResult()
	lookup, err := c.partLookupFor(receiver)
	require.NoError(t, err)
	c.egraphMu.Lock()
	candidates := c.collectPartCandidatesLocked(receiver, lookup, "declaring")
	c.egraphMu.Unlock()
	require.Len(t, candidates, 1)
	require.Equal(t, receiver.id, candidates[0].row.id)
}

// A hit that only a digest that only finds results reaches answers the call,
// and teaches no identity of it: another session's run of the call is not one
// value with what it was answered with.
func TestCacheLookupOnlyHitTeachesNothing(t *testing.T) {
	t.Parallel()
	t.Run("a call that follows from its inputs", func(t *testing.T) {
		t.Parallel()
		testCacheLookupOnlyHitTeachesNothing(t, true)
	})
	// A session that is answered as it was before (PreferAnswers) is answered
	// by the digest only where it asks by it.
	t.Run("a call that can differ", func(t *testing.T) {
		t.Parallel()
		testCacheLookupOnlyHitTeachesNothing(t, false)
	})
}

func testCacheLookupOnlyHitTeachesNothing(t *testing.T, follows bool) {
	ctx := cacheTestContext(t.Context())
	c, err := NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.CloseDiscardingPersistence()) })
	srv := newDagqlServerForTest(t, &persistCodecRoot{})
	declaration := digest.FromString("cache-runs-declared")
	// declare declares command over no run, found by one digest whatever the
	// command. A request of one that looks it up by that digest carries it.
	declareSaying := func(session, command string, byDeclaration bool) (AnyResult, *CacheDecision) {
		t.Helper()
		frame := &ResultCall{
			Kind: ResultCallKindField, Field: "declare", Type: NewResultCallType(String("").Type()), FollowsFromInputs: follows,
			Args: []*ResultCallArg{{Name: "command", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: command}}},
		}
		if byDeclaration {
			frame.ExtraDigests = []call.ExtraDigest{{Label: call.ExtraDigestLabelLookupOnly, Digest: declaration}}
		}
		sctx := currentEntryTestSession(ctx, c, session)
		c.PreferAnswers(session)
		said := NewCacheDecision()
		res, err := c.GetOrInitCall(sctx, session, srv, &CallRequest{ResultCall: frame, CacheEvidence: said}, func(ctx context.Context) (AnyResult, error) {
			res, err := NewResultForCall(String(command), frame)
			if err != nil {
				return nil, err
			}
			return res.WithContentDigest(ctx, declaration, call.ExtraDigestLabelLookupOnly)
		})
		require.NoError(t, err)
		return res, said
	}
	declare := func(session, command string, byDeclaration bool) AnyResult {
		t.Helper()
		res, _ := declareSaying(session, command, byDeclaration)
		return res
	}

	first := declare("declaring-a", "first", false)
	// Twice, so that the second finds nothing left to teach either.
	for range 2 {
		found := declare("declaring-a", "second", true)
		require.Equal(t, first.cacheSharedResult().id, found.cacheSharedResult().id, "the digest finds the other declaration")
	}
	again := declare("declaring-a", "second", false)
	require.Equal(t, String("second"), again.Unwrap(), "a request without the digest is not answered by it")
	ran := declare("declaring-b", "second", false)
	require.Equal(t, String("second"), ran.Unwrap(), "the call's own key was taught nothing")
	// A session that the digest answered is answered the same again after
	// another has made the call. A call that follows from its inputs has one
	// value, which the made one is.
	found, said := declareSaying("declaring-a", "third", true)
	require.Equal(t, first.cacheSharedResult().id, found.cacheSharedResult().id)
	require.True(t, said.HitFoundOnly)
	made := declare("declaring-b", "third", false)
	require.Equal(t, String("third"), made.Unwrap())
	kept, said := declareSaying("declaring-a", "third", true)
	if follows {
		require.Equal(t, made.cacheSharedResult().id, kept.cacheSharedResult().id)
		require.False(t, said.HitFoundOnly)
	} else {
		require.Equal(t, first.cacheSharedResult().id, kept.cacheSharedResult().id, "the session's answer")
		require.True(t, said.HitFoundOnly, "only the digest reaches it")
	}
	c.egraphMu.Lock()
	defer c.egraphMu.Unlock()
	require.False(t, c.sharesClassLocked(first.cacheSharedResult().id, ran.cacheSharedResult().id))
}

// A new run that takes an expired entry's place holds another value: the entry
// leaves the classes the value it replaces was in.
func TestCacheReplacingRunLeavesItsClasses(t *testing.T) {
	t.Parallel()

	var now atomic.Int64
	now.Store(1000)
	ctx := cacheTestContext(t.Context())
	c, err := NewCache(ctx, "", nil, nil, WithClock(func() time.Time { return time.Unix(now.Load(), 0) }))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.CloseDiscardingPersistence()) })
	srv := newDagqlServerForTest(t, &persistCodecRoot{})
	publish := func(session, field string, ttl int64, content, value string) *sharedResult {
		t.Helper()
		sctx := currentEntryTestSession(ctx, c, session)
		frame := &ResultCall{Kind: ResultCallKindField, Field: field, Type: NewResultCallType(String("").Type())}
		res, err := c.GetOrInitCall(sctx, session, srv, &CallRequest{ResultCall: frame, IsPersistable: true, TTL: ttl}, func(ctx context.Context) (AnyResult, error) {
			res, err := NewResultForCall(String(value), frame)
			if err != nil {
				return nil, err
			}
			return res.WithContentDigest(ctx, digest.FromString(content))
		})
		require.NoError(t, err)
		return res.cacheSharedResult()
	}
	sameValue := func(a, b *sharedResult) bool {
		c.egraphMu.Lock()
		defer c.egraphMu.Unlock()
		return c.sharesClassLocked(a.id, b.id)
	}

	expiring := publish("replace-a", "expiring", 60, "one value", "first")
	// It expires too, or the call below would be answered with it.
	equal := publish("replace-b", "equal", 60, "one value", "first")
	require.True(t, sameValue(expiring, equal), "one content digest is one value")
	require.NoError(t, c.ReleaseSession(currentEntryTestSession(ctx, c, "replace-a"), "replace-a"))

	now.Add(120)
	again := publish("replace-c", "expiring", 60, "another value", "second")
	require.Equal(t, expiring.id, again.id, "the expired entry took the new value")
	require.False(t, sameValue(again, equal))
}

// A call that can differ and returns another call's entry, as a field that
// passes on what it selected does, gives the entry nothing to name it by, and
// is still found by its own key, after a restart too.
func TestCacheRunReturningAnEntryIsIndexed(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "cache.db")
	ctx, c, srv := persistedListTestCache(t, path)
	made := func(value string) AnyResult {
		t.Helper()
		return persistedListTestResult(t, ctx, c, srv, "made-"+value, String(value))
	}
	// passed calls a step that can differ over over, which answers with entry
	// where it runs.
	passed := func(over, entry AnyResult) AnyResult {
		t.Helper()
		frame := &ResultCall{
			Kind: ResultCallKindField, Field: "passed", Type: NewResultCallType(String("").Type()),
			Receiver: &ResultCallRef{ResultID: uint64(over.cacheSharedResult().id)},
		}
		res, err := c.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: frame, IsPersistable: true}, func(context.Context) (AnyResult, error) {
			if entry == nil {
				return nil, context.Canceled
			}
			return entry, nil
		})
		require.NoError(t, err)
		return res
	}

	x, y, a, b := made("x"), made("y"), made("a"), made("b")
	require.Equal(t, a.cacheSharedResult().id, passed(x, a).cacheSharedResult().id)
	require.Equal(t, b.cacheSharedResult().id, passed(y, b).cacheSharedResult().id)
	// Over equal inputs the two are one term, and each call still has its own
	// answer.
	for _, input := range []AnyResult{x, y} {
		require.NoError(t, c.TeachContentDigest(ctx, input, digest.FromString("equal inputs")))
	}
	check := func() {
		t.Helper()
		for _, call := range []struct{ over, want AnyResult }{{y, b}, {x, a}} {
			got := passed(call.over, nil)
			require.True(t, got.HitCache())
			require.Equal(t, call.want.cacheSharedResult().id, got.cacheSharedResult().id)
		}
	}
	check()
	require.NoError(t, c.ReleaseSession(ctx, "test-session"))
	require.NoError(t, c.Close(ctx))
	ctx, c, srv = persistedListTestCache(t, path)
	check()
	require.NoError(t, c.ReleaseSession(ctx, "test-session"))
}

// A call taught to an entry already saved posts the entry under its K, and the
// next save writes that, though nothing else of the entry changed.
func TestCacheSavesAPostingGainedSinceTheLastSave(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "cache.db")
	ctx, c, srv := persistedListTestCache(t, path)
	made := func(value string) AnyResult {
		t.Helper()
		return persistedListTestResult(t, ctx, c, srv, "made-"+value, String(value))
	}
	// passed is the call of a step that can differ over over.
	passed := func(over AnyResult) *ResultCall {
		return &ResultCall{
			Kind: ResultCallKindField, Field: "passed", Type: NewResultCallType(String("").Type()),
			Receiver: &ResultCallRef{ResultID: uint64(over.cacheSharedResult().id)},
		}
	}

	x, y, a, b := made("x"), made("y"), made("a"), made("b")
	require.NoError(t, c.persistCurrentState(ctx))
	require.NoError(t, c.TeachCallEquivalentToResult(ctx, "test-session", passed(x), a))
	require.NoError(t, c.TeachCallEquivalentToResult(ctx, "test-session", passed(y), b))
	// Over equal inputs the two calls are one term, and only its posting says
	// which entry answers which.
	for _, input := range []AnyResult{x, y} {
		require.NoError(t, c.TeachContentDigest(ctx, input, digest.FromString("equal inputs")))
	}
	require.NoError(t, c.persistCurrentState(ctx))
	require.NoError(t, c.ReleaseSession(ctx, "test-session"))
	require.NoError(t, c.Close(ctx))

	ctx, c, srv = persistedListTestCache(t, path)
	for _, call := range []struct{ over, want AnyResult }{{y, b}, {x, a}} {
		got, err := c.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: passed(call.over), IsPersistable: true}, func(context.Context) (AnyResult, error) {
			return nil, context.Canceled
		})
		require.NoError(t, err)
		require.True(t, got.HitCache())
		require.Equal(t, call.want.cacheSharedResult().id, got.cacheSharedResult().id)
	}
	require.NoError(t, c.ReleaseSession(ctx, "test-session"))
}

// A restart leaves a call its answer, though an older result is equal to it: a
// field that gave the directory of a step which changed nothing still gives that
// one, and not the directory that the step was of. So does the step itself.
func TestCacheRestartLeavesACallItsAnswer(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "cache.db")
	ctx, c, srv := persistedListTestCache(t, path)
	frame := func(field string, of AnyResult) *ResultCall {
		call := &ResultCall{Kind: ResultCallKindField, Field: field, Type: NewResultCallType(String("").Type()), FollowsFromInputs: true}
		if of != nil {
			call.Receiver = &ResultCallRef{ResultID: uint64(of.cacheSharedResult().id)}
		}
		return call
	}
	get := func(field string, of AnyResult, answer func(*ResultCall) (AnyResult, error)) sharedResultID {
		t.Helper()
		call := frame(field, of)
		res, err := c.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: call, IsPersistable: true}, func(context.Context) (AnyResult, error) {
			return answer(call)
		})
		require.NoError(t, err)
		return res.cacheSharedResult().id
	}
	made := func(field string, of AnyResult) (res AnyResult) {
		t.Helper()
		id := get(field, of, func(call *ResultCall) (AnyResult, error) { return NewResultForCall(String(field), call) })
		res, err := c.LoadResultByResultID(ctx, "test-session", srv, uint64(id))
		require.NoError(t, err)
		return res
	}

	dir := made("dir", nil)
	same := made("without", dir)
	require.NoError(t, c.TeachCallEquivalentToResult(ctx, "test-session", frame("without", dir), dir))
	changeset := made("changeset", same)
	sameID := same.cacheSharedResult().id
	require.NotEqual(t, dir.cacheSharedResult().id, sameID)
	require.Equal(t, sameID, get("before", changeset, func(*ResultCall) (AnyResult, error) { return same, nil }))
	require.NoError(t, c.ReleaseSession(ctx, "test-session"))
	require.NoError(t, c.Close(ctx))

	ctx, c, srv = persistedListTestCache(t, path)
	saved := func(*ResultCall) (AnyResult, error) { return nil, context.Canceled }
	require.Equal(t, sameID, get("before", changeset, saved))
	require.Equal(t, sameID, get("without", dir, saved))
	require.NoError(t, c.ReleaseSession(ctx, "test-session"))
}

// A restart derives the recipe of an entry that its recipe's index doesn't
// name, so that a load by ID can compare the entry's V: it stands in for the
// current entry of its V, before an entry of another V in its class.
func TestCacheRestartedUnindexedEntryStandsInByItsValue(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "cache.db")
	ctx, c, srv := persistedListTestCache(t, path)
	handle := cacheTestVolatileSessionResourceHandle("UNINDEXED_STAND_IN")
	content := digest.FromString("one value")
	publish := func(session, field string, content digest.Digest) AnyResult {
		t.Helper()
		frame := &ResultCall{Kind: ResultCallKindField, Field: field, Type: NewResultCallType(String("").Type()), FollowsFromInputs: true}
		res, err := c.GetOrInitCall(currentEntryTestSession(ctx, c, session), session, srv, &CallRequest{ResultCall: frame, IsPersistable: true}, func(ctx context.Context) (AnyResult, error) {
			res, err := NewResultForCall(String("value"), frame)
			if err != nil || content == "" {
				return res, err
			}
			return res.WithContentDigest(ctx, content)
		})
		require.NoError(t, err)
		return res
	}

	// The older entry, of another recipe, is found to be equal only later.
	older := publish("older", "stand-in-other", "")
	guarded := currentEntryTestSession(ctx, c, "guarded")
	require.NoError(t, c.BindSessionResource(guarded, "guarded", "guarded-client", handle, "a"))
	current := publish("guarded", "stand-in-value", content)
	currentEntryTestRequireHandle(t, guarded, c, srv, "guarded", current, handle)
	beside := publish("unguarded", "stand-in-value", content)
	require.NoError(t, c.TeachContentDigest(currentEntryTestSession(ctx, c, "older"), older, content))
	olderID, currentID, besideID := older.cacheSharedResult().id, current.cacheSharedResult().id, beside.cacheSharedResult().id
	require.Less(t, olderID, besideID)
	require.NotEqual(t, currentID, besideID)

	for _, session := range []string{"older", "guarded", "unguarded"} {
		require.NoError(t, c.ReleaseSession(currentEntryTestSession(ctx, c, session), session))
	}
	require.NoError(t, c.Close(ctx))
	ctx, c, _ = persistedListTestCache(t, path)

	// The load is by number, with nothing having derived the recipe of the
	// entry beside the current one.
	loader := currentEntryTestSession(ctx, c, "loader")
	ref, err := c.resultCallRefByResultID(loader, "loader", uint64(currentID))
	require.NoError(t, err)
	require.Equal(t, besideID, sharedResultID(ref.ResultID))
	require.NoError(t, c.ReleaseSession(loader, "loader"))
}

// requireSessionResource makes the entry res holds require handle, as a
// dependency that carries it would.
func requireSessionResource(c *Cache, res any, handle SessionResourceHandle) {
	var shared *sharedResult
	switch res := res.(type) {
	case *sharedResult:
		shared = res
	case AnyResult:
		shared = res.cacheSharedResult()
	}
	c.egraphMu.Lock()
	defer c.egraphMu.Unlock()
	required := set.NewTreeSet(compareSessionResourceHandles)
	required.Insert(handle)
	shared.requiredSessionResources = required
	shared.requiredSessionResourcesGen.Add(1)
}

// An ID names its entry: a load gets that one, so a call over it is named by
// its value, though another entry of its class was published first. A call
// that can differ, made again over the other's name, would be answered by
// another run. Where the named entry can't be served, one of its V stands in,
// and one of its class only where the call would otherwise fail.
func TestCacheIDLoadKeepsTheNamedEntry(t *testing.T) {
	t.Parallel()

	ctx := cacheTestContext(t.Context())
	c, err := NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.CloseDiscardingPersistence()) })
	srv := newDagqlServerForTest(t, &persistCodecRoot{})
	ctx = currentEntryTestSession(ctx, c, "naming")
	publish := func(field, content string) *sharedResult {
		t.Helper()
		frame := &ResultCall{Kind: ResultCallKindField, Field: field, Type: NewResultCallType(String("").Type()), FollowsFromInputs: true}
		res, err := c.GetOrInitCall(ctx, "naming", srv, &CallRequest{ResultCall: frame}, func(ctx context.Context) (AnyResult, error) {
			res, err := NewResultForCall(String("value"), frame)
			if err != nil || content == "" {
				return res, err
			}
			return res.WithContentDigest(ctx, digest.FromString(content))
		})
		require.NoError(t, err)
		return res.cacheSharedResult()
	}
	load := func(res *sharedResult) sharedResultID {
		t.Helper()
		ref, err := c.resultCallRefByResultID(ctx, "naming", uint64(res.id))
		require.NoError(t, err)
		return sharedResultID(ref.ResultID)
	}
	expire := func(res *sharedResult) {
		c.egraphMu.Lock()
		defer c.egraphMu.Unlock()
		res.expiresAtUnix = c.clockNow().Unix() - 1
	}
	oneClass := func(a, b *sharedResult) bool {
		c.egraphMu.Lock()
		defer c.egraphMu.Unlock()
		return c.sharesClassLocked(a.id, b.id)
	}

	first, second := publish("first", "one value"), publish("second", "one value")
	require.True(t, oneClass(first, second), "one content digest is one value")
	require.Equal(t, second.id, load(second))

	requireSessionResource(c, second, "a resource the session lacks")
	require.Equal(t, first.id, load(second), "an equal value is better than a failed call")

	lone := publish("lone", "")
	expire(lone)
	require.Equal(t, lone.id, load(lone), "no entry has its V: the ID still names it")
	again := publish("lone", "")
	require.NotEqual(t, lone.id, again.id)
	require.Equal(t, again.id, load(lone), "an entry of its V stands in for an expired one")
}

// A call that follows from its inputs can return a step that can differ, and
// once that run can't answer, another run of it. Neither its digest nor its
// term joins the two runs' classes, and it is still answered.
func TestACallThatFollowsJoinsNoRunsItReturns(t *testing.T) {
	t.Parallel()
	w := newAdoptTest(t, "")
	frame := &ResultCall{Kind: ResultCallKindField, Field: "wrap", Type: NewResultCallType((&adoptTestValue{}).Type()), FollowsFromInputs: true}
	wrap := func() AnyResult {
		t.Helper()
		res, err := w.c.GetOrInitCall(w.ctx, "test-session", w.srv,
			&CallRequest{ResultCall: frame.clone(), IsPersistable: true},
			func(ctx context.Context) (AnyResult, error) {
				return w.srv.Root().Select(ctx, w.srv, Selector{Field: "x"})
			})
		require.NoError(t, err)
		return res
	}
	first := wrap()
	require.Equal(t, w.id(w.sel(nil, "x")), w.id(first))
	require.Equal(t, w.id(first), w.id(wrap()), "the call hits")
	landingTestExpire(w.c, w.id(first))
	second := wrap()
	require.NotEqual(t, w.id(first), w.id(second))
	require.Equal(t, w.id(second), w.id(wrap()), "the call hits")
	require.False(t, landingTestInClass(w.c, w.id(first), w.id(second)))
	require.False(t, landingTestInClass(w.c, w.id(second), w.id(first)))
}

// Calls that hit one merged entry at once: one decodes its record, while the
// others ask whether its step can differ, which the race detector watches.
func TestConcurrentHitsOfAMergedEntryThatFollows(t *testing.T) {
	t.Parallel()
	ctx, source, srv := transferTestCache(t)
	const entries = 32
	field := func(i int) string { return fmt.Sprint("constant", i) }
	roots := make([]AnyResult, entries)
	for i := range roots {
		roots[i] = persistedListTestResult(t, ctx, source, srv, field(i), &transferTestValue{Text: "value"})
	}
	bundle := exportTestBundle(t, ctx, source, roots...)
	ctx, engine, srv := transferTestCache(t)
	_, err := engine.MergeValues(ctx, CloudCacheID, bundle)
	require.NoError(t, err)
	for i := range entries {
		var hits sync.WaitGroup
		for range 8 {
			hits.Go(func() {
				frame := &ResultCall{Kind: ResultCallKindField, Field: field(i), Type: NewResultCallType((&transferTestValue{}).Type()), FollowsFromInputs: true}
				res, err := engine.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: frame, IsPersistable: true},
					func(context.Context) (AnyResult, error) { return nil, errors.New("the entry answers no call") })
				if assert.NoError(t, err) {
					assert.True(t, res.HitCache())
				}
			})
		}
		hits.Wait()
	}
}
