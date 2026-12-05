package core

import (
	"testing"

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
