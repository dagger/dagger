package dagql

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/dagger/dagger/dagql/call"
)

// valueIDNote is what fresh returns: an object with nothing to release, as a
// call that is never cached must return.
type valueIDNote struct{ Value int }

func (*valueIDNote) Type() *ast.Type {
	return &ast.Type{NamedType: "ValueIDNote", NonNull: true}
}

// valueIDTest is a server whose x gives another value each time it runs, with
// steps over it, seed, which follows from its inputs, and fresh, which is never
// cached.
type valueIDTest struct {
	t   *testing.T
	ctx context.Context
	c   *Cache
	srv *Server

	runs, freshRuns, derivedOver atomic.Int64
}

func newValueIDTest(t *testing.T) *valueIDTest {
	t.Helper()
	ctx := cacheTestContext(t.Context())
	c, err := NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.CloseDiscardingPersistence()) })
	w := &valueIDTest{t: t, c: c, srv: cacheTestServer(t)}
	w.ctx = srvToContext(ContextWithCache(ctx, c), w.srv)

	object := func(ctx context.Context, value int) (ObjectResult[*cacheTestObject], error) {
		return NewObjectResultForCurrentCall(ctx, w.srv, &cacheTestObject{Value: value})
	}
	type joinArgs struct {
		Other ID[*cacheTestObject]
	}
	type gatherArgs struct {
		Others []ID[*cacheTestObject]
	}
	type annotateArgs struct {
		Note ID[*valueIDNote]
	}
	Fields[*valueIDNote]{}.Install(w.srv)
	Fields[cacheTestQuery]{
		NodeFunc("x", func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ struct{}) (ObjectResult[*cacheTestObject], error) {
			return object(ctx, int(w.runs.Add(1)))
		}),
		NodeFunc("seed", func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ struct{}) (ObjectResult[*cacheTestObject], error) {
			return object(ctx, 7)
		}).FollowsFromInputs(),
		NodeFunc("fresh", func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ struct{}) (ObjectResult[*valueIDNote], error) {
			return NewObjectResultForCurrentCall(ctx, w.srv, &valueIDNote{Value: int(w.freshRuns.Add(1))})
		}).DoNotCache("another value at every call"),
	}.Install(w.srv)
	Fields[*cacheTestObject]{
		NodeFunc("derived", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ struct{}) (ObjectResult[*cacheTestObject], error) {
			w.derivedOver.Store(int64(self.Self().Value))
			return object(ctx, self.Self().Value*100)
		}),
		NodeFunc("join", func(ctx context.Context, self ObjectResult[*cacheTestObject], args joinArgs) (ObjectResult[*cacheTestObject], error) {
			other, err := args.Other.Load(ctx, w.srv)
			if err != nil {
				return ObjectResult[*cacheTestObject]{}, err
			}
			return object(ctx, self.Self().Value*1000+other.Self().Value)
		}).FollowsFromInputs(),
		NodeFunc("gather", func(ctx context.Context, self ObjectResult[*cacheTestObject], args gatherArgs) (ObjectResult[*cacheTestObject], error) {
			value := self.Self().Value * 1000
			for _, id := range args.Others {
				other, err := id.Load(ctx, w.srv)
				if err != nil {
					return ObjectResult[*cacheTestObject]{}, err
				}
				value += other.Self().Value
			}
			return object(ctx, value)
		}).FollowsFromInputs(),
		NodeFunc("annotate", func(ctx context.Context, self ObjectResult[*cacheTestObject], args annotateArgs) (ObjectResult[*cacheTestObject], error) {
			note, err := args.Note.Load(ctx, w.srv)
			if err != nil {
				return ObjectResult[*cacheTestObject]{}, err
			}
			return object(ctx, self.Self().Value*1000+note.Self().Value)
		}),
	}.Install(w.srv)
	return w
}

func (w *valueIDTest) sel(self AnyResult, field string, args ...NamedInput) ObjectResult[*cacheTestObject] {
	w.t.Helper()
	parent := w.srv.Root()
	if self != nil {
		parent = self.(ObjectResult[*cacheTestObject])
	}
	res, err := parent.Select(w.ctx, w.srv, Selector{Field: field, Args: args})
	require.NoError(w.t, err)
	return res.(ObjectResult[*cacheTestObject])
}

