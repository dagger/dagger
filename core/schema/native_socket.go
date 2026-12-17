package schema

import (
	"context"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/opencontainers/go-digest"
)

// Return an ID so SDKs allocate immediately. Loading the listener or its
// socket by ID must always refer to the original session resource.
func socketListener(ctx context.Context, _ *core.Query, _ struct{}) (res dagql.Result[dagql.ID[*core.SocketListener]], _ error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return res, err
	}
	var listener dagql.ObjectResult[*core.SocketListener]
	if err := srv.Select(ctx, srv.Root(), &listener, dagql.Selector{Field: "__newSocketListener"}); err != nil {
		return res, err
	}
	id, err := listener.ID()
	if err != nil {
		return res, err
	}
	return dagql.NewResultForCurrentCall(ctx, dagql.NewID[*core.SocketListener](id))
}

func newSocketListener(ctx context.Context, _ *core.Query, _ struct{}) (dagql.Result[*core.SocketListener], error) {
	listener, err := core.NewSocketListener(ctx)
	if err != nil {
		return dagql.Result[*core.SocketListener]{}, err
	}
	result, err := dagql.NewResultForCurrentCall(ctx, listener)
	if err != nil {
		return result, err
	}
	result, err = result.WithContentDigest(ctx, digest.Digest(listener.Handle))
	if err != nil {
		return result, err
	}
	return result.WithSessionResourceHandle(ctx, listener.Handle)
}

func listenerSocket(ctx context.Context, listener *core.SocketListener, _ struct{}) (dagql.Result[*core.Socket], error) {
	result, err := dagql.NewResultForCurrentCall(ctx, listener.Socket())
	if err != nil {
		return result, err
	}
	return result.WithSessionResourceHandle(ctx, listener.Handle)
}
