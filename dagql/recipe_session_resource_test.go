package dagql_test

import (
	"context"
	"errors"
	"testing"

	"gotest.tools/v3/assert"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/dagql/internal/points"
	"github.com/dagger/dagger/engine"
)

// recipeResourceFixture is a schema with a session resource and work made
// from it:
//
//	token(name:)           binds a handle derived from the token's current
//	                       value for the calling session, as Query.secret does
//	Point.volatile         an uncached step
//	Point.derived          cached work that depends on the token
//	Point.bindTool(object:) takes an object by lazy reference
type recipeResourceFixture struct {
	t      *testing.T
	cache  *dagql.Cache
	srv    *dagql.Server
	values map[string]string
	deny   error

	tokenCalls, volatileCalls, derivedCalls, bindCalls int
}

func newRecipeResourceFixture(t *testing.T) *recipeResourceFixture {
	f := &recipeResourceFixture{t: t, cache: newCache(t), values: map[string]string{"a": "one"}}
	f.srv = newExternalDagqlServerForTest(t, Query{})
	points.Install[Query](f.srv)
	dagql.Fields[Query]{
		dagql.NodeFunc("token", func(ctx context.Context, _ dagql.ObjectResult[Query], args struct{ Name string }) (dagql.ObjectResult[*points.Point], error) {
			f.tokenCalls++
			var zero dagql.ObjectResult[*points.Point]
			if f.deny != nil {
				return zero, f.deny
			}
			md, err := engine.ClientMetadataFromContext(ctx)
			if err != nil {
				return zero, err
			}
			handle := dagql.SessionResourceHandle("token:" + f.values[args.Name])
			if err := f.cache.BindSessionResource(ctx, md.SessionID, md.ClientID, handle, f.values[args.Name]); err != nil {
				return zero, err
			}
			obj, err := dagql.NewObjectResultForCurrentCall(ctx, f.srv, &points.Point{})
			if err != nil {
				return zero, err
			}
			return obj.WithSessionResourceHandle(ctx, handle)
		}),
	}.Install(f.srv)
	dagql.Fields[*points.Point]{
		dagql.Func("volatile", func(_ context.Context, self *points.Point, _ struct{}) (*points.Point, error) {
			f.volatileCalls++
			return &points.Point{X: self.X + 1}, nil
		}).DoNotCache("test: runs every time"),
		dagql.Func("derived", func(_ context.Context, self *points.Point, _ struct{}) (*points.Point, error) {
			f.derivedCalls++
			return &points.Point{X: self.X, Y: f.derivedCalls}, nil
		}),
		dagql.Func("bindTool", func(_ context.Context, self *points.Point, _ struct {
			Object dagql.AnyID
		}) (*points.Point, error) {
			f.bindCalls++
			return self, nil
		}).Args(dagql.Arg("object").LazyRef()),
	}.Install(f.srv)
	return f
}

func (f *recipeResourceFixture) session(id string) context.Context {
	ctx := engine.ContextWithClientMetadata(testContext(), &engine.ClientMetadata{SessionID: id, ClientID: id})
	return dagql.ContextWithCache(ctx, f.cache)
}

// derived makes token(name:"a").derived in the source session, through the
// uncached step when volatile is set, and returns it with its recipe.
func (f *recipeResourceFixture) derived(ctx context.Context, volatile bool) (dagql.ObjectResult[*points.Point], *call.ID) {
	f.t.Helper()
	sels := []dagql.Selector{{Field: "token", Args: []dagql.NamedInput{{Name: "name", Value: dagql.NewString("a")}}}}
	if volatile {
		sels = append(sels, dagql.Selector{Field: "volatile"})
	}
	sels = append(sels, dagql.Selector{Field: "derived"})
	var out dagql.ObjectResult[*points.Point]
	assert.NilError(f.t, f.srv.Select(ctx, f.srv.Root(), &out, sels...))
	recipe, err := out.RecipeID(ctx)
	assert.NilError(f.t, err)
	assert.Equal(f.t, 1, f.tokenCalls)
	assert.Equal(f.t, 1, f.derivedCalls)
	return out, recipe
}

