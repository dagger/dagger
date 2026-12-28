package dagql

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"
	"gotest.tools/v3/assert"

	"github.com/dagger/dagger/dagql/call"
)

// These tests pin what a list of lists a module returns needs from the cache:
// each item read at its own position, at any depth, in one session, in two
// entries of one list recipe, and after a restart. A module builds its lists
// in core.ListType.ConvertFromSDKResult, which moduleStyleList models: the
// integration test for the real conversion is in core/integration
// (TestDiskPersistenceAcrossRestart, "a list of lists a module returns").

// listItemTestEnv is a cache with a server and a detached parent object, to
// install list-returning fields on and select them from sessions.
type listItemTestEnv struct {
	t      *testing.T
	base   context.Context
	c      *Cache
	srv    *Server
	parent ObjectResult[*cacheTestObject]
}

func newListItemTestEnv(t *testing.T) *listItemTestEnv {
	t.Helper()
	base := cacheTestContext(t.Context())
	c, err := NewCache(base, "", nil, nil)
	assert.NilError(t, err)
	base = ContextWithCache(base, c)
	srv := cacheTestServer(t)
	parent := cacheTestDetachedObjectResult(&ResultCall{
		Kind:  ResultCallKindField,
		Type:  NewResultCallType((&cacheTestObject{}).Type()),
		Field: "parent",

		FollowsFromInputs: true,
	}, srv, &cacheTestObject{Value: 1})
	return &listItemTestEnv{t: t, base: base, c: c, srv: srv, parent: parent}
}

func (e *listItemTestEnv) session(id string) context.Context {
	return srvToContext(cacheTestSessionContext(e.base, id), e.srv)
}

// attach attaches the parent for a session. A module function's receiver is an
// attached result, and an item call that names a call is resolved to the row
// of its receiver, so the receiver needs a row.
func (e *listItemTestEnv) attach(ctx context.Context, sessionID string) ObjectResult[*cacheTestObject] {
	e.t.Helper()
	res, err := e.c.AttachResult(ctx, sessionID, e.srv, e.parent)
	assert.NilError(e.t, err)
	obj, ok := res.(ObjectResult[*cacheTestObject])
	assert.Assert(e.t, ok, "attached parent is %T", res)
	return obj
}

// field installs a field of the parent's type that returns what fn returns,
// the way a module function returns the result of converting an SDK value.
func (e *listItemTestEnv) field(name string, typ Typed, ttl int64, fn func(context.Context) (AnyResult, error)) {
	e.t.Helper()
	Fields[*cacheTestObject]{{
		Spec: &FieldSpec{Name: name, Type: typ, TTL: ttl},
		Func: func(ctx context.Context, _ ObjectResult[*cacheTestObject], _ map[string]Input, _ call.View) (AnyResult, error) {
			return fn(ctx)
		},
	}}.Install(e.srv)
}

// expire makes the entry a list result holds expired, as it is once its TTL
// passes while a session still uses it.
func (e *listItemTestEnv) expire(list AnyResult) {
	e.c.egraphMu.Lock()
	list.cacheSharedResult().expiresAtUnix = time.Now().Add(-time.Hour).Unix()
	e.c.egraphMu.Unlock()
}

// moduleStyleList builds a list the way core's ListType.ConvertFromSDKResult
// does: an item is a detached result whose call is the current call with the
// item's position and the element type, except a handle, which is the result
// it already is. Items are strings, inlineRefItems, holderObjs, handles,
// presentItem and absentItem (an optional's two cases) or nested []any.
func moduleStyleList(ctx context.Context, elem Typed, items []any) (AnyResult, error) {
	arr := DynamicResultArrayOutput{Elem: elem}
	for i, item := range items {
		itemCtx := ctx
		if cur := CurrentCall(ctx); cur != nil {
			itemCall := cur.clone()
			itemCall.Nth = int64(i + 1)
			if itemCall.Type != nil {
				itemCall.Type = itemCall.Type.Elem
			}
			itemCtx = ContextWithCall(ctx, itemCall)
		}
		res, err := moduleStyleItem(itemCtx, elem, item)
		if err != nil {
			return nil, err
		}
		arr.Values = append(arr.Values, res)
	}
	return NewResultForCurrentCall(ctx, arr)
}

// moduleStyleItem converts one item of declared type typ, as a module does.
func moduleStyleItem(ctx context.Context, typ Typed, item any) (AnyResult, error) {
	switch x := item.(type) {
	case string:
		return NewResultForCurrentCall(ctx, String(x))
	case *inlineRefItem:
		return NewResultForCurrentCall(ctx, x)
	case *holderObj:
		return NewObjectResultForCall(x, CurrentDagqlServer(ctx), CurrentCall(ctx))
	case *persistedSelfReference:
		return NewObjectResultForCall(x, CurrentDagqlServer(ctx), CurrentCall(ctx))
	case *persistChildLoadObj:
		return NewObjectResultForCall(x, CurrentDagqlServer(ctx), CurrentCall(ctx))
	case *persistDecodeOwnerObj:
		return NewObjectResultForCall(x, CurrentDagqlServer(ctx), CurrentCall(ctx))
	case []any:
		return moduleStyleList(ctx, typ.(DynamicResultArrayOutput).Elem, x)
	case presentItem:
		res, err := moduleStyleItem(ctx, typ.(DynamicNullable).Elem, x.item)
		if err != nil {
			return nil, err
		}
		return res.NullableWrapped(), nil
	case absentItem:
		return NewResultForCurrentCall(ctx, DynamicNullable{Elem: typ.(DynamicNullable).Elem})
	case AnyResult:
		// a handle: a result with an identity of its own
		return x, nil
	}
	return nil, fmt.Errorf("unsupported item %T", item)
}

// presentItem is an optional item that has a value, absentItem one that is
// null.
type presentItem struct{ item any }

type absentItem struct{}

