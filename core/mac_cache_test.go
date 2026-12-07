package core

import (
	"context"
	"net"
	"sync/atomic"
	"testing"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/engineutil"
	"github.com/dagger/dagger/engine/session/mac"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

func TestMacObservedInputsCheckCurrentProvider(t *testing.T) {
	first := &macCacheTestProvider{revision: "one"}
	second := &macCacheTestProvider{revision: "two"}
	firstContext, call := macCacheTestContext(t, first)
	secondContext, _ := macCacheTestContext(t, second)
	legacyContext, _ := macCacheTestContext(t, &mac.UnimplementedMachinesServer{})

	stable := &mac.Requirements{Flavor: "stable"}
	mutable := &mac.Requirements{Flavor: "mutable"}
	stableSelector, err := macBaseCacheSelector(stable)
	require.NoError(t, err)
	otherSelector, err := macBaseCacheSelector(&mac.Requirements{Flavor: "other-stable"})
	require.NoError(t, err)
	mutableSelector, err := macBaseCacheSelector(mutable)
	require.NoError(t, err)
	selectors := []string{
		mutableSelector, stableSelector, macCacheSelectorPrefix + "{", otherSelector, privateMacCacheSelector,
		`mac:base:{"flavor":"stable"}`, `mac:state:{"Requirements":{"privateMachine":true},"Environment":"stable-one"}`,
	}

	identities, err := ResolveObservedMacInputs(firstContext, selectors)
	require.NoError(t, err)
	require.Equal(t, []string{"", "stable-one", "", "other-stable-one", "", "", ""}, identities)
	identities, err = ResolveObservedMacInputs(secondContext, selectors)
	require.NoError(t, err)
	require.Equal(t, []string{"", "stable-two", "", "other-stable-two", "", "", ""}, identities)
	identities, err = ResolveObservedMacInputs(legacyContext, selectors)
	require.NoError(t, err)
	require.Equal(t, make([]string, len(selectors)), identities)
	identities, err = ResolveObservedMacInputs(t.Context(), selectors)
	require.NoError(t, err)
	require.Equal(t, make([]string, len(selectors)), identities)

	before := first.cacheCalls.Load()
	require.NoError(t, ObserveMacBase(firstContext, stable))
	require.NoError(t, observeResolvedMacBase(firstContext, &Mac{Requirements: *stable}, resolvedMacState{
		environment: &mac.Environment{Id: "old-base", Revision: "old"},
	}))
	require.NoError(t, ObservePrivateMac(firstContext))
	require.Equal(t, []dagql.ObservedInput{
		{Selector: stableSelector, Identity: "stable-one"},
		{Selector: stableSelector},
		{Selector: privateMacCacheSelector},
	}, call.macObservations.snapshot())
	require.Equal(t, before+1, first.cacheCalls.Load())
	identities, err = ResolveObservedMacInputs(firstContext, []string{stableSelector})
	require.NoError(t, err)
	require.Equal(t, []string{"stable-one"}, identities)
	require.Equal(t, before+2, first.cacheCalls.Load())
	require.Zero(t, first.resolveCalls.Load())
	require.Zero(t, second.resolveCalls.Load())
}

func TestMacPrivateCacheRequiresProviderCapability(t *testing.T) {
	request := &mac.Requirements{Flavor: "stable", PrivateMachine: true}
	selector, err := macBaseCacheSelector(request)
	require.NoError(t, err)

	for _, tc := range []struct {
		name       string
		capability bool
		identity   string
	}{
		{name: "legacy provider"},
		{name: "private provider", capability: true, identity: "stable-pinned"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, _ := macCacheTestContext(t, &macCacheTestProvider{revision: "pinned", privateMachine: tc.capability})
			identities, err := ResolveObservedMacInputs(ctx, []string{selector})
			require.NoError(t, err)
			require.Equal(t, []string{tc.identity}, identities)
		})
	}
}

type macCacheTestProvider struct {
	mac.UnimplementedMachinesServer
	resolveCalls   atomic.Int32
	cacheCalls     atomic.Int32
	pinCalls       atomic.Int32
	scope          string
	root           bool
	states         map[string]bool
	revision       string
	privateMachine bool
}

func (p *macCacheTestProvider) Resolve(context.Context, *mac.Requirements) (*mac.Environment, error) {
	p.resolveCalls.Add(1)
	return nil, status.Error(codes.Unimplemented, "normal resolution is not part of the cache test")
}

