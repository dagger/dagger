package daggercmd

import (
	"net/url"
	"testing"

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
