package sockets

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestBindingOwnership(t *testing.T) {
	b := NewBinding("module:one")
	_, err := b.Register("module:two", nil, "socket", "other")
	require.Equal(t, codes.PermissionDenied, status.Code(err))

	release, err := b.Register("module:one", nil, "socket", "first")
	require.NoError(t, err)
	_, err = b.Register("module:one", nil, "socket", "second")
	require.Equal(t, codes.AlreadyExists, status.Code(err))
	release(false)

	next, err := b.Register("module:one", nil, "socket", "second")
	require.NoError(t, err)
	release(false) // A late close cannot release the next process's listener.
	_, err = b.Register("module:one", nil, "socket", "third")
	require.Equal(t, codes.AlreadyExists, status.Code(err))
	next(false)
	_, err = b.Open(t.Context())
	require.ErrorContains(t, err, "no server")
}

func TestServerBindingEndsWithRegistration(t *testing.T) {
	releases := 0
	b := NewServerBinding("web", func(bool) { releases++ })
	release, err := b.Register("web", nil, "listener", "server")
	require.NoError(t, err)
	release(false)
	release(false)
	require.Equal(t, 1, releases)
	_, err = b.Register("web", nil, "listener", "other")
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
}
