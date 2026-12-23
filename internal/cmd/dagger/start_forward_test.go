package daggercmd

import (
	"testing"

	"dagger.io/dagger/core"
	"github.com/dagger/dagger/core/workspace"
	"github.com/stretchr/testify/require"
)

func TestParseStartForward(t *testing.T) {
	for _, tc := range []struct {
		rule string
		want startForward
	}{
		{"8080:80", startForward{port: 8080, endpoint: "80"}},
		{"0:http", startForward{endpoint: "http"}},
		{"127.0.0.1:8080:http", startForward{host: "127.0.0.1", port: 8080, endpoint: "http"}},
		{"[::1]:0:http", startForward{host: "::1", endpoint: "http"}},
		{"/tmp/web:dev.sock:http", startForward{path: "/tmp/web:dev.sock", endpoint: "http"}},
	} {
		got, err := parseStartForward(tc.rule)
		require.NoError(t, err)
		require.Equal(t, tc.want, got)
	}
	for _, rule := range []string{"", ":http", "8080:", "8080", "-1:http", "65536:80", "localhost:abc:http", "relative.sock:http", "unix://1234:http"} {
		_, err := parseStartForward(rule)
		require.Error(t, err, rule)
	}
}

func TestStartForwardResolution(t *testing.T) {
	port := 80
	targets := []startTarget{{uri: "web", path: "web", endpoints: []startEndpoint{
		{Name: "http", TCPPort: &port, ForwardLevel: core.ForwardLevelAnyProtocol},
		{Name: "admin", ForwardLevel: core.ForwardLevelAnyProtocol},
		{Name: "raw", TCPPort: &port, ForwardLevel: core.ForwardLevelIp},
	}}}
	_, b, err := resolveStartForward(targets, "0:80")
	require.NoError(t, err)
	require.Equal(t, "http", b.ep.Name)
	_, b, err = resolveStartForward(targets, "8081:admin")
	require.NoError(t, err)
	require.Equal(t, "admin", b.ep.Name)
	_, _, err = resolveStartForward(targets, "80:raw")
	require.ErrorContains(t, err, "IP")
	_, _, err = resolveStartForward(targets, "0:missing")
	require.ErrorContains(t, err, "no matching")
	for _, rule := range []string{"0:80", "0:http"} {
		_, _, err = resolveStartForward(append(targets, targets[0]), rule)
		require.ErrorContains(t, err, "ambiguous")
	}
	targets[0].endpoints[0].ForwardLevel = core.ForwardLevelTcpAnyPort
	_, _, err = resolveStartForward(targets, "/tmp/web.sock:http")
	require.ErrorContains(t, err, "requires TCP")
	targets[0].endpoints[0].ForwardLevel = core.ForwardLevelTcpSamePort
	_, _, err = resolveStartForward(targets, "0:http")
	require.ErrorContains(t, err, "same TCP port")
	_, _, err = resolveStartForward(targets, "80:http")
	require.NoError(t, err)
}

func TestStartForwardOverrides(t *testing.T) {
	port := 8080
	cfg := &workspace.Config{
		Modules:  map[string]workspace.ModuleEntry{"shop": {Main: true}},
		Forwards: map[string][]string{"shop:web": {"3000:http", "9090:metrics"}},
	}
	targets := []startTarget{{uri: "web", path: "web", endpoints: []startEndpoint{{Name: "http", TCPPort: &port}, {Name: "metrics"}}}}

	err := configureStartForwards(cfg, targets, []string{"4000:8080", "0:http"})
	require.NoError(t, err)
	rules := targets[0].forwards
	require.Len(t, rules, 3)
	require.Equal(t, "metrics", rules[2].ep.Name)
	require.Equal(t, 9090, rules[2].port)
	require.Equal(t, 4000, rules[0].port)
	require.Equal(t, 0, rules[1].port)

	cfg.Forwards = nil
	cfg.Ports = map[string]workspace.PortMapping{"3000": {BackendService: "shop:web", BackendPort: 8080}}
	targets[0].forwards = nil
	require.NoError(t, configureStartForwards(cfg, targets, []string{"4000:http"}))
	require.Len(t, targets[0].forwards, 1)
	require.Equal(t, 4000, targets[0].forwards[0].port)
}

func TestStartForwardDefaults(t *testing.T) {
	cfg := &workspace.Config{
		Ports:    map[string]workspace.PortMapping{"invalid": {BackendService: "other", BackendPort: 80}},
		Forwards: map[string][]string{"shop:web": {"3000:http"}},
	}
	rules, err := startDefaults(cfg, "shop/web")
	require.NoError(t, err)
	require.Equal(t, []string{"3000:http"}, rules)
	cfg.Ports["3001"] = workspace.PortMapping{BackendService: "shop:web", BackendPort: 80}
	_, err = startDefaults(cfg, "shop/web")
	require.ErrorContains(t, err, "multiple forwarding configurations")
}