func (p *macCacheTestProvider) ResolveCache(_ context.Context, req *mac.Requirements) (*mac.Environment, error) {
	p.cacheCalls.Add(1)
	switch req.GetFlavor() {
	case "stable", "other-stable":
		return &mac.Environment{Id: req.GetFlavor() + "-" + p.revision, Revision: p.revision, PrivateMachine: p.privateMachine, ActionStateScope: p.scope, RootAllowed: p.root, CaptureMachine: p.scope != ""}, nil
	case "mutable":
		return &mac.Environment{Id: "base-mutable"}, nil
	default:
		return nil, status.Error(codes.NotFound, "no matching Mac")
	}
}

func (p *macCacheTestProvider) PinActionState(_ context.Context, req *mac.ActionStatePinRequest) (*mac.ActionStatePinResponse, error) {
	p.pinCalls.Add(1)
	if req.GetRoot() && !p.root {
		return nil, status.Error(codes.PermissionDenied, "root disabled")
	}
	if req.GetState() != "" && !p.states[req.GetState()] {
		return nil, status.Error(codes.NotFound, "checkpoint removed")
	}
	return &mac.ActionStatePinResponse{}, nil
}

type macCacheTestCaller struct {
	pinProof   bool
	conn       *grpc.ClientConn
	cacheProof bool
}

func (c macCacheTestCaller) Conn() *grpc.ClientConn { return c.conn }
func (c macCacheTestCaller) Supports(method string) bool {
	return method == "/dagger.mac.Machines/Resolve" || method == "/dagger.mac.Machines/ResolveCache" && c.cacheProof || method == "/dagger.mac.Machines/PinActionState" && c.pinProof
}

type macCacheTestServer struct {
	mockServer
	client *engineutil.Client
}

func (s *macCacheTestServer) Engine(context.Context) (*engineutil.Client, error) {
	return s.client, nil
}

func macCacheTestContext(t *testing.T, provider mac.MachinesServer) (context.Context, *FunctionCall) {
	t.Helper()
	listener := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer()
	mac.RegisterMachinesServer(server, provider)
	go server.Serve(listener)
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient("passthrough:mac-test",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	call := &FunctionCall{macObservations: &functionCallMacObservations{}}
	p, cacheProof := provider.(*macCacheTestProvider)
	root := NewRoot(&macCacheTestServer{
		mockServer: mockServer{functionCall: call},
		client: &engineutil.Client{Opts: &engineutil.Opts{
			GetMacProvisioningClient: func(_ context.Context, method string) (mac.Client, error) {
				caller := macCacheTestCaller{conn: conn, cacheProof: cacheProof, pinProof: cacheProof && p.scope != ""}
				if !caller.Supports(method) {
					return nil, status.Error(codes.Unimplemented, "unsupported Mac provisioning method")
				}
				return mac.NewTracingMachinesClient(caller.Conn(), false), nil
			},
		}},
	})
	ctx := engine.ContextWithClientMetadata(t.Context(), &engine.ClientMetadata{SessionID: "test", ClientID: "module"})
	return ContextWithQuery(ctx, root), call
}

func TestMacCheckpointObservation(t *testing.T) {
	req := &mac.Requirements{Flavor: "stable", PrivateMachine: true}
	env := &mac.Environment{Id: "stable-image", Revision: "image", PrivateMachine: true, ActionStateScope: "host-one", RootAllowed: true}
	state, err := macStateObservation(req, env, "checkout", true)
	require.NoError(t, err)
	require.Equal(t, "host-one", state.Identity)
	for _, tc := range []struct {
		name, scope, identity string
		root, exists          bool
		pins                  int32
	}{
		{"original host", "host-one", "host-one", true, true, 1},
		{"another store", "host-two", "host-two", true, true, 1},
		{"deleted snapshot", "host-one", "", true, false, 1},
		{"root permission revoked", "host-one", "", false, true, 0},
		{"older provider", "", "", true, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &macCacheTestProvider{revision: "image", privateMachine: true, scope: tc.scope, root: tc.root, states: map[string]bool{"checkout": tc.exists}}
			ctx, call := macCacheTestContext(t, p)
			identities, err := ResolveObservedMacInputs(ctx, []string{state.Selector})
			require.NoError(t, err)
			require.Equal(t, []string{tc.identity}, identities)
			require.Equal(t, tc.pins, p.pinCalls.Load())
			require.NoError(t, ObserveMacStatePolicy(ctx, req, true))
			recorded := call.macObservations.snapshot()
			require.Len(t, recorded, 1)
			if tc.scope == "" || !tc.root {
				require.Empty(t, recorded[0].Identity)
			} else {
				require.Equal(t, tc.scope, recorded[0].Identity)
				require.NotEqual(t, state.Selector, recorded[0].Selector)
			}
			require.Zero(t, p.resolveCalls.Load())
		})
	}
}
