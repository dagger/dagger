package sockets

import (
	"context"
	"errors"
	"sync"

	"dagger.io/dagger/engineconn/streams"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A Binding belongs to the session resource, across module invocations.
// Only the route changes when a new process serves the same socket.
type Binding struct {
	owner  string
	mu     sync.Mutex
	active *route
}

type route struct {
	cc                 *grpc.ClientConn
	socketID, serverID string
}

func NewBinding(owner string) *Binding { return &Binding{owner: owner} }

// Register atomically claims the socket and returns a release function
// scoped to this registration. Knowing the socket ID only permits dialing.
func (b *Binding) Register(owner string, cc *grpc.ClientConn, socketID, serverID string) (func(), error) {
	if b == nil || owner != b.owner {
		return nil, status.Error(codes.PermissionDenied, "only the creating module or client can serve this socket")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.active != nil {
		return nil, status.Error(codes.AlreadyExists, "socket already has a listener")
	}
	r := &route{cc, socketID, serverID}
	b.active = r
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.active == r {
			b.active = nil
		}
	}, nil
}

func (b *Binding) Open(ctx context.Context) (streams.Socket_ConnectClient, error) {
	b.mu.Lock()
	r := b.active
	b.mu.Unlock()
	if r == nil {
		return nil, errors.New("native socket: no server")
	}
	return Open(ctx, r.cc, r.socketID, r.serverID)
}
