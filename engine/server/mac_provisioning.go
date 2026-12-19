package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/session/mac"
	"github.com/dagger/dagger/engine/session/windowsvm"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// macProvisioningRoute is a sealed link to the client that started the
// nested execution. Cross-session links also end with the exec endpoint.
type macProvisioningRoute struct {
	parent          *clientRecord
	done            <-chan struct{}
	authority       string
	used            *atomic.Bool
	disabled        bool
	nativeAncestor  bool
	windowsAncestor bool
}

func (srv *Server) newMacProvisioningRoute(ctx context.Context) (*macProvisioningRoute, error) {
	parent, err := srv.nonModuleParentClient(ctx)
	if err != nil {
		return nil, err
	}
	route := &macProvisioningRoute{
		parent:    parent.clientRecord,
		authority: parent.cacheMacProvisioningAuthority(),
		used:      engine.NestedMacUse(ctx), disabled: engine.InheritedMacProvisioningDisabled(ctx),
		windowsAncestor: engine.HasNativeWindowsAncestor(ctx) || parent.macProvisioningParent != nil && parent.macProvisioningParent.windowsAncestor,
		nativeAncestor:  engine.HasNativeMacAncestor(ctx) || parent.macProvisioningParent != nil && parent.macProvisioningParent.nativeAncestor,
	}
	if route.disabled {
		route.authority = ""
	}
	return route, nil
}

func (route *macProvisioningRoute) providerSource() (*clientRecord, error) {
	var source *clientRecord
	for ; route != nil; route = source.macProvisioningParent {
		if route.used != nil {
			route.used.Store(true)
		}
		if route.disabled {
			return nil, status.Error(codes.FailedPrecondition, "service sessions cannot inherit a Mac provisioning route")
		}
		select {
		case <-route.done:
			return nil, status.Error(codes.Unavailable, "the exec endpoint for Mac provisioning is closed")
		default:
		}
		source = route.parent
		sess := source.daggerSession
		sess.scopeMu.Lock()
		accepting := source.accepting && sess.state.Load() == sessionStateInitialized
		sess.scopeMu.Unlock()
		if !accepting {
			return nil, status.Error(codes.Unavailable, "the parent client for Mac provisioning is closed")
		}
	}
	return source, nil
}

func (route *macProvisioningRoute) useCachedOutput(ctx context.Context) error {
	source, err := route.providerSource()
	if err != nil {
		return err
	}
	_, available, err := source.daggerSession.resolveClientAttachableCaller(ctx, source, true, nil)
	if err != nil {
		return err
	}
	if !available {
		return status.Error(codes.Unavailable, "the parent Mac provisioning attachable is unavailable")
	}
	return nil
}

func (srv *Server) macProvisioningClient(ctx context.Context, method string) (mac.Client, error) {
	if !strings.HasPrefix(method, "/dagger.mac.Machines/") && !strings.HasPrefix(method, "/dagger.mac.Interactive/") {
		return nil, status.Error(codes.PermissionDenied, "the Mac provisioning route requires a provisioning method")
	}
	conn, native, err := srv.vmProvisioningConn(ctx, method, errors.New("this Dagger client does not supply Mac VMs"))
	if err != nil {
		return nil, err
	}
	return mac.NewTracingMachinesClient(conn, native), nil
}

func (srv *Server) windowsProvisioningClient(ctx context.Context, private bool) (windowsvm.ProviderClient, error) {
	conn, nested, err := srv.vmProvisioningConn(ctx, windowsvm.Provider_Run_FullMethodName, errors.New("select a Windows provider with --windows-provider"))
	if err != nil {
		return nil, err
	}
	if nested && private {
		return nil, status.Error(codes.FailedPrecondition, "the parent command already holds the private Windows VM")
	}
	return windowsvm.NewProviderClient(conn), nil
}

// Both VM providers follow the same sealed execution ancestry. Only the
// typed clients above can use this connection. Never expose a parent socket.
func (srv *Server) vmProvisioningConn(ctx context.Context, method string, missing error) (*grpc.ClientConn, bool, error) {
	client, err := srv.nonModuleParentClient(ctx)
	if err != nil {
		return nil, false, err
	}
	source := client.clientRecord
	source.daggerSession.scopeMu.Lock()
	inert := source.inertAttachables
	source.daggerSession.scopeMu.Unlock()
	if inert {
		return nil, false, status.Error(codes.PermissionDenied, "SDK client access to host session attachables is denied")
	}
	route := source.macProvisioningParent
	inherited := route != nil
	if inherited {
		source, err = route.providerSource()
		if err != nil {
			return nil, false, err
		}
	}

	sess := source.daggerSession
	// New work must fail promptly if an inherited attachable disconnected.
	// A root client can still be initializing its own attachables.
	caller, ok, err := sess.resolveClientAttachableCaller(ctx, source, inherited, sess.getClientCaller)
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return nil, false, status.Error(codes.Unavailable, "the parent VM provisioning attachable is unavailable")
	}
	if !caller.Supports(method) {
		return nil, false, missing
	}
	conn := caller.Conn()
	if conn == nil {
		return nil, false, fmt.Errorf("VM provisioning client %q has no attachable connection", source.clientID)
	}
	if method == windowsvm.Provider_Run_FullMethodName {
		return conn, inherited && route.windowsAncestor, nil
	}
	return conn, inherited && route.nativeAncestor, nil
}
