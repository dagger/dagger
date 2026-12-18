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
)

// ImportService returns session-local IDs and a stream that ends when this
// grant expires. Close the stream to stop watching. Closing it does not
// revoke the IDs.
func (c *Client) ImportService(ctx context.Context, owner, name string) (*engine.ImportedService, io.ReadCloser, error) {
	data, err := json.Marshal(engine.ImportServiceRequest{Owner: owner, Name: name})
	if err != nil {
		return nil, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://dagger"+engine.ImportServiceEndpoint, bytes.NewReader(data))
	if err != nil {
		return nil, nil, err
	}
	resp, err := EngineConn(c).Do(req)
	if err != nil {
		return nil, nil, err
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
