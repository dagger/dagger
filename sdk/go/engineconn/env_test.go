package engineconn

import (
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInheritedSessionOptions(t *testing.T) {
	headers := make(chan http.Header, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers <- r.Header
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	t.Setenv("DAGGER_SESSION_PORT", strconv.Itoa(server.Listener.Addr().(*net.TCPAddr).Port))
	t.Setenv("DAGGER_SESSION_TOKEN", "secret")

	query := func(conn EngineConn) string {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/query", nil)
		require.NoError(t, err)
		resp, err := conn.Do(req)
		require.NoError(t, err)
		resp.Body.Close()
		h := <-headers
		require.Equal(t, "Basic "+base64.StdEncoding.EncodeToString([]byte("secret:")), h.Get("Authorization"))
		return h.Get("X-Dagger-Client-Metadata")
	}
	connect := func(cfg *Config) EngineConn {
		t.Helper()
		conn, err := Get(t.Context(), cfg)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, conn.Close()) })
		return conn
	}

	require.Empty(t, query(connect(&Config{})))
	_, err := Get(t.Context(), &Config{Workdir: "/tmp"})
	require.ErrorContains(t, err, "cannot configure workdir")

	decode := func(header string) map[string]any {
		t.Helper()
		data, err := base64.StdEncoding.DecodeString(header)
		require.NoError(t, err)
		var md map[string]any
		require.NoError(t, json.Unmarshal(data, &md))
		return md
	}
	_, err = Get(t.Context(), &Config{ExtraModules: []ExtraModule{{}}})
	require.ErrorContains(t, err, "module ref")
	modules := decode(query(connect(&Config{ExtraModules: []ExtraModule{{Ref: "./foo", Name: "bar"}}})))
	require.Equal(t, []any{map[string]any{"ref": "./foo", "name": "bar"}}, modules["extra_modules"])
	require.NotContains(t, modules, "load_workspace_modules")

	defaults := decode(query(connect(&Config{LoadWorkspaceModules: true})))
	require.Equal(t, CLIVersion, defaults["client_version"])

	cfg := &Config{Workspace: "github.com/acme/ws", LoadWorkspaceModules: true, VersionOverride: "v0.21.7"}
	conn := connect(cfg)
	header := query(conn)
	require.Equal(t, header, query(conn))
	require.NotEqual(t, header, query(connect(cfg)))
	md := decode(header)
	require.NotEmpty(t, md["client_id"])
	require.Equal(t, cfg.Workspace, md["workspace"])
	require.Equal(t, true, md["load_workspace_modules"])
	require.Equal(t, cfg.VersionOverride, md["client_version"])
}
