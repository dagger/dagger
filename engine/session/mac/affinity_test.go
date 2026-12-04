package mac

import (
	"context"
	"crypto/rand"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestProviderCloseCancelsAndWaitsForAffinityOperations(t *testing.T) {
	ctx := t.Context()
	p := NewProvider(ctx, "host")
	t.Cleanup(func() { require.NoError(t, p.Close()) })
	life, cancel := context.WithCancel(ctx)
	defer cancel()
	a := &guestAffinity{ctx: life, cancel: cancel, ready: make(chan struct{})}
	close(a.ready)
	id := rand.Text()
	p.affinities[id] = a
	require.NoError(t, p.admitAffinityOperation(a, guestBatch))
	finished := make(chan error, 1)
	go func() { finished <- p.Close() }()
	<-life.Done()
	select {
	case <-finished:
		t.Error("provider closed while an affinity operation was active")
	default:
	}
	a.operations.Done()
	require.NoError(t, <-finished)
	require.ErrorContains(t, p.admitAffinityOperation(a, guestBatch), "lease was released")
}

func TestAffinityRejectsMixingInteractiveAccessAndSecrets(t *testing.T) {
	p := NewProvider(t.Context(), "host")
	t.Cleanup(func() { require.NoError(t, p.Close()) })
	for _, uses := range [][2]guestUse{{guestSecret, guestInteractive}, {guestInteractive, guestSecret}} {
		a := &guestAffinity{}
		require.NoError(t, p.admitAffinityOperation(a, uses[0]))
		a.operations.Done()
		err := p.admitAffinityOperation(a, uses[1])
		require.Equal(t, codes.FailedPrecondition, status.Code(err))
	}
}