// A result that depends on a session resource is refused to a session that
// has not bound it. Loading its recipe makes the recipe's own call for the
// resource, and then the result is a hit: nothing between the two is loaded
// or run again, not even a step the cache never holds, which replaying the
// recipe from the token up would have to run again and could not build on.
func TestLoadRecipeBindsItsSessionResourcesBeforeReplaying(t *testing.T) {
	f := newRecipeResourceFixture(t)
	_, recipe := f.derived(f.session("source"), true)
	assert.Equal(t, 1, f.volatileCalls)

	ctx := f.session("resumed")
	loaded, err := f.srv.Load(ctx, recipe)
	assert.NilError(t, err)
	assert.Equal(t, 2, f.tokenCalls, "the resuming session makes the token's call itself")
	assert.Equal(t, 1, f.volatileCalls, "nothing between the token and the result runs again")
	assert.Equal(t, 1, f.derivedCalls, "the result is the one the source session made")
	var y int
	assert.NilError(t, f.srv.Select(ctx, loaded, &y, dagql.Selector{Field: "y"}))
	assert.Equal(t, 1, y)

	// The session holds the resource now: a second load asks nothing.
	_, err = f.srv.Load(ctx, recipe)
	assert.NilError(t, err)
	assert.Equal(t, 2, f.tokenCalls)
}

// A resource that no longer has the value the result was made with binds
// another handle: the lookup stays a miss, and the recipe runs as it always
// did.
func TestLoadRecipeReplaysWhenItsSessionResourceChanged(t *testing.T) {
	f := newRecipeResourceFixture(t)
	_, recipe := f.derived(f.session("source"), false)

	f.values["a"] = "two"
	_, err := f.srv.Load(f.session("resumed"), recipe)
	assert.NilError(t, err)
	assert.Equal(t, 2, f.tokenCalls)
	assert.Equal(t, 2, f.derivedCalls, "work made from another token is not served for this one")
}

// A resource the session is refused is a miss too, and replaying the recipe
// then fails where it needs the resource, as it did before: the refusal is
// asked once, not once for the lookup and again for the replay.
func TestLoadRecipeSessionResourceRefusedIsAMiss(t *testing.T) {
	f := newRecipeResourceFixture(t)
	_, recipe := f.derived(f.session("source"), false)

	f.deny = errors.New("reading the token was denied")
	_, err := f.srv.Load(f.session("resumed"), recipe)
	assert.ErrorContains(t, err, "reading the token was denied")
	assert.Equal(t, 2, f.tokenCalls, "the token is asked for once")
	assert.Equal(t, 1, f.derivedCalls)
}

