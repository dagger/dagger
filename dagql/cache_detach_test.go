package dagql

import (
	"context"
	"errors"
	"testing"

	set "github.com/hashicorp/go-set/v3"
	"github.com/opencontainers/go-digest"
	"gotest.tools/v3/assert"
)

// detachTest drives one cache through chains of calls made on each other's
// results.
type detachTest struct {
	*ownerScopeTest
	session string
	// ran counts the calls that ran instead of hitting the cache, by field.
	ran map[string]int
}

func newDetachTest(t *testing.T) *detachTest {
	return &detachTest{ownerScopeTest: newOwnerScopeTest(t), session: "detach", ran: map[string]int{}}
}

func (s *detachTest) frame(receiver AnyResult, field string, args ...AnyResult) *ResultCall {
	frame := cacheTestIntCall(field)
	if receiver != nil {
		frame.Receiver = &ResultCallRef{ResultID: uint64(s.id(receiver))}
	}
	for _, arg := range args {
		frame.Args = append(frame.Args, &ResultCallArg{Name: "arg", Value: &ResultCallLiteral{
			Kind:      ResultCallLiteralKindResultRef,
			ResultRef: &ResultCallRef{ResultID: uint64(s.id(arg))},
		}})
	}
	return frame
}

// on obtains the result of calling field on receiver for the session under
// scope, running the call if the cache holds no result of it.
func (s *detachTest) on(ctx context.Context, scope string, receiver AnyResult, field string, args ...AnyResult) AnyResult {
	s.t.Helper()
	res, err := s.c.GetOrInitCall(WithOwnerScope(ctx, scope), s.session, noopTypeResolver{}, &CallRequest{ResultCall: s.frame(receiver, field, args...)}, func(context.Context) (AnyResult, error) {
		s.ran[field]++
		return cacheTestPlainResult(NewInt(1)), nil
	})
	assert.NilError(s.t, err)
	return res
}

func (s *detachTest) recipe(res AnyResult) digest.Digest {
	s.t.Helper()
	// A clone derives the digest anew, as a reader of the frame does.
	dig, err := res.cacheSharedResult().loadResultCall().clone().deriveRecipeDigest(s.c)
	assert.NilError(s.t, err)
	return dig
}

func (s *detachTest) contentPreferred(res AnyResult) digest.Digest {
	s.t.Helper()
	dig, err := res.cacheSharedResult().loadResultCall().clone().deriveContentPreferredDigest(s.c)
	assert.NilError(s.t, err)
	return dig
}

