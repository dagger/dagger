package client

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"dagger.io/dagger/engineconn/streams"
	"github.com/dagger/dagger/engine/session/git"
	"github.com/dagger/dagger/engine/session/sockets"
	"github.com/dagger/dagger/internal/buildkit/session/auth"
	"github.com/dagger/dagger/internal/buildkit/session/sshforward"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

type testGitSource struct{ git.UnimplementedGitServer }

func (*testGitSource) GetCredential(_ context.Context, req *git.GitCredentialRequest) (*git.GitCredentialResponse, error) {
	if req.Protocol != "https" || req.Host != "git.example" || req.Path != "/org/repo.git" {
		return nil, errors.New("sensitive helper error")
	}
	return &git.GitCredentialResponse{Result: &git.GitCredentialResponse_Credential{Credential: &git.CredentialInfo{Username: "git-user", Password: "git-password"}}}, nil
}

type testRegistrySource struct{ auth.UnimplementedAuthServer }

func (*testRegistrySource) Credentials(_ context.Context, req *auth.CredentialsRequest) (*auth.CredentialsResponse, error) {
	if req.Host == "public.example" {
		return &auth.CredentialsResponse{}, nil
	}
	if req.Host == "incomplete.example" {
		return &auth.CredentialsResponse{Username: "registry-user"}, nil
	}
	if req.Host == "registry-1.docker.io" {
		return &auth.CredentialsResponse{Secret: "hub-token"}, nil
	}
	if req.Host != "registry.example:5000" {
		return nil, errors.New("sensitive helper error")
	}
	return &auth.CredentialsResponse{Username: "registry-user", Secret: "registry-password"}, nil
}

func TestHostProviderSockets(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	p := SocketProvider{EnableHostNetworkAccess: true, Providers: newHostProviders(&testGitSource{}, &testRegistrySource{})}
	dial := func(name string) *grpc.ClientConn {
		address := sockets.ProviderURL(name)
		_, err := p.CheckAgent(ctx, &sshforward.CheckAgentRequest{ID: address})
		require.NoError(t, err)
		cc, err := grpc.NewClient("passthrough:///"+name,
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return p.dial(ctx, address) }))
		require.NoError(t, err)
		t.Cleanup(func() { _ = cc.Close() })
		return cc
	}
	gitConn, registryConn := dial(sockets.GitAuth), dial(sockets.RegistryAuth)
	gitClient := streams.NewGitHTTPAuthClient(gitConn)
	registryClient := streams.NewContainerRegistryAuthClient(registryConn)
	gitReq := &streams.GitCredentialRequest{Url: "https://git.example/org/repo.git"}
	gitCred, err := gitClient.GetGitCredential(ctx, gitReq)
	require.NoError(t, err)
	require.Equal(t, "git-user", gitCred.Username)
	require.Equal(t, "git-password", gitCred.Password)
	regReq := &streams.RegistryCredentialRequest{Host: "registry.example:5000", Repository: "org/image"}
	regCred, err := registryClient.GetRegistryCredential(ctx, regReq)
	require.NoError(t, err)
	require.Equal(t, "registry-user", regCred.Username)
	require.Equal(t, "registry-password", regCred.Password)

	hub, err := registryClient.GetRegistryCredential(ctx, &streams.RegistryCredentialRequest{Host: "docker.io", Repository: "library/alpine"})
	require.NoError(t, err)
	require.Equal(t, "hub-token", hub.Password)

	_, err = registryClient.GetRegistryCredential(ctx, &streams.RegistryCredentialRequest{Host: "public.example"})
	require.Equal(t, codes.NotFound, status.Code(err))
	_, err = registryClient.GetRegistryCredential(ctx, &streams.RegistryCredentialRequest{Host: "incomplete.example"})
	require.Equal(t, codes.Unauthenticated, status.Code(err))

	// Only the selected credential protocol is available on each connection.
	_, err = streams.NewGitHTTPAuthClient(registryConn).GetGitCredential(ctx, gitReq)
	require.Equal(t, codes.Unimplemented, status.Code(err))
	_, err = streams.NewContainerRegistryAuthClient(gitConn).GetRegistryCredential(ctx, regReq)
	require.Equal(t, codes.Unimplemented, status.Code(err))
	_, err = gitClient.GetGitCredential(ctx, &streams.GitCredentialRequest{Url: "https://git.example/a%0ahost=other"})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = registryClient.GetRegistryCredential(ctx, &streams.RegistryCredentialRequest{Host: "https://registry.example:5000/other"})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = gitClient.GetGitCredential(ctx, &streams.GitCredentialRequest{Url: "https://missing.example"})
	require.Equal(t, codes.Unauthenticated, status.Code(err))
	require.NotContains(t, err.Error(), "sensitive")
	_, err = registryClient.GetRegistryCredential(ctx, &streams.RegistryCredentialRequest{Host: "missing.example"})
	require.Equal(t, codes.Unauthenticated, status.Code(err))
	require.NotContains(t, err.Error(), "sensitive")
}

func TestHostProviderSocketsRespectHostPolicy(t *testing.T) {
	policy, err := newHostPolicyEnforcer(&HostPolicy{Version: 1})
	require.NoError(t, err)
	c := &Client{hostPolicy: policy}
	attachables, err := c.sessionAttachables(t.Context())
	require.NoError(t, err)
	for _, a := range attachables {
		if server, ok := a.(sshforward.SSHServer); ok {
			for _, name := range []string{sockets.GitAuth, sockets.RegistryAuth} {
				_, err := server.CheckAgent(t.Context(), &sshforward.CheckAgentRequest{ID: sockets.ProviderURL(name)})
				require.Equal(t, codes.PermissionDenied, status.Code(err))
			}
			require.ErrorContains(t, policy.err(), "host socket")
			return
		}
	}
	t.Fatal("missing host policy socket handler")
}
