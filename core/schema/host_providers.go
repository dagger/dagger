package schema

import (
	"context"
	"crypto/rand"
	"fmt"
	"slices"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/session/sockets"
	"github.com/dagger/dagger/internal/buildkit/session/sshforward"
	"github.com/dagger/dagger/util/hashutil"
	"github.com/opencontainers/go-digest"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const hostProviderView = dagql.ExactView("internal-host-provider")

var hostProviderNames = []string{sockets.GitAuth, sockets.Mac, sockets.RegistryAuth, sockets.Secrets}

// Repeated calls must keep the same provider identity. Otherwise the same
// image pull can describe a different service each time it is selected.
// Use the held client scope, not mutable workspace metadata.
var hostProviderOwner = dagql.ImplicitInput{
	Name: "hostProviderOwner",
	Resolver: func(ctx context.Context, _ map[string]dagql.Input) (dagql.Input, error) {
		scope, ok := engine.ClientScopeFromContext(ctx)
		if !ok || !scope.Lease().Held() {
			return nil, status.Error(codes.PermissionDenied, "host providers require a current client scope")
		}
		return dagql.NewString(hashutil.HashStrings(scope.SessionID(), scope.ClientID()).String()), nil
	},
}

// Compose through the ordinary service API. Each endpoint keeps its own
// session resource dependency, even when separated from the service.
func hostProviders(ctx context.Context, host dagql.ObjectResult[*core.Host], _ struct{}) (svc dagql.ObjectResult[*core.Service], err error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return svc, err
	}
	if err := srv.Select(ctx, srv.Root(), &svc, dagql.Selector{Field: "service"}); err != nil {
		return svc, err
	}
	for _, name := range hostProviderNames {
		var ep dagql.ObjectResult[*core.ServiceEndpoint]
		err := srv.Select(ctx, host, &ep,
			dagql.Selector{
				Field: "__hostProviderSocket",
				View:  call.View(hostProviderView),
				Args:  []dagql.NamedInput{{Name: "name", Value: dagql.String(name)}},
			},
			dagql.Selector{Field: "asServiceEndpoint"},
		)
		// Older clients reject the secrets socket as an unknown address.
		if name == sockets.Secrets && status.Code(err) == codes.InvalidArgument {
			continue
		}
		if err != nil {
			return svc, fmt.Errorf("load %s endpoint: %w", name, err)
		}
		id, err := ep.ID()
		if err != nil {
			return svc, err
		}
		if err := srv.Select(ctx, svc, &svc, dagql.Selector{Field: "withEndpoint", Args: []dagql.NamedInput{
			{Name: "name", Value: dagql.String(name)},
			{Name: "endpoint", Value: dagql.NewID[*core.ServiceEndpoint](id)},
		}}); err != nil {
			return svc, err
		}
	}
	return svc, nil
}

func hostProviderSocket(ctx context.Context, _ *core.Host, args struct {
	Name       string
	Configured bool `default:"false"`
}) (result dagql.Result[*core.Socket], err error) {
	if !slices.Contains(hostProviderNames, args.Name) && !(args.Configured && args.Name == sockets.Windows) {
		return result, fmt.Errorf("unknown host provider %q", args.Name)
	}
	// Use the held scope even when workspace metadata points to another client.
	scope, ok := engine.ClientScopeFromContext(ctx)
	if !ok || !scope.Lease().Held() {
		return result, status.Error(codes.PermissionDenied, "host providers require a current client scope")
	}
	q, err := core.CurrentQuery(ctx)
	if err != nil {
		return result, err
	}
	conn, available, err := q.SpecificClientAttachableConn(ctx, scope.ClientID(), core.SpecificClientAttachableConnOpts{CurrentClientOnly: true})
	if err != nil {
		return result, err
	}
	if !available || conn == nil {
		return result, status.Error(codes.Unavailable, "host providers require an attached client")
	}
	address := sockets.ProviderURL(args.Name)
	if args.Configured {
		address = sockets.DefaultProviderURL(args.Name)
	}
	if _, err := sshforward.NewSSHClient(conn).CheckAgent(ctx, &sshforward.CheckAgentRequest{ID: address}); err != nil {
		return result, err
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return result, err
	}
	handle := dagql.SessionResourceHandle(hashutil.HashStrings(address, rand.Text()))
	result, err = dagql.NewResultForCurrentCall(ctx, &core.Socket{Kind: core.SocketKindHostProvider, Handle: handle})
	if err != nil {
		return result, err
	}
	result, err = result.WithContentDigest(ctx, digest.Digest(handle))
	if err != nil {
		return result, err
	}
	result, err = result.WithSessionResourceHandle(ctx, handle)
	if err != nil {
		return result, err
	}
	return result, cache.BindSessionResource(ctx, scope.SessionID(), scope.ClientID(), handle, &core.Socket{
		Kind:           core.SocketKindHostProvider,
		URLVal:         address,
		SourceClientID: scope.ClientID(),
	})
}

// A custom provider may use a multiplexed socket. Giving a holder of that
// provider the raw socket would grant access to the other services too.
func dedicatedProviderSocket(ctx context.Context, socket dagql.ObjectResult[*core.Socket], name string) (dagql.ObjectResult[*core.Socket], error) {
	var zero dagql.ObjectResult[*core.Socket]
	if socket.Self().Kind == core.SocketKindHostProvider {
		resolved, err := core.ResolveSessionSocket(ctx, socket.Self())
		if err != nil {
			return zero, err
		}
		scope, ok := engine.ClientScopeFromContext(ctx)
		if ok && scope.Lease().Held() && resolved.SourceClientID == scope.ClientID() && resolved.URLVal == sockets.ProviderURL(name) {
			return socket, nil
		}
	}
	return zero, status.Errorf(codes.PermissionDenied, "only the current client's dedicated %s provider can expose its socket", name)
}
