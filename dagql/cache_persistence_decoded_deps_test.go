package dagql

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/vektah/gqlparser/v2/ast"
	"gotest.tools/v3/assert"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
)

// persistDecodeOwnerObj models a module object: its persisted payload carries
// only its own fields, while the class template that decodes it supplies a
// result (the module) that the decoded payload keeps using afterwards.
type persistDecodeOwnerObj struct {
	Name   string
	module AnyResult
}

type persistedDecodeOwnerObj struct {
	Name string `json:"name"`
}

func (*persistDecodeOwnerObj) Type() *ast.Type {
	return &ast.Type{NamedType: "PersistDecodeOwnerObj", NonNull: true}
}

func (obj *persistDecodeOwnerObj) EncodePersistedObject(context.Context, *PersistEncodeContext) (PersistedObjectEncoding, error) {
	payload, err := json.Marshal(persistedDecodeOwnerObj{Name: obj.Name})
	if err != nil {
		return PersistedObjectEncoding{}, err
	}
	return PersistedObjectEncoding{JSON: payload}, nil
}

// DecodePersistedObject runs on the decoding class's template, so the module
// comes from that template rather than from the persisted bytes.
func (obj *persistDecodeOwnerObj) DecodePersistedObject(_ context.Context, _ *PersistDecodeContext, payload json.RawMessage) (Typed, error) {
	var persisted persistedDecodeOwnerObj
	if err := json.Unmarshal(payload, &persisted); err != nil {
		return nil, err
	}
	return &persistDecodeOwnerObj{Name: persisted.Name, module: obj.module}, nil
}

func (obj *persistDecodeOwnerObj) DecodedDependencyResults() []AnyResult {
	if obj == nil || obj.module == nil {
		return nil
	}
	return []AnyResult{obj.module}
}

// HeldResults reports the module, as a module object does when it is an item of
// a list that a row borrows.
func (obj *persistDecodeOwnerObj) HeldResults() []AnyResult {
	return obj.DecodedDependencyResults()
}

func init() {
	RegisterPersistedObjectFamily(PersistedObjectFamily{
		Name:    "dagql_test.PersistDecodeOwnerObj",
		Typed:   (*persistDecodeOwnerObj)(nil),
		Visitor: PersistedNoReferences{},
	})
}

func newPersistDecodeOwnerTestServer(module AnyResult) *Server {
	srv, err := NewServer(context.Background(), &persistCodecRoot{})
	if err != nil {
		panic(err)
	}
	srv.InstallObject(NewClass(srv, ClassOpts[*persistDecodeOwnerObj]{Typed: &persistDecodeOwnerObj{module: module}}))
	Fields[*persistCodecRoot]{
		Func("owned", func(context.Context, *persistCodecRoot, struct{}) (*persistDecodeOwnerObj, error) {
			return &persistDecodeOwnerObj{Name: "single", module: module}, nil
		}).IsPersistable(),
		Func("ownedList", func(context.Context, *persistCodecRoot, struct{}) ([]*persistDecodeOwnerObj, error) {
			return []*persistDecodeOwnerObj{
				{Name: "first", module: module},
				{Name: "second", module: module},
			}, nil
		}).IsPersistable(),
	}.Install(srv)
	// A list of lists that a module returns, whose inner lists are present
	// optionals, holding objects that keep the module.
	inner := DynamicResultArrayOutput{Elem: &persistDecodeOwnerObj{}}
	optionalInner := DynamicNullable{Elem: inner}
	Fields[*persistCodecRoot]{{
		Spec: &FieldSpec{Name: "ownedOptionalLists", Type: DynamicResultArrayOutput{Elem: optionalInner}, IsPersistable: true},
		Func: func(ctx context.Context, _ ObjectResult[*persistCodecRoot], _ map[string]Input, _ call.View) (AnyResult, error) {
			return moduleStyleList(ctx, optionalInner, []any{
				presentItem{[]any{&persistDecodeOwnerObj{Name: "first", module: module}, &persistDecodeOwnerObj{Name: "second", module: module}}},
			})
		},
	}}.Install(srv)
	return srv
}

func persistDecodeOwnerContext(t *testing.T, cache *Cache, srv *Server, session string) context.Context {
	t.Helper()
	ctx := engine.ContextWithClientMetadata(t.Context(), &engine.ClientMetadata{
		ClientID:  session,
		SessionID: session,
	})
	ctx = ContextWithCall(ctx, &ResultCall{
		Kind:  ResultCallKindField,
		Type:  NewResultCallType((&persistCodecRoot{}).Type()),
		Field: "persist-decode-owner-root",
	})
	ctx = ContextWithCache(ctx, cache)
	if srv != nil {
		ctx = srvToContext(ctx, srv)
	}
	t.Cleanup(func() { _ = cache.ReleaseSession(context.Background(), session) })
	return ctx
}

func persistDecodeOwnerModule(t *testing.T, ctx context.Context, cache *Cache, session, op string) AnyResult {
	t.Helper()
	frame := cacheTestIntCall(op)
	module, err := cache.GetOrInitCall(ctx, session, noopTypeResolver{}, &CallRequest{ResultCall: frame}, ValueFunc(cacheTestIntResult(frame, 7)))
	assert.NilError(t, err)
	return module
}

