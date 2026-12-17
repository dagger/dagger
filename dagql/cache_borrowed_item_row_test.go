package dagql

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/engine/snapshots/config"
)

// These tests pin what the row of an item of a module's list needs when it
// borrows the list's inline value (Result.NthValue): the item's attach hook ran
// when the list attached, so it does not run for the row, and the row's record
// names the results its item holds all the same. A row may name only its direct
// dependencies, or the engine refuses to export it and refuses to open a store
// that holds it. persistChildLoadObj stands for a module object that holds the
// handle of another result in a field.

// HeldResults reports the one result the object holds.
func (obj *persistChildLoadObj) HeldResults() []AnyResult {
	if obj == nil || obj.Child == nil {
		return nil
	}
	return []AnyResult{obj.Child}
}

// heldChild is a detached handle for an object to hold, which the object's
// attach hook attaches.
func heldChild(t testing.TB, name string) AnyResult {
	t.Helper()
	child, err := NewResultForCall(String(name), &ResultCall{
		Kind:  ResultCallKindField,
		Type:  NewResultCallType(String("").Type()),
		Field: name,
	})
	require.NoError(t, err)
	return child
}

// itemListType is the declared type of a list of items, and of an item.
func itemListType(optional bool) (list DynamicResultArrayOutput, elem Typed) {
	elem = &persistChildLoadObj{}
	if optional {
		elem = DynamicNullable{Elem: elem}
	}
	return DynamicResultArrayOutput{Elem: elem}, elem
}

// An item as the module returned it, or that item as a present optional.
func heldItem(item any, optional bool) any {
	if optional {
		return presentItem{item}
	}
	return item
}

// itemOf is the item a row of a list holds: the row of a present optional item
// holds it through its optional.
func itemOf(t testing.TB, row AnyResult) *persistChildLoadObj {
	t.Helper()
	inner, present := row.DerefValue()
	require.True(t, present)
	return inner.Unwrap().(*persistChildLoadObj)
}

// The row of an item that holds a handle depends on the handle, whether the
// item is an optional or not.
func TestBorrowedListItemRowDependsOnWhatItHolds(t *testing.T) {
	t.Parallel()
	for _, optional := range []bool{false, true} {
		t.Run(fmt.Sprintf("optional %t", optional), func(t *testing.T) {
			t.Parallel()
			e := newListItemTestEnv(t)
			e.srv.InstallObject(NewClass(e.srv, ClassOpts[*persistChildLoadObj]{}))
			listType, elem := itemListType(optional)
			e.field("held", listType, 3600, func(ctx context.Context) (AnyResult, error) {
				return moduleStyleList(ctx, elem, []any{heldItem(&persistChildLoadObj{Child: heldChild(t, "handle")}, optional)})
			})
			ctx := e.session("session-1")
			list, err := e.attach(ctx, "session-1").Select(ctx, e.srv, Selector{Field: "held"})
			require.NoError(t, err)
			row, err := list.NthValue(ctx, 1)
			require.NoError(t, err)
			require.NotZero(t, row.cacheSharedResult().id, "reading the item makes its row")
			child := itemOf(t, row).Child
			require.NotZero(t, child.cacheSharedResult().id, "the list attached the item's handle")

			e.c.egraphMu.RLock()
			depends := row.cacheSharedResult().deps.has(child.cacheSharedResult().id)
			e.c.egraphMu.RUnlock()
			require.True(t, depends, "the item's row depends on the handle its record names")
		})
	}
}

// installHeldItemClass installs the class of the item, with a persisted field:
// a result that is saved takes the rows it depends on with it, the row of the
// item among them.
func installHeldItemClass(srv *Server) {
	srv.InstallObject(NewClass(srv, ClassOpts[*persistChildLoadObj]{}))
	Fields[*persistChildLoadObj]{
		Func("label", func(context.Context, *persistChildLoadObj, struct{}) (String, error) { return "label", nil }).IsPersistable(),
	}.Install(srv)
}

