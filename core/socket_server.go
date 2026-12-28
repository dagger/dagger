package core

import (
	"context"
	"errors"
	"fmt"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/session/sockets"
	"github.com/dagger/dagger/util/hashutil"
	"github.com/opencontainers/go-digest"
)

// Check the module type before DagQL erases object arguments to ID.
func (obj *ModuleObject) socketServerField() (dagql.Field[*ModuleObject], bool) {
	fn, ok := obj.TypeDef.FunctionByName("serve")
	if !ok || fn.Name != "serve" || len(fn.Args) != 1 || fn.ReturnType.Self().Kind != TypeDefKindVoid {
		return dagql.Field[*ModuleObject]{}, false
	}
	arg := fn.Args[0].Self()
	typ := arg.TypeDef.Self()
	if arg.Name != "listener" || typ.Optional || typ.Kind != TypeDefKindObject || typ.AsObject.Value.Self().Name != "SocketListener" {
		return dagql.Field[*ModuleObject]{}, false
	}
	return dagql.Field[*ModuleObject]{
		Spec: &dagql.FieldSpec{
			Name:        "asSocket",
			Type:        &Socket{},
			Description: "Return a socket that starts this object's serve function on demand.",
			ViewFilter:  AfterVersion(engine.ServiceEndpointsVersion),
			// The socket names the receiver and runs nothing.
			FollowsFromInputs: true,
		},
		Func: func(ctx context.Context, receiver dagql.ObjectResult[*ModuleObject], _ map[string]dagql.Input, _ call.View) (dagql.AnyResult, error) {
			return dagql.NewResultForCurrentCall(ctx, &Socket{Kind: SocketKindModule, Server: receiver})
		},
	}, true
}

// All endpoints and direct connections to one server share a module invocation.
type moduleSocketServer struct {
	receiver dagql.ObjectResult[*ModuleObject]
}

func (s moduleSocketServer) key(ctx context.Context) (digest.Digest, error) {
	d, err := s.receiver.ContentPreferredDigest(ctx)
	if err != nil {
		return "", err
	}
	return hashutil.HashStrings("module-socket", s.receiver.Type().Name(), d.String()), nil
}

// The listener belongs to the module that implements serve. The client that
// starts the service can be a different module, or a standalone client.
type moduleSocketListenerKey struct{}

func (s moduleSocketServer) Start(ctx context.Context, running *RunningService, _ digest.Digest, opts ServiceStartOpts) error {
	obj := s.receiver.Self()
	ctx = dagql.WithResultScope(ctx, obj.ResultScope())
	srv, err := dagqlServerForModule(ctx, obj.Module)
	if err != nil {
		return err
	}
	owner, err := moduleSocketOwner(ctx, obj.Module)
	if err != nil {
		return err
	}
	running.Host = s.receiver.Type().Name() + ".serve"
	return runSocketServer(ctx, opts.startupDone, running, owner, func(ctx context.Context, binding *sockets.Binding) error {
		target, release, err := bindSocketListener(ctx, binding)
		if err != nil {
			return err
		}
		defer release()
		var listener dagql.ObjectResult[*SocketListener]
		listenerCtx := context.WithValue(ctx, moduleSocketListenerKey{}, target)
		if err := srv.Select(listenerCtx, srv.Root(), &listener, dagql.Selector{Field: "__newSocketListener"}); err != nil {
			return fmt.Errorf("create module listener: %w", err)
		}
		id, err := listener.ID()
		if err != nil {
			return err
		}
		running.moduleSocket = target.Socket()
		var result dagql.AnyResult
		return srv.Select(ctx, s.receiver, &result, dagql.Selector{
			Field: "serve",
			Args:  []dagql.NamedInput{{Name: "listener", Value: dagql.NewAnyID(id)}},
		})
	})
}

var errSocketServerStopped = errors.New("socket server stopped")
var errSocketListenerLost = errors.New("socket server lost its listener registration")

// The runtime can return the stop cause itself or wrap it in a transport error.
func isSocketServerStop(ctx context.Context, err error) bool {
	return errors.Is(err, errSocketServerStopped) || errors.Is(context.Cause(ctx), errSocketServerStopped)
}

// Each start passes a fresh listener ID, so a previous invocation cannot
// satisfy this call. The registration stream signals readiness.
func runSocketServer(ctx context.Context, startupDone <-chan struct{}, running *RunningService, owner string, serve func(context.Context, *sockets.Binding) error) error {
	serveCtx, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	var exitErr error
	binding := sockets.NewServerBinding(owner, func(sessionClosing bool) {
		if sessionClosing {
			cancel(errSocketServerStopped)
			return
		}
		cancel(errSocketListenerLost)
	})
	go func() {
		defer close(done)
		err := serve(serveCtx, binding)
		switch context.Cause(serveCtx) {
		case errSocketServerStopped:
			return
		case errSocketListenerLost:
			err = errSocketListenerLost
		}
		if err == nil {
			err = errors.New("returned while the socket was in use")
		}
		exitErr = fmt.Errorf("%s: %w", running.Host, err)
	}()
	running.Wait = func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-done:
			return exitErr
		}
	}
	running.Stop = func(ctx context.Context, _ bool) error {
		cancel(errSocketServerStopped)
		return running.Wait(ctx)
	}
	// The caller owns the startup deadline. A cold module may need to build before Serve can register.
	select {
	case <-startupDone:
		cancel(context.Canceled)
		return context.Canceled
	case <-binding.Ready():
		// A registration can disappear before the start goroutine wakes up.
		return context.Cause(serveCtx)
	case <-done:
		cancel(exitErr)
		return exitErr
	case <-ctx.Done():
		cancel(context.Cause(ctx))
		return context.Cause(ctx)
	}
}

func (socket *Socket) startModuleSocket(ctx context.Context) (*Socket, func(), error) {
	q, err := CurrentQuery(ctx)
	if err != nil {
		return nil, nil, err
	}
	svcs, err := q.Services(ctx)
	if err != nil {
		return nil, nil, err
	}
	backend := moduleSocketServer{socket.Server}
	key, err := backend.key(ctx)
	if err != nil {
		return nil, nil, err
	}
	running, err := svcs.Start(ctx, key, backend, false)
	if err != nil {
		return nil, nil, err
	}
	release := func() { svcs.Detach(context.WithoutCancel(ctx), running) }
	return running.moduleSocket, release, nil
}

func (socket *Socket) connectModule(ctx context.Context) (SocketConn, error) {
	native, release, err := socket.startModuleSocket(ctx)
	if err != nil {
		return nil, err
	}
	conn, err := native.connectNative(ctx)
	if err != nil {
		release()
		return nil, err
	}
	return &endpointConn{SocketConn: conn, release: release}, nil
}
