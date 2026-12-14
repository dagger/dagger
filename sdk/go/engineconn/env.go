package engineconn

import (
	"fmt"
	"net/http"
	"os"
	"strconv"
)

func FromSessionEnv() (EngineConn, bool, error) {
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

	params := &ConnectParams{
		Port:         port,
		SessionToken: sessionToken,
	}
	return &sessionEnvConn{
		Client:  defaultHTTPClient(params),
		streams: streamHTTPClient(params),
		host:    fmt.Sprintf("127.0.0.1:%d", port),
	}, true, nil
}

type sessionEnvConn struct {
	*http.Client
	streams *http.Client
	host    string
}

func (c *sessionEnvConn) DoStream(req *http.Request) (*http.Response, error) {
	return c.streams.Do(req)
}

func (c *sessionEnvConn) Host() string {
	return c.host
}

func (c *sessionEnvConn) Close() error {
	return nil
}
