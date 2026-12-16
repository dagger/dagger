package core

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUnixSocketEndpointName(t *testing.T) {
	t.Parallel()
	for path, want := range map[string]string{
		"/run/docker.sock":     "docker",
		"/var/run/docker.sock": "docker",
		"/run/my.api.sock":     "my-api",
		"/run/Docker_1.sock":   "docker-1",
		"/run/podman":          "podman",
		"/run/.sock":           "sock",
		"/run/__.sock":         "unix",
		"/run/-a-.sock":        "a",
	} {
		require.Equal(t, want, UnixSocketEndpointName(path), path)
		require.NoError(t, ValidateEndpointName(UnixSocketEndpointName(path)), path)
	}
}

func TestValidateEndpointName(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"a", "tcp-80", "0", "a-b-c", strings.Repeat("a", 63)} {
		require.NoError(t, ValidateEndpointName(name), name)
	}
	for _, name := range []string{"", "A", "-a", "a-", "a_b", "a.b", "a b", strings.Repeat("a", 64)} {
		require.Error(t, ValidateEndpointName(name), name)
	}
}

func TestAppProtocolPort(t *testing.T) {
	t.Parallel()
	for proto, want := range map[string]int{"http": 80, "HTTP": 80, "https": 443, "postgresql": 5432, "ssh": 22} {
		port, ok := AppProtocolPort(proto)
		require.True(t, ok, proto)
		require.Equal(t, want, port, proto)
	}
	for _, proto := range []string{"", "no-such-protocol"} {
		_, ok := AppProtocolPort(proto)
		require.False(t, ok, proto)
	}
}

func TestServiceEndpointDefaults(t *testing.T) {
	t.Parallel()
	tcp := NewServiceEndpoint(&Socket{Kind: SocketKindServiceTCP, Port: 80})
	require.Equal(t, ForwardLevelAnyProtocol, tcp.ForwardLevel)
	require.Equal(t, 80, *tcp.EffectiveTCPPort())
	require.Nil(t, tcp.UnixPath)

	udp := NewServiceEndpoint(&Socket{Kind: SocketKindServiceUDP, Port: 53})
	require.Equal(t, ForwardLevelIP, udp.ForwardLevel)
	require.Nil(t, udp.EffectiveTCPPort())

	unix := NewServiceEndpoint(&Socket{Kind: SocketKindServiceUnix, Path: "/run/docker.sock"})
	require.Equal(t, "/run/docker.sock", *unix.UnixPath)
	require.Nil(t, unix.EffectiveTCPPort())

	stdio := NewServiceEndpoint(&Socket{Kind: SocketKindStdioServer})
	require.Nil(t, stdio.EffectiveTCPPort())
	require.Nil(t, stdio.UnixPath)

	// The endpoint keeps a copy of the socket.
	sock := &Socket{Kind: SocketKindServiceTCP, Port: 80}
	ep := NewServiceEndpoint(sock)
	sock.Port = 81
	require.Equal(t, 80, ep.Socket.Port)

	// Clone copies the pointers.
	cp := tcp.Clone()
	*cp.TCPPort = 81
	require.Equal(t, 80, *tcp.TCPPort)
}

func TestServiceEndpointEffectiveTCPPort(t *testing.T) {
	t.Parallel()
	stdio := NewServiceEndpoint(&Socket{Kind: SocketKindStdioServer})
	stdio.AppProtocol = "http"
	require.Equal(t, 80, *stdio.EffectiveTCPPort())
	stdio.TCPPort = new(int)
	require.Equal(t, 0, *stdio.EffectiveTCPPort())
	stdio.TCPPort = nil
	stdio.TCPRemoved = true
	require.Nil(t, stdio.EffectiveTCPPort())
}

