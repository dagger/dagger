package core

import (
	"context"
	"crypto/rand"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"dagger.io/dagger/core/registryauth"
	"dagger.io/dagger/core/socket"
	"dagger.io/dagger/engineconn/streams"
	"github.com/dagger/dagger/engine/session/mac"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func configuredProvider(ctx context.Context, t testing.TB, names ...string) (*dagger.Client, func(func(*grpc.Server))) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	config := filepath.Join(t.TempDir(), "config.toml")
	data := []byte("[providers]\n")
	for _, name := range names {
		data = fmt.Appendf(data, "%s = \"tcp://%s\"\n", name, ln.Addr())
	}
	require.NoError(t, os.WriteFile(config, data, 0600))
	srv := grpc.NewServer()
	t.Cleanup(srv.Stop)
	c := connect(ctx, t, dagger.WithEnvironmentVariable("DAGGER_CONFIG", config))
	return c, func(register func(*grpc.Server)) {
		register(srv)
		go func() { _ = srv.Serve(ln) }()
	}
}

func (ServiceSuite) TestDefaultMacProvider(ctx context.Context, t *testctx.T) {
	c, serve := configuredProvider(ctx, t, "mac")
	dag := core.NewQuery(c)
	studio := &testMacProvider{name: "studio"}
	serve(func(s *grpc.Server) { mac.RegisterMachinesServer(s, studio) })
	action := dag.Mac().WithExec([]string{"true"}, core.MacContainerWithExecOpts{DisableDaggerInDagger: true})
	_, err := action.ID(ctx)
	require.NoError(t, err)
	require.Zero(t, studio.resolves.Load())
	_, err = action.Stdout(ctx)
	require.ErrorContains(t, err, "studio denied the lease")
	require.Positive(t, studio.resolves.Load())

	// A nested CLI has no provider config of its own. Its unmodified query
	// follows the enclosing client's Mac provisioning route.
	before := studio.resolves.Load()
	nested := daggerCliBase(t, c).WithNewFile("/query.graphql", `{mac {withExec(args:["true"],disableDaggerInDagger:true) {stdout}}}`).
		WithExec([]string{"dagger", "-m", "core", "api", "query", "--doc=/query.graphql"}, core.ContainerWithExecOpts{Expect: core.ReturnTypeFailure})
	stderr, err := nested.Stderr(ctx)
	require.NoError(t, err)
	require.Contains(t, stderr, "studio denied the lease")
	require.Greater(t, studio.resolves.Load(), before)
}

func (GitSuite) TestDefaultGitAuthProvider(ctx context.Context, t *testctx.T) {
	c, serve := configuredProvider(ctx, t, "git-auth")
	dag := core.NewQuery(c)
	daemon, remote := gitServiceHTTPWithBranch(ctx, t, c, "", dag.Directory().WithNewFile("README.md", "private"), "main", "app", dag.SetSecret("target", "foobar"))
	serve(func(s *grpc.Server) { streams.RegisterGitHTTPAuthServer(s, gitCredentialService{remote: remote}) })
	content, err := dag.Git(remote, core.GitOpts{ExperimentalServiceHost: daemon}).Branch("main").Tree().File("README.md").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "private", content)
}

type defaultRegistryServer struct {
	streams.UnimplementedContainerRegistryAuthServer
	privateCalls *atomic.Int32
}

func (s defaultRegistryServer) GetRegistryCredential(_ context.Context, r *streams.RegistryCredentialRequest) (*streams.RegistryCredential, error) {
	if r.Host == privateRegistryHost && s.privateCalls != nil {
		s.privateCalls.Add(1)
	}
	if r.Host != countingRegistryHost+":5000" || r.Repository != "dagger/manifest-cache" || r.Push {
		return nil, status.Error(codes.PermissionDenied, "unexpected repository or operation")
	}
	return &streams.RegistryCredential{Username: "test", Password: "secret"}, nil
}

