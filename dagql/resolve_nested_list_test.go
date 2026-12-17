package dagql

import (
	"context"
	"encoding/json"
	"testing"

	"gotest.tools/v3/assert"
)

// A client can select fields of the items of a list of lists of objects, at any
// depth. The server resolved a list by turning each of its items into an
// object, and an item of an outer list is a list, so it failed with "cannot
// instantiate" whatever the cache held. It is checked for a list that holds
// values, as a core function returns, and for a list that holds results, as a
// module function returns.
func TestResolveSubselectionsOfANestedListOfObjects(t *testing.T) {
	t.Parallel()
	holder := func(name string) *holderObj { return &holderObj{Name: name, ChildName: name} }
	inner2 := DynamicResultArrayOutput{Elem: &holderObj{}}
	inner1 := DynamicResultArrayOutput{Elem: inner2}
	for _, tc := range []struct {
		name   string
		typ    Typed
		result func(context.Context) (AnyResult, error)
		want   string
	}{
		{
			name: "values, two levels",
			typ:  Array[Array[*holderObj]]{},
			result: func(ctx context.Context) (AnyResult, error) {
				return NewResultForCurrentCall(ctx, Array[Array[*holderObj]]{{holder("a"), holder("b")}, {holder("c")}})
			},
			want: `{"grid":[[{"name":"a"},{"name":"b"}],[{"name":"c"}]]}`,
		},
		{
			name: "values, three levels",
			typ:  Array[Array[Array[*holderObj]]]{},
			result: func(ctx context.Context) (AnyResult, error) {
				return NewResultForCurrentCall(ctx, Array[Array[Array[*holderObj]]]{
					{{holder("a"), holder("b")}, {holder("c")}},
					{{holder("d")}},
				})
			},
			want: `{"grid":[[[{"name":"a"},{"name":"b"}],[{"name":"c"}]],[[{"name":"d"}]]]}`,
		},
		{
			name: "results, two levels",
			typ:  DynamicResultArrayOutput{Elem: inner2},
			result: func(ctx context.Context) (AnyResult, error) {
				return moduleStyleList(ctx, inner2, []any{[]any{holder("a"), holder("b")}, []any{holder("c")}})
			},
			want: `{"grid":[[{"name":"a"},{"name":"b"}],[{"name":"c"}]]}`,
		},
		{
			name: "results, three levels",
			typ:  DynamicResultArrayOutput{Elem: inner1},
			result: func(ctx context.Context) (AnyResult, error) {
				return moduleStyleList(ctx, inner1, []any{
					[]any{[]any{holder("a"), holder("b")}, []any{holder("c")}},
					[]any{[]any{holder("d")}},
				})
			},
			want: `{"grid":[[[{"name":"a"},{"name":"b"}],[{"name":"c"}]],[[{"name":"d"}]]]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newListItemTestEnv(t)
			Fields[*holderObj]{
				Func("name", func(_ context.Context, self *holderObj, _ struct{}) (String, error) {
					return String(self.Name), nil
				}),
			}.Install(e.srv)
			e.field("grid", tc.typ, 0, tc.result)
			ctx := e.session("session-1")
			got, err := e.srv.Resolve(ctx, e.attach(ctx, "session-1"), Selection{
				Selector:      Selector{Field: "grid"},
				Subselections: []Selection{{Selector: Selector{Field: "name"}}},
			})
			assert.NilError(t, err)
			encoded, err := json.Marshal(got)
			assert.NilError(t, err)
			assert.Equal(t, tc.want, string(encoded))
			e.requireNoRows("session-1")
		})
	}
}
