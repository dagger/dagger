package core

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/remotecache/protocoltest"
	"github.com/dagger/dagger/engine/snapshots/config"
	"github.com/dagger/dagger/util/hashutil"
)

// workspaceOfSource is a workspace of the source, as a result that the cache
// holds.
func (r *rebindFixture) workspaceOfSource(src WorkspaceSource) dagql.AnyResult {
	r.t.Helper()
	ws := &Workspace{}
	ws.SetSource(src)
	return r.workspaceWith(ws)
}

func overlayOn(src WorkspaceSource) WorkspaceSource {
	return NewWorkspaceSourceOverlay(src, []string{"a.txt"}, nil, dagql.ObjectResult[*Changeset]{})
}

// A call that is given a workspace is keyed by what the workspace is: the
// commit itself when it reads a Git tree, which a plan makes its calls on, any
// other content as an input that is the same where the content is, and no
// record when its files are a client's.
func TestAWorkspaceArgumentIsKeyedByWhatItReads(t *testing.T) {
	t.Parallel()
	r := newRebindFixture(t)
	git := func() dagql.AnyResult { return r.workspaceOfSource(&WorkspaceSourceGitRef{}) }
	directory := func() dagql.AnyResult { return r.workspaceOfSource(&WorkspaceSourceDirectory{}) }
	host := func() dagql.AnyResult { return r.workspaceOfSource(NewWorkspaceSourceClientLocal("/src")) }

	// key is what a call that is given the workspaces, in order, is keyed by.
	type keyed struct {
		digest  string
		inputs  []dagql.ReadPlanInput
		slots   []dagql.AnyResult
		keyable bool
	}
	key := func(args ...dagql.AnyResult) keyed {
		t.Helper()
		base := hashutil.NewHasher()
		out := keyed{keyable: true}
		for _, res := range args {
			ws, ok := dagql.UnwrapAs[*Workspace](res)
			require.True(t, ok)
			if out.inputs, out.slots, out.keyable = keyWorkspaceArg(base, out.inputs, out.slots, res, ws); !out.keyable {
				base.Close()
				return out
			}
		}
		out.digest = base.DigestAndClose()
		return out
	}

	for _, tc := range []struct {
		name   string
		ws     dagql.AnyResult
		slot   bool
		input  bool
		reject bool
	}{
		{name: "a Git ref", ws: git(), slot: true},
		{name: "edits on a Git ref", ws: r.workspaceOfSource(overlayOn(&WorkspaceSourceGitRef{})), slot: true},
		{name: "a directory of the engine", ws: directory(), input: true},
		{name: "edits on a directory of the engine", ws: r.workspaceOfSource(overlayOn(&WorkspaceSourceDirectory{})), input: true},
		{name: "a checkout on the client's disk", ws: host(), reject: true},
		{name: "edits on a checkout on the client's disk", ws: r.workspaceOfSource(overlayOn(NewWorkspaceSourceClientLocal("/src"))), reject: true},
		{name: "no source", ws: r.workspace(), reject: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := key(tc.ws)
			require.Equal(t, !tc.reject, got.keyable)
			require.Len(t, got.slots, map[bool]int{true: 1, false: 0}[tc.slot])
			require.Len(t, got.inputs, map[bool]int{true: 1, false: 0}[tc.input])
			if tc.slot {
				require.Equal(t, resultID(t, tc.ws), resultID(t, got.slots[0]))
			}
			if tc.input {
				require.Equal(t, resultID(t, tc.ws), resultID(t, got.inputs[0].Result))
			}
		})
	}

	// A call that is given a checkout of the client's disk is no record's,
	// whatever else it is given.
	require.False(t, key(git(), host()).keyable)
	require.False(t, key(host(), git()).keyable)

	// One workspace given twice is one slot, and each argument hashes its
	// number: a record made with one workspace in two arguments is not given a
	// call with two, since what the function read through the one would be
	// read through the other.
	one, other := git(), git()
	aliased, distinct := key(one, one), key(one, other)
	require.Len(t, aliased.slots, 1)
	require.Len(t, distinct.slots, 2)
	require.NotEqual(t, aliased.digest, distinct.digest)
	require.NotEqual(t, aliased.digest, key(one).digest)
	// the commit a call is at is no part of its key
	require.Equal(t, key(one, other).digest, key(git(), git()).digest)
	require.Equal(t, key(one, one).digest, key(other, other).digest)
	// a slot and an input are different arguments
	require.NotEqual(t, key(git()).digest, key(directory()).digest)
}

