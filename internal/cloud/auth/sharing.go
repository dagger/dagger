package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

var shareHTTP = &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (c *Cloud) shareRequest(ctx context.Context, path string, fields map[string]string) (map[string]string, error) {
	if c == nil || c.Token == nil || c.Token.AccessToken == "" || c.Token.TokenType == "OIDC" {
		return nil, errors.New("sign in with dagger cloud login")
	}
	data, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL+"/v1/shares/"+path, bytes.NewReader(data))
	if err != nil {
		return nil, errors.New("invalid Dagger Cloud URL")
	}
	req.Header.Set("Content-Type", "application/json")
	if c.Token.TokenType == "Basic" {
		req.SetBasicAuth(c.Token.AccessToken, "")
	} else {
		req.Header.Set("Authorization", "Bearer "+c.Token.AccessToken)
	}
	return shareResponse(req)
}

// Do not include response bodies, URLs or credentials in errors.
func shareResponse(req *http.Request) (map[string]string, error) {
	res, err := shareHTTP.Do(req)
	if err != nil {
		return nil, errors.New("cannot reach the identity provider")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, errors.New("identity request failed: " + http.StatusText(res.StatusCode))
	}
	var result map[string]string
	if json.NewDecoder(io.LimitReader(res.Body, 65536)).Decode(&result) != nil {
		return nil, errors.New("invalid identity response")
	}
	return result, nil
}

func ResolveShareIdentity(ctx context.Context, kind, name string) (string, error) {
	token, err := Token(ctx)
	if err != nil {
		return "", errors.New("run dagger cloud login to resolve Dagger Cloud identities")
	}
	result, err := (&Cloud{Token: token}).shareRequest(ctx, "resolve", map[string]string{"kind": kind, "name": name})
	if err != nil {
		return "", err
	}
	if result["id"] == "" {
		return "", errors.New("missing Cloud identity")
	}
	return result["id"], nil
}

// ShareCredentials is called only for an explicit import that could not
// use a peer grant. Never send a Cloud API key or a GitHub request token.
func (c *Cloud) ShareCredentials(ctx context.Context, audience, peer string) []string {
	var tokens []string
	if token := githubShareToken(ctx, audience); token != "" {
		tokens = append(tokens, token)
	}
	if result, err := c.shareRequest(ctx, "token", map[string]string{"peer": peer, "audience": audience}); err == nil && result["token"] != "" {
		tokens = append(tokens, result["token"])
	}
	return tokens
}

func githubShareToken(ctx context.Context, audience string) string {
	secret := os.Getenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN")
	u, err := url.Parse(os.Getenv("ACTIONS_ID_TOKEN_REQUEST_URL"))
	if secret == "" || err != nil || u.Scheme != "https" || !strings.HasSuffix(u.Hostname(), ".actions.githubusercontent.com") {
		return ""
	}
	q := u.Query()
	q.Set("audience", audience)
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return ""
	}
	req.Header.Set("Authorization", "Bearer "+secret)
	result, _ := shareResponse(req)
	return result["value"]
}
