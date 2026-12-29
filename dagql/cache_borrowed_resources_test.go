package dagql

import (
	"context"
	"sync/atomic"
	"testing"

	"gotest.tools/v3/assert"

	"github.com/dagger/dagger/engine"
)

// A resolver that borrows a session resource its key doesn't name makes its
// result require that resource: a session that holds it is served the
// result, and one that doesn't computes its own. What borrowed nothing is
// served to every session.
func TestCacheResolverBorrowedSessionResources(t *testing.T) {
	t.Parallel()

	baseCtx := cacheTestContext(t.Context())
	c, err := NewCache(baseCtx, "", nil, nil)
	assert.NilError(t, err)
	ctx := ContextWithCache(baseCtx, c)
	srv := cacheTestServer(t)
	handle := cacheTestVolatileSessionResourceHandle("BORROWED")

	var borrowedRuns, publicRuns, sharedRuns, unrequiredRuns atomic.Int32
	borrow := func(ctx context.Context, self ObjectResult[cacheTestQuery], field string) error {
		var held Result[*cacheTestObject]
		if err := srv.Select(ctx, self, &held, Selector{Field: field}); err != nil {
			return err
		}
		return RequireSessionResourcesOf(ctx, held)
	}
	Fields[cacheTestQuery]{
		// holder stands for what a resolver fetches with a session's
		// resource: it depends on the resource.
		NodeFunc("holder", func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ struct{}) (Result[*cacheTestObject], error) {
			leaf, err := cacheTestSessionResourceLeaf(ctx, handle)
			if err != nil {
				return Result[*cacheTestObject]{}, err
			}
			return NewResultForCurrentCall(ctx, &cacheTestObject{Value: 1, dependencyResults: []AnyResult{leaf}})
		}),
		NodeFunc("publicHolder", func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ struct{}) (Result[*cacheTestObject], error) {
			return NewResultForCurrentCall(ctx, &cacheTestObject{Value: 2})
		}),
		NodeFunc("shared", func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ struct{}) (Result[*cacheTestObject], error) {
			return NewResultForCurrentCall(ctx, &cacheTestObject{Value: int(sharedRuns.Add(1))})
		}),
		NodeFunc("unrequired", func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ struct{}) (Result[*cacheTestObject], error) {
			return NewResultForCurrentCall(ctx, &cacheTestObject{Value: int(unrequiredRuns.Add(1))})
		}),
		// borrowed returns a new value, which has no dependency on what it
		// was computed with.
		NodeFunc("borrowed", func(ctx context.Context, self ObjectResult[cacheTestQuery], _ struct{}) (Result[*cacheTestObject], error) {
			if err := borrow(ctx, self, "holder"); err != nil {
				return Result[*cacheTestObject]{}, err
			}
			return NewResultForCurrentCall(ctx, &cacheTestObject{Value: int(borrowedRuns.Add(1))})
		}),
		NodeFunc("borrowedPublic", func(ctx context.Context, self ObjectResult[cacheTestQuery], _ struct{}) (Result[*cacheTestObject], error) {
			if err := borrow(ctx, self, "publicHolder"); err != nil {
				return Result[*cacheTestObject]{}, err
			}
			return NewResultForCurrentCall(ctx, &cacheTestObject{Value: int(publicRuns.Add(1))})
		}),
		// borrowedShared returns a result the cache already holds under
		// another call's key.
		NodeFunc("borrowedShared", func(ctx context.Context, self ObjectResult[cacheTestQuery], _ struct{}) (Result[*cacheTestObject], error) {
			if err := borrow(ctx, self, "holder"); err != nil {
				return Result[*cacheTestObject]{}, err
			}
			var shared Result[*cacheTestObject]
			err := srv.Select(ctx, self, &shared, Selector{Field: "shared"})
			return shared, err
		}),
	}.Install(srv)

	session := func(name string, bound bool) context.Context {
		t.Helper()
		sctx := ContextWithCache(engine.ContextWithClientMetadata(t.Context(), &engine.ClientMetadata{
			ClientID:  name + "-client",
			SessionID: name,
		}), c)
		if bound {
			assert.NilError(t, c.BindSessionResource(sctx, name, name+"-client", handle, "bound"))
		}
		t.Cleanup(func() { _ = c.ReleaseSession(context.WithoutCancel(sctx), name) })
		return sctx
	}
	selectObj := func(ctx context.Context, field string) int {
		t.Helper()
		var res Result[*cacheTestObject]
		assert.NilError(t, srv.Select(ctx, srv.Root(), &res, Selector{Field: field}))
		return res.Self().Value
	}

	assert.NilError(t, c.BindSessionResource(ctx, "test-session", "dagql-test-client", handle, "bound"))
	assert.Equal(t, 1, selectObj(ctx, "borrowed"))
	assert.Equal(t, 1, selectObj(ctx, "borrowedPublic"))
	assert.Equal(t, 1, selectObj(ctx, "unrequired"))
	assert.Equal(t, 1, selectObj(ctx, "borrowedShared"))
	assertCacheRequiredSessionResourcesExact(t, c)

	// A session holding the same resource is served every result.
	holding := session("holding", true)
	assert.Equal(t, 1, selectObj(holding, "borrowed"))
	assert.Equal(t, 1, selectObj(holding, "borrowedPublic"))
	assert.Equal(t, 1, selectObj(holding, "borrowedShared"))
	assert.Equal(t, 1, selectObj(holding, "shared"))
	assert.Equal(t, int32(1), borrowedRuns.Load())
	assert.Equal(t, int32(1), sharedRuns.Load())

	// A session without it computes its own result of each call that
	// borrowed it, and of the result one of them returned, which the cache
	// held under another call's key. What borrowed nothing, and what never
	// borrowed, it is served.
	without := session("without", false)
	assert.Equal(t, 2, selectObj(without, "borrowed"))
	assert.Equal(t, 1, selectObj(without, "borrowedPublic"))
	assert.Equal(t, 1, selectObj(without, "unrequired"))
	assert.Equal(t, 2, selectObj(without, "shared"))
	assert.Equal(t, int32(1), publicRuns.Load())
	assert.Equal(t, int32(1), unrequiredRuns.Load())
	assertCacheRequiredSessionResourcesExact(t, c)

	cacheTestReleaseSession(t, c, ctx)
}

