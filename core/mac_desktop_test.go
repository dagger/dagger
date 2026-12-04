package core

import (
	"testing"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/session/mac"
	"github.com/stretchr/testify/require"
)

// A tool can discover and serialize the desktop service without allocating a Mac.
func TestMacDesktopServiceRecipe(t *testing.T) {
	ctx := t.Context()
	svc := &Service{MacDesktop: &Mac{
		Requirements: mac.Requirements{Flavor: "studio"},
		System:       []*mac.Command{{Args: []string{"touch", "/tmp/flag"}}},
	}}
	require.Equal(t, []Port{{Port: 5900, Protocol: NetworkProtocolTCP}}, svc.DeclaredPorts())
	named := svc.WithHostname("desktop")
	require.Empty(t, svc.CustomHostname)
	encoded, err := named.EncodePersistedObject(ctx, nil)
	require.NoError(t, err)
	decoded, err := svc.DecodePersistedObject(ctx, nil, encoded.JSON)
	require.NoError(t, err)
	require.Equal(t, named.MacDesktop, decoded.(*Service).MacDesktop)
	require.Equal(t, "desktop", decoded.(*Service).CustomHostname)
}

func TestMacDesktopTunnelEndpoint(t *testing.T) {
	ctx := t.Context()
	desktop := &Service{MacDesktop: &Mac{}}
	var svc dagql.ObjectResult[*Service]
	var err error
	svc.Result, err = dagql.NewResultForCall(desktop, moduleObjectTestSyntheticCall("desktop", desktop))
	require.NoError(t, err)
	eps, err := ServiceEndpoints(ctx, svc)
	require.NoError(t, err)
	require.Len(t, eps, 1)
	require.Equal(t, "vnc", eps[0].Name)
	ep := eps[0].Endpoint
	require.Equal(t, 5900, *ep.EffectiveTCPPort())

	// The CLI requests an unused local port. The VM still serves port 5900.
	ep.TCPPort = new(0)
	require.NoError(t, ep.Validate())
	require.Equal(t, 5900, ep.Socket.Port)
	backend, ok := ep.serviceBackend()
	require.True(t, ok)
	require.Same(t, desktop, backend.Self())
	_, container := ep.ContainerService()
	require.False(t, container)
}
