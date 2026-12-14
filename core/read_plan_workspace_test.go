package core

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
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

// The object a function that is given a workspace returns is given the content
// digest of what it holds, as the function's own return is, so that a call at
// another commit is given an object whose content carries that commit.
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

	// a function that is given no workspace sets no digest
	none := rebuild(givesNone, wsB, "rebound-none")
	require.NotEqual(t, digestOf(ownWithDigest), digestOf(none))
	noneOwn, err := givesNone.fn.withReturnedContentDigest(r.ctx, own)
	require.NoError(t, err)
	require.Equal(t, digestOf(own), digestOf(noneOwn), "no content digest is set")
}
