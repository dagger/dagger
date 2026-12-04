package daggercmd

import (
	"bytes"
	"net/url"
	"strings"
	"testing"

	"github.com/dagger/dagger/engine/session/mac"
	"github.com/stretchr/testify/require"
)

func TestMacDesktopURL(t *testing.T) {
	target, err := macDesktopURL("127.0.0.1:5900", "dagger")
	require.NoError(t, err)
	require.Equal(t, "vnc://dagger@127.0.0.1:5900", target)

	target, err = macDesktopURL("127.0.0.1:5900", "")
	require.NoError(t, err)
	require.Equal(t, "vnc://127.0.0.1:5900", target)

	target, err = macDesktopURL("127.0.0.1:5900", "user:other@host")
	require.NoError(t, err)
	parsed, err := url.Parse(target)
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1:5900", parsed.Host)
	require.Equal(t, "user:other@host", parsed.User.Username())
	_, hasPassword := parsed.User.Password()
	require.False(t, hasPassword)

	for _, endpoint := range []string{
		"localhost:5900", "127.0.0.1:0", "127.0.0.1:65536", "example.test:5900",
		"[::1]:5900", "127.0.0.1:5900/path", "vnc://127.0.0.1:5900",
	} {
		_, err := macDesktopURL(endpoint, "dagger")
		require.Error(t, err, endpoint)
	}
}

func TestMacDesktopCommandSupportsEngineFlags(t *testing.T) {
	cmd := newMacCommand()
	desktop, _, err := cmd.Find([]string{"desktop"})
	require.NoError(t, err)
	require.True(t, commandHasCapability(desktop, mayCallEngine))
	require.True(t, commandHasCapability(desktop, mayRenderPipeline))
}

func TestMacStatusPrintsOwnerAndUnknownCount(t *testing.T) {
	count := 1
	inventory := mac.AllocationInventory{Allocations: []mac.AllocationStatus{
		{Provider: "ssh", Name: "builder", State: "active", Mode: "exclusive", ActiveOperations: &count, TraceIDs: []string{"aa77bb22cc33dd44aa77bb22cc33dd44"}},
		{Provider: "lume", Name: "vm", State: "unknown"},
	}}
	var out bytes.Buffer
	require.NoError(t, printMacInventory(&out, inventory))
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	require.Len(t, lines, 3)
	require.Equal(t, []string{"ssh", "builder", "active", "exclusive", "1", "-", inventory.Allocations[0].TraceIDs[0]}, strings.Fields(lines[1]))
	require.Equal(t, []string{"lume", "vm", "unknown", "-", "-", "-", "-"}, strings.Fields(lines[2]))
}