// A rebuilt object is given a content digest as the function's own return is: of
// what it holds alone, for a function given a workspace, so that a call at
// another commit is given an object whose content carries that commit, and of
// what it holds and its call, for any other.
func TestARebuiltObjectOfAFunctionGivenAWorkspaceCarriesTheContentOfItsCommit(t *testing.T) {
	t.Parallel()
	r := newRebindFixture(t)
	installed := map[string]bool{}
	first := r.moduleOf("holder", "one", installed)
	second := r.moduleOf("holder", "two", installed)
	wsA, wsB := r.workspaceOfSource(&WorkspaceSourceGitRef{}), r.workspaceOfSource(&WorkspaceSourceGitRef{})

	wsType := newTypeDefDetachedResult(t, r.f.dag, "rebind-ws-type", (&TypeDef{}).WithObject(
		newTypeDefDetachedResult(t, r.f.dag, "rebind-ws-def", &ObjectTypeDef{Name: "Workspace"})))
	givenWorkspace := r.hook(second)
	givenWorkspace.fn.metadata = &Function{Args: dagql.ObjectResultArray[*FunctionArg]{
		newTypeDefDetachedResult(t, r.f.dag, "rebind-ws-arg", &FunctionArg{Name: "ws", TypeDef: wsType}),
	}}
	require.True(t, givenWorkspace.fn.hasWorkspaceArgs())
	givesNone := r.hook(second)
	require.False(t, givesNone.fn.hasWorkspaceArgs())

	recorded := r.object(first, map[string]any{"ws": wsA})
	places := rebindPlaces{{res: wsA, ref: dagql.ReadStepRef{Kind: dagql.ReadRefSlot, Index: 0}}}
	ret, err := r.hook(first).Returned(r.ctx, recorded, holdsNothing, places.place(t))
	require.NoError(t, err)
	require.True(t, ret.Reusable)
	require.True(t, ret.Rebind)
	require.Len(t, ret.Refs, 1)

	rebuild := func(hook *moduleReadHook, ws dagql.AnyResult, name string) dagql.AnyResult {
		t.Helper()
		call := moduleObjectTestSyntheticCall(name, recorded.Self())
		res, err := r.f.cache.GetOrInitCall(r.ctx, r.sess, r.f.dag, &dagql.CallRequest{ResultCall: call}, func(ctx context.Context) (dagql.AnyResult, error) {
			return hook.Rebind(ctx, nil, ret, recorded, func(dagql.ReadStepRef) (dagql.AnyResult, error) { return ws, nil })
		})
		require.NoError(t, err)
		return res
	}
	digestOf := func(res dagql.AnyResult) string {
		t.Helper()
		call, err := res.ResultCall()
		require.NoError(t, err)
		dgst, err := call.ContentPreferredDigest(r.ctx)
		require.NoError(t, err)
		return dgst.String()
	}

	atB := rebuild(givenWorkspace, wsB, "rebound-b")
	// the object the function itself returns at that commit
	own := r.object(second, map[string]any{"ws": wsB})
	ownWithDigest, err := givenWorkspace.fn.withReturnedContentDigest(r.ctx, own)
	require.NoError(t, err)
	require.Equal(t, digestOf(ownWithDigest), digestOf(atB), "the copy is the content the function's own return is")

	// at the commit of the record, the same
	atA := rebuild(givenWorkspace, wsA, "rebound-a")
	require.NotEqual(t, digestOf(atA), digestOf(atB), "the commit is in the content of the copy")

	// a function that is given no workspace names the object by its call too
	none := rebuild(givesNone, wsB, "rebound-none")
	require.NotEqual(t, digestOf(ownWithDigest), digestOf(none))
	noneOwn, err := givesNone.fn.withReturnedContentDigest(r.ctx, own)
	require.NoError(t, err)
	require.NotEqual(t, digestOf(own), digestOf(noneOwn), "a content digest is set")
	require.NotEqual(t, digestOf(ownWithDigest), digestOf(noneOwn), "of the call as well as the content")
}