func (ContainerSuite) TestDefaultRegistryAuthProvider(ctx context.Context, t *testctx.T) {
	c, serve := configuredProvider(ctx, t, "registry-auth")
	serve(func(s *grpc.Server) { streams.RegisterContainerRegistryAuthServer(s, defaultRegistryServer{}) })
	// Other tests push to the same tag. Give this in-memory registry its
	// own service identity and keep it alive across the push and pull.
	marker := rand.Text()
	registry, err := countingOCIRegistryContainer(c).
		WithEnvVariable("REGISTRY_INSTANCE", marker).
		WithEnvVariable("LAYER_PASSWORD", "secret").
		AsService().Start(ctx)
	require.NoError(t, err)
	pushCountingOCIRegistryImage(ctx, t, c, registry, marker)
	image := core.NewQuery(c).Container().From(countingRegistryRef, core.ContainerFromOpts{RegistryService: registry, Protocol: core.RegistryProtocolHttp})
	data, err := image.File("/marker.txt").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, marker, data)
}

// The configured provider denies this registry. Only the credentials supplied
// by the pipeline can authorize its push and pull.
func (ContainerSuite) TestDefaultRegistryAuthPrecedence(ctx context.Context, t *testctx.T) {
	c, serve := configuredProvider(ctx, t, "registry-auth")
	var calls atomic.Int32
	serve(func(s *grpc.Server) {
		streams.RegisterContainerRegistryAuthServer(s, defaultRegistryServer{privateCalls: &calls})
	})
	dag := core.NewQuery(c)
	ref := privateRegistryRef("registry-auth-precedence")
	image := dag.Container().From(alpineImage).WithNewFile("/marker", ref).
		WithRegistryAuth(privateRegistryHost, "john", dag.SetSecret("password", "xFlejaPdjrt25Dvr"))
	_, err := image.Publish(ctx, ref)
	require.NoError(t, err)
	data, err := dag.Container().From(ref).File("/marker").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, ref, data)
	require.Zero(t, calls.Load())

	// An explicit provider is exclusive even with valid session credentials.
	listener, err := dag.SocketListener(ctx)
	require.NoError(t, err)
	var explicit atomic.Bool
	server, err := registryauth.Serve(ctx, listener, func(context.Context, string, string, bool) (string, string, error) {
		explicit.Store(true)
		return "", "", status.Error(codes.PermissionDenied, "denied")
	}, registryauth.WithClient(c))
	require.NoError(t, err)
	defer server.Close()
	_, err = image.Publish(ctx, privateRegistryRef("registry-auth-exclusive"), core.ContainerPublishOpts{
		RegistryAuthProvider: dag.ContainerRegistryAuthProvider(listener.Socket()),
	})
	require.Error(t, err)
	require.True(t, explicit.Load())
	require.Zero(t, calls.Load())
}

// The two empty machine inventories have different paths. A failed Resolve
// identifies the host that received the call without needing a macOS VM.
func (ServiceSuite) TestSharedMacProvider(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	client := engineClientContainer(ctx, t, c, devEngineContainerAsService(devEngineContainer(c))).
		WithNewFile("/studio.toml", "").WithNewFile("/ci.toml", "").
		WithNewFile("/mac.graphql", `{mac {withExec(args:["true"],disableDaggerInDagger:true) {stdout}}}`)
	client = withTestPeer(t, client, "studio")
	client = withTestPeer(t, client, "ci")
	out, err := client.WithExec([]string{"sh", "-ec", `
export NO_COLOR=1
export XDG_STATE_HOME=/ci DAGGER_CONFIG=/ci.toml
XDG_STATE_HOME=/studio DAGGER_CONFIG=/studio.toml dagger --progress plain -m core share host-providers --only-endpoint mac --allow "peer://$ci" >/tmp/share 2>&1 &
publisher=$!
trap 'cat /tmp/share /tmp/mac 2>/dev/null || true; kill $publisher 2>/dev/null || true' EXIT
for i in $(seq 1 45); do
  kill -0 $publisher
  grep -q 'Sharing host-providers' /tmp/share && break
  sleep 1
done
grep -q "Sharing host-providers (mac) with peer://$ci" /tmp/share
grep -F "dagger --mac-provider $studio::host-providers check" /tmp/share
if timeout 30 dagger --progress plain --mac-provider "$studio::host-providers" -m core api query --doc=/mac.graphql >/tmp/mac 2>&1; then exit 1; fi
grep -F 'no matching [[machines]] in /studio.toml' /tmp/mac
kill -TERM $publisher
wait $publisher || true
echo 'reached studio'
`}, core.ContainerWithExecOpts{DisableDaggerInDagger: true}).CombinedOutput(ctx)
	require.NoError(t, err, out)
	require.Contains(t, out, "reached studio")
}

