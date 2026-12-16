package hostshare

import (
	context "context"

	grpc "google.golang.org/grpc"
)

// WatcherAttachable serves the Watcher service with a function.
type WatcherAttachable func(context.Context, *GuestSessionEvent)

func (h WatcherAttachable) Register(srv *grpc.Server) {
	RegisterWatcherServer(srv, h)
}

func (h WatcherAttachable) GuestSession(ctx context.Context, ev *GuestSessionEvent) (*Ack, error) {
	h(ctx, ev)
	return &Ack{}, nil
}
