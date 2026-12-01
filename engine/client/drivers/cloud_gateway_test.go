package drivers

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dagger/dagger/internal/cloud"
	"github.com/dagger/dagger/internal/cloud/auth"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

// fakeGateway serves one handshake on each connection with answer, and
// returns the requests that it got. The reader of answer has the bytes that
// came after the handshake.
func fakeGateway(t *testing.T, answer func(conn net.Conn, reader *bufio.Reader, req *http.Request)) (address string, roots *x509.CertPool, requests chan *http.Request) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	certificate, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	roots = x509.NewCertPool()
	roots.AddCert(certificate)

	l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}})
	require.NoError(t, err)
	t.Cleanup(func() { l.Close() })
	requests = make(chan *http.Request, 10)
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				reader := bufio.NewReader(conn)
				req, err := http.ReadRequest(reader)
				if err != nil {
					return
				}
				body, _ := io.ReadAll(req.Body)
				req.Body = io.NopCloser(io.MultiReader())
				req.Header.Set("X-Test-Body", string(body))
				requests <- req
				answer(conn, reader, req)
			}()
		}
	}()
	return l.Addr().String(), roots, requests
}

func testConnector(t *testing.T, address string, roots *x509.CertPool) *gatewayConnector {
	t.Helper()
	client, err := cloud.NewClient(context.Background(), &auth.Cloud{
		Token: &oauth2.Token{AccessToken: "the-token-of-the-org", TokenType: "Basic"},
		Org:   &auth.Org{ID: "the-org"},
	})
	require.NoError(t, err)
	body, err := cloud.GatewayEngineRequest(context.Background(), cloud.EngineRequest{ClientID: "client-1", Module: "github.com/acme/repo"})
	require.NoError(t, err)
	gc := newGatewayConnector(client, address, body)
	gc.rootCAs = roots
	return gc
}

func TestTheGatewayConnectorSendsTheEngineRequestAndReachesTheEngine(t *testing.T) {
	address, roots, requests := fakeGateway(t, func(conn net.Conn, _ *bufio.Reader, _ *http.Request) {
		// The first bytes of the engine come in the same packet as the
		// answer.
		io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: dagger-engine\r\n"+
			"X-Dagger-Engine-Id: engine-1\r\nX-Dagger-Claim-Id: claim-1\r\n\r\nengine:")
		io.Copy(conn, conn)
	})
	gc := testConnector(t, address, roots)

	conn, err := gc.Connect(context.Background())
	require.NoError(t, err)
	defer conn.Close()

	req := <-requests
	require.Equal(t, cloud.GatewayConnectPath, req.URL.Path)
	require.Equal(t, cloud.GatewayUpgradeProtocol, req.Header.Get("Upgrade"))
	require.Equal(t, "the-org", req.Header.Get("X-Dagger-Org"))
	user, password, ok := req.BasicAuth()
	require.True(t, ok)
	require.Equal(t, "the-token-of-the-org", user)
	require.Empty(t, password)
	var engineRequest cloud.EngineSpec
	require.NoError(t, json.Unmarshal([]byte(req.Header.Get("X-Test-Body")), &engineRequest))
	require.Equal(t, "client-1", engineRequest.ClientID)
	require.Equal(t, "github.com/acme/repo", engineRequest.Module)

	require.Equal(t, "engine-1", gc.EngineID())
	require.Equal(t, "claim-1", gc.ClaimID())

	_, err = io.WriteString(conn, "hello")
	require.NoError(t, err)
	got := make([]byte, len("engine:hello"))
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = io.ReadFull(conn, got)
	require.NoError(t, err)
	require.Equal(t, "engine:hello", string(got))
}

func TestARefusalOfTheGatewayIsPermanent(t *testing.T) {
	address, roots, _ := fakeGateway(t, func(conn net.Conn, _ *bufio.Reader, _ *http.Request) {
		body := `{"message":"please run dagger login"}`
		io.WriteString(conn, "HTTP/1.1 401 Unauthorized\r\nContent-Type: application/json\r\nContent-Length: 37\r\n\r\n"+body)
	})
	_, err := testConnector(t, address, roots).Connect(context.Background())
	var permanent *PermanentError
	require.True(t, errors.As(err, &permanent), "%v", err)
	require.ErrorContains(t, err, "please run dagger login")
}