func (w *valueIDTest) join(self, other AnyResult) ObjectResult[*cacheTestObject] {
	w.t.Helper()
	id, err := other.ID()
	require.NoError(w.t, err)
	return w.sel(self, "join", NamedInput{Name: "other", Value: NewID[*cacheTestObject](id)})
}

// twoRuns returns two runs of x. A lookup of x finds the first.
func (w *valueIDTest) twoRuns() (first, second ObjectResult[*cacheTestObject]) {
	w.t.Helper()
	first = w.sel(nil, "x")
	w.hide(first)
	second = w.sel(nil, "x")
	w.show(first)
	require.NotEqual(w.t, first.cacheSharedResult().id, second.cacheSharedResult().id)
	w.requireSame(first, w.sel(nil, "x"))
	return first, second
}

func (w *valueIDTest) hide(res AnyResult) {
	requireSessionResource(w.c, res, "a resource the session lacks")
}

func (w *valueIDTest) show(res AnyResult) {
	w.c.egraphMu.Lock()
	defer w.c.egraphMu.Unlock()
	shared := res.cacheSharedResult()
	shared.requiredSessionResources = nil
	shared.requiredSessionResourcesGen.Add(1)
}

func (w *valueIDTest) recipeID(res AnyResult) *call.ID {
	w.t.Helper()
	id, err := res.RecipeID(w.ctx)
	require.NoError(w.t, err)
	return id
}

// sent is id as another reader gets it: encoded and decoded again.
func (w *valueIDTest) sent(id *call.ID) *call.ID {
	w.t.Helper()
	encoded, err := id.Encode()
	require.NoError(w.t, err)
	decoded := new(call.ID)
	require.NoError(w.t, decoded.Decode(encoded))
	return decoded
}

func (w *valueIDTest) load(id *call.ID) (ObjectResult[*cacheTestObject], error) {
	w.t.Helper()
	res, err := w.srv.LoadType(w.ctx, id)
	if err != nil {
		return ObjectResult[*cacheTestObject]{}, err
	}
	return res.(ObjectResult[*cacheTestObject]), nil
}

func (w *valueIDTest) requireSame(want, got AnyResult) {
	w.t.Helper()
	require.Equal(w.t, want.cacheSharedResult().id, got.cacheSharedResult().id)
}

// Two runs of one call have one recipe. An ID taken over either loads that one.
func TestCacheRecipeIDLoadsTheRunItNames(t *testing.T) {
	t.Parallel()

	w := newValueIDTest(t)
	first, second := w.twoRuns()
	require.Equal(t, w.recipeID(first).Digest(), w.recipeID(second).Digest())

	for _, res := range []ObjectResult[*cacheTestObject]{first, second} {
		for _, id := range []*call.ID{w.recipeID(res), w.sent(w.recipeID(res))} {
			loaded, err := w.load(id)
			require.NoError(t, err)
			w.requireSame(res, loaded)
		}
	}
	require.EqualValues(t, 2, w.runs.Load())
}

// A part of a step that no source gives is made again by running the step's
// call over the runs it was made of, not over whichever a lookup finds.
func TestCacheLostPartRunsOverItsOwnInput(t *testing.T) {
	t.Parallel()

	w := newValueIDTest(t)
	_, second := w.twoRuns()
	derived := w.sel(second, "derived")
	require.EqualValues(t, 2, w.derivedOver.Load())

	w.derivedOver.Store(0)
	require.NoError(t, w.c.runCallForPart(w.ctx, derived, "part", "no source in this test"))
	require.EqualValues(t, 2, w.derivedOver.Load())
}

// An ID of a step over a call that is never cached loads the step's entry: no
// part of the step's recipe runs again.
func TestCacheRecipeIDLoadRunsNothingBelowItsEntry(t *testing.T) {
	t.Parallel()

	w := newValueIDTest(t)
	_, second := w.twoRuns()
	fresh, err := w.srv.Root().Select(w.ctx, w.srv, Selector{Field: "fresh"})
	require.NoError(t, err)
	fresh, err = w.c.AttachResult(w.ctx, "test-session", w.srv, fresh)
	require.NoError(t, err)
	freshID, err := fresh.ID()
	require.NoError(t, err)
	annotated := w.sel(second, "annotate", NamedInput{Name: "note", Value: NewID[*valueIDNote](freshID)})

	loaded, err := w.load(w.sent(w.recipeID(annotated)))
	require.NoError(t, err)
	w.requireSame(annotated, loaded)
	require.EqualValues(t, 1, w.freshRuns.Load())
	require.EqualValues(t, 2, w.runs.Load())
}