func anyStrings(ss ...string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

func leafText(v Typed) string {
	switch x := v.(type) {
	case String:
		return x.String()
	case *inlineRefItem:
		return x.Name
	}
	return fmt.Sprintf("%T", v)
}

func readFlat(t *testing.T, ctx context.Context, list AnyResult) []string {
	t.Helper()
	var out []string
	for i := 1; i <= list.Unwrap().(Enumerable).Len(); i++ {
		item, err := list.NthValue(ctx, i)
		assert.NilError(t, err)
		out = append(out, leafText(item.Unwrap()))
	}
	return out
}

func readNested(t *testing.T, ctx context.Context, list AnyResult) [][]string {
	t.Helper()
	var out [][]string
	for i := 1; i <= list.Unwrap().(Enumerable).Len(); i++ {
		inner, err := list.NthValue(ctx, i)
		assert.NilError(t, err)
		out = append(out, readFlat(t, ctx, inner))
	}
	return out
}

// inlineRefItem models a positional item that is an inline module object: it
// refers to a handle (a result with an identity of its own, like a file in one
// of its fields) and keeps a nested object inline, with no row, so its hook
// attaches only the handle.
type inlineRefItem struct {
	Name string
	// hooks counts the runs of AttachDependencyResults, and sawHandle sees the
	// handle each run attaches; both may be nil.
	hooks     *atomic.Int32
	sawHandle func(AnyResult)
	nested    *childObj
}

func (*inlineRefItem) Type() *ast.Type { return String("").Type() }

func (it *inlineRefItem) AttachDependencyResults(ctx context.Context, self AnyResult, attach func(AnyResult) (AnyResult, error)) ([]AnyResult, error) {
	if it.hooks != nil {
		it.hooks.Add(1)
	}
	handle, err := NewResultForCall(String("handle-"+it.Name), &ResultCall{
		Kind:  ResultCallKindField,
		Type:  NewResultCallType(String("").Type()),
		Field: "handle-" + it.Name,
	})
	if err != nil {
		return nil, err
	}
	attachedHandle, err := attach(handle)
	if err != nil {
		return nil, fmt.Errorf("attach handle: %w", err)
	}
	if it.sawHandle != nil {
		it.sawHandle(attachedHandle)
	}
	it.nested = &childObj{Name: "nested-" + it.Name}
	return []AnyResult{attachedHandle}, nil
}

func inlineItems(names ...string) []any {
	out := make([]any, len(names))
	for i, n := range names {
		out[i] = &inlineRefItem{Name: n}
	}
	return out
}

// requireNoRows asserts nothing is left in the cache after every session
// ended: no row kept alive by a cycle or by an owner nobody holds.
func (e *listItemTestEnv) requireNoRows(sessions ...string) {
	e.t.Helper()
	assert.NilError(e.t, cacheRequiredSessionResourcesError(e.c))
	for _, id := range sessions {
		assert.NilError(e.t, e.c.ReleaseSession(e.session(id), id))
	}
	e.c.egraphMu.RLock()
	defer e.c.egraphMu.RUnlock()
	assert.Equal(e.t, 0, len(e.c.resultsByID), "rows left after every session ended")
}

// An item of a list follows from its list whatever the list's call declares:
// it is read out of the list's value (FieldSpec.FollowsFromInputs).
func TestListItemFollowsFromItsList(t *testing.T) {
	t.Parallel()
	e := newListItemTestEnv(t)
	e.field("strs", DynamicResultArrayOutput{Elem: String("")}, 0, func(ctx context.Context) (AnyResult, error) {
		return moduleStyleList(ctx, String(""), anyStrings("a"))
	})
	ctx := e.session("session-1")
	list, err := e.attach(ctx, "session-1").Select(ctx, e.srv, Selector{Field: "strs"})
	assert.NilError(t, err)
	assert.NilError(t, e.c.TeachContentDigest(ctx, list, digest.FromString("strs")))
	listCall, err := list.ResultCall()
	assert.NilError(t, err)
	assert.Assert(t, !listCall.FollowsFromInputs)
	assert.Assert(t, listCall.ContentDigest() != "")

	item, err := list.NthValue(ctx, 1)
	assert.NilError(t, err)
	itemCall, err := item.ResultCall()
	assert.NilError(t, err)
	assert.Assert(t, itemCall.FollowsFromInputs)
	// The other two places an item's call is made say the same.
	assert.Assert(t, listCall.cloneElement(1).FollowsFromInputs)
	assert.Assert(t, persistedListItemCall(listCall, 1).FollowsFromInputs)
	// The list's extra digests name the list, and none of the three gives
	// them to the item.
	assert.Equal(t, 0, len(itemCall.ExtraDigests))
	assert.Equal(t, 0, len(listCall.cloneElement(1).ExtraDigests))
	assert.Equal(t, 0, len(persistedListItemCall(listCall, 1).ExtraDigests))
}

// A list named by its content gives its items none of that name: a read of a
// position finds neither the list nor the item at another position by it.
func TestListItemIsNotFoundByItsListsDigest(t *testing.T) {
	t.Parallel()
	e := newListItemTestEnv(t)
	e.field("strs", DynamicResultArrayOutput{Elem: String("")}, 0, func(ctx context.Context) (AnyResult, error) {
		return moduleStyleList(ctx, String(""), anyStrings("a", "b"))
	})
	ctx := e.session("session-1")
	list, err := e.attach(ctx, "session-1").Select(ctx, e.srv, Selector{Field: "strs"})
	assert.NilError(t, err)
	assert.NilError(t, e.c.TeachContentDigest(ctx, list, digest.FromString("strs")))
	for i, want := range []string{"a", "b"} {
		item, err := list.NthValue(ctx, i+1)
		assert.NilError(t, err)
		assert.Equal(t, want, leafText(item.Unwrap()))
	}
}

// A list of lists a module returns keeps every item at its own position.
func TestModuleNestedListOfStringsKeepsItsItems(t *testing.T) {
	t.Parallel()
	e := newListItemTestEnv(t)
	inner := DynamicResultArrayOutput{Elem: String("")}
	e.field("strs", DynamicResultArrayOutput{Elem: inner}, 0, func(ctx context.Context) (AnyResult, error) {
		return moduleStyleList(ctx, inner, []any{anyStrings("a", "b"), anyStrings("c")})
	})
	ctx := e.session("session-1")
	list, err := e.attach(ctx, "session-1").Select(ctx, e.srv, Selector{Field: "strs"})
	assert.NilError(t, err)
	assert.DeepEqual(t, [][]string{{"a", "b"}, {"c"}}, readNested(t, ctx, list))

	// Each item's recipe ID has both its positions: its own, and its list's in
	// the outer list. Loading the ID gives the item back.
	seen := map[string][2]int{}
	var ids []*call.ID
	var want []string
	for outerNth, size := range []int{2, 1} {
		row, err := list.NthValue(ctx, outerNth+1)
		assert.NilError(t, err)
		for innerNth := 1; innerNth <= size; innerNth++ {
			item, err := row.NthValue(ctx, innerNth)
			assert.NilError(t, err)
			id := cacheTestMustRecipeID(t, ctx, item.(RecipeIDable))
			assert.Equal(t, int64(innerNth), id.Nth())
			assert.Assert(t, id.Receiver() != nil)
			assert.Equal(t, int64(outerNth+1), id.Receiver().Nth())
			key := id.Digest().String()
			if prev, dup := seen[key]; dup {
				t.Fatalf("items [%d][%d] and %v have one recipe ID", outerNth+1, innerNth, prev)
			}
			seen[key] = [2]int{outerNth + 1, innerNth}
			ids = append(ids, id)
			want = append(want, leafText(item.Unwrap()))
		}
	}

	// Another session holds the list while the first ends, and the item rows
	// the first made end with it. Loading each ID then misses the digest
	// lookup and walks the receivers: the list, then the inner list, then the
	// item.
	s2 := e.session("session-2")
	list2, err := e.attach(s2, "session-2").Select(s2, e.srv, Selector{Field: "strs"})
	assert.NilError(t, err)
	assert.Assert(t, list2.cacheSharedResult() == list.cacheSharedResult())
	assert.NilError(t, e.c.ReleaseSession(ctx, "session-1"))
	for i, id := range ids {
		loaded, err := e.srv.LoadType(s2, id)
		assert.NilError(t, err)
		assert.Equal(t, want[i], leafText(loaded.Unwrap()))
	}
	e.requireNoRows("session-2")
}

// Items that are handles keep the identity they came with, at any depth.
func TestModuleNestedListOfHandlesKeepsTheirIdentity(t *testing.T) {
	t.Parallel()
	e := newListItemTestEnv(t)
	for _, name := range []string{"a", "b", "c"} {
		Fields[*cacheTestObject]{{
			Spec: &FieldSpec{Name: "handle" + name, Type: String("")},
			Func: func(ctx context.Context, _ ObjectResult[*cacheTestObject], _ map[string]Input, _ call.View) (AnyResult, error) {
				return NewResultForCurrentCall(ctx, String(name))
			},
		}}.Install(e.srv)
	}
	inner := DynamicResultArrayOutput{Elem: String("")}
	var parent ObjectResult[*cacheTestObject]
	e.field("strs", DynamicResultArrayOutput{Elem: inner}, 0, func(ctx context.Context) (AnyResult, error) {
		handle := func(name string) AnyResult {
			res, err := parent.Select(ctx, e.srv, Selector{Field: "handle" + name})
			assert.NilError(t, err)
			return res
		}
		return moduleStyleList(ctx, inner, []any{[]any{handle("a"), handle("b")}, []any{handle("c")}})
	})
	ctx := e.session("session-1")
	parent = e.attach(ctx, "session-1")
	list, err := parent.Select(ctx, e.srv, Selector{Field: "strs"})
	assert.NilError(t, err)
	assert.DeepEqual(t, [][]string{{"a", "b"}, {"c"}}, readNested(t, ctx, list))
	for i, name := range []string{"a", "b", "c"} {
		want, err := parent.Select(ctx, e.srv, Selector{Field: "handle" + name})
		assert.NilError(t, err)
		pos, nth := 1, i+1
		if i == 2 {
			pos, nth = 2, 1
		}
		row, err := list.NthValue(ctx, pos)
		assert.NilError(t, err)
		item, err := row.NthValue(ctx, nth)
		assert.NilError(t, err)
		assert.Equal(t, want.cacheSharedResult().id, item.cacheSharedResult().id, "item %q is its handle", name)
	}
	e.requireNoRows("session-1")
}

// Items that are inline objects, each referring to a handle and keeping a
// nested object inline, get no row when the list is attached, read back at
// their own positions, and leave nothing behind.
func TestModuleNestedListOfInlineObjectsKeepsItsItems(t *testing.T) {
	t.Parallel()
	e := newListItemTestEnv(t)
	inner := DynamicResultArrayOutput{Elem: &inlineRefItem{}}
	e.field("objs", DynamicResultArrayOutput{Elem: inner}, 0, func(ctx context.Context) (AnyResult, error) {
		return moduleStyleList(ctx, inner, []any{inlineItems("a", "b"), inlineItems("c")})
	})
	ctx := e.session("session-1")
	list, err := e.attach(ctx, "session-1").Select(ctx, e.srv, Selector{Field: "objs"})
	assert.NilError(t, err)
	assert.Equal(t, 0, e.itemRows(), "attaching the list made a row for an item")
	assert.DeepEqual(t, [][]string{{"a", "b"}, {"c"}}, readNested(t, ctx, list))
	e.requireNoRows("session-1")
}

// Two entries of one list recipe can be live with different values (one
// expired while still in use): each session reads its own, at either depth.
func TestModuleListEntriesOfOneRecipeDoNotTradeItems(t *testing.T) {
	t.Parallel()
	for _, depth := range []int{1, 2} {
		t.Run(fmt.Sprintf("depth %d", depth), func(t *testing.T) {
			t.Parallel()
			e := newListItemTestEnv(t)
			orders := [][][]string{{{"a", "b"}, {"c"}}, {{"x"}, {"y", "z"}}}
			var calls atomic.Int32
			elem := Typed(String(""))
			typ := Typed(DynamicResultArrayOutput{Elem: elem})
			if depth == 2 {
				elem = DynamicResultArrayOutput{Elem: String("")}
				typ = DynamicResultArrayOutput{Elem: elem}
			}
			e.field("keys", typ, 3600, func(ctx context.Context) (AnyResult, error) {
				order := orders[calls.Add(1)-1]
				if depth == 1 {
					return moduleStyleList(ctx, String(""), anyStrings(order[0]...))
				}
				return moduleStyleList(ctx, elem, []any{anyStrings(order[0]...), anyStrings(order[1]...)})
			})
			s1, s2 := e.session("session-1"), e.session("session-2")
			l1, err := e.attach(s1, "session-1").Select(s1, e.srv, Selector{Field: "keys"})
			assert.NilError(t, err)
			e.expire(l1)
			l2, err := e.attach(s2, "session-2").Select(s2, e.srv, Selector{Field: "keys"})
			assert.NilError(t, err)
			assert.Equal(t, int32(2), calls.Load())
			assert.Assert(t, l1.cacheSharedResult() != l2.cacheSharedResult())
			for i, l := range []AnyResult{l1, l2} {
				ctx := []context.Context{s1, s2}[i]
				if depth == 1 {
					assert.DeepEqual(t, orders[i][0], readFlat(t, ctx, l))
				} else {
					assert.DeepEqual(t, orders[i], readNested(t, ctx, l))
				}
			}
			e.requireNoRows("session-1", "session-2")
		})
	}
}

// A function that declines reuse (DeclineReuse), as one that asked its user a
// question does, returns a list that is no other call's: two calls at one
// request each run the function and get a list of their own, in one session or
// in two. The items of each list are read at their own positions, and the row
// of an item is made by its read, as the list's item, so the items of the two
// lists never trade places, whichever list is read first.
func TestModuleListThatDeclinedReuseKeepsItsItemsToItself(t *testing.T) {
	t.Parallel()
	for _, sessions := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d sessions", sessions), func(t *testing.T) {
			t.Parallel()
			e := newListItemTestEnv(t)
			Fields[*holderObj]{}.Install(e.srv)
			inner := DynamicResultArrayOutput{Elem: &holderObj{}}
			orders := [][][]string{{{"a", "b"}, {"c"}}, {{"x"}, {"y", "z"}}}
			var calls atomic.Int32
			e.field("holders", DynamicResultArrayOutput{Elem: inner}, 3600, func(ctx context.Context) (AnyResult, error) {
				DeclineReuse(ctx)
				order := orders[calls.Add(1)-1]
				holders := func(names []string) []any {
					out := make([]any, len(names))
					for i, name := range names {
						out[i] = &holderObj{Name: name, ChildName: "child-" + name}
					}
					return out
				}
				return moduleStyleList(ctx, inner, []any{holders(order[0]), holders(order[1])})
			})
			ids := []string{"session-1", "session-1"}
			if sessions == 2 {
				ids[1] = "session-2"
			}
			var ctxs []context.Context
			var lists []AnyResult
			for _, id := range ids {
				ctx := e.session(id)
				list, err := e.attach(ctx, id).Select(ctx, e.srv, Selector{Field: "holders"})
				assert.NilError(t, err)
				ctxs = append(ctxs, ctx)
				lists = append(lists, list)
			}
			assert.Equal(t, int32(2), calls.Load(), "the second call was answered with the first's list")
			assert.Assert(t, lists[0].cacheSharedResult() != lists[1].cacheSharedResult())
			assert.Equal(t, 0, e.itemRows(), "attaching the lists made a row for an item")

			want := [][][]string{
				{{"a/child-a", "b/child-b"}, {"c/child-c"}},
				{{"x/child-x"}, {"y/child-y", "z/child-z"}},
			}
			// The second list is read between two reads of the first.
			for _, i := range []int{0, 1, 0} {
				got, err := holderNames(ctxs[i], lists[i])
				assert.NilError(t, err)
				assert.DeepEqual(t, want[i], got)
			}
			assert.Equal(t, 10, e.itemRows(), "each list has a row for each of its two inner lists and three items")
			e.requireNoRows(slices.Compact(ids)...)
		})
	}
}

