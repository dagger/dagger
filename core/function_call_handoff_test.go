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

// ownerScopeTestEnv is a cache and a session's context to claim results in
// under owner scopes, as an engine's clients do.
type ownerScopeTestEnv struct {
	t       *testing.T
	ctx     context.Context
	cache   *dagql.Cache
	srv     *dagql.Server
	session string
	holder  *ObjectTypeDef
}

func newOwnerScopeTestEnv(t *testing.T) *ownerScopeTestEnv {
	t.Helper()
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
	const session = "owner-scope-session"
	ctx = engine.ContextWithClientMetadata(ContextWithQuery(dagql.ContextWithCache(ctx, cache), root), &engine.ClientMetadata{ClientID: "caller", SessionID: session})
	t.Cleanup(func() {
		ctx := context.WithoutCancel(ctx)
		require.NoError(t, cache.ReleaseSession(ctx, session))
		require.NoError(t, cache.Close(ctx))
	})
	holder := newTypeDefAttachedResult(t, ctx, cache, srv, "owner-scope-type", NewObjectTypeDef("Holder", "", nil)).Self()
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*ModuleObject]{Typed: &ModuleObject{TypeDef: holder}}))
	return &ownerScopeTestEnv{t: t, ctx: ctx, cache: cache, srv: srv, session: session, holder: holder}
}

// make attaches a new object, claimed under ctx's owner scope.
func (env *ownerScopeTestEnv) make(ctx context.Context, name string) dagql.AnyResult {
	env.t.Helper()
	holder := &ModuleObject{TypeDef: env.holder, Fields: map[string]any{"name": name}}
	detached, err := dagql.NewObjectResultForCall(holder, env.srv, moduleObjectTestSyntheticCall("owner-scope-"+name, holder))
	require.NoError(env.t, err)
	attached, err := env.cache.AttachResult(ctx, env.session, env.srv, detached)
	require.NoError(env.t, err)
	return attached
}

// inCache reports whether the cache still has the result: it probes under a
// scope of its own, which holds nothing afterwards.
func (env *ownerScopeTestEnv) inCache(resultID uint64) bool {
	env.t.Helper()
	scope := fmt.Sprintf("probe-%d", resultID)
	held, err := env.cache.HoldSessionResultID(dagql.WithOwnerScope(env.ctx, scope), env.session, resultID)
	require.NoError(env.t, err)
	require.NoError(env.t, env.cache.ReleaseOwnerScope(env.ctx, env.session, scope))
	return held
}

// An agent's runtime entry keeps its identity and conversation for the rest
// of the session, while the loop that commits them runs under whichever
// client last started it. The session holds what the entry keeps, so it
// outlives that client's results.
func TestAgentRuntimeValuesOutliveTheirClient(t *testing.T) {
	env := newOwnerScopeTestEnv(t)
	const loopClient = "loop-client"
	loopCtx := dagql.WithOwnerScope(env.ctx, loopClient)
	resultID := func(res dagql.AnyResult) uint64 {
		id, err := res.ID()
		require.NoError(t, err)
		return id.EngineResultID()
	}
	committed := env.make(loopCtx, "committed")
	scratch := env.make(loopCtx, "scratch")

	rt := &AgentRuntime{name: "agent"}
	rt.retain(loopCtx, committed)
	// Values the entry doesn't have yet are nothing to hold.
	rt.retain(loopCtx, dagql.ObjectResult[*LLM]{})
	rt.retain(loopCtx, nil)

	require.NoError(t, env.cache.ReleaseOwnerScope(env.ctx, env.session, loopClient))
	require.True(t, env.inCache(resultID(committed)), "the session holds what the entry keeps")
	require.False(t, env.inCache(resultID(scratch)), "what only the loop's client held is gone")
}

// A function's client names what it returns by handle, and is reclaimed
// before its caller reads the return. The caller holds every result the
// return names before the client's own hold on them is released, so they are
// still there when the return is converted and published, and what the
// client held that the return does not name is gone.
func TestModuleFunctionCallerHoldsReturnedResults(t *testing.T) {
	env := newOwnerScopeTestEnv(t)
	ctx, cache, srv, session := env.ctx, env.cache, env.srv, env.session

	// The function's client makes three objects, and returns two of them: one
	// as a field of the returned object, one deeper inside it.
	const functionClient = "function-client"
	functionCtx := dagql.WithOwnerScope(ctx, functionClient)
	made := func(name string) (resultID uint64, encodedID string) {
		id, err := env.make(functionCtx, name).ID()
		require.NoError(t, err)
		require.True(t, id.IsHandle())
		encodedID, err = id.Encode()
		require.NoError(t, err)
		return id.EngineResultID(), encodedID
	}
	field, fieldID := made("field")
	nested, nestedID := made("nested")
	exhaust, _ := made("exhaust")
	inCache := env.inCache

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