// A recipe ID given as an argument names a run, so the step over it answers
// only a step over that run, whichever way the run is named.
func TestCacheRecipeIDArgumentNamesItsRun(t *testing.T) {
	t.Parallel()

	w := newValueIDTest(t)
	first, second := w.twoRuns()
	passed := func(res AnyResult) NamedInput {
		return NamedInput{Name: "other", Value: NewID[*cacheTestObject](w.recipeID(res))}
	}

	overFirst := w.sel(first, "join", passed(first))
	overSecond := w.sel(first, "join", passed(second))
	require.Equal(t, 1001, overFirst.Self().Value)
	require.Equal(t, 1002, overSecond.Self().Value)
	w.requireSame(overFirst, w.join(first, first))
	w.requireSame(overSecond, w.join(first, second))
	// A digest of a value that holds either tells them apart.
	heldFirst, err := HeldDigest(w.ctx, overFirst)
	require.NoError(t, err)
	heldSecond, err := HeldDigest(w.ctx, overSecond)
	require.NoError(t, err)
	require.NotEqual(t, heldFirst, heldSecond)

	// The argument's own call is over a run too: the ID of the step's entry
	// keeps naming the one that was passed.
	derived := w.sel(second, "derived")
	over := w.sel(first, "join", passed(derived))
	require.Equal(t, w.recipeID(derived).ValueDigests(),
		w.recipeID(over).Arg("other").Value().(*call.LiteralID).Value().ValueDigests())
}

// An ID can reach two runs of one call. While it is not encoded, each use
// keeps its own. The encoded form holds one call for a recipe digest, so a
// load that needs to tell the two apart fails rather than give both uses one.
func TestCacheRecipeIDHoldingTwoRuns(t *testing.T) {
	t.Parallel()

	w := newValueIDTest(t)
	first, second := w.twoRuns()
	joined := w.join(first, second)
	require.Equal(t, 1002, joined.Self().Value)
	firstID := w.recipeID(first)
	id := w.recipeID(joined)

	sent := w.sent(id)
	require.Len(t, sent.Receiver().ValueDigests(), 2)
	// Encoding it wrote into neither ID.
	require.Len(t, id.Receiver().ValueDigests(), 1)
	require.Equal(t, firstID.ValueDigests(), id.Receiver().ValueDigests())

	loaded, err := w.load(sent)
	require.NoError(t, err)
	w.requireSame(joined, loaded)

	// The step's own entry is held, so passed as an argument it is that entry,
	// whatever is below it.
	over, err := first.Select(w.ctx, w.srv, Selector{Field: "join", Args: []NamedInput{
		{Name: "other", Value: NewID[*cacheTestObject](sent)},
	}})
	require.NoError(t, err)
	require.Equal(t, 2002, over.(ObjectResult[*cacheTestObject]).Self().Value)

	// Without the step's entry, the load has to say which run each use takes.
	w.hide(joined)
	loaded, err = w.load(id)
	require.NoError(t, err)
	require.Equal(t, 1002, loaded.Self().Value)
	w.hide(loaded)
	_, err = w.load(sent)
	require.ErrorContains(t, err, "holds 2 values of this call")

	// One use's run held and the other's not is no better, nor is passing
	// such a call as an argument.
	w.hide(second)
	_, err = w.load(sent)
	require.ErrorContains(t, err, "holds 2 values of this call")
	w.show(second)
	_, err = first.Select(w.ctx, w.srv, Selector{Field: "join", Args: []NamedInput{
		{Name: "other", Value: NewID[*cacheTestObject](sent.Receiver())},
	}})
	require.ErrorContains(t, err, "holds 2 values of this call")
	_, err = resultCallFromRecipeIDInput(w.ctx, sent, recipeCallMemo{})
	require.ErrorContains(t, err, "holds 2 values of this call")
}

