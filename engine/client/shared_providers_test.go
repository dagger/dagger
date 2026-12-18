package client

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/dagger/dagger/engine"
	"github.com/stretchr/testify/require"
)

func TestSharedProviderPinsAllEndpoints(t *testing.T) {
	var requests int
	c := &Client{httpClient: &httpClient{inner: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		require.Equal(t, engine.ImportServiceEndpoint, req.URL.Path)
		body := io.NopCloser(strings.NewReader(`{"serviceID":"svc","sockets":{"mac":"studio","git-auth":"git"}}`))
		return &http.Response{StatusCode: http.StatusOK, Body: body, Request: req}, nil
	})}}}
	lookup := func(ctx context.Context, name string) (string, error) {
		return c.providerSocket(ctx, "alice", "lab", name)
	}
	id, err := lookup(t.Context(), "mac")
	require.NoError(t, err)
	require.Equal(t, "studio", id)
	id, err = lookup(t.Context(), "git-auth")
	require.NoError(t, err)
	require.Equal(t, "git", id)
	_, err = lookup(t.Context(), "registry-auth")
	require.ErrorContains(t, err, "endpoint unavailable")
	require.Equal(t, 1, requests)
}
