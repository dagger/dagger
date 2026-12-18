package schema

import (
	"context"
	"errors"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/opencontainers/go-digest"
)

type sharedServiceKey struct{}

type serviceImport struct {
	service *core.Service
	handle  dagql.SessionResourceHandle
}

// SelectSharedService attaches an already authorized import to the recipient's
// core schema. Ordinary GraphQL requests do not have an import in context.
func SelectSharedService(ctx context.Context, srv *dagql.Server, service *core.Service, handle dagql.SessionResourceHandle) (dagql.ObjectResult[*core.Service], error) {
	ctx = context.WithValue(ctx, sharedServiceKey{}, serviceImport{service, handle})
	var result dagql.ObjectResult[*core.Service]
	err := srv.Select(ctx, srv.Root(), &result, dagql.Selector{Field: "__sharedService"})
	return result, err
}

func sharedService(ctx context.Context, _ *core.Query, _ struct{}) (res dagql.Result[*core.Service], _ error) {
	grant, ok := ctx.Value(sharedServiceKey{}).(serviceImport)
	if !ok {
		return res, errors.New("shared service unavailable")
	}
	res, err := dagql.NewResultForCurrentCall(ctx, grant.service)
	if err != nil {
		return res, err
	}
	res, err = res.WithContentDigest(ctx, digest.Digest(grant.handle))
	if err != nil {
		return res, err
	}
	return res.WithSessionResourceHandle(ctx, grant.handle)
}
