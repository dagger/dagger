package core

import (
	"testing"

	"github.com/dagger/dagger/engine/session/mac"
	"github.com/stretchr/testify/require"
)

func TestMacServiceRoutesUseExposedTCPPorts(t *testing.T) {
	bindings := ServiceBindings{{Hostname: "dockerd"}}
	running := []*RunningService{{
		Host: "docker.engine.internal",
		Ports: []Port{
			{Port: 2375, Protocol: NetworkProtocolTCP},
			{Port: 2375, Protocol: NetworkProtocolTCP},
			{Port: 5353, Protocol: NetworkProtocolUDP},
		},
	}}
	requests, routes, err := macServiceRoutes(bindings, running)
	require.NoError(t, err)
	require.Equal(t, []*mac.ServiceBinding{{Alias: "dockerd", Ports: []uint32{2375}}}, requests)
	require.Equal(t, map[string]map[uint32]string{"dockerd": {2375: "docker.engine.internal:2375"}}, routes)

	running[0].Ports = []Port{{Port: 5353, Protocol: NetworkProtocolUDP}}
	_, _, err = macServiceRoutes(bindings, running)
	require.ErrorContains(t, err, "no exposed TCP ports")
}
