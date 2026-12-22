package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/dagger/dagger/dagql"
)

// A list that a module returns keeps its items inline, and an item gets a row of
// its own when something reads it. The row's record names the results its item
// holds (the handle of the item's field), and a row may name only its direct
// dependencies, or the engine refuses to export it, and refuses to open a store
// that holds it. These tests read items of a module's lists that hold handles,
// and require their rows, and the rows of the lists above them, to depend on the
// handles and on the module.

// heldItemFixture is a module whose object type "item" has fields that hold
// other items: a handle (peer), a list of them (peers), an optional one (maybe),
// an inline one (inline), and an optional list of them (items).
type heldItemFixture struct {
	t        *testing.T
	f        *moduleOwnershipTest
	ctx      context.Context
	mod      dagql.ObjectResult[*Module]
	itemDef  *ObjectTypeDef
	itemType dagql.ObjectResult[*TypeDef]
	// optionalItemType is the type of an optional item.
	optionalItemType dagql.ObjectResult[*TypeDef]
	handles          int
	lists            int
}

func newHeldItemFixture(t *testing.T) *heldItemFixture {
	t.Helper()
	f := newModuleOwnershipTest(t)
	installCtx := f.session("install")
	mod := f.module(installCtx, "item", moduleOwnershipModuleOpts{})
	itemDef := mod.Self().ObjectDefs[0].Self().AsObject.Value.Self()
	itemRef := newTypeDefDetachedResult(t, f.dag, "item-ref", NewObjectTypeDef("item", "", nil))
	// The type of the items of a list is attached: an optional list reads its
	// type back from the server.
	itemType := newTypeDefAttachedResult(t, installCtx, f.cache, f.dag, "item-ref-type", (&TypeDef{}).WithObjectTypeDef(itemRef))
	listDef := newTypeDefDetachedResult(t, f.dag, "items-list", &ListTypeDef{ElementTypeDef: itemType})
	listType := newTypeDefDetachedResult(t, f.dag, "items-list-type", (&TypeDef{}).WithListOf(listDef))
	maybeType := newTypeDefDetachedResult(t, f.dag, "maybe-type", (&TypeDef{}).WithObjectTypeDef(itemRef).WithOptional(true))
	optionalListType := newTypeDefDetachedResult(t, f.dag, "items-optional-list-type", (&TypeDef{}).WithListOf(listDef).WithOptional(true))
	for name, typ := range map[string]dagql.ObjectResult[*TypeDef]{"peer": itemType, "peers": listType, "maybe": maybeType, "inline": itemType, "items": optionalListType} {
		itemDef.Fields = append(itemDef.Fields, newTypeDefDetachedResult(t, f.dag, name+"-field", NewFieldTypeDef(name, typ, "", nil)))
	}
	f.install(installCtx, f.dag, mod)
	return &heldItemFixture{
		t:        t,
		f:        f,
		ctx:      dagql.ContextWithServer(f.session("producer"), f.dag),
		mod:      mod,
		itemDef:  itemDef,
		itemType: itemType,

		optionalItemType: maybeType,
	}
}

// handle returns a result of type item that the producer's session holds, for
// an item to hold in a field.
func (fx *heldItemFixture) handle() dagql.AnyResult {
	fx.t.Helper()
	fx.handles++
	name := fmt.Sprintf("handle-%d", fx.handles)
	peer := &ModuleObject{Module: fx.mod, TypeDef: fx.itemDef, Fields: map[string]any{"message": name}}
	res, err := dagql.NewObjectResultForCall(peer, fx.f.dag, moduleObjectTestSyntheticCall(name, peer))
	require.NoError(fx.t, err)
	held, err := fx.f.cache.AttachResult(fx.ctx, "producer", fx.f.dag, res)
	require.NoError(fx.t, err)
	return held
}

// handleID returns the encoded ID of a handle, as an SDK stores an object in a
// private field.
func (fx *heldItemFixture) handleID(handle dagql.AnyResult) string {
	fx.t.Helper()
	id, err := handle.ID()
	require.NoError(fx.t, err)
	encoded, err := id.Encode()
	require.NoError(fx.t, err)
	return encoded
}

// attach attaches a result as the producer's session does.
func (fx *heldItemFixture) attach(res dagql.AnyResult) (dagql.AnyResult, error) {
	return fx.f.cache.AttachResult(fx.ctx, "producer", fx.f.dag, res)
}