// A list of lists a module returns reads back at its own positions after the
// cache is saved and restored.
func TestModuleNestedListSurvivesRestart(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "cache.db")
	ctx, cache, srv := persistedListTestCache(t, path)
	// the frames are a module's: the function's call with the item's position
	frame := func(typ Typed, nth int) *ResultCall {
		return &ResultCall{Kind: ResultCallKindField, Field: "nested", Type: NewResultCallType(typ.Type()), Nth: int64(nth)}
	}
	innerType := DynamicResultArrayOutput{Elem: String("")}
	innerList := func(nth int, ss ...string) AnyResult {
		vals := make([]AnyResult, len(ss))
		for i, s := range ss {
			item, err := NewResultForCall(String(s), frame(String(""), i+1))
			require.NoError(t, err)
			vals[i] = item
		}
		res, err := NewResultForCall(DynamicResultArrayOutput{Elem: String(""), Values: vals}, frame(innerType, nth))
		require.NoError(t, err)
		return res
	}
	list := persistedListTestResult(t, ctx, cache, srv, "nested", DynamicResultArrayOutput{
		Elem:   innerType,
		Values: []AnyResult{innerList(1, "a", "b"), innerList(2, "c")},
	})
	id, err := cache.PersistedResultID(list)
	require.NoError(t, err)
	want := [][]string{{"a", "b"}, {"c"}}
	require.Equal(t, want, readNested(t, ctx, list))
	for range 2 {
		require.NoError(t, cache.ReleaseSession(ctx, "test-session"))
		require.NoError(t, cache.Close(ctx))
		ctx, cache, srv = persistedListTestCache(t, path)
		list, err = cache.LoadResultByResultID(ctx, "test-session", srv, id)
		require.NoError(t, err)
		require.Equal(t, want, readNested(t, ctx, list))
	}
}

