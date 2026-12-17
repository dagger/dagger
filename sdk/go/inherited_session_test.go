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

func TestExtraModule(t *testing.T) {
	if os.Getenv("_EXPERIMENTAL_DAGGER_CLI_BIN") == "" {
		t.Skip("requires _EXPERIMENTAL_DAGGER_CLI_BIN")
	}
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("dagger.toml", nil, 0o600))
	require.NoError(t, os.Mkdir("tool", 0o700))
	require.NoError(t, os.WriteFile("tool/dagger.json", []byte(`{"name":"tool","sdk":{"source":"dang"},"engineVersion":"v1.0.0-beta.31"}`), 0o600))
	require.NoError(t, os.WriteFile("tool/main.dang", []byte(`type Tool {
  pub hello: String! { "hello" }
}`), 0o600))
	ctx := t.Context()
	check := func(t *testing.T) {
		t.Helper()
		c, err := Connect(ctx, WithExtraModule(ExtraModule{Ref: "./tool", Name: "sample"}))
		require.NoError(t, err)
		defer c.Close()
		var data struct{ Sample struct{ Hello string } }
		err = c.Do(ctx, &Request{Query: "{sample{hello}}"}, &Response{Data: &data})
		require.NoError(t, err)
		require.Equal(t, "hello", data.Sample.Hello)
	}
	t.Run("standalone", func(t *testing.T) {
		t.Setenv("DAGGER_SESSION_PORT", "")
		require.NoError(t, os.Unsetenv("DAGGER_SESSION_PORT"))
		check(t)
	})
	t.Run("inherited", func(t *testing.T) {
		inheritSession(t)
		check(t)
		parent, err := Connect(ctx)
		require.NoError(t, err)
		defer parent.Close()
		var data struct {
			Query struct{ Fields []struct{ Name string } } `json:"__type"`
		}
		err = parent.Do(ctx, &Request{Query: `{__type(name:"Query"){fields{name}}}`}, &Response{Data: &data})
		require.NoError(t, err)
		require.NotEmpty(t, data.Query.Fields)
		for _, field := range data.Query.Fields {
			require.NotEqual(t, "sample", field.Name)
		}
	})
}
