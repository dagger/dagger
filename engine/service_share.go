package engine

import "github.com/dagger/dagger/internal/shareauth"

const ShareServiceEndpoint = "/services/share"

// ShareServiceRequest publishes endpoints until the HTTP request ends.
// The engine derives the owner from the authenticated session.
type ShareServiceRequest struct {
	ServiceID string           `json:"serviceID"`
	Name      string           `json:"name"`
	Allow     []shareauth.Rule `json:"allow"`
	Endpoints []string         `json:"endpoints,omitempty"`
}

// ServiceShare confirms which endpoints are available to the recipient.
type ServiceShare struct {
	Owner     string   `json:"owner"`
	Endpoints []string `json:"endpoints"`
	Tunnel    bool     `json:"tunnel"`
}

const ImportServiceEndpoint = "/services/import"

type ImportServiceRequest struct {
	IdentityTokens []string `json:"identityTokens,omitempty"`
	Owner          string   `json:"owner"`
	Name           string   `json:"name"`
}

// ImportedService contains only IDs that belong to the recipient's session.
type ImportedService struct {
	ServiceID string            `json:"serviceID"`
	Sockets   map[string]string `json:"sockets"`
}