// listFieldOwner models a module object with a field that is a list of inline
// objects: the owner keeps the list's items inline and has no row for the
// list. Attaching it attaches only the handles those items refer to, and the
// owner owns them.
type listFieldOwner struct {
	Names   []string
	handles []AnyResult
}

func (*listFieldOwner) Type() *ast.Type {
	return &ast.Type{NamedType: "ListFieldOwner", NonNull: true}
}

var listFieldType = DynamicResultArrayOutput{Elem: &inlineRefItem{}}

func (o *listFieldOwner) AttachDependencyResults(ctx context.Context, self AnyResult, attach func(AnyResult) (AnyResult, error)) ([]AnyResult, error) {
	for _, name := range o.Names {
		handle, err := NewResultForCall(String("handle-"+name), &ResultCall{
			Kind:  ResultCallKindField,
			Type:  NewResultCallType(String("").Type()),
			Field: "handle-" + name,
		})
		if err != nil {
			return nil, err
		}
		attached, err := attach(handle)
		if err != nil {
			return nil, fmt.Errorf("attach handle: %w", err)
		}
		o.handles = append(o.handles, attached)
	}
	return o.handles, nil
}

// A fresh owner with a list field attaches the handles of its items and owns
// them, whether or not a client selects the field. The session that made the
// owner leaves, a second session holds the owner alone, and the handles
// survive because the owner owns them. Selecting the field then makes the
// list's row, and its items refer to the handles the owner holds.
func TestModuleObjectOwnsTheHandlesOfItsListField(t *testing.T) {
	t.Parallel()
	e := newListItemTestEnv(t)
	var seen []AnyResult
	Fields[*listFieldOwner]{{
		Spec: &FieldSpec{Name: "items", Type: listFieldType},
		Func: func(ctx context.Context, self ObjectResult[*listFieldOwner], _ map[string]Input, _ call.View) (AnyResult, error) {
			items := make([]any, len(self.Self().Names))
			for i, name := range self.Self().Names {
				items[i] = &inlineRefItem{Name: name, sawHandle: func(handle AnyResult) { seen = append(seen, handle) }}
			}
			return moduleStyleList(ctx, &inlineRefItem{}, items)
		},
	}}.Install(e.srv)
	e.field("owner", &listFieldOwner{}, 3600, func(ctx context.Context) (AnyResult, error) {
		return NewResultForCurrentCall(ctx, &listFieldOwner{Names: []string{"a", "b"}})
	})
	s1, s2 := e.session("session-1"), e.session("session-2")
	owner1, err := e.attach(s1, "session-1").Select(s1, e.srv, Selector{Field: "owner"})
	assert.NilError(t, err)
	owner2, err := e.attach(s2, "session-2").Select(s2, e.srv, Selector{Field: "owner"})
	assert.NilError(t, err)
	assert.Assert(t, owner1.cacheSharedResult() == owner2.cacheSharedResult(), "the sessions share the owner's entry")
	handles := owner2.Unwrap().(*listFieldOwner).handles
	assert.Equal(t, 2, len(handles))
	assert.NilError(t, e.c.ReleaseSession(s1, "session-1"))
	for _, handle := range handles {
		assert.Assert(t, e.rowExists(handle), "the owner's handle survives the session that made it")
	}
	assert.Equal(t, 0, len(seen), "attaching the owner reads no item")

	list, err := owner2.(ObjectResult[*listFieldOwner]).Select(s2, e.srv, Selector{Field: "items"})
	assert.NilError(t, err)
	assert.DeepEqual(t, []string{"a", "b"}, readFlat(t, s2, list))
	assert.Equal(t, 2, len(seen))
	for i, handle := range seen {
		assert.Assert(t, handle.cacheSharedResult() == handles[i].cacheSharedResult(), "item %d refers to the owner's handle", i+1)
	}
	e.requireNoRows("session-2")
}

