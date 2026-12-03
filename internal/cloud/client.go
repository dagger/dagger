package cloud

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"

	"github.com/shurcooL/graphql"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/oauth2"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/internal/cloud/auth"
)

var ErrNoOrg = errors.New("no org associated with this Engine")

type Client struct {
	u  *url.URL
	g  *graphql.Client
	h  *http.Client
	ca *auth.Cloud
	// ts gives the credentials of the requests to Dagger Cloud. Nil without
	// credentials.
	ts oauth2.TokenSource
}

func NewClient(
	ctx context.Context,
	cloudAuth *auth.Cloud,
) (*Client, error) {
	api := "https://api.dagger.cloud"
	if cloudURL := os.Getenv("DAGGER_CLOUD_URL"); cloudURL != "" {
		api = cloudURL
	}

	var ts oauth2.TokenSource
	if cloudAuth != nil {
		t := *cloudAuth.Token
		if cloudAuth.Token.Type() == "Basic" {
			t.AccessToken = base64.StdEncoding.EncodeToString([]byte(t.AccessToken + ":"))
			ts = oauth2.StaticTokenSource(&t)
		} else if cloudAuth.Token.Type() == "OIDC" {
			// translate OIDC token to Bearer but using a static source since
			// we don't have a refresh token to get new OIDC tokens
			ts = oauth2.StaticTokenSource(&oauth2.Token{
				AccessToken: t.AccessToken,
				TokenType:   "Bearer",
			})
		} else {
			ats, err := auth.TokenSource(ctx, &t)
			if err != nil {
				return nil, err
			}
			ts = ats
		}
	}

	u, err := url.Parse(api)
	if err != nil {
		return nil, err
	}

	httpClient := oauth2.NewClient(ctx, ts)
	return &Client{
		u:  u,
		g:  graphql.NewClient(u.JoinPath("/query").String(), httpClient),
		h:  httpClient,
		ca: cloudAuth,
		ts: ts,
	}, nil
}

type UserResponse struct {
	ID       string     `json:"id"`
	Nickname string     `json:"nickname"`
	Email    string     `json:"email"`
	Orgs     []auth.Org `json:"orgs"`
}

func (c *Client) User(ctx context.Context) (*UserResponse, error) {
	if c.g == nil {
		return nil, errors.New("no user logged in. Using Engine token authentication")
	}
	var q struct {
		User UserResponse `graphql:"user"`
	}
	err := c.g.Query(ctx, &q, nil)
	if err != nil {
		return nil, err
	}

	return &q.User, nil
}

type OrgResponse struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func (c *Client) OrgByName(ctx context.Context, name string) (*OrgResponse, error) {
	if c.g == nil {
		return nil, errors.New("no user logged in")
	}
	var q struct {
		Org *OrgResponse `graphql:"org(name: $name)"`
	}
	err := c.g.Query(ctx, &q, map[string]interface{}{
		"name": graphql.String(name),
	})
	if err != nil {
		return nil, err
	}
	if q.Org == nil {
		return nil, fmt.Errorf("org %q not found", name)
	}
	return q.Org, nil
}

type SerializableCertificate struct {
	CertificateChain [][]byte `json:"certificate_chain"` // DER-encoded certs
	PrivateKey       []byte   `json:"private_key"`       // PKCS#8 encoded private key
	OCSPStaple       []byte   `json:"ocsp_staple,omitempty"`
	SCTs             [][]byte `json:"scts,omitempty"`
}

type EngineRequest struct {
	Module               string   `json:"module,omitempty"`
	Function             string   ` json:"function,omitempty"`
	ExecCmd              []string `json:"exec_cmd,omitempty"`
	GitRemote            string   `json:"git_remote,omitempty"`
	WorkspacePath        string   `json:"workspace_path,omitempty"`
	ClientID             string   `json:"client_id,omitempty"`
	MinimumEngineVersion string   `json:"minimum_engine_version,omitempty"`
	TraceID              string   `json:"trace_id,omitempty"`
}

type EngineSpec struct {
	EngineRequest

	Image          string                   `json:"image,omitempty"`
	Location       string                   `json:"location,omitempty"`
	OrgID          string                   `json:"org_id,omitempty"`
	UserID         string                   `json:"user_id,omitempty"`
	URL            string                   `json:"url,omitempty"`
	CertSerialized *SerializableCertificate `json:"cert,omitempty"`
	InstanceID     string                   `json:"instance_id,omitempty"`
	// ClaimID identifies this assignment's claim on the engine, for the
	// client to send in its session metadata (engine.ClientMetadata.CloudClaimID).
	ClaimID string `json:"claim_id,omitempty"`
}

