package core

import (
	"fmt"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
)

// A receiver that keeps an object of another module served from a revision is
// the same content at two commits when the object's fields are, and its
// module's code is: the call that made the object names the commit, which its
// content does not. Collected as the hook of the receiver's functions does
// (CollectedContent.held), the object is also a place of the call's plan, in
// the order the receiver's fields are met.
func TestAnObjectOfAnotherRevisionModuleIsCollectedAsAPlace(t *testing.T) {
	t.Parallel()
	f := newModuleOwnershipTest(t)
	ctx := f.session("held")
	md, err := engine.ClientMetadataFromContext(ctx)
	require.NoError(t, err)

	installed := map[string]bool{}
	made := 0
	publish := func(obj *ModuleObject) dagql.ObjectResult[*ModuleObject] {
		t.Helper()
		made++
		call := moduleObjectTestSyntheticCall(fmt.Sprintf("held-%s-%d", obj.TypeDef.Name, made), obj)
		detached, err := dagql.NewObjectResultForCall(obj, f.dag, call)
		require.NoError(t, err)
		res, err := f.cache.GetOrInitCall(ctx, md.SessionID, f.dag, &dagql.CallRequest{ResultCall: call}, dagql.ValueFunc(detached))
		require.NoError(t, err)
		out, ok := res.(dagql.ObjectResult[*ModuleObject])
		require.True(t, ok)
		return out
	}
	type collected struct {
		digest digest.Digest
		held   []dagql.AnyResult
		dep    dagql.AnyResult
	}
	// collect collects a holder object that keeps a fresh object of a module
	// whose code is that of the revision, as the hook of the holder's functions
	// does.
	collect := func(revision string, held bool) collected {
		t.Helper()
		dep := f.module(ctx, "dep", moduleOwnershipModuleOpts{git: true, revision: revision})
		holder := f.module(ctx, "holder", moduleOwnershipModuleOpts{git: true, revision: "holder"})
		// the types of the two modules, installed once
		for _, mod := range []dagql.ObjectResult[*Module]{dep, holder} {
			if name := mod.Self().Name(); !installed[name] {
				installed[name] = true
				f.install(ctx, f.dag, mod)
			}
		}
		depDef := dep.Self().ObjectDefs[0].Self().AsObject.Value.Self()
		holderDef := holder.Self().ObjectDefs[0].Self().AsObject.Value.Self()
		depObj := publish(&ModuleObject{Module: dep, TypeDef: depDef, Fields: map[string]any{}})
		depID, err := depObj.ID()
		require.NoError(t, err)
		encoded, err := depID.Encode()
		require.NoError(t, err)
		holderObj := publish(&ModuleObject{Module: holder, TypeDef: holderDef, Fields: map[string]any{"dep": encoded}})

		content := NewCollectedContent(new(dagql.HeldDigests))
		static, err := holder.Self().StaticImplementationDigest(ctx)
		require.NoError(t, err)
		content.moduleDigests[holder.Self()] = scopedModule{digest: static}
		if held {
			content.held = &heldObjects{}
		}
		typ := &ModuleObjectType{mod: holder, typeDef: holderDef}
		require.NoError(t, typ.CollectContent(ctx, holderObj, content))
		out := collected{digest: content.Digest(), dep: depObj}
		if content.held != nil {
			out.held = content.held.results
		}
		return out
	}

	atA, atB, other := collect("same", true), collect("same", true), collect("changed", true)
	require.Len(t, atA.held, 1)
	require.Equal(t, resultID(t, atA.dep), resultID(t, atA.held[0]), "the place is the object the holder keeps")
	require.Len(t, atB.held, 1)
	require.Equal(t, resultID(t, atB.dep), resultID(t, atB.held[0]), "the place is the object the holder keeps")
	require.NotEqual(t, resultID(t, atA.held[0]), resultID(t, atB.held[0]), "the two commits keep two objects")
	require.Equal(t, atA.digest, atB.digest, "the same code and fields are the same content, whatever commit made the object")
	require.NotEqual(t, atA.digest, other.digest, "the object's module changed")

	// Without a place to collect them, such an object is collected by the call
	// that made it, as it was: another content at each commit.
	require.NotEqual(t, collect("same", false).digest, collect("same", false).digest)
	require.Empty(t, collect("same", false).held)
}