// A run that lost the race for its call's entry leaves the entry requiring
// nothing of what its resolver borrowed: the entry holds the other run's value,
// which was not computed with it.
func TestAnAdoptedEntryRequiresNothingTheDiscardedRunBorrowed(t *testing.T) {
	t.Parallel()

	baseCtx := cacheTestContext(t.Context())
	c, err := NewCache(baseCtx, "", nil, nil)
	assert.NilError(t, err)
	srv := cacheTestServer(t)
	handle := cacheTestVolatileSessionResourceHandle("DISCARDED")
	var runs atomic.Int32
	started, finish := make(chan struct{}), make(chan struct{})
	Fields[cacheTestQuery]{
		NodeFunc("holder", func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ struct{}) (Result[*cacheTestObject], error) {
			leaf, err := cacheTestSessionResourceLeaf(ctx, handle)
			if err != nil {
				return Result[*cacheTestObject]{}, err
			}
			return NewResultForCurrentCall(ctx, &cacheTestObject{Value: 1, dependencyResults: []AnyResult{leaf}})
		}),
		// The first run borrows the holder and lands after the second, which
		// borrows nothing. The second session would otherwise join the first's
		// run, so the call stays with its session.
		NodeFuncWithDynamicInputs("raced", func(ctx context.Context, self ObjectResult[cacheTestQuery], _ struct{}) (Result[*cacheTestObject], error) {
			run := runs.Add(1)
			if run == 1 {
				close(started)
				<-finish
				var held Result[*cacheTestObject]
				if err := srv.Select(ctx, self, &held, Selector{Field: "holder"}); err != nil {
					return Result[*cacheTestObject]{}, err
				}
				if err := RequireSessionResourcesOf(ctx, held); err != nil {
					return Result[*cacheTestObject]{}, err
				}
			}
			return NewResultForCurrentCall(ctx, &cacheTestObject{Value: int(run)})
		}, func(_ context.Context, _ ObjectResult[cacheTestQuery], _ struct{}, req *CallRequest) error {
			req.CrossSessionJoin = false
			return nil
		}),
	}.Install(srv)

	session := func(name string) context.Context {
		sctx := ContextWithCache(engine.ContextWithClientMetadata(t.Context(), &engine.ClientMetadata{
			ClientID:  name + "-client",
			SessionID: name,
		}), c)
		t.Cleanup(func() { _ = c.ReleaseSession(context.WithoutCancel(sctx), name) })
		return sctx
	}
	raced := func(ctx context.Context) (int, error) {
		var res Result[*cacheTestObject]
		if err := srv.Select(ctx, srv.Root(), &res, Selector{Field: "raced"}); err != nil {
			return 0, err
		}
		return res.Self().Value, nil
	}

	loser := session("loser")
	assert.NilError(t, c.BindSessionResource(loser, "loser", "loser-client", handle, "bound"))
	type outcome struct {
		value int
		err   error
	}
	lost := make(chan outcome, 1)
	go func() {
		value, err := raced(loser)
		lost <- outcome{value, err}
	}()
	<-started
	value, err := raced(session("winner"))
	close(finish)
	out := <-lost
	assert.NilError(t, err)
	assert.Equal(t, 2, value)
	assert.NilError(t, out.err)
	assert.Equal(t, 2, out.value)

	// A session that holds no resource is served the winner's value.
	value, err = raced(session("without"))
	assert.NilError(t, err)
	assert.Equal(t, 2, value)
	assert.Equal(t, int32(2), runs.Load())
}

// A borrowed result must be attached, so the cache can say what it requires.
func TestRequireSessionResourcesOfRefusesDetachedResult(t *testing.T) {
	t.Parallel()

	baseCtx := cacheTestContext(t.Context())
	c, err := NewCache(baseCtx, "", nil, nil)
	assert.NilError(t, err)
	ctx := ContextWithCache(baseCtx, c)
	srv := cacheTestServer(t)
	Fields[cacheTestQuery]{
		NodeFunc("borrowsDetached", func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ struct{}) (Result[*cacheTestObject], error) {
			leaf, err := cacheTestSessionResourceLeaf(ctx, cacheTestVolatileSessionResourceHandle("DETACHED"))
			if err != nil {
				return Result[*cacheTestObject]{}, err
			}
			if err := RequireSessionResourcesOf(ctx, leaf); err != nil {
				return Result[*cacheTestObject]{}, err
			}
			return NewResultForCurrentCall(ctx, &cacheTestObject{})
		}),
	}.Install(srv)

	var res Result[*cacheTestObject]
	err = srv.Select(ctx, srv.Root(), &res, Selector{Field: "borrowsDetached"})
	assert.ErrorContains(t, err, "not an attached result")
	cacheTestReleaseSession(t, c, ctx)
}
