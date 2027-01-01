package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
)

// rebindFixture is a module served from a Git revision that returns an object
// of its own type, and the objects such an object can hold.
type rebindFixture struct {
	t    testing.TB
	f    *moduleOwnershipTest
	ctx  context.Context
	sess string
	n    int
}

func newRebindFixture(t testing.TB) *rebindFixture {
	t.Helper()
	f := newModuleOwnershipTest(t)
	ctx := f.session("rebind")
	md, err := engine.ClientMetadataFromContext(ctx)
	require.NoError(t, err)
	return &rebindFixture{t: t, f: f, ctx: ctx, sess: md.SessionID}
}

// hook is the hook of a function of mod that returns an object of mod, as a
// constructor of a module does.
func (r *rebindFixture) hook(mod dagql.ObjectResult[*Module]) *moduleReadHook {
	return &moduleReadHook{fn: &ModuleFunction{
		mod:        mod,
		metadata:   &Function{},
		returnType: &ModuleObjectType{mod: mod, typeDef: mod.Self().ObjectDefs[0].Self().AsObject.Value.Self()},
	}}
}

// object is an object of mod, holding fields, that no cache holds: what a
// function returns, and what a record keeps.
func (r *rebindFixture) object(mod dagql.ObjectResult[*Module], fields map[string]any) dagql.ObjectResult[*ModuleObject] {
	r.t.Helper()
	r.n++
	def := mod.Self().ObjectDefs[0].Self().AsObject.Value.Self()
	obj := &ModuleObject{Module: mod, TypeDef: def, Fields: fields}
	res, err := dagql.NewObjectResultForCall(obj, r.f.dag, moduleObjectTestSyntheticCall(fmt.Sprintf("rebind-%s-%d", def.Name, r.n), obj))
	require.NoError(r.t, err)
	return res
}

// published is an object of mod, with no fields, that the cache holds: a result
// that another object holds a field of.
func (r *rebindFixture) published(mod dagql.ObjectResult[*Module]) dagql.ObjectResult[*ModuleObject] {
	r.t.Helper()
	return r.publish(r.object(mod, map[string]any{}))
}

// publish is detached as a result the cache holds.
func (r *rebindFixture) publish(detached dagql.ObjectResult[*ModuleObject]) dagql.ObjectResult[*ModuleObject] {
	r.t.Helper()
	call, err := detached.ResultCall()
	require.NoError(r.t, err)
	res, err := r.f.cache.GetOrInitCall(r.ctx, r.sess, r.f.dag, &dagql.CallRequest{ResultCall: call}, dagql.ValueFunc(detached))
	require.NoError(r.t, err)
	out, ok := res.(dagql.ObjectResult[*ModuleObject])
	require.True(r.t, ok)
	return out
}

// workspace is a workspace result that the cache holds, as a function that
// calls currentWorkspace holds one.
func (r *rebindFixture) workspace() dagql.AnyResult {
	r.t.Helper()
	return r.workspaceWith(&Workspace{})
}

// workspaceWith is ws as a result that the cache holds.
func (r *rebindFixture) workspaceWith(ws *Workspace) dagql.AnyResult {
	r.t.Helper()
	r.n++
	call := moduleObjectTestSyntheticCall(fmt.Sprintf("rebind-workspace-%d", r.n), ws)
	detached, err := dagql.NewResultForCall(ws, call)
	require.NoError(r.t, err)
	res, err := r.f.cache.GetOrInitCall(r.ctx, r.sess, r.f.dag, &dagql.CallRequest{ResultCall: call}, dagql.ValueFunc(detached))
	require.NoError(r.t, err)
	return res
}

// moduleOf is the module of the name at a revision, whose types are installed
// once.
func (r *rebindFixture) moduleOf(name, revision string, installed map[string]bool) dagql.ObjectResult[*Module] {
	r.t.Helper()
	mod := r.f.module(r.ctx, name, moduleOwnershipModuleOpts{git: true, revision: revision})
	if !installed[name] {
		installed[name] = true
		r.f.install(r.ctx, r.f.dag, mod)
	}
	return mod
}