// Two runs of one call that returned the same content made one value: calls over
// either find the other's. Two calls that returned the same content did not, and
// neither did one call that returned different content. A value with content
// that can't be collected gets no digest at all.
func TestAReturnedObjectIsNamedByItsContentAndItsCall(t *testing.T) {
	t.Parallel()
	r := newRebindFixture(t)
	mod := r.moduleOf("holder", "one", map[string]bool{})
	fn := r.hook(mod).fn
	def := mod.Self().ObjectDefs[0].Self().AsObject.Value.Self()

	named := func(call string, fields map[string]any) string {
		t.Helper()
		obj := &ModuleObject{Module: mod, TypeDef: def, Fields: fields}
		res, err := dagql.NewObjectResultForCall(obj, r.f.dag, moduleObjectTestSyntheticCall(call, obj))
		require.NoError(t, err)
		out, err := fn.withReturnedContentDigest(r.ctx, res)
		require.NoError(t, err)
		frame, err := out.ResultCall()
		require.NoError(t, err)
		return frame.ContentDigest().String()
	}
	one := map[string]any{"name": "one"}

	require.NotEmpty(t, named("make", one))
	require.Equal(t, named("make", one), named("make", one))
	require.NotEqual(t, named("make", one), named("other", one))
	require.NotEqual(t, named("make", one), named("make", map[string]any{"name": "two"}))
	// two strings that are no ID, but decode to an empty one
	require.NotEqual(t, named("make", map[string]any{"name": "EAE="}), named("make", map[string]any{"name": "EAI="}))

	// a reference to a result the cache doesn't hold can't be collected
	gone := call.NewEngineResultID(1<<40, call.NewType((&ModuleObject{Module: mod, TypeDef: def}).Type()))
	require.Empty(t, named("make", map[string]any{"name": "one", "held": gone}))
}

// Two runs of one call are one call for the name of what it returns only where
// its inputs hold the same. An input with a content digest counts by it. One
// without counts by the run that made it: another run of its own call can have
// made something else.
func TestAReturnedObjectIsNamedByWhatItsCallsInputsHold(t *testing.T) {
	t.Parallel()

	// named is the name of an object that an engine of its own made by one call
	// over one input, which has the content digest input, if any.
	named := func(input digest.Digest) string {
		t.Helper()
		r := newRebindFixture(t)
		mod := r.moduleOf("holder", "one", map[string]bool{})
		over := r.published(mod)
		if input != "" {
			var err error
			over, err = over.WithContentDigest(r.ctx, input)
			require.NoError(t, err)
		}
		obj := &ModuleObject{Module: mod, TypeDef: mod.Self().ObjectDefs[0].Self().AsObject.Value.Self(), Fields: map[string]any{"name": "one"}}
		made := moduleObjectTestSyntheticCall("make", obj)
		made.Receiver = &dagql.ResultCallRef{ResultID: resultID(t, over)}
		res, err := dagql.NewObjectResultForCall(obj, r.f.dag, made)
		require.NoError(t, err)
		out, err := r.hook(mod).fn.withReturnedContentDigest(r.ctx, res)
		require.NoError(t, err)
		frame, err := out.ResultCall()
		require.NoError(t, err)
		require.NotEmpty(t, frame.ContentDigest())
		return frame.ContentDigest().String()
	}
	one, two := digest.FromString("one"), digest.FromString("two")

	require.Equal(t, named(one), named(one), "two runs of the input that hold the same")
	require.NotEqual(t, named(one), named(two), "two runs of the input that don't")
	require.NotEqual(t, named(""), named(""), "two runs of the input that nothing says are equal")
}

// Two engines call one constructor under two recipes: the module rows differ,
// and their implementation and arguments don't. The object each made is named
// by the call both are, so a call over either finds what was computed over the
// other, where the content is the same. So is an object that a function returns
// over the constructor's, while the constructors' hold the same.
func TestAReturnedObjectIsNamedAlikeThroughModulesOfOneImplementation(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		second JSON
		// copied is whether the object is what a function returns over the
		// constructor's. That function returns the same on both engines.
		copied bool
		runs   int
	}{
		"the same content":                    {runs: 1},
		"different content":                   {second: JSON(`{"message":"another"}`), runs: 2},
		"a copy of an object that is equal":   {copied: true, runs: 2},
		"a copy of an object that is another": {copied: true, second: JSON(`{"message":"another"}`), runs: 3},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// construct calls the constructor on an engine of its own, under a
			// recipe of its own.
			construct := func(session string, returns JSON) (*moduleOwnershipTest, context.Context, dagql.ObjectResult[*ModuleObject]) {
				f := newModuleOwnershipTest(t)
				f.runtime.newResult = returns
				ctx := f.session(session)
				mod := f.module(ctx, "example", moduleOwnershipModuleOpts{explicitConstructor: true, sourceAlone: true})
				f.install(ctx, f.dag, mod)
				var obj dagql.ObjectResult[*ModuleObject]
				require.NoError(t, f.dag.Select(ctx, f.dag.Root(), &obj, dagql.Selector{Field: "example"}))
				require.Equal(t, 1, f.runtime.constructed())
				if tc.copied {
					made := obj
					require.NoError(t, f.dag.Select(ctx, made, &obj, dagql.Selector{Field: "copy"}))
				}
				return f, ctx, obj
			}
			check := func(f *moduleOwnershipTest, ctx context.Context, obj dagql.ObjectResult[*ModuleObject]) dagql.AnyResult {
				var out dagql.AnyResult
				require.NoError(t, f.dag.Select(ctx, obj, &out, dagql.Selector{
					Field: "check",
					Args:  []dagql.NamedInput{{Name: "label", Value: dagql.String("x")}},
				}))
				return out
			}

			first, firstCtx, firstObj := construct("first", nil)
			out := check(first, firstCtx, firstObj)
			var bundle dagql.ValueBundle
			require.NoError(t, first.cache.WithExportedValues(firstCtx, dagql.ValueSelection{Roots: []dagql.AnyResult{out}}, config.RefConfig{}, func(_ context.Context, exported *dagql.ExportedValues) error {
				bundle = exported.Bundle
				return nil
			}))

			second, secondCtx, secondObj := construct("second", tc.second)
			firstCall, err := firstObj.ResultCall()
			require.NoError(t, err)
			secondCall, err := secondObj.ResultCall()
			require.NoError(t, err)
			firstRecipe, err := firstCall.RecipeDigest(firstCtx)
			require.NoError(t, err)
			secondRecipe, err := secondCall.RecipeDigest(secondCtx)
			require.NoError(t, err)
			require.NotEqual(t, firstRecipe, secondRecipe)

			_, err = second.cache.MergeValues(secondCtx, dagql.CloudCacheID, protocoltest.Download(bundle))
			require.NoError(t, err)
			check(second, secondCtx, secondObj)
			require.Len(t, second.runtime.executed(), tc.runs, "the constructor, copy where it was called, and check where it ran")
		})
	}
}