// TestServiceEndpointValidate covers the checks that need no container. The
// integration tests cover the ports of a container.
func TestServiceEndpointValidate(t *testing.T) {
	t.Parallel()
	intp := func(i int) *int { return &i }
	strp := func(s string) *string { return &s }
	tcp := func() *ServiceEndpoint { return NewServiceEndpoint(&Socket{Kind: SocketKindServiceTCP, Port: 80}) }
	stdio := func() *ServiceEndpoint { return NewServiceEndpoint(&Socket{Kind: SocketKindStdioServer}) }
	unix := func() *ServiceEndpoint {
		return NewServiceEndpoint(&Socket{Kind: SocketKindServiceUnix, Path: "/run/x.sock"})
	}

	for name, tc := range map[string]struct {
		ep  *ServiceEndpoint
		err string
	}{
		"tcp default":   {tcp(), ""},
		"unix default":  {unix(), ""},
		"stdio default": {stdio(), ""},
		"tcp any port": {func() *ServiceEndpoint {
			e := tcp()
			e.ForwardLevel = ForwardLevelTCPAnyPort
			e.TCPPort = intp(81)
			return e
		}(), ""},
		"tcp any port no port": {func() *ServiceEndpoint { e := stdio(); e.ForwardLevel = ForwardLevelTCPAnyPort; return e }(), "needs a TCP port"},
		"tcp any port unix": {func() *ServiceEndpoint {
			e := tcp()
			e.ForwardLevel = ForwardLevelTCPAnyPort
			e.UnixPath = strp("/x")
			return e
		}(), "unix"},
		"same port": {func() *ServiceEndpoint { e := tcp(); e.ForwardLevel = ForwardLevelTCPSamePort; return e }(), ""},
		"same port other port": {func() *ServiceEndpoint {
			e := tcp()
			e.ForwardLevel = ForwardLevelTCPSamePort
			e.TCPPort = intp(81)
			return e
		}(), "TCP port of the server"},
		"same port random": {func() *ServiceEndpoint {
			e := stdio()
			e.ForwardLevel = ForwardLevelTCPSamePort
			e.TCPPort = intp(0)
			return e
		}(), "random port"},
		"same port stdio": {func() *ServiceEndpoint {
			e := stdio()
			e.ForwardLevel = ForwardLevelTCPSamePort
			e.TCPPort = intp(7000)
			return e
		}(), ""},
		"udp any protocol": {func() *ServiceEndpoint {
			e := NewServiceEndpoint(&Socket{Kind: SocketKindServiceUDP, Port: 53})
			e.ForwardLevel = ForwardLevelAnyProtocol
			return e
		}(), "UDP"},
		"ip stdio": {func() *ServiceEndpoint {
			e := stdio()
			e.ForwardLevel = ForwardLevelIP
			e.TCPPort = intp(7000)
			return e
		}(), "only a port of a container"},
		"ip unix with tcp port": {func() *ServiceEndpoint {
			e := unix()
			e.UnixPath = nil
			e.ForwardLevel = ForwardLevelIP
			e.TCPPort = intp(80)
			return e
		}(), "only a port of a container"},
	} {
		err := tc.ep.Validate()
		if tc.err == "" {
			require.NoError(t, err, name)
		} else {
			require.ErrorContains(t, err, tc.err, name)
		}
	}
}

func TestExposedUnixSocketLabels(t *testing.T) {
	t.Parallel()
	ctr := &Container{ImageRef: "example.org/service:latest"}
	require.NoError(t, ctr.WithExposedUnixSocket("/run/docker.sock", false))
	require.Empty(t, ctr.ImageRef)
	require.Equal(t, map[string]string{"docker": "/run/docker.sock"}, ctr.ExposedUnixSockets())
	require.Equal(t, "/run/docker.sock", ctr.Config.Labels["io.dagger.unix-socket.docker"])

	// The same path again is no change.
	require.NoError(t, ctr.WithExposedUnixSocket("/run/docker.sock", false))
	require.Len(t, ctr.ExposedUnixSockets(), 1)

	// Another path with the same name fails.
	require.ErrorContains(t, ctr.WithExposedUnixSocket("/var/docker.sock", false), `same endpoint name "docker"`)

	require.NoError(t, ctr.WithExposedUnixSocket("/run/api.sock", false))
	require.Len(t, ctr.ExposedUnixSockets(), 2)

	// Remove.
	require.NoError(t, ctr.WithExposedUnixSocket("/run/docker.sock", true))
	require.Equal(t, map[string]string{"api": "/run/api.sock"}, ctr.ExposedUnixSockets())

	// Other labels stay.
	ctr.Config.Labels["other"] = "x"
	require.NoError(t, ctr.WithExposedUnixSocket("/run/api.sock", true))
	require.Equal(t, map[string]string{"other": "x"}, ctr.Config.Labels)
}

