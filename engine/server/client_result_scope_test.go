package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
)

// Only a client that runs a module function call whose caller takes hold of
// what the call returns claims results under a scope of its own.
func TestClientResultOwnerScope(t *testing.T) {
	handoff, _ := core.NewHandoffFunctionCallForTest("fn")
	nested := func(id string, fnCall *core.FunctionCall) *clientRuntime {
		return &clientRuntime{clientRecord: &clientRecord{clientID: id, parentClientIDs: []string{"root"}}, fnCall: fnCall}
	}
	require.Equal(t, "", clientResultOwnerScope(&clientRuntime{clientRecord: &clientRecord{clientID: "root"}}))
	require.Equal(t, "", clientResultOwnerScope(&clientRuntime{clientRecord: &clientRecord{clientID: "root"}, fnCall: handoff}))
	require.Equal(t, "", clientResultOwnerScope(nested("exec", nil)), "a nested client that runs no function call")
	require.Equal(t, "", clientResultOwnerScope(nested("decoded", &core.FunctionCall{Name: "fn"})), "a call nobody takes the return of")
	require.Equal(t, "fn", clientResultOwnerScope(nested("fn", handoff)))

	require.True(t, SetScopedResultRelease(false))
	t.Cleanup(func() { SetScopedResultRelease(true) })
	require.Equal(t, "", clientResultOwnerScope(nested("fn", handoff)), "the kill switch leaves every client under the session")
}