// A function given a workspace names what it returns by its content alone, and
// one it can't collect is returned with no name, not failed.
func TestAWorkspaceFunctionReturnsWhatItCantCollect(t *testing.T) {
	t.Parallel()
	r := newRebindFixture(t)
	mod := r.moduleOf("holder", "one", map[string]bool{})
	fn := r.hook(mod).fn
	def := mod.Self().ObjectDefs[0].Self().AsObject.Value.Self()
	wsType := newTypeDefDetachedResult(t, r.f.dag, "uncollected-ws-type", (&TypeDef{}).WithObject(
		newTypeDefDetachedResult(t, r.f.dag, "uncollected-ws-def", &ObjectTypeDef{Name: "Workspace"})))
	fn.metadata = &Function{Args: dagql.ObjectResultArray[*FunctionArg]{
		newTypeDefDetachedResult(t, r.f.dag, "uncollected-ws-arg", &FunctionArg{Name: "ws", TypeDef: wsType}),
	}}
	require.True(t, fn.hasWorkspaceArgs())

	named := func(call string, fields map[string]any) string {
		t.Helper()
		obj := &ModuleObject{Module: mod, TypeDef: def, Fields: fields}
		res, err := dagql.NewObjectResultForCall(obj, r.f.dag, moduleObjectTestSyntheticCall(call, obj))
		require.NoError(t, err)
		out, err := fn.withReturnedContentDigest(r.ctx, res)
		require.NoError(t, err)
		frame, err := out.ResultCall()
		require.NoError(t, err)
		return frame.ContentDigest().String()
	}
	one := map[string]any{"name": "one"}

	require.NotEmpty(t, named("make", one))
	require.Equal(t, named("make", one), named("other", one), "the content alone")
	gone := call.NewEngineResultID(1<<40, call.NewType((&ModuleObject{Module: mod, TypeDef: def}).Type()))
	require.Empty(t, named("make", map[string]any{"name": "one", "held": gone}))
}

// An object that many places hold is collected once. Each of this chain holds
// the one before twice, which is 2^64 walks of the first for a walk per place.
// So is one of a call's receiver, whose collection keeps places as well.
func TestCollectContentWalksASharedObjectOnce(t *testing.T) {
	t.Parallel()
	r := newRebindFixture(t)
	mod := r.moduleOf("holder", "one", map[string]bool{})
	def := mod.Self().ObjectDefs[0].Self().AsObject.Value.Self()
	held := r.published(mod)
	for range 64 {
		id, err := held.ID()
		require.NoError(t, err)
		encoded, err := id.Encode()
		require.NoError(t, err)
		held = r.publish(r.object(mod, map[string]any{"left": encoded, "right": encoded}))
	}

	done := make(chan error, 1)
	go func() {
		walk := func(places *heldObjects) error {
			content := NewCollectedContent(new(dagql.HeldDigests))
			content.held = places
			return (&ModuleObjectType{mod: mod, typeDef: def}).CollectContent(r.ctx, held, content)
		}
		done <- errors.Join(walk(nil), walk(&heldObjects{}))
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Minute):
		t.Fatal("the walk doubles at each object")
	}
}
