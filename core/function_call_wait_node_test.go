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
// hands them the run whose work it is, so the cache's wait graph can tell that
// they wait under that run, and a cycle between sessions through the module's
// requests is found.
func TestFunctionCallRequestsAreMadeUnderTheRunOfTheCall(t *testing.T) {
	ctx, srv := declineReuseTestServer(t)
	var node dagql.WaitNode
	dagql.Fields[*Query]{
		dagql.NodeFunc("runsAFunction", func(ctx context.Context, _ dagql.ObjectResult[*Query], _ struct{}) (res dagql.ObjectResult[*Agent], err error) {
			// What ModuleFunction.Call takes.
			node = dagql.CurrentWaitNode(ctx)
			return res, errors.New("the function ended")
		}),
	}.Install(srv)
	var res dagql.ObjectResult[*Agent]
	require.Error(t, srv.Select(ctx, srv.Root(), &res, dagql.Selector{Field: "runsAFunction"}))
	require.False(t, node.IsZero(), "the work of a cached call is a node")

	fnCall := newFunctionCall(FunctionCall{})
	require.True(t, fnCall.WaitNode().IsZero(), "a function call that took none has none")
	fnCall.waitNode = node
	require.True(t, fnCall.WaitNode() == node)

	request := fnCall.ContextForRequests(t.Context())
	require.True(t, dagql.CurrentWaitNode(request) == node, "the request runs the work of the function call")

	// The function call of an ordinary exec's client has none of it, and leaves
	// what the exec's own requests carry.
	own := dagql.ContextWithWaitNode(t.Context(), node)
	require.True(t, dagql.CurrentWaitNode((*FunctionCall)(nil).ContextForRequests(own)) == node)
	require.True(t, dagql.CurrentWaitNode(newFunctionCall(FunctionCall{}).ContextForRequests(own)) == node)
}
