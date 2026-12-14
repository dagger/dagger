package schema

import (
	"context"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/opencontainers/go-digest"
)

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
