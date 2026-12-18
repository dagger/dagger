package engine

const ShareServiceEndpoint = "/services/share"

// ShareServiceRequest publishes endpoints until the HTTP request ends.
// The engine derives the owner from the authenticated session.
type ShareServiceRequest struct {
	ServiceID string   `json:"serviceID"`
	Name      string   `json:"name"`
	AllowPeer string   `json:"allowPeer"`
	Endpoints []string `json:"endpoints,omitempty"`
}

// ServiceShare confirms which endpoints are available to the recipient.
type ServiceShare struct {
	Owner     string   `json:"owner"`
	Endpoints []string `json:"endpoints"`
}
