package core

import (
	"context"
	"testing"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/stretchr/testify/require"
)

// A module function that reads the host of its own process reads its own container.
// One whose call the engine routes to the client that a workspace is on reads that
// client's host, though it is the function that makes the call, and a call that the
// function made reads another's work.
func TestReadsOwnContainer(t *testing.T) {
	ctx, srv := declineReuseTestServer(t)
	server := &mockServer{}
	ctx = ContextWithQuery(ctx, NewRoot(server))
	routed := func(ctx context.Context) context.Context {
		return engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{ClientID: "workspace-owner", SessionID: "session"})
	}

	own := map[string]bool{}
	dagql.Fields[*Query]{
		dagql.Func("callee", func(ctx context.Context, _ *Query, _ struct{}) (dagql.Boolean, error) {
			own["a call it made"] = ReadsOwnContainer(ctx)
			return true, nil
		}),
		dagql.Func("function", func(ctx context.Context, _ *Query, _ struct{}) (dagql.Boolean, error) {
			own["no function"] = ReadsOwnContainer(ctx)
			server.functionCall = newFunctionCall(FunctionCall{Name: "function"})
			server.functionCall.runUnder(ctx)
			own["the function"] = ReadsOwnContainer(ctx)
			own["the function, for a workspace"] = ReadsOwnContainer(routed(ctx))
			var out dagql.Boolean
			return true, srv.Select(ctx, srv.Root(), &out, dagql.Selector{Field: "callee"})
		}),
	}.Install(srv)
	var out dagql.Boolean
	require.NoError(t, srv.Select(ctx, srv.Root(), &out, dagql.Selector{Field: "function"}))
	require.Equal(t, map[string]bool{
		"no function":                   false,
		"the function":                  true,
		"the function, for a workspace": false,
		"a call it made":                false,
	}, own)
}
