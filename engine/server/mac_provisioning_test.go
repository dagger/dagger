package server

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/engine"
	engineclient "github.com/dagger/dagger/engine/client"
	"github.com/dagger/dagger/engine/session/mac"
	"github.com/dagger/dagger/engine/session/windowsvm"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func TestMacProvisioningInheritsOnlyTheParentProvider(t *testing.T) {
	srv := newTeardownTestServer(t)
	srv.telemetryPubSub = NewPubSub(srv)
	t.Cleanup(func() { require.NoError(t, srv.engineCache.Close(context.Background())) })

	main := connectMacProvisioningTestClient(t, srv, srv, "outer", "mac-host")
	assertMacProvisioningHost(t, srv, main.ctx, "mac-host")
	assertNestedMacAncestor(t, srv, main.ctx, false)
	mainScope, _ := engine.ClientScopeFromContext(main.ctx)
	rootAuthority := mainScope.MacProvisioningAuthority()
	require.NotEmpty(t, rootAuthority)

	winMD := engine.ClientMetadata{SessionID: main.record.daggerSession.sessionID, ClientID: "win-exec", ClientSecretToken: "win-token"}
	winTransport, err := srv.RegisterNestedClientTransportForExec(engine.WithNativeWindowsAncestor(main.ctx), &winMD, main.record.clientID, winMD.ClientID, false)
	require.NoError(t, err)
	t.Cleanup(winTransport.Close)
	winScope := macProvisioningTestScope(t, main.record.daggerSession, winMD.ClientID)
	assertNestedMacAncestor(t, srv, winScope, false)
	_, err = srv.windowsProvisioningClient(winScope, true)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	_, err = srv.windowsProvisioningClient(winScope, false)
	require.NoError(t, err)

	// A native Mac exec has its own attachables identity and inherits the Mac route.
	nestedMetadata := engine.ClientMetadata{
		SessionID: main.record.daggerSession.sessionID, ClientID: "exec", ClientSecretToken: "exec-token",
	}
	nestedCtx, nestedUse := engine.WithNestedMacUse(main.ctx)
	transport, err := srv.RegisterNestedClientTransportForExec(engine.WithNativeMacAncestor(nestedCtx), &nestedMetadata, main.record.clientID, nestedMetadata.ClientID, false)
	require.NoError(t, err)
	t.Cleanup(transport.Close)
	nestedScope := macProvisioningTestScope(t, main.record.daggerSession, nestedMetadata.ClientID)
	require.False(t, nestedUse.Load())
	assertMacProvisioningHost(t, srv, nestedScope, "mac-host")
	assertNestedMacAncestor(t, srv, nestedScope, true)
	require.True(t, nestedUse.Load())

	// A Go module function runs with inert host attachables. Its exec must
	// capture the verified non-module parent, even if effective metadata names
	// a different client.
	moduleMetadata := engine.ClientMetadata{
		SessionID: nestedMetadata.SessionID, ClientID: "go-module", ClientSecretToken: "module-token",
	}
	moduleTransport, err := srv.RegisterNestedClientTransport(nestedScope, &moduleMetadata, nestedMetadata.ClientID)
	require.NoError(t, err)
	t.Cleanup(moduleTransport.Close)
	sess := main.record.daggerSession
	sess.clientMu.RLock()
	module := sess.clientRuntimes[moduleMetadata.ClientID]
	sess.clientMu.RUnlock()
	module.mod = sessionTestModuleResult(t, "go")
	sess.scopeMu.Lock()
	module.inertAttachables = true
	sess.scopeMu.Unlock()
	moduleScope := macProvisioningTestScope(t, sess, moduleMetadata.ClientID)
	assertMacProvisioningHost(t, srv, moduleScope, "mac-host")
	windows, err := srv.windowsProvisioningClient(moduleScope, true)
	require.NoError(t, err)
	got, err := windows.Execute(moduleScope, &windowsvm.Plan{})
	require.NoError(t, err)
	require.Equal(t, "mac-host", string(got.Stdout))

	// A new session has a separate root and a local attachable, as the CLI in a
	// daggerInDaggerNewSession exec does. Only the Mac provisioning route follows its parent.
	moduleCtx, moduleUse := engine.WithNestedMacUse(engine.ContextWithClientMetadata(moduleScope, &main.metadata))
	endpointCtx, closeEndpoint := context.WithCancel(moduleCtx)
	t.Cleanup(closeEndpoint)
	endpoint, err := srv.NewExecSessionHandler(endpointCtx)
	require.NoError(t, err)
	child := connectMacProvisioningTestClient(t, srv, endpoint, "new-session", "linux-exec")
	childScope, _ := engine.ClientScopeFromContext(child.ctx)
	require.Equal(t, rootAuthority, childScope.MacProvisioningAuthority())
	require.False(t, moduleUse.Load())
	require.NoError(t, childScope.RecordMacProvisioningUse(child.ctx))
	require.True(t, moduleUse.Load())
	assertMacProvisioningHost(t, srv, child.ctx, "mac-host")
	windows, err = srv.windowsProvisioningClient(child.ctx, true)
	require.NoError(t, err)
	got, err = windows.Execute(child.ctx, &windowsvm.Plan{})
	require.NoError(t, err)
	require.Equal(t, "mac-host", string(got.Stdout))
	management, available, err := srv.SpecificClientAttachableConn(child.ctx, child.record.clientID, core.SpecificClientAttachableConnOpts{CurrentClientOnly: true})
	require.NoError(t, err)
	require.True(t, available)
	capacity, err := mac.NewManagementClient(management).Capacity(child.ctx, &mac.MachineCapacityRequest{})
	require.NoError(t, err)
	require.Equal(t, "linux-exec", capacity.Host)
	hostCaller, err := child.record.daggerSession.resolveHostServiceCaller(child.ctx, child.record.clientID)
	require.NoError(t, err)
	require.Same(t, management, hostCaller.Conn())
	_, err = srv.macProvisioningClient(child.ctx, "/dagger.mac.Management/Capacity")
	require.Equal(t, codes.PermissionDenied, status.Code(err), "%v", err)

	moduleUse.Store(false)
	nestedUse.Store(false)
	grandchildCtx, grandchildUse := engine.WithNestedMacUse(child.ctx)
	grandchildEndpoint, err := srv.NewExecSessionHandler(grandchildCtx)
	require.NoError(t, err)
	grandchild := connectMacProvisioningTestClient(t, srv, grandchildEndpoint, "second-new-session", "inner-linux-exec")
	grandchildScope, _ := engine.ClientScopeFromContext(grandchild.ctx)
	require.Equal(t, rootAuthority, grandchildScope.MacProvisioningAuthority())
	require.NoError(t, grandchildScope.RecordMacProvisioningUse(grandchild.ctx))
	require.True(t, grandchildUse.Load())
	require.True(t, moduleUse.Load())
	require.True(t, nestedUse.Load())
	assertMacProvisioningHost(t, srv, grandchild.ctx, "mac-host")
	assertNestedMacAncestor(t, srv, grandchild.ctx, true)

	serviceCtx := engine.WithoutInheritedMacProvisioning(main.ctx)
	serviceEndpoint, err := srv.NewExecSessionHandler(serviceCtx)
	require.NoError(t, err)
	service := connectMacProvisioningTestClient(t, srv, serviceEndpoint, "service-session", "service")
	serviceScope, _ := engine.ClientScopeFromContext(service.ctx)
	require.Empty(t, serviceScope.MacProvisioningAuthority())
	_, err = srv.macProvisioningClient(service.ctx, "/dagger.mac.Machines/Resolve")
	require.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)

	_, err = srv.windowsProvisioningClient(service.ctx, true)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	serviceChildEndpoint, err := srv.NewExecSessionHandler(service.ctx)
	require.NoError(t, err)
	serviceChild := connectMacProvisioningTestClient(t, srv, serviceChildEndpoint, "service-child-session", "service-child")
	serviceChildScope, _ := engine.ClientScopeFromContext(serviceChild.ctx)
	require.Empty(t, serviceChildScope.MacProvisioningAuthority())
	_, err = srv.macProvisioningClient(serviceChild.ctx, "/dagger.mac.Machines/Resolve")
	require.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)

	serviceNestedMetadata := engine.ClientMetadata{
		SessionID: main.record.daggerSession.sessionID, ClientID: "same-session-service", ClientSecretToken: "service-token",
	}
	serviceTransport, err := srv.RegisterNestedClientTransportForExec(serviceCtx, &serviceNestedMetadata, main.record.clientID, serviceNestedMetadata.ClientID, false)
	require.NoError(t, err)
	t.Cleanup(serviceTransport.Close)
	serviceNestedCtx := macProvisioningTestScope(t, sess, serviceNestedMetadata.ClientID)
	serviceNestedScope, _ := engine.ClientScopeFromContext(serviceNestedCtx)
	require.Empty(t, serviceNestedScope.MacProvisioningAuthority())
	_, err = srv.macProvisioningClient(serviceNestedCtx, "/dagger.mac.Machines/Resolve")
	require.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)

	// A request can carry different effective metadata, but it cannot select a
	// different execution scope, even when its metadata has real client IDs.
	assertMacProvisioningHost(t, srv, engine.ContextWithClientMetadata(child.ctx, &grandchild.metadata), "mac-host")
	_, err = srv.macProvisioningClient(engine.ContextWithClientMetadata(t.Context(), &child.metadata), "/dagger.mac.Machines/Resolve")
	require.ErrorContains(t, err, "requires a client scope")
	for _, replayEndpoint := range []http.Handler{srv, grandchildEndpoint} {
		response := macProvisioningTestInit(t, replayEndpoint, child.metadata)
		require.Contains(t, response.Body.String(), "session belongs to a different engine endpoint")
	}
	response := macProvisioningTestInit(t, endpoint, child.metadata)
	require.Equal(t, http.StatusNoContent, response.Code)

	// The existing local child attachable must never replace a disconnected parent.
	main.disconnect()
	main.record.daggerSession.endMainClientAttachables()
	require.Eventually(t, func() bool {
		_, active := main.record.daggerSession.attachables.Lookup(main.record.clientID)
		return !active
	}, 5*time.Second, 10*time.Millisecond)
	_, err = srv.macProvisioningClient(nestedScope, "/dagger.mac.Machines/Resolve")
	require.Error(t, err)
	for _, ctx := range []context.Context{child.ctx, grandchild.ctx} {
		scope, _ := engine.ClientScopeFromContext(ctx)
		err = scope.RecordMacProvisioningUse(ctx)
		require.Equal(t, codes.Unavailable, status.Code(err), "%v", err)
		_, err = srv.macProvisioningClient(ctx, "/dagger.mac.Machines/Resolve")
		require.Equal(t, codes.Unavailable, status.Code(err), "%v", err)
	}
	response = macProvisioningTestInit(t, endpoint, child.metadata)
	require.Equal(t, http.StatusNoContent, response.Code, "non-Mac requests are independent of Mac provider availability")

	closeEndpoint()
	response = macProvisioningTestInit(t, endpoint, child.metadata)
	require.Equal(t, http.StatusGone, response.Code)
}

