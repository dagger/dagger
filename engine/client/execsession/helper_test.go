package execsession

import (
	"bytes"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/dagger/dagger/engine"
	"github.com/stretchr/testify/require"
)

// An unauthenticated helper must never signal that guest files are available.
func TestGuestHelperHandshake(t *testing.T) {
	requests := make(chan *http.Request, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r
		http.Error(w, "lease ended", http.StatusUnauthorized)
	}))
	defer server.Close()
	t.Setenv("DAGGER_SESSION_PORT", strconv.Itoa(server.Listener.Addr().(*net.TCPAddr).Port))
	t.Setenv("DAGGER_SESSION_TOKEN", "lease-token")
	t.Setenv(engine.NestedClientIDEnv, "guest-helper")
	var ready bytes.Buffer
	err := Serve(t.Context(), &ready)
	require.ErrorContains(t, err, "401")
	require.Empty(t, ready.String())
	req := <-requests
	user, password, ok := req.BasicAuth()
	require.True(t, ok)
	require.Equal(t, "lease-token", user)
	require.Empty(t, password)
	require.Equal(t, engine.SessionAttachablesEndpoint, req.URL.Path)
	require.NotEmpty(t, req.Header.Values(engine.SessionMethodNameMetaKey))
}
