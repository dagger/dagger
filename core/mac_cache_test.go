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
	selectors := []string{mutableSelector, stableSelector, macCacheSelectorPrefix + "{", otherSelector, privateMacCacheSelector}

	identities, err := ResolveObservedMacInputs(firstContext, selectors)
	require.NoError(t, err)
	require.Equal(t, []string{"", "stable-one", "", "other-stable-one", ""}, identities)
	identities, err = ResolveObservedMacInputs(secondContext, selectors)
	require.NoError(t, err)
	require.Equal(t, []string{"", "stable-two", "", "other-stable-two", ""}, identities)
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
		return &mac.Environment{Id: req.GetFlavor() + "-" + p.revision, Revision: p.revision, PrivateMachine: p.privateMachine}, nil
	case "mutable":
		return &mac.Environment{Id: "base-mutable"}, nil
	default:
		return nil, status.Error(codes.NotFound, "no matching Mac")
	}
}

type macCacheTestCaller struct {
	conn       *grpc.ClientConn
	cacheProof bool
}

func (c macCacheTestCaller) Conn() *grpc.ClientConn { return c.conn }
func (c macCacheTestCaller) Supports(method string) bool {
	return method == "/dagger.mac.Machines/Resolve" || method == "/dagger.mac.Machines/ResolveCache" && c.cacheProof
}

type macCacheTestServer struct {
	mockServer
	client *engineutil.Client
}

func (s *macCacheTestServer) Engine(context.Context) (*engineutil.Client, error) {
	return s.client, nil
}

func (s *macCacheTestServer) NonModuleParentClientMetadata(context.Context) (*engine.ClientMetadata, error) {
	return &engine.ClientMetadata{ClientID: "mac-provider"}, nil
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
	_, cacheProof := provider.(*macCacheTestProvider)
	root := NewRoot(&macCacheTestServer{
		mockServer: mockServer{functionCall: call},
		client: &engineutil.Client{Opts: &engineutil.Opts{
			GetHostServiceCaller: func(_ context.Context, id string) (engineutil.SessionCaller, error) {
				if id != "mac-provider" {
					return nil, status.Error(codes.PermissionDenied, "wrong Mac provider")
				}
				return macCacheTestCaller{conn: conn, cacheProof: cacheProof}, nil
			},
		}},
	})
	ctx := engine.ContextWithClientMetadata(t.Context(), &engine.ClientMetadata{SessionID: "test", ClientID: "module"})
	return ContextWithQuery(ctx, root), call
}