// A result detached from its receiver (Cache.DetachReceiver) is found by a
// load of its recipe like any other, and left as it is: the calls it came
// by, which the cache let go of, are not made again to give them back to it.
// The loader's client still has to be told the recipe it loaded, which the
// cache's frames no longer reach, so the load hands telemetry the recipe as
// it was given it, every call inline.
func TestLoadRecipeFindsADetachedResultAndReportsItsRecipe(t *testing.T) {
	f := newRecipeResourceFixture(t)
	ctx := f.session("source")

	// A step's work, of which the session keeps the last value.
	var leaf dagql.ObjectResult[*points.Point]
	assert.NilError(t, f.srv.Select(dagql.WithOwnerScope(ctx, "work"), f.srv.Root(), &leaf,
		dagql.Selector{Field: "token", Args: []dagql.NamedInput{{Name: "name", Value: dagql.NewString("a")}}},
		dagql.Selector{Field: "derived"},
		dagql.Selector{Field: "derived"},
	))
	recipe, err := leaf.RecipeID(ctx)
	assert.NilError(t, err)
	assert.NilError(t, f.cache.HoldSessionResult(ctx, "source", leaf))
	detached, err := f.cache.DetachReceiver(ctx, leaf)
	assert.NilError(t, err)
	assert.Assert(t, detached)
	assert.NilError(t, f.cache.ReleaseOwnerScope(ctx, "source", "work"))
	assert.Equal(t, 1, f.cache.Size(), "the detached result is all the cache keeps of the chain")
	_, err = leaf.RecipeID(ctx)
	assert.Assert(t, errors.Is(err, dagql.ErrDetachedInput), "got %v", err)

	var reported []*dagql.CallRequest
	f.srv.Around(func(ctx context.Context, req *dagql.CallRequest) (context.Context, func(dagql.AnyResult, bool, *error)) {
		if req.Loaded {
			reported = append(reported, req)
		}
		return ctx, dagql.NoopDone
	})

	loaded, err := f.srv.Load(ctx, recipe)
	assert.NilError(t, err)
	var y int
	assert.NilError(t, f.srv.Select(ctx, loaded, &y, dagql.Selector{Field: "y"}))
	assert.Equal(t, 2, y, "the result is the one the session made")
	assert.Equal(t, 1, f.tokenCalls, "nothing of the recipe runs again")
	assert.Equal(t, 2, f.derivedCalls)
	assert.Equal(t, 1, f.cache.Size(), "and nothing of it is loaded")
	_, err = leaf.RecipeID(ctx)
	assert.Assert(t, errors.Is(err, dagql.ErrDetachedInput), "the result stays detached: %v", err)

	// The report is the recipe as the loader was given it. Its calls are
	// read from the request alone: the cache has none of them but the last.
	assert.Equal(t, 1, len(reported))
	pb, err := recipe.ToProto()
	assert.NilError(t, err)
	dag := pb.GetRecipe()
	calls, err := reported[0].ResultCall.RecipeCalls(dagql.ContextWithCache(ctx, nil), nil)
	assert.NilError(t, err)
	assert.Equal(t, 3, len(calls))
	assert.Equal(t, len(dag.CallsByDigest), len(calls))
	assert.Equal(t, dag.RootDigest, calls[0].Digest)
	for _, loadedCall := range calls {
		_, known := dag.CallsByDigest[loadedCall.Digest]
		assert.Assert(t, known, "call %s (%s) is not one of the recipe's", loadedCall.Digest, loadedCall.Field)
	}
}

// A lazy reference is not loaded to load what holds it, and what it names is
// only held by the holder: a resource reached only through one neither keeps
// the holder from a session without it nor is asked for. The holder is a hit,
// and the reference stays for whoever uses it to load, and to be asked then.
func TestLoadRecipeLeavesLazyReferencesSessionResourcesAlone(t *testing.T) {
	f := newRecipeResourceFixture(t)
	src := f.session("source")
	derived, derivedRecipe := f.derived(src, false)
	derivedID, err := derived.ID()
	assert.NilError(t, err)

	var bound dagql.ObjectResult[*points.Point]
	assert.NilError(t, f.srv.Select(src, f.srv.Root(), &bound,
		dagql.Selector{Field: "point"},
		dagql.Selector{Field: "bindTool", Args: []dagql.NamedInput{{Name: "object", Value: dagql.NewAnyID(derivedID)}}},
	))
	assert.Equal(t, 1, f.bindCalls)
	recipe, err := bound.RecipeID(src)
	assert.NilError(t, err)

	ctx := f.session("resumed")
	_, err = f.srv.Load(ctx, recipe)
	assert.NilError(t, err)
	assert.Equal(t, 1, f.tokenCalls, "the token behind the lazy reference is not asked for")
	assert.Equal(t, 1, f.derivedCalls)
	assert.Equal(t, 1, f.bindCalls, "what holds the lazy reference is served as it is")

	// Whoever uses the reference loads it, which asks then and hits.
	_, err = f.srv.Load(ctx, derivedRecipe)
	assert.NilError(t, err)
	assert.Equal(t, 2, f.tokenCalls)
	assert.Equal(t, 1, f.derivedCalls)
}
