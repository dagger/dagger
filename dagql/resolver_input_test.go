package dagql_test

import (
	"context"
	"testing"

	"gotest.tools/v3/assert"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/dagql/internal/points"
)

// A resolver input that the dynamic input hook sets reaches the resolver but
// not the call: the result's ID has no such argument.
func TestResolverInput(t *testing.T) {
	ctx := dagql.ContextWithCache(testContext(), newCache(t))
	srv := newExternalDagqlServerForTest(t, Query{})
	points.Install[Query](srv)

	var got string
	labeled := dagql.Func("labeled", func(_ context.Context, self *points.Point, args struct {
		Label dagql.Optional[dagql.String]
	}) (*points.Point, error) {
		got = args.Label.Value.String()
		return self, nil
	})
	labeled.Spec.GetDynamicInput = func(_ context.Context, _ dagql.AnyResult, _ map[string]dagql.Input, _ call.View, req *dagql.CallRequest) error {
		req.ResolverInputs = map[string]dagql.Input{"label": dagql.Opt(dagql.String("from-hook"))}
		return nil
	}
	dagql.Fields[*points.Point]{labeled}.Install(srv)

	var out dagql.ObjectResult[*points.Point]
	assert.NilError(t, srv.Select(ctx, srv.Root(), &out,
		dagql.Selector{Field: "point"},
		dagql.Selector{Field: "labeled"},
	))
	assert.Equal(t, "from-hook", got)
	id, err := out.RecipeID(ctx)
	assert.NilError(t, err)
	assert.Equal(t, 0, len(id.Args()))
}