// Calls over two runs that have not run name no value of their own, and each
// still takes its own run.
func TestCacheRecipeIDDeferredCallsOverTwoRuns(t *testing.T) {
	t.Parallel()

	w := newValueIDTest(t)
	first, second := w.twoRuns()
	typ := (&cacheTestObject{}).Type()
	overFirst := w.recipeID(first).Append(typ, "derived")
	overSecond := w.recipeID(second).Append(typ, "derived")
	joined := overFirst.Append(typ, "join", call.WithArgs(
		call.NewArgument("other", call.NewLiteralID(overSecond), false),
	))

	frame, err := resultCallFromRecipeIDInput(w.ctx, joined, recipeCallMemo{})
	require.NoError(t, err)
	require.NotSame(t, frame.Receiver.Call, frame.Args[0].Value.ResultRef.Call)

	loaded, err := w.load(joined)
	require.NoError(t, err)
	require.Equal(t, 100200, loaded.Self().Value)

	// Sent again, it reads the same, whichever run is met first.
	swapped := overSecond.Append(typ, "join", call.WithArgs(
		call.NewArgument("other", call.NewLiteralID(overFirst), false),
	))
	for _, id := range []*call.ID{joined, swapped} {
		encoded, err := id.Encode()
		require.NoError(t, err)
		again, err := w.sent(id).Encode()
		require.NoError(t, err)
		require.Equal(t, encoded, again)
	}

	// Encoded, the two are one call over two runs.
	_, err = w.load(w.sent(joined))
	require.ErrorContains(t, err, "holds 2 values of this call")
}

// A value this cache doesn't hold names nothing here: a recipe ID that names
// one, given as an argument, is taken by its recipe, as an ID that names none.
func TestCacheRecipeIDNamingAnUnheldValue(t *testing.T) {
	t.Parallel()

	w := newValueIDTest(t)
	first := w.sel(nil, "x")
	bare := call.New().Append((&cacheTestObject{}).Type(), "x")
	passed := func(id *call.ID) NamedInput {
		return NamedInput{Name: "other", Value: NewID[*cacheTestObject](id)}
	}

	elsewhere := bare.With(call.WithValueDigest(digest.FromString("another engine's")))
	unheld := w.sel(first, "join", passed(elsewhere))
	w.requireSame(unheld, w.sel(first, "join", passed(bare)))
	require.Empty(t, w.recipeID(unheld).Arg("other").Value().(*call.LiteralID).Value().ValueDigests())
}

// Sent to a cache that holds neither of two runs of one call, both uses take
// one run of it.
func TestCacheRecipeIDHoldingTwoUnheldRuns(t *testing.T) {
	t.Parallel()

	w := newValueIDTest(t)
	sent := w.sent(w.recipeID(w.join(w.twoRuns())))

	other := newValueIDTest(t)
	loaded, err := other.load(sent)
	require.NoError(t, err)
	require.Equal(t, 1001, loaded.Self().Value)
	require.EqualValues(t, 1, other.runs.Load())
}

// A call written inline that can differ names no value, so a step over it
// answers the same request again and is equal to nothing: its result is a run's
// own, whether the argument named a value this cache doesn't hold or none.
func TestCacheRecipeIDOpenArgumentNamesNoValue(t *testing.T) {
	t.Parallel()

	bare := call.New().Append((&cacheTestObject{}).Type(), "x")
	for name, other := range map[string]*call.ID{
		"unheld value": bare.With(call.WithValueDigest(digest.FromString("another engine's"))),
		"no value":     bare,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			w := newValueIDTest(t)
			first, second := w.twoRuns()
			passed := NamedInput{Name: "other", Value: NewID[*cacheTestObject](other)}

			overFirst := w.sel(second, "join", passed)
			require.Equal(t, 2001, overFirst.Self().Value)
			w.hide(overFirst)
			w.hide(first)
			overSecond := w.sel(second, "join", passed)
			require.Equal(t, 2002, overSecond.Self().Value)

			for _, digestOf := range []func(context.Context, AnyResult) (digest.Digest, error){ValueDigest, HeldDigest} {
				one, err := digestOf(w.ctx, overFirst)
				require.NoError(t, err)
				two, err := digestOf(w.ctx, overSecond)
				require.NoError(t, err)
				require.NotEqual(t, one, two)
			}

			w.show(first)
			w.show(overFirst)
			loaded, err := w.load(w.sent(w.recipeID(overSecond)))
			require.NoError(t, err)
			w.requireSame(overSecond, loaded)
		})
	}
}

