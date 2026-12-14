package schema

import (
	"context"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/opencontainers/go-digest"
)

func newNativeSocket(ctx context.Context, _ *core.Query, _ struct{}) (dagql.Result[*core.Socket], error) {
	sock, err := core.NewNativeSocket(ctx)
	if err != nil {
		return dagql.Result[*core.Socket]{}, err
	}
	result, err := dagql.NewResultForCurrentCall(ctx, sock)
	if err != nil {
		return result, err
	}
	result, err = result.WithContentDigest(ctx, digest.Digest(sock.Handle))
	if err != nil {
		return result, err
	}
	return result.WithSessionResourceHandle(ctx, sock.Handle)
}
