package core

import (
	"testing"

	"github.com/dagger/dagger/engine/session/mac"
	"github.com/stretchr/testify/require"
)

func TestMacServiceRoutesUseExposedTCPPorts(t *testing.T) {
	bindings := ServiceBindings{{Hostname: "dockerd", Aliases: AliasSet{"docker", "engine"}}}
	running := []*RunningService{{
		Host: "dockerd.session.dagger.local",
		Ports: []Port{
			{Port: 2375, Protocol: NetworkProtocolTCP},
			{Port: 2375, Protocol: NetworkProtocolTCP},
			{Port: 5353, Protocol: NetworkProtocolUDP},
		},
	}}
	requests, routes, err := macServiceRoutes(bindings, running)
	require.NoError(t, err)
	require.Equal(t, []*mac.ServiceBinding{{Alias: "docker", Ports: []uint32{2375}, Names: []string{"docker", "engine", "dockerd", running[0].Host}}}, requests)
	require.Equal(t, map[string]map[uint32]string{"docker": {2375: "dockerd.session.dagger.local:2375"}}, routes)

	running[0].Ports = []Port{{Port: 5353, Protocol: NetworkProtocolUDP}}
	_, _, err = macServiceRoutes(bindings, running)
	require.ErrorContains(t, err, "no exposed TCP ports")
}

func TestMacServiceRoutesUseQualifiedNamesAcrossModules(t *testing.T) {
	bindings := ServiceBindings{
		{Hostname: "database", Aliases: AliasSet{"first"}},
		{Hostname: "database", Aliases: AliasSet{"second"}},
	}
	running := []*RunningService{
		{Host: "database.first.session.dagger.local", Ports: []Port{{Port: 5432}}},
		{Host: "database.second.session.dagger.local", Ports: []Port{{Port: 5432}}},
	}
	requests, routes, err := macServiceRoutes(bindings, running)
	require.NoError(t, err)
	require.Equal(t, []string{"first", running[0].Host}, requests[0].Names)
	require.Equal(t, []string{"second", running[1].Host}, requests[1].Names)
	require.Equal(t, running[0].Host+":5432", routes["first"][5432])
	require.Equal(t, running[1].Host+":5432", routes["second"][5432])

	bindings[0].Aliases = AliasSet{"database"}
	requests, _, err = macServiceRoutes(bindings, running)
	require.NoError(t, err)
	require.Equal(t, []string{"database", running[0].Host}, requests[0].Names)
	require.Equal(t, []string{"second", running[1].Host}, requests[1].Names)

	bindings[0].Aliases = AliasSet{running[1].Host}
	_, _, err = macServiceRoutes(bindings, running)
	require.ErrorContains(t, err, "conflicts with a running service hostname")
}

func TestMacServiceRoutesCanonicalOnly(t *testing.T) {
	bindings := ServiceBindings{{Hostname: "registry"}}
	running := []*RunningService{{Host: "registry.session.dagger.local", Ports: []Port{{Port: 5000}}}}
	requests, routes, err := macServiceRoutes(bindings, running)
	require.NoError(t, err)
	require.Equal(t, []*mac.ServiceBinding{{Alias: "registry", Ports: []uint32{5000}, Names: []string{"registry", running[0].Host}}}, requests)
	require.Equal(t, running[0].Host+":5000", routes["registry"][5000])

	running[0].Host = "127.0.0.1"
	_, _, err = macServiceRoutes(bindings, running)
	require.ErrorContains(t, err, "does not have a destination on the Dagger engine network")
}
