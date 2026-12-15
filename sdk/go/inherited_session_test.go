package dagger

import (
	"encoding/json"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"dagger.io/dagger/engineconn"
	"github.com/stretchr/testify/require"
)

// inheritSession runs the test against a real CLI proxy, as in dagger api with-session.
func inheritSession(t *testing.T, args ...string) {
	t.Helper()
	cli := os.Getenv("_EXPERIMENTAL_DAGGER_CLI_BIN")
	if cli == "" {
		t.Skip("requires _EXPERIMENTAL_DAGGER_CLI_BIN")
	}
	cmd := exec.Command(cli, append([]string{"session", "--silent"}, args...)...)
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "DAGGER_SESSION_PORT=") && !strings.HasPrefix(entry, "DAGGER_SESSION_TOKEN=") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		stdin.Close()
		require.NoError(t, cmd.Wait())
	})
	var params engineconn.ConnectParams
	require.NoError(t, json.NewDecoder(stdout).Decode(&params))
	t.Setenv("DAGGER_SESSION_PORT", strconv.Itoa(params.Port))
	t.Setenv("DAGGER_SESSION_TOKEN", params.SessionToken)
}

func TestInheritedSessionVersion(t *testing.T) {
	const parent = "v0.21.7"
	inheritSession(t, "--version", parent)
	version := func(opts ...ClientOpt) string {
		t.Helper()
		c, err := Connect(t.Context(), opts...)
		require.NoError(t, err)
		defer c.Close()
		var data struct {
			Version string `json:"__schemaVersion"`
		}
		err = c.Do(t.Context(), &Request{Query: "{__schemaVersion}"}, &Response{Data: &data})
		require.NoError(t, err)
		return data.Version
	}
	require.Equal(t, parent, version())
	require.Equal(t, "v"+strings.TrimPrefix(engineconn.CLIVersion, "v"), version(WithWorkspace(".")))
	require.Equal(t, "v0.21.6", version(WithVersionOverride("v0.21.6")))
	require.Equal(t, parent, version())
}