// readNestedOptional reads a list of optional lists; an absent one is nil.
func readNestedOptional(t *testing.T, ctx context.Context, list AnyResult) [][]string {
	t.Helper()
	out := make([][]string, list.Unwrap().(Enumerable).Len())
	for i := range out {
		item, err := list.NthValue(ctx, i+1)
		assert.NilError(t, err)
		present, ok := item.DerefValue()
		if !ok {
			continue
		}
		out[i] = readFlat(t, ctx, present)
	}
	return out
}

// rowExists reports whether the cache still holds the row.
func (e *listItemTestEnv) rowExists(res AnyResult) bool {
	e.c.egraphMu.RLock()
	defer e.c.egraphMu.RUnlock()
	return e.c.resultsByID[res.cacheSharedResult().id] != nil
}

// A present optional list of handles keeps them: the outer list owns them, so
// they stay while the list stays, though the session that made them ended. An
// absent one stays absent.
func TestModuleListOfOptionalListsOwnsTheirHandles(t *testing.T) {
	t.Parallel()
	e := newListItemTestEnv(t)
	for _, name := range []string{"a", "b", "c"} {
		Fields[*cacheTestObject]{{
			Spec: &FieldSpec{Name: "handle" + name, Type: String("")},
			Func: func(ctx context.Context, _ ObjectResult[*cacheTestObject], _ map[string]Input, _ call.View) (AnyResult, error) {
				return NewResultForCurrentCall(ctx, String(name))
			},
		}}.Install(e.srv)
	}
	optional := DynamicNullable{Elem: DynamicResultArrayOutput{Elem: String("")}}
	var parent ObjectResult[*cacheTestObject]
	var handles []AnyResult
	e.field("opt", DynamicResultArrayOutput{Elem: optional}, 0, func(ctx context.Context) (AnyResult, error) {
		handle := func(name string) AnyResult {
			res, err := parent.Select(ctx, e.srv, Selector{Field: "handle" + name})
			assert.NilError(t, err)
			handles = append(handles, res)
			return res
		}
		return moduleStyleList(ctx, optional, []any{
			presentItem{[]any{handle("a"), handle("b")}}, absentItem{}, presentItem{[]any{handle("c")}},
		})
	})
	s1, s2 := e.session("session-1"), e.session("session-2")
	parent = e.attach(s1, "session-1")
	list, err := parent.Select(s1, e.srv, Selector{Field: "opt"})
	assert.NilError(t, err)
	want := [][]string{{"a", "b"}, nil, {"c"}}
	assert.DeepEqual(t, want, readNestedOptional(t, s1, list))

	list2, err := e.attach(s2, "session-2").Select(s2, e.srv, Selector{Field: "opt"})
	assert.NilError(t, err)
	assert.Assert(t, list2.cacheSharedResult() == list.cacheSharedResult())
	assert.Equal(t, 3, len(handles))
	assert.NilError(t, e.c.ReleaseSession(s1, "session-1"))
	for i, h := range handles {
		assert.Assert(t, e.rowExists(h), "handle %d survives the session that made it", i)
	}
	assert.DeepEqual(t, want, readNestedOptional(t, s2, list2))
	e.requireNoRows("session-2")
}

// A present optional object that refers to a handle keeps it the same way, and
// the object's attach hook runs once, whether the cache or the list runs it.
func TestModuleListOfOptionalObjectsOwnsTheirHandles(t *testing.T) {
	t.Parallel()
	e := newListItemTestEnv(t)
	var hooks atomic.Int32
	var handles []AnyResult
	sawHandle := func(h AnyResult) { handles = append(handles, h) }
	optional := DynamicNullable{Elem: &inlineRefItem{}}
	e.field("opt", DynamicResultArrayOutput{Elem: optional}, 0, func(ctx context.Context) (AnyResult, error) {
		return moduleStyleList(ctx, optional, []any{
			presentItem{&inlineRefItem{Name: "a", hooks: &hooks, sawHandle: sawHandle}},
			absentItem{},
			presentItem{&inlineRefItem{Name: "b", hooks: &hooks, sawHandle: sawHandle}},
		})
	})
	s1, s2 := e.session("session-1"), e.session("session-2")
	list, err := e.attach(s1, "session-1").Select(s1, e.srv, Selector{Field: "opt"})
	assert.NilError(t, err)
	assert.Equal(t, int32(2), hooks.Load(), "each present item's hook ran once at attach")
	list2, err := e.attach(s2, "session-2").Select(s2, e.srv, Selector{Field: "opt"})
	assert.NilError(t, err)
	assert.Assert(t, list2.cacheSharedResult() == list.cacheSharedResult())
	assert.NilError(t, e.c.ReleaseSession(s1, "session-1"))
	assert.Equal(t, 2, len(handles))
	for i, h := range handles {
		assert.Assert(t, e.rowExists(h), "handle %d survives the session that made it", i)
	}
	assert.DeepEqual(t, []string{"a", "", "b"}, func() []string {
		var out []string
		for i := 1; i <= 3; i++ {
			item, err := list2.NthValue(s2, i)
			assert.NilError(t, err)
			present, ok := item.DerefValue()
			if !ok {
				out = append(out, "")
				continue
			}
			out = append(out, leafText(present.Unwrap()))
		}
		return out
	}())
	assert.Equal(t, int32(2), hooks.Load(), "reading the items runs no hook again")
	e.requireNoRows("session-2")
}

// An item's attach hook runs once, when its list is attached. Reading the items
// as results makes their rows without running a hook again, in a flat list and
// in a nested one.
func TestModuleListItemHooksRunOnce(t *testing.T) {
	t.Parallel()
	e := newListItemTestEnv(t)
	var hooks atomic.Int32
	item := func(name string) *inlineRefItem { return &inlineRefItem{Name: name, hooks: &hooks} }
	inner := DynamicResultArrayOutput{Elem: &inlineRefItem{}}
	e.field("flat", DynamicResultArrayOutput{Elem: &inlineRefItem{}}, 0, func(ctx context.Context) (AnyResult, error) {
		return moduleStyleList(ctx, &inlineRefItem{}, []any{item("a"), item("b")})
	})
	e.field("nested", DynamicResultArrayOutput{Elem: inner}, 0, func(ctx context.Context) (AnyResult, error) {
		return moduleStyleList(ctx, inner, []any{[]any{item("a"), item("b")}, []any{item("c")}})
	})
	ctx := e.session("session-1")
	parent := e.attach(ctx, "session-1")
	flat, err := parent.Select(ctx, e.srv, Selector{Field: "flat"})
	assert.NilError(t, err)
	assert.Equal(t, int32(2), hooks.Load())
	assert.DeepEqual(t, []string{"a", "b"}, readFlat(t, ctx, flat))
	nested, err := parent.Select(ctx, e.srv, Selector{Field: "nested"})
	assert.NilError(t, err)
	assert.Equal(t, int32(5), hooks.Load())
	assert.DeepEqual(t, [][]string{{"a", "b"}, {"c"}}, readNested(t, ctx, nested))
	assert.Equal(t, int32(5), hooks.Load(), "reading the items runs no hook again")
	e.requireNoRows("session-1")
}