// A module call written inline can differ, whatever this server declares of a
// field of the same name: the call is its module's schema's.
func TestCacheRecipeIDModuleCallIsOpen(t *testing.T) {
	t.Parallel()

	w := newValueIDTest(t)
	typ := (&cacheTestObject{}).Type()
	// The module is no open input of the call: it follows from its inputs.
	module := call.NewModule(call.New().Append(typ, "seed"), "mod", "", "")
	for _, tc := range []struct {
		id      *call.ID
		follows bool
	}{
		{call.New().Append(typ, "seed"), true},
		{call.New().Append(typ, "seed", call.WithModule(module)), false},
	} {
		frame, err := resultCallFromRecipeIDInput(w.ctx, tc.id, recipeCallMemo{})
		require.NoError(t, err)
		require.Equal(t, tc.follows, frame.FollowsFromInputs)
	}
}

// A merged record refused at its first use is no value to pass: the call that
// names it is taken by its recipe, and runs.
func TestCacheRecipeIDRefusedRecordIsNotHeld(t *testing.T) {
	t.Parallel()
	set := firstUseTestSent(t).spoil(t)

	ctx, engine, srv := transferTestCache(t)
	reply, err := engine.MergeValues(ctx, cloudCacheID, set.bundle)
	require.NoError(t, err)
	badEntry := firstUseTestEntry(t, set.bundle, reply, set.bad)

	type takeArgs struct {
		In ID[*transferTestValue]
	}
	Fields[*persistCodecRoot]{
		Func("fu-bad", func(context.Context, *persistCodecRoot, struct{}) (*transferTestValue, error) {
			return &transferTestValue{Text: "ran fu-bad"}, nil
		}),
		Func("take", func(ctx context.Context, _ *persistCodecRoot, args takeArgs) (String, error) {
			in, err := args.In.Load(ctx, srv)
			if err != nil {
				return "", err
			}
			return String(in.Self().Text), nil
		}),
	}.Install(srv)

	// The value the ID names is the bad record's: a root call that follows from
	// its inputs has its recipe digest for its value.
	bad := call.New().Append((&transferTestValue{}).Type(), "fu-bad")
	bad = bad.With(call.WithValueDigest(bad.Digest()))
	var got String
	require.NoError(t, srv.Select(srvToContext(ContextWithCache(ctx, engine), srv), srv.Root(), &got,
		Selector{Field: "take", Args: []NamedInput{{Name: "in", Value: NewID[*transferTestValue](bad)}}},
	))
	require.Equal(t, "ran fu-bad", got.String())
	_, _, err = engine.HoldEntry(ctx, badEntry)
	require.ErrorIs(t, err, ErrUnknownEntry)
}