// rebindPlaces is what the plan has a place for: a result, and its place.
type rebindPlaces []struct {
	res dagql.AnyResult
	ref dagql.ReadStepRef
}

func (p rebindPlaces) place(t *testing.T) func(dagql.AnyResult) (dagql.ReadStepRef, bool) {
	return func(res dagql.AnyResult) (dagql.ReadStepRef, bool) {
		// a result no cache holds has no number, and so no place
		if id, err := res.ID(); err != nil || id == nil || id.EngineResultID() == 0 {
			return dagql.ReadStepRef{}, false
		}
		for _, held := range p {
			if resultID(t, held.res) == resultID(t, res) {
				return held.ref, true
			}
		}
		return dagql.ReadStepRef{}, false
	}
}

func holdsNothing(dagql.AnyResult) bool { return false }

// An object a function of a module returned is made again for a call at
// another commit: the object of that commit's module, with the results the
// plan makes again where the object holds results of the first commit. What the
// object holds that the plan has no place for stays as it was.
func TestAnObjectIsRebuiltForACallAtAnotherCommit(t *testing.T) {
	t.Parallel()
	r := newRebindFixture(t)
	installed := map[string]bool{}
	first := r.moduleOf("holder", "one", installed)
	second := r.moduleOf("holder", "two", installed)
	dep := r.moduleOf("dep", "same", installed)

	depA, depB := r.published(dep), r.published(dep)
	listed, listedB := r.published(dep), r.published(dep)
	input, inputB := r.published(dep), r.published(dep)
	recorded := r.object(first, map[string]any{
		"dep":   depA,
		"input": input,
		"name":  "holder",
		"empty": "",
		"count": float64(3),
		"nested": map[string]any{
			"items": []any{"x", listed},
			"plain": json.Number("4"),
		},
	})

	places := rebindPlaces{
		{res: depA, ref: dagql.ReadStepRef{Kind: dagql.ReadRefStep, Index: 2}},
		{res: listed, ref: dagql.ReadStepRef{Kind: dagql.ReadRefSlot, Index: 1}},
		{res: input, ref: dagql.ReadStepRef{Kind: dagql.ReadRefInput, Index: 1}},
	}
	ret, err := r.hook(first).Returned(r.ctx, recorded, holdsNothing, places.place(t))
	require.NoError(t, err)
	require.True(t, ret.Reusable)
	require.True(t, ret.Rebind)
	// the places are in the order the fields are walked: by key
	require.Equal(t, []dagql.ReadStepRef{places[0].ref, places[2].ref, places[1].ref}, ret.Refs)
	require.NotEmpty(t, ret.Binding)

	// at the other commit the plan has other results for the places
	at := func(ref dagql.ReadStepRef) (dagql.AnyResult, error) {
		switch ref {
		case places[0].ref:
			return depB, nil
		case places[1].ref:
			return listedB, nil
		case places[2].ref:
			return inputB, nil
		default:
			return nil, fmt.Errorf("no place %v", ref)
		}
	}
	hook := r.hook(second)
	call := moduleObjectTestSyntheticCall("rebound", recorded.Self())
	res, err := r.f.cache.GetOrInitCall(r.ctx, r.sess, r.f.dag, &dagql.CallRequest{ResultCall: call}, func(ctx context.Context) (dagql.AnyResult, error) {
		return hook.Rebind(ctx, nil, ret, recorded, at)
	})
	require.NoError(t, err)
	rebuilt, ok := dagql.UnwrapAs[*ModuleObject](res)
	require.True(t, ok)

	require.Equal(t, resultID(t, second), resultID(t, rebuilt.Module), "the object is of the module of the call's commit")
	require.Equal(t, second.Self().ObjectDefs[0].Self().AsObject.Value.Self(), rebuilt.TypeDef)
	require.Equal(t, resultID(t, depB), resultID(t, rebuilt.Fields["dep"].(dagql.AnyResult)))
	require.Equal(t, resultID(t, inputB), resultID(t, rebuilt.Fields["input"].(dagql.AnyResult)))
	require.Equal(t, "holder", rebuilt.Fields["name"])
	require.Equal(t, "", rebuilt.Fields["empty"])
	require.Equal(t, float64(3), rebuilt.Fields["count"])
	nested := rebuilt.Fields["nested"].(map[string]any)
	items := nested["items"].([]any)
	require.Equal(t, "x", items[0])
	require.Equal(t, resultID(t, listedB), resultID(t, items[1].(dagql.AnyResult)))
	require.Equal(t, json.Number("4"), nested["plain"])

	// a call that has what the object holds in each place, and its module, is given it
	res, err = r.hook(first).Rebind(r.ctx, nil, ret, recorded, func(ref dagql.ReadStepRef) (dagql.AnyResult, error) {
		for _, held := range places {
			if held.ref == ref {
				return held.res, nil
			}
		}
		return nil, fmt.Errorf("no place %v", ref)
	})
	require.NoError(t, err)
	require.Same(t, recorded.Self(), res.Unwrap())

	// the object the record holds is left as it was
	old := recorded.Self()
	require.Equal(t, resultID(t, first), resultID(t, old.Module))
	require.Equal(t, resultID(t, depA), resultID(t, old.Fields["dep"].(dagql.AnyResult)))
	require.Equal(t, resultID(t, input), resultID(t, old.Fields["input"].(dagql.AnyResult)))
	require.Equal(t, resultID(t, listed), resultID(t, old.Fields["nested"].(map[string]any)["items"].([]any)[1].(dagql.AnyResult)))
}

