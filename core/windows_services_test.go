package core

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWindowsRelayRoutes(t *testing.T) {
	dials := 0
	relay := windowsRelay{routes: []windowsRoute{func(context.Context) (net.Conn, error) {
		dials++
		local, service := net.Pipe()
		go func() {
			defer service.Close()
			b := make([]byte, 4)
			if _, err := io.ReadFull(service, b); err == nil {
				_, _ = service.Write(b)
			}
		}()
		return local, nil
	}}}
	for _, path := range []string{"/1", "/-1", "/terminal", "/resize", "/127.0.0.1:80", "/0/1"} {
		res := httptest.NewRecorder()
		relay.ServeHTTP(res, httptest.NewRequest(http.MethodPost, path, nil))
		require.Equal(t, http.StatusNotFound, res.Code, path)
	}
	require.Zero(t, dials)
	res := httptest.NewRecorder()
	relay.ServeHTTP(res, httptest.NewRequest(http.MethodPost, "/0", strings.NewReader("ping")))
	require.Equal(t, http.StatusOK, res.Code)
	require.Equal(t, "ping", res.Body.String())
	require.Equal(t, 1, dials)
}
