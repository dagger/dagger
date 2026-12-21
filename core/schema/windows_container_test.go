package schema

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"strings"
	"testing"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/engineutil"
	"github.com/dagger/dagger/engine/session/windowsvm"
	"github.com/dagger/dagger/engine/snapshots/testutil"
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

func (p testWindowsProvider) Run(s windowsvm.Provider_RunServer) error {
	f, err := s.Recv()
	if err != nil {
		return err
	}
	for {
		_, err = s.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	res, err := p.run(s.Context(), f.Plan)
	if err != nil {
		return err
	}
	if err = s.Send(&windowsvm.Output{Result: res}); err != nil {
		return err
	}
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	if err = w.WriteHeader(&tar.Header{Name: "proof.txt", Mode: 0644, Size: 2}); err != nil {
		return err
	}
	if _, err = w.Write([]byte("ok")); err != nil {
		return err
	}
	if err = w.Close(); err != nil {
		return err
	}
	return s.Send(&windowsvm.Output{Data: buf.Bytes()})
}

type windowsTestServer struct {
	*scratchTestServer
	provider windowsvm.ProviderClient
}

func (s *windowsTestServer) Engine(context.Context) (*engineutil.Client, error) {
	return &engineutil.Client{Opts: &engineutil.Opts{GetWindowsProvisioningClient: func(context.Context, bool) (windowsvm.ProviderClient, error) { return s.provider, nil }}}, nil
}
func windowsTestQuery(t *testing.T, provider windowsvm.ProviderServer) func(string) string {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	windowsvm.RegisterProviderServer(server, provider)
	go func() { _ = server.Serve(listener) }()
	conn, err := grpc.NewClient("passthrough:provider", grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close(); server.Stop(); listener.Close() })
	return windowsQuery(t, windowsvm.NewProviderClient(conn))
}
func windowsQuery(t *testing.T, provider windowsvm.ProviderClient) func(string) string {
	t.Helper()
	md := &engine.ClientMetadata{SessionID: "windows-session", ClientID: "host"}
	store := testutil.NewStore(t)
	srv := &windowsTestServer{scratchTestServer: &scratchTestServer{currentTypeDefsTestServer: &currentTypeDefsTestServer{mainClient: md, platform: core.Platform{OS: "linux", Architecture: "amd64"}}, manager: store.Manager}, provider: provider}
	cache, err := dagql.NewCache(t.Context(), "", store.Manager, nil)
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
	query := windowsQuery(t, windowsvm.NewProviderClient(conn))
	const probe = `withExec(args:["powershell.exe","-NoProfile","-Command","(Get-CimInstance Win32_OperatingSystem).LastBootUpTime.Ticks; whoami"],noCache:true){stdout}`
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

func TestWindowsResult(t *testing.T) {
	plans := make(chan *windowsvm.Plan, 5)
	query := windowsTestQuery(t, testWindowsProvider{run: func(_ context.Context, p *windowsvm.Plan) (*windowsvm.Result, error) {
		plans <- p
		return &windowsvm.Result{Stdout: []byte("ok")}, nil
	}})
	data := query(`{windows(windowsVersion:"10.0.20348"){withEnvVariable(name:"Test",value:"first"){withExec(args:["whoami"]){withEnvVariable(name:"TEST",value:"second"){withExec(args:["whoami"],timeoutSeconds:20){stdout file(path:"proof.txt"){contents} directory(path:"."){entries} sync{id}}}}}}}`)
	require.Contains(t, data, `"contents":"ok"`)
	require.Contains(t, data, `"entries":["proof.txt"]`)
	require.Len(t, plans, 1)
	p := <-plans
	require.Equal(t, "10.0.20348", p.WindowsVersion)
	require.Equal(t, map[string]string{"Test": "first"}, p.Commands[0].Env)
	require.Equal(t, map[string]string{"TEST": "second"}, p.Commands[1].Env)
	require.EqualValues(t, 20, p.Commands[1].TimeoutSeconds)
}

func TestWindowsWorkspaceLive(t *testing.T) {
	socket := os.Getenv("DAGGER_TEST_WINDOWS_SOCKET")
	if socket == "" {
		t.Skip("requires the Windows provider")
	}
	conn, err := grpc.NewClient("unix://"+socket, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer conn.Close()
	query := windowsQuery(t, windowsvm.NewProviderClient(conn))
	var src struct {
		Directory struct{ WithNewFile struct{ ID string } }
	}
	require.NoError(t, json.Unmarshal([]byte(query(`{directory{withNewFile(path:"input.txt",contents:"from Linux"){id}}}`)), &src))
	data := query(`{windows{withWorkdir(path:"src"){withDirectory(path:".",directory:"` + src.Directory.WithNewFile.ID + `"){withEnvVariable(name:"GUEST",value:"Windows"){withExec(args:["cmd.exe","/c","type input.txt > result.txt && echo %GUEST%>>result.txt"]){withExec(args:["cmd.exe","/c","type result.txt"]){stdout file(path:"result.txt"){contents} directory(path:"."){entries}}}}}}}}`)
	require.Contains(t, data, `"contents":"from LinuxWindows\r\n"`)
	require.Contains(t, data, `"stdout":"from LinuxWindows\r\n"`)
}

// Keep the common execution surface aligned when new Mac operations land.
func TestWindowsContainerOperations(t *testing.T) {
	ctx := t.Context()
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	defer cache.Close(context.Background())
	ctx = dagql.ContextWithCache(ctx, cache)
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{ClientID: "test", SessionID: "test"})
	srv := &currentTypeDefsTestServer{}
	base, err := NewCoreSchemaBase(ctx, srv)
	require.NoError(t, err)
	dag, err := base.Fork(ctx, core.NewRoot(srv), "v1.0.0")
	require.NoError(t, err)
	data, err := getSchemaJSON(nil, nil, "v1.0.0", dag)
	require.NoError(t, err)
	types := decodeSchemaResponse(t, data).Schema.Types
	mac, win := types.Get("MacContainer"), types.Get("WindowsContainer")
	require.NotNil(t, mac)
	require.NotNil(t, win)
	for _, field := range mac.Fields {
		if field.Name == "desktop" {
			continue
		} // Cua's desktop belongs to the administrator.
		target := schemaField(win, field.Name)
		require.NotNil(t, target, "missing WindowsContainer.%s", field.Name)
		if field.Name == "withExec" || field.Name == "withSystemExec" {
			// Dang binds positional arguments in schema order.
			require.NotEmpty(t, target.Args)
			require.Equal(t, "args", target.Args[0].Name)
		}
		for _, arg := range field.Args {
			name := arg.Name
			if name == "disableDaggerInDagger" {
				name = "experimentalPrivilegedNesting"
			} // Windows opts in.
			actual := schemaArgument(t, target, name)
			require.Equal(t, arg.TypeRef, actual.TypeRef, "%s.%s", field.Name, name)
		}
	}
}