// childObj is the state of an inline object's child, and holderObj is a module
// object that holds one inline, as an inline module object does: the child
// has no row of its own, so the object's hook attaches only the handle the
// child refers to, and keeps the child's state in the object.
type childObj struct{ Name string }

func (*childObj) Type() *ast.Type { return String("").Type() }

type holderObj struct {
	Name      string
	ChildName string
	child     *childObj
	handle    AnyResult
}

func (*holderObj) Type() *ast.Type {
	return &ast.Type{NamedType: "HolderObj", NonNull: true}
}

func (h *holderObj) AttachDependencyResults(ctx context.Context, self AnyResult, attach func(AnyResult) (AnyResult, error)) ([]AnyResult, error) {
	h.child = &childObj{Name: h.ChildName}
	handle, err := NewResultForCall(String("handle-"+h.ChildName), &ResultCall{
		Kind:  ResultCallKindField,
		Type:  NewResultCallType(String("").Type()),
		Field: "handle-" + h.ChildName,
	})
	if err != nil {
		return nil, err
	}
	h.handle, err = attach(handle)
	if err != nil {
		return nil, fmt.Errorf("attach the child's handle: %w", err)
	}
	return []AnyResult{h.handle}, nil
}

// Two live entries of one recipe each keep the contents of their inline
// object's child and the handle the child refers to, with a list and without
// one. The entries' recipes match, and the child has no row to trade by
// recipe, so each entry's object keeps its own.
func TestModuleObjectChildIsNotTradedBetweenEntries(t *testing.T) {
	t.Parallel()
	for _, inList := range []bool{false, true} {
		t.Run(fmt.Sprintf("in a list %t", inList), func(t *testing.T) {
			t.Parallel()
			e := newListItemTestEnv(t)
			Fields[*holderObj]{}.Install(e.srv)
			names := []string{"a", "x"}
			var calls atomic.Int32
			typ := Typed(&holderObj{})
			if inList {
				typ = DynamicResultArrayOutput{Elem: &holderObj{}}
			}
			e.field("owner", typ, 3600, func(ctx context.Context) (AnyResult, error) {
				name := names[calls.Add(1)-1]
				obj := &holderObj{Name: name, ChildName: name}
				if inList {
					return moduleStyleList(ctx, &holderObj{}, []any{obj})
				}
				return NewObjectResultForCall(obj, CurrentDagqlServer(ctx), CurrentCall(ctx))
			})
			s1, s2 := e.session("session-1"), e.session("session-2")
			entry1, err := e.attach(s1, "session-1").Select(s1, e.srv, Selector{Field: "owner"})
			assert.NilError(t, err)
			e.expire(entry1)
			entry2, err := e.attach(s2, "session-2").Select(s2, e.srv, Selector{Field: "owner"})
			assert.NilError(t, err)
			assert.Equal(t, int32(2), calls.Load())
			assert.Assert(t, entry1.cacheSharedResult() != entry2.cacheSharedResult())
			read := func(ctx context.Context, entry AnyResult) []string {
				obj := entry
				if inList {
					item, err := entry.NthValue(ctx, 1)
					assert.NilError(t, err)
					obj = item
				}
				h := obj.Unwrap().(*holderObj)
				return []string{h.Name, h.child.Name, leafText(h.handle.Unwrap())}
			}
			assert.DeepEqual(t, []string{"a", "a", "handle-a"}, read(s1, entry1))
			assert.DeepEqual(t, []string{"x", "x", "handle-x"}, read(s2, entry2))
		})
	}
}

// A list's item that refers to itself gets that reference back when it is read
// from a restored list: the reference is not saved, so each item that holds
// one needs it again when its row is made.
func TestModuleListItemKeepsItsReferenceToItselfAfterRestart(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "cache.db")
	ctx, cache, srv := persistedListTestCache(t, path)
	srv.InstallObject(NewClass(srv, ClassOpts[*persistedSelfReference]{}))
	frame := &ResultCall{Kind: ResultCallKindField, Field: "refs", Type: NewResultCallType((&persistedSelfReference{}).Type()), Nth: 1}
	item := cacheTestDetachedObjectResult(frame, srv, &persistedSelfReference{})
	list := persistedListTestResult(t, ctx, cache, srv, "refs", DynamicResultArrayOutput{
		Elem:   &persistedSelfReference{},
		Values: []AnyResult{item},
	})
	id, err := cache.PersistedResultID(list)
	require.NoError(t, err)
	check := func(ctx context.Context, list AnyResult) {
		t.Helper()
		row, err := list.NthValue(ctx, 1)
		require.NoError(t, err)
		obj := row.Unwrap().(*persistedSelfReference)
		require.NotNil(t, obj.Base, "the item has its reference to itself")
		require.True(t, obj.Base.Unwrap() == obj)
	}
	check(ctx, list)
	for range 2 {
		require.NoError(t, cache.ReleaseSession(ctx, "test-session"))
		require.NoError(t, cache.Close(ctx))
		ctx, cache, srv = persistedListTestCache(t, path)
		srv.InstallObject(NewClass(srv, ClassOpts[*persistedSelfReference]{}))
		list, err = cache.LoadResultByResultID(ctx, "test-session", srv, id)
		require.NoError(t, err)
		check(ctx, list)
	}
}

// itemRows counts the rows the cache holds for an item of a list: a row whose
// call has a position. A value in a list that stays detached proves nothing,
// because the cache can make a separate row for the item.
func (e *listItemTestEnv) itemRows() int {
	e.t.Helper()
	e.c.egraphMu.RLock()
	defer e.c.egraphMu.RUnlock()
	rows := 0
	for _, res := range e.c.resultsByID {
		if frame := res.loadResultCall(); frame != nil && frame.Nth != 0 {
			rows++
		}
	}
	return rows
}

