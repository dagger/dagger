package core

import (
	"context"
	"errors"
	"testing"

	"github.com/dagger/dagger/dagql"
	"github.com/stretchr/testify/require"
)

// The requests a module's nested client makes are new requests, which carry
// nothing of the call that started the module's runtime. The function call
// hands them the run context of the work it is, so the cache can tell, for one,
// that they wait under that run, and a cycle between sessions through the
// module's requests is found.
func TestFunctionCallRequestsAreMadeUnderTheRunOfTheCall(t *testing.T) {
	ctx, srv := declineReuseTestServer(t)
	fnCall := newFunctionCall(FunctionCall{})
	var work dagql.RunContext
	dagql.Fields[*Query]{
		dagql.NodeFunc("runsAFunction", func(ctx context.Context, _ dagql.ObjectResult[*Query], _ struct{}) (res dagql.ObjectResult[*Agent], err error) {
			// What ModuleFunction.Call does.
			fnCall.runUnder(ctx)
			work = dagql.CurrentRunContext(ctx)
			return res, errors.New("the function ended")
		}),
	}.Install(srv)
	fresh := dagql.CurrentRunContext(t.Context())
	require.True(t, dagql.CurrentRunContext(fnCall.ContextForRequests(t.Context())) == fresh, "a function call that is no work hands over nothing")
	var res dagql.ObjectResult[*Agent]
	require.Error(t, srv.Select(ctx, srv.Root(), &res, dagql.Selector{Field: "runsAFunction"}))
	require.False(t, work.WithoutWork() == work, "the work of a cached call is a run")

	request := fnCall.ContextForRequests(t.Context())
	require.True(t, dagql.CurrentRunContext(request) == work, "the request is made under the work of the function call")

	// The function call of an ordinary exec's client has none of it, and leaves
	// what the exec's own requests carry.
	own := dagql.ContextWithRunContext(t.Context(), work)
	require.True(t, dagql.CurrentRunContext((*FunctionCall)(nil).ContextForRequests(own)) == work)
	require.True(t, dagql.CurrentRunContext(newFunctionCall(FunctionCall{}).ContextForRequests(own)) == work)
}
