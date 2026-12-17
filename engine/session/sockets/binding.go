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
	owner     string
	mu        sync.Mutex
	active    *route
	ready     chan struct{}
	onRelease func(sessionClosing bool)
}

type route struct {
	cc                   *grpc.ClientConn
	listenerID, serverID string
}

func NewBinding(owner string) *Binding { return &Binding{owner: owner} }

// NewServerBinding ties a single registration to a module invocation.
// Client-created listeners instead allow successive registrations.
func NewServerBinding(owner string, onRelease func(sessionClosing bool)) *Binding {
	return &Binding{owner: owner, ready: make(chan struct{}), onRelease: onRelease}
}

// Ready closes when a module server registers. It is nil for client listeners.
func (b *Binding) Ready() <-chan struct{} { return b.ready }

// Register atomically claims the socket and returns a release function
// scoped to this registration. A socket ID only permits dialing.
func (b *Binding) Register(owner string, cc *grpc.ClientConn, listenerID, serverID string) (func(sessionClosing bool), error) {
	if b == nil || owner != b.owner {
		return nil, status.Error(codes.PermissionDenied, "only the creating module or client can serve this socket")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.active != nil {
		return nil, status.Error(codes.AlreadyExists, "socket already has a listener")
	}
	if b.ready != nil {
		select {
		case <-b.ready:
			return nil, status.Error(codes.FailedPrecondition, "module socket server has stopped")
		default:
		}
	}
	r := &route{cc, listenerID, serverID}
	b.active = r
	if b.ready != nil {
		close(b.ready)
	}
	return func(sessionClosing bool) {
		b.mu.Lock()
		if b.active != r {
			b.mu.Unlock()
			return
		}
		b.active = nil
		b.mu.Unlock()
		if b.onRelease != nil {
			b.onRelease(sessionClosing)
		}
	}, nil
}

// Target selects one active listener for the duration of an RPC.
func (b *Binding) Target(ctx context.Context) (context.Context, *grpc.ClientConn, error) {
	b.mu.Lock()
	r := b.active
	b.mu.Unlock()
	if r == nil {
		return ctx, nil, errors.New("native socket: no server")
	}
	return routeContext(ctx, r.listenerID, r.serverID), r.cc, nil
}
func (b *Binding) Open(ctx context.Context) (streams.Socket_ConnectClient, error) {
	ctx, cc, err := b.Target(ctx)
	if err != nil {
		return nil, err
	}
	return open(ctx, cc)
}
