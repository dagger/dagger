package auth

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

type shareTransport func(*http.Request) (*http.Response, error)

func (f shareTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestShareCredentials(t *testing.T) {
	const audience = "https://dagger.io/share/owner/web"
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", "https://test.actions.githubusercontent.com/token?job=2")
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", "request-secret")
	old := shareHTTP
	t.Cleanup(func() { shareHTTP = old })
	shareHTTP = &http.Client{Transport: shareTransport(func(r *http.Request) (*http.Response, error) {
		body := ""
		switch r.URL.Path {
		case "/token":
			require.Equal(t, "Bearer request-secret", r.Header.Get("Authorization"))
			require.Equal(t, audience, r.URL.Query().Get("audience"))
			require.Equal(t, "2", r.URL.Query().Get("job"))
			body = `{"value":"github-proof"}`
		case "/v1/shares/token":
			user, _, ok := r.BasicAuth()
			require.True(t, ok)
			require.Equal(t, "cloud-secret", user)
			var doc map[string]string
			require.NoError(t, json.NewDecoder(r.Body).Decode(&doc))
			require.Equal(t, map[string]string{"audience": audience, "peer": "peer"}, doc)
			body = `{"token":"cloud-proof"}`
		default:
			t.Fatalf("unexpected endpoint %s", r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	c := &Cloud{Token: &oauth2.Token{TokenType: "Basic", AccessToken: "cloud-secret"}}
	require.Equal(t, []string{"github-proof", "cloud-proof"}, c.ShareCredentials(t.Context(), audience, "peer"))
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", "https://test.actions.githubusercontent.com.example.org/token")
	require.Empty(t, (*Cloud)(nil).ShareCredentials(t.Context(), audience, "peer"))
}