func TestServiceEndpointPayloadRoundTrip(t *testing.T) {
	t.Parallel()
	port := 8080
	path := "/tmp/x.sock"
	payload := persistedServiceEndpointPayload{
		Socket:       persistedSocketPayload{Kind: SocketKindServiceTCP, ServiceResultID: 7, Port: 80},
		AppProtocol:  "http",
		TCPPort:      &port,
		TCPRemoved:   false,
		UnixPath:     &path,
		ForwardLevel: ForwardLevelTCPAnyPort,
	}
	raw, err := json.Marshal(persistedNamedEndpoint{Name: "web", Endpoint: payload})
	require.NoError(t, err)
	var back persistedNamedEndpoint
	require.NoError(t, json.Unmarshal(raw, &back))
	require.Equal(t, "web", back.Name)
	require.Equal(t, payload, back.Endpoint)

	// A random port (0) is kept: it is not "no port".
	zero := 0
	payload.TCPPort = &zero
	raw, err = json.Marshal(payload)
	require.NoError(t, err)
	var backZero persistedServiceEndpointPayload
	require.NoError(t, json.Unmarshal(raw, &backZero))
	require.NotNil(t, backZero.TCPPort)
	require.Equal(t, 0, *backZero.TCPPort)
}

func TestPortForwardFrontendZero(t *testing.T) {
	t.Parallel()
	zero, other := 0, 8000
	// The Go SDK always sends a frontend: 0 is not set.
	require.Equal(t, 9001, PortForward{Backend: 9001, Frontend: &zero}.FrontendOrBackendPort())
	require.Equal(t, 9001, PortForward{Backend: 9001}.FrontendOrBackendPort())
	require.Equal(t, 8000, PortForward{Backend: 9001, Frontend: &other}.FrontendOrBackendPort())
	ep := NewServiceEndpoint(&Socket{Kind: SocketKindHostIP, PortForwardVal: PortForward{Backend: 9001, Frontend: &zero}})
	require.Equal(t, 9001, *ep.EffectiveTCPPort())
}

func TestHostSocketPayloadKeepsURLAndClient(t *testing.T) {
	t.Parallel()
	frontend := 9000
	sock := &Socket{
		Kind:           SocketKindHostIP,
		PortForwardVal: PortForward{Backend: 8000, Frontend: &frontend, Protocol: NetworkProtocolTCP},
		URLVal:         "tcp://localhost:8000",
		SourceClientID: "client-a",
	}
	payload, err := encodeSocketPayload(nil, sock)
	require.NoError(t, err)
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	var back persistedSocketPayload
	require.NoError(t, json.Unmarshal(raw, &back))
	decoded, err := decodeSocketPayload(t.Context(), nil, back)
	require.NoError(t, err)
	require.Equal(t, sock.URLVal, decoded.URLVal)
	require.Equal(t, sock.SourceClientID, decoded.SourceClientID)
	require.Equal(t, sock.PortForwardVal, decoded.PortForwardVal)
}

func TestWithServiceEndpointsHostname(t *testing.T) {
	t.Parallel()
	eps := []NamedEndpoint{{Name: "a", Endpoint: NewServiceEndpoint(&Socket{Kind: SocketKindStdioServer})}}
	// The host name of a container parent stays with the container.
	require.Empty(t, WithServiceEndpoints(&Service{CustomHostname: "web"}, eps).CustomHostname)
	// A composite parent keeps its host name.
	require.Equal(t, "app", WithServiceEndpoints(&Service{Composite: true, CustomHostname: "app"}, eps).CustomHostname)
}