// An object is made again only if the plan can: it holds nothing that carries
// the commit that the plan has no place for, and is no more than its module and
// its fields.
func TestAnObjectIsNotRebuiltWhereThePlanCannotMakeItAgain(t *testing.T) {
	t.Parallel()
	r := newRebindFixture(t)
	installed := map[string]bool{}
	mod := r.moduleOf("holder", "one", installed)
	// the same module at another commit, whose object has the same type
	later := r.moduleOf("holder", "two", installed)
	other := r.moduleOf("other", "one", installed)
	dep := r.moduleOf("dep", "same", installed)
	plain, err := dagql.NewResultForCall(dagql.NewInt(1), moduleObjectTestSyntheticCall("rebind-plain", dagql.NewInt(1)))
	require.NoError(t, err)

	placed, unplaced := r.published(dep), r.published(dep)
	placedWS, unplacedWS := r.workspace(), r.workspace()
	places := rebindPlaces{
		{res: placed, ref: dagql.ReadStepRef{Kind: dagql.ReadRefStep, Index: 0}},
		{res: placedWS, ref: dagql.ReadStepRef{Kind: dagql.ReadRefStep, Index: 1}},
	}
	placedID, err := placed.ID()
	require.NoError(t, err)
	stringID, err := placedID.Encode()
	require.NoError(t, err)
	recipeID, err := placed.RecipeID(r.ctx)
	require.NoError(t, err)
	recipeString, err := recipeID.Encode()
	require.NoError(t, err)

	withView := r.object(mod, map[string]any{})
	withView.Self().ArtifactView = &ArtifactView{}

	for _, tc := range []struct {
		name string
		obj  dagql.ObjectResult[*ModuleObject]
		hook *moduleReadHook
		// refs is how many results of the plan the copy is made from, where
		// there is one
		refs    int
		rebuilt bool
	}{
		{name: "a placed result", obj: r.object(mod, map[string]any{"dep": placed}), hook: r.hook(mod), refs: 1, rebuilt: true},
		{name: "a workspace the plan has a place for", obj: r.object(mod, map[string]any{"ws": placedWS}), hook: r.hook(mod), refs: 1, rebuilt: true},
		// the cache keeps a result for each call that made a workspace, and the
		// one an object holds need not be one the function made
		{name: "a workspace the plan has no place for", obj: r.object(mod, map[string]any{"ws": unplacedWS}), hook: r.hook(mod)},
		{name: "a workspace in a list the plan has no place for", obj: r.object(mod, map[string]any{"wss": []any{unplacedWS}}), hook: r.hook(mod)},
		{name: "no result at all", obj: r.object(mod, map[string]any{"name": "holder", "n": float64(1)}), hook: r.hook(mod), rebuilt: true},
		{name: "a field that is an empty string", obj: r.object(mod, map[string]any{"name": ""}), hook: r.hook(mod), rebuilt: true},
		{name: "a result of no commit that the plan has no place for", obj: r.object(mod, map[string]any{"kept": plain}), hook: r.hook(mod), rebuilt: true},
		{name: "a module object the plan has no place for", obj: r.object(mod, map[string]any{"dep": unplaced, "placed": placed}), hook: r.hook(mod)},
		{name: "a module object nested where the plan has no place for it", obj: r.object(mod, map[string]any{"deps": map[string]any{"list": []any{unplaced}}}), hook: r.hook(mod)},
		{name: "an ID of a result that is a handle", obj: r.object(mod, map[string]any{"dep": stringID}), hook: r.hook(mod)},
		{name: "an ID of a result that is a recipe", obj: r.object(mod, map[string]any{"dep": recipeString}), hook: r.hook(mod)},
		{name: "an object of another module", obj: r.object(other, map[string]any{}), hook: r.hook(mod)},
		{name: "an object of a module that is not the function's", obj: r.object(mod, map[string]any{}), hook: r.hook(other)},
		{name: "an object of the function's module at another commit", obj: r.object(mod, map[string]any{}), hook: r.hook(later)},
		{name: "an object with an artifact view", obj: withView, hook: r.hook(mod)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ret, err := tc.hook.Returned(r.ctx, tc.obj, holdsNothing, places.place(t))
			require.NoError(t, err)
			require.Equal(t, tc.rebuilt, ret.Reusable)
			require.Equal(t, tc.rebuilt, ret.Rebind)
			require.Len(t, ret.Refs, tc.refs)
		})
	}

	t.Run("a function that returns no object of its module", func(t *testing.T) {
		hook := r.hook(mod)
		hook.fn.returnType = &PrimitiveType{}
		ret, err := hook.Returned(r.ctx, r.object(mod, map[string]any{}), holdsNothing, places.place(t))
		require.NoError(t, err)
		require.False(t, ret.Reusable)
	})
}