// itemList returns the list a function of the module returns: items, nested in
// as many lists as depth says, as the module's SDK returned them.
func (fx *heldItemFixture) itemList(depth int, items []any) dagql.AnyResult {
	fx.t.Helper()
	fx.lists++
	listType := ModType(&ListType{Elem: fx.itemType, Underlying: &ModuleObjectType{mod: fx.mod, typeDef: fx.itemDef}})
	value := any(items)
	astType := &ast.Type{Elem: &ast.Type{NamedType: fx.itemDef.Name, NonNull: true}, NonNull: true}
	elemDef := fx.itemType
	for level := 2; level <= depth; level++ {
		name := fmt.Sprintf("list-%d-level-%d", fx.lists, level)
		listDef := newTypeDefDetachedResult(fx.t, fx.f.dag, name, &ListTypeDef{ElementTypeDef: elemDef})
		elemDef = newTypeDefDetachedResult(fx.t, fx.f.dag, name+"-type", (&TypeDef{}).WithListOf(listDef))
		listType = &ListType{Elem: elemDef, Underlying: listType}
		value = []any{value}
		astType = &ast.Type{Elem: astType, NonNull: true}
	}
	frame := &dagql.ResultCall{
		Kind:        dagql.ResultCallKindSynthetic,
		SyntheticOp: fmt.Sprintf("items-%d", fx.lists),
		Type:        dagql.NewResultCallType(astType),
	}
	list, err := fx.f.cache.GetOrInitCall(fx.ctx, "producer", fx.f.dag, &dagql.CallRequest{ResultCall: frame}, func(ctx context.Context) (dagql.AnyResult, error) {
		return listType.ConvertFromSDKResult(dagql.ContextWithCall(ctx, frame), value)
	})
	require.NoError(fx.t, err)
	return list
}

// optionalItemList returns the list a function of the module returns when its
// items are optionals.
func (fx *heldItemFixture) optionalItemList(items []any) dagql.AnyResult {
	fx.t.Helper()
	fx.lists++
	listType := &ListType{
		Elem:       fx.optionalItemType,
		Underlying: &NullableType{InnerDef: fx.itemType, Inner: &ModuleObjectType{mod: fx.mod, typeDef: fx.itemDef}},
	}
	frame := &dagql.ResultCall{
		Kind:        dagql.ResultCallKindSynthetic,
		SyntheticOp: fmt.Sprintf("optional-items-%d", fx.lists),
		Type:        dagql.NewResultCallType(&ast.Type{Elem: &ast.Type{NamedType: fx.itemDef.Name}, NonNull: true}),
	}
	list, err := fx.f.cache.GetOrInitCall(fx.ctx, "producer", fx.f.dag, &dagql.CallRequest{ResultCall: frame}, func(ctx context.Context) (dagql.AnyResult, error) {
		return listType.ConvertFromSDKResult(dagql.ContextWithCall(ctx, frame), items)
	})
	require.NoError(fx.t, err)
	return list
}

// rowOf returns the number of the row res is attached as.
func (fx *heldItemFixture) rowOf(res dagql.AnyResult) uint64 {
	fx.t.Helper()
	id, err := res.ID()
	require.NoError(fx.t, err)
	return id.EngineResultID()
}

// requireDependsOn requires the row of res to depend directly on the rows
// handles are attached as, and on the module's.
func (fx *heldItemFixture) requireDependsOn(res dagql.AnyResult, handles []uint64) {
	fx.t.Helper()
	row := fx.rowOf(res)
	var deps []uint64
	for _, result := range fx.f.cache.DebugEGraphSnapshot().Results {
		if result.SharedResultID == row {
			deps = result.ExplicitDeps
		}
	}
	require.NotEmpty(fx.t, deps, "row %d has no dependency", row)
	for _, handle := range append([]uint64{fx.rowOf(fx.mod)}, handles...) {
		require.Contains(fx.t, deps, handle, "row %d doesn't depend on row %d, which its item holds", row, handle)
	}
}

// The row of an item of a module's list that holds a handle depends on the
// handle and on the module, whichever field holds the handle.
func TestModuleListItemRowDependsOnWhatItHolds(t *testing.T) {
	t.Parallel()
	fx := newHeldItemFixture(t)
	handle := func() (string, uint64) {
		h := fx.handle()
		return fx.handleID(h), fx.rowOf(h)
	}
	peer, peerRow := handle()
	inListID, inListRow := handle()
	inPeerID, inPeerRow := handle()
	maybe, maybeRow := handle()
	deep, deepRow := handle()
	list := fx.itemList(1, []any{
		map[string]any{"message": "peer", "peer": peer},
		map[string]any{"message": "peers", "peers": []any{inListID, map[string]any{"message": "in a list", "peer": inPeerID}}},
		map[string]any{"message": "maybe", "maybe": maybe},
		map[string]any{"message": "inline", "inline": map[string]any{"message": "inner", "peer": deep}},
		map[string]any{"message": "none", "maybe": nil},
	})
	for nth, handles := range [][]uint64{{peerRow}, {inListRow, inPeerRow}, {maybeRow}, {deepRow}, nil} {
		item, err := list.NthValue(fx.ctx, nth+1)
		require.NoError(t, err)
		fx.requireDependsOn(item, handles)
	}
}

