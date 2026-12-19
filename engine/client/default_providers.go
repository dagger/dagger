package client

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"dagger.io/dagger/engineconn/streams"
	"github.com/dagger/dagger/engine/client/secretprovider"
	"github.com/dagger/dagger/engine/session/sockets"
	"github.com/dagger/dagger/engine/session/windowsvm"
	"google.golang.org/grpc"
)

// DefaultProviders selects trusted sockets on the client host. Addresses
// stay on the client. The engine cannot choose a dial target.
type DefaultProviders struct {
	Secret       string `toml:"secret"`
	Mac          string `toml:"mac"`
	Windows      string `toml:"windows"`
	GitAuth      string `toml:"git-auth"`
	RegistryAuth string `toml:"registry-auth"`
}

func (p DefaultProviders) Validate() error {
	scheme, address, ok := strings.Cut(p.Secret, "=")
	if p.Secret != "" && (!ok || address == "" || !slices.Contains(secretprovider.Schemes(), scheme)) {
		return errors.New("secret provider: expected SCHEME=ADDRESS")
	}

	for _, item := range []struct{ name, address string }{
		{"secret", address}, {"mac", p.Mac}, {"windows", p.Windows}, {"git-auth", p.GitAuth}, {"registry-auth", p.RegistryAuth},
	} {
		if _, _, shared := sharedAddress(item.address); shared || item.address == "" {
			continue
		}
		if _, _, err := providerAddress(item.address); err != nil {
			return fmt.Errorf("%s provider: %w", item.name, err)
		}
	}
	return nil
}

func providerAddress(address string) (string, string, error) {
	invalid := errors.New("expected FINGERPRINT::NAME, unix:///absolute/path or tcp://host:port")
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

// Expose only the selected protocol even when the configured socket serves
// more than one. Do not pass the engine's metadata to the provider.
func (c *Client) configureAuth(providers sockets.HostProviders) {
	p := c.DefaultProviders
	if p.GitAuth != "" {
		dial := c.providerDialer(p.GitAuth, sockets.GitAuth)
		providers[sockets.DefaultProviderURL(sockets.GitAuth)] = func(s *grpc.Server) {
			streams.RegisterGitHTTPAuthServer(s, &gitAuthSocket{dial: dial})
		}
	}
	if p.RegistryAuth != "" {
		dial := c.providerDialer(p.RegistryAuth, sockets.RegistryAuth)
		providers[sockets.DefaultProviderURL(sockets.RegistryAuth)] = func(s *grpc.Server) {
			streams.RegisterContainerRegistryAuthServer(s, &registryAuthSocket{dial: dial})
		}
	}
}

type gitAuthSocket struct {
	streams.UnimplementedGitHTTPAuthServer
	dial providerDialer
}

func (p *gitAuthSocket) GetGitCredential(ctx context.Context, req *streams.GitCredentialRequest) (*streams.GitCredential, error) {
	cc, err := p.dial.connect()
	if err != nil {
		return nil, err
	}
	defer cc.Close()
	return streams.NewGitHTTPAuthClient(cc).GetGitCredential(ctx, req)
}

type registryAuthSocket struct {
	streams.UnimplementedContainerRegistryAuthServer
	dial providerDialer
}

func (p *registryAuthSocket) GetRegistryCredential(ctx context.Context, req *streams.RegistryCredentialRequest) (*streams.RegistryCredential, error) {
	cc, err := p.dial.connect()
	if err != nil {
		return nil, err
	}
	defer cc.Close()
	return streams.NewContainerRegistryAuthClient(cc).GetRegistryCredential(ctx, req)
}

// A configured Windows provider is an input only. Never re-export its socket.
func (c *Client) configureWindows(providers sockets.HostProviders) {
	if addr := c.DefaultProviders.Windows; addr != "" {
		dial := c.providerDialer(addr, sockets.Windows)
		providers[sockets.DefaultProviderURL(sockets.Windows)] = func(s *grpc.Server) {
			windowsvm.RegisterProviderServer(s, &windowsSocket{dial: dial})
		}
	}
}

type windowsSocket struct {
	windowsvm.UnimplementedProviderServer
	dial providerDialer
}

func (p *windowsSocket) Execute(ctx context.Context, plan *windowsvm.Plan) (*windowsvm.Result, error) {
	cc, err := p.dial.connect()
	if err != nil {
		return nil, err
	}
	defer cc.Close()
	return windowsvm.NewProviderClient(cc).Execute(ctx, plan)
}
