// Package githttpauth serves credentials for Git over HTTP through a Dagger session.
package githttpauth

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
type Lookup func(ctx context.Context, url string) (username, password string, err error)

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
	streams.UnimplementedGitHTTPAuthServer
	lookup Lookup
}

func (h *handler) GetGitCredential(ctx context.Context, req *streams.GitCredentialRequest) (*streams.GitCredential, error) {
	username, password, err := h.lookup(ctx, req.Url)
	if err != nil || password == "" {
		// An upstream error can contain secrets.
		return nil, status.Error(codes.PermissionDenied, "credential lookup failed")
	}
	return &streams.GitCredential{Username: username, Password: password}, nil
}