// The row of a list inside a list of lists depends on the handles of the items
// below it, and so does the row of each item.
func TestModuleNestedListRowsDependOnWhatTheirItemsHold(t *testing.T) {
	t.Parallel()
	fx := newHeldItemFixture(t)
	first, second := fx.handle(), fx.handle()
	list := fx.itemList(3, []any{
		map[string]any{"message": "a", "peer": fx.handleID(first)},
		map[string]any{"message": "b", "peers": []any{fx.handleID(second)}},
	})
	middle, err := list.NthValue(fx.ctx, 1)
	require.NoError(t, err)
	fx.requireDependsOn(middle, []uint64{fx.rowOf(first), fx.rowOf(second)})
	inner, err := middle.NthValue(fx.ctx, 1)
	require.NoError(t, err)
	fx.requireDependsOn(inner, []uint64{fx.rowOf(first), fx.rowOf(second)})
	for nth, handle := range []dagql.AnyResult{first, second} {
		item, err := inner.NthValue(fx.ctx, nth+1)
		require.NoError(t, err)
		fx.requireDependsOn(item, []uint64{fx.rowOf(handle)})
	}
}

// fieldRows returns the rows of the calls of a field, not those of its items,
// with the rows they depend on, as the cache snapshot of the engine's debug
// endpoint lists them.
func (fx *heldItemFixture) fieldRows(field string) map[uint64][]uint64 {
	fx.t.Helper()
	var snapshot bytes.Buffer
	require.NoError(fx.t, fx.f.cache.WriteDebugCacheSnapshot(&snapshot))
	var decoded struct {
		Results []struct {
			ID         uint64   `json:"shared_result_id"`
			Deps       []uint64 `json:"explicit_dep_ids"`
			ResultCall *struct {
				Field string `json:"field"`
				Nth   int64  `json:"nth"`
			} `json:"result_call"`
		} `json:"results"`
	}
	require.NoError(fx.t, json.Unmarshal(snapshot.Bytes(), &decoded))
	rows := map[uint64][]uint64{}
	for _, result := range decoded.Results {
		if result.ResultCall != nil && result.ResultCall.Field == field && result.ResultCall.Nth == 0 {
			rows[result.ID] = result.Deps
		}
	}
	return rows
}

// An owner whose list fields reach an SDK first has them made as results of
// their own, and the row of each depends on what its items hold, whether the
// field is an optional list or not.
func TestModuleListFieldRowDependsOnWhatItsItemsHold(t *testing.T) {
	t.Parallel()
	for _, field := range []string{"peers", "items"} {
		t.Run(field, func(t *testing.T) {
			t.Parallel()
			fx := newHeldItemFixture(t)
			handle := fx.handle()
			owner := &ModuleObject{Module: fx.mod, TypeDef: fx.itemDef, Fields: map[string]any{
				"message": "owner",
				field:     []any{map[string]any{"message": "in the list", "peer": fx.handleID(handle)}},
			}}
			self, err := dagql.NewObjectResultForCall(owner, fx.f.dag, moduleObjectTestSyntheticCall("owner-"+field, owner))
			require.NoError(t, err)
			attached, err := fx.attach(self)
			require.NoError(t, err)
			require.Empty(t, fx.fieldRows(field), "nothing has made a row of the field yet")

			_, err = (&ModuleObjectType{mod: fx.mod, typeDef: fx.itemDef}).ConvertToSDKInput(fx.ctx, attached)
			require.NoError(t, err)
			rows := fx.fieldRows(field)
			require.Len(t, rows, 1, "reading the owner made the field's list a result")
			for row, deps := range rows {
				for _, want := range []uint64{fx.rowOf(fx.mod), fx.rowOf(handle)} {
					require.Contains(t, deps, want, "the list's row %d doesn't depend on row %d, which its items hold", row, want)
				}
			}
		})
	}
}

// The row of a present optional item depends on what the item holds.
func TestModuleOptionalListItemRowDependsOnWhatItHolds(t *testing.T) {
	t.Parallel()
	fx := newHeldItemFixture(t)
	handle := fx.handle()
	list := fx.optionalItemList([]any{
		map[string]any{"message": "present", "peer": fx.handleID(handle)},
		nil,
	})
	row, err := list.NthValue(fx.ctx, 1)
	require.NoError(t, err)
	fx.requireDependsOn(row, []uint64{fx.rowOf(handle)})
}