// A lazy-ref argument is carried by its recipe. The call refers to the result
// the ID names and holds it, and doesn't load its value.
func TestCacheRecipeIDLazyArgumentLoadsNoValue(t *testing.T) {
	t.Parallel()
	set := firstUseTestSent(t)

	ctx, engine, srv := transferTestCache(t)
	reply, err := engine.MergeValues(ctx, cloudCacheID, set.bundle)
	require.NoError(t, err)
	entry := firstUseTestEntry(t, set.bundle, reply, set.good)

	type keepArgs struct {
		In ID[*transferTestValue]
	}
	Fields[*persistCodecRoot]{
		Func("keep", func(_ context.Context, _ *persistCodecRoot, args keepArgs) (*transferTestValue, error) {
			id, err := args.In.ID()
			if err != nil {
				return nil, err
			}
			if id.IsHandle() {
				return nil, errors.New("a lazy-ref argument was given as a handle")
			}
			return &transferTestValue{Text: "kept"}, nil
		}).Args(Arg("in").LazyRef()),
		Func("take", func(_ context.Context, _ *persistCodecRoot, _ keepArgs) (*transferTestValue, error) {
			return &transferTestValue{Text: "taken"}, nil
		}),
	}.Install(srv)
	var decodes atomic.Int32
	engine.testPersistDecodePreLock = func(res uint64) {
		if res == entry {
			decodes.Add(1)
		}
	}

	good := call.New().Append((&transferTestValue{}).Type(), "fu-good")
	good = good.With(call.WithValueDigest(good.Digest()))
	ctx = srvToContext(ContextWithCache(ctx, engine), srv)
	requireBound := func(res AnyResult) {
		t.Helper()
		frame, err := res.ResultCall()
		require.NoError(t, err)
		require.Len(t, frame.Args, 1)
		require.NotNil(t, frame.Args[0].Value.ResultRef)
		require.Equal(t, entry, frame.Args[0].Value.ResultRef.ResultID)
	}

	// The argument as a selection writes it.
	var got AnyResult
	require.NoError(t, srv.Select(ctx, srv.Root(), &got,
		Selector{Field: "keep", Args: []NamedInput{{Name: "in", Value: NewID[*transferTestValue](good)}}},
	))
	requireBound(got)

	// The argument as a load of the call's recipe ID writes it.
	keep := call.New().Append((&transferTestValue{}).Type(), "keep",
		call.WithArgs(call.NewArgument("in", call.NewLiteralID(good), false)))
	got, err = srv.LoadType(ctx, keep)
	require.NoError(t, err)
	requireBound(got)

	// The argument of a call written inline in another call's argument.
	require.NoError(t, srv.Select(ctx, srv.Root(), &got,
		Selector{Field: "take", Args: []NamedInput{{Name: "in", Value: NewID[*transferTestValue](keep)}}},
	))
	frame, err := got.ResultCall()
	require.NoError(t, err)
	inline := frame.Args[0].Value.ResultRef.Call
	require.NotNil(t, inline)
	require.Equal(t, entry, inline.Args[0].Value.ResultRef.ResultID)

	require.Zero(t, decodes.Load())
}

// A call written inline that can't differ is named by its recipe, so a step
// over it gives the same value on every cache.
func TestCacheRecipeIDPureArgumentNamesOneValue(t *testing.T) {
	t.Parallel()

	seed := call.New().Append((&cacheTestObject{}).Type(), "seed")
	var values []digest.Digest
	for range 2 {
		w := newValueIDTest(t)
		joined := w.sel(w.sel(nil, "seed"), "join", NamedInput{Name: "other", Value: NewID[*cacheTestObject](seed)})
		require.Equal(t, 7007, joined.Self().Value)
		value, err := ValueDigest(w.ctx, joined)
		require.NoError(t, err)
		values = append(values, value)
		// The run that made it is no part of its name.
		w.requireSame(joined, w.join(w.sel(nil, "seed"), w.sel(nil, "seed")))
	}
	require.Equal(t, values[0], values[1])
}

// A value held when a call is written can stop being served before the call
// loads it. The load then fails: another run is never taken under its name.
func TestCacheRecipeIDArgumentNeverLoadsAnotherRun(t *testing.T) {
	t.Parallel()

	w := newValueIDTest(t)
	first, second := w.twoRuns()
	w.c.testBeforeServeRequirementRecheck = func(res *sharedResult) {
		if res == second.cacheSharedResult() {
			w.hide(second)
		}
	}
	_, err := first.Select(w.ctx, w.srv, Selector{Field: "join", Args: []NamedInput{
		{Name: "other", Value: NewID[*cacheTestObject](w.recipeID(second))},
	}})
	require.ErrorContains(t, err, "has not bound the session resources")

	w.c.testBeforeServeRequirementRecheck = nil
	w.show(second)
	require.Equal(t, 1002, w.join(first, second).Self().Value)
}

// Each ID of a list is taken as one ID is: a held recipe is its entry, beside a
// handle.
func TestCacheRecipeIDListArgument(t *testing.T) {
	t.Parallel()

	w := newValueIDTest(t)
	first, second := w.twoRuns()
	handle := func(res AnyResult) *call.ID {
		id, err := res.ID()
		require.NoError(t, err)
		return id
	}
	others := func(ids ...*call.ID) NamedInput {
		var list ArrayInput[ID[*cacheTestObject]]
		for _, id := range ids {
			list = append(list, NewID[*cacheTestObject](id))
		}
		return NamedInput{Name: "others", Value: list}
	}

	gathered := w.sel(first, "gather", others(handle(first), w.recipeID(second)))
	require.Equal(t, 1003, gathered.Self().Value)
	w.requireSame(gathered, w.sel(first, "gather", others(handle(first), handle(second))))
}