func TestAnUnavailableGatewayIsNotPermanent(t *testing.T) {
	address, roots, _ := fakeGateway(t, func(conn net.Conn, _ *bufio.Reader, _ *http.Request) {
		io.WriteString(conn, "HTTP/1.1 503 Service Unavailable\r\nContent-Length: 0\r\n\r\n")
	})
	_, err := testConnector(t, address, roots).Connect(context.Background())
	require.Error(t, err)
	var permanent *PermanentError
	require.False(t, errors.As(err, &permanent), "%v", err)
}

// upgrade is the answer of a gateway that connects a client to its engine.
const upgrade = "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: dagger-engine\r\n" +
	"X-Dagger-Engine-Id: engine-1\r\nX-Dagger-Claim-Id: claim-1\r\n\r\n"

// readWithin reads n bytes from conn, or fails the test after 5 seconds.
func readWithin(t *testing.T, conn net.Conn, n int) (string, error) {
	t.Helper()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	got := make([]byte, n)
	_, err := io.ReadFull(conn, got)
	return string(got), err
}

// After the first connection of a client, the gateway knows where the client
// goes. A later connection sends its bytes with the handshake and does not
// wait for the answer of the gateway, so it costs no more round trips than
// a direct connection to the engine.
func TestALaterConnectionDoesNotWaitForTheAnswerOfTheGateway(t *testing.T) {
	var connections atomic.Int32
	address, roots, _ := fakeGateway(t, func(conn net.Conn, reader *bufio.Reader, _ *http.Request) {
		if connections.Add(1) > 1 {
			// This gateway answers a later connection only after the
			// first bytes of the client.
			hello := make([]byte, len("hello"))
			if _, err := io.ReadFull(reader, hello); err != nil {
				return
			}
			io.WriteString(conn, upgrade+"engine:"+string(hello))
			return
		}
		io.WriteString(conn, upgrade)
		io.Copy(conn, reader)
	})
	gc := testConnector(t, address, roots)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	first, err := gc.Connect(ctx)
	require.NoError(t, err)
	defer first.Close()

	later, err := gc.Connect(ctx)
	require.NoError(t, err)
	defer later.Close()
	_, err = io.WriteString(later, "hello")
	require.NoError(t, err)
	got, err := readWithin(t, later, len("engine:hello"))
	require.NoError(t, err, "the later connection waited for the answer of the gateway")
	require.Equal(t, "engine:hello", got)
}

// A later connection that the gateway refuses fails at its first read, with
// the message of the gateway.
func TestARefusalOfALaterConnectionFailsItsFirstRead(t *testing.T) {
	var connections atomic.Int32
	address, roots, _ := fakeGateway(t, func(conn net.Conn, reader *bufio.Reader, _ *http.Request) {
		if connections.Add(1) > 1 {
			body := `{"message":"the token expired"}`
			io.WriteString(conn, "HTTP/1.1 401 Unauthorized\r\nContent-Type: application/json\r\nContent-Length: "+
				strconv.Itoa(len(body))+"\r\n\r\n"+body)
			return
		}
		io.WriteString(conn, upgrade)
		io.Copy(conn, reader)
	})
	gc := testConnector(t, address, roots)

	first, err := gc.Connect(context.Background())
	require.NoError(t, err)
	defer first.Close()

	later, err := gc.Connect(context.Background())
	require.NoError(t, err)
	defer later.Close()
	_, err = readWithin(t, later, 1)
	require.ErrorContains(t, err, "the token expired")
}

// All the connections of a session go to one engine. When the gateway puts a
// later connection on another engine, such as after the first engine
// stopped, the connection fails at its first read.
func TestALaterConnectionToAnotherEngineFailsItsFirstRead(t *testing.T) {
	var connections atomic.Int32
	address, roots, _ := fakeGateway(t, func(conn net.Conn, reader *bufio.Reader, _ *http.Request) {
		if connections.Add(1) > 1 {
			io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: dagger-engine\r\n"+
				"X-Dagger-Engine-Id: engine-2\r\nX-Dagger-Claim-Id: claim-2\r\n\r\nengine:")
			io.Copy(conn, reader)
			return
		}
		io.WriteString(conn, upgrade)
		io.Copy(conn, reader)
	})
	gc := testConnector(t, address, roots)

	first, err := gc.Connect(context.Background())
	require.NoError(t, err)
	defer first.Close()

	later, err := gc.Connect(context.Background())
	require.NoError(t, err)
	defer later.Close()
	_, err = readWithin(t, later, 1)
	require.ErrorContains(t, err, "from engine engine-1 to engine engine-2")
	var permanent *PermanentError
	require.True(t, errors.As(err, &permanent), "%v", err)
}