// An imported row's decoded payload keeps the result its decoding class
// supplied, which only the decoding session acquired. The row must own that
// result from the moment the payload is served, and release it with the row.
func TestCachePersistenceDecodedPayloadOwnsDecoderSuppliedResults(t *testing.T) {
	for _, field := range []string{"owned", "ownedList", "ownedOptionalLists"} {
		t.Run(field, func(t *testing.T) {
			t.Parallel()
			dbPath := filepath.Join(t.TempDir(), "cache.db")

			cacheA, err := NewCache(t.Context(), dbPath, nil, nil)
			assert.NilError(t, err)
			ctxA := persistDecodeOwnerContext(t, cacheA, nil, "producer")
			moduleA := persistDecodeOwnerModule(t, ctxA, cacheA, "producer", "decode-owner-module-a")
			srvA := newPersistDecodeOwnerTestServer(moduleA)
			ctxA = srvToContext(ctxA, srvA)
			resA, err := srvA.root.Select(ctxA, srvA, Selector{Field: field})
			assert.NilError(t, err)
			rowID := uint64(resA.cacheSharedResult().id)
			assert.Assert(t, rowID != 0)
			assert.NilError(t, cacheA.ReleaseSession(ctxA, "producer"))
			assert.NilError(t, cacheA.persistCurrentState(t.Context()))
			assert.NilError(t, cacheA.Close(context.Background()))

			cacheB, err := NewCache(t.Context(), dbPath, nil, nil)
			assert.NilError(t, err)
			t.Cleanup(func() { assert.NilError(t, cacheB.Close(context.Background())) })
			assert.Equal(t, CachePersistenceResetNone, cacheB.PersistenceResetReason())

			decoderCtx := persistDecodeOwnerContext(t, cacheB, nil, "decoder")
			moduleB := persistDecodeOwnerModule(t, decoderCtx, cacheB, "decoder", "decode-owner-module-b")
			moduleBID := uint64(moduleB.cacheSharedResult().id)
			srvB := newPersistDecodeOwnerTestServer(moduleB)
			decoderCtx = srvToContext(decoderCtx, srvB)

			// A template whose result is detached cannot be owned: the decode
			// must fail before installing the payload, so that a later demand
			// with a usable template decodes cleanly.
			detached := newPersistDecodeOwnerTestServer(cacheTestDetachedResult(cacheTestIntCall("decode-owner-detached"), NewInt(9)))
			_, err = cacheB.LoadResultByResultID(decoderCtx, "decoder", detached, rowID)
			assert.ErrorContains(t, err, "declares a detached")
			cacheB.egraphMu.RLock()
			row := cacheB.resultsByID[sharedResultID(rowID)]
			installed := row != nil && row.hasValue
			cacheB.egraphMu.RUnlock()
			assert.Assert(t, !installed, "a failed retention must not leave the payload installed")

			loaded, err := cacheB.LoadResultByResultID(decoderCtx, "decoder", srvB, rowID)
			assert.NilError(t, err)
			assertDecodeOwnerModules := func(t *testing.T, res AnyResult) {
				t.Helper()
				var objs []*persistDecodeOwnerObj
				var collect func(res AnyResult)
				collect = func(res AnyResult) {
					if inner, present := res.DerefValue(); present && inner != nil {
						res = inner
					}
					if list, ok := UnwrapAs[DynamicResultArrayOutput](res); ok {
						for _, item := range list.Values {
							collect(item)
						}
						return
					}
					obj, ok := UnwrapAs[*persistDecodeOwnerObj](res)
					assert.Assert(t, ok)
					objs = append(objs, obj)
				}
				collect(res)
				assert.Assert(t, len(objs) > 0)
				for _, obj := range objs {
					assert.Equal(t, moduleBID, uint64(obj.module.cacheSharedResult().id), "the payload keeps the decoder's module")
				}
			}
			// Reading each item of a list of lists as a result makes its row, which
			// depends on the module the item holds.
			readItems := func(ctx context.Context, res AnyResult) {
				t.Helper()
				var read func(res AnyResult)
				read = func(res AnyResult) {
					if inner, present := res.DerefValue(); present && inner != nil {
						res = inner
					}
					list, ok := UnwrapAs[DynamicResultArrayOutput](res)
					if !ok {
						return
					}
					for i := range list.Values {
						item, err := res.NthValue(ctx, i+1)
						assert.NilError(t, err)
						read(item)
					}
				}
				read(res)
			}
			assertDecodeOwnerModules(t, loaded)
			cacheB.egraphMu.RLock()
			owns := cacheB.resultsByID[sharedResultID(rowID)].deps.has(sharedResultID(moduleBID))
			cacheB.egraphMu.RUnlock()
			assert.Assert(t, owns, "the decoded row must own the decoder-supplied module")

			// The decoding session ends; the module outlives it through the row.
			assert.NilError(t, cacheB.ReleaseSession(decoderCtx, "decoder"))
			laterCtx := persistDecodeOwnerContext(t, cacheB, srvB, "later")
			_, err = cacheB.LoadResultByResultID(laterCtx, "later", srvB, moduleBID)
			assert.NilError(t, err, "the module must survive the decoding session")
			again, err := cacheB.LoadResultByResultID(laterCtx, "later", srvB, rowID)
			assert.NilError(t, err)
			assertDecodeOwnerModules(t, again)
			if field == "ownedOptionalLists" {
				readItems(laterCtx, again)
			}
			assert.NilError(t, cacheB.ReleaseSession(laterCtx, "later"))

			// Pruning the persisted row releases the module with it: the edge
			// is ordinary ownership, not a leak.
			_, err = cacheB.Prune(t.Context(), []CachePrunePolicy{{All: true}})
			assert.NilError(t, err)
			assert.Equal(t, 0, cacheB.Size())
		})
	}
}
