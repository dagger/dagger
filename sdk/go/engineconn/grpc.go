package engineconn

import (
	"context"
	"encoding/base64"
	"fmt"
	"net"
	"sync"

	"go.opentelemetry.io/otel/propagation"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// GRPCProvider is an optional capability of an EngineConn. GraphQL-only
// connections do not need to implement it.
type GRPCProvider interface {
	GRPCConn() (grpc.ClientConnInterface, error)
}

// sessionStreams opens one gRPC channel on the session port on first use.
type sessionStreams struct {
	params  ConnectParams
	mu      sync.Mutex
	conn    *grpc.ClientConn
	reverse *reverseServer
	closed  bool
}

func (s *sessionStreams) GRPCConn() (grpc.ClientConnInterface, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, net.ErrClosed
	}
	if s.conn == nil {
		target := fmt.Sprintf("passthrough:///127.0.0.1:%d", s.params.Port)
		auth := "Basic " + base64.StdEncoding.EncodeToString([]byte(s.params.SessionToken+":"))
		conn, err := grpc.NewClient(target,
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithPerRPCCredentials(sessionCredentials(auth)),
		)
		if err != nil {
			return nil, err
		}
		s.conn = conn
	}
	return s.conn, nil
}

func (s *sessionStreams) closeStreams() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if s.reverse != nil {
		s.reverse.Close()
	}
	if s.conn != nil {
		_ = s.conn.Close()
		s.conn = nil
	}
}

// The local session uses the same authentication and trace headers for
// gRPC and GraphQL. The session port only listens on loopback.
type sessionCredentials string

func (c sessionCredentials) GetRequestMetadata(ctx context.Context, _ ...string) (map[string]string, error) {
	md := propagation.MapCarrier{"authorization": string(c)}
	propagator.Inject(fallbackSpanContext(ctx), md)
	return md, nil
}

func (sessionCredentials) RequireTransportSecurity() bool { return false }
