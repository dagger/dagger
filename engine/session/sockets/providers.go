package sockets

import (
	"context"
	"net"

	"golang.org/x/net/http2"
	"google.golang.org/grpc"
)

const (
	Secrets      = "secrets"
	Mac          = "mac"
	Windows      = "windows"
	GitAuth      = "git-auth"
	RegistryAuth = "registry-auth"
)

// HostProviders maps private socket addresses to single-purpose gRPC servers.
// The engine can ask the CLI to dial one through the existing socket transport.
type HostProviders map[string]func(*grpc.Server)

func ProviderURL(name string) string { return "dagger-provider://" + name }

// Configured credentials are inputs to this session. They must never
// replace the local endpoints that Host.providers exposes.
func DefaultProviderURL(name string) string { return "dagger-provider://default/" + name }

// DialHostProvider gives each connection its own server. Never serve the
// session's gRPC server here: its other attachables are private to the client.
func DialHostProvider(ctx context.Context, register func(*grpc.Server)) net.Conn {
	client, server := net.Pipe()
	go func() {
		defer server.Close()
		stop := context.AfterFunc(ctx, func() { _ = server.Close() })
		defer stop()
		rpc := grpc.NewServer()
		defer rpc.Stop()
		register(rpc)
		//nolint:staticcheck // SA1019: Like session attachables, this serves one existing pipe. net/http.Server.Serve requires a listener.
		(&http2.Server{}).ServeConn(server, &http2.ServeConnOpts{Context: ctx, Handler: rpc})
	}()
	return client
}
