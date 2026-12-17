package dagql

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// What a list reports as held (HasHeldResults) is what its attach hook returned
// for the same list: a row that borrows an item of the list depends on what the
// item reports, and the list owns what its hook returned, so the two must name
// the same results. The reports are read after the hook, as the cache reads them.
func TestListHeldResultsAreWhatItsHookReturns(t *testing.T) {
	t.Parallel()
	obj := func(t testing.TB, name string) *persistChildLoadObj {
		return &persistChildLoadObj{Child: heldChild(t, name)}
	}
	inner := DynamicResultArrayOutput{Elem: &persistChildLoadObj{}}
	for _, tc := range []struct {
		name  string
		elem  Typed
		items func(testing.TB, AnyResult) []any
		// wantHeld is how many results the list reports, each once.
		wantHeld int
	}{
		{
			name:     "inline items",
			elem:     &persistChildLoadObj{},
			items:    func(t testing.TB, _ AnyResult) []any { return []any{obj(t, "a"), obj(t, "b")} },
			wantHeld: 2,
		},
		{
			name: "an item with a row of its own",
			elem: &persistChildLoadObj{},
			items: func(t testing.TB, handle AnyResult) []any {
				return []any{obj(t, "a"), handle}
			},
			wantHeld: 2,
		},
		{
			name: "present and absent optional items",
			elem: DynamicNullable{Elem: &persistChildLoadObj{}},
			items: func(t testing.TB, _ AnyResult) []any {
				return []any{presentItem{obj(t, "a")}, absentItem{}, presentItem{obj(t, "b")}}
			},
			wantHeld: 2,
		},
		{
			name: "inner lists, one of them empty",
			elem: inner,
			items: func(t testing.TB, _ AnyResult) []any {
				return []any{[]any{obj(t, "a")}, []any{obj(t, "b"), obj(t, "c")}, []any{}}
			},
			wantHeld: 3,
		},
		{
			name: "lists of lists of lists",
			elem: DynamicResultArrayOutput{Elem: inner},
			items: func(t testing.TB, _ AnyResult) []any {
				return []any{[]any{[]any{obj(t, "a"), obj(t, "b")}, []any{obj(t, "c")}}, []any{[]any{obj(t, "d")}}}
			},
			wantHeld: 4,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newListItemTestEnv(t)
			e.srv.InstallObject(NewClass(e.srv, ClassOpts[*persistChildLoadObj]{}))
			ctx := e.session("session-1")
			handle, err := e.c.AttachResult(ctx, "session-1", e.srv, heldChild(t, "handle"))
			require.NoError(t, err)
			ctx = ContextWithCall(ctx, &ResultCall{Kind: ResultCallKindField, Field: "held", Type: NewResultCallType(DynamicResultArrayOutput{Elem: tc.elem}.Type())})
			res, err := moduleStyleList(ctx, tc.elem, tc.items(t, handle))
			require.NoError(t, err)
			list := res.Unwrap().(DynamicResultArrayOutput)

			owned, err := list.AttachDependencyResults(ctx, res, func(child AnyResult) (AnyResult, error) {
				return e.c.AttachResult(ctx, "session-1", e.srv, child)
			})
			require.NoError(t, err)
			held := list.HeldResults()

			ownedIDs, heldIDs := resultRowIDs(t, owned), resultRowIDs(t, held)
			require.Len(t, heldIDs, tc.wantHeld)
			require.Equal(t, ownedIDs, heldIDs)
		})
	}
}

// resultRowIDs is the set of rows results are attached as. A result that is not
// attached fails the test: nothing can depend on it.
func resultRowIDs(t testing.TB, results []AnyResult) map[sharedResultID]bool {
	t.Helper()
	ids := make(map[sharedResultID]bool, len(results))
	for _, res := range results {
		shared := res.cacheSharedResult()
		require.NotNil(t, shared)
		require.NotZero(t, shared.id, "%T is not attached", res)
		ids[shared.id] = true
	}
	return ids
}
