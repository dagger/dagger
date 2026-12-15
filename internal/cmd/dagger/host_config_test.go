package daggercmd

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/client"
)

const (
	hostA = "X2FP7MZOX4FBVXKHD63OCCV6EE"
	hostB = "AAAAAAAAAAAAAAAAAAAAAAAAAA"
)

func TestHostConfig(t *testing.T) {
	data := []byte(fmt.Sprintf(`
[engine]
leave_old_engines = true
[[share]]
with = %q
allow = ["op", "files"]
[[share]]
with = %q
allow = ["files", "docker"]
[[route]]
match = "env"
to = %q
[[route]]
match = "git"
to = %q
`, hostA, hostB, hostB, hostB))
	cfg, err := parseHostConfig(data)
	require.NoError(t, err)
	require.Equal(t, engine.HostResources{"docker", "files", "op"}, cfg.offered())
	require.Equal(t, engine.HostResources{"op", "files"}, cfg.access[hostA])
	path := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("DAGGER_CONFIG", path)
	params := client.Params{}
	require.NoError(t, applyHostClientParams(&params))
	require.Empty(t, params.SharedHost)
	require.NoError(t, os.WriteFile(path, data, 0600))
	require.NoError(t, applyHostClientParams(&params))
	require.Equal(t, hostB, params.SharedHost)
	require.Equal(t, engine.HostResources{"env", "git"}, params.SharedHostParts)

	provider := client.Params{OnGuestCall: (&holderConsole{}).onGuestCall}
	require.NoError(t, applyHostClientParams(&provider))
	require.Empty(t, provider.SharedHost)
}

func TestHostConfigInvalid(t *testing.T) {
	for _, rule := range []string{
		"[[share]]\nwith='ci'\nallow=['op']",
		"[[share]]\nwith='" + hostA + "'\nallow=[]",
		"[[share]]\nwith='" + hostA + "'\nallow=['mystery']",
		"[[share]]\nwith='" + hostA + "'\nallow=['op']\nunrecognized=true",
		"[[route]]\nmatch='op'\nto='studio'",
		"[[route]]\nmatch='envv'\nto='" + hostA + "'",
		"[[route]]\nmatch='env'\nto='" + hostA + "'\n[[route]]\nmatch='git'\nto='" + hostB + "'",
		"[[route]]\nmatch='env'\nto=",
	} {
		_, err := parseHostConfig([]byte(rule))
		require.Error(t, err, rule)
	}
}

func TestHostShareApproval(t *testing.T) {
	var log bytes.Buffer
	console := &holderConsole{access: engine.HostAccess{hostA: {"op"}, hostB: {"docker"}}, hosts: map[string]*guestHost{}, out: &log}
	call := engine.GuestCall{Host: "runner", HostID: hostA, Part: engine.HostPartSecrets, Provider: "op"}
	require.NoError(t, console.onGuestCall(t.Context(), call))
	require.Contains(t, log.String(), hostA)
	call.Host, call.HostID = hostB, ""
	require.Error(t, console.onGuestCall(t.Context(), call))

	// Two hosts with the same name need separate approvals.
	console = &holderConsole{hosts: map[string]*guestHost{}, out: &log, in: bufio.NewReader(strings.NewReader("y\nn\n"))}
	call.Host, call.HostID = "runner", hostA
	require.NoError(t, console.onGuestCall(t.Context(), call))
	require.NoError(t, console.onGuestCall(t.Context(), call))
	call.HostID = hostB
	require.Error(t, console.onGuestCall(t.Context(), call))
	require.Contains(t, log.String(), "Allow host "+hostB)
}
