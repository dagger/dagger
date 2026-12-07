package schema

import (
	"context"
	"encoding/json"
	"net"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/session/mac"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

func TestHostMachineCurrentClient(t *testing.T) {
	a := &machineManagementTestProvider{host: "host-a", stops: make(chan mac.StopMachineRequest, 1)}
	b := &machineManagementTestProvider{host: "host-b", stops: make(chan mac.StopMachineRequest, 1)}
	srv := &machineManagementTestServer{
		currentTypeDefsTestServer: &currentTypeDefsTestServer{},
		connections: map[string]*grpc.ClientConn{
			"a": newMachineManagementTestConn(t, a),
			"b": newMachineManagementTestConn(t, b),
		},
	}
	cache, err := dagql.NewCache(t.Context(), "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.Close(context.Background())) })
	root := core.NewRoot(srv)
	var newLease func(engine.ClientLeaseKind, string) *engine.ClientLifecycleLease
	newLease = func(kind engine.ClientLeaseKind, owner string) *engine.ClientLifecycleLease {
		return engine.NewClientLifecycleLease(kind, owner, nil, func(kind engine.ClientLeaseKind, owner string) (*engine.ClientLifecycleLease, error) {
			return newLease(kind, owner), nil
		})
	}
	caller := func(id string) context.Context {
		metadata := &engine.ClientMetadata{SessionID: "machine-session", ClientID: id}
		lease := newLease(engine.ClientLeaseRequest, id)
		t.Cleanup(lease.Release)
		scope, err := engine.NewClientScope(metadata, lease)
		require.NoError(t, err)
		ctx, err := engine.ContextWithClientScope(t.Context(), scope)
		require.NoError(t, err)
		return core.ContextWithQuery(dagql.ContextWithCache(ctx, cache), root)
	}
	ctxA := caller("a")
	ctxB := caller("b")
	ctxB = engine.ContextWithClientMetadata(ctxB, &engine.ClientMetadata{SessionID: "machine-session", ClientID: "a"})
	ctxInert := caller("inert")
	base, err := NewCoreSchemaBase(ctxA, srv)
	require.NoError(t, err)
	dag, err := base.Fork(ctxA, root, "v1.0.0")
	require.NoError(t, err)
	srv.dag = dag

	query := func(ctx context.Context, selection, expected string) {
		t.Helper()
		result, err := dag.Query(ctx, selection, nil)
		require.NoError(t, err)
		encoded, err := json.Marshal(result)
		require.NoError(t, err)
		require.JSONEq(t, expected, string(encoded))
	}
	const inventory = `{host {machineInventory {machines {host name provider state mode activeOperations idleUntil traceIDs} warnings}}}`
	query(ctxA, inventory, `{"host":{"machineInventory":{"machines":[{"host":"host-a","name":"guest","provider":"cua","state":"1","mode":"shared","activeOperations":0,"idleUntil":null,"traceIDs":[]}],"warnings":["sample warning"]}}}`)
	query(ctxB, inventory, `{"host":{"machineInventory":{"machines":[{"host":"host-b","name":"guest","provider":"cua","state":"1","mode":"shared","activeOperations":0,"idleUntil":null,"traceIDs":[]}],"warnings":["sample warning"]}}}`)
	query(ctxA, inventory, `{"host":{"machineInventory":{"machines":[{"host":"host-a","name":"guest","provider":"cua","state":"2","mode":"shared","activeOperations":0,"idleUntil":null,"traceIDs":[]}],"warnings":["sample warning"]}}}`)
	_, err = dag.Query(ctxInert, inventory, nil)
	require.ErrorContains(t, err, "machine management attachable is unavailable")
	query(ctxB, `{host {machineCapacity {host limit observedRunning waiting warnings}}}`, `{"host":{"machineCapacity":{"host":"host-b","limit":2,"observedRunning":null,"waiting":0,"warnings":[]}}}`)
	query(ctxB, `{host {machine(name:"guest") {host state}}}`, `{"host":{"machine":{"host":"host-b","state":"2"}}}`)

	ids, err := dag.Query(ctxA, `{host {machineInventory {id machines {id}} machineCapacity {id}}}`, nil)
	require.NoError(t, err)
	encoded, err := json.Marshal(ids)
	require.NoError(t, err)
	type idResult struct{ ID string }
	var snapshots struct {
		Host struct {
			MachineInventory struct {
				ID       string
				Machines []idResult
			}
			MachineCapacity idResult
		}
	}
	require.NoError(t, json.Unmarshal(encoded, &snapshots))
	require.Len(t, snapshots.Host.MachineInventory.Machines, 1)
	for _, encoded := range []string{
		snapshots.Host.MachineInventory.ID,
		snapshots.Host.MachineInventory.Machines[0].ID,
		snapshots.Host.MachineCapacity.ID,
	} {
		var id call.ID
		require.NoError(t, id.Decode(encoded))
		loaded, err := dag.Load(ctxA, &id)
		require.NoError(t, err)
		recipeID, err := loaded.RecipeID(ctxA)
		require.NoError(t, err)
		for _, otherID := range []*call.ID{&id, recipeID} {
			_, err = dag.Load(ctxB, otherID)
			require.Equal(t, codes.PermissionDenied, status.Code(err), "%v", err)
		}
	}

	_, err = dag.Query(ctxInert, `{host {stopMachine(name:"guest", force:true)}}`, nil)
	require.ErrorContains(t, err, "machine management attachable is unavailable")
	query(ctxB, `{host {stopMachine(name:"guest", force:true)}}`, `{"host":{"stopMachine":null}}`)
	select {
	case request := <-b.stops:
		require.Equal(t, "guest", request.Name)
		require.True(t, request.Force)
	default:
		t.Fatal("stop did not reach the calling client's machine provider")
	}
	require.Empty(t, a.stops)
	query(ctxB, `{host {stopMachine(name:"guest")}}`, `{"host":{"stopMachine":null}}`)
	require.False(t, (<-b.stops).Force)
	require.Nil(t, dag.Schema().Types["HostMachine"].Fields.ForName("stop"))
}

type machineManagementTestServer struct {
	*currentTypeDefsTestServer
	connections map[string]*grpc.ClientConn
}

func (s *machineManagementTestServer) SpecificClientAttachableConn(_ context.Context, id string, opts core.SpecificClientAttachableConnOpts) (*grpc.ClientConn, bool, error) {
	if conn := s.connections[id]; opts.CurrentClientOnly && conn != nil {
		return conn, true, nil
	}
	return nil, false, status.Error(codes.PermissionDenied, "machine management attachable is unavailable")
}

type machineManagementTestProvider struct {
	host      string
	inventory atomic.Int32
	stops     chan mac.StopMachineRequest
}

func (p *machineManagementTestProvider) Inventory(context.Context, *mac.MachineInventoryRequest) (*mac.MachineInventoryResponse, error) {
	return &mac.MachineInventoryResponse{
		Machines: []*mac.MachineInfo{{
			Host:     p.host,
			Provider: "cua",
			Name:     "guest",
			State:    strconv.Itoa(int(p.inventory.Add(1))),
			Mode:     "shared",
		}},
		Warnings: []string{"sample warning"},
	}, nil
}

func (p *machineManagementTestProvider) Capacity(context.Context, *mac.MachineCapacityRequest) (*mac.MachineCapacity, error) {
	return &mac.MachineCapacity{Host: p.host, Limit: 2, ObservedRunning: -1}, nil
}

func (p *machineManagementTestProvider) StopMachine(_ context.Context, request *mac.StopMachineRequest) (*mac.StopMachineResponse, error) {
	p.stops <- *request
	return &mac.StopMachineResponse{}, nil
}

func newMachineManagementTestConn(t *testing.T, provider *machineManagementTestProvider) *grpc.ClientConn {
	t.Helper()
	listener := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer()
	mac.RegisterManagementServer(server, provider)
	go func() { _ = server.Serve(listener) }()
	conn, err := grpc.NewClient("passthrough:machine-management",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = conn.Close()
		server.Stop()
		_ = listener.Close()
	})
	return conn
}
