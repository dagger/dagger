package dagql

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"
)

// heldDepTestObj is a value that carries a reference it does not need in
// order to be what it is, as a conversation carries its tool objects: it
// declares the referenced result as a dependency it only holds.
type heldDepTestObj struct {
	Child AnyResult
}

func (*heldDepTestObj) Type() *ast.Type {
	return &ast.Type{NamedType: "HeldDepTestObj", NonNull: true}
}

func (obj *heldDepTestObj) AttachDependencyResultsKinds(_ context.Context, _ AnyResult, attach func(AnyResult) (AnyResult, error)) ([]DependencyResult, error) {
	attached, err := attach(obj.Child)
	if err != nil {
		return nil, err
	}
	obj.Child = attached
	return []DependencyResult{{Result: attached, Owned: true, Held: true}}, nil
}

func (obj *heldDepTestObj) EncodePersistedObject(_ context.Context, enc *PersistEncodeContext) (PersistedObjectEncoding, error) {
	childID, err := enc.ResultRef(obj.Child)
	if err != nil {
		return PersistedObjectEncoding{}, err
	}
	payload, err := json.Marshal(savedCheckTestPayload{ChildID: childID})
	return PersistedObjectEncoding{JSON: payload}, err
}

func (*heldDepTestObj) DecodePersistedObject(ctx context.Context, dec *PersistDecodeContext, payload json.RawMessage) (Typed, error) {
	var persisted savedCheckTestPayload
	if err := json.Unmarshal(payload, &persisted); err != nil {
		return nil, err
	}
	child, err := dec.ResultRef(ctx, persisted.ChildID)
	if err != nil {
		return nil, err
	}
	return &heldDepTestObj{Child: child}, nil
}

func init() {
	RegisterPersistedObjectFamily(PersistedObjectFamily{
		Name: "dagql_test.HeldDepTestObj", Typed: (*heldDepTestObj)(nil), Visitor: savedCheckTestVisitor{},
	})
}

// A dependency a value only holds is kept alive and saved with it, but what
// it requires of a session is not required to be served the value: a session
// without the resource is served the holder, and is told it may not use the
// held result itself. An ordinary edge to the same result makes its
// requirements the holder's again. The distinction survives a restart.
func TestCacheHeldDependencyDoesNotGateItsHolder(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "cache.db")
	ctx, cache, srv := persistedListTestCache(t, path)
	srv.InstallObject(NewClass(srv, ClassOpts[*heldDepTestObj]{}))
	const handle = SessionResourceHandle("held-dep-test-resource")

	source := currentEntryTestSession(ctx, cache, "source")
	require.NoError(t, cache.BindSessionResource(source, "source", "source", handle, "bound"))
	secretFrame := &ResultCall{Kind: ResultCallKindField, Field: "held-secret", Type: NewResultCallType(String("").Type())}
	secret, err := cache.GetOrInitCall(source, "source", srv, &CallRequest{ResultCall: secretFrame}, func(ctx context.Context) (AnyResult, error) {
		res, err := NewResultForCall(String("secret-derived"), secretFrame)
		if err != nil {
			return nil, err
		}
		return res.WithSessionResourceHandle(ctx, handle)
	})
	require.NoError(t, err)

	var ran int
	holder := func(ctx context.Context, cache *Cache, srv *Server, session, field string) AnyResult {
		t.Helper()
		frame := &ResultCall{Kind: ResultCallKindField, Field: field, Type: NewResultCallType((&heldDepTestObj{}).Type())}
		res, err := cache.GetOrInitCall(ctx, session, srv, &CallRequest{ResultCall: frame, IsPersistable: true}, func(ctx context.Context) (AnyResult, error) {
			ran++
			return NewObjectResultForCurrentCall(ctx, srv, &heldDepTestObj{Child: secret})
		})
		require.NoError(t, err)
		return res
	}
	holding := holder(source, cache, srv, "source", "holding")
	upgraded := holder(source, cache, srv, "source", "upgraded")
	require.Equal(t, 2, ran)
	require.NoError(t, cache.AddExplicitDependency(source, upgraded, secret, "an ordinary edge too"))

	require.True(t, cache.SessionMayUse(ctx, "source", secret))
	require.False(t, cache.SessionMayUse(ctx, "other", secret), "the held result still requires its resource")
	require.True(t, cache.SessionMayUse(ctx, "other", holding), "what a value only holds does not gate the value")
	require.False(t, cache.SessionMayUse(ctx, "other", upgraded), "an ordinary edge to the same result gates the value again")

	other := currentEntryTestSession(ctx, cache, "other")
	hit := holder(other, cache, srv, "other", "holding")
	require.Equal(t, 2, ran, "a session without the resource is served the holder")
	require.True(t, hit.HitCache())
	holder(other, cache, srv, "other", "upgraded")
	require.Equal(t, 3, ran, "and is not served a value that depends on the resource")

	holdingID, upgradedID, secretID := holding.cacheSharedResult().id, upgraded.cacheSharedResult().id, secret.cacheSharedResult().id
	for _, session := range []string{"source", "other"} {
		require.NoError(t, cache.ReleaseSession(ctx, session))
		require.NoError(t, cache.WaitSessionRelease(ctx, session))
	}
	cache.egraphMu.RLock()
	_, kept := cache.resultsByID[secretID]
	cache.egraphMu.RUnlock()
	require.True(t, kept, "the holder keeps what it holds alive")
	require.NoError(t, cache.Close(ctx))

	ctx, cache, srv = persistedListTestCache(t, path)
	srv.InstallObject(NewClass(srv, ClassOpts[*heldDepTestObj]{}))
	require.Equal(t, CachePersistenceResetNone, cache.PersistenceResetReason())
	cache.egraphMu.RLock()
	restored, restoredHeld := cache.resultsByID[holdingID], cache.heldDeps[holdingID]
	cache.egraphMu.RUnlock()
	require.NotNil(t, restored)
	require.True(t, restored.deps.has(secretID))
	require.True(t, restoredHeld.has(secretID), "a restart keeps which dependencies are only held")
	ran = 0
	third := currentEntryTestSession(ctx, cache, "third")
	hit = holder(third, cache, srv, "third", "holding")
	require.Zero(t, ran, "after a restart too, a session without the resource is served the holder")
	require.False(t, cache.SessionMayUse(ctx, "third", hit.Unwrap().(*heldDepTestObj).Child))
	cache.egraphMu.RLock()
	restoredUpgraded, upgradedHeld := cache.resultsByID[upgradedID], cache.heldDeps[upgradedID]
	cache.egraphMu.RUnlock()
	require.NotNil(t, restoredUpgraded)
	require.False(t, upgradedHeld.has(secretID))
	require.False(t, cache.SessionMayUse(ctx, "third", Result[Typed]{shared: restoredUpgraded}),
		"a value with an ordinary edge to the result is still gated by it after a restart")
}