// A result detached from its receiver lets go of the chain of calls it came
// by, which is collected once nothing else holds it, and is still the result
// of its recipe: the same digests, the same hit for a call of that recipe,
// and calls made on it have the recipes they would have had.
func TestDetachReceiverCollectsTheChainAndKeepsIdentity(t *testing.T) {
	s := newDetachTest(t)
	ctx := cacheTestContext(t.Context())

	// A step's work: a chain of calls, of which the session keeps the last.
	root := s.on(ctx, "work", nil, "root")
	a := s.on(ctx, "work", root, "a")
	b := s.on(ctx, "work", a, "b")
	leaf := s.on(ctx, "work", b, "leaf")
	assert.NilError(t, s.c.HoldSessionResult(ctx, s.session, leaf))

	leafRecipe, leafContentPreferred, bRecipe := s.recipe(leaf), s.contentPreferred(leaf), s.recipe(b)
	nextRecipe, err := s.frame(leaf, "next").deriveRecipeDigest(s.c)
	assert.NilError(t, err)

	detached, err := s.c.DetachReceiver(ctx, leaf)
	assert.NilError(t, err)
	assert.Assert(t, detached)
	assert.Assert(t, s.registered(b), "the work's scope still holds the chain")
	assert.Equal(t, s.count(b), int64(1))

	assert.NilError(t, s.c.ReleaseOwnerScope(ctx, s.session, "work"))
	for _, res := range []AnyResult{root, a, b} {
		assert.Assert(t, !s.registered(res), "the chain is collected")
	}
	assert.Assert(t, s.registered(leaf))
	assert.Equal(t, len(leaf.cacheSharedResult().deps), 0)
	assertCacheOwnershipExact(t, s.c)

	// It is the result it was.
	assert.Equal(t, s.recipe(leaf), leafRecipe)
	assert.Equal(t, s.contentPreferred(leaf), leafContentPreferred)
	frame := leaf.cacheSharedResult().loadResultCall()
	assert.Equal(t, frame.Receiver.Call.Kind, ResultCallKindRecipe)
	assert.Equal(t, frame.Receiver.Call.Recipe, bRecipe)
	inputs, err := frame.inputs(s.c)
	assert.NilError(t, err)
	assert.DeepEqual(t, inputs, []digest.Digest{bRecipe})

	// A call made on it has the recipe it would have had, and is found by it.
	next := s.on(ctx, "", leaf, "next")
	assert.Equal(t, s.recipe(next), nextRecipe)
	assert.Assert(t, s.on(ctx, "", leaf, "next").HitCache())
	assert.Equal(t, s.ran["next"], 1)

	// Its recipe can no longer be rebuilt in full here, which says so
	// instead of naming a result that is gone. The calls that are known are
	// still returned.
	_, err = leaf.cacheSharedResult().loadResultCall().recipeID(ctx, s.c)
	assert.Assert(t, errors.Is(err, ErrDetachedInput), "got %v", err)
	calls, err := next.cacheSharedResult().loadResultCall().RecipeCalls(ContextWithCache(ctx, s.c), nil)
	assert.NilError(t, err)
	assert.Equal(t, len(calls), 2)
	assert.Equal(t, calls[0].Digest, nextRecipe.String())
	assert.Equal(t, calls[1].Digest, leafRecipe.String())
	assert.Equal(t, calls[1].ReceiverDigest, bRecipe.String())

	// Whoever still has the recipe replays it: the calls the cache no
	// longer holds run again, and the one it holds is found.
	root = s.on(ctx, "replay", nil, "root")
	a = s.on(ctx, "replay", root, "a")
	b = s.on(ctx, "replay", a, "b")
	replayed := s.on(ctx, "replay", b, "leaf")
	assert.DeepEqual(t, s.ran, map[string]int{"root": 2, "a": 2, "b": 2, "leaf": 1, "next": 1})
	assert.Equal(t, s.id(replayed), s.id(leaf))
	assert.Assert(t, replayed.HitCache())

	// Nothing is left to detach.
	detached, err = s.c.DetachReceiver(ctx, leaf)
	assert.NilError(t, err)
	assert.Assert(t, !detached)

	// A loader that has the receiver again gives it back to the result:
	// the result depends on it, and its recipe can be rebuilt.
	assert.NilError(t, s.c.reattachReceiver(ctx, leaf, root), "another call than its receiver is not taken")
	assert.Assert(t, hasDetachedReceiver(leaf))
	assert.NilError(t, s.c.reattachReceiver(ctx, leaf, b))
	assert.Assert(t, !hasDetachedReceiver(leaf))
	assert.DeepEqual(t, []sharedResultID(leaf.cacheSharedResult().deps), []sharedResultID{s.id(b)})
	assert.Equal(t, s.recipe(leaf), leafRecipe)
	assert.Equal(t, s.contentPreferred(leaf), leafContentPreferred)
	id, err := leaf.cacheSharedResult().loadResultCall().recipeID(ctx, s.c)
	assert.NilError(t, err)
	assert.Equal(t, id.Digest(), leafRecipe)
	assert.NilError(t, s.c.ReleaseOwnerScope(ctx, s.session, "replay"))
	assert.Assert(t, s.registered(b), "the result keeps its receiver")
	assertCacheOwnershipExact(t, s.c)

	assert.NilError(t, s.c.ReleaseSession(ctx, s.session))
	assert.Equal(t, s.c.Size(), 0)
}