// borrowedItemStore is a persisted cache that holds a list of one item that
// holds a handle, the row made for the item when it was read, and a persisted
// result of that row, which the store saves with the row.
type borrowedItemStore struct {
	ctx     context.Context
	cache   *Cache
	srv     *Server
	list    AnyResult
	listID  uint64
	childID uint64
	row     AnyResult
}

func newBorrowedItemStore(t *testing.T, path string, optional bool) *borrowedItemStore {
	t.Helper()
	ctx, cache, srv := persistedListTestCache(t, path)
	installHeldItemClass(srv)
	child := persistedListTestResult(t, ctx, cache, srv, "held-child", String("held"))
	listType, elem := itemListType(optional)
	frame := &ResultCall{Kind: ResultCallKindField, Field: "held", Type: NewResultCallType(elem.Type()), Nth: 1}
	var item AnyResult = cacheTestDetachedObjectResult(frame, srv, &persistChildLoadObj{Child: child})
	if optional {
		item = item.NullableWrapped()
	}
	listType.Values = []AnyResult{item}
	list := persistedListTestResult(t, ctx, cache, srv, "held", listType)
	listID, err := cache.PersistedResultID(list)
	require.NoError(t, err)
	childID, err := cache.PersistedResultID(child)
	require.NoError(t, err)
	row, err := list.NthValue(ctx, 1)
	require.NoError(t, err)
	require.NotZero(t, row.cacheSharedResult().id, "reading the item makes its row")
	inner, present := row.DerefValue()
	require.True(t, present)
	obj, ok := inner.(AnyObjectResult)
	require.True(t, ok, "the item is %T", inner)
	var label String
	require.NoError(t, srv.Select(ctx, obj, &label, Selector{Field: "label"}))
	return &borrowedItemStore{ctx: ctx, cache: cache, srv: srv, list: list, listID: listID, childID: childID, row: row}
}

// The row of an item that holds a handle can be exported, whether the item is an
// optional or not.
func TestBorrowedListItemRowIsExportable(t *testing.T) {
	t.Parallel()
	for _, optional := range []bool{false, true} {
		t.Run(fmt.Sprintf("optional %t", optional), func(t *testing.T) {
			t.Parallel()
			s := newBorrowedItemStore(t, "", optional)
			require.NoError(t, s.cache.WithExportedValues(s.ctx, ValueSelection{Roots: []AnyResult{s.row}, EveryRoot: true}, config.RefConfig{}, func(context.Context, *ExportedValues) error {
				return nil
			}), "the item's row can't be exported")
		})
	}
}

// An engine that stops after it read such an item opens the store it saved,
// with its cache ID. A stored row that names a result it doesn't depend on
// fails the whole import, which wipes the store and starts the engine cold,
// under a new cache ID.
func TestStoreHoldingBorrowedListItemRowOpens(t *testing.T) {
	t.Parallel()
	for _, optional := range []bool{false, true} {
		t.Run(fmt.Sprintf("optional %t", optional), func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "cache.db")
			s := newBorrowedItemStore(t, path, optional)
			ctx, cache := s.ctx, s.cache
			cacheID := cache.Identity().ID
			for range 2 {
				require.NoError(t, cache.ReleaseSession(ctx, "test-session"))
				require.NoError(t, cache.Close(ctx))
				var srv *Server
				ctx, cache, srv = persistedListTestCache(t, path)
				installHeldItemClass(srv)
				require.Equal(t, CachePersistenceResetNone, cache.PersistenceResetReason(), "the engine kept its store")
				require.True(t, cache.OpenedExisting(), "the engine opened the store it saved")
				require.Equal(t, cacheID, cache.Identity().ID, "the engine kept its cache ID")
				list, err := cache.LoadResultByResultID(ctx, "test-session", srv, s.listID)
				require.NoError(t, err)
				row, err := list.NthValue(ctx, 1)
				require.NoError(t, err)
				require.EqualValues(t, s.childID, itemOf(t, row).Child.cacheSharedResult().id, "the item holds the handle that was saved")
			}
		})
	}
}