type macProvisioningTestClient struct {
	ctx        context.Context
	metadata   engine.ClientMetadata
	record     *clientRecord
	disconnect func()
}

func connectMacProvisioningTestClient(t *testing.T, srv *Server, handler http.Handler, sessionID, host string) macProvisioningTestClient {
	t.Helper()
	httpServer := httptest.NewServer(handler)
	t.Cleanup(httpServer.Close)
	metadata := engine.ClientMetadata{
		SessionID: sessionID, ClientID: "cli", ClientVersion: engine.Version,
		ClientSecretToken: sessionID + "-token", DoNotTrack: true,
	}
	connectCtx, cancelConnect := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelConnect()
	conn, err := (&net.Dialer{}).DialContext(connectCtx, "tcp", httpServer.Listener.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	attachable, err := engineclient.ConnectSessionAttachables(connectCtx, conn, metadata.AppendToHTTPHeaders(http.Header{}), &macProvisioningTestProvider{host: host})
	require.NoError(t, err)
	sess, err := srv.sessionFromID(sessionID)
	require.NoError(t, err)
	attachContext, disconnect := context.WithCancel(t.Context())
	t.Cleanup(func() {
		disconnect()
		sess.endMainClientAttachables()
		require.Eventually(t, func() bool { return !sessionInRegistry(srv, sessionID) }, 5*time.Second, 10*time.Millisecond)
	})
	go attachable.Run(attachContext)
	_, err = sess.attachables.Wait(connectCtx, metadata.ClientID, false)
	require.NoError(t, err)
	record, err := srv.clientRecordFromIDs(sessionID, metadata.ClientID)
	require.NoError(t, err)
	return macProvisioningTestClient{
		ctx: macProvisioningTestScope(t, sess, metadata.ClientID), metadata: metadata,
		record: record, disconnect: disconnect,
	}
}

func macProvisioningTestScope(t *testing.T, sess *daggerSession, id string) context.Context {
	t.Helper()
	sess.clientMu.RLock()
	client := sess.clientRuntimes[id]
	sess.clientMu.RUnlock()
	require.NotNil(t, client)
	require.NoError(t, sealClientMetadataForTest(sess, client))
	scope, err := sess.acquireRootClientScope(client, engine.ClientLeaseRequest, "test Mac provisioning")
	require.NoError(t, err)
	t.Cleanup(scope.Lease().Release)
	ctx, err := engine.ContextWithClientScope(t.Context(), scope)
	require.NoError(t, err)
	return ctx
}

func macProvisioningTestInit(t *testing.T, handler http.Handler, metadata engine.ClientMetadata) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, engine.InitEndpoint, nil)
	req.Header = metadata.AppendToHTTPHeaders(req.Header)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	return response
}

