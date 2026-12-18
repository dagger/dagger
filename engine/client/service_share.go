package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/internal/shareauth"
)

// ImportService returns session-local IDs and a stream that ends when this
// grant expires. Close the stream to stop watching. Closing it does not
// revoke the IDs.
func (c *Client) ImportService(ctx context.Context, owner, name string) (*engine.ImportedService, io.ReadCloser, error) {
	request := func(tokens []string) (*http.Response, error) {
		data, err := json.Marshal(engine.ImportServiceRequest{Owner: owner, Name: name, IdentityTokens: tokens})
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://dagger"+engine.ImportServiceEndpoint, bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		return EngineConn(c).Do(req)
	}
	// Credentials belong to one service. Do not send tokens for other
	// audiences, or let nested sessions request the host's credentials.
	var audience string
	var tokens []string
	if c.sharingPeer != "" && c.nestedSessionPort == 0 && ValidShareName(name) {
		audience = shareauth.Audience(owner, name)
		tokens = shareauth.ForAudience(c.IdentityTokens, audience)
	}
	resp, err := request(tokens)
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode == http.StatusNotFound && audience != "" && c.ShareCredentials != nil {
		if extra := shareauth.ForAudience(c.ShareCredentials(ctx, audience, c.sharingPeer), audience); len(extra) > 0 {
			resp.Body.Close()
			resp, err = request(extra)
			if err != nil {
				return nil, nil, err
			}
		}
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, nil, fmt.Errorf("import service: %s: %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	var imported engine.ImportedService
	if err := json.NewDecoder(resp.Body).Decode(&imported); err != nil {
		resp.Body.Close()
		return nil, nil, fmt.Errorf("import service: %w", err)
	}
	return &imported, resp.Body, nil
}
