package dagql_test

import (
	"context"
	"testing"

	"gotest.tools/v3/assert"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/dagql/internal/points"
)

// Calls that differ only in a volatile argument are one call: the first runs,
// with its value, and the others share its result. The argument is not in the
// result's ID. A non-volatile argument still tells calls apart, and a dynamic
// input hook, which rebuilds the resolver's arguments from the call, keeps the
// volatile value.
func TestVolatileArg(t *testing.T) {
	for _, hook := range []bool{false, true} {
		name := "plain"
		if hook {
			name = "dynamic-inputs"
		}
		t.Run(name, func(t *testing.T) {
			ctx := dagql.ContextWithCache(testContext(), newCache(t))
			srv := newExternalDagqlServerForTest(t, Query{})
			points.Install[Query](srv)

			var ran []bool
			hinted := dagql.Func("hinted", func(_ context.Context, self *points.Point, args struct {
				Label string
				Hint  bool `default:"false"`
			}) (*points.Point, error) {
				ran = append(ran, args.Hint)
				return self, nil
			}).Args(dagql.Arg("label"), dagql.Arg("hint").Volatile())
			if hook {
				hinted.Spec.GetDynamicInput = func(context.Context, dagql.AnyResult, map[string]dagql.Input, call.View, *dagql.CallRequest) error {
					return nil
				}
			}
			dagql.Fields[*points.Point]{hinted}.Install(srv)

			sel := func(label string, hint bool) *call.ID {
				var out dagql.ObjectResult[*points.Point]
				assert.NilError(t, srv.Select(ctx, srv.Root(), &out,
					dagql.Selector{Field: "point"},
					dagql.Selector{Field: "hinted", Args: []dagql.NamedInput{
						{Name: "label", Value: dagql.String(label)},
						{Name: "hint", Value: dagql.Boolean(hint)},
					}},
				))
				id, err := out.RecipeID(ctx)
				assert.NilError(t, err)
				return id
			}
			hintedA := sel("a", true)
			plainA := sel("a", false)
			plainB := sel("b", false)

			assert.DeepEqual(t, []bool{true, false}, ran)
			assert.Equal(t, hintedA.Digest(), plainA.Digest())
			assert.Assert(t, hintedA.Digest() != plainB.Digest())
			for _, arg := range hintedA.Args() {
				assert.Assert(t, arg.Name() != "hint", "a volatile argument must not be in the call's ID")
			}
		})
	}
}

// shiftingScope replaces the point at x 10 or 20 with the one after it.
type shiftingScope struct{}

func (shiftingScope) Apply(ctx context.Context, srv *dagql.Server, value dagql.AnyObjectResult) (dagql.AnyObjectResult, error) {
	point, ok := dagql.UnwrapAs[*points.Point](value)
	if !ok || (point.X != 10 && point.X != 20) {
		return value, nil
	}
	var shifted dagql.ObjectResult[*points.Point]
	err := srv.Select(dagql.WithResultScope(ctx, nil), srv.Root(), &shifted, dagql.Selector{
		Field: "point",
		Args:  []dagql.NamedInput{{Name: "x", Value: dagql.NewInt(point.X + 1)}},
	})
	return shifted, err
}

// A result scope replaces the objects a call is given. A volatile argument
// stays out of the call there too: its resolver gets the replacement, and one
// without a default is not missed in the call, with or without a dynamic input
// hook.
func TestVolatileArgUnderResultScope(t *testing.T) {
	for _, hook := range []bool{false, true} {
		name := "plain"
		if hook {
			name = "dynamic-inputs"
		}
		t.Run(name, func(t *testing.T) {
			ctx := dagql.ContextWithCache(testContext(), newCache(t))
			srv := newExternalDagqlServerForTest(t, Query{})
			points.Install[Query](srv)

			var got []int
			hinted := dagql.Func("hinted", func(ctx context.Context, self *points.Point, args struct {
				Hint dagql.ID[*points.Point]
			}) (*points.Point, error) {
				hint, err := args.Hint.Load(ctx, srv)
				if err != nil {
					return nil, err
				}
				got = append(got, hint.Self().X)
				return self, nil
			}).Args(dagql.Arg("hint").Volatile())
			if hook {
				hinted.Spec.GetDynamicInput = func(context.Context, dagql.AnyResult, map[string]dagql.Input, call.View, *dagql.CallRequest) error {
					return nil
				}
			}
			dagql.Fields[*points.Point]{hinted}.Install(srv)

			hintAt := func(x int) dagql.Input {
				var hint dagql.ObjectResult[*points.Point]
				assert.NilError(t, srv.Select(ctx, srv.Root(), &hint,
					dagql.Selector{Field: "point", Args: []dagql.NamedInput{{Name: "x", Value: dagql.NewInt(x)}}}))
				id, err := hint.ID()
				assert.NilError(t, err)
				return dagql.NewID[*points.Point](id)
			}
			scoped := dagql.WithResultScope(ctx, shiftingScope{})
			for _, x := range []int{10, 20} {
				var out dagql.ObjectResult[*points.Point]
				assert.NilError(t, srv.Select(scoped, srv.Root(), &out,
					dagql.Selector{Field: "point"},
					dagql.Selector{Field: "hinted", Args: []dagql.NamedInput{{Name: "hint", Value: hintAt(x)}}},
				))
				id, err := out.RecipeID(ctx)
				assert.NilError(t, err)
				for _, arg := range id.Args() {
					assert.Assert(t, arg.Name() != "hint", "a volatile argument must not be in the call's ID")
				}
			}
			// One call, run with the first selection's hint, replaced.
			assert.DeepEqual(t, []int{11}, got)
		})
	}
}
