package dagql

import (
	"context"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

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
// of its fields) and holds a nested object whose call names the item.
type inlineRefItem struct {
	Name string
	// hooks counts the runs of AttachDependencyResults, and sawHandle sees the
	// handle each run attaches; both may be nil.
	hooks     *atomic.Int32
	sawHandle func(AnyResult)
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
	selfCall, err := self.ResultCall()
	if err != nil {
		return nil, err
	}
	nested, err := NewResultForCall(String("nested-"+it.Name), ChildFieldCall(selfCall, "nested", String("").Type()))
	if err != nil {
		return nil, err
	}
	// Like an inline object's nested object, the nested result depends on the
	// item through its call, so the item must not own it.
	if _, err := attach(nested); err != nil {
		return nil, fmt.Errorf("attach nested: %w", err)
	}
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

// Items that are inline objects, each referring to a handle and holding a
// nested object that names it, attach without a cycle, read back at their
// own positions, and leave nothing behind.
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
// objects. Attaching it attaches the field's list, so its items have a list to
// be read from, and does not make the owner own that list: the list is a field
// call on the owner, so it depends on the owner.
type listFieldOwner struct{ Names []string }

func (*listFieldOwner) Type() *ast.Type {
	return &ast.Type{NamedType: "ListFieldOwner", NonNull: true}
}

var listFieldType = DynamicResultArrayOutput{Elem: &inlineRefItem{}}

func (o *listFieldOwner) AttachDependencyResults(ctx context.Context, self AnyResult, attach func(AnyResult) (AnyResult, error)) ([]AnyResult, error) {
	ownerCall, err := self.ResultCall()
	if err != nil {
		return nil, err
	}
	fieldCtx := ContextWithCall(ctx, ChildFieldCall(ownerCall, "items", listFieldType.Type()))
	list, err := moduleStyleList(fieldCtx, &inlineRefItem{}, inlineItems(o.Names...))
	if err != nil {
		return nil, err
	}
	if _, err := attach(list); err != nil {
		return nil, fmt.Errorf("attach list field: %w", err)
	}
	return nil, nil
}

// A fresh owner with a populated list field attaches, whether or not a client
// selects the field; selecting it reads the items, and nothing is left once the
// session ends.
func TestModuleObjectListFieldAttachesWithItsOwner(t *testing.T) {
	t.Parallel()
	e := newListItemTestEnv(t)
	var resolved atomic.Int32
	Fields[*listFieldOwner]{{
		Spec: &FieldSpec{Name: "items", Type: listFieldType},
		Func: func(ctx context.Context, self ObjectResult[*listFieldOwner], _ map[string]Input, _ call.View) (AnyResult, error) {
			resolved.Add(1)
			return moduleStyleList(ctx, &inlineRefItem{}, inlineItems(self.Self().Names...))
		},
	}}.Install(e.srv)
	e.field("owner", &listFieldOwner{}, 0, func(ctx context.Context) (AnyResult, error) {
		return NewResultForCurrentCall(ctx, &listFieldOwner{Names: []string{"a", "b"}})
	})
	ctx := e.session("session-1")
	owner, err := e.attach(ctx, "session-1").Select(ctx, e.srv, Selector{Field: "owner"})
	assert.NilError(t, err)
	list, err := owner.(ObjectResult[*listFieldOwner]).Select(ctx, e.srv, Selector{Field: "items"})
	assert.NilError(t, err)
	assert.DeepEqual(t, []string{"a", "b"}, readFlat(t, ctx, list))
	assert.Equal(t, int32(0), resolved.Load(), "selecting the field reads the list the owner attached")
	e.requireNoRows("session-1")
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

// An item's attach hook runs once however the item is stored: a module object
// that the cache publishes, and a list that is read from its parent list.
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
// object that holds one: its hook attaches the child as a field call on the
// object and copies the attached child's state into its own, as core copies an
// attached inline object's fields.
type childObj struct{ Name string }

func (*childObj) Type() *ast.Type { return String("").Type() }

type holderObj struct {
	Name      string
	ChildName string
	child     *childObj
}

func (*holderObj) Type() *ast.Type {
	return &ast.Type{NamedType: "HolderObj", NonNull: true}
}

func (h *holderObj) AttachDependencyResults(ctx context.Context, self AnyResult, attach func(AnyResult) (AnyResult, error)) ([]AnyResult, error) {
	selfCall, err := self.ResultCall()
	if err != nil {
		return nil, err
	}
	res, err := NewResultForCall(&childObj{Name: h.ChildName}, ChildFieldCall(selfCall, "child", String("").Type()))
	if err != nil {
		return nil, err
	}
	attached, err := attach(res)
	if err != nil {
		return nil, fmt.Errorf("attach child: %w", err)
	}
	child, ok := UnwrapAs[*childObj](attached)
	if !ok {
		return nil, fmt.Errorf("attached child is %T", attached.Unwrap())
	}
	h.child = child
	return nil, nil
}

// Two live entries of one recipe each keep the contents of their inline
// object's child, with a list and without one. The entries' recipes match, so
// the children's do.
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
			read := func(ctx context.Context, entry AnyResult) (string, string) {
				obj := entry
				if inList {
					item, err := entry.NthValue(ctx, 1)
					assert.NilError(t, err)
					obj = item
				}
				h := obj.Unwrap().(*holderObj)
				return h.Name, h.child.Name
			}
			name1, child1 := read(s1, entry1)
			name2, child2 := read(s2, entry2)
			assert.DeepEqual(t, []string{"a", "a"}, []string{name1, child1})
			assert.DeepEqual(t, []string{"x", "x"}, []string{name2, child2})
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
