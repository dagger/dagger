package core

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/session/sockets"
	"github.com/stretchr/testify/require"
)

func TestSocketServerLifecycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	server := &RunningService{Host: "web.serve"}
	binding := sockets.NewBinding("web")
	stopped := make(chan struct{})
	err := runSocketServer(ctx, server, binding, func(ctx context.Context) error {
		defer close(stopped)
		release, err := binding.Register("web", nil, "listener", "server")
		if err != nil {
			return err
		}
		defer release()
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

func TestSocketServerExit(t *testing.T) {
	failed := errors.New("cannot serve")
	for _, err := range []error{nil, failed} {
		server := &RunningService{Host: "web.serve"}
		got := runSocketServer(t.Context(), server, sockets.NewBinding("web"), func(context.Context) error { return err })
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