// A function call's client holds what it obtains from the cache itself. Its
// results are released when its runtime is reclaimed, and no sooner than its
// caller holds what the call returned; what its parent or the session also
// holds stays, and the parent's own results are never released this way.
func TestReclaimedFunctionCallClientReleasesItsResults(t *testing.T) {
	srv, sess, parent, parentCtx, parentRequest := newNestedTransportTestFixture(t)
	cache, err := dagql.NewCache(t.Context(), "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.Close(context.Background())) })
	dag, err := dagql.NewServer(t.Context(), &core.Query{})
	require.NoError(t, err)
	var released []string
	sess.releaseResultOwnerScope = func(scope string) {
		released = append(released, scope)
		require.NoError(t, cache.ReleaseOwnerScope(context.Background(), sess.sessionID, scope))
	}

	transport, err := srv.RegisterNestedClientTransport(parentCtx, nestedTransportTestMetadata("fn"), parent.clientID)
	require.NoError(t, err)
	child := sess.clientRuntimes["fn"]
	fnCall, callerHolds := core.NewHandoffFunctionCallForTest("fn")
	child.fnCall = fnCall
	child.resultOwnerScope = clientResultOwnerScope(child)
	require.Equal(t, "fn", child.resultOwnerScope)
	require.Equal(t, "", clientResultOwnerScope(parent))

	// What each client's requests claim, as serveQuery scopes them.
	parentCalls := dagql.ContextWithCache(parentCtx, cache)
	childCalls := dagql.WithOwnerScope(parentCalls, child.resultOwnerScope)
	call := func(ctx context.Context, field string) uint64 {
		frame := &dagql.ResultCall{Kind: dagql.ResultCallKindField, Field: field, Type: dagql.NewResultCallType(dagql.String("").Type())}
		res, err := cache.GetOrInitCall(ctx, sess.sessionID, dag, &dagql.CallRequest{ResultCall: frame}, func(context.Context) (dagql.AnyResult, error) {
			return dagql.NewResultForCall(dagql.String(field), frame)
		})
		require.NoError(t, err)
		id, err := res.ID()
		require.NoError(t, err)
		return id.EngineResultID()
	}
	exhaust := call(childCalls, "exhaust")
	returned := call(childCalls, "returned")
	shared := call(childCalls, "shared")
	require.Equal(t, shared, call(parentCalls, "shared"))
	parentOwn := call(parentCalls, "parentOwn")
	inCache := func(resultID uint64) bool {
		probe := dagql.WithOwnerScope(parentCalls, "probe")
		held, err := cache.HoldSessionResultID(probe, sess.sessionID, resultID)
		require.NoError(t, err)
		require.NoError(t, cache.ReleaseOwnerScope(context.Background(), sess.sessionID, "probe"))
		return held
	}
	ownership := func() dagql.CacheDebugSessionOwnership {
		sessions := cache.DebugOwnership().Sessions
		require.Len(t, sessions, 1)
		return sessions[0]
	}
	require.Equal(t, 1, ownership().OwnerScopes)
	require.Equal(t, 3, ownership().ScopedEdges)

	// The function's client goes away while its caller has yet to read the
	// return: the runtime is reclaimed, its results are not released yet.
	transport.Close()
	sess.clientMu.RLock()
	_, published := sess.clientRuntimes["fn"]
	sess.clientMu.RUnlock()
	require.False(t, published, "the runtime is reclaimed")
	require.Empty(t, released)
	require.True(t, inCache(exhaust))
	require.True(t, inCache(returned))

	// The caller takes hold of what the call returned, and says so.
	held, err := cache.HoldSessionResultID(parentCalls, sess.sessionID, returned)
	require.NoError(t, err)
	require.True(t, held)
	callerHolds()

	require.Equal(t, []string{"fn"}, released)
	require.False(t, inCache(exhaust), "what only the function's client held is gone")
	require.True(t, inCache(returned), "what the caller took hold of stays")
	require.True(t, inCache(shared))
	require.True(t, inCache(parentOwn))
	require.Equal(t, 0, ownership().OwnerScopes)
	require.Equal(t, 3, ownership().Results)

	// The parent has no scope of its own: closing it releases nothing. Its
	// results stay until the session's are released.
	sess.closeClientScope(parent)
	parentRequest.Lease().Release()
	sess.clientMu.RLock()
	_, published = sess.clientRuntimes[parent.clientID]
	sess.clientMu.RUnlock()
	require.False(t, published)
	require.Equal(t, []string{"fn"}, released)
	require.True(t, inCache(parentOwn))

	require.NoError(t, cache.ReleaseSession(context.Background(), sess.sessionID))
	require.Empty(t, cache.DebugOwnership().Sessions)
}

// A request may name a scope of its client's for what it obtains from the
// cache, and a later request release it: what only that scope held goes then,
// once no request is running under it, and what the session holds stays. A
// request that names none claims under the session, and a name nothing was
// claimed under releases nothing.
func TestRequestResultScope(t *testing.T) {
	srv, sess, client, clientCtx, _ := newNestedTransportTestFixture(t)
	cache, err := dagql.NewCache(t.Context(), "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.Close(context.Background())) })
	dag, err := dagql.NewServer(t.Context(), &core.Query{})
	require.NoError(t, err)
	srv.engineCache = cache
	var released []string
	sess.releaseResultOwnerScope = func(scope string) {
		released = append(released, scope)
		require.NoError(t, cache.ReleaseOwnerScope(context.Background(), sess.sessionID, scope))
	}

	baseCtx := dagql.ContextWithCache(clientCtx, cache)
	// request is a request's context and what to call once it is served.
	request := func(claim string, release ...string) (context.Context, func()) {
		r := httptest.NewRequest(http.MethodPost, "/query", nil)
		if claim != "" {
			r.Header.Set(engine.ResultScopeHeader, claim)
		}
		for _, name := range release {
			r.Header.Add(engine.ReleaseResultScopeHeader, name)
		}
		return srv.withRequestResultScope(baseCtx, client, r)
	}
	call := func(ctx context.Context, field string) uint64 {
		frame := &dagql.ResultCall{Kind: dagql.ResultCallKindField, Field: field, Type: dagql.NewResultCallType(dagql.String("").Type())}
		res, err := cache.GetOrInitCall(ctx, sess.sessionID, dag, &dagql.CallRequest{ResultCall: frame}, func(context.Context) (dagql.AnyResult, error) {
			return dagql.NewResultForCall(dagql.String(field), frame)
		})
		require.NoError(t, err)
		id, err := res.ID()
		require.NoError(t, err)
		return id.EngineResultID()
	}
	inCache := func(resultID uint64) bool {
		probe := dagql.WithOwnerScope(baseCtx, "probe")
		held, err := cache.HoldSessionResultID(probe, sess.sessionID, resultID)
		require.NoError(t, err)
		require.NoError(t, cache.ReleaseOwnerScope(context.Background(), sess.sessionID, "probe"))
		return held
	}

	// A request that names no scope claims under the session.
	plainCtx, served := request("")
	require.Equal(t, "", dagql.CurrentOwnerScope(plainCtx))
	kept := call(plainCtx, "kept")
	served()

	// The first pass reads under a scope of its own.
	firstCtx, served := request("pass-1")
	require.Equal(t, "request/"+client.clientID+"/pass-1", dagql.CurrentOwnerScope(firstCtx))
	first := call(firstCtx, "first")
	require.Equal(t, kept, call(firstCtx, "kept"))
	served()
	require.Empty(t, released)
	require.True(t, inCache(first), "its results stay until it is released")

	// A request is still running under the first pass's scope when the
	// second pass releases it: the release waits for that request.
	lateCtx, lateServed := request("pass-1")
	secondCtx, served := request("pass-2", "pass-1", "never-claimed")
	second := call(secondCtx, "second")
	served()
	require.Equal(t, []string{"request/" + client.clientID + "/pass-1"}, released, "a name nothing claimed under releases nothing")
	require.True(t, inCache(first), "a request still runs under the scope")
	late := call(lateCtx, "late")
	lateServed()
	require.False(t, inCache(first), "what only the released scope held is gone")
	require.False(t, inCache(late))
	require.True(t, inCache(second))
	require.True(t, inCache(kept), "what the session holds stays")

	// Asking again releases nothing more.
	_, served = request("", "pass-1")
	served()
	require.Len(t, released, 1)

	// A request that releases the scope it claims under lets go of what it
	// obtained as soon as it is served: an ID it returned names nothing
	// then. Only the last request of a use may release its scope.
	endCtx, served := request("edit", "edit")
	ended := call(endCtx, "ended")
	require.True(t, inCache(ended))
	served()
	require.Len(t, released, 2)
	require.False(t, inCache(ended))
	released = released[:1]

	// With scoped release off, a request's scope is the session's.
	require.True(t, SetScopedResultRelease(false))
	t.Cleanup(func() { SetScopedResultRelease(true) })
	offCtx, served := request("pass-3", "pass-2")
	require.Equal(t, "", dagql.CurrentOwnerScope(offCtx))
	served()
	require.Len(t, released, 1)
	require.True(t, inCache(second))
}
