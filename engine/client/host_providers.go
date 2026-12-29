package client

import (
	"context"
	"net/url"
	"regexp"
	"strings"

	"dagger.io/dagger/engineconn/streams"
	"github.com/dagger/dagger/engine/session/git"
	"github.com/dagger/dagger/engine/session/sockets"
	"github.com/dagger/dagger/internal/buildkit/session/auth"
	"github.com/distribution/reference"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func newHostProviders(g git.GitServer, r auth.AuthServer) sockets.HostProviders {
	return sockets.HostProviders{
		sockets.ProviderURL(sockets.GitAuth): func(s *grpc.Server) {
			streams.RegisterGitHTTPAuthServer(s, &hostGitAuth{source: g})
		},
		sockets.ProviderURL(sockets.RegistryAuth): func(s *grpc.Server) {
			streams.RegisterContainerRegistryAuthServer(s, &hostRegistryAuth{source: r})
		},
	}
}

type hostGitAuth struct {
	streams.UnimplementedGitHTTPAuthServer
	source git.GitServer
}

func (p *hostGitAuth) GetGitCredential(ctx context.Context, req *streams.GitCredentialRequest) (*streams.GitCredential, error) {
	u, err := url.Parse(req.GetUrl())
	// git credential fill uses a line-based protocol. Check the decoded path too.
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil ||
		strings.ContainsAny(u.Host+u.Path, "\x00\r\n") {
		return nil, status.Error(codes.InvalidArgument, "expected an HTTP(S) Git remote")
	}
	res, err := p.source.GetCredential(ctx, &git.GitCredentialRequest{Protocol: u.Scheme, Host: u.Host, Path: u.Path})
	if err != nil || res.GetCredential().GetPassword() == "" {
		return nil, status.Error(codes.Unauthenticated, "Git credentials unavailable")
	}
	cred := res.GetCredential()
	return &streams.GitCredential{Username: cred.GetUsername(), Password: cred.GetPassword()}, nil
}

var registryHost = regexp.MustCompile("^" + reference.DomainRegexp.String() + "$")

type hostRegistryAuth struct {
	streams.UnimplementedContainerRegistryAuthServer
	source auth.AuthServer
}

func (p *hostRegistryAuth) GetRegistryCredential(ctx context.Context, req *streams.RegistryCredentialRequest) (*streams.RegistryCredential, error) {
	host := req.GetHost()
	if !registryHost.MatchString(host) {
		return nil, status.Error(codes.InvalidArgument, "expected a registry host")
	}
	// The provider API uses the image domain. Docker's credential store
	// recognizes Docker Hub by its registry hostname.
	if host == "docker.io" {
		host = "registry-1.docker.io"
	}
	res, err := p.source.Credentials(ctx, &auth.CredentialsRequest{Host: host})
	// Docker returns an empty record when the registry is not configured.
	if err == nil && res != nil && res.GetSecret() == "" && res.GetUsername() == "" {
		return nil, status.Error(codes.NotFound, "no credentials configured for this registry")
	}
	if err != nil || res.GetSecret() == "" {
		return nil, status.Error(codes.Unauthenticated, "registry credentials unavailable")
	}
	return &streams.RegistryCredential{Username: res.GetUsername(), Password: res.GetSecret()}, nil
}
