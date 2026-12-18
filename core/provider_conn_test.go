package core

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type halfOpenProvider struct {
	net.Conn
	writeDone chan struct{}
}

func (p halfOpenProvider) CloseWrite() error {
	close(p.writeDone)
	return nil
}

func TestProviderConnCancellation(t *testing.T) {
	client, local := net.Pipe()
	defer client.Close()
	remote, server := net.Pipe()
	defer server.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	provider := halfOpenProvider{remote, make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		pipeProviderConn(ctx, local, provider)
	}()
	require.NoError(t, client.Close())
	select {
	case <-provider.writeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("expected half-close")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("provider connection outlived cancellation")
	}
}
