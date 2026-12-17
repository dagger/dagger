package drivers

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/url"
	"time"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/client/imageload"
	"github.com/dagger/dagger/internal/cloud"
)

var TLSHandshakeTimeout = 15 * time.Second

func init() {
	register("dagger-cloud", &daggerCloudDriver{})
}

// daggerCloudDriver creates and manages a Cloud Engine, then connects to it
type daggerCloudDriver struct{}

type DaggerCloudConnector struct {
	EngineSpec cloud.EngineSpec
}

func (dc *DaggerCloudConnector) Connect(ctx context.Context) (net.Conn, error) {
	serverAddr := dc.EngineSpec.URL

	// Extract hostname for SNI
	host, _, err := net.SplitHostPort(serverAddr)
	if err != nil {
		return nil, fmt.Errorf("failed to split host and port from '%s': %w", serverAddr, err)
	}

	clientCert, err := dc.EngineSpec.TLSCertificate()
	if err != nil {
		return nil, fmt.Errorf("failed to unserialize Cloud Engine cert: %w", err)
	}

	tlsConfig := &tls.Config{
		Certificates: []tls.Certificate{*clientCert},
		ServerName:   host,             // Required for SNI and server certificate validation
		MinVersion:   tls.VersionTLS12, // TLS 1.2 is the oldest version that is still maintained in 2025
	}

	dialer := net.Dialer{Timeout: 10 * time.Second}
	rawConn, err := dialer.DialContext(ctx, "tcp", serverAddr)
	if err != nil {
		return nil, fmt.Errorf("failed to dial TCP to '%s': %w", serverAddr, err)
	}

	// Create TLS Client Connection
	// tls.Client wraps the rawConn. If Handshake fails, rawConn should be closed.
	// If Handshake succeeds, closing tlsConn will close rawConn.
	tlsConn := tls.Client(rawConn, tlsConfig)

	// Use HandshakeContext for better cancellation and timeout control
	handshakeCtx, cancelHandshake := context.WithTimeout(ctx, TLSHandshakeTimeout)
	defer cancelHandshake()

	if err := tlsConn.HandshakeContext(handshakeCtx); err != nil {
		rawConn.Close() // Ensure raw connection is closed if handshake fails
		return nil, fmt.Errorf("tls handshake failed with '%s': %w", serverAddr, err)
	}

	return tlsConn, nil
}

func (dc *DaggerCloudConnector) EngineID() string {
	return dc.EngineSpec.InstanceID
}

func (dc *DaggerCloudConnector) ClaimID() string {
	return dc.EngineSpec.ClaimID
}

func (d *daggerCloudDriver) Available(ctx context.Context, _ *url.URL) (bool, error) {
	return true, nil // assume always available
}

// Provision returns the connector of a Cloud Engine. dagger-cloud:// with the
// default host requests an engine from Dagger Cloud, and connects to its
// address. dagger-cloud://<host> connects to the Cloud engine endpoint at
// host, which asks Dagger Cloud for the engine.
func (d *daggerCloudDriver) Provision(ctx context.Context, target *url.URL, opts *DriverOpts) (Connector, error) {
	if opts.CloudAuth == nil {
		return nil, errors.New("please run `dagger login <org>` first or configure a DAGGER_CLOUD_TOKEN")
	}
	client, err := cloud.NewClient(ctx, opts.CloudAuth)
	if err != nil {
		return nil, err
	}

	var (
		module, function string
		execCmd          []string
	)
	if opts != nil {
		module = opts.Module
		function = opts.Function
		execCmd = opts.ExecCmd
	}

	request := cloud.EngineRequest{
		Module:        module,
		Function:      function,
		ExecCmd:       execCmd,
		GitRemote:     opts.GitRemote,
		WorkspacePath: opts.WorkspacePath,
		ClientID:      opts.ClientID,
	}
	if target != nil && target.Host != "" && target.Host != defaultCloudHost() {
		body, err := cloud.EndpointEngineRequest(ctx, request)
		if err != nil {
			return nil, err
		}
		return newEndpointConnector(client, target.Host, body), nil
	}

	engineSpec, err := client.Engine(ctx, request)
	if err != nil {
		if errors.Is(err, cloud.ErrNoOrg) {
			return nil, errors.New("please associate this Engine with an org by running `dagger login <org>")
		}
		return nil, err
	}

	return &DaggerCloudConnector{EngineSpec: *engineSpec}, nil
}

// defaultCloudHost is the host of dagger-cloud:// for Dagger Cloud itself
// (engine.DefaultCloudRunnerHost).
func defaultCloudHost() string {
	u, err := url.Parse(engine.DefaultCloudRunnerHost)
	if err != nil {
		return ""
	}
	return u.Host
}

func (d *daggerCloudDriver) ImageLoader(ctx context.Context) imageload.Backend {
	return nil
}
