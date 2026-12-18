package core

import (
	"context"
	"fmt"
	"net"
	"strings"
	"time"

	"dagger.io/dagger/engineconn/streams"
	"github.com/dagger/dagger/dagql"
	serverresolver "github.com/dagger/dagger/engine/server/resolver"
	bkauth "github.com/dagger/dagger/internal/buildkit/session/auth"
	"github.com/distribution/reference"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// SDK and module listeners already have a reverse gRPC connection. Only
// ordinary endpoints (for example a container port) need a new gRPC client.
func (p *ProviderSocket) lookup(ctx context.Context, call func(context.Context, grpc.ClientConnInterface) error) error {
	ctx = metadata.NewOutgoingContext(ctx, nil)
	socket := p.Socket.Self()
	if socket.Kind == SocketKindModule {
		native, release, err := socket.startModuleSocket(ctx)
		if err != nil {
			return err
		}
		defer release()
		socket = native
	}
	// The caller bounds module startup. Give the credential RPC its own deadline.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if socket.Kind == SocketKindNative {
		bound, err := ResolveSessionSocket(ctx, socket)
		if err != nil {
			return err
		}
		routed, cc, err := bound.Native.Target(ctx)
		if err != nil {
			return err
		}
		return call(routed, cc)
	}
	return lookupOnSocket(ctx, socket, call)
}

// A byte-stream listener can serve any provider protocol, even when
// the SDK has no built-in reverse RPC for it.
func lookupOnSocket(ctx context.Context, socket *Socket, call func(context.Context, grpc.ClientConnInterface) error) error {
	cc, err := grpc.NewClient("passthrough:///provider", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			// The RPC owns the connection. gRPC cancels its dial context as soon as the dial succeeds.
			remote, err := socket.Connect(ctx)
			if err != nil {
				return nil, err
			}
			client, server := net.Pipe()
			go pipeProviderConn(ctx, server, remote)
			return client, nil
		}))
	if err != nil {
		return err
	}
	defer cc.Close()
	return call(ctx, cc)
}

// Never include a server's status message or response in diagnostics.
func (p *GitHTTPAuthProvider) gitCredentials(ctx context.Context, url string) (string, string, error) {
	var cred *streams.GitCredential
	err := p.lookup(ctx, func(ctx context.Context, cc grpc.ClientConnInterface) error {
		var err error
		cred, err = streams.NewGitHTTPAuthClient(cc).GetGitCredential(ctx, &streams.GitCredentialRequest{Url: url})
		return err
	})
	if err != nil {
		return "", "", fmt.Errorf("git HTTP credential lookup failed (%s)", status.Code(err))
	}
	if cred.GetPassword() == "" || strings.ContainsAny(cred.GetUsername(), ":\r\n\x00") || strings.ContainsAny(cred.GetPassword(), "\r\n\x00") {
		return "", "", fmt.Errorf("invalid Git HTTP credentials")
	}
	return cred.Username, cred.Password, nil
}

// WithRegistryAuth binds the provider to one operation. Rebuild the callback
// for deferred layer downloads so it uses the current session and context.
func WithRegistryAuth(ctx context.Context, transport serverresolver.RegistryTransport, provider dagql.ObjectResult[*ContainerRegistryAuthProvider], ref string, push bool) (serverresolver.RegistryTransport, error) {
	if provider.Self() == nil {
		return transport, nil
	}
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return transport, err
	}
	scope, err := provider.ContentPreferredDigest(ctx)
	if err != nil {
		return transport, err
	}
	domain := reference.Domain(named)
	transport.Auth = &serverresolver.RegistryAuth{Scope: scope.String(), Credentials: func(host string) (string, string, error) {
		// Ask for the actual destination. Never send origin credentials to
		// a mirror. Docker Hub uses a well-known alias for its registry.
		destination := host
		if domain == "docker.io" && host == "registry-1.docker.io" {
			destination = domain
		}
		// Check the actual destination at challenge time, including deferred
		// layer downloads. Only a missing entry permits the default provider.
		if provider.Self().Fallback {
			q, err := CurrentQuery(ctx)
			if err != nil {
				return "", "", err
			}
			session, err := q.Auth(ctx)
			if err != nil {
				return "", "", err
			}
			cred, err := session.Credentials(ctx, &bkauth.CredentialsRequest{Host: destination})
			if err == nil {
				return cred.Username, cred.Secret, nil
			}
			if status.Code(err) != codes.NotFound {
				return "", "", err
			}
		}
		var cred *streams.RegistryCredential
		var anonymous bool
		err := provider.Self().lookup(ctx, func(ctx context.Context, cc grpc.ClientConnInterface) error {
			var err error
			cred, err = streams.NewContainerRegistryAuthClient(cc).GetRegistryCredential(ctx, &streams.RegistryCredentialRequest{Host: destination, Repository: reference.Path(named), Push: push})
			// Only the credential RPC may signal that a pull can proceed
			// anonymously. A failure to start or reach the provider is fatal.
			anonymous = !push && status.Code(err) == codes.NotFound
			return err
		})
		if anonymous {
			return "", "", nil
		}
		if err != nil {
			return "", "", fmt.Errorf("registry credential lookup failed (%s)", status.Code(err))
		}
		if cred.GetPassword() == "" {
			return "", "", fmt.Errorf("empty registry credential")
		}
		return cred.Username, cred.Password, nil
	}}
	return transport, nil
}
