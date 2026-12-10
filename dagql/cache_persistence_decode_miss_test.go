package dagql

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"
)

// decodeMissTestObj is a saved object whose decoder can no longer rebuild it
// once decodeMissTestFail is set, and says so with ErrPersistedDecodeMiss.
type decodeMissTestObj struct{ Name string }

var decodeMissTestFail atomic.Bool

func (*decodeMissTestObj) Type() *ast.Type {
	return &ast.Type{NamedType: "DecodeMissTestObj", NonNull: true}
}

func (obj *decodeMissTestObj) EncodePersistedObject(context.Context, *PersistEncodeContext) (PersistedObjectEncoding, error) {
	payload, err := json.Marshal(obj.Name)
	return PersistedObjectEncoding{JSON: payload}, err
}

func (*decodeMissTestObj) DecodePersistedObject(_ context.Context, _ *PersistDecodeContext, payload json.RawMessage) (Typed, error) {
	if decodeMissTestFail.Load() {
		return nil, fmt.Errorf("decode miss test: %w: what it names is gone", ErrPersistedDecodeMiss)
	}
	var name string
	if err := json.Unmarshal(payload, &name); err != nil {
		return nil, err
	}
	return &decodeMissTestObj{Name: name}, nil
}

func init() {
	RegisterPersistedObjectFamily(PersistedObjectFamily{
		Name: "dagql_test.DecodeMissTestObj", Typed: (*decodeMissTestObj)(nil), Visitor: PersistedNoReferences{},
	})
}

// A saved value whose decoder reports it can no longer be rebuilt is a miss,
// not a failure of the call that found it: the call runs again, and its new
// result is what later calls hit.
//
// Not parallel: the decoder's failure is switched for the whole process.
func TestCachePersistedDecodeMissRunsTheCallAgain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache.db")
	open := func() (context.Context, *Cache, *Server) {
		ctx, cache, srv := persistedListTestCache(t, path)
		srv.InstallObject(NewClass(srv, ClassOpts[*decodeMissTestObj]{}))
		return ctx, cache, srv
	}
	frame := &ResultCall{Kind: ResultCallKindField, Field: "decode-miss", Type: NewResultCallType((&decodeMissTestObj{}).Type())}
	var ran int
	call := func(ctx context.Context, cache *Cache, srv *Server, name string) AnyResult {
		t.Helper()
		res, err := cache.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: frame, IsPersistable: true}, func(ctx context.Context) (AnyResult, error) {
			ran++
			return NewObjectResultForCurrentCall(ctx, srv, &decodeMissTestObj{Name: name})
		})
		require.NoError(t, err)
		return res
	}

	ctx, cache, srv := open()
	call(ctx, cache, srv, "saved")
	require.Equal(t, 1, ran)
	require.NoError(t, cache.ReleaseSession(ctx, "test-session"))
	require.NoError(t, cache.Close(ctx))

	// A restart that can still decode the value hits it.
	ctx, cache, srv = open()
	hit := call(ctx, cache, srv, "unused")
	require.Equal(t, 1, ran)
	require.Equal(t, "saved", hit.Unwrap().(*decodeMissTestObj).Name)
	require.NoError(t, cache.ReleaseSession(ctx, "test-session"))
	require.NoError(t, cache.Close(ctx))

	// One that cannot runs the call again, and serves what it made.
	decodeMissTestFail.Store(true)
	defer decodeMissTestFail.Store(false)
	ctx, cache, srv = open()
	made := call(ctx, cache, srv, "made again")
	require.Equal(t, 2, ran, "the call runs again instead of failing")
	require.Equal(t, "made again", made.Unwrap().(*decodeMissTestObj).Name)
	again := call(ctx, cache, srv, "unused")
	require.Equal(t, 2, ran, "the new result is the one later calls hit")
	require.Equal(t, "made again", again.Unwrap().(*decodeMissTestObj).Name)
}
