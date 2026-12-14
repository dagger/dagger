package core

import (
	"context"
	"errors"
	"fmt"
	"time"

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
type moduleSocketBindingKey struct{}

func (s moduleSocketServer) Start(ctx context.Context, running *RunningService, _ digest.Digest, _ ServiceStartOpts) error {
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
	binding := sockets.NewBinding(owner)
	var listener dagql.ObjectResult[*SocketListener]
	listenerCtx := context.WithValue(ctx, moduleSocketBindingKey{}, binding)
	if err := srv.Select(listenerCtx, srv.Root(), &listener, dagql.Selector{Field: "socketListener"}); err != nil {
		return fmt.Errorf("create module listener: %w", err)
	}
	id, err := listener.ID()
	if err != nil {
		return err
	}
	running.moduleSocket = listener.Self().Socket()
	running.Host = s.receiver.Type().Name() + ".serve"
	return runSocketServer(ctx, running, binding, func(ctx context.Context) error {
		var result dagql.AnyResult
		return srv.Select(ctx, s.receiver, &result, dagql.Selector{
			Field: "serve",
			Args:  []dagql.NamedInput{{Name: "listener", Value: dagql.NewAnyID(id)}},
		})
	})
}

// Each start passes a fresh listener ID, so a previous invocation cannot
// satisfy this call. The registration stream signals readiness.
func runSocketServer(ctx context.Context, running *RunningService, binding *sockets.Binding, serve func(context.Context) error) error {
	serveCtx, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	var exitErr error
	stop := errors.New("socket server stopped")
	go func() {
		defer close(done)
		err := serve(serveCtx)
		if errors.Is(context.Cause(serveCtx), stop) {
			return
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
		cancel(stop)
		return running.Wait(ctx)
	}
	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	select {
	case <-binding.Ready():
		return nil
	case <-done:
		cancel(exitErr)
		return exitErr
	case <-ctx.Done():
		cancel(context.Cause(ctx))
		return context.Cause(ctx)
	case <-timer.C:
		cancel(stop)
		return fmt.Errorf("%s did not register its listener within 30s", running.Host)
	}
}

func (socket *Socket) connectModule(ctx context.Context) (SocketConn, error) {
	q, err := CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	svcs, err := q.Services(ctx)
	if err != nil {
		return nil, err
	}
	backend := moduleSocketServer{socket.Server}
	key, err := backend.key(ctx)
	if err != nil {
		return nil, err
	}
	running, err := svcs.Start(ctx, key, backend, false)
	if err != nil {
		return nil, err
	}
	release := func() { svcs.Detach(context.WithoutCancel(ctx), running) }
	conn, err := running.moduleSocket.connectNative(ctx)
	if err != nil {
		release()
		return nil, err
	}
	return &endpointConn{SocketConn: conn, release: release}, nil
}
