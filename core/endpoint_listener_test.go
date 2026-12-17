package core

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/engineutil"
	"github.com/stretchr/testify/require"
)

type endpointListenerTestServer struct {
	*mockServer
	lookups atomic.Int32
}

func (s *endpointListenerTestServer) Engine(context.Context) (*engineutil.Client, error) {
	return &engineutil.Client{Opts: &engineutil.Opts{Dialer: &net.Dialer{}}}, nil
}

func (s *endpointListenerTestServer) Services(context.Context) (*Services, error) {
	s.lookups.Add(1)
	return nil, errors.New("a listener must not acquire its backend again")
}

func TestEndpointListenerDoesNotRestartBackend(t *testing.T) {
	srv := &endpointListenerTestServer{mockServer: &mockServer{}}
	ctx, cancel := context.WithTimeout(ContextWithQuery(t.Context(), &Query{Server: srv}), 10*time.Second)
	defer cancel()
	backend, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer backend.Close()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()

	// The tunnel already holds a running instance of the service.
	svc, err := dagql.NewResultForCall(&Service{}, moduleObjectTestSyntheticCall("backend", &Service{}))
	require.NoError(t, err)
	sock := &Socket{Kind: SocketKindServiceTCP, Port: backend.Addr().(*net.TCPAddr).Port}
	sock.Service.Result = svc
	ep := NamedEndpoint{Name: "web", Endpoint: NewServiceEndpoint(sock)}
	bound := endpointBackends{byName: map[string]*RunningService{"web": {Host: "127.0.0.1"}}}
	done := make(chan error, 1)
	go func() { done <- bound.serve(ctx, listener, ep) }()
	go func() {
		if c, err := backend.Accept(); err == nil {
			defer c.Close()
			_, _ = io.WriteString(c, "web")
		}
	}()
	read := func() string {
		t.Helper()
		conn, err := net.DialTimeout("tcp", listener.Addr().String(), time.Second)
		require.NoError(t, err)
		defer conn.Close()
		require.NoError(t, conn.SetDeadline(time.Now().Add(3*time.Second)))
		data, err := io.ReadAll(conn)
		require.NoError(t, err)
		return string(data)
	}
	require.Equal(t, "web", read())

	// Force the window between the backend exiting and its watcher closing
	// the tunnel. A retry must fail without trying to start the service.
	require.NoError(t, backend.Close())
	require.Empty(t, read())
	require.Zero(t, srv.lookups.Load())
	cancel()
	require.NoError(t, <-done)
}
