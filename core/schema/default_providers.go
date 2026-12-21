package schema

import (
	"context"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/session/sockets"
	"github.com/dagger/dagger/util/gitutil"
)

// Insert the same typed argument the caller could have supplied. This keeps
// lazy pulls, push permissions, and cache keys on the explicit provider path.
func defaultGitAuth(ctx context.Context, _ dagql.ObjectResult[*core.Query], a gitArgs, req *dagql.CallRequest) error {
	if a.HTTPAuthProvider.Valid || a.HTTPAuthHeader.Valid || a.HTTPAuthToken.Valid || a.HTTPAuthUsername != "" || a.SSHAuthSocket.Valid {
		return nil
	}
	md, _ := engine.ClientMetadataFromContext(ctx)
	if md == nil || !md.DefaultGitAuth {
		return nil
	}
	// For a URL without a scheme, git selects each candidate separately.
	// Apply the default to the HTTPS candidate so Git can still try SSH.
	remote, err := gitutil.ParseURL(a.URL)
	if err != nil || remote.User != nil || (remote.Scheme != gitutil.HTTPProtocol && remote.Scheme != gitutil.HTTPSProtocol) {
		return nil //nolint:nilerr // Only parsed HTTP URLs receive the default credentials.
	}
	return setDefaultProvider[*core.GitHTTPAuthProvider](ctx, req, sockets.GitAuth, dagql.Selector{Field: "gitHttpAuthProvider", View: call.View(engine.ServiceEndpointsVersion)}, "httpAuthProvider")
}

func defaultPullAuth(ctx context.Context, _ dagql.ObjectResult[*core.Container], a containerFromArgs, req *dagql.CallRequest) error {
	return defaultRegistryAuth(ctx, req, a.RegistryAuthProvider.Valid)
}

func defaultPushAuth(ctx context.Context, _ dagql.ObjectResult[*core.Container], a containerPublishArgs, req *dagql.CallRequest) error {
	return defaultRegistryAuth(ctx, req, a.RegistryAuthProvider.Valid)
}

func defaultRegistryAuth(ctx context.Context, req *dagql.CallRequest, explicit bool) error {
	md, _ := engine.ClientMetadataFromContext(ctx)
	if explicit || md == nil || !md.DefaultRegistryAuth {
		return nil
	}
	return setDefaultProvider[*core.ContainerRegistryAuthProvider](ctx, req, sockets.RegistryAuth, dagql.Selector{Field: "__defaultRegistryAuthProvider", View: call.View(hostProviderView)}, "registryAuthProvider")
}

func setDefaultProvider[T dagql.Typed](ctx context.Context, req *dagql.CallRequest, name string, constructor dagql.Selector, arg string) error {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return err
	}
	var socket dagql.ObjectResult[*core.Socket]
	err = srv.Select(ctx, srv.Root(), &socket, dagql.Selector{Field: "host"}, dagql.Selector{
		Field: "__hostProviderSocket",
		View:  call.View(hostProviderView),
		Args: []dagql.NamedInput{
			{Name: "name", Value: dagql.String(name)},
			{Name: "configured", Value: dagql.Boolean(true)},
		},
	})
	if err != nil {
		return err
	}
	id, err := socket.ID()
	if err != nil {
		return err
	}
	var provider dagql.ObjectResult[T]
	constructor.Args = []dagql.NamedInput{{Name: "socket", Value: dagql.NewID[*core.Socket](id)}}
	err = srv.Select(ctx, srv.Root(), &provider, constructor)
	if err != nil {
		return err
	}
	pid, err := provider.ID()
	if err != nil {
		return err
	}
	return req.SetArgInput(ctx, arg, dagql.Opt(dagql.NewID[T](pid)), false)
}
