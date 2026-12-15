package engineconn

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
)

func FromSessionEnv() (EngineConn, bool, error) {
	return fromSessionEnv(&Config{})
}

func fromSessionEnv(cfg *Config) (EngineConn, bool, error) {
	portStr, ok := os.LookupEnv("DAGGER_SESSION_PORT")
	if !ok {
		return nil, false, nil
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return nil, false, fmt.Errorf("invalid port in DAGGER_SESSION_PORT: %w", err)
	}

	sessionToken := os.Getenv("DAGGER_SESSION_TOKEN")
	if sessionToken == "" {
		return nil, false, fmt.Errorf("DAGGER_SESSION_TOKEN must be set when using DAGGER_SESSION_PORT")
	}

	if cfg.Workdir != "" {
		return nil, false, fmt.Errorf("cannot configure workdir for existing session (please use --workdir or host.directory with absolute paths instead)")
	}

	// Keep the delegated client when no options were requested. Otherwise
	// give this connection its own identity, shared by all its requests.
	var metadata string
	if cfg.Workspace != "" || cfg.LoadWorkspaceModules || cfg.VersionOverride != "" || len(cfg.ExtraModules) > 0 {
		data, err := json.Marshal(struct {
			ClientID             string        `json:"client_id"`
			Workspace            string        `json:"workspace,omitempty"`
			LoadWorkspaceModules bool          `json:"load_workspace_modules,omitempty"`
			ClientVersion        string        `json:"client_version,omitempty"`
			ExtraModules         []ExtraModule `json:"extra_modules,omitempty"`
		}{
			ClientID:             rand.Text(),
			Workspace:            cfg.Workspace,
			LoadWorkspaceModules: cfg.LoadWorkspaceModules,
			ClientVersion:        cfg.clientVersion(),
			ExtraModules:         cfg.ExtraModules,
		})
		if err != nil {
			return nil, false, err
		}
		metadata = base64.StdEncoding.EncodeToString(data)
	}

	httpClient := defaultHTTPClient(&ConnectParams{
		Port:         port,
		SessionToken: sessionToken,
	})

	return &sessionEnvConn{
		Client:   httpClient,
		metadata: metadata,
		host:     fmt.Sprintf("127.0.0.1:%d", port),
	}, true, nil
}

type sessionEnvConn struct {
	*http.Client
	host     string
	metadata string
}

func (c *sessionEnvConn) Do(req *http.Request) (*http.Response, error) {
	if c.metadata != "" {
		req = req.Clone(req.Context())
		req.Header.Set("X-Dagger-Client-Metadata", c.metadata)
	}
	return c.Client.Do(req)
}

func (c *sessionEnvConn) Host() string {
	return c.host
}

func (c *sessionEnvConn) Close() error {
	return nil
}
