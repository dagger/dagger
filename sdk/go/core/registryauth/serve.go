// Package registryauth serves credentials for container registries through a Dagger session.
package registryauth

import (
	"context"
	"errors"
	"io"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"dagger.io/dagger/core/internal/socketclient"
	"dagger.io/dagger/engineconn/streams"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Lookup returns a username and password or token. Check the destination
// before returning credentials. Any error rejects the operation.
type Lookup func(ctx context.Context, host, repository string, push bool) (username, password string, err error)

// Serve registers lookup until the caller closes the server or cancels ctx.
// Pass the client that created the listener when using a non-default client.
func Serve(ctx context.Context, listener *core.SocketListener, lookup Lookup, opts ...Option) (io.Closer, error) {
	if lookup == nil {
		return nil, errors.New("nil credential lookup")
	}
	return socketclient.Register(ctx, listener, &handler{lookup: lookup}, opts)
}

type Option = socketclient.Option

// WithClient selects the client that created the listener.
func WithClient(c *dagger.Client) Option { return socketclient.WithClient(c) }

type handler struct {
	streams.UnimplementedContainerRegistryAuthServer
	lookup Lookup
}

func (h *handler) GetRegistryCredential(ctx context.Context, req *streams.RegistryCredentialRequest) (*streams.RegistryCredential, error) {
	username, password, err := h.lookup(ctx, req.Host, req.Repository, req.Push)
	if err != nil || password == "" {
		// An upstream error can contain secrets.
		return nil, status.Error(codes.PermissionDenied, "credential lookup failed")
	}
	return &streams.RegistryCredential{Username: username, Password: password}, nil
}
