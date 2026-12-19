package daggercmd

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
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

func TestMacSetupHostOnly(t *testing.T) {
	root := testRootCommand()
	args := []string{"mac", "setup", "--xcode", "16.4"}
	cmd, _, err := root.Find(args)
	require.NoError(t, err)
	require.True(t, commandHasCapability(cmd, mayCallEngine))
	require.True(t, commandHasCapability(cmd, mayRenderPipeline))
	require.False(t, commandHasCapability(cmd, maySelectWorkspace))
	require.False(t, commandHasCapability(cmd, maySelectProviders))
	require.Error(t, validateFlagCapabilities(root, append(args, "--mac-provider=unix:///other.sock")))

	t.Setenv("DAGGER_MAC_HOST", "studio")
	require.ErrorContains(t, cmd.RunE(cmd, nil), "DAGGER_MAC_HOST unset")
	t.Setenv("DAGGER_MAC_HOST", "")
	t.Setenv("DAGGER_SESSION_PORT", "1234")
	require.ErrorContains(t, cmd.RunE(cmd, nil), "directly on an Apple silicon Mac")
}

func TestMacSetupChecksLiveVM(t *testing.T) {
	for _, test := range []struct{ version, program string }{
		{"", "/usr/bin/sw_vers"},
		{"16.4", "/usr/bin/xcodebuild"},
	} {
		t.Run(test.program, func(t *testing.T) {
			dag, err := dagger.Connect(t.Context(), dagger.WithConn(agentTestConn{do: func(req *http.Request) (*http.Response, error) {
				var query dagger.Request
				require.NoError(t, json.NewDecoder(req.Body).Decode(&query))
				require.Contains(t, query.Query, test.program)
				require.Contains(t, query.Query, "noCache:true")
				require.Contains(t, query.Query, "disableDaggerInDagger:true")
				if test.version != "" {
					require.Contains(t, query.Query, `xcodeVersion:"16.4"`)
					require.Contains(t, query.Query, `"-version"`)
				} else {
					require.NotContains(t, query.Query, "xcodeVersion")
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"data":{"mac":{"withExec":{"stdout":"version"}}}}`)),
				}, nil
			}}))
			require.NoError(t, err)
			defer dag.Close()
			output, err := checkMacSetup(t.Context(), core.NewQuery(dag), test.version)
			require.NoError(t, err)
			require.Equal(t, "version", output)
		})
	}
}
