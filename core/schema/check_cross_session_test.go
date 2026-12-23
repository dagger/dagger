package schema

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
)

// Whether a check fails is learned only when it ends, and a failed check
// returns a result bound to its session, so another session may not join the
// run of a check that will fail. dagql sets CallRequest.CrossSessionJoin for a
// call keyed to its session, and the policy of Check.__run clears it, on both
// of its returns.
func TestCheckRunTakesNoJoinOfAnotherSession(t *testing.T) {
	ctx, srv := newNestingTestServer(t, "v1.0.0")
	dagql.Fields[*core.Query]{
		dagql.Func("sampleCheck", func(context.Context, *core.Query, struct{}) (*core.Check, error) {
			return &core.Check{Failure: "expected failure"}, nil
		}),
	}.Install(srv)
	var check dagql.ObjectResult[*core.Check]
	require.NoError(t, srv.Select(ctx, srv.Root(), &check, dagql.Selector{Field: "sampleCheck"}))

	for _, completed := range []bool{false, true} {
		check.Self().Completed = completed
		req := &dagql.CallRequest{
			ResultCall:       &dagql.ResultCall{},
			ConcurrencyKey:   "nesting-call",
			CrossSessionJoin: true,
		}
		require.NoError(t, checksSchema{}.cachePolicy(ctx, check, struct{}{}, req))
		require.False(t, req.CrossSessionJoin, "a check that is completed=%t may join the run of another session", completed)
	}
}
