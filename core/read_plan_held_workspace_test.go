package core

import (
	"fmt"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/util/hashutil"
)

// A receiver that keeps a workspace of a Git tree keeps the commit itself, so
// its content is the place the workspace has among the places of the call's
// plan, and not the call that made the workspace, which names the commit: the
// receiver is the same content at two commits, and a plan makes its calls on the
// workspace each commit has. A workspace that is identified by its content in
// another way is the content it is collected by, and one whose files are a
// client's makes the call no record's.
func TestAWorkspaceThatAReceiverHoldsIsCollectedByWhatItReads(t *testing.T) {
	t.Parallel()
	r := newRebindFixture(t)
	r.f.dag.InstallObject(dagql.NewClass(r.f.dag, dagql.ClassOpts[*Workspace]{Typed: &Workspace{}}))
	mod := r.moduleOf("holder", "one", map[string]bool{})
	def := mod.Self().ObjectDefs[0].Self().AsObject.Value.Self()
	static, err := mod.Self().StaticImplementationDigest(r.ctx)
	require.NoError(t, err)

	git := func() dagql.AnyResult { return r.workspaceOfSource(&WorkspaceSourceGitRef{}) }
	directory := func() dagql.AnyResult { return r.workspaceOfSource(&WorkspaceSourceDirectory{}) }
	host := func() dagql.AnyResult { return r.workspaceOfSource(NewWorkspaceSourceClientLocal("/src")) }

	// collect is the content of a receiver of the module that keeps each of the
	// workspaces in a field of its own, as the hook of the receiver's functions
	// collects it, with or without places to collect them as.
	collect := func(places bool, wss ...dagql.AnyResult) *CollectedContent {
		t.Helper()
		fields := map[string]any{}
		for i, ws := range wss {
			id, err := ws.ID()
			require.NoError(t, err)
			encoded, err := id.Encode()
			require.NoError(t, err)
			fields[fmt.Sprintf("ws%d", i)] = encoded
		}
		content := NewCollectedContent(new(dagql.HeldDigests))
		content.moduleDigests[mod.Self()] = scopedModule{digest: static}
		if places {
			content.held = &heldObjects{}
		}
		typ := &ModuleObjectType{mod: mod, typeDef: def}
		require.NoError(t, typ.CollectContent(r.ctx, r.object(mod, fields), content))
		return content
	}

	one, other := git(), git()
	atA, atB := collect(true, one), collect(true, other)
	require.Len(t, atA.held.results, 1)
	require.Equal(t, resultID(t, one), resultID(t, atA.held.results[0]), "the place is the workspace the receiver keeps")
	require.Len(t, atB.held.results, 1)
	require.Equal(t, resultID(t, other), resultID(t, atB.held.results[0]), "the place is the workspace the receiver keeps")
	require.Equal(t, atA.Digest(), atB.Digest(), "the commit a workspace is at is no part of the content")
	require.False(t, atA.held.uncheckable)

	// Without places the workspace is collected by the call that made it, as it
	// was: another content at each commit.
	require.NotEqual(t, collect(false, one).Digest(), collect(false, other).Digest())

	// A workspace kept twice is one place, and the content hashes its number: a
	// receiver that keeps one workspace in two fields is not the content of one
	// that keeps two.
	aliased, distinct := collect(true, one, one), collect(true, one, other)
	require.Len(t, aliased.held.results, 1)
	require.Len(t, distinct.held.results, 2)
	require.NotEqual(t, aliased.Digest(), distinct.Digest())
	require.NotEqual(t, aliased.Digest(), atA.Digest())
	require.Equal(t, aliased.Digest(), collect(true, other, other).Digest())

	// A workspace of a directory of the engine is collected by its content, and
	// is no place of the plan.
	inDirectory := collect(true, directory())
	require.Empty(t, inDirectory.held.results)
	require.False(t, inDirectory.held.uncheckable)
	require.NotEqual(t, inDirectory.Digest(), atA.Digest())

	// A workspace whose files are a client's decides nothing that a commit does.
	onHost := collect(true, host())
	require.Empty(t, onHost.held.results)
	require.True(t, onHost.held.uncheckable)
	require.True(t, collect(true, one, host()).held.uncheckable)

	// A call that is given the workspace its receiver keeps is that place: the
	// argument hashes the number of the place, which the content hashes as well,
	// so that a call whose argument is another workspace is another call.
	given := func(held dagql.AnyResult, arg dagql.AnyResult) (string, int) {
		t.Helper()
		content := collect(true, held)
		ws, ok := dagql.UnwrapAs[*Workspace](arg)
		require.True(t, ok)
		base := hashutil.NewHasher()
		inputs, slots, keyable := keyWorkspaceArg(base, nil, content.held.results, arg, ws)
		require.True(t, keyable)
		require.Empty(t, inputs)
		return base.DigestAndClose(), len(slots)
	}
	sameDigest, sameSlots := given(one, one)
	otherDigest, otherSlots := given(one, other)
	require.Equal(t, 1, sameSlots, "the receiver's workspace and the argument are one place")
	require.Equal(t, 2, otherSlots)
	require.NotEqual(t, sameDigest, otherDigest)
	// the commit a call is at is no part of its key
	againDigest, _ := given(other, other)
	require.Equal(t, sameDigest, againDigest)
}

// The base of a call tells the type of the object its function is a method of,
// so that two types of one module that have a method of the same name do not
// share a record. A call with no receiver, as the constructor of a module is,
// is a method of no type, though its function is made with the type it returns.
func TestTheBaseOfACallNamesTheTypeOfItsReceiver(t *testing.T) {
	t.Parallel()
	r := newRebindFixture(t)
	mod := r.moduleOf("holder", "one", map[string]bool{})
	returns := newTypeDefDetachedResult(t, r.f.dag, "base-return", &TypeDef{Kind: TypeDefKindString})
	fnOf := func(objDef *ObjectTypeDef) *ModuleFunction {
		return &ModuleFunction{mod: mod, objDef: objDef, metadata: &Function{ReturnType: returns}}
	}
	call := func(receiver bool) *dagql.CallRequest {
		res := &dagql.ResultCall{Field: "note"}
		if receiver {
			res.Receiver = &dagql.ResultCallRef{ResultID: 1}
		}
		return &dagql.CallRequest{ResultCall: res}
	}
	static := digest.FromString("static")
	baseOf := func(fn *ModuleFunction, receiver bool) string {
		return readBase(fn, static, call(receiver)).DigestAndClose()
	}

	probe, builder := &ObjectTypeDef{Name: "Probe"}, &ObjectTypeDef{Name: "ProbeBuilder"}
	require.Equal(t, baseOf(fnOf(probe), true), baseOf(fnOf(&ObjectTypeDef{Name: "Probe"}), true))
	require.NotEqual(t, baseOf(fnOf(probe), true), baseOf(fnOf(builder), true), "a method of the same name of another type")
	// a call with no receiver is a method of no type: the constructor of a
	// module, and a method of the same name as it
	require.NotEqual(t, baseOf(fnOf(probe), false), baseOf(fnOf(probe), true))
	require.Equal(t, baseOf(fnOf(probe), false), baseOf(fnOf(builder), false))
	require.Equal(t, baseOf(fnOf(probe), false), baseOf(fnOf(nil), false))
	require.Equal(t, baseOf(fnOf(probe), true), baseOf(fnOf(probe), true))
}