// Detaching the receiver collects it at once when nothing else holds it,
// and what it alone depended on.
func TestDetachReceiverCollectsAnUnheldReceiver(t *testing.T) {
	s := newDetachTest(t)
	ctx := cacheTestContext(t.Context())

	root := s.on(ctx, "work", nil, "root")
	arg := s.on(ctx, "work", nil, "arg")
	leaf := s.on(ctx, "work", root, "leaf", arg)
	assert.NilError(t, s.c.HoldSessionResult(ctx, s.session, leaf))
	assert.NilError(t, s.c.ReleaseOwnerScope(ctx, s.session, "work"))
	assert.Assert(t, s.registered(root))

	detached, err := s.c.DetachReceiver(ctx, leaf)
	assert.NilError(t, err)
	assert.Assert(t, detached)
	assert.Assert(t, !s.registered(root))
	assert.Assert(t, s.registered(arg), "an argument is still a dependency")
	assert.DeepEqual(t, []sharedResultID(leaf.cacheSharedResult().deps), []sharedResultID{s.id(arg)})
	assertCacheOwnershipExact(t, s.c)
}

// A result keeps requiring the session resources its receiver required.
func TestDetachReceiverKeepsSessionResourceRequirements(t *testing.T) {
	s := newDetachTest(t)
	ctx := cacheTestContext(t.Context())

	root := s.on(ctx, "", nil, "root")
	leaf := s.on(ctx, "", root, "leaf")
	other := s.on(ctx, "", nil, "other")
	// As if root had been reached through a secret.
	handle := SessionResourceHandle("secret")
	s.c.egraphMu.Lock()
	root.cacheSharedResult().requiredSessionResources = set.TreeSetFrom([]SessionResourceHandle{handle}, compareSessionResourceHandles)
	_, err := s.c.recomputeRequiredSessionResourcesLocked(leaf.cacheSharedResult())
	s.c.egraphMu.Unlock()
	assert.NilError(t, err)
	assert.Assert(t, leaf.cacheSharedResult().requiredSessionResources.Contains(handle))

	detached, err := s.c.DetachReceiver(ctx, leaf)
	assert.NilError(t, err)
	assert.Assert(t, detached)
	// A new dependency recomputes the set.
	assert.NilError(t, s.c.AddExplicitDependency(ctx, leaf, other, "test"))
	assert.Assert(t, leaf.cacheSharedResult().requiredSessionResources.Contains(handle))
}

// A result that cannot do without its receiver is left as it is.
func TestDetachReceiverLeavesWhatItCannotDetach(t *testing.T) {
	s := newDetachTest(t)
	ctx := cacheTestContext(t.Context())
	root := s.on(ctx, "", nil, "root")

	t.Run("no receiver", func(t *testing.T) {
		detached, err := s.c.DetachReceiver(ctx, root)
		assert.NilError(t, err)
		assert.Assert(t, !detached)
	})
	t.Run("the receiver is an argument too", func(t *testing.T) {
		leaf := s.on(ctx, "", root, "takes-receiver", root)
		detached, err := s.c.DetachReceiver(ctx, leaf)
		assert.NilError(t, err)
		assert.Assert(t, !detached)
		assert.Equal(t, leaf.cacheSharedResult().loadResultCall().Receiver.ResultID, uint64(s.id(root)))
	})
	t.Run("a persisted edge holds it", func(t *testing.T) {
		frame := s.frame(root, "persisted")
		leaf, err := s.c.GetOrInitCall(ctx, s.session, noopTypeResolver{}, &CallRequest{ResultCall: frame, IsPersistable: true}, func(context.Context) (AnyResult, error) {
			return cacheTestPlainResult(NewInt(1)), nil
		})
		assert.NilError(t, err)
		s.c.egraphMu.RLock()
		persisted := s.c.hasPersistedEdgeLocked(s.id(leaf))
		s.c.egraphMu.RUnlock()
		assert.Assert(t, persisted)
		detached, err := s.c.DetachReceiver(ctx, leaf)
		assert.NilError(t, err)
		assert.Assert(t, !detached)
		assert.Assert(t, leaf.cacheSharedResult().deps.has(s.id(root)))
	})
}