// Anything but an object of the function's module is a result as it is
// returned: it is given as it is unless it holds the commit.
func TestAResultThatIsNoModuleObjectIsGivenAsItIs(t *testing.T) {
	t.Parallel()
	r := newRebindFixture(t)
	installed := map[string]bool{}
	mod := r.moduleOf("holder", "one", installed)
	hook := r.hook(mod)
	num, err := dagql.NewResultForCall(dagql.NewInt(1), moduleObjectTestSyntheticCall("rebind-int", dagql.NewInt(1)))
	require.NoError(t, err)

	ret, err := hook.Returned(r.ctx, num, holdsNothing, rebindPlaces(nil).place(t))
	require.NoError(t, err)
	require.Equal(t, dagql.ReadReturn{Reusable: true}, ret)

	ret, err = hook.Returned(r.ctx, num, func(dagql.AnyResult) bool { return true }, rebindPlaces(nil).place(t))
	require.NoError(t, err)
	require.Equal(t, dagql.ReadReturn{}, ret)

	// a workspace is the commit, whether or not the collector knows the result
	// by its number
	ret, err = hook.Returned(r.ctx, r.workspace(), holdsNothing, rebindPlaces(nil).place(t))
	require.NoError(t, err)
	require.Equal(t, dagql.ReadReturn{}, ret)
}

