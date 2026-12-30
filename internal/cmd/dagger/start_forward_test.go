package daggercmd

import (
	"fmt"
	"testing"

	"dagger.io/dagger/core"
	"github.com/dagger/dagger/core/workspace"
	"github.com/stretchr/testify/require"
)

func TestStartForwardResolution(t *testing.T) {
	port := 80
	targets := []startTarget{{uri: "web", path: "web", endpoints: []startEndpoint{
		{Name: "http", TCPPort: &port, ForwardLevel: core.ForwardLevelAnyProtocol},
		{Name: "1234", ForwardLevel: core.ForwardLevelAnyProtocol},
		{Name: "raw", TCPPort: &port, ForwardLevel: core.ForwardLevelIp},
	}}}
	for _, rule := range []string{"80", "80:", "-1:http", "65536:80", "/tmp/web.sock:http"} {
		_, _, err := resolveStartForward(targets, rule)
		require.ErrorContains(t, err, "HOST_PORT:ENDPOINT", rule)
	}
	_, b, err := resolveStartForward(targets, "0:80")
	require.NoError(t, err)
	require.Equal(t, "http", b.ep.Name)
	_, b, err = resolveStartForward(targets, "8081:1234")
	require.NoError(t, err)
	require.Equal(t, "1234", b.ep.Name)
	_, _, err = resolveStartForward(targets, "80:raw")
	require.ErrorContains(t, err, "IP")
	_, _, err = resolveStartForward(targets, "0:missing")
	require.ErrorContains(t, err, "no matching")
	for _, rule := range []string{"0:80", "0:http"} {
		_, _, err = resolveStartForward(append(targets, targets[0]), rule)
		require.ErrorContains(t, err, "ambiguous")
	}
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
	var got []string
	for _, f := range targets[0].forwards {
		got = append(got, fmt.Sprintf("%d:%s", f.port, f.ep.Name))
	}
	require.ElementsMatch(t, []string{"4000:http", "0:http", "9090:metrics"}, got)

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

func TestStartForwardEmptyList(t *testing.T) {
	cfg := &workspace.Config{Forwards: map[string][]string{"web": {}}}
	port := 80
	targets := []startTarget{{path: "web", endpoints: []startEndpoint{{Name: "http", TCPPort: &port}}}}
	require.ErrorContains(t, configureStartForwards(cfg, targets, nil), "no endpoints")
}