func assertMacProvisioningHost(t *testing.T, srv *Server, ctx context.Context, host string) {
	t.Helper()
	client, err := srv.macProvisioningClient(ctx, "/dagger.mac.Machines/Resolve")
	require.NoError(t, err)
	env, err := client.Resolve(ctx, &mac.Requirements{})
	require.NoError(t, err)
	require.Equal(t, host, env.Id)
}

func assertNestedMacAncestor(t *testing.T, srv *Server, ctx context.Context, nested bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	client, err := srv.macProvisioningClient(ctx, "/dagger.mac.Machines/Lease")
	require.NoError(t, err)
	stream, err := client.Lease(ctx)
	require.NoError(t, err)
	require.NoError(t, stream.Send(&mac.LeaseRequest{}))
	_, err = stream.Recv()
	require.NoError(t, err)
	header, err := stream.Header()
	require.NoError(t, err)
	if nested {
		require.Equal(t, []string{"1"}, header.Get(mac.NestedMacAncestorHeader))
	} else {
		require.Empty(t, header.Get(mac.NestedMacAncestorHeader))
	}
}

type windowsRouteProbe struct {
	windowsvm.UnimplementedProviderServer
	host string
}

func (p *windowsRouteProbe) Execute(context.Context, *windowsvm.Plan) (*windowsvm.Result, error) {
	return &windowsvm.Result{Stdout: []byte(p.host)}, nil
}