// An object that holds no result at all is rebuilt as well, with the module of
// the call: the object the record holds names the module of the commit it was
// made at.
func TestAnObjectThatHoldsNoResultIsRebuiltWithTheModuleOfTheCall(t *testing.T) {
	t.Parallel()
	r := newRebindFixture(t)
	installed := map[string]bool{}
	first := r.moduleOf("holder", "one", installed)
	second := r.moduleOf("holder", "two", installed)
	recorded := r.object(first, map[string]any{"name": "holder"})

	ret, err := r.hook(first).Returned(r.ctx, recorded, holdsNothing, rebindPlaces(nil).place(t))
	require.NoError(t, err)
	require.Equal(t, dagql.ReadReturn{Reusable: true, Rebind: true, Binding: ret.Binding}, ret)

	hook := r.hook(second)
	call := moduleObjectTestSyntheticCall("rebound", recorded.Self())
	res, err := r.f.cache.GetOrInitCall(r.ctx, r.sess, r.f.dag, &dagql.CallRequest{ResultCall: call}, func(ctx context.Context) (dagql.AnyResult, error) {
		return hook.Rebind(ctx, nil, ret, recorded, func(ref dagql.ReadStepRef) (dagql.AnyResult, error) {
			return nil, fmt.Errorf("no place was asked for, got %v", ref)
		})
	})
	require.NoError(t, err)
	rebuilt, ok := dagql.UnwrapAs[*ModuleObject](res)
	require.True(t, ok)
	require.Equal(t, resultID(t, second), resultID(t, rebuilt.Module))
	require.Equal(t, "holder", rebuilt.Fields["name"])
	require.Equal(t, resultID(t, first), resultID(t, recorded.Self().Module), "the record's object is left as it was")
}

// A method of one type of a module may return another type of it: the object a
// call is given is of the type the function returns, which is the type of the
// object the record holds.
func TestARebuiltObjectIsOfTheTypeTheFunctionReturns(t *testing.T) {
	t.Parallel()
	r := newRebindFixture(t)
	installed := map[string]bool{}
	first := r.moduleOf("holder", "one", installed)
	second := r.moduleOf("holder", "two", installed)
	firstSibling := &ObjectTypeDef{Name: "Sibling", OriginalName: "Sibling"}
	secondSibling := &ObjectTypeDef{Name: "Sibling", OriginalName: "Sibling"}
	hookOf := func(mod dagql.ObjectResult[*Module], typeDef *ObjectTypeDef) *moduleReadHook {
		return &moduleReadHook{fn: &ModuleFunction{
			mod:        mod,
			metadata:   &Function{},
			objDef:     mod.Self().ObjectDefs[0].Self().AsObject.Value.Self(),
			returnType: &ModuleObjectType{mod: mod, typeDef: typeDef},
		}}
	}
	obj := &ModuleObject{Module: first, TypeDef: firstSibling, Fields: map[string]any{}}
	recorded, err := dagql.NewResultForCall(obj, moduleObjectTestSyntheticCall("rebind-sibling", obj))
	require.NoError(t, err)

	ret, err := hookOf(first, firstSibling).Returned(r.ctx, recorded, holdsNothing, rebindPlaces(nil).place(t))
	require.NoError(t, err)
	require.True(t, ret.Rebind)

	// an object of the type the function does not return is not rebuilt
	ret2, err := hookOf(first, first.Self().ObjectDefs[0].Self().AsObject.Value.Self()).Returned(r.ctx, recorded, holdsNothing, rebindPlaces(nil).place(t))
	require.NoError(t, err)
	require.False(t, ret2.Reusable)

	hook := hookOf(second, secondSibling)
	call := moduleObjectTestSyntheticCall("rebound-sibling", obj)
	res, err := r.f.cache.GetOrInitCall(r.ctx, r.sess, r.f.dag, &dagql.CallRequest{ResultCall: call}, func(ctx context.Context) (dagql.AnyResult, error) {
		return hook.Rebind(ctx, nil, ret, recorded, func(dagql.ReadStepRef) (dagql.AnyResult, error) {
			return nil, errors.New("no place was asked for")
		})
	})
	require.NoError(t, err)
	rebuilt, ok := dagql.UnwrapAs[*ModuleObject](res)
	require.True(t, ok)
	require.Same(t, secondSibling, rebuilt.TypeDef, "the type the function returns, and not the type it is a method of")
	require.Equal(t, resultID(t, second), resultID(t, rebuilt.Module))
}
