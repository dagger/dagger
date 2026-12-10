package dagql

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"
)

// savedCheckTestObj is a saved object whose payload names another row, which
// the value does not declare as a dependency unless a test adds the edge: the
// shape of a value a start refuses, since a row may name only what it owns.
type savedCheckTestObj struct{ Child uint64 }

type savedCheckTestPayload struct {
	ChildID uint64 `json:"childID,omitempty"`
}

func (*savedCheckTestObj) Type() *ast.Type {
	return &ast.Type{NamedType: "SavedCheckTestObj", NonNull: true}
}

func (obj *savedCheckTestObj) EncodePersistedObject(context.Context, *PersistEncodeContext) (PersistedObjectEncoding, error) {
	payload, err := json.Marshal(savedCheckTestPayload{ChildID: obj.Child})
	return PersistedObjectEncoding{JSON: payload}, err
}

func (*savedCheckTestObj) DecodePersistedObject(_ context.Context, _ *PersistDecodeContext, payload json.RawMessage) (Typed, error) {
	var persisted savedCheckTestPayload
	if err := json.Unmarshal(payload, &persisted); err != nil {
		return nil, err
	}
	return &savedCheckTestObj{Child: persisted.ChildID}, nil
}

type savedCheckTestVisitor struct{}

func (savedCheckTestVisitor) VisitPersistedReferences(v PersistedPayloadVisit, visit PersistedRefVisitor) (json.RawMessage, error) {
	var persisted savedCheckTestPayload
	if err := json.Unmarshal(v.Payload, &persisted); err != nil {
		return nil, err
	}
	changed, err := VisitPersistedRow(visit, PersistedRefChild, v.Path.Field("childID"), &persisted.ChildID)
	if err != nil || !changed {
		return v.Payload, err
	}
	return json.Marshal(persisted)
}

func init() {
	RegisterPersistedObjectFamily(PersistedObjectFamily{
		Name: "dagql_test.SavedCheckTestObj", Typed: (*savedCheckTestObj)(nil), Visitor: savedCheckTestVisitor{},
	})
}

// A start checks every record it reads, and discards the whole store when one
// fails: a record that names a row its entry does not depend on, say. The
// save checks each record it writes the same way and leaves out one that
// would fail, with the stored roots that own it, so the store it leaves is
// one the next start takes.
func TestCachePersistenceSaveLeavesOutRecordAStartWouldRefuse(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "cache.db")
	ctx, cache, srv := persistedListTestCache(t, path)
	srv.InstallObject(NewClass(srv, ClassOpts[*savedCheckTestObj]{}))

	child := persistedListTestResult(t, ctx, cache, srv, "saved-check-child", String("child"))
	childID, err := cache.PersistedResultID(child)
	require.NoError(t, err)
	owning := persistedListTestResult(t, ctx, cache, srv, "saved-check-owning", &savedCheckTestObj{Child: childID})
	require.NoError(t, cache.AddExplicitDependency(ctx, owning, child, "test"))
	naming := persistedListTestResult(t, ctx, cache, srv, "saved-check-naming", &savedCheckTestObj{Child: childID})
	id := func(res AnyResult) int64 {
		t.Helper()
		id, err := cache.PersistedResultID(res)
		require.NoError(t, err)
		return int64(id)
	}
	owningID, namingID := id(owning), id(naming)

	require.NoError(t, cache.ReleaseSession(ctx, "test-session"))
	require.NoError(t, cache.Close(ctx))

	ctx, cache, _ = persistedListTestCache(t, path)
	require.Equal(t, CachePersistenceResetNone, cache.PersistenceResetReason(), "the start took the store the save left")
	rows, err := cache.pdb.ListMirrorResults(ctx)
	require.NoError(t, err)
	saved := map[int64]bool{}
	for _, row := range rows {
		saved[row.ID] = true
	}
	require.True(t, saved[int64(childID)])
	require.True(t, saved[owningID], "a record naming a row its entry depends on is saved")
	require.False(t, saved[namingID], "a record naming a row its entry does not depend on is left out")
}
