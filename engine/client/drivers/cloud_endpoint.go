package drivers

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/dagger/dagger/internal/cloud"
)

// endpointConnectTimeout is the longest time of one connection to a Cloud
// engine endpoint. The endpoint answers the first connection of a client
// when its engine is ready, and the start of an engine machine can take
// minutes.
const endpointConnectTimeout = 4 * time.Minute

// PermanentError is an error of a Connector that another attempt does not
// change, such as a refusal of the credentials of the client. A caller that
// retries connections stops at it.
type PermanentError struct {
	Err error
}

func (e *PermanentError) Error() string { return e.Err.Error() }
func (e *PermanentError) Unwrap() error { return e.Err }

// endpointConnector connects a client to its engine through a Cloud engine
// endpoint (dagger-cloud://<host>), such as the engine gateway of a BYOC
// fleet. Each connection sends the handshake of the client: its engine
// request and its credentials. The endpoint asks Dagger Cloud where the
// client goes, and copies the connection to the engine. There is no other
// call to Dagger Cloud: the first connection is the request for the engine.
type endpointConnector struct {
	client  *cloud.Client
	host    string
	address string
	body    []byte
	// rootCAs are the CAs of the certificate of the endpoint. Nil: the CAs
	// of the system.
	rootCAs *x509.CertPool

	mu       sync.Mutex
	engineID string
	claimID  string
}

func newEndpointConnector(client *cloud.Client, host string, body []byte) *endpointConnector {
	address := host
	if _, _, err := net.SplitHostPort(host); err != nil {
		address = net.JoinHostPort(host, "443")
	}
	return &endpointConnector{client: client, host: host, address: address, body: body}
}

func (ec *endpointConnector) Connect(ctx context.Context) (_ net.Conn, rerr error) {
	serverName, _, err := net.SplitHostPort(ec.address)
	if err != nil {
		return nil, err
	}
	dialer := net.Dialer{Timeout: 10 * time.Second}
	rawConn, err := dialer.DialContext(ctx, "tcp", ec.address)
	if err != nil {
		return nil, fmt.Errorf("failed to dial TCP to the Cloud engine endpoint %s: %w", ec.address, err)
	}
	conn := tls.Client(rawConn, &tls.Config{ServerName: serverName, RootCAs: ec.rootCAs, MinVersion: tls.VersionTLS12})
	defer func() {
		if rerr != nil {
			conn.Close()
		}
	}()
	handshakeCtx, cancelHandshake := context.WithTimeout(ctx, TLSHandshakeTimeout)
	err = conn.HandshakeContext(handshakeCtx)
	cancelHandshake()
	if err != nil {
		return nil, fmt.Errorf("tls handshake failed with the Cloud engine endpoint %s: %w", ec.address, err)
	}

	// The endpoint answers when the engine is ready, or with an error. The
	// connection ends with ctx.
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	req, err := ec.client.EndpointHandshake(ctx, ec.host, ec.body)
	if err != nil {
		return nil, err
	}
	if err := req.Write(conn); err != nil {
		return nil, fmt.Errorf("send the handshake to the Cloud engine endpoint: %w", err)
	}
	if engineID := ec.EngineID(); engineID != "" {
		// The client has its engine, and the endpoint knows its place. The
		// connection does not wait for the answer of the endpoint, which
		// would cost one round trip: the client sends its bytes at once,
		// and the endpoint gives them to the engine. The first read gets the
		// answer.
		if !stop() {
			return nil, context.Cause(ctx)
		}
		return &upgradingConn{Conn: conn, req: req, engineID: engineID}, nil
	}
	reader := bufio.NewReader(conn)
	res, err := http.ReadResponse(reader, req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		return nil, fmt.Errorf("read the answer of the Cloud engine endpoint: %w", err)
	}
	if res.StatusCode != http.StatusSwitchingProtocols {
		return nil, endpointError(res)
	}
	if !stop() {
		return nil, context.Cause(ctx)
	}

	ec.mu.Lock()
	ec.engineID = res.Header.Get(cloud.EndpointEngineIDHeader)
	ec.claimID = res.Header.Get(cloud.EndpointClaimIDHeader)
	ec.mu.Unlock()
	return &bufferedConn{Conn: conn, reader: reader}, nil
}

// endpointError is the error of an answer of the endpoint that is not an
// upgrade. The endpoint gives the answers of Dagger Cloud as they are.
func endpointError(res *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	res.Body.Close()
	message := strings.TrimSpace(string(body))
	var answer cloud.ErrResponse
	if json.Unmarshal(body, &answer) == nil && answer.Message != "" {
		message = answer.Message
	}
	err := fmt.Errorf("failed to provision a remote Engine: %s", message)
	switch res.StatusCode {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusTooManyRequests:
		// The endpoint or its replica can answer differently to the next
		// connection.
		return err
	default:
		// A refusal of the request, or the end of the wait of the endpoint
		// for an engine: another connection gets the same answer.
		return &PermanentError{Err: err}
	}
}

func (ec *endpointConnector) EngineID() string {
	ec.mu.Lock()
	defer ec.mu.Unlock()
	return ec.engineID
}

func (ec *endpointConnector) ClaimID() string {
	ec.mu.Lock()
	defer ec.mu.Unlock()
	return ec.claimID
}

// ConnectTimeout is the time that a caller gives to one connection.
func (ec *endpointConnector) ConnectTimeout() time.Duration {
	return endpointConnectTimeout
}

// upgradingConn is a connection to the engine that the endpoint did not answer
// yet. Its first read reads the answer of the endpoint, and fails when the
// answer is not an upgrade to the engine of the client.
type upgradingConn struct {
	net.Conn
	req *http.Request
	// engineID is the engine of the first connection of the client. All
	// the connections of a session go to one engine.
	engineID string

	once   sync.Once
	reader *bufio.Reader
	err    error
}

func (c *upgradingConn) Read(p []byte) (int, error) {
	c.once.Do(func() {
		reader := bufio.NewReader(c.Conn)
		res, err := http.ReadResponse(reader, c.req)
		switch {
		case err != nil:
			c.err = fmt.Errorf("read the answer of the Cloud engine endpoint: %w", err)
		case res.StatusCode != http.StatusSwitchingProtocols:
			c.err = endpointError(res)
		case res.Header.Get(cloud.EndpointEngineIDHeader) != c.engineID:
			// The engine of the client is gone, and the endpoint placed the
			// client again. The session cannot continue on another engine.
			c.err = &PermanentError{Err: fmt.Errorf("the Cloud engine endpoint moved the client from engine %s to engine %s",
				c.engineID, res.Header.Get(cloud.EndpointEngineIDHeader))}
		default:
			c.reader = reader
		}
	})
	if c.err != nil {
		return 0, c.err
	}
	return c.reader.Read(p)
}

func (c *upgradingConn) CloseWrite() error {
	if closer, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return closer.CloseWrite()
	}
	return errors.New("the connection cannot close only its writes")
}

// bufferedConn is a connection whose first bytes are in a reader: the bytes
// of the engine that came with the answer of the endpoint.
type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) {
	return c.reader.Read(p)
}

func (c *bufferedConn) CloseWrite() error {
	if closer, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return closer.CloseWrite()
	}
	return errors.New("the connection cannot close only its writes")
}
