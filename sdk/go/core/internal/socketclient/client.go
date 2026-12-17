// Package socketclient selects the client for a socket operation.
package socketclient

import (
	"context"
	"fmt"
	"io"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"dagger.io/dagger/engineconn/streams"
)

type Option func(*options)
type options struct{ client *dagger.Client }

func WithClient(c *dagger.Client) Option { return func(o *options) { o.client = c } }

func Client(ctx context.Context, opts []Option) (*dagger.Client, error) {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	if o.client != nil {
		return o.client, nil
	}
	return dagger.Default(ctx)
}

func Register(ctx context.Context, listener *core.SocketListener, h streams.ListenerHandler, opts []Option) (io.Closer, error) {
	if listener == nil {
		return nil, fmt.Errorf("nil socket listener")
	}
	client, err := Client(ctx, opts)
	if err != nil {
		return nil, err
	}
	id, err := listener.ID(ctx)
	if err != nil {
		return nil, fmt.Errorf("listener ID: %w", err)
	}
	return client.RegisterSocketListener(ctx, string(id), h)
}