// An item that holds results is not attached as a row of its own, at any depth:
// its row is made when it is read, as the list's item at its position, and
// each item at each position keeps its own child and handle.
func TestModuleNestedListOfInlineChildrenGivesItsItemsNoRowAtAttach(t *testing.T) {
	t.Parallel()
	e := newListItemTestEnv(t)
	Fields[*holderObj]{}.Install(e.srv)
	inner := DynamicResultArrayOutput{Elem: &holderObj{}}
	holder := func(name string) *holderObj { return &holderObj{Name: name, ChildName: "child-" + name} }
	e.field("holders", DynamicResultArrayOutput{Elem: inner}, 0, func(ctx context.Context) (AnyResult, error) {
		return moduleStyleList(ctx, inner, []any{[]any{holder("a"), holder("b")}, []any{holder("c")}})
	})
	ctx := e.session("session-1")
	list, err := e.attach(ctx, "session-1").Select(ctx, e.srv, Selector{Field: "holders"})
	assert.NilError(t, err)
	assert.Equal(t, 0, e.itemRows(), "attaching the list made a row for an item")
	var got [][]string
	for i := 1; i <= 2; i++ {
		row, err := list.NthValue(ctx, i)
		assert.NilError(t, err)
		var names []string
		for j := 1; j <= row.Unwrap().(Enumerable).Len(); j++ {
			item, err := row.NthValue(ctx, j)
			assert.NilError(t, err)
			assert.Assert(t, item.cacheSharedResult().id != 0, "reading an item makes its row")
			h := item.Unwrap().(*holderObj)
			names = append(names, h.Name+"/"+h.child.Name+"/"+leafText(h.handle.Unwrap()))
		}
		got = append(got, names)
	}
	assert.DeepEqual(t, [][]string{{"a/child-a/handle-child-a", "b/child-b/handle-child-b"}, {"c/child-c/handle-child-c"}}, got)
	assert.Equal(t, 5, e.itemRows(), "reading made a row for each of the two inner lists and the three items")
	e.requireNoRows("session-1")
}

// An item that refers to its own row, as a collection whose base is itself
// does, gets that reference when its row is made, naming that row. A second
// row for the same item, made after the first left the cache, names its own
// row and not the first.
func TestModuleListItemReferenceNamesItsOwnRow(t *testing.T) {
	t.Parallel()
	for _, optional := range []bool{false, true} {
		t.Run(fmt.Sprintf("optional %t", optional), func(t *testing.T) {
			t.Parallel()
			e := newListItemTestEnv(t)
			e.srv.InstallObject(NewClass(e.srv, ClassOpts[*persistedSelfReference]{}))
			var typ Typed = &persistedSelfReference{}
			if optional {
				typ = DynamicNullable{Elem: typ}
			}
			e.field("refs", DynamicResultArrayOutput{Elem: typ}, 3600, func(ctx context.Context) (AnyResult, error) {
				var item any = &persistedSelfReference{}
				if optional {
					item = presentItem{item}
				}
				return moduleStyleList(ctx, typ, []any{item})
			})
			readItem := func(ctx context.Context, list AnyResult) (AnyResult, *persistedSelfReference) {
				t.Helper()
				row, err := list.NthValue(ctx, 1)
				assert.NilError(t, err)
				inner, present := row.DerefValue()
				assert.Assert(t, present)
				obj, ok := UnwrapAs[*persistedSelfReference](inner)
				assert.Assert(t, ok, "item is %T", inner.Unwrap())
				return row, obj
			}
			s1, s2 := e.session("session-1"), e.session("session-2")
			list1, err := e.attach(s1, "session-1").Select(s1, e.srv, Selector{Field: "refs"})
			assert.NilError(t, err)
			list2, err := e.attach(s2, "session-2").Select(s2, e.srv, Selector{Field: "refs"})
			assert.NilError(t, err)
			assert.Assert(t, list1.cacheSharedResult() == list2.cacheSharedResult(), "the sessions share the list's entry")
			assert.Equal(t, 0, e.itemRows(), "attaching the list made a row for an item")

			row1, obj1 := readItem(s1, list1)
			assert.Assert(t, obj1.Base != nil, "the item refers to itself")
			assert.Assert(t, obj1.Base.cacheSharedResult() == row1.cacheSharedResult(), "the reference names the item's row")
			assert.Assert(t, obj1.Base.Unwrap() == Typed(obj1), "the reference unwraps to the item, not to its optional")

			// The first session leaves, and its row goes with it. The list stays,
			// for the second session.
			assert.NilError(t, e.c.ReleaseSession(s1, "session-1"))
			assert.Assert(t, !e.rowExists(row1), "the first row left the cache")

			row2, obj2 := readItem(s2, list2)
			assert.Assert(t, row2.cacheSharedResult() != row1.cacheSharedResult())
			assert.Assert(t, obj2 != obj1, "each row has its own copy of the item")
			assert.Assert(t, obj2.Base != nil)
			assert.Assert(t, obj2.Base.cacheSharedResult() == row2.cacheSharedResult(), "the reference names the second row, not the first")
			assert.Assert(t, obj2.Base.Unwrap() == Typed(obj2), "the reference unwraps to the item, not to its optional")
			assert.Assert(t, e.rowExists(obj2.Base))
			e.requireNoRows("session-2")
		})
	}
}

// ObjectResult.Select doesn't build the call of an item of a list. A call of
// that form names the list's receiver and not the list, so the items of
// different lists would share one call; items are read through
// Result.NthValue, which Server.Select does.
func TestObjectResultSelectRefusesNth(t *testing.T) {
	t.Parallel()
	e := newListItemTestEnv(t)
	e.field("strs", DynamicResultArrayOutput{Elem: String("")}, 0, func(ctx context.Context) (AnyResult, error) {
		return moduleStyleList(ctx, String(""), anyStrings("a", "b"))
	})
	ctx := e.session("session-1")
	parent := e.attach(ctx, "session-1")
	_, err := parent.Select(ctx, e.srv, Selector{Field: "strs", Nth: 2})
	assert.ErrorContains(t, err, "Server.Select")
	var item String
	assert.NilError(t, e.srv.Select(ctx, parent, &item, Selector{Field: "strs", Nth: 2}))
	assert.Equal(t, "b", item.String())
	e.requireNoRows("session-1")
}

// requireNoStoredBorrow fails if a read left a borrow on an inline item of the
// list, at any depth. The items are shared by every reader of the list, so a
// borrow stored on one is state that concurrent readers write and that outlives
// the session that made it.
func requireNoStoredBorrow(t *testing.T, list AnyResult) {
	t.Helper()
	arr, ok := list.Unwrap().(DynamicResultArrayOutput)
	assert.Assert(t, ok, "not a module list: %T", list.Unwrap())
	for i, item := range arr.Values {
		if item == nil {
			continue
		}
		if shared := item.cacheSharedResult(); shared != nil {
			assert.Assert(t, shared.inlineBorrow == nil, "item %d of the list holds a borrow after a read", i)
		}
		if inner, present := item.DerefValue(); present && inner != nil {
			if _, isList := inner.Unwrap().(DynamicResultArrayOutput); isList {
				requireNoStoredBorrow(t, inner)
			}
		}
	}
}

