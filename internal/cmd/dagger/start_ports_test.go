package daggercmd

import (
	"testing"

	"dagger.io/dagger/core"
	"github.com/stretchr/testify/require"
)

func TestParseStartPortOverrides(t *testing.T) {
	ports, err := parseStartPortOverrides([]string{"16379:6379", "0:80", "65535:65535"})
	require.NoError(t, err)
	require.Equal(t, []core.PortForward{
		{Frontend: 16379, Backend: 6379},
		{Frontend: 0, Backend: 80},
		{Frontend: 65535, Backend: 65535},
	}, ports)

	ports, err = parseStartPortOverrides(nil)
	require.NoError(t, err)
	require.Empty(t, ports)

	for _, value := range []string{"", "80", ":80", "8080:", "abc:80", "8080:abc", "8080:80:90", "-1:80", "65536:80", "8080:0", "8080:-1", "8080:65536"} {
		t.Run(value, func(t *testing.T) {
			_, err := parseStartPortOverrides([]string{value})
			require.ErrorContains(t, err, "invalid --port")
		})
	}
}

func TestStartServicePortMappings(t *testing.T) {
	tcp := func(host, service int) core.PortForward {
		return core.PortForward{Frontend: host, Backend: service, Protocol: core.NetworkProtocolTcp}
	}
	udp := func(host, service int) core.PortForward {
		return core.PortForward{Frontend: host, Backend: service, Protocol: core.NetworkProtocolUdp}
	}

	for _, tc := range []struct {
		name      string
		services  []startServicePorts
		overrides []string
		want      []core.HostTunnelOpts
		wantErr   string
	}{
		{
			name: "no flags preserves native and configured services",
			services: []startServicePorts{
				{uri: "web", declared: []core.PortForward{tcp(80, 80), tcp(443, 443)}},
				{uri: "redis", configured: []core.PortForward{tcp(16379, 6379)}},
			},
			want: []core.HostTunnelOpts{{Native: true}, {Ports: []core.PortForward{tcp(16379, 6379)}}},
		},
		{
			name: "override preserves remaining native ports and other services",
			services: []startServicePorts{
				{uri: "web", declared: []core.PortForward{tcp(80, 80), tcp(443, 443), udp(53, 53)}},
				{uri: "redis", declared: []core.PortForward{tcp(6379, 6379)}},
			},
			overrides: []string{"8080:80"},
			want: []core.HostTunnelOpts{
				{Ports: []core.PortForward{tcp(443, 443), udp(53, 53), tcp(8080, 80)}},
				{Native: true},
			},
		},
		{
			name: "override replaces all configured aliases for its backend",
			services: []startServicePorts{{
				uri: "web", declared: []core.PortForward{tcp(80, 80), tcp(443, 443)},
				configured: []core.PortForward{tcp(3000, 80), tcp(3001, 80), tcp(9443, 443)},
			}},
			overrides: []string{"8080:80"},
			want:      []core.HostTunnelOpts{{Ports: []core.PortForward{tcp(9443, 443), tcp(8080, 80)}}},
		},
		{
			name: "override does not publish ports omitted by config",
			services: []startServicePorts{{
				uri: "web", declared: []core.PortForward{tcp(80, 80), tcp(443, 443)},
				configured: []core.PortForward{tcp(3000, 80)},
			}},
			overrides: []string{"8080:80"},
			want:      []core.HostTunnelOpts{{Ports: []core.PortForward{tcp(8080, 80)}}},
		},
		{
			name: "override can explicitly publish a port omitted by config",
			services: []startServicePorts{{
				uri: "web", declared: []core.PortForward{tcp(80, 80), tcp(443, 443)},
				configured: []core.PortForward{tcp(3000, 80)},
			}},
			overrides: []string{"8443:443"},
			want:      []core.HostTunnelOpts{{Ports: []core.PortForward{tcp(3000, 80), tcp(8443, 443)}}},
		},
		{
			name: "repeated flags support multiple ports and explicit aliases",
			services: []startServicePorts{{
				uri: "web", declared: []core.PortForward{tcp(80, 80), tcp(443, 443)},
			}},
			overrides: []string{"8080:80", "8081:80", "8443:443"},
			want:      []core.HostTunnelOpts{{Ports: []core.PortForward{tcp(8080, 80), tcp(8081, 80), tcp(8443, 443)}}},
		},
		{
			name: "multiple ephemeral ports do not collide within one service",
			services: []startServicePorts{{
				uri: "web", declared: []core.PortForward{tcp(80, 80), tcp(443, 443)},
			}},
			overrides: []string{"0:80", "0:443"},
			want:      []core.HostTunnelOpts{{Ports: []core.PortForward{tcp(0, 80), tcp(0, 443)}}},
		},
		{
			name: "multiple ephemeral ports do not collide across services",
			services: []startServicePorts{
				{uri: "web", declared: []core.PortForward{tcp(80, 80)}},
				{uri: "redis", declared: []core.PortForward{tcp(6379, 6379)}},
			},
			overrides: []string{"0:80", "0:6379"},
			want: []core.HostTunnelOpts{
				{Ports: []core.PortForward{tcp(0, 80)}},
				{Ports: []core.PortForward{tcp(0, 6379)}},
			},
		},
		{
			name: "ambiguous backend even with distinct configured host ports",
			services: []startServicePorts{
				{uri: "web", declared: []core.PortForward{tcp(80, 80)}, configured: []core.PortForward{tcp(3000, 80)}},
				{uri: "api", declared: []core.PortForward{tcp(80, 80)}, configured: []core.PortForward{tcp(3001, 80)}},
			},
			overrides: []string{"8080:80"},
			wantErr:   "service port 80 is exposed by multiple selected services (\"web\" and \"api\"); select one service",
		},
		{
			name: "selecting one service removes ambiguity",
			services: []startServicePorts{{
				uri: "web", declared: []core.PortForward{tcp(80, 80)},
			}},
			overrides: []string{"8080:80"},
			want:      []core.HostTunnelOpts{{Ports: []core.PortForward{tcp(8080, 80)}}},
		},
		{
			name: "unknown backend fails",
			services: []startServicePorts{{
				uri: "web", declared: []core.PortForward{tcp(80, 80)}, configured: []core.PortForward{tcp(3000, 80)},
			}},
			overrides: []string{"8080:3000"},
			wantErr:   "no selected service exposes port 3000",
		},
		{
			name: "override resolves configured collision before validation",
			services: []startServicePorts{
				{uri: "web", declared: []core.PortForward{tcp(80, 80)}, configured: []core.PortForward{tcp(3000, 80)}},
				{uri: "api", declared: []core.PortForward{tcp(8080, 8080)}, configured: []core.PortForward{tcp(3000, 8080)}},
			},
			overrides: []string{"8081:80"},
			want: []core.HostTunnelOpts{
				{Ports: []core.PortForward{tcp(8081, 80)}},
				{Ports: []core.PortForward{tcp(3000, 8080)}},
			},
		},
		{
			name: "override collision with untouched service fails",
			services: []startServicePorts{
				{uri: "web", declared: []core.PortForward{tcp(80, 80)}},
				{uri: "api", declared: []core.PortForward{tcp(8080, 8080)}},
			},
			overrides: []string{"8080:80"},
			wantErr:   "port collision detected: port 8080/tcp is exposed by both \"web\" and \"api\"",
		},
		{
			name: "native collision still fails without flags",
			services: []startServicePorts{
				{uri: "web", declared: []core.PortForward{tcp(80, 80)}},
				{uri: "api", declared: []core.PortForward{tcp(80, 80)}},
			},
			wantErr: "port collision detected: port 80/tcp",
		},
		{
			name: "repeated fixed host port fails",
			services: []startServicePorts{{
				uri: "web", declared: []core.PortForward{tcp(80, 80), tcp(443, 443)},
			}},
			overrides: []string{"8080:80", "8080:443"},
			wantErr:   "port collision detected: port 8080/tcp",
		},
		{
			name: "UDP override preserves protocol",
			services: []startServicePorts{{
				uri: "dns", declared: []core.PortForward{udp(53, 53)},
			}},
			overrides: []string{"1053:53"},
			want:      []core.HostTunnelOpts{{Ports: []core.PortForward{udp(1053, 53)}}},
		},
		{
			name: "same backend in both protocols belongs to one service",
			services: []startServicePorts{{
				uri: "dns", declared: []core.PortForward{tcp(53, 53), udp(53, 53)},
			}},
			overrides: []string{"1053:53"},
			want:      []core.HostTunnelOpts{{Ports: []core.PortForward{tcp(1053, 53), udp(1053, 53)}}},
		},
		{
			name: "backend ambiguity is across services regardless of protocol",
			services: []startServicePorts{
				{uri: "dns-tcp", declared: []core.PortForward{tcp(53, 53)}},
				{uri: "dns-udp", declared: []core.PortForward{udp(53, 53)}},
			},
			overrides: []string{"1053:53"},
			wantErr:   "service port 53 is exposed by multiple selected services",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			overrides, err := parseStartPortOverrides(tc.overrides)
			require.NoError(t, err)
			got, err := startServicePortMappings(tc.services, overrides)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}
