package main

import (
	"testing"

	"github.com/dagger/dagger/engine/session/windowsvm"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestProviderPlacement(t *testing.T) {
	user := &windowsvm.Command{Args: []string{"whoami.exe"}}
	admin := &windowsvm.Command{Args: []string{"whoami.exe"}, System: true}
	p := &provider{}
	for _, exclusive := range []bool{false, true} {
		got, err := p.placement(&windowsvm.Plan{Exclusive: exclusive, Commands: []*windowsvm.Command{user}})
		require.NoError(t, err)
		require.Equal(t, exclusive, got)
		_, err = p.Execute(t.Context(), &windowsvm.Plan{Exclusive: exclusive, Commands: []*windowsvm.Command{user, admin}})
		require.Equal(t, codes.PermissionDenied, status.Code(err))
	}
	p.allowSystem = true
	private, err := p.placement(&windowsvm.Plan{Commands: []*windowsvm.Command{user, admin, user}})
	require.NoError(t, err)
	require.True(t, private)
	require.False(t, user.System)
	for _, plan := range []*windowsvm.Plan{nil, {}, {Commands: []*windowsvm.Command{nil}}, {Commands: []*windowsvm.Command{{}}}} {
		_, err := p.placement(plan)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	}
}
