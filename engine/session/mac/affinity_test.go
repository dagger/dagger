package mac

import (
	"context"
	"crypto/rand"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestReleaseUnusedAffinityPreventsLaterAcquisition(t *testing.T) {
	ctx := t.Context()
	p := NewProvider(ctx, "host")
	t.Cleanup(func() { require.NoError(t, p.Close()) })
	id := rand.Text()
	for range 2 {
		_, err := p.ReleaseAffinity(ctx, &AffinityRequest{Affinity: id})
		require.NoError(t, err)
	}
	opCtx, _, _, err := p.acquireGuest(ctx, "env", "", nil, true, id, guestBatch)
	require.Nil(t, opCtx)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(t, err, "lease was released")
}

func TestReleaseAffinityCancelsAndWaitsForOperations(t *testing.T) {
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
	go func() { finished <- p.releaseAffinity(ctx, id) }()
	<-life.Done()
	select {
	case <-finished:
		t.Error("release finished while an operation was active")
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