type macProvisioningTestProvider struct {
	mac.UnimplementedMachinesServer
	mac.UnimplementedManagementServer
	host string
}

func (p *macProvisioningTestProvider) Register(srv *grpc.Server) {
	mac.RegisterMachinesServer(srv, p)
	mac.RegisterManagementServer(srv, p)
	windowsvm.RegisterProviderServer(srv, &windowsRouteProbe{host: p.host})
}

func (p *macProvisioningTestProvider) Resolve(context.Context, *mac.Requirements) (*mac.Environment, error) {
	return &mac.Environment{Id: p.host}, nil
}

func (p *macProvisioningTestProvider) Lease(stream mac.Machines_LeaseServer) error {
	if _, err := stream.Recv(); err != nil {
		return err
	}
	if ancestor := metadata.ValueFromIncomingContext(stream.Context(), mac.NestedMacAncestorHeader); len(ancestor) != 0 {
		if err := stream.SetHeader(metadata.Pairs(mac.NestedMacAncestorHeader, ancestor[0])); err != nil {
			return err
		}
	}
	return stream.Send(&mac.LeaseResponse{})
}

func (p *macProvisioningTestProvider) Capacity(context.Context, *mac.MachineCapacityRequest) (*mac.MachineCapacity, error) {
	return &mac.MachineCapacity{Host: p.host}, nil
}