func (es *EngineSpec) TLSCertificate() (*tls.Certificate, error) {
	if es.CertSerialized == nil {
		return nil, errors.New("serializable certificate is nil")
	}

	// Parse the PKCS#8 DER-encoded private key
	privateKey, err := x509.ParsePKCS8PrivateKey(es.CertSerialized.PrivateKey)
	if err != nil {
		// You might want to try x509.ParsePKCS1PrivateKey or x509.ParseECPrivateKey
		// if PKCS#8 fails, but PKCS#8 should be the most general.
		return nil, fmt.Errorf("failed to parse PKCS#8 private key: %w", err)
	}

	// Re-parse the leaf certificate to populate the Leaf field
	var leaf *x509.Certificate
	if len(es.CertSerialized.CertificateChain) > 0 && len(es.CertSerialized.CertificateChain[0]) > 0 {
		leaf, err = x509.ParseCertificate(es.CertSerialized.CertificateChain[0])
		if err != nil {
			// Non-fatal for tls.Certificate, but good to have
			log.Printf("Warning: could not parse leaf certificate: %v", err)
		}
	}

	return &tls.Certificate{
		Certificate:                 es.CertSerialized.CertificateChain,
		PrivateKey:                  privateKey,
		OCSPStaple:                  es.CertSerialized.OCSPStaple,
		SignedCertificateTimestamps: es.CertSerialized.SCTs,
		Leaf:                        leaf,
	}, nil
}

type ErrResponse struct {
	Message string `json:"message"`
}

// newEngineSpec returns the spec that a client sends to request an engine:
// the request, with the engine version of this CLI and the trace of ctx.
func newEngineSpec(ctx context.Context, req EngineRequest) (*EngineSpec, error) {
	// Remote Engine version defaults to the CLI version - this guarantees the best compatibility
	tag := engine.Tag
	// Default to `main` when the CLI is a development version
	if tag == "" {
		tag = "main"
	}

	if req.ClientID == "" {
		return nil, errors.New("EngineRequest.ClientID must be set to the value that identifies this client")
	}

	req.MinimumEngineVersion = engine.MinimumEngineVersion
	req.TraceID = trace.SpanContextFromContext(ctx).TraceID().String()
	return &EngineSpec{
		Image:         "registry.dagger.io/engine:" + tag,
		EngineRequest: req,
	}, nil
}

// The handshake of a connection to a Cloud engine endpoint: an HTTP request
// that the connection then upgrades to a connection to the engine. The
// upgrade can have the engine ID and the claim ID of the client, for its
// session metadata. Both are optional: the client does not route with them.
const (
	EndpointConnectPath     = "/v1/connect"
	EndpointUpgradeProtocol = "dagger-engine"
	EndpointEngineIDHeader  = "X-Dagger-Engine-Id"
	EndpointClaimIDHeader   = "X-Dagger-Claim-Id"
)

// EndpointHandshake returns the handshake of a connection to the Cloud
// engine endpoint at host. It has the engine request and the credentials
// that Engine sends to Dagger Cloud: the endpoint asks Dagger Cloud where the
// client goes with them. The body is built once, so all the connections of a
// client send the same request.
func (c *Client) EndpointHandshake(ctx context.Context, host string, body []byte) (*http.Request, error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+host+EndpointConnectPath, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	r.Header.Set("Connection", "Upgrade")
	r.Header.Set("Upgrade", EndpointUpgradeProtocol)
	r.Header.Set("Content-Type", "application/json")
	if c.ca != nil && c.ca.Org != nil && c.ca.Org.ID != "" {
		r.Header.Set("X-Dagger-Org", c.ca.Org.ID)
	}
	if c.ts != nil {
		token, err := c.ts.Token()
		if err != nil {
			return nil, fmt.Errorf("get the credentials of Dagger Cloud: %w", err)
		}
		token.SetAuthHeader(r)
	}
	return r, nil
}

// EndpointEngineRequest returns the body of the handshake of a client with a
// Cloud engine endpoint.
func EndpointEngineRequest(ctx context.Context, req EngineRequest) ([]byte, error) {
	engineSpec, err := newEngineSpec(ctx, req)
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(engineSpec)
	if err != nil {
		return nil, fmt.Errorf("failed to json marshal the EngineSpec: %w", err)
	}
	return b, nil
}

func (c *Client) Engine(ctx context.Context, req EngineRequest) (*EngineSpec, error) {
	engineSpec, err := newEngineSpec(ctx, req)
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(engineSpec)
	if err != nil {
		return nil, fmt.Errorf("failed to json marshal the EngineSpec: %w", err)
	}

	r, err := http.NewRequestWithContext(ctx, http.MethodPost, c.u.JoinPath("/v1/engines").String(), bytes.NewBuffer(b))
	if err != nil {
		return nil, fmt.Errorf("failed to generate a remote Engine request: %w", err)
	}

	if c.ca.Org != nil && c.ca.Org.ID != "" {
		r.Header.Set("X-Dagger-Org", c.ca.Org.ID)
	}

	resp, err := c.h.Do(r)
	if err != nil {
		return nil, fmt.Errorf("failed to request a remote Engine: %w", err)
	}
	defer resp.Body.Close()

	body := json.NewDecoder(resp.Body)

	if resp.StatusCode != http.StatusCreated {
		errResponse := &ErrResponse{}
		err = body.Decode(errResponse)
		if err != nil {
			return nil, fmt.Errorf("response body is not valid JSON: %w", err)
		}
		return nil, fmt.Errorf("failed to provision a remote Engine: %s", errResponse.Message)
	}

	err = body.Decode(engineSpec)
	return engineSpec, err
}
