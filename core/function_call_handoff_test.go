package core

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
)

func TestFunctionCallReturnHandoff(t *testing.T) {
	t.Run("a call that does not hand off never runs what waits", func(t *testing.T) {
		for _, fnCall := range []*FunctionCall{nil, {Name: "decoded"}, newFunctionCall(FunctionCall{Name: "fn"})} {
			require.False(t, fnCall.HandsOffReturn())
			require.False(t, fnCall.AfterCallerHolds(func() { t.Fatal("ran") }))
		}
	})

	t.Run("what waits runs once the caller holds the return", func(t *testing.T) {
		fnCall := newFunctionCall(FunctionCall{Name: "fn"})
		fnCall.trackReturnHandoff()
		require.True(t, fnCall.HandsOffReturn())

		var ran []string
		require.True(t, fnCall.AfterCallerHolds(func() { ran = append(ran, "first") }))
		// A copy of the call, as a nested client's is, shares the handoff.
		copied := *fnCall
		require.True(t, copied.AfterCallerHolds(func() { ran = append(ran, "second") }))
		require.Empty(t, ran)

		fnCall.callerHoldsReturn()
		require.Equal(t, []string{"first", "second"}, ran)

		// Afterwards there is nothing to wait for.
		require.True(t, fnCall.AfterCallerHolds(func() { ran = append(ran, "late") }))
		require.Equal(t, []string{"first", "second", "late"}, ran)
		fnCall.callerHoldsReturn()
		require.Equal(t, []string{"first", "second", "late"}, ran)
	})
}

// A function's client names what it returns by handle, and is reclaimed
// before its caller reads the return. The caller holds every result the
// return names before the client's own hold on them is released, so they are
// still there when the return is converted and published, and what the
// client held that the return does not name is gone.
func TestModuleFunctionCallerHoldsReturnedResults(t *testing.T) {
	ctx := t.Context()
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	root := &Query{}
	server := &moduleObjectTestServer{mockServer: &mockServer{}, cache: cache, root: root}
	root.Server = server
	srv := newCoreDagqlServerForTest(t, root)
	server.dag = srv
	installModuleObjectTestModuleClass(srv)
	installTypeDefTestClasses(srv)
	const session = "return-handoff-session"
	ctx = engine.ContextWithClientMetadata(ContextWithQuery(dagql.ContextWithCache(ctx, cache), root), &engine.ClientMetadata{ClientID: "caller", SessionID: session})
	t.Cleanup(func() {
		ctx := context.WithoutCancel(ctx)
		require.NoError(t, cache.ReleaseSession(ctx, session))
		require.NoError(t, cache.Close(ctx))
	})
	holderType := newTypeDefAttachedResult(t, ctx, cache, srv, "return-handoff-type", NewObjectTypeDef("Holder", "", nil)).Self()
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*ModuleObject]{Typed: &ModuleObject{TypeDef: holderType}}))

	// The function's client makes three objects, and returns two of them: one
	// as a field of the returned object, one deeper inside it.
	const functionClient = "function-client"
	functionCtx := dagql.WithOwnerScope(ctx, functionClient)
	made := func(name string) (resultID uint64, encodedID string) {
		holder := &ModuleObject{TypeDef: holderType, Fields: map[string]any{"name": name}}
		detached, err := dagql.NewObjectResultForCall(holder, srv, moduleObjectTestSyntheticCall("return-handoff-"+name, holder))
		require.NoError(t, err)
		attached, err := cache.AttachResult(functionCtx, session, srv, detached)
		require.NoError(t, err)
		id, err := attached.ID()
		require.NoError(t, err)
		require.True(t, id.IsHandle())
		encodedID, err = id.Encode()
		require.NoError(t, err)
		return id.EngineResultID(), encodedID
	}
	field, fieldID := made("field")
	nested, nestedID := made("nested")
	exhaust, _ := made("exhaust")
	inCache := func(resultID uint64) bool {
		// A probe under a scope of its own, which holds nothing afterwards.
		probe := dagql.WithOwnerScope(ctx, fmt.Sprintf("probe-%d", resultID))
		held, err := cache.HoldSessionResultID(probe, session, resultID)
		require.NoError(t, err)
		require.NoError(t, cache.ReleaseOwnerScope(ctx, session, fmt.Sprintf("probe-%d", resultID)))
		return held
	}

	fnCall := newFunctionCall(FunctionCall{Name: "fn"})
	fnCall.trackReturnHandoff()
	returnJSON, err := json.Marshal(map[string]any{
		"field": fieldID,
		"items": []any{map[string]any{"deeper": nestedID}, "not an id", 3},
		"text":  "",
	})
	require.NoError(t, err)
	require.NoError(t, fnCall.ReturnValue(functionCtx, JSON(returnJSON)))

	// The client is reclaimed: its results are released once the caller
	// holds what the call returned, and not before.
	released := false
	require.True(t, fnCall.AfterCallerHolds(func() {
		released = true
		require.NoError(t, cache.ReleaseOwnerScope(ctx, session, functionClient))
	}))
	require.False(t, released)
	require.True(t, inCache(exhaust))

	returned, set, err := fnCall.returnResult()
	require.NoError(t, err)
	require.True(t, set)
	holdReturnedResults(ctx, returned)
	fnCall.callerHoldsReturn()
	require.True(t, released)

	require.True(t, inCache(field), "the caller holds a result the return names")
	require.True(t, inCache(nested), "the caller holds a result named inside the return")
	require.False(t, inCache(exhaust), "what the client held that the return does not name is gone")

	// What the return names still loads, as the return's conversion loads it.
	for _, encoded := range []string{fieldID, nestedID} {
		var id call.ID
		require.NoError(t, id.Decode(encoded))
		_, err = srv.Load(ctx, &id)
		require.NoError(t, err)
	}
}