// holderNames reads the names of the holderObjs of a list of lists, the way a
// query does, one item at a time. It returns an error and doesn't fail the
// test, so goroutines can use it.
func holderNames(ctx context.Context, list AnyResult) ([][]string, error) {
	var out [][]string
	for i := 1; i <= list.Unwrap().(Enumerable).Len(); i++ {
		row, err := list.NthValue(ctx, i)
		if err != nil {
			return nil, err
		}
		inner, present := row.DerefValue()
		if !present {
			out = append(out, nil)
			continue
		}
		var names []string
		for j := 1; j <= inner.Unwrap().(Enumerable).Len(); j++ {
			item, err := inner.NthValue(ctx, j)
			if err != nil {
				return nil, err
			}
			obj, ok := UnwrapAs[*holderObj](item)
			if !ok {
				return nil, fmt.Errorf("item is %T", item.Unwrap())
			}
			names = append(names, obj.Name+"/"+obj.child.Name)
		}
		out = append(out, names)
	}
	return out, nil
}

// The borrow that the row of an item takes from its list belongs to the read.
// Two sessions share one outer list. The first reads a present optional inner
// list and an inline object in it, then leaves, and its rows go with it. The
// second reads the same positions and gets rows of its own, which borrow from
// its own inner row and not from the first session's.
func TestModuleListItemBorrowIsLocalToTheRead(t *testing.T) {
	t.Parallel()
	e := newListItemTestEnv(t)
	Fields[*holderObj]{}.Install(e.srv)
	inner := DynamicResultArrayOutput{Elem: &holderObj{}}
	optional := DynamicNullable{Elem: inner}
	e.field("holders", DynamicResultArrayOutput{Elem: optional}, 3600, func(ctx context.Context) (AnyResult, error) {
		holder := func(name string) *holderObj { return &holderObj{Name: name, ChildName: "child-" + name} }
		return moduleStyleList(ctx, optional, []any{presentItem{[]any{holder("a"), holder("b")}}, absentItem{}})
	})
	s1, s2 := e.session("session-1"), e.session("session-2")
	list1, err := e.attach(s1, "session-1").Select(s1, e.srv, Selector{Field: "holders"})
	assert.NilError(t, err)
	list2, err := e.attach(s2, "session-2").Select(s2, e.srv, Selector{Field: "holders"})
	assert.NilError(t, err)
	assert.Assert(t, list1.cacheSharedResult() == list2.cacheSharedResult(), "the sessions share the list's entry")
	want := [][]string{{"a/child-a", "b/child-b"}, nil}
	got, err := holderNames(s1, list1)
	assert.NilError(t, err)
	assert.DeepEqual(t, want, got)
	requireNoStoredBorrow(t, list1)
	assert.NilError(t, e.c.ReleaseSession(s1, "session-1"))
	got, err = holderNames(s2, list2)
	assert.NilError(t, err)
	assert.DeepEqual(t, want, got)
	e.requireNoRows("session-2")
}

// Sessions that read the same positions of one list at the same moment get the
// items at those positions, each with rows of its own, and share no state in
// the list's inline items: the race detector sees none.
func TestModuleListConcurrentFirstReadsOfOneItem(t *testing.T) {
	t.Parallel()
	e := newListItemTestEnv(t)
	Fields[*holderObj]{}.Install(e.srv)
	inner := DynamicResultArrayOutput{Elem: &holderObj{}}
	e.field("holders", DynamicResultArrayOutput{Elem: inner}, 3600, func(ctx context.Context) (AnyResult, error) {
		holder := func(name string) *holderObj { return &holderObj{Name: name, ChildName: "child-" + name} }
		return moduleStyleList(ctx, inner, []any{[]any{holder("a"), holder("b")}, []any{holder("c")}})
	})
	const readers = 8
	ctxs := make([]context.Context, readers)
	ids := make([]string, readers)
	lists := make([]AnyResult, readers)
	for i := range readers {
		ids[i] = fmt.Sprintf("session-%d", i)
		ctxs[i] = e.session(ids[i])
		list, err := e.attach(ctxs[i], ids[i]).Select(ctxs[i], e.srv, Selector{Field: "holders"})
		assert.NilError(t, err)
		lists[i] = list
		assert.Assert(t, list.cacheSharedResult() == lists[0].cacheSharedResult(), "the sessions share the list's entry")
	}
	got := make([][][]string, readers)
	errs := make([]error, readers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range readers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			got[i], errs[i] = holderNames(ctxs[i], lists[i])
		}()
	}
	close(start)
	wg.Wait()
	for i := range readers {
		assert.NilError(t, errs[i])
		assert.DeepEqual(t, [][]string{{"a/child-a", "b/child-b"}, {"c/child-c"}}, got[i])
	}
	requireNoStoredBorrow(t, lists[0])
	e.requireNoRows(ids...)
}

// newLoadableEnv is a cache whose server can execute an ID from the root: the
// root has the parent field that every list field below is installed on. Two of
// them stand for two engines of one deployment.
func newLoadableEnv(t *testing.T, install func(*listItemTestEnv)) *listItemTestEnv {
	t.Helper()
	e := newListItemTestEnv(t)
	Fields[cacheTestQuery]{
		NodeFunc("parent", func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ struct{}) (Result[*cacheTestObject], error) {
			return NewResultForCurrentCall(ctx, &cacheTestObject{Value: 1})
		}),
	}.Install(e.srv)
	install(e)
	return e
}

// The recipe ID of an item of a list of lists loads in another engine that has
// nothing of it: the loader misses the digest lookup, loads the ID's receiver,
// and takes the item at the ID's position.
func TestModuleItemRecipeIDLoadsInAFreshCache(t *testing.T) {
	t.Parallel()
	install := func(e *listItemTestEnv) {
		inner := DynamicResultArrayOutput{Elem: String("")}
		e.field("strs", DynamicResultArrayOutput{Elem: inner}, 0, func(ctx context.Context) (AnyResult, error) {
			return moduleStyleList(ctx, inner, []any{anyStrings("a", "b"), anyStrings("c")})
		})
	}
	a := newLoadableEnv(t, install)
	ctxA := a.session("session-a")
	var parentA ObjectResult[*cacheTestObject]
	assert.NilError(t, a.srv.Select(ctxA, a.srv.Root(), &parentA, Selector{Field: "parent"}))
	list, err := parentA.Select(ctxA, a.srv, Selector{Field: "strs"})
	assert.NilError(t, err)
	ids := map[string]*call.ID{}
	for _, pos := range [][2]int{{1, 2}, {2, 1}} {
		row, err := list.NthValue(ctxA, pos[0])
		assert.NilError(t, err)
		item, err := row.NthValue(ctxA, pos[1])
		assert.NilError(t, err)
		ids[leafText(item.Unwrap())] = cacheTestMustRecipeID(t, ctxA, item.(RecipeIDable))
	}
	b := newLoadableEnv(t, install)
	ctxB := b.session("session-b")
	for want, id := range ids {
		loaded, err := b.srv.LoadType(ctxB, id)
		assert.Check(t, err == nil, "item %q: %v", want, err)
		if err == nil {
			assert.Check(t, leafText(loaded.Unwrap()) == want, "item %q: loaded %q", want, leafText(loaded.Unwrap()))
		}
	}
}