type testSecretProvider struct {
	streams.UnimplementedSecretProviderServer
}

func (testSecretProvider) GetSecret(_ context.Context, req *streams.SecretRequest) (*streams.SecretValue, error) {
	if req.GetUri() != "test://token" {
		return nil, status.Error(codes.PermissionDenied, "private provider diagnostic")
	}
	return &streams.SecretValue{Data: []byte("explicit value")}, nil
}

func (ServiceSuite) TestSecretProvider(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	dag := core.NewQuery(c)
	target, err := dag.SocketListener(ctx)
	require.NoError(t, err)
	ln, err := socket.Listen(ctx, target, socket.WithClient(c))
	require.NoError(t, err)
	defer ln.Close()
	srv := grpc.NewServer()
	streams.RegisterSecretProviderServer(srv, testSecretProvider{})
	go func() { _ = srv.Serve(ln) }()
	defer srv.Stop()
	provider := dag.SecretProvider(target.Socket())
	opts := core.SecretOpts{Provider: provider}
	value, err := dag.Secret("test://token", opts).Plaintext(ctx)
	require.NoError(t, err)
	require.Equal(t, "explicit value", value)
	_, err = dag.Secret("env://PATH", opts).Plaintext(ctx)
	require.ErrorContains(t, err, "secret provider lookup failed")
	require.NotContains(t, err.Error(), "private provider diagnostic")
	_, err = provider.Socket().ID(ctx)
	require.Error(t, err)
}

func (ServiceSuite) TestSharedSecretProvider(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	client := engineClientContainer(ctx, t, c, devEngineContainerAsService(devEngineContainer(c))).
		WithNewFile("/usr/local/bin/op", "#!/bin/sh\nprintf 'token-from-%s' \"$ROLE\"\n", core.ContainerWithNewFileOpts{Permissions: 0755}).
		WithNewFile("/ok.graphql", `{remote:secret(uri:"op://team/ci/token"){plaintext} local:secret(uri:"env://ROLE"){plaintext}}`).
		WithNewFile("/denied.graphql", `{secret(uri:"op://team/other/token"){plaintext}}`)
	client = withTestPeer(t, client, "vault")
	client = withTestPeer(t, client, "ci")
	out, err := client.WithExec([]string{"sh", "-ec", `
export NO_COLOR=1 XDG_STATE_HOME=/ci ROLE=ci
XDG_STATE_HOME=/vault ROLE=bastion dagger --progress plain -m core share host-providers --as vault --only-endpoint secrets --allow-secret op://team/ci/token --allow "peer://$ci" --allow gitlab://gitlab.com/acme/app@main >/tmp/share 2>&1 &
publisher=$!
trap 'cat /tmp/share /tmp/ok /tmp/denied 2>/dev/null || true; kill $publisher 2>/dev/null || true' EXIT
for i in $(seq 1 45); do
  kill -0 $publisher
  grep -q 'Sharing vault' /tmp/share && break
  sleep 1
done
grep -F -- "--secret-provider op=$vault::vault" /tmp/share
timeout 30 dagger --progress plain --secret-provider "op=$vault::vault" -m core api query --doc=/ok.graphql >/tmp/ok 2>&1
grep -q 'token-from-bastion' /tmp/ok
grep -q '"ci"' /tmp/ok
if timeout 30 dagger --progress plain --secret-provider "op=$vault::vault" -m core api query --doc=/denied.graphql >/tmp/denied 2>&1; then exit 1; fi
grep -q 'secret provider lookup failed' /tmp/denied
echo 'access verified'
`}, core.ContainerWithExecOpts{DisableDaggerInDagger: true}).CombinedOutput(ctx)
	require.NoError(t, err, out)
	require.Contains(t, out, "access verified")
}
