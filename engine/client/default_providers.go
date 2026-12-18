package client

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"

	"dagger.io/dagger/engineconn/streams"
	"github.com/dagger/dagger/engine/session/sockets"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// DefaultProviders selects trusted sockets on the client host. Addresses
// stay on the client. The engine cannot choose a dial target.
type DefaultProviders struct {
	Mac          string `toml:"mac"`
	GitAuth      string `toml:"git-auth"`
	RegistryAuth string `toml:"registry-auth"`
}

func (p DefaultProviders) Validate() error {
	for _, item := range []struct{ name, address string }{
		{"mac", p.Mac}, {"git-auth", p.GitAuth}, {"registry-auth", p.RegistryAuth},
	} {
		if item.address == "" {
			continue
		}
		if _, _, err := providerAddress(item.address); err != nil {
			return fmt.Errorf("%s provider: %w", item.name, err)
		}
	}
	return nil
}

func providerAddress(address string) (string, string, error) {
	invalid := errors.New("expected unix:///absolute/path or tcp://host:port")
	u, err := url.Parse(address)
	if err != nil || u.User != nil || u.Opaque != "" || strings.ContainsAny(address, "?#\x00\r\n") || strings.ContainsAny(u.Path, "\x00\r\n") {
		return "", "", invalid
	}
	switch u.Scheme {
	case "unix":
		if u.Host == "" && strings.HasPrefix(address, "unix://") && filepath.IsAbs(u.Path) {
			return "unix", u.Path, nil
		}
	case "tcp":
		host, portString, err := net.SplitHostPort(u.Host)
		if err != nil || host == "" {
			return "", "", invalid
		}
		port, err := strconv.ParseUint(portString, 10, 16)
		if err == nil && port != 0 && u.Path == "" {
			return "tcp", u.Host, nil
		}
	}
	return "", "", invalid
}

// NewClient is lazy. Selecting a provider must not require it to be online
// until a call uses it. TCP requires a trusted network or an external tunnel.
func providerConn(address string) (*grpc.ClientConn, error) {
	network, target, err := providerAddress(address)
	if err != nil {
		return nil, err
	}
	return grpc.NewClient("passthrough:///provider", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, target)
		}))
}

// Expose only the selected protocol even when the configured socket serves
// more than one. Do not pass the engine's metadata to the provider.
func (p DefaultProviders) configureAuth(providers sockets.HostProviders) {
	if p.GitAuth != "" {
		providers[sockets.DefaultProviderURL(sockets.GitAuth)] = func(s *grpc.Server) {
			streams.RegisterGitHTTPAuthServer(s, &gitAuthSocket{address: p.GitAuth})
		}
	}
	if p.RegistryAuth != "" {
		providers[sockets.DefaultProviderURL(sockets.RegistryAuth)] = func(s *grpc.Server) {
			streams.RegisterContainerRegistryAuthServer(s, &registryAuthSocket{address: p.RegistryAuth})
		}
	}
}

type gitAuthSocket struct {
	streams.UnimplementedGitHTTPAuthServer
	address string
}

func (p *gitAuthSocket) GetGitCredential(ctx context.Context, req *streams.GitCredentialRequest) (*streams.GitCredential, error) {
	cc, err := providerConn(p.address)
	if err != nil {
		return nil, err
	}
	defer cc.Close()
	return streams.NewGitHTTPAuthClient(cc).GetGitCredential(ctx, req)
}

type registryAuthSocket struct {
	streams.UnimplementedContainerRegistryAuthServer
	address string
}

func (p *registryAuthSocket) GetRegistryCredential(ctx context.Context, req *streams.RegistryCredentialRequest) (*streams.RegistryCredential, error) {
	cc, err := providerConn(p.address)
	if err != nil {
		return nil, err
	}
	defer cc.Close()
	return streams.NewContainerRegistryAuthClient(cc).GetRegistryCredential(ctx, req)
}
