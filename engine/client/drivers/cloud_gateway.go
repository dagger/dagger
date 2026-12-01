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

// gatewayConnectTimeout is the longest time of one connection to an engine
// gateway. The first connection of a client waits at the gateway until its
// engine is ready: the gateway waits up to 3 minutes for a machine that
// starts.
const gatewayConnectTimeout = 4 * time.Minute

// PermanentError is an error of a Connector that another attempt does not
// change, such as a refusal of the credentials of the client. A caller that
// retries connections stops at it.
type PermanentError struct {
	Err error
}

func (e *PermanentError) Error() string { return e.Err.Error() }
func (e *PermanentError) Unwrap() error { return e.Err }

// gatewayConnector connects a client to its engine through the engine
// gateway of a BYOC fleet (dagger-cloud://<gateway host>). Each connection
// sends the handshake of the client: its engine request and its
// credentials. The gateway asks Dagger Cloud where the client goes, and
// copies the connection to the engine. There is no other call to Dagger
// Cloud: the first connection is the request for the engine.
type gatewayConnector struct {
	client  *cloud.Client
	host    string
	address string
	body    []byte
	// rootCAs are the CAs of the certificate of the gateway. Nil: the CAs
	// of the system.
	rootCAs *x509.CertPool

	mu       sync.Mutex
	engineID string
	claimID  string
}

func newGatewayConnector(client *cloud.Client, host string, body []byte) *gatewayConnector {
	address := host
	if _, _, err := net.SplitHostPort(host); err != nil {
		address = net.JoinHostPort(host, "443")
	}
	return &gatewayConnector{client: client, host: host, address: address, body: body}
}

func (gc *gatewayConnector) Connect(ctx context.Context) (_ net.Conn, rerr error) {
	serverName, _, err := net.SplitHostPort(gc.address)
	if err != nil {
		return nil, err
	}
	dialer := net.Dialer{Timeout: 10 * time.Second}
	rawConn, err := dialer.DialContext(ctx, "tcp", gc.address)
	if err != nil {
		return nil, fmt.Errorf("failed to dial TCP to the engine gateway %s: %w", gc.address, err)
	}
	conn := tls.Client(rawConn, &tls.Config{ServerName: serverName, RootCAs: gc.rootCAs, MinVersion: tls.VersionTLS12})
	defer func() {
		if rerr != nil {
			conn.Close()
		}
	}()
	handshakeCtx, cancelHandshake := context.WithTimeout(ctx, TLSHandshakeTimeout)
	err = conn.HandshakeContext(handshakeCtx)
	cancelHandshake()
	if err != nil {
		return nil, fmt.Errorf("tls handshake failed with the engine gateway %s: %w", gc.address, err)
	}

	// The gateway answers when the engine is ready, or with an error. The
	// connection ends with ctx.
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	req, err := gc.client.GatewayHandshake(ctx, gc.host, gc.body)
	if err != nil {
		return nil, err
	}
	if err := req.Write(conn); err != nil {
		return nil, fmt.Errorf("send the handshake to the engine gateway: %w", err)
	}
	if engineID := gc.EngineID(); engineID != "" {
		// The client has its engine, and the gateway knows its place. The
		// connection does not wait for the answer of the gateway, which
		// would cost one round trip: the client sends its bytes at once,
		// and the gateway gives them to the engine. The first read gets the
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
		return nil, fmt.Errorf("read the answer of the engine gateway: %w", err)
	}
	if res.StatusCode != http.StatusSwitchingProtocols {
		return nil, gatewayError(res)
	}
	if !stop() {
		return nil, context.Cause(ctx)
	}

	gc.mu.Lock()
	gc.engineID = res.Header.Get(cloud.GatewayEngineIDHeader)
	gc.claimID = res.Header.Get(cloud.GatewayClaimIDHeader)
	gc.mu.Unlock()
	return &bufferedConn{Conn: conn, reader: reader}, nil
}

// gatewayError is the error of an answer of the gateway that is not an
// upgrade. The gateway gives the answers of Dagger Cloud as they are.
func gatewayError(res *http.Response) error {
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
		// The gateway or its replica can answer differently to the next
		// connection.
		return err
	default:
		// A refusal of the request, or the end of the wait of the gateway
		// for an engine: another connection gets the same answer.
		return &PermanentError{Err: err}
	}
}

func (gc *gatewayConnector) EngineID() string {
	gc.mu.Lock()
	defer gc.mu.Unlock()
	return gc.engineID
}

func (gc *gatewayConnector) ClaimID() string {
	gc.mu.Lock()
	defer gc.mu.Unlock()
	return gc.claimID
}

// ConnectTimeout is the time that a caller gives to one connection.
func (gc *gatewayConnector) ConnectTimeout() time.Duration {
	return gatewayConnectTimeout
}

// upgradingConn is a connection to the engine that the gateway did not answer
// yet. Its first read reads the answer of the gateway, and fails when the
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
			c.err = fmt.Errorf("read the answer of the engine gateway: %w", err)
		case res.StatusCode != http.StatusSwitchingProtocols:
			c.err = gatewayError(res)
		case res.Header.Get(cloud.GatewayEngineIDHeader) != c.engineID:
			// The engine of the client is gone, and the gateway placed the
			// client again. The session cannot continue on another engine.
			c.err = &PermanentError{Err: fmt.Errorf("the engine gateway moved the client from engine %s to engine %s",
				c.engineID, res.Header.Get(cloud.GatewayEngineIDHeader))}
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
// of the engine that came with the answer of the gateway.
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
