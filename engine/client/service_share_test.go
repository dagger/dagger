package client

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/internal/shareauth"
	"github.com/stretchr/testify/require"
)

func TestImportService(t *testing.T) {
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	c := &Client{httpClient: &httpClient{inner: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		require.Equal(t, http.MethodPost, req.Method)
		require.Equal(t, engine.ImportServiceEndpoint, req.URL.Path)
		var got engine.ImportServiceRequest
		require.NoError(t, json.NewDecoder(req.Body).Decode(&got))
		require.Equal(t, engine.ImportServiceRequest{Owner: "alice", Name: "preview"}, got)
		return &http.Response{StatusCode: http.StatusOK, Body: reader, Request: req}, nil
	})}}}
	want := engine.ImportedService{ServiceID: "service", Sockets: map[string]string{"web": "socket"}}
	go func() { _ = json.NewEncoder(writer).Encode(want) }()
	got, watch, err := c.ImportService(t.Context(), "alice", "preview")
	require.NoError(t, err)
	defer watch.Close()
	require.Equal(t, &want, got)
	require.NoError(t, writer.Close())
	_, err = watch.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)
}

func TestServiceShareNotProxied(t *testing.T) {
	c := &Client{closeCtx: context.Background()}
	for _, path := range []string{engine.ImportServiceEndpoint, engine.ShareServiceEndpoint} {
		w := httptest.NewRecorder()
		c.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, nil))
		require.Equal(t, http.StatusForbidden, w.Code)
	}
}

func TestImportServiceCredentials(t *testing.T) {
	const peer = "sha256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	audience := shareauth.Audience(peer, "preview")
	// The client's disclosure filter reads the audience. Only the engine can
	// authenticate the signer.
	token := func(aud string) string {
		enc := base64.RawURLEncoding.EncodeToString
		claims, err := json.Marshal(map[string]string{"aud": aud, "iss": "https://gitlab.com"})
		require.NoError(t, err)
		return enc([]byte(`{"alg":"RS256","kid":"test"}`)) + "." + enc(claims) + ".AA"
	}
	calls := 0
	c := &Client{sharingPeer: peer}
	c.IdentityTokens = []string{token("other"), token(audience)}
	c.ShareCredentials = func(_ context.Context, a, p string) []string {
		require.Equal(t, audience, a)
		require.Equal(t, peer, p)
		return []string{token(audience)}
	}
	c.httpClient = &httpClient{inner: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		var got engine.ImportServiceRequest
		require.NoError(t, json.NewDecoder(req.Body).Decode(&got))
		if calls == 3 {
			require.Empty(t, got.IdentityTokens)
		} else {
			require.Equal(t, []string{token(audience)}, got.IdentityTokens)
		}
		return &http.Response{StatusCode: 404, Status: "404", Body: io.NopCloser(strings.NewReader("unavailable")), Request: req}, nil
	})}}
	_, _, err := c.ImportService(t.Context(), peer, "preview")
	require.Error(t, err)
	require.Equal(t, 2, calls)
	c.nestedSessionPort = 1
	_, _, err = c.ImportService(t.Context(), peer, "preview")
	require.Error(t, err)
	require.Equal(t, 3, calls)
}
