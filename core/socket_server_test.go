package core

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/session/sockets"
	"github.com/stretchr/testify/require"
)

func TestSocketServerLifecycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	server := &RunningService{Host: "web.serve"}
	var binding *sockets.Binding
	stopped := make(chan struct{})
	err := runSocketServer(ctx, nil, server, "web", func(ctx context.Context, b *sockets.Binding) error {
		binding = b
		defer close(stopped)
		release, err := binding.Register("web", nil, "listener", "server")
		if err != nil {
			return err
		}
		defer release(false)
		<-ctx.Done()
		return context.Cause(ctx)
	})
	require.NoError(t, err)
	select {
	case <-binding.Ready():
	default:
		t.Fatal("server started before registration")
	}
	require.NoError(t, server.Stop(ctx, false))
	require.NoError(t, server.Wait(ctx))
	require.NoError(t, ctx.Err())
	<-stopped
}

func TestSocketServerCancelBeforeReady(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stopped := make(chan struct{})
	err := runSocketServer(t.Context(), ctx.Done(), &RunningService{}, "web", func(ctx context.Context, _ *sockets.Binding) error {
		defer close(stopped)
		cancel()
		<-ctx.Done()
		return ctx.Err()
	})
	require.ErrorIs(t, err, context.Canceled)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not stop")
	}
}

func TestSocketServerCancelNestedStartup(t *testing.T) {
	caller, cancel := context.WithCancel(t.Context())
	defer cancel()
	parent := ServiceStartOpts{startupDone: caller.Done()}
	startup, release := parent.backendStartupContext(context.WithoutCancel(caller))
	defer release()
	// The nested service has its own detached lifetime.
	lifetime, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	err := runSocketServer(lifetime, startup.Done(), &RunningService{}, "web", func(ctx context.Context, _ *sockets.Binding) error {
		cancel()
		<-ctx.Done()
		return ctx.Err()
	})
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, lifetime.Err())
}

func TestSocketServerExit(t *testing.T) {
	failed := errors.New("cannot serve")
	for _, err := range []error{nil, failed} {
		server := &RunningService{Host: "web.serve"}
		got := runSocketServer(t.Context(), nil, server, "web", func(context.Context, *sockets.Binding) error { return err })
		require.ErrorContains(t, got, "web.serve")
		if err != nil {
			require.ErrorIs(t, got, err)
		}
	}
}

// Both Socket and SocketListener appear as ID! in GraphQL.
func TestSocketServerSignature(t *testing.T) {
	ctx := t.Context()
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.CloseDiscardingPersistence()) })
	srv := newCoreDagqlServerForTest(t, &Query{})
	installTypeDefTestClasses(srv)
	ret := newTypeDefAttachedResult(t, ctx, cache, srv, "return", &TypeDef{Kind: TypeDefKindVoid, Optional: true})
	for _, tc := range []struct {
		name, typ       string
		optional, match bool
	}{
		{"listener", "SocketListener", false, true},
		{"listener", "Socket", false, false},
		{"listener", "SocketListener", true, false},
		{"other", "SocketListener", false, false},
	} {
		t.Run(tc.name+tc.typ, func(t *testing.T) {
			obj := newTypeDefAttachedResult(t, ctx, cache, srv, "object"+tc.typ, NewObjectTypeDef(tc.typ, "", nil))
			typ := newTypeDefAttachedResult(t, ctx, cache, srv, t.Name()+"-type", (&TypeDef{Optional: tc.optional}).WithObject(obj))
			arg := newTypeDefAttachedResult(t, ctx, cache, srv, t.Name()+"-arg", &FunctionArg{Name: tc.name, TypeDef: typ})
			fn := newTypeDefAttachedResult(t, ctx, cache, srv, t.Name()+"-fn", NewFunction("Serve", ret).WithArg(arg))
			receiver := &ModuleObject{TypeDef: NewObjectTypeDef("WebServer", "", nil).WithFunction(fn)}
			_, ok := receiver.socketServerField()
			require.Equal(t, tc.match, ok)
		})
	}
}

func TestSocketServerRegistrationLoss(t *testing.T) {
	t.Run("unexpected", func(t *testing.T) { testSocketServerUnregister(t, false, errSocketListenerLost) })
	t.Run("session shutdown", func(t *testing.T) { testSocketServerUnregister(t, true, nil) })
}

func testSocketServerUnregister(t *testing.T, sessionClosing bool, want error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	running := &RunningService{Host: "web.serve"}
	drop := make(chan struct{})
	err := runSocketServer(ctx, nil, running, "web", func(ctx context.Context, b *sockets.Binding) error {
		release, err := b.Register("web", nil, "listener", "server")
		if err != nil {
			return err
		}
		<-drop
		release(sessionClosing)
		// The module is still running after the registration stream ends.
		<-ctx.Done()
		return context.Cause(ctx)
	})
	require.NoError(t, err)
	close(drop)
	require.ErrorIs(t, running.Wait(ctx), want)
	require.NoError(t, ctx.Err())
}

func TestSocketServerReleasesListener(t *testing.T) {
	cache, err := dagql.NewCache(t.Context(), "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.CloseDiscardingPersistence()) })
	ctx := engine.ContextWithClientMetadata(dagql.ContextWithCache(t.Context(), cache), &engine.ClientMetadata{SessionID: "s", ClientID: "c"})
	for i := range 4 {
		running := &RunningService{Host: "web.serve"}
		var handle dagql.SessionResourceHandle
		failed := errors.New("failed before registration")
		err := runSocketServer(ctx, nil, running, "web", func(ctx context.Context, b *sockets.Binding) error {
			l, release, err := bindSocketListener(ctx, b)
			if err != nil {
				return err
			}
			defer release()
			handle = l.Handle
			if i%2 == 0 {
				return failed
			}
			unregister, err := b.Register("web", nil, "listener", "server")
			if err != nil {
				return err
			}
			defer unregister(false)
			<-ctx.Done()
			return context.Cause(ctx)
		})
		if i%2 == 0 {
			require.ErrorIs(t, err, failed)
		} else {
			require.NoError(t, err)
			_, err = cache.ResolveSessionResource(ctx, "s", "c", handle)
			require.NoError(t, err)
			require.NoError(t, running.Stop(ctx, false))
		}
		_, err = cache.ResolveSessionResource(ctx, "s", "c", handle)
		require.ErrorContains(t, err, "no bound resource")
	}
}
