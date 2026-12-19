package schema

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"strings"
	"testing"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	engineclient "github.com/dagger/dagger/engine/client"
	"github.com/dagger/dagger/engine/session/sockets"
	"github.com/dagger/dagger/engine/session/windowsvm"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

type testWindowsProvider struct {
	windowsvm.UnimplementedProviderServer
	run func(context.Context, *windowsvm.Plan) (*windowsvm.Result, error)
}

func (p testWindowsProvider) Execute(ctx context.Context, plan *windowsvm.Plan) (*windowsvm.Result, error) {
	return p.run(ctx, plan)
}

func windowsTestQuery(t *testing.T, provider windowsvm.ProviderServer) func(string) string {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	providers := sockets.HostProviders{sockets.DefaultProviderURL(sockets.Windows): func(s *grpc.Server) { windowsvm.RegisterProviderServer(s, provider) }}
	engineclient.SocketProvider{EnableHostNetworkAccess: true, Providers: providers}.Register(server)
	go func() { _ = server.Serve(listener) }()
	conn, err := grpc.NewClient("passthrough:provider", grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close(); server.Stop(); listener.Close() })
	md := &engine.ClientMetadata{SessionID: "windows-session", ClientID: "host"}
	srv := &inertSecretServer{currentTypeDefsTestServer: &currentTypeDefsTestServer{mainClient: md}, conns: map[string]*grpc.ClientConn{"host": conn}}
	cache, err := dagql.NewCache(t.Context(), "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.Close(context.Background())) })
	root := core.NewRoot(srv)
	var newLease func(engine.ClientLeaseKind, string) *engine.ClientLifecycleLease
	newLease = func(kind engine.ClientLeaseKind, owner string) *engine.ClientLifecycleLease {
		return engine.NewClientLifecycleLease(kind, owner, nil, func(k engine.ClientLeaseKind, id string) (*engine.ClientLifecycleLease, error) {
			return newLease(k, id), nil
		})
	}
	lease := newLease(engine.ClientLeaseRequest, md.ClientID)
	t.Cleanup(lease.Release)
	scope, err := engine.NewClientScope(md, lease)
	require.NoError(t, err)
	ctx, err := engine.ContextWithClientScope(t.Context(), scope)
	require.NoError(t, err)
	ctx = core.ContextWithQuery(dagql.ContextWithCache(ctx, cache), root)
	base, err := NewCoreSchemaBase(ctx, srv)
	require.NoError(t, err)
	srv.dag, err = base.Fork(ctx, root, "v1.0.0")
	require.NoError(t, err)
	return func(query string) string {
		t.Helper()
		data, err := srv.dag.Query(ctx, query, nil)
		require.NoError(t, err)
		encoded, err := json.Marshal(data)
		require.NoError(t, err)
		return string(encoded)
	}
}

func TestWindowsContainerPlacement(t *testing.T) {
	plans := make(chan *windowsvm.Plan, 4)
	query := windowsTestQuery(t, testWindowsProvider{run: func(_ context.Context, p *windowsvm.Plan) (*windowsvm.Result, error) {
		plans <- p
		return &windowsvm.Result{Stdout: []byte("ok")}, nil
	}})
	query(`{windows(exclusive:true){withExec(args:["whoami"]){id}}}`)
	require.Empty(t, plans)
	for _, tc := range []struct {
		q         string
		exclusive bool
		system    []bool
	}{
		{`windows`, false, []bool{false}},
		{`windows(exclusive:true)`, true, []bool{false}},
		{`windows`, true, []bool{false, true, false}},
	} {
		q := tc.q
		for _, admin := range tc.system {
			f := "withExec"
			if admin {
				f = "withSystemExec"
			}
			q += "{" + f + `(args:["whoami"])`
		}
		require.Contains(t, query("{"+q+"{stdout}"+strings.Repeat("}", len(tc.system)+1)), `"stdout":"ok"`)
		require.Len(t, plans, 1)
		plan := <-plans
		require.Equal(t, tc.exclusive, plan.Exclusive)
		require.Len(t, plan.Commands, len(tc.system))
		for i, admin := range tc.system {
			require.Equal(t, admin, plan.Commands[i].System)
		}
	}
}

func TestWindowsContainerLive(t *testing.T) {
	path := os.Getenv("DAGGER_TEST_WINDOWS_SOCKET")
	if path == "" {
		t.Skip("requires a disposable Windows provider with system execution enabled")
	}
	conn, err := grpc.NewClient("unix://"+path, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer conn.Close()
	query := windowsTestQuery(t, testWindowsProvider{run: func(ctx context.Context, p *windowsvm.Plan) (*windowsvm.Result, error) {
		return windowsvm.NewProviderClient(conn).Execute(ctx, p)
	}})
	const probe = `withExec(args:["powershell.exe","-NoProfile","-Command","(Get-CimInstance Win32_OperatingSystem).LastBootUpTime.Ticks; whoami"]){stdout}`
	run := func(selector string) []string {
		t.Helper()
		var data struct {
			Windows struct{ WithExec struct{ Stdout string } }
		}
		require.NoError(t, json.Unmarshal([]byte(query("{"+selector+"{"+probe+"}}")), &data))
		fields := strings.Fields(data.Windows.WithExec.Stdout)
		require.Len(t, fields, 2)
		t.Log(selector, fields)
		return fields
	}
	shared := run("windows")
	private := run("windows(exclusive:true)")
	again := run("windows")
	require.NotEqual(t, shared[0], private[0])
	require.Equal(t, shared[0], again[0])
	require.NotEqual(t, shared[1], again[1])
	result := query(`{windows{withSystemExec(args:["cmd.exe","/c","echo OK>proof.txt"]){withExec(args:["cmd.exe","/c","type proof.txt && whoami"]){stdout}}}}`)
	require.Contains(t, result, "OK")
	require.Contains(t, result, `\\dg`)
}
